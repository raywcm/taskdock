package daemon

import (
	"bytes"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/raywcm/taskdock/internal/task"
)

func TestShadowScreenMainScreenSnapshotPreservesScrollbackAndCursor(t *testing.T) {
	s := newShadowScreen(task.Size{Rows: 10, Cols: 40})
	defer s.Close()

	if snap := s.AttachSnapshot(); snap != nil {
		t.Fatalf("expected nil snapshot before output, got %q", snap)
	}
	s.Write([]byte("line-one\r\nline-two\r\nprompt> "))
	snap := string(s.AttachSnapshot())
	if strings.Contains(snap, "\x1b[2J") {
		t.Fatalf("main-screen attach snapshot should not clear outer scrollback: %q", snap)
	}
	if !strings.Contains(snap, "line-one") || !strings.Contains(snap, "prompt>") {
		t.Fatalf("expected visible text in snapshot, got %q", snap)
	}
	if !strings.HasSuffix(snap, "\x1b[?25h\x1b[?2026l") {
		t.Fatalf("expected cursor visible and sync end restore, got %q", snap)
	}
}

func TestShadowScreenAltScreenSnapshotRestoresBufferAndModes(t *testing.T) {
	s := newShadowScreen(task.Size{Rows: 10, Cols: 40})
	defer s.Close()

	s.Write([]byte("\x1b[?1049h\x1b[?1000;1006h\x1b[?2004h\x1b[?25l\x1b[2;3HALT-CONTENT\x1b[4;5H"))
	snap := string(s.AttachSnapshot())
	for _, want := range []string{"\x1b[?1049h", "ALT-CONTENT", "\x1b[4;5H", "\x1b[?1000h", "\x1b[?1006h", "\x1b[?2004h", "\x1b[?25l"} {
		if !strings.Contains(snap, want) {
			t.Fatalf("expected %q in alt-screen snapshot, got %q", want, snap)
		}
	}
}

func TestShadowScreenResyncSnapshotResetsFullScreen(t *testing.T) {
	s := newShadowScreen(task.Size{Rows: 10, Cols: 40})
	defer s.Close()

	s.Write([]byte("after-burst"))
	snap := s.ResyncSnapshot()
	if !bytes.Contains(snap, []byte("\x1b[?1049l")) || !bytes.Contains(snap, []byte("\x1b[2J")) || !bytes.Contains(snap, []byte("after-burst")) {
		t.Fatalf("expected full resync reset with latest text, got %q", snap)
	}
}

func TestShadowScreenSmallChunkFloodStaysLinear(t *testing.T) {
	s := newShadowScreen(task.Size{Rows: 24, Cols: 80})
	defer s.Close()

	chunk := bytes.Repeat([]byte("X"), 1024)
	for range 18 * 1024 {
		s.Write(chunk)
	}
	s.Write([]byte("\r\nFINAL-OK"))
	snap := s.ResyncSnapshot()
	if !bytes.Contains(snap, []byte("FINAL-OK")) {
		t.Fatalf("expected final marker after 18 MiB flood, got %q", snap)
	}
}

func TestShadowScreenShrinkBeforeAttachSnapshotFitsSmallViewport(t *testing.T) {
	s := newShadowScreen(task.Size{Rows: 40, Cols: 120})
	defer s.Close()

	s.Write([]byte("\x1b[?1049h\x1b[1;1H" + strings.Repeat("=", 120) + "\x1b[40;1H" + strings.Repeat("-", 120) + "\x1b[40;90H"))
	s.Resize(task.Size{Rows: 24, Cols: 80})
	snap := string(s.AttachSnapshot())
	if strings.Contains(snap, "\x1b[40;") || strings.Contains(snap, "\x1b[25;") {
		t.Fatalf("shrunk snapshot exceeded 24 rows: %q", snap)
	}
	if strings.Contains(snap, strings.Repeat("=", 81)) || strings.Contains(snap, strings.Repeat("-", 81)) {
		t.Fatalf("shrunk snapshot exceeded 80 columns: %q", snap)
	}
	if !strings.Contains(snap, "\x1b[24;") {
		t.Fatalf("expected cursor clamped inside 24 rows, got %q", snap)
	}
}

func TestShadowScreenAsyncResizePreservesStreamOrderAndDoesNotBlockOnEmulation(t *testing.T) {
	s := newShadowScreen(task.Size{Rows: 40, Cols: 120})
	defer s.Close()

	// Simulate runWorker actively parsing inside emuMu; Resize must not stall on it.
	s.emuMu.Lock()
	s.Write([]byte("\x1b[?1049h\x1b[40;1HOLD-ROW"))
	done := make(chan struct{})
	go func() {
		s.Resize(task.Size{Rows: 24, Cols: 80})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		s.emuMu.Unlock()
		t.Fatal("shadowScreen.Resize blocked on emuMu")
	}
	s.Write([]byte("\x1b[2J\x1b[24;1HNEW-ROW-24"))
	s.emuMu.Unlock()

	snap := string(s.AttachSnapshot())
	if !strings.Contains(snap, "NEW-ROW-24") || !strings.Contains(snap, "\x1b[24;1H") || strings.Contains(snap, "OLD-ROW") {
		t.Fatalf("expected post-resize frame positioned at row 24, got %q", snap)
	}
}

