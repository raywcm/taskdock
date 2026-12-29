package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/raywcm/taskdock/internal/config"
	"github.com/raywcm/taskdock/internal/daemon"
	"github.com/raywcm/taskdock/internal/ipc"
	"github.com/raywcm/taskdock/internal/metrics"
	"github.com/raywcm/taskdock/internal/ptyprocess"
	"github.com/raywcm/taskdock/internal/resource"
	"github.com/raywcm/taskdock/internal/store"
	"github.com/raywcm/taskdock/internal/task"
)

type Manager struct {
	Store   *store.JSON
	sampler *metrics.Sampler
	pruned  atomic.Bool
}

func New(state string) (*Manager, error) {
	s, err := store.Open(state)
	if err != nil {
		return nil, err
	}
	return &Manager{Store: s, sampler: metrics.New()}, nil
}

func (m *Manager) Settings() (config.Settings, error) { return m.Store.Settings() }
func (m *Manager) Move(ctx context.Context, id task.ID, direction int) error {
	return m.Store.Move(ctx, id, direction)
}
func (m *Manager) SaveOrder(ctx context.Context, ids []task.ID) error {
	return m.Store.SaveOrder(ctx, ids)
}
func (m *Manager) MoveSlot(ctx context.Context, targetID task.ID, groupName string, direction int) error {
	return m.Store.MoveSlot(ctx, targetID, groupName, direction)
}
func (m *Manager) UpdateSettings(ctx context.Context, edit config.SettingsEdit) (config.Settings, error) {
	return m.Store.UpdateSettings(ctx, edit)
}
func (m *Manager) Resources(ctx context.Context, records []task.Record) map[task.ID]task.Resources {
	return m.sampler.Sample(ctx, records)
}

func (m *Manager) List(ctx context.Context) ([]task.Record, error) {
	records, _, err := m.ListWithWarnings(ctx)
	return records, err
}

func (m *Manager) ListWithWarnings(ctx context.Context) ([]task.Record, []error, error) {
	records, warnings, err := m.Store.ListWithWarnings(ctx)
	if err != nil {
		return nil, nil, err
	}
	var wg sync.WaitGroup
	slots := make(chan struct{}, 16)
	for i := range records {
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case slots <- struct{}{}:
			case <-ctx.Done():
				return
			}
			defer func() { <-slots }()
			records[i] = m.Observe(ctx, records[i])
		}()
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if !m.pruned.Swap(true) {
		records = m.pruneExited(ctx, records, 24*time.Hour)
	}
	return records, warnings, nil
}

