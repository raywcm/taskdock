package tui

import (
	"context"
	"errors"
	"fmt"
	"image/color"
	"io"
	"slices"
	"sort"
	"strings"
	"time"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/raywcm/taskdock/internal/config"
	"github.com/raywcm/taskdock/internal/i18n"
	"github.com/raywcm/taskdock/internal/protocol"
	"github.com/raywcm/taskdock/internal/service"
	"github.com/raywcm/taskdock/internal/task"
)

const (
	tabRunning = iota
	tabSettings
	tabCount
)

const tabAgents = tabCount

const settingsCount = 6

var tabNames = [...]string{"running", "settings", "Agents"}

type Backend interface {
	service.TaskList
	Stop(context.Context, string) error
	Rename(context.Context, string, string) error
	Delete(context.Context, string) error
	Settings() (config.Settings, error)
	UpdateSettings(context.Context, config.SettingsEdit) (config.Settings, error)
	Resources(context.Context, []task.Record) map[task.ID]task.Resources
	NameSuggestion(context.Context, string, task.ID) (string, error)
	Logs(context.Context, string, bool, int) ([]byte, error)
	Move(context.Context, task.ID, int) error
	SaveOrder(context.Context, []task.ID) error
}
type State struct {
	Tab        string
	Selected   task.ID
	Tasks      []task.Record
	Background color.Color
	Width      int
	Height     int
}
type Options struct {
	AgentctlPath string
	Version      string
	State        State
	Conflict     *task.Spec
	NameConflict *service.NameConflictError
	PendingInput []byte
}
type Selection struct {
	Kind  string
	ID    task.ID
	Name  string
	State State
	Mode  string
}
type loaded struct {
	tasks      []task.Record
	err        error
	generation uint64
	orderGen   uint64
}
type changed struct{ err error }
type orderSaved struct{ err error }
type stopFinished struct {
	id  task.ID
	err error
}
type saved struct {
	settings config.Settings
	err      error
}
type tick time.Time
type exitRequested struct{}

type model struct {
	agentctlPath                         string
	shortIDs                             map[task.ID]string
	ctx                                  context.Context
	catalog                              Backend
	tasks                                []task.Record
	cursors                              [1]int
	tab                                  int
	err, loadErr                         error
	selected                             Selection
	ready                                bool
	width, height                        int
	mode                                 string
	target                               task.ID
	targetName                           string
	connectChoice                        int
	confirmChoice                        int
	nameKind, proposedName, conflictName string
	searchCursor                         int
	repaintPending                       bool
	quitting                             bool
	input                                textinput.Model
	busy, loading                        bool
	stopping                             map[task.ID]bool
	stoppedGen                           map[task.ID]uint64
	settings, draft                      config.Settings
	settingRow                           int
	settingsEditing                      bool
	lastTaskTab                          int
	version                              string
	initial                              task.ID
	now, lastLoad                        time.Time
	generation                           uint64
	orderGen                             uint64
	moveInFlight                         bool
	orderDirty                           bool
	saveDone                             chan struct{}
	cancelLoad                           context.CancelFunc
	message                              string
	background                           color.Color
	initCmds                             []tea.Cmd
}

