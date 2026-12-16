package daemon

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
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

	// Beyond half a frame of card changes, the delta defers them.
	frame, err := terminal.RuntimeChanges(ctx, &empty.Runtime.Cursor, false)
	if err != nil {
		t.Fatal(err)
	}
	if frame.Kind != wiretypes.RuntimeFrameDelta || !frame.Changes.DecisionCardsDeferred || len(frame.Changes.DecisionCards) != 0 {
		t.Fatalf("a burst of card changes answered %+v, want a delta that defers its cards", frame)
	}
	encoded, err := json.Marshal(frame)
	if err != nil || len(encoded) > core.MaxFrameBytes/100 || strings.Contains(string(encoded), `"decision_cards":`) {
		t.Fatalf("the delta is %d bytes: %v", len(encoded), err)
	}
	startup, err := terminal.DashboardStartup(ctx, "terminal", workspace.ID)
	if err != nil {
		t.Fatal(err)
	}
	if encoded, err := json.Marshal(startup.Runtime); err != nil || len(encoded) > core.MaxFrameBytes/100 {
		t.Fatalf("the bootstrap is %d bytes: %v", len(encoded), err)
	}

	// The changes between the two cursors, and every card at the second, each
	// stream as lines of one card and add up to more than a frame.
	read := func(from *wiretypes.RuntimeCursor, cursor wiretypes.RuntimeCursor) (changes wiretypes.KeyChanges[core.DecisionCard], total int) {
		t.Helper()
		reset, err := terminal.StreamDecisionCards(ctx, from, cursor, func(change wiretypes.KeyChange[core.DecisionCard]) error {
			changes = append(changes, change)
			line, err := core.SerdeJSON(change)
			total += len(line)
			return err
		})
		if err != nil || reset {
			t.Fatalf("stream reset %v: %v", reset, err)
		}
		return changes, total
	}
	between, total := read(&empty.Runtime.Cursor, frame.Cursor)
	if len(between) != open || total <= core.MaxFrameBytes {
		t.Fatalf("streamed %d of %d changes (%d bytes)", len(between), open, total)
	}
	every, total := read(nil, frame.Cursor)
	if len(every) != open || total <= core.MaxFrameBytes {
		t.Fatalf("streamed %d of %d cards (%d bytes)", len(every), open, total)
	}
	if !slices.IsSortedFunc(every, func(a, b wiretypes.KeyChange[core.DecisionCard]) int {
		return core.CompareDecisionCards(*a.Value, *b.Value)
	}) {
		t.Fatal("the cards did not stream in display order")
	}
	gone := frame.Cursor
	gone.Incarnation = "another-daemon"
	for _, from := range []*wiretypes.RuntimeCursor{nil, &gone} {
		if reset, err := terminal.StreamDecisionCards(ctx, from, frame.Cursor, func(wiretypes.KeyChange[core.DecisionCard]) error { return nil }); err != nil || (from != nil && !reset) {
			t.Fatalf("a from cursor of another incarnation: reset %v, %v", reset, err)
		}
	}
	if reset, err := terminal.StreamDecisionCards(ctx, nil, gone, func(wiretypes.KeyChange[core.DecisionCard]) error { return nil }); err != nil || !reset {
		t.Fatalf("a cursor of another incarnation: reset %v, %v", reset, err)
	}

	// A burst on top of a deck streams only what changed: new cards, an
	// edited one and a closed one, and none of the cards that stayed.
	for i := range 100 {
		propose(fmt.Sprintf("more-%03d", i))
	}
	appendInput := core.DecisionAppendInput{ContextQA: []core.DecisionQA{{Question: "Why?", Answer: "Because"}}}
	if _, err := state.AppendDecisionContext(ctx, store.AppendDecisionContextInput{SessionID: lead.ID, DecisionID: "dec_card-000", RequestID: "edit", Append: appendInput}); err != nil {
		t.Fatal(err)
	}
	if _, err := state.RespondDecision(ctx, store.RespondDecisionInput{SessionID: lead.ID, DecisionID: "dec_card-001", Kind: core.DecisionResponseKindOption, OptionID: "a"}); err != nil {
		t.Fatal(err)
	}
	burst, err := terminal.RuntimeChanges(ctx, &frame.Cursor, false)
	if err != nil {
		t.Fatal(err)
	}
	if burst.Kind != wiretypes.RuntimeFrameDelta || !burst.Changes.DecisionCardsDeferred {
		t.Fatalf("a burst on top of a deck answered %+v", burst)
	}
	changed, _ := read(&frame.Cursor, burst.Cursor)
	var added, edited, closed int
	for _, change := range changed {
		switch {
		case change.Value == nil && change.ID == "dec_card-001":
			closed++
		case change.Value != nil && change.ID == "dec_card-000":
			edited++
		case change.Value != nil && strings.HasPrefix(change.ID, "dec_more-"):
			added++
		default:
			t.Fatalf("an unchanged card streamed: %s", change.ID)
		}
	}
	if added != 100 || edited != 1 || closed != 1 {
		t.Fatalf("streamed %d added, %d edited, %d closed", added, edited, closed)
	}

	// One more card is a delta of one card.
	propose("card-extra")
	next, err := terminal.RuntimeChanges(ctx, &burst.Cursor, false)
	if err != nil {
		t.Fatal(err)
	}
	if next.Kind != wiretypes.RuntimeFrameDelta || next.Changes.DecisionCardsDeferred || len(next.Changes.DecisionCards) != 1 || next.Changes.DecisionCards[0].ID != "dec_card-extra" || next.Changes.DecisionCards[0].Value == nil {
		t.Fatalf("one new card among %d answered %+v", open, next)
	}
	// A single card may outgrow a runtime frame as its evidence grows.
	large := strings.Repeat("x", core.MaxFrameBytes+1)
	_, err = state.AppendDecisionContext(ctx, store.AppendDecisionContextInput{
		SessionID: lead.ID, DecisionID: "dec_card-extra", RequestID: "large",
		Append: core.DecisionAppendInput{Evidence: []core.DecisionEvidenceBlock{core.DecisionEvidenceMarkdown{Text: large}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	updated, err := terminal.RuntimeChanges(ctx, &next.Cursor, false)
	if err != nil || updated.Changes == nil || !updated.Changes.DecisionCardsDeferred {
		t.Fatalf("card larger than one frame was not deferred: %v", err)
	}
	changes, _ := read(&next.Cursor, updated.Cursor)
	if len(changes) != 1 || changes[0].Value == nil || len(changes[0].Value.Evidence) != 2 || changes[0].Value.Evidence[1].(core.DecisionEvidenceMarkdown).Text != large {
		t.Fatal("single large card did not stream intact")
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

func decisionCardChanges(count, bytes int) wiretypes.KeyChanges[core.DecisionCard] {
	var changes wiretypes.KeyChanges[core.DecisionCard]
	for i := range count {
		card := core.DecisionCard{
			DecisionID: fmt.Sprintf("dec_%03d", i),
			SessionID:  "lead",
			Headline:   "Choose",
			Options:    []core.DecisionOption{{ID: "a", Label: "A"}},
			Evidence:   []core.DecisionEvidenceBlock{core.DecisionEvidenceMarkdown{Text: strings.Repeat("x", bytes)}},
		}
		changes = append(changes, wiretypes.KeyChange[core.DecisionCard]{ID: card.DecisionID, Value: &card})
	}
	changes = append(changes, wiretypes.KeyChange[core.DecisionCard]{ID: "dec_closed"})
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

// A burst past half a frame stays a delta, with the rest of what changed,
// and only defers its cards: no cursor or other change is thrown away.
func TestDecisionCardBurstFramesAsADeltaThatDefersItsCards(t *testing.T) {
	history := runtimeHistory{incarnation: "burst"}
	var before, after wiretypes.RuntimeProjection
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
	frame := history.frameForSubagentParents(&requested, nil)
	if frame.Kind != wiretypes.RuntimeFrameDelta || !frame.Changes.DecisionCardsDeferred || len(frame.Changes.DecisionCards) != 0 {
		t.Fatalf("a burst of cards framed as %+v, want a delta that defers them", frame)
	}
	cursor := history.cursor()
	if changes, ok := history.decisionCardChanges(&requested, &cursor); !ok || len(changes) != 150 {
		t.Fatalf("the changes between the two cursors: %d, held %v", len(changes), ok)
	}
	if changes, ok := history.decisionCardChanges(nil, &cursor); !ok || len(changes) != 150 {
		t.Fatalf("every card at the cursor: %d, held %v", len(changes), ok)
	}
	evicted := requested
	evicted.Sequence = 99
	if _, ok := history.decisionCardChanges(&evicted, &cursor); ok {
		t.Fatal("a from cursor the history does not hold was answered")
	}
	other := requested
	other.Incarnation = "another-daemon"
	if _, ok := history.decisionCardChanges(&other, &cursor); ok {
		t.Fatal("a from cursor of another incarnation was answered")
	}
}

// A capture reads the cards written since the last one, by the store's card
// change sequence, and the cards of the sessions whose state changed: no
// other card is read again or replaced.
func TestOpenDecisionCardsAreReadIncrementallyFromTheStoreSequence(t *testing.T) {
	const child = "MJ_TEST_DECISION_INCREMENTAL"
	if os.Getenv(child) == "" {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName("mj_daemon::decision::tests", t.Name())).Env(child, "1").Env("MJ_INSTANCE", "decision-incremental").Env("MJ_JEV_DISABLED", "1").IsolatedStore(t.TempDir()))
		return
	}
	installIsolatedWriter(t)
	workspace, err := store.CreateWorkspace("incremental")
	if err != nil {
		t.Fatal(err)
	}
	sessions := map[string]core.SessionRecord{}
	for _, name := range []string{"lead", "other"} {
		record := runtimeTestSession("decision-"+name, workspace.ID, core.SessionStateRunning)
		if err := store.SaveSession(&record); err != nil {
			t.Fatal(err)
		}
		sessions[name] = record
	}
	state := testRuntimeStateLoadingTheStore(t)
	ctx := t.Context()
	proposal := core.DecisionProposalInput{Headline: "Choose", Options: []core.DecisionOption{{ID: "a", Label: "A"}}}
	propose := func(name, request string) {
		t.Helper()
		if _, err := state.ProposeDecision(ctx, store.ProposeDecisionInput{SessionID: sessions[name].ID, RequestID: request, Proposal: proposal}); err != nil {
			t.Fatal(err)
		}
	}
	cards := func() core.SnapshotMap[string, core.DecisionCard] {
		t.Helper()
		if _, err := state.captureRuntime(); err != nil {
			t.Fatal(err)
		}
		history := state.feed.Lock()
		defer state.feed.Unlock()
		return history.full.DecisionCards
	}
	for _, request := range []string{"l1", "l2"} {
		propose("lead", request)
	}
	for _, request := range []string{"o1", "o2"} {
		propose("other", request)
	}
	held := cards()
	pointers := func(m core.SnapshotMap[string, core.DecisionCard], ids ...string) map[string]*core.DecisionCard {
		out := map[string]*core.DecisionCard{}
		for _, id := range ids {
			out[id] = m.GetShared(id)
			if out[id] == nil {
				t.Fatalf("card %s is not open: %v", id, core.SortedDecisionCards(m))
			}
		}
		return out
	}
	// sameAs: the cards named kept their entries; the others are not asked.
	sameAs := func(what string, m core.SnapshotMap[string, core.DecisionCard], was map[string]*core.DecisionCard, ids ...string) {
		t.Helper()
		for _, id := range ids {
			if m.GetShared(id) != was[id] {
				t.Fatalf("%s replaced the unchanged card %s", what, id)
			}
		}
	}
	was := pointers(held, "dec_l1", "dec_l2", "dec_o1", "dec_o2")

	// A card changed behind the daemon's back is only seen by a full read, so
	// that it stays unseen shows that no capture below read every card.
	movesRawExec(t, "UPDATE decision_cards SET headline='read again' WHERE decision_id='dec_o2'")

	propose("lead", "l3")
	held = cards()
	sameAs("a proposal", held, was, "dec_l1", "dec_l2", "dec_o1", "dec_o2")
	if held.GetShared("dec_l3") == nil || held.GetShared("dec_o2").Headline == "read again" {
		t.Fatalf("the proposal was not read, or every card was: %v", core.SortedDecisionCards(held))
	}

	appendInput := core.DecisionAppendInput{ContextQA: []core.DecisionQA{{Question: "Why?", Answer: "Because"}}}
	if _, err := state.AppendDecisionContext(ctx, store.AppendDecisionContextInput{SessionID: sessions["lead"].ID, DecisionID: "dec_l1", RequestID: "append", Append: appendInput}); err != nil {
		t.Fatal(err)
	}
	held = cards()
	if got := held.GetShared("dec_l1"); got == was["dec_l1"] || len(got.ContextQA) != 1 {
		t.Fatalf("the appended card was not replaced: %#v", got)
	}
	sameAs("an append", held, was, "dec_l2", "dec_o1", "dec_o2")

	if _, err := state.RespondDecision(ctx, store.RespondDecisionInput{SessionID: sessions["other"].ID, DecisionID: "dec_o1", Kind: core.DecisionResponseKindOption, OptionID: "a"}); err != nil {
		t.Fatal(err)
	}
	if _, err := state.WithdrawDecision(ctx, sessions["lead"].ID, "dec_l2"); err != nil {
		t.Fatal(err)
	}
	held = cards()
	if held.ContainsKey("dec_o1") || held.ContainsKey("dec_l2") {
		t.Fatalf("closed cards are still open: %v", core.SortedDecisionCards(held))
	}
	sameAs("an answer and a withdrawal", held, was, "dec_o2")

	// A session that stops, archives or goes away changes only its own cards.
	setSession := func(name string, edit func(*core.SessionRecord)) {
		t.Helper()
		record := sessions[name]
		edit(&record)
		sessions[name] = record
		if err := store.SaveSession(&record); err != nil {
			t.Fatal(err)
		}
		withOwner(state, func(owner *runtimeStateOwner) struct{} {
			owner.editSessions(func(m *core.SnapshotMap[string, core.SessionRecord]) any {
				m.Insert(record.ID, record)
				return nil
			})
			return struct{}{}
		})
	}
	before := pointers(held, "dec_l1", "dec_l3", "dec_o2")
	setSession("lead", func(r *core.SessionRecord) { r.State = core.SessionStateStopped })
	held = cards()
	if !held.GetShared("dec_l1").Suspended || !held.GetShared("dec_l3").Suspended || held.GetShared("dec_o2").Suspended {
		t.Fatalf("suspending the session did not suspend exactly its cards: %v", core.SortedDecisionCards(held))
	}
	sameAs("suspending another session", held, before, "dec_o2")
	setSession("lead", func(r *core.SessionRecord) { r.State = core.SessionStateRunning })
	held = cards()
	if held.GetShared("dec_l1").Suspended {
		t.Fatal("resuming the session left its cards suspended")
	}
	sameAs("resuming another session", held, before, "dec_o2")
	setSession("lead", func(r *core.SessionRecord) { r.Archived = true })
	held = cards()
	if held.ContainsKey("dec_l1") || held.ContainsKey("dec_l3") || !held.ContainsKey("dec_o2") {
		t.Fatalf("archiving the session did not hide exactly its cards: %v", core.SortedDecisionCards(held))
	}
	sameAs("archiving another session", held, before, "dec_o2")
	setSession("lead", func(r *core.SessionRecord) { r.Archived = false })
	held = cards()
	if !held.ContainsKey("dec_l1") || !held.ContainsKey("dec_l3") {
		t.Fatal("restoring the session did not bring its cards back")
	}
	sameAs("restoring another session", held, before, "dec_o2")
	if held.GetShared("dec_o2").Headline == "read again" {
		t.Fatal("a capture read every open card")
	}

	before = pointers(held, "dec_l1", "dec_l3")
	movesRawExec(t, "DELETE FROM sessions WHERE session_id=?1", sessions["other"].ID)
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		owner.editSessions(func(m *core.SnapshotMap[string, core.SessionRecord]) any {
			m.Remove(sessions["other"].ID)
			return nil
		})
		return struct{}{}
	})
	held = cards()
	if held.ContainsKey("dec_o2") || !held.ContainsKey("dec_l1") || !held.ContainsKey("dec_l3") {
		t.Fatalf("deleting a session did not remove exactly its cards: %v", core.SortedDecisionCards(held))
	}
	sameAs("deleting another session", held, before, "dec_l1", "dec_l3")
}

// Whether a card is suspended is decided by the session record the capture
// holds, never by a second read of the session's state from the store: a
// store that has moved on by the time the cards are read cannot leave a card
// active beside a stopped session, nor stuck there afterwards.
func TestADecisionCardFollowsTheCapturedSessionRecord(t *testing.T) {
	const child = "MJ_TEST_DECISION_RECORD_SUSPENSION"
	if os.Getenv(child) == "" {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName("mj_daemon::decision::tests", t.Name())).Env(child, "1").Env("MJ_INSTANCE", "decision-suspension").Env("MJ_JEV_DISABLED", "1").IsolatedStore(t.TempDir()))
		return
	}
	installIsolatedWriter(t)
	workspace, err := store.CreateWorkspace("suspension")
	if err != nil {
		t.Fatal(err)
	}
	lead := runtimeTestSession("decision-suspension", workspace.ID, core.SessionStateStopped)
	if err := store.SaveSession(&lead); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	ctx := t.Context()
	published := func(id string) core.DecisionCard {
		t.Helper()
		if _, err := state.captureRuntime(); err != nil {
			t.Fatal(err)
		}
		history := state.feed.Lock()
		defer state.feed.Unlock()
		card := history.full.DecisionCards.GetShared(id)
		if card == nil {
			t.Fatalf("card %s is not shown", id)
		}
		return *card
	}
	setRecord := func(sessionState core.SessionState, muted bool) {
		t.Helper()
		withOwner(state, func(owner *runtimeStateOwner) struct{} {
			owner.editSessions(func(m *core.SnapshotMap[string, core.SessionRecord]) any {
				record := m.GetMut(lead.ID)
				record.State = sessionState
				record.NotificationsIgnored = muted
				return nil
			})
			return struct{}{}
		})
	}

	// The store already says running while the record the capture holds
	// still says stopped.
	movesRawExec(t, "UPDATE sessions SET state='running' WHERE session_id=?1", lead.ID)
	proposal := core.DecisionProposalInput{Headline: "Choose", Options: []core.DecisionOption{{ID: "a", Label: "A"}}}
	if _, err := state.ProposeDecision(ctx, store.ProposeDecisionInput{SessionID: lead.ID, RequestID: "c1", Proposal: proposal}); err != nil {
		t.Fatal(err)
	}
	if !published("dec_c1").Suspended {
		t.Fatal("a card was shown active beside a stopped session record")
	}
	appendInput := core.DecisionAppendInput{ContextQA: []core.DecisionQA{{Question: "Why?", Answer: "Because"}}}
	if _, err := state.AppendDecisionContext(ctx, store.AppendDecisionContextInput{SessionID: lead.ID, DecisionID: "dec_c1", RequestID: "append", Append: appendInput}); err != nil {
		t.Fatal(err)
	}
	if !published("dec_c1").Suspended {
		t.Fatal("a card written again followed the store's session state, not the record's")
	}

	// The record then moves with no card written, and the card follows it.
	setRecord(core.SessionStateRunning, false)
	if published("dec_c1").Suspended {
		t.Fatal("the card stayed suspended after its session's record resumed")
	}
	setRecord(core.SessionStateRunning, true)
	if !published("dec_c1").HiddenInPriority {
		t.Fatal("the published card did not follow its session's mute")
	}
	setRecord(core.SessionStateStopped, false)
	if card := published("dec_c1"); !card.Suspended || card.HiddenInPriority {
		t.Fatalf("expected a visible, suspended card after stopping and unmuting: %+v", card)
	}
}

