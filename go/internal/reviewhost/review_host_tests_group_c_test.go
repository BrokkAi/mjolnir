// Port of the tests of mj-review-host/src/review_host/tests.rs from
// `push_path_reaches_capture_and_old_worker_refuses_it` through
// `explicit_commit_review_refuses_unsupported_workers` (lines 3938 to 5723),
// with the helpers open_push, open_commit_review, open_commit_review_with_delta
// and finish_override_worker_actions* that the later tests share.
//
// A Rust `mj_core::runtime::spawn(async move {..})` joined with `.await`
// becomes a goroutine whose result arrives on a channel; the
// `tokio::time::timeout(5 s, loop { .. yield_now })` loops become the 1 ms
// polls of waitUntil and groupCServe.

package reviewhost

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/review"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// groupCMustSend is Rust's `reply.send(value).unwrap()`: the receiver must
// still be waiting.
func groupCMustSend[T any](t *testing.T, sender *async.OneshotSender[T], value T) {
	t.Helper()
	if !sender.Send(value) {
		t.Fatal("the reply is delivered: its receiver is gone")
	}
}

// groupCShutdown is Rust's `host.shutdown().await.unwrap()`.
func groupCShutdown(t *testing.T, host TurnReviewHost) {
	t.Helper()
	if err := host.Shutdown(testContext(t)); err != nil {
		t.Fatalf("the host shuts down: %v", err)
	}
}

// groupCViewAt is a view in execution whose worker speaks relay protocol
// version. Each call builds a fresh view, so a view published earlier is never
// edited through a shared snapshot (Rust edits a clone).
func groupCViewAt(t *testing.T, session string, execution core.MaterializedExecutionState, version uint32) client.ManagedSessionView {
	t.Helper()
	shown := view(t, session, execution)
	shown.Snapshot.Operational.Mut().RelayProtocolVersion = &version
	return shown
}

// groupCPublish publishes shown for session (`publisher.publish(..).await.unwrap()`).
func groupCPublish(t *testing.T, manager *fakeManager, session string, shown client.ManagedSessionView) {
	t.Helper()
	if err := manager.publisher.Publish(testContext(t), session, shown); err != nil {
		t.Fatalf("publish the view: %v", err)
	}
}

// groupCRefusal is the text of a StartRefusal (`unwrap_err().0`); any other
// error, or none, fails the test.
func groupCRefusal(t *testing.T, err error) string {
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

// groupCRefused is the refusal of a request that ran in the background.
func groupCRefused(t *testing.T, result pushOutcome) string {
	t.Helper()
	if result.err == nil {
		t.Fatalf("the request is refused, but it succeeded with %v", result.value)
	}
	return groupCRefusal(t, result.err)
}

// groupCAccepted is the answer of a request that ran in the background
// (`unwrap().unwrap()`).
func groupCAccepted(t *testing.T, result pushOutcome) any {
	t.Helper()
	if result.err != nil {
		t.Fatalf("the request is accepted: %v", result.err)
	}
	return result.value
}

// groupCIndex is serde_json's `value["a"][0]["b"]`: a key of an object or an
// index of an array, and null for anything absent.
func groupCIndex(value any, path ...any) any {
	for _, step := range path {
		switch step := step.(type) {
		case string:
			object, isObject := value.(jsonvalue.Object)
			if !isObject {
				return nil
			}
			value, _ = object.Get(step)
		case int:
			array, isArray := value.([]any)
			if !isArray || step >= len(array) {
				return nil
			}
			value = array[step]
		default:
			panic(fmt.Sprintf("a JSON path step is a key or an index, not %T", step))
		}
	}
	return value
}

// groupCExpectJSON is `assert_eq!(value[..], expected)`.
func groupCExpectJSON(t *testing.T, what string, got, expected any) {
	t.Helper()
	if !jsonvalue.Equal(got, expected) {
		gotText, _ := jsonvalue.Marshal(got)
		expectedText, _ := jsonvalue.Marshal(expected)
		t.Fatalf("%s is %s, want %s", what, gotText, expectedText)
	}
}

// groupCMessage is `reply["message"].as_str().unwrap()`.
func groupCMessage(t *testing.T, answer any) string {
	t.Helper()
	message, isText := groupCIndex(answer, "message").(string)
	if !isText {
		t.Fatalf("the answer carries a message: %v", answer)
	}
	return message
}

// groupCRustLines is Rust's `str::lines()`: split at "\n", a final empty line
// dropped, a "\r" before each "\n" dropped.
func groupCRustLines(text string) []string {
	if text == "" {
		return nil
	}
	lines := strings.Split(text, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	for index, line := range lines {
		lines[index] = strings.TrimSuffix(line, "\r")
	}
	return lines
}

// groupCBegin is a spawned `host.begin_push(&session, scope)`.
func groupCBegin(t *testing.T, host TurnReviewHost, session string, scope ReviewScope) <-chan pushOutcome {
	t.Helper()
	done := make(chan pushOutcome, 1)
	go func() {
		value, err := host.BeginPush(t.Context(), session, scope)
		done <- pushOutcome{value, err}
	}()
	return done
}

// groupCOverride is a spawned `host.override_push(&session, None, overrides)`.
func groupCOverride(t *testing.T, host TurnReviewHost, session string, overrides []core.ReviewOverride) <-chan pushOutcome {
	t.Helper()
	done := make(chan pushOutcome, 1)
	go func() {
		value, err := host.OverridePush(t.Context(), session, nil, overrides)
		done <- pushOutcome{value, err}
	}()
	return done
}

// groupCSetBase is a spawned `host.set_push_base(&session, commit, path)`.
func groupCSetBase(t *testing.T, host TurnReviewHost, session, commit string, path *string) <-chan pushOutcome {
	t.Helper()
	done := make(chan pushOutcome, 1)
	go func() {
		value, err := host.SetPushBase(t.Context(), session, commit, path)
		done <- pushOutcome{value, err}
	}()
	return done
}

// groupCFinished reports whether a spawned request has already answered
// (Rust's `JoinHandle::is_finished`); the answer stays on the channel.
func groupCFinished(done <-chan pushOutcome) bool { return len(done) > 0 }

// groupCNextCapture is the next capture the worker is asked for, whatever
// repositories it names.
func groupCNextCapture(manager *fakeManager) (client.ReviewerActionCaptureDelta, reviewerReply) {
	_, action, reply := manager.nextReviewer(func(_ *string, action client.ReviewerAction) bool {
		_, isCapture := action.(client.ReviewerActionCaptureDelta)
		return isCapture
	})
	return action.(client.ReviewerActionCaptureDelta), reply
}

// groupCWaitFor polls condition until it holds, failing after limit (Rust's
// `tokio::time::timeout(limit, loop { .. yield_now })`).
func groupCWaitFor(t *testing.T, what string, limit time.Duration, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(limit)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting: %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

// groupCServe answers the host's requests while keepGoing holds, re-checking
// it between requests (Rust's `while .. { select! { yield_now, next_non_review_open } }`
// inside a five second timeout).
func groupCServe(t *testing.T, manager *fakeManager, what string, keepGoing func() bool, handle func(request sessionruntime.RemoteSessionRequest)) {
	t.Helper()
	deadline := time.Now().Add(testWait)
	for keepGoing() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out serving the host's requests: %s", what)
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Millisecond)
		request, arrived := manager.nextNonReviewOpen(ctx)
		cancel()
		if arrived {
			handle(request)
		}
	}
}

// groupCRecordedTrees asserts the tree pair a record action holds for root
// (Rust indexes the map, which panics when the root is absent).
func groupCRecordedTrees(t *testing.T, trees map[string][2]string, root string) {
	t.Helper()
	pair, recorded := trees[root]
	if !recorded {
		t.Fatalf("the trees %v name %s", trees, root)
	}
	if pair != [2]string{"newtree", "bbbbbbb456"} {
		t.Fatalf("the trees of %s are %v, want [newtree bbbbbbb456]", root, pair)
	}
}

// groupCRepoDelta is a captured change of one repository with the file `a` changed
// the way open_commit_review's default delta has it.
func groupCRepoDelta(root string) core.RepoDelta {
	base, head, kind, baseline := "aaaaaaa123", "bbbbbbb456", "merge base with main", "base"
	return core.RepoDelta{
		Root:         root,
		BaseCommit:   &base,
		HeadCommit:   &head,
		BaseKind:     &kind,
		BaselineTree: &baseline,
		CurrentTree:  "newtree",
		Patch:        "diff --git a/a b/a\n@@\n+one\n",
		Files:        []core.FileLineChange{{Path: "a", Insertions: 1}},
	}
}

func openPush(t *testing.T, manager *fakeManager, host TurnReviewHost, environment *fakeEnvironment) string {
	t.Helper()
	return openCommitReview(t, manager, host, environment, false)
}

func openCommitReview(t *testing.T, manager *fakeManager, host TurnReviewHost, environment *fakeEnvironment, manual bool) string {
	t.Helper()
	return openCommitReviewWithDelta(t, manager, host, environment, manual, nil)
}

// openCommitReviewWithDelta opens a review of the delta (a default change of
// /workspace/app when nil) the way a push or, with manual, a person's start
// does, and returns its reviewer child once it started.
func openCommitReviewWithDelta(t *testing.T, manager *fakeManager, host TurnReviewHost, environment *fakeEnvironment, manual bool, delta *core.RepoDelta) string {
	t.Helper()
	running := groupCViewAt(t, manager.session, core.MaterializedExecutionStateRunning{StartedAtMs: 1}, 43)
	texts := []string{"Keep the public API stable", "Fix the retry behavior"}
	transcript := make([]*core.TranscriptItem, len(texts))
	for index, text := range texts {
		content, err := json.Marshal(map[string]string{"type": "text", "text": text})
		if err != nil {
			t.Fatalf("encode the user message: %v", err)
		}
		ordinal := uint64(index) + 1
		transcript[index] = &core.TranscriptItem{
			StableID:                  fmt.Sprintf("user:%d", index),
			Position:                  ordinal,
			LatestContentEventOrdinal: &ordinal,
			CreatedAtMs:               0,
			LastChangedAtMs:           0,
			Body:                      core.TranscriptBodyUser{Content: []json.RawMessage{content}},
		}
	}
	running.Snapshot.Materialized.Transcript = transcript
	groupCPublish(t, manager, manager.session, running)
	session := manager.session
	done := make(chan pushOutcome, 1)
	go func() {
		if manual {
			err := host.Start(t.Context(), session)
			if err != nil {
				done <- pushOutcome{err: err}
				return
			}
			done <- pushOutcome{value: jsonvalue.Object{{Key: "accepted", Value: true}}}
			return
		}
		value, err := host.BeginPush(t.Context(), session, ReviewScopeWorkingDirectory{})
		done <- pushOutcome{value, err}
	}()
	_, reply := groupCNextCapture(manager)
	changed := groupCRepoDelta("/workspace/app")
	if delta != nil {
		changed = *delta
	}
	groupCMustSend(t, reply, accepted(client.ReviewerOutcomeDelta{Repositories: []core.RepoDelta{changed}}))
	answer := groupCAccepted(t, awaitPush(t, done))
	groupCExpectJSON(t, `answer["accepted"]`, groupCIndex(answer, "accepted"), true)
	if !manual {
		groupCExpectJSON(t, `answer["repositories"][0]["base_commit"]`, groupCIndex(answer, "repositories", 0, "base_commit"), "aaaaaaa123")
		groupCExpectJSON(t, `answer["repositories"][0]["head_commit"]`, groupCIndex(answer, "repositories", 0, "head_commit"), "bbbbbbb456")
		groupCExpectJSON(t, `answer["repositories"][0]["base_kind"]`, groupCIndex(answer, "repositories", 0, "base_kind"), "merge base with main")
		groupCExpectJSON(t, `answer["repositories"][0]["changed_file_count"]`, groupCIndex(answer, "repositories", 0, "changed_file_count"), uint64(1))
	}
	return waitForChild(t, environment, host, manager.session)
}

func TestPushPathReachesCaptureAndOldWorkerRefusesIt(t *testing.T) {
	session := testSessionID("pushworktree")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	host := fastReviewHost(manager.control, pushConfig(), environment)
	groupCPublish(t, manager, session, groupCViewAt(t, session, core.MaterializedExecutionStateRunning{StartedAtMs: 1}, 48))
	_, err := host.BeginPush(testContext(t), session, ReviewScopePaths{Paths: []string{"../linked"}})
	if refusal := groupCRefusal(t, err); !strings.Contains(refusal, "predates worktree review") {
		t.Fatalf("the old worker is refused with %q", refusal)
	}
	groupCPublish(t, manager, session, groupCViewAt(t, session, core.MaterializedExecutionStateRunning{StartedAtMs: 1}, 49))
	request := groupCBegin(t, host, session, ReviewScopePaths{Paths: []string{"../linked"}})
	_, action, reply := manager.nextReviewer(func(_ *string, action client.ReviewerAction) bool {
		_, isCapture := action.(client.ReviewerActionCaptureDelta)
		return isCapture
	})
	capture, isCapture := action.(client.ReviewerActionCaptureDelta)
	if !isCapture || capture.Repositories == nil || !slices.Equal(*capture.Repositories, []string{"../linked"}) {
		t.Fatalf("the capture names ../linked, got %+v", action)
	}
	base, head := "aaaaaaa123", "bbbbbbb456"
	groupCMustSend(t, reply, accepted(client.ReviewerOutcomeDelta{Repositories: []core.RepoDelta{{
		Root:        "/workspace/linked",
		BaseCommit:  &base,
		HeadCommit:  &head,
		CurrentTree: "newtree",
		Patch:       "diff --git a/a b/a\n@@\n+one\n",
		Files:       []core.FileLineChange{{Path: "a", Insertions: 1}},
	}}}))
	groupCAccepted(t, awaitPush(t, request))
	_ = waitForChild(t, environment, host, session)
	directories := environment.workingDirectories()
	if len(directories) != 1 || directories[0] == nil || *directories[0] != "/workspace/linked" {
		t.Fatalf("the child works in /workspace/linked, got %v", directories)
	}
	groupCShutdown(t, host)
}

// A request from a session whose review is off is accepted without choosing
// reviewers, and the pushed tree is recorded so an already-installed gate
// does not block the push.
func TestAReviewRequestWithReviewOffRecordsTheTreeAndChoosesNoReviewer(t *testing.T) {
	session := testSessionID("reviewoff")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	off := func(string) core.ReviewConfig { return core.ReviewConfig{} }
	host := fastReviewHost(manager.control, off, environment)
	groupCPublish(t, manager, session, groupCViewAt(t, session, core.MaterializedExecutionStateRunning{StartedAtMs: 1}, core.RelayReviewBaseProtocol))
	request := groupCBegin(t, host, session, ReviewScopeWorkingDirectory{})
	_, reply := groupCNextCapture(manager)
	base, head := "aaaaaaa123", "bbbbbbb456"
	groupCMustSend(t, reply, accepted(client.ReviewerOutcomeDelta{Repositories: []core.RepoDelta{{
		Root:        "/workspace/repo",
		BaseCommit:  &base,
		HeadCommit:  &head,
		CurrentTree: "newtree",
	}}}))
	_, action, reply := manager.nextReviewer(func(_ *string, action client.ReviewerAction) bool {
		_, isOverridden := action.(client.ReviewerActionRecordOverridden)
		return isOverridden
	})
	overridden := action.(client.ReviewerActionRecordOverridden)
	pair, recorded := overridden.Trees["/workspace/repo"]
	if !recorded || pair != [2]string{"newtree", "bbbbbbb456"} {
		t.Fatalf("the overridden trees name /workspace/repo at newtree, got %v", overridden.Trees)
	}
	groupCMustSend(t, reply, accepted(client.ReviewerOutcomeBaselineAdvanced{}))
	answer := groupCAccepted(t, awaitPush(t, request))
	groupCExpectJSON(t, `accepted["accepted"]`, groupCIndex(answer, "accepted"), true)
	groupCExpectJSON(t, `accepted["review"]`, groupCIndex(answer, "review"), "off")
	if children := environment.childList(); len(children) != 0 {
		t.Fatalf("no reviewer child is registered, got %v", children)
	}
	groupCShutdown(t, host)
}

// reviewOffWithReviewers is a session that chose Off while `[review]` names a
// reviewer.
func reviewOffWithReviewers(string) core.ReviewConfig {
	return core.ReviewConfig{Reviewers: []core.SubagentChoice{{Model: "test-reviewer"}}}.ForSession(core.SessionReviewOff{})
}

// groupCStart is a person's `host.start(&session)` in the background.
func groupCStart(t *testing.T, host TurnReviewHost, session string) <-chan pushOutcome {
	t.Helper()
	done := make(chan pushOutcome, 1)
	go func() { done <- pushOutcome{err: host.Start(t.Context(), session)} }()
	return done
}

// A person who starts a review while review before push is off gets one, and
// its trees may be pushed only because a reviewer approved them (#2454).
func TestAPersonsReviewWithReviewOffRunsTheConfiguredReviewers(t *testing.T) {
	session := testSessionID("startoffruns")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	host := fastReviewHost(manager.control, reviewOffWithReviewers, environment)
	publishRunning(t, manager)
	request := groupCStart(t, host, session)
	_, reply := groupCNextCapture(manager)
	groupCMustSend(t, reply, deltaReply([]string{"/workspace/app"}, "newtree"))
	groupCAccepted(t, awaitPush(t, request))
	child := waitForChild(t, environment, host, session)
	if next := manager.tryNext(20 * time.Millisecond); next != nil {
		t.Fatalf("nothing is recorded before the verdict, got %T", next)
	}
	if recorded := settleReview(t, manager, host, environment, session, child, "No findings."); !slices.Equal(recorded, []string{"/workspace/app"}) {
		t.Fatalf("the clean verdict records /workspace/app, got %v", recorded)
	}
	groupCShutdown(t, host)
}

// Without reviewers a person's review is refused with the reason, and the
// trees nobody reviewed are not recorded as allowed to push (#2454).
func TestAPersonsReviewWithoutReviewersIsRefusedAndRecordsNothing(t *testing.T) {
	session := testSessionID("startoffnone")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	environment.refuseNextResolve("No reviewers are configured")
	host := fastReviewHost(manager.control, func(string) core.ReviewConfig { return core.ReviewConfig{} }, environment)
	publishRunning(t, manager)
	request := groupCStart(t, host, session)
	_, reply := groupCNextCapture(manager)
	groupCMustSend(t, reply, deltaReply([]string{"/workspace/app"}, "newtree"))
	if next := manager.tryNext(50 * time.Millisecond); next != nil {
		t.Fatalf("a refused review records nothing, got %T", next)
	}
	if refusal := groupCRefused(t, awaitPush(t, request)); refusal != "No reviewers are configured" {
		t.Fatalf("the refusal names the missing reviewers, got %q", refusal)
	}
	groupCShutdown(t, host)
}

// A person's review whose capture went stale is captured again and still runs
// while review before push is off (#2454).
func TestAPersonsReviewWithReviewOffIsCapturedAgainAfterABaseMoves(t *testing.T) {
	session := testSessionID("startoffstale")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	host := fastReviewHost(manager.control, reviewOffWithReviewers, environment)
	publishRunning(t, manager)
	stale := groupCStart(t, host, session)
	_, staleReply := groupCNextCapture(manager)
	first := groupCStart(t, host, session)
	_, firstReply := groupCNextCapture(manager)
	groupCMustSend(t, firstReply, deltaReply([]string{"/workspace/app"}, "tree-1"))
	groupCAccepted(t, awaitPush(t, first))
	child := childrenByRoot(t, environment, 1)["/workspace/app"]
	settleReview(t, manager, host, environment, session, child, "No findings.")
	waitForViews(t, host, session, 1) // only the stale request's placeholder
	groupCMustSend(t, staleReply, deltaReply([]string{"/workspace/app"}, "tree-old"))
	_, again := groupCNextCapture(manager)
	groupCMustSend(t, again, deltaReply([]string{"/workspace/app"}, "tree-new"))
	groupCAccepted(t, awaitPush(t, stale))
	childrenByRoot(t, environment, 1)
	if deltas := environment.storedState().OpenReviews[0].ActiveGroup.Driver.Deltas; len(deltas) != 1 || deltas[0].CurrentTree != "tree-new" {
		t.Fatalf("deltas = %+v, want the capture taken again at tree-new", deltas)
	}
	groupCShutdown(t, host)
}

// The saved verdict says whether the agent can use the review tools, and
// `override_review` is refused in exactly the sessions told not to use it. The
// tools need review before push on now and a harness launched with them, so a
// session launched with review off and a child in its parent's workspace lack
// them while the setting says push (#2497).
func TestAFindingsVerdictSaysWhetherTheAgentCanUseTheReviewTools(t *testing.T) {
	given, withheld := true, false
	for _, test := range []struct {
		name     string
		config   ReviewConfigSource
		reported *bool
		usable   bool
	}{
		{"push-given", pushConfig(), &given, true},
		{"push-withheld", pushConfig(), &withheld, false},
		{"push-unreported", pushConfig(), nil, true},
		{"off-given", reviewOffWithReviewers, &given, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			session := testSessionID("tools" + test.name)
			manager := newFakeManager(t, session)
			environment := newFakeEnvironment()
			host := fastReviewHost(manager.control, test.config, environment)
			shown := view(t, session, core.MaterializedExecutionStateRunning{StartedAtMs: 1})
			shown.Snapshot.Operational.Mut().ReviewTools = test.reported
			groupCPublish(t, manager, session, shown)
			host.Observe(session, &shown)
			request := groupCStart(t, host, session)
			_, reply := groupCNextCapture(manager)
			groupCMustSend(t, reply, deltaReply([]string{"/workspace/app"}, "newtree"))
			groupCAccepted(t, awaitPush(t, request))
			settleReview(t, manager, host, environment, session, waitForChild(t, environment, host, session), "a finding")
			saved := environment.mailboxEvents()
			if len(saved) != 1 {
				t.Fatalf("%d saved messages, want the verdict", len(saved))
			}
			if unavailable := saved[0].Body.(core.MailboxEventBodyReviewVerdict).ReviewToolsUnavailable; unavailable == test.usable {
				t.Fatalf("the verdict says the tools are unavailable = %v, want %v", unavailable, !test.usable)
			}
			if !test.usable {
				override := groupCOverride(t, host, session, []core.ReviewOverride{{Finding: "a finding", Reason: "not a defect"}})
				groupCRefused(t, awaitPush(t, override))
			}
			groupCShutdown(t, host)
		})
	}
}

