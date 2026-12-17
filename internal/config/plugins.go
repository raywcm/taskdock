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
	"syscall"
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

func checkPluginDir(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("plugin directory must not be a symlink: %s", dir)
	}
	if !info.IsDir() {
		return fmt.Errorf("plugin directory is not a directory: %s", dir)
	}
	if info.Mode().Perm()&0077 != 0 {
		return fmt.Errorf("plugin directory must be private (0700): %s", dir)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(stat.Uid) != os.Getuid() {
		return fmt.Errorf("plugin directory belongs to another user: %s", dir)
	}
	return nil
}

func ensurePluginDir(dir string) error {
	if dir == "" {
		return errors.New("plugin directory is required")
	}
	if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(dir, 0700); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	return checkPluginDir(dir)
}

func checkPluginManifestInfo(full string, info os.FileInfo) error {
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("manifest must not be a symlink: %s", full)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("manifest is not a regular file: %s", full)
	}
	if info.Mode().Perm()&0077 != 0 {
		return fmt.Errorf("manifest must be private (0600): %s", full)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(stat.Uid) != os.Getuid() {
		return fmt.Errorf("manifest belongs to another user: %s", full)
	}
	if info.Size() > 64*1024 {
		return fmt.Errorf("manifest exceeds size limit: %s", full)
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
	if err := ensurePluginDir(dir); err != nil {
		return "", err
	}
	dest := filepath.Join(dir, p.ID+".json")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", err
	}
	var stale []string
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, ".json") {
			continue
		}
		full := filepath.Join(dir, name)
		if full == dest {
			info, lerr := os.Lstat(full)
			if errors.Is(lerr, os.ErrNotExist) {
				continue
			}
			if lerr != nil {
				return "", lerr
			}
			if info.Mode()&os.ModeSymlink != 0 {
				return "", fmt.Errorf("unsafe plugin manifest path %s: manifest must not be a symlink", dest)
			}
			if !info.Mode().IsRegular() {
				return "", fmt.Errorf("plugin manifest path is not a regular file: %s", dest)
			}
			if info.Size() > 64*1024 {
				return "", fmt.Errorf("plugin manifest path exceeds size limit: %s", dest)
			}
			data, rerr := readBoundedManifest(full)
			if rerr != nil && info.Mode().IsRegular() && info.Size() <= 64*1024 {
				if f, err := os.OpenFile(full, os.O_RDONLY|syscall.O_NOFOLLOW, 0); err == nil {
					data, _ = io.ReadAll(io.LimitReader(f, 64*1024+1))
					_ = f.Close()
				}
			}
			if len(data) <= 64*1024 {
				if existingID := manifestID(data); existingID != "" && existingID != p.ID {
					return "", fmt.Errorf("manifest path %s already declares plugin %q; refusing to overwrite", dest, existingID)
				}
			}
			continue
		}
		data, rerr := readBoundedManifest(full)
		if rerr != nil {
			continue
		}
		if manifestID(data) == p.ID {
			stale = append(stale, full)
		}
	}
	data, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return "", err
	}
	data = append(data, '\n')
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
	for _, old := range stale {
		if err := os.Remove(old); err != nil && !errors.Is(err, os.ErrNotExist) {
			return dest, fmt.Errorf("saved %s but could not remove duplicate manifest %s: %w", dest, old, err)
		}
	}
	return dest, nil
}

func manifestID(data []byte) string {
	var manifest struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(data, &manifest) != nil {
		return ""
	}
	return strings.TrimSpace(manifest.ID)
}

