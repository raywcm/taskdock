package service

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestResolveTmuxTargetUsesSessionIDsForColonNames(t *testing.T) {
	dir := t.TempDir()
	script := "#!/bin/sh\nif [ \"$1\" = \"list-sessions\" ]; then\n  printf '%s\\n' '$1|a:b' '$2|plain'\n  exit 0\nfi\nexit 1\n"
	if err := os.WriteFile(filepath.Join(dir, "tmux"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	ctx := context.Background()
	for _, tc := range []struct {
		target      string
		exact       string
		sessionOnly bool
	}{
		{"a:b", "$1", true},
		{"a:b:0", "$1:0", false},
		{"plain:1", "$2:1", false},
		{"missing", "=missing", true},
	} {
		got, err := resolveTmuxTarget(ctx, tc.target)
		if err != nil || got.exact != tc.exact || got.sessionOnly != tc.sessionOnly {
			t.Fatalf("resolve %q = %+v (%v), want %q sessionOnly=%v", tc.target, got, err, tc.exact, tc.sessionOnly)
		}
	}
}

func TestParseTmuxSessions(t *testing.T) {
	raw := `$1|beta\ s|1700000200|2|1|1700000500|vi\ m|/tmp/beta\ dir|4242|beta\ title
$0|alpha|1700000100|1|0|1700000300|zsh|/tmp/alpha|100|
`
	got := parseTmuxSessions(raw)
	if len(got) != 2 {
		t.Fatalf("expected 2 tmux sessions, got %+v", got)
	}
	if got[0].Name != "alpha" || got[0].Command != "zsh" || got[0].Dir != "/tmp/alpha" || got[0].PanePID != 100 || got[0].PaneTitle != "" {
		t.Fatalf("unexpected first tmux session: %+v", got[0])
	}
	if got[1].Name != "beta s" || got[1].Windows != 2 || got[1].Attached != 1 || got[1].Command != "vi m" || got[1].Dir != "/tmp/beta dir" || got[1].PanePID != 4242 || got[1].PaneTitle != "beta title" {
		t.Fatalf("unexpected second tmux session: %+v", got[1])
	}
}

func TestParseTmuxWindows(t *testing.T) {
	raw := `beta|2|logs|0|tail|/var/log|1700000600|200|win\ two
beta|0|zsh|1|zsh|/tmp/beta|1700000500|100|
`
	got := parseTmuxWindows(raw)
	wins := got["beta"]
	if len(wins) != 2 || wins[0].Index != 0 || wins[0].Name != "zsh" || !wins[0].Active || wins[0].PanePID != 100 || wins[1].Index != 2 || wins[1].Name != "logs" || wins[1].Command != "tail" || wins[1].PaneTitle != "win two" {
		t.Fatalf("unexpected tmux windows: %+v", wins)
	}
}

func TestSplitTmuxFields(t *testing.T) {
	got := splitTmuxFields(`a\|b|c\\d|e\ f||`)
	want := []string{"a|b", `c\d`, "e f", "", ""}
	if len(got) != len(want) {
		t.Fatalf("expected %d fields, got %d: %q", len(want), len(got), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("field %d: expected %q, got %q", i, want[i], got[i])
		}
	}
}
