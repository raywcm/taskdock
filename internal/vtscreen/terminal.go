package vtscreen

import (
	"strings"
	"unicode"
	"unicode/utf8"

	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/ansi/parser"
)

// ScrollbackLine is a rendered line scrolled off the top of the main screen.
// Wrapped reports whether this line ended via autowrap into the next line
// rather than an explicit hard newline.
type ScrollbackLine struct {
	Text       string
	Wrapped    bool
	Width      int
	FirstWidth int
	WrapWidth  int
}

// RenderedRow is a rendered viewport row from the main screen.
type RenderedRow struct {
	Text       string
	Wrapped    bool
	Width      int
	FirstWidth int
}

type termRow struct {
	cells    []uv.Cell
	wrapCols int // 0 = hard break; >0 = autowrapped after wrapCols cells
}

func newTermRow(width int) termRow {
	cells := make([]uv.Cell, width)
	for i := range cells {
		cells[i] = uv.EmptyCell
	}
	return termRow{cells: cells}
}

func (r *termRow) clear(bg uv.Style) {
	blank := uv.EmptyCell
	if bg.Bg != nil {
		blank.Style.Bg = bg.Bg
	}
	for i := range r.cells {
		r.cells[i] = blank
	}
	r.wrapCols = 0
}

type savedCursor struct {
	x, y       int
	pen        uv.Style
	link       uv.Link
	originMode bool
	atPhantom  bool
}

type termScreen struct {
	width, height int
	lines         []termRow
	curX, curY    int
	atPhantom     bool
	scrollTop     int
	scrollBottom  int
	pen           uv.Style
	link          uv.Link
	originMode    bool
	saved         savedCursor
}

func newTermScreen(width, height int) termScreen {
	lines := make([]termRow, height)
	for i := range lines {
		lines[i] = newTermRow(width)
	}
	return termScreen{
		width:        width,
		height:       height,
		lines:        lines,
		scrollTop:    0,
		scrollBottom: height - 1,
	}
}

func (s *termScreen) blankCell() uv.Cell {
	c := uv.EmptyCell
	if s.pen.Bg != nil {
		c.Style.Bg = s.pen.Bg
	}
	return c
}

func (s *termScreen) saveCursor() {
	s.saved = savedCursor{
		x:          s.curX,
		y:          s.curY,
		pen:        s.pen,
		link:       s.link,
		originMode: s.originMode,
		atPhantom:  s.atPhantom,
	}
}

func (s *termScreen) restoreCursor() {
	s.curX = clamp(s.saved.x, 0, s.width-1)
	s.curY = clamp(s.saved.y, 0, s.height-1)
	s.pen = s.saved.pen
	s.link = s.saved.link
	s.originMode = s.saved.originMode
	s.atPhantom = s.saved.atPhantom && s.curX == s.width-1
}

// Terminal is a passive virtual terminal emulator designed for broker shadow
// screens. Unlike x/vt v0.1.0, it tracks soft autowrap boundaries, wraps
// wide (CJK/emoji) graphemes accurately at the right margin, and reflows the
// main screen on Resize without losing characters or inserting hard newlines.
type Terminal struct {
	main, alt *termScreen
	scr       *termScreen
	parser    *ansi.Parser

	grapheme      []byte
	lastGrapheme  string
	lastWidth     int
	autoWrap      bool
	insertMode    bool
	lineFeedNewLn bool
	tabStops      []bool

	onScroll              func(ScrollbackLine)
	onClearScrollback     func()
	onBreakScrollbackWrap func()
}

var asciiStrings = func() [128]string {
	var table [128]string
	for i := 0x20; i < 0x7f; i++ {
		table[i] = string(byte(i))
	}
	return table
}()

// NewTerminal creates a passive shadow terminal with reflow support.
func NewTerminal(width, height int, onScroll func(ScrollbackLine), onClearScrollback func(), onBreakScrollbackWrap func()) *Terminal {
	width = max(1, width)
	height = max(1, height)
	main := newTermScreen(width, height)
	alt := newTermScreen(width, height)
	t := &Terminal{
		main:                  &main,
		alt:                   &alt,
		autoWrap:              true,
		tabStops:              defaultTabStops(width),
		onScroll:              onScroll,
		onClearScrollback:     onClearScrollback,
		onBreakScrollbackWrap: onBreakScrollbackWrap,
	}
	t.scr = t.main
	p := ansi.NewParser()
	p.SetParamsSize(parser.MaxParamsSize)
	p.SetDataSize(4096)
	p.SetHandler(ansi.Handler{
		Print:     t.handlePrint,
		Execute:   t.handleControl,
		HandleCsi: t.handleCsi,
		HandleEsc: t.handleEsc,
		HandleOsc: t.handleOsc,
	})
	t.parser = p
	return t
}

func (t *Terminal) Width() int        { return t.scr.width }
func (t *Terminal) Height() int       { return t.scr.height }
func (t *Terminal) IsAltScreen() bool { return t.scr == t.alt }
func (t *Terminal) CursorPosition() (int, int) {
	t.flushGrapheme()
	return t.scr.curX, t.scr.curY
}
func (t *Terminal) ScrollRegion() (top, bottom int) {
	return t.scr.scrollTop, t.scr.scrollBottom
}