// Hard-won: 5dde3143c: child registration refusal was acknowledged as a started review.
func TestReviewStartsReportChildRegistrationRefusalToTheirCallers(t *testing.T) {
	for _, push := range []bool{false, true} {
		session := testSessionID("pushlaunchrefusal")
		manager := newFakeManager(t, session)
		environment := newFakeEnvironment()
		environment.mu.Lock()
		environment.registerError = strPtr("review child registration refused")
		environment.mu.Unlock()
		config := armed()
		if push {
			config = pushConfig()
		}
		host := fastReviewHost(manager.control, config, environment)
		execution := core.MaterializedExecutionState(core.MaterializedExecutionStateIdle{})
		if push {
			execution = core.MaterializedExecutionStateRunning{StartedAtMs: 1}
		}
		groupCPublish(t, manager, manager.session, groupCViewAt(t, manager.session, execution, 43))
		idle := view(t, manager.session, core.MaterializedExecutionStateIdle{})
		host.Observe(manager.session, &idle)
		done := make(chan error, 1)
		go func() {
			if push {
				_, err := host.BeginPush(t.Context(), manager.session, ReviewScopeWorkingDirectory{})
				done <- err
				return
			}
			done <- host.Start(t.Context(), manager.session)
		}()
		_, action, reply := manager.nextReviewer(func(_ *string, action client.ReviewerAction) bool {
			_, isCapture := action.(client.ReviewerActionCaptureDelta)
			return isCapture
		})
		if capture, isCapture := action.(client.ReviewerActionCaptureDelta); !isCapture || capture.Repositories != nil || capture.DefaultBase {
			t.Fatalf("push=%v: the capture names every repository, got %+v", push, action)
		}
		changed := groupCRepoDelta("/workspace/app")
		groupCMustSend(t, reply, accepted(client.ReviewerOutcomeDelta{Repositories: []core.RepoDelta{changed}}))
		select {
		case err := <-done:
			if refusal := groupCRefusal(t, err); !strings.Contains(refusal, "review child registration refused") {
				t.Fatalf("push=%v: the caller is told the child registration was refused, got %q", push, refusal)
			}
		case <-time.After(testWait):
			t.Fatalf("push=%v: the request is answered", push)
		}
		groupCShutdown(t, host)
	}
}

