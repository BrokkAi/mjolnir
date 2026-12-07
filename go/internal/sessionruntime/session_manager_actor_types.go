// Port of mj-session-runtime/src/session_manager/actor_types.rs.

package sessionruntime

import (
	"context"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
)

// ManagerCommand is a request to the manager task: a sealed interface over
// ManagerCommandSession and ManagerCommandWaitForSession.
type ManagerCommand interface{ isManagerCommand() }

// ManagerCommandSession asks for a session's handle. Reply is nil-valued
// (no handle) while the session has no actor.
type ManagerCommandSession struct {
	SessionID string
	Reply     *OneshotSender[*ManagedSessionHandle]
}

// ManagerCommandWaitForSession waits for a live actor matching the session's
// current target.
type ManagerCommandWaitForSession struct {
	SessionID string
	Reply     *OneshotSender[Result[*ManagedSessionHandle]]
}

func (ManagerCommandSession) isManagerCommand()        {}
func (ManagerCommandWaitForSession) isManagerCommand() {}

// StartingEvent is a message on the launch registration channel the manager
// owns: a sealed interface over the StartingEvent* variants.
type StartingEvent interface{ isStartingEvent() }

// StartingEventRestore restores ownership of an already committed child
// create.
type StartingEventRestore struct {
	SessionID string
	Reply     *OneshotSender[error]
}

// StartingEventRegister registers a pre-commit launch.
type StartingEventRegister struct {
	SessionID string
	Launches  *core.Unbounded[StartingEvent]
	Reply     *OneshotSender[Result[*StartingSessionRegistration]]
}

// StartingEventPublished marks the launch's record as durable.
type StartingEventPublished struct {
	SessionID string
	Reply     *OneshotSender[error]
}

// StartingEventAborted releases a launch that never published.
type StartingEventAborted struct {
	SessionID string
}

// StartingEventRoute asks how a parent's message reaches the session.
type StartingEventRoute struct {
	SessionID string
	Reply     *OneshotSender[client.ParentMessageRoute]
}

func (StartingEventRestore) isStartingEvent()   {}
func (StartingEventRegister) isStartingEvent()  {}
func (StartingEventPublished) isStartingEvent() {}
func (StartingEventAborted) isStartingEvent()   {}
func (StartingEventRoute) isStartingEvent()     {}

// ActorCommand is a request to a session actor: a sealed interface over the
// ActorCommand* variants. The actor is the only goroutine that reads them.
type ActorCommand interface{ isActorCommand() }

// ActorCommandSubmit submits a relay command. Reply carries the accepted
// ordinal or the failure.
type ActorCommandSubmit struct {
	QueuedAt  time.Time
	CommandID string
	Command   core.RelayCommand
	Reply     *OneshotSender[SubmitReply]
}

// ActorCommandSync asks the actor to sync now.
type ActorCommandSync struct {
	Reply *OneshotSender[error]
}

// ActorCommandFinalLiveSync runs a final live sync.
type ActorCommandFinalLiveSync struct {
	Trigger      string
	Repositories *[]core.SyncRepository
	HistoryOnly  bool
	Reply        *OneshotSender[Result[FinalSyncReceipt]]
}

// ActorCommandRespondElicitation answers a structured elicitation.
type ActorCommandRespondElicitation struct {
	ElicitationID string
	Response      core.ElicitationResponse
	Reply         *OneshotSender[error]
}

// ActorCommandStopBackgroundTask stops one process-local background task.
type ActorCommandStopBackgroundTask struct {
	BackgroundTaskID string
	Reply            *OneshotSender[error]
}

// ActorCommandInstallPromptContext is background text only the target harness
// sees, prepended to the next real prompt. A restored archive installs its
// hand-off this way.
type ActorCommandInstallPromptContext struct {
	Text  string
	Reply *OneshotSender[error]
}

// ActorCommandReviewer drives the session's turn-review reviewer.
type ActorCommandReviewer struct {
	QueuedAt time.Time
	Role     *string
	Action   client.ReviewerAction
	Reply    *OneshotSender[Result[client.ReviewerOutcome]]
}

// ActorCommandLease hands the connection over whole, and so is the failure: a
// caller that must decide whether to restart the worker needs the typed
// cause, which formatting the error to a string would destroy.
type ActorCommandLease struct {
	Admission *core.RelayLeaseAdmission
	Mode      LeaseMode
	Reply     *OneshotSender[Result[*ManagedSessionLease]]
	Returns   *core.Unbounded[ReturnedConnection]
}

// ActorCommandRelayJob is periodic work on the actor's own connection. See
// RelayConnectionJob.
type ActorCommandRelayJob struct {
	Job RelayConnectionJob
}