// ResetParser returns the ANSI state machine to GroundState and discards any
// partial grapheme buffer. Used after lossy pending-ring drops so a cut inside
// an OSC/DCS/CSI sequence never swallows subsequent valid output.
func (t *Terminal) ResetParser() {
	t.parser.Reset()
	t.grapheme = t.grapheme[:0]
}

// Write advances the terminal state with raw PTY output bytes.
func (t *Terminal) Write(p []byte) {
	for i := 0; i < len(p); {
		if t.parser.State() == parser.GroundState && p[i] >= 0x20 && p[i] < 0x7f {
			start := i
			for i < len(p) && p[i] >= 0x20 && p[i] < 0x7f {
				i++
			}
			if len(t.grapheme) > 0 {
				t.flushGrapheme()
			}
			end := i
			// Keep the last ASCII byte in t.grapheme if a non-ASCII combining mark
			// could follow immediately (either next in p or at the start of the next chunk).
			if (i == len(p) || p[i] >= 0x80) && end > start {
				end--
			}
			for j := start; j < end; j++ {
				t.putGrapheme(asciiStrings[p[j]], 1)
			}
			if end < i {
				t.grapheme = append(t.grapheme[:0], p[end])
			}
			continue
		}
		t.parser.Advance(p[i])
		i++
	}
}

func isPrintableASCII(r rune) bool {
	return r >= 0x20 && r < 0x7f
}

func (t *Terminal) handlePrint(r rune) {
	if isPrintableASCII(r) {
		if len(t.grapheme) == 1 && isPrintableASCII(rune(t.grapheme[0])) {
			t.putGrapheme(asciiStrings[t.grapheme[0]], 1)
			t.grapheme[0] = byte(r)
			return
		}
		if len(t.grapheme) > 0 {
			t.flushGrapheme()
		}
		t.grapheme = append(t.grapheme[:0], byte(r))
		return
	}
	if len(t.grapheme) >= 64 {
		t.flushGrapheme()
	}
	t.grapheme = utf8.AppendRune(t.grapheme, r)
}

func (t *Terminal) flushGrapheme() {
	if len(t.grapheme) == 0 {
		return
	}
	if len(t.grapheme) == 1 && isPrintableASCII(rune(t.grapheme[0])) {
		t.putGrapheme(asciiStrings[t.grapheme[0]], 1)
		t.grapheme = t.grapheme[:0]
		return
	}
	remaining := t.grapheme
	for len(remaining) > 0 {
		cluster, width := ansi.FirstGraphemeCluster(remaining, ansi.GraphemeWidth)
		if len(cluster) == 0 {
			break
		}
		if width > 0 {
			t.putGrapheme(string(cluster), width)
		}
		remaining = remaining[len(cluster):]
	}
	t.grapheme = t.grapheme[:0]
}

func (t *Terminal) putGrapheme(content string, width int) {
	s := t.scr
	if width < 1 {
		return
	}
	if width > s.width {
		width = s.width
	}
	t.lastGrapheme = content
	t.lastWidth = width

	if s.atPhantom {
		if t.autoWrap {
			s.lines[s.curY].wrapCols = s.width
			t.index()
			s.curX = 0
		} else {
			s.atPhantom = false
		}
	}
	if width > 1 && s.curX+width > s.width {
		if t.autoWrap {
			// Wide grapheme does not fit in the final column: leave padding cell
			// blank and mark this row wrapped at curX so reflow joins cleanly
			// without inserting a phantom space.
			row := &s.lines[s.curY]
			clearWideOverlap(row.cells, s.curX, 1, s.blankCell())
			row.cells[s.curX] = s.blankCell()
			row.wrapCols = s.curX
			t.index()
			s.curX = 0
		} else {
			// With DECAWM off, never store a Width>1 cell overflowing the final
			// column (which would trigger an unexpected autowrap on snapshot replay).
			return
		}
	}

	row := &s.lines[s.curY]
	if t.insertMode {
		t.insertCellsOnRow(row, s.curX, width, s.blankCell())
	}
	clearWideOverlap(row.cells, s.curX, width, s.blankCell())
	row.cells[s.curX] = uv.Cell{
		Content: content,
		Width:   width,
		Style:   s.pen,
		Link:    s.link,
	}
	for k := 1; k < width && s.curX+k < s.width; k++ {
		row.cells[s.curX+k] = uv.Cell{
			Width: 0,
			Style: s.pen,
			Link:  s.link,
		}
	}
	if s.curX+width >= s.width {
		s.curX = s.width - 1
		s.atPhantom = t.autoWrap
	} else {
		s.curX += width
		s.atPhantom = false
	}
}

func clearWideOverlap(cells []uv.Cell, x, width int, blank uv.Cell) {
	n := len(cells)
	// Clear any wide cell whose right continuation starts before x.
	if x >= 0 && x < n && cells[x].Width == 0 {
		for j := x - 1; j >= 0; j-- {
			if cells[j].Width > 1 {
				for k := j; k < n && k < j+cells[j].Width; k++ {
					cells[k] = blank
				}
				break
			}
			if cells[j].Width != 0 {
				break
			}
		}
	}
	// Clear any wide cell starting inside [x, x+width).
	end := min(n, x+width)
	for i := max(0, x); i < end; i++ {
		if w := cells[i].Width; w > 1 {
			for k := i; k < n && k < i+w; k++ {
				cells[k] = blank
			}
		}
	}
}

