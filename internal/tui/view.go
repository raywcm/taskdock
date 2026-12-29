package tui

import (
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/raywcm/taskdock/internal/config"
	"github.com/raywcm/taskdock/internal/ipc"
	"github.com/raywcm/taskdock/internal/task"
	"github.com/raywcm/taskdock/internal/terminal"
)

type palette struct {
	accent, muted, selection lipgloss.Style
	colorMode                string
}

func (p palette) rule(width int) string {
	return strings.Repeat("━", width)
}

func (p palette) arrow(label string, selected bool) string {
	if selected {
		return p.accent.Bold(true).Render("› " + label)
	}
	return "  " + label
}

func (p palette) choice(label string, selected bool) string {
	return p.arrow(label, selected)
}

func (p palette) listChoice(label string, selected bool) string {
	if selected {
		return p.selection.Render("› " + label)
	}
	return "  " + label
}

func (m model) palette() palette {
	settings := m.settings
	if m.mode == "settings" {
		settings = m.draft
	}
	mode := terminal.ResolveColorMode(settings.ColorMode, m.background)
	accent := terminal.TerminalAccent(mode)
	bg := lipgloss.Color("#2b3644")
	selFg := lipgloss.Color("#93c5fd") // high-contrast light blue on dark selection bg (>6:1)
	if mode == "light" {
		bg = lipgloss.Color("#e9eef3")
		selFg = accent
	}
	return palette{
		accent:    lipgloss.NewStyle().Foreground(accent),
		muted:     lipgloss.NewStyle().Faint(true),
		selection: lipgloss.NewStyle().Foreground(selFg).Background(bg).Bold(true),
		colorMode: mode,
	}
}
func (m model) header(width int) string {
	p := m.palette()
	brand := p.accent.Bold(true).Render("TaskDock")
	brandWidth := ansi.StringWidth(brand) + 2
	if width <= brandWidth {
		return ansi.Truncate(brand, width, "…")
	}
	return brand + "  " + m.helpLine(width-brandWidth)
}
func (m model) tabs(width int) string {
	l, p := m.locale(), m.palette()
	t := l.Text
	n := m.tabTotal()
	labels := make([]string, n)
	occupied := 2 * n // an arrow or two padding cells per tab
	for i := 0; i < n; i++ {
		switch {
		case i == tabRunning:
			labels[i] = t("sessions_tab")
		case i == m.settingsTab():
			labels[i] = t("settings")
		default:
			if plugin, ok := m.pluginAt(i); ok {
				labels[i] = safe(plugin.DisplayTitle(l.Language))
			}
		}
		occupied += ansi.StringWidth(labels[i])
	}
	if width < 3*n+(n-1) {
		tabIdx := min(max(0, m.tab), n-1)
		return ansi.Truncate(p.arrow(labels[tabIdx], true), width, "")
	}
	gap := " "
	countSpace := width - occupied - 3*(n-1) - 2
	if occupied+(n-1) > width {
		labelWidth := (width - 2*n - (n - 1)) / n
		for i, label := range labels {
			labels[i] = ansi.Truncate(label, labelWidth, "…")
		}
	} else if countSpace >= 2 {
		live := strconv.Itoa(m.leafSessionCount())
		if len(live) <= countSpace {
			gap = "   "
			labels[tabRunning] += " " + live
		}
	}
	for i, text := range labels {
		if m.tab != i {
			text = p.muted.Render(text)
		}
		labels[i] = p.choice(text, m.tab == i)
	}
	return strings.Join(labels, gap)
}

const (
	activeOutputWindow     = 4 * time.Second
	tmuxActiveOutputWindow = 5 * time.Second
)

var brailleSpinner = [...]string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

func (m model) sessionActivity(r task.Record) string {
	if r.Health == "unreachable" {
		return "unreachable"
	}
	if !active(r) {
		return ""
	}
	if r.Runtime != nil && r.Runtime.AlertAt != nil {
		return "alert"
	}
	ref := m.tasksAt
	if isTmuxRecord(r) {
		ref = m.tmuxAt
	}
	if ref.IsZero() {
		ref = m.lastLoad
	}
	if ref.IsZero() {
		ref = m.now
	}
	refresh := time.Duration(max(1, m.settings.RefreshSeconds)) * time.Second
	window := max(activeOutputWindow, refresh+2*time.Second)
	if isTmuxRecord(r) {
		window = max(tmuxActiveOutputWindow, refresh+3*time.Second)
	}
	if r.Runtime != nil && r.Runtime.LastOutputAt != nil && ref.Sub(*r.Runtime.LastOutputAt) <= window {
		return "active"
	}
	return "idle"
}

