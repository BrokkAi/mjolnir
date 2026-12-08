// Port of mj-daemon/src/daemon/resume.rs.

package daemon

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessionwiki"
)

const archiveHandoffRefusal = "archive_handoff_yield"

// One selection for both archive execution and its reclaimable preview.
// Rust: `RuntimeState::archive_selection`.
func runtimeStateArchiveSelection(controllerArg *controller.Controller, now time.Time, days uint32) (sessionwiki.ArchiveSelection, error) {
	panic("unported: mj-daemon/src/daemon/resume.rs RuntimeState::archive_selection")
}

// Reserve the host resources a resume would create before its potentially
// long preflight begins. The lease lives until the daemon has published
// the resumed session as `Provisioning` or the lifecycle ends.
func (r *RuntimeState) reserveResumeContainerCapacity(ctx context.Context, request *client.ResumeSessionRequest) (containerCapacityLease, bool, error) {
	panic("unported: mj-daemon/src/daemon/resume.rs RuntimeState::reserve_resume_container_capacity")
}

func (r *RuntimeState) lossAffectedWorkerIsAttached(ctx context.Context, sessionID string) (bool, error) {
	panic("unported: mj-daemon/src/daemon/resume.rs RuntimeState::loss_affected_worker_is_attached")
}

// Inspect the actor's attachment before probing a target for explicit recovery.
func (r *RuntimeState) inspectDisconnectedTarget(ctx context.Context, session *core.SessionRecord, control *LifecycleControl) (controller.ConfirmedTargetLoss, bool, error) {
	panic("unported: mj-daemon/src/daemon/resume.rs RuntimeState::inspect_disconnected_target")
}

func (r *RuntimeState) admitDisconnectedTargetLoss(ctx context.Context, session *core.SessionRecord, control *LifecycleControl) (controller.ConfirmedTargetLoss, bool, error) {
	panic("unported: mj-daemon/src/daemon/resume.rs RuntimeState::admit_disconnected_target_loss")
}

// Resume a session, and return nothing.
//
// This used to answer with the whole `MaterializedSession`. That reply
// travels as one JSON frame against `MAX_FRAME_BYTES`, so a session whose
// projection outgrew 8 MiB could not be resumed at all — it built a
// several-hundred-megabyte buffer and then refused to send it. The
// projection is already durable; a viewer reads it from the store.
func (r *RuntimeState) ResumeSession(ctx context.Context, request client.ResumeSessionRequest) error {
	panic("unported: mj-daemon/src/daemon/resume.rs RuntimeState::resume_session")
}

func (r *RuntimeState) startResumeSession(ctx context.Context, request client.ResumeSessionRequest, control LifecycleControl) (startedLifecycle, error) {
	panic("unported: mj-daemon/src/daemon/resume.rs RuntimeState::start_resume_session")
}

func (r *RuntimeState) startResumeSessionInner(ctx context.Context, request client.ResumeSessionRequest, control LifecycleControl, fromParent bool) (startedLifecycle, error) {
	panic("unported: mj-daemon/src/daemon/resume.rs RuntimeState::start_resume_session_inner")
}

func (r *RuntimeState) resumeOwnedChildren(ctx context.Context, parentID string, control *LifecycleControl) error {
	panic("unported: mj-daemon/src/daemon/resume.rs RuntimeState::resume_owned_children")
}

func (r *RuntimeState) startDestroyStoppedSession(ctx context.Context, sessionID string, branch controller.BranchDisposition) (startedLifecycle, error) {
	panic("unported: mj-daemon/src/daemon/resume.rs RuntimeState::start_destroy_stopped_session")
}

// Discard the record of a session that ended as `Lost`: its managed
// target is gone, it has no checkpoint to resume from, and the only
// action it still offers is Destroy. Keeping it would leave a tombstone
// the person has to find and delete by hand.
//
// The branch stays, and so does a checkout that holds uncommitted
// changes: nothing here was confirmed by a person, so nothing here may
// discard work. A teardown that fails leaves the row where it is, with
// its cause, and says so.
func (r *RuntimeState) discardLostSession(ctx context.Context, sessionID string) {
	panic("unported: mj-daemon/src/daemon/resume.rs RuntimeState::discard_lost_session")
}

// Archive every stopped session older than `older_than_days` whose
// conversation SessionWiki holds. Answers with how many were archived.
//
// The whole job belongs in a background task: it runs a full index sync,
// which walks every tool's store, and then one lifecycle per session.
func (r *RuntimeState) archiveAgedSessions(ctx context.Context, olderThanDays uint32) (int, error) {
	panic("unported: mj-daemon/src/daemon/resume.rs RuntimeState::archive_aged_sessions")
}

// Destroy a stopped session the way the archive job wants: the record,
// the checkpoint, and the attachments go, and the session's git branch
// goes only when another branch already contains all of its commits.
// A top-level conversation stays searchable and restorable through
// SessionWiki; child conversations are excluded.
func (r *RuntimeState) archiveStoppedSession(ctx context.Context, sessionID string) error {
	panic("unported: mj-daemon/src/daemon/resume.rs RuntimeState::archive_stopped_session")
}

