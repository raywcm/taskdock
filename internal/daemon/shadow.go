package daemon

import (
	"bytes"
	"fmt"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/ansi/parser"
	"github.com/raywcm/taskdock/internal/config"
	"github.com/raywcm/taskdock/internal/protocol"
	"github.com/raywcm/taskdock/internal/task"
	"github.com/raywcm/taskdock/internal/vtscreen"
)

const (
	maxShadowPending        = 4 * 1024 * 1024
	shadowRingShrinkCap     = 256 * 1024
	shadowWriteChunkBytes   = 32 * 1024
	maxFlushChunkBytes      = 64 * 1024
	maxResizeFlushWait      = 250 * time.Millisecond
	defaultSnapshotBytes    = config.DefaultBurstLimitKB * 1024
	minSnapshotBytes        = config.MinSwitchLimitKB * 1024
	maxScrollbackStoreBytes = config.MaxBurstLimitKB * 1024
	maxDetachCheckpoints    = 8
	maxDetachLagBytes       = 64 * 1024
	maxShadowCols           = 4096
	maxShadowRows           = 2048
	maxShadowCells          = 512 * 1024
)

// scrollbackLog stores pre-rendered scrollback lines bounded by their actual
// wire byte size so snapshots can scale up to MaxBurstLimitKB without retaining
// tens of megabytes of vt cell structs. Each entry retains soft-wrap metadata
// so replayed snapshots reflow cleanly when the terminal width changes.
type scrollbackLog struct {
	lines       []vtscreen.ScrollbackLine
	head        int
	totalBytes  int
	maxBytes    int
	totalSeq    uint64
	epoch       uint64
	curByteSeq  uint64
	lastByteSeq uint64
}

func (l *scrollbackLog) push(line vtscreen.ScrollbackLine) {
	l.totalSeq++
	l.lastByteSeq = l.curByteSeq
	if l.maxBytes <= 0 {
		return
	}
	lineBytes := len(line.Text) + 5 // conservative upper bound for "\r\n" + "\x1b[K"
	l.lines = append(l.lines, line)
	l.totalBytes += lineBytes
	for l.totalBytes > l.maxBytes && l.head < len(l.lines) {
		l.totalBytes -= len(l.lines[l.head].Text) + 5
		l.lines[l.head] = vtscreen.ScrollbackLine{}
		l.head++
	}
	if l.head >= 256 && l.head*2 >= len(l.lines) {
		remaining := copy(l.lines, l.lines[l.head:])
		clear(l.lines[remaining:])
		l.lines = l.lines[:remaining]
		l.head = 0
	}
}

func (l *scrollbackLog) clear() {
	clear(l.lines)
	l.lines = l.lines[:0]
	l.head = 0
	l.totalBytes = 0
	l.epoch++
	l.lastByteSeq = l.curByteSeq
}

func (l *scrollbackLog) breakLastWrap() {
	if len(l.lines) > l.head {
		l.lines[len(l.lines)-1].Wrapped = false
	}
}

func (l *scrollbackLog) since(sinceSeq uint64, maxBytes int) ([]vtscreen.ScrollbackLine, bool) {
	if sinceSeq > l.totalSeq {
		return nil, false
	}
	if sinceSeq == l.totalSeq {
		return nil, true
	}
	retained := uint64(len(l.lines) - l.head)
	firstSeq := l.totalSeq - retained
	if sinceSeq < firstSeq {
		return nil, false
	}
	start := l.head + int(sinceSeq-firstSeq)
	total := 0
	for i := start; i < len(l.lines); i++ {
		total += len(l.lines[i].Text) + 5
		if total > maxBytes {
			return nil, false
		}
	}
	return l.lines[start:], true
}

func (l *scrollbackLog) tailLines(n int) []vtscreen.ScrollbackLine {
	if n <= 0 || l.head >= len(l.lines) {
		return nil
	}
	start := max(l.head, len(l.lines)-n)
	return l.lines[start:]
}

func (l *scrollbackLog) tail(maxBytes int) []vtscreen.ScrollbackLine {
	if maxBytes <= 0 || l.head >= len(l.lines) {
		return nil
	}
	total := 0
	start := len(l.lines)
	for i := len(l.lines) - 1; i >= l.head; i-- {
		lineBytes := len(l.lines[i].Text) + 5 // conservative upper bound for "\r\n" + "\x1b[K"
		if total+lineBytes > maxBytes {
			break
		}
		total += lineBytes
		start = i
	}
	for start < len(l.lines) && !l.lines[start].Wrapped && l.lines[start].Text == "" {
		start++
	}
	if start >= len(l.lines) {
		return nil
	}
	return l.lines[start:]
}

type shadowOp struct {
	bytes    []byte
	endSeq   uint64
	dropped  bool
	isResize bool
	size     task.Size
	isDetach bool
}

type detachCheckpoint struct {
	byteSeq           uint64
	sbSeq             uint64
	sbEpoch           uint64
	lastScrollByteSeq uint64
}

type shadowRing struct {
	buf  []byte
	head int
	size int
}

func (r *shadowRing) empty() bool { return r.size == 0 }

func (r *shadowRing) shrinkIfEmpty() {
	if r.size != 0 {
		return
	}
	r.head = 0
	if cap(r.buf) > shadowRingShrinkCap {
		r.buf = nil
	} else if r.buf != nil {
		r.buf = r.buf[:0]
	}
}

func (r *shadowRing) write(p []byte) bool {
	if len(p) == 0 {
		return false
	}
	if len(p) >= maxShadowPending {
		dropped := r.size > 0 || len(p) > maxShadowPending
		if cap(r.buf) < maxShadowPending {
			r.buf = make([]byte, maxShadowPending)
		} else {
			r.buf = r.buf[:maxShadowPending]
		}
		copy(r.buf, p[len(p)-maxShadowPending:])
		r.head = 0
		r.size = maxShadowPending
		return dropped
	}
	// Keep small idle/burst sessions lazily allocated below shadowRingShrinkCap
	// (with head == 0) so inactive brokers do not permanently pin 4 MiB.
	if len(r.buf) < maxShadowPending {
		if r.head == 0 && r.size+len(p) <= shadowRingShrinkCap {
			r.buf = append(r.buf[:r.size], p...)
			r.size = len(r.buf)
			return false
		}
		next := make([]byte, maxShadowPending)
		if r.size > 0 {
			first := copy(next, r.buf[r.head:])
			if first < r.size {
				copy(next[first:], r.buf[:r.size-first])
			}
		}
		r.buf = next
		r.head = 0
	}
	dropped := false
	if over := r.size + len(p) - maxShadowPending; over > 0 {
		r.head = (r.head + over) % maxShadowPending
		r.size -= over
		dropped = true
	}
	tail := r.head + r.size
	if tail >= maxShadowPending {
		tail -= maxShadowPending
	}
	n := copy(r.buf[tail:], p)
	if n < len(p) {
		copy(r.buf, p[n:])
	}
	r.size += len(p)
	return dropped
}

