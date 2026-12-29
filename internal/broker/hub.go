// Package broker owns task lifetime and client attachment policy, independently of UI lifetime.
package broker

import (
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/raywcm/taskdock/internal/protocol"
	"github.com/raywcm/taskdock/internal/task"
)

const (
	OutputChunkSize     = 32 * 1024
	outputQueueBytes    = 8 * 1024 * 1024
	minReplayLimitBytes = 16 * 1024
	minResyncLimitBytes = 64 * 1024
	rawDeltaMaxBytes    = 32 * 1024
	defaultReplayBytes  = 512 * 1024
	deltaRingBytes      = outputQueueBytes
	burstCoalesceSettle = 100 * time.Millisecond
	burstCoalesceMax    = 350 * time.Millisecond
)

type outputItem struct {
	kind    protocol.Kind
	data    []byte
	replay  bool
	frameID uint64
}

type deltaRing struct {
	buf  []byte
	head int
	full bool
}

func (r *deltaRing) len() int {
	if r.full {
		return len(r.buf)
	}
	return r.head
}

func (r *deltaRing) write(p []byte) {
	if len(p) == 0 {
		return
	}
	if len(p) >= deltaRingBytes {
		if len(r.buf) < deltaRingBytes {
			r.buf = make([]byte, deltaRingBytes)
		}
		copy(r.buf, p[len(p)-deltaRingBytes:])
		r.head = 0
		r.full = true
		return
	}
	if !r.full && len(r.buf)+len(p) <= deltaRingBytes {
		r.buf = append(r.buf, p...)
		r.head = len(r.buf)
		return
	}
	if len(r.buf) < deltaRingBytes {
		next := make([]byte, deltaRingBytes)
		copy(next, r.buf)
		r.head = len(r.buf)
		r.buf = next
	}
	n := copy(r.buf[r.head:], p)
	r.head += n
	if r.head == deltaRingBytes {
		r.head = 0
		r.full = true
	}
	if n < len(p) {
		r.head = copy(r.buf, p[n:])
		r.full = true
	}
}

func (r *deltaRing) sliceSince(since, total uint64, maxBytes int) ([]byte, bool) {
	n := uint64(r.len())
	if since > total || total-since > n {
		return nil, false
	}
	want := int(total - since)
	if maxBytes >= 0 && want > maxBytes {
		return nil, false
	}
	if want == 0 {
		return nil, true
	}
	out := make([]byte, want)
	if !r.full {
		start := r.head - want
		copy(out, r.buf[start:r.head])
		return out, true
	}
	start := (r.head - want + len(r.buf)) % len(r.buf)
	first := copy(out, r.buf[start:])
	if first < want {
		copy(out[first:], r.buf[:want-first])
	}
	return out, true
}

var (
	ErrBusy   = errors.New("task already has a controlling client")
	ErrClosed = errors.New("broker output is closed")
)

// Subscription is a lease. A stale disconnect must never evict a replacement.
type Subscription struct {
	OutputReady   <-chan struct{}
	Notices       <-chan protocol.NoticeMessage
	Done          <-chan struct{}
	hub           *Hub
	outputMu      sync.Mutex
	ready         chan struct{}
	queue         []outputItem
	queuedBytes     int
	replayBytes     int
	vpBytes         int
	nextFrameID     uint64
	activeFrameID   uint64
	needsResync     bool
	resyncCompact   bool
	resyncPending   atomic.Bool
	resyncEnabled   bool
	burstCapEnabled bool
	preview         bool
	resyncLimit     int
	fullLimit       int
	replayLimit     int
	burstBytes      int
	burstLastAt     time.Time
	coalescing      bool
	coalesceStart   time.Time
	coalesceMaxCap  bool
	coalesceTimer   *time.Timer
	coalesceGen     uint64
	notices         chan protocol.NoticeMessage
	size            task.Size
	done            chan struct{}
	reason          protocol.ErrorMessage // Published before Done closes.
	Mode            string
	Initial         bool
	Snapshot        bool
	Delta           bool
	AltScreen       bool
	Seq             uint64
	DeltaEpoch      uint64
	SnapshotBytes   uint64
	ViewportBytes   uint64
	serial          uint64
	modern          bool
}

func (s *Subscription) Reason() protocol.ErrorMessage { <-s.Done; return s.reason }

