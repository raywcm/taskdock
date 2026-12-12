package service

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/raywcm/taskdock/internal/metrics"
	"github.com/raywcm/taskdock/internal/protocol"
)

// TmuxWindow describes one window (tab) inside a tmux session.
type TmuxWindow struct {
	Index      int
	Name       string
	Active     bool
	ActivityAt time.Time
	Command    string
	Dir        string
	PanePID    int
	PaneTitle  string
	AgentTitle string
}

// TmuxSession describes a live session discovered from the local tmux server.
type TmuxSession struct {
	ID         string
	Name       string
	CreatedAt  time.Time
	ActivityAt time.Time
	Windows    int
	Attached   int
	Command    string
	Dir        string
	PanePID    int
	PaneTitle  string
	AgentTitle string
	WindowList []TmuxWindow
}

const tmuxQueryTimeout = 1500 * time.Millisecond

func isTmuxEmptyError(out []byte, err error) bool {
	if errors.Is(err, exec.ErrNotFound) {
		return true
	}
	msg := strings.ToLower(strings.TrimSpace(string(out)))
	return strings.Contains(msg, "no server running") ||
		strings.Contains(msg, "no sessions") ||
		strings.Contains(msg, "error connecting to") ||
		strings.Contains(msg, "failed to connect to server")
}

func parseTmuxSessions(raw string) []TmuxSession {
	raw = strings.TrimRight(raw, "\r\n")
	if raw == "" {
		return nil
	}
	lines := strings.Split(raw, "\n")
	out := make([]TmuxSession, 0, len(lines))
	for _, line := range lines {
		parts := strings.Split(line, "\t")
		if len(parts) < 8 {
			continue
		}
		name := strings.TrimSpace(parts[1])
		if name == "" {
			continue
		}
		createdSec, _ := strconv.ParseInt(strings.TrimSpace(parts[2]), 10, 64)
		windows, _ := strconv.Atoi(strings.TrimSpace(parts[3]))
		attached, _ := strconv.Atoi(strings.TrimSpace(parts[4]))
		activitySec, _ := strconv.ParseInt(strings.TrimSpace(parts[5]), 10, 64)
		var createdAt, activityAt time.Time
		if createdSec > 0 {
			createdAt = time.Unix(createdSec, 0).UTC()
		}
		if activitySec > 0 {
			activityAt = time.Unix(activitySec, 0).UTC()
		}
		var panePID int
		var paneTitle string
		if len(parts) >= 9 {
			panePID, _ = strconv.Atoi(strings.TrimSpace(parts[8]))
		}
		if len(parts) >= 10 {
			paneTitle = strings.TrimSpace(parts[9])
		}
		out = append(out, TmuxSession{
			ID:         strings.TrimSpace(parts[0]),
			Name:       name,
			CreatedAt:  createdAt,
			ActivityAt: activityAt,
			Windows:    windows,
			Attached:   attached,
			Command:    strings.TrimSpace(parts[6]),
			Dir:        strings.TrimSpace(parts[7]),
			PanePID:    panePID,
			PaneTitle:  paneTitle,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].Name < out[j].Name
	})
	return out
}

