package tui

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/raywcm/taskdock/internal/terminal"
	"github.com/raywcm/taskdock/internal/tmux"
)

type panePreview struct {
	textViewport
	paneID, paneName string
}

type tmuxBrowser struct {
	panePreview
	cancel     context.CancelFunc
	sessions   []tmux.Session
	selected   string
	err        error
	loaded     bool
	generation uint64
}
type tmuxResult struct {
	panePreview
	generation uint64
	sessions   []tmux.Session
	err        error
}
type tmuxRefresh uint64

const (
	tmuxHeaderRows = 3
	tmuxFooterRows = 1
	tmuxChromeRows = tmuxHeaderRows + tmuxFooterRows
)

func (b tmuxBrowser) selectedIndex() int {
	return slices.IndexFunc(b.sessions, func(s tmux.Session) bool { return s.ID == b.selected })
}

func (m *model) loadTmux() tea.Cmd {
	m.tmux.generation++
	generation := m.tmux.generation
	if m.tmux.cancel != nil {
		m.tmux.cancel()
	}
	ctx, cancel := context.WithCancel(m.ctx)
	m.tmux.cancel = cancel
	selected := m.tmux.selected
	preview := m.mode == "tmux-view"
	return func() tea.Msg {
		server := tmux.Server{}
		result := tmuxResult{generation: generation}
		if preview {
			pane, err := server.Capture(ctx, tmux.Session{ID: selected})
			result.err = err
			if err == nil {
				result.panePreview = panePreview{
					paneID: pane.ID, paneName: pane.SessionName,
					textViewport: newTextViewport(strings.TrimRight(pane.Text, "\n")),
				}
			}
			// A failed capture can be transient. Leave the preview only if the
			// server confirms the selected session has actually disappeared.
			if result.err != nil && ctx.Err() == nil {
				sessions, err := server.List(ctx)
				if err == nil && !slices.ContainsFunc(sessions, func(s tmux.Session) bool { return s.ID == selected }) {
					result.sessions = sessions
					result.err = nil
				}
			}
		} else {
			result.sessions, result.err = server.List(ctx)
		}
		return result
	}
}

func (m model) updateTmux(result tmuxResult) (tea.Model, tea.Cmd) {
	if result.generation != m.tmux.generation || (m.tab != tabTmux && m.mode != "tmux" && m.mode != "tmux-view") {
		return m, nil
	}
	if result.sessions != nil && m.mode == "tmux-view" {
		m.mode = ""
	}
	m.tmux.loaded = true
	m.tmux.err = result.err
	if m.mode != "tmux-view" {
		m.tmux.panePreview = panePreview{}
		m.tmux.sessions = result.sessions
		if m.tmux.selectedIndex() < 0 {
			m.tmux.selected = ""
			if len(result.sessions) > 0 {
				m.tmux.selected = result.sessions[0].ID
			}
		}
	} else if result.err == nil {
		height := max(1, m.height-tmuxChromeRows)
		result.y = result.bottom(height)
		if m.tmux.paneID == result.paneID {
			result.x = m.tmux.x
			if m.tmux.y != m.tmux.bottom(height) {
				result.y = m.tmux.y
			}
		}
		result.clamp(m.width-4, height)
		m.tmux.panePreview = result.panePreview
	}
	return m, tea.Tick(time.Second, func(time.Time) tea.Msg { return tmuxRefresh(result.generation) })
}

func (m *model) closeTmux() {
	if m.tmux.cancel != nil {
		m.tmux.cancel()
		m.tmux.cancel = nil
	}
	m.tmux.generation++
}

func (m model) tmuxTabKey(k string) (tea.Model, tea.Cmd) {
	switch k {
	case "ctrl+c", "q":
		return m.quit()
	case "esc", "ctrl+q", "f12":
		m.selectTab(tabRunning)
		return m, nil
	case "left", "shift+tab":
		m.selectTab(m.tab - 1)
		return m, nil
	case "right", "tab":
		m.selectTab(m.tab + 1)
		return m, nil
	case "f5", "r":
		m.tmux.loaded = false
		m.tmux.err = nil
		return m, m.loadTmux()
	case ",":
		m.selectTab(tabSettings)
		m.settingsEditing = true
		m.settingRow = 0
		return m, nil
	case "f1", "?":
		m.mode = "help"
		return m, nil
	case "enter":
		if m.tmux.loaded && m.tmux.selected != "" {
			m.mode = "tmux-view"
			m.tmux.loaded = false
			m.tmux.err = nil
			return m, m.loadTmux()
		}
	case "up", "down", "k", "j", "pgup", "pgdown", "home", "end":
		height := max(1, m.height-7)
		if i := m.tmux.selectedIndex(); i >= 0 {
			i = scrollRow(k, i, height, len(m.tmux.sessions)-1)
			m.tmux.selected = m.tmux.sessions[i].ID
		}
	}
	return m, nil
}

