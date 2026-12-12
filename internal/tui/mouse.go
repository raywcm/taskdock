package tui

import (
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/raywcm/taskdock/internal/task"
)

// tabIndexAt maps a terminal X column on the tab bar row (Y == 2) to a tab index,
// mirroring the layout in model.tabs().
func (m model) tabIndexAt(width, x int) (int, bool) {
	l := m.locale()
	t := l.Text
	n := m.tabTotal()
	if n == 0 || x < 0 || x >= width {
		return 0, false
	}
	labels := make([]string, n)
	occupied := 2 * n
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
		return m.tab, true
	}
	gapW := 1
	countSpace := width - occupied - 3*(n-1) - 2
	if occupied+(n-1) > width {
		labelWidth := (width - 2*n - (n - 1)) / n
		for i, label := range labels {
			labels[i] = ansi.Truncate(label, labelWidth, "…")
		}
	} else if countSpace >= 2 {
		live := strconv.Itoa(m.leafSessionCount())
		if len(live) <= countSpace {
			gapW = 3
			labels[tabRunning] += " " + live
		}
	}
	curX := 0
	for i, label := range labels {
		tabW := 2 + ansi.StringWidth(label)
		if x >= curX && x < curX+tabW {
			return i, true
		}
		curX += tabW + gapW
	}
	return 0, false
}

func (m model) handleMouse(msg tea.MouseMsg) (tea.Model, tea.Cmd) {
	if m.quitting || m.tooSmall() {
		return m, nil
	}
	// When focused inside a plugin tab, tapping the top tab bar exits focus and
	// switches tabs (essential for touch clients like Termius); all other mouse
	// events in the plugin viewport forward directly as SGR 1006 sequences.
	if _, ok := m.currentPlugin(); ok && m.mode == "" && m.pluginFocused {
		if click, isClick := msg.(tea.MouseClickMsg); isClick && click.Button == tea.MouseLeft && click.Y == 2 {
			if idx, hit := m.tabIndexAt(max(1, m.width), click.X); hit {
				m.pluginFocused = false
				m.selectTab(idx)
				return m, nil
			}
		}
		if m.pluginSession != nil {
			if data := encodeMouseMsg(msg, 4, m.pluginBodyHeight(), max(1, m.width)); len(data) > 0 {
				sess := m.pluginSession
				return m, func() tea.Msg {
					_ = sess.Write(data)
					return nil
				}
			}
		}
		return m, nil
	}

	if !m.settings.Mouse {
		return m, nil
	}

	// Handle release/drag for touch-swiping the preview pane or dragging the list scrollbar.
	switch ev := msg.(type) {
	case tea.MouseReleaseMsg:
		m.previewDragActive = false
		m.listDragActive = false
		return m, nil
	case tea.MouseMotionMsg:
		if m.listDragActive && m.tab == tabRunning && m.mode == "" {
			m.scrubSessionScrollbar(ev.Y)
			return m, nil
		}
		if m.previewDragActive && m.tab == tabRunning && m.mode == "" && m.previewVisible() {
			if delta := ev.Y - m.previewDragY; delta != 0 {
				m.scrollPreview(delta)
				m.previewDragY = ev.Y
			}
		}
		return m, nil
	case tea.MouseWheelMsg:
		return m.handleMouseWheel(ev)
	case tea.MouseClickMsg:
		if ev.Button != tea.MouseLeft {
			return m, nil
		}
		return m.handleMouseClick(ev)
	}
	return m, nil
}

