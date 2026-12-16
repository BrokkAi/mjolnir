// Port of mj-session-runtime/src/session_manager/channels.rs.

package sessionruntime

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"sync"

	"github.com/BrokkAi/acp-go/schema"
	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// SyncInputs is what a session's live sync captures: its repositories and the
// report directories.
type SyncInputs struct {
	Repositories      []core.SyncRepository
	ReportDirectories []string
}

// SyncInputsFromRepositories is Rust's `From<Vec<SyncRepository>>`: the
// repositories with no report directories.
func SyncInputsFromRepositories(repositories []core.SyncRepository) SyncInputs {
	return SyncInputs{Repositories: repositories, ReportDirectories: []string{}}
}

// SyncRepositoryProvider answers which repositories a session's live sync
// captures, and where and with what policy: the daemon installs one on the
// session manager. A nil repositories argument (Rust's None) resolves them
// through the provider; a non-nil one uses exactly the supplied list,
// including an empty list for native-only capture.
type SyncRepositoryProvider func(sessionID string, repositories *[]core.SyncRepository) (SyncInputs, error)

// SessionManagerUpdate is one session's latest view.
type SessionManagerUpdate struct {
	// RawObservation is the daemon-only cache input captured before
	// model-policy projection. Never sent on the wire.
	RawObservation *core.SharedSnapshot[core.RelayOperationalState]
	SessionID      string
	View           client.ManagedSessionView
}

// SessionManagerUpdateFromView is a view update from a client surface.
func SessionManagerUpdateFromView(sessionID string, view client.ManagedSessionView) SessionManagerUpdate {
	return SessionManagerUpdate{SessionID: sessionID, View: view}
}

// SessionCpuTable is the per-session CPU feed's current table.
type SessionCpuTable = core.SnapshotMap[string, wiretypes.SessionCpuView]

// SessionManagerChannels are the ends a control surface holds on a spawned
// session manager.
type SessionManagerChannels struct {
	SessionCPU *async.WatchReceiver[SessionCpuTable]
	Targets    *async.WatchSender[[]sessiontypes.RelaySessionTarget]
	Control    SessionManagerControl
	Updates    *SessionManagerUpdates
	Shutdown   *SessionManagerShutdown
}

// RemoteSessionManagerChannels is the client-side half of a remotely owned
// session manager.
//
// The daemon remains the only process with relay connections. A control
// surface publishes the daemon's latest views here and forwards requests from
// RemoteSessionRequests over its authenticated transport.
type RemoteSessionManagerChannels struct {
	Targets   *async.WatchSender[[]sessiontypes.RelaySessionTarget]
	Control   SessionManagerControl
	Updates   *SessionManagerUpdates
	Shutdown  *SessionManagerShutdown
	Publisher RemoteSessionPublisher
	Requests  *RemoteSessionRequests
}

// RemoteSessionPublisher publishes the daemon's latest views to the remote
// manager. It is copied freely.
type RemoteSessionPublisher struct {
	Updates *async.Unbounded[RemoteManagerUpdate]
}

func (p RemoteSessionPublisher) Publish(ctx context.Context, sessionID string, view client.ManagedSessionView) error {
	if err := p.Updates.Send(RemoteManagerUpdatePublish{SessionID: sessionID, View: view}); err != nil {
		return fmt.Errorf("remote session manager stopped: %w", err)
	}
	return nil
}

func (p RemoteSessionPublisher) TryPublish(sessionID string, view client.ManagedSessionView) error {
	if err := p.Updates.Send(RemoteManagerUpdatePublish{SessionID: sessionID, View: view}); err != nil {
		return fmt.Errorf("remote session manager update queue is unavailable: %w", err)
	}
	return nil
}

// RemoteSessionRequests carries the requests a remote manager's handles make.
type RemoteSessionRequests struct {
	Requests *async.MpscReceiver[RemoteSessionRequest]
}

// Recv waits for the next request; false when the manager has stopped or ctx
// ended.
func (r *RemoteSessionRequests) Recv(ctx context.Context) (RemoteSessionRequest, bool) {
	return r.Requests.Recv(ctx)
}

// RemoteSessionRequest is a request a remote manager forwards to the daemon:
// a sealed interface over the RemoteSessionRequest* variants.
//
//sumtype:decl
type RemoteSessionRequest interface{ isRemoteSessionRequest() }

