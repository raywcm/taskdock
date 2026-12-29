package vtscreen

import (
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
)

func TestTerminalSoftWrapAndWideCJKReflow(t *testing.T) {
	t.Run("ASCII soft wrap preserves trailing spaces across wrap", func(t *testing.T) {
		var sb []ScrollbackLine
		term := NewTerminal(10, 4, func(line ScrollbackLine) { sb = append(sb, line) }, nil, nil)
		// "hello wor " (10 cols, ends with space!) + "ld!" wraps onto row 1.
		term.Write([]byte("hello wor ld!\r\nnext"))

		r0 := term.RenderMainRow(0)
		r1 := term.RenderMainRow(1)
		r2 := term.RenderMainRow(2)
		if !r0.Wrapped || r0.Text != "hello wor " {
			t.Fatalf("row 0 = %+v, want wrapped 'hello wor '", r0)
		}
		if r1.Wrapped || r1.Text != "ld!" {
			t.Fatalf("row 1 = %+v, want unwrapped 'ld!'", r1)
		}
		if r2.Wrapped || r2.Text != "next" {
			t.Fatalf("row 2 = %+v, want unwrapped 'next'", r2)
		}

		// Widen to 40 cols: rows 0+1 must reflow into a single line with space intact.
		term.Resize(40, 4)
		got0 := term.RenderMainRow(0)
		got1 := term.RenderMainRow(1)
		if got0.Wrapped || got0.Text != "hello wor ld!" {
			t.Fatalf("widened row 0 = %+v, want 'hello wor ld!'", got0)
		}
		if got1.Wrapped || got1.Text != "next" {
			t.Fatalf("widened row 1 = %+v, want 'next'", got1)
		}
		if len(sb) != 0 {
			t.Fatalf("unexpected scrollback: %+v", sb)
		}
	})

	t.Run("Chinese wide chars wrap cleanly at even and odd widths", func(t *testing.T) {
		text := "你好世界和平共处测试文本"
		for _, cols := range []int{10, 11} {
			term := NewTerminal(cols, 6, nil, nil, nil)
			term.Write([]byte(text))
			var joined strings.Builder
			for y := 0; y < term.Height(); y++ {
				row := term.RenderMainRow(y)
				joined.WriteString(row.Text)
			}
			if joined.String() != text {
				t.Fatalf("cols=%d before resize: got %q, want %q", cols, joined.String(), text)
			}

			// Widen so the whole string fits on one row with zero lost chars or phantom spaces.
			term.Resize(40, 6)
			got := term.RenderMainRow(0)
			if got.Wrapped || got.Text != text {
				t.Fatalf("cols=%d after widen: got %+v, want %q", cols, got, text)
			}
			// Narrow back to odd width and widen again: lossless round-trip.
			term.Resize(9, 6)
			term.Resize(40, 6)
			got2 := term.RenderMainRow(0)
			if got2.Wrapped || got2.Text != text {
				t.Fatalf("cols=%d after shrink+widen: got %+v, want %q", cols, got2, text)
			}
		}
	})
}

func TestTerminalReflowTracksCursorAndScrollbackOverflow(t *testing.T) {
	var sb []ScrollbackLine
	term := NewTerminal(20, 4, func(line ScrollbackLine) { sb = append(sb, line) }, nil, nil)
	term.Write([]byte("0123456789abcdefghij\r\n"))
	term.Write([]byte("prompt> "))
	x, y := term.CursorPosition()
	if x != 8 || y != 1 {
		t.Fatalf("initial cursor=(%d,%d), want (8,1)", x, y)
	}

	// Narrow to 6 cols: first 20-char line wraps into 4 rows, pushing top rows
	// into scrollback with Wrapped=true while keeping prompt visible with cursor.
	term.Resize(6, 4)
	if len(sb) == 0 {
		t.Fatal("expected top wrapped rows to overflow into scrollback on narrow")
	}
	var rebuilt strings.Builder
	for _, line := range sb {
		rebuilt.WriteString(line.Text)
		if !line.Wrapped {
			rebuilt.WriteByte('\n')
		}
	}
	for rowY := 0; rowY < term.Height(); rowY++ {
		r := term.RenderMainRow(rowY)
		rebuilt.WriteString(r.Text)
		if !r.Wrapped {
			rebuilt.WriteByte('\n')
		}
	}
	if !strings.Contains(rebuilt.String(), "0123456789abcdefghij\n") {
		t.Fatalf("expected unbroken logical line across scrollback+viewport, got %q", rebuilt.String())
	}
	if !strings.Contains(rebuilt.String(), "prompt>") {
		t.Fatalf("expected prompt preserved after narrow, got %q", rebuilt.String())
	}
	x, y = term.CursorPosition()
	// "prompt> " at width 6: "prompt" (6 cols, wrapped) + "> " (cursor at col 2).
	if x != 2 {
		t.Fatalf("expected cursor at col 2 after '> ' wrap, got (%d,%d)", x, y)
	}
}

