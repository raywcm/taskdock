package daemon

import (
	"bytes"
	"fmt"
	"sort"
	"sync"
	"sync/atomic"

	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/ansi/parser"
	"github.com/charmbracelet/x/vt"
	"github.com/raywcm/taskdock/internal/config"
	"github.com/raywcm/taskdock/internal/task"
	"github.com/raywcm/taskdock/internal/vtscreen"
)

const (
	maxShadowPending        = 1024 * 1024
	shadowWriteChunkBytes   = 32 * 1024
	shadowStagingScrollback = 4096
	defaultSnapshotBytes    = config.DefaultBurstLimitKB * 1024
	minSnapshotBytes        = config.MinBurstLimitKB * 1024
	maxScrollbackStoreBytes = config.MaxBurstLimitKB * 1024
)

// scrollbackLog stores pre-rendered scrollback lines bounded by their actual
// wire byte size so snapshots can scale up to MaxBurstLimitKB without retaining
// tens of megabytes of vt cell structs.
type scrollbackLog struct {
	lines      []string
	head       int
	totalBytes int
	maxBytes   int
}

func (l *scrollbackLog) push(line string) {
	if l.maxBytes <= 0 {
		return
	}
	lineBytes := len(line) + 5 // "\r\n" + "\x1b[K"
	l.lines = append(l.lines, line)
	l.totalBytes += lineBytes
	for l.totalBytes > l.maxBytes && l.head < len(l.lines) {
		l.totalBytes -= len(l.lines[l.head]) + 5
		l.lines[l.head] = ""
		l.head++
	}
	if l.head >= 256 && l.head*2 >= len(l.lines) {
		remaining := copy(l.lines, l.lines[l.head:])
		clear(l.lines[remaining:])
		l.lines = l.lines[:remaining]
		l.head = 0
	}
}

func (l *scrollbackLog) tail(maxBytes int) []string {
	if maxBytes <= 0 || l.head >= len(l.lines) {
		return nil
	}
	total := 0
	start := len(l.lines)
	for i := len(l.lines) - 1; i >= l.head; i-- {
		lineBytes := len(l.lines[i]) + 5 // "\r\n" + "\x1b[K"
		if total+lineBytes > maxBytes {
			break
		}
		total += lineBytes
		start = i
	}
	for start < len(l.lines) && l.lines[start] == "" {
		start++
	}
	if start >= len(l.lines) {
		return nil
	}
	return l.lines[start:]
}

type shadowResizeOp struct {
	bytes []byte
	size  task.Size
}

type shadowRing struct {
	buf  []byte
	head int
	full bool
}

func (r *shadowRing) write(p []byte) {
	if len(p) == 0 {
		return
	}
	if len(p) >= maxShadowPending {
		if len(r.buf) < maxShadowPending {
			r.buf = make([]byte, maxShadowPending)
		}
		copy(r.buf, p[len(p)-maxShadowPending:])
		r.head = 0
		r.full = true
		return
	}
	if !r.full && len(r.buf)+len(p) <= maxShadowPending {
		r.buf = append(r.buf, p...)
		r.head = len(r.buf)
		return
	}
	if len(r.buf) < maxShadowPending {
		next := make([]byte, maxShadowPending)
		copy(next, r.buf)
		r.head = len(r.buf)
		r.buf = next
	}
	n := copy(r.buf[r.head:], p)
	r.head += n
	if r.head == maxShadowPending {
		r.head = 0
		r.full = true
	}
	if n < len(p) {
		r.head = copy(r.buf, p[n:])
		r.full = true
	}
}

func (r *shadowRing) take() []byte {
	if !r.full {
		if r.head == 0 {
			return nil
		}
		out := append([]byte(nil), r.buf[:r.head]...)
		r.buf = r.buf[:0]
		r.head = 0
		return out
	}
	out := make([]byte, maxShadowPending)
	n := copy(out, r.buf[r.head:])
	copy(out[n:], r.buf[:r.head])
	r.head = 0
	r.full = false
	return out
}

