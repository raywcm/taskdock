// Package broker owns task lifetime and client attachment policy, independently of UI lifetime.
package broker

import (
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
	minResyncLimitBytes = 64 * 1024
	defaultReplayBytes  = 512 * 1024
	deltaRingBytes      = outputQueueBytes
	burstCoalesceSettle = 100 * time.Millisecond
	burstCoalesceMax    = 350 * time.Millisecond
)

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
	queue         [][]byte
	queuedBytes   int
	replayBytes   int
	needsResync   bool
	resyncPending atomic.Bool
	resyncEnabled bool
	resyncLimit   int
	replayLimit   int
	burstBytes    int
	burstLastAt   time.Time
	coalescing    bool
	coalesceStart time.Time
	coalesceTimer *time.Timer
	notices       chan protocol.NoticeMessage
	size          task.Size
	done          chan struct{}
	reason        protocol.ErrorMessage // Published before Done closes.
	Mode          string
	Initial       bool
	Snapshot      bool
	Delta         bool
	Seq           uint64
	DeltaEpoch    uint64
	SnapshotBytes uint64
	serial        uint64
	modern        bool
}

func (s *Subscription) Reason() protocol.ErrorMessage { <-s.Done; return s.reason }

func (s *Subscription) signalOutput() {
	select {
	case s.ready <- struct{}{}:
	default:
	}
}

// TakeOutput drains the next chunk, if available. Taking ownership of the
// entire chunk lets the producer continue appending without sharing its bytes.
func (s *Subscription) TakeOutput() []byte {
	if s.hub != nil && s.resyncPending.Load() {
		s.hub.mu.Lock()
		s.outputMu.Lock()
		if s.needsResync {
			s.needsResync = false
			s.resyncPending.Store(false)
			s.hub.deltaEpoch++
			s.queue = nil
			s.queuedBytes = 0
			s.replayBytes = 0
			if s.hub.resyncSnap != nil {
				if snap := s.hub.resyncSnap(s.replayLimit); len(snap) > 0 {
					s.queue = appendOutput(s.queue, snap)
					s.queuedBytes = len(snap)
					s.replayBytes = len(snap)
				}
			}
		}
		data := s.popLocked()
		s.outputMu.Unlock()
		s.hub.mu.Unlock()
		return data
	}
	s.outputMu.Lock()
	defer s.outputMu.Unlock()
	return s.popLocked()
}

func (s *Subscription) popLocked() []byte {
	if len(s.queue) == 0 {
		return nil
	}
	data := s.queue[0]
	s.queue[0] = nil
	s.queuedBytes -= len(data)
	if s.replayBytes > 0 {
		s.replayBytes = max(0, s.replayBytes-len(data))
	}
	if len(s.queue) == 1 {
		s.queue = s.queue[:0]
	} else {
		s.queue = s.queue[1:]
		s.signalOutput()
	}
	return data
}

func (s *Subscription) stopCoalesceLocked(flushResync bool) {
	if s.coalesceTimer != nil {
		s.coalesceTimer.Stop()
		s.coalesceTimer = nil
	}
	if s.coalescing {
		s.coalescing = false
		s.burstBytes = 0
		if flushResync {
			s.needsResync = true
			s.resyncPending.Store(true)
			s.signalOutput()
		}
	}
}

func (s *Subscription) armCoalesceLocked(d time.Duration) {
	if s.coalesceTimer != nil {
		s.coalesceTimer.Reset(d)
		return
	}
	s.coalesceTimer = time.AfterFunc(d, s.finishCoalesce)
}

func (s *Subscription) finishCoalesce() {
	s.outputMu.Lock()
	if !s.coalescing {
		s.outputMu.Unlock()
		return
	}
	s.coalescing = false
	s.coalesceTimer = nil
	s.burstBytes = 0
	s.needsResync = true
	s.resyncPending.Store(true)
	s.signalOutput()
	s.outputMu.Unlock()
}