func (m *Manager) pruneExited(ctx context.Context, records []task.Record, maxAge time.Duration) []task.Record {
	cutoff := time.Now().Add(-maxAge)
	kept := make([]task.Record, 0, len(records))
	for _, r := range records {
		if r.Runtime == nil || !r.Runtime.State.Finished() {
			kept = append(kept, r)
			continue
		}
		endedAt := r.Runtime.UpdatedAt
		if r.Runtime.FinishedAt != nil {
			endedAt = *r.Runtime.FinishedAt
		}
		if endedAt.IsZero() || endedAt.After(cutoff) {
			kept = append(kept, r)
			continue
		}
		if err := m.Delete(ctx, string(r.Spec.ID)); err != nil && !errors.Is(err, os.ErrNotExist) {
			kept = append(kept, r)
		}
	}
	return kept
}
func (m *Manager) Observe(ctx context.Context, r task.Record) task.Record {
	if r.Runtime == nil {
		if !r.AwaitingBroker(time.Now()) {
			latest, err := m.retireOrphan(ctx, r.Spec.ID)
			if err != nil && !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) {
				r.Health = "unreachable"
				return r
			}
			r = latest
		}
		if r.Runtime == nil {
			r.Health = "not-started"
			return r
		}
	}
	if r.Runtime.State.Finished() {
		r.Health = "finished"
		return r
	}
	probe, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	live, capabilities, err := ipc.Query(probe, m.Store.Root(), *r.Runtime, false)
	if err != nil {
		if latest, err := m.retireOrphan(ctx, r.Spec.ID); err == nil && latest.Runtime != nil {
			latest.Health = "finished"
			return latest
		}
		r.Health = "unreachable"
		return r
	}
	r.Runtime = &live
	r.BrokerCapabilities = capabilities
	r.Health = "online"
	if live.State.Finished() {
		r.Health = "finished"
	}
	return r
}
func (m *Manager) Resolve(ctx context.Context, ref string) (task.Record, error) {
	if task.ID(ref).Validate() == nil {
		if r, err := m.Store.Load(ctx, task.ID(ref)); !errors.Is(err, os.ErrNotExist) {
			return r, err
		}
	}
	records, err := m.Store.List(ctx)
	if err != nil {
		return task.Record{}, err
	}
	var activeByName []task.Record
	var exitedByName *task.Record
	for i := range records {
		if records[i].Spec.Name == ref {
			if activeRecord(records[i]) {
				activeByName = append(activeByName, records[i])
			} else if exitedByName == nil {
				exitedByName = &records[i]
			}
		}
	}
	if len(activeByName) > 1 {
		return task.Record{}, ambiguousActiveNameError(ref, activeByName, records)
	}
	var byName *task.Record
	if len(activeByName) == 1 {
		byName = &activeByName[0]
	} else {
		byName = exitedByName
	}
	var byPrefix, activePrefix []task.Record
	if len(ref) >= 4 {
		for _, r := range records {
			if strings.HasPrefix(string(r.Spec.ID), ref) {
				byPrefix = append(byPrefix, r)
				if activeRecord(r) {
					activePrefix = append(activePrefix, r)
				}
			}
		}
	}
	// A task named exactly like another task's ID prefix must not silently
	// shadow it. Previously the name won, so a prefix lookup could resolve to
	// the wrong task with no warning.
	if byName != nil {
		prefixMatches := byPrefix
		if activeRecord(*byName) {
			prefixMatches = activePrefix
		}
		if len(prefixMatches) > 1 || len(prefixMatches) == 1 && prefixMatches[0].Spec.ID != byName.Spec.ID {
			return task.Record{}, &Error{Code: CodeAmbiguous, Message: fmt.Sprintf("reference %q matches a task name and another task's ID prefix; use the full ID", ref)}
		}
		return *byName, nil
	}
	if len(byPrefix) == 1 {
		return byPrefix[0], nil
	}
	if len(activePrefix) == 1 {
		return activePrefix[0], nil
	}
	if len(byPrefix) > 1 {
		return task.Record{}, &Error{Code: CodeAmbiguous, Message: "ambiguous task ID prefix"}
	}
	return task.Record{}, &Error{Code: CodeNotFound, Message: fmt.Sprintf("task %q not found", ref)}
}

func ambiguousActiveNameError(name string, matches, all []task.Record) error {
	ids := task.ShortIDs(all)
	shortList := make([]string, 0, len(matches))
	for _, match := range matches {
		id := ids[match.Spec.ID]
		if id == "" {
			id = string(match.Spec.ID)
		}
		shortList = append(shortList, id)
	}
	return &Error{Code: CodeAmbiguous, Message: fmt.Sprintf("multiple active sessions named %q (%s); use the task ID", name, strings.Join(shortList, ", "))}
}

// IfExists policies for session creation.
const (
	IfExistsCreate = "create"
	IfExistsReuse  = "reuse"
	IfExistsError  = "error"
)

func (m *Manager) Create(ctx context.Context, name string, argv []string, dir string, size task.Size, capture bool) (task.Record, error) {
	return m.CreateWindow(ctx, name, "", argv, dir, size, capture)
}

func (m *Manager) CreateWindow(ctx context.Context, name, windowName string, argv []string, dir string, size task.Size, capture bool) (task.Record, error) {
	r, _, err := m.CreateWindowWithPolicy(ctx, name, windowName, argv, dir, size, capture, IfExistsCreate)
	return r, err
}

func (m *Manager) CreateOrReuseWindow(ctx context.Context, name, windowName string, argv []string, dir string, size task.Size, capture bool) (task.Record, bool, error) {
	return m.CreateWindowWithPolicy(ctx, name, windowName, argv, dir, size, capture, IfExistsReuse)
}

