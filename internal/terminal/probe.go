package terminal

import (
	"bytes"
	"context"
	"os"
	"syscall"
	"time"
)

// ProbeSyncOutput queries the controlling terminal once for DEC Mode 2026
// (Synchronized Output) support using DECRQM (?2026$p) followed by a DA1
// sentinel (\x1b[c) so terminals that do not recognize ?2026 still conclude the
// probe in a few milliseconds instead of waiting for the fallback timeout.
//
// Must be called while the terminal is in raw mode so replies are not echoed.
// Any unrelated user keystrokes that arrive during the probe are returned in
// unread so the caller can replay them in order.
func ProbeSyncOutput(ctx context.Context, timeout time.Duration) (supported bool, unread []byte) {
	termName := os.Getenv("TERM")
	if termName == "" || termName == "dumb" {
		return false, nil
	}
	tty, err := os.OpenFile("/dev/tty", os.O_RDWR|syscall.O_NOCTTY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return false, nil
	}
	defer tty.Close()
	fd := int(tty.Fd())
	if timeout <= 0 {
		timeout = 80 * time.Millisecond
	}
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := writeTTY(probeCtx, fd, []byte("\x1b[?2026$p\x1b[c")); err != nil {
		return false, nil
	}
	deadline := time.Now().Add(timeout)
	var acc []byte
	var buf [256]byte
	for len(acc) < 2048 {
		n, err := readTTYUntil(probeCtx, fd, buf[:], deadline)
		if n > 0 {
			acc = append(acc, buf[:n]...)
			sup, done, rem := parseSyncOutputProbe(acc)
			if sup {
				supported = true
			}
			if done {
				return supported, rem
			}
		}
		if err != nil {
			break
		}
	}
	sup, _, rem := parseSyncOutputProbe(acc)
	if sup {
		supported = true
	}
	return supported, rem
}

// parseSyncOutputProbe extracts DECRPM (?2026;<Ps>$y) and DA1 (\x1b[?...c)
// replies from raw terminal input while preserving any interleaved user
// keystrokes in unread.
func parseSyncOutputProbe(raw []byte) (supported bool, done bool, unread []byte) {
	if len(raw) == 0 {
		return false, false, nil
	}
	var out []byte
	for i := 0; i < len(raw); {
		if raw[i] == 0x1b && i+1 < len(raw) && raw[i+1] == '[' {
			if end, isDECRPM, sup := matchDECRPM2026(raw[i:]); isDECRPM {
				if sup {
					supported = true
				}
				i += end
				continue
			}
			if end, isDA1 := matchDA1Reply(raw[i:]); isDA1 {
				done = true
				i += end
				continue
			}
		}
		out = append(out, raw[i])
		i++
	}
	return supported, done, out
}

func matchDECRPM2026(p []byte) (consumed int, matched bool, supported bool) {
	const prefix = "\x1b[?2026;"
	if !bytes.HasPrefix(p, []byte(prefix)) {
		return 0, false, false
	}
	j := len(prefix)
	if j >= len(p) || p[j] < '0' || p[j] > '9' {
		return 0, false, false
	}
	codeStart := j
	for j < len(p) && p[j] >= '0' && p[j] <= '9' {
		j++
	}
	if j+1 >= len(p) || p[j] != '$' || p[j+1] != 'y' {
		return 0, false, false
	}
	code := string(p[codeStart:j])
	// 1 = set, 2 = reset (both indicate ?2026 is recognized and mutable).
	return j + 2, true, code == "1" || code == "2"
}

func matchDA1Reply(p []byte) (consumed int, matched bool) {
	if len(p) < 4 || p[0] != 0x1b || p[1] != '[' || p[2] != '?' {
		return 0, false
	}
	j := 3
	digits := 0
	for j < len(p) && ((p[j] >= '0' && p[j] <= '9') || p[j] == ';') {
		if p[j] >= '0' && p[j] <= '9' {
			digits++
		}
		j++
	}
	if digits == 0 || j >= len(p) || p[j] != 'c' {
		return 0, false
	}
	return j + 1, true
}