// Hard-won: #1448: push verdict delivery discarded registrations before closing their workers.
// Hard-won: CI run 47450314293: clean completion without a notice left the test waiting.
func TestEmptyPushDeltaRecordsCleanTreeWithoutAReviewer(t *testing.T) {
	session := testSessionID("emptypush000")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	environment.resolveHangs.Store(true)
	host := fastReviewHost(manager.control, pushConfig(), environment)
	groupCPublish(t, manager, session, groupCViewAt(t, session, core.MaterializedExecutionStateRunning{StartedAtMs: 1}, 43))
	request := groupCBegin(t, host, session, ReviewScopeWorkingDirectory{})
	_, reply := groupCNextCapture(manager)
	unchanged := pushDelta("/workspace/app", "newtree")
	unchanged.BaselineTree = strPtr("newtree")
	groupCMustSend(t, reply, accepted(client.ReviewerOutcomeDelta{Repositories: []core.RepoDelta{unchanged}}))
	groupCExpectJSON(t, `request["accepted"]`, groupCIndex(groupCAccepted(t, awaitPush(t, request)), "accepted"), true)
	recorded := false
	groupCServe(t, manager, "the empty push resolves", func() bool {
		_, shown := host.View(session)
		return shown
	}, func(request sessionruntime.RemoteSessionRequest) {
		switch request := request.(type) {
		case sessionruntime.RemoteSessionRequestReviewer:
			action, isRecorded := request.Action.(client.ReviewerActionRecordReviewed)
			if !isRecorded {
				t.Fatalf("unexpected reviewer action %+v", request.Action)
			}
			groupCRecordedTrees(t, action.Trees, "/workspace/app")
			recorded = true
			groupCMustSend(t, request.Reply, answerFor(request.Action))
		case sessionruntime.RemoteSessionRequestSubmit:
			if _, isNotice := request.Command.(core.RelayCommandRecordNotice); !isNotice {
				t.Fatalf("expected a notice, got %T", request.Command)
			}
			groupCMustSend(t, request.Reply, submitOK())
		default:
			t.Fatalf("unexpected request %T", request)
		}
	})
	if !recorded {
		t.Fatal("the clean tree is recorded as reviewed")
	}
	if extra := manager.tryNext(20 * time.Millisecond); extra != nil {
		t.Fatalf("no further request, got %T", extra)
	}
	if children := environment.childList(); len(children) != 0 {
		t.Fatalf("no reviewer child is registered, got %v", children)
	}
	mailbox := environment.mailboxEvents()
	if len(mailbox) != 1 {
		t.Fatalf("one verdict is delivered, got %d", len(mailbox))
	}
	if rendered := core.RenderMailboxEvent(&mailbox[0]); !strings.HasPrefix(rendered, "Review clean for commits") {
		t.Fatalf("the verdict renders as a clean review, got %q", rendered)
	}
	groupCShutdown(t, host)
}

func TestStackedEmptyPushDeltaRecordsScopedReceipt(t *testing.T) {
	session := testSessionID("stackempty00")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	environment.resolveHangs.Store(true)
	host := fastReviewHost(manager.control, pushConfig(), environment)
	groupCPublish(t, manager, session, groupCViewAt(t, session, core.MaterializedExecutionStateRunning{StartedAtMs: 1}, core.RelayStackedReviewProtocol))
	done := make(chan pushOutcome, 1)
	go func() {
		value, err := host.BeginPushWithBase(t.Context(), session, ReviewScopeWorkingDirectory{}, false)
		done <- pushOutcome{value, err}
	}()
	_, reply := groupCNextCapture(manager)
	stacked := strings.Repeat("a", 40)
	unchanged := pushDelta("/workspace/app", "newtree")
	unchanged.Stacked = &stacked
	unchanged.BaselineTree = strPtr("newtree")
	groupCMustSend(t, reply, accepted(client.ReviewerOutcomeDelta{Repositories: []core.RepoDelta{unchanged}}))
	groupCExpectJSON(t, `request["accepted"]`, groupCIndex(groupCAccepted(t, awaitPush(t, done)), "accepted"), true)
	recorded := false
	groupCServe(t, manager, "the empty push resolves", func() bool {
		_, shown := host.View(session)
		return shown
	}, func(request sessionruntime.RemoteSessionRequest) {
		switch request := request.(type) {
		case sessionruntime.RemoteSessionRequestReviewer:
			action, isRecorded := request.Action.(client.ReviewerActionRecordReviewed)
			if !isRecorded {
				t.Fatalf("unexpected reviewer action %+v", request.Action)
			}
			if !maps.Equal(action.Stacked, map[string]string{"/workspace/app": stacked}) {
				t.Fatalf("stacked = %v", action.Stacked)
			}
			groupCRecordedTrees(t, action.Trees, "/workspace/app")
			recorded = true
			groupCMustSend(t, request.Reply, answerFor(request.Action))
		case sessionruntime.RemoteSessionRequestSubmit:
			if _, isNotice := request.Command.(core.RelayCommandRecordNotice); !isNotice {
				t.Fatalf("expected a notice, got %T", request.Command)
			}
			groupCMustSend(t, request.Reply, submitOK())
		default:
			t.Fatalf("unexpected request %T", request)
		}
	})
	if !recorded {
		t.Fatal("the clean tree is recorded as reviewed")
	}
	if extra := manager.tryNext(20 * time.Millisecond); extra != nil {
		t.Fatalf("no further request, got %T", extra)
	}
	if children := environment.childList(); len(children) != 0 {
		t.Fatalf("no reviewer child is registered, got %v", children)
	}
	mailbox := environment.mailboxEvents()
	if len(mailbox) != 1 {
		t.Fatalf("one verdict is delivered, got %d", len(mailbox))
	}
	if rendered := core.RenderMailboxEvent(&mailbox[0]); !strings.HasPrefix(rendered, "Review clean for commits") {
		t.Fatalf("the verdict renders as a clean review, got %q", rendered)
	}
	groupCShutdown(t, host)
}

// Hard-won: CI run 47450314293: clean completion without a notice left the test waiting.
func TestOldGitPushDeltaRecordsWarningAndCleanTreeWithoutReviewer(t *testing.T) {
	session := testSessionID("oldgitpush00")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	environment.resolveHangs.Store(true)
	host := fastReviewHost(manager.control, pushConfig(), environment)
	groupCPublish(t, manager, session, groupCViewAt(t, session, core.MaterializedExecutionStateRunning{StartedAtMs: 1}, 43))
	request := groupCBegin(t, host, session, ReviewScopeWorkingDirectory{})
	_, reply := groupCNextCapture(manager)
	unchanged := pushDelta("/workspace/app", "newtree")
	unchanged.BaselineTree = strPtr("newtree")
	unchanged.PushReviewWarning = strPtr("Pushed without review: Git 2.34.1 in /workspace/app is older than 2.39.5. Upgrade Git to review merged work.")
	groupCMustSend(t, reply, accepted(client.ReviewerOutcomeDelta{Repositories: []core.RepoDelta{unchanged}}))
	groupCExpectJSON(t, `request["accepted"]`, groupCIndex(groupCAccepted(t, awaitPush(t, request)), "accepted"), true)
	var notices []string
	recorded := false
	groupCServe(t, manager, "the old Git push resolves and its notice arrives", func() bool {
		_, shown := host.View(session)
		return shown || len(notices) == 0
	}, func(request sessionruntime.RemoteSessionRequest) {
		switch request := request.(type) {
		case sessionruntime.RemoteSessionRequestReviewer:
			action, isRecorded := request.Action.(client.ReviewerActionRecordReviewed)
			if !isRecorded {
				t.Fatalf("unexpected reviewer action %+v", request.Action)
			}
			groupCRecordedTrees(t, action.Trees, "/workspace/app")
			recorded = true
			groupCMustSend(t, request.Reply, answerFor(request.Action))
		case sessionruntime.RemoteSessionRequestSubmit:
			notice, isNotice := request.Command.(core.RelayCommandRecordNotice)
			if !isNotice {
				t.Fatalf("unexpected command %T", request.Command)
			}
			notices = append(notices, notice.Text)
			groupCMustSend(t, request.Reply, submitOK())
		default:
			t.Fatalf("unexpected request %T", request)
		}
	})
	if !recorded {
		t.Fatal("the clean tree is recorded as reviewed")
	}
	if extra := manager.tryNext(20 * time.Millisecond); extra != nil {
		t.Fatalf("no further request, got %T", extra)
	}
	if children := environment.childList(); len(children) != 0 {
		t.Fatalf("no reviewer child is registered, got %v", children)
	}
	mailbox := environment.mailboxEvents()
	if len(mailbox) != 1 {
		t.Fatalf("one verdict is delivered, got %d", len(mailbox))
	}
	if rendered := core.RenderMailboxEvent(&mailbox[0]); !strings.HasPrefix(rendered, "Review clean for commits") {
		t.Fatalf("the verdict renders as a clean review, got %q", rendered)
	}
	if len(notices) != 1 || !strings.Contains(notices[0], "Git 2.34.1") {
		t.Fatalf("one notice names the old Git, got %q", notices)
	}
	groupCShutdown(t, host)
}

// Hard-won: c5e89cf12: explicit review requests were refused unless automatic review ran on push.
// Hard-won: 4dc0e2851: review-off cases waited for a reviewer instead of answering RecordOverridden.
// Review-off acceptance is covered by a_review_request_with_review_off_records_the_tree_and_chooses_no_reviewer.
func TestPushReviewDeliversEachVerdictWithoutHoldingOrPromptingThePrimary(t *testing.T) {
	noFindings := "No findings."
	defect := "A correctness defect needs a fix"
	for _, scenario := range []struct {
		name     string
		report   *string
		expected string
	}{
		{"pushclean", &noFindings, "Review clean for commits"},
		{"pushfindings", &defect, "Review of commits"},
		{"pushfailed", nil, "Review of commits"},
		{"manualturn", &noFindings, "Review clean for commits"},
	} {
		name := scenario.name
		session := testSessionID(name)
		clean := scenario.report != nil && *scenario.report == "No findings."
		manager := newFakeManager(t, session)
		environment := newFakeEnvironment()
		if name == "pushclean" {
			pendingPushFindings(environment)
			state := environment.storedState()
			state.DeclineFindings([]core.ReviewOverride{declined("other repository", "still applies")}, []string{"/workspace/other"})
			environment.setState(state)
		}
		config := func(string) core.ReviewConfig {
			return core.ReviewConfig{Reviewers: []core.SubagentChoice{{Model: "test-reviewer"}}}
		}
		host := fastReviewHost(manager.control, config, environment)
		child := openCommitReview(t, manager, host, environment, strings.HasPrefix(name, "manual"))
		children := environment.childList()
		if len(children) == 0 {
			t.Fatalf("%s: a child is registered", name)
		}
		prompt := children[0].prompt
		if strings.Contains(prompt, "corrective pass") {
			t.Fatalf("%s: the prompt is not a corrective pass: %q", name, prompt)
		}
		if strings.Contains(prompt, "other repository") {
			t.Fatalf("%s: the declined finding of another repository stays out of the prompt: %q", name, prompt)
		}
		if !strings.Contains(prompt, "<user_message index=\"1\">\nKeep the public API stable\n</user_message>") {
			t.Fatalf("%s: the prompt carries the first user message: %q", name, prompt)
		}
		if !strings.Contains(prompt, "<user_message index=\"2\" current_outer_turn=\"true\">\nFix the retry behavior\n</user_message>") {
			t.Fatalf("%s: the prompt carries the current user message: %q", name, prompt)
		}
		declinedInPrompt := strings.Contains(prompt, "<declined_findings>\n- Finding: [P3] old finding\n  Reason: old reason\n</declined_findings>")
		if declinedInPrompt != (name == "pushclean") {
			t.Fatalf("%s: the declined findings reach the reviewer: %v in %q", name, declinedInPrompt, prompt)
		}
		refusal := refusedOverlappingReview(t, manager, host, session, "/workspace/app")
		// This worker is below the concurrency protocol: one review at a time.
		if !strings.Contains(refusal, "a review is already open") {
			t.Fatalf("%s: %s", name, refusal)
		}
		finished := make(chan error, 1)
		report := scenario.report
		go func() { finished <- host.ReviewerFinished(t.Context(), session, child, report) }()
		recorded := false
		// The view can disappear with no further request, so groupCServe
		// re-checks it between requests.
		groupCServe(t, manager, name+" resolves", func() bool {
			_, shown := host.View(session)
			return shown
		}, func(request sessionruntime.RemoteSessionRequest) {
			switch request := request.(type) {
			case sessionruntime.RemoteSessionRequestReviewer:
				action, isRecorded := request.Action.(client.ReviewerActionRecordReviewed)
				if !isRecorded {
					t.Fatalf("%s: unexpected review operation %+v", name, request.Action)
				}
				if !clean {
					t.Fatalf("%s: only a clean review records its trees", name)
				}
				groupCRecordedTrees(t, action.Trees, "/workspace/app")
				recorded = true
				groupCMustSend(t, request.Reply, answerFor(request.Action))
			case sessionruntime.RemoteSessionRequestSubmit:
				if _, isNotice := request.Command.(core.RelayCommandRecordNotice); !isNotice {
					t.Fatalf("%s: findings must arrive through mailbox, got %T", name, request.Command)
				}
				groupCMustSend(t, request.Reply, submitOK())
			default:
				t.Fatalf("%s: unexpected primary operation %T", name, request)
			}
		})
		select {
		case err := <-finished:
			if err != nil {
				t.Fatalf("%s: the report is saved: %v", name, err)
			}
		case <-time.After(testWait):
			t.Fatalf("%s: the report is answered", name)
		}
		if recorded != clean {
			t.Fatalf("%s: recorded = %v, want %v", name, recorded, clean)
		}
		mailbox := environment.mailboxEvents()
		if len(mailbox) != 1 {
			t.Fatalf("%s: one verdict is delivered, got %d", name, len(mailbox))
		}
		if !mailbox[0].Wake {
			t.Fatalf("%s: the verdict wakes the primary", name)
		}
		if rendered := core.RenderMailboxEvent(&mailbox[0]); !strings.HasPrefix(rendered, scenario.expected) {
			t.Fatalf("%s: the verdict renders as %q, got %q", name, scenario.expected, rendered)
		}
		state := environment.storedState()
		if name == "pushclean" {
			if len(state.DeclinedFindings) != 1 || state.DeclinedFindings[0].Finding != "other repository" {
				t.Fatalf("%s: a scoped clean verdict clears only its repositories, got %+v", name, state.DeclinedFindings)
			}
		} else if len(state.DeclinedFindings) != 0 {
			t.Fatalf("%s: a scoped clean verdict clears only its repositories, got %+v", name, state.DeclinedFindings)
		}
		findings := onlyFindings(state)
		if (findings != nil) != (name == "pushfindings") {
			t.Fatalf("%s: findings = %+v", name, findings)
		}
		if findings != nil {
			if want := fmt.Sprintf("Reviewer 1 (session %s)\nA correctness defect needs a fix", child); findings.Synthesis != want {
				t.Fatalf("%s: the synthesis is %q, want %q", name, findings.Synthesis, want)
			}
			groupCRecordedTrees(t, findings.Trees, "/workspace/app")
		}
		if active := onlyActive(state); active != nil {
			t.Fatalf("%s: no review is active, got %q", name, *active)
		}
		groupCWaitFor(t, "push completion transfers its child to cleanup before clearing the group", testWait, func() bool {
			return slices.Contains(environment.closedList(), child)
		})
		groupCShutdown(t, host)
	}
}

