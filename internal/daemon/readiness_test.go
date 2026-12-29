package daemon

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/raywcm/taskdock/internal/store"
	"github.com/raywcm/taskdock/internal/task"
)

func TestRunStopsTaskWhenReadinessCannotBeDelivered(t *testing.T) {
	runtimeDir, err := os.MkdirTemp("/tmp", "tdock-d-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(runtimeDir)
	if err := os.Chmod(runtimeDir, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_RUNTIME_DIR", runtimeDir)
	t.Setenv("TMPDIR", runtimeDir)

	state := filepath.Join(t.TempDir(), "state")
	repo, err := store.Open(state)
	if err != nil {
		t.Fatal(err)
	}
	id, err := task.NewID()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	spec := task.Spec{
		SchemaVersion: 1,
		ID:            id,
		Name:          "readiness-abort",
		Command:       []string{"/bin/sleep", "30"},
		Dir:           dir,
		CreatedAt:     time.Now().UTC(),
		Size:          task.Size{Rows: 24, Cols: 80},
	}
	if err := repo.Create(context.Background(), spec); err != nil {
		t.Fatal(err)
	}

	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	_ = read.Close()

	done := make(chan error, 1)
	go func() { done <- Run(context.Background(), state, id, write) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run after abandoned readiness: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("broker stayed alive after its readiness writer was closed")
	}
	record, err := repo.Load(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if record.Runtime == nil || record.Runtime.State != task.Exited {
		t.Fatalf("abandoned broker left runtime %+v, want exited", record.Runtime)
	}
}
