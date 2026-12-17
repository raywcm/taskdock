package terminal

import (
	"bytes"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
)

func TestPasteEndingAfterLiteralEscDoesNotCaptureNextKey(t *testing.T) {
	paste := "\x1b[200~literal\x1b\x1b[201~"
	for split := 0; split <= len(paste); split++ {
		commands := 0
		d := EscapeDecoder{Command: func(raw []byte, _ uint16) bool {
			if string(raw) == "\x1b" {
				commands++
				return true
			}
			return false
		}}
		first, handled := d.Feed([]byte(paste[:split]))
		last, done := d.Feed([]byte(paste[split:]))
		if handled || done || string(append(first, last...)) != paste || commands != 0 {
			t.Fatalf("split %d: paste changed or did not end", split)
		}
		d.Feed([]byte{0x1b})
		if output := d.FlushEscape(); len(output) != 0 || commands != 1 {
			t.Fatal("Esc after paste was forwarded")
		}
	}
}

func TestPasteStreamsUntilExactEndMarker(t *testing.T) {
	for _, payload := range []string{"", "\x1b[99", "\x1b]11;unfinished", "\x1b[201\x1b", "\x1b[200~", "中文\n\x00\xff\x11\x1b[24~"} {
		for split := 0; split <= len(ansi.BracketedPasteEnd); split++ {
			d := EscapeDecoder{
				Report:  func([]byte) bool { return true },
				Command: func([]byte, uint16) bool { t.Fatal("command inside paste"); return true },
			}
			for _, part := range []string{ansi.BracketedPasteStart, payload, ansi.BracketedPasteEnd[:split], ansi.BracketedPasteEnd[split:]} {
				got, detached := d.Feed([]byte(part))
				if detached || string(got) != part || d.PendingEscape() {
					t.Fatalf("payload %q, split %d: did not immediately forward %q: %q", payload, split, part, got)
				}
			}
			d.Report = nil
			if got, detached := d.Feed([]byte("\x11tail")); !detached || len(got) != 0 || string(d.Remaining) != "tail" {
				t.Fatalf("payload %q, split %d: did not recognize detach after paste", payload, split)
			}
		}
	}
}

func TestPasteStartsAfterPartialKey(t *testing.T) {
	for _, prefix := range []string{"\x1b[", "\x1b[1;", "\x1bO"} {
		raw := prefix + ansi.BracketedPasteStart + "\x11" + ansi.BracketedPasteEnd
		for split := 0; split <= len(raw); split++ {
			d := EscapeDecoder{}
			first, early := d.Feed([]byte(raw[:split]))
			last, done := d.Feed([]byte(raw[split:] + "\x11"))
			if early || !done || string(append(first, last...)) != raw || len(d.Remaining) != 0 {
				t.Fatalf("prefix %q, split %d: lost paste boundary", prefix, split)
			}
		}
	}
}

func TestEmbeddedCommandPreservesSwitchTypeaheadAcrossEverySplit(t *testing.T) {
	input := []byte("before\x1b[Bafter中文")
	for split := 0; split <= len(input); split++ {
		commands := 0
		d := EscapeDecoder{Command: func(raw []byte, _ uint16) bool {
			if string(raw) != "\x1b[B" {
				return false
			}
			commands++
			return true
		}}
		var output, remaining []byte
		for _, part := range [][]byte{input[:split], input[split:]} {
			if commands > 0 {
				remaining = append(remaining, part...)
				continue
			}
			data, handled := d.Feed(part)
			output = append(output, data...)
			if handled {
				remaining = append(remaining, d.Remaining...)
			}
		}
		if commands != 1 || string(output) != "before" || string(remaining) != "after中文" {
			t.Fatalf("split %d: commands=%d old=%q new=%q", split, commands, output, remaining)
		}
	}
}

func TestEmbeddedCommandsIgnorePasteAndRemovedShortcuts(t *testing.T) {
	d := EscapeDecoder{Command: func(raw []byte, _ uint16) bool {
		return string(raw) == "\x1b[B"
	}}
	input := []byte("\x02x\x1b[200~\x02\x1b[B\x1b[24~\x02d\x1b[201~")
	var output []byte
	for _, b := range input {
		data, handled := d.Feed([]byte{b})
		if handled {
			t.Fatal("paste or unknown command intercepted")
		}
		output = append(output, data...)
	}
	if !bytes.Equal(output, input) {
		t.Fatalf("literal input changed: %q", output)
	}
}

