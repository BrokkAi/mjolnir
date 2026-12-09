package daemon

import (
	"cmp"
	"encoding/json"
	"fmt"
	"os"
	"slices"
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
		if projection.DecisionCards.Len() != want {
			t.Fatalf("runtime cards: %#v", core.SortedDecisionCards(projection.DecisionCards))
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
		if views.Current.DecisionCards.Len() != want {
			t.Fatalf("viewer cards: %#v", core.SortedDecisionCards(views.Current.DecisionCards))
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
	appended := projection.DecisionCards.GetShared("dec_projection")
	if err != nil || appended == nil || len(appended.ContextQA) != 1 {
		t.Fatalf("append: %#v, %v", core.SortedDecisionCards(projection.DecisionCards), err)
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

// More open cards than one frame holds reach a client without one oversized
// frame: the bootstrap and every snapshot leave them out, a burst of them
// resets the client to a snapshot, they stream one card per line at the
// client's cursor, and one more card afterwards is a one-card delta.
func TestDecisionCardsLargerThanOneFrameStreamAtTheClientsCursor(t *testing.T) {
	const child = "MJ_TEST_DECISION_OVERSIZED"
	if os.Getenv(child) == "" {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName("mj_daemon::decision::tests", t.Name())).Env(child, "1").Env("MJ_INSTANCE", "decision-oversized").Env("MJ_JEV_DISABLED", "1").IsolatedStore(t.TempDir()))
		return
	}
	installIsolatedWriter(t)
	workspace, err := store.CreateWorkspace("oversized")
	if err != nil {
		t.Fatal(err)
	}
	lead := runtimeTestSession("decision-oversized", workspace.ID, core.SessionStateRunning)
	if err := store.SaveSession(&lead); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	api := startTestDashboardHTTPAPI(t, state)
	defer api.Stop(t)
	terminal := api.HTTP
	ctx := t.Context()
	propose := func(id string) {
		t.Helper()
		proposal := core.DecisionProposalInput{
			Headline: "Choose",
			Options:  []core.DecisionOption{{ID: "a", Label: "A"}},
			Evidence: []core.DecisionEvidenceBlock{core.DecisionEvidenceMarkdown{Text: strings.Repeat("x", 60*1024)}},
		}
		if _, err := state.ProposeDecision(ctx, store.ProposeDecisionInput{SessionID: lead.ID, RequestID: id, Proposal: proposal}); err != nil {
			t.Fatal(err)
		}
	}
	empty, err := terminal.DashboardStartup(ctx, "terminal", workspace.ID)
	if err != nil {
		t.Fatal(err)
	}
	const open = 150
	for i := range open {
		propose(fmt.Sprintf("card-%03d", i))
	}

	// Beyond half a frame of card changes, the delta is not sent.
	frame, err := terminal.RuntimeChanges(ctx, &empty.Runtime.Cursor, false)
	if err != nil {
		t.Fatal(err)
	}
	if frame.Kind != client.RuntimeFrameSnapshot {
		t.Fatalf("a burst of card changes answered frame kind %d, want a snapshot", frame.Kind)
	}
	encoded, err := json.Marshal(frame)
	if err != nil || len(encoded) > core.MaxFrameBytes/100 || strings.Contains(string(encoded), "decision_cards") {
		t.Fatalf("the snapshot is %d bytes: %v", len(encoded), err)
	}
	startup, err := terminal.DashboardStartup(ctx, "terminal", workspace.ID)
	if err != nil {
		t.Fatal(err)
	}
	if encoded, err := json.Marshal(startup.Runtime); err != nil || len(encoded) > core.MaxFrameBytes/100 {
		t.Fatalf("the bootstrap is %d bytes: %v", len(encoded), err)
	}

	var streamed []core.DecisionCard
	total := 0
	reset, err := terminal.StreamDecisionCards(ctx, frame.Cursor, func(card core.DecisionCard) error {
		streamed = append(streamed, card)
		line, err := core.SerdeJSON(card)
		total += len(line)
		return err
	})
	if err != nil || reset || len(streamed) != open || total <= core.MaxFrameBytes {
		t.Fatalf("streamed %d of %d cards (%d bytes), reset %v: %v", len(streamed), open, total, reset, err)
	}
	if !slices.IsSortedFunc(streamed, func(a, b core.DecisionCard) int {
		return cmp.Or(cmp.Compare(b.CreatedAtMs, a.CreatedAtMs), strings.Compare(a.DecisionID, b.DecisionID))
	}) {
		t.Fatal("the cards did not stream in display order")
	}
	gone := frame.Cursor
	gone.Incarnation = "another-daemon"
	if reset, err := terminal.StreamDecisionCards(ctx, gone, func(core.DecisionCard) error { return nil }); err != nil || !reset {
		t.Fatalf("a cursor of another incarnation: reset %v, %v", reset, err)
	}

	// One more card is a delta of one card.
	propose("card-extra")
	next, err := terminal.RuntimeChanges(ctx, &frame.Cursor, false)
	if err != nil {
		t.Fatal(err)
	}
	if next.Kind != client.RuntimeFrameDelta || len(next.Changes.DecisionCards) != 1 || next.Changes.DecisionCards[0].ID != "dec_card-extra" || next.Changes.DecisionCards[0].Value == nil {
		t.Fatalf("one new card among %d answered %+v", open, next)
	}
}

// The runtime history keeps up to thousands of publications. An open card that
// did not change is one shared entry in all of them, not a copy per capture.
func TestOpenDecisionCardsAreSharedAcrossRetainedPublications(t *testing.T) {
	const child = "MJ_TEST_DECISION_SHARED"
	if os.Getenv(child) == "" {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName("mj_daemon::decision::tests", t.Name())).Env(child, "1").Env("MJ_INSTANCE", "decision-shared").Env("MJ_JEV_DISABLED", "1").IsolatedStore(t.TempDir()))
		return
	}
	installIsolatedWriter(t)
	workspace, err := store.CreateWorkspace("shared")
	if err != nil {
		t.Fatal(err)
	}
	lead := runtimeTestSession("decision-shared", workspace.ID, core.SessionStateRunning)
	if err := store.SaveSession(&lead); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	ctx := t.Context()
	proposal := core.DecisionProposalInput{Headline: "Choose", Options: []core.DecisionOption{{ID: "a", Label: "A"}}}
	for _, id := range []string{"c1", "c2"} {
		if _, err := state.ProposeDecision(ctx, store.ProposeDecisionInput{SessionID: lead.ID, RequestID: id, Proposal: proposal}); err != nil {
			t.Fatal(err)
		}
	}
	// The cards of the latest retained publication.
	latest := func() (core.SnapshotMap[string, core.DecisionCard], int) {
		t.Helper()
		if _, err := state.captureRuntime(); err != nil {
			t.Fatal(err)
		}
		history := state.feed.Lock()
		defer state.feed.Unlock()
		return history.snapshots[len(history.snapshots)-1].runtime.DecisionCards, len(history.snapshots)
	}
	first, firstCount := latest()
	c1, c2 := first.GetShared("dec_c1"), first.GetShared("dec_c2")
	if c1 == nil || c2 == nil {
		t.Fatalf("open cards %v", core.SortedDecisionCards(first))
	}

	// A publication with no decision change shares every card.
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		owner.editSessions(func(sessions *core.SnapshotMap[string, core.SessionRecord]) any {
			sessions.GetMut(lead.ID).LastError = nil
			sessions.GetMut(lead.ID).Title = "renamed"
			return nil
		})
		return struct{}{}
	})
	second, secondCount := latest()
	if secondCount <= firstCount {
		t.Fatalf("the unrelated change was not retained as a publication: %d, %d", firstCount, secondCount)
	}
	if second.GetShared("dec_c1") != c1 || second.GetShared("dec_c2") != c2 {
		t.Fatal("an unchanged card was copied into the next publication")
	}

	// A changed card is replaced alone; the other keeps its shared entry.
	appendInput := core.DecisionAppendInput{ContextQA: []core.DecisionQA{{Question: "Why?", Answer: "Because"}}}
	if _, err := state.AppendDecisionContext(ctx, store.AppendDecisionContextInput{SessionID: lead.ID, DecisionID: "dec_c1", RequestID: "append", Append: appendInput}); err != nil {
		t.Fatal(err)
	}
	third, _ := latest()
	if got := third.GetShared("dec_c1"); got == c1 || len(got.ContextQA) != 1 {
		t.Fatalf("the appended card was not replaced: %#v", got)
	}
	if third.GetShared("dec_c2") != c2 || first.GetShared("dec_c1") != c1 {
		t.Fatal("an unchanged card lost its shared entry, or a retained publication changed")
	}
}

