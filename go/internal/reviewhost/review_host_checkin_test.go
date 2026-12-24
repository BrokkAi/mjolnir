package reviewhost

import (
	"errors"
	"fmt"
	"github.com/BrokkAi/mjolnir/go/internal/async"
	"reflect"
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
	user, parent, cardTarget, card := core.ReviewCheckinTargetUser, core.ReviewCheckinTargetParent, core.ReviewCheckinTargetCard, "dec_review_card"
	environment := newFakeEnvironment()
	environment.cards[card] = core.DecisionCard{DecisionID: card, SessionID: "s", Status: core.DecisionCardStatusOpen}
	state := &HostState{Environment: environment, ReviewState: map[string]*SessionReviews{"s": {Part: core.TurnReviewState{ReviewChains: map[string]core.ReviewChainState{
		"/card":       {Round: 3, CheckinDecisionID: &card, CheckinTarget: &user},
		"/parent":     {Round: 3, CheckinTarget: &parent},
		"/direct":     {Round: 3, CheckinTarget: &user},
		"/needs-card": {Round: 3, CheckinTarget: &cardTarget},
		"/legacy":     {Round: 3},
	}}}}}
	for _, tc := range []struct {
		root            string
		present, absent []string
	}{
		{"/card", []string{"dec_review_card", "append_decision_context", "Continue independent work"}, []string{"handback"}},
		{"/parent", []string{"handback", "parent"}, []string{"append_decision_context"}},
		{"/direct", []string{"user", "end your turn"}, []string{"append_decision_context", "handback"}},
		{"/needs-card", []string{"propose_decision", "review_checkin"}, []string{"end your turn", "handback"}},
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
		t.Fatalf("queued supervisor reply cleared card gate: %v", err)
	}
	saved := environment.storedState()
	chain := saved.ReviewChains["/workspace/app"]
	if !chain.IsArmed() || chain.CheckinDecisionID != nil || chain.CheckinTarget == nil || *chain.CheckinTarget != core.ReviewCheckinTargetCard {
		t.Fatalf("delivery metadata lost: %#v", chain)
	}
	gaShutdown(t, host)
}

// Hard-won: #1943: set_baseline cleared a paused check-in nobody had answered.
func TestBaselineWaitsForCheckinAnswer(t *testing.T) {
	for _, tc := range []struct {
		name     string
		protocol uint32
	}{
		{"current worker", core.RelayProtocolVersion},
		{"worker that cannot name the repository", core.RelayConcurrentReviewProtocol - 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session := testSessionID("baseline-waits-for-checkin")
			manager := newFakeManager(t, session)
			environment := newFakeEnvironment()
			pendingPushFindings(environment)
			state := environment.storedState()
			for _, id := range []string{"one", "two", "three"} {
				state.RecordFindingsRound([]string{"/workspace/app"}, id)
			}
			card := "dec_three"
			chain := state.ReviewChains["/workspace/app"]
			chain.CheckinDecisionID = &card
			state.ReviewChains["/workspace/app"] = chain
			environment.setState(state)
			environment.cards[card] = core.DecisionCard{DecisionID: card, SessionID: session, Status: core.DecisionCardStatusOpen}
			before := environment.storedState()
			host := SpawnIn(manager.control, pushConfig(), environment)
			publishRelayProtocol(t, manager, session, tc.protocol)

			request := groupCSetBase(t, host, session, "abc1234", nil)
			if ConcurrentReviews(tc.protocol) {
				_, action, reply := manager.nextReviewer(func(_ *string, action client.ReviewerAction) bool {
					_, ok := action.(client.ReviewerActionResolveRepositories)
					return ok
				})
				groupCMustSend(t, reply, answerFor(action))
			}
			if refusal := groupCRefused(t, awaitPush(t, request)); !strings.Contains(refusal, "Review paused for /workspace/app") || !strings.Contains(refusal, card) {
				t.Fatalf("the refusal names the paused repository and its card: %s", refusal)
			}
			if extra := manager.tryNext(50 * time.Millisecond); extra != nil {
				t.Fatalf("a refused base move reached the worker: %T", extra)
			}
			if after := environment.storedState(); !reflect.DeepEqual(after, before) {
				t.Fatalf("a refused base move changed the stored state: %+v, want %+v", after, before)
			}

			if _, err := host.RespondReviewCheckin(testContext(t), store.RespondDecisionInput{SessionID: session, DecisionID: card, Kind: core.DecisionResponseKindOption, OptionID: "continue"}, "/workspace/app", 3); err != nil {
				t.Fatal(err)
			}
			request = groupCSetBase(t, host, session, "abc1234", nil)
			_, _, reply := manager.nextReviewer(func(_ *string, action client.ReviewerAction) bool {
				_, ok := action.(client.ReviewerActionSetReviewBase)
				return ok
			})
			groupCMustSend(t, reply, accepted(client.ReviewerOutcomeReviewBaseSet{Changed: true, Root: "/workspace/app", Commit: "abc1234", Tree: "tree"}))
			groupCAccepted(t, awaitPush(t, request))
			if chain := environment.storedState().ReviewChains["/workspace/app"]; chain.Round != 0 || chain.CheckinDecisionID != nil || chain.CheckinTarget != nil {
				t.Fatalf("baseline did not reset chain: %+v", chain)
			}
			gaShutdown(t, host)
		})
	}
}

