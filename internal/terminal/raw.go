// Package terminal owns raw terminal input and attached-session display.
// Native forwarding is available alongside the bounded status-bar viewport.
package terminal

import (
	"bytes"
	"errors"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/charmbracelet/x/ansi"
	"golang.org/x/term"
)

// WithRaw restores termios on normal return, errors and panic unwinding. The
// attach coordinator must handle HUP/TERM and cancel I/O before returning here.
// SIGKILL cannot run deferred cleanup. ANSI mode cleanup is a separate concern.
func WithRaw(tty *os.File, run func() error) (err error) {
	return WithRawPause(tty, func(func(func() error) error) error {
		return run()
	})
}

// WithRawPause enters raw mode like WithRaw and supplies a pause helper that
// temporarily restores the original cooked termios (for example while handing
// off the TTY natively to `tmux attach-session`) and re-enters raw mode after.
func WithRawPause(tty *os.File, run func(pause func(func() error) error) error) (err error) {
	fd := int(tty.Fd())
	state, err := term.MakeRaw(fd)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, term.Restore(fd, state)) }()
	pause := func(fn func() error) error {
		if restoreErr := term.Restore(fd, state); restoreErr != nil {
			return restoreErr
		}
		fnErr := fn()
		_, rawErr := term.MakeRaw(fd)
		return errors.Join(fnErr, rawErr)
	}
	return run(pause)
}

// EscapeDecoder handles detach keys without decoding application output.
// Unknown input is returned unchanged; incomplete escape sequences are bounded.
type EscapeDecoder struct {
	// ForwardDetach lets an embedded manager handle its own terminal return keys.
	ForwardDetach bool
	Disable       bool
	// Command recognizes additional manager keys outside bracketed paste.
	Command func([]byte, uint16) bool
	// Ignore drops reserved keys without ending the current input route.
	Ignore func([]byte, uint16) bool
	// Transform changes application keys after manager commands, outside paste.
	Transform func([]byte) []byte
	// Report consumes terminal replies owned by an embedded manager.
	Report func([]byte) bool
	// OnExpand runs when the user invokes the Ctrl+B e or F11 full-history shortcut.
	OnExpand func()
	// OnSwitchPrev runs when the user invokes Ctrl+B Tab or Ctrl+B l to jump to
	// the previously attached session. When nil, the keys are forwarded unchanged.
	OnSwitchPrev func()
	// Remaining contains bytes after a handled command, for pane switching.
	Remaining         []byte
	pending           uint16
	prefix            []byte
	escape            []byte
	pasteEndRemaining string // unmatched suffix of the end marker while forwarding a paste
}

const inputEscapeLimit = 64

func (d *EscapeDecoder) Feed(input []byte) (output []byte, detach bool) {
	d.Remaining = nil
	if d.Disable {
		return append([]byte(nil), input...), false
	}
	for index, b := range input {
		if d.pasteEndRemaining != "" {
			output = append(output, b)
			switch {
			case b == d.pasteEndRemaining[0]:
				d.pasteEndRemaining = d.pasteEndRemaining[1:]
			case b == ansi.BracketedPasteEnd[0]:
				d.pasteEndRemaining = ansi.BracketedPasteEnd[1:]
			default:
				d.pasteEndRemaining = ansi.BracketedPasteEnd
			}
			continue
		}
		// A control key after bare Esc, or any C0 control inside unfinished CSI/SS3,
		// begins a separate input event. OSC keeps its own BEL / Esc-backslash terminator.
		if (len(d.escape) == 1 && b < 0x20) ||
			(b < 0x20 && len(d.escape) >= 2 && (d.escape[1] == '[' || d.escape[1] == 'O')) {
			part, done := d.consume(d.escape, 0)
			d.escape = nil
			output = append(output, part...)
			if done {
				d.Remaining = append([]byte(nil), input[index:]...)
				return output, true
			}
		}
		if len(d.escape) > 0 {
			d.escape = append(d.escape, b)
			if d.Report != nil && len(d.escape) >= 2 && d.escape[1] == ']' {
				end := b == 7 || (len(d.escape) > 2 && d.escape[len(d.escape)-2] == 0x1b && b == '\\')
				if !end && len(d.escape) < 512 {
					continue
				}
				part, done := d.consume(d.escape, 0)
				d.escape = nil
				output = append(output, part...)
				if done {
					d.Remaining = append([]byte(nil), input[index+1:]...)
					return output, true
				}
				continue
			}
			if len(d.escape) == 2 && (b == '[' || b == 'O') {
				continue
			}
			if len(d.escape) > 2 && b >= 0x20 && b < 0x40 && len(d.escape) < inputEscapeLimit {
				continue
			}
			part, done := d.consume(d.escape, escapeKey(d.escape))
			d.escape = nil
			output = append(output, part...)
			if done {
				d.Remaining = append([]byte(nil), input[index+1:]...)
				return output, true
			}
			continue
		}
		if b == 0x1b {
			d.escape = []byte{b}
			continue
		}
		part, done := d.consume(input[index:index+1], uint16(b))
		output = append(output, part...)
		if done {
			d.Remaining = append([]byte(nil), input[index+1:]...)
			return output, true
		}
	}
	return output, false
}