// A session destroyed with data loss has its cards deleted by the store
// without a card write, and its record stays: nothing of the cards may stay
// held beside it.
func TestDestroyedSessionCardsAreNotHeldAfterTheStoreDeletesThem(t *testing.T) {
	const child = "MJ_TEST_DECISION_DESTROYED"
	if os.Getenv(child) == "" {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName("mj_daemon::decision::tests", t.Name())).Env(child, "1").Env("MJ_INSTANCE", "decision-destroyed").Env("MJ_JEV_DISABLED", "1").IsolatedStore(t.TempDir()))
		return
	}
	installIsolatedWriter(t)
	workspace, err := store.CreateWorkspace("destroyed")
	if err != nil {
		t.Fatal(err)
	}
	lead := runtimeTestSession("decision-destroyed", workspace.ID, core.SessionStateRunning)
	if err := store.SaveSession(&lead); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	proposal := core.DecisionProposalInput{Headline: "Choose", Options: []core.DecisionOption{{ID: "a", Label: "A"}}}
	if _, err := state.ProposeDecision(t.Context(), store.ProposeDecisionInput{SessionID: lead.ID, RequestID: "c1", Proposal: proposal}); err != nil {
		t.Fatal(err)
	}
	held := func() (shown, raw, indexed int) {
		t.Helper()
		if _, err := state.captureRuntime(); err != nil {
			t.Fatal(err)
		}
		history := state.feed.Lock()
		defer state.feed.Unlock()
		ids, _ := history.rawOpenDecisionCardsBySession.Get(lead.ID)
		return history.full.DecisionCards.Len(), history.rawOpenDecisionCards.Len(), ids.Len()
	}
	if shown, raw, indexed := held(); shown != 1 || raw != 1 || indexed != 1 {
		t.Fatalf("before: shown %d, raw %d, indexed %d", shown, raw, indexed)
	}
	// The store's trigger deletes the cards; the record stays, destroyed.
	movesRawExec(t, "UPDATE sessions SET state='destroyed-with-data-loss' WHERE session_id=?1", lead.ID)
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		owner.editSessions(func(m *core.SnapshotMap[string, core.SessionRecord]) any {
			m.GetMut(lead.ID).State = core.SessionStateDestroyedWithDataLoss
			return nil
		})
		return struct{}{}
	})
	if shown, raw, indexed := held(); shown != 0 || raw != 0 || indexed != 0 {
		t.Fatalf("after: shown %d, raw %d, indexed %d", shown, raw, indexed)
	}
}

