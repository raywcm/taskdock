// Package ipc implements local authenticated control and attachment connections.
package ipc

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/raywcm/taskdock/internal/protocol"
	"github.com/raywcm/taskdock/internal/task"
)

const (
	Timeout      = 2 * time.Second
	writeTimeout = 10 * time.Second
)

type RemoteError struct{ Code, Message string }

func (e *RemoteError) Error() string {
	code := strings.TrimSpace(e.Code)
	msg := strings.TrimSpace(e.Message)
	switch {
	case code != "" && msg != "":
		return code + ": " + msg
	case code != "":
		return code
	case msg != "":
		return msg
	default:
		return "broker returned an empty error"
	}
}
func (e *RemoteError) ErrorCode() string { return strings.TrimSpace(e.Code) }

func PrivateDir(dir string) error {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	return checkPrivateDir(dir)
}

func checkPrivateDir(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.IsDir() || info.Mode().Perm()&0077 != 0 || int(stat.Uid) != os.Getuid() {
		return fmt.Errorf("unsafe private directory: %s", dir)
	}
	return nil
}

type SocketDirError struct {
	Dir string
	Err error
}

func (e *SocketDirError) Error() string {
	return fmt.Sprintf("socket directory %s must be 0700 and owned by uid %d: %v", e.Dir, os.Getuid(), e.Err)
}
func (e *SocketDirError) ErrorCode() string { return "permission_denied" }
func (e *SocketDirError) Unwrap() error     { return e.Err }

type socketCandidate struct {
	base        string
	parent      string
	privateBase bool
}

func socketCandidates(state string) ([]socketCandidate, error) {
	var out []socketCandidate
	seen := make(map[string]bool)
	add := func(c socketCandidate) {
		if c.parent != "" && !seen[c.parent] {
			seen[c.parent] = true
			out = append(out, c)
		}
	}
	if xdg := os.Getenv("XDG_RUNTIME_DIR"); xdg != "" {
		if !filepath.IsAbs(xdg) {
			return nil, errors.New("XDG_RUNTIME_DIR must be absolute")
		}
		add(socketCandidate{base: xdg, parent: filepath.Join(xdg, "tdock"), privateBase: true})
	}
	if tmp := os.Getenv("TMPDIR"); tmp != "" && filepath.IsAbs(tmp) {
		add(socketCandidate{base: tmp, parent: filepath.Join(tmp, "tdock"), privateBase: true})
	}
	add(socketCandidate{base: state, parent: filepath.Join(state, "run", "tdock"), privateBase: true})
	add(socketCandidate{base: "/tmp", parent: fmt.Sprintf("/tmp/tdock-%d", os.Getuid())})
	return out, nil
}

func socketName(parent, state string, id task.ID) (string, error) {
	hash := sha256.Sum256([]byte(filepath.Clean(state)))
	dir := filepath.Join(parent, fmt.Sprintf("%x", hash[:6]))
	name := filepath.Join(dir, string(id)+".sock")
	if len(name) > 100 {
		return "", errors.New("Unix socket path exceeds portable 100-byte limit; shorten XDG_RUNTIME_DIR or TMPDIR")
	}
	return name, nil
}

