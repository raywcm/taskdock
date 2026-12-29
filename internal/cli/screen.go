package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"syscall"
	"time"

	"github.com/charmbracelet/x/ansi"
	"github.com/raywcm/taskdock/internal/ipc"
	"github.com/raywcm/taskdock/internal/protocol"
	"github.com/raywcm/taskdock/internal/service"
	"github.com/raywcm/taskdock/internal/task"
	"github.com/spf13/cobra"
)

const maxScreenLines = 4096

type screenOutput struct {
	TaskID    task.ID    `json:"task_id"`
	Name      string     `json:"name"`
	Lines     []string   `json:"lines"`
	Cols      int        `json:"cols"`
	Rows      int        `json:"rows"`
	CursorX   int        `json:"cursor_x"`
	CursorY   int        `json:"cursor_y"`
	AltScreen bool       `json:"alt_screen"`
	UpdatedAt *time.Time `json:"updated_at,omitempty"`
}

func screenCommand(open func() (*service.Manager, error)) *cobra.Command {
	var asANSI, asJSON bool
	var lines int
	command := &cobra.Command{
		Use:   "screen SESSION",
		Short: "Capture the rendered current screen of a running session",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if lines < 0 {
				return &service.Error{Code: service.CodeInvalidRequest, Message: "lines must be non-negative"}
			}
			if lines > maxScreenLines {
				return &service.Error{Code: service.CodeInvalidRequest, Message: fmt.Sprintf("lines must be at most %d", maxScreenLines)}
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
			ctx, cancel := context.WithTimeout(cmd.Context(), 5*time.Second)
			defer cancel()
			session, err := ipc.ConnectPreview(ctx, manager.Store.Root(), *record.Runtime, lines)
			if err != nil {
				return wrapBrokerConnectError(err)
			}
			defer session.Close()
			stopCancel := context.AfterFunc(ctx, func() { _ = session.Close() })
			defer stopCancel()

			var snap protocol.PreviewMessage
			got := false
			for !got {
				frame, readErr := protocol.Read(session.Conn)
				if readErr != nil {
					if ctx.Err() != nil {
						return &service.Error{Code: service.CodeTimeout, Message: "timed out reading session screen"}
					}
					return wrapBrokerConnectError(readErr)
				}
				switch frame.Kind {
				case protocol.Preview:
					if err := ipc.Decode(frame.Payload, &snap); err != nil {
						return err
					}
					if snap.Cols <= 0 || snap.Rows <= 0 {
						return &service.Error{Code: service.CodeInternal, Message: "broker returned an invalid preview snapshot"}
					}
					got = true
				case protocol.Error:
					return ipc.FrameError(frame)
				case protocol.Exit:
					return &service.Error{Code: service.CodeNotRunning, Message: "session has ended"}
				}
			}
			outLines := make([]string, len(snap.Lines))
			for i, line := range snap.Lines {
				if asANSI {
					outLines[i] = line
				} else {
					outLines[i] = ansi.Strip(line)
				}
			}
			if asJSON {
				payload := screenOutput{
					TaskID:    record.Spec.ID,
					Name:      record.Spec.Name,
					Lines:     outLines,
					Cols:      snap.Cols,
					Rows:      snap.Rows,
					CursorX:   snap.CursorX,
					CursorY:   snap.CursorY,
					AltScreen: snap.AltScreen,
					UpdatedAt: snap.UpdatedAt,
				}
				return json.NewEncoder(cmd.OutOrStdout()).Encode(payload)
			}
			if len(outLines) > 0 {
				_, err = fmt.Fprintln(cmd.OutOrStdout(), strings.Join(outLines, "\n"))
				return err
			}
			return nil
		},
	}
	command.Flags().BoolVar(&asANSI, "ansi", false, "preserve ANSI SGR styling sequences")
	command.Flags().BoolVar(&asJSON, "json", false, "print screen snapshot as JSON")
	command.Flags().IntVar(&lines, "lines", 0, fmt.Sprintf("number of lines to capture (0 means full current screen height, max %d)", maxScreenLines))
	return command
}

func wrapBrokerConnectError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ECONNREFUSED) {
		return &service.Error{Code: service.CodeNotRunning, Message: "session is not running", Err: err}
	}
	return err
}