func newModel(ctx context.Context, catalog Backend, notice error, options Options) model {
	settings, err := catalog.Settings()
	if err != nil {
		settings = config.Defaults()
		if notice == nil {
			notice = fmt.Errorf("settings: %w", err)
		}
	}
	edit := textinput.New()
	edit.CharLimit = 128
	// Let text entry inherit the current foreground, including on light backgrounds.
	inputStyle := edit.Styles()
	inputStyle.Focused.Prompt = inputStyle.Focused.Text
	inputStyle.Cursor.Color = nil
	edit.SetStyles(inputStyle)
	width, height := 80, 24
	if options.State.Width > 0 && options.State.Height > 0 {
		width, height = options.State.Width, options.State.Height
	}
	edit.SetWidth(max(4, min(68, width-6)-9))
	m := model{
		agentctlPath: options.AgentctlPath,
		ctx:          ctx,
		catalog:      catalog,
		input:        edit,
		width:        width,
		height:       height,
		settings:     settings,
		err:          notice,
		version:      options.Version,
		initial:      options.State.Selected,
		now:          time.Now(),
		background:   options.State.Background,
	}
	if len(options.State.Tasks) > 0 {
		m.tasks = slices.Clone(options.State.Tasks)
		m.shortIDs = task.ShortIDs(m.tasks)
		m.ready = true
		if m.initial != "" {
			rows := m.rows(tabRunning)
			for i, r := range rows {
				if r.Spec.ID == m.initial {
					m.cursors[tabRunning] = i
					m.initial = ""
					break
				}
			}
			if m.initial != "" {
				m.cursors[tabRunning] = min(m.cursors[tabRunning], max(0, len(rows)-1))
			}
		}
	}
	tab := options.State.Tab
	if tab == "" {
		tab = settings.DefaultTab
	}
	m.lastTaskTab = tabRunning
	if tab == "settings" {
		m.tab = tabSettings
		m.mode = "settings"
		m.draft = m.settings
	}
	if options.Conflict != nil {
		m.mode = "connect"
		m.target = options.Conflict.ID
		m.targetName = options.Conflict.Name
		m.connectChoice = 2
		m.err = nil
		m.message = m.locale().Text("busy_hint")
	}
	if options.NameConflict != nil {
		m.nameKind = "new"
		m.conflictName = options.NameConflict.Name
		m.proposedName = options.NameConflict.Suggestion
		m.input.SetValue(m.conflictName)
		m.mode = "name-conflict"
		m.err = nil
	}
	return m
}

var connectionModes = [...]string{protocol.AttachTakeover, protocol.AttachReadOnly, protocol.AttachShared}

func (m model) connectionSelection() Selection {
	return Selection{Kind: "attach", ID: m.target, State: m.stateFor("running", m.target), Mode: connectionModes[m.connectChoice]}
}
func (m model) locale() i18n.Locale {
	if m.mode == "settings" {
		return i18n.New(m.draft.Language)
	}
	return i18n.New(m.settings.Language)
}
func active(r task.Record) bool {
	return r.Runtime != nil && (r.Runtime.State == task.Running || r.Runtime.State == task.Starting || r.Runtime.State == task.Stopping)
}
func (m model) isStopping(id task.ID) bool { return m.stopping[id] }
func (m model) isOptimisticallyStopped(id task.ID) bool {
	_, ok := m.stoppedGen[id]
	return ok
}
func (m model) visibleRunning(r task.Record) bool {
	return active(r) && !m.isStopping(r.Spec.ID) && !m.isOptimisticallyStopped(r.Spec.ID)
}
func (m model) tooSmall() bool { return m.width < 26 || m.height < 9 }

func (m model) rows(tab int) []task.Record {
	if tab != tabRunning {
		return nil
	}
	rows := make([]task.Record, 0, len(m.tasks))
	for _, r := range m.tasks {
		if m.visibleRunning(r) {
			rows = append(rows, r)
		}
	}
	return rows
}

func scrollRow(key string, row, pageSize, last int) int {
	switch key {
	case "up", "k":
		row--
	case "down", "j":
		row++
	case "pgup":
		row -= pageSize
	case "pgdown":
		row += pageSize
	case "home":
		row = 0
	case "end":
		row = last
	}
	return max(0, min(row, last))
}

// Keep a selection on its record across reorders, or on the nearest row if it disappeared.
func refreshedCursor(rows []task.Record, id task.ID, cursor int) int {
	for i, r := range rows {
		if r.Spec.ID == id {
			return i
		}
	}
	return min(cursor, max(0, len(rows)-1))
}

