package config

import (
	"encoding/json"
	"testing"
)

func TestLanguageDetectionAndOverrides(t *testing.T) {
	t.Setenv("LC_ALL", "zh_CN.UTF-8")
	t.Setenv("LC_MESSAGES", "")
	t.Setenv("LANGUAGE", "")
	t.Setenv("LANG", "en_US.UTF-8")
	if Language("auto") != "zh-CN" || Language("en") != "en" {
		t.Fatal("locale priority or override failed")
	}
	t.Setenv("LC_ALL", "")
	if Language("auto") != "en" {
		t.Fatal("English fallback failed")
	}
}

func TestAllLanguagesValidateAndDetectRegionalLocales(t *testing.T) {
	for _, option := range Languages() {
		s := Defaults()
		s.Language = option.Code
		if err := s.Validate(); err != nil {
			t.Fatalf("%s rejected: %v", option.Code, err)
		}
		if LanguageName(option.Code) == "" {
			t.Fatal("missing native language name")
		}
	}
	for input, want := range map[string]string{"ja_JP.UTF-8": "ja", "es_MX.UTF-8": "es", "fr_CA.UTF-8": "fr", "en_GB.UTF-8": "en", "zh_CN.UTF-8": "zh-CN", "it:fr:en": "fr", "C.UTF-8": "en", "it_IT.UTF-8": "en"} {
		t.Setenv("LC_ALL", input)
		if got := Language("auto"); got != want {
			t.Fatalf("%s detected as %s, want %s", input, got, want)
		}
	}
	s := Defaults()
	s.Language = "unknown"
	if s.Validate() == nil {
		t.Fatal("unsupported persisted language accepted")
	}
}

func TestSettingsDraftAppliesOnlyLocalEdits(t *testing.T) {
	before := Defaults()
	draft := before
	draft.Theme, draft.ShowResources = "classic", false
	other := before
	other.Language, other.RefreshSeconds, other.DefaultTab, other.ColorMode = "fr", 5, "tmux", "dark"
	combined := other
	combined.Theme, combined.ShowResources = "classic", false
	for _, pair := range [][2]Settings{{draft, other}, {other, draft}} {
		got, err := pair[0].EditsFrom(before)(pair[1])
		if err != nil || got != combined {
			t.Fatalf("merged preferences: %+v, %v", got, err)
		}
	}
}

func TestThemeAndColorModeCommands(t *testing.T) {
	s := Defaults()
	var err error
	for _, cmd := range [][2]string{{"color-mode", "light"}, {"theme", "classic"}, {"theme", "dark"}} {
		s, err = With(s, cmd[0], cmd[1])
		if err != nil {
			t.Fatal(err)
		}
	}
	if s.Theme != "classic" || s.ColorMode != "dark" {
		t.Fatalf("legacy command overwrote theme: %+v", s)
	}
	for _, cmd := range [][2]string{{"color-mode", "classic"}, {"theme", "invalid"}} {
		if _, err := With(s, cmd[0], cmd[1]); err == nil {
			t.Fatalf("accepted %v", cmd)
		}
	}
}

func TestBurstLimitSettingsAndDefaults(t *testing.T) {
	if Defaults().BurstLimitKB != 1024 {
		t.Fatalf("expected default burst limit 1024 KB (1 MB), got %d", Defaults().BurstLimitKB)
	}
	var legacy Settings
	if err := json.Unmarshal([]byte(`{"schema_version":1,"language":"en","theme":"terminal","color_mode":"auto","refresh_seconds":2,"show_resources":true,"default_tab":"running"}`), &legacy); err != nil {
		t.Fatal(err)
	}
	if legacy.BurstLimitKB != 1024 || legacy.Validate() != nil {
		t.Fatalf("legacy settings did not default burst limit to 1024 KB: %+v", legacy)
	}
	for input, want := range map[string]int{"256k": 256, "512KB": 512, "1024": 1024, "1m": 1024, "2m": 2048, "8MB": 8192} {
		s, err := With(Defaults(), "burst-limit", input)
		if err != nil || s.BurstLimitKB != want {
			t.Fatalf("burst-limit %q got (%d, %v), want %d", input, s.BurstLimitKB, err, want)
		}
	}
	for _, bad := range []string{"0", "32k", "16m", "abc"} {
		if _, err := With(Defaults(), "burst-limit", bad); err == nil {
			t.Fatalf("expected error for burst-limit %q", bad)
		}
	}
	if FormatBurstLimit(512) != "512 KB" || FormatBurstLimit(1024) != "1 MB" || FormatBurstLimit(2048) != "2 MB" {
		t.Fatalf("unexpected formatting: %q / %q / %q", FormatBurstLimit(512), FormatBurstLimit(1024), FormatBurstLimit(2048))
	}
}