func TestShadowScreenMainScreenAttachRestoresScrollbackHistory(t *testing.T) {
	s := newShadowScreen(task.Size{Rows: 10, Cols: 40})
	defer s.Close()

	for i := 1; i <= 120; i++ {
		s.Write([]byte(fmt.Sprintf("HISTORY-%03d\r\n", i)))
	}
	s.Write([]byte("LIVE-PROMPT> "))

	snap := string(s.AttachSnapshot())
	i1 := strings.Index(snap, "HISTORY-001")
	i60 := strings.Index(snap, "HISTORY-060")
	i120 := strings.Index(snap, "HISTORY-120")
	ip := strings.Index(snap, "LIVE-PROMPT>")
	if i1 < 0 || i60 < 0 || i120 < 0 || ip < 0 || !(i1 < i60 && i60 < i120 && i120 < ip) {
		t.Fatalf("expected full scrollback history in order, indices=%d,%d,%d,%d", i1, i60, i120, ip)
	}
	resync := string(s.ResyncSnapshot())
	if !strings.Contains(resync, "\x1b[H\x1b[2J\x1b[3J") || !strings.Contains(resync, "HISTORY-120") || !strings.Contains(resync, "LIVE-PROMPT>") {
		t.Fatalf("resync snapshot should reset cleanly and keep recent history + live prompt, got %q", resync)
	}
}

func TestShadowScreenMainScreenED2DoesNotPolluteScrollback(t *testing.T) {
	s := newShadowScreen(task.Size{Rows: 10, Cols: 40})
	defer s.Close()

	for i := 1; i <= 50; i++ {
		s.Write([]byte(fmt.Sprintf("\x1b[2J\x1b[HFRAME-%02d\r\n", i)))
	}
	snap := string(s.AttachSnapshot())
	if strings.Contains(snap, "FRAME-01") || !strings.Contains(snap, "FRAME-50") {
		t.Fatalf("ED 2 redraws should not accumulate stale frames in scrollback, got %q", snap)
	}
}

func TestShadowScreenScrollbackScalesWithByteBudget(t *testing.T) {
	s := newShadowScreen(task.Size{Rows: 10, Cols: 160})
	defer s.Close()

	// Write ~1.3 MiB across ~10,500 lines (~125 bytes/line, similar to real agent
	// sessions), flushing between turns so the bounded async pending ring models
	// normal multi-turn accumulation rather than an instantaneous multi-MiB flood.
	payload := strings.Repeat("x", 110)
	for i := 1; i <= 10500; i++ {
		s.Write([]byte(fmt.Sprintf("LINE-%05d %s\r\n", i, payload)))
		if i%1500 == 0 {
			s.emuMu.Lock()
			s.flushPendingLocked()
			s.emuMu.Unlock()
		}
	}

	snap64 := s.AttachSnapshotLimit(64 * 1024)
	snap256 := s.AttachSnapshotLimit(256 * 1024)
	snap512 := s.AttachSnapshot()
	snap1M := s.AttachSnapshotLimit(1024 * 1024)
	resync1M := s.ResyncSnapshotLimit(1024 * 1024)

	for _, tc := range []struct {
		name  string
		snap  []byte
		limit int
	}{
		{"64K", snap64, 64 * 1024},
		{"256K", snap256, 256 * 1024},
		{"512K", snap512, 512 * 1024},
		{"1M", snap1M, 1024 * 1024},
		{"resync-1M", resync1M, 1024 * 1024},
	} {
		if !bytes.Contains(tc.snap, []byte("\x1b[?2026h")) || !bytes.Contains(tc.snap, []byte("\x1b[?2026l")) {
			t.Fatalf("%s: expected synchronized output markers", tc.name)
		}
		if len(tc.snap) > tc.limit {
			t.Fatalf("%s: snapshot exceeded budget: got %d > %d", tc.name, len(tc.snap), tc.limit)
		}
		if len(tc.snap) < tc.limit*8/10 {
			t.Fatalf("%s: snapshot unexpectedly under-filled budget (likely hit a line cap): got %d for limit %d", tc.name, len(tc.snap), tc.limit)
		}
		if !bytes.Contains(tc.snap, []byte("LINE-10500")) {
			t.Fatalf("%s: missing newest line", tc.name)
		}
	}
	if bytes.Contains(snap64, []byte("LINE-00001")) {
		t.Fatalf("64K snapshot should drop oldest lines")
	}
	if !(len(snap64) < len(snap256) && len(snap256) < len(snap512) && len(snap512) < len(snap1M)) {
		t.Fatalf("expected strictly growing snapshots with budget: 64K=%d 256K=%d 512K=%d 1M=%d", len(snap64), len(snap256), len(snap512), len(snap1M))
	}
}

