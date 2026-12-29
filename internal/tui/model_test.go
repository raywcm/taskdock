package tui

import (
	"context"
	"fmt"
	"image/color"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/raywcm/taskdock/internal/config"
	"github.com/raywcm/taskdock/internal/protocol"
	"github.com/raywcm/taskdock/internal/service"
	"github.com/raywcm/taskdock/internal/task"
)

type fakePluginSession struct {
	ch      chan protocol.PreviewMessage
	written [][]byte
	resizes [][2]int
	closed  bool
}

func (s *fakePluginSession) Frames() <-chan protocol.PreviewMessage { return s.ch }
func (s *fakePluginSession) Write(data []byte) error {
	s.written = append(s.written, append([]byte(nil), data...))
	return nil
}
func (s *fakePluginSession) Resize(cols, rows int) error {
	s.resizes = append(s.resizes, [2]int{cols, rows})
	return nil
}
func (s *fakePluginSession) Close() error {
	if !s.closed {
		s.closed = true
		close(s.ch)
	}
	return nil
}

type fakeBackend struct {
	settings         config.Settings
	records          []task.Record
	saved            bool
	deleted, stopped task.ID
	renamed          task.ID
	renamedName      string
	logData          []byte
	logged           task.ID
	loggedRaw        bool
	saveOrderCalls   int
	saveOrderErr     error
	savedOrder       []task.ID
	previewStreams   map[task.ID]chan protocol.PreviewMessage
	previewMu        sync.Mutex
	previewSubCalls  int
	previewLastRows  int
	previewCancelled int
	pluginSessions   map[string]*fakePluginSession
	pluginOpenCalls  int
	tmuxSessions     []service.TmuxSession
	tmuxErr          error
	tmuxRenamedFrom  string
	tmuxRenamedTo    string
	tmuxKilled       string
}

func (f *fakeBackend) ListTmuxSessions(context.Context) ([]service.TmuxSession, error) {
	if f.tmuxErr != nil {
		return nil, f.tmuxErr
	}
	return append([]service.TmuxSession(nil), f.tmuxSessions...), nil
}
func (f *fakeBackend) SubscribeTmuxPreview(ctx context.Context, name string, rows int) (<-chan protocol.PreviewMessage, error) {
	return f.SubscribePreview(ctx, task.Record{Spec: task.Spec{ID: task.ID(tmuxIDPrefix + name)}}, rows)
}
func (f *fakeBackend) RenameTmuxSession(_ context.Context, oldName, newName string) error {
	f.tmuxRenamedFrom = oldName
	f.tmuxRenamedTo = newName
	return nil
}
func (f *fakeBackend) KillTmuxSession(_ context.Context, name string) error {
	f.tmuxKilled = name
	return nil
}

func (f *fakeBackend) OpenPluginSession(ctx context.Context, plugin config.Plugin, cols, rows int, _ string, _ color.Color) (service.PluginSession, error) {
	f.pluginOpenCalls++
	if f.pluginSessions != nil {
		if sess, ok := f.pluginSessions[plugin.ID]; ok {
			return sess, nil
		}
	}
	sess := &fakePluginSession{ch: make(chan protocol.PreviewMessage, 4)}
	go func() {
		<-ctx.Done()
		_ = sess.Close()
	}()
	return sess, nil
}

func (f *fakeBackend) SubscribePreview(ctx context.Context, r task.Record, rows int) (<-chan protocol.PreviewMessage, error) {
	f.previewMu.Lock()
	f.previewSubCalls++
	f.previewLastRows = rows
	f.previewMu.Unlock()
	ch := make(chan protocol.PreviewMessage, 4)
	if f.previewStreams != nil {
		if src, ok := f.previewStreams[r.Spec.ID]; ok {
			go func() {
				defer close(ch)
				for {
					select {
					case <-ctx.Done():
						f.previewMu.Lock()
						f.previewCancelled++
						f.previewMu.Unlock()
						return
					case msg, ok := <-src:
						if !ok {
							return
						}
						ch <- msg
					}
				}
			}()
			return ch, nil
		}
	}
	go func() {
		defer close(ch)
		<-ctx.Done()
		f.previewMu.Lock()
		f.previewCancelled++
		f.previewMu.Unlock()
	}()
	return ch, nil
}

func (f *fakeBackend) SaveOrder(_ context.Context, ids []task.ID) error {
	f.saveOrderCalls++
	if f.saveOrderErr != nil {
		return f.saveOrderErr
	}
	f.savedOrder = append([]task.ID(nil), ids...)
	rank := make(map[task.ID]int, len(ids))
	for i, id := range ids {
		rank[id] = i
	}
	for i := 0; i < len(f.records); i++ {
		for j := i + 1; j < len(f.records); j++ {
			a, aok := rank[f.records[i].Spec.ID]
			b, bok := rank[f.records[j].Spec.ID]
			if (!aok && bok) || (aok && bok && b < a) {
				f.records[i], f.records[j] = f.records[j], f.records[i]
			}
		}
	}
	return nil
}

func (f *fakeBackend) Move(_ context.Context, id task.ID, direction int) error {
	for i, r := range f.records {
		if r.Spec.ID == id {
			next := i + direction
			if next >= 0 && next < len(f.records) {
				f.records[i], f.records[next] = f.records[next], f.records[i]
			}
			break
		}
	}
	return nil
}
func (f *fakeBackend) List(context.Context) ([]task.Record, error) { return f.records, nil }
func (f *fakeBackend) Settings() (config.Settings, error)          { return f.settings, nil }
func (f *fakeBackend) UpdateSettings(_ context.Context, edit config.SettingsEdit) (config.Settings, error) {
	settings, err := edit(f.settings)
	if err == nil {
		f.settings, f.saved = settings, true
	}
	return settings, err
}
func (f *fakeBackend) Resources(context.Context, []task.Record) map[task.ID]task.Resources {
	return nil
}
func (f *fakeBackend) Stop(_ context.Context, id string) error { f.stopped = task.ID(id); return nil }
func (f *fakeBackend) Rename(_ context.Context, id, name string) error {
	f.renamed = task.ID(id)
	f.renamedName = name
	for i := range f.records {
		if string(f.records[i].Spec.ID) == id {
			f.records[i].Spec.Name = name
		}
	}
	return nil
}
func (f *fakeBackend) Delete(_ context.Context, id string) error { f.deleted = task.ID(id); return nil }
func (f *fakeBackend) NameSuggestion(_ context.Context, name string, exclude task.ID) (string, error) {
	return service.SuggestedName(f.records, name, exclude), nil
}
func (f *fakeBackend) Logs(_ context.Context, id string, raw bool, _ int) ([]byte, error) {
	f.logged = task.ID(id)
	f.loggedRaw = raw
	if f.logData != nil {
		return f.logData, nil
	}
	return []byte("first\nlast\n"), nil
}
func record(t *testing.T, name string, state task.State) task.Record {
	t.Helper()
	id, _ := task.NewID()
	code := 0
	now := time.Now()
	runtime := &task.Runtime{SchemaVersion: 1, TaskID: id, State: state, UpdatedAt: now}
	if state == task.Exited {
		runtime.ExitCode = &code
	}
	return task.Record{Spec: task.Spec{SchemaVersion: 1, ID: id, Name: name, CreatedAt: now.Add(-time.Hour), Dir: "/tmp/project", Command: []string{"/bin/sh"}}, Runtime: runtime}
}
func readyModel(t *testing.T) model {
	f := &fakeBackend{settings: config.Defaults()}
	f.settings.Language = "en"
	f.records = []task.Record{record(t, "中文会话", task.Running), record(t, "other", task.Running), record(t, "completed", task.Exited)}
	m := newModel(context.Background(), f, nil, Options{Version: "0.2.0-test"})
	m.tasks = f.records
	m.ready = true
	return m
}
func press(m model, code rune) (model, tea.Cmd) {
	next, cmd := m.Update(tea.KeyPressMsg{Code: code})
	return next.(model), cmd
}
func runCmd(cmd tea.Cmd) tea.Msg {
	if cmd == nil {
		return nil
	}
	msg := cmd()
	if batch, ok := msg.(tea.BatchMsg); ok {
		var result tea.Msg
		for _, nested := range batch {
			if m := runCmd(nested); m != nil {
				if _, isStop := m.(stopFinished); isStop || result == nil {
					result = m
				}
			}
		}
		return result
	}
	return msg
}

func noAction(t *testing.T, cmd tea.Cmd) {
	t.Helper()
	if cmd == nil {
		return
	}
	switch msg := cmd().(type) {
	case tea.BatchMsg:
		for _, nested := range msg {
			noAction(t, nested)
		}
	case changed, stopFinished, saved, checkedName, tea.QuitMsg:
		t.Fatalf("confirmation scheduled an application action: %T", msg)
	}
}

func TestTabsKeepIndependentSelectionAndActionsUseFullIDs(t *testing.T) {
	m := readyModel(t)
	m, _ = press(m, tea.KeyDown)
	selected := m.tasks[1].Spec.ID
	m, _ = press(m, tea.KeyTab)
	if m.tab != m.settingsTab() {
		t.Fatal("Tab did not select settings tab")
	}
	next, _ := m.Update(tea.KeyPressMsg{Code: tea.KeyTab, Mod: tea.ModShift})
	m = next.(model)
	r, _ := m.current()
	if m.tab != tabRunning || r.Spec.ID != selected {
		t.Fatal("lost selection across tab switch")
	}
	m, cmd := press(m, tea.KeyEnter)
	if cmd == nil || m.selected.ID != selected || m.selected.State.Tab != "running" {
		t.Fatal("short display ID leaked into actual attach identity")
	}
}
func TestSelectedSingleLineAndColumnsFitCJKViewport(t *testing.T) {
	m := readyModel(t)
	for _, size := range [][2]int{{220, 40}, {100, 30}, {80, 24}, {44, 14}, {32, 12}, {20, 7}} {
		m.width, m.height = size[0], size[1]
		view := m.View().Content
		lines := strings.Split(view, "\n")
		if len(lines) > m.height {
			t.Fatalf("height overflow at %v: %d", size, len(lines))
		}
		for _, line := range lines {
			if ansi.StringWidth(line) > m.width {
				t.Fatalf("width overflow %v: %q", size, line)
			}
		}
		if size[0] == 220 {
			rule := strings.TrimSpace(ansi.Strip(lines[3]))
			if ansi.StringWidth(rule) != size[0] {
				t.Fatalf("ultrawide view did not span full width: got %d, want %d", ansi.StringWidth(rule), size[0])
			}
		}
		if strings.Contains(ansi.Strip(view), string(m.tasks[0].Spec.ID)) {
			t.Fatal("displayed full 32-character ID")
		}
	}
	m.width, m.height = 100, 30
	card := m.palette().card(m.rowText(m.tasks[0], m.columns(92), true), 96, true)
	if len(strings.Split(card, "\n")) != 1 {
		t.Fatalf("selected row wrapped: %q", ansi.Strip(card))
	}
	if !strings.HasPrefix(ansi.Strip(card), "› ") || ansi.StringWidth(card) != 96 {
		t.Fatalf("terminal selection lost arrow or horizontal width: %q", ansi.Strip(card))
	}
	if view := ansi.Strip(m.View().Content); !strings.Contains(view, "TaskDock") || strings.Contains(view, "v0.2.0-test") {
		t.Fatal("main header should show the brand and shortcuts without the version")
	}
}
func TestSettingsPreviewSaveAndCancel(t *testing.T) {
	m := readyModel(t)
	m, _ = press(m, ',')
	m, _ = press(m, tea.KeyLeft)
	if m.locale().Language != "zh-CN" {
		t.Fatal("language did not preview immediately")
	}
	if !strings.Contains(ansi.Strip(m.View().Content), "设置") {
		t.Fatal("settings not localized")
	}
	m, _ = press(m, tea.KeyEscape)
	if m.settings.Language != "en" || m.locale().Language != "en" {
		t.Fatal("cancel changed preferences")
	}
	m, _ = press(m, ',')
	m, _ = press(m, tea.KeyLeft)
	m, cmd := press(m, tea.KeyEnter)
	if cmd == nil {
		t.Fatal("save did not invoke persistence")
	}
	msg := cmd()
	next, _ := m.Update(msg)
	m = next.(model)
	f := m.catalog.(*fakeBackend)
	if !f.saved || f.settings.Language != "zh-CN" || m.mode != "settings" || m.tab != m.settingsTab() || m.settingsEditing {
		t.Fatal("settings were not saved/applied")
	}
}

func TestSettingsSaveReflectsAnotherFrontend(t *testing.T) {
	m := readyModel(t)
	m, _ = press(m, ',')
	m, _ = press(m, tea.KeyDown)
	m, _ = press(m, tea.KeyDown)
	m, _ = press(m, tea.KeyLeft) // ShowResources: true -> false
	backend := m.catalog.(*fakeBackend)
	backend.settings.Language = "fr"
	backend.settings.RefreshSeconds = 5
	m, cmd := press(m, tea.KeyEnter)
	next, _ := m.Update(cmd())
	m = next.(model)
	if m.settings.ShowResources || m.settings.RefreshSeconds != 5 || m.settings.Language != "fr" ||
		!m.draft.Equal(m.settings) || !backend.settings.Equal(m.settings) {
		t.Fatalf("stale draft overwrote another frontend: %+v", m.settings)
	}
}
func TestStopAndDeleteTabs(t *testing.T) {
	m := readyModel(t)
	m, _ = press(m, 'x')
	if m.mode == "delete" {
		t.Fatal("offered stopped-session deletion for active task")
	}
	m, _ = press(m, 's')
	m, cmd := press(m, 'y')
	if cmd == nil {
		t.Fatal("missing stop action")
	}
	runCmd(cmd)
	if m.catalog.(*fakeBackend).stopped != m.tasks[0].Spec.ID {
		t.Fatal("stopped the wrong task")
	}
}

