package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/raywcm/taskdock/internal/config"
	"github.com/raywcm/taskdock/internal/daemon"
	"github.com/raywcm/taskdock/internal/i18n"
	"github.com/raywcm/taskdock/internal/ipc"
	"github.com/raywcm/taskdock/internal/metrics"
	"github.com/raywcm/taskdock/internal/protocol"
	"github.com/raywcm/taskdock/internal/service"
	"github.com/raywcm/taskdock/internal/task"
	"github.com/raywcm/taskdock/internal/terminal"
	"github.com/raywcm/taskdock/internal/tui"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

var Version = "0.8.5-dev"

type ExitError struct{ Code int }

func (e *ExitError) Error() string { return fmt.Sprintf("task exited with code %d", e.Code) }

func NewRoot() *cobra.Command {
	var stateDir string
	var noStatus bool
	openStore := func() (*service.Manager, error) {
		dir, err := config.StateDir(stateDir)
		if err != nil {
			return nil, err
		}
		return service.New(dir)
	}
	var root *cobra.Command
	open := openStore
	root = &cobra.Command{Use: "tdock", Short: "Independent terminal task manager", Version: Version, Args: cobra.NoArgs, SilenceUsage: true, SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			input, ok := cmd.InOrStdin().(*os.File)
			if !ok || !term.IsTerminal(int(input.Fd())) {
				return errors.New("TUI requires a terminal; use tdock ls --json")
			}
			output, ok := cmd.OutOrStdout().(*os.File)
			if !ok || !term.IsTerminal(int(output.Fd())) {
				return errors.New("TUI requires a terminal; use tdock ls --json")
			}
			manager, err := open()
			if err != nil {
				return err
			}
			size := terminal.CurrentSize(input)
			var notice error
			viewState := tui.State{Width: int(size.Cols), Height: int(size.Rows)}
			var conflict *task.Spec
			var nameConflict *service.NameConflictError
			var lastMain terminal.MainSessionCursor
			var touchedMain bool
			var pendingInput []byte
			var suppressScrollArrowsUntil time.Time
			var lastAttached, prevAttached task.ID
			pluginPool := tui.NewPluginPool()
			defer pluginPool.Close()
			// Keep the terminal in raw mode across TUI <-> attach transitions so
			// rapid post-detach keystrokes are neither echoed nor translated by
			// canonical mode (ICRNL would turn Enter '\r' into '\n' / Ctrl+J).
			return terminal.WithRawPause(input, func(pause func(func() error) error) error {
				syncOutput, probeUnread := terminal.ProbeSyncOutput(cmd.Context(), 80*time.Millisecond)
				pendingInput = probeUnread
				releaseSync := func(held bool) {
					if held {
						_, _ = io.WriteString(output, "\x1b[?2026l")
					}
				}
				cleanupExit := func(held bool) {
					releaseSync(held)
					_, _ = io.WriteString(output, "\x1b]2;\x07")
					if touchedMain {
						_ = terminal.ClearTerminal(output)
					} else {
						_ = terminal.ResetModesMain(output)
					}
				}
				includeUserPlugins := stateDir == "" && os.Getenv("TDOCK_STATE_DIR") == "" && os.Getenv("MTASK_STATE_DIR") == ""
				includeTmux := includeUserPlugins || os.Getenv("TDOCK_ENABLE_TMUX") == "1"
				attachTask := func(target task.Record, mode string, syncHeld, fullHistory bool) {
					current := target
					held := syncHeld
					full := fullHistory
					attachMode := mode
					for {
						if current.Resources == nil {
							for _, cached := range viewState.Tasks {
								if cached.Spec.ID == current.Spec.ID && cached.Resources != nil {
									resCopy := *cached.Resources
									current.Resources = &resCopy
									break
								}
							}
						}
						if lastAttached != "" && lastAttached != current.Spec.ID {
							prevAttached = lastAttached
						}
						lastAttached = current.Spec.ID
						viewState.Selected = current.Spec.ID
						res, attachErr := terminal.AttachWithOptions(cmd.Context(), manager.Store.Root(), current, input, output, terminal.AttachOptions{
							Mode:            attachMode,
							NoStatus:        noStatus,
							FromTUI:         true,
							AllowSwitchPrev: true,
							Resume:          lastMain,
							SyncOutput:      syncOutput,
							SyncHeld:        held,
							FullHistory:     full,
						})
						held = false
						full = false
						attachMode = ""
						if res.TouchedMain {
							touchedMain = true
							lastMain = res.MainCursor
						}
						pendingInput = res.UnreadInput
						if res.RecentScroll {
							suppressScrollArrowsUntil = time.Now().Add(400 * time.Millisecond)
						}
						if attachErr != nil {
							notice = fmt.Errorf("attach: %w", attachErr)
							var remote *ipc.RemoteError
							if errors.As(attachErr, &remote) && remote.Code == "busy" {
								spec := current.Spec
								conflict = &spec
							}
							return
						}
						if !res.SwitchPrev || prevAttached == "" || prevAttached == current.Spec.ID {
							return
						}
						nextRec, resErr := manager.Resolve(cmd.Context(), string(prevAttached))
						if resErr != nil || nextRec.Runtime == nil || nextRec.Runtime.State != task.Running {
							prevAttached = ""
							return
						}
						pendingInput = nil
						current = nextRec
					}
				}
				for {
					action, err := tui.Run(cmd.Context(), manager, input, output, notice, tui.Options{
						Plugins:                   config.LoadPlugins(manager.Store.Root(), includeUserPlugins),
						PluginPool:                pluginPool,
						Version:                   Version,
						State:                     viewState,
						Conflict:                  conflict,
						NameConflict:              nameConflict,
						PendingInput:              pendingInput,
						SyncOutput:                syncOutput,
						SuppressScrollArrowsUntil: suppressScrollArrowsUntil,
						IncludeTmux:               includeTmux,
					})
					notice = nil
					conflict = nil
					nameConflict = nil
					pendingInput = nil
					suppressScrollArrowsUntil = time.Time{}
					if err != nil {
						cleanupExit(action.SyncHeld)
						return err
					}
					if action.Kind == "" {
						cleanupExit(action.SyncHeld)
						return nil
					}
					viewState = action.State
					switch action.Kind {

					case "attach":
						r, err := manager.Resolve(cmd.Context(), string(action.ID))
						if err != nil {
							releaseSync(action.SyncHeld)
							notice = err
							continue
						}
						if r.Runtime == nil {
							releaseSync(action.SyncHeld)
							notice = errors.New("task has not started")
							continue
						}
						attachTask(r, action.Mode, action.SyncHeld, action.FullHistory)
					case "attach-tmux":
						releaseSync(action.SyncHeld)
						touchedMain = true
						lastMain = terminal.MainSessionCursor{}
						if err := pause(func() error {
							return terminal.AttachTmux(cmd.Context(), action.Name, input, output)
						}); err != nil {
							notice = fmt.Errorf("tmux: %w", err)
						}
					case "new":
						shell := defaultShell()
						name := action.Name
						dir := workingDir()
						if action.Dir != "" {
							if info, statErr := os.Stat(action.Dir); statErr == nil && info.IsDir() {
								dir = action.Dir
							}
						}
						r, err := manager.Create(cmd.Context(), name, []string{shell}, dir, terminal.CurrentSize(input), true)
						if err != nil {
							releaseSync(action.SyncHeld)
							notice = err
							var collision *service.NameConflictError
							if errors.As(err, &collision) {
								nameConflict = collision
							}
							continue
						}
						if lastAttached != "" && lastAttached != r.Spec.ID {
							prevAttached = lastAttached
						}
						lastAttached = r.Spec.ID
						viewState.Tab = "running"
						viewState.Selected = r.Spec.ID
						viewState.Tasks = append(slices.Clone(viewState.Tasks), r)
						var res terminal.AttachResult
						res, notice = attachCreated(cmd.Context(), manager, r, input, output, noStatus, true, syncOutput, action.SyncHeld)
						if res.TouchedMain {
							touchedMain = true
							lastMain = res.MainCursor
						}
						pendingInput = res.UnreadInput
						if res.RecentScroll {
							suppressScrollArrowsUntil = time.Now().Add(400 * time.Millisecond)
						}
						if res.SwitchPrev && notice == nil && prevAttached != "" && prevAttached != r.Spec.ID {
							if nextRec, resErr := manager.Resolve(cmd.Context(), string(prevAttached)); resErr == nil && nextRec.Runtime != nil && nextRec.Runtime.State == task.Running {
								pendingInput = nil
								attachTask(nextRec, "", false, false)
							}
						}
					default:
						releaseSync(action.SyncHeld)
					}
					if cmd.Context().Err() != nil {
						cleanupExit(false)
						return cmd.Context().Err()
					}
				}
			})
		}}
	root.SetIn(os.Stdin)
	root.SetOut(os.Stdout)
	root.SetErr(os.Stderr)
	root.SetVersionTemplate("TaskDock v{{.Version}}\n")
	root.PersistentPreRunE = func(cmd *cobra.Command, args []string) error {
		switch cmd.Name() {
		case "tdock", "new-session", "attach-session":
		default:
			return nil
		}
		id := task.ID(os.Getenv("TDOCK_SESSION"))
		if id.Validate() != nil {
			// Old sessions lack the marker. Check the current process ancestry
			// against this catalog without connecting to or resizing any task.
			manager, err := openStore()
			if err != nil {
				return err
			}
			records, err := manager.Store.List(cmd.Context())
			if err != nil {
				return err
			}
			id = metrics.SessionForProcess(cmd.Context(), records, os.Getpid())
		}
		if id != "" {
			return errors.New("already inside a TaskDock session; press Ctrl+Q or F12 to return to the list")
		}
		return nil
	}
	root.CompletionOptions.DisableDefaultCmd = true
	root.PersistentFlags().BoolVar(&noStatus, "no-status", false, "use native terminal forwarding without a status row")
	root.PersistentFlags().StringVar(&stateDir, "state-dir", "", "absolute state directory (or TDOCK_STATE_DIR)")
	var listJSON bool
	list := &cobra.Command{Use: "list-sessions", Aliases: []string{"ls"}, Short: "List tasks and live broker health", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, args []string) error {
		m, err := open()
		if err != nil {
			return err
		}
		records, warnings, err := m.ListWithWarnings(cmd.Context())
		if err != nil {
			return err
		}
		for _, warning := range warnings {
			fmt.Fprintln(cmd.ErrOrStderr(), "TaskDock:", warning)
		}
		if listJSON {
			return json.NewEncoder(cmd.OutOrStdout()).Encode(records)
		}
		preferences, settingsErr := m.Settings()
		if settingsErr != nil {
			preferences = config.Defaults()
		}
		locale := i18n.New(preferences.Language)
		refs := task.ShortIDs(records)
		for _, r := range records {
			if _, err := fmt.Fprintln(cmd.OutOrStdout(), service.LabelLocale(r, refs[r.Spec.ID], locale)); err != nil {
				return err
			}
		}
		return nil
	}}
	list.Flags().BoolVar(&listJSON, "json", false, "print JSON")
	root.AddCommand(list)
	var name, windowName, dir string
	var detached, newJSON, reuse bool
	create := &cobra.Command{Use: "new-session [flags] [command [args...]]", Aliases: []string{"new"}, Short: "Start a persistent task (default: your shell)", Args: cobra.ArbitraryArgs, RunE: func(cmd *cobra.Command, args []string) error {
		m, err := open()
		if err != nil {
			return err
		}
		if reuse && name == "" {
			return errors.New("-A requires -s or --name")
		}
		if len(args) == 0 {
			args = []string{defaultShell()}
		} else if len(args) == 1 && cmd.ArgsLenAtDash() < 0 {
			args = []string{defaultShell(), "-c", args[0]}
		}
		cwd := dir
		if cwd == "" {
			cwd = workingDir()
		}
		cwd, err = filepath.Abs(cwd)
		if err != nil {
			return err
		}
		size := task.Size{Rows: 24, Cols: 80}
		input, inOK := cmd.InOrStdin().(*os.File)
		output, outOK := cmd.OutOrStdout().(*os.File)
		interactive := inOK && outOK && term.IsTerminal(int(input.Fd())) && term.IsTerminal(int(output.Fd()))
		if interactive {
			size = terminal.CurrentSize(input)
		}
		var (
			r      task.Record
			reused bool
		)
		if reuse {
			r, reused, err = m.CreateOrReuseWindow(cmd.Context(), name, windowName, args, cwd, size, interactive && !detached && !newJSON)
		} else {
			r, err = m.CreateWindow(cmd.Context(), name, windowName, args, cwd, size, interactive && !detached && !newJSON)
		}
		if err != nil {
			return err
		}
		if reused {
			r = m.Observe(cmd.Context(), r)
			if r.Health != "online" || r.Runtime == nil || r.Runtime.State != task.Running {
				return errors.New("session is not running; use another name or inspect its logs")
			}
		}
		if newJSON {
			return json.NewEncoder(cmd.OutOrStdout()).Encode(m.Observe(cmd.Context(), r))
		}
		if detached || !interactive {
			_, err := fmt.Fprintln(cmd.OutOrStdout(), r.Spec.ID)
			return err
		}
		if r.Runtime == nil {
			return errors.New("broker did not write runtime state")
		}
		result, err := attachCreated(cmd.Context(), m, r, input, output, noStatus, false, false, false)
		if err == nil && result.ExitCode != 0 {
			return &ExitError{result.ExitCode}
		}
		return err
	}}
	create.Flags().StringVarP(&name, "name", "s", "", "unique task name")
	create.Flags().StringVarP(&windowName, "window-name", "n", "", "initial window name (default: follow the foreground command)")
	create.Flags().StringVarP(&dir, "cwd", "c", "", "working directory")
	create.Flags().BoolVarP(&detached, "detach", "d", false, "start in background")
	create.Flags().BoolVar(&newJSON, "json", false, "start in background and print JSON")
	create.Flags().BoolVarP(&reuse, "attach", "A", false, "attach to the named session if it already exists")
	create.Flags().SetInterspersed(false)
	root.AddCommand(create)
	var noEscape, takeover, readOnly, shared, fullHistory bool
	var attachTarget string
	attach := &cobra.Command{Use: "attach-session [SESSION]", Aliases: []string{"attach", "a"}, Short: "Enter a task; Ctrl+Q or F12 detaches", Args: targetArgs(&attachTarget, 0), RunE: func(cmd *cobra.Command, args []string) error {
		m, err := open()
		if err != nil {
			return err
		}
		r, err := m.Resolve(cmd.Context(), targetValue(attachTarget, args))
		if err != nil {
			return err
		}
		if r.Runtime == nil {
			return errors.New("task never started")
		}
		if r.Runtime.State == task.Exited || r.Runtime.State == task.Failed {
			return errors.New("task has ended; use tdock logs")
		}
		input, ok := cmd.InOrStdin().(*os.File)
		if !ok {
			return errors.New("attach requires a terminal")
		}
		output, ok := cmd.OutOrStdout().(*os.File)
		if !ok {
			return errors.New("attach requires a terminal")
		}
		mode := "" // Negotiate shared control, with exclusive fallback for old brokers.
		if takeover {
			mode = protocol.AttachTakeover
		} else if readOnly {
			mode = protocol.AttachReadOnly
		} else if shared {
			mode = protocol.AttachShared
		}
		result, err := terminal.AttachWithOptions(cmd.Context(), m.Store.Root(), r, input, output, terminal.AttachOptions{NoEscape: noEscape, Mode: mode, NoStatus: noStatus, FullHistory: fullHistory})
		if err == nil && result.ExitCode != 0 {
			return &ExitError{result.ExitCode}
		}
		return err
	}}
	attach.Flags().BoolVar(&noEscape, "no-escape", false, "forward every input byte, including detach keys")
	attach.Flags().BoolVarP(&takeover, "takeover", "d", false, "disconnect existing controllers and take control")
	attach.Flags().BoolVarP(&readOnly, "read-only", "r", false, "watch output without sending input or changing terminal size")
	attach.Flags().BoolVar(&shared, "shared", false, "join the session with shared input control")
	attach.Flags().BoolVar(&fullHistory, "full", false, "load full history limit immediately on attach")
	attach.MarkFlagsMutuallyExclusive("takeover", "read-only", "shared")
	attach.Flags().StringVarP(&attachTarget, "target", "t", "", "target session name or ID")
	root.AddCommand(attach)
	show := &cobra.Command{Use: "show TASK", Short: "Inspect task, process identity, exit status and health", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		m, err := open()
		if err != nil {
			return err
		}
		r, err := m.Resolve(cmd.Context(), args[0])
		if err != nil {
			return err
		}
		enc := json.NewEncoder(cmd.OutOrStdout())
		enc.SetIndent("", "  ")
		return enc.Encode(m.Observe(cmd.Context(), r))
	}}
	root.AddCommand(show)
	stop := &cobra.Command{Use: "stop TASK", Short: "Stop the task session and wait for its exit", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		m, err := open()
		if err != nil {
			return err
		}
		return m.Stop(cmd.Context(), args[0])
	}}
	root.AddCommand(stop)
	var renameTarget string
	rename := &cobra.Command{Use: "rename-session [SESSION] NAME", Aliases: []string{"rename"}, Short: "Rename a task", Args: targetArgs(&renameTarget, 1), RunE: func(cmd *cobra.Command, args []string) error {
		m, err := open()
		if err != nil {
			return err
		}
		return m.Rename(cmd.Context(), targetValue(renameTarget, args), args[len(args)-1])
	}}
	rename.Flags().StringVarP(&renameTarget, "target", "t", "", "target session name or ID")
	root.AddCommand(rename)
	remove := &cobra.Command{Use: "delete TASK", Short: "Delete a stopped or dead task and its logs", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		m, err := open()
		if err != nil {
			return err
		}
		return m.Delete(cmd.Context(), args[0])
	}}
	root.AddCommand(remove)
	var hasTarget string
	has := &cobra.Command{Use: "has-session [SESSION]", Aliases: []string{"has"}, Short: "Check whether a session is running", Args: targetArgs(&hasTarget, 0), RunE: func(cmd *cobra.Command, args []string) error {
		m, err := openStore()
		if err != nil {
			return err
		}
		r, err := m.Resolve(cmd.Context(), targetValue(hasTarget, args))
		if err != nil {
			return err
		}
		r = m.Observe(cmd.Context(), r)
		if r.Health != "online" || r.Runtime == nil || r.Runtime.State != task.Running {
			return &ExitError{Code: 1}
		}
		return nil
	}}
	has.Flags().StringVarP(&hasTarget, "target", "t", "", "target session name or ID")
	root.AddCommand(has)
	var killTarget string
	kill := &cobra.Command{Use: "kill-session [SESSION]", Short: "Stop and delete a session", Args: targetArgs(&killTarget, 0), RunE: func(cmd *cobra.Command, args []string) error {
		m, err := open()
		if err != nil {
			return err
		}
		r, err := m.Resolve(cmd.Context(), targetValue(killTarget, args))
		if err != nil {
			return err
		}
		if err := m.Stop(cmd.Context(), string(r.Spec.ID)); err != nil {
			return err
		}
		return m.Delete(cmd.Context(), string(r.Spec.ID))
	}}
	kill.Flags().StringVarP(&killTarget, "target", "t", "", "target session name or ID")
	root.AddCommand(kill)

	recoverCmd := &cobra.Command{Use: "recover TASK", Short: "Mark a crashed broker's task failed without signalling stale PIDs", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		m, err := open()
		if err != nil {
			return err
		}
		return m.Recover(cmd.Context(), args[0])
	}}
	root.AddCommand(recoverCmd)
	var raw, follow bool
	var tail int
	logs := &cobra.Command{Use: "logs TASK", Short: "Read bounded task output logs (terminal controls stripped by default)", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		m, err := open()
		if err != nil {
			return err
		}
		if !follow {
			data, err := m.Logs(cmd.Context(), args[0], raw, tail)
			if err != nil {
				return err
			}
			_, err = cmd.OutOrStdout().Write(data)
			return err
		}
		// Follow uses stable byte offsets per generation; no duplicate output when rotated.
		return m.FollowLogs(cmd.Context(), args[0], raw, tail, cmd.OutOrStdout())
	}}
	logs.Flags().BoolVar(&raw, "raw", false, "include original terminal control bytes")
	logs.Flags().BoolVarP(&follow, "follow", "f", false, "follow output until task exit")
	logs.Flags().IntVar(&tail, "tail", 64*1024, "last N bytes (0 means all retained output)")
	root.AddCommand(logs)
	internal := &cobra.Command{Use: "__broker ID", Hidden: true, Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		state, err := config.StateDir(stateDir)
		if err != nil {
			return err
		}
		ready := os.NewFile(3, "readiness")
		if ready == nil {
			return errors.New("missing readiness pipe")
		}
		defer ready.Close()
		return daemon.Run(cmd.Context(), state, task.ID(args[0]), ready)
	}}
	root.AddCommand(internal)
	preferences := &cobra.Command{Use: "settings", Short: "View or change interface preferences", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, args []string) error {
		m, err := open()
		if err != nil {
			return err
		}
		settings, err := m.Settings()
		if err != nil {
			return err
		}
		asJSON, _ := cmd.Flags().GetBool("json")
		if asJSON {
			return json.NewEncoder(cmd.OutOrStdout()).Encode(settings)
		}
		l := i18n.New(settings.Language)
		_, err = fmt.Fprintf(cmd.OutOrStdout(), "TaskDock · %s\n%s: %s (%s)\n%s: %s\n%s: %ds\n%s: %t\n%s: %t\n%s: %t\n%s: %t\n%s: %s\n%s: %s\n%s: %s\n", l.Text("settings"), l.Text("language"), settings.Language, l.Language, l.Text("color_mode"), settings.ColorMode, l.Text("interval"), settings.RefreshSeconds, l.Text("resources"), settings.ShowResources, l.Text("show_preview"), settings.ShowPreview, l.Text("show_tmux"), settings.ShowTmux, l.Text("mouse"), settings.Mouse, l.Text("switch_limit"), config.FormatBurstLimit(settings.SwitchLimitKB), l.Text("burst_limit"), config.FormatBurstLimit(settings.BurstLimitKB), l.Text("default_tab"), settings.DefaultTab)
		return err
	}}
	preferences.Flags().Bool("json", false, "print JSON")
	preferences.AddCommand(&cobra.Command{Use: "set KEY VALUE", Short: "Save one interface preference", Args: cobra.ExactArgs(2), RunE: func(cmd *cobra.Command, args []string) error {
		m, err := openStore()
		if err != nil {
			return err
		}
		_, err = m.UpdateSettings(cmd.Context(), func(current config.Settings) (config.Settings, error) {
			return config.With(current, args[0], args[1])
		})
		return err
	}})
	preferences.AddCommand(&cobra.Command{Use: "reset", Short: "Reset interface preferences", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, args []string) error {
		m, err := openStore()
		if err != nil {
			return err
		}
		return m.Store.SaveSettings(cmd.Context(), config.Defaults())
	}})
	root.AddCommand(preferences)
	root.AddCommand(pluginCommand(&stateDir, openStore))
	root.AddCommand(sendInputCommand(openStore))
	configureLocalization(root, &stateDir)
	return root
}
func defaultShell() string {
	shell := os.Getenv("SHELL")
	if shell == "" {
		shell = "/bin/sh"
	}
	return shell
}
func workingDir() string {
	dir, err := os.Getwd()
	if err != nil {
		return "/"
	}
	return dir
}

