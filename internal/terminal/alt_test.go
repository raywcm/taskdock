package terminal

import (
	"bytes"
	"context"
	"os"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func TestAltScreenTrackerAndResetModes(t *testing.T) {
	tr := newAltScreenTracker()
	tr.Feed([]byte("plain shell output\r\n"))
	if tr.Active() {
		t.Fatal("plain output should not activate alt screen")
	}
	tr.Feed([]byte("before\x1b[?1049halt content"))
	if !tr.Active() {
		t.Fatal("?1049h should activate alt screen")
	}
	tr.Feed([]byte("done\x1b[?1049lback"))
	if tr.Active() {
		t.Fatal("?1049l should deactivate alt screen")
	}
	tr.Feed([]byte("\x1b[?1049h"))
	tr.Feed([]byte("\x1bc"))
	if tr.Active() {
		t.Fatal("RIS should deactivate alt screen")
	}

	var mainReset, altReset bytes.Buffer
	if err := resetModes(&mainReset, false); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(mainReset.String(), "\x1b[?1049l") {
		t.Fatalf("main-screen reset must not emit ?1049l: %q", mainReset.String())
	}
	if err := resetModes(&altReset, true); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(altReset.String(), "\x1b[?1049l") {
		t.Fatalf("alt-screen reset must emit ?1049l: %q", altReset.String())
	}
}

func TestRunResizeLoopDebouncesSIGWINCHBurstAndRespectsReadOnly(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sig := make(chan os.Signal, 16)
	var sends atomic.Int32
	done := make(chan struct{})
	go func() {
		defer close(done)
		runResizeLoop(ctx, false, 30*time.Millisecond, sig, func() { sends.Add(1) })
	}()

	deadline := time.Now().Add(time.Second)
	for sends.Load() < 1 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if got := sends.Load(); got != 1 {
		t.Fatalf("expected 1 immediate initial resize send, got %d", got)
	}
	for range 8 {
		sig <- syscall.SIGWINCH
		time.Sleep(3 * time.Millisecond)
	}
	time.Sleep(80 * time.Millisecond)
	if got := sends.Load(); got != 2 {
		t.Fatalf("expected 8-signal burst to coalesce into 1 trailing send (total 2), got %d", got)
	}
	cancel()
	<-done

	roCtx, roCancel := context.WithCancel(context.Background())
	roSig := make(chan os.Signal, 4)
	var roSends atomic.Int32
	roDone := make(chan struct{})
	go func() {
		defer close(roDone)
		runResizeLoop(roCtx, true, 10*time.Millisecond, roSig, func() { roSends.Add(1) })
	}()
	roSig <- syscall.SIGWINCH
	time.Sleep(30 * time.Millisecond)
	roCancel()
	<-roDone
	if got := roSends.Load(); got != 0 {
		t.Fatalf("readOnly watcher sent %d resizes, want 0", got)
	}
}

func TestSnapshotProgressEmitsOSC94AtSafeLineBoundaries(t *testing.T) {
	if p := newSnapshotProgress("delta", 32*1024); p != nil {
		t.Fatal("delta replay should not show snapshot progress")
	}
	if p := newSnapshotProgress("snapshot", 2048); p != nil {
		t.Fatal("tiny snapshot should not show snapshot progress")
	}
	line := "\x1b[38;2;120;200;255m" + strings.Repeat("A", 100) + "\x1b[0m\r\n"
	payload := strings.Repeat(line, 200) // ~25 KiB
	p := newSnapshotProgress("snapshot", uint64(len(payload)))
	if p == nil {
		t.Fatal("expected snapshot progress for 25 KiB snapshot")
	}
	var out bytes.Buffer
	out.Write(p.startSeq())
	if err := p.writeChunk([]byte(payload[:12000]), func(b []byte) error { out.Write(b); return nil }); err != nil {
		t.Fatal(err)
	}
	if err := p.writeChunk([]byte(payload[12000:]), func(b []byte) error { out.Write(b); return nil }); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	if !strings.HasPrefix(got, "\x1b]9;4;1;0\x07") || !strings.HasSuffix(got, "\x1b]9;4;1;100\x07\x1b]9;4;0\x07") {
		t.Fatalf("missing start/end OSC 9;4 markers: prefix=%q suffix=%q", got[:min(len(got), 20)], got[max(0, len(got)-30):])
	}
	// Strip every OSC 9;4 sequence and confirm the original payload is intact byte-for-byte.
	stripped := got
	for {
		i := strings.Index(stripped, "\x1b]9;4;")
		if i < 0 {
			break
		}
		j := strings.IndexByte(stripped[i:], '\x07')
		if j < 0 {
			t.Fatal("unterminated OSC 9;4")
		}
		// Any intermediate OSC 9;4 (not at start or end) must immediately follow '\n'.
		if i > 0 && i+j+1 < len(stripped) && stripped[i-1] != '\n' && !strings.HasPrefix(stripped[i:], "\x1b]9;4;1;100\x07") {
			t.Fatalf("OSC 9;4 injected at unsafe non-newline byte %q", stripped[max(0, i-12):i])
		}
		stripped = stripped[:i] + stripped[i+j+1:]
	}
	if stripped != payload {
		t.Fatalf("payload altered after stripping OSC 9;4: got len=%d want len=%d", len(stripped), len(payload))
	}
}
