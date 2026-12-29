package tui

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/charmbracelet/x/ansi"
	"github.com/raywcm/taskdock/internal/task"
)

func safe(text string) string {
	var b strings.Builder
	b.Grow(len(text))
	for i := 0; i < len(text); {
		r, size := utf8.DecodeRuneInString(text[i:])
		if r == utf8.RuneError && size == 1 {
			fmt.Fprintf(&b, `\x%02x`, text[i])
			i++
			continue
		}
		i += size
		switch r {
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if unicode.IsControl(r) || !unicode.IsGraphic(r) {
				if r <= 0xff {
					fmt.Fprintf(&b, `\x%02x`, r)
				} else if r <= 0xffff {
					fmt.Fprintf(&b, `\u%04x`, r)
				} else {
					fmt.Fprintf(&b, `\U%08x`, r)
				}
			} else {
				b.WriteRune(r)
			}
		}
	}
	return b.String()
}
func fit(text string, width int) string {
	if width <= 0 {
		return ""
	}
	text = ansi.Truncate(text, width, "…")
	return text + strings.Repeat(" ", max(0, width-ansi.StringWidth(text)))
}
func right(text string, width int) string {
	if width <= 0 {
		return ""
	}
	text = ansi.Truncate(text, width, "…")
	return strings.Repeat(" ", max(0, width-ansi.StringWidth(text))) + text
}
func (m model) shortID(id task.ID) string {
	if isTmuxID(id) {
		return "tmux"
	}
	if ref, ok := m.shortIDs[id]; ok {
		return ref
	}
	if ref, ok := task.ShortIDs(m.tasks)[id]; ok {
		return ref
	}
	return string(id[:min(len(id), 8)])
}
func elapsed(r task.Record, now time.Time) time.Duration { return r.Elapsed(now) }

func duration(d time.Duration) string {
	seconds := int64(d.Seconds())
	if seconds < 0 {
		seconds = 0
	}
	if seconds >= 86400 {
		return fmt.Sprintf("%dd %02d:%02d", seconds/86400, seconds/3600%24, seconds/60%60)
	}
	return fmt.Sprintf("%02d:%02d:%02d", seconds/3600, seconds/60%60, seconds%60)
}
func memory(bytes uint64) string {
	if bytes >= 1<<30 {
		return fmt.Sprintf("%.1f GiB", float64(bytes)/(1<<30))
	}
	if bytes >= 1<<20 {
		return fmt.Sprintf("%.0f MiB", float64(bytes)/(1<<20))
	}
	if bytes >= 1<<10 {
		return fmt.Sprintf("%d KiB", bytes/1024)
	}
	return fmt.Sprintf("%d B", bytes)
}
func displayPath(dir string) string {
	home, err := os.UserHomeDir()
	if err == nil {
		if dir == home {
			dir = "~"
		} else if strings.HasPrefix(dir, home+string(filepath.Separator)) {
			dir = "~" + strings.TrimPrefix(dir, home)
		}
	}
	return safe(dir)
}

type columns struct{ name, cmd, dir, id, age, cpu, mem int }

func layout(width int, resources bool) columns {
	c := columns{}
	if width >= 28 {
		c.age = 8
	}
	if width >= 44 {
		c.id = 8
	}
	if resources && width >= 68 {
		c.cpu = 6
		c.mem = 7
	}
	if width >= 112 {
		c.cmd = 8
		c.dir = 16
	}
	reserved := 0
	for _, v := range []int{c.cmd, c.dir, c.id, c.age, c.cpu, c.mem} {
		if v > 0 {
			reserved += v + 2
		}
	}
	c.name = max(1, width-reserved)
	return c
}
func (c columns) render(name, cmd, dir, id, age, cpu, mem string) string {
	line := fit(name, c.name)
	for _, pair := range []struct {
		value string
		width int
		right bool
	}{
		{cmd, c.cmd, false},
		{dir, c.dir, false},
		{id, c.id, true},
		{age, c.age, true},
		{cpu, c.cpu, true},
		{mem, c.mem, true},
	} {
		if pair.width > 0 {
			if pair.right {
				line += "  " + right(pair.value, pair.width)
			} else {
				line += "  " + fit(pair.value, pair.width)
			}
		}
	}
	return line
}
