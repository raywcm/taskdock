// Package protocol defines v1 framing. It never interprets ANSI or terminal input bytes.
package protocol

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/raywcm/taskdock/internal/task"
)

const (
	Version           = 1
	MaxPayload        = 64 * 1024
	MaxControlPayload = 8 * 1024
)

type Kind byte

const (
	Hello Kind = iota + 1
	Welcome
	Input
	Output
	Resize
	Detach
	Exit
	Error
	Ping
	Pong
	Stop
	Notice
	GuardedInput
	Expand
	Preview
)

type Frame struct {
	Kind    Kind
	Payload []byte
}

var ErrInvalidFrame = errors.New("invalid protocol frame")

// Header: "MT" (2) | version (1) | kind (1) | payload length, big endian (4).
// Validate length before allocating, including when reading from an untrusted socket.
func Read(r io.Reader) (Frame, error) {
	var h [8]byte
	if _, err := io.ReadFull(r, h[:]); err != nil {
		if errors.Is(err, io.ErrUnexpectedEOF) {
			return Frame{}, fmt.Errorf("%w: truncated frame header", ErrInvalidFrame)
		}
		return Frame{}, err
	}
	if h[0] != 'M' || h[1] != 'T' || h[2] != Version {
		return Frame{}, fmt.Errorf("%w: unsupported protocol header", ErrInvalidFrame)
	}
	kind, size := Kind(h[3]), binary.BigEndian.Uint32(h[4:])
	if err := validate(kind, uint64(size)); err != nil {
		return Frame{}, err
	}
	f := Frame{Kind: kind, Payload: make([]byte, int(size))}
	if _, err := io.ReadFull(r, f.Payload); err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return Frame{}, fmt.Errorf("%w: truncated frame payload", ErrInvalidFrame)
		}
		return Frame{}, err
	}
	return f, nil
}

// Encoder serializes output and lifecycle frames onto one connection. After any
// write error, the caller must close the connection; a partial frame cannot be retried.
type Encoder struct {
	mu sync.Mutex
	w  io.Writer
}

func NewEncoder(w io.Writer) *Encoder { return &Encoder{w: w} }

func (e *Encoder) Write(f Frame) error {
	if err := validate(f.Kind, uint64(len(f.Payload))); err != nil {
		return err
	}
	var h [8]byte
	h[0], h[1], h[2], h[3] = 'M', 'T', Version, byte(f.Kind)
	binary.BigEndian.PutUint32(h[4:], uint32(len(f.Payload)))
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := writeAll(e.w, h[:]); err != nil {
		return err
	}
	return writeAll(e.w, f.Payload)
}

func validate(kind Kind, size uint64) error {
	if kind < Hello || kind > Preview {
		return fmt.Errorf("%w: unknown frame kind: %d", ErrInvalidFrame, kind)
	}
	limit := uint64(MaxControlPayload)
	if kind == Input || kind == Output || kind == GuardedInput || kind == Expand || kind == Preview {
		limit = MaxPayload
	}
	if size > limit {
		return fmt.Errorf("%w: frame exceeds payload limit %d", ErrInvalidFrame, limit)
	}
	return nil
}

func writeAll(w io.Writer, p []byte) error {
	for len(p) > 0 {
		n, err := w.Write(p)
		if n < 0 || n > len(p) {
			return io.ErrShortWrite
		}
		p = p[n:]
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
	}
	return nil
}

