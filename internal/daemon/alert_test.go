package daemon

import (
	"net/url"
	"strings"
	"testing"
)

func TestAlertScanner(t *testing.T) {
	cases := []struct {
		name   string
		chunks [][]byte
		want   bool
	}{
		{name: "plain text", chunks: [][]byte{[]byte("hello world\r\n")}, want: false},
		{name: "standalone bell", chunks: [][]byte{[]byte("done\x07\r\n")}, want: true},
		{name: "osc 2 title with bel", chunks: [][]byte{[]byte("\x1b]2;TaskDock · work\x07")}, want: false},
		{name: "osc 0 title with bel", chunks: [][]byte{[]byte("\x1b]0;shell\x07")}, want: false},
		{name: "osc 7 cwd with bel", chunks: [][]byte{[]byte("\x1b]7;file://host/tmp\x07")}, want: false},
		{name: "osc 9 progress bar ignored", chunks: [][]byte{[]byte("\x1b]9;4;1;50\x07")}, want: false},
		{name: "osc 9 notification bel", chunks: [][]byte{[]byte("\x1b]9;Build complete\x07")}, want: true},
		{name: "osc 9 notification st", chunks: [][]byte{[]byte("\x1b]9;Build complete\x1b\\")}, want: true},
		{name: "osc 99 kitty notification", chunks: [][]byte{[]byte("\x1b]99;i=1;Done\x1b\\")}, want: true},
		{name: "osc 777 notification", chunks: [][]byte{[]byte("\x1b]777;notify;Done;All tests passed\x07")}, want: true},
		{name: "chunked osc 2 title not alert", chunks: [][]byte{[]byte("\x1b"), []byte("]2;title"), []byte("\x07")}, want: false},
		{name: "chunked osc 9 notification", chunks: [][]byte{[]byte("\x1b"), []byte("]9;"), []byte("hi\x1b"), []byte("\\")}, want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var s alertScanner
			got := false
			for _, chunk := range tc.chunks {
				if s.scan(chunk) {
					got = true
				}
			}
			if got != tc.want {
				t.Fatalf("scan(%q) = %v, want %v", tc.chunks, got, tc.want)
			}
		})
	}
}

func TestAlertScannerExtractsOSC7Dir(t *testing.T) {
	var s alertScanner
	alerted, cwd, _, _ := s.scanEvents([]byte("\x1b]7;file://myhost/Users/wcm/my%20project\x07"))
	if alerted || cwd != "/Users/wcm/my project" {
		t.Fatalf("expected non-alert OSC 7 cwd, got alerted=%v cwd=%q", alerted, cwd)
	}
	alerted, cwd, _, _ = s.scanEvents([]byte("\x1b]7;file://localhost/tmp/work\x1b\\"))
	if alerted || cwd != "/tmp/work" {
		t.Fatalf("expected ST-terminated OSC 7 cwd, got alerted=%v cwd=%q", alerted, cwd)
	}
}

func TestAlertScannerEncodedDirectory(t *testing.T) {
	var s alertScanner
	path := "/tmp/" + strings.Repeat("月", 60) + "/" + strings.Repeat("中", 60)
	escaped := (&url.URL{Path: path}).EscapedPath()
	const prefix = "7;file://host"
	// The path fits the old buffer until the prompt percent-encodes it.
	split := len(escaped) / 2
	s.scanEvents([]byte("\x1b]" + prefix + escaped[:split]))
	alerted, cwd, _, _ := s.scanEvents([]byte(escaped[split:] + "\a"))
	if alerted || cwd != path {
		t.Fatalf("lost encoded directory: alerted=%v cwd=%q", alerted, cwd)
	}

	// Discard an oversized report in full and resume with the next one.
	oversized := "/" + strings.Repeat("x", len(s.oscBuf)-len(prefix))
	_, cwd, _, _ = s.scanEvents([]byte("\x1b]" + prefix + oversized + "\a"))
	if cwd != "" {
		t.Fatalf("accepted partial directory with %d bytes", len(cwd))
	}
	_, cwd, _, _ = s.scanEvents([]byte("\x1b]" + prefix + "/ok\a"))
	if cwd != "/ok" {
		t.Fatalf("failed to resume after oversized directory: %q", cwd)
	}
}

func TestAlertScannerExtractsAgentTitlesAndFiltersShellPrompts(t *testing.T) {
	var s alertScanner
	alerted, _, title, hasTitle := s.scanEvents([]byte("\x1b]0;⠂ Fix broker reconnect\x07"))
	if alerted || !hasTitle || title != "Fix broker reconnect" {
		t.Fatalf("expected Braille-stripped OSC 0 title, got alerted=%v hasTitle=%v title=%q", alerted, hasTitle, title)
	}
	alerted, _, title, hasTitle = s.scanEvents([]byte("\x1b]2;✳ Refactor vtscreen reflow\x1b\\"))
	if alerted || !hasTitle || title != "✳ Refactor vtscreen reflow" {
		t.Fatalf("expected ST-terminated OSC 2 title, got alerted=%v hasTitle=%v title=%q", alerted, hasTitle, title)
	}
	// Generic shell prompt titles and empty titles clear the dynamic agent title.
	for _, seq := range []string{
		"\x1b]0;wcm@host: ~/workspace/taskdock\x07",
		"\x1b]2;zsh\x07",
		"\x1b]2;/Users/wcm/workspace\x07",
		"\x1b]2;\x07",
	} {
		alerted, _, title, hasTitle = s.scanEvents([]byte(seq))
		if alerted || !hasTitle || title != "" {
			t.Fatalf("expected generic title %q to clear title, got alerted=%v hasTitle=%v title=%q", seq, alerted, hasTitle, title)
		}
	}
}

func TestAlertScannerHandlesOversizedOSCTitleAndC1ST(t *testing.T) {
	var s alertScanner
	// First set a short title, then send a >1024-byte OSC 2 title.
	_, _, title, hasTitle := s.scanEvents([]byte("\x1b]2;OLDTITLE\x07"))
	if !hasTitle || title != "OLDTITLE" {
		t.Fatalf("expected OLDTITLE, got hasTitle=%v title=%q", hasTitle, title)
	}
	longBody := strings.Repeat("A", 2000)
	_, _, title, hasTitle = s.scanEvents([]byte("\x1b]2;" + longBody + "\x07"))
	if !hasTitle || len([]rune(title)) != 120 || title != strings.Repeat("A", 120) {
		t.Fatalf("expected oversized OSC title to update and truncate to 120 runes, got hasTitle=%v len=%d title=%q", hasTitle, len([]rune(title)), title)
	}

	// 8-bit C1 ST (0x9c) must terminate DCS so subsequent BEL and OSC titles are not swallowed.
	alerted, _, title, hasTitle := s.scanEvents([]byte("\x1bPq\x9c\x07\x1b]2;AfterDCS\x9c"))
	if !alerted || !hasTitle || title != "AfterDCS" {
		t.Fatalf("expected C1 ST to terminate DCS and OSC cleanly, got alerted=%v hasTitle=%v title=%q", alerted, hasTitle, title)
	}

	// Continuation byte 0x9c inside valid UTF-8 ('月' = E6 9C 88) must NOT terminate OSC early.
	_, _, title, hasTitle = s.scanEvents([]byte("\x1b]2;12月总结\x9c"))
	if !hasTitle || title != "12月总结" {
		t.Fatalf("expected UTF-8 title containing 0x9c continuation byte to stay intact, got hasTitle=%v title=%q", hasTitle, title)
	}
}
