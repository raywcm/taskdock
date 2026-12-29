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
	"strings"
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
	Detached     bool
	SwitchPrev   bool
	ExitCode     int
	TouchedMain  bool
	MainCursor   MainSessionCursor
	UnreadInput  []byte
	RecentScroll bool

	submittedInput bool
}

var ErrConnect = errors.New("could not attach to broker")

type AttachOptions struct {
	NoEscape        bool
	NoStatus        bool // Retained for CLI flag compatibility; native forwarding is always used.
	FromTUI         bool
	AllowSwitchPrev bool
	Mode            string
	Resume          MainSessionCursor
	SyncOutput      bool
	SyncHeld        bool
	FullHistory     bool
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

func currentValidSize(input *os.File) (task.Size, bool) {
	w, err := unix.IoctlGetWinsize(int(input.Fd()), unix.TIOCGWINSZ)
	if err != nil || w.Row == 0 || w.Col == 0 {
		return task.Size{}, false
	}
	return task.Size{Rows: w.Row, Cols: w.Col}, true
}

// AttachWithOptions opens a separate tty and joins its reader before returning.
// This prevents it from consuming input intended for the next TUI.
func AttachWithOptions(ctx context.Context, state string, record task.Record, input, output *os.File, options AttachOptions) (AttachResult, error) {
	return attachOnce(ctx, state, record, input, output, options)
}

func attachOnce(ctx context.Context, state string, record task.Record, input, output *os.File, options AttachOptions) (AttachResult, error) {
	releaseHeldSync := func() {
		if options.SyncHeld && output != nil {
			_, _ = io.WriteString(output, "\x1b[?2026l")
			options.SyncHeld = false
		}
	}
	if record.Runtime == nil {
		releaseHeldSync()
		return AttachResult{}, errors.New("task has not started")
	}
	r := *record.Runtime
	if !term.IsTerminal(int(input.Fd())) || !term.IsTerminal(int(output.Fd())) {
		releaseHeldSync()
		return AttachResult{}, errors.New("attach requires an interactive terminal")
	}
	inTTY, outTTY, closeTTY, err := openAttachTTY(input, output)
	if err != nil {
		releaseHeldSync()
		return AttachResult{}, err
	}
	defer closeTTY()
	size := CurrentSize(outTTY)
	repository, err := store.Open(state)
	if err != nil {
		releaseHeldSync()
		return AttachResult{}, err
	}
	preferences, settingsErr := repository.Settings()
	if settingsErr != nil {
		preferences = config.Defaults()
	}
	var resume *ipc.ResumeCursor
	if !options.FullHistory && options.Resume.Valid && options.Resume.TaskID == r.TaskID && options.Resume.InstanceID == r.InstanceID && options.Resume.AttachMode == options.Mode && options.Resume.Size == size {
		resume = &ipc.ResumeCursor{Seq: options.Resume.Seq, Epoch: options.Resume.DeltaEpoch}
	}
	burstBytes := preferences.BurstLimitKB * 1024
	replayBytes := preferences.EffectiveSwitchLimitKB() * 1024
	if options.FullHistory {
		replayBytes = burstBytes
	}
	session, err := ipc.ConnectAttachmentWithOptions(ctx, state, r, &size, options.Mode, ipc.AttachRequest{
		Resume:           resume,
		BurstLimitBytes:  burstBytes,
		ReplayLimitBytes: replayBytes,
		TwoPhaseSnapshot: options.SyncOutput,
	})
	if err != nil {
		releaseHeldSync()
		return AttachResult{}, fmt.Errorf("%w: %w", ErrConnect, err)
	}
	defer session.Close()

	hasSnapshot := slices.Contains(session.Welcome.Capabilities, protocol.SnapshotCapability)
	hasAltScreenState := slices.Contains(session.Welcome.Capabilities, protocol.AltScreenStateCapability)
	hasDeltaReplay := slices.Contains(session.Welcome.Capabilities, protocol.DeltaReplayCapability)
	hasExpandHistory := slices.Contains(session.Welcome.Capabilities, protocol.ExpandHistoryCapability)
	var restore *recovery
	if !hasSnapshot {
		cached, _ := repository.LoadTerminalModes(r.TaskID)
		restore = newRecovery(r, cached)
		if err := restore.inspect(repository); err != nil {
			releaseHeldSync()
			return AttachResult{}, fmt.Errorf("recover terminal modes: %w", err)
		}
		_ = repository.SaveTerminalModes(restore.modes)
	}

	locale := i18n.New(preferences.Language)
	specForIdentity := record.Spec
	dynamicTitle := ""
	if record.Resources != nil && strings.TrimSpace(record.Resources.AgentTitle) != "" {
		dynamicTitle = strings.TrimSpace(record.Resources.AgentTitle)
	} else if strings.TrimSpace(r.Title) != "" {
		dynamicTitle = strings.TrimSpace(r.Title)
	}
	if dynamicTitle != "" && dynamicTitle != specForIdentity.Name {
		specForIdentity.Name = "[" + specForIdentity.Name + "] " + dynamicTitle
	}
	identity := newIdentity(specForIdentity, locale, size, options.NoEscape)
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
	var expandInFlight bool
	var needBackfillPrelude bool
	seq := session.Welcome.Seq
	skip := session.Welcome.SnapshotBytes
	vpLeft := session.Welcome.ViewportBytes
	if session.Welcome.Replay != "snapshot" || session.Welcome.AltScreen || vpLeft >= skip {
		vpLeft = 0
	}
	curEpoch := session.Welcome.DeltaEpoch
	curSize := size
	if session.Welcome.Size != nil {
		curSize = *session.Welcome.Size
	}
	var resized atomic.Bool
	titleActive := false
	altTracker := newAltScreenTracker()
	err = WithRaw(inTTY, func() error {
		attachCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		inFD := int(inTTY.Fd())
		outFD := int(outTTY.Fd())
		if err := unix.SetNonblock(inFD, true); err != nil {
			return err
		}
		if outFD != inFD {
			if err := unix.SetNonblock(outFD, true); err != nil {
				return err
			}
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
		var pending []Incoming
		if restore != nil {
			var legacyPrelude bytes.Buffer
			legacyPrelude.WriteString(identity.start())
			if options.SyncHeld {
				legacyPrelude.WriteString("\x1b[?2026l")
			}
			if err := writeTTY(attachCtx, outFD, legacyPrelude.Bytes()); err != nil {
				return err
			}
			titleActive = true
			touchedMain = true
			if session.Welcome.Replay != "initial" {
				prefix := []byte(restore.prefix())
				altTracker.Feed(prefix)
				if err := writeTTY(attachCtx, outFD, prefix); err != nil {
					return err
				}
			}
			if err := writeTTY(attachCtx, outFD, []byte(identity.banner())); err != nil {
				return err
			}
			if err := writeTTY(attachCtx, outFD, []byte(restore.rendition())); err != nil {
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
			var prelude bytes.Buffer
			prelude.WriteString(identity.start())
			if options.SyncHeld && session.Welcome.SnapshotBytes == 0 {
				prelude.WriteString("\x1b[?2026l")
			}
			if err := writeTTY(attachCtx, outFD, prelude.Bytes()); err != nil {
				return err
			}
			titleActive = true
			touchedMain = true
		} else if hasAltScreenState {
			if !session.Welcome.AltScreen {
				touchedMain = true
				var prelude bytes.Buffer
				prelude.WriteString(identity.start())
				if options.FromTUI || session.Welcome.Replay == "snapshot" {
					// Begin Synchronized Output before clearing so terminals
					// never flash a blank screen or floating banner while the
					// snapshot frames stream in. The snapshot itself emits
					// ?2026l once complete.
					prelude.WriteString("\x1b[?2026h\x1b[?6l\x1b[r\x1b[?25l")
					// Clear viewport (2J) BEFORE scrollback (3J) so terminals
					// that push cleared lines into scrollback also erase them.
					prelude.WriteString("\x1b[H\x1b[2J\x1b[3J")
					if vpLeft == 0 {
						prelude.WriteString(identity.banner())
					}
					if session.Welcome.Replay != "snapshot" || session.Welcome.SnapshotBytes == 0 {
						prelude.WriteString("\x1b[?25h\x1b[?2026l")
					}
				} else {
					prelude.WriteString(identity.banner())
					if options.SyncHeld {
						prelude.WriteString("\x1b[?2026l")
					}
				}
				if err := writeTTY(attachCtx, outFD, prelude.Bytes()); err != nil {
					return err
				}
				titleActive = true
			} else {
				var prelude bytes.Buffer
				prelude.WriteString(identity.start())
				if options.SyncHeld && (session.Welcome.Replay != "snapshot" || session.Welcome.SnapshotBytes == 0) {
					prelude.WriteString("\x1b[?2026l")
				}
				if err := writeTTY(attachCtx, outFD, prelude.Bytes()); err != nil {
					return err
				}
				titleActive = true
			}
		} else if session.Welcome.Replay == "snapshot" {
			if err := writeTTY(attachCtx, outFD, []byte(identity.start())); err != nil {
				return err
			}
			titleActive = true
			// Older snapshot broker without alt-screen state: skip any initial
			// role notices and inspect the first snapshot output frame before
			// deciding whether to clear the main screen.
			for {
				select {
				case <-attachCtx.Done():
					return attachCtx.Err()
				case first, ok := <-frames:
					if !ok {
						break
					}
					pending = append(pending, first)
					if first.Err != nil || first.Frame.Kind != protocol.Notice {
						if first.Err == nil && first.Frame.Kind == protocol.Output && !startsWithAltScreen(first.Frame.Payload) {
							touchedMain = true
							var prelude bytes.Buffer
							prelude.WriteString("\x1b[?2026h\x1b[?6l\x1b[r\x1b[?25l\x1b[H\x1b[2J\x1b[3J")
							prelude.WriteString(identity.banner())
							if err := writeTTY(attachCtx, outFD, prelude.Bytes()); err != nil {
								return err
							}
						} else if options.SyncHeld && session.Welcome.SnapshotBytes == 0 {
							if err := writeTTY(attachCtx, outFD, []byte("\x1b[?2026l")); err != nil {
								return err
							}
						}
						goto snapshotInspected
					}
				}
			}
		snapshotInspected:
		} else {
			touchedMain = true
			var prelude bytes.Buffer
			prelude.WriteString(identity.start())
			if options.FromTUI {
				prelude.WriteString("\x1b[?2026h\x1b[H\x1b[2J\x1b[3J")
				prelude.WriteString(identity.banner())
				prelude.WriteString("\x1b[?2026l")
			} else {
				prelude.WriteString(identity.banner())
			}
			if err := writeTTY(attachCtx, outFD, prelude.Bytes()); err != nil {
				return err
			}
			titleActive = true
		}

		wg.Go(func() {
			decoder := EscapeDecoder{Disable: options.NoEscape}
			if hasExpandHistory {
				decoder.OnExpand = func() {
					_ = session.Send(ipc.JSON(protocol.Expand, protocol.ExpandMessage{LimitBytes: burstBytes}))
				}
			}
			var switchPrev bool
			if options.AllowSwitchPrev {
				decoder.OnSwitchPrev = func() {
					switchPrev = true
				}
			}
			buf := make([]byte, 32*1024)
			var deadline time.Time
			var scrolls scrollTracker
			for {
				n, readErr := readTTYUntil(attachCtx, inFD, buf, deadline)
				var data []byte
				var detach bool
				if errors.Is(readErr, os.ErrDeadlineExceeded) {
					data = decoder.Flush()
					readErr = nil
				} else if n > 0 {
					scrolls.observe(buf[:n], time.Now())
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
						var rem []byte
						if options.FromTUI && len(decoder.Remaining) > 0 {
							rem = completeTrailingEscape(attachCtx, inFD, slices.Clone(decoder.Remaining), 50*time.Millisecond)
						}
						now := time.Now()
						scrolls.observe(rem, now)
						recentScroll := scrolls.recent(now)
						if recentScroll {
							// Discard trailing momentum wheel / alternate-scroll bytes so they
							// do not leak into the TUI session list right after Ctrl+Q.
							rem = nil
						}
						events <- event{result: AttachResult{Detached: true, SwitchPrev: switchPrev, UnreadInput: rem, RecentScroll: recentScroll}}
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
					payload := frame.Payload
					n := uint64(len(payload))
					if skip >= n {
						skip -= n
					} else {
						seq += n - skip
						skip = 0
					}
					altTracker.Feed(payload)
					if (!altTracker.Active() || altTracker.TouchedMain()) && len(payload) > 0 {
						touchedMain = true
					}
					if vpLeft > 0 && n > 0 {
						// Two-phase snapshot: finish writing phase 1 (visible
						// viewport ending in ?2026l), let the terminal paint a
						// VSync frame (~35ms, cancelled immediately on Ctrl+Q),
						// then defer phase 2's backfill prelude until phase 2
						// actually arrives so a mid-transition resync never
						// strands the terminal inside ?2026h.
						take := min(vpLeft, n)
						if err := writeTTY(attachCtx, outFD, payload[:take]); err != nil {
							events <- event{err: err}
							return
						}
						vpLeft -= take
						if vpLeft == 0 {
							timer := time.NewTimer(35 * time.Millisecond)
							select {
							case <-attachCtx.Done():
								timer.Stop()
								return
							case <-timer.C:
							}
							needBackfillPrelude = true
							if take < n {
								rest := payload[take:]
								needBackfillPrelude = false
								if err := writePhase2(attachCtx, outFD, identity.banner(), rest); err != nil {
									events <- event{err: err}
									return
								}
							}
						}
						continue
					}
					if needBackfillPrelude {
						needBackfillPrelude = false
						if err := writePhase2(attachCtx, outFD, identity.banner(), payload); err != nil {
							events <- event{err: err}
							return
						}
						continue
					}
					if err := writeTTY(attachCtx, outFD, payload); err != nil {
						events <- event{err: err}
						return
					}
				case protocol.Expand:
					altTracker.Feed(frame.Payload)
					if (!altTracker.Active() || altTracker.TouchedMain()) && len(frame.Payload) > 0 {
						touchedMain = true
					}
					expandInFlight = !bytes.HasSuffix(frame.Payload, []byte("\x1b[?2026l"))
					if err := writeTTY(attachCtx, outFD, frame.Payload); err != nil {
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
						if notice.Size != nil {
							curSize = *notice.Size
						}
						if notice.Resync {
							curEpoch = notice.DeltaEpoch
							seq = notice.Seq
							skip = notice.SnapshotBytes
							vpLeft = 0
							needBackfillPrelude = false
						} else if notice.DeltaEpoch > 0 {
							curEpoch = notice.DeltaEpoch
						}
						wasOwner := sizeOwner.Swap(notice.SizeOwner)
						if !readOnly && session.Welcome.AttachMode == protocol.AttachShared {
							nextLabel := ""
							if notice.Writers > 1 || (notice.Writers == 0 && !notice.SizeOwner) {
								nextLabel = locale.Text("mode_" + protocol.AttachShared)
							}
							if nextLabel != currentSharedLabel {
								currentSharedLabel = nextLabel
								if err := writeTTY(attachCtx, outFD, []byte(identity.titleForMode(nextLabel))); err != nil {
									events <- event{err: err}
									return
								}
							}
						}
						if notice.SizeOwner && !wasOwner && !readOnly {
							if err := session.Send(ipc.JSON(protocol.Resize, CurrentSize(outTTY))); err != nil {
								events <- event{err: err}
								return
							}
						}
					case "refresh":
						if restore != nil && !readOnly && sizeOwner.Load() && restore.inspect(repository) == nil && restore.fullscreen() {
							redraw, err := Repaint(attachCtx, session.Send, frames, CurrentSize(outTTY), 2*time.Second)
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
				cur, ok := currentValidSize(outTTY)
				if !ok {
					return
				}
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
	liveSize := CurrentSize(outTTY)
	sizeSynced := curSize == liveSize && (!resized.Load() || curEpoch > session.Welcome.DeltaEpoch)
	if err == nil && result.Detached && hasDeltaReplay && touchedMain && !altTracker.Active() && skip == 0 && !expandInFlight && !needBackfillPrelude && sizeSynced {
		result.MainCursor = MainSessionCursor{
			Valid:      true,
			TaskID:     r.TaskID,
			InstanceID: r.InstanceID,
			AttachMode: options.Mode,
			Seq:        seq,
			DeltaEpoch: curEpoch,
			Size:       liveSize,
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

// ResetModesForOutput resets terminal modes while emitting ?1049l only if the
// provided output stream left the terminal in the alternate screen buffer.
func ResetModesForOutput(output io.Writer, data []byte) error {
	tracker := newAltScreenTracker()
	tracker.Feed(data)
	return resetModes(output, tracker.Active())
}

// ResetModesMain resets standard terminal input/display modes without leaving
// the main screen, erasing shell content, or emitting Kitty-only CSI '<' bytes
// that non-Kitty terminals print literally.
func ResetModesMain(output io.Writer) error {
	_, err := io.WriteString(output, "\x1b[?2026l\x1b[0m\x1b[?9l\x1b[?1000l\x1b[?1001l\x1b[?1002l\x1b[?1003l\x1b[?1005l\x1b[?1006l\x1b[?1015l\x1b[?1016l\x1b[?1004l\x1b[?2004l\x1b[?1l\x1b>\x1b[4l\x1b[20l\x1b[?7h\x1b7\x1b[?6l\x1b[r\x1b8\x1b[?6l\x1b[0 q\x1b[?25h")
	return err
}

// openAttachTTY returns the terminal files to use for raw I/O. It opens a
// separate /dev/tty descriptor only when /dev/tty resolves to the same device
// as input and output (so non-blocking I/O never leaks onto stdin). When there
// is no controlling terminal or stdin/stdout point at a different PTY, it uses
// input and output directly and restores their blocking flags on cleanup.
func openAttachTTY(input, output *os.File) (*os.File, *os.File, func(), error) {
	inInfo, inErr := input.Stat()
	outInfo, outErr := output.Stat()
	if inErr == nil && outErr == nil {
		if tty, err := os.OpenFile("/dev/tty", os.O_RDWR|syscall.O_NOCTTY|syscall.O_NONBLOCK, 0); err == nil {
			if ttyInfo, statErr := tty.Stat(); statErr == nil && os.SameFile(inInfo, ttyInfo) && os.SameFile(outInfo, ttyInfo) {
				return tty, tty, func() { _ = tty.Close() }, nil
			}
			_ = tty.Close()
		}
	}
	inFD := int(input.Fd())
	outFD := int(output.Fd())
	inFlags, inFlagErr := unix.FcntlInt(uintptr(inFD), unix.F_GETFL, 0)
	outFlags, outFlagErr := unix.FcntlInt(uintptr(outFD), unix.F_GETFL, 0)
	cleanup := func() {
		if inFlagErr == nil {
			_ = unix.SetNonblock(inFD, inFlags&unix.O_NONBLOCK != 0)
		}
		if outFD != inFD && outFlagErr == nil {
			_ = unix.SetNonblock(outFD, outFlags&unix.O_NONBLOCK != 0)
		}
	}
	return input, output, cleanup, nil
}

// ClearTerminal resets terminal modes and clears leftover session output and
// scrollback so exiting back to the outer shell leaves a clean screen.
func ClearTerminal(output io.Writer) error {
	if err := resetModes(output, false); err != nil {
		return err
	}
	_, err := io.WriteString(output, "\x1b[r\x1b[H\x1b[2J\x1b[3J")
	return err
}

// scrollTracker detects mouse-wheel sequences and rapid alternate-scroll arrow
// bursts inside an attached session so momentum wheel ticks arriving just after
// Ctrl+Q do not scroll the TUI session list.
type scrollTracker struct {
	lastScrollAt time.Time
	lastArrow    byte
	arrowCount   int
	arrowWindow  time.Time
}

const (
	scrollMomentumWindow = 400 * time.Millisecond
	arrowBurstWindow     = 120 * time.Millisecond
	arrowBurstThreshold  = 4
)

func (s *scrollTracker) recent(now time.Time) bool {
	return !s.lastScrollAt.IsZero() && now.Sub(s.lastScrollAt) <= scrollMomentumWindow
}

func (s *scrollTracker) observe(p []byte, now time.Time) {
	if len(p) == 0 {
		return
	}
	if containsMouseWheel(p) {
		s.lastScrollAt = now
		return
	}
	for i := 0; i+2 < len(p); i++ {
		if p[i] == 0x1b && (p[i+1] == '[' || p[i+1] == 'O') && (p[i+2] == 'A' || p[i+2] == 'B') {
			dir := p[i+2]
			if dir != s.lastArrow || s.arrowWindow.IsZero() || now.Sub(s.arrowWindow) > arrowBurstWindow {
				s.lastArrow = dir
				s.arrowCount = 1
				s.arrowWindow = now
			} else {
				s.arrowCount++
				if s.arrowCount >= arrowBurstThreshold {
					s.lastScrollAt = now
				}
			}
			i += 2
		}
	}
}

func containsMouseWheel(p []byte) bool {
	for i := 0; i < len(p); i++ {
		if p[i] != 0x1b || i+2 >= len(p) || p[i+1] != '[' {
			continue
		}
		// SGR 1006 mouse wheel: ESC [ < 64|65|66|67 ; ... M
		if p[i+2] == '<' {
			j := i + 3
			code := 0
			digits := 0
			for j < len(p) && p[j] >= '0' && p[j] <= '9' {
				code = code*10 + int(p[j]-'0')
				digits++
				j++
			}
			if digits > 0 && j < len(p) && p[j] == ';' && (code&64) != 0 {
				return true
			}
		}
		// X10 / normal mouse wheel: ESC [ M <cb> <cx> <cy> where (cb-32)&64 != 0.
		if p[i+2] == 'M' && i+5 < len(p) {
			cb := p[i+3]
			if cb >= 96 && cb <= 127 {
				return true
			}
		}
	}
	return false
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

func startsWithAltScreen(p []byte) bool {
	p = bytes.TrimPrefix(p, []byte("\x1b[?2026h"))
	return bytes.HasPrefix(p, []byte("\x1b[?1049h")) || bytes.HasPrefix(p, []byte("\x1b[?1047h")) || bytes.HasPrefix(p, []byte("\x1b[?47h"))
}

func writePhase2(ctx context.Context, fd int, banner string, payload []byte) error {
	head := payload[:min(len(payload), 96)]
	if startsWithAltScreen(payload) || bytes.Contains(head, []byte("\x1b[2J\x1b[3J")) {
		return writeTTY(ctx, fd, payload)
	}
	var buf bytes.Buffer
	buf.Grow(len(banner) + len(payload) + 40)
	buf.WriteString("\x1b[?2026h\x1b[?6l\x1b[r\x1b[?25l\x1b[H\x1b[2J\x1b[3J")
	buf.WriteString(banner)
	buf.Write(payload)
	return writeTTY(ctx, fd, buf.Bytes())
}

func resetModes(output io.Writer, leaveAltScreen bool) error {
	seq := "\x1b[?2026l\x1b[0m\x1b[?9l\x1b[?1000l\x1b[?1001l\x1b[?1002l\x1b[?1003l\x1b[?1005l\x1b[?1006l\x1b[?1015l\x1b[?1016l\x1b[?1004l\x1b[?2004l\x1b[?1l\x1b>\x1b[4l\x1b[20l\x1b[?7h\x1b[<u\x1b[>4;0m"
	if leaveAltScreen {
		seq += "\x1b[?6l\x1b[r\x1b[?1049l"
	}
	// Reset scroll margins and DECOM on the active screen without losing cursor position.
	seq += "\x1b7\x1b[?6l\x1b[r\x1b8\x1b[?6l\x1b[0 q\x1b[?25h"
	_, err := io.WriteString(output, seq)
	return err
}

// altScreenTracker passively observes outgoing session bytes to track whether
// the terminal is currently in an alternate screen buffer without altering output.
type altScreenTracker struct {
	mu          sync.Mutex
	parser      *ansi.Parser
	active      bool
	touchedMain bool
}

func newAltScreenTracker() *altScreenTracker {
	t := &altScreenTracker{}
	p := ansi.NewParser()
	p.SetDataSize(1)
	p.SetHandler(ansi.Handler{
		Print: func(rune) {
			if !t.active {
				t.touchedMain = true
			}
		},
		Execute: func(byte) {
			if !t.active {
				t.touchedMain = true
			}
		},
		HandleEsc: func(cmd ansi.Cmd) {
			if cmd.Prefix() == 0 && cmd.Intermediate() == 0 && cmd.Final() == 'c' {
				t.active = false
				t.touchedMain = true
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
			// Fast-skip plain ASCII (< 0x80, != ESC). Never skip bytes >= 0x80 so
			// UTF-8 lead bytes enter Utf8State and continuation byte 0x9B is not
			// misparsed as 8-bit C1 CSI.
			start := i
			for i < len(p) && p[i] < 0x80 && p[i] != 0x1b {
				i++
			}
			if i > start && !t.active {
				t.touchedMain = true
			}
			if i >= len(p) {
				return
			}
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

func (t *altScreenTracker) TouchedMain() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.touchedMain
}

func completeTrailingEscape(ctx context.Context, fd int, rem []byte, timeout time.Duration) []byte {
	if !HasIncompleteEscape(rem) {
		return rem
	}
	deadline := time.Now().Add(timeout)
	var extra [64]byte
	for HasIncompleteEscape(rem) && len(rem) < 512 {
		n, err := readTTYUntil(ctx, fd, extra[:], deadline)
		if n > 0 {
			rem = append(rem, extra[:n]...)
		}
		if err != nil {
			break
		}
	}
	return rem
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