const (
	keyF11 uint16 = 256 + iota
	keyF12
	keyPasteStart
	keyRelease
	// KeyCtrlEnter is distinct only in enhanced terminal keyboard encodings.
	KeyCtrlEnter
)

func (d *EscapeDecoder) consume(raw []byte, key uint16) ([]byte, bool) {
	if key == keyPasteStart {
		d.pasteEndRemaining = ansi.BracketedPasteEnd
		if d.pending != 0 {
			saved := d.prefix
			d.pending, d.prefix = 0, nil
			return append(saved, raw...), false
		}
		return raw, false
	}
	if d.Report != nil && d.Report(raw) {
		return nil, false
	}
	if key == 0x11 || key == keyF12 {
		if d.ForwardDetach {
			return raw, false
		}
		d.pending, d.prefix = 0, nil
		return nil, true
	}
	if key == keyF11 && !d.ForwardDetach && d.OnExpand != nil {
		d.pending, d.prefix = 0, nil
		d.OnExpand()
		return nil, false
	}
	if d.pending != 0 {
		if key == keyRelease && len(d.prefix)+len(raw) <= 256 {
			d.prefix = append(d.prefix, raw...)
			return nil, false
		}
		prefix, saved := d.pending, d.prefix
		d.pending, d.prefix = 0, nil
		if key == 'd' || (prefix == 0x02 && key == 0x04) {
			return nil, true
		}
		if prefix == 0x02 && (key == 'e' || key == 'E' || key == 0x05) && d.OnExpand != nil {
			d.OnExpand()
			return nil, false
		}
		if prefix == 0x02 && (key == '\t' || key == 'l' || key == 'L' || key == 0x0c) && d.OnSwitchPrev != nil {
			d.OnSwitchPrev()
			return nil, true
		}
		if key == prefix {
			if d.Transform != nil {
				return d.Transform(saved), false
			}
			return saved, false
		}
		if d.Transform != nil {
			raw = d.Transform(raw)
		}
		return append(saved, raw...), false
	}
	if !d.ForwardDetach && key == 0x02 {
		d.pending = key
		d.prefix = append([]byte(nil), raw...)
		return nil, false
	}
	if d.Ignore != nil && d.Ignore(raw, key) {
		return nil, false
	}
	if d.Command != nil && d.Command(raw, key) {
		return nil, true
	}
	if d.Transform != nil {
		return d.Transform(raw), false
	}
	return raw, false
}

