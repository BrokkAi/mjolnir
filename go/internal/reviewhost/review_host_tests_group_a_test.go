// Port of mj-review-host/src/review_host/tests.rs, the tests whose `fn` line is
// between line 985 and line 2514: the review that waits for the recovery
// copy, the brief writer, restarts, persistence, close backoff, and the
// reports of one and of several reviewers. The shared fixtures are in
// review_host_support_test.go; the helpers below that start with "ga" belong to
// this file.

package reviewhost

import (
	"context"
	"errors"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"unicode"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// gaTimeout is a context that ends with the test and after d.
func gaTimeout(t *testing.T, d time.Duration) (context.Context, context.CancelFunc) {
	t.Helper()
	return context.WithTimeout(t.Context(), d)
}

// gaShutdown is `host.shutdown().await.unwrap()`.
func gaShutdown(t *testing.T, host TurnReviewHost) {
	t.Helper()
	if err := host.Shutdown(testContext(t)); err != nil {
		t.Fatalf("shutdown the host: %v", err)
	}
}

// gaRequireContains fails unless text contains want.
func gaRequireContains(t *testing.T, text, want string) {
	t.Helper()
	if !strings.Contains(text, want) {
		t.Fatalf("%q is missing from:\n%s", want, text)
	}
}

// gaRequireNotContains fails when text contains unwanted.
func gaRequireNotContains(t *testing.T, text, unwanted string) {
	t.Helper()
	if strings.Contains(text, unwanted) {
		t.Fatalf("%q must not be in:\n%s", unwanted, text)
	}
}

// gaIsCapture matches the capture of a change.
func gaIsCapture(_ *string, action client.ReviewerAction) bool {
	_, isCapture := action.(client.ReviewerActionCaptureDelta)
	return isCapture
}

// gaIsRecordReviewed matches the recording of the reviewed baseline.
func gaIsRecordReviewed(_ *string, action client.ReviewerAction) bool {
	_, isRecord := action.(client.ReviewerActionRecordReviewed)
	return isRecord
}

// gaCapturedChange is the capture of one change of /workspace/app, the way
// the worker answers it.
func gaCapturedChange(baseline, current, patch, diffstat string, changedLines int) async.Result[client.ReviewerOutcome] {
	base, head := "basecommit", "headcommit"
	return accepted(client.ReviewerOutcomeDelta{Repositories: []core.RepoDelta{{
		BaseCommit:   &base,
		HeadCommit:   &head,
		BaseKind:     nil,
		Root:         "/workspace/app",
		BaselineTree: &baseline,
		CurrentTree:  current,
		Patch:        patch,
		Diffstat:     diffstat,
		ChangedLines: changedLines,
		Files:        []core.FileLineChange{},
		MergedIn:     []string{},
	}}})
}

// gaOneLineChange is the capture most of these tests answer with.
func gaOneLineChange(baseline, current string) async.Result[client.ReviewerOutcome] {
	return gaCapturedChange(baseline, current, "diff --git a/a b/a\n@@\n+one\n", "1 file changed, 1 insertion(+)", 1)
}

// gaWaitClosed waits until the fake has closed child.
func gaWaitClosed(t *testing.T, environment *fakeEnvironment, child, what string) {
	t.Helper()
	waitUntil(t, what, func() bool { return slices.Contains(environment.closedList(), child) })
}

// gaRequireActiveGroup is the stored row's group of the open review.
func gaRequireActiveGroup(t *testing.T, environment *fakeEnvironment) *core.ActiveReviewGroup {
	t.Helper()
	group := onlyActiveGroup(environment.storedState())
	if group == nil {
		t.Fatal("the stored row has an active group")
	}
	return group
}

// gaRequireView is the host's view of the session's review.
func gaRequireView(t *testing.T, host TurnReviewHost, session string) wiretypes.RuntimeReviewView {
	t.Helper()
	shown, ok := host.View(session)
	if !ok {
		t.Fatal("the host shows the review")
	}
	return shown
}

// gaHasReviewerChild reports whether the view lists child among its reviewers.
func gaHasReviewerChild(shown wiretypes.RuntimeReviewView, child string) bool {
	return slices.Contains(slices.Collect(shown.ReviewerChildren()), child)
}

// gaReplyAccepted is `reply.send(..).unwrap()`: the host still waits for it.
func gaReplyAccepted(t *testing.T, reply reviewerReply, outcome async.Result[client.ReviewerOutcome]) {
	t.Helper()
	if !reply.Send(outcome) {
		t.Fatal("the host still waits for the reviewer's reply")
	}
}

// gaWaitForCleanRecording is Rust's wait_for_clean_recording: the review's
// view goes away without any request of the session's worker, and nothing
// queued behind it.
func gaWaitForCleanRecording(t *testing.T, manager *fakeManager, host TurnReviewHost, session string) {
	t.Helper()
	deadline := time.Now().Add(testWait)
	for {
		if _, shown := host.View(session); !shown {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the clean review closes without a separate completion notice")
		}
		polled, cancel := gaTimeout(t, time.Millisecond)
		request, ok := manager.nextNonReviewOpen(polled)
		cancel()
		if ok {
			t.Fatalf("unexpected request for %s", sessionruntime.RemoteSessionRequestSessionID(request))
		}
	}
	// Drain publications queued while the review was closing, including any
	// redundant notice spawned just before the view disappeared.
	if request := manager.tryNext(20 * time.Millisecond); request != nil {
		t.Fatalf("unexpected request for %s after the review closed", sessionruntime.RemoteSessionRequestSessionID(request))
	}
}

// gaSettleHost lets the work a wrongly repeated start would have queued show
// up. Rust yields to its single-threaded runtime fifty times, which runs every
// ready task each time; the Go goroutines run in parallel, so each round also
// asks the host loop a question, which it answers only after every event
// queued before it.
func gaSettleHost(t *testing.T, host TurnReviewHost, session string) {
	t.Helper()
	for range 50 {
		runtime.Gosched()
		if _, err := host.HasOpenReview(testContext(t), session); err != nil {
			t.Fatalf("the host answers while it settles: %v", err)
		}
	}
}

// gaRoleRow is one row of a review's roles as the tests compare them.
type gaRoleRow struct {
	label string
	state string
	child *string
}

// gaChain is the review chain of /workspace/app in a stored row; Rust indexes
// the map and panics when it has none.
func gaChain(t *testing.T, state core.TurnReviewState) core.ReviewChainState {
	t.Helper()
	chain, ok := state.ReviewChains["/workspace/app"]
	if !ok {
		t.Fatal("the stored row has a review chain of /workspace/app")
	}
	return chain
}

// gaStackRecordingEnvironment is the fake environment that also records the
// call stack of every save. Rust records the thread each write ran on and
// compares it with the test's thread, which also runs the host; Go has no
// thread ids, so the stack of the save says whether it ran on the host loop.
type gaStackRecordingEnvironment struct {
	*fakeEnvironment
	stackMu    sync.Mutex
	saveStacks []string
}

func (e *gaStackRecordingEnvironment) recordStack() {
	buffer := make([]byte, 64<<10)
	buffer = buffer[:runtime.Stack(buffer, false)]
	e.stackMu.Lock()
	defer e.stackMu.Unlock()
	e.saveStacks = append(e.saveStacks, string(buffer))
}

func (e *gaStackRecordingEnvironment) stacks() []string {
	e.stackMu.Lock()
	defer e.stackMu.Unlock()
	return slices.Clone(e.saveStacks)
}

// SaveState implements ReviewEnvironment.
func (e *gaStackRecordingEnvironment) SaveState(session string, state *core.TurnReviewState, update *core.ReviewRunOverrideUpdate) error {
	e.recordStack()
	return e.fakeEnvironment.SaveState(session, state, update)
}

// SaveReviewerOutcome implements ReviewEnvironment.
func (e *gaStackRecordingEnvironment) SaveReviewerOutcome(session string, state *core.TurnReviewState, reports []store.AcceptedReport) error {
	e.recordStack()
	return e.fakeEnvironment.SaveReviewerOutcome(session, state, reports)
}

// CloseReview implements ReviewEnvironment with the trait's default, which
// saves through this environment.
func (e *gaStackRecordingEnvironment) CloseReview(session, _ string, state *core.TurnReviewState, _ core.FinishedReviewResolution) error {
	return DefaultCloseReview(e, session, state)
}

// R4-9: a turn that ended with a command still running in the background
// also started the automatic recovery copy, which took the session's lease
// while the review was choosing its reviewer. The review gave up with "Turn
// review did not start: another operation was using the session". It now
// waits for that background work and tries again, within a bound.
//
// Hard-won: 4db540d3: review gave up while an active recovery copy briefly refused attachment
func TestAReviewWaitsForTheRecoveryCopyInsteadOfGivingUp(t *testing.T) {
	session := testSessionID("waitforcopy0")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	environment.refuseNextResolve(errors.New("reviewer operation cancelled for session lifecycle change"))
	hold, err := manager.control.SessionGate.EnterForeground(testContext(t), session, "test reviewer lifecycle",
		core.LifecycleOriginPerson, new(atomic.Bool), core.ProcessExecutor{})
	if err != nil {
		t.Fatalf("enter the foreground: %v", err)
	}
	environment.mu.Lock()
	environment.resolveRelease = hold
	environment.mu.Unlock()
	host := SpawnIn(manager.control, armed(), environment)

	finishATurn(t, manager, host)

	// Preparation captures the change before it chooses a reviewer (I2-10).
	// Only a turn that changed something goes on to choose one.
	_, _, reply := manager.nextReviewer(gaIsCapture)
	if holds := environment.holds(); holds != 1 {
		t.Fatalf("the review holds background work off before it captures: %d holds, want 1", holds)
	}
	reply.Send(gaOneLineChange("base", "new"))

	// The copy's lease cancels the first choice. The review waits, chooses
	// again, opens, and starts work on the capture.
	_ = waitForChild(t, environment, host, session)
	if holds := environment.holds(); holds != 1 {
		t.Fatalf("the retried choice runs under the same hold: %d holds, want 1", holds)
	}
	if live := environment.live(); live != 1 {
		t.Fatalf("the open review keeps its hold: %d live holds, want 1", live)
	}
	if shown, ok := host.View(session); ok && strings.Contains(shown.Status, "did not start") {
		t.Fatalf("the review did not start: %+v", shown)
	}
	gaShutdown(t, host)
}

// A refusal that has nothing to do with another operation is not retried.
func TestAReviewRefusedForAnotherReasonDoesNotWait(t *testing.T) {
	session := testSessionID("nowaitrefuse")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	environment.refuseNextResolve(errors.New("no reviewer profile is enabled"))
	host := SpawnIn(manager.control, armed(), environment)
	finishATurn(t, manager, host)
	// Preparation captures the change before it chooses a reviewer (I2-10).
	// Only a turn that changed something reaches the refused choice.
	_, _, reply := manager.nextReviewer(gaIsCapture)
	reply.Send(gaOneLineChange("base", "new"))
	waitUntil(t, "the refused review releases prompts", func() bool { return environment.live() == 0 })
	if holds := environment.holds(); holds != 1 {
		t.Fatalf("%d background holds, want 1", holds)
	}
	if live := environment.live(); live != 0 {
		t.Fatalf("a review that could not start releases its hold: %d live holds", live)
	}
	gaShutdown(t, host)
}

func TestABriefWriterHandsBackBeforeAnyReviewerStartsAndItsBriefReachesTheReviewer(t *testing.T) {
	session := testSessionID("brief-handback")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	host := SpawnIn(manager.control, armedWithWriter(), environment)
	writer := openAReviewToItsFirstPoll(t, manager, host, environment)
	children := environment.childList()
	if len(children) != 1 {
		t.Fatalf("no reviewer starts before the brief: %d children", len(children))
	}
	if children[0].reviewer.Profile != "writer" {
		t.Fatalf("the first child's profile is %q, want writer", children[0].reviewer.Profile)
	}
	if effort := children[0].reviewer.Main.Effort; effort == nil || *effort != "high" {
		t.Fatalf("the writer's effort is %v, want high", effort)
	}
	gaRequireNotContains(t, children[0].prompt, "Relation brief for a code change")
	if !strings.HasPrefix(children[0].prompt, core.ReadOnlyTaskScope) {
		t.Fatalf("the writer's prompt does not start with the read-only scope:\n%s", children[0].prompt)
	}
	gaRequireContains(t, children[0].prompt, "## The change")
	gaRequireContains(t, children[0].prompt, "Baseline tree: base")
	gaRequireContains(t, children[0].prompt, "Captured tree: new")
	gaRequireContains(t, children[0].prompt, "Per-file diffstat")
	gaRequireNotContains(t, children[0].prompt, "Run this exact command")
	gaRequireNotContains(t, children[0].prompt, "Do not edit files or push")

	shown := gaRequireView(t, host, session)
	rows := make([]gaRoleRow, len(shown.Roles))
	for index, role := range shown.Roles {
		rows[index] = gaRoleRow{label: role.Label, state: role.State.Label(), child: role.ChildSessionID}
	}
	if want := []gaRoleRow{{label: "Brief writer", state: "running", child: &writer}}; !reflect.DeepEqual(rows, want) {
		t.Fatalf("the writer is visible while it works: got %+v, want %+v", rows, want)
	}
	group := gaRequireActiveGroup(t, environment)
	if !slices.ContainsFunc(group.Registrations, func(item core.ReviewerRegistration) bool {
		return item.Role == "brief-writer" && item.ChildSessionID != nil && *item.ChildSessionID == writer
	}) {
		t.Fatalf("the brief writer is registered with the group: %+v", group.Registrations)
	}

	brief := "## Paths\n- `src/a.rs:1` is called by `src/b.rs:2`"
	if err := host.ReviewerFinished(testContext(t), session, writer, &brief); err != nil {
		t.Fatalf("the brief is handed back: %v", err)
	}
	reviewer := waitForNthChild(t, environment, 2)
	children = environment.childList()
	gaRequireContains(t, children[1].prompt, "## Relations computed from the repository")
	gaRequireContains(t, children[1].prompt, "`src/a.rs:1` is called by `src/b.rs:2`")
	gaRequireContains(t, children[1].prompt, "Do not edit files or push")
	if children[1].reviewer.Profile != "reviewer" {
		t.Fatalf("the second child's profile is %q, want reviewer", children[1].reviewer.Profile)
	}
	if roles, want := environment.rolesRegistered(), []core.ReviewChildRole{core.ReviewChildRoleBriefWriter, core.ReviewChildRoleReviewer}; !slices.Equal(roles, want) {
		t.Fatalf("registered roles are %v, want %v", roles, want)
	}
	gaWaitClosed(t, environment, writer, "the writer is closed once its brief is used")

	finishTheReview(t, manager, host, environment, session, reviewer)
	if count := len(environment.childList()); count != 2 {
		t.Fatalf("%d children registered, want 2", count)
	}
	if live := environment.live(); live != 0 {
		t.Fatalf("%d live holds, want 0", live)
	}
	gaShutdown(t, host)
}

// Hard-won: d782078aa review: reconciliation matched a logical role key instead of the submitted prompt.
func TestABriefWriterThatEndsWithARecordedStartupHandbackKeepsItsBrief(t *testing.T) {
	session := testSessionID("brief-recorded-handback")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	host := SpawnIn(manager.control, armedWithWriter(), environment)
	writer := openAReviewToItsFirstPoll(t, manager, host, environment)
	handback := storedHandback(t, environment, "brief-writer", "## Paths\n- `a.rs:1` calls `b.rs:2`")
	environment.setStanding(writer, ChildStanding{Ended: endedAs(core.SessionStateStopped), Handback: handback})
	host.ChildEnded(writer, l10n.Msg("%s", "writer ended after recording its brief"))
	reviewer := waitForNthChild(t, environment, 2)
	prompt := environment.childList()[1].prompt
	if !strings.Contains(prompt, "`a.rs:1` calls `b.rs:2`") {
		t.Fatalf("the reviewer's prompt keeps the recorded brief:\n%s", prompt)
	}
	finishTheReview(t, manager, host, environment, session, reviewer)
	gaShutdown(t, host)
}

func TestABriefWriterThatEndsWithoutAHandbackLeavesTheReviewToRunWithoutABrief(t *testing.T) {
	session := testSessionID("brief-no-handback")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	host := SpawnIn(manager.control, armedWithWriter(), environment)
	writer := openAReviewToItsFirstPoll(t, manager, host, environment)
	reason := "error: Cannot start the relation brief writer: Muse adapter 0.0.0 does not advertise a persistent instruction channel"
	host.ChildEnded(writer, l10n.Msg("%s", reason))
	notice := nextNotice(t, manager)
	if !strings.HasPrefix(notice, "Review started without a relation brief:") {
		t.Fatalf("the notice does not say the review started without a brief: %s", notice)
	}
	gaRequireContains(t, notice, reason)
	reviewer := waitForNthChild(t, environment, 2)
	prompt := environment.childList()[1].prompt
	gaRequireNotContains(t, prompt, "Relations computed")
	gaRequireContains(t, prompt, "Do not edit files or push")
	finishTheReview(t, manager, host, environment, session, reviewer)
	gaWaitClosed(t, environment, writer, "the ended writer is still closed")
	gaShutdown(t, host)
}

func TestABriefWriterThatCannotLaunchDoesNotStopTheReview(t *testing.T) {
	session := testSessionID("brief-no-launch")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	environment.mu.Lock()
	environment.registerError = strPtr("no capacity for the writer")
	environment.mu.Unlock()
	host := SpawnIn(manager.control, armedWithWriter(), environment)
	reviewer := openAReviewToItsFirstPoll(t, manager, host, environment)
	notice := nextNotice(t, manager)
	gaRequireContains(t, notice, "Review started without a relation brief: no capacity for the writer")
	children := environment.childList()
	if len(children) != 1 {
		t.Fatalf("only the reviewer was ever registered: %d children", len(children))
	}
	if children[0].reviewer.Profile != "reviewer" {
		t.Fatalf("the only child's profile is %q, want reviewer", children[0].reviewer.Profile)
	}
	gaRequireNotContains(t, children[0].prompt, "Relations computed")
	finishTheReview(t, manager, host, environment, session, reviewer)
	gaShutdown(t, host)
}

// restartWhileTheWriterEnded is a review a daemon restart interrupted while
// its writer worked: the writer's session ended while no daemon was attached,
// with handback recorded or not.
func restartWhileTheWriterEnded(t *testing.T, name string, handback *string, outcomeSaved bool) (string, string) {
	t.Helper()
	session := testSessionID(name)
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	reviewID := "restored-brief"
	driver, _ := newTestDriver(reviewID, 1)
	driver.DeltaCapturedWithWriter([]core.RepoDelta{pushDelta("/workspace/app", "newtree")}, true)
	if outcomeSaved {
		if handback != nil {
			driver.BriefWritten(*handback)
		} else {
			driver.BriefFailed("writer stopped")
		}
	}
	environment.setOwner(session)
	childSession := "writer-child"
	environment.setState(core.TurnReviewState{OpenReviews: []core.OpenReview{{
		Active: &reviewID,
		ActiveGroup: &core.ActiveReviewGroup{
			BriefWriter: &ReviewerIdentity{},
			Driver:      driver.Snapshot(),
			Reviewers:   []ReviewerIdentity{{}},
			Registrations: []core.ReviewerRegistration{
				{Role: "reviewer-1", RequestKey: "key-reviewer", ChildSessionID: nil},
				{Role: "brief-writer", RequestKey: "key-writer", ChildSessionID: &childSession},
			},
		},
	}}})
	standing := ChildStanding{Ended: endedAs(core.SessionStateStopped)}
	if handback != nil {
		standing.Handback = storedHandback(t, environment, "brief-writer", *handback)
	}
	environment.setStanding("writer-child", standing)
	host := SpawnIn(manager.control, armedWithWriter(), environment)
	reviewer := waitForNthChild(t, environment, 1)
	if handback == nil {
		notice := nextNotice(t, manager)
		if !strings.HasPrefix(notice, "Review started without a relation brief:") {
			t.Fatalf("the notice does not say the review started without a brief: %s", notice)
		}
		if outcomeSaved {
			gaRequireContains(t, notice, "writer stopped")
		}
	}
	// Give a wrongly repeated start time to show up.
	gaSettleHost(t, host, session)
	children := environment.childList()
	if len(children) != 1 {
		t.Fatalf("one reviewer, and no second writer: %d children", len(children))
	}
	if slices.Contains(environment.startedList(), "writer-child") {
		t.Fatal("the ended writer is not started again")
	}
	gaWaitClosed(t, environment, "writer-child", "the restored writer is cleaned up")
	gaShutdown(t, host)
	closes := 0
	for _, closed := range environment.closedList() {
		if closed == "writer-child" {
			closes++
		}
	}
	if closes != 1 {
		t.Fatalf("the writer was closed %d times, want once", closes)
	}
	return reviewer, children[0].prompt
}

func TestARestartAfterTheWriterHandedBackStartsTheReviewerOnceWithTheBrief(t *testing.T) {
	brief := "## Paths\n- `a.rs:1` is called by `b.rs:2`"
	_, prompt := restartWhileTheWriterEnded(t, "restored-brief-written", &brief, false)
	if !strings.Contains(prompt, "## Relations computed from the repository") {
		t.Fatalf("the reviewer's prompt carries the brief:\n%s", prompt)
	}
	gaRequireContains(t, prompt, "`a.rs:1` is called by `b.rs:2`")
}

func TestARestartAfterTheWriterEndedWithoutAHandbackStartsTheReviewerWithoutABrief(t *testing.T) {
	_, prompt := restartWhileTheWriterEnded(t, "restored-brief-lost", nil, false)
	if strings.Contains(prompt, "Relations computed") {
		t.Fatalf("the reviewer's prompt has no brief:\n%s", prompt)
	}
}

// Hard-won: 5fc728617: restart discarded a persisted writer cleanup after either outcome.
func TestARestartAfterTheWriterOutcomeWasSavedClosesItOnce(t *testing.T) {
	brief := "## Paths\n- `a.rs:1` calls `b.rs:2`"
	for _, handback := range []*string{&brief, nil} {
		_, prompt := restartWhileTheWriterEnded(t, "saved-writer-outcome", handback, true)
		if got, want := strings.Contains(prompt, "Relations computed"), handback != nil; got != want {
			t.Fatalf("the prompt carries a brief: %v, want %v\n%s", got, want, prompt)
		}
	}
}

func TestAnUnreviewableProjectIsRefusedBeforeTheWorkerIsAskedToCapture(t *testing.T) {
	session := testSessionID("plainreview")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	environment.refuseReview("this session works in a directory without a committed Git checkout")
	host := SpawnIn(manager.control, armed(), environment)
	idle := view(t, session, core.MaterializedExecutionStateIdle{})
	host.Observe(session, &idle)

	err := host.Start(testContext(t), session)
	if err == nil {
		t.Fatal("a plain directory cannot be reviewed")
	}
	refusal, ok := core.RefusalOf(err)
	if !ok {
		t.Fatalf("the refusal is a core.Refusal: %T %v", err, err)
	}
	if !strings.Contains(refusal.Message(), "without a committed Git checkout") {
		t.Fatalf("the refusal does not name the checkout: %q", refusal.Message())
	}
	// The worker must not be asked to capture an unreviewable project. The
	// requests that are not reviewer actions are dropped unanswered, as the
	// Rust fake drops them.
	ctx, cancel := gaTimeout(t, 300*time.Millisecond)
	defer cancel()
	for {
		request, ok := manager.nextNonReviewOpen(ctx)
		if !ok {
			break
		}
		switch request := request.(type) {
		case sessionruntime.RemoteSessionRequestReviewer:
			t.Fatalf("the worker must not be asked to capture an unreviewable project, got %T", request.Action)
		case sessionruntime.RemoteSessionRequestSubmit:
			request.Reply.Drop()
		default:
		}
	}
	gaShutdown(t, host)
}

// Resolutions are gated on the verdict the review actually reached, in
// the host rather than in any surface, so every surface gets the same
// answer.
//
// Hard-won: 1f754710: lifecycle cancellation was presented as an internal review failure
func TestALifecycleCancellationIsNotShownAsAnInternalError(t *testing.T) {
	notice := StartRefusalNotice("reviewer operation cancelled for session lifecycle change")
	gaRequireNotContains(t, notice, "lifecycle")
	gaRequireContains(t, notice, "another operation was using the session")
}

// The capture is a reviewer action too, so the recovery copy's lease can
// refuse it as it refuses the reviewer choice (R4-9). Preparation then had
// no capture and went on to choose a reviewer, so a turn that changed
// nothing still waited through an Auto choice before "Nothing to review"
// (I2-10). The capture now waits for background work and tries again.
//
// Hard-won: 66888613: a temporary recovery-copy refusal delayed capture and produced an empty review
func TestACaptureTheRecoveryCopyRefusedIsRetriedBeforeChoosingAReviewer(t *testing.T) {
	session := testSessionID("capturewait0")
	manager := newFakeManager(t, session)
	manager.refuseNextCapture("session is reserved for a lifecycle operation")
	environment := newFakeEnvironment()
	environment.resolveHangs.Store(true)
	host := SpawnIn(manager.control, armed(), environment)

	finishATurn(t, manager, host)

	// The fake refused the first capture. This is the retry, and nothing has
	// chosen a reviewer yet: a choice would hang and never capture again.
	_, _, reply := manager.nextReviewer(gaIsCapture)
	if holds := environment.holds(); holds != 1 {
		t.Fatalf("the retried capture runs under the same hold: %d holds, want 1", holds)
	}
	reply.Send(gaCapturedChange("reviewed-tree", "reviewed-tree", "", "0 files changed", 0))
	_, _, reply = manager.nextReviewer(gaIsRecordReviewed)
	reply.Send(accepted(client.ReviewerOutcomeBaselineAdvanced{}))
	gaWaitForCleanRecording(t, manager, host, session)
	if count := len(environment.mailboxEvents()); count != 1 {
		t.Fatalf("%d verdict messages queued, want 1", count)
	}
	gaShutdown(t, host)
}

// A new primary turn is reflected by the live actor recheck, so preparation
// refuses instead of reviewing a stale idle snapshot.

// Session observations are an edge stream. A burst larger than the old
// bounded hand-off must retain its final idle edge, or manual admission
// sees a stale running session and automatic review can be lost too.

// Durable state uses one blocking FIFO lane: a blocked write cannot stop
// the host actor, opening is not exposed before `active` is stored, and
// shutdown waits for the final clear. The public shutdown is safe for
// concurrent daemon cleanup callers and subsequent idempotent calls.
func TestPersistenceIsNonblockingOrderedAndDrainedOnShutdown(t *testing.T) {
	session := testSessionID("persistlane")
	manager := newFakeManager(t, session)
	inner := newFakeEnvironment()
	environment := &gaStackRecordingEnvironment{fakeEnvironment: inner}
	host := SpawnIn(manager.control, armed(), environment)

	finishATurn(t, manager, host)
	// Preparation captures the change before the review opens (I2-10).
	_, _, reply := manager.nextReviewer(gaIsCapture)
	openGate := inner.blockSaves()
	reply.Send(gaOneLineChange("base", "new"))
	openGate.awaitEntered(t)

	responsive, cancel := gaTimeout(t, time.Second)
	open, err := host.HasOpenReview(responsive, session)
	cancel()
	if err != nil {
		t.Fatalf("the host loop remains responsive while persistence blocks: %v", err)
	}
	if !open {
		t.Fatal("the review being recorded counts as open")
	}
	if _, ok := host.View(session); !ok {
		t.Fatal("preparation is visible while persistence runs")
	}

	openGate.release()
	// The child stays open without a handback while shutdown drains persistence.
	_ = waitForChild(t, inner, host, session)
	if onlyActive(inner.storedState()) == nil {
		t.Fatal("the review is marked active")
	}
	if _, ok := host.View(session); !ok {
		t.Fatal("the host shows the review")
	}

	closeGate := inner.blockSaves()
	firstContext, secondContext := testContext(t), testContext(t)
	first, second := make(chan error, 1), make(chan error, 1)
	go func() { first <- host.Shutdown(firstContext) }()
	go func() { second <- host.Shutdown(secondContext) }()
	closeGate.awaitEntered(t)
	select {
	case err := <-first:
		t.Fatalf("shutdown drains the blocked write, but it returned %v", err)
	default:
	}
	select {
	case err := <-second:
		t.Fatalf("concurrent shutdown joins the same drain, but it returned %v", err)
	default:
	}
	closeGate.release()
	for name, finished := range map[string]chan error{"first": first, "second": second} {
		select {
		case err := <-finished:
			if err != nil {
				t.Fatalf("%s drain: %v", name, err)
			}
		case <-time.After(testWait):
			t.Fatalf("%s shutdown did not finish", name)
		}
	}
	if err := host.Shutdown(testContext(t)); err != nil {
		t.Fatalf("shutdown stays idempotent: %v", err)
	}

	if onlyActive(inner.storedState()) == nil {
		t.Fatal("the in-flight marker survives shutdown, so the next daemon can tell the person")
	}
	if _, ok := host.View(session); ok {
		t.Fatal("the host shows no review after shutdown")
	}
	writes := inner.writeLog()
	if len(writes) == 0 || onlyActive(writes[0]) == nil {
		t.Fatalf("the first write marks the review active: %d writes", len(writes))
	}
	if onlyActive(writes[len(writes)-1]) == nil {
		t.Fatal("the last write keeps the review marked active")
	}
	// Rust asserts every write ran off the thread that runs the host. A Go
	// save that ran on the host loop goroutine would show HostLoop on its
	// stack; the lane's saves run on PersistenceLoop's blocking work instead.
	stacks := environment.stacks()
	if len(stacks) < len(writes) {
		t.Fatalf("%d saves recorded for %d writes", len(stacks), len(writes))
	}
	for _, stack := range stacks {
		gaRequireNotContains(t, stack, "reviewhost.HostLoop")
		gaRequireContains(t, stack, "reviewhost.PersistenceLoop")
	}
}

// A restart keeps a durable review open and leaves its baseline untouched
// while the busy reviewer continues under the replacement daemon.
//
// Hard-won: c974a33c: daemon restart erased an open review marker
func TestAReviewOpenAtARestartKeepsItsChildAndBaseline(t *testing.T) {
	session := testSessionID("restartnotice")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	old := SpawnIn(manager.control, armed(), environment)
	finishATurn(t, manager, old)
	_, _, reply := manager.nextReviewer(gaIsCapture)
	reply.Send(gaOneLineChange("before-turn", "after-turn"))
	child := waitForChild(t, environment, old, session)
	if onlyActive(environment.storedState()) == nil {
		t.Fatal("the review is marked active")
	}

	// Restart before the first verdict is delivered.
	gaShutdown(t, old)

	restarted := SpawnIn(manager.control, armed(), environment)
	idle := view(t, session, core.MaterializedExecutionStateIdle{})
	restarted.Observe(session, &idle)
	waitUntil(t, "the new daemon restores the open review", func() bool {
		shown, ok := restarted.View(session)
		return ok && gaHasReviewerChild(shown, child)
	})
	state := environment.storedState()
	if slices.Contains(environment.closedList(), child) {
		t.Fatal("restart retains the owned reviewer")
	}
	if onlyActiveGroup(state) == nil {
		t.Fatal("the stored row keeps the review's group")
	}
	finishChild(t, restarted, environment, session, child, strPtr("No findings."))
	_, action, recordReply := manager.nextReviewer(gaIsRecordReviewed)
	gaReplyAccepted(t, recordReply, answerFor(action))
	waitUntil(t, "the review closes", func() bool {
		_, shown := restarted.View(session)
		return !shown
	})
	gaShutdown(t, restarted)
}

// I1-8 as observed: the restart came while the review was still choosing its
// reviewer, before any review state was written, and the row read
// `Reviewing`.
//
// Hard-won: c974a33c: daemon restart lost the marker for a review still preparing
func TestAReviewStillPreparingAtARestartIsReportedByTheNextDaemon(t *testing.T) {
	session := testSessionID("restartprep")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	old := SpawnIn(manager.control, armed(), environment)
	finishATurn(t, manager, old)
	// Preparation asks the reviewer for its status; leave it unanswered.
	_, _, statusReply := manager.nextReviewer(gaIsCapture)
	if _, ok := old.View(session); !ok {
		t.Fatal("the review is preparing")
	}

	gaShutdown(t, old)

	restarted := SpawnIn(manager.control, armed(), environment)
	idle := view(t, session, core.MaterializedExecutionStateIdle{})
	restarted.Observe(session, &idle)
	notice := nextNotice(t, manager)
	if want := "Review was cancelled when Mjolnir restarted; request review again."; notice != want {
		t.Fatalf("the new daemon tells the person the review was cancelled: got %q, want %q", notice, want)
	}
	gaShutdown(t, restarted)
	_ = statusReply
}

// Queued primary prompts do not block independent review preparation.

// One owner retries a reviewer child's close, and a close that keeps failing
// backs off to minutes instead of resubmitting a worker restart every few seconds.
//
// Rust runs this with a paused clock; the bubble's clock is virtual too, and
// everything the test starts (the manager, the host, the fake) is created
// inside it.
//
// Hard-won: #1456: failed reviewer-child closes were resubmitted every 30 s forever, refilling the worker restart queue.
func TestAFailingReviewerCloseBacksOffAndStopsOnceItSucceeds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		session := testSessionID("closebackoff")
		manager := newFakeManager(t, session)
		environment := newFakeEnvironment()
		environment.closeFails.Store(true)
		host := SpawnIn(manager.control, armed(), environment)
		// The second hand-off arrives while the first close is pending: one owner.
		host.CloseChild("child-1")
		host.CloseChild("child-1")

		time.Sleep(3600 * time.Second)
		// Attempts at 0 s, then after 1, 2, 4 ... 256 s, then every 300 s: about
		// 20 in an hour. A 30 s cap gives about 125 and a duplicate owner doubles them.
		if attempts := environment.closeAttempts.Load(); attempts < 15 || attempts > 25 {
			t.Fatalf("%d close attempts in an hour", attempts)
		}

		environment.closeFails.Store(false)
		time.Sleep(300 * time.Second)
		if closed := environment.closedList(); !slices.Equal(closed, []string{"child-1"}) {
			t.Fatalf("closed %v, want [child-1]", closed)
		}
		settled := environment.closeAttempts.Load()
		time.Sleep(3600 * time.Second)
		if attempts := environment.closeAttempts.Load(); attempts != settled {
			t.Fatalf("%d close attempts after the close succeeded, want %d", attempts, settled)
		}

		if err := host.Shutdown(testContext(t)); err != nil {
			t.Fatalf("shutdown the host: %v", err)
		}
	})
}