// RemoteSessionRequestSubmit forwards a submit.
type RemoteSessionRequestSubmit struct {
	SessionID string
	CommandID string
	Command   core.RelayCommand
	Reply     *async.OneshotSender[ClientSubmitReply]
}

// RemoteSessionRequestSync forwards a sync.
type RemoteSessionRequestSync struct {
	SessionID string
	Reply     *async.OneshotSender[error]
}

// RemoteSessionRequestRespondElicitation forwards an elicitation answer.
type RemoteSessionRequestRespondElicitation struct {
	SessionID     string
	ElicitationID string
	Response      core.ElicitationResponse
	Reply         *async.OneshotSender[error]
}

// RemoteSessionRequestStopBackgroundTask forwards a background task stop.
type RemoteSessionRequestStopBackgroundTask struct {
	SessionID        string
	BackgroundTaskID string
	Reply            *async.OneshotSender[error]
}

// RemoteSessionRequestReviewer forwards a reviewer action.
type RemoteSessionRequestReviewer struct {
	SessionID string
	// Role is which reviewing role the action drives; nil is the default one.
	Role   *string
	Action client.ReviewerAction
	Reply  *async.OneshotSender[async.Result[client.ReviewerOutcome]]
}

func (RemoteSessionRequestSubmit) isRemoteSessionRequest()             {}
func (RemoteSessionRequestSync) isRemoteSessionRequest()               {}
func (RemoteSessionRequestRespondElicitation) isRemoteSessionRequest() {}
func (RemoteSessionRequestStopBackgroundTask) isRemoteSessionRequest() {}
func (RemoteSessionRequestReviewer) isRemoteSessionRequest()           {}

// RemoteSessionRequestSessionID is the session this request acts on.
// Requests for one session have to be carried out in the order they were
// made.
func RemoteSessionRequestSessionID(request RemoteSessionRequest) string {
	switch request := request.(type) {
	case RemoteSessionRequestSubmit:
		return request.SessionID
	case RemoteSessionRequestSync:
		return request.SessionID
	case RemoteSessionRequestRespondElicitation:
		return request.SessionID
	case RemoteSessionRequestStopBackgroundTask:
		return request.SessionID
	case RemoteSessionRequestReviewer:
		return request.SessionID
	}
	panic(fmt.Sprintf("unknown remote session request %T", request))
}

// RemoteSessionRequestReject answers a request that will not be forwarded.
func RemoteSessionRequestReject(request RemoteSessionRequest, message string) {
	// A receiver that is gone has no one left to tell.
	switch request := request.(type) {
	case RemoteSessionRequestSubmit:
		request.Reply.Send(ClientSubmitReply{Failure: &client.SubmitFailure{Message: message}})
	case RemoteSessionRequestSync:
		request.Reply.Send(errors.New(message))
	case RemoteSessionRequestRespondElicitation:
		request.Reply.Send(errors.New(message))
	case RemoteSessionRequestStopBackgroundTask:
		request.Reply.Send(errors.New(message))
	case RemoteSessionRequestReviewer:
		request.Reply.Send(async.Result[client.ReviewerOutcome]{Err: errors.New(message)})
	}
}

// Admission bounds include running work, queued work, and dispatcher
// messages.
const (
	requestsPerStream = 32
	requestsTotal     = 256
)

// forwardRequest is one admitted request's forwarding work (Rust's boxed
// future).
type forwardRequest func(ctx context.Context)

// requestBudgets counts admitted requests per stream; the mutex is Rust's
// Arc<Mutex<HashMap>>.
type requestBudgets struct {
	mu     sync.Mutex
	counts map[SessionRequestStream]int
}

// SessionRequestOrder: one supervisor drains accepted requests even when its
// bridge disconnects. Each primary/reviewer stream runs in order,
// independently of other streams. Dropping the bridge closes admission but
// leaves its supervisor draining: disconnecting a caller cannot cancel a
// mutation that may already be accepted. Owners that can await shutdown use
// Drain to observe that completion.
type SessionRequestOrder struct {
	sender  async.MpscSender[orderedRequest]
	budgets *requestBudgets
	// admission is the supervisor's queue; closing it ends admission while
	// the supervisor drains what was accepted (Rust drops the sender).
	admission  *async.MpscReceiver[orderedRequest]
	supervisor *core.JoinHandle[struct{}]
}