func (m model) handleMouseWheel(wheel tea.MouseWheelMsg) (tea.Model, tea.Cmd) {
	if !m.suppressScrollArrowsUntil.IsZero() && time.Now().Before(m.suppressScrollArrowsUntil) {
		return m, nil
	}
	switch {
	case m.mode == "group":
		opts := m.visibleGroupOptions()
		if len(opts) > 0 {
			cur := min(max(0, m.groupCursor), len(opts)-1)
			if wheel.Button == tea.MouseWheelUp {
				m.groupCursor = (cur + len(opts) - 1) % len(opts)
			} else if wheel.Button == tea.MouseWheelDown {
				m.groupCursor = (cur + 1) % len(opts)
			}
		}
	case m.mode == "settings":
		count := m.settingsCount()
		m.settingsEditing = true
		if wheel.Button == tea.MouseWheelUp {
			m.settingRow = (m.settingRow + count - 1) % count
		} else if wheel.Button == tea.MouseWheelDown {
			m.settingRow = (m.settingRow + 1) % count
		}
	case m.tab == tabRunning && m.mode == "":
		if m.previewVisible() {
			switch wheel.Button {
			case tea.MouseWheelUp:
				m.scrollPreview(3)
			case tea.MouseWheelDown:
				m.scrollPreview(-3)
			}
		} else if entries := m.sessionEntries(); len(entries) > 0 {
			prev := m.cursors[tabRunning]
			switch wheel.Button {
			case tea.MouseWheelUp:
				m.cursors[tabRunning] = max(0, prev-1)
			case tea.MouseWheelDown:
				m.cursors[tabRunning] = min(len(entries)-1, prev+1)
			}
			if m.cursors[tabRunning] != prev {
				m.previewOffset = 0
			}
		}
	}
	return m, nil
}

