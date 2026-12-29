// Package daemon runs one detached PTY broker per task.
package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/charmbracelet/x/ansi"
	"github.com/raywcm/taskdock/internal/broker"
	"github.com/raywcm/taskdock/internal/ipc"
	"github.com/raywcm/taskdock/internal/protocol"
	"github.com/raywcm/taskdock/internal/ptyprocess"
	"github.com/raywcm/taskdock/internal/resource"
	"github.com/raywcm/taskdock/internal/store"
	"github.com/raywcm/taskdock/internal/task"
)

// stopGrace is how long a task may take to exit after SIGTERM before it is
// killed. Programs that flush state on SIGTERM need more than the previous
// one-second window; TDOCK_STOP_GRACE overrides it (e.g. "30s").
var stopGrace = func() time.Duration {
	if v := os.Getenv("TDOCK_STOP_GRACE"); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			return d
		}
	}
	return task.DefaultStopGrace
}()

type Ready struct {
	Runtime *task.Runtime `json:"runtime,omitempty"`
	Error   string        `json:"error,omitempty"`
}
type server struct {
	store        *store.JSON
	process      broker.Process
	runtime      task.Runtime
	mu           sync.Mutex
	hub          broker.Hub
	stop         chan struct{}
	stopOnce     sync.Once
	finished     chan struct{}
	clients      sync.WaitGroup
	connsMu      sync.Mutex
	conns        map[*net.UnixConn]bool
	slots        chan struct{}
	attachMu     sync.Mutex // Serializes lease changes, draft tracking, and resizing.
	writeMu      sync.Mutex // Serializes blocking PTY writes without stalling attachMu.
	size         task.Size
	shadow       *shadowScreen
	draft        inputDraft
	lastOutputNs atomic.Int64
	alertNs      atomic.Int64
	currentDir   atomic.Value
	windowTitle  atomic.Value
}

