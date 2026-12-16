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

// tmux 3.7c replaces control characters (including TAB) in -F output with '_',
// so fields are separated by a printable delimiter and free-form values are
// escaped with the q: format modifier (backslash-prefixed shell metacharacters).
const tmuxFieldSep = "|"

func splitTmuxFields(line string) []string {
	fields := make([]string, 0, 10)
	var cur strings.Builder
	escaped := false
	for i := 0; i < len(line); i++ {
		c := line[i]
		if escaped {
			cur.WriteByte(c)
			escaped = false
			continue
		}
		switch c {
		case '\\':
			escaped = true
		case '|':
			fields = append(fields, cur.String())
			cur.Reset()
		default:
			cur.WriteByte(c)
		}
	}
	if escaped {
		cur.WriteByte('\\')
	}
	fields = append(fields, cur.String())
	return fields
}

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
		parts := splitTmuxFields(line)
		if len(parts) < 8 {
			continue
		}
		name := parts[1]
		if strings.TrimSpace(name) == "" {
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
			paneTitle = parts[9]
		}
		out = append(out, TmuxSession{
			ID:         strings.TrimSpace(parts[0]),
			Name:       name,
			CreatedAt:  createdAt,
			ActivityAt: activityAt,
			Windows:    windows,
			Attached:   attached,
			Command:    parts[6],
			Dir:        parts[7],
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
		parts := splitTmuxFields(line)
		if len(parts) < 7 {
			continue
		}
		sessName := parts[0]
		if strings.TrimSpace(sessName) == "" {
			continue
		}
		idx, err := strconv.Atoi(strings.TrimSpace(parts[1]))
		if err != nil {
			continue
		}
		winName := parts[2]
		active := strings.TrimSpace(parts[3]) == "1"
		cmd := parts[4]
		dir := parts[5]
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
			paneTitle = parts[8]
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
	sessFmt := strings.Join([]string{
		"#{session_id}",
		"#{q:session_name}",
		"#{session_created}",
		"#{session_windows}",
		"#{session_attached}",
		"#{session_activity}",
		"#{q:pane_current_command}",
		"#{q:pane_current_path}",
		"#{pane_pid}",
		"#{q:pane_title}",
	}, tmuxFieldSep)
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
	winFmt := strings.Join([]string{
		"#{q:session_name}",
		"#{window_index}",
		"#{q:window_name}",
		"#{window_active}",
		"#{q:pane_current_command}",
		"#{q:pane_current_path}",
		"#{window_activity}",
		"#{pane_pid}",
		"#{q:pane_title}",
	}, tmuxFieldSep)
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

type resolvedTmuxTarget struct {
	exact       string
	sessionOnly bool
}

// resolveTmuxTarget maps a display target (session name or session:index) to
// an unambiguous tmux ID target. Session names may legally contain ':', which
// tmux splits in '=' targets, so exact names are matched against list-sessions
// and replaced with the colon-free session ID.
func resolveTmuxTarget(ctx context.Context, target string) (resolvedTmuxTarget, error) {
	target = strings.TrimSpace(target)
	if target == "" {
		return resolvedTmuxTarget{}, errors.New("tmux target is required")
	}
	if strings.HasPrefix(target, "$") || strings.HasPrefix(target, "@") || strings.HasPrefix(target, "%") {
		return resolvedTmuxTarget{exact: target, sessionOnly: !strings.Contains(target, ":")}, nil
	}
	qctx, cancel := context.WithTimeout(ctx, tmuxQueryTimeout)
	out, err := exec.CommandContext(qctx, "tmux", "list-sessions", "-F", "#{session_id}|#{session_name}").Output()
	cancel()
	if err == nil {
		var sessions [][2]string
		raw := strings.TrimRight(string(out), "\r\n")
		for _, line := range strings.Split(raw, "\n") {
			id, name, ok := strings.Cut(line, "|")
			if !ok || id == "" {
				continue
			}
			sessions = append(sessions, [2]string{id, name})
		}
		for _, s := range sessions {
			if s[1] == target {
				return resolvedTmuxTarget{exact: s[0], sessionOnly: true}, nil
			}
		}
		if i := strings.LastIndex(target, ":"); i > 0 {
			sessName, win := target[:i], target[i+1:]
			if _, convErr := strconv.Atoi(win); convErr == nil {
				for _, s := range sessions {
					if s[1] == sessName {
						return resolvedTmuxTarget{exact: s[0] + ":" + win}, nil
					}
				}
			}
		}
	}
	return resolvedTmuxTarget{exact: "=" + target, sessionOnly: !strings.Contains(target, ":")}, nil
}

func captureTmuxPreview(ctx context.Context, target string, maxLines int) ([]string, error) {
	resolved, err := resolveTmuxTarget(ctx, target)
	if err != nil {
		return nil, err
	}
	return captureTmuxPreviewExact(ctx, resolved.exact, maxLines)
}

func captureTmuxPreviewExact(ctx context.Context, exact string, maxLines int) ([]string, error) {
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
	resolved, err := resolveTmuxTarget(ctx, target)
	if err != nil {
		return nil, err
	}
	maxLines := min(200, max(1, rows))
	out := make(chan protocol.PreviewMessage, 1)
	go func() {
		defer close(out)
		var last []byte
		emit := func() {
			lines, err := captureTmuxPreviewExact(ctx, resolved.exact, maxLines)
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
	resolved, err := resolveTmuxTarget(ctx, target)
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
	if !resolved.sessionOnly {
		subcmd = "rename-window"
	}
	if out, err := exec.CommandContext(qctx, "tmux", subcmd, "-t", resolved.exact, "--", newName).CombinedOutput(); err != nil {
		msg := strings.TrimSpace(string(out))
		if msg != "" {
			return errors.New(msg)
		}
		return err
	}
	return nil
}

func (m *Manager) KillTmuxSession(ctx context.Context, target string) error {
	resolved, err := resolveTmuxTarget(ctx, target)
	if err != nil {
		return err
	}
	qctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	subcmd := "kill-session"
	if !resolved.sessionOnly {
		subcmd = "kill-window"
	}
	if out, err := exec.CommandContext(qctx, "tmux", subcmd, "-t", resolved.exact).CombinedOutput(); err != nil {
		msg := strings.TrimSpace(string(out))
		if msg != "" {
			return errors.New(msg)
		}
		return err
	}
	return nil
}