func TestTerminalControlStringsAndED2(t *testing.T) {
	var cleared, brokeWrap bool
	var sb []ScrollbackLine
	term := NewTerminal(40, 4,
		func(line ScrollbackLine) { sb = append(sb, line) },
		func() { cleared = true; sb = nil },
		func() { brokeWrap = true },
	)

	// Control strings with UTF-8 must not print to screen.
	for _, seq := range []string{
		"\x1b]0;查看5090当前训练状态\a",
		"\x1bPq✳ hidden\x1b\\",
		"\x1b_G日本✳ hidden\x1b\\",
		"\x1bX日本✳ hidden\x1b\\",
		"\x1b^日本✳ hidden\x9c",
	} {
		term.Write([]byte("\x1b[2J\x1b[H"))
		for _, b := range []byte("before" + seq + "after") {
			term.Write([]byte{b})
		}
		got := ansi.Strip(term.RenderMainRow(0).Text)
		if got != "beforeafter" {
			t.Fatalf("control string %q leaked: %q", seq, got)
		}
	}
	if !brokeWrap {
		t.Fatal("expected ED 2 to break scrollback wrap continuation")
	}
	if len(sb) != 0 {
		t.Fatalf("ED 2 must not push frames into scrollback, got %d lines", len(sb))
	}

	// Alt screen must not disturb main screen content.
	term.Write([]byte("\x1b[2J\x1b[HMAIN-LINE"))
	term.Write([]byte("\x1b[?1049h\x1b[2;3HALT-TEXT"))
	if !term.IsAltScreen() {
		t.Fatal("expected alt screen active")
	}
	altRow, ok := term.RenderRowTrimmed(1)
	if !ok || !strings.Contains(altRow, "ALT-TEXT") {
		t.Fatalf("expected ALT-TEXT on alt screen row 1, got ok=%v row=%q", ok, altRow)
	}
	term.Write([]byte("\x1b[?1049l"))
	if term.IsAltScreen() {
		t.Fatal("expected main screen restored")
	}
	if got := term.RenderMainRow(0).Text; got != "MAIN-LINE" {
		t.Fatalf("expected MAIN-LINE restored, got %q", got)
	}

	term.Write([]byte("\x1b[3J"))
	if !cleared {
		t.Fatal("expected ED 3 to invoke onClearScrollback")
	}
}

func TestTerminalPreservesOSC8HyperlinksAcrossWrapAndReflow(t *testing.T) {
	longURL := "https://accounts.google.com/o/oauth2/v2/auth?client_id=1234567890&redirect_uri=http://localhost:8080/callback&response_type=code&scope=openid%20email"
	term := NewTerminal(40, 8, nil, nil, nil)
	term.Write([]byte("\x1b]8;id=login;" + longURL + "\x1b\\" + longURL + "\x1b]8;;\x1b\\\r\nplain"))

	r0 := term.RenderMainRow(0)
	r1 := term.RenderMainRow(1)
	if !r0.Wrapped || !strings.Contains(r0.Text, "\x1b]8;id=login;"+longURL+"\x1b\\") || !strings.HasSuffix(r0.Text, "\x1b]8;;\x1b\\") {
		t.Fatalf("row 0 lost OSC 8 hyperlink or wrap: %+v", r0)
	}
	if !strings.Contains(r1.Text, "\x1b]8;id=login;"+longURL+"\x1b\\") {
		t.Fatalf("row 1 continuation lost OSC 8 hyperlink: %+v", r1)
	}
	// Plain line after closing OSC 8 must not carry the link.
	for y := 0; y < 8; y++ {
		row := term.RenderMainRow(y)
		if strings.Contains(row.Text, "plain") && strings.Contains(row.Text, "\x1b]8;") {
			t.Fatalf("plain line leaked OSC 8 hyperlink: %q", row.Text)
		}
	}

	// Widening reflows the linked URL onto a single continuous row preserving OSC 8.
	term.Resize(200, 8)
	wide := term.RenderMainRow(0)
	if wide.Wrapped {
		t.Fatalf("widened URL should no longer wrap: %+v", wide)
	}
	want := "\x1b]8;id=login;" + longURL + "\x1b\\" + longURL + "\x1b]8;;\x1b\\"
	if wide.Text != want {
		t.Fatalf("widened OSC 8 row mismatch:\ngot:  %q\nwant: %q", wide.Text, want)
	}
}

