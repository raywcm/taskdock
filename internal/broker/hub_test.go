package broker

import (
	"bytes"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/raywcm/taskdock/internal/protocol"
	"github.com/raywcm/taskdock/internal/task"
)

func TestDisconnectAndReattach(t *testing.T) {
	var hub Hub
	first, err := hub.Attach()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := hub.Attach(); !errors.Is(err, ErrBusy) {
		t.Fatalf("second controller: %v", err)
	}
	hub.Detach(first)
	hub.Publish([]byte("discarded while disconnected"))
	second, err := hub.Attach()
	if err != nil {
		t.Fatal(err)
	}
	hub.Detach(first) // old connection cleanup must not evict the replacement
	payload := []byte("\x1b[31mhello\x00\xff")
	want := bytes.Clone(payload)
	hub.Publish(payload)
	payload[0] = 'X'
	if got := second.TakeOutput(); !bytes.Equal(got, want) {
		t.Fatalf("output changed: %q", got)
	}
	hub.Close()
	if _, err := hub.Attach(); !errors.Is(err, ErrClosed) {
		t.Fatalf("attach after close: %v", err)
	}
}

func TestSlowClientDoesNotBlockPublish(t *testing.T) {
	var hub Hub
	sub, _ := hub.Attach()
	data := bytes.Repeat([]byte{'x'}, outputQueueBytes+1)
	hub.Publish(data)
	select {
	case <-sub.Done:
	default:
		t.Fatal("slow client not disconnected")
	}
	if _, err := hub.Attach(); err != nil {
		t.Fatalf("reattach: %v", err)
	}
}

func TestConcurrentPublishDetachAndClose(t *testing.T) {
	var hub Hub
	var wg sync.WaitGroup
	for range 3 {
		wg.Go(func() {
			for range 100 {
				sub, err := hub.Attach()
				hub.Publish([]byte("output"))
				if err == nil {
					hub.Detach(sub)
				}
			}
		})
	}
	wg.Go(hub.Close)
	wg.Wait()
}

func TestInitialCaptureCoalescesAndNeverReplaysOnReconnect(t *testing.T) {
	var hub Hub
	hub.CaptureInitial()
	for range 10000 {
		hub.Publish([]byte("p"))
	}
	first, err := hub.Attach()
	if err != nil {
		t.Fatal(err)
	}
	if !first.Initial {
		t.Fatal("missing startup buffer")
	}
	if got := first.TakeOutput(); len(got) != 10000 {
		t.Fatalf("startup bytes: %d", len(got))
	}
	hub.Detach(first)
	hub.Publish([]byte("offline"))
	second, err := hub.Attach()
	if err != nil {
		t.Fatal(err)
	}
	if second.Initial {
		t.Fatal("replayed after reconnect")
	}
	select {
	case <-second.OutputReady:
		t.Fatal("unexpected history")
	default:
	}
	hub.Close()
}