func TestUnreachableRunningSessionCanBeStoppedWithConfirmation(t *testing.T) {
	m := readyModel(t)
	m.tasks[0].Health = "unreachable"
	id := m.tasks[0].Spec.ID
	for _, key := range []rune{tea.KeyDelete, 'x'} {
		got, cmd := press(m, key)
		noAction(t, cmd)
		if got.mode != "" || got.message != m.locale().Text("stop_before_delete") {
			t.Fatal("offered deletion for a running session")
		}
	}
	gotBS, cmdBS := press(m, tea.KeyBackspace)
	noAction(t, cmdBS)
	if gotBS.mode != "" || gotBS.message != "" {
		t.Fatalf("backspace must be a no-op in session list, got mode=%q msg=%q", gotBS.mode, gotBS.message)
	}
	m, cmd := press(m, 's')
	noAction(t, cmd)
	if m.mode != "stop" || m.target != id {
		t.Fatal("missing Stop confirmation for the unreachable session")
	}
	m, cmd = press(m, 'y')
	if cmd == nil {
		t.Fatal("confirmed Stop did not reach the backend")
	}
	runCmd(cmd)
	if m.catalog.(*fakeBackend).stopped != id {
		t.Fatal("stopped the wrong unreachable session")
	}
}

func TestStopRequiresExplicitConfirmation(t *testing.T) {
	for _, key := range []rune{tea.KeyEscape, tea.KeyEnter, 'n', 's', 'q'} {
		m := readyModel(t)
		m, cmd := press(m, 's')
		f := m.catalog.(*fakeBackend)
		noAction(t, cmd)
		if m.busy || m.mode != "stop" || f.stopped != "" {
			t.Fatal("stop must wait for confirmation")
		}
		m, cmd = press(m, key)
		noAction(t, cmd)
		if m.mode != "" || m.busy || f.stopped != "" || m.tab != tabRunning {
			t.Fatalf("key %v did not cancel safely", key)
		}
	}
	m := readyModel(t)
	m, _ = press(m, tea.KeyTab)
	m, cmd := press(m, 's')
	if cmd != nil || m.mode == "stop" {
		t.Fatal("offered stop outside running tab")
	}
}

func TestStopConfirmationKeepsOriginalTargetAcrossRefresh(t *testing.T) {
	m := readyModel(t)
	original := m.tasks[0]
	m, _ = press(m, 's')
	// A refresh can move the cursor to a different record while the prompt is open.
	next, _ := m.Update(loaded{tasks: []task.Record{m.tasks[1]}, generation: m.generation})
	m = next.(model)
	view := ansi.Strip(m.View().Content)
	if !strings.Contains(view, original.Spec.Name) || !strings.Contains(view, string(original.Spec.ID)[:8]) {
		t.Fatal("confirmation no longer identifies the original target")
	}
	m, cmd := press(m, 'y')
	if cmd == nil || m.busy || !m.isStopping(original.Spec.ID) || m.mode != "" {
		t.Fatal("confirmation did not schedule non-blocking per-task stop")
	}
	msg := runCmd(cmd)
	f := m.catalog.(*fakeBackend)
	if f.stopped != original.Spec.ID || f.deleted != "" {
		t.Fatal("confirmation stopped the wrong session or deleted its history")
	}
	next, _ = m.Update(msg)
	m = next.(model)
	if m.isStopping(original.Spec.ID) || m.busy {
		t.Fatal("stop did not finish")
	}
	m.cancelLoad()
}

func TestStopAllowsConcurrentOperationsOnOtherTasks(t *testing.T) {
	m := readyModel(t)
	first := m.tasks[0]
	second := m.tasks[1]
	m, _ = press(m, 's')
	m, cmd := press(m, 'y')
	if cmd == nil || !m.isStopping(first.Spec.ID) || m.busy {
		t.Fatal("expected first task stopping without global busy lock")
	}
	// Stopping task is optimistically hidden immediately; cursor lands on second task.
	if rows := m.rows(tabRunning); len(rows) != 1 || rows[0].Spec.ID != second.Spec.ID || m.cursors[0] != 0 {
		t.Fatalf("expected first task optimistically hidden and second selected, got rows=%d cur=%d", len(rows), m.cursors[0])
	}
	// A background refresh arriving while first is still stopping keeps it hidden.
	next, _ := m.Update(loaded{tasks: append([]task.Record(nil), m.tasks...), generation: m.generation})
	m = next.(model)
	if rows := m.rows(tabRunning); len(rows) != 1 || rows[0].Spec.ID != second.Spec.ID {
		t.Fatalf("refresh unexpectedly resurrected stopping task: %+v", rows)
	}
	// Other tasks remain immediately operable (attach or stop concurrently).
	m, _ = press(m, tea.KeyTab)
	if m.tab != m.settingsTab() {
		t.Fatal("could not switch tabs while stops are pending")
	}
	m, _ = press(m, tea.KeyTab)
	m, attachCmd := press(m, tea.KeyEnter)
	if attachCmd == nil || m.selected.Kind != "attach" || m.selected.ID != second.Spec.ID {
		t.Fatalf("could not attach to remaining task while stop was in flight: %+v", m.selected)
	}
	m.selected = Selection{}
	m.quitting = false
	m, _ = press(m, 's')
	if m.mode != "stop" || m.target != second.Spec.ID {
		t.Fatalf("could not operate on second task while first was stopping: mode=%q target=%s", m.mode, m.target)
	}
	m, cmd2 := press(m, 'y')
	if cmd2 == nil || !m.isStopping(second.Spec.ID) || len(m.rows(tabRunning)) != 0 {
		t.Fatal("could not confirm optimistic stop on second task concurrently")
	}
	// Completing first stop removes first from stopping set and keeps it hidden across stale loads.
	staleGen := m.generation
	next, _ = m.Update(stopFinished{id: first.Spec.ID})
	m = next.(model)
	if m.isStopping(first.Spec.ID) || !m.isStopping(second.Spec.ID) {
		t.Fatalf("unexpected stopping set after first completion: %+v", m.stopping)
	}
	next, _ = m.Update(loaded{tasks: append([]task.Record(nil), m.tasks...), generation: staleGen})
	m = next.(model)
	if len(m.rows(tabRunning)) != 0 {
		t.Fatalf("stale load after stopFinished resurrected stopped task")
	}
	// If second stop fails, it immediately reappears in the running list with the error.
	next, _ = m.Update(stopFinished{id: second.Spec.ID, err: fmt.Errorf("stop failed")})
	m = next.(model)
	if len(m.stopping) != 0 || m.err == nil {
		t.Fatalf("expected error and empty stopping set after second failure: err=%v stopping=%+v", m.err, m.stopping)
	}
	if rows := m.rows(tabRunning); len(rows) != 1 || rows[0].Spec.ID != second.Spec.ID {
		t.Fatalf("failed stop did not restore task to running list: %+v", rows)
	}
	m.cancelLoad()
}
func TestDurationFreezesAndOldBrokerFallback(t *testing.T) {
	m := readyModel(t)
	r := m.tasks[2]
	a := elapsed(r, time.Now())
	b := elapsed(r, time.Now().Add(24*time.Hour))
	if a != b {
		t.Fatal("history duration keeps increasing")
	}
	active := m.tasks[0]
	if elapsed(active, time.Now().Add(time.Minute)) <= elapsed(active, time.Now()) {
		t.Fatal("running elapsed time froze")
	}
}

func TestConventionalKeysAndLegacyAliases(t *testing.T) {
	for _, key := range []rune{tea.KeyF2, 'e'} {
		m := readyModel(t)
		m, _ = press(m, key)
		if m.mode != "rename" || m.target != m.tasks[0].Spec.ID {
			t.Fatalf("%v did not rename selected session", key)
		}
		m, _ = press(m, tea.KeyEscape)
		if m.mode != "" || m.selected.Kind != "" {
			t.Fatal("Esc did not cancel rename")
		}
	}
	for _, key := range []rune{tea.KeyDelete, 'x'} {
		m := readyModel(t)
		m, _ = press(m, key)
		if m.mode == "delete" {
			t.Fatal("delete offered for active session")
		}
	}
	for _, key := range []rune{tea.KeyF5, 'r'} {
		m := readyModel(t)
		m, cmd := press(m, key)
		if cmd == nil || !m.loading {
			t.Fatalf("%v did not refresh", key)
		}
		m.cancelLoad()
	}
	m := readyModel(t)
	m, _ = press(m, ',')
	if m.mode != "settings" {
		t.Fatal("comma did not open settings")
	}
}

func TestKeyboardHelpAndTabNavigation(t *testing.T) {
	for _, key := range []rune{tea.KeyF1, '?'} {
		m := readyModel(t)
		m, _ = press(m, key)
		if m.mode != "help" {
			t.Fatal("missing help page")
		}
		view := ansi.Strip(m.View().Content)
		for _, text := range []string{"Ctrl+Q", "F12", "Ctrl+B d", "Ctrl+B e", "F11", "F2", "F5", "Keyboard shortcuts"} {
			if !strings.Contains(view, text) {
				t.Fatalf("help missing %q", text)
			}
		}
		if strings.Contains(view, "Ctrl+D") || strings.Contains(view, "Ctrl+]") {
			t.Fatal("removed shortcuts must not appear in help")
		}
		m, _ = press(m, tea.KeyEscape)
		if m.mode != "" {
			t.Fatal("Esc did not close help")
		}
	}
	m := readyModel(t)
	m, _ = press(m, tea.KeyTab)
	if m.tab != 1 {
		t.Fatal("Tab did not switch labels")
	}
	next, _ := m.Update(tea.KeyPressMsg{Code: tea.KeyTab, Mod: tea.ModShift})
	m = next.(model)
	if m.tab != 0 {
		t.Fatal("Shift+Tab did not switch back")
	}
	m, cmd := press(m, tea.KeyEscape)
	if cmd != nil || m.quitting {
		t.Fatal("Esc must not quit the session list")
	}
	m, cmd = press(m, 'q')
	if cmd == nil || !m.quitting {
		t.Fatal("q did not quit list")
	}
}

func TestSettingsTabAndNavigationPreservesSelections(t *testing.T) {
	m := readyModel(t)
	m, _ = press(m, tea.KeyDown)
	selected := m.tasks[1].Spec.ID
	// Left/right on a flat session must not accidentally jump tabs.
	m, _ = press(m, tea.KeyRight)
	m, _ = press(m, tea.KeyLeft)
	if m.tab != tabRunning {
		t.Fatal("left/right on session list unexpectedly switched tabs")
	}
	m, _ = press(m, tea.KeyTab)
	if m.tab != m.settingsTab() || m.mode != "settings" || m.settingsEditing {
		t.Fatal("settings is not the second navigation tab")
	}
	if _, ok := m.current(); ok || len(m.rows(m.settingsTab())) != 0 || m.state().Selected != "" {
		t.Fatal("settings tab exposed a task action target")
	}
	view := ansi.Strip(m.View().Content)
	if !strings.Contains(view, "Sessions 2") || !strings.Contains(view, "Settings") {
		t.Fatal("settings lost the common tab strip", view)
	}
	// Left/right in Settings navigation mode must not leave Settings before entering edit mode.
	m, _ = press(m, tea.KeyLeft)
	m, _ = press(m, tea.KeyRight)
	if m.tab != m.settingsTab() {
		t.Fatal("left/right in settings navigation unexpectedly switched tabs")
	}
	m, _ = press(m, tea.KeyTab)
	r, _ := m.current()
	if m.tab != tabRunning || r.Spec.ID != selected {
		t.Fatal("tab cycle lost running selection")
	}
	next, _ := m.Update(tea.KeyPressMsg{Code: tea.KeyTab, Mod: tea.ModShift})
	m = next.(model)
	if m.tab != m.settingsTab() {
		t.Fatal("Shift+Tab did not wrap to settings")
	}
	next, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyTab, Mod: tea.ModShift})
	m = next.(model)
	if m.tab != tabRunning {
		t.Fatal("settings Shift+Tab did not return to sessions")
	}
}

func TestLeavingSettingsDiscardsPreviewAndHelpReturnsToSettings(t *testing.T) {
	m := readyModel(t)
	m, _ = press(m, tea.KeyTab)
	m, _ = press(m, tea.KeyEnter)
	m, _ = press(m, tea.KeyLeft)
	if m.locale().Language != "zh-CN" {
		t.Fatal("edit did not preview")
	}
	m, _ = press(m, tea.KeyTab)
	if m.tab != tabRunning || m.locale().Language != "en" || m.settingsEditing || m.catalog.(*fakeBackend).saved {
		t.Fatal("leaving settings persisted or retained unsaved preview")
	}
	m, _ = press(m, tea.KeyTab)
	m, _ = press(m, tea.KeyF1)
	m, _ = press(m, tea.KeyEscape)
	if m.tab != m.settingsTab() || m.mode != "settings" || m.settingsEditing {
		t.Fatal("help did not return to settings navigation")
	}
	m, _ = press(m, tea.KeyEscape)
	if m.tab != tabRunning {
		t.Fatal("settings Esc did not return to previous list")
	}
}

func TestRefreshOnSettingsDoesNotIndexTaskCursor(t *testing.T) {
	m := readyModel(t)
	m.initial = m.tasks[1].Spec.ID
	m, _ = press(m, tea.KeyTab)
	next, _ := m.Update(loaded{tasks: m.tasks, generation: m.generation})
	m = next.(model)
	if m.tab != m.settingsTab() || m.state().Tab != "settings" {
		t.Fatal("refresh left settings")
	}
	for _, size := range [][2]int{{80, 24}, {44, 14}, {32, 12}} {
		m.width, m.height = size[0], size[1]
		for _, line := range strings.Split(m.View().Content, "\n") {
			if ansi.StringWidth(line) > m.width {
				t.Fatal("settings tab overflow", size)
			}
		}
	}
}

