//go:build linux || darwin

package ptyprocess

import (
	"bytes"
	"errors"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"

	"github.com/raywcm/taskdock/internal/broker"
	"github.com/raywcm/taskdock/internal/task"
)

func TestSessionEnvironmentUsesTrueColorWithSSHXterm(t *testing.T) {
	spec := task.Spec{ID: "new", Name: "work-1"}
	cases := []struct {
		name string
		env  []string
		want []string
	}{
		{"SSH xterm", []string{"TERM=xterm-256color", "TDOCK_SESSION=old", "TDOCK_NAME=old", "COLUMNS=80", "LINES=24"}, []string{"TERM=xterm-256color", "COLORTERM=truecolor"}},
		{"explicit color", []string{"TERM=xterm-256color", "COLORTERM=24bit"}, []string{"TERM=xterm-256color", "COLORTERM=24bit"}},
		{"no color", []string{"TERM=xterm-256color", "NO_COLOR=1"}, []string{"TERM=xterm-256color", "NO_COLOR=1"}},
		{"forced profile", []string{"TERM=xterm-256color", "FORCE_COLOR=0"}, []string{"TERM=xterm-256color", "FORCE_COLOR=0"}},
		{"dumb terminal", []string{"TERM=dumb"}, []string{"TERM=dumb"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			want := append(slices.Clone(c.want), "TDOCK_NAME=work-1", "TDOCK_SESSION=new", "TDOCK_NAME_FILE=/tmp/name")
			if got := sessionEnvironment(c.env, spec, "/tmp/name"); !slices.Equal(got, want) {
				t.Fatalf("environment %q, want %q", got, want)
			}
		})
	}
}

func TestPrepareShellPromptWrapsInteractiveBashAndZsh(t *testing.T) {
	dir := t.TempDir()
	bashArgv, _ := prepareShellPrompt(broker.SpawnOptions{
		Spec:         task.Spec{ID: "id1", Name: "demo"},
		ShellInitDir: dir,
	}, []string{"HOME=" + dir})
	if len(bashArgv) != 0 {
		t.Fatalf("empty command should not wrap: %q", bashArgv)
	}
	bashArgv, _ = prepareShellPrompt(broker.SpawnOptions{
		Spec:         task.Spec{ID: "id1", Name: "demo", Command: []string{"/bin/bash"}},
		ShellInitDir: dir,
	}, []string{"HOME=" + dir})
	if len(bashArgv) != 4 || bashArgv[1] != "--rcfile" || bashArgv[3] != "-i" {
		t.Fatalf("expected bash --rcfile shim, got %q", bashArgv)
	}
	zshDir := t.TempDir()
	zshArgv, zshEnv := prepareShellPrompt(broker.SpawnOptions{
		Spec:         task.Spec{ID: "id2", Name: "demo", Command: []string{"/bin/zsh"}},
		ShellInitDir: zshDir,
	}, []string{"HOME=" + dir, "ZDOTDIR=/custom/zsh"})
	if !slices.Equal(zshArgv, []string{"/bin/zsh"}) {
		t.Fatalf("unexpected zsh argv: %q", zshArgv)
	}
	if v, _ := envLookup(zshEnv, "ZDOTDIR"); v != zshDir {
		t.Fatalf("expected ZDOTDIR=%s, got %q", zshDir, v)
	}
	if v, _ := envLookup(zshEnv, "TDOCK_ORIG_ZDOTDIR"); v != "/custom/zsh" {
		t.Fatalf("expected TDOCK_ORIG_ZDOTDIR=/custom/zsh, got %q", v)
	}
}

func TestShellPromptEncodesOSC7Directory(t *testing.T) {
	for _, tc := range []struct{ shell, init, hook string }{
		{"bash", "bashrc", "__tdock_prompt"},
		{"zsh", ".zshrc", "__tdock_precmd"},
	} {
		t.Run(tc.shell, func(t *testing.T) {
			shell, err := exec.LookPath(tc.shell)
			if err != nil {
				t.Skipf("%s is unavailable", tc.shell)
			}
			home := t.TempDir()
			initDir := filepath.Join(home, "init")
			dir := filepath.Join(home, "d#hash?query%20pct café ")
			if err := os.Mkdir(dir, 0700); err != nil {
				t.Fatal(err)
			}
			_, env := prepareShellPrompt(broker.SpawnOptions{
				Spec:         task.Spec{Command: []string{shell}},
				ShellInitDir: initDir,
			}, []string{"HOME=" + home, "TDOCK_NAME=demo", "HOST=host", "HOSTNAME=host"})
			cmd := exec.Command(shell, "-c", `. "$1"; `+tc.hook, tc.shell, filepath.Join(initDir, tc.init))
			cmd.Dir, cmd.Env = dir, env
			output, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("run prompt: %v: %s", err, output)
			}
			want := "\x1b]7;file://host" + (&url.URL{Path: dir}).EscapedPath() + "\a"
			if string(output) != want {
				t.Fatalf("OSC 7 output = %q, want %q", output, want)
			}
		})
	}
}

// A real PTY test: arguments with shell syntax must remain literal arguments,
// the child sees a tty and its dimensions, and non-zero exit is preserved.
func TestPTYArgumentsDimensionsOutputAndExit(t *testing.T) {
	id, _ := task.NewID()
	literal := "$(printf INJECTED); 中文"
	spec := task.Spec{
		SchemaVersion: 1, ID: id, Name: "pty-test", Dir: t.TempDir(), CreatedAt: time.Now().UTC(),
		Command: []string{"/bin/sh", "-c", `test -t 0 && test -t 1 || exit 99; stty size; printf '%s' "$1"; exit 7`, "test", literal},
	}
	process, err := (Factory{}).Start(broker.SpawnOptions{Spec: spec, Size: task.Size{Rows: 31, Cols: 91}, Env: os.Environ()})
	if err != nil {
		t.Fatal(err)
	}
	defer process.Close()
	timer := time.AfterFunc(5*time.Second, func() { _ = syscall.Kill(process.PID(), syscall.SIGKILL); _ = process.Close() })
	defer timer.Stop()
	output, readErr := io.ReadAll(process)
	status, waitErr := process.Wait()
	if readErr != nil || waitErr != nil {
		t.Fatalf("read=%v wait=%v", readErr, waitErr)
	}
	if !bytes.Contains(output, []byte("31 91")) || !bytes.Contains(output, []byte(literal)) {
		t.Fatalf("unexpected PTY output: %q", output)
	}
	if status.Code != 7 {
		t.Fatalf("exit code: %+v", status)
	}
}

func TestPTYReadRemainsCancellableAfterResize(t *testing.T) {
	id, _ := task.NewID()
	spec := task.Spec{SchemaVersion: 1, ID: id, Name: "poll-test", Dir: t.TempDir(), CreatedAt: time.Now().UTC(), Command: []string{"/bin/sh", "-c", "read value"}}
	process, err := (Factory{}).Start(broker.SpawnOptions{Spec: spec, Size: task.Size{Rows: 24, Cols: 80}, Env: os.Environ()})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = syscall.Kill(process.PID(), syscall.SIGKILL)
		_ = process.Close()
		_, _ = process.Wait()
	}()
	if err := process.Resize(task.Size{Rows: 40, Cols: 120}); err != nil {
		t.Fatal(err)
	}
	p := process.(*Process)
	if err := p.master.SetReadDeadline(time.Now().Add(50 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	var b [1]byte
	if _, err := process.Read(b[:]); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("poller deadline not honored: %v", err)
	}
}