// SessionRequestStream identifies an ordered request stream: the primary
// stream of a session, or a reviewer stream of a session and optional role.
// It is comparable, so it keys maps.
type SessionRequestStream struct {
	SessionID string
	// Reviewer is true for a reviewer stream.
	Reviewer bool
	// HasRole and Role name the reviewer's role (HasRole false is the default
	// role); both are ignored for the primary stream.
	HasRole bool
	Role    string
}

// requestPermit holds one admitted request's budget until released.
type requestPermit struct {
	budgets *requestBudgets
	stream  SessionRequestStream
}

func (p *requestPermit) release() {
	p.budgets.mu.Lock()
	defer p.budgets.mu.Unlock()
	count, admitted := p.budgets.counts[p.stream]
	if !admitted {
		panic("admitted request")
	}
	if count--; count == 0 {
		delete(p.budgets.counts, p.stream)
	} else {
		p.budgets.counts[p.stream] = count
	}
}

type orderedRequest struct {
	permit  *requestPermit
	forward forwardRequest
}

// NewSessionRequestOrder starts the supervisor.
func NewSessionRequestOrder() *SessionRequestOrder {
	sender, requests := async.NewMpsc[orderedRequest](requestsTotal)
	supervisor := core.Spawn(func() struct{} {
		superviseRequests(context.Background(), requests)
		return struct{}{}
	})
	return &SessionRequestOrder{
		sender:     sender,
		budgets:    &requestBudgets{counts: map[SessionRequestStream]int{}},
		admission:  requests,
		supervisor: supervisor,
	}
}

// Dispatch admits request and runs forward on it in stream order. Overload is
// an explicit non-admission (the request is rejected), never ambiguous
// delivery.
func (o *SessionRequestOrder) Dispatch(request RemoteSessionRequest, forward func(ctx context.Context, request RemoteSessionRequest)) {
	stream := SessionRequestStream{SessionID: RemoteSessionRequestSessionID(request)}
	if reviewer, ok := request.(RemoteSessionRequestReviewer); ok {
		stream = SessionRequestStream{SessionID: reviewer.SessionID, Reviewer: true}
		if reviewer.Role != nil {
			stream.HasRole, stream.Role = true, *reviewer.Role
		}
	}
	budgets := o.budgets
	budgets.mu.Lock()
	total := 0
	for _, count := range budgets.counts {
		total += count
	}
	if budgets.counts[stream] >= requestsPerStream || total >= requestsTotal {
		budgets.mu.Unlock()
		RemoteSessionRequestReject(request, "session request queue is full; request was not accepted")
		return
	}
	// Reserve the bounded channel before the request is forwarded, so even a
	// failed supervisor can refuse with a definite non-delivery. The count
	// rises under the same hold, so the supervisor cannot release the permit
	// before it exists.
	ordered := orderedRequest{
		permit:  &requestPermit{budgets: budgets, stream: stream},
		forward: func(ctx context.Context) { forward(ctx, request) },
	}
	if err := o.sender.TrySend(ordered); err != nil {
		budgets.mu.Unlock()
		RemoteSessionRequestReject(request, "session request dispatcher is unavailable; request was not accepted")
		return
	}
	budgets.counts[stream]++
	budgets.mu.Unlock()
}

// Close ends admission and leaves the supervisor draining what it accepted:
// disconnecting a caller cannot cancel a mutation that may already be
// accepted (Rust's Drop of the bridge).
func (o *SessionRequestOrder) Close() {
	o.admission.Close()
}

// Drain closes admission and waits for all admitted work, including queued
// work.
func (o *SessionRequestOrder) Drain(ctx context.Context) error {
	o.Close()
	if _, err := o.supervisor.Join(ctx); err != nil {
		return fmt.Errorf("session request supervisor failed: %w", err)
	}
	return nil
}

// requestCompletion is one forwarded request finishing: its stream and the
// failure of its task, if it panicked.
type requestCompletion struct {
	stream  SessionRequestStream
	failure error
}