func (t *Terminal) insertCellsOnRow(row *termRow, x, n int, blank uv.Cell) {
	w := len(row.cells)
	if n <= 0 || x < 0 || x >= w {
		return
	}
	n = min(n, w-x)
	clearWideOverlap(row.cells, x, 1, blank)
	copy(row.cells[x+n:], row.cells[x:w-n])
	for i := x; i < x+n; i++ {
		row.cells[i] = blank
	}
	// Clean up any wide cell split at the right edge.
	if w > 0 && row.cells[w-1].Width > 1 {
		row.cells[w-1] = blank
	}
	row.wrapCols = 0
}

func (t *Terminal) deleteCellsOnRow(row *termRow, x, n int, blank uv.Cell) {
	w := len(row.cells)
	if n <= 0 || x < 0 || x >= w {
		return
	}
	n = min(n, w-x)
	clearWideOverlap(row.cells, x, n, blank)
	copy(row.cells[x:], row.cells[x+n:])
	for i := w - n; i < w; i++ {
		row.cells[i] = blank
	}
	row.wrapCols = 0
}

func (t *Terminal) handleControl(b byte) {
	t.flushGrapheme()
	s := t.scr
	switch b {
	case ansi.BS:
		if s.curX > 0 {
			s.curX--
		}
		s.atPhantom = false
	case ansi.HT:
		s.curX = t.nextTabStop(s.curX, 1, s.width)
		s.atPhantom = false
	case ansi.LF, ansi.VT, ansi.FF:
		s.lines[s.curY].wrapCols = 0
		t.index()
		if t.lineFeedNewLn {
			s.curX = 0
		}
	case ansi.CR:
		s.curX = 0
		s.atPhantom = false
	case ansi.IND:
		t.index()
	case ansi.RI:
		t.reverseIndex()
	}
}

func (t *Terminal) handleEsc(cmd ansi.Cmd) {
	t.flushGrapheme()
	if cmd.Prefix() != 0 || cmd.Intermediate() != 0 {
		return
	}
	switch cmd.Final() {
	case '7': // DECSC
		t.scr.saveCursor()
	case '8': // DECRC
		t.scr.restoreCursor()
	case 'D': // IND
		t.index()
	case 'E': // NEL
		t.scr.lines[t.scr.curY].wrapCols = 0
		t.index()
		t.scr.curX = 0
	case 'H': // HTS
		t.setTabStop(t.scr.curX)
	case 'M': // RI
		t.reverseIndex()
	case 'c': // RIS
		t.fullReset()
	}
}

func (t *Terminal) fullReset() {
	w, h := t.main.width, t.main.height
	main := newTermScreen(w, h)
	alt := newTermScreen(w, h)
	t.main = &main
	t.alt = &alt
	t.scr = t.main
	t.autoWrap = true
	t.insertMode = false
	t.lineFeedNewLn = false
	t.tabStops = defaultTabStops(w)
	t.lastGrapheme = ""
	t.lastWidth = 0
	if t.onBreakScrollbackWrap != nil {
		t.onBreakScrollbackWrap()
	}
}

func (t *Terminal) index() {
	s := t.scr
	if s.curY == s.scrollBottom {
		t.scrollUp(s.scrollTop, s.scrollBottom, 1, true)
	} else if s.curY < s.height-1 {
		s.curY++
	}
	s.atPhantom = false
}

func (t *Terminal) reverseIndex() {
	s := t.scr
	if s.curY == s.scrollTop {
		t.scrollDown(s.scrollTop, s.scrollBottom, 1)
	} else if s.curY > 0 {
		s.curY--
	}
	s.atPhantom = false
}

func (t *Terminal) scrollUp(top, bottom, n int, saveScrollback bool) {
	s := t.scr
	if n <= 0 || top < 0 || bottom >= s.height || top > bottom {
		return
	}
	regionLen := bottom - top + 1
	n = min(n, regionLen)
	if saveScrollback && s == t.main && top == 0 {
		for i := 0; i < n; i++ {
			t.emitScrollbackRow(s.lines[i])
		}
	}
	blank := s.pen
	copy(s.lines[top:bottom-n+1], s.lines[top+n:bottom+1])
	for i := bottom - n + 1; i <= bottom; i++ {
		s.lines[i] = newTermRow(s.width)
		if blank.Bg != nil {
			s.lines[i].clear(blank)
		}
	}
}

func (t *Terminal) scrollDown(top, bottom, n int) {
	s := t.scr
	if n <= 0 || top < 0 || bottom >= s.height || top > bottom {
		return
	}
	regionLen := bottom - top + 1
	n = min(n, regionLen)
	if s == t.main && top == 0 && t.onBreakScrollbackWrap != nil {
		t.onBreakScrollbackWrap()
	}
	blank := s.pen
	copy(s.lines[top+n:bottom+1], s.lines[top:bottom-n+1])
	for i := top; i < top+n; i++ {
		s.lines[i] = newTermRow(s.width)
		if blank.Bg != nil {
			s.lines[i].clear(blank)
		}
	}
}