func TestCtrlEnterOnlyInterceptedByEmbeddedControl(t *testing.T) {
	for _, encoding := range []string{"\x1b[13;5u", "\x1b[13;5:1u", "\x1b[27;5;13~", "\x1b[13;69u"} {
		for split := 0; split <= len(encoding); split++ {
			d := EscapeDecoder{Command: func(_ []byte, key uint16) bool { return key == KeyCtrlEnter }}
			first, handled := d.Feed([]byte(encoding[:split]))
			if !handled {
				last, done := d.Feed([]byte(encoding[split:]))
				first, handled = append(first, last...), done
			}
			if !handled || len(first) != 0 {
				t.Fatalf("encoding %q split %d was not handled", encoding, split)
			}
		}
		d := EscapeDecoder{}
		output, handled := d.Feed([]byte(encoding))
		if handled || string(output) != encoding {
			t.Fatal("fullscreen attachment intercepted Ctrl+Enter")
		}
	}
	for _, literal := range []string{"\r", "\n", "\x1b[13;2u", "\x1b[13;5:3u", "\x1b[200~\x1b[13;5u\x1b[201~"} {
		d := EscapeDecoder{Command: func(_ []byte, key uint16) bool { return key == KeyCtrlEnter }}
		output, handled := d.Feed([]byte(literal))
		if handled || string(output) != literal {
			t.Fatalf("application input intercepted: %q", literal)
		}
	}
}

func TestEscapeAcrossReadBoundaries(t *testing.T) {
	d := EscapeDecoder{}
	first, detached := d.Feed([]byte("a\x1b[113;"))
	if detached || string(first) != "a" {
		t.Fatal("incorrect partial escape")
	}
	second, detached := d.Feed([]byte("5ux"))
	if !detached || len(second) != 0 || string(d.Remaining) != "x" {
		t.Fatal("detach or remaining input failed")
	}
}

func TestVimEscapeAndDetachCoalescedDuringStartup(t *testing.T) {
	for _, shortcut := range []string{"\x11", "\x1b[113;5u", "\x1b[24~"} {
		input := []byte("text\x1b" + shortcut + "suffix")
		for split := 0; split <= len(input); split++ {
			d := EscapeDecoder{}
			first, detached := d.Feed(input[:split])
			if !detached {
				last, done := d.Feed(input[split:])
				first, detached = append(first, last...), done
			}
			if !detached || string(first) != "text\x1b" {
				t.Fatalf("shortcut %q split %d: output=%q detached=%v", shortcut, split, first, detached)
			}
		}
	}
}

func TestOrdinaryInputUnchanged(t *testing.T) {
	input := []byte("\x03\x1b[<0;10;12M\x1b[200~中文\x1b[201~\x00\xff")
	d := EscapeDecoder{}
	var output []byte
	for _, b := range input {
		part, detach := d.Feed([]byte{b})
		if detach {
			t.Fatal("unexpected detach")
		}
		output = append(output, part...)
	}
	if !bytes.Equal(output, input) {
		t.Fatalf("input changed: %q", output)
	}
}

func TestRemovedDetachShortcutsRemainLiteral(t *testing.T) {
	for _, input := range []string{
		"\x1dd", "\x1d\x1d", "\x02", "\x1d",
	} {
		for split := 0; split <= len(input); split++ {
			d := EscapeDecoder{}
			first, detached := d.Feed([]byte(input[:split]))
			last, done := d.Feed([]byte(input[split:]))
			output := append(append(first, last...), d.Flush()...)
			if detached || done || string(output) != input {
				t.Fatalf("removed shortcut %q split %d changed to %q", input, split, output)
			}
		}
	}
}

func TestDetachKeysAtEveryReadBoundary(t *testing.T) {
	for _, key := range []string{
		"\x1b[24~", "\x1b[24;1~", "\x1b[24;1:1~", "\x1b[24;1:2~", "\x1b[24;65~",
		"\x11", "\x1b[113;5u", "\x1b[113;5:1u", "\x1b[113;5:2u", "\x1b[113;69u", "\x1b[27;5;113~",
	} {
		for split := 0; split <= len(key); split++ {
			d := EscapeDecoder{}
			out, detached := d.Feed([]byte(key[:split]))
			if !detached {
				part, done := d.Feed([]byte(key[split:]))
				out = append(out, part...)
				detached = done
			}
			if !detached || len(out) != 0 {
				t.Fatalf("key %q split %d: detached=%v output=%q", key, split, detached, out)
			}
		}
	}
}