// superviseRequests runs each stream's requests one at a time, in order,
// beside the other streams, until admission closed and all admitted work
// finished. ctx is the context of the forwarded work.
func superviseRequests(ctx context.Context, requests *async.MpscReceiver[orderedRequest]) {
	incoming := make(chan orderedRequest)
	go func() {
		defer close(incoming)
		for {
			request, ok := requests.Recv(ctx)
			if !ok {
				return
			}
			incoming <- request
		}
	}()
	completions := make(chan requestCompletion)
	running := map[SessionRequestStream]bool{}
	pending := map[SessionRequestStream][]orderedRequest{}
	tasks := 0
	start := func(request orderedRequest) {
		stream := request.permit.stream
		running[stream] = true
		tasks++
		go func() {
			var failure error
			defer func() {
				if recovered := recover(); recovered != nil {
					failure = fmt.Errorf("task panicked: %v", recovered)
				}
				request.permit.release()
				completions <- requestCompletion{stream: stream, failure: failure}
			}()
			request.forward(ctx)
		}()
	}
	complete := func(completed requestCompletion) {
		tasks--
		if completed.failure != nil {
			slog.Error("session request task failed", "stream", completed.stream, "error", completed.failure)
		}
		delete(running, completed.stream)
		if queue := pending[completed.stream]; len(queue) > 0 {
			start(queue[0])
			if queue = queue[1:]; len(queue) == 0 {
				delete(pending, completed.stream)
			} else {
				pending[completed.stream] = queue
			}
		}
	}
	incomingOpen := incoming
	for incomingOpen != nil || tasks > 0 {
		// Reap ready tasks before accepting another message; completed task
		// records cannot accumulate behind a continuously busy producer.
		select {
		case completed := <-completions:
			complete(completed)
			continue
		default:
		}
		select {
		case completed := <-completions:
			complete(completed)
		case request, ok := <-incomingOpen:
			switch {
			case !ok:
				incomingOpen = nil
			case running[request.permit.stream]:
				stream := request.permit.stream
				pending[stream] = append(pending[stream], request)
			default:
				start(request)
			}
		}
	}
}

// SessionManagerShutdown is the exclusive owner of the manager task and every
// relay actor below it.
//
// Long-running control surfaces explicitly call Shutdown before their
// runtime goes away. Close is Rust's Drop: an aborting fallback for tests and
// early-return paths that cannot wait.
type SessionManagerShutdown struct {
	// Signal is Rust's Option<oneshot::Sender<()>>: sent once to ask the
	// manager to stop; nil once used.
	Signal *async.OneshotSender[struct{}]
	// Task is the manager task; nil once awaited or aborted.
	Task *core.JoinHandle[struct{}]
}

// Shutdown signals the manager and waits for its task.
func (s *SessionManagerShutdown) Shutdown(ctx context.Context) error {
	s.signal()
	task := s.Task
	s.Task = nil
	if task != nil {
		if _, err := task.Join(ctx); err != nil {
			return fmt.Errorf("session manager shutdown task failed: %w", err)
		}
	}
	return nil
}

// signal asks the manager to stop, once.
func (s *SessionManagerShutdown) signal() {
	if s.Signal != nil {
		// A manager that already stopped has nothing left to tell.
		s.Signal.Send(struct{}{})
		s.Signal = nil
	}
}

// Close signals the manager and abandons its task (Rust's Drop signals and
// aborts it). The signal ends the manager task by itself: it stops its actors
// and returns, so nothing is left to abort.
func (s *SessionManagerShutdown) Close() {
	s.signal()
	s.Task = nil
}

// CoalescedUpdateSender publishes a session's latest view into the update
// mailbox, keeping at most one pending update per session. Copy it by value:
// the shared state is behind its pointers.
type CoalescedUpdateSender struct {
	SessionGate        *core.RecoveryGate
	CredentialWakes    *CredentialWakes
	HarnessFailure     *async.OnceLock[HarnessFailureHandler]
	SessionUnreachable *async.OnceLock[func(string)]
	GuardianStage1     *async.OnceLock[GuardianStage1]
	GuardianStats      *async.OnceLock[GuardianStatsRecorder]
	SyncRepositories   *async.OnceLock[SyncRepositoryProvider]
	KeepS3Sync         *async.OnceLock[KeepS3SyncProvider]
	// PendingObservations holds a continuation check's newest raw cache
	// input until publication.
	PendingObservations *pendingObservations
	LastRawOptions      *lastRawOptions
	ModelPolicies       *async.WatchSender[map[string]SessionModelPolicy]
	CPU                 *async.WatchSender[SessionCpuTable]
	producers           *producerRegistry
	producer            *updateProducer
	Delegation          *DelegationSender
	History             HistoryExecutor
	Observer            *DelegationPublisher
	Mailbox             *UpdateMailbox
	Wake                async.MpscSender[struct{}]
}

