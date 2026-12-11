package cli

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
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
	t.Setenv("TDOCK_SESSION", "77f1540e63fbc1cf04cc0d1eaf90040c")
	for _, args := range [][]string{nil, {"new", "-d"}, {"attach", "test"}} {
		root := NewRoot()
		root.SetArgs(append([]string{"--state-dir", filepath.Join(t.TempDir(), "state")}, args...))
		if err := root.Execute(); err == nil || !strings.Contains(err.Error(), "already inside") {
			t.Fatalf("nested %v accepted: %v", args, err)
		}
	}
	root := NewRoot()
	var output bytes.Buffer
	root.SetOut(&output)
	root.SetArgs([]string{"--state-dir", filepath.Join(t.TempDir(), "state"), "ls", "--json"})
	if err := root.Execute(); err != nil {
		t.Fatal("nested management rejected", err)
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