func (m model) handleMouseClick(click tea.MouseClickMsg) (tea.Model, tea.Cmd) {
	width := max(1, m.width)

	if m.mode == "help" {
		m.mode = ""
		if m.tab == m.settingsTab() {
			m.mode = "settings"
		}
		return m, nil
	}

	if m.hasDialog() {
		return m.handleDialogClick(click)
	}

	// Top tab bar (row 2) works across Sessions, Plugin tabs, and Settings.
	if click.Y == 2 && (m.mode == "" || m.mode == "settings") && !m.busy {
		if idx, hit := m.tabIndexAt(width, click.X); hit {
			m.selectTab(idx)
			return m, nil
		}
		return m, nil
	}

	// Unfocused plugin tab: tapping inside the plugin body focuses it and forwards the click.
	if _, ok := m.currentPlugin(); ok && m.mode == "" {
		bodyHeight := m.pluginBodyHeight()
		if click.Y >= 4 && click.Y < 4+bodyHeight {
			if m.pluginSession != nil {
				m.pluginFocused = true
				if data := encodeMouseMsg(click, 4, bodyHeight, width); len(data) > 0 {
					sess := m.pluginSession
					return m, func() tea.Msg {
						_ = sess.Write(data)
						return nil
					}
				}
			} else if m.pluginExited || m.pluginErr != nil {
				m.pluginExited = false
				m.pluginErr = nil
				m.pluginID = ""
			}
		}
		return m, nil
	}

	// Settings tab: tap a row to toggle/cycle, tap the status row to save unsaved changes.
	if m.mode == "settings" && !m.busy {
		const settingsTop = 6
		total := m.settingsCount()
		visible := max(1, m.height-settingsTop-2)
		start := 0
		if m.settingsEditing {
			start = max(0, m.settingRow-visible+1)
		}
		shown := min(total, visible)
		if click.Y >= settingsTop && click.Y < settingsTop+shown {
			idx := start + (click.Y - settingsTop)
			if idx >= 0 && idx < total {
				m.settingsEditing = true
				m.settingRow = idx
				m.message = ""
				m.err = nil
				m.adjustSetting(1)
				return m, nil
			}
		}
		statusY := settingsTop + shown
		if (click.Y == statusY || click.Y == m.height-1) && !m.draft.Equal(m.settings) {
			edit := m.draft.EditsFrom(m.settings)
			m.busy = true
			return m, func() tea.Msg {
				settings, err := m.catalog.UpdateSettings(m.ctx, edit)
				return saved{settings, err}
			}
		}
		return m, nil
	}

	// Sessions tab: tap row to select (or toggle group), tap selected row again to attach,
	// or start touch-drag scrolling inside the preview pane.
	if m.tab == tabRunning && m.mode == "" && !m.busy {
		entries := m.sessionEntries()
		if len(entries) == 0 {
			return m, nil
		}
		compact := m.height < 18
		listTop := 5
		if compact {
			listTop = 4
		}
		var visible int
		var dividerY int
		if m.previewVisible() {
			listHeight, _ := m.browseHeights()
			visible = max(1, listHeight)
			dividerY = listTop + listHeight
		} else {
			visible = max(1, m.height-listTop-m.nonPreviewFooterHeight())
			dividerY = m.height
		}
		start := max(0, m.cursors[tabRunning]-visible+1)
		if click.Y >= listTop && click.Y < listTop+visible {
			// Clicking or dragging the right-edge scrollbar scrubs through the session list.
			if len(entries) > visible && width >= 20 && click.X >= width-2 {
				m.listDragActive = true
				m.scrubSessionScrollbar(click.Y)
				return m, nil
			}
			idx := start + (click.Y - listTop)
			if idx >= 0 && idx < len(entries) {
				e := entries[idx]
				alreadySelected := idx == m.cursors[tabRunning]
				m.initial = ""
				m.cursors[tabRunning] = idx
				if !alreadySelected {
					m.previewOffset = 0
				}
				if isGroupHeader(e) {
					if m.collapsed == nil {
						m.collapsed = make(map[task.ID]bool)
					}
					m.collapsed[e.id] = !m.collapsed[e.id]
					m.cursors[tabRunning] = refreshedEntryCursor(m.sessionEntries(), e.id, m.cursors[tabRunning])
					return m, nil
				}
				if alreadySelected && active(e.record) {
					if e.kind == entryTmuxSession || e.kind == entryTmuxWindow {
						m.selected = Selection{Kind: "attach-tmux", ID: e.id, Name: e.tmuxTarget, State: m.state()}
						return m.quit()
					}
					m.selected = Selection{Kind: "attach", ID: e.record.Spec.ID, State: m.state()}
					return m.quit()
				}
				return m, nil
			}
		}
		if m.previewVisible() {
			_, previewContent := m.browseHeights()
			if click.Y >= dividerY && click.Y < dividerY+1+previewContent {
				if cur, ok := m.currentEntry(); ok && isGroupHeader(cur) && click.Y > dividerY {
					members := m.groupMembers(cur)
					if member, hit := m.groupMemberAtPreview(width, previewContent, click.X, click.Y-(dividerY+1), members); hit {
						// Expand group if collapsed and jump cursor directly to the clicked member!
						if m.collapsed != nil {
							delete(m.collapsed, cur.id)
						}
						for i, ent := range m.sessionEntries() {
							if ent.id == member.id {
								m.initial = ""
								m.cursors[tabRunning] = i
								m.previewOffset = 0
								return m, nil
							}
						}
					}
				}
				m.previewDragActive = true
				m.previewDragY = click.Y
			}
		}
	}
	return m, nil
}