func (t *Terminal) emitScrollbackRow(r termRow) {
	if t.onScroll == nil {
		return
	}
	text, width := renderTermRow(r)
	firstWidth := 0
	if width > 0 && len(r.cells) > 0 {
		firstWidth = max(1, r.cells[0].Width)
	}
	t.onScroll(ScrollbackLine{
		Text:       text,
		Wrapped:    r.wrapCols > 0,
		Width:      width,
		FirstWidth: firstWidth,
		WrapWidth:  len(r.cells),
	})
}

func (t *Terminal) handleCsi(cmd ansi.Cmd, params ansi.Params) {
	t.flushGrapheme()
	if cmd.Intermediate() != 0 {
		return
	}
	s := t.scr
	if cmd.Prefix() == '?' {
		if cmd.Final() == 'h' || cmd.Final() == 'l' {
			t.handlePrivateMode(cmd.Final() == 'h', params)
		}
		return
	}
	if cmd.Prefix() != 0 {
		return
	}

	switch cmd.Final() {
	case 'm': // SGR
		uv.ReadStyle(params, &s.pen)
	case 'A': // CUU
		n, _, _ := params.Param(0, 1)
		n = max(1, n)
		minY := 0
		if s.curY >= s.scrollTop && s.curY <= s.scrollBottom {
			minY = s.scrollTop
		}
		s.curY = max(minY, s.curY-n)
		s.atPhantom = false
	case 'B', 'e': // CUD / VPR
		n, _, _ := params.Param(0, 1)
		n = max(1, n)
		maxY := s.height - 1
		if s.curY >= s.scrollTop && s.curY <= s.scrollBottom {
			maxY = s.scrollBottom
		}
		s.curY = min(maxY, s.curY+n)
		s.atPhantom = false
	case 'C', 'a': // CUF / HPR
		n, _, _ := params.Param(0, 1)
		n = max(1, n)
		s.curX = min(s.width-1, s.curX+n)
		s.atPhantom = false
	case 'D': // CUB
		n, _, _ := params.Param(0, 1)
		n = max(1, n)
		s.curX = max(0, s.curX-n)
		s.atPhantom = false
	case 'E': // CNL
		n, _, _ := params.Param(0, 1)
		n = max(1, n)
		maxY := s.height - 1
		if s.curY >= s.scrollTop && s.curY <= s.scrollBottom {
			maxY = s.scrollBottom
		}
		s.curY = min(maxY, s.curY+n)
		s.curX = 0
		s.atPhantom = false
	case 'F': // CPL
		n, _, _ := params.Param(0, 1)
		n = max(1, n)
		minY := 0
		if s.curY >= s.scrollTop && s.curY <= s.scrollBottom {
			minY = s.scrollTop
		}
		s.curY = max(minY, s.curY-n)
		s.curX = 0
		s.atPhantom = false
	case 'G', '`': // CHA / HPA
		n, _, _ := params.Param(0, 1)
		s.curX = clamp(n-1, 0, s.width-1)
		s.atPhantom = false
	case 'd': // VPA
		n, _, _ := params.Param(0, 1)
		y := n - 1
		if s.originMode {
			s.curY = clamp(s.scrollTop+y, s.scrollTop, s.scrollBottom)
		} else {
			s.curY = clamp(y, 0, s.height-1)
		}
		s.atPhantom = false
	case 'H', 'f': // CUP / HVP
		row, _, _ := params.Param(0, 1)
		col, _, _ := params.Param(1, 1)
		y := max(0, row-1)
		x := max(0, col-1)
		if s.originMode {
			s.curY = clamp(s.scrollTop+y, s.scrollTop, s.scrollBottom)
		} else {
			s.curY = clamp(y, 0, s.height-1)
		}
		s.curX = clamp(x, 0, s.width-1)
		s.atPhantom = false
	case 'I': // CHT
		n, _, _ := params.Param(0, 1)
		s.curX = t.nextTabStop(s.curX, max(1, n), s.width)
		s.atPhantom = false
	case 'Z': // CBT
		n, _, _ := params.Param(0, 1)
		s.curX = t.prevTabStop(s.curX, max(1, n))
		s.atPhantom = false
	case 'g': // TBC
		n, _, _ := params.Param(0, 0)
		switch n {
		case 0:
			t.clearTabStop(s.curX)
		case 3:
			t.clearAllTabStops()
		}
	case 'J': // ED
		n, _, _ := params.Param(0, 0)
		t.eraseDisplay(n)
	case 'K': // EL
		n, _, _ := params.Param(0, 0)
		t.eraseLine(n)
	case 'X': // ECH
		n, _, _ := params.Param(0, 1)
		n = max(1, n)
		row := &s.lines[s.curY]
		end := min(s.width, s.curX+n)
		blank := s.blankCell()
		clearWideOverlap(row.cells, s.curX, end-s.curX, blank)
		for x := s.curX; x < end; x++ {
			row.cells[x] = blank
		}
		if end >= s.width {
			row.wrapCols = 0
		}
		s.atPhantom = false
	case '@': // ICH
		n, _, _ := params.Param(0, 1)
		t.insertCellsOnRow(&s.lines[s.curY], s.curX, max(1, n), s.blankCell())
		s.atPhantom = false
	case 'P': // DCH
		n, _, _ := params.Param(0, 1)
		t.deleteCellsOnRow(&s.lines[s.curY], s.curX, max(1, n), s.blankCell())
		s.atPhantom = false
	case 'L': // IL
		n, _, _ := params.Param(0, 1)
		if s.curY >= s.scrollTop && s.curY <= s.scrollBottom {
			t.scrollDown(s.curY, s.scrollBottom, max(1, n))
			s.curX = 0
		}
		s.atPhantom = false
	case 'M': // DL
		n, _, _ := params.Param(0, 1)
		if s.curY >= s.scrollTop && s.curY <= s.scrollBottom {
			if s == t.main && s.curY == 0 && t.onBreakScrollbackWrap != nil {
				t.onBreakScrollbackWrap()
			}
			t.scrollUp(s.curY, s.scrollBottom, max(1, n), false)
			s.curX = 0
		}
		s.atPhantom = false
	case 'S': // SU
		n, _, _ := params.Param(0, 1)
		t.scrollUp(s.scrollTop, s.scrollBottom, max(1, n), true)
	case 'T': // SD
		n, _, _ := params.Param(0, 1)
		t.scrollDown(s.scrollTop, s.scrollBottom, max(1, n))
	case 'b': // REP
		if t.lastGrapheme != "" && t.lastWidth > 0 {
			n, _, _ := params.Param(0, 1)
			n = clamp(n, 1, s.width*s.height)
			g, w := t.lastGrapheme, t.lastWidth
			for range n {
				t.putGrapheme(g, w)
			}
		}
	case 'r': // DECSTBM
		top, _, _ := params.Param(0, 1)
		bottom, _, _ := params.Param(1, s.height)
		if top < 1 {
			top = 1
		}
		if bottom < 1 || bottom > s.height {
			bottom = s.height
		}
		if top < bottom {
			s.scrollTop = top - 1
			s.scrollBottom = bottom - 1
			s.curX = 0
			if s.originMode {
				s.curY = s.scrollTop
			} else {
				s.curY = 0
			}
			s.atPhantom = false
		}
	case 's': // SCOSC (only when no params)
		if len(params) == 0 {
			s.saveCursor()
		}
	case 'u': // SCORC
		s.restoreCursor()
	case 'h', 'l': // SM / RM
		set := cmd.Final() == 'h'
		params.ForEach(0, func(_ int, mode int, more bool) {
			if more {
				return
			}
			switch mode {
			case 4:
				t.insertMode = set
			case 20:
				t.lineFeedNewLn = set
			}
		})
	}
}

