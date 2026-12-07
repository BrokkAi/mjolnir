// Port of mj-session-runtime/src/session_manager/channels.rs.

package sessionruntime

import (
	"context"
	"sync"

	"github.com/BrokkAi/acp-go/schema"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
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
	panic("unported: mj-session-runtime/src/session_manager/channels.rs SessionManagerUpdate::from_view")
}

// SessionCpuTable is the per-session CPU feed's current table.
type SessionCpuTable = core.SnapshotMap[string, client.SessionCpuView]

// SessionManagerChannels are the ends a control surface holds on a spawned
// session manager.
type SessionManagerChannels struct {
	SessionCPU *WatchReceiver[SessionCpuTable]
	Targets    *WatchSender[[]sessiontypes.RelaySessionTarget]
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
	Targets   *WatchSender[[]sessiontypes.RelaySessionTarget]
	Control   SessionManagerControl
	Updates   *SessionManagerUpdates
	Shutdown  *SessionManagerShutdown
	Publisher RemoteSessionPublisher
	Requests  *RemoteSessionRequests
}

// RemoteSessionPublisher publishes the daemon's latest views to the remote
// manager. It is copied freely.
type RemoteSessionPublisher struct {
	Updates *core.Unbounded[RemoteManagerUpdate]
}

func (p RemoteSessionPublisher) Publish(ctx context.Context, sessionID string, view client.ManagedSessionView) error {
	panic("unported: mj-session-runtime/src/session_manager/channels.rs RemoteSessionPublisher::publish")
}

func (p RemoteSessionPublisher) TryPublish(sessionID string, view client.ManagedSessionView) error {
	panic("unported: mj-session-runtime/src/session_manager/channels.rs RemoteSessionPublisher::try_publish")
}

// RemoteSessionRequests carries the requests a remote manager's handles make.
type RemoteSessionRequests struct {
	Requests *MpscReceiver[RemoteSessionRequest]
}

// Recv waits for the next request; false when the manager has stopped or ctx
// ended.
func (r *RemoteSessionRequests) Recv(ctx context.Context) (RemoteSessionRequest, bool) {
	panic("unported: mj-session-runtime/src/session_manager/channels.rs RemoteSessionRequests::recv")
}

// RemoteSessionRequest is a request a remote manager forwards to the daemon:
// a sealed interface over the RemoteSessionRequest* variants.
type RemoteSessionRequest interface{ isRemoteSessionRequest() }

// RemoteSessionRequestSubmit forwards a submit.
type RemoteSessionRequestSubmit struct {
	SessionID string
	CommandID string
	Command   core.RelayCommand
	Reply     *OneshotSender[ClientSubmitReply]
}

// RemoteSessionRequestSync forwards a sync.
type RemoteSessionRequestSync struct {
	SessionID string
	Reply     *OneshotSender[error]
}

// RemoteSessionRequestRespondElicitation forwards an elicitation answer.
type RemoteSessionRequestRespondElicitation struct {
	SessionID     string
	ElicitationID string
	Response      core.ElicitationResponse
	Reply         *OneshotSender[error]
}

// RemoteSessionRequestStopBackgroundTask forwards a background task stop.
type RemoteSessionRequestStopBackgroundTask struct {
	SessionID        string
	BackgroundTaskID string
	Reply            *OneshotSender[error]
}

// RemoteSessionRequestReviewer forwards a reviewer action.
type RemoteSessionRequestReviewer struct {
	SessionID string
	// Role is which reviewing role the action drives; nil is the default one.
	Role   *string
	Action client.ReviewerAction
	Reply  *OneshotSender[Result[client.ReviewerOutcome]]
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
	panic("unported: mj-session-runtime/src/session_manager/channels.rs RemoteSessionRequest::session_id")
}

// RemoteSessionRequestReject answers a request that will not be forwarded.
func RemoteSessionRequestReject(request RemoteSessionRequest, message string) {
	panic("unported: mj-session-runtime/src/session_manager/channels.rs RemoteSessionRequest::reject")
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
	sender     MpscSender[orderedRequest]
	budgets    *requestBudgets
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
	panic("unported: mj-session-runtime/src/session_manager/channels.rs RequestPermit::drop")
}

type orderedRequest struct {
	permit  *requestPermit
	forward forwardRequest
}

// NewSessionRequestOrder starts the supervisor.
func NewSessionRequestOrder() *SessionRequestOrder {
	panic("unported: mj-session-runtime/src/session_manager/channels.rs SessionRequestOrder::new")
}

// Dispatch admits request and runs forward on it in stream order. Overload is
// an explicit non-admission (the request is rejected), never ambiguous
// delivery.
func (o *SessionRequestOrder) Dispatch(request RemoteSessionRequest, forward func(ctx context.Context, request RemoteSessionRequest)) {
	panic("unported: mj-session-runtime/src/session_manager/channels.rs SessionRequestOrder::dispatch")
}

// Drain closes admission and waits for all admitted work, including queued
// work.
func (o *SessionRequestOrder) Drain(ctx context.Context) error {
	panic("unported: mj-session-runtime/src/session_manager/channels.rs SessionRequestOrder::drain")
}

func superviseRequests(ctx context.Context, requests *MpscReceiver[orderedRequest]) {
	panic("unported: mj-session-runtime/src/session_manager/channels.rs supervise_requests")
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
	Signal *OneshotSender[struct{}]
	// Task is the manager task; nil once awaited or aborted.
	Task *core.JoinHandle[struct{}]
}

