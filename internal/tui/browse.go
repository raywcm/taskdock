package tui

import (
	"context"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/raywcm/taskdock/internal/protocol"
	"github.com/raywcm/taskdock/internal/task"
)

const (
	previewSwitchDebounce = 40 * time.Millisecond
	previewHistoryLines   = 200
	minPreviewHeight      = 20
	minPreviewWidth       = 36
	maxGroupPreviewSubs   = 8
	minGroupTileWidth     = 28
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

type groupPreviewMsg struct {
	frames map[task.ID]protocol.PreviewMessage
}

type groupPreviewFrame struct {
	gen    uint64
	frames map[task.ID]protocol.PreviewMessage
	ok     bool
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
	const topChrome = 5 // header, blank, tabs, rule, column header
	bottomChrome := 0
	if m.hasStatus() {
		bottomChrome = 1
	}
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
	m.previewGroupCh = nil
	m.previewGroupSig = ""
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

func waitGroupPreview(gen uint64, ch <-chan groupPreviewMsg) tea.Cmd {
	if ch == nil {
		return nil
	}
	return func() tea.Msg {
		msg, ok := <-ch
		return groupPreviewFrame{gen: gen, frames: msg.frames, ok: ok}
	}
}

func (m *model) beginGroupPreviewStream(members []sessionEntry, rows int) tea.Cmd {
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
	catalog := m.catalog
	limit := min(len(members), maxGroupPreviewSubs)
	out := make(chan groupPreviewMsg, 1)
	m.previewGroupCh = out

	type memberUpdate struct {
		id    task.ID
		frame protocol.PreviewMessage
	}
	updates := make(chan memberUpdate, max(8, limit*2))
	var wg sync.WaitGroup
	for i := 0; i < limit; i++ {
		r := members[i].record
		if !active(r) || r.Runtime == nil {
			continue
		}
		wg.Add(1)
		go func(rec task.Record) {
			defer wg.Done()
			var (
				ch  <-chan protocol.PreviewMessage
				err error
			)
			if isTmuxRecord(rec) {
				ch, err = catalog.SubscribeTmuxPreview(pctx, tmuxRecordName(rec), rows)
			} else {
				ch, err = catalog.SubscribePreview(pctx, rec, rows)
			}
			if err != nil || ch == nil {
				return
			}
			for {
				select {
				case <-pctx.Done():
					return
				case frame, ok := <-ch:
					if !ok {
						return
					}
					select {
					case updates <- memberUpdate{id: rec.Spec.ID, frame: frame}:
					case <-pctx.Done():
						return
					}
				}
			}
		}(r)
	}
	go func() {
		wg.Wait()
		close(updates)
	}()
	// Coalesce multi-member frames into a single periodic batch (~8 FPS) so up
	// to 8 busy sessions never drive 240 Bubble Tea Update cycles/sec over SSH.
	go func() {
		defer close(out)
		const batchWindow = 120 * time.Millisecond
		pending := make(map[task.ID]protocol.PreviewMessage, limit)
		var timer *time.Timer
		var timerC <-chan time.Time
		defer func() {
			if timer != nil {
				timer.Stop()
			}
		}()
		flush := func() bool {
			if len(pending) == 0 {
				return true
			}
			batch := pending
			pending = make(map[task.ID]protocol.PreviewMessage, limit)
			select {
			case out <- groupPreviewMsg{frames: batch}:
				return true
			case <-pctx.Done():
				return false
			}
		}
		firstSent := false
		for {
			select {
			case <-pctx.Done():
				return
			case u, ok := <-updates:
				if !ok {
					_ = flush()
					return
				}
				pending[u.id] = u.frame
				if !firstSent {
					firstSent = true
					if !flush() {
						return
					}
					continue
				}
				if timerC == nil {
					if timer == nil {
						timer = time.NewTimer(batchWindow)
					} else {
						timer.Reset(batchWindow)
					}
					timerC = timer.C
				}
			case <-timerC:
				timerC = nil
				if !flush() {
					return
				}
			}
		}
	}()
	return waitGroupPreview(gen, out)
}

func groupMemberSignature(members []sessionEntry) string {
	var b strings.Builder
	for i, m := range members {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(string(m.id))
	}
	return b.String()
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
	if !ok {
		if m.previewCancel != nil || m.previewID != "" {
			m.stopPreview()
		}
		return nil
	}
	if isGroupHeader(e) {
		members := m.groupMembers(e)
		if len(members) == 0 {
			if m.previewCancel != nil || m.previewID != "" {
				m.stopPreview()
			}
			return nil
		}
		sig := groupMemberSignature(members)
		tileRows := max(12, min(40, previewContent))
		if m.previewID == e.id && m.previewGroupSig == sig && m.previewRows == tileRows && (m.previewCancel != nil || m.previewPending) {
			return nil
		}
		debounce := prev.tab == tabRunning && prev.previewID != "" && prev.previewID != e.id
		if m.previewCancel != nil {
			m.previewCancel()
			m.previewCancel = nil
		}
		m.previewCh = nil
		m.previewGroupCh = nil
		m.previewGen++
		if m.previewID != e.id {
			m.previewOffset = 0
		}
		m.previewID = e.id
		m.previewGroupSig = sig
		m.previewRows = tileRows
		m.previewErr = nil
		m.previewLoading = false
		if debounce {
			m.previewPending = true
			gen, id, rows := m.previewGen, e.id, tileRows
			return tea.Tick(previewSwitchDebounce, func(time.Time) tea.Msg {
				return previewDebounce{gen: gen, id: id, rows: rows}
			})
		}
		m.previewPending = false
		return m.beginGroupPreviewStream(members, tileRows)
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
	m.previewGroupCh = nil
	m.previewGroupSig = ""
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
	if e, ok := m.currentEntry(); ok && isGroupHeader(e) {
		members := m.groupMembers(e)
		if len(members) == 0 {
			return 0
		}
		all := m.groupPreviewLines(max(1, m.width), height, members)
		maxOffset := max(0, len(all)-height)
		return min(m.previewOffset, maxOffset)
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
	maxOffset := 0
	if e, ok := m.currentEntry(); ok && isGroupHeader(e) {
		all := m.groupPreviewLines(max(1, m.width), previewContent, m.groupMembers(e))
		maxOffset = max(0, len(all)-previewContent)
	} else if r, ok := m.current(); ok {
		maxOffset = max(0, len(m.previewLines[r.Spec.ID])-previewContent)
	} else {
		return
	}
	next := m.previewOffset + delta
	if next < 0 {
		next = 0
	}
	if next > maxOffset {
		next = maxOffset
	}
	m.previewOffset = next
}

func (m model) scrollbarChar(row, visible, total, start int) string {
	if total <= visible || visible <= 0 {
		return ""
	}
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
		return "┃"
	}
	return "│"
}

func (m model) scrollbarGlyph(row, visible, total, start int) string {
	ch := m.scrollbarChar(row, visible, total, start)
	if ch == "" {
		return ""
	}
	p := m.palette()
	if ch == "┃" {
		return p.accent.Render(ch)
	}
	return p.muted.Render(ch)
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
		selected := i == cursor
		var rowLine string
		if hasScroll {
			if selected {
				rowLine = p.selection.Render(fit("› "+m.entryText(entries[i], c), rowWidth) + " " + m.scrollbarChar(drawn, listHeight, len(entries), start))
			} else {
				rowLine = fit(p.card(m.entryText(entries[i], c), rowWidth, false), rowWidth) + " " + m.scrollbarGlyph(drawn, listHeight, len(entries), start)
			}
		} else {
			rowLine = p.card(m.entryText(entries[i], c), rowWidth, selected)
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
	if m.hasStatus() {
		lines = append(lines, m.status(width))
	}
	return lines
}

func renderPreviewBar(width int, left, right string, p palette) string {
	line := p.accent
	title := p.accent.Bold(true)
	if width <= 6 {
		return line.Render(strings.Repeat("━", width))
	}
	const prefix = "━━"
	const suffix = "━━"
	leftLabel := " " + left + " "
	if right == "" {
		leftLabel = ansi.Truncate(leftLabel, max(1, width-4), "…")
		trail := max(0, width-2-ansi.StringWidth(leftLabel))
		return line.Render(prefix) + title.Render(leftLabel) + line.Render(strings.Repeat("━", trail))
	}
	rightLabel := " " + right + " "
	lw := ansi.StringWidth(leftLabel)
	rw := ansi.StringWidth(rightLabel)
	if 2+lw+2+rw+2 <= width {
		mid := width - 2 - lw - rw - 2
		return line.Render(prefix) + title.Render(leftLabel) + line.Render(strings.Repeat("━", mid)) + p.muted.Render(rightLabel) + line.Render(suffix)
	}
	combined := ansi.Truncate(" "+left+" · "+right+" ", max(1, width-4), "…")
	trail := max(0, width-2-ansi.StringWidth(combined))
	return line.Render(prefix) + title.Render(combined) + line.Render(strings.Repeat("━", trail))
}

func (m model) previewDivider(width, previewHeight int) string {
	p := m.palette()
	e, ok := m.currentEntry()
	if !ok {
		return p.accent.Render(strings.Repeat("━", width))
	}
	if isGroupHeader(e) {
		icon := "▾"
		if e.collapsed {
			icon = "▸"
		}
		if e.kind == entryTmuxSession {
			icon += " ◇"
		}
		left := fmt.Sprintf("%s %s (%d)", icon, safe(e.label), e.childCount)
		var rightParts []string
		if e.childCount > maxGroupPreviewSubs {
			rightParts = append(rightParts, fmt.Sprintf("%d/%d (+%d)", maxGroupPreviewSubs, e.childCount, e.childCount-maxGroupPreviewSubs))
		}
		if offset := m.effectivePreviewOffset(previewHeight); offset > 0 {
			rightParts = append(rightParts, fmt.Sprintf("↑%d", offset))
		}
		return renderPreviewBar(width, left, strings.Join(rightParts, " · "), p)
	}
	r := e.record
	title := safe(sessionDisplayName(r, r.Spec.Name))
	if e.kind == entryTmuxWindow {
		base := safe(e.tmuxTarget)
		if e.tmuxRename != "" {
			base += " (" + safe(e.tmuxRename) + ")"
		}
		if r.Resources != nil && strings.TrimSpace(r.Resources.AgentTitle) != "" {
			title = formatDisplayTitle(base, safe(r.Resources.AgentTitle))
		} else {
			title = base
		}
	}
	left := m.statusIcon(r) + " " + title
	var meta []string
	if offset := m.effectivePreviewOffset(previewHeight); offset > 0 {
		meta = append(meta, fmt.Sprintf("↑%d", offset))
	}
	if cmd := sessionCommand(r); cmd != "" && cmd != "—" {
		meta = append(meta, cmd)
	}
	if dir := sessionDir(r); dir != "" {
		meta = append(meta, displayPath(dir))
	}
	meta = append(meta, m.entryID(e), duration(elapsed(r, m.now)))
	if !isTmuxRecord(r) && r.Resources != nil {
		if r.Resources.CPUAvailable {
			meta = append(meta, fmt.Sprintf("%.1f%%", r.Resources.CPUPercent))
		}
		meta = append(meta, memory(r.Resources.MemoryBytes))
	}
	return renderPreviewBar(width, left, strings.Join(meta, " · "), p)
}

func (m model) groupGridLayout(width, height, count int) (cols, rows, tileH int, colWidths []int) {
	if count <= 0 {
		return 1, 0, 0, nil
	}
	maxCols := max(1, (width+1)/(minGroupTileWidth+1))
	cols = min(count, min(maxCols, 4))
	rows = (count + cols - 1) / cols
	// Balance columns across rows (e.g., 5 items -> 3+2 instead of 4+1).
	if rows > 1 {
		cols = (count + rows - 1) / rows
	}
	availW := max(cols, width-(cols-1))
	baseW := availW / cols
	remW := availW % cols
	colWidths = make([]int, cols)
	for i := 0; i < cols; i++ {
		colWidths[i] = baseW
		if i < remW {
			colWidths[i]++
		}
	}
	// Each rounded card needs at least 4 lines (top border + 2 content lines + bottom border).
	tileH = height / max(1, rows)
	if tileH < 4 {
		tileH = 4
	}
	return cols, rows, tileH, colWidths
}

func trimTrailingBlankLines(lines []string) []string {
	end := len(lines)
	for end > 0 && strings.TrimSpace(ansi.Strip(lines[end-1])) == "" {
		end--
	}
	return lines[:end]
}

func (m model) renderGroupTile(member sessionEntry, width, height int) []string {
	t, p := m.locale().Text, m.palette()
	out := make([]string, 0, height)
	r := member.record
	act := m.sessionActivity(r)
	isHot := act == "active" || act == "alert"
	borderStyle := p.muted
	titleStyle := lipgloss.NewStyle().Bold(true)
	if isHot {
		borderStyle = p.accent
		titleStyle = p.accent.Bold(true)
	}

	title := m.statusIcon(r) + " " + safe(member.label)
	if cmd := sessionCommand(r); cmd != "" && cmd != "—" && ansi.StringWidth(title)+len(cmd)+9 <= width {
		title += " · " + cmd
	}

	if width < 8 || height < 2 {
		out = append(out, titleStyle.Render(fit(ansi.Truncate(title, width, "…"), width)))
		for len(out) < height {
			out = append(out, strings.Repeat(" ", width))
		}
		return out
	}

	// Top rounded border with embedded title: ╭─ <title> ───╮
	maxTitleW := max(1, width-6)
	truncTitle := ansi.Truncate(title, maxTitleW, "…")
	tw := ansi.StringWidth(truncTitle)
	dashes := max(1, width-5-tw)
	top := borderStyle.Render("╭─ ") + titleStyle.Render(truncTitle) + borderStyle.Render(" "+strings.Repeat("─", dashes)+"╮")
	out = append(out, top)

	innerW := width - 4
	bodyH := max(0, height-2)
	leftEdge := borderStyle.Render("│") + " "
	rightEdge := " " + borderStyle.Render("│")
	if bodyH > 0 {
		cached := trimTrailingBlankLines(m.previewLines[member.id])
		if len(cached) == 0 {
			msg := t("preview_loading")
			if _, known := m.previewLines[member.id]; known {
				msg = t("preview_empty")
			}
			out = append(out, leftEdge+p.muted.Render(fit(ansi.Truncate(msg, innerW, "…"), innerW))+rightEdge)
		} else {
			start := max(0, len(cached)-bodyH)
			for _, line := range cached[start:] {
				out = append(out, leftEdge+fit(sanitizePreviewLine(line, innerW), innerW)+rightEdge)
			}
		}
		emptyRow := leftEdge + strings.Repeat(" ", innerW) + rightEdge
		for len(out) < height-1 {
			out = append(out, emptyRow)
		}
	}

	bottom := borderStyle.Render("╰" + strings.Repeat("─", width-2) + "╯")
	out = append(out, bottom)
	return out
}

func (m *model) prunePreviewCache() {
	if len(m.previewLines) == 0 {
		return
	}
	live := make(map[task.ID]bool, len(m.tasks)+len(m.tmuxSessions)*2)
	for _, r := range m.tasks {
		if m.visibleRunning(r) {
			live[r.Spec.ID] = true
		}
	}
	for _, s := range m.tmuxSessions {
		live[task.ID(tmuxIDPrefix+s.Name)] = true
		for _, w := range s.WindowList {
			live[task.ID(fmt.Sprintf("%s%s:%d", tmuxIDPrefix, s.Name, w.Index))] = true
		}
	}
	for id := range m.previewLines {
		if !live[id] {
			delete(m.previewLines, id)
		}
	}
}

func (m model) groupPreviewLines(width, height int, members []sessionEntry) []string {
	if len(members) > maxGroupPreviewSubs {
		members = members[:maxGroupPreviewSubs]
	}
	if len(members) == 0 || height <= 0 {
		return nil
	}
	cols, rows, tileH, colWidths := m.groupGridLayout(width, height, len(members))
	var all []string
	for rowIdx := 0; rowIdx < rows; rowIdx++ {
		rowH := tileH
		if rowIdx == rows-1 && len(all)+rowH < height {
			rowH = height - len(all)
		}
		tiles := make([][]string, cols)
		for c := 0; c < cols; c++ {
			idx := rowIdx*cols + c
			if idx < len(members) {
				tiles[c] = m.renderGroupTile(members[idx], colWidths[c], rowH)
			} else {
				blank := make([]string, rowH)
				for y := range blank {
					blank[y] = strings.Repeat(" ", colWidths[c])
				}
				tiles[c] = blank
			}
		}
		for y := 0; y < rowH; y++ {
			var b strings.Builder
			for c := 0; c < cols; c++ {
				if c > 0 {
					b.WriteByte(' ')
				}
				b.WriteString(tiles[c][y])
			}
			all = append(all, b.String())
		}
	}
	return all
}

func (m model) groupMemberAtPreview(width, height, relX, relY int, members []sessionEntry) (sessionEntry, bool) {
	if len(members) > maxGroupPreviewSubs {
		members = members[:maxGroupPreviewSubs]
	}
	if len(members) == 0 || relX < 0 || relY < 0 || relY >= height {
		return sessionEntry{}, false
	}
	cols, rows, tileH, colWidths := m.groupGridLayout(width, height, len(members))
	all := m.groupPreviewLines(width, height, members)
	offset := m.effectivePreviewOffset(height)
	end := max(0, len(all)-offset)
	start := max(0, end-height)
	absY := start + relY

	// Find grid row from absY.
	rowIdx := -1
	curY := 0
	for r := 0; r < rows; r++ {
		rowH := tileH
		if r == rows-1 && curY+rowH < height {
			rowH = height - curY
		}
		if absY >= curY && absY < curY+rowH {
			rowIdx = r
			break
		}
		curY += rowH
	}
	if rowIdx < 0 {
		return sessionEntry{}, false
	}
	// Find grid col from relX.
	colIdx := -1
	curX := 0
	for c := 0; c < cols; c++ {
		if c > 0 {
			if relX == curX {
				return sessionEntry{}, false // clicked gap between cards
			}
			curX++
		}
		if relX >= curX && relX < curX+colWidths[c] {
			colIdx = c
			break
		}
		curX += colWidths[c]
	}
	if colIdx < 0 {
		return sessionEntry{}, false
	}
	idx := rowIdx*cols + colIdx
	if idx < 0 || idx >= len(members) {
		return sessionEntry{}, false
	}
	return members[idx], true
}

func (m model) previewBody(width, height int) []string {
	t, p := m.locale().Text, m.palette()
	out := make([]string, 0, height)
	e, ok := m.currentEntry()
	if !ok {
		for len(out) < height {
			out = append(out, "")
		}
		return out
	}
	if isGroupHeader(e) {
		all := m.groupPreviewLines(width, height, m.groupMembers(e))
		offset := m.effectivePreviewOffset(height)
		end := max(0, len(all)-offset)
		start := max(0, end-height)
		out = append(out, all[start:end]...)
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

// normalizeOSCBel converts BEL-terminated OSC sequences (\x1b]...\x07) to
// ST-terminated (\x1b]...\x1b\\) so stripping stray BEL bytes does not leave
// unterminated OSC sequences that swallow the rest of a preview line.
func normalizeOSCBel(s string) string {
	if !strings.Contains(s, "\x1b]") {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) + 8)
	inOSC := false
	for i := 0; i < len(s); i++ {
		if !inOSC {
			if s[i] == '\x1b' && i+1 < len(s) && s[i+1] == ']' {
				inOSC = true
				b.WriteString("\x1b]")
				i++
				continue
			}
			b.WriteByte(s[i])
			continue
		}
		if s[i] == '\x07' {
			inOSC = false
			b.WriteString("\x1b\\")
			continue
		}
		if s[i] == '\x1b' && i+1 < len(s) && s[i+1] == '\\' {
			inOSC = false
			b.WriteString("\x1b\\")
			i++
			continue
		}
		b.WriteByte(s[i])
	}
	if inOSC {
		b.WriteString("\x1b\\")
	}
	return b.String()
}

func sanitizePreviewLine(s string, width int) string {
	s = normalizeOSCBel(s)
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