// Answers with the managed checkout the teardown kept, if it kept one.
func (r *RuntimeState) tearDownStoppedSession(ctx context.Context, sessionID string, kind lifecycleKind, branch controller.BranchDisposition, checkout controller.CheckoutDisposition, loss *controller.ConfirmedTargetLoss) (string, bool, error) {
	panic("unported: mj-daemon/src/daemon/resume.rs RuntimeState::tear_down_stopped_session")
}

// Preserve a top-level session before destroy so its conversation remains
// searchable afterwards. Child sessions are excluded from the index.
//
// Waits at most [`mj_controller::sessionwiki::DESTROY_SYNC_WAIT`] for a sync
// pass, then indexes the sessions on their own. A destroy is never
// refused for this: when the index cannot take the sessions, the log
// says why and the destroy goes ahead.
func (r *RuntimeState) indexBeforeDestroy(ctx context.Context, sessionID string) {
	panic("unported: mj-daemon/src/daemon/resume.rs RuntimeState::index_before_destroy")
}

// Permanently destroy a session from any state, cancelling whatever
// lifecycle operation holds it first. Data loss is the caller's confirmed
// decision; see [`Controller::force_destroy_session`]. The session's git
// branch survives unless `branch` says to delete it.
func (r *RuntimeState) ForceDestroySession(ctx context.Context, sessionID string, branch controller.BranchDisposition) error {
	panic("unported: mj-daemon/src/daemon/resume.rs RuntimeState::force_destroy_session")
}

func (r *RuntimeState) recoverDestruction(ctx context.Context, sessionID string) error {
	panic("unported: mj-daemon/src/daemon/resume.rs RuntimeState::recover_destruction")
}

func (r *RuntimeState) startDestroySession(ctx context.Context, sessionID string, branch controller.BranchDisposition, kind lifecycleKind, index bool, request destroyRequest) (startedLifecycle, error) {
	panic("unported: mj-daemon/src/daemon/resume.rs RuntimeState::start_destroy_session")
}

// Destroys one finished reviewer child the way a parent's suspend stops
// its sub-agents. The review host's closer owns the decision that the
// review is over and retries this with backoff; a child already gone is
// the caller's business, not an error here.
func (r *RuntimeState) destroyReviewerChild(ctx context.Context, child string) error {
	panic("unported: mj-daemon/src/daemon/resume.rs RuntimeState::destroy_reviewer_child")
}

// Destroy a parent's sub-agents, each with its own subtree, all at once.
// Each child has its own lifecycle entry, worker and record, so nothing
// orders them; one after another, a tree of a few hundred descendants
// took minutes. Every child settles before this returns, so the caller
// never tears down the parent under a child still stopping, and every
// failure is reported. `requested_session_id` names the session the user
// acted on, for notices; without it each child is its own request.
func (r *RuntimeState) stopSubagents(ctx context.Context, children []string, kind lifecycleKind, requestedSessionID *string) error {
	panic("unported: mj-daemon/src/daemon/resume.rs RuntimeState::stop_subagents")
}

func (r *RuntimeState) stopSubagentsWithLoss(ctx context.Context, children []string, kind lifecycleKind, requestedSessionID *string, loss *controller.ConfirmedTargetLoss) error {
	panic("unported: mj-daemon/src/daemon/resume.rs RuntimeState::stop_subagents_with_loss")
}

// [`Self::force_destroy_session`] for `session_id` and, first, its
// sub-agents. `kind` is `ForceDestroy`, or `StopSubagent` for a sub-agent
// its parent's suspend stops; its own sub-agents go the same way.
func (r *RuntimeState) destroyIndexedTree(ctx context.Context, sessionID string, branch controller.BranchDisposition, kind lifecycleKind, requestedSessionID string, loss *controller.ConfirmedTargetLoss) error {
	panic("unported: mj-daemon/src/daemon/resume.rs RuntimeState::destroy_indexed_tree")
}

func (r *RuntimeState) startDestroyIndexedTree(ctx context.Context, sessionID string, branch controller.BranchDisposition, kind lifecycleKind, requestedSessionID string, operation struct {
	V0 bool
	V1 destroyRequest
}, inheritedLoss *controller.ConfirmedTargetLoss) (startedLifecycle, error) {
	panic("unported: mj-daemon/src/daemon/resume.rs RuntimeState::start_destroy_indexed_tree")
}

// How a destroy reached the daemon, which decides what a draining daemon may
// still do with it.
type destroyRequest int

const (
	// Its requester was answered "accepted" before it ran, or it tears down
	// part of a tree under such a request. Nothing about it is durable, so a
	// stop or handoff waits for it instead of refusing it (#1191).
	destroyRequestAccepted destroyRequest = iota
	// A client still waits for the receipt, and retries a refusal.
	destroyRequestAwaitingReceipt
	// Startup recovery of a destroy an earlier daemon began. The next daemon
	// starts it again.
	destroyRequestRecovery
)