func (m model) hasActiveSession() bool {
	if m.quitting || m.tab != tabRunning || m.mode != "" {
		return false
	}
	for _, e := range m.sessionEntries() {
		if e.kind != entryGroup && m.sessionActivity(e.record) == "active" {
			return true
		}
	}
	if m.previewVisible() {
		if cur, ok := m.currentEntry(); ok && isGroupHeader(cur) && cur.collapsed {
			for _, member := range m.groupMembers(cur) {
				if m.sessionActivity(member.record) == "active" {
					return true
				}
			}
		}
	}
	return false
}

func formatDisplayTitle(base, dynamic string) string {
	base = strings.TrimSpace(base)
	dynamic = strings.TrimSpace(dynamic)
	if dynamic == "" || dynamic == base {
		return base
	}
	if base == "" {
		return dynamic
	}
	return "[" + base + "] " + dynamic
}

func sessionDisplayName(r task.Record, fallback string) string {
	if r.Resources != nil && strings.TrimSpace(r.Resources.AgentTitle) != "" {
		return formatDisplayTitle(fallback, r.Resources.AgentTitle)
	}
	if r.Runtime != nil && strings.TrimSpace(r.Runtime.Title) != "" {
		return formatDisplayTitle(fallback, r.Runtime.Title)
	}
	return fallback
}

func sessionCommand(r task.Record) string {
	if r.Resources != nil && strings.TrimSpace(r.Resources.ForegroundCommand) != "" {
		return safe(filepath.Base(strings.TrimSpace(r.Resources.ForegroundCommand)))
	}
	if len(r.Spec.Command) > 0 {
		return safe(filepath.Base(r.Spec.Command[0]))
	}
	return "—"
}

func sessionDir(r task.Record) string {
	if r.Resources != nil && r.Resources.CurrentDir != "" {
		return r.Resources.CurrentDir
	}
	if r.Runtime != nil && r.Runtime.CurrentDir != "" {
		return r.Runtime.CurrentDir
	}
	return r.Spec.Dir
}

func (m model) statusIcon(r task.Record) string {
	switch m.sessionActivity(r) {
	case "unreachable":
		return "!"
	case "alert":
		return "★"
	case "active":
		return brailleSpinner[m.spinFrame%len(brailleSpinner)]
	default:
		if isTmuxRecord(r) {
			return "◇"
		}
		if active(r) {
			return "●"
		}
		return "○"
	}
}

func (m model) columnHeader(c columns) string {
	t, p := m.locale().Text, m.palette()
	return "  " + p.muted.Render(c.render(t("session"), t("command_col"), t("dir_col"), t("id"), t("uptime"), t("cpu"), t("memory")))
}

func (m model) entryID(e sessionEntry) string {
	switch e.kind {
	case entryGroup:
		return strconv.Itoa(e.childCount)
	case entryTmuxSession:
		if e.hasChildren {
			return fmt.Sprintf("tmux:%d", e.childCount)
		}
		return "tmux"
	case entryTmuxWindow:
		return "tmux"
	default:
		return m.shortID(e.record.Spec.ID)
	}
}

func (m model) entryText(e sessionEntry, c columns) string {
	if e.kind == entryGroup {
		arrow := "▾"
		if e.collapsed {
			arrow = "▸"
		}
		cpu, mem := "—", "—"
		if e.record.Resources != nil {
			mem = memory(e.record.Resources.MemoryBytes)
			if e.record.Resources.CPUAvailable {
				cpu = fmt.Sprintf("%.1f%%", e.record.Resources.CPUPercent)
			} else {
				cpu = "…"
			}
		}
		return c.render(arrow+" "+safe(e.label), "—", "—", m.entryID(e), "—", cpu, mem)
	}
	r := e.record
	marker := m.statusIcon(r)
	prefix := e.indent + marker + " "
	if e.kind == entryTmuxSession && e.hasChildren {
		arrow := "▾"
		if e.collapsed {
			arrow = "▸"
		}
		prefix = arrow + " " + marker + " "
	}
	cpu, mem := "—", "—"
	if !isTmuxRecord(r) && r.Resources != nil {
		mem = memory(r.Resources.MemoryBytes)
		if r.Resources.CPUAvailable {
			cpu = fmt.Sprintf("%.1f%%", r.Resources.CPUPercent)
		} else {
			cpu = "…"
		}
	}
	dir := "—"
	if d := sessionDir(r); d != "" {
		dir = displayPath(d)
	}
	name := prefix + safe(e.label)
	if brokerOutdated(r) {
		name += " " + m.locale().Text("version_outdated")
	}
	return c.render(name, sessionCommand(r), dir, m.entryID(e), duration(elapsed(r, m.now)), cpu, mem)
}

