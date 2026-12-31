// Port of mj-session-runtime/src/session_manager/handle.rs.

package sessionruntime

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// FinalSyncReceipt is what a final live sync reports: the mirror generation it
// published, the worker's fields ordinal and when the publication happened.
// SyncExclusion is the project-memory sync slot the sync held; the receipt's
// holder releases it (Rust's Drop of the guard), so no turn sync or checkpoint
// capture runs between the sync and what the receipt gates.
type FinalSyncReceipt struct {
	SyncExclusion       *core.ProjectMemorySyncGuard
	Generation          int64
	WorkerFieldsOrdinal uint64
	PublishedAtMs       int64
}

// String is Rust's Debug.
func (r FinalSyncReceipt) String() string { //l10n:ignore debug form for logs and test failures
	return fmt.Sprintf("FinalSyncReceipt { generation: %d, worker_fields_ordinal: %d, published_at_ms: %d, .. }",
		r.Generation, r.WorkerFieldsOrdinal, r.PublishedAtMs)
}

// SessionManagerControl is the cloneable command side of a session manager.
// Copy it by value: every field is a shared handle.
type SessionManagerControl struct {
	NameHistoryMessages func([]*core.TranscriptItem) error

	SessionGate        *core.RecoveryGate
	CredentialWakes    *CredentialWakes
	HarnessFailure     *async.OnceLock[HarnessFailureHandler]
	MissingTarget      *async.OnceLock[MissingTargetHandler]
	SessionUnreachable *async.OnceLock[func(string)]
	DeadWorkerPark     *async.OnceLock[DeadWorkerPark]
	GuardianStage1     *async.OnceLock[GuardianStage1]
	GuardianStats      *async.OnceLock[GuardianStatsRecorder]
	SyncRepositories   *async.OnceLock[SyncRepositoryProvider]
	KeepS3Sync         *async.OnceLock[KeepS3SyncProvider]
	ModelPolicies      *async.WatchSender[map[string]SessionModelPolicy]
	SessionCPU         *async.WatchReceiver[SessionCpuTable]
	Commands           async.MpscSender[ManagerCommand]
	Launches           *async.Unbounded[StartingEvent]
}

// SetOnSessionUnreachable installs the transport failure notification once.
func (c SessionManagerControl) SetOnSessionUnreachable(fn func(string)) {
	if !c.SessionUnreachable.Set(fn) {
		panic("session unreachable handler installed once")
	}
}

// StartingSessionRegistration owns a pre-commit launch registration.
// Publication hands it to the durable state feed; every earlier exit releases
// it through the manager's channel.
type StartingSessionRegistration struct {
	// SessionID is nil once published or released.
	SessionID *string
	Launches  *async.Unbounded[StartingEvent]
}

func (r *StartingSessionRegistration) Publish() error {
	if r.SessionID == nil {
		panic("registration is held")
	}
	reply, response := async.NewOneshot[error]()
	if err := r.Launches.Send(StartingEventPublished{SessionID: *r.SessionID, Reply: reply}); err != nil {
		return fmt.Errorf("session manager stopped: %w", err)
	}
	published, err := response.Recv(context.Background())
	if err != nil {
		return fmt.Errorf("session manager stopped: %w", err)
	}
	if published != nil {
		return published
	}
	r.SessionID = nil
	return nil
}

// Close is Rust's Drop: it releases an unpublished registration.
func (r *StartingSessionRegistration) Close() {
	if r.SessionID == nil {
		return
	}
	sessionID := *r.SessionID
	r.SessionID = nil
	if err := r.Launches.Send(StartingEventAborted{SessionID: sessionID}); err != nil {
		slog.Debug("session manager already stopped before launch registration release", "session_id", sessionID)
	}
}

// ManagedSessionHandle is a session actor's command side and latest view. It
// is copied freely; View is this handle's own place in the session's views
// (clone the handle for another holder). A handle holds nothing to release.
type ManagedSessionHandle struct {
	controlWait         *actorControlWait
	nameHistoryMessages func([]*core.TranscriptItem) error

	SessionID string
	Commands  async.MpscSender[ActorCommand]
	Releases  *async.Unbounded[ReturnedConnection]
	View      *async.WatchCellReader[client.ManagedSessionView]
}

// TriggerLiveSync requests a non-final live mirror sync when an actor exists.
func (c SessionManagerControl) TriggerLiveSync(ctx context.Context, sessionID, trigger string) bool {
	if c.Commands == (async.MpscSender[ManagerCommand]{}) {
		return false
	}
	actor, err := c.FindSession(ctx, sessionID)
	if err != nil || actor == nil {
		return false
	}
	if actor.Commands == (async.MpscSender[ActorCommand]{}) {
		return false
	}
	return actor.Commands.Send(ctx, ActorCommandTriggerLiveSync{Trigger: trigger}) == nil
}

// FinalSyncSelection holds off ordinary publication while Suspend chooses
// what to keep from a missing checkout. A nil Prior saves only history.
type FinalSyncSelection struct {
	Exclusion *core.ProjectMemorySyncGuard
	Prior     *PriorGit
	// ValidateBeforePublish runs on the waiting caller after capture and projection.
	ValidateBeforePublish func() error
}