func (s *Subscription) signalOutput() {
	select {
	case s.ready <- struct{}{}:
	default:
	}
}

// TakeOutput drains the next output chunk, skipping ordered inline notices.
// Taking ownership of the entire chunk lets the producer continue appending
// without sharing its bytes.
func (s *Subscription) TakeOutput() []byte {
	for {
		kind, data := s.TakeFrame()
		if len(data) == 0 || kind != protocol.Notice {
			return data
		}
	}
}

// TakeFrame drains the next ordered frame (protocol.Output, protocol.Expand, or
// an inline resync protocol.Notice).
func (s *Subscription) TakeFrame() (protocol.Kind, []byte) {
	if s.hub != nil && s.resyncPending.Load() {
		s.hub.mu.Lock()
		s.outputMu.Lock()
		notifyPeers := false
		if s.needsResync && s.vpBytes == 0 && s.activeFrameID == 0 {
			limit := s.replayLimit
			if s.resyncCompact {
				limit = min(limit, minReplayLimitBytes)
			}
			s.needsResync = false
			s.resyncCompact = false
			s.resyncPending.Store(false)
			if !s.preview {
				s.hub.deltaEpoch++
				notifyPeers = true
			}
			s.queue = nil
			s.queuedBytes = 0
			s.replayBytes = 0
			var snap []byte
			if s.hub.resyncSnap != nil {
				snap = s.hub.resyncSnap(limit)
			}
			s.nextFrameID++
			frameID := s.nextFrameID
			if s.modern && !s.preview {
				if payload, err := json.Marshal(protocol.NoticeMessage{
					Type:          "role",
					SizeOwner:     s.hub.owner == s,
					Writers:       s.hub.writersLocked(),
					DeltaEpoch:    s.hub.deltaEpoch,
					Resync:        true,
					Seq:           s.hub.totalSeq,
					SnapshotBytes: uint64(len(snap)),
				}); err == nil {
					s.queue = append(s.queue, outputItem{
						kind:    protocol.Notice,
						data:    payload,
						replay:  true,
						frameID: frameID,
					})
					s.queuedBytes += len(payload)
					s.replayBytes += len(payload)
				}
			}
			if len(snap) > 0 {
				s.queue = appendQueue(s.queue, protocol.Output, snap, true, frameID)
				s.queuedBytes += len(snap)
				s.replayBytes += len(snap)
				if s.burstCapEnabled && !s.coalescing {
					s.burstBytes = min(s.resyncLimit, s.burstBytes+len(snap))
					s.burstLastAt = time.Now()
				}
			}
		}
		kind, data := s.popLocked()
		if s.needsResync && s.vpBytes == 0 && s.activeFrameID == 0 {
			s.signalOutput()
		}
		s.outputMu.Unlock()
		if notifyPeers {
			s.hub.notifyRolesExcept(s)
		}
		s.hub.mu.Unlock()
		return kind, data
	}
	s.outputMu.Lock()
	defer s.outputMu.Unlock()
	return s.popLocked()
}

func (s *Subscription) hasPendingResyncLocked() bool {
	if s.needsResync || s.coalescing {
		return true
	}
	for _, item := range s.queue {
		if item.kind == protocol.Notice {
			return true
		}
	}
	return false
}

func (s *Subscription) popLocked() (protocol.Kind, []byte) {
	if len(s.queue) == 0 {
		s.activeFrameID = 0
		return 0, nil
	}
	item := s.queue[0]
	s.queue[0] = outputItem{}
	s.queuedBytes -= len(item.data)
	if s.replayBytes > 0 && item.replay {
		s.replayBytes = max(0, s.replayBytes-len(item.data))
	}
	if s.vpBytes > 0 {
		s.vpBytes = max(0, s.vpBytes-len(item.data))
	}
	if len(s.queue) == 1 {
		s.queue = s.queue[:0]
		s.activeFrameID = 0
	} else {
		s.queue = s.queue[1:]
		if item.frameID != 0 && s.queue[0].frameID == item.frameID {
			s.activeFrameID = item.frameID
		} else {
			s.activeFrameID = 0
		}
		s.signalOutput()
	}
	return item.kind, item.data
}

