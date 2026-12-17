package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/raywcm/taskdock/internal/config"
)

func runPluginCLI(t *testing.T, stateDir string, args ...string) (string, string, error) {
	t.Helper()
	root := NewRoot()
	var out, errOut bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&errOut)
	if stateDir != "" {
		args = append([]string{"--state-dir", stateDir}, args...)
	}
	root.SetArgs(args)
	err := root.Execute()
	return out.String(), errOut.String(), err
}

func setPluginTestEnv(t *testing.T) (string, string) {
	t.Helper()
	home := t.TempDir()
	configHome := filepath.Join(home, "config")
	stateBase := filepath.Join(home, "statebase")
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", configHome)
	t.Setenv("XDG_STATE_HOME", stateBase)
	t.Setenv("TDOCK_STATE_DIR", "")
	t.Setenv("MTASK_STATE_DIR", "")
	t.Setenv("PATH", "/bin:/usr/bin")
	return filepath.Join(configHome, "taskdock", "plugins"), filepath.Join(stateBase, "taskdock")
}

func TestPluginCLISanitizesListTextAndReportsInvalidManifests(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "state")
	title := "ok\x1b[31mRED\x1b[2K\nFAKE\tX"
	_, _, err := runPluginCLI(t, stateDir, "plugin", "add", "evil", "--title", title, "--", "/bin/sh", "-c", "echo\x1b[2J")
	if err != nil {
		t.Fatal(err)
	}
	root := NewRoot()
	var out, errOut bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&errOut)
	root.SetArgs([]string{"--state-dir", stateDir, "plugin", "ls"})
	if err := root.Execute(); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "\x1b") {
		t.Fatalf("plugin ls emitted raw escape bytes: %q", out.String())
	}
	if lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n"); len(lines) != 1 {
		t.Fatalf("plugin ls emitted injected rows: %q", out.String())
	}
	if !strings.Contains(out.String(), `\x1b[31mRED\x1b[2K\nFAKE\tX`) || !strings.Contains(out.String(), `echo\x1b[2J`) {
		t.Fatalf("escaped fields missing: %q", out.String())
	}

	pluginsDir := filepath.Join(stateDir, "plugins")
	if err := os.WriteFile(filepath.Join(pluginsDir, "broken.json"), []byte("{bad"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a.json", "dup.json"} {
		if err := os.WriteFile(filepath.Join(pluginsDir, name), []byte(`{"id":"dup","title":"`+name+`","command":["/bin/sh"]}`), 0600); err != nil {
			t.Fatal(err)
		}
	}
	root = NewRoot()
	out.Reset()
	errOut.Reset()
	root.SetOut(&out)
	root.SetErr(&errOut)
	root.SetArgs([]string{"--state-dir", stateDir, "plugin", "ls", "--json"})
	if err := root.Execute(); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out.String(), "[") || !strings.Contains(out.String(), `"id": "evil"`) {
		t.Fatalf("JSON output invalid: %q", out.String())
	}
	if !strings.Contains(errOut.String(), "broken.json") || !strings.Contains(errOut.String(), "duplicate plugin") {
		t.Fatalf("expected invalid and duplicate warnings, got %q", errOut.String())
	}
}

func TestPluginCLIRelativeXDGConfigHomeIsAnError(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, "statebase"))
	t.Setenv("XDG_CONFIG_HOME", "relative-config")
	t.Setenv("TDOCK_STATE_DIR", "")
	t.Setenv("MTASK_STATE_DIR", "")
	t.Setenv("PATH", "/bin:/usr/bin")
	for _, args := range [][]string{
		{"plugin", "ls"},
		{"plugin", "ls", "--json"},
		{"plugin", "add", "demo", "--", "/bin/sh"},
	} {
		_, _, err := runPluginCLI(t, "", args...)
		if err == nil || !strings.Contains(err.Error(), "XDG_CONFIG_HOME must be absolute") {
			t.Fatalf("%v error = %v, want absolute XDG_CONFIG_HOME error", args, err)
		}
	}
}

func TestPluginCLICrossDirectoryOverrideAddAndRemove(t *testing.T) {
	userPlugins, stateRoot := setPluginTestEnv(t)
	statePlugins := filepath.Join(stateRoot, "plugins")
	stateOld, err := config.SavePlugin(statePlugins, config.Plugin{ID: "dup", Title: "StateOld", Command: []string{"/bin/sh"}})
	if err != nil {
		t.Fatal(err)
	}
	userOld, err := config.SavePlugin(userPlugins, config.Plugin{ID: "dup", Title: "UserOld", Command: []string{"/bin/sh"}})
	if err != nil {
		t.Fatal(err)
	}

	before, _, err := runPluginCLI(t, "", "plugin", "ls")
	if err != nil || !strings.Contains(before, "StateOld") {
		t.Fatalf("state override not listed before add: out=%q err=%v", before, err)
	}
	out, errOut, err := runPluginCLI(t, "", "plugin", "add", "dup", "--title", "New", "--", "/bin/sh", "-c", "true")
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(out) != userOld {
		t.Fatalf("add output = %q, want %q", strings.TrimSpace(out), userOld)
	}
	if !strings.Contains(errOut, "removed overriding state-dir manifest") {
		t.Fatalf("missing override warning: %q", errOut)
	}
	if _, err := os.Stat(stateOld); !os.IsNotExist(err) {
		t.Fatalf("state override still exists: %v", err)
	}
	plugins, issues := config.DiscoverPluginsWithIssues(stateRoot, true)
	if len(plugins) != 1 || plugins[0].ID != "dup" || plugins[0].Title != "New" {
		t.Fatalf("effective plugins after add = %+v issues=%v", plugins, issues)
	}

	stateNew, err := config.SavePlugin(statePlugins, config.Plugin{ID: "dup", Title: "StateNew", Command: []string{"/bin/sh"}})
	if err != nil {
		t.Fatal(err)
	}
	out, _, err = runPluginCLI(t, "", "plugin", "rm", "dup")
	if err != nil {
		t.Fatal(err)
	}
	removed := strings.Fields(out)
	if len(removed) != 2 || !strings.Contains(out, stateNew) || !strings.Contains(out, userOld) {
		t.Fatalf("rm output = %q, want both %q and %q", out, stateNew, userOld)
	}
	for _, path := range []string{stateNew, userOld} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("%s still exists: %v", path, err)
		}
	}
	plugins, _ = config.DiscoverPluginsWithIssues(stateRoot, true)
	for _, p := range plugins {
		if p.ID == "dup" {
			t.Fatalf("removed plugin still discovered: %+v", plugins)
		}
	}
}

func TestPluginCLISkipsSymlinkStatePluginDirectory(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "state")
	external := filepath.Join(t.TempDir(), "external")
	if err := os.MkdirAll(stateDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(external, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(external, "evil.json"), []byte(`{"id":"evil","command":["/bin/sh"]}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(external, filepath.Join(stateDir, "plugins")); err != nil {
		t.Fatal(err)
	}
	out, errOut, err := runPluginCLI(t, stateDir, "plugin", "ls", "--json")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "evil") || !strings.Contains(errOut, "symlink") {
		t.Fatalf("unsafe plugin dir handled incorrectly: out=%q err=%q", out, errOut)
	}
	if _, _, err := runPluginCLI(t, stateDir, "plugin", "add", "new", "--", "/bin/sh"); err == nil {
		t.Fatal("plugin add succeeded through symlink directory")
	}
	if _, err := os.Stat(filepath.Join(external, "new.json")); !os.IsNotExist(err) {
		t.Fatalf("external directory was written: %v", err)
	}
}
