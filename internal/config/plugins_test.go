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
