package tui

import (
	"context"
	"fmt"
	"math"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/raywcm/taskdock/internal/protocol"
	"github.com/raywcm/taskdock/internal/task"
)

const (
	previewSwitchDebounce = 40 * time.Millisecond
	previewHistoryLines   = 200
	minPreviewHeight      = 20
	minPreviewWidth       = 36
)

type previewInit struct{}

type previewDebounce struct {
	gen  uint64
	id   task.ID
	rows int
}

type previewStarted struct {
	gen uint64
	id  task.ID
	ch  <-chan protocol.PreviewMessage
	err error
}

type previewFrame struct {
	gen   uint64
	id    task.ID
	frame protocol.PreviewMessage
	ok    bool
}

// previewVisible reports whether the Sessions tab should display the lower
// golden-ratio read-only preview pane. Automatically disables on short or
// narrow terminals (such as split panes or portrait mobile SSH screens).
func (m model) previewVisible() bool {
	if !m.settings.ShowPreview || m.height < minPreviewHeight || m.width < minPreviewWidth {
		return false
	}
	_, previewContent := m.browseHeights()
	return previewContent > 0
}

// browseHeights splits the available body rows between the upper session list
// and the lower read-only preview using the golden ratio (~38.2% / ~61.8%).
func (m model) browseHeights() (listHeight, previewContent int) {
	if m.height < minPreviewHeight || m.width < minPreviewWidth {
		return max(1, m.height-5), 0
	}
	const topChrome = 5    // header, blank, tabs, rule, column header
	const bottomChrome = 1 // status
	avail := m.height - topChrome - bottomChrome
	if avail < 5 {
		return max(1, avail), 0
	}
	// previewTotal includes 1 divider row plus previewContent rows.
	previewTotal := int(math.Round(float64(avail) * 0.618))
	minList := min(3, max(1, avail-2))
	if avail-previewTotal < minList {
		previewTotal = avail - minList
	}
	if previewTotal < 2 {
		previewTotal = 2
	}
	return avail - previewTotal, previewTotal - 1
}

func (m *model) stopPreview() {
	if m.previewCancel != nil {
		m.previewCancel()
		m.previewCancel = nil
	}
	m.previewCh = nil
	m.previewID = ""
	m.previewRows = 0
	m.previewOffset = 0
	m.previewPending = false
	m.previewLoading = false
	m.previewErr = nil
	m.previewGen++
}

func (m *model) beginPreviewStream(r task.Record, rows int) tea.Cmd {
	if m.previewCancel != nil {
		m.previewCancel()
	}
	baseCtx := m.ctx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	pctx, cancel := context.WithCancel(baseCtx)
	m.previewCancel = cancel
	gen := m.previewGen
	id := r.Spec.ID
	catalog := m.catalog
	return func() tea.Msg {
		var (
			ch  <-chan protocol.PreviewMessage
			err error
		)
		if isTmuxRecord(r) {
			ch, err = catalog.SubscribeTmuxPreview(pctx, tmuxRecordName(r), rows)
		} else {
			ch, err = catalog.SubscribePreview(pctx, r, rows)
		}
		return previewStarted{gen: gen, id: id, ch: ch, err: err}
	}
}

func waitPreview(gen uint64, id task.ID, ch <-chan protocol.PreviewMessage) tea.Cmd {
	if ch == nil {
		return nil
	}
	return func() tea.Msg {
		frame, ok := <-ch
		return previewFrame{gen: gen, id: id, frame: frame, ok: ok}
	}
}

