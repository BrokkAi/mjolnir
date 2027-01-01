// Port of mj-worker/src/worker_runtime/unix.rs.
//
// The Unix worker daemon: it recovers the durable relay, publishes the
// control socket, prepares and starts the harness under its own supervisor,
// and serves relay connections until the session closes or the worker stops.
//
// Rust's tokio primitives map onto Go as follows in this module and its
// submodules: a CancellationToken is a context.Context (observed) together
// with its context.CancelFunc (cancelled); a JoinHandle is a
// *core.JoinHandle, aborted through the cancel function of the context its
// task runs under; a watch channel is a *async.WatchCell; a TaskTracker is a
// *sync.WaitGroup. The ACP command channel and the dispatch wake channel are
// commandChannel (worker_runtime_channels.go) and dispatchWakeChannel below,
// because their senders must see a receiver that is gone, and dispatch must
// reserve command capacity before it claims durable work.

package worker

import (
	"bufio"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"weak"

	acpschema "github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/harnessinstall"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
	"github.com/BrokkAi/mjolnir/go/internal/workerreview"
)

// acpEventChannelCapacity is the ACP runtime's event channel capacity.
const acpEventChannelCapacity = 256

// localPreparationStepTimeout bounds one local preparation step. Cold local
// filesystems can take minutes to traverse under host pressure. Subagent
// profile, project memory, ACP setup, and bridge start each get three
// minutes, with no local preparation stage exceeding five minutes.
const localPreparationStepTimeout = 3 * time.Minute

// acpCommandChannelCapacity is the ACP command channel's capacity (Rust:
// mpsc::channel(32) in build_acp_setup).
const acpCommandChannelCapacity = 32

// preparationSnapshot is what the preparation supervisor publishes to the
// connection handlers: where preparation is, and once Started, the services
// the prepared harness offers.
type preparationSnapshot struct {
	// state is nil (Rust's None) only for handlers with no primary
	// preparation supervisor.
	state    core.HarnessPreparation
	services *preparedConnectionServices
	// stepDeadline is the current step's own bound, which also bounds the
	// threads it starts; zero when there is none.
	stepDeadline time.Time
}

// isPending is whether preparation has not yet published Started.
func (s *preparationSnapshot) isPending() bool {
	_, started := s.state.(core.HarnessPreparationStarted)
	return !started
}

// preparedConnectionServices are the live services a prepared harness offers
// each relay connection.
type preparedConnectionServices struct {
	commands  *commandChannel
	reviewer  *reviewCapture
	subagents *SubagentEndpoint
	// quiesce hands a request_quiesce to the relay coordinator.
	quiesce *quiesceQueue
	// stopMonitor stops one utility monitor through the utility service,
	// the way a background-task stop does; nil when no service runs.
	stopMonitor func(ctx context.Context, taskID string) error
}

// quiesceRequest is one request_quiesce handed to the relay coordinator,
// with the reply its connection waits on.
type quiesceRequest struct {
	request core.RelayRequest
	reply   *quiesceReply
}

// quiesceAnswer is the coordinator's answer: the response body and, when the
// request was admitted, the guard that holds shutdown back until the reply
// is delivered.
type quiesceAnswer struct {
	body  core.RelayResponseBody
	guard *quiesceReplyGuard
}

// releaseQuiesceReply drops a reply guard that may be absent: the worker's
// shutdown no longer waits for the reply it covered.
func releaseQuiesceReply(guard *quiesceReplyGuard) {
	if guard != nil {
		guard.release()
	}
}

// quiesceReply is the oneshot channel of a quiesce answer.
type quiesceReply = oneshotChannel[quiesceAnswer]

func newQuiesceReply() *quiesceReply {
	return newOneshot(func(answer quiesceAnswer) { releaseQuiesceReply(answer.guard) })
}

// oneshotChannel is tokio's oneshot channel: one value, and the sender sees
// a receiver that is gone. A value nobody will receive is dropped through
// drop, as Rust drops it with the channel.
type oneshotChannel[T any] struct {
	mu     sync.Mutex
	closed bool
	// gone is closed when the receiver is dropped.
	gone chan struct{}
	// senderDropped is closed when the sender is dropped without a value.
	senderDropped chan struct{}
	abandoned     bool
	value         chan T
	drop          func(T)
}

func newOneshot[T any](drop func(T)) *oneshotChannel[T] {
	return &oneshotChannel[T]{
		gone: make(chan struct{}), senderDropped: make(chan struct{}),
		value: make(chan T, 1), drop: drop,
	}
}

// isClosed is whether the receiver is gone (Rust: Sender::is_closed).
func (o *oneshotChannel[T]) isClosed() bool {
	select {
	case <-o.gone:
		return true
	default:
		return false
	}
}

// receiverGone is closed once the receiver is dropped (Rust: Sender::closed).
func (o *oneshotChannel[T]) receiverGone() <-chan struct{} { return o.gone }

// receive is the receiving side.
func (o *oneshotChannel[T]) receive() <-chan T { return o.value }

// abandon is the sender being dropped without a value: the receiver sees
// senderGone, and still takes a value that was sent first.
func (o *oneshotChannel[T]) abandon() {
	o.mu.Lock()
	defer o.mu.Unlock()
	if !o.abandoned {
		o.abandoned = true
		close(o.senderDropped)
	}
}

// senderGone is closed once the sender was dropped.
func (o *oneshotChannel[T]) senderGone() <-chan struct{} { return o.senderDropped }

// closeReceiver is dropping the receiver: a value already sent and not
// received is dropped.
func (o *oneshotChannel[T]) closeReceiver() {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed {
		return
	}
	o.closed = true
	close(o.gone)
	select {
	case value := <-o.value:
		o.drop(value)
	default:
	}
}

// send delivers the value; when the receiver is gone the value is dropped
// and send reports false.
func (o *oneshotChannel[T]) send(value T) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed {
		o.drop(value)
		return false
	}
	o.value <- value
	return true
}

// quiesceQueue is Rust's unbounded channel of quiesce requests: sending never
// waits, and fails once the coordinator has stopped.
type quiesceQueue struct {
	mu     sync.Mutex
	items  []*quiesceRequest
	closed bool
	// wake holds one token while items is not empty.
	wake chan struct{}
}

func newQuiesceQueue() *quiesceQueue {
	return &quiesceQueue{wake: make(chan struct{}, 1)}
}

func (q *quiesceQueue) send(request *quiesceRequest) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return errors.New("channel closed")
	}
	q.items = append(q.items, request)
	select {
	case q.wake <- struct{}{}:
	default:
	}
	return nil
}

// ready is signalled while a request may be queued.
func (q *quiesceQueue) ready() <-chan struct{} { return q.wake }

// tryReceive takes the next queued request, if any.
func (q *quiesceQueue) tryReceive() (*quiesceRequest, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.items) == 0 {
		return nil, false
	}
	request := q.items[0]
	q.items[0] = nil
	q.items = q.items[1:]
	if len(q.items) > 0 {
		select {
		case q.wake <- struct{}{}:
		default:
		}
	}
	return request, true
}

// closeReceiver is the coordinator stopping: a request still queued is
// dropped, which its connection sees as a coordinator that stopped.
func (q *quiesceQueue) closeReceiver() {
	q.mu.Lock()
	q.closed = true
	queued := q.items
	q.items = nil
	q.mu.Unlock()
	for _, request := range queued {
		request.reply.abandon()
	}
}

// quiesceAttempt is Rust's QuiesceAttempt: drain more runtime events first,
// or answer. accepted is the suspend request a quiescence left durable; parked
// is whether the worker agreed to a park, which leaves none.
type quiesceAttempt struct {
	drainMore bool
	answer    core.RelayResponseBody
	accepted  *core.SuspendRequest
	parked    bool
}

// preparationQuiesce is Rust's PreparationQuiesce: wait for in-flight
// mutations, or answer with what the preparation snapshot says. body is nil
// when the request goes on to the prepared services.
type preparationQuiesce struct {
	drainMore bool
	snapshot  preparationSnapshot
	body      *core.RelayResponseBody
	guard     *quiesceReplyGuard
}

// goalJournal is the journal the goal recovery writes its decisions to. It
// holds a mutation guard while it writes, so a quiescence waits for it, and
// refuses once the relay is quiescing.
func goalJournal(relay *RelayCell) core.GoalJournal {
	return func(update acpschema.SessionUpdate) error {
		guard := relay.mutationGate.tryEnter()
		if guard == nil {
			return errors.New("relay session is quiescing")
		}
		defer guard.release()
		_, err := RelayWriteResult(relay, func(durable *DurableRelay) (struct{}, error) {
			_, err := durable.RecordSessionUpdate(update)
			return struct{}{}, err
		})
		return err
	}
}

// quiescePrecheck answers a request_quiesce that needs no stop, or refuses
// it; nil when the worker should be stopped for it.
func quiescePrecheck(relay *DurableRelay, request core.RelayRequest, preparation core.HarnessPreparation) *core.RelayResponseBody {
	quiesce, ok := request.(core.RelayRequestRequestQuiesce)
	if !ok {
		panic("quiesce requests only")
	}
	if owner := relay.quiescedOperation(); owner != nil {
		if *owner == quiesce.Operation {
			return nil
		}
		body := compactionError(core.RelayErrorCodeInvalidState, "worker is already quiescing for another operation")
		return &body
	}
	if quiesce.Park {
		if reason := relay.parkCommitBlocker(&quiesce, preparation); reason != "" {
			var body core.RelayResponseBody = core.RelayResponseBodyOk{Payload: core.RelayResponsePayloadIdleReservation{Refused: &reason}}
			return &body
		}
		return nil
	}
	receipt, found, err := core.WorkerSuspendRead[core.SuspendReceipt](relay.Root(), core.WorkerSuspendReceipt)
	if err != nil {
		body := compactionError(core.RelayErrorCodeInternal, err.Error())
		return &body
	}
	complete := found && receipt.Operation == quiesce.Operation
	var refusal *string
	if !complete {
		if message, refused := relay.closeCutRefusal(quiesce.BarrierCommandID, &quiesce.Expected); refused {
			refusal = &message
		} else if quiesce.IdleFor != "" && !relay.safeToMove(relay.idleHarness(), quiesce.IdleFor, &quiesce.BarrierCommandID, preparation) {
			message := "session became busy before Move"
			refusal = &message
		} else if quiesce.IdleSuspend {
			// Some work (e.g. a foreground terminal job) does not move
			// the journal cursor. Recheck it while holding the relay writer.
			if busy := relay.suspendBusyReasonIgnoringBarrier(preparation, &quiesce.BarrierCommandID); busy != nil {
				message := busy.String()
				refusal = &message
			}
		}
	}
	switch decision := core.SourceCutMachineQuiescenceOf(complete, refusal); decision.Kind {
	case core.SourceCutMachineQuiescenceAlreadyComplete:
		if _, err := core.ValidateAcceptedScope(relay.Root(), quiesce.Operation, quiesce.Checkout, quiesce.ChildSessions, !quiesce.IdleSuspend); err != nil {
			body := compactionError(core.RelayErrorCodeInternal, err.Error())
			return &body
		}
		body := core.RelayResponseBody(core.RelayResponseBodyOk{Payload: core.RelayResponsePayloadQuiesceAccepted{}})
		return &body
	case core.SourceCutMachineQuiescenceRefuse:
		body := core.RelayResponseBody(core.RelayResponseBodyError{Error: core.RelayProtocolError{
			Code:      core.RelayErrorCodeInvalidState,
			Message:   decision.Reason,
			Retryable: false,
		}})
		return &body
	default:
		return nil
	}
}

// tryAcceptQuiesce is the quiescence decision without pausing runtime-event
// admission (Rust: cfg(test)).
func tryAcceptQuiesce(relay *DurableRelay, gate *runtimeEventGate, mutationGate *quiesceMutationGate, request core.RelayRequest) quiesceAttempt {
	return tryAcceptQuiesceInner(relay, gate, mutationGate, request, false)
}

// tryAcceptQuiesceBounded is the quiescence decision of one drain round; the
// drain guard keeps runtime-event admission paused across rounds.
func tryAcceptQuiesceBounded(relay *DurableRelay, drain *runtimeEventDrainGuard, mutationGate *quiesceMutationGate, request core.RelayRequest) quiesceAttempt {
	return tryAcceptQuiesceInner(relay, drain.gate(), mutationGate, request, true)
}

func tryAcceptQuiesceInner(relay *DurableRelay, gate *runtimeEventGate, mutationGate *quiesceMutationGate, request core.RelayRequest, pauseAdmission bool) quiesceAttempt {
	if answer := quiescePrecheck(relay, request, nil); answer != nil {
		return quiesceAttempt{answer: *answer}
	}
	gate.mu.Lock()
	defer gate.mu.Unlock()
	mutationGate.mu.Lock()
	defer mutationGate.mu.Unlock()
	alreadyQuiesced := relay.quiescedOperation() != nil
	if !alreadyQuiesced && mutationGate.inFlight != 0 {
		// Never hold runtime-event admission paused while a mutation guard is
		// live (e.g. terminal creation emits TerminalStarted before dropping it).
		if gate.draining {
			gate.draining = false
			gate.notifyLocked()
		}
		return quiesceAttempt{drainMore: true}
	}
	if gate.queued != 0 {
		if pauseAdmission {
			gate.draining = true
		}
		return quiesceAttempt{drainMore: true}
	}
	answer, accepted := acceptCheckedQuiesce(relay, request, func(closed bool) {
		gate.quiesced = closed
		mutationGate.quiesced = closed
		if closed {
			gate.draining = false
			gate.notifyLocked()
		}
	}, requestQuiescenceOnHost)
	return quiesceAttempt{answer: answer, accepted: accepted, parked: accepted == nil && relay.isQuiesced()}
}

func acceptCheckedQuiesce(relay *DurableRelay, request core.RelayRequest, setQuiesced func(bool), stop func(string, core.RelayRequestRequestQuiesce, func(bool)) (*core.SuspendRequest, error)) (core.RelayResponseBody, *core.SuspendRequest) {
	quiesce, ok := request.(core.RelayRequestRequestQuiesce)
	if !ok {
		panic("quiesce requests only")
	}
	root := relay.Root()
	alreadyQuiesced := false
	if owner := relay.quiescedOperation(); owner != nil && *owner == quiesce.Operation {
		alreadyQuiesced = true
	}
	fence := func(closed bool) {
		if closed {
			operation := quiesce.Operation
			relay.setQuiescedOperation(&operation)
		} else if !alreadyQuiesced {
			relay.setQuiescedOperation(nil)
		}
		setQuiesced(closed || alreadyQuiesced)
	}
	if quiesce.Park {
		fence(true)
		return core.RelayResponseBodyOk{Payload: core.RelayResponsePayloadQuiesceAccepted{}}, nil
	}
	accepted, err := stop(root, quiesce, fence)
	if err != nil {
		var fenced *FencedSuspendRequest
		var acceptedRequest *core.SuspendRequest
		if errors.As(err, &fenced) {
			request := fenced.Request
			acceptedRequest = &request
		}
		return compactionError(core.RelayErrorCodeInternal, err.Error()), acceptedRequest
	}
	return core.RelayResponseBodyOk{Payload: core.RelayResponsePayloadQuiesceAccepted{}}, accepted
}

// sharedSubagents is the one owner of the worker's sub-agent socket: the
// first launch that needs it, at startup or at an in-place reload, starts it,
// and stop ends it for good.
type sharedSubagents struct {
	writers  *cellWriters
	mu       sync.Mutex
	endpoint *SubagentEndpoint
	guard    *subagentSocketGuard
	closed   bool
	// presence is the worker's daemon presence, nil in tests that start
	// the socket without one.
	presence *DaemonPresence
}

func newSharedSubagents(presence *DaemonPresence, writers *cellWriters) *sharedSubagents {
	return &sharedSubagents{presence: presence, writers: writers}
}

// currentEndpoint is the served endpoint, nil before the socket starts.
func (s *sharedSubagents) currentEndpoint() *SubagentEndpoint {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.endpoint
}

// ensureEndpoint opens the in-process endpoint unless it exists, and starts
// or closes the socket as serveSocket says: a session that only subscribes
// to GitHub items has the endpoint but no socket a model's tools could reach.
// A newly opened endpoint is published in the preparation's services, so
// connected clients and their waits see it at once.
func (s *sharedSubagents) ensureEndpoint(runtime *core.Runtime, root string, relay *RelayCell, subagentKind *core.SubagentKind, handbackTool bool, serveSocket bool, preparation *async.WatchCell[preparationSnapshot]) (*SubagentEndpoint, error) {
	var detached *subagentSocketGuard
	endpoint, err := func() (*SubagentEndpoint, error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.closed {
			return nil, errors.New("worker is closing; cannot start sub-agent endpoint")
		}
		endpoint := s.endpoint
		if endpoint == nil {
			opened, err := subagentsOpenEndpoint(root, relay, s.writers, subagentKind, handbackTool, s.presence)
			if err != nil {
				return nil, err
			}
			s.endpoint = opened
			endpoint = opened
		}
		if serveSocket && s.guard == nil {
			guard, err := subagentsServe(runtime, root, endpoint)
			if err != nil {
				return nil, err
			}
			s.guard = guard
		} else if !serveSocket {
			var err error
			detached, err = s.detachSocketLocked(root)
			return endpoint, err
		}
		return endpoint, nil
	}()
	detached.join()
	if err != nil {
		return nil, err
	}
	if preparation != nil {
		preparation.SendModify(func(snapshot *preparationSnapshot) {
			if snapshot.services != nil {
				updated := *snapshot.services
				updated.subagents = endpoint
				snapshot.services = &updated
			}
		})
	}
	return endpoint, nil
}

// closeSocket stops serving the socket and removes it, leaving the endpoint.
func (s *sharedSubagents) closeSocket(root string) error {
	s.mu.Lock()
	guard, err := s.detachSocketLocked(root)
	s.mu.Unlock()
	guard.join()
	return err
}

// Unlink before a replacement can bind the same path. Join after unlocking.
func (s *sharedSubagents) detachSocketLocked(root string) (*subagentSocketGuard, error) {
	guard := s.guard
	if guard != nil {
		guard.detach()
		s.guard = nil
	}
	if err := os.Remove(filepath.Join(root, SubagentSocket)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return guard, err
	}
	return guard, nil
}

// stop closes the owner and stops the socket it serves.
func (s *sharedSubagents) stop() {
	s.mu.Lock()
	s.closed = true
	guard := s.guard
	s.guard = nil
	s.mu.Unlock()
	if guard != nil {
		guard.Release()
	}
}

// sharedSubagentsShutdownGuard stops the owner when released (Rust's Drop of
// SharedSubagentsShutdownGuard).
type sharedSubagentsShutdownGuard struct{ owner *sharedSubagents }

func (g *sharedSubagentsShutdownGuard) Release() { g.owner.stop() }

// runningHarness is a started bridge and its relay coordinator.
type runningHarness struct {
	acpTask *core.JoinHandle[error]
	// eventTask is the relay coordinator; eventAbort aborts it. It ends with
	// the suspend request a quiescence accepted, if one did.
	eventTask   *core.JoinHandle[coordinatorResult]
	eventAbort  context.CancelFunc
	acpShutdown context.CancelFunc
	// acpExited tells the coordinator the ACP runtime has stopped, so it
	// drains the runtime events that are left.
	acpExited           *cancellationToken
	commands            *commandChannel
	reviewer            *reviewCapture
	subagentSocketGuard *sharedSubagentsShutdownGuard
	utilMCPGuard        *utilMCPControllerGuard
	subagents           *SubagentEndpoint
	// harnessGC aborts the managed harness garbage collector; nil when none
	// runs.
	harnessGC    context.CancelFunc
	shellCleanup *sync.WaitGroup
	// managedHarness and managedNode are runtime leases kept in long-lived
	// ACP state so they cover supervisor replacement gaps as well as the
	// lifetime of any individual supervisor.
	managedHarness *harnessinstall.ManagedHarness
	managedNode    *harnessinstall.ManagedNodeRuntime
	// projectTools is stopped when the harness ends, before a closed session
	// is checkpointed.
	projectTools    *backgroundInstall
	suspendProgress *suspendProgressPublisher
}

// finishAfterBridge ends what the harness started beside its bridge, once the
// bridge and the coordinator have stopped: the project tools install, the
// shells, the sub-agent socket, the utility MCP service and the garbage
// collector. Callers that own the harness call it on every way out, so none
// of it can touch the relay after the worker closes it.
func (h *runningHarness) finishAfterBridge() {
	if h.suspendProgress != nil && h.suspendProgress.signal != nil {
		defer h.suspendProgress.watchHarness(h.projectTools)()
	}
	if h.projectTools != nil {
		h.projectTools.stop(context.Background())
	}
	h.shellCleanup.Wait()
	if h.subagentSocketGuard != nil {
		h.subagentSocketGuard.Release()
	}
	h.utilMCPGuard.Shutdown()
	if h.harnessGC != nil {
		h.harnessGC()
	}
}

// releaseLeases drops the runtime leases the running harness holds (Rust:
// the fields' Drop).
func (h *runningHarness) releaseLeases() {
	if h.managedHarness != nil {
		h.managedHarness.Release()
		h.managedHarness = nil
	}
	if h.managedNode != nil {
		h.managedNode.Release()
		h.managedNode = nil
	}
}

// preparationOutcome is how a harness preparation ended. There is no failed
// state to serve: a harness that cannot start ends the worker.
//
//sumtype:decl
type preparationOutcome interface{ isPreparationOutcome() }

// preparationOutcomeStarted is a started harness.
type preparationOutcomeStarted struct{ Value *runningHarness }

// preparationOutcomeCancelled is a Close that sealed the relay, or a worker
// stopping, before the bridge started. Value keeps request-side dispatch
// wakes deliverable while the sealed relay is served without a harness; nil
// when preparation no longer owned them.
type preparationOutcomeCancelled struct{ Value *dispatchWakeChannel }

// preparationOutcomeFailed is a harness that cannot start. The error carries
// a core.WorkerHarnessStartupFailure for the exit record.
type preparationOutcomeFailed struct{ Value error }

func (preparationOutcomeStarted) isPreparationOutcome()   {}
func (preparationOutcomeCancelled) isPreparationOutcome() {}
func (preparationOutcomeFailed) isPreparationOutcome()    {}

// preparationStop is why supervisePreparation did not return a prepared
// value; nil means it did.
//
//sumtype:decl
type preparationStop interface{ isPreparationStop() }

type preparationStopCancelled struct{}

type preparationStopFailed struct{ Value error }

func (preparationStopCancelled) isPreparationStop() {}
func (preparationStopFailed) isPreparationStop()    {}

// harnessPreparationSetup is everything the harness preparation owns.
type harnessPreparationSetup struct {
	credentials     credentialEndpointResult
	dispatchWake    *dispatchWakeChannel
	sharedSubagents *sharedSubagents
	// antigravityRefresh is the receiving side of the idle reservations'
	// refresh requests, handed to the coordinator the harness starts.
	antigravityRefresh   *antigravityRefreshChannel
	root                 string
	config               core.WorkerLaunchConfig
	relay                *RelayCell
	taskMonitors         *taskMonitors
	resumeSession        *string
	nativeSessionHistory NativeSessionHistory
	// capture is what a sub-agent's worker observes at the end of each turn.
	capture *WorkObserver
}

// credentialEndpointResult is Rust's Result<CredentialEndpoint, String>: the
// endpoint this relay's credential and skills requests use, or why the launch
// config cannot locate harness credentials.
type credentialEndpointResult struct {
	endpoint CredentialEndpoint
	// err is set when there is no endpoint; its text is the reason.
	err error
}

// kimiHome is Rust's Result<PathBuf, String> for the Kimi home the task
// monitor reads: the path, or why it cannot be located.
type kimiHome struct {
	path string
	// err is set when there is no path; its text is the reason.
	err error
}

// preparationStepBudget is one preparation step's deadline.
type preparationStepBudget struct {
	step      string
	startedAt time.Time
	deadline  time.Time
	timeout   time.Duration
}

// newPreparationStepBudget starts a step; zero timeout leaves it unbounded.
// Under a preparation writer it is also the step the gate names.
func newPreparationStepBudget(ctx context.Context, step string, timeout time.Duration) preparationStepBudget {
	startedAt := time.Now()
	if gate, ok := ctx.Value(activePreparationKey{}).(*preparationGate); ok {
		gate.setStep(step, startedAt)
	}
	var deadline time.Time
	if timeout > 0 {
		deadline = startedAt.Add(timeout)
	}
	return preparationStepBudget{step: step, startedAt: startedAt, deadline: deadline, timeout: timeout}
}

func (b *preparationStepBudget) remaining() time.Duration {
	return max(time.Until(b.deadline), 0)
}

// deadlineError reports the step exceeding its deadline, with the timeout in
// Rust's Duration Debug form.
func (b *preparationStepBudget) deadlineError() error {
	return preparationStepExceeded{step: b.step, timeout: b.timeout}
}

// preparationStepExceeded is the error of a step that ran out of time. It is
// context.DeadlineExceeded, as the error of a read that did is.
type preparationStepExceeded struct {
	step    string
	timeout time.Duration
}

func (e preparationStepExceeded) Error() string {
	return fmt.Sprintf("worker preparation step %s exceeded its %s deadline", e.step, preparationDurationDebug(e.timeout))
}

func (preparationStepExceeded) Is(target error) bool { return target == context.DeadlineExceeded }

// preparationDurationDebug formats a duration as Rust's `{:?}` does: "180s",
// "200ms", "1.5s", "20µs".
func preparationDurationDebug(duration time.Duration) string {
	nanos := uint64(max(duration, 0))
	format := func(integer, fractional, divisor uint64, suffix string) string {
		text := strconv.FormatUint(integer, 10)
		if fractional > 0 {
			digits := ""
			for fractional > 0 {
				digits += strconv.FormatUint(fractional/divisor, 10)
				fractional %= divisor
				divisor /= 10
			}
			text += "." + digits
		}
		return text + suffix
	}
	switch {
	case nanos >= 1_000_000_000:
		return format(nanos/1_000_000_000, nanos%1_000_000_000, 100_000_000, "s")
	case nanos >= 1_000_000:
		return format(nanos/1_000_000, nanos%1_000_000, 100_000, "ms")
	case nanos >= 1_000:
		return format(nanos/1_000, nanos%1_000, 100, "µs")
	default:
		return strconv.FormatUint(nanos, 10) + "ns"
	}
}

// acpPreparationSetup is what building the ACP setup consumes.
type acpPreparationSetup struct {
	dispatchWake       *dispatchWakeChannel
	sharedSubagents    *sharedSubagents
	root               string
	config             core.WorkerLaunchConfig
	sessionEnvironment map[string]string
	sessionDirectories resolvedSessionDirectories
	supervisorSpec     AcpSupervisorSpec
	// gitSetup is the launch's Git setup generation; building the setup
	// publishes it, or removes it when building fails first.
	gitSetup             *gitSetup
	relay                *RelayCell
	resumeSession        *string
	nativeSessionHistory NativeSessionHistory
	profileRegistration  bool
	// managedSubagent is read from the launch before preparation strips the
	// marker from the harness environment, so the ACP runtime knows the
	// session is a child.
	managedSubagent bool
	subagentRole    *core.SubagentMcpRole
	// runtime is Rust's tokio runtime Handle the bridge tasks are spawned on.
	runtime          *core.Runtime
	managedCacheRoot *string
}

// preparedAcpSetup is a built ACP setup, ready for its bridge to start.
type preparedAcpSetup struct {
	commandsTx          *commandChannel
	commandsRx          *async.MpscReceiver[CommandRequest]
	eventsTx            *RuntimeEventSender
	eventsRx            *runtimeEventReceiver
	userShells          *UserShellRegistry
	reviewer            *reviewCapture
	subagents           *SubagentEndpoint
	subagentSocketGuard *sharedSubagentsShutdownGuard
	utilMCPGuard        *utilMCPControllerGuard
	acpSpec             LaunchSpec
	shellCleanup        *sync.WaitGroup
	managedCacheRoot    *string
	harness             core.HarnessKind
}

func (s *preparedAcpSetup) releaseSockets() {
	if s.subagentSocketGuard != nil {
		s.subagentSocketGuard.Release()
	}
	s.utilMCPGuard.Shutdown()
}

// startedBridgeTasks holds a bridge's tasks while it starts. Close (Rust's
// Drop) stops whatever intoRunning has not taken.
type startedBridgeTasks struct {
	acpShutdown         context.CancelFunc
	acpExited           *cancellationToken
	acpTask             *core.JoinHandle[error]
	eventTask           *core.JoinHandle[coordinatorResult]
	eventAbort          context.CancelFunc
	harnessGC           context.CancelFunc
	commands            *commandChannel
	reviewer            *reviewCapture
	subagentSocketGuard *sharedSubagentsShutdownGuard
	utilMCPGuard        *utilMCPControllerGuard
	subagents           *SubagentEndpoint
	shellCleanup        *sync.WaitGroup
}

// intoRunning hands the started tasks to a runningHarness.
func (t *startedBridgeTasks) intoRunning() *runningHarness {
	if t.acpShutdown == nil || t.acpTask == nil {
		panic("ACP task was started")
	}
	if t.eventTask == nil {
		panic("relay coordinator was started")
	}
	if t.commands == nil {
		panic("ACP command sender was prepared")
	}
	if t.reviewer == nil {
		panic("reviewer was prepared")
	}
	if t.shellCleanup == nil {
		panic("shell tracker was prepared")
	}
	if t.acpExited == nil {
		panic("ACP task was started")
	}
	running := &runningHarness{
		acpShutdown: t.acpShutdown, acpExited: t.acpExited, acpTask: t.acpTask,
		eventTask: t.eventTask, eventAbort: t.eventAbort,
		harnessGC: t.harnessGC, commands: t.commands, reviewer: t.reviewer,
		subagentSocketGuard: t.subagentSocketGuard, utilMCPGuard: t.utilMCPGuard, subagents: t.subagents,
		shellCleanup: t.shellCleanup,
	}
	*t = startedBridgeTasks{}
	return running
}

// Close is the Drop of startedBridgeTasks: it stops every task not yet handed
// to a runningHarness.
func (t *startedBridgeTasks) Close() {
	if t.acpShutdown != nil {
		t.acpShutdown()
	}
	if t.eventAbort != nil {
		t.eventAbort()
	}
	if t.harnessGC != nil {
		t.harnessGC()
	}
	t.utilMCPGuard.Shutdown()
	t.acpTask, t.eventTask, t.eventAbort, t.harnessGC, t.utilMCPGuard = nil, nil, nil, nil, nil
}

// buildACPSetup writes the ACP supervisor spec and builds the launch the
// bridge starts from.
func buildACPSetup(setup acpPreparationSetup) (*preparedAcpSetup, error) {
	unpublished := setup.gitSetup
	defer func() {
		if unpublished != nil {
			unpublished.remove()
		}
	}()
	config := setup.config
	relay := setup.relay
	root := setup.root
	commands := newCommandChannel(acpCommandChannelCapacity)
	events, eventsRx := newRuntimeEventChannel(acpEventChannelCapacity)
	userShells := NewUserShellRegistry(config.Cwd, maps.Clone(setup.sessionEnvironment), events)
	bootConfig := config
	boot, err := RelayWriteResult(relay, func(guard *DurableRelay) (bootSessionConfig, error) {
		// Any committed reload has rolled forward into config by now.
		if err := guard.AdoptLaunch(&bootConfig); err != nil {
			return bootSessionConfig{}, err
		}
		return acceptedConfigForBoot(&bootConfig, guard, setup.resumeSession), nil
	})
	if err != nil {
		return nil, err
	}
	supervisorPath := filepath.Join(root, "acp-supervisor.json")
	if err := setup.supervisorSpec.writeSpec(supervisorPath); err != nil {
		return nil, err
	}
	unpublished = nil
	if err := publishGitSetup(root, setup.gitSetup); err != nil {
		return nil, err
	}
	workerExecutable, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("locate Hel worker executable: %w", err)
	}
	reviewer := &reviewCapture{
		SessionID:             config.SessionID,
		Cwd:                   config.Cwd,
		AdditionalDirectories: reviewerWorkspaceDirectories(&config),
		PrimaryRelay:          relay,
	}
	controller := newUtilMCPController(root, config.Cwd, relay, setup.dispatchWake)
	utilMCPGuard := &utilMCPControllerGuard{controller: controller}
	// The guard stops the shared owner unless the setup is handed on, as
	// Rust drops it with the setup.
	subagentGuard := &sharedSubagentsShutdownGuard{owner: setup.sharedSubagents}
	guardHandedOn := false
	defer func() {
		if !guardHandedOn {
			subagentGuard.Release()
			utilMCPGuard.Shutdown()
		}
	}()
	var subagents *SubagentEndpoint
	if setup.subagentRole != nil || config.GithubSubscribe {
		subagents, err = setup.sharedSubagents.ensureEndpoint(setup.runtime, root, relay, config.SubagentKind, config.HandbackTool, setup.subagentRole != nil, nil)
		if err != nil {
			return nil, err
		}
	} else if err := setup.sharedSubagents.closeSocket(root); err != nil {
		return nil, err
	}
	if err := controller.reconcile(config.Harness, setup.sessionEnvironment, config.GithubSubscribe, subagents); err != nil {
		return nil, err
	}

	var acpActivity core.AcpActivityClock
	var stepClock *core.StepClock
	var toolsInFlight *core.ToolsInFlight
	var turnContext *transcript.TurnContext
	var loginIdentity *ClaudeLoginIdentity
	var operatorAway *OperatorAway
	var accepted *Shared[core.AcceptedSessionConfig]
	relay.Read(func(guard *DurableRelay) {
		acpActivity = guard.AcpActivityClock()
		stepClock = guard.StepClock()
		toolsInFlight = guard.ToolsInFlight()
		turnContext = guard.TurnContext()
		loginIdentity = guard.loginIdentity
		operatorAway = guard.operatorAway
		accepted = guard.AcceptedConfig()
	})
	{
		shared, unlock := accepted.Lock()
		*shared = boot.AcceptedSessionConfig
		unlock()
	}
	shellCleanup := userShells.completionTracker()
	if request := config.GoalResumeRequest; request != nil {
		mutation := relay.mutationGate.tryEnter()
		if mutation == nil {
			return nil, errors.New("relay session is quiescing")
		}
		if err := func() error {
			defer mutation.release()
			return RelayWriteValue(relay, func(guard *DurableRelay) error {

				if answered := guard.OperationalState().Goal.AnsweredResume; answered != nil && *answered == *request {
					return nil
				}
				encoded, err := json.Marshal(map[string]any{
					"sessionUpdate": "session_info_update",
					"_meta":         map[string]any{"mjGoalResumePending": *request},
				})
				if err != nil {
					return err
				}
				var update acpschema.SessionUpdate
				if err := json.Unmarshal(encoded, &update); err != nil {
					return err
				}
				_, err = guard.RecordSessionUpdate(update)
				return err
			})
		}(); err != nil {
			return nil, err
		}
	}
	var goal core.GoalState
	relay.Read(func(guard *DurableRelay) {
		goal = guard.OperationalState().Goal
	})
	goalRecovery := NewShared(core.GoalRecoveryContext{
		State:   goal,
		Request: config.GoalResumeRequest,
		Journal: goalJournal(relay),
	})
	terminalOwner := weak.Make(relay)
	acpSpec := LaunchSpec{
		OperatorAway:  operatorAway,
		LoginIdentity: loginIdentity,
		GoalRecovery:  goalRecovery,
		Command:       workerExecutable,
		Args: []string{
			"--login-environment-ready",
			"worker",
			"acp-supervisor",
			"--spec",
			supervisorPath,
		},
		Environment:           setup.sessionEnvironment,
		BridgeSpecPath:        &supervisorPath,
		Cwd:                   config.Cwd,
		AdditionalDirectories: slices.Clone(setup.sessionDirectories.additional),
		ToolCacheDirectories:  slices.Clone(setup.sessionDirectories.toolCache),
		ExtraMCPServers:       launchExtraMcpServers(&config),
		SubagentPolicy:        launchSubagentPolicy(&config),
		ManagedSubagent:       setup.managedSubagent,
		TaskName:              launchTaskName(root),
		InstructionRole:       core.InstructionRoleFromLaunch(&config),
		UtilMCPSocket:         launchUtilMcpSocket(root, config.GithubSubscribe, setup.profileRegistration),
		SubagentMCPSocket:     launchSubagentMcpSocket(root, &config, setup.subagentRole, setup.profileRegistration),
		ProjectMemory:         config.ProjectMemory,
		ResumeSession:         setup.resumeSession,
		NativeSessionHistory:  setup.nativeSessionHistory,
		AcceptedConfig:        accepted,
		RestorePlan:           boot.restorePlan,
		InitialModel:          config.InitialModel,
		Harness:               config.Harness,
		ExecutionPolicy:       config.ExecutionPolicy,
		Discovery:             false,
		// The profile's approval choices the controller resolved into this
		// launch (Rust: WorkerLaunchConfig::approval_choices).
		ApprovalChoices: core.ApprovalChoices{
			ClaudePermissionMode: config.ClaudePermissionMode,
			MjolnirGuardian:      config.MjolnirGuardian,
		},
		ACPActivity:   acpActivity,
		StepClock:     stepClock,
		ToolsInFlight: toolsInFlight,
		TerminalOwner: &terminalOwner,
		OwnChildren:   RelayReadValue(relay, func(guard *DurableRelay) *ObserverChildren { return guard.ownChildren }),
		TurnContext:   turnContext,
	}
	guardHandedOn = true
	return &preparedAcpSetup{
		commandsTx:          commands,
		commandsRx:          commands.rx,
		eventsTx:            events,
		eventsRx:            eventsRx,
		userShells:          userShells,
		reviewer:            reviewer,
		subagents:           subagents,
		subagentSocketGuard: subagentGuard,
		utilMCPGuard:        utilMCPGuard,
		acpSpec:             acpSpec,
		shellCleanup:        shellCleanup,
		managedCacheRoot:    setup.managedCacheRoot,
		harness:             config.Harness,
	}, nil
}