func TestCompactListKeepsSelectionVisibleWhileScrolling(t *testing.T) {
	m := readyModel(t)
	m.tasks = nil
	for i := range 30 {
		m.tasks = append(m.tasks, record(t, fmt.Sprintf("session-%02d", i), task.Running))
	}
	for _, size := range [][2]int{{80, 24}, {44, 14}} {
		m.width, m.height = size[0], size[1]
		for _, index := range []int{0, 10, 29} {
			m.cursors[tabRunning] = index
			view := ansi.Strip(m.View().Content)
			if !strings.Contains(view, fmt.Sprintf("› ● session-%02d", index)) {
				t.Fatalf("selection disappeared at %v, item %d", size, index)
			}
			if len(strings.Split(view, "\n")) > m.height {
				t.Fatal("viewport height exceeded")
			}
		}
	}
}

func TestSingleLineHelpAndAllLanguages(t *testing.T) {
	for _, option := range config.Languages() {
		m := readyModel(t)
		m.settings.Language = option.Code
		m.width, m.height = 160, 24
		for _, width := range []int{22, 44, 76, 116, 156} {
			line := m.helpLine(width)
			if strings.Contains(line, "\n") || ansi.StringWidth(line) > width {
				t.Fatalf("%s help exceeded one line at %d", option.Code, width)
			}
		}
		full := ansi.Strip(m.helpLine(500))
		for _, key := range []string{"Tab", "↑↓", "Enter", "n", "Ctrl+F", "?", "q"} {
			if !strings.Contains(full, key) {
				t.Fatalf("%s help lost %s", option.Code, key)
			}
		}
		m, _ = press(m, ',')
		if !strings.Contains(ansi.Strip(m.View().Content), config.LanguageName(option.Code)) {
			t.Fatal("header/setting language name wrong", option.Code)
		}
		view := ansi.Strip(m.View().Content)
		if !strings.Contains(view, "v0.2.0-test") {
			t.Fatal("version missing from settings")
		}
		if strings.Contains(view, "RSS") || strings.Contains(view, "metrics_hint") || strings.Contains(view, "100%") {
			t.Fatal("technical metrics explanation still shown")
		}
		for _, width := range []int{32, 80, 160} {
			m.width = width
			for _, line := range strings.Split(m.View().Content, "\n") {
				if ansi.StringWidth(line) > width {
					t.Fatalf("%s setting overflow at %d", option.Code, width)
				}
			}
		}
	}
}

func TestConnectionChoicesAndTakeoverConfirmation(t *testing.T) {
	m := readyModel(t)
	original := m.tasks[0]
	m, cmd := press(m, 'c')
	if cmd != nil || m.mode != "connect" || m.connectChoice != 2 {
		t.Fatal("connection menu must default to shared control")
	}
	m, cmd = press(m, tea.KeyEnter)
	if cmd == nil || m.selected.Mode != "shared" || m.selected.ID != original.Spec.ID {
		t.Fatal("shared choice did not attach the selected full ID")
	}
	m = readyModel(t)
	m, _ = press(m, 'c')
	m, _ = press(m, tea.KeyUp)
	m, cmd = press(m, tea.KeyEnter)
	if cmd == nil || m.selected.Mode != "readonly" {
		t.Fatal("read-only connection choice missing")
	}
	for _, cancel := range []rune{tea.KeyEscape, tea.KeyEnter, 'n'} {
		m = readyModel(t)
		m, _ = press(m, 'c')
		m, _ = press(m, tea.KeyDown)
		m, cmd = press(m, tea.KeyEnter)
		noAction(t, cmd)
		if m.mode != "takeover" {
			t.Fatal("takeover skipped confirmation")
		}
		m, cmd = press(m, cancel)
		noAction(t, cmd)
		if m.selected.Kind != "" || m.mode != "" {
			t.Fatal("takeover cancellation had side effects")
		}
	}
	m = readyModel(t)
	original = m.tasks[0]
	m, _ = press(m, 'c')
	m, _ = press(m, tea.KeyDown)
	m, _ = press(m, tea.KeyEnter)
	next, _ := m.Update(loaded{tasks: []task.Record{m.tasks[1]}, generation: m.generation})
	m = next.(model)
	m, cmd = press(m, 'y')
	if cmd == nil || m.selected.Mode != "takeover" || m.selected.ID != original.Spec.ID {
		t.Fatal("takeover lost its target during refresh")
	}
}

func TestBusyConnectionOpensSafeLocalizedMenu(t *testing.T) {
	base := readyModel(t)
	spec := base.tasks[0].Spec
	m := newModel(context.Background(), base.catalog, fmt.Errorf("busy"), Options{Conflict: &spec})
	if m.mode != "connect" || m.target != spec.ID || m.connectChoice != 2 || m.err != nil {
		t.Fatal("busy connection did not open safe choices")
	}
	view := ansi.Strip(m.View().Content)
	for _, text := range []string{"Connection modes", "Take over", "Read only", "Shared control", spec.Name, string(spec.ID)[:8]} {
		if !strings.Contains(view, text) {
			t.Fatalf("connection menu missing %q", text)
		}
	}
	m, _ = press(m, tea.KeyEscape)
	if m.mode != "" || m.selected.Kind != "" {
		t.Fatal("Esc did not cancel connection choices")
	}
	m = readyModel(t)
	m, _ = press(m, tea.KeyTab)
	m, cmd := press(m, 'c')
	if cmd != nil || m.mode == "connect" {
		t.Fatal("offered connections outside running tab")
	}
}

func TestDuplicateNameAllowedDirectlyForNewAndRename(t *testing.T) {
	for _, kind := range []string{"new", "rename"} {
		m := readyModel(t)
		target := m.tasks[0].Spec.ID
		key := rune('n')
		if kind == "rename" {
			key = tea.KeyF2
		}
		m, _ = press(m, key)
		m.input.SetValue("other")
		m, cmd := press(m, tea.KeyEnter)
		if cmd == nil {
			t.Fatalf("%s did not submit duplicate name directly", kind)
		}
		if m.mode == "name-conflict" {
			t.Fatalf("%s unexpectedly blocked on name-conflict", kind)
		}
		if kind == "new" {
			if m.selected.Kind != "new" || m.selected.Name != "other" {
				t.Fatalf("new did not submit duplicate name directly: %+v", m.selected)
			}
		} else {
			cmd()
			f := m.catalog.(*fakeBackend)
			if f.renamed != target || f.renamedName != "other" {
				t.Fatalf("rename did not submit duplicate name directly: target=%s name=%q", f.renamed, f.renamedName)
			}
		}
	}
}
func TestConfirmationButtonsDefaultCancelAndCanSelectAction(t *testing.T) {
	m := readyModel(t)
	m, _ = press(m, 's')
	if m.confirmChoice != 0 {
		t.Fatal("destructive action selected by default")
	}
	m, _ = press(m, tea.KeyRight)
	if m.confirmChoice != 1 || m.mode != "stop" {
		t.Fatal("arrow did not select the action button")
	}
	m, cmd := press(m, tea.KeyEnter)
	if cmd == nil {
		t.Fatal("Enter did not activate the selected button")
	}
	runCmd(cmd)
	if m.catalog.(*fakeBackend).stopped != m.tasks[0].Spec.ID {
		t.Fatal("confirmed the wrong session")
	}
	for _, size := range [][2]int{{100, 30}, {80, 24}, {44, 14}, {26, 9}} {
		m = readyModel(t)
		m.width, m.height = size[0], size[1]
		m, _ = press(m, 's')
		lines := strings.Split(m.View().Content, "\n")
		if len(lines) > m.height {
			t.Fatalf("dialog height overflow: %v", size)
		}
		for _, line := range lines {
			if ansi.StringWidth(line) > m.width {
				t.Fatalf("dialog width overflow: %v", size)
			}
		}
	}
}

func TestEmptyNameInputFitsInsideDialogWithoutWrapping(t *testing.T) {
	m := readyModel(t)
	next, _ := m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	m = next.(model)
	m, _ = press(m, 'n')
	if view := ansi.Strip(m.View().Content); strings.Contains(view, "…") {
		t.Fatalf("empty input wrapped or was truncated inside its dialog: %s", view)
	}
}
func TestContextHintsStayInTitleRow(t *testing.T) {
	for _, language := range config.LanguageCodes() {
		for _, width := range []int{44, 80, 160} {
			for _, mode := range []string{"", "help", "search", "connect", "settings"} {
				m := readyModel(t)
				m.settings.Language = language
				m.width = width
				m.mode = mode
				key := "Esc"
				switch mode {
				case "":
					key = "Enter"
				case "settings":
					m.tab = m.settingsTab()
					m.draft = m.settings
				}
				first := strings.Split(ansi.Strip(m.View().Content), "\n")[0]
				if !strings.Contains(first, "TaskDock") || !strings.Contains(first, key) || ansi.StringWidth(first) > width {
					t.Fatalf("%s width %d mode %s lost title hint: %q", language, width, mode, first)
				}
			}
		}
	}
}

func TestShiftMoveUpdatesImmediatelyCoalescesAndSurvivesStaleLoad(t *testing.T) {
	f := &fakeBackend{settings: config.Defaults()}
	f.settings.Language = "en"
	r0 := record(t, "alpha", task.Running)
	r1 := record(t, "beta", task.Running)
	r2 := record(t, "gamma", task.Running)
	rDone := record(t, "done", task.Exited)
	f.records = []task.Record{r0, r1, r2, rDone}
	m := newModel(context.Background(), f, nil, Options{Version: "0.2.0-test"})
	m.tasks = append([]task.Record(nil), f.records...)
	m.ready = true

	// Boundary move is a pure no-op.
	next, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyUp, Mod: tea.ModShift})
	m = next.(model)
	if cmd != nil || m.moveInFlight {
		t.Fatal("Shift+Up at top row should be a no-op")
	}

	// First Shift+Down updates UI immediately without setting m.busy, and starts one save.
	next, cmd1 := m.Update(tea.KeyPressMsg{Code: tea.KeyDown, Mod: tea.ModShift})
	m = next.(model)
	if cmd1 == nil || m.busy || !m.moveInFlight || m.cursors[0] != 1 || m.rows(tabRunning)[1].Spec.ID != r0.Spec.ID {
		t.Fatalf("first Shift+Down did not optimistically reorder: busy=%v inFlight=%v cur=%d", m.busy, m.moveInFlight, m.cursors[0])
	}

	// Second Shift+Down while first save is still in flight moves again immediately and coalesces.
	next, cmd2 := m.Update(tea.KeyPressMsg{Code: tea.KeyDown, Mod: tea.ModShift})
	m = next.(model)
	if cmd2 != nil || !m.orderDirty || m.cursors[0] != 2 || m.rows(tabRunning)[2].Spec.ID != r0.Spec.ID {
		t.Fatalf("second Shift+Down did not coalesce cleanly: cmd2=%v dirty=%v cur=%d", cmd2 != nil, m.orderDirty, m.cursors[0])
	}

	// A stale background loaded{} with old order must NOT snap the list back.
	stale := []task.Record{r0, r1, r2, rDone}
	next, _ = m.Update(loaded{tasks: stale, generation: m.generation, orderGen: 0})
	m = next.(model)
	if m.rows(tabRunning)[0].Spec.ID != r1.Spec.ID || m.rows(tabRunning)[1].Spec.ID != r2.Spec.ID || m.rows(tabRunning)[2].Spec.ID != r0.Spec.ID || m.cursors[0] != 2 {
		t.Fatalf("stale load reverted optimistic reorder: cur=%d", m.cursors[0])
	}

	// Completing first save dispatches one coalesced final save with the latest order.
	next, cmdFinal := m.Update(cmd1())
	m = next.(model)
	if cmdFinal == nil || m.orderDirty {
		t.Fatal("expected one coalesced follow-up SaveOrder")
	}
	next, cmdNone := m.Update(cmdFinal())
	m = next.(model)
	if cmdNone != nil || m.moveInFlight {
		t.Fatal("expected idle state after coalesced SaveOrder")
	}
	if f.saveOrderCalls != 2 || f.savedOrder[0] != r1.Spec.ID || f.savedOrder[1] != r2.Spec.ID || f.savedOrder[2] != r0.Spec.ID {
		t.Fatalf("unexpected persisted order: calls=%d order=%v", f.saveOrderCalls, f.savedOrder)
	}
	current, ok := m.current()
	if !ok || current.Spec.ID != r0.Spec.ID || m.cursors[0] != 2 {
		t.Fatal("moved selection lost its ID")
	}
}

func TestShiftMoveSaveErrorReloadsAuthoritativeOrder(t *testing.T) {
	m := readyModel(t)
	f := m.catalog.(*fakeBackend)
	f.saveOrderErr = fmt.Errorf("cannot update order.json")
	next, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyDown, Mod: tea.ModShift})
	m = next.(model)
	next, reloadCmd := m.Update(cmd())
	m = next.(model)
	if m.err == nil || reloadCmd == nil || m.moveInFlight {
		t.Fatalf("expected error + reload on SaveOrder failure: err=%v reload=%v inFlight=%v", m.err, reloadCmd != nil, m.moveInFlight)
	}
}

