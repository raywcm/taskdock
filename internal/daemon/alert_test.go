package daemon

import "testing"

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
	alerted, cwd := s.scanEvents([]byte("\x1b]7;file://myhost/Users/wcm/my%20project\x07"))
	if alerted || cwd != "/Users/wcm/my project" {
		t.Fatalf("expected non-alert OSC 7 cwd, got alerted=%v cwd=%q", alerted, cwd)
	}
	alerted, cwd = s.scanEvents([]byte("\x1b]7;file://localhost/tmp/work\x1b\\"))
	if alerted || cwd != "/tmp/work" {
		t.Fatalf("expected ST-terminated OSC 7 cwd, got alerted=%v cwd=%q", alerted, cwd)
	}
}