func (m *Manager) CreateWindowWithPolicy(ctx context.Context, name, windowName string, argv []string, dir string, size task.Size, capture bool, ifExists string) (task.Record, bool, error) {
	if ifExists == "" {
		ifExists = IfExistsCreate
	}
	if ifExists != IfExistsCreate && ifExists != IfExistsReuse && ifExists != IfExistsError {
		return task.Record{}, false, &Error{Code: CodeInvalidRequest, Message: fmt.Sprintf("invalid --if-exists policy %q (expected create, reuse, or error)", ifExists)}
	}
	id, err := task.NewID()
	if err != nil {
		return task.Record{}, false, err
	}
	now := time.Now()
	autoName := name == ""
	autoGroup := ""
	if !autoName && strings.HasSuffix(name, "/") {
		autoGroup = strings.TrimSuffix(name, "/")
		if autoGroup == "" || strings.HasPrefix(autoGroup, "/") || strings.HasSuffix(autoGroup, "/") || strings.Contains(autoGroup, "//") {
			return task.Record{}, false, &Error{Code: CodeInvalidRequest, Message: fmt.Sprintf("invalid group prefix %q", name)}
		}
		autoName = true
	}
	if autoName {
		if autoGroup != "" {
			name = autoGroup + "/session1"
		} else {
			name = "session1"
		}
	}
	spec := task.Spec{SchemaVersion: 1, ID: id, Name: name, WindowName: windowName, Command: argv, Dir: dir, Size: size, CaptureInitial: capture, CreatedAt: now.UTC()}
	if err := spec.Validate(); err != nil {
		return task.Record{}, false, &Error{Code: CodeInvalidRequest, Message: err.Error()}
	}
	if err := size.Validate(); err != nil {
		return task.Record{}, false, &Error{Code: CodeInvalidRequest, Message: err.Error()}
	}
	if info, statErr := os.Stat(dir); statErr != nil {
		return task.Record{}, false, &Error{Code: CodeInvalidRequest, Message: fmt.Sprintf("working directory %q: %v", dir, statErr)}
	} else if !info.IsDir() {
		return task.Record{}, false, &Error{Code: CodeInvalidRequest, Message: fmt.Sprintf("working directory %q is not a directory", dir)}
	}
	unlock, err := m.Store.Lock(ctx)
	if err != nil {
		return task.Record{}, false, err
	}
	defer unlock()
	records, err := m.Store.List(ctx)
	if err != nil {
		return task.Record{}, false, err
	}
	if autoName {
		spec.Name = NextSessionName(records, autoGroup)
		if err := spec.Validate(); err != nil {
			return task.Record{}, false, err
		}
	} else if ifExists == IfExistsReuse || ifExists == IfExistsError {
		var matches []task.Record
		for _, r := range records {
			if activeRecord(r) && r.Spec.Name == name {
				matches = append(matches, r)
			}
		}
		if len(matches) > 0 {
			if ifExists == IfExistsError {
				return matches[0], false, &NameConflictError{Name: name, Suggestion: SuggestedName(records, name, "")}
			}
			if len(matches) == 1 {
				return matches[0], true, nil
			}
			return task.Record{}, false, ambiguousActiveNameError(name, matches, records)
		}
	}
	if err := resource.CheckAdmission(); err != nil {
		return task.Record{}, false, &Error{Code: CodeResourceExhausted, Message: err.Error()}
	}
	if err := m.Store.Create(ctx, spec); err != nil {
		return task.Record{}, false, err
	}
	if err := m.launch(ctx, id); err != nil {
		return task.Record{Spec: spec}, false, fmt.Errorf("task %s: %w (inspect with tdock show %s)", id, err, id)
	}
	r, err := m.Store.Load(context.Background(), id)
	return r, false, err
}

func (m *Manager) launch(ctx context.Context, id task.ID) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	read, write, err := os.Pipe()
	if err != nil {
		return err
	}
	defer read.Close()
	logName, _ := m.Store.Path(id, "broker.log")
	log, err := os.OpenFile(logName, os.O_CREATE|os.O_WRONLY|os.O_APPEND|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		write.Close()
		return err
	}
	defer log.Close()
	null, err := os.Open(os.DevNull)
	if err != nil {
		write.Close()
		return err
	}
	defer null.Close()
	cmd := exec.Command(exe, "--state-dir", m.Store.Root(), "__broker", string(id))
	cmd.Stdin, cmd.Stdout, cmd.Stderr = null, log, log
	cmd.ExtraFiles = []*os.File{write}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		write.Close()
		return err
	}
	write.Close()
	exited := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(exited)
		// Retire eagerly when the broker disappears so OOM-killed or crashed
		// tasks do not keep reporting "running" until the next client probe.
		_, _ = m.retireOrphan(context.Background(), id)
	}() // Reap while a long-running TUI remains alive.
	cancel := context.AfterFunc(ctx, func() { read.Close() })
	defer cancel()
	_ = read.SetReadDeadline(time.Now().Add(task.StartupTimeout))
	var ready daemon.Ready
	if err := json.NewDecoder(io.LimitReader(read, 16*1024)).Decode(&ready); err != nil {
		if abortErr := m.abortLaunch(cmd, id, exited); abortErr != nil {
			return fmt.Errorf("broker readiness is uncertain: %w (abort cleanup: %v)", err, abortErr)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("broker readiness is uncertain: %w", err)
	}
	if ready.Error != "" {
		return errors.New(ready.Error)
	}
	if ready.Runtime == nil || ready.Runtime.TaskID != id {
		_ = m.abortLaunch(cmd, id, exited)
		return errors.New("invalid broker readiness identity")
	}
	if err := ready.Runtime.Validate(); err != nil {
		_ = m.abortLaunch(cmd, id, exited)
		return err
	}
	return nil
}

