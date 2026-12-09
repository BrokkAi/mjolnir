package reviewhost

import (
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
	if _, exists := environment.storedState().ReviewChains["/workspace/app"]; exists {
		t.Fatal("baseline did not clear chain")
	}
	if _, err := host.RespondReviewCheckin(testContext(t), store.RespondDecisionInput{SessionID: session, DecisionID: card, Kind: core.DecisionResponseKindOption, OptionID: "continue"}, "/workspace/app", 3); err != nil {
		t.Fatal(err)
	}
	if _, exists := environment.storedState().ReviewChains["/workspace/app"]; exists {
		t.Fatal("answer rearmed chain")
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