func attachCreated(ctx context.Context, m *service.Manager, r task.Record, input, output *os.File, noStatus, fromTUI, syncOutput, syncHeld bool) (terminal.AttachResult, error) {
	showFinished := func(r task.Record) (terminal.AttachResult, error) {
		if syncHeld {
			_, _ = io.WriteString(output, "\x1b[?2026l")
		}
		data, err := m.Logs(ctx, string(r.Spec.ID), true, 0)
		if err != nil {
			return terminal.AttachResult{}, err
		}
		if err := terminal.WithRaw(input, func() error { _, err := output.Write(data); return err }); err != nil {
			return terminal.AttachResult{}, err
		}
		if err := terminal.ResetModesForOutput(output, data); err != nil {
			return terminal.AttachResult{}, err
		}
		code := 1
		if r.Runtime != nil && r.Runtime.ExitCode != nil {
			code = *r.Runtime.ExitCode
		}
		return terminal.AttachResult{ExitCode: code, TouchedMain: true}, nil
	}
	if r.Runtime != nil && (r.Runtime.State == task.Exited || r.Runtime.State == task.Failed) {
		return showFinished(r)
	}
	result, err := terminal.AttachWithOptions(ctx, m.Store.Root(), r, input, output, terminal.AttachOptions{NoStatus: noStatus, FromTUI: fromTUI, AllowSwitchPrev: fromTUI, SyncOutput: syncOutput, SyncHeld: syncHeld})
	if errors.Is(err, terminal.ErrConnect) {
		latest, loadErr := m.Store.Load(ctx, r.Spec.ID)
		if loadErr == nil && latest.Runtime != nil && (latest.Runtime.State == task.Exited || latest.Runtime.State == task.Failed) {
			return showFinished(latest)
		}
	}
	return result, err
}
