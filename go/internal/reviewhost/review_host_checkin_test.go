package reviewhost

import (
	"errors"
	"github.com/BrokkAi/mjolnir/go/internal/async"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestRootCheckinSaveFailureKeepsGateArmed(t *testing.T) {
	session := testSessionID("root-checkin-save-failure")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	pendingPushFindings(environment)
	state := environment.storedState()
	for _, id := range []string{"one", "two", "three"} {
		state.RecordFindingsRound([]string{"/workspace/app"}, id)
	}
	environment.setState(state)
	host := SpawnIn(manager.control, pushConfig(), environment)
	environment.mu.Lock()
	environment.saveError = strPtr("injected check-in save failure")
	environment.mu.Unlock()
	if err := host.RecordRootCheckin(testContext(t), session, "/workspace/app", 3); err == nil {
		t.Fatal("failed save accepted")
	}
	if _, err := host.OverridePush(testContext(t), session, nil, oneOverride("no")); err == nil || !strings.Contains(err.Error(), "Review paused") {
		t.Fatalf("gate not armed after failed save: %v", err)
	}
	ctx := testContext(t)
	started := make(chan error, 1)
	go func() { started <- host.Start(ctx, session) }()
	answerOverrideCapture(t, manager, []core.RepoDelta{pushDelta("/workspace/app", "new")})
	if err := <-started; err == nil || !strings.Contains(err.Error(), "Review paused") {
		t.Fatalf("request_review was not refused: %v", err)
	}
	environment.mu.Lock()
	environment.saveError = nil
	environment.mu.Unlock()
	if err := host.RecordRootCheckin(testContext(t), session, "/workspace/app", 3); err != nil {
		t.Fatal(err)
	}
	saved := environment.storedState()
	if len(saved.ArmedRoots([]string{"/workspace/app"})) != 0 {
		t.Fatal("retry did not durably unlock")
	}
	gaShutdown(t, host)
}

func TestRootCheckinSerializesConcurrentSaves(t *testing.T) {
	session := testSessionID("root-checkin-concurrent")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	var state core.TurnReviewState
	for _, id := range []string{"one", "two", "three"} {
		state.RecordFindingsRound([]string{"/a", "/b"}, id)
	}
	environment.setState(state)
	host := SpawnIn(manager.control, pushConfig(), environment)
	gate := environment.blockSaves()
	defer gate.release()
	ctx := testContext(t)
	first := make(chan error, 1)
	go func() { first <- host.RecordRootCheckin(ctx, session, "/a", 3) }()
	gate.awaitEntered(t)
	second := make(chan error, 1)
	go func() { second <- host.RecordRootCheckin(ctx, session, "/b", 3) }()
	select {
	case err := <-second:
		t.Fatalf("second check-in completed during first save: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	gate.release()
	for _, result := range []<-chan error{first, second} {
		if err := <-result; err != nil {
			t.Fatal(err)
		}
	}
	saved := environment.storedState()
	if roots := saved.ArmedRoots([]string{"/a", "/b"}); len(roots) != 0 {
		t.Fatalf("later save overwrote unlock: %#v", roots)
	}
	gaShutdown(t, host)
}

func TestRootCheckinShutdownWaitsForDurableSave(t *testing.T) {
	session := testSessionID("root-checkin-shutdown")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	var state core.TurnReviewState
	for _, id := range []string{"one", "two", "three"} {
		state.RecordFindingsRound([]string{"/repo"}, id)
	}
	environment.setState(state)
	host := SpawnIn(manager.control, pushConfig(), environment)
	gate := environment.blockSaves()
	defer gate.release()
	ctx := testContext(t)
	checkin := make(chan error, 1)
	go func() { checkin <- host.RecordRootCheckin(ctx, session, "/repo", 3) }()
	gate.awaitEntered(t)
	shutdown := make(chan error, 1)
	go func() { shutdown <- host.Shutdown(ctx) }()
	select {
	case err := <-shutdown:
		t.Fatalf("shutdown ended before accepted save: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	gate.release()
	if err := <-checkin; err != nil {
		t.Fatal(err)
	}
	if err := <-shutdown; err != nil {
		t.Fatal(err)
	}
	saved := environment.storedState()
	if roots := saved.ArmedRoots([]string{"/repo"}); len(roots) != 0 {
		t.Fatalf("shutdown overwrote check-in: %#v", roots)
	}
}

func TestSupervisorCheckinSaveFailureKeepsGate(t *testing.T) {
	session := testSessionID("supervisor-checkin-save-failure")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	pendingPushFindings(environment)
	state := environment.storedState()
	for _, id := range []string{"one", "two", "three"} {
		state.RecordFindingsRound([]string{"/workspace/app"}, id)
	}
	environment.setState(state)
	host := SpawnIn(manager.control, pushConfig(), environment)
	environment.mu.Lock()
	environment.saveError = strPtr("injected supervisor save failure")
	environment.mu.Unlock()
	host.RecordSupervisorCheckin(session)
	if _, err := host.OverridePush(testContext(t), session, nil, oneOverride("no")); err == nil || !strings.Contains(err.Error(), "Review paused") {
		t.Fatalf("failed supervisor save unlocked gate: %v", err)
	}
	saved := environment.storedState()
	if len(saved.ArmedRoots([]string{"/workspace/app"})) != 1 {
		t.Fatal("persisted gate was cleared")
	}
	gaShutdown(t, host)
}

func TestReviewCheckinRefusalMatchesGateTarget(t *testing.T) {
	user, parent, card := core.ReviewCheckinTargetUser, core.ReviewCheckinTargetParent, "dec_review_card"
	state := &HostState{ReviewState: map[string]*SessionReviews{"s": {Part: core.TurnReviewState{ReviewChains: map[string]core.ReviewChainState{
		"/card":   {Round: 3, CheckinDecisionID: &card, CheckinTarget: &user},
		"/parent": {Round: 3, CheckinTarget: &parent},
		"/direct": {Round: 3, CheckinTarget: &user},
		"/legacy": {Round: 3},
	}}}}}
	for _, tc := range []struct {
		root            string
		present, absent []string
	}{
		{"/card", []string{"dec_review_card", "append_decision_context", "continue independent work"}, []string{"handback"}},
		{"/parent", []string{"handback", "parent"}, []string{"append_decision_context"}},
		{"/direct", []string{"user", "end your turn"}, []string{"append_decision_context", "handback"}},
		{"/legacy", []string{"user", "end your turn"}, []string{"append_decision_context"}},
	} {
		err := state.CheckinRefusal("s", []string{tc.root})
		if err == nil {
			t.Fatalf("%s: no refusal", tc.root)
		}
		for _, text := range tc.present {
			if !strings.Contains(err.Error(), text) {
				t.Fatalf("%s missing %q: %v", tc.root, text, err)
			}
		}
		for _, text := range tc.absent {
			if strings.Contains(err.Error(), text) {
				t.Fatalf("%s contains %q: %v", tc.root, text, err)
			}
		}
	}
}

func TestReviewChainDeliveryDefersSupervisorCheckin(t *testing.T) {
	session := testSessionID("delivery-checkin-barrier")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	state := environment.storedState()
	for _, id := range []string{"one", "two"} {
		state.RecordFindingsRound([]string{"/workspace/app"}, id)
	}
	environment.setState(state)
	host := SpawnIn(manager.control, pushConfig(), environment)
	child := openPush(t, manager, host, environment)
	gate := newSaveGate()
	defer gate.release()
	environment.mu.Lock()
	environment.finalSaveGate = gate
	environment.mu.Unlock()
	finding := "finding"
	finishChild(t, host, environment, session, child, &finding)
	gate.awaitEntered(t)
	host.RecordSupervisorCheckin(session)
	result := make(chan error, 1)
	ctx := testContext(t)
	go func() { _, err := host.OverridePush(ctx, session, nil, oneOverride("no")); result <- err }()
	select {
	case err := <-result:
		t.Fatalf("operation escaped delivery barrier: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	environment.mu.Lock()
	environment.finalSaveGate = nil
	environment.mu.Unlock()
	gate.release()
	if err := <-result; err == nil || !strings.Contains(err.Error(), "Review paused") {
		t.Fatalf("gate not preserved: %v", err)
	}
	saved := environment.storedState()
	chain := saved.ReviewChains["/workspace/app"]
	if !chain.IsArmed() || chain.CheckinDecisionID == nil || chain.CheckinTarget == nil || *chain.CheckinTarget != core.ReviewCheckinTargetUser {
		t.Fatalf("delivery metadata lost: %#v", chain)
	}
	gaShutdown(t, host)
}

func TestAnswerAfterBaselineClearsGate(t *testing.T) {
	session := testSessionID("answer-after-baseline")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	pendingPushFindings(environment)
	state := environment.storedState()
	for _, id := range []string{"one", "two", "three"} {
		state.RecordFindingsRound([]string{"/workspace/app"}, id)
	}
	card := core.ReviewCheckinDecisionID("three", "/workspace/app")
	chain := state.ReviewChains["/workspace/app"]
	chain.CheckinDecisionID = &card
	state.ReviewChains["/workspace/app"] = chain
	environment.setState(state)
	host := SpawnIn(manager.control, pushConfig(), environment)
	request := groupCSetBase(t, host, session, "abc1234", nil)
	_, _, reply := manager.nextReviewer(func(_ *string, action client.ReviewerAction) bool {
		_, ok := action.(client.ReviewerActionSetReviewBase)
		return ok
	})
	groupCMustSend(t, reply, accepted(client.ReviewerOutcomeReviewBaseSet{Changed: true, Root: "/workspace/app", Commit: "abc1234", Tree: "tree"}))
	groupCAccepted(t, awaitPush(t, request))
	if chain := environment.storedState().ReviewChains["/workspace/app"]; chain.Round != 0 || chain.CheckinDecisionID != nil || chain.CheckinTarget != nil {
		t.Fatalf("baseline did not reset chain: %+v", chain)
	}
	if _, err := host.RespondReviewCheckin(testContext(t), store.RespondDecisionInput{SessionID: session, DecisionID: card, Kind: core.DecisionResponseKindOption, OptionID: "continue"}, "/workspace/app", 3); err != nil {
		t.Fatal(err)
	}
	if chain := environment.storedState().ReviewChains["/workspace/app"]; chain.Round != 0 || chain.IsArmed() {
		t.Fatalf("answer rearmed chain: %+v", chain)
	}
	gaShutdown(t, host)
}

func TestOldCardCannotUnlockNewChainSameRound(t *testing.T) {
	session := testSessionID("old-card-new-chain")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	var state core.TurnReviewState
	for _, id := range []string{"a", "b", "new"} {
		state.RecordFindingsRound([]string{"/repo"}, id)
	}
	newCard := core.ReviewCheckinDecisionID("new", "/repo")
	chain := state.ReviewChains["/repo"]
	chain.CheckinDecisionID = &newCard
	state.ReviewChains["/repo"] = chain
	environment.setState(state)
	host := SpawnIn(manager.control, pushConfig(), environment)
	oldCard := core.ReviewCheckinDecisionID("old", "/repo")
	if _, err := host.RespondReviewCheckin(testContext(t), store.RespondDecisionInput{SessionID: session, DecisionID: oldCard, Kind: core.DecisionResponseKindOption, OptionID: "continue"}, "/repo", 3); err != nil {
		t.Fatal(err)
	}
	if got := environment.storedState().ReviewChains["/repo"]; !got.IsArmed() || got.CheckinDecisionID == nil || *got.CheckinDecisionID != newCard {
		t.Fatalf("old card cleared new gate: %#v", got)
	}
	if _, err := host.RespondReviewCheckin(testContext(t), store.RespondDecisionInput{SessionID: session, DecisionID: newCard, Kind: core.DecisionResponseKindOption, OptionID: "continue"}, "/repo", 3); err != nil {
		t.Fatal(err)
	}
	if got := environment.storedState().ReviewChains["/repo"]; got.IsArmed() {
		t.Fatalf("new card did not clear gate: %#v", got)
	}
	gaShutdown(t, host)
}

func TestRetainSessionsDoesNotCancelUnrelatedSessionOpenedDuringCheckinSave(t *testing.T) {
	ctx := testContext(t)
	sessionA := testSessionID("retain-checkin-a")
	sessionB := testSessionID("retain-checkin-b")
	card := core.ReviewCheckinDecisionID("three", "/repo-a")

	newState := func() *HostState {
		var reviewState core.TurnReviewState
		for _, id := range []string{"one", "two", "three"} {
			reviewState.RecordFindingsRound([]string{"/repo-a"}, id)
		}
		chain := reviewState.ReviewChains["/repo-a"]
		chain.CheckinDecisionID = &card
		reviewState.ReviewChains["/repo-a"] = chain
		return &HostState{
			Config:              pushConfig(),
			Environment:         newFakeEnvironment(),
			Reviews:             map[ReviewKey]*ReviewSlot{},
			PendingOpen:         map[ReviewKey]*PendingOpen{},
			Closing:             map[ReviewKey]struct{}{},
			ReviewState:         map[string]*SessionReviews{sessionA: {Part: reviewState}},
			Sessions:            map[string]*SessionWatch{sessionA: {}},
			ReviewOpen:          map[string]*ReviewOpenSync{},
			PendingRootCheckins: map[string][]HostEvent{sessionA: nil},
			StartupReady:        true,
		}
	}

	t.Run("older retain before B opens does not cancel B while pruning removed A", func(t *testing.T) {
		state := newState()
		// Older snapshot excludes both A and B (B does not exist yet).
		state.Handle(ctx, HostEventRetain{Live: map[string]struct{}{}})

		// B becomes live after that snapshot and opens a review while A's save is still pending.
		state.Sessions[sessionB] = &SessionWatch{}
		state.ReviewState[sessionB] = &SessionReviews{}
		keyB := ReviewKey{SessionID: sessionB, ReviewID: "rev-b"}
		state.Reviews[keyB] = &ReviewSlot{Epoch: 1}

		// A's check-in save completes; deferred cleanup must prune only A, leaving B's review intact.
		state.Handle(ctx, HostEventRootCheckinSaved{
			SessionID:  sessionA,
			Root:       "/repo-a",
			Round:      3,
			DecisionID: card,
			Changed:    true,
		})
		if _, aliveB := state.Reviews[keyB]; !aliveB {
			t.Fatal("older retain snapshot cancelled unrelated session B's review")
		}
		if _, watchedB := state.Sessions[sessionB]; !watchedB {
			t.Fatal("older retain snapshot dropped unrelated session B")
		}
		if _, watchedA := state.Sessions[sessionA]; watchedA {
			t.Fatal("removed session A was not pruned after its check-in save completed")
		}
		if _, heldA := state.ReviewState[sessionA]; heldA {
			t.Fatal("removed session A kept idle review state after its check-in save completed")
		}
	})

	t.Run("reviving A before its save finishes cancels deferred cleanup for A", func(t *testing.T) {
		state := newState()
		state.Handle(ctx, HostEventRetain{Live: map[string]struct{}{}})
		state.Handle(ctx, HostEventRetain{Live: map[string]struct{}{sessionA: {}}})
		state.Handle(ctx, HostEventRootCheckinSaved{
			SessionID:  sessionA,
			Root:       "/repo-a",
			Round:      3,
			DecisionID: card,
			Changed:    true,
		})
		if _, watchedA := state.Sessions[sessionA]; !watchedA {
			t.Fatal("revived session A was pruned by an older retain snapshot")
		}
		owner, heldA := state.ReviewState[sessionA]
		if !heldA {
			t.Fatal("revived session A lost its review state")
		}
		if got := owner.Part.ReviewChains["/repo-a"]; got.IsArmed() {
			t.Fatalf("revived session A gate remained armed: %#v", got)
		}
	})
}

func TestFailedLandingOpenReplaysCheckinApproval(t *testing.T) {
	for _, kind := range []string{"supervisor", "card", "root"} {
		t.Run(kind, func(t *testing.T) {
			session, root, card := "session", "/repo", "card"
			chain := core.ReviewChainState{Round: 3}
			if kind == "card" {
				chain.CheckinDecisionID = &card
			}
			key := ReviewKey{SessionID: session, ReviewID: "pending"}
			pending := &PendingOpen{Landed: []string{root}, Cancel: async.NewCancellationToken()}
			lane := async.NewUnbounded[PersistenceRequest]()
			state := &HostState{StartupReady: true, Shared: &HostShared{}, Environment: newFakeEnvironment(), Config: pushConfig(), Persistence: lane,
				ReviewState: map[string]*SessionReviews{session: {Part: core.TurnReviewState{ReviewChains: map[string]core.ReviewChainState{root: chain}}}}, PendingOpen: map[ReviewKey]*PendingOpen{key: pending}}
			var event HostEvent
			switch kind {
			case "supervisor":
				event = HostEventRecordSupervisorCheckin{SessionID: session}
			case "root":
				reply, _ := async.NewOneshot[error]()
				event = HostEventRecordRootCheckin{SessionID: session, Root: root, Round: 3, Reply: reply}
			case "card":
				reply, _ := async.NewOneshot[async.Result[store.RespondDecisionOutcome]]()
				event = HostEventRespondReviewCheckin{In: store.RespondDecisionInput{SessionID: session, DecisionID: card}, Root: root, Round: 3, Reply: reply}
			}
			state.Handle(t.Context(), event)
			if len(pending.WaitingCheckins) != 1 || !lane.IsEmpty() {
				t.Fatal("approval did not wait for landing")
			}
			state.Handle(t.Context(), HostEventStateSaved{SessionID: session, Completion: PersistenceCompletionOpen{ReviewID: key.ReviewID}, Result: errors.New("disk failure")})
			var saved *PersistenceRequestSaveRootCheckin
			for !lane.IsEmpty() {
				next, _, _ := lane.TryRecv()
				if request, ok := next.(PersistenceRequestSaveRootCheckin); ok {
					saved = &request
				}
			}
			if saved == nil || saved.State == nil {
				t.Fatal("approval was not replayed with a review state")
			}
			if kind == "supervisor" {
				if len(saved.SupervisorRoots) != 1 || saved.SupervisorRoots[0] != root {
					t.Fatalf("missing supervisor approval: %#v", saved)
				}
			} else if got := saved.State.ReviewChains[root]; got.IsArmed() {
				t.Fatalf("approval lost: %#v", got)
			}
			state.Handle(t.Context(), HostEventRootCheckinSaved{SessionID: session, Root: root, Round: 3, DecisionID: saved.DecisionID, Supervisor: saved.Supervisor, SupervisorRoots: saved.SupervisorRoots, Changed: saved.Changed, Response: saved.Response, Reply: saved.Reply})
			if got := state.ReviewState[session].Part.ReviewChains[root]; got.IsArmed() {
				t.Fatalf("committed approval not applied: %#v", got)
			}
		})
	}
}