func (m model) current() (task.Record, bool) {
	if m.tab != tabRunning {
		return task.Record{}, false
	}
	rows := m.rows(m.tab)
	i := m.cursors[m.tab]
	if i < 0 || i >= len(rows) {
		return task.Record{}, false
	}
	return rows[i], true
}
func (m model) snapshotTasks() []task.Record {
	if !m.ready {
		return nil
	}
	tasks := make([]task.Record, 0, len(m.tasks))
	for _, r := range m.tasks {
		if m.isStopping(r.Spec.ID) || m.isOptimisticallyStopped(r.Spec.ID) {
			continue
		}
		tasks = append(tasks, r)
	}
	return tasks
}
func (m model) stateFor(tab string, selected task.ID) State {
	return State{
		Tab:        tab,
		Selected:   selected,
		Tasks:      m.snapshotTasks(),
		Background: m.background,
		Width:      m.width,
		Height:     m.height,
	}
}
func (m model) state() State {
	var selected task.ID
	if r, ok := m.current(); ok {
		selected = r.Spec.ID
	}
	return m.stateFor(tabNames[m.tab], selected)
}

// selectTab cancels unsaved previews and keeps task-list cursors independent.
func (m *model) selectTab(tab int) {
	if m.busy {
		return
	}
	if m.tab < tabSettings {
		m.lastTaskTab = m.tab
	}
	m.tab = (tab + m.tabTotal()) % m.tabTotal()
	m.mode = ""
	m.settingsEditing = false
	m.draft = m.settings
	m.err = nil
	m.message = ""
	if m.tab == tabSettings {
		m.mode = "settings"
	}
}

func (m *model) startLoad() tea.Cmd {
	if m.cancelLoad != nil {
		m.cancelLoad()
	}
	ctx, cancel := context.WithCancel(m.ctx)
	m.cancelLoad = cancel
	m.generation++
	generation := m.generation
	orderGen := m.orderGen
	m.loading = true
	m.lastLoad = m.now
	showResources := m.settings.ShowResources
	return func() tea.Msg {
		rows, err := m.catalog.List(ctx)
		if err == nil && showResources {
			samples := m.catalog.Resources(ctx, rows)
			for i := range rows {
				if sample, ok := samples[rows[i].Spec.ID]; ok {
					rows[i].Resources = &sample
				}
			}
		}
		return loaded{rows, err, generation, orderGen}
	}
}

func (m model) taskIDs() []task.ID {
	ids := make([]task.ID, len(m.tasks))
	for i, r := range m.tasks {
		ids[i] = r.Spec.ID
	}
	return ids
}

func (m *model) swapSelected(direction int) bool {
	if m.tab != tabRunning || (direction != -1 && direction != 1) {
		return false
	}
	r, ok := m.current()
	if !ok {
		return false
	}
	idx := -1
	for i := range m.tasks {
		if m.tasks[i].Spec.ID == r.Spec.ID {
			idx = i
			break
		}
	}
	if idx < 0 {
		return false
	}
	next := idx + direction
	for next >= 0 && next < len(m.tasks) && m.visibleRunning(m.tasks[next]) != m.visibleRunning(m.tasks[idx]) {
		next += direction
	}
	if next < 0 || next >= len(m.tasks) {
		return false
	}
	tasks := slices.Clone(m.tasks)
	tasks[idx], tasks[next] = tasks[next], tasks[idx]
	m.tasks = tasks
	m.cursors[tabRunning] += direction
	return true
}

func (m *model) startSaveOrder() tea.Cmd {
	done := make(chan struct{})
	m.moveInFlight = true
	m.orderDirty = false
	m.saveDone = done
	ids := m.taskIDs()
	baseCtx := m.ctx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	saveCtx := context.WithoutCancel(baseCtx)
	return func() tea.Msg {
		defer close(done)
		ctx, cancel := context.WithTimeout(saveCtx, 5*time.Second)
		defer cancel()
		return orderSaved{err: m.catalog.SaveOrder(ctx, ids)}
	}
}