func SocketPath(state string, id task.ID) (string, error) {
	if err := id.Validate(); err != nil {
		return "", err
	}
	candidates, err := socketCandidates(state)
	if err != nil {
		return "", err
	}
	// Prefer an existing live socket in any candidate directory.
	for _, c := range candidates {
		name, err := socketName(c.parent, state, id)
		if err != nil {
			continue
		}
		if c.privateBase {
			if err := checkPrivateDir(c.base); err != nil {
				continue
			}
		}
		if err := checkPrivateDir(c.parent); err != nil {
			continue
		}
		if _, err := os.Lstat(name); err == nil {
			return name, nil
		}
	}
	// Only look in existing private legacy directories. Never create the old
	// namespace for a fresh installation, and never follow a legacy symlink.
	legacy, err := socketPath(state, id, "mtask", false)
	if err == nil {
		if info, err := os.Lstat(legacy); err == nil {
			stat, ok := info.Sys().(*syscall.Stat_t)
			if !ok || info.Mode()&os.ModeSocket == 0 || info.Mode().Perm()&0077 != 0 || int(stat.Uid) != os.Getuid() {
				return "", errors.New("unsafe legacy socket")
			}
			return legacy, nil
		}
	}
	var lastErr error
	var lastDir string
	for _, c := range candidates {
		name, err := socketName(c.parent, state, id)
		if err != nil {
			if lastErr == nil {
				lastErr = err
				lastDir = c.parent
			}
			continue
		}
		dir := filepath.Dir(name)
		if c.privateBase {
			if err := PrivateDir(c.base); err != nil {
				if lastErr == nil {
					lastErr = err
					lastDir = c.parent
				}
				fmt.Fprintf(os.Stderr, "TaskDock: socket directory %s unusable (%v); trying fallback\n", c.parent, err)
				continue
			}
		}
		if err := PrivateDir(c.parent); err != nil {
			if lastErr == nil {
				lastErr = err
				lastDir = c.parent
			}
			fmt.Fprintf(os.Stderr, "TaskDock: socket directory %s unusable (%v); trying fallback\n", c.parent, err)
			continue
		}
		if err := PrivateDir(dir); err != nil {
			if lastErr == nil {
				lastErr = err
				lastDir = c.parent
			}
			fmt.Fprintf(os.Stderr, "TaskDock: socket directory %s unusable (%v); trying fallback\n", c.parent, err)
			continue
		}
		return name, nil
	}
	if lastDir == "" && len(candidates) > 0 {
		lastDir = candidates[0].parent
	}
	if lastErr == nil {
		lastErr = errors.New("no usable socket directory")
	}
	return "", &SocketDirError{Dir: lastDir, Err: lastErr}
}

func socketPath(state string, id task.ID, namespace string, create bool) (string, error) {
	if err := id.Validate(); err != nil {
		return "", err
	}
	private := checkPrivateDir
	if create {
		private = PrivateDir
	}
	parent := os.Getenv("XDG_RUNTIME_DIR")
	if parent != "" {
		if !filepath.IsAbs(parent) {
			return "", errors.New("XDG_RUNTIME_DIR must be absolute")
		}
		if err := private(parent); err != nil {
			return "", err
		}
		parent = filepath.Join(parent, namespace)
	} else {
		parent = fmt.Sprintf("/tmp/%s-%d", namespace, os.Getuid())
	}
	if err := private(parent); err != nil {
		return "", err
	}
	hash := sha256.Sum256([]byte(filepath.Clean(state)))
	dir := filepath.Join(parent, fmt.Sprintf("%x", hash[:6]))
	if err := private(dir); err != nil {
		return "", err
	}
	name := filepath.Join(dir, string(id)+".sock")
	if len(name) > 100 {
		return "", errors.New("Unix socket path exceeds portable 100-byte limit; shorten XDG_RUNTIME_DIR")
	}
	return name, nil
}

func Authenticate(conn *net.UnixConn) error {
	raw, err := conn.SyscallConn()
	if err != nil {
		return err
	}
	var uid uint32
	var peerErr error
	err = raw.Control(func(fd uintptr) { uid, peerErr = peerUID(int(fd)) })
	if err != nil {
		return err
	}
	if peerErr != nil {
		return peerErr
	}
	if int(uid) != os.Getuid() {
		return errors.New("Unix peer belongs to another user")
	}
	return nil
}

func JSON(kind protocol.Kind, value any) protocol.Frame {
	b, _ := json.Marshal(value)
	return protocol.Frame{Kind: kind, Payload: b}
}
func Decode(data []byte, value any) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return errors.New("expected non-null JSON value")
	}
	d := json.NewDecoder(bytes.NewReader(trimmed))
	if err := d.Decode(value); err != nil {
		return err
	}
	var extra any
	if err := d.Decode(&extra); !errors.Is(err, io.EOF) {
		return errors.New("expected one JSON value")
	}
	return nil
}