func parseTmuxWindows(raw string) map[string][]TmuxWindow {
	raw = strings.TrimRight(raw, "\r\n")
	if raw == "" {
		return nil
	}
	bySession := make(map[string][]TmuxWindow)
	for _, line := range strings.Split(raw, "\n") {
		parts := strings.Split(line, "\t")
		if len(parts) < 7 {
			continue
		}
		sessName := strings.TrimSpace(parts[0])
		if sessName == "" {
			continue
		}
		idx, err := strconv.Atoi(strings.TrimSpace(parts[1]))
		if err != nil {
			continue
		}
		winName := strings.TrimSpace(parts[2])
		active := strings.TrimSpace(parts[3]) == "1"
		cmd := strings.TrimSpace(parts[4])
		dir := strings.TrimSpace(parts[5])
		actSec, _ := strconv.ParseInt(strings.TrimSpace(parts[6]), 10, 64)
		var actAt time.Time
		if actSec > 0 {
			actAt = time.Unix(actSec, 0).UTC()
		}
		var panePID int
		var paneTitle string
		if len(parts) >= 8 {
			panePID, _ = strconv.Atoi(strings.TrimSpace(parts[7]))
		}
		if len(parts) >= 9 {
			paneTitle = strings.TrimSpace(parts[8])
		}
		bySession[sessName] = append(bySession[sessName], TmuxWindow{
			Index:      idx,
			Name:       winName,
			Active:     active,
			ActivityAt: actAt,
			Command:    cmd,
			Dir:        dir,
			PanePID:    panePID,
			PaneTitle:  paneTitle,
		})
	}
	for sess := range bySession {
		sort.Slice(bySession[sess], func(i, j int) bool {
			return bySession[sess][i].Index < bySession[sess][j].Index
		})
	}
	return bySession
}

func (m *Manager) ListTmuxSessions(ctx context.Context) ([]TmuxSession, error) {
	if _, err := exec.LookPath("tmux"); err != nil {
		return nil, nil
	}
	qctx, cancel := context.WithTimeout(ctx, tmuxQueryTimeout)
	sessFmt := "#{session_id}\t#{session_name}\t#{session_created}\t#{session_windows}\t#{session_attached}\t#{session_activity}\t#{pane_current_command}\t#{pane_current_path}\t#{pane_pid}\t#{pane_title}"
	out, err := exec.CommandContext(qctx, "tmux", "list-sessions", "-F", sessFmt).CombinedOutput()
	cancel()
	if err != nil {
		if isTmuxEmptyError(out, err) {
			return nil, nil
		}
		return nil, err
	}
	sessions := parseTmuxSessions(string(out))
	if len(sessions) == 0 {
		return nil, nil
	}
	wctx, wcancel := context.WithTimeout(ctx, tmuxQueryTimeout)
	winFmt := "#{session_name}\t#{window_index}\t#{window_name}\t#{window_active}\t#{pane_current_command}\t#{pane_current_path}\t#{window_activity}\t#{pane_pid}\t#{pane_title}"
	wout, werr := exec.CommandContext(wctx, "tmux", "list-windows", "-a", "-F", winFmt).CombinedOutput()
	wcancel()
	if werr != nil {
		if isTmuxEmptyError(wout, werr) {
			return nil, nil
		}
		return nil, werr
	}
	bySession := parseTmuxWindows(string(wout))
	for i := range sessions {
		if wins := bySession[sessions[i].Name]; len(wins) > 0 {
			sessions[i].WindowList = wins
			sessions[i].Windows = len(wins)
			for _, w := range wins {
				if w.ActivityAt.After(sessions[i].ActivityAt) {
					sessions[i].ActivityAt = w.ActivityAt
				}
			}
		}
	}
	var targets []metrics.PIDTarget
	for _, s := range sessions {
		if s.PanePID > 0 {
			targets = append(targets, metrics.PIDTarget{RootPID: s.PanePID, Command: s.Command, Dir: s.Dir, StartedAt: s.CreatedAt})
		}
		for _, w := range s.WindowList {
			if w.PanePID > 0 {
				targets = append(targets, metrics.PIDTarget{RootPID: w.PanePID, Command: w.Command, Dir: w.Dir, StartedAt: s.CreatedAt})
			}
		}
	}
	var resolved map[int]string
	if len(targets) > 0 && m.sampler != nil {
		rctx, rcancel := context.WithTimeout(ctx, 800*time.Millisecond)
		resolved = m.sampler.ResolveAgentTitles(rctx, targets)
		rcancel()
	}
	for i := range sessions {
		for j := range sessions[i].WindowList {
			w := &sessions[i].WindowList[j]
			if title := resolved[w.PanePID]; title != "" {
				w.AgentTitle = title
			} else if title := metrics.CleanPaneTitle(w.PaneTitle); title != "" {
				w.AgentTitle = title
			}
		}
		if title := resolved[sessions[i].PanePID]; title != "" {
			sessions[i].AgentTitle = title
		} else if len(sessions[i].WindowList) == 1 && sessions[i].WindowList[0].AgentTitle != "" {
			sessions[i].AgentTitle = sessions[i].WindowList[0].AgentTitle
		} else if title := metrics.CleanPaneTitle(sessions[i].PaneTitle); title != "" {
			sessions[i].AgentTitle = title
		}
	}
	return sessions, nil
}

