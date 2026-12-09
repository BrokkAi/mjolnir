package reviewhost

import (
	"slices"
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

func TestSupervisorCheckinSaveFailureKeepsGateAndCards(t *testing.T) {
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
	environment.mu.Lock()
	withdrawn := append([]string(nil), environment.withdrawnRoots...)
	environment.mu.Unlock()
	if len(withdrawn) != 0 {
		t.Fatalf("failed save withdrew cards: %v", withdrawn)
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

func TestBaselineSaveFailureKeepsCardGateArmed(t *testing.T) {
	session := testSessionID("baseline-gate-failure")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	pendingPushFindings(environment)
	state := environment.storedState()
	for _, id := range []string{"one", "two", "three"} {
		state.RecordFindingsRound([]string{"/workspace/app"}, id)
	}
	card, target := "dec_review_card", core.ReviewCheckinTargetUser
	chain := state.ReviewChains["/workspace/app"]
	chain.CheckinDecisionID = &card
	chain.CheckinTarget = &target
	state.ReviewChains["/workspace/app"] = chain
	environment.setState(state)
	host := SpawnIn(manager.control, pushConfig(), environment)
	request := groupCSetBase(t, host, session, "abc1234", nil)
	_, _, reply := manager.nextReviewer(func(_ *string, action client.ReviewerAction) bool {
		_, ok := action.(client.ReviewerActionSetReviewBase)
		return ok
	})
	environment.mu.Lock()
	environment.saveError = strPtr("injected baseline save failure")
	environment.mu.Unlock()
	groupCMustSend(t, reply, accepted(client.ReviewerOutcomeReviewBaseSet{Changed: true, Root: "/workspace/app", Commit: "abc1234", Tree: "tree"}))
	if outcome := awaitPush(t, request); outcome.err == nil {
		t.Fatal("baseline save failure was accepted")
	}
	if _, err := host.OverridePush(testContext(t), session, nil, oneOverride("no")); err == nil || !strings.Contains(err.Error(), "Review paused") {
		t.Fatalf("failed save cleared gate: %v", err)
	}
	ctx := testContext(t)
	started := make(chan error, 1)
	go func() { started <- host.Start(ctx, session) }()
	answerOverrideCapture(t, manager, []core.RepoDelta{pushDelta("/workspace/app", "new")})
	if err := <-started; err == nil || !strings.Contains(err.Error(), "Review paused") {
		t.Fatalf("request_review escaped the gate: %v", err)
	}
	saved := environment.storedState()
	if len(saved.ArmedRoots([]string{"/workspace/app"})) != 1 {
		t.Fatal("failed save cleared persisted gate")
	}
	if _, err := host.RespondReviewCheckin(testContext(t), store.RespondDecisionInput{SessionID: session, DecisionID: card, Kind: core.DecisionResponseKindOption, OptionID: "continue"}, "/workspace/app", 3); err != nil {
		t.Fatal(err)
	}
	saved = environment.storedState()
	if len(saved.ArmedRoots([]string{"/workspace/app"})) != 0 {
		t.Fatal("card answer did not unlock after failed baseline")
	}
	gaShutdown(t, host)
}

func TestBaselineSaveCompletesBeforeShutdown(t *testing.T) {
	session := testSessionID("baseline-gate-shutdown")
	manager := newFakeManager(t, session)
	environment := newFakeEnvironment()
	var state core.TurnReviewState
	for _, id := range []string{"one", "two", "three"} {
		state.RecordFindingsRound([]string{"/workspace/app"}, id)
	}
	card, target := "dec_review_card", core.ReviewCheckinTargetUser
	chain := state.ReviewChains["/workspace/app"]
	chain.CheckinDecisionID = &card
	chain.CheckinTarget = &target
	state.ReviewChains["/workspace/app"] = chain
	environment.setState(state)
	host := SpawnIn(manager.control, pushConfig(), environment)
	request := groupCSetBase(t, host, session, "abc1234", nil)
	_, _, reply := manager.nextReviewer(func(_ *string, action client.ReviewerAction) bool {
		_, ok := action.(client.ReviewerActionSetReviewBase)
		return ok
	})
	gate := environment.blockSaves()
	defer gate.release()
	groupCMustSend(t, reply, accepted(client.ReviewerOutcomeReviewBaseSet{Changed: true, Root: "/workspace/app", Commit: "abc1234", Tree: "tree"}))
	gate.awaitEntered(t)
	ctx := testContext(t)
	shutdown := make(chan error, 1)
	go func() { shutdown <- host.Shutdown(ctx) }()
	select {
	case err := <-shutdown:
		t.Fatalf("shutdown overtook baseline save: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	gate.release()
	if err := <-shutdown; err != nil {
		t.Fatal(err)
	}
	_ = awaitPush(t, request)
	saved := environment.storedState()
	if len(saved.ArmedRoots([]string{"/workspace/app"})) != 0 {
		t.Fatal("baseline did not clear gate")
	}
	environment.mu.Lock()
	roots := append([]string(nil), environment.withdrawnRoots...)
	environment.mu.Unlock()
	if len(roots) != 1 || roots[0] != "/workspace/app" {
		t.Fatalf("withdrawals %v", roots)
	}
}

func TestBaselineDrainAdmission(t *testing.T) {
	t.Run("drain before ref update", func(t *testing.T) {
		session := testSessionID("baseline-drain-before")
		manager := newFakeManager(t, session)
		environment := newFakeEnvironment()
		host := SpawnIn(manager.control, pushConfig(), environment)
		waitUntilPersistenceCatchesUp(t, host, environment)
		gate := core.UpgradeGate()
		gate.BeginDraining()
		defer gate.ExpireDrainForTest()
		request := groupCSetBase(t, host, session, "abc1234", nil)
		_, action, reply := manager.nextReviewer(func(_ *string, a client.ReviewerAction) bool {
			_, ok := a.(client.ReviewerActionResolveRepositories)
			return ok
		})
		groupCMustSend(t, reply, answerFor(action))
		if outcome := awaitPush(t, request); outcome.err == nil {
			t.Fatal("baseline admitted during drain")
		}
		if extra := manager.tryNext(50 * time.Millisecond); extra != nil {
			t.Fatalf("worker received ref update during drain: %T", extra)
		}
		gate.ExpireDrainForTest()
		gaShutdown(t, host)
	})
	t.Run("drain after admission", func(t *testing.T) {
		session := testSessionID("baseline-drain-after")
		manager := newFakeManager(t, session)
		environment := newFakeEnvironment()
		var state core.TurnReviewState
		for _, id := range []string{"one", "two", "three"} {
			state.RecordFindingsRound([]string{"/workspace/app"}, id)
		}
		card, target := "dec_review_card", core.ReviewCheckinTargetUser
		chain := state.ReviewChains["/workspace/app"]
		chain.CheckinDecisionID = &card
		chain.CheckinTarget = &target
		state.ReviewChains["/workspace/app"] = chain
		environment.setState(state)
		host := SpawnIn(manager.control, pushConfig(), environment)
		waitUntilPersistenceCatchesUp(t, host, environment)
		request := groupCSetBase(t, host, session, "abc1234", nil)
		_, _, reply := manager.nextReviewer(func(_ *string, a client.ReviewerAction) bool {
			_, ok := a.(client.ReviewerActionSetReviewBase)
			return ok
		})
		gate := core.UpgradeGate()
		hold, err := core.UpgradeActivity("test handoff hold")
		if err != nil {
			t.Fatal(err)
		}
		defer hold.Release()
		gate.BeginDraining()
		defer gate.ExpireDrainForTest()
		if slices.Contains(gate.ActiveLabels(), "push review baseline") {
			t.Fatalf("worker queue held admission: %v", gate.ActiveLabels())
		}
		saveGate := environment.blockSaves()
		defer saveGate.release()
		groupCMustSend(t, reply, accepted(client.ReviewerOutcomeReviewBaseSet{Changed: true, Root: "/workspace/app", Commit: "abc1234", Tree: "tree"}))
		saveGate.awaitEntered(t)
		if !slices.Contains(gate.ActiveLabels(), "push review baseline state") {
			t.Fatalf("missing local save admission: %v", gate.ActiveLabels())
		}
		saveGate.release()
		if outcome := awaitPush(t, request); outcome.err != nil {
			t.Fatalf("admitted baseline failed during drain: %v", outcome.err)
		}
		saved := environment.storedState()
		if len(saved.ArmedRoots([]string{"/workspace/app"})) != 0 {
			t.Fatal("gate remained armed")
		}
		environment.mu.Lock()
		roots := append([]string(nil), environment.withdrawnRoots...)
		environment.mu.Unlock()
		if !slices.Equal(roots, []string{"/workspace/app"}) {
			t.Fatalf("withdrawals %v", roots)
		}
		gate.ExpireDrainForTest()
		gaShutdown(t, host)
	})
}

func TestReviewBaseRecoveryBeforeCheckinRefusal(t *testing.T) {
	for _, scenario := range []string{"recovered", "partial", "save failure"} {
		t.Run(scenario, func(t *testing.T) {
			session := testSessionID("base-recovery-" + strings.ReplaceAll(scenario, " ", "-"))
			manager := newFakeManager(t, session)
			environment := newFakeEnvironment()
			var state core.TurnReviewState
			roots := []string{"/repo-a"}
			if scenario == "partial" {
				roots = append(roots, "/repo-b")
			}
			old := "none"
			user := core.ReviewCheckinTargetUser
			for _, id := range []string{"one", "two", "three"} {
				state.RecordFindingsRoundWithBases(roots, id, map[string]*string{"/repo-a": &old, "/repo-b": &old})
			}
			for _, root := range roots {
				card := "card-" + root
				chain := state.ReviewChains[root]
				chain.CheckinDecisionID = &card
				chain.CheckinTarget = &user
				state.ReviewChains[root] = chain
			}
			state.DeclineFindings([]core.ReviewOverride{{Finding: "old finding", Reason: "reason"}}, roots)
			environment.setState(state)
			host := SpawnIn(manager.control, pushConfig(), environment)
			if scenario == "recovered" {
				fresh := "full:new"
				delta := groupCRepoDelta("/repo-a")
				delta.ReviewBase = &fresh
				_ = openCommitReviewWithDelta(t, manager, host, environment, false, &delta)
			} else {
				request := groupCBegin(t, host, session, ReviewScopeWorkspace{})
				_, reply := groupCNextCapture(manager)
				fresh := "full:new"
				first := groupCRepoDelta("/repo-a")
				first.ReviewBase = &fresh
				deltas := []core.RepoDelta{first}
				if scenario == "partial" {
					second := groupCRepoDelta("/repo-b")
					second.ReviewBase = &old
					deltas = append(deltas, second)
				}
				if scenario == "save failure" {
					environment.mu.Lock()
					environment.saveError = strPtr("injected reconciliation failure")
					environment.mu.Unlock()
				}
				groupCMustSend(t, reply, accepted(client.ReviewerOutcomeDelta{Repositories: deltas}))
				outcome := awaitPush(t, request)
				if outcome.err == nil {
					t.Fatal("expected refusal")
				}
				if scenario == "partial" && !strings.Contains(outcome.err.Error(), "/repo-b") {
					t.Fatalf("wrong gate refusal: %v", outcome.err)
				}
				if scenario == "save failure" && !strings.Contains(outcome.err.Error(), "injected reconciliation failure") {
					t.Fatalf("wrong save failure: %v", outcome.err)
				}
			}
			saved := environment.storedState()
			environment.mu.Lock()
			withdrawn := append([]string(nil), environment.withdrawnRoots...)
			environment.mu.Unlock()
			if scenario == "save failure" {
				if len(saved.ArmedRoots([]string{"/repo-a"})) != 1 || len(withdrawn) != 0 {
					t.Fatalf("failure escaped gate: %#v %v", saved, withdrawn)
				}
				waitUntil(t, "release background hold", func() bool { return environment.live() == 0 })
			} else {
				if _, exists := saved.ReviewChains["/repo-a"]; exists || !slices.Equal(withdrawn, []string{"/repo-a"}) {
					t.Fatalf("reconciliation: %#v withdrawals %v", saved, withdrawn)
				}
				if scenario == "partial" && len(saved.ArmedRoots([]string{"/repo-b"})) != 1 {
					t.Fatal("other root was cleared")
				}
				for _, entry := range saved.DeclinedFindings {
					if entry.Covers("/repo-a") {
						t.Fatalf("stale declined finding remains: %#v", entry)
					}
				}
			}
			gaShutdown(t, host)
		})
	}
}

func TestBaselineUnchangedReconcilesOnlyMismatchedToken(t *testing.T) {
	for _, scenario := range []string{"mismatch", "match", "old worker"} {
		t.Run(scenario, func(t *testing.T) {
			session := testSessionID("unchanged-base-" + strings.ReplaceAll(scenario, " ", "-"))
			manager := newFakeManager(t, session)
			environment := newFakeEnvironment()
			var state core.TurnReviewState
			old := "none"
			state.RecordFindingsRoundWithBases([]string{"/workspace/app"}, "one", map[string]*string{"/workspace/app": &old})
			environment.setState(state)
			host := SpawnIn(manager.control, pushConfig(), environment)
			request := groupCSetBase(t, host, session, "abc1234", nil)
			_, _, reply := manager.nextReviewer(func(_ *string, action client.ReviewerAction) bool {
				_, ok := action.(client.ReviewerActionSetReviewBase)
				return ok
			})
			token := "full:new"
			if scenario == "match" {
				token = old
			}
			var base *string
			if scenario != "old worker" {
				base = &token
			}
			groupCMustSend(t, reply, accepted(client.ReviewerOutcomeReviewBaseSet{Changed: false, Root: "/workspace/app", Commit: "abc1234", Tree: "tree", ReviewBase: base}))
			if outcome := awaitPush(t, request); outcome.err != nil {
				t.Fatal(outcome.err)
			}
			saved := environment.storedState()
			_, exists := saved.ReviewChains["/workspace/app"]
			environment.mu.Lock()
			n := len(environment.writes)
			withdrawn := append([]string(nil), environment.withdrawnRoots...)
			environment.mu.Unlock()
			if scenario == "mismatch" {
				if exists || n != 1 || !slices.Equal(withdrawn, []string{"/workspace/app"}) {
					t.Fatalf("mismatch: %#v writes=%d roots=%v", saved, n, withdrawn)
				}
			} else if !exists || n != 0 || len(withdrawn) != 0 {
				t.Fatalf("unchanged: %#v writes=%d roots=%v", saved, n, withdrawn)
			}
			gaShutdown(t, host)
		})
	}
}