func decisionCardChanges(count, bytes int) client.KeyChanges[core.DecisionCard] {
	var changes client.KeyChanges[core.DecisionCard]
	for i := range count {
		card := core.DecisionCard{
			DecisionID: fmt.Sprintf("dec_%03d", i),
			SessionID:  "lead",
			Headline:   "Choose",
			Options:    []core.DecisionOption{{ID: "a", Label: "A"}},
			Evidence:   []core.DecisionEvidenceBlock{core.DecisionEvidenceMarkdown{Text: strings.Repeat("x", bytes)}},
		}
		changes = append(changes, client.KeyChange[core.DecisionCard]{ID: card.DecisionID, Value: &card})
	}
	changes = append(changes, client.KeyChange[core.DecisionCard]{ID: "dec_closed"})
	return changes
}

// Within its budget the measure is the exact size of the delta member; past
// it, the measure stops after the entry that crossed it instead of encoding
// the whole batch.
func TestDecisionCardDeltaBytesIsExactWithinBudgetAndStopsAtIt(t *testing.T) {
	changes := decisionCardChanges(10, 1024)
	whole, err := core.SerdeJSON(changes)
	if err != nil {
		t.Fatal(err)
	}
	exceeded, total, err := decisionCardDeltaBytes(changes, len(whole))
	if err != nil || exceeded || total != len(whole) {
		t.Fatalf("within budget: exceeded %v, %d bytes, want %d: %v", exceeded, total, len(whole), err)
	}
	if exceeded, total, err := decisionCardDeltaBytes(nil, 0); err != nil || exceeded || total != 0 {
		t.Fatalf("no changes: %v %d %v", exceeded, total, err)
	}
	one, err := core.SerdeJSON(changes[0])
	if err != nil {
		t.Fatal(err)
	}
	budget := 2*len(one) + 10
	exceeded, total, err = decisionCardDeltaBytes(changes, budget)
	if err != nil || !exceeded || total <= budget || total > budget+len(one) {
		t.Fatalf("past budget %d: exceeded %v after %d bytes (%d in all): %v", budget, exceeded, total, len(whole), err)
	}
	if total >= len(whole)/2 {
		t.Fatalf("the measure went on to %d of %d bytes", total, len(whole))
	}
}

// A burst past half a frame is not a delta: the client is reset to a snapshot.
func TestDecisionCardBurstFramesAsAReset(t *testing.T) {
	history := runtimeHistory{incarnation: "burst"}
	var before, after client.RuntimeProjection
	for _, change := range decisionCardChanges(150, 60*1024) {
		if change.Value != nil {
			after.DecisionCards.Insert(change.ID, *change.Value)
		}
	}
	if err := history.retain(before, browserInputs{}); err != nil {
		t.Fatal(err)
	}
	if err := history.retain(after, browserInputs{}); err != nil {
		t.Fatal(err)
	}
	if history.bytes > historyBytes {
		t.Fatalf("history holds %d bytes of deltas", history.bytes)
	}
	requested := history.cursor()
	requested.Sequence = 1
	if frame := history.frameForSubagentParents(&requested, nil); frame.Kind != client.RuntimeFrameResetRequired {
		t.Fatalf("a burst of cards framed as kind %d, want a reset", frame.Kind)
	}
}
