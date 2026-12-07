package terminal

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"io"
	"os"
	"os/signal"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/charmbracelet/x/ansi"
	"github.com/raywcm/taskdock/internal/config"
	"github.com/raywcm/taskdock/internal/i18n"
	"github.com/raywcm/taskdock/internal/ipc"
	"github.com/raywcm/taskdock/internal/metrics"
	"github.com/raywcm/taskdock/internal/protocol"
	"github.com/raywcm/taskdock/internal/store"
	"github.com/raywcm/taskdock/internal/task"
	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

type AttachResult struct {
	Detached bool
	ExitCode int

	restoreOutput  bool
	submittedInput bool
}

var ErrConnect = errors.New("could not attach to broker")

type AttachOptions struct {
	NoEscape bool
	NoStatus bool
	Mode     string
}

func CurrentSize(input *os.File) task.Size {
	size, _ := windowSize(input)
	return size
}

func windowSize(input *os.File) (task.Size, image.Point) {
	w, err := unix.IoctlGetWinsize(int(input.Fd()), unix.TIOCGWINSZ)
	if err != nil || w.Row == 0 || w.Col == 0 {
		return task.Size{Rows: 24, Cols: 80}, image.Point{}
	}
	return task.Size{Rows: w.Row, Cols: w.Col}, image.Pt(int(w.Xpixel), int(w.Ypixel))
}

// AttachWithOptions opens a separate tty and joins its reader before returning.
// This prevents it from consuming input intended for the next TUI.
func AttachWithOptions(ctx context.Context, state string, record task.Record, input, output *os.File, options AttachOptions) (AttachResult, error) {
	rejoined := false
	for {
		result, err := attachOnce(ctx, state, record, input, output, options)
		if !result.restoreOutput || ctx.Err() != nil || rejoined && !result.submittedInput {
			return result, err
		}
		// A broker left running across an upgrade can still overflow on short
		// bursts. Restore its viewport from the log once per submitted command,
		// without resending input or taking over any newer attachment.
		rejoined = true
		if options.Mode == protocol.AttachTakeover {
			options.Mode = protocol.AttachShared
		}
	}
}