func (m *model) reconcilePreview(prev model) tea.Cmd {
	if !m.previewStartedOnce || m.quitting || m.tab != tabRunning || m.mode != "" || !m.previewVisible() {
		if m.previewCancel != nil || m.previewID != "" {
			m.stopPreview()
		}
		return nil
	}
	_, previewContent := m.browseHeights()
	if previewContent <= 0 {
		if m.previewCancel != nil || m.previewID != "" {
			m.stopPreview()
		}
		return nil
	}
	e, ok := m.currentEntry()
	if !ok || e.kind == entryGroup {
		if m.previewCancel != nil || m.previewID != "" {
			m.stopPreview()
		}
		return nil
	}
	r := e.record
	if !active(r) || r.Runtime == nil {
		if m.previewCancel != nil || m.previewID != "" {
			m.stopPreview()
		}
		return nil
	}
	if m.previewID == r.Spec.ID && m.previewRows == previewHistoryLines && (m.previewCancel != nil || m.previewPending) {
		return nil
	}

	debounce := prev.tab == tabRunning && prev.previewID != "" && prev.previewID != r.Spec.ID
	if m.previewCancel != nil {
		m.previewCancel()
		m.previewCancel = nil
	}
	m.previewCh = nil
	m.previewGen++
	if m.previewID != r.Spec.ID {
		m.previewOffset = 0
	}
	m.previewID = r.Spec.ID
	m.previewRows = previewHistoryLines
	m.previewErr = nil
	_, hasCache := m.previewLines[r.Spec.ID]
	m.previewLoading = !hasCache

	if debounce {
		m.previewPending = true
		gen, id, rows := m.previewGen, r.Spec.ID, previewHistoryLines
		return tea.Tick(previewSwitchDebounce, func(time.Time) tea.Msg {
			return previewDebounce{gen: gen, id: id, rows: rows}
		})
	}
	m.previewPending = false
	return m.beginPreviewStream(r, previewHistoryLines)
}

func (m model) effectivePreviewOffset(height int) int {
	if m.previewOffset <= 0 || height <= 0 {
		return 0
	}
	r, ok := m.current()
	if !ok {
		return 0
	}
	maxOffset := max(0, len(m.previewLines[r.Spec.ID])-height)
	return min(m.previewOffset, maxOffset)
}

func (m *model) scrollPreview(delta int) {
	if !m.previewVisible() {
		return
	}
	_, previewContent := m.browseHeights()
	if previewContent <= 0 {
		return
	}
	r, ok := m.current()
	if !ok {
		return
	}
	maxOffset := max(0, len(m.previewLines[r.Spec.ID])-previewContent)
	next := m.previewOffset + delta
	if next < 0 {
		next = 0
	}
	if next > maxOffset {
		next = maxOffset
	}
	m.previewOffset = next
}

func (m model) scrollbarGlyph(row, visible, total, start int) string {
	if total <= visible || visible <= 0 {
		return ""
	}
	p := m.palette()
	thumbH := max(1, visible*visible/total)
	if thumbH >= visible {
		thumbH = max(1, visible-1)
	}
	maxStart := max(1, total-visible)
	maxThumbTop := max(0, visible-thumbH)
	thumbTop := (start*maxThumbTop + maxStart/2) / maxStart
	if thumbTop < 0 {
		thumbTop = 0
	}
	if thumbTop > maxThumbTop {
		thumbTop = maxThumbTop
	}
	if row >= thumbTop && row < thumbTop+thumbH {
		return p.accent.Render("┃")
	}
	return p.muted.Render("│")
}

func (m model) sessionsWithPreview(width int) []string {
	p := m.palette()
	lines := []string{m.header(width), "", m.tabs(width), p.rule(width)}

	listHeight, previewContent := m.browseHeights()
	entries := m.sessionEntries()
	hasScroll := len(entries) > listHeight && width >= 20
	rowWidth := width
	if hasScroll {
		rowWidth = width - 2
	}
	c := m.columns(max(1, rowWidth-2))
	lines = append(lines, m.columnHeader(c))

	cursor := m.cursors[tabRunning]
	start := max(0, cursor-listHeight+1)
	drawn := 0
	for i := start; i < min(len(entries), start+listHeight); i++ {
		rowLine := p.card(m.entryText(entries[i], c), rowWidth, i == cursor)
		if hasScroll {
			rowLine = fit(rowLine, rowWidth) + " " + m.scrollbarGlyph(drawn, listHeight, len(entries), start)
		}
		lines = append(lines, rowLine)
		drawn++
	}
	for drawn < listHeight {
		if hasScroll {
			lines = append(lines, strings.Repeat(" ", rowWidth+1)+m.scrollbarGlyph(drawn, listHeight, len(entries), start))
		} else {
			lines = append(lines, "")
		}
		drawn++
	}
	if previewContent > 0 {
		lines = append(lines, m.previewDivider(width, previewContent))
		lines = append(lines, m.previewBody(width, previewContent)...)
	}
	lines = append(lines, m.status(width))
	return lines
}

