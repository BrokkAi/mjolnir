// Port of the shared fixtures of mj-review-host/src/review_host/tests.rs:
// the session manager the test answers itself (FakeManager), the controller
// that says yes (FakeEnvironment) and the helpers the tests of the crate
// share. The tests themselves are in the review_host_*_test.go files.
//
// Rust's `tokio::time::timeout(Duration::from_secs(5), ...)` polling loops
// become waitUntil; a `yield_now` in a loop becomes its 1 ms poll.

package reviewhost

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/review"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// testWait is the bound every wait in these tests carries (Rust's five
// seconds).
const testWait = 5 * time.Second

// testSessionID is one session id per test, which keeps the fake manager and
// durable review state independent across concurrent test execution.
func testSessionID(test string) string {
	return "018f9dd2-a3b4-7c8d-9000-" + test
}

// waitUntil polls condition until it holds, failing the test after testWait.
func waitUntil(t *testing.T, what string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(testWait)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting: %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

// testContext is a context that ends with the test and after testWait.
func testContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), testWait)
	t.Cleanup(cancel)
	return ctx
}

// strPtr is a pointer to a copy of text (Rust's `Some(text.into())`).
func strPtr(text string) *string { return &text }

func endedAs(state core.SessionState) *l10n.Message {
	words := state.EndWords()
	return &words
}

// operational is an idle relay state for the primary session view.
func operational(t *testing.T) core.RelayOperationalState {
	t.Helper()
	var state core.RelayOperationalState
	text := fmt.Sprintf(`{
		"session_id": "reviewer",
		"execution": "idle",
		"latest_ordinal": 0,
		"latest_digest": %[1]q,
		"acknowledged_through": 0,
		"acknowledged_digest": %[1]q,
		"recovery_floor_ordinal": 0,
		"recovery_floor_digest": %[1]q,
		"native_session_id": null,
		"agent_capabilities": null,
		"agent_info": null,
		"config_options": [],
		"available_commands": [],
		"config": {},
		"active_prompt": null,
		"queued_prompts": [],
		"checkpoint_barrier": null,
		"checkpoint_ready": null
	}`, core.RelayEventGenesisDigest)
	if err := json.Unmarshal([]byte(text), &state); err != nil {
		t.Fatalf("the operational state fixture matches its schema: %v", err)
	}
	return state
}

// reviewerReply is the reply of one reviewer request the test answers.
type reviewerReply = *async.OneshotSender[async.Result[client.ReviewerOutcome]]

// submitReply is the reply of one submit the test answers.
type submitReply = *async.OneshotSender[sessionruntime.ClientSubmitReply]

// accepted is `Ok(outcome)` for a reviewer request.
func accepted(outcome client.ReviewerOutcome) async.Result[client.ReviewerOutcome] {
	return async.Result[client.ReviewerOutcome]{Value: outcome}
}

// refused is `Err(error)` for a reviewer request.
func refused(message string) async.Result[client.ReviewerOutcome] {
	return async.Result[client.ReviewerOutcome]{Err: errors.New(message)}
}

// submitOK is `Ok(1)` for a submit.
func submitOK() sessionruntime.ClientSubmitReply {
	return sessionruntime.ClientSubmitReply{Ordinal: 1}
}

// heldReviewerReply is a reviewer action held unanswered so a preparation
// stays in flight.
type heldReviewerReply struct {
	action client.ReviewerAction
	reply  reviewerReply
}

// fakeManager is a session manager whose requests the test answers itself.
//
// This is the production remote-manager plumbing with the daemon end
// replaced by the test: control is exactly what the daemon hands the host,
// and every reviewer action the host makes arrives here as a request to
// answer, so the host is exercised through its real interface.
type fakeManager struct {
	t         *testing.T
	session   string
	control   sessionruntime.SessionManagerControl
	requests  *sessionruntime.RemoteSessionRequests
	publisher sessionruntime.RemoteSessionPublisher
	// captureRefusals are the refusals the next captures answer with, in
	// order, the way a lease the recovery copy holds refuses a reviewer
	// action.
	captureRefusals []string
	// reviewOpenSubmits is every `SetReviewOpen` the host published, in
	// order. The fake answers them like any other submit, so tests that
	// assert an exact next request are not disturbed by review-open
	// bookkeeping.
	reviewOpenSubmits []bool
	// reviewOpenAttempts is the requested `review_open` values, including
	// attempts that failed, in submission order.
	reviewOpenAttempts []bool
	// reviewOpenFailures is how many of the next `SetReviewOpen`
	// submissions fail as if the worker could not be reached.
	reviewOpenFailures int
	// heldReviewerReplies are reviewer actions held unanswered.
	heldReviewerReplies []heldReviewerReply
	shutdown            *sessionruntime.SessionManagerShutdown
	targets             *async.WatchSender[[]sessiontypes.RelaySessionTarget]
}

// newFakeManager builds the manager and waits until it is managing the
// session, so the host's first request cannot race the actor's creation.
func newFakeManager(t *testing.T, session string) *fakeManager {
	t.Helper()
	channels, err := sessionruntime.SpawnRemoteSessionManager(t.Context())
	if err != nil {
		t.Fatalf("remote manager: %v", err)
	}
	// The target is never dialled: this manager forwards every request to the
	// test instead of to a worker.
	channels.Targets.SendReplace([]sessiontypes.RelaySessionTarget{{
		SessionID: session,
		Spec:      core.NewCommandSpec("true", nil),
	}})
	manager := &fakeManager{
		t:         t,
		session:   session,
		control:   channels.Control,
		requests:  channels.Requests,
		publisher: channels.Publisher,
		shutdown:  channels.Shutdown,
		targets:   channels.Targets,
	}
	t.Cleanup(channels.Shutdown.Close)
	ctx := testContext(t)
	// The remote manager creates an actor for a session once a view has been
	// published for it, which is what the daemon does with every session it
	// owns.
	if err := manager.publisher.Publish(ctx, session, view(t, session, core.MaterializedExecutionStateIdle{})); err != nil {
		t.Fatalf("publish the first view: %v", err)
	}
	if _, err := manager.control.WaitForSession(ctx, session, testWait); err != nil {
		t.Fatalf("the fake manager manages the session: %v", err)
	}
	// Consume initial publication like the daemon; dropping an undrained
	// coalescer leaves its session-update admission in the shared mailbox.
	for {
		if _, ok := channels.Updates.TryRecv(); !ok {
			break
		}
	}
	// Rust's `new` ends with its `updates` receiver dropped, so a session
	// update published later finds the feed closed and holds no daemon
	// handoff admission.
	channels.Updates.Wake.Close()
	return manager
}

func (m *fakeManager) refuseNextCapture(reason string) {
	m.captureRefusals = append(m.captureRefusals, reason)
}

// next is the next request the host makes, or a failure if it makes none.
//
// `SetReviewOpen` publications are answered here and recorded, because they
// are bookkeeping beside the review work a test asserts on.
func (m *fakeManager) next() sessionruntime.RemoteSessionRequest {
	m.t.Helper()
	ctx := testContext(m.t)
	for {
		request, ok := m.requests.Recv(ctx)
		if !ok {
			m.t.Fatal("the host makes a request, and the manager is still running")
		}
		if submit, isSubmit := request.(sessionruntime.RemoteSessionRequestSubmit); isSubmit {
			if open, isOpen := submit.Command.(core.RelayCommandSetReviewOpen); isOpen {
				m.answerReviewOpen(open.Open, submit.Reply)
				continue
			}
		}
		return request
	}
}

