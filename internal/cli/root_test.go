package cli

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/raywcm/taskdock/internal/service"
	"github.com/raywcm/taskdock/internal/task"
)

func TestEmptyJSONCatalog(t *testing.T) {
	root := NewRoot()
	var output bytes.Buffer
	root.SetOut(&output)
	root.SetArgs([]string{"--state-dir", filepath.Join(t.TempDir(), "state"), "ls", "--json"})
	if err := root.Execute(); err != nil {
		t.Fatal(err)
	}
	if output.String() != "[]\n" {
		t.Fatalf("JSON output: %q", output.String())
	}
}

func TestMissingTaskArgument(t *testing.T) {
	root := NewRoot()
	root.SetArgs([]string{"--state-dir", filepath.Join(t.TempDir(), "state"), "attach"})
	if err := root.Execute(); err == nil {
		t.Fatal("missing task argument accepted")
	}
}

func TestConnectionFlagsAreMutuallyExclusive(t *testing.T) {
	root := NewRoot()
	root.SetArgs([]string{"--state-dir", filepath.Join(t.TempDir(), "state"), "attach", "test", "--read-only", "--shared"})
	if err := root.Execute(); err == nil || !strings.Contains(err.Error(), "were all set") {
		t.Fatalf("conflicting modes accepted: %v", err)
	}
}

func TestNestedInteractiveCommandsAreRejectedButManagementIsAllowed(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "state")
	m, err := service.New(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	id, err := task.NewID()
	if err != nil {
		t.Fatal(err)
	}
	spec := task.Spec{SchemaVersion: 1, ID: id, Name: "inner", Command: []string{"/bin/sh"}, Dir: "/tmp", CreatedAt: time.Now(), Size: task.Size{Rows: 24, Cols: 80}}
	if err := m.Store.Create(ctx, spec); err != nil {
		t.Fatal(err)
	}
	if err := m.Store.SaveRuntime(ctx, task.Runtime{SchemaVersion: 1, TaskID: id, InstanceID: id, State: task.Running, UpdatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TDOCK_SESSION", string(id))
	for _, args := range [][]string{nil, {"new", "-d"}, {"attach", "test"}} {
		root := NewRoot()
		root.SetArgs(append([]string{"--state-dir", stateDir}, args...))
		if err := root.Execute(); err == nil || !strings.Contains(err.Error(), "already inside") {
			t.Fatalf("nested %v accepted: %v", args, err)
		}
	}
	root := NewRoot()
	var output bytes.Buffer
	root.SetOut(&output)
	root.SetArgs([]string{"--state-dir", stateDir, "ls", "--json"})
	if err := root.Execute(); err != nil {
		t.Fatal("nested management rejected", err)
	}

	// A stale TDOCK_SESSION that names no live task in this state dir must not block.
	t.Setenv("TDOCK_SESSION", "0123456789abcdef0123456789abcdef")
	root = NewRoot()
	root.SetArgs([]string{"--state-dir", filepath.Join(t.TempDir(), "other"), "attach", "missing"})
	if err := root.Execute(); err == nil || strings.Contains(err.Error(), "already inside") {
		t.Fatalf("stale TDOCK_SESSION blocked interactive command: %v", err)
	}
}

func TestCLIEdgeCaseValidation(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "state")
	cases := []struct {
		args []string
		want string
	}{
		{[]string{"rename", "x", "newname", "extra"}, "too many arguments"},
		{[]string{"rename", "x"}, "missing NAME"},
		{[]string{"attach", "x", "extra"}, "too many arguments"},
		{[]string{"attach"}, "a session target is required"},
		{[]string{"help", "bogus"}, "unknown help topic"},
		{[]string{"--version", "extra"}, ""},
	}
	for _, tc := range cases {
		root := NewRoot()
		root.SetArgs(append([]string{"--state-dir", stateDir}, tc.args...))
		err := root.Execute()
		if err == nil {
			t.Fatalf("%v unexpectedly succeeded", tc.args)
		}
		if tc.want != "" && !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%v error = %q, want %q", tc.args, err, tc.want)
		}
	}
	root := NewRoot()
	root.SetArgs([]string{"--state-dir", stateDir, "new", "-d", "-s", "", "--", "/bin/true"})
	if err := root.Execute(); service.ErrorCode(err) != service.CodeInvalidRequest {
		t.Fatalf("empty -s error = %v, want invalid_request", err)
	}
}

func TestLogsRejectsNegativeTailEvenWithLines(t *testing.T) {
	root := NewRoot()
	root.SetArgs([]string{"--state-dir", filepath.Join(t.TempDir(), "state"), "logs", "x", "--lines", "1", "--tail", "-1"})
	if err := root.Execute(); service.ErrorCode(err) != service.CodeInvalidRequest {
		t.Fatalf("expected invalid_request for negative --tail with --lines, got %v", err)
	}
}

