// Port of the tests of mj-review-host/src/review_host/tests.rs from
// `reviewer_questions_route_through_both_registered_children` through
// `the_end_of_a_turn_arms_no_review` (group B of the review host tests).
//
// None of these tests runs on a paused clock: the sleeps of 200 ms and 1500 ms
// are real in Rust and stay real here. Rust's `yield_now` after which a test
// asserts that nothing happened is a short real sleep: Go has no scheduler
// turn to wait for, and a longer window only strengthens a check that
// something did not happen.

package reviewhost

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/review"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// ---- accessors of the fake environment these tests set ------------------

// groupBSetRegisteredGate is `*environment.registered_gate.lock() = gate`.
func (e *fakeEnvironment) groupBSetRegisteredGate(gate *saveGate) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.registeredGate = gate
}

// groupBAddChildRelation is `environment.child_relations.lock().push(..)`.
func (e *fakeEnvironment) groupBAddChildRelation(relation ReviewerChildRelation) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.childRelations = append(e.childRelations, relation)
}

// groupBChildRelationList is a copy of `environment.child_relations`.
func (e *fakeEnvironment) groupBChildRelationList() []ReviewerChildRelation {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.childRelations)
}

// groupBSetCloseError makes the next close fail with message, once.
func (e *fakeEnvironment) groupBSetCloseError(message string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.closeError = &message
}

// groupBSetStartError makes the next start fail with message, once.
func (e *fakeEnvironment) groupBSetStartError(message string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.startError = &message
}

// groupBSetSaveError makes the next save fail with message, once.
func (e *fakeEnvironment) groupBSetSaveError(message string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.saveError = &message
}

// groupBSetExtraSaveFailures makes the next count saves, after a failing
// saveError one, fail too.
func (e *fakeEnvironment) groupBSetExtraSaveFailures(count int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.extraSaveFailures = count
}

// ---- helpers of these tests ----------------------------------------------

// groupBShutdown is `host.shutdown().await.unwrap()`.
func groupBShutdown(t *testing.T, host TurnReviewHost) {
	t.Helper()
	if err := host.Shutdown(testContext(t)); err != nil {
		t.Fatalf("shutdown the host: %v", err)
	}
}

// groupBSend is `reply.send(result).unwrap()`: the request still waits for its
// answer.
func groupBSend(t *testing.T, reply reviewerReply, result async.Result[client.ReviewerOutcome]) {
	t.Helper()
	if !reply.Send(result) {
		t.Fatal("the reviewer request still waits for its reply")
	}
}

// groupBRefusal is the text of a core.Refusal (`unwrap_err().0`).
func groupBRefusal(t *testing.T, err error) string {
	t.Helper()
	refusal, ok := core.RefusalOf(err)
	if !ok {
		t.Fatalf("expected a start refusal, got %v", err)
	}
	return refusal.Message()
}

// groupBHasOpenReview asks the host with a context bounded like the waits of
// these tests.
func groupBHasOpenReview(t *testing.T, host TurnReviewHost, session string) (bool, error) {
	t.Helper()
	return host.HasOpenReview(testContext(t), session)
}

// groupBUnknownKind is the OpenReviewUnknown kind err carries, if it is one.
func groupBUnknownKind(err error) (OpenReviewUnknownKind, bool) {
	var unknown OpenReviewUnknown
	if !errors.As(err, &unknown) {
		return 0, false
	}
	return unknown.Kind, true
}

// groupBFinishAsync is `spawn(async move { host.reviewer_finished(..).await })`.
func groupBFinishAsync(t *testing.T, host TurnReviewHost, session, child, answer string) <-chan error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- host.ReviewerFinished(t.Context(), session, child, &answer) }()
	return done
}

// groupBAwaitFailure is `task.await.unwrap().unwrap_err()`: the text of the
// failure a spawned report ended with.
func groupBAwaitFailure(t *testing.T, done <-chan error) string {
	t.Helper()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("the report was expected to fail")
		}
		return err.Error()
	case <-time.After(testWait):
		t.Fatal("the report is answered")
		return ""
	}
}

// groupBFinishedYet is whether a background push request has answered
// (Rust's `JoinHandle::is_finished`). It consumes the answer when there is
// one, which these tests only do on a path that fails.
func groupBFinishedYet(done <-chan pushOutcome) bool {
	select {
	case <-done:
		return true
	default:
		return false
	}
}

// groupBSeed is the seed of a review of the changes the test names.
func groupBSeed(task string) core.TurnReviewSeed {
	return core.TurnReviewSeed{
		Task:         task,
		UserMessages: []core.UserMessage{},
		Declined:     []core.ReviewOverride{},
	}
}

// ---- tests ---------------------------------------------------------------

func TestReviewerQuestionsRouteThroughBothRegisteredChildren(t *testing.T) {
	session := testSessionID("parallel-questions")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	host := fastReviewHost(manager.control, armedCount(2), environment)
	openAReviewToItsFirstPoll(t, manager, host, environment)
	children := waitForGroupChildren(t, environment, host, session, 2)
	for _, child := range children {
		observeQuestion(t, host, child, "Which file?")
		target, found := host.QuestionTarget(testContext(t), session, fmt.Sprintf("review.%s.question-1", child))
		if !found || target != (QuestionTarget{ChildSessionID: child, QuestionID: "question-1"}) {
			t.Fatalf("the question of %s routes to %+v (found %v), want the child and question-1", child, target, found)
		}
	}
	if target, found := host.QuestionTarget(testContext(t), session, "review.unregistered.question-1"); found {
		t.Fatalf("an unregistered child's question routes to %+v", target)
	}
	var shown wiretypes.RuntimeReviewView
	waitUntil(t, "both questions are published with the review", func() bool {
		current, ok := host.View(session)
		if !ok {
			t.Fatal("the host shows the review")
		}
		if len(current.Questions) == 2 {
			shown = current
			return true
		}
		return false
	})
	roles := make([]string, len(shown.Questions))
	for index, item := range shown.Questions {
		roles[index] = item.Role
	}
	if !slices.Equal(roles, children) {
		t.Fatalf("the questions belong to %v, want %v", roles, children)
	}
	groupBShutdown(t, host)
}

