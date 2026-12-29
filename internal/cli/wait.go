package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/charmbracelet/x/ansi"
	"github.com/raywcm/taskdock/internal/ipc"
	"github.com/raywcm/taskdock/internal/protocol"
	"github.com/raywcm/taskdock/internal/service"
	"github.com/raywcm/taskdock/internal/task"
	"github.com/spf13/cobra"
)

type waitResult struct {
	TaskID   task.ID    `json:"task_id"`
	Name     string     `json:"name"`
	State    task.State `json:"state"`
	Reason   string     `json:"reason"` // "exited", "idle", or "timeout"
	ExitCode *int       `json:"exit_code,omitempty"`
	Signal   string     `json:"signal,omitempty"`
	TimedOut bool       `json:"timed_out,omitempty"`
}

func parseWaitDuration(raw string) (time.Duration, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, nil
	}
	if d, err := time.ParseDuration(s); err == nil {
		if d <= 0 {
			return 0, &service.Error{Code: service.CodeInvalidRequest, Message: fmt.Sprintf("duration %q must be positive", raw)}
		}
		return d, nil
	}
	secs, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(secs) || math.IsInf(secs, 0) || secs <= 0 {
		return 0, &service.Error{Code: service.CodeInvalidRequest, Message: fmt.Sprintf("invalid duration %q (use e.g. 5s, 2m, or seconds)", raw)}
	}
	d := time.Duration(secs * float64(time.Second))
	if d <= 0 {
		return 0, &service.Error{Code: service.CodeInvalidRequest, Message: fmt.Sprintf("duration %q is too small", raw)}
	}
	return d, nil
}

func normalizeScreenText(lines []string) string {
	end := len(lines)
	stripped := make([]string, len(lines))
	for i, line := range lines {
		stripped[i] = strings.TrimRight(ansi.Strip(line), " \t")
	}
	for end > 0 && stripped[end-1] == "" {
		end--
	}
	return strings.Join(stripped[:end], "\n")
}