func (d destroyRequest) lifecycleStart(key string) lifecycleStart {
	start := lifecycleStartRequest(key, nil, nil)
	switch d {
	case destroyRequestAccepted:
		return start.holdingThroughDrain()
	case destroyRequestRecovery:
		return start.automatic()
	}
	return start
}

// Selected under lifecycle ownership, while the destroy's priority intent
// prevents queued operations from taking over during this bounded wait.
type lifecyclePreemption struct {
	result        lifecycleWatch
	tearingDown   bool
	restartIntent *string
	label         string
	operationID   string
}

// Rust: `LifecyclePreemption::begin`.
func lifecyclePreemptionBegin(active *activeLifecycle, sessionID string) lifecyclePreemption {
	var restartIntent *string
	if active.restartIntent != nil {
		intent := *active.restartIntent
		restartIntent = &intent
	}
	// A committed close is a teardown too: its checkpoint is sealed or
	// about to be, and cancelling it only strands the target (#1218).
	_, retiringContainer := active.phase.(lifecyclePhaseRetiringContainer)
	tearingDown := !core.PreemptionCancelsOwner(active.kind.isTeardown(), retiringContainer, active.control.isCommitted())
	// A teardown already under way is the fact this destroy wants, so
	// it is waited for, not cancelled half way: cancelling it is what
	// left a sub-agent's destroy "cancelled before its parent" when
	// the parent's destroy and the person's own destroy of the child
	// overlapped. Only one that outlives the wait is cancelled below.
	if !tearingDown {
		active.requestCancel(sessionID, "destroy preempted the operation")
	}
	return lifecyclePreemption{
		result:        active.result.Clone(),
		tearingDown:   tearingDown,
		restartIntent: restartIntent,
		label:         active.kind.label(),
		operationID:   active.operationID,
	}
}

// wait takes Rust's `self`: the preemption's receiver is dropped when it ends.
// A context that ends first ends the wait with its error, as the select that
// drops Rust's future does.
func (l *lifecyclePreemption) wait(ctx context.Context, state *RuntimeState, sessionID string) error {
	result := l.result
	defer result.Close()
	finished, err := waitForLifecycleResult(ctx, result)
	if err != nil {
		return err
	}
	if finished == lifecycleResultWaitTimedOut && l.tearingDown {
		// The control refuses this for a committed operation, which is
		// then reported as still running rather than waited for again.
		operationID := l.operationID
		cancelled := withOwner(state, func(owner *runtimeStateOwner) bool {
			active, ok := owner.lifecycle[sessionID]
			return ok && active.operationID == operationID &&
				active.requestCancel(sessionID, "destroy timed out waiting for teardown")
		})
		if !cancelled && result.Borrow() == nil {
			return fmt.Errorf("session %s is still finishing its %s, which can no longer be cancelled; try again when it ends", sessionID, l.label)
		}
		finished, err = waitForLifecycleResult(ctx, result)
		if err != nil {
			return err
		}
	}
	// The wait only returns once the watch holds a result or its
	// sender died; distinguish those two, and the timeout separately.
	switch finished {
	case lifecycleResultWaitPublished:
		if l.restartIntent != nil {
			if err := state.releaseRestartIntent(ctx, sessionID, *l.restartIntent); err != nil {
				return err
			}
		}
		return nil
	case lifecycleResultWaitEnded:
		return fmt.Errorf("daemon lifecycle operation stopped without a result for session %s", sessionID)
	default:
		return fmt.Errorf("session %s still has an operation that did not stop after cancellation; try again", sessionID)
	}
}

// How a wait for a lifecycle's result ended: Rust's
// `Result<Result<(), ()>, Elapsed>` as three names.
type lifecycleResultWait int

const (
	// The lifecycle published its result.
	lifecycleResultWaitPublished lifecycleResultWait = iota
	// The task ended without publishing one (`Ok(Err(()))`).
	lifecycleResultWaitEnded
	// The wait outlived `forceDestroyPreemptTimeout` (`Err(Elapsed)`).
	lifecycleResultWaitTimedOut
)

// Wait up to [`forceDestroyPreemptTimeout`] for a lifecycle to publish its
// result. The error is the context's, when it ends first.
func waitForLifecycleResult(ctx context.Context, result lifecycleWatch) (lifecycleResultWait, error) {
	waitCtx, cancel := context.WithTimeout(ctx, forceDestroyPreemptTimeout)
	defer cancel()
	_, err := result.WaitFor(waitCtx, func(published *lifecycleResult) bool { return published != nil })
	switch {
	case err == nil:
		return lifecycleResultWaitPublished, nil
	case ctx.Err() != nil:
		return 0, ctx.Err()
	case errors.Is(err, sessionruntime.ErrChannelClosed):
		return lifecycleResultWaitEnded, nil
	default:
		return lifecycleResultWaitTimedOut, nil
	}
}
