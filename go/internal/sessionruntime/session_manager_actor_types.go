// Port of mj-session-runtime/src/session_manager/actor_types.rs.

package sessionruntime

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
)

// ManagerCommand is a request to the manager task: a sealed interface over
// ManagerCommandSession and ManagerCommandWaitForSession.
//
//sumtype:decl
type ManagerCommand interface{ isManagerCommand() }

// ManagerCommandSession asks for a session's handle. Reply is nil-valued
// (no handle) while the session has no actor.
type ManagerCommandSession struct {
	SessionID string
	Reply     *async.OneshotSender[*ManagedSessionHandle]
}

// ManagerCommandWaitForSession waits for a live actor matching the session's
// current target.
type ManagerCommandWaitForSession struct {
	SessionID string
	Reply     *async.OneshotSender[async.Result[*ManagedSessionHandle]]
}

func (ManagerCommandSession) isManagerCommand()        {}
func (ManagerCommandWaitForSession) isManagerCommand() {}

// StartingEvent is a message on the launch registration channel the manager
// owns: a sealed interface over the StartingEvent* variants.
//
//sumtype:decl
type StartingEvent interface{ isStartingEvent() }

// StartingEventRestore restores ownership of an already committed child
// create.
type StartingEventRestore struct {
	SessionID string
	Reply     *async.OneshotSender[error]
}

// StartingEventRegister registers a pre-commit launch.
type StartingEventRegister struct {
	SessionID string
	Launches  *async.Unbounded[StartingEvent]
	Reply     *async.OneshotSender[async.Result[*StartingSessionRegistration]]
}

// StartingEventPublished marks the launch's record as durable.
type StartingEventPublished struct {
	SessionID string
	Reply     *async.OneshotSender[error]
}

// StartingEventAborted releases a launch that never published.
type StartingEventAborted struct {
	SessionID string
}

// StartingEventRoute asks how a parent's message reaches the session.
type StartingEventRoute struct {
	SessionID string
	Reply     *async.OneshotSender[client.ParentMessageRoute]
}

func (StartingEventRestore) isStartingEvent()   {}
func (StartingEventRegister) isStartingEvent()  {}
func (StartingEventPublished) isStartingEvent() {}
func (StartingEventAborted) isStartingEvent()   {}
func (StartingEventRoute) isStartingEvent()     {}

// ActorCommand is a request to a session actor: a sealed interface over the
// ActorCommand* variants. The actor is the only goroutine that reads them.
//
//sumtype:decl
type ActorCommand interface{ isActorCommand() }

// ActorCommandSubmit submits a relay command. Reply carries the accepted
// ordinal or the failure.
type ActorCommandSubmit struct {
	QueuedAt  time.Time
	CommandID string
	Command   core.RelayCommand
	Reply     *async.OneshotSender[SubmitReply]
}

// ActorCommandSync asks the actor to sync now.
type ActorCommandSync struct {
	Reply *async.OneshotSender[error]
}

// ActorCommandTriggerLiveSync requests a non-final live sync.
type ActorCommandTriggerLiveSync struct{ Trigger string }

// ActorCommandFinalLiveSync runs a final live sync.
type ActorCommandFinalLiveSync struct {
	wait         *finalWait
	selection    *core.ProjectMemorySyncGuard
	Prior        *PriorGit
	validation   *publishValidation
	Context      context.Context
	Trigger      string
	Repositories *[]core.SyncRepository
	HistoryOnly  bool
	Reply        *async.OneshotSender[async.Result[FinalSyncReceipt]]
}

// ActorCommandRespondElicitation answers a structured elicitation.
type ActorCommandRespondElicitation struct {
	ElicitationID string
	Response      core.ElicitationResponse
	Reply         *async.OneshotSender[error]
}

// ActorCommandStopBackgroundTask stops one process-local background task.
type ActorCommandStopBackgroundTask struct {
	IfIdle           *core.StopBackgroundTaskIfIdle
	BackgroundTaskID string
	Reply            *async.OneshotSender[error]
}

// ActorCommandInstallPromptContext is background text only the target harness
// sees, prepended to the next real prompt. A restored archive installs its
// hand-off this way.
type ActorCommandInstallPromptContext struct {
	Text  string
	Reply *async.OneshotSender[error]
}

// ActorCommandReviewer drives the session's turn-review reviewer.
type ActorCommandReviewer struct {
	QueuedAt time.Time
	Role     *string
	Action   client.ReviewerAction
	Reply    *async.OneshotSender[async.Result[client.ReviewerOutcome]]
}

// ActorCommandLease hands the connection over whole, and so is the failure: a
// caller that must decide whether to restart the worker needs the typed
// cause, which formatting the error to a string would destroy.
type ActorCommandLease struct {
	Admission *core.RelayLeaseAdmission
	Mode      LeaseMode
	Reply     *async.OneshotSender[async.Result[*ManagedSessionLease]]
	Returns   *async.Unbounded[ReturnedConnection]
}

