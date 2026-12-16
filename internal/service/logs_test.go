package service

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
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

func TestLogsLinesReadsOnlyNeededTailAcrossGenerations(t *testing.T) {
	ctx := context.Background()
	m, err := New(filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	r := nameRecord("tailseek")
	if err := m.Store.Create(ctx, r.Spec); err != nil {
		t.Fatal(err)
	}
	path, _ := m.Store.Path(r.Spec.ID, "output.log")
	var b strings.Builder
	for i := 1; i <= 2000; i++ {
		b.WriteString("\x1b[36mLINE-")
		b.WriteString(strconv.Itoa(i))
		b.WriteString("\x1b[0m\n")
	}
	all := []byte(b.String())
	third := len(all) / 3
	if err := os.WriteFile(path+".1", all[:third], 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, all[third:], 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		raw  bool
		want string
	}{
		{false, "LINE-1998\nLINE-1999\nLINE-2000\n"},
		{true, "\x1b[36mLINE-1998\x1b[0m\n\x1b[36mLINE-1999\x1b[0m\n\x1b[36mLINE-2000\x1b[0m\n"},
	} {
		got, err := m.LogsLines(ctx, r.Spec.Name, tc.raw, 3)
		if err != nil || string(got) != tc.want {
			t.Fatalf("raw=%v lines=3: got %q (%v), want %q", tc.raw, got, err, tc.want)
		}
	}
	// Fewer lines than requested returns the whole retained stream.
	got, err := m.LogsLines(ctx, r.Spec.Name, false, 5000)
	if err != nil || !strings.Contains(string(got), "LINE-2000") || !strings.Contains(string(got), "LINE-1\n") {
		t.Fatalf("all retained lines missing: %d bytes (%v)", len(got), err)
	}
}

func TestLogsSkipsUnsafeArchivedGenerationAndExplainsCurrent(t *testing.T) {
	ctx := context.Background()
	m, err := New(filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	r := nameRecord("logperm")
	if err := m.Store.Create(ctx, r.Spec); err != nil {
		t.Fatal(err)
	}
	done := 0
	if err := m.Store.SaveRuntime(ctx, task.Runtime{SchemaVersion: 1, TaskID: r.Spec.ID, InstanceID: r.Spec.ID, State: task.Exited, ExitCode: &done, UpdatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	path, _ := m.Store.Path(r.Spec.ID, "output.log")
	if err := os.WriteFile(path, []byte("AAA\nBBB\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".1", []byte("OLD\n"), 0644); err != nil {
		t.Fatal(err)
	}
	got, err := m.Logs(ctx, r.Spec.Name, false, 0)
	if err != nil || string(got) != "AAA\nBBB\n" {
		t.Fatalf("logs with loose archive = %q (%v)", got, err)
	}
	var followed bytes.Buffer
	if err := m.FollowLogs(ctx, r.Spec.Name, false, 0, &followed); err != nil {
		t.Fatal(err)
	}
	if followed.String() != "AAA\nBBB\n" {
		t.Fatalf("follow with loose archive = %q", followed.String())
	}

	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	_, err = m.Logs(ctx, r.Spec.Name, false, 0)
	if ErrorCode(err) != CodePermissionDenied || !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), "0644") || !strings.Contains(err.Error(), "chmod 600") {
		t.Fatalf("unsafe current log error = %v", err)
	}
}

func logTestManager(t *testing.T, name, content string) (*Manager, task.Record, string) {
	t.Helper()
	ctx := context.Background()
	m, err := New(filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	r := nameRecord(name)
	if err := m.Store.Create(ctx, r.Spec); err != nil {
		t.Fatal(err)
	}
	done := 0
	if err := m.Store.SaveRuntime(ctx, task.Runtime{SchemaVersion: 1, TaskID: r.Spec.ID, InstanceID: r.Spec.ID, State: task.Exited, ExitCode: &done, UpdatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	path, err := m.Store.Path(r.Spec.ID, "output.log")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	return m, r, path
}

func TestLogsRejectsNegativeTailWithCode(t *testing.T) {
	m, r, _ := logTestManager(t, "negtail", "hello\n")
	if _, err := m.Logs(context.Background(), r.Spec.Name, false, -1); ErrorCode(err) != CodeInvalidRequest {
		t.Fatalf("expected invalid_request for negative tail, got %v", err)
	}
	if err := m.FollowLogs(context.Background(), r.Spec.Name, false, -1, io.Discard); ErrorCode(err) != CodeInvalidRequest {
		t.Fatalf("expected invalid_request for negative follow tail, got %v", err)
	}
}

func TestLogsTextTailDoesNotLeakEscapePayload(t *testing.T) {
	const visible = "HELLO"
	payload := strings.Repeat("X", 100) + "\x1b[31m" + visible + "\x1b[0m"
	m, r, path := logTestManager(t, "escape-tail", payload)
	ctx := context.Background()
	for tail := 1; tail <= 14; tail++ {
		got, err := m.Logs(ctx, r.Spec.Name, false, tail)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasSuffix(visible, string(got)) {
			t.Fatalf("tail %d leaked escape payload: %q", tail, got)
		}
	}
	if got, err := m.Logs(ctx, r.Spec.Name, false, 14); err != nil || string(got) != visible {
		t.Fatalf("tail 14 = %q (%v), want %q", got, err, visible)
	}

	// A DCS payload far longer than the tail window must stay suppressed too.
	dcs := strings.Repeat("X", 100) + "\x1bP" + strings.Repeat("D", 70000) + "\x1b\\" + "TAIL\n"
	if err := os.WriteFile(path, []byte(dcs), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tail := range []int{1000, len(dcs)} {
		got, err := m.Logs(ctx, r.Spec.Name, false, tail)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(got), "D") {
			t.Fatalf("tail %d leaked DCS payload (%d bytes)", tail, len(got))
		}
		if want := "TAIL\n"; tail == 1000 && string(got) != want {
			t.Fatalf("tail 1000 = %q, want %q", got, want)
		}
	}
}

func TestFollowLogsLinesZeroPrintsNoInitialLines(t *testing.T) {
	m, r, _ := logTestManager(t, "lines-zero", "old-line\nsecond\n")
	var buf bytes.Buffer
	if err := m.FollowLogsLines(context.Background(), r.Spec.Name, false, 64*1024, 0, &buf); err != nil {
		t.Fatal(err)
	}
	if buf.Len() != 0 {
		t.Fatalf("lines=0 follow printed history: %q", buf.String())
	}
	buf.Reset()
	if err := m.FollowLogsLines(context.Background(), r.Spec.Name, false, 64*1024, 1, &buf); err != nil {
		t.Fatal(err)
	}
	if buf.String() != "second\n" {
		t.Fatalf("lines=1 follow = %q", buf.String())
	}
}

type logWriterFunc func([]byte) (int, error)

func (f logWriterFunc) Write(p []byte) (int, error) { return f(p) }