// escapeKey recognizes manager keys in CSI-u and modifyOtherKeys encodings.
// Modified F12 and release events pass through.
func escapeKey(raw []byte) uint16 {
	s := string(raw)
	if s == ansi.BracketedPasteStart {
		return keyPasteStart
	}
	if len(s) < 4 || !strings.HasPrefix(s, "\x1b[") {
		return 0
	}
	final := s[len(s)-1]
	if final != '~' && final != 'u' {
		return 0
	}
	parts := strings.Split(s[2:len(s)-1], ";")
	keyFields := strings.Split(parts[0], ":")
	if len(keyFields) > 3 {
		return 0
	}
	code, err := strconv.Atoi(keyFields[0])
	if err != nil {
		return 0
	}
	baseCode := 0
	if len(keyFields) == 3 && keyFields[2] != "" {
		if bc, berr := strconv.Atoi(keyFields[2]); berr == nil {
			baseCode = bc
		}
	}
	modifiers := 1
	if len(parts) > 1 {
		fields := strings.Split(parts[1], ":")
		if len(fields) > 2 {
			return 0
		}
		modifiers, err = strconv.Atoi(fields[0])
		if err != nil || modifiers < 1 {
			return 0
		}
		if len(fields) == 2 {
			if fields[1] == "3" {
				return keyRelease
			}
			if fields[1] != "1" && fields[1] != "2" {
				return 0
			}
		}
	}
	// Caps/Num lock do not change these shortcuts.
	mods := (modifiers - 1) &^ (64 | 128)
	if final == '~' && (code == 23 || code == 24) && len(parts) <= 2 && mods == 0 {
		if code == 23 {
			return keyF11
		}
		return keyF12
	}
	if final == '~' && code == 27 && len(parts) == 3 {
		code, err = strconv.Atoi(parts[2])
		if err != nil {
			return 0
		}
		baseCode = 0
	} else if final != 'u' || len(parts) > 2 {
		return 0
	}
	matchCode := func(c int) uint16 {
		if mods == 4 {
			switch c {
			case 13:
				return KeyCtrlEnter
			case 98:
				return 0x02
			case 100:
				return 0x04
			case 101:
				return 0x05
			case 108:
				return 0x0c
			case 113:
				return 0x11
			case 102:
				return 0x06
			}
		}
		if c == 9 && mods == 0 {
			return '\t'
		}
		if c == 100 && mods == 0 {
			return 'd'
		}
		if (c == 101 || c == 69) && (mods == 0 || mods == 1) {
			return 'e'
		}
		if (c == 108 || c == 76) && (mods == 0 || mods == 1) {
			return 'l'
		}
		return 0
	}
	if k := matchCode(code); k != 0 {
		return k
	}
	if baseCode != 0 {
		return matchCode(baseCode)
	}
	return 0
}

// flushEscape releases a standalone Esc or a truncated sequence after a short
// input deadline.
func (d *EscapeDecoder) flushEscape() []byte {
	if len(d.escape) == 0 {
		return nil
	}
	out, _ := d.consume(d.escape, 0)
	d.escape = nil
	return out
}

func (d *EscapeDecoder) Flush() []byte {
	out := d.flushEscape()
	if d.pending != 0 {
		out = append(out, d.prefix...)
		d.pending, d.prefix = 0, nil
	}
	return out
}

// PendingEscape reports a partial terminal sequence or prefix key requiring a
// short timeout.
func (d *EscapeDecoder) PendingEscape() bool { return len(d.escape) != 0 || d.pending != 0 }

// Allow split paste markers and terminal reports without delaying standalone Esc.
func (d *EscapeDecoder) EscapeTimeout() time.Duration {
	if (len(d.escape) >= 2 && strings.HasPrefix(ansi.BracketedPasteStart, string(d.escape))) ||
		(d.Report != nil && bytes.HasPrefix(d.escape, []byte("\x1b]"))) ||
		(d.Transform != nil && bytes.HasPrefix(d.escape, []byte("\x1b[<"))) {
		return 500 * time.Millisecond
	}
	return 50 * time.Millisecond
}

// HasIncompleteEscape reports whether b ends with an unfinished ANSI escape
// sequence (bare ESC, CSI, SS3, or OSC) whose remaining bytes may still be in
// flight on the terminal descriptor.
func HasIncompleteEscape(b []byte) bool {
	i := 0
	for i < len(b) {
		if b[i] != 0x1b {
			i++
			continue
		}
		if i+1 >= len(b) {
			return true
		}
		switch b[i+1] {
		case 0x1b:
			i++
		case '[':
			j := i + 2
			for j < len(b) && b[j] >= 0x20 && b[j] <= 0x3f && j-i < inputEscapeLimit {
				j++
			}
			if j >= len(b) {
				return true
			}
			if b[j] >= 0x40 && b[j] <= 0x7e {
				i = j + 1
			} else {
				i = j
			}
		case 'O':
			j := i + 2
			for j < len(b) && b[j] >= '0' && b[j] <= '9' && j-i < inputEscapeLimit {
				j++
			}
			if j >= len(b) {
				return true
			}
			i = j + 1
		case ']':
			j := i + 2
			terminated := false
			for j < len(b) && j-i < 512 {
				if b[j] == 0x07 {
					i = j + 1
					terminated = true
					break
				}
				if b[j] == 0x1b && j+1 < len(b) && b[j+1] == '\\' {
					i = j + 2
					terminated = true
					break
				}
				j++
			}
			if !terminated {
				return j-i < 512
			}
		default:
			i += 2
		}
	}
	return false
}

// FlushEscape forwards a standalone Esc or truncated escape sequence.
func (d *EscapeDecoder) FlushEscape() []byte { return d.flushEscape() }
