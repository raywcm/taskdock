package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image/color"
	"os"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/raywcm/taskdock/internal/config"
	"github.com/raywcm/taskdock/internal/protocol"
	"github.com/raywcm/taskdock/internal/ptyprocess"
	"github.com/raywcm/taskdock/internal/task"
	"github.com/raywcm/taskdock/internal/vtscreen"
)

// PluginSession represents a live ephemeral PTY process embedded inside a TUI
// plugin tab. Callers can stream rendered frames, forward keyboard input while
// focused, resize in-place, and close cleanly when leaving the tab.
type PluginSession interface {
	Frames() <-chan protocol.PreviewMessage
	Write([]byte) error
	Resize(cols, rows int) error
	Close() error
}

// PluginEnv prepares a clean terminal environment for a tab plugin process.
func PluginEnv(base []string, plugin config.Plugin, colorMode string) []string {
	env := make([]string, 0, len(base)+len(plugin.Env)+4)
	hasTerm := plugin.Env != nil && plugin.Env["TERM"] != ""
	hasColorTerm := plugin.Env != nil && plugin.Env["COLORTERM"] != ""
	hasNoColor := plugin.Env != nil && plugin.Env["NO_COLOR"] != ""
	_, hasColorFGBG := plugin.Env["COLORFGBG"]
	for _, entry := range base {
		key, val, _ := strings.Cut(entry, "=")
		switch key {
		case "TDOCK_SESSION", "TDOCK_NAME", "TDOCK_NAME_FILE", "COLUMNS", "LINES", "COLORFGBG":
			continue
		case "TERM":
			if val == "" {
				continue
			}
			hasTerm = true
		case "COLORTERM":
			if val == "" {
				continue
			}
			hasColorTerm = true
		case "NO_COLOR":
			if val != "" {
				hasNoColor = true
			}
		}
		if plugin.Env != nil {
			if _, overridden := plugin.Env[key]; overridden {
				continue
			}
		}
		env = append(env, entry)
	}
	if !hasTerm {
		env = append(env, "TERM=xterm-256color")
	}
	if !hasColorTerm && !hasNoColor {
		env = append(env, "COLORTERM=truecolor")
	}
	if !hasColorFGBG {
		switch colorMode {
		case "light":
			env = append(env, "COLORFGBG=0;15")
		case "dark":
			env = append(env, "COLORFGBG=15;0")
		}
	}
	for k, v := range plugin.Env {
		if k != "" {
			env = append(env, k+"="+v)
		}
	}
	return env
}

type livePluginSession struct {
	proc    *ptyprocess.Process
	cancel  context.CancelFunc
	frames  chan protocol.PreviewMessage
	resize  chan task.Size
	sigMu   sync.Mutex
	reaping bool
	once    sync.Once
	done    chan struct{}
}

func (s *livePluginSession) signal(sig syscall.Signal) {
	s.sigMu.Lock()
	defer s.sigMu.Unlock()
	if s.reaping {
		return
	}
	_ = ptyprocess.SignalSession(s.proc.PID(), sig)
}

func (s *livePluginSession) beginReap() {
	s.sigMu.Lock()
	s.reaping = true
	s.sigMu.Unlock()
}

func (s *livePluginSession) Frames() <-chan protocol.PreviewMessage { return s.frames }

func (s *livePluginSession) Write(data []byte) error {
	if len(data) == 0 {
		return nil
	}
	_, err := s.proc.Write(data)
	return err
}

func (s *livePluginSession) Resize(cols, rows int) error {
	cols = min(512, max(10, cols))
	rows = min(200, max(2, rows))
	sz := task.Size{Cols: uint16(cols), Rows: uint16(rows)}
	if err := s.proc.Resize(sz); err != nil {
		return err
	}
	select {
	case s.resize <- sz:
	default:
		select {
		case <-s.resize:
		default:
		}
		select {
		case s.resize <- sz:
		default:
		}
	}
	return nil
}

func (s *livePluginSession) Close() error {
	s.once.Do(func() {
		s.cancel()
		s.signal(syscall.SIGTERM)
		_ = s.proc.Close()
	})
	<-s.done
	return nil
}

func osc11Reply(colorMode string, bg color.Color) string {
	if bg != nil {
		r, g, b, _ := bg.RGBA()
		return fmt.Sprintf("\x1b]11;rgb:%04x/%04x/%04x\x07", r, g, b)
	}
	if colorMode == "light" {
		return "\x1b]11;rgb:ffff/ffff/ffff\x07"
	}
	return "\x1b]11;rgb:0000/0000/0000\x07"
}