func TestDetachDecoderPreservesOtherInput(t *testing.T) {
	for _, input := range []string{
		"\x04", "\x1b[100;5u", "\x1b[27;5;100~", // Ctrl+D without a prefix.
		"\x1b[24;2~\x1b[24;5~\x1b[24;1:3~",       // Modified/released F12.
		"\x1b[113;6u\x1b[113;5:3u\x1b[27;6;113~", // Modified/released Ctrl+Q.
		"\x1b[A\x1b[1;5D\x1b[<0;10;12M\x1b[1;2R", // Other terminal input.
		"中文🙂\x00\xff\xf0\xf1\xf2\xf3", "\x1bx", "\x1b\x1b", "\x1b",
		"\x1b[200~pasted:\x11\x1b[113;5u\x1b[24~\x02d\x02\x04\x1dd\x04\x1b[201~",
		"\x1b[" + strings.Repeat("1", 1000) + "~",
	} {
		for width := 1; width <= len(input); width++ {
			d := EscapeDecoder{}
			var output []byte
			for start := 0; start < len(input); start += width {
				part, detached := d.Feed([]byte(input[start:min(start+width, len(input))]))
				if detached {
					t.Fatalf("unexpected detach for %q", input)
				}
				output = append(output, part...)
			}
			output = append(output, d.Flush()...)
			if string(output) != input {
				t.Fatalf("changed %q to %q", input, output)
			}
		}
	}
}

func TestEscapeTimeoutAndPasteExit(t *testing.T) {
	d := EscapeDecoder{}
	if out, done := d.Feed([]byte("\x1b")); len(out) != 0 || done {
		t.Fatal("incomplete escape")
	}
	if string(d.flushEscape()) != "\x1b" || d.Flush() != nil {
		t.Fatal("standalone Esc lost")
	}
	out, done := d.Feed([]byte("[24~\x04"))
	if done || string(out) != "[24~\x04" {
		t.Fatal("expired prefix became a shortcut")
	}
	d = EscapeDecoder{}
	input := "\x1b[200~\x11\x1b[113;5u\x1b[24~\x02d\x1b[201~"
	out, done = d.Feed([]byte(input))
	if done || string(out) != input {
		t.Fatal("paste intercepted")
	}
	if _, done = d.Feed([]byte("\x1b[24~")); !done {
		t.Fatal("paste mode did not end")
	}
}

func TestNoEscapePassesAllDetachKeys(t *testing.T) {
	d := EscapeDecoder{Disable: true}
	input := "\x11\x1b[113;5u\x1b[27;5;113~\x1b[24~\x02d\x02\x04\x1dd\x04"
	out, done := d.Feed([]byte(input))
	if done || string(out) != input || d.Flush() != nil {
		t.Fatal("no-escape changed input")
	}
}

func TestEscapeBufferIsBounded(t *testing.T) {
	d := EscapeDecoder{}
	input := "\x1b[98;5u" + strings.Repeat("\x1b[98;5:3u", 1000)
	out, done := d.Feed([]byte(input))
	out = append(out, d.Flush()...)
	if done || string(out) != input {
		t.Fatal("release flood lost bytes")
	}
	if len(d.escape) > inputEscapeLimit {
		t.Fatal("unbounded input state")
	}
}

func TestCtrlBDDetachesAndForwardsOthers(t *testing.T) {
	for _, seq := range []string{"\x02d", "\x02\x04", "\x1b[98;5ud", "\x1b[98;5u\x1b[100;5u", "\x1b[98;5u\x1b[100u"} {
		for split := 0; split <= len(seq); split++ {
			d := EscapeDecoder{}
			out1, done1 := d.Feed([]byte(seq[:split]))
			out2, done2 := d.Feed([]byte(seq[split:]))
			if len(out1) != 0 || len(out2) != 0 || !(done1 || done2) {
				t.Fatalf("seq %q split %d: out=(%q,%q) done=(%v,%v)", seq, split, out1, out2, done1, done2)
			}
		}
	}
	// Ctrl+B followed by Ctrl+B forwards one Ctrl+B; Ctrl+B followed by another key forwards both.
	d := EscapeDecoder{}
	out, done := d.Feed([]byte("\x02\x02\x02x"))
	if done || string(out) != "\x02\x02x" {
		t.Fatalf("ctrl+b passthrough failed: out=%q done=%v", out, done)
	}
	// A lone Ctrl+B arms the timeout and is released by Flush instead of being
	// merged with the next key; a late 'd' stays literal rather than detaching.
	d = EscapeDecoder{}
	if out, done := d.Feed([]byte("\x02")); len(out) != 0 || done || !d.PendingEscape() {
		t.Fatalf("bare ctrl+b: out=%q done=%v pending=%v", out, done, d.PendingEscape())
	}
	if out := d.Flush(); string(out) != "\x02" || d.PendingEscape() {
		t.Fatalf("flushed ctrl+b: out=%q pending=%v", out, d.PendingEscape())
	}
	if out, done := d.Feed([]byte("d")); done || string(out) != "d" {
		t.Fatalf("late key after bare ctrl+b: out=%q done=%v", out, done)
	}
	// ForwardDetach passes Ctrl+B d through unchanged.
	fd := EscapeDecoder{ForwardDetach: true}
	out, done = fd.Feed([]byte("\x02d"))
	if done || string(out) != "\x02d" {
		t.Fatalf("ForwardDetach altered Ctrl+B d: out=%q done=%v", out, done)
	}
}