func waitCommand(open func() (*service.Manager, error)) *cobra.Command {
	var waitExit, asJSON bool
	var idleRaw, timeoutRaw string
	command := &cobra.Command{
		Use:   "wait SESSION",
		Short: "Block until a session exits or its rendered screen stays idle",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			for _, flag := range []struct{ name, raw string }{{"idle", idleRaw}, {"timeout", timeoutRaw}} {
				if cmd.Flags().Changed(flag.name) && strings.TrimSpace(flag.raw) == "" {
					return &service.Error{Code: service.CodeInvalidRequest, Message: "--" + flag.name + " cannot be empty"}
				}
			}
			idleDur, err := parseWaitDuration(idleRaw)
			if err != nil {
				return err
			}
			timeoutDur, err := parseWaitDuration(timeoutRaw)
			if err != nil {
				return err
			}
			waitIdle := idleDur > 0
			if !waitExit && !waitIdle {
				waitExit = true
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

			emit := func(res waitResult) error {
				if asJSON {
					return json.NewEncoder(cmd.OutOrStdout()).Encode(res)
				}
				return nil
			}
			finishExited := func(r task.Record, exitCode *int, sig string) error {
				state := task.Exited
				if r.Runtime != nil {
					if r.Runtime.State != "" {
						state = r.Runtime.State
					}
					if exitCode == nil && r.Runtime.ExitCode != nil {
						c := *r.Runtime.ExitCode
						exitCode = &c
					}
					if sig == "" {
						sig = r.Runtime.Signal
					}
				}
				res := waitResult{
					TaskID:   r.Spec.ID,
					Name:     r.Spec.Name,
					State:    state,
					Reason:   "exited",
					ExitCode: exitCode,
					Signal:   sig,
				}
				if err := emit(res); err != nil {
					return err
				}
				if waitExit && exitCode != nil && *exitCode != 0 {
					return &ExitError{Code: *exitCode}
				}
				if waitExit && exitCode == nil && state == task.Failed {
					return &ExitError{Code: 1}
				}
				return nil
			}

			if record.Runtime != nil && record.Runtime.State.Finished() {
				return finishExited(record, record.Runtime.ExitCode, record.Runtime.Signal)
			}
			if record.Runtime == nil {
				return &service.Error{Code: service.CodeNotRunning, Message: "session is not running"}
			}

			ctx := cmd.Context()
			var cancel context.CancelFunc
			if timeoutDur > 0 {
				ctx, cancel = context.WithTimeout(ctx, timeoutDur)
				defer cancel()
			}

			if record.Health == "unreachable" {
				if !waitIdle {
					return waitExitByPolling(ctx, manager, record, finishExited, emit)
				}
				return &service.Error{Code: service.CodeUnreachable, Message: "session broker is unreachable"}
			}
			if record.Health != "online" {
				return &service.Error{Code: service.CodeNotRunning, Message: "session is not running"}
			}

			session, err := ipc.ConnectPreview(ctx, manager.Store.Root(), *record.Runtime, 0)
			if err != nil {
				var remote *ipc.RemoteError
				if errors.As(err, &remote) && remote.Code == "invalid_request" && !waitIdle {
					return waitExitByPolling(ctx, manager, record, finishExited, emit)
				}
				if latest := manager.Observe(context.Background(), record); latest.Runtime != nil && latest.Runtime.State.Finished() {
					return finishExited(latest, latest.Runtime.ExitCode, latest.Runtime.Signal)
				}
				if errors.Is(ctx.Err(), context.DeadlineExceeded) {
					return emitWaitTimeout(manager, record, emit)
				}
				return wrapBrokerConnectError(err)
			}
			defer session.Close()
			stopCancel := context.AfterFunc(ctx, func() { _ = session.Close() })
			defer stopCancel()

			type event struct {
				preview *protocol.PreviewMessage
				exit    *protocol.ExitMessage
				err     error
			}
			events := make(chan event, 8)
			go func() {
				defer close(events)
				for {
					frame, readErr := protocol.Read(session.Conn)
					if readErr != nil {
						events <- event{err: readErr}
						return
					}
					switch frame.Kind {
					case protocol.Preview:
						var msg protocol.PreviewMessage
						if err := ipc.Decode(frame.Payload, &msg); err != nil || msg.Cols <= 0 || msg.Rows <= 0 {
							events <- event{err: &service.Error{Code: service.CodeInternal, Message: "broker returned an invalid preview snapshot"}}
							return
						}
						events <- event{preview: &msg}
					case protocol.Exit:
						var msg protocol.ExitMessage
						if ipc.Decode(frame.Payload, &msg) == nil {
							events <- event{exit: &msg}
						} else {
							events <- event{exit: &protocol.ExitMessage{Code: 1}}
						}
						return
					case protocol.Error:
						events <- event{err: ipc.FrameError(frame)}
						return
					}
				}
			}()

			var idleTimer *time.Timer
			var idleCh <-chan time.Time
			if waitIdle {
				idleTimer = time.NewTimer(idleDur)
				defer idleTimer.Stop()
				idleCh = idleTimer.C
			}
			hasBaseline := false
			lastScreen := ""

			for {
				select {
				case <-ctx.Done():
					if errors.Is(ctx.Err(), context.DeadlineExceeded) {
						return emitWaitTimeout(manager, record, emit)
					}
					return ctx.Err()
				case <-idleCh:
					latest := manager.Observe(ctx, record)
					if ctx.Err() != nil {
						if errors.Is(ctx.Err(), context.DeadlineExceeded) {
							return emitWaitTimeout(manager, record, emit)
						}
						return ctx.Err()
					}
					if latest.Runtime != nil && latest.Runtime.State.Finished() {
						return finishExited(latest, latest.Runtime.ExitCode, latest.Runtime.Signal)
					}
					// For sub-500ms idle windows, broker preview coalescing (100ms) can
					// delay screen frames longer than idleDur; verify real PTY silence
					// via LastOutputAt before declaring idle.
					if idleDur < 500*time.Millisecond && latest.Runtime != nil && latest.Runtime.LastOutputAt != nil {
						if since := time.Since(*latest.Runtime.LastOutputAt); since < idleDur {
							idleTimer.Reset(max(10*time.Millisecond, idleDur-since))
							continue
						}
					}
					state := task.Running
					if latest.Runtime != nil && latest.Runtime.State != "" {
						state = latest.Runtime.State
					}
					res := waitResult{
						TaskID: record.Spec.ID,
						Name:   record.Spec.Name,
						State:  state,
						Reason: "idle",
					}
					return emit(res)
				case ev, ok := <-events:
					if !ok || ev.err != nil {
						if ctx.Err() != nil {
							continue
						}
						// Wait briefly for broker to persist its final exit state.
						settled := settleFinished(manager, record)
						if settled.Runtime != nil && settled.Runtime.State.Finished() {
							return finishExited(settled, settled.Runtime.ExitCode, settled.Runtime.Signal)
						}
						if ev.err != nil {
							return ev.err
						}
						return &service.Error{Code: service.CodeNotRunning, Message: "session disconnected"}
					}
					if ev.exit != nil {
						code := ev.exit.Code
						settled := settleFinished(manager, record)
						return finishExited(settled, &code, ev.exit.Signal)
					}
					if ev.preview != nil && waitIdle {
						text := normalizeScreenText(ev.preview.Lines)
						if !hasBaseline {
							hasBaseline = true
							lastScreen = text
						} else if text != lastScreen {
							lastScreen = text
							if !idleTimer.Stop() {
								select {
								case <-idleTimer.C:
								default:
								}
							}
							idleTimer.Reset(idleDur)
						}
					}
				}
			}
		},
	}
	command.Flags().BoolVar(&waitExit, "exit", false, "wait for the session to exit and return its exit code")
	command.Flags().StringVar(&idleRaw, "idle", "", "wait until the rendered screen stays unchanged for DURATION (e.g. 5s)")
	command.Flags().StringVar(&timeoutRaw, "timeout", "", "maximum time to wait (e.g. 600s, 10m, or seconds)")
	command.Flags().BoolVar(&asJSON, "json", false, "print wait outcome as JSON")
	return command
}

