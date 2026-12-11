package tui

import (
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/raywcm/taskdock/internal/config"
	"github.com/raywcm/taskdock/internal/ipc"
	"github.com/raywcm/taskdock/internal/task"
	"github.com/raywcm/taskdock/internal/terminal"
)

type palette struct {
	accent, muted lipgloss.Style
	colorMode     string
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
	return p.choice(label, selected)
}

func (m model) palette() palette {
	settings := m.settings
	if m.mode == "settings" {
		settings = m.draft
	}
	mode := terminal.ResolveColorMode(settings.ColorMode, m.background)
	return palette{accent: lipgloss.NewStyle().Foreground(terminal.TerminalAccent(mode)), muted: lipgloss.NewStyle().Faint(true), colorMode: mode}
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
		return ansi.Truncate(p.arrow(labels[m.tab], true), width, "")
	}
	gap := " "
	countSpace := width - occupied - 3*(n-1) - 2
	if occupied+(n-1) > width {
		labelWidth := (width - 2*n - (n - 1)) / n
		for i, label := range labels {
			labels[i] = ansi.Truncate(label, labelWidth, "…")
		}
	} else if countSpace >= 2 {
		live := strconv.Itoa(len(m.rows(tabRunning)))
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
func (m model) rowText(r task.Record, c columns) string {
	marker := "○"
	if active(r) {
		marker = "●"
	}
	if r.Health == "unreachable" {
		marker = "!"
	}
	cpu, mem := "—", "—"
	if r.Resources != nil {
		mem = memory(r.Resources.MemoryBytes)
		if r.Resources.CPUAvailable {
			cpu = fmt.Sprintf("%.1f%%", r.Resources.CPUPercent)
		} else {
			cpu = "…"
		}
	}
	return c.render(marker+" "+safe(r.Spec.Name), m.shortID(r.Spec.ID), duration(elapsed(r, m.now)), cpu, mem)
}
func (m model) showResourcesNow() bool {
	return m.settings.ShowResources && m.width >= 78 && m.height >= 18
}
func (m model) columns(width int) columns {
	c := layout(width, m.showResourcesNow())
	if c.id > 0 {
		longest := c.id
		for _, r := range m.tasks {
			longest = max(longest, len(m.shortID(r.Spec.ID)))
		}
		c.name = max(1, c.name-(longest-c.id))
		c.id = longest
	}
	return c
}
func (p palette) card(line string, width int, selected bool) string {
	return fit(p.arrow(line, selected), width)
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
	case m.mode == "new" || m.mode == "rename":
		hint, compact = t("edit_hint"), "Enter Esc"
	case m.hasDialog():
		hint, compact = t("confirm_hint"), "Enter Esc"
	case m.tab == m.settingsTab():
		hint, compact = t("settings_tab_hint"), "←→ Enter Esc"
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
			hint, compact = t("plugin_preview_hint"), "←→ Enter q"
		}
	}
	if hint != "" {
		if ansi.StringWidth(hint) <= width {
			return p.muted.Render(hint)
		}
		return p.muted.Render(ansi.Truncate(compact, width, "…"))
	}
	bindings := [][2]string{{"←→", t("tabs_short")}, {"↑↓", t("select")}, {"Enter", t("attach")}, {"n", t("new")}, {"Ctrl+F", t("search_sessions")}, {"?", t("help")}, {"q", t("quit")}}
	items := []string{}
	for _, binding := range bindings {
		items = append(items, p.accent.Render(binding[0])+" "+p.muted.Render(binding[1]))
	}
	line := strings.Join(items, " ")
	if ansi.StringWidth(line) <= width {
		return line
	}
	for _, compact := range []string{"←→ ↑↓ Enter n Ctrl+F ? q", "Enter n Ctrl+F ? q", "? q"} {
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
	command := ""
	if len(r.Spec.Command) > 0 {
		command = safe(filepath.Base(r.Spec.Command[0]))
	}
	line := safe(r.Spec.Name) + " · " + m.locale().Text(state) + " · " + command + " · " + displayPath(r.Spec.Dir)
	if r.Runtime != nil && r.Runtime.ExitCode != nil {
		line += fmt.Sprintf(" · %s %d", m.locale().Text("exit_code"), *r.Runtime.ExitCode)
	}
	position := fmt.Sprintf("%d / %d", m.cursors[tabRunning]+1, len(m.rows(m.tab)))
	if width > ansi.StringWidth(position)+8 {
		return fit(line, width-ansi.StringWidth(position)-2) + "  " + position
	}
	return ansi.Truncate(line, width, "…")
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
	if len(m.stopping) > 0 {
		return ansi.Truncate(m.locale().Text("stopping")+"…", width, "…")
	}
	return ""
}
func (m model) footer(width int) []string {
	p := m.palette()
	lines := []string{"", p.muted.Render(m.detail(width)), m.status(width)}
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
		[2]string{t("color_mode"), t(m.draft.ColorMode)},
		[2]string{t("interval"), m.retentionLabel(int64(m.draft.RefreshSeconds))},
		[2]string{t("resources"), onOff(m.draft.ShowResources)},
		[2]string{t("show_preview"), onOff(m.draft.ShowPreview)},
		[2]string{t("switch_limit"), config.FormatBurstLimit(m.draft.SwitchLimitKB)},
		[2]string{t("burst_limit"), config.FormatBurstLimit(m.draft.BurstLimitKB)},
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
		{"Ctrl+B e / F11", t("help_expand")},
		{"Ctrl+B Ctrl+B", t("help_passthrough")},
	})
	lines = append(lines, "")
	addSection(t("help_section_list"), [][2]string{
		{"Enter", t("help_enter")},
		{"↑ / ↓", t("select")},
		{"← / →", t("tabs")},
		{"n", t("new")},
		{"Ctrl+F", t("search_sessions")},
		{"s", t("stop_action")},
		{"H", t("open_full_history")},
		{"Shift+↑ / ↓", t("move_session")},
		{"F2 / e", t("rename")},
		{"c", t("connection_modes")},
		{",", t("settings")},
		{"r / F5", t("refresh")},
		{"q / Esc", t("quit")},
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
		lines = append(lines, p.listChoice(line, i == m.connectChoice))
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
	} else if m.previewVisible() && m.ready && len(m.rows(tabRunning)) > 0 {
		lines = m.sessionsWithPreview(width)
	} else {
		compact := m.height < 18
		lines = []string{m.header(width), "", m.tabs(width), p.rule(width)}
		c := m.columns(max(1, width-2))
		if !compact {
			lines = append(lines, "  "+p.muted.Render(c.render(t("session"), t("id"), t("uptime"), t("cpu"), t("memory"))))
		}
		rows := m.rows(m.tab)
		footer := m.footer(width)
		bodyHeight := max(1, m.height-len(lines)-len(footer))
		visible := bodyHeight
		cursor := m.cursors[tabRunning]
		start := max(0, cursor-visible+1)
		drawn := 0
		if !m.ready {
			lines = append(lines, t("loading"))
			drawn = 1
		} else if len(rows) == 0 {
			lines = append(lines, t("empty_running"))
			drawn = 1
		} else {
			for i := start; i < min(len(rows), start+visible); i++ {
				lines = append(lines, p.card(m.rowText(rows[i], c), width, i == cursor))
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
	return view
}