type Session struct {
	Conn    *net.UnixConn
	Encoder *protocol.Encoder
	Welcome protocol.WelcomeMessage
	sendMu  sync.Mutex
}

func (s *Session) Send(frame protocol.Frame) error {
	return s.SendWithTimeout(frame, writeTimeout)
}

func (s *Session) SendWithTimeout(frame protocol.Frame, d time.Duration) error {
	return s.sendWithTimeout(frame, d)
}

// SendStream writes an ongoing output or preview frame without a short deadline
// so paused/XOFF/mobile SSH clients are absorbed by broker resync rather than
// disconnected after 10s. Connection close or shutdown still interrupts writes.
func (s *Session) SendStream(frame protocol.Frame) error {
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	_ = s.Conn.SetWriteDeadline(time.Time{})
	return s.Encoder.Write(frame)
}

func (s *Session) sendWithTimeout(frame protocol.Frame, d time.Duration) error {
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	_ = s.Conn.SetWriteDeadline(time.Now().Add(d))
	return s.Encoder.Write(frame)
}
func (s *Session) Close() error { return s.Conn.Close() }

func Connect(ctx context.Context, state string, r task.Runtime, mode string, size *task.Size) (*Session, error) {
	return connect(ctx, state, r, mode, size, "")
}

// ConnectPreview opens a lightweight, read-only shadow preview stream that
// never changes PTY size or acquires a writer lease.
func ConnectPreview(ctx context.Context, state string, r task.Runtime, rows int) (*Session, error) {
	var size *task.Size
	if rows > 0 {
		size = &task.Size{Rows: uint16(min(65535, rows)), Cols: 80}
	}
	return connectWithOptions(ctx, state, r, "preview", size, "", false, AttachRequest{})
}

type ResumeCursor struct {
	Seq   uint64
	Epoch uint64
}

type AttachRequest struct {
	Resume           *ResumeCursor
	BurstLimitBytes  int
	ReplayLimitBytes int
	TwoPhaseSnapshot bool
	Preview          bool
}

// ConnectAttachment probes capabilities before requesting a non-default mode.
// Older v1 brokers ignore unknown JSON fields; sending readonly blindly would
// therefore accidentally grant input control, and takeover could be ignored.
func ConnectAttachment(ctx context.Context, state string, r task.Runtime, size *task.Size, mode string) (*Session, error) {
	return connectAttachment(ctx, state, r, size, mode, true, AttachRequest{})
}

// ConnectAttachmentWithOptions attaches with an optional incremental main-screen
// cursor and per-client burst resync limit.
func ConnectAttachmentWithOptions(ctx context.Context, state string, r task.Runtime, size *task.Size, mode string, req AttachRequest) (*Session, error) {
	return connectAttachment(ctx, state, r, size, mode, true, req)
}

func connectAttachment(ctx context.Context, state string, r task.Runtime, size *task.Size, mode string, snapshot bool, req AttachRequest) (*Session, error) {
	automatic := mode == ""
	if !automatic && !protocol.ValidAttachMode(mode) {
		return nil, errors.New("invalid attachment mode")
	}
	if mode != protocol.AttachExclusive {
		probe, err := Connect(ctx, state, r, "control", nil)
		if err != nil {
			return nil, err
		}
		supported := slices.Contains(probe.Welcome.Capabilities, protocol.AttachModesCapability)
		_ = probe.Close()
		if automatic {
			mode = protocol.AttachExclusive
			if supported {
				mode = protocol.AttachShared
			}
		} else if !supported {
			return nil, &RemoteError{Code: "unsupported_attach_mode", Message: "this broker predates connection modes; existing tasks keep running, new tasks support the new modes"}
		}
	}
	s, err := connectWithOptions(ctx, state, r, "attach", size, mode, snapshot, req)
	if err != nil {
		return nil, err
	}
	if mode != protocol.AttachExclusive && (s.Welcome.AttachMode != mode || !slices.Contains(s.Welcome.Capabilities, protocol.AttachModesCapability)) {
		_ = s.Close()
		return nil, errors.New("broker did not acknowledge attachment mode")
	}
	return s, nil
}

