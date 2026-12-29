package tui

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image/color"
	"io"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/colorprofile"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/raywcm/taskdock/internal/config"
	"github.com/raywcm/taskdock/internal/i18n"
	"github.com/raywcm/taskdock/internal/protocol"
	"github.com/raywcm/taskdock/internal/service"
	"github.com/raywcm/taskdock/internal/task"
)

const (
	tabRunning = iota
	tabPluginStart
)

const baseSettingsCount = 8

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
	SubscribePreview(context.Context, task.Record, int) (<-chan protocol.PreviewMessage, error)
	OpenPluginSession(context.Context, config.Plugin, int, int, string, color.Color) (service.PluginSession, error)
	ListTmuxSessions(context.Context) ([]service.TmuxSession, error)
	SubscribeTmuxPreview(context.Context, string, int) (<-chan protocol.PreviewMessage, error)
	RenameTmuxSession(context.Context, string, string) error
	KillTmuxSession(context.Context, string) error
}
type State struct {
	Tab          string
	Selected     task.ID
	Tasks        []task.Record
	TmuxSessions []service.TmuxSession
	Collapsed        map[task.ID]bool
	CollapsedChanges map[task.ID]bool
	SeenAlerts       map[task.ID]time.Time
	AlertsSeeded bool
	Background   color.Color
	Width        int
	Height       int
}
type Options struct {
	Plugins                   []config.Plugin
	PluginPool                *PluginPool
	Version                   string
	State                     State
	Conflict                  *task.Spec
	NameConflict              *service.NameConflictError
	PendingInput              []byte
	SyncOutput                bool
	SuppressScrollArrowsUntil time.Time
	IncludeTmux               bool
	OnAlert                   func(name string)
}
type Selection struct {
	Kind        string
	ID          task.ID
	Name        string
	Dir         string
	State       State
	Mode        string
	SyncHeld    bool
	FullHistory bool
}
type loaded struct {
	tasks      []task.Record
	tasksAt    time.Time
	tmux       []service.TmuxSession
	tmuxAt     time.Time
	tmuxErr    error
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
type spinnerTick struct{ gen uint64 }
type exitRequested struct{}

type groupOption struct {
	kind    string // "group", "create", "none"
	name    string
	current bool
}

type slotMover interface {
	MoveSlot(ctx context.Context, targetID task.ID, groupName string, direction int) error
}

type slotMove struct {
	id        task.ID
	group     string
	direction int
}

type model struct {
	allPlugins                           []config.Plugin
	shortIDs                             map[task.ID]string
	ctx                                  context.Context
	catalog                              Backend
	tasks                                []task.Record
	tmuxSessions                         []service.TmuxSession
	collapsed                            map[task.ID]bool
	collapsedChanges                     map[task.ID]bool
	pendingMoves                         []slotMove
	includeTmux                          bool
	spinFrame                            int
	spinGen                              uint64
	spinnerActive                        bool
	cursors                              [1]int
	tab                                  int
	err, loadErr                         error
	selected                             Selection
	ready                                bool
	width, height                        int
	mode                                 string
	target                               task.ID
	targetName                           string
	targetLabel                          string
	targetTmux                           string
	connectChoice                        int
	confirmChoice                        int
	nameKind, proposedName, conflictName string
	newDir                               string
	groupCursor                          int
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
	now, lastLoad, tasksAt, tmuxAt       time.Time
	generation                           uint64
	orderGen                             uint64
	moveInFlight                         bool
	orderDirty                           bool
	saveDone                             chan struct{}
	cancelLoad                           context.CancelFunc
	message                              string
	background                           color.Color
	initCmds                             []tea.Cmd
	syncOutput                           bool
	armSyncExit                          *atomic.Bool
	suppressScrollArrowsUntil            time.Time
	previewGen                           uint64
	previewID                            task.ID
	previewRows                          int
	previewOffset                        int
	previewDragActive                    bool
	previewDragY                         int
	listDragActive                       bool
	previewCancel                        context.CancelFunc
	previewCh                            <-chan protocol.PreviewMessage
	previewGroupCh                       <-chan groupPreviewMsg
	previewGroupSig                      string
	previewLines                         map[task.ID][]string
	previewStartedOnce                   bool
	previewPending                       bool
	previewLoading                       bool
	previewErr                           error
	pluginGen                            uint64
	pluginID                             string
	pluginCols                           int
	pluginRows                           int
	pluginMode                           string
	pluginCancel                         context.CancelFunc
	pluginReadCtx                        context.Context
	pluginReadCancel                     context.CancelFunc
	pluginSession                        service.PluginSession
	pluginCh                             <-chan protocol.PreviewMessage
	pluginLines                          map[string][]string
	keptPlugins                          map[string]*keptPlugin
	pluginPool                           *PluginPool
	pluginFocused                        bool
	pluginLoading                        bool
	pluginExited                         bool
	pluginErr                            error
	seenAlerts                           map[task.ID]time.Time
	alertsSeeded                         bool
	onAlert                              func(name string)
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
		allPlugins:                slices.Clone(options.Plugins),
		ctx:                       ctx,
		catalog:                   catalog,
		input:                     edit,
		width:                     width,
		height:                    height,
		settings:                  settings,
		err:                       notice,
		version:                   options.Version,
		initial:                   options.State.Selected,
		now:                       time.Now(),
		background:                options.State.Background,
		syncOutput:                options.SyncOutput,
		suppressScrollArrowsUntil: options.SuppressScrollArrowsUntil,
		includeTmux:               options.IncludeTmux,
		collapsed:                 mapsClone(options.State.Collapsed),
		previewLines:              make(map[task.ID][]string),
		pluginLines:               make(map[string][]string),
		pluginPool:                options.PluginPool,
		seenAlerts:                alertsClone(options.State.SeenAlerts),
		alertsSeeded:              options.State.AlertsSeeded,
		onAlert:                   options.OnAlert,
	}
	if options.PluginPool != nil {
		if len(options.PluginPool.kept) > 0 {
			m.keptPlugins = make(map[string]*keptPlugin, len(options.PluginPool.kept))
			for id, kept := range options.PluginPool.kept {
				m.keptPlugins[id] = kept
				delete(options.PluginPool.kept, id)
			}
			m.pruneKeptPlugins()
		}
		for id, lines := range options.PluginPool.lines {
			m.pluginLines[id] = lines
		}
	}
	if len(options.State.Tasks) > 0 || len(options.State.TmuxSessions) > 0 {
		m.tasks = slices.Clone(options.State.Tasks)
		m.tmuxSessions = slices.Clone(options.State.TmuxSessions)
		m.shortIDs = task.ShortIDs(m.tasks)
		m.ready = true
		if m.initial != "" {
			entries := m.sessionEntries()
			for i, e := range entries {
				if e.id == m.initial {
					m.cursors[tabRunning] = i
					m.initial = ""
					break
				}
			}
			if m.initial != "" {
				m.cursors[tabRunning] = min(m.cursors[tabRunning], max(0, len(entries)-1))
			}
		}
	}
	tab := options.State.Tab
	if tab == "" {
		tab = settings.DefaultTab
	}
	m.lastTaskTab = tabRunning
	if tab == "settings" {
		m.tab = m.settingsTab()
		m.mode = "settings"
		m.draft = m.settings
	} else if id, ok := strings.CutPrefix(tab, "plugin:"); ok {
		for i, p := range m.activePlugins() {
			if p.ID == id {
				m.tab = tabPluginStart + i
				break
			}
		}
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
		m.setInputValue(m.conflictName)
		m.mode = "name-conflict"
		m.err = nil
	}
	return m
}