func TestTakeoverPreservesReadersAndRevokesAllWriters(t *testing.T) {
	var h Hub
	first, _ := h.AttachMode(protocol.AttachExclusive, false)
	reader, _ := h.AttachMode(protocol.AttachReadOnly, false)
	shared, _ := h.AttachMode(protocol.AttachShared, false)
	if !h.CanInput(first) || !h.CanInput(shared) || h.CanInput(reader) || !h.OwnsSize(first) || h.OwnsSize(shared) {
		t.Fatal("incorrect initial permissions")
	}
	replacement, err := h.AttachMode(protocol.AttachTakeover, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, old := range []*Subscription{first, shared} {
		if h.CanInput(old) || old.Reason().Code != "taken_over" {
			t.Fatal("old controller was not revoked")
		}
		h.Detach(old)
	}
	if !h.CanInput(replacement) || !h.OwnsSize(replacement) {
		t.Fatal("stale cleanup revoked the replacement")
	}
	payload := []byte("\x1b[31m共同查看\x00\xff")
	h.Publish(payload)
	for _, s := range []*Subscription{reader, replacement} {
		if got := s.TakeOutput(); !bytes.Equal(got, payload) {
			t.Fatalf("fanout changed bytes: %q", got)
		}
	}
	h.Close()
}

func TestSizeOwnerPromotesOldestWriterWithoutPromotingReaders(t *testing.T) {
	var h Hub
	reader, _ := h.AttachMode(protocol.AttachReadOnly, false)
	first, _ := h.AttachMode(protocol.AttachShared, false)
	second, _ := h.AttachMode(protocol.AttachShared, false)
	third, _ := h.AttachMode(protocol.AttachShared, false)
	h.Detach(first)
	if !h.OwnsSize(second) || h.OwnsSize(third) || h.OwnsSize(reader) {
		t.Fatal("size owner did not advance in join order")
	}
	h.Detach(second)
	h.Detach(third)
	if h.OwnsSize(reader) || h.CanInput(reader) {
		t.Fatal("reader silently became a controller")
	}
	next, err := h.Attach()
	if err != nil || !h.OwnsSize(next) {
		t.Fatal("reader prevented an exclusive controller from connecting")
	}
	h.Close()
}

func TestSlowReaderDoesNotEvictHealthyWriter(t *testing.T) {
	var h Hub
	writer, _ := h.Attach()
	reader, _ := h.AttachMode(protocol.AttachReadOnly, false)
	data := bytes.Repeat([]byte{'x'}, OutputChunkSize)
	for range outputQueueBytes/OutputChunkSize + 1 {
		h.Publish(data)
		if got := writer.TakeOutput(); !bytes.Equal(got, data) {
			t.Fatal("writer lost output")
		}
	}
	select {
	case <-reader.Done:
		if reader.Reason().Code != "slow_client" || !h.CanInput(writer) {
			t.Fatal("a slow observer affected the writer")
		}
	default:
		t.Fatal("observer exceeded its byte budget without disconnecting")
	}
	h.Close()
}

func TestShortOutputBurstStaysAttachedAndPreservesBytes(t *testing.T) {
	var h Hub
	sub, err := h.Attach()
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	line := []byte("\x1b[34m目录-0123456789012345678901234567890123456789\x1b[0m\r\n")
	for range 700 {
		// Keep the viewer paused while a directory listing arrives as short
		// reads. The previous frame-count cap disconnected it at 64 reads.
		h.Publish(line[:8])
		h.Publish(line[8:])
	}
	if !h.CanInput(sub) {
		t.Fatal("attached viewer was dropped below the byte budget")
	}
	want := bytes.Repeat(line, 700)
	var got []byte
	for len(got) < len(want) {
		select {
		case <-sub.OutputReady:
			chunk := sub.TakeOutput()
			if len(chunk) == 0 || len(chunk) > OutputChunkSize {
				t.Fatalf("invalid output chunk size: %d", len(chunk))
			}
			got = append(got, chunk...)
		default:
			t.Fatal("queued bytes failed to signal readiness")
		}
	}
	if !bytes.Equal(got, want) {
		t.Fatal("short reads were reordered or changed")
	}
}

func TestConcurrentTakeoverPublishAndStaleInputChecks(t *testing.T) {
	var h Hub
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 100 {
				s, err := h.AttachMode(protocol.AttachTakeover, false)
				if err == nil {
					h.Publish([]byte("frame"))
					_ = h.CanInput(s)
					h.Detach(s)
				}
			}
		})
	}
	wg.Wait()
	h.Close()
}

func TestJoinAndResizeBurstsDoNotEvictControllers(t *testing.T) {
	var h Hub
	var members []*Subscription
	for range 24 {
		s, err := h.AttachMode(protocol.AttachShared, true)
		if err != nil {
			t.Fatal(err)
		}
		members = append(members, s)
	}
	for range 100 {
		h.NotifySize()
		h.RequestRefresh(members[1])
	}
	for i, s := range members {
		if !h.CanInput(s) || h.OwnsSize(s) != (i == 0) {
			t.Fatal("notice burst displaced a healthy writer")
		}
	}
	h.Detach(members[0])
	if !h.OwnsSize(members[1]) {
		t.Fatal("burst broke ownership promotion")
	}
	h.Close()
}

func TestEffectiveSizeUsesSmallestWriterAndIgnoresReaders(t *testing.T) {
	var h Hub
	large, _ := h.AttachMode(protocol.AttachShared, true)
	if got, ok := h.SetSize(large, task.Size{Rows: 40, Cols: 160}); !ok || got != (task.Size{Rows: 40, Cols: 160}) {
		t.Fatalf("large initial size: %+v %v", got, ok)
	}
	reader, _ := h.AttachMode(protocol.AttachReadOnly, true)
	if _, ok := h.SetSize(reader, task.Size{Rows: 10, Cols: 30}); ok {
		t.Fatal("read-only viewer was allowed to resize")
	}
	small, _ := h.AttachMode(protocol.AttachShared, true)
	if got, ok := h.SetSize(small, task.Size{Rows: 24, Cols: 80}); !ok || got != (task.Size{Rows: 24, Cols: 80}) {
		t.Fatalf("smaller writer did not shrink effective size: %+v %v", got, ok)
	}
	if got, ok := h.SetSize(large, task.Size{Rows: 50, Cols: 200}); !ok || got != (task.Size{Rows: 24, Cols: 80}) {
		t.Fatalf("larger writer resize overrode smaller writer: %+v %v", got, ok)
	}
	h.Detach(small)
	if got, ok := h.EffectiveSize(); !ok || got != (task.Size{Rows: 50, Cols: 200}) {
		t.Fatalf("detaching smaller writer did not restore remaining size: %+v %v", got, ok)
	}
	h.Close()
}