func preserveLocalOrder(incoming, local []task.Record) []task.Record {
	if len(incoming) < 2 || len(local) == 0 {
		return incoming
	}
	rank := make(map[task.ID]int, len(local))
	for i, r := range local {
		rank[r.Spec.ID] = i
	}
	ordered := slices.Clone(incoming)
	sort.SliceStable(ordered, func(i, j int) bool {
		a, aok := rank[ordered[i].Spec.ID]
		b, bok := rank[ordered[j].Spec.ID]
		if aok != bok {
			return aok
		}
		return aok && a < b
	})
	return ordered
}
func tickCmd() tea.Cmd { return tea.Tick(time.Second, func(t time.Time) tea.Msg { return tick(t) }) }
func (m model) Init() tea.Cmd {
	cmds := make([]tea.Cmd, 0, len(m.initCmds)+2)
	cmds = append(cmds, func() tea.Msg { return tick(time.Now()) })
	if m.background == nil {
		cmds = append(cmds, tea.RequestBackgroundColor)
	}
	cmds = append(cmds, m.initCmds...)
	return tea.Batch(cmds...)
}
func (m model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	next, cmd := m.update(msg)
	updated := next.(model)
	repaint := m.repaintPending && !updated.busy
	if updated.selected.Kind == "" && m.mode != updated.mode && (m.hasDialog() || updated.hasDialog()) {
		if updated.busy {
			updated.repaintPending = true
		} else {
			repaint = true
		}
	}
	if repaint && updated.selected.Kind == "" {
		updated.repaintPending = false
		cmd = tea.Batch(cmd, tea.ClearScreen)
	}
	return updated, cmd
}
func (m model) update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.BackgroundColorMsg:
		if msg.Color != nil {
			m.background = msg.Color
			return m, tea.ClearScreen
		}
		return m, nil
	case exitRequested:
		return m.quit()
	case checkedName:
		m.busy = false
		if msg.err != nil {
			m.err = msg.err
			return m, nil
		}
		if msg.suggested != msg.name {
			m.nameKind = msg.kind
			m.conflictName = msg.name
			m.proposedName = msg.suggested
			m.mode = "name-conflict"
			m.confirmChoice = 0
			return m, nil
		}
		return m.submitName(msg.kind, msg.name)
	case loaded:
		if msg.generation != m.generation {
			return m, nil
		}
		m.loading = false
		m.loadErr = msg.err
		if msg.err != nil {
			m.ready = true
			return m, nil
		}
		var selectedID task.ID
		rows := m.rows(tabRunning)
		if m.cursors[tabRunning] < len(rows) {
			selectedID = rows[m.cursors[tabRunning]].Spec.ID
		}
		var searchID task.ID
		if m.mode == "search" {
			srows := m.searchRows()
			if m.searchCursor < len(srows) {
				searchID = srows[m.searchCursor].Spec.ID
			}
		}
		for id, gen := range m.stoppedGen {
			if msg.generation > gen {
				delete(m.stoppedGen, id)
			}
		}
		tasks := msg.tasks
		if m.moveInFlight || m.orderDirty || msg.orderGen != m.orderGen {
			tasks = preserveLocalOrder(tasks, m.tasks)
		}
		m.tasks, m.ready = tasks, true
		if m.mode == "search" {
			m.searchCursor = refreshedCursor(m.searchRows(), searchID, m.searchCursor)
		}
		m.shortIDs = task.ShortIDs(m.tasks)
		m.now = time.Now()
		if m.initial != "" && m.tab == tabRunning {
			selectedID = m.initial
			m.initial = ""
		}
		m.cursors[tabRunning] = refreshedCursor(m.rows(tabRunning), selectedID, m.cursors[tabRunning])
		return m, nil
	case changed:
		m.busy = false
		m.err = msg.err
		var conflict *service.NameConflictError
		if errors.As(msg.err, &conflict) && m.nameKind == "rename" {
			m.mode = "name-conflict"
			m.conflictName = conflict.Name
			m.proposedName = conflict.Suggestion
			m.confirmChoice = 0
			m.err = nil
		}
		return m, m.startLoad()
	case orderSaved:
		m.saveDone = nil
		if msg.err != nil {
			m.moveInFlight = false
			m.orderDirty = false
			m.err = msg.err
			return m, m.startLoad()
		}
		if m.orderDirty {
			return m, m.startSaveOrder()
		}
		m.moveInFlight = false
		return m, nil
	case stopFinished:
		delete(m.stopping, msg.id)
		if msg.err != nil {
			delete(m.stoppedGen, msg.id)
			m.err = msg.err
		} else {
			if m.stoppedGen == nil {
				m.stoppedGen = make(map[task.ID]uint64)
			}
			m.stoppedGen[msg.id] = m.generation
		}
		m.cursors[tabRunning] = min(m.cursors[tabRunning], max(0, len(m.rows(tabRunning))-1))
		return m, m.startLoad()
	case saved:
		m.busy = false
		m.err = msg.err
		if msg.err != nil && msg.settings.SchemaVersion == 0 {
			return m, nil
		}
		m.settings = msg.settings
		m.draft = msg.settings
		m.settingsEditing = false
		m.message = m.locale().Text("saved")
		return m, m.startLoad()
	case tick:
		m.now = time.Time(msg)
		var cmd tea.Cmd
		if !m.busy && !m.loading && (m.lastLoad.IsZero() || m.now.Sub(m.lastLoad) >= time.Duration(m.settings.RefreshSeconds)*time.Second) {
			cmd = m.startLoad()
		}
		return m, tea.Batch(cmd, tickCmd())
	case tea.WindowSizeMsg:
		changed := m.width != msg.Width || m.height != msg.Height
		m.width, m.height = max(1, msg.Width), max(1, msg.Height)
		if m.mode == "search" {
			m.input.SetWidth(max(4, min(68, m.width-12)))
		} else {
			m.input.SetWidth(max(4, min(68, m.width-6)-9))
		}
		if changed {
			return m, tea.ClearScreen
		}
		return m, nil
	case tea.KeyPressMsg:
		if m.tab == tabAgents {
			switch msg.String() {
			case "enter":
				m.selected = Selection{Kind: "agents", State: m.state()}
				return m.quit()
			case "left", "shift+tab":
				m.selectTab(m.tab - 1)
			case "right", "tab":
				m.selectTab(m.tab + 1)
			case "esc":
				m.selectTab(tabRunning)
			case "q", "ctrl+c":
				return m.quit()
			}
			return m, nil
		}
		k := msg.String()
		if m.tooSmall() {
			if k == "q" || k == "ctrl+c" {
				return m.quit()
			}
			return m, nil
		}
		if k == "ctrl+enter" {
			return m, nil
		}
		if m.mode == "search" {
			return m.updateSearch(msg)
		}
		if k == "ctrl+f" && m.mode == "" && !m.busy {
			return m, m.openSearch()
		}
		if k == "ctrl+c" {
			return m.quit()
		}
		if m.mode == "settings" {
			return m.updateSettings(k)
		}
		if m.mode == "help" {
			switch k {
			case "esc", "q", "f1", "?":
				m.mode = ""
				if m.tab == tabSettings {
					m.mode = "settings"
				}
			}
			return m, nil
		}
		if m.mode == "connect" {
			switch k {
			case "esc", "q":
				m.mode = ""
				m.message = ""
			case "up", "k", "shift+tab":
				m.connectChoice = (m.connectChoice + 2) % 3
			case "down", "j", "tab":
				m.connectChoice = (m.connectChoice + 1) % 3
			case "enter":
				if connectionModes[m.connectChoice] == protocol.AttachTakeover {
					m.mode = "takeover"
					m.confirmChoice = 0
					return m, nil
				}
				m.selected = m.connectionSelection()
				return m.quit()
			}
			return m, nil
		}
		if m.mode == "takeover" {
			yes, done := m.confirmKey(k)
			if !done {
				return m, nil
			}
			m.mode = ""
			if yes {
				m.selected = m.connectionSelection()
				return m.quit()
			}
			m.message = ""
			return m, nil
		}
		if m.mode == "delete" {
			yes, done := m.confirmKey(k)
			if !done {
				return m, nil
			}
			if yes {
				id := m.target
				m.mode = ""
				m.busy = true
				return m, func() tea.Msg { return changed{m.catalog.Delete(m.ctx, string(id))} }
			}
			m.mode = ""
			return m, nil
		}
		if m.mode == "stop" {
			yes, done := m.confirmKey(k)
			if !done {
				return m, nil
			}
			m.mode = ""
			if !yes {
				return m, nil
			}
			id := m.target
			if m.stopping == nil {
				m.stopping = make(map[task.ID]bool)
			}
			m.stopping[id] = true
			m.cursors[tabRunning] = min(m.cursors[tabRunning], max(0, len(m.rows(tabRunning))-1))
			m.err = nil
			m.message = ""
			// Decouple from TUI lifetime once confirmed so attaching to another
			// task or quitting does not cancel an in-flight stop request.
			stopCtx := context.WithoutCancel(m.ctx)
			return m, func() tea.Msg { return stopFinished{id: id, err: m.catalog.Stop(stopCtx, string(id))} }
		}
		if m.mode == "name-conflict" {
			yes, done := m.confirmKey(k)
			if !done {
				return m, nil
			}
			if yes {
				return m.submitName(m.nameKind, m.proposedName)
			}
			m.mode = m.nameKind
			m.input.SetValue(m.conflictName)
			return m, m.input.Focus()
		}
		if m.mode == "new" || m.mode == "rename" {
			if m.busy {
				return m, nil
			}
			if k == "esc" {
				m.mode = ""
				return m, nil
			}
			if k == "enter" {
				name := strings.TrimSpace(m.input.Value())
				kind, id := m.mode, m.target
				if kind == "new" && name == "" {
					return m.submitName(kind, name)
				}
				m.busy = true
				if kind == "new" {
					id = ""
				}
				return m, func() tea.Msg {
					suggestion, err := m.catalog.NameSuggestion(m.ctx, name, id)
					return checkedName{kind: kind, name: name, suggested: suggestion, err: err}
				}
			}
		} else {
			switch k {
			case "shift+up", "shift+down":
				if m.busy {
					return m, nil
				}
				direction := 1
				if k == "shift+up" {
					direction = -1
				}
				if !m.swapSelected(direction) {
					return m, nil
				}
				m.initial = ""
				m.orderGen++
				m.err = nil
				if m.moveInFlight {
					m.orderDirty = true
					return m, nil
				}
				return m, m.startSaveOrder()
			case "q", "esc":
				return m.quit()
			case "left", "h", "shift+tab":
				m.selectTab(m.tab - 1)
			case "right", "l", "tab":
				m.selectTab(m.tab + 1)
			case "up", "k", "down", "j", "pgup", "pgdown", "home", "end":
				m.initial = ""
				m.cursors[m.tab] = scrollRow(k, m.cursors[m.tab], max(1, m.height-8), len(m.rows(m.tab))-1)
				return m, nil
			case "r", "f5":
				m.err = nil
				m.message = ""
				m.confirmChoice = 0
				return m, m.startLoad()
			case "f1", "?":
				if !m.busy {
					m.mode = "help"
				}
			case ",":
				if !m.busy {
					m.selectTab(tabSettings)
					m.settingsEditing = true
					m.settingRow = 0
				}
			case "n":
				if !m.busy {
					m.mode = "new"
					m.input.SetValue("")
					return m, m.input.Focus()
				}
			case "enter":
				if m.busy {
					return m, nil
				}
				if r, ok := m.current(); ok {
					if !active(r) {
						return m, nil
					}
					m.selected = Selection{Kind: "attach", ID: r.Spec.ID, State: m.state()}
					return m.quit()
				}
			case "e", "f2", "x", "delete", "backspace", "s", "c":
				r, ok := m.current()
				if !ok || m.busy {
					return m, nil
				}
				m.target = r.Spec.ID
				m.targetName = r.Spec.Name
				m.confirmChoice = 0
				m.err = nil
				m.message = ""
				if k == "c" {
					if !active(r) {
						m.message = m.locale().Text("finished_hint")
						return m, nil
					}
					m.mode = "connect"
					m.connectChoice = 2
					return m, nil
				}
				if k == "e" || k == "f2" {
					m.mode = "rename"
					m.input.SetValue(r.Spec.Name)
					return m, m.input.Focus()
				}
				if k == "x" || k == "delete" || k == "backspace" {
					if active(r) {
						m.message = m.locale().Text("stop_before_delete")
						return m, nil
					}
					m.mode = "delete"
					return m, nil
				}
				if !active(r) {
					return m, nil
				}
				if m.isStopping(r.Spec.ID) {
					m.message = m.locale().Text("stopping") + "…"
					return m, nil
				}
				m.mode = "stop"
				return m, nil
			}
			return m, nil
		}
	}
	if m.mode == "search" {
		return m.updateSearch(msg)
	}
	if m.mode == "new" || m.mode == "rename" {
		var cmd tea.Cmd
		m.input, cmd = m.input.Update(msg)
		return m, cmd
	}
	return m, nil
}
func (m model) updateSettings(k string) (tea.Model, tea.Cmd) {
	if m.busy {
		return m, nil
	}
	// Tab always navigates pages, including when editing a setting. Leaving a
	// page discards previews; only an explicit Enter save persists settings.
	switch k {
	case "tab":
		m.selectTab(m.tab + 1)
		return m, nil
	case "shift+tab":
		m.selectTab(m.tab - 1)
		return m, nil
	case ",":
		m.settingsEditing = true
		m.message = ""
		return m, nil
	}
	if !m.settingsEditing {
		switch k {
		case "left", "h":
			m.selectTab(m.tab - 1)
		case "right", "l":
			m.selectTab(m.tab + 1)
		case "enter":
			m.settingsEditing = true
		case "down", "j":
			m.settingsEditing = true
			m.settingRow = 0
		case "up", "k":
			m.settingsEditing = true
			m.settingRow = settingsCount - 1
		case "esc":
			m.selectTab(m.lastTaskTab)
		case "q":
			return m.quit()
		case "f1", "?":
			m.mode = "help"
		}
		if m.settingsEditing {
			m.message = ""
			m.err = nil
		}
		return m, nil
	}
	switch k {
	case "esc", "q":
		m.draft = m.settings
		m.settingsEditing = false
		m.err = nil
	case "up", "k":
		m.settingRow = (m.settingRow + settingsCount - 1) % settingsCount
	case "down", "j":
		m.settingRow = (m.settingRow + 1) % settingsCount
	case "left", "h":
		m.adjustSetting(-1)
	case "right", "l", " ":
		m.adjustSetting(1)
	case "enter":
		edit := m.draft.EditsFrom(m.settings)
		m.busy = true
		return m, func() tea.Msg {
			settings, err := m.catalog.UpdateSettings(m.ctx, edit)
			return saved{settings, err}
		}
	}
	return m, nil
}
func cycle[T comparable](value T, options []T, step int) T {
	index := max(0, slices.Index(options, value))
	return options[(index+step+len(options))%len(options)]
}
func (m *model) adjustSetting(step int) {
	switch m.settingRow {
	case 0:
		m.draft.Language = cycle(m.draft.Language, config.LanguageCodes(), step)
	case 1:
		m.draft.Theme = cycle(m.draft.Theme, config.Themes(), step)
	case 2:
		m.draft.ColorMode = cycle(m.draft.ColorMode, config.ColorModes(), step)
	case 3:
		m.draft.RefreshSeconds = cycle(m.draft.RefreshSeconds, []int{1, 2, 5}, step)
	case 4:
		m.draft.ShowResources = !m.draft.ShowResources
	case 5:
		m.draft.BurstLimitKB = cycle(m.draft.BurstLimitKB, config.BurstLimitOptions(), step)
	}
}

