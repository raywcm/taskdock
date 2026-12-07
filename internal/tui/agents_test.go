package tui

import (
	"context"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

func TestOptionalAgentsTab(t *testing.T) {
	backend := &fakeBackend{}
	plain := newModel(context.Background(), backend, nil, Options{})
	if plain.tabTotal() != 2 || strings.Contains(plain.tabs(120), "Agents") {
		t.Fatal("component appeared without agentctl")
	}
	enabled := newModel(context.Background(), backend, nil, Options{AgentctlPath: "/test/agentctl"})
	if enabled.tabTotal() != 3 || !strings.Contains(enabled.tabs(120), "Agents") {
		t.Fatal("missing optional component")
	}
	enabled.selectTab(tabSettings)
	next, _ := enabled.Update(tea.KeyPressMsg{Code: tea.KeyTab})
	result := next.(model)
	if result.tab != tabAgents || result.selected.Kind != "" || result.quitting {
		t.Fatal("tab did not select Agents tab")
	}
	escNext, _ := result.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	escResult := escNext.(model)
	if escResult.tab != tabRunning || escResult.quitting {
		t.Fatal("Esc on Agents tab did not return to Running tab")
	}
	enterNext, _ := result.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	enterResult := enterNext.(model)
	if enterResult.selected.Kind != "agents" || !enterResult.quitting {
		t.Fatal("Enter on Agents tab did not request native agents attach")
	}
}

func TestAgentsResponsiveGeometry(t *testing.T) {
	for _, size := range [][2]int{{160, 40}, {80, 18}, {40, 10}, {26, 9}, {20, 6}, {12, 5}} {
		m := newModel(context.Background(), &fakeBackend{}, nil, Options{AgentctlPath: "/test/agentctl"})
		m.tab = tabAgents
		m.width, m.height = size[0], size[1]
		lines := strings.Split(m.View().Content, "\n")
		if len(lines) > m.height {
			t.Fatalf("%v: height %d", size, len(lines))
		}
		for _, line := range lines {
			if ansi.StringWidth(line) > m.width {
				t.Fatalf("%v: overflowing line %q", size, line)
			}
		}
	}
}
