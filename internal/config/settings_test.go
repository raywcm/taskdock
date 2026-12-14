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
	draft.SwitchLimitKB, draft.ShowResources = 128, false
	other := before
	other.Language, other.RefreshSeconds, other.DefaultTab, other.ColorMode = "fr", 5, "running", "dark"
	combined := other
	combined.SwitchLimitKB, combined.ShowResources = 128, false
	for _, pair := range [][2]Settings{{draft, other}, {other, draft}} {
		got, err := pair[0].EditsFrom(before)(pair[1])
		if err != nil || !got.Equal(combined) {
			t.Fatalf("merged preferences: %+v, %v", got, err)
		}
	}
}

func TestThemeAndColorModeCommands(t *testing.T) {
	s := Defaults()
	var err error
	for _, cmd := range [][2]string{{"color-mode", "light"}, {"theme", "terminal"}, {"theme", "dark"}} {
		s, err = With(s, cmd[0], cmd[1])
		if err != nil {
			t.Fatal(err)
		}
	}
	if s.Theme != "terminal" || s.ColorMode != "dark" {
		t.Fatalf("legacy command broke appearance: %+v", s)
	}
	var legacy Settings
	if err := json.Unmarshal([]byte(`{"schema_version":1,"language":"en","theme":"classic","color_mode":"light","refresh_seconds":2,"show_resources":true,"default_tab":"running"}`), &legacy); err != nil {
		t.Fatal(err)
	}
	if legacy.Theme != "terminal" || legacy.ColorMode != "light" || legacy.Validate() != nil {
		t.Fatalf("legacy classic theme did not migrate to terminal: %+v", legacy)
	}
	for _, cmd := range [][2]string{{"color-mode", "classic"}, {"theme", "classic"}, {"theme", "invalid"}} {
		if _, err := With(s, cmd[0], cmd[1]); err == nil {
			t.Fatalf("accepted %v", cmd)
		}
	}
}

func TestBurstLimitSettingsAndDefaults(t *testing.T) {
	if Defaults().SwitchLimitKB != 64 {
		t.Fatalf("expected default switch limit 64 KB, got %d", Defaults().SwitchLimitKB)
	}
	if Defaults().BurstLimitKB != 512 {
		t.Fatalf("expected default burst limit 512 KB, got %d", Defaults().BurstLimitKB)
	}
	var legacy Settings
	if err := json.Unmarshal([]byte(`{"schema_version":1,"language":"en","theme":"terminal","color_mode":"auto","refresh_seconds":2,"show_resources":true,"default_tab":"running"}`), &legacy); err != nil {
		t.Fatal(err)
	}
	if legacy.SwitchLimitKB != 64 || legacy.BurstLimitKB != 512 || legacy.Validate() != nil {
		t.Fatalf("legacy settings did not default limits to 64/512 KB: %+v", legacy)
	}
	for input, want := range map[string]int{"16k": 16, "32KB": 32, "64": 64, "128k": 128, "1m": 1024} {
		s, err := With(Defaults(), "switch-limit", input)
		if err != nil || s.SwitchLimitKB != want {
			t.Fatalf("switch-limit %q got (%d, %v), want %d", input, s.SwitchLimitKB, err, want)
		}
	}
	for _, bad := range []string{"0", "8k", "16m", "abc"} {
		if _, err := With(Defaults(), "switch-limit", bad); err == nil {
			t.Fatalf("expected error for switch-limit %q", bad)
		}
	}
	capped := Defaults()
	capped.SwitchLimitKB = 512
	capped.BurstLimitKB = 128
	if capped.EffectiveSwitchLimitKB() != 128 {
		t.Fatalf("expected effective switch limit clamped to burst limit 128, got %d", capped.EffectiveSwitchLimitKB())
	}
	for input, want := range map[string]int{"64k": 64, "256k": 256, "512KB": 512, "1024": 1024, "1m": 1024, "2m": 2048, "8MB": 8192} {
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
	if FormatBurstLimit(64) != "64 KB" || FormatBurstLimit(512) != "512 KB" || FormatBurstLimit(1024) != "1 MB" || FormatBurstLimit(2048) != "2 MB" {
		t.Fatalf("unexpected formatting: %q / %q / %q", FormatBurstLimit(512), FormatBurstLimit(1024), FormatBurstLimit(2048))
	}
	if !Defaults().ShowPreview || !legacy.ShowPreview || !Defaults().Mouse || !legacy.Mouse {
		t.Fatalf("expected ShowPreview and Mouse default true for defaults and legacy JSON: %+v / %+v", Defaults(), legacy)
	}
	s, err := With(Defaults(), "preview", "off")
	if err != nil || s.ShowPreview {
		t.Fatalf("preview off failed: %+v %v", s, err)
	}
	s, err = With(s, "mouse", "off")
	if err != nil || s.Mouse {
		t.Fatalf("mouse off failed: %+v %v", s, err)
	}
	rawMouseOff, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	var roundtrip Settings
	if err := json.Unmarshal(rawMouseOff, &roundtrip); err != nil || roundtrip.Mouse || roundtrip.ShowPreview {
		t.Fatalf("mouse/preview false did not survive JSON roundtrip: %+v err=%v", roundtrip, err)
	}
	s, err = With(s, "plugin:metra", "off")
	if err != nil || s.PluginEnabled("metra") {
		t.Fatalf("plugin disable failed: %+v %v", s, err)
	}
	s, err = With(s, "plugin:metra", "on")
	if err != nil || !s.PluginEnabled("metra") {
		t.Fatalf("plugin re-enable failed: %+v %v", s, err)
	}
	// JSON snake_case keys from `settings --json` must also be accepted by `settings set`.
	snakeCases := [][2]string{
		{"refresh_seconds", "5"},
		{"show_resources", "false"},
		{"show_preview", "false"},
		{"show_tmux", "false"},
		{"color_mode", "dark"},
		{"default_tab", "running"},
		{"switch_limit_kb", "32"},
		{"burst_limit_kb", "1024"},
	}
	cur := Defaults()
	for _, kv := range snakeCases {
		next, err := With(cur, kv[0], kv[1])
		if err != nil {
			t.Fatalf("With(%q, %q) failed: %v", kv[0], kv[1], err)
		}
		cur = next
	}
	if cur.RefreshSeconds != 5 || cur.ShowResources || cur.ShowPreview || cur.ShowTmux || cur.ColorMode != "dark" || cur.SwitchLimitKB != 32 || cur.BurstLimitKB != 1024 {
		t.Fatalf("snake_case settings not applied: %+v", cur)
	}
}
