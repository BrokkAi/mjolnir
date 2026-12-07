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
	panic("unported: mj-controller/src/controller/credential_targets.rs credential_sync_targets")
}

func CredentialSyncTargetsWithAuth(controller *Controller, schemes map[string]bool) []core.CredentialSyncTarget {
	panic("unported: mj-controller/src/controller/credential_targets.rs credential_sync_targets_with_auth")
}

func StagedCredentialSessions(controller *Controller) sessionruntime.StagedCredentialSessions {
	panic("unported: mj-controller/src/controller/credential_targets.rs staged_credential_sessions")
}

func StagedCredentialSessionsWithCache(controller *Controller, wakes *sessionruntime.CredentialWakes, cancellation context.Context, reprobeNonOwned bool) sessionruntime.StagedCredentialSessions {
	panic("unported: mj-controller/src/controller/credential_targets.rs staged_credential_sessions_with_cache")
}

func CredentialSyncTargetsFromSources(controller *Controller, schemes map[string]bool, staged sessionruntime.StagedCredentialSessions) []core.CredentialSyncTarget {
	panic("unported: mj-controller/src/controller/credential_targets.rs credential_sync_targets_from_sources")
}

// Revalidate a copied target while holding background admission: a lifecycle
// may have completed since the dashboard published its target list.
func CredentialSyncTargetIsCurrent(controller Controller, candidate *core.CredentialSyncTarget) bool {
	panic("unported: mj-controller/src/controller/credential_targets.rs credential_sync_target_is_current")
}
