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
