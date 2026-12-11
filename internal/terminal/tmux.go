package terminal

import (
	"context"
	"os"
	"os/exec"
	"strings"
)

// AttachTmux hands the controlling TTY natively to `tmux attach-session`.
// When target is "session:window_index", tmux first selects that window before
// attaching so the user lands directly on the chosen tmux tab.
func AttachTmux(ctx context.Context, target string, input, output *os.File) error {
	env := make([]string, 0, len(os.Environ()))
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "TMUX=") || strings.HasPrefix(kv, "TMUX_PANE=") {
			continue
		}
		env = append(env, kv)
	}
	session := target
	if before, after, ok := strings.Cut(target, ":"); ok && after != "" {
		session = before
		sel := exec.CommandContext(ctx, "tmux", "select-window", "-t", target)
		sel.Env = env
		_ = sel.Run()
	}
	cmd := exec.CommandContext(ctx, "tmux", "attach-session", "-t", session)
	cmd.Stdin = input
	cmd.Stdout = output
	cmd.Stderr = output
	cmd.Env = env
	err := cmd.Run()
	_ = ResetModesMain(output)
	return err
}