func (ActorCommandSubmit) isActorCommand()               {}
func (ActorCommandSync) isActorCommand()                 {}
func (ActorCommandFinalLiveSync) isActorCommand()        {}
func (ActorCommandRespondElicitation) isActorCommand()   {}
func (ActorCommandStopBackgroundTask) isActorCommand()   {}
func (ActorCommandInstallPromptContext) isActorCommand() {}
func (ActorCommandReviewer) isActorCommand()             {}
func (ActorCommandLease) isActorCommand()                {}
func (ActorCommandRelayJob) isActorCommand()             {}

// ClientSubmitReply is Rust's `Result<u64, client::SubmitFailure>` on a remote
// request's reply channel: the accepted ordinal, or the failure when Failure
// is non-nil.
type ClientSubmitReply struct {
	Ordinal uint64
	Failure *client.SubmitFailure
}

// SubmitReply is Rust's `Result<u64, SubmitFailure>` on a submit's reply
// channel: the accepted ordinal, or the failure when Failure is non-nil.
type SubmitReply struct {
	Ordinal uint64
	Failure *SubmitFailure
}

// LeaseMode is how a lease takes the connection: a sealed interface over
// LeaseModeNormal, LeaseModeIdleReplacement and LeaseModeIdleSuspend.
type LeaseMode interface{ isLeaseMode() }

// LeaseModeNormal leases whatever state the connection is in.
type LeaseModeNormal struct{}

// LeaseModeIdleReplacement leases only an idle worker that may be replaced.
type LeaseModeIdleReplacement struct {
	Harness     core.HarnessKind
	Replacement core.WorkerReplacement
}

// LeaseModeIdleSuspend leases only an idle worker, reserving it for suspend.
type LeaseModeIdleSuspend struct {
	CommandID string
}

func (LeaseModeNormal) isLeaseMode()          {}
func (LeaseModeIdleReplacement) isLeaseMode() {}
func (LeaseModeIdleSuspend) isLeaseMode()     {}

// ActorCommandQueue owns the queue even if its actor task is aborted during
// an await.
type ActorCommandQueue struct {
	commands  *MpscReceiver[ActorCommand]
	sessionID string
}

// NewActorCommandQueue wraps the actor's command receiver.
func NewActorCommandQueue(commands *MpscReceiver[ActorCommand], sessionID string) *ActorCommandQueue {
	return &ActorCommandQueue{commands: commands, sessionID: sessionID}
}

// CloseAndDrain closes the queue and rejects every command still in it.
func (q *ActorCommandQueue) CloseAndDrain() {
	panic("unported: mj-session-runtime/src/session_manager/actor_types.rs ActorCommandQueue::close_and_drain")
}

// Receiver is the wrapped receiver (Rust's Deref and DerefMut).
func (q *ActorCommandQueue) Receiver() *MpscReceiver[ActorCommand] { return q.commands }

// Close is Rust's Drop: it closes and drains the queue.
func (q *ActorCommandQueue) Close() {
	panic("unported: mj-session-runtime/src/session_manager/actor_types.rs ActorCommandQueue::drop")
}

// RelayConnectionJob is work run on a session actor's own relay connection,
// in turn with the actor's other relay traffic. A periodic exchange such as
// credential sync uses this instead of opening a connection of its own to
// every worker.
type RelayConnectionJob interface {
	// WakeWhenUsable: if the actor refuses this job, it tells the job's owner
	// when its connection is usable again. (Rust's default is false.)
	WakeWhenUsable() bool
	// Run runs the job on the actor's connection and consumes the job.
	Run(ctx context.Context, relay *RelayClient)
	// Refuse: the actor did not run the job; err says why.
	Refuse(err error)
}

const RelayJobLeased = "a lifecycle operation holds the relay connection"

const RelayJobReconnecting = "the relay connection is reconnecting"

const RelayJobTargetChanging = "session target is changing"

const RelayJobActorStopped = "session actor stopped"

// RelayJobDeferred: the actor had no connection to lend: a lifecycle
// operation holds it, or the actor is reconnecting. The job belongs to the
// next cycle. The text is one of the RelayJob* constants.
type RelayJobDeferred struct {
	Reason string
}

func (e *RelayJobDeferred) Error() string {
	panic("unported: mj-session-runtime/src/session_manager/actor_types.rs RelayJobDeferred::fmt")
}

// RelayJobDeferredMarks reports whether err, or any cause behind it, is a
// RelayJobDeferred.
func RelayJobDeferredMarks(err error) bool {
	panic("unported: mj-session-runtime/src/session_manager/actor_types.rs RelayJobDeferred::marks")
}

// ActorCommandOperationName names the operation a command asks for, for logs
// and refusals.
func ActorCommandOperationName(command ActorCommand) string {
	panic("unported: mj-session-runtime/src/session_manager/actor_types.rs ActorCommand::operation_name")
}

