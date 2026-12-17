package service

import (
	"context"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/raywcm/taskdock/internal/task"
)

func TestAbortLaunchRecordsFailureWhenBrokerExits(t *testing.T) {
	cases := []struct {
		name    string
		runtime bool
	}{
		{name: "mid-startup"},
		{name: "before-runtime-saved"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m, err := New(filepath.Join(t.TempDir(), "state"))
			if err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			id, err := task.NewID()
			if err != nil {
				t.Fatal(err)
			}
			spec := task.Spec{
				SchemaVersion: 1,
				ID:            id,
				Name:          "abort-" + tc.name,
				Command:       []string{"/bin/sleep", "30"},
				Dir:           t.TempDir(),
				CreatedAt:     time.Now().UTC(),
				Size:          task.Size{Rows: 24, Cols: 80},
			}
			if err := m.Store.Create(ctx, spec); err != nil {
				t.Fatal(err)
			}
			if tc.runtime {
				instance, err := task.NewID()
				if err != nil {
					t.Fatal(err)
				}
				now := time.Now().UTC()
				started := now
				if err := m.Store.SaveRuntime(ctx, task.Runtime{
					SchemaVersion: task.SchemaVersion,
					TaskID:        id,
					InstanceID:    instance,
					State:         task.Starting,
					ChildPID:      12345,
					StartedAt:     &started,
					UpdatedAt:     now,
				}); err != nil {
					t.Fatal(err)
				}
			}
			cmd := exec.Command("/bin/sleep", "30")
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			exited := make(chan struct{})
			go func() {
				_ = cmd.Wait()
				close(exited)
			}()
			if err := m.abortLaunch(cmd, id, exited); err != nil {
				t.Fatalf("abortLaunch: %v", err)
			}
			record, err := m.Store.Load(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if record.Runtime == nil || record.Runtime.State != task.Failed {
				t.Fatalf("runtime after aborted launch = %+v, want failed", record.Runtime)
			}
			if !strings.Contains(record.Runtime.Error, "interrupted") || record.Runtime.FinishedAt == nil {
				t.Fatalf("aborted runtime missing failure details: %+v", record.Runtime)
			}
		})
	}
}