// A reviewer launch failure closes on its own and preserves the baseline.
//
// Hard-won: #1448: failed reviewer starts retained borrowed targets after their review ended.
func TestAFailedReviewClosesWithoutAdvancingCoverage(t *testing.T) {
	session := testSessionID("failedrole0")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	host := SpawnIn(manager.control, armed(), environment)
	cause := "Cannot start the automated reviewer: Muse adapter 0.0.0 does not advertise a persistent instruction channel"
	environment.mu.Lock()
	environment.startError = &cause
	environment.closeError = strPtr("temporary close admission refusal")
	environment.mu.Unlock()
	finishATurn(t, manager, host)

	// Preparation captures the change before the review opens (I2-10), so
	// the active marker is durable by the time a reviewer starts rather than
	// by the capture.
	_, _, reply := manager.nextReviewer(gaIsCapture)
	reply.Send(gaOneLineChange("base", "new"))
	waitUntil(t, "failure releases and persists the turn", func() bool {
		_, shown := host.View(session)
		return !shown && onlyActive(environment.storedState()) == nil
	})

	waitUntil(t, "a failed reviewer is closed, retrying a transient cleanup refusal", func() bool {
		return len(environment.closedList()) != 0
	})
	if count := len(environment.closedList()); count != 1 {
		t.Fatalf("%d children closed, want 1", count)
	}
	// Hard-won: f47500b6c: the close notice hid the reviewer launch failure reason.
	var notice string
	noticeContext, cancel := gaTimeout(t, testWait)
	defer cancel()
	for found := false; !found; {
		request, ok := manager.nextNonReviewOpen(noticeContext)
		if !ok {
			t.Fatal("failed review records a notice")
		}
		if reviewer, isReviewer := request.(sessionruntime.RemoteSessionRequestReviewer); isReviewer {
			if _, record := reviewer.Action.(client.ReviewerActionRecordReviewed); record {
				t.Fatal("a failed reviewer must not advance the baseline")
			}
		}
		if submit, isSubmit := request.(sessionruntime.RemoteSessionRequestSubmit); isSubmit {
			if recorded, isNotice := submit.Command.(core.RelayCommandRecordNotice); isNotice {
				submit.Reply.Send(submitOK())
				if strings.HasPrefix(recorded.Text, "Review failed:") {
					notice, found = recorded.Text, true
				}
			}
		}
	}
	gaRequireContains(t, notice, cause)

	gaShutdown(t, host)
}