func TestOverflowResyncKeepsSnapshotSubscriberAlive(t *testing.T) {
	var h Hub
	var last string
	h.SetShadow(
		func(p []byte) { last = string(p) },
		func(int) []byte { return []byte("ATTACH:" + last) },
		func(int) []byte { return []byte("RESYNC:" + last) },
	)
	s, err := h.AttachModeWithSnapshot(protocol.AttachShared, true, true)
	if err != nil {
		t.Fatal(err)
	}
	chunk := bytes.Repeat([]byte("A"), OutputChunkSize)
	for range outputQueueBytes/OutputChunkSize + 10 {
		h.Publish(chunk)
	}
	h.Publish([]byte("FINAL-MARKER"))
	select {
	case <-s.Done:
		t.Fatalf("snapshot subscriber was evicted on overflow: %+v", s.Reason())
	default:
	}
	got := string(s.TakeOutput())
	if got != "RESYNC:FINAL-MARKER" {
		t.Fatalf("expected resync snapshot with latest state, got %q", got)
	}
	h.Close()
}

func TestPrepareAttachSizeHonorsModeAndExistingWriters(t *testing.T) {
	var h Hub
	large, err := h.AttachMode(protocol.AttachShared, true)
	if err != nil {
		t.Fatal(err)
	}
	h.SetSize(large, task.Size{Rows: 40, Cols: 120})

	eff, ok, err := h.PrepareAttachSize(protocol.AttachShared, task.Size{Rows: 24, Cols: 80})
	if err != nil || !ok || eff != (task.Size{Rows: 24, Cols: 80}) {
		t.Fatalf("shared smaller join got (%+v, %v, %v), want (24x80, true, nil)", eff, ok, err)
	}
	eff, ok, err = h.PrepareAttachSize(protocol.AttachReadOnly, task.Size{Rows: 10, Cols: 30})
	if err != nil || !ok || eff != (task.Size{Rows: 40, Cols: 120}) {
		t.Fatalf("readonly join should preserve 40x120, got (%+v, %v, %v)", eff, ok, err)
	}
	if _, _, err := h.PrepareAttachSize(protocol.AttachExclusive, task.Size{Rows: 24, Cols: 80}); !errors.Is(err, ErrBusy) {
		t.Fatalf("exclusive while owned got err=%v, want ErrBusy", err)
	}
	eff, ok, err = h.PrepareAttachSize(protocol.AttachTakeover, task.Size{Rows: 24, Cols: 80})
	if err != nil || !ok || eff != (task.Size{Rows: 24, Cols: 80}) {
		t.Fatalf("takeover should use taker size 24x80, got (%+v, %v, %v)", eff, ok, err)
	}
	h.Close()
}

