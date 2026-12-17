package cli

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/raywcm/taskdock/internal/ipc"
	"github.com/raywcm/taskdock/internal/service"
	"github.com/raywcm/taskdock/internal/task"
)

func TestFormatErrorUsesStableBracketedCodes(t *testing.T) {
	cases := []struct {
		err  error
		want string
	}{
		{&service.Error{Code: service.CodeNotFound, Message: `task "x" not found`}, `[not_found] task "x" not found`},
		{&service.Error{Code: service.CodeNotRunning, Message: "session is not running"}, `[not_running] session is not running`},
		{&service.NameConflictError{Name: "work", Suggestion: "work-2"}, `[already_exists] task name "work" already exists; suggested name: "work-2"`},
		{&ipc.RemoteError{Code: "process_changed", Message: "foreground changed"}, `[process_changed] foreground changed`},
		{errors.New("plain error"), "plain error"},
	}
	for _, tc := range cases {
		if got := FormatError(tc.err); got != tc.want {
			t.Fatalf("FormatError(%v) = %q, want %q", tc.err, got, tc.want)
		}
	}
}

func TestParseStateFilter(t *testing.T) {
	f, err := parseStateFilter("", true)
	if err != nil || !f[task.Running] || len(f) != 1 {
		t.Fatalf("running shorthand: %+v %v", f, err)
	}
	f, err = parseStateFilter("running,exited", false)
	if err != nil || !f[task.Running] || !f[task.Exited] || f[task.Failed] {
		t.Fatalf("comma filter: %+v %v", f, err)
	}
	f, err = parseStateFilter("finished", false)
	if err != nil || !f[task.Exited] || !f[task.Failed] || f[task.Running] {
		t.Fatalf("finished alias: %+v %v", f, err)
	}
	f, err = parseStateFilter("active", true)
	if err != nil || len(f) != 1 || !f[task.Running] {
		t.Fatalf("running intersection with active: %+v %v", f, err)
	}
	f, err = parseStateFilter("finished", true)
	if err != nil || f == nil || len(f) != 0 {
		t.Fatalf("running intersection with finished should match nothing: %+v %v", f, err)
	}
	if f, err := parseStateFilter("", false); err != nil || f != nil {
		t.Fatalf("unset state filter: %+v %v", f, err)
	}
	if _, err := parseStateFilter(" ", false); service.ErrorCode(err) != service.CodeInvalidRequest {
		t.Fatalf("expected invalid_request for blank state filter, got %v", err)
	}
	if _, err := parseStateFilter("bogus", false); service.ErrorCode(err) != service.CodeInvalidRequest {
		t.Fatalf("expected invalid_request for unknown state, got %v", err)
	}
}

func TestParseWaitDuration(t *testing.T) {
	if d, err := parseWaitDuration("5s"); err != nil || d != 5*time.Second {
		t.Fatalf("5s: %v %v", d, err)
	}
	if d, err := parseWaitDuration("600"); err != nil || d != 600*time.Second {
		t.Fatalf("600: %v %v", d, err)
	}
	if d, err := parseWaitDuration("0.5"); err != nil || d != 500*time.Millisecond {
		t.Fatalf("0.5: %v %v", d, err)
	}
	if d, err := parseWaitDuration("1us"); err != nil || d != time.Microsecond {
		t.Fatalf("1us: %v %v", d, err)
	}
	for _, bad := range []string{"0", "-5s", "nope", "1e-10"} {
		if _, err := parseWaitDuration(bad); service.ErrorCode(err) != service.CodeInvalidRequest {
			t.Fatalf("expected invalid_request for %q, got %v", bad, err)
		}
	}
}

func TestNormalizeScreenTextStripsANSIAndTrailingBlanks(t *testing.T) {
	got := normalizeScreenText([]string{"\x1b[32mhello\x1b[0m   ", "world\t", "   ", ""})
	if got != "hello\nworld" {
		t.Fatalf("got %q, want %q", got, "hello\nworld")
	}
}

func TestCreateRejectsMissingWorkingDirAndMalformedNames(t *testing.T) {
	m, err := service.New(filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	// #12: missing working directory must fail up front without creating a Failed task.
	if _, _, err := m.CreateWindowWithPolicy(ctx, "nocwd", "", []string{"/bin/sh"}, "/nonexistent-tdock-dir-xyz", task.Size{Rows: 24, Cols: 80}, false, service.IfExistsCreate); service.ErrorCode(err) != service.CodeInvalidRequest {
		t.Fatalf("expected invalid_request for missing dir, got %v", err)
	}
	records, err := m.Store.List(ctx)
	if err != nil || len(records) != 0 {
		t.Fatalf("missing dir must not leave a Failed task in catalog: len=%d err=%v", len(records), err)
	}
	// #10: reject malformed slash/traversal names.
	for _, bad := range []string{"/", "/a", "a//b", "../x", "../../x", "a/../b", "..", "."} {
		if _, _, err := m.CreateWindowWithPolicy(ctx, bad, "", []string{"/bin/sh"}, t.TempDir(), task.Size{Rows: 24, Cols: 80}, false, service.IfExistsCreate); service.ErrorCode(err) != service.CodeInvalidRequest {
			t.Fatalf("expected invalid_request for malformed name %q, got %v", bad, err)
		}
	}
}
