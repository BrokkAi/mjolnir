// Port of mj-daemon/src/daemon/close.rs.

package daemon

import (
	"context"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

type suspendInvocation string

const (
	suspendInvocationStandalone suspendInvocation = "Standalone"
	suspendInvocationWorkspace  suspendInvocation = "Workspace"
	suspendInvocationParent     suspendInvocation = "Parent"
	suspendInvocationRecovery   suspendInvocation = "Recovery"
)

func releaseIdleWorkspaceLeases(ctx context.Context, leases []controller.IdleWorkspaceLease) error {
	panic("unported: mj-daemon/src/daemon/close.rs release_idle_workspace_leases")
}

// Lease a running worker, or accept a parked session whose foreground
// admission already prevents unparking. `parent` keeps the original refusal
// text for the session being repaired.
func acquireSuspendBlockerLease(ctx context.Context, runtimeArg *RuntimeState, sessionID string, record *core.SessionRecord, admission *core.ForegroundAdmission, parent bool) (controller.IdleWorkspaceLease, bool, error) {
	panic("unported: mj-daemon/src/daemon/close.rs acquire_suspend_blocker_lease")
}

func (r *RuntimeState) RequestClose(sessionID string) {
	panic("unported: mj-daemon/src/daemon/close.rs RuntimeState::request_close")
}

func (r *RuntimeState) ClearCloseRequest(sessionID string) {
	panic("unported: mj-daemon/src/daemon/close.rs RuntimeState::clear_close_request")
}

func (r *RuntimeState) CloseIsRequested(sessionID string) bool {
	panic("unported: mj-daemon/src/daemon/close.rs RuntimeState::close_is_requested")
}

// Make the intent durable before an HTTP caller receives acceptance.
// Waiting and store writes happen in the action task, never the UI loop.
func (r *RuntimeState) PrepareSuspension(ctx context.Context, sessionID string) error {
	panic("unported: mj-daemon/src/daemon/close.rs RuntimeState::prepare_suspension")
}

func (r *RuntimeState) ResolveSuspendBlockers(ctx context.Context, sessionID string) (core.ResolveSuspendBlockersResponse, error) {
	panic("unported: mj-daemon/src/daemon/close.rs RuntimeState::resolve_suspend_blockers")
}

func (r *RuntimeState) SuspendPreflight(ctx context.Context, sessionID string, dryRun bool, withoutCheckpoint bool, historyOnly bool) (core.SuspendPreflight, error) {
	panic("unported: mj-daemon/src/daemon/close.rs RuntimeState::suspend_preflight")
}

func (r *RuntimeState) persistSuspensionIntent(ctx context.Context, sessionID string, consent *core.SuspendConsent, acceptedOrigins map[string]core.AcceptedOrigin, requireIdleQueues bool, resumeWithParent *bool) (core.SessionRecord, error) {
	panic("unported: mj-daemon/src/daemon/close.rs RuntimeState::persist_suspension_intent")
}

func (r *RuntimeState) SuspendSession(ctx context.Context, sessionID string) error {
	panic("unported: mj-daemon/src/daemon/close.rs RuntimeState::suspend_session")
}

func (r *RuntimeState) SuspendSessionWithConsent(ctx context.Context, sessionID string, consent core.SuspendConsent) error {
	panic("unported: mj-daemon/src/daemon/close.rs RuntimeState::suspend_session_with_consent")
}

func (r *RuntimeState) startSuspendSession(ctx context.Context, sessionID string, consent core.SuspendConsent) (startedLifecycle, error) {
	panic("unported: mj-daemon/src/daemon/close.rs RuntimeState::start_suspend_session")
}

func (r *RuntimeState) startSuspendSessionControlled(ctx context.Context, sessionID string, consent core.SuspendConsent, control LifecycleControl) (startedLifecycle, error) {
	panic("unported: mj-daemon/src/daemon/close.rs RuntimeState::start_suspend_session_controlled")
}

func (r *RuntimeState) recoverSuspension(ctx context.Context, sessionID string) error {
	panic("unported: mj-daemon/src/daemon/close.rs RuntimeState::recover_suspension")
}

func (r *RuntimeState) suspendWorkspaceMember(ctx context.Context, sessionID string) error {
	panic("unported: mj-daemon/src/daemon/close.rs RuntimeState::suspend_workspace_member")
}

func (r *RuntimeState) startSuspendSessionOrigin(ctx context.Context, sessionID string, consent core.SuspendConsent, control LifecycleControl, invocation suspendInvocation) (startedLifecycle, error) {
	panic("unported: mj-daemon/src/daemon/close.rs RuntimeState::start_suspend_session_origin")
}

// Stop every active Mjolnir sub-agent of a parent whose suspend or
// discard is about to close it, so only the parent is checkpointed.
//
// A close calls this after the parent's checkpoint is verified and
// recorded, and before the parent's relay is sealed: the children do not
// have to stop for the checkpoint, and a close that fails at its
// checkpoint (a full disk, an archive directory it cannot write, a dirty
// submodule) then leaves them running, with nothing to tell anyone.
//
// A child's durable output is the report it hands back, so a child is
// stopped and removed the way a destroy removes one, with no checkpoint
// of its own; sub-agents are excluded from SessionWiki. The children are
// listed on the parent's record before any
// of them is stopped, so the parent's model can be told about them when
// the parent resumes, or at once when the close fails after this and
// leaves the parent live.
//
// Every child must be stopped before the parent can retire shared files.
// A failed stop leaves its logical and physical ownership available for retry.
func (r *RuntimeState) stopBorrowedWorkers(ctx context.Context, parentSessionID string) error {
	panic("unported: mj-daemon/src/daemon/close.rs RuntimeState::stop_borrowed_workers")
}

// Suspend independently owned children after the parent has a verified checkpoint.
func (r *RuntimeState) suspendOwnedChildren(ctx context.Context, sessionID string) error {
	panic("unported: mj-daemon/src/daemon/close.rs RuntimeState::suspend_owned_children")
}

// [`Self::stop_borrowed_workers`] as the step a close runs once the
// parent's checkpoint is verified. With `commit`, the close first commits
// through its lifecycle control (see [`Self::commit_close`]).
func (r *RuntimeState) stopSubagentsBeforeClose(parentSessionID string, commit *LifecycleControl, cascadeOwned bool) controller.BeforeClose {
	panic("unported: mj-daemon/src/daemon/close.rs RuntimeState::stop_subagents_before_close")
}

// A close's point of no return: the step before it stops sub-agents,
// seals the relay or tears down the target, none of which a cancel can
// undo. The commit and a cancel race through the operation's control and
// exactly one wins. When the cancel won, the close stops here and unwinds
// the way a close that cannot proceed past its checkpoint does: the
// session keeps running, with the checkpoint it just verified.
//
// A close admitted on a record already past this point started
// committed; a commit never reverts, so that one goes on.
// Rust: `RuntimeState::commit_close`.
func runtimeStateCommitClose(control *LifecycleControl) error {
	panic("unported: mj-daemon/src/daemon/close.rs RuntimeState::commit_close")
}

// Tell a parent that is still live which of its sub-agents a suspend or
// a discard stopped before it failed.
//
// The list otherwise waits for the parent's next resume, and a parent
// that never stopped may not resume for a long time; meanwhile its model
// would wait on children that are gone, and the person would not know
// why. So the relay takes the note for the parent's next prompt now, and
// the conversation gets the line a resume records. A parent that is not
// live keeps the list for its resume, and so does one whose relay
// refuses the note.
func (r *RuntimeState) tellLiveParentAboutStoppedSubagents(ctx context.Context, parentSessionID string) {
	panic("unported: mj-daemon/src/daemon/close.rs RuntimeState::tell_live_parent_about_stopped_subagents")
}

// Forget a sub-agent whose stop failed: its record, its relation to the
// parent, its conversation and its attachments. Its worker lives on the
// parent's target, which the parent's suspend releases next.
func (r *RuntimeState) waitBeforeClose(ctx context.Context, sessionID string) error {
	panic("unported: mj-daemon/src/daemon/close.rs RuntimeState::wait_before_close")
}

func (r *RuntimeState) closeOrchestrator(ctx context.Context, sessionID string) (any, error) {
	panic("unported: mj-daemon/src/daemon/close.rs RuntimeState::close_orchestrator")
}

// A parent's close request, admitted once per (parent, request) so a
// replay after a daemon restart joins the close already in flight
// instead of starting another.
func (r *RuntimeState) CloseSubagentRequest(ctx context.Context, sessionID string, parentSessionID string, requestID string) error {
	panic("unported: mj-daemon/src/daemon/close.rs RuntimeState::close_subagent_request")
}

// `control` is the operation's own: its executor reads the cancel flag
// it holds, and the close commits through it.
func (r *RuntimeState) suspendAdmitted(ctx context.Context, sessionAdmission *core.SessionAdmission, sessionID string, control LifecycleControl, consent core.SuspendConsent, acceptedRecord *core.SessionRecord, cascadeOwned bool, heldReservation *controller.SuspendRelayReservation) (daemonLifecycleResult, error) {
	panic("unported: mj-daemon/src/daemon/close.rs RuntimeState::suspend_admitted")
}

// `commit` is the control a daemon close commits through at its point of
// no return. A Restart's fallback passes none: it holds its own teardown
// phase for the whole stop instead.
func (r *RuntimeState) suspendWithLoadedController(ctx context.Context, sessionAdmission *core.SessionAdmission, sessionID string, controllerArg *controller.Controller, executor core.CommandExecutor, consent *core.SuspendConsent, commit *LifecycleControl, cascadeOwned bool) (daemonLifecycleResult, error) {
	panic("unported: mj-daemon/src/daemon/close.rs RuntimeState::suspend_with_loaded_controller")
}

func (r *RuntimeState) suspendWithLoadedControllerReserved(ctx context.Context, sessionAdmission *core.SessionAdmission, sessionID string, controllerArg *controller.Controller, executor core.CommandExecutor, consent *core.SuspendConsent, commit *LifecycleControl, cascadeOwned bool, heldReservation *controller.SuspendRelayReservation) (daemonLifecycleResult, error) {
	panic("unported: mj-daemon/src/daemon/close.rs RuntimeState::suspend_with_loaded_controller_reserved")
}

func (r *RuntimeState) startDeferredCleanup(ctx context.Context, sessionID string) (lifecycleWatch, error) {
	panic("unported: mj-daemon/src/daemon/close.rs RuntimeState::start_deferred_cleanup")
}

// Recovery is teardown only: never reconnect or reprovision a failed worker.
func (r *RuntimeState) resumeStartupCleanups(ctx context.Context, immediately bool) {
	panic("unported: mj-daemon/src/daemon/close.rs RuntimeState::resume_startup_cleanups")
}

func (r *RuntimeState) resumeRetainedCleanups(ctx context.Context) {
	panic("unported: mj-daemon/src/daemon/close.rs RuntimeState::resume_retained_cleanups")
}