// RVC-3: the Auto reviewer's harness declined and asked "Retry with
// claude-opus-4-8?". Only the terminal's review pane showed that form; the
// session list, `mj elicitations` and the phone did not. The host projects
// the form from the role's journal into the review it publishes, and the
// review reads as a question rather than as work in progress.
//
// Hard-won: 8ab93dd3: review questions appeared only in the terminal, not API and phone projections
func TestAReviewersQuestionIsPublishedWithItsReview(t *testing.T) {
	session := testSessionID("reviewerform")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	host := fastReviewHost(manager.control, armed(), environment)
	child := openAReviewToItsFirstPoll(t, manager, host, environment)
	message := "claude-fable-5-1 declined this request (cyber). Retry with claude-opus-4-8?"
	observeQuestion(t, host, child, message)
	var shown wiretypes.RuntimeReviewView
	waitUntil(t, "the reviewer's form is published with the review", func() bool {
		current, ok := host.View(session)
		if ok && len(current.Questions) > 0 {
			shown = current
			return true
		}
		return false
	})
	if len(shown.Questions) != 1 {
		t.Fatalf("the review publishes %d questions, want 1", len(shown.Questions))
	}
	if shown.Questions[0].Role != child {
		t.Fatalf("the question belongs to %q, want %q", shown.Questions[0].Role, child)
	}
	if shown.Questions[0].Request.Message != message {
		t.Fatalf("the question reads %q, want %q", shown.Questions[0].Request.Message, message)
	}
	if label, ok := shown.ActivityLabel(); !ok || label != "Question" {
		t.Fatalf("the activity label is %q (present %v), want Question", label, ok)
	}
	if shown.IsWorking() {
		t.Fatal("a review waiting on a person is not working")
	}
	groupBShutdown(t, host)
}

// A review asked for while the open one waits on a person names that
// question rather than only saying a review is open.
func TestAReviewAskedForWhileTheOpenOneWaitsOnAQuestionSaysSo(t *testing.T) {
	session := testSessionID("openwaiting")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	host := fastReviewHost(manager.control, armed(), environment)
	child := openAReviewToItsFirstPoll(t, manager, host, environment)
	observeQuestion(t, host, child, "Retry with claude-opus-4-8?")
	waitUntil(t, "the question is published", func() bool {
		current, ok := host.View(session)
		return ok && len(current.Questions) > 0
	})
	second := make(chan error, 1)
	go func() { second <- host.Start(t.Context(), session) }()
	_, _, capture := manager.nextReviewer(func(_ *string, action client.ReviewerAction) bool {
		_, isCapture := action.(client.ReviewerActionCaptureDelta)
		return isCapture
	})
	groupBSend(t, capture, accepted(client.ReviewerOutcomeDelta{
		Repositories: []core.RepoDelta{pushDelta("/workspace/app", "newer")},
	}))
	var refusal string
	select {
	case err := <-second:
		if err == nil {
			t.Fatal("a root is in one review at a time")
		}
		refusal = groupBRefusal(t, err)
	case <-time.After(testWait):
		t.Fatal("the second review is answered")
	}
	want := "/workspace/app is already in the open review of /workspace/app. Wait for that verdict and then request /workspace/app together."
	if refusal != want {
		t.Fatalf("the refusal is %q, want %q", refusal, want)
	}
	groupBShutdown(t, host)
}

// The delegation loop asks the host, not a copy of its views, whether a
// child's review is open, and holds the child's completion while it is.
func TestTheHostReportsASessionWithARunningReviewAsOpenUntilItCloses(t *testing.T) {
	session := testSessionID("openquery")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	host := fastReviewHost(manager.control, armed(), environment)
	// Before startup recovery finishes the host cannot know, and says so.
	var first bool
	var firstErr error
	waitUntil(t, "the host finishes startup", func() bool {
		first, firstErr = groupBHasOpenReview(t, host, session)
		kind, unknown := groupBUnknownKind(firstErr)
		return !(unknown && kind == OpenReviewUnknownKindNotReady)
	})
	if firstErr != nil {
		t.Fatalf("the host answers after its startup: %v", firstErr)
	}
	if first {
		t.Fatal("a session without a review is not open")
	}
	openAReviewToItsFirstPoll(t, manager, host, environment)
	open, err := groupBHasOpenReview(t, host, session)
	if err != nil || !open {
		t.Fatalf("the session with a running review is open: %v, %v", open, err)
	}
	other, err := groupBHasOpenReview(t, host, "another-session")
	if err != nil || other {
		t.Fatalf("another session has no open review: %v, %v", other, err)
	}
	if err := host.Resolve(testContext(t), session, core.ResolutionCancelled); err != nil {
		t.Fatalf("cancel the review: %v", err)
	}
	waitUntil(t, "a cancelled review closes", func() bool {
		open, err := groupBHasOpenReview(t, host, session)
		if err != nil {
			t.Fatalf("the host answers: %v", err)
		}
		return !open
	})
	groupBShutdown(t, host)
	// A stopping daemon is told apart from a host whose task died.
	_, err = groupBHasOpenReview(t, host, session)
	var unknown OpenReviewUnknown
	if !errors.As(err, &unknown) || unknown != (OpenReviewUnknown{Kind: OpenReviewUnknownKindShuttingDown}) {
		t.Fatalf("a stopped host answers %v, want ShuttingDown", err)
	}
}