func TestDialogTitleHintsMatchTheDialogKeys(t *testing.T) {
	for _, code := range config.LanguageCodes() {
		m := readyModel(t)
		m.settings.Language = code
		for _, mode := range []string{"new", "rename", "stop", "delete", "takeover", "name-conflict"} {
			m.mode = mode
			expected := m.locale().Text("confirm_hint")
			if mode == "new" || mode == "rename" {
				expected = m.locale().Text("edit_hint")
			}
			if got := ansi.Strip(m.helpLine(300)); got != expected {
				t.Fatalf("%s %s: %q, expected %q", code, mode, got, expected)
			}
		}
	}
}

func TestAutomaticColorModeMatchesExplicitModeInEachTheme(t *testing.T) {
	for _, theme := range config.Themes() {
		for _, tc := range []struct {
			background     color.Color
			mode, opposite string
		}{{color.White, "light", "dark"}, {color.Black, "dark", "light"}} {
			m := readyModel(t)
			m.settings.Theme = theme
			m.settings.ColorMode = "auto"
			next, _ := m.Update(tea.BackgroundColorMsg{Color: tc.background})
			m = next.(model)
			if m.palette().colorMode != tc.mode {
				t.Fatalf("%s: wrong automatic color mode for %s", theme, tc.mode)
			}
			manual := m
			manual.settings.ColorMode = tc.mode
			if m.View().Content != manual.View().Content {
				t.Fatalf("%s: automatic and manual %s render differently", theme, tc.mode)
			}
			manual.settings.ColorMode = tc.opposite
			if m.palette().accent.GetForeground() != ansi.Blue || manual.palette().accent.GetForeground() != ansi.Blue {
				t.Fatalf("%s: expected unified blue accent across modes", theme)
			}
		}
	}
}

func TestRefreshClearsTransientCatalogErrorOnly(t *testing.T) {
	m := readyModel(t)
	m.err = fmt.Errorf("rename failed")
	n, _ := m.Update(loaded{err: fmt.Errorf("catalog unavailable"), generation: m.generation})
	m = n.(model)
	if got := m.status(100); !strings.Contains(got, "catalog unavailable") {
		t.Fatal(got)
	}
	n, _ = m.Update(loaded{tasks: m.tasks, generation: m.generation})
	m = n.(model)
	if got := m.status(100); !strings.Contains(got, "rename failed") || strings.Contains(got, "catalog unavailable") {
		t.Fatalf("wrong status after recovery: %s", got)
	}
}

func TestCachedStateAllowsImmediateNavigationBeforeLoad(t *testing.T) {
	prev := readyModel(t)
	prev.width, prev.height = 120, 40
	prev.background = color.Black
	f := prev.catalog.(*fakeBackend)
	firstID := prev.tasks[0].Spec.ID
	secondID := prev.tasks[1].Spec.ID

	// Returning from detach carries the cached task list, terminal size, and background.
	state := prev.state()
	if state.Selected != firstID || len(state.Tasks) != len(prev.tasks) || state.Width != 120 || state.Height != 40 || state.Background != color.Black {
		t.Fatalf("unexpected saved state: %+v", state)
	}

	m := newModel(context.Background(), f, nil, Options{Version: "0.2.0-test", State: state})
	if !m.ready || m.cursors[tabRunning] != 0 || m.width != 120 || m.height != 40 || m.background != color.Black {
		t.Fatalf("model did not restore cached state immediately: ready=%v cursor=%d size=%dx%d bg=%v", m.ready, m.cursors[tabRunning], m.width, m.height, m.background)
	}
	// Cached background avoids re-querying OSC 11 (Init only returns tick + previewInit).
	if batch, ok := m.Init()().(tea.BatchMsg); ok {
		if len(batch) > 2 {
			t.Fatalf("unexpected Init cmds with cached background: %d", len(batch))
		}
		for _, c := range batch {
			if _, isTick := c().(tick); !isTick {
				if _, isPreview := c().(previewInit); !isPreview {
					t.Fatalf("unexpected non-tick/non-preview Init msg: %T", c())
				}
			}
		}
	}

	// Move down immediately before the async refresh finishes.
	next, _ := m.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	m = next.(model)
	cur, ok := m.current()
	if !ok || cur.Spec.ID != secondID {
		t.Fatalf("expected cursor on second session before load, got %v (ok=%v)", cur.Spec.ID, ok)
	}

	// Async refresh arrives afterwards: cursor must stay on the user's new selection.
	next, _ = m.Update(loaded{tasks: f.records, generation: m.generation})
	m = next.(model)
	cur, ok = m.current()
	if !ok || cur.Spec.ID != secondID {
		t.Fatalf("loaded snapped cursor back: got %v, want %v", cur.Spec.ID, secondID)
	}
}

func TestPendingInputSwitchesSessionImmediately(t *testing.T) {
	prev := readyModel(t)
	f := prev.catalog.(*fakeBackend)
	secondID := prev.tasks[1].Spec.ID
	state := prev.state()

	for _, raw := range [][]byte{
		[]byte("\x1b[B\r"),              // CSI Down + Enter
		[]byte("\x1b[113;5:3u\x1bOB\r"), // Kitty Ctrl+Q release + SS3 Down + Enter
	} {
		sel, err := Run(context.Background(), f, strings.NewReader(""), &strings.Builder{}, nil, Options{
			Version:      "0.2.0-test",
			State:        state,
			PendingInput: raw,
		})
		if err != nil {
			t.Fatalf("Run(%q) failed: %v", raw, err)
		}
		if sel.Kind != "attach" || sel.ID != secondID || sel.State.Selected != secondID {
			t.Fatalf("Run(%q) selected %+v, want attach %v", raw, sel, secondID)
		}
	}
}

func TestPendingInputDownMovesCursorBeforeLiveInput(t *testing.T) {
	prev := readyModel(t)
	f := prev.catalog.(*fakeBackend)
	secondID := prev.tasks[1].Spec.ID
	m := newModel(context.Background(), f, nil, Options{Version: "0.2.0-test", State: prev.state()})
	cmds := m.applyPendingInput([]byte("\x1b[B"))
	if m.quitting || len(cmds) != 0 {
		t.Fatalf("unexpected quit/cmds after Down: quitting=%v cmds=%d", m.quitting, len(cmds))
	}
	cur, ok := m.current()
	if !ok || cur.Spec.ID != secondID {
		t.Fatalf("cursor did not move to second session: got %v (ok=%v)", cur.Spec.ID, ok)
	}
}

func TestSessionsDefaultGoldenRatioPreviewAndAutoHide(t *testing.T) {
	m := readyModel(t)
	f := m.catalog.(*fakeBackend)
	firstID := m.tasks[0].Spec.ID
	stream := make(chan protocol.PreviewMessage, 2)
	f.previewStreams = map[task.ID]chan protocol.PreviewMessage{firstID: stream}

	// Verify golden-ratio split, zero outer padding, and auto-hide on small windows.
	for _, size := range [][2]int{{120, 40}, {100, 30}, {80, 24}, {70, 24}, {44, 14}, {26, 9}} {
		m.width, m.height = size[0], size[1]
		listH, previewH := m.browseHeights()
		if size[1] >= 24 {
			avail := size[1] - 5
			ratio := float64(previewH+1) / float64(avail)
			if ratio < 0.58 || ratio > 0.66 || listH < 3 || !m.previewVisible() {
				t.Fatalf("size %v ratio %.3f (list=%d preview=%d)", size, ratio, listH, previewH)
			}
		} else if m.previewVisible() {
			t.Fatalf("short window %v should auto-hide preview", size)
		}
		if size[0] < 78 || size[1] < 18 {
			if m.showResourcesNow() {
				t.Fatalf("small window %v should auto-hide CPU/memory", size)
			}
		} else if !m.showResourcesNow() {
			t.Fatalf("window %v should show CPU/memory", size)
		}
		m.previewLines[firstID] = []string{"\x1b[32m中文预览内容很长很长很长很长很长很长很长\x1b[0m", "second-line"}
		view := m.View().Content
		lines := strings.Split(view, "\n")
		if len(lines) > m.height {
			t.Fatalf("height overflow at %v: %d", size, len(lines))
		}
		for _, line := range lines {
			if ansi.StringWidth(line) > m.width {
				t.Fatalf("width overflow at %v: %q", size, line)
			}
		}
	}

	// Sessions tab starts live preview immediately, divider shows ONLY session name, full-width lines don't clip.
	m = readyModel(t)
	f = m.catalog.(*fakeBackend)
	firstID = m.tasks[0].Spec.ID
	stream = make(chan protocol.PreviewMessage, 2)
	f.previewStreams = map[task.ID]chan protocol.PreviewMessage{firstID: stream}
	m.width, m.height = 100, 40

	next, startCmd := m.Update(previewInit{})
	m = next.(model)
	if startCmd == nil {
		t.Fatal("expected immediate preview subscription on Sessions tab")
	}
	started := runCmd(startCmd)
	next, waitCmd := m.Update(started)
	m = next.(model)
	if waitCmd == nil {
		t.Fatal("expected wait cmd after preview stream started")
	}

	fullWidthBorder := "┌" + strings.Repeat("─", 98) + "┐"
	stream <- protocol.PreviewMessage{Lines: []string{"LIVE-LINE-1", "LIVE-LINE-2", fullWidthBorder}, Cols: 100, Rows: 40}
	next, waitCmd2 := m.Update(runCmd(waitCmd))
	m = next.(model)
	if waitCmd2 == nil {
		t.Fatal("expected continued subscription after receiving preview frame")
	}
	view := ansi.Strip(m.View().Content)
	if !strings.Contains(view, "LIVE-LINE-1") || !strings.Contains(view, fullWidthBorder) {
		t.Fatalf("sessions preview missing full-width live content:\n%s", view)
	}
	if !strings.Contains(view, " ● 中文会话 ") || strings.Contains(view, "read-only") || strings.Contains(view, "100×40") {
		t.Fatalf("preview divider should show session icon, name and metadata:\n%s", view)
	}

	// Disabling ShowPreview hides preview and stops stream.
	m.settings.ShowPreview = false
	next, _ = m.Update(tick(time.Now()))
	m = next.(model)
	if m.previewVisible() || m.previewCancel != nil {
		t.Fatal("disabling ShowPreview did not hide/stop preview")
	}
}

func TestPluginTabInPlaceControlAndSettingsToggle(t *testing.T) {
	f := &fakeBackend{settings: config.Defaults()}
	f.settings.Language = "zh-CN"
	sess := &fakePluginSession{ch: make(chan protocol.PreviewMessage, 4)}
	f.pluginSessions = map[string]*fakePluginSession{"metra": sess}
	plugins := []config.Plugin{{
		ID:      "metra",
		Title:   "Monitor",
		Titles:  map[string]string{"zh-CN": "性能", "en": "Monitor"},
		Command: []string{"metra"},
		Order:   10,
	}}
	m := newModel(context.Background(), f, nil, Options{Version: "0.2.0-test", Plugins: plugins})
	m.width, m.height = 100, 30
	if m.tabTotal() != 3 || m.settingsTab() != 2 {
		t.Fatalf("unexpected tab count with 1 plugin: total=%d settings=%d", m.tabTotal(), m.settingsTab())
	}
	if !strings.Contains(ansi.Strip(m.tabs(100)), "性能") {
		t.Fatalf("localized plugin title missing from tab bar: %q", ansi.Strip(m.tabs(100)))
	}

	// Sessions -> Plugin (metra) uses Tab; left/right on preview tab must not jump away.
	m, _ = press(m, tea.KeyRight)
	if m.tab != tabRunning {
		t.Fatalf("right arrow unexpectedly left Sessions tab: tab=%d", m.tab)
	}
	m, cmd := press(m, tea.KeyTab)
	if _, ok := m.currentPlugin(); !ok || cmd == nil {
		t.Fatalf("did not enter plugin tab and open session: tab=%d cmd=%v", m.tab, cmd != nil)
	}
	pluginTab := m.tab
	m, _ = press(m, tea.KeyLeft)
	m, _ = press(m, tea.KeyRight)
	if m.tab != pluginTab {
		t.Fatalf("left/right on unfocused plugin tab unexpectedly left plugin tab: tab=%d want=%d", m.tab, pluginTab)
	}
	next, waitCmd := m.Update(runCmd(cmd))
	m = next.(model)
	if waitCmd == nil || m.pluginSession == nil {
		t.Fatal("expected active plugin session and wait cmd")
	}
	fullBorder := "┌" + strings.Repeat("─", 98) + "┐"
	sess.ch <- protocol.PreviewMessage{Lines: []string{fullBorder, "CPU 42%  MEM 8.1 GiB"}, Cols: 100, Rows: 25}
	next, _ = m.Update(runCmd(waitCmd))
	m = next.(model)
	view := ansi.Strip(m.View().Content)
	if !strings.Contains(view, fullBorder) || !strings.Contains(view, "CPU 42%") {
		t.Fatalf("plugin tab did not render full-width live frame:\n%s", view)
	}

	// Enter focuses in-place control without quitting TUI.
	m, enterCmd := press(m, tea.KeyEnter)
	if enterCmd != nil || !m.pluginFocused || m.quitting {
		t.Fatalf("Enter should focus plugin in-place: focused=%v quitting=%v", m.pluginFocused, m.quitting)
	}
	// Keys are forwarded directly into the plugin session.
	m, k1 := press(m, tea.KeyDown)
	runCmd(k1)
	m, k2 := press(m, 'r')
	runCmd(k2)
	if len(sess.written) != 2 || string(sess.written[0]) != "\x1b[B" || string(sess.written[1]) != "r" {
		t.Fatalf("plugin did not receive forwarded keys: %q", sess.written)
	}
	// Resizing while on plugin tab resizes in-place without reopening.
	next, resizeCmd := m.Update(tea.WindowSizeMsg{Width: 120, Height: 35})
	m = next.(model)
	runCmd(resizeCmd)
	if f.pluginOpenCalls != 1 || len(sess.resizes) != 1 || sess.resizes[0] != [2]int{120, 31} {
		t.Fatalf("expected in-place resize without reopening: opens=%d resizes=%v", f.pluginOpenCalls, sess.resizes)
	}
	// Esc exits plugin control mode cleanly.
	m, _ = press(m, tea.KeyEscape)
	if m.pluginFocused {
		t.Fatal("Esc did not exit plugin control mode")
	}

	// Open Settings and disable the plugin: tab immediately disappears from the tab bar.
	m, _ = press(m, ',')
	if !sess.closed {
		t.Fatal("leaving plugin tab did not close plugin session")
	}
	for range baseSettingsCount {
		m, _ = press(m, tea.KeyDown)
	}
	m, _ = press(m, tea.KeyRight) // toggle metra off
	if m.draft.PluginEnabled("metra") || strings.Contains(ansi.Strip(m.tabs(120)), "性能") || m.tab != m.settingsTab() {
		t.Fatalf("disabling plugin did not hide its tab: enabled=%v tab=%d settings=%d tabs=%q", m.draft.PluginEnabled("metra"), m.tab, m.settingsTab(), ansi.Strip(m.tabs(120)))
	}
}

