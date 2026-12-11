package service

import (
	"testing"
)

func TestParseTmuxSessions(t *testing.T) {
	raw := "$1\tbeta\t1700000200\t2\t1\t1700000500\tvim\t/tmp/beta\n$0\talpha\t1700000100\t1\t0\t1700000300\tzsh\t/tmp/alpha\n"
	got := parseTmuxSessions(raw)
	if len(got) != 2 {
		t.Fatalf("expected 2 tmux sessions, got %+v", got)
	}
	if got[0].Name != "alpha" || got[0].Command != "zsh" || got[0].Dir != "/tmp/alpha" {
		t.Fatalf("unexpected first tmux session: %+v", got[0])
	}
	if got[1].Name != "beta" || got[1].Windows != 2 || got[1].Attached != 1 || got[1].Command != "vim" {
		t.Fatalf("unexpected second tmux session: %+v", got[1])
	}
}

func TestParseTmuxWindows(t *testing.T) {
	raw := "beta\t2\tlogs\t0\ttail\t/var/log\t1700000600\nbeta\t0\tzsh\t1\tzsh\t/tmp/beta\t1700000500\n"
	got := parseTmuxWindows(raw)
	wins := got["beta"]
	if len(wins) != 2 || wins[0].Index != 0 || wins[0].Name != "zsh" || !wins[0].Active || wins[1].Index != 2 || wins[1].Name != "logs" || wins[1].Command != "tail" {
		t.Fatalf("unexpected tmux windows: %+v", wins)
	}
}
