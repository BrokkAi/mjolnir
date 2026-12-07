// Port of mj-daemon/src/daemon/snapshot.rs.

package daemon

import (
	"context"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

// Derived worker facts, rebuilt on attachment. Records and configuration are
// read afresh when retrying work after gate contention or a policy deadline.
type backgroundPolicyState struct {
	quiet       bool
	workerBuild *string
	// Why the worker is not replaceable while the session is otherwise idle;
	// empty otherwise. Kept to log a change once, not on every view.
	idleReplacementBlockers []string
}

func (r *RuntimeState) removedHostObservations() []struct {
	V0 string
	V1 string
} {
	panic("unported: mj-daemon/src/daemon/snapshot.rs RuntimeState::removed_host_observations")
}

func (r *RuntimeState) observeBackgroundPolicy(session *core.SessionRecord, config *core.SharedSnapshot[core.Config], policy *backgroundPolicyState) {
	panic("unported: mj-daemon/src/daemon/snapshot.rs RuntimeState::observe_background_policy")
}

// Quiet workers need no new view to retry a skipped or delayed operation.
// This only queues observations; coordinators perform the actual I/O.
func (r *RuntimeState) refreshBackgroundPolicies() {
	panic("unported: mj-daemon/src/daemon/snapshot.rs RuntimeState::refresh_background_policies")
}

func (r *RuntimeState) ReloadController(ctx context.Context) error {
	panic("unported: mj-daemon/src/daemon/snapshot.rs RuntimeState::reload_controller")
}

// Definitive missing-target evidence belongs to the daemon, including
// when no terminal is attached. Generic connection failures stay transient.
func (r *RuntimeState) missingTargetRecord(sessionID string, view *client.ManagedSessionView) (string, string, bool) {
	panic("unported: mj-daemon/src/daemon/snapshot.rs RuntimeState::missing_target_record")
}

func (r *RuntimeState) persistMissingTarget(ctx context.Context, sessionID string, detail string, observedUpdatedAt string) {
	panic("unported: mj-daemon/src/daemon/snapshot.rs RuntimeState::persist_missing_target")
}

func (r *RuntimeState) persistRemovedHost(ctx context.Context, sessionID string, detail string, observedUpdatedAt string) {
	panic("unported: mj-daemon/src/daemon/snapshot.rs RuntimeState::persist_removed_host")
}

func (r *RuntimeState) persistMissingTargetInner(ctx context.Context, sessionID string, detail string, observedUpdatedAt string, checkRemoved bool) {
	panic("unported: mj-daemon/src/daemon/snapshot.rs RuntimeState::persist_missing_target_inner")
}

func (r *RuntimeState) reportMissingTargetRetry(sessionID string, errorArg error, reported *bool) {
	panic("unported: mj-daemon/src/daemon/snapshot.rs RuntimeState::report_missing_target_retry")
}

// Capture durable/lifecycle ownership for reported harness failures.
// Current workers decide expiry; only old protocols use the actor clock.
func (r *RuntimeState) harnessFailureRecord(id string) (string, bool) {
	panic("unported: mj-daemon/src/daemon/snapshot.rs RuntimeState::harness_failure_record")
}

// Fail one session whose harness never became usable, so it stops looking
// like a session a driver can wait for.
func (r *RuntimeState) failUnreadySession(ctx context.Context, sessionID string, failure sessionruntime.HarnessStartupFailure) (bool, error) {
	panic("unported: mj-daemon/src/daemon/snapshot.rs RuntimeState::fail_unready_session")
}

func (r *RuntimeState) publishSession(ctx context.Context, sessionID string, view client.ManagedSessionView) error {
	panic("unported: mj-daemon/src/daemon/snapshot.rs RuntimeState::publish_session")
}

// Persist before publishing; the mutex orders concurrent operator toggles.
func (r *RuntimeState) SetOperatorAway(ctx context.Context, away bool) error {
	panic("unported: mj-daemon/src/daemon/snapshot.rs RuntimeState::set_operator_away")
}

func (r *RuntimeState) persistOperatorAway(ctx context.Context, away bool) ([]string, error) {
	panic("unported: mj-daemon/src/daemon/snapshot.rs RuntimeState::persist_operator_away")
}

func (r *RuntimeState) deliverOperatorAway(ctx context.Context, ids []string) {
	panic("unported: mj-daemon/src/daemon/snapshot.rs RuntimeState::deliver_operator_away")
}

func syncRoleAssignments(config *core.Config) {
	panic("unported: mj-daemon/src/daemon/snapshot.rs sync_role_assignments")
}