// nextNonReviewOpen is the next request that is not a `SetReviewOpen`
// publication; false when the manager stopped or ctx ended.
//
// Review-open bookkeeping can arrive between any two asserted requests; next
// answers it so tests need not care. Tests that wait for silence, or for one
// specific request, must use this too rather than reading the raw channel and
// mistaking bookkeeping for a failure.
func (m *fakeManager) nextNonReviewOpen(ctx context.Context) (sessionruntime.RemoteSessionRequest, bool) {
	for {
		request, ok := m.requests.Recv(ctx)
		if !ok {
			return nil, false
		}
		if submit, isSubmit := request.(sessionruntime.RemoteSessionRequestSubmit); isSubmit {
			if open, isOpen := submit.Command.(core.RelayCommandSetReviewOpen); isOpen {
				m.answerReviewOpen(open.Open, submit.Reply)
				continue
			}
		}
		return request, true
	}
}

// tryNext is nextNonReviewOpen within wait, for tests asserting that no other
// request arrives; nil when none did.
func (m *fakeManager) tryNext(wait time.Duration) sessionruntime.RemoteSessionRequest {
	ctx, cancel := context.WithTimeout(m.t.Context(), wait)
	defer cancel()
	request, _ := m.nextNonReviewOpen(ctx)
	return request
}

// answerReviewOpen answers one `SetReviewOpen` publication the way the worker
// would, recording it for the explicit review-open tests.
func (m *fakeManager) answerReviewOpen(open bool, reply submitReply) {
	m.reviewOpenAttempts = append(m.reviewOpenAttempts, open)
	if m.reviewOpenFailures > 0 {
		m.reviewOpenFailures--
		reply.Send(sessionruntime.ClientSubmitReply{Failure: &client.SubmitFailure{Message: "worker unreachable"}})
		return
	}
	m.reviewOpenSubmits = append(m.reviewOpenSubmits, open)
	reply.Send(submitOK())
}

// nextReviewer answers reviewer actions until one matches wanted, which is
// then returned unanswered for the test to answer itself. A capture is
// refused first while refuseNextCapture has queued one.
func (m *fakeManager) nextReviewer(wanted func(role *string, action client.ReviewerAction) bool) (*string, client.ReviewerAction, reviewerReply) {
	m.t.Helper()
	for {
		switch request := m.next().(type) {
		case sessionruntime.RemoteSessionRequestReviewer:
			if _, isCapture := request.Action.(client.ReviewerActionCaptureDelta); isCapture && len(m.captureRefusals) > 0 {
				refusal := m.captureRefusals[0]
				m.captureRefusals = m.captureRefusals[1:]
				hold, err := m.control.SessionGate.EnterForeground(testContext(m.t), m.session, "test capture lifecycle",
					core.LifecycleOriginPerson, new(atomic.Bool), core.ProcessExecutor{})
				if err != nil {
					m.t.Fatalf("enter the foreground for the refusal: %v", err)
				}
				request.Reply.Send(refused(refusal))
				hold.Release()
				continue
			}
			if wanted(request.Role, request.Action) {
				return request.Role, request.Action, request.Reply
			}
			// Anything else the host asks for on the way is answered
			// plausibly so the review keeps moving.
			request.Reply.Send(answerFor(request.Action))
		case sessionruntime.RemoteSessionRequestSubmit:
			request.Reply.Send(submitOK())
		default:
			m.t.Fatalf("unexpected request %T for %s", request, sessionruntime.RemoteSessionRequestSessionID(request))
		}
	}
}

// nextReviewOpenHeld is the next `SetReviewOpen` submission, left unanswered
// so a test can see what the host does while it is in flight.
func (m *fakeManager) nextReviewOpenHeld() (bool, submitReply) {
	m.t.Helper()
	ctx := testContext(m.t)
	for {
		request, ok := m.requests.Recv(ctx)
		if !ok {
			m.t.Fatal("the host makes a request, and the manager is still running")
		}
		switch request := request.(type) {
		case sessionruntime.RemoteSessionRequestSubmit:
			if open, isOpen := request.Command.(core.RelayCommandSetReviewOpen); isOpen {
				m.reviewOpenAttempts = append(m.reviewOpenAttempts, open.Open)
				return open.Open, request.Reply
			}
			request.Reply.Send(submitOK())
		case sessionruntime.RemoteSessionRequestReviewer:
			request.Reply.Send(answerFor(request.Action))
		default:
		}
	}
}

// nextReviewOpenWhilePreparing is the next `SetReviewOpen` submission,
// holding every reviewer action unanswered so the review preparation being
// observed stays in flight.
func (m *fakeManager) nextReviewOpenWhilePreparing() (bool, submitReply) {
	m.t.Helper()
	ctx := testContext(m.t)
	for {
		request, ok := m.requests.Recv(ctx)
		if !ok {
			m.t.Fatal("the host makes a request, and the manager is still running")
		}
		switch request := request.(type) {
		case sessionruntime.RemoteSessionRequestSubmit:
			if open, isOpen := request.Command.(core.RelayCommandSetReviewOpen); isOpen {
				m.reviewOpenAttempts = append(m.reviewOpenAttempts, open.Open)
				return open.Open, request.Reply
			}
			request.Reply.Send(submitOK())
		case sessionruntime.RemoteSessionRequestReviewer:
			m.heldReviewerReplies = append(m.heldReviewerReplies, heldReviewerReply{action: request.Action, reply: request.Reply})
		default:
		}
	}
}

// answerFor is a plausible answer to any reviewer action, for the steps a
// test is not asserting on.
func answerFor(action client.ReviewerAction) async.Result[client.ReviewerOutcome] {
	switch action := action.(type) {
	case client.ReviewerActionCaptureDelta:
		return accepted(client.ReviewerOutcomeDelta{Repositories: []core.RepoDelta{}})
	case client.ReviewerActionRecordReviewed, client.ReviewerActionRecordOverridden:
		return accepted(client.ReviewerOutcomeBaselineAdvanced{})
	case client.ReviewerActionSetReviewBase:
		root := "/workspace/app"
		if action.Path != nil {
			root = *action.Path
		}
		return accepted(client.ReviewerOutcomeReviewBaseSet{Changed: true, Root: root, Commit: action.Commit, Tree: "settree"})
	case client.ReviewerActionResolveRepositories:
		roots := make([]string, len(action.Paths))
		for index, path := range action.Paths {
			roots[index] = path
			if path == "." {
				roots[index] = "/workspace/app"
			}
		}
		return accepted(client.ReviewerOutcomeRepositories{Roots: roots})
	}
	panic(fmt.Sprintf("unknown reviewer action %T", action))
}

// view is a view of a turn that is answering a prompt, which is the kind an
// automatic review is armed by.
func view(t *testing.T, session string, execution core.MaterializedExecutionState) client.ManagedSessionView {
	t.Helper()
	return viewOf(t, session, execution, true)
}

// viewOf with promptDriven false is a turn the harness started on its own: it
// runs and goes idle with no prompt of ours in flight.
func viewOf(t *testing.T, session string, execution core.MaterializedExecutionState, promptDriven bool) client.ManagedSessionView {
	t.Helper()
	materialized := core.MaterializedSessionEmpty(session)
	materialized.Execution = execution
	materialized.AppliedEventOrdinal = 12
	state := operational(t)
	// Sessions run the current worker unless a test publishes an older one.
	version := core.RelayProtocolVersion
	state.RelayProtocolVersion = &version
	if _, running := execution.(core.MaterializedExecutionStateRunning); promptDriven && running {
		state.ActivePrompt = &core.ActiveRelayPrompt{CommandID: "prompt-1"}
	}
	return client.ManagedSessionView{
		Snapshot: &core.ManagedSessionSnapshot{
			Window:       core.ProjectionWindowOf(&materialized),
			Materialized: materialized,
			Operational:  core.NewSharedSnapshot(state),
		},
		Connected:            true,
		ConnectionGeneration: 1,
	}
}

// saveGate holds a fake's save (or registration, or sweep) until the test
// releases it, and tells the test that the call arrived.
type saveGate struct {
	entered  chan struct{}
	released chan struct{}
	once     sync.Once
}

func newSaveGate() *saveGate {
	return &saveGate{entered: make(chan struct{}, 1), released: make(chan struct{})}
}