func (t *Terminal) handlePrivateMode(set bool, params ansi.Params) {
	params.ForEach(0, func(_ int, mode int, more bool) {
		if more {
			return
		}
		switch mode {
		case 6: // DECOM
			t.scr.originMode = set
			t.scr.curX = 0
			if set {
				t.scr.curY = t.scr.scrollTop
			} else {
				t.scr.curY = 0
			}
			t.scr.atPhantom = false
		case 7: // DECAWM
			t.autoWrap = set
		case 47:
			if set && t.scr != t.alt {
				t.alt.curX = clamp(t.main.curX, 0, t.alt.width-1)
				t.alt.curY = clamp(t.main.curY, 0, t.alt.height-1)
				t.alt.atPhantom = false
				t.scr = t.alt
			} else if !set && t.scr != t.main {
				t.main.curX = clamp(t.alt.curX, 0, t.main.width-1)
				t.main.curY = clamp(t.alt.curY, 0, t.main.height-1)
				t.main.atPhantom = false
				t.scr = t.main
			}
		case 1047:
			if set {
				t.alt.pen = uv.Style{}
				t.alt.originMode = false
				t.clearScreen(t.alt)
				t.alt.link = uv.Link{}
				t.alt.scrollTop = 0
				t.alt.scrollBottom = t.alt.height - 1
				t.alt.curX = clamp(t.main.curX, 0, t.alt.width-1)
				t.alt.curY = clamp(t.main.curY, 0, t.alt.height-1)
				t.alt.atPhantom = false
				t.scr = t.alt
			} else {
				t.alt.pen = uv.Style{}
				t.alt.originMode = false
				t.clearScreen(t.alt)
				t.alt.link = uv.Link{}
				t.alt.scrollTop = 0
				t.alt.scrollBottom = t.alt.height - 1
				t.main.curX = clamp(t.alt.curX, 0, t.main.width-1)
				t.main.curY = clamp(t.alt.curY, 0, t.main.height-1)
				t.main.atPhantom = false
				t.scr = t.main
			}
		case 1049:
			if set {
				if t.scr == t.main {
					t.main.saveCursor()
				}
				t.alt.pen = uv.Style{}
				t.alt.originMode = false
				t.clearScreen(t.alt)
				t.alt.link = uv.Link{}
				t.alt.curX, t.alt.curY = 0, 0
				t.alt.atPhantom = false
				t.alt.scrollTop = 0
				t.alt.scrollBottom = t.alt.height - 1
				t.scr = t.alt
			} else if t.scr == t.alt {
				t.scr = t.main
				t.main.restoreCursor()
			}
		}
	})
}