func TestTerminalStickyFooterDECSTBMPreservesScrollbackAndDLDoesNot(t *testing.T) {
	var sb []ScrollbackLine
	term := NewTerminal(40, 8, func(line ScrollbackLine) { sb = append(sb, line) }, nil, nil)

	// Draw sticky footer on rows 6..8, then restrict scroll region to rows 1..5.
	term.Write([]byte("\x1b[6;1HPROMPT> \x1b[7;1H--------\x1b[8;1HSTATUS-BAR"))
	term.Write([]byte("\x1b[1;5r\x1b[1;1H"))
	top, bottom := term.ScrollRegion()
	if top != 0 || bottom != 4 {
		t.Fatalf("scroll region = (%d,%d), want (0,4)", top, bottom)
	}

	// Stream 12 lines inside rows 1..5: first 7 lines must scroll into scrollback,
	// while rows 6..8 remain pinned intact.
	for i := 1; i <= 12; i++ {
		if i > 1 {
			term.Write([]byte("\r\n"))
		}
		term.Write([]byte("LINE-" + string(rune('A'+i-1))))
	}
	if len(sb) != 7 {
		t.Fatalf("expected 7 scrolled-off lines in scrollback, got %d: %+v", len(sb), sb)
	}
	if sb[0].Text != "LINE-A" || sb[6].Text != "LINE-G" {
		t.Fatalf("scrollback lost middle lines: first=%q last=%q", sb[0].Text, sb[6].Text)
	}
	if got := term.RenderMainRow(7).Text; got != "STATUS-BAR" {
		t.Fatalf("sticky footer corrupted: got %q, want STATUS-BAR", got)
	}

	// DL (CSI M) at row 1 deletes in place and must NOT push lines into scrollback.
	beforeDL := len(sb)
	term.Write([]byte("\x1b[1;1H\x1b[2M"))
	if len(sb) != beforeDL {
		t.Fatalf("DL polluted scrollback: before=%d after=%d", beforeDL, len(sb))
	}

	// DECSTBM with bottom > height clamps to height instead of failing.
	term.Write([]byte("\x1b[1;999r"))
	top, bottom = term.ScrollRegion()
	if top != 0 || bottom != 7 {
		t.Fatalf("clamped scroll region = (%d,%d), want (0,7)", top, bottom)
	}
}

func TestTerminalResetParserRecoversFromTruncatedOSC(t *testing.T) {
	term := NewTerminal(40, 4, nil, nil, nil)
	term.Write([]byte("before\x1b]0;unterminated-title"))
	term.ResetParser()
	term.Write([]byte("after"))
	if got := term.RenderMainRow(0).Text; got != "beforeafter" {
		t.Fatalf("parser stayed stuck after ResetParser: got %q, want %q", got, "beforeafter")
	}
}

func TestTerminalGraphemeClusterAcrossChunkBoundaries(t *testing.T) {
	term := NewTerminal(40, 4, nil, nil, nil)
	// Feed combining accent ("e" + U+0301) and variation selector emoji ("⚠️") one byte at a time.
	input := "cafe\u0301 \u26a0\ufe0f ok"
	for i := 0; i < len(input); i++ {
		term.Write([]byte{input[i]})
	}
	if got := term.RenderMainRow(0).Text; got != input {
		t.Fatalf("split grapheme corrupted across byte boundaries: got %q, want %q", got, input)
	}
}

func TestTerminalED3PreservesViewportAndClearsScrollbackOnly(t *testing.T) {
	cleared := false
	term := NewTerminal(40, 4, nil, func() { cleared = true }, nil)
	term.Write([]byte("LINE-1\r\nLINE-2\r\nLINE-3"))
	term.Write([]byte("\x1b[3J"))
	if !cleared {
		t.Fatal("CSI 3J did not invoke onClearScrollback")
	}
	if term.RenderMainRow(0).Text != "LINE-1" || term.RenderMainRow(1).Text != "LINE-2" || term.RenderMainRow(2).Text != "LINE-3" {
		t.Fatalf("CSI 3J erased visible viewport: %q %q %q", term.RenderMainRow(0).Text, term.RenderMainRow(1).Text, term.RenderMainRow(2).Text)
	}
}

func TestTerminalReflowWidenRestoresPhantomWrapPosition(t *testing.T) {
	term := NewTerminal(80, 6, nil, nil, nil)
	term.Write([]byte("\x1b[2J\x1b[H" + strings.Repeat("A", 160)))
	term.Resize(79, 6)
	term.Resize(80, 6)
	term.Write([]byte("Z"))

	if got := term.RenderMainRow(0).Text; got != strings.Repeat("A", 80) {
		t.Fatalf("row 0 corrupted after narrow/widen reflow: len=%d", len(got))
	}
	if got := term.RenderMainRow(1).Text; got != strings.Repeat("A", 80) {
		t.Fatalf("row 1 last char overwritten after narrow/widen reflow: tail=%q", got[max(0, len(got)-5):])
	}
	if got := term.RenderMainRow(2).Text; got != "Z" {
		t.Fatalf("row 2 = %q, want %q", got, "Z")
	}
}

func TestTerminalCustomTabStopsHTSAndTBC(t *testing.T) {
	term := NewTerminal(80, 4, nil, nil, nil)
	term.Write([]byte("\x1b[3g\x1b[1;11H\x1bH\r\tY"))
	if x, _ := term.CursorPosition(); x != 11 {
		t.Fatalf("after custom tab stop at col 10 and printing Y, cursor x = %d, want 11", x)
	}
	if got := term.RenderMainRow(0).Text; got != "          Y" {
		t.Fatalf("row 0 = %q, want 10 spaces + Y", got)
	}

	term2 := NewTerminal(80, 4, nil, nil, nil)
	term2.Write([]byte("\x1b[3g\r\tY"))
	if got := term2.RenderMainRow(0).Text; len(got) != 80 || got[79] != 'Y' {
		t.Fatalf("tab with no stops did not jump to right margin: len=%d tail=%q", len(got), got[max(0, len(got)-4):])
	}
}
