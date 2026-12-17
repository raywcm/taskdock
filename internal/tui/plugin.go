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
	cols    int
	rows    int
	session service.PluginSession
	err     error
}

type pluginFrame struct {
	gen   uint64
	id    string
	frame protocol.PreviewMessage
	ok    bool
}

type keptPlugin struct {
	session service.PluginSession
	cancel  context.CancelFunc
	ch      <-chan protocol.PreviewMessage
	cols    int
	rows    int
	mode    string
}

// PluginPool retains keep_alive plugin sessions across TUI <-> native attach
// transitions so plugins like metra keep their history unbroken while the user
// works inside sessions. Call Close when exiting tdock.
type PluginPool struct {
	kept  map[string]*keptPlugin
	lines map[string][]string
}

func NewPluginPool() *PluginPool {
	return &PluginPool{
		kept:  make(map[string]*keptPlugin),
		lines: make(map[string][]string),
	}
}

func (p *PluginPool) Close() {
	if p == nil {
		return
	}
	for id, kept := range p.kept {
		if kept != nil {
			if kept.session != nil {
				_ = kept.session.Close()
			}
			if kept.cancel != nil {
				kept.cancel()
			}
		}
		delete(p.kept, id)
	}
	clear(p.lines)
}

func (m *model) saveKeptPluginsToPool() {
	if m.pluginPool == nil {
		return
	}
	if m.pluginPool.kept == nil {
		m.pluginPool.kept = make(map[string]*keptPlugin)
	}
	if m.pluginPool.lines == nil {
		m.pluginPool.lines = make(map[string][]string)
	}
	for id, kept := range m.keptPlugins {
		if prev, exists := m.pluginPool.kept[id]; exists && prev != nil && prev != kept {
			if prev.session != nil {
				_ = prev.session.Close()
			}
			if prev.cancel != nil {
				prev.cancel()
			}
		}
		m.pluginPool.kept[id] = kept
		delete(m.keptPlugins, id)
	}
	for id, lines := range m.pluginLines {
		m.pluginPool.lines[id] = lines
	}
}

func (m model) pluginByID(id string) (config.Plugin, bool) {
	for _, p := range m.allPlugins {
		if p.ID == id {
			return p, true
		}
	}
	return config.Plugin{}, false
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
	// 4 top chrome rows (header, blank, tabs, rule) + optional bottom status row.
	bottom := 0
	if m.hasStatus() {
		bottom = 1
	}
	return max(0, m.height-4-bottom)
}

func (m *model) cancelPluginReads() {
	if m.pluginReadCancel != nil {
		m.pluginReadCancel()
		m.pluginReadCancel = nil
	}
	m.pluginReadCtx = nil
}

func (m *model) startPluginRead(gen uint64, id string, ch <-chan protocol.PreviewMessage) tea.Cmd {
	m.cancelPluginReads()
	if ch == nil {
		return nil
	}
	base := m.ctx
	if base == nil {
		base = context.Background()
	}
	rctx, rcancel := context.WithCancel(base)
	m.pluginReadCtx = rctx
	m.pluginReadCancel = rcancel
	return waitPluginFrame(rctx, gen, id, ch)
}

func (m *model) stopPluginSession() {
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
	m.pluginID = ""
	m.pluginCols = 0
	m.pluginRows = 0
	m.pluginMode = ""
	m.pluginFocused = false
	m.pluginLoading = false
	m.pluginExited = false
	m.pluginErr = nil
	m.pluginGen++
}

func (m *model) closeAllKeptPlugins() {
	for id, kept := range m.keptPlugins {
		if kept != nil {
			if kept.session != nil {
				_ = kept.session.Close()
			}
			if kept.cancel != nil {
				kept.cancel()
			}
		}
		delete(m.keptPlugins, id)
	}
}

func (m *model) pruneKeptPlugins() {
	for id, kept := range m.keptPlugins {
		if _, ok := m.pluginByID(id); ok && m.settings.PluginEnabled(id) {
			continue
		}
		if kept != nil {
			if kept.session != nil {
				_ = kept.session.Close()
			}
			if kept.cancel != nil {
				kept.cancel()
			}
		}
		delete(m.keptPlugins, id)
	}
}