func Run(ctx context.Context, state string, id task.ID, ready io.Writer) (result error) {
	announced := false
	announce := func(r Ready) error {
		if announced {
			return nil
		}
		announced = true
		err := json.NewEncoder(ready).Encode(r)
		if c, ok := ready.(io.Closer); ok {
			_ = c.Close()
		}
		return err
	}
	defer func() {
		if !announced {
			message := "broker failed to start"
			if result != nil {
				message = result.Error()
			}
			_ = announce(Ready{Error: message})
		}
	}()
	repository, err := store.Open(state)
	if err != nil {
		return err
	}
	state = repository.Root()
	release, err := repository.BrokerLock(id)
	if err != nil {
		return err
	}
	defer release()
	record, err := repository.Load(ctx, id)
	if err != nil {
		return err
	}
	if record.Runtime != nil {
		return errors.New("task has already been launched; create a new task to restart")
	}
	instance, err := task.NewID()
	if err != nil {
		return err
	}
	s := &server{store: repository, runtime: task.Runtime{SchemaVersion: 1, TaskID: id, InstanceID: instance, State: task.Starting, BrokerPID: os.Getpid(), UpdatedAt: time.Now().UTC(), StopGrace: stopGrace, OOMKills: resource.OOMKillCount()}, stop: make(chan struct{}), finished: make(chan struct{}), conns: make(map[*net.UnixConn]bool), slots: make(chan struct{}, 32)}
	if err := s.save(task.Starting); err != nil {
		return err
	}
	fail := func(err error) error {
		s.mu.Lock()
		s.runtime.Error = err.Error()
		s.mu.Unlock()
		_ = s.save(task.Failed)
		return err
	}
	socket, err := ipc.SocketPath(state, id)
	if err != nil {
		return fail(err)
	}
	// The exclusive per-task lock proves no live broker owns this task socket.
	if info, err := os.Lstat(socket); err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return fail(errors.New("refusing to remove non-socket runtime path"))
		}
		if err := os.Remove(socket); err != nil {
			return fail(err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fail(err)
	}
	oldMask := syscall.Umask(0077)
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	syscall.Umask(oldMask)
	if err != nil {
		return fail(err)
	}
	defer listener.Close()
	if err := os.Chmod(socket, 0600); err != nil {
		return fail(err)
	}
	size := record.Spec.Size
	if size.Validate() != nil {
		size = task.Size{Rows: 24, Cols: 80}
	}
	if _, _, err := shadowGridSize(size); err != nil {
		return fail(err)
	}
	shellInitDir, _ := repository.Path(id, "shell")
	nameFile, _ := repository.Path(id, "name")
	process, err := (ptyprocess.Factory{}).Start(broker.SpawnOptions{Spec: record.Spec, Size: size, Env: os.Environ(), ShellInitDir: shellInitDir, NameFile: nameFile})
	if err != nil {
		return fail(err)
	}
	s.process = process
	s.size = size
	s.shadow = newShadowScreen(size)
	defer s.shadow.Close()
	s.hub.SetShadow(s.shadow.Write, s.shadow.AttachSnapshotLimit, s.shadow.ResyncSnapshotLimit)
	s.hub.SetDeltaHooks(s.shadow.AltScreen, s.shadow.ModesSnapshot)
	s.hub.SetDeltaShadowHooks(s.shadow.DeltaSnapshotLimit, s.shadow.RecordDetach)
	s.hub.SetTwoPhaseSnapshot(s.shadow.AttachTwoPhaseSnapshotLimit)
	if record.Spec.CaptureInitial {
		s.hub.CaptureInitial()
	}
	defer process.Close()
	s.runtime.ChildPID = process.PID()
	started := time.Now().UTC()
	s.runtime.StartedAt = &started
	// Every started child is waited, even if persistence or readiness fails.
	waited := make(chan struct{})
	var exit broker.ExitStatus
	var waitErr error
	go func() { exit, waitErr = process.Wait(); close(waited) }()
	cleanup := func() { _ = ptyprocess.SignalSession(process.PID(), syscall.SIGKILL); _ = process.Close(); <-waited }
	if err := s.save(task.Running); err != nil {
		cleanup()
		return fail(err)
	}
	logPath, _ := repository.Path(id, "output.log")
	output, err := newOutputLog(logPath)
	if err != nil {
		cleanup()
		return fail(err)
	}
	defer output.Close()
	drained := make(chan error, 1)
	go func() {
		buf := make([]byte, broker.OutputChunkSize)
		logging := true
		var alerts alertScanner
		for {
			n, readErr := process.Read(buf)
			if n > 0 {
				nowNs := time.Now().UnixNano()
				s.lastOutputNs.Store(nowNs)
				alerted, cwd, title, hasTitle := alerts.scanEvents(buf[:n])
				if cwd != "" {
					s.currentDir.Store(cwd)
				}
				if hasTitle {
					s.windowTitle.Store(title)
				}
				if alerted && s.hub.Writers() == 0 {
					s.alertNs.Store(nowNs)
				}
				if logging {
					if _, err := output.Write(buf[:n]); err != nil {
						fmt.Fprintln(os.Stderr, "output log:", err)
						logging = false
					}
				}
				s.hub.Publish(buf[:n])
			}
			if readErr != nil {
				if errors.Is(readErr, io.EOF) {
					readErr = nil
				}
				drained <- readErr
				return
			}
		}
	}()
	acceptDone := make(chan struct{})
	go func() { defer close(acceptDone); s.accept(listener) }()
	if err := announce(Ready{Runtime: ptr(s.snapshot())}); err != nil {
		// The creator abandoned startup; tear the task down instead of leaving
		// an unowned session running.
		s.requestStop()
	}

	stopping := false
	stopRequest := s.stop
	contextDone := ctx.Done()
	var force <-chan time.Time
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
loop:
	for {
		select {
		case <-waited:
			break loop
		case <-stopRequest:
			stopRequest = nil
			if !stopping {
				stopping = true
				_ = s.save(task.Stopping)
				_ = ptyprocess.SignalSession(process.PID(), syscall.SIGTERM)
				timer = time.NewTimer(s.runtime.StopGrace)
				force = timer.C
			}
		case <-contextDone:
			contextDone = nil
			s.requestStop()
		case <-force:
			_ = ptyprocess.SignalSession(process.PID(), syscall.SIGKILL)
			force = nil
		}
	}
	// A shell may exit while a child still holds the PTY. During an explicit
	// stop, let that child use the remaining grace period without a second TERM.
	if !stopping {
		_ = ptyprocess.SignalSession(process.PID(), syscall.SIGTERM)
	}
	// Always grant a fresh short drain grace after child exit so buffered PTY
	// output finishes reading even when StopGrace had nearly or already expired.
	drainTimer := time.NewTimer(250 * time.Millisecond)
	defer drainTimer.Stop()
	var drainErr error
	select {
	case drainErr = <-drained:
	case <-drainTimer.C:
		_ = ptyprocess.SignalSession(process.PID(), syscall.SIGKILL)
		_ = process.Close()
		drainErr = <-drained
	}
	_ = ptyprocess.SignalSession(process.PID(), syscall.SIGKILL)
	s.mu.Lock()
	s.runtime.ExitCode = &exit.Code
	finished := time.Now().UTC()
	s.runtime.FinishedAt = &finished
	s.runtime.Signal = exit.Signal
	if waitErr != nil {
		s.runtime.Error = waitErr.Error()
	} else if drainErr != nil && !errors.Is(drainErr, os.ErrClosed) {
		s.runtime.Error = drainErr.Error()
	}
	s.mu.Unlock()
	final := task.Exited
	if waitErr != nil {
		final = task.Failed
	}
	persistErr := s.save(final)
	close(s.finished)
	s.hub.Close()
	_ = listener.Close()
	<-acceptDone
	// Give fast clients time to receive queued output + Exit, then close all peers.
	clientsDone := make(chan struct{})
	go func() { s.clients.Wait(); close(clientsDone) }()
	select {
	case <-clientsDone:
	case <-time.After(1500 * time.Millisecond):
		s.connsMu.Lock()
		for conn := range s.conns {
			conn.Close()
		}
		s.connsMu.Unlock()
		<-clientsDone
	}
	return persistErr
}
func ptr(r task.Runtime) *task.Runtime { return &r }
func (s *server) snapshot() task.Runtime {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.runtime
	if r.ExitCode != nil {
		code := *r.ExitCode
		r.ExitCode = &code
	}
	if ns := s.lastOutputNs.Load(); ns > 0 {
		t := time.Unix(0, ns).UTC()
		r.LastOutputAt = &t
	}
	if ns := s.alertNs.Load(); ns > 0 {
		t := time.Unix(0, ns).UTC()
		r.AlertAt = &t
	}
	if dir, ok := s.currentDir.Load().(string); ok && dir != "" {
		r.CurrentDir = dir
	}
	if title, ok := s.windowTitle.Load().(string); ok && title != "" {
		r.Title = title
	}
	return r
}
func (s *server) save(state task.State) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.runtime.State = state
	s.runtime.UpdatedAt = time.Now().UTC()
	return s.store.SaveRuntime(context.Background(), s.runtime)
}
func (s *server) requestStop() { s.stopOnce.Do(func() { close(s.stop) }) }
func (s *server) accept(listener *net.UnixListener) {
	for {
		conn, err := listener.AcceptUnix()
		if err != nil {
			return
		}
		select {
		case s.slots <- struct{}{}:
		default:
			conn.Close()
			continue
		}
		s.clients.Add(1)
		s.connsMu.Lock()
		s.conns[conn] = true
		s.connsMu.Unlock()
		go func() {
			defer s.clients.Done()
			defer func() { <-s.slots; s.connsMu.Lock(); delete(s.conns, conn); s.connsMu.Unlock(); conn.Close() }()
			s.serve(conn)
		}()
	}
}
func (s *server) applyResize(size task.Size, notify bool) error {
	if _, _, err := shadowGridSize(size); err != nil {
		return err
	}
	if err := s.process.Resize(size); err != nil {
		return err
	}
	s.size = size
	s.shadow.Resize(size)
	s.hub.InvalidateDelta()
	if notify {
		s.hub.NotifySize()
	}
	return nil
}

