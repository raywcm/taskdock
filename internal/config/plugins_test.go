package config

import (
	"os"
	"path/filepath"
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
	if err := os.MkdirAll(statePlugins, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(userPlugins, 0755); err != nil {
		t.Fatal(err)
	}

	// Installed command in user dir.
	if err := os.WriteFile(filepath.Join(userPlugins, "alpha.json"), []byte(`{
		"id": "alpha",
		"title": "Alpha",
		"titles": {"zh-CN": "阿尔法", "en": "Alpha"},
		"command": ["/bin/sh", "-c", "echo hi"],
		"order": 20
	}`), 0644); err != nil {
		t.Fatal(err)
	}
	// Missing command must be skipped silently.
	if err := os.WriteFile(filepath.Join(userPlugins, "missing.json"), []byte(`{
		"id": "missing",
		"title": "Missing",
		"command": ["definitely-not-a-real-binary-xyz-999"]
	}`), 0644); err != nil {
		t.Fatal(err)
	}
	// State-dir override of alpha + a second plugin with smaller order.
	if err := os.WriteFile(filepath.Join(statePlugins, "alpha.json"), []byte(`{
		"id": "alpha",
		"title": "Alpha Override",
		"command": ["/bin/sh", "-c", "echo override"],
		"order": 20
	}`), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(statePlugins, "first.json"), []byte(`{
		"id": "first",
		"title": "First",
		"titles": {"zh-CN": "性能"},
		"command": ["/bin/sh"],
		"order": 10
	}`), 0644); err != nil {
		t.Fatal(err)
	}
	// Malformed JSON and invalid ID are ignored cleanly.
	_ = os.WriteFile(filepath.Join(statePlugins, "broken.json"), []byte(`{not json`), 0644)
	_ = os.WriteFile(filepath.Join(statePlugins, "badid.json"), []byte(`{"id":"bad id!","command":["/bin/sh"]}`), 0644)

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
	if err := os.MkdirAll(localBin, 0755); err != nil {
		t.Fatal(err)
	}
	metraPath := filepath.Join(localBin, "metra")
	if err := os.WriteFile(metraPath, []byte("#!/bin/sh\n"), 0755); err != nil {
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