// pendingObservations is Rust's `Arc<Mutex<BTreeMap<String,
// SharedSnapshot<RelayOperationalState>>>>`.
type pendingObservations struct {
	mu    sync.Mutex
	items map[string]core.SharedSnapshot[core.RelayOperationalState]
}

// lastRawOptions is Rust's `Arc<Mutex<Option<Arc<Vec<SessionConfigOption>>>>>`.
type lastRawOptions struct {
	mu    sync.Mutex
	value *[]schema.SessionConfigOption
}

// producerRegistry is Rust's `Arc<Mutex<BTreeMap<String, Arc<()>>>>`: the
// identity token of each session's current CPU producer.
type producerRegistry struct {
	mu     sync.Mutex
	tokens map[string]*producerIdentity
}

// producerIdentity is the token whose pointer identifies one producer. It has
// a byte so that two tokens never share an address (zero-size values may).
type producerIdentity struct{ _ byte }

type updateProducer struct {
	cpu       *async.WatchSender[SessionCpuTable]
	registry  *producerRegistry
	sessionID string
	identity  *producerIdentity
}

// close is Rust's Drop: it clears the session's CPU entry if this producer is
// still the registered one.
func (p *updateProducer) close() {
	p.registry.mu.Lock()
	defer p.registry.mu.Unlock()
	if p.registry.tokens[p.sessionID] != p.identity {
		return
	}
	delete(p.registry.tokens, p.sessionID)
	p.cpu.SendIfModified(func(table *SessionCpuTable) bool {
		_, removed := table.Remove(p.sessionID)
		return removed
	})
}

// SessionManagerUpdates coalesces streaming updates between changes of
// attention. One consumer receives those changes in first-pending order.
type SessionManagerUpdates struct {
	Mailbox *UpdateMailbox
	Wake    *async.MpscReceiver[struct{}]
	// deliveredWork keeps the update's upgrade work owned until the consumer
	// asks for another one. Its completion edge can schedule a review or
	// continuation in the meantime.
	deliveredWork *core.UpgradeWork
}

// PendingUpdate is a queued update with the upgrade work that covers its
// delivery.
type PendingUpdate struct {
	update SessionManagerUpdate
	work   *core.UpgradeWork
}

// UpdateMailbox holds each session's pending update and the order sessions
// became pending in. Mu guards all of it; it is shared by the senders and the
// one consumer.
type UpdateMailbox struct {
	Mu      sync.Mutex
	Pending map[string]*PendingUpdate
	ready   []*PendingUpdate
}

// NewUpdateMailbox is an empty mailbox (Rust's Default).
func NewUpdateMailbox() *UpdateMailbox {
	return &UpdateMailbox{Pending: map[string]*PendingUpdate{}}
}

// The daemon must see changes to worker-owned requests, completions and
// connection status. Ordinary streaming updates can replace the latest
// pending view without crossing one of those transitions.
func coalescibleViews(a, b client.ManagedSessionView) bool {
	if a.Connected != b.Connected || (a.Error == nil) != (b.Error == nil) || a.Error != nil && a.Error.Kind != b.Error.Kind {
		return false
	}
	x, y := a.Snapshot, b.Snapshot
	if x == nil || y == nil {
		return x == y
	}
	if !slices.EqualFunc(x.Materialized.PendingElicitations, y.Materialized.PendingElicitations, func(a, b core.ElicitationRequest) bool { return a.Equal(&b) }) {
		return false
	}
	left, right := x.Operational.Get(), y.Operational.Get()
	if left.SupportsNotificationStack() != right.SupportsNotificationStack() {
		return false
	}
	if left.SupportsNotificationStack() {
		return left.NotificationStack.Revision == right.NotificationStack.Revision
	}
	return reflect.DeepEqual(left.OpenRequest, right.OpenRequest) && reflect.DeepEqual(left.Assessment, right.Assessment) &&
		reflect.DeepEqual(x.Materialized.LastTurnOutcome, y.Materialized.LastTurnOutcome)
}

