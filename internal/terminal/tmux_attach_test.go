package terminal

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestResolveAttachTargetUsesSessionIDsForColonNames(t *testing.T) {
	dir := t.TempDir()
	script := "#!/bin/sh\nif [ \"$1\" = \"list-sessions\" ]; then\n  printf '%s\\n' '$1|a:b' '$2|plain'\n  exit 0\nfi\nexit 1\n"
	if err := os.WriteFile(filepath.Join(dir, "tmux"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	ctx := context.Background()
	for _, tc := range []struct {
		target, session, window string
	}{
		{"a:b", "$1", ""},
		{"a:b:0", "$1", "$1:0"},
		{"plain:1", "$2", "$2:1"},
		{"x:1", "=x", "=x:1"},
	} {
		session, window := resolveAttachTarget(ctx, nil, tc.target)
		if session != tc.session || window != tc.window {
			t.Fatalf("resolve %q = (%q, %q), want (%q, %q)", tc.target, session, window, tc.session, tc.window)
		}
	}
}