func connect(ctx context.Context, state string, r task.Runtime, mode string, size *task.Size, attachMode string, snapshot ...bool) (*Session, error) {
	return connectWithOptions(ctx, state, r, mode, size, attachMode, len(snapshot) > 0 && snapshot[0], AttachRequest{})
}

func connectWithOptions(ctx context.Context, state string, r task.Runtime, mode string, size *task.Size, attachMode string, snapshot bool, req AttachRequest) (*Session, error) {
	name, err := SocketPath(state, r.TaskID)
	if err != nil {
		return nil, err
	}
	conn, err := (&net.Dialer{Timeout: Timeout}).DialContext(ctx, "unix", name)
	if err != nil {
		return nil, err
	}
	u := conn.(*net.UnixConn)
	if req.BurstLimitBytes > 0 {
		_ = u.SetReadBuffer(64 * 1024)
	}
	fail := func(err error) (*Session, error) { u.Close(); return nil, err }
	cancel := context.AfterFunc(ctx, func() { u.Close() })
	defer cancel()
	if err := Authenticate(u); err != nil {
		return fail(err)
	}
	_ = u.SetDeadline(time.Now().Add(Timeout))
	s := &Session{Conn: u, Encoder: protocol.NewEncoder(u)}
	hello := protocol.HelloMessage{TaskID: r.TaskID, InstanceID: r.InstanceID, Mode: mode, Size: size}
	hello.Snapshot = snapshot
	hello.TwoPhaseSnapshot = req.TwoPhaseSnapshot
	hello.Preview = req.Preview
	hello.BurstLimitBytes = req.BurstLimitBytes
	hello.ReplayLimitBytes = req.ReplayLimitBytes
	if req.Resume != nil {
		hello.HasCursor = true
		hello.SinceSeq = req.Resume.Seq
		hello.DeltaEpoch = req.Resume.Epoch
	}
	if mode == "attach" && attachMode != "" {
		hello.AttachMode = attachMode
		hello.Capabilities = []string{protocol.AttachModesCapability, protocol.SnapshotCapability, protocol.DeltaReplayCapability}
	}
	if err := s.sendWithTimeout(JSON(protocol.Hello, hello), Timeout); err != nil {
		return fail(err)
	}
	frame, err := protocol.Read(u)
	if err != nil {
		return fail(err)
	}
	if frame.Kind == protocol.Error {
		return fail(FrameError(frame))
	}
	if frame.Kind != protocol.Welcome {
		return fail(errors.New("expected broker welcome"))
	}
	var welcome protocol.WelcomeMessage
	if err := Decode(frame.Payload, &welcome); err != nil {
		return fail(err)
	}
	if welcome.TaskID != r.TaskID || welcome.InstanceID != r.InstanceID {
		return fail(errors.New("broker identity mismatch"))
	}
	s.Welcome = welcome
	_ = u.SetDeadline(time.Time{})
	if !cancel() && ctx.Err() != nil {
		return fail(ctx.Err())
	}
	return s, nil
}
func FrameError(frame protocol.Frame) error {
	var message protocol.ErrorMessage
	if err := Decode(frame.Payload, &message); err != nil {
		return fmt.Errorf("broker returned malformed error frame: %w", err)
	}
	code := strings.TrimSpace(message.Code)
	msg := strings.TrimSpace(message.Message)
	if code == "" && msg == "" {
		return errors.New("broker returned an empty error frame")
	}
	if code == "" {
		return fmt.Errorf("broker error (missing code): %s", msg)
	}
	if msg == "" {
		return &RemoteError{Code: code, Message: "broker error"}
	}
	return &RemoteError{Code: code, Message: msg}
}