// A saved group's busy child remains owned after a daemon restart; its
// handback can race the startup sweep without losing coverage.
func TestAReviewerHandbackArrivingAfterRestartCompletesTheSavedGroup(t *testing.T) {
	session := testSessionID("reattachreview")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	old := fastReviewHost(manager.control, armed(), environment)
	child := openAReviewToItsFirstPoll(t, manager, old, environment)
	groupBShutdown(t, old)
	restarted := fastReviewHost(manager.control, armed(), environment)
	idle := view(t, session, core.MaterializedExecutionStateIdle{})
	restarted.Observe(session, &idle)
	noFindings := "No findings."
	finishChild(t, restarted, environment, session, child, &noFindings)
	_, action, reply := manager.nextReviewer(func(_ *string, action client.ReviewerAction) bool {
		_, recorded := action.(client.ReviewerActionRecordReviewed)
		return recorded
	})
	groupBSend(t, reply, answerFor(action))
	waitUntil(t, "the saved group's review resolves", func() bool {
		_, shown := restarted.View(session)
		return !shown
	})
	if group := onlyActiveGroup(environment.storedState()); group != nil {
		t.Fatalf("the saved group is still active: %+v", group)
	}
	groupBShutdown(t, restarted)
}

// Registration is durable in the sub-agent index before the review row can
// save the returned child ID. Startup must recognize the key in that gap.
func TestRestartBetweenReviewerRegistrationAndIDSaveKeepsTheAdoptedChild(t *testing.T) {
	session := testSessionID("registrationgap")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	gate := newSaveGate()
	environment.groupBSetRegisteredGate(gate)
	old := fastReviewHost(manager.control, armed(), environment)
	finishATurn(t, manager, old)
	_, _, reply := manager.nextReviewer(func(_ *string, action client.ReviewerAction) bool {
		_, isCapture := action.(client.ReviewerActionCaptureDelta)
		return isCapture
	})
	root, baseline, baseCommit, headCommit := "/workspace/app", "base", "basecommit", "headcommit"
	groupBSend(t, reply, accepted(client.ReviewerOutcomeDelta{Repositories: []core.RepoDelta{{
		Root:         root,
		BaselineTree: &baseline,
		CurrentTree:  "new",
		BaseCommit:   &baseCommit,
		HeadCommit:   &headCommit,
		Patch:        "+one",
		ChangedLines: 1,
	}}}))
	gate.awaitEntered(t)
	relations := environment.groupBChildRelationList()
	if len(relations) == 0 {
		t.Fatal("the child is registered in the sub-agent index")
	}
	relation := relations[0]
	group := onlyActiveGroup(environment.storedState())
	if group == nil {
		t.Fatal("the review row holds its group")
	}
	if group.Registrations[0].ChildSessionID != nil {
		t.Fatalf("the review row saved the child ID %q before registration returned", *group.Registrations[0].ChildSessionID)
	}
	if want := core.SubagentKindReviewer.RequestKey(group.Registrations[0].RequestKey); relation.RequestKey != want {
		t.Fatalf("the index holds the key %q, want %q", relation.RequestKey, want)
	}

	groupBShutdown(t, old)
	environment.groupBSetRegisteredGate(nil)
	restarted := fastReviewHost(manager.control, armed(), environment)
	child := waitForChild(t, environment, restarted, session)
	if child != relation.ChildSessionID {
		t.Fatalf("the new host adopted %q, want %q", child, relation.ChildSessionID)
	}
	if count := len(environment.childList()); count != 1 {
		t.Fatalf("%d children are registered, want the one adopted", count)
	}
	gate.release() // the retired host's event channel is closed now
	// Rust yields once to let the retired host run; a real pause gives it more
	// time to close something it must not.
	time.Sleep(50 * time.Millisecond)
	if closed := environment.closedList(); len(closed) != 0 {
		t.Fatalf("the adopted child was closed: %v", closed)
	}
	groupBShutdown(t, restarted)
}

func TestStartupRestoresGroupBeforePushOrOverrideAdmission(t *testing.T) {
	session := testSessionID("startup-group-gate")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	driver, _ := review.TurnReviewDriverStart(groupBSeed("inspect the push"), "group-1", 1)
	driver.DeltaCaptured([]core.RepoDelta{pushDelta("/workspace/app", "newtree")})
	active, child := "group-1", "busy-child"
	environment.setState(core.TurnReviewState{
		PushFindings: []core.PushFindingsRecord{{
			ReviewID:  "older-verdict",
			Trees:     map[string][2]string{"/workspace/app": {"newtree", "bbbbbbb456"}},
			Synthesis: "older finding",
		}},
		OpenReviews: []core.OpenReview{{
			Active: &active,
			ActiveGroup: &core.ActiveReviewGroup{
				Driver:    driver.Snapshot(),
				Reviewers: []ReviewerIdentity{{}},
				Registrations: []core.ReviewerRegistration{{
					Role:           "reviewer-1",
					RequestKey:     "stable-key",
					ChildSessionID: &child,
				}},
			},
		}},
	})
	environment.setOwner(session)
	gate := environment.blockSweep()
	host := fastReviewHost(manager.control, pushConfig(), environment)
	gate.awaitEntered(t)
	push := make(chan pushOutcome, 1)
	go func() {
		value, err := host.BeginPush(t.Context(), session, ReviewScopeWorkingDirectory{})
		push <- pushOutcome{value, err}
	}()
	overrideRequest := make(chan pushOutcome, 1)
	go func() {
		value, err := host.OverridePush(t.Context(), session, nil, oneOverride("old finding"))
		overrideRequest <- pushOutcome{value, err}
	}()
	// Rust yields once; neither request may finish while the sweep is held.
	time.Sleep(100 * time.Millisecond)
	if groupBFinishedYet(push) || groupBFinishedYet(overrideRequest) {
		t.Fatal("a push or override was admitted before the startup sweep restored the group")
	}
	gate.release()
	// The restored review owns its root, so a review that captures it is
	// refused when it is ready to open, and an override of the older verdict
	// for that root is refused at once.
	_, _, capture := manager.nextReviewer(func(_ *string, action client.ReviewerAction) bool {
		_, isCapture := action.(client.ReviewerActionCaptureDelta)
		return isCapture
	})
	groupBSend(t, capture, accepted(client.ReviewerOutcomeDelta{
		Repositories: []core.RepoDelta{pushDelta("/workspace/app", "othertree")},
	}))
	if refusal := groupBRefusal(t, awaitPush(t, push).err); !strings.Contains(refusal, "is already in the open review of") {
		t.Fatalf("the overlapping push is refused with %q", refusal)
	}
	if refusal := groupBRefusal(t, awaitPush(t, overrideRequest).err); !strings.Contains(refusal, "is still open") {
		t.Fatalf("the override is refused with %q", refusal)
	}
	group := onlyActiveGroup(environment.storedState())
	if group == nil {
		t.Fatal("the restored group is still stored")
	}
	if got := group.Registrations[0].ChildSessionID; got == nil || *got != "busy-child" {
		t.Fatalf("the restored registration names %v, want busy-child", got)
	}
	groupBShutdown(t, host)
}