func (t *Terminal) clearScreen(s *termScreen) {
	for y := range s.lines {
		s.lines[y].clear(s.pen)
	}
}

// SetAltScreen forces the active screen buffer to match the synchronous mode
// tracker after lossy shadow-ring drops.
func (t *Terminal) SetAltScreen(alt bool) {
	if alt {
		t.scr = t.alt
	} else {
		t.scr = t.main
	}
}

func (t *Terminal) eraseDisplay(n int) {
	s := t.scr
	blank := s.blankCell()
	switch n {
	case 0: // cursor to end of screen
		row := &s.lines[s.curY]
		clearWideOverlap(row.cells, s.curX, s.width-s.curX, blank)
		for x := s.curX; x < s.width; x++ {
			row.cells[x] = blank
		}
		row.wrapCols = 0
		for y := s.curY + 1; y < s.height; y++ {
			s.lines[y].clear(s.pen)
		}
		if s == t.main && s.curY == 0 && s.curX == 0 && t.onBreakScrollbackWrap != nil {
			t.onBreakScrollbackWrap()
		}
	case 1: // start of screen to cursor
		for y := 0; y < s.curY; y++ {
			s.lines[y].clear(s.pen)
		}
		row := &s.lines[s.curY]
		clearWideOverlap(row.cells, 0, s.curX+1, blank)
		for x := 0; x <= s.curX && x < s.width; x++ {
			row.cells[x] = blank
		}
		if s.curX >= s.width-1 {
			row.wrapCols = 0
		}
		if s == t.main && t.onBreakScrollbackWrap != nil {
			t.onBreakScrollbackWrap()
		}
	case 2: // clear entire viewport without pushing frames into scrollback
		t.clearScreen(s)
		if s == t.main && t.onBreakScrollbackWrap != nil {
			t.onBreakScrollbackWrap()
		}
	case 3: // clear scrollback only (matches xterm and tmux; leaves viewport intact)
		if s == t.main && t.onClearScrollback != nil {
			t.onClearScrollback()
		}
	}
	s.atPhantom = false
}

func (t *Terminal) eraseLine(n int) {
	s := t.scr
	row := &s.lines[s.curY]
	blank := s.blankCell()
	switch n {
	case 0: // cursor to end of line
		clearWideOverlap(row.cells, s.curX, s.width-s.curX, blank)
		for x := s.curX; x < s.width; x++ {
			row.cells[x] = blank
		}
		row.wrapCols = 0
	case 1: // start of line to cursor
		clearWideOverlap(row.cells, 0, s.curX+1, blank)
		for x := 0; x <= s.curX && x < s.width; x++ {
			row.cells[x] = blank
		}
		if s.curX >= s.width-1 {
			row.wrapCols = 0
		}
		if s == t.main && s.curY == 0 && t.onBreakScrollbackWrap != nil {
			t.onBreakScrollbackWrap()
		}
	case 2: // entire line
		row.clear(s.pen)
		if s == t.main && s.curY == 0 && t.onBreakScrollbackWrap != nil {
			t.onBreakScrollbackWrap()
		}
	}
	s.atPhantom = false
}

// Resize resizes both screens. The main screen reflows soft-wrapped logical
// lines to the new column width (pushing top overflow into scrollback if
// needed); the alternate screen crops/pads in place like xterm.
func (t *Terminal) Resize(width, height int) {
	t.flushGrapheme()
	width = max(1, width)
	height = max(1, height)
	if t.main.width == width && t.main.height == height && t.alt.width == width && t.alt.height == height {
		return
	}
	t.reflowMain(width, height)
	resizeAltScreen(t.alt, width, height)
	t.resizeTabStops(width)
}

func defaultTabStops(width int) []bool {
	stops := make([]bool, max(1, width))
	for x := 8; x < len(stops); x += 8 {
		stops[x] = true
	}
	return stops
}

func (t *Terminal) resizeTabStops(width int) {
	if width <= len(t.tabStops) {
		return
	}
	oldLen := len(t.tabStops)
	next := make([]bool, width)
	copy(next, t.tabStops)
	for x := ((oldLen + 7) / 8) * 8; x < width; x += 8 {
		if x > 0 {
			next[x] = true
		}
	}
	t.tabStops = next
}

func (t *Terminal) setTabStop(col int) {
	if col < 0 {
		return
	}
	if col >= len(t.tabStops) {
		t.resizeTabStops(col + 1)
	}
	t.tabStops[col] = true
}

func (t *Terminal) clearTabStop(col int) {
	if col >= 0 && col < len(t.tabStops) {
		t.tabStops[col] = false
	}
}

func (t *Terminal) clearAllTabStops() {
	clear(t.tabStops)
}

func (t *Terminal) nextTabStop(curX, count, width int) int {
	if width <= 1 {
		return 0
	}
	x := curX
	for range count {
		found := false
		limit := min(width, len(t.tabStops))
		for col := x + 1; col < limit; col++ {
			if t.tabStops[col] {
				x = col
				found = true
				break
			}
		}
		if !found {
			return width - 1
		}
	}
	return x
}