func TestBlockedReviewerCannotAdvanceOrOverrideRoundTwo(t *testing.T) {
	for _, other := range []string{"No findings.", "real defect"} {
		for _, blocked := range []int{0, 1} {
			t.Run(fmt.Sprintf("%s/blocked-%d", other, blocked), func(t *testing.T) {
				session := testSessionID("blocked")
				manager := newFakeManager(t, session)
				environment := newFakeEnvironment()
				state := environment.storedState()
				const root = "/workspace/app"
				state.RecordFindingsRound([]string{root}, "first")
				state.RecordFindingsRound([]string{root}, "second")
				environment.setState(state)
				host := fastReviewHost(manager.control, pushConfigCount(2), environment)
				defer groupCShutdown(t, host)
				openPush(t, manager, host, environment)
				children := waitForGroupChildren(t, environment, host, session, 2)
				replies := []string{other, other}
				replies[blocked] = "Review blocked: git hung"
				for i, reply := range replies {
					finishChild(t, host, environment, session, children[i], &reply)
				}
				waitUntilReviewResolves(t, host, session)
				state = environment.storedState()
				chain := state.ReviewChains[root]
				if chain.Round != 2 || chain.IsArmed() || len(state.PushFindings) != 0 {
					t.Fatalf("unexpected review state: %+v", state)
				}
				events := environment.mailboxEvents()
				verdict := events[len(events)-1].Body.(core.MailboxEventBodyReviewVerdict).Verdict
				if other == "No findings." {
					failed, ok := verdict.(core.ReviewVerdictFailed)
					if !ok || !strings.HasSuffix(failed.Reason, ": git hung") || strings.Contains(failed.Reason, "Review blocked:") {
						t.Fatalf("expected failure: %#v", verdict)
					}
				} else {
					partial, ok := verdict.(core.ReviewVerdictFindings)
					if !ok || partial.IsComplete() || len(partial.Evidence.ReviewerFailures) != 1 || partial.Evidence.ReviewerFailures[0].Reason != "git hung" {
						t.Fatalf("expected incomplete: %#v", verdict)
					}
				}
			})
		}
	}
}

func TestIncompletePushFindingsClearStaleOverrideWithoutAdvancingCoverage(t *testing.T) {
	session := testSessionID("push-partial")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	pendingPushFindings(environment)
	originalDeclined := environment.storedState().DeclinedFindings
	if len(originalDeclined) == 0 {
		t.Fatal("a declined finding is stored")
	}
	host := fastReviewHost(manager.control, pushConfigCount(2), environment)
	openPush(t, manager, host, environment)
	children := waitForGroupChildren(t, environment, host, session, 2)
	realDefect := "real defect"
	finishChild(t, host, environment, session, children[0], &realDefect)
	finishChild(t, host, environment, session, children[1], nil)
	waitUntilReviewResolves(t, host, session)
	state := environment.storedState()
	if findings := onlyFindings(state); findings != nil {
		t.Fatalf("no findings stay outstanding, got %+v", findings)
	}
	if len(state.ReviewChains) != 0 {
		t.Fatalf("no review chain advances, got %+v", state.ReviewChains)
	}
	if !reflect.DeepEqual(state.DeclinedFindings, originalDeclined) {
		t.Fatalf("the declined findings are %+v, want %+v", state.DeclinedFindings, originalDeclined)
	}
	mailbox := environment.mailboxEvents()
	if len(mailbox) != 2 {
		t.Fatalf("two events are delivered, got %d", len(mailbox))
	}
	body, isVerdict := mailbox[1].Body.(core.MailboxEventBodyReviewVerdict)
	if !isVerdict {
		t.Fatalf("push verdict is in the mailbox, got %T", mailbox[1].Body)
	}
	if _, isFindings := body.Verdict.(core.ReviewVerdictFindings); !isFindings {
		t.Fatalf("the verdict carries findings, got %T", body.Verdict)
	}
	if body.Verdict.IsComplete() {
		t.Fatal("the verdict is incomplete")
	}
	groupCShutdown(t, host)
}

func TestPushDeliveryRetriesSameMailboxKeyAfterFinalStateSaveFails(t *testing.T) {
	session := testSessionID("push-final-save-retry")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	host := fastReviewHost(manager.control, pushConfig(), environment)
	child := openPush(t, manager, host, environment)
	group := onlyActiveGroup(environment.storedState())
	if group == nil {
		t.Fatal("the open review has a group")
	}
	reviewID := group.Driver.ReviewID
	environment.mu.Lock()
	environment.finalSaveError = strPtr("database busy")
	environment.mu.Unlock()
	fixTheParser := "fix the parser"
	finishChild(t, host, environment, session, child, &fixTheParser)
	waitUntilReviewResolves(t, host, session)
	mailbox := environment.mailboxEvents()
	// Replay keeps the original mailbox idempotency key.
	if len(mailbox) != 1 {
		t.Fatalf("replay keeps the original mailbox idempotency key, got %d events", len(mailbox))
	}
	if !strings.Contains(mailbox[0].Key, reviewID) {
		t.Fatalf("the key %q names the review %q", mailbox[0].Key, reviewID)
	}
	state := environment.storedState()
	if group := onlyActiveGroup(state); group != nil {
		t.Fatalf("no group stays active, got %+v", group)
	}
	chain, tracked := state.ReviewChains["/workspace/app"]
	if !tracked || chain.Round != 1 {
		t.Fatalf("the chain of /workspace/app is at round 1, got %+v (tracked %v)", chain, tracked)
	}
	groupCShutdown(t, host)
}

func TestReviewChainUpgradeDoesNotPauseAnAlreadyDeliveredVerdict(t *testing.T) {
	session := testSessionID("checkin-upgrade")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	state := environment.storedState()
	state.ReviewChains = map[string]core.ReviewChainState{"/workspace/app": {Round: 5, CheckedInRound: 3, LastCountedReviewID: strPtr("legacy")}}
	environment.setState(state)
	host := fastReviewHost(manager.control, pushConfig(), environment)
	defer groupCShutdown(t, host)
	child := openPush(t, manager, host, environment)
	finishChild(t, host, environment, session, child, strPtr("a finding"))
	waitUntilReviewResolves(t, host, session)
	chain := environment.storedState().ReviewChains["/workspace/app"]
	if chain.Round != 6 || !chain.IsArmed() || chain.CheckinTarget == nil || *chain.CheckinTarget != core.ReviewCheckinTargetCard {
		t.Fatalf("missing new pause: %+v", chain)
	}
}