// quit renders an empty alternate screen before Bubble Tea restores the shell.
// Keep AltScreen enabled in the final view so no frame is painted on the shell.
func (m model) quit() (tea.Model, tea.Cmd) {
	m.quitting = true
	return m, tea.Quit
}

func decodePendingKeys(raw []byte) []tea.KeyPressMsg {
	var dec uv.EventDecoder
	var keys []tea.KeyPressMsg
	for len(raw) > 0 {
		n, ev := dec.Decode(raw)
		if n <= 0 {
			break
		}
		raw = raw[n:]
		switch e := ev.(type) {
		case uv.KeyPressEvent:
			keys = append(keys, tea.KeyPressMsg(e))
		case uv.MultiEvent:
			for _, sub := range e {
				if k, ok := sub.(uv.KeyPressEvent); ok {
					keys = append(keys, tea.KeyPressMsg(k))
				}
			}
		}
	}
	return keys
}

func (m *model) applyPendingInput(raw []byte) []tea.Cmd {
	var cmds []tea.Cmd
	for _, key := range decodePendingKeys(raw) {
		next, cmd := m.Update(key)
		*m = next.(model)
		if cmd != nil {
			cmds = append(cmds, cmd)
		}
		if m.quitting {
			break
		}
	}
	return cmds
}