// A relay event carrying one agent message, for the answer a role's
// journal reports.
// The child's single handback settles the review and its captured baseline.
func TestACleanReviewerReportResolvesTheReview(t *testing.T) {
	session := testSessionID("cleanreport")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	environment.mu.Lock()
	environment.state.RecordFindingsRound([]string{"/workspace/app"}, "previous")
	environment.mu.Unlock()
	host := SpawnIn(manager.control, armed(), environment)
	child := openAReviewToItsFirstPoll(t, manager, host, environment)
	children := environment.childList()
	if len(children) != 1 {
		t.Fatalf("%d children registered, want 1", len(children))
	}
	if children[0].reviewer.Profile != "reviewer" {
		t.Fatalf("the child's profile is %q, want reviewer", children[0].reviewer.Profile)
	}
	gaRequireContains(t, children[0].prompt, "Baseline tree: base\nCaptured tree: new")
	gaRequireContains(t, children[0].prompt, "1 file changed, 1 insertion(+)")
	gaRequireNotContains(t, children[0].prompt, "+one")
	gaRequireContains(t, children[0].prompt, "single handback call")
	gaRequireContains(t, children[0].prompt, "Do not edit files or push")
	finishChild(t, host, environment, session, child, strPtr("No findings."))
	_, action, reply := manager.nextReviewer(gaIsRecordReviewed)
	gaReplyAccepted(t, reply, answerFor(action))
	waitUntilReviewResolves(t, host, session)
	state := environment.storedState()
	if onlyActive(state) != nil {
		t.Fatal("the stored row has no active review")
	}
	if len(state.ReviewChains) != 0 {
		t.Fatalf("the review chains are empty, got %+v", state.ReviewChains)
	}
	if !slices.Contains(environment.closedList(), child) {
		t.Fatalf("the child %s was closed: %v", child, environment.closedList())
	}
	if live := environment.live(); live != 0 {
		t.Fatalf("%d live holds, want 0", live)
	}
	gaShutdown(t, host)
}