// RecoverRuntime asks a live broker for its current runtime using only the
// task ID, which is useful when runtime.json is unreadable on disk.
func RecoverRuntime(ctx context.Context, state string, id task.ID) (task.Runtime, error) {
	name, err := SocketPath(state, id)
	if err != nil {
		return task.Runtime{}, err
	}
	conn, err := (&net.Dialer{Timeout: Timeout}).DialContext(ctx, "unix", name)
	if err != nil {
		return task.Runtime{}, err
	}
	u := conn.(*net.UnixConn)
	fail := func(err error) (task.Runtime, error) {
		u.Close()
		return task.Runtime{}, err
	}
	cancel := context.AfterFunc(ctx, func() { u.Close() })
	defer cancel()
	if err := Authenticate(u); err != nil {
		return fail(err)
	}
	_ = u.SetDeadline(time.Now().Add(Timeout))
	s := &Session{Conn: u, Encoder: protocol.NewEncoder(u)}
	hello := protocol.HelloMessage{TaskID: id, Mode: "control", Recover: true}
	if err := s.sendWithTimeout(JSON(protocol.Hello, hello), Timeout); err != nil {
		return fail(err)
	}
	frame, err := protocol.Read(u)
	if err != nil {
		return fail(err)
	}
	if frame.Kind == protocol.Error {
		return fail(FrameError(frame))
	}
	if frame.Kind != protocol.Welcome {
		return fail(errors.New("expected broker welcome"))
	}
	var welcome protocol.WelcomeMessage
	if err := Decode(frame.Payload, &welcome); err != nil {
		return fail(err)
	}
	if welcome.TaskID != id || welcome.InstanceID.Validate() != nil {
		return fail(errors.New("broker identity mismatch"))
	}
	_ = u.SetDeadline(time.Now().Add(Timeout))
	if err := s.Send(protocol.Frame{Kind: protocol.Ping}); err != nil {
		return fail(err)
	}
	pong, err := protocol.Read(u)
	if err != nil {
		return fail(err)
	}
	if pong.Kind == protocol.Error {
		return fail(FrameError(pong))
	}
	if pong.Kind != protocol.Pong {
		return fail(errors.New("expected broker state"))
	}
	var result task.Runtime
	if err := Decode(pong.Payload, &result); err != nil {
		return fail(err)
	}
	if err := result.Validate(); err != nil || result.TaskID != id {
		return fail(errors.New("invalid broker state identity"))
	}
	return result, nil
}

func Query(ctx context.Context, state string, r task.Runtime, stop bool) (task.Runtime, []string, error) {
	s, err := Connect(ctx, state, r, "control", nil)
	if err != nil {
		return task.Runtime{}, nil, err
	}
	defer s.Close()
	cancel := context.AfterFunc(ctx, func() { s.Close() })
	defer cancel()
	kind := protocol.Ping
	if stop {
		kind = protocol.Stop
	}
	if err := s.Send(protocol.Frame{Kind: kind}); err != nil {
		return task.Runtime{}, nil, err
	}
	_ = s.Conn.SetReadDeadline(time.Now().Add(Timeout))
	f, err := protocol.Read(s.Conn)
	if err != nil {
		return task.Runtime{}, nil, err
	}
	if f.Kind == protocol.Error {
		return task.Runtime{}, nil, FrameError(f)
	}
	if f.Kind != protocol.Pong {
		return task.Runtime{}, nil, errors.New("expected broker state")
	}
	var result task.Runtime
	if err := Decode(f.Payload, &result); err != nil {
		return result, nil, err
	}
	if err := result.Validate(); err != nil {
		return result, nil, err
	}
	if result.TaskID != r.TaskID || result.InstanceID != r.InstanceID {
		return result, nil, errors.New("invalid broker state identity")
	}
	capabilities := append([]string{}, s.Welcome.Capabilities...)
	return result, capabilities, nil
}