func (t *Terminal) prevTabStop(curX, count int) int {
	x := curX
	for range count {
		found := false
		for col := min(x-1, len(t.tabStops)-1); col >= 0; col-- {
			if t.tabStops[col] {
				x = col
				found = true
				break
			}
		}
		if !found {
			return 0
		}
	}
	return x
}

func resizeAltScreen(s *termScreen, width, height int) {
	if s.width == width && s.height == height {
		return
	}
	next := make([]termRow, height)
	copyRows := min(height, len(s.lines))
	for y := 0; y < copyRows; y++ {
		next[y] = newTermRow(width)
		n := min(width, len(s.lines[y].cells))
		copy(next[y].cells[:n], s.lines[y].cells[:n])
		if n > 0 && next[y].cells[n-1].Width > 1 {
			next[y].cells[n-1] = uv.EmptyCell
		}
		if s.lines[y].wrapCols > 0 && width == s.width {
			next[y].wrapCols = s.lines[y].wrapCols
		}
	}
	for y := copyRows; y < height; y++ {
		next[y] = newTermRow(width)
	}
	s.lines = next
	s.width = width
	s.height = height
	s.curX = clamp(s.curX, 0, width-1)
	s.curY = clamp(s.curY, 0, height-1)
	s.atPhantom = false
	s.scrollTop = 0
	s.scrollBottom = height - 1
	s.saved.x = clamp(s.saved.x, 0, width-1)
	s.saved.y = clamp(s.saved.y, 0, height-1)
}

func (t *Terminal) reflowMain(newCols, newRows int) {
	s := t.main
	if s.width == newCols && s.height == newRows {
		return
	}

	lastUsed := s.curY
	for y := s.height - 1; y > lastUsed; y-- {
		if s.lines[y].wrapCols > 0 || trimmedCellEnd(s.lines[y].cells) > 0 {
			lastUsed = y
			break
		}
	}

	out := make([]termRow, 0, max(newRows, lastUsed+1))
	newCurX, newCurY := 0, 0
	newAtPhantom := false
	cursorPlaced := false

	for y0 := 0; y0 <= lastUsed; {
		var logical []uv.Cell
		hasCursor := false
		cursorCol := 0

		y := y0
		for {
			r := s.lines[y]
			if y == s.curY {
				hasCursor = true
				if s.atPhantom {
					end := r.wrapCols
					if end <= 0 {
						end = s.width
					}
					cursorCol = len(logical) + end
				} else {
					cursorCol = len(logical) + s.curX
				}
			}
			if r.wrapCols > 0 && y < lastUsed {
				end := min(r.wrapCols, len(r.cells))
				logical = append(logical, r.cells[:end]...)
				y++
				continue
			}
			end := trimmedCellEnd(r.cells)
			logical = append(logical, r.cells[:end]...)
			y++
			break
		}
		y0 = y

		curRow := newTermRow(newCols)
		col := 0
		placedInLine := false
		for i := 0; i < len(logical); {
			c := logical[i]
			if c.Width == 0 {
				i++
				continue
			}
			step := 1
			for i+step < len(logical) && logical[i+step].Width == 0 {
				step++
			}
			w := max(1, c.Width)
			if w == 1 && newCols > 1 && len(c.Content) > 1 {
				if measured := ansi.GraphemeWidth.StringWidth(c.Content); measured > 1 {
					w = measured
				}
			}
			if w > newCols {
				w = newCols
			}
			if col+w > newCols && col > 0 {
				curRow.wrapCols = col
				out = append(out, curRow)
				curRow = newTermRow(newCols)
				col = 0
			}
			if hasCursor && !placedInLine && cursorCol >= i && cursorCol < i+step {
				newCurX = col
				newCurY = len(out)
				newAtPhantom = false
				placedInLine = true
				cursorPlaced = true
			}
			placed := c
			placed.Width = w
			curRow.cells[col] = placed
			for k := 1; k < w && col+k < newCols; k++ {
				curRow.cells[col+k] = uv.Cell{Width: 0, Style: placed.Style}
			}
			col += w
			i += step
		}

		if hasCursor && !placedInLine {
			extra := max(0, cursorCol-len(logical))
			target := col + extra
			if target >= newCols {
				newCurX = newCols - 1
				newCurY = len(out)
				newAtPhantom = (extra == 0 && col == newCols) || (s.atPhantom && newCols == s.width && target == newCols)
			} else {
				newCurX = target
				newCurY = len(out)
				newAtPhantom = false
			}
			cursorPlaced = true
		}
		curRow.wrapCols = 0
		out = append(out, curRow)
	}

	if !cursorPlaced {
		newCurX = clamp(s.curX, 0, newCols-1)
		newCurY = clamp(s.curY, 0, max(0, len(out)-1))
	}

	if len(out) > newRows {
		overflow := len(out) - newRows
		if newCurY < overflow {
			overflow = newCurY
		}
		for i := 0; i < overflow; i++ {
			t.emitScrollbackRow(out[i])
		}
		keepEnd := min(len(out), overflow+newRows)
		out = out[overflow:keepEnd]
		newCurY -= overflow
	}
	for len(out) < newRows {
		out = append(out, newTermRow(newCols))
	}

	s.lines = out
	s.width = newCols
	s.height = newRows
	s.curX = clamp(newCurX, 0, newCols-1)
	s.curY = clamp(newCurY, 0, newRows-1)
	s.atPhantom = newAtPhantom
	s.scrollTop = 0
	s.scrollBottom = newRows - 1
	s.saved.x = clamp(s.saved.x, 0, newCols-1)
	s.saved.y = clamp(s.saved.y, 0, newRows-1)
}

