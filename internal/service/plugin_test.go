//go:build linux || darwin

package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/raywcm/taskdock/internal/config"
)

func waitPluginChildPID(t *testing.T, path string) int {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		data, err := os.ReadFile(path)
		if err == nil {
			if pid, perr := strconv.Atoi(strings.TrimSpace(string(data))); perr == nil && pid > 0 {
				return pid
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("plugin child did not write pid file %s: %v", path, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestPluginSessionCleanupKillsSurvivingSessionDescendants(t *testing.T) {
	cases := []struct {
		name   string
		script string
	}{
		{
			// The leader exits promptly on SIGTERM and the PTY closes, while
			// its detached child ignores TERM/HUP and remains in the session.
			name: "leader exits early",
			script: `#!/bin/sh
(trap '' TERM HUP; echo $$ > "$1"; exec </dev/null >/dev/null 2>&1; while :; do sleep 1; done) &
wait
`,
		},
		{
			// Neither leader nor child responds to SIGTERM/HUP; the timeout
			// path must still SIGKILL the whole session and reap the leader.
			name: "leader ignores term",
			script: `#!/bin/sh
trap '' TERM HUP
(echo $$ > "$1"; while :; do sleep 1; done) &
wait
`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			scriptPath := filepath.Join(dir, "plugin.sh")
			pidPath := filepath.Join(dir, "child.pid")
			if err := os.WriteFile(scriptPath, []byte(tc.script), 0600); err != nil {
				t.Fatal(err)
			}
			manager := &Manager{}
			sess, err := manager.OpenPluginSession(context.Background(), config.Plugin{
				ID:      "cleanup-test",
				Command: []string{"/bin/sh", scriptPath, pidPath},
			}, 80, 24, "dark", nil)
			if err != nil {
				t.Fatal(err)
			}
			childPID := waitPluginChildPID(t, pidPath)
			defer func() { _ = syscall.Kill(childPID, syscall.SIGKILL) }()

			closed := make(chan error, 1)
			start := time.Now()
			go func() { closed <- sess.Close() }()
			select {
			case err := <-closed:
				if err != nil {
					t.Fatalf("Close: %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("Close did not finish cleanup")
			}
			if elapsed := time.Since(start); elapsed > 3*time.Second {
				t.Fatalf("Close cleanup took %v", elapsed)
			}

			deadline := time.Now().Add(3 * time.Second)
			for {
				err := syscall.Kill(childPID, 0)
				if errors.Is(err, syscall.ESRCH) {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("plugin session descendant %d survived Close (kill0=%v)", childPID, err)
				}
				time.Sleep(10 * time.Millisecond)
			}
		})
	}
}
