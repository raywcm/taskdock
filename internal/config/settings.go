package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/raywcm/taskdock/internal/i18n"
)

const (
	DefaultSwitchLimitKB = 64
	MinSwitchLimitKB     = 16
	MaxSwitchLimitKB     = 8192

	DefaultBurstLimitKB = 512
	MinBurstLimitKB     = 64
	MaxBurstLimitKB     = 8192
)

type Settings struct {
	SchemaVersion   int      `json:"schema_version"`
	Language        string   `json:"language"`
	Theme           string   `json:"theme"`
	ColorMode       string   `json:"color_mode"`
	RefreshSeconds  int      `json:"refresh_seconds"`
	ShowResources   bool     `json:"show_resources"`
	ShowPreview     bool     `json:"show_preview"`
	ShowTmux        bool     `json:"show_tmux"`
	Mouse           bool     `json:"mouse"`
	DefaultTab      string   `json:"default_tab"`
	SwitchLimitKB   int      `json:"switch_limit_kb,omitempty"`
	BurstLimitKB    int      `json:"burst_limit_kb,omitempty"`
	DisabledPlugins []string `json:"disabled_plugins,omitempty"`
}

// Older files stored the color mode in theme. An explicit color_mode wins.
func (s *Settings) UnmarshalJSON(data []byte) error {
	type fields Settings
	doc := struct {
		*fields
		ColorMode   *string `json:"color_mode"`
		ShowPreview *bool   `json:"show_preview"`
		ShowTmux    *bool   `json:"show_tmux"`
		Mouse       *bool   `json:"mouse"`
	}{fields: (*fields)(s)}
	if err := json.Unmarshal(data, &doc); err != nil {
		return err
	}
	if slices.Contains(ColorModes(), s.Theme) {
		s.ColorMode, s.Theme = s.Theme, Defaults().Theme
	} else if s.Theme == "classic" || s.Theme == "" {
		s.Theme = Defaults().Theme
	}
	if doc.ColorMode != nil {
		s.ColorMode = *doc.ColorMode
	}
	if doc.ShowPreview == nil {
		s.ShowPreview = true
	} else {
		s.ShowPreview = *doc.ShowPreview
	}
	if doc.ShowTmux == nil {
		s.ShowTmux = true
	} else {
		s.ShowTmux = *doc.ShowTmux
	}
	if doc.Mouse == nil {
		s.Mouse = true
	} else {
		s.Mouse = *doc.Mouse
	}
	if s.DefaultTab == "stop" || s.DefaultTab == "tmux" || s.DefaultTab == "browse" {
		s.DefaultTab = "running"
	}
	if s.SwitchLimitKB == 0 {
		s.SwitchLimitKB = DefaultSwitchLimitKB
	}
	if s.BurstLimitKB == 0 {
		s.BurstLimitKB = DefaultBurstLimitKB
	}
	s.DisabledPlugins = normalizeDisabledPlugins(s.DisabledPlugins)
	return nil
}

func normalizeDisabledPlugins(ids []string) []string {
	if len(ids) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(ids))
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if validPluginID(id) && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	if len(out) == 0 {
		return nil
	}
	slices.Sort(out)
	return out
}

func (s Settings) PluginEnabled(id string) bool {
	return !slices.Contains(s.DisabledPlugins, id)
}

func (s Settings) Equal(other Settings) bool {
	return s.SchemaVersion == other.SchemaVersion &&
		s.Language == other.Language &&
		s.Theme == other.Theme &&
		s.ColorMode == other.ColorMode &&
		s.RefreshSeconds == other.RefreshSeconds &&
		s.ShowResources == other.ShowResources &&
		s.ShowPreview == other.ShowPreview &&
		s.ShowTmux == other.ShowTmux &&
		s.Mouse == other.Mouse &&
		s.DefaultTab == other.DefaultTab &&
		s.SwitchLimitKB == other.SwitchLimitKB &&
		s.BurstLimitKB == other.BurstLimitKB &&
		slices.Equal(s.DisabledPlugins, other.DisabledPlugins)
}

func (s *Settings) SetPluginEnabled(id string, enabled bool) {
	id = strings.TrimSpace(id)
	if !validPluginID(id) {
		return
	}
	filtered := make([]string, 0, len(s.DisabledPlugins)+1)
	for _, existing := range s.DisabledPlugins {
		if existing != id {
			filtered = append(filtered, existing)
		}
	}
	if !enabled {
		filtered = append(filtered, id)
	}
	s.DisabledPlugins = normalizeDisabledPlugins(filtered)
}

// SettingsEdit applies a change to the latest stored preferences under the catalog lock.
type SettingsEdit func(Settings) (Settings, error)

