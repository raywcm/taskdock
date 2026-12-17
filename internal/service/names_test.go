package service

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/raywcm/taskdock/internal/task"
)

func nameRecord(name string) task.Record {
	id, _ := task.NewID()
	return task.Record{Spec: task.Spec{SchemaVersion: 1, ID: id, Name: name, Command: []string{"/bin/sh"}, Dir: "/tmp", CreatedAt: time.Now(), Size: task.Size{Rows: 24, Cols: 80}}}
}
func TestNumberedNamesIncludeHistoryAndRespectUTF8Limit(t *testing.T) {
	records := []task.Record{nameRecord("work"), nameRecord("work-2"), nameRecord("work-3")}
	if got := SuggestedName(records, "work", ""); got != "work-4" {
		t.Fatal(got)
	}
	if got := SuggestedName(records, "work", records[0].Spec.ID); got != "work" {
		t.Fatal("same task name was considered a conflict")
	}
	name := strings.Repeat("中", 42) + "ab"
	got := SuggestedName([]task.Record{nameRecord(name)}, name, "")
	if !utf8.ValidString(got) || len(got) > 128 || !strings.HasSuffix(got, "-2") {
		t.Fatalf("invalid numbered name: %q", got)
	}
}
func TestDuplicateActiveNamesAllowedAndResolveRequiresID(t *testing.T) {
	m, err := New(filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	first, second := nameRecord("work"), nameRecord("other")
	for _, r := range []task.Record{first, second} {
		if err := m.Store.Create(ctx, r.Spec); err != nil {
			t.Fatal(err)
		}
	}
	// CreateOrReuseWindow reuses the unique active session with that exact name.
	reused, ok, err := m.CreateOrReuseWindow(ctx, "work", "", []string{"/bin/sh"}, "/tmp", task.Size{Rows: 24, Cols: 80}, false)
	if err != nil || !ok || reused.Spec.ID != first.Spec.ID {
		t.Fatalf("CreateOrReuseWindow unique match: record=%+v ok=%v err=%v", reused, ok, err)
	}
	// Rename to an existing active name is allowed.
	if err := m.Rename(ctx, string(second.Spec.ID), "work"); err != nil {
		t.Fatalf("duplicate active rename should succeed: %v", err)
	}
	if err := m.Rename(ctx, string(second.Spec.ID), ".."); ErrorCode(err) != CodeInvalidRequest {
		t.Fatalf("invalid rename error = %v, want invalid_request", err)
	}
	updated, _ := m.Store.Load(ctx, second.Spec.ID)
	if updated.Spec.Name != "work" {
		t.Fatalf("rename did not update metadata: %q", updated.Spec.Name)
	}
	// Resolve by ambiguous active name rejects and lists the short IDs; Resolve by ID succeeds.
	if _, err := m.Resolve(ctx, "work"); err == nil || !strings.Contains(err.Error(), "multiple active sessions named") {
		t.Fatalf("expected ambiguous active name error, got: %v", err)
	}
	if _, _, err := m.CreateOrReuseWindow(ctx, "work", "", []string{"/bin/sh"}, "/tmp", task.Size{Rows: 24, Cols: 80}, false); err == nil || !strings.Contains(err.Error(), "multiple active sessions named") {
		t.Fatalf("expected ambiguous active name error on reuse, got: %v", err)
	}
	if got, err := m.Resolve(ctx, string(second.Spec.ID)); err != nil || got.Spec.ID != second.Spec.ID {
		t.Fatalf("resolve by full ID failed: %+v %v", got, err)
	}
}

func TestStoppedSessionNameCanBeReusedAndResolvePrefersActive(t *testing.T) {
	m, err := New(filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	now, code := time.Now(), 0
	instID, _ := task.NewID()
	exited := nameRecord("agy")
	exited.Runtime = &task.Runtime{SchemaVersion: 1, TaskID: exited.Spec.ID, InstanceID: instID, State: task.Exited, BrokerPID: 123, ChildPID: 124, StartedAt: &now, FinishedAt: &now, UpdatedAt: now, ExitCode: &code}
	other := nameRecord("other")
	for _, r := range []task.Record{exited, other} {
		if err := m.Store.Create(ctx, r.Spec); err != nil {
			t.Fatal(err)
		}
		if r.Runtime != nil {
			if err := m.Store.SaveRuntime(ctx, *r.Runtime); err != nil {
				t.Fatal(err)
			}
		}
	}
	if got := SuggestedName([]task.Record{exited}, "agy", ""); got != "agy" {
		t.Fatalf("exited record blocked name reuse: %q", got)
	}
	if err := m.Rename(ctx, string(other.Spec.ID), "agy"); err != nil {
		t.Fatalf("rename to exited session name failed: %v", err)
	}
	resolved, err := m.Resolve(ctx, "agy")
	if err != nil || resolved.Spec.ID != other.Spec.ID {
		t.Fatalf("resolve did not prefer active session: %+v %v", resolved, err)
	}
	// An exited task whose ID prefix matches an active task's name must not block Resolve.
	prefixMatch := nameRecord("old-prefix")
	prefixMatch.Spec.ID = task.ID("deadbeef" + strings.Repeat("0", 24))
	prefixMatch.Runtime = &task.Runtime{SchemaVersion: 1, TaskID: prefixMatch.Spec.ID, InstanceID: instID, State: task.Exited, BrokerPID: 125, ChildPID: 126, StartedAt: &now, FinishedAt: &now, UpdatedAt: now, ExitCode: &code}
	if err := m.Store.Create(ctx, prefixMatch.Spec); err != nil {
		t.Fatal(err)
	}
	if err := m.Store.SaveRuntime(ctx, *prefixMatch.Runtime); err != nil {
		t.Fatal(err)
	}
	if err := m.Rename(ctx, string(other.Spec.ID), "deadbeef"); err != nil {
		t.Fatal(err)
	}
	resolved, err = m.Resolve(ctx, "deadbeef")
	if err != nil || resolved.Spec.ID != other.Spec.ID {
		t.Fatalf("exited ID prefix blocked active name resolve: %+v %v", resolved, err)
	}
	// Exited tasks older than 24h are pruned on ListWithWarnings, while recent ones remain.
	staleTime := now.Add(-25 * time.Hour)
	stale := nameRecord("stale")
	stale.Runtime = &task.Runtime{SchemaVersion: 1, TaskID: stale.Spec.ID, InstanceID: instID, State: task.Exited, BrokerPID: 127, ChildPID: 128, StartedAt: &staleTime, FinishedAt: &staleTime, UpdatedAt: staleTime, ExitCode: &code}
	if err := m.Store.Create(ctx, stale.Spec); err != nil {
		t.Fatal(err)
	}
	if err := m.Store.SaveRuntime(ctx, *stale.Runtime); err != nil {
		t.Fatal(err)
	}
	if _, _, err := m.ListWithWarnings(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Store.Load(ctx, stale.Spec.ID); err == nil {
		t.Fatal("stale exited task (>24h) was not pruned")
	}
	if _, err := m.Store.Load(ctx, exited.Spec.ID); err != nil {
		t.Fatal("recent exited task was unexpectedly pruned")
	}
}

func TestResolveRejectsNameThatAlsoMatchesAnotherID(t *testing.T) {
	m, err := New(filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	const prefix = "abcd"
	first, second := nameRecord(prefix), nameRecord("worker")
	first.Spec.ID = task.ID(prefix + strings.Repeat("0", 28))
	second.Spec.ID = task.ID(prefix + strings.Repeat("1", 28))
	for _, r := range []task.Record{first, second} {
		if err := m.Store.Create(ctx, r.Spec); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := m.Resolve(ctx, prefix); err == nil || !strings.Contains(err.Error(), "use the full ID") {
		t.Fatalf("ambiguous reference resolved to a task: %v", err)
	}
	r, err := m.Resolve(ctx, string(second.Spec.ID))
	if err != nil || r.Spec.ID != second.Spec.ID {
		t.Fatalf("full ID did not resolve: %q, %v", r.Spec.ID, err)
	}
}

func TestNextSessionNameSequenceAndGroups(t *testing.T) {
	if got := NextSessionName(nil, ""); got != "session1" {
		t.Fatalf("empty records: want session1, got %q", got)
	}
	exited := nameRecord("session1")
	exited.Runtime = &task.Runtime{State: task.Exited}
	if got := NextSessionName([]task.Record{exited}, ""); got != "session1" {
		t.Fatalf("exited session1 should be reusable, got %q", got)
	}
	records := []task.Record{nameRecord("session1"), nameRecord("session3")}
	if got := NextSessionName(records, ""); got != "session2" {
		t.Fatalf("gap reuse: want session2, got %q", got)
	}
	grouped := []task.Record{nameRecord("agents/session1"), nameRecord("session1")}
	if got := NextSessionName(grouped, "agents"); got != "agents/session2" {
		t.Fatalf("grouped sequence: want agents/session2, got %q", got)
	}
	if got := NextSessionName(grouped, "ops"); got != "ops/session1" {
		t.Fatalf("fresh group sequence: want ops/session1, got %q", got)
	}
}

func TestCreateWindowWithPolicyErrorAndLogsLines(t *testing.T) {
	m, err := New(filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	first := nameRecord("unique-job")
	if err := m.Store.Create(ctx, first.Spec); err != nil {
		t.Fatal(err)
	}
	// IfExistsError rejects duplicate active name with CodeAlreadyExists.
	_, _, err = m.CreateWindowWithPolicy(ctx, "unique-job", "", []string{"/bin/sh"}, "/tmp", task.Size{Rows: 24, Cols: 80}, false, IfExistsError)
	if ErrorCode(err) != CodeAlreadyExists {
		t.Fatalf("expected already_exists error code, got %v (code=%q)", err, ErrorCode(err))
	}
	// Invalid policy fails with CodeInvalidRequest.
	_, _, err = m.CreateWindowWithPolicy(ctx, "unique-job", "", []string{"/bin/sh"}, "/tmp", task.Size{Rows: 24, Cols: 80}, false, "bogus")
	if ErrorCode(err) != CodeInvalidRequest {
		t.Fatalf("expected invalid_request error code, got %v (code=%q)", err, ErrorCode(err))
	}
	// Resolve missing fails with CodeNotFound.
	if _, err := m.Resolve(ctx, "does-not-exist"); ErrorCode(err) != CodeNotFound {
		t.Fatalf("expected not_found error code, got %v (code=%q)", err, ErrorCode(err))
	}

	// LogsLines slices exact complete lines without cutting mid-ANSI escape sequence.
	got := string(tailLinesBytes([]byte("line1\nline2\nline3\nline4\n"), 2))
	if got != "line3\nline4\n" {
		t.Fatalf("tailLinesBytes(2) = %q", got)
	}
	if got := string(tailLinesBytes([]byte("only"), 3)); got != "only" {
		t.Fatalf("tailLinesBytes(only) = %q", got)
	}
}
