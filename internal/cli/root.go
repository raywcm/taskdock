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
	"strings"
	"syscall"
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

// contextWriter stops waiting on a blocked stdout when the command is
// interrupted (e.g. Ctrl-C while following logs into a stalled pipe).
type contextWriter struct {
	ctx context.Context
	w   io.Writer
}

func (c contextWriter) Write(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	if c.ctx.Done() == nil {
		return c.w.Write(p)
	}
	type result struct {
		n   int
		err error
	}
	done := make(chan result, 1)
	go func() {
		n, err := c.w.Write(p)
		done <- result{n: n, err: err}
	}()
	select {
	case <-c.ctx.Done():
		return 0, c.ctx.Err()
	case r := <-done:
		return r.n, r.err
	}
}

type ExitError struct {
	Code int
	Err  error
}

func (e *ExitError) Error() string {
	if e.Err != nil {
		return e.Err.Error()
	}
	return fmt.Sprintf("task exited with code %d", e.Code)
}

func (e *ExitError) Unwrap() error { return e.Err }

// FormatError prefixes errors that carry a stable machine-readable code as "[code] message".
func FormatError(err error) string {
	if err == nil {
		return ""
	}
	if code := service.ErrorCode(err); code != "" {
		msg := strings.TrimSpace(strings.TrimPrefix(err.Error(), code+": "))
		if msg == "" || msg == code {
			return fmt.Sprintf("[%s] request failed", code)
		}
		return fmt.Sprintf("[%s] %s", code, msg)
	}
	msg := strings.TrimSpace(err.Error())
	if msg == "" {
		return "unknown error"
	}
	return msg
}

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
	root = &cobra.Command{Use: "tdock", Short: "Independent terminal task manager", Args: cobra.NoArgs, SilenceUsage: true, SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if showVersion, _ := cmd.Flags().GetBool("version"); showVersion {
				_, err := fmt.Fprintf(cmd.OutOrStdout(), "TaskDock v%s\n", Version)
				return err
			}
			input, ok := cmd.InOrStdin().(*os.File)
			if !ok || !term.IsTerminal(int(input.Fd())) {
				return errors.New("TUI requires a terminal; use tdock ls --json")
			}
			output, ok := cmd.OutOrStdout().(*os.File)
			if !ok || !term.IsTerminal(int(output.Fd())) {
				return errors.New("TUI requires a terminal; use tdock ls --json")
			}
			if termName := strings.TrimSpace(os.Getenv("TERM")); termName == "" || strings.EqualFold(termName, "dumb") {
				return &service.Error{Code: service.CodeInvalidRequest, Message: "TUI requires a capable terminal (TERM is unset or dumb); use tdock ls --json"}
			}
			manager, err := open()
			if err != nil {
				return err
			}
			size := terminal.CurrentSize(input)
			var notice error
			viewState := tui.State{Width: int(size.Cols), Height: int(size.Rows)}
			if uiState, uiErr := manager.Store.LoadUIState(); uiErr == nil {
				viewState.Collapsed = uiState.CollapsedMap()
			}
			saveCollapsed := func(st tui.State) {
				if len(st.CollapsedChanges) == 0 {
					return
				}
				saveCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				_ = manager.Store.MergeUIState(saveCtx, st.CollapsedChanges, collapsedKeepFunc(st))
			}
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
						saveCollapsed(action.State)
						cleanupExit(action.SyncHeld)
						return nil
					}
					viewState = action.State
					saveCollapsed(viewState)
					viewState.CollapsedChanges = nil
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
						dir, dirErr := workingDir()
						if action.Dir != "" {
							if info, statErr := os.Stat(action.Dir); statErr == nil && info.IsDir() {
								dir = action.Dir
								dirErr = nil
							}
						}
						if dirErr != nil {
							releaseSync(action.SyncHeld)
							notice = dirErr
							continue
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
						if g, after, ok := strings.Cut(r.Spec.Name, "/"); ok && strings.TrimSpace(g) != "" && strings.TrimSpace(after) != "" {
							gid := task.ID("group:" + g)
							delete(viewState.Collapsed, gid)
							saveCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
							_ = manager.Store.MergeUIState(saveCtx, map[task.ID]bool{gid: false}, nil)
							cancel()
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
	root.Flags().BoolP("version", "v", false, "version for tdock")
	root.PersistentPreRunE = func(cmd *cobra.Command, args []string) error {
		if cmd.Flags().Changed("state-dir") && strings.TrimSpace(stateDir) == "" {
			return &service.Error{Code: service.CodeInvalidRequest, Message: "--state-dir cannot be empty"}
		}
		if showVersion, _ := cmd.Flags().GetBool("version"); showVersion {
			return nil
		}
		switch cmd.Name() {
		case "tdock", "new-session", "attach-session":
		default:
			return nil
		}
		manager, err := openStore()
		if err != nil {
			return err
		}
		id := task.ID(os.Getenv("TDOCK_SESSION"))
		if id.Validate() == nil {
			r, loadErr := manager.Store.Load(cmd.Context(), id)
			if loadErr != nil || r.Runtime == nil || r.Runtime.State != task.Running {
				id = ""
			}
		}
		if id == "" || id.Validate() != nil {
			// Old or stale sessions do not identify a live task. Check the
			// current process ancestry against this catalog instead.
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
	var listJSON, listRunning, listResources bool
	var listState string
	list := &cobra.Command{Use: "list-sessions", Aliases: []string{"ls"}, Short: "List tasks and live broker health", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, args []string) error {
		if cmd.Flags().Changed("state") && strings.TrimSpace(listState) == "" {
			return &service.Error{Code: service.CodeInvalidRequest, Message: "empty --state filter"}
		}
		stateFilter, err := parseStateFilter(listState, listRunning)
		if err != nil {
			return err
		}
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
		if stateFilter != nil {
			filtered := make([]task.Record, 0, len(records))
			for _, r := range records {
				if matchesStateFilter(r, stateFilter) {
					filtered = append(filtered, r)
				}
			}
			records = filtered
		}
		if listResources && len(records) > 0 {
			res := m.Resources(cmd.Context(), records)
			for i := range records {
				if sample, ok := res[records[i].Spec.ID]; ok {
					s := sample
					records[i].Resources = &s
				}
			}
		}
		if listJSON {
			if records == nil {
				records = []task.Record{}
			}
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
	list.Flags().StringVar(&listState, "state", "", "filter by state (running, exited, failed, starting, stopping, active, finished; comma-separated)")
	list.Flags().BoolVar(&listRunning, "running", false, "only show running sessions")
	list.Flags().BoolVar(&listResources, "resources", false, "include live foreground command, foreground PID, cwd, CPU, and memory")
	root.AddCommand(list)
	var name, windowName, dir, ifExists string
	var detached, newJSON, reuse bool
	create := &cobra.Command{Use: "new-session [flags] [command [args...]]", Aliases: []string{"new"}, Short: "Start a persistent task (default: your shell)", Args: cobra.ArbitraryArgs, RunE: func(cmd *cobra.Command, args []string) error {
		if cmd.Flags().Changed("name") && name == "" {
			return &service.Error{Code: service.CodeInvalidRequest, Message: "session name cannot be empty"}
		}
		m, err := open()
		if err != nil {
			return err
		}
		policy := strings.TrimSpace(ifExists)
		if reuse {
			if policy != "" && policy != service.IfExistsReuse {
				return &service.Error{Code: service.CodeInvalidRequest, Message: fmt.Sprintf("-A conflicts with --if-exists=%s", policy)}
			}
			policy = service.IfExistsReuse
		}
		if policy == "" {
			policy = service.IfExistsCreate
		}
		if policy != service.IfExistsCreate && policy != service.IfExistsReuse && policy != service.IfExistsError {
			return &service.Error{Code: service.CodeInvalidRequest, Message: fmt.Sprintf("invalid --if-exists policy %q (expected create, reuse, or error)", policy)}
		}
		if (policy == service.IfExistsReuse || policy == service.IfExistsError) && name == "" {
			if reuse {
				return &service.Error{Code: service.CodeInvalidRequest, Message: "-A requires -s or --name"}
			}
			return &service.Error{Code: service.CodeInvalidRequest, Message: fmt.Sprintf("--if-exists=%s requires -s or --name", policy)}
		}
		args = normalizeCreateArgs(args)
		cwd := dir
		if cwd == "" {
			var dirErr error
			cwd, dirErr = workingDir()
			if dirErr != nil {
				return dirErr
			}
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
		r, reused, err := m.CreateWindowWithPolicy(cmd.Context(), name, windowName, args, cwd, size, interactive && !detached && !newJSON, policy)
		if err != nil {
			return err
		}
		if reused {
			r = m.Observe(cmd.Context(), r)
			if r.Health != "online" || r.Runtime == nil || r.Runtime.State != task.Running {
				return &service.Error{Code: service.CodeNotRunning, Message: "session is not running; use another name or inspect its logs"}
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
			return &ExitError{Code: result.ExitCode}
		}
		return err
	}}
	create.Flags().StringVarP(&name, "name", "s", "", "session name (duplicates allowed unless --if-exists is set)")
	create.Flags().StringVarP(&windowName, "window-name", "n", "", "initial window name (default: follow the foreground command)")
	create.Flags().StringVarP(&dir, "cwd", "c", "", "working directory")
	create.Flags().BoolVarP(&detached, "detach", "d", false, "start in background")
	create.Flags().BoolVar(&newJSON, "json", false, "start in background and print JSON")
	create.Flags().BoolVarP(&reuse, "attach", "A", false, "attach to the named session if it already exists")
	create.Flags().StringVar(&ifExists, "if-exists", "", "when -s matches an active session: create (default), reuse, or error")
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
			return &service.Error{Code: service.CodeNotRunning, Message: "task never started"}
		}
		if r.Runtime.State == task.Exited || r.Runtime.State == task.Failed {
			return &service.Error{Code: service.CodeNotRunning, Message: "task has ended; use tdock logs"}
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
			return &ExitError{Code: result.ExitCode}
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
	var showResources bool
	show := &cobra.Command{Use: "show TASK", Short: "Inspect task, process identity, exit status and health", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		m, err := open()
		if err != nil {
			return err
		}
		r, err := m.Resolve(cmd.Context(), args[0])
		if err != nil {
			return err
		}
		r = m.Observe(cmd.Context(), r)
		if showResources {
			if sample, ok := m.Resources(cmd.Context(), []task.Record{r})[r.Spec.ID]; ok {
				s := sample
				r.Resources = &s
			}
		}
		enc := json.NewEncoder(cmd.OutOrStdout())
		enc.SetIndent("", "  ")
		return enc.Encode(r)
	}}
	show.Flags().BoolVar(&showResources, "resources", false, "include live foreground command, foreground PID, cwd, CPU, and memory")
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
	var hasJSON bool
	has := &cobra.Command{Use: "has-session [SESSION]", Aliases: []string{"has"}, Short: "Check whether a session is running", Args: targetArgs(&hasTarget, 0), RunE: func(cmd *cobra.Command, args []string) error {
		m, err := openStore()
		if err != nil {
			return err
		}
		r, err := m.Resolve(cmd.Context(), targetValue(hasTarget, args))
		if err != nil {
			if hasJSON {
				code := service.ErrorCode(err)
				if code == service.CodeNotFound {
					_ = json.NewEncoder(cmd.OutOrStdout()).Encode(hasSessionOutput{
						Exists:  false,
						Running: false,
						State:   "missing",
						Reason:  service.CodeNotFound,
					})
					return &ExitError{Code: 1}
				}
				if code == service.CodeAmbiguous {
					_ = json.NewEncoder(cmd.OutOrStdout()).Encode(hasSessionOutput{
						Exists:  true,
						Running: false,
						State:   "ambiguous",
						Reason:  service.CodeAmbiguous,
					})
					return &ExitError{Code: 1}
				}
			}
			return err
		}
		r = m.Observe(cmd.Context(), r)
		running := r.Health == "online" && r.Runtime != nil && r.Runtime.State == task.Running
		if hasJSON {
			out := hasSessionOutput{
				Exists:  true,
				Running: running,
				TaskID:  r.Spec.ID,
				Name:    r.Spec.Name,
				State:   string(effectiveState(r)),
				Reason:  hasSessionReason(r, running),
			}
			if r.Runtime != nil {
				out.ExitCode = r.Runtime.ExitCode
				out.Signal = r.Runtime.Signal
			}
			if encErr := json.NewEncoder(cmd.OutOrStdout()).Encode(out); encErr != nil {
				return encErr
			}
		}
		if !running {
			return &ExitError{Code: 1}
		}
		return nil
	}}
	has.Flags().StringVarP(&hasTarget, "target", "t", "", "target session name or ID")
	has.Flags().BoolVar(&hasJSON, "json", false, "print session state and reason as JSON")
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
	var tail, logLines int
	logs := &cobra.Command{Use: "logs TASK", Short: "Read bounded task output logs (terminal controls stripped by default)", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		m, err := open()
		if err != nil {
			return err
		}
		useLines := cmd.Flags().Changed("lines")
		if useLines && logLines < 0 {
			return &service.Error{Code: service.CodeInvalidRequest, Message: "lines must be non-negative"}
		}
		if tail < 0 {
			return &service.Error{Code: service.CodeInvalidRequest, Message: "tail must be non-negative"}
		}
		if !follow {
			var data []byte
			if useLines {
				data, err = m.LogsLines(cmd.Context(), args[0], raw, logLines)
			} else {
				data, err = m.Logs(cmd.Context(), args[0], raw, tail)
			}
			if err != nil {
				return err
			}
			_, err = contextWriter{ctx: cmd.Context(), w: cmd.OutOrStdout()}.Write(data)
			return err
		}
		// Follow uses stable byte offsets per generation; no duplicate output when rotated.
		out := contextWriter{ctx: cmd.Context(), w: cmd.OutOrStdout()}
		if useLines {
			return m.FollowLogsLines(cmd.Context(), args[0], raw, tail, logLines, out)
		}
		return m.FollowLogs(cmd.Context(), args[0], raw, tail, out)
	}}
	logs.Flags().BoolVar(&raw, "raw", false, "include original terminal control bytes")
	logs.Flags().BoolVarP(&follow, "follow", "f", false, "follow output until task exit")
	logs.Flags().IntVar(&tail, "tail", 64*1024, "last N bytes (0 means all retained output)")
	logs.Flags().IntVarP(&logLines, "lines", "n", 0, "last N complete lines (avoids cutting mid-escape sequence)")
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
		// The readiness pipe is broker-internal; task children must not inherit it.
		syscall.CloseOnExec(3)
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
	preferences.AddCommand(&cobra.Command{
		Use:   "set KEY VALUE",
		Short: "Save one interface preference",
		Long:  "Save one interface preference.\n\nAccepted keys (both kebab-case and settings --json snake_case names work):\n  language\n  refresh / refresh_seconds (1, 2, 5)\n  resources / show_resources (on|off|true|false)\n  preview / show_preview (on|off|true|false)\n  tmux / show_tmux (on|off|true|false)\n  mouse (on|off|true|false)\n  switch-limit / switch_limit_kb (16k..8m or KB integer)\n  burst-limit / burst_limit_kb (64k..8m or KB integer)\n  color-mode / color_mode (auto|dark|light)\n  default-tab / default_tab (running)\n  plugin:<id> (on|off|true|false)",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			m, err := openStore()
			if err != nil {
				return err
			}
			_, err = m.UpdateSettings(cmd.Context(), func(current config.Settings) (config.Settings, error) {
				return config.With(current, args[0], args[1])
			})
			return err
		},
	})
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
	root.AddCommand(screenCommand(openStore))
	root.AddCommand(waitCommand(openStore))
	root.SetHelpCommand(&cobra.Command{
		Use:   "help [command]",
		Short: "Help about any command",
		Long:  `Help provides help for any command in the application.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			target := cmd.Root()
			for _, name := range args {
				var next *cobra.Command
				for _, child := range target.Commands() {
					if child.Name() == name || slices.Contains(child.Aliases, name) {
						next = child
						break
					}
				}
				if next == nil {
					return fmt.Errorf("unknown help topic %q", name)
				}
				target = next
			}
			target.InitDefaultHelpFlag()
			return target.Help()
		},
	})
	configureLocalization(root, &stateDir)
	return root
}

type hasSessionOutput struct {
	Exists   bool    `json:"exists"`
	Running  bool    `json:"running"`
	TaskID   task.ID `json:"task_id,omitempty"`
	Name     string  `json:"name,omitempty"`
	State    string  `json:"state"`
	ExitCode *int    `json:"exit_code,omitempty"`
	Signal   string  `json:"signal,omitempty"`
	Reason   string  `json:"reason"`
}

func effectiveState(r task.Record) task.State {
	if r.Runtime == nil {
		return task.Starting
	}
	if r.Runtime.State == "" {
		return task.Starting
	}
	return r.Runtime.State
}

func hasSessionReason(r task.Record, running bool) string {
	if running {
		return "running"
	}
	if r.Runtime == nil {
		return "not_started"
	}
	if r.Runtime.State.Finished() {
		return string(r.Runtime.State)
	}
	if r.Health != "" && r.Health != "online" {
		return r.Health
	}
	return string(r.Runtime.State)
}

func parseStateFilter(raw string, runningOnly bool) (map[task.State]bool, error) {
	if raw == "" && !runningOnly {
		return nil, nil
	}
	if strings.TrimSpace(raw) == "" {
		if !runningOnly {
			return nil, &service.Error{Code: service.CodeInvalidRequest, Message: "empty --state filter"}
		}
		return map[task.State]bool{task.Running: true}, nil
	}
	states := make(map[task.State]bool)
	for _, part := range strings.Split(raw, ",") {
		token := strings.ToLower(strings.TrimSpace(part))
		switch token {
		case "":
			continue
		case "running":
			states[task.Running] = true
		case "starting":
			states[task.Starting] = true
		case "stopping":
			states[task.Stopping] = true
		case "exited":
			states[task.Exited] = true
		case "failed":
			states[task.Failed] = true
		case "active":
			states[task.Starting] = true
			states[task.Running] = true
			states[task.Stopping] = true
		case "finished":
			states[task.Exited] = true
			states[task.Failed] = true
		default:
			return nil, &service.Error{Code: service.CodeInvalidRequest, Message: fmt.Sprintf("unknown state filter %q (expected running, exited, failed, starting, stopping, active, or finished)", part)}
		}
	}
	if len(states) == 0 {
		return nil, &service.Error{Code: service.CodeInvalidRequest, Message: "empty --state filter"}
	}
	if runningOnly {
		if !states[task.Running] {
			return map[task.State]bool{}, nil
		}
		return map[task.State]bool{task.Running: true}, nil
	}
	return states, nil
}

func matchesStateFilter(r task.Record, filter map[task.State]bool) bool {
	if filter == nil {
		return true
	}
	return filter[effectiveState(r)]
}

// normalizeCreateArgs turns the command part of `new` into argv. A single
// argument containing whitespace or shell syntax is a shell command string
// and runs via `$SHELL -c`, whether or not it followed `--`. A single plain
// executable name or path (e.g. `/bin/bash`) and multiple arguments run
// directly as argv, so an interactive shell keeps its prompt.
func normalizeCreateArgs(args []string) []string {
	if len(args) == 0 {
		return []string{defaultShell()}
	}
	if len(args) == 1 && strings.ContainsAny(args[0], " \t\n|&;<>$`\"'(){}[]*?~#") {
		return []string{defaultShell(), "-c", args[0]}
	}
	return args
}

func defaultShell() string {
	shell := os.Getenv("SHELL")
	if shell == "" {
		shell = "/bin/sh"
	}
	return shell
}
func workingDir() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", &service.Error{Code: service.CodeInvalidRequest, Message: fmt.Sprintf("current working directory is unavailable (%v); pass -c DIR", err)}
	}
	return dir, nil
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

func collapsedKeepFunc(st tui.State) func(task.ID) bool {
	if len(st.Tasks) == 0 && len(st.TmuxSessions) == 0 {
		return nil
	}
	validGroups := make(map[task.ID]bool)
	for _, r := range st.Tasks {
		if r.Runtime == nil || r.Runtime.State.Finished() {
			continue
		}
		if g, after, ok := strings.Cut(r.Spec.Name, "/"); ok && strings.TrimSpace(g) != "" && strings.TrimSpace(after) != "" {
			validGroups[task.ID("group:"+g)] = true
		}
	}
	validTmux := make(map[task.ID]bool)
	for _, s := range st.TmuxSessions {
		validTmux[task.ID("tmux:"+s.Name)] = true
	}
	return func(id task.ID) bool {
		raw := string(id)
		switch {
		case strings.HasPrefix(raw, "group:"):
			return len(st.Tasks) == 0 || validGroups[id]
		case strings.HasPrefix(raw, "tmux:"):
			return len(st.TmuxSessions) == 0 || validTmux[id]
		default:
			return true
		}
	}
}