func (r *shadowRing) take() []byte {
	if r.size == 0 {
		return nil
	}
	out := make([]byte, r.size)
	first := copy(out, r.buf[r.head:])
	if first < r.size {
		copy(out[first:], r.buf[:r.size-first])
	}
	r.size = 0
	r.shrinkIfEmpty()
	return out
}

// takeUpTo removes and returns at most maxBytes of the oldest buffered output,
// leaving the newer bytes queued.
func (r *shadowRing) takeUpTo(maxBytes int) []byte {
	if maxBytes <= 0 || r.size == 0 {
		return nil
	}
	n := min(maxBytes, r.size)
	out := make([]byte, n)
	first := copy(out, r.buf[r.head:])
	if first < n {
		copy(out[first:], r.buf[:n-first])
	}
	if n == r.size {
		r.size = 0
		r.shrinkIfEmpty()
		return out
	}
	if len(r.buf) < maxShadowPending {
		// Maintain head == 0 in small linear mode so write() can keep appending lazily.
		copy(r.buf, r.buf[r.head+n:r.head+r.size])
		r.size -= n
		r.head = 0
		r.buf = r.buf[:r.size]
		return out
	}
	r.head = (r.head + n) % maxShadowPending
	r.size -= n
	return out
}

// trackedPrivateModes lists DEC private modes restored across reconnects or
// overflow resyncs. Screen buffer modes (47/1047/1049), DECOM (6), and cursor
// visibility (25) are handled explicitly alongside the screen snapshot.
var trackedPrivateModes = map[int]bool{
	1:    true, // DECCKM application cursor keys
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

// resyncModeReset clears interactive terminal modes on full resync snapshots
// before writeModesLocked re-enables only the currently active modes.
const resyncModeReset = "\x1b[?9l\x1b[?1000l\x1b[?1001l\x1b[?1002l\x1b[?1003l\x1b[?1004l\x1b[?1005l\x1b[?1006l\x1b[?1015l\x1b[?1016l\x1b[?2004l\x1b[?1l\x1b>\x1b[20l\x1b[0 q"

// shadowScreen observes PTY output passively inside the broker daemon.
// It never intercepts or alters live passthrough bytes and never sends replies
// back to the PTY; it exists solely to synthesize reconnect and overflow-resync
// snapshots.
//
// Lock ordering: emuMu -> mu (Write acquires only mu so PTY pump throughput is
// never throttled by VT emulation during multi-megabyte bursts).
type shadowScreen struct {
	emuMu           sync.Mutex
	snapshotWaiters atomic.Int32
	e               *vtscreen.Terminal
	actualSize      task.Size
	scrollback      scrollbackLog
	checkpoints     []detachCheckpoint
	needsAltSync    bool

	mu                  sync.Mutex
	parser              *ansi.Parser
	pending             shadowRing
	pendingDropped      bool
	streamSeq           uint64
	enqueueSeq          uint64
	ops                 []shadowOp
	opsBytes            int
	wake                chan struct{}
	stop                chan struct{}
	workerDone          chan struct{}
	closing             atomic.Bool
	hasOutput           bool
	altScreen           bool
	cursorHidden        bool
	cursorStyle         int // -1 = unset
	keypadApp           bool
	insertMode          bool
	lineFeedNewLn       bool
	modes               map[int]bool
	mainPen             uv.Style
	savedMainPen        uv.Style
	altPen              uv.Style
	savedAltPen         uv.Style
	mainOriginMode      bool
	savedMainOriginMode bool
	altOriginMode       bool
	savedAltOriginMode  bool

	notifyMu sync.Mutex
	watchers map[chan struct{}]struct{}
}

func shadowGridSize(size task.Size) (int, int, error) {
	if err := size.Validate(); err != nil {
		return 0, 0, err
	}
	cols, rows := int(size.Cols), int(size.Rows)
	if cols > maxShadowCols || rows > maxShadowRows || cols*rows > maxShadowCells {
		return 0, 0, fmt.Errorf("terminal size %dx%d exceeds shadow screen limit (%d columns, %d rows, %d cells)", cols, rows, maxShadowCols, maxShadowRows, maxShadowCells)
	}
	return cols, rows, nil
}

func newShadowScreen(size task.Size) *shadowScreen {
	cols := max(1, int(size.Cols))
	rows := max(1, int(size.Rows))
	s := &shadowScreen{
		actualSize:  size,
		scrollback:  scrollbackLog{maxBytes: maxScrollbackStoreBytes},
		wake:        make(chan struct{}, 1),
		stop:        make(chan struct{}),
		workerDone:  make(chan struct{}),
		cursorStyle: -1,
		modes:       make(map[int]bool),
	}
	s.e = vtscreen.NewTerminal(cols, rows, s.scrollback.push, s.scrollback.clear, s.scrollback.breakLastWrap)
	s.parser = s.newModeParser()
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
			for {
				if s.closing.Load() {
					return
				}
				if s.snapshotWaiters.Load() > 0 {
					break
				}
				s.emuMu.Lock()
				more := s.flushPendingStepLocked(maxFlushChunkBytes)
				s.emuMu.Unlock()
				if !more {
					break
				}
			}
		}
	}
}