func TestDecisionReviewCheckinValidationAndDurableUnlock(t *testing.T) {
	const child = "MJ_TEST_REVIEW_CHECKIN_RESPONSE"
	if os.Getenv(child) == "" {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName("mj_daemon::decision::tests", t.Name())).Env(child, "1").Env("MJ_INSTANCE", "review-checkin-test").IsolatedStore(t.TempDir()))
		return
	}
	installIsolatedWriter(t)
	workspace, err := store.CreateWorkspace("checkin")
	if err != nil {
		t.Fatal(err)
	}
	lead := runtimeTestSession("checkin-lead", workspace.ID, core.SessionStateRunning)
	if err = store.SaveSession(&lead); err != nil {
		t.Fatal(err)
	}
	var review core.TurnReviewState
	for _, id := range []string{"one", "two", "three"} {
		review.RecordFindingsRound([]string{"/repo", "/other"}, id)
	}
	if err = store.SaveTurnReviewState(lead.ID, &review); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	proposed, err := state.ProposeDecision(t.Context(), store.ProposeDecisionInput{SessionID: lead.ID, RequestID: "three", Proposal: core.DecisionProposalInput{Headline: "Choose a cache design", ReviewRoot: "/repo", Options: []core.DecisionOption{{ID: "continue", Label: "Keep cache", Consequence: "Lower latency"}}}})
	if err != nil {
		t.Fatal(err)
	}
	card := proposed.Card
	lead.State = core.SessionStateStopped
	if err = store.SaveSession(&lead); err != nil {
		t.Fatal(err)
	}
	_, err = state.RespondDecision(t.Context(), store.RespondDecisionInput{SessionID: lead.ID, DecisionID: card.DecisionID, Kind: core.DecisionResponseKindOption, OptionID: "continue"})
	refusal, ok := core.RefusalOf(err)
	if !ok || refusal.Kind() != core.RefusalKindPrecondition {
		t.Fatalf("stopped response: %v", err)
	}
	savedWhileStopped, err := store.TurnReviewState(lead.ID)
	if err != nil || len(savedWhileStopped.ArmedRoots([]string{"/repo"})) != 1 {
		t.Fatalf("stopped gate: %#v %v", savedWhileStopped, err)
	}
	openCard, err := store.LoadDecisionCard(lead.ID, card.DecisionID)
	if err != nil || openCard.Status != core.DecisionCardStatusOpen {
		t.Fatalf("stopped card: %#v %v", openCard, err)
	}
	lead.State = core.SessionStateRunning
	if err = store.SaveSession(&lead); err != nil {
		t.Fatal(err)
	}
	ask := store.AskDecisionQuestionInput{SessionID: lead.ID, DecisionID: card.DecisionID, RequestID: "ask", Question: "What changes?"}
	asked, err := state.AskDecisionQuestion(t.Context(), ask)
	if err != nil || asked.Duplicate || asked.Card.Status != core.DecisionCardStatusOpen || len(asked.Card.UserQuestions) != 1 {
		t.Fatalf("ask: %#v %v", asked, err)
	}
	persisted, err := store.TurnReviewState(lead.ID)
	if err != nil || len(persisted.ArmedRoots([]string{"/repo", "/other"})) != 2 {
		t.Fatalf("question changed gate: %+v %v", persisted, err)
	}
	for _, in := range []store.RespondDecisionInput{
		{Kind: core.DecisionResponseKindDismiss},
		{Kind: core.DecisionResponseKindOption, OptionID: "missing"},
		{Kind: core.DecisionResponseKindNote, Note: " "},
		{Kind: core.DecisionResponseKindNote, Note: strings.Repeat("x", core.RelayCommandByteBudget)},
	} {
		in.SessionID, in.DecisionID = lead.ID, card.DecisionID
		if _, err = state.RespondDecision(t.Context(), in); err == nil {
			t.Fatalf("accepted invalid response %s", in.Kind)
		}
		saved, e := store.TurnReviewState(lead.ID)
		if e != nil || len(saved.ArmedRoots([]string{"/repo"})) != 1 {
			t.Fatalf("invalid response unlocked gate: %#v %v", saved, e)
		}
	}
	if _, err = state.RespondDecision(t.Context(), store.RespondDecisionInput{SessionID: lead.ID, DecisionID: card.DecisionID, Kind: core.DecisionResponseKindOption, OptionID: "continue"}); err != nil {
		t.Fatal(err)
	}
	replay, err := state.ProposeDecision(t.Context(), store.ProposeDecisionInput{SessionID: lead.ID, RequestID: "three", Proposal: core.DecisionProposalInput{ReviewCheckin: true}})
	if err != nil || replay.Card.Status != core.DecisionCardStatusAnswered {
		t.Fatalf("answered replay: %#v %v", replay, err)
	}
	withdrawal, err := state.WithdrawDecision(t.Context(), lead.ID, card.DecisionID)
	if err != nil || withdrawal.Status != "already_answered" {
		t.Fatalf("answered withdrawal: %#v %v", withdrawal, err)
	}

	saved, err := store.TurnReviewState(lead.ID)
	if err != nil || len(saved.ArmedRoots([]string{"/repo"})) != 0 {
		t.Fatalf("gate not durably unlocked: %#v %v", saved, err)
	}
	if len(saved.ArmedRoots([]string{"/other"})) != 1 {
		t.Fatal("answer unlocked another root")
	}
	card, err = store.LoadDecisionCard(lead.ID, card.DecisionID)
	if err != nil || card.Status != core.DecisionCardStatusAnswered {
		t.Fatalf("card not answered: %#v %v", card, err)
	}
	pending, err := store.PendingMailboxEvents(10)
	if err != nil || len(pending) != 2 {
		t.Fatalf("mailbox: %#v %v", pending, err)
	}
	repeated, err := state.AskDecisionQuestion(t.Context(), ask)
	if err != nil || !repeated.Duplicate || repeated.Card.Status != core.DecisionCardStatusAnswered {
		t.Fatalf("retry after answer: %+v %v", repeated, err)
	}
	var question core.MailboxEvent
	if err = json.Unmarshal([]byte(pending[0].EventJSON), &question); err != nil || question.Source != "decision-question" || question.IsDecisionResponse() || !question.Wake || !strings.Contains(core.RenderMailboxEvent(&question), ask.Question) {
		t.Fatalf("question: %+v %v", question, err)
	}
	var event core.MailboxEvent
	if err = json.Unmarshal([]byte(pending[1].EventJSON), &event); err != nil {
		t.Fatal(err)
	}
	body, ok := event.Body.(core.MailboxEventBodySessionMessage)
	if !ok || body.From.Type != core.SenderUser {
		t.Fatalf("sender: %#v", event.Body)
	}
	if text := core.RenderMailboxEvent(&event); !strings.Contains(text, "Keep cache") || !strings.Contains(text, "Lower latency") {
		t.Fatalf("missing bespoke choice in mailbox: %s", text)
	}
}