func TestShadowScreenReflowsSoftWrappedScrollbackAndViewportAcrossResize(t *testing.T) {
	// Start narrow (40x6), like Hermes in a small split pane.
	s := newShadowScreen(task.Size{Rows: 6, Cols: 40})
	defer s.Close()

	asciiPara := "This is a long streaming paragraph without hard newlines that wraps across multiple narrow rows and must reflow cleanly when widened."
	cjkPara := "这是一段在窄窗口下流式输出的中文长段落，没有任何硬换行符，窗口拉宽之后切回会话时应该自动展开重排，不能丢字也不能多出空格。"
	hardLine1 := "HARD-ROW-1"
	hardLine2 := "HARD-ROW-2"

	s.Write([]byte(asciiPara + "\r\n"))
	s.Write([]byte(cjkPara + "\r\n"))
	s.Write([]byte(hardLine1 + "\r\n"))
	s.Write([]byte(hardLine2 + "\r\n"))
	s.Write([]byte("prompt> "))

	// 1. Snapshot at the SAME narrow width must NOT insert hard \r\n inside
	// soft-wrapped paragraphs so the host terminal can reflow them later.
	narrowSnap := string(s.AttachSnapshot())
	if !strings.Contains(narrowSnap, asciiPara) {
		t.Fatalf("narrow snapshot injected hard break inside ASCII paragraph: %q", narrowSnap)
	}
	if !strings.Contains(narrowSnap, cjkPara) {
		t.Fatalf("narrow snapshot broke or corrupted CJK paragraph: %q", narrowSnap)
	}

	// 2. Widen to 180 cols and snapshot: both scrollback and viewport must
	// replay as unbroken logical lines while keeping explicit hard newlines.
	s.Resize(task.Size{Rows: 10, Cols: 180})
	wideSnap := string(s.AttachSnapshot())
	if !strings.Contains(wideSnap, asciiPara) {
		t.Fatalf("wide snapshot did not keep ASCII paragraph unbroken: %q", wideSnap)
	}
	if !strings.Contains(wideSnap, cjkPara) {
		t.Fatalf("wide snapshot did not keep CJK paragraph unbroken: %q", wideSnap)
	}
	if !strings.Contains(wideSnap, hardLine1+"\x1b[K\r\n"+hardLine2) {
		t.Fatalf("expected explicit hard newline preserved between hard lines: %q", wideSnap)
	}

	// 3. Narrow down and widen back: viewport content must not be truncated.
	s.Resize(task.Size{Rows: 6, Cols: 25})
	s.Resize(task.Size{Rows: 10, Cols: 180})
	roundTrip := string(s.AttachSnapshot())
	if !strings.Contains(roundTrip, asciiPara) || !strings.Contains(roundTrip, cjkPara) || !strings.Contains(roundTrip, "prompt>") {
		t.Fatalf("shrink+widen round-trip lost text: %q", roundTrip)
	}
}

func TestShadowScreenFullWidthRuleDoesNotEraseLastColumn(t *testing.T) {
	s := newShadowScreen(task.Size{Rows: 5, Cols: 20})
	defer s.Close()

	rule := strings.Repeat("-", 20)
	s.Write([]byte(rule + "\r\nnext"))
	snap := string(s.AttachSnapshot())
	if strings.Contains(snap, rule+"\x1b[K") {
		t.Fatalf("full-width line must not emit EL 0 at column cols-1: %q", snap)
	}
	if !strings.Contains(snap, rule+"\r\nnext") {
		t.Fatalf("expected full-width rule preserved before next line: %q", snap)
	}
}

func TestShadowScreenReflowStraddlingScrollbackBoundaryAndCursorAboveStatusBar(t *testing.T) {
	// 4 rows x 30 cols: a 90-char paragraph wraps into 3 rows; pushing 2 more
	// lines puts its first row in scrollback and its remaining 2 rows in viewport,
	// with cursor positioned on the input row above a bottom status line.
	s := newShadowScreen(task.Size{Rows: 4, Cols: 30})
	defer s.Close()

	para := "AAAAABBBBBCCCCCDDDDDEEEEEFFFFFGGGGGHHHHHIIIIIJJJJJKKKKKLLLLLMMMMMNNNNNOOOOO"
	s.Write([]byte(para + "\r\n"))
	s.Write([]byte("input> hello\r\n"))
	s.Write([]byte("status-bar"))
	// Move cursor back up to the end of "input> hello" (1 row above status-bar).
	s.Write([]byte("\x1b[1A\x1b[13G"))

	// Widen to 120 cols: paragraph spanning scrollback+viewport must rejoin into
	// one unbroken line, and cursor must still move 1 row up to col 13.
	s.Resize(task.Size{Rows: 6, Cols: 120})
	snap := string(s.AttachSnapshot())
	if !strings.Contains(snap, para) {
		t.Fatalf("expected straddling paragraph rejoined unbroken across scrollback+viewport: %q", snap)
	}
	if !strings.Contains(snap, "\x1b[1A\x1b[13G") {
		t.Fatalf("expected cursor 1 row above status-bar at col 13, got %q", snap)
	}
}

func TestShadowScreenDeltaSnapshotAfterLongSpinnerFloodPreservesScrollback(t *testing.T) {
	s := newShadowScreen(task.Size{Rows: 10, Cols: 80})
	defer s.Close()

	var totalSeq uint64
	write := func(p []byte) {
		totalSeq += uint64(len(p))
		s.Write(p)
	}
	for i := 1; i <= 150; i++ {
		write([]byte(fmt.Sprintf("HIST-%03d %s\r\n", i, strings.Repeat("x", 60))))
	}
	write([]byte("ACTIVE-TASK\r\n"))
	write([]byte("● spinning 0"))
	detachSeq := totalSeq
	s.RecordDetach(detachSeq)

	// Simulate agy blinking its spinner in place for ~1 MiB (>512 KiB burst limit)
	// in paced batches (real agy is ~1.6 KiB/s, well under the 256 KiB pending ring).
	for batch := 0; batch < 16; batch++ {
		for i := 0; i < 1500; i++ {
			glyph := "●"
			if i%2 == 1 {
				glyph = "○"
			}
			write([]byte(fmt.Sprintf("\x1b[?25l\r%s spinning %d-%d\x1b[K\x1b[?25h", glyph, batch, i)))
		}
		s.emuMu.Lock()
		s.flushPendingLocked()
		s.emuMu.Unlock()
	}
	if totalSeq-detachSeq < 700*1024 {
		t.Fatalf("expected >700 KiB spinner traffic, got %d", totalSeq-detachSeq)
	}

	delta, ok := s.DeltaSnapshotLimit(detachSeq, 512*1024)
	if !ok {
		t.Fatal("expected DeltaSnapshotLimit to succeed after in-place spinner flood")
	}
	if len(delta) > 4*1024 {
		t.Fatalf("expected compact viewport delta (<4 KiB), got %d bytes", len(delta))
	}
	text := string(delta)
	if strings.Contains(text, "\x1b[3J") || strings.Contains(text, "\x1b[2J") {
		t.Fatalf("incremental delta must not clear outer scrollback: %q", text)
	}
	if strings.Contains(text, "HIST-001") {
		t.Fatalf("incremental delta unexpectedly replayed old scrollback: %q", text)
	}
	if !strings.Contains(text, "spinning 15-1499") || !strings.Contains(text, "ACTIVE-TASK") {
		t.Fatalf("incremental delta missing latest viewport content: %q", text)
	}

	// Also verify ED 3 (\x1b[3J) invalidates incremental delta so caller falls back safely.
	write([]byte("\x1b[3J"))
	if _, ok := s.DeltaSnapshotLimit(detachSeq, 512*1024); ok {
		t.Fatal("expected DeltaSnapshotLimit to fail after ED 3 cleared scrollback")
	}
}