var connectionModes = [...]string{protocol.AttachTakeover, protocol.AttachReadOnly, protocol.AttachShared}

func (m model) connectionSelection() Selection {
	tab := m.tabStateName(m.lastTaskTab)
	if m.isTaskTab(m.tab) {
		tab = m.tabStateName(m.tab)
	}
	return Selection{Kind: "attach", ID: m.target, State: m.stateFor(tab, m.target), Mode: connectionModes[m.connectChoice]}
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

func (m model) isTaskTab(tab int) bool { return tab == tabRunning }

func (m model) rows(tab int) []task.Record {
	if !m.isTaskTab(tab) {
		return nil
	}
	entries := m.sessionEntries()
	rows := make([]task.Record, 0, len(entries))
	for _, e := range entries {
		rows = append(rows, e.record)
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
	e, ok := m.currentEntry()
	if !ok || e.kind == entryGroup {
		return task.Record{}, false
	}
	return e.record, true
}
func mapsClone(src map[task.ID]bool) map[task.ID]bool {
	dst := make(map[task.ID]bool, len(src))
	for k, v := range src {
		if v {
			dst[k] = true
		}
	}
	return dst
}
func alertsClone(src map[task.ID]time.Time) map[task.ID]time.Time {
	dst := make(map[task.ID]time.Time, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}
func (m *model) observeAlerts(tasks []task.Record) {
	if m.seenAlerts == nil {
		m.seenAlerts = make(map[task.ID]time.Time)
	}
	activeIDs := make(map[task.ID]bool, len(tasks))
	var fresh []string
	for _, r := range tasks {
		if !active(r) {
			continue
		}
		activeIDs[r.Spec.ID] = true
		if r.Runtime == nil || r.Runtime.AlertAt == nil {
			delete(m.seenAlerts, r.Spec.ID)
			continue
		}
		at := *r.Runtime.AlertAt
		prev, ok := m.seenAlerts[r.Spec.ID]
		if !ok || at.After(prev) {
			m.seenAlerts[r.Spec.ID] = at
			if m.alertsSeeded {
				fresh = append(fresh, sessionDisplayName(r, r.Spec.Name))
			}
		}
	}
	for id := range m.seenAlerts {
		if !activeIDs[id] {
			delete(m.seenAlerts, id)
		}
	}
	m.alertsSeeded = true
	if m.onAlert != nil {
		for _, name := range fresh {
			m.onAlert(name)
		}
	}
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
func (m model) snapshotTmuxSessions() []service.TmuxSession {
	if !m.ready || !m.settings.ShowTmux {
		return nil
	}
	sessions := make([]service.TmuxSession, 0, len(m.tmuxSessions))
	for _, s := range m.tmuxSessions {
		sid := task.ID(tmuxIDPrefix + s.Name)
		if m.isStopping(sid) || m.isOptimisticallyStopped(sid) {
			continue
		}
		sessions = append(sessions, s)
	}
	return sessions
}
func (m model) stateFor(tab string, selected task.ID) State {
	return State{
		Tab:              tab,
		Selected:         selected,
		Tasks:            m.snapshotTasks(),
		TmuxSessions:     m.snapshotTmuxSessions(),
		Collapsed:        mapsClone(m.collapsed),
		CollapsedChanges: mapsClone(m.collapsedChanges),
		SeenAlerts:       alertsClone(m.seenAlerts),
		AlertsSeeded:     m.alertsSeeded,
		Background:       m.background,
		Width:            m.width,
		Height:           m.height,
	}
}
func (m model) state() State {
	var selected task.ID
	if e, ok := m.currentEntry(); ok {
		selected = e.id
	}
	return m.stateFor(m.tabStateName(m.tab), selected)
}

func (m model) dialogInputWidth() int {
	return max(4, min(68, m.width-6)-9)
}

func (m model) idleMode() string {
	if m.tab == m.settingsTab() {
		return "settings"
	}
	return ""
}

// selectTab cancels unsaved previews and keeps task-list cursors independent.
func (m *model) selectTab(tab int) {
	if m.busy {
		return
	}
	if m.isTaskTab(m.tab) {
		m.lastTaskTab = m.tab
	}
	oldTab := m.tab
	oldTotal := m.tabTotal()
	norm := ((tab % oldTotal) + oldTotal) % oldTotal
	targetState := m.tabStateName(norm)
	movingLeft := tab < oldTab

	m.mode = ""
	m.settingsEditing = false
	m.draft = m.settings
	m.err = nil
	m.message = ""

	switch {
	case targetState == "running":
		m.tab = tabRunning
	case targetState == "settings":
		m.tab = m.settingsTab()
	case strings.HasPrefix(targetState, "plugin:"):
		id := strings.TrimPrefix(targetState, "plugin:")
		found := -1
		for i, p := range m.activePlugins() {
			if p.ID == id {
				found = tabPluginStart + i
				break
			}
		}
		if found >= 0 {
			m.tab = found
		} else if movingLeft {
			m.tab = max(tabRunning, m.settingsTab()-1)
		} else {
			m.tab = tabRunning
		}
	default:
		total := m.tabTotal()
		m.tab = ((tab % total) + total) % total
	}
	if m.tab == m.settingsTab() {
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
	loadTmux := m.includeTmux && m.settings.ShowTmux
	type tmuxResult struct {
		sessions []service.TmuxSession
		at       time.Time
		err      error
	}
	return func() tea.Msg {
		var tmuxCh chan tmuxResult
		if loadTmux {
			tmuxCh = make(chan tmuxResult, 1)
			go func() {
				at := time.Now()
				sessions, terr := m.catalog.ListTmuxSessions(ctx)
				tmuxCh <- tmuxResult{sessions: sessions, at: at, err: terr}
			}()
		}
		rows, err := m.catalog.List(ctx)
		tasksAt := time.Now()
		if err == nil {
			samples := m.catalog.Resources(ctx, rows)
			for i := range rows {
				if sample, ok := samples[rows[i].Spec.ID]; ok {
					rows[i].Resources = &sample
				}
			}
		}
		var tmuxRows []service.TmuxSession
		var tmuxAt time.Time
		var tmuxErr error
		if tmuxCh != nil {
			res := <-tmuxCh
			tmuxRows, tmuxAt, tmuxErr = res.sessions, res.at, res.err
		}
		return loaded{rows, tasksAt, tmuxRows, tmuxAt, tmuxErr, err, generation, orderGen}
	}
}

func (m model) taskIDs() []task.ID {
	ids := make([]task.ID, len(m.tasks))
	for i, r := range m.tasks {
		ids[i] = r.Spec.ID
	}
	return ids
}

func (m *model) swapSelected(direction int) (slotMove, bool) {
	if !m.isTaskTab(m.tab) || (direction != -1 && direction != 1) {
		return slotMove{}, false
	}
	e, ok := m.currentEntry()
	if !ok {
		return slotMove{}, false
	}
	if e.kind == entryGroup {
		if m.swapTopLevelSlot(direction, e.label, -1, e.id) {
			return slotMove{group: e.label, direction: direction}, true
		}
		return slotMove{}, false
	}
	if e.kind != entryTask || isTmuxRecord(e.record) {
		return slotMove{}, false
	}
	r := e.record
	idx := -1
	for i := range m.tasks {
		if m.tasks[i].Spec.ID == r.Spec.ID {
			idx = i
			break
		}
	}
	if idx < 0 {
		return slotMove{}, false
	}
	// If inside a group, swap only with the adjacent visible task in the same group.
	if group, _, grouped := splitSessionGroup(r.Spec.Name); grouped {
		next := idx + direction
		for next >= 0 && next < len(m.tasks) {
			if m.visibleRunning(m.tasks[next]) {
				if g, _, ok := splitSessionGroup(m.tasks[next].Spec.Name); ok && g == group {
					break
				}
			}
			next += direction
		}
		if next < 0 || next >= len(m.tasks) {
			return slotMove{}, false
		}
		tasks := slices.Clone(m.tasks)
		tasks[idx], tasks[next] = tasks[next], tasks[idx]
		m.tasks = tasks
		m.cursors[tabRunning] = refreshedEntryCursor(m.sessionEntries(), r.Spec.ID, m.cursors[tabRunning])
		return slotMove{id: r.Spec.ID, direction: direction}, true
	}

	// Ungrouped task: reorder across visual top-level slots (single tasks and group blocks)
	// so Shift+Up/Down never leaves the cursor out of bounds or silently no-ops.
	if m.swapTopLevelSlot(direction, "", idx, r.Spec.ID) {
		return slotMove{id: r.Spec.ID, direction: direction}, true
	}
	return slotMove{}, false
}

func (m *model) swapTopLevelSlot(direction int, groupName string, taskIdx int, selectedID task.ID) bool {
	type slot struct {
		group   string
		indices []int
	}
	groupSlot := make(map[string]int)
	var slots []slot
	var visPos []int
	mySlot := -1
	for i := range m.tasks {
		if !m.visibleRunning(m.tasks[i]) {
			continue
		}
		visPos = append(visPos, i)
		if g, _, ok := splitSessionGroup(m.tasks[i].Spec.Name); ok {
			if si, exists := groupSlot[g]; exists {
				slots[si].indices = append(slots[si].indices, i)
			} else {
				si = len(slots)
				groupSlot[g] = si
				if groupName != "" && g == groupName {
					mySlot = si
				}
				slots = append(slots, slot{group: g, indices: []int{i}})
			}
			continue
		}
		if groupName == "" && i == taskIdx {
			mySlot = len(slots)
		}
		slots = append(slots, slot{indices: []int{i}})
	}
	targetSlot := mySlot + direction
	if mySlot < 0 || targetSlot < 0 || targetSlot >= len(slots) {
		return false
	}
	slots[mySlot], slots[targetSlot] = slots[targetSlot], slots[mySlot]
	reorderedVisible := make([]task.Record, 0, len(visPos))
	for _, sl := range slots {
		for _, ti := range sl.indices {
			reorderedVisible = append(reorderedVisible, m.tasks[ti])
		}
	}
	reordered := slices.Clone(m.tasks)
	for k, pos := range visPos {
		reordered[pos] = reorderedVisible[k]
	}
	m.tasks = reordered
	m.cursors[tabRunning] = refreshedEntryCursor(m.sessionEntries(), selectedID, m.cursors[tabRunning])
	return true
}

func (m *model) startSaveOrder() tea.Cmd {
	done := make(chan struct{})
	m.moveInFlight = true
	m.orderDirty = false
	m.saveDone = done
	ids := m.taskIDs()
	moves := m.pendingMoves
	m.pendingMoves = nil
	mover, hasMover := m.catalog.(slotMover)
	baseCtx := m.ctx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	saveCtx := context.WithoutCancel(baseCtx)
	return func() tea.Msg {
		defer close(done)
		ctx, cancel := context.WithTimeout(saveCtx, 5*time.Second)
		defer cancel()
		if hasMover && len(moves) > 0 {
			for _, mv := range moves {
				if err := mover.MoveSlot(ctx, mv.id, mv.group, mv.direction); err != nil {
					return orderSaved{err: err}
				}
			}
			return orderSaved{}
		}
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
func spinnerTickCmd(gen uint64) tea.Cmd {
	return tea.Tick(120*time.Millisecond, func(time.Time) tea.Msg { return spinnerTick{gen: gen} })
}
func (m model) Init() tea.Cmd {
	cmds := make([]tea.Cmd, 0, len(m.initCmds)+4)
	cmds = append(cmds, func() tea.Msg { return tick(time.Now()) })
	if m.background == nil {
		cmds = append(cmds, tea.RequestBackgroundColor)
	}
	if m.tab == tabRunning && m.previewVisible() {
		cmds = append(cmds, func() tea.Msg { return previewInit{} })
	} else if _, ok := m.currentPlugin(); ok {
		cmds = append(cmds, func() tea.Msg { return pluginInit{} })
	}
	cmds = append(cmds, m.initCmds...)
	return tea.Batch(cmds...)
}
func (m model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	next, cmd := m.update(msg)
	updated := next.(model)
	if previewCmd := updated.reconcilePreview(m); previewCmd != nil {
		cmd = tea.Batch(cmd, previewCmd)
	}
	if pluginCmd := updated.reconcilePluginSession(); pluginCmd != nil {
		cmd = tea.Batch(cmd, pluginCmd)
	}
	if updated.hasActiveSession() && !updated.spinnerActive {
		updated.spinnerActive = true
		updated.spinGen++
		cmd = tea.Batch(cmd, spinnerTickCmd(updated.spinGen))
	} else if !updated.hasActiveSession() {
		updated.spinnerActive = false
	}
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
	case tea.MouseMsg:
		return m.handleMouse(msg)
	case previewInit:
		m.previewStartedOnce = true
		return m, nil
	case pluginInit:
		return m, nil
	case pluginOpened:
		if msg.gen != m.pluginGen {
			if msg.session != nil {
				_ = msg.session.Close()
			}
			return m, nil
		}
		if msg.err != nil {
			m.pluginLoading = false
			m.pluginErr = msg.err
			return m, nil
		}
		m.pluginSession = msg.session
		m.pluginCh = msg.session.Frames()
		readCmd := m.startPluginRead(msg.gen, msg.id, m.pluginCh)
		if (msg.cols != m.pluginCols || msg.rows != m.pluginRows) && m.pluginCols > 0 && m.pluginRows > 0 {
			sess := msg.session
			cols, rows := m.pluginCols, m.pluginRows
			return m, tea.Batch(readCmd, func() tea.Msg {
				_ = sess.Resize(cols, rows)
				return nil
			})
		}
		return m, readCmd
	case pluginFrame:
		if msg.gen != m.pluginGen {
			return m, nil
		}
		if !msg.ok {
			m.cancelPluginReads()
			if m.pluginSession != nil {
				_ = m.pluginSession.Close()
				m.pluginSession = nil
			}
			if m.pluginCancel != nil {
				m.pluginCancel()
				m.pluginCancel = nil
			}
			m.pluginCh = nil
			m.pluginID = msg.id
			m.pluginFocused = false
			m.pluginLoading = false
			m.pluginExited = true
			return m, nil
		}
		if m.pluginLines == nil {
			m.pluginLines = make(map[string][]string)
		}
		m.pluginLines[msg.id] = msg.frame.Lines
		m.pluginLoading = false
		m.pluginErr = nil
		return m, waitPluginFrame(m.pluginReadCtx, msg.gen, msg.id, m.pluginCh)
	case previewDebounce:
		if msg.gen != m.previewGen || m.tab != tabRunning || m.quitting {
			return m, nil
		}
		m.previewPending = false
		e, ok := m.currentEntry()
		if !ok || e.id != msg.id {
			return m, nil
		}
		if isGroupHeader(e) {
			members := m.groupMembers(e)
			if len(members) == 0 {
				return m, nil
			}
			return m, m.beginGroupPreviewStream(members, msg.rows)
		}
		r := e.record
		if !active(r) || r.Runtime == nil {
			return m, nil
		}
		return m, m.beginPreviewStream(r, msg.rows)
	case previewStarted:
		if msg.gen != m.previewGen {
			return m, nil
		}
		if msg.err != nil {
			if m.previewCancel != nil {
				m.previewCancel()
				m.previewCancel = nil
			}
			m.previewLoading = false
			m.previewErr = msg.err
			return m, nil
		}
		m.previewCh = msg.ch
		return m, waitPreview(msg.gen, msg.id, msg.ch)
	case previewFrame:
		if msg.gen != m.previewGen {
			return m, nil
		}
		if !msg.ok {
			if m.previewCancel != nil {
				m.previewCancel()
				m.previewCancel = nil
			}
			m.previewCh = nil
			m.previewLoading = false
			return m, nil
		}
		if m.previewLines == nil {
			m.previewLines = make(map[task.ID][]string)
		}
		m.previewLines[msg.id] = msg.frame.Lines
		m.previewLoading = false
		m.previewErr = nil
		return m, waitPreview(msg.gen, msg.id, m.previewCh)
	case groupPreviewFrame:
		if msg.gen != m.previewGen {
			return m, nil
		}
		if !msg.ok {
			if m.previewCancel != nil {
				m.previewCancel()
				m.previewCancel = nil
			}
			m.previewGroupCh = nil
			return m, nil
		}
		if m.previewLines == nil {
			m.previewLines = make(map[task.ID][]string)
		}
		for id, frame := range msg.frames {
			m.previewLines[id] = frame.Lines
		}
		return m, waitGroupPreview(msg.gen, m.previewGroupCh)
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
			if m.mode == "group" {
				return m, m.input.Focus()
			}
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
		entries := m.sessionEntries()
		if m.cursors[tabRunning] < len(entries) {
			selectedID = entries[m.cursors[tabRunning]].id
		}
		var searchID task.ID
		if m.mode == "search" {
			srows := m.searchRows()
			if m.searchCursor < len(srows) {
				searchID = srows[m.searchCursor].id
			}
		}
		for id, gen := range m.stoppedGen {
			if isTmuxID(id) && msg.tmuxErr != nil {
				continue
			}
			if msg.generation > gen {
				delete(m.stoppedGen, id)
			}
		}
		tasks := msg.tasks
		if m.moveInFlight || m.orderDirty || msg.orderGen != m.orderGen {
			tasks = preserveLocalOrder(tasks, m.tasks)
		}
		m.tasks, m.ready = tasks, true
		m.now = time.Now()
		m.lastLoad = m.now
		if !msg.tasksAt.IsZero() {
			m.tasksAt = msg.tasksAt
		} else {
			m.tasksAt = m.now
		}
		if msg.tmuxErr == nil {
			m.tmuxSessions = msg.tmux
			if !msg.tmuxAt.IsZero() {
				m.tmuxAt = msg.tmuxAt
			} else {
				m.tmuxAt = m.now
			}
		}
		m.observeAlerts(tasks)
		m.prunePreviewCache()
		if m.mode == "search" {
			m.searchCursor = refreshedEntryCursor(m.searchRows(), searchID, m.searchCursor)
		}
		m.shortIDs = task.ShortIDs(m.tasks)
		if m.initial != "" && m.isTaskTab(m.tab) {
			selectedID = m.initial
			m.initial = ""
		}
		m.cursors[tabRunning] = refreshedEntryCursor(m.sessionEntries(), selectedID, m.cursors[tabRunning])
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
			m.pendingMoves = nil
			m.err = msg.err
			return m, m.startLoad()
		}
		if m.orderDirty || len(m.pendingMoves) > 0 {
			return m, m.startSaveOrder()
		}
		m.moveInFlight = false
		if _, hasMover := m.catalog.(slotMover); hasMover {
			return m, m.startLoad()
		}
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
			delete(m.previewLines, msg.id)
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
		m.pruneKeptPlugins()
		m.tab = m.settingsTab()
		m.settingsEditing = false
		m.message = m.locale().Text("saved")
		return m, m.startLoad()
	case spinnerTick:
		if msg.gen != m.spinGen || !m.spinnerActive {
			return m, nil
		}
		m.now = time.Now()
		if !m.hasActiveSession() {
			m.spinnerActive = false
			return m, nil
		}
		m.spinFrame = (m.spinFrame + 1) % len(brailleSpinner)
		return m, spinnerTickCmd(m.spinGen)
	case tick:
		m.previewStartedOnce = true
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
	case tea.PasteMsg:
		if _, ok := m.currentPlugin(); ok && m.pluginFocused && m.pluginSession != nil && len(msg.Content) > 0 {
			sess := m.pluginSession
			data := []byte(msg.Content)
			return m, func() tea.Msg {
				_ = sess.Write(data)
				return nil
			}
		}
	case tea.KeyPressMsg:
		k := msg.String()
		if !m.suppressScrollArrowsUntil.IsZero() {
			if (k == "up" || k == "down") && time.Now().Before(m.suppressScrollArrowsUntil) {
				return m, nil
			}
			m.suppressScrollArrowsUntil = time.Time{}
		}
		if m.tooSmall() {
			if k == "q" || k == "ctrl+c" {
				return m.quit()
			}
			return m, nil
		}
		if _, ok := m.currentPlugin(); ok && m.mode == "" {
			if m.pluginFocused {
				switch k {
				case "esc", "ctrl+q", "f12":
					m.pluginFocused = false
					return m, nil
				}
				if m.pluginSession != nil {
					if data := encodeKeyPress(msg); len(data) > 0 {
						sess := m.pluginSession
						return m, func() tea.Msg {
							_ = sess.Write(data)
							return nil
						}
					}
				}
				return m, nil
			}
			switch k {
			case "enter":
				if m.pluginSession != nil {
					m.pluginFocused = true
				} else if m.pluginExited || m.pluginErr != nil {
					m.pluginExited = false
					m.pluginErr = nil
					m.pluginID = ""
				}
			case "shift+tab":
				m.selectTab(m.tab - 1)
			case "tab":
				m.selectTab(m.tab + 1)
			case ",":
				m.selectTab(m.settingsTab())
				m.settingsEditing = true
				m.settingRow = 0
			case "f1", "?":
				m.mode = "help"
			case "esc":
				m.selectTab(m.lastTaskTab)
			case "q", "ctrl+c":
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
		if m.mode == "group" {
			return m.updateGroup(msg)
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
				if m.tab == m.settingsTab() {
					m.mode = "settings"
				}
			}
			return m, nil
		}
		if m.mode == "connect" {
			switch k {
			case "esc", "q":
				m.mode = m.idleMode()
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
			m.mode = m.idleMode()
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
			if isTmuxID(id) {
				target := m.targetTmux
				if target == "" {
					target = m.targetName
				}
				return m, func() tea.Msg { return stopFinished{id: id, err: m.catalog.KillTmuxSession(stopCtx, target)} }
			}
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
			m.input.SetWidth(m.dialogInputWidth())
			m.setInputValue(m.conflictName)
			return m, m.input.Focus()
		}
		if m.mode == "new" || m.mode == "rename" {
			if m.busy {
				return m, nil
			}
			if k == "esc" {
				m.mode = ""
				m.input.Blur()
				return m, nil
			}
			if k == "enter" {
				name := strings.TrimSpace(m.input.Value())
				// Keep a trailing slash so the service picks the numbered name
				// under its catalog lock instead of racing on a stale snapshot.
				if m.mode == "new" && strings.HasSuffix(name, "/") {
					if prefix := strings.TrimRight(name, "/"); prefix == "" {
						name = ""
					} else {
						name = prefix + "/"
					}
				}
				return m.submitName(m.mode, name)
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
				mv, moved := m.swapSelected(direction)
				if !moved {
					return m, nil
				}
				m.pendingMoves = append(m.pendingMoves, mv)
				m.initial = ""
				m.orderGen++
				m.err = nil
				if m.moveInFlight {
					m.orderDirty = true
					return m, nil
				}
				return m, m.startSaveOrder()
			case "q":
				return m.quit()
			case "shift+tab":
				m.selectTab(m.tab - 1)
			case "tab":
				m.selectTab(m.tab + 1)
			case "right", "l":
				if e, ok := m.currentEntry(); ok && e.hasChildren && e.collapsed {
					m.setCollapsed(e.id, false)
					m.cursors[tabRunning] = refreshedEntryCursor(m.sessionEntries(), e.id, m.cursors[tabRunning])
				}
				return m, nil
			case "left", "h":
				entries := m.sessionEntries()
				if len(entries) == 0 {
					return m, nil
				}
				idx := min(max(0, m.cursors[tabRunning]), len(entries)-1)
				e := entries[idx]
				if e.hasChildren && !e.collapsed {
					m.setCollapsed(e.id, true)
					m.cursors[tabRunning] = refreshedEntryCursor(m.sessionEntries(), e.id, idx)
					m.previewOffset = 0
					return m, nil
				}
				if e.indent != "" {
					for i := idx - 1; i >= 0; i-- {
						if isGroupHeader(entries[i]) {
							m.cursors[tabRunning] = i
							m.previewOffset = 0
							break
						}
					}
				}
				return m, nil
			case "up", "k", "down", "j", "pgup", "pgdown", "home", "end":
				m.initial = ""
				pageSize := max(1, m.height-8)
				if m.previewVisible() {
					listHeight, _ := m.browseHeights()
					pageSize = max(1, listHeight)
				}
				prevCursor := m.cursors[tabRunning]
				m.cursors[tabRunning] = scrollRow(k, m.cursors[tabRunning], pageSize, len(m.sessionEntries())-1)
				if m.cursors[tabRunning] != prevCursor {
					m.previewOffset = 0
				}
				return m, nil
			case "space", " ":
				if e, ok := m.currentEntry(); ok && e.hasChildren {
					if !e.collapsed {
						m.previewOffset = 0
					}
					m.setCollapsed(e.id, !e.collapsed)
					m.cursors[tabRunning] = refreshedEntryCursor(m.sessionEntries(), e.id, m.cursors[tabRunning])
				}
				return m, nil
			case "[", "]", "alt+up", "alt+down":
				if m.tab == tabRunning && m.previewVisible() {
					_, previewContent := m.browseHeights()
					step := max(1, previewContent/2)
					switch k {
					case "[":
						m.scrollPreview(step)
					case "]":
						m.scrollPreview(-step)
					case "alt+up":
						m.scrollPreview(3)
					case "alt+down":
						m.scrollPreview(-3)
					}
				}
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
					m.selectTab(m.settingsTab())
					m.settingsEditing = true
					m.settingRow = 0
				}
			case "n":
				if !m.busy {
					prefix, dir := m.newSessionDefaults()
					m.mode = "new"
					m.newDir = dir
					m.input.SetWidth(m.dialogInputWidth())
					m.setInputValue(prefix)
					return m, m.input.Focus()
				}
			case "enter", "H":
				if m.busy {
					return m, nil
				}
				if e, ok := m.currentEntry(); ok {
					if isGroupHeader(e) {
						if msg.String() == "H" {
							return m, nil
						}
						if m.collapsed == nil {
							m.collapsed = make(map[task.ID]bool)
						}
						m.collapsed[e.id] = !m.collapsed[e.id]
						m.cursors[tabRunning] = refreshedEntryCursor(m.sessionEntries(), e.id, m.cursors[tabRunning])
						return m, nil
					}
					r := e.record
					if !active(r) {
						return m, nil
					}
					if e.kind == entryTmuxSession || e.kind == entryTmuxWindow {
						if msg.String() == "H" {
							return m, nil
						}
						m.selected = Selection{Kind: "attach-tmux", ID: e.id, Name: e.tmuxTarget, State: m.state()}
						return m.quit()
					}
					m.selected = Selection{Kind: "attach", ID: r.Spec.ID, State: m.state(), FullHistory: msg.String() == "H"}
					return m.quit()
				}
			case "g":
				e, ok := m.currentEntry()
				if !ok || m.busy || e.kind != entryTask || !active(e.record) {
					return m, nil
				}
				return m.openGroupPicker(e.record)
			case "e", "f2", "x", "delete", "s", "c":
				e, ok := m.currentEntry()
				if !ok || m.busy || e.kind == entryGroup {
					return m, nil
				}
				r := e.record
				m.target = e.id
				m.targetName = r.Spec.Name
				m.targetLabel = sessionDisplayName(r, r.Spec.Name)
				m.targetTmux = e.tmuxTarget
				m.confirmChoice = 0
				m.err = nil
				m.message = ""
				if k == "c" {
					if isTmuxRecord(r) {
						return m, nil
					}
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
					m.input.SetWidth(m.dialogInputWidth())
					name := r.Spec.Name
					if e.tmuxRename != "" {
						name = e.tmuxRename
					}
					m.setInputValue(name)
					return m, m.input.Focus()
				}
				if k == "x" || k == "delete" {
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
	if m.mode == "group" {
		return m.updateGroup(msg)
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
		case "enter":
			m.settingsEditing = true
		case "down", "j":
			m.settingsEditing = true
			m.settingRow = 0
		case "up", "k":
			m.settingsEditing = true
			m.settingRow = m.settingsCount() - 1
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
		m.tab = m.settingsTab()
		m.settingsEditing = false
		m.err = nil
	case "up", "k":
		count := m.settingsCount()
		m.settingRow = (m.settingRow + count - 1) % count
	case "down", "j":
		count := m.settingsCount()
		m.settingRow = (m.settingRow + 1) % count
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
func (m *model) setCollapsed(id task.ID, collapsed bool) {
	if m.collapsedChanges == nil {
		m.collapsedChanges = make(map[task.ID]bool)
	}
	m.collapsedChanges[id] = collapsed
	if collapsed {
		if m.collapsed == nil {
			m.collapsed = make(map[task.ID]bool)
		}
		m.collapsed[id] = true
		return
	}
	delete(m.collapsed, id)
}

func (m *model) adjustSetting(step int) {
	switch m.settingRow {
	case 0:
		m.draft.Language = cycle(m.draft.Language, config.LanguageCodes(), step)
	case 1:
		m.draft.RefreshSeconds = cycle(m.draft.RefreshSeconds, []int{1, 2, 5}, step)
	case 2:
		m.draft.ShowResources = !m.draft.ShowResources
	case 3:
		m.draft.ShowPreview = !m.draft.ShowPreview
	case 4:
		m.draft.ShowTmux = !m.draft.ShowTmux
	case 5:
		m.draft.SwitchLimitKB = cycle(m.draft.SwitchLimitKB, config.SwitchLimitOptions(), step)
	case 6:
		m.draft.BurstLimitKB = cycle(m.draft.BurstLimitKB, config.BurstLimitOptions(), step)
	case 7:
		m.draft.Mouse = !m.draft.Mouse
	default:
		idx := m.settingRow - baseSettingsCount
		if idx >= 0 && idx < len(m.allPlugins) {
			id := m.allPlugins[idx].ID
			m.draft.SetPluginEnabled(id, !m.draft.PluginEnabled(id))
			m.tab = m.settingsTab()
		}
	}
}

// quit renders an empty alternate screen before Bubble Tea restores the shell.
// Keep AltScreen enabled in the final view so no frame is painted on the shell.
func (m model) quit() (tea.Model, tea.Cmd) {
	m.stopPreview()
	if m.selected.Kind != "" && m.pluginPool != nil {
		m.stashOrStopPluginSession()
		m.saveKeptPluginsToPool()
	} else {
		m.stopPluginSession()
		m.closeAllKeptPlugins()
	}
	m.quitting = true
	if m.syncOutput && m.selected.Kind != "" && m.armSyncExit != nil {
		m.armSyncExit.Store(true)
	}
	return m, tea.Quit
}

func (m model) existingGroups() []string {
	seen := make(map[string]bool)
	var groups []string
	for _, r := range m.tasks {
		if !m.visibleRunning(r) {
			continue
		}
		if g, _, ok := splitSessionGroup(r.Spec.Name); ok && !seen[g] {
			seen[g] = true
			groups = append(groups, g)
		}
	}
	return groups
}

func normalizeGroupInput(raw string) string {
	group := strings.Trim(strings.TrimSpace(raw), "/")
	if i := strings.IndexByte(group, '/'); i >= 0 {
		group = strings.TrimSpace(group[:i])
	}
	return group
}

func (m model) visibleGroupOptions() []groupOption {
	curGroup, _, _ := splitSessionGroup(m.targetName)
	groups := m.existingGroups()
	typed := normalizeGroupInput(m.input.Value())
	if typed == "" {
		opts := make([]groupOption, 0, len(groups)+1)
		for _, g := range groups {
			opts = append(opts, groupOption{kind: "group", name: g, current: g == curGroup})
		}
		if curGroup != "" {
			opts = append(opts, groupOption{kind: "none"})
		}
		return opts
	}
	lowerTyped := strings.ToLower(typed)
	opts := make([]groupOption, 0, len(groups)+1)
	exactIdx := -1
	for i, g := range groups {
		if g == typed {
			exactIdx = i
			break
		}
	}
	if exactIdx >= 0 {
		g := groups[exactIdx]
		opts = append(opts, groupOption{kind: "group", name: g, current: g == curGroup})
	} else {
		opts = append(opts, groupOption{kind: "create", name: typed})
	}
	for i, g := range groups {
		if i == exactIdx {
			continue
		}
		if strings.Contains(strings.ToLower(g), lowerTyped) {
			opts = append(opts, groupOption{kind: "group", name: g, current: g == curGroup})
		}
	}
	return opts
}

func (m model) openGroupPicker(r task.Record) (tea.Model, tea.Cmd) {
	m.target = r.Spec.ID
	m.targetName = r.Spec.Name
	m.targetLabel = sessionDisplayName(r, r.Spec.Name)
	m.err = nil
	m.message = ""
	m.groupCursor = 0
	m.input.SetWidth(max(4, min(68, m.width-6)-9))
	m.setInputValue("")
	m.mode = "group"
	return m, m.input.Focus()
}

// setInputValue resets the shared textinput before filling a dialog. SetValue
// keeps the previous cursor and horizontal offsets when the old position still
// fits the new value, which can hide the rest of a prefilled name.
func (m *model) setInputValue(value string) {
	m.input.SetValue("")
	m.input.SetValue(value)
	m.input.CursorEnd()
}

func (m model) updateGroup(msg tea.Msg) (tea.Model, tea.Cmd) {
	if key, ok := msg.(tea.KeyPressMsg); ok {
		k := key.String()
		if k == "ctrl+c" {
			return m.quit()
		}
		if m.busy {
			return m, nil
		}
		opts := m.visibleGroupOptions()
		switch k {
		case "esc":
			m.mode = ""
			m.input.Blur()
			return m, nil
		case "up", "shift+tab":
			if len(opts) > 0 {
				m.groupCursor = (min(max(0, m.groupCursor), len(opts)-1) + len(opts) - 1) % len(opts)
			}
			return m, nil
		case "down", "tab":
			if len(opts) > 0 {
				m.groupCursor = (min(max(0, m.groupCursor), len(opts)-1) + 1) % len(opts)
			}
			return m, nil
		case "ctrl+enter":
			return m, nil
		case "enter":
			if len(opts) == 0 {
				m.mode = ""
				m.input.Blur()
				return m, nil
			}
			opt := opts[min(max(0, m.groupCursor), len(opts)-1)]
			m.input.Blur()
			switch opt.kind {
			case "none":
				return m.moveTargetToGroup("")
			case "create":
				return m.moveTargetToGroup(opt.name)
			default:
				if opt.current {
					m.mode = ""
					return m, nil
				}
				return m.moveTargetToGroup(opt.name)
			}
		}
	}
	if m.busy {
		return m, nil
	}
	before := m.input.Value()
	var cmd tea.Cmd
	m.input, cmd = m.input.Update(msg)
	if m.input.Value() != before {
		m.groupCursor = 0
	}
	return m, cmd
}

func (m model) moveTargetToGroup(group string) (tea.Model, tea.Cmd) {
	sub := m.targetName
	if _, s, ok := splitSessionGroup(m.targetName); ok {
		sub = s
	}
	newName := sub
	if group != "" {
		newName = group + "/" + sub
		m.setCollapsed(task.ID(groupIDPrefix+group), false)
	}
	if newName == m.targetName {
		m.mode = ""
		m.input.Blur()
		return m, nil
	}
	return m.submitName("rename", newName)
}

func (m model) newSessionDefaults() (prefix, dir string) {
	e, ok := m.currentEntry()
	if !ok {
		return "", ""
	}
	switch e.kind {
	case entryGroup:
		prefix = e.label + "/"
		for _, r := range m.tasks {
			if !m.visibleRunning(r) {
				continue
			}
			if g, _, ok := splitSessionGroup(r.Spec.Name); ok && g == e.label {
				if d := sessionDir(r); d != "" {
					dir = d
					break
				}
			}
		}
	case entryTask:
		if g, _, ok := splitSessionGroup(e.record.Spec.Name); ok {
			prefix = g + "/"
		}
		dir = sessionDir(e.record)
	case entryTmuxSession, entryTmuxWindow:
		dir = sessionDir(e.record)
	}
	return prefix, dir
}

type syncExitWriter struct {
	w    io.Writer
	arm  *atomic.Bool
	held atomic.Bool
}

func (s *syncExitWriter) Write(p []byte) (int, error) {
	if s.arm != nil && s.arm.Load() && !s.held.Load() {
		if idx := bytes.Index(p, []byte("\x1b[?1049l")); idx >= 0 {
			s.held.Store(true)
			buf := make([]byte, 0, len(p)+len("\x1b[?2026h"))
			buf = append(buf, p[:idx]...)
			buf = append(buf, "\x1b[?2026h"...)
			buf = append(buf, p[idx:]...)
			_, err := s.w.Write(buf)
			if err != nil {
				return 0, err
			}
			return len(p), nil
		}
	}
	return s.w.Write(p)
}

type ttyFile interface {
	io.ReadWriteCloser
	Fd() uintptr
}

type syncExitFile struct {
	ttyFile
	sync *syncExitWriter
}

func (f *syncExitFile) Write(p []byte) (int, error) {
	return f.sync.Write(p)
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

type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

type lockedTTYFile struct {
	ttyFile
	locked *lockedWriter
}

func (f *lockedTTYFile) Write(p []byte) (int, error) {
	return f.locked.Write(p)
}

func Run(ctx context.Context, catalog Backend, input io.Reader, output io.Writer, notice error, options Options) (Selection, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if ctx.Err() != nil {
		return Selection{}, nil
	}
	var safeOut io.Writer = output
	if output != nil {
		lw := &lockedWriter{w: output}
		if fdFile, ok := output.(ttyFile); ok {
			safeOut = &lockedTTYFile{ttyFile: fdFile, locked: lw}
		} else {
			safeOut = lw
		}
	}
	if options.OnAlert == nil && safeOut != nil {
		options.OnAlert = func(name string) {
			if os.Getenv("TERM") == "dumb" {
				return
			}
			// Ring BEL and emit OSC 9 desktop notification for terminals that support it.
			_, _ = io.WriteString(safeOut, "\x1b]9;TaskDock · "+safe(name)+"\x1b\\\x07")
		}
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
	var armSync atomic.Bool
	var syncWrap *syncExitWriter
	progOut := safeOut
	if options.SyncOutput {
		m.armSyncExit = &armSync
		syncWrap = &syncExitWriter{w: safeOut, arm: &armSync}
		if fdFile, ok := safeOut.(ttyFile); ok {
			progOut = &syncExitFile{ttyFile: fdFile, sync: syncWrap}
		} else {
			progOut = syncWrap
		}
	}
	progOpts := []tea.ProgramOption{
		tea.WithContext(context.WithoutCancel(ctx)),
		tea.WithoutSignalHandler(),
		tea.WithInput(input),
		tea.WithOutput(progOut),
	}
	// Match ptyprocess's TrueColor advertisement for xterm-256color terminals so
	// embedded session and plugin previews do not downsample 24-bit RGB colors
	// into 256-color approximations while native attach passes RGB straight through.
	if cp := colorprofile.Detect(progOut, os.Environ()); cp == colorprofile.ANSI256 && os.Getenv("NO_COLOR") == "" {
		progOpts = append(progOpts, tea.WithColorProfile(colorprofile.TrueColor))
	}
	program := tea.NewProgram(m, progOpts...)
	// Restore the terminal title to TaskDock when entering/resuming the TUI, and
	// disable Alternate Scroll Mode (?1007) while the TUI alt-screen is active so
	// trackpad/wheel momentum after Ctrl+Q does not synthesize Up/Down arrow keys.
	_, _ = io.WriteString(safeOut, "\x1b]2;TaskDock\x07\x1b[?1007l")
	defer func() { _, _ = io.WriteString(safeOut, "\x1b[?1007h") }()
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
	if ok && final.previewCancel != nil {
		final.previewCancel()
	}
	if ok && final.selected.Kind != "" && options.PluginPool != nil {
		final.quitting = false
		final.stashOrStopPluginSession()
		final.saveKeptPluginsToPool()
	} else {
		if ok && final.pluginSession != nil {
			_ = final.pluginSession.Close()
		}
		if ok && final.pluginCancel != nil {
			final.pluginCancel()
		}
		if ok {
			final.closeAllKeptPlugins()
		}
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
	held := syncWrap != nil && syncWrap.held.Load()
	if errors.Is(err, tea.ErrInterrupted) ||
		(errors.Is(err, tea.ErrProgramKilled) && errors.Is(err, context.Canceled)) {
		return Selection{SyncHeld: held}, nil
	}
	if err != nil {
		return Selection{SyncHeld: held}, err
	}
	sel := final.selected
	sel.SyncHeld = held
	return sel, nil
}