func TestDecisionSupervisorCheckinPreservesGate(t *testing.T) {
	const child = "MJ_TEST_REVIEW_SUPERVISOR_CHECKIN"
	if os.Getenv(child) == "" {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName("mj_daemon::decision::tests", t.Name())).Env(child, "1").Env("MJ_INSTANCE", "supervisor-checkin-test").IsolatedStore(t.TempDir()))
		return
	}
	installIsolatedWriter(t)
	workspace, err := store.CreateWorkspace("checkin")
	if err != nil {
		t.Fatal(err)
	}
	lead := runtimeTestSession("checkin-supervisor", workspace.ID, core.SessionStateRunning)
	if err = store.SaveSession(&lead); err != nil {
		t.Fatal(err)
	}
	var state core.TurnReviewState
	for _, id := range []string{"one", "two", "three"} {
		state.RecordFindingsRound([]string{"/repo"}, id)
	}
	if err = store.SaveTurnReviewState(lead.ID, &state); err != nil {
		t.Fatal(err)
	}
	runtime := testRuntimeStateLoadingTheStore(t)
	proposed, err := runtime.ProposeDecision(t.Context(), store.ProposeDecisionInput{SessionID: lead.ID, RequestID: "three", Proposal: core.DecisionProposalInput{Headline: "Choose a cache design", ReviewCheckin: true, Options: []core.DecisionOption{{ID: "continue", Label: "Keep cache", Consequence: "Lower latency"}}}})
	if err != nil {
		t.Fatal(err)
	}
	card := proposed.Card
	runtime.reviewHost.RecordSupervisorCheckin(lead.ID)
	_, err = runtime.RespondDecision(t.Context(), store.RespondDecisionInput{SessionID: lead.ID, DecisionID: card.DecisionID, Kind: core.DecisionResponseKindOption, OptionID: "continue"})
	if err != nil {
		t.Fatalf("chat withdrew card before its answer: %v", err)
	}
	got, err := store.LoadDecisionCard(lead.ID, card.DecisionID)
	if err != nil || got.Status != core.DecisionCardStatusAnswered {
		t.Fatalf("card: %#v %v", got, err)
	}
	saved, err := store.TurnReviewState(lead.ID)
	if err != nil || len(saved.ArmedRoots([]string{"/repo"})) != 0 {
		t.Fatalf("answer did not clear gate: %#v %v", saved, err)
	}

}