// Hard-won: #1448: startup retained failed reviewer roles as if they still owned review work.
func TestStartupReapsSettledAndOrphanedReviewersButPreservesTheirBusyPeer(t *testing.T) {
	session := testSessionID("reap-settled")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	driver, _ := review.TurnReviewDriverStart(groupBSeed("inspect the changes"), "partly-failed-group", 2)
	driver.DeltaCaptured([]core.RepoDelta{pushDelta("/workspace/app", "newtree")})
	failedChild := "failed-child"
	driver.RoleFailed("reviewer-1", &failedChild, l10n.Msg("startup failed"))
	var registrations []core.ReviewerRegistration
	for _, pair := range [][2]string{{"reviewer-1", "failed-child"}, {"reviewer-2", "busy-child"}} {
		child := pair[1]
		registrations = append(registrations, core.ReviewerRegistration{
			Role:           pair[0],
			RequestKey:     "key-" + child,
			ChildSessionID: &child,
		})
	}
	for _, registration := range registrations {
		environment.groupBAddChildRelation(ReviewerChildRelation{
			ParentSessionID: session,
			RequestKey:      core.SubagentKindReviewer.RequestKey(registration.RequestKey),
			ChildSessionID:  *registration.ChildSessionID,
		})
	}
	environment.groupBAddChildRelation(ReviewerChildRelation{
		ParentSessionID: session,
		RequestKey:      "reviewer:orphan-key",
		ChildSessionID:  "orphan-child",
	})
	environment.setOwner(session)
	active := "partly-failed-group"
	environment.setState(core.TurnReviewState{OpenReviews: []core.OpenReview{{
		Active: &active,
		ActiveGroup: &core.ActiveReviewGroup{
			Driver:        driver.Snapshot(),
			Reviewers:     make([]ReviewerIdentity, 2),
			Registrations: registrations,
		},
	}}})
	host := fastReviewHost(manager.control, armed(), environment)
	waitUntil(t, "only the role still awaiting an outcome survives startup", func() bool {
		closed := environment.closedList()
		started := environment.startedList()
		if slices.Contains(closed, "busy-child") {
			t.Fatalf("the busy child was closed: %v", closed)
		}
		if slices.Contains(started, "failed-child") {
			t.Fatalf("the failed child was started: %v", started)
		}
		return slices.Contains(closed, "failed-child") &&
			slices.Contains(closed, "orphan-child") &&
			slices.Contains(started, "busy-child")
	})
	groupBShutdown(t, host)
	if onlyActive(environment.storedState()) == nil {
		t.Fatal("the review with the busy peer is still stored")
	}
}

// A restart finds every finished reviewer of an old store at once (19,196 in
// the live one). The sweep closes them concurrently up to its measured width,
// and a close that fails retries on its own instead of holding the queue.
func TestStartupSweepClosesFinishedReviewersConcurrentlyWithinItsWidthPastAFailingOne(t *testing.T) {
	session := testSessionID("sweep-many")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	for index := range 200 {
		environment.groupBAddChildRelation(ReviewerChildRelation{
			ParentSessionID: session,
			RequestKey:      fmt.Sprintf("reviewer:old-%d", index),
			ChildSessionID:  fmt.Sprintf("old-child-%d", index),
		})
	}
	environment.groupBSetCloseError("worker unreachable")
	host := fastReviewHost(manager.control, armed(), environment)
	// The bound is ten seconds in Rust: the failed close retries after a delay.
	deadline := time.Now().Add(10 * time.Second)
	for len(environment.closedList()) < 200 {
		if time.Now().After(deadline) {
			t.Fatalf("every finished reviewer is closed, the failed one on its retry: %d of 200 closed", len(environment.closedList()))
		}
		time.Sleep(10 * time.Millisecond)
	}
	most := environment.mostClosesInFlight.Load()
	if most <= 1 || most > SweepCloseWidth {
		t.Fatalf("the sweep closes concurrently but never past its width: %d", most)
	}
	groupBShutdown(t, host)
}

// Hard-won: f61b30a62: a restored reviewer whose session ended without a report left its review open forever
func TestARestoredReviewerThatEndsWithoutAnOutcomeLeavesAnIncompleteReview(t *testing.T) {
	session := testSessionID("restored-ended")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	host, children := restoreBusyGroupWithRetry(t, manager, environment, 2, 50*time.Millisecond)

	host.ChildEnded(children[0], l10n.Msg("the reviewer's session ended (stopped)"))
	realDefect := "real defect"
	finishChild(t, host, environment, session, children[1], &realDefect)
	waitUntilReviewResolves(t, host, session)

	complete, failures := deliveredFindings(t, environment)
	if complete {
		t.Fatalf("the review is complete although a reviewer never reported: %+v", failures)
	}
	if len(failures) != 1 {
		t.Fatalf("%d reviewers failed, want 1: %+v", len(failures), failures)
	}
	if !strings.Contains(failures[0].Label, "Reviewer 1") {
		t.Fatalf("%+v", failures)
	}
	if !strings.Contains(failures[0].Reason, "session ended (stopped)") {
		t.Fatalf("%+v", failures)
	}
	if group := onlyActiveGroup(environment.storedState()); group != nil {
		t.Fatalf("the resolved review still has its group: %+v", group)
	}
	groupBShutdown(t, host)
}