// preparationHandoff is the one decision between a preparation handing its
// bridge off (publishStarted) and its supervisor abandoning it on
// cancellation. In Rust both happen in one task, so a cancelled preparation
// never starts a bridge; here the preparation runs on its own goroutine, and
// this owner keeps that true.
type preparationHandoff struct {
	mu        sync.Mutex
	started   bool
	abandoned bool
}

// start claims the handoff; false once the supervisor abandoned it.
func (h *preparationHandoff) start() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.abandoned {
		return false
	}
	h.started = true
	return true
}

// abandon gives the preparation up; false once it handed its bridge off.
func (h *preparationHandoff) abandon() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.started {
		return false
	}
	h.abandoned = true
	return true
}

type preparationHandoffKey struct{}

// activePreparationKey carries the gate of the preparation writer a
// preparation runs under (Rust: the ACTIVE_PREPARATION task-local).
type activePreparationKey struct{}

// preparationThreads counts a preparation's running work (Rust: a
// TaskTracker): idle is closed whenever nothing runs. It is the
// core.BlockingWorkTracker preparationWriterTrack installs, so every
// core.SpawnBlockingIn under the preparation's context is counted.
type preparationThreads struct {
	mu      sync.Mutex
	running int
	idle    chan struct{}
}

func newPreparationThreads() *preparationThreads {
	idle := make(chan struct{})
	close(idle)
	return &preparationThreads{idle: idle}
}

// Add counts delta more (or, negative, fewer) running pieces of work.
func (p *preparationThreads) Add(delta int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	before := p.running
	p.running += delta
	if p.running < 0 {
		panic("preparation thread count went negative")
	}
	switch {
	case before == 0 && p.running > 0:
		p.idle = make(chan struct{})
	case before > 0 && p.running == 0:
		close(p.idle)
	}
}

// Done counts one piece of work as finished.
func (p *preparationThreads) Done() { p.Add(-1) }

// idleNow is closed once nothing counted runs.
func (p *preparationThreads) idleNow() <-chan struct{} {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.idle
}

// publishStarted hands relay-local lifecycle work from the request handler
// to the coordinator about to start, or refuses because a Close sealed the
// relay first. Returns the dispatch wakes the coordinator will own.
//
// The relay lock is the one decision point between this and a Close the
// request handler accepts during preparation (see serveClientWithMemory).
// Started is published inside it, and only while preparation is not
// cancelled and the relay is not sealed. A handler that saw Preparing
// therefore completed the Close and cancelled a preparation that never
// starts a bridge, and one that sees Started leaves the Close to the
// coordinator.
//
// A seal found here cancels the preparation itself, under the same lock: the
// handler that accepted the Close may not have cancelled it yet, and a worker
// that booted with a closing relay has no handler to do it. The cancelled
// token (ctx, cancelled through cancel) is then the one fact that makes this
// refusal a cancellation rather than a startup failure. On refusal the wakes
// stay with the preparation for the sealed relay.
func publishStarted(ctx context.Context, cancel context.CancelFunc, relay *RelayCell, status *async.WatchCell[preparationSnapshot], dispatchWakes **dispatchWakeChannel, services preparedConnectionServices) (*dispatchWakeChannel, error) {
	return RelayWriteResult(relay, func(guard *DurableRelay) (*dispatchWakeChannel, error) {

		if guard.SealedByClose() || guard.isQuiesced() {
			cancel()
		}
		if ctx.Err() != nil {
			return nil, errors.New("preparation cancelled before the bridge started")
		}
		if handoff, ok := ctx.Value(preparationHandoffKey{}).(*preparationHandoff); ok && !handoff.start() {
			return nil, errors.New("preparation cancelled before the bridge started")
		}
		wakes := *dispatchWakes
		if wakes == nil {
			return nil, errors.New("preparation lost ownership of relay dispatch wake channel")
		}
		*dispatchWakes = nil
		status.SendReplace(preparationSnapshot{
			state:    core.HarnessPreparationStarted{},
			services: &services,
		})
		return wakes, nil
	})
}

// startBridge starts the bridge and its coordinator once publishStarted
// accepts the handoff. Started is published before any bridge process
// exists, and nothing after the publication can fail, so a Started worker
// always has a coordinator. ctx and cancel are the preparation's
// cancellation token.
func startBridge(ctx context.Context, cancel context.CancelFunc, setup *preparedAcpSetup, antigravityRefresh *antigravityRefreshChannel, relay *RelayCell, dispatchWakes **dispatchWakeChannel, monitors *taskMonitors, capture *WorkObserver, runtime *core.Runtime, status *async.WatchCell[preparationSnapshot]) (*startedBridgeTasks, error) {
	quiesce := newQuiesceQueue()
	var stopMonitor func(context.Context, string) error
	if setup.utilMCPGuard != nil {
		stopMonitor = setup.utilMCPGuard.controller.stopMonitor
	}
	wakes, err := publishStarted(ctx, cancel, relay, status, dispatchWakes, preparedConnectionServices{
		commands:    setup.commandsTx,
		reviewer:    setup.reviewer,
		subagents:   setup.subagents,
		quiesce:     quiesce,
		stopMonitor: stopMonitor,
	})
	if err != nil {
		return nil, err
	}
	if setup.utilMCPGuard != nil && monitors != nil {
		monitors.utilMCP = setup.utilMCPGuard.controller
	}
	// The bridge and its coordinator outlive the preparation that started
	// them, so neither runs under the preparation's token.
	acpContext, acpShutdown := context.WithCancel(context.Background())
	acpExited := newCancellationToken()
	started := &startedBridgeTasks{
		acpShutdown:         acpShutdown,
		acpExited:           acpExited,
		commands:            setup.commandsTx,
		reviewer:            setup.reviewer,
		subagentSocketGuard: setup.subagentSocketGuard,
		utilMCPGuard:        setup.utilMCPGuard,
		subagents:           setup.subagents,
		shellCleanup:        setup.shellCleanup,
	}
	if setup.managedCacheRoot != nil {
		gcContext, stopGC := context.WithCancel(context.Background())
		harnessinstall.SpawnGCOn(gcContext, *setup.managedCacheRoot, setup.harness)
		started.harnessGC = stopGC
	}
	commands := setup.commandsTx
	started.acpTask = core.Spawn(func() error {
		// The runtime owns the receiving side: once it stops, a sender sees
		// the closed channel, as when Rust drops the receiver.
		defer commands.rx.Drop()
		return runWithGuardian(acpContext, setup.acpSpec, setup.commandsRx, setup.eventsTx, relay.guardian)
	})
	started.eventTask, started.eventAbort = spawnEventCoordinator(setup, relay, wakes, monitors, capture, antigravityRefresh, quiesce, acpExited)
	return started, nil
}

// spawnEventCoordinator starts the relay coordinator on setup's runtime
// events, outside any preparation's token, and returns its task and abort.
func spawnEventCoordinator(setup *preparedAcpSetup, relay *RelayCell, wakes *dispatchWakeChannel, monitors *taskMonitors, capture *WorkObserver, antigravityRefresh *antigravityRefreshChannel, quiesce *quiesceQueue, acpExited *cancellationToken) (*core.JoinHandle[coordinatorResult], context.CancelFunc) {
	eventContext, eventAbort := context.WithCancel(context.Background())
	events := setup.eventsRx
	task := core.Spawn(func() coordinatorResult {
		// The coordinator owns the receiving side: once it stops, a sender's
		// reservation fails and nothing it would report gets recorded, as
		// when Rust drops the receiver with the coordinator.
		defer events.closeReceiver()
		defer quiesce.closeReceiver()
		accepted, err := runRelayCoordinatorWithShells(eventContext, relay, events, wakes, setup.commandsTx,
			setup.userShells, monitors, capture, newHarnessStartup(), antigravityRefresh, setup.subagents, quiesce, acpExited)
		return coordinatorResult{accepted: accepted, err: err}
	})
	return task, eventAbort
}

// cancelPreparationOnDrop cancels a preparation when closed (Rust's Drop).
type cancelPreparationOnDrop context.CancelFunc

func (c cancelPreparationOnDrop) Close() { c() }

// preparationStep publishes a new preparation step and records its startup
// breadcrumb within the step's budget. ctx is the preparation's cancellation
// token. Without a status (an in-place restart of a running worker) it only
// returns the step's budget.
func preparationStep(ctx context.Context, root string, status *async.WatchCell[preparationSnapshot], step string, timeout time.Duration) (preparationStepBudget, error) {
	budget := newPreparationStepBudget(ctx, step, timeout)
	if status == nil {
		return budget, nil
	}
	snapshot := status.Borrow()
	snapshot.state = core.HarnessPreparationPreparing{Step: step, SinceMs: budget.startedAt.UnixMilli()}
	snapshot.stepDeadline = budget.deadline
	status.SendReplace(snapshot)
	_, err := boundedBlockingPreparationStep(ctx, &budget, func(stepCtx context.Context) (struct{}, error) {
		if stepCtx.Err() != nil {
			return struct{}{}, errors.New("preparation cancelled before startup breadcrumb")
		}
		RecordStartupStep(root, step)
		return struct{}{}, nil
	})
	if err != nil {
		return preparationStepBudget{}, err
	}
	return budget, nil
}

// preparationError is why operation is unavailable while the harness
// prepares; false when it is available.
func preparationError(snapshot *preparationSnapshot, operation string) (string, bool) {
	// Standalone/reviewer socket handlers have no primary preparation
	// supervisor (nil); their explicit services are already available. This
	// worker never reports Failed: a harness that cannot start ends the
	// worker instead.
	preparing, ok := snapshot.state.(core.HarnessPreparationPreparing)
	if !ok {
		return "", false
	}
	return fmt.Sprintf("harness is preparing at %s; %s is not available yet", preparing.Step, operation), true
}

// removeDirAll is std::fs::remove_dir_all, except that a path that is not
// there is no error: a directory goes with everything under it, a symbolic
// link goes without its target, and anything else (a regular file) is
// refused with "not a directory" and left alone. os.RemoveAll would remove
// that file.
func removeDirAll(path string) error {
	if err := removeDirAllStrict(path); !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// removeDirAllStrict is std::fs::remove_dir_all: removeDirAll, and a path
// that is not there is an error.
func removeDirAllStrict(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	switch {
	case info.Mode()&fs.ModeSymlink != 0:
		return os.Remove(path)
	case info.IsDir():
		return os.RemoveAll(path)
	}
	return &fs.PathError{Op: "remove", Path: path, Err: syscall.ENOTDIR}
}

// clearSyncStaging discards the private staging a crashed worker left.
func clearSyncStaging(root string) error {
	if err := removeDirAll(filepath.Join(root, "sync-staging")); err != nil {
		return fmt.Errorf("clear stale live-sync staging: %w", err)
	}
	return nil
}

// waitForChange holds a WaitForChange until the relay's latest event or
// operational state, or this connection's sub-agent queue, differs from what
// the controller names, or until core.RelayChangeWaitBound passes. The state
// is built as an attach builds it, preparation included, so its digest is
// the one the controller holds.
func waitForChange(ctx context.Context, relay *RelayCell, preparation *async.WatchCell[preparationSnapshot], subagents *SubagentEndpoint, feed *subagentFeed, guardianGeneration *uint64, gitRefGeneration *uint64, supportsGitRefs bool, afterOrdinal uint64, stateDigest *string) (core.RelayResponseBody, error) {
	releases := relay.Releases()
	guardian := relay.guardian.Changes()
	gitRefs := relay.gitRefChanges
	jev := core.RateLimitChanges()
	var generations *async.WatchCell[uint64]
	if subagents != nil {
		generations = subagents.generations()
	}
	deadline := time.NewTimer(core.RelayChangeWaitBound)
	defer deadline.Stop()
	for {
		// Mark each signal seen before looking, so a change while looking
		// still wakes the wait below. Looking only observes the relay, which
		// is not counted as a change.
		releases.BorrowAndUpdate()
		var generationsChanged, preparationChanged <-chan struct{}
		var prepSnapshot *preparationSnapshot
		if preparation != nil {
			// A finished preparation keeps its last value, which an attach
			// still reads.
			preparationChanged = preparation.Changed()
			snapshot := preparation.Borrow()
			prepSnapshot = &snapshot
		}
		// A sub-agent socket an in-place reload started after this wait
		// began is published through the preparation; follow its queue
		// from then on.
		if subagents == nil && prepSnapshot != nil && prepSnapshot.services != nil && prepSnapshot.services.subagents != nil {
			subagents = prepSnapshot.services.subagents
			generations = subagents.generations()
		}
		if generations != nil {
			generationsChanged = generations.Changed()
		}
		// The rate limit is process-wide, so this wait subscribes with a
		// channel of its own; stopJev withdraws it on every way out of this
		// pass.
		jevChanged, stopJev := jev.Subscribe()
		guardianChanged := guardian.Changed()
		// Only a controller that negotiated protocol 104 is told of ref
		// changes; the others never wake for them.
		var gitRefsChanged <-chan struct{}
		if supportsGitRefs {
			gitRefsChanged = gitRefs.Changed()
		}
		var harnessPreparation core.HarnessPreparation
		if prepSnapshot != nil {
			harnessPreparation = prepSnapshot.state
		}
		var state core.RelayOperationalState
		relay.Read(func(observer *DurableRelay) {
			state = observer.OperationalState()
		})
		state.HarnessPreparation = harnessPreparation
		latestOrdinal := state.LatestOrdinal
		digest, err := core.RelayStateDigest(&state)
		if err != nil {
			stopJev()
			return nil, err
		}
		subagentQueueChanged := subagents != nil && feed.HasUnpolled(subagents)
		generation := guardian.Borrow()
		guardianQueueChanged := generation != *guardianGeneration
		*guardianGeneration = generation
		gitGeneration := gitRefs.Borrow()
		gitRefsChangedNow := supportsGitRefs && gitGeneration != *gitRefGeneration
		*gitRefGeneration = gitGeneration
		changed := gitRefsChangedNow ||
			guardianQueueChanged ||
			latestOrdinal != afterOrdinal ||
			stateDigest == nil || *stateDigest != digest ||
			subagentQueueChanged
		observed := core.RelayResponseBodyOk{Payload: core.RelayResponsePayloadChangeObserved{
			LatestOrdinal:        latestOrdinal,
			StateDigest:          digest,
			SubagentQueueChanged: subagentQueueChanged,
			GuardianQueueChanged: guardianQueueChanged,
			GitRefsChanged:       gitRefsChangedNow,
		}}
		if changed {
			stopJev()
			return observed, nil
		}
		waitCtx, stopWait := context.WithCancel(ctx)
		released := make(chan error, 1)
		go func() { released <- releases.Changed(waitCtx) }()
		timedOut := false
		select {
		case err := <-released:
			stopWait()
			stopJev()
			// Only ctx ending stops the watch early: end as its own case does.
			if err != nil {
				return nil, err
			}
			continue
		case <-generationsChanged:
		case <-preparationChanged:
		case <-jevChanged:
		case <-guardianChanged:
		case <-gitRefsChanged:
		case <-deadline.C:
			timedOut = true
		case <-ctx.Done():
			stopWait()
			stopJev()
			<-released //nolint:errcheck // waits for the watcher to end; ctx is done, so its result is moot
			return nil, ctx.Err()
		}
		// The release watcher reads the receiver's mark; it ends before the
		// next look marks it again.
		stopWait()
		stopJev()
		<-released //nolint:errcheck // waits for the watcher to end; the next look sees any release it caught
		if timedOut {
			return observed, nil
		}
	}
}

// overlayPreparationState puts the preparation into a status reply. Attach
// replies carry the preparation already; see handleRequest.
func overlayPreparationState(response *core.RelayResponseEnvelope, snapshot *preparationSnapshot) {
	ok, isOk := response.Body.(core.RelayResponseBodyOk)
	if !isOk {
		return
	}
	status, isStatus := ok.Payload.(core.RelayResponsePayloadStatus)
	if !isStatus {
		return
	}
	status.State.HarnessPreparation = snapshot.state
	response.Body = core.RelayResponseBodyOk{Payload: status}
}

func unavailableRequest(envelope core.RelayRequestEnvelope, message string) core.RelayResponseEnvelope {
	return core.RelayResponseEnvelope{
		RequestID:       envelope.RequestID,
		ProtocolVersion: envelope.ProtocolVersion,
		Body:            compactionError(core.RelayErrorCodeInvalidState, message),
	}
}

// projectMemoryEndpoint is a connection's project memory and history
// service.
type projectMemoryEndpoint struct {
	// config is shared by every copy of the endpoint (Rust's
	// Arc<RwLock<..>>); a live reload publishes the next one while it holds
	// io.
	config *projectMemoryConfig
	// io serializes project memory I/O and live reload: Rust's one-permit
	// semaphore.
	io *projectMemoryPermit
	// ioRequested, reloadIoRequested, ioDisconnected and ioBlock are test
	// instrumentation (Rust: cfg(test) fields). The notifications hold one
	// pending signal each, as tokio's Notify::notify_one does.
	ioRequested       chan struct{}
	reloadIoRequested chan struct{}
	ioDisconnected    chan struct{}
	ioBlock           *projectMemoryIoBlock
	history           *historyEndpoint
	cwd               string
}

// projectMemoryIoBlock holds a project memory operation in tests (Rust:
// cfg(test)).
type projectMemoryIoBlock struct {
	// started holds one pending signal once the blocked operation starts.
	started chan struct{}
	// release lets the blocked operation go on, or fail with the error sent.
	release           <-chan error
	panicAfterRelease bool
}

// projectMemoryPermit is tokio's Semaphore with one permit: waiters are
// admitted in the order they queued, and a waiter whose context ends leaves
// the queue. Go channels admit blocked senders in order too, but a test
// cannot tell when a sender is in line; acquire reports that through queued.
type projectMemoryPermit struct {
	mu      sync.Mutex
	held    bool
	waiters []chan struct{}
}

// acquire waits for the permit. queued, when not nil, runs once the caller
// holds the permit or has its place in line (test instrumentation).
func (p *projectMemoryPermit) acquire(ctx context.Context, queued func()) error {
	p.mu.Lock()
	if !p.held {
		p.held = true
		p.mu.Unlock()
		if queued != nil {
			queued()
		}
		return nil
	}
	turn := make(chan struct{})
	p.waiters = append(p.waiters, turn)
	p.mu.Unlock()
	if queued != nil {
		queued()
	}
	select {
	case <-turn:
		return nil
	case <-ctx.Done():
	}
	p.mu.Lock()
	if index := slices.Index(p.waiters, turn); index >= 0 {
		p.waiters = slices.Delete(p.waiters, index, index+1)
		p.mu.Unlock()
		return ctx.Err()
	}
	p.mu.Unlock()
	// The permit was handed over as the context ended; pass it on.
	p.release()
	return ctx.Err()
}

// release returns the permit to the first waiter in line, or frees it.
func (p *projectMemoryPermit) release() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.waiters) > 0 {
		turn := p.waiters[0]
		p.waiters = p.waiters[1:]
		close(turn)
		return
	}
	p.held = false
}

// projectMemoryConfig is the endpoint's current project memory
// configuration; nil when the session has none.
type projectMemoryConfig struct {
	mu    sync.RWMutex
	value *core.ProjectMemoryLaunchConfig
}

func (c *projectMemoryConfig) get() *core.ProjectMemoryLaunchConfig {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.value
}

func (c *projectMemoryConfig) set(value *core.ProjectMemoryLaunchConfig) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.value = value
}

func newProjectMemoryEndpoint(config *core.ProjectMemoryLaunchConfig) projectMemoryEndpoint {
	return projectMemoryEndpoint{
		config:            &projectMemoryConfig{value: config},
		io:                &projectMemoryPermit{},
		ioRequested:       make(chan struct{}, 1),
		reloadIoRequested: make(chan struct{}, 1),
		ioDisconnected:    make(chan struct{}, 1),
		history:           defaultHistoryEndpoint(),
	}
}

func defaultProjectMemoryEndpoint() projectMemoryEndpoint {
	return newProjectMemoryEndpoint(nil)
}

func removeControlSocket(path, phase string) error {
	core.LogSocketOperation(path, phase+": before unlink", nil)
	err := os.Remove(path)
	core.LogSocketOperation(path, phase+": unlink", err)
	return err
}

// publishControlSocket binds `control.sock`, restricts it to the owner, and
// records the `bind-socket` and `serving` startup steps. The caller must
// accept on the listener promptly: the daemon reads the socket's existence
// as "this worker answers".
func publishControlSocket(root, socket string) (*core.LocalListener, *core.SocketGuard, error) {
	RecordStartupStep(root, "bind-socket")
	core.LogSocketOperation(socket, "before bind", nil)
	listener, guard, err := core.BindOwnedLocalListener(socket)
	core.LogSocketOperation(socket, "bind", err)
	if err != nil {
		return nil, nil, fmt.Errorf("bind worker socket %s: %w", socket, err)
	}
	RecordStartupStep(root, "serving")
	return listener, guard, nil
}

// writeWorkerPidfile records this daemon's PID where session teardown can
// find it. Teardown must stop the daemon before deleting the worker root;
// without this file it can only guess from process command lines.
func writeWorkerPidfile(root string, pid uint32) error {
	path := filepath.Join(root, core.WorkerPIDFile)
	if err := os.WriteFile(path, []byte(fmt.Sprintf("%d\n", pid)), 0o666); err != nil {
		return fmt.Errorf("write worker pidfile %s: %w", path, err)
	}
	return nil
}

// flushRelayForShutdown journals what the relay holds in memory before a
// clean exit or a suspend: buffered streamed text and the acknowledgement.
func flushRelayForShutdown(relay *RelayCell) error {
	return RelayWriteValue(relay, func(guard *DurableRelay) error {
		return guard.flushForCleanShutdown()
	})
}

// finishAcceptedSuspendOf stops the worker for request (Rust:
// finish_accepted_suspend): the client task ends, the relay is flushed, and
// the suspend receipt is written. abortClients and clientDone are the client
// task's cancellation and completion. sessionTree is the worker's processes
// as recorded before the harness was ended; nil when nothing was recorded.
func finishAcceptedSuspendOf(relay *RelayCell, abortClients context.CancelFunc, clientDone <-chan struct{}, root, sessionID string, request core.SuspendRequest, sessionTree *stopTree) error {
	// A quiescence accepted over the relay owns the request: the worker
	// stops for it, whichever signal woke the daemon.
	if accepted := relay.quiesceShutdown.closeAndWait(context.Background()); accepted != nil {
		request = *accepted
	}
	stopWatch := relay.suspendProgress.watchWriters(func(context.Context) (core.SuspendProgress, error) {
		return core.SuspendProgress{Operation: request.Operation}, nil
	})
	abortClients()
	<-clientDone
	// A failed flush does not stop the suspend: the receipt carries it,
	// so the controller learns the relay state may not be durable.
	var flushError *string
	if err := flushRelayForShutdown(relay); err != nil {
		message := "flush relay state before suspend: " + err.Error()
		flushError = &message
	}
	relay.joinSuspendWriters()
	stopWatch()
	return finishSuspend(context.Background(), root, sessionID, request, flushError, relay.suspendProgress, sessionTree)
}

func (relay *RelayCell) joinSuspendWriters() {
	// The receipt tells the controller the checkout is quiet, so the
	// preparation writers (already stopped on every path here) are
	// joined before it is written. This order is a deliberate
	// difference from Rust, which writes the receipt first and joins
	// its blocking threads only when the runtime drops afterwards, so
	// there a cancelled writer may still be writing the checkout when
	// the receipt claims it is quiet. Joining first makes that claim
	// true. The session terminal's shells write there too.
	<-relay.preparationWriter.close()
	if relay.terminals != nil {
		relay.terminals.Close()
	}
	relay.monitorReapers.Wait()
}

// finishSignalShutdownOf ends the daemon for an interrupt or terminate (Rust:
// finish_signal_shutdown): it stops for a quiescence that was accepted, and
// otherwise flushes the relay and returns. stopPreparation is nil when no
// preparation runs; the session's processes are recorded just before it
// runs, unless sessionTree already holds a record.
func finishSignalShutdownOf(relay *RelayCell, abortClients context.CancelFunc, clientDone <-chan struct{}, root, sessionID string, stopPreparation func(), sessionTree *stopTree) error {
	accepted := relay.quiesceShutdown.closeAndWait(context.Background())
	if stopPreparation != nil {
		if sessionTree == nil {
			sessionTree = recordSessionTree()
		}
		stopPreparation()
	}
	if accepted != nil {
		return finishAcceptedSuspendOf(relay, abortClients, clientDone, root, sessionID, *accepted, sessionTree)
	}
	abortClients()
	<-clientDone
	return flushRelayForShutdown(relay)
}

// waitForSuspendBeforeHarness waits for a stop request before the harness is
// running: a suspend signal, or a quiescence accepted over the relay. It
// returns once every reply that was admitted before has been delivered.
func waitForSuspendBeforeHarness(ctx context.Context, signal *SuspendSignal, shutdown *quiesceShutdown) (core.SuspendRequest, error) {
	waitContext, stop := context.WithCancel(ctx)
	// Rust's select! drops the branch that lost at once. Each branch is a
	// goroutine here, and the caller goes on to wait on the same signal, so
	// the losers are stopped and joined first: left running, one would poll
	// the signal's state beside the next waiter and could take its wakeup.
	var waiters sync.WaitGroup
	defer func() {
		stop()
		waiters.Wait()
	}()
	type signalResult struct {
		request core.SuspendRequest
		err     error
	}
	signalled := make(chan signalResult, 1)
	accepted := make(chan core.SuspendRequest, 1)
	waiters.Add(2)
	go func() {
		defer waiters.Done()
		request, err := waitForSuspend(waitContext, signal)
		signalled <- signalResult{request, err}
	}()
	go func() {
		defer waiters.Done()
		request := shutdown.waitForAccepted(waitContext)
		if waitContext.Err() == nil {
			accepted <- request
		}
	}()
	var request core.SuspendRequest
	select {
	case result := <-signalled:
		if result.err != nil {
			return core.SuspendRequest{}, result.err
		}
		request = result.request
	case request = <-accepted:
	case <-ctx.Done():
		return core.SuspendRequest{}, ctx.Err()
	}
	shutdown.waitUntilRepliesDelivered(ctx)
	return request, nil
}

// waitForExternalSuspend waits for a suspend signal while the harness runs.
// A request the relay accepted itself is stopped for by the coordinator's own
// path, so it never completes here.
func waitForExternalSuspend(ctx context.Context, signal *SuspendSignal, shutdown *quiesceShutdown) (core.SuspendRequest, error) {
	request, err := waitForSuspend(ctx, signal)
	if err != nil {
		return core.SuspendRequest{}, err
	}
	shutdown.waitUntilRepliesDelivered(ctx)
	if shutdown.ownsRequest(request) {
		<-ctx.Done()
		return core.SuspendRequest{}, ctx.Err()
	}
	return request, nil
}

// RunDaemon acquires the worker root and runs the worker daemon in it.
func RunDaemon(ctx context.Context, root string, config core.WorkerLaunchConfig) error {
	owner, err := WorkerRootOwnerAcquire(root)
	if err != nil {
		return err
	}
	defer owner.Release()
	return RunDaemonOwned(ctx, owner, config)
}

// acceptStopped turns the accept task's end into the daemon's error.
func acceptStopped(result error, joinErr error) error {
	if joinErr != nil {
		return fmt.Errorf("worker proxy accept task stopped: %w", joinErr)
	}
	if result != nil {
		return result
	}
	return errors.New("worker proxy accept task stopped")
}

// RunDaemonOwned runs the worker daemon in a root it owns.
func RunDaemonOwned(ctx context.Context, owner *WorkerRootOwner, config core.WorkerLaunchConfig) error {
	// Clients watch their connection for the worker's death and then read its
	// exit record, so the record is written before they are disconnected. The
	// body disconnects its clients on every return, after recording its error;
	// this records the errors of returns before the body has any client.
	err := runDaemonBody(ctx, owner, config)
	if err != nil {
		owner.RecordExitError(err)
	}
	return err
}

func initializeChildQuotaRecovery(relay *DurableRelay, config *core.WorkerLaunchConfig) {
	relay.recoversChildQuota = config.SubagentKind != nil && config.SubagentKind.RecoversQuota() &&
		!relay.jevDisabled
}

// The retry notice shows the OS cause without the private path. Keep
// the original error for native disk-full classification.
type workingDirectoryReadError struct{ cause error }

func (e workingDirectoryReadError) Error() string {
	var pathErr *fs.PathError
	if errors.As(e.cause, &pathErr) {
		return fmt.Sprintf("worker working directory is unavailable: %s", pathErr.Err)
	}
	return "worker working directory is unavailable"
}
func (e workingDirectoryReadError) Unwrap() error { return e.cause }

// checkWorkingDirectory fails a worker start whose working directory cannot be
// used, and records why. It gives the directory's file system until timeout to
// answer. The check only reads, so one that is still waiting is left behind and
// does not hold up the worker's exit.
func checkWorkingDirectory(ctx context.Context, root, cwd string, timeout time.Duration, stat func(string) (os.FileInfo, error)) error {
	const step = "working-directory"
	RecordStartupStep(root, step)
	statCtx, stop := context.WithTimeout(ctx, timeout)
	defer stop()
	info, err := fileReadOffRuntime(statCtx, step, func() (os.FileInfo, error) { return stat(cwd) })
	if ctx.Err() != nil {
		return fmt.Errorf("worker stopped while checking its working directory: %w", ctx.Err())
	}
	// Only a directory that is gone or is not a directory is permanent.
	// Other errors, such as ESTALE or EIO from a network filesystem, or no
	// answer at all, can clear up. They exit with an ordinary error and no
	// startup-failure marker, because every reader of that marker (unpark and
	// recovery) takes it to mean that starting again would only repeat the
	// failure.
	var problem string
	permanent := false
	switch {
	case err == nil && info.IsDir():
		return nil
	case err == nil:
		problem, permanent = "path is not a directory", true
	case errors.Is(err, context.DeadlineExceeded):
		problem = fmt.Sprintf("its file system did not respond within %s", preparationDurationDebug(timeout))
	default:
		problem = core.IOErrorDisplay(err)
		permanent = errors.Is(err, fs.ErrNotExist) || core.IsPathNotDirectory(err)
	}
	message := fmt.Sprintf("worker working directory %s is unavailable: %s", cwd, problem)
	RecordStartupFailure(root, step, message)
	if !permanent {
		if errors.Is(err, context.DeadlineExceeded) {
			return fmt.Errorf("worker working directory is unavailable: %s", problem)
		}
		return workingDirectoryReadError{cause: err}
	}
	// The daemon uses the marker for recovery and the message for the trace.
	kind := core.WorkerHarnessStartupFailureKindWorkingDirectoryUnavailable
	return core.WorkerHarnessStartupFailure{Message: message, Kind: &kind, NoSpace: new(false)}
}