func TestReviewCheckinAwayNoteKeepsGatePaused(t *testing.T) {
	note := decisionProposalNote(store.ProposeDecisionOutcome{Card: core.DecisionCard{Kind: core.DecisionCardKindReviewCheckin, Status: core.DecisionCardStatusOpen}, OperatorAway: true})
	if !strings.Contains(note, "stay blocked") || strings.Contains(note, "withdraw_decision") || strings.Contains(note, "proceed") {
		t.Fatalf("away note: %s", note)
	}
	answered := decisionProposalNote(store.ProposeDecisionOutcome{Card: core.DecisionCard{Kind: core.DecisionCardKindReviewCheckin, Status: core.DecisionCardStatusAnswered}})
	if !strings.Contains(answered, "already been answered") || strings.Contains(answered, "is open") {
		t.Fatalf("answered retry note: %s", answered)
	}
	withdrawnCheckin := decisionProposalNote(store.ProposeDecisionOutcome{Card: core.DecisionCard{Kind: core.DecisionCardKindReviewCheckin, Status: core.DecisionCardStatusWithdrawn}})
	if !strings.Contains(withdrawnCheckin, "already withdrawn") || !strings.Contains(withdrawnCheckin, "paused") || strings.Contains(withdrawnCheckin, "is open") {
		t.Fatalf("withdrawn check-in retry note: %s", withdrawnCheckin)
	}
	withdrawnOrdinary := decisionProposalNote(store.ProposeDecisionOutcome{Card: core.DecisionCard{Status: core.DecisionCardStatusWithdrawn}})
	if !strings.Contains(withdrawnOrdinary, "already withdrawn") || strings.Contains(withdrawnOrdinary, "is open") {
		t.Fatalf("withdrawn ordinary retry note: %s", withdrawnOrdinary)
	}
}

