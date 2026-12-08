// Port of the `#[cfg(test)]` methods of mj-controller/src/controller/worker_launch.rs,
// which other tests of this package use.

package controller

import (
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/workerlaunch"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

func (c *Controller) awsCredentialSource(sessionID string) (*core.AwsCredentialSource, error) {
	return workerlaunch.AwsCredentialSource(&c.Config, &c.State, sessionID)
}

// A notice for the person when the profile's `[profiles.<id>.aws]` role
// cannot apply to this session, and why: its target is raw local or EC2,
// or sets its own AWS credentials, or the profile is not a Bedrock one.
func (c *Controller) awsRoleNotice(sessionID string) (string, bool, error) {
	return workerlaunch.AwsRoleNotice(&c.Config, &c.State, sessionID)
}

// The launch config for a session, including what depends on its
// sub-agent role. The first launch and every relaunch use this, so a
// relaunched worker keeps its delegation tools and a relaunched child
// keeps its parent's workspace.
func (c *Controller) sessionLaunchConfig(sessionID string, backend *core.TargetsTargetLocator, history workerstaging.LaunchHistory) (core.WorkerLaunchConfig, *core.ProjectMemoryLaunchConfig, string, error) {
	return workerlaunch.SessionLaunchConfig(&c.Config, &c.State, sessionID, backend, history)
}