// Shutdown signals the manager and waits for its task.
func (s *SessionManagerShutdown) Shutdown(ctx context.Context) error {
	panic("unported: mj-session-runtime/src/session_manager/channels.rs SessionManagerShutdown::shutdown")
}

// Close signals the manager and abandons its task (Rust's Drop).
func (s *SessionManagerShutdown) Close() {
	panic("unported: mj-session-runtime/src/session_manager/channels.rs SessionManagerShutdown::drop")
}

// CoalescedUpdateSender publishes a session's latest view into the update
// mailbox, keeping at most one pending update per session. Copy it by value:
// the shared state is behind its pointers.
type CoalescedUpdateSender struct {
	SessionGate      *core.RecoveryGate
	CredentialWakes  *CredentialWakes
	HarnessFailure   *OnceLock[HarnessFailureHandler]
	GuardianStage1   *OnceLock[GuardianStage1]
	GuardianStats    *OnceLock[GuardianStatsRecorder]
	SyncRepositories *OnceLock[SyncRepositoryProvider]
	// PendingObservations holds a continuation check's newest raw cache
	// input until publication.
	PendingObservations *pendingObservations
	LastRawOptions      *lastRawOptions
	ModelPolicies       *WatchSender[map[string]SessionModelPolicy]
	CPU                 *WatchSender[SessionCpuTable]
	producers           *producerRegistry
	producer            *updateProducer
	Delegation          *DelegationSender
	Observer            *DelegationPublisher
	Mailbox             *UpdateMailbox
	Wake                MpscSender[struct{}]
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
	tokens map[string]*struct{}
}

type updateProducer struct {
	cpu       *WatchSender[SessionCpuTable]
	registry  *producerRegistry
	sessionID string
	identity  *struct{}
}

// close is Rust's Drop: it clears the session's CPU entry if this producer is
// still the registered one.
func (p *updateProducer) close() {
	panic("unported: mj-session-runtime/src/session_manager/channels.rs UpdateProducer::drop")
}

// SessionManagerUpdates is the bounded latest-state feed for the dashboard.
// At most one snapshot per session is retained, and sessions are served in
// first-pending order. One consumer owns it.
type SessionManagerUpdates struct {
	Mailbox *UpdateMailbox
	Wake    *MpscReceiver[struct{}]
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
	ready   []string
}

// NewUpdateMailbox is an empty mailbox (Rust's Default).
func NewUpdateMailbox() *UpdateMailbox {
	return &UpdateMailbox{Pending: map[string]*PendingUpdate{}}
}

func (m *UpdateMailbox) enqueue(pending *PendingUpdate) {
	panic("unported: mj-session-runtime/src/session_manager/channels.rs UpdateMailbox::enqueue")
}

func (m *UpdateMailbox) remove(sessionID string) {
	panic("unported: mj-session-runtime/src/session_manager/channels.rs UpdateMailbox::remove")
}

func (m *UpdateMailbox) pop() *PendingUpdate {
	panic("unported: mj-session-runtime/src/session_manager/channels.rs UpdateMailbox::pop")
}

// ForActor is a sender for one actor, with its own CPU producer identity.
func (s CoalescedUpdateSender) ForActor(sessionID string) CoalescedUpdateSender {
	panic("unported: mj-session-runtime/src/session_manager/channels.rs CoalescedUpdateSender::for_actor")
}

func (s CoalescedUpdateSender) PublishCPU(sessionID string, value *client.SessionCpuView) {
	panic("unported: mj-session-runtime/src/session_manager/channels.rs CoalescedUpdateSender::publish_cpu")
}

func (s CoalescedUpdateSender) Send(update SessionManagerUpdate) {
	panic("unported: mj-session-runtime/src/session_manager/channels.rs CoalescedUpdateSender::send")
}

// PopPending takes an update that is already pending, without waiting.
func (u *SessionManagerUpdates) PopPending() (SessionManagerUpdate, bool) {
	panic("unported: mj-session-runtime/src/session_manager/channels.rs SessionManagerUpdates::pop_pending")
}

// Recv waits for the next session's update; false when the manager has
// stopped or ctx ended. Cancel-safe.
func (u *SessionManagerUpdates) Recv(ctx context.Context) (SessionManagerUpdate, bool) {
	panic("unported: mj-session-runtime/src/session_manager/channels.rs SessionManagerUpdates::recv")
}

// TryRecv takes an update that is already pending, without waiting; false when
// none is pending, whether the manager has stopped or not (Rust's
// TryRecvError, Empty or Disconnected).
func (u *SessionManagerUpdates) TryRecv() (SessionManagerUpdate, bool) {
	panic("unported: mj-session-runtime/src/session_manager/channels.rs SessionManagerUpdates::try_recv")
}

// CoalescedUpdateChannel makes a sender and the feed it publishes to.
func CoalescedUpdateChannel() (CoalescedUpdateSender, *SessionManagerUpdates) {
	panic("unported: mj-session-runtime/src/session_manager/channels.rs coalesced_update_channel")
}

// updateWakeCapacity is the capacity of the update wake channel (Rust: 1; the
// wake carries no data, a pending wake already means "look at the mailbox").
const updateWakeCapacity = 1
