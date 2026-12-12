package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/raywcm/taskdock/internal/config"
	"github.com/raywcm/taskdock/internal/service"
	"github.com/spf13/cobra"
)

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
			settings, err := m.Settings()
			if err != nil {
				settings = config.Defaults()
			}
			plugins := config.DiscoverPlugins(m.Store.Root(), includeUser())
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
				if _, err := fmt.Fprintf(cmd.OutOrStdout(), "%s\t%s\t%s\t%s%s\n",
					p.ID, p.DisplayTitle(""), status, strings.Join(p.Command, " "), extra); err != nil {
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
			dir, err := targetDir()
			if err != nil {
				return err
			}
			dest, err := config.SavePlugin(dir, p)
			if err != nil {
				return err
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
			for _, dir := range dirs {
				dest, err := config.RemovePlugin(dir, id)
				if err == nil {
					_, err = fmt.Fprintln(cmd.OutOrStdout(), dest)
					return err
				}
				if !errors.Is(err, os.ErrNotExist) {
					return err
				}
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