func TestDeltaReplayResumesIncrementallyAndFallsBackCleanly(t *testing.T) {
	var h Hub
	alt := false
	h.SetShadow(
		func([]byte) {},
		func(int) []byte { return []byte("FULL-SNAP") },
		func(int) []byte { return []byte("RESYNC") },
	)
	h.SetDeltaHooks(
		func() bool { return alt },
		func() []byte { return []byte("\x1b[?25h") },
	)
	h.Publish([]byte("hello "))

	// First attach has no cursor -> full snapshot.
	s1, err := h.AttachModeWithOptions(protocol.AttachShared, true, AttachOptions{Snapshot: true})
	if err != nil {
		t.Fatal(err)
	}
	if !s1.Snapshot || s1.Delta || s1.Seq != 6 || s1.SnapshotBytes != 9 {
		t.Fatalf("unexpected first attach state: %+v", s1)
	}
	if got := string(s1.TakeOutput()); got != "FULL-SNAP" {
		t.Fatalf("got %q, want FULL-SNAP", got)
	}
	h.Detach(s1)

	// New output while detached -> incremental delta replay.
	h.Publish([]byte("world"))
	s2, err := h.AttachModeWithOptions(protocol.AttachShared, true, AttachOptions{
		Snapshot:   true,
		HasCursor:  true,
		SinceSeq:   s1.Seq,
		DeltaEpoch: s1.DeltaEpoch,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !s2.Delta || s2.Snapshot || s2.Seq != 11 {
		t.Fatalf("expected delta attach at seq=11, got %+v", s2)
	}
	if got := string(s2.TakeOutput()); got != "\x1b[?2026hworld\x1b[?25h\x1b[?2026l" {
		t.Fatalf("unexpected delta payload: %q", got)
	}
	h.Detach(s2)

	// Zero new output -> modes-only delta wrapped in Synchronized Output so
	// ?2026h held by the TUI is always cleanly released with ?2026l.
	s3, err := h.AttachModeWithOptions(protocol.AttachShared, true, AttachOptions{
		Snapshot:   true,
		HasCursor:  true,
		SinceSeq:   s2.Seq,
		DeltaEpoch: s2.DeltaEpoch,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !s3.Delta || string(s3.TakeOutput()) != "\x1b[?2026h\x1b[?25h\x1b[?2026l" {
		t.Fatalf("expected sync-wrapped modes-only delta, got delta=%v", s3.Delta)
	}
	h.Detach(s3)

	// Delta reconnect must respect ReplayLimitBytes (SwitchLimitKB), not fullLimit.
	big := bytes.Repeat([]byte("a"), 80*1024)
	h.Publish(big)
	sQuick, err := h.AttachModeWithOptions(protocol.AttachShared, true, AttachOptions{
		Snapshot:         true,
		HasCursor:        true,
		SinceSeq:         s3.Seq,
		DeltaEpoch:       s3.DeltaEpoch,
		BurstLimitBytes:  512 * 1024,
		ReplayLimitBytes: 64 * 1024,
	})
	if err != nil {
		t.Fatal(err)
	}
	if sQuick.Delta || !sQuick.Snapshot {
		t.Fatalf("expected delta > ReplayLimitBytes (64 KB) to fall back to replay-capped snapshot, got delta=%v snap=%v", sQuick.Delta, sQuick.Snapshot)
	}
	h.Detach(sQuick)

	// Resize invalidation -> falls back to full snapshot.
	h.InvalidateDelta()
	s4, err := h.AttachModeWithOptions(protocol.AttachShared, true, AttachOptions{
		Snapshot:   true,
		HasCursor:  true,
		SinceSeq:   s3.Seq,
		DeltaEpoch: s3.DeltaEpoch,
	})
	if err != nil {
		t.Fatal(err)
	}
	if s4.Delta || !s4.Snapshot || string(s4.TakeOutput()) != "FULL-SNAP" {
		t.Fatalf("expected snapshot fallback after InvalidateDelta, got %+v", s4)
	}
	h.Detach(s4)

	// Overflow past defaultReplayBytes -> falls back to full snapshot.
	chunk := bytes.Repeat([]byte("Z"), 64*1024)
	for range defaultReplayBytes/(64*1024) + 2 {
		h.Publish(chunk)
	}
	s5, err := h.AttachModeWithOptions(protocol.AttachShared, true, AttachOptions{
		Snapshot:   true,
		HasCursor:  true,
		SinceSeq:   s4.Seq,
		DeltaEpoch: s4.DeltaEpoch,
	})
	if err != nil {
		t.Fatal(err)
	}
	if s5.Delta || !s5.Snapshot {
		t.Fatalf("expected snapshot fallback after ring overflow, got %+v", s5)
	}
	h.Close()
}

func TestPerClientBurstLimitTriggersResyncAtConfiguredThreshold(t *testing.T) {
	var h Hub
	var last string
	h.SetShadow(
		func(p []byte) { last = string(p) },
		func(int) []byte { return []byte("ATTACH") },
		func(int) []byte { return []byte("RESYNC:" + last) },
	)
	small, err := h.AttachModeWithOptions(protocol.AttachShared, true, AttachOptions{
		Snapshot:        true,
		BurstLimitBytes: 512 * 1024,
	})
	if err != nil {
		t.Fatal(err)
	}
	large, err := h.AttachModeWithOptions(protocol.AttachShared, true, AttachOptions{
		Snapshot:        true,
		BurstLimitBytes: 2 * 1024 * 1024,
	})
	if err != nil {
		t.Fatal(err)
	}
	chunk := bytes.Repeat([]byte("B"), OutputChunkSize)
	for range 20 { // 640 KiB: exceeds 512 KiB small limit, fits in 2 MiB large limit.
		h.Publish(chunk)
	}
	h.Publish([]byte("TAIL-OK"))

	if got := string(small.TakeOutput()); got != "RESYNC:TAIL-OK" {
		t.Fatalf("expected 512 KiB subscriber to resync cleanly, got len=%d %q", len(got), got[:min(len(got), 40)])
	}
	var largeOut bytes.Buffer
	for d := large.TakeOutput(); len(d) > 0; d = large.TakeOutput() {
		largeOut.Write(d)
	}
	if !bytes.HasSuffix(largeOut.Bytes(), []byte("TAIL-OK")) || bytes.Contains(largeOut.Bytes(), []byte("RESYNC:")) {
		t.Fatalf("expected 2 MiB subscriber to receive raw bytes without resync, got len=%d", largeOut.Len())
	}
	h.Close()
}

func TestActiveBurstCapCoalescesEvenWhenReaderDrainsFast(t *testing.T) {
	var h Hub
	var last string
	h.SetShadow(
		func(p []byte) { last = string(p) },
		func(int) []byte { return []byte("ATTACH") },
		func(int) []byte { return []byte("RESYNC:" + last) },
	)
	s, err := h.AttachModeWithOptions(protocol.AttachShared, true, AttachOptions{
		Snapshot:        true,
		BurstLimitBytes: 512 * 1024,
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = s.TakeOutput() // consume initial ATTACH snapshot
	// Simulate a fast-draining sshd TCP buffer: drain every chunk immediately as it
	// is published while publishing 2.5 MiB continuously.
	chunk := bytes.Repeat([]byte("R"), OutputChunkSize)
	totalDrained := 0
	for range 80 { // 80 * 32 KiB = 2.5 MiB
		h.Publish(chunk)
		for d := s.TakeOutput(); len(d) > 0; d = s.TakeOutput() {
			totalDrained += len(d)
		}
	}
	h.Publish([]byte("RESIZE-DONE"))
	// Wait for the 100ms settle timer to emit the final shadow resync snapshot.
	var final string
	deadline := time.After(time.Second)
	for final == "" {
		select {
		case <-s.OutputReady:
			final = string(s.TakeOutput())
		case <-deadline:
			t.Fatal("timed out waiting for burst coalesce resync")
		}
	}
	if final != "RESYNC:RESIZE-DONE" {
		t.Fatalf("expected coalesced resync snapshot, got %q", final)
	}
	if totalDrained > 512*1024 {
		t.Fatalf("active burst cap leaked %d bytes (> 512 KiB) before coalescing", totalDrained)
	}
	h.Close()
}

func TestBurstLimitUnifiesDeltaAttachResyncAndInitialLimits(t *testing.T) {
	var h Hub
	var gotAttachLimit, gotResyncLimit int
	h.SetShadow(
		func([]byte) {},
		func(limit int) []byte {
			gotAttachLimit = limit
			return bytes.Repeat([]byte("S"), min(limit, 64*1024))
		},
		func(limit int) []byte {
			gotResyncLimit = limit
			return []byte("RESYNC")
		},
	)
	h.SetDeltaHooks(
		func() bool { return false },
		func() []byte { return []byte("\x1b[?25h") },
	)

	// 1. Oversized CaptureInitial falls back to bounded attach snapshot.
	h.CaptureInitial()
	chunk := bytes.Repeat([]byte("I"), 64*1024)
	for range 12 { // 768 KiB > 256 KiB client limit
		h.Publish(chunk)
	}
	sInit, err := h.AttachModeWithOptions(protocol.AttachShared, true, AttachOptions{
		Snapshot:        true,
		BurstLimitBytes: 256 * 1024,
	})
	if err != nil {
		t.Fatal(err)
	}
	if sInit.Initial || !sInit.Snapshot || gotAttachLimit != 256*1024 {
		t.Fatalf("expected oversized initial capture to fall back to 256 KiB snapshot, got initial=%v snap=%v limit=%d", sInit.Initial, sInit.Snapshot, gotAttachLimit)
	}
	baseSeq, baseEpoch := sInit.Seq, sInit.DeltaEpoch
	h.Detach(sInit)

	// 2. Publish 700 KiB while detached: 1 MiB client resumes via delta, 512 KiB client falls back to 512 KiB snapshot.
	for range 11 { // 704 KiB
		h.Publish(bytes.Repeat([]byte("D"), 64*1024))
	}
	sLarge, err := h.AttachModeWithOptions(protocol.AttachShared, true, AttachOptions{
		Snapshot:        true,
		HasCursor:       true,
		SinceSeq:        baseSeq,
		DeltaEpoch:      baseEpoch,
		BurstLimitBytes: 1024 * 1024,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !sLarge.Delta || sLarge.Snapshot {
		t.Fatalf("expected 1 MiB client to receive 704 KiB delta, got delta=%v snap=%v", sLarge.Delta, sLarge.Snapshot)
	}
	// Live output arriving before the client drains its 704 KiB delta must NOT wipe the replay.
	h.Publish([]byte("LIVE-AFTER-DELTA"))
	var drained bytes.Buffer
	for d := sLarge.TakeOutput(); len(d) > 0; d = sLarge.TakeOutput() {
		drained.Write(d)
	}
	if !bytes.Contains(drained.Bytes(), []byte("LIVE-AFTER-DELTA")) || bytes.Contains(drained.Bytes(), []byte("RESYNC")) {
		t.Fatalf("expected live output appended after delta without spurious resync, got len=%d", drained.Len())
	}
	h.Detach(sLarge)

	sSmall, err := h.AttachModeWithOptions(protocol.AttachShared, true, AttachOptions{
		Snapshot:        true,
		HasCursor:       true,
		SinceSeq:        baseSeq,
		DeltaEpoch:      baseEpoch,
		BurstLimitBytes: 512 * 1024,
	})
	if err != nil {
		t.Fatal(err)
	}
	if sSmall.Delta || !sSmall.Snapshot || gotAttachLimit != 512*1024 {
		t.Fatalf("expected 512 KiB client to fall back to 512 KiB snapshot on 704 KiB delta, got delta=%v snap=%v limit=%d", sSmall.Delta, sSmall.Snapshot, gotAttachLimit)
	}

	// 3. Overflow on sSmall passes its 512 KiB replayLimit to resyncSnap.
	for range 20 { // > 512 KiB
		h.Publish(bytes.Repeat([]byte("O"), OutputChunkSize))
	}
	if got := string(sSmall.TakeOutput()); got != "RESYNC" || gotResyncLimit != 512*1024 {
		t.Fatalf("expected 512 KiB resync callback, got %q limit=%d", got, gotResyncLimit)
	}
	h.Close()
}

func TestHubSplitReplayAndBurstLimitsWithOnDemandExpand(t *testing.T) {
	var h Hub
	var gotAttachLimit, gotResyncLimit int
	h.SetShadow(
		func([]byte) {},
		func(limit int) []byte {
			gotAttachLimit = limit
			return []byte("FAST-SNAP")
		},
		func(limit int) []byte {
			gotResyncLimit = limit
			return []byte("FULL-HIST")
		},
	)
	h.Publish([]byte("hello"))

	sub, err := h.AttachModeWithOptions(protocol.AttachShared, true, AttachOptions{
		Snapshot:         true,
		BurstLimitBytes:  512 * 1024,
		ReplayLimitBytes: 64 * 1024,
	})
	if err != nil {
		t.Fatal(err)
	}
	if gotAttachLimit != 64*1024 {
		t.Fatalf("expected fast attach replay limit 64 KiB, got %d", gotAttachLimit)
	}
	if kind, data := sub.TakeFrame(); kind != protocol.Output || string(data) != "FAST-SNAP" {
		t.Fatalf("expected initial Output FAST-SNAP, got (%d, %q)", kind, data)
	}

	epochBefore := sub.DeltaEpoch
	if !h.ExpandHistory(sub, 512*1024) {
		t.Fatal("expected ExpandHistory to succeed")
	}
	if gotResyncLimit != 512*1024 {
		t.Fatalf("expected expand limit 512 KiB, got %d", gotResyncLimit)
	}
	h.Publish([]byte("AFTER-EXPAND"))

	if kind, data := sub.TakeFrame(); kind != protocol.Expand || string(data) != "FULL-HIST" {
		t.Fatalf("expected Expand frame FULL-HIST, got (%d, %q)", kind, data)
	}
	if kind, data := sub.TakeFrame(); kind != protocol.Output || string(data) != "AFTER-EXPAND" {
		t.Fatalf("expected Output frame AFTER-EXPAND, got (%d, %q)", kind, data)
	}
	if h.deltaEpoch != epochBefore {
		t.Fatalf("ExpandHistory must not invalidate deltaEpoch: before=%d after=%d", epochBefore, h.deltaEpoch)
	}
	h.Close()
}

func TestSustainedBurstStaysCoalescedWithCompactProgressAndReplayCappedSettle(t *testing.T) {
	var h Hub
	var resyncLimits []int
	var last string
	h.SetShadow(
		func(p []byte) { last = string(p) },
		func(int) []byte { return []byte("ATTACH") },
		func(limit int) []byte {
			resyncLimits = append(resyncLimits, limit)
			payload := bytes.Repeat([]byte("S"), min(limit, 16*1024))
			if limit > 16*1024 {
				payload = bytes.Repeat([]byte("S"), limit)
			}
			tag := []byte("RESYNC:" + last)
			if len(payload) > len(tag) {
				copy(payload[len(payload)-len(tag):], tag)
			}
			return payload
		},
	)
	sub, err := h.AttachModeWithOptions(protocol.AttachShared, true, AttachOptions{
		Snapshot:         true,
		BurstLimitBytes:  512 * 1024,
		ReplayLimitBytes: 64 * 1024,
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = sub.TakeOutput() // consume ATTACH

	// Continuously flood >4 MiB over ~850ms (>2x burstCoalesceMax) while draining
	// immediately like a fast sshd TCP buffer.
	chunk := bytes.Repeat([]byte("F"), OutputChunkSize)
	totalDrained := 0
	stopAt := time.Now().Add(850 * time.Millisecond)
	for time.Now().Before(stopAt) {
		for range 4 { // 128 KiB per 20ms (~6.4 MiB/s)
			h.Publish(chunk)
			for d := sub.TakeOutput(); len(d) > 0; d = sub.TakeOutput() {
				totalDrained += len(d)
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	h.Publish([]byte("FLOOD-DONE"))
	for d := sub.TakeOutput(); len(d) > 0; d = sub.TakeOutput() {
		totalDrained += len(d)
	}

	// Wait for the settle resync snapshot after the burst ends.
	var lastChunk []byte
	deadline := time.After(time.Second)
	for !bytes.Contains(lastChunk, []byte("FLOOD-DONE")) {
		select {
		case <-sub.OutputReady:
			for d := sub.TakeOutput(); len(d) > 0; d = sub.TakeOutput() {
				totalDrained += len(d)
				lastChunk = append(lastChunk, d...)
			}
		case <-deadline:
			t.Fatalf("timed out waiting for settled resync; limits=%v drained=%d", resyncLimits, totalDrained)
		}
	}

	// Must have emitted at least one compact mid-burst progress frame (16 KiB)
	// and finished with a replay-capped settled snapshot (64 KiB), NEVER 512 KiB.
	if len(resyncLimits) < 2 {
		t.Fatalf("expected mid-burst progress tick + settled resync, got limits=%v", resyncLimits)
	}
	if resyncLimits[0] != minReplayLimitBytes {
		t.Fatalf("expected compact 16 KiB mid-burst progress limit, got %v", resyncLimits)
	}
	if resyncLimits[len(resyncLimits)-1] != 64*1024 {
		t.Fatalf("expected final settled resync to use 64 KiB replayLimit, got %v", resyncLimits)
	}
	// Total bytes over the entire >4 MiB sustained flood must stay near the
	// single initial 512 KiB window + tiny progress frames + 64 KiB settle (< 700 KiB),
	// never re-leaking 512 KiB raw + 512 KiB resync every 350ms.
	if totalDrained > 700*1024 {
		t.Fatalf("sustained burst leaked too much wire traffic: %d bytes (limits=%v)", totalDrained, resyncLimits)
	}
	h.Close()
}

func TestMultiChunkSnapshotNeverTearsMidFrame(t *testing.T) {
	var h Hub
	snapPayload := append([]byte("\x1b[?2026h"), bytes.Repeat([]byte("A"), 60*1024)...)
	snapPayload = append(snapPayload, "\x1b[?2026l"...)
	h.SetShadow(
		func([]byte) {},
		func(int) []byte { return snapPayload },
		func(int) []byte { return snapPayload },
	)
	sub, err := h.AttachModeWithOptions(protocol.AttachShared, true, AttachOptions{
		Snapshot:         true,
		BurstLimitBytes:  64 * 1024,
		ReplayLimitBytes: 64 * 1024,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Pop chunk 1 (32 KiB) of the 60 KiB attach snapshot; chunk 2 is still queued.
	chunk1 := sub.TakeOutput()
	if len(chunk1) != OutputChunkSize || !bytes.HasPrefix(chunk1, []byte("\x1b[?2026h")) {
		t.Fatalf("unexpected chunk 1 len=%d", len(chunk1))
	}
	// Trigger a burst >64 KiB before chunk 2 is popped: chunk 2 MUST NOT be dropped!
	for range 4 {
		h.Publish(bytes.Repeat([]byte("B"), OutputChunkSize))
	}
	chunk2 := sub.TakeOutput()
	if !bytes.HasSuffix(chunk2, []byte("\x1b[?2026l")) {
		t.Fatalf("chunk 2 of active snapshot was torn mid-frame: len=%d", len(chunk2))
	}
	h.Close()
}

func TestExpandHistoryBoundedAndSinglePending(t *testing.T) {
	var h Hub
	bigSnap := bytes.Repeat([]byte("E"), 512*1024)
	h.SetShadow(
		func([]byte) {},
		func(int) []byte { return []byte("INIT") },
		func(int) []byte { return bigSnap },
	)
	sub, err := h.AttachModeWithOptions(protocol.AttachShared, true, AttachOptions{
		Snapshot:         true,
		BurstLimitBytes:  512 * 1024,
		ReplayLimitBytes: 64 * 1024,
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = sub.TakeOutput()
	if !h.ExpandHistory(sub, 512*1024) {
		t.Fatal("first ExpandHistory should succeed")
	}
	// Second ExpandHistory while first is still queued must be rejected instead of growing unboundedly.
	if h.ExpandHistory(sub, 512*1024) {
		t.Fatal("concurrent duplicate ExpandHistory must be rejected while previous expand is pending")
	}
	h.Close()
}

func TestResyncNotifiesHealthyPeersOfNewDeltaEpoch(t *testing.T) {
	var h Hub
	h.SetShadow(
		func([]byte) {},
		func(int) []byte { return []byte("SNAP") },
		func(int) []byte { return []byte("RESYNC") },
	)
	healthy, err := h.AttachModeWithOptions(protocol.AttachShared, true, AttachOptions{
		Snapshot:        true,
		BurstLimitBytes: 2 * 1024 * 1024,
	})
	if err != nil {
		t.Fatal(err)
	}
	slow, err := h.AttachModeWithOptions(protocol.AttachShared, true, AttachOptions{
		Snapshot:        true,
		BurstLimitBytes: 64 * 1024,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Drain initial notices.
	for len(healthy.Notices) > 0 {
		<-healthy.Notices
	}
	for range 4 {
		h.Publish(bytes.Repeat([]byte("X"), OutputChunkSize))
		for len(healthy.TakeOutput()) > 0 {
		}
	}
	_ = slow.TakeOutput() // triggers resync -> deltaEpoch++ + notifyRoles()
	var gotEpoch uint64
	for len(healthy.Notices) > 0 {
		n := <-healthy.Notices
		if n.DeltaEpoch > gotEpoch {
			gotEpoch = n.DeltaEpoch
		}
	}
	if gotEpoch == 0 || gotEpoch != h.deltaEpoch {
		t.Fatalf("healthy peer did not receive updated DeltaEpoch: got=%d want=%d", gotEpoch, h.deltaEpoch)
	}
	h.Close()
}

func TestResyncEmitsOrderedResyncNoticeAndPreservesDeltaResume(t *testing.T) {
	var h Hub
	h.SetShadow(
		func([]byte) {},
		func(int) []byte { return []byte("INITIAL-SNAP") },
		func(int) []byte { return []byte("RESYNC-SNAP-PAYLOAD") },
	)
	h.SetDeltaHooks(
		func() bool { return false },
		func() []byte { return nil },
	)
	sub, err := h.AttachModeWithOptions(protocol.AttachShared, true, AttachOptions{
		Snapshot:        true,
		BurstLimitBytes: 64 * 1024,
	})
	if err != nil {
		t.Fatal(err)
	}
	if kind, data := sub.TakeFrame(); kind != protocol.Output || string(data) != "INITIAL-SNAP" {
		t.Fatalf("unexpected initial frame: kind=%d data=%q", kind, data)
	}
	// Overflow the 64 KiB buffer to trigger resync.
	for range 4 {
		h.Publish(bytes.Repeat([]byte("Z"), OutputChunkSize))
	}
	// First frame after resync MUST be the inline role notice with new epoch, exact seq, and snapshot byte count.
	kind, data := sub.TakeFrame()
	if kind != protocol.Notice {
		t.Fatalf("expected inline protocol.Notice before resync snapshot, got kind=%d", kind)
	}
	var notice protocol.NoticeMessage
	if err := json.Unmarshal(data, &notice); err != nil {
		t.Fatalf("decode resync notice: %v", err)
	}
	if notice.Type != "role" || !notice.Resync {
		t.Fatalf("expected resync role notice, got %+v", notice)
	}
	if notice.DeltaEpoch == 0 || notice.DeltaEpoch != h.deltaEpoch {
		t.Fatalf("resync notice DeltaEpoch=%d want %d", notice.DeltaEpoch, h.deltaEpoch)
	}
	if notice.Seq != h.totalSeq {
		t.Fatalf("resync notice Seq=%d want %d", notice.Seq, h.totalSeq)
	}
	if notice.SnapshotBytes != uint64(len("RESYNC-SNAP-PAYLOAD")) {
		t.Fatalf("resync notice SnapshotBytes=%d want %d", notice.SnapshotBytes, len("RESYNC-SNAP-PAYLOAD"))
	}

	// Next frame is the resync snapshot itself, which client absorbs via skip without incrementing seq.
	clientSeq := notice.Seq
	clientEpoch := notice.DeltaEpoch
	skip := notice.SnapshotBytes
	kind, snapData := sub.TakeFrame()
	if kind != protocol.Output || string(snapData) != "RESYNC-SNAP-PAYLOAD" {
		t.Fatalf("expected resync snapshot frame, got kind=%d data=%q", kind, snapData)
	}
	skip -= uint64(len(snapData))
	if skip != 0 {
		t.Fatalf("expected skip=0 after snapshot, got %d", skip)
	}

	// Immediately publishing while burstBytes is still full enters burst coalescing;
	// after the 100ms settle timer, another inline resync notice + snapshot advances
	// the baseline cleanly and drains burstBytes so subsequent live bytes flow raw.
	h.Publish([]byte("COALESCED-BURST"))
	deadline := time.After(time.Second)
	for {
		select {
		case <-sub.OutputReady:
			k, d := sub.TakeFrame()
			if k == protocol.Notice {
				var n protocol.NoticeMessage
				if err := json.Unmarshal(d, &n); err != nil {
					t.Fatalf("decode settled resync notice: %v", err)
				}
				if !n.Resync || n.DeltaEpoch != h.deltaEpoch || n.Seq != h.totalSeq {
					t.Fatalf("unexpected settled resync notice: %+v (want epoch=%d seq=%d)", n, h.deltaEpoch, h.totalSeq)
				}
				clientSeq = n.Seq
				clientEpoch = n.DeltaEpoch
				skip = n.SnapshotBytes
				continue
			}
			if k == protocol.Output {
				skip -= uint64(len(d))
				if skip != 0 {
					t.Fatalf("expected skip=0 after settled snapshot, got %d", skip)
				}
				goto settled
			}
		case <-deadline:
			t.Fatal("timed out waiting for settled resync after burst")
		}
	}
settled:
	// Live output after settled resync increments clientSeq in exact lockstep with h.totalSeq.
	h.Publish([]byte("LIVE-AFTER"))
	kind, liveData := sub.TakeFrame()
	if kind != protocol.Output || string(liveData) != "LIVE-AFTER" {
		t.Fatalf("expected LIVE-AFTER output, got kind=%d data=%q", kind, liveData)
	}
	clientSeq += uint64(len(liveData))
	h.Detach(sub)

	// Re-attaching after more output resumes incrementally with ONLY the post-detach bytes.
	h.Publish([]byte("POST-DETACH"))
	reattached, err := h.AttachModeWithOptions(protocol.AttachShared, true, AttachOptions{
		Snapshot:        true,
		HasCursor:       true,
		SinceSeq:        clientSeq,
		DeltaEpoch:      clientEpoch,
		BurstLimitBytes: 64 * 1024,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !reattached.Delta || reattached.Snapshot {
		t.Fatalf("expected incremental delta resume after resync, got delta=%v snap=%v", reattached.Delta, reattached.Snapshot)
	}
	if got := string(reattached.TakeOutput()); !bytes.Contains([]byte(got), []byte("POST-DETACH")) || bytes.Contains([]byte(got), []byte("LIVE-AFTER")) {
		t.Fatalf("unexpected delta payload after resync: %q", got)
	}
	h.Close()
}