func (s *server) detach(sub *broker.Subscription) {
	s.attachMu.Lock()
	defer s.attachMu.Unlock()
	s.hub.Detach(sub)
	if effective, ok := s.hub.EffectiveSize(); ok && effective != s.size {
		_ = s.applyResize(effective, true)
	}
}
func (s *server) serve(conn *net.UnixConn) {
	if err := ipc.Authenticate(conn); err != nil {
		return
	}
	wire := &ipc.Session{Conn: conn, Encoder: protocol.NewEncoder(conn)}
	reject := func(code string, err error) {
		_ = wire.Send(ipc.JSON(protocol.Error, protocol.ErrorMessage{Code: code, Message: err.Error()}))
	}
	_ = conn.SetReadDeadline(time.Now().Add(ipc.Timeout))
	frame, err := protocol.Read(conn)
	if err != nil {
		if errors.Is(err, protocol.ErrInvalidFrame) {
			reject("invalid_request", err)
		}
		return
	}
	var hello protocol.HelloMessage
	if frame.Kind != protocol.Hello || ipc.Decode(frame.Payload, &hello) != nil {
		reject("invalid_request", errors.New("expected valid hello"))
		return
	}
	current := s.snapshot()
	recovering := hello.Recover && hello.Mode == "control" && hello.InstanceID == ""
	if hello.TaskID != current.TaskID || (hello.InstanceID != current.InstanceID && !recovering) {
		reject("identity_mismatch", errors.New("task instance changed"))
		return
	}
	if hello.Mode != "attach" && hello.Mode != "control" && hello.Mode != "preview" {
		reject("invalid_request", errors.New("unknown connection mode"))
		return
	}
	if hello.Mode == "preview" {
		rows := 0
		if hello.Size != nil && hello.Size.Rows > 0 {
			rows = int(hello.Size.Rows)
		}
		s.servePreview(conn, wire, current, rows)
		return
	}
	mode := hello.AttachMode
	if mode == "" {
		mode = protocol.AttachExclusive
	}
	if !protocol.ValidAttachMode(mode) || (hello.Mode == "control" && hello.AttachMode != "") {
		reject("invalid_request", errors.New("invalid attachment mode"))
		return
	}
	modern := slices.Contains(hello.Capabilities, protocol.AttachModesCapability)
	if mode != protocol.AttachExclusive && !modern {
		reject("invalid_request", errors.New("connection modes require capability negotiation"))
		return
	}
	var sub *broker.Subscription
	s.attachMu.Lock()
	if hello.Mode == "attach" {
		if hello.Size == nil || hello.Size.Validate() != nil {
			s.attachMu.Unlock()
			reject("invalid_request", errors.New("attach requires terminal size"))
			return
		}
		if _, _, err := shadowGridSize(*hello.Size); err != nil {
			s.attachMu.Unlock()
			reject("invalid_request", err)
			return
		}
		effective, hasSize, prepErr := s.hub.PrepareAttachSize(mode, *hello.Size)
		if prepErr != nil {
			s.attachMu.Unlock()
			code := "busy"
			if errors.Is(prepErr, broker.ErrClosed) {
				code = "internal"
			} else if !errors.Is(prepErr, broker.ErrBusy) {
				code = "invalid_request"
			}
			reject(code, prepErr)
			return
		}
		// Resize the PTY and shadow screen before attaching so initial snapshots
		// match the smallest active writer rather than a larger prior terminal.
		if hasSize && effective != s.size {
			if err = s.applyResize(effective, false); err != nil {
				s.attachMu.Unlock()
				reject("internal", err)
				return
			}
		}
		if hello.BurstLimitBytes > 0 {
			// Keep kernel socket buffering small so slow-link backpressure reaches
			// the broker's burst resync queue instead of accumulating megabytes.
			_ = conn.SetWriteBuffer(64 * 1024)
		}
		sub, err = s.hub.AttachModeWithOptions(mode, modern, broker.AttachOptions{
			Snapshot:         hello.Snapshot,
			TwoPhase:         hello.TwoPhaseSnapshot,
			Preview:          hello.Preview,
			HasCursor:        hello.HasCursor,
			SinceSeq:         hello.SinceSeq,
			DeltaEpoch:       hello.DeltaEpoch,
			BurstLimitBytes:  hello.BurstLimitBytes,
			ReplayLimitBytes: hello.ReplayLimitBytes,
		})
		if err != nil {
			s.attachMu.Unlock()
			reject("busy", err)
			return
		}
		defer s.detach(sub)
		if mode != protocol.AttachReadOnly {
			s.alertNs.Store(0)
		}
		if effectiveAfter, ok := s.hub.SetSize(sub, *hello.Size); ok && effectiveAfter != s.size {
			if err = s.applyResize(effectiveAfter, true); err != nil {
				s.attachMu.Unlock()
				reject("internal", err)
				return
			}
		}
	}
	replay := "none"
	if sub != nil && sub.Initial {
		replay = "initial"
	} else if sub != nil && sub.Delta {
		replay = "delta"
	} else if sub != nil && sub.Snapshot {
		replay = "snapshot"
	}
	size := s.size
	welcome := protocol.WelcomeMessage{
		TaskID: current.TaskID, InstanceID: current.InstanceID, Replay: replay, Size: &size,
		Capabilities: []string{protocol.AttachModesCapability, protocol.OutputByteQueueCapability, protocol.GuardedInputCapability, protocol.AutoPIDInputCapability, protocol.IdleInputCapability, protocol.SnapshotCapability, protocol.AltScreenStateCapability, protocol.DeltaReplayCapability, protocol.ExpandHistoryCapability, protocol.PreviewStreamCapability},
	}
	if sub != nil {
		welcome.AttachMode = mode
		welcome.SizeOwner = s.hub.OwnsSize(sub)
		welcome.Writers = s.hub.Writers()
		welcome.AltScreen = sub.AltScreen
		welcome.Seq = sub.Seq
		welcome.DeltaEpoch = sub.DeltaEpoch
		welcome.SnapshotBytes = sub.SnapshotBytes
		welcome.ViewportBytes = sub.ViewportBytes
	}
	err = wire.Send(ipc.JSON(protocol.Welcome, welcome))
	s.attachMu.Unlock()
	if err != nil {
		return
	}
	_ = conn.SetReadDeadline(time.Time{})
	outputDone := make(chan struct{})
	if sub != nil {
		go func() {
			defer close(outputDone)
			defer conn.Close()
			prepareFrame := func(kind protocol.Kind, data []byte) protocol.Frame {
				if kind == protocol.Notice {
					var notice protocol.NoticeMessage
					if ipc.Decode(data, &notice) == nil {
						s.attachMu.Lock()
						size := s.size
						s.attachMu.Unlock()
						notice.Size = &size
						return ipc.JSON(protocol.Notice, notice)
					}
				}
				return protocol.Frame{Kind: kind, Payload: data}
			}
			finish := func() {
				select {
				case <-s.finished:
					// Preserve queued final bytes before Exit.
					for kind, data := sub.TakeFrame(); len(data) > 0; kind, data = sub.TakeFrame() {
						if wire.SendWithTimeout(prepareFrame(kind, data), 2*time.Second) != nil {
							return
						}
					}
					r := s.snapshot()
					code := 1
					if r.ExitCode != nil {
						code = *r.ExitCode
					}
					_ = wire.SendWithTimeout(ipc.JSON(protocol.Exit, protocol.ExitMessage{Code: code, Signal: r.Signal}), 2*time.Second)
				default:
					reason := sub.Reason()
					if reason.Code != "" {
						_ = wire.SendWithTimeout(ipc.JSON(protocol.Error, reason), 2*time.Second)
					}
				}
			}
			for {
				select {
				case <-sub.Done:
					finish()
					return
				default:
				}
				select {
				case <-sub.Done:
					finish()
					return
				case <-sub.OutputReady:
					kind, data := sub.TakeFrame()
					if len(data) > 0 && wire.SendStream(prepareFrame(kind, data)) != nil {
						return
					}
				case notice := <-sub.Notices:
					s.attachMu.Lock()
					size := s.size
					s.attachMu.Unlock()
					notice.Size = &size
					if wire.SendStream(ipc.JSON(protocol.Notice, notice)) != nil {
						return
					}
				}
			}
		}()
		defer func() { s.detach(sub); conn.Close(); <-outputDone }()
		if !hello.Preview && !hello.Snapshot && !s.hub.RequestRefresh(sub) {
			if redraw, ok := s.process.(interface{ Redraw() error }); ok {
				_ = redraw.Redraw()
			}
		}
	} else {
		_ = conn.SetReadDeadline(time.Now().Add(30 * time.Second))
	}
	denied := func(code, message string) {
		// A resize/input can arrive just after takeover revoked this lease.
		// Let its output worker send the revocation before closing the socket.
		select {
		case <-sub.Done:
			<-outputDone
		default:
			reject(code, errors.New(message))
		}
	}
	for {
		if sub == nil {
			_ = conn.SetReadDeadline(time.Now().Add(30 * time.Second))
		}
		frame, err := protocol.Read(conn)
		if err != nil {
			if errors.Is(err, protocol.ErrInvalidFrame) {
				reject("invalid_request", err)
			}
			return
		}
		switch frame.Kind {
		case protocol.GuardedInput:
			var request protocol.GuardedInputMessage
			checker, ok := s.process.(interface{ ForegroundPID(int) bool })
			if !ok || ipc.Decode(frame.Payload, &request) != nil || request.PID < 0 {
				reject("invalid_request", errors.New("invalid guarded input"))
				return
			}
			s.attachMu.Lock()
			pidOK := request.PID == 0 || checker.ForegroundPID(request.PID)
			allowed := (sub == nil || s.hub.CanInput(sub)) && pidOK
			pending := request.Idle && s.draft.pending
			if !pending && allowed {
				s.alertNs.Store(0)
			}
			s.attachMu.Unlock()
			if pending {
				reject("input_pending", errors.New("input draft is pending; submit or cancel it before delivery"))
				return
			}
			if !allowed {
				reject("process_changed", errors.New("native program is no longer in the foreground"))
				return
			}
			if err = s.writeProcessInput(request.Data); err != nil {
				reject("input_failed", err)
				return
			}
			if wire.Send(protocol.Frame{Kind: protocol.Pong}) != nil {
				return
			}
		case protocol.Input:
			if sub == nil {
				reject("invalid_request", errors.New("control connection cannot send input"))
				return
			}
			s.attachMu.Lock()
			allowed := s.hub.CanInput(sub)
			if allowed {
				s.alertNs.Store(0)
				s.draft.feed(frame.Payload)
			}
			s.attachMu.Unlock()
			if !allowed {
				denied("read_only", "connection has no input control")
				return
			}
			if s.writeProcessInput(frame.Payload) != nil {
				return
			}
		case protocol.Resize:
			var size task.Size
			if sub == nil || ipc.Decode(frame.Payload, &size) != nil || size.Validate() != nil {
				reject("invalid_request", errors.New("invalid resize"))
				return
			}
			if _, _, err := shadowGridSize(size); err != nil {
				reject("invalid_request", err)
				return
			}
			s.attachMu.Lock()
			allowed := s.hub.CanInput(sub)
			if allowed {
				if effective, ok := s.hub.SetSize(sub, size); ok && effective != s.size {
					err = s.applyResize(effective, true)
				}
			}
			s.attachMu.Unlock()
			if !allowed {
				denied("read_only", "read-only connections cannot resize")
				return
			}
			if err != nil {
				return
			}
		case protocol.Detach:
			if len(frame.Payload) != 0 {
				reject("invalid_request", errors.New("detach must be empty"))
			}
			return
		case protocol.Expand:
			if sub == nil {
				reject("invalid_request", errors.New("control connection cannot expand history"))
				return
			}
			var req protocol.ExpandMessage
			if len(frame.Payload) > 0 && ipc.Decode(frame.Payload, &req) != nil {
				reject("invalid_request", errors.New("invalid expand request"))
				return
			}
			s.hub.ExpandHistory(sub, req.LimitBytes)
		case protocol.Ping, protocol.Stop:
			if len(frame.Payload) != 0 {
				reject("invalid_request", errors.New("control request must be empty"))
				return
			}
			if frame.Kind == protocol.Stop {
				allowed := true
				if sub != nil {
					s.attachMu.Lock()
					allowed = s.hub.CanInput(sub)
					s.attachMu.Unlock()
				}
				if !allowed {
					denied("read_only", "read-only connections cannot stop the task")
					return
				}
				s.requestStop()
			}
			if wire.Send(ipc.JSON(protocol.Pong, s.snapshot())) != nil {
				return
			}
		default:
			reject("invalid_request", errors.New("unexpected client frame"))
			return
		}
	}
}

