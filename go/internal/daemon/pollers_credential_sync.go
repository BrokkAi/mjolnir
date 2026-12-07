// Port of mj-daemon/src/pollers/credential_sync.rs.

package daemon

import (
	"context"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// One immediate sync and notice per session per cooldown for an empty prompt
// response, so a harness that repeats it does not flood the UI. An
// authentication failure is never held back (#1547): repeating it is
// idempotent (a push happens only when the profile's token differs from the
// session's, a refusal is recorded once per token), and holding it let the
// decision run on a later snapshot that mistook a renewal for a refusal.
const ImmediateCredentialSyncCooldown time.Duration = 5 * 60 * time.Second

type pendingCredentialSync struct {
	signal    core.CredentialSyncSignal
	profileID string
}

// Deduplicates the actor's sticky failure marker while retaining a newer
// failure until its session cooldown expires.
//
// Rust derives: Debug, Default
type CredentialSyncSignalTracker struct {
	handledOrdinals map[string]uint64
	lastAttempts    map[string]time.Time
	pending         map[string]pendingCredentialSync
}

func (c *CredentialSyncSignalTracker) Observe(sessionID string, profileID string, signalArg core.CredentialSyncSignal) {
	panic("unported: mj-daemon/src/pollers/credential_sync.rs CredentialSyncSignalTracker::observe")
}

func (c *CredentialSyncSignalTracker) drainDue(now time.Time) []struct {
	V0 string
	V1 core.CredentialSyncCause
} {
	panic("unported: mj-daemon/src/pollers/credential_sync.rs CredentialSyncSignalTracker::drain_due")
}

func ScheduleDueCredentialSyncs(tracker *CredentialSyncSignalTracker, credentialSync *core.CredentialSyncHandle, rejected *controller.Mutex[core.RejectedLogins], now time.Time) {
	panic("unported: mj-daemon/src/pollers/credential_sync.rs schedule_due_credential_syncs")
}

func currentProfileLogin(ctx context.Context, profile *core.HarnessProfile) (core.LoginFingerprint, error) {
	panic("unported: mj-daemon/src/pollers/credential_sync.rs current_profile_login")
}

// Turns finished credential syncs into UI notices.
//
// The periodic cycle revisits every profile, so a session that keeps failing
// the same way would post the same notice forever. The last failure message
// per key is remembered and only a changed one speaks up again. Keys are the
// profile for a whole-sync failure and the profile plus session for a
// per-session failure.
//
// Rust derives: Debug, Default
type CredentialSyncNotices struct {
	lastFailures map[struct {
		V0 string
		V1 *string
		V2 *core.SyncStep
	}]string
}

func LogCredentialSyncActions(result *core.CredentialSyncResult) {
	panic("unported: mj-daemon/src/pollers/credential_sync.rs log_credential_sync_actions")
}

// One credential-sync notice and whether it only reports routine syncs.
type CredentialNotice struct {
	Text    string
	Routine bool
}

// The notice with the one decision about how loudly to log it. A routine
// summary of syncs that went well is not a warning; a failure, an
// authentication problem, or anything the person has to act on is.
func (c *CredentialSyncNotices) LeveledNotice(result *core.CredentialSyncResult, state *core.StateState, loginVerdict core.LoginFailureVerdict) (CredentialNotice, bool) {
	panic("unported: mj-daemon/src/pollers/credential_sync.rs CredentialSyncNotices::leveled_notice")
}