// clearAfterViewportLocked drops all queued output except any undrained phase-1
// viewport bytes or remaining chunks of an already-started atomic snapshot/expand
// frame so client counters and ?2026h..?2026l pairs never tear mid-frame.
func (s *Subscription) clearAfterViewportLocked() {
	if s.vpBytes <= 0 && s.activeFrameID == 0 {
		s.queue = nil
		s.queuedBytes = 0
		s.replayBytes = 0
		return
	}
	kept := 0
	keptReplay := 0
	keepCount := 0
	for i, item := range s.queue {
		keep := false
		if kept < s.vpBytes {
			keep = true
		} else if s.activeFrameID != 0 && item.frameID == s.activeFrameID {
			keep = true
		}
		if !keep {
			break
		}
		kept += len(item.data)
		if item.replay {
			keptReplay += len(item.data)
		}
		keepCount = i + 1
	}
	for i := keepCount; i < len(s.queue); i++ {
		s.queue[i] = outputItem{}
	}
	s.queue = s.queue[:keepCount]
	s.queuedBytes = kept
	s.replayBytes = keptReplay
}

func (s *Subscription) stopCoalesceLocked(flushResync bool) {
	s.coalesceGen++
	s.coalesceMaxCap = false
	if s.coalesceTimer != nil {
		s.coalesceTimer.Stop()
		s.coalesceTimer = nil
	}
	if s.coalescing {
		s.coalescing = false
		s.burstBytes = 0
		if flushResync {
			s.resyncCompact = false
			s.needsResync = true
			s.resyncPending.Store(true)
			s.signalOutput()
		}
	}
}

func (s *Subscription) armCoalesceLocked(d time.Duration, maxCap bool) {
	s.coalesceGen++
	gen := s.coalesceGen
	s.coalesceMaxCap = maxCap
	if s.coalesceTimer != nil {
		s.coalesceTimer.Stop()
	}
	s.coalesceTimer = time.AfterFunc(d, func() { s.finishCoalesce(gen) })
}

func (s *Subscription) finishCoalesce(gen uint64) {
	s.outputMu.Lock()
	if !s.coalescing || s.coalesceGen != gen {
		s.outputMu.Unlock()
		return
	}
	now := time.Now()
	if s.coalesceMaxCap && !s.burstLastAt.IsZero() && now.Sub(s.burstLastAt) < burstCoalesceSettle {
		// Sustained burst is still active: keep coalescing so zero raw flood bytes
		// leak between progress ticks, and emit a compact progress snapshot only.
		s.coalesceStart = now
		s.burstBytes = s.resyncLimit
		s.resyncCompact = true
		s.needsResync = true
		s.resyncPending.Store(true)
		s.armCoalesceLocked(burstCoalesceSettle, false)
		s.signalOutput()
		s.outputMu.Unlock()
		return
	}
	s.coalescing = false
	s.coalesceMaxCap = false
	s.coalesceTimer = nil
	s.burstBytes = 0
	s.resyncCompact = false
	s.needsResync = true
	s.resyncPending.Store(true)
	s.signalOutput()
	s.outputMu.Unlock()
}

