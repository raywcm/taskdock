package tui

import (
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
	"github.com/raywcm/taskdock/internal/protocol"
	"github.com/raywcm/taskdock/internal/task"
)

func currentBrokerCapabilities() []string {
	return append([]string(nil), requiredBrokerCapabilities...)
}

func TestBrokerOutdated(t *testing.T) {
	supported := task.Record{BrokerCapabilities: currentBrokerCapabilities()}
	if brokerOutdated(supported) {
		t.Fatal("broker with all required capabilities marked outdated")
	}
	if brokerOutdated(task.Record{}) {
		t.Fatal("unprobed broker marked outdated")
	}
	old := task.Record{BrokerCapabilities: []string{}}
	if !brokerOutdated(old) {
		t.Fatal("broker without required capabilities not marked outdated")
	}
	for _, missing := range requiredBrokerCapabilities {
		caps := make([]string, 0, len(requiredBrokerCapabilities)-1)
		for _, c := range requiredBrokerCapabilities {
			if c != missing {
				caps = append(caps, c)
			}
		}
		if !brokerOutdated(task.Record{BrokerCapabilities: caps}) {
			t.Fatalf("broker missing %s not marked outdated", missing)
		}
	}
	unknownOnly := task.Record{BrokerCapabilities: []string{protocol.IdleInputCapability}}
	if !brokerOutdated(unknownOnly) {
		t.Fatal("broker with only legacy capabilities not marked outdated")
	}
}

func TestSessionRowShowsOutdatedBrokerMarker(t *testing.T) {
	m := readyModel(t)
	old := m.tasks[0]
	old.BrokerCapabilities = []string{}
	m.tasks[0] = old
	view := ansi.Strip(m.View().Content)
	if !strings.Contains(view, "中文会话 version outdated") {
		t.Fatalf("outdated broker marker missing from session row: %q", view)
	}

	m.settings.Language = "zh-CN"
	if view := ansi.Strip(m.View().Content); !strings.Contains(view, "中文会话 版本过期") {
		t.Fatalf("localized outdated broker marker missing: %q", view)
	}

	m = readyModel(t)
	m.tasks[0].BrokerCapabilities = currentBrokerCapabilities()
	if view := ansi.Strip(m.View().Content); strings.Contains(view, "version outdated") {
		t.Fatalf("supported broker marked outdated: %q", view)
	}
}
