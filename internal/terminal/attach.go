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
	"github.com/charmbracelet/x/ansi/parser"
	"github.com/raywcm/taskdock/internal/config"
	"github.com/raywcm/taskdock/internal/i18n"
	"github.com/raywcm/taskdock/internal/ipc"
	"github.com/raywcm/taskdock/internal/protocol"
	"github.com/raywcm/taskdock/internal/store"
	"github.com/raywcm/taskdock/internal/task"
	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

// MainSessionCursor identifies the exact main-screen byte stream already
// rendered on this terminal so returning to the same session from the TUI can
// resume incrementally without clearing or replaying scrollback history.
type MainSessionCursor struct {
	Valid      bool
	TaskID     task.ID
	InstanceID task.ID
	AttachMode string
	Seq        uint64
	DeltaEpoch uint64
	Size       task.Size
}

type AttachResult struct {
	Detached    bool
	ExitCode    int
	TouchedMain bool
	MainCursor  MainSessionCursor

	submittedInput bool
}

var ErrConnect = errors.New("could not attach to broker")

type AttachOptions struct {
	NoEscape bool
	NoStatus bool // Retained for CLI flag compatibility; native forwarding is always used.
	FromTUI  bool
	Mode     string
	Resume   MainSessionCursor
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
	return attachOnce(ctx, state, record, input, output, options)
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
	size := CurrentSize(tty)
	repository, err := store.Open(state)
	if err != nil {
		return AttachResult{}, err
	}
	preferences, settingsErr := repository.Settings()
	if settingsErr != nil {
		preferences = config.Defaults()
	}
	var resume *ipc.ResumeCursor
	if options.Resume.Valid && options.Resume.TaskID == r.TaskID && options.Resume.InstanceID == r.InstanceID && options.Resume.AttachMode == options.Mode && options.Resume.Size == size {
		resume = &ipc.ResumeCursor{Seq: options.Resume.Seq, Epoch: options.Resume.DeltaEpoch}
	}
	session, err := ipc.ConnectAttachmentWithOptions(ctx, state, r, &size, options.Mode, ipc.AttachRequest{
		Resume:          resume,
		BurstLimitBytes: preferences.BurstLimitKB * 1024,
	})
	if err != nil {
		return AttachResult{}, fmt.Errorf("%w: %w", ErrConnect, err)
	}
	defer session.Close()

	hasSnapshot := slices.Contains(session.Welcome.Capabilities, protocol.SnapshotCapability)
	hasAltScreenState := slices.Contains(session.Welcome.Capabilities, protocol.AltScreenStateCapability)
	hasDeltaReplay := slices.Contains(session.Welcome.Capabilities, protocol.DeltaReplayCapability)
	var restore *recovery
	if !hasSnapshot {
		cached, _ := repository.LoadTerminalModes(r.TaskID)
		restore = newRecovery(r, cached)
		if err := restore.inspect(repository); err != nil {
			return AttachResult{}, fmt.Errorf("recover terminal modes: %w", err)
		}
		_ = repository.SaveTerminalModes(restore.modes)
	}

	locale := i18n.New(preferences.Language)
	identity := newIdentity(record.Spec, locale, size, options.NoEscape)
	readOnly := session.Welcome.AttachMode == protocol.AttachReadOnly
	var sizeOwner atomic.Bool
	// Older brokers have no size-owner field and retain the exclusive semantics.
	sizeOwner.Store(session.Welcome.AttachMode == "" || session.Welcome.SizeOwner)

	sharedLabel := ""
	if session.Welcome.AttachMode == protocol.AttachShared {
		if session.Welcome.Writers > 1 || (session.Welcome.Writers == 0 && !session.Welcome.SizeOwner) {
			sharedLabel = locale.Text("mode_" + protocol.AttachShared)
			identity = identity.withMode(sharedLabel, size)
		}
	} else if session.Welcome.AttachMode != "" && session.Welcome.AttachMode != protocol.AttachExclusive {
		label := locale.Text("mode_" + session.Welcome.AttachMode)
		identity = identity.withMode(label, size)
	}

	var result AttachResult
	var submittedInput bool
	var touchedMain bool
	seq := session.Welcome.Seq
	skip := session.Welcome.SnapshotBytes
	var resized atomic.Bool
	titleActive := false
	altTracker := newAltScreenTracker()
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
		// Keep client-side frame buffering compact (4 × 32 KiB = 128 KiB) so slow
		// SSH links apply backpressure promptly to the broker's burst resync queue.
		frames := make(chan Incoming, 4)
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
			if restore != nil && restore.inspect(repository) == nil {
				_ = repository.SaveTerminalModes(restore.modes)
			}
		}()
		if err := writeTTY(attachCtx, fd, []byte(identity.start())); err != nil {
			return err
		}
		titleActive = true
		var pending []Incoming
		if restore != nil {
			touchedMain = true
			if session.Welcome.Replay != "initial" {
				prefix := []byte(restore.prefix())
				altTracker.Feed(prefix)
				if err := writeTTY(attachCtx, fd, prefix); err != nil {
					return err
				}
			}
			if err := writeTTY(attachCtx, fd, []byte(identity.banner())); err != nil {
				return err
			}
			if err := writeTTY(attachCtx, fd, []byte(restore.rendition())); err != nil {
				return err
			}
			if session.Welcome.Replay != "initial" && restore.fullscreen() && sizeOwner.Load() {
				pending, err = Repaint(attachCtx, session.Send, frames, size, 2*time.Second)
				if err != nil {
					return err
				}
			}
		} else if session.Welcome.Replay == "delta" {
			// Incremental resume of the main-screen session already rendered on
			// this terminal: preserve existing screen/scrollback without flicker.
			touchedMain = true
		} else if hasAltScreenState {
			if !session.Welcome.AltScreen {
				touchedMain = true
				if options.FromTUI || session.Welcome.Replay == "snapshot" {
					// Clear viewport (2J) BEFORE scrollback (3J) so terminals
					// that push cleared lines into scrollback also erase them.
					if err := writeTTY(attachCtx, fd, []byte("\x1b[H\x1b[2J\x1b[3J")); err != nil {
						return err
					}
				}
				if err := writeTTY(attachCtx, fd, []byte(identity.banner())); err != nil {
					return err
				}
			}
		} else if session.Welcome.Replay == "snapshot" {
			// Older snapshot broker without alt-screen state: inspect the first
			// already-queued snapshot frame before deciding whether to clear.
			select {
			case <-attachCtx.Done():
				return attachCtx.Err()
			case first, ok := <-frames:
				if ok {
					pending = append(pending, first)
					if first.Err == nil && first.Frame.Kind == protocol.Output && !startsWithAltScreen(first.Frame.Payload) {
						touchedMain = true
						if err := writeTTY(attachCtx, fd, []byte("\x1b[H\x1b[2J\x1b[3J")); err != nil {
							return err
						}
						if err := writeTTY(attachCtx, fd, []byte(identity.banner())); err != nil {
							return err
						}
					}
				}
			}
		} else {
			touchedMain = true
			if options.FromTUI {
				if err := writeTTY(attachCtx, fd, []byte("\x1b[H\x1b[2J\x1b[3J")); err != nil {
					return err
				}
			}
			if err := writeTTY(attachCtx, fd, []byte(identity.banner())); err != nil {
				return err
			}
		}

		wg.Go(func() {
			decoder := EscapeDecoder{Disable: options.NoEscape}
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
						if err := session.Send(protocol.Frame{Kind: protocol.Input, Payload: data}); err != nil {
							events <- event{err: err}
							return
						}
						submittedInput = submittedInput || bytes.ContainsAny(data, "\r\n")
					}
					if detach {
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
			currentSharedLabel := sharedLabel
			progress := newSnapshotProgress(session.Welcome.Replay, session.Welcome.SnapshotBytes)
			if start := progress.startSeq(); len(start) > 0 {
				if err := writeTTY(attachCtx, fd, start); err != nil {
					events <- event{err: err}
					return
				}
			}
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
					n := uint64(len(frame.Payload))
					snapPart := min(skip, n)
					if skip >= n {
						skip -= n
					} else {
						seq += n - skip
						skip = 0
					}
					altTracker.Feed(frame.Payload)
					if !altTracker.Active() && len(frame.Payload) > 0 {
						touchedMain = true
					}
					if snapPart > 0 && progress != nil && progress.active {
						if err := progress.writeChunk(frame.Payload[:snapPart], func(p []byte) error {
							return writeTTY(attachCtx, fd, p)
						}); err != nil {
							events <- event{err: err}
							return
						}
						if snapPart < n {
							if err := writeTTY(attachCtx, fd, frame.Payload[snapPart:]); err != nil {
								events <- event{err: err}
								return
							}
						}
					} else if err := writeTTY(attachCtx, fd, frame.Payload); err != nil {
						events <- event{err: err}
						return
					}
				case protocol.Exit:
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
					if errors.As(err, &remote) && remote.Code == "taken_over" {
						err = errors.New(locale.Text("taken_over"))
					}
					events <- event{err: err}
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
						if !readOnly && session.Welcome.AttachMode == protocol.AttachShared {
							nextLabel := ""
							if notice.Writers > 1 || (notice.Writers == 0 && !notice.SizeOwner) {
								nextLabel = locale.Text("mode_" + protocol.AttachShared)
							}
							if nextLabel != currentSharedLabel {
								currentSharedLabel = nextLabel
								if err := writeTTY(attachCtx, fd, []byte(identity.titleForMode(nextLabel))); err != nil {
									events <- event{err: err}
									return
								}
							}
						}
						if notice.SizeOwner && !wasOwner && !readOnly {
							if err := session.Send(ipc.JSON(protocol.Resize, CurrentSize(tty))); err != nil {
								events <- event{err: err}
								return
							}
						}
					case "refresh":
						if restore != nil && !readOnly && sizeOwner.Load() && restore.inspect(repository) == nil && restore.fullscreen() {
							redraw, err := Repaint(attachCtx, session.Send, frames, CurrentSize(tty), 2*time.Second)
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
			const resizeDebounce = 150 * time.Millisecond
			runResizeLoop(attachCtx, readOnly, resizeDebounce, resize, func() {
				cur := CurrentSize(tty)
				if cur != size {
					resized.Store(true)
				}
				_ = session.Send(ipc.JSON(protocol.Resize, cur))
			})
		})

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
	result.TouchedMain = touchedMain
	sameSize := session.Welcome.Size == nil || *session.Welcome.Size == size
	if err == nil && result.Detached && hasDeltaReplay && touchedMain && !altTracker.Active() && skip == 0 && !resized.Load() && sameSize && CurrentSize(tty) == size {
		result.MainCursor = MainSessionCursor{
			Valid:      true,
			TaskID:     r.TaskID,
			InstanceID: r.InstanceID,
			AttachMode: options.Mode,
			Seq:        seq,
			DeltaEpoch: session.Welcome.DeltaEpoch,
			Size:       size,
		}
	}
	// termios restoration must precede this ANSI cleanup. TUI will start only after
	// all readers exit. Only emit ?1049l when the attached session actually left
	// the terminal in alternate screen; emitting ?1049l on the main screen triggers
	// DECRC in xterm-compatible terminals and jumps the cursor back up into history.
	cleanupErr := resetModes(output, altTracker.Active())
	if titleActive {
		_, titleErr := io.WriteString(output, restoreWindowTitle)
		cleanupErr = errors.Join(cleanupErr, titleErr)
	}
	if result.Detached && !options.FromTUI {
		_, detachErr := io.WriteString(output, identity.detached(locale))
		cleanupErr = errors.Join(cleanupErr, detachErr)
	}
	return result, errors.Join(err, cleanupErr)
}