func (s *Subscription) enqueue(data []byte, canResync bool) bool {
	s.outputMu.Lock()
	defer s.outputMu.Unlock()
	if s.coalescing {
		now := time.Now()
		s.burstLastAt = now
		if remaining := burstCoalesceMax - now.Sub(s.coalesceStart); remaining > 0 {
			d := burstCoalesceSettle
			maxCap := false
			if remaining <= burstCoalesceSettle {
				d = remaining
				maxCap = true
			}
			s.armCoalesceLocked(d, maxCap)
		}
		return true
	}
	if s.needsResync {
		return true
	}
	limit := outputQueueBytes
	if canResync && s.resyncEnabled && s.resyncLimit > 0 {
		limit = s.resyncLimit
	}
	liveQueued := s.queuedBytes - s.replayBytes
	hardCap := max(outputQueueBytes, limit+s.replayLimit)
	if len(data) > limit-liveQueued || len(data) > hardCap-s.queuedBytes {
		if canResync && s.resyncEnabled {
			s.stopCoalesceLocked(false)
			s.clearAfterViewportLocked()
			if s.burstCapEnabled {
				s.burstBytes = s.resyncLimit
				s.burstLastAt = time.Now()
			} else {
				s.burstBytes = 0
			}
			s.resyncCompact = false
			s.needsResync = true
			s.resyncPending.Store(true)
			s.signalOutput()
			return true
		}
		return false
	}
	// Active burst cap for fast-draining pipes (e.g. Linux sshd with multi-MiB
	// kernel TCP buffers): a leaky bucket keeps normal interactive and LLM
	// streaming 100% raw passthrough while coalescing multi-MiB bursts (such as
	// full-history resize redraws or sustained log floods) into compact shadow
	// progress frames and one clean replay-bounded resync snapshot on settle.
	if canResync && s.resyncEnabled && s.burstCapEnabled && s.resyncLimit > 0 {
		now := time.Now()
		if !s.burstLastAt.IsZero() && s.burstBytes > 0 {
			if elapsed := now.Sub(s.burstLastAt); elapsed > 0 {
				drainPerSec := min(256*1024, max(64*1024, s.resyncLimit/4))
				// Avoid int64(drainPerSec) * int64(elapsed) overflow after long idle periods.
				if elapsed >= time.Duration(s.burstBytes)*time.Second/time.Duration(drainPerSec)+time.Second {
					s.burstBytes = 0
					s.burstLastAt = now
				} else {
					drained := int(int64(drainPerSec) * int64(elapsed) / int64(time.Second))
					if drained > 0 {
						s.burstBytes = max(0, s.burstBytes-drained)
						if s.burstBytes == 0 {
							s.burstLastAt = now
						} else {
							consumed := time.Duration(int64(drained) * int64(time.Second) / int64(drainPerSec))
							s.burstLastAt = s.burstLastAt.Add(consumed)
						}
					}
				}
			}
		} else {
			s.burstLastAt = now
		}
		s.burstBytes += len(data)
		if s.burstBytes > s.resyncLimit {
			s.clearAfterViewportLocked()
			if s.vpBytes > 0 {
				// Phase-1 viewport is still undrained: schedule an immediate resync
				// right after phase 1 rather than holding a 100-350ms coalesce timer
				// while the client sits in ?2026h waiting for phase 2.
				s.burstBytes = s.resyncLimit
				s.burstLastAt = now
				s.resyncCompact = false
				s.needsResync = true
				s.resyncPending.Store(true)
				s.signalOutput()
				return true
			}
			s.coalescing = true
			s.coalesceStart = now
			s.burstLastAt = now
			s.armCoalesceLocked(burstCoalesceSettle, false)
			return true
		}
	}
	s.queuedBytes += len(data)
	s.queue = appendQueue(s.queue, protocol.Output, data, false, 0)
	s.signalOutput()
	return true
}

func appendQueue(queue []outputItem, kind protocol.Kind, data []byte, replay bool, frameID uint64) []outputItem {
	if last := len(queue) - 1; last >= 0 && queue[last].kind == kind && queue[last].replay == replay && queue[last].frameID == frameID && len(queue[last].data) < OutputChunkSize {
		count := min(len(data), OutputChunkSize-len(queue[last].data))
		queue[last].data = append(queue[last].data, data[:count]...)
		data = data[count:]
	}
	for len(data) != 0 {
		count := min(len(data), OutputChunkSize)
		queue = append(queue, outputItem{kind: kind, data: append([]byte(nil), data[:count]...), replay: replay, frameID: frameID})
		data = data[count:]
	}
	return queue
}

func appendOutput(queue [][]byte, data []byte) [][]byte {
	if last := len(queue) - 1; last >= 0 && len(queue[last]) < OutputChunkSize {
		count := min(len(data), OutputChunkSize-len(queue[last]))
		queue[last] = append(queue[last], data[:count]...)
		data = data[count:]
	}
	for len(data) != 0 {
		count := min(len(data), OutputChunkSize)
		queue = append(queue, append([]byte(nil), data[:count]...))
		data = data[count:]
	}
	return queue
}

type Hub struct {
	mu                 sync.Mutex
	members            map[*Subscription]struct{}
	owner              *Subscription
	serial             uint64
	closed             bool
	capture            bool
	pending            [][]byte
	pendingSize        int
	onPublish          func([]byte)
	attachSnap         func(int) []byte
	attachTwoPhaseSnap func(int) ([]byte, []byte)
	resyncSnap         func(int) []byte
	altScreen          func() bool
	modesSnap          func() []byte
	deltaSnap          func(uint64, int) ([]byte, bool)
	onDetach           func(uint64)
	totalSeq           uint64
	deltaEpoch         uint64
	delta              deltaRing
}

