// Port of mj-controller/src/controller/new_session_preflight.rs.

// Shared project checks for new-session review. Call only in supervised background work.

package controller

import (
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Repository endpoints sanitized for presentation in either control surface.
type NewSessionRepository struct {
	ID            string
	FetchURL      string
	DefaultBranch string
	PushURLs      []string
}

// A repair proposal is returned before any remote branch checks are attempted.
type NewSessionPreflight struct {
	ProjectDirectory     *string
	ManagedWorktree      core.ManagedWorktreeOptions
	RemoteRepairs        []core.LocalRemoteRepair
	RemoteRepositories   []NewSessionRepository
	LocalChangesExcluded bool
	// Creating the session will turn its review off, so the person reads
	// why before choosing Create.
	ReviewTurnsOff bool
}

// Inspect the selected project without changing it. The caller owns the
// executor's cancellation and deadline, and any repair confirmation.
func (c *Controller) PreflightNewSession(bundleID string, targetID string, projectDirectory *string, executor core.CommandExecutor) (NewSessionPreflight, error) {
	panic("unported: mj-controller/src/controller/new_session_preflight.rs Controller::preflight_new_session")
}
