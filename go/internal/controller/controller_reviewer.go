// Port of mj-controller/src/controller/reviewer.rs.

// Launch settings and private MCP configuration for reviewer child sessions.

package controller

import (
	"errors"
	"maps"
	"slices"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

func (c *Controller) ReviewerLaunchConfig(sessionID string, profileID string, generation uint64, mcpServers []core.ReviewMcpServer) (core.ReviewerLaunchConfig, error) {
	profile, ok := c.Config.EnabledProfile(profileID)
	if !ok {
		return core.ReviewerLaunchConfig{}, errors.New("reviewer profile is unavailable")
	}
	session := c.State.Sessions.GetShared(sessionID)
	if session == nil {
		return core.ReviewerLaunchConfig{}, errors.New("review parent is missing")
	}
	runtime, err := session.TargetRuntimeSettings(&c.Config)
	if err != nil {
		return core.ReviewerLaunchConfig{}, err
	}
	// The reviewer is a child of session and registers with the policy a
	// child records (registerSubagentInner): the parent's opt-out or the
	// configuration's.
	site, err := runtime.LaunchSite(c.Config.Github.WithholdsCredentials(session.NoGithubCredentials))
	if err != nil {
		return core.ReviewerLaunchConfig{}, err
	}
	if reason, refused := profile.RefusalAt(profileID, site); refused {
		return core.ReviewerLaunchConfig{}, core.ProfileRefusal(profileID, reason)
	}
	executionPolicy := runtime.ExecutionPolicy
	bridgeCommand, bridgeArgs := workerstaging.BridgeLaunch(profile.Kind, executionPolicy)
	// The reviewer's launch is built from its profile like any session's,
	// so its environment values are not recorded here: the record outlives
	// a rotated secret and must not hold one. Only the names to remove are
	// recorded.
	environment := maps.Clone(profile.Environment.Resolved(runtime.HostOS()))
	if environment == nil {
		environment = map[string]string{}
	}
	delete(environment, profile.HomeEnv())
	excludedEnvironment := profile.ExcludeHarnessEnvironment(environment)
	return core.ReviewerLaunchConfig{
		Role:                core.ReviewChildRoleReviewer,
		ProfileID:           profileID,
		Harness:             profile.Kind,
		BridgeCommand:       bridgeCommand,
		BridgeArgs:          bridgeArgs,
		Environment:         map[string]string{},
		ExcludedEnvironment: excludedEnvironment,
		ExecutionPolicy:     executionPolicy,
		Model:               nil,
		Effort:              nil,
		FastMode:            nil,
		Generation:          generation,
		// Keep ownership metadata for approval policy even when connection
		// configuration lives in the staged profile. The worker owns ACP delivery.
		MCPServers: slices.Clone(mcpServers),
	}, nil
}