type AttachOptions struct {
	Snapshot         bool
	TwoPhase         bool
	Preview          bool
	HasCursor        bool
	SinceSeq         uint64
	DeltaEpoch       uint64
	BurstLimitBytes  int
	ReplayLimitBytes int
}

// SetShadow installs passive shadow-terminal callbacks invoked atomically
// under Hub.mu so snapshots align cleanly with the live byte stream.
func (h *Hub) SetShadow(onPublish func([]byte), attachSnap, resyncSnap func(int) []byte) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.onPublish = onPublish
	h.attachSnap = attachSnap
	h.resyncSnap = resyncSnap
}

// SetDeltaHooks installs callbacks used to decide whether a returning main-screen
// client can resume incrementally via raw delta bytes instead of a full snapshot.
func (h *Hub) SetDeltaHooks(altScreen func() bool, modesSnap func() []byte) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.altScreen = altScreen
	h.modesSnap = modesSnap
}

// SetDeltaShadowHooks installs callbacks that record detach boundaries and
// synthesize incremental main-screen updates (viewport + new scrollback lines
// only) when raw delta bytes are large (e.g. long-running spinner redraws).
func (h *Hub) SetDeltaShadowHooks(deltaSnap func(uint64, int) ([]byte, bool), onDetach func(uint64)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.deltaSnap = deltaSnap
	h.onDetach = onDetach
}

// SetTwoPhaseSnapshot installs an optional viewport-first + full-history
// snapshot callback used when a client advertises Synchronized Output (?2026).
func (h *Hub) SetTwoPhaseSnapshot(fn func(int) ([]byte, []byte)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.attachTwoPhaseSnap = fn
}

// InvalidateDelta advances the delta epoch so returning clients fall back to a
// fresh screen snapshot after viewport resizes or screen transitions.
func (h *Hub) InvalidateDelta() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.deltaEpoch++
}