func ResetModes(output io.Writer) error {
	return resetModes(output, true)
}

func runResizeLoop(ctx context.Context, readOnly bool, delay time.Duration, resize <-chan os.Signal, send func()) {
	if !readOnly {
		send()
	}
	var timer *time.Timer
	var fire <-chan time.Time
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return
		case <-resize:
			if readOnly {
				continue
			}
			if timer == nil {
				timer = time.NewTimer(delay)
			} else {
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				timer.Reset(delay)
			}
			fire = timer.C
		case <-fire:
			fire = nil
			send()
		}
	}
}

const (
	snapshotProgressThreshold = 8 * 1024
	snapshotProgressSlice     = 8 * 1024
	clearTabProgress          = "\x1b]9;4;0\x07"
)

type snapshotProgress struct {
	total   uint64
	sent    uint64
	lastPct int
	active  bool
}

func newSnapshotProgress(replay string, total uint64) *snapshotProgress {
	if replay != "snapshot" || total < snapshotProgressThreshold {
		return nil
	}
	return &snapshotProgress{total: total, lastPct: -1}
}

func (p *snapshotProgress) startSeq() []byte {
	if p == nil || p.active {
		return nil
	}
	p.active = true
	p.lastPct = 0
	return []byte("\x1b]9;4;1;0\x07")
}