func TestCtrlBEAndF11TriggerExpandWithoutStealingCtrlE(t *testing.T) {
	for _, seq := range []string{
		"\x1b[23~", "\x1b[23;1~", "\x1b[23;1:1~", "\x1b[23;65~",
		"\x02e", "\x02E", "\x02\x05",
		"\x1b[98;5ue", "\x1b[98;5u\x1b[101u", "\x1b[98;5u\x1b[69;2u", "\x1b[98;5u\x1b[101;5u", "\x1b[98;5u\x1b[27;5;101~",
	} {
		for split := 0; split <= len(seq); split++ {
			expanded := 0
			d := EscapeDecoder{OnExpand: func() { expanded++ }}
			out1, done1 := d.Feed([]byte(seq[:split]))
			out2, done2 := d.Feed([]byte(seq[split:]))
			if len(out1) != 0 || len(out2) != 0 || done1 || done2 || expanded != 1 {
				t.Fatalf("seq %q split %d: out=(%q,%q) done=(%v,%v) expanded=%d", seq, split, out1, out2, done1, done2, expanded)
			}
		}
	}
	// Bare Ctrl+E, modified F11, pasted F11/Ctrl+B e, and ForwardDetach must pass through untouched.
	for _, literal := range []string{
		"\x05", "\x1b[101;5u", "\x1b[27;5;101~",
		"\x1b[23;2~", "\x1b[23;5~", "\x1b[23;1:3~",
		"\x02h",
		"\x1b[200~\x1b[23~\x02e\x1b[201~",
	} {
		expanded := 0
		d := EscapeDecoder{OnExpand: func() { expanded++ }}
		out, done := d.Feed([]byte(literal))
		out = append(out, d.Flush()...)
		if done || expanded != 0 || string(out) != literal {
			t.Fatalf("literal %q altered: out=%q done=%v expanded=%d", literal, out, done, expanded)
		}
	}
	expanded := 0
	fd := EscapeDecoder{ForwardDetach: true, OnExpand: func() { expanded++ }}
	out, done := fd.Feed([]byte("\x1b[23~\x02e"))
	if done || expanded != 0 || string(out) != "\x1b[23~\x02e" {
		t.Fatalf("ForwardDetach altered expand shortcuts: out=%q done=%v expanded=%d", out, done, expanded)
	}
}

func TestCtrlBTabAndLTriggerSwitchPrev(t *testing.T) {
	for _, seq := range []string{
		"\x02\t", "\x02l", "\x02L", "\x02\x0c",
		"\x1b[98;5u\t", "\x1b[98;5u\x1b[9u", "\x1b[98;5u\x1b[108u", "\x1b[98;5u\x1b[76;2u", "\x1b[98;5u\x1b[108;5u",
	} {
		for split := 0; split <= len(seq); split++ {
			switched := 0
			d := EscapeDecoder{OnSwitchPrev: func() { switched++ }}
			out1, done1 := d.Feed([]byte(seq[:split]))
			out2, done2 := d.Feed([]byte(seq[split:]))
			if len(out1) != 0 || len(out2) != 0 || !(done1 || done2) || switched != 1 {
				t.Fatalf("seq %q split %d: out=(%q,%q) done=(%v,%v) switched=%d", seq, split, out1, out2, done1, done2, switched)
			}
		}
	}
	// When OnSwitchPrev is nil (standalone attach), Ctrl+B Tab / Ctrl+B l must pass through unchanged.
	for _, seq := range []string{"\x02\t", "\x02l", "\x02\x0c"} {
		d := EscapeDecoder{}
		out, done := d.Feed([]byte(seq))
		out = append(out, d.Flush()...)
		if done || string(out) != seq {
			t.Fatalf("standalone seq %q altered: out=%q done=%v", seq, out, done)
		}
	}
}

func TestHasIncompleteEscape(t *testing.T) {
	complete := []string{
		"",
		"j",
		"\r",
		"\x1b[B",
		"\x1b[A\r",
		"\x1b[1;2B",
		"\x1b[113;5:3u",
		"\x1bOB",
		"\x1b\x1b[B",
		"\x1b]11;rgb:0000/0000/0000\x07",
		"\x1b]11;rgb:0000/0000/0000\x1b\\",
	}
	for _, s := range complete {
		if HasIncompleteEscape([]byte(s)) {
			t.Fatalf("expected complete sequence for %q", s)
		}
	}
	incomplete := []string{
		"\x1b",
		"\x1b[",
		"\x1b[1;",
		"\x1bO",
		"\x1b[B\x1b",
		"\x1b[B\x1b[",
		"\x1b\x1b",
		"\x1b]11;rgb:0000",
	}
	for _, s := range incomplete {
		if !HasIncompleteEscape([]byte(s)) {
			t.Fatalf("expected incomplete sequence for %q", s)
		}
	}
}