// The actor cannot accept commands while synchronously reconnecting or
// catching up. Subscribe at dispatch so an already active relay wait also
// excludes its own bounded work from the caller's clock.
type actorControlWait struct {
	mu      sync.Mutex
	active  int
	waiters map[*finalWait]struct{}
}

type actorControlWaitKey struct{}

// Only calls using the actor's synchronous context can pause final sync.
// A retry delay or local projection work between calls still spends time.
func enterActorControlWait(ctx context.Context) func() {
	q, _ := ctx.Value(actorControlWaitKey{}).(*actorControlWait)
	if q == nil {
		return func() {}
	}
	q.change(1)
	return func() { q.change(-1) }
}

func (q *actorControlWait) change(delta int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.active += delta
	for w := range q.waiters {
		w.controlActivity(q.active)
	}
}

func (q *actorControlWait) watch(w *finalWait) func() {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.waiters == nil {
		q.waiters = make(map[*finalWait]struct{})
	}
	q.waiters[w] = struct{}{}
	w.controlActivity(q.active)
	return func() {
		q.mu.Lock()
		delete(q.waiters, w)
		q.mu.Unlock()
	}
}

type finalWaitPhase int

const (
	finalWaitDispatch finalWaitPhase = iota
	finalWaitQueued
	finalWaitMissingWorker
	finalWaitRunning
	finalWaitRunningActor
)

// finalWait owns one request's clock. Keep both activity counts current:
// the actor can already be busy when a sync needs projection or its receipt.
type finalWait struct {
	mu            sync.Mutex
	ctx           context.Context
	timer         *time.Timer
	phase         finalWaitPhase
	remaining     time.Duration
	since         time.Time // Start of the current interval, zero while stopped.
	controlActive int
	bulkSSHQueued int
}

func sshQueueChange(activity core.CommandActivity) int {
	if activity.Stage.Kind == core.ProvisionStageWaitingForSshConnection {
		switch activity.Kind {
		case core.CommandActivityStageStarted:
			return 1
		case core.CommandActivityStageFinished:
			return -1
		case core.CommandActivityStdinStarted, core.CommandActivityStdinBytes, core.CommandActivityStdinFinished:
			return 0
		}
	}
	return 0
}

func (w *finalWait) controlActivity(active int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.controlActive = active
	w.update(0)
}

func (w *finalWait) observeSSHQueue(activity core.CommandActivity) {
	if delta := sshQueueChange(activity); delta != 0 {
		w.mu.Lock()
		defer w.mu.Unlock()
		w.bulkSSHQueued += delta
		w.update(0)
	}
}

func (w *finalWait) transition(next finalWaitPhase) {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	var budget time.Duration
	if w.phase == finalWaitDispatch && next != finalWaitDispatch {
		budget = relayHandshakeTimeout // Worker absence has its own budget.
	}
	w.phase = next
	w.update(budget)
}

// The first report marks StartTurn. A subsequent projection page renews
// the same clock without ending the wait for the actor.
func (w *finalWait) progress() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.phase != finalWaitRunningActor {
		w.phase = finalWaitRunning
	}
	w.update(relayHistoryTimeout)
}

func (w *finalWait) paused() bool {
	switch w.phase {
	case finalWaitQueued:
		return true
	case finalWaitRunning:
		return w.bulkSSHQueued > 0
	default: // Dispatch, missing worker, projection and receipt delivery.
		return w.controlActive > 0
	}
}

// update runs under mu. A zero budget keeps the unspent interval across
// phase changes and pauses. Only a new operation or progress replenishes it.
func (w *finalWait) update(budget time.Duration) {
	paused := w.paused()
	if w.ctx.Err() != nil || (budget == 0 && paused == w.since.IsZero()) {
		return
	}
	if !w.since.IsZero() {
		if !w.timer.Stop() {
			return // Expiry won.
		}
		w.remaining -= time.Since(w.since)
		w.since = time.Time{}
	}
	if budget != 0 {
		w.remaining = budget
	}
	if !paused {
		w.since = time.Now()
		w.timer.Reset(w.remaining)
	}
}