// Hard-won: f61b30a62: a restored reviewer whose session had already ended left its review open forever
func TestARestoredReviewerWhoseSessionAlreadyEndedFailsItsRole(t *testing.T) {
	session := testSessionID("restored-start")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	environment.setStanding("busy-child-1", ChildStanding{Ended: endedAs(core.SessionStateStopped)})
	host, children := restoreBusyGroupWithRetry(t, manager, environment, 2, 50*time.Millisecond, "busy-child-1")

	realDefect := "real defect"
	finishChild(t, host, environment, session, children[1], &realDefect)
	waitUntilReviewResolves(t, host, session)

	complete, failures := deliveredFindings(t, environment)
	if complete {
		t.Fatalf("the review is complete although a reviewer's session had ended: %+v", failures)
	}
	if len(failures) != 1 {
		t.Fatalf("%d reviewers failed, want 1: %+v", len(failures), failures)
	}
	if !strings.Contains(failures[0].Reason, "ended before the review was restored (stopped)") {
		t.Fatalf("%+v", failures)
	}
	if environment.hasStarted("busy-child-1") {
		t.Fatal("an ended child is not started")
	}
	groupBShutdown(t, host)
}

// Hard-won: pre-push review of 4aaf9274c: a restored reviewer whose standing could not be read was started as live and never settled if it had ended
func TestARestoredReviewerWhoseStandingCannotBeReadWaitsAndReadsAgain(t *testing.T) {
	session := testSessionID("restored-unread")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	environment.failNextStandingRead("busy-child-1", "database is locked")
	environment.setStanding("busy-child-1", ChildStanding{Ended: endedAs(core.SessionStateStopped)})
	host, children := restoreBusyGroupWithRetry(t, manager, environment, 2, 50*time.Millisecond, "busy-child-1")

	// The unread child is neither started nor failed while the read fails.
	if _, shown := host.View(session); !shown {
		t.Fatal("the review stays open while a standing cannot be read")
	}
	if environment.hasStarted("busy-child-1") {
		t.Fatal("the unread child was started")
	}
	realDefect := "real defect"
	finishChild(t, host, environment, session, children[1], &realDefect)
	// The read is repeated on the review's retry delay (50 ms first), and
	// then the ended session settles the role.
	waitUntilReviewResolves(t, host, session)

	complete, failures := deliveredFindings(t, environment)
	if complete {
		t.Fatalf("the review is complete although a reviewer's session had ended: %+v", failures)
	}
	if len(failures) != 1 {
		t.Fatalf("%d reviewers failed, want 1: %+v", len(failures), failures)
	}
	if !strings.Contains(failures[0].Reason, "ended before the review was restored (stopped)") {
		t.Fatalf("%+v", failures)
	}
	if environment.hasStarted("busy-child-1") {
		t.Fatal("an ended child is not started")
	}
	groupBShutdown(t, host)
}

// Hard-won: pre-push review of d31ae04cd: an ended reviewer whose standing could not be read was failed, discarding a handback it had saved
func TestAnEndedReviewerWhoseStandingCannotBeReadIsReadAgainBeforeItSettles(t *testing.T) {
	session := testSessionID("ended-unread")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	host, children := restoreBusyGroupWithRetry(t, manager, environment, 2, 50*time.Millisecond)
	environment.failNextStandingRead(children[0], "database is locked")
	environment.setStanding(children[0], ChildStanding{
		Ended:    endedAs(core.SessionStateStopped),
		Handback: storedHandback(t, environment, "reviewer-1", "real defect"),
	})

	host.ChildEnded(children[0], l10n.Msg("the reviewer's session ended (stopped)"))
	other := "other"
	finishChild(t, host, environment, session, children[1], &other)
	// The first read fails, so the role waits; the read repeated on the
	// review's retry delay finds the handback.
	waitUntilReviewResolves(t, host, session)

	complete, failures := deliveredFindings(t, environment)
	if !complete {
		t.Fatalf("the saved handback was discarded: %+v", failures)
	}
	if len(failures) != 0 {
		t.Fatalf("%+v", failures)
	}
	groupBShutdown(t, host)
}

// Hard-won: pre-push review of 4aaf9274c: an ended reviewer's failure bypassed the serialized outcome path, so a failed save of another outcome dropped it
func TestAnEndedReviewersFailureIsAppliedAfterAFailedOutcomeSave(t *testing.T) {
	session := testSessionID("ended-during-save")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	host, children := restoreBusyGroupWithRetry(t, manager, environment, 2, 50*time.Millisecond)

	// Reviewer 1's outcome is saving, and the save will fail.
	gate := environment.blockSaves()
	environment.groupBSetSaveError("database busy")
	first := groupBFinishAsync(t, host, session, children[0], "real defect")
	gate.awaitEntered(t)
	// Reviewer 2's session ends while that save is pending.
	host.ChildEnded(children[1], l10n.Msg("the reviewer's session ended (error)"))
	time.Sleep(200 * time.Millisecond)
	gate.release()
	if failure := groupBAwaitFailure(t, first); !strings.Contains(failure, "database busy") {
		t.Fatalf("the first save failed with %q, want database busy", failure)
	}

	// The failed save restored reviewer 1's role to awaiting; reviewer 2's
	// failure waited behind it and is applied now.
	realDefect := "real defect"
	if err := host.ReviewerFinished(testContext(t), session, children[0], &realDefect); err != nil {
		t.Fatalf("the repeated report is saved: %v", err)
	}
	waitUntilReviewResolves(t, host, session)

	complete, failures := deliveredFindings(t, environment)
	if complete {
		t.Fatalf("the review is complete although reviewer 2's session ended: %+v", failures)
	}
	if len(failures) != 1 {
		t.Fatalf("%d reviewers failed, want 1: %+v", len(failures), failures)
	}
	if !strings.Contains(failures[0].Label, "Reviewer 2") {
		t.Fatalf("%+v", failures)
	}
	if !strings.Contains(failures[0].Reason, "session ended (error)") {
		t.Fatalf("%+v", failures)
	}
	groupBShutdown(t, host)
}