// trackedPrivateModes lists DEC private modes restored across reconnects or
// overflow resyncs. Screen buffer modes (47/1047/1049) and cursor visibility
// (25) are handled explicitly alongside the screen snapshot.
var trackedPrivateModes = map[int]bool{
	1:    true, // DECCKM application cursor keys
	6:    true, // DECOM origin mode
	7:    true, // DECAWM autowrap
	9:    true, // X10 mouse
	1000: true, // normal mouse tracking
	1001: true, // hilite mouse tracking
	1002: true, // button-event mouse tracking
	1003: true, // any-event mouse tracking
	1004: true, // focus events
	1005: true, // UTF-8 mouse
	1006: true, // SGR mouse
	1015: true, // URXVT mouse
	1016: true, // SGR-Pixels mouse
	2004: true, // bracketed paste
}

// shadowScreen observes PTY output passively inside the broker daemon.
// It never intercepts or alters live passthrough bytes and never sends replies
// back to the PTY; it exists solely to synthesize reconnect and overflow-resync
// snapshots.
//
// Lock ordering: emuMu -> mu (Write acquires only mu so PTY pump throughput is
// never throttled by VT emulation during multi-megabyte bursts).
type shadowScreen struct {
	emuMu      sync.Mutex
	e          *vt.Emulator
	scrollback scrollbackLog

	mu           sync.Mutex
	parser       *ansi.Parser
	pending      shadowRing
	resizeOps    []shadowResizeOp
	opsBytes     int
	wake         chan struct{}
	stop         chan struct{}
	workerDone   chan struct{}
	drainDone    chan struct{}
	closing      atomic.Bool
	hasOutput    bool
	altScreen    bool
	cursorHidden bool
	cursorStyle  int // -1 = unset
	keypadApp    bool
	insertMode   bool
	modes        map[int]bool
	pen          uv.Style
}

func newShadowScreen(size task.Size) *shadowScreen {
	cols := min(512, max(1, int(size.Cols)))
	rows := min(256, max(1, int(size.Rows)))
	e := vtscreen.New(cols, rows)
	e.SetScrollbackSize(shadowStagingScrollback)
	// Match standard xterm ED 2 on the main screen: clear the viewport without
	// pushing full-screen redraw frames into scrollback on every repaint.
	e.RegisterCsiHandler('J', func(params ansi.Params) bool {
		n, _, _ := params.Param(0, 0)
		if n != 2 || e.IsAltScreen() {
			return false
		}
		for y := 0; y < e.Height(); y++ {
			for x := 0; x < e.Width(); x++ {
				e.SetCell(x, y, nil)
			}
		}
		return true
	})
	s := &shadowScreen{
		e:           e,
		scrollback:  scrollbackLog{maxBytes: maxScrollbackStoreBytes},
		wake:        make(chan struct{}, 1),
		stop:        make(chan struct{}),
		workerDone:  make(chan struct{}),
		drainDone:   make(chan struct{}),
		cursorStyle: -1,
		modes:       make(map[int]bool),
	}
	s.parser = s.newModeParser()
	// Discard emulator replies passively so x/vt's internal reply pipe never
	// blocks while keeping the real terminal as the sole responder.
	go func() {
		defer close(s.drainDone)
		buf := make([]byte, 4096)
		for {
			_, err := e.Read(buf)
			if err != nil || s.closing.Load() {
				return
			}
		}
	}()
	go s.runWorker()
	return s
}

func (s *shadowScreen) runWorker() {
	defer close(s.workerDone)
	for {
		select {
		case <-s.stop:
			return
		case <-s.wake:
			s.emuMu.Lock()
			s.flushPendingLocked()
			s.emuMu.Unlock()
		}
	}
}

func (s *shadowScreen) flushPendingLocked() {
	s.mu.Lock()
	ops := s.resizeOps
	s.resizeOps = nil
	s.opsBytes = 0
	chunk := s.pending.take()
	s.mu.Unlock()
	if s.closing.Load() {
		return
	}
	for _, op := range ops {
		if len(op.bytes) > 0 {
			s.writeEmulatorLocked(op.bytes)
		}
		s.applyEmulatorResizeLocked(op.size)
	}
	if len(chunk) > 0 {
		s.writeEmulatorLocked(chunk)
	}
}