// FinalLiveSync runs a final live sync of the session. A nil repositories
// resolves them through the provider; a non-nil one uses exactly the supplied
// list, including an empty list for native-only capture. Only a missing
// checkout may supply a prior generation for Git inheritance.
func (c SessionManagerControl) FinalLiveSync(ctx context.Context, sessionID string, trigger string, repositories *[]core.SyncRepository, historyOnly bool, selection *FinalSyncSelection) (FinalSyncReceipt, error) {
	wait, cancel := context.WithCancelCause(ctx)
	clock := &finalWait{ctx: wait, phase: finalWaitDispatch, remaining: relayHandshakeTimeout, since: time.Now()}
	clock.timer = time.AfterFunc(relayHandshakeTimeout, func() {
		cancel(fmt.Errorf("final live sync for %s made no progress: %w", sessionID, context.DeadlineExceeded))
	})
	ctx = core.WithLiveSyncProgress(wait, clock.progress)
	defer func() {
		cancel(nil)
		clock.mu.Lock()
		clock.timer.Stop()
		clock.mu.Unlock()
	}()
	syncError := func(err error) error {
		if errors.Is(err, context.Canceled) && ctx.Err() != nil {
			return context.Cause(ctx)
		}
		return err
	}
	actor, err := c.FindSession(ctx, sessionID)
	if err != nil {
		return FinalSyncReceipt{}, syncError(err)
	}
	if actor == nil {
		return FinalSyncReceipt{}, fmt.Errorf("cannot perform final live sync for %s: the session's worker must be running and registered as its desired target", sessionID)
	}
	if actor.controlWait != nil {
		unwatch := actor.controlWait.watch(clock)
		defer unwatch()
	}
	var validation *publishValidation
	if selection.ValidateBeforePublish != nil {
		validation = &publishValidation{caller: ctx, request: make(chan *async.OneshotSender[error])}
	}
	reply, response := async.NewOneshot[async.Result[FinalSyncReceipt]]()
	if err := actor.Commands.Send(ctx, ActorCommandFinalLiveSync{
		Context:      ctx,
		Trigger:      trigger,
		Repositories: repositories,
		HistoryOnly:  historyOnly,
		Prior:        selection.Prior,
		validation:   validation,
		selection:    selection.Exclusion,
		wait:         clock,
		Reply:        reply,
	}); err != nil {
		return FinalSyncReceipt{}, syncError(fmt.Errorf("session actor stopped before final live sync: %w", err))
	}
	// The queued command owns the exclusion, even if the caller goes away.
	selection.Exclusion = nil
	if validation != nil {
		validation.serve(response.Ready(), selection.ValidateBeforePublish)
	}
	result, err := response.Recv(ctx)
	if err != nil {
		response.Drop()
		if value, pending, _ := response.TryRecv(); !pending && value.Value.SyncExclusion != nil {
			value.Value.SyncExclusion.Release()
		}
		return FinalSyncReceipt{}, syncError(fmt.Errorf("session actor stopped during final live sync: %w", err))
	}
	return result.Value, result.Err
}

// HoldLiveSync excludes mirror work even when the session currently has no
// actor.
func (c SessionManagerControl) HoldLiveSync(ctx context.Context, sessionID string) (*core.ProjectMemorySyncGuard, error) {
	return c.SessionGate.ProjectMemorySyncSlot(sessionID).Checkpoint(ctx)
}

type KeepS3SyncProvider func(ctx context.Context, sessionID string, client *RelayClient) error

func (c SessionManagerControl) InstallSyncRepositoryProvider(provider SyncRepositoryProvider) {
	if !c.SyncRepositories.Set(provider) {
		panic("sync repository provider installed once")
	}
}

func (c SessionManagerControl) InstallKeepS3SyncProvider(provider KeepS3SyncProvider) {
	if !c.KeepS3Sync.Set(provider) {
		panic("keep S3 sync provider installed once")
	}
}

func (c SessionManagerControl) InstallGuardianStatsRecorder(recorder GuardianStatsRecorder) {
	if !c.GuardianStats.Set(recorder) {
		panic("Guardian stats recorder installed once")
	}
}

func (c SessionManagerControl) InstallGuardianStage1(classifier GuardianStage1) {
	if !c.GuardianStage1.Set(classifier) {
		panic("Guardian Stage 1 classifier installed once")
	}
}

func (c SessionManagerControl) InstallHarnessFailureHandler(handler HarnessFailureHandler) {
	if !c.HarnessFailure.Set(handler) {
		panic("readiness failure handler installed once")
	}
}

func (c SessionManagerControl) InstallMissingTargetHandler(handler MissingTargetHandler) {
	if !c.MissingTarget.Set(handler) {
		panic("missing target handler installed once")
	}
}

// ManagedSessionLease is exclusive ownership of a session actor's existing
// relay connection.
//
// Lifecycle operations use this instead of opening a competing projection
// client. Dropping an unreleased lease (Close) drops the proxy connection,
// which in turn cancels any ordinary relay checkpoint barrier.
//
// Prompt submissions that arrive while the lease is active are not rejected.
// The actor queues them and forwards them in arrival order once the lease is
// released or dropped.
type ManagedSessionLease struct {
	SessionID  string
	LeaseID    *uint64
	Connection *StandaloneSession
	Releases   *async.Unbounded[ReturnedConnection]
	// Unverified marks a lease taken without syncing, for a worker whose
	// events failed verification. Its connection holds a bare relay client
	// (hello, Status, ReserveIdle) and no projection: it must never be
	// synced or handed back to the actor, only replaced or dropped.
	Unverified bool
	// BarrierCommandID names the barrier held by an idle suspend or an
	// unverified replacement lease. Only the latter needs a ready cursor
	// to revalidate the cut before stopping the worker.
	BarrierCommandID   string
	BarrierReadyCursor core.RelayCursor
	// publish hands a snapshot to the session's view; nil on an unverified
	// lease.
	publish func(core.ManagedSessionSnapshot)
	// target is where WhileObserved connects.
	target sessiontypes.RelaySessionTarget
}

