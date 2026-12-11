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

	"github.com/raywcm/taskdock/internal/protocol"
)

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
}

const tmuxQueryTimeout = 400 * time.Millisecond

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
		out = append(out, TmuxSession{
			ID:         strings.TrimSpace(parts[0]),
			Name:       name,
			CreatedAt:  createdAt,
			ActivityAt: activityAt,
			Windows:    windows,
			Attached:   attached,
			Command:    strings.TrimSpace(parts[6]),
			Dir:        strings.TrimSpace(parts[7]),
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

func (m *Manager) ListTmuxSessions(ctx context.Context) []TmuxSession {
	if _, err := exec.LookPath("tmux"); err != nil {
		return nil
	}
	qctx, cancel := context.WithTimeout(ctx, tmuxQueryTimeout)
	defer cancel()
	format := "#{session_id}\t#{session_name}\t#{session_created}\t#{session_windows}\t#{session_attached}\t#{session_activity}\t#{pane_current_command}\t#{pane_current_path}"
	out, err := exec.CommandContext(qctx, "tmux", "list-sessions", "-F", format).Output()
	if err != nil {
		return nil
	}
	return parseTmuxSessions(string(out))
}

func captureTmuxPreview(ctx context.Context, name string, maxLines int) ([]string, error) {
	if maxLines <= 0 {
		maxLines = 200
	}
	qctx, cancel := context.WithTimeout(ctx, tmuxQueryTimeout)
	defer cancel()
	out, err := exec.CommandContext(qctx, "tmux", "capture-pane", "-e", "-p", "-S", "-200", "-t", name).Output()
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

func (m *Manager) SubscribeTmuxPreview(ctx context.Context, name string, rows int) (<-chan protocol.PreviewMessage, error) {
	if strings.TrimSpace(name) == "" {
		return nil, errors.New("tmux session name is required")
	}
	maxLines := min(200, max(1, rows))
	out := make(chan protocol.PreviewMessage, 1)
	go func() {
		defer close(out)
		var last []byte
		emit := func() {
			lines, err := captureTmuxPreview(ctx, name, maxLines)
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

func (m *Manager) RenameTmuxSession(ctx context.Context, oldName, newName string) error {
	newName = strings.TrimSpace(newName)
	if newName == "" {
		return errors.New("session name cannot be empty")
	}
	qctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if out, err := exec.CommandContext(qctx, "tmux", "rename-session", "-t", oldName, newName).CombinedOutput(); err != nil {
		msg := strings.TrimSpace(string(out))
		if msg != "" {
			return errors.New(msg)
		}
		return err
	}
	return nil
}

func (m *Manager) KillTmuxSession(ctx context.Context, name string) error {
	qctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if out, err := exec.CommandContext(qctx, "tmux", "kill-session", "-t", name).CombinedOutput(); err != nil {
		msg := strings.TrimSpace(string(out))
		if msg != "" {
			return errors.New(msg)
		}
		return err
	}
	return nil
}
