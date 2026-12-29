package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"

	"github.com/raywcm/taskdock/internal/ipc"
	"github.com/raywcm/taskdock/internal/protocol"
	"github.com/raywcm/taskdock/internal/service"
	"github.com/raywcm/taskdock/internal/task"
	"github.com/spf13/cobra"
)

func sendInputCommand(open func() (*service.Manager, error)) *cobra.Command {
	var pid int
	var paste, enter, idle bool
	command := &cobra.Command{Use: "send-input SESSION", Short: "Send input to a verified foreground program", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		if pid < 0 {
			return &service.Error{Code: service.CodeInvalidRequest, Message: "--pid must be non-negative (0 for current foreground)"}
		}
		manager, err := open()
		if err != nil {
			return err
		}
		record, err := manager.Resolve(cmd.Context(), args[0])
		if err != nil {
			return err
		}
		record = manager.Observe(cmd.Context(), record)
		if record.Runtime == nil || record.Runtime.State.Finished() || record.Health != "online" {
			return &service.Error{Code: service.CodeNotRunning, Message: "session is not running"}
		}
		data, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), 4<<20+1))
		if err != nil {
			return err
		}
		if len(data) > 4<<20 {
			return &service.Error{Code: service.CodeInvalidRequest, Message: "input exceeds 4 MiB"}
		}
		session, err := ipc.Connect(cmd.Context(), manager.Store.Root(), *record.Runtime, "control", nil)
		if err != nil {
			return wrapBrokerConnectError(err)
		}
		defer session.Close()
		stopCancel := context.AfterFunc(cmd.Context(), func() { _ = session.Close() })
		defer stopCancel()
		if !slices.Contains(session.Welcome.Capabilities, protocol.GuardedInputCapability) {
			return errors.New("this broker requires an update for guarded input")
		}
		targetPID := pid
		if targetPID == 0 && !slices.Contains(session.Welcome.Capabilities, protocol.AutoPIDInputCapability) {
			if samples := manager.Resources(cmd.Context(), []task.Record{record}); samples[record.Spec.ID].ForegroundPID > 0 {
				targetPID = samples[record.Spec.ID].ForegroundPID
			} else if record.Runtime.ChildPID > 0 {
				targetPID = record.Runtime.ChildPID
			} else {
				return &service.Error{Code: service.CodeInvalidRequest, Message: "this broker requires an explicit --pid"}
			}
		}
		if idle && !slices.Contains(session.Welcome.Capabilities, protocol.IdleInputCapability) {
			return errors.New("this broker requires an update for idle input")
		}
		write := func(data []byte) error {
			if err := session.Send(ipc.JSON(protocol.GuardedInput, protocol.GuardedInputMessage{PID: targetPID, Data: data, Idle: idle})); err != nil {
				return err
			}
			for {
				frame, err := protocol.Read(session.Conn)
				if err != nil {
					return wrapBrokerConnectError(err)
				}
				switch frame.Kind {
				case protocol.Pong:
					if len(frame.Payload) > 0 {
						var runtime task.Runtime
						if err := ipc.Decode(frame.Payload, &runtime); err != nil {
							return &service.Error{Code: service.CodeInternal, Message: fmt.Sprintf("broker returned invalid pong payload: %v", err)}
						}
						if err := runtime.Validate(); err != nil {
							return &service.Error{Code: service.CodeInternal, Message: fmt.Sprintf("broker returned invalid pong payload: %v", err)}
						}
					}
					return nil
				case protocol.Error:
					return ipc.FrameError(frame)
				case protocol.Exit:
					return &service.Error{Code: service.CodeNotRunning, Message: "native program exited"}
				}
			}
		}
		if idle && len(data) > 48000 {
			return &service.Error{Code: service.CodeInvalidRequest, Message: "input exceeds atomic idle input limit of 48000 bytes"}
		}
		if paste {
			data = append(append([]byte("\x1b[200~"), data...), []byte("\x1b[201~")...)
		}
		if idle {
			if enter {
				data = append(data, '\r')
			}
			return write(data)
		}
		for len(data) > 0 {
			count := min(4000, len(data))
			if err := write(data[:count]); err != nil {
				return err
			}
			data = data[count:]
		}
		if enter {
			return write([]byte("\r"))
		}
		return nil
	}}
	command.Flags().IntVar(&pid, "pid", 0, "Expected foreground program PID (0 sends to current foreground)")
	command.Flags().BoolVar(&paste, "paste", false, "Use bracketed paste")
	command.Flags().BoolVar(&enter, "enter", false, "Submit after pasting")
	command.Flags().BoolVar(&idle, "idle", false, "Submit atomically only when no input draft is pending")
	return command
}