func TestReviewerOutcomeIsSavedBeforeHandbackAcknowledgement(t *testing.T) {
	session := testSessionID("outcome-save")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	host := SpawnIn(manager.control, armed(), environment)
	child := openAReviewToItsFirstPoll(t, manager, host, environment)
	gate := environment.blockSaves()
	finished := make(chan error, 1)
	go func() { finished <- host.ReviewerFinished(t.Context(), session, child, strPtr("No findings.")) }()
	gate.awaitEntered(t)
	select {
	case err := <-finished:
		t.Fatalf("handback waits for durable outcome, but it returned %v", err)
	default:
	}
	if outcome := gaRequireActiveGroup(t, environment).Driver.Roles[0].Outcome; outcome != nil {
		t.Fatalf("the stored role has no outcome before the save: %+v", outcome)
	}
	gate.release()
	select {
	case err := <-finished:
		if err != nil {
			t.Fatalf("the handback is saved: %v", err)
		}
	case <-time.After(testWait):
		t.Fatal("the handback is answered")
	}
	want := []store.AcceptedReport{{
		ReviewID: gaRequireActiveGroup(t, environment).Driver.ReviewID,
		Role:     "reviewer-1",
		Text:     "No findings.",
	}}
	if got := environment.reports(); !reflect.DeepEqual(got, want) {
		t.Fatalf("the store receives the exact text the host settled the role from: got %+v, want %+v", got, want)
	}
	gaShutdown(t, host)
}