func (s *shadowScreen) writeEmulatorLocked(p []byte) {
	for len(p) > 0 {
		n := min(len(p), shadowWriteChunkBytes)
		_, _ = s.e.Write(p[:n])
		s.drainScrollbackLocked()
		p = p[n:]
	}
}

func (s *shadowScreen) drainScrollbackLocked() {
	sbLen := s.e.ScrollbackLen()
	if sbLen <= 0 {
		return
	}
	for y := 0; y < sbLen; y++ {
		line, _ := vtscreen.RenderScrollbackRowTrimmed(s.e, y)
		s.scrollback.push(line)
	}
	if sb := s.e.Scrollback(); sb != nil {
		clear(sb.Lines())
	}
	s.e.ClearScrollback()
}

func (s *shadowScreen) applyEmulatorResizeLocked(size task.Size) {
	cols := min(512, max(1, int(size.Cols)))
	rows := min(256, max(1, int(size.Rows)))
	if s.e.Width() == cols && s.e.Height() == rows {
		return
	}
	s.e.Resize(cols, rows)
}

func (s *shadowScreen) newModeParser() *ansi.Parser {
	p := ansi.NewParser()
	p.SetDataSize(1)
	p.SetHandler(ansi.Handler{
		HandleEsc: func(cmd ansi.Cmd) {
			if cmd.Prefix() != 0 || cmd.Intermediate() != 0 {
				return
			}
			switch cmd.Final() {
			case '=':
				s.keypadApp = true
			case '>':
				s.keypadApp = false
			case 'c':
				s.resetModes()
			}
		},
		HandleCsi: func(cmd ansi.Cmd, params ansi.Params) {
			if cmd == 'm' {
				uv.ReadStyle(params, &s.pen)
				return
			}
			if cmd.Intermediate() == ' ' && cmd.Prefix() == 0 && cmd.Final() == 'q' {
				value, _, _ := params.Param(0, 0)
				if value >= 0 && value <= 6 {
					s.cursorStyle = value
				}
				return
			}
			if cmd.Intermediate() != 0 || (cmd.Final() != 'h' && cmd.Final() != 'l') {
				return
			}
			set := cmd.Final() == 'h'
			params.ForEach(0, func(_ int, mode int, more bool) {
				if more {
					return
				}
				if cmd.Prefix() == 0 && mode == 4 {
					s.insertMode = set
					return
				}
				if cmd.Prefix() != '?' {
					return
				}
				switch mode {
				case 47, 1047, 1049:
					s.altScreen = set
					return
				case 25:
					s.cursorHidden = !set
					return
				}
				if !trackedPrivateModes[mode] {
					return
				}
				if set && (mode == 9 || (mode >= 1000 && mode <= 1003)) {
					for _, other := range []int{9, 1000, 1001, 1002, 1003} {
						delete(s.modes, other)
					}
				}
				s.modes[mode] = set
			})
		},
	})
	return p
}

func (s *shadowScreen) resetModes() {
	s.altScreen = false
	s.cursorHidden = false
	s.cursorStyle = -1
	s.keypadApp = false
	s.insertMode = false
	s.pen = uv.Style{}
	clear(s.modes)
}

func (s *shadowScreen) scanModesLocked(p []byte) {
	for i := 0; i < len(p); {
		if s.parser.State() == parser.GroundState {
			esc := bytes.IndexByte(p[i:], 0x1b)
			csi := bytes.IndexByte(p[i:], 0x9b)
			next := esc
			if csi >= 0 && (next < 0 || csi < next) {
				next = csi
			}
			if next < 0 {
				return
			}
			i += next
		}
		s.parser.Advance(p[i])
		i++
	}
}