func (s *server) writeProcessInput(data []byte) error {
	if len(data) == 0 {
		return nil
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	for len(data) > 0 {
		n, err := s.process.Write(data)
		if err != nil || n == 0 {
			return errors.Join(err, io.ErrShortWrite)
		}
		data = data[n:]
	}
	return nil
}

// servePreview streams coalesced, read-only shadow screen snapshots whenever
// the task produces new output, without affecting PTY size or writer leases.
func (s *server) servePreview(conn *net.UnixConn, wire *ipc.Session, current task.Runtime, maxLines int) {
	s.attachMu.Lock()
	size := s.size
	s.attachMu.Unlock()
	if maxLines <= 0 {
		if size.Rows > 0 {
			maxLines = int(size.Rows)
		} else {
			maxLines = 40
		}
	}
	welcome := protocol.WelcomeMessage{
		TaskID:       current.TaskID,
		InstanceID:   current.InstanceID,
		Replay:       "none",
		AttachMode:   protocol.AttachReadOnly,
		AltScreen:    s.shadow.AltScreen(),
		Size:         &size,
		Capabilities: []string{protocol.PreviewStreamCapability},
	}
	if wire.Send(ipc.JSON(protocol.Welcome, welcome)) != nil {
		return
	}
	_ = conn.SetReadDeadline(time.Time{})

	watchCh, stopWatch := s.shadow.Watch()
	defer stopWatch()

	resizeCh := make(chan int, 1)
	clientClosed := make(chan struct{})
	defer func() { _ = conn.Close(); <-clientClosed }()
	go func() {
		defer close(clientClosed)
		for {
			frame, err := protocol.Read(conn)
			if err != nil {
				if errors.Is(err, protocol.ErrInvalidFrame) {
					_ = wire.SendWithTimeout(ipc.JSON(protocol.Error, protocol.ErrorMessage{Code: "invalid_request", Message: err.Error()}), time.Second)
				}
				return
			}
			switch frame.Kind {
			case protocol.Resize:
				var req task.Size
				if ipc.Decode(frame.Payload, &req) == nil && req.Rows > 0 {
					select {
					case resizeCh <- int(req.Rows):
					default:
						select {
						case <-resizeCh:
						default:
						}
						resizeCh <- int(req.Rows)
					}
				}
			case protocol.Detach:
				return
			default:
				_ = wire.SendWithTimeout(ipc.JSON(protocol.Error, protocol.ErrorMessage{Code: "invalid_request", Message: "unexpected preview client frame"}), time.Second)
				return
			}
		}
	}()

	var lastContent []byte
	sendSnapshot := func() bool {
		snap := s.shadow.PreviewSnapshot(maxLines)
		// Reserve a little headroom for updated_at JSON field (~40 bytes).
		const previewBudget = protocol.MaxPayload - 64
		frame := ipc.JSON(protocol.Preview, snap)
		// Guarantee the JSON frame never exceeds protocol.MaxPayload even with
		// heavy ANSI/HTML escaping or an oversized single row.
		for len(frame.Payload) > previewBudget && len(snap.Lines) > 1 {
			drop := max(1, len(snap.Lines)/4)
			if drop >= len(snap.Lines) {
				drop = len(snap.Lines) - 1
			}
			snap.Lines = snap.Lines[drop:]
			frame = ipc.JSON(protocol.Preview, snap)
		}
		if len(frame.Payload) > previewBudget && len(snap.Lines) == 1 {
			line := snap.Lines[0]
			maxCols := ansi.StringWidth(line)
			for len(frame.Payload) > previewBudget && maxCols > 0 {
				maxCols /= 2
				truncated := ansi.Truncate(line, maxCols, "")
				if strings.Contains(truncated, "\x1b]8;") {
					truncated += "\x1b]8;;\x1b\\"
				}
				truncated += "\x1b[0m"
				snap.Lines[0] = truncated
				frame = ipc.JSON(protocol.Preview, snap)
			}
			if len(frame.Payload) > previewBudget {
				snap.Lines[0] = ""
				frame = ipc.JSON(protocol.Preview, snap)
			}
		}
		if bytes.Equal(frame.Payload, lastContent) {
			return true
		}
		contentPayload := frame.Payload
		if ns := s.lastOutputNs.Load(); ns > 0 {
			t := time.Unix(0, ns).UTC()
			snap.UpdatedAt = &t
			frame = ipc.JSON(protocol.Preview, snap)
		}
		if wire.SendStream(frame) != nil {
			return false
		}
		lastContent = contentPayload
		return true
	}

	if !sendSnapshot() {
		return
	}

	const previewCoalesce = 100 * time.Millisecond
	var timer *time.Timer
	var timerC <-chan time.Time
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()

	for {
		select {
		case <-clientClosed:
			return
		case <-s.finished:
			_ = sendSnapshot()
			r := s.snapshot()
			code := 1
			if r.ExitCode != nil {
				code = *r.ExitCode
			}
			_ = wire.Send(ipc.JSON(protocol.Exit, protocol.ExitMessage{Code: code, Signal: r.Signal}))
			return
		case newRows := <-resizeCh:
			if newRows != maxLines {
				maxLines = newRows
				if timer != nil {
					timer.Stop()
					timerC = nil
				}
				if !sendSnapshot() {
					return
				}
			}
		case <-watchCh:
			if timerC == nil {
				if timer == nil {
					timer = time.NewTimer(previewCoalesce)
				} else {
					timer.Reset(previewCoalesce)
				}
				timerC = timer.C
			}
		case <-timerC:
			timerC = nil
			if !sendSnapshot() {
				return
			}
		}
	}
}
