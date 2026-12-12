package daemon

import (
	"bytes"
	"net/url"
	"path/filepath"
	"strings"
	"unicode"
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
	state       uint8 // 0=normal, 1=after ESC, 2=in OSC, 3=in OSC after ESC, 4=in DCS/APC/PM/SOS, 5=in string after ESC
	oscLen      int
	oscOverflow bool
	oscBuf      [1024]byte
}

func (a *alertScanner) scan(p []byte) bool {
	alerted, _, _, _ := a.scanEvents(p)
	return alerted
}

func (a *alertScanner) scanEvents(p []byte) (alerted bool, cwd string, title string, hasTitle bool) {
	finishOSC := func() {
		raw := a.oscBuf[:a.oscLen]
		if isNotificationOSC(raw) {
			alerted = true
		} else if !a.oscOverflow {
			if dir := parseOSC7Dir(raw); dir != "" {
				cwd = dir
			} else if parsed, ok := parseOSCTitle(raw); ok {
				title = parsed
				hasTitle = true
			}
		}
		a.state = 0
		a.oscLen = 0
		a.oscOverflow = false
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
				a.oscOverflow = false
			case 'P', '_', '^', 'X': // DCS, APC, PM, SOS strings (ignore embedded BEL until ST)
				a.state = 4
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
				} else {
					a.oscOverflow = true
				}
			}
		case 3:
			switch b {
			case '\\':
				finishOSC()
			case ']':
				a.state = 2
				a.oscLen = 0
				a.oscOverflow = false
			case 'P', '_', '^', 'X':
				a.state = 4
				a.oscLen = 0
				a.oscOverflow = false
			case 0x1b:
				a.state = 3
			case 0x07:
				alerted = true
				a.state = 0
				a.oscLen = 0
				a.oscOverflow = false
			default:
				a.state = 0
				a.oscLen = 0
				a.oscOverflow = false
			}
		case 4:
			if b == 0x1b {
				a.state = 5
			}
		case 5:
			switch b {
			case '\\':
				a.state = 0
			case ']':
				a.state = 2
				a.oscLen = 0
				a.oscOverflow = false
			case 0x1b:
				a.state = 5
			default:
				a.state = 4
			}
		}
	}
	return alerted, cwd, title, hasTitle
}

// parseOSCTitle extracts dynamic window titles emitted via OSC 0 or OSC 2
// (e.g. coding agents such as Claude Code, Codex, OpenCode). Generic shell
// prompt titles (bare shell names, paths, user@host:dir) clear the title so
// sessions fall back to their configured name after an agent exits.
func parseOSCTitle(raw []byte) (string, bool) {
	var body []byte
	switch {
	case bytes.HasPrefix(raw, []byte("0;")):
		body = raw[2:]
	case bytes.HasPrefix(raw, []byte("2;")):
		body = raw[2:]
	default:
		return "", false
	}
	cleaned := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, string(body))
	cleaned = strings.TrimSpace(cleaned)
	// Strip leading Braille spinner glyphs (U+2800..U+28FF) since TaskDock
	// renders its own activity spinner next to the session name.
	for len(cleaned) > 0 {
		r := []rune(cleaned)[0]
		if r >= 0x2800 && r <= 0x28FF {
			cleaned = strings.TrimSpace(string([]rune(cleaned)[1:]))
			continue
		}
		break
	}
	if cleaned == "" || isGenericShellTitle(cleaned) {
		return "", true
	}
	runes := []rune(cleaned)
	if len(runes) > 120 {
		cleaned = string(runes[:120])
	}
	return cleaned, true
}

func isGenericShellTitle(title string) bool {
	lower := strings.ToLower(strings.TrimSpace(title))
	switch lower {
	case "sh", "bash", "zsh", "fish", "ash", "dash", "ksh", "tcsh", "csh",
		"-sh", "-bash", "-zsh", "-fish":
		return true
	}
	if strings.HasPrefix(title, "/") || strings.HasPrefix(title, "~/") || title == "~" {
		return true
	}
	if strings.HasPrefix(title, "TaskDock · ") {
		return true
	}
	// Classic shell prompt title: "user@host: /path" or "user@host:~/path"
	if at := strings.IndexByte(title, '@'); at > 0 {
		if colon := strings.IndexByte(title[at+1:], ':'); colon > 0 {
			rest := strings.TrimSpace(title[at+1+colon+1:])
			if rest == "~" || strings.HasPrefix(rest, "~/") || strings.HasPrefix(rest, "/") {
				return true
			}
		}
	}
	return false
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
	p := filepath.Clean(u.Path)
	if !filepath.IsAbs(p) {
		return ""
	}
	return p
}