func (h *Hub) CaptureInitial()                { h.mu.Lock(); defer h.mu.Unlock(); h.capture = true }
func (h *Hub) Attach() (*Subscription, error) { return h.AttachMode(protocol.AttachExclusive, false) }
func (h *Hub) AttachMode(mode string, modern bool) (*Subscription, error) {
	return h.AttachModeWithOptions(mode, modern, AttachOptions{})
}
func (h *Hub) AttachModeWithSnapshot(mode string, modern, snapshot bool) (*Subscription, error) {
	return h.AttachModeWithOptions(mode, modern, AttachOptions{Snapshot: snapshot})
}
func (h *Hub) AttachModeWithOptions(mode string, modern bool, opts AttachOptions) (*Subscription, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return nil, ErrClosed
	}
	if !protocol.ValidAttachMode(mode) {
		return nil, errors.New("invalid attachment mode")
	}
	if mode == protocol.AttachExclusive && h.owner != nil {
		return nil, ErrBusy
	}
	if mode == protocol.AttachTakeover {
		for s := range h.members {
			if s.Mode != protocol.AttachReadOnly {
				h.disconnect(s, "taken_over", "session control was taken over by another terminal")
			}
		}
	}
	resyncLimit := outputQueueBytes
	fullLimit := defaultReplayBytes
	if opts.BurstLimitBytes > 0 {
		resyncLimit = min(outputQueueBytes, max(minResyncLimitBytes, opts.BurstLimitBytes))
		fullLimit = resyncLimit
	}
	replayLimit := fullLimit
	if opts.ReplayLimitBytes > 0 {
		replayLimit = min(fullLimit, max(minReplayLimitBytes, opts.ReplayLimitBytes))
	}
	ready, notices, done := make(chan struct{}, 1), make(chan protocol.NoticeMessage, 8), make(chan struct{})
	h.serial++
	var initialQueue []outputItem
	if len(h.pending) > 0 {
		initialQueue = make([]outputItem, len(h.pending))
		for i, chunk := range h.pending {
			initialQueue[i] = outputItem{kind: protocol.Output, data: chunk, replay: true}
		}
	}
	alt := h.altScreen != nil && h.altScreen()
	s := &Subscription{
		OutputReady: ready, Notices: notices, Done: done,
		hub: h, ready: ready, notices: notices, done: done,
		queue: initialQueue, queuedBytes: h.pendingSize,
		resyncEnabled:   opts.Snapshot,
		burstCapEnabled: opts.BurstLimitBytes > 0,
		preview:         opts.Preview,
		resyncLimit:     resyncLimit,
		fullLimit:       fullLimit,
		replayLimit:     replayLimit,
		Mode:            mode, serial: h.serial, modern: modern, Initial: h.pendingSize > 0,
		AltScreen:  alt,
		Seq:        h.totalSeq,
		DeltaEpoch: h.deltaEpoch,
	}
	if s.Initial && opts.Snapshot && (opts.BurstLimitBytes > 0 || opts.ReplayLimitBytes > 0) && s.queuedBytes > replayLimit && h.attachSnap != nil {
		s.queue = nil
		s.queuedBytes = 0
		s.Initial = false
	}
	if !s.Initial && opts.Snapshot {
		if opts.HasCursor && !alt && opts.DeltaEpoch == h.deltaEpoch {
			var modes []byte
			if h.modesSnap != nil {
				modes = h.modesSnap()
			}
			deltaBudget := max(0, replayLimit-len(modes)-len("\x1b[?2026h")-len("\x1b[?2026l"))
			buildRawDelta := func(delta []byte) []byte {
				if len(delta) == 0 && len(modes) == 0 {
					return nil
				}
				var payload []byte
				payload = append(payload, "\x1b[?2026h"...)
				payload = append(payload, delta...)
				payload = append(payload, modes...)
				payload = append(payload, "\x1b[?2026l"...)
				return payload
			}
			smallBudget := min(deltaBudget, rawDeltaMaxBytes)
			if delta, ok := h.delta.sliceSince(opts.SinceSeq, h.totalSeq, smallBudget); ok {
				s.Delta = true
				if payload := buildRawDelta(delta); len(payload) > 0 {
					s.nextFrameID++
					s.queue = appendQueue(nil, protocol.Output, payload, true, s.nextFrameID)
					s.queuedBytes = len(payload)
				}
			} else if h.deltaSnap != nil {
				if snap, ok := h.deltaSnap(opts.SinceSeq, replayLimit); ok {
					s.Delta = true
					if len(snap) > 0 {
						s.nextFrameID++
						s.queue = appendQueue(nil, protocol.Output, snap, true, s.nextFrameID)
						s.queuedBytes = len(snap)
					}
				}
			}
			if !s.Delta {
				if delta, ok := h.delta.sliceSince(opts.SinceSeq, h.totalSeq, deltaBudget); ok {
					s.Delta = true
					if payload := buildRawDelta(delta); len(payload) > 0 {
						s.nextFrameID++
						s.queue = appendQueue(nil, protocol.Output, payload, true, s.nextFrameID)
						s.queuedBytes = len(payload)
					}
				}
			}
		}
		if !s.Delta {
			if opts.TwoPhase && h.attachTwoPhaseSnap != nil {
				vp, full := h.attachTwoPhaseSnap(replayLimit)
				if len(vp) > 0 && len(full) > 0 {
					// Keep phase 1 (viewport) and phase 2 (history) in
					// distinct frames so phase 1 flushes immediately and phase 2
					// cannot tear mid-frame once started.
					s.nextFrameID++
					vpID := s.nextFrameID
					s.nextFrameID++
					fullID := s.nextFrameID
					s.queue = appendQueue(nil, protocol.Output, vp, true, vpID)
					s.queue = append(s.queue, appendQueue(nil, protocol.Output, full, true, fullID)...)
					s.queuedBytes = len(vp) + len(full)
					s.vpBytes = len(vp)
					s.ViewportBytes = uint64(len(vp))
					s.Snapshot = true
				} else if len(full) > 0 {
					s.nextFrameID++
					s.queue = appendQueue(nil, protocol.Output, full, true, s.nextFrameID)
					s.queuedBytes = len(full)
					s.Snapshot = true
				}
			} else if h.attachSnap != nil {
				if snap := h.attachSnap(replayLimit); len(snap) > 0 {
					s.nextFrameID++
					s.queue = appendQueue(nil, protocol.Output, snap, true, s.nextFrameID)
					s.queuedBytes = len(snap)
					s.Snapshot = true
				}
			}
		}
	}
	s.replayBytes = s.queuedBytes
	s.SnapshotBytes = uint64(s.queuedBytes)
	if s.queuedBytes > 0 {
		s.signalOutput()
	}
	h.pending = nil
	h.pendingSize = 0
	h.capture = false
	if h.members == nil {
		h.members = make(map[*Subscription]struct{})
	}
	h.members[s] = struct{}{}
	if h.owner == nil && mode != protocol.AttachReadOnly {
		h.owner = s
	}
	h.notifyRoles()
	return s, nil
}
func (h *Hub) CanInput(s *Subscription) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	_, ok := h.members[s]
	return ok && s.Mode != protocol.AttachReadOnly
}
func (h *Hub) OwnsSize(s *Subscription) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return s != nil && h.owner == s
}

