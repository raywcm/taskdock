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
