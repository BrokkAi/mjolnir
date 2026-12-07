// Port of mj-controller/src/controller/credential_targets.rs.

// Which sessions the daemon keeps supplied with credentials, asked of a
// `Controller`. The answers come from `crate::worker_client`, which reads the
// same configuration and records.

package controller

import (
	"context"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

func CredentialSyncTargets(controller *Controller) []core.CredentialSyncTarget {
	return sessionruntime.CredentialSyncTargets(&controller.Config, &controller.State)
}

func CredentialSyncTargetsWithAuth(controller *Controller, schemes map[string]bool) []core.CredentialSyncTarget {
	return sessionruntime.CredentialSyncTargetsWithAuth(&controller.Config, &controller.State, schemes)
}

func StagedCredentialSessions(controller *Controller) sessionruntime.StagedCredentialSessions {
	return sessionruntime.StagedCredentialSessionsOf(&controller.Config, &controller.State)
}

func StagedCredentialSessionsWithCache(controller *Controller, wakes *sessionruntime.CredentialWakes, cancellation context.Context, reprobeNonOwned bool) sessionruntime.StagedCredentialSessions {
	if cancellation == nil {
		cancellation = context.Background()
	}
	return sessionruntime.StagedCredentialSessionsWithCache(cancellation, &controller.Config, &controller.State, wakes, reprobeNonOwned)
}

func CredentialSyncTargetsFromSources(controller *Controller, schemes map[string]bool, staged sessionruntime.StagedCredentialSessions) []core.CredentialSyncTarget {
	return sessionruntime.CredentialSyncTargetsFromSources(&controller.Config, &controller.State, schemes, staged)
}

// Revalidate a copied target while holding background admission: a lifecycle
// may have completed since the dashboard published its target list.
func CredentialSyncTargetIsCurrent(controller Controller, candidate *core.CredentialSyncTarget) bool {
	return sessionruntime.CredentialSyncTargetIsCurrent(&controller.Config, controller.State, candidate)
}
