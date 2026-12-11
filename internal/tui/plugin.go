package tui

import (
	"context"
	"fmt"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/raywcm/taskdock/internal/config"
	"github.com/raywcm/taskdock/internal/protocol"
	"github.com/raywcm/taskdock/internal/service"
)

type pluginInit struct{}

type pluginOpened struct {
	gen     uint64
	id      string
	session service.PluginSession
	err     error
}

type pluginFrame struct {
	gen   uint64
	id    string
	frame protocol.PreviewMessage
	ok    bool
}

func (m model) activePlugins() []config.Plugin {
	if len(m.allPlugins) == 0 {
		return nil
	}
	settings := m.settings
	if m.mode == "settings" {
		settings = m.draft
	}
	out := make([]config.Plugin, 0, len(m.allPlugins))
	for _, p := range m.allPlugins {
		if settings.PluginEnabled(p.ID) {
			out = append(out, p)
		}
	}
	return out
}

func (m model) settingsTab() int { return tabPluginStart + len(m.activePlugins()) }

func (m model) tabTotal() int { return m.settingsTab() + 1 }

func (m model) settingsCount() int { return baseSettingsCount + len(m.allPlugins) }

func (m model) pluginAt(tab int) (config.Plugin, bool) {
	plugins := m.activePlugins()
	idx := tab - tabPluginStart
	if idx < 0 || idx >= len(plugins) {
		return config.Plugin{}, false
	}
	return plugins[idx], true
}

func (m model) currentPlugin() (config.Plugin, bool) {
	return m.pluginAt(m.tab)
}

func (m model) tabStateName(tab int) string {
	if tab == tabRunning {
		return "running"
	}
	if p, ok := m.pluginAt(tab); ok {
		return "plugin:" + p.ID
	}
	return "settings"
}

func (m model) pluginBodyHeight() int {
	// 4 top chrome rows (header, blank, tabs, rule) + 1 bottom status row.
	return max(0, m.height-5)
}

func (m *model) stopPluginSession() {
	if m.pluginSession != nil {
		_ = m.pluginSession.Close()
		m.pluginSession = nil
	}
	if m.pluginCancel != nil {
		m.pluginCancel()
		m.pluginCancel = nil
	}
	m.pluginCh = nil
	m.pluginID = ""
	m.pluginCols = 0
	m.pluginRows = 0
	m.pluginMode = ""
	m.pluginFocused = false
	m.pluginLoading = false
	m.pluginErr = nil
	m.pluginGen++
}

func (m *model) reconcilePluginSession() tea.Cmd {
	plugin, ok := m.currentPlugin()
	if !ok || m.quitting || m.mode == "help" || m.mode == "search" {
		if m.pluginSession != nil || m.pluginCancel != nil || m.pluginID != "" {
			m.stopPluginSession()
		}
		return nil
	}
	rows := m.pluginBodyHeight()
	cols := max(1, m.width)
	colorMode := m.palette().colorMode
	if rows <= 0 {
		if m.pluginSession != nil || m.pluginCancel != nil || m.pluginID != "" {
			m.stopPluginSession()
		}
		return nil
	}
	// Resize in-place if the same plugin session is already running with matching color mode.
	if m.pluginID == plugin.ID && m.pluginMode == colorMode && m.pluginCancel != nil {
		if m.pluginCols != cols || m.pluginRows != rows {
			m.pluginCols = cols
			m.pluginRows = rows
			if m.pluginSession != nil {
				sess := m.pluginSession
				return func() tea.Msg {
					_ = sess.Resize(cols, rows)
					return nil
				}
			}
		}
		return nil
	}

	if m.pluginSession != nil {
		_ = m.pluginSession.Close()
		m.pluginSession = nil
	}
	if m.pluginCancel != nil {
		m.pluginCancel()
		m.pluginCancel = nil
	}
	m.pluginCh = nil
	m.pluginGen++
	m.pluginID = plugin.ID
	m.pluginCols = cols
	m.pluginRows = rows
	m.pluginMode = colorMode
	m.pluginErr = nil
	_, cached := m.pluginLines[plugin.ID]
	m.pluginLoading = !cached

	baseCtx := m.ctx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	pctx, cancel := context.WithCancel(baseCtx)
	m.pluginCancel = cancel
	gen := m.pluginGen
	catalog := m.catalog
	bg := m.background
	return func() tea.Msg {
		sess, err := catalog.OpenPluginSession(pctx, plugin, cols, rows, colorMode, bg)
		return pluginOpened{gen: gen, id: plugin.ID, session: sess, err: err}
	}
}

func waitPluginFrame(gen uint64, id string, ch <-chan protocol.PreviewMessage) tea.Cmd {
	if ch == nil {
		return nil
	}
	return func() tea.Msg {
		frame, ok := <-ch
		return pluginFrame{gen: gen, id: id, frame: frame, ok: ok}
	}
}

