package tui

import (
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/raywcm/taskdock/internal/task"
)

type checkedName struct {
	kind, name, suggested string
	err                   error
}

func (m model) submitName(kind, name string) (tea.Model, tea.Cmd) {
	m.nameKind = kind
	if kind == "new" {
		if g, _, ok := splitSessionGroup(name); ok {
			m.setCollapsed(task.ID(groupIDPrefix+g), false)
		} else if trimmed := strings.TrimSuffix(name, "/"); trimmed != name && strings.TrimSpace(trimmed) != "" {
			m.setCollapsed(task.ID(groupIDPrefix+trimmed), false)
		}
		m.selected = Selection{Kind: "new", Name: name, Dir: m.newDir, State: m.state()}
		return m.quit()
	}
	id := m.target
	m.mode = ""
	m.busy = true
	m.setInputValue(name)
	m.input.Blur()
	if isTmuxID(id) {
		target := m.targetTmux
		if target == "" {
			target = m.targetName
		}
		return m, func() tea.Msg { return changed{m.catalog.RenameTmuxSession(m.ctx, target, name)} }
	}
	if g, _, ok := splitSessionGroup(name); ok {
		m.setCollapsed(task.ID(groupIDPrefix+g), false)
	}
	m.initial = id
	return m, func() tea.Msg { return changed{m.catalog.Rename(m.ctx, string(id), name)} }
}

// Confirmation defaults to Cancel. Only y, or selecting the action and pressing
// Enter, accepts it. Typing other unrelated keys cancels without side effects.
func (m *model) confirmKey(key string) (yes, done bool) {
	switch key {
	case "left", "right", "tab", "shift+tab":
		m.confirmChoice = 1 - m.confirmChoice
		return false, false
	case "y":
		return true, true
	case "enter":
		return m.confirmChoice == 1, true
	default:
		return false, true
	}
}