// enqueue replaces a coalescible view in place. A new transition joins the
// tail so it cannot overtake another session. The caller holds Mu.
func (m *UpdateMailbox) enqueue(pending *PendingUpdate) {
	id := pending.update.SessionID
	if previous := m.Pending[id]; previous != nil && coalescibleViews(previous.update.View, pending.update.View) {
		if pending.update.RawObservation == nil {
			pending.update.RawObservation = previous.update.RawObservation
		}
		previous.work.Release()
		*previous = *pending
		return
	}
	m.Pending[id] = pending
	m.ready = append(m.ready, pending)
}

// remove invalidates all undelivered views of a replaced producer.
func (m *UpdateMailbox) remove(sessionID string) {
	if m.Pending[sessionID] == nil {
		return
	}
	delete(m.Pending, sessionID)
	m.ready = slices.DeleteFunc(m.ready, func(queued *PendingUpdate) bool {
		if queued.update.SessionID != sessionID {
			return false
		}
		queued.work.Release()
		return true
	})
}

func (m *UpdateMailbox) pop() *PendingUpdate {
	if len(m.ready) == 0 {
		return nil
	}
	pending := m.ready[0]
	m.ready[0] = nil
	m.ready = m.ready[1:]
	if id := pending.update.SessionID; m.Pending[id] == pending {
		delete(m.Pending, id)
	}
	return pending
}

// ForActor is a sender for one actor, with its own CPU producer identity.
func (s CoalescedUpdateSender) ForActor(sessionID string) CoalescedUpdateSender {
	if s.producer != nil {
		panic("only the manager registers producers")
	}
	identity := &producerIdentity{}
	s.producers.mu.Lock()
	defer s.producers.mu.Unlock()
	s.producers.tokens[sessionID] = identity
	s.CPU.SendIfModified(func(table *SessionCpuTable) bool {
		_, removed := table.Remove(sessionID)
		return removed
	})
	// Replacing a producer also invalidates its undelivered observation.
	s.Mailbox.Mu.Lock()
	s.Mailbox.remove(sessionID)
	s.Mailbox.Mu.Unlock()
	sender := s
	sender.LastRawOptions = &lastRawOptions{}
	sender.producer = &updateProducer{
		cpu:       s.CPU,
		registry:  s.producers,
		sessionID: sessionID,
		identity:  identity,
	}
	return sender
}

// Release is Rust dropping this sender's last copy at the end of its actor:
// the producer stops owning the session's CPU entry, and the delegation
// observer publishes the session's end.
func (s CoalescedUpdateSender) Release() {
	if s.producer != nil {
		s.producer.close()
	}
	if s.Observer != nil {
		s.Observer.Close()
	}
}

func (s CoalescedUpdateSender) PublishCPU(sessionID string, value *wiretypes.SessionCpuView) {
	s.producers.mu.Lock()
	defer s.producers.mu.Unlock()
	if s.producer != nil && s.producers.tokens[sessionID] != s.producer.identity {
		return
	}
	s.CPU.SendIfModified(func(table *SessionCpuTable) bool {
		current, present := table.Get(sessionID)
		switch {
		case value == nil && !present:
			return false
		case value != nil && present && reflect.DeepEqual(current, *value):
			return false
		}
		if value != nil {
			table.Insert(sessionID, *value)
		} else {
			table.Remove(sessionID)
		}
		return true
	})
}

// StashObservation keeps raw as the newest cache input of sessionID's next
// publication, which Send attaches to an update that carries none (Rust's
// `tx.pending_observations.lock().insert(..)`, which the continuation service
// reaches through the field).
func (s CoalescedUpdateSender) StashObservation(sessionID string, raw core.SharedSnapshot[core.RelayOperationalState]) {
	s.PendingObservations.mu.Lock()
	defer s.PendingObservations.mu.Unlock()
	s.PendingObservations.items[sessionID] = raw
}

func (s CoalescedUpdateSender) Send(update SessionManagerUpdate) {
	if update.RawObservation == nil {
		s.PendingObservations.mu.Lock()
		if observation, pending := s.PendingObservations.items[update.SessionID]; pending {
			delete(s.PendingObservations.items, update.SessionID)
			update.RawObservation = &observation
		}
		s.PendingObservations.mu.Unlock()
	}
	s.producers.mu.Lock()
	defer s.producers.mu.Unlock()
	if s.producer != nil {
		if s.producer.sessionID != update.SessionID {
			panic(fmt.Sprintf("assertion `left == right` failed: %q != %q", s.producer.sessionID, update.SessionID))
		}
		if s.producers.tokens[update.SessionID] != s.producer.identity {
			return
		}
	}
	if s.Observer != nil {
		s.Observer.Publish(&update.View)
	}
	if s.Wake.IsClosed() {
		return
	}
	// A daemon that is refusing new work keeps no upgrade work for the update.
	work, err := core.UpgradeActivity("session update")
	if err != nil {
		work = nil
	}
	s.Mailbox.Mu.Lock()
	s.Mailbox.enqueue(&PendingUpdate{update: update, work: work})
	s.Mailbox.Mu.Unlock()
	// A full wake channel already holds a wake, which covers this update.
	_ = s.Wake.TrySend(struct{}{})
}