// RenderRowTrimmed renders row y of the active screen with trailing default
// blank cells trimmed.
func (t *Terminal) RenderRowTrimmed(y int) (string, bool) {
	t.flushGrapheme()
	if y < 0 || y >= len(t.scr.lines) {
		return "", false
	}
	cells := t.scr.lines[y].cells
	end := trimmedCellEnd(cells)
	if end == 0 {
		return "", false
	}
	return renderCellsPrefix(cells, end), true
}

// RenderMainRow renders row y of the main screen, preserving trailing spaces
// on soft-wrapped rows so replayed output reflows accurately.
func (t *Terminal) RenderMainRow(y int) RenderedRow {
	t.flushGrapheme()
	return renderScreenRow(t.main, y)
}

// RenderAltRow renders row y of the alternate screen, preserving trailing spaces
// and soft-wrap metadata so long wrapped lines (such as URLs) remain continuous
// across reconnect snapshots.
func (t *Terminal) RenderAltRow(y int) RenderedRow {
	t.flushGrapheme()
	return renderScreenRow(t.alt, y)
}

func renderScreenRow(s *termScreen, y int) RenderedRow {
	if y < 0 || y >= len(s.lines) {
		return RenderedRow{}
	}
	r := s.lines[y]
	text, width := renderTermRow(r)
	firstWidth := 0
	if width > 0 && len(r.cells) > 0 {
		firstWidth = max(1, r.cells[0].Width)
	}
	return RenderedRow{
		Text:       text,
		Wrapped:    r.wrapCols > 0,
		Width:      width,
		FirstWidth: firstWidth,
	}
}

func (t *Terminal) handleOsc(cmd int, data []byte) {
	t.flushGrapheme()
	if cmd != 8 {
		return
	}
	parts := strings.SplitN(string(data), ";", 3)
	if len(parts) != 3 {
		return
	}
	url := sanitizeCellContent(parts[2])
	if url == "" {
		t.scr.link = uv.Link{}
		return
	}
	t.scr.link = uv.Link{
		Params: sanitizeCellContent(parts[1]),
		URL:    url,
	}
}

func renderTermRow(r termRow) (string, int) {
	if r.wrapCols > 0 {
		end := min(r.wrapCols, len(r.cells))
		if end == 0 {
			return "", 0
		}
		return renderCellsPrefix(r.cells, end), end
	}
	end := trimmedCellEnd(r.cells)
	if end == 0 {
		return "", 0
	}
	return renderCellsPrefix(r.cells, end), end
}

func trimmedCellEnd(cells []uv.Cell) int {
	for x := len(cells) - 1; x >= 0; x-- {
		cell := &cells[x]
		if cell.Width == 0 {
			return x + 1
		}
		content := sanitizeCellContent(cell.Content)
		if (content != "" && content != " ") || !cell.Style.IsZero() || !cell.Link.IsZero() {
			return min(len(cells), x+max(1, cell.Width))
		}
	}
	return 0
}

func renderCellsPrefix(cells []uv.Cell, end int) string {
	if end <= 0 {
		return ""
	}
	var line strings.Builder
	line.Grow(end + 16)
	var lastStyle uv.Style
	var lastLink uv.Link
	style := ""
	for x := range end {
		cell := &cells[x]
		if cell.Width == 0 {
			continue
		}
		if !cell.Link.Equal(&lastLink) {
			lastLink = cell.Link
			if cell.Link.IsZero() {
				line.WriteString("\x1b]8;;\x1b\\")
			} else {
				line.WriteString("\x1b]8;")
				line.WriteString(cell.Link.Params)
				line.WriteByte(';')
				line.WriteString(cell.Link.URL)
				line.WriteString("\x1b\\")
			}
		}
		if !cell.Style.Equal(&lastStyle) {
			lastStyle = cell.Style
			next := ""
			if !cell.Style.IsZero() {
				next = cell.Style.String()
			}
			if next != style {
				if style != "" {
					line.WriteString("\x1b[0m")
				}
				line.WriteString(next)
				style = next
			}
		}
		content := sanitizeCellContent(cell.Content)
		if content == "" {
			content = " "
		}
		line.WriteString(content)
	}
	if !lastLink.IsZero() {
		line.WriteString("\x1b]8;;\x1b\\")
	}
	if style != "" {
		line.WriteString("\x1b[0m")
	}
	return line.String()
}

func clamp(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func sanitizeCellContent(raw string) string {
	if len(raw) == 0 {
		return ""
	}
	if len(raw) == 1 {
		b := raw[0]
		if b >= 0x20 && b != 0x7f {
			return raw
		}
		return ""
	}
	clean := true
	for _, r := range raw {
		if unicode.IsControl(r) {
			clean = false
			break
		}
	}
	if clean {
		return raw
	}
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, raw)
}
