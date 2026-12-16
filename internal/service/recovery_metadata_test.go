package service

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/raywcm/taskdock/internal/task"
)

func TestRecoverMarksUnreadableDeadTaskFailed(t *testing.T) {
	ctx := context.Background()
	m, err := New(filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	id, err := task.NewID()
	if err != nil {
		t.Fatal(err)
	}
	spec := task.Spec{SchemaVersion: 1, ID: id, Name: "corrupt", Command: []string{"/bin/sh"}, Dir: "/tmp", CreatedAt: time.Now(), Size: task.Size{Rows: 24, Cols: 80}}
	if err := m.Store.Create(ctx, spec); err != nil {
		t.Fatal(err)
	}
	runtimePath, err := m.Store.Path(id, "runtime.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(runtimePath, []byte(`{"schema_version":1,"task_id":`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Resolve(ctx, string(id)); ErrorCode(err) != CodeInvalidMetadata || !strings.Contains(err.Error(), runtimePath) {
		t.Fatalf("resolve corrupt runtime error = %v", err)
	}
	if err := m.Recover(ctx, string(id)); err != nil {
		t.Fatalf("recover: %v", err)
	}
	r, err := m.Store.Load(ctx, id)
	if err != nil || r.Runtime == nil || r.Runtime.State != task.Failed {
		t.Fatalf("recovered record = %+v (%v)", r.Runtime, err)
	}
	if err := m.Delete(ctx, string(id)); err != nil {
		t.Fatalf("delete after recover: %v", err)
	}
}