// awaitEntered waits until a call is held at the gate.
func (g *saveGate) awaitEntered(t *testing.T) {
	t.Helper()
	select {
	case <-g.entered:
	case <-time.After(testWait):
		t.Fatal("no call reached the gate")
	}
}

// wait is the gated call: it announces itself and blocks until release.
func (g *saveGate) wait() {
	select {
	case g.entered <- struct{}{}:
	default:
	}
	<-g.released
}

func (g *saveGate) release() { g.once.Do(func() { close(g.released) }) }

// fakeChild is one reviewer child the fake registered.
type fakeChild struct {
	id       string
	reviewer ReviewerIdentity
	prompt   string
}

// fakeEnvironment is a controller that says yes: the profile exists and the
// session is reviewable. Staging answers with a launch config rather than
// copying a profile onto a target, so a whole review runs without one.
//
// mu guards the plain fields; the counters and flags Rust keeps in atomics
// are atomics here too. No call holds mu across a gate or another call.
type fakeEnvironment struct {
	overrides []core.ReviewRunOverrideUpdate
	ReviewEnvironmentDefaults
	mu                         sync.Mutex
	cards                      map[string]core.DecisionCard
	children                   []fakeChild
	childRelations             []ReviewerChildRelation
	registeredWorkingDirectory []*string
	mailbox                    []core.MailboxEvent
	registeredRoles            []core.ReviewChildRole
	started                    []string
	closed                     []string
	closeError                 *string
	closeFails                 atomic.Bool
	closeAttempts              atomic.Int64
	closesInFlight             atomic.Int64
	mostClosesInFlight         atomic.Int64
	startError                 *string
	standings                  map[string]ChildStanding
	standingErrors             map[string]string
	registerError              *string
	registerGate               *saveGate
	registeredGate             *saveGate
	state                      core.TurnReviewState
	writes                     []core.TurnReviewState
	owner                      *string
	saveGate                   *saveGate
	sweepGate                  *saveGate
	saveError                  *string
	extraSaveFailures          int
	finalSaveError             *string
	finalSaveGate              *saveGate
	ownerDeleted               atomic.Bool
	deletedOwnerSaves          atomic.Int64
	reviewRefusal              *string
	resolveRefusals            []error
	resolveRelease             *core.ForegroundAdmission
	backgroundHolds            atomic.Int64
	backgroundHangs            atomic.Bool
	liveHolds                  atomic.Int64
	resolveHangs               atomic.Bool
	savedReports               []store.AcceptedReport
	// reviewerOutcomes is each finished review's per-role outcomes, by
	// review id, as the store records them.
	reviewerOutcomes map[string][]core.ReviewerOutcomeSlot

	// loadMarkers are the sessions whose load a test waits for
	// (waitUntilPersistenceCatchesUp), each with the channel closed when the
	// persistence lane reads it.
	loadMarkers map[string]chan struct{}
}

func newFakeEnvironment() *fakeEnvironment {
	return &fakeEnvironment{
		standings:      map[string]ChildStanding{},
		cards:          map[string]core.DecisionCard{},
		standingErrors: map[string]string{},
	}
}

// onlyReview is the single-review reading of a stored row. Most host tests
// run one review in one session, and ask what the row says about it.
func onlyActive(state core.TurnReviewState) *string {
	if len(state.OpenReviews) == 0 {
		return nil
	}
	return state.OpenReviews[0].Active
}

// onlyActiveGroup is the first open review's group.
func onlyActiveGroup(state core.TurnReviewState) *core.ActiveReviewGroup {
	if len(state.OpenReviews) == 0 {
		return nil
	}
	return state.OpenReviews[0].ActiveGroup
}

// onlyFindings is the first outstanding findings verdict.
func onlyFindings(state core.TurnReviewState) *core.PushFindingsRecord {
	if len(state.PushFindings) == 0 {
		return nil
	}
	record := clonePushFindingsRecord(state.PushFindings[0])
	return &record
}

// cloneTurnReviewState is Rust's `TurnReviewState::clone`.
func cloneTurnReviewState(state core.TurnReviewState) core.TurnReviewState {
	cloned := core.TurnReviewState{
		DeclinedFindings: cloneDeclined(state.DeclinedFindings),
		PushFindings:     clonePushFindings(state.PushFindings),
		ReviewChains:     cloneReviewChains(state.ReviewChains),
	}
	for _, open := range state.OpenReviews {
		cloned.OpenReviews = append(cloned.OpenReviews, cloneOpenReview(open))
	}
	return cloned
}

func (e *fakeEnvironment) refuseNextResolve(reason error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.resolveRefusals = append(e.resolveRefusals, reason)
}

func (e *fakeEnvironment) refuseReview(reason string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.reviewRefusal = &reason
}

// holds is how many background holds the host took on the session.
func (e *fakeEnvironment) holds() int { return int(e.backgroundHolds.Load()) }

// live is how many of those holds are still held.
func (e *fakeEnvironment) live() int { return int(e.liveHolds.Load()) }

// storedState is a copy of the review bookkeeping the fake holds.
func (e *fakeEnvironment) storedState() core.TurnReviewState {
	e.mu.Lock()
	defer e.mu.Unlock()
	return cloneTurnReviewState(e.state)
}

// setState replaces the stored bookkeeping, as a test that starts from a
// stored row does.
func (e *fakeEnvironment) ReviewerOutcomes(_, reviewID string) ([]core.ReviewerOutcomeSlot, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.reviewerOutcomes[reviewID], nil
}

func (e *fakeEnvironment) setState(state core.TurnReviewState) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.state = state
}

// setOwner names the session the stored state belongs to.
func (e *fakeEnvironment) setOwner(session string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.owner = &session
}

// writeLog is every row the fake stored, in order.
func (e *fakeEnvironment) writeLog() []core.TurnReviewState {
	e.mu.Lock()
	defer e.mu.Unlock()
	cloned := make([]core.TurnReviewState, len(e.writes))
	for index, write := range e.writes {
		cloned[index] = cloneTurnReviewState(write)
	}
	return cloned
}

func (e *fakeEnvironment) blockSaves() *saveGate {
	gate := newSaveGate()
	e.mu.Lock()
	defer e.mu.Unlock()
	e.saveGate = gate
	return gate
}

func (e *fakeEnvironment) blockSweep() *saveGate {
	gate := newSaveGate()
	e.mu.Lock()
	defer e.mu.Unlock()
	e.sweepGate = gate
	return gate
}

// childList is a copy of the registered children.
func (e *fakeEnvironment) childList() []fakeChild {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.children)
}

// hasStarted reports whether the fake started child.
func (e *fakeEnvironment) hasStarted(child string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Contains(e.started, child)
}

// startedList is a copy of the children started, in order.
func (e *fakeEnvironment) startedList() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.started)
}

// closedList is a copy of the children closed, in order.
func (e *fakeEnvironment) closedList() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.closed)
}

// mailboxEvents is a copy of the verdict messages queued, in order.
func (e *fakeEnvironment) mailboxEvents() []core.MailboxEvent {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.mailbox)
}

// reports is a copy of every report the host handed to persistence.
func (e *fakeEnvironment) reports() []store.AcceptedReport {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.savedReports)
}

// workingDirectories is the working directory of each registration.
func (e *fakeEnvironment) workingDirectories() []*string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.registeredWorkingDirectory)
}

// rolesRegistered is the role of each child the fake registered.
func (e *fakeEnvironment) rolesRegistered() []core.ReviewChildRole {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.registeredRoles)
}

// setStanding records what the store says about a reviewer child.
func (e *fakeEnvironment) setStanding(child string, standing ChildStanding) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.standings[child] = standing
}

// failNextStandingRead makes a child's next standing read fail, once.
func (e *fakeEnvironment) failNextStandingRead(child, message string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.standingErrors[child] = message
}

// ReviewRefusal implements ReviewEnvironment.
func (e *fakeEnvironment) ReviewRefusal(string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.reviewRefusal == nil {
		return nil
	}
	return errors.New(*e.reviewRefusal)
}

