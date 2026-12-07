package tui

import (
	"strings"

	"github.com/charmbracelet/x/ansi"
)

func (m model) agentsView(width int) []string {
	t, p := m.locale().Text, m.palette()
	lines := []string{
		m.header(width),
		"",
		m.tabs(width),
		p.rule(width),
		"",
		t("agents_preview_hint"),
	}
	return append(lines, p.muted.Render(ansi.Truncate(strings.TrimSpace(m.status(width)), width, "…")))
}