func readBoundedManifest(full string) ([]byte, error) {
	info, err := os.Lstat(full)
	if err != nil {
		return nil, err
	}
	if err := checkPluginManifestInfo(full, info); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(full, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	finfo, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if err := checkPluginManifestInfo(full, finfo); err != nil {
		return nil, err
	}
	if !os.SameFile(info, finfo) {
		return nil, fmt.Errorf("manifest changed while opening: %s", full)
	}
	data, err := io.ReadAll(io.LimitReader(f, 64*1024+1))
	if err != nil {
		return nil, err
	}
	if len(data) > 64*1024 {
		return nil, fmt.Errorf("manifest exceeds size limit: %s", full)
	}
	return data, nil
}

// RemovePlugin deletes every readable *.json manifest in dir whose declared ID
// matches id. Malformed, unsafe, and non-regular entries are skipped.
func RemovePlugin(dir, id string) (string, error) {
	id = strings.TrimSpace(id)
	if !validPluginID(id) {
		return "", fmt.Errorf("invalid plugin id %q", id)
	}
	if err := checkPluginDir(dir); err != nil {
		return "", err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", err
	}
	var removed []string
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		full := filepath.Join(dir, entry.Name())
		data, rerr := readBoundedManifest(full)
		if rerr != nil {
			continue
		}
		var manifest struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(data, &manifest) != nil || strings.TrimSpace(manifest.ID) != id {
			continue
		}
		if err := os.Remove(full); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return "", err
		}
		removed = append(removed, full)
	}
	if len(removed) == 0 {
		return "", os.ErrNotExist
	}
	canonical := filepath.Join(dir, id+".json")
	for _, path := range removed {
		if path == canonical {
			return path, nil
		}
	}
	return removed[0], nil
}

type pluginCandidate struct {
	plugin   Plugin
	filename string
}

// DiscoverPluginsWithIssues reads all valid plugin manifests from
// <stateDir>/plugins and (when includeUserDir is true) UserPluginsDir(),
// reporting skipped invalid or duplicate entries without failing discovery.
func DiscoverPluginsWithIssues(stateDir string, includeUserDir bool) ([]Plugin, []error) {
	dirs := make([]string, 0, 2)
	if stateDir != "" {
		dirs = append(dirs, filepath.Join(stateDir, "plugins"))
	}
	var issues []error
	if includeUserDir {
		userDir, err := UserPluginsDir()
		if err != nil {
			issues = append(issues, fmt.Errorf("user plugin directory: %w", err))
		} else if userDir != "" && (len(dirs) == 0 || dirs[len(dirs)-1] != userDir) {
			dirs = append(dirs, userDir)
		}
	}
	seen := make(map[string]bool)
	var plugins []Plugin
	for _, dir := range dirs {
		if err := checkPluginDir(dir); err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				issues = append(issues, err)
			}
			continue
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			issues = append(issues, fmt.Errorf("read plugin directory %s: %w", dir, err))
			continue
		}
		byID := make(map[string][]pluginCandidate)
		for _, entry := range entries {
			if !strings.HasSuffix(entry.Name(), ".json") {
				continue
			}
			full := filepath.Join(dir, entry.Name())
			data, rerr := readBoundedManifest(full)
			if rerr != nil {
				issues = append(issues, rerr)
				continue
			}
			var p Plugin
			if err := json.Unmarshal(data, &p); err != nil {
				issues = append(issues, fmt.Errorf("invalid plugin manifest %s: %w", full, err))
				continue
			}
			p.ID = strings.TrimSpace(p.ID)
			if len(p.Command) > 0 {
				p.Command[0] = strings.TrimSpace(p.Command[0])
			}
			if err := ValidatePlugin(p); err != nil {
				issues = append(issues, fmt.Errorf("invalid plugin manifest %s: %w", full, err))
				continue
			}
			p.Source = full
			byID[p.ID] = append(byID[p.ID], pluginCandidate{plugin: p, filename: entry.Name()})
		}
		for id, candidates := range byID {
			chosen := 0
			for i, candidate := range candidates {
				if candidate.filename == id+".json" && candidates[chosen].filename != id+".json" {
					chosen = i
				}
			}
			for i, candidate := range candidates {
				if i != chosen {
					issues = append(issues, fmt.Errorf("duplicate plugin id %q: ignoring %s; using %s", id, candidate.plugin.Source, candidates[chosen].plugin.Source))
				}
			}
			p := candidates[chosen].plugin
			if seen[p.ID] {
				continue
			}
			resolved := resolvePluginCommand(p)
			p.Resolved = resolved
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
	return plugins, issues
}

func resolvePluginCommand(p Plugin) string {
	name := p.Command[0]
	if resolved, err := exec.LookPath(name); err == nil {
		return resolved
	}
	if !strings.ContainsRune(name, filepath.Separator) {
		return findExecutable(name)
	}
	return ""
}

// DiscoverPlugins is DiscoverPluginsWithIssues without diagnostics.
func DiscoverPlugins(stateDir string, includeUserDir bool) []Plugin {
	plugins, _ := DiscoverPluginsWithIssues(stateDir, includeUserDir)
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