// Hard-won: pre-push review of 2442c5f00: a reviewer that ended while its handback was queued was never settled when that handback's save failed after the delegation observing it was gone
func TestAReviewerThatEndedBehindAFailingSaveIsSettledFromItsStanding(t *testing.T) {
	session := testSessionID("ended-queued-save-fails")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	host, children := restoreBusyGroupWithRetry(t, manager, environment, 2, 50*time.Millisecond)
	environment.setStanding(children[1], ChildStanding{Ended: endedAs(core.SessionStateStopped)})

	// Reviewer 1's outcome is saving, and both it and the next save fail.
	gate := environment.blockSaves()
	environment.groupBSetSaveError("database busy")
	// The failed save is followed by a repair save of the restored state, and
	// then by the second reviewer's save; both fail too.
	environment.groupBSetExtraSaveFailures(2)
	first := groupBFinishAsync(t, host, session, children[0], "real defect")
	gate.awaitEntered(t)
	// Reviewer 2's handback queues behind that save, and its session ends.
	// The delegation that carries the handback gives up on the failure.
	second := groupBFinishAsync(t, host, session, children[1], "late report")
	time.Sleep(200 * time.Millisecond)
	host.ChildEnded(children[1], l10n.Msg("the reviewer's session ended (stopped)"))
	time.Sleep(200 * time.Millisecond)
	gate.release()
	if failure := groupBAwaitFailure(t, first); !strings.Contains(failure, "database busy") {
		t.Fatalf("the first save failed with %q, want database busy", failure)
	}
	if failure := groupBAwaitFailure(t, second); !strings.Contains(failure, "database busy") {
		t.Fatalf("the second save failed with %q, want database busy", failure)
	}

	realDefect := "real defect"
	if err := host.ReviewerFinished(testContext(t), session, children[0], &realDefect); err != nil {
		t.Fatalf("the repeated report is saved: %v", err)
	}
	waitUntilReviewResolves(t, host, session)

	complete, failures := deliveredFindings(t, environment)
	if complete {
		t.Fatalf("the review is complete although reviewer 2's session ended: %+v", failures)
	}
	if len(failures) != 1 {
		t.Fatalf("%d reviewers failed, want 1: %+v", len(failures), failures)
	}
	if !strings.Contains(failures[0].Label, "Reviewer 2") {
		t.Fatalf("%+v", failures)
	}
	if !strings.Contains(failures[0].Reason, "session ended (stopped)") {
		t.Fatalf("%+v", failures)
	}
	groupBShutdown(t, host)
}

// Hard-won: pre-push review of 2442c5f00: a stored handback of another command settled an ended reviewer's role as its answer
func TestAnEndedReviewersHandbackForAnotherCommandIsNotItsAnswer(t *testing.T) {
	session := testSessionID("ended-other-command")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	host, children := restoreBusyGroupWithRetry(t, manager, environment, 2, 50*time.Millisecond)
	stale := storedHandback(t, environment, "reviewer-1", "an earlier task's report")
	stale.CommandID = "another-command"
	environment.setStanding(children[0], ChildStanding{Ended: endedAs(core.SessionStateStopped), Handback: stale})

	host.ChildEnded(children[0], l10n.Msg("the reviewer's session ended (stopped)"))
	other := "other"
	finishChild(t, host, environment, session, children[1], &other)
	waitUntilReviewResolves(t, host, session)

	complete, failures := deliveredFindings(t, environment)
	if complete {
		t.Fatalf("%+v", failures)
	}
	if len(failures) != 1 {
		t.Fatalf("%d reviewers failed, want 1: %+v", len(failures), failures)
	}
	if !strings.Contains(failures[0].Label, "Reviewer 1") {
		t.Fatalf("%+v", failures)
	}
	groupBShutdown(t, host)
}

// After a restart a start error can be transient, so a live restored
// reviewer that fails to start keeps its role.
func TestALiveRestoredReviewerThatFailsToStartIsNotFailed(t *testing.T) {
	session := testSessionID("restored-transient")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	environment.groupBSetStartError("relay not ready")
	host, children := restoreBusyGroupWithRetry(t, manager, environment, 2, 50*time.Millisecond)

	time.Sleep(200 * time.Millisecond)
	if _, shown := host.View(session); !shown {
		t.Fatal("the review stays open")
	}
	realDefect, noFindings := "real defect", "No findings."
	finishChild(t, host, environment, session, children[0], &realDefect)
	finishChild(t, host, environment, session, children[1], &noFindings)
	waitUntilReviewResolves(t, host, session)

	complete, failures := deliveredFindings(t, environment)
	if !complete || len(failures) != 0 {
		t.Fatalf("complete %v, failures %+v", complete, failures)
	}
	groupBShutdown(t, host)
}

// Hard-won: f61b30a62: a review of a destroyed requester retried its undeliverable verdict forever
func TestAReviewWhoseRequesterWasDestroyedIsDroppedWithoutRetrying(t *testing.T) {
	session := testSessionID("restored-destroyed")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	host, children := restoreBusyGroupWithRetry(t, manager, environment, 2, 50*time.Millisecond)
	environment.ownerDeleted.Store(true)

	for _, child := range children {
		host.ChildEnded(child, l10n.Msg("the reviewer's session ended (removed)"))
	}
	waitUntilReviewResolves(t, host, session)

	// The first retry would come after 50 milliseconds.
	time.Sleep(150 * time.Millisecond)
	attempts := environment.deletedOwnerSaves.Load()
	if attempts < 1 {
		t.Fatalf("the verdict was never attempted: %d saves", attempts)
	}
	if _, shown := host.View(session); shown {
		t.Fatal("the review of a destroyed requester is still shown")
	}
	time.Sleep(150 * time.Millisecond)
	if after := environment.deletedOwnerSaves.Load(); after != attempts {
		t.Fatalf("the undeliverable verdict is not attempted again: %d saves, then %d", attempts, after)
	}
	groupBShutdown(t, host)
}

