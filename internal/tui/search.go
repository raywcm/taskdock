package tui

import (
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/raywcm/taskdock/internal/task"
)

func (m *model) openSearch() tea.Cmd {
	m.mode = "search"
	m.searchCursor = 0
	m.input.SetValue("")
	m.input.SetWidth(max(4, min(68, m.width-12)))
	return m.input.Focus()
}

func (m model) searchRows() []sessionEntry {
	query := strings.Fields(strings.ToLower(m.input.Value()))
	all := m.searchEntries()
	rows := make([]sessionEntry, 0, len(all))
	for _, e := range all {
		r := e.record
		text := strings.ToLower(e.label + " " + r.Spec.Name + " " + string(e.id) + " " + sessionDir(r) + " " + sessionCommand(r) + " " + strings.Join(r.Spec.Command, " "))
		matches := true
		for _, word := range query {
			if !strings.Contains(text, word) {
				matches = false
				break
			}
		}
		if matches {
			rows = append(rows, e)
		}
	}
	return rows
}

func (m model) updateSearch(msg tea.Msg) (tea.Model, tea.Cmd) {
	if key, ok := msg.(tea.KeyPressMsg); ok {
		rows := m.searchRows()
		last := max(0, len(rows)-1)
		m.searchCursor = min(m.searchCursor, last)
		switch key.String() {
		case "ctrl+c":
			return m.quit()
		case "esc", "ctrl+f":
			m.mode = ""
			m.input.Blur()
			m.input.SetWidth(m.dialogInputWidth())
			return m, nil
		case "up", "down", "pgup", "pgdown", "ctrl+home", "ctrl+end":
			m.searchCursor = scrollRow(strings.TrimPrefix(key.String(), "ctrl+"), m.searchCursor, max(1, m.height-8), last)
			return m, nil
		case "ctrl+enter":
			return m, nil
		case "enter":
			if len(rows) == 0 {
				return m, nil
			}
			e := rows[m.searchCursor]
			m.mode = ""
			m.input.Blur()
			m.input.SetWidth(m.dialogInputWidth())
			if !m.isTaskTab(m.tab) {
				m.tab = m.lastTaskTab
			}
			m.lastTaskTab = m.tab
			// Uncollapse parent group or tmux session if hidden so cursor lands cleanly.
			if e.kind == entryTask {
				if g, _, ok := splitSessionGroup(e.record.Spec.Name); ok && m.collapsed != nil {
					delete(m.collapsed, task.ID(groupIDPrefix+g))
				}
			} else if e.kind == entryTmuxWindow {
				if sess, _, ok := strings.Cut(e.tmuxTarget, ":"); ok && m.collapsed != nil {
					delete(m.collapsed, task.ID(tmuxIDPrefix+sess))
				}
			}
			for i, entry := range m.sessionEntries() {
				if entry.id == e.id {
					m.cursors[tabRunning] = i
					break
				}
			}
			if e.kind == entryTmuxSession || e.kind == entryTmuxWindow {
				m.selected = Selection{Kind: "attach-tmux", ID: e.id, Name: e.tmuxTarget, State: m.state()}
			} else {
				m.selected = Selection{Kind: "attach", ID: e.record.Spec.ID, State: m.state()}
			}
			return m.quit()
		}
	}
	before := m.input.Value()
	var cmd tea.Cmd
	m.input, cmd = m.input.Update(msg)
	if m.input.Value() != before {
		m.searchCursor = 0
	}
	return m, cmd
}

func (m model) searchView(width int) []string {
	t, p := m.locale().Text, m.palette()
	rows := m.searchRows()
	count := len(rows)
	cursor := min(m.searchCursor, max(0, count-1))
	lines := []string{m.header(width), "", p.accent.Bold(true).Render(t("search_sessions")), m.input.View(), p.rule(width)}
	height := max(1, m.height-7)
	start := max(0, cursor-height+1)
	for i := start; i < min(count, start+height); i++ {
		e := rows[i]
		r := e.record
		state := t("stop")
		if active(r) {
			state = t("running")
		}
		label := fmt.Sprintf("%s [%s] · %s", safe(e.label), m.entryID(e), state)
		label = ansi.Truncate(label, max(1, width-4), "…")
		lines = append(lines, p.listChoice(label, i == cursor))
	}
	if count == 0 {
		lines = append(lines, t("search_empty"))
	}
	for len(lines) < m.height-2 {
		lines = append(lines, "")
	}
	position := 0
	if count > 0 {
		position = cursor + 1
	}
	lines = append(lines, p.muted.Render(fmt.Sprintf("%d / %d · %d %s", position, count, m.leafSessionCount(), t("sessions"))), "")
	return lines
}