func (m model) pluginView(width int, plugin config.Plugin) []string {
	t, p := m.locale().Text, m.palette()
	rule := p.rule(width)
	if m.pluginFocused {
		rule = p.accent.Render(rule)
	}
	lines := []string{m.header(width), "", m.tabs(width), rule}
	bodyHeight := m.pluginBodyHeight()
	cached := m.pluginLines[plugin.ID]
	if bodyHeight > 0 {
		switch {
		case m.pluginErr != nil && len(cached) == 0:
			lines = append(lines, p.muted.Render(ansi.Truncate(t("plugin_unavailable")+": "+safe(m.pluginErr.Error()), width, "…")))
			for i := 1; i < bodyHeight; i++ {
				lines = append(lines, "")
			}
		case m.pluginLoading && len(cached) == 0:
			lines = append(lines, p.muted.Render(ansi.Truncate(t("plugin_loading"), width, "…")))
			for i := 1; i < bodyHeight; i++ {
				lines = append(lines, "")
			}
		default:
			count := min(len(cached), bodyHeight)
			for i := 0; i < count; i++ {
				lines = append(lines, sanitizePreviewLine(cached[i], width))
			}
			for i := count; i < bodyHeight; i++ {
				lines = append(lines, "")
			}
		}
	}
	lines = append(lines, m.status(width))
	return lines
}

// encodeKeyPress translates a Bubble Tea v2 KeyPressMsg into terminal input
// bytes suitable for writing directly to an embedded plugin PTY.
func encodeKeyPress(msg tea.KeyPressMsg) []byte {
	k := msg.Key()
	mod := 1
	if k.Mod&tea.ModShift != 0 {
		mod += 1
	}
	if k.Mod&tea.ModAlt != 0 {
		mod += 2
	}
	if k.Mod&tea.ModCtrl != 0 {
		mod += 4
	}
	csiMod := func(final byte) []byte {
		if mod == 1 {
			return []byte{'\x1b', '[', final}
		}
		return []byte(fmt.Sprintf("\x1b[1;%d%c", mod, final))
	}
	tildeMod := func(num int) []byte {
		if mod == 1 {
			return []byte(fmt.Sprintf("\x1b[%d~", num))
		}
		return []byte(fmt.Sprintf("\x1b[%d;%d~", num, mod))
	}

	switch k.Code {
	case tea.KeyEnter:
		return []byte{'\r'}
	case tea.KeyTab:
		if k.Mod&tea.ModShift != 0 {
			return []byte("\x1b[Z")
		}
		return []byte{'\t'}
	case tea.KeyBackspace:
		return []byte{'\x7f'}
	case tea.KeySpace:
		if k.Mod&tea.ModCtrl != 0 {
			return []byte{0}
		}
		return []byte{' '}
	case tea.KeyUp:
		return csiMod('A')
	case tea.KeyDown:
		return csiMod('B')
	case tea.KeyRight:
		return csiMod('C')
	case tea.KeyLeft:
		return csiMod('D')
	case tea.KeyHome:
		return csiMod('H')
	case tea.KeyEnd:
		return csiMod('F')
	case tea.KeyInsert:
		return tildeMod(2)
	case tea.KeyDelete:
		return tildeMod(3)
	case tea.KeyPgUp:
		return tildeMod(5)
	case tea.KeyPgDown:
		return tildeMod(6)
	case tea.KeyF1:
		return []byte("\x1bOP")
	case tea.KeyF2:
		return []byte("\x1bOQ")
	case tea.KeyF3:
		return []byte("\x1bOR")
	case tea.KeyF4:
		return []byte("\x1bOS")
	case tea.KeyF5:
		return tildeMod(15)
	case tea.KeyF6:
		return tildeMod(17)
	case tea.KeyF7:
		return tildeMod(18)
	case tea.KeyF8:
		return tildeMod(19)
	case tea.KeyF9:
		return tildeMod(20)
	case tea.KeyF10:
		return tildeMod(21)
	case tea.KeyF11:
		return tildeMod(23)
	case tea.KeyF12:
		return tildeMod(24)
	}

	if k.Mod&tea.ModCtrl != 0 {
		code := k.Code
		if code >= 'a' && code <= 'z' {
			b := byte(code - 'a' + 1)
			if k.Mod&tea.ModAlt != 0 {
				return []byte{'\x1b', b}
			}
			return []byte{b}
		}
		if code >= 'A' && code <= 'Z' {
			b := byte(code - 'A' + 1)
			if k.Mod&tea.ModAlt != 0 {
				return []byte{'\x1b', b}
			}
			return []byte{b}
		}
	}

	if k.Text != "" {
		if k.Mod&tea.ModAlt != 0 {
			return append([]byte{'\x1b'}, []byte(k.Text)...)
		}
		return []byte(k.Text)
	}
	if k.Code > 0 && k.Code < utf8.MaxRune {
		var buf [utf8.UTFMax]byte
		n := utf8.EncodeRune(buf[:], k.Code)
		if k.Mod&tea.ModAlt != 0 {
			return append([]byte{'\x1b'}, buf[:n]...)
		}
		return append([]byte(nil), buf[:n]...)
	}
	return nil
}