func TestShadowScreenDeltaSnapshotAppendsOnlyNewScrollbackLines(t *testing.T) {
	s := newShadowScreen(task.Size{Rows: 6, Cols: 40})
	defer s.Close()

	var totalSeq uint64
	write := func(p []byte) {
		totalSeq += uint64(len(p))
		s.Write(p)
	}
	for i := 1; i <= 30; i++ {
		write([]byte(fmt.Sprintf("OLD-%02d\r\n", i)))
	}
	write([]byte("PROMPT-BEFORE"))
	detachSeq := totalSeq
	s.RecordDetach(detachSeq)

	// Emit in-place redraws + 4 brand-new lines that scroll into scrollback.
	for i := 0; i < 500; i++ {
		write([]byte(fmt.Sprintf("\rspin-%03d\x1b[K", i)))
	}
	write([]byte("\r\nNEW-01\r\nNEW-02\r\nNEW-03\r\nNEW-04\r\nPROMPT-AFTER"))

	delta, ok := s.DeltaSnapshotLimit(detachSeq, 512*1024)
	if !ok {
		t.Fatal("expected incremental delta with new scrollback lines to succeed")
	}
	text := string(delta)
	if strings.Contains(text, "\x1b[3J") || strings.Contains(text, "\x1b[2J") {
		t.Fatalf("incremental delta must not clear existing scrollback: %q", text)
	}
	if strings.Contains(text, "OLD-01") || strings.Contains(text, "OLD-20") {
		t.Fatalf("incremental delta should not replay old scrollback: %q", text)
	}
	for _, want := range []string{"NEW-01", "NEW-02", "NEW-03", "NEW-04", "PROMPT-AFTER"} {
		if !strings.Contains(text, want) {
			t.Fatalf("incremental delta missing %q: %q", want, text)
		}
	}
}

func TestShadowScreenTwoPhaseSnapshotViewportFirstThenFullHistory(t *testing.T) {
	s := newShadowScreen(task.Size{Rows: 8, Cols: 40})
	defer s.Close()

	// Small session without substantial scrollback stays single-phase.
	s.Write([]byte("SMALL-1\r\nSMALL-2\r\n"))
	vp, full := s.AttachTwoPhaseSnapshotLimit(512 * 1024)
	if vp != nil || !bytes.Contains(full, []byte("SMALL-2")) {
		t.Fatalf("small session should stay single-phase: vp=%d full=%q", len(vp), full)
	}

	// Large scrollback session splits into fast viewport (phase 1) + full history (phase 2).
	for i := 1; i <= 150; i++ {
		s.Write([]byte(fmt.Sprintf("HIST-%03d %s\r\n", i, strings.Repeat("a", 20))))
	}
	s.Write([]byte("LATEST-PROMPT> "))

	vp, full = s.AttachTwoPhaseSnapshotLimit(512 * 1024)
	if len(vp) == 0 || len(full) == 0 {
		t.Fatalf("expected two-phase snapshot, got vp=%d full=%d", len(vp), len(full))
	}
	if len(vp) >= len(full)/3 {
		t.Fatalf("expected phase 1 viewport much smaller than full history: vp=%d full=%d", len(vp), len(full))
	}
	if bytes.Contains(vp, []byte("HIST-001")) {
		t.Fatalf("phase 1 viewport should not include old scrollback HIST-001: %q", vp)
	}
	if !bytes.Contains(vp, []byte("LATEST-PROMPT>")) || !bytes.HasSuffix(vp, []byte("\x1b[?2026l")) {
		t.Fatalf("phase 1 viewport missing latest prompt or ?2026l: %q", vp)
	}
	if !bytes.Contains(full, []byte("HIST-001")) || !bytes.Contains(full, []byte("LATEST-PROMPT>")) || !bytes.HasSuffix(full, []byte("\x1b[?2026l")) {
		t.Fatalf("phase 2 full snapshot missing history/prompt/?2026l")
	}

	// Alt screen stays single-phase.
	s.Write([]byte("\x1b[?1049h\x1b[1;1HALT-ONLY"))
	vpAlt, fullAlt := s.AttachTwoPhaseSnapshotLimit(512 * 1024)
	if vpAlt != nil || !bytes.Contains(fullAlt, []byte("ALT-ONLY")) {
		t.Fatalf("alt screen should stay single-phase: vp=%d full=%q", len(vpAlt), fullAlt)
	}
}