func (s *shadowScreen) applyFlushWorkLocked(work []shadowOp) {
	if s.closing.Load() {
		return
	}
	changed := false
	anyDropped := false
	for _, op := range work {
		if op.dropped {
			anyDropped = true
			s.scrollback.epoch++
			s.scrollback.lastByteSeq = op.endSeq
			s.e.ResetParser()
		}
		if len(op.bytes) > 0 {
			s.writeEmulatorLocked(op.bytes, op.endSeq)
			changed = true
		}
		if op.isResize {
			s.applyEmulatorResizeLocked(op.size)
			changed = true
		}
		if op.isDetach {
			s.recordCheckpointLocked(op.endSeq)
		}
	}
	if anyDropped {
		s.needsAltSync = true
	}
	if s.needsAltSync {
		s.mu.Lock()
		empty := s.pending.empty() && len(s.ops) == 0
		alt := s.altScreen
		s.mu.Unlock()
		if empty {
			s.needsAltSync = false
			if s.e.IsAltScreen() != alt {
				s.e.SetAltScreen(alt)
				changed = true
			}
		}
	}
	if changed {
		s.notifyWatchers()
	}
}

// flushPendingStepLocked drains up to maxBytes of queued ops/output into the
// emulator and reports whether more remains queued. Caller must hold emuMu.
func (s *shadowScreen) flushPendingStepLocked(maxBytes int) bool {
	if maxBytes <= 0 {
		maxBytes = maxFlushChunkBytes
	}
	s.mu.Lock()
	if s.closing.Load() {
		s.mu.Unlock()
		return false
	}
	budget := maxBytes
	var work []shadowOp
	popped := 0
	for i := 0; i < len(s.ops) && budget > 0; i++ {
		op := s.ops[i]
		if len(op.bytes) > budget {
			rem := uint64(len(op.bytes) - budget)
			sliceEndSeq := op.endSeq
			if sliceEndSeq >= rem {
				sliceEndSeq -= rem
			}
			work = append(work, shadowOp{bytes: op.bytes[:budget], endSeq: sliceEndSeq, dropped: op.dropped})
			op.bytes = op.bytes[budget:]
			op.dropped = false
			s.ops[i] = op
			s.opsBytes -= budget
			budget = 0
			break
		}
		s.ops[i] = shadowOp{}
		popped++
		s.opsBytes -= len(op.bytes)
		work = append(work, op)
		budget -= len(op.bytes)
	}
	if popped > 0 {
		remaining := copy(s.ops, s.ops[popped:])
		clear(s.ops[remaining:])
		if remaining == 0 {
			s.ops = nil
		} else {
			s.ops = s.ops[:remaining]
		}
	}
	if budget > 0 {
		chunk := s.pending.takeUpTo(budget)
		if len(chunk) > 0 || s.pendingDropped {
			work = append(work, shadowOp{bytes: chunk, endSeq: s.streamSeq, dropped: s.pendingDropped})
			s.pendingDropped = false
		}
	}
	more := len(s.ops) > 0 || !s.pending.empty()
	s.mu.Unlock()
	s.applyFlushWorkLocked(work)
	return more
}

// flushPendingLocked drains all pending writes/ops currently queued into the
// emulator. Callers must hold emuMu.
func (s *shadowScreen) flushPendingLocked() {
	for s.flushPendingStepLocked(maxShadowPending) {
	}
}

// Watch registers a non-blocking update signal fired after new PTY output or
// resize changes are applied to the shadow screen.
func (s *shadowScreen) Watch() (<-chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	s.notifyMu.Lock()
	if s.watchers == nil {
		s.watchers = make(map[chan struct{}]struct{})
	}
	s.watchers[ch] = struct{}{}
	s.notifyMu.Unlock()
	return ch, func() {
		s.notifyMu.Lock()
		delete(s.watchers, ch)
		s.notifyMu.Unlock()
	}
}