func TestPluginCLIAddListRemove(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "state")
	run := func(args ...string) (string, error) {
		root := NewRoot()
		var out, errBuf bytes.Buffer
		root.SetOut(&out)
		root.SetErr(&errBuf)
		root.SetArgs(append([]string{"--state-dir", stateDir}, args...))
		err := root.Execute()
		return out.String(), err
	}

	out, err := run("plugin", "ls")
	if err != nil || !strings.Contains(out, "No plugins installed") {
		t.Fatalf("empty plugin ls: out=%q err=%v", out, err)
	}
	out, err = run("plugin", "add", "demo", "--title", "Monitor", "--zh", "性能", "--order", "10", "--keep-alive", "--", "/bin/sh", "-c", "true")
	if err != nil || !strings.HasSuffix(strings.TrimSpace(out), filepath.Join("plugins", "demo.json")) {
		t.Fatalf("plugin add: out=%q err=%v", out, err)
	}
	out, err = run("plugin", "ls")
	if err != nil || !strings.Contains(out, "demo") || !strings.Contains(out, "[keep-alive]") {
		t.Fatalf("plugin ls: out=%q err=%v", out, err)
	}
	jsonOut, err := run("plugin", "ls", "--json")
	if err != nil || !strings.Contains(jsonOut, `"keep_alive": true`) || !strings.Contains(jsonOut, `"available": true`) {
		t.Fatalf("plugin ls --json: out=%q err=%v", jsonOut, err)
	}
	if _, err := run("plugin", "rm", "demo"); err != nil {
		t.Fatalf("plugin rm: %v", err)
	}
	if _, err := run("plugin", "rm", "demo"); err == nil {
		t.Fatal("removing absent plugin succeeded")
	}
}

type blockingWriter struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (w *blockingWriter) Write(p []byte) (int, error) {
	w.once.Do(func() { close(w.started) })
	<-w.release
	return len(p), nil
}

func TestLogsOutputCancelsWhenStdoutBlocks(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "state")
	m, err := service.New(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	id, err := task.NewID()
	if err != nil {
		t.Fatal(err)
	}
	spec := task.Spec{SchemaVersion: 1, ID: id, Name: "blocked", Command: []string{"/bin/sh"}, Dir: "/tmp", CreatedAt: time.Now(), Size: task.Size{Rows: 24, Cols: 80}}
	if err := m.Store.Create(ctx, spec); err != nil {
		t.Fatal(err)
	}
	done := 0
	if err := m.Store.SaveRuntime(ctx, task.Runtime{SchemaVersion: 1, TaskID: id, InstanceID: id, State: task.Exited, ExitCode: &done, UpdatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	path, err := m.Store.Path(id, "output.log")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("blocked output\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, follow := range []bool{false, true} {
		t.Run(map[bool]string{false: "logs", true: "follow"}[follow], func(t *testing.T) {
			root := NewRoot()
			out := &blockingWriter{started: make(chan struct{}), release: make(chan struct{})}
			root.SetOut(out)
			args := []string{"--state-dir", stateDir, "logs", "blocked", "--raw", "--tail", "0"}
			if follow {
				args = append(args, "-f")
			}
			root.SetArgs(args)
			cmdCtx, cancel := context.WithCancel(context.Background())
			defer cancel()
			errCh := make(chan error, 1)
			go func() { errCh <- root.ExecuteContext(cmdCtx) }()
			select {
			case <-out.started:
			case <-time.After(2 * time.Second):
				close(out.release)
				t.Fatal("logs output never started")
			}
			cancel()
			select {
			case err := <-errCh:
				close(out.release)
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("blocked logs returned %v, want context canceled", err)
				}
			case <-time.After(time.Second):
				close(out.release)
				t.Fatal("logs stayed blocked after cancellation")
			}
		})
	}
}

func TestNormalizeCreateArgsSingleArgAfterDash(t *testing.T) {
	t.Setenv("SHELL", "/bin/zsh")
	got := normalizeCreateArgs([]string{"echo hi"})
	want := []string{"/bin/zsh", "-c", "echo hi"}
	if len(got) != len(want) {
		t.Fatalf("normalizeCreateArgs = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("normalizeCreateArgs = %v, want %v", got, want)
		}
	}
	if got := normalizeCreateArgs([]string{"make", "test"}); len(got) != 2 || got[0] != "make" || got[1] != "test" {
		t.Fatalf("multi-arg command changed: %v", got)
	}
	if got := normalizeCreateArgs([]string{"/bin/bash"}); len(got) != 1 || got[0] != "/bin/bash" {
		t.Fatalf("single executable path changed: %v", got)
	}
}

func TestNewSingleArgAfterDashRunsThroughShell(t *testing.T) {
	base := isolateCLI(t)
	t.Setenv("SHELL", "/bin/sh")
	state := filepath.Join(base, "state")
	out, err := runTestCLI(t, "--state-dir", state, "new", "-d", "-s", "q", "--", "sleep 30")
	if err != nil {
		t.Fatalf("new failed: %v (output %q)", err, out)
	}
	manager, err := service.New(state)
	if err != nil {
		t.Fatal(err)
	}
	defer stopAndDeleteAll(t, manager)
	records, err := manager.Store.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, record := range records {
		if record.Spec.Name == "q" {
			want := []string{"/bin/sh", "-c", "sleep 30"}
			if len(record.Spec.Command) != len(want) {
				t.Fatalf("command = %v, want %v", record.Spec.Command, want)
			}
			for i := range want {
				if record.Spec.Command[i] != want[i] {
					t.Fatalf("command = %v, want %v", record.Spec.Command, want)
				}
			}
			return
		}
	}
	t.Fatal("q task was not created")
}

func TestEmptyStringFlagsRejected(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "state")
	for _, args := range [][]string{
		{"--state-dir=", "ls"},
		{"--state-dir", stateDir, "wait", "x", "--idle", ""},
		{"--state-dir", stateDir, "wait", "x", "--timeout", ""},
	} {
		root := NewRoot()
		root.SetArgs(args)
		if err := root.Execute(); service.ErrorCode(err) != service.CodeInvalidRequest {
			t.Fatalf("%v error = %v, want invalid_request", args, err)
		}
	}
}
