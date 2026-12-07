// Port of mj-session-runtime/src/worker_client/credential_targets.rs.

// Which sessions the daemon keeps supplied with credentials.

package sessionruntime

import (
	"context"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/workerlaunch"
)

// StagedCredentialSessions maps a session id to who owns its staged profile
// home.
type StagedCredentialSessions = map[string]workerlaunch.StagedProfileOwnership

// CredentialSyncTargets are the sessions whose worker can answer credential
// requests right now. Sessions still provisioning or already disconnected
// would only produce connection errors, so they stay out.
//
// Every session runs from a staged home of its own, on this machine as on any
// other target, so each one is reconciled the same way. The one exception is
// a local session an earlier release started from the profile home itself. Its
// worker still reads that home, so a push would replace the person's own
// skills tree; it is left out until it is next staged (see
// `workerlaunch.LocalProfileHomes`). A local session whose login file links
// to the profile's own keeps its skills sync but skips the login file, which
// is already the profile's.
func CredentialSyncTargets(config *core.Config, state *core.State) []core.CredentialSyncTarget {
	panic("unported: mj-session-runtime/src/worker_client/credential_targets.rs credential_sync_targets")
}

func CredentialSyncTargetsWithAuth(config *core.Config, state *core.State, schemes map[string]bool) []core.CredentialSyncTarget {
	panic("unported: mj-session-runtime/src/worker_client/credential_targets.rs credential_sync_targets_with_auth")
}

func StagedCredentialSessionsOf(config *core.Config, state *core.State) StagedCredentialSessions {
	panic("unported: mj-session-runtime/src/worker_client/credential_targets.rs staged_credential_sessions")
}

// StagedCredentialSessionsWithCache returns owned homes. With an attachment
// owner (wakes), remote probes run independently and their cached
// observations are reused until reconnect. ctx cancels the probes.
func StagedCredentialSessionsWithCache(ctx context.Context, config *core.Config, state *core.State, wakes *CredentialWakes, reprobeNonOwned bool) StagedCredentialSessions {
	panic("unported: mj-session-runtime/src/worker_client/credential_targets.rs staged_credential_sessions_with_cache")
}

func CredentialSyncTargetsFromSources(config *core.Config, state *core.State, schemes map[string]bool, staged StagedCredentialSessions) []core.CredentialSyncTarget {
	panic("unported: mj-session-runtime/src/worker_client/credential_targets.rs credential_sync_targets_from_sources")
}

func TargetSyncsGithubToken(target core.TargetLocator) bool {
	panic("unported: mj-session-runtime/src/worker_client/credential_targets.rs target_syncs_github_token")
}

// CredentialSyncTargetIsCurrent revalidates a copied target while holding
// background admission: a lifecycle may have completed since the dashboard
// published its target list.
func CredentialSyncTargetIsCurrent(config *core.Config, state core.State, candidate *core.CredentialSyncTarget) bool {
	panic("unported: mj-session-runtime/src/worker_client/credential_targets.rs credential_sync_target_is_current")
}
