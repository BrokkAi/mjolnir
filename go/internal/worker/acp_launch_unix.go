//go:build unix

// Part of the port of mj-worker/src/acp/launch.rs: the items Rust builds
// only on Unix.

package worker

import (
	"path/filepath"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// launchClaudeMcpSocket is the worker's utility socket for a harness that
// lacks some Claude Code utility tool, nil for one that has them all.
func launchClaudeMcpSocket(root string, harness core.HarnessKind, profileRegistration bool) *ClaudeMcpSocket {
	if core.ClaudeMcpCapabilitiesForHarness(harness).IsEmpty() {
		return nil
	}
	return &ClaudeMcpSocket{Path: filepath.Join(root, ClaudeMCPSocket), ProfileRegistration: profileRegistration}
}

// launchSubagentMcpSocket is the worker's sub-agent socket a launch
// configuration offers in the given role, nil without one. Initial startup
// and an in-place reload both build it here.
func launchSubagentMcpSocket(root string, config *core.WorkerLaunchConfig, role *core.SubagentMcpRole, profileRegistration bool) *SubagentMcpSocket {
	if role == nil {
		return nil
	}
	return &SubagentMcpSocket{
		Path:                 filepath.Join(root, SubagentSocket),
		Role:                 *role,
		Oracle:               config.Oracle,
		OrchestratorsEnabled: config.OrchestratorsEnabled,
		SubtleSubagents:      config.SubtleSubagents,
		ReviewTools:          config.ReviewTools(),
		ProfileRegistration:  profileRegistration,
	}
}
