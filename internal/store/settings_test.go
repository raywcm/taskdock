package store

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/raywcm/taskdock/internal/config"
)

func TestSettingsRoundTripPermissionsAndValidation(t *testing.T) {
	root := filepath.Join(t.TempDir(), "state")
	s, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defaults, err := s.Settings()
	if err != nil || !defaults.Equal(config.Defaults()) {
		t.Fatalf("defaults: %+v %v", defaults, err)
	}
	changed := defaults
	changed.Language = "zh-CN"
	changed.Theme, changed.ColorMode = "terminal", "light"
	changed.DefaultTab = "running"
	changed.ShowResources = false
	if err := s.SaveSettings(context.Background(), changed); err != nil {
		t.Fatal(err)
	}
	again, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := again.Settings()
	if err != nil || !loaded.Equal(changed) {
		t.Fatalf("preferences did not survive reopen: %+v %v", loaded, err)
	}
	info, err := os.Stat(filepath.Join(root, "settings.json"))
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("settings not private")
	}
	invalid := changed
	invalid.RefreshSeconds = 0
	if err := s.SaveSettings(context.Background(), invalid); err == nil {
		t.Fatal("accepted invalid interval")
	}
	loaded, _ = again.Settings()
	if !loaded.Equal(changed) {
		t.Fatal("invalid update damaged saved preferences")
	}
}

func TestOldPreferencesUseDefaults(t *testing.T) {
	repository, err := Open(filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repository.Root(), "settings.json"), []byte(`{"schema_version":1,"language":"en"}`), 0600); err != nil {
		t.Fatal(err)
	}
	settings, err := repository.Settings()
	if err != nil || settings.DefaultTab != "running" || settings.RefreshSeconds != 2 {
		t.Fatal("old settings lost defaults", settings, err)
	}
}

func TestLegacyAppearanceMigratesOnNextEdit(t *testing.T) {
	for _, tc := range []struct{ file, theme, mode string }{
		{`{}`, "terminal", "auto"},
		{`{"theme":"classic","color_mode":"light"}`, "terminal", "light"},
		{`{"theme":"auto"}`, "terminal", "auto"},
		{`{"theme":"dark"}`, "terminal", "dark"},
		{`{"theme":"light"}`, "terminal", "light"},
		{`{"theme":"terminal"}`, "terminal", "auto"},
		{`{"theme":"dark","color_mode":"auto"}`, "terminal", "auto"},
	} {
		s, err := Open(filepath.Join(t.TempDir(), "state"))
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(s.Root(), "settings.json")
		if err := os.WriteFile(path, []byte(tc.file), 0600); err != nil {
			t.Fatal(err)
		}
		got, err := s.Settings()
		if err != nil || got.Theme != tc.theme || got.ColorMode != tc.mode {
			t.Fatalf("%s decoded as %+v: %v", tc.file, got, err)
		}
		if data, err := os.ReadFile(path); err != nil || string(data) != tc.file {
			t.Fatalf("read changed %s: %q, %v", tc.file, data, err)
		}
		_, err = s.UpdateSettings(t.Context(), func(current config.Settings) (config.Settings, error) {
			return config.With(current, "refresh", "5")
		})
		if err != nil {
			t.Fatal(err)
		}
		var disk struct {
			Theme string
			Mode  string `json:"color_mode"`
		}
		if err := readJSON(path, &disk); err != nil || disk.Theme != tc.theme || disk.Mode != tc.mode {
			t.Fatalf("%s saved as %+v: %v", tc.file, disk, err)
		}
	}
}