func (m model) handleDialogClick(click tea.MouseClickMsg) (tea.Model, tea.Cmd) {
	if m.busy {
		return m, nil
	}
	p := m.palette()
	boxW := max(10, min(68, m.width-6))
	textWidth := max(6, boxW-6)
	body := m.dialogBody(textWidth, p)
	for i := range body {
		body[i] = ansi.Truncate(body[i], textWidth, "…")
	}
	boxStyle := lipgloss.NewStyle().Width(boxW).Padding(1, 2).Border(lipgloss.RoundedBorder())
	box := boxStyle.Render(strings.Join(body, "\n"))
	renderedW := lipgloss.Width(box)
	renderedH := lipgloss.Height(box)
	x0 := max(0, (m.width-renderedW)/2)
	y0 := max(0, (m.height-renderedH)/2)

	// Clicking outside a modal cancels it cleanly.
	if click.X < x0 || click.X >= x0+renderedW || click.Y < y0 || click.Y >= y0+renderedH {
		if m.mode == "group" || m.mode == "new" || m.mode == "rename" {
			m.input.Blur()
		}
		m.mode = m.idleMode()
		m.message = ""
		return m, nil
	}

	// Body lines start 2 rows inside the box (1 border + 1 vertical padding).
	bodyRow := click.Y - (y0 + 2)
	if m.mode == "group" {
		opts := m.visibleGroupOptions()
		const optionsTop = 3 // title, target, blank
		maxVisible := max(3, m.height-15)
		cursor := min(max(0, m.groupCursor), max(0, len(opts)-1))
		start := max(0, cursor-maxVisible+1)
		end := min(len(opts), start+maxVisible)
		idx := start + (bodyRow - optionsTop)
		if bodyRow >= optionsTop && idx >= start && idx < end {
			m.groupCursor = idx
			opt := opts[idx]
			m.input.Blur()
			switch opt.kind {
			case "create":
				return m.moveTargetToGroup(opt.name)
			case "none":
				return m.moveTargetToGroup("")
			default:
				if opt.current {
					m.mode = ""
					return m, nil
				}
				return m.moveTargetToGroup(opt.name)
			}
		}
		return m, nil
	}

	// Confirmation dialogs: [ Cancel ]   [ Action ] sits right above the hint line
	// (or stacked onto two lines when narrow). Match dialogBody's exact button bounds.
	if m.mode == "stop" || m.mode == "delete" || m.mode == "takeover" || m.mode == "name-conflict" {
		t := m.locale().Text
		action := t("stop_action")
		switch m.mode {
		case "delete":
			action = t("delete")
		case "takeover":
			action = t("mode_takeover")
		case "name-conflict":
			action = t("use_name")
		}
		cancelBtn := p.choice("[ "+t("cancel")+" ]", m.confirmChoice == 0)
		actionBtn := p.choice("[ "+action+" ]", m.confirmChoice == 1)
		stacked := ansi.StringWidth(cancelBtn+"   "+actionBtn) > textWidth
		if stacked {
			if bodyRow == len(body)-3 {
				return m.update(tea.KeyPressMsg{Code: tea.KeyEscape})
			}
			if bodyRow == len(body)-2 {
				return m.update(tea.KeyPressMsg{Code: 'y', Text: "y"})
			}
		} else if bodyRow == len(body)-2 {
			contentX := x0 + 3 // 1 border + 2 horizontal padding
			cancelW := ansi.StringWidth(cancelBtn)
			actionW := ansi.StringWidth(actionBtn)
			if click.X >= contentX && click.X < contentX+cancelW {
				return m.update(tea.KeyPressMsg{Code: tea.KeyEscape})
			}
			actionStart := contentX + cancelW + 3
			if click.X >= actionStart && click.X < actionStart+actionW {
				return m.update(tea.KeyPressMsg{Code: 'y', Text: "y"})
			}
		}
	}
	return m, nil
}

func (m *model) scrubSessionScrollbar(y int) {
	entries := m.sessionEntries()
	if len(entries) == 0 {
		return
	}
	compact := m.height < 18
	listTop := 5
	if compact {
		listTop = 4
	}
	var visible int
	if m.previewVisible() {
		listHeight, _ := m.browseHeights()
		visible = max(1, listHeight)
	} else {
		visible = max(1, m.height-listTop-m.nonPreviewFooterHeight())
	}
	if len(entries) <= visible {
		return
	}
	rel := max(0, min(visible-1, y-listTop))
	idx := 0
	if visible > 1 {
		idx = (rel*(len(entries)-1) + (visible-1)/2) / (visible - 1)
	}
	idx = max(0, min(len(entries)-1, idx))
	if idx != m.cursors[tabRunning] {
		m.initial = ""
		m.cursors[tabRunning] = idx
		m.previewOffset = 0
	}
}