func (s *shadowScreen) notifyWatchers() {
	s.notifyMu.Lock()
	for ch := range s.watchers {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
	s.notifyMu.Unlock()
}

func (s *shadowScreen) lockEmuForSnapshot() func() {
	s.snapshotWaiters.Add(1)
	s.emuMu.Lock()
	return func() {
		s.snapshotWaiters.Add(-1)
		s.emuMu.Unlock()
		if !s.closing.Load() {
			select {
			case s.wake <- struct{}{}:
			default:
			}
		}
	}
}

func (s *shadowScreen) hasPendingResizeLocked() bool {
	for _, op := range s.ops {
		if op.isResize {
			return true
		}
	}
	return false
}

// flushSnapshotLocked drains queued output into the emulator until the queue
// is empty, or leaves the remaining backlog to the background worker when a
// producer keeps writing while it drains. If a resize op is still queued, it
// spends up to maxResizeFlushWait so newly joined clients still render at the
// requested dimensions when possible without risking attach timeouts. It always
// returns with s.mu locked.
func (s *shadowScreen) flushSnapshotLocked() {
	var resizeDeadline time.Time
	for {
		s.mu.Lock()
		if s.closing.Load() || (s.pending.empty() && len(s.ops) == 0) {
			return
		}
		seq := s.enqueueSeq
		s.mu.Unlock()
		s.flushPendingStepLocked(maxFlushChunkBytes)
		s.mu.Lock()
		if s.closing.Load() || (s.pending.empty() && len(s.ops) == 0) {
			return
		}
		if s.enqueueSeq != seq {
			if !s.hasPendingResizeLocked() {
				return
			}
			if resizeDeadline.IsZero() {
				resizeDeadline = time.Now().Add(maxResizeFlushWait)
			}
			if time.Now().After(resizeDeadline) {
				return
			}
		}
		s.mu.Unlock()
	}
}

// PreviewSnapshot returns the bottom maxLines of rendered SGR-styled screen
// content for read-only browsing without altering PTY size or state.
func (s *shadowScreen) PreviewSnapshot(maxLines int) protocol.PreviewMessage {
	if s == nil || s.closing.Load() {
		return protocol.PreviewMessage{}
	}
	if maxLines <= 0 {
		maxLines = 40
	}
	unlockEmu := s.lockEmuForSnapshot()
	defer unlockEmu()
	s.flushSnapshotLocked()
	defer s.mu.Unlock()

	width := s.e.Width()
	height := s.e.Height()
	curX, curY := s.e.CursorPosition()
	if width > 0 {
		curX = min(max(0, curX), width-1)
	} else {
		curX = 0
	}
	if height > 0 {
		curY = min(max(0, curY), height-1)
	} else {
		curY = 0
	}
	reportCols, reportRows := width, height
	if s.actualSize.Cols > 0 && s.actualSize.Rows > 0 {
		reportCols, reportRows = int(s.actualSize.Cols), int(s.actualSize.Rows)
	}
	msg := protocol.PreviewMessage{
		AltScreen: s.altScreen,
		Cols:      reportCols,
		Rows:      reportRows,
		CursorX:   curX,
		CursorY:   curY,
		HasCursor: true,
	}
	if !s.hasOutput {
		return msg
	}

	var lines []string
	if s.altScreen {
		raw := make([]string, height)
		end := -1
		for y := 0; y < height; y++ {
			if row, ok := s.e.RenderRowTrimmed(y); ok {
				raw[y] = row
				end = y
			}
		}
		if end >= 0 {
			start := max(0, end+1-maxLines)
			lines = raw[start : end+1]
		}
	} else {
		rows := make([]vtscreen.RenderedRow, height)
		lastRow := -1
		for y := 0; y < height; y++ {
			row := s.e.RenderMainRow(y)
			rows[y] = row
			if row.Width > 0 {
				lastRow = y
			}
		}
		viewCount := lastRow + 1
		if viewCount > 0 {
			if viewCount >= maxLines {
				start := viewCount - maxLines
				lines = make([]string, 0, maxLines)
				for y := start; y <= lastRow; y++ {
					lines = append(lines, rows[y].Text)
				}
			} else {
				sb := s.scrollback.tailLines(maxLines - viewCount)
				lines = make([]string, 0, len(sb)+viewCount)
				for _, line := range sb {
					lines = append(lines, line.Text)
				}
				for y := 0; y <= lastRow; y++ {
					lines = append(lines, rows[y].Text)
				}
			}
		} else if len(s.scrollback.lines) > s.scrollback.head {
			sb := s.scrollback.tailLines(maxLines)
			lines = make([]string, 0, len(sb))
			for _, line := range sb {
				lines = append(lines, line.Text)
			}
		}
	}

	// Keep the serialized JSON frame comfortably inside protocol.MaxPayload (64 KiB)
	// by accounting for JSON string escaping (\x1b, <, >, &, control chars -> \uXXXX).
	const maxPreviewBytes = 56 * 1024
	total := 0
	start := len(lines)
	for i := len(lines) - 1; i >= 0; i-- {
		lineBytes := jsonEscapedLen(lines[i]) + 3 // quotes + comma
		if total+lineBytes > maxPreviewBytes && start < len(lines) {
			break
		}
		total += lineBytes
		start = i
	}
	if start > 0 && start < len(lines) {
		lines = append([]string(nil), lines[start:]...)
	}
	msg.Lines = lines
	return msg
}

func jsonEscapedLen(s string) int {
	n := len(s)
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x20 || c == '<' || c == '>' || c == '&' {
			n += 5 // 1 byte -> \uXXXX (6 bytes)
		} else if c == '\\' || c == '"' {
			n++
		}
	}
	return n
}

func (s *shadowScreen) recordCheckpointLocked(byteSeq uint64) {
	cp := detachCheckpoint{
		byteSeq:           byteSeq,
		sbSeq:             s.scrollback.totalSeq,
		sbEpoch:           s.scrollback.epoch,
		lastScrollByteSeq: s.scrollback.lastByteSeq,
	}
	if n := len(s.checkpoints); n > 0 && s.checkpoints[n-1].byteSeq == byteSeq {
		s.checkpoints[n-1] = cp
		return
	}
	if len(s.checkpoints) >= maxDetachCheckpoints {
		copy(s.checkpoints, s.checkpoints[1:])
		s.checkpoints[len(s.checkpoints)-1] = cp
		return
	}
	s.checkpoints = append(s.checkpoints, cp)
}

func (s *shadowScreen) writeEmulatorLocked(p []byte, endSeq uint64) {
	s.scrollback.curByteSeq = endSeq
	for len(p) > 0 {
		n := min(len(p), shadowWriteChunkBytes)
		s.e.Write(p[:n])
		p = p[n:]
	}
}