func TestPreviewScrollUpDownAndResetOnSwitch(t *testing.T) {
	m := readyModel(t)
	m.width, m.height = 100, 26
	lines := make([]string, 60)
	for i := range lines {
		lines[i] = fmt.Sprintf("preview-line-%02d", i+1)
	}
	id := m.tasks[0].Spec.ID
	m.previewLines[id] = lines

	// Default shows the bottom lines and minimal divider without offset.
	view := ansi.Strip(m.View().Content)
	if !strings.Contains(view, "preview-line-60") || strings.Contains(view, "· ↑") {
		t.Fatalf("initial preview should pin to bottom without offset:\n%s", view)
	}
	// '[' scrolls up by half a preview page and displays ↑N on the divider.
	m, _ = press(m, '[')
	if m.previewOffset <= 0 {
		t.Fatalf("expected positive previewOffset after '[', got %d", m.previewOffset)
	}
	scrolled := ansi.Strip(m.View().Content)
	if !strings.Contains(scrolled, fmt.Sprintf("↑%d", m.previewOffset)) || strings.Contains(scrolled, "preview-line-60") {
		t.Fatalf("scrolled preview missing offset indicator or still pinned to bottom:\n%s", scrolled)
	}
	// ']' scrolls back down to bottom.
	m, _ = press(m, ']')
	if m.previewOffset != 0 {
		t.Fatalf("expected previewOffset 0 after ']', got %d", m.previewOffset)
	}
	// Mouse wheel scrolls the preview pane up/down without moving the session cursor.
	next, _ := m.Update(tea.MouseWheelMsg{X: 10, Y: 10, Button: tea.MouseWheelUp})
	m = next.(model)
	if m.previewOffset != 3 || m.cursors[tabRunning] != 0 {
		t.Fatalf("mouse wheel up should scroll preview without moving cursor: offset=%d cursor=%d", m.previewOffset, m.cursors[tabRunning])
	}
	next, _ = m.Update(tea.MouseWheelMsg{X: 10, Y: 10, Button: tea.MouseWheelDown})
	m = next.(model)
	if m.previewOffset != 0 || m.cursors[tabRunning] != 0 {
		t.Fatalf("mouse wheel down should scroll preview back down: offset=%d cursor=%d", m.previewOffset, m.cursors[tabRunning])
	}

	// Scrolling up then switching session resets previewOffset to 0.
	m, _ = press(m, '[')
	if m.previewOffset == 0 {
		t.Fatal("expected previewOffset > 0 before switching")
	}
	m, _ = press(m, tea.KeyDown)
	if m.previewOffset != 0 {
		t.Fatalf("switching session did not reset previewOffset: got %d", m.previewOffset)
	}
}

func TestWideColumnsActivityAndAlertBadge(t *testing.T) {
	m := readyModel(t)
	now := m.now
	recent := now.Add(-1 * time.Second)
	alert := now.Add(-2 * time.Second)
	m.tasks[0].Runtime.LastOutputAt = &recent
	m.tasks[0].Resources = &task.Resources{ForegroundCommand: "python3", MemoryBytes: 12 << 20, CPUAvailable: true, CPUPercent: 1.5}
	m.tasks[1].Runtime.AlertAt = &alert
	m.tasks[1].Spec.Dir = "/tmp/project-alpha"

	// 80x24 keeps the 5 core columns, showing braille spinner for active output and ★ for alert.
	m.width, m.height = 80, 24
	narrow := ansi.Strip(m.View().Content)
	if strings.Contains(narrow, "Status") || strings.Contains(narrow, "Command") {
		t.Fatalf("narrow 80x24 view should not add wide columns:\n%s", narrow)
	}
	if !strings.Contains(narrow, "⠋ "+m.tasks[0].Spec.Name) || !strings.Contains(narrow, "★ "+m.tasks[1].Spec.Name) {
		t.Fatalf("expected braille spinner and alert star icons on narrow screen:\n%s", narrow)
	}

	// Advancing spinnerTick rotates the braille icon while active, and ignores stale generations.
	m.spinnerActive = true
	m.spinGen = 1
	next, staleCmd := m.Update(spinnerTick{gen: 0})
	m = next.(model)
	if staleCmd != nil || m.spinFrame != 0 {
		t.Fatalf("stale spinnerTick generation should be ignored: frame=%d", m.spinFrame)
	}
	next, spinCmd := m.Update(spinnerTick{gen: 1})
	m = next.(model)
	if spinCmd == nil || m.spinFrame != 1 || !strings.Contains(ansi.Strip(m.View().Content), "⠙ "+m.tasks[0].Spec.Name) {
		t.Fatalf("spinner did not advance to next braille frame: frame=%d", m.spinFrame)
	}

	// Activity is purely output-driven: high CPU without recent output stays idle (●),
	// while recent output keeps the spinner active (⠙).
	m.tasks[0].Runtime.LastOutputAt = nil
	m.tasks[0].Resources.CurrentDir = "/tmp/after-cd"
	m.tasks[0].Resources.CPUPercent = 25.0
	m.width, m.height = 140, 24
	if got := m.sessionActivity(m.tasks[0]); got != "idle" {
		t.Fatalf("expected high CPU without recent output to be idle, got %q", got)
	}
	m.tasks[0].Runtime.LastOutputAt = &recent
	wide := ansi.Strip(m.View().Content)
	if strings.Contains(wide, "Status") || strings.Contains(wide, "Active") || strings.Contains(wide, "Alert") {
		t.Fatalf("wide view should use prefix icon instead of Status column:\n%s", wide)
	}
	for _, want := range []string{"Command", "Dir", "python3", "/tmp/after-cd", "/tmp/project-alpha", "★", "⠙ " + m.tasks[0].Spec.Name} {
		if !strings.Contains(wide, want) {
			t.Fatalf("wide 140x24 view missing %q:\n%s", want, wide)
		}
	}
}

func TestTmuxSessionsUnifiedInListPreviewRenameStopAndAttach(t *testing.T) {
	f := &fakeBackend{
		records:  readyModel(t).tasks,
		settings: config.Defaults(),
		tmuxSessions: []service.TmuxSession{{
			ID:        "$0",
			Name:      "legacy-dev",
			CreatedAt: time.Now().Add(-10 * time.Minute),
			Windows:   2,
			Command:   "vim",
			Dir:       "/tmp/legacy",
		}},
		previewStreams: map[task.ID]chan protocol.PreviewMessage{
			"tmux:legacy-dev": make(chan protocol.PreviewMessage, 2),
		},
	}
	m := newModel(context.Background(), f, nil, Options{Version: "0.2.0-test", IncludeTmux: true})
	m.width, m.height = 140, 26
	next, _ := m.Update(m.startLoad()())
	m = next.(model)

	rows := m.rows(tabRunning)
	if len(rows) != 3 || !isTmuxRecord(rows[2]) || rows[2].Spec.Name != "legacy-dev" {
		t.Fatalf("expected tmux session appended to Sessions list, got %+v", rows)
	}
	view := ansi.Strip(m.View().Content)
	if !strings.Contains(view, "◇ legacy-dev") || !strings.Contains(view, "tmux") || !strings.Contains(view, "vim") {
		t.Fatalf("tmux session row missing expected icon/tag/command:\n%s", view)
	}

	// Select tmux session and press Enter -> native attach-tmux handoff.
	m, _ = press(m, tea.KeyDown)
	m, _ = press(m, tea.KeyDown)
	m, _ = press(m, tea.KeyEnter)
	if m.selected.Kind != "attach-tmux" || m.selected.Name != "legacy-dev" {
		t.Fatalf("expected attach-tmux selection, got %+v", m.selected)
	}

	// Rename tmux session routes to RenameTmuxSession.
	m.quitting = false
	m.selected = Selection{}
	m, _ = press(m, tea.KeyF2)
	m.input.SetValue("renamed-dev")
	m, cmd := press(m, tea.KeyEnter)
	runCmd(cmd)
	if f.tmuxRenamedFrom != "legacy-dev" || f.tmuxRenamedTo != "renamed-dev" {
		t.Fatalf("tmux rename did not route cleanly: %q -> %q", f.tmuxRenamedFrom, f.tmuxRenamedTo)
	}

	// Stop tmux session with confirmation routes to KillTmuxSession.
	m.busy = false
	m, _ = press(m, 's')
	m, cmd = press(m, 'y')
	runCmd(cmd)
	if f.tmuxKilled != "legacy-dev" {
		t.Fatalf("tmux stop did not route cleanly: killed=%q", f.tmuxKilled)
	}
}

func TestTmuxMultiWindowAndSessionGroupTrees(t *testing.T) {
	f := &fakeBackend{
		records: []task.Record{
			record(t, "npu/train", task.Running),
			record(t, "npu/eval", task.Running),
			record(t, "plain", task.Running),
		},
		settings: config.Defaults(),
		tmuxSessions: []service.TmuxSession{{
			ID:        "$0",
			Name:      "dev",
			CreatedAt: time.Now().Add(-10 * time.Minute),
			Windows:   2,
			Command:   "zsh",
			Dir:       "/tmp/dev",
			WindowList: []service.TmuxWindow{
				{Index: 0, Name: "zsh", Active: true, Command: "zsh", Dir: "/tmp/dev"},
				{Index: 1, Name: "vim", Active: false, Command: "vim", Dir: "/tmp/dev/src"},
			},
		}},
	}
	m := newModel(context.Background(), f, nil, Options{Version: "0.2.0-test", IncludeTmux: true})
	m.width, m.height = 140, 28
	next, _ := m.Update(m.startLoad()())
	m = next.(model)

	// Entries: group "npu", child "train", child "eval", flat "plain", tmux parent "dev", win 0:zsh, win 1:vim.
	entries := m.sessionEntries()
	if len(entries) != 7 {
		t.Fatalf("expected 7 tree entries, got %d: %+v", len(entries), entries)
	}
	view := ansi.Strip(m.View().Content)
	for _, want := range []string{"▾ npu", "├─ ● train", "└─ ● eval", "● plain", "▾ ◇ dev", "tmux:2", "├─ ◇ 0:zsh", "└─ ◇ 1:vim"} {
		if !strings.Contains(view, want) {
			t.Fatalf("tree view missing %q:\n%s", want, view)
		}
	}

	// Pressing Enter on group header "npu" collapses its 2 children (7 -> 5 entries).
	m, _ = press(m, tea.KeyEnter)
	if len(m.sessionEntries()) != 5 || !strings.Contains(ansi.Strip(m.View().Content), "▸ npu") {
		t.Fatalf("Enter on group header did not collapse children: len=%d", len(m.sessionEntries()))
	}
	// Expand back with Space.
	m, _ = press(m, ' ')
	if len(m.sessionEntries()) != 7 {
		t.Fatalf("Space did not expand group header: len=%d", len(m.sessionEntries()))
	}

	// Move to tmux window 1:vim (index 6) and press Enter -> native attach-tmux to "dev:1".
	for range 6 {
		m, _ = press(m, tea.KeyDown)
	}
	m, _ = press(m, tea.KeyEnter)
	if m.selected.Kind != "attach-tmux" || m.selected.Name != "dev:1" {
		t.Fatalf("Enter on tmux window did not target dev:1: %+v", m.selected)
	}

	// Rename tmux window routes to RenameTmuxSession with "dev:1".
	m.quitting = false
	m.selected = Selection{}
	m, _ = press(m, tea.KeyF2)
	if m.input.Value() != "vim" {
		t.Fatalf("rename prefill should be window name 'vim', got %q", m.input.Value())
	}
	m.input.SetValue("editor")
	m, cmd := press(m, tea.KeyEnter)
	runCmd(cmd)
	if f.tmuxRenamedFrom != "dev:1" || f.tmuxRenamedTo != "editor" {
		t.Fatalf("tmux window rename failed: %q -> %q", f.tmuxRenamedFrom, f.tmuxRenamedTo)
	}
}

