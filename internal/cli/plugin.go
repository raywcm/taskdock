package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/raywcm/taskdock/internal/config"
	"github.com/raywcm/taskdock/internal/service"
	"github.com/spf13/cobra"
)

func escapePluginField(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if unicode.IsControl(r) {
				if r <= 0xff {
					fmt.Fprintf(&b, `\x%02x`, r)
				} else {
					fmt.Fprintf(&b, `\u%04x`, r)
				}
			} else {
				b.WriteRune(r)
			}
		}
	}
	return b.String()
}

func samePluginDir(a, b string) bool {
	aa, err := filepath.Abs(a)
	if err != nil {
		return false
	}
	bb, err := filepath.Abs(b)
	if err != nil {
		return false
	}
	return filepath.Clean(aa) == filepath.Clean(bb)
}

func pluginCommand(stateDir *string, openStore func() (*service.Manager, error)) *cobra.Command {
	includeUser := func() bool {
		return *stateDir == "" && os.Getenv("TDOCK_STATE_DIR") == "" && os.Getenv("MTASK_STATE_DIR") == ""
	}
	targetDir := func() (string, error) {
		if !includeUser() {
			m, err := openStore()
			if err != nil {
				return "", err
			}
			return filepath.Join(m.Store.Root(), "plugins"), nil
		}
		return config.UserPluginsDir()
	}

	root := &cobra.Command{
		Use:     "plugin",
		Aliases: []string{"plugins"},
		Short:   "Manage TUI tab plugins",
	}

	var listJSON bool
	ls := &cobra.Command{
		Use:     "ls",
		Aliases: []string{"list"},
		Short:   "List installed tab plugins",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			m, err := openStore()
			if err != nil {
				return err
			}
			if includeUser() {
				if _, err := config.UserPluginsDir(); err != nil {
					return err
				}
			}
			settings, err := m.Settings()
			if err != nil {
				settings = config.Defaults()
			}
			plugins, issues := config.DiscoverPluginsWithIssues(m.Store.Root(), includeUser())
			for _, issue := range issues {
				if _, err := fmt.Fprintf(cmd.ErrOrStderr(), "warning: %v\n", issue); err != nil {
					return err
				}
			}
			if listJSON {
				type item struct {
					config.Plugin
					Enabled   bool   `json:"enabled"`
					Available bool   `json:"available"`
					Resolved  string `json:"resolved,omitempty"`
					Source    string `json:"source,omitempty"`
				}
				items := make([]item, 0, len(plugins))
				for _, p := range plugins {
					items = append(items, item{
						Plugin:    p,
						Enabled:   settings.PluginEnabled(p.ID),
						Available: p.Resolved != "",
						Resolved:  p.Resolved,
						Source:    p.Source,
					})
				}
				enc := json.NewEncoder(cmd.OutOrStdout())
				enc.SetIndent("", "  ")
				return enc.Encode(items)
			}
			if len(plugins) == 0 {
				_, err := fmt.Fprintln(cmd.OutOrStdout(), "No plugins installed.")
				return err
			}
			for _, p := range plugins {
				status := "enabled"
				if p.Resolved == "" {
					status = "missing"
				} else if !settings.PluginEnabled(p.ID) {
					status = "disabled"
				}
				extra := ""
				if p.KeepAlive {
					extra = " [keep-alive]"
				}
				command := make([]string, len(p.Command))
				for i, arg := range p.Command {
					command[i] = escapePluginField(arg)
				}
				if _, err := fmt.Fprintf(cmd.OutOrStdout(), "%s\t%s\t%s\t%s%s\n",
					p.ID, escapePluginField(p.DisplayTitle("")), status, strings.Join(command, " "), extra); err != nil {
					return err
				}
			}
			return nil
		},
	}
	ls.Flags().BoolVar(&listJSON, "json", false, "print JSON")
	root.AddCommand(ls)

	var title, zhTitle string
	var order int
	var keepAlive bool
	add := &cobra.Command{
		Use:   "add <id> [flags] -- <command> [args...]",
		Short: "Install or update a tab plugin manifest",
		Args:  cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			id := strings.TrimSpace(args[0])
			command := args[1:]
			p := config.Plugin{
				ID:        id,
				Title:     strings.TrimSpace(title),
				Command:   command,
				Order:     order,
				KeepAlive: keepAlive,
			}
			if p.Title == "" {
				p.Title = id
			}
			if zh := strings.TrimSpace(zhTitle); zh != "" {
				p.Titles = map[string]string{
					"en":    p.Title,
					"zh-CN": zh,
				}
			}
			var overrideDir string
			if includeUser() {
				m, err := openStore()
				if err != nil {
					return err
				}
				overrideDir = filepath.Join(m.Store.Root(), "plugins")
			}
			dir, err := targetDir()
			if err != nil {
				return err
			}
			dest, err := config.SavePlugin(dir, p)
			if err != nil {
				return err
			}
			if overrideDir != "" && !samePluginDir(overrideDir, dir) {
				removed, rerr := config.RemovePlugin(overrideDir, p.ID)
				if rerr == nil {
					if _, err := fmt.Fprintf(cmd.ErrOrStderr(), "warning: removed overriding state-dir manifest %s\n", removed); err != nil {
						return err
					}
				} else if !errors.Is(rerr, os.ErrNotExist) {
					return fmt.Errorf("saved %s but could not remove overriding state-dir manifest: %w", dest, rerr)
				}
			}
			if _, lookErr := exec.LookPath(command[0]); lookErr != nil {
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "warning: command %q not found on PATH yet\n", command[0])
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), dest)
			return err
		},
	}
	add.Flags().StringVar(&title, "title", "", "tab title")
	add.Flags().StringVar(&zhTitle, "zh", "", "Chinese (zh-CN) tab title")
	add.Flags().IntVar(&order, "order", 0, "tab sort order")
	add.Flags().BoolVar(&keepAlive, "keep-alive", false, "keep plugin running when switching tabs")
	root.AddCommand(add)

	rm := &cobra.Command{
		Use:     "rm <id>",
		Aliases: []string{"remove", "delete"},
		Short:   "Remove a tab plugin manifest",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id := strings.TrimSpace(args[0])
			dirs := make([]string, 0, 2)
			var dirErr error
			if m, err := openStore(); err != nil {
				if !includeUser() {
					return err
				}
				dirErr = err
			} else {
				dirs = append(dirs, filepath.Join(m.Store.Root(), "plugins"))
			}
			if includeUser() {
				userDir, err := config.UserPluginsDir()
				if err != nil {
					if len(dirs) == 0 {
						return err
					}
					if dirErr == nil {
						dirErr = err
					}
				} else if len(dirs) == 0 || dirs[0] != userDir {
					dirs = append(dirs, userDir)
				}
			}
			removed := false
			for _, dir := range dirs {
				dest, err := config.RemovePlugin(dir, id)
				if err == nil {
					if _, err := fmt.Fprintln(cmd.OutOrStdout(), dest); err != nil {
						return err
					}
					removed = true
					continue
				}
				if !errors.Is(err, os.ErrNotExist) {
					return err
				}
			}
			if removed {
				return nil
			}
			if dirErr != nil {
				return dirErr
			}
			return fmt.Errorf("plugin %q not found", id)
		},
	}
	root.AddCommand(rm)

	return root
}