func TestACheckinDuringFailedFinalizationPreservesTheVerdictOnRetry(t *testing.T) {
	session := testSessionID("checkin-final-retry")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	state := environment.storedState()
	for _, id := range []string{"first", "second"} {
		state.RecordFindingsRound([]string{"/workspace/app"}, id)
	}
	environment.setState(state)
	host := fastReviewHost(manager.control, pushConfig(), environment)
	child := openPush(t, manager, host, environment)
	gate := newSaveGate()
	environment.mu.Lock()
	environment.finalSaveGate = gate
	environment.finalSaveError = strPtr("database busy")
	environment.mu.Unlock()
	aFinding := "a finding"
	finishChild(t, host, environment, session, child, &aFinding)
	gate.awaitEntered(t)
	if len(environment.mailboxEvents()) != 0 {
		t.Fatal("verdict escaped before review save")
	}
	host.RecordSupervisorCheckin(session)
	open, err := host.HasOpenReview(testContext(t), session)
	if err != nil {
		t.Fatalf("the open review is known: %v", err)
	}
	if !open {
		t.Fatal("the review is still open during the failed finalization")
	}
	environment.mu.Lock()
	environment.finalSaveGate = nil
	environment.mu.Unlock()
	gate.release()
	groupCWaitFor(t, "the review must close after retry", 10*time.Second, func() bool {
		_, shown := host.View(session)
		return !shown
	})
	state = environment.storedState()
	chain, tracked := state.ReviewChains["/workspace/app"]
	if !tracked || chain.Round != 3 || !chain.IsArmed() || chain.CheckinDecisionID != nil {
		t.Fatalf("retry did not arm the card-backed round 3: %+v (tracked %v)", chain, tracked)
	}
	queued := environment.mailboxEvents()
	if len(queued) != 1 {
		t.Fatalf("expected one committed verdict, got %d", len(queued))
	}
	firstBody, ok := queued[0].Body.(core.MailboxEventBodyReviewVerdict)
	if !ok {
		t.Fatalf("expected verdict, got %T", queued[0].Body)
	}
	findings, ok := firstBody.Verdict.(core.ReviewVerdictFindings)
	if !ok || findings.Evidence.ChainRound == nil || *findings.Evidence.ChainRound != 3 || findings.Evidence.Checkin == nil || len(findings.Evidence.CheckinDecisionIDs) != 0 {
		t.Fatalf("retry lost the round 3 card-backed gate: %#v", firstBody.Verdict)
	}
	card, err := host.ProposeReviewCheckin(testContext(t), store.ProposeDecisionInput{SessionID: session, RequestID: "checkin", Proposal: core.DecisionProposalInput{Headline: "Choose a design", Options: []core.DecisionOption{{ID: "continue", Label: "Keep current design"}}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := host.RespondReviewCheckin(testContext(t), store.RespondDecisionInput{SessionID: session, DecisionID: card.Card.DecisionID, Kind: core.DecisionResponseKindOption, OptionID: "continue"}, "/workspace/app", 3); err != nil {
		t.Fatal(err)
	}
	child = openPush(t, manager, host, environment)
	anotherFinding := "another finding"
	finishChild(t, host, environment, session, child, &anotherFinding)
	waitUntilReviewResolves(t, host, session)
	all := environment.mailboxEvents()
	last := all[len(all)-1]
	lastBody, isVerdict := last.Body.(core.MailboxEventBodyReviewVerdict)
	if !isVerdict {
		t.Fatalf("expected a review verdict, got %T", last.Body)
	}
	lastFindings, isFindings := lastBody.Verdict.(core.ReviewVerdictFindings)
	if !isFindings {
		t.Fatalf("expected findings, got %T", lastBody.Verdict)
	}
	if lastFindings.Evidence.ChainRound == nil || *lastFindings.Evidence.ChainRound != 4 {
		t.Fatalf("the chain round is Some(4), got %v", lastFindings.Evidence.ChainRound)
	}
	if lastFindings.Evidence.Checkin != nil {
		t.Fatalf("no check-in this time, got %v", *lastFindings.Evidence.Checkin)
	}
	groupCShutdown(t, host)
}

// finishOverrideWorkerActions answers the two worker requests of an accepted
// override and returns the audit notice: the notice first, then the reviewed
// or overridden ref write.
func finishOverrideWorkerActions(t *testing.T, manager *fakeManager, expectedNotice string) string {
	t.Helper()
	return finishOverrideWorkerActionsFor(t, manager, expectedNotice, false)
}

// finishOverrideWorkerActionsFor is finishOverrideWorkerActions; oldWorker is
// a session whose worker predates `RecordOverridden`.
func finishOverrideWorkerActionsFor(t *testing.T, manager *fakeManager, expectedNotice string, oldWorker bool) string {
	t.Helper()
	return finishOverrideWorkerActionsWithFailure(t, manager, expectedNotice, oldWorker, nil)
}

// overrideSaveFailure is Rust's `Some((&FakeEnvironment, &str))`: the save of
// environment that fails with message once the ref is recorded.
type overrideSaveFailure struct {
	environment *fakeEnvironment
	message     string
}

func finishOverrideWorkerActionsWithFailure(t *testing.T, manager *fakeManager, expectedNotice string, oldWorker bool, failure *overrideSaveFailure) string {
	t.Helper()
	var notice string
	switch request := manager.next().(type) {
	case sessionruntime.RemoteSessionRequestSubmit:
		recordNotice, isNotice := request.Command.(core.RelayCommandRecordNotice)
		if !isNotice {
			t.Fatalf("expected the override audit before any ref change, got a %T command for %s", request.Command, request.SessionID)
		}
		text := recordNotice.Text
		if !strings.Contains(text, expectedNotice) {
			t.Fatalf("the notice lacks %q: %s", expectedNotice, text)
		}
		if !strings.Contains(text, "- Finding: [P1] src/lib.rs:7 -- retry loses the request\n  Reason: ") {
			t.Fatalf("the notice lacks the declined finding: %s", text)
		}
		if !strings.Contains(text, "fix the regression") {
			t.Fatalf("the notice lacks the synthesis: %s", text)
		}
		if len(text) > review.SynthesisLimit {
			t.Fatalf("the notice has %d bytes, over the synthesis limit %d", len(text), review.SynthesisLimit)
		}
		groupCMustSend(t, request.Reply, submitOK())
		notice = text
	default:
		t.Fatalf("expected the override audit before any ref change, got %T for %s", request, sessionruntime.RemoteSessionRequestSessionID(request))
	}
	recording := manager.next()
	request, isReviewer := recording.(sessionruntime.RemoteSessionRequestReviewer)
	if !isReviewer {
		t.Fatalf("expected reviewed-ref recording, got %T for %s", recording, sessionruntime.RemoteSessionRequestSessionID(recording))
	}
	var trees map[string][2]string
	switch action := request.Action.(type) {
	case client.ReviewerActionRecordOverridden:
		if oldWorker {
			t.Fatalf("unexpected record action %+v", action)
		}
		trees = action.Trees
	case client.ReviewerActionRecordReviewed:
		if !oldWorker {
			t.Fatalf("unexpected record action %+v", action)
		}
		trees = action.Trees
	default:
		t.Fatalf("unexpected record action %+v", action)
	}
	groupCRecordedTrees(t, trees, "/workspace/app")
	if failure != nil {
		failure.environment.mu.Lock()
		failure.environment.saveError = strPtr(failure.message)
		failure.environment.mu.Unlock()
	}
	groupCMustSend(t, request.Reply, answerFor(request.Action))
	if extra := manager.tryNext(50 * time.Millisecond); extra != nil {
		t.Fatalf("an override pins no review baseline, got %T", extra)
	}
	return notice
}

func TestPushOverrideRejectsEmptyOrBlankEntriesBeforeAnyCapture(t *testing.T) {
	session := testSessionID("override-invalid")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	pendingPushFindings(environment)
	host := fastReviewHost(manager.control, pushConfig(), environment)
	tooMany := make([]core.ReviewOverride, 33)
	for n := range tooMany {
		tooMany[n] = declined(fmt.Sprintf("F%d", n), "R")
	}
	for _, scenario := range []struct {
		overrides []core.ReviewOverride
		expected  string
	}{
		{[]core.ReviewOverride{}, "at least one finding"},
		{[]core.ReviewOverride{declined("  ", "reason")}, "the finding it declines"},
		{[]core.ReviewOverride{declined("[P1] finding", " \n")}, "needs a reason"},
		{tooMany, "at most 32"},
	} {
		_, err := host.OverridePush(testContext(t), session, nil, scenario.overrides)
		if refusal := groupCRefusal(t, err); !strings.Contains(refusal, scenario.expected) {
			t.Fatalf("%d overrides are refused with %q, want %q", len(scenario.overrides), refusal, scenario.expected)
		}
	}
	if extra := manager.tryNext(50 * time.Millisecond); extra != nil {
		t.Fatalf("a refused request touches nothing, got %T", extra)
	}
	if declinedCount := len(environment.storedState().DeclinedFindings); declinedCount != 1 {
		t.Fatalf("one declined finding is stored, got %d", declinedCount)
	}
	groupCShutdown(t, host)
}

func TestPushOverrideRejectsMissingOrChangedFindingsWithoutUnlockingATree(t *testing.T) {
	for _, scenario := range []struct {
		name     string
		pending  bool
		deltas   []core.RepoDelta
		expected string
	}{
		{"missing", false, nil, "no findings verdict"},
		{"empty", true, nil, "HEAD changed"},
		{"moved", true, []core.RepoDelta{pushDelta("/workspace/app", "different")}, "HEAD changed"},
		{"extra", true, []core.RepoDelta{
			pushDelta("/workspace/app", "newtree"),
			pushDelta("/workspace/other", "tree"),
		}, "HEAD changed"},
		{"duplicate", true, []core.RepoDelta{
			pushDelta("/workspace/app", "newtree"),
			pushDelta("/workspace/app", "newtree"),
		}, "HEAD changed"},
	} {
		session := testSessionID("override-" + scenario.name)
		manager := newFakeManager(t, session)
		environment := newFakeEnvironment()
		if scenario.pending {
			pendingPushFindings(environment)
		}
		host := fastReviewHost(manager.control, pushConfig(), environment)
		request := groupCOverride(t, host, session, oneOverride("disagree"))
		if scenario.pending {
			answerOverrideCapture(t, manager, scenario.deltas)
		}
		if refusal := groupCRefused(t, awaitPush(t, request)); !strings.Contains(refusal, scenario.expected) {
			t.Fatalf("%s: refused with %q, want %q", scenario.name, refusal, scenario.expected)
		}
		if extra := manager.tryNext(50 * time.Millisecond); extra != nil {
			t.Fatalf("%s: no audit or ref write follows refusal, got %T", scenario.name, extra)
		}
		if outstanding := onlyFindings(environment.storedState()) != nil; outstanding != scenario.pending {
			t.Fatalf("%s: findings outstanding = %v, want %v", scenario.name, outstanding, scenario.pending)
		}
		groupCShutdown(t, host)
	}
}

func TestPushOverrideAuditRefusalKeepsFindingsAndNeverRecordsARef(t *testing.T) {
	session := testSessionID("override-audit-refusal")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	pendingPushFindings(environment)
	host := fastReviewHost(manager.control, pushConfig(), environment)
	request := groupCOverride(t, host, session, oneOverride(strings.Repeat("🔥", 4000)))
	answerOverrideCapture(t, manager, []core.RepoDelta{pushDelta("/workspace/app", "newtree")})
	submit, isSubmit := manager.next().(sessionruntime.RemoteSessionRequestSubmit)
	if !isSubmit {
		t.Fatal("expected audit submit")
	}
	notice, isNotice := submit.Command.(core.RelayCommandRecordNotice)
	if !isNotice {
		t.Fatalf("expected audit submit, got %T", submit.Command)
	}
	if !strings.Contains(notice.Text, "🔥") || !strings.Contains(notice.Text, "[override reason truncated]") {
		t.Fatalf("the audit shows the truncated reason: %s", notice.Text)
	}
	if !strings.Contains(notice.Text, "fix the regression") || !strings.Contains(notice.Text, "review-1") {
		t.Fatalf("the audit names the verdict it overrides: %s", notice.Text)
	}
	if len(notice.Text) > review.SynthesisLimit {
		t.Fatalf("the audit has %d bytes, over the synthesis limit %d", len(notice.Text), review.SynthesisLimit)
	}
	groupCMustSend(t, submit.Reply, sessionruntime.ClientSubmitReply{Failure: &client.SubmitFailure{Message: "journal unavailable"}})
	if refusal := groupCRefused(t, awaitPush(t, request)); !strings.Contains(refusal, "journal unavailable") {
		t.Fatalf("the override is refused with the journal's error, got %q", refusal)
	}
	if extra := manager.tryNext(50 * time.Millisecond); extra != nil {
		t.Fatalf("no reviewed ref is recorded without audit, got %T", extra)
	}
	if onlyFindings(environment.storedState()) == nil {
		t.Fatal("the findings stay outstanding")
	}
	groupCShutdown(t, host)
}

func TestPushOverrideKeepsReservationAndDrainsAcceptedSavesOnShutdown(t *testing.T) {
	session := testSessionID("override-shutdown")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	pendingPushFindings(environment)
	host := fastReviewHost(manager.control, pushConfig(), environment)
	request := groupCOverride(t, host, session, oneOverride("incorrect"))
	_, capture := groupCNextCapture(manager)
	_, err := host.OverridePush(testContext(t), session, nil, oneOverride("again"))
	if refusal := groupCRefusal(t, err); !strings.Contains(refusal, "override is still running") {
		t.Fatalf("a second override is refused with %q", refusal)
	}
	// A review of the same repository is prepared, and refused when it is
	// ready to open: the override holds its root.
	reviewRequest := groupCBegin(t, host, session, ReviewScopeWorkingDirectory{})
	_, reviewCapture := groupCNextCapture(manager)
	groupCMustSend(t, reviewCapture, accepted(client.ReviewerOutcomeDelta{Repositories: []core.RepoDelta{pushDelta("/workspace/app", "othertree")}}))
	if refusal := groupCRefused(t, awaitPush(t, reviewRequest)); !strings.Contains(refusal, "being changed by the override") {
		t.Fatalf("the review is refused with %q", refusal)
	}
	groupCMustSend(t, capture, accepted(client.ReviewerOutcomeDelta{Repositories: []core.RepoDelta{pushDelta("/workspace/app", "newtree")}}))
	gate := environment.blockSaves()
	submit, isSubmit := manager.next().(sessionruntime.RemoteSessionRequestSubmit)
	if !isSubmit {
		t.Fatal("expected override audit notice")
	}
	if _, isNotice := submit.Command.(core.RelayCommandRecordNotice); !isNotice {
		t.Fatalf("expected override audit notice, got %T", submit.Command)
	}
	groupCMustSend(t, submit.Reply, submitOK())
	gate.awaitEntered(t)
	if groupCFinished(request) {
		t.Fatal("the override waits for its save")
	}
	_, err = host.OverridePush(testContext(t), session, nil, oneOverride("again"))
	if refusal := groupCRefusal(t, err); !strings.Contains(refusal, "override is still running") {
		t.Fatalf("a second override is refused with %q", refusal)
	}
	shutdown := make(chan error, 1)
	go func() { shutdown <- host.Shutdown(t.Context()) }()
	runtime.Gosched()
	if len(shutdown) > 0 {
		t.Fatal("shutdown drains accepted local persistence")
	}
	interrupted := groupCRefused(t, awaitPush(t, request))
	if !strings.Contains(interrupted, "repeat the request after restart") {
		t.Fatalf("shutdown reports interruption before draining the save, got %q", interrupted)
	}
	// The save is still held, so the drain cannot have finished. Rust only
	// checks this once, after one yield; here it also holds when the override
	// has been told.
	if len(shutdown) > 0 {
		t.Fatal("shutdown drains accepted local persistence until the save is released")
	}
	gate.release()
	select {
	case err := <-shutdown:
		if err != nil {
			t.Fatalf("the host shuts down: %v", err)
		}
	case <-time.After(testWait):
		t.Fatal("shutdown finishes once the save is released")
	}
	state := environment.storedState()
	if onlyFindings(state) == nil {
		t.Fatal("the findings stay outstanding")
	}
	if len(state.DeclinedFindings) != 2 {
		t.Fatalf("the accepted decline is stored, got %+v", state.DeclinedFindings)
	}
	if extra := manager.tryNext(50 * time.Millisecond); extra != nil {
		t.Fatalf("shutdown does not continue from persistence into a worker ref update, got %T", extra)
	}
}

// Hard-won: 9ebd246b2: crashes between state and ref writes lost declined findings.
func TestPushOverrideRetriesAfterInitialSaveOrRefFailure(t *testing.T) {
	for _, failSave := range []bool{true, false} {
		name := "override-ref-fail"
		if failSave {
			name = "override-initial-fail"
		}
		session := testSessionID(name)
		manager := newFakeManager(t, session)
		environment := newFakeEnvironment()
		pendingPushFindings(environment)
		if failSave {
			environment.mu.Lock()
			environment.saveError = strPtr("injected save failure")
			environment.mu.Unlock()
		}
		host := fastReviewHost(manager.control, pushConfig(), environment)
		for attempt := 0; attempt < 2; attempt++ {
			request := groupCOverride(t, host, session, oneOverride("false positive"))
			answerOverrideCapture(t, manager, []core.RepoDelta{pushDelta("/workspace/app", "newtree")})
			if attempt == 0 {
				submit, isSubmit := manager.next().(sessionruntime.RemoteSessionRequestSubmit)
				if !isSubmit {
					t.Fatalf("%s: expected notice", name)
				}
				groupCMustSend(t, submit.Reply, submitOK())
				if !failSave {
					_, action, reply := manager.nextReviewer(func(_ *string, action client.ReviewerAction) bool {
						_, isOverridden := action.(client.ReviewerActionRecordOverridden)
						return isOverridden
					})
					if _, isOverridden := action.(client.ReviewerActionRecordOverridden); !isOverridden {
						t.Fatalf("%s: expected the overridden ref, got %+v", name, action)
					}
					groupCMustSend(t, reply, refused("injected ref failure"))
				}
				if result := awaitPush(t, request); result.err == nil {
					t.Fatalf("%s: the first attempt fails, got %v", name, result.value)
				}
				if onlyFindings(environment.storedState()) == nil {
					t.Fatalf("%s: the findings stay outstanding after the failure", name)
				}
			} else {
				finishOverrideWorkerActions(t, manager, "false positive")
				answer := groupCAccepted(t, awaitPush(t, request))
				groupCExpectJSON(t, name+` answer["accepted"]`, groupCIndex(answer, "accepted"), true)
				state := environment.storedState()
				if findings := onlyFindings(state); findings != nil {
					t.Fatalf("%s: the findings are answered, got %+v", name, findings)
				}
				if len(state.DeclinedFindings) != 2 {
					t.Fatalf("%s: two declined findings are stored, got %+v", name, state.DeclinedFindings)
				}
			}
		}
		groupCShutdown(t, host)
	}
}

func TestPushOverrideRetriesAfterReviewedRefWasRecordedButStateSaveFailed(t *testing.T) {
	session := testSessionID("override-save-retry")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	pendingPushFindings(environment)
	host := fastReviewHost(manager.control, pushConfig(), environment)
	for attempt := 0; attempt < 2; attempt++ {
		request := groupCOverride(t, host, session, oneOverride("false positive"))
		answerOverrideCapture(t, manager, []core.RepoDelta{pushDelta("/workspace/app", "newtree")})
		var failure *overrideSaveFailure
		if attempt == 0 {
			failure = &overrideSaveFailure{environment: environment, message: "database busy"}
		}
		finishOverrideWorkerActionsWithFailure(t, manager, "false positive", false, failure)
		result := awaitPush(t, request)
		environment.mu.Lock()
		updates := slices.Clone(environment.overrides)
		environment.mu.Unlock()
		if len(updates) != attempt || (attempt == 1 && (updates[0].ReviewID != "review-1" || updates[0].OverrideCount != 1 || !slices.Equal(updates[0].Roots, []string{"/workspace/app"}))) {
			t.Fatalf("override history on attempt %d: %+v", attempt, updates)
		}
		if attempt == 0 {
			if refusal := groupCRefused(t, result); !strings.Contains(refusal, "database busy") {
				t.Fatalf("the first attempt fails with the save error, got %q", refusal)
			}
			if onlyFindings(environment.storedState()) == nil {
				t.Fatal("a retry must still know the exact reviewed trees")
			}
		} else {
			groupCExpectJSON(t, `result["accepted"]`, groupCIndex(groupCAccepted(t, result), "accepted"), true)
			state := environment.storedState()
			if findings := onlyFindings(state); findings != nil {
				t.Fatalf("the findings are answered, got %+v", findings)
			}
			// The first save kept the decline before the ref write. Retrying
			// the failed final save must not duplicate that decline.
			wanted := []core.ReviewOverride{
				declined("[P3] old finding", "old reason"),
				declined("[P1] src/lib.rs:7 -- retry loses the request", "false positive"),
			}
			got := make([]core.ReviewOverride, len(state.DeclinedFindings))
			for index, entry := range state.DeclinedFindings {
				got[index] = entry.ReviewOverride
			}
			if !slices.Equal(got, wanted) {
				t.Fatalf("the declined findings are %+v, want %+v", got, wanted)
			}
		}
	}
	groupCShutdown(t, host)
}

func TestPushOverrideOnAnOldWorkerRecordsReviewedAndSaysTheBaseMoved(t *testing.T) {
	session := testSessionID("override-old-worker")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	pendingPushFindings(environment)
	publishRelayProtocol(t, manager, session, core.RelayReviewBaseProtocol-1)
	host := fastReviewHost(manager.control, pushConfig(), environment)
	request := groupCOverride(t, host, session, oneOverride("false positive"))
	answerOverrideCapture(t, manager, []core.RepoDelta{pushDelta("/workspace/app", "newtree")})
	finishOverrideWorkerActionsFor(t, manager, "false positive", true)
	answer := groupCAccepted(t, awaitPush(t, request))
	groupCExpectJSON(t, `reply["accepted"]`, groupCIndex(answer, "accepted"), true)
	message := groupCMessage(t, answer)
	if !strings.Contains(message, "worker is older") || !strings.Contains(message, "review base moved") {
		t.Fatalf("the answer says the worker is older and the review base moved: %s", message)
	}
	groupCShutdown(t, host)
}

func TestPushOverrideBeforeLandingDetectionSaysTheBaseIsUnchanged(t *testing.T) {
	session := testSessionID("override-current-worker")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	pendingPushFindings(environment)
	publishRelayProtocol(t, manager, session, core.RelayReviewLandingProtocol-1)
	host := fastReviewHost(manager.control, pushConfig(), environment)
	overrides := oneOverride("false positive\n- Finding: quoted reason\nOverridden synthesis (review quoted):")
	overrides = append(overrides, declined("[P3] real finding after the quote", "out of scope"))
	request := groupCOverride(t, host, session, overrides)
	answerOverrideCapture(t, manager, []core.RepoDelta{pushDelta("/workspace/app", "newtree")})
	notice := finishOverrideWorkerActions(t, manager, "false positive\n    - Finding: quoted reason\n    Overridden synthesis (review quoted):")
	disclosures := client.TranscriptDisclosures(core.ChatRoleSystem, groupCRustLines(notice))
	if len(disclosures) == 0 {
		t.Fatalf("the notice has a disclosure: %q", notice)
	}
	wantedSummary := []string{
		"- [P1] src/lib.rs:7 -- retry loses the request",
		"- [P3] real finding after the quote",
	}
	if !slices.Equal(disclosures[0].Summary, wantedSummary) {
		t.Fatalf("the disclosure summary is %q, want %q", disclosures[0].Summary, wantedSummary)
	}
	answer := groupCAccepted(t, awaitPush(t, request))
	if message := groupCMessage(t, answer); !strings.Contains(message, "review base is unchanged") {
		t.Fatalf("the answer says the review base is unchanged: %v", answer)
	}
	groupCShutdown(t, host)
}

func TestPushOverrideOnACurrentWorkerSaysLandingResetsTheChain(t *testing.T) {
	session := testSessionID("override-landing-worker")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	pendingPushFindings(environment)
	host := fastReviewHost(manager.control, pushConfig(), environment)
	request := groupCOverride(t, host, session, oneOverride("false positive"))
	answerOverrideCapture(t, manager, []core.RepoDelta{pushDelta("/workspace/app", "newtree")})
	finishOverrideWorkerActions(t, manager, "false positive")
	answer := groupCAccepted(t, awaitPush(t, request))
	message := groupCMessage(t, answer)
	if !strings.Contains(message, "remote default branch") || !strings.Contains(message, "set_baseline") || !strings.Contains(message, "unmerged branch") {
		t.Fatalf("the answer explains landing resets the chain: %s", message)
	}
	groupCShutdown(t, host)
}

func TestSetReviewBaselineMovesTheBaseAndKeepsTheDeclinedList(t *testing.T) {
	session := testSessionID("set-base")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	pendingPushFindings(environment)
	state := environment.storedState()
	state.DeclineFindings(
		[]core.ReviewOverride{declined("shared", "keep the other repository")},
		[]string{"/workspace/app", "/workspace/linked"},
	)
	state.RecordFindingsRound([]string{"/workspace/app", "/workspace/linked"}, "previous")
	environment.setState(state)
	host := fastReviewHost(manager.control, pushConfig(), environment)
	request := groupCSetBase(t, host, session, "abc1234", strPtr("../linked"))
	_, action, reply := manager.nextReviewer(func(_ *string, action client.ReviewerAction) bool {
		_, isSetBase := action.(client.ReviewerActionSetReviewBase)
		return isSetBase
	})
	setBase, isSetBase := action.(client.ReviewerActionSetReviewBase)
	if !isSetBase || setBase.Path == nil || *setBase.Path != "../linked" || setBase.Commit != "abc1234" {
		t.Fatalf("the worker is asked to move the base of ../linked to abc1234, got %+v", action)
	}
	groupCMustSend(t, reply, accepted(client.ReviewerOutcomeReviewBaseSet{
		Changed: true,
		Root:    "/workspace/linked",
		Commit:  "abc1234ffff",
		Tree:    "settree",
	}))
	answer := groupCAccepted(t, awaitPush(t, request))
	groupCExpectJSON(t, `reply["accepted"]`, groupCIndex(answer, "accepted"), true)
	groupCExpectJSON(t, `reply["commit"]`, groupCIndex(answer, "commit"), "abc1234ffff")
	message := groupCMessage(t, answer)
	if !strings.Contains(message, "/workspace/linked") || !strings.Contains(message, "start from commit abc1234ffff") {
		t.Fatalf("the answer names the moved repository and commit: %s", message)
	}
	after := environment.storedState()
	if _, tracked := after.ReviewChains["/workspace/app"]; !tracked {
		t.Fatal("the chain of /workspace/app stays")
	}
	chain := after.ReviewChains["/workspace/linked"]
	if chain.Round != 0 || chain.CheckedInRound != 0 || chain.CheckinDecisionID != nil || chain.CheckinTarget != nil || chain.LastCountedArmed {
		t.Fatalf("chain was not reset: %+v", chain)
	}
	if len(after.DeclinedFindings) < 2 {
		t.Fatalf("declined findings lost: %+v", after.DeclinedFindings)
	}
	if got := after.DeclinedFindings[1].Repositories; !slices.Equal(got, []string{"/workspace/app", "/workspace/linked"}) {
		t.Fatalf("shared coverage lost: %v", got)
	}
	if got := after.DeclinedFindings[0].Repositories; !slices.Equal(got, []string{"/workspace/app"}) {
		t.Fatalf("original coverage changed: %v", got)
	}
	if !strings.Contains(message, "previously declined findings stay active") {
		t.Fatal(message)
	}
	// A pending findings verdict stays overridable.
	if onlyFindings(after) == nil {
		t.Fatal("a pending findings verdict stays overridable")
	}
	if extra := manager.tryNext(50 * time.Millisecond); extra != nil {
		t.Fatalf("no further request, got %T", extra)
	}
	groupCShutdown(t, host)
}

// Hard-won: 9ebd246b2: an older reviewed commit erased declined findings.
func TestSetReviewBaselinePreservesStateWhenALaterBaseAlreadyExists(t *testing.T) {
	session := testSessionID("set-base-unchanged")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	pendingPushFindings(environment)
	state := environment.storedState()
	state.RecordFindingsRound([]string{"/workspace/app"}, "previous")
	environment.setState(state)
	original := environment.storedState()
	host := fastReviewHost(manager.control, pushConfig(), environment)
	request := groupCSetBase(t, host, session, "older", nil)
	_, _, reply := manager.nextReviewer(func(_ *string, action client.ReviewerAction) bool {
		_, isSetBase := action.(client.ReviewerActionSetReviewBase)
		return isSetBase
	})
	groupCMustSend(t, reply, accepted(client.ReviewerOutcomeReviewBaseSet{
		Root:    "/workspace/app",
		Commit:  "later",
		Tree:    "tree",
		Changed: false,
	}))
	result := groupCAccepted(t, awaitPush(t, request))
	if message := groupCMessage(t, result); !strings.Contains(message, "later") {
		t.Fatalf("the answer names the later base: %s", message)
	}
	if after := environment.storedState(); !reflect.DeepEqual(after, original) {
		t.Fatalf("the stored state is %+v, want %+v", after, original)
	}
	if writes := environment.writeLog(); len(writes) != 0 {
		t.Fatalf("nothing is saved, got %d writes", len(writes))
	}
	groupCShutdown(t, host)
}

func TestSetReviewBaselineKeepsTheDeclinedListWhenTheWorkerRefuses(t *testing.T) {
	session := testSessionID("set-base-refused")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	pendingPushFindings(environment)
	host := fastReviewHost(manager.control, pushConfig(), environment)
	request := groupCSetBase(t, host, session, "abc1234", nil)
	_, _, reply := manager.nextReviewer(func(_ *string, action client.ReviewerAction) bool {
		_, isSetBase := action.(client.ReviewerActionSetReviewBase)
		return isSetBase
	})
	groupCMustSend(t, reply, refused("commit abc1234 was never reviewed or overridden; call request_review first"))
	if refusal := groupCRefused(t, awaitPush(t, request)); !strings.Contains(refusal, "call request_review first") {
		t.Fatalf("the worker's refusal reaches the caller, got %q", refusal)
	}
	if declinedCount := len(environment.storedState().DeclinedFindings); declinedCount != 1 {
		t.Fatalf("one declined finding stays, got %d", declinedCount)
	}
	if writes := environment.writeLog(); len(writes) != 0 {
		t.Fatalf("a refused base move saves nothing, got %d writes", len(writes))
	}
	groupCShutdown(t, host)
}

func TestSetReviewBaselineRefusesAnOldWorkerAndARunningReview(t *testing.T) {
	session := testSessionID("set-base-refusals")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	pendingPushFindings(environment)
	host := fastReviewHost(manager.control, pushConfig(), environment)

	// An override in flight holds the session's review slot.
	busy := groupCOverride(t, host, session, oneOverride("false positive"))
	_, capture := groupCNextCapture(manager)
	base := groupCSetBase(t, host, session, "abc1234", nil)
	_, _, resolved := manager.nextReviewer(func(_ *string, action client.ReviewerAction) bool {
		_, isResolve := action.(client.ReviewerActionResolveRepositories)
		return isResolve
	})
	groupCMustSend(t, resolved, accepted(client.ReviewerOutcomeRepositories{Roots: []string{"/workspace/app"}}))
	refusal := groupCRefused(t, awaitPush(t, base))
	if !strings.Contains(refusal, "override is still running") || !strings.Contains(refusal, "try again") {
		t.Fatalf("the base move is refused while the override runs: %s", refusal)
	}
	groupCMustSend(t, capture, accepted(client.ReviewerOutcomeDelta{Repositories: []core.RepoDelta{pushDelta("/workspace/app", "newtree")}}))
	finishOverrideWorkerActions(t, manager, "false positive")
	groupCAccepted(t, awaitPush(t, busy))

	publishRelayProtocol(t, manager, session, core.RelayReviewBaseProtocol-1)
	_, err := host.SetPushBase(testContext(t), session, "abc1234", nil)
	refusal = groupCRefusal(t, err)
	if !strings.Contains(refusal, "restart the session") || !strings.Contains(refusal, "older") {
		t.Fatalf("an old worker is refused: %s", refusal)
	}
	if extra := manager.tryNext(50 * time.Millisecond); extra != nil {
		t.Fatalf("a refused base move reaches no worker, got %T", extra)
	}
	groupCShutdown(t, host)
}

func TestPushOverrideLoadWaitsForCancelledReviewOpenClearSave(t *testing.T) {
	session := testSessionID("override-load-barrier")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	pendingPushFindings(environment)
	groupCPublish(t, manager, session, groupCViewAt(t, session, core.MaterializedExecutionStateRunning{StartedAtMs: 1}, 43))
	host := fastReviewHost(manager.control, pushConfig(), environment)
	reviewRequest := groupCBegin(t, host, session, ReviewScopeWorkingDirectory{})
	_, capture := groupCNextCapture(manager)
	openGate := environment.blockSaves()
	groupCMustSend(t, capture, accepted(client.ReviewerOutcomeDelta{Repositories: []core.RepoDelta{pushDelta("/workspace/app", "newtree")}}))
	openGate.awaitEntered(t)
	if err := host.Resolve(testContext(t), session, core.ResolutionCancelled); err != nil {
		t.Fatalf("the review is cancelled: %v", err)
	}
	clearGate := environment.blockSaves()
	openGate.release()
	if refusal := groupCRefused(t, awaitPush(t, reviewRequest)); !strings.Contains(refusal, "cancelled") {
		t.Fatalf("the cancelled review reports its cancellation, got %q", refusal)
	}
	overrideRequest := groupCOverride(t, host, session, oneOverride("incorrect"))
	clearGate.awaitEntered(t)
	// The override never reads the row: the host composes every save from the
	// state it owns, so nothing the override saves can predate the clearing
	// save queued before it.
	clearGate.release()
	answerOverrideCapture(t, manager, []core.RepoDelta{pushDelta("/workspace/app", "newtree")})
	finishOverrideWorkerActionsFor(t, manager, "incorrect", true)
	groupCExpectJSON(t, `override_request["accepted"]`, groupCIndex(groupCAccepted(t, awaitPush(t, overrideRequest)), "accepted"), true)
	state := environment.storedState()
	if findings := onlyFindings(state); findings != nil {
		t.Fatalf("the findings are answered, got %+v", findings)
	}
	if len(state.OpenReviews) != 0 {
		t.Fatalf("the cancelled review's marker is not written back, got %+v", state.OpenReviews)
	}
	groupCShutdown(t, host)
}

func TestShutdownCancelsUnadmittedPushOverrideWithoutMarkingAReviewInterrupted(t *testing.T) {
	session := testSessionID("override-cancel-shutdown")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	pendingPushFindings(environment)
	host := fastReviewHost(manager.control, pushConfig(), environment)
	request := groupCOverride(t, host, session, oneOverride("incorrect"))
	_, capture := groupCNextCapture(manager)
	groupCShutdown(t, host)
	capture.Drop()
	if result := awaitPush(t, request); result.err == nil {
		t.Fatalf("the unadmitted override is cancelled, got %v", result.value)
	}
	state := environment.storedState()
	if active := onlyActive(state); active != nil {
		t.Fatalf("override preparation is not a review to recover, got %q", *active)
	}
	if onlyFindings(state) == nil {
		t.Fatal("the findings stay outstanding")
	}
	if extra := manager.tryNext(50 * time.Millisecond); extra != nil {
		t.Fatalf("shutdown did not submit an audit or ref, got %T", extra)
	}
}

func TestExplicitCommitReviewRefusesUnsupportedWorkers(t *testing.T) {
	session := testSessionID("pushrefusals")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	host := fastReviewHost(manager.control, pushConfig(), environment)
	groupCPublish(t, manager, session, groupCViewAt(t, session, core.MaterializedExecutionStateIdle{}, 42))
	_, err := host.BeginPush(testContext(t), session, ReviewScopeWorkingDirectory{})
	if refusal := groupCRefusal(t, err); refusal != "the session's worker predates push review; restart the session" {
		t.Fatalf("the old worker is refused with %q", refusal)
	}
	groupCShutdown(t, host)
}

// A session whose worker is gone has to be resumed before a review. While the
// daemon cannot use its own store the session is not connected either, but
// resuming it does not help, and the same request works after the outage.
// Before the daemon's first attach to the worker ends, the review waits for it.
func TestAReviewAsksForAResumeOnlyWhenTheWorkerIsUnreachable(t *testing.T) {
	session := testSessionID("storeoutage")
	manager := newFakeManager(t, session)
	host := fastReviewHost(manager.control, pushConfig(), newFakeEnvironment())
	live := view(t, session, core.MaterializedExecutionStateIdle{})
	for _, test := range []struct {
		kind    wiretypes.ViewErrorKind
		refusal string
	}{
		{wiretypes.ViewErrorKindUnreachable, "this session is not connected; resume it before requesting review"},
		{wiretypes.ViewErrorKindStoreFailed, "Mjolnir cannot use its database: disk I/O error; request the review again once the database works"},
	} {
		failed := live
		failed.Connected, failed.ConnectionGeneration = false, 0
		failed.Error = &wiretypes.ViewError{Kind: test.kind, Message: "disk I/O error"}
		groupCPublish(t, manager, session, failed)
		_, err := host.BeginPush(testContext(t), session, ReviewScopeWorkingDirectory{})
		if refusal := groupCRefusal(t, err); refusal != test.refusal {
			t.Errorf("%s: refused with %q, want %q", test.kind, refusal, test.refusal)
		}
	}
	groupCPublish(t, manager, session, live)
	go func() { _, _ = host.BeginPush(t.Context(), session, ReviewScopeWorkingDirectory{}) }()
	_, reply := groupCNextCapture(manager)
	reply.Send(accepted(client.ReviewerOutcomeDelta{Repositories: []core.RepoDelta{}}))
	groupCShutdown(t, host)

	// waitingForTheConnection prepares a review of the session while the daemon
	// is still connecting to its worker, and returns once the preparation waits
	// for the connection.
	waitingForTheConnection := func(ctx context.Context) <-chan error {
		groupCPublish(t, manager, session, client.ManagedSessionView{})
		stages := &PreparationStages{}
		result := make(chan error, 1)
		go func() {
			prepared, err := Prepare(ctx, manager.control, newFakeEnvironment(), session, pushConfig()(session), stages, ReviewScopeWorkingDirectory{}, false, nil)
			prepared.release()
			result <- err
		}()
		groupCWaitFor(t, "the review to wait for the connection", testWait, func() bool {
			select {
			case err := <-result:
				t.Fatalf("a review was refused while the daemon was connecting: %v", err)
			default:
			}
			stages.mu.Lock()
			defer stages.mu.Unlock()
			return stages.current != nil && stages.current.stage == "waiting for Mjolnir to connect to the session's worker"
		})
		return result
	}
	result := waitingForTheConnection(testContext(t))
	groupCPublish(t, manager, session, live)
	_, reply = groupCNextCapture(manager)
	reply.Send(accepted(client.ReviewerOutcomeDelta{Repositories: []core.RepoDelta{}}))
	if refusal := groupCRefusal(t, <-result); refusal != "nothing to review because base == HEAD" {
		t.Errorf("once connected, the review was refused with %q", refusal)
	}
	// A cancelled wait is a cancellation, which the caller words by the stage
	// it stopped, and not advice to resume the session.
	ctx, cancel := context.WithCancel(testContext(t))
	result = waitingForTheConnection(ctx)
	cancel()
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Errorf("a review cancelled while waiting for the connection returned %v", err)
	}
}

func TestLegacyOverrideRecaptureUsesDefaultBaseWhenSupported(t *testing.T) {
	for _, tc := range []struct {
		version  uint32
		expected bool
	}{{107, false}, {108, true}, {121, true}, {122, false}} {
		session := testSessionID(fmt.Sprintf("legacy-override-base-%d", tc.version))
		manager := newFakeManager(t, session)
		environment := newFakeEnvironment()
		pendingPushFindings(environment)
		publishRelayProtocol(t, manager, session, tc.version)
		host := fastReviewHost(manager.control, pushConfig(), environment)
		request := groupCOverride(t, host, session, oneOverride("false positive"))
		capture, reply := groupCNextCapture(manager)
		if capture.OverrideTreesOnly != (tc.version >= core.RelayOverrideTreesProtocol) {
			t.Fatalf("version %d: %#v", tc.version, capture)
		}
		if capture.DefaultBase != tc.expected {
			t.Fatalf("version %d: default_base = %v, want %v", tc.version, capture.DefaultBase, tc.expected)
		}
		groupCMustSend(t, reply, accepted(client.ReviewerOutcomeDelta{Repositories: []core.RepoDelta{pushDelta("/workspace/app", "newtree")}}))
		notice := finishOverrideWorkerActions(t, manager, "false positive")
		if !strings.Contains(notice, "aaaaaaa123..bbbbbbb456") {
			t.Fatalf("the notice names the captured range: %s", notice)
		}
		if result := awaitPush(t, request); result.err != nil {
			t.Fatalf("the override is accepted: %v", result.err)
		}
		groupCShutdown(t, host)
	}
}

func TestDefaultBaseIsOnlySentToWorkersThatUnderstandIt(t *testing.T) {
	for _, tc := range []struct {
		version  uint32
		expected bool
	}{{107, false}, {108, true}} {
		session := testSessionID(fmt.Sprintf("base-protocol-%d", tc.version))
		manager := newFakeManager(t, session)
		publishRelayProtocol(t, manager, session, tc.version)
		host := fastReviewHost(manager.control, pushConfig(), newFakeEnvironment())
		done := make(chan pushOutcome, 1)
		go func() {
			value, err := host.BeginPushWithBase(t.Context(), session, ReviewScopeWorkingDirectory{}, true)
			done <- pushOutcome{value, err}
		}()
		capture, reply := groupCNextCapture(manager)
		if capture.DefaultBase != tc.expected {
			t.Fatalf("version %d: default_base = %v, want %v", tc.version, capture.DefaultBase, tc.expected)
		}
		groupCMustSend(t, reply, async.Result[client.ReviewerOutcome]{Err: errors.New("test capture stopped")})
		if result := awaitPush(t, done); result.err == nil {
			t.Fatal("the stopped capture refuses the review")
		}
		groupCShutdown(t, host)
	}
}

func TestHumanStartUsesDefaultBaseWhenWorkerSupportsIt(t *testing.T) {
	for _, tc := range []struct {
		version  uint32
		expected bool
	}{{107, false}, {108, true}} {
		session := testSessionID(fmt.Sprintf("human-base-%d", tc.version))
		manager := newFakeManager(t, session)
		publishRelayProtocol(t, manager, session, tc.version)
		host := fastReviewHost(manager.control, pushConfig(), newFakeEnvironment())
		done := make(chan error, 1)
		go func() { done <- host.Start(t.Context(), session) }()
		capture, reply := groupCNextCapture(manager)
		if capture.DefaultBase != tc.expected {
			t.Fatalf("version %d: default_base = %v, want %v", tc.version, capture.DefaultBase, tc.expected)
		}
		groupCMustSend(t, reply, async.Result[client.ReviewerOutcome]{Err: errors.New("test capture stopped")})
		select {
		case err := <-done:
			if err == nil {
				t.Fatal("the stopped capture refuses the review")
			}
		case <-time.After(testWait):
			t.Fatal("the request is answered")
		}
		groupCShutdown(t, host)
	}
}

func TestStackedEqualBaseAndHeadSuggestsDefaultBase(t *testing.T) {
	for _, stacked := range []bool{false, true} {
		session := testSessionID(fmt.Sprintf("equal-base-%v", stacked))
		manager := newFakeManager(t, session)
		publishRelayProtocol(t, manager, session, 108)
		host := fastReviewHost(manager.control, pushConfig(), newFakeEnvironment())
		done := make(chan pushOutcome, 1)
		go func() {
			value, err := host.BeginPushWithBase(t.Context(), session, ReviewScopeWorkingDirectory{}, false)
			done <- pushOutcome{value, err}
		}()
		_, reply := groupCNextCapture(manager)
		delta := pushDelta("/workspace/app", "tree")
		delta.BaseCommit = delta.HeadCommit
		if stacked {
			prerequisite := strings.Repeat("a", 40)
			delta.Stacked = &prerequisite
		}
		groupCMustSend(t, reply, accepted(client.ReviewerOutcomeDelta{Repositories: []core.RepoDelta{delta}}))
		message := groupCRefusal(t, awaitPush(t, done).err)
		if strings.Contains(message, `base: "default"`) != stacked {
			t.Fatalf("stacked=%v: %q", stacked, message)
		}
		if !strings.HasPrefix(message, "nothing to review because base == HEAD") {
			t.Fatalf("stacked=%v: %q", stacked, message)
		}
		groupCShutdown(t, host)
	}
}

// restoreStoredState round-trips the stored bookkeeping through its JSON
// representation before the host is restored.
func restoreStoredState(t *testing.T, environment *fakeEnvironment) {
	t.Helper()
	text, err := json.Marshal(environment.storedState())
	if err != nil {
		t.Fatal(err)
	}
	var restored core.TurnReviewState
	if err := json.Unmarshal(text, &restored); err != nil {
		t.Fatal(err)
	}
	environment.setState(restored)
}

func TestOverrideNoticeUsesReviewedDefaultBaseAfterRestart(t *testing.T) {
	session := testSessionID("override-reviewed-base-restart")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	host := fastReviewHost(manager.control, pushConfig(), environment)
	publishRunning(t, manager)
	request := beginScoped(t, host, session, "/workspace/app")
	capture, reply := groupCNextCapture(manager)
	if !capture.DefaultBase {
		t.Fatal("the review is captured against the default base")
	}
	delta := pushDelta("/workspace/app", "newtree")
	defaultBase := "default-base"
	delta.BaseCommit = &defaultBase
	groupCMustSend(t, reply, accepted(client.ReviewerOutcomeDelta{Repositories: []core.RepoDelta{delta}}))
	groupCExpectJSON(t, `request["accepted"]`, groupCIndex(groupCAccepted(t, awaitPush(t, request)), "accepted"), true)
	children := childrenByRoot(t, environment, 1)
	settleReview(t, manager, host, environment, session, children["/workspace/app"], "[P1] src/lib.rs:7 -- retry loses the request")
	if got := environment.storedState().PushFindings[0].BaseCommits["/workspace/app"]; got != "default-base" {
		t.Fatalf("base_commits = %q", got)
	}
	groupCShutdown(t, host)
	restoreStoredState(t, environment)
	host = fastReviewHost(manager.control, pushConfig(), environment)
	override := groupCOverride(t, host, session, oneOverride("false positive"))
	prerequisiteBase := "prereq-base"
	prerequisite := strings.Repeat("a", 40)
	delta.BaseCommit = &prerequisiteBase
	delta.Stacked = &prerequisite
	answerOverrideCapture(t, manager, []core.RepoDelta{delta})
	switch request := manager.next().(type) {
	case sessionruntime.RemoteSessionRequestSubmit:
		notice, isNotice := request.Command.(core.RelayCommandRecordNotice)
		if !isNotice {
			t.Fatalf("expected override notice, got %T", request.Command)
		}
		if !strings.Contains(notice.Text, "default-base..bbbbbbb456") {
			t.Fatal(notice.Text)
		}
		if strings.Contains(notice.Text, "prereq-base..") {
			t.Fatal(notice.Text)
		}
		groupCMustSend(t, request.Reply, submitOK())
	default:
		t.Fatalf("expected override notice, got %T", request)
	}
	_, action, recordReply := manager.nextReviewer(func(_ *string, action client.ReviewerAction) bool {
		_, isOverridden := action.(client.ReviewerActionRecordOverridden)
		return isOverridden
	})
	recordReply.Send(answerFor(action))
	if result := awaitPush(t, override); result.err != nil {
		t.Fatalf("the override is accepted: %v", result.err)
	}
	groupCShutdown(t, host)
}

func TestStackedFindingsSurviveRestartAndOverrideKeepsTheirScope(t *testing.T) {
	session := testSessionID("stacked-findings-restart")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	host := fastReviewHost(manager.control, pushConfig(), environment)
	publishRunning(t, manager)
	request := beginScoped(t, host, session, "/workspace/app")
	_, reply := nextScopedCapture(manager)
	delta := pushDelta("/workspace/app", "newtree")
	prerequisite := strings.Repeat("a", 40)
	delta.Stacked = &prerequisite
	reply.Send(accepted(client.ReviewerOutcomeDelta{Repositories: []core.RepoDelta{delta}}))
	groupCExpectJSON(t, `request["accepted"]`, groupCIndex(groupCAccepted(t, awaitPush(t, request)), "accepted"), true)
	children := childrenByRoot(t, environment, 1)
	settleReview(t, manager, host, environment, session, children["/workspace/app"], "[P1] src/lib.rs:7 -- retry loses the request")
	want := map[string]string{"/workspace/app": prerequisite}
	if got := environment.storedState().PushFindings[0].Stacked; !maps.Equal(got, want) {
		t.Fatalf("stacked = %v", got)
	}
	groupCShutdown(t, host)
	// Exercise the stored JSON representation before restoring the host.
	restoreStoredState(t, environment)
	host = fastReviewHost(manager.control, pushConfig(), environment)
	override := groupCOverride(t, host, session, oneOverride("false positive"))
	answerOverrideCapture(t, manager, []core.RepoDelta{delta})
	switch request := manager.next().(type) {
	case sessionruntime.RemoteSessionRequestSubmit:
		if _, isNotice := request.Command.(core.RelayCommandRecordNotice); !isNotice {
			t.Fatalf("expected override notice, got %T", request.Command)
		}
		groupCMustSend(t, request.Reply, submitOK())
	default:
		t.Fatalf("expected override notice, got %T", request)
	}
	_, action, recordReply := manager.nextReviewer(func(_ *string, action client.ReviewerAction) bool {
		_, isOverridden := action.(client.ReviewerActionRecordOverridden)
		return isOverridden
	})
	if overridden := action.(client.ReviewerActionRecordOverridden); !maps.Equal(overridden.Stacked, want) {
		t.Fatalf("stacked = %v", overridden.Stacked)
	}
	recordReply.Send(answerFor(action))
	if result := awaitPush(t, override); result.err != nil {
		t.Fatalf("the override is accepted: %v", result.err)
	}
	groupCShutdown(t, host)
}

func TestStackedCleanReviewRecordsScopedReceipt(t *testing.T) {
	session := testSessionID("stacked-clean")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	host := fastReviewHost(manager.control, pushConfig(), environment)
	publishRunning(t, manager)
	request := beginScoped(t, host, session, "/workspace/app")
	_, reply := nextScopedCapture(manager)
	delta := pushDelta("/workspace/app", "newtree")
	prerequisite := strings.Repeat("a", 40)
	delta.Stacked = &prerequisite
	reply.Send(accepted(client.ReviewerOutcomeDelta{Repositories: []core.RepoDelta{delta}}))
	groupCExpectJSON(t, `request["accepted"]`, groupCIndex(groupCAccepted(t, awaitPush(t, request)), "accepted"), true)
	children := childrenByRoot(t, environment, 1)
	child := children["/workspace/app"]
	finished := make(chan error, 1)
	go func() {
		report := "No findings."
		finished <- host.ReviewerFinished(t.Context(), session, child, &report)
	}()
	_, action, recordReply := manager.nextReviewer(func(_ *string, action client.ReviewerAction) bool {
		_, isRecord := action.(client.ReviewerActionRecordReviewed)
		return isRecord
	})
	if reviewed := action.(client.ReviewerActionRecordReviewed); !maps.Equal(reviewed.Stacked, map[string]string{"/workspace/app": prerequisite}) {
		t.Fatalf("stacked = %v", reviewed.Stacked)
	}
	recordReply.Send(answerFor(action))
	select {
	case err := <-finished:
		if err != nil {
			t.Fatalf("the report is saved: %v", err)
		}
	case <-time.After(testWait):
		t.Fatal("the report is answered")
	}
	groupCShutdown(t, host)
}

func TestSeedFromSessionDecisionOrdering(t *testing.T) {
	user := func(id, text string) *core.TranscriptItem {
		content, _ := json.Marshal(map[string]string{"type": "text", "text": text})
		return &core.TranscriptItem{StableID: id, Body: core.TranscriptBodyUser{Content: []json.RawMessage{content}}}
	}
	message := func(source, text string) *core.TranscriptItem {
		event := core.MailboxEvent{Source: source, Body: core.MailboxEventBodySessionMessage{From: core.Sender{Type: core.SenderUser}, Text: text}}
		return &core.TranscriptItem{Body: core.TranscriptBodyMessage{Event: &event}}
	}
	items := []*core.TranscriptItem{user("user:1", "first"), message("decision", "choice one"), message("other", "ignored"), user("user:2", "second"), message("decision", "choice two"), message("decision-question", "still paused?")}
	seed := SeedFromSession(&core.MaterializedSession{Transcript: items})
	want := []core.UserMessage{core.UserMessagePrompt("first"), core.UserMessagePrompt("choice one"), core.UserMessagePrompt("second"), core.UserMessagePrompt("choice two")}
	if seed.Task != "second" || !reflect.DeepEqual(seed.UserMessages, want) {
		t.Fatalf("seed = %+v", seed)
	}
	seed = SeedFromSession(&core.MaterializedSession{Transcript: []*core.TranscriptItem{items[1], items[4], items[5]}})
	if seed.Task != "choice two" {
		t.Fatalf("fallback = %q", seed.Task)
	}
}
