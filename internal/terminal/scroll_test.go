package terminal

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

func TestScrollTrackerDetectsWheelAndArrowMomentum(t *testing.T) {
	now := time.Now()

	var sgr scrollTracker
	sgr.observe([]byte("\x1b[<65;12;8M"), now)
	if !sgr.recent(now.Add(100 * time.Millisecond)) {
		t.Fatal("SGR mouse wheel did not register as recent scroll")
	}
	if sgr.recent(now.Add(500 * time.Millisecond)) {
		t.Fatal("SGR scroll did not expire after momentum window")
	}

	var x10 scrollTracker
	x10.observe([]byte{'\x1b', '[', 'M', 96, 40, 40}, now)
	if !x10.recent(now) {
		t.Fatal("X10 mouse wheel did not register as recent scroll")
	}

	var manual scrollTracker
	manual.observe([]byte("\x1b[B"), now)
	if manual.recent(now) {
		t.Fatal("single manual down arrow should not trigger scroll suppression")
	}

	var burst scrollTracker
	for i := 0; i < 4; i++ {
		burst.observe([]byte("\x1b[B"), now.Add(time.Duration(i*15)*time.Millisecond))
	}
	if !burst.recent(now.Add(80 * time.Millisecond)) {
		t.Fatal("rapid arrow burst from alternate-scroll did not register")
	}
}

func TestClearTerminalAndResetModesMain(t *testing.T) {
	var mainBuf bytes.Buffer
	if err := ResetModesMain(&mainBuf); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(mainBuf.String(), "\x1b[2J") || strings.Contains(mainBuf.String(), "\x1b[?1049l") {
		t.Fatalf("ResetModesMain should not erase screen or leave alt screen: %q", mainBuf.String())
	}
	for _, seq := range []string{"\x1b[20l", "\x1b[?6l", "\x1b[r"} {
		if !strings.Contains(mainBuf.String(), seq) {
			t.Fatalf("ResetModesMain missing mode reset %q: %q", seq, mainBuf.String())
		}
	}

	var detachBuf bytes.Buffer
	if err := ResetModes(&detachBuf); err != nil {
		t.Fatal(err)
	}
	for _, seq := range []string{"\x1b[20l", "\x1b[?6l", "\x1b[r", "\x1b[?1049l"} {
		if !strings.Contains(detachBuf.String(), seq) {
			t.Fatalf("ResetModes missing mode reset %q: %q", seq, detachBuf.String())
		}
	}

	var clearBuf bytes.Buffer
	if err := ClearTerminal(&clearBuf); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(clearBuf.String(), "\x1b[H\x1b[2J\x1b[3J") || !strings.Contains(clearBuf.String(), "\x1b[?25h") {
		t.Fatalf("ClearTerminal missing screen clear or cursor restore: %q", clearBuf.String())
	}
}
