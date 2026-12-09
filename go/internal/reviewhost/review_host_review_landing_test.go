// Tests for resetting a repository's review chain when its tracked reviewed
// or overridden commit has landed on the remote default branch.

package reviewhost

import (
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

// beginCaptureReview asks for a review in the background, so the test can
// answer its capture.
func beginCaptureReview(t *testing.T, host TurnReviewHost, session string, scope ReviewScope) <-chan pushOutcome {
	t.Helper()
	done := make(chan pushOutcome, 1)
	go func() {
		value, err := host.BeginPush(t.Context(), session, scope)
		done <- pushOutcome{value: value, err: err}
	}()
	return done
}

// nextCaptureAction is the next capture the worker is asked for. repositories
// nil selects an unscoped capture; a slice selects the scoped one naming it.
func nextCaptureAction(t *testing.T, manager *fakeManager, repositories *[]string) (client.ReviewerActionCaptureDelta, reviewerReply) {
	t.Helper()
	_, action, reply := manager.nextReviewer(func(_ *string, action client.ReviewerAction) bool {
		capture, isCapture := action.(client.ReviewerActionCaptureDelta)
		if !isCapture {
			return false
		}
		if repositories == nil {
			return capture.Repositories == nil
		}
		return capture.Repositories != nil && slices.Equal(*capture.Repositories, *repositories)
	})
	return action.(client.ReviewerActionCaptureDelta), reply
}

// serveFindings answers the host until a findings review leaves its view: a
// findings verdict delivers its mailbox message and closes without recording
// trees.
func serveFindings(t *testing.T, manager *fakeManager, host TurnReviewHost, session, what string) {
	t.Helper()
	groupCServe(t, manager, what, func() bool {
		_, shown := host.View(session)
		return shown
	}, func(request sessionruntime.RemoteSessionRequest) {
		switch request := request.(type) {
		case sessionruntime.RemoteSessionRequestSubmit:
			groupCMustSend(t, request.Reply, submitOK())
		default:
			t.Fatalf("%s: unexpected request %T", what, request)
		}
	})
}

func TestAReviewChainResetsWhenItsReviewedCommitLands(t *testing.T) {
	session := testSessionID("landing-reset")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	environment.setState(core.TurnReviewState{
		ReviewChains: map[string]core.ReviewChainState{
			"/workspace/app": {
				Round:               2,
				LastCountedReviewID: strPtr("previous-review"),
				LastHeadCommit:      strPtr("old-head"),
			},
		},
		DeclinedFindings: []core.DeclinedFinding{{
			ReviewOverride: declined("[P3] old finding", "old reason"),
			Repositories:   []string{"/workspace/app"},
		}},
		PushFindings: []core.PushFindingsRecord{{
			ReviewID:  "previous-review",
			Trees:     map[string][2]string{"/workspace/app": {"newtree", "bbbbbbb456"}},
			Synthesis: "fix the regression",
		}},
	})
	host := SpawnIn(manager.control, pushConfig(), environment)
	defer groupCShutdown(t, host)

	// An override recaptures the verdict's tree at a new commit (a
	// commit-message amend), so the chain follows the new commit, not the
	// tree.
	overrideRequest := groupCOverride(t, host, session, oneOverride("false positive"))
	amendedHead := "cccccccc789"
	amended := pushDelta("/workspace/app", "newtree")
	amended.HeadCommit = &amendedHead
	answerOverrideCapture(t, manager, []core.RepoDelta{amended})
	finishOverrideWorkerActions(t, manager, "false positive")
	groupCAccepted(t, awaitPush(t, overrideRequest))
	state := environment.storedState()
	if head := state.ReviewChains["/workspace/app"].LastHeadCommit; head == nil || *head != amendedHead {
		t.Fatalf("the override records the recaptured head: %v", head)
	}
	if len(state.DeclinedFindings) == 0 {
		t.Fatal("the override's declined finding is stored")
	}

	// The next findings round records its captured head and arms the round-3
	// check-in.
	groupCPublish(t, manager, session, groupCViewAt(t, session, core.MaterializedExecutionStateRunning{StartedAtMs: 1}, core.RelayProtocolVersion))
	request := beginCaptureReview(t, host, session, ReviewScopeWorkspace{})
	capture, reply := nextCaptureAction(t, manager, nil)
	if got := capture.ChainHeads["/workspace/app"]; got != amendedHead {
		t.Fatalf("the capture checks the amended head %q", got)
	}
	groupCMustSend(t, reply, accepted(client.ReviewerOutcomeDelta{Repositories: []core.RepoDelta{groupCRepoDelta("/workspace/app")}}))
	groupCAccepted(t, awaitPush(t, request))
	child := waitForChild(t, environment, host, session)
	defect := "A correctness defect needs a fix"
	finishChild(t, host, environment, session, child, &defect)
	serveFindings(t, manager, host, session, "the findings verdict resolves")
	state = environment.storedState()
	chain := state.ReviewChains["/workspace/app"]
	if chain.Round != 3 || !chain.IsArmed() {
		t.Fatalf("the findings round arms the chain: %+v", chain)
	}
	if chain.LastHeadCommit == nil || *chain.LastHeadCommit != "bbbbbbb456" {
		t.Fatalf("the findings round records its captured head: %+v", chain)
	}

	// The next review reports that head as landed. The armed chain and the
	// declined findings are cleared before the review opens; otherwise the
	// check-in would pause it.
	nextRequest := beginCaptureReview(t, host, session, ReviewScopePaths{Paths: []string{"/workspace/app"}})
	nextCapture, nextReply := nextCaptureAction(t, manager, &[]string{"/workspace/app"})
	if got := nextCapture.ChainHeads["/workspace/app"]; got != "bbbbbbb456" {
		t.Fatalf("the next capture checks the landed head %q", got)
	}
	nextHead := "dddddddd012"
	nextDelta := groupCRepoDelta("/workspace/app")
	nextDelta.CurrentTree = "nexttree"
	nextDelta.HeadCommit = &nextHead
	groupCMustSend(t, nextReply, accepted(client.ReviewerOutcomeDelta{
		Repositories: []core.RepoDelta{nextDelta},
		LandedRoots:  []string{"/workspace/app"},
	}))
	groupCAccepted(t, awaitPush(t, nextRequest))
	secondChild := waitForChild(t, environment, host, session)
	state = environment.storedState()
	if _, tracked := state.ReviewChains["/workspace/app"]; tracked {
		t.Fatalf("the landed chain is cleared before the review opens: %+v", state.ReviewChains)
	}
	if len(state.DeclinedFindings) != 0 {
		t.Fatalf("the landed declined findings are cleared: %+v", state.DeclinedFindings)
	}
	children := environment.childList()
	if prompt := children[len(children)-1].prompt; strings.Contains(prompt, "<declined_findings>") {
		t.Fatalf("a cleared declined finding is not sent to the reviewer: %q", prompt)
	}

	// The review after the landing starts a new chain at round 1.
	finishChild(t, host, environment, session, secondChild, strPtr("Another defect"))
	serveFindings(t, manager, host, session, "the second findings verdict resolves")
	state = environment.storedState()
	chain = state.ReviewChains["/workspace/app"]
	if chain.Round != 1 {
		t.Fatalf("a landed chain restarts at round 1: %+v", chain)
	}
	if chain.LastHeadCommit == nil || *chain.LastHeadCommit != nextHead {
		t.Fatalf("the new round records its head: %+v", chain)
	}
	if len(state.DeclinedFindings) != 0 {
		t.Fatalf("the cleared declined findings stay cleared: %+v", state.DeclinedFindings)
	}
}

func TestOnlyTheLandedRepositoryResetsInAMultiRepoReview(t *testing.T) {
	session := testSessionID("landing-multi")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	environment.setState(core.TurnReviewState{
		ReviewChains: map[string]core.ReviewChainState{
			"/workspace/a": {Round: 2, LastCountedReviewID: strPtr("round-a"), LastHeadCommit: strPtr("head-a")},
			"/workspace/b": {Round: 2, LastCountedReviewID: strPtr("round-b"), LastHeadCommit: strPtr("head-b")},
		},
		DeclinedFindings: []core.DeclinedFinding{
			{ReviewOverride: declined("declined in a", "reason a"), Repositories: []string{"/workspace/a"}},
			{ReviewOverride: declined("declined in b", "reason b"), Repositories: []string{"/workspace/b"}},
		},
	})
	host := SpawnIn(manager.control, pushConfig(), environment)
	defer groupCShutdown(t, host)

	groupCPublish(t, manager, session, groupCViewAt(t, session, core.MaterializedExecutionStateRunning{StartedAtMs: 1}, core.RelayProtocolVersion))
	paths := []string{"/workspace/a", "/workspace/b"}
	request := beginCaptureReview(t, host, session, ReviewScopePaths{Paths: paths})
	capture, reply := nextCaptureAction(t, manager, &paths)
	if capture.ChainHeads["/workspace/a"] != "head-a" || capture.ChainHeads["/workspace/b"] != "head-b" {
		t.Fatalf("the capture checks both chain heads: %v", capture.ChainHeads)
	}
	a, b := groupCRepoDelta("/workspace/a"), groupCRepoDelta("/workspace/b")
	a.CurrentTree, b.CurrentTree = "newtree-a", "newtree-b"
	groupCMustSend(t, reply, accepted(client.ReviewerOutcomeDelta{
		Repositories: []core.RepoDelta{a, b},
		LandedRoots:  []string{"/workspace/a"},
	}))
	groupCAccepted(t, awaitPush(t, request))
	_ = waitForChild(t, environment, host, session)

	state := environment.storedState()
	if _, tracked := state.ReviewChains["/workspace/a"]; tracked {
		t.Fatalf("the landed repository's chain is cleared: %+v", state.ReviewChains)
	}
	kept := state.ReviewChains["/workspace/b"]
	if kept.Round != 2 || kept.LastHeadCommit == nil || *kept.LastHeadCommit != "head-b" {
		t.Fatalf("the unlanded repository keeps its chain: %+v", kept)
	}
	if len(state.DeclinedFindings) != 1 || !slices.Equal(state.DeclinedFindings[0].Repositories, []string{"/workspace/b"}) {
		t.Fatalf("only the unlanded repository keeps its declined findings: %+v", state.DeclinedFindings)
	}
	children := environment.childList()
	prompt := children[len(children)-1].prompt
	if strings.Contains(prompt, "declined in a") || !strings.Contains(prompt, "declined in b") {
		t.Fatalf("the reviewer gets only the unlanded findings: %q", prompt)
	}
}

func TestALandingResetRollsBackWhenAnotherRepositoryPausesForCheckin(t *testing.T) {
	session := testSessionID("landing-rollback")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	environment.setState(core.TurnReviewState{
		ReviewChains: map[string]core.ReviewChainState{
			"/workspace/a": {Round: 1, LastCountedReviewID: strPtr("round-a"), LastHeadCommit: strPtr("head-a")},
			"/workspace/b": {Round: 3, LastCountedReviewID: strPtr("round-b"), LastHeadCommit: strPtr("head-b")},
		},
		DeclinedFindings: []core.DeclinedFinding{
			{ReviewOverride: declined("declined in a", "reason a"), Repositories: []string{"/workspace/a"}},
			{ReviewOverride: declined("declined in b", "reason b"), Repositories: []string{"/workspace/b"}},
		},
	})
	host := SpawnIn(manager.control, pushConfig(), environment)
	defer groupCShutdown(t, host)

	groupCPublish(t, manager, session, groupCViewAt(t, session, core.MaterializedExecutionStateRunning{StartedAtMs: 1}, core.RelayProtocolVersion))
	paths := []string{"/workspace/a", "/workspace/b"}
	request := beginCaptureReview(t, host, session, ReviewScopePaths{Paths: paths})
	_, reply := nextCaptureAction(t, manager, &paths)
	a, b := groupCRepoDelta("/workspace/a"), groupCRepoDelta("/workspace/b")
	a.CurrentTree, b.CurrentTree = "newtree-a", "newtree-b"
	groupCMustSend(t, reply, accepted(client.ReviewerOutcomeDelta{
		Repositories: []core.RepoDelta{a, b},
		LandedRoots:  []string{"/workspace/a"},
	}))
	refusal := groupCRefused(t, awaitPush(t, request))
	if !strings.Contains(refusal, "Review paused for /workspace/b") {
		t.Fatalf("the paused repository refuses the review: %s", refusal)
	}

	// The check-in save shows what the host holds after the refused review:
	// the landed repository's chain and declined finding are still there.
	host.RecordSupervisorCheckin(session)
	waitUntilPersistenceCatchesUp(t, host, environment)
	state := environment.storedState()
	chain := state.ReviewChains["/workspace/a"]
	if chain.Round != 1 || chain.LastHeadCommit == nil || *chain.LastHeadCommit != "head-a" {
		t.Fatalf("the refused review left the landed chain restored: %+v", state.ReviewChains)
	}
	if len(state.DeclinedFindings) != 2 {
		t.Fatalf("the refused review left both declined findings restored: %+v", state.DeclinedFindings)
	}
	if _, tracked := state.ReviewChains["/workspace/b"]; !tracked {
		t.Fatalf("the paused chain stays: %+v", state.ReviewChains)
	}
}

func TestALandingResetRollsBackWhenTheReviewCannotBeSaved(t *testing.T) {
	session := testSessionID("landing-save-failure")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	environment.setState(core.TurnReviewState{
		ReviewChains: map[string]core.ReviewChainState{
			"/workspace/app": {Round: 1, LastCountedReviewID: strPtr("round-1"), LastHeadCommit: strPtr("head-1")},
		},
		DeclinedFindings: []core.DeclinedFinding{{
			ReviewOverride: declined("declined", "reason"),
			Repositories:   []string{"/workspace/app"},
		}},
	})
	environment.mu.Lock()
	environment.saveError = strPtr("database busy")
	environment.mu.Unlock()
	host := SpawnIn(manager.control, pushConfig(), environment)
	defer groupCShutdown(t, host)

	groupCPublish(t, manager, session, groupCViewAt(t, session, core.MaterializedExecutionStateRunning{StartedAtMs: 1}, core.RelayProtocolVersion))
	request := beginCaptureReview(t, host, session, ReviewScopePaths{Paths: []string{"/workspace/app"}})
	_, reply := nextCaptureAction(t, manager, &[]string{"/workspace/app"})
	groupCMustSend(t, reply, accepted(client.ReviewerOutcomeDelta{
		Repositories: []core.RepoDelta{groupCRepoDelta("/workspace/app")},
		LandedRoots:  []string{"/workspace/app"},
	}))
	refusal := groupCRefused(t, awaitPush(t, request))
	if !strings.Contains(refusal, "could not record the active review") {
		t.Fatalf("the failed save refuses the review: %s", refusal)
	}
	// The repair save after the failure writes the restored state.
	waitUntilPersistenceCatchesUp(t, host, environment)
	state := environment.storedState()
	chain := state.ReviewChains["/workspace/app"]
	if chain.Round != 1 || chain.LastHeadCommit == nil || *chain.LastHeadCommit != "head-1" {
		t.Fatalf("the failed review left the chain restored: %+v", state.ReviewChains)
	}
	if len(state.DeclinedFindings) != 1 || len(state.OpenReviews) != 0 {
		t.Fatalf("the failed review left declined findings restored and no open review: %+v", state)
	}
}

func TestALandingResetNeedsTheHeadTheWorkerChecked(t *testing.T) {
	const session, root = "session", "/workspace/app"
	checked, newer := "checked-head", "newer-head"
	state := &HostState{
		ReviewState: map[string]*SessionReviews{
			session: {Part: core.TurnReviewState{
				ReviewChains: map[string]core.ReviewChainState{
					root: {Round: 1, LastHeadCommit: &newer},
				},
			}},
		},
		Reviews:     map[ReviewKey]*ReviewSlot{},
		PendingOpen: map[ReviewKey]*PendingOpen{},
	}
	ready := Prepared{
		Protocol: core.RelayReviewLandingProtocol,
		Captured: []core.RepoDelta{{Root: root}},
		Landed:   map[string]string{root: checked},
	}
	if landed := state.landedReviewRoots(session, ready); len(landed) != 0 {
		t.Fatalf("a chain that moved past the checked head is not reset: %v", landed)
	}
	state.ReviewState[session].Part.ReviewChains[root] = core.ReviewChainState{
		Round: 1, LastHeadCommit: &checked,
	}
	if landed := state.landedReviewRoots(session, ready); !slices.Equal(landed, []string{root}) {
		t.Fatalf("the chain that holds the checked head resets: %v", landed)
	}
	// A row saved before workers reported heads never counts as landed.
	state.ReviewState[session].Part.ReviewChains[root] = core.ReviewChainState{Round: 1}
	if landed := state.landedReviewRoots(session, ready); len(landed) != 0 {
		t.Fatalf("a chain without a head is not reset: %v", landed)
	}
	// Only the roots the review captured reset.
	state.ReviewState[session].Part.ReviewChains[root] = core.ReviewChainState{
		Round: 1, LastHeadCommit: &checked,
	}
	ready.Captured = nil
	if landed := state.landedReviewRoots(session, ready); len(landed) != 0 {
		t.Fatalf("a landed root the review did not capture does not reset: %v", landed)
	}
}

func TestAWorkerBeforeLandingDetectionGetsNoChainHeadsAndKeepsTheBaseHint(t *testing.T) {
	session := testSessionID("landing-old-worker")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	environment.setState(core.TurnReviewState{
		ReviewChains: map[string]core.ReviewChainState{
			"/workspace/app": {Round: 1, LastCountedReviewID: strPtr("round-1"), LastHeadCommit: strPtr("head-1")},
		},
		PushFindings: []core.PushFindingsRecord{{
			ReviewID:  "round-1",
			Trees:     map[string][2]string{"/workspace/app": {"newtree", "bbbbbbb456"}},
			Synthesis: "fix the regression",
		}},
	})
	publishRelayProtocol(t, manager, session, core.RelayReviewLandingProtocol-1)
	host := SpawnIn(manager.control, pushConfig(), environment)
	defer groupCShutdown(t, host)

	overrideRequest := groupCOverride(t, host, session, oneOverride("false positive"))
	answerOverrideCapture(t, manager, []core.RepoDelta{pushDelta("/workspace/app", "newtree")})
	finishOverrideWorkerActions(t, manager, "false positive")
	answer := groupCAccepted(t, awaitPush(t, overrideRequest))
	if message := groupCMessage(t, answer); !strings.Contains(message, "review base is unchanged") || strings.Contains(message, "remote default branch") {
		t.Fatalf("an older worker keeps the pre-landing hint: %s", message)
	}

	groupCPublish(t, manager, session, groupCViewAt(t, session, core.MaterializedExecutionStateRunning{StartedAtMs: 1}, core.RelayReviewLandingProtocol-1))
	request := beginCaptureReview(t, host, session, ReviewScopeWorkspace{})
	capture, reply := nextCaptureAction(t, manager, nil)
	if len(capture.ChainHeads) != 0 {
		t.Fatalf("an older worker is not sent chain heads: %v", capture.ChainHeads)
	}
	groupCMustSend(t, reply, accepted(client.ReviewerOutcomeDelta{Repositories: []core.RepoDelta{groupCRepoDelta("/workspace/app")}}))
	groupCAccepted(t, awaitPush(t, request))
	_ = waitForChild(t, environment, host, session)
	if chain := environment.storedState().ReviewChains["/workspace/app"]; chain.LastHeadCommit == nil || *chain.LastHeadCommit != "bbbbbbb456" {
		t.Fatalf("an older worker cannot reset the chain: %+v", chain)
	}
}

func TestRestoreReviewStatePreservesConcurrentDisjointRepoChanges(t *testing.T) {
	session := testSessionID("restore-scoped")
	headA, headB1, headB2 := "aaaa111", "bbbb111", "bbbb222"
	shared := core.ReviewOverride{Finding: "shared", Reason: "accepted"}
	onlyA := core.ReviewOverride{Finding: "only-a", Reason: "accepted"}
	addedB := core.ReviewOverride{Finding: "added-b", Reason: "accepted"}
	host := &HostState{
		StartupReady: true,
		ReviewState: map[string]*SessionReviews{
			session: {
				Part: core.TurnReviewState{
					ReviewChains: map[string]core.ReviewChainState{
						"/workspace/a": {Round: 2, LastHeadCommit: &headA},
						"/workspace/b": {Round: 1, LastHeadCommit: &headB1},
					},
					DeclinedFindings: []core.DeclinedFinding{
						{ReviewOverride: shared, Repositories: []string{"/workspace/a", "/workspace/b"}},
						{ReviewOverride: onlyA, Repositories: []string{"/workspace/a"}},
					},
				},
			},
		},
	}
	undo := host.advanceLandedRoots(session, []string{"/workspace/a"})
	// Simulate a concurrent update for disjoint repo /workspace/b before the
	// open save for /workspace/a fails and rolls back.
	part := &host.ReviewState[session].Part
	part.ReviewChains["/workspace/b"] = core.ReviewChainState{Round: 2, LastHeadCommit: &headB2}
	part.DeclineFindings([]core.ReviewOverride{addedB}, []string{"/workspace/b"})

	host.restoreReviewState(session, undo)

	if chainA := part.ReviewChains["/workspace/a"]; chainA.Round != 2 || chainA.LastHeadCommit == nil || *chainA.LastHeadCommit != headA {
		t.Fatalf("repo a chain was not restored: %+v", chainA)
	}
	if chainB := part.ReviewChains["/workspace/b"]; chainB.Round != 2 || chainB.LastHeadCommit == nil || *chainB.LastHeadCommit != headB2 {
		t.Fatalf("repo b concurrent chain update was lost: %+v", chainB)
	}
	wantRepos := map[string][]string{
		"shared":  {"/workspace/a", "/workspace/b"},
		"only-a":  {"/workspace/a"},
		"added-b": {"/workspace/b"},
	}
	if len(part.DeclinedFindings) != len(wantRepos) {
		t.Fatalf("declined findings = %+v, want %d entries", part.DeclinedFindings, len(wantRepos))
	}
	for _, entry := range part.DeclinedFindings {
		if want := wantRepos[entry.Finding]; !slices.Equal(entry.Repositories, want) {
			t.Fatalf("finding %q repos = %v, want %v", entry.Finding, entry.Repositories, want)
		}
	}
}

func TestSupervisorCheckinDuringPendingLandingOpenSurvivesRollback(t *testing.T) {
	session := testSessionID("pending-checkin")
	otherSession := testSessionID("other-pending-checkin")
	headA, headB, headOther := "aaaa111", "bbbb111", "cccc111"
	host := &HostState{
		StartupReady: true,
		ReviewState: map[string]*SessionReviews{
			session: {
				Part: core.TurnReviewState{
					ReviewChains: map[string]core.ReviewChainState{
						"/workspace/a": {Round: core.ReviewCheckinInterval, LastHeadCommit: &headA},
						"/workspace/b": {Round: core.ReviewCheckinInterval - 1, LastHeadCommit: &headB},
					},
				},
			},
			otherSession: {
				Part: core.TurnReviewState{
					ReviewChains: map[string]core.ReviewChainState{
						"/workspace/c": {Round: core.ReviewCheckinInterval, LastHeadCommit: &headOther},
					},
				},
			},
		},
		PendingOpen: map[ReviewKey]*PendingOpen{},
	}
	undo := host.advanceLandedRoots(session, []string{"/workspace/a", "/workspace/b"})
	otherUndo := host.advanceLandedRoots(otherSession, []string{"/workspace/c"})
	host.PendingOpen[ReviewKey{SessionID: session, ReviewID: "r1"}] = &PendingOpen{Undo: undo}
	host.PendingOpen[ReviewKey{SessionID: otherSession, ReviewID: "r2"}] = &PendingOpen{Undo: otherUndo}

	host.dispatch(t.Context(), HostEventRecordSupervisorCheckin{SessionID: session})
	host.restoreReviewState(session, undo)
	host.restoreReviewState(otherSession, otherUndo)

	chainA := host.ReviewState[session].Part.ReviewChains["/workspace/a"]
	if chainA.IsArmed() || chainA.CheckedInRound != core.ReviewCheckinInterval {
		t.Fatalf("armed chain lost supervisor check-in across rollback: %+v", chainA)
	}
	chainB := host.ReviewState[session].Part.ReviewChains["/workspace/b"]
	if chainB.CheckedInRound != 0 {
		t.Fatalf("unarmed chain should keep CheckedInRound 0, got %+v", chainB)
	}
	chainOther := host.ReviewState[otherSession].Part.ReviewChains["/workspace/c"]
	if !chainOther.IsArmed() {
		t.Fatalf("other session's armed chain should stay armed: %+v", chainOther)
	}
}