// EditsFrom keeps fields another frontend changed while this draft was open.
func (draft Settings) EditsFrom(before Settings) SettingsEdit {
	return func(current Settings) (Settings, error) {
		if draft.Language != before.Language {
			current.Language = draft.Language
		}
		if draft.Theme != before.Theme {
			current.Theme = draft.Theme
		}
		if draft.ColorMode != before.ColorMode {
			current.ColorMode = draft.ColorMode
		}
		if draft.RefreshSeconds != before.RefreshSeconds {
			current.RefreshSeconds = draft.RefreshSeconds
		}
		if draft.ShowResources != before.ShowResources {
			current.ShowResources = draft.ShowResources
		}
		if draft.ShowPreview != before.ShowPreview {
			current.ShowPreview = draft.ShowPreview
		}
		if draft.ShowTmux != before.ShowTmux {
			current.ShowTmux = draft.ShowTmux
		}
		if draft.Mouse != before.Mouse {
			current.Mouse = draft.Mouse
		}
		if draft.DefaultTab != before.DefaultTab {
			current.DefaultTab = draft.DefaultTab
		}
		if draft.SwitchLimitKB != before.SwitchLimitKB {
			current.SwitchLimitKB = draft.SwitchLimitKB
		}
		if draft.BurstLimitKB != before.BurstLimitKB {
			current.BurstLimitKB = draft.BurstLimitKB
		}
		if !slices.Equal(draft.DisabledPlugins, before.DisabledPlugins) {
			// Apply per-plugin toggle deltas so edits from another frontend persist.
			seen := make(map[string]bool)
			for _, id := range before.DisabledPlugins {
				seen[id] = true
			}
			for _, id := range draft.DisabledPlugins {
				seen[id] = true
			}
			for id := range seen {
				if draft.PluginEnabled(id) != before.PluginEnabled(id) {
					current.SetPluginEnabled(id, draft.PluginEnabled(id))
				}
			}
		}
		return current, nil
	}
}

func Defaults() Settings {
	return Settings{
		SchemaVersion:  1,
		Language:       "auto",
		Theme:          "terminal",
		ColorMode:      "auto",
		RefreshSeconds: 2,
		ShowResources:  true,
		ShowPreview:    true,
		ShowTmux:       true,
		Mouse:          true,
		DefaultTab:     "running",
		SwitchLimitKB:  DefaultSwitchLimitKB,
		BurstLimitKB:   DefaultBurstLimitKB,
	}
}

func Themes() []string          { return []string{"terminal"} }
func ColorModes() []string      { return []string{"auto", "dark", "light"} }
func SwitchLimitOptions() []int { return []int{16, 32, 64, 128, 256, 512, 1024} }
func BurstLimitOptions() []int  { return []int{64, 128, 256, 512, 1024, 2048, 8192} }

// EffectiveSwitchLimitKB returns the fast-transfer replay limit bounded by the
// full history limit so quick switches never transfer more than full history.
func (s Settings) EffectiveSwitchLimitKB() int {
	sw := s.SwitchLimitKB
	if sw <= 0 {
		sw = DefaultSwitchLimitKB
	}
	full := s.BurstLimitKB
	if full <= 0 {
		full = DefaultBurstLimitKB
	}
	return min(sw, full)
}

func FormatBurstLimit(kb int) string {
	if kb <= 0 {
		kb = DefaultBurstLimitKB
	}
	if kb >= 1024 && kb%1024 == 0 {
		return fmt.Sprintf("%d MB", kb/1024)
	}
	return fmt.Sprintf("%d KB", kb)
}

func ParseBurstLimitKB(value string) (int, error) {
	return parseByteLimitKB("burst-limit", value, MinBurstLimitKB, MaxBurstLimitKB)
}

func ParseSwitchLimitKB(value string) (int, error) {
	return parseByteLimitKB("switch-limit", value, MinSwitchLimitKB, MaxSwitchLimitKB)
}

func parseByteLimitKB(name, value string, minKB, maxKB int) (int, error) {
	v := strings.TrimSpace(strings.ToLower(value))
	if v == "" {
		return 0, fmt.Errorf("%s must be between %s and %s (e.g. 64k, 512k, 2m, 8m)", name, FormatBurstLimit(minKB), FormatBurstLimit(maxKB))
	}
	mult := 1
	switch {
	case strings.HasSuffix(v, "mib"):
		mult = 1024
		v = strings.TrimSuffix(v, "mib")
	case strings.HasSuffix(v, "mb"):
		mult = 1024
		v = strings.TrimSuffix(v, "mb")
	case strings.HasSuffix(v, "m"):
		mult = 1024
		v = strings.TrimSuffix(v, "m")
	case strings.HasSuffix(v, "kib"):
		v = strings.TrimSuffix(v, "kib")
	case strings.HasSuffix(v, "kb"):
		v = strings.TrimSuffix(v, "kb")
	case strings.HasSuffix(v, "k"):
		v = strings.TrimSuffix(v, "k")
	}
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("%s must be between %s and %s (e.g. 64k, 512k, 2m, 8m)", name, FormatBurstLimit(minKB), FormatBurstLimit(maxKB))
	}
	if n > maxKB/mult {
		return 0, fmt.Errorf("%s must be between %d KB and %d KB", name, minKB, maxKB)
	}
	kb := n * mult
	if kb < minKB || kb > maxKB {
		return 0, fmt.Errorf("%s must be between %d KB and %d KB", name, minKB, maxKB)
	}
	return kb, nil
}