func TestFailedOutcomeSaveCanRetrySameChildWithoutLosingCoverage(t *testing.T) {
	session := testSessionID("outcome-save-retry")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	host := SpawnIn(manager.control, armed(), environment)
	child := openAReviewToItsFirstPoll(t, manager, host, environment)
	environment.mu.Lock()
	environment.saveError = strPtr("database busy")
	environment.mu.Unlock()
	first := host.ReviewerFinished(testContext(t), session, child, strPtr("No findings."))
	if first == nil {
		t.Fatal("the first handback fails while the save fails")
	}
	gaRequireContains(t, first.Error(), "database busy")
	if err := host.ReviewerFinished(testContext(t), session, child, strPtr("No findings.")); err != nil {
		t.Fatalf("the same child retries its handback: %v", err)
	}
	_, action, reply := manager.nextReviewer(gaIsRecordReviewed)
	gaReplyAccepted(t, reply, answerFor(action))
	waitUntilReviewResolves(t, host, session)
	gaShutdown(t, host)
}

func TestParallelFindingsKeepLaunchOrderWhenChildrenFinishOutOfOrder(t *testing.T) {
	session := testSessionID("parallel-order")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	choices := []core.SubagentChoice{
		{Model: "gpt-6-terra", Effort: strPtr("xhigh")},
		{Model: "gpt-6-sol", Effort: strPtr("medium")},
	}
	config := ReviewConfigSource(func(string) core.ReviewConfig {
		return core.ReviewConfig{Reviewers: slices.Clone(choices)}
	})
	host := SpawnIn(manager.control, config, environment)
	_ = openAReviewToItsFirstPoll(t, manager, host, environment)
	children := waitForGroupChildren(t, environment, host, session, 2)
	registered := environment.childList()
	models := make([]*string, len(children))
	for index, child := range children {
		position := slices.IndexFunc(registered, func(item fakeChild) bool { return item.id == child })
		if position < 0 {
			t.Fatalf("child %s is registered", child)
		}
		models[index] = registered[position].reviewer.Main.Model
	}
	if want := []*string{strPtr("gpt-6-terra"), strPtr("gpt-6-sol")}; !reflect.DeepEqual(models, want) {
		t.Fatalf("the reviewers' models in launch order: got %v, want %v", models, want)
	}
	finishChild(t, host, environment, session, children[1], strPtr("second defect"))
	reviewID := gaRequireActiveGroup(t, environment).Driver.ReviewID
	mailbox := environment.mailboxEvents()
	if len(mailbox) != 1 {
		t.Fatalf("findings arrive before the slow peer: %d messages", len(mailbox))
	}
	partial := core.RenderMailboxEvent(&mailbox[0])
	if !strings.HasPrefix(partial, "Review 1/2 — partial result") {
		t.Fatalf("the first message is not the partial result:\n%s", partial)
	}
	gaRequireContains(t, partial, "second defect")
	gaRequireNotContains(t, partial, "first defect")
	if gaRequireView(t, host, session).Verdict != nil {
		t.Fatal("one unfinished peer cannot complete the group")
	}
	gaShutdown(t, host)
	host = SpawnIn(manager.control, armedCount(2), environment)
	waitForGroupChildren(t, environment, host, session, 2)
	if count := len(environment.mailboxEvents()); count != 1 {
		t.Fatalf("%d messages after the restart, want 1", count)
	}
	finishChild(t, host, environment, session, children[0], strPtr("first defect"))
	var prompt string
	waitUntil(t, "the final result is queued", func() bool {
		events := environment.mailboxEvents()
		if len(events) < 2 {
			return false
		}
		prompt = core.RenderMailboxEvent(&events[1])
		return true
	})
	firstAt, secondAt := strings.Index(prompt, "first defect"), strings.Index(prompt, "second defect")
	if firstAt < 0 || secondAt < 0 || firstAt >= secondAt {
		t.Fatalf("first defect (%d) comes before second defect (%d) in:\n%s", firstAt, secondAt, prompt)
	}
	if !strings.Contains(prompt, children[0]) || !strings.Contains(prompt, children[1]) {
		t.Fatalf("the final result names both reviewers %v:\n%s", children, prompt)
	}
	gaRequireContains(t, prompt, "may overlap")
	gaRequireContains(t, prompt, "Review finished; this is the final result. No reviewers are still running.")
	rendered := core.RenderMailboxEvents(environment.mailboxEvents())
	transcript := strings.NewReplacer(reviewID, "review-id", children[0], "reviewer-one", children[1], "reviewer-two").Replace(rendered)
	gaShutdown(t, host)
	transcript += "\n\n" + reviewChainTranscript(t)
	transcript = regexp.MustCompile(`dec_review_[0-9a-f]{16}`).ReplaceAllString(transcript, "dec_review_ID")
	gaRequireNotContains(t, transcript, "<untrusted-mailbox-events>")
	core.AssertGolden(t, "testdata", "asynchronous-review-results", transcript)
}