func TestPluginKeepAliveAndFocusedMouseForwarding(t *testing.T) {
	f := &fakeBackend{settings: config.Defaults()}
	sess := &fakePluginSession{ch: make(chan protocol.PreviewMessage, 4)}
	f.pluginSessions = map[string]*fakePluginSession{"metra": sess}
	plugins := []config.Plugin{{
		ID:        "metra",
		Title:     "Monitor",
		Command:   []string{"metra"},
		Order:     10,
		KeepAlive: true,
	}}
	m := newModel(context.Background(), f, nil, Options{Version: "0.2.0-test", Plugins: plugins})
	m.width, m.height = 100, 30

	// Enter plugin tab and open keep-alive session.
	m, cmd := press(m, tea.KeyTab)
	next, waitCmd := m.Update(runCmd(cmd))
	m = next.(model)
	sess.ch <- protocol.PreviewMessage{Lines: []string{"row-1", "row-2"}, Cols: 100, Rows: 25}
	next, _ = m.Update(runCmd(waitCmd))
	m = next.(model)

	// When Mouse=false, unfocused plugin view keeps MouseModeNone (native terminal text selection).
	m.settings.Mouse = false
	if m.View().MouseMode != tea.MouseModeNone {
		t.Fatalf("unfocused plugin enabled mouse mode with Mouse=false: %v", m.View().MouseMode)
	}
	// Keyboard focus must not override Mouse=false.
	m, _ = press(m, tea.KeyEnter)
	if !m.pluginFocused {
		t.Fatal("Enter did not focus plugin")
	}
	if m.View().MouseMode != tea.MouseModeNone {
		t.Fatalf("focused plugin enabled mouse mode with Mouse=false: %v", m.View().MouseMode)
	}
	next, clickCmd := m.Update(tea.MouseClickMsg{X: 5, Y: 4, Button: tea.MouseLeft})
	m = next.(model)
	if clickCmd != nil {
		t.Fatal("click forwarded while Mouse=false")
	}
	next, wheelCmd := m.Update(tea.MouseWheelMsg{X: 2, Y: 6, Button: tea.MouseWheelDown})
	m = next.(model)
	if wheelCmd != nil {
		t.Fatal("wheel forwarded while Mouse=false")
	}
	// Mouse off also ignores tab-bar clicks while focused.
	next, tabClickCmd := m.Update(tea.MouseClickMsg{X: 0, Y: 2, Button: tea.MouseLeft})
	m = next.(model)
	if tabClickCmd != nil || !m.pluginFocused || m.tab == tabRunning {
		t.Fatalf("tab click handled while Mouse=false: focused=%v tab=%d", m.pluginFocused, m.tab)
	}
	if len(sess.written) != 0 {
		t.Fatalf("mouse input forwarded while Mouse=false: %q", sess.written)
	}

	// With Mouse=true, focused plugin enables capture and forwards clicks/wheels as SGR.
	m.settings.Mouse = true
	if m.View().MouseMode != tea.MouseModeCellMotion {
		t.Fatalf("focused plugin did not enable MouseModeCellMotion: %v", m.View().MouseMode)
	}
	// Click inside plugin body (screen Y=4 -> plugin row 1, X=5 -> col 6).
	next, clickCmd = m.Update(tea.MouseClickMsg{X: 5, Y: 4, Button: tea.MouseLeft})
	m = next.(model)
	runCmd(clickCmd)
	// Wheel down inside plugin body (screen Y=6 -> plugin row 3, X=2 -> col 3).
	next, wheelCmd = m.Update(tea.MouseWheelMsg{X: 2, Y: 6, Button: tea.MouseWheelDown})
	m = next.(model)
	runCmd(wheelCmd)
	// Click in header row (Y=0) is outside plugin viewport and must be ignored.
	next, ignoredCmd := m.Update(tea.MouseClickMsg{X: 5, Y: 0, Button: tea.MouseLeft})
	m = next.(model)
	if ignoredCmd != nil {
		t.Fatal("click above plugin viewport should be ignored")
	}
	if len(sess.written) != 2 || string(sess.written[0]) != "\x1b[<0;6;1M" || string(sess.written[1]) != "\x1b[<65;3;3M" {
		t.Fatalf("unexpected forwarded SGR mouse sequences: %q", sess.written)
	}

	// Esc exits focus; turning Mouse off restores MouseModeNone.
	m, _ = press(m, tea.KeyEscape)
	if m.pluginFocused {
		t.Fatal("Esc did not exit plugin focus")
	}
	m.settings.Mouse = false
	if m.View().MouseMode != tea.MouseModeNone {
		t.Fatalf("Mouse=false did not disable MouseMode: %v", m.View().MouseMode)
	}
	m.settings.Mouse = true

	// Leaving a keep-alive plugin tab stashes the session instead of closing it.
	next, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyTab, Mod: tea.ModShift})
	m = next.(model)
	if sess.closed {
		t.Fatal("keep-alive plugin session was closed on tab leave")
	}
	// Switching back reuses the stashed session with zero extra OpenPluginSession calls.
	m, _ = press(m, tea.KeyTab)
	if f.pluginOpenCalls != 1 || m.pluginSession != sess {
		t.Fatalf("keep-alive plugin was reopened instead of resumed: opens=%d", f.pluginOpenCalls)
	}

	// Quitting closes the keep-alive session cleanly.
	next, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyTab, Mod: tea.ModShift})
	m = next.(model)
	m, _ = press(m, 'q')
	if !sess.closed {
		t.Fatal("quitting did not close stashed keep-alive plugin session")
	}
}

func TestSuppressScrollArrowsAfterRecentWheelDetach(t *testing.T) {
	m := readyModel(t)
	m.suppressScrollArrowsUntil = time.Now().Add(time.Second)

	// Stray wheel-synthesized down/up arrow keys are ignored during cooldown.
	m, _ = press(m, tea.KeyDown)
	if m.cursors[tabRunning] != 0 {
		t.Fatalf("arrow down moved cursor during scroll cooldown: %d", m.cursors[tabRunning])
	}
	// Explicit non-arrow navigation ('j') works immediately and ends cooldown.
	m, _ = press(m, 'j')
	if m.cursors[tabRunning] != 1 {
		t.Fatalf("manual 'j' did not move cursor: %d", m.cursors[tabRunning])
	}
	if !m.suppressScrollArrowsUntil.IsZero() {
		t.Fatal("non-arrow key did not clear scroll cooldown")
	}
	m, _ = press(m, tea.KeyUp)
	if m.cursors[tabRunning] != 0 {
		t.Fatalf("arrow up did not work after cooldown cleared: %d", m.cursors[tabRunning])
	}
}

func TestPluginPoolPersistsKeepAliveAcrossAttach(t *testing.T) {
	sess := &fakePluginSession{ch: make(chan protocol.PreviewMessage, 4)}
	sess.ch <- protocol.PreviewMessage{Lines: []string{"CPU 24% · live"}}
	f := &fakeBackend{
		records:        readyModel(t).tasks,
		settings:       config.Defaults(),
		pluginSessions: map[string]*fakePluginSession{"metra": sess},
	}
	plugin := config.Plugin{
		ID:        "metra",
		Title:     "Monitor",
		Command:   []string{"metra"},
		Order:     10,
		KeepAlive: true,
	}
	pool := NewPluginPool()
	defer pool.Close()

	m := newModel(context.Background(), f, nil, Options{
		Plugins:    []config.Plugin{plugin},
		PluginPool: pool,
		Version:    "0.10.19-test",
	})
	m.width, m.height = 100, 28
	next, _ := m.Update(m.startLoad()())
	m = next.(model)

	// Open Monitor tab once, receive frame, switch back to Sessions, then attach via Enter.
	var cmd tea.Cmd
	m, cmd = press(m, tea.KeyTab)
	next, cmd = m.Update(runCmd(cmd))
	m = next.(model)
	next, _ = m.Update(runCmd(cmd))
	m = next.(model)
	next, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyTab, Mod: tea.ModShift})
	m = next.(model)
	m, _ = press(m, tea.KeyEnter)
	if m.selected.Kind != "attach" {
		t.Fatalf("expected attach selection, got %+v", m.selected)
	}
	if sess.closed {
		t.Fatal("keep-alive plugin session closed when leaving TUI to attach")
	}

	// Next TUI instance sharing the same PluginPool reuses the running plugin without reopening.
	m2 := newModel(context.Background(), f, nil, Options{
		Plugins:    []config.Plugin{plugin},
		PluginPool: pool,
		State:      m.selected.State,
		Version:    "0.10.19-test",
	})
	m2.width, m2.height = 100, 28
	m2, _ = press(m2, tea.KeyTab)
	if f.pluginOpenCalls != 1 || m2.pluginSession != sess {
		t.Fatalf("expected pool to resume existing keep-alive session: opens=%d reused=%v", f.pluginOpenCalls, m2.pluginSession == sess)
	}
	if !strings.Contains(ansi.Strip(m2.View().Content), "CPU 24% · live") {
		t.Fatalf("cached plugin frame lost across attach:\n%s", ansi.Strip(m2.View().Content))
	}

	// Quitting for real closes the pooled session cleanly.
	m2, _ = press(m2, 'q')
	if !sess.closed {
		t.Fatal("real quit did not close keep-alive plugin session")
	}
}

func TestNewSessionInheritsGroupAndLiveDir(t *testing.T) {
	m := readyModel(t)
	m.tasks[0].Spec.Name = "agents/claude"
	m.tasks[0].Spec.Dir = "/tmp/orig"
	m.tasks[0].Resources = &task.Resources{CurrentDir: "/tmp/live-repo"}

	// Cursor 0 is the "agents" group header; pressing 'n' prefills "agents/" and live dir.
	m.cursors[tabRunning] = 0
	m, _ = press(m, 'n')
	if m.mode != "new" || m.input.Value() != "agents/" || m.newDir != "/tmp/live-repo" {
		t.Fatalf("unexpected group new defaults: mode=%q value=%q dir=%q", m.mode, m.input.Value(), m.newDir)
	}
	// Pressing Enter preserves the trailing slash so the service allocates the
	// numbered name under its catalog lock, while carrying Dir directly.
	var cmd tea.Cmd
	m, cmd = press(m, tea.KeyEnter)
	if cmd == nil || m.selected.Kind != "new" || m.selected.Name != "agents/" {
		t.Fatalf("expected deferred grouped auto-name agents/, got %+v", m.selected)
	}
	if m.selected.Dir != "/tmp/live-repo" {
		t.Fatalf("expected inherited live dir, got %q", m.selected.Dir)
	}
}

func TestNewSessionEmptySlashPrefixStillUsesRootAutoName(t *testing.T) {
	m := readyModel(t)
	m, _ = press(m, 'n')
	m.input.SetValue("///")
	m, cmd := press(m, tea.KeyEnter)
	if cmd == nil || m.selected.Kind != "new" || m.selected.Name != "" {
		t.Fatalf("all-slash new name should use service root auto-name, got %+v", m.selected)
	}
}

func TestBackgroundAlertForwardingAndAgentTitleDisplay(t *testing.T) {
	base := readyModel(t)
	t1 := time.Now().Add(-5 * time.Second)
	base.tasks[0].Spec.Name = "agents/session1"
	base.tasks[0].Runtime.Title = "Fix broker reconnect"
	base.tasks[0].Runtime.AlertAt = &t1

	var notified []string
	f := &fakeBackend{records: append([]task.Record(nil), base.tasks...), settings: config.Defaults()}
	m := newModel(context.Background(), f, nil, Options{
		Version: "0.10.19-test",
		OnAlert: func(name string) { notified = append(notified, name) },
	})
	m.width, m.height = 120, 26

	// First load seeds pre-existing alerts without ringing, and renders "[orig] title" preserving the original session name.
	next, _ := m.Update(m.startLoad()())
	m = next.(model)
	if len(notified) != 0 {
		t.Fatalf("initial load should seed pre-existing alerts silently, got %v", notified)
	}
	view := ansi.Strip(m.View().Content)
	if !strings.Contains(view, "[session1] Fix broker reconnect") {
		t.Fatalf("expected [session1] prefix before live agent title in view:\n%s", view)
	}

	// A newer background alert fires OnAlert once with "[orig] title".
	t2 := time.Now()
	f.records[0].Runtime.AlertAt = &t2
	next, _ = m.Update(m.startLoad()())
	m = next.(model)
	if len(notified) != 1 || notified[0] != "[agents/session1] Fix broker reconnect" {
		t.Fatalf("expected one forwarded alert with prefixed agent title, got %v", notified)
	}
	// Reloading again with the same AlertAt does not duplicate the notification.
	next, _ = m.Update(m.startLoad()())
	m = next.(model)
	if len(notified) != 1 {
		t.Fatalf("duplicate alert notification fired: %v", notified)
	}
}

