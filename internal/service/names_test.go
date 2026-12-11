package service

import (
	"context"
	"errors"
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
func TestNameConflictReturnsSuggestionWithoutMutation(t *testing.T) {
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
	_, err = m.Create(ctx, "work", []string{"/bin/sh"}, "/tmp", task.Size{Rows: 24, Cols: 80}, false)
	var conflict *NameConflictError
	if !errors.As(err, &conflict) || conflict.Suggestion != "work-2" {
		t.Fatalf("create: %v", err)
	}
	err = m.Rename(ctx, string(second.Spec.ID), "work")
	if !errors.As(err, &conflict) || conflict.Suggestion != "work-2" {
		t.Fatalf("rename: %v", err)
	}
	records, _ := m.Store.List(ctx)
	if len(records) != 2 {
		t.Fatal("conflicting create reserved a task")
	}
	unchanged, _ := m.Store.Load(ctx, second.Spec.ID)
	if unchanged.Spec.Name != "other" {
		t.Fatal("conflicting rename changed metadata")
	}
	if err := m.Rename(ctx, string(second.Spec.ID), conflict.Suggestion); err != nil {
		t.Fatal(err)
	}
	unchanged, _ = m.Store.Load(ctx, second.Spec.ID)
	if unchanged.Spec.Name != "work-2" {
		t.Fatal("explicit numbered rename failed")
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

func TestAutoGeneratedNameUsesTimestampAndDeduplicates(t *testing.T) {
	now := time.Now()
	base := now.Local().Format("20060102-150405")
	if len(base) != 15 || base[8] != '-' {
		t.Fatalf("unexpected timestamp format: %q", base)
	}
	records := []task.Record{nameRecord(base)}
	if got := SuggestedName(records, base, ""); got != base+"-2" {
		t.Fatalf("expected %s-2 for same-second collision, got %q", base, got)
	}
}