// WhileObserved runs work, which keeps the worker, while the worker's tool
// request queue is read as it is without a lease. The actor stops reading it
// before it grants a lease, because a holder may end the worker at once. A
// worker that nobody reads for worker.DaemonUnavailableGrace takes the daemon
// for gone and withdraws what its agent asked.
func (l *ManagedSessionLease) WhileObserved(ctx context.Context, work func() error) error {
	connection := l.ConnectionMut()
	connection.StartObserving(ctx, &l.target)
	defer connection.StopObserving(ctx)
	return work()
}

// Publish publishes snapshot, read through the lease, as the session's view.
// The actor does not read the worker while the lease is out, so a holder that
// is about to end the worker publishes what it read last.
func (l *ManagedSessionLease) Publish(snapshot core.ManagedSessionSnapshot) {
	if l.publish == nil {
		panic("an unverified lease has no projection to publish")
	}
	l.publish(snapshot)
}

// ConnectionMut is the leased connection.
func (l *ManagedSessionLease) ConnectionMut() *StandaloneSession {
	if l.Connection == nil {
		panic("managed session lease has already been released")
	}
	return l.Connection
}

// ReplaceConnection swaps the leased proxy after the worker process behind it
// was replaced. The actor stays leased, so queued prompts cannot race the new
// latch.
func (l *ManagedSessionLease) ReplaceConnection(connection *StandaloneSession) {
	discardRelay(l.Connection)
	l.Connection = connection
	// The replacement is a full synced connection, so the lease may hand
	// it back to the actor like any other.
	l.Unverified = false
	l.BarrierCommandID = ""
	l.BarrierReadyCursor = core.RelayCursor{}
}

// Release hands the connection back to its actor. An unverified lease's
// connection has no projection to hand back, so releasing it drops it.
func (l *ManagedSessionLease) Release() {
	if l.LeaseID == nil {
		panic("managed session lease has already been released")
	}
	leaseID := *l.LeaseID
	l.LeaseID = nil
	connection := l.Connection
	l.Connection = nil
	if l.Unverified {
		discardRelay(connection)
		connection = nil
	}
	if err := l.Releases.Send(ReturnedConnection{LeaseID: leaseID, Connection: connection}); err != nil {
		// The actor did not take the connection, so nobody else closes it.
		closeStandalone(connection)
		slog.Warn("session actor stopped before receiving released relay connection",
			"session_id", l.SessionID, "operation", "lease_release", "error", err.Error())
	}
}

// Close is Rust's Drop: an unreleased lease drops its connection.
func (l *ManagedSessionLease) Close() {
	if l.LeaseID == nil {
		return
	}
	leaseID := *l.LeaseID
	l.LeaseID = nil
	// Drop the proxy before telling the actor to reconnect so the relay
	// observes EOF and releases any abandoned checkpoint barrier first.
	discardRelay(l.Connection)
	l.Connection = nil
	if err := l.Releases.Send(ReturnedConnection{LeaseID: leaseID, Connection: nil}); err != nil {
		slog.Warn("session actor stopped before receiving dropped relay lease",
			"session_id", l.SessionID, "operation", "lease_drop", "error", err.Error())
	}
}

// Clone is a copy of the handle with a place of its own (Rust's Clone):
// it has seen the view this handle has seen.
func (h *ManagedSessionHandle) Clone() *ManagedSessionHandle {
	clone := *h
	clone.View = h.View.Clone()
	return &clone
}

// Client narrows this controller-owned handle to the operations a control
// surface uses.
func (h *ManagedSessionHandle) Client() client.SessionHandle {
	return client.NewSessionHandle(&ClientSessionHandle{Handle: h.Clone()})
}

func (h *ManagedSessionHandle) ID() string { return h.SessionID }

func (h *ManagedSessionHandle) CurrentView() client.ManagedSessionView {
	return h.View.Borrow()
}

// IsStopped reports whether the per-session actor behind this handle has
// retired. The manager itself may still be alive with a replacement actor, so
// callers holding long-lived handles use this to reacquire the current one.
func (h *ManagedSessionHandle) IsStopped() bool {
	return h.Commands.IsClosed()
}

func (h *ManagedSessionHandle) HasChanged() (bool, error) {
	changed, err := h.View.HasChanged()
	if err != nil {
		return false, fmt.Errorf("session manager stopped: %w", err)
	}
	return changed, nil
}

func (h *ManagedSessionHandle) Changed(ctx context.Context) (client.ManagedSessionView, error) {
	if err := h.View.Changed(ctx); err != nil {
		return client.ManagedSessionView{}, fmt.Errorf("session manager stopped: %w", err)
	}
	return h.CurrentView(), nil
}

func (h *ManagedSessionHandle) Submit(ctx context.Context, commandID string, command core.RelayCommand) (uint64, error) {
	pending, err := h.EnqueueSubmit(ctx, commandID, command)
	if err != nil {
		return 0, err
	}
	return pending.Wait(ctx)
}

func (h *ManagedSessionHandle) EnqueueSubmit(ctx context.Context, commandID string, command core.RelayCommand) (PendingRelaySubmit, error) {
	return h.EnqueueSubmitInner(ctx, commandID, command)
}