func Run(ctx context.Context, catalog Backend, input io.Reader, output io.Writer, notice error, options Options) (Selection, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if ctx.Err() != nil {
		return Selection{}, nil
	}
	m := newModel(ctx, catalog, notice, options)
	if len(options.PendingInput) > 0 {
		pendingCmds := m.applyPendingInput(options.PendingInput)
		if m.quitting && !m.moveInFlight && len(m.stopping) == 0 && !m.busy {
			return m.selected, nil
		}
		m.initCmds = pendingCmds
	}
	// main owns process signals. Bridge cancellation into a graceful model quit
	// instead of killing Bubble Tea's context: the killed path closes its input
	// reader without joining it, and skips the final empty alternate-screen frame.
	program := tea.NewProgram(m, tea.WithContext(context.WithoutCancel(ctx)), tea.WithoutSignalHandler(), tea.WithInput(input), tea.WithOutput(output))
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			program.Send(exitRequested{})
		case <-done:
		}
	}()
	result, err := program.Run()
	final, ok := result.(model)
	if ok && final.cancelLoad != nil {
		final.cancelLoad()
	}
	if ok && final.saveDone != nil {
		select {
		case <-final.saveDone:
		case <-time.After(2 * time.Second):
		}
	}
	if ok && final.orderDirty {
		saveCtx, saveCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		_ = catalog.SaveOrder(saveCtx, final.taskIDs())
		saveCancel()
	}
	if errors.Is(err, tea.ErrInterrupted) ||
		(errors.Is(err, tea.ErrProgramKilled) && errors.Is(err, context.Canceled)) {
		return Selection{}, nil
	}
	if err != nil {
		return Selection{}, err
	}
	return final.selected, nil
}

func (m model) tabTotal() int {
	if m.agentctlPath != "" {
		return tabCount + 1
	}
	return tabCount
}