func (m model) previewDivider(width, previewHeight int) string {
	p := m.palette()
	e, ok := m.currentEntry()
	if !ok {
		return p.rule(width)
	}
	if e.kind == entryGroup {
		label := fmt.Sprintf(" %s (%d) ", safe(e.label), e.childCount)
		prefix := "━━"
		maxLabel := max(0, width-ansi.StringWidth(prefix)-2)
		if maxLabel <= 0 {
			return p.rule(width)
		}
		label = ansi.Truncate(label, maxLabel, "…")
		trail := max(0, width-ansi.StringWidth(prefix)-ansi.StringWidth(label))
		return p.accent.Render(prefix) + p.muted.Render(label+strings.Repeat("━", trail))
	}
	r := e.record
	title := safe(sessionDisplayName(r, r.Spec.Name))
	if e.kind == entryTmuxWindow {
		winTitle := e.tmuxRename
		if r.Resources != nil && r.Resources.AgentTitle != "" {
			winTitle = r.Resources.AgentTitle
		}
		title = safe(e.tmuxTarget) + " (" + safe(winTitle) + ")"
	}
	parts := []string{m.statusIcon(r) + " " + title}
	if offset := m.effectivePreviewOffset(previewHeight); offset > 0 {
		parts = append(parts, fmt.Sprintf("↑%d", offset))
	}
	if cmd := sessionCommand(r); cmd != "" && cmd != "—" {
		parts = append(parts, cmd)
	}
	if dir := sessionDir(r); dir != "" {
		parts = append(parts, displayPath(dir))
	}
	parts = append(parts, m.entryID(e), duration(elapsed(r, m.now)))
	if !isTmuxRecord(r) && r.Resources != nil {
		if r.Resources.CPUAvailable {
			parts = append(parts, fmt.Sprintf("%.1f%%", r.Resources.CPUPercent))
		}
		parts = append(parts, memory(r.Resources.MemoryBytes))
	}
	label := " " + strings.Join(parts, " · ") + " "
	prefix := "━━"
	maxLabel := max(0, width-ansi.StringWidth(prefix)-2)
	if maxLabel <= 0 {
		return p.rule(width)
	}
	label = ansi.Truncate(label, maxLabel, "…")
	trail := max(0, width-ansi.StringWidth(prefix)-ansi.StringWidth(label))
	return p.accent.Render(prefix) + p.muted.Render(label+strings.Repeat("━", trail))
}

func (m model) previewBody(width, height int) []string {
	t, p := m.locale().Text, m.palette()
	out := make([]string, 0, height)
	e, ok := m.currentEntry()
	if !ok || e.kind == entryGroup {
		for len(out) < height {
			out = append(out, "")
		}
		return out
	}
	r := e.record
	cached := m.previewLines[r.Spec.ID]
	switch {
	case m.previewErr != nil && len(cached) == 0:
		out = append(out, p.muted.Render(ansi.Truncate(safe(m.previewErr.Error()), width, "…")))
	case m.previewLoading && len(cached) == 0:
		out = append(out, p.muted.Render(ansi.Truncate(t("preview_loading"), width, "…")))
	case len(cached) == 0:
		out = append(out, p.muted.Render(ansi.Truncate(t("preview_empty"), width, "…")))
	default:
		offset := m.effectivePreviewOffset(height)
		end := max(0, len(cached)-offset)
		start := max(0, end-height)
		for _, line := range cached[start:end] {
			out = append(out, sanitizePreviewLine(line, width))
		}
	}
	for len(out) < height {
		out = append(out, "")
	}
	return out
}

func sanitizePreviewLine(s string, width int) string {
	clean := strings.Map(func(r rune) rune {
		switch {
		case r == '\x1b':
			return r
		case r == '\t':
			return ' '
		case r < 0x20 || r == 0x7f:
			return -1
		default:
			return r
		}
	}, s)
	out := ansi.Truncate(clean, max(1, width), "\x1b[0m…")
	if strings.Contains(out, "\x1b]8;") {
		out += "\x1b]8;;\x1b\\"
	}
	return out + "\x1b[0m"
}