func (p *snapshotProgress) writeChunk(chunk []byte, write func([]byte) error) error {
	if p == nil || !p.active {
		return write(chunk)
	}
	for len(chunk) > 0 {
		step := min(len(chunk), snapshotProgressSlice)
		if step < len(chunk) {
			if nl := bytes.LastIndexByte(chunk[:step], '\n'); nl >= 0 {
				step = nl + 1
			}
		}
		piece := chunk[:step]
		chunk = chunk[step:]
		if err := write(piece); err != nil {
			return err
		}
		p.sent = min(p.total, p.sent+uint64(len(piece)))
		// Only inject OSC 9;4 at guaranteed GroundState boundaries: right after
		// a newline or at the very end of the snapshot (never mid-CSI/UTF-8).
		if p.sent >= p.total {
			p.active = false
			p.lastPct = 100
			if err := write([]byte("\x1b]9;4;1;100\x07" + clearTabProgress)); err != nil {
				return err
			}
			continue
		}
		if piece[len(piece)-1] == '\n' {
			pct := min(99, int((p.sent*100)/p.total))
			if pct > p.lastPct {
				p.lastPct = pct
				if err := write([]byte(fmt.Sprintf("\x1b]9;4;1;%d\x07", pct))); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func startsWithAltScreen(p []byte) bool {
	p = bytes.TrimPrefix(p, []byte("\x1b[?2026h"))
	return bytes.HasPrefix(p, []byte("\x1b[?1049h")) || bytes.HasPrefix(p, []byte("\x1b[?1047h")) || bytes.HasPrefix(p, []byte("\x1b[?47h"))
}

func resetModes(output io.Writer, leaveAltScreen bool) error {
	seq := "\x1b[?2026l" + clearTabProgress + "\x1b[0m\x1b[?9l\x1b[?1000l\x1b[?1001l\x1b[?1002l\x1b[?1003l\x1b[?1005l\x1b[?1006l\x1b[?1015l\x1b[?1016l\x1b[?1004l\x1b[?2004l\x1b[?1l\x1b>\x1b[4l\x1b[?7h\x1b[<u\x1b[>4;0m"
	if leaveAltScreen {
		seq += "\x1b[?1049l"
	}
	seq += "\x1b[0 q\x1b[?25h"
	_, err := io.WriteString(output, seq)
	return err
}

// altScreenTracker passively observes outgoing session bytes to track whether
// the terminal is currently in an alternate screen buffer without altering output.
type altScreenTracker struct {
	mu     sync.Mutex
	parser *ansi.Parser
	active bool
}

func newAltScreenTracker() *altScreenTracker {
	t := &altScreenTracker{}
	p := ansi.NewParser()
	p.SetDataSize(1)
	p.SetHandler(ansi.Handler{
		HandleEsc: func(cmd ansi.Cmd) {
			if cmd.Prefix() == 0 && cmd.Intermediate() == 0 && cmd.Final() == 'c' {
				t.active = false
			}
		},
		HandleCsi: func(cmd ansi.Cmd, params ansi.Params) {
			if cmd.Prefix() != '?' || cmd.Intermediate() != 0 || (cmd.Final() != 'h' && cmd.Final() != 'l') {
				return
			}
			set := cmd.Final() == 'h'
			params.ForEach(0, func(_ int, mode int, more bool) {
				if more {
					return
				}
				if mode == 47 || mode == 1047 || mode == 1049 {
					t.active = set
				}
			})
		},
	})
	t.parser = p
	return t
}

func (t *altScreenTracker) Feed(p []byte) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for i := 0; i < len(p); {
		if t.parser.State() == parser.GroundState {
			esc := bytes.IndexByte(p[i:], 0x1b)
			csi := bytes.IndexByte(p[i:], 0x9b)
			next := esc
			if csi >= 0 && (next < 0 || csi < next) {
				next = csi
			}
			if next < 0 {
				return
			}
			i += next
		}
		t.parser.Advance(p[i])
		i++
	}
}

func (t *altScreenTracker) Active() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.active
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