func TestShadowPreviewReportsActualSizeAndLargeLineSlice(t *testing.T) {
	s := newShadowScreen(task.Size{Rows: 300, Cols: 600})
	defer s.Close()
	for i := 1; i <= 290; i++ {
		s.Write([]byte(fmt.Sprintf("ROW-%d\r\n", i)))
	}
	msg := s.PreviewSnapshot(300)
	if msg.Rows != 300 || msg.Cols != 600 {
		t.Fatalf("reported clamped size %dx%d, want 600x300", msg.Cols, msg.Rows)
	}
	joined := strings.Join(msg.Lines, "\n")
	foundFirst, foundLast := false, false
	for _, line := range msg.Lines {
		switch strings.TrimSpace(line) {
		case "ROW-1":
			foundFirst = true
		case "ROW-290":
			foundLast = true
		}
	}
	if !foundFirst || !foundLast {
		t.Fatalf("large line slice missing rows: %d lines: %q", len(msg.Lines), joined)
	}
	if len(msg.Lines) < 290 {
		t.Fatalf("large line slice returned only %d lines", len(msg.Lines))
	}
}

func TestShadowScreenRendersBeyondOldDimensions(t *testing.T) {
	check := func(t *testing.T, s *shadowScreen) {
		t.Helper()
		top := strings.Repeat("A", 590) + "TAIL"
		s.Write([]byte("\x1b[1;1H" + top))
		s.Write([]byte("\x1b[300;590HROW300-EDGE"))
		msg := s.PreviewSnapshot(300)
		if msg.Rows != 300 || msg.Cols != 600 {
			t.Fatalf("reported size %dx%d, want 600x300", msg.Cols, msg.Rows)
		}
		if len(msg.Lines) != 300 {
			t.Fatalf("got %d lines, want 300", len(msg.Lines))
		}
		if !strings.Contains(msg.Lines[0], "TAIL") {
			t.Fatalf("row 1 wrapped at old 512-column cap: %q", msg.Lines[0])
		}
		if !strings.Contains(msg.Lines[299], "ROW300-EDGE") {
			t.Fatalf("row 300 missing at old 256-row cap: %q", msg.Lines[299])
		}
		if msg.CursorY != 299 || msg.CursorX != 599 {
			t.Fatalf("cursor = (%d,%d), want (599,299)", msg.CursorX, msg.CursorY)
		}
	}

	t.Run("initial", func(t *testing.T) {
		s := newShadowScreen(task.Size{Rows: 300, Cols: 600})
		defer s.Close()
		check(t, s)
	})
	t.Run("resize", func(t *testing.T) {
		s := newShadowScreen(task.Size{Rows: 24, Cols: 80})
		defer s.Close()
		s.Resize(task.Size{Rows: 300, Cols: 600})
		check(t, s)
	})
}

func TestShadowGridSizeLimits(t *testing.T) {
	for _, size := range []task.Size{{Rows: 300, Cols: 600}, {Rows: 1024, Cols: 512}} {
		if _, _, err := shadowGridSize(size); err != nil {
			t.Fatalf("size %+v rejected: %v", size, err)
		}
	}
	for _, size := range []task.Size{{Cols: 80}, {Rows: 24, Cols: 4097}, {Rows: 2049, Cols: 1}, {Rows: 1025, Cols: 512}} {
		if _, _, err := shadowGridSize(size); err == nil {
			t.Fatalf("size %+v accepted beyond shadow limit", size)
		}
	}
}

func TestShadowPreviewSnapshotAndWatch(t *testing.T) {
	s := newShadowScreen(task.Size{Rows: 6, Cols: 40})
	defer s.Close()

	watchCh, stopWatch := s.Watch()
	defer stopWatch()

	for i := 1; i <= 10; i++ {
		s.Write([]byte(fmt.Sprintf("\x1b[32mLINE-%02d\x1b[0m\r\n", i)))
	}
	s.Write([]byte("PROMPT> "))

	select {
	case <-watchCh:
	case <-time.After(time.Second):
		t.Fatal("shadow watcher did not fire after PTY output")
	}

	// Requesting more rows than viewport height pulls recent scrollback lines too.
	msg := s.PreviewSnapshot(8)
	if msg.AltScreen || msg.Cols != 40 || msg.Rows != 6 {
		t.Fatalf("unexpected preview metadata: %+v", msg)
	}
	if len(msg.Lines) != 8 {
		t.Fatalf("expected 8 preview lines (scrollback + viewport), got %d: %q", len(msg.Lines), msg.Lines)
	}
	joined := strings.Join(msg.Lines, "\n")
	if !strings.Contains(joined, "LINE-04") || !strings.Contains(joined, "LINE-10") || !strings.Contains(joined, "PROMPT>") {
		t.Fatalf("preview missing expected recent lines: %q", joined)
	}
	if !strings.Contains(joined, "\x1b[32m") {
		t.Fatalf("preview dropped ANSI color styling: %q", joined)
	}

	// Alt-screen renders the bottom maxLines (active prompt/status area) without leaking main scrollback.
	s.Write([]byte("\x1b[?1049h\x1b[1;1HALT-TOP\x1b[6;1HALT-STATUS"))
	alt := s.PreviewSnapshot(4)
	if !alt.AltScreen || len(alt.Lines) != 4 {
		t.Fatalf("unexpected alt preview: %+v", alt)
	}
	altJoined := strings.Join(alt.Lines, "\n")
	if !strings.Contains(altJoined, "ALT-STATUS") || strings.Contains(altJoined, "LINE-10") {
		t.Fatalf("unexpected alt preview content: %q", altJoined)
	}
	altFull := s.PreviewSnapshot(6)
	if !strings.Contains(strings.Join(altFull.Lines, "\n"), "ALT-TOP") {
		t.Fatalf("full-height alt preview missing top header: %+v", altFull.Lines)
	}
	if !altFull.HasCursor || altFull.CursorY != 5 || altFull.CursorX != len("ALT-STATUS") {
		t.Fatalf("expected alt-screen cursor at (10,5), got (%d,%d) has=%v", altFull.CursorX, altFull.CursorY, altFull.HasCursor)
	}
}