func (s *shadowScreen) applyEmulatorResizeLocked(size task.Size) {
	s.actualSize = size
	cols := max(1, int(size.Cols))
	rows := max(1, int(size.Rows))
	if s.e.Width() == cols && s.e.Height() == rows {
		return
	}
	s.e.Resize(cols, rows)
	s.scrollback.epoch++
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
			case '7': // DECSC
				if s.altScreen {
					s.savedAltPen = s.altPen
					s.savedAltOriginMode = s.altOriginMode
				} else {
					s.savedMainPen = s.mainPen
					s.savedMainOriginMode = s.mainOriginMode
				}
			case '8': // DECRC
				if s.altScreen {
					s.altPen = s.savedAltPen
					s.altOriginMode = s.savedAltOriginMode
				} else {
					s.mainPen = s.savedMainPen
					s.mainOriginMode = s.savedMainOriginMode
				}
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
				if s.altScreen {
					uv.ReadStyle(params, &s.altPen)
				} else {
					uv.ReadStyle(params, &s.mainPen)
				}
				return
			}
			if cmd.Prefix() == 0 && cmd.Intermediate() == 0 && cmd.Final() == 's' && len(params) == 0 {
				if s.altScreen {
					s.savedAltPen = s.altPen
					s.savedAltOriginMode = s.altOriginMode
				} else {
					s.savedMainPen = s.mainPen
					s.savedMainOriginMode = s.mainOriginMode
				}
				return
			}
			if cmd.Prefix() == 0 && cmd.Intermediate() == 0 && cmd.Final() == 'u' {
				if s.altScreen {
					s.altPen = s.savedAltPen
					s.altOriginMode = s.savedAltOriginMode
				} else {
					s.mainPen = s.savedMainPen
					s.mainOriginMode = s.savedMainOriginMode
				}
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
				if cmd.Prefix() == 0 {
					switch mode {
					case 4:
						s.insertMode = set
					case 20:
						s.lineFeedNewLn = set
					}
					return
				}
				if cmd.Prefix() != '?' {
					return
				}
				switch mode {
				case 6: // DECOM
					if s.altScreen {
						s.altOriginMode = set
					} else {
						s.mainOriginMode = set
					}
					return
				case 47:
					s.altScreen = set
					return
				case 1047:
					s.altPen = uv.Style{}
					s.altOriginMode = false
					s.altScreen = set
					return
				case 1049:
					if set {
						if !s.altScreen {
							s.savedMainPen = s.mainPen
							s.savedMainOriginMode = s.mainOriginMode
						}
						s.altPen = uv.Style{}
						s.altOriginMode = false
						s.altScreen = true
					} else if s.altScreen {
						s.altScreen = false
						s.mainPen = s.savedMainPen
						s.mainOriginMode = s.savedMainOriginMode
					}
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
	s.lineFeedNewLn = false
	s.mainPen = uv.Style{}
	s.savedMainPen = uv.Style{}
	s.altPen = uv.Style{}
	s.savedAltPen = uv.Style{}
	s.mainOriginMode = false
	s.savedMainOriginMode = false
	s.altOriginMode = false
	s.savedAltOriginMode = false
	clear(s.modes)
}

func (s *shadowScreen) scanModesLocked(p []byte) {
	for i := 0; i < len(p); {
		if s.parser.State() == parser.GroundState {
			// Fast-skip plain printable/control ASCII (< 0x80, != ESC). Never skip
			// bytes >= 0x80 so UTF-8 lead bytes enter Utf8State and continuation
			// byte 0x9B (e.g. '⠛', '望', '🐛') is not misparsed as 8-bit C1 CSI.
			for i < len(p) && p[i] < 0x80 && p[i] != 0x1b {
				i++
			}
			if i >= len(p) {
				return
			}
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
	s.streamSeq += uint64(len(p))
	s.enqueueSeq++
	s.scanModesLocked(p)
	if s.pending.write(p) {
		s.pendingDropped = true
	}
	s.mu.Unlock()
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *shadowScreen) enqueueOpLocked(op shadowOp) {
	var preservedResize *task.Size
	for len(s.ops) > 0 && s.opsBytes+len(op.bytes) > maxShadowPending {
		if len(s.ops[0].bytes) > 0 || s.ops[0].dropped {
			op.dropped = true
		}
		if s.ops[0].isResize {
			sz := s.ops[0].size
			preservedResize = &sz
		}
		s.opsBytes -= len(s.ops[0].bytes)
		s.ops[0].bytes = nil
		if len(s.ops) > 1 {
			s.ops = s.ops[1:]
		} else {
			s.ops = s.ops[:0]
		}
	}
	if preservedResize != nil && !op.isResize {
		hasNewerResize := false
		for _, existing := range s.ops {
			if existing.isResize {
				hasNewerResize = true
				break
			}
		}
		if !hasNewerResize {
			s.ops = append([]shadowOp{{
				dropped:  true,
				isResize: true,
				size:     *preservedResize,
			}}, s.ops...)
		}
	}
	s.opsBytes += len(op.bytes)
	s.ops = append(s.ops, op)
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
	dropped := s.pendingDropped
	s.pendingDropped = false
	if len(tail) == 0 && !dropped && len(s.ops) > 0 && s.ops[len(s.ops)-1].isResize && !s.ops[len(s.ops)-1].isDetach {
		s.ops[len(s.ops)-1].size = size
	} else {
		s.enqueueOpLocked(shadowOp{
			bytes:    tail,
			endSeq:   s.streamSeq,
			dropped:  dropped,
			isResize: true,
			size:     size,
		})
	}
	s.enqueueSeq++
	s.mu.Unlock()
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// RecordDetach marks a non-blocking stream boundary when a client disconnects
// so a later return to the same session can update only the viewport and newly
// scrolled lines even after megabytes of in-place spinner redraws.
func (s *shadowScreen) RecordDetach(byteSeq uint64) {
	if s.closing.Load() {
		return
	}
	s.mu.Lock()
	if s.closing.Load() {
		s.mu.Unlock()
		return
	}
	tail := s.pending.take()
	dropped := s.pendingDropped
	s.pendingDropped = false
	seq := s.streamSeq
	if byteSeq > seq {
		seq = byteSeq
	}
	if len(tail) == 0 && !dropped && len(s.ops) > 0 && s.ops[len(s.ops)-1].isDetach && s.ops[len(s.ops)-1].endSeq == seq {
		s.mu.Unlock()
		return
	}
	s.enqueueOpLocked(shadowOp{
		bytes:    tail,
		endSeq:   seq,
		dropped:  dropped,
		isDetach: true,
	})
	s.enqueueSeq++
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

// AttachTwoPhaseSnapshotLimit renders a fast visible-viewport snapshot first
// (phase 1) followed by the full scrollback+viewport snapshot (phase 2) when
// the main screen has substantial scrollback history (>1 screen or >16 KiB).
// For alternate screens or sessions with little scrollback, viewport is nil
// and full holds the standard single-phase snapshot.
func (s *shadowScreen) AttachTwoPhaseSnapshotLimit(maxBytes int) (viewport, full []byte) {
	if s.closing.Load() {
		return nil, nil
	}
	if maxBytes <= 0 {
		maxBytes = defaultSnapshotBytes
	} else {
		maxBytes = min(maxScrollbackStoreBytes, max(minSnapshotBytes, maxBytes))
	}
	unlockEmu := s.lockEmuForSnapshot()
	defer unlockEmu()
	s.flushSnapshotLocked()
	defer s.mu.Unlock()
	if !s.hasOutput {
		return nil, nil
	}
	if s.altScreen {
		return nil, s.renderLocked(false, maxBytes)
	}
	width := s.e.Width()
	height := s.e.Height()
	posX, posY := s.e.CursorPosition()
	curY := min(max(0, posY), max(0, height-1))
	curX := min(max(0, posX), max(0, width-1))

	rows := make([]vtscreen.RenderedRow, height)
	lastRow := -1
	for y := 0; y < height; y++ {
		row := s.e.RenderMainRow(y)
		rows[y] = row
		if row.Width > 0 {
			lastRow = y
		}
	}
	var modes bytes.Buffer
	s.writeModesLocked(&modes)
	scrollTop, scrollBottom := s.e.ScrollRegion()
	customScroll := height > 1 && (scrollTop > 0 || scrollBottom < height-1)
	endRow := max(lastRow, curY)
	if customScroll {
		endRow = height - 1
	}
	viewportBytes := 0
	for y := 0; y <= endRow; y++ {
		viewportBytes += len(rows[y].Text) + 5
	}
	const frameOverhead = 192
	scrollbackBudget := max(0, maxBytes-viewportBytes-modes.Len()-frameOverhead)
	sbRows := s.scrollback.tail(scrollbackBudget)
	if len(sbRows) == 0 && lastRow < 0 && curY == 0 && curX == 0 && !customScroll {
		if modes.Len() == 0 {
			return nil, nil
		}
		var wrapped bytes.Buffer
		wrapped.WriteString("\x1b[?2026h")
		wrapped.Write(modes.Bytes())
		wrapped.WriteString("\x1b[?2026l")
		return nil, wrapped.Bytes()
	}
	full = s.renderMainFrameLocked(false, sbRows, rows, endRow, curX, curY, width, viewportBytes, modes.Bytes(), customScroll, scrollTop, scrollBottom)
	sbBytes := 0
	for _, line := range sbRows {
		sbBytes += len(line.Text) + 5
	}
	if len(sbRows) <= height && sbBytes <= 16*1024 {
		return nil, full
	}
	// Include only the bottom scrollback lines that will still be visible above
	// rows[0..endRow] after phase 2, so phase 1 and phase 2 align pixel-for-pixel.
	var phase1Sb []vtscreen.ScrollbackLine
	if need := height - (endRow + 1); need > 0 && len(sbRows) > 0 {
		used := 0
		start := len(sbRows)
		for i := len(sbRows) - 1; i >= 0 && used < need; i-- {
			rowSpan := 1
			if width > 0 && sbRows[i].Width > width {
				rowSpan = (sbRows[i].Width + width - 1) / width
			}
			if used+rowSpan > need && start < len(sbRows) {
				break
			}
			used += rowSpan
			start = i
		}
		phase1Sb = sbRows[start:]
	}
	viewport = s.renderMainFrameLocked(false, phase1Sb, rows, endRow, curX, curY, width, viewportBytes, modes.Bytes(), customScroll, scrollTop, scrollBottom)
	return viewport, full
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

// DeltaSnapshotLimit renders an incremental main-screen update containing only
// newly scrolled lines (since the matching detach checkpoint for sinceByteSeq)
// plus the current viewport, without clearing existing terminal scrollback.
// Returns (nil, false) when a full attach snapshot is required.
func (s *shadowScreen) DeltaSnapshotLimit(sinceByteSeq uint64, maxBytes int) ([]byte, bool) {
	if s.closing.Load() {
		return nil, false
	}
	if maxBytes <= 0 {
		maxBytes = defaultSnapshotBytes
	} else {
		maxBytes = min(maxScrollbackStoreBytes, max(minSnapshotBytes, maxBytes))
	}
	unlockEmu := s.lockEmuForSnapshot()
	defer unlockEmu()
	s.flushSnapshotLocked()
	defer s.mu.Unlock()
	if !s.hasOutput || s.altScreen {
		return nil, false
	}
	cp, ok := s.matchCheckpointLocked(sinceByteSeq)
	if !ok {
		return nil, false
	}
	return s.renderDeltaLocked(cp.sbSeq, maxBytes)
}

func (s *shadowScreen) matchCheckpointLocked(sinceByteSeq uint64) (detachCheckpoint, bool) {
	for i := len(s.checkpoints) - 1; i >= 0; i-- {
		cp := s.checkpoints[i]
		if cp.sbEpoch != s.scrollback.epoch {
			continue
		}
		if cp.byteSeq < sinceByteSeq || cp.byteSeq-sinceByteSeq > maxDetachLagBytes {
			continue
		}
		if cp.byteSeq == sinceByteSeq || cp.lastScrollByteSeq <= sinceByteSeq {
			return cp, true
		}
	}
	return detachCheckpoint{}, false
}

func (s *shadowScreen) renderDeltaLocked(sinceSbSeq uint64, maxBytes int) ([]byte, bool) {
	width := s.e.Width()
	height := s.e.Height()
	posX, posY := s.e.CursorPosition()
	curY := min(max(0, posY), max(0, height-1))
	curX := min(max(0, posX), max(0, width-1))

	rows := make([]vtscreen.RenderedRow, height)
	lastRow := -1
	for y := 0; y < height; y++ {
		row := s.e.RenderMainRow(y)
		rows[y] = row
		if row.Width > 0 {
			lastRow = y
		}
	}
	var modes bytes.Buffer
	s.writeModesLocked(&modes)
	scrollTop, scrollBottom := s.e.ScrollRegion()
	customScroll := height > 1 && (scrollTop > 0 || scrollBottom < height-1)
	endRow := max(lastRow, curY)
	// When total prior scrollback is shorter than one screen and the current
	// viewport is partially empty, prior scrollback lines may still reside in
	// the client's visible viewport rather than native scrollback; fall back to
	// a small full snapshot so \x1b[H never overwrites them.
	if sinceSbSeq > 0 && sinceSbSeq < uint64(height) && endRow+1 < height {
		return nil, false
	}
	const frameOverhead = 192
	fullViewportBytes := 0
	for y := 0; y < height; y++ {
		fullViewportBytes += len(rows[y].Text) + 5
	}
	sbBudget := max(0, maxBytes-fullViewportBytes-modes.Len()-frameOverhead)
	newSbRows, ok := s.scrollback.since(sinceSbSeq, sbBudget)
	if !ok {
		return nil, false
	}

	var b bytes.Buffer
	est := fullViewportBytes + modes.Len() + frameOverhead
	for _, line := range newSbRows {
		est += len(line.Text) + 5
	}
	b.Grow(est)
	// Repaint in place from row 1 col 1 without ED 2 or ED 3 so the client's
	// existing native scrollback buffer stays completely intact.
	b.WriteString("\x1b[?2026h\x1b]8;;\x1b\\\x1b[?7h\x1b[4l\x1b[20l\x1b[?6l\x1b[?25l\x1b[0m\x1b[r\x1b[H")
	emitEnd := endRow
	if len(newSbRows) > 0 || customScroll {
		// Emit all height viewport rows after newSbRows so the terminal scrolls
		// up by exactly len(newSbRows), pushing newSbRows into native scrollback
		// right behind the previously rendered history.
		emitEnd = height - 1
	}
	emitted := false
	prevJoined := false
	curCol := 0
	for i, line := range newSbRows {
		if emitted && !prevJoined {
			b.WriteString("\r\n")
		}
		b.WriteString(line.Text)
		joinedToNext := false
		nextFirstW := 0
		if line.Wrapped {
			if i+1 < len(newSbRows) {
				next := newSbRows[i+1]
				if next.Text != "" && (line.Width >= width || line.Width+next.FirstWidth > width) {
					joinedToNext = true
					nextFirstW = next.FirstWidth
				}
			} else if rows[0].Text != "" && (line.Width >= width || line.Width+rows[0].FirstWidth > width) {
				joinedToNext = true
				nextFirstW = rows[0].FirstWidth
			}
		}
		if joinedToNext {
			curCol = nextWrappedCol(curCol, line.Width, nextFirstW, width)
		} else {
			finalCol := curCol + line.Width
			if width <= 0 || finalCol == 0 || finalCol%width != 0 {
				b.WriteString("\x1b[K")
			}
			curCol = 0
		}
		prevJoined = joinedToNext
		emitted = true
	}
	for y := 0; y <= emitEnd; y++ {
		if emitted && !prevJoined {
			b.WriteString("\r\n")
		}
		row := rows[y]
		b.WriteString(row.Text)
		joinedToNext := false
		nextFirstW := 0
		if y < emitEnd && row.Wrapped && rows[y+1].Text != "" {
			if row.Width >= width || row.Width+rows[y+1].FirstWidth > width {
				joinedToNext = true
				nextFirstW = rows[y+1].FirstWidth
			}
		}
		if joinedToNext {
			curCol = nextWrappedCol(curCol, row.Width, nextFirstW, width)
		} else {
			finalCol := curCol + row.Width
			if width <= 0 || finalCol == 0 || finalCol%width != 0 {
				b.WriteString("\x1b[K")
			}
			curCol = 0
		}
		prevJoined = joinedToNext
		emitted = true
	}
	if len(newSbRows) == 0 && emitEnd < height-1 {
		fmt.Fprintf(&b, "\x1b[%d;1H\x1b[J", emitEnd+2)
	}
	if customScroll {
		fmt.Fprintf(&b, "\x1b[%d;%dr", scrollTop+1, scrollBottom+1)
	}
	if s.mainOriginMode {
		b.WriteString("\x1b[?6h")
		relY := clampInt(curY-scrollTop, 0, max(0, scrollBottom-scrollTop))
		fmt.Fprintf(&b, "\x1b[%d;%dH", relY+1, curX+1)
	} else {
		fmt.Fprintf(&b, "\x1b[%d;%dH", curY+1, curX+1)
	}
	b.Write(modes.Bytes())
	b.WriteString("\x1b[?2026l")
	return b.Bytes(), true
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
	unlockEmu := s.lockEmuForSnapshot()
	defer unlockEmu()
	s.flushSnapshotLocked()
	defer s.mu.Unlock()
	if !s.hasOutput {
		return nil
	}
	return s.renderLocked(fullReset, maxBytes)
}

func (s *shadowScreen) renderLocked(fullReset bool, maxBytes int) []byte {
	var b bytes.Buffer
	width := s.e.Width()
	height := s.e.Height()
	posX, posY := s.e.CursorPosition()
	curY := min(max(0, posY), max(0, height-1))
	curX := min(max(0, posX), max(0, width-1))

	if s.altScreen {
		rows := make([]vtscreen.RenderedRow, height)
		for y := 0; y < height; y++ {
			rows[y] = s.e.RenderAltRow(y)
		}
		// Enter alt screen (?1049h -> DECSC) BEFORE ?6l/?7h/4l so the saved
		// main-screen cursor and modes stay untouched for delta resume after detach.
		b.WriteString("\x1b[?2026h\x1b[?1049h\x1b]8;;\x1b\\\x1b[?7h\x1b[4l\x1b[20l\x1b[?6l\x1b[?25l\x1b[0m\x1b[r\x1b[H\x1b[2J")
		prevJoined := false
		for y := 0; y < height; y++ {
			row := rows[y]
			if row.Text == "" && !prevJoined {
				continue
			}
			if !prevJoined {
				fmt.Fprintf(&b, "\x1b[%d;1H", y+1)
			}
			b.WriteString(row.Text)
			joinedToNext := false
			if y+1 < height && row.Wrapped && rows[y+1].Text != "" {
				if row.Width >= width || row.Width+rows[y+1].FirstWidth > width {
					joinedToNext = true
				}
			}
			prevJoined = joinedToNext
		}
		scrollTop, scrollBottom := s.e.ScrollRegion()
		if height > 1 && (scrollTop > 0 || scrollBottom < height-1) {
			fmt.Fprintf(&b, "\x1b[%d;%dr", scrollTop+1, scrollBottom+1)
		}
		if s.altOriginMode {
			b.WriteString("\x1b[?6h")
			relY := clampInt(curY-scrollTop, 0, max(0, scrollBottom-scrollTop))
			fmt.Fprintf(&b, "\x1b[%d;%dH", relY+1, curX+1)
		} else {
			fmt.Fprintf(&b, "\x1b[%d;%dH", curY+1, curX+1)
		}
		if fullReset {
			b.WriteString(resyncModeReset)
		}
		s.writeModesLocked(&b)
		b.WriteString("\x1b[?2026l")
		return b.Bytes()
	}

	rows := make([]vtscreen.RenderedRow, height)
	lastRow := -1
	for y := 0; y < height; y++ {
		row := s.e.RenderMainRow(y)
		rows[y] = row
		if row.Width > 0 {
			lastRow = y
		}
	}
	// Main-screen attach & overflow resync: stream retained scrollback up to the
	// remaining byte budget followed by the visible viewport inside Synchronized
	// Output. Soft-wrapped rows omit hard CR/LF between continuations so modern
	// terminals reflow history cleanly when widened or narrowed.
	var modes bytes.Buffer
	s.writeModesLocked(&modes)
	scrollTop, scrollBottom := s.e.ScrollRegion()
	customScroll := height > 1 && (scrollTop > 0 || scrollBottom < height-1)
	endRow := max(lastRow, curY)
	if customScroll {
		endRow = height - 1
	}
	viewportBytes := 0
	for y := 0; y <= endRow; y++ {
		viewportBytes += len(rows[y].Text) + 5
	}
	const frameOverhead = 192
	scrollbackBudget := max(0, maxBytes-viewportBytes-modes.Len()-frameOverhead)
	sbRows := s.scrollback.tail(scrollbackBudget)
	if !fullReset && len(sbRows) == 0 && lastRow < 0 && curY == 0 && curX == 0 && !customScroll {
		if modes.Len() == 0 {
			return nil
		}
		var wrapped bytes.Buffer
		wrapped.WriteString("\x1b[?2026h")
		wrapped.Write(modes.Bytes())
		wrapped.WriteString("\x1b[?2026l")
		return wrapped.Bytes()
	}
	return s.renderMainFrameLocked(fullReset, sbRows, rows, endRow, curX, curY, width, viewportBytes, modes.Bytes(), customScroll, scrollTop, scrollBottom)
}

func (s *shadowScreen) renderMainFrameLocked(fullReset bool, sbRows []vtscreen.ScrollbackLine, rows []vtscreen.RenderedRow, endRow, curX, curY, width, viewportBytes int, modes []byte, customScroll bool, scrollTop, scrollBottom int) []byte {
	var b bytes.Buffer
	const frameOverhead = 192
	est := viewportBytes + len(modes) + frameOverhead
	for _, line := range sbRows {
		est += len(line.Text) + 5
	}
	b.Grow(est)
	if fullReset {
		b.WriteString("\x1b[?2026h\x1b]8;;\x1b\\\x1b[?7h\x1b[4l\x1b[20l\x1b[?6l\x1b[?1049l\x1b[?25l\x1b[0m\x1b[r\x1b[H\x1b[2J\x1b[3J")
	} else {
		// Do NOT emit ?6l here: DECOM reset homes the cursor to (1,1) and would
		// overwrite the attach banner that the client just wrote above this frame.
		b.WriteString("\x1b[?2026h\x1b]8;;\x1b\\\x1b[?7h\x1b[4l\x1b[20l\x1b[?25l\x1b[0m")
	}
	row0RunEnd := 0
	for row0RunEnd < endRow && rows[row0RunEnd].Wrapped {
		row0RunEnd++
	}
	emitted := false
	prevJoined := false
	curCol := 0
	for i, line := range sbRows {
		if emitted && !prevJoined {
			b.WriteString("\r\n")
		}
		b.WriteString(line.Text)
		joinedToNext := false
		nextFirstW := 0
		if line.Wrapped {
			sameWidth := line.WrapWidth > 0 && line.WrapWidth == width
			if i+1 < len(sbRows) {
				next := sbRows[i+1]
				if next.Text != "" && (!sameWidth || line.Width >= width || line.Width+next.FirstWidth > width) {
					joinedToNext = true
					nextFirstW = next.FirstWidth
				}
			} else if rows[0].Text != "" && curY > row0RunEnd && (!sameWidth || line.Width >= width || line.Width+rows[0].FirstWidth > width) {
				joinedToNext = true
				nextFirstW = rows[0].FirstWidth
			}
		}
		if joinedToNext {
			curCol = nextWrappedCol(curCol, line.Width, nextFirstW, width)
		} else {
			finalCol := curCol + line.Width
			if width <= 0 || finalCol == 0 || finalCol%width != 0 {
				b.WriteString("\x1b[K")
			}
			curCol = 0
		}
		prevJoined = joinedToNext
		emitted = true
	}
	for y := 0; y <= endRow; y++ {
		if emitted && !prevJoined {
			b.WriteString("\r\n")
		}
		row := rows[y]
		b.WriteString(row.Text)
		joinedToNext := false
		nextFirstW := 0
		if y < endRow && row.Wrapped && rows[y+1].Text != "" {
			if row.Width >= width || row.Width+rows[y+1].FirstWidth > width {
				joinedToNext = true
				nextFirstW = rows[y+1].FirstWidth
			}
		}
		if joinedToNext {
			curCol = nextWrappedCol(curCol, row.Width, nextFirstW, width)
		} else {
			finalCol := curCol + row.Width
			if width <= 0 || finalCol == 0 || finalCol%width != 0 {
				b.WriteString("\x1b[K")
			}
			curCol = 0
		}
		prevJoined = joinedToNext
		emitted = true
	}
	if customScroll {
		fmt.Fprintf(&b, "\x1b[%d;%dr", scrollTop+1, scrollBottom+1)
		if s.mainOriginMode {
			b.WriteString("\x1b[?6h")
			relY := clampInt(curY-scrollTop, 0, max(0, scrollBottom-scrollTop))
			fmt.Fprintf(&b, "\x1b[%d;%dH", relY+1, curX+1)
		} else {
			fmt.Fprintf(&b, "\x1b[%d;%dH", curY+1, curX+1)
		}
	} else {
		if s.mainOriginMode && fullReset {
			b.WriteString("\x1b[?6h")
		}
		if curY < endRow {
			fmt.Fprintf(&b, "\x1b[%dA", endRow-curY)
		}
		fmt.Fprintf(&b, "\x1b[%dG", curX+1)
	}
	if fullReset {
		b.WriteString(resyncModeReset)
	}
	b.Write(modes)
	b.WriteString("\x1b[?2026l")
	return b.Bytes()
}

func nextWrappedCol(curCol, rowWidth, nextFirstW, termWidth int) int {
	if termWidth <= 0 {
		return curCol + rowWidth
	}
	end := curCol + rowWidth
	if end >= termWidth {
		rem := end % termWidth
		if rem == 0 || (nextFirstW > 0 && rem+nextFirstW > termWidth) {
			return 0
		}
		return rem
	}
	if nextFirstW > 0 && end+nextFirstW > termWidth {
		return 0
	}
	return end
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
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
	if s.lineFeedNewLn {
		b.WriteString("\x1b[20h")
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
	pen := s.mainPen
	if s.altScreen {
		pen = s.altPen
	}
	if !pen.IsZero() {
		b.WriteString(pen.String())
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
}
