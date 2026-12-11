package daemon

import (
	"bytes"
	"net/url"
	"path/filepath"
	"strings"
)

// alertScanner detects terminal attention signals and OSC 7 working-directory
// reports in raw PTY output while ignoring BEL bytes (\x07) that merely
// terminate ordinary OSC sequences (such as OSC 0/2 window title updates).
//
// Recognized alerts:
//   - Standalone BEL (\x07) outside an OSC sequence
//   - OSC 9;...   (iTerm2 / ConEmu notification, excluding OSC 9;4;... progress)
//   - OSC 99;...  (kitty desktop notification)
//   - OSC 777;... (rxvt/urxvt/VTE notification)
//
// Recognized directory updates:
//   - OSC 7;file://host/path
type alertScanner struct {
	state  uint8 // 0=normal, 1=after ESC, 2=in OSC, 3=in OSC after ESC
	oscLen int
	oscBuf [1024]byte
}

func (a *alertScanner) scan(p []byte) bool {
	alerted, _ := a.scanEvents(p)
	return alerted
}

func (a *alertScanner) scanEvents(p []byte) (alerted bool, cwd string) {
	finishOSC := func() {
		raw := a.oscBuf[:a.oscLen]
		if isNotificationOSC(raw) {
			alerted = true
		} else if dir := parseOSC7Dir(raw); dir != "" {
			cwd = dir
		}
		a.state = 0
		a.oscLen = 0
	}
	for _, b := range p {
		switch a.state {
		case 0:
			switch b {
			case 0x07:
				alerted = true
			case 0x1b:
				a.state = 1
			}
		case 1:
			switch b {
			case ']':
				a.state = 2
				a.oscLen = 0
			case 0x1b:
				a.state = 1
			case 0x07:
				alerted = true
				a.state = 0
			default:
				a.state = 0
			}
		case 2:
			switch b {
			case 0x07:
				finishOSC()
			case 0x1b:
				a.state = 3
			default:
				if a.oscLen < len(a.oscBuf) {
					a.oscBuf[a.oscLen] = b
					a.oscLen++
				}
			}
		case 3:
			switch b {
			case '\\':
				finishOSC()
			case ']':
				a.state = 2
				a.oscLen = 0
			case 0x1b:
				a.state = 3
			case 0x07:
				alerted = true
				a.state = 0
				a.oscLen = 0
			default:
				a.state = 0
				a.oscLen = 0
			}
		}
	}
	return alerted, cwd
}

func isNotificationOSC(prefix []byte) bool {
	if bytes.HasPrefix(prefix, []byte("9;")) && !bytes.HasPrefix(prefix, []byte("9;4;")) {
		return true
	}
	return bytes.HasPrefix(prefix, []byte("99;")) || bytes.HasPrefix(prefix, []byte("777;"))
}

func parseOSC7Dir(raw []byte) string {
	if !bytes.HasPrefix(raw, []byte("7;")) {
		return ""
	}
	uri := strings.TrimSpace(string(raw[2:]))
	if !strings.HasPrefix(uri, "file://") {
		return ""
	}
	u, err := url.Parse(uri)
	if err != nil || u.Path == "" {
		return ""
	}
	p, err := url.PathUnescape(u.Path)
	if err != nil {
		p = u.Path
	}
	p = filepath.Clean(p)
	if !filepath.IsAbs(p) {
		return ""
	}
	return p
}