func TestReviewCheckinProtocolGatingAcrossUpgradeHandoff(t *testing.T) {
	const child = "MJ_TEST_REVIEW_CHECKIN_PROTOCOL_GATE"
	if os.Getenv(child) == "" {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName("mj_daemon::decision::tests", t.Name())).Env(child, "1").Env("MJ_INSTANCE", "review-checkin-protocol-test").IsolatedStore(t.TempDir()))
		return
	}
	installIsolatedWriter(t)
	workspace, err := store.CreateWorkspace("checkin-protocol")
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"lead-new", "lead-old", "lead-unknown"} {
		lead := runtimeTestSession(id, workspace.ID, core.SessionStateRunning)
		if err = store.SaveSession(&lead); err != nil {
			t.Fatal(err)
		}
	}
	runtime := testRuntimeStateLoadingTheStore(t)
	publishProtocol := func(sessionID string, protocol *uint32) {
		view := readyStartupView()
		operational := *view.Snapshot.Operational.Get()
		operational.RelayProtocolVersion = protocol
		view.Snapshot.Operational = core.NewSharedSnapshot(operational)
		withOwner(runtime, func(owner *runtimeStateOwner) struct{} {
			owner.publishView(sessionID, view)
			return struct{}{}
		})
	}
	newProto := core.RelayReviewCheckinCardProtocol
	oldProto := core.RelayReviewCheckinCardProtocol - 1
	publishProtocol("lead-new", &newProto)
	publishProtocol("lead-old", &oldProto)
	publishProtocol("lead-unknown", nil)

	env := &ControllerEnvironment{runtimeField: new(async.OnceLock[*RuntimeState])}
	env.runtimeField.Set(runtime)
	for _, tc := range []struct {
		sessionID string
		want      core.ReviewCheckinTarget
	}{
		{"lead-new", core.ReviewCheckinTargetCard},
		{"lead-old", core.ReviewCheckinTargetUser},
		{"lead-unknown", core.ReviewCheckinTargetUser},
	} {
		var review core.TurnReviewState
		for _, id := range []string{"one", "two", "three"} {
			review.RecordFindingsRound([]string{"/repo"}, id)
		}
		round := uint32(3)
		checkin := core.ReviewCheckinTargetUser
		event := core.MailboxEvent{
			Key:    "push-review:" + tc.sessionID + ":three:/repo",
			Source: "review",
			Wake:   true,
			Body: core.MailboxEventBodyReviewVerdict{
				ReviewID:   "three",
				Repository: "/repo",
				Verdict:    core.ReviewVerdictFindings{Synthesis: "finding", Evidence: core.ReviewPassEvidence{ChainRound: &round, Checkin: &checkin}},
			},
		}
		chains, err := env.DeliverVerdict(tc.sessionID, "three", &review, core.FinishedReviewResolutionCompleted, []core.MailboxEvent{event}, nil)
		if err != nil {
			t.Fatalf("%s: %v", tc.sessionID, err)
		}
		chain := chains["/repo"]
		if !chain.IsArmed() || chain.CheckinTarget == nil || *chain.CheckinTarget != tc.want {
			t.Fatalf("%s: chain = %#v, want target %q", tc.sessionID, chain, tc.want)
		}
	}

	// An older worker (or one with unknown protocol during upgrade handoff) must
	// not be able to withdraw an open pre-upgrade check-in card that it cannot
	// replace with a bespoke review_checkin proposal, while a protocol-116 worker can.
	propose := func(sessionID, reqID string) core.DecisionCard {
		t.Helper()
		out, err := runtime.ProposeDecision(t.Context(), store.ProposeDecisionInput{
			SessionID: sessionID,
			RequestID: reqID,
			Proposal:  core.DecisionProposalInput{Headline: "Check in", ReviewCheckin: true, Options: []core.DecisionOption{{ID: "a", Label: "A"}}},
		})
		if err != nil {
			t.Fatalf("%s propose: %v", sessionID, err)
		}
		return out.Card
	}
	newCard := propose("lead-new", "new-card")
	oldCard := propose("lead-old", "old-card")
	if _, err := runtime.WithdrawDecision(t.Context(), "lead-old", oldCard.DecisionID); err == nil {
		t.Fatal("legacy worker withdrew an open review check-in card")
	}
	withdrawn, err := runtime.WithdrawDecision(t.Context(), "lead-new", newCard.DecisionID)
	if err != nil || withdrawn.Status != "withdrawn" {
		t.Fatalf("new worker withdraw: %#v, %v", withdrawn, err)
	}
}