// PopPending takes an update that is already pending, without waiting.
func (u *SessionManagerUpdates) PopPending() (SessionManagerUpdate, bool) {
	u.deliveredWork.Release()
	u.deliveredWork = nil
	u.Mailbox.Mu.Lock()
	pending := u.Mailbox.pop()
	u.Mailbox.Mu.Unlock()
	if pending == nil {
		return SessionManagerUpdate{}, false
	}
	u.deliveredWork = pending.work
	return pending.update, true
}

// Recv waits for the next session's update; false when the manager has
// stopped or ctx ended. Cancel-safe.
func (u *SessionManagerUpdates) Recv(ctx context.Context) (SessionManagerUpdate, bool) {
	for {
		if update, ok := u.PopPending(); ok {
			return update, true
		}
		if _, woken := u.Wake.Recv(ctx); !woken {
			return SessionManagerUpdate{}, false
		}
	}
}

// TryRecv takes an update that is already pending, without waiting; false when
// none is pending, whether the manager has stopped or not (Rust's
// TryRecvError, Empty or Disconnected).
func (u *SessionManagerUpdates) TryRecv() (SessionManagerUpdate, bool) {
	if update, ok := u.PopPending(); ok {
		return update, true
	}
	if _, woken, _ := u.Wake.TryRecv(); !woken {
		return SessionManagerUpdate{}, false
	}
	return u.PopPending()
}

// TryRecvDetailed is TryRecv that also tells an empty feed from one whose
// manager has stopped (Rust's TryRecvError::Empty and Disconnected): closed
// is true only when no update is pending and the feed will never have another.
func (u *SessionManagerUpdates) TryRecvDetailed() (update SessionManagerUpdate, ok bool, closed bool) {
	if update, ok := u.PopPending(); ok {
		return update, true, false
	}
	if _, woken, closed := u.Wake.TryRecv(); !woken {
		return SessionManagerUpdate{}, false, closed
	}
	update, ok = u.PopPending()
	return update, ok, false
}

// CoalescedUpdateChannel makes a sender and the feed it publishes to.
func CoalescedUpdateChannel() (CoalescedUpdateSender, *SessionManagerUpdates) {
	mailbox := NewUpdateMailbox()
	wake, wakes := async.NewMpsc[struct{}](updateWakeCapacity)
	modelPolicies, _ := async.NewWatch(map[string]SessionModelPolicy{})
	cpu, _ := async.NewWatch(SessionCpuTable{})
	sender := CoalescedUpdateSender{
		SessionGate:         core.NewRecoveryGate(),
		CredentialWakes:     NewCredentialWakes(),
		HarnessFailure:      &async.OnceLock[HarnessFailureHandler]{},
		SessionUnreachable:  &async.OnceLock[func(string)]{},
		GuardianStage1:      &async.OnceLock[GuardianStage1]{},
		GuardianStats:       &async.OnceLock[GuardianStatsRecorder]{},
		SyncRepositories:    &async.OnceLock[SyncRepositoryProvider]{},
		KeepS3Sync:          &async.OnceLock[KeepS3SyncProvider]{},
		PendingObservations: &pendingObservations{items: map[string]core.SharedSnapshot[core.RelayOperationalState]{}},
		LastRawOptions:      &lastRawOptions{},
		ModelPolicies:       modelPolicies,
		CPU:                 cpu,
		producers:           &producerRegistry{tokens: map[string]*producerIdentity{}},
		Mailbox:             mailbox,
		Wake:                wake,
	}
	return sender, &SessionManagerUpdates{
		Mailbox: mailbox,
		Wake:    wakes,
	}
}

// updateWakeCapacity is the capacity of the update wake channel (Rust: 1; the
// wake carries no data, a pending wake already means "look at the mailbox").
const updateWakeCapacity = 1