func (s *shadowScreen) Write(p []byte) {
	if len(p) == 0 || s.closing.Load() {
		return
	}
	s.mu.Lock()
	if s.closing.Load() {
		s.mu.Unlock()
		return
	}
	s.hasOutput = true
	s.scanModesLocked(p)
	s.pending.write(p)
	s.mu.Unlock()
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// Resize enqueues a non-blocking viewport resize at the current stream boundary
// so rapid window drags never stall PTY input or socket control frames behind
// synchronous VT emulation. Snapshots flush any pending resizes before render.
func (s *shadowScreen) Resize(size task.Size) {
	if size.Validate() != nil || s.closing.Load() {
		return
	}
	s.mu.Lock()
	if s.closing.Load() {
		s.mu.Unlock()
		return
	}
	tail := s.pending.take()
	if len(tail) == 0 && len(s.resizeOps) > 0 {
		s.resizeOps[len(s.resizeOps)-1].size = size
	} else {
		for len(s.resizeOps) > 0 && s.opsBytes+len(tail) > maxShadowPending {
			s.opsBytes -= len(s.resizeOps[0].bytes)
			s.resizeOps[0].bytes = nil
			if len(s.resizeOps) > 1 {
				s.resizeOps = s.resizeOps[1:]
			} else {
				s.resizeOps = s.resizeOps[:0]
			}
		}
		s.opsBytes += len(tail)
		s.resizeOps = append(s.resizeOps, shadowResizeOp{bytes: tail, size: size})
	}
	s.mu.Unlock()
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// AltScreen reports whether the observed PTY stream is currently in an
// alternate screen buffer (?47/?1047/?1049).
func (s *shadowScreen) AltScreen() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.altScreen
}

// ModesSnapshot returns only the escape sequences needed to restore active
// terminal modes, cursor visibility/style, and pen without rewriting cells.
func (s *shadowScreen) ModesSnapshot() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.hasOutput {
		return nil
	}
	var b bytes.Buffer
	s.writeModesLocked(&b)
	return b.Bytes()
}

// AttachSnapshot renders the current terminal screen and active modes for a
// newly attached native client using the default byte budget.
func (s *shadowScreen) AttachSnapshot() []byte {
	return s.AttachSnapshotLimit(defaultSnapshotBytes)
}

// AttachSnapshotLimit renders the current terminal screen and retained
// scrollback bounded to maxBytes.
func (s *shadowScreen) AttachSnapshotLimit(maxBytes int) []byte {
	return s.snapshot(false, maxBytes)
}

// ResyncSnapshot renders a full-screen synchronization sequence after a slow
// client's output queue overflowed and skipped intermediate bytes.
func (s *shadowScreen) ResyncSnapshot() []byte {
	return s.ResyncSnapshotLimit(defaultSnapshotBytes)
}

// ResyncSnapshotLimit renders a full-screen synchronization sequence bounded
// to maxBytes.
func (s *shadowScreen) ResyncSnapshotLimit(maxBytes int) []byte {
	return s.snapshot(true, maxBytes)
}

func (s *shadowScreen) snapshot(fullReset bool, maxBytes int) []byte {
	if s.closing.Load() {
		return nil
	}
	if maxBytes <= 0 {
		maxBytes = defaultSnapshotBytes
	} else {
		maxBytes = min(maxScrollbackStoreBytes, max(minSnapshotBytes, maxBytes))
	}
	s.emuMu.Lock()
	defer s.emuMu.Unlock()
	s.flushPendingLocked()
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.hasOutput {
		return nil
	}
	return s.renderLocked(fullReset, maxBytes)
}