// ActorCommandRelayJob is periodic work on the actor's own connection. See
// RelayConnectionJob.
type ActorCommandRelayJob struct {
	Job RelayConnectionJob
}

func (ActorCommandSubmit) isActorCommand()               {}
func (ActorCommandSync) isActorCommand()                 {}
func (ActorCommandTriggerLiveSync) isActorCommand()      {}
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
// LeaseModeNormal, LeaseModeIdleReplacement, LeaseModeIdleSuspend and
// LeaseModeIdleReplacementUnverified.
//
//sumtype:decl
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

// LeaseModeIdleReplacementUnverified leases an idle worker whose events the
// daemon cannot verify, without syncing them first. The actor opens its own
// connection for the lease (hello and Status only), so this mode is only
// ever granted on a connection that itself took the ReserveIdle hold.
type LeaseModeIdleReplacementUnverified struct {
	Harness     core.HarnessKind
	Replacement core.WorkerReplacement
}

func (LeaseModeNormal) isLeaseMode()                    {}
func (LeaseModeIdleReplacement) isLeaseMode()           {}
func (LeaseModeIdleSuspend) isLeaseMode()               {}
func (LeaseModeIdleReplacementUnverified) isLeaseMode() {}

// ActorCommandQueue owns the queue even if its actor task is aborted during
// an await.
type ActorCommandQueue struct {
	commands  *async.MpscReceiver[ActorCommand]
	sessionID string
}

// NewActorCommandQueue wraps the actor's command receiver.
func NewActorCommandQueue(commands *async.MpscReceiver[ActorCommand], sessionID string) *ActorCommandQueue {
	return &ActorCommandQueue{commands: commands, sessionID: sessionID}
}

// CloseAndDrain closes the queue and rejects every command still in it.
func (q *ActorCommandQueue) CloseAndDrain() {
	q.commands.Close()
	for {
		command, ok, _ := q.commands.TryRecv()
		if !ok {
			return
		}
		switch command := command.(type) {
		case ActorCommandSubmit:
			if !command.Reply.Send(SubmitReply{Failure: failureOf("session manager stopped")}) {
				slog.Debug("queued submit shutdown receiver was already closed", "session_id", q.sessionID, "operation", "submit")
			}
		case ActorCommandRelayJob:
			command.Job.Refuse(&RelayJobDeferred{Reason: RelayJobActorStopped})
		default:
			// Every other command is dropped unanswered: its reply closes, so
			// its sender sees the actor gone, and a lease releases the
			// admission it brought.
			dropActorCommand(command)
		}
	}
}

// dropActorCommand is Rust dropping a command unanswered.
func dropActorCommand(command ActorCommand) {
	switch command := command.(type) {
	case ActorCommandSync:
		command.Reply.Drop()
	case ActorCommandTriggerLiveSync:
	case ActorCommandFinalLiveSync:
		command.selection.Release()
		command.Reply.Drop()
	case ActorCommandRespondElicitation:
		command.Reply.Drop()
	case ActorCommandStopBackgroundTask:
		command.Reply.Drop()
	case ActorCommandInstallPromptContext:
		command.Reply.Drop()
	case ActorCommandReviewer:
		command.Reply.Drop()
	case ActorCommandLease:
		command.Reply.Drop()
		command.Admission.Release()
	case ActorCommandSubmit:
		command.Reply.Drop()
	case ActorCommandRelayJob:
	}
}

// failureOf is Rust's `From<&str> for SubmitFailure` as a pointer.
func failureOf(message string) *SubmitFailure {
	failure := SubmitFailureFromMessage(message)
	return &failure
}

// Receiver is the wrapped receiver (Rust's Deref and DerefMut).
func (q *ActorCommandQueue) Receiver() *async.MpscReceiver[ActorCommand] { return q.commands }

// Close is Rust's Drop: it closes and drains the queue.
func (q *ActorCommandQueue) Close() {
	q.CloseAndDrain()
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
	return e.Reason
}

// RelayJobDeferredMarks reports whether err, or any cause behind it, is a
// RelayJobDeferred.
func RelayJobDeferredMarks(err error) bool {
	var deferred *RelayJobDeferred
	return errors.As(err, &deferred)
}

// ActorCommandOperationName names the operation a command asks for, for logs
// and refusals.
func ActorCommandOperationName(command ActorCommand) string {
	switch command := command.(type) {
	case ActorCommandSubmit:
		return "submit"
	case ActorCommandSync:
		return "sync"
	case ActorCommandTriggerLiveSync:
		return "trigger_live_sync"
	case ActorCommandFinalLiveSync:
		return "final_live_sync"
	case ActorCommandRespondElicitation:
		return "respond_elicitation"
	case ActorCommandStopBackgroundTask:
		return "stop_background_task"
	case ActorCommandInstallPromptContext:
		return "install_prompt_context"
	case ActorCommandReviewer:
		return command.Action.OperationName()
	case ActorCommandLease:
		return "lease"
	case ActorCommandRelayJob:
		return "relay_job"
	}
	panic(fmt.Sprintf("unknown actor command %T", command))
}

