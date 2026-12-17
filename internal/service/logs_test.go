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

func TestLogsAndFollowReadArchivedOnlyGenerations(t *testing.T) {
	m, r, path := logTestManager(t, "archive-only", "")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".2", []byte("ARCH2\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".1", []byte("ARCH1\n"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, tail := range []int{0, 6, 100} {
		all := []byte("ARCH2\nARCH1\n")
		want := all
		if tail > 0 && tail < len(all) {
			want = all[len(all)-tail:]
		}
		got, err := m.Logs(ctx, r.Spec.Name, true, tail)
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("Logs archived-only tail %d = %q (%v), want %q", tail, got, err, want)
		}
	}
	var followed bytes.Buffer
	if err := m.FollowLogs(ctx, r.Spec.Name, true, 0, &followed); err != nil {
		t.Fatal(err)
	}
	if followed.String() != "ARCH2\nARCH1\n" {
		t.Fatalf("FollowLogs archived-only = %q", followed.String())
	}
}

func TestLogsAndFollowBridgeMissingArchivedSlot(t *testing.T) {
	m, r, path := logTestManager(t, "archive-gap", "CUR\n")
	if err := os.WriteFile(path+".2", []byte("OLD2\n"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	got, err := m.Logs(ctx, r.Spec.Name, true, 0)
	if err != nil || string(got) != "OLD2\nCUR\n" {
		t.Fatalf("Logs across missing .1 = %q (%v)", got, err)
	}
	var followed bytes.Buffer
	if err := m.FollowLogs(ctx, r.Spec.Name, true, 0, &followed); err != nil {
		t.Fatal(err)
	}
	if followed.String() != "OLD2\nCUR\n" {
		t.Fatalf("FollowLogs across missing .1 = %q", followed.String())
	}
}

func TestLogsAndFollowSkipUnreadableArchivedGeneration(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses file permission checks")
	}
	m, r, path := logTestManager(t, "archive-unreadable", "CUR\n")
	if err := os.WriteFile(path+".2", []byte("OLD2\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".1", []byte("SECRET\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path+".1", 0000); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	got, err := m.Logs(ctx, r.Spec.Name, true, 0)
	if err != nil || string(got) != "OLD2\nCUR\n" {
		t.Fatalf("Logs with unreadable .1 = %q (%v)", got, err)
	}
	var followed bytes.Buffer
	if err := m.FollowLogs(ctx, r.Spec.Name, true, 0, &followed); err != nil {
		t.Fatal(err)
	}
	if followed.String() != "OLD2\nCUR\n" {
		t.Fatalf("FollowLogs with unreadable .1 = %q", followed.String())
	}
}

func TestFollowDetectsInPlaceTruncation(t *testing.T) {
	for _, tc := range []struct {
		name     string
		initial  string
		replaced string
		raw      bool
		want     string
	}{
		{name: "raw", initial: "0123456789", replaced: "NEW\n", raw: true, want: "0123456789NEW\n"},
		{name: "text", initial: "\x1b[31mOLD\x1b[0m\n\x1b]0;long-title-padding", replaced: "\x1b[32mNEW\x1b[0m\n", raw: false, want: "OLD\nNEW\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, r, path := logTestManager(t, "truncate-"+tc.name, tc.initial)
			var got bytes.Buffer
			mutated := false
			w := logWriterFunc(func(b []byte) (int, error) {
				n, err := got.Write(b)
				if mutated || got.Len() == 0 {
					return n, err
				}
				mutated = true
				f, openErr := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0600)
				if openErr != nil {
					return n, openErr
				}
				if _, writeErr := f.WriteString(tc.replaced); writeErr != nil {
					f.Close()
					return n, writeErr
				}
				if closeErr := f.Close(); closeErr != nil {
					return n, closeErr
				}
				return n, err
			})
			if err := m.FollowLogs(context.Background(), r.Spec.Name, tc.raw, 0, w); err != nil {
				t.Fatal(err)
			}
			if got.String() != tc.want {
				t.Fatalf("FollowLogs after truncation = %q, want %q", got.String(), tc.want)
			}
		})
	}
}

