// Package vtscreen contains the bounded terminal used by session viewports.
package vtscreen

import (
	"strings"
	"unicode"

	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/vt"
)

const ScrollbackLimit = 1000

func New(width, height int) *vt.Emulator {
	e := vt.NewEmulator(width, height)
	// Retained output may describe a larger terminal. x/vt v0.1.0 accepts
	// out-of-screen margins, then panics on insert/delete/reverse-index. Ignore
	// those invalid regions before the dependency can store them. Rendering
	// uses this guard for every bounded viewport.
	e.RegisterCsiHandler('r', func(params ansi.Params) bool {
		top, _, _ := params.Param(0, 1)
		bottom, _, _ := params.Param(1, e.Height())
		return top > e.Height() || bottom > e.Height()
	})
	e.RegisterCsiHandler('s', func(params ansi.Params) bool {
		left, _, _ := params.Param(0, 1)
		right, _, _ := params.Param(1, e.Width())
		return left > e.Width() || right > e.Width()
	})
	e.SetScrollbackSize(ScrollbackLimit)
	return e
}
func Rows(e *vt.Emulator) []string {
	rows := make([]string, e.Height())
	for y := 0; y < e.Height(); y++ {
		rows[y] = renderRow(e.Width(), func(x int) *uv.Cell { return e.CellAt(x, y) })
	}
	return rows
}

// RenderRowTrimmed renders row y while trimming trailing empty cells with default
// attributes so snapshots do not pad lines with spaces or break copy/paste.
func RenderRowTrimmed(e *vt.Emulator, y int) (string, bool) {
	return renderLineTrimmed(e.Width(), func(x int) *uv.Cell { return e.CellAt(x, y) })
}

// RenderScrollbackRowTrimmed renders scrollback line y with trailing default-style
// spaces trimmed.
func RenderScrollbackRowTrimmed(e *vt.Emulator, y int) (string, bool) {
	sb := e.Scrollback()
	if sb == nil || y < 0 || y >= sb.Len() {
		return "", false
	}
	line := sb.Line(y)
	return renderCellsTrimmed(line)
}

func renderCellsTrimmed(cells []uv.Cell) (string, bool) {
	end := 0
	for x := len(cells) - 1; x >= 0; x-- {
		cell := &cells[x]
		if cell.Width == 0 {
			end = x + 1
			break
		}
		content := sanitizeCellContent(cell.Content)
		if (content != "" && content != " ") || !cell.Style.IsZero() {
			end = min(len(cells), x+max(1, cell.Width))
			break
		}
	}
	if end == 0 {
		return "", false
	}
	var line strings.Builder
	line.Grow(end + 16)
	var lastStyle uv.Style
	style := ""
	for x := range end {
		cell := &cells[x]
		if cell.Width == 0 {
			continue
		}
		if !cell.Style.Equal(&lastStyle) {
			lastStyle = cell.Style
			next := ""
			if !cell.Style.IsZero() {
				next = cell.Style.String()
			}
			if next != style {
				line.WriteString("\x1b[0m")
				line.WriteString(next)
				style = next
			}
		}
		content := sanitizeCellContent(cell.Content)
		if content == "" {
			content = " "
		}
		line.WriteString(content)
	}
	line.WriteString("\x1b[0m")
	return line.String(), true
}

func renderLineTrimmed(width int, at func(int) *uv.Cell) (string, bool) {
	end := 0
	for x := width - 1; x >= 0; x-- {
		cell := at(x)
		if cell == nil {
			continue
		}
		if cell.Width == 0 {
			end = x + 1
			break
		}
		content := sanitizeCellContent(cell.Content)
		if (content != "" && content != " ") || !cell.Style.IsZero() {
			end = min(width, x+max(1, cell.Width))
			break
		}
	}
	if end == 0 {
		return "", false
	}
	return renderRow(end, at), true
}

func renderRow(width int, at func(int) *uv.Cell) string {
	return renderRowSelected(width, at, nil)
}

func renderRowSelected(width int, at func(int) *uv.Cell, selected func(int) bool) string {
	var line strings.Builder
	line.Grow(width + 16)
	var lastStyle uv.Style
	style := ""
	sel := false
	for x := range width {
		cell := at(x)
		wantSel := selected != nil && selected(x)
		if cell == nil {
			if style != "" || sel != wantSel {
				line.WriteString("\x1b[0m")
				lastStyle = uv.Style{}
				style = ""
				sel = wantSel
				if sel {
					line.WriteString("\x1b[7m")
				}
			}
			line.WriteByte(' ')
			continue
		}
		if cell.Width == 0 {
			continue
		}
		if !wantSel && selected != nil && cell.Width > 1 {
			for col := x + 1; col < min(width, x+cell.Width); col++ {
				if selected(col) {
					wantSel = true
					break
				}
			}
		}
		next := style
		if !cell.Style.Equal(&lastStyle) {
			lastStyle = cell.Style
			if cell.Style.IsZero() {
				next = ""
			} else {
				next = cell.Style.String()
			}
		}
		if next != style || wantSel != sel {
			line.WriteString("\x1b[0m")
			line.WriteString(next)
			if wantSel {
				line.WriteString("\x1b[7m")
			}
			style = next
			sel = wantSel
		}
		// Only generated SGR plus printable cell content leave this renderer.
		// OSC title/clipboard/hyperlinks, DCS and terminal queries stay in the emulator.
		content := sanitizeCellContent(cell.Content)
		if content == "" {
			content = " "
		}
		line.WriteString(content)
	}
	line.WriteString("\x1b[0m")
	return line.String()
}

func sanitizeCellContent(raw string) string {
	if len(raw) == 0 {
		return ""
	}
	if len(raw) == 1 {
		b := raw[0]
		if b >= 0x20 && b != 0x7f {
			return raw
		}
		return ""
	}
	clean := true
	for _, r := range raw {
		if unicode.IsControl(r) {
			clean = false
			break
		}
	}
	if clean {
		return raw
	}
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, raw)
}