// A landed commit, or a base move under an older daemon, can restart a chain
// while its card is still open.
func TestAnswerAfterChainResetLeavesTheNewChainAlone(t *testing.T) {
	session := testSessionID("answer-after-reset")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	var state core.TurnReviewState
	for _, id := range []string{"one", "two", "three"} {
		state.RecordFindingsRound([]string{"/workspace/app"}, id)
	}
	state.ResetReviewRounds("/workspace/app")
	environment.setState(state)
	host := SpawnIn(manager.control, pushConfig(), environment)
	if _, err := host.RespondReviewCheckin(testContext(t), store.RespondDecisionInput{SessionID: session, DecisionID: "dec_three", Kind: core.DecisionResponseKindOption, OptionID: "continue"}, "/workspace/app", 3); err != nil {
		t.Fatal(err)
	}
	if chain := environment.storedState().ReviewChains["/workspace/app"]; chain.Round != 0 || chain.CheckedInRound != 0 || chain.IsArmed() {
		t.Fatalf("the late answer changed the new chain: %+v", chain)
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
	newCard := "dec_new"
	chain := state.ReviewChains["/repo"]
	chain.CheckinDecisionID = &newCard
	state.ReviewChains["/repo"] = chain
	environment.setState(state)
	environment.cards[newCard] = core.DecisionCard{DecisionID: newCard, SessionID: session, Status: core.DecisionCardStatusOpen}
	host := SpawnIn(manager.control, pushConfig(), environment)
	oldCard := "dec_old"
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
	card := "dec_three"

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

func TestBespokeReviewCheckinLifecycle(t *testing.T) {
	session := testSessionID("bespoke-checkin")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	var state core.TurnReviewState
	for _, id := range []string{"one", "two", "three"} {
		state.RecordFindingsRound([]string{"/repo"}, id)
	}
	target := core.ReviewCheckinTargetCard
	chain := state.ReviewChains["/repo"]
	chain.CheckinTarget = &target
	state.ReviewChains["/repo"] = chain
	environment.setState(state)
	host := SpawnIn(manager.control, pushConfig(), environment)
	host.RecordSupervisorCheckin(session)
	proposal := core.DecisionProposalInput{ReviewCheckin: true, Headline: "Which cache design?", Options: []core.DecisionOption{{ID: "drop_cache", Label: "Drop cache", Consequence: "Simpler updates"}, {ID: "keep_cache", Label: "Keep cache", Consequence: "Lower latency"}}}
	in := store.ProposeDecisionInput{SessionID: session, RequestID: "first", Proposal: proposal}
	first, err := host.ProposeReviewCheckin(testContext(t), in)
	if err != nil || first.Card.ReviewRoot != "/repo" {
		t.Fatalf("proposal: %#v %v", first, err)
	}
	if got := environment.storedState().ReviewChains["/repo"]; got.CheckinDecisionID == nil || *got.CheckinDecisionID != first.Card.DecisionID {
		t.Fatalf("binding: %#v", got)
	}
	host.RecordSupervisorCheckin(session)
	second := in
	second.RequestID = "second"
	second.Proposal.ReviewRoot = "/repo/"
	replacement, err := host.ProposeReviewCheckin(testContext(t), second)
	if err != nil {
		t.Fatal(err)
	}
	old, _, _ := environment.LoadDecisionCard(session, first.Card.DecisionID)
	if old.Status != core.DecisionCardStatusWithdrawn {
		t.Fatalf("old card: %#v", old)
	}
	out, err := host.WithdrawReviewCheckin(testContext(t), session, replacement.Card.DecisionID, "/repo", 3)
	if err != nil || out.Status != "withdrawn" {
		t.Fatalf("withdrawal: %#v %v", out, err)
	}
	if got := environment.storedState().ReviewChains["/repo"]; !got.IsArmed() || got.CheckinDecisionID != nil {
		t.Fatalf("withdrawal disarmed gate: %#v", got)
	}
	host.RecordSupervisorCheckin(session)
	third := in
	third.RequestID = "third"
	card, err := host.ProposeReviewCheckin(testContext(t), third)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = host.RespondReviewCheckin(testContext(t), store.RespondDecisionInput{SessionID: session, DecisionID: card.Card.DecisionID, Kind: core.DecisionResponseKindOption, OptionID: "drop_cache"}, "/repo", 3); err != nil {
		t.Fatal(err)
	}
	replay, err := host.ProposeReviewCheckin(testContext(t), third)
	if err != nil || replay.Card.Status != core.DecisionCardStatusAnswered {
		t.Fatalf("answered replay: %#v %v", replay, err)
	}
	if got := environment.storedState().ReviewChains["/repo"]; got.IsArmed() {
		t.Fatalf("replay rearmed gate: %#v", got)
	}
	gaShutdown(t, host)
}

func TestReviewCheckinRootSelection(t *testing.T) {
	user, parent := core.ReviewCheckinTargetUser, core.ReviewCheckinTargetParent
	state := core.TurnReviewState{ReviewChains: map[string]core.ReviewChainState{"/a": {Round: 3, CheckinTarget: &user}, "/b": {Round: 6, CheckinTarget: &user}, "/parent": {Round: 3, CheckinTarget: &parent}}}
	if _, _, err := reviewCheckinRoot(state, ""); err == nil || !strings.Contains(err.Error(), "/a") || !strings.Contains(err.Error(), "/b") || !strings.Contains(err.Error(), "review_root") {
		t.Fatalf("multiple roots: %v", err)
	}
	if _, _, err := reviewCheckinRoot(state, "/parent"); err == nil || !strings.Contains(err.Error(), "handback") {
		t.Fatalf("parent: %v", err)
	}
	root, round, err := reviewCheckinRoot(state, "/b/")
	if err != nil || root != "/b" || round != 6 {
		t.Fatalf("selection: %s %d %v", root, round, err)
	}
	spaced := core.TurnReviewState{ReviewChains: map[string]core.ReviewChainState{
		"/work/repo":  {Round: 3, CheckinTarget: &user},
		"/work/repo ": {Round: 6, CheckinTarget: &user},
	}}
	root, round, err = reviewCheckinRoot(spaced, "/work/repo ")
	if err != nil || root != "/work/repo " || round != 6 {
		t.Fatalf("trailing-space root: %q %d %v", root, round, err)
	}
	root, round, err = reviewCheckinRoot(spaced, "/work/repo /")
	if err != nil || root != "/work/repo " || round != 6 {
		t.Fatalf("normalized trailing-space root: %q %d %v", root, round, err)
	}
	if _, _, err := reviewCheckinRoot(core.TurnReviewState{}, ""); err == nil || !strings.Contains(err.Error(), "No review") {
		t.Fatalf("no gate: %v", err)
	}
}

func TestReviewCheckinCardEventsWaitForGateBarriers(t *testing.T) {
	session := "session"
	proposalReply, _ := async.NewOneshot[async.Result[store.ProposeDecisionOutcome]]()
	withdrawReply, _ := async.NewOneshot[async.Result[store.WithdrawDecisionOutcome]]()
	events := []HostEvent{
		HostEventProposeReviewCheckin{In: store.ProposeDecisionInput{SessionID: session, RequestID: "new"}, Reply: proposalReply},
		HostEventWithdrawReviewCheckin{SessionID: session, DecisionID: "dec_old", Reply: withdrawReply},
	}
	for _, event := range events {
		t.Run(fmt.Sprintf("%T", event), func(t *testing.T) {
			state := &HostState{PendingRootCheckins: map[string][]HostEvent{session: nil}}
			if !state.deferDuringRootCheckin(event) || len(state.PendingRootCheckins[session]) != 1 {
				t.Fatal("did not wait for root check-in")
			}
			delivery := &pendingDeliveryBarrier{}
			state = &HostState{PendingDeliveries: map[string]*pendingDeliveryBarrier{session: delivery}}
			if !state.deferDuringRootCheckin(event) || len(delivery.Events) != 1 {
				t.Fatal("did not wait for verdict delivery")
			}
			pending := &PendingOpen{Landed: []string{"/repo"}}
			state = &HostState{PendingOpen: map[ReviewKey]*PendingOpen{{SessionID: session, ReviewID: "review"}: pending}}
			if !state.deferDuringLandingOpen(event) || len(pending.WaitingCheckins) != 1 {
				t.Fatal("did not wait for landing")
			}
		})
	}
}

func TestWithdrawLegacyReviewCheckinKeepsCardGate(t *testing.T) {
	session := testSessionID("legacy-card-withdraw")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	target := core.ReviewCheckinTargetUser
	id := "dec_review_legacy"
	state := core.TurnReviewState{ReviewChains: map[string]core.ReviewChainState{"/repo": {Round: 3, CheckinTarget: &target, CheckinDecisionID: &id}}}
	environment.setState(state)
	environment.mu.Lock()
	environment.cards[id] = core.DecisionCard{DecisionID: id, SessionID: session, Kind: core.DecisionCardKindReviewCheckin, Status: core.DecisionCardStatusOpen, ReviewRoot: "/repo", ReviewRound: 3}
	environment.mu.Unlock()
	host := SpawnIn(manager.control, pushConfig(), environment)
	if _, err := host.WithdrawReviewCheckin(testContext(t), session, id, "/repo", 3); err != nil {
		t.Fatal(err)
	}
	host.RecordSupervisorCheckin(session)
	proposal := store.ProposeDecisionInput{SessionID: session, RequestID: "new", Proposal: core.DecisionProposalInput{ReviewCheckin: true, Headline: "Choose", Options: []core.DecisionOption{{ID: "drop", Label: "Drop cache"}}}}
	out, err := host.ProposeReviewCheckin(testContext(t), proposal)
	if err != nil {
		t.Fatal(err)
	}
	got := environment.storedState().ReviewChains["/repo"]
	if !got.IsArmed() || got.CheckinTarget == nil || *got.CheckinTarget != core.ReviewCheckinTargetCard || got.CheckinDecisionID == nil || *got.CheckinDecisionID != out.Card.DecisionID {
		t.Fatalf("gate: %#v", got)
	}
	gaShutdown(t, host)
}

func TestSuspendedCheckinHealsAndRemainsArmed(t *testing.T) {
	session := testSessionID("suspended-checkin-heal")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	var state core.TurnReviewState
	for _, id := range []string{"one", "two", "three"} {
		state.RecordFindingsRound([]string{"/repo"}, id)
	}
	chain := state.ReviewChains["/repo"]
	id := "dec_withdrawn"
	chain.CheckinDecisionID = &id
	target := core.ReviewCheckinTargetCard
	chain.CheckinTarget = &target
	state.ReviewChains["/repo"] = chain
	environment.setState(state)
	environment.cards[id] = core.DecisionCard{DecisionID: id, SessionID: session, Status: core.DecisionCardStatusOpen}
	host := SpawnIn(manager.control, pushConfig(), environment)
	if err := host.NotifySessionSuspended(testContext(t), session); err != nil {
		t.Fatal(err)
	}
	environment.mu.Lock()
	card := environment.cards[id]
	card.Status = core.DecisionCardStatusWithdrawn
	environment.cards[id] = card
	environment.mu.Unlock()
	if err := host.NotifySessionSuspended(testContext(t), session); err != nil {
		t.Fatal(err)
	}
	waitUntilPersistenceCatchesUp(t, host, environment)
	got := environment.storedState().ReviewChains["/repo"]
	if !got.IsArmed() || got.CheckinDecisionID != nil || got.CheckinTarget == nil || *got.CheckinTarget != core.ReviewCheckinTargetCard {
		t.Fatalf("healed chain: %+v", got)
	}
	owner := &HostState{Environment: environment, ReviewState: map[string]*SessionReviews{session: {Part: environment.storedState()}}}
	if refusal := owner.CheckinRefusal(session, []string{"/repo"}); refusal == nil || !strings.Contains(refusal.Error(), "propose_decision") {
		t.Fatalf("next review did not ask for a fresh card: %v", refusal)
	}
	gaShutdown(t, host)
}

func TestReloadHealsWithdrawnCheckin(t *testing.T) {
	session := testSessionID("reload-withdrawn-checkin")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	var state core.TurnReviewState
	for _, id := range []string{"one", "two", "three"} {
		state.RecordFindingsRound([]string{"/repo"}, id)
	}
	chain := state.ReviewChains["/repo"]
	id := "dec_withdrawn"
	chain.CheckinDecisionID = &id
	target := core.ReviewCheckinTargetCard
	chain.CheckinTarget = &target
	state.ReviewChains["/repo"] = chain
	environment.setState(state)
	environment.cards[id] = core.DecisionCard{DecisionID: id, SessionID: session, Status: core.DecisionCardStatusWithdrawn}
	host := SpawnIn(manager.control, pushConfig(), environment)
	if err := host.NotifySessionSuspended(testContext(t), session); err != nil {
		t.Fatal(err)
	}
	waitUntilPersistenceCatchesUp(t, host, environment)
	got := environment.storedState().ReviewChains["/repo"]
	if !got.IsArmed() || got.CheckinDecisionID != nil || got.CheckinTarget == nil || *got.CheckinTarget != core.ReviewCheckinTargetCard {
		t.Fatalf("reloaded chain: %+v", got)
	}
	gaShutdown(t, host)
}