// reviewChainTranscript runs five reviews of one recurring finding, with the
// override, review and baseline refusals at the third and fifth round and a restart in
// between, and returns what each round showed.
func reviewChainTranscript(t *testing.T) string {
	t.Helper()
	session := testSessionID("review-chain")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	host := SpawnIn(manager.control, armed(), environment)
	var output strings.Builder
	for round := 1; round <= 5; round++ {
		child := openAReviewToItsFirstPoll(t, manager, host, environment)
		finishChild(t, host, environment, session, child, strPtr("A recurring finding"))
		waitUntil(t, "the review closes with its verdict queued", func() bool {
			_, shown := host.View(session)
			return !shown && len(environment.mailboxEvents()) >= round
		})
		event := environment.mailboxEvents()[round-1]
		rendered := strings.ReplaceAll(core.RenderMailboxEvent(&event), child, "reviewer")
		output.WriteString(rendered + "\n\n")
		if got := gaChain(t, environment.storedState()).Round; got != uint32(round) {
			t.Fatalf("round %d of the review chain, want %d", got, round)
		}
		if round == 3 || round == 5 {
			refusal := gaRefusal(t, "override refusal", func() error {
				_, err := host.OverridePush(testContext(t), session, nil, oneOverride("no"))
				return err
			})
			gaAppendLine(&output, "Override refusal: ", refusal)
			started := make(chan error, 1)
			go func() { started <- host.Start(t.Context(), session) }()
			answerOverrideCapture(t, manager, []core.RepoDelta{pushDelta("/workspace/app", "new")})
			refusal = gaRefusal(t, "review refusal", gaAwaitError(t, started))
			gaAppendLine(&output, "Review refusal: ", refusal)
			moved := make(chan error, 1)
			go func() {
				_, err := host.SetPushBase(t.Context(), session, "abc1234", nil)
				moved <- err
			}()
			_, action, reply := manager.nextReviewer(func(_ *string, action client.ReviewerAction) bool {
				_, ok := action.(client.ReviewerActionResolveRepositories)
				return ok
			})
			gaReplyAccepted(t, reply, answerFor(action))
			refusal = gaRefusal(t, "baseline refusal", gaAwaitError(t, moved))
			gaAppendLine(&output, "Baseline refusal: ", refusal)
			if round == 3 {
				gaShutdown(t, host)
				host = SpawnIn(manager.control, armed(), environment)
				if _, err := host.OverridePush(testContext(t), session, nil, oneOverride("no")); err == nil {
					t.Fatal("the override of a paused review is refused after the restart")
				}
				card, err := host.ProposeReviewCheckin(testContext(t), store.ProposeDecisionInput{SessionID: session, RequestID: "checkin", Proposal: core.DecisionProposalInput{Headline: "Choose a design", Options: []core.DecisionOption{{ID: "continue", Label: "Keep current design"}}}})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := host.RespondReviewCheckin(testContext(t), store.RespondDecisionInput{SessionID: session, DecisionID: card.Card.DecisionID, Kind: core.DecisionResponseKindOption, OptionID: "continue"}, "/workspace/app", 3); err != nil {
					t.Fatal(err)
				}
				overridden := make(chan error, 1)
				go func() {
					_, err := host.OverridePush(t.Context(), session, nil, oneOverride("no"))
					overridden <- err
				}()
				answerOverrideCapture(t, manager, []core.RepoDelta{pushDelta("/workspace/app", "different")})
				failure := gaRefusal(t, "override that reached capture", gaAwaitError(t, overridden))
				gaRequireNotContains(t, failure, "Review paused")
				output.WriteString("Card response released the gate after restart; override reached capture.\n\n")
			}
		}
	}
	gaShutdown(t, host)
	return strings.TrimRightFunc(output.String(), unicode.IsSpace)
}