// Hard-won: pre-push review: a reviewer ending under a destroyed requester failed its outcome save and was re-reported forever
func TestAReviewerEndingUnderADestroyedRequesterDropsTheReview(t *testing.T) {
	session := testSessionID("restored-destroyed-reviewer")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	host, children := restoreBusyGroupWithRetry(t, manager, environment, 2, 50*time.Millisecond)
	environment.ownerDeleted.Store(true)

	// One reviewer ends; the other is still running, so the group has not
	// resolved and only the owner check can end the review.
	host.ChildEnded(children[0], l10n.Msg("the reviewer's session ended (removed)"))
	waitUntilReviewResolves(t, host, session)
	// The failed outcome save queued a save of the restored state before the
	// owner check dropped the review. That save belongs to the first attempt,
	// not to a retry, and it can still be in the lane when the view goes.
	waitUntilPersistenceCatchesUp(t, host, environment)

	attempts := environment.deletedOwnerSaves.Load()
	// The end-report retry would come after 50 milliseconds.
	time.Sleep(150 * time.Millisecond)
	if after := environment.deletedOwnerSaves.Load(); after != attempts {
		t.Fatalf("an ended reviewer's report is not retried for a destroyed requester: %d saves, then %d", attempts, after)
	}
	groupBShutdown(t, host)
}

// Hard-won: f61b30a62: a reviewer that ended with an undelivered handback lost its verdict
func TestAReviewerThatEndsWithAnUndeliveredHandbackResolvesWithIt(t *testing.T) {
	session := testSessionID("restored-handback")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	host, children := restoreBusyGroupWithRetry(t, manager, environment, 2, 50*time.Millisecond)
	handback := storedHandback(t, environment, "reviewer-1", "real defect")
	recovered := core.RestartContinuationID(handback.CommandID)
	original := *handback
	// Hard-won: ebb2e9611: the original handback did not answer its recovered turn.
	if answer := (ChildStanding{Handback: &original}).AnswerTo(recovered); answer == nil || *answer != "real defect" {
		t.Fatalf("the handback answers its recovered turn with %v, want real defect", answer)
	}
	handback.CommandID = recovered
	environment.setStanding(children[0], ChildStanding{Ended: endedAs(core.SessionStateStopped), Handback: handback})

	host.ChildEnded(children[0], l10n.Msg("the reviewer's session ended (stopped)"))
	noFindings := "No findings."
	finishChild(t, host, environment, session, children[1], &noFindings)
	waitUntilReviewResolves(t, host, session)

	complete, failures := deliveredFindings(t, environment)
	if !complete {
		t.Fatalf("%+v", failures)
	}
	if len(failures) != 0 {
		t.Fatalf("%+v", failures)
	}
	groupBShutdown(t, host)
}

func TestARestoredReviewerCanHandBackItsPreloadedPrompt(t *testing.T) {
	session := testSessionID("restored-preloaded-handback")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	host, children := restoreBusyGroupWithRetry(t, manager, environment, 2, 50*time.Millisecond)
	handback := storedHandback(t, environment, "reviewer-1", "real defect")
	startupKey := core.SubagentKindReviewer.StartupRequestKey("key-" + children[0])
	group := core.GeneratedPromptSubagentSpawnID(startupKey)
	handback.CommandID = store.StartupStepID(group, "prompt")
	environment.setStanding(children[0], ChildStanding{Ended: endedAs(core.SessionStateStopped), Handback: handback})
	host.ChildEnded(children[0], l10n.Msg("the reviewer's session ended (stopped)"))
	noFindings := "No findings."
	finishChild(t, host, environment, session, children[1], &noFindings)
	waitUntilReviewResolves(t, host, session)
	complete, failures := deliveredFindings(t, environment)
	if !complete || len(failures) != 0 {
		t.Fatalf("complete %v, failures %+v", complete, failures)
	}
	groupBShutdown(t, host)
}

// Ending is a fact about a role only until it has an outcome, and it counts
// once however often it is reported.
func TestAReviewerEndingAfterItsOutcomeOrTwiceFailsNothingMore(t *testing.T) {
	session := testSessionID("restored-idempotent")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	host, children := restoreBusyGroupWithRetry(t, manager, environment, 2, 50*time.Millisecond)

	realDefect := "real defect"
	if err := host.ReviewerFinished(testContext(t), session, children[0], &realDefect); err != nil {
		t.Fatalf("the report is saved: %v", err)
	}
	// Closing a finished child ends its session; its report stands.
	host.ChildEnded(children[0], l10n.Msg("the reviewer's session ended (stopped)"))
	if _, shown := host.View(session); !shown {
		t.Fatal("reviewer 2 is still awaited")
	}
	for range 2 {
		host.ChildEnded(children[1], l10n.Msg("the reviewer's session ended (error)"))
	}
	waitUntilReviewResolves(t, host, session)

	complete, failures := deliveredFindings(t, environment)
	if complete {
		t.Fatalf("%+v", failures)
	}
	if len(failures) != 1 {
		t.Fatalf("%d reviewers failed, want 1: %+v", len(failures), failures)
	}
	if !strings.Contains(failures[0].Label, "Reviewer 2") {
		t.Fatalf("%+v", failures)
	}
	groupBShutdown(t, host)
}

// A review someone asked for delivers its findings: a findings verdict is
// forwarded to the primary agent as soon as it is reached, without waiting
// for a surface to choose Forward.