// ActorCommandReject answers a command that will not run: its reply carries
// message as the failure.
func ActorCommandReject(command ActorCommand, sessionID string, message string) {
	panic("unported: mj-session-runtime/src/session_manager/actor_types.rs ActorCommand::reject")
}

// ReturnedConnection is a leased connection coming back to its actor.
type ReturnedConnection struct {
	LeaseID uint64
	// Connection is boxed in Rust: the unbounded channel allocates whole
	// 32-slot blocks of this message per actor, and a session connection is a
	// large struct.
	Connection *StandaloneSession
}

// DeferredSubmit is a submission that arrived while a lifecycle operation
// held the connection. The actor replays these in arrival order once the
// lease comes back.
type DeferredSubmit struct {
	QueuedAt  time.Time
	CommandID string
	Command   core.RelayCommand
	Reply     *OneshotSender[SubmitReply]
}

// ActorLifecycle is the actor's lease and retirement state: the one owner of
// "may this actor take new work".
type ActorLifecycle struct {
	ActiveLease         *ActiveLease
	RetirementRequested bool
}

// ActiveLease is the lease an actor handed its connection to.
type ActiveLease struct {
	ID        uint64
	Admission *core.RelayLeaseAdmission
}

func (l *ActorLifecycle) SetRetirementRequested(requested bool) {
	panic("unported: mj-session-runtime/src/session_manager/actor_types.rs ActorLifecycle::set_retirement_requested")
}

func (l *ActorLifecycle) IsLeased() bool {
	panic("unported: mj-session-runtime/src/session_manager/actor_types.rs ActorLifecycle::is_leased")
}

func (l *ActorLifecycle) ShouldStop() bool {
	panic("unported: mj-session-runtime/src/session_manager/actor_types.rs ActorLifecycle::should_stop")
}

func (l *ActorLifecycle) AcceptsNewWork() bool {
	panic("unported: mj-session-runtime/src/session_manager/actor_types.rs ActorLifecycle::accepts_new_work")
}

func (l *ActorLifecycle) ActivateLease(leaseID uint64, admission *core.RelayLeaseAdmission) {
	panic("unported: mj-session-runtime/src/session_manager/actor_types.rs ActorLifecycle::activate_lease")
}

func (l *ActorLifecycle) ReturnLease(leaseID uint64) bool {
	panic("unported: mj-session-runtime/src/session_manager/actor_types.rs ActorLifecycle::return_lease")
}

// ActorRegistration is the manager's record of one session actor.
type ActorRegistration struct {
	Target         *sessiontypes.RelaySessionTarget
	WorkerRecovery *WatchSender[*sessiontypes.WorkerRecoveryPlan]
	Commands       MpscSender[ActorCommand]
	Releases       *core.Unbounded[ReturnedConnection]
	Retirement     *WatchSender[bool]
	View           *WatchReceiver[client.ManagedSessionView]
	Abort          AbortHandle
}

// RemoteActorRegistration is the control surface's record of one remote
// session actor.
type RemoteActorRegistration struct {
	Commands MpscSender[ActorCommand]
	Releases *core.Unbounded[ReturnedConnection]
	View     *WatchReceiver[client.ManagedSessionView]
	ViewTx   *WatchSender[client.ManagedSessionView]
	Abort    AbortHandle
}

// RemoteManagerUpdate is a sealed interface over RemoteManagerUpdatePublish.
type RemoteManagerUpdate interface{ isRemoteManagerUpdate() }

// RemoteManagerUpdatePublish publishes the daemon's latest view of a session.
type RemoteManagerUpdatePublish struct {
	SessionID string
	View      client.ManagedSessionView
}

func (RemoteManagerUpdatePublish) isRemoteManagerUpdate() {}

// ReconcileAction is what the manager does about one actor.
type ReconcileAction int

const (
	ReconcileActionIdle ReconcileAction = iota
	ReconcileActionSpawn
	ReconcileActionKeep
	ReconcileActionRetire
)

// SubmitFailure is a refused or failed submission: the client's failure and,
// when the relay named one, its error code.
type SubmitFailure struct {
	Failure client.SubmitFailure
	Code    *core.RelayErrorCode
}

// SubmitFailureFromClient is Rust's `From<client SubmitFailure>`: no code.
func SubmitFailureFromClient(failure client.SubmitFailure) SubmitFailure {
	panic("unported: mj-session-runtime/src/session_manager/actor_types.rs SubmitFailure::from")
}

// SubmitFailureFromMessage is Rust's `From<&str>` and `From<String>`.
func SubmitFailureFromMessage(message string) SubmitFailure {
	panic("unported: mj-session-runtime/src/session_manager/actor_types.rs SubmitFailure::from")
}