func (m *model) stashOrStopPluginSession() {
	m.cancelPluginReads()
	if m.pluginID != "" && m.pluginSession != nil && m.pluginCancel != nil && !m.quitting {
		if p, ok := m.pluginByID(m.pluginID); ok && p.KeepAlive && m.settings.PluginEnabled(p.ID) {
			if m.keptPlugins == nil {
				m.keptPlugins = make(map[string]*keptPlugin)
			}
			if prev, exists := m.keptPlugins[p.ID]; exists && prev != nil {
				if prev.session != nil {
					_ = prev.session.Close()
				}
				if prev.cancel != nil {
					prev.cancel()
				}
			}
			m.keptPlugins[p.ID] = &keptPlugin{
				session: m.pluginSession,
				cancel:  m.pluginCancel,
				ch:      m.pluginCh,
				cols:    m.pluginCols,
				rows:    m.pluginRows,
				mode:    m.pluginMode,
			}
			m.pluginSession = nil
			m.pluginCancel = nil
			m.pluginCh = nil
			m.pluginID = ""
			m.pluginCols = 0
			m.pluginRows = 0
			m.pluginMode = ""
			m.pluginFocused = false
			m.pluginLoading = false
			m.pluginExited = false
			m.pluginErr = nil
			m.pluginGen++
			return
		}
	}
	m.stopPluginSession()
}

