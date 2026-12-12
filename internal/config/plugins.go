package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	ID        string            `json:"id"`
	Title     string            `json:"title"`
	Titles    map[string]string `json:"titles,omitempty"`
	Command   []string          `json:"command"`
	Order     int               `json:"order,omitempty"`
	KeepAlive bool              `json:"keep_alive,omitempty"`
	Env       map[string]string `json:"env,omitempty"`
	Resolved  string            `json:"-"`
	Source    string            `json:"-"`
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

// ValidatePlugin verifies that a plugin manifest has a valid ID, command, and env.
func ValidatePlugin(p Plugin) error {
	id := strings.TrimSpace(p.ID)
	if !validPluginID(id) {
		return fmt.Errorf("invalid plugin id %q: use 1-40 ASCII letters, digits, '-' or '_'", p.ID)
	}
	if len(p.Command) == 0 || strings.TrimSpace(p.Command[0]) == "" {
		return errors.New("plugin command is required")
	}
	for _, arg := range p.Command {
		if strings.ContainsRune(arg, 0) {
			return errors.New("plugin command must not contain NUL bytes")
		}
	}
	for k, v := range p.Env {
		if k == "" || strings.ContainsAny(k, "=\x00") || strings.ContainsRune(v, 0) {
			return fmt.Errorf("invalid plugin env entry %q", k)
		}
	}
	return nil
}

// SavePlugin writes a plugin manifest atomically to <dir>/<id>.json.
func SavePlugin(dir string, p Plugin) (string, error) {
	p.ID = strings.TrimSpace(p.ID)
	if len(p.Command) > 0 {
		p.Command = append([]string(nil), p.Command...)
		p.Command[0] = strings.TrimSpace(p.Command[0])
	}
	if err := ValidatePlugin(p); err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	data, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return "", err
	}
	data = append(data, '\n')
	dest := filepath.Join(dir, p.ID+".json")
	tmp, err := os.CreateTemp(dir, "."+p.ID+".*.tmp")
	if err != nil {
		return "", err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return "", err
	}
	if err := tmp.Chmod(0600); err != nil {
		_ = tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	if err := os.Rename(tmpPath, dest); err != nil {
		return "", err
	}
	cleanup = false
	return dest, nil
}

func readBoundedManifest(full string) ([]byte, error) {
	info, err := os.Stat(full)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > 64*1024 {
		return nil, errors.New("manifest is not a bounded regular file")
	}
	f, err := os.Open(full)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 64*1024+1))
	if err != nil || len(data) > 64*1024 {
		return nil, errors.New("manifest exceeds size limit")
	}
	return data, nil
}

// RemovePlugin deletes <dir>/<id>.json, or any *.json manifest in dir with matching ID.
func RemovePlugin(dir, id string) (string, error) {
	id = strings.TrimSpace(id)
	if !validPluginID(id) {
		return "", fmt.Errorf("invalid plugin id %q", id)
	}
	dest := filepath.Join(dir, id+".json")
	if err := os.Remove(dest); err == nil || !errors.Is(err, os.ErrNotExist) {
		return dest, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", os.ErrNotExist
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		full := filepath.Join(dir, entry.Name())
		data, rerr := readBoundedManifest(full)
		if rerr != nil {
			continue
		}
		var p Plugin
		if json.Unmarshal(data, &p) == nil && strings.TrimSpace(p.ID) == id {
			if err := os.Remove(full); err != nil {
				return "", err
			}
			return full, nil
		}
	}
	return "", os.ErrNotExist
}

// DiscoverPlugins reads all valid plugin manifests from <stateDir>/plugins
// and (when includeUserDir is true) UserPluginsDir(), including plugins whose
// executable is not currently found on PATH (Resolved == "").
func DiscoverPlugins(stateDir string, includeUserDir bool) []Plugin {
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
			data, err := readBoundedManifest(full)
			if err != nil {
				continue
			}
			var p Plugin
			if err := json.Unmarshal(data, &p); err != nil {
				continue
			}
			p.ID = strings.TrimSpace(p.ID)
			if len(p.Command) > 0 {
				p.Command[0] = strings.TrimSpace(p.Command[0])
			}
			if ValidatePlugin(p) != nil || seen[p.ID] {
				continue
			}
			if resolved, err := exec.LookPath(p.Command[0]); err == nil {
				p.Resolved = resolved
			} else if !strings.ContainsRune(p.Command[0], filepath.Separator) {
				if resolved := findExecutable(p.Command[0]); resolved != "" {
					p.Resolved = resolved
				}
			}
			p.Source = full
			seen[p.ID] = true
			plugins = append(plugins, p)
		}
	}
	// Built-in zero-config discovery for metra when installed on the host and
	// not explicitly overridden by a user or state-dir manifest.
	if includeUserDir && !seen["metra"] {
		if resolved := findExecutable("metra"); resolved != "" {
			plugins = append(plugins, Plugin{
				ID:    "metra",
				Title: "Monitor",
				Titles: map[string]string{
					"en":    "Monitor",
					"zh-CN": "性能",
					"ja":    "モニター",
					"fr":    "Moniteur",
					"es":    "Monitor",
				},
				Command:   []string{resolved},
				Order:     10,
				KeepAlive: true,
				Resolved:  resolved,
				Source:    "builtin",
			})
			seen["metra"] = true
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

func findExecutable(name string) string {
	if resolved, err := exec.LookPath(name); err == nil {
		return resolved
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	for _, candidate := range []string{
		filepath.Join(home, ".local", "bin", name),
		filepath.Join(home, ".cargo", "bin", name),
		filepath.Join(home, "bin", name),
	} {
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() && info.Mode()&0111 != 0 {
			return candidate
		}
	}
	return ""
}

// LoadPlugins discovers valid, installed tab plugins from <stateDir>/plugins
// and (when includeUserDir is true) UserPluginsDir(). Manifests in stateDir
// override user-wide manifests with the same ID.
func LoadPlugins(stateDir string, includeUserDir bool) []Plugin {
	all := DiscoverPlugins(stateDir, includeUserDir)
	plugins := make([]Plugin, 0, len(all))
	for _, p := range all {
		if p.Resolved != "" {
			plugins = append(plugins, p)
		}
	}
	return plugins
}
