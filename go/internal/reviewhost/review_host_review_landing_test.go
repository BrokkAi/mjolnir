// Tests for resetting a repository's review chain when its tracked reviewed
// or overridden commit has landed on the remote default branch.

package reviewhost

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/async"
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

	// A manual baseline at an earlier prerequisite keeps the tracked reviewed
	// head and declines until that head itself lands.
	baseline := groupCSetBase(t, host, session, "prerequisite", nil)
	_, _, baseReply := manager.nextReviewer(func(_ *string, action client.ReviewerAction) bool {
		_, ok := action.(client.ReviewerActionSetReviewBase)
		return ok
	})
	groupCMustSend(t, baseReply, accepted(client.ReviewerOutcomeReviewBaseSet{Changed: true, Root: "/workspace/app", Commit: "prerequisite", Tree: "base-tree"}))
	groupCAccepted(t, awaitPush(t, baseline))
	state = environment.storedState()
	reset := state.ReviewChains["/workspace/app"]
	if reset.Round != 0 || reset.LastHeadCommit == nil || *reset.LastHeadCommit != amendedHead || len(state.DeclinedFindings) == 0 {
		t.Fatalf("baseline lost review history: %+v", state)
	}

	// The next findings round starts a new count while retaining declines.
	groupCPublish(t, manager, session, groupCViewAt(t, session, core.MaterializedExecutionStateRunning{StartedAtMs: 1}, core.RelayProtocolVersion))
	request := beginCaptureReview(t, host, session, ReviewScopeWorkspace{})
	capture, reply := nextCaptureAction(t, manager, nil)
	if got := capture.ChainHeads["/workspace/app"]; got != amendedHead {
		t.Fatalf("the capture checks the amended head %q", got)
	}
	groupCMustSend(t, reply, accepted(client.ReviewerOutcomeDelta{Repositories: []core.RepoDelta{groupCRepoDelta("/workspace/app")}}))
	groupCAccepted(t, awaitPush(t, request))
	child := waitForChild(t, environment, host, session)
	childrenBefore := environment.childList()
	promptBefore := childrenBefore[len(childrenBefore)-1].prompt
	if strings.Contains(promptBefore, "Previous round's head:") || !strings.Contains(promptBefore, "<declined_findings>") {
		t.Fatalf("round zero prompt: %s", promptBefore)
	}
	defect := "A correctness defect needs a fix"
	finishChild(t, host, environment, session, child, &defect)
	serveFindings(t, manager, host, session, "the findings verdict resolves")
	state = environment.storedState()
	chain := state.ReviewChains["/workspace/app"]
	if chain.Round != 1 || chain.IsArmed() {
		t.Fatalf("the findings round restarts the chain: %+v", chain)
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

func TestPendingLandingOpenOverlaysComposeWithoutDisturbingLiveStateOnFailure(t *testing.T) {
	session := testSessionID("pending-overlay")
	headA, headB1, headB2 := "aaaa111", "bbbb111", "bbbb222"
	first := core.ReviewOverride{Finding: "first-a", Reason: "accepted"}
	shared := core.ReviewOverride{Finding: "shared", Reason: "accepted"}
	legacy := core.ReviewOverride{Finding: "legacy-unscoped", Reason: "accepted"}
	addedB := core.ReviewOverride{Finding: "added-b", Reason: "accepted"}
	host := &HostState{
		StartupReady: true,
		Shared:       &HostShared{},
		ReviewState: map[string]*SessionReviews{
			session: {
				Part: core.TurnReviewState{
					ReviewChains: map[string]core.ReviewChainState{
						"/workspace/a": {Round: core.ReviewCheckinInterval, LastHeadCommit: &headA},
						"/workspace/b": {Round: 1, LastHeadCommit: &headB1},
					},
					DeclinedFindings: []core.DeclinedFinding{
						{ReviewOverride: first, Repositories: []string{"/workspace/a"}},
						{ReviewOverride: shared, Repositories: []string{"/workspace/a", "/workspace/b"}},
						{ReviewOverride: legacy},
					},
				},
			},
		},
		PendingOpen: map[ReviewKey]*PendingOpen{
			{SessionID: session, ReviewID: "r1"}: {
				Landed: []string{"/workspace/a"},
				Cancel: async.NewCancellationToken(),
			},
		},
	}

	// While the open save is pending, Compose reflects the landing reset for /workspace/a.
	composed, err := host.Compose(session)
	if err != nil {
		t.Fatal(err)
	}
	if _, exists := composed.ReviewChains["/workspace/a"]; exists {
		t.Fatalf("composed row should omit pending landed chain a: %+v", composed.ReviewChains)
	}
	if len(composed.DeclinedFindings) != 1 || composed.DeclinedFindings[0].Finding != "shared" || !slices.Equal(composed.DeclinedFindings[0].Repositories, []string{"/workspace/b"}) {
		t.Fatalf("composed declined findings = %+v, want only shared for /workspace/b", composed.DeclinedFindings)
	}

	// Concurrent events while r1's open save is in flight operate directly on live state:
	// a supervisor check-in clears the armed flag on /workspace/a, repo b advances its base
	// (dropping the legacy unscoped decline), and repo b records a newer chain and decline.
	part := &host.ReviewState[session].Part
	part.RecordSupervisorCheckin()
	part.AdvanceReviewBases([]string{"/workspace/b"})
	part.ReviewChains["/workspace/b"] = core.ReviewChainState{Round: 2, LastHeadCommit: &headB2}
	part.DeclineFindings([]core.ReviewOverride{addedB}, []string{"/workspace/b"})

	// When r1's open save fails, dropping PendingOpen leaves live state intact with original order.
	host.StateSaved(session, PersistenceCompletionOpen{ReviewID: "r1"}, errors.New("disk full"))

	chainA := part.ReviewChains["/workspace/a"]
	if chainA.IsArmed() || chainA.CheckedInRound != core.ReviewCheckinInterval || chainA.LastHeadCommit == nil || *chainA.LastHeadCommit != headA {
		t.Fatalf("repo a lost check-in approval or head: %+v", chainA)
	}
	chainB := part.ReviewChains["/workspace/b"]
	if chainB.Round != 2 || chainB.LastHeadCommit == nil || *chainB.LastHeadCommit != headB2 {
		t.Fatalf("repo b concurrent chain update was lost: %+v", chainB)
	}
	wantOrder := []string{"first-a", "shared", "added-b"}
	gotOrder := make([]string, len(part.DeclinedFindings))
	for i, entry := range part.DeclinedFindings {
		gotOrder[i] = entry.Finding
	}
	if !slices.Equal(gotOrder, wantOrder) {
		t.Fatalf("declined order = %v, want %v (legacy must stay cleared and order preserved)", gotOrder, wantOrder)
	}
}