func TestGroupPickerMovesToExistingNewAndUngrouped(t *testing.T) {
	base := readyModel(t)
	base.tasks[0].Spec.Name = "agents/claude"
	base.tasks[1].Spec.Name = "shell"
	f := &fakeBackend{records: append([]task.Record(nil), base.tasks...), settings: config.Defaults()}
	m := newModel(context.Background(), f, nil, Options{Version: "0.10.19-test"})
	m.width, m.height = 100, 26
	next, _ := m.Update(m.startLoad()())
	m = next.(model)

	// Entries: 0="agents" (group), 1="claude" (in agents), 2="shell" (ungrouped).
	m.cursors[tabRunning] = 2
	m, _ = press(m, 'g')
	opts := m.visibleGroupOptions()
	if m.mode != "group" || len(opts) != 1 || opts[0].kind != "group" || opts[0].name != "agents" {
		t.Fatalf("unexpected group picker options (should list existing groups first): mode=%q opts=%+v", m.mode, opts)
	}
	// Pick existing group "agents" -> renames "shell" to "agents/shell".
	var cmd tea.Cmd
	m, cmd = press(m, tea.KeyEnter)
	next, cmd = m.Update(runCmd(cmd))
	m = next.(model)
	runCmd(cmd)
	if f.renamedName != "agents/shell" {
		t.Fatalf("expected rename to agents/shell, got %q", f.renamedName)
	}

	// Open picker on "agents/claude" (cursor 1): existing groups shown first + "(No group)",
	// and typing any letters (including 'q', which must NOT quit!) creates and moves to the new group.
	m.busy = false
	m.mode = ""
	m.cursors[tabRunning] = 1
	m, _ = press(m, 'g')
	opts = m.visibleGroupOptions()
	if m.mode != "group" || len(opts) != 2 || !opts[0].current || opts[1].kind != "none" {
		t.Fatalf("expected current group + none options, got %+v", opts)
	}
	for _, r := range "qmoe" {
		next, _ = m.Update(tea.KeyPressMsg{Code: r, Text: string(r)})
		m = next.(model)
	}
	if m.quitting || m.mode != "group" || m.input.Value() != "qmoe" {
		t.Fatalf("typing in group picker failed: quitting=%v mode=%q input=%q", m.quitting, m.mode, m.input.Value())
	}
	opts = m.visibleGroupOptions()
	if len(opts) == 0 || opts[0].kind != "create" || opts[0].name != "qmoe" {
		t.Fatalf("expected create-and-move option at top after typing, got %+v", opts)
	}
	m, cmd = press(m, tea.KeyEnter)
	next, cmd = m.Update(runCmd(cmd))
	m = next.(model)
	runCmd(cmd)
	if f.renamedName != "qmoe/claude" {
		t.Fatalf("expected rename to qmoe/claude, got %q", f.renamedName)
	}

	// Reload so model sees "qmoe/claude", then choose "(No group)" -> strips group prefix back to "claude".
	m.busy = false
	m.mode = ""
	next, _ = m.Update(m.startLoad()())
	m = next.(model)
	for i, e := range m.sessionEntries() {
		if e.id == base.tasks[0].Spec.ID {
			m.cursors[tabRunning] = i
			break
		}
	}
	m, _ = press(m, 'g')
	opts = m.visibleGroupOptions()
	m.groupCursor = len(opts) - 1 // "(No group)"
	m, cmd = press(m, tea.KeyEnter)
	next, cmd = m.Update(runCmd(cmd))
	m = next.(model)
	runCmd(cmd)
	if f.renamedName != "claude" {
		t.Fatalf("expected ungroup rename to claude, got %q", f.renamedName)
	}
}

func TestMouseAndTouchInteractionsAndToggle(t *testing.T) {
	m := readyModel(t)
	m.width, m.height = 100, 28
	if !m.settings.Mouse || m.View().MouseMode != tea.MouseModeCellMotion {
		t.Fatalf("mouse should default to on with MouseModeCellMotion, got mouse=%v mode=%v", m.settings.Mouse, m.View().MouseMode)
	}

	// Tapping second session row (Y=6) selects it; tapping it again attaches natively.
	next, _ := m.Update(tea.MouseClickMsg{X: 8, Y: 6, Button: tea.MouseLeft})
	m = next.(model)
	if m.cursors[tabRunning] != 1 || m.selected.Kind != "" {
		t.Fatalf("first tap should select row 1 without attaching: cursor=%d selected=%+v", m.cursors[tabRunning], m.selected)
	}
	next, _ = m.Update(tea.MouseClickMsg{X: 8, Y: 6, Button: tea.MouseLeft})
	m = next.(model)
	if m.selected.Kind != "attach" || m.selected.ID != m.tasks[1].Spec.ID {
		t.Fatalf("second tap on selected row should attach: got %+v", m.selected)
	}

	// Tapping Settings tab on row 2 switches to Settings; tapping Mouse row toggles it off.
	m.quitting = false
	m.selected = Selection{}
	next, _ = m.Update(tea.MouseClickMsg{X: 16, Y: 2, Button: tea.MouseLeft})
	m = next.(model)
	if m.tab != m.settingsTab() || m.mode != "settings" {
		t.Fatalf("tapping Settings tab failed: tab=%d mode=%q", m.tab, m.mode)
	}
	// Mouse row is index 7 -> Y = 6 + 7 = 13.
	next, _ = m.Update(tea.MouseClickMsg{X: 10, Y: 13, Button: tea.MouseLeft})
	m = next.(model)
	if m.draft.Mouse {
		t.Fatal("tapping Mouse setting row did not toggle draft.Mouse to false")
	}
	// Disabling Mouse setting turns off MouseModeCellMotion on normal TUI tabs.
	m.settings.Mouse = false
	m.selectTab(tabRunning)
	if m.View().MouseMode != tea.MouseModeNone {
		t.Fatalf("expected MouseModeNone when Mouse=false, got %v", m.View().MouseMode)
	}
}

func TestPreviewThresholdAndSessionListScrollbar(t *testing.T) {
	m := readyModel(t)
	// Preview hides below 20 rows or below 36 columns, and shows at 44x20+ (including portrait Termius).
	for _, hidden := range [][2]int{{100, 19}, {100, 17}, {35, 30}, {30, 24}} {
		m.width, m.height = hidden[0], hidden[1]
		if m.previewVisible() {
			t.Fatalf("expected preview hidden at %dx%d", hidden[0], hidden[1])
		}
	}
	for _, shown := range [][2]int{{44, 24}, {80, 20}, {80, 24}} {
		m.width, m.height = shown[0], shown[1]
		if !m.previewVisible() {
			t.Fatalf("expected preview visible at %dx%d", shown[0], shown[1])
		}
	}

	// Add 15 sessions so len(entries) > listHeight and verify scrollbar renders & scrubs.
	for i := 0; i < 15; i++ {
		m.tasks = append(m.tasks, record(t, fmt.Sprintf("job-%02d", i), task.Running))
	}
	m.shortIDs = task.ShortIDs(m.tasks)
	m.width, m.height = 100, 26
	view := ansi.Strip(m.View().Content)
	if !strings.Contains(view, "┃") || !strings.Contains(view, "│") {
		t.Fatalf("expected vertical scrollbar thumb/track when session list overflows:\n%s", view)
	}
	// Clicking bottom of list scrollbar scrubs cursor to the last session.
	listH, _ := m.browseHeights()
	next, _ := m.Update(tea.MouseClickMsg{X: m.width - 1, Y: 5 + listH - 1, Button: tea.MouseLeft})
	m = next.(model)
	if m.cursors[tabRunning] != len(m.sessionEntries())-1 {
		t.Fatalf("clicking bottom of scrollbar did not jump to last entry: got %d, want %d", m.cursors[tabRunning], len(m.sessionEntries())-1)
	}
}

func TestTmuxTransientErrorPreservesSessionsAndStableActivity(t *testing.T) {
	act := time.Now().Add(-2 * time.Second).Truncate(time.Second)
	f := &fakeBackend{
		records:  readyModel(t).tasks,
		settings: config.Defaults(),
		tmuxSessions: []service.TmuxSession{{
			ID:         "$0",
			Name:       "dev",
			CreatedAt:  time.Now().Add(-time.Hour),
			ActivityAt: act,
			Windows:    1,
			Command:    "agy",
		}},
	}
	m := newModel(context.Background(), f, nil, Options{Version: "0.10.21-test", IncludeTmux: true})
	m.width, m.height = 120, 26
	next, _ := m.Update(m.startLoad()())
	m = next.(model)
	if len(m.tmuxSessions) != 1 {
		t.Fatalf("expected 1 tmux session, got %d", len(m.tmuxSessions))
	}

	// Advancing m.now and starting the next in-flight refresh (which bumps m.lastLoad)
	// must NOT flip an active session to idle before the new snapshot arrives.
	m.now = m.lastLoad.Add(10 * time.Second)
	_ = m.startLoad() // in-flight refresh updates m.lastLoad, but keeps m.tasksAt / m.tmuxAt
	tmuxRec := tmuxToRecord(m.tmuxSessions[0])
	if got := m.sessionActivity(tmuxRec); got != "active" {
		t.Fatalf("tmux activity flickered to %q while refresh was in flight", got)
	}

	// Transient tmux query timeout must keep previously loaded tmux sessions AND their activity state.
	f.tmuxErr = context.DeadlineExceeded
	next, _ = m.Update(m.startLoad()())
	m = next.(model)
	if len(m.tmuxSessions) != 1 || m.tmuxSessions[0].Name != "dev" {
		t.Fatalf("transient tmux error wiped tmux sessions: %+v", m.tmuxSessions)
	}
	if got := m.sessionActivity(tmuxToRecord(m.tmuxSessions[0])); got != "active" {
		t.Fatalf("transient tmux error flipped preserved session activity to %q", got)
	}

	// Genuine empty tmux server (nil, nil) clears them cleanly.
	f.tmuxErr = nil
	f.tmuxSessions = nil
	next, _ = m.Update(m.startLoad()())
	m = next.(model)
	if len(m.tmuxSessions) != 0 {
		t.Fatalf("expected empty tmux list to clear sessions, got %+v", m.tmuxSessions)
	}
}

func TestGroupHeaderBlocksAttachAndRendersHorizontalPreview(t *testing.T) {
	t1 := record(t, "agents/claude", task.Running)
	t2 := record(t, "agents/tests", task.Running)
	f := &fakeBackend{
		records:  []task.Record{t1, t2},
		settings: config.Defaults(),
		tmuxSessions: []service.TmuxSession{{
			ID:        "$0",
			Name:      "work",
			CreatedAt: time.Now().Add(-5 * time.Minute),
			Windows:   2,
			Command:   "agy",
			Dir:       "/tmp/work",
			WindowList: []service.TmuxWindow{
				{Index: 0, Name: "agy", AgentTitle: "模型推理调优", Command: "agy", Dir: "/tmp/work"},
				{Index: 1, Name: "agy", AgentTitle: "内网穿透方案", Command: "agy", Dir: "/tmp/work"},
			},
		}},
	}
	m := newModel(context.Background(), f, nil, Options{Version: "0.10.21-test", IncludeTmux: true})
	m.width, m.height = 120, 28
	next, _ := m.Update(m.startLoad()())
	m = next.(model)
	m.previewLines[t1.Spec.ID] = []string{"claude line 1", "claude line 2"}
	m.previewLines[t2.Spec.ID] = []string{"go test PASS"}
	m.previewLines[task.ID("tmux:work:0")] = []string{"window 0 output"}
	m.previewLines[task.ID("tmux:work:1")] = []string{"window 1 output"}

	// Cursor 0 is TaskDock group header "agents": horizontal preview shows both rounded cards side-by-side.
	view := ansi.Strip(m.View().Content)
	if !strings.Contains(view, "claude line 2") || !strings.Contains(view, "go test PASS") || !strings.Contains(view, "╭─ ") || !strings.Contains(view, "╰─") {
		t.Fatalf("expected horizontal rounded card group preview:\n%s", view)
	}
	// Clicking the right-hand tile selects the second member ("agents/tests").
	listH, _ := m.browseHeights()
	next, _ = m.Update(tea.MouseClickMsg{X: m.width - 10, Y: 5 + listH + 2, Button: tea.MouseLeft})
	m = next.(model)
	if cur, ok := m.currentEntry(); !ok || cur.id != t2.Spec.ID {
		t.Fatalf("clicking right group preview tile did not select second member: got %+v", cur)
	}

	// Move to multi-window tmux header "work": Enter must toggle collapse, NEVER attach-tmux!
	for i, e := range m.sessionEntries() {
		if e.id == task.ID("tmux:work") {
			m.cursors[tabRunning] = i
			break
		}
	}
	m, _ = press(m, tea.KeyEnter)
	if m.selected.Kind != "" {
		t.Fatalf("Enter on multi-window tmux group header must not attach, got %+v", m.selected)
	}
	if !m.collapsed[task.ID("tmux:work")] {
		t.Fatal("Enter on multi-window tmux group header did not collapse it")
	}
	// Even while collapsed, horizontal preview still shows both tmux windows side-by-side with "[idx:name] title".
	tView := ansi.Strip(m.View().Content)
	if !strings.Contains(tView, "window 0 output") || !strings.Contains(tView, "window 1 output") || !strings.Contains(tView, "[0:agy] 模型推理调优") {
		t.Fatalf("expected horizontal tmux group preview with prefixed agent title while selected:\n%s", tView)
	}
}

func TestGroupPreviewResizeRestartsWithNewRowBudget(t *testing.T) {
	t1 := record(t, "grp/a", task.Running)
	t2 := record(t, "grp/b", task.Running)
	f := &fakeBackend{settings: config.Defaults(), records: []task.Record{t1, t2}}
	f.settings.Language = "en"
	m := newModel(context.Background(), f, nil, Options{Version: "test"})
	m.tasks = f.records
	m.width, m.height = 100, 24
	m.ready = true
	m.previewStartedOnce = true
	idx := -1
	for i, e := range m.sessionEntries() {
		if isGroupHeader(e) && e.label == "grp" {
			idx = i
			break
		}
	}
	if idx < 0 {
		t.Fatal("group header not found")
	}
	m.cursors[tabRunning] = idx
	e, ok := m.currentEntry()
	if !ok || !isGroupHeader(e) {
		t.Fatalf("group header not selected: %+v", e)
	}
	members := m.groupMembers(e)
	if len(members) != 2 {
		t.Fatalf("expected 2 group members, got %d", len(members))
	}
	_, oldContent := m.browseHeights()
	m.previewID = e.id
	m.previewGroupSig = groupMemberSignature(members)
	m.previewRows = max(12, min(40, oldContent))
	m.previewCancel = func() {}

	next, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 100})
	m = next.(model)
	defer m.stopPreview()
	_, newContent := m.browseHeights()
	wantRows := max(12, min(40, newContent))
	if wantRows <= max(12, min(40, oldContent)) {
		t.Fatalf("test heights do not change tile budget: old=%d new=%d", oldContent, newContent)
	}
	if m.previewRows != wantRows {
		t.Fatalf("group preview kept stale row budget after resize: rows=%d want=%d", m.previewRows, wantRows)
	}
}