// A child has its own worker, so launching it never takes its parent's
// reviewer lease. Cancellation still closes the child.
func TestAReviewerChildStartsWithoutTakingItsParentsReviewerLease(t *testing.T) {
	session := testSessionID("startrefuse")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	host := fastReviewHost(manager.control, armed(), environment)
	child := openAReviewToItsFirstPoll(t, manager, host, environment)
	shown, ok := host.View(session)
	if !ok {
		t.Fatal("the host shows the review")
	}
	hasChildren := false
	for range shown.ReviewerChildren() {
		hasChildren = true
		break
	}
	if !hasChildren {
		t.Fatalf("the review shows no reviewer child: %+v", shown)
	}
	if request := manager.tryNext(100 * time.Millisecond); request != nil {
		t.Fatalf("launching the child sends no reviewer command to its parent, got %T", request)
	}
	noFindings := "No findings."
	finishChild(t, host, environment, session, child, &noFindings)
	waitUntil(t, "the finished child is closed", func() bool {
		return slices.Contains(environment.closedList(), child)
	})
	groupBShutdown(t, host)
}

func TestAReviewerWithoutAHandbackFailsWithoutAdvancingTheBaseline(t *testing.T) {
	session := testSessionID("nohandback")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	host := fastReviewHost(manager.control, armed(), environment)
	child := openAReviewToItsFirstPoll(t, manager, host, environment)
	finishChild(t, host, environment, session, child, nil)
	waitUntil(t, "failed reviewer resolves itself", func() bool {
		_, shown := host.View(session)
		return !shown
	})
	if active := onlyActive(environment.storedState()); active != nil {
		t.Fatalf("the failed review is still the active one: %q", *active)
	}
	groupBShutdown(t, host)
}

// Per-turn review was removed: a turn that answers a prompt, or that the
// harness starts on its own, arms nothing.
func TestTheEndOfATurnArmsNoReview(t *testing.T) {
	session := testSessionID("noturnarm")
	manager := newFakeManager(t, session)
	host := fastReviewHost(manager.control, pushConfig(), newFakeEnvironment())
	for _, promptDriven := range []bool{true, false} {
		for _, execution := range []core.MaterializedExecutionState{
			core.MaterializedExecutionStateRunning{StartedAtMs: 0},
			core.MaterializedExecutionStateIdle{},
		} {
			observed := viewOf(t, session, execution, promptDriven)
			host.Observe(session, &observed)
		}
	}
	// Publishing `review_open` is bookkeeping beside a review; nothing the
	// host does here may start one.
	if request := manager.tryNext(300 * time.Millisecond); request != nil {
		t.Fatalf("a view must not arm a review, got %T", request)
	}
	if _, shown := host.View(session); shown {
		t.Fatal("a view armed a review")
	}
	groupBShutdown(t, host)
}

// The actor has received the request in its queue by the time Recv asks for Done.
type waitingForReviewReply struct {
	context.Context
	waiting chan struct{}
}

func (c waitingForReviewReply) Done() <-chan struct{} {
	select {
	case c.waiting <- struct{}{}:
	default:
	}
	return c.Context.Done()
}

func TestSettlementDefersReviewAdmission(t *testing.T) {
	for _, scenario := range []string{"person", "agent", "shutdown"} {
		t.Run(scenario, func(t *testing.T) {
			id := testSessionID("settlement")
			manager := newFakeManager(t, id)
			host := fastReviewHost(manager.control, armed(), newFakeEnvironment())
			if scenario != "shutdown" {
				defer groupBShutdown(t, host)
			}
			ctx := testContext(t)
			if err := host.NotifySessionSuspended(ctx, id); err != nil {
				t.Fatal(err)
			}
			hold := func(id string) func() {
				open, release, err := host.HoldSettlement(ctx, id)
				if open || err != nil {
					t.Fatalf("hold %s: %v %v", id, open, err)
				}
				return release
			}
			first, second := hold(id), hold(id)
			request := waitingForReviewReply{ctx, make(chan struct{}, 1)}
			done := make(chan error, 1)
			go func() {
				if scenario != "agent" {
					done <- host.Start(request, id)
					return
				}
				_, err := host.BeginPush(request, id, ReviewScopeWorkingDirectory{})
				done <- err
			}()
			select {
			case <-request.waiting:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			first()
			first()
			other := hold("other")
			defer other()
			if open, err := host.HasOpenReview(ctx, id); open || err != nil {
				t.Fatalf("while held: %v %v", open, err)
			}
			select {
			case err := <-done:
				t.Fatalf("early reply: %v", err)
			default:
			}
			if scenario == "shutdown" {
				groupBShutdown(t, host)
				select {
				case err := <-done:
					refusal, ok := core.RefusalOf(err)
					if !ok || !strings.Contains(refusal.Message(), "the daemon is shutting down") {
						t.Fatalf("shutdown refusal: %v", err)
					}
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
				return
			}
			second()
			_, _, capture := manager.nextReviewer(func(_ *string, action client.ReviewerAction) bool {
				_, ok := action.(client.ReviewerActionCaptureDelta)
				return ok
			})
			open, release, err := host.HoldSettlement(ctx, id)
			release()
			capture.Send(refused("test capture stopped"))
			if !open || err != nil {
				t.Fatalf("during preparation: %v %v", open, err)
			}
			select {
			case err := <-done:
				if err == nil {
					t.Fatal("expected capture refusal")
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		})
	}
}

func TestCancelledSettlementReleasesUnseenGrant(t *testing.T) {
	host := TurnReviewHost{Events: async.NewUnbounded[HostEvent](), Shared: &HostShared{}}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := host.HoldSettlement(ctx, "child"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	state := HostState{StartupReady: true}
	for _, held := range []bool{true, false} {
		event, ok, _ := host.Events.TryRecv()
		if !ok {
			t.Fatal("missing settlement event")
		}
		state.Handle(t.Context(), event)
		if state.settling("child") != held {
			t.Fatalf("want held=%t after %T", held, event)
		}
	}
}