func TestShadowPreviewSnapshotExcludesTrailingEmptyCursorRow(t *testing.T) {
	s := newShadowScreen(task.Size{Rows: 10, Cols: 40})
	defer s.Close()

	s.Write([]byte("one\r\ntwo\r\nthree\r\n"))
	if got := s.PreviewSnapshot(1).Lines; len(got) != 1 || got[0] != "three" {
		t.Fatalf("--lines 1 = %q, want [three]", got)
	}
	if got := s.PreviewSnapshot(2).Lines; len(got) != 2 || got[0] != "two" || got[1] != "three" {
		t.Fatalf("--lines 2 = %q, want [two three]", got)
	}
}

func TestAltScreenSnapshotPreservesWrappedURLAndOSC8(t *testing.T) {
	s := newShadowScreen(task.Size{Rows: 8, Cols: 32})
	defer s.Close()

	longURL := "https://accounts.google.com/o/oauth2/v2/auth?client_id=abcdef&state=xyz12345"
	// Alt-screen app prints a long plain URL wrapping across 3 rows plus an OSC 8 boxed link.
	s.Write([]byte("\x1b[?1049h\x1b[2;1H" + longURL))
	s.Write([]byte("\x1b[6;1H\x1b]8;;" + longURL + "\x1b\\Sign in\x1b]8;;\x1b\\"))

	snap := s.AttachSnapshot()
	// Soft-wrapped rows 2->3->4 must NOT have CUP (\x1b[3;1H or \x1b[4;1H) inserted between them,
	// so terminals keep the wrapped URL contiguous and clickable as one link.
	if bytes.Contains(snap, []byte("\x1b[3;1H")) || bytes.Contains(snap, []byte("\x1b[4;1H")) {
		t.Fatalf("alt-screen snapshot broke soft-wrapped URL with explicit CUP: %q", snap)
	}
	if !bytes.Contains(snap, []byte("\x1b[2;1H"+longURL)) {
		t.Fatalf("alt-screen snapshot did not keep wrapped URL contiguous: %q", snap)
	}
	if !bytes.Contains(snap, []byte("\x1b]8;;"+longURL+"\x1b\\Sign in\x1b]8;;\x1b\\")) {
		t.Fatalf("alt-screen snapshot dropped OSC 8 hyperlink: %q", snap)
	}
}

func TestShadowScreenStickyFooterDECSTBMPreservesHistoryAndRestoresRegion(t *testing.T) {
	s := newShadowScreen(task.Size{Rows: 8, Cols: 40})
	defer s.Close()

	var totalSeq uint64
	write := func(p []byte) {
		totalSeq += uint64(len(p))
		s.Write(p)
	}
	write([]byte("BEFORE-1\r\nBEFORE-2\r\n"))
	write([]byte("\x1b[6;1HPROMPT> \x1b[7;1H--------\x1b[8;1HSTATUS-BAR"))
	write([]byte("\x1b[1;5r\x1b[1;1H"))
	for i := 1; i <= 10; i++ {
		if i > 1 {
			write([]byte("\r\n"))
		}
		write([]byte(fmt.Sprintf("MID-%02d", i)))
	}
	detachSeq := totalSeq
	s.RecordDetach(detachSeq)

	// Attach snapshot must preserve middle lines scrolled out of rows 1..5 AND restore \x1b[1;5r.
	snap := string(s.AttachSnapshot())
	for _, want := range []string{"MID-01", "MID-05", "MID-10", "STATUS-BAR", "\x1b[1;5r"} {
		if !strings.Contains(snap, want) {
			t.Fatalf("attach snapshot missing %q: %q", want, snap)
		}
	}
	if strings.Index(snap, "\x1b[1;5r") > strings.LastIndex(snap, "\x1b[5;7H") {
		t.Fatalf("DECSTBM must be emitted before final cursor CUP: %q", snap)
	}

	// Emit more lines while detached: delta snapshot must include newly scrolled lines and restore \x1b[1;5r.
	for i := 11; i <= 14; i++ {
		write([]byte(fmt.Sprintf("\r\nMID-%02d", i)))
	}
	delta, ok := s.DeltaSnapshotLimit(detachSeq, 512*1024)
	if !ok {
		t.Fatal("expected DeltaSnapshotLimit to succeed for sticky-footer DECSTBM session")
	}
	deltaStr := string(delta)
	for _, want := range []string{"MID-06", "MID-10", "MID-14", "STATUS-BAR", "\x1b[1;5r"} {
		if !strings.Contains(deltaStr, want) {
			t.Fatalf("delta snapshot missing %q: %q", want, deltaStr)
		}
	}
}