// PrepareAttachSize validates attachment eligibility and returns the effective
// writer viewport size if a connection joins with size. It must be called with
// broker attachment serialization held before resizing the PTY and attaching.
func (h *Hub) PrepareAttachSize(mode string, size task.Size) (task.Size, bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return task.Size{}, false, ErrClosed
	}
	if !protocol.ValidAttachMode(mode) {
		return task.Size{}, false, errors.New("invalid attachment mode")
	}
	if mode == protocol.AttachExclusive && h.owner != nil {
		return task.Size{}, false, ErrBusy
	}
	if mode == protocol.AttachReadOnly || size.Validate() != nil {
		eff, ok := h.effectiveSizeLocked()
		return eff, ok, nil
	}
	minSize := size
	if mode != protocol.AttachTakeover {
		if existing, ok := h.effectiveSizeLocked(); ok {
			minSize.Rows = min(minSize.Rows, existing.Rows)
			minSize.Cols = min(minSize.Cols, existing.Cols)
		}
	}
	return minSize, true, nil
}

// SetSize records a writable subscriber's viewport size and returns the
// minimum dimensions across all active writers.
func (h *Hub) SetSize(s *Subscription, size task.Size) (task.Size, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if s == nil || s.Mode == protocol.AttachReadOnly || size.Validate() != nil {
		return task.Size{}, false
	}
	if _, ok := h.members[s]; !ok {
		return task.Size{}, false
	}
	s.size = size
	return h.effectiveSizeLocked()
}

// EffectiveSize returns the minimum dimensions across all active writers.
func (h *Hub) EffectiveSize() (task.Size, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.effectiveSizeLocked()
}

func (h *Hub) Writers() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.writersLocked()
}

func (h *Hub) writersLocked() int {
	count := 0
	for m := range h.members {
		if m.Mode != protocol.AttachReadOnly {
			count++
		}
	}
	return count
}

func (h *Hub) effectiveSizeLocked() (task.Size, bool) {
	var minSize task.Size
	found := false
	for m := range h.members {
		if m.Mode == protocol.AttachReadOnly || m.size.Validate() != nil {
			continue
		}
		if !found {
			minSize = m.size
			found = true
			continue
		}
		minSize.Rows = min(minSize.Rows, m.size.Rows)
		minSize.Cols = min(minSize.Cols, m.size.Cols)
	}
	return minSize, found
}
func (h *Hub) RequestRefresh(s *Subscription) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.owner == nil || h.owner == s || !h.owner.modern {
		return false
	}
	h.notice(h.owner, protocol.NoticeMessage{Type: "refresh"})
	return true
}
func (h *Hub) Detach(s *Subscription) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.members[s]; ok {
		if h.onDetach != nil && !s.preview && s.Mode != protocol.AttachReadOnly {
			h.onDetach(h.totalSeq)
		}
		h.disconnect(s, "", "")
		h.notifyRoles()
	}
}

