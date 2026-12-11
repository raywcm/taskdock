package terminal

import (
	"bytes"
	"testing"
)

func TestParseSyncOutputProbe(t *testing.T) {
	cases := []struct {
		name    string
		input   []byte
		wantSup bool
		wantEnd bool
		wantRem []byte
	}{
		{
			name:    "iTerm2/Ghostty/WezTerm reset report + DA1",
			input:   []byte("\x1b[?2026;2$y\x1b[?62;22c"),
			wantSup: true,
			wantEnd: true,
		},
		{
			name:    "set report + DA1",
			input:   []byte("\x1b[?2026;1$y\x1b[?1;2c"),
			wantSup: true,
			wantEnd: true,
		},
		{
			name:    "unsupported report + DA1",
			input:   []byte("\x1b[?2026;0$y\x1b[?1;2c"),
			wantSup: false,
			wantEnd: true,
		},
		{
			name:    "Terminal.app ignores DECRQM and replies DA1 only",
			input:   []byte("\x1b[?1;2c"),
			wantSup: false,
			wantEnd: true,
		},
		{
			name:    "interleaved user keystrokes preserved in order",
			input:   []byte("j\x1b[?2026;2$y\x1b[B\x1b[?62;1;6c\r"),
			wantSup: true,
			wantEnd: true,
			wantRem: []byte("j\x1b[B\r"),
		},
		{
			name:    "partial DECRPM before DA1 does not finish early",
			input:   []byte("\x1b[?2026;2$y"),
			wantSup: true,
			wantEnd: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sup, done, rem := parseSyncOutputProbe(tc.input)
			if sup != tc.wantSup || done != tc.wantEnd || !bytes.Equal(rem, tc.wantRem) {
				t.Fatalf("got sup=%v done=%v rem=%q; want sup=%v done=%v rem=%q", sup, done, rem, tc.wantSup, tc.wantEnd, tc.wantRem)
			}
		})
	}
}