func (m model) rowText(r task.Record, c columns, selected bool) string {
	return m.entryText(sessionEntry{kind: entryTask, id: r.Spec.ID, record: r, label: r.Spec.Name}, c)
}
func (m model) showResourcesNow() bool {
	return m.settings.ShowResources && m.width >= 78 && m.height >= 18
}
func (m model) columns(width int) columns {
	t := m.locale().Text
	c := layout(width, m.showResourcesNow())
	entries := m.sessionEntries()

	// Measure actual content widths so every right-anchored column fits tightly
	// to its content with zero wasted padding, while Name takes the left side.
	if c.id > 0 {
		w := max(4, ansi.StringWidth(t("id")))
		for _, e := range entries {
			w = max(w, ansi.StringWidth(m.entryID(e)))
		}
		c.id = w
	}
	if c.age > 0 {
		w := max(8, ansi.StringWidth(t("uptime")))
		for _, e := range entries {
			if e.kind == entryGroup {
				continue
			}
			w = max(w, ansi.StringWidth(duration(elapsed(e.record, m.now))))
		}
		c.age = w
	}
	if c.cpu > 0 {
		w := max(5, ansi.StringWidth(t("cpu")))
		for _, e := range entries {
			if !isTmuxRecord(e.record) && e.record.Resources != nil && e.record.Resources.CPUAvailable {
				w = max(w, len(fmt.Sprintf("%.1f%%", e.record.Resources.CPUPercent)))
			}
		}
		c.cpu = w
	}
	if c.mem > 0 {
		w := max(7, ansi.StringWidth(t("memory")))
		for _, e := range entries {
			if !isTmuxRecord(e.record) && e.record.Resources != nil {
				w = max(w, len(memory(e.record.Resources.MemoryBytes)))
			}
		}
		c.mem = w
	}
	if c.cmd > 0 {
		w := ansi.StringWidth(t("command_col"))
		for _, e := range entries {
			if e.kind == entryGroup {
				continue
			}
			w = max(w, ansi.StringWidth(sessionCommand(e.record)))
		}
		c.cmd = min(18, max(4, w))
	}
	if c.dir > 0 {
		w := ansi.StringWidth(t("dir_col"))
		for _, e := range entries {
			if e.kind == entryGroup {
				continue
			}
			if d := sessionDir(e.record); d != "" {
				w = max(w, ansi.StringWidth(displayPath(d)))
			}
		}
		c.dir = min(48, max(8, w))
	}

	reserved := func() int {
		sum := 0
		for _, v := range []int{c.cmd, c.dir, c.id, c.age, c.cpu, c.mem} {
			if v > 0 {
				sum += v + 2
			}
		}
		return sum
	}
	minName := 16
	if deficit := minName - (width - reserved()); deficit > 0 && c.dir > 10 {
		shrink := min(deficit, c.dir-10)
		c.dir -= shrink
	}
	if deficit := minName - (width - reserved()); deficit > 0 && c.cmd > 6 {
		shrink := min(deficit, c.cmd-6)
		c.cmd -= shrink
	}
	c.name = max(1, width-reserved())
	return c
}
func (p palette) card(line string, width int, selected bool) string {
	if selected {
		return p.selection.Render(fit("› "+line, width))
	}
	return fit("  "+line, width)
}
func (m model) helpLine(width int) string {
	t, p := m.locale().Text, m.palette()
	hint, compact := "", ""
	switch {
	case m.mode == "help":
		hint, compact = t("help_close_hint"), "Esc / ?"
	case m.mode == "search":
		hint, compact = t("search_hint"), "↑↓ Enter Esc"
	case m.mode == "connect":
		hint, compact = t("connection_hint"), "↑↓ Enter Esc"
	case m.mode == "group":
		hint, compact = t("group_picker_hint"), "↑↓ Enter Esc"
	case m.mode == "new" || m.mode == "rename":
		hint, compact = t("edit_hint"), "Enter Esc"
	case m.hasDialog():
		hint, compact = t("confirm_hint"), "Enter Esc"
	case m.tab == m.settingsTab():
		hint, compact = t("settings_tab_hint"), "Tab Enter Esc"
		if m.settingsEditing {
			hint, compact = t("settings_hint"), "↑↓ ←→ Enter Esc"
		}
	default:
		if _, ok := m.currentPlugin(); ok {
			if m.pluginFocused {
				hint = t("plugin_control_hint")
				if ansi.StringWidth(hint) <= width {
					return p.accent.Bold(true).Render(hint)
				}
				return p.accent.Bold(true).Render(ansi.Truncate("Esc exit", width, "…"))
			}
			hint, compact = t("plugin_preview_hint"), "Tab Enter q"
		}
	}
	if hint != "" {
		if ansi.StringWidth(hint) <= width {
			return p.muted.Render(hint)
		}
		return p.muted.Render(ansi.Truncate(compact, width, "…"))
	}
	bindings := [][2]string{{"Tab", t("tabs_short")}, {"↑↓", t("select")}, {"Enter", t("attach")}, {"n", t("new")}, {"Ctrl+F", t("search_sessions")}, {"?", t("help")}, {"q", t("quit")}}
	items := []string{}
	for _, binding := range bindings {
		items = append(items, p.accent.Render(binding[0])+" "+p.muted.Render(binding[1]))
	}
	line := strings.Join(items, " ")
	if ansi.StringWidth(line) <= width {
		return line
	}
	for _, compact := range []string{"Tab ↑↓ Enter n Ctrl+F ? q", "Enter n Ctrl+F ? q", "? q"} {
		if ansi.StringWidth(compact) <= width {
			return p.muted.Render(compact)
		}
	}
	return ansi.Truncate(p.muted.Render("? "+t("help")), width, "…")
}
func (m model) detail(width int) string {
	r, ok := m.current()
	if !ok {
		return ""
	}
	state := "not_started"
	if r.Runtime != nil {
		state = string(r.Runtime.State)
	}
	if r.Health == "unreachable" {
		state = "unreachable"
	} else if m.isStopping(r.Spec.ID) && (r.Runtime == nil || !r.Runtime.State.Finished()) {
		state = string(task.Stopping)
	}
	command := sessionCommand(r)
	line := safe(sessionDisplayName(r, r.Spec.Name)) + " · " + m.locale().Text(state) + " · " + command
	if d := sessionDir(r); d != "" {
		line += " · " + displayPath(d)
	}
	if r.Runtime != nil && r.Runtime.ExitCode != nil {
		line += fmt.Sprintf(" · %s %d", m.locale().Text("exit_code"), *r.Runtime.ExitCode)
	}
	position := fmt.Sprintf("%d / %d", m.cursors[tabRunning]+1, len(m.rows(m.tab)))
	if width > ansi.StringWidth(position)+8 {
		return fit(line, width-ansi.StringWidth(position)-2) + "  " + position
	}
	return ansi.Truncate(line, width, "…")
}
func (m model) hasStatus() bool {
	return m.loadErr != nil || m.err != nil || m.busy || m.message != "" ||
		(m.mode == "settings" && !m.draft.Equal(m.settings)) || len(m.stopping) > 0
}
func (m model) status(width int) string {
	err := m.loadErr
	if err == nil {
		err = m.err
	}
	if err != nil {
		var remote *ipc.RemoteError
		if errors.As(err, &remote) && remote.Code == "unsupported_attach_mode" {
			return ansi.Truncate(m.locale().Text("unsupported_attach_mode"), width, "…")
		}
		return ansi.Truncate(m.locale().Text("error")+": "+safe(err.Error()), width, "…")
	}
	if m.busy {
		return m.locale().Text("working")
	}
	if m.message != "" {
		return ansi.Truncate(m.message, width, "…")
	}
	if m.mode == "settings" && !m.draft.Equal(m.settings) {
		return m.palette().accent.Render(ansi.Truncate(m.locale().Text("settings_hint"), width, "…"))
	}
	if len(m.stopping) > 0 {
		return ansi.Truncate(m.locale().Text("stopping")+"…", width, "…")
	}
	return ""
}
func (m model) nonPreviewFooterHeight() int {
	if m.hasStatus() {
		return 3
	}
	return 2
}
func (m model) footer(width int) []string {
	p := m.palette()
	lines := []string{"", p.muted.Render(m.detail(width))}
	if m.hasStatus() {
		lines = append(lines, m.status(width))
	}
	return lines
}
func (m model) retentionLabel(seconds int64) string {
	t := m.locale().Text
	if seconds == 0 {
		return t("never")
	}
	for _, unit := range []struct {
		seconds          int64
		singular, plural string
	}{{86400, "day", "days"}, {3600, "hour", "hours"}, {60, "minute", "minutes"}, {1, "second", "seconds"}} {
		if seconds%unit.seconds == 0 {
			count := seconds / unit.seconds
			label := unit.plural
			if count == 1 {
				label = unit.singular
			}
			return fmt.Sprintf("%d %s", count, t(label))
		}
	}
	return ""
}
func (m model) settingsView(width int) []string {
	l := m.locale()
	t := l.Text
	p := m.palette()
	language := config.LanguageName(m.draft.Language)
	if m.draft.Language == "auto" {
		language = t("auto")
	}
	onOff := func(v bool) string {
		if v {
			return t("on")
		}
		return t("off")
	}
	options := make([][2]string, 0, m.settingsCount())
	options = append(options,
		[2]string{t("language"), language},
		[2]string{t("interval"), m.retentionLabel(int64(m.draft.RefreshSeconds))},
		[2]string{t("resources"), onOff(m.draft.ShowResources)},
		[2]string{t("show_preview"), onOff(m.draft.ShowPreview)},
		[2]string{t("show_tmux"), onOff(m.draft.ShowTmux)},
		[2]string{t("switch_limit"), config.FormatBurstLimit(m.draft.SwitchLimitKB)},
		[2]string{t("burst_limit"), config.FormatBurstLimit(m.draft.BurstLimitKB)},
		[2]string{t("mouse"), onOff(m.draft.Mouse)},
	)
	for _, plugin := range m.allPlugins {
		options = append(options, [2]string{
			t("plugin_setting") + " · " + safe(plugin.DisplayTitle(l.Language)),
			onOff(m.draft.PluginEnabled(plugin.ID)),
		})
	}
	version := t("version") + "  v" + strings.TrimPrefix(m.version, "v")
	lines := []string{m.header(width), "", m.tabs(width), p.rule(width), p.muted.Render(version), ""}
	labelWidth := min(24, max(10, width/2))
	valueWidth := max(1, width-labelWidth-3)
	visible := max(1, m.height-len(lines)-2)
	start := 0
	if m.settingsEditing {
		start = max(0, m.settingRow-visible+1)
	}
	for i := start; i < min(len(options), start+visible); i++ {
		option := options[i]
		line := fit(option[0], labelWidth) + " " + fit("‹ "+option[1]+" ›", valueWidth)
		lines = append(lines, p.listChoice(fit(line, max(1, width-2)), m.settingsEditing && i == m.settingRow))
	}
	lines = append(lines, m.status(width))
	return lines
}
func (m model) helpView(width int) []string {
	t := m.locale().Text
	p := m.palette()
	lines := []string{m.header(width), "", p.accent.Bold(true).Render(t("keyboard_help")), p.rule(width)}
	keyCol := min(18, max(12, width/3))
	addSection := func(title string, bindings [][2]string) {
		lines = append(lines, p.muted.Render(title))
		for _, b := range bindings {
			lines = append(lines, "  "+p.accent.Render(fit(b[0], keyCol))+"  "+b[1])
		}
	}
	addSection(t("help_section_session"), [][2]string{
		{"Ctrl+Q / F12", t("help_detach")},
		{"Ctrl+B Tab / l", t("help_switch_prev")},
		{"Ctrl+B e / F11", t("help_expand")},
		{"Ctrl+B Ctrl+B", t("help_passthrough")},
	})
	lines = append(lines, "")
	addSection(t("help_section_list"), [][2]string{
		{"Enter / H", t("help_enter") + " / " + t("open_full_history")},
		{"↑/↓ · Tab", t("select") + " / " + t("tabs")},
		{"[ / ]", t("help_scroll_preview")},
		{"n", t("new")},
		{"g", t("move_to_group")},
		{"Ctrl+F", t("search_sessions")},
		{"s", t("stop_action")},
		{"Shift+↑ / ↓", t("move_session")},
		{"F2 / e", t("rename")},
		{"c", t("connection_modes")},
		{"r / F5 · ,", t("refresh") + " / " + t("settings")},
		{"q / Ctrl+C", t("quit")},
	})
	return lines
}

