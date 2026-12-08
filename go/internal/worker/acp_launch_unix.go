// Part of the port of mj-worker/src/acp/launch.rs: the items Rust builds
// only on Unix.

package worker

import (
	"path/filepath"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// launchUtilMcpSocket is the worker's utility socket for a harness that
// lacks some Claude Code utility tool, nil for one that has them all.
func launchUtilMcpSocket(root string, harness core.HarnessKind, githubSubscribe bool, profileRegistration bool) *UtilMcpSocket {
	if !supportsWorkerIntegrations() {
		return nil
	}
	if core.UtilMcpCapabilitiesForLaunch(harness, githubSubscribe).IsEmpty() {
		return nil
	}
	return &UtilMcpSocket{Path: filepath.Join(root, UtilMCPSocket), GithubSubscribe: githubSubscribe, ProfileRegistration: profileRegistration}
}

// launchSubagentMcpSocket is the worker's sub-agent socket a launch
// configuration offers in the given role, nil without one. Initial startup
// and an in-place reload both build it here.
func launchSubagentMcpSocket(root string, config *core.WorkerLaunchConfig, role *core.SubagentMcpRole, profileRegistration bool) *SubagentMcpSocket {
	if !supportsWorkerIntegrations() || role == nil {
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