func (s Settings) Validate() error {
	if s.SchemaVersion != 1 {
		return errors.New("unsupported settings schema")
	}
	if !SupportedLanguage(s.Language) {
		return fmt.Errorf("language must be one of %s", strings.Join(LanguageCodes(), ", "))
	}
	if !slices.Contains(Themes(), s.Theme) {
		return fmt.Errorf("theme must be one of %s", strings.Join(Themes(), ", "))
	}
	if !slices.Contains(ColorModes(), s.ColorMode) {
		return fmt.Errorf("color-mode must be one of %s", strings.Join(ColorModes(), ", "))
	}
	if s.RefreshSeconds != 1 && s.RefreshSeconds != 2 && s.RefreshSeconds != 5 {
		return errors.New("refresh interval must be 1, 2 or 5 seconds")
	}
	if s.DefaultTab != "running" {
		return errors.New("default tab must be running")
	}
	if s.SwitchLimitKB < MinSwitchLimitKB || s.SwitchLimitKB > MaxSwitchLimitKB {
		return fmt.Errorf("switch limit must be between %d KB and %d KB", MinSwitchLimitKB, MaxSwitchLimitKB)
	}
	if s.BurstLimitKB < MinBurstLimitKB || s.BurstLimitKB > MaxBurstLimitKB {
		return fmt.Errorf("burst limit must be between %d KB and %d KB", MinBurstLimitKB, MaxBurstLimitKB)
	}
	return nil
}

type LanguageOption = i18n.LanguageOption

func Languages() []LanguageOption        { return i18n.Languages() }
func LanguageCodes() []string            { return i18n.LanguageCodes() }
func SupportedLanguage(code string) bool { return i18n.SupportedLanguage(code) }
func LanguageName(code string) string    { return i18n.LanguageName(code) }
func Language(setting string) string     { return i18n.Language(setting) }

func With(s Settings, key, value string) (Settings, error) {
	switch key {
	case "language":
		s.Language = value
	case "theme":
		if slices.Contains(ColorModes(), value) { // Legacy CLI spelling.
			s.ColorMode = value
		} else {
			s.Theme = value
		}
	case "color-mode", "color_mode":
		s.ColorMode = value
	case "refresh", "refresh_seconds":
		switch value {
		case "1":
			s.RefreshSeconds = 1
		case "2":
			s.RefreshSeconds = 2
		case "5":
			s.RefreshSeconds = 5
		default:
			return s, errors.New("refresh must be 1, 2 or 5")
		}
	case "resources", "show_resources":
		switch value {
		case "on", "true":
			s.ShowResources = true
		case "off", "false":
			s.ShowResources = false
		default:
			return s, errors.New("resources must be on or off")
		}
	case "preview", "show_preview":
		switch value {
		case "on", "true":
			s.ShowPreview = true
		case "off", "false":
			s.ShowPreview = false
		default:
			return s, errors.New("preview must be on or off")
		}
	case "tmux", "show_tmux":
		switch value {
		case "on", "true":
			s.ShowTmux = true
		case "off", "false":
			s.ShowTmux = false
		default:
			return s, errors.New("tmux must be on or off")
		}
	case "mouse":
		switch value {
		case "on", "true":
			s.Mouse = true
		case "off", "false":
			s.Mouse = false
		default:
			return s, errors.New("mouse must be on or off")
		}
	case "default-tab", "default_tab":
		s.DefaultTab = value
	case "switch-limit", "switch_limit_kb":
		kb, err := ParseSwitchLimitKB(value)
		if err != nil {
			return s, err
		}
		s.SwitchLimitKB = kb
	case "burst-limit", "burst_limit_kb":
		kb, err := ParseBurstLimitKB(value)
		if err != nil {
			return s, err
		}
		s.BurstLimitKB = kb
	default:
		if id, ok := strings.CutPrefix(key, "plugin:"); ok && validPluginID(id) {
			switch value {
			case "on", "true":
				s.SetPluginEnabled(id, true)
			case "off", "false":
				s.SetPluginEnabled(id, false)
			default:
				return s, errors.New("plugin setting must be on or off")
			}
			break
		}
		return s, fmt.Errorf("unknown setting %q", key)
	}
	return s, s.Validate()
}
