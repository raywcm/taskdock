package config

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
)

// Plugin describes an external terminal tool that contributes a tab to the TUI.
// Manifests are JSON files placed in ~/.config/taskdock/plugins/ or
// <state-dir>/plugins/. A plugin is only activated when its executable is found.
type Plugin struct {
	ID       string            `json:"id"`
	Title    string            `json:"title"`
	Titles   map[string]string `json:"titles,omitempty"`
	Command  []string          `json:"command"`
	Order    int               `json:"order,omitempty"`
	Env      map[string]string `json:"env,omitempty"`
	Resolved string            `json:"-"`
	Source   string            `json:"-"`
}

// DisplayTitle returns the localized tab label for lang, falling back to
// English, Title, and finally ID.
func (p Plugin) DisplayTitle(lang string) string {
	if p.Titles != nil {
		if label := strings.TrimSpace(p.Titles[lang]); label != "" {
			return label
		}
		if base, _, ok := strings.Cut(lang, "-"); ok {
			if label := strings.TrimSpace(p.Titles[base]); label != "" {
				return label
			}
		}
		if label := strings.TrimSpace(p.Titles["en"]); label != "" {
			return label
		}
	}
	if label := strings.TrimSpace(p.Title); label != "" {
		return label
	}
	return p.ID
}

func validPluginID(id string) bool {
	if len(id) == 0 || len(id) > 40 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

// UserPluginsDir returns the default user-wide plugin manifest directory
// ($XDG_CONFIG_HOME/taskdock/plugins or ~/.config/taskdock/plugins).
func UserPluginsDir() (string, error) {
	base := os.Getenv("XDG_CONFIG_HOME")
	if base == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		base = filepath.Join(home, ".config")
	}
	if !filepath.IsAbs(base) {
		return "", errors.New("XDG_CONFIG_HOME must be absolute")
	}
	return filepath.Join(filepath.Clean(base), "taskdock", "plugins"), nil
}

// LoadPlugins discovers valid, installed tab plugins from <stateDir>/plugins
// and (when includeUserDir is true) UserPluginsDir(). Manifests in stateDir
// override user-wide manifests with the same ID.
func LoadPlugins(stateDir string, includeUserDir bool) []Plugin {
	dirs := make([]string, 0, 2)
	if stateDir != "" {
		dirs = append(dirs, filepath.Join(stateDir, "plugins"))
	}
	if includeUserDir {
		if userDir, err := UserPluginsDir(); err == nil && userDir != "" {
			if len(dirs) == 0 || dirs[0] != userDir {
				dirs = append(dirs, userDir)
			}
		}
	}
	seen := make(map[string]bool)
	var plugins []Plugin
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
				continue
			}
			full := filepath.Join(dir, entry.Name())
			data, err := os.ReadFile(full)
			if err != nil || len(data) > 64*1024 {
				continue
			}
			var p Plugin
			if err := json.Unmarshal(data, &p); err != nil {
				continue
			}
			p.ID = strings.TrimSpace(p.ID)
			if !validPluginID(p.ID) || seen[p.ID] || len(p.Command) == 0 || strings.TrimSpace(p.Command[0]) == "" {
				continue
			}
			resolved, err := exec.LookPath(p.Command[0])
			if err != nil {
				continue
			}
			p.Resolved = resolved
			p.Source = full
			seen[p.ID] = true
			plugins = append(plugins, p)
		}
	}
	sort.Slice(plugins, func(i, j int) bool {
		if plugins[i].Order != plugins[j].Order {
			return plugins[i].Order < plugins[j].Order
		}
		return plugins[i].ID < plugins[j].ID
	})
	return plugins
}