func (m model) tmuxKey(k string) (tea.Model, tea.Cmd) {
	switch k {
	case "ctrl+c":
		return m.quit()
	case "q", "esc", "ctrl+q", "f12":
		m.closeTmux()
		if m.mode == "tmux-view" {
			m.mode = ""
			m.tmux.loaded = false
			m.tmux.err = nil
			return m, m.loadTmux()
		}
		m.mode = ""
		return m, nil
	case "f5", "r":
		return m, m.loadTmux()
	case "enter":
		if m.mode == "tmux" && m.tmux.loaded && m.tmux.selected != "" {
			m.mode = "tmux-view"
			m.tmux.loaded = false
			m.tmux.err = nil
			return m, m.loadTmux()
		}
	case "up", "down", "k", "j", "pgup", "pgdown", "home", "end", "left", "right", "h", "l":
		height := max(1, m.height-tmuxChromeRows)
		if m.mode == "tmux-view" {
			m.tmux.scroll(k, m.width-4, height)
		} else if i := m.tmux.selectedIndex(); i >= 0 {
			i = scrollRow(k, i, height, len(m.tmux.sessions)-1)
			m.tmux.selected = m.tmux.sessions[i].ID
		}
	}
	return m, nil
}

func padFooter(lines []string, height int, footer ...string) []string {
	for len(lines) < height-len(footer) {
		lines = append(lines, "")
	}
	return append(lines, footer...)
}

func (m model) tmuxStatusBar(width int) string {
	t := m.locale().Text
	left := "[tmux]"
	if m.tmux.paneName != "" {
		left += " " + safe(m.tmux.paneName)
	}
	left += " · " + t("mode_readonly")
	if m.err != nil {
		left = t("error") + ": " + safe(m.err.Error())
	}
	right := t("detach_hint")
	bar := ""
	if width > ansi.StringWidth(right)+8 {
		bar = fit(left, width-ansi.StringWidth(right)-2) + "  " + right
	} else if short := "[tmux] · Ctrl+Q/F12/Esc"; ansi.StringWidth(short) <= width {
		bar = short
	} else {
		bar = ansi.Truncate(left, width, "…")
	}
	return terminal.StatusBarStyle(m.settings, m.background) + fit(bar, width) + "\x1b[0m"
}

func (m model) tmuxTabFooter(width int) []string {
	p := m.palette()
	detail := ""
	if i := m.tmux.selectedIndex(); i >= 0 && i < len(m.tmux.sessions) {
		s := m.tmux.sessions[i]
		line := safe(s.Name) + " · tmux · " + s.ID
		pos := fmt.Sprintf("%d / %d", i+1, len(m.tmux.sessions))
		if width > ansi.StringWidth(pos)+8 {
			detail = fit(line, width-ansi.StringWidth(pos)-2) + "  " + pos
		} else {
			detail = ansi.Truncate(line, width, "…")
		}
	}
	return []string{"", p.muted.Render(detail), m.status(width)}
}

func (m model) tmuxTabView(width int) []string {
	t, p := m.locale().Text, m.palette()
	lines := []string{m.header(width)}
	if m.height >= 12 {
		lines = append(lines, "")
	}
	lines = append(lines, m.tabs(width), p.rule(width))
	footer := m.tmuxTabFooter(width)
	if m.tmux.err != nil {
		lines = append(lines, p.muted.Render(safe(m.tmux.err.Error())))
		return padFooter(lines, m.height, footer...)
	}
	if !m.tmux.loaded {
		lines = append(lines, p.muted.Render(t("loading")))
		return padFooter(lines, m.height, footer...)
	}
	if len(m.tmux.sessions) == 0 {
		lines = append(lines, p.muted.Render(t("empty_tmux")))
		return padFooter(lines, m.height, footer...)
	}
	available := max(1, m.height-len(lines)-len(footer))
	start := max(0, m.tmux.selectedIndex()-available+1)
	for _, s := range m.tmux.sessions[start:min(len(m.tmux.sessions), start+available)] {
		label := p.arrow(safe(s.Name)+"  "+s.ID, s.ID == m.tmux.selected)
		lines = append(lines, ansi.Truncate(label, width, "…"))
	}
	return padFooter(lines, m.height, footer...)
}

func (m model) tmuxLines(width int) []string {
	t, p := m.locale().Text, m.palette()
	lines := []string{"tmux  ·  " + t("mode_readonly"), "↑↓  PgUp/PgDn  Enter  F5  Ctrl+Q/Esc", ""}
	if m.mode == "tmux-view" {
		lines[1] = "↑↓ ←→  PgUp/PgDn  Home/End  F5  Ctrl+Q/F12/Esc"
		if m.tmux.paneName != "" {
			lines[0] += "  ·  " + safe(m.tmux.paneName)
		}
	}
	footer := m.tmuxStatusBar(width)
	if m.tmux.err != nil {
		lines = append(lines, safe(m.tmux.err.Error()))
		return padFooter(lines, m.height, footer)
	}
	if !m.tmux.loaded {
		lines = append(lines, t("loading"))
		return padFooter(lines, m.height, footer)
	}
	available := max(1, m.height-len(lines)-tmuxFooterRows)
	if m.mode == "tmux-view" {
		start := min(m.tmux.y, m.tmux.bottom(available))
		for _, line := range m.tmux.lines[start:min(len(m.tmux.lines), start+available)] {
			lines = append(lines, ansi.Cut(line, m.tmux.x, m.tmux.x+width))
		}
		return padFooter(lines, m.height, footer)
	}
	if len(m.tmux.sessions) == 0 {
		lines = append(lines, t("empty_tmux"))
		return padFooter(lines, m.height, footer)
	}
	start := max(0, m.tmux.selectedIndex()-available+1)
	for _, s := range m.tmux.sessions[start:min(len(m.tmux.sessions), start+available)] {
		label := p.arrow(safe(s.Name)+"  "+s.ID, s.ID == m.tmux.selected)
		lines = append(lines, ansi.Truncate(label, width, "…"))
	}
	return padFooter(lines, m.height, footer)
}
