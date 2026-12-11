package tui

import (
	"context"
	"math"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/raywcm/taskdock/internal/protocol"
	"github.com/raywcm/taskdock/internal/task"
)

const previewSwitchDebounce = 40 * time.Millisecond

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
// golden-ratio read-only preview pane. Automatically disables on short windows.
func (m model) previewVisible() bool {
	if !m.settings.ShowPreview || m.height < 18 {
		return false
	}
	_, previewContent := m.browseHeights()
	return previewContent > 0
}

// browseHeights splits the available body rows between the upper session list
// and the lower read-only preview using the golden ratio (~38.2% / ~61.8%).
func (m model) browseHeights() (listHeight, previewContent int) {
	if m.height < 18 {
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
		ch, err := catalog.SubscribePreview(pctx, r, rows)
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
	r, ok := m.current()
	if !ok || !active(r) || r.Runtime == nil {
		if m.previewCancel != nil || m.previewID != "" {
			m.stopPreview()
		}
		return nil
	}
	if m.previewID == r.Spec.ID && m.previewRows == previewContent && (m.previewCancel != nil || m.previewPending) {
		return nil
	}

	debounce := prev.tab == tabRunning && prev.previewID != "" && prev.previewID != r.Spec.ID
	if m.previewCancel != nil {
		m.previewCancel()
		m.previewCancel = nil
	}
	m.previewCh = nil
	m.previewGen++
	m.previewID = r.Spec.ID
	m.previewRows = previewContent
	m.previewErr = nil
	_, hasCache := m.previewLines[r.Spec.ID]
	m.previewLoading = !hasCache

	if debounce {
		m.previewPending = true
		gen, id, rows := m.previewGen, r.Spec.ID, previewContent
		return tea.Tick(previewSwitchDebounce, func(time.Time) tea.Msg {
			return previewDebounce{gen: gen, id: id, rows: rows}
		})
	}
	m.previewPending = false
	return m.beginPreviewStream(r, previewContent)
}

func (m model) sessionsWithPreview(width int) []string {
	t, p := m.locale().Text, m.palette()
	lines := []string{m.header(width), "", m.tabs(width), p.rule(width)}
	c := m.columns(max(1, width-2))
	lines = append(lines, "  "+p.muted.Render(c.render(t("session"), t("id"), t("uptime"), t("cpu"), t("memory"))))

	listHeight, previewContent := m.browseHeights()
	rows := m.rows(tabRunning)
	cursor := m.cursors[tabRunning]
	start := max(0, cursor-listHeight+1)
	drawn := 0
	for i := start; i < min(len(rows), start+listHeight); i++ {
		lines = append(lines, p.card(m.rowText(rows[i], c), width, i == cursor))
		drawn++
	}
	for drawn < listHeight {
		lines = append(lines, "")
		drawn++
	}
	if previewContent > 0 {
		lines = append(lines, m.previewDivider(width))
		lines = append(lines, m.previewBody(width, previewContent)...)
	}
	lines = append(lines, m.status(width))
	return lines
}

func (m model) previewDivider(width int) string {
	p := m.palette()
	r, ok := m.current()
	if !ok {
		return p.rule(width)
	}
	label := " " + safe(r.Spec.Name) + " "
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
	r, ok := m.current()
	if !ok {
		for len(out) < height {
			out = append(out, "")
		}
		return out
	}
	cached := m.previewLines[r.Spec.ID]
	switch {
	case m.previewErr != nil && len(cached) == 0:
		out = append(out, p.muted.Render(ansi.Truncate(safe(m.previewErr.Error()), width, "…")))
	case m.previewLoading && len(cached) == 0:
		out = append(out, p.muted.Render(ansi.Truncate(t("preview_loading"), width, "…")))
	case len(cached) == 0:
		out = append(out, p.muted.Render(ansi.Truncate(t("preview_empty"), width, "…")))
	default:
		start := max(0, len(cached)-height)
		for _, line := range cached[start:] {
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
	return ansi.Truncate(clean, max(1, width), "\x1b[0m…") + "\x1b[0m"
}