// Control payloads are UTF-8 JSON. Input and Output payloads are opaque bytes.
type HelloMessage struct {
	Preview          bool       `json:"preview,omitempty"`
	Snapshot         bool       `json:"snapshot,omitempty"`
	TwoPhaseSnapshot bool       `json:"two_phase_snapshot,omitempty"`
	HasCursor        bool       `json:"has_cursor,omitempty"`
	SinceSeq         uint64     `json:"since_seq,omitempty"`
	DeltaEpoch       uint64     `json:"delta_epoch,omitempty"`
	BurstLimitBytes  int        `json:"burst_limit_bytes,omitempty"`
	ReplayLimitBytes int        `json:"replay_limit_bytes,omitempty"`
	TaskID           task.ID    `json:"task_id"`
	InstanceID       task.ID    `json:"instance_id"`
	Mode             string     `json:"mode"` // "attach" or "control"
	Recover          bool       `json:"recover,omitempty"`
	Size             *task.Size `json:"size,omitempty"`
	AttachMode       string     `json:"attach_mode,omitempty"`
	Capabilities     []string   `json:"capabilities,omitempty"`
}

type WelcomeMessage struct {
	TaskID        task.ID    `json:"task_id"`
	InstanceID    task.ID    `json:"instance_id"`
	Replay        string     `json:"replay"` // "none", "initial", "snapshot", or "delta"
	AttachMode    string     `json:"attach_mode,omitempty"`
	SizeOwner     bool       `json:"size_owner,omitempty"`
	Writers       int        `json:"writers,omitempty"`
	AltScreen     bool       `json:"alt_screen,omitempty"`
	Seq           uint64     `json:"seq,omitempty"`
	DeltaEpoch    uint64     `json:"delta_epoch,omitempty"`
	SnapshotBytes uint64     `json:"snapshot_bytes,omitempty"`
	ViewportBytes uint64     `json:"viewport_bytes,omitempty"`
	Size          *task.Size `json:"size,omitempty"`
	Capabilities  []string   `json:"capabilities,omitempty"`
}

const (
	AttachModesCapability     = "attach-modes-v1"
	OutputByteQueueCapability = "output-byte-queue-v1"
	GuardedInputCapability    = "guarded-input-v1"
	AutoPIDInputCapability    = "auto-pid-input-v1"
	IdleInputCapability       = "idle-input-v1"
	SnapshotCapability        = "snapshot-v1"
	AltScreenStateCapability  = "alt-screen-state-v1"
	DeltaReplayCapability     = "delta-replay-v1"
	ExpandHistoryCapability   = "expand-history-v1"
	PreviewStreamCapability   = "preview-stream-v1"
	AttachExclusive           = "exclusive"
	AttachTakeover            = "takeover"
	AttachReadOnly            = "readonly"
	AttachShared              = "shared"
)

func ValidAttachMode(mode string) bool {
	return mode == AttachExclusive || mode == AttachTakeover || mode == AttachReadOnly || mode == AttachShared
}

type NoticeMessage struct {
	Type          string     `json:"type"` // "role" or "refresh"
	SizeOwner     bool       `json:"size_owner,omitempty"`
	Writers       int        `json:"writers,omitempty"`
	Size          *task.Size `json:"size,omitempty"`
	DeltaEpoch    uint64     `json:"delta_epoch,omitempty"`
	Resync        bool       `json:"resync,omitempty"`
	Seq           uint64     `json:"seq,omitempty"`
	SnapshotBytes uint64     `json:"snapshot_bytes,omitempty"`
}

type ErrorMessage struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type ExitMessage struct {
	Code   int    `json:"code"`
	Signal string `json:"signal,omitempty"`
}

type GuardedInputMessage struct {
	PID  int    `json:"pid"`
	Data []byte `json:"data"`
	Idle bool   `json:"idle,omitempty"`
}

type ExpandMessage struct {
	LimitBytes int `json:"limit_bytes,omitempty"`
}

type PreviewMessage struct {
	Lines     []string   `json:"lines"`
	AltScreen bool       `json:"alt_screen,omitempty"`
	Cols      int        `json:"cols,omitempty"`
	Rows      int        `json:"rows,omitempty"`
	CursorX   int        `json:"cursor_x,omitempty"`
	CursorY   int        `json:"cursor_y,omitempty"`
	HasCursor bool       `json:"has_cursor,omitempty"`
	UpdatedAt *time.Time `json:"updated_at,omitempty"`
}