func clearUnusedClaudeLogin(root string, launch *core.WorkerLaunchConfig) error {
	target := core.ThisMachineOS()
	if launch.Harness != core.HarnessKindClaude || launch.HarnessHome == "" || launch.LaunchCredentials(target) == core.LaunchNativeLogin {
		return nil
	}
	if core.HasParentDirForSSH(target, launch.HarnessHome) {
		return nil
	}
	home, err := filepath.Abs(launch.HarnessHome)
	if err != nil {
		return err
	}
	anchor, expected := filepath.Dir(home), root
	parts := []string{filepath.Base(home)}
	if parts[0] != "profile" {
		workers, id := filepath.Dir(root), filepath.Base(root)
		if filepath.Base(workers) != "workers" || core.ValidateSessionID(id) != nil || filepath.Base(anchor) != "profiles" || parts[0] != id {
			return nil
		}
		anchor, expected = filepath.Dir(anchor), filepath.Dir(workers)
		parts = []string{"profiles", id}
	}
	err = removeStagedLogin(expected, anchor, parts, launch.Harness.CredentialFileName())
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// Ancestor links are allowed when both paths name the same directory.
// Below it, keep removal bound to the directories we checked, even if a
// profile is replaced with a link to the user's personal home.
func removeStagedLogin(expected, anchor string, parts []string, filename string) error {
	parent, err := os.OpenRoot(expected)
	if err != nil {
		return err
	}
	defer parent.Close() //nolint:errcheck // read-only directory handle
	actual, err := os.OpenRoot(anchor)
	if err != nil {
		return err
	}
	defer actual.Close() //nolint:errcheck // read-only directory handle
	want, err := parent.Stat(".")
	if err != nil {
		return err
	}
	got, err := actual.Stat(".")
	if err != nil {
		return err
	}
	if !os.SameFile(want, got) {
		return nil
	}
	for _, part := range parts {
		info, err := parent.Lstat(part)
		if err != nil {
			return err
		}
		if !info.IsDir() || core.ModeIsLink(info.Mode()) {
			return nil
		}
		parent, err = core.OpenCheckedDirectory(parent, part, info)
		if err != nil {
			return err
		}
		defer parent.Close() //nolint:errcheck // read-only directory handle
	}
	return parent.Remove(filename)
}

func runDaemonBody(ctx context.Context, owner *WorkerRootOwner, config core.WorkerLaunchConfig) (runErr error) {
	root := owner.Root()
	// The daemon owns its launch config, as Rust's takes it by value; the
	// caller's maps stay untouched.
	config.TargetEnvironment = maps.Clone(config.TargetEnvironment)
	removeEnvKey(config.TargetEnvironment, core.SessionNitroMbxEnv)
	if key, ok := core.LookupEnvironment(config.TargetEnvironment, core.FastinoKeyEnvironment); ok {
		removeEnvKey(config.TargetEnvironment, core.FastinoKeyEnvironment)
		if !fastinoKey.Set(key) {
			return errors.New("the worker's Fastino key was already initialized")
		}
	}
	if encoded, ok := core.LookupEnvironment(config.TargetEnvironment, core.JevProviderEnvironment); ok {
		removeEnvKey(config.TargetEnvironment, core.JevProviderEnvironment)
		var provider core.JevProviderLaunch
		if err := json.Unmarshal([]byte(encoded), &provider); err != nil {
			return fmt.Errorf("decode the worker's Jev provider: %w", err)
		}
		if !jevProvider.Set(provider) {
			return errors.New("the worker's Jev provider was already initialized")
		}
	}
	startupDirectory, err := os.Getwd()
	if err != nil {
		return err
	}
	root = resolveRelativeWorkerRoot(root, startupDirectory)
	checkpointOnly := config.RunMode == core.WorkerRunModeCheckpointOnly
	if !checkpointOnly {
		// Check the configured home before environment initialization cleans its path.
		if err := clearUnusedClaudeLogin(root, &config); err != nil {
			return fmt.Errorf("clear unused Claude login: %w", err)
		}
	}
	initializeLaunchEnvironment(&config, startupDirectory)
	RecordStartupStep(root, "policy")
	if !checkpointOnly {
		if err := enforceExecutionPolicy(&config); err != nil {
			return err
		}
	}
	// Resolve this before the launch config's environment is consumed by the
	// ACP supervisor specification below.
	endpoint, endpointErr := credentialEndpoint(&config)
	credentials := credentialEndpointResult{endpoint: endpoint, err: endpointErr}
	if err := core.CreateOwnerOnlyDirectory(root); err != nil {
		return fmt.Errorf("create worker root %s: %w", root, err)
	}
	socket := filepath.Join(root, "control.sock")
	// Refuse a second daemon before touching durable state: opening the
	// relay recovers the journal in place, so getting that far would corrupt
	// the files a live worker is still writing.
	_, statErr := os.Stat(socket)
	exists := statErr == nil
	if exists {
		core.LogSocketOperation(socket, "startup: exists", nil)
		connection, connectErr := core.ConnectLocalStream(socket)
		core.LogSocketOperation(socket, "startup: connect", connectErr)
		if connectErr == nil {
			_ = connection.Close()
			return fmt.Errorf("a worker is already running at %s", socket)
		}
	} else {
		core.LogSocketOperation(socket, "startup: absent", nil)
	}
	// A crashed worker cannot have a live sync reader. Discard its private
	// staging only after excluding another worker that owns this root.
	if err := clearSyncStaging(root); err != nil {
		return err
	}
	clearReviewerHomes(root)
	// A dead daemon can leave its socket inode behind. Remove it before
	// journal recovery so controller liveness can distinguish a worker that
	// is still starting from one that has published its endpoint.
	if _, err := os.Stat(socket); err == nil {
		if err := removeControlSocket(socket, "startup"); err != nil {
			return fmt.Errorf("remove stale socket %s: %w", socket, err)
		}
	}
	// Check the target directory before serving any relay requests.
	// Otherwise a child process can fail to spawn with ENOENT for its cwd,
	// and a caller that already attached can see only the ensuing relay
	// disconnect.
	if !checkpointOnly {
		if err := checkWorkingDirectory(ctx, root, config.Cwd, localPreparationStepTimeout, os.Stat); err != nil {
			return err
		}
	}
	_, relayStateErr := os.Stat(filepath.Join(root, core.RelayStateFile))
	_, relayDBErr := os.Stat(filepath.Join(root, core.RelayDBFile))
	_, seedErr := os.Stat(filepath.Join(root, core.RestoredRelaySeedFile))
	restarting := relayStateErr == nil || relayDBErr == nil || seedErr == nil
	// Validate and recover durable state before publishing a socket. A
	// failed startup must never leave a fresh endpoint that looks live.
	RecordStartupStep(root, "durable-relay")
	var durableRelay *DurableRelay
	if checkpointOnly {
		durableRelay, err = DurableRelayOpenForCheckpointWithInitialCommands(root, config.SessionID, core.PackageVersion, config.InitialCommands)
	} else {
		durableRelay, err = DurableRelayOpenForLaunch(root, core.PackageVersion, &config)
	}
	if err != nil {
		return err
	}
	// Deferred first, so it runs after every deferred stop below: the Jev
	// records queued until then are written before the daemon returns, and
	// a task that outlives it can write none. Once the relay cell exists its
	// writer goroutine owns the relay and shuts it down when the cell is
	// closed, which every return after that point does before this runs; this
	// covers the returns before it.
	durableRelay.rootOwner = owner
	defer durableRelay.Shutdown()
	if config.ProjectMemory != nil {
		if err := prepareProjectMemory(config.ProjectMemory, config.SessionID); err != nil {
			return err
		}
	}
	if operationID := config.AcceptedReloadOperationID; operationID != nil {
		if err := durableRelay.reconcileCommittedReload(*operationID); err != nil {
			return err
		}
	}
	// A sealed relay only finishes its accepted close. An unsealed capture
	// must drain writers before it can admit a checkpoint barrier.
	if capture := config.SuspendCapture; checkpointOnly && !durableRelay.SealedByClose() && capture != nil {
		config.SuspendCapture = nil
		if _, err := core.ValidateCaptureAcceptance(root, capture); err != nil {
			return err
		}
		if err := quiesceCheckpointCheckout(root, config.SessionID, capture); err != nil {
			return err
		}
	}
	// Only Claude Code's adapter marks the end of a turn it started on its
	// own, so only it can model those turns without leaving a session stuck
	// Running. See `.agents/docs/claude-autonomous-turns.md`.
	if disabled, _ := core.LookupEnvironment(config.Environment, core.DisabledEnvironment); disabled == "1" {
		durableRelay.jevDisabled = true
	}
	initializeChildQuotaRecovery(durableRelay, &config)
	if err := durableRelay.setManagedSubagent(config.IsManagedSubagent()); err != nil {
		return err
	}
	durableRelay.SetTurnVerdictHarness(config.Harness)
	if config.Harness == core.HarnessKindClaude {
		if path, ok := core.ClaudeOauthLoginPath(config.Environment); ok {
			durableRelay.authenticationLoginPath = &path
		} else {
			durableRelay.authenticationLoginPath = nil
		}
	}
	// Worker admission opens before profile preparation finishes. Claude
	// must already be protected from ACP steering during that window.
	durableRelay.SetSteeringDeliveryMode(config.Harness, false)
	durableRelay.SetHarnessTurnPolicy(harnessTurnPolicyFor(config.Harness))
	durableRelay.SetBackgroundWorkPolicy(backgroundWorkPolicyFor(config.Harness))
	if err := recordImportedNativeIdentity(&config, durableRelay); err != nil {
		return err
	}
	resumeSession := selectResumeSession(&config, durableRelay)
	nativeSessionHistory := durableRelay.NativeSessionHistory()
	projectMemory := newProjectMemoryEndpoint(config.ProjectMemory)
	projectMemory.cwd = config.Cwd
	// Startup succeeded far enough to own this root, so claim it. A failed
	// open leaves any previous pidfile alone rather than pointing teardown
	// at a process that never took over.
	if err := writeWorkerPidfile(root, uint32(os.Getpid())); err != nil {
		return err
	}
	// Durable state recovered, so any exit record belongs to a previous life
	// of this worker. Leaving it would make the controller read this startup
	// as another death. Replacing it with a reservation also keeps room for
	// this life's record: a worker that stops on a full disk can still say
	// so.
	if err := Reserve(root); err != nil {
		core.DiagnosticStderr("Mjolnir: could not reserve worker exit record: %s", err)
	}

	if restarting && durableRelay.OperationalState().Execution != core.RelayExecutionStateClosed {
		if _, err := durableRelay.RecordObservation(core.RelayObservationSessionRestarted{}); err != nil {
			return err
		}
	}

	// Only a managed sub-agent that is not a reviewer observes its agent's
	// work when a turn ends (SessionManagedSubagentEnv, set by the controller
	// for every sub-agent, and no ReviewerLaunch): an ordinary session has
	// no parent to report to, and a reviewer's verdict names no working tree.
	// Every worker can look at its processes, to decide whether it may be
	// parked.
	observer := &WorkObserver{
		SessionID:     config.SessionID,
		WorkerPID:     uint32(os.Getpid()),
		Directory:     config.Cwd,
		Git:           "git",
		HarnessLaunch: durableRelay.HarnessLaunchClock(),
		Children:      durableRelay.ownChildren,
	}
	var capture *WorkObserver
	if config.IsManagedSubagent() && config.ReviewerLaunch == nil {
		capture = observer
	}
	relay := NewRelayCell(durableRelay)
	relay.rootOwner = owner
	// The writer goroutine owns the relay from here, as Rust's writer thread
	// does, and Rust drops the last RelayCell with the runtime, before the
	// exit record is written and the root's ownership is released: every
	// queued operation, the detached ones a guard queued while the worker was
	// being torn down included, has run and the database is closed by then.
	// The defers below run last in, first out: the client connections end
	// first, then the other goroutines of this function that write to the
	// cell are joined, then the teardown hook of the tests runs, then the cell
	// is closed, which runs what is queued and joins the writer. The cell is
	// closed only after every writer is joined: a write after the close
	// panics, as it would in Rust.
	defer relay.Close()
	defer func() {
		if hook := runDaemonTeardownTestHook; hook != nil {
			hook(relay)
		}
	}()
	writers := newCellWriters()
	defer writers.join()
	// One presence state machine owns every connection's view of the
	// daemon, and loads a notice left by a worker this one replaced
	// mid-outage.
	presence := openDaemonPresence(root)
	projectMemory.history.setPresence(presence)
	// Only harnesses that owe no authentication retry read the staged login in
	// the background; Codex reads it in preparation and Claude has its own reader.
	if credentials.err == nil && !credentials.endpoint.Harness.CopiesOmitRefreshToken() {
		endpoint := credentials.endpoint
		writers.run(func(ctx context.Context) {
			identity := RelayReadValue(relay, func(observer *DurableRelay) *ClaudeLoginIdentity {
				return observer.loginIdentity
			})
			if err := observeInitialLogin(ctx, &endpoint, identity); err != nil {
				slog.Warn("could not read the session's staged login", "error", err)
			}
			// Make the new observation visible to a relay change waiter.
			relay.Write(func(*DurableRelay) {})
		})
	}
	// Client tasks are detached, so a durable failure they cannot recover
	// from has to travel back here to stop the daemon.
	fatal := make(chan error, 1)
	// A managed child's worker keeps work_liveness true while the processes
	// its last turn left running exist. The watcher resumes from the
	// snapshot after a restart and only ends on a durable relay failure.
	if capture != nil {
		observer := *capture
		writers.run(func(ctx context.Context) {
			err := WatchLiveness(ctx, relay, observer, LivenessInterval)
			select {
			case fatal <- err:
			case <-ctx.Done():
			}
		})
	}
	cpu := async.NewWatchCell(cpuRead{})
	cpuContext, stopCPU := context.WithCancel(context.Background())
	defer stopCPU()
	cpuTask := core.Spawn(func() struct{} {
		sampleCpu(cpuContext, cpu, config.CPUAccounting)
		return struct{}{}
	})
	sessionID := config.SessionID
	go func() {
		_, joinErr := cpuTask.Join(context.Background())
		if joinErr == nil && cpuContext.Err() != nil {
			return
		}
		result := "Ok(())"
		if joinErr != nil {
			result = fmt.Sprintf("Err(%s)", joinErr)
		}
		slog.Error("worker CPU sampler stopped", "session_id", sessionID, "result", result)
		fatal <- fmt.Errorf("worker CPU sampler stopped: %s", result)
	}()

	relayFatal := func(err error) error {
		return fmt.Errorf("relay durable state became unwritable: %w", err)
	}

	executionClosed := func() bool {
		return RelayReadValue(relay, func(guard *DurableRelay) bool {
			return guard.OperationalState().Execution == core.RelayExecutionStateClosed
		})
	}
	// On Windows a graceful stop sets the worker's stop event, which arrives
	// here as SIGTERM, sealed relay or not.
	stopSignals := make(chan os.Signal, 2)
	stopExternalStop, err := notifyExternalStop(stopSignals)
	if err != nil {
		return err
	}
	defer stopExternalStop()
	if checkpointOnly || executionClosed() {
		// A durable close is a seal, including across target or daemon
		// restarts. Keep the relay attachable so the controller can catch up
		// and complete its checkpoint, but never reopen the ACP session.
		if checkpointOnly {
			var err error
			relay.Write(func(guard *DurableRelay) {
				err = guard.DispatchCheckpointOnly()
			})
			if err != nil {
				return err
			}
		}
		wakes := newDispatchWakeChannel()
		wakes.closeReceiver()
		// Nothing here waits on a harness, so the relay can answer at once.
		listener, guard, err := publishControlSocket(root, socket)
		if err != nil {
			return err
		}
		defer guard.Drop()
		runtime := defaultConnectionRuntime()
		runtime.projectMemory = projectMemory
		runtime.cpu = cpu
		runtime.presence = presence
		served := make(chan error, 1)
		serveContext, stopServing := context.WithCancel(context.Background())
		serveDone := make(chan struct{})
		defer func() {
			stopServing()
			<-serveDone
		}()
		go func() {
			defer close(serveDone)
			served <- serveTerminalRelay(serveContext, listener, relay, wakes, credentials, runtime, fatal, fatal)
		}()
		// No signal handler is installed for a sealed relay, as in Rust: a
		// signal ends the process. The caller's context and the Windows stop
		// event still stop it.
		select {
		case err := <-served:
			return err
		case <-ctx.Done():
			stopServing()
			return nil
		case <-stopSignals:
			stopServing()
			return nil
		}
	}

	suspendSignal, err := InstallSuspendSignal(root)
	if err != nil {
		return err
	}
	// The progress file belongs to this worker root. Join its writer once,
	// after any Suspend receipt and before the caller can release the root.
	relay.suspendProgress = newSuspendProgressPublisher(root, suspendSignal)
	defer relay.suspendProgress.close()
	suspendSessionID := config.SessionID

	initialStep := "login-resolve"
	preparationStatus := async.NewWatchCell(preparationSnapshot{
		state: core.HarnessPreparationPreparing{Step: initialStep, SinceMs: time.Now().UnixMilli()},
	})
	// Deferred before the preparation's cancellation and the client task's
	// abort, so it runs after both on every return: no preparation can then
	// be admitted, and the daemon returns only once every preparation writer,
	// including blocking steps a cancelled preparation stopped waiting for,
	// has exited. Its caller may remove the worker root and the checkout as
	// soon as it returns.
	defer func() { <-relay.preparationWriter.close() }()
	// The session terminal outlives harness restarts, so it belongs to this
	// body and not to a harness. Every return ends its shells and waits for
	// them, for the same caller that may remove the checkout next.
	relay.hostSessionTerminals(config.Cwd)
	defer relay.terminals.Close()
	preparationContext, preparationCancel := context.WithCancel(context.Background())
	defer cancelPreparationOnDrop(preparationCancel).Close()
	dispatchWake := newDispatchWakeChannel()
	signal.Notify(stopSignals, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(stopSignals)
	// Interrupt and terminate stop the worker gracefully; so does the
	// caller's context.
	stopping := func() <-chan struct{} {
		stop := make(chan struct{})
		go func() {
			select {
			case <-stopSignals:
			case <-ctx.Done():
			case <-relay.parkAbandoned.cancelled():
			}
			close(stop)
		}()
		return stop
	}()
	// The adoption regression loses only its controller before this worker
	// accepts any ACK, so the ordinary genesis path is exercised end to end.
	if err := core.ReachTestHook("adoption_orphan_before_serving"); err != nil {
		return err
	}
	// The relay is recovered; accept immediately while harness work runs
	// under its own supervisor.
	listener, guard, err := publishControlSocket(root, socket)
	if err != nil {
		return err
	}
	_, hasSubagentRole := config.SubagentMCPRole()
	runtime := defaultConnectionRuntime()
	runtime.projectMemory = projectMemory
	runtime.cpu = cpu
	sharedSubagents := newSharedSubagents(presence, writers)
	runtime.sharedSubagents = sharedSubagents
	runtime.preparation = preparationStatus
	runtime.preparationCancel = preparationCancel
	runtime.hasSubagentTools = hasSubagentRole
	runtime.presence = presence
	runtime.observer = observer
	antigravityRefresh := newAntigravityRefreshChannel()
	runtime.antigravityRefresh = antigravityRefresh
	monitors := newTaskMonitors(config.Harness, credentials)
	monitors.watchGitRefs(config.Cwd, relay)
	// The reference monitor writes to the relay. The coordinator closes the
	// monitors when it runs; this covers every return that never starts one.
	defer monitors.close()
	monitorsProjectMemory := projectMemory
	monitors.projectMemory = &monitorsProjectMemory
	sharedCredentials := newSharedCredentials(credentials)
	clientContext, abortClients := context.WithCancel(context.Background())
	clientTask := core.Spawn(func() error {
		return acceptWorkerClients(clientContext, listener, guard, relay, dispatchWake, sharedCredentials, runtime, fatal)
	})
	// Every return below ends the clients before the relay is closed, and
	// removes control.sock before the daemon's caller sees the result: the
	// accept loop's socket guard ends with it. Clients watch their connection
	// for the worker's death and then read its exit record, so the error is
	// recorded first. The accept task joins every connection, so none can
	// reach the relay afterwards. This runs before the preparation writers,
	// the session terminal and the relay are closed: cancelling the
	// connections first lets a request that holds one of them let go.
	defer func() {
		if runErr != nil {
			owner.RecordExitError(runErr)
		}
		abortClients()
		<-clientTask.Done()
	}()
	clientStopped := func() error {
		result, joinErr := clientTask.Join(context.Background())
		return acceptStopped(result, joinErr)
	}
	// flushRelay journals what the relay holds in memory before a clean
	// exit or a suspend: buffered streamed text and the acknowledgement.
	flushRelay := func() error { return flushRelayForShutdown(relay) }
	// sessionTree is this worker's processes as they were just before it
	// began to end the preparation or the harness. Ending them can hand a
	// detached descendant to launchd, after which only this record names it
	// (#2161).
	var sessionTree *stopTree
	finishAcceptedSuspend := func(request core.SuspendRequest) error {
		return finishAcceptedSuspendOf(relay, abortClients, clientTask.Done(), root, suspendSessionID, request, sessionTree)
	}
	finishSignalShutdown := func(stopPreparation func()) error {
		return finishSignalShutdownOf(relay, abortClients, clientTask.Done(), root, suspendSessionID, stopPreparation, sessionTree)
	}
	// startSuspendWait waits for a suspend request on its own goroutine until
	// stop; the select it feeds ends with it, as Rust drops the future.
	type suspendWait struct {
		request core.SuspendRequest
		err     error
	}
	startSuspendWait := func(wait func(ctx context.Context) (core.SuspendRequest, error)) (<-chan suspendWait, func()) {
		waitContext, cancelWait := context.WithCancel(context.Background())
		results := make(chan suspendWait, 1)
		finished := make(chan struct{})
		go func() {
			defer close(finished)
			request, err := wait(waitContext)
			if waitContext.Err() == nil {
				results <- suspendWait{request: request, err: err}
			}
		}()
		return results, func() {
			cancelWait()
			<-finished
		}
	}

	preparationSetup := harnessPreparationSetup{
		credentials:          credentials,
		dispatchWake:         dispatchWake,
		sharedSubagents:      sharedSubagents,
		antigravityRefresh:   antigravityRefresh,
		root:                 root,
		config:               config,
		relay:                relay,
		taskMonitors:         monitors,
		resumeSession:        resumeSession,
		nativeSessionHistory: nativeSessionHistory,
		capture:              capture,
	}
	prepTask := core.Spawn(func() preparationOutcome {
		return superviseHarnessPreparation(preparationContext, preparationCancel, preparationSetup, dispatchWake, preparationStatus)
	})

	// A Close during preparation cancels it from the request handler; the
	// supervisor then returns Cancelled once its threads have returned.
	var outcome preparationOutcome
	suspendRequests, stopSuspendWait := startSuspendWait(func(waitContext context.Context) (core.SuspendRequest, error) {
		return waitForSuspendBeforeHarness(waitContext, suspendSignal, relay.quiesceShutdown)
	})
	select {
	case <-prepTask.Done():
		stopSuspendWait()
		var joinErr error
		outcome, joinErr = prepTask.Join(context.Background())
		if joinErr != nil {
			if accepted := relay.quiesceShutdown.closeAndWait(context.Background()); accepted != nil {
				return finishAcceptedSuspend(*accepted)
			}
			return fmt.Errorf("harness preparation task stopped: %s", joinErr)
		}
	case report := <-fatal:
		stopSuspendWait()
		relay.quiesceShutdown.close()
		stopPreparation(preparationCancel, prepTask)
		return relayFatal(report)
	case suspended := <-suspendRequests:
		stopSuspendWait()
		sessionTree = recordSessionTree()
		// Joined on this path too, so the preparation has taken its writer
		// before the deferred close of the gate, and the close joins it.
		stopPreparation(preparationCancel, prepTask)
		if suspended.err != nil {
			return suspended.err
		}
		return finishAcceptedSuspend(suspended.request)
	case <-clientTask.Done():
		stopSuspendWait()
		stopPreparation(preparationCancel, prepTask)
		return clientStopped()
	case <-stopping:
		stopSuspendWait()
		return finishSignalShutdown(func() { stopPreparation(preparationCancel, prepTask) })
	}

	var running *runningHarness
	switch outcome := outcome.(type) {
	case preparationOutcomeStarted:
		running = outcome.Value
	case preparationOutcomeFailed:
		if accepted := relay.quiesceShutdown.closeAndWait(context.Background()); accepted != nil {
			return finishAcceptedSuspend(*accepted)
		}
		relay.Write(func(guard *DurableRelay) {
			if operationID, storeID, ok := guard.committedReloadOperation(); ok {
				if err := guard.markInPlaceHarnessFailedAfterCommit(operationID, storeID, outcome.Value.Error()); err != nil {
					slog.Warn("could not persist committed reload preparation failure", "persist_error", err)
				}
			}
		})
		// The exit record carries the typed failure, so the daemon stops
		// restarting this harness and reports why it could not start.
		return outcome.Value
	case preparationOutcomeCancelled:
		// A Close sealed the relay before the bridge started. Serve it
		// without a harness so the controller can finish its checkpoint. The
		// wake receiver stays open: a request that releases the close's
		// barrier still wakes dispatch, and the handler completes the Close
		// locally.
		suspendRequests, stopSuspendWait := startSuspendWait(func(waitContext context.Context) (core.SuspendRequest, error) {
			return waitForSuspendBeforeHarness(waitContext, suspendSignal, relay.quiesceShutdown)
		})
		defer stopSuspendWait()
		select {
		case suspended := <-suspendRequests:
			if suspended.err != nil {
				return suspended.err
			}
			return finishAcceptedSuspend(suspended.request)
		case report := <-fatal:
			relay.quiesceShutdown.close()
			return relayFatal(report)
		case <-clientTask.Done():
			return clientStopped()
		case <-stopping:
			return finishSignalShutdown(nil)
		}
	default:
		if accepted := relay.quiesceShutdown.closeAndWait(context.Background()); accepted != nil {
			return finishAcceptedSuspend(*accepted)
		}
		return fmt.Errorf("harness preparation task stopped: unknown outcome %T", outcome)
	}
	defer running.releaseLeases()
	endHarness := func() {
		sessionTree = recordSessionTree()
		running.acpShutdown()
	}

	var suspendRequest *core.SuspendRequest
	var suspendErr error
	externalSuspends, stopExternalSuspendWait := startSuspendWait(func(waitContext context.Context) (core.SuspendRequest, error) {
		return waitForExternalSuspend(waitContext, suspendSignal, relay.quiesceShutdown)
	})
	acpResult := func() error {
		defer stopExternalSuspendWait()
		var acpResult error
		var acpJoinErr error
		// A worker that agreed to a park ends only when it is stopped. Its
		// coordinator has ended by then, and the stop also ends the harness,
		// which the worker can notice first: neither is a failure.
		parked := func() bool {
			return RelayReadValue(relay, func(guard *DurableRelay) bool { return guard.isQuiesced() })
		}
		coordinatorDone, acpDone := running.eventTask.Done(), running.acpTask.Done()
		for {
			select {
			case suspended := <-externalSuspends:
				endHarness()
				stopFailedCoordinator(running.eventAbort, running.eventTask)
				_, _ = running.acpTask.Join(context.Background())
				if suspended.err != nil {
					suspendErr = suspended.err
					return nil
				}
				suspendRequest = &suspended.request
				return nil
			case report := <-fatal:
				relay.quiesceShutdown.close()
				stopFailedCoordinator(running.eventAbort, running.eventTask)
				return stopPeerAndReturn(running.acpTask, running.acpShutdown, report, "relay durable state became unwritable")
			case <-clientTask.Done():
				// A panicked accept task stops the harness the same way an
				// ordinary accept failure does.
				stopped := clientStopped()
				stopFailedCoordinator(running.eventAbort, running.eventTask)
				return stopPeerAndReturn(running.acpTask, running.acpShutdown, stopped, "accept worker proxy")
			case <-coordinatorDone:
				result, joinErr := running.eventTask.Join(context.Background())
				switch {
				case joinErr != nil:
					return stopPeerAndReturn(running.acpTask, running.acpShutdown, joinErr, "relay coordinator task stopped")
				case result.err != nil:
					return stopPeerAndReturn(running.acpTask, running.acpShutdown, result.err, "relay coordinator failed")
				case result.accepted != nil:
					suspendRequest = result.accepted
					endHarness()
					_, _ = running.acpTask.Join(context.Background())
					return nil
				case parked():
					coordinatorDone, acpDone = nil, nil
					continue
				}
				endHarness()
				acpResult, acpJoinErr = running.acpTask.Join(context.Background())
			case <-acpDone:
				acpResult, acpJoinErr = running.acpTask.Join(context.Background())
				accepted, err := awaitCoordinatorAfterACP(relay, running.eventAbort, running.eventTask, running.acpExited, stopping)
				if err != nil {
					return err
				}
				if accepted != nil {
					suspendRequest = accepted
					return nil
				}
				if parked() {
					coordinatorDone, acpDone = nil, nil
					continue
				}
			case <-stopping:
				suspendRequest = relay.quiesceShutdown.closeAndWait(context.Background())
				endHarness()
				stopFailedCoordinator(running.eventAbort, running.eventTask)
				_, _ = running.acpTask.Join(context.Background())
				return nil
			}
			break
		}
		if acpJoinErr == nil {
			return acpResult
		}
		failure := fmt.Errorf("ACP runtime task stopped: %s", acpJoinErr)
		var err error
		relay.Write(func(guard *DurableRelay) {
			_, err = guard.RecordObservation(core.RelayObservationWarning{Message: failure.Error()})
		})
		if err != nil {
			return err
		}
		return failure
	}()

	closed := suspendErr == nil && executionClosed()
	// The install belongs to the harness: a closed relay stays attachable
	// for checkpointing, which must not see an installer still writing
	// files. A failed suspend wait ends it too, before the relay is closed.
	running.finishAfterBridge()
	if suspendErr != nil {
		return suspendErr
	}
	if suspendRequest != nil {
		return finishAcceptedSuspend(*suspendRequest)
	}
	if !closed {
		if accepted := relay.quiesceShutdown.closeAndWait(context.Background()); accepted != nil {
			return finishAcceptedSuspend(*accepted)
		}
		// Includes a harness that did not open its session: the
		// coordinator's typed startup failure ends the worker and reaches
		// the exit record.
		// Flush before disconnecting clients so either an ACP failure or a
		// shutdown-flush failure is written to `worker-exit.json` before any
		// client observes EOF. After clients are gone, flush once more to
		// settle any deferred acknowledgement that raced the disconnect.
		flush := flushRelay()
		var result error
		switch {
		case acpResult != nil && flush != nil:
			slog.Warn("clean-shutdown relay flush failed after ACP error", "flush_error", flush)
			result = acpResult
		case acpResult != nil:
			result = acpResult
		default:
			result = flush
		}
		if result != nil {
			owner.RecordExitError(result)
		}
		abortClients()
		<-clientTask.Done()
		finalFlush := flushRelay()
		if result == nil {
			return finalFlush
		}
		if finalFlush != nil {
			slog.Warn("clean-shutdown relay flush failed after client disconnect", "error", finalFlush)
		}
		return result
	}
	if acpResult != nil {
		slog.Warn("ACP stopped with an error after the relay closed", "error", acpResult)
	}
	// A closed relay remains attachable so the controller can finish its
	// checkpoint. Harness-only operations are rejected.
	select {
	case report := <-fatal:
		relay.quiesceShutdown.close()
		return relayFatal(report)
	case <-clientTask.Done():
		return clientStopped()
	case <-stopping:
		relay.quiesceShutdown.close()
		abortClients()
		<-clientTask.Done()
		return flushRelay()
	}
}

// acceptControlConnections accepts on listener until it fails, closing it when ctx
// ends (Rust: dropping the accept future drops the listener).
func acceptControlConnections(ctx context.Context, listener *core.LocalListener, accepted func(net.Conn)) error {
	stop := context.AfterFunc(ctx, func() { _ = listener.Close() })
	defer stop()
	defer listener.Close() //nolint:errcheck // listener: closing it cannot lose data
	// A peer is authenticated off the accept loop, so one that stalls its
	// handshake cannot hold up the others (Rust finishes each in its own task).
	var finishing sync.WaitGroup
	defer finishing.Wait()
	for {
		pending, err := listener.AcceptPending()
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
		finishing.Go(func() {
			stopPending := context.AfterFunc(ctx, func() { _ = pending.Close() })
			stream, err := pending.Finish()
			if !stopPending() || err != nil {
				if err != nil && ctx.Err() == nil {
					slog.Warn("relay socket authentication failed", "error", err)
				}
				if err == nil {
					_ = stream.Close()
				}
				return
			}
			accepted(stream)
		})
	}
}

// acceptWorkerClients serves every relay connection on listener until
// accepting fails.
func acceptWorkerClients(ctx context.Context, listener *core.LocalListener, socketGuard *core.SocketGuard, relay *RelayCell, dispatchWake *dispatchWakeChannel, credentials *sharedCredentials, runtime connectionRuntime, fatal chan<- error) error {
	defer socketGuard.Drop()
	// The accept loop owns its connections, as Rust's JoinSet belongs to the
	// accept future: however the loop ends (aborted, or accept failed), every
	// connection is aborted, and the loop returns only after they have all
	// exited. No connection serves a request or writes the relay after this
	// returns, so the caller may suspend, exit or remove the worker root. A
	// client that stops by panicking is reported, as Rust's JoinSet reports a
	// failed client task.
	connections, abortConnections := context.WithCancel(ctx)
	var clients sync.WaitGroup
	defer clients.Wait()
	defer abortConnections()
	err := acceptControlConnections(ctx, listener, func(stream net.Conn) {
		clients.Go(func() {
			defer func() {
				if p := async.CapturePanic(recover()); p != nil {
					slog.Error("worker proxy client task stopped", "panic", p.Error(), "stack", p.Stack)
				}
			}()
			err := serveClientWithSharedCredentials(connections, stream, relay, dispatchWake, credentials, runtime, fatal)
			// An aborted client ends silently, as a dropped Rust task does.
			if err != nil && !errors.Is(err, context.Canceled) {
				slog.Warn("relay proxy client disconnected", "error", err)
			}
		})
	})
	return fmt.Errorf("accept worker proxy: %w", err)
}

// boundedPreparationStep runs operation within the step's remaining budget.
// Go cannot drop a running step as Rust drops its future, so operation runs
// on its own goroutine through core.SpawnBlockingIn: the preparation's
// thread tracker counts it, and every blocking goroutine it starts, until
// they exit, so a step that outlives its budget keeps the preparation gate
// held while it may still write (Rust tracks the blocking work inside the
// step). A panic in operation fails the step as "harness preparation
// panicked", as Rust's catch_preparation_panic reports a panic polled
// inside the preparation; the caller's cleanup then runs as for any error.
func boundedPreparationStep[T any](ctx context.Context, budget *preparationStepBudget, operation func(ctx context.Context) (T, error)) (T, error) {
	stepCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	type result struct {
		value T
		err   error
	}
	task := core.SpawnBlockingIn(ctx, func() (outcome result) {
		defer func() {
			if payload := recover(); payload != nil {
				p := async.CapturePanic(payload)
				slog.Error("harness preparation panicked", "panic", p.Error(), "stack", p.Stack)
				outcome = result{err: fmt.Errorf("harness preparation panicked: %s", core.CommandThreadPanicMessage(payload))}
			}
		}()
		value, err := operation(stepCtx)
		return result{value, err}
	})
	var timeout <-chan time.Time
	var cancelled <-chan struct{}
	if budget.deadline.IsZero() {
		cancelled = ctx.Done()
	} else {
		timer := time.NewTimer(budget.remaining())
		defer timer.Stop()
		timeout = timer.C
	}
	select {
	case <-cancelled:
		var zero T
		return zero, fmt.Errorf("worker preparation step %s cancelled", budget.step)
	case <-task.Done():
		outcome, err := task.Join(context.Background())
		if err != nil {
			var zero T
			return zero, err
		}
		return outcome.value, outcome.err
	case <-timeout:
		var zero T
		return zero, budget.deadlineError()
	}
}

// boundedBlockingPreparationStep runs blocking operation on its own
// goroutine within the step's budget. ctx is the preparation's cancellation
// token; operation gets a child of it that ends when the step is cancelled or
// its budget is spent. That one context decides both when to stop waiting and
// whether work may still start: operation always runs, since it may own
// something to clean up, and must check stepCtx before it does anything else.
//
// Synchronous filesystem/socket calls cannot be forcibly interrupted. On
// timeout or cancellation this stops waiting for the goroutine; the
// preparation's thread tracker (see supervisePreparation) still counts it,
// so a cancelled preparation waits for it and a failed one ends the worker,
// which ends the goroutine.
func boundedBlockingPreparationStep[T any](ctx context.Context, budget *preparationStepBudget, operation func(stepCtx context.Context) (T, error)) (T, error) {
	var zero T
	var stepCtx context.Context
	var stepCancel context.CancelFunc
	if budget.deadline.IsZero() {
		stepCtx, stepCancel = context.WithCancel(ctx)
	} else {
		stepCtx, stepCancel = context.WithDeadline(ctx, budget.deadline)
	}
	defer stepCancel()
	type result struct {
		value T
		err   error
	}
	task := core.SpawnBlockingIn(ctx, func() result {
		value, err := operation(stepCtx)
		return result{value, err}
	})
	cancelled := fmt.Errorf("worker preparation step %s cancelled", budget.step)
	// Cancellation is checked first, as Rust's biased select does.
	if ctx.Err() != nil {
		return zero, cancelled
	}
	select {
	case <-stepCtx.Done():
		if ctx.Err() != nil {
			return zero, cancelled
		}
		return zero, budget.deadlineError()
	case <-task.Done():
		outcome, joinErr := task.Join(context.Background())
		if joinErr != nil {
			return zero, fmt.Errorf("worker preparation step %s stopped: %w", budget.step, joinErr)
		}
		if outcome.err != nil && ctx.Err() == nil && errors.Is(stepCtx.Err(), context.DeadlineExceeded) {
			// The operation usually failed because its time ran out, and says
			// so in its own words. Report the limit, as the case above does.
			slog.Warn("harness preparation step failed after its deadline", "step", budget.step, "error", outcome.err)
			return zero, budget.deadlineError()
		}
		return outcome.value, outcome.err
	}
}

// preparationWriter holds the relay's preparation gate
// (RelayCell.preparationWriter) for one preparation and counts the work it
// runs. A timeout can detach a blocking system call; release keeps the gate
// occupied, through that work, until it exits, so a refusal never lets two
// preparations write at once.
type preparationWriter struct {
	gate    *preparationGate
	threads *preparationThreads
}

// tryAcquirePreparationWriter atomically either admits attempt or refuses
// it with which attempt and step still own the gate and when that step
// began.
func tryAcquirePreparationWriter(gate *preparationGate, attempt string) (*preparationWriter, *core.RelayProtocolError) {
	gate.mu.Lock()
	defer gate.mu.Unlock()
	if gate.drained != nil {
		// The worker is stopping and joins the writers it has; it admits
		// no new one that could outlive it.
		refusal := core.NewRelayProtocolError(core.RelayErrorCodeInvalidState,
			"the worker is stopping; no harness preparation can start", false, nil)
		return nil, &refusal
	}
	if activity := gate.activity; activity != nil {
		refusal := core.NewRelayProtocolError(core.RelayErrorCodeInvalidState, fmt.Sprintf(
			"%s is already in progress at %s (started %s). Retry after it finishes, or restart the worker or session if it is stalled.",
			activity.attempt, activity.step, core.FormatChronoRFC3339(activity.startedAt),
		), false, nil)
		return nil, &refusal
	}
	gate.activity = &preparationActivity{attempt: attempt, step: "initialize launch", startedAt: time.Now()}
	return &preparationWriter{gate: gate, threads: newPreparationThreads()}, nil
}

// preparationWriterTrack runs preparation under w: its commands are owned by
// a child of ctx that ends when it returns, its steps are the ones the gate
// names, and it and its blocking steps are counted until they exit.
func preparationWriterTrack[T any](ctx context.Context, w *preparationWriter, preparation func(ctx context.Context) T) T {
	w.threads.Add(1)
	defer w.threads.Done()
	token, stop := context.WithCancel(ctx)
	defer stop()
	prepCtx := core.WithPreparationCancellation(token, token)
	prepCtx = context.WithValue(prepCtx, activePreparationKey{}, w.gate)
	return core.TrackBlockingWork(prepCtx, w.threads, preparation)
}

// release frees the gate now when nothing w counted still runs, and
// otherwise once it has exited (Rust: PreparationWriter's Drop).
func (w *preparationWriter) release() {
	idle := w.threads.idleNow()
	select {
	case <-idle:
		w.gate.release()
	default:
		// Keep the gate occupied until detached blocking writers exit,
		// including when their request has stopped waiting for them.
		go func() {
			<-idle
			w.gate.release()
		}()
	}
}

// superviseHarnessPreparation prepares and starts the harness, owning the
// dispatch wakes until a coordinator takes them. ctx and cancel are the
// preparation's cancellation token.
func superviseHarnessPreparation(ctx context.Context, cancel context.CancelFunc, setup harnessPreparationSetup, dispatchWakes *dispatchWakeChannel, status *async.WatchCell[preparationSnapshot]) preparationOutcome {
	wakes := dispatchWakes
	running, stop := supervisePreparation(ctx, setup.root, setup.relay.preparationWriter, status, func(prepCtx context.Context) (*runningHarness, error) {
		return prepareAndStartHarness(prepCtx, cancel, setup, &wakes, status)
	})
	switch stop := stop.(type) {
	case nil:
		return preparationOutcomeStarted{Value: running}
	case preparationStopFailed:
		return preparationOutcomeFailed{Value: stop.Value}
	default:
		// The supervisor abandoned the preparation before it handed its
		// bridge off, so the wakes are still the preparation's.
		return preparationOutcomeCancelled{Value: wakes}
	}
}

// supervisePreparation runs one harness preparation to an end it owns:
// prepared, cancelled, or failed with the typed startup failure the worker
// exits with. ctx is the preparation's cancellation token.
//
// Commands the preparation runs through the shared subprocess helpers stop
// when it is cancelled or ends, including those on blocking threads, and
// every thread it hands to the blocking pool is counted until it returns. A
// failed preparation lets those threads stop their commands, within the
// failed step's own bound, before the worker exits; the exit ends any thread
// still blocked. A cancelled one returns at once: either the worker is
// stopping, or it keeps serving a sealed relay while the cancelled threads
// finish under their step's bound, and the controller stops the worker
// before it removes any of its files.
func supervisePreparation[T any](ctx context.Context, root string, gate *preparationGate, status *async.WatchCell[preparationSnapshot], preparation func(ctx context.Context) (T, error)) (T, preparationStop) {
	var zero T
	writer, refusal := tryAcquirePreparationWriter(gate, "worker startup")
	if refusal != nil {
		panic("worker startup is the first preparation on a new relay")
	}
	defer writer.release()
	handoff := &preparationHandoff{}
	handoffCtx := context.WithValue(ctx, preparationHandoffKey{}, handoff)
	type result struct {
		value T
		err   error
	}
	results := make(chan result, 1)
	// The writer counts the preparation itself as well as its blocking
	// steps, so an abandoned preparation still holds the gate until it
	// returns.
	writer.threads.Add(1)
	go func() {
		defer writer.threads.Done()
		type prepared struct {
			value T
			err   error
		}
		outcome, panicked := catchPreparationPanic(func() prepared {
			// The preparation's commands run under a child token, which
			// ends when the preparation does (Rust: the drop guard of
			// with_preparation_cancellation).
			return preparationWriterTrack(handoffCtx, writer, func(prepCtx context.Context) prepared {
				value, err := preparation(prepCtx)
				return prepared{value, err}
			})
		})
		if panicked != nil {
			results <- result{err: panicked}
			return
		}
		results <- result{outcome.value, outcome.err}
	}()
	var finished *result
	// Cancellation is checked first, as Rust's biased select does.
	if ctx.Err() == nil {
		select {
		case <-ctx.Done():
		case outcome := <-results:
			finished = &outcome
		}
	}
	if finished == nil && !handoff.abandon() {
		// The bridge was handed off before the cancellation; nothing after
		// the handoff blocks, so the preparation returns at once.
		outcome := <-results
		finished = &outcome
	}
	snapshot := status.Borrow()
	step := "bridge-start"
	if preparing, ok := snapshot.state.(core.HarnessPreparationPreparing); ok {
		step = preparing.Step
	}
	// Threads are bounded by the step that started them.
	stepDeadline := snapshot.stepDeadline
	if stepDeadline.IsZero() {
		stepDeadline = time.Now().Add(localPreparationStepTimeout)
	}
	if finished != nil && finished.err == nil {
		return finished.value, nil
	}
	// A step that saw the cancellation first fails with it; that is still a
	// cancellation.
	if finished == nil || ctx.Err() != nil {
		return zero, preparationStopCancelled{}
	}
	failure := finished.err
	message := fmt.Sprintf("harness preparation failed at %s: %s", step, failure)
	record := core.SpawnBlocking(func() struct{} {
		RecordStartupFailure(root, step, failure.Error())
		return struct{}{}
	})
	recordTimer := time.NewTimer(localPreparationStepTimeout)
	select {
	case <-record.Done():
		recordTimer.Stop()
		if _, err := record.Join(context.Background()); err != nil {
			slog.Warn("failed to record worker preparation failure", "error", err, "step", step)
		}
	case <-recordTimer.C:
		slog.Warn("recording worker preparation failure exceeded its deadline", "step", step)
	}
	// Let commands the failed step left running stop before the worker
	// exits, within that step's bound (already spent when the step timed
	// out); the exit ends any thread that does not.
	waited := make(chan struct{})
	go func() {
		<-writer.threads.idleNow()
		close(waited)
	}()
	threadTimer := time.NewTimer(time.Until(stepDeadline))
	select {
	case <-waited:
		threadTimer.Stop()
	case <-threadTimer.C:
		slog.Warn("a preparation thread was still running when preparation failed", "step", step)
	}
	return zero, preparationStopFailed{Value: core.WorkerHarnessStartupFailure{
		Message: message, NoSpace: new(core.IsNoSpace(failure)),
	}}
}

// catchPreparationPanic runs preparation, reporting a panic as an error.
func catchPreparationPanic[T any](preparation func() T) (value T, err error) {
	defer func() {
		if payload := recover(); payload != nil {
			p := async.CapturePanic(payload)
			slog.Error("harness preparation panicked", "panic", p.Error(), "stack", p.Stack)
			err = fmt.Errorf("harness preparation panicked: %s", core.CommandThreadPanicMessage(payload))
		}
	}()
	return preparation(), nil
}

// retainChangedEnvironment keeps the explicit entries and those that differ
// from the base environment: only explicit and Mjolnir-generated overrides
// are persisted, never shell exports.
func retainChangedEnvironment(environment, explicit, base map[string]string) {
	for name, value := range environment {
		if _, ok := core.LookupEnvironment(explicit, name); ok {
			continue
		}
		if baseValue, ok := core.LookupEnvironment(base, name); ok && baseValue == value {
			removeEnvKey(environment, name)
		}
	}
}

// initializeLaunchEnvironment merges the target environment under the
// launch environment without the worker's own directives, resolves a
// relative harness home and drops GitHub authentication when the launch has
// none. Startup and an in-place restart share it.
func initializeLaunchEnvironment(config *core.WorkerLaunchConfig, startupDirectory string) {
	// The config owns its maps, as Rust's does; the caller's stay untouched.
	targetEnvironment := make(map[string]string, len(config.TargetEnvironment))
	applyEnvOverrides(targetEnvironment, config.TargetEnvironment)
	config.TargetEnvironment = targetEnvironment
	config.Environment = maps.Clone(config.Environment)
	ConsumeWorkerTelemetry(config)
	environment := launchOverrides(config)
	for _, directive := range append([]string{core.SessionNitroMbxEnv, core.SessionGitConfigIncludePath}, core.JevPrivateEnvironment...) {
		removeEnvKey(environment, directive)
	}
	config.Environment = environment
	resolveRelativeHarnessHome(config, startupDirectory)
	if config.NoGithubCredentials {
		core.RemoveGithubAuthenticationEnvironment(config.Environment)
		core.RemoveGithubAuthenticationEnvironment(config.TargetEnvironment)
	}
}

// harnessGitSandboxRoots is the roots whose Git directories the harness's own
// sandbox profile names.
func harnessGitSandboxRoots(config *core.WorkerLaunchConfig) gitSandboxRoots {
	gitRoots := append([]string{config.Cwd}, config.AdditionalDirectories...)
	return gitSandboxRoots{
		gitRoots:      gitRoots,
		approvedRoots: append(slices.Clone(gitRoots), config.WritableDirectories...),
	}
}

// acpSessionDirectories is acpAdditionalDirectories plus the tool-cache
// directories the session environment names. The ACP launch and the
// harness's own sandbox profile both consume a single captured snapshot from
// resolveSessionDirectories so they cannot disagree.
func acpSessionDirectories(config *core.WorkerLaunchConfig, environment map[string]string) []string {
	return resolveSessionDirectories(config, environment).additional
}

// preparedHarnessEnvironment is what prepareHarnessEnvironment hands the
// launch.
type preparedHarnessEnvironment struct {
	rawLaunch          *checkpoint.PreparedLaunchRecord
	launch             *PreparedHarnessLaunch
	sessionDirectories resolvedSessionDirectories
	// gitSandbox is nil when the harness profile names no Git directories.
	gitSandbox *gitSandboxAccess
	// gitSetup is the launch's Git setup generation, which the holder
	// publishes once the launch is accepted or removes.
	gitSetup                     *gitSetup
	profileRegistration          bool
	managedSubagent              bool
	subagentRole                 *core.SubagentMcpRole
	boundaryMailboxHookAvailable bool
	mailboxDeliveryMode          *core.MailboxDeliveryMode
	projectToolsInstall          *projectToolsInstall
}

// sandbox is what the harness's own sandbox profile is written from. Its
// directories are the ones the ACP session is given, so the two cannot
// disagree.
func (p *preparedHarnessEnvironment) sandbox() gitHarnessSandbox {
	return gitHarnessSandbox{directories: slices.Clone(p.sessionDirectories.additional), git: p.gitSandbox}
}

// profileCapabilities is what a launch's profile configuration registers in
// the harness home.
type profileCapabilities struct {
	managedSubagent bool
	subagentRole    *core.SubagentMcpRole
	reviewTools     bool
}

// Codex's Windows bridge has no direct hook yet, so wake at turn boundaries.
func codexMailboxDeliveryMode(provider *core.CodexProvider) core.MailboxDeliveryMode {
	if runtime.GOOS == "windows" {
		return core.MailboxDeliveryModeTurnBoundary
	}
	return core.MailboxDeliveryModeForCodexProvider(provider)
}

// applyProfileConfiguration runs the profile configurators that write the
// live harness home (Phase B of a staged reload, after the old bridge is
// retired), then links the build cache configuration. baseEnvironment is
// the launch's resolved environment without config's overrides, and sandbox
// what the preparation looked up for the harness's own sandbox: a reload is
// already committed here, so the sandbox profile is written without touching
// the workspace. It returns whether the profile registered Mjolnir's MCP
// servers, whether the boundary mailbox hook is available, and the mailbox
// delivery mode.
func applyProfileConfiguration(
	ctx context.Context,
	root string,
	config *core.WorkerLaunchConfig,
	capabilities profileCapabilities,
	baseEnvironment map[string]string,
	sandbox gitHarnessSandbox,
	status *async.WatchCell[preparationSnapshot],
) (profileRegistration bool, boundaryMailboxHookAvailable bool, mailboxDeliveryMode *core.MailboxDeliveryMode, err error) {
	credentialsEndpoint, credentialsErr := credentialEndpoint(config)

	credentialHome := func() (string, error) {
		if credentialsErr != nil {
			return "", errors.New(credentialsErr.Error())
		}
		return credentialsEndpoint.Home, nil
	}
	managedSubagent := capabilities.managedSubagent
	reviewTools := capabilities.reviewTools
	subagentRole := capabilities.subagentRole
	// Every launch records its `gh` approval where the selected harness
	// reads it, and OpenCode's denials apply in every execution policy.
	{
		budget, err := preparationStep(ctx, root, status, "command-permissions", localPreparationStepTimeout)
		if err != nil {
			return false, false, nil, err
		}
		home, err := credentialHome()
		if err != nil {
			return false, false, nil, err
		}
		sessionID := config.SessionID
		harness := config.Harness
		policy := config.ExecutionPolicy
		// A child, a None choice and a Mjolnir choice all leave delegation to
		// Mjolnir (or to nobody), so OpenCode's own `subagent` tool goes.
		denials := openCodeDenials{nativeSubagent: config.Subagents.SuppressesNative()}
		nativeExplicitEnvironment := maps.Clone(config.Environment)
		environment := maps.Clone(baseEnvironment)
		if environment == nil {
			environment = map[string]string{}
		}
		applyEnvOverrides(environment, nativeExplicitEnvironment)
		config.Environment, err = boundedBlockingPreparationStep(ctx, &budget, func(stepCtx context.Context) (map[string]string, error) {
			if stepCtx.Err() != nil {
				return nil, errors.New("preparation cancelled before configuring command permissions")
			}
			if err := configureNativeRules(root, sessionID, home, harness, policy, denials, environment); err != nil {
				return nil, err
			}
			retainChangedEnvironment(environment, nativeExplicitEnvironment, baseEnvironment)
			return environment, nil
		})
		if err != nil {
			return false, false, nil, err
		}
	}

	linkCache := func() error {
		cacheEnvironment := maps.Clone(baseEnvironment)
		if cacheEnvironment == nil {
			cacheEnvironment = map[string]string{}
		}
		applyEnvOverrides(cacheEnvironment, config.Environment)
		return linkBuildCacheConfiguration(ctx, cacheEnvironment)
	}

	switch {
	case config.Harness == core.HarnessKindCodex:
		budget, err := preparationStep(ctx, root, status, "subagent-profile", localPreparationStepTimeout)
		if err != nil {
			return false, false, nil, err
		}
		home, err := credentialHome()
		if err != nil {
			return false, false, nil, err
		}
		sessionID := config.SessionID
		environment := maps.Clone(config.Environment)
		policy := config.ExecutionPolicy
		subtleSubagents := config.SubtleSubagents
		var codexSandbox *gitHarnessSandbox
		if runtime.GOOS != "windows" {
			codexSandbox = &sandbox
		}
		githubSubscribe := config.GithubSubscribe
		type codexProfile struct {
			registered  bool
			environment map[string]string
			mode        core.MailboxDeliveryMode
		}
		configured, err := boundedBlockingPreparationStep(ctx, &budget, func(stepCtx context.Context) (codexProfile, error) {
			if stepCtx.Err() != nil {
				return codexProfile{}, errors.New("preparation cancelled before configuring the Codex profile")
			}
			registered, err := configureCodexProfile(root, sessionID, home, environment, subagentRole, policy, subtleSubagents, reviewTools, managedSubagent, codexSandbox, githubSubscribe)
			if err != nil {
				return codexProfile{}, err
			}
			// The staged home holds the configuration Codex runs with,
			// overlay included. An unreadable one fails startup here rather
			// than guessing a delivery mode.
			provider, err := core.ReadCodexProvider(home, nil)
			if err != nil {
				return codexProfile{}, fmt.Errorf("resolve the Codex provider for mailbox delivery: %w", err)
			}
			return codexProfile{registered, environment, codexMailboxDeliveryMode(provider)}, nil
		})
		if err != nil {
			return false, false, nil, err
		}
		config.Environment = configured.environment
		mailboxDeliveryMode = &configured.mode
		profileRegistration = configured.registered
	case config.Harness == core.HarnessKindClaude:
		budget, err := preparationStep(ctx, root, status, "harness-profile", localPreparationStepTimeout)
		if err != nil {
			return false, false, nil, err
		}
		home, err := credentialHome()
		if err != nil {
			return false, false, nil, err
		}
		sessionID := config.SessionID
		oracle, orchestratorsEnabled := config.Oracle, config.OrchestratorsEnabled
		subtleSubagents := config.SubtleSubagents
		extraMCPServers := slices.Clone(config.McpServers)
		policy := config.ExecutionPolicy
		if managedSubagent {
			// Marketplace refreshes on every child start fetch from Git or
			// HTTP sources; the child's staged plugins are copied from the
			// person's profile, which keeps refreshing them. The same switch
			// stops Claude Code's own updater, which the pinned managed
			// install does not use.
			if _, ok := core.LookupEnvironment(config.Environment, "DISABLE_AUTOUPDATER"); !ok {
				applyEnvOverrides(config.Environment, map[string]string{"DISABLE_AUTOUPDATER": "1"})
			}
			// Claude Code otherwise reminds a child that has gone several
			// steps without text that "the user hasn't heard from you",
			// prompting status messages nobody reads; the parent sees only
			// the child's report.
			if _, ok := core.LookupEnvironment(config.Environment, "CLAUDE_CODE_SILENT_TURN_REMINDER"); !ok {
				applyEnvOverrides(config.Environment, map[string]string{"CLAUDE_CODE_SILENT_TURN_REMINDER": "false"})
			}
		}
		// Use the same account-home choice as the rest of the worker. Windows
		// Claude reads USERPROFILE even when HOME names another directory.
		mergedEnvironment := maps.Clone(baseEnvironment)
		if mergedEnvironment == nil {
			mergedEnvironment = map[string]string{}
		}
		applyEnvOverrides(mergedEnvironment, config.Environment)
		var userHome *string
		if resolved, ok := homeFromEnvironment(mergedEnvironment); ok {
			userHome = &resolved
		}
		githubSubscribe := config.GithubSubscribe
		type claudeProfile struct {
			registered           bool
			mailboxHookAvailable bool
		}
		configured, err := boundedBlockingPreparationStep(ctx, &budget, func(stepCtx context.Context) (claudeProfile, error) {
			if stepCtx.Err() != nil {
				return claudeProfile{}, errors.New("preparation cancelled before configuring the Claude profile")
			}
			registered, err := configureClaudeSubagentMCPWithGithub(root, sessionID, home, subagentRole, oracle, orchestratorsEnabled, subtleSubagents, reviewTools, githubSubscribe)
			if err != nil {
				return claudeProfile{}, err
			}
			if err := configureExtraMCPProfile(root, sessionID, home, core.HarnessKindClaude, extraMCPServers); err != nil {
				return claudeProfile{}, err
			}
			mailboxHookAvailable, err := configureClaudeMailboxHook(root, sessionID, home)
			if err != nil {
				return claudeProfile{}, err
			}
			if err := excludeDefaultClaudeInstructions(root, sessionID, home, userHome); err != nil {
				return claudeProfile{}, err
			}
			if err := configureClaudeSettings(root, sessionID, home, managedSubagent); err != nil {
				return claudeProfile{}, err
			}
			if runtime.GOOS != "windows" {
				if err := configureClaudeGitSandbox(root, sessionID, home, policy, sandbox.git); err != nil {
					return claudeProfile{}, err
				}
			}
			return claudeProfile{registered, mailboxHookAvailable}, nil
		})
		if err != nil {
			return false, false, nil, fmt.Errorf("prepare Claude profile: %w", err)
		}
		boundaryMailboxHookAvailable = configured.mailboxHookAvailable
		profileRegistration = configured.registered
	case config.Harness == core.HarnessKindAntigravity:
		budget, err := preparationStep(ctx, root, status, "harness-profile", localPreparationStepTimeout)
		if err != nil {
			return false, false, nil, err
		}
		home, err := credentialHome()
		if err != nil {
			return false, false, nil, err
		}
		sessionID := config.SessionID
		available, err := boundedBlockingPreparationStep(ctx, &budget, func(stepCtx context.Context) (bool, error) {
			if stepCtx.Err() != nil {
				return false, errors.New("preparation cancelled before configuring the Antigravity profile")
			}
			return configureAntigravityMailboxHook(root, sessionID, home)
		})
		if err != nil {
			return false, false, nil, fmt.Errorf("prepare Antigravity profile: %w", err)
		}
		boundaryMailboxHookAvailable = available
		mode := core.MailboxDeliveryModeTurnBoundary
		if available {
			mode = core.MailboxDeliveryModeToolBoundary
		}
		mailboxDeliveryMode = &mode
		// Antigravity receives its MCP servers through ACP.
		profileRegistration = false
	case config.Harness == core.HarnessKindOpenCode:
		budget, err := preparationStep(ctx, root, status, "mailbox-plugin", localPreparationStepTimeout)
		if err != nil {
			return false, false, nil, err
		}
		environment := maps.Clone(config.Environment)
		// Under configured approvals the Mjolnir guardian answers OpenCode's
		// permission requests, and its hook makes OpenCode ask.
		var guardianRoots []string
		if config.ExecutionPolicy == core.ExecutionPolicyConfiguredApprovals {
			guardianRoots = append([]string{config.Cwd}, config.AdditionalDirectories...)
			guardianRoots = append(guardianRoots, config.WritableDirectories...)
		}
		config.Environment, err = boundedBlockingPreparationStep(ctx, &budget, func(stepCtx context.Context) (map[string]string, error) {
			if stepCtx.Err() != nil {
				return nil, errors.New("preparation cancelled before configuring the OpenCode mailbox plugin")
			}
			if err := configureOpencodeMailboxHook(root, environment); err != nil {
				return nil, err
			}
			if guardianRoots != nil {
				if err := configureOpencodeGuardian(root, guardianRoots, environment); err != nil {
					return nil, err
				}
			}
			return environment, nil
		})
		if err != nil {
			return false, false, nil, err
		}
		// OpenCode receives its MCP servers through ACP.
		profileRegistration = false
	case config.Harness == core.HarnessKindKimi:
		budget, err := preparationStep(ctx, root, status, "harness-profile", localPreparationStepTimeout)
		if err != nil {
			return false, false, nil, err
		}
		home, err := credentialHome()
		if err != nil {
			return false, false, nil, err
		}
		if privateStagedHome(root, config.SessionID, home) {
			sessionID := config.SessionID
			extraMCPServers := slices.Clone(config.McpServers)
			if _, err := boundedBlockingPreparationStep(ctx, &budget, func(stepCtx context.Context) (struct{}, error) {
				if stepCtx.Err() != nil {
					return struct{}{}, errors.New("preparation cancelled before configuring the Kimi profile")
				}
				return struct{}{}, configureExtraMCPProfile(root, sessionID, home, core.HarnessKindKimi, extraMCPServers)
			}); err != nil {
				return false, false, nil, err
			}
		}
		profileRegistration = false
	case config.Harness == core.HarnessKindDsh:
		budget, err := preparationStep(ctx, root, status, "harness-profile", localPreparationStepTimeout)
		if err != nil {
			return false, false, nil, err
		}
		home, err := credentialHome()
		if err != nil {
			return false, false, nil, err
		}
		sessionID := config.SessionID
		suppressNative := config.Subagents.SuppressesNative()
		if _, err := boundedBlockingPreparationStep(ctx, &budget, func(stepCtx context.Context) (struct{}, error) {
			if stepCtx.Err() != nil {
				return struct{}{}, errors.New("preparation cancelled before configuring the DSH profile")
			}
			return struct{}{}, configureDshHomePatch(root, sessionID, home, suppressNative, subagentRole)
		}); err != nil {
			return false, false, nil, fmt.Errorf("prepare DSH profile: %w", err)
		}
		// DSH receives its MCP servers through ACP.
		profileRegistration = false
	case config.Harness == core.HarnessKindMcode:
		budget, err := preparationStep(ctx, root, status, "harness-profile", localPreparationStepTimeout)
		if err != nil {
			return false, false, nil, err
		}
		home, err := credentialHome()
		if err != nil {
			return false, false, nil, err
		}
		sessionID := config.SessionID
		suppressNative := config.Subagents.SuppressesNative()
		if _, err := boundedBlockingPreparationStep(ctx, &budget, func(stepCtx context.Context) (struct{}, error) {
			if stepCtx.Err() != nil {
				return struct{}{}, errors.New("preparation cancelled before configuring the mcode profile")
			}
			return struct{}{}, configureMcodeNativeSubagents(root, sessionID, home, suppressNative)
		}); err != nil {
			return false, false, nil, fmt.Errorf("prepare mcode profile: %w", err)
		}
		profileRegistration = false
	}
	if err := linkCache(); err != nil {
		return false, false, nil, err
	}
	return profileRegistration, boundaryMailboxHookAvailable, mailboxDeliveryMode, nil
}

// applyProfileEnvironmentDelta carries what the profile configurators
// changed in config's environment (since before) into a prepared launch's
// environment and its supervisor spec, and keeps the excluded variables out
// of both.
func applyProfileEnvironmentDelta(config *core.WorkerLaunchConfig, before map[string]string, environment map[string]string, spec *AcpSupervisorSpec) {
	if spec.Environment == nil {
		spec.Environment = map[string]string{}
	}
	for name := range before {
		if _, ok := core.LookupEnvironment(config.Environment, name); !ok {
			removeEnvKey(environment, name)
			removeEnvKey(spec.Environment, name)
		}
	}
	for name, value := range config.Environment {
		if previous, ok := core.LookupEnvironment(before, name); !ok || previous != value {
			applyEnvOverrides(environment, map[string]string{name: value})
			applyEnvOverrides(spec.Environment, map[string]string{name: value})
		}
	}
	for _, name := range append(slices.Clone(config.ExcludedEnvironment), core.JevPrivateEnvironment...) {
		removeEnvKey(environment, name)
		removeEnvKey(spec.Environment, name)
	}
}

// prepareHarnessEnvironment builds the process environment and its
// worker-owned files for every primary harness launch (status non-nil at
// worker startup): the private preparation, then the profile configurators.
// ctx is the preparation's cancellation token. The returned launch owns its
// runtime leases.
func prepareHarnessEnvironment(
	ctx context.Context,
	root string,
	config *core.WorkerLaunchConfig,
	relay *RelayCell,
	status *async.WatchCell[preparationSnapshot],
	recordLaunchBaseline bool,
) (*preparedHarnessEnvironment, error) {
	prepared, err := prepareHarnessPrivate(ctx, root, config, relay, status, recordLaunchBaseline)
	if err != nil {
		return nil, err
	}
	before := maps.Clone(config.Environment)
	registered, boundary, mailbox, err := applyProfileConfiguration(ctx, root, config, profileCapabilities{
		managedSubagent: prepared.managedSubagent,
		subagentRole:    prepared.subagentRole,
		reviewTools:     config.ReviewTools(),
	}, prepared.launch.environment, prepared.sandbox(), status)
	if err != nil {
		// Rust drops the prepared launch: its leases and Git setup go.
		prepared.launch.Release()
		if prepared.gitSetup != nil {
			prepared.gitSetup.remove()
		}
		return nil, err
	}
	applyProfileEnvironmentDelta(config, before, prepared.launch.environment, &prepared.launch.Spec)
	prepared.profileRegistration = registered
	prepared.boundaryMailboxHookAvailable = boundary
	prepared.mailboxDeliveryMode = mailbox
	return prepared, nil
}

// prepareHarnessPrivate is the part of a harness launch's preparation that
// writes nothing into the live profile home or worker root files a running
// harness reads (Phase A of a staged reload): the environment, the Git setup
// generation, and the resolved harness launch. The profile configurators run
// afterwards, in applyProfileConfiguration. ctx is the preparation's
// cancellation token. The returned launch owns its runtime leases.
func prepareHarnessPrivate(
	ctx context.Context,
	root string,
	config *core.WorkerLaunchConfig,
	relay *RelayCell,
	status *async.WatchCell[preparationSnapshot],
	recordLaunchBaseline bool,
) (*preparedHarnessEnvironment, error) {
	return prepareHarnessPrivateWith(ctx, root, config, relay, status, recordLaunchBaseline, launchPreparationReads())
}

// harnessPreparationReads is the parts of a harness preparation a test
// replaces: it shortens a step's limit, or stalls a lookup.
type harnessPreparationReads struct {
	loginTimeout       time.Duration
	sessionDirectories func(*core.WorkerLaunchConfig, map[string]string) resolvedSessionDirectories
	// workspaceTimeout limits each step that reads the workspace.
	workspaceTimeout time.Duration
	stat             func(string) (os.FileInfo, error)
	readFile         func(string) ([]byte, error)
	gitSandbox       gitSandboxLookup
	sessionKeep      sessionKeepLookup
	// git runs the Git commands of a step until ctx ends.
	git func(ctx context.Context) checkpoint.GitCommandRunner
}

// launchPreparationReads is what every launch prepares with.
func launchPreparationReads() harnessPreparationReads {
	return harnessPreparationReads{
		loginTimeout:       localPreparationStepTimeout,
		sessionDirectories: resolveSessionDirectories,
		workspaceTimeout:   localPreparationStepTimeout,
		stat:               os.Stat,
		readFile:           os.ReadFile,
		gitSandbox:         resolveGitSandboxAccess,
		sessionKeep:        core.PlanSessionKeepDir,
		git: func(ctx context.Context) checkpoint.GitCommandRunner {
			return checkpoint.SystemGit{Context: ctx}
		},
	}
}

// SessionOpened persists the native ID before the harness can fail during
// configuration. Only a complete journal can prove this is still the first
// launch. The controller's startup probe does not acknowledge events. A
// pruned or transferred history may hide even an empty configuration.
func beforeFirstConfiguration(ctx context.Context, relay *RelayCell) (bool, error) {
	// Most attempts still have their entire journal in the hot window.
	configured := func(events []core.RelayEvent) bool {
		for _, event := range events {
			if _, ok := event.Observation.(core.RelayObservationSessionConfigured); ok {
				return true
			}
		}
		return false
	}
	type history struct {
		established   bool
		replayThrough uint64
	}
	prior := RelayReadValue(relay, func(r *DurableRelay) history {
		if r.snapshot.RetainedThrough() != 0 || r.NewestAcceptedWorkOrdinal() != 0 || len(r.snapshot.ConfigOptions) != 0 {
			return history{established: true}
		}
		if uint64(len(r.hotEvents)) == r.LatestOrdinal() {
			return history{established: configured(r.hotEvents)}
		}
		return history{replayThrough: r.LatestOrdinal()}
	})
	if prior.established {
		return false, nil
	}
	// A configuration older than the hot window still counts. Read one
	// page per writer visit and decode off the writer, as for attach.
	ordinal, digest := uint64(0), core.RelayEventGenesisDigest
	for ordinal < prior.replayThrough {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		raw, err := RelayReadResult(relay, func(r *DurableRelay) (relayRawOutboxPage, error) {
			return r.db.readRawOutboxPageFor(ordinal, digest, r.snapshot.RetainedThrough(), r.snapshot.RetainedDigest(), core.RelayReplayByteBudget)
		})
		if err != nil {
			return false, err
		}
		page, err := raw.decode(ordinal, digest)
		if err != nil || configured(page.events) {
			return false, err
		}
		ordinal, digest = page.throughOrdinal, page.throughDigest
	}
	return true, nil
}

// prepareRawLaunchBase captures the checkout before preparation changes it.
// Only the coordinator of a configured harness may publish the result.
func prepareRawLaunchBase(ctx context.Context, root string, config *core.WorkerLaunchConfig, relay *RelayCell, status *async.WatchCell[preparationSnapshot], reads harnessPreparationReads) (*checkpoint.PreparedLaunchRecord, error) {
	budget, err := preparationStep(ctx, root, status, "raw-launch-record", localPreparationStepTimeout)
	if err != nil {
		return nil, err
	}
	cwd, sessionID := config.Cwd, config.SessionID
	return boundedBlockingPreparationStep(ctx, &budget, func(stepCtx context.Context) (*checkpoint.PreparedLaunchRecord, error) {
		if err := stepCtx.Err(); err != nil {
			return nil, err
		}
		first, err := beforeFirstConfiguration(stepCtx, relay)
		if err != nil {
			slog.Warn("could not confirm raw launch history; continuing without baseline", "session_id", sessionID, "error", err)
			return nil, nil
		}
		if !first {
			return nil, nil
		}
		git := reads.git(stepCtx)
		_, repository, err := workerreview.RepositoryRoot(git, cwd)
		if (err == nil && !repository) || errors.Is(err, exec.ErrNotFound) {
			return nil, nil
		}
		var record *checkpoint.PreparedLaunchRecord
		if err == nil {
			record, err = checkpoint.PrepareLaunchRecord(git, cwd, sessionID)
		}
		if stepCtx.Err() != nil {
			return nil, stepCtx.Err()
		}
		if err != nil {
			// Without a record, capture keeps all local refs and stashes
			// and diff refuses for want of a base.
			slog.Warn("could not capture raw launch baseline; continuing without baseline",
				"session_id", sessionID, "cwd", cwd, "error", err)
		}
		return record, nil
	})
}

// prepareHarnessPrivateWith is prepareHarnessPrivate with reads supplied.
func prepareHarnessPrivateWith(
	ctx context.Context,
	root string,
	config *core.WorkerLaunchConfig,
	relay *RelayCell,
	status *async.WatchCell[preparationSnapshot],
	recordLaunchBaseline bool,
	reads harnessPreparationReads,
) (_ *preparedHarnessEnvironment, err error) {
	// setup is the launch's Git setup generation while this function holds
	// it. Every exit but the successful return, which hands it to the
	// prepared launch and clears it, removes it, a panic included (Rust: the
	// TempDir dropped with the error or on unwind).
	var setup *gitSetup
	defer func() {
		if setup != nil {
			setup.remove()
		}
	}()
	config.Environment = maps.Clone(config.Environment)
	if config.Environment == nil {
		config.Environment = map[string]string{}
	}
	projectToolsRoots, err := projectToolsTakeRoots(config.Environment)
	if err != nil {
		return nil, err
	}
	managedSubagent := config.IsManagedSubagent()
	credentialsEndpoint, credentialsErr := credentialEndpoint(config)
	var subagentRole *core.SubagentMcpRole
	if role, ok := config.SubagentMCPRole(); ok {
		subagentRole = &role
	}
	loginBudget, err := preparationStep(ctx, root, status, "login-resolve", reads.loginTimeout)
	if err != nil {
		return nil, err
	}
	// Keep non-Podman Git includes pinned to the worker's original home.
	// Podman supplies its provisioned config path separately because root
	// worker processes can have HOME=/root.
	var workerHome *string
	if home, ok := homeFromProcess(); ok {
		workerHome = &home
	}
	baseEnvironment, err := boundedPreparationStep(ctx, &loginBudget, func(ctx context.Context) (map[string]string, error) {
		resolveCtx, stop := context.WithTimeout(ctx, 10*time.Second)
		defer stop()
		environment, err := resolveLoginEnvironment(resolveCtx)
		if err != nil && errors.Is(resolveCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
			return nil, errors.New("login environment resolution exceeded its 10-second bound: deadline has elapsed")
		}
		return environment, err
	})
	if err != nil {
		return nil, err
	}
	if config.Harness == core.HarnessKindOpenCode {
		// Retained launch files can predate the explicit OpenCode config pin.
		endpoint, err := credentialEndpoint(config)
		if err != nil {
			return nil, errors.New(err.Error())
		}
		config.Harness.ConfigureStagedHomeEnvironment(endpoint.Home, config.Environment)
	}
	sessionEnvironment := maps.Clone(baseEnvironment)
	if sessionEnvironment == nil {
		sessionEnvironment = map[string]string{}
	}
	rawLaunch, _ := core.LookupEnvironment(config.Environment, core.SessionRawLaunchRecordEnv)
	recordRawLaunch := rawLaunch == "1"
	applyEnvOverrides(sessionEnvironment, config.Environment)
	for _, name := range []string{core.SessionGitConfigIncludePath, core.SessionManagedSubagentEnv, core.SessionRawLaunchRecordEnv, core.SessionMessageMCPEnv, core.SessionProjectToolsRoots} {
		removeEnvKey(sessionEnvironment, name)
	}
	if err := restoreMbxLauncher(root, workerHome, sessionEnvironment); err != nil {
		return nil, err
	}
	noGithubCredentials := config.NoGithubCredentials
	config.ExcludedEnvironment = gitConfigExclusions(config.ExcludedEnvironment, sessionEnvironment)
	if noGithubCredentials {
		config.ExcludedEnvironment = credentialFreeExclusions(config.ExcludedEnvironment)
	}
	var gitConfigInclude *string
	if include, ok := core.LookupEnvironment(config.TargetEnvironment, core.SessionGitConfigIncludePath); ok {
		gitConfigInclude = &include
	}
	explicitEnvironment := maps.Clone(config.Environment)
	removeEnvKey(explicitEnvironment, core.SessionManagedSubagentEnv)
	removeEnvKey(explicitEnvironment, core.SessionRawLaunchRecordEnv)
	removeEnvKey(explicitEnvironment, core.SessionMessageMCPEnv)
	// Credential sync installs the session's slopcop login in its harness
	// home.
	slopcopEndpoint, slopcopErr := credentialsEndpoint, credentialsErr
	restoreConfigHome := config.Harness.HomeEnv() == "XDG_CONFIG_HOME"
	var personConfigHome *string
	if value, ok := core.LookupEnvironment(baseEnvironment, "XDG_CONFIG_HOME"); ok {
		personConfigHome = &value
	}
	initialLaunch := status != nil
	type launcherRequest struct {
		bin   string
		names []string
	}
	var launchers []launcherRequest
	gitSetupHandoff := newStepHandoff((*gitSetup).remove)
	// The step owns the environment it edits (Rust moves it into the
	// closure): a cancelled preparation assigns sessionEnvironment while the
	// step it stopped waiting for may still be reading it.
	gitEnvironment := sessionEnvironment
	sessionEnvironment, err = boundedBlockingPreparationStep(ctx, &loginBudget, func(stepCtx context.Context) (_ map[string]string, err error) {
		if stepCtx.Err() != nil {
			return nil, errors.New("preparation cancelled before resolving Git credentials")
		}
		setup, err := newGitSetup(root)
		if err != nil {
			return nil, err
		}
		// This writer owns its generation until it finishes, even if
		// preparation stopped waiting for it.
		defer func() {
			if err != nil {
				setup.remove()
			} else {
				gitSetupHandoff.deliver(setup)
			}
		}()
		install := launcherInstaller(installLaunchers)
		if sessionLaunchersArePrograms {
			install = func(bin string, names ...string) error {
				launchers = append(launchers, launcherRequest{bin: bin, names: slices.Clone(names)})
				return nil
			}
		}
		tokenPath := filepath.Join(root, "github-token")
		if err := configureGitSetupWithInstaller(stepCtx, setup.path, tokenPath, gitEnvironment, workerHome, gitConfigInclude, noGithubCredentials, install); err != nil {
			return nil, err
		}
		if initialLaunch && noGithubCredentials {
			// There is no running harness to protect on worker startup. A
			// restart can remove this token only after its reload succeeds.
			if err := core.RemoveGithubToken(tokenPath); err != nil {
				return nil, err
			}
		}
		if slopcopErr != nil {
			slog.Warn("slopcop wrapper not installed", "error", slopcopErr)
		} else if err := configureSlopcopCLI(setup.path, filepath.Join(slopcopEndpoint.Home, core.LoginFile), restoreConfigHome, personConfigHome, install); err != nil {
			return nil, err
		}
		retainChangedEnvironment(gitEnvironment, explicitEnvironment, baseEnvironment)
		return gitEnvironment, nil
	})
	if err != nil {
		gitSetupHandoff.abandon()
		return nil, err
	}
	setup, _ = gitSetupHandoff.take()
	if sessionLaunchersArePrograms {
		// Only store work waits without a deadline. The setup remains owned by
		// its writer until installation finishes or cancellation releases it.
		launcherBudget, err := preparationStep(ctx, root, status, "launcher-preparation", 0)
		if err != nil {
			return nil, err
		}
		launcherHandoff := newStepHandoff((*gitSetup).remove)
		storePath := config.WindowsWorkerStore
		ownedSetup := setup
		setup = nil
		_, err = boundedBlockingPreparationStep(ctx, &launcherBudget, func(stepCtx context.Context) (_ struct{}, err error) {
			defer func() {
				if err != nil {
					ownedSetup.remove()
				} else {
					launcherHandoff.deliver(ownedSetup)
				}
			}()
			if err := stepCtx.Err(); err != nil {
				return struct{}{}, err
			}
			install, err := sessionLauncherInstaller(stepCtx, root, storePath, ownedSetup)
			if err != nil {
				return struct{}{}, err
			}
			for _, request := range launchers {
				if err := install(request.bin, request.names...); err != nil {
					return struct{}{}, err
				}
			}
			return struct{}{}, nil
		})
		if err != nil {
			launcherHandoff.abandon()
			return nil, err
		}
		setup, _ = launcherHandoff.take()
	}
	// Persist only explicit and Mjolnir-generated overrides, never shell
	// exports.
	config.Environment = maps.Clone(sessionEnvironment)
	config.ExcludedEnvironment = sessionGitConfigExclusions(config.ExcludedEnvironment, config.Environment)

	recordNotice := func(notice l10n.Message) error {
		var err error
		relay.Write(func(guard *DurableRelay) {
			// The line carries its words, so each reader sees it in their
			// language.
			_, err = guard.RecordObservation(core.RelayObservationNotice{Message: notice.English(), Words: &notice})
		})
		return err
	}
	writableBudget, err := preparationStep(ctx, root, status, "writable-directories", reads.workspaceTimeout)
	if err != nil {
		return nil, err
	}
	checked := config.WritableDirectories
	if !needsGitSandbox(config.Harness, config.ExecutionPolicy) {
		// Later steps also read the additional directories. A missing one is no
		// failure; one that does not answer stops the launch here. The
		// git-sandbox steps read them themselves.
		checked = slices.Concat(checked, config.AdditionalDirectories)
	}
	found, err := areDirectories(ctx, &writableBudget, checked, reads.stat)
	if err != nil {
		if ctx.Err() != nil {
			return nil, err
		}
		return nil, fmt.Errorf("%w. Make sure its file system responds, or remove it from the runtime's writable directories in Settings if it is listed there, then start the session again", err)
	}
	// An adapter can refuse a whole session over one additional directory that
	// does not exist (#1939).
	var existing, missing []string
	for index, directory := range config.WritableDirectories {
		if found[index] {
			existing = append(existing, directory)
		} else {
			missing = append(missing, directory)
		}
	}
	config.WritableDirectories = existing
	if len(missing) != 0 {
		notice := l10n.CountMsg(len(missing),
			"This writable directory is not available on the session's machine, so the agent was not given it: %s",
			"These writable directories are not available on the session's machine, so the agent was not given them: %s",
			strings.Join(missing, ", "))
		if err := recordNotice(notice); err != nil {
			return nil, err
		}
	}
	var launchRecord *checkpoint.PreparedLaunchRecord
	if recordRawLaunch && recordLaunchBaseline && config.NativeSessionID == nil {
		launchRecord, err = prepareRawLaunchBase(ctx, root, config, relay, status, reads)
		if err != nil {
			return nil, err
		}
	}

	// The harness profile names the session's Git directories. They are looked
	// up here, before any step writes in the workspace and before a reload
	// commits, so a file system that does not answer stops the launch while it
	// holds nothing and a reload leaves the running harness alone.
	var gitSandbox *gitSandboxAccess
	if needsGitSandbox(config.Harness, config.ExecutionPolicy) {
		passes := gitSandboxPasses{
			begin: func(step string) (preparationStepBudget, error) {
				return preparationStep(ctx, root, status, step, reads.workspaceTimeout)
			},
			reading: func(string) {},
		}
		gitSandbox, err = reads.gitSandbox(ctx, passes, config.Harness, harnessGitSandboxRoots(config))
		if err != nil {
			return nil, err
		}
		if len(gitSandbox.incomplete) != 0 {
			gitBudget, err := passes.begin("git-sandbox-directories")
			if err != nil {
				return nil, err
			}
			if _, err := boundedBlockingPreparationStep(ctx, &gitBudget, func(stepCtx context.Context) (struct{}, error) {
				if stepCtx.Err() != nil {
					return struct{}{}, errors.New("preparation cancelled before creating the missing Git directories")
				}
				gitSandbox.createAdminDirs()
				return struct{}{}, nil
			}); err != nil {
				return nil, err
			}
		}
	}

	// The first step that uses the working directory under every harness and
	// policy, so the later ones run only once it has answered.
	if err := prepareSessionKeep(ctx, root, config, status, reads); err != nil {
		return nil, err
	}

	if status != nil {
		notices, err := prepareReviewGate(ctx, root, config, status, reads)
		if err != nil {
			return nil, err
		}
		if len(notices) != 0 {
			budget, err := preparationStep(ctx, root, status, "review-gate-notices", reads.workspaceTimeout)
			if err != nil {
				return nil, err
			}
			if _, err := boundedBlockingPreparationStep(ctx, &budget, func(stepCtx context.Context) (struct{}, error) {
				if stepCtx.Err() != nil {
					return struct{}{}, stepCtx.Err()
				}
				return RelayWriteResult(relay, func(guard *DurableRelay) (struct{}, error) {
					for _, message := range notices {
						if _, err := guard.RecordObservation(core.RelayWarningOf(message)); err != nil {
							return struct{}{}, err
						}
					}
					return struct{}{}, nil
				})
			}); err != nil {
				return nil, err
			}
		}
	}

	projectToolsApplied := false
	var projectToolsPlanned *projectToolsInstall
	if projectToolsRoots != nil {
		projectToolsApplied, projectToolsPlanned, err = prepareProjectTools(ctx, root, *projectToolsRoots, config, baseEnvironment, status, relay, reads)
		if err != nil {
			return nil, err
		}
	}

	harnessBudget, err := preparationStep(ctx, root, status, "harness-resolve", 20*time.Minute)
	if err != nil {
		return nil, err
	}
	// The step's writer owns the setup until it finishes, even if
	// preparation stopped waiting for it.
	freezing := setup
	setup = nil
	freezeHandoff := newStepHandoff((*gitSetup).remove)
	preparedHarness, err := boundedPreparationStep(ctx, &harnessBudget, func(ctx context.Context) (*PreparedHarnessLaunch, error) {
		defer freezeHandoff.deliver(freezing)
		prepared, err := PrepareHarnessLaunch(ctx, config.Harness, config.HarnessRuntime, config.ExecutionPolicy, primarySupervisorSpec(config))
		if err != nil {
			return nil, err
		}
		prepared.setDecisionGrant(subagentRole)
		if err := freezeNodeEntrypoints(ctx, freezing.path, prepared); err != nil {
			prepared.Release()
			return nil, err
		}
		return prepared, nil
	})
	if err != nil {
		freezeHandoff.abandon()
		return nil, err
	}
	setup, _ = freezeHandoff.take()
	for _, notice := range preparedHarness.notices {
		if err := recordNotice(notice); err != nil {
			preparedHarness.Release()
			return nil, err
		}
	}
	if projectToolsRoots != nil && projectToolsApplied {
		if err := projectToolsApplyEnvironment(preparedHarness.environment, *projectToolsRoots, nil); err != nil {
			var recordErr error
			relay.Write(func(guard *DurableRelay) {
				_, recordErr = guard.RecordObservation(core.RelayObservationNotice{
					Message: fmt.Sprintf("Project tools environment could not be applied: %s. The session will continue.", err),
				})
			})
			if recordErr != nil {
				preparedHarness.Release()
				return nil, recordErr
			}
		}
		// Managed bridge preparation can prepend its own Node bin directory.
		// Restore the same session tool environment before launching the
		// bridge.
		if preparedHarness.Spec.Environment == nil {
			preparedHarness.Spec.Environment = map[string]string{}
		}
		applyEnvOverrides(preparedHarness.Spec.Environment, preparedHarness.environment)
	}
	dirBudget, err := preparationStep(ctx, root, status, "session-directories", localPreparationStepTimeout)
	if err != nil {
		preparedHarness.Release()
		return nil, err
	}
	sessionDirectories, err := boundedSessionDirectories(ctx, &dirBudget, config, preparedHarness.environment, reads.sessionDirectories)
	if err != nil {
		preparedHarness.Release()
		return nil, err
	}
	accepted := setup
	setup = nil
	return &preparedHarnessEnvironment{
		rawLaunch:           launchRecord,
		launch:              preparedHarness,
		sessionDirectories:  sessionDirectories,
		gitSandbox:          gitSandbox,
		gitSetup:            accepted,
		managedSubagent:     managedSubagent,
		subagentRole:        subagentRole,
		projectToolsInstall: projectToolsPlanned,
	}, nil
}

// boundedSessionDirectories resolves a launch's directories within the step's
// budget. Past it the launch goes on without the host's mbx directories; the
// error is only ever ctx's cancellation. lookup only reads, so it runs outside
// the preparation's thread tracker: one that a stalled file system holds keeps
// neither the preparation gate from the next reload nor a suspend waiting.
// lookup may outlive this call, so it works on its own copies.
func boundedSessionDirectories(
	ctx context.Context,
	budget *preparationStepBudget,
	config *core.WorkerLaunchConfig,
	environment map[string]string,
	lookup func(*core.WorkerLaunchConfig, map[string]string) resolvedSessionDirectories,
) (resolvedSessionDirectories, error) {
	lookupConfig := *config
	lookupConfig.AdditionalDirectories = slices.Clone(config.AdditionalDirectories)
	lookupConfig.WritableDirectories = slices.Clone(config.WritableDirectories)
	if config.ProjectMemory != nil {
		memory := *config.ProjectMemory
		lookupConfig.ProjectMemory = &memory
	}
	lookupEnvironment := maps.Clone(environment)
	lookupCtx, stop := context.WithDeadline(ctx, budget.deadline)
	defer stop()
	directories, err := fileReadOffRuntime(lookupCtx, budget.step, func() (resolvedSessionDirectories, error) {
		return lookup(&lookupConfig, lookupEnvironment), nil
	})
	if ctx.Err() != nil {
		return resolvedSessionDirectories{}, fmt.Errorf("worker preparation step %s cancelled", budget.step)
	}
	if err != nil {
		slog.Warn("could not resolve host mbx storage directories in time; continuing without extra mbx sandbox roots", "error", err)
		return resolveSessionDirectoriesWithHostMbx(config, environment, false), nil
	}
	return directories, nil
}

// boundedWorkspaceRead runs read within the step's budget. read only reads, so,
// as in boundedSessionDirectories, one that a stalled file system holds keeps
// neither the next reload nor a suspend waiting. read tells reading each path
// before it touches it; stuckAt is the one that did not answer in time.
func boundedWorkspaceRead[T any](
	ctx context.Context,
	budget *preparationStepBudget,
	read func(ctx context.Context, reading func(path string)) (T, error),
) (value T, stuckAt string, err error) {
	var current atomic.Pointer[string]
	readCtx, stop := context.WithDeadline(ctx, budget.deadline)
	defer stop()
	value, err = fileReadOffRuntime(readCtx, budget.step, func() (T, error) {
		return read(readCtx, func(path string) { current.Store(&path) })
	})
	if ctx.Err() != nil {
		var none T
		return none, "", fmt.Errorf("worker preparation step %s cancelled", budget.step)
	}
	if path := current.Load(); path != nil && errors.Is(err, context.DeadlineExceeded) {
		stuckAt = *path
	}
	return value, stuckAt, err
}

// directoryRead is what reading one directory gave.
type directoryRead[T any] struct {
	value T
	// stuckAt is the path that did not answer within the step's limit, or empty.
	stuckAt string
	err     error
}

// readDirectories runs read for every directory at the same time, each within
// the whole of the step's budget, so a slow directory neither uses up the time
// of another nor is mistaken for it. The results are in the order of
// directories. A read that a stalled file system holds is left behind, as in
// boundedWorkspaceRead, so read must not change anything its caller can see.
func readDirectories[T any](
	ctx context.Context,
	budget *preparationStepBudget,
	directories []string,
	read func(ctx context.Context, directory string, reading func(path string)) (T, error),
) []directoryRead[T] {
	results := make([]directoryRead[T], len(directories))
	var waiting sync.WaitGroup
	for index, directory := range directories {
		waiting.Go(func() {
			result := &results[index]
			result.value, result.stuckAt, result.err = boundedWorkspaceRead(ctx, budget, func(ctx context.Context, reading func(string)) (T, error) {
				reading(directory)
				return read(ctx, directory, reading)
			})
			if errors.Is(result.err, context.DeadlineExceeded) {
				result.stuckAt = cmp.Or(result.stuckAt, directory)
			}
		})
	}
	waiting.Wait()
	return results
}

// allAnswered is the values of reads, for a step that needs every directory.
// stuckAt names each path that did not answer in time, in the order of reads.
// Any other failure comes first, because waiting longer would not change it.
func allAnswered[T any](reads []directoryRead[T]) (values []T, stuckAt string, err error) {
	var stuck []string
	var late error
	for _, read := range reads {
		switch {
		case read.err == nil:
			values = append(values, read.value)
		case read.stuckAt == "":
			return nil, "", read.err
		default:
			// A directory can be listed more than once.
			if !slices.Contains(stuck, read.stuckAt) {
				stuck = append(stuck, read.stuckAt)
			}
			late = cmp.Or(late, read.err)
		}
	}
	if late != nil {
		return nil, strings.Join(stuck, ", "), late
	}
	return values, "", nil
}

// gitSandboxPasses is how a lookup of Git directories reads the workspace. The
// lookup takes several passes over the directories, because what a later pass
// reads depends on what an earlier one found in all of them. Each pass is a
// step with its own limit, so that a directory that was slow in one pass does
// not shorten the next one for the others.
type gitSandboxPasses struct {
	begin func(step string) (preparationStepBudget, error)
	// reading is told each path before it is read; a test stalls there.
	reading func(path string)
}

// gitSandboxLookup is resolveGitSandboxAccess, or a test's stand-in for it.
type gitSandboxLookup func(ctx context.Context, passes gitSandboxPasses, harness core.HarnessKind, roots gitSandboxRoots) (*gitSandboxAccess, error)

// gitSandboxPass is one pass over directories. When one does not answer the
// launch fails: the session would still be given the directory, so a profile
// written without its Git directories would leave their hooks and configuration
// writable.
func gitSandboxPass[T any](ctx context.Context, passes gitSandboxPasses, step string, directories []string, read func(directory string) T) ([]T, error) {
	budget, err := passes.begin(step)
	if err != nil {
		return nil, err
	}
	values, stuckAt, err := allAnswered(readDirectories(ctx, &budget, directories, func(_ context.Context, directory string, _ func(string)) (T, error) {
		passes.reading(directory)
		return read(directory), nil
	}))
	if stuckAt != "" {
		return nil, fmt.Errorf("the directory %s, or the Git directory it uses, did not respond, so its Git hooks and configuration cannot be protected: %w. Make sure its file system responds, or use a workspace without that directory, then try again", stuckAt, err)
	}
	if err != nil {
		return nil, fmt.Errorf("look up the session's Git directories: %w", err)
	}
	return values, nil
}

// sessionKeepLookup is core.PlanSessionKeepDir, or a test's stand-in for it.
type sessionKeepLookup func(ctx context.Context, cwd, sessionID string, reading func(path string)) (*core.SessionKeepPlan, error)

// prepareSessionKeep creates the session's keep directory in its checkout and
// adds MJ_KEEP_DIR to config's environment. A write that a stalled file system
// holds keeps the preparation gate until it returns. So everything the write
// needs is read first, by a lookup that holds nothing, and a checkout that
// does not answer stops the launch there, before a reload commits. For any
// other failure the launch goes on without MJ_KEEP_DIR: a read-only checkout,
// or a symlinked `.mj` path, must not block the session.
func prepareSessionKeep(ctx context.Context, root string, config *core.WorkerLaunchConfig, status *async.WatchCell[preparationSnapshot], reads harnessPreparationReads) error {
	budget, err := preparationStep(ctx, root, status, "session-keep", reads.workspaceTimeout)
	if err != nil {
		return err
	}
	cwd, sessionID := config.Cwd, config.SessionID
	unavailable := func(err error) {
		slog.Warn("could not prepare the session keep directory; continuing without MJ_KEEP_DIR",
			"session_id", sessionID, "cwd", cwd, "error", err)
	}
	plan, stuckAt, err := boundedWorkspaceRead(ctx, &budget, func(readCtx context.Context, reading func(string)) (*core.SessionKeepPlan, error) {
		plan, err := reads.sessionKeep(readCtx, cwd, sessionID, reading)
		if err != nil && readCtx.Err() == nil {
			unavailable(err)
			return nil, nil
		}
		return plan, err
	})
	switch {
	case stuckAt != "":
		return fmt.Errorf("the session's working directory %s did not respond at %s: %w. Make sure its file system, and that of the Git directory it uses, responds, then try again", cwd, stuckAt, err)
	case err != nil:
		return fmt.Errorf("prepare the session keep directory: %w", err)
	case plan == nil:
		return nil
	}
	environment := maps.Clone(config.Environment)
	installed, err := boundedBlockingPreparationStep(ctx, &budget, func(stepCtx context.Context) (map[string]string, error) {
		if stepCtx.Err() != nil {
			return nil, errors.New("preparation cancelled before preparing the session keep directory")
		}
		if _, err := plan.Install(environment); err != nil {
			unavailable(err)
		}
		return environment, nil
	})
	if err != nil {
		return err
	}
	config.Environment = installed
	return nil
}

// stepHandoff passes what a blocking step produced to the step's caller,
// or, when the caller stopped waiting, back to the goroutine that produced
// it, which discards it once it is done with it (Rust: a value dropped with
// the abandoned closure's result).
type stepHandoff[T any] struct {
	mu        sync.Mutex
	abandoned bool
	value     *T
	discard   func(T)
}

func newStepHandoff[T any](discard func(T)) *stepHandoff[T] {
	return &stepHandoff[T]{discard: discard}
}

// deliver hands value to the caller, or discards it if the caller gave up.
func (h *stepHandoff[T]) deliver(value T) {
	h.mu.Lock()
	if h.abandoned {
		h.mu.Unlock()
		h.discard(value)
		return
	}
	h.value = &value
	h.mu.Unlock()
}

// take is the delivered value; false when nothing was delivered.
func (h *stepHandoff[T]) take() (T, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.value == nil {
		var zero T
		return zero, false
	}
	value := *h.value
	h.value = nil
	return value, true
}

// abandon gives up the value: one already delivered is discarded now, a
// later one by its producer.
func (h *stepHandoff[T]) abandon() {
	h.mu.Lock()
	h.abandoned = true
	value := h.value
	h.value = nil
	h.mu.Unlock()
	if value != nil {
		h.discard(*value)
	}
}

// A successful setup owns live sockets even when its caller stopped waiting.
func boundedACPSetup(ctx context.Context, budget *preparationStepBudget, build func(context.Context) (*preparedAcpSetup, error)) (*preparedAcpSetup, error) {
	handoff := newStepHandoff((*preparedAcpSetup).releaseSockets)
	_, err := boundedBlockingPreparationStep(ctx, budget, func(stepCtx context.Context) (struct{}, error) {
		setup, err := build(stepCtx)
		if err == nil {
			handoff.deliver(setup)
		}
		return struct{}{}, err
	})
	if err != nil {
		handoff.abandon()
		return nil, err
	}
	setup, _ := handoff.take()
	return setup, nil
}

// observesLoginInPreparation reports whether the harness owes authentication
// retries that need the staged login observed before the first prompt: Codex.
// Claude has its own reader, and other harnesses observe in the background.
func observesLoginInPreparation(credentials credentialEndpointResult, harness core.HarnessKind) bool {
	return credentials.err == nil && harness.CopiesOmitRefreshToken() && harness != core.HarnessKindClaude
}

// Observe before the first prompt, without holding the installation lock:
// a stalled read must leave credential requests free to advance the revision.
func prepareLogin(ctx context.Context, root string, status *async.WatchCell[preparationSnapshot], relay *RelayCell, endpoint CredentialEndpoint, read func(core.HarnessKind, string) (core.CredentialSnapshot, []byte, error)) error {
	budget, err := preparationStep(ctx, root, status, "login-observe", localPreparationStepTimeout)
	if err != nil {
		return err
	}
	login := RelayReadValue(relay, func(r *DurableRelay) *ClaudeLoginIdentity { return r.loginIdentity })
	revision, _ := login.snapshot()
	_, err = boundedBlockingPreparationStep(ctx, &budget, func(stepCtx context.Context) (struct{}, error) {
		identity, err := fileReadOffRuntime(stepCtx, "staged login", func() (core.LoginFingerprint, error) {
			snapshot, data, err := read(endpoint.Harness, endpoint.Marker)
			if err != nil || !snapshot.Present {
				return nil, err
			}
			return core.LoginIdentity(endpoint.Harness, data), nil
		})
		if stepCtx.Err() != nil {
			return struct{}{}, stepCtx.Err()
		}
		if err != nil {
			slog.Warn("could not read the session's staged login", "error", err)
		} else {
			login.observeLogin(revision, identity)
		}
		return struct{}{}, nil
	})
	return err
}

// prepareAndStartHarness prepares the session's harness and starts its
// bridge. ctx and cancel are the preparation's cancellation token.
func prepareAndStartHarness(ctx context.Context, cancel context.CancelFunc, setup harnessPreparationSetup, dispatchWakes **dispatchWakeChannel, status *async.WatchCell[preparationSnapshot]) (*runningHarness, error) {
	// The refresh requests are the coordinator's once the bridge starts;
	// until then a failure ends them, as dropping Rust's setup does.
	refreshHandedOff := false
	defer func() {
		if !refreshHandedOff && setup.antigravityRefresh != nil {
			setup.antigravityRefresh.closeReceiver()
		}
	}()
	root := setup.root
	config := setup.config
	relay := setup.relay
	environment, err := prepareHarnessEnvironment(ctx, root, &config, relay, status, true)
	if err != nil {
		return nil, err
	}
	preparedHarness := environment.launch
	profileRegistration := environment.profileRegistration
	managedSubagent := environment.managedSubagent
	subagentRole := environment.subagentRole
	projectToolsPlanned := environment.projectToolsInstall
	// The preparation owns the runtime leases until the running harness
	// takes them; every failure below releases them.
	leasesTaken := false
	defer func() {
		if !leasesTaken {
			preparedHarness.Release()
		}
	}()
	// The Git setup is this function's until the ACP step takes it.
	heldGitSetup := environment.gitSetup
	defer func() {
		if heldGitSetup != nil {
			heldGitSetup.remove()
		}
	}()
	if observesLoginInPreparation(setup.credentials, config.Harness) {
		if err := prepareLogin(ctx, root, status, relay, setup.credentials.endpoint, core.ReadCredentialFile); err != nil {
			return nil, err
		}
	}
	// This write also wakes attached clients to see the observed login.
	{
		relay.Write(func(guard *DurableRelay) {
			guard.SetSteeringDeliveryMode(config.Harness, environment.boundaryMailboxHookAvailable)
			// Recorded before the harness starts, beside the readiness it
			// will be promoted with at configuration: the work-facts scan
			// judges a lazily spawned helper by this launch's install root.
			guard.SetHarnessLaunch(preparedHarness.harnessLaunch())
			if environment.rawLaunch != nil {
				guard.rawLaunch = environment.rawLaunch.WriteIfAbsent
			}
			// Resolved before the harness starts, so no hook can drain earlier.
			if environment.mailboxDeliveryMode != nil {
				guard.SetMailboxDeliveryMode(*environment.mailboxDeliveryMode)
			}
			guard.SetReviewTools(launchSubagentMcpSocket(root, &config, subagentRole, profileRegistration).givesReviewTools(config.Harness))
		})
	}
	var managedCacheRoot *string
	if preparedHarness.managed != nil {
		managedCacheRoot = preparedHarness.managed.CacheRoot
	}

	acpBudget, err := preparationStep(ctx, root, status, "acp-setup", localPreparationStepTimeout)
	if err != nil {
		return nil, err
	}
	acpSetup := acpPreparationSetup{
		dispatchWake:         setup.dispatchWake,
		sharedSubagents:      setup.sharedSubagents,
		root:                 root,
		config:               config,
		sessionEnvironment:   preparedHarness.environment,
		sessionDirectories:   environment.sessionDirectories,
		supervisorSpec:       preparedHarness.Spec,
		gitSetup:             heldGitSetup,
		relay:                relay,
		resumeSession:        setup.resumeSession,
		nativeSessionHistory: setup.nativeSessionHistory,
		profileRegistration:  profileRegistration,
		managedSubagent:      managedSubagent,
		subagentRole:         subagentRole,
		runtime:              core.CurrentRuntime(),
		managedCacheRoot:     managedCacheRoot,
	}
	// The step's writer publishes or removes the setup, even if preparation
	// stopped waiting for it.
	heldGitSetup = nil
	preparedACP, err := boundedACPSetup(ctx, &acpBudget, func(stepCtx context.Context) (*preparedAcpSetup, error) {
		if stepCtx.Err() != nil {
			acpSetup.gitSetup.remove()
			return nil, errors.New("preparation cancelled before ACP setup")
		}
		return buildACPSetup(acpSetup)
	})
	if err != nil {
		return nil, err
	}

	if _, err := preparationStep(ctx, root, status, "bridge-start", localPreparationStepTimeout); err != nil {
		preparedACP.releaseSockets()
		return nil, err
	}
	// This stage only schedules prepared tasks; it performs no filesystem or
	// process I/O and cannot block, so it needs no bound of its own.
	started, err := startBridge(ctx, cancel, preparedACP, setup.antigravityRefresh, relay, dispatchWakes, setup.taskMonitors, setup.capture, core.CurrentRuntime(), status)
	if err != nil {
		preparedACP.releaseSockets()
		return nil, err
	}
	refreshHandedOff = true
	running := started.intoRunning()
	running.suspendProgress = relay.suspendProgress
	leasesTaken = true
	running.managedHarness = preparedHarness.managed
	running.managedNode = preparedHarness.managedNode
	if projectToolsPlanned != nil {
		running.projectTools = backgroundInstallSpawn(projectToolsPlanned, root, relay)
	}
	return running, nil
}

// stopPreparation stops a preparation the worker no longer wants, including
// a harness it started just before the stop.
func stopPreparation(cancel context.CancelFunc, task *core.JoinHandle[preparationOutcome]) {
	cancel()
	outcome, err := task.Join(context.Background())
	if err != nil {
		return
	}
	if started, ok := outcome.(preparationOutcomeStarted); ok {
		shutdownRunningHarness(started.Value)
	}
}

func shutdownRunningHarness(running *runningHarness) {
	running.acpShutdown()
	stopFailedCoordinator(running.eventAbort, running.eventTask)
	if _, err := running.acpTask.Join(context.Background()); err != nil {
		slog.Warn("ACP runtime stopped while cancelling harness preparation", "error", err)
	}
	running.finishAfterBridge()
	running.releaseLeases()
}

// serveTerminalRelay serves a sealed or checkpoint-only relay, which has no
// harness, until a durable failure is reported.
func serveTerminalRelay(ctx context.Context, listener *core.LocalListener, relay *RelayCell, dispatchWake *dispatchWakeChannel, credentials credentialEndpointResult, runtime connectionRuntime, fatal chan<- error, fatalReports <-chan error) error {
	acceptContext, stopAccepting := context.WithCancel(ctx)
	// The server owns its connections, as acceptWorkerClients does: however
	// it returns, every connection is aborted and has exited before it does,
	// so none serves a request or writes the relay afterwards.
	connections, abortConnections := context.WithCancel(context.WithoutCancel(ctx))
	var clients sync.WaitGroup
	accepted := make(chan error, 1)
	acceptDone := make(chan struct{})
	defer func() {
		stopAccepting()
		<-acceptDone
		abortConnections()
		clients.Wait()
	}()
	go func() {
		defer close(acceptDone)
		accepted <- acceptControlConnections(acceptContext, listener, func(stream net.Conn) {
			clients.Go(func() {
				// A sealed session has no ACP runtime left, so compaction
				// cannot be served here.
				if err := serveClientWithMemory(connections, stream, relay, dispatchWake, credentials, runtime, fatal); err != nil && connections.Err() == nil {
					slog.Warn("closed relay proxy client disconnected", "error", err)
				}
			})
		})
	}()
	select {
	case err := <-accepted:
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("accept closed relay proxy: %w", err)
	case report := <-fatalReports:
		return fmt.Errorf("relay durable state became unwritable: %w", report)
	}
}

// connectionRuntime is the live services one relay connection can reach
// beyond the durable relay: everything answered on the connection instead of
// being journaled.
type connectionRuntime struct {
	// sharedSubagents owns the worker's sub-agent socket, which an in-place
	// reload may start after the connection opened.
	sharedSubagents *sharedSubagents
	// antigravityRefresh sends idle reservations' refresh requests to the
	// relay coordinator; nil where no coordinator serves them.
	antigravityRefresh *antigravityRefreshChannel
	// observer looks at the worker's processes for a reservation nobody
	// asked for; nil where none is hosted, which refuses it.
	observer      *WorkObserver
	projectMemory projectMemoryEndpoint
	// commands is the ACP coordinator's command channel, or nil once the
	// session is sealed and no ACP runtime is left to serve scratch prompts.
	commands *commandChannel
	// reviewer is capture state prepared with the primary harness. A sealed
	// session has none.
	reviewer    *reviewCapture
	subagents   *SubagentEndpoint
	cpu         *async.WatchCell[cpuRead]
	preparation *async.WatchCell[preparationSnapshot]
	// preparationCancel cancels the harness preparation; nil without one.
	preparationCancel context.CancelFunc
	hasSubagentTools  bool
	// presence is the shared daemon-queue presence. Connections register
	// here so refusals, withdrawals, and the return wake read one state
	// machine.
	presence *DaemonPresence
}

func defaultConnectionRuntime() connectionRuntime {
	return connectionRuntime{projectMemory: defaultProjectMemoryEndpoint(), sharedSubagents: &sharedSubagents{}}
}

// serveClient serves one connection with only an ACP command channel (Rust:
// cfg(test)).
func serveClient(ctx context.Context, stream net.Conn, relay *RelayCell, dispatchWake *dispatchWakeChannel, credentials credentialEndpointResult, commands *commandChannel, fatal chan<- error) error {
	runtime := defaultConnectionRuntime()
	runtime.commands = commands
	return serveClientWithMemory(ctx, stream, relay, dispatchWake, credentials, runtime, fatal)
}

// connectionFrame is one request line read from a connection, the end of
// the stream (ok false, err nil), or why reading failed.
type connectionFrame struct {
	line string
	ok   bool
	err  error
}

// disconnected is Rust's fill_buf outcome for a frame that arrived while a
// request was in progress: an error, or whether the stream ended (true) or
// sent more (false).
func (f connectionFrame) disconnected() (bool, error) {
	if f.err != nil {
		return false, f.err
	}
	return !f.ok, nil
}

// serveClientWithMemory serves one relay connection until it closes.
func serveClientWithMemory(ctx context.Context, stream net.Conn, relay *RelayCell, dispatchWake *dispatchWakeChannel, credentials credentialEndpointResult, runtime connectionRuntime, fatal chan<- error) error {
	return serveClientWithSharedCredentials(ctx, stream, relay, dispatchWake, newSharedCredentials(credentials), runtime, fatal)
}

// claimSubagentRequestsBody answers ClaimSubagentRequests from the same
// serialized queue decision the socket handler uses. Kept separate so tests
// exercise the exact mapping.
func claimSubagentRequestsBody(endpoint *SubagentEndpoint, requestIDs []string, protocol uint32) core.RelayResponseBody {
	evidence := protocol >= core.RelayPeerDeliveryEvidenceProtocol
	if endpoint == nil {
		payload := core.RelayResponsePayloadSubagentRequestsClaimed{Claimed: []string{}}
		if evidence {
			payload.PeerMayHaveDeliveredRequestIDs = &[]string{}
		}
		return core.RelayResponseBodyOk{Payload: payload}
	}
	claimed, err := endpoint.claimRequests(requestIDs)
	var inFlight *claimRequestsPeerSendInFlight
	switch {
	case err == nil:
		payload := core.RelayResponsePayloadSubagentRequestsClaimed{
			Claimed:                claimed.claimed,
			PeerAcceptedRequestIDs: claimed.peerAcceptedRequestIDs,
		}
		if evidence {
			payload.PeerEventKeys = claimed.peerEventKeys
			payload.PeerMayHaveDeliveredRequestIDs = &claimed.peerMayHaveDeliveredRequestIDs
		}
		return core.RelayResponseBodyOk{Payload: payload}
	case errors.As(err, &inFlight):
		// A peer submission owns these IDs. Refusing as a retryable protocol
		// error makes the dispatcher retry instead of retiring them as
		// withdrawn.
		return core.RelayResponseBodyError{Error: core.RelayProtocolError{
			Code:      core.RelayErrorCodeInvalidState,
			Message:   "sub-agent requests are being submitted to a colocated peer; retry the claim: " + strings.Join(inFlight.ids, ", "),
			Retryable: true,
		}}
	default:
		return compactionError(core.RelayErrorCodeInternal, "persist sub-agent claims: "+err.Error())
	}
}

// daemonReturnNoticeText is the wake text for an armed incident.
//
// A call that had no effect is safe to retry; a call the daemon already
// claimed that may have had one has an unknown outcome and must be inspected
// first.
// Keeping the two lists in separate sentences is what stops an agent from
// blindly repeating a claimed spawn_worker or send_message.
func daemonReturnNoticeText(notice *DaemonReturnNotice) string {
	text := "Mjolnir is collecting this session's requests again."
	if len(notice.BlockedTools) > 0 {
		text += fmt.Sprintf(" These calls returned no result and changed nothing while the daemon was away, and can now be retried: %s.",
			strings.Join(notice.BlockedTools, ", "))
	}
	if len(notice.UnknownOutcomeTools) > 0 {
		text += fmt.Sprintf(" These calls were claimed before collection stopped and stayed queued, so their outcome is unknown; check state (for example with list_agents child_session_id, spawn_request_id or include_stopped true) before retrying a mutation: %s.",
			strings.Join(notice.UnknownOutcomeTools, ", "))
	}
	return text
}

// deliverDaemonReturnNotice delivers the one coalesced wake owed to a
// session whose requests were refused while the daemon was away, once every
// queue it depends on resumed.
//
// The incident was taken under the presence lock before this call, so
// exactly one connection journals this wake even when two resume at once.
func deliverDaemonReturnNotice(presence *DaemonPresence, notice *DaemonReturnNotice, relay *RelayCell, dispatchWake *dispatchWakeChannel) {
	if notice == nil {
		return
	}
	text := daemonReturnNoticeText(notice)
	var err error
	relay.Write(func(guard *DurableRelay) {
		err = guard.DeliverAgentWake("mjolnir", "daemon-returned-"+notice.IncidentID, text)
	})
	if err != nil {
		slog.Warn("could not journal the daemon-return wake", "error", err.Error())
		presence.restoreNotice(notice)
		return
	}
	// The wake is journaled; removal is safe only if no newer incident was
	// armed while it wrote.
	_ = dispatchWake.trySend()
	presence.noticeFlushed()
}

// daemonQueueResumed records a successful drain of the sub-agent queue (or,
// when queue is false, of history) on a registered connection, and delivers
// a wake it makes due.
func daemonQueueResumed(presence *DaemonPresence, connectionID uint64, queue bool, relay *RelayCell, dispatchWake *dispatchWakeChannel) {
	if presence == nil {
		return
	}
	var notice *DaemonReturnNotice
	if queue {
		notice = presence.queueDrained(connectionID)
	} else {
		notice = presence.historyDrained(connectionID)
	}
	deliverDaemonReturnNotice(presence, notice, relay, dispatchWake)
}

// serveClientWithSharedCredentials serves one relay connection with the
// worker-wide credential endpoint until it closes.
//
// Cancelling ctx aborts the connection as dropping Rust's task does: the
// stream closes, which ends any read or write in progress, no further
// request starts, and the disconnect cleanup (releasing this connection's
// checkpoint barriers) does not run. It returns ctx.Err() then.
func serveClientWithSharedCredentials(ctx context.Context, stream net.Conn, relay *RelayCell, dispatchWake *dispatchWakeChannel, credentials *sharedCredentials, runtime connectionRuntime, fatal chan<- error) error {
	defer stream.Close()
	stopClosing := context.AfterFunc(ctx, func() { _ = stream.Close() })
	defer stopClosing()
	antigravityRefresh := runtime.antigravityRefresh
	projectMemory := runtime.projectMemory
	commands := runtime.commands
	reviewer := runtime.reviewer
	subagents := runtime.subagents
	shared := runtime.sharedSubagents
	cpu := runtime.cpu
	preparation := runtime.preparation
	preparationCancel := runtime.preparationCancel
	hasSubagentTools := runtime.hasSubagentTools
	presence := runtime.presence

	relayRoot, sessionID := relay.connectionIdentity()
	// Closing this registration is the one place a link becomes
	// disconnected.
	var connectionID uint64
	if presence != nil {
		registration := presence.connect()
		defer registration.Close()
		connectionID = registration.ConnectionID()
	}

	// One goroutine reads the connection's frames. A frame that arrives
	// while a request is in progress is what Rust's fill_buf observes: the
	// peer went away or broke the request-then-response protocol. The end of
	// the stream, or a read error, stays observable however often it is
	// asked for, as it does for a buffered reader.
	frames := make(chan connectionFrame)
	readerDone := make(chan struct{})
	defer close(readerDone)
	go func() {
		reader := bufio.NewReader(stream)
		for {
			line, ok, err := readBoundedLine(reader, core.MaxFrameBytes)
			frame := connectionFrame{line: line, ok: ok, err: err}
			for {
				select {
				case frames <- frame:
				case <-readerDone:
					return
				}
				if ok && err == nil {
					break
				}
			}
		}
	}()

	var writer io.Writer = stream
	checkpointBarriers := map[string]struct{}{}
	var feed subagentFeed
	var guardianGeneration uint64
	var gitRefGeneration uint64
	var transfer connectionProjectMemoryTransfer
	var liveBaselineDownload *core.FrozenSnapshotDownload
	// The connection owns its one prepared live sync until it releases it or
	// ends. A connection aborted from outside skips the cleanup below, as
	// Rust's dropped task does; this releases the sync's staging and lock
	// then, as Rust's Drop does.
	var liveSync *preparedSync
	defer func() {
		if liveSync != nil {
			liveSync.drop()
		}
	}()
	// mutationGuard is the admission of the request in progress, when it
	// mutates: a quiescence waits for it. It is released before each
	// response is written and again before the next request is awaited.
	var mutationGuard *requestMutationGuard
	releaseMutation := func() {
		releaseRequestMutation(mutationGuard)
		mutationGuard = nil
	}
	defer releaseMutation()
	// parkAsked is the park this connection asked the worker to agree to.
	var parkAsked *string
	servingResult := func() error {
		for {
			releaseMutation()
			var frame connectionFrame
			select {
			case frame = <-frames:
			case <-ctx.Done():
				return ctx.Err()
			}
			// An aborted task is never polled again: a frame that raced
			// the abort is not served.
			if err := ctx.Err(); err != nil {
				return err
			}
			if frame.err != nil {
				return frame.err
			}
			if !frame.ok {
				return nil
			}
			// Any request on the connection that established history
			// presence refreshes it, including the Attach pages of a long
			// replay.
			if presence != nil {
				presence.requestSeen(connectionID)
			}
			// One decoder owns this boundary: an unknown method is a
			// protocol error the controller can act on, and an unreadable
			// frame is answered rather than dropping the connection.
			var envelope core.RelayRequestEnvelope
			switch decoded := core.DecodeRelayRequest([]byte(frame.line)).(type) {
			case core.DecodedRelayRequestKnown:
				envelope = *decoded.Envelope
			case core.DecodedRelayRequestUnknown:
				response := core.UnsupportedRelayMethodResponse(decoded.RequestID, decoded.ProtocolVersion, decoded.Method)
				if err := writeLoggedResponse(writer, &response, sessionID, "unknown"); err != nil {
					return err
				}
				continue
			case core.DecodedRelayRequestInvalid:
				response := core.InvalidRelayRequestResponse(decoded.RequestID, decoded.ProtocolVersion, decoded.Message)
				if err := writeLoggedResponse(writer, &response, sessionID, "invalid"); err != nil {
					return err
				}
				continue
			}
			if body := core.RelayProtocolRejection(&envelope); body != nil {
				response := core.RelayResponseEnvelope{
					RequestID:       envelope.RequestID,
					ProtocolVersion: envelope.ProtocolVersion,
					Body:            body,
				}
				if err := writeLoggedResponse(writer, &response, sessionID, "incompatible"); err != nil {
					return err
				}
				continue
			}
			switch class := quiescedRequestClass(envelope.Request); class {
			case quiescedRequestMutateHousekeeping, quiescedRequestMutateArchivedState:
				turnMemory := turnMemoryMutationNone
				admission := requestMutationHousekeeping
				if class == quiescedRequestMutateArchivedState {
					turnMemory = classifyTurnMemoryMutation(envelope.Request, &transfer)
					if turnMemory != turnMemoryMutationNone {
						admission = requestMutationTurnMemory
					} else {
						admission = requestMutationArchivedState
					}
				}
				admitted, refusal, busyForSuspend := relay.admitRequestMutation(ctx, admission)
				if busyForSuspend {
					response := core.RelayResponseEnvelope{
						RequestID:       envelope.RequestID,
						ProtocolVersion: envelope.ProtocolVersion,
						Body:            turnMemoryBusyForSuspend(turnMemory, &transfer),
					}
					if err := writeLoggedResponse(writer, &response, sessionID, core.RelayRequestMethodName(envelope.Request)); err != nil {
						return err
					}
					continue
				}
				if refusal != nil {
					response := core.RelayResponseEnvelope{
						RequestID:       envelope.RequestID,
						ProtocolVersion: envelope.ProtocolVersion,
						Body:            *refusal,
					}
					if err := writeLoggedResponse(writer, &response, sessionID, core.RelayRequestMethodName(envelope.Request)); err != nil {
						return err
					}
					continue
				}
				mutationGuard = admitted
			default:
			}
			switch envelope.Request.(type) {
			case core.RelayRequestWorkerLogReports, core.RelayRequestKeepS3Scan, core.RelayRequestKeepS3Upload:
				var response core.RelayResponseEnvelope
				var interrupted *connectionFrame
				if request, ok := envelope.Request.(core.RelayRequestWorkerLogReports); ok {
					response, interrupted = workerLogResponse(ctx, relayRoot, envelope, request, frames)
				} else {
					response, interrupted = keepS3Response(ctx, relay, envelope, frames)
				}
				releaseMutation()
				if err := ctx.Err(); err != nil {
					return err
				}
				if interrupted != nil {
					ended, err := interrupted.disconnected()
					if err != nil {
						return err
					}
					if ended {
						return nil
					}
					return fmt.Errorf("protocol error: received a request before the %s response", core.RelayRequestMethodName(envelope.Request))
				}
				if err := writeLoggedResponse(writer, &response, sessionID, core.RelayRequestMethodName(envelope.Request)); err != nil {
					return err
				}
				continue
			case core.RelayRequestPrepareSync, core.RelayRequestReadSyncRange, core.RelayRequestReleaseSync:
				operation := core.RelayRequestMethodName(envelope.Request)
				response, interrupted := liveSyncResponse(ctx, relay, envelope, &liveSync, frames, stream, sessionID)
				releaseMutation()
				// Aborted: Rust drops the preparation at its await.
				if err := ctx.Err(); err != nil {
					return err
				}
				if interrupted != nil {
					ended, err := interrupted.disconnected()
					if err != nil {
						return err
					}
					if ended {
						return nil
					}
					return fmt.Errorf("protocol error: received a request before the %s response", operation)
				}
				if err := writeLoggedResponse(writer, &response, sessionID, operation); err != nil {
					return err
				}
				continue
			default:
			}
			var prepSnapshot preparationSnapshot
			if preparation != nil {
				prepSnapshot = preparation.Borrow()
			}
			if quiesce, ok := envelope.Request.(core.RelayRequestRequestQuiesce); ok {
				if quiesce.Park {
					parkAsked = &quiesce.Operation
				}
				ended, err := serveQuiesce(ctx, stream, relay, frames, envelope, preparation, preparationCancel, sessionID, &mutationGuard)
				if err != nil {
					return err
				}
				if ended {
					return nil
				}
				continue
			}
			// The prepared services' endpoint, else one an in-place reload
			// started, else the connection's own.
			requestCommands, requestReviewer, requestSubagents := commands, reviewer, subagents
			var requestStopMonitor func(context.Context, string) error
			if started := shared.currentEndpoint(); started != nil {
				requestSubagents = started
			}
			if services := prepSnapshot.services; services != nil {
				requestCommands, requestReviewer = services.commands, services.reviewer
				requestStopMonitor = services.stopMonitor
				if services.subagents != nil {
					requestSubagents = services.subagents
				}
			}
			respond := func(body core.RelayResponseBody, operation string) error {
				response := core.RelayResponseEnvelope{
					RequestID:       envelope.RequestID,
					ProtocolVersion: envelope.ProtocolVersion,
					Body:            body,
				}
				releaseMutation()
				return writeLoggedResponse(writer, &response, sessionID, operation)
			}
			switch request := envelope.Request.(type) {
			case core.RelayRequestWaitForChange:
				if presence != nil {
					presence.queueWaitSeen(connectionID)
				}
				// A wait holds the connection, so a clean peer close must end
				// it at once instead of leaving the worker serving a dead
				// socket until the wait's own bound expires.
				type waited struct {
					body core.RelayResponseBody
					err  error
				}
				waitCtx, stopWait := context.WithCancel(ctx)
				changed := make(chan waited, 1)
				go func() {
					body, err := waitForChange(waitCtx, relay, preparation, requestSubagents, &feed, &guardianGeneration, &gitRefGeneration,
						envelope.ProtocolVersion >= core.RelayLiveSyncProtocol, request.AfterOrdinal, request.StateDigest)
					changed <- waited{body: body, err: err}
				}()
				var outcome waited
				select {
				case outcome = <-changed:
					stopWait()
				case frame := <-frames:
					stopWait()
					<-changed
					ended, err := frame.disconnected()
					if err != nil {
						return err
					}
					if ended {
						return nil
					}
					return errors.New("protocol error: received a request before the wait_for_change response")
				}
				if presence != nil {
					presence.queueWaitSeen(connectionID)
				}
				body, err := outcome.body, outcome.err
				if err != nil && ctx.Err() != nil {
					// Aborted: Rust drops the wait at its await.
					return ctx.Err()
				}
				if err != nil {
					body = compactionError(core.RelayErrorCodeInternal, "wait for a relay change: "+err.Error())
				}
				if err := respond(body, "wait_for_change"); err != nil {
					return err
				}
				continue
			case core.RelayRequestSessionTerminal:
				// A read waits for output and so holds the connection, as a
				// wait for a change does: the peer closing ends it at once.
				type served struct {
					payload core.RelayResponsePayloadSessionTerminal
					err     error
				}
				serveCtx, stopServing := context.WithCancel(ctx)
				answered := make(chan served, 1)
				go func() {
					if relay.terminals == nil {
						answered <- served{err: errors.New("this worker hosts no session terminal")}
						return
					}
					payload, err := relay.terminals.Serve(serveCtx, request)
					answered <- served{payload: payload, err: err}
				}()
				var outcome served
				select {
				case outcome = <-answered:
					stopServing()
				case frame := <-frames:
					// Nothing waits for the answer: a write into a shell
					// that is not reading ends when the shell does.
					stopServing()
					ended, err := frame.disconnected()
					if err != nil {
						return err
					}
					if ended {
						return nil
					}
					return errors.New("protocol error: received a request before the session_terminal response")
				}
				var body core.RelayResponseBody = core.RelayResponseBodyOk{Payload: outcome.payload}
				if outcome.err != nil {
					body = compactionError(core.RelayErrorCodeInvalidState, outcome.err.Error())
				}
				if err := respond(body, "session_terminal"); err != nil {
					return err
				}
				continue
			case core.RelayRequestSetOperatorAway:
				held := retainRequestMutation(mutationGuard)
				body := RelayWriteValue(relay, func(guard *DurableRelay) core.RelayResponseBody {
					defer releaseRequestMutation(held)
					if guard.isQuiesced() {
						return compactionError(core.RelayErrorCodeInvalidState, "relay session is quiescing")
					}
					guard.operatorAway.set(core.OperatorPresence{Away: request.Away, Revision: request.Revision})
					return core.RelayResponseBodyOk{Payload: core.RelayResponsePayloadStatus{State: guard.OperationalState()}}
				})
				if err := respond(body, "set_operator_away"); err != nil {
					return err
				}
				continue
			case core.RelayRequestBeginLiveBaseline, core.RelayRequestReadLiveBaselinePage, core.RelayRequestAbortLiveBaseline:
				var cut *core.LiveSessionBaseline
				if _, begin := request.(core.RelayRequestBeginLiveBaseline); begin {
					outcome, ended, err := awaitLiveBaseline(relay, frames, envelope, writer, sessionID)
					if err != nil {
						return err
					}
					// An abort closes the stream, which ends the wait with a
					// read error. Rust drops the wait at its await instead,
					// so nothing after it runs: the queue is not promoted
					// and dispatch is not woken.
					if ctx.Err() != nil {
						return ctx.Err()
					}
					if err := func() error {
						return RelayWriteValue(relay, func(guard *DurableRelay) error {

							return guard.resumeAfterAdoptionWait()
						})
					}(); err != nil {
						return err
					}
					_ = dispatchWake.trySend()
					if ended {
						return nil
					}
					if outcome.Err != nil {
						if err := respond(compactionError(core.RelayErrorCodeInvalidState, outcome.Err.Error()), "live_baseline_refused"); err != nil {
							return err
						}
						continue
					}
					cut = &outcome.Baseline
				}
				download := liveBaselineDownload
				liveBaselineDownload = nil
				type reply struct {
					payload  core.RelayResponsePayload
					err      error
					download *core.FrozenSnapshotDownload
				}
				replied, joinErr := core.SpawnBlocking(func() reply {
					payload, err := core.LiveBaselineReply(envelope.Request, cut, &download, envelope.RequestID, envelope.ProtocolVersion)
					return reply{payload, err, download}
				}).Join(context.Background())
				if joinErr != nil {
					return fmt.Errorf("live recovery baseline download task failed: %w", joinErr)
				}
				liveBaselineDownload = replied.download
				var body core.RelayResponseBody = core.RelayResponseBodyOk{Payload: replied.payload}
				if replied.err != nil {
					body = compactionError(core.RelayErrorCodeInvalidRequest, replied.err.Error())
				}
				if err := respond(body, "live_baseline"); err != nil {
					return err
				}
				continue
			case core.RelayRequestAttachmentPresent, core.RelayRequestInstallAttachment, core.RelayRequestReadAttachment,
				core.RelayRequestFileAttachmentPresent, core.RelayRequestInstallFileAttachment, core.RelayRequestReadFileAttachment:
				operation := core.RelayRequestMethodName(envelope.Request)
				store := core.AttachmentStoreWorker(relayRoot)
				type answered struct {
					payload core.RelayResponsePayload
					err     error
				}
				result, joinErr := core.SpawnBlocking(func() answered {
					switch request := request.(type) {
					case core.RelayRequestAttachmentPresent:
						present, err := store.Contains(&request.Reference)
						return answered{core.RelayResponsePayloadAttachmentPresent{Present: present}, err}
					case core.RelayRequestInstallAttachment:
						if len(request.Data) > (core.MaxImageBytes+2)/3*4 {
							return answered{err: errors.New("image upload exceeds 700 KiB")}
						}
						data, err := base64.StdEncoding.DecodeString(request.Data)
						if err != nil {
							return answered{err: err}
						}
						if err := store.Install(&request.Reference, data); err != nil {
							return answered{err: err}
						}
						return answered{payload: core.RelayResponsePayloadAttachmentInstalled{}}
					case core.RelayRequestReadAttachment:
						data, err := store.Read(&request.Reference)
						if err != nil {
							return answered{err: err}
						}
						return answered{payload: core.RelayResponsePayloadAttachmentData{Data: base64.StdEncoding.EncodeToString(data)}}
					case core.RelayRequestFileAttachmentPresent:
						present, err := store.ContainsFile(&request.Reference)
						return answered{core.RelayResponsePayloadAttachmentPresent{Present: present}, err}
					case core.RelayRequestInstallFileAttachment:
						if len(request.Data) > (core.MaxFileBytes+2)/3*4 {
							return answered{err: errors.New("file upload exceeds 5 MiB")}
						}
						// Rust's STANDARD engine refuses line breaks and
						// non-zero trailing bits; Go's Strict refuses only
						// the bits.
						if strings.ContainsAny(request.Data, "\r\n") {
							return answered{err: errors.New("invalid base64: line break")}
						}
						data, err := base64.StdEncoding.Strict().DecodeString(request.Data)
						if err != nil {
							return answered{err: err}
						}
						if err := store.InstallFile(&request.Reference, data); err != nil {
							return answered{err: err}
						}
						return answered{payload: core.RelayResponsePayloadAttachmentInstalled{}}
					case core.RelayRequestReadFileAttachment:
						data, err := store.ReadFile(&request.Reference)
						if err != nil {
							return answered{err: err}
						}
						return answered{payload: core.RelayResponsePayloadAttachmentData{Data: base64.StdEncoding.EncodeToString(data)}}
					case core.RelayRequestWorkerLogReports, core.RelayRequestCrashReports, core.RelayRequestAbortLiveBaseline, core.RelayRequestRetireFinishedKeys, core.RelayRequestListPinnedFinishedKeys, core.RelayRequestAckMailbox, core.RelayRequestAckRetiredLogin, core.RelayRequestAcknowledge, core.RelayRequestAntigravityStop, core.RelayRequestAttach, core.RelayRequestAwsCredentialsScope, core.RelayRequestAwsCredentialsState, core.RelayRequestBeginLiveBaseline, core.RelayRequestClaimSubagentRequests, core.RelayRequestCommandRetentionStatus, core.RelayRequestCompleteGuardianRequest, core.RelayRequestCompleteHistoryRequest, core.RelayRequestCompleteSubagentRequest, core.RelayRequestCpuUsage, core.RelayRequestCredentialState, core.RelayRequestDiscardHeldMoveCommands, core.RelayRequestDrainMailbox, core.RelayRequestGithubTokenState, core.RelayRequestGuardianRequests, core.RelayRequestHello, core.RelayRequestHistoryQuery, core.RelayRequestHistoryRequests, core.RelayRequestHoldInPlaceMoveDispatch, core.RelayRequestInstallAwsCredentials, core.RelayRequestInstallCredentials, core.RelayRequestInstallGithubToken, core.RelayRequestInstallProjectMemorySnapshot, core.RelayRequestInstallPromptContext, core.RelayRequestInstallSkills, core.RelayRequestInstallSlopcopLogin, core.RelayRequestPollSubagentQueue, core.RelayRequestKeepS3Scan, core.RelayRequestKeepS3Upload, core.RelayRequestPrepareSync, core.RelayRequestProjectMemorySnapshot, core.RelayRequestProjectMemoryTransfer, core.RelayRequestReadCheckpointMailbox, core.RelayRequestReadCheckpointMailboxPage, core.RelayRequestReadCheckpointNativeUse, core.RelayRequestReadCheckpointQuotaInput, core.RelayRequestReadCredentials, core.RelayRequestReadLiveBaselinePage, core.RelayRequestReadPendingElicitation, core.RelayRequestReadQueuedCommand, core.RelayRequestReadRetiredLogins, core.RelayRequestReadSyncRange, core.RelayRequestReleaseInPlaceMoveDispatch, core.RelayRequestReleaseSync, core.RelayRequestRemoveAwsCredentials, core.RelayRequestRemoveGithubToken, core.RelayRequestRemoveSlopcopLogin, core.RelayRequestReplaceProjectMemoryTree, core.RelayRequestRequestQuiesce, core.RelayRequestReserveIdle, core.RelayRequestReserveSuspendIdle, core.RelayRequestRespondElicitation, core.RelayRequestRestartHarnessInPlace, core.RelayRequestReviewer, core.RelayRequestSessionTerminal, core.RelayRequestSetOperatorAway, core.RelayRequestSetSubagentAdmission, core.RelayRequestSkillsState, core.RelayRequestSlopcopLoginState, core.RelayRequestStatus, core.RelayRequestStopBackgroundTask, core.RelayRequestSubagentRequests, core.RelayRequestSubmit, core.RelayRequestSubmitFront, core.RelayRequestSubmitPeerMailbox, core.RelayRequestUpdateCommandRetention, core.RelayRequestWaitForChange:
						panic("unreachable")
					}
					panic("unreachable")
				}).Join(context.Background())
				var body core.RelayResponseBody
				switch {
				case joinErr != nil:
					body = compactionError(core.RelayErrorCodeInternal, "attachment task failed: "+joinErr.Error())
				case result.err != nil:
					body = compactionError(core.RelayErrorCodeInvalidRequest, result.err.Error())
				default:
					body = core.RelayResponseBodyOk{Payload: result.payload}
				}
				if err := respond(body, operation); err != nil {
					return err
				}
				continue
			case core.RelayRequestCpuUsage:
				var value cpuRead
				if cpu != nil {
					value = cpu.Borrow()
				}
				var body core.RelayResponseBody
				if value.Err != nil {
					body = core.RelayResponseBodyError{Error: core.RelayProtocolError{
						Code:    core.RelayErrorCodeInternal,
						Message: value.Err.Error(),
					}}
				} else {
					body = core.RelayResponseBodyOk{Payload: core.RelayResponsePayloadCpuUsage{Usage: value.Usage}}
				}
				if err := respond(body, "cpu_usage"); err != nil {
					return err
				}
				continue
			case core.RelayRequestReadRetiredLogins, core.RelayRequestAckRetiredLogin:
				// Share the credential admission boundary: Hold sets its state
				// then drains this guard before preservation/commit. An ack can
				// never delete a receipt while a reload is committing it.
				var releaseRetired func()
				if _, acknowledging := request.(core.RelayRequestAckRetiredLogin); acknowledging {
					_, releaseRetired = credentials.write()
				} else {
					_, releaseRetired = credentials.read()
				}
				var held bool
				relay.Read(func(observer *DurableRelay) {
					held = observer.inPlaceMoveHoldActive()
				})
				root := relayRoot
				type answered struct {
					payload core.RelayResponsePayload
					err     error
				}
				result, joinErr := core.SpawnBlocking(func() answered {
					deferred := held
					if !deferred {
						walPending, err := retiredLoginsDeferred(root)
						if err != nil {
							return answered{err: err}
						}
						deferred = walPending
					}
					if deferred {
						if _, reading := request.(core.RelayRequestReadRetiredLogins); !reading {
							return answered{err: errors.New("reload holds retired login acknowledgements")}
						}
						return answered{payload: core.RelayResponsePayloadRetiredLogins{Logins: []core.RetiredLoginSnapshot{}, HasMore: false, Deferred: true}}
					}
					switch request := request.(type) {
					case core.RelayRequestReadRetiredLogins:
						logins, hasMore, err := readRetiredLoginsPage(root, request.After, core.RetiredLoginPageRawBytes)
						if err != nil {
							return answered{err: err}
						}
						return answered{payload: core.RelayResponsePayloadRetiredLogins{Logins: logins, HasMore: hasMore, Deferred: false}}
					case core.RelayRequestAckRetiredLogin:
						if err := ackRetiredLogin(root, request.ID, request.Fingerprint); err != nil {
							return answered{err: err}
						}
						return answered{payload: core.RelayResponsePayloadRetiredLoginAcknowledged{}}
					case core.RelayRequestWorkerLogReports, core.RelayRequestCrashReports, core.RelayRequestAbortLiveBaseline, core.RelayRequestRetireFinishedKeys, core.RelayRequestListPinnedFinishedKeys, core.RelayRequestAckMailbox, core.RelayRequestAcknowledge, core.RelayRequestAntigravityStop, core.RelayRequestAttach, core.RelayRequestAttachmentPresent, core.RelayRequestAwsCredentialsScope, core.RelayRequestAwsCredentialsState, core.RelayRequestBeginLiveBaseline, core.RelayRequestClaimSubagentRequests, core.RelayRequestCommandRetentionStatus, core.RelayRequestCompleteGuardianRequest, core.RelayRequestCompleteHistoryRequest, core.RelayRequestCompleteSubagentRequest, core.RelayRequestCpuUsage, core.RelayRequestCredentialState, core.RelayRequestDiscardHeldMoveCommands, core.RelayRequestDrainMailbox, core.RelayRequestFileAttachmentPresent, core.RelayRequestGithubTokenState, core.RelayRequestGuardianRequests, core.RelayRequestHello, core.RelayRequestHistoryQuery, core.RelayRequestHistoryRequests, core.RelayRequestHoldInPlaceMoveDispatch, core.RelayRequestInstallAttachment, core.RelayRequestInstallAwsCredentials, core.RelayRequestInstallCredentials, core.RelayRequestInstallFileAttachment, core.RelayRequestInstallGithubToken, core.RelayRequestInstallProjectMemorySnapshot, core.RelayRequestInstallPromptContext, core.RelayRequestInstallSkills, core.RelayRequestInstallSlopcopLogin, core.RelayRequestPollSubagentQueue, core.RelayRequestKeepS3Scan, core.RelayRequestKeepS3Upload, core.RelayRequestPrepareSync, core.RelayRequestProjectMemorySnapshot, core.RelayRequestProjectMemoryTransfer, core.RelayRequestReadAttachment, core.RelayRequestReadCheckpointMailbox, core.RelayRequestReadCheckpointMailboxPage, core.RelayRequestReadCheckpointNativeUse, core.RelayRequestReadCheckpointQuotaInput, core.RelayRequestReadCredentials, core.RelayRequestReadFileAttachment, core.RelayRequestReadLiveBaselinePage, core.RelayRequestReadPendingElicitation, core.RelayRequestReadQueuedCommand, core.RelayRequestReadSyncRange, core.RelayRequestReleaseInPlaceMoveDispatch, core.RelayRequestReleaseSync, core.RelayRequestRemoveAwsCredentials, core.RelayRequestRemoveGithubToken, core.RelayRequestRemoveSlopcopLogin, core.RelayRequestReplaceProjectMemoryTree, core.RelayRequestRequestQuiesce, core.RelayRequestReserveIdle, core.RelayRequestReserveSuspendIdle, core.RelayRequestRespondElicitation, core.RelayRequestRestartHarnessInPlace, core.RelayRequestReviewer, core.RelayRequestSessionTerminal, core.RelayRequestSetOperatorAway, core.RelayRequestSetSubagentAdmission, core.RelayRequestSkillsState, core.RelayRequestSlopcopLoginState, core.RelayRequestStatus, core.RelayRequestStopBackgroundTask, core.RelayRequestSubagentRequests, core.RelayRequestSubmit, core.RelayRequestSubmitFront, core.RelayRequestSubmitPeerMailbox, core.RelayRequestUpdateCommandRetention, core.RelayRequestWaitForChange:
						panic("unreachable")
					}
					panic("unreachable")
				}).Join(context.Background())
				releaseRetired()
				failure := result.err
				if joinErr != nil {
					failure = fmt.Errorf("retired login task stopped: %w", joinErr)
				}
				var body core.RelayResponseBody
				if failure != nil {
					body = core.RelayResponseBodyError{Error: core.RelayProtocolError{
						Code:      core.RelayErrorCodeInternal,
						Message:   "retired login operation failed: " + failure.Error(),
						Retryable: true,
					}}
				} else {
					body = core.RelayResponseBodyOk{Payload: result.payload}
				}
				releaseMutation()
				err := writeLoggedResponse(writer, &core.RelayResponseEnvelope{
					RequestID:       envelope.RequestID,
					ProtocolVersion: envelope.ProtocolVersion,
					Body:            body,
				}, sessionID, "retired_login")
				if err != nil {
					return err
				}
				continue
			case core.RelayRequestCredentialState, core.RelayRequestAwsCredentialsState,
				core.RelayRequestInstallAwsCredentials, core.RelayRequestRemoveAwsCredentials,
				core.RelayRequestAwsCredentialsScope, core.RelayRequestSlopcopLoginState,
				core.RelayRequestInstallSlopcopLogin, core.RelayRequestRemoveSlopcopLogin,
				core.RelayRequestReadCredentials, core.RelayRequestInstallCredentials,
				core.RelayRequestSkillsState, core.RelayRequestInstallSkills,
				core.RelayRequestGithubTokenState, core.RelayRequestInstallGithubToken,
				core.RelayRequestRemoveGithubToken:
				// Credential, token, and skills bytes stay on this
				// connection. They never reach DurableRelay, its journal, or
				// its command ledger.
				operation := core.RelayRequestMethodName(envelope.Request)
				_, loginInstalled := request.(core.RelayRequestInstallCredentials)
				_, credentialState := request.(core.RelayRequestCredentialState)
				loginObserved := loginInstalled || credentialState
				// Take the read guard before checking the in-place move hold
				// and keep it through credentialResponse. Because
				// HoldInPlaceMoveDispatch sets the hold before draining via
				// credentials.drain, every pre-hold request finishes before
				// InPlaceMoveDispatchHeld replies, and every post-hold
				// request observes the hold and refuses.
				currentCredentials, releaseCredentials := credentials.read()
				var moveHeld bool
				var loginIdentity *ClaudeLoginIdentity
				relay.Read(func(observer *DurableRelay) {
					moveHeld = observer.inPlaceMoveHoldActive()
					loginIdentity = observer.loginIdentity
				})
				var response core.RelayResponseEnvelope
				if moveHeld {
					response = core.RelayResponseEnvelope{
						RequestID:       envelope.RequestID,
						ProtocolVersion: envelope.ProtocolVersion,
						Body: core.RelayResponseBodyError{Error: core.RelayProtocolError{
							Code:      core.RelayErrorCodeInvalidState,
							Message:   "cannot access credentials while an in-place move dispatch hold is active",
							Retryable: true,
						}},
					}
				} else {
					response = credentialResponse(ctx, envelope, currentCredentials, relayRoot, loginIdentity)
				}
				releaseCredentials()
				if ctx.Err() != nil {
					// Aborted during the credential operation: Rust drops
					// it at its await, before the wake below.
					return ctx.Err()
				}
				_, ok := response.Body.(core.RelayResponseBodyOk)
				// A read can discover a replacement login without an install.
				if loginObserved && ok {
					if err := wakeDispatch(relay, dispatchWake); err != nil {
						return err
					}
				} else if loginObserved {
					// A failed read can withdraw the previous observation.
					relay.Write(func(*DurableRelay) {})
				}
				releaseMutation()
				if err := writeLoggedResponse(writer, &response, sessionID, operation); err != nil {
					return err
				}
				continue
			case core.RelayRequestProjectMemorySnapshot, core.RelayRequestInstallProjectMemorySnapshot,
				core.RelayRequestReplaceProjectMemoryTree, core.RelayRequestProjectMemoryTransfer:
				operation := core.RelayRequestMethodName(envelope.Request)
				memoryCtx, cancelMemory := context.WithCancel(ctx)
				responses := make(chan *core.RelayResponseEnvelope, 1)
				var tools *core.ToolsInFlight
				relay.Read(func(guard *DurableRelay) {
					tools = guard.ToolsInFlight()
				})
				memoryGuard := retainRequestMutation(mutationGuard)
				go func() {
					responses <- projectMemoryResponse(memoryCtx, envelope, &projectMemory, &transfer, sessionID, tools, memoryGuard)
				}()
				// The relay protocol is strictly request-then-response per
				// connection.
				var response *core.RelayResponseEnvelope
				select {
				case response = <-responses:
					cancelMemory()
				case frame := <-frames:
					// Cancel queued work and reads, but keep ownership of an
					// admitted write until its filesystem mutation ends.
					cancelMemory()
					unixNotifyOne(projectMemory.ioDisconnected)
					if late := <-responses; late != nil {
						if failure, failed := late.Body.(core.RelayResponseBodyError); failed {
							return fmt.Errorf("project-memory %s failed after disconnect: %s", operation, failure.Error.Message)
						}
						slog.Debug("project-memory operation completed after disconnect", "session_id", sessionID, "operation", operation)
					}
					ended, err := frame.disconnected()
					if err != nil {
						return err
					}
					if !ended {
						return errors.New("protocol error: received a request before the project-memory response")
					}
					return nil
				}
				if response == nil {
					return nil
				}
				releaseMutation()
				if err := writeLoggedResponse(writer, response, sessionID, operation); err != nil {
					return err
				}
				continue
			case core.RelayRequestGuardianRequests:
				pending := relay.guardian.Requests()
				requests := make([]core.GuardianReviewRequest, len(pending))
				for index := range pending {
					requests[index] = pending[index].ForProtocol(envelope.ProtocolVersion)
				}
				body := core.RelayResponseBodyOk{Payload: core.RelayResponsePayloadGuardianRequests{Requests: requests}}
				if err := respond(body, core.RelayRequestMethodName(envelope.Request)); err != nil {
					return err
				}
				continue
			case core.RelayRequestCompleteGuardianRequest:
				held := retainRequestMutation(mutationGuard)
				body := RelayWriteValue(relay, func(guard *DurableRelay) core.RelayResponseBody {
					defer releaseRequestMutation(held)
					if guard.isQuiesced() {
						return compactionError(core.RelayErrorCodeInvalidState, "relay session is quiescing")
					}
					relay.guardian.Complete(request.Result)
					return core.RelayResponseBodyOk{Payload: core.RelayResponsePayloadGuardianRequestCompleted{}}
				})
				if err := respond(body, core.RelayRequestMethodName(envelope.Request)); err != nil {
					return err
				}
				continue
			case core.RelayRequestCompleteHistoryRequest:
				held := retainRequestMutation(mutationGuard)
				body := RelayWriteValue(relay, func(guard *DurableRelay) core.RelayResponseBody {
					defer releaseRequestMutation(held)
					if guard.isQuiesced() {
						return compactionError(core.RelayErrorCodeInvalidState, "relay session is quiescing")
					}
					projectMemory.history.Complete(request.Result)
					return core.RelayResponseBodyOk{Payload: core.RelayResponsePayloadHistoryRequestCompleted{}}
				})
				if err := respond(body, "complete_history_request"); err != nil {
					return err
				}
				continue
			case core.RelayRequestHistoryQuery, core.RelayRequestHistoryRequests:
				operation := core.RelayRequestMethodName(envelope.Request)
				var payload core.RelayResponsePayload
				var err error
				switch request := request.(type) {
				case core.RelayRequestHistoryRequests:
					requests := projectMemory.history.RequestsForProtocol(envelope.ProtocolVersion)
					daemonQueueResumed(presence, connectionID, false, relay, dispatchWake)
					payload = core.RelayResponsePayloadHistoryRequests{Requests: requests}
				case core.RelayRequestHistoryQuery:
					if config := projectMemory.config.get(); config == nil || config.HistorySocket == nil {
						err = errors.New("history tools are unavailable in this worker; resume with a current controller")
						break
					}
					queryCtx, cancelQuery := context.WithCancel(ctx)
					type queried struct {
						result core.HistoryResult
						err    error
					}
					results := make(chan queried, 1)
					go func() {
						result, err := projectMemory.history.Query(queryCtx, request.Query)
						results <- queried{result, err}
					}()
					select {
					case outcome := <-results:
						cancelQuery()
						if outcome.err != nil {
							err = outcome.err
						} else {
							payload = core.RelayResponsePayloadHistoryResult{Result: outcome.result}
						}
					case frame := <-frames:
						// Dropping the query withdraws it, as Rust drops the
						// future.
						cancelQuery()
						<-results
						if frame.err != nil {
							return frame.err
						}
						return nil
					}
				case core.RelayRequestWorkerLogReports, core.RelayRequestCrashReports, core.RelayRequestAbortLiveBaseline, core.RelayRequestRetireFinishedKeys, core.RelayRequestListPinnedFinishedKeys, core.RelayRequestAckMailbox, core.RelayRequestAckRetiredLogin, core.RelayRequestAcknowledge, core.RelayRequestAntigravityStop, core.RelayRequestAttach, core.RelayRequestAttachmentPresent, core.RelayRequestAwsCredentialsScope, core.RelayRequestAwsCredentialsState, core.RelayRequestBeginLiveBaseline, core.RelayRequestClaimSubagentRequests, core.RelayRequestCommandRetentionStatus, core.RelayRequestCompleteGuardianRequest, core.RelayRequestCompleteHistoryRequest, core.RelayRequestCompleteSubagentRequest, core.RelayRequestCpuUsage, core.RelayRequestCredentialState, core.RelayRequestDiscardHeldMoveCommands, core.RelayRequestDrainMailbox, core.RelayRequestFileAttachmentPresent, core.RelayRequestGithubTokenState, core.RelayRequestGuardianRequests, core.RelayRequestHello, core.RelayRequestHoldInPlaceMoveDispatch, core.RelayRequestInstallAttachment, core.RelayRequestInstallAwsCredentials, core.RelayRequestInstallCredentials, core.RelayRequestInstallFileAttachment, core.RelayRequestInstallGithubToken, core.RelayRequestInstallProjectMemorySnapshot, core.RelayRequestInstallPromptContext, core.RelayRequestInstallSkills, core.RelayRequestInstallSlopcopLogin, core.RelayRequestPollSubagentQueue, core.RelayRequestKeepS3Scan, core.RelayRequestKeepS3Upload, core.RelayRequestPrepareSync, core.RelayRequestProjectMemorySnapshot, core.RelayRequestProjectMemoryTransfer, core.RelayRequestReadAttachment, core.RelayRequestReadCheckpointMailbox, core.RelayRequestReadCheckpointMailboxPage, core.RelayRequestReadCheckpointNativeUse, core.RelayRequestReadCheckpointQuotaInput, core.RelayRequestReadCredentials, core.RelayRequestReadFileAttachment, core.RelayRequestReadLiveBaselinePage, core.RelayRequestReadPendingElicitation, core.RelayRequestReadQueuedCommand, core.RelayRequestReadRetiredLogins, core.RelayRequestReadSyncRange, core.RelayRequestReleaseInPlaceMoveDispatch, core.RelayRequestReleaseSync, core.RelayRequestRemoveAwsCredentials, core.RelayRequestRemoveGithubToken, core.RelayRequestRemoveSlopcopLogin, core.RelayRequestReplaceProjectMemoryTree, core.RelayRequestRequestQuiesce, core.RelayRequestReserveIdle, core.RelayRequestReserveSuspendIdle, core.RelayRequestRespondElicitation, core.RelayRequestRestartHarnessInPlace, core.RelayRequestReviewer, core.RelayRequestSessionTerminal, core.RelayRequestSetOperatorAway, core.RelayRequestSetSubagentAdmission, core.RelayRequestSkillsState, core.RelayRequestSlopcopLoginState, core.RelayRequestStatus, core.RelayRequestStopBackgroundTask, core.RelayRequestSubagentRequests, core.RelayRequestSubmit, core.RelayRequestSubmitFront, core.RelayRequestSubmitPeerMailbox, core.RelayRequestUpdateCommandRetention, core.RelayRequestWaitForChange:
					panic("unreachable")
				}
				var body core.RelayResponseBody = core.RelayResponseBodyOk{Payload: payload}
				if err != nil {
					// A history refusal is a structured result the model can
					// act on, not a controller failure; keep it out of the
					// relay error channel so mj-memory renders it as-is.
					var unavailable *core.HistoryDaemonUnavailable
					if errors.As(err, &unavailable) {
						body = core.RelayResponseBodyOk{Payload: core.RelayResponsePayloadHistoryResult{
							Result: unavailable.Result(envelope.RequestID),
						}}
					} else {
						body = compactionError(core.RelayErrorCodeInternal, err.Error())
					}
				}
				if err := respond(body, operation); err != nil {
					return err
				}
				continue
			case core.RelayRequestReviewer:
				// Capture operations never enter the conversation journal.
				operation := core.RelayRequestMethodName(envelope.Request)
				var response core.RelayResponseEnvelope
				if message, unavailable := preparationError(&prepSnapshot, "reviewer requests"); unavailable {
					response = unavailableRequest(envelope, message)
				} else if func() bool {
					return RelayReadValue(relay, func(guard *DurableRelay) bool {
						return guard.OperationalState().Execution == core.RelayExecutionStateClosed
					})
				}() {
					response = unavailableRequest(envelope, "session is closed; review capture is unavailable")
				} else {
					response = reviewCaptureResponse(ctx, envelope, requestReviewer)
					// An ended connection stopped the capture, so what it
					// answered says nothing about the request: a delta read
					// before Git was stopped would read as empty, and a
					// refusal would read as permanent. Send no reply.
					if err := ctx.Err(); err != nil {
						releaseMutation()
						return err
					}
				}
				releaseMutation()
				if err := writeLoggedResponse(writer, &response, sessionID, operation); err != nil {
					return err
				}
				continue
			case core.RelayRequestSubagentRequests, core.RelayRequestPollSubagentQueue,
				core.RelayRequestCompleteSubagentRequest, core.RelayRequestSetSubagentAdmission,
				core.RelayRequestClaimSubagentRequests:
				operation := core.RelayRequestMethodName(envelope.Request)
				var body core.RelayResponseBody
				if message, unavailable := preparationError(&prepSnapshot, "sub-agent requests"); unavailable && hasSubagentTools {
					body = compactionError(core.RelayErrorCodeInvalidState, message)
				} else {
					switch request := request.(type) {
					case core.RelayRequestPollSubagentQueue:
						// Publish that this connection is draining before the
						// poll takes the queue lock, so a withdrawal decision
						// serialized behind that lock sees a live daemon and
						// waits instead of withdrawing a visible request.
						if presence != nil {
							presence.queuePollStarted(connectionID)
						}
						page, err := feed.Poll(requestSubagents, request.Acknowledged)
						if err != nil {
							body = compactionError(core.RelayErrorCodeInternal, "poll sub-agent queue: "+err.Error())
						} else {
							daemonQueueResumed(presence, connectionID, true, relay, dispatchWake)
							body = core.RelayResponseBodyOk{Payload: core.RelayResponsePayloadSubagentQueue{Page: page}}
						}
					case core.RelayRequestSubagentRequests:
						body = compactionError(core.RelayErrorCodeInvalidRequest,
							"this worker uses poll_subagent_queue; historical reply snapshots are no longer served")
					case core.RelayRequestCompleteSubagentRequest:
						if requestSubagents == nil {
							body = compactionError(core.RelayErrorCodeInvalidRequest, "this session has no Mjolnir sub-agent tools")
							break
						}
						type completion struct {
							delivered bool
							err       error
							quiescing bool
						}
						held := retainRequestMutation(mutationGuard)
						completed := RelayWriteValue(relay, func(guard *DurableRelay) completion {
							defer releaseRequestMutation(held)
							if guard.isQuiesced() {
								return completion{quiescing: true}
							}
							delivered, err := guard.completeSubagentRequest(requestSubagents, request.Result)
							return completion{delivered: delivered, err: err}
						})
						delivered, err := completed.delivered, completed.err
						switch {
						case completed.quiescing:
							body = compactionError(core.RelayErrorCodeInvalidState, "relay session is quiescing")
						case err != nil:
							body = compactionError(core.RelayErrorCodeInternal, "persist sub-agent result: "+err.Error())
						case envelope.ProtocolVersion >= core.RelaySubagentDeliveryProtocol:
							body = core.RelayResponseBodyOk{Payload: core.RelayResponsePayloadSubagentRequestCompletedWithDelivery{
								DeliveredToWaiter: delivered,
							}}
						default:
							body = core.RelayResponseBodyOk{Payload: core.RelayResponsePayloadSubagentRequestCompleted{}}
						}
					case core.RelayRequestClaimSubagentRequests:
						held := retainRequestMutation(mutationGuard)
						body = RelayWriteValue(relay, func(guard *DurableRelay) core.RelayResponseBody {
							defer releaseRequestMutation(held)
							if guard.isQuiesced() {
								return compactionError(core.RelayErrorCodeInvalidState, "relay session is quiescing")
							}
							return claimSubagentRequestsBody(requestSubagents, request.RequestIDs, envelope.ProtocolVersion)
						})
					case core.RelayRequestSetSubagentAdmission:
						if requestSubagents == nil {
							body = compactionError(core.RelayErrorCodeInvalidRequest, "this session has no Mjolnir sub-agent tools")
							break
						}
						held := retainRequestMutation(mutationGuard)
						type admission struct {
							err       error
							quiescing bool
						}
						changed := RelayWriteValue(relay, func(guard *DurableRelay) admission {
							defer releaseRequestMutation(held)
							if guard.isQuiesced() {
								return admission{quiescing: true}
							}
							return admission{err: requestSubagents.SetMutatingAdmission(request.Open)}
						})
						switch {
						case changed.quiescing:
							body = compactionError(core.RelayErrorCodeInvalidState, "relay session is quiescing")
						case changed.err != nil:
							body = compactionError(core.RelayErrorCodeInternal, "change sub-agent admission: "+changed.err.Error())
						default:
							body = core.RelayResponseBodyOk{Payload: core.RelayResponsePayloadSubagentAdmissionChanged{Open: request.Open}}
						}
					case core.RelayRequestWorkerLogReports, core.RelayRequestCrashReports, core.RelayRequestAbortLiveBaseline, core.RelayRequestRetireFinishedKeys, core.RelayRequestListPinnedFinishedKeys, core.RelayRequestAckMailbox, core.RelayRequestAckRetiredLogin, core.RelayRequestAcknowledge, core.RelayRequestAntigravityStop, core.RelayRequestAttach, core.RelayRequestAttachmentPresent, core.RelayRequestAwsCredentialsScope, core.RelayRequestAwsCredentialsState, core.RelayRequestBeginLiveBaseline, core.RelayRequestCommandRetentionStatus, core.RelayRequestCompleteGuardianRequest, core.RelayRequestCompleteHistoryRequest, core.RelayRequestCpuUsage, core.RelayRequestCredentialState, core.RelayRequestDiscardHeldMoveCommands, core.RelayRequestDrainMailbox, core.RelayRequestFileAttachmentPresent, core.RelayRequestGithubTokenState, core.RelayRequestGuardianRequests, core.RelayRequestHello, core.RelayRequestHistoryQuery, core.RelayRequestHistoryRequests, core.RelayRequestHoldInPlaceMoveDispatch, core.RelayRequestInstallAttachment, core.RelayRequestInstallAwsCredentials, core.RelayRequestInstallCredentials, core.RelayRequestInstallFileAttachment, core.RelayRequestInstallGithubToken, core.RelayRequestInstallProjectMemorySnapshot, core.RelayRequestInstallPromptContext, core.RelayRequestInstallSkills, core.RelayRequestInstallSlopcopLogin, core.RelayRequestKeepS3Scan, core.RelayRequestKeepS3Upload, core.RelayRequestPrepareSync, core.RelayRequestProjectMemorySnapshot, core.RelayRequestProjectMemoryTransfer, core.RelayRequestReadAttachment, core.RelayRequestReadCheckpointMailbox, core.RelayRequestReadCheckpointMailboxPage, core.RelayRequestReadCheckpointNativeUse, core.RelayRequestReadCheckpointQuotaInput, core.RelayRequestReadCredentials, core.RelayRequestReadFileAttachment, core.RelayRequestReadLiveBaselinePage, core.RelayRequestReadPendingElicitation, core.RelayRequestReadQueuedCommand, core.RelayRequestReadRetiredLogins, core.RelayRequestReadSyncRange, core.RelayRequestReleaseInPlaceMoveDispatch, core.RelayRequestReleaseSync, core.RelayRequestRemoveAwsCredentials, core.RelayRequestRemoveGithubToken, core.RelayRequestRemoveSlopcopLogin, core.RelayRequestReplaceProjectMemoryTree, core.RelayRequestRequestQuiesce, core.RelayRequestReserveIdle, core.RelayRequestReserveSuspendIdle, core.RelayRequestRespondElicitation, core.RelayRequestRestartHarnessInPlace, core.RelayRequestReviewer, core.RelayRequestSessionTerminal, core.RelayRequestSetOperatorAway, core.RelayRequestSkillsState, core.RelayRequestSlopcopLoginState, core.RelayRequestStatus, core.RelayRequestStopBackgroundTask, core.RelayRequestSubmit, core.RelayRequestSubmitFront, core.RelayRequestSubmitPeerMailbox, core.RelayRequestUpdateCommandRetention, core.RelayRequestWaitForChange:
						panic("unreachable")
					}
				}
				if err := respond(body, operation); err != nil {
					return err
				}
				continue
			case core.RelayRequestRespondElicitation:
				// Form answers can contain private user input. They travel
				// directly to the ACP runtime and never touch relay state.
				var response core.RelayResponseEnvelope
				if message, unavailable := preparationError(&prepSnapshot, "elicitation responses"); unavailable {
					response = unavailableRequest(envelope, message)
				} else {
					response = elicitationResponse(ctx, envelope, requestCommands, relay)
				}
				releaseMutation()
				if err := writeLoggedResponse(writer, &response, sessionID, "respond_elicitation"); err != nil {
					return err
				}
				continue
			case core.RelayRequestStopBackgroundTask:
				var response core.RelayResponseEnvelope
				if message, unavailable := preparationError(&prepSnapshot, "background-task controls"); unavailable {
					response = unavailableRequest(envelope, message)
				} else {
					response = backgroundTaskStopResponse(ctx, envelope, requestCommands, relay, requestStopMonitor, prepSnapshot.state)
				}
				if ctx.Err() != nil {
					return ctx.Err()
				}
				releaseMutation()
				if err := writeLoggedResponse(writer, &response, sessionID, "stop_background_task"); err != nil {
					return err
				}
				continue
			case core.RelayRequestRestartHarnessInPlace:
				var response core.RelayResponseEnvelope
				if message, unavailable := preparationError(&prepSnapshot, "in-place harness restart"); unavailable {
					response = unavailableRequest(envelope, message)
				} else {
					response = restartHarnessInPlaceResponse(ctx, envelope, requestCommands, relay, credentials, relayRoot, shared, preparation)
				}
				if ctx.Err() != nil {
					return ctx.Err()
				}
				releaseMutation()
				if err := writeLoggedResponse(writer, &response, sessionID, "restart_harness_in_place"); err != nil {
					return err
				}
				continue
			default:
			}
			wakesDispatch, hookActivityChanged := false, false
			switch envelope.Request.(type) {
			case core.RelayRequestSubmit, core.RelayRequestSubmitPeerMailbox, core.RelayRequestReserveIdle,
				core.RelayRequestReserveSuspendIdle, core.RelayRequestReleaseInPlaceMoveDispatch:
				wakesDispatch = true
			case core.RelayRequestAckMailbox, core.RelayRequestAntigravityStop:
				hookActivityChanged = true
			default:
			}
			_, isDrain := envelope.Request.(core.RelayRequestDrainMailbox)
			drainAntigravity := isDrain && relay.drainGateIsAntigravity()
			drainHadActiveLease := isDrain && relay.publishedDrainGate().hasActiveLease
			emptyDrain := isEmptyDrain(relay, &envelope)
			change := checkpointChange(envelope.Request)
			operation := core.RelayRequestMethodName(envelope.Request)
			// An attach's state carries the preparation before the relay
			// digests it, so a changed preparation is never mistaken for a
			// state the controller already holds.
			var attachPreparation core.HarnessPreparation
			if preparation != nil {
				attachPreparation = preparation.Borrow().state
			}
			var response core.RelayResponseEnvelope
			var err error
			var reservationCommandID string
			isReservation, suspendReservation := false, false
			park := parkRequestOf(envelope.Request)
			switch reserve := envelope.Request.(type) {
			case core.RelayRequestReserveIdle:
				reservationCommandID, isReservation = reserve.CommandID, true
			case core.RelayRequestReserveSuspendIdle:
				reservationCommandID, isReservation, suspendReservation = reserve.CommandID, true, true
			default:
			}
			// A reservation nobody asked for waits for the look at the
			// processes, as decidePark decides it. The ones left are those
			// somebody asked for, which end the processes by design, and
			// suspend.
			if park != nil {
				response = decidePark(ctx, relay, envelope, *park, attachPreparation, runtime.observer, antigravityRefresh, scanProcesses)
				if ctx.Err() != nil {
					return ctx.Err()
				}
			} else if isReservation {
				// Admission and the reservation happen under the relay lock;
				// a scan in between only supplies the epoch it synchronized
				// to, which the second hold checks against the current one.
				reservationPreparation := attachPreparation
				type immediateReservation struct {
					response *core.RelayResponseEnvelope
				}
				immediate := RelayWriteValue(relay, func(guard *DurableRelay) immediateReservation {
					// A malformed or incompatible request gets its protocol
					// error, never an idle refusal.
					if rejection := guard.envelopeRejection(&envelope); rejection != nil {
						return immediateReservation{&core.RelayResponseEnvelope{
							RequestID:       envelope.RequestID,
							ProtocolVersion: envelope.ProtocolVersion,
							Body:            rejection,
						}}
					}
					if guard.isQuiesced() {
						handled := guard.Handle(envelope)
						return immediateReservation{&handled}
					}
					check, refused := guard.reserveIdleAntigravityCheck(reservationCommandID, suspendReservation, reservationPreparation)
					switch check {
					case reserveIdleProceedDirectly:
						handled := guard.handleWithPreparation(envelope, nil, reservationPreparation)
						return immediateReservation{&handled}
					case reserveIdleRejectNow:
						rejected := guard.reserveIdleAfterAntigravityRefresh(envelope, nil, reservationPreparation)
						return immediateReservation{&rejected}
					case reserveIdleRefuseSuspend:
						return immediateReservation{&core.RelayResponseEnvelope{
							RequestID:       envelope.RequestID,
							ProtocolVersion: envelope.ProtocolVersion,
							Body: core.RelayResponseBodyOk{Payload: core.RelayResponsePayloadSuspendReservation{
								Ordinal: nil, Refused: refused,
							}},
						}}
					case reserveIdleRefreshFirst:
						return immediateReservation{}
					}
					panic(fmt.Sprintf("unclassified Antigravity reservation check %d", check))
				})
				if immediate.response != nil {
					response = *immediate.response
				} else {
					var syncedEpoch *uint64
					if antigravityRefresh != nil {
						syncedEpoch = antigravityRefresh.request(ctx)
					}
					if ctx.Err() != nil {
						return ctx.Err()
					}
					relay.Write(func(guard *DurableRelay) {
						response = guard.reserveIdleAfterAntigravityRefresh(envelope, syncedEpoch, reservationPreparation)
					})
				}
			} else if _, stop := envelope.Request.(core.RelayRequestAntigravityStop); stop {
				response, err = handleAntigravityStop(ctx, relay, envelope, credentials)
			} else {
				response, err = handleRequestWithGate(ctx, relay, envelope, attachPreparation, emptyDrain)
			}
			if err != nil && ctx.Err() != nil {
				// An aborted task is silent, as Rust's dropped future is.
				return ctx.Err()
			}
			if err != nil {
				slog.Error("relay request handling failed", "error", err, "session_id", sessionID, "method", operation)
				return err
			}
			if ok, isOk := response.Body.(core.RelayResponseBodyOk); isOk {
				if _, held := ok.Payload.(core.RelayResponsePayloadInPlaceMoveDispatchHeld); held {
					// Drain every credential RPC that took a read guard
					// before the hold was recorded, before telling the
					// controller it may harvest or overwrite staged profile
					// files.
					credentials.drain()
				}
			}
			// One relay lock decides who owns the relay-local lifecycle work
			// this request may have queued. Until preparation publishes
			// Started, which startBridge does under this same lock, this
			// handler completes checkpoint and Close commands itself, and a
			// Close that sealed the relay cancels preparation so no bridge
			// starts. Once Started is visible here, the coordinator owns them.
			var currentPreparation preparationSnapshot
			if preparation != nil {
				currentPreparation = preparation.Borrow()
			}
			if preparation != nil && currentPreparation.isPending() && !emptyDrain {
				if err := func() error {
					return RelayWriteValue(relay, func(guard *DurableRelay) error {

						// Started is published under this lock, so the check
						// that decides who owns the lifecycle work is repeated
						// under it.
						currentPreparation = preparation.Borrow()
						if !currentPreparation.isPending() || guard.isQuiesced() {
							return nil
						}
						if err := guard.DispatchPreparationLifecycle(); err != nil {
							return err
						}
						if guard.SealedByClose() && preparationCancel != nil {
							preparationCancel()
						}
						return nil
					})
				}(); err != nil {
					return err
				}
			}
			if workerRootWasRemoved(response.Body, relayRoot) {
				// One report is enough; the daemon is already winding down.
				reportFatal(fatal, fmt.Errorf("worker root %s was removed while the relay was serving", relayRoot),
					sessionID, "worker root removed")
			}
			accepted := false
			if ok, isOk := response.Body.(core.RelayResponseBodyOk); isOk {
				switch payload := ok.Payload.(type) {
				case core.RelayResponsePayloadAccepted, core.RelayResponsePayloadPeerMailboxAccepted:
					accepted = true
				case core.RelayResponsePayloadIdleReservation:
					accepted = payload.Ordinal != nil
				case core.RelayResponsePayloadSuspendReservation:
					accepted = payload.Ordinal != nil
				case core.RelayResponsePayloadInPlaceMoveDispatchReleased:
					accepted = true
				default:
				}
			}
			if accepted {
				switch change := change.(type) {
				case CheckpointChangeBegin:
					checkpointBarriers[change.Value] = struct{}{}
				case CheckpointChangeEnded:
					delete(checkpointBarriers, change.Value)
				}
			}
			// A drain changes the lease when it takes one, or returns an
			// expired one.
			drainChangedLease := false
			if ok, isOk := response.Body.(core.RelayResponseBodyOk); isOk {
				if drained, isDrained := ok.Payload.(core.RelayResponsePayloadMailboxDrained); isDrained {
					drainChangedLease = drained.LeaseID != nil
				}
			}
			drainChangedLease = drainChangedLease || (drainHadActiveLease && !relay.publishedDrainGate().hasActiveLease)
			if (wakesDispatch && accepted) || hookActivityChanged || drainChangedLease || drainAntigravity {
				if err := wakeDispatch(relay, dispatchWake); err != nil {
					return err
				}
			}
			overlayPreparationState(&response, &currentPreparation)
			// Dispatch is driven from durable state, not from delivery of the
			// acknowledgement. A controller can disappear after its request
			// reaches the relay but before the response write.
			releaseMutation()
			if err := writeLoggedResponse(writer, &response, sessionID, operation); err != nil {
				return err
			}
		}
	}()
	// An aborted Rust task is dropped at an await inside the serving loop,
	// so the cleanup below never runs for it.
	if err := ctx.Err(); err != nil {
		return err
	}

	if prepared := liveSync; prepared != nil {
		liveSync = nil
		_, err := core.SpawnBlocking(func() struct{} {
			prepared.drop()
			return struct{}{}
		}).Join(context.Background())
		if err != nil {
			return fmt.Errorf("live sync cleanup task stopped: %w", err)
		}
	}
	// Whoever parks the session keeps this connection until the worker is
	// stopped, so nobody will stop it now. It agreed to take no more work, and
	// taking that back could race a stop that is still on its way.
	if parkAsked != nil && RelayWriteValue(relay, func(guard *DurableRelay) bool {
		return relayOptionalStringEqual(guard.quiescedOperation(), parkAsked)
	}) {
		slog.Info("ending the worker: the connection that parked the session ended before it was stopped", "session_id", sessionID)
		relay.parkAbandoned.abandon(relay.root)
	}
	cleanupResult := releaseCheckpointBarriers(relay, dispatchWake, checkpointBarriers)
	var outcome error
	switch {
	case servingResult == nil:
		outcome = cleanupResult
	case cleanupResult == nil:
		outcome = servingResult
	default:
		outcome = fmt.Errorf("also failed to release checkpoint barriers: %s: %w", cleanupResult, servingResult)
	}
	if outcome != nil {
		if info, err := os.Stat(relayRoot); err != nil || !info.IsDir() {
			reportFatal(fatal, fmt.Errorf("worker root %s was removed while the relay was serving", relayRoot),
				sessionID, "worker root removed")
		}
	}
	return outcome
}

// serveQuiesce answers a request_quiesce: it decides on the relay writer
// whether the worker can be stopped for the request, waiting for in-flight
// mutations to end, and hands the request to the coordinator when the
// harness is running. ended is true when the connection went away first.
// The reply is written without waiting for the peer, while the reply guard
// keeps the worker's shutdown back until the answer is on the wire.
func serveQuiesce(ctx context.Context, stream net.Conn, relay *RelayCell, frames <-chan connectionFrame, envelope core.RelayRequestEnvelope, preparation *async.WatchCell[preparationSnapshot], preparationCancel context.CancelFunc, sessionID string, mutationGuard **requestMutationGuard) (ended bool, err error) {
	// The relay protocol is strictly request-then-response per connection:
	// whatever arrives before the answer is the peer going away or breaking it.
	interrupted := func(frame connectionFrame) (bool, error) {
		disconnected, err := frame.disconnected()
		if err != nil {
			return false, err
		}
		if disconnected {
			return true, nil
		}
		return false, errors.New("protocol error: received a request before the request_quiesce response")
	}
	var snapshot preparationSnapshot
	var immediate *core.RelayResponseBody
	var immediateGuard *quiesceReplyGuard
	for {
		changed := relay.mutationGate.changedCh()
		var statusChanged <-chan struct{}
		if preparation != nil {
			statusChanged = preparation.Changed()
		}
		validation := envelope
		request := envelope.Request
		gate := relay.mutationGate
		shutdown := relay.quiesceShutdown
		decisions := newOneshot(func(decision preparationQuiesce) { releaseQuiesceReply(decision.guard) })
		relay.WriteDetached(func(state *DurableRelay) {
			if decisions.isClosed() {
				return
			}
			decisions.send(decideQuiesce(state, &validation, request, preparation, preparationCancel, gate, shutdown))
		})
		var decision preparationQuiesce
		select {
		case decision = <-decisions.receive():
		case frame := <-frames:
			decisions.closeReceiver()
			return interrupted(frame)
		case <-ctx.Done():
			decisions.closeReceiver()
			return false, ctx.Err()
		}
		if !decision.drainMore {
			snapshot, immediate, immediateGuard = decision.snapshot, decision.body, decision.guard
			break
		}
		select {
		case <-changed:
		case frame := <-frames:
			return interrupted(frame)
		case <-statusChanged:
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}
	var body core.RelayResponseBody
	var replyGuard *quiesceReplyGuard
	switch {
	case immediate != nil:
		body, replyGuard = *immediate, immediateGuard
	case snapshot.services != nil:
		reply := newQuiesceReply()
		if snapshot.services.quiesce.send(&quiesceRequest{request: envelope.Request, reply: reply}) != nil {
			body = compactionError(core.RelayErrorCodeInternal, "quiesce coordinator stopped")
			break
		}
		select {
		case answer := <-reply.receive():
			body, replyGuard = answer.body, answer.guard
		case <-reply.senderGone():
			select {
			case answer := <-reply.receive():
				body, replyGuard = answer.body, answer.guard
			default:
				body = compactionError(core.RelayErrorCodeInternal, "quiesce coordinator stopped")
			}
		case frame := <-frames:
			reply.closeReceiver()
			return interrupted(frame)
		case <-ctx.Done():
			reply.closeReceiver()
			return false, ctx.Err()
		}
	default:
		body = compactionError(core.RelayErrorCodeInvalidState, "worker cannot quiesce")
	}
	response := core.RelayResponseEnvelope{
		RequestID:       envelope.RequestID,
		ProtocolVersion: envelope.ProtocolVersion,
		Body:            body,
	}
	releaseRequestMutation(*mutationGuard)
	*mutationGuard = nil
	if replyGuard == nil {
		return false, writeLoggedResponse(stream, &response, sessionID, "request_quiesce")
	}
	delivered, err := tryWriteLoggedResponse(stream, &response, sessionID, "request_quiesce")
	replyGuard.release()
	if err != nil {
		return false, err
	}
	// A reply the peer's backpressure blocked ends the connection: the worker
	// stops for the accepted request, and the controller learns from the
	// receipt.
	return !delivered, nil
}

// decideQuiesce is the writer's decision on one round of a request_quiesce:
// an answer, or "wait for in-flight mutations first". Until the harness is
// prepared (or once the relay is quiesced) the worker answers here itself;
// otherwise the answer comes from the coordinator and body is nil.
func decideQuiesce(state *DurableRelay, validation *core.RelayRequestEnvelope, request core.RelayRequest, preparation *async.WatchCell[preparationSnapshot], preparationCancel context.CancelFunc, gate *quiesceMutationGate, shutdown *quiesceShutdown) preparationQuiesce {
	var snapshot preparationSnapshot
	if preparation != nil {
		snapshot = preparation.Borrow()
	}
	if rejection := state.envelopeRejection(validation); rejection != nil {
		return preparationQuiesce{snapshot: snapshot, body: &rejection}
	}
	if !snapshot.isPending() && !state.isQuiesced() {
		return preparationQuiesce{snapshot: snapshot}
	}
	if answer := quiescePrecheck(state, request, snapshot.state); answer != nil {
		return preparationQuiesce{snapshot: snapshot, body: answer}
	}
	gate.mu.Lock()
	defer gate.mu.Unlock()
	if !state.isQuiesced() && gate.inFlight != 0 {
		return preparationQuiesce{drainMore: true}
	}
	replyGuard := shutdown.tryBeginReply()
	if replyGuard == nil {
		body := compactionError(core.RelayErrorCodeInvalidState, "worker is shutting down")
		return preparationQuiesce{snapshot: snapshot, body: &body}
	}
	fenced := false
	response, stop := acceptCheckedQuiesce(state, request, func(closed bool) {
		gate.quiesced = closed
		fenced = closed
	}, requestQuiescenceOnHost)
	if stop != nil {
		shutdown.recordAccepted(*stop)
	}
	if (fenced || stop != nil) && preparationCancel != nil {
		preparationCancel()
	}
	return preparationQuiesce{snapshot: snapshot, body: &response, guard: replyGuard}
}

// awaitLiveBaseline holds a BeginLiveBaseline until the worker reaches a
// quiescent cut, telling the controller what it waits for. ended is true
// when the connection went away first (Rust: the biased fill_buf branch).
// The reservation is withdrawn on every exit.
func awaitLiveBaseline(relay *RelayCell, frames <-chan connectionFrame, envelope core.RelayRequestEnvelope, writer io.Writer, sessionID string) (LiveBaselineResult, bool, error) {
	releases := relay.Releases()
	var receiver *LiveBaselineReceiver
	relay.Write(func(guard *DurableRelay) {
		receiver = guard.ReserveLiveBaseline()
	})
	defer receiver.Close()
	// A harness that cannot start ends this worker, which ends the wait with
	// the connection.
	var previous []string
	seen := false
	for {
		releases.BorrowAndUpdate()
		var words []l10n.Message
		relay.Read(func(observer *DurableRelay) {
			words = observer.adoptionBlockers()
		})
		blockers := englishBlockers(words)
		if !seen || !slices.Equal(previous, blockers) {
			if len(blockers) > 0 {
				response := core.RelayResponseEnvelope{
					RequestID:       envelope.RequestID,
					ProtocolVersion: envelope.ProtocolVersion,
					Body: core.RelayResponseBodyOk{Payload: core.RelayResponsePayloadLiveBaselineWaiting{
						Blockers: blockers, Words: words,
					}},
				}
				if err := writeLoggedResponse(writer, &response, sessionID, "live_baseline_waiting"); err != nil {
					return LiveBaselineResult{Err: err}, false, nil
				}
			}
			previous, seen = blockers, true
		}
		// The disconnect is checked first, then the cut, then a change. A
		// read error refuses the cut, as Rust's failed fill_buf does; the
		// next read reports it again and ends the connection.
		select {
		case frame := <-frames:
			if _, err := frame.disconnected(); err != nil {
				return LiveBaselineResult{Err: err}, false, nil
			}
			return LiveBaselineResult{}, true, nil
		default:
		}
		select {
		case cut, ok := <-receiver.C():
			if !ok {
				return LiveBaselineResult{Err: errors.New("worker dropped its adoption cut: channel closed")}, false, nil
			}
			return cut, false, nil
		default:
		}
		waitCtx, stopWait := context.WithCancel(context.Background())
		released := make(chan error, 1)
		go func() { released <- releases.Changed(waitCtx) }()
		var outcome *LiveBaselineResult
		var ended bool
		var frameErr error
		// The watcher goroutine sends exactly once. When its branch wins, that
		// send is already consumed; otherwise cancel it and take the send, so
		// the next iteration owns releases alone.
		var changedErr error
		changedDone := false
		select {
		case frame := <-frames:
			_, frameErr = frame.disconnected()
			ended = frameErr == nil
		case cut, ok := <-receiver.C():
			if !ok {
				cut = LiveBaselineResult{Err: errors.New("worker dropped its adoption cut: channel closed")}
			}
			outcome = &cut
		case changedErr = <-released:
			changedDone = true
		}
		stopWait()
		if !changedDone {
			<-released //nolint:errcheck // waits for the watcher; a frame or cut won and decides below
		}
		switch {
		case frameErr != nil:
			return LiveBaselineResult{Err: frameErr}, false, nil
		case ended:
			return LiveBaselineResult{}, true, nil
		case outcome != nil:
			return *outcome, false, nil
		case changedErr != nil:
			return LiveBaselineResult{Err: fmt.Errorf("worker adoption observation stopped: %w", changedErr)}, false, nil
		}
	}
}

// dispatchWakeChannel is the relay's dispatch wake channel (Rust:
// mpsc::channel::<()>(1)). A wake only says durable work may now be
// available, so a full channel already carries it. The coordinator owns the
// receiving side and closes it when it stops, which senders observe.
type dispatchWakeChannel struct {
	wakes     chan struct{}
	closed    chan struct{}
	closeOnce sync.Once
}

// errDispatchWakeClosed is a wake sent after the receiver closed (Rust:
// TrySendError::Closed).
var errDispatchWakeClosed = errors.New("channel closed")

func newDispatchWakeChannel() *dispatchWakeChannel {
	return &dispatchWakeChannel{wakes: make(chan struct{}, 1), closed: make(chan struct{})}
}

// trySend wakes the receiver without waiting. A full channel is success: the
// pending wake says the same thing.
func (w *dispatchWakeChannel) trySend() error {
	select {
	case <-w.closed:
		return errDispatchWakeClosed
	default:
	}
	select {
	case w.wakes <- struct{}{}:
	default:
	}
	return nil
}

// receive is the receiving side.
func (w *dispatchWakeChannel) receive() <-chan struct{} { return w.wakes }

// closeReceiver is Rust's drop of the receiver: later sends fail.
func (w *dispatchWakeChannel) closeReceiver() {
	w.closeOnce.Do(func() { close(w.closed) })
}

// commandChannel is the ACP command channel (Rust: mpsc::channel of
// CommandRequest with capacity acpCommandChannelCapacity). Every sender is in
// this runtime and the ACP runtime receives from receiver(). Dispatch
// reserves capacity before it claims durable work, so out-of-band senders
// (compaction, elicitation answers) compete for the same slots instead of
// stealing one a claim already counted on. A command the closed receiver
// discards is released through releaseCommandRequest.
type commandChannel = channelPair[CommandRequest]

// commandPermit is one reserved slot of a commandChannel (Rust:
// mpsc::Permit).
type commandPermit = *async.MpscPermit[CommandRequest]

func newCommandChannel(capacity int) *commandChannel {
	return newChannelPair(capacity, releaseCommandRequest)
}

// inPlaceHarnessRestartGuard holds the relay's in-place restart reservation
// for one operation. Close releases it unless complete marked the restart
// durably (Rust's Drop).
type inPlaceHarnessRestartGuard struct {
	relay           *RelayCell
	operationID     string
	expectedStoreID string
	completed       bool
}

func (g *inPlaceHarnessRestartGuard) complete() error {
	var err error
	g.relay.Write(func(guard *DurableRelay) {
		err = guard.markInPlaceHarnessRestarted(g.operationID, g.expectedStoreID)
	})
	if err == nil {
		g.completed = true
	}
	return err
}

func (g *inPlaceHarnessRestartGuard) Close() {
	if !g.completed {
		operationID := g.operationID
		g.relay.WriteDetached(func(guard *DurableRelay) {
			guard.cancelInPlaceHarnessRestart(operationID)
		})
	}
}

// committedReloadAction is what the coordinator does to a reload at its
// HarnessRestarting, once the old bridge is retired: commit and apply a
// staged candidate (a non-empty pending.CandidateID) or publish the legacy
// launch, then run the profile configurators and write the supervisor spec.
//
// gitSetup is the reload's Git setup generation. Rust drops the action, and
// with it the TempDir, wherever the reload is discarded; here the
// coordinator claims the action before using it, and the reload's
// acknowledgement (reloadAck) discards one nobody claimed wherever the
// reload is dropped.
type committedReloadAction struct {
	sharedSubagents *sharedSubagents
	root            string
	capabilities    profileCapabilities
	sandbox         gitHarnessSandbox
	pending         core.PendingInPlaceReload
	launchConfig    core.WorkerLaunchConfig
	diskLaunch      core.WorkerLaunchConfig
	environment     map[string]string
	supervisorSpec  AcpSupervisorSpec

	mu       sync.Mutex
	gitSetup *gitSetup
	settled  bool
}

// claim hands the Git setup to the coordinator, once; false when the
// requester already discarded the action.
func (a *committedReloadAction) claim() (*gitSetup, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.settled {
		return nil, false
	}
	a.settled = true
	setup := a.gitSetup
	a.gitSetup = nil
	return setup, true
}

// discard removes the Git setup of an action the coordinator never claimed.
func (a *committedReloadAction) discard() {
	a.mu.Lock()
	setup := a.gitSetup
	a.gitSetup = nil
	a.settled = true
	a.mu.Unlock()
	if setup != nil {
		setup.remove()
	}
}

// HarnessReloadTransition is the harness state an in-place restart installs.
// The coordinator applies it at the restart's HarnessRestarting, after the
// old harness's state is retired and before the replacement bridge starts.
type HarnessReloadTransition struct {
	commit                       *committedReloadAction
	harness                      core.HarnessKind
	claudeLoginPath              *string
	boundaryMailboxHookAvailable bool
	mailboxDeliveryMode          *core.MailboxDeliveryMode
	// reviewTools is whether the committed launch gives the harness the
	// `mj-review` tools; set when the reload commits.
	reviewTools       *bool
	credentials       credentialEndpointResult
	sharedCredentials *sharedCredentials
}

// sharedCredentials is the worker-wide credential endpoint shared across
// proxy connections. Credential requests hold a read guard through their
// filesystem operation. An in-place move drains those requests before
// swapping the endpoint.
type sharedCredentials struct {
	mu    sync.RWMutex
	value credentialEndpointResult
}

func newSharedCredentials(initial credentialEndpointResult) *sharedCredentials {
	return &sharedCredentials{value: initial}
}

// read takes the read guard; call release when the request is done with the
// endpoint.
func (c *sharedCredentials) read() (credentialEndpointResult, func()) {
	c.mu.RLock()
	return c.value, c.mu.RUnlock
}

// write takes the exclusive guard; call release when done.
func (c *sharedCredentials) write() (credentialEndpointResult, func()) {
	c.mu.Lock()
	return c.value, c.mu.Unlock
}

// drain waits for every request holding a read guard.
func (c *sharedCredentials) drain() {
	c.mu.Lock()
	c.mu.Unlock() //nolint:staticcheck // SA2001: waits for the read guards
}

func (c *sharedCredentials) set(updated credentialEndpointResult) {
	c.mu.Lock()
	c.value = updated
	c.mu.Unlock()
}

func (c *sharedCredentials) snapshot() credentialEndpointResult {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.value
}

func backgroundWorkPolicyFor(harness core.HarnessKind) BackgroundWorkPolicy {
	switch harness {
	case core.HarnessKindClaude, core.HarnessKindCodex:
		return BackgroundWorkPolicyAirTasks
	case core.HarnessKindKimi:
		return BackgroundWorkPolicyKimiTasks
	case core.HarnessKindAntigravity:
		return BackgroundWorkPolicyAntigravityTasks
	default:
		return BackgroundWorkPolicyHostedTerminals
	}
}

func harnessTurnPolicyFor(harness core.HarnessKind) HarnessTurnPolicy {
	switch harness {
	case core.HarnessKindClaude:
		return HarnessTurnPolicyClaudeAdapter
	case core.HarnessKindCodex:
		return HarnessTurnPolicyCodexAdapter
	case core.HarnessKindAntigravity:
		return HarnessTurnPolicyAntigravity
	// Kimi reports its own follow-up turns in the native journal, fed by
	// KimiTaskMonitor; there is no ACP signal for them (#1705).
	case core.HarnessKindKimi:
		return HarnessTurnPolicyKimiNative
	default:
		return HarnessTurnPolicyDisabled
	}
}

// reloadErrorResponse answers a reload that ended without starting its
// harness: a failure after the candidate was committed is recorded on the
// hold and answered as ReloadFailedAfterCommit, any other as InvalidState.
func reloadErrorResponse(relay *RelayCell, operationID, message string) core.RelayResponseBody {
	resolution, err := reloadFailureResolution(relay, message)
	switch {
	case err != nil:
		return core.RelayResponseBodyError{Error: core.NewRelayProtocolError(core.RelayErrorCodeInternal,
			fmt.Sprintf("%s; persist reload failure: %v", message, err), false,
			core.RelayErrorDetailReloadFailedAfterCommit{OperationID: operationID})}
	case resolution.Kind == ReloadResolutionFailedAfterCommit:
		return core.RelayResponseBodyError{Error: core.NewRelayProtocolError(core.RelayErrorCodeInternal,
			resolution.Message, false, core.RelayErrorDetailReloadFailedAfterCommit{OperationID: operationID})}
	}
	return compactionError(core.RelayErrorCodeInvalidState, message)
}

// restartHarnessInPlaceResponse answers RestartHarnessInPlace: it restarts
// only the harness bridge under the updated launch configuration while the
// in-place move hold of the operation holds dispatch. From protocol 91 the
// launch is the staged candidate's, committed by the coordinator at the
// restart's HarnessRestarting.
// preparationStatus is the preparation watch a lazily started sub-agent
// socket is published through; nil without one (Rust's preparation_tx).
func restartHarnessInPlaceResponse(ctx context.Context, envelope core.RelayRequestEnvelope, commands *commandChannel, relay *RelayCell, credentials *sharedCredentials, relayRoot string, shared *sharedSubagents, preparationStatus *async.WatchCell[preparationSnapshot]) core.RelayResponseEnvelope {
	return restartHarnessInPlaceResponseWith(ctx, envelope, commands, relay, credentials, relayRoot, shared, preparationStatus, launchPreparationReads())
}

// restartHarnessInPlaceResponseWith is restartHarnessInPlaceResponse with the
// preparation's reads supplied.
func restartHarnessInPlaceResponseWith(ctx context.Context, envelope core.RelayRequestEnvelope, commands *commandChannel, relay *RelayCell, credentials *sharedCredentials, relayRoot string, shared *sharedSubagents, preparationStatus *async.WatchCell[preparationSnapshot], reads harnessPreparationReads) core.RelayResponseEnvelope {
	// Retain the pre-staging handler contract while old reload callers
	// migrate.
	legacyReload := envelope.ProtocolVersion >= core.RelayInPlaceMoveProtocol &&
		envelope.ProtocolVersion < core.RelayStagedInPlaceReloadProtocol
	if !legacyReload {
		if body := core.RelayProtocolRejection(&envelope); body != nil {
			return core.RelayResponseEnvelope{RequestID: envelope.RequestID, ProtocolVersion: envelope.ProtocolVersion, Body: body}
		}
	}
	protocolVersion, requestID := envelope.ProtocolVersion, envelope.RequestID
	request, ok := envelope.Request.(core.RelayRequestRestartHarnessInPlace)
	if !ok {
		panic("unreachable: restartHarnessInPlaceResponse only serves RestartHarnessInPlace")
	}
	answer := func(body core.RelayResponseBody) core.RelayResponseEnvelope {
		return core.RelayResponseEnvelope{RequestID: requestID, ProtocolVersion: protocolVersion, Body: body}
	}
	staged := protocolVersion >= core.RelayStagedInPlaceReloadProtocol
	// The guard is built on the relay writer, together with the admission it
	// answers to, so a reservation never exists without a guard to release it.
	type admission struct {
		guard   *inPlaceHarnessRestartGuard
		refusal *core.RelayProtocolError
	}
	admitted := RelayWriteValue(relay, func(guard *DurableRelay) admission {
		decision, refusal := guard.admitInPlaceHarnessRestart(request.OperationID, request.ExpectedStoreID)
		if refusal != nil {
			return admission{refusal: refusal}
		}
		if decision == InPlaceHarnessRestartAlreadyRestarted {
			return admission{}
		}
		return admission{guard: &inPlaceHarnessRestartGuard{
			relay:           relay,
			operationID:     request.OperationID,
			expectedStoreID: request.ExpectedStoreID,
		}}
	})
	if admitted.refusal != nil {
		return answer(core.RelayResponseBodyError{Error: *admitted.refusal})
	}
	restartGuard := admitted.guard
	if restartGuard == nil {
		return answer(core.RelayResponseBodyOk{Payload: core.RelayResponsePayloadHarnessRestartedInPlace{}})
	}
	defer restartGuard.Close()
	if commands == nil {
		return answer(compactionError(core.RelayErrorCodeInvalidState,
			"session is closed; no ACP runtime can restart the harness in place"))
	}
	if staged {
		var validation error
		if request.CandidateID == nil {
			validation = errors.New("staged reload requires candidate_id")
		} else {
			_, validation = validateReloadCandidate(relayRoot, *request.CandidateID, restartGuard.operationID, restartGuard.expectedStoreID)
		}
		if validation != nil {
			return answer(compactionError(core.RelayErrorCodeInvalidState, validation.Error()))
		}
	}
	var candidatesDir *os.File
	if staged {
		path := filepath.Join(relayRoot, runtimeReloadLayout().candidates)
		if dir, err := core.OpenDirNoFollow(path); err != nil {
			// The candidate can still be retired; the startup sweep will
			// reclaim it without a live handle.
			slog.Warn("could not anchor the reload candidates directory for cleanup", "path", path, "error", err.Error())
		} else {
			candidatesDir = dir
		}
	}
	candidatesHanded := false
	defer func() {
		if candidatesDir != nil && !candidatesHanded {
			candidatesDir.Close() //nolint:errcheck // directory handle: nothing is written through it
		}
	}()
	// sweepRetired: a committed reload renames the candidate before the
	// replacement bridge starts. Sweep it for every outcome after the
	// commit, including a startup failure or an unknown resolution; before a
	// commit this is a no-op. The deletion belongs to this worker's GC, never
	// to the committed reload. It runs detached, so a stalled delete never
	// holds the worker open; the startup sweep retries anything it loses.
	sweepRetired := func() {
		if candidatesDir == nil || request.CandidateID == nil {
			return
		}
		candidatesHanded = true
		candidates, candidateID := candidatesDir, *request.CandidateID
		go func() {
			defer candidates.Close() //nolint:errcheck // directory handle: nothing is written through it
			sweepRetiredCandidateIn(candidates, candidateID)
		}()
	}
	writer, busy := tryAcquirePreparationWriter(relay.preparationWriter, "in-place harness restart "+restartGuard.operationID)
	if busy != nil {
		return answer(core.RelayResponseBodyError{Error: *busy})
	}
	defer writer.release()
	launchConfig := request.LaunchConfig
	if staged {
		path := filepath.Join(relayRoot, runtimeReloadLayout().candidates, *request.CandidateID, runtimeReloadLayout().settings)
		launch, err := core.WorkerLaunchConfigRead(path)
		if err != nil {
			return answer(compactionError(core.RelayErrorCodeInvalidState, "read candidate launch: "+err.Error()))
		}
		launchConfig = launch
	}
	diskLaunch := launchConfig
	startupDirectory, getwdErr := os.Getwd()
	if getwdErr != nil {
		return answer(compactionError(core.RelayErrorCodeInvalidState, fmt.Sprintf("resolve worker startup directory: %v", getwdErr)))
	}
	initializeLaunchEnvironment(&launchConfig, startupDirectory)
	if err := enforceExecutionPolicy(&launchConfig); err != nil {
		return answer(compactionError(core.RelayErrorCodeInvalidState,
			fmt.Sprintf("enforce execution policy for in-place harness restart: %v", err)))
	}
	type preparedEnvironment struct {
		environment *preparedHarnessEnvironment
		err         error
	}
	preparation := preparationWriterTrack(ctx, writer, func(prepCtx context.Context) preparedEnvironment {
		environment, err := prepareHarnessPrivateWith(prepCtx, relayRoot, &launchConfig, relay, nil, false, reads)
		return preparedEnvironment{environment, err}
	})
	if preparation.err != nil {
		return answer(compactionError(core.RelayErrorCodeInvalidState, fmt.Sprintf("prepare updated harness launch: %v", preparation.err)))
	}
	environment := preparation.environment
	prepared := environment.launch
	// A worker started without a sub-agent endpoint opens it now, once the
	// launch is prepared, so a reload that brings in sub-agent tools finds it.
	// The socket itself follows the committed launch.
	if (environment.subagentRole != nil || launchConfig.GithubSubscribe) && shared.currentEndpoint() == nil {
		if _, err := shared.ensureEndpoint(core.CurrentRuntime(), relayRoot, relay,
			launchConfig.SubagentKind, launchConfig.HandbackTool, false, preparationStatus); err != nil {
			prepared.Release()
			if environment.gitSetup != nil {
				environment.gitSetup.remove()
			}
			return answer(compactionError(core.RelayErrorCodeInvalidState, "start sub-agent socket: "+err.Error()))
		}
	}
	supervisorPath := filepath.Join(relayRoot, "acp-supervisor.json")
	sessionDirectories := environment.sessionDirectories
	updatedEndpoint, updatedEndpointErr := credentialEndpoint(&launchConfig)
	updatedCredentials := credentialEndpointResult{endpoint: updatedEndpoint, err: updatedEndpointErr}
	updatedHarness := launchConfig.Harness
	candidateID := ""
	if request.CandidateID != nil {
		candidateID = *request.CandidateID
	}
	action := &committedReloadAction{
		sharedSubagents: shared,
		root:            relayRoot,
		capabilities: profileCapabilities{
			managedSubagent: environment.managedSubagent,
			subagentRole:    environment.subagentRole,
			reviewTools:     launchConfig.ReviewTools(),
		},
		pending: core.PendingInPlaceReload{
			OperationID:     restartGuard.operationID,
			ExpectedStoreID: restartGuard.expectedStoreID,
			CandidateID:     candidateID,
		},
		gitSetup:       environment.gitSetup,
		launchConfig:   launchConfig,
		diskLaunch:     diskLaunch,
		environment:    maps.Clone(prepared.environment),
		sandbox:        environment.sandbox(),
		supervisorSpec: prepared.Spec,
	}
	// The coordinator edits its own copy of the spec's environment (Rust
	// clones the spec); the reload below carries the prepared one.
	action.supervisorSpec.Environment = maps.Clone(prepared.Spec.Environment)
	transition := &HarnessReloadTransition{
		commit:                       action,
		harness:                      updatedHarness,
		boundaryMailboxHookAvailable: environment.boundaryMailboxHookAvailable,
		mailboxDeliveryMode:          environment.mailboxDeliveryMode,
		credentials:                  updatedCredentials,
		sharedCredentials:            credentials,
	}
	if updatedHarness == core.HarnessKindClaude {
		if path, ok := core.ClaudeOauthLoginPath(launchConfig.Environment); ok {
			transition.claudeLoginPath = &path
		}
	}
	writer.gate.setStep("reload harness", time.Now())
	resolved := make(chan ReloadResolution, 1)
	reload := CommandRequestReloadLaunchConfig{
		IdleFor:       request.IdleFor,
		LoginRecovery: request.LoginRecovery,
		// The coordinator reconciles the service at committed reload
		// admission.
		UtilMCPSocket: nil,
		SubagentMCPSocket: launchSubagentMcpSocket(relayRoot, &launchConfig, environment.subagentRole,
			environment.profileRegistration),
		ManagedSubagent:       environment.managedSubagent,
		LaunchConfig:          &launchConfig,
		Environment:           prepared.environment,
		AdditionalDirectories: slices.Clone(sessionDirectories.additional),
		ToolCacheDirectories:  slices.Clone(sessionDirectories.toolCache),
		SupervisorSpec:        &ReloadSupervisorSpec{Path: supervisorPath, Spec: prepared.Spec},
		Leases:                prepared,
		OnRestart:             transition,
		Resolved:              newReloadAckFor(resolved, action),
	}
	if err := commands.Send(ctx, reload); err != nil {
		prepared.Release()
		action.discard()
		sweepRetired()
		return answer(reloadErrorResponse(relay, restartGuard.operationID, "ACP runtime is unavailable for in-place harness restart"))
	}
	var resolution ReloadResolution
	var resolutionOK bool
	select {
	case resolution, resolutionOK = <-resolved:
	case <-ctx.Done():
		// Aborted while the reload is in flight: Rust drops the request
		// there, and the reload stays the coordinator's to apply or drop.
		return answer(compactionError(core.RelayErrorCodeInvalidState, "in-place harness restart aborted"))
	}
	if !resolutionOK || resolution.Kind != ReloadResolutionStarted {
		if resolutionOK && resolution.Kind == ReloadResolutionBusy {
			return answer(core.RelayError(core.RelayErrorCodeInvalidState, resolution.Message, true, nil))
		}
		if resolutionOK && resolution.Kind == ReloadResolutionLoginRecoverySuperseded {
			return answer(core.RelayResponseBodyError{Error: core.NewRelayProtocolError(core.RelayErrorCodeInvalidState,
				resolution.Message, false, core.RelayErrorDetailLoginRecoverySuperseded{OperationID: restartGuard.operationID})})
		}
		// The reload has ended; its acknowledgement discarded a transition
		// the coordinator did not claim.
		message := "ACP runtime stopped before completing in-place harness restart"
		if resolutionOK {
			message = resolution.Message
		}
		sweepRetired()
		return answer(reloadErrorResponse(relay, restartGuard.operationID, message))
	}
	if err := restartGuard.complete(); err != nil {
		sweepRetired()
		return answer(compactionError(core.RelayErrorCodeInternal, fmt.Sprintf("persist in-place harness restart state: %v", err)))
	}
	sweepRetired()
	return answer(core.RelayResponseBodyOk{Payload: core.RelayResponsePayloadHarnessRestartedInPlace{}})
}