func TestPartialSettingsEditPreservesCompatibleFieldsAndRejectsAbortedWrites(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(s.Root(), "settings.json")
	if err := os.WriteFile(path, []byte(`{"schema_version":1,"extra":{"id":9007199254740993},"theme":"light"}`), 0600); err != nil {
		t.Fatal(err)
	}
	edit := func(current config.Settings) (config.Settings, error) {
		return config.With(current, "theme", "terminal")
	}
	saved, err := s.UpdateSettings(t.Context(), edit)
	if err != nil || saved.Theme != "terminal" || saved.ColorMode != "light" {
		t.Fatalf("theme update: %+v %v", saved, err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct{ Extra struct{ ID uint64 } }
	if err := json.Unmarshal(data, &decoded); err != nil || decoded.Extra.ID != 9007199254740993 {
		t.Fatalf("lost extension: %s %v", data, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := s.UpdateSettings(ctx, edit); !errors.Is(err, context.Canceled) {
		t.Fatal("saved a cancelled edit", err)
	}
	if _, err := s.UpdateSettings(t.Context(), func(current config.Settings) (config.Settings, error) {
		current.RefreshSeconds = -1
		return current, nil
	}); err == nil {
		t.Fatal("saved invalid preferences")
	}
	if after, err := os.ReadFile(path); err != nil || string(after) != string(data) {
		t.Fatal("unsuccessful edits changed the file", err)
	}
}

func TestUpdateSettingsReenablingPluginClearsDisabledPlugins(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateSettings(t.Context(), func(current config.Settings) (config.Settings, error) {
		return config.With(current, "plugin:metra", "off")
	}); err != nil {
		t.Fatal(err)
	}
	got, err := s.Settings()
	if err != nil || got.PluginEnabled("metra") {
		t.Fatalf("expected metra disabled after save, got %+v %v", got, err)
	}
	if _, err := s.UpdateSettings(t.Context(), func(current config.Settings) (config.Settings, error) {
		return config.With(current, "plugin:metra", "on")
	}); err != nil {
		t.Fatal(err)
	}
	reloaded, err := s.Settings()
	if err != nil || !reloaded.PluginEnabled("metra") {
		t.Fatalf("re-enabling plugin did not persist across reload: %+v %v", reloaded, err)
	}
}

func TestUpdateSettingsDisableShowTmuxAndShowPreviewPersists(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateSettings(t.Context(), func(current config.Settings) (config.Settings, error) {
		var err error
		if current, err = config.With(current, "tmux", "off"); err != nil {
			return current, err
		}
		return config.With(current, "preview", "off")
	}); err != nil {
		t.Fatal(err)
	}
	reloaded, err := s.Settings()
	if err != nil || reloaded.ShowTmux || reloaded.ShowPreview {
		t.Fatalf("disabled ShowTmux/ShowPreview did not persist across reload: %+v %v", reloaded, err)
	}
}

func TestUpdateSettingsRepairsInvalidFieldAndPreservesUnknownKeys(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(s.Root(), "settings.json")
	if err := os.WriteFile(path, []byte(`{"schema_version":1,"language":"en","refresh_seconds":3,"custom_flag":"keep-me"}`), 0600); err != nil {
		t.Fatal(err)
	}
	updated, err := s.UpdateSettings(t.Context(), func(cur config.Settings) (config.Settings, error) {
		return config.With(cur, "refresh", "2")
	})
	if err != nil || updated.RefreshSeconds != 2 {
		t.Fatalf("UpdateSettings failed to repair invalid refresh_seconds: %+v %v", updated, err)
	}
	raw, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(raw), `"custom_flag": "keep-me"`) {
		t.Fatalf("repaired settings lost unknown key: %q %v", raw, err)
	}
}

func TestStoreRefusesReplacedSymlinkRootAndSweepsPendingFiles(t *testing.T) {
	base := t.TempDir()
	statePath := filepath.Join(base, "state")
	s, err := Open(statePath)
	if err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(s.Root(), ".pending-crashed-123")
	if err := os.WriteFile(stale, []byte("junk"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveSettings(t.Context(), config.Defaults()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(stale); !os.IsNotExist(err) {
		t.Fatalf("stale pending file was not cleaned up: %v", err)
	}

	evilTarget := filepath.Join(base, "evil.json")
	if err := os.WriteFile(evilTarget, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	settingsPath := filepath.Join(s.Root(), "settings.json")
	if err := os.Remove(settingsPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(evilTarget, settingsPath); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveSettings(t.Context(), config.Defaults()); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("SaveSettings did not reject symlink settings.json: %v", err)
	}

	evilDir := filepath.Join(base, "evil-dir")
	if err := os.MkdirAll(evilDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(statePath, statePath+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(evilDir, statePath); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveSettings(t.Context(), config.Defaults()); err == nil {
		t.Fatal("SaveSettings wrote through symlinked state root")
	}
	if _, err := os.Stat(filepath.Join(evilDir, "settings.json")); !os.IsNotExist(err) {
		t.Fatalf("evil dir received settings.json: %v", err)
	}
}
