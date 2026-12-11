package terminal

import (
	"context"
	"os"
	"os/exec"
	"strings"
)

// AttachTmux hands the controlling TTY natively to `tmux attach-session -t name`.
// It should be invoked inside WithRawPause's pause callback so tmux inherits
// the terminal's normal cooked termios and restores cleanly on Ctrl+B d.
func AttachTmux(ctx context.Context, name string, input, output *os.File) error {
	cmd := exec.CommandContext(ctx, "tmux", "attach-session", "-t", name)
	cmd.Stdin = input
	cmd.Stdout = output
	cmd.Stderr = output
	env := make([]string, 0, len(os.Environ()))
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "TMUX=") || strings.HasPrefix(kv, "TMUX_PANE=") {
			continue
		}
		env = append(env, kv)
	}
	cmd.Env = env
	err := cmd.Run()
	_ = ResetModesMain(output)
	return err
}
