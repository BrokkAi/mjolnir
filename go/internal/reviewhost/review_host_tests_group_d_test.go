// Port of the tests of mj-review-host/src/review_host/tests.rs from
// a_push_review_restart_keeps_its_busy_child_and_delivers_its_verdict to the
// end of the file: push-review restarts and refusals, the approval recording
// and daemon handoff, several reviews in one session, and the publication of
// `review_open` to the worker. The fixtures are in review_host_support_test.go.
//
// Paused clocks. Rust's `#[tokio::test(start_paused = true)]` runs in virtual
// time; these tests run their body in a testing/synctest bubble, whose clock
// moves only when every goroutine of the bubble is durably blocked. Each such
// test runs alone in a child process of the test binary (the way the Rust
// tests that close the process gate do). The host reaches process-wide
// objects, and a bubble that touches one first leaves it associated with that
// bubble: the upgrade gate swaps in new wake channels whenever it publishes
// (a later publication from outside the bubble is the fatal error "close of
// synctest channel from outside bubble"), and core.SpawnBlocking adds to a
// process-wide sync.WaitGroup (an Add from outside the bubble while work is in
// flight is a fatal error too). The child keeps those out of every other test
// of the package.

package reviewhost

import (
	"context"
	"errors"
	"maps"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// ---- helpers of this file -----------------------------------------------

// groupDPausedChild marks the child process a paused-clock test runs in.
const groupDPausedChild = "MJ_REVIEW_HOST_TESTS_PAUSED_CHILD"

// groupDRunIsolated runs the named test alone in a child process of the test
// binary, with env set, and fails this test with the child's output when it
// does not pass.
func groupDRunIsolated(t *testing.T, test string, env map[string]string) {
	t.Helper()
	isolated := targets.NewIsolatedTest(targets.TestName("review_host::tests", test))
	for name, value := range env {
		isolated.Env(name, value)
	}
	// IsolatedTest.Run panics on a failing child; Output lets the failure
	// belong to this test alone.
	output := isolated.IsolatedStore(t.TempDir()).Output()
	if output.Status == nil || !output.Status.Success() {
		t.Fatalf("isolated %s failed\nstdout:\n%s\nstderr:\n%s", test, output.Stdout, output.Stderr)
	}
}

// groupDPaused runs body as Rust's `start_paused = true` test: in a
// testing/synctest bubble, in a child process (see the file comment).
func groupDPaused(t *testing.T, test string, body func(t *testing.T)) {
	t.Helper()
	if _, isChild := os.LookupEnv(groupDPausedChild); !isChild {
		groupDRunIsolated(t, test, map[string]string{groupDPausedChild: "1"})
		return
	}
	synctest.Test(t, body)
}

// groupDNewFakeManager is newFakeManager for the tests that ask the process
// gate whether anything holds daemon handoff admission. Rust's `new` ends
// with its `updates` receiver dropped, so a session update published later
// finds the feed closed and holds no admission; newFakeManager keeps the feed
// open, and every later publication leaves a "session update" admission in
// the process gate for nobody to drain. This is that function with the drop
// written out.
func groupDNewFakeManager(t *testing.T, session string) *fakeManager {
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
	if err := manager.publisher.Publish(ctx, session, view(t, session, core.MaterializedExecutionStateIdle{})); err != nil {
		t.Fatalf("publish the first view: %v", err)
	}
	if _, err := manager.control.WaitForSession(ctx, session, testWait); err != nil {
		t.Fatalf("the fake manager manages the session: %v", err)
	}
	// Consume the initial publication like the daemon, then drop the feed.
	for {
		if _, ok := channels.Updates.TryRecv(); !ok {
			break
		}
	}
	channels.Updates.Wake.Close()
	return manager
}

// groupDShutdown is `host.shutdown().await.unwrap()`.
func groupDShutdown(t *testing.T, host TurnReviewHost) {
	t.Helper()
	if err := host.Shutdown(testContext(t)); err != nil {
		t.Fatalf("the host shuts down: %v", err)
	}
}

// groupDRefusal is the text of a StartRefusal (Rust's `.0`); any other error,
// or none, fails the test.
func groupDRefusal(t *testing.T, err error) string {
	t.Helper()
	if err == nil {
		t.Fatal("the request is refused, but it succeeded")
	}
	var refusal StartRefusal
	if !errors.As(err, &refusal) {
		t.Fatalf("the refusal is a StartRefusal, got %T: %v", err, err)
	}
	return string(refusal)
}

// groupDAcceptedValue is `assert_eq!(answer["accepted"], true)`.
func groupDAcceptedValue(t *testing.T, value any) {
	t.Helper()
	object, isObject := value.(jsonvalue.Object)
	if !isObject {
		t.Fatalf("the answer is a JSON object, got %T", value)
	}
	accepted, present := object.Get("accepted")
	if !present || accepted != true {
		t.Fatalf(`answer["accepted"] = %v (present: %v), want true`, accepted, present)
	}
}

// groupDAnswer is `reply.send(result).unwrap()` for a reviewer request: the
// host is still waiting for the answer.
func groupDAnswer(t *testing.T, reply reviewerReply, result sessionruntime.Result[client.ReviewerOutcome]) {
	t.Helper()
	if !reply.Send(result) {
		t.Fatal("the host is still waiting for the reviewer answer")
	}
}

// groupDSubmitAnswer is `reply.send(result).unwrap()` for a submit.
func groupDSubmitAnswer(t *testing.T, reply submitReply, result sessionruntime.ClientSubmitReply) {
	t.Helper()
	if !reply.Send(result) {
		t.Fatal("the host is still waiting for the submit answer")
	}
}

// groupDIsRecordReviewed matches the worker request that records an approval.
func groupDIsRecordReviewed(_ *string, action client.ReviewerAction) bool {
	_, recorded := action.(client.ReviewerActionRecordReviewed)
	return recorded
}

// groupDIsCapture matches a capture request.
func groupDIsCapture(_ *string, action client.ReviewerAction) bool {
	_, capture := action.(client.ReviewerActionCaptureDelta)
	return capture
}

// groupDViewGone reports whether the session shows no review.
func groupDViewGone(host TurnReviewHost, session string) bool {
	_, shown := host.View(session)
	return !shown
}

// groupDQuiet waits briefly, in real time, and reports whether done stayed
// pending: Rust's `timeout(wait, &mut task).await.is_err()`.
func groupDQuiet(done <-chan struct{}, wait time.Duration) bool {
	select {
	case <-done:
		return false
	case <-time.After(wait):
		return true
	}
}

// groupDRequestDone runs a request to completion in the background.
type groupDRequestDone struct {
	done  chan struct{}
	value any
	err   error
}

// groupDStartPush asks for a review of the working directory in the
// background (Rust's `mj_core::runtime::spawn(async move { host.begin_push(..)
// })`).
func groupDStartPush(t *testing.T, host TurnReviewHost, session string) *groupDRequestDone {
	t.Helper()
	request := &groupDRequestDone{done: make(chan struct{})}
	go func() {
		defer close(request.done)
		request.value, request.err = host.BeginPush(t.Context(), session, ReviewScopeWorkingDirectory{})
	}()
	return request
}

// groupDGit runs git in directory and returns its trimmed stdout.
func groupDGit(t *testing.T, directory string, args ...string) string {
	t.Helper()
	command := exec.Command("git", args...)
	command.Dir = directory
	output, err := core.RunCapturingStdout(command)
	if err != nil {
		t.Fatalf("run git %v: %v", args, err)
	}
	if !output.Status.Success() {
		t.Fatalf("git %v failed: %s\n%s", args, output.Status, output.Stderr)
	}
	return strings.TrimSpace(string(output.Stdout))
}

// waitForCleanRecording waits until the clean review closes, failing on any
// request to the worker meanwhile, and then on any redundant publication
// queued while it was closing.
func waitForCleanRecording(t *testing.T, manager *fakeManager, host TurnReviewHost, session string) {
	t.Helper()
	deadline := time.Now().Add(testWait)
	for {
		if _, shown := host.View(session); !shown {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the clean review closes without a separate completion notice: timed out")
		}
		// Rust selects between the next request and a yield.
		ctx, cancel := context.WithTimeout(t.Context(), time.Millisecond)
		request, arrived := manager.nextNonReviewOpen(ctx)
		cancel()
		if arrived {
			t.Fatalf("unexpected request for %s", sessionruntime.RemoteSessionRequestSessionID(request))
		}
	}
	// Drain publications queued while the review was closing, including any
	// redundant notice spawned just before the view disappeared.
	if request := manager.tryNext(20 * time.Millisecond); request != nil {
		t.Fatalf("the clean review closes without a separate completion notice, but the worker was sent a request for %s",
			sessionruntime.RemoteSessionRequestSessionID(request))
	}
}

// recordingNoticesUntilClosed answers the notices the requester's session
// records until the terminal one, then waits until the review has closed.
func recordingNoticesUntilClosed(t *testing.T, manager *fakeManager, host TurnReviewHost, session string) []string {
	t.Helper()
	var notices []string
	for {
		submit, isSubmit := manager.next().(sessionruntime.RemoteSessionRequestSubmit)
		if !isSubmit {
			t.Fatalf("unexpected request for %s", session)
		}
		notice, isNotice := submit.Command.(core.RelayCommandRecordNotice)
		if !isNotice {
			t.Fatalf("unexpected request for %s", submit.SessionID)
		}
		terminal := strings.HasPrefix(notice.Text, "Review complete:") ||
			strings.HasPrefix(notice.Text, "Review failed:") ||
			strings.HasPrefix(notice.Text, "Review cancelled")
		notices = append(notices, notice.Text)
		// Rust: `let _ = reply.send(Ok(1))`.
		submit.Reply.Send(submitOK())
		if terminal {
			break
		}
	}
	waitUntil(t, "the review closes", func() bool { return groupDViewGone(host, session) })
	return notices
}

// ---- push review restarts, refusals and recording ------------------------

func TestAPushReviewRestartKeepsItsBusyChildAndDeliversItsVerdict(t *testing.T) {
	session := testSessionID("pushrestart")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	host := SpawnIn(manager.control, pushConfig(), environment)
	child := openPush(t, manager, host, environment)
	groupDShutdown(t, host)
	restarted := SpawnIn(manager.control, pushConfig(), environment)
	waitUntil(t, "the restarted host shows the review", func() bool {
		_, shown := restarted.View(session)
		return shown
	})
	if slices.Contains(environment.closedList(), child) {
		t.Fatalf("the restart closed the busy child %s", child)
	}
	finishChild(t, restarted, environment, session, child, strPtr("fix the parser"))
	waitUntil(t, "the review ends", func() bool { return groupDViewGone(restarted, session) })
	if mailbox := environment.mailboxEvents(); len(mailbox) != 1 {
		t.Fatalf("mailbox has %d events, want 1: %+v", len(mailbox), mailbox)
	}
	if onlyActiveGroup(environment.storedState()) != nil {
		t.Fatal("the finished review leaves no active group")
	}
	groupDShutdown(t, restarted)
}

func TestPushReviewRefusalsLeaveNoPromptHoldOrReviewerChild(t *testing.T) {
	session := testSessionID("pushpreparation")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	host := SpawnIn(manager.control, pushConfig(), environment)
	moving, err := sessionruntime.ReserveMoveMutation(session)
	if err != nil {
		t.Fatalf("reserve the move: %v", err)
	}
	_, err = host.BeginPush(t.Context(), session, ReviewScopeWorkingDirectory{})
	if refusal := groupDRefusal(t, err); refusal != "session is moving" {
		t.Fatalf("refusal = %q, want %q", refusal, "session is moving")
	}
	moving.Close()
	published := view(t, session, core.MaterializedExecutionStateRunning{StartedAtMs: 1})
	protocol := uint32(43)
	published.Snapshot.Operational.Get().RelayProtocolVersion = &protocol
	if err := manager.publisher.Publish(testContext(t), session, published); err != nil {
		t.Fatalf("publish the running view: %v", err)
	}
	for _, reason := range []string{
		"commit or stash these tracked changes first:\n  dirty.rs",
		"this harness cannot enforce the push gate; use a harness with push review support",
		"nothing to review because base == HEAD",
	} {
		for _, manual := range []bool{false, true} {
			request := make(chan error, 1)
			go func() {
				if manual {
					request <- host.Start(t.Context(), session)
					return
				}
				_, err := host.BeginPush(t.Context(), session, ReviewScopeWorkingDirectory{})
				request <- err
			}()
			_, _, reply := manager.nextReviewer(groupDIsCapture)
			groupDAnswer(t, reply, refused(reason))
			select {
			case err := <-request:
				if refusal := groupDRefusal(t, err); refusal != reason {
					t.Fatalf("manual %v: refusal = %q, want %q", manual, refusal, reason)
				}
			case <-time.After(testWait):
				t.Fatalf("manual %v: the request is answered", manual)
			}
		}
	}
	if children := environment.childList(); len(children) != 0 {
		t.Fatalf("a refused review registered children: %+v", children)
	}
	groupDShutdown(t, host)
}

func TestCancellingAPushReviewClosesTheChildAndLeavesTheGateBlocked(t *testing.T) {
	session := testSessionID("pushcancel")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	host := SpawnIn(manager.control, pushConfig(), environment)
	child := openPush(t, manager, host, environment)
	if err := host.Resolve(testContext(t), session, core.ResolutionCompleted); err == nil {
		t.Fatal("a push review cannot be resolved as completed")
	}
	if err := host.Resolve(testContext(t), session, core.ResolutionCancelled); err != nil {
		t.Fatalf("cancel the review: %v", err)
	}
	waitUntil(t, "the review ends and its child closes", func() bool {
		return groupDViewGone(host, session) && slices.Contains(environment.closedList(), child)
	})
	if mailbox := environment.mailboxEvents(); len(mailbox) != 0 {
		t.Fatalf("a cancelled review delivered %+v", mailbox)
	}
	groupDShutdown(t, host)
}

// Hard-won: 32d96d199: repeated reviews reused driver IDs and lost later verdicts to mailbox deduplication.
func TestRepeatedPushReviewsKeepDistinctMailboxKeysAcrossHostRestart(t *testing.T) {
	session := testSessionID("pushmailboxids")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	host := SpawnIn(manager.control, pushConfig(), environment)
	for round := range 3 {
		child := openPush(t, manager, host, environment)
		finishChild(t, host, environment, session, child, strPtr("The parser still has a correctness defect."))
		waitUntil(t, "the review ends", func() bool { return groupDViewGone(host, session) })
		if round == 1 {
			groupDShutdown(t, host)
			host = SpawnIn(manager.control, pushConfig(), environment)
		}
	}
	mailbox := environment.mailboxEvents()
	if len(mailbox) != 3 {
		t.Fatalf("mailbox has %d events, want 3: %+v", len(mailbox), mailbox)
	}
	keys := map[string]struct{}{}
	for _, event := range mailbox {
		keys[event.Key] = struct{}{}
	}
	if len(keys) != 3 {
		t.Fatalf("mailbox keys are not distinct: %v", slices.Sorted(maps.Keys(keys)))
	}
	groupDShutdown(t, host)
}

// Hard-won: #1502: a completed clean review was discarded while recording waited.
// Hard-won: da5d274: clean reviews emitted a redundant completion beside the mailbox verdict.
func TestPushRecordingWaitsPastTenSecondsWithoutLosingCleanVerdict(t *testing.T) {
	groupDPaused(t, "TestPushRecordingWaitsPastTenSecondsWithoutLosingCleanVerdict", func(t *testing.T) {
		session := testSessionID("recording-queue")
		manager := newFakeManager(t, session)
		environment := newFakeEnvironment()
		host := SpawnIn(manager.control, pushConfig(), environment)
		child := openPush(t, manager, host, environment)
		finishChild(t, host, environment, session, child, strPtr("No findings."))
		_, action, reply := manager.nextReviewer(groupDIsRecordReviewed)
		order := sessionruntime.NewSessionRequestOrder()
		release := make(chan struct{})
		priorReply, _ := sessionruntime.NewOneshot[sessionruntime.Result[client.ReviewerOutcome]]()
		order.Dispatch(sessionruntime.RemoteSessionRequestReviewer{
			SessionID: session,
			Role:      nil,
			Action:    client.ReviewerActionCaptureDelta{Repositories: nil},
			Reply:     priorReply,
		}, func(context.Context, sessionruntime.RemoteSessionRequest) {
			<-release
		})
		sent := make(chan bool, 1)
		order.Dispatch(sessionruntime.RemoteSessionRequestReviewer{
			SessionID: session,
			Role:      nil,
			Action:    action,
			Reply:     reply,
		}, func(_ context.Context, request sessionruntime.RemoteSessionRequest) {
			reviewer := request.(sessionruntime.RemoteSessionRequestReviewer)
			sent <- reviewer.Reply.Send(answerFor(reviewer.Action))
		})
		time.Sleep(11 * time.Second)
		if onlyActiveGroup(environment.storedState()) == nil {
			t.Fatal("the review is still active while the recording waits")
		}
		if mailbox := environment.mailboxEvents(); len(mailbox) != 0 {
			t.Fatalf("a verdict was delivered while the recording waited: %+v", mailbox)
		}
		close(release)
		select {
		case received := <-sent:
			if !received {
				t.Fatal("role queue time must not expire the recording caller")
			}
		case <-time.After(testWait):
			t.Fatal("the queued recording request is forwarded")
		}
		if err := order.Drain(testContext(t)); err != nil {
			t.Fatalf("the request order drains: %v", err)
		}
		waitForCleanRecording(t, manager, host, session)
		mailbox := environment.mailboxEvents()
		if len(mailbox) != 1 {
			t.Fatalf("mailbox has %d events, want 1: %+v", len(mailbox), mailbox)
		}
		if rendered := core.RenderMailboxEvent(&mailbox[0]); !strings.HasPrefix(rendered, "Review clean for commits") {
			t.Fatalf("the verdict reads %q", rendered)
		}
		groupDShutdown(t, host)
	})
}

// Hard-won: #1503: a 90-second deadline over all of review preparation cut off slow worker waits and reported them as "review preparation cancelled".
func TestSlowReviewPreparationWaitsUntilCancelledAndNamesTheStoppedStep(t *testing.T) {
	groupDPaused(t, "TestSlowReviewPreparationWaitsUntilCancelledAndNamesTheStoppedStep", func(t *testing.T) {
		session := testSessionID("slow-preparation")
		manager := newFakeManager(t, session)
		environment := newFakeEnvironment()
		environment.resolveHangs.Store(true)
		running := view(t, session, core.MaterializedExecutionStateRunning{StartedAtMs: 1})
		protocol := uint32(43)
		running.Snapshot.Operational.Get().RelayProtocolVersion = &protocol
		if err := manager.publisher.Publish(testContext(t), session, running); err != nil {
			t.Fatalf("publish the running view: %v", err)
		}
		host := SpawnIn(manager.control, pushConfig(), environment)
		request := groupDStartPush(t, host, session)
		_, _, capture := manager.nextReviewer(groupDIsCapture)
		time.Sleep(600 * time.Second)
		select {
		case <-request.done:
			t.Fatal("a slow worker capture is waited for")
		default:
		}
		groupDAnswer(t, capture, accepted(client.ReviewerOutcomeDelta{
			Repositories: []core.RepoDelta{pushDelta("/workspace/app", "newtree")},
		}))
		// Reviewer choice now waits forever, as an Auto choice can on a real host.
		time.Sleep(600 * time.Second)
		select {
		case <-request.done:
			t.Fatal("a slow reviewer choice is waited for")
		default:
		}
		if live := environment.live(); live != 1 {
			t.Fatalf("live holds = %d, want 1", live)
		}

		if err := host.Resolve(testContext(t), session, core.ResolutionCancelled); err != nil {
			t.Fatalf("cancel the review: %v", err)
		}
		select {
		case <-request.done:
		case <-time.After(time.Second):
			t.Fatal("cancelling stops the running step at once")
		}
		refusal := groupDRefusal(t, request.err)
		if !strings.HasPrefix(refusal, "review preparation cancelled while choosing reviewers") {
			t.Fatalf("refusal = %q", refusal)
		}
		if live := environment.live(); live != 0 {
			t.Fatalf("the background hold is released: live holds = %d", live)
		}
		if _, shown := host.View(session); shown {
			t.Fatal("the session can request review again")
		}
		groupDShutdown(t, host)
	})
}

// Hard-won: #1502: recording failure emitted a clean completion and erased its resumable snapshot.
func TestPushRecordingFailureStaysPendingThenReplaysTheSameTrees(t *testing.T) {
	for _, restart := range []bool{false, true} {
		session := testSessionID("recording-retry")
		manager := newFakeManager(t, session)
		environment := newFakeEnvironment()
		host := SpawnIn(manager.control, pushConfig(), environment)
		repository := t.TempDir()
		git := func(args ...string) string {
			t.Helper()
			return groupDGit(t, repository, args...)
		}
		git("init", "-q")
		git("-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-qm", "reviewed")
		commit := git("rev-parse", "HEAD")
		tree := git("rev-parse", "HEAD^{tree}")
		delta := pushDelta(repository, tree)
		delta.HeadCommit = &commit
		delta.Patch = "diff --git a/a b/a\n@@\n+one\n"
		child := openCommitReviewWithDelta(t, manager, host, environment, true, &delta)
		finishChild(t, host, environment, session, child, strPtr("No findings."))
		_, first, reply := manager.nextReviewer(groupDIsRecordReviewed)
		firstTrees := first.(client.ReviewerActionRecordReviewed).Trees
		for root, pair := range firstTrees {
			if err := checkpoint.RecordReviewedTree(checkpoint.SystemGit{}, root, pair[0], pair[1]); err != nil {
				t.Fatalf("record the reviewed tree of %s: %v", root, err)
			}
		}
		// The worker has applied these refs: only its acknowledgement was lost.
		groupDAnswer(t, reply, refused("connection lost after recording"))
		submit, isSubmit := manager.next().(sessionruntime.RemoteSessionRequestSubmit)
		if !isSubmit {
			t.Fatal("expected recording failure notice")
		}
		notice, isNotice := submit.Command.(core.RelayCommandRecordNotice)
		if !isNotice {
			t.Fatal("expected recording failure notice")
		}
		if !strings.Contains(notice.Text, "approval recording failed") {
			t.Fatalf("the notice does not say the recording failed: %q", notice.Text)
		}
		if strings.Contains(notice.Text, "Review complete") {
			t.Fatalf("the notice completes the review: %q", notice.Text)
		}
		groupDSubmitAnswer(t, submit.Reply, submitOK())
		if mailbox := environment.mailboxEvents(); len(mailbox) != 0 {
			t.Fatalf("the recording failure delivered %+v", mailbox)
		}
		group := onlyActiveGroup(environment.storedState())
		if group == nil {
			t.Fatal("the review stays active")
		}
		if _, clean := group.Driver.LastVerdict.(core.ReviewVerdictClean); !clean {
			t.Fatalf("last verdict = %#v, want clean", group.Driver.LastVerdict)
		}
		if restart {
			groupDShutdown(t, host)
			host = SpawnIn(manager.control, pushConfig(), environment)
		}
		_, second, reply := manager.nextReviewer(groupDIsRecordReviewed)
		secondRecord, isRecord := second.(client.ReviewerActionRecordReviewed)
		if !isRecord {
			t.Fatalf("second action = %T, want RecordReviewed", second)
		}
		if !maps.Equal(secondRecord.Trees, firstTrees) {
			t.Fatalf("restart %v: replayed trees = %v, want %v", restart, secondRecord.Trees, firstTrees)
		}
		if children := environment.childList(); len(children) != 1 {
			t.Fatalf("reviewers are not rerun: %d children", len(children))
		}
		for root, pair := range firstTrees {
			if err := checkpoint.RecordReviewedTree(checkpoint.SystemGit{}, root, pair[0], pair[1]); err != nil {
				t.Fatalf("record the reviewed tree of %s again: %v", root, err)
			}
		}
		if got := git("rev-parse", "refs/mj/reviewed/"+tree); got != commit {
			t.Fatalf("refs/mj/reviewed/%s = %s, want %s", tree, got, commit)
		}
		groupDAnswer(t, reply, answerFor(second))
		waitForCleanRecording(t, manager, host, session)
		if onlyActiveGroup(environment.storedState()) != nil {
			t.Fatal("the recorded review leaves no active group")
		}
		if mailbox := environment.mailboxEvents(); len(mailbox) != 1 {
			t.Fatalf("mailbox has %d events, want 1: %+v", len(mailbox), mailbox)
		}
		groupDShutdown(t, host)
	}
}

// Hard-won: #1502: the completion notice used the stale clean driver verdict on recording refusal.
func TestPushRecordingPermanentRefusalDeliversFailureWithoutRetrying(t *testing.T) {
	session := testSessionID("recording-terminal")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	host := SpawnIn(manager.control, pushConfig(), environment)
	child := openPush(t, manager, host, environment)
	finishChild(t, host, environment, session, child, strPtr("No findings."))
	_, _, reply := manager.nextReviewer(groupDIsRecordReviewed)
	groupDAnswer(t, reply, sessionruntime.Result[client.ReviewerOutcome]{Err: &sessionruntime.RelayRejected{
		Err: core.RelayProtocolError{
			Code:      core.RelayErrorCodeInvalidState,
			Message:   "repository is gone",
			Detail:    nil,
			Retryable: false,
		},
	}})
	notices := recordingNoticesUntilClosed(t, manager, host, session)
	if !slices.ContainsFunc(notices, func(text string) bool {
		return strings.Contains(text, "approval recording failed") && strings.Contains(text, "repository is gone")
	}) {
		t.Fatalf("no notice says the recording failed because the repository is gone: %q", notices)
	}
	if slices.ContainsFunc(notices, func(text string) bool { return strings.HasPrefix(text, "Review complete:") }) {
		t.Fatalf("a refused recording completed the review: %q", notices)
	}
	if onlyActiveGroup(environment.storedState()) != nil {
		t.Fatal("the failed review leaves no active group")
	}
	mailbox := environment.mailboxEvents()
	if len(mailbox) == 0 {
		t.Fatal("the failure is delivered to the mailbox")
	}
	if rendered := core.RenderMailboxEvent(&mailbox[0]); !strings.Contains(rendered, "approval recording failed") {
		t.Fatalf("the delivered failure reads %q", rendered)
	}
	groupDShutdown(t, host)
}

func TestPushRecordingCanBeCancelledWhileAwaitingAcknowledgement(t *testing.T) {
	session := testSessionID("recording-cancel")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	host := SpawnIn(manager.control, pushConfig(), environment)
	child := openPush(t, manager, host, environment)
	finishChild(t, host, environment, session, child, strPtr("No findings."))
	_, _, reply := manager.nextReviewer(groupDIsRecordReviewed)
	if err := host.Resolve(testContext(t), session, core.ResolutionCancelled); err != nil {
		t.Fatalf("cancel the review: %v", err)
	}
	select {
	case <-reply.Closed():
	case <-time.After(testWait):
		t.Fatal("cancelling stops waiting for the recording acknowledgement")
	}
	notices := recordingNoticesUntilClosed(t, manager, host, session)
	if !slices.ContainsFunc(notices, func(text string) bool {
		return strings.Contains(text, "stopped waiting for approval recording") &&
			strings.Contains(text, "worker may already have recorded approval") &&
			strings.Contains(text, "push is allowed") &&
			strings.Contains(text, "request review again")
	}) {
		t.Fatalf("no notice says the recording wait was stopped: %q", notices)
	}
	if mailbox := environment.mailboxEvents(); len(mailbox) != 0 {
		t.Fatalf("a cancelled recording delivered %+v", mailbox)
	}
	if onlyActiveGroup(environment.storedState()) != nil {
		t.Fatal("the cancelled review leaves no active group")
	}
	groupDShutdown(t, host)
}

// Hard-won: #1502: a recoverable worker wait held admission and prevented daemon shutdown from starting.
func TestPushRecordingDoesNotBlockDaemonHandoff(t *testing.T) {
	const probe = "MJ_TEST_REVIEW_RECORDING_HANDOFF"
	// Closing the process-wide gate belongs in a separate test process.
	if _, isChild := os.LookupEnv(probe); !isChild {
		groupDRunIsolated(t, "TestPushRecordingDoesNotBlockDaemonHandoff", map[string]string{probe: "1"})
		return
	}
	session := testSessionID("recording-handoff")
	manager := groupDNewFakeManager(t, session)
	environment := newFakeEnvironment()
	host := SpawnIn(manager.control, pushConfig(), environment)
	child := openPush(t, manager, host, environment)
	finishChild(t, host, environment, session, child, strPtr("No findings."))
	_, _, reply := manager.nextReviewer(groupDIsRecordReviewed)
	if !core.UpgradeGate().TryClose() {
		t.Fatalf("a worker recording wait must not hold daemon handoff admission: %v", core.UpgradeGate().ActiveLabels())
	}
	if err := host.Shutdown(testContext(t)); err != nil {
		t.Fatalf("shutdown cancels the recoverable wait: %v", err)
	}
	select {
	case <-reply.Closed():
	case <-time.After(testWait):
		t.Fatal("shutdown stops waiting for the recording acknowledgement")
	}
	group := onlyActiveGroup(environment.storedState())
	if group == nil {
		t.Fatal("the review stays stored for the next daemon")
	}
	if _, clean := group.Driver.LastVerdict.(core.ReviewVerdictClean); !clean {
		t.Fatalf("last verdict = %#v, want clean", group.Driver.LastVerdict)
	}
	if mailbox := environment.mailboxEvents(); len(mailbox) != 0 {
		t.Fatalf("an unrecorded approval delivered %+v", mailbox)
	}
}

// Hard-won: #1502: baseline and override requests held daemon admission across worker queues.
func TestPushStateChangesDoNotBlockDaemonHandoff(t *testing.T) {
	const probe = "MJ_TEST_PUSH_STATE_HANDOFF"
	kind, isChild := os.LookupEnv(probe)
	if !isChild {
		for _, kind := range []string{"baseline", "override"} {
			groupDRunIsolated(t, "TestPushStateChangesDoNotBlockDaemonHandoff", map[string]string{probe: kind})
		}
		return
	}
	synctest.Test(t, func(t *testing.T) {
		session := testSessionID("state-handoff")
		manager := groupDNewFakeManager(t, session)
		environment := newFakeEnvironment()
		pendingPushFindings(environment)
		host := SpawnIn(manager.control, pushConfig(), environment)
		baseline := kind == "baseline"
		request := &groupDRequestDone{done: make(chan struct{})}
		go func() {
			defer close(request.done)
			if baseline {
				request.value, request.err = host.SetPushBase(t.Context(), session, "abc1234", nil)
			} else {
				request.value, request.err = host.OverridePush(t.Context(), session, nil, oneOverride("incorrect"))
			}
		}()
		if !baseline {
			answerOverrideCapture(t, manager, []core.RepoDelta{pushDelta("/workspace/app", "newtree")})
		}
		_, action, reply := manager.nextReviewer(func(_ *string, action client.ReviewerAction) bool {
			switch action.(type) {
			case client.ReviewerActionSetReviewBase, client.ReviewerActionRecordOverridden:
				return true
			}
			return false
		})
		order := sessionruntime.NewSessionRequestOrder()
		release := make(chan struct{})
		priorReply, _ := sessionruntime.NewOneshot[sessionruntime.Result[client.ReviewerOutcome]]()
		order.Dispatch(sessionruntime.RemoteSessionRequestReviewer{
			SessionID: session,
			Role:      nil,
			Action:    client.ReviewerActionCaptureDelta{Repositories: nil},
			Reply:     priorReply,
		}, func(context.Context, sessionruntime.RemoteSessionRequest) {
			<-release
		})
		order.Dispatch(sessionruntime.RemoteSessionRequestReviewer{
			SessionID: session,
			Role:      nil,
			Action:    action,
			Reply:     reply,
		}, func(_ context.Context, forwarded sessionruntime.RemoteSessionRequest) {
			// The worker never answers; the host's side closing ends it.
			<-forwarded.(sessionruntime.RemoteSessionRequestReviewer).Reply.Closed()
		})
		time.Sleep(11 * time.Second)
		select {
		case <-request.done:
			t.Fatal("role queue time must not expire the request")
		default:
		}
		if !core.UpgradeGate().TryClose() {
			t.Fatalf("worker queue holds admission: %v", core.UpgradeGate().ActiveLabels())
		}
		shutdown, cancel := context.WithTimeout(t.Context(), testWait)
		defer cancel()
		if err := host.Shutdown(shutdown); err != nil {
			t.Fatalf("the host shuts down: %v", err)
		}
		select {
		case <-request.done:
		case <-time.After(testWait):
			t.Fatal("shutdown answers the request")
		}
		if message := groupDRefusal(t, request.err); !strings.Contains(message, "repeat the request after restart") {
			t.Fatalf("refusal = %q", message)
		}
		close(release)
		if err := order.Drain(testContext(t)); err != nil {
			t.Fatalf("the request order drains: %v", err)
		}
		if onlyFindings(environment.storedState()) == nil {
			t.Fatal("the findings verdict stays stored")
		}
	})
}

// Hard-won: Reliability soak 2026-11-16: a review-off start sent its capture into a recovery copy's checkpoint barrier and the worker refused it.
func TestAReviewOffRequestWaitsForBackgroundWorkBeforeReachingTheWorker(t *testing.T) {
	groupDPaused(t, "TestAReviewOffRequestWaitsForBackgroundWorkBeforeReachingTheWorker", func(t *testing.T) {
		session := testSessionID("reviewoff-background")
		manager := newFakeManager(t, session)
		environment := newFakeEnvironment()
		environment.backgroundHangs.Store(true)
		off := ReviewConfigSource(func(string) core.ReviewConfig { return core.ReviewConfig{} })
		host := SpawnIn(manager.control, off, environment)
		publishRunning(t, manager)
		request := groupDStartPush(t, host, session)
		// A copy that never ends: the request must be waiting on the hold,
		// having sent the worker nothing.
		if requestToWorker := manager.tryNext(BackgroundWorkWait / 2); requestToWorker != nil {
			t.Fatalf("the worker was sent work under running background work: %T", requestToWorker)
		}
		if holds := environment.holds(); holds != 1 {
			t.Fatalf("background holds = %d, want 1", holds)
		}
		// Rust advances the paused clock by BACKGROUND_WORK_WAIT.
		time.Sleep(BackgroundWorkWait)
		select {
		case <-request.done:
		case <-time.After(testWait):
			t.Fatal("the request is refused once the background work wait ends")
		}
		refusal := groupDRefusal(t, request.err)
		if !strings.Contains(refusal, "waiting for background work") || !strings.Contains(refusal, "deadline") {
			t.Fatalf("refusal = %q", refusal)
		}
		if live := environment.live(); live != 0 {
			t.Fatalf("live holds = %d, want 0", live)
		}
		groupDShutdown(t, host)
	})
}

// Hard-won: 8481d8a51: review admission ignored its existing background-work deadline.
func TestReviewAdmissionDeadlineReportsRefusalAndReleasesItsHold(t *testing.T) {
	groupDPaused(t, "TestReviewAdmissionDeadlineReportsRefusalAndReleasesItsHold", func(t *testing.T) {
		session := testSessionID("admission-deadline")
		manager := newFakeManager(t, session)
		environment := newFakeEnvironment()
		environment.backgroundHangs.Store(true)
		running := view(t, session, core.MaterializedExecutionStateRunning{StartedAtMs: 1})
		protocol := uint32(43)
		running.Snapshot.Operational.Get().RelayProtocolVersion = &protocol
		if err := manager.publisher.Publish(testContext(t), session, running); err != nil {
			t.Fatalf("publish the running view: %v", err)
		}
		host := SpawnIn(manager.control, pushConfig(), environment)
		request := groupDStartPush(t, host, session)
		waitUntil(t, "the request takes its background hold", func() bool { return environment.holds() != 0 })
		time.Sleep(BackgroundWorkWait + time.Second)
		select {
		case <-request.done:
		case <-time.After(testWait):
			t.Fatal("the request is refused once the background work wait ends")
		}
		refusal := groupDRefusal(t, request.err)
		if !strings.Contains(refusal, "waiting for background work") || !strings.Contains(refusal, "deadline") {
			t.Fatalf("refusal = %q", refusal)
		}
		if live := environment.live(); live != 0 {
			t.Fatalf("live holds = %d, want 0", live)
		}
		if _, shown := host.View(session); shown {
			t.Fatal("a refused admission leaves review available to retry")
		}
		groupDShutdown(t, host)
	})
}

// ---- Several reviews in one session -------------------------------------

func TestArmedRootBlocksOnlyReviewsThatCoverIt(t *testing.T) {
	session := testSessionID("checkin-disjoint")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	for _, id := range []string{"one", "two", "three"} {
		state := environment.storedState()
		state.RecordFindingsRound([]string{"/workspace/a"}, id)
		environment.setState(state)
	}
	host := SpawnIn(manager.control, pushConfig(), environment)
	publishRunning(t, manager)
	request := beginScoped(t, host, session, "/workspace/a", "/workspace/b")
	_, reply := nextScopedCapture(manager)
	groupDAnswer(t, reply, deltaReply([]string{"/workspace/a", "/workspace/b"}, "tree"))
	refusal := groupDRefusal(t, awaitPush(t, request).err)
	if !strings.Contains(refusal, "/workspace/a (round 3)") {
		t.Fatalf("the refusal does not name the armed root: %q", refusal)
	}
	if strings.Contains(refusal, "/workspace/b") {
		t.Fatalf("the refusal names the free root: %q", refusal)
	}
	openScopedReview(t, manager, host, session, "/workspace/b", "tree-b")
	groupDShutdown(t, host)
}

func TestReviewsOfDisjointRootsRunTogetherAndEachDeliversItsOwnVerdict(t *testing.T) {
	session := testSessionID("disjoint-roots")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	host := SpawnIn(manager.control, pushConfig(), environment)
	publishRunning(t, manager)
	openScopedReview(t, manager, host, session, "/workspace/a", "tree-a")
	openScopedReview(t, manager, host, session, "/workspace/c", "tree-c")
	if open := len(environment.storedState().OpenReviews); open != 2 {
		t.Fatalf("open reviews = %d, want 2", open)
	}
	views := host.ViewsOf(session)
	if len(views) != 2 {
		t.Fatalf("views = %d, want 2", len(views))
	}
	roots := make([][]string, len(views))
	for index, shown := range views {
		roots[index] = slices.Clone(shown.Roots)
	}
	slices.SortFunc(roots, slices.Compare)
	if want := [][]string{{"/workspace/a"}, {"/workspace/c"}}; !slices.EqualFunc(roots, want, slices.Equal[[]string]) {
		t.Fatalf("view roots = %v, want %v", roots, want)
	}
	for _, shown := range views {
		if shown.ReviewID == "" {
			t.Fatalf("a view has no review id: %+v", shown)
		}
	}
	if views[0].ReviewID == views[1].ReviewID {
		t.Fatalf("the two reviews share the id %q", views[0].ReviewID)
	}

	// A request that names a root an open review owns is refused, and the
	// refusal offers the roots that are free.
	partly := beginScoped(t, host, session, "/workspace/a", "/workspace/b")
	_, reply := nextScopedCapture(manager)
	groupDAnswer(t, reply, deltaReply([]string{"/workspace/a", "/workspace/b"}, "tree-ab"))
	wantPartly := "/workspace/a is already in the open review of /workspace/a. Request a review of /workspace/b now, or wait for that verdict and then request /workspace/a, /workspace/b together."
	if got := groupDRefusal(t, awaitPush(t, partly).err); got != wantPartly {
		t.Fatalf("refusal = %q, want %q", got, wantPartly)
	}
	wholly := beginScoped(t, host, session, "/workspace/a", "/workspace/c")
	_, reply = nextScopedCapture(manager)
	groupDAnswer(t, reply, deltaReply([]string{"/workspace/a", "/workspace/c"}, "tree-ac"))
	wantWholly := "/workspace/a is already in the open review of /workspace/a. Wait for that verdict and then request /workspace/a, /workspace/c together."
	if got := groupDRefusal(t, awaitPush(t, wholly).err); got != wantWholly {
		t.Fatalf("refusal = %q, want %q", got, wantWholly)
	}
	if open := len(environment.storedState().OpenReviews); open != 2 {
		t.Fatalf("open reviews = %d, want 2", open)
	}

	children := childrenByRoot(t, environment, 2)
	childA, hasA := children["/workspace/a"]
	childC, hasC := children["/workspace/c"]
	if !hasA || !hasC {
		t.Fatalf("children by root = %v, want /workspace/a and /workspace/c", children)
	}
	recorded := settleReview(t, manager, host, environment, session, childA, "No findings.")
	if !slices.Equal(recorded, []string{"/workspace/a"}) {
		t.Fatalf("recorded roots = %v, want [/workspace/a]", recorded)
	}
	waitForViews(t, host, session, 1)
	settleReview(t, manager, host, environment, session, childC, "A defect needs a fix")

	mailbox := environment.mailboxEvents()
	if len(mailbox) != 2 {
		t.Fatalf("one verdict message per review: mailbox has %d events: %+v", len(mailbox), mailbox)
	}
	for _, root := range []string{"/workspace/a", "/workspace/c"} {
		if !slices.ContainsFunc(mailbox, func(event core.MailboxEvent) bool { return strings.HasSuffix(event.Key, root) }) {
			t.Fatalf("a verdict names %s: %+v", root, mailbox)
		}
	}
	state := environment.storedState()
	if len(state.OpenReviews) != 0 {
		t.Fatalf("open reviews = %+v, want none", state.OpenReviews)
	}
	if len(state.PushFindings) != 1 {
		t.Fatalf("only the findings verdict: %+v", state.PushFindings)
	}
	if !state.PushFindings[0].Covers("/workspace/c") {
		t.Fatalf("the findings verdict does not cover /workspace/c: %+v", state.PushFindings[0])
	}
	groupDShutdown(t, host)
}

func TestOverlappingRequestsThatRaceAreDecidedWhenTheyOpen(t *testing.T) {
	for _, first := range []string{"a-b", "b-c"} {
		session := testSessionID("race-" + first)
		manager := newFakeManager(t, session)
		environment := newFakeEnvironment()
		host := SpawnIn(manager.control, pushConfig(), environment)
		publishRunning(t, manager)
		ab := beginScoped(t, host, session, "/workspace/a", "/workspace/b")
		bc := beginScoped(t, host, session, "/workspace/b", "/workspace/c")
		type capture struct {
			paths []string
			reply reviewerReply
		}
		var captures []capture
		for range 2 {
			paths, reply := nextScopedCapture(manager)
			captures = append(captures, capture{paths, reply})
		}
		position := func(wanted string) int {
			index := slices.IndexFunc(captures, func(candidate capture) bool { return slices.Contains(candidate.paths, wanted) })
			if index < 0 {
				t.Fatalf("no capture names %s: %+v", wanted, captures)
			}
			return index
		}
		abCapture, bcCapture := position("/workspace/a"), position("/workspace/c")
		if abCapture == bcCapture {
			t.Fatalf("one capture names both /workspace/a and /workspace/c: %+v", captures)
		}
		abReply, bcReply := captures[abCapture].reply, captures[bcCapture].reply
		// Whichever preparation finishes first opens; the other is refused.
		var opened string
		var refusedRequest <-chan pushOutcome
		var expected string
		if first == "a-b" {
			groupDAnswer(t, abReply, deltaReply([]string{"/workspace/a", "/workspace/b"}, "tree-ab"))
			groupDAcceptedValue(t, awaitPushOK(t, ab))
			groupDAnswer(t, bcReply, deltaReply([]string{"/workspace/b", "/workspace/c"}, "tree-bc"))
			opened, refusedRequest = "a", bc
			expected = "/workspace/b is already in the open review of /workspace/a, /workspace/b. Request a review of /workspace/c now, or wait for that verdict and then request /workspace/b, /workspace/c together."
		} else {
			groupDAnswer(t, bcReply, deltaReply([]string{"/workspace/b", "/workspace/c"}, "tree-bc"))
			groupDAcceptedValue(t, awaitPushOK(t, bc))
			groupDAnswer(t, abReply, deltaReply([]string{"/workspace/a", "/workspace/b"}, "tree-ab"))
			opened, refusedRequest = "c", ab
			expected = "/workspace/b is already in the open review of /workspace/b, /workspace/c. Request a review of /workspace/a now, or wait for that verdict and then request /workspace/a, /workspace/b together."
		}
		if got := groupDRefusal(t, awaitPush(t, refusedRequest).err); got != expected {
			t.Fatalf("%s first: refusal = %q, want %q", first, got, expected)
		}
		state := environment.storedState()
		if len(state.OpenReviews) != 1 {
			t.Fatalf("%s first: exactly one opened: %+v", first, state.OpenReviews)
		}
		roots := state.OpenReviews[0].Roots()
		if !slices.Contains(roots, "/workspace/"+opened) {
			t.Fatalf("%s first: open roots = %v, want /workspace/%s", first, roots, opened)
		}
		groupDShutdown(t, host)
	}
}

// awaitPushOK is a push request's answer, which must be a success.
func awaitPushOK(t *testing.T, done <-chan pushOutcome) any {
	t.Helper()
	result := awaitPush(t, done)
	if result.err != nil {
		t.Fatalf("the request is accepted: %v", result.err)
	}
	return result.value
}

// A capture made before another review of its root closed may be older than a
// base that review moved, so it is captured again instead of opened.
func TestACaptureOlderThanAClosedReviewOfItsRootIsTakenAgain(t *testing.T) {
	session := testSessionID("stale-capture")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	host := SpawnIn(manager.control, pushConfig(), environment)
	publishRunning(t, manager)
	stale := beginScoped(t, host, session, "/workspace/a")
	_, staleReply := nextScopedCapture(manager)
	openScopedReview(t, manager, host, session, "/workspace/a", "tree-1")
	children := childrenByRoot(t, environment, 1)
	child, hasChild := children["/workspace/a"]
	if !hasChild {
		t.Fatalf("children by root = %v, want /workspace/a", children)
	}
	settleReview(t, manager, host, environment, session, child, "No findings.")
	// Only the stale request's own placeholder is left.
	waitUntil(t, "the closed review leaves the host", func() bool {
		return !slices.ContainsFunc(host.ViewsOf(session), func(shown client.RuntimeReviewView) bool {
			return !strings.HasPrefix(shown.Status, "Preparing")
		})
	})
	groupDAnswer(t, staleReply, deltaReply([]string{"/workspace/a"}, "tree-old"))
	_, again := nextScopedCapture(manager)
	groupDAnswer(t, again, deltaReply([]string{"/workspace/a"}, "tree-new"))
	groupDAcceptedValue(t, awaitPushOK(t, stale))
	state := environment.storedState()
	if len(state.OpenReviews) == 0 || state.OpenReviews[0].ActiveGroup == nil {
		t.Fatalf("the retaken capture opens a review: %+v", state.OpenReviews)
	}
	deltas := state.OpenReviews[0].ActiveGroup.Driver.Deltas
	if len(deltas) == 0 || deltas[0].CurrentTree != "tree-new" {
		t.Fatalf("deltas = %+v, want the capture taken again at tree-new", deltas)
	}
	groupDShutdown(t, host)
}

func TestTwoOpenReviewsSurviveAHostRestartAndEachSettlesOnItsOwn(t *testing.T) {
	session := testSessionID("restart-two")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	host := SpawnIn(manager.control, pushConfig(), environment)
	publishRunning(t, manager)
	openScopedReview(t, manager, host, session, "/workspace/a", "tree-a")
	openScopedReview(t, manager, host, session, "/workspace/c", "tree-c")
	childrenByRoot(t, environment, 2)
	groupDShutdown(t, host)
	if open := len(environment.storedState().OpenReviews); open != 2 {
		t.Fatalf("both reviews are left stored: open reviews = %d", open)
	}

	host = SpawnIn(manager.control, pushConfig(), environment)
	waitUntil(t, "both reviews are restored", func() bool { return len(host.ViewsOf(session)) == 2 })
	children := childrenByRoot(t, environment, 2)
	child, hasChild := children["/workspace/c"]
	if !hasChild {
		t.Fatalf("children by root = %v, want /workspace/c", children)
	}
	settleReview(t, manager, host, environment, session, child, "No findings.")
	waitForViews(t, host, session, 1)
	if open := len(environment.storedState().OpenReviews); open != 1 {
		t.Fatalf("open reviews = %d, want 1", open)
	}
	groupDShutdown(t, host)
}

func TestOverrideReviewSelectsTheVerdictByPathAndKeepsTheOthers(t *testing.T) {
	session := testSessionID("override-by-path")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	pendingPushFindings(environment)
	state := environment.storedState()
	state.PushFindings = append(state.PushFindings, core.PushFindingsRecord{
		ReviewID:  "review-2",
		Trees:     map[string][2]string{"/workspace/other": {"othertree", "ccccccc789"}},
		Synthesis: "another finding",
	})
	environment.setState(state)
	host := SpawnIn(manager.control, pushConfig(), environment)
	// With two verdicts outstanding, no path cannot choose.
	_, err := host.OverridePush(testContext(t), session, nil, oneOverride("incorrect"))
	if message := groupDRefusal(t, err); !strings.Contains(message, "more than one findings verdict") || !strings.Contains(message, "pass the path") {
		t.Fatalf("refusal = %q", message)
	}
	request := &groupDRequestDone{done: make(chan struct{})}
	go func() {
		defer close(request.done)
		request.value, request.err = host.OverridePush(t.Context(), session, strPtr("/workspace/app"), oneOverride("incorrect"))
	}()
	answerOverrideCapture(t, manager, []core.RepoDelta{pushDelta("/workspace/app", "newtree")})
	finishOverrideWorkerActions(t, manager, "incorrect")
	select {
	case <-request.done:
	case <-time.After(testWait):
		t.Fatal("the override is answered")
	}
	if request.err != nil {
		t.Fatalf("the override is accepted: %v", request.err)
	}
	groupDAcceptedValue(t, request.value)
	stored := environment.storedState()
	if len(stored.PushFindings) != 1 {
		t.Fatalf("push findings = %+v, want only review-2", stored.PushFindings)
	}
	if stored.PushFindings[0].ReviewID != "review-2" {
		t.Fatalf("remaining verdict = %q, want review-2", stored.PushFindings[0].ReviewID)
	}
	groupDShutdown(t, host)
}

func TestAVerdictForOneRootLeavesTheFindingsOfTheOtherRootsOfAnOlderRecord(t *testing.T) {
	session := testSessionID("shrink-findings")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	state := environment.storedState()
	state.PushFindings = []core.PushFindingsRecord{{
		ReviewID: "older",
		Trees: map[string][2]string{
			"/workspace/a": {"tree", "head"},
			"/workspace/b": {"tree", "head"},
		},
		Synthesis: "older findings",
	}}
	environment.setState(state)
	host := SpawnIn(manager.control, pushConfig(), environment)
	publishRunning(t, manager)
	openScopedReview(t, manager, host, session, "/workspace/a", "tree-a")
	children := childrenByRoot(t, environment, 1)
	child, hasChild := children["/workspace/a"]
	if !hasChild {
		t.Fatalf("children by root = %v, want /workspace/a", children)
	}
	settleReview(t, manager, host, environment, session, child, "No findings.")
	stored := environment.storedState()
	if len(stored.PushFindings) != 1 {
		t.Fatalf("push findings = %+v, want the older record only", stored.PushFindings)
	}
	if stored.PushFindings[0].Covers("/workspace/a") {
		t.Fatalf("the older record still covers /workspace/a: %+v", stored.PushFindings[0])
	}
	if !stored.PushFindings[0].Covers("/workspace/b") {
		t.Fatalf("the older record no longer covers /workspace/b: %+v", stored.PushFindings[0])
	}
	groupDShutdown(t, host)
}

// ---- Publishing `review_open` to the worker ------------------------------

// groupDStartInBackground is the review a person starts (`/review`), whose
// result the test does not look at (Rust: `let _ = starting.start(&session)`).
func groupDStartInBackground(t *testing.T, host TurnReviewHost, session string) {
	go func() { _ = host.Start(t.Context(), session) }()
}

// groupDIdleView is the idle view of a turn the harness started on its own,
// the kind of view that carries the worker's `review_open`.
func groupDIdleView(t *testing.T, session string) client.ManagedSessionView {
	t.Helper()
	return viewOf(t, session, core.MaterializedExecutionStateIdle{}, false)
}

// groupDHasNoOpenReview polls until the host reports that the session has no
// open review (Rust: `matches!(host.has_open_review(..).await, Ok(false))`).
func groupDHasNoOpenReview(t *testing.T, host TurnReviewHost, session, what string) {
	t.Helper()
	waitUntil(t, what, func() bool {
		open, err := host.HasOpenReview(testContext(t), session)
		return err == nil && !open
	})
}

// A protocol-101 worker is told to open a review and told to close it, so a
// local handback can decide from its own journal whether a review is open.
func TestReviewOpenIsPublishedToAProtocol101WorkerOnOpenAndClose(t *testing.T) {
	session := testSessionID("reviewopen-publish")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	host := SpawnIn(manager.control, armed(), environment)
	published := groupDIdleView(t, session)
	host.Observe(session, &published)

	groupDStartInBackground(t, host, session)
	// Rust reads the publication with drain_until, which answers the capture
	// if it arrives first, and then waits for the capture. Its runtime runs
	// the host's publication before the preparation's capture, so the capture
	// is never first; goroutines have no such order, and a capture answered
	// early ends the review before there is anything to cancel. Holding the
	// reviewer actions until the publication is read keeps the preparation in
	// flight in either order, and the publication is answered and recorded as
	// drain_until does.
	opened, openedReply := manager.nextReviewOpenWhilePreparing()
	manager.reviewOpenSubmits = append(manager.reviewOpenSubmits, opened)
	groupDSubmitAnswer(t, openedReply, submitOK())
	if !opened {
		t.Fatalf("the first publication opens the review: %v", manager.reviewOpenSubmits)
	}
	// The review is being prepared now; cancel it once its capture is in
	// flight so the preparation actually ends and the host closes the work.
	// Rust drops the capture's reply at the end of the statement. The capture
	// is either held already or still to come.
	isHeldCapture := func(held heldReviewerReply) bool {
		_, isCapture := held.action.(client.ReviewerActionCaptureDelta)
		return isCapture
	}
	if !slices.ContainsFunc(manager.heldReviewerReplies, isHeldCapture) {
		_, _, capture := manager.nextReviewer(groupDIsCapture)
		capture.Drop()
	}
	for _, held := range manager.heldReviewerReplies {
		held.reply.Drop()
	}
	// The preparation may have failed on its own before the cancel lands; the
	// host reaching "no open work" is what matters.
	_ = host.Resolve(testContext(t), session, core.ResolutionCancelled)
	drainUntil(t, manager, testWait, func(manager *fakeManager) bool {
		return slices.Contains(manager.reviewOpenSubmits, false)
	})
	if len(manager.reviewOpenSubmits) == 0 || !manager.reviewOpenSubmits[0] {
		t.Fatalf("a review that opened is published before its close: %v", manager.reviewOpenSubmits)
	}
	groupDShutdown(t, host)
}

// A worker that predates `SetReviewOpen` is never sent it: it cannot apply
// the command, and its handbacks settle through the daemon.
func TestReviewOpenIsNeverPublishedToAnOlderWorker(t *testing.T) {
	session := testSessionID("reviewopen-old")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	host := SpawnIn(manager.control, armed(), environment)
	published := groupDIdleView(t, session)
	protocol := uint32(100)
	published.Snapshot.Operational.Get().RelayProtocolVersion = &protocol
	host.Observe(session, &published)

	groupDStartInBackground(t, host, session)
	// Answer a few requests so a publication would have had every chance to
	// surface; none may.
	for range 3 {
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		request, arrived := manager.requests.Recv(ctx)
		cancel()
		if !arrived {
			continue
		}
		switch request := request.(type) {
		case sessionruntime.RemoteSessionRequestReviewer:
			request.Reply.Send(answerFor(request.Action))
		case sessionruntime.RemoteSessionRequestSubmit:
			// The Rust test reads the manager's channel directly, so a
			// publication it answers here is not recorded in
			// review_open_submits; seeing one at all is also a failure.
			if _, isOpen := request.Command.(core.RelayCommandSetReviewOpen); isOpen {
				t.Fatalf("an older worker was sent %+v", request.Command)
			}
			request.Reply.Send(submitOK())
		}
	}
	if len(manager.reviewOpenSubmits) != 0 {
		t.Fatalf("an older worker must not be sent SetReviewOpen: %v", manager.reviewOpenSubmits)
	}
	groupDShutdown(t, host)
}

// A publication that fails never spins: the next attempt waits for a view
// that shows the worker still disagrees.
func TestAFailedReviewOpenPublishWaitsForAView(t *testing.T) {
	session := testSessionID("reviewopen-fail")
	manager := newFakeManager(t, session)
	manager.reviewOpenFailures = 1
	environment := newFakeEnvironment()
	host := SpawnIn(manager.control, armed(), environment)
	idle := groupDIdleView(t, session)
	host.Observe(session, &idle)
	groupDStartInBackground(t, host, session)
	drainUntil(t, manager, testWait, func(manager *fakeManager) bool {
		return len(manager.reviewOpenAttempts) != 0
	})
	time.Sleep(300 * time.Millisecond)
	if attempts := manager.reviewOpenAttempts; len(attempts) != 1 {
		t.Fatalf("a failed publication must not retry until a view arrives: %v", attempts)
	}
	// A view where the worker still disagrees clears the failure and retries.
	// The desired value may have changed while the review work wrapped up, so
	// offer both worker values; exactly one differs from it.
	for _, open := range []bool{true, false} {
		published := groupDIdleView(t, session)
		published.Snapshot.Operational.Get().ReviewOpen = open
		host.Observe(session, &published)
		time.Sleep(100 * time.Millisecond)
		if len(manager.reviewOpenAttempts) >= 2 {
			break
		}
	}
	drainUntil(t, manager, testWait, func(manager *fakeManager) bool {
		return len(manager.reviewOpenAttempts) >= 2
	})
	if attempts := manager.reviewOpenAttempts; len(attempts) != 2 {
		t.Fatalf("the view retries exactly once: %v", attempts)
	}
	groupDShutdown(t, host)
}

// At most one `SetReviewOpen` is in flight per session; a desired-value flip
// waits for the current RPC so the worker never receives them out of order.
func TestReviewOpenPublicationsNeverOverlap(t *testing.T) {
	session := testSessionID("reviewopen-fifo")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	host := SpawnIn(manager.control, armed(), environment)
	// Wait for the initial startup sweep before observing so the first
	// `SetReviewOpen(true)` comes from `start()` rather than `!startup_ready`.
	groupDHasNoOpenReview(t, host, session, "startup sweep completes")
	idle := groupDIdleView(t, session)
	host.Observe(session, &idle)
	groupDStartInBackground(t, host, session)
	// Rust reads this publication with next_review_open_held, which answers a
	// capture that arrives first and so would end the review before the
	// cancel below; its runtime runs the publication before the capture.
	// Goroutines have no such order, so the reviewer actions are held
	// unanswered, which keeps the preparation in flight in either order (the
	// state the test is built on).
	firstOpen, firstReply := manager.nextReviewOpenWhilePreparing()
	if !firstOpen {
		t.Fatal("opening the review publishes open first")
	}

	// End the review while the open publication is still unanswered.
	if err := host.Resolve(testContext(t), session, core.ResolutionCancelled); err != nil {
		t.Fatalf("cancel the review: %v", err)
	}
	groupDHasNoOpenReview(t, host, session, "the review work ends")
	published := groupDIdleView(t, session)
	published.Snapshot.Operational.Get().ReviewOpen = true
	host.Observe(session, &published)
	time.Sleep(300 * time.Millisecond)
	if attempts := manager.reviewOpenAttempts; len(attempts) != 1 {
		t.Fatalf("no second publication may start while the first is in flight: %v", attempts)
	}

	groupDSubmitAnswer(t, firstReply, submitOK())
	secondOpen, secondReply := manager.nextReviewOpenHeld()
	if secondOpen {
		t.Fatal("the close is published after the open completes")
	}
	groupDSubmitAnswer(t, secondReply, submitOK())
	groupDShutdown(t, host)
}

// groupDRestoreAndObserve is the start of the confirmation tests: the host
// has restored no groups and sees the session idle.
func groupDRestoreAndObserve(t *testing.T, host TurnReviewHost, session string) {
	t.Helper()
	if err := host.Events.Send(HostEventRestoreGroups{Groups: []SessionReviewRow{}, AbandonedChildren: []string{}}); err != nil {
		t.Fatalf("the host takes the restore: %v", err)
	}
	idle := groupDIdleView(t, session)
	host.Observe(session, &idle)
	runtime.Gosched()
}

// groupDStartWorkspacePush sends the host a person's review request whose
// answer the test never reads (Rust holds the reply's receiver, unread, to
// the end of the test).
func groupDStartWorkspacePush(t *testing.T, host TurnReviewHost, session string) {
	t.Helper()
	startReply, _ := sessionruntime.NewOneshot[Result[any]]()
	if err := host.Events.Send(HostEventStartPush{SessionID: session, Scope: ReviewScopeWorkspace{}, Reply: startReply}); err != nil {
		t.Fatalf("the host takes the review request: %v", err)
	}
}

// groupDConfirm is `host.confirm_review_open(&session)` in the background; the
// returned channel closes when it returns.
func groupDConfirm(t *testing.T, host TurnReviewHost, session string) <-chan struct{} {
	confirmed := make(chan struct{})
	go func() {
		defer close(confirmed)
		host.ConfirmReviewOpen(t.Context(), session)
	}()
	return confirmed
}

// Review 1's close can still be in flight when Review 2 opens. The host is
// the one serialized publisher, so the confirmation waits through the close
// and resolves only after `SetReviewOpen(true)` commits.
func TestConfirmReviewOpenWaitsThroughAnInFlightClose(t *testing.T) {
	session := testSessionID("confirm-open-fifo")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	host := SpawnIn(manager.control, armed(), environment)
	groupDRestoreAndObserve(t, host, session)

	// Review 1 opens; its preparation is held so the review stays open work.
	groupDStartWorkspacePush(t, host, session)
	opened, openedReply := manager.nextReviewOpenWhilePreparing()
	if !opened {
		t.Fatal("the first publication opens the review")
	}
	groupDSubmitAnswer(t, openedReply, submitOK())

	// Review 1 closes while the host is publishing `false`; hold that RPC.
	if err := host.Resolve(testContext(t), session, core.ResolutionCancelled); err != nil {
		t.Fatalf("cancel review 1: %v", err)
	}
	groupDHasNoOpenReview(t, host, session, "review 1 ends")
	closing, closingReply := manager.nextReviewOpenWhilePreparing()
	if closing {
		t.Fatal("the close is published first")
	}

	// Review 2 opens while `false` is unanswered.
	groupDStartWorkspacePush(t, host, session)
	confirming := groupDConfirm(t, host, session)
	if !groupDQuiet(confirming, 200*time.Millisecond) {
		t.Fatal("the confirmation must wait for the in-flight close")
	}

	// The close commits, and the host dispatches the open next.
	groupDSubmitAnswer(t, closingReply, submitOK())
	opened, openedReply = manager.nextReviewOpenWhilePreparing()
	if !opened {
		t.Fatal("the open is published after the close")
	}
	if !groupDQuiet(confirming, 200*time.Millisecond) {
		t.Fatal("the confirmation must wait for the open to commit")
	}
	groupDSubmitAnswer(t, openedReply, submitOK())
	select {
	case <-confirming:
	case <-time.After(testWait):
		t.Fatal("the confirmation resolves after the open commits")
	}

	// The worker holds the open review now, so a second confirmation is
	// immediate and publishes nothing.
	attempts := len(manager.reviewOpenAttempts)
	again := groupDConfirm(t, host, session)
	select {
	case <-again:
	case <-time.After(time.Second):
		t.Fatal("an already-open review confirms immediately")
	}
	if got := len(manager.reviewOpenAttempts); got != attempts {
		t.Fatalf("review open attempts = %d, want %d", got, attempts)
	}
	groupDShutdown(t, host)
}

// A removed session's publication entry is pruned, but not while one of its
// publications is still in flight; the next retain after it finishes drops it.
func TestRetainSessionsPrunesIdleReviewOpenState(t *testing.T) {
	session := testSessionID("reviewopen-retain")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	host := SpawnIn(manager.control, armed(), environment)
	groupDRestoreAndObserve(t, host, session)
	if got := reviewOpenSessions(t, host); !slices.Equal(got, []string{session}) {
		t.Fatalf("review open sessions = %v, want [%s]", got, session)
	}

	// Hold a publication in flight, then remove the session from the live set.
	groupDStartWorkspacePush(t, host, session)
	opened, openedReply := manager.nextReviewOpenWhilePreparing()
	if !opened {
		t.Fatal("the first publication opens the review")
	}
	host.RetainSessions(map[string]struct{}{})
	if got := reviewOpenSessions(t, host); !slices.Equal(got, []string{session}) {
		t.Fatalf("an in-flight publication keeps its entry: review open sessions = %v, want [%s]", got, session)
	}

	groupDSubmitAnswer(t, openedReply, submitOK())
	for range 100 {
		host.RetainSessions(map[string]struct{}{})
		if len(reviewOpenSessions(t, host)) == 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := reviewOpenSessions(t, host); len(got) != 0 {
		t.Fatalf("the entry is pruned once its publication finishes: review open sessions = %v", got)
	}
	groupDShutdown(t, host)
}

// A failed `SetReviewOpen(true)` must not release a `RequestReview` caller
// early: the caller waits until a view-driven retry actually commits.
func TestConfirmReviewOpenWaitsAfterAFailedOpenUntilAViewRetries(t *testing.T) {
	session := testSessionID("confirm-open-failed")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	host := SpawnIn(manager.control, armed(), environment)
	groupDRestoreAndObserve(t, host, session)

	groupDStartWorkspacePush(t, host, session)
	opened, openedReply := manager.nextReviewOpenWhilePreparing()
	if !opened {
		t.Fatal("the first publication opens the review")
	}

	confirmReply, confirmed := sessionruntime.NewOneshot[struct{}]()
	if err := host.Events.Send(HostEventConfirmReviewOpen{SessionID: session, Reply: confirmReply}); err != nil {
		t.Fatalf("the host takes the confirmation: %v", err)
	}
	groupDSubmitAnswer(t, openedReply, sessionruntime.ClientSubmitReply{Failure: &client.SubmitFailure{Message: "worker unreachable"}})
	if !groupDQuiet(confirmed.Ready(), 300*time.Millisecond) {
		t.Fatal("a failed open must not release RequestReview")
	}

	// Only a view retries, and the caller is released only once `true`
	// commits.
	idle := groupDIdleView(t, session)
	host.Observe(session, &idle)
	retried, retriedReply := manager.nextReviewOpenWhilePreparing()
	if !retried {
		t.Fatal("a view retries the open")
	}
	if !groupDQuiet(confirmed.Ready(), 200*time.Millisecond) {
		t.Fatal("the retry must commit before RequestReview completes")
	}
	groupDSubmitAnswer(t, retriedReply, submitOK())
	select {
	case <-confirmed.Ready():
	case <-time.After(testWait):
		t.Fatal("the confirmation resolves after the open commits")
	}
	if _, err := confirmed.Recv(testContext(t)); err != nil {
		t.Fatalf("the confirmation is answered, not dropped: %v", err)
	}
	groupDShutdown(t, host)
}

// A review cancelled while its worker is unreachable must unblock the
// waiting `RequestReview` caller rather than hang it forever.
func TestConfirmReviewOpenUnblocksWhenTheReviewIsCancelled(t *testing.T) {
	session := testSessionID("confirm-open-cancel")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	host := SpawnIn(manager.control, armed(), environment)
	groupDRestoreAndObserve(t, host, session)

	groupDStartWorkspacePush(t, host, session)
	opened, openedReply := manager.nextReviewOpenWhilePreparing()
	if !opened {
		t.Fatal("the first publication opens the review")
	}
	confirmReply, confirmed := sessionruntime.NewOneshot[struct{}]()
	if err := host.Events.Send(HostEventConfirmReviewOpen{SessionID: session, Reply: confirmReply}); err != nil {
		t.Fatalf("the host takes the confirmation: %v", err)
	}
	groupDSubmitAnswer(t, openedReply, sessionruntime.ClientSubmitReply{Failure: &client.SubmitFailure{Message: "worker unreachable"}})
	if !groupDQuiet(confirmed.Ready(), 200*time.Millisecond) {
		t.Fatal("a failed open must not release RequestReview")
	}

	if err := host.Resolve(testContext(t), session, core.ResolutionCancelled); err != nil {
		t.Fatalf("cancel the review: %v", err)
	}
	select {
	case <-confirmed.Ready():
	case <-time.After(testWait):
		t.Fatal("cancelling the review unblocks the caller")
	}
	if _, err := confirmed.Recv(testContext(t)); err != nil {
		t.Fatalf("the caller is answered, not dropped: %v", err)
	}
	groupDShutdown(t, host)
}