func (m *Manager) abortLaunch(cmd *exec.Cmd, id task.ID, exited <-chan struct{}) error {
	if cmd.Process == nil {
		return nil
	}
	_ = cmd.Process.Signal(syscall.SIGTERM)
	timer := time.NewTimer(1500 * time.Millisecond)
	select {
	case <-exited:
		timer.Stop()
		return m.finishAbortedLaunch(id)
	case <-timer.C:
	}
	if r, err := m.Store.Load(context.Background(), id); err == nil && r.Runtime != nil && r.Runtime.ChildPID > 0 {
		_ = ptyprocess.SignalSession(r.Runtime.ChildPID, syscall.SIGKILL)
	}
	_ = cmd.Process.Kill()
	timer = time.NewTimer(1500 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-exited:
		return m.finishAbortedLaunch(id)
	case <-timer.C:
		return errors.New("broker did not exit after interruption")
	}
}

// finishAbortedLaunch records a failed terminal state after the broker has
// exited, so an interrupted create cannot leave a phantom running task.
func (m *Manager) finishAbortedLaunch(id task.ID) error {
	ctx := context.Background()
	record, err := m.Store.Load(ctx, id)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if record.Runtime != nil && record.Runtime.State.Finished() {
		return nil
	}
	var runtime task.Runtime
	if record.Runtime != nil {
		runtime = *record.Runtime
	} else {
		instance, err := task.NewID()
		if err != nil {
			return err
		}
		runtime = task.Runtime{SchemaVersion: task.SchemaVersion, TaskID: id, InstanceID: instance}
	}
	now := time.Now().UTC()
	runtime.State = task.Failed
	runtime.Error = "session startup was interrupted before broker readiness"
	runtime.UpdatedAt = now
	runtime.FinishedAt = &now
	return m.Store.SaveRuntime(ctx, runtime)
}

func (m *Manager) Rename(ctx context.Context, ref, name string) error {
	unlock, err := m.Store.Lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	r, err := m.Resolve(ctx, ref)
	if err != nil {
		return err
	}
	next := r.Spec
	next.Name = name
	if err := next.Validate(); err != nil {
		return &Error{Code: CodeInvalidRequest, Message: err.Error()}
	}
	return m.Store.Rename(ctx, r.Spec.ID, name)
}
func (m *Manager) Stop(ctx context.Context, ref string) error {
	r, err := m.Resolve(ctx, ref)
	if err != nil {
		return err
	}
	if r.Runtime == nil || r.Runtime.State == task.Starting {
		r, err = m.resolveStartupForStop(ctx, r.Spec.ID)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
	}
	grace := r.Runtime.StopGrace
	if grace == 0 {
		grace = task.DefaultStopGrace
	}
	// Leave room for broker IPC and PTY teardown. The broker's advertised
	// grace applies even when this client has a different environment.
	const overhead = 3*ipc.Timeout + time.Second
	ctx, cancel := context.WithTimeout(ctx, min(grace, time.Duration(math.MaxInt64)-overhead)+overhead)
	defer cancel()
	if r.Runtime.State.Finished() {
		return m.waitRetired(ctx, r.Spec.ID)
	}
	if _, _, err := ipc.Query(ctx, m.Store.Root(), *r.Runtime, true); err != nil {
		if _, recoveryErr := m.retireOrphan(ctx, r.Spec.ID); recoveryErr == nil || errors.Is(recoveryErr, os.ErrNotExist) {
			return m.waitRetired(ctx, r.Spec.ID)
		} else if !errors.Is(recoveryErr, syscall.EWOULDBLOCK) && !errors.Is(recoveryErr, syscall.EAGAIN) {
			return fmt.Errorf("cannot recover task after stop request failed: %w", recoveryErr)
		}
		return fmt.Errorf("cannot stop task through its broker: %w", err)
	}
	if err := m.waitRetired(ctx, r.Spec.ID); err != nil {
		return err
	}
	// The broker can disappear after acknowledging Stop but before saving the exit.
	_, err = m.retireOrphan(ctx, r.Spec.ID)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func (m *Manager) resolveStartupForStop(ctx context.Context, id task.ID) (task.Record, error) {
	ctx, cancel := context.WithTimeout(ctx, task.StartupTimeout)
	defer cancel()
	for {
		r, err := m.retireOrphan(ctx, id)
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) {
			return r, err
		}
		// A live broker may own the lock before its control socket is ready.
		if r.Runtime != nil && r.Runtime.State != task.Starting {
			return r, nil
		}
		select {
		case <-ctx.Done():
			return r, fmt.Errorf("waiting for broker startup: %w", ctx.Err())
		case <-time.After(20 * time.Millisecond):
		}
	}
}