func (s *Subscription) enqueue(data []byte, canResync bool) bool {
	s.outputMu.Lock()
	defer s.outputMu.Unlock()
	if s.needsResync {
		return true
	}
	limit := outputQueueBytes
	if canResync && s.resyncEnabled && s.resyncLimit > 0 {
		limit = s.resyncLimit
	}
	liveQueued := s.queuedBytes - s.replayBytes
	hardCap := max(outputQueueBytes, limit+s.replayBytes)
	if len(data) > limit-liveQueued || len(data) > hardCap-s.queuedBytes {
		if canResync && s.resyncEnabled {
			s.stopCoalesceLocked(false)
			s.queue = nil
			s.queuedBytes = 0
			s.replayBytes = 0
			s.burstBytes = 0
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
	// full-history resize redraws) into one clean shadow resync snapshot.
	if canResync && s.resyncEnabled && s.resyncLimit > 0 && s.resyncLimit < outputQueueBytes {
		now := time.Now()
		if !s.burstLastAt.IsZero() {
			if elapsed := now.Sub(s.burstLastAt); elapsed > 0 {
				drainPerSec := max(64*1024, s.resyncLimit/4)
				drained := int(int64(drainPerSec) * int64(elapsed) / int64(time.Second))
				s.burstBytes = max(0, s.burstBytes-drained)
			}
		}
		s.burstLastAt = now
		if s.coalescing {
			if remaining := burstCoalesceMax - now.Sub(s.coalesceStart); remaining > 0 {
				s.armCoalesceLocked(min(burstCoalesceSettle, remaining))
			}
			return true
		}
		s.burstBytes += len(data)
		if s.burstBytes > s.resyncLimit {
			s.queue = nil
			s.queuedBytes = 0
			s.replayBytes = 0
			s.coalescing = true
			s.coalesceStart = now
			s.armCoalesceLocked(burstCoalesceSettle)
			return true
		}
	}
	s.queuedBytes += len(data)
	s.queue = appendOutput(s.queue, data)
	s.signalOutput()
	return true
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
	mu          sync.Mutex
	members     map[*Subscription]struct{}
	owner       *Subscription
	serial      uint64
	closed      bool
	capture     bool
	pending     [][]byte
	pendingSize int
	onPublish   func([]byte)
	attachSnap  func(int) []byte
	resyncSnap  func(int) []byte
	altScreen   func() bool
	modesSnap   func() []byte
	totalSeq    uint64
	deltaEpoch  uint64
	delta       deltaRing
}

type AttachOptions struct {
	Snapshot        bool
	HasCursor       bool
	SinceSeq        uint64
	DeltaEpoch      uint64
	BurstLimitBytes int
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
	replayLimit := defaultReplayBytes
	if opts.BurstLimitBytes > 0 {
		resyncLimit = min(outputQueueBytes, max(minResyncLimitBytes, opts.BurstLimitBytes))
		replayLimit = resyncLimit
	}
	ready, notices, done := make(chan struct{}, 1), make(chan protocol.NoticeMessage, 8), make(chan struct{})
	h.serial++
	s := &Subscription{
		OutputReady: ready, Notices: notices, Done: done,
		hub: h, ready: ready, notices: notices, done: done,
		queue: h.pending, queuedBytes: h.pendingSize,
		resyncEnabled: opts.Snapshot,
		resyncLimit:   resyncLimit,
		replayLimit:   replayLimit,
		Mode:          mode, serial: h.serial, modern: modern, Initial: h.pendingSize > 0,
		Seq:        h.totalSeq,
		DeltaEpoch: h.deltaEpoch,
	}
	if s.Initial && opts.Snapshot && opts.BurstLimitBytes > 0 && s.queuedBytes > replayLimit && h.attachSnap != nil {
		s.queue = nil
		s.queuedBytes = 0
		s.Initial = false
	}
	if !s.Initial && opts.Snapshot {
		alt := h.altScreen != nil && h.altScreen()
		if opts.HasCursor && !alt && opts.DeltaEpoch == h.deltaEpoch {
			var modes []byte
			if h.modesSnap != nil {
				modes = h.modesSnap()
			}
			deltaBudget := max(0, replayLimit-len(modes)-len("\x1b[?2026h")-len("\x1b[?2026l"))
			if delta, ok := h.delta.sliceSince(opts.SinceSeq, h.totalSeq, deltaBudget); ok {
				s.Delta = true
				var payload []byte
				if len(delta) > 0 {
					payload = append(payload, "\x1b[?2026h"...)
					payload = append(payload, delta...)
				}
				if len(modes) > 0 {
					payload = append(payload, modes...)
				}
				if len(delta) > 0 {
					payload = append(payload, "\x1b[?2026l"...)
				}
				if len(payload) > 0 {
					s.queue = appendOutput(nil, payload)
					s.queuedBytes = len(payload)
				}
			}
		}
		if !s.Delta && h.attachSnap != nil {
			if snap := h.attachSnap(replayLimit); len(snap) > 0 {
				s.queue = appendOutput(nil, snap)
				s.queuedBytes = len(snap)
				s.Snapshot = true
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
		h.disconnect(s, "", "")
		h.notifyRoles()
	}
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
	writers := h.writersLocked()
	for s := range h.members {
		if s.modern {
			h.notice(s, protocol.NoticeMessage{Type: "role", SizeOwner: h.owner == s, Writers: writers})
		}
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
			s.notices <- protocol.NoticeMessage{Type: "role", SizeOwner: h.owner == s, Writers: h.writersLocked()}
			if refresh {
				s.notices <- protocol.NoticeMessage{Type: "refresh"}
			}
			return
		}
	}
}