// DeliverMailboxEvent: mailbox submissions share ordinary actor admission and
// command-ID retries, but expose terminal outbox disposition to their
// delivery owner.
func (h *ManagedSessionHandle) DeliverMailboxEvent(ctx context.Context, event core.MailboxEvent) (store.MailboxEventDelivery, error) {
	eventKey := event.Key
	pending, err := h.EnqueueSubmit(ctx, store.MailboxCommandID(eventKey), core.RelayCommandDeliverMailboxEvent{Event: event})
	if err != nil {
		return nil, err
	}
	reply, err := pending.Response.Recv(ctx)
	if err != nil {
		return nil, fmt.Errorf("session manager stopped: %w", err)
	}
	if reply.Failure == nil {
		return store.MailboxEventDeliveryAccepted{Value: reply.Ordinal}, nil
	}
	failure := reply.Failure
	sessionID := h.SessionID
	status, err := relayBlocking(ctx, "mailbox disposition reader failed", func() (store.MailboxDeliveryState, error) {
		return store.MailboxDeliveryStateOf(sessionID, eventKey)
	})
	if err != nil {
		return nil, err
	}
	switch state := status.(type) {
	case store.MailboxDeliveryStateDiscarded:
		return store.MailboxEventDeliveryDiscarded{}, nil
	case store.MailboxDeliveryStateFailed:
		return store.MailboxEventDeliveryFailed{Value: state.Value}, nil
	default:
		// Pending, or Accepted: only the actor returns acceptance after relay
		// catch-up; an error may leave a pre-/clear receipt in SQLite.
		if !failure.Failure.Unconfirmed && !failure.Failure.Refused {
			return store.MailboxEventDeliveryPending{Value: failure.Failure.Message}, nil
		}
		return nil, errors.New(failure.Failure.Message)
	}
}

func (h *ManagedSessionHandle) EnqueueSubmitInner(ctx context.Context, commandID string, command core.RelayCommand) (PendingRelaySubmit, error) {
	reply, response := async.NewOneshot[SubmitReply]()
	if err := h.Commands.Send(ctx, ActorCommandSubmit{
		QueuedAt:  time.Now(),
		CommandID: commandID,
		Command:   command,
		Reply:     reply,
	}); err != nil {
		return PendingRelaySubmit{}, fmt.Errorf("session manager stopped: %w", err)
	}
	return PendingRelaySubmit{Response: response}, nil
}

func (h *ManagedSessionHandle) SyncNow(ctx context.Context) error {
	pending, err := h.EnqueueSync(ctx)
	if err != nil {
		return err
	}
	return pending.Wait(ctx)
}

func (h *ManagedSessionHandle) RespondElicitation(ctx context.Context, elicitationID string, response core.ElicitationResponse) error {
	reply, result := async.NewOneshot[error]()
	if err := h.Commands.Send(ctx, ActorCommandRespondElicitation{
		ElicitationID: elicitationID,
		Response:      response,
		Reply:         reply,
	}); err != nil {
		return fmt.Errorf("session manager stopped: %w", err)
	}
	return h.receiveActorReply(ctx, result)
}

func (h *ManagedSessionHandle) StopBackgroundTask(ctx context.Context, id string) error {
	return h.StopBackgroundTaskIfIdle(ctx, id, nil)
}

func (h *ManagedSessionHandle) StopBackgroundTaskIfIdle(ctx context.Context, backgroundTaskID string, ifIdle *core.StopBackgroundTaskIfIdle) error {
	reply, result := async.NewOneshot[error]()
	if err := h.Commands.Send(ctx, ActorCommandStopBackgroundTask{IfIdle: ifIdle, BackgroundTaskID: backgroundTaskID, Reply: reply}); err != nil {
		return fmt.Errorf("session manager stopped: %w", err)
	}
	return h.receiveActorReply(ctx, result)
}

// InstallPromptContext installs background text the harness reads with the
// next real prompt. It creates no transcript turn, so the user never sees it.
func (h *ManagedSessionHandle) InstallPromptContext(ctx context.Context, text string) error {
	reply, result := async.NewOneshot[error]()
	if err := h.Commands.Send(ctx, ActorCommandInstallPromptContext{Text: text, Reply: reply}); err != nil {
		return fmt.Errorf("session manager stopped: %w", err)
	}
	return h.receiveActorReply(ctx, result)
}

// Reviewer drives the session's turn-review reviewer.
//
// The reviewer shares this session's relay connection, so its actions queue
// behind the session's own and are refused while a lifecycle operation holds
// the connection.
func (h *ManagedSessionHandle) Reviewer(ctx context.Context, action client.ReviewerAction) (client.ReviewerOutcome, error) {
	reply, result := async.NewOneshot[async.Result[client.ReviewerOutcome]]()
	if err := h.Commands.Send(ctx, ActorCommandReviewer{QueuedAt: time.Now(), Role: nil, Action: action, Reply: reply}); err != nil {
		return nil, fmt.Errorf("session manager stopped: %w", err)
	}
	// A caller that stops waiting drops the receiver, which is what tells the
	// actor (and a remote manager's owner) the reply is no longer wanted.
	defer result.Drop()
	outcome, err := result.Recv(ctx)
	if err != nil {
		return nil, fmt.Errorf("session manager stopped: %w", err)
	}
	return outcome.Value, outcome.Err
}