func attachOnce(ctx context.Context, state string, record task.Record, input, output *os.File, options AttachOptions) (AttachResult, error) {
	if record.Runtime == nil {
		return AttachResult{}, errors.New("task has not started")
	}
	r := *record.Runtime
	if !term.IsTerminal(int(input.Fd())) || !term.IsTerminal(int(output.Fd())) {
		return AttachResult{}, errors.New("attach requires an interactive terminal")
	}
	tty, err := os.OpenFile("/dev/tty", os.O_RDWR|syscall.O_NOCTTY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return AttachResult{}, err
	}
	defer tty.Close()
	physicalSize, pixels := windowSize(tty)
	// Bound parser/screen memory even if a terminal reports extreme dimensions.
	status := !options.NoStatus && physicalSize.Cols <= 512 && physicalSize.Rows <= 257
	size := sessionSize(physicalSize, status)
	repository, err := store.Open(state)
	if err != nil {
		return AttachResult{}, err
	}
	cached, _ := repository.LoadTerminalModes(r.TaskID)
	restore := newRecovery(r, cached)
	if err := restore.inspect(repository); err != nil {
		return AttachResult{}, fmt.Errorf("recover terminal modes: %w", err)
	}
	_ = repository.SaveTerminalModes(restore.modes)
	// Scan before taking the output subscription, so historical log size cannot
	// make a fast live producer overflow the attach queue while we inspect it.
	var session *ipc.Session
	var display *statusScreen
	var readOnly bool
	if status {
		display = newStatusScreen(physicalSize, record.Spec, func(frame protocol.Frame) error {
			if readOnly {
				return nil
			}
			return session.Send(frame)
		})
		display.rawInput = options.NoEscape
		display.pixels = pixels
		defer display.close()
		if err := display.replay(ctx, repository.Root(), record.Spec.ID); err != nil {
			return AttachResult{}, err
		}
	}
	session, err = ipc.ConnectAttachment(ctx, state, r, &size, options.Mode)
	if err != nil {
		return AttachResult{}, fmt.Errorf("%w: %w", ErrConnect, err)
	}
	defer session.Close()
	preferences, settingsErr := repository.Settings()
	if settingsErr != nil {
		preferences = config.Defaults()
	}
	locale := i18n.New(preferences.Language)
	identity := newIdentity(record.Spec, locale, size, options.NoEscape)
	readOnly = session.Welcome.AttachMode == protocol.AttachReadOnly
	var sizeOwner atomic.Bool
	// Older brokers have no size-owner field and retain the exclusive semantics.
	sizeOwner.Store(session.Welcome.AttachMode == "" || session.Welcome.SizeOwner)
	if display != nil {
		display.readOnly = readOnly
		display.setAppearance(preferences, nil)
		if session.Welcome.Replay == "initial" {
			// The broker will deliver captured startup bytes exactly once. Logs
			// seeded before the handshake can already contain those same bytes.
			if err := display.feed([]byte("\x1bc")); err != nil {
				return AttachResult{}, err
			}
		}
		if session.Welcome.Size != nil {
			display.source(*session.Welcome.Size)
		}
		display.start()
	}
	if session.Welcome.AttachMode == protocol.AttachShared {
		if session.Welcome.Writers > 1 || (session.Welcome.Writers == 0 && !session.Welcome.SizeOwner) {
			label := locale.Text("mode_" + protocol.AttachShared)
			identity = identity.withMode(label, size)
			if display != nil {
				display.mode = label
			}
		}
	} else if session.Welcome.AttachMode != "" && session.Welcome.AttachMode != protocol.AttachExclusive {
		label := locale.Text("mode_" + session.Welcome.AttachMode)
		identity = identity.withMode(label, size)
		if display != nil {
			display.mode = label
		}
	}
	var result AttachResult
	var submittedInput bool
	titleActive := false
	err = WithRaw(tty, func() error {
		attachCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		fd := int(tty.Fd())
		if err := unix.SetNonblock(fd, true); err != nil {
			return err
		}
		resize := make(chan os.Signal, 1)
		signal.Notify(resize, syscall.SIGWINCH)
		defer signal.Stop(resize)
		type event struct {
			result AttachResult
			err    error
		}
		events := make(chan event, 8)
		var wg sync.WaitGroup
		frames := make(chan Incoming, 64)
		wg.Go(func() {
			defer close(frames)
			for {
				frame, err := protocol.Read(session.Conn)
				select {
				case frames <- Incoming{Frame: frame, Err: err}:
				case <-attachCtx.Done():
					return
				}
				if err != nil {
					return
				}
			}
		})
		defer func() {
			cancel()
			_ = session.Close()
			wg.Wait()
			if restore.inspect(repository) == nil {
				_ = repository.SaveTerminalModes(restore.modes)
			}
		}()
		if err := writeTTY(attachCtx, fd, []byte(identity.start())); err != nil {
			return err
		}
		titleActive = true
		var pending []Incoming
		queryBackground := display != nil && !options.NoEscape && preferences.ColorMode == "auto" && os.Getenv("NO_COLOR") == ""
		if display != nil {
			start := "\x1b[?1049h\x1b[0m\x1b[r\x1b[?6l\x1b[4l\x1b[H\x1b[2J"
			if queryBackground {
				start += ansi.RequestBackgroundColor
			}
			if err := writeTTY(attachCtx, fd, []byte(start)); err != nil {
				return err
			}
			// Restore only keyboard/mouse modes on the physical terminal.
			// The viewport already contains application screen and text styles.

			// Feed modes through the emulator so geometry modes remain private.
			if err := display.feed([]byte(restore.modePrefix())); err != nil {
				return err
			}
			if err := display.draw(attachCtx, fd); err != nil {
				return err
			}
		} else {
			if session.Welcome.Replay != "initial" {
				if err := writeTTY(attachCtx, fd, []byte(restore.prefix())); err != nil {
					return err
				}
			}
			if err := writeTTY(attachCtx, fd, []byte(identity.banner())); err != nil {
				return err
			}
			if err := writeTTY(attachCtx, fd, []byte(restore.rendition())); err != nil {
				return err
			}
		}
		if display == nil && session.Welcome.Replay != "initial" && restore.fullscreen() && sizeOwner.Load() {
			pending, err = Repaint(attachCtx, session.Send, frames, size, 2*time.Second)
			if err != nil {
				return err
			}
		}

		wg.Go(func() {
			decoder := EscapeDecoder{Disable: options.NoEscape}
			if display != nil {
				decoder.Transform = display.mouseInput
			}
			if queryBackground {
				// Our query precedes application output. Later palette replies belong to the app.
				decoder.Report = func(raw []byte) bool {
					bg := BackgroundReply(raw)
					if bg == nil {
						return false
					}
					display.setAppearance(preferences, bg)
					decoder.Report = nil
					return true
				}
			}
			buf := make([]byte, 32*1024)
			var deadline time.Time
			for {
				n, readErr := readTTYUntil(attachCtx, fd, buf, deadline)
				var data []byte
				var detach bool
				if errors.Is(readErr, os.ErrDeadlineExceeded) {
					data = decoder.flushEscape()
					readErr = nil
				} else if n > 0 {
					data, detach = decoder.Feed(buf[:n])
				}
				deadline = time.Time{}
				if decoder.PendingEscape() {
					deadline = time.Now().Add(decoder.EscapeTimeout())
				}
				if len(data) > 0 || detach {
					if len(data) > 0 && !readOnly {
						if display != nil {
							display.followLive()
						}
						if err := session.Send(protocol.Frame{Kind: protocol.Input, Payload: data}); err != nil {
							events <- event{err: err}
							return
						}
						submittedInput = submittedInput || bytes.ContainsAny(data, "\r\n")
					}
					if detach {
						// Closing after selecting this event is itself a detach. Sending
						// a frame first could race the server's EOF against this result.
						events <- event{result: AttachResult{Detached: true}}
						return
					}
				}
				if readErr != nil {
					events <- event{err: readErr}
					return
				}
			}
		})
		wg.Go(func() {
			for {
				var next Incoming
				if len(pending) > 0 {
					next, pending = pending[0], pending[1:]
				} else {
					select {
					case <-attachCtx.Done():
						return
					case value, ok := <-frames:
						if !ok {
							return
						}
						next = value
					}
				}
				if next.Err != nil {
					events <- event{err: fmt.Errorf("connection ended; check task status: %w", next.Err)}
					return
				}
				frame := next.Frame
				switch frame.Kind {
				case protocol.Output:
					var err error
					if display != nil {
						err = display.feed(frame.Payload)
					} else {
						err = writeTTY(attachCtx, fd, frame.Payload)
					}
					if err != nil {
						events <- event{err: err}
						return
					}
				case protocol.Exit:
					if display != nil {
						if err := display.draw(attachCtx, fd); err != nil {
							events <- event{err: err}
							return
						}
					}
					var exit protocol.ExitMessage
					if err := ipc.Decode(frame.Payload, &exit); err != nil {
						events <- event{err: err}
						return
					}
					events <- event{result: AttachResult{ExitCode: exit.Code}}
					return
				case protocol.Error:
					err := ipc.FrameError(frame)
					var remote *ipc.RemoteError
					var restoreOutput bool
					if errors.As(err, &remote) && remote.Code == "taken_over" {
						err = errors.New(locale.Text("taken_over"))
					} else if remote != nil && remote.Code == "slow_client" && display != nil {
						restoreOutput = !slices.Contains(session.Welcome.Capabilities, protocol.OutputByteQueueCapability)
					}
					events <- event{result: AttachResult{restoreOutput: restoreOutput}, err: err}
					return
				case protocol.Notice:
					var notice protocol.NoticeMessage
					if err := ipc.Decode(frame.Payload, &notice); err != nil {
						events <- event{err: err}
						return
					}
					switch notice.Type {
					case "role":
						wasOwner := sizeOwner.Swap(notice.SizeOwner)
						if display != nil {
							if notice.Size != nil {
								display.source(*notice.Size)
							}
							if !readOnly && session.Welcome.AttachMode == protocol.AttachShared {
								if notice.Writers > 1 || (notice.Writers == 0 && !notice.SizeOwner) {
									display.setMode(locale.Text("mode_shared"))
								} else {
									display.setMode("")
								}
							}
						}
						if notice.SizeOwner && !wasOwner && !readOnly {
							if display != nil && notice.Size == nil {
								display.source(sessionSize(CurrentSize(tty), status))
							}
							if err := session.Send(ipc.JSON(protocol.Resize, sessionSize(CurrentSize(tty), status))); err != nil {
								events <- event{err: err}
								return
							}
						}
					case "refresh":
						if display == nil && !readOnly && sizeOwner.Load() && restore.inspect(repository) == nil && restore.fullscreen() {
							redraw, err := Repaint(attachCtx, session.Send, frames, sessionSize(CurrentSize(tty), status), 2*time.Second)
							if err != nil {
								events <- event{err: err}
								return
							}
							pending = append(pending, redraw...)
						}
					default:
						events <- event{err: errors.New("unexpected broker notice")}
						return
					}
				case protocol.Pong:
				default:
					events <- event{err: errors.New("unexpected broker frame")}
					return
				}
			}
		})
		wg.Go(func() {
			// Also cover a resize during log inspection or the repaint handshake.
			applySize := func() {
				size, pixels := windowSize(tty)
				owner := sizeOwner.Load()
				if display != nil {
					display.resize(size, pixels, owner && session.Welcome.Size == nil)
				}
				if !readOnly {
					_ = session.Send(ipc.JSON(protocol.Resize, sessionSize(size, status)))
				}
			}
			applySize()
			for {
				select {
				case <-attachCtx.Done():
					return
				case <-resize:
					applySize()
				}
			}
		})
		if display != nil {
			wg.Go(func() {
				ticker := time.NewTicker(50 * time.Millisecond)
				defer ticker.Stop()
				for {
					select {
					case <-attachCtx.Done():
						return
					case <-ticker.C:
						if err := display.draw(attachCtx, fd); err != nil {
							events <- event{err: err}
							return
						}
					}
				}
			})
			wg.Go(func() {
				sampler := metrics.New()
				ticker := time.NewTicker(2 * time.Second)
				defer ticker.Stop()
				for {
					latest, err := repository.Load(attachCtx, record.Spec.ID)
					if err == nil {
						latest.Health = "online" // The attachment authenticated this broker instance.
						sample := sampler.Sample(attachCtx, []task.Record{latest})
						resources, ok := sample[latest.Spec.ID]
						var value *task.Resources
						if ok {
							value = &resources
						}
						display.update(latest.Spec.Name, value)
					}
					select {
					case <-attachCtx.Done():
						return
					case <-ticker.C:
					}
				}
			})
		}

		var failure error
		select {
		case e := <-events:
			result = e.result
			failure = e.err
		case <-ctx.Done():
			failure = ctx.Err()
		}
		return failure
	})
	result.submittedInput = submittedInput
	// termios restoration must precede this ANSI cleanup. TUI will start only after
	// all readers exit. These cover common app modes without parsing live output.
	cleanupErr := ResetModes(output)
	if titleActive {
		_, titleErr := io.WriteString(output, restoreWindowTitle)
		cleanupErr = errors.Join(cleanupErr, titleErr)
	}
	return result, errors.Join(err, cleanupErr)
}