func settleFinished(manager *service.Manager, record task.Record) task.Record {
	for range 10 {
		current := record
		if fresh, err := manager.Store.Load(context.Background(), record.Spec.ID); err == nil {
			current = fresh
		} else if errors.Is(err, os.ErrNotExist) {
			return record
		}
		latest := manager.Observe(context.Background(), current)
		if latest.Runtime != nil && latest.Runtime.State.Finished() {
			return latest
		}
		time.Sleep(50 * time.Millisecond)
	}
	return manager.Observe(context.Background(), record)
}

func emitWaitTimeout(manager *service.Manager, record task.Record, emit func(waitResult) error) error {
	latest := manager.Observe(context.Background(), record)
	state := task.Running
	if latest.Runtime != nil && latest.Runtime.State != "" {
		state = latest.Runtime.State
	}
	_ = emit(waitResult{
		TaskID:   record.Spec.ID,
		Name:     record.Spec.Name,
		State:    state,
		Reason:   "timeout",
		TimedOut: true,
	})
	return &ExitError{
		Code: 124,
		Err:  &service.Error{Code: service.CodeTimeout, Message: "timed out waiting for session"},
	}
}

func waitExitByPolling(
	ctx context.Context,
	manager *service.Manager,
	record task.Record,
	finishExited func(task.Record, *int, string) error,
	emit func(waitResult) error,
) error {
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return emitWaitTimeout(manager, record, emit)
			}
			return ctx.Err()
		case <-ticker.C:
			fresh, loadErr := manager.Store.Load(ctx, record.Spec.ID)
			if loadErr != nil {
				if errors.Is(loadErr, os.ErrNotExist) {
					return &service.Error{Code: service.CodeNotRunning, Message: "session was deleted"}
				}
				return loadErr
			}
			latest := manager.Observe(ctx, fresh)
			if latest.Runtime != nil && latest.Runtime.State.Finished() {
				return finishExited(latest, latest.Runtime.ExitCode, latest.Runtime.Signal)
			}
			if ctx.Err() != nil {
				if errors.Is(ctx.Err(), context.DeadlineExceeded) {
					return emitWaitTimeout(manager, latest, emit)
				}
				return ctx.Err()
			}
		}
	}
}
