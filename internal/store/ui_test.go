package store

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/raywcm/taskdock/internal/task"
)

func TestUIStateCollapsePersistenceRoundTrip(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	// Missing file returns empty defaults without error.
	initial, err := s.LoadUIState()
	if err != nil || len(initial.Collapsed) != 0 {
		t.Fatalf("initial LoadUIState = (%+v, %v)", initial, err)
	}
	want := map[task.ID]bool{
		"group:agents": true,
		"tmux:work":    true,
		"group:empty":  false,
	}
	if err := s.SaveUIState(ctx, want); err != nil {
		t.Fatal(err)
	}
	loaded, err := s.LoadUIState()
	if err != nil {
		t.Fatal(err)
	}
	got := loaded.CollapsedMap()
	if !got["group:agents"] || !got["tmux:work"] || got["group:empty"] || len(got) != 2 {
		t.Fatalf("collapsed round-trip mismatch: %+v", got)
	}
}