// ExpandHistory enqueues a full-history snapshot (up to limitBytes or the
// subscriber's configured full limit) as ordered protocol.Expand frames at the
// current stream position without disturbing live sequence tracking or other
// subscribers.
func (h *Hub) ExpandHistory(s *Subscription, limitBytes int) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed || h.resyncSnap == nil {
		return false
	}
	if _, ok := h.members[s]; !ok {
		return false
	}
	limit := s.fullLimit
	if limitBytes > 0 {
		limit = min(outputQueueBytes, max(minReplayLimitBytes, limitBytes))
	}
	snap := h.resyncSnap(limit)
	if len(snap) == 0 {
		return false
	}
	s.outputMu.Lock()
	if s.needsResync || s.coalescing || s.vpBytes > 0 {
		s.outputMu.Unlock()
		return false
	}
	for _, item := range s.queue {
		if item.kind == protocol.Expand {
			s.outputMu.Unlock()
			return false
		}
	}
	maxQueued := max(outputQueueBytes, s.fullLimit)
	if len(snap) > maxQueued-s.queuedBytes {
		s.outputMu.Unlock()
		return false
	}
	s.nextFrameID++
	s.queue = appendQueue(s.queue, protocol.Expand, snap, true, s.nextFrameID)
	s.queuedBytes += len(snap)
	s.replayBytes += len(snap)
	s.signalOutput()
	s.outputMu.Unlock()
	return true
}

// NotifySize sends the existing role notice with the broker's current size.
// Older clients ignore the additional size field.
func (h *Hub) NotifySize() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.notifyRoles()
}

// Output stays opaque. A slow subscriber alone is disconnected; other clients
// receive the complete byte stream, never a stream with missing chunks.
func (h *Hub) Publish(p []byte) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed || len(p) == 0 {
		return
	}
	h.totalSeq += uint64(len(p))
	h.delta.write(p)
	if h.onPublish != nil {
		h.onPublish(p)
	}
	if h.altScreen != nil && h.altScreen() {
		h.deltaEpoch++
	}
	if len(h.members) == 0 && h.capture {
		if len(p) > outputQueueBytes-h.pendingSize {
			h.pending = nil
			h.pendingSize = 0
			h.capture = false
			return
		}
		h.pending = appendOutput(h.pending, p)
		h.pendingSize += len(p)
		return
	}
	canResync := h.resyncSnap != nil
	changed := false
	for s := range h.members {
		if !s.enqueue(p, canResync) {
			h.disconnect(s, "slow_client", "output queue overflow")
			changed = true
		}
	}
	if changed {
		h.notifyRoles()
	}
}
func (h *Hub) Close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.closed = true
	for s := range h.members {
		h.disconnect(s, "", "")
	}
}
func (h *Hub) disconnect(s *Subscription, code, message string) {
	delete(h.members, s)
	s.outputMu.Lock()
	s.stopCoalesceLocked(h.closed)
	s.outputMu.Unlock()
	s.reason = protocol.ErrorMessage{Code: code, Message: message}
	close(s.done)
	if h.owner == s {
		h.owner = nil
		for next := range h.members {
			if next.Mode != protocol.AttachReadOnly && (h.owner == nil || next.serial < h.owner.serial) {
				h.owner = next
			}
		}
	}
}
func (h *Hub) notifyRoles() {
	h.notifyRolesExcept(nil)
}

func (h *Hub) notifyRolesExcept(skip *Subscription) {
	writers := h.writersLocked()
	for s := range h.members {
		if s == skip || !s.modern {
			continue
		}
		notice := protocol.NoticeMessage{Type: "role", SizeOwner: h.owner == s, Writers: writers}
		s.outputMu.Lock()
		pendingResync := s.hasPendingResyncLocked()
		s.outputMu.Unlock()
		if !pendingResync {
			notice.DeltaEpoch = h.deltaEpoch
		}
		h.notice(s, notice)
	}
}

// Roles are snapshots, unlike output bytes. Coalesce superseded notices during
// bursts of joins/resizes instead of evicting a healthy controller. Retain one
// refresh request so a native viewer still receives a complete redraw.
func (h *Hub) notice(s *Subscription, notice protocol.NoticeMessage) {
	select {
	case s.notices <- notice:
		return
	default:
	}
	refresh := notice.Type == "refresh"
	for {
		select {
		case previous := <-s.notices:
			refresh = refresh || previous.Type == "refresh"
		default:
			role := protocol.NoticeMessage{Type: "role", SizeOwner: h.owner == s, Writers: h.writersLocked()}
			s.outputMu.Lock()
			pendingResync := s.hasPendingResyncLocked()
			s.outputMu.Unlock()
			if !pendingResync {
				role.DeltaEpoch = h.deltaEpoch
			}
			s.notices <- role
			if refresh {
				s.notices <- protocol.NoticeMessage{Type: "refresh"}
			}
			return
		}
	}
}
