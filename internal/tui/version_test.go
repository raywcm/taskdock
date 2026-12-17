package tui

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
)

func TestVersionOutdated(t *testing.T) {
	for _, tc := range []struct {
		current, latest string
		want            bool
	}{
		{"0.10.25", "v0.10.25", false},
		{"v0.10.25", "v0.10.24", false},
		{"0.10.25", "v0.11.0", true},
		{"0.9.9", "v0.10.0", true},
		{"0.8.5-dev", "v0.10.25", true},
		{"0.10.25-test", "v0.10.25", false},
		{"test", "v0.10.25", false},
		{"0.10.25", "invalid", false},
	} {
		if got := versionOutdated(tc.current, tc.latest); got != tc.want {
			t.Fatalf("versionOutdated(%q, %q) = %v, want %v", tc.current, tc.latest, got, tc.want)
		}
	}
}

func TestSettingsShowsOutdatedVersionMarker(t *testing.T) {
	m := readyModel(t)
	m.version = "0.10.25"
	m.versionCheck = func(context.Context) (string, error) {
		return "v0.11.0", nil
	}
	next, _ := m.Update(m.checkVersionCmd()())
	m = next.(model)
	m, _ = press(m, ',')
	view := ansi.Strip(m.View().Content)
	if !strings.Contains(view, "Version  v0.10.25") || !strings.Contains(view, "version outdated") {
		t.Fatalf("settings did not show outdated marker: %q", view)
	}

	for _, latest := range []string{"v0.10.25", "v0.10.24"} {
		m := readyModel(t)
		m.version = "0.10.25"
		m.versionCheck = func(context.Context) (string, error) {
			return latest, nil
		}
		next, _ := m.Update(m.checkVersionCmd()())
		m = next.(model)
		m, _ = press(m, ',')
		if strings.Contains(ansi.Strip(m.View().Content), "version outdated") {
			t.Fatalf("latest %q should not be marked outdated", latest)
		}
	}

	m = readyModel(t)
	m.settings.Language = "zh-CN"
	m.version = "0.10.25"
	m.versionCheck = func(context.Context) (string, error) {
		return "", errors.New("offline")
	}
	next, _ = m.Update(m.checkVersionCmd()())
	m = next.(model)
	m, _ = press(m, ',')
	if strings.Contains(ansi.Strip(m.View().Content), "版本过期") {
		t.Fatal("failed version check showed outdated marker")
	}

	m.latestVersion = "v0.11.0"
	if view := ansi.Strip(m.View().Content); !strings.Contains(view, "版本过期") {
		t.Fatalf("localized outdated marker missing: %q", view)
	}
}