func TestShadowScreenBurstAbove256KPreservesMiddleOutput(t *testing.T) {
	s := newShadowScreen(task.Size{Rows: 10, Cols: 80})
	defer s.Close()

	// Hold emuMu to simulate a concurrent preview/attach snapshot while a >512 KiB
	// burst arrives from the PTY — the middle marker must NOT be dropped.
	s.emuMu.Lock()
	s.Write([]byte("START-MARKER\r\n"))
	pad := strings.Repeat("a", 60)
	for i := 1; i <= 5000; i++ { // ~360 KiB before middle
		s.Write([]byte(fmt.Sprintf("PRE-%05d %s\r\n", i, pad)))
	}
	s.Write([]byte("MIDDLE-MARKER\r\n"))
	for i := 1; i <= 3000; i++ { // ~220 KiB after middle (~580 KiB total burst)
		s.Write([]byte(fmt.Sprintf("POST-%05d %s\r\n", i, pad)))
	}
	s.Write([]byte("END-MARKER\r\n"))
	s.emuMu.Unlock()

	snap := string(s.AttachSnapshotLimit(1024 * 1024))
	for _, want := range []string{"START-MARKER", "MIDDLE-MARKER", "END-MARKER"} {
		if !strings.Contains(snap, want) {
			t.Fatalf("burst >256 KiB dropped %q from shadow snapshot (len=%d)", want, len(snap))
		}
	}
}

func TestShadowAltScreenSnapshotEntersAltBeforeDECOMReset(t *testing.T) {
	s := newShadowScreen(task.Size{Rows: 10, Cols: 40})
	defer s.Close()

	s.Write([]byte("\x1b[?1049h\x1b[3;4HALT-TEXT"))
	snap := string(s.AttachSnapshot())
	iAlt := strings.Index(snap, "\x1b[?1049h")
	iDecom := strings.Index(snap, "\x1b[?6l")
	if iAlt < 0 || iDecom < 0 || iAlt > iDecom {
		t.Fatalf("alt-screen snapshot must emit ?1049h before ?6l so main-screen cursor is preserved: %q", snap)
	}
}

func TestShadowWideWrapLastCharPreservedAndResyncClearsStaleModes(t *testing.T) {
	s := newShadowScreen(task.Size{Rows: 6, Cols: 10})
	defer s.Close()

	// Enable mouse + bracketed paste, then disable them; resync must explicitly emit resets.
	s.Write([]byte("\x1b[?1000h\x1b[?2004h\x1b[?1000l\x1b[?2004l"))
	// Row 0 = 9 ASCII + wide '中' wraps early to row 1, then 8 ASCII fills all 10 cols of row 1.
	s.Write([]byte("123456789中12345678\r\nnext"))
	snap := string(s.AttachSnapshot())
	if strings.Contains(snap, "中12345678\x1b[K") {
		t.Fatalf("wide-wrapped full-width row must not emit EL 0 erasing last char: %q", snap)
	}
	resync := string(s.ResyncSnapshot())
	if !strings.Contains(resync, "\x1b[?1000l") || !strings.Contains(resync, "\x1b[?2004l") {
		t.Fatalf("full resync snapshot must reset disabled mouse/paste modes: %q", resync)
	}
}

func TestShadowED3InsideDetachLagInvalidatesCheckpoint(t *testing.T) {
	s := newShadowScreen(task.Size{Rows: 6, Cols: 40})
	defer s.Close()

	var totalSeq uint64
	write := func(p []byte) {
		totalSeq += uint64(len(p))
		s.Write(p)
	}
	for i := 1; i <= 20; i++ {
		write([]byte(fmt.Sprintf("OLD-%02d\r\n", i)))
	}
	clientSeq := totalSeq
	// Program clears scrollback inside the client's unread detach lag window.
	write([]byte("\x1b[3JAFTER-CLEAR\r\n"))
	s.RecordDetach(totalSeq)

	if _, ok := s.DeltaSnapshotLimit(clientSeq, 512*1024); ok {
		t.Fatal("ED 3 inside detach lag window must invalidate incremental delta checkpoint")
	}
}

func TestShadowEnqueueOpPreservesLatestResizeOrder(t *testing.T) {
	s := newShadowScreen(task.Size{Rows: 24, Cols: 80})
	defer s.Close()

	// Hold emuMu while queueing >4 MiB across two resizes + a detach op.
	s.emuMu.Lock()
	s.Write(bytes.Repeat([]byte("a"), 2*1024*1024))
	s.Resize(task.Size{Rows: 30, Cols: 100})
	s.Write(bytes.Repeat([]byte("b"), 1500*1024))
	s.Resize(task.Size{Rows: 40, Cols: 120})
	s.Write(bytes.Repeat([]byte("c"), 1500*1024))
	s.RecordDetach(5 * 1024 * 1024)
	s.emuMu.Unlock()

	msg := s.PreviewSnapshot(10)
	if msg.Cols != 120 || msg.Rows != 40 {
		t.Fatalf("evicting older op reverted latest resize: got %dx%d, want 120x40", msg.Cols, msg.Rows)
	}
}

func floodShadowScreen(t *testing.T, s *shadowScreen) (halt func()) {
	t.Helper()
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		chunk := []byte(strings.Repeat("flooding output line\r\n", 64))
		for {
			select {
			case <-stop:
				return
			default:
				s.Write(chunk)
			}
		}
	}()
	var once sync.Once
	halt = func() {
		once.Do(func() {
			close(stop)
			<-done
		})
	}
	time.Sleep(100 * time.Millisecond)
	return halt
}

