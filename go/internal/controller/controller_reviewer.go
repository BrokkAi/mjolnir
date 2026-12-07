// Port of mj-controller/src/controller/reviewer.rs.

// Launch settings and private MCP configuration for reviewer child sessions.

package controller

import (
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func (c *Controller) ReviewerLaunchConfig(sessionID string, profileID string, generation uint64, mcpServers []core.ReviewMcpServer) (core.ReviewerLaunchConfig, error) {
	panic("unported: mj-controller/src/controller/reviewer.rs Controller::reviewer_launch_config")
}