func (h *ManagedSessionHandle) EnqueueSync(ctx context.Context) (PendingRelaySync, error) {
	reply, response := async.NewOneshot[error]()
	if err := h.Commands.Send(ctx, ActorCommandSync{Reply: reply}); err != nil {
		return PendingRelaySync{}, fmt.Errorf("session manager stopped: %w", err)
	}
	return PendingRelaySync{Response: response}, nil
}

// RunOnConnection runs job on this session actor's own relay connection. The
// job is refused, never dropped, when the actor cannot run it.
func (h *ManagedSessionHandle) RunOnConnection(ctx context.Context, job RelayConnectionJob) {
	if err := h.Commands.Send(ctx, ActorCommandRelayJob{Job: job}); err != nil {
		job.Refuse(&RelayJobDeferred{Reason: RelayJobActorStopped})
	}
}

// ClaimSubagentRequests durably claims queued sub-agent requests on this
// session's own relay connection before any of them is executed.
//
// A worker older than the claim protocol answers `Unsupported`, and the
// caller executes as before. A transport failure is an error: the caller must
// keep the request retryable rather than treat it as withdrawn.
func (h *ManagedSessionHandle) ClaimSubagentRequests(ctx context.Context, requestIDs []string) (client.SubagentRequestClaim, error) {
	reply, response := async.NewOneshot[async.Result[client.SubagentRequestClaim]]()
	h.RunOnConnection(ctx, &claimSubagentRequestsJob{requestIDs: requestIDs, reply: reply})
	claimed, err := response.Recv(ctx)
	if err != nil {
		return client.SubagentRequestClaim{}, fmt.Errorf("session manager stopped: %w", err)
	}
	return claimed.Value, claimed.Err
}

// SyncGithubToken makes the worker hold token, or no token when it is nil,
// on its actor-owned relay connection, with credential sync's own install and
// removal; a worker that refuses either reports it to the caller. This
// keeps export from opening a second connection while a turn is active.
// An unreachable worker's actor runs writeRoot before it resumes recovery.
// The caller holds the session's delivery turn (DeliveryRegistry.DeliverGithubToken).
func (h *ManagedSessionHandle) SyncGithubToken(ctx context.Context, token *string, writeRoot func(ctx context.Context, admission *core.ForegroundAdmission) error) error {
	reply, response := async.NewOneshot[error]()
	startedTx, startedRx := async.NewOneshot[struct{}]()
	h.RunOnConnection(ctx, &syncGithubTokenJob{sessionID: h.SessionID, token: token, writeRoot: writeRoot, started: startedTx, reply: reply})
	installed, err := response.Recv(ctx)
	if err != nil {
		// Drop and Send decide whether we withdrew before the actor claimed
		// the write. Once claimed, hold the delivery turn through cleanup.
		startedRx.Drop()
		if _, pending, startedErr := startedRx.TryRecv(); !pending && startedErr == nil {
			_, _ = response.Recv(context.WithoutCancel(ctx))
		}
		return fmt.Errorf("GitHub token refresh did not receive a relay result: %w", err)
	}
	return installed
}

// AskParkQuestion is RelayClient.AskParkQuestion on this session's own relay
// connection. It is refused with a RelayJobDeferred while a lifecycle
// operation holds the connection: the question is not worth queueing.
func (h *ManagedSessionHandle) AskParkQuestion(ctx context.Context, since uint64, terms core.IdleParkTerms) (refused string, err error) {
	reply, response := async.NewOneshot[async.Result[string]]()
	h.RunOnConnection(ctx, &askParkQuestionJob{since: since, terms: terms, reply: reply})
	answer, err := response.Recv(ctx)
	if err != nil {
		return "", fmt.Errorf("the park question did not receive a relay result: %w", err)
	}
	return answer.Value, answer.Err
}

func (h *ManagedSessionHandle) LeaseConnection(ctx context.Context, admission core.HoldsSession) (*ManagedSessionLease, error) {
	return h.leaseConnectionFor(ctx, LeaseModeNormal{}, admission)
}

// LeaseIdleConnection reserves a worker's control channel only once it is
// safe to replace; nil when the worker is not idle.
func (h *ManagedSessionHandle) LeaseIdleConnection(ctx context.Context, harness core.HarnessKind, replacement core.WorkerReplacement, admission core.HoldsSession) (*ManagedSessionLease, error) {
	lease, err := h.leaseConnectionFor(ctx, LeaseModeIdleReplacement{Harness: harness, Replacement: replacement}, admission)
	if err != nil {
		var notIdle SessionNotIdle
		if errors.As(err, &notIdle) {
			return nil, nil
		}
		return nil, err
	}
	return lease, nil
}

func (h *ManagedSessionHandle) LeaseConnectionForIdleSuspend(ctx context.Context, admission core.HoldsSession, commandID string) (*ManagedSessionLease, error) {
	return h.leaseConnectionFor(ctx, LeaseModeIdleSuspend{CommandID: commandID}, admission)
}

