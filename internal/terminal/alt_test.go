package terminal

import (
	"bytes"
	"strings"
	"testing"
)

func TestAltScreenTrackerAndResetModes(t *testing.T) {
	tr := newAltScreenTracker()
	tr.Feed([]byte("plain shell output\r\n"))
	if tr.Active() {
		t.Fatal("plain output should not activate alt screen")
	}
	tr.Feed([]byte("before\x1b[?1049halt content"))
	if !tr.Active() {
		t.Fatal("?1049h should activate alt screen")
	}
	tr.Feed([]byte("done\x1b[?1049lback"))
	if tr.Active() {
		t.Fatal("?1049l should deactivate alt screen")
	}
	tr.Feed([]byte("\x1b[?1049h"))
	tr.Feed([]byte("\x1bc"))
	if tr.Active() {
		t.Fatal("RIS should deactivate alt screen")
	}

	var mainReset, altReset bytes.Buffer
	if err := resetModes(&mainReset, false); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(mainReset.String(), "\x1b[?1049l") {
		t.Fatalf("main-screen reset must not emit ?1049l: %q", mainReset.String())
	}
	if err := resetModes(&altReset, true); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(altReset.String(), "\x1b[?1049l") {
		t.Fatalf("alt-screen reset must emit ?1049l: %q", altReset.String())
	}
}