// OpenPluginSession starts an ephemeral plugin process in a PTY sized to the
// exact tab viewport (cols x rows), streams coalesced vtscreen frames, and
// accepts live keyboard input and in-place resizes until closed.
func (m *Manager) OpenPluginSession(ctx context.Context, plugin config.Plugin, cols, rows int, colorMode string, bg color.Color) (PluginSession, error) {
	if len(plugin.Command) == 0 {
		return nil, errors.New("plugin command is empty")
	}
	cols = min(512, max(10, cols))
	rows = min(200, max(2, rows))
	argv := append([]string(nil), plugin.Command...)
	if plugin.Resolved != "" {
		argv[0] = plugin.Resolved
	}
	dir, err := os.Getwd()
	if err != nil {
		dir = "/"
	}
	env := PluginEnv(os.Environ(), plugin, colorMode)
	proc, err := ptyprocess.StartCommand(argv, dir, env, task.Size{Cols: uint16(cols), Rows: uint16(rows)})
	if err != nil {
		return nil, err
	}

	sctx, cancel := context.WithCancel(ctx)
	sess := &livePluginSession{
		proc:   proc,
		cancel: cancel,
		frames: make(chan protocol.PreviewMessage, 1),
		resize: make(chan task.Size, 1),
		done:   make(chan struct{}),
	}
	bgReply := osc11Reply(colorMode, bg)

	go func() {
		defer cancel()
		defer close(sess.frames)

		defer func() {
			// Signal the session before reaping so the leader PID cannot be
			// recycled yet and any surviving descendants receive SIGTERM.
			sess.signal(syscall.SIGTERM)
			_ = proc.Close()
			sess.beginReap()
			waited := make(chan struct{})
			go func() {
				defer close(waited)
				_, _ = proc.Wait()
			}()
			session := proc.PID()
			killSession := func() {
				// Sweep twice so a child forked during the first scan cannot
				// outlive the cleanup.
				_ = ptyprocess.SignalSession(session, syscall.SIGKILL)
				_ = ptyprocess.SignalSession(session, syscall.SIGKILL)
			}
			select {
			case <-waited:
				// The leader may exit promptly while descendants that ignored
				// TERM/HUP remain in its session.
				killSession()
			case <-time.After(200 * time.Millisecond):
				killSession()
				<-waited
			}
			close(sess.done)
		}()

		stop := context.AfterFunc(sctx, func() {
			sess.signal(syscall.SIGTERM)
			_ = proc.Close()
		})
		defer stop()

		curRows := rows
		var sb []vtscreen.ScrollbackLine
		maxScroll := max(200, rows*2)
		term := vtscreen.NewTerminal(cols, rows,
			func(line vtscreen.ScrollbackLine) {
				sb = append(sb, line)
				if len(sb) > maxScroll {
					sb = append(sb[:0], sb[len(sb)-maxScroll:]...)
				}
			},
			func() { sb = sb[:0] },
			func() {
				if len(sb) > 0 {
					sb[len(sb)-1].Wrapped = false
				}
			},
		)

		chunks := make(chan []byte, 16)
		go func() {
			defer close(chunks)
			buf := make([]byte, 32*1024)
			for {
				n, readErr := proc.Read(buf)
				if n > 0 {
					chunk := append([]byte(nil), buf[:n]...)
					if bytes.Contains(chunk, []byte("\x1b]11;?")) {
						_, _ = proc.Write([]byte(bgReply))
					}
					select {
					case chunks <- chunk:
					case <-sctx.Done():
						return
					}
				}
				if readErr != nil {
					return
				}
			}
		}()

		var lastEncoded []byte
		emit := func() {
			msg := renderVTPreview(term, sb, curRows)
			encoded, err := json.Marshal(msg)
			if err != nil || bytes.Equal(encoded, lastEncoded) {
				return
			}
			lastEncoded = encoded
			publishLatest(sess.frames, msg)
		}

		const coalesce = 33 * time.Millisecond
		var timer *time.Timer
		var timerC <-chan time.Time
		defer func() {
			if timer != nil {
				timer.Stop()
			}
		}()
		schedule := func() {
			if timerC == nil {
				if timer == nil {
					timer = time.NewTimer(coalesce)
				} else {
					timer.Reset(coalesce)
				}
				timerC = timer.C
			}
		}

		for {
			select {
			case <-sctx.Done():
				return
			case sz := <-sess.resize:
				curRows = int(sz.Rows)
				maxScroll = max(200, curRows*2)
				term.Resize(int(sz.Cols), curRows)
				schedule()
			case <-timerC:
				timerC = nil
				emit()
			case chunk, ok := <-chunks:
				if !ok {
					emit()
					return
				}
				term.Write(chunk)
				schedule()
			}
		}
	}()
	return sess, nil
}