func ResetModes(output io.Writer) error {
	_, err := io.WriteString(output, "\x1b[0m\x1b[?9l\x1b[?1000l\x1b[?1001l\x1b[?1002l\x1b[?1003l\x1b[?1005l\x1b[?1006l\x1b[?1015l\x1b[?1016l\x1b[?1004l\x1b[?2004l\x1b[?1l\x1b>\x1b[4l\x1b[?7h\x1b[<u\x1b[>4;0m\x1b[?1049l\x1b[0 q\x1b[?25h")
	return err
}

// Bounded native waits allow cancellation without closing the descriptor
// before termios has been restored. macOS /dev/tty requires select, not poll.
func readTTYUntil(ctx context.Context, fd int, p []byte, deadline time.Time) (int, error) {
	for {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		wait := 100
		if !deadline.IsZero() {
			remaining := time.Until(deadline)
			if remaining <= 0 {
				return 0, os.ErrDeadlineExceeded
			}
			wait = min(wait, max(1, int((remaining+time.Millisecond-1)/time.Millisecond)))
		}
		ready, err := waitTTY(fd, unix.POLLIN, wait)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return 0, err
		}
		if !ready {
			continue
		}
		count, err := unix.Read(fd, p)
		if errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EINTR) {
			continue
		}
		if count == 0 && err == nil {
			return 0, io.EOF
		}
		return count, err
	}
}
func writeTTY(ctx context.Context, fd int, p []byte) error {
	for len(p) > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		ready, err := waitTTY(fd, unix.POLLOUT, 100)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return err
		}
		if !ready {
			continue
		}
		count, err := unix.Write(fd, p)
		if errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return err
		}
		if count <= 0 {
			return io.ErrShortWrite
		}
		p = p[count:]
	}
	return nil
}
