package service

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/raywcm/taskdock/internal/task"
)

func TestLogTailKeepsExactRawBytesAcrossRotationBoundary(t *testing.T) {
	ctx := context.Background()
	m, err := New(filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	r := nameRecord("logs")
	if err := m.Store.Create(ctx, r.Spec); err != nil {
		t.Fatal(err)
	}
	data := []byte("old世\x1b[31mnew\x1b[0m")
	path, _ := m.Store.Path(r.Spec.ID, "output.log")
	const boundary = 4 // The log rotated midway through a UTF-8 character.
	if err := os.WriteFile(path+".1", data[:boundary], 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data[boundary:], 0600); err != nil {
		t.Fatal(err)
	}
	for tail := 0; tail <= len(data)+1; tail++ {
		want := data
		if tail > 0 {
			want = data[max(0, len(data)-tail):]
		}
		got, err := m.Logs(ctx, r.Spec.Name, true, tail)
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("raw tail %d: got %q, want %q (%v)", tail, got, want, err)
		}
	}
	got, err := m.Logs(ctx, r.Spec.Name, false, len(data)-boundary)
	if err != nil || string(got) != "new" {
		t.Fatalf("plain text tail: got %q (%v)", got, err)
	}
}

func TestFollowStartsWithSameRetainedTailAsLogs(t *testing.T) {
	ctx := context.Background()
	m, err := New(filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	r := nameRecord("finished")
	if err := m.Store.Create(ctx, r.Spec); err != nil {
		t.Fatal(err)
	}
	done := 0
	if err := m.Store.SaveRuntime(ctx, task.Runtime{SchemaVersion: 1, TaskID: r.Spec.ID, InstanceID: r.Spec.ID, State: task.Exited, ExitCode: &done, UpdatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	path, _ := m.Store.Path(r.Spec.ID, "output.log")
	for file, contents := range map[string]string{path + ".1": "older-世", path: "界-tail"} {
		if err := os.WriteFile(file, []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, raw := range []bool{true, false} {
		for tail := 0; tail <= 18; tail++ {
			want, err := m.Logs(ctx, r.Spec.Name, raw, tail)
			if err != nil {
				t.Fatal(err)
			}
			var got bytes.Buffer
			if err := m.FollowLogs(ctx, r.Spec.Name, raw, tail, &got); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(want, got.Bytes()) {
				t.Fatalf("raw %t tail %d: got %q, want %q", raw, tail, got.Bytes(), want)
			}
		}
	}
}

// Rotate twice while the follower is writing its initial snapshot. The middle
// generation is still retained on disk when the follower resumes.
func TestFollowDrainsStillRetainedIntermediateLog(t *testing.T) {
	ctx := context.Background()
	m, err := New(filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	r := nameRecord("rapid")
	if err := m.Store.Create(ctx, r.Spec); err != nil {
		t.Fatal(err)
	}
	done := 0
	if err := m.Store.SaveRuntime(ctx, task.Runtime{SchemaVersion: 1, TaskID: r.Spec.ID, InstanceID: r.Spec.ID, State: task.Exited, ExitCode: &done, UpdatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	path, _ := m.Store.Path(r.Spec.ID, "output.log")
	if err := os.WriteFile(path, []byte("first"), 0600); err != nil {
		t.Fatal(err)
	}
	var got bytes.Buffer
	w := logWriterFunc(func(b []byte) (int, error) {
		if got.Len() == 0 {
			for _, s := range []string{"-middle", "-last"} {
				if err := os.Rename(path, path+".1"); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(s), 0600); err != nil {
					t.Fatal(err)
				}
			}
		}
		return got.Write(b)
	})
	if err := m.FollowLogs(ctx, r.Spec.Name, true, 0, w); err != nil {
		t.Fatal(err)
	}
	if got.String() != "first-middle-last" {
		t.Fatal(got.String())
	}
}

func TestLogsAndFollowAcrossFourGenerations(t *testing.T) {
	ctx := context.Background()
	m, err := New(filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	r := nameRecord("fourgen")
	if err := m.Store.Create(ctx, r.Spec); err != nil {
		t.Fatal(err)
	}
	done := 0
	if err := m.Store.SaveRuntime(ctx, task.Runtime{SchemaVersion: 1, TaskID: r.Spec.ID, InstanceID: r.Spec.ID, State: task.Exited, ExitCode: &done, UpdatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	path, _ := m.Store.Path(r.Spec.ID, "output.log")
	files := map[string]string{
		path + ".3": "gen1-",
		path + ".2": "gen2-",
		path + ".1": "gen3-",
		path:        "gen4",
	}
	for p, content := range files {
		if err := os.WriteFile(p, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	got, err := m.Logs(ctx, r.Spec.Name, true, 0)
	if err != nil || string(got) != "gen1-gen2-gen3-gen4" {
		t.Fatalf("Logs 4-gen = %q err=%v", got, err)
	}
	var followed bytes.Buffer
	if err := m.FollowLogs(ctx, r.Spec.Name, true, 0, &followed); err != nil {
		t.Fatal(err)
	}
	if followed.String() != "gen1-gen2-gen3-gen4" {
		t.Fatalf("FollowLogs 4-gen = %q", followed.String())
	}
}

type logWriterFunc func([]byte) (int, error)

func (f logWriterFunc) Write(p []byte) (int, error) { return f(p) }