// LeaseIdleConnectionUnverified reserves an idle worker that the daemon
// cannot verify, without syncing its events; nil when the worker is not
// idle, does not support the reservation, or already runs this build.
func (h *ManagedSessionHandle) LeaseIdleConnectionUnverified(ctx context.Context, harness core.HarnessKind, replacement core.WorkerReplacement, admission core.HoldsSession) (*ManagedSessionLease, error) {
	lease, err := h.leaseConnectionFor(ctx, LeaseModeIdleReplacementUnverified{Harness: harness, Replacement: replacement}, admission)
	if err != nil {
		var notIdle SessionNotIdle
		if errors.As(err, &notIdle) {
			return nil, nil
		}
		return nil, err
	}
	return lease, nil
}

func (h *ManagedSessionHandle) leaseConnectionFor(ctx context.Context, mode LeaseMode, admission core.HoldsSession) (*ManagedSessionLease, error) {
	held := admission.Admission()
	defer held.Release()
	relayAdmission, err := held.Lease(ctx, h.SessionID)
	if err != nil {
		return nil, err
	}
	reply, response := async.NewOneshot[async.Result[*ManagedSessionLease]]()
	if err := h.Commands.Send(ctx, ActorCommandLease{
		Admission: relayAdmission,
		Returns:   h.Releases,
		Mode:      mode,
		Reply:     reply,
	}); err != nil {
		// The actor never received the request, so the reservation is still ours.
		relayAdmission.Release()
		return nil, fmt.Errorf("session manager stopped: %w", err)
	}
	leased, err := response.Recv(ctx)
	if err != nil {
		// The requester is gone (its context ended). Drop the receiver so
		// the actor's reply fails from here on, then take any value it
		// already sent — the send can race our cancellation — and hand
		// its lease straight back, so no actor stays leased to a departed
		// requester. A value the actor sends after the Drop fails its
		// Send instead, and its failure path restores the connection.
		response.Drop()
		if late, pending, lateErr := response.TryRecv(); lateErr == nil && !pending && late.Value != nil {
			late.Value.Release()
		}
		return nil, fmt.Errorf("session manager stopped: %w", err)
	}
	return leased.Value, leased.Err
}

// claimSubagentRequestsJob is the relay job behind ClaimSubagentRequests.
type claimSubagentRequestsJob struct {
	requestIDs []string
	reply      *async.OneshotSender[async.Result[client.SubagentRequestClaim]]
}

func (j *claimSubagentRequestsJob) Run(ctx context.Context, relay *RelayClient) {
	var result async.Result[client.SubagentRequestClaim]
	if relay.ProtocolVersion() < core.RelayColocatedP2PProtocol {
		result.Value = client.SubagentRequestClaim{Unsupported: true}
	} else {
		claim, err := relay.ClaimSubagentRequests(ctx, j.requestIDs)
		if err != nil {
			result.Err = errors.New(err.Error())
		} else {
			result.Value = client.SubagentRequestClaim{
				Claimed:                        claim.Claimed,
				PeerAcceptedRequestIDs:         claim.PeerAcceptedRequestIDs,
				PeerMayHaveDeliveredRequestIDs: claim.PeerMayHaveDeliveredRequestIDs,
				PeerEventKeys:                  claim.PeerEventKeys,
			}
		}
	}
	j.reply.Send(result)
}

func (j *claimSubagentRequestsJob) Refuse(err error) {
	// Keep the error's type: the caller tells a deferral from a failure.
	j.reply.Send(async.Result[client.SubagentRequestClaim]{Err: err})
}

// WakeWhenUsable is the trait's default: false.
func (j *claimSubagentRequestsJob) WakeWhenUsable() bool { return false }

// syncGithubTokenJob is the relay job behind SyncGithubToken.
type syncGithubTokenJob struct {
	started   *async.OneshotSender[struct{}]
	writeRoot func(ctx context.Context, admission *core.ForegroundAdmission) error
	sessionID string
	token     *string
	reply     *async.OneshotSender[error]
}

func (j *syncGithubTokenJob) Run(ctx context.Context, relay *RelayClient) {
	_, err := applyGithubToken(ctx, relay, j.sessionID, j.token)
	if err != nil {
		err = errors.New(err.Error())
	}
	if !j.reply.Send(err) {
		slog.Debug("GitHub token refresh result receiver was dropped")
	}
}

func (j *syncGithubTokenJob) Refuse(err error) {
	j.reply.Send(errors.New(err.Error()))
}

// WakeWhenUsable is the trait's default: false.
func (j *syncGithubTokenJob) WakeWhenUsable() bool { return false }

// askParkQuestionJob is the relay job behind AskParkQuestion.
type askParkQuestionJob struct {
	since uint64
	terms core.IdleParkTerms
	reply *async.OneshotSender[async.Result[string]]
}

func (j *askParkQuestionJob) Run(ctx context.Context, relay *RelayClient) {
	refused, err := relay.AskParkQuestion(ctx, j.since, j.terms)
	if !j.reply.Send(async.Result[string]{Value: refused, Err: err}) {
		slog.Debug("park question result receiver was dropped")
	}
}