func TestShadowPreviewSnapshotReturnsUnderContinuousFlood(t *testing.T) {
	s := newShadowScreen(task.Size{Rows: 24, Cols: 80})
	halt := floodShadowScreen(t, s)
	defer func() {
		halt()
		s.Close()
	}()

	result := make(chan int, 1)
	go func() {
		result <- len(s.PreviewSnapshot(5).Lines)
	}()
	select {
	case n := <-result:
		if n == 0 {
			t.Fatal("expected preview lines under continuous output")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("PreviewSnapshot did not return within 3s during continuous output")
	}
}

func TestShadowAttachSnapshotReturnsUnderContinuousFlood(t *testing.T) {
	s := newShadowScreen(task.Size{Rows: 24, Cols: 80})
	halt := floodShadowScreen(t, s)
	defer func() {
		halt()
		s.Close()
	}()

	result := make(chan struct{})
	go func() {
		s.AttachTwoPhaseSnapshotLimit(64 * 1024)
		close(result)
	}()
	select {
	case <-result:
	case <-time.After(3 * time.Second):
		t.Fatal("AttachTwoPhaseSnapshotLimit did not return within 3s during continuous output")
	}

	halt()
	s.Write([]byte("\r\nAFTER-FLOOD-MARKER"))
	if snap := string(s.AttachSnapshot()); !strings.Contains(snap, "AFTER-FLOOD-MARKER") {
		t.Fatal("snapshot after the flood ended did not include the final marker")
	}
}

func TestShadowRingLazyAllocationAndShrinkOnEmpty(t *testing.T) {
	var r shadowRing
	if r.write([]byte("hello")) {
		t.Fatal("unexpected drop on 5-byte write")
	}
	if cap(r.buf) > shadowRingShrinkCap {
		t.Fatalf("small write allocated %d bytes, want <= %d", cap(r.buf), shadowRingShrinkCap)
	}
	if got := string(r.takeUpTo(2)); got != "he" {
		t.Fatalf("partial linear takeUpTo = %q, want %q", got, "he")
	}
	if r.write([]byte("!")) {
		t.Fatal("unexpected drop after partial linear takeUpTo")
	}
	if got := string(r.takeUpTo(100)); got != "llo!" {
		t.Fatalf("drain linear takeUpTo = %q, want %q", got, "llo!")
	}
	if !r.empty() {
		t.Fatal("ring should be empty")
	}

	burst := bytes.Repeat([]byte("x"), 512*1024)
	if r.write(burst) {
		t.Fatal("unexpected drop on 512 KiB burst")
	}
	if cap(r.buf) != maxShadowPending {
		t.Fatalf("burst cap = %d, want %d", cap(r.buf), maxShadowPending)
	}
	part1 := r.takeUpTo(256 * 1024)
	part2 := r.takeUpTo(256 * 1024)
	if len(part1)+len(part2) != len(burst) || !r.empty() {
		t.Fatalf("drained %d+%d bytes (empty=%v), want %d", len(part1), len(part2), r.empty(), len(burst))
	}
	if r.buf != nil {
		t.Fatalf("empty ring kept cap=%d > shrink cap %d", cap(r.buf), shadowRingShrinkCap)
	}
}

func TestShadowSplitOpKeepsAccurateScrollbackByteSeq(t *testing.T) {
	s := newShadowScreen(task.Size{Rows: 10, Cols: 40})
	defer s.Close()

	// Enqueue > maxFlushChunkBytes (256 KiB) followed by a Resize so all of it
	// lands inside a single shadowOp that flushPendingStepLocked must split.
	chunk := bytes.Repeat([]byte("line\r\n"), 60*1024) // 360 KiB
	s.emuMu.Lock()
	s.Write(chunk)
	s.Resize(task.Size{Rows: 10, Cols: 40})
	expectedEnd := uint64(len(chunk))

	// Step once (256 KiB): curByteSeq must stay strictly below expectedEnd so the
	// prefix chunk is never stamped with the tail's endSeq.
	if !s.flushPendingStepLocked(maxFlushChunkBytes) {
		s.emuMu.Unlock()
		t.Fatal("expected split op to report more work remaining")
	}
	if s.scrollback.lastByteSeq >= expectedEnd {
		got := s.scrollback.lastByteSeq
		s.emuMu.Unlock()
		t.Fatalf("split op stamped lastByteSeq=%d ahead of op endSeq=%d", got, expectedEnd)
	}
	s.flushPendingLocked()
	if s.scrollback.curByteSeq != expectedEnd || len(s.ops) != 0 {
		cur := s.scrollback.curByteSeq
		opsLen := len(s.ops)
		s.emuMu.Unlock()
		t.Fatalf("after full drain curByteSeq=%d ops=%d, want %d and 0", cur, opsLen, expectedEnd)
	}
	s.emuMu.Unlock()
}

func TestShadowReplaysLNMModeInSnapshots(t *testing.T) {
	s := newShadowScreen(task.Size{Rows: 8, Cols: 40})
	defer s.Close()

	s.Write([]byte("\x1b[20hAB\nCD"))
	snap := string(s.AttachSnapshot())
	if !strings.Contains(snap, "\x1b[20h") {
		t.Fatalf("attach snapshot did not restore LNM (CSI 20h): %q", snap)
	}
	s.Write([]byte("\x1b[20l"))
	resync := string(s.ResyncSnapshot())
	if !strings.Contains(resync, "\x1b[20l") || strings.Contains(resync, "\x1b[20h") {
		t.Fatalf("resync snapshot did not reset LNM after CSI 20l: %q", resync)
	}
}
