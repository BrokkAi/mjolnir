package daemon

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestDecisionOperatorAwayProtocolFallback(t *testing.T) {
	event := core.MailboxEvent{Body: core.NewOperatorAwayOpenCards([]string{"Choose a path"})}
	old := event
	prepareReviewOrReport(&old, core.RelayOperatorAwayOpenCardsProtocol-1)
	if _, ok := old.Body.(core.MailboxEventBodyPlainText); !ok {
		t.Fatalf("old protocol: %T", old.Body)
	}
	current := event
	prepareReviewOrReport(&current, core.RelayOperatorAwayOpenCardsProtocol)
	if _, ok := current.Body.(core.MailboxEventBodyOperatorAway); !ok {
		t.Fatalf("new protocol: %T", current.Body)
	}
}

func TestDecisionDurableReplayAndResponse(t *testing.T) {
	const child = "MJ_TEST_DECISION_DURABLE"
	if os.Getenv(child) == "" {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName("mj_daemon::decision::tests", t.Name())).Env(child, "1").Env("MJ_INSTANCE", "decision-test").IsolatedStore(t.TempDir()))
		return
	}
	installIsolatedWriter(t)
	workspace, err := store.CreateWorkspace("decisions")
	if err != nil {
		t.Fatal(err)
	}
	lead := runtimeTestSession("decision-lead", workspace.ID, core.SessionStateRunning)
	if err := store.SaveSession(&lead); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	backendValue := NewApiBackend(client.SessionControl{}, nil, delegationExports{state})
	backend := &backendValue
	ctx := t.Context()
	proposal := core.DecisionProposalInput{Headline: "Choose", Options: []core.DecisionOption{{ID: "a", Label: "A"}}}
	propose := core.SubagentToolRequest{RequestID: "proposal", Action: core.SubagentToolActionProposeDecision{Proposal: proposal}}
	if _, err := store.PrepareDelegation(lead.ID, store.PreparedDelegation{Request: propose}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ProposeDecision(store.ProposeDecisionInput{SessionID: lead.ID, RequestID: propose.RequestID, Proposal: proposal}); err != nil {
		t.Fatal(err)
	}
	run := func(request core.SubagentToolRequest) core.SubagentToolResult {
		t.Helper()
		result, err := backend.executeSubagentToolDurableWithPeer(ctx, lead.ID, request, core.PeerEvidenceFromMailbox(false), nil)
		if err != nil {
			t.Fatal(err)
		}
		if result.result.IsError {
			t.Fatal(result.result.Message)
		}
		return result.result
	}
	run(propose)
	appendInput := core.DecisionAppendInput{ContextQA: []core.DecisionQA{{Question: "Why?", Answer: "Because."}}}
	appendRequest := core.SubagentToolRequest{RequestID: "append", Action: core.SubagentToolActionAppendDecisionContext{DecisionID: "dec_proposal", Append: appendInput}}
	if _, err := store.PrepareDelegation(lead.ID, store.PreparedDelegation{Request: appendRequest}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AppendDecisionContext(store.AppendDecisionContextInput{SessionID: lead.ID, DecisionID: "dec_proposal", RequestID: "append", Append: appendInput}); err != nil {
		t.Fatal(err)
	}
	run(appendRequest)
	cards, err := store.LoadOpenDecisionCards()
	if err != nil || len(cards) != 1 || len(cards[0].Card.ContextQA) != 1 {
		t.Fatalf("cards %#v: %v", cards, err)
	}
	responseInput := store.RespondDecisionInput{SessionID: lead.ID, DecisionID: "dec_proposal", Kind: core.DecisionResponseKindOption, OptionID: "a"}
	gate := core.UpgradeGate()
	gate.BeginDraining()
	if _, err := state.RespondDecision(ctx, responseInput); err == nil {
		t.Fatal("response admitted during upgrade drain")
	}
	gate.ExpireDrainForTest()
	response, err := state.RespondDecision(ctx, responseInput)
	if err != nil || response.Duplicate {
		t.Fatalf("response %#v: %v", response, err)
	}
	pending, err := store.PendingMailboxEvents(10)
	if err != nil || len(pending) != 1 {
		t.Fatalf("outbox %#v: %v", pending, err)
	}
	var event core.MailboxEvent
	if err := json.Unmarshal([]byte(pending[0].EventJSON), &event); err != nil {
		t.Fatal(err)
	}
	body, ok := event.Body.(core.MailboxEventBodySessionMessage)
	if !ok || body.From.Type != core.SenderUser {
		t.Fatalf("untrusted answer %#v", event.Body)
	}
	withdraw := core.SubagentToolRequest{RequestID: "withdraw", Action: core.SubagentToolActionWithdrawDecision{DecisionID: "dec_proposal"}}
	if _, err := store.PrepareDelegation(lead.ID, store.PreparedDelegation{Request: withdraw}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.WithdrawDecision(lead.ID, "dec_proposal"); err != nil {
		t.Fatal(err)
	}
	if result := run(withdraw); !strings.Contains(result.Message, "already_answered") {
		t.Fatal(result.Message)
	}
	second := core.SubagentToolRequest{RequestID: "second", Action: core.SubagentToolActionProposeDecision{Proposal: proposal}}
	run(second)
	withdrawal := core.SubagentToolRequest{RequestID: "withdraw-open", Action: core.SubagentToolActionWithdrawDecision{DecisionID: "dec_second"}}
	if _, err := store.PrepareDelegation(lead.ID, store.PreparedDelegation{Request: withdrawal}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.WithdrawDecision(lead.ID, "dec_second"); err != nil {
		t.Fatal(err)
	}
	if result := run(withdrawal); !strings.Contains(result.Message, "withdrawn") {
		t.Fatal(result.Message)
	}
	managed := runtimeTestSession("decision-child", workspace.ID, core.SessionStateRunning)
	relation := runtimeTestSubagent(managed.ID, lead.ID)
	if err := store.SaveSubagentSession(&managed, &relation); err != nil {
		t.Fatal(err)
	}
	denied := core.SubagentToolRequest{RequestID: "child-proposal", Action: core.SubagentToolActionProposeDecision{Proposal: proposal}}
	result, err := backend.executeSubagentToolDurableWithPeer(ctx, managed.ID, denied, core.PeerEvidenceFromMailbox(false), nil)
	if err != nil || !result.result.IsError {
		t.Fatalf("managed decision result %#v: %v", result, err)
	}
}

func TestDecisionProjectionPublishesWithoutWorkerEvents(t *testing.T) {
	const child = "MJ_TEST_DECISION_PROJECTION"
	if os.Getenv(child) == "" {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName("mj_daemon::decision::tests", t.Name())).Env(child, "1").Env("MJ_INSTANCE", "decision-projection").Env("MJ_JEV_DISABLED", "1").IsolatedStore(t.TempDir()))
		return
	}
	installIsolatedWriter(t)
	workspace, err := store.CreateWorkspace("projection")
	if err != nil {
		t.Fatal(err)
	}
	lead := runtimeTestSession("decision-projection", workspace.ID, core.SessionStateRunning)
	if err := store.SaveSession(&lead); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	view := readyStartupView()
	operational := *view.Snapshot.Operational.Get()
	operational.Execution = core.RelayExecutionStateRunning
	operational.Activity = core.ActivityState{Kind: core.ActivityStateTurn}
	view.Snapshot.Operational = core.NewSharedSnapshot(operational)
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		owner.editSessions(func(sessions *core.SnapshotMap[string, core.SessionRecord]) any {
			record := sessions.GetMut(lead.ID)
			record.State = core.SessionStateRunning
			record.LastError = nil
			return nil
		})
		owner.publishView(lead.ID, view)
		return struct{}{}
	})
	ctx := t.Context()
	proposal := core.DecisionProposalInput{Headline: "Choose", Options: []core.DecisionOption{{ID: "a", Label: "A"}}}
	_, err = state.ProposeDecision(ctx, store.ProposeDecisionInput{SessionID: lead.ID, RequestID: "projection", Proposal: proposal})
	if err != nil {
		t.Fatal(err)
	}
	check := func(want int) {
		t.Helper()
		projection, err := state.runtimePublication()
		if err != nil {
			t.Fatal(err)
		}
		if len(projection.Metadata.DecisionCards) != want {
			t.Fatalf("runtime cards: %#v", projection.Metadata.DecisionCards)
		}
		if attention, ok := projection.Metadata.SessionAttention.Get(lead.ID); ok && attention == core.SessionAttentionNeedsInput {
			t.Fatal("decision changed attention")
		}
		if cards := projection.Metadata.NotificationCards; cards != nil && cards.ContainsKey(lead.ID) {
			t.Fatal("decision fabricated legacy card")
		}
		views, err := state.browserViews(nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(views.Current.DecisionCards) != want {
			t.Fatalf("viewer cards: %#v", views.Current.DecisionCards)
		}
	}
	check(1)
	current, err := state.runtimePublication()
	if err != nil {
		t.Fatal(err)
	}
	operational.Execution = core.RelayExecutionStateIdle
	operational.Activity = core.ActivityState{Kind: core.ActivityStateIdle}
	view.Snapshot.Operational = core.NewSharedSnapshot(operational)
	withOwner(state, func(owner *runtimeStateOwner) struct{} { owner.publishView(lead.ID, view); return struct{}{} })
	current, err = state.runtimePublication()
	if err != nil {
		t.Fatal(err)
	}
	published := current.Sessions.GetShared(lead.ID)
	if published == nil || published.Operational == nil {
		t.Fatal("missing worker facts")
	}
	facts := published.Operational.Get().Facts()
	if quiet := core.QuietAt(&facts, core.EpochMillis()); !quiet.IsYes() {
		t.Fatalf("idle worker not quiet: %v", quiet)
	}
	_, err = state.AppendDecisionContext(ctx, store.AppendDecisionContextInput{SessionID: lead.ID, DecisionID: "dec_projection", RequestID: "append", Append: core.DecisionAppendInput{ContextQA: []core.DecisionQA{{Question: "Why?", Answer: "Because"}}}})
	if err != nil {
		t.Fatal(err)
	}
	projection, err := state.runtimePublication()
	if err != nil || len(projection.Metadata.DecisionCards[0].ContextQA) != 1 {
		t.Fatalf("append: %#v, %v", projection.Metadata.DecisionCards, err)
	}
	_, err = state.WithdrawDecision(ctx, lead.ID, "dec_projection")
	if err != nil {
		t.Fatal(err)
	}
	check(0)
	_, err = state.ProposeDecision(ctx, store.ProposeDecisionInput{SessionID: lead.ID, RequestID: "response", Proposal: proposal})
	if err != nil {
		t.Fatal(err)
	}
	check(1)
	_, err = state.RespondDecision(ctx, store.RespondDecisionInput{SessionID: lead.ID, DecisionID: "dec_response", Kind: core.DecisionResponseKindOption, OptionID: "a"})
	if err != nil {
		t.Fatal(err)
	}
	check(0)
}