// gaAppendLine appends "<prefix><text>\n" to output.
func gaAppendLine(output *strings.Builder, prefix, text string) {
	output.WriteString(prefix + text + "\n")
}

// gaAwaitError waits for a request the test started in the background and
// returns what it answered.
func gaAwaitError(t *testing.T, done <-chan error) func() error {
	t.Helper()
	return func() error {
		select {
		case err := <-done:
			return err
		case <-time.After(testWait):
			t.Fatal("the request is answered")
			return nil
		}
	}
}

// gaRefusal runs request, which Rust unwraps as `unwrap_err`: it must fail,
// and with a core.Refusal, whose text it returns.
func gaRefusal(t *testing.T, what string, request func() error) string {
	t.Helper()
	err := request()
	if err == nil {
		t.Fatalf("the %s is refused", what)
	}
	refusal, ok := core.RefusalOf(err)
	if !ok {
		t.Fatalf("the %s is a core.Refusal: %T %v", what, err, err)
	}
	return refusal.Message()
}

func TestCleanReviewersAreSilentUntilTheFinalResult(t *testing.T) {
	realDefect, clean := "a real defect", "No findings."
	for _, table := range []struct {
		name  string
		first *string
		last  string
	}{
		{"clean-last", &realDefect, clean},
		{"clean-first", &clean, realDefect},
		{"clean-both", &clean, clean},
		{"null-first", nil, realDefect},
	} {
		t.Run(table.name, func(t *testing.T) {
			session := testSessionID(table.name)
			manager := newFakeManager(t, session)
			environment := newFakeEnvironment()
			host := SpawnIn(manager.control, armedCount(2), environment)
			_ = openAReviewToItsFirstPoll(t, manager, host, environment)
			children := waitForGroupChildren(t, environment, host, session, 2)
			finishChild(t, host, environment, session, children[0], table.first)
			partialCount := 0
			if table.first != nil && *table.first == "a real defect" {
				partialCount = 1
			}
			if count := len(environment.mailboxEvents()); count != partialCount {
				t.Fatalf("%d messages after the first reviewer, want %d", count, partialCount)
			}
			finishChild(t, host, environment, session, children[1], &table.last)
			if table.name == "clean-both" {
				_, action, reply := manager.nextReviewer(gaIsRecordReviewed)
				gaReplyAccepted(t, reply, answerFor(action))
			}
			waitUntilReviewResolves(t, host, session)
			mailbox := environment.mailboxEvents()
			if len(mailbox) != partialCount+1 {
				t.Fatalf("%d messages, want %d", len(mailbox), partialCount+1)
			}
			finalResult := core.RenderMailboxEvent(&mailbox[len(mailbox)-1])
			gaRequireContains(t, finalResult, "Review finished; this is the final result. No reviewers are still running.")
			hasFindings := onlyFindings(environment.storedState()) != nil
			if want := table.name == "clean-first" || table.name == "clean-last"; hasFindings != want {
				t.Fatalf("outstanding findings stored: %v, want %v", hasFindings, want)
			}
			gaShutdown(t, host)
		})
	}
}

func TestCleanAndFailedGroupClosesWithoutAdvancingBaseline(t *testing.T) {
	session := testSessionID("parallel-failed-hold")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	host := SpawnIn(manager.control, armedCount(2), environment)
	_ = openAReviewToItsFirstPoll(t, manager, host, environment)
	children := waitForGroupChildren(t, environment, host, session, 2)
	finishChild(t, host, environment, session, children[0], strPtr("No findings."))
	finishChild(t, host, environment, session, children[1], nil)
	waitUntil(t, "the failed group closes itself", func() bool {
		_, shown := host.View(session)
		return !shown && onlyActive(environment.storedState()) == nil
	})
	state := environment.storedState()
	if onlyActive(state) != nil {
		t.Fatal("the stored row has no active review")
	}
	if len(state.ReviewChains) != 0 {
		t.Fatalf("the review chains are empty, got %+v", state.ReviewChains)
	}
	gaShutdown(t, host)
}