func (m *model) reconcilePluginSession() tea.Cmd {
	plugin, ok := m.currentPlugin()
	if !ok || m.quitting || m.mode == "help" || m.mode == "search" {
		if m.pluginSession != nil || m.pluginCancel != nil || m.pluginID != "" {
			if m.quitting {
				m.stopPluginSession()
			} else {
				m.stashOrStopPluginSession()
			}
		}
		return nil
	}
	rows := m.pluginBodyHeight()
	cols := max(1, m.width)
	colorMode := m.palette().colorMode
	if rows <= 0 {
		if m.pluginSession != nil || m.pluginCancel != nil || m.pluginID != "" {
			m.stashOrStopPluginSession()
		}
		return nil
	}
	// Do not tight-loop respawning a plugin that just exited while staying on its tab.
	if m.pluginID == plugin.ID && m.pluginExited {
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

	if m.pluginSession != nil || m.pluginCancel != nil || m.pluginID != "" {
		if m.pluginID == plugin.ID && m.pluginMode != colorMode {
			m.stopPluginSession()
		} else {
			m.stashOrStopPluginSession()
		}
	}

	// Resume a keep-alive session instantly when returning to its tab.
	if kept, ok := m.keptPlugins[plugin.ID]; ok && kept != nil {
		delete(m.keptPlugins, plugin.ID)
		if kept.mode == colorMode && kept.session != nil && kept.cancel != nil {
			m.pluginGen++
			m.pluginID = plugin.ID
			m.pluginSession = kept.session
			m.pluginCancel = kept.cancel
			m.pluginCh = kept.ch
			m.pluginCols = cols
			m.pluginRows = rows
			m.pluginMode = colorMode
			m.pluginLoading = false
			m.pluginExited = false
			m.pluginErr = nil
			waitCmd := m.startPluginRead(m.pluginGen, plugin.ID, m.pluginCh)
			if kept.cols != cols || kept.rows != rows {
				sess := kept.session
				resizeCmd := func() tea.Msg {
					_ = sess.Resize(cols, rows)
					return nil
				}
				return tea.Batch(waitCmd, resizeCmd)
			}
			return waitCmd
		}
		if kept.session != nil {
			_ = kept.session.Close()
		}
		if kept.cancel != nil {
			kept.cancel()
		}
	}

	m.pluginCh = nil
	m.pluginGen++
	m.pluginID = plugin.ID
	m.pluginCols = cols
	m.pluginRows = rows
	m.pluginMode = colorMode
	m.pluginExited = false
	m.pluginErr = nil
	_, cached := m.pluginLines[plugin.ID]
	m.pluginLoading = !cached

	baseCtx := m.ctx
	if (plugin.KeepAlive && m.pluginPool != nil) || baseCtx == nil {
		baseCtx = context.Background()
	}
	pctx, cancel := context.WithCancel(baseCtx)
	m.pluginCancel = cancel
	gen := m.pluginGen
	catalog := m.catalog
	bg := m.background
	return func() tea.Msg {
		sess, err := catalog.OpenPluginSession(pctx, plugin, cols, rows, colorMode, bg)
		return pluginOpened{gen: gen, id: plugin.ID, cols: cols, rows: rows, session: sess, err: err}
	}
}

func waitPluginFrame(ctx context.Context, gen uint64, id string, ch <-chan protocol.PreviewMessage) tea.Cmd {
	if ch == nil {
		return nil
	}
	return func() tea.Msg {
		if ctx == nil {
			frame, ok := <-ch
			return pluginFrame{gen: gen, id: id, frame: frame, ok: ok}
		}
		select {
		case <-ctx.Done():
			return nil
		case frame, ok := <-ch:
			return pluginFrame{gen: gen, id: id, frame: frame, ok: ok}
		}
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
	if m.hasStatus() {
		lines = append(lines, m.status(width))
	}
	return lines
}

// legacyControlByte maps a printable ASCII key to its C0 control byte.
func legacyControlByte(code rune) (byte, bool) {
	switch {
	case code == '@' || code == ' ' || code == '2':
		return 0, true
	case code >= 'a' && code <= 'z':
		return byte(code - 'a' + 1), true
	case code >= 'A' && code <= 'Z':
		return byte(code - 'A' + 1), true
	case code >= '[' && code <= '_':
		return byte(code - '[' + 27), true
	case code >= '{' && code <= '~':
		return byte(code - '{' + 27), true
	case code == '?' || code == '8':
		return 0x7f, true
	case code == '3':
		return 27, true
	case code == '4':
		return 28, true
	case code == '5':
		return 29, true
	case code == '6':
		return 30, true
	case code == '7':
		return 31, true
	}
	return 0, false
}

func keyCodeForModify(k tea.Key) (int, bool) {
	if k.Code > 0 && k.Code < utf8.MaxRune && k.Code != tea.KeyExtended {
		return int(k.Code), true
	}
	if k.Text != "" {
		r, _ := utf8.DecodeRuneInString(k.Text)
		if r != utf8.RuneError {
			return int(r), true
		}
	}
	return 0, false
}

// encodeKeyPress translates a Bubble Tea v2 KeyPressMsg into terminal input
// bytes suitable for writing directly to an embedded plugin PTY.
func encodeKeyPress(msg tea.KeyPressMsg) []byte {
	k := msg.Key()
	shift := k.Mod&tea.ModShift != 0
	alt := k.Mod&tea.ModAlt != 0
	ctrl := k.Mod&tea.ModCtrl != 0
	meta := k.Mod&tea.ModMeta != 0
	mod := 1
	if shift {
		mod += 1
	}
	if alt {
		mod += 2
	}
	if ctrl {
		mod += 4
	}
	if meta {
		mod += 8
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
	modifyOther := func(code int) []byte {
		return []byte(fmt.Sprintf("\x1b[27;%d;%d~", mod, code))
	}

	switch k.Code {
	case tea.KeyEscape:
		if mod == 1 {
			return []byte{'\x1b'}
		}
		return modifyOther(27)
	case tea.KeyEnter:
		if mod == 1 {
			return []byte{'\r'}
		}
		if mod == 3 {
			return []byte("\x1b\r")
		}
		return modifyOther(13)
	case tea.KeyTab:
		if mod == 1 {
			return []byte{'\t'}
		}
		if mod == 2 {
			return []byte("\x1b[Z")
		}
		return modifyOther(9)
	case tea.KeyBackspace:
		if mod == 1 {
			return []byte{'\x7f'}
		}
		if mod == 3 {
			return []byte("\x1b\x7f")
		}
		return modifyOther(127)
	case tea.KeySpace:
		if mod == 1 {
			return []byte{' '}
		}
		if ctrl && !shift && !meta {
			if alt {
				return []byte{'\x1b', 0}
			}
			return []byte{0}
		}
		if mod == 3 {
			return []byte("\x1b ")
		}
		return modifyOther(32)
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
		if mod == 1 {
			return []byte("\x1bOP")
		}
		return csiMod('P')
	case tea.KeyF2:
		if mod == 1 {
			return []byte("\x1bOQ")
		}
		return csiMod('Q')
	case tea.KeyF3:
		if mod == 1 {
			return []byte("\x1bOR")
		}
		return csiMod('R')
	case tea.KeyF4:
		if mod == 1 {
			return []byte("\x1bOS")
		}
		return csiMod('S')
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

	if ctrl {
		if !shift && !meta {
			if b, ok := legacyControlByte(k.Code); ok {
				if alt {
					return []byte{'\x1b', b}
				}
				return []byte{b}
			}
		}
		if code, ok := keyCodeForModify(k); ok {
			return modifyOther(code)
		}
		return nil
	}
	if meta {
		if code, ok := keyCodeForModify(k); ok {
			return modifyOther(code)
		}
		return nil
	}

	if k.Text != "" {
		if alt {
			return append([]byte{'\x1b'}, []byte(k.Text)...)
		}
		return []byte(k.Text)
	}
	code := k.Code
	if shift && k.ShiftedCode != 0 {
		code = k.ShiftedCode
	}
	if code > 0 && code < utf8.MaxRune {
		var buf [utf8.UTFMax]byte
		n := utf8.EncodeRune(buf[:], code)
		if alt {
			return append([]byte{'\x1b'}, buf[:n]...)
		}
		return append([]byte(nil), buf[:n]...)
	}
	return nil
}

// encodeMouseMsg translates a Bubble Tea v2 MouseMsg into an SGR 1006 mouse
// escape sequence relative to the plugin viewport (starting at screen row topOffset).
func encodeMouseMsg(msg tea.MouseMsg, topOffset, bodyHeight, width int) []byte {
	mouse := msg.Mouse()
	row := mouse.Y - topOffset + 1
	col := mouse.X + 1
	if row < 1 || row > bodyHeight || col < 1 || col > width {
		return nil
	}
	mods := 0
	if mouse.Mod&tea.ModShift != 0 {
		mods |= 4
	}
	if mouse.Mod&tea.ModAlt != 0 {
		mods |= 8
	}
	if mouse.Mod&tea.ModCtrl != 0 {
		mods |= 16
	}
	buttonCode := func(btn tea.MouseButton) (int, bool) {
		switch btn {
		case ansi.MouseLeft:
			return 0, true
		case ansi.MouseMiddle:
			return 1, true
		case ansi.MouseRight:
			return 2, true
		default:
			return 0, false
		}
	}
	switch msg.(type) {
	case tea.MouseClickMsg:
		cb, ok := buttonCode(mouse.Button)
		if !ok {
			return nil
		}
		return []byte(fmt.Sprintf("\x1b[<%d;%d;%dM", cb|mods, col, row))
	case tea.MouseReleaseMsg:
		cb, ok := buttonCode(mouse.Button)
		if !ok {
			cb = 0
		}
		return []byte(fmt.Sprintf("\x1b[<%d;%d;%dm", cb|mods, col, row))
	case tea.MouseWheelMsg:
		var cb int
		switch mouse.Button {
		case ansi.MouseWheelUp:
			cb = 64
		case ansi.MouseWheelDown:
			cb = 65
		case ansi.MouseWheelLeft:
			cb = 66
		case ansi.MouseWheelRight:
			cb = 67
		default:
			return nil
		}
		return []byte(fmt.Sprintf("\x1b[<%d;%d;%dM", cb|mods, col, row))
	case tea.MouseMotionMsg:
		cb, ok := buttonCode(mouse.Button)
		if !ok {
			return nil
		}
		return []byte(fmt.Sprintf("\x1b[<%d;%d;%dM", (cb+32)|mods, col, row))
	default:
		return nil
	}
}