// ActorCommandReject answers a command that will not run: its reply carries
// message as the failure.
func ActorCommandReject(command ActorCommand, sessionID string, message string) {
	rejected := func(delivered bool, operation string, what string) {
		if !delivered {
			slog.Debug("rejection receiver was already closed", "detail", what, "session_id", sessionID, "operation", operation)
		}
	}
	switch command := command.(type) {
	case ActorCommandSubmit:
		rejected(command.Reply.Send(SubmitReply{Failure: failureOf(message)}), "submit", "submit")
	case ActorCommandTriggerLiveSync:
	case ActorCommandFinalLiveSync:
		command.selection.Release()
		// The receiver is allowed to be gone: nobody waits on a final sync
		// that was refused.
		command.Reply.Send(async.Result[FinalSyncReceipt]{Err: errors.New(message)})
	case ActorCommandSync:
		rejected(command.Reply.Send(errors.New(message)), "sync", "sync")
	case ActorCommandRespondElicitation:
		rejected(command.Reply.Send(errors.New(message)), "respond_elicitation", "elicitation")
	case ActorCommandStopBackgroundTask:
		rejected(command.Reply.Send(errors.New(message)), "stop_background_task", "background task stop")
	case ActorCommandInstallPromptContext:
		rejected(command.Reply.Send(errors.New(message)), "install_prompt_context", "prompt context")
	case ActorCommandReviewer:
		rejected(command.Reply.Send(async.Result[client.ReviewerOutcome]{Err: errors.New(message)}), "reviewer", "reviewer")
	case ActorCommandLease:
		rejected(command.Reply.Send(async.Result[*ManagedSessionLease]{Err: errors.New(message)}), "lease", "lease")
		// The command ends here, so the admission it brought ends with it.
		command.Admission.Release()
	case ActorCommandRelayJob:
		command.Job.Refuse(errors.New(message))
	}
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
	Reply     *async.OneshotSender[SubmitReply]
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
	l.RetirementRequested = requested
}

func (l *ActorLifecycle) IsLeased() bool {
	return l.ActiveLease != nil
}

func (l *ActorLifecycle) ShouldStop() bool {
	return l.RetirementRequested && !l.IsLeased()
}

func (l *ActorLifecycle) AcceptsNewWork() bool {
	return !l.RetirementRequested
}

func (l *ActorLifecycle) ActivateLease(leaseID uint64, admission *core.RelayLeaseAdmission) {
	// Rust asserts (debug builds only) that no lease is active: the actor
	// takes the next lease command only after the last one returned.
	l.ActiveLease = &ActiveLease{ID: leaseID, Admission: admission}
}

func (l *ActorLifecycle) ReturnLease(leaseID uint64) bool {
	if l.ActiveLease == nil || l.ActiveLease.ID != leaseID {
		return false
	}
	// The lease's admission ends with the lease (Rust drops the tuple).
	admission := l.ActiveLease.Admission
	l.ActiveLease = nil
	admission.Release()
	return true
}

// ActorRegistration is the manager's record of one session actor.
type ActorRegistration struct {
	controlWait    *actorControlWait
	Target         *sessiontypes.RelaySessionTarget
	WorkerRecovery *async.WatchSender[*sessiontypes.WorkerRecoveryPlan]
	Commands       async.MpscSender[ActorCommand]
	Releases       *async.Unbounded[ReturnedConnection]
	Retirement     *async.WatchSender[bool]
	View           *async.WatchCell[client.ManagedSessionView]
	Abort          async.AbortHandle
}

// RemoteActorRegistration is the control surface's record of one remote
// session actor.
type RemoteActorRegistration struct {
	Commands async.MpscSender[ActorCommand]
	Releases *async.Unbounded[ReturnedConnection]
	View     *async.WatchCell[client.ManagedSessionView]
	Abort    async.AbortHandle
}

// RemoteManagerUpdate is a sealed interface over RemoteManagerUpdatePublish.
//
//sumtype:decl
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

	submissionFenced bool
	// localStore: this daemon could not use its own store. Whether the command
	// may have been sent is Failure.Unconfirmed's to say.
	localStore bool
}

// SubmitFailureFromClient is Rust's `From<client SubmitFailure>`: no code.
func SubmitFailureFromClient(failure client.SubmitFailure) SubmitFailure {
	return SubmitFailure{Failure: failure}
}

// SubmitFailureFromMessage is Rust's `From<&str>` and `From<String>`.
func SubmitFailureFromMessage(message string) SubmitFailure {
	return SubmitFailureFromClient(client.SubmitFailureFrom(message))
}