func (e *fakeEnvironment) LoadDecisionCard(sessionID, decisionID string) (core.DecisionCard, bool, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	card, ok := e.cards[decisionID]
	return card, ok && card.SessionID == sessionID, nil
}
func (e *fakeEnvironment) ProposeReviewCheckinDecision(in store.ProposeDecisionInput, root string, round uint32, state *core.TurnReviewState) (store.ProposeDecisionOutcome, error) {
	e.mu.Lock()
	card, exists := e.cards["dec_"+in.RequestID]
	e.mu.Unlock()
	if exists {
		return store.ProposeDecisionOutcome{Card: card}, nil
	}
	if state != nil {
		if err := e.SaveState(in.SessionID, state, nil); err != nil {
			return store.ProposeDecisionOutcome{}, err
		}
	}
	card = core.DecisionCard{DecisionID: "dec_" + in.RequestID, SessionID: in.SessionID, Kind: core.DecisionCardKindReviewCheckin, Status: core.DecisionCardStatusOpen, ReviewRoot: root, ReviewRound: round, Headline: in.Proposal.Headline, Options: in.Proposal.Options}
	e.mu.Lock()
	defer e.mu.Unlock()
	for id, old := range e.cards {
		if old.SessionID == in.SessionID && old.ReviewRoot == root && old.Status == core.DecisionCardStatusOpen {
			old.Status = core.DecisionCardStatusWithdrawn
			e.cards[id] = old
		}
	}
	e.cards[card.DecisionID] = card
	return store.ProposeDecisionOutcome{Card: card}, nil
}
func (e *fakeEnvironment) WithdrawReviewCheckinDecision(sessionID, decisionID string, state *core.TurnReviewState) (store.WithdrawDecisionOutcome, error) {
	e.mu.Lock()
	card := e.cards[decisionID]
	e.mu.Unlock()
	if card.Status == core.DecisionCardStatusAnswered {
		return store.WithdrawDecisionOutcome{Status: "already_answered", Card: card}, nil
	}
	if card.Status == core.DecisionCardStatusOpen {
		if state != nil {
			if err := e.SaveState(sessionID, state, nil); err != nil {
				return store.WithdrawDecisionOutcome{}, err
			}
		}
		card.Status = core.DecisionCardStatusWithdrawn
		e.mu.Lock()
		e.cards[decisionID] = card
		e.mu.Unlock()
	}
	return store.WithdrawDecisionOutcome{Status: "withdrawn", Card: card}, nil
}
func (e *fakeEnvironment) RespondReviewCheckinDecision(in store.RespondDecisionInput, state *core.TurnReviewState) (store.RespondDecisionOutcome, error) {
	if state != nil {
		if err := e.SaveState(in.SessionID, state, nil); err != nil {
			return store.RespondDecisionOutcome{}, err
		}
	}
	e.mu.Lock()
	card := e.cards[in.DecisionID]
	if card.DecisionID != "" {
		card.Status = core.DecisionCardStatusAnswered
		e.cards[in.DecisionID] = card
	}
	e.mu.Unlock()
	return store.RespondDecisionOutcome{Card: card}, nil
}
func (e *fakeEnvironment) CommitSupervisorCheckin(session string, state *core.TurnReviewState) ([]string, error) {
	updated := cloneTurnReviewState(*state)
	roots := updated.RecordSupervisorCheckinRoots()
	if len(roots) == 0 {
		return nil, nil
	}
	if err := e.SaveState(session, &updated, nil); err != nil {
		return nil, err
	}
	return roots, nil
}
func (e *fakeEnvironment) DeliverVerdict(session, reviewID string, state *core.TurnReviewState, resolution core.FinishedReviewResolution, events []core.MailboxEvent, runs []core.ReviewRunRecord) (map[string]core.ReviewChainState, error) {
	updated := cloneTurnReviewState(*state)
	chains := make(map[string]core.ReviewChainState)
	for i, event := range events {
		if body, ok := event.Body.(core.MailboxEventBodyReviewVerdict); ok {
			if findings, ok := body.Verdict.(core.ReviewVerdictFindings); ok && findings.Evidence.Checkin != nil && findings.Evidence.ChainRound != nil {
				prior, exists := updated.ReviewChains[body.Repository]
				if !exists || prior.Round != *findings.Evidence.ChainRound || !prior.IsArmed() {
					findings.Evidence.Checkin = nil
					findings.Evidence.CheckinDecisionIDs = nil
					body.Verdict = findings
					event.Body = body
					events[i] = event
					continue
				}
				target := core.ReviewCheckinTargetCard
				findings.Evidence.CheckinDecisionIDs = nil
				body.Verdict = findings
				event.Body = body
				events[i] = event
				if chain, ok := updated.ReviewChains[body.Repository]; ok && chain.Round == *findings.Evidence.ChainRound && chain.IsArmed() {
					chain.CheckinDecisionID = nil
					chain.CheckinTarget = &target
					updated.ReviewChains[body.Repository] = chain
					chains[body.Repository] = chain
				}
			}
		}
	}
	if err := e.CloseReview(session, reviewID, &updated, resolution); err != nil {
		return nil, err
	}
	for _, event := range events {
		if err := e.EnqueueVerdict(session, &event); err != nil {
			return nil, err
		}
	}
	return chains, nil
}

// EnqueueVerdict implements ReviewEnvironment.
func (e *fakeEnvironment) EnqueueVerdict(_ string, event *core.MailboxEvent) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.enqueueLocked(event)
}

func (e *fakeEnvironment) enqueueLocked(event *core.MailboxEvent) error {
	for _, queued := range e.mailbox {
		if queued.Key == event.Key {
			if !sameMailboxBody(queued.Body, event.Body) {
				return errors.New("mailbox event key reused with different body")
			}
			return nil
		}
	}
	e.mailbox = append(e.mailbox, *event)
	return nil
}

// sameMailboxBody is Rust's equality of two mailbox bodies: their encodings
// hold every member.
func sameMailboxBody(left, right core.MailboxEventBody) bool {
	leftJSON, leftErr := json.Marshal(left)
	rightJSON, rightErr := json.Marshal(right)
	return leftErr == nil && rightErr == nil && string(leftJSON) == string(rightJSON)
}

// ReviewerChildren implements ReviewEnvironment.
func (e *fakeEnvironment) ReviewerChildren() ([]ReviewerChildRelation, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.childRelations), nil
}

// SessionExists implements ReviewEnvironment.
func (e *fakeEnvironment) SessionExists(string) (bool, error) {
	return !e.ownerDeleted.Load(), nil
}

// ReviewerChildStanding implements ReviewEnvironment.
func (e *fakeEnvironment) ReviewerChildStanding(child string) (ChildStanding, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if message, failing := e.standingErrors[child]; failing {
		delete(e.standingErrors, child)
		return ChildStanding{}, errors.New(message)
	}
	return e.standings[child], nil
}