// exactTmuxTarget anchors a tmux session or session:window target with '=' so
// tmux never falls back to prefix/glob matching (e.g. "dev" hitting "dev-prod")
// and rejects empty targets that would hit the active session.
func exactTmuxTarget(target string) (string, error) {
	target = strings.TrimSpace(target)
	if target == "" {
		return "", errors.New("tmux target is required")
	}
	return "=" + target, nil
}

func captureTmuxPreview(ctx context.Context, target string, maxLines int) ([]string, error) {
	exact, err := exactTmuxTarget(target)
	if err != nil {
		return nil, err
	}
	if maxLines <= 0 {
		maxLines = 200
	}
	qctx, cancel := context.WithTimeout(ctx, tmuxQueryTimeout)
	defer cancel()
	out, err := exec.CommandContext(qctx, "tmux", "capture-pane", "-e", "-p", "-S", "-200", "-t", exact).Output()
	if err != nil {
		return nil, err
	}
	lines := strings.Split(strings.ReplaceAll(string(out), "\r\n", "\n"), "\n")
	for len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) == "" {
		lines = lines[:len(lines)-1]
	}
	if len(lines) > maxLines {
		lines = lines[len(lines)-maxLines:]
	}
	return lines, nil
}

func (m *Manager) SubscribeTmuxPreview(ctx context.Context, target string, rows int) (<-chan protocol.PreviewMessage, error) {
	if strings.TrimSpace(target) == "" {
		return nil, errors.New("tmux target is required")
	}
	maxLines := min(200, max(1, rows))
	out := make(chan protocol.PreviewMessage, 1)
	go func() {
		defer close(out)
		var last []byte
		emit := func() {
			lines, err := captureTmuxPreview(ctx, target, maxLines)
			if err != nil {
				return
			}
			joined := []byte(strings.Join(lines, "\n"))
			if bytes.Equal(joined, last) && last != nil {
				return
			}
			last = joined
			publishLatest(out, protocol.PreviewMessage{Lines: lines})
		}
		emit()
		ticker := time.NewTicker(250 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				emit()
			}
		}
	}()
	return out, nil
}

func (m *Manager) RenameTmuxSession(ctx context.Context, target, newName string) error {
	exact, err := exactTmuxTarget(target)
	if err != nil {
		return err
	}
	newName = strings.TrimSpace(newName)
	if newName == "" {
		return errors.New("session name cannot be empty")
	}
	qctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	subcmd := "rename-session"
	if strings.Contains(target, ":") {
		subcmd = "rename-window"
	}
	if out, err := exec.CommandContext(qctx, "tmux", subcmd, "-t", exact, "--", newName).CombinedOutput(); err != nil {
		msg := strings.TrimSpace(string(out))
		if msg != "" {
			return errors.New(msg)
		}
		return err
	}
	return nil
}

func (m *Manager) KillTmuxSession(ctx context.Context, target string) error {
	exact, err := exactTmuxTarget(target)
	if err != nil {
		return err
	}
	qctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	subcmd := "kill-session"
	if strings.Contains(target, ":") {
		subcmd = "kill-window"
	}
	if out, err := exec.CommandContext(qctx, "tmux", subcmd, "-t", exact).CombinedOutput(); err != nil {
		msg := strings.TrimSpace(string(out))
		if msg != "" {
			return errors.New(msg)
		}
		return err
	}
	return nil
}
