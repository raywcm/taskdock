package tui

import (
	"slices"

	"github.com/raywcm/taskdock/internal/protocol"
	"github.com/raywcm/taskdock/internal/task"
)

// Capabilities required by the TUI for full session preview and attach support.
var requiredBrokerCapabilities = []string{
	protocol.AttachModesCapability,
	protocol.SnapshotCapability,
	protocol.AltScreenStateCapability,
	protocol.DeltaReplayCapability,
	protocol.ExpandHistoryCapability,
	protocol.PreviewStreamCapability,
}

// A nil capability list means the broker was not probed (for example a
// finished task) rather than an unsupported broker.
func brokerOutdated(r task.Record) bool {
	if r.BrokerCapabilities == nil {
		return false
	}
	for _, capability := range requiredBrokerCapabilities {
		if !slices.Contains(r.BrokerCapabilities, capability) {
			return true
		}
	}
	return false
}