func (s *shadowScreen) renderLocked(fullReset bool, maxBytes int) []byte {
	var b bytes.Buffer
	height := s.e.Height()
	pos := s.e.CursorPosition()
	curY := min(max(0, pos.Y), max(0, height-1))
	curX := min(max(0, pos.X), max(0, s.e.Width()-1))

	if s.altScreen {
		b.WriteString("\x1b[?2026h\x1b[?1049h\x1b[?25l\x1b[0m\x1b[r\x1b[H\x1b[2J")
		for y := 0; y < height; y++ {
			if row, ok := vtscreen.RenderRowTrimmed(s.e, y); ok {
				fmt.Fprintf(&b, "\x1b[%d;1H%s", y+1, row)
			}
		}
		fmt.Fprintf(&b, "\x1b[%d;%dH", curY+1, curX+1)
		s.writeModesLocked(&b)
		b.WriteString("\x1b[?2026l")
		return b.Bytes()
	}

	rows := make([]string, height)
	lastRow := -1
	for y := 0; y < height; y++ {
		if row, ok := vtscreen.RenderRowTrimmed(s.e, y); ok {
			rows[y] = row
			lastRow = y
		}
	}
	// Main-screen attach & overflow resync: stream retained scrollback up to the
	// remaining byte budget followed by the visible viewport inside Synchronized
	// Output. Overflow resync first leaves any alternate screen and clears both
	// viewport and scrollback so partial leaked burst prefixes are wiped cleanly.
	var modes bytes.Buffer
	s.writeModesLocked(&modes)
	endRow := max(lastRow, curY)
	viewportBytes := 0
	for y := 0; y <= endRow; y++ {
		viewportBytes += len(rows[y]) + 5
	}
	const frameOverhead = 64
	scrollbackBudget := max(0, maxBytes-viewportBytes-modes.Len()-frameOverhead)
	sbRows := s.scrollback.tail(scrollbackBudget)
	if !fullReset && len(sbRows) == 0 && lastRow < 0 && curY == 0 && curX == 0 {
		return modes.Bytes()
	}
	if fullReset {
		b.WriteString("\x1b[?2026h\x1b[?1049l\x1b[?25l\x1b[0m\x1b[r\x1b[H\x1b[2J\x1b[3J")
	} else {
		b.WriteString("\x1b[?2026h\x1b[?25l\x1b[0m")
	}
	emitted := 0
	for _, line := range sbRows {
		if emitted > 0 {
			b.WriteString("\r\n")
		}
		b.WriteString(line)
		b.WriteString("\x1b[K")
		emitted++
	}
	for y := 0; y <= endRow; y++ {
		if emitted > 0 {
			b.WriteString("\r\n")
		}
		b.WriteString(rows[y])
		b.WriteString("\x1b[K")
		emitted++
	}
	if curY < endRow {
		fmt.Fprintf(&b, "\x1b[%dA", endRow-curY)
	}
	fmt.Fprintf(&b, "\x1b[%dG", curX+1)
	b.Write(modes.Bytes())
	b.WriteString("\x1b[?2026l")
	return b.Bytes()
}

func (s *shadowScreen) writeModesLocked(b *bytes.Buffer) {
	keys := make([]int, 0, len(s.modes))
	for k := range s.modes {
		keys = append(keys, k)
	}
	sort.Ints(keys)
	for _, mode := range keys {
		if s.modes[mode] {
			fmt.Fprintf(b, "\x1b[?%dh", mode)
		} else if mode == 7 {
			b.WriteString("\x1b[?7l")
		}
	}
	if s.insertMode {
		b.WriteString("\x1b[4h")
	}
	if s.keypadApp {
		b.WriteString("\x1b=")
	}
	if s.cursorStyle >= 0 {
		fmt.Fprintf(b, "\x1b[%d q", s.cursorStyle)
	}
	if s.cursorHidden {
		b.WriteString("\x1b[?25l")
	} else {
		b.WriteString("\x1b[?25h")
	}
	if !s.pen.IsZero() {
		b.WriteString(s.pen.String())
	}
}

func (s *shadowScreen) Close() {
	if s == nil {
		return
	}
	if !s.closing.Swap(true) {
		close(s.stop)
	}
	<-s.workerDone
	s.emuMu.Lock()
	// Trigger one DSR reply so the drain goroutine exits before e.Close()
	// writes x/vt's non-atomic closed field.
	_, _ = s.e.Write([]byte("\x1b[6n"))
	<-s.drainDone
	_ = s.e.Close()
	s.emuMu.Unlock()
}