func (m model) connectionView(width int) []string {
	t, p := m.locale().Text, m.palette()
	suffix := " [" + m.shortID(m.target) + "]"
	name := ansi.Truncate(safe(m.targetName), max(1, width-ansi.StringWidth(suffix)), "…") + suffix
	lines := []string{m.header(width), "", p.accent.Bold(true).Render(t("connection_modes")), name, ""}
	if m.mode == "takeover" {
		return append(lines, t("takeover_prompt"), t("takeover_hint"))
	}
	for i, mode := range connectionModes {
		line := t("mode_"+mode) + " · " + t("desc_"+mode)
		lines = append(lines, p.listChoice(fit(line, max(1, width-2)), i == m.connectChoice))
	}
	return append(lines, "", m.status(width))
}

func (m model) View() tea.View {
	if m.quitting && !(m.syncOutput && m.selected.Kind != "") {
		view := tea.NewView("")
		view.AltScreen = true
		return view
	}
	width := max(1, m.width)
	t := m.locale().Text
	p := m.palette()
	var lines []string
	if m.tooSmall() {
		lines = []string{m.header(width), t("small_window"), "q " + t("quit")}
	} else if m.mode == "help" {
		lines = m.helpView(width)
	} else if m.mode == "search" {
		lines = m.searchView(width)
	} else if m.mode == "connect" {
		lines = m.connectionView(width)
	} else if m.tab == m.settingsTab() {
		lines = m.settingsView(width)
	} else if plugin, ok := m.currentPlugin(); ok {
		lines = m.pluginView(width, plugin)
	} else if m.previewVisible() && m.ready && len(m.sessionEntries()) > 0 {
		lines = m.sessionsWithPreview(width)
	} else {
		compact := m.height < 18
		lines = []string{m.header(width), "", m.tabs(width), p.rule(width)}
		entries := m.sessionEntries()
		footer := m.footer(width)
		headerExtra := 0
		if !compact {
			headerExtra = 1
		}
		bodyHeight := max(1, m.height-len(lines)-headerExtra-len(footer))
		visible := bodyHeight
		hasScroll := m.ready && len(entries) > visible && width >= 20
		rowWidth := width
		if hasScroll {
			rowWidth = width - 2
		}
		c := m.columns(max(1, rowWidth-2))
		if !compact {
			lines = append(lines, m.columnHeader(c))
		}
		cursor := m.cursors[tabRunning]
		start := max(0, cursor-visible+1)
		drawn := 0
		if !m.ready {
			lines = append(lines, t("loading"))
			drawn = 1
		} else if len(entries) == 0 {
			lines = append(lines, t("empty_running"))
			drawn = 1
		} else {
			for i := start; i < min(len(entries), start+visible); i++ {
				selected := i == cursor
				var rowLine string
				if hasScroll {
					if selected {
						rowLine = p.selection.Render(fit("› "+m.entryText(entries[i], c), rowWidth) + " " + m.scrollbarChar(drawn, visible, len(entries), start))
					} else {
						rowLine = fit(p.card(m.entryText(entries[i], c), rowWidth, false), rowWidth) + " " + m.scrollbarGlyph(drawn, visible, len(entries), start)
					}
				} else {
					rowLine = p.card(m.entryText(entries[i], c), rowWidth, selected)
				}
				lines = append(lines, rowLine)
				drawn++
			}
		}
		for drawn < bodyHeight {
			lines = append(lines, "")
			drawn++
		}
		lines = append(lines, footer...)
	}
	// Cell-aware clipping bounds CJK names, ANSI styles and tiny terminal sizes.
	if len(lines) > m.height {
		lines = lines[:m.height]
	}
	for i, line := range lines {
		lines[i] = ansi.Truncate(line, width, "…")
	}
	content := strings.Join(lines, "\n")
	if m.hasDialog() && !m.tooSmall() {
		content = m.dialog(content)
	}
	view := tea.NewView(content)
	view.AltScreen = true
	if !m.tooSmall() && m.settings.Mouse {
		view.MouseMode = tea.MouseModeCellMotion
	}
	return view
}