func (m *Manager) waitRetired(ctx context.Context, id task.ID) error {
	for {
		release, err := m.Store.BrokerLock(id)
		if err == nil {
			release()
			return nil
		}
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
}
func (m *Manager) Delete(ctx context.Context, ref string) error {
	unlock, err := m.Store.Lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	// An exact ID can address an unreadable record. Keep its broker lock
	// through both socket cleanup and removal of the task directory.
	id := task.ID(ref)
	var release func()
	exact := id.Validate() == nil
	if exact {
		release, err = m.Store.BrokerLock(id)
	}
	if !exact || errors.Is(err, os.ErrNotExist) {
		r, resolveErr := m.Resolve(ctx, ref)
		if resolveErr != nil {
			return resolveErr
		}
		id = r.Spec.ID
		release, err = m.Store.BrokerLock(id)
	}
	if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
		return errors.New("task broker is still alive; stop it before deleting")
	}
	if err != nil {
		return err
	}
	defer release()
	// The lock, rather than stale runtime metadata or a reused PID, proves
	// that no broker owns this record. Delete never signals recorded PIDs.
	socket, err := ipc.SocketPath(m.Store.Root(), id)
	if err != nil {
		return err
	}
	if info, err := os.Lstat(socket); err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return errors.New("invalid socket path")
		}
		if err := os.Remove(socket); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return m.Store.Remove(ctx, id)
}

func (m *Manager) Recover(ctx context.Context, ref string) error {
	r, err := m.Resolve(ctx, ref)
	if err != nil {
		var meta *store.MetadataError
		if !errors.As(err, &meta) || r.Spec.ID == "" {
			return err
		}
		return m.recoverUnreadableRuntime(ctx, r)
	}
	_, err = m.retireOrphan(ctx, r.Spec.ID)
	if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
		return errors.New("broker is still alive")
	}
	return err
}

func (m *Manager) recoverUnreadableRuntime(ctx context.Context, r task.Record) error {
	live, err := ipc.RecoverRuntime(ctx, m.Store.Root(), r.Spec.ID)
	if err == nil {
		return m.Store.SaveRuntime(ctx, live)
	}
	release, lockErr := m.Store.BrokerLock(r.Spec.ID)
	if errors.Is(lockErr, syscall.EWOULDBLOCK) || errors.Is(lockErr, syscall.EAGAIN) {
		return fmt.Errorf("runtime metadata is unreadable and the live broker rejected recovery: %w", err)
	}
	if lockErr != nil {
		return lockErr
	}
	defer release()
	instance, err := task.NewID()
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	runtime := task.Runtime{
		SchemaVersion: task.SchemaVersion,
		TaskID:        r.Spec.ID,
		InstanceID:    instance,
		State:         task.Failed,
		Error:         "runtime metadata was unreadable; marked failed by recover",
		UpdatedAt:     now,
		FinishedAt:    &now,
	}
	return m.Store.SaveRuntime(ctx, runtime)
}

func (m *Manager) retireOrphan(ctx context.Context, id task.ID) (task.Record, error) {
	unlock, err := m.Store.Lock(ctx)
	if err != nil {
		return task.Record{}, err
	}
	defer unlock()
	return m.Store.RetireOrphan(ctx, id, time.Now())
}
