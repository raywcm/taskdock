package terminal

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

// AttachTmux hands the controlling TTY natively to `tmux attach-session`.
// When target is "session:window_index", tmux first selects that window before
// attaching so the user lands directly on the chosen tmux tab.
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
	session := target
	if before, after, ok := strings.Cut(target, ":"); ok {
		session = strings.TrimSpace(before)
		if session == "" {
			return errors.New("tmux session name is required")
		}
		if strings.TrimSpace(after) != "" {
			sel := exec.CommandContext(ctx, "tmux", "select-window", "-t", "="+target)
			sel.Env = env
			_ = sel.Run()
		}
	}
	cmd := exec.CommandContext(ctx, "tmux", "attach-session", "-t", "="+session)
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
