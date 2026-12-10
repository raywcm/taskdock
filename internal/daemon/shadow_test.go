package daemon

import (
	"bytes"
	"fmt"
	"strings"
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
