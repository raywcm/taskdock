package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadPluginsDiscoveryPriorityAndFiltering(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "state")
	userConfig := filepath.Join(t.TempDir(), "config")
	t.Setenv("XDG_CONFIG_HOME", userConfig)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("PATH", "/bin:/usr/bin")

	statePlugins := filepath.Join(stateDir, "plugins")
	userPlugins := filepath.Join(userConfig, "taskdock", "plugins")
	if err := os.MkdirAll(statePlugins, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(userPlugins, 0700); err != nil {
		t.Fatal(err)
	}

	// Installed command in user dir.
	if err := os.WriteFile(filepath.Join(userPlugins, "alpha.json"), []byte(`{
		"id": "alpha",
		"title": "Alpha",
		"titles": {"zh-CN": "阿尔法", "en": "Alpha"},
		"command": ["/bin/sh", "-c", "echo hi"],
		"order": 20
	}`), 0600); err != nil {
		t.Fatal(err)
	}
	// Missing command must be skipped silently.
	if err := os.WriteFile(filepath.Join(userPlugins, "missing.json"), []byte(`{
		"id": "missing",
		"title": "Missing",
		"command": ["definitely-not-a-real-binary-xyz-999"]
	}`), 0600); err != nil {
		t.Fatal(err)
	}
	// State-dir override of alpha + a second plugin with smaller order.
	if err := os.WriteFile(filepath.Join(statePlugins, "alpha.json"), []byte(`{
		"id": "alpha",
		"title": "Alpha Override",
		"command": ["/bin/sh", "-c", "echo override"],
		"order": 20
	}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(statePlugins, "first.json"), []byte(`{
		"id": "first",
		"title": "First",
		"titles": {"zh-CN": "性能"},
		"command": ["/bin/sh"],
		"order": 10
	}`), 0600); err != nil {
		t.Fatal(err)
	}
	// Malformed JSON and invalid ID are ignored cleanly.
	_ = os.WriteFile(filepath.Join(statePlugins, "broken.json"), []byte(`{not json`), 0600)
	_ = os.WriteFile(filepath.Join(statePlugins, "badid.json"), []byte(`{"id":"bad id!","command":["/bin/sh"]}`), 0600)

	got := LoadPlugins(stateDir, true)
	if len(got) != 2 {
		t.Fatalf("expected 2 valid plugins, got %d: %+v", len(got), got)
	}
	if got[0].ID != "first" || got[0].DisplayTitle("zh-CN") != "性能" || got[0].DisplayTitle("en") != "First" {
		t.Fatalf("unexpected first plugin: %+v", got[0])
	}
	if got[1].ID != "alpha" || got[1].Title != "Alpha Override" {
		t.Fatalf("state-dir manifest did not override user manifest: %+v", got[1])
	}

	// With includeUserDir=false, only stateDir plugins are loaded.
	if err := os.Remove(filepath.Join(statePlugins, "alpha.json")); err != nil {
		t.Fatal(err)
	}
	isolated := LoadPlugins(stateDir, false)
	if len(isolated) != 1 || isolated[0].ID != "first" {
		t.Fatalf("isolated stateDir leaked user plugins: %+v", isolated)
	}
}

func TestSaveRemoveAndDiscoverPlugins(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "state")
	pluginsDir := filepath.Join(stateDir, "plugins")

	if _, err := SavePlugin(pluginsDir, Plugin{ID: "bad id", Command: []string{"/bin/sh"}}); err == nil {
		t.Fatal("invalid plugin id accepted")
	}
	path, err := SavePlugin(pluginsDir, Plugin{
		ID:        "demo",
		Title:     "Demo",
		Titles:    map[string]string{"en": "Demo", "zh-CN": "演示"},
		Command:   []string{"/bin/sh", "-c", "sleep 1"},
		Order:     5,
		KeepAlive: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := SavePlugin(pluginsDir, Plugin{
		ID:      "absent",
		Title:   "Absent",
		Command: []string{"definitely-not-installed-binary-xyz"},
	}); err != nil {
		t.Fatal(err)
	}

	discovered := DiscoverPlugins(stateDir, false)
	if len(discovered) != 2 {
		t.Fatalf("expected 2 discovered plugins, got %+v", discovered)
	}
	loaded := LoadPlugins(stateDir, false)
	if len(loaded) != 1 || loaded[0].ID != "demo" || !loaded[0].KeepAlive {
		t.Fatalf("unexpected loaded plugins: %+v", loaded)
	}
	removed, err := RemovePlugin(pluginsDir, "demo")
	if err != nil || removed != path {
		t.Fatalf("remove failed: path=%q err=%v", removed, err)
	}
	if len(LoadPlugins(stateDir, false)) != 0 {
		t.Fatal("removed plugin still loaded")
	}
}

func TestBuiltinMetraAutoDiscovery(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("PATH", "/bin:/usr/bin")

	localBin := filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(localBin, 0700); err != nil {
		t.Fatal(err)
	}
	metraPath := filepath.Join(localBin, "metra")
	if err := os.WriteFile(metraPath, []byte("#!/bin/sh\n"), 0700); err != nil {
		t.Fatal(err)
	}

	got := LoadPlugins(filepath.Join(t.TempDir(), "state"), true)
	if len(got) != 1 || got[0].ID != "metra" || !got[0].KeepAlive || got[0].DisplayTitle("zh-CN") != "性能" || got[0].Resolved != metraPath {
		t.Fatalf("expected built-in metra discovery, got %+v", got)
	}
	if isolated := LoadPlugins(filepath.Join(t.TempDir(), "state"), false); len(isolated) != 0 {
		t.Fatalf("isolated stateDir should not auto-discover host metra: %+v", isolated)
	}
}

func writePluginTestFile(t *testing.T, path, data string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), mode); err != nil {
		t.Fatal(err)
	}
}

func TestSavePluginCreatesPrivateFiles(t *testing.T) {
	pluginsDir := filepath.Join(t.TempDir(), "state", "plugins")
	path, err := SavePlugin(pluginsDir, Plugin{ID: "demo", Title: "Demo", Command: []string{"/bin/sh"}})
	if err != nil {
		t.Fatal(err)
	}
	dirInfo, err := os.Lstat(pluginsDir)
	if err != nil || dirInfo.Mode().Perm() != 0700 {
		t.Fatalf("plugin dir permissions = %v, err=%v", dirInfo.Mode().Perm(), err)
	}
	fileInfo, err := os.Lstat(path)
	if err != nil || fileInfo.Mode().Perm() != 0600 {
		t.Fatalf("manifest permissions = %v, err=%v", fileInfo.Mode().Perm(), err)
	}
}

func TestDiscoverPluginsRejectsUnsafeDirectoriesAndManifests(t *testing.T) {
	t.Run("symlink directory", func(t *testing.T) {
		stateDir := filepath.Join(t.TempDir(), "state")
		external := filepath.Join(t.TempDir(), "external")
		if err := os.MkdirAll(stateDir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(external, 0700); err != nil {
			t.Fatal(err)
		}
		writePluginTestFile(t, filepath.Join(external, "evil.json"), `{"id":"evil","command":["/bin/sh"]}`, 0600)
		pluginsDir := filepath.Join(stateDir, "plugins")
		if err := os.Symlink(external, pluginsDir); err != nil {
			t.Fatal(err)
		}
		plugins, issues := DiscoverPluginsWithIssues(stateDir, false)
		if len(plugins) != 0 {
			t.Fatalf("loaded plugins through symlink dir: %+v", plugins)
		}
		if len(issues) == 0 || !strings.Contains(issues[0].Error(), "symlink") {
			t.Fatalf("expected symlink warning, got %v", issues)
		}
		if _, err := SavePlugin(pluginsDir, Plugin{ID: "new", Command: []string{"/bin/sh"}}); err == nil {
			t.Fatal("saved plugin through symlink directory")
		}
		if _, err := os.Stat(filepath.Join(external, "new.json")); !os.IsNotExist(err) {
			t.Fatalf("external directory was written: %v", err)
		}
	})

	t.Run("non-private directory", func(t *testing.T) {
		stateDir := filepath.Join(t.TempDir(), "state")
		pluginsDir := filepath.Join(stateDir, "plugins")
		if err := os.MkdirAll(pluginsDir, 0700); err != nil {
			t.Fatal(err)
		}
		writePluginTestFile(t, filepath.Join(pluginsDir, "demo.json"), `{"id":"demo","command":["/bin/sh"]}`, 0600)
		if err := os.Chmod(pluginsDir, 0777); err != nil {
			t.Fatal(err)
		}
		plugins, issues := DiscoverPluginsWithIssues(stateDir, false)
		if len(plugins) != 0 || len(issues) == 0 || !strings.Contains(issues[0].Error(), "private") {
			t.Fatalf("unsafe dir loaded: plugins=%+v issues=%v", plugins, issues)
		}
		if _, err := SavePlugin(pluginsDir, Plugin{ID: "new", Command: []string{"/bin/sh"}}); err == nil {
			t.Fatal("saved plugin into non-private directory")
		}
	})

	t.Run("non-private manifest", func(t *testing.T) {
		stateDir := filepath.Join(t.TempDir(), "state")
		pluginsDir := filepath.Join(stateDir, "plugins")
		writePluginTestFile(t, filepath.Join(pluginsDir, "demo.json"), `{"id":"demo","command":["/bin/sh"]}`, 0644)
		plugins, issues := DiscoverPluginsWithIssues(stateDir, false)
		if len(plugins) != 0 || len(issues) == 0 || !strings.Contains(issues[0].Error(), "private") {
			t.Fatalf("unsafe manifest loaded: plugins=%+v issues=%v", plugins, issues)
		}
	})

	t.Run("symlink manifest", func(t *testing.T) {
		stateDir := filepath.Join(t.TempDir(), "state")
		pluginsDir := filepath.Join(stateDir, "plugins")
		external := filepath.Join(t.TempDir(), "external.json")
		writePluginTestFile(t, external, `{"id":"evil","command":["/bin/sh"]}`, 0600)
		if err := os.MkdirAll(pluginsDir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(external, filepath.Join(pluginsDir, "evil.json")); err != nil {
			t.Fatal(err)
		}
		plugins, issues := DiscoverPluginsWithIssues(stateDir, false)
		if len(plugins) != 0 || len(issues) == 0 || !strings.Contains(issues[0].Error(), "symlink") {
			t.Fatalf("symlink manifest loaded: plugins=%+v issues=%v", plugins, issues)
		}
		if _, err := SavePlugin(pluginsDir, Plugin{ID: "evil", Command: []string{"/bin/sh"}}); err == nil {
			t.Fatal("replaced symlink manifest")
		}
		data, err := os.ReadFile(external)
		if err != nil || !strings.Contains(string(data), `"evil"`) {
			t.Fatalf("external manifest changed: %q err=%v", data, err)
		}
	})

	t.Run("directory named json", func(t *testing.T) {
		stateDir := filepath.Join(t.TempDir(), "state")
		pluginsDir := filepath.Join(stateDir, "plugins")
		if err := os.MkdirAll(filepath.Join(pluginsDir, "target.json"), 0700); err != nil {
			t.Fatal(err)
		}
		writePluginTestFile(t, filepath.Join(pluginsDir, "ok.json"), `{"id":"ok","command":["/bin/sh"]}`, 0600)
		plugins, issues := DiscoverPluginsWithIssues(stateDir, false)
		if len(plugins) != 1 || plugins[0].ID != "ok" {
			t.Fatalf("valid plugin skipped due to directory entry: %+v", plugins)
		}
		if len(issues) == 0 || !strings.Contains(issues[0].Error(), "regular file") {
			t.Fatalf("expected non-regular manifest warning, got %v", issues)
		}
	})
}

func TestPluginDuplicateAndMalformedManifestResolution(t *testing.T) {
	t.Run("remove matches declared id", func(t *testing.T) {
		stateDir := filepath.Join(t.TempDir(), "state")
		pluginsDir := filepath.Join(stateDir, "plugins")
		writePluginTestFile(t, filepath.Join(pluginsDir, "a.json"), `{"id":"target","command":["/bin/sh"]}`, 0600)
		writePluginTestFile(t, filepath.Join(pluginsDir, "target.json"), `{"id":"other","command":["/bin/sh"]}`, 0600)
		removed, err := RemovePlugin(pluginsDir, "target")
		if err != nil || removed != filepath.Join(pluginsDir, "a.json") {
			t.Fatalf("removed=%q err=%v", removed, err)
		}
		if _, err := os.Stat(filepath.Join(pluginsDir, "target.json")); err != nil {
			t.Fatalf("unrelated manifest removed: %v", err)
		}
		plugins := DiscoverPlugins(stateDir, false)
		if len(plugins) != 1 || plugins[0].ID != "other" {
			t.Fatalf("remaining plugins = %+v", plugins)
		}
		if _, err := RemovePlugin(pluginsDir, "target"); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("second removal error = %v, want not exist", err)
		}
	})

	t.Run("invalid manifest does not shadow valid manifest", func(t *testing.T) {
		stateDir := filepath.Join(t.TempDir(), "state")
		pluginsDir := filepath.Join(stateDir, "plugins")
		writePluginTestFile(t, filepath.Join(pluginsDir, "a.json"), `{"id":"x","title":"Broken"}`, 0600)
		writePluginTestFile(t, filepath.Join(pluginsDir, "x.json"), `{"id":"x","title":"Valid","command":["/bin/sh"]}`, 0600)
		plugins, issues := DiscoverPluginsWithIssues(stateDir, false)
		if len(plugins) != 1 || plugins[0].ID != "x" || plugins[0].Title != "Valid" {
			t.Fatalf("plugins = %+v", plugins)
		}
		if len(issues) == 0 || !strings.Contains(issues[0].Error(), "a.json") {
			t.Fatalf("invalid manifest not reported: %v", issues)
		}
	})

	t.Run("valid duplicate prefers canonical and reports", func(t *testing.T) {
		stateDir := filepath.Join(t.TempDir(), "state")
		pluginsDir := filepath.Join(stateDir, "plugins")
		writePluginTestFile(t, filepath.Join(pluginsDir, "a.json"), `{"id":"dup","title":"Old","command":["/bin/sh"]}`, 0600)
		writePluginTestFile(t, filepath.Join(pluginsDir, "dup.json"), `{"id":"dup","title":"Canonical","command":["/bin/sh"]}`, 0600)
		plugins, issues := DiscoverPluginsWithIssues(stateDir, false)
		if len(plugins) != 1 || plugins[0].Title != "Canonical" {
			t.Fatalf("stale duplicate selected: %+v", plugins)
		}
		if len(issues) == 0 || !strings.Contains(issues[0].Error(), "duplicate") {
			t.Fatalf("duplicate not reported: %v", issues)
		}
	})

	t.Run("save rejects conflicting file and removes stale duplicates", func(t *testing.T) {
		pluginsDir := filepath.Join(t.TempDir(), "state", "plugins")
		writePluginTestFile(t, filepath.Join(pluginsDir, "target.json"), `{"id":"other","command":["/bin/sh"]}`, 0600)
		if _, err := SavePlugin(pluginsDir, Plugin{ID: "target", Command: []string{"/bin/sh"}}); err == nil || !strings.Contains(err.Error(), "already declares") {
			t.Fatalf("conflicting manifest overwrite err = %v", err)
		}
		data, err := os.ReadFile(filepath.Join(pluginsDir, "target.json"))
		if err != nil || !strings.Contains(string(data), `"other"`) {
			t.Fatalf("unrelated manifest was overwritten: %q err=%v", data, err)
		}

		otherDir := filepath.Join(t.TempDir(), "state", "plugins")
		writePluginTestFile(t, filepath.Join(otherDir, "a.json"), `{"id":"dup","title":"Old","command":["/bin/sh"]}`, 0600)
		path, err := SavePlugin(otherDir, Plugin{ID: "dup", Title: "New", Command: []string{"/bin/sh"}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(otherDir, "a.json")); !os.IsNotExist(err) {
			t.Fatalf("stale duplicate remained: %v", err)
		}
		if data, _ := os.ReadFile(path); !strings.Contains(string(data), `"New"`) {
			t.Fatalf("canonical manifest content = %q", data)
		}
	})

	t.Run("remove skips directory and removes all matching manifests", func(t *testing.T) {
		pluginsDir := filepath.Join(t.TempDir(), "plugins")
		if err := os.MkdirAll(filepath.Join(pluginsDir, "target.json"), 0700); err != nil {
			t.Fatal(err)
		}
		writePluginTestFile(t, filepath.Join(pluginsDir, "a.json"), `{"id":"target","command":["/bin/sh"]}`, 0600)
		writePluginTestFile(t, filepath.Join(pluginsDir, "target-dup.json"), `{"id":"target","command":["/bin/sh"]}`, 0600)
		if _, err := RemovePlugin(pluginsDir, "target"); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"a.json", "target-dup.json"} {
			if _, err := os.Stat(filepath.Join(pluginsDir, name)); !os.IsNotExist(err) {
				t.Fatalf("%s remained after remove: %v", name, err)
			}
		}
		if info, err := os.Stat(filepath.Join(pluginsDir, "target.json")); err != nil || !info.IsDir() {
			t.Fatalf("directory entry was removed: info=%v err=%v", info, err)
		}
	})
}