func TestActivityDecisionResponsesAcrossRestart(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	workspace, err := store.CreateWorkspace("decisions")
	if err != nil {
		t.Fatal(err)
	}
	lead := runtimeTestSession("decision-lead", workspace.ID, core.SessionStateRunning)
	if err := store.SaveSession(&lead); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	for _, kind := range []core.DecisionResponseKind{core.DecisionResponseKindOption, core.DecisionResponseKindNote, core.DecisionResponseKindDismiss} {
		proposal := core.DecisionProposalInput{Headline: "Choose", Options: []core.DecisionOption{{ID: "a", Label: "A"}}}
		card, err := store.ProposeDecision(store.ProposeDecisionInput{SessionID: lead.ID, RequestID: string(kind), Proposal: proposal})
		if err != nil {
			t.Fatal(err)
		}
		input := store.RespondDecisionInput{SessionID: lead.ID, DecisionID: card.Card.DecisionID, Kind: kind}
		if kind == core.DecisionResponseKindOption {
			input.OptionID = "a"
		}
		if kind != core.DecisionResponseKindDismiss {
			input.Note = "My note"
		}
		for _, duplicate := range []bool{false, true} {
			if out, err := state.RespondDecision(t.Context(), input); err != nil || out.Duplicate != duplicate {
				t.Fatalf("reply %s duplicate=%v: %+v %v", kind, duplicate, out, err)
			}
		}
	}
	// The tracker can miss the entire interval when these cards were open.
	for i := 0; i < 2; i++ {
		state = testRuntimeStateLoadingTheStore(t)
		persisted, err := store.LoadActivityState()
		if err != nil {
			t.Fatal(err)
		}
		state.activity.publish(persisted)
		p, err := state.runtimePublication()
		if err != nil {
			t.Fatal(err)
		}
		feed, err := state.updateActivity(&p, 0)
		if err != nil {
			t.Fatal(err)
		}
		var answers []core.ActivityFeedEntry
		for _, e := range feed.Entries {
			if e.Kind == core.ActivityResponse {
				answers = append(answers, e)
			}
		}
		if len(answers) != 3 || p.DecisionCards.Len() != 0 {
			t.Fatalf("unexpected Activity after restart: %+v", feed)
		}
		for j, want := range []core.ActivityResponseContent{{Choice: "A", Note: "My note"}, {Note: "My note"}, {Dismissed: true}} {
			e := answers[j]
			if first := feed.Entries[2*j]; first.Kind != core.ActivityDecision || first.DecisionID != e.DecisionID || first.Headline != e.Headline {
				t.Fatalf("question missing before answer %d: %+v", j, feed.Entries)
			}
			if e.Headline != "Choose" || e.Seq != uint64(2*j+2) || e.Response == nil || *e.Response != want || e.CreatedAtMs <= 0 || e.SessionID != lead.ID {
				t.Fatalf("response %d: %+v", j, e)
			}
		}
	}
}