// ActiveGroups implements ReviewEnvironment.
func (e *fakeEnvironment) ActiveGroups() ([]SessionReviewRow, error) {
	e.mu.Lock()
	gate := e.sweepGate
	e.mu.Unlock()
	if gate != nil {
		gate.wait()
	}
	state := e.storedState()
	if !slices.ContainsFunc(state.OpenReviews, func(review core.OpenReview) bool { return review.ActiveGroup != nil }) {
		return nil, nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.owner == nil {
		return nil, nil
	}
	return []SessionReviewRow{{SessionID: *e.owner, State: state}}, nil
}

// RegisterChild implements ReviewEnvironment.
func (e *fakeEnvironment) RegisterChild(session string, reviewer *ReviewerIdentity, role core.ReviewChildRole, prompt string, requestKey string, workingDirectory *string) (string, error) {
	e.mu.Lock()
	gate := e.registerGate
	e.mu.Unlock()
	if gate != nil {
		gate.wait()
	}
	e.mu.Lock()
	if e.registerError != nil {
		message := *e.registerError
		e.registerError = nil
		e.mu.Unlock()
		return "", errors.New(message)
	}
	e.registeredWorkingDirectory = append(e.registeredWorkingDirectory, workingDirectory)
	canonicalKey := core.SubagentKindReviewer.RequestKey(requestKey)
	for _, relation := range e.childRelations {
		if relation.ParentSessionID == session && relation.RequestKey == canonicalKey {
			e.mu.Unlock()
			// As production registration does, a successful register
			// commits the reviewer's reservation to the child.
			if reviewer != nil {
				reviewer.Reservation.Commit(relation.ChildSessionID)
			}
			return relation.ChildSessionID, nil
		}
	}
	child := fmt.Sprintf("%s-child-%d", session, len(e.children))
	e.children = append(e.children, fakeChild{id: child, reviewer: *reviewer, prompt: prompt})
	e.registeredRoles = append(e.registeredRoles, role)
	e.childRelations = append(e.childRelations, ReviewerChildRelation{
		ParentSessionID: session,
		RequestKey:      canonicalKey,
		ChildSessionID:  child,
	})
	registeredGate := e.registeredGate
	e.mu.Unlock()
	if reviewer != nil {
		reviewer.Reservation.Commit(child)
	}
	if registeredGate != nil {
		registeredGate.wait()
	}
	return child, nil
}

// StartChild implements ReviewEnvironment.
func (e *fakeEnvironment) StartChild(_ context.Context, child string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.started = append(e.started, child)
	if e.startError == nil {
		return nil
	}
	message := *e.startError
	e.startError = nil
	return errors.New(message)
}

// CloseChild implements ReviewEnvironment.
func (e *fakeEnvironment) CloseChild(_ context.Context, child string) error {
	e.closeAttempts.Add(1)
	running := e.closesInFlight.Add(1)
	for {
		most := e.mostClosesInFlight.Load()
		if running <= most || e.mostClosesInFlight.CompareAndSwap(most, running) {
			break
		}
	}
	runtime.Gosched()
	defer e.closesInFlight.Add(-1)
	if e.closeFails.Load() {
		return errors.New("worker restart queue is full")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closeError != nil {
		message := *e.closeError
		e.closeError = nil
		return errors.New(message)
	}
	e.closed = append(e.closed, child)
	return nil
}

// Check implements ReviewEnvironment.
func (e *fakeEnvironment) Check(string, string) error { return nil }

// Resolve implements ReviewEnvironment.
func (e *fakeEnvironment) Resolve(ctx context.Context, _ *sessionruntime.ManagedSessionHandle, config core.ReviewConfig) ([]core.ResolvedReviewSettings, error) {
	e.mu.Lock()
	var refusal error
	if len(e.resolveRefusals) > 0 {
		refusal = e.resolveRefusals[0]
		e.resolveRefusals = e.resolveRefusals[1:]
	}
	e.mu.Unlock()
	if refusal != nil {
		e.mu.Lock()
		release := e.resolveRelease
		e.resolveRelease = nil
		e.mu.Unlock()
		if release != nil {
			release.Release()
		}
		return nil, refusal
	}
	if e.resolveHangs.Load() {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	resolved := make([]core.ResolvedReviewSettings, len(config.Reviewers))
	for index, choice := range config.Reviewers {
		model := choice.Model
		resolved[index] = core.ResolvedReviewSettings{
			Profile: "reviewer",
			Main:    core.ReviewModelSettings{Model: &model, Effort: choice.Effort},
		}
	}
	return resolved, nil
}

// ResolveChoice implements ReviewEnvironment.
func (e *fakeEnvironment) ResolveChoice(_ context.Context, _ string, choice core.SubagentChoice) (core.ResolvedReviewSettings, error) {
	model := choice.Model
	return core.ResolvedReviewSettings{
		Profile: "writer",
		Main:    core.ReviewModelSettings{Model: &model, Effort: choice.Effort},
	}, nil
}

// LoadState implements ReviewEnvironment.
func (e *fakeEnvironment) LoadState(session string) (core.TurnReviewState, error) {
	e.mu.Lock()
	reached, isMarker := e.loadMarkers[session]
	delete(e.loadMarkers, session)
	e.mu.Unlock()
	if isMarker {
		// A marker session has no review state of its own.
		close(reached)
		return core.TurnReviewState{}, nil
	}
	return e.storedState(), nil
}

// waitUntilPersistenceCatchesUp returns once the persistence lane has run
// every request the host had queued when it was called.
//
// A review can leave the surface while a save the host queued for it is still
// in the lane, so "the view is gone" does not mean "its saves have been
// tried". The lane runs its requests in the order the host queued them, and
// the host handles its events in order, so a request queued now is reached
// only after everything queued before it. The request is the load of a
// session the host has never read: a check-in needs that session's stored
// state, and the fake answers the load with an empty state, so the check-in
// itself changes and saves nothing.
func waitUntilPersistenceCatchesUp(t *testing.T, host TurnReviewHost, environment *fakeEnvironment) {
	t.Helper()
	marker := testSessionID(fmt.Sprintf("lane-marker-%d", laneMarkers.Add(1)))
	reached := make(chan struct{})
	environment.mu.Lock()
	if environment.loadMarkers == nil {
		environment.loadMarkers = map[string]chan struct{}{}
	}
	environment.loadMarkers[marker] = reached
	environment.mu.Unlock()
	host.RecordSupervisorCheckin(marker)
	select {
	case <-reached:
	case <-time.After(testWait):
		t.Fatal("the persistence lane never reached the marker load")
	}
}

// laneMarkers numbers the marker sessions of waitUntilPersistenceCatchesUp.
var laneMarkers atomic.Int64

// SaveState implements ReviewEnvironment.
func (e *fakeEnvironment) SaveState(session string, state *core.TurnReviewState, update *core.ReviewRunOverrideUpdate) error {
	e.mu.Lock()
	e.owner = &session
	gate := e.saveGate
	e.mu.Unlock()
	if gate != nil {
		gate.wait()
	}
	e.mu.Lock()
	if e.saveError != nil {
		message := *e.saveError
		e.saveError = nil
		e.mu.Unlock()
		return errors.New(message)
	}
	if e.extraSaveFailures > 0 {
		e.extraSaveFailures--
		e.mu.Unlock()
		return errors.New("database busy")
	}
	if len(state.OpenReviews) == 0 {
		finalGate := e.finalSaveGate
		e.mu.Unlock()
		if finalGate != nil {
			finalGate.wait()
		}
		e.mu.Lock()
		if e.finalSaveError != nil {
			message := *e.finalSaveError
			e.finalSaveError = nil
			e.mu.Unlock()
			return errors.New(message)
		}
	}
	defer e.mu.Unlock()
	// The real store's foreign key refuses every save for a deleted session.
	if e.ownerDeleted.Load() {
		e.deletedOwnerSaves.Add(1)
		return errors.New("FOREIGN KEY constraint failed")
	}
	next := cloneTurnReviewState(*state)
	for _, open := range next.OpenReviews {
		group := open.ActiveGroup
		if group == nil {
			continue
		}
		var previous *core.ActiveReviewGroup
		for _, stored := range e.state.OpenReviews {
			if stored.ActiveGroup != nil && stored.ActiveGroup.Driver.ReviewID == group.Driver.ReviewID {
				previous = stored.ActiveGroup
				break
			}
		}
		for _, event := range store.PartialReviewEvents(session, previous, group) {
			if err := e.enqueueLocked(&event); err != nil {
				return err
			}
		}
	}
	if update != nil {
		e.overrides = append(e.overrides, *update)
	}
	e.state = next
	e.writes = append(e.writes, cloneTurnReviewState(next))
	return nil
}

// SaveReviewerOutcome implements ReviewEnvironment.
func (e *fakeEnvironment) SaveReviewerOutcome(session string, state *core.TurnReviewState, reports []store.AcceptedReport) error {
	e.mu.Lock()
	e.savedReports = append(e.savedReports, reports...)
	e.mu.Unlock()
	return e.SaveState(session, state, nil)
}

// CloseReview implements ReviewEnvironment with the trait's default.
func (e *fakeEnvironment) CloseReview(session, _ string, state *core.TurnReviewState, _ core.FinishedReviewResolution) error {
	return DefaultCloseReview(e, session, state)
}

// ClearInterrupted implements ReviewEnvironment.
func (e *fakeEnvironment) ClearInterrupted() ([]string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	interrupted := slices.ContainsFunc(e.state.OpenReviews, func(review core.OpenReview) bool { return review.ActiveGroup == nil })
	e.state.OpenReviews = slices.DeleteFunc(e.state.OpenReviews, func(review core.OpenReview) bool { return review.ActiveGroup == nil })
	if interrupted && e.owner != nil {
		return []string{*e.owner}, nil
	}
	return nil, nil
}

// HoldBackgroundWork implements ReviewEnvironment.
func (e *fakeEnvironment) HoldBackgroundWork(ctx context.Context, _ string, _ time.Time) BackgroundHold {
	e.backgroundHolds.Add(1)
	e.liveHolds.Add(1)
	hold := &liveHold{counter: &e.liveHolds}
	if e.backgroundHangs.Load() {
		<-ctx.Done()
		hold.Release()
		return nil
	}
	return hold
}

// liveHold counts itself out of the fake's live holds when the host releases
// it.
type liveHold struct {
	counter *atomic.Int64
	once    sync.Once
}

// Release implements BackgroundHold.
func (h *liveHold) Release() { h.once.Do(func() { h.counter.Add(-1) }) }

// ---- helpers the tests share -------------------------------------------

// armed is a config of one reviewer.
func armed() ReviewConfigSource { return armedCount(1) }

// armedCount is a config of count reviewers.
func armedCount(count int) ReviewConfigSource {
	return func(string) core.ReviewConfig {
		reviewers := make([]core.SubagentChoice, count)
		for index := range reviewers {
			reviewers[index] = core.SubagentChoice{Model: "test-reviewer"}
		}
		return core.ReviewConfig{Reviewers: reviewers}
	}
}

// armedWithWriter is one reviewer, preceded by a brief writer.
func armedWithWriter() ReviewConfigSource {
	return func(string) core.ReviewConfig {
		effort := "high"
		return core.ReviewConfig{
			BriefWriter: &core.BriefWriterConfig{Enabled: true, Model: "test-writer", Effort: &effort},
			Reviewers:   []core.SubagentChoice{{Model: "test-reviewer"}},
		}
	}
}

// pushConfig is a config of one reviewer.
func pushConfig() ReviewConfigSource { return armedCount(1) }

// pushConfigCount is a config of count reviewers.
func pushConfigCount(count int) ReviewConfigSource { return armedCount(count) }

// waitForNthChild waits for the review's count-th child to be registered and
// started.
func waitForNthChild(t *testing.T, environment *fakeEnvironment, count int) string {
	t.Helper()
	var child string
	waitUntil(t, fmt.Sprintf("child %d was not started", count), func() bool {
		children := environment.childList()
		if len(children) >= count && environment.hasStarted(children[count-1].id) {
			child = children[count-1].id
			return true
		}
		return false
	})
	return child
}

// nextNotice is the next notice the requester's session records.
func nextNotice(t *testing.T, manager *fakeManager) string {
	t.Helper()
	return nextRecordedNotice(t, manager).Text
}

func nextRecordedNotice(t *testing.T, manager *fakeManager) core.RelayCommandRecordNotice {
	t.Helper()
	for {
		if submit, isSubmit := manager.next().(sessionruntime.RemoteSessionRequestSubmit); isSubmit {
			if notice, isNotice := submit.Command.(core.RelayCommandRecordNotice); isNotice {
				submit.Reply.Send(submitOK())
				return notice
			}
		}
	}
}

func finishTheReview(t *testing.T, manager *fakeManager, host TurnReviewHost, environment *fakeEnvironment, session string, reviewer string) {
	t.Helper()
	noFindings := "No findings."
	finishChild(t, host, environment, session, reviewer, &noFindings)
	_, action, reply := manager.nextReviewer(func(_ *string, action client.ReviewerAction) bool {
		_, recorded := action.(client.ReviewerActionRecordReviewed)
		return recorded
	})
	reply.Send(answerFor(action))
	waitUntilReviewResolves(t, host, session)
}

// finishATurn is a turn that ran and went idle, and the person's manual start
// of a review over it. The end of a turn no longer arms a review, so the
// manual start is the remaining way into the turn pipeline these tests
// exercise. The daemon observes each view as it publishes it, so the fake
// does both too.
func finishATurn(t *testing.T, manager *fakeManager, host TurnReviewHost) {
	t.Helper()
	ctx := testContext(t)
	for _, execution := range []core.MaterializedExecutionState{
		core.MaterializedExecutionStateRunning{StartedAtMs: 0},
		core.MaterializedExecutionStateIdle{},
	} {
		published := view(t, manager.session, execution)
		_ = manager.publisher.Publish(ctx, manager.session, published)
		host.Observe(manager.session, &published)
	}
	session := manager.session
	go func() { _ = host.Start(t.Context(), session) }()
}

// waitForGroupChildren waits for the stored group to name count children, all
// started, with the host showing the review.
func waitForGroupChildren(t *testing.T, environment *fakeEnvironment, host TurnReviewHost, session string, count int) []string {
	t.Helper()
	var children []string
	waitUntil(t, "every reviewer child starts", func() bool {
		children = nil
		if group := onlyActiveGroup(environment.storedState()); group != nil {
			for _, item := range group.Registrations {
				if item.ChildSessionID != nil {
					children = append(children, *item.ChildSessionID)
				}
			}
		}
		if len(children) != count {
			return false
		}
		for _, child := range children {
			if !environment.hasStarted(child) {
				return false
			}
		}
		_, shown := host.View(session)
		return shown
	})
	return children
}

// waitForChild waits for the review's first reviewer child to be started and
// durable.
func waitForChild(t *testing.T, environment *fakeEnvironment, host TurnReviewHost, session string) string {
	t.Helper()
	var child string
	waitUntil(t, "the reviewer child starts", func() bool {
		shown, ok := host.View(session)
		if !ok {
			return false
		}
		for candidate := range shown.ReviewerChildren() {
			if environment.hasStarted(candidate) {
				child = candidate
				return true
			}
			return false
		}
		return false
	})
	group := onlyActiveGroup(environment.storedState())
	if group == nil || !slices.ContainsFunc(group.Registrations, func(item core.ReviewerRegistration) bool {
		return item.ChildSessionID != nil && *item.ChildSessionID == child
	}) {
		t.Fatal("the child is durable before it starts")
	}
	return child
}

// openAReviewToItsFirstPoll opens a review of one captured change and waits
// for its reviewer child to start.
func openAReviewToItsFirstPoll(t *testing.T, manager *fakeManager, host TurnReviewHost, environment *fakeEnvironment) string {
	t.Helper()
	finishATurn(t, manager, host)
	_, _, reply := manager.nextReviewer(func(_ *string, action client.ReviewerAction) bool {
		_, capture := action.(client.ReviewerActionCaptureDelta)
		return capture
	})
	base, head, baseline := "basecommit", "headcommit", "base"
	reply.Send(accepted(client.ReviewerOutcomeDelta{Repositories: []core.RepoDelta{{
		BaseCommit:   &base,
		HeadCommit:   &head,
		Root:         "/workspace/app",
		BaselineTree: &baseline,
		CurrentTree:  "new",
		Patch:        "+one",
		ChangedLines: 1,
		Diffstat:     "1 file changed, 1 insertion(+)",
	}}}))
	return waitForChild(t, environment, host, manager.session)
}

// finishChild hands back a reviewer's report and closes the child.
func finishChild(t *testing.T, host TurnReviewHost, environment *fakeEnvironment, session, child string, answer *string) {
	t.Helper()
	if err := host.ReviewerFinished(testContext(t), session, child, answer); err != nil {
		t.Fatalf("the report is saved: %v", err)
	}
	if err := environment.CloseChild(t.Context(), child); err != nil {
		t.Fatalf("the child closes: %v", err)
	}
}

// observeQuestion shows the host a reviewer child's session that waits on a
// question.
func observeQuestion(t *testing.T, host TurnReviewHost, child, message string) {
	t.Helper()
	snapshot := core.MaterializedSessionEmpty(child)
	snapshot.PendingElicitations = append(snapshot.PendingElicitations, core.ElicitationRequest{
		ID:      "decline-1",
		Message: message,
		Fields:  []core.ElicitationField{},
	})
	if err := host.Events.Send(HostEventView{SessionID: child, Snapshot: &snapshot}); err != nil {
		t.Fatalf("the host takes the view: %v", err)
	}
}

func fastReviewHost(control sessionruntime.SessionManagerControl, config ReviewConfigSource, environment ReviewEnvironment) TurnReviewHost {
	return spawnInNotifying(control, config, environment, func() {}, func() {}, 50*time.Millisecond)
}

// restoreBusyGroupWithRetry is a group restored from the store with one busy
// child per role, as a new daemon finds it, on a host that waits delay between
// retries. It returns once every child has been started.
func restoreBusyGroupWithRetry(t *testing.T, manager *fakeManager, environment *fakeEnvironment, count int, delay time.Duration, notStarted ...string) (TurnReviewHost, []string) {
	t.Helper()
	driver, _ := newTestDriver("restored-group", count)
	driver.DeltaCaptured([]core.RepoDelta{pushDelta("/workspace/app", "newtree")})
	children := make([]string, count)
	registrations := make([]core.ReviewerRegistration, count)
	for index := range children {
		children[index] = fmt.Sprintf("busy-child-%d", index+1)
		child := children[index]
		registrations[index] = core.ReviewerRegistration{
			Role:           fmt.Sprintf("reviewer-%d", index+1),
			RequestKey:     "key-" + child,
			ChildSessionID: &child,
		}
	}
	restored := "restored-group"
	environment.setOwner(manager.session)
	environment.setState(core.TurnReviewState{OpenReviews: []core.OpenReview{{
		Active: &restored,
		ActiveGroup: &core.ActiveReviewGroup{
			Driver:        driver.Snapshot(),
			Reviewers:     make([]ReviewerIdentity, count),
			Registrations: registrations,
		},
	}}})
	host := spawnInNotifying(manager.control, pushConfigCount(count), environment, func() {}, func() {}, delay)
	waitUntil(t, "the new daemon reattaches every restored reviewer", func() bool {
		for _, child := range children {
			if !slices.Contains(notStarted, child) && !environment.hasStarted(child) {
				return false
			}
		}
		return true
	})
	return host, children
}

// waitUntilReviewResolves waits until the session shows no review.
func waitUntilReviewResolves(t *testing.T, host TurnReviewHost, session string) {
	t.Helper()
	waitUntil(t, "the review resolves", func() bool {
		_, shown := host.View(session)
		return !shown
	})
}

// deliveredFindings is the one verdict a resolved review delivered: whether it
// is complete and the reviewers that never reported.
func deliveredFindings(t *testing.T, environment *fakeEnvironment) (bool, []core.ReviewerFailure) {
	t.Helper()
	var verdicts []core.ReviewVerdict
	for _, event := range environment.mailboxEvents() {
		if body, isVerdict := event.Body.(core.MailboxEventBodyReviewVerdict); isVerdict {
			verdicts = append(verdicts, body.Verdict)
		}
	}
	if len(verdicts) == 0 {
		t.Fatal("the review delivers a verdict")
	}
	if len(verdicts) != 1 {
		t.Fatal("exactly one final verdict is delivered")
	}
	findings, isFindings := verdicts[0].(core.ReviewVerdictFindings)
	if !isFindings {
		t.Fatalf("the surviving reviewer's findings are delivered: %+v", verdicts[0])
	}
	return verdicts[0].IsComplete(), slices.Clone(findings.Evidence.ReviewerFailures)
}

// storedHandback is a handback a reviewer recorded for the turn its role
// awaits.
func storedHandback(t *testing.T, environment *fakeEnvironment, role, message string) *core.SubagentHandback {
	t.Helper()
	group := onlyActiveGroup(environment.storedState())
	if group == nil {
		t.Fatal("a restored group")
	}
	index := slices.IndexFunc(group.Registrations, func(item core.ReviewerRegistration) bool { return item.Role == role })
	if index < 0 {
		t.Fatal("the role is registered")
	}
	requestKey := group.Registrations[index].RequestKey
	// Use the actual submission path, not the driver's logical command key.
	prompt := "review the changes"
	var commandID string
	for _, entry := range store.APIFollowupSteps(requestKey, store.StartFollowup{Prompt: &prompt}) {
		if _, isPrompt := entry.Step.(store.StartupStepApiPrompt); isPrompt {
			commandID = entry.CommandID
			break
		}
	}
	if commandID == "" {
		t.Fatal("the submitted prompt step")
	}
	return &core.SubagentHandback{CommandID: commandID, Message: message}
}

// declined is one declined finding.
func declined(finding, reason string) core.ReviewOverride {
	return core.ReviewOverride{Finding: finding, Reason: reason}
}

// oneOverride is one override with a reason.
func oneOverride(reason string) []core.ReviewOverride {
	return []core.ReviewOverride{declined("[P1] src/lib.rs:7 -- retry loses the request", reason)}
}

// pendingPushFindings stores an outstanding findings verdict for the
// workspace app, with an older declined finding.
func pendingPushFindings(environment *fakeEnvironment) {
	environment.setState(core.TurnReviewState{
		DeclinedFindings: []core.DeclinedFinding{{
			ReviewOverride: declined("[P3] old finding", "old reason"),
			Repositories:   []string{"/workspace/app"},
		}},
		PushFindings: []core.PushFindingsRecord{{
			ReviewID:  "review-1",
			Trees:     map[string][2]string{"/workspace/app": {"newtree", "bbbbbbb456"}},
			Synthesis: "fix the regression",
		}},
	})
}

// pushDelta is a captured change of one repository.
func pushDelta(root, tree string) core.RepoDelta {
	base, head := "aaaaaaa123", "bbbbbbb456"
	return core.RepoDelta{Root: root, BaseCommit: &base, HeadCommit: &head, CurrentTree: tree}
}

// refusedOverlappingReview asks for a review of root while another review of
// it is open, and returns the refusal. The refusal comes when the
// preparation, which captures first, is ready to open: only then are its roots
// known.
func refusedOverlappingReview(t *testing.T, manager *fakeManager, host TurnReviewHost, session, root string) string {
	t.Helper()
	type outcome struct {
		value any
		err   error
	}
	done := make(chan outcome, 1)
	go func() {
		value, err := host.BeginPush(t.Context(), session, ReviewScopeWorkingDirectory{})
		done <- outcome{value, err}
	}()
	_, _, capture := manager.nextReviewer(func(_ *string, action client.ReviewerAction) bool {
		_, isCapture := action.(client.ReviewerActionCaptureDelta)
		return isCapture
	})
	capture.Send(accepted(client.ReviewerOutcomeDelta{Repositories: []core.RepoDelta{pushDelta(root, "overlapping-tree")}}))
	select {
	case result := <-done:
		refusal, ok := core.RefusalOf(result.err)
		if !ok {
			t.Fatalf("the overlapping review is refused, got %v and %v", result.value, result.err)
		}
		return refusal.Message()
	case <-time.After(testWait):
		t.Fatal("the overlapping review is answered")
		return ""
	}
}

// answerOverrideCapture answers the capture an override makes with
// repositories.
func answerOverrideCapture(t *testing.T, manager *fakeManager, repositories []core.RepoDelta) {
	t.Helper()
	_, action, reply := manager.nextReviewer(func(_ *string, action client.ReviewerAction) bool {
		_, isCapture := action.(client.ReviewerActionCaptureDelta)
		return isCapture
	})
	if _, isCapture := action.(client.ReviewerActionCaptureDelta); !isCapture {
		t.Fatalf("expected a capture, got %T", action)
	}
	reply.Send(accepted(client.ReviewerOutcomeDelta{Repositories: repositories}))
}

func publishRelayProtocol(t *testing.T, manager *fakeManager, session string, version uint32) {
	t.Helper()
	older := view(t, session, core.MaterializedExecutionStateIdle{})
	older.Snapshot.Operational.Get().RelayProtocolVersion = &version
	if err := manager.publisher.Publish(testContext(t), session, older); err != nil {
		t.Fatalf("publish the relay protocol: %v", err)
	}
}

// publishRunning publishes a running view of the manager's session.
func publishRunning(t *testing.T, manager *fakeManager) {
	t.Helper()
	published := view(t, manager.session, core.MaterializedExecutionStateRunning{StartedAtMs: 1})
	if err := manager.publisher.Publish(testContext(t), manager.session, published); err != nil {
		t.Fatalf("publish a running view: %v", err)
	}
}

// pushOutcome is the result of a push request that ran in the background.
type pushOutcome struct {
	value any
	err   error
}

// beginScoped asks for a review of exactly these worktrees; the result
// arrives on the returned channel.
func beginScoped(t *testing.T, host TurnReviewHost, session string, paths ...string) <-chan pushOutcome {
	t.Helper()
	done := make(chan pushOutcome, 1)
	go func() {
		value, err := host.BeginPush(t.Context(), session, ReviewScopePaths{Paths: paths})
		done <- pushOutcome{value, err}
	}()
	return done
}

// awaitPush waits for a background push request's result.
func awaitPush(t *testing.T, done <-chan pushOutcome) pushOutcome {
	t.Helper()
	select {
	case result := <-done:
		return result
	case <-time.After(testWait):
		t.Fatal("the request is answered")
		return pushOutcome{}
	}
}

// nextScopedCapture is the next scoped capture the worker is asked for, with
// the paths it names.
func nextScopedCapture(manager *fakeManager) ([]string, reviewerReply) {
	_, action, reply := manager.nextReviewer(func(_ *string, action client.ReviewerAction) bool {
		capture, isCapture := action.(client.ReviewerActionCaptureDelta)
		return isCapture && capture.Repositories != nil
	})
	return *action.(client.ReviewerActionCaptureDelta).Repositories, reply
}

// deltaReply is a capture of these roots, each at tree.
func deltaReply(roots []string, tree string) async.Result[client.ReviewerOutcome] {
	repositories := make([]core.RepoDelta, len(roots))
	for index, root := range roots {
		repositories[index] = pushDelta(root, tree)
	}
	return accepted(client.ReviewerOutcomeDelta{Repositories: repositories})
}

// openScopedReview opens a review of one worktree and waits until its caller
// is told.
func openScopedReview(t *testing.T, manager *fakeManager, host TurnReviewHost, session, root, tree string) {
	t.Helper()
	request := beginScoped(t, host, session, root)
	paths, reply := nextScopedCapture(manager)
	if !slices.Equal(paths, []string{root}) {
		t.Fatalf("the capture names %v, want %v", paths, root)
	}
	reply.Send(deltaReply([]string{root}, tree))
	result := awaitPush(t, request)
	if result.err != nil {
		t.Fatalf("the review opens: %v", result.err)
	}
}

// childrenByRoot is the reviewer child of each open review, by the first root
// it covers, once every review has its child running.
func childrenByRoot(t *testing.T, environment *fakeEnvironment, reviews int) map[string]string {
	t.Helper()
	var children map[string]string
	waitUntil(t, "every review has a running reviewer", func() bool {
		children = map[string]string{}
		for _, review := range environment.storedState().OpenReviews {
			group := review.ActiveGroup
			if group == nil || len(group.Registrations) == 0 || group.Registrations[0].ChildSessionID == nil || len(group.Driver.Deltas) == 0 {
				continue
			}
			if child := *group.Registrations[0].ChildSessionID; environment.hasStarted(child) {
				children[group.Driver.Deltas[0].Root] = child
			}
		}
		return len(children) == reviews
	})
	return children
}

// settleReview has a reviewer hand back its report; a clean one makes the
// worker record the approved tree. It waits until the review has left the
// host and returns the roots the worker recorded.
func settleReview(t *testing.T, manager *fakeManager, host TurnReviewHost, environment *fakeEnvironment, session, child, report string) []string {
	t.Helper()
	openBefore := len(environment.storedState().OpenReviews)
	finished := make(chan error, 1)
	go func() { finished <- host.ReviewerFinished(t.Context(), session, child, &report) }()
	var recorded []string
	if report == "No findings." {
		_, action, reply := manager.nextReviewer(func(_ *string, action client.ReviewerAction) bool {
			_, isRecord := action.(client.ReviewerActionRecordReviewed)
			return isRecord
		})
		for root := range action.(client.ReviewerActionRecordReviewed).Trees {
			recorded = append(recorded, root)
		}
		slices.SortFunc(recorded, core.ComparePaths)
		reply.Send(answerFor(action))
	}
	select {
	case err := <-finished:
		if err != nil {
			t.Fatalf("the report is saved: %v", err)
		}
	case <-time.After(testWait):
		t.Fatal("the report is answered")
	}
	waitUntil(t, "the settled review leaves the stored row", func() bool {
		return len(environment.storedState().OpenReviews) < openBefore
	})
	return recorded
}

// waitForViews waits until the session shows this many reviews.
func waitForViews(t *testing.T, host TurnReviewHost, session string, count int) {
	t.Helper()
	waitUntil(t, fmt.Sprintf("the session shows %d reviews", count), func() bool {
		return len(host.ViewsOf(session)) == count
	})
}

// drainUntil drains whatever the host asks for while ready says the expected
// publications have not all arrived yet.
func drainUntil(t *testing.T, manager *fakeManager, deadline time.Duration, ready func(*fakeManager) bool) {
	t.Helper()
	started := time.Now()
	for !ready(manager) {
		if time.Since(started) >= deadline {
			t.Fatalf("review-open publications did not arrive: %v", manager.reviewOpenSubmits)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		request, ok := manager.requests.Recv(ctx)
		cancel()
		if !ok {
			continue
		}
		switch request := request.(type) {
		case sessionruntime.RemoteSessionRequestReviewer:
			request.Reply.Send(answerFor(request.Action))
		case sessionruntime.RemoteSessionRequestSubmit:
			if open, isOpen := request.Command.(core.RelayCommandSetReviewOpen); isOpen {
				manager.answerReviewOpen(open.Open, request.Reply)
			} else {
				request.Reply.Send(submitOK())
			}
		default:
		}
	}
}

// reviewOpenSessions is the sessions whose publication state the host
// currently holds.
func reviewOpenSessions(t *testing.T, host TurnReviewHost) []string {
	t.Helper()
	reply, answer := async.NewOneshot[[]string]()
	if err := host.Events.Send(HostEventReviewOpenSessions{Reply: reply}); err != nil {
		t.Fatalf("the host takes the request: %v", err)
	}
	sessions, err := answer.Recv(testContext(t))
	if err != nil {
		t.Fatalf("the host answers: %v", err)
	}
	return sessions
}

// newTestDriver starts a driver of count reviewers over the seed every test
// uses ("inspect the changes").
func newTestDriver(reviewID string, count int) (*review.TurnReviewDriver, []core.ReviewRequest) {
	return review.TurnReviewDriverStart(core.TurnReviewSeed{
		Task:         "inspect the changes",
		UserMessages: []core.UserMessage{},
		Declined:     []core.ReviewOverride{},
	}, reviewID, count)
}