func (j *askParkQuestionJob) Refuse(err error) { j.reply.Send(async.Result[string]{Err: err}) }

func (j *askParkQuestionJob) WakeWhenUsable() bool { return false }

// SessionNotIdle is the error of a lease that needed an idle session.
type SessionNotIdle struct{}

func (SessionNotIdle) Error() string {
	return "session still has work in flight; upgrade deferred"
}

// PendingRelaySubmit is a submit the actor has accepted for queueing: its
// relay ordinal arrives on Response.
type PendingRelaySubmit struct {
	Response *async.OneshotReceiver[SubmitReply]
}

func (p PendingRelaySubmit) Wait(ctx context.Context) (uint64, error) {
	reply, err := p.Response.Recv(ctx)
	if err != nil {
		return 0, fmt.Errorf("%w: %w", client.DeliveryUnconfirmed{}, err)
	}
	if reply.Failure == nil {
		return reply.Ordinal, nil
	}
	failure := reply.Failure
	result := errors.New(failure.Failure.Message)
	if failure.localStore {
		result = &store.LocalFailure{Cause: result}
	}
	if failure.submissionFenced {
		result = fmt.Errorf("%w: %w", SubmissionFenced{}, result)
	}
	if failure.Code != nil {
		result = fmt.Errorf("%w: %w", SubmitRefusalCode{Code: *failure.Code}, result)
	}
	switch {
	case failure.Failure.Unconfirmed:
		result = fmt.Errorf("%w: %w", client.DeliveryUnconfirmed{}, result)
	case failure.Failure.Refused:
		result = fmt.Errorf("%w: %w", client.Refused{}, result)
	}
	return 0, result
}

// PendingRelaySync is a sync the actor has accepted for queueing.
type PendingRelaySync struct {
	Response *async.OneshotReceiver[error]
}

func (p PendingRelaySync) Wait(ctx context.Context) error {
	synced, err := p.Response.Recv(ctx)
	if err != nil {
		return fmt.Errorf("session manager stopped: %w", err)
	}
	return synced
}

// SubmitRefusalCode is in-process refusal detail; the client failure's wire
// representation is unchanged.
type SubmitRefusalCode struct {
	Code core.RelayErrorCode
}

func (e SubmitRefusalCode) Error() string {
	return fmt.Sprintf("relay refusal (%s)", relayErrorCodeDebug(e.Code))
}

// receiveActorReply waits for an actor's answer to a command whose reply is
// an error (Rust's `result.await.context("session manager stopped")?
// .map_err(anyhow::Error::msg)`).
func (h *ManagedSessionHandle) receiveActorReply(ctx context.Context, result *async.OneshotReceiver[error]) error {
	answer, err := result.Recv(ctx)
	if err != nil {
		return fmt.Errorf("session manager stopped: %w", err)
	}
	return answer
}

type listFinishedKeysJob struct {
	after string
	reply *async.OneshotSender[async.Result[core.RelayResponsePayloadPinnedFinishedKeys]]
}

func (j *listFinishedKeysJob) Run(ctx context.Context, relay *RelayClient) {
	page, err := relay.ListPinnedFinishedKeys(ctx, j.after)
	j.reply.Send(async.Result[core.RelayResponsePayloadPinnedFinishedKeys]{Value: page, Err: err})
}
func (j *listFinishedKeysJob) Refuse(err error) {
	j.reply.Send(async.Result[core.RelayResponsePayloadPinnedFinishedKeys]{Err: err})
}
func (j *listFinishedKeysJob) WakeWhenUsable() bool { return false }
func (h *ManagedSessionHandle) ListPinnedFinishedKeys(ctx context.Context, after string) (core.RelayResponsePayloadPinnedFinishedKeys, error) {
	reply, response := async.NewOneshot[async.Result[core.RelayResponsePayloadPinnedFinishedKeys]]()
	h.RunOnConnection(ctx, &listFinishedKeysJob{after: after, reply: reply})
	result, err := response.Recv(ctx)
	if err != nil {
		return core.RelayResponsePayloadPinnedFinishedKeys{}, err
	}
	return result.Value, result.Err
}

type retireFinishedKeysJob struct {
	pins  []core.FinishedKeyPin
	reply *async.OneshotSender[error]
}

func (j *retireFinishedKeysJob) Run(ctx context.Context, relay *RelayClient) {
	j.reply.Send(relay.RetireFinishedKeys(ctx, j.pins))
}
func (j *retireFinishedKeysJob) Refuse(err error)     { j.reply.Send(err) }
func (j *retireFinishedKeysJob) WakeWhenUsable() bool { return false }

func (h *ManagedSessionHandle) RetireFinishedKeys(ctx context.Context, pins []core.FinishedKeyPin) error {
	reply, response := async.NewOneshot[error]()
	h.RunOnConnection(ctx, &retireFinishedKeysJob{pins: pins, reply: reply})
	result, err := response.Recv(ctx)
	if err != nil {
		return fmt.Errorf("session manager stopped: %w", err)
	}
	return result
}