func TestShiftMoveReordersGroupsAcrossTopLevelSlots(t *testing.T) {
	now := time.Now().UTC()
	mk := func(id, name string) task.Record {
		return task.Record{
			Spec:    task.Spec{ID: task.ID(id), Name: name, Command: []string{"zsh"}, Dir: "/tmp", CreatedAt: now},
			Runtime: &task.Runtime{TaskID: task.ID(id), State: task.Running, StartedAt: &now, LastOutputAt: &now},
		}
	}
	g1a := mk("g1a00001", "alpha/a")
	g1b := mk("g1b00002", "alpha/b")
	solo := mk("solo0003", "solo")
	g2a := mk("g2a00004", "beta/x")

	settings := config.Defaults()
	settings.ShowPreview = false
	f := &fakeBackend{settings: settings, records: []task.Record{g1a, g1b, solo, g2a}}
	m := newModel(context.Background(), f, nil, Options{
		State: State{
			Tasks:     f.records,
			Collapsed: map[task.ID]bool{"group:beta": true},
			Width:     100,
			Height:    30,
		},
	})
	m.spinnerActive = true
	m.cursors[tabRunning] = 0 // group:alpha header (expanded)

	// Shift+Up at top slot is a no-op.
	next, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyUp, Mod: tea.ModShift})
	m = next.(model)
	if cmd != nil || m.moveInFlight {
		t.Fatal("Shift+Up on first group should be a no-op")
	}

	// Shift+Down moves entire alpha group past solo while keeping cursor on group:alpha.
	next, cmd = m.Update(tea.KeyPressMsg{Code: tea.KeyDown, Mod: tea.ModShift})
	m = next.(model)
	if cmd == nil {
		t.Fatal("Shift+Down on group header should schedule SaveOrder")
	}
	cur, ok := m.currentEntry()
	if !ok || cur.id != "group:alpha" {
		t.Fatalf("cursor did not follow moved group: got %+v", cur)
	}
	want1 := []task.ID{solo.Spec.ID, g1a.Spec.ID, g1b.Spec.ID, g2a.Spec.ID}
	if !slices.Equal(m.taskIDs(), want1) {
		t.Fatalf("after 1st Shift+Down order = %v, want %v", m.taskIDs(), want1)
	}

	// Second Shift+Down moves alpha group past collapsed beta group.
	next, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyDown, Mod: tea.ModShift})
	m = next.(model)
	cur, ok = m.currentEntry()
	if !ok || cur.id != "group:alpha" {
		t.Fatalf("cursor did not follow group past second group: got %+v", cur)
	}
	want2 := []task.ID{solo.Spec.ID, g2a.Spec.ID, g1a.Spec.ID, g1b.Spec.ID}
	if !slices.Equal(m.taskIDs(), want2) {
		t.Fatalf("after 2nd Shift+Down order = %v, want %v", m.taskIDs(), want2)
	}

	// Shift+Up on collapsed group:beta moves beta to the very top.
	for i, e := range m.sessionEntries() {
		if e.id == "group:beta" {
			m.cursors[tabRunning] = i
			break
		}
	}
	next, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyUp, Mod: tea.ModShift})
	m = next.(model)
	cur, ok = m.currentEntry()
	if !ok || cur.id != "group:beta" {
		t.Fatalf("cursor did not follow collapsed group moving up: got %+v", cur)
	}
	want3 := []task.ID{g2a.Spec.ID, solo.Spec.ID, g1a.Spec.ID, g1b.Spec.ID}
	if !slices.Equal(m.taskIDs(), want3) {
		t.Fatalf("after Shift+Up on beta order = %v, want %v", m.taskIDs(), want3)
	}

	// Flush pending SaveOrder and confirm persisted IDs match.
	next, cmd2 := m.Update(cmd())
	m = next.(model)
	if cmd2 != nil {
		next, _ = m.Update(cmd2())
		m = next.(model)
	}
	if !slices.Equal(f.savedOrder, want3) {
		t.Fatalf("persisted order = %v, want %v", f.savedOrder, want3)
	}
}

func TestLeftRightTreeCollapseExpandWithoutSwitchingTabs(t *testing.T) {
	g1 := record(t, "alpha/one", task.Running)
	g2 := record(t, "alpha/two", task.Running)
	f := &fakeBackend{
		records: []task.Record{g1, g2},
		tmuxSessions: []service.TmuxSession{{
			ID:      "$0",
			Name:    "work",
			Windows: 2,
			WindowList: []service.TmuxWindow{
				{Index: 0, Name: "zsh", Active: true},
				{Index: 1, Name: "vim"},
			},
		}},
		settings: config.Settings{Language: "en", RefreshSeconds: 2, ShowTmux: true},
	}
	m := newModel(context.Background(), f, nil, Options{Version: "0.10.25-test", IncludeTmux: true})
	m.width, m.height = 120, 28
	next, _ := m.Update(m.startLoad()())
	m = next.(model)

	// Move onto child alpha/two -> left jumps to parent header without collapsing yet.
	m, _ = press(m, tea.KeyDown)
	m, _ = press(m, tea.KeyDown)
	cur, ok := m.currentEntry()
	if !ok || cur.id != g2.Spec.ID {
		t.Fatalf("expected child g2, got %+v", cur)
	}
	m, _ = press(m, tea.KeyLeft)
	cur, ok = m.currentEntry()
	if m.tab != tabRunning || !ok || cur.id != "group:alpha" || cur.collapsed {
		t.Fatalf("left from child should jump to expanded parent header: tab=%d cur=%+v", m.tab, cur)
	}

	// Second left on expanded header collapses it; right expands it back.
	m, _ = press(m, tea.KeyLeft)
	cur, ok = m.currentEntry()
	if m.tab != tabRunning || !ok || cur.id != "group:alpha" || !cur.collapsed {
		t.Fatalf("left on expanded header should collapse group: tab=%d cur=%+v", m.tab, cur)
	}
	if !m.collapsed["group:alpha"] {
		t.Fatal("collapsed map did not record group:alpha")
	}
	m, _ = press(m, tea.KeyRight)
	cur, ok = m.currentEntry()
	if m.tab != tabRunning || !ok || cur.id != "group:alpha" || cur.collapsed {
		t.Fatalf("right on collapsed header should expand group: tab=%d cur=%+v", m.tab, cur)
	}
	if _, exists := m.collapsed["group:alpha"]; exists {
		t.Fatal("expanding group left stale false entry in collapsed map")
	}

	// Multi-window tmux session supports h/l collapse & expand too.
	for i, e := range m.sessionEntries() {
		if e.id == "tmux:work" {
			m.cursors[tabRunning] = i
			break
		}
	}
	m, _ = press(m, tea.KeyDown) // tmux:work:0 child window
	m, _ = press(m, 'h')
	cur, ok = m.currentEntry()
	if m.tab != tabRunning || !ok || cur.id != "tmux:work" || cur.collapsed {
		t.Fatalf("h from tmux child should jump to parent tmux:work: tab=%d cur=%+v", m.tab, cur)
	}
	m, _ = press(m, 'h')
	cur, _ = m.currentEntry()
	if m.tab != tabRunning || !cur.collapsed {
		t.Fatalf("h on tmux header should collapse: tab=%d cur=%+v", m.tab, cur)
	}
	m, _ = press(m, 'l')
	cur, _ = m.currentEntry()
	if m.tab != tabRunning || cur.collapsed {
		t.Fatalf("l on collapsed tmux header should expand: tab=%d cur=%+v", m.tab, cur)
	}
}

func TestRenameDialogResetsSharedInputAfterSearch(t *testing.T) {
	longName := "long-task-name-" + strings.Repeat("abcdefghij", 4)
	for _, query := range []string{"q", "abc", strings.Repeat("q", 60)} {
		m := readyModel(t)
		m.width, m.height = 100, 28
		m.tasks[0].Spec.Name = longName

		m.openSearch()
		m.input.SetValue(query)
		next, _ := m.updateSearch(tea.KeyPressMsg{Code: tea.KeyEscape})
		m = next.(model)

		m, _ = press(m, 'e')
		if m.mode != "rename" {
			t.Fatalf("query %q: e did not open rename dialog", query)
		}
		got := ansi.Strip(m.input.View())
		if !strings.Contains(got, longName[len(longName)-10:]) {
			t.Fatalf("query %q: rename input lost prefilled tail: %q", query, got)
		}
		if strings.TrimSpace(strings.TrimPrefix(got, "> ")) == "" {
			t.Fatalf("query %q: rename input rendered blank", query)
		}
	}
}

func TestSelectedRowsUseSubtleBackground(t *testing.T) {
	m := readyModel(t)
	m.background = color.Black
	dark := m.palette()
	m.background = color.White
	light := m.palette()
	if dark.selection.GetBackground() == nil || light.selection.GetBackground() == nil {
		t.Fatal("selected rows have no background")
	}
	if dark.selection.GetBackground() == light.selection.GetBackground() {
		t.Fatal("selected row background ignores dark/light mode")
	}
	if dark.selection.GetForeground() == ansi.Blue {
		t.Fatal("dark selected row should use high-contrast foreground instead of low-contrast ANSI blue")
	}
	if light.selection.GetForeground() != ansi.Blue {
		t.Fatal("light selected row lost unified blue accent")
	}
	m.background = color.Black
	card := m.palette().card("row", 40, true)
	if ansi.StringWidth(card) != 40 || !strings.HasPrefix(ansi.Strip(card), "› ") {
		t.Fatalf("selected card lost width or arrow: %q", ansi.Strip(card))
	}
	if plain := m.palette().card("row", 40, false); plain != "  row"+strings.Repeat(" ", 35) {
		t.Fatalf("unselected card = %q", plain)
	}
}

func TestPruneKeptPluginsRequiresManifestAndEnabledSetting(t *testing.T) {
	plugin := config.Plugin{
		ID:        "metra",
		Title:     "Monitor",
		Command:   []string{"metra"},
		Order:     10,
		KeepAlive: true,
	}
	f := &fakeBackend{settings: config.Defaults()}

	// A kept session whose manifest was removed is closed even though settings
	// still consider unknown plugin IDs enabled by default.
	removed := &fakePluginSession{ch: make(chan protocol.PreviewMessage, 4)}
	cancelRemoved := false
	pool := NewPluginPool()
	pool.kept["metra"] = &keptPlugin{
		session: removed,
		cancel:  func() { cancelRemoved = true },
		ch:      removed.ch,
	}
	m := newModel(context.Background(), f, nil, Options{Version: "0.10.27-test", PluginPool: pool})
	if !removed.closed || !cancelRemoved {
		t.Fatalf("removed keep-alive plugin kept running: closed=%v cancel=%v", removed.closed, cancelRemoved)
	}
	if len(m.keptPlugins) != 0 || len(pool.kept) != 0 {
		t.Fatalf("removed keep-alive plugin retained: model=%d pool=%d", len(m.keptPlugins), len(pool.kept))
	}

	// An existing enabled manifest keeps its pooled session.
	present := &fakePluginSession{ch: make(chan protocol.PreviewMessage, 4)}
	pool2 := NewPluginPool()
	pool2.kept["metra"] = &keptPlugin{session: present, ch: present.ch}
	m2 := newModel(context.Background(), f, nil, Options{
		Version:    "0.10.27-test",
		Plugins:    []config.Plugin{plugin},
		PluginPool: pool2,
	})
	defer m2.closeAllKeptPlugins()
	if present.closed || len(m2.keptPlugins) != 1 {
		t.Fatalf("existing keep-alive plugin pruned: closed=%v kept=%d", present.closed, len(m2.keptPlugins))
	}
}

func TestSafePreservesBackslashAndQuotesWhileEscapingControls(t *testing.T) {
	if got := safe(`a\b"q`); got != `a\b"q` {
		t.Fatalf("safe double-escaped literal chars: got %q, want %q", got, `a\b"q`)
	}
	if got := safe("ok\x1b[31m\n\t"); got != `ok\x1b[31m\n\t` {
		t.Fatalf("safe did not escape control bytes: got %q", got)
	}
}

func TestReorderPreservesFinishedTaskSlotsAndRenameExpandsGroup(t *testing.T) {
	fin := record(t, "finished-first", task.Exited)
	a := record(t, "alpha", task.Running)
	b := record(t, "beta", task.Running)
	g1 := record(t, "grp/one", task.Running)
	f := &fakeBackend{
		records:  []task.Record{fin, a, b, g1},
		settings: config.Settings{Language: "en", RefreshSeconds: 2},
	}
	m := newModel(context.Background(), f, nil, Options{Version: "0.10.27-test"})
	m.width, m.height = 100, 24
	next, _ := m.Update(m.startLoad()())
	m = next.(model)
	m.setCollapsed("group:grp", true)

	// Shift+Down on alpha swaps alpha and beta while keeping finished-first at index 0.
	next, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyDown, Mod: tea.ModShift})
	m = next.(model)
	want := []task.ID{fin.Spec.ID, b.Spec.ID, a.Spec.ID, g1.Spec.ID}
	if !slices.Equal(m.taskIDs(), want) {
		t.Fatalf("reordering pushed finished task: got %v, want %v", m.taskIDs(), want)
	}

	// Renaming alpha into collapsed group "grp/alpha2" expands group:grp and records delta.
	m.target = a.Spec.ID
	m.targetName = a.Spec.Name
	next, _ = m.submitName("rename", "grp/alpha2")
	m = next.(model)
	if m.collapsed["group:grp"] || m.collapsedChanges["group:grp"] != false {
		t.Fatalf("renaming into collapsed group did not expand it: collapsed=%v changes=%v", m.collapsed, m.collapsedChanges)
	}
	if m.initial != a.Spec.ID {
		t.Fatalf("rename did not preserve focus target: got %q want %q", m.initial, a.Spec.ID)
	}
}