func TestFollowKeepsActiveDescriptorAcrossExternalReplacement(t *testing.T) {
	for _, tc := range []struct {
		name   string
		want   string
		mutate func(oldPath string) error
	}{
		{
			name: "rename",
			want: "GEN1\nGEN2\n",
			mutate: func(path string) error {
				if err := os.Rename(path, path+".old"); err != nil {
					return err
				}
				if err := os.WriteFile(path, []byte("EXTERNAL\n"), 0600); err != nil {
					return err
				}
				f, err := os.OpenFile(path+".old", os.O_WRONLY|os.O_APPEND, 0600)
				if err != nil {
					return err
				}
				_, err = f.WriteString("GEN2\n")
				if closeErr := f.Close(); err == nil {
					err = closeErr
				}
				return err
			},
		},
		{
			name: "delete-recreate",
			want: "GEN1\nEXTERNAL\n",
			mutate: func(path string) error {
				if err := os.Remove(path); err != nil {
					return err
				}
				return os.WriteFile(path, []byte("EXTERNAL\n"), 0600)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, r, path := logTestManager(t, "external-"+tc.name, "GEN1\n")
			var got bytes.Buffer
			mutated := false
			w := logWriterFunc(func(b []byte) (int, error) {
				n, err := got.Write(b)
				if mutated || got.Len() == 0 {
					return n, err
				}
				mutated = true
				if mutateErr := tc.mutate(path); mutateErr != nil {
					return n, mutateErr
				}
				return n, err
			})
			if err := m.FollowLogs(context.Background(), r.Spec.Name, true, 0, w); err != nil {
				t.Fatal(err)
			}
			if got.String() != tc.want {
				t.Fatalf("FollowLogs after external %s = %q, want %q", tc.name, got.String(), tc.want)
			}
		})
	}
}

func TestFollowDeleteRecreateWithArchivesDoesNotReplayHistory(t *testing.T) {
	m, r, path := logTestManager(t, "external-delete-archives", "GEN1\n")
	old := time.Now().Add(-time.Hour)
	for name, content := range map[string]string{path + ".2": "OLD2\n", path + ".1": "OLD1\n"} {
		if err := os.WriteFile(name, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(name, old, old); err != nil {
			t.Fatal(err)
		}
	}
	var got bytes.Buffer
	mutated := false
	w := logWriterFunc(func(b []byte) (int, error) {
		n, err := got.Write(b)
		if mutated || got.Len() == 0 {
			return n, err
		}
		mutated = true
		if err := os.Remove(path); err != nil {
			return n, err
		}
		if err := os.WriteFile(path, []byte("EXTERNAL\n"), 0600); err != nil {
			return n, err
		}
		return n, err
	})
	if err := m.FollowLogs(context.Background(), r.Spec.Name, true, 0, w); err != nil {
		t.Fatal(err)
	}
	if got.String() != "OLD2\nOLD1\nGEN1\nEXTERNAL\n" {
		t.Fatalf("FollowLogs after delete/recreate with archives = %q", got.String())
	}
}

func TestFollowAdvancesPastChmodZeroArchiveAfterRotation(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses file permission checks")
	}
	m, r, path := logTestManager(t, "rotate-perm", "GEN1\n")
	t.Cleanup(func() { _ = os.Chmod(path+".1", 0600) })
	var got bytes.Buffer
	mutated := false
	w := logWriterFunc(func(b []byte) (int, error) {
		n, err := got.Write(b)
		if mutated || got.Len() == 0 {
			return n, err
		}
		mutated = true
		if err := os.Chmod(path, 0000); err != nil {
			return n, err
		}
		if err := os.Rename(path, path+".1"); err != nil {
			return n, err
		}
		if err := os.WriteFile(path, []byte("GEN2\n"), 0600); err != nil {
			return n, err
		}
		return n, err
	})
	if err := m.FollowLogs(context.Background(), r.Spec.Name, true, 0, w); err != nil {
		t.Fatal(err)
	}
	if got.String() != "GEN1\nGEN2\n" {
		t.Fatalf("FollowLogs across chmod 000 archive = %q", got.String())
	}
}
