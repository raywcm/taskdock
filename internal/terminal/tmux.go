package terminal

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// AttachTmux hands the controlling TTY natively to `tmux attach-session`.
// When target is "session:window_index", tmux first selects that window before
// attaching so the user lands directly on the chosen tmux tab. Session names
// containing ':' are resolved to colon-free session IDs first.
func AttachTmux(ctx context.Context, target string, input, output *os.File) error {
	target = strings.TrimSpace(target)
	if target == "" {
		return errors.New("tmux target is required")
	}
	env := make([]string, 0, len(os.Environ()))
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "TMUX=") || strings.HasPrefix(kv, "TMUX_PANE=") {
			continue
		}
		env = append(env, kv)
	}
	session, window := resolveAttachTarget(ctx, env, target)
	if session == "" {
		return errors.New("tmux session name is required")
	}
	if window != "" {
		sel := exec.CommandContext(ctx, "tmux", "select-window", "-t", window)
		sel.Env = env
		_ = sel.Run()
	}
	cmd := exec.CommandContext(ctx, "tmux", "attach-session", "-t", session)
	cmd.Cancel = func() error {
		if cmd.Process != nil {
			return cmd.Process.Signal(syscall.SIGTERM)
		}
		return nil
	}
	cmd.WaitDelay = time.Second
	cmd.Stdin = input
	cmd.Stdout = output
	cmd.Stderr = output
	cmd.Env = env
	err := cmd.Run()
	_ = ResetModesMain(output)
	return err
}

func resolveAttachTarget(ctx context.Context, env []string, target string) (sessionTarget, windowTarget string) {
	qctx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	out, err := exec.CommandContext(qctx, "tmux", "list-sessions", "-F", "#{session_id}|#{session_name}").Output()
	cancel()
	if err == nil {
		var sessions [][2]string
		raw := strings.TrimRight(string(out), "\r\n")
		for _, line := range strings.Split(raw, "\n") {
			id, name, ok := strings.Cut(line, "|")
			if ok && id != "" {
				sessions = append(sessions, [2]string{id, name})
			}
		}
		for _, s := range sessions {
			if s[1] == target {
				return s[0], ""
			}
		}
		if i := strings.LastIndex(target, ":"); i > 0 {
			sessName, win := target[:i], target[i+1:]
			if _, err := strconv.Atoi(win); err == nil {
				for _, s := range sessions {
					if s[1] == sessName {
						return s[0], s[0] + ":" + win
					}
				}
			}
		}
	}
	session := target
	if before, after, ok := strings.Cut(target, ":"); ok {
		session = strings.TrimSpace(before)
		if strings.TrimSpace(after) != "" {
			windowTarget = "=" + target
		}
	}
	if session == "" {
		return "", ""
	}
	if windowTarget == "" {
		return "=" + session, ""
	}
	return "=" + session, windowTarget
}
