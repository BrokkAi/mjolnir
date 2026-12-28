// Port of the inline test module `tests` of mj-daemon/src/daemon/attention.rs,
// with the `#[cfg(test)]` helpers `project`, `project_ids` and
// `with_test_verdicts` of that file.

package daemon

import (
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// attnProject is `project`: the attention of every record and native agent.
func attnProject(runtime *wiretypes.RuntimeProjection) map[string]core.SessionAttention {
	ids := map[string]struct{}{}
	for id := range runtime.Records.Keys() {
		ids[id] = struct{}{}
	}
	for id := range runtime.NativeAgents.Keys() {
		ids[id] = struct{}{}
	}
	return attnProjectIDs(runtime, ids)
}

// attnProjectIDs is `project_ids`.
func attnProjectIDs(runtime *wiretypes.RuntimeProjection, ids map[string]struct{}) map[string]core.SessionAttention {
	with := attnWithTestVerdicts(runtime)
	return projectStates(&with, ids, nil, nil).states
}

// attnWithTestVerdicts is `with_test_verdicts`: a projection without verdicts
// gets the ones the daemon would have published for it.
func attnWithTestVerdicts(runtime *wiretypes.RuntimeProjection) wiretypes.RuntimeProjection {
	if !runtime.Verdicts.IsEmpty() {
		return *runtime
	}
	clone := *runtime
	var empty wiretypes.RuntimeProjection
	projectActivity(&clone, &empty, nil, nil)
	return clone
}

// attnProjectStates is the tests module's `project_states` wrapper.
func attnProjectStates(runtime *wiretypes.RuntimeProjection, ids map[string]struct{}) attentionProjection {
	with := attnWithTestVerdicts(runtime)
	return projectStates(&with, ids, nil, nil)
}

func update(previous, next *wiretypes.RuntimeProjection, committed *store.CommittedState) {
	updateAttention(previous, next, committed, nil, nil)
}

// attnUpdate is the tests module's `update` wrapper.
func attnUpdate(previous *wiretypes.RuntimeProjection, next *wiretypes.RuntimeProjection) {
	projectActivity(next, previous, nil, nil)
	update(previous, next, nil)
}

func attnIDs(ids ...string) map[string]struct{} {
	set := map[string]struct{}{}
	for _, id := range ids {
		set[id] = struct{}{}
	}
	return set
}

// attnRecordIDs is `runtime.records.keys().cloned().collect()`.
func attnRecordIDs(runtime *wiretypes.RuntimeProjection) map[string]struct{} {
	return attnIDs(slices.Collect(runtime.Records.Keys())...)
}

// attnValues is `map.iter().collect::<BTreeMap<_, _>>()` for a snapshot map.
func attnValues[V any](m core.SnapshotMap[string, V]) map[string]V {
	values := map[string]V{}
	for id, value := range m.All() {
		values[id] = *value
	}
	return values
}

// attnRuntime is the tests module's `runtime()`.
func attnRuntime() wiretypes.RuntimeProjection {
	var runtime wiretypes.RuntimeProjection
	runtime.Metadata.Config = core.NewSharedSnapshot(runtimeTestConfig())
	for _, id := range []string{"parent", "child"} {
		runtime.Records.Insert(id, runtimeTestSession(id, "workspace", core.SessionStateRunning))
		runtime.Sessions.Insert(id, client.RuntimeSessionViewFromManaged(id, client.ManagedSessionView{Connected: true}))
	}
	return runtime
}

// attnSetOperational is `view.operational = Some(live.into())`, or None for a
// nil live: the view gets its own pointer, so a projection cloned earlier
// keeps the state it had.
func attnSetOperational(runtime *wiretypes.RuntimeProjection, id string, live *core.RelayOperationalState) {
	view := runtime.Sessions.GetMut(id)
	if view == nil {
		panic("no session view " + id)
	}
	if live == nil {
		view.Operational = nil
		return
	}
	snapshot := core.NewSharedSnapshot(*live)
	view.Operational = &snapshot
}

// attnRequest is an ElicitationRequest with no title, description or fields.
func attnRequest(id, message string) core.ElicitationRequest {
	return core.ElicitationRequest{ID: id, Message: message, Fields: []core.ElicitationField{}}
}

// attnSubagent is the plain `SubagentMetadata` the tests insert: a worker
// with every other field empty.
func attnSubagent(child, parent string) core.SubagentMetadata {
	return core.SubagentMetadata{
		Kind:            core.SubagentKindWorker,
		ChildSessionID:  child,
		ParentSessionID: parent,
	}
}

// attnEditElicitation edits one pending form of a projection in a copy of
// the list, as Rust's value semantics do: a tail published earlier holds the
// header's slice and must keep the form it had.
func attnEditElicitation(materialized *core.MaterializedSession, index int, edit func(request *core.ElicitationRequest)) {
	requests := slices.Clone(materialized.PendingElicitations)
	edit(&requests[index])
	materialized.PendingElicitations = requests
}

// attnEditOutcome edits the last turn outcome of a projection in a copy, for
// the same reason.
func attnEditOutcome(materialized *core.MaterializedSession, edit func(outcome *core.MaterializedTurnOutcome)) {
	outcome := *materialized.LastTurnOutcome
	edit(&outcome)
	materialized.LastTurnOutcome = &outcome
}

func attnTail(materialized *core.MaterializedSession, limit int) wiretypes.SessionTail {
	window := core.ProjectionWindowOf(materialized)
	return wiretypes.SessionTailOf(materialized, &window, limit)
}

func attnPublish(tail *wiretypes.SessionTail, materialized *core.MaterializedSession, limit int) {
	window := core.ProjectionWindowOf(materialized)
	tail.Publish(materialized, &window, limit)
}

func attnCardEqual(a, b *wiretypes.NotificationCard) bool {
	if a == nil || b == nil {
		return a == b
	}
	return reflect.DeepEqual(*a, *b)
}

func attnSortedKeys[V any](m core.SnapshotMap[string, V]) []string {
	return slices.Collect(m.Keys())
}

func attnStringKeys[V any](m map[string]V) []string {
	return slices.Sorted(maps.Keys(m))
}

// attnReview is a review view of `session` in `phase` with nothing else set.
func attnReview(session string, phase core.TurnReviewPhase) wiretypes.RuntimeReviewView {
	return wiretypes.RuntimeReviewView{SessionID: session, Phase: phase, Roles: []core.RoleStatus{}}
}

// Hard-won: 8dd7f6384: native requests shared one push identity and review verdicts had none.
func TestNativeFormsPromoteTheOwnerAndFinishedChildrenAreIdle(t *testing.T) {
	runtime := attnRuntime()
	agent := core.NativeAgent{
		OwnerSessionID:  "parent",
		SessionID:       "native",
		ParentSessionID: nil,
		Name:            "Inspect",
		Task:            "Inspect files",
		State:           core.NativeAgentStateRunning,
	}
	id := agent.ViewID()
	request := func(id string) core.ElicitationRequest { return attnRequest(id, "Approve the native action?") }
	// Hard-won: 56747ef: opaque harness IDs collided with generated native/verdict prefixes.
	for _, opaqueID := range []string{"native.real-request", "review-verdict.real-request"} {
		primary := runtime
		materialized := core.MaterializedSessionEmpty("parent")
		materialized.PendingElicitations = []core.ElicitationRequest{request(opaqueID)}
		primary.Transcripts.Insert("parent", wiretypes.SessionTailOf(&materialized, &core.ProjectionWindow{}, 12))
		cards := attnProjectStates(&primary, attnIDs("parent")).cards
		encoded, err := json.Marshal(cards["parent"])
		if err != nil {
			t.Fatal(err)
		}
		var card wiretypes.NotificationCard
		if err := json.Unmarshal(encoded, &card); err != nil {
			t.Fatal(err)
		}
		form := card.Form
		if form == nil {
			t.Fatalf("no form for %s", opaqueID)
		}
		if form.RequestID != opaqueID {
			t.Fatalf("form request = %q, want %q", form.RequestID, opaqueID)
		}
		if !form.RequiresElicitation() {
			t.Fatalf("form %s does not require an elicitation", opaqueID)
		}
		if form.IsNative() {
			t.Fatalf("form %s is native", opaqueID)
		}
	}
	projection := core.MaterializedSessionEmpty(id)
	view := core.NativeAgentView{
		GenerationOrdinal: 1,
		Agent:             agent,
		Projection:        projection,
		PendingInputTimes: map[string]int64{},
	}
	view.ApplyActivity(42, &[]core.ElicitationRequest{request("first-request")})
	summary := core.NativeAgentSummaryOf(&view)
	runtime.NativeAgents.Insert(id, summary)
	attention := attnProject(&runtime)
	if attention[id] != core.SessionAttentionNeedsInput {
		t.Fatalf("native attention = %v", attention[id])
	}
	if attention["parent"] != core.SessionAttentionNeedsInput {
		t.Fatalf("parent attention = %v", attention["parent"])
	}
	projected := attnProjectStates(&runtime, attnIDs("parent", id))
	card := projected.cards["parent"]
	if card.Holder == nil || *card.Holder != "parent" {
		t.Fatalf("card holder = %v", card.Holder)
	}
	form := card.Form
	if form == nil {
		t.Fatal("the card has no form")
	}
	firstRequest := fmt.Sprintf("native.%d:%s.1.first-request", len(id), id)
	if form.RequestID != firstRequest {
		t.Fatalf("form request = %q, want %q", form.RequestID, firstRequest)
	}
	if !form.IsNative() {
		t.Fatal("the form is not native")
	}
	if form.Message != "Approve the native action?" {
		t.Fatalf("form message = %q", form.Message)
	}
	if form.RaisedAtMs != 42 {
		t.Fatalf("form raised at %d", form.RaisedAtMs)
	}
	if card.SinceMs != 42 {
		t.Fatalf("card since %d", card.SinceMs)
	}

	mixed := runtime
	live := runtimeTestOperational("parent")
	protocol := core.RelayNotificationStackProtocol
	live.RelayProtocolVersion = &protocol
	live.NotificationStack = core.NotificationStack{
		Revision: 11,
		Entries: []core.NotificationStackEntry{{
			CompletedAtMs:    60,
			CompletedOrdinal: 10,
			Kind:             core.NotificationKindImportant,
			Message:          core.EntryMessageNone{},
		}},
	}
	attnSetOperational(&mixed, "parent", &live)
	mixedProjection := attnProjectStates(&mixed, attnIDs("parent"))
	mixedCard := mixedProjection.cards["parent"]
	if len(mixedCard.Entries) != 1 {
		t.Fatalf("mixed entries = %d", len(mixedCard.Entries))
	}
	if mixedCard.SinceMs != 42 {
		t.Fatalf("mixed card since %d", mixedCard.SinceMs)
	}

	if _, ok := projected.cards[id]; ok {
		t.Fatal("the native agent has a card of its own")
	}
	// The persisted view retains the raise time as the relay records
	// ordinary activity or updates the same outstanding request.
	encoded, err := core.SerdeJSON(view)
	if err != nil {
		t.Fatal(err)
	}
	var persisted core.NativeAgentView
	if err := json.Unmarshal(encoded, &persisted); err != nil {
		t.Fatal(err)
	}
	view = persisted
	view.ApplyActivity(80, nil)
	view.ApplyActivity(90, &[]core.ElicitationRequest{request("first-request")})
	runtime.NativeAgents.Insert(id, core.NativeAgentSummaryOf(&view))
	active := attnProjectStates(&runtime, attnIDs("parent"))
	if !reflect.DeepEqual(active.cards["parent"], card) {
		t.Fatalf("the card changed with the same request: %+v, want %+v", active.cards["parent"], card)
	}

	view.ApplyActivity(100, &[]core.ElicitationRequest{request("first-request"), request("second-request")})
	runtime.NativeAgents.Insert(id, core.NativeAgentSummaryOf(&view))
	revised := attnProjectStates(&runtime, attnIDs("parent"))
	card = revised.cards["parent"]
	form = card.Form
	if form == nil {
		t.Fatal("the revised card has no form")
	}
	if want := fmt.Sprintf("native.%d:%s.1.second-request", len(id), id); form.RequestID != want {
		t.Fatalf("revised form request = %q, want %q", form.RequestID, want)
	}
	if form.RaisedAtMs != 100 {
		t.Fatalf("revised form raised at %d", form.RaisedAtMs)
	}
	if card.SinceMs != 100 {
		t.Fatalf("revised card since %d", card.SinceMs)
	}

	view.ApplyActivity(110, &[]core.ElicitationRequest{request("first-request")})
	runtime.NativeAgents.Insert(id, core.NativeAgentSummaryOf(&view))
	resurfaced := attnProjectStates(&runtime, attnIDs("parent"))
	if resurfaced.cards["parent"].SinceMs != 42 {
		t.Fatalf("resurfaced card since %d", resurfaced.cards["parent"].SinceMs)
	}

	nested := runtime
	nested.Subagents.Insert("child", core.SubagentMetadataFrom(&core.SubagentRecord{
		Kind:            core.SubagentKindWorker,
		ChildSessionID:  "child",
		ParentSessionID: "parent",
		TaskName:        "task",
		ProfileID:       "codex",
		InitialPrompt:   "do the task",
		RequestKey:      "request-child",
		CreatedAt:       "2026-09-03T00:00:00Z",
	}))
	nestedView := view
	nestedView.Agent.OwnerSessionID = "child"
	nested.NativeAgents.Remove(id)
	nestedSummary := core.NativeAgentSummaryOf(&nestedView)
	nested.NativeAgents.Insert(nestedView.Agent.ViewID(), nestedSummary)
	ids := attnIDs("child", "parent")
	nestedProjection := attnProjectStates(&nested, ids)
	if nestedProjection.states["parent"] != core.SessionAttentionNeedsInput {
		t.Fatalf("nested parent attention = %v", nestedProjection.states["parent"])
	}
	if got := attnStringKeys(nestedProjection.cards); !slices.Equal(got, []string{"child"}) {
		t.Fatalf("nested cards = %v", got)
	}
	nested.Records.GetMut("child").NotificationsIgnored = true
	nestedProjection = attnProjectStates(&nested, ids)
	if got := attnStringKeys(nestedProjection.cards); !slices.Equal(got, []string{"parent"}) {
		t.Fatalf("muted cards = %v", got)
	}
	if holder := nestedProjection.cards["parent"].Holder; holder == nil || *holder != "child" {
		t.Fatalf("muted card holder = %v", holder)
	}

	view.ApplyActivity(120, &[]core.ElicitationRequest{})
	if len(view.PendingInputTimes) != 0 {
		t.Fatalf("pending input times = %v", view.PendingInputTimes)
	}
	view.Agent.State = core.NativeAgentStateCompleted
	runtime.NativeAgents.Insert(id, core.NativeAgentSummaryOf(&view))
	if got := attnProject(&runtime)[id]; got != core.SessionAttentionIdle {
		t.Fatalf("finished native attention = %v", got)
	}
	if got := attnProject(&runtime)["parent"]; got == core.SessionAttentionNeedsInput {
		t.Fatalf("parent attention after the native agent finished = %v", got)
	}
}

// Hard-won: c9867384e: automatic review findings delivery flashed a NeedsInput card while verdict delivery was in flight.
func TestFindingsVerdictDeliveryDoesNotFlashNeedsInput(t *testing.T) {
	reviewerB, reviewerA := "reviewer-b", "reviewer-a"
	reviewer := "reviewer"
	findings := func() wiretypes.RuntimeReviewView {
		return wiretypes.RuntimeReviewView{
			SessionID:      "parent",
			ChildSessionID: &reviewer,
			Phase: core.TurnReviewPhaseVerdict{Verdict: core.ReviewVerdictFindings{
				Synthesis: "Codify the ownership rule",
			}},
			Roles: []core.RoleStatus{
				{Role: "reviewer-b", Label: "reviewer-b", State: core.RoleStateFindings, ChildSessionID: &reviewerB},
				{Role: "reviewer-a", Label: "reviewer-a", State: core.RoleStateFindings, ChildSessionID: &reviewerA},
			},
			Status:    "delivering review verdict",
			Questions: []wiretypes.ReviewerQuestion{},
		}
	}

	runtime := attnRuntime()
	runtime.Metadata.Reviews = append(runtime.Metadata.Reviews, findings())
	projection := attnProjectStates(&runtime, attnIDs("parent"))
	if projection.states["parent"] != core.SessionAttentionWorking {
		t.Fatalf("attention = %v", projection.states["parent"])
	}
	if _, ok := projection.cards["parent"]; ok {
		t.Fatal("a card flashed during verdict delivery")
	}

	live := runtimeTestOperational("parent")
	protocol := core.RelayNotificationStackProtocol
	live.RelayProtocolVersion = &protocol
	live.NotificationStack = core.NotificationStack{
		Revision: 3,
		Entries: []core.NotificationStackEntry{{
			CompletedAtMs:    40,
			CompletedOrdinal: 8,
			Kind:             core.NotificationKindNeedsInput,
			Message:          core.EntryMessageFound{Value: "agent:question"},
		}},
	}
	attnSetOperational(&runtime, "parent", &live)
	projection = attnProjectStates(&runtime, attnIDs("parent"))
	card := projection.cards["parent"]
	if card.Badge != core.NotificationKindImportant {
		t.Fatalf("badge = %v", card.Badge)
	}
	if card.Form != nil {
		t.Fatalf("form = %+v", card.Form)
	}
	if card.Holder != nil {
		t.Fatalf("holder = %v", *card.Holder)
	}

	attnSetOperational(&runtime, "parent", nil)
	runtime.Metadata.Reviews[0].Questions = []wiretypes.ReviewerQuestion{{
		Role:    "parent",
		Request: attnRequest("open-question", "Which owner?"),
	}}
	if got := attnProjectStates(&runtime, attnIDs("parent")).states["parent"]; got != core.SessionAttentionNeedsInput {
		t.Fatalf("attention with an open reviewer question = %v", got)
	}
}

// Hard-won: 8dd7f63840: muting cards also removed the visible attention dismissal target.
func TestNotificationStackIsLatchedDuringWorkButFailureKeepsPrecedence(t *testing.T) {
	next := attnRuntime()
	worker := runtimeTestOperational("parent")
	protocol := core.RelayNotificationStackProtocol
	worker.RelayProtocolVersion = &protocol
	worker.HarnessTurn = &core.HarnessTurn{StartedAtMs: 1}
	questionMessage := "agent:question"
	worker.OpenRequest = &core.OpenRequest{
		Question:        core.InferredQuestion{CompletedOrdinal: 11, TurnID: "question"},
		QuestionMessage: &questionMessage,
	}
	worker.NotificationStack = core.NotificationStack{
		Revision: 14,
		Entries: []core.NotificationStackEntry{
			{CompletedAtMs: 20, CompletedOrdinal: 10, Kind: core.NotificationKindImportant, Message: core.EntryMessageFound{Value: "agent:earlier"}},
			{CompletedAtMs: 30, CompletedOrdinal: 11, Kind: core.NotificationKindNeedsInput, Message: core.EntryMessageFound{Value: "agent:question"}},
		},
	}
	attnSetOperational(&next, "parent", &worker)
	materialized := core.MaterializedSessionEmpty("parent")
	materialized.LastTurnOutcome = &core.MaterializedTurnOutcome{
		CommandID:        "question",
		CompletedOrdinal: 11,
		CompletedAtMs:    30,
		Outcome:          core.TurnOutcomeKindCompleted{StopReason: "end_turn"},
	}
	next.Transcripts.Insert("parent", attnTail(&materialized, 0))
	var previous wiretypes.RuntimeProjection
	publish := func() *wiretypes.NotificationCard {
		attnUpdate(&previous, &next)
		previous = next
		held := next.Metadata.NotificationCards.GetShared("parent")
		if held == nil {
			return nil
		}
		card := *held
		return &card
	}
	card := publish()
	if card == nil {
		t.Fatal("no card for the stack question")
	}
	if card.Badge != core.NotificationKindImportant {
		t.Fatalf("badge = %v", card.Badge)
	}
	expected := append([]core.NotificationStackEntry(nil), worker.NotificationStack.Entries...)
	expected[1].Kind = core.NotificationKindImportant
	if !reflect.DeepEqual(card.Entries, expected) {
		t.Fatalf("entries = %+v, want %+v", card.Entries, worker.NotificationStack.Entries)
	}
	if card.SinceMs != 20 {
		t.Fatalf("since = %d", card.SinceMs)
	}
	if got := next.Metadata.SessionAttention.GetShared("parent"); got == nil || *got != core.SessionAttentionImportant {
		t.Fatalf("attention = %v", got)
	}

	// Later own-work snapshots and child-only activity cannot retract a stack question.
	next.Subagents.Insert("child", attnSubagent("child", "parent"))
	child := runtimeTestOperational("child")
	child.HarnessTurn = &core.HarnessTurn{StartedAtMs: 40}
	attnSetOperational(&next, "child", &child)
	if got := publish(); !attnCardEqual(got, card) {
		t.Fatalf("card with a working child = %+v, want %+v", got, card)
	}
	child.HarnessTurn = nil
	attnSetOperational(&next, "child", &child)
	if got := publish(); !attnCardEqual(got, card) {
		t.Fatalf("card with an idle child = %+v, want %+v", got, card)
	}
	worker.NativeAgentCount = 1
	attnSetOperational(&next, "parent", &worker)
	if got := publish(); !attnCardEqual(got, card) {
		t.Fatalf("card with a native agent = %+v, want %+v", got, card)
	}

	next.Records.GetMut("parent").State = core.SessionStateError
	if got := publish(); got != nil {
		t.Fatalf("card of a failed session = %+v", got)
	}
	if got := next.Metadata.SessionAttention.GetShared("parent"); got == nil || *got != core.SessionAttentionFailed {
		t.Fatalf("attention = %v", got)
	}
	dismissal := next.Metadata.NotificationDismissals.GetShared("parent")
	if dismissal == nil {
		t.Fatal("a failed session has no dismissal")
	}
	if _, ok := (*dismissal).(core.NotificationDismissalFailure); !ok {
		t.Fatalf("dismissal = %#v, want a failure", *dismissal)
	}

	next.Records.GetMut("parent").State = core.SessionStateRunning
	if got := publish(); !attnCardEqual(got, card) {
		t.Fatalf("card after the failure = %+v, want %+v", got, card)
	}
	next.Records.GetMut("parent").NotificationsIgnored = true
	if got := publish(); got != nil {
		t.Fatalf("card of a muted session = %+v", got)
	}
	if got := next.Metadata.SessionAttention.GetShared("parent"); got == nil || *got != core.SessionAttentionImportant {
		t.Fatalf("muted attention = %v", got)
	}
	held := next.Metadata.NotificationDismissals.GetShared("parent")
	if held != nil || card.Dismissal != nil {
		t.Fatalf("muted dismissal = %v, want %v", held, card.Dismissal)
	}
	next.Records.GetMut("parent").NotificationsIgnored = false
	worker.HarnessTurn = nil
	attnSetOperational(&next, "parent", &worker)
	mixed := publish()
	if mixed == nil {
		t.Fatal("no mixed card")
	}
	if len(mixed.Entries) != 2 {
		t.Fatalf("mixed entries = %d", len(mixed.Entries))
	}
	if mixed.SinceMs != 20 {
		t.Fatalf("mixed since = %d", mixed.SinceMs)
	}

	worker.HarnessTurn = &core.HarnessTurn{StartedAtMs: 1}
	attnSetOperational(&next, "parent", &worker)
	next.Records.GetMut("parent").ViewedThroughEventOrdinal = 12
	workingQuestion := publish()
	if workingQuestion == nil {
		t.Fatal("no card while the question is latched")
	}
	if workingQuestion.Badge != core.NotificationKindImportant {
		t.Fatalf("working badge = %v", workingQuestion.Badge)
	}
	if len(workingQuestion.Entries) != 2 {
		t.Fatalf("working entries = %d", len(workingQuestion.Entries))
	}

	next.ActivityCutoffs = map[string]uint64{"parent": 10}

	worker.HarnessTurn = nil
	attnSetOperational(&next, "parent", &worker)
	card = publish()
	if card == nil {
		t.Fatal("no card after the work")
	}
	if card.Badge != core.NotificationKindImportant {
		t.Fatalf("badge = %v", card.Badge)
	}
	if !reflect.DeepEqual(card.Entries, expected[1:]) {
		t.Fatalf("entries = %+v, want %+v", card.Entries, expected[1:])
	}
	if card.SinceMs != 30 {
		t.Fatalf("read Important entries do not order the card: since = %d", card.SinceMs)
	}

	worker.NativeAgentCount = 0
	legacyProtocol := core.RelayNotificationStackProtocol - 1
	worker.RelayProtocolVersion = &legacyProtocol
	attnSetOperational(&next, "parent", &worker)
	legacy := publish()
	if legacy == nil {
		t.Fatal("no legacy card")
	}
	if !reflect.DeepEqual(legacy.Entries, card.Entries) {
		t.Fatalf("legacy entries = %+v, want %+v", legacy.Entries, card.Entries)
	}
	if legacy.SinceMs != 30 {
		t.Fatalf("legacy since = %d", legacy.SinceMs)
	}
	if legacy.Dismissal != nil {
		t.Fatalf("legacy dismissal = %#v, want none", legacy.Dismissal)
	}
}

// Hard-won: c0612bcb0b: startup flagged workers and their parents before the first contact attempt.
func TestStartupReachabilityFollowsTheFirstWorkerReport(t *testing.T) {
	var previous wiretypes.RuntimeProjection
	next := attnRuntime()
	parentLive := runtimeTestOperational("parent")
	attnSetOperational(&next, "parent", &parentLive)
	next.Subagents.Insert("child", attnSubagent("child", "parent"))
	activity := store.ActivityState{Rows: map[string]store.ActivityRow{}, Cutoffs: map[string]uint64{}}
	check := func(stage string, want core.SessionAttention) {
		t.Helper()
		attnUpdate(&previous, &next)
		if got := *next.Metadata.SessionAttention.Index("child"); got != want {
			t.Fatalf("%s: child attention = %s, want %s", stage, got, want)
		}
		parent := next.Verdicts.Index("parent")
		if parent.DescendantsDisconnected != (want == core.SessionAttentionUnreachable) || parent.SubtreeIdle {
			t.Fatalf("%s: parent disconnected = %t, subtree idle = %t", stage, parent.DescendantsDisconnected, parent.SubtreeIdle)
		}
		reconcileActivity(&activity, &next)
		if want == core.SessionAttentionUnknown && activity.HighWaterSeq != 0 {
			t.Fatalf("%s: connecting created Activity entries: %+v", stage, activity.Rows)
		}
		previous = next
	}

	next.Sessions.Remove("child")
	check("before seeding", core.SessionAttentionUnknown)
	next.Records.GetMut("child").State = core.SessionStateDisconnected
	check("adopted before handshake", core.SessionAttentionUnknown)
	next.Records.GetMut("child").State = core.SessionStateRunning
	stored := wiretypes.RuntimeMaterializedSession{Execution: core.MaterializedExecutionStateIdle{}}
	next.Sessions.Insert("child", materializedOnly("child", core.NewSharedSnapshot(stored)))
	check("stored activity only", core.SessionAttentionUnknown)
	next.Sessions.Insert("child", client.RuntimeSessionViewFromManaged("child", client.ManagedSessionView{}))
	check("awaiting relay", core.SessionAttentionUnknown)
	next.Sessions.GetMut("child").Error = &wiretypes.ViewError{Kind: wiretypes.ViewErrorKindUnreachable, Message: "offline"}
	check("first contact failed", core.SessionAttentionUnreachable)
	var owner activityOwner
	owner.publish(&activity)
	entries := owner.current.Load().feed.Entries
	if len(entries) != 1 || entries[0].SessionID != "child" || entries[0].FailureAttention != core.SessionAttentionUnreachable {
		t.Fatalf("expected only the failed attempt in Activity, got %+v", entries)
	}
}

func TestIncrementalPublicationsMatchFullProjectionThroughMixedChanges(t *testing.T) {
	var published wiretypes.RuntimeProjection
	next := attnRuntime()
	next.Records.Insert("unrelated", *next.Records.GetShared("parent"))
	next.Subagents.Insert("child", attnSubagent("child", "parent"))
	for step := range 144 {
		switch step % 12 {
		case 0:
			next.Records.GetMut("child").State = core.SessionStateError
		case 1:
			next.Records.GetMut("child").State = core.SessionStateRunning
		case 2:
			materialized := core.MaterializedSessionEmpty("child")
			fields := []core.ElicitationField{}
			if step%24 == 2 {
				fields = []core.ElicitationField{{
					ID:       "secret",
					Title:    "Secret",
					Required: true,
					Secret:   true,
					Kind:     core.ElicitationFieldKindText{},
				}}
			}
			materialized.PendingElicitations = append(materialized.PendingElicitations, core.ElicitationRequest{
				ID:      "question",
				Message: "Which?",
				Fields:  fields,
			})
			next.Transcripts.Insert("child", attnTail(&materialized, 10))
		case 3:
			next.Transcripts.Remove("child")
		case 4:
			config := *next.Metadata.Config.Get()
			config.Profiles = maps.Clone(config.Profiles)
			delete(config.Profiles, "codex")
			next.Metadata.Config = core.NewSharedSnapshot(config)
		case 5:
			next.Metadata.Config = core.NewSharedSnapshot(runtimeTestConfig())
		case 6:
			next.Sessions.GetMut("child").Connected = false
		case 7:
			next.Sessions.GetMut("child").Connected = true
		case 8:
			next.Records.Remove("unrelated")
		case 9:
			next.Records.Insert("unrelated", *next.Records.GetShared("parent"))
		case 10:
			next.Metadata.Reviews = append(next.Metadata.Reviews, attnReview("parent", core.TurnReviewPhaseVerdict{Verdict: core.ReviewVerdictClean{}}))
		default:
			next.Metadata.Reviews = nil
		}
		attnUpdate(&published, &next)
		full := attnProjectStates(&next, attnRecordIDs(&next))
		if got, want := attnValues(next.Metadata.NotificationDismissals), full.targets; !dismissalMapsEqual(got, want) {
			t.Fatalf("step %d: dismissals = %v, want %v", step, got, want)
		}
		if got, want := attnValues(next.Metadata.FormHolders), full.holders; !reflect.DeepEqual(got, want) {
			t.Fatalf("step %d: form holders = %v, want %v", step, got, want)
		}
		if got, want := attnValues(*next.Metadata.NotificationCards), full.cards; !reflect.DeepEqual(got, want) {
			t.Fatalf("step %d: cards = %+v, want %+v", step, got, want)
		}
		expected := attnProject(&next)
		if got := attnValues(next.Metadata.SessionAttention); !reflect.DeepEqual(got, expected) {
			t.Fatalf("step %d: attention = %v, want %v", step, got, expected)
		}
		if step%12 == 2 || step%12 == 3 {
			changed := map[string]struct{}{}
			for id := range published.Metadata.SessionAttention.Changes(next.Metadata.SessionAttention, func(a, b *core.SessionAttention) bool { return *a == *b }) {
				changed[id] = struct{}{}
			}
			want := attnIDs("child")
			if step%24 == 2 || step%24 == 3 {
				want = attnIDs("child", "parent")
			}
			if !reflect.DeepEqual(changed, want) {
				t.Fatalf("step %d: changed = %v, want %v", step, attnStringKeys(changed), attnStringKeys(want))
			}
			before, after := published.Metadata.SessionAttention.GetShared("unrelated"), next.Metadata.SessionAttention.GetShared("unrelated")
			if before == nil || after == nil || before != after {
				t.Fatalf("step %d: the unrelated row was copied: %p, %p", step, before, after)
			}
		}
		published = next
	}
}

// dismissalMapsEqual compares two dismissal maps entry by entry.
func dismissalMapsEqual(a, b map[string]core.NotificationDismissal) bool {
	if len(a) != len(b) {
		return false
	}
	for id, value := range a {
		other, ok := b[id]
		if !ok || !reflect.DeepEqual(value, other) {
			return false
		}
	}
	return true
}

// Hard-won: 92684ad3b: hidden output and interruptions lost their unread frontier.
// Hard-won: 8c2f98de2: unread output outside the transcript window lost its mark.
func TestUnreadTracksContentAndCursorOnlyChangesIncrementallyWithoutOverridingAttention(t *testing.T) {
	next := attnRuntime()
	relay := core.NewRelaySnapshot("parent")
	relay.Execution = core.RelayExecutionStateIdle
	relay.Goal = core.GoalState{Known: true, Execution: &core.GoalExecution{Status: "idle"}}
	idle := relay.OperationalState()
	attnSetOperational(&next, "parent", &idle)
	materialized := core.MaterializedSessionEmpty("parent")
	item := func(ordinal uint64) *core.TranscriptItem {
		return &core.TranscriptItem{
			StableID:                  "agent",
			Position:                  1,
			LatestContentEventOrdinal: &ordinal,
			Body: core.TranscriptBodyAgent{
				Chunks: []json.RawMessage{json.RawMessage(`{"content": {"type": "text", "text": "Ready"}}`)},
			},
		}
	}
	materialized.Transcript = append(materialized.Transcript, item(10))
	next.Transcripts.Insert("parent", attnTail(&materialized, 0))
	var previous wiretypes.RuntimeProjection
	attnUpdate(&previous, &next)
	requireAttention := func(want core.SessionAttention, why string) {
		t.Helper()
		got := next.Metadata.SessionAttention.GetShared("parent")
		if got == nil || *got != want {
			t.Fatalf("attention %s = %v, want %v", why, got, want)
		}
	}
	requireDismissal := func(want core.NotificationDismissal, why string) {
		t.Helper()
		got := next.Metadata.NotificationDismissals.GetShared("parent")
		if want == nil {
			if got != nil {
				t.Fatalf("dismissal %s = %#v, want none", why, *got)
			}
			return
		}
		if got == nil || !reflect.DeepEqual(*got, want) {
			t.Fatalf("dismissal %s = %v, want %#v", why, got, want)
		}
	}
	requireFrontier := func(want uint64, why string) {
		t.Helper()
		got := next.Metadata.UnreadFrontiers.GetShared("parent")
		if got == nil || *got != want {
			t.Fatalf("unread frontier %s = %v, want %d", why, got, want)
		}
	}
	requireAttention(core.SessionAttentionUnread, "after the first publication")
	requireDismissal(nil, "after the first publication")
	if !next.Transcripts.GetShared("parent").Items.IsEmpty() {
		t.Fatal("content watermark does not survive tail trimming")
	}

	// The actor itself trims history, before the feed applies its own tail limit.
	actor := materialized
	actor.Transcript = slices.Clone(materialized.Transcript)
	for position := uint64(2); position <= 1024; position++ {
		var body core.TranscriptBody = core.TranscriptBodySystem{Text: "Later activity"}
		if position%100 == 0 {
			body = core.TranscriptBodyUser{Content: []json.RawMessage{json.RawMessage(`{"type":"text", "text":"Later turn"}`)}}
		}
		actor.Transcript = append(actor.Transcript, &core.TranscriptItem{
			StableID: fmt.Sprintf("later:%d", position),
			Position: position,
			Body:     body,
		})
	}
	actorWindow := core.ProjectionWindowOf(&actor)
	actorWindow.Trim(&actor, store.ProjectionTailItems)
	for _, retained := range actor.Transcript {
		if retained.IsNonemptyAgentMessage() {
			t.Fatalf("the actor kept the agent message %s", retained.StableID)
		}
	}
	previous = next
	next.Transcripts.GetMut("parent").Publish(&actor, &actorWindow, 0)
	attnUpdate(&previous, &next)
	requireAttention(core.SessionAttentionUnread, "after the actor trimmed its history")
	requireDismissal(nil, "after the actor trimmed its history")
	previous = next
	next.Records.GetMut("parent").ViewedThroughEventOrdinal = 10
	attnUpdate(&previous, &next)
	requireAttention(core.SessionAttentionIdle, "after the output was viewed")
	requireDismissal(nil, "after the output was viewed")
	if before, after := previous.Metadata.SessionAttention.GetShared("child"), next.Metadata.SessionAttention.GetShared("child"); before == nil || before != after {
		t.Fatalf("the child row was copied: %p, %p", before, after)
	}
	previous = next
	materialized.Transcript[0] = item(11)
	attnPublish(next.Transcripts.GetMut("parent"), &materialized, 0)
	attnUpdate(&previous, &next)
	requireAttention(core.SessionAttentionUnread, "after later content")
	requireDismissal(nil, "after later content")
	previous = next
	working := relay.OperationalState()
	one := int64(1)
	working.Activity = core.ActivityState{Kind: core.ActivityStateTurn, StartedAtMs: &one}
	next.DecisionCards.Insert("dec_test", core.DecisionCard{DecisionID: "dec_test", SessionID: "parent", Headline: "Choose"})
	attnSetOperational(&next, "parent", &working)
	attnUpdate(&previous, &next)
	requireAttention(core.SessionAttentionNeedsInput, "while working")
	requireDismissal(nil, "while working")
	requireFrontier(11, "while working")
	previous = next
	next.Records.GetMut("parent").ViewedThroughEventOrdinal = 11
	attnUpdate(&previous, &next)
	requireAttention(core.SessionAttentionNeedsInput, "while working after the output was viewed")
	if next.Metadata.UnreadFrontiers.ContainsKey("parent") {
		t.Fatal("a viewed frontier is still published")
	}
	previous = next
	next.DecisionCards.Remove("dec_test")
	idle = relay.OperationalState()
	attnSetOperational(&next, "parent", &idle)
	attnUpdate(&previous, &next)
	requireAttention(core.SessionAttentionIdle, "acknowledged output does not return when work stops")
	previous = next
	idle = relay.OperationalState()
	attnSetOperational(&next, "parent", &idle)
	materialized.PendingElicitations = append(slices.Clone(materialized.PendingElicitations), attnRequest("form", "Choose"))
	attnPublish(next.Transcripts.GetMut("parent"), &materialized, 0)
	attnUpdate(&previous, &next)
	requireAttention(core.SessionAttentionNeedsInput, "with a pending form")
	requireDismissal(nil, "with a pending form")
	previous = next
	next.Sessions.GetMut("parent").Connected = false
	attnUpdate(&previous, &next)
	requireAttention(core.SessionAttentionUnreachable, "when disconnected with an open decision")
	requireDismissal(nil, "when disconnected")
	previous = next
	next.Records.GetMut("parent").State = core.SessionStateError
	attnUpdate(&previous, &next)
	requireAttention(core.SessionAttentionFailed, "after an error")
	requireDismissal(core.NotificationDismissalFailure{Value: *core.FailureIdentityOf(next.Records.GetShared("parent"))}, "after an error")
	previous = next
	next.Records.GetMut("parent").State = core.SessionStateRunning
	next.Sessions.GetMut("parent").Connected = true
	materialized.PendingElicitations = nil
	materialized.LastTurnOutcome = &core.MaterializedTurnOutcome{
		CommandID:         "interrupted",
		AcceptedOrdinal:   new(uint64(1)),
		TurnStartPosition: new(uint64(1)),
		CompletedOrdinal:  12,
		CompletedAtMs:     12,
		Outcome:           core.TurnOutcomeKindInterrupted{Message: "stopped"},
	}
	attnPublish(next.Transcripts.GetMut("parent"), &materialized, 0)
	attnUpdate(&previous, &next)
	requireAttention(core.SessionAttentionUnread, "after an interruption")
	requireFrontier(12, "after an interruption")
	requireDismissal(nil, "after an interruption")
	previous = next
	next.Records.GetMut("parent").ViewedThroughEventOrdinal = 12
	thirteen := uint64(13)
	materialized.Transcript = append(materialized.Transcript, &core.TranscriptItem{
		StableID:                  fmt.Sprintf("%s13", core.WorkInterruptedItemPrefix),
		Position:                  13,
		LatestContentEventOrdinal: nil,
		CreatedAtMs:               int64(thirteen),
		LastChangedAtMs:           int64(thirteen),
		Body:                      core.TranscriptBodySystem{Text: "Work interrupted"},
	})
	attnPublish(next.Transcripts.GetMut("parent"), &materialized, 0)
	attnUpdate(&previous, &next)
	requireAttention(core.SessionAttentionUnread, "after the interruption marker")
	requireFrontier(13, "after the interruption marker")
	requireDismissal(nil, "after the interruption marker")
}

// Hard-won: e569a20c5: unassessed harness questions disappeared and answered questions lingered.
// Hard-won: 92684ad3b: dismissed questions reappeared as unread without a turn read receipt.
func TestAttentionUsesTheUnansweredLatestOutcomeEvenWhenTheAnswerIsTrimmed(t *testing.T) {
	runtime := attnRuntime()
	relay := core.NewRelaySnapshot("parent")
	relay.Execution = core.RelayExecutionStateIdle
	relay.Goal = core.GoalState{Known: true, Execution: &core.GoalExecution{Status: "idle"}}
	materialized := core.MaterializedSessionEmpty("parent")
	materialized.LastTurnOutcome = &core.MaterializedTurnOutcome{
		CommandID:        "turn",
		CompletedOrdinal: 10,
		CompletedAtMs:    10,
		Outcome:          core.TurnOutcomeKindCompleted{StopReason: "AwaitingInput"},
	}
	publish := func() {
		operational := relay.OperationalState()
		protocol := core.RelayDismissQuestionProtocol
		operational.RelayProtocolVersion = &protocol
		attnSetOperational(&runtime, "parent", &operational)
		if tail := runtime.Transcripts.GetMut("parent"); tail != nil {
			attnPublish(tail, &materialized, 0)
		} else {
			runtime.Transcripts.Insert("parent", attnTail(&materialized, 0))
		}
	}
	requireProjected := func(want core.SessionAttention, why string) {
		t.Helper()
		if got := attnProject(&runtime)["parent"]; got != want {
			t.Fatalf("attention %s = %v, want %v", why, got, want)
		}
	}
	publish()
	requireProjected(core.SessionAttentionImportant, "for an unassessed question")
	assessment := core.TurnAssessmentPending("turn", 10, 10, core.CompletionEvidence{StopReason: "EndTurn"})
	assessment.Status = core.StatusAssessed
	awaitInput := core.AssessmentActionAwaitInput
	assessment.Action = &awaitInput
	attnEditOutcome(&materialized, func(outcome *core.MaterializedTurnOutcome) {
		outcome.Outcome = core.TurnOutcomeKindCompleted{StopReason: "EndTurn"}
	})
	setAssessment := func() {
		held := assessment
		relay.Assessment = &held
	}
	setAssessment()
	publish()
	requireProjected(core.SessionAttentionImportant, "for an assessed question")
	target := attnProjectStates(&runtime, attnIDs("parent")).targets["parent"]
	if target != nil {
		t.Fatalf("dismissal = %#v, want none", target)
	}
	materialized.Transcript = append(materialized.Transcript, &core.TranscriptItem{
		StableID:        "answer",
		Position:        11,
		CreatedAtMs:     11,
		LastChangedAtMs: 11,
		Body:            core.TranscriptBodyUser{Content: []json.RawMessage{}},
	})
	publish()
	if !runtime.Transcripts.GetShared("parent").Items.IsEmpty() {
		t.Fatal("the tail kept items")
	}
	requireProjected(core.SessionAttentionIdle, "after the answer")
	materialized.Transcript = nil
	assessment.CompletedOrdinal = 9
	setAssessment()
	publish()
	requireProjected(core.SessionAttentionIdle, "for an older assessment")
	important := core.AssessmentAttentionImportant
	assessment.Attention = &important
	setAssessment()
	publish()
	requireProjected(core.SessionAttentionIdle, "for an older important assessment")
	assessment.CompletedOrdinal = 10
	finished := core.AssessmentActionFinished
	assessment.Action = &finished
	setAssessment()
	publish()
	requireProjected(core.SessionAttentionImportant, "for a finished important assessment")
	if got := attnProjectStates(&runtime, attnIDs("parent")).targets["parent"]; got != nil {
		t.Fatalf("dismissal = %#v", got)
	}
	attnEditOutcome(&materialized, func(outcome *core.MaterializedTurnOutcome) {
		outcome.TurnStartPosition = new(uint64(5))
	})
	eight := uint64(8)
	materialized.Transcript = append(materialized.Transcript, &core.TranscriptItem{
		StableID:                  "agent:retained-reply",
		Position:                  8,
		LatestContentEventOrdinal: &eight,
		CreatedAtMs:               8,
		LastChangedAtMs:           8,
		Body: core.TranscriptBodyAgent{
			Chunks: []json.RawMessage{json.RawMessage(`{"content":{"type":"text","text":"Important result"},"messageId":"retained-reply"}`)},
		},
	})
	publish()
	attnPublish(runtime.Transcripts.GetMut("parent"), &materialized, 10)
	projection := attnProjectStates(&runtime, attnIDs("parent"))
	if got := projection.cards["parent"].Entries[0].Message; !reflect.DeepEqual(got, core.EntryMessageFound{Value: "agent:retained-reply"}) {
		t.Fatalf("message = %#v", got)
	}
	materialized.Transcript = nil
	publish()
	runtime.Records.GetMut("parent").ViewedThroughEventOrdinal = 9
	requireProjected(core.SessionAttentionImportant, "viewed through 9")
	runtime.Records.GetMut("parent").ViewedThroughEventOrdinal = 10
	requireProjected(core.SessionAttentionImportant, "conversation viewed through 10")
	assessment = *relay.Assessment
	assessment.Action = &awaitInput
	setAssessment()
	publish()
	requireProjected(core.SessionAttentionImportant, "for a question again")
	nine := uint64(9)
	materialized.Transcript = append(materialized.Transcript, &core.TranscriptItem{
		StableID:                  "question-text",
		Position:                  2,
		LatestContentEventOrdinal: &nine,
		CreatedAtMs:               9,
		LastChangedAtMs:           9,
		Body: core.TranscriptBodyAgent{
			Chunks: []json.RawMessage{json.RawMessage(`{"content": {"type": "text", "text": "Which branch?"}}`)},
		},
	})
	runtime.Records.GetMut("parent").ViewedThroughEventOrdinal = 0
	publish()
	var previous wiretypes.RuntimeProjection
	attnUpdate(&previous, &runtime)
	if got := runtime.Metadata.UnreadFrontiers.GetShared("parent"); got == nil || *got != 9 {
		t.Fatalf("unread frontier = %v, want 9", got)
	}
	previous = runtime
	runtime.ActivityCutoffs = map[string]uint64{"parent": 10}

	attnUpdate(&previous, &runtime)
	if got := runtime.Metadata.SessionAttention.GetShared("parent"); got == nil || *got != core.SessionAttentionUnread {
		t.Fatalf("Activity read should reveal unread conversation, got %v", got)
	}
	previous = runtime
	runtime.Records.GetMut("parent").ViewedThroughEventOrdinal = 10
	publish()
	attnUpdate(&previous, &runtime)
	if got := runtime.Metadata.SessionAttention.GetShared("parent"); got == nil || *got != core.SessionAttentionIdle {
		t.Fatalf("attention after the dismissal = %v", got)
	}
	if runtime.Metadata.UnreadFrontiers.ContainsKey("parent") {
		t.Fatal("a dismissed question left an unread frontier")
	}
	if runtime.Metadata.NotificationDismissals.ContainsKey("parent") {
		t.Fatal("a dismissed question left a dismissal")
	}
	previous = runtime
	later := *materialized.Transcript[0]
	eleven := uint64(11)
	later.LatestContentEventOrdinal = &eleven
	materialized.Transcript[0] = &later
	publish()
	attnUpdate(&previous, &runtime)
	if got := runtime.Metadata.SessionAttention.GetShared("parent"); got == nil || *got != core.SessionAttentionUnread {
		t.Fatalf("attention after later output = %v", got)
	}
	if got := runtime.Metadata.UnreadFrontiers.GetShared("parent"); got == nil || *got != 11 {
		t.Fatalf("unread frontier after later output = %v, want 11", got)
	}
}

// Hard-won: 912798901: configuration repair errors lost their failure state.
func TestAttentionFailureIsDistinctFromConnectionLossAndReviewsOverrideQuestions(t *testing.T) {
	runtime := attnRuntime()
	{
		record := runtime.Records.GetMut("parent")
		record.State = core.SessionStateStopped
		lastError := "resume failed: operation cancelled"
		record.LastError = &lastError
	}
	requireProjected := func(want core.SessionAttention, why string) {
		t.Helper()
		if got := attnProject(&runtime)["parent"]; got != want {
			t.Fatalf("attention %s = %v, want %v", why, got, want)
		}
	}
	requireProjected(core.SessionAttentionFailed, "for a recorded failure")
	target := dismissal(&runtime, "parent", core.SessionAttentionFailed)
	failure, ok := target.(core.NotificationDismissalFailure)
	if !ok {
		t.Fatalf("expected recorded failure, got %#v", target)
	}
	dismissedFailure := failure.Value
	runtime.Records.GetMut("parent").DismissedFailure = &dismissedFailure
	for _, state := range []core.SessionState{
		core.SessionStateError,
		core.SessionStateLost,
		core.SessionStateDestroyedWithDataLoss,
		core.SessionStateStopped,
	} {
		record := runtime.Records.GetMut("parent")
		record.State = state
		record.DismissedFailure = core.FailureIdentityOf(record)
		requireProjected(core.SessionAttentionInactive, "for a dismissed "+string(state))
	}
	// Hard-won: ca27a43c8: an archived session's undismissed failure resurfaced as a notification.
	{
		record := runtime.Records.GetMut("parent")
		record.DismissedFailure = nil
		record.Archived = true
		requireProjected(core.SessionAttentionInactive, "for an archived session")
		runtime.Records.GetMut("parent").Archived = false
		requireProjected(core.SessionAttentionFailed, "for an unarchived session")
		record = runtime.Records.GetMut("parent")
		record.DismissedFailure = core.FailureIdentityOf(record)
	}

	requireProjected(core.SessionAttentionInactive, "after the failure was dismissed")
	// Hard-won: 0db309adc: dismissing a lifecycle failure hid later questions.
	runtime.Records.GetMut("parent").State = core.SessionStateRunning
	record := runtime.Records.GetMut("parent")
	record.DismissedFailure = core.FailureIdentityOf(record)
	agent := core.NativeAgent{
		OwnerSessionID: "parent",
		SessionID:      "native",
		Name:           "Inspect",
		Task:           "Inspect files",
		State:          core.NativeAgentStateRunning,
	}
	id := agent.ViewID()
	runtime.NativeAgents.Insert(id, core.NativeAgentSummary{
		GenerationOrdinal: 1,
		Agent:             agent,
		PendingInput:      true,
	})
	requireProjected(core.SessionAttentionNeedsInput, "for a native question")
	runtime.NativeAgents.Clear()
	anotherFailure := "another resume failure"
	runtime.Records.GetMut("parent").LastError = &anotherFailure
	requireProjected(core.SessionAttentionFailed, "for another failure")
	runtime.Records.GetMut("parent").DismissedFailure = nil
	runtime.Records.GetMut("parent").LastError = nil
	runtime.Records.GetMut("parent").State = core.SessionStateRunning
	normal := attnProject(&runtime)["parent"]
	config := *runtime.Metadata.Config.Get()
	config.Profiles = maps.Clone(config.Profiles)
	profile := config.Profiles["codex"]
	delete(config.Profiles, "codex")
	published := config
	published.Profiles = maps.Clone(config.Profiles)
	runtime.Metadata.Config = core.NewSharedSnapshot(published)
	requireProjected(core.SessionAttentionFailed, "without its profile")
	if got := dismissal(&runtime, "parent", core.SessionAttentionFailed); got != nil {
		t.Fatalf("a configuration failure has the dismissal %#v", got)
	}
	config.Profiles["codex"] = profile
	runtime.Metadata.Config = core.NewSharedSnapshot(config)
	requireProjected(normal, "after the profile came back")
	view := runtime.Sessions.GetMut("parent")
	view.Connected = false
	view.Error = &wiretypes.ViewError{Kind: wiretypes.ViewErrorKindUnreachable, Message: "offline"}
	requireProjected(core.SessionAttentionUnreachable, "for an unreachable worker")
	runtime.Records.GetMut("parent").State = core.SessionStateError
	requireProjected(core.SessionAttentionFailed, "for an errored unreachable worker")
	runtime.Records.GetMut("parent").State = core.SessionStateRunning
	runtime.Sessions.GetMut("parent").Connected = true
	runtime.Sessions.GetMut("parent").Error = nil
	runtime.Metadata.Reviews = append(runtime.Metadata.Reviews, attnReview("parent", core.TurnReviewPhaseVerdict{Verdict: core.ReviewVerdictClean{}}))
	requireProjected(core.SessionAttentionWorking, "with a clean review and unknown worker idle")
	runtime.Metadata.Reviews[0].Phase = core.TurnReviewPhaseCapturingDelta{}
	requireProjected(core.SessionAttentionWorking, "with a running review")
	runtime.Metadata.Reviews[0].Phase = core.TurnReviewPhaseVerdict{Verdict: core.ReviewVerdictFailed{Reason: "new review failed"}}
	record = runtime.Records.GetMut("parent")
	oldError := "old lifecycle error"
	record.LastError = &oldError
	record.DismissedFailure = core.FailureIdentityOf(record)
	requireProjected(core.SessionAttentionFailed, "with a failed review")
	if got := dismissal(&runtime, "parent", core.SessionAttentionFailed); got != nil {
		t.Fatalf("a failed review has the dismissal %#v", got)
	}
}

func TestAttentionDescendantQuestionPropagatesClearsAndTerminatesOnCycles(t *testing.T) {
	runtime := attnRuntime()
	runtime.Records.Insert("grandparent", runtimeTestSession("grandparent", "workspace", core.SessionStateRunning))
	runtime.Sessions.Insert("grandparent", client.RuntimeSessionViewFromManaged("grandparent", client.ManagedSessionView{Connected: true}))
	for _, link := range [][2]string{{"child", "parent"}, {"parent", "grandparent"}, {"grandparent", "child"}} {
		runtime.Subagents.Insert(link[0], attnSubagent(link[0], link[1]))
	}
	materialized := core.MaterializedSessionEmpty("child")
	materialized.PendingElicitations = append(materialized.PendingElicitations, attnRequest("question", "Which?"))
	window := core.ProjectionWindowOf(&materialized)
	runtime.Transcripts.Insert("child", wiretypes.SessionTailOf(&materialized, &window, 10))
	if got := attnProject(&runtime)["child"]; got != core.SessionAttentionNeedsInput {
		t.Fatalf("child attention = %v", got)
	}
	if got := attnProject(&runtime)["parent"]; got == core.SessionAttentionNeedsInput {
		t.Fatalf("parent attention = %v", got)
	}
	if got := attnProject(&runtime)["grandparent"]; got == core.SessionAttentionNeedsInput {
		t.Fatalf("grandparent attention = %v", got)
	}
	if holders := attnProjectStates(&runtime, attnRecordIDs(&runtime)).holders; len(holders) != 0 {
		t.Fatalf("holders = %v", holders)
	}
	// A plan approval belongs to the person and identifies the actual holder.
	attnEditElicitation(&materialized, 0, func(request *core.ElicitationRequest) {
		request.ID = core.PlanReviewIDPrefix + "approval"
	})
	runtime.Transcripts.Insert("child", wiretypes.SessionTailOf(&materialized, &window, 11))
	if got := attnProject(&runtime)["parent"]; got != core.SessionAttentionNeedsInput {
		t.Fatalf("parent attention for a plan approval = %v", got)
	}
	if got, ok := attnProjectStates(&runtime, attnRecordIDs(&runtime)).holders["parent"]; !ok || got != "child" {
		t.Fatalf("parent holder = %q, %v", got, ok)
	}
	// Reproject after each toggle, as the live daemon does. The waiting
	// route remains available on every ancestor as the card moves.
	runtime.Subagents.Remove("grandparent")
	var published wiretypes.RuntimeProjection
	for _, step := range []struct {
		child, parent, grandparent bool
		owner                      string
	}{
		{true, false, false, "parent"},
		{true, true, false, "grandparent"},
		{true, true, true, ""},
		{false, false, false, "child"},
		{true, false, false, "parent"},
	} {
		for id, ignored := range map[string]bool{"child": step.child, "parent": step.parent, "grandparent": step.grandparent} {
			runtime.Records.GetMut(id).NotificationsIgnored = ignored
		}
		attnUpdate(&published, &runtime)
		cards := runtime.Metadata.NotificationCards
		wantOwners := []string{}
		if step.owner != "" {
			wantOwners = []string{step.owner}
		}
		if got := attnSortedKeys(*cards); !slices.Equal(got, wantOwners) {
			t.Fatalf("card owners = %v, want %v (muted %+v)", got, wantOwners, step)
		}
		if step.owner != "" {
			card := cards.GetShared(step.owner)
			if card.Holder == nil || *card.Holder != "child" {
				t.Fatalf("card holder = %v", card.Holder)
			}
			if card.Form == nil {
				t.Fatal("the card has no form")
			}
		}
		for _, id := range []string{"child", "parent", "grandparent"} {
			if got := runtime.Metadata.SessionAttention.GetShared(id); got == nil || *got != core.SessionAttentionNeedsInput {
				t.Fatalf("attention of %s = %v (muted %+v)", id, got, step)
			}
			if got := runtime.Metadata.FormHolders.GetShared(id); got == nil || *got != "child" {
				t.Fatalf("form holder of %s = %v (muted %+v)", id, got, step)
			}
			if runtime.Metadata.NotificationDismissals.ContainsKey(id) {
				t.Fatalf("%s has a dismissal (muted %+v)", id, step)
			}
		}
		published = runtime
	}
	inactiveParent := runtime
	inactiveParent.Records.GetMut("parent").State = core.SessionStateStopped
	attnUpdate(&runtime, &inactiveParent)
	cards := inactiveParent.Metadata.NotificationCards
	if got := attnSortedKeys(*cards); !slices.Equal(got, []string{"grandparent"}) {
		t.Fatalf("cards with a stopped parent = %v", got)
	}
	if holder := cards.GetShared("grandparent").Holder; holder == nil || *holder != "child" {
		t.Fatalf("grandparent card holder = %v", holder)
	}

	worker := runtimeTestOperational("grandparent")
	protocol := core.RelayNotificationStackProtocol
	worker.RelayProtocolVersion = &protocol
	worker.NotificationStack = core.NotificationStack{
		Revision: 1,
		Entries: []core.NotificationStackEntry{{
			CompletedAtMs:    20,
			CompletedOrdinal: 4,
			Kind:             core.NotificationKindImportant,
			Message:          core.EntryMessageNone{},
		}},
	}
	attnSetOperational(&runtime, "grandparent", &worker)
	projection := attnProjectStates(&runtime, attnRecordIDs(&runtime))
	if projection.states["grandparent"] != core.SessionAttentionNeedsInput {
		t.Fatalf("grandparent state = %v", projection.states["grandparent"])
	}
	if projection.cards["grandparent"].Badge != core.NotificationKindImportant {
		t.Fatalf("grandparent badge = %v", projection.cards["grandparent"].Badge)
	}
	if projection.cards["grandparent"].Form != nil {
		t.Fatal("the grandparent card has a form")
	}
	if projection.cards["parent"].Form == nil {
		t.Fatal("the parent card has no form")
	}
	attnSetOperational(&runtime, "grandparent", nil)

	// The parent's self entry takes precedence, while the grandparent
	// still names the child that actually holds the descendant form.
	own := core.MaterializedSessionEmpty("parent")
	own.PendingElicitations = append(own.PendingElicitations, materialized.PendingElicitations[0])
	ownWindow := core.ProjectionWindowOf(&own)
	runtime.Transcripts.Insert("parent", wiretypes.SessionTailOf(&own, &ownWindow, 11))
	holders := attnProjectStates(&runtime, attnRecordIDs(&runtime)).holders
	if holders["parent"] != "parent" {
		t.Fatalf("parent holder = %q", holders["parent"])
	}
	if holders["grandparent"] != "child" {
		t.Fatalf("grandparent holder = %q", holders["grandparent"])
	}
	// A sub-agent's ordinary question is its parent agent's to answer, so
	// the descendant's approval stays reachable from this row.
	attnEditElicitation(&own, 0, func(request *core.ElicitationRequest) {
		*request = attnRequest("question", "Which?")
	})
	ownWindow = core.ProjectionWindowOf(&own)
	runtime.Transcripts.Insert("parent", wiretypes.SessionTailOf(&own, &ownWindow, 11))
	holders = attnProjectStates(&runtime, attnRecordIDs(&runtime)).holders
	if holders["parent"] != "child" {
		t.Fatalf("parent holder for an ordinary question = %q", holders["parent"])
	}
	// The same ordinary form is answered here when this is a top-level session.
	relation, removed := runtime.Subagents.Remove("parent")
	if !removed {
		t.Fatal("parent has no sub-agent relation")
	}
	holders = attnProjectStates(&runtime, attnRecordIDs(&runtime)).holders
	if holders["parent"] != "parent" {
		t.Fatalf("top-level parent holder = %q", holders["parent"])
	}
	runtime.Subagents.Insert("parent", relation)
	runtime.Transcripts.Remove("parent")
	previous := runtime
	attnEditElicitation(&materialized, 0, func(request *core.ElicitationRequest) {
		request.ID = "tool-approval"
		request.ToolPermission = &core.ToolPermissionForm{Skip: true}
	})
	runtime.Transcripts.Insert("child", wiretypes.SessionTailOf(&materialized, &window, 12))
	attnUpdate(&previous, &runtime)
	for _, id := range []string{"parent", "grandparent", "child"} {
		if got := runtime.Metadata.FormHolders.GetShared(id); got == nil || *got != "child" {
			t.Fatalf("form holder of %s = %v", id, got)
		}
	}
	if runtime.Metadata.NotificationDismissals.ContainsKey("parent") {
		t.Fatal("parent has a dismissal")
	}
	// The review projection names the child that owns the form too.
	approval := materialized.PendingElicitations[0]
	runtime.Transcripts.Remove("child")
	child := "child"
	review := attnReview("parent", core.TurnReviewPhaseRunning{Roles: []core.RoleStatus{}})
	review.ChildSessionID = &child
	review.Questions = []wiretypes.ReviewerQuestion{{Role: "child", Request: approval}}
	runtime.Metadata.Reviews = append(runtime.Metadata.Reviews, review)
	if got := attnProjectStates(&runtime, attnRecordIDs(&runtime)).holders["parent"]; got != "child" {
		t.Fatalf("parent holder for a review question = %q", got)
	}
	if got := attnProjectStates(&runtime, attnRecordIDs(&runtime)).holders["child"]; got != "child" {
		t.Fatalf("child holder for a review question = %q", got)
	}
	// An ordinary reviewer question is the reviewed session's agent's.
	questions := slices.Clone(runtime.Metadata.Reviews[0].Questions)
	questions[0].Request.ToolPermission = nil
	runtime.Metadata.Reviews[0].Questions = questions
	holders = attnProjectStates(&runtime, attnRecordIDs(&runtime)).holders
	if _, ok := holders["parent"]; ok {
		t.Fatal("an ordinary reviewer question names the parent as holder")
	}
	if _, ok := holders["grandparent"]; ok {
		t.Fatal("an ordinary reviewer question names the grandparent as holder")
	}
	runtime.Metadata.Reviews = nil
	runtime.Transcripts.Insert("child", wiretypes.SessionTailOf(&materialized, &window, 12))
	failedReview := attnReview("parent", core.TurnReviewPhaseVerdict{Verdict: core.ReviewVerdictFailed{Reason: "review failed"}})
	runtime.Metadata.Reviews = append(runtime.Metadata.Reviews, failedReview)
	requireProjected := func(want core.SessionAttention, why string) {
		t.Helper()
		if got := attnProject(&runtime)["parent"]; got != want {
			t.Fatalf("attention %s = %v, want %v", why, got, want)
		}
	}
	requireProjected(core.SessionAttentionFailed, "for a failed review")
	runtime.Metadata.Reviews[0].Phase = core.TurnReviewPhaseVerdict{Verdict: core.ReviewVerdictFindings{Synthesis: "findings"}}
	requireProjected(core.SessionAttentionNeedsInput, "for review findings with a child question")
	materialized.PendingElicitations = nil
	runtime.Transcripts.Insert("child", wiretypes.SessionTailOf(&materialized, &window, 12))
	requireProjected(core.SessionAttentionWorking, "for review findings")
	runtime.Metadata.Reviews = nil
	runtime.Transcripts.Insert("child", wiretypes.SessionTailOf(&materialized, &window, 10))
	requireProjected(core.SessionAttentionUnknown, "without any input")
}

func TestVisibleDecisionCardLiftsAttentionWithoutNotification(t *testing.T) {
	runtime := attnRuntime()
	relay := core.NewRelaySnapshot("parent")
	relay.Execution = core.RelayExecutionStateIdle
	relay.Goal = core.GoalState{Known: true, Execution: &core.GoalExecution{Status: "idle"}}
	live := relay.OperationalState()
	attnSetOperational(&runtime, "parent", &live)
	var previous wiretypes.RuntimeProjection
	publish := func() {
		t.Helper()
		attnUpdate(&previous, &runtime)
		stampNeedsPerson(&runtime, &previous)
	}
	expect := func(want core.SessionAttention, needs bool) {
		t.Helper()
		got := runtime.Metadata.SessionAttention.GetShared("parent")
		if got == nil || *got != want {
			t.Fatalf("attention = %v, want %v", got, want)
		}
		if verdict := runtime.Verdicts.GetShared("parent"); verdict == nil || verdict.NeedsPerson != needs {
			t.Fatalf("verdict = %+v", verdict)
		}
		if runtime.Metadata.NotificationCards != nil && runtime.Metadata.NotificationCards.ContainsKey("parent") {
			t.Fatal("decision created a notification card")
		}
		entries, _ := store.CardEntries(&runtime)
		expected := 0
		if runtime.DecisionCards.ContainsKey("decision") {
			expected = 1
		}
		if len(entries) != expected {
			t.Fatalf("unexpected push entries: %+v", entries)
		}
	}
	publish()
	expect(core.SessionAttentionIdle, false)
	previous = runtime
	runtime.DecisionCards.Insert("decision", core.DecisionCard{DecisionID: "decision", SessionID: "parent"})
	publish()
	expect(core.SessionAttentionNeedsInput, true)
	previous = runtime
	runtime.DecisionCards.Remove("decision")
	publish()
	expect(core.SessionAttentionIdle, false)
	previous = runtime
	runtime.Records.GetMut("parent").NotificationsIgnored = true
	runtime.DecisionCards.Insert("decision", core.DecisionCard{DecisionID: "decision", SessionID: "parent"})
	publish()
	expect(core.SessionAttentionNeedsInput, true)
	previous = runtime
	runtime.DecisionCards.GetMut("decision").Kind = core.DecisionCardKindReviewCheckin
	live.Activity = core.ActivityState{Kind: core.ActivityStateTurn}
	live.HarnessTurn = &core.HarnessTurn{StartedAtMs: 1}
	attnSetOperational(&runtime, "parent", &live)
	publish()
	expect(core.SessionAttentionNeedsInput, true)
	if verdict := runtime.Verdicts.GetShared("parent"); !verdict.Working {
		t.Fatalf("working verdict = %+v", verdict)
	}

	// An unread reply never offers dismissal, even alongside a decision.
	previous = runtime
	runtime.Records.GetMut("parent").NotificationsIgnored = false
	runtime.DecisionCards.Remove("decision")
	live.Activity = core.ActivityState{Kind: core.ActivityStateIdle}
	live.HarnessTurn = nil
	attnSetOperational(&runtime, "parent", &live)
	unreadOrd := uint64(12)
	unreadMat := core.MaterializedSessionEmpty("parent")
	unreadMat.AppliedEventOrdinal = unreadOrd
	unreadMat.Transcript = []*core.TranscriptItem{{
		StableID:                  "agent",
		Position:                  1,
		LatestContentEventOrdinal: &unreadOrd,
		Body: core.TranscriptBodyAgent{
			Chunks: []json.RawMessage{json.RawMessage(`{"content": {"type": "text", "text": "Finished draft"}}`)},
		},
	}}
	runtime.Transcripts.Insert("parent", attnTail(&unreadMat, 0))
	publish()
	if got := runtime.Metadata.NotificationDismissals.GetShared("parent"); got != nil {
		t.Fatal("conversation unread offered a dismissal")
	}
	previous = runtime
	runtime.DecisionCards.Insert("decision", core.DecisionCard{DecisionID: "decision", SessionID: "parent"})
	publish()
	expect(core.SessionAttentionNeedsInput, true)
	if got := runtime.Metadata.NotificationDismissals.GetShared("parent"); got != nil {
		t.Fatalf("decision card left stale legacy dismissal target %+v", *got)
	}

	// Checkpointing or a live move keeps an open visible Decision Card lit as
	// NeedsInput so the dashboard does not drop `?` while the card remains in
	// Decisions.
	previous = runtime
	runtime.Records.GetMut("parent").State = core.SessionStateCheckpointing
	publish()
	expect(core.SessionAttentionNeedsInput, true)

	previous = runtime
	runtime.Records.GetMut("parent").State = core.SessionStateRunning
	liveMove := retainedStartupTestMove(runtime.Records.GetShared("parent"))
	runtime.Moves.Insert("parent", liveMove)
	publish()
	expect(core.SessionAttentionNeedsInput, true)

	// Suspending a session with a visible open Decision Card preserves NeedsInput
	// attention so Desktop/Web dashboards still highlight the pending decision.
	previous = runtime
	runtime.Moves.Remove("parent")
	runtime.Records.GetMut("parent").State = core.SessionStateStopped
	publish()
	expect(core.SessionAttentionNeedsInput, true)
}

func TestRetainedOlderWorkerQuestionSurvivesUnknownDashboardIdle(t *testing.T) {
	runtime := attnRuntime()
	cfg := *runtime.Metadata.Config.Get()
	cfg.Profiles = maps.Clone(cfg.Profiles)
	cfg.Profiles["kimi"] = core.HarnessProfile{Kind: core.HarnessKindKimi}
	runtime.Metadata.Config = core.NewSharedSnapshot(cfg)
	runtime.Records.GetMut("parent").HarnessKind = core.HarnessKindKimi
	runtime.Records.GetMut("parent").LastProfile = "kimi"
	relay := core.NewRelaySnapshot("parent")
	relay.Execution = core.RelayExecutionStateIdle
	protocol := uint32(core.RelayOpenRequestProtocol)
	question := core.InferredQuestion{TurnID: "turn-1", CompletedOrdinal: 7}
	live := relay.OperationalState()
	live.RelayProtocolVersion = &protocol
	unknown := false
	live.BackgroundWorkKnown = &unknown
	live.OpenRequest = &core.OpenRequest{Question: question}
	attnSetOperational(&runtime, "parent", &live)
	mat := core.MaterializedSessionEmpty("parent")
	mat.AppliedEventOrdinal = 7
	runtime.Transcripts.Insert("parent", attnTail(&mat, 0))
	var previous wiretypes.RuntimeProjection
	attnUpdate(&previous, &runtime)
	if verdict := runtime.Verdicts.GetShared("parent"); verdict == nil || verdict.OwnIdle {
		t.Fatalf("precondition: expected DashboardIdleUnknown (Idle=false), got %+v", verdict)
	}
	if got := *runtime.Metadata.SessionAttention.GetShared("parent"); got != core.SessionAttentionImportant {
		t.Fatalf("retained older Kimi worker attention = %v, want important", got)
	}
	if runtime.Metadata.NotificationCards == nil || !runtime.Metadata.NotificationCards.ContainsKey("parent") {
		t.Fatal("retained older Kimi worker lost its published question card")
	}
}

func TestRetainedOlderWorkerImportantSurvivesUnknownDashboardIdle(t *testing.T) {
	runtime := attnRuntime()
	cfg := *runtime.Metadata.Config.Get()
	cfg.Profiles = maps.Clone(cfg.Profiles)
	cfg.Profiles["kimi"] = core.HarnessProfile{Kind: core.HarnessKindKimi}
	runtime.Metadata.Config = core.NewSharedSnapshot(cfg)
	runtime.Records.GetMut("parent").HarnessKind = core.HarnessKindKimi
	runtime.Records.GetMut("parent").LastProfile = "kimi"
	relay := core.NewRelaySnapshot("parent")
	relay.Execution = core.RelayExecutionStateIdle
	protocol := uint32(core.RelayOpenRequestProtocol)
	live := relay.OperationalState()
	live.RelayProtocolVersion = &protocol
	unknown := false
	live.BackgroundWorkKnown = &unknown
	important := core.AssessmentAttentionImportant
	finished := core.AssessmentActionFinished
	assessment := core.TurnAssessmentPending("turn-1", 7, 100, core.CompletionEvidence{StopReason: "end_turn"})
	assessment.Status = core.StatusAssessed
	assessment.Attention = &important
	assessment.Action = &finished
	live.Assessment = &assessment
	attnSetOperational(&runtime, "parent", &live)
	mat := core.MaterializedSessionEmpty("parent")
	mat.AppliedEventOrdinal = 7
	mat.LastTurnOutcome = &core.MaterializedTurnOutcome{
		CommandID:        "turn-1",
		CompletedOrdinal: 7,
		CompletedAtMs:    100,
		Outcome:          core.TurnOutcomeKindCompleted{StopReason: "end_turn"},
	}
	runtime.Transcripts.Insert("parent", attnTail(&mat, 0))
	var previous wiretypes.RuntimeProjection
	attnUpdate(&previous, &runtime)
	if verdict := runtime.Verdicts.GetShared("parent"); verdict == nil || verdict.OwnIdle {
		t.Fatalf("precondition: expected DashboardIdleUnknown (Idle=false), got %+v", verdict)
	}
	if got := *runtime.Metadata.SessionAttention.GetShared("parent"); got != core.SessionAttentionImportant {
		t.Fatalf("retained older Kimi worker attention = %v, want important", got)
	}
	card := runtime.Metadata.NotificationCards.GetShared("parent")
	if card == nil || card.Badge != core.NotificationKindImportant {
		t.Fatalf("retained older Kimi worker lost its important card: %+v", card)
	}
	if card.Dismissal != nil {
		t.Fatalf("card dismissal = %#v, want none", card.Dismissal)
	}
}

func TestAttentionSuppressesDiscardedCompletions(t *testing.T) {
	p := attnRuntime()
	p.Records.GetMut("parent").DecisionsDiscardedThroughOrdinal = 10
	p.ActivityCutoffs = map[string]uint64{"parent": 8}
	live := runtimeTestOperational("parent")
	protocol := core.RelayNotificationStackProtocol
	live.RelayProtocolVersion = &protocol
	late := core.NotificationStackEntry{CompletedOrdinal: 10, PublishedOrdinal: 20, MessageRevision: 20, Kind: core.NotificationKindImportant, Message: core.EntryMessageNone{}, Relevance: &core.TurnRelevance{Answer: true}}
	namedRevision := core.NotificationStackEntry{CompletedOrdinal: 5, PublishedOrdinal: 8, MessageRevision: 20, Kind: core.NotificationKindImportant, Message: core.EntryMessageFound{Value: "agent:m5"}, Relevance: &core.TurnRelevance{Answer: false, Importance: 4}}
	closingPub := core.NotificationStackEntry{CompletedOrdinal: 9, PublishedOrdinal: 9, MessageRevision: 9, Kind: core.NotificationKindImportant, Message: core.EntryMessageFound{Value: "agent:m9"}, Relevance: &core.TurnRelevance{Answer: true}}
	fresh := core.NotificationStackEntry{CompletedOrdinal: 11, PublishedOrdinal: 21, MessageRevision: 21, Kind: core.NotificationKindImportant, Message: core.EntryMessageNone{}, Relevance: &core.TurnRelevance{Answer: true}}

	// Late publication, post-resume revision of an already-published named message,
	// and closing-window pre-cut publications must all stay quiet while remaining in muted.
	live.NotificationStack = core.NotificationStack{Revision: 20, Entries: []core.NotificationStackEntry{namedRevision, closingPub, late}}
	attnSetOperational(&p, "parent", &live)
	projected := attnProjectStates(&p, attnIDs("parent"))
	if _, ok := projected.cards["parent"]; ok {
		t.Fatalf("discarded completions appeared: %+v", projected.cards)
	}
	if projected.states["parent"] == core.SessionAttentionImportant {
		t.Fatalf("discarded completions raised important: %+v", projected.states)
	}
	if got := projected.muted["parent"].Entries; len(got) != 3 {
		t.Fatalf("missing activity-only entries: %+v", got)
	}

	// Advancing the discard watermark on a second suspend must keep earlier quiet items suppressed.
	p.Records.GetMut("parent").DecisionsDiscardedThroughOrdinal = 25
	projected = attnProjectStates(&p, attnIDs("parent"))
	if _, ok := projected.cards["parent"]; ok {
		t.Fatalf("second suspend resurfaced discarded completions: %+v", projected.cards)
	}
	if projected.states["parent"] == core.SessionAttentionImportant {
		t.Fatalf("second suspend raised important: %+v", projected.states)
	}

	// Reset watermark to 10 and add a genuinely new post-resume entry: only fresh surfaces.
	p.Records.GetMut("parent").DecisionsDiscardedThroughOrdinal = 10
	live.NotificationStack = core.NotificationStack{Revision: 21, Entries: []core.NotificationStackEntry{namedRevision, late, fresh}}
	attnSetOperational(&p, "parent", &live)
	projected = attnProjectStates(&p, attnIDs("parent"))
	if got := projected.cards["parent"].Entries; len(got) != 1 || got[0].CompletedOrdinal != 11 {
		t.Fatalf("visible entries: %+v", got)
	}
	if got := projected.muted["parent"].Entries; len(got) != 3 {
		t.Fatalf("activity entries: %+v", got)
	}
}

func TestMutedInputFormsKeepStablePushIdentityWithoutExpandingAlerts(t *testing.T) {
	publish := func(prev, next *wiretypes.RuntimeProjection, committed *store.CommittedState) {
		projectActivity(next, prev, nil, nil)
		update(prev, next, committed)
	}
	phoneIDs := func(entries map[string]store.PushEntry) map[string]store.PushEntry {
		got := map[string]store.PushEntry{}
		for id, entry := range entries {
			if entry.PhoneEligible {
				got[id] = entry
			}
		}
		return got
	}
	alertCount := func(entries map[string]store.PushEntry) int {
		count := 0
		for _, entry := range entries {
			if !entry.Paused && !entry.SuppressAlert {
				count++
			}
		}
		return count
	}

	// Single session with two pending elicitations, an unread completion, and a
	// discarded completion (which populates ActivityMutedCards while unmuted).
	runtime := attnRuntime()
	runtime.Records.GetMut("parent").DecisionsDiscardedThroughOrdinal = 5
	live := runtimeTestOperational("parent")
	protocol := core.RelayNotificationStackProtocol
	live.RelayProtocolVersion = &protocol
	live.NotificationStack = core.NotificationStack{
		Revision: 10,
		Entries: []core.NotificationStackEntry{
			{CompletedOrdinal: 4, PublishedOrdinal: 4, Kind: core.NotificationKindImportant, Message: core.EntryMessageNone{}},
			{CompletedOrdinal: 10, PublishedOrdinal: 10, Kind: core.NotificationKindImportant, Message: core.EntryMessageNone{}},
		},
	}
	attnSetOperational(&runtime, "parent", &live)
	mat := core.MaterializedSessionEmpty("parent")
	mat.PendingElicitations = []core.ElicitationRequest{
		attnRequest("q1", "First?"),
		attnRequest("q2", "Second?"),
	}
	runtime.Transcripts.Insert("parent", attnTail(&mat, 0))
	committed := &store.CommittedState{}
	committed.Turns.Insert("parent", store.CommittedTurn{
		PendingFormTimes: map[string]int64{"q1": 100, "q2": 200},
	})

	var prev wiretypes.RuntimeProjection
	publish(&prev, &runtime, committed)
	if !runtime.ActivityMutedCards.ContainsKey("parent") {
		t.Fatal("precondition: discarded completion should populate ActivityMutedCards while unmuted")
	}
	entries, ok := store.CardEntries(&runtime)
	if !ok {
		t.Fatal("CardEntries returned ok=false")
	}
	const wantQ2 = `["form","parent","q2",200]`
	const wantComp10 = `["completion","parent",10]`
	if len(entries) != 2 {
		t.Fatalf("unmuted entries = %+v, want q2 and completion 10 only", entries)
	}
	if got := entries[wantQ2]; !got.PhoneEligible || got.SuppressAlert || got.Session != "parent" || got.Holder != "parent" {
		t.Fatalf("unmuted q2 = %+v", got)
	}
	if got := entries[wantComp10]; got.PhoneEligible || got.SuppressAlert {
		t.Fatalf("unmuted completion 10 = %+v", got)
	}

	// Muting suppresses the completion and terminal alert while keeping the
	// exact same single representative elicitation phone-eligible.
	prev = runtime
	runtime.Records.GetMut("parent").NotificationsIgnored = true
	publish(&prev, &runtime, committed)
	if runtime.Metadata.NotificationCards.ContainsKey("parent") {
		t.Fatal("muted parent remained in NotificationCards")
	}
	entries, ok = store.CardEntries(&runtime)
	if !ok || len(entries) != 1 {
		t.Fatalf("muted entries = %+v, want only q2", entries)
	}
	if got := entries[wantQ2]; !got.PhoneEligible || !got.SuppressAlert || got.Session != "parent" || got.Holder != "parent" {
		t.Fatalf("muted q2 = %+v", got)
	}

	// Unmuting restores the exact same representative identity and alertability.
	prev = runtime
	runtime.Records.GetMut("parent").NotificationsIgnored = false
	publish(&prev, &runtime, committed)
	entries, _ = store.CardEntries(&runtime)
	if len(entries) != 2 || entries[wantQ2].SuppressAlert || !entries[wantQ2].PhoneEligible {
		t.Fatalf("re-unmuted entries = %+v", entries)
	}

	// Parent with two muted sub-agents (person-owned permissions) plus one
	// agent-addressed elicitation (GoesToParent) that must never surface.
	tree := attnRuntime()
	for _, child := range []string{"c1", "c2"} {
		rec := runtimeTestSession(child, "workspace", core.SessionStateRunning)
		rec.NotificationsIgnored = true
		tree.Records.Insert(child, rec)
		tree.Sessions.Insert(child, client.RuntimeSessionViewFromManaged(child, client.ManagedSessionView{Connected: true}))
		tree.Subagents.Insert(child, attnSubagent(child, "parent"))
	}
	perm1 := attnRequest("p1", "Allow c1?")
	perm1.ToolPermission = &core.ToolPermissionForm{}
	perm2 := attnRequest("p2", "Allow c2?")
	perm2.ToolPermission = &core.ToolPermissionForm{}
	agentOnly := attnRequest("a2", "Internal child question")
	m1 := core.MaterializedSessionEmpty("c1")
	m1.PendingElicitations = []core.ElicitationRequest{perm1}
	m2 := core.MaterializedSessionEmpty("c2")
	m2.PendingElicitations = []core.ElicitationRequest{perm2, agentOnly}
	tree.Transcripts.Insert("c1", attnTail(&m1, 0))
	tree.Transcripts.Insert("c2", attnTail(&m2, 0))
	treeCommitted := &store.CommittedState{}
	treeCommitted.Turns.Insert("c1", store.CommittedTurn{PendingFormTimes: map[string]int64{"p1": 300}})
	treeCommitted.Turns.Insert("c2", store.CommittedTurn{PendingFormTimes: map[string]int64{"p2": 400, "a2": 450}})

	const wantP1 = `["form","c1","p1",300]`
	const wantP2 = `["form","c2","p2",400]`

	assertUnmutedTree := func(label string, p *wiretypes.RuntimeProjection) {
		t.Helper()
		entries, ok := store.CardEntries(p)
		if !ok {
			t.Fatalf("%s: CardEntries returned ok=false", label)
		}
		phone := phoneIDs(entries)
		if len(phone) != 2 || len(entries) != 2 {
			t.Fatalf("%s: entries = %+v, want p1 and p2 only", label, entries)
		}
		if alertCount(entries) != 1 {
			t.Fatalf("%s: terminal alerts = %d, want 1 representative: %+v", label, alertCount(entries), entries)
		}
		parentCard := p.Metadata.NotificationCards.GetShared("parent")
		if parentCard == nil || parentCard.Holder == nil {
			t.Fatalf("%s: missing parent card: %+v", label, parentCard)
		}
		repHolder := *parentCard.Holder
		tags := map[string]bool{}
		for id, wantHolder := range map[string]string{wantP1: "c1", wantP2: "c2"} {
			got, exists := phone[id]
			wantSession := wantHolder
			wantSuppress := true
			if wantHolder == repHolder {
				wantSession = "parent"
				wantSuppress = false
			}
			if !exists || got.Session != wantSession || got.Holder != wantHolder || got.SuppressAlert != wantSuppress {
				t.Fatalf("%s: %s = %+v (repHolder=%s)", label, id, got, repHolder)
			}
			notice := got.Notice(p, id, got.Text)
			if notice.URL != "/#conversation/"+wantHolder || notice.Tag != wantSession {
				t.Fatalf("%s: %s notice = %+v", label, id, notice)
			}
			tags[notice.Tag] = true
		}
		if len(tags) != 2 {
			t.Fatalf("%s: sibling notifications collided on tag: %+v", label, tags)
		}
	}

	var prevTree wiretypes.RuntimeProjection
	publish(&prevTree, &tree, treeCommitted)
	assertUnmutedTree("unmuted tree", &tree)

	// Muting only the parent exercises incremental updateAttention: the exact
	// same two phone identities remain, each under its own holder/tag with alerts off.
	prevTree = tree
	tree.Records.GetMut("parent").NotificationsIgnored = true
	publish(&prevTree, &tree, treeCommitted)
	entries, _ = store.CardEntries(&tree)
	phone := phoneIDs(entries)
	if len(phone) != 2 || alertCount(entries) != 0 {
		t.Fatalf("muted tree entries = %+v, want 2 phone-eligible and 0 alerts", entries)
	}
	for id, wantHolder := range map[string]string{wantP1: "c1", wantP2: "c2"} {
		got, exists := phone[id]
		if !exists || got.Session != wantHolder || got.Holder != wantHolder || !got.SuppressAlert {
			t.Fatalf("muted tree %s = %+v", id, got)
		}
		notice := got.Notice(&tree, id, got.Text)
		if notice.URL != "/#conversation/"+wantHolder || notice.Tag != wantHolder {
			t.Fatalf("muted tree %s notice = %+v", id, notice)
		}
	}

	// Disconnecting a muted child drops its form while leaving its sibling live.
	prevTree = tree
	c1View := tree.Sessions.GetMut("c1")
	c1View.Connected = false
	c1View.Error = &wiretypes.ViewError{Kind: wiretypes.ViewErrorKindUnreachable, Message: "offline"}
	publish(&prevTree, &tree, treeCommitted)
	entries, _ = store.CardEntries(&tree)
	phone = phoneIDs(entries)
	if len(phone) != 1 || phone[wantP2].Holder != "c2" {
		t.Fatalf("disconnected c1 entries = %+v, want only p2", entries)
	}

	// Reconnecting c1 and unmuting the parent restores distinct tags with 1 alert.
	prevTree = tree
	c1View = tree.Sessions.GetMut("c1")
	c1View.Connected = true
	c1View.Error = nil
	tree.Records.GetMut("parent").NotificationsIgnored = false
	publish(&prevTree, &tree, treeCommitted)
	assertUnmutedTree("re-unmuted tree", &tree)

	// Disconnecting or checkpointing an unmuted parent must not drop live
	// muted children's Web Push: each keeps its own holder/tag with alerts off.
	for _, unavailableParent := range []struct {
		name  string
		apply func(*wiretypes.RuntimeProjection)
	}{
		{
			name: "disconnected parent",
			apply: func(p *wiretypes.RuntimeProjection) {
				v := p.Sessions.GetMut("parent")
				v.Connected = false
				v.Error = &wiretypes.ViewError{Kind: wiretypes.ViewErrorKindUnreachable, Message: "offline"}
			},
		},
		{
			name: "checkpointing parent",
			apply: func(p *wiretypes.RuntimeProjection) {
				v := p.Sessions.GetMut("parent")
				v.Connected = true
				v.Error = nil
				p.Records.GetMut("parent").State = core.SessionStateCheckpointing
			},
		},
	} {
		prevTree = tree
		unavailableParent.apply(&tree)
		publish(&prevTree, &tree, treeCommitted)
		entries, _ = store.CardEntries(&tree)
		phone = phoneIDs(entries)
		if len(phone) != 2 || alertCount(entries) != 0 {
			t.Fatalf("%s entries = %+v, want 2 phone-eligible and 0 alerts", unavailableParent.name, entries)
		}
		for id, wantHolder := range map[string]string{wantP1: "c1", wantP2: "c2"} {
			got, exists := phone[id]
			if !exists || got.Session != wantHolder || got.Holder != wantHolder || got.Paused || !got.SuppressAlert {
				t.Fatalf("%s %s = %+v", unavailableParent.name, id, got)
			}
		}
	}

	// Restoring the parent returns the promoted child to parent's tag/alert and
	// keeps the second child under its own tag without collision.
	prevTree = tree
	tree.Records.GetMut("parent").State = core.SessionStateRunning
	publish(&prevTree, &tree, treeCommitted)
	assertUnmutedTree("restored parent", &tree)

	// Adding a direct form on the unmuted parent gives parent its own tag/alert
	// while both muted children remain independently tagged and phone-eligible.
	prevTree = tree
	mp := core.MaterializedSessionEmpty("parent")
	mp.PendingElicitations = []core.ElicitationRequest{attnRequest("qp", "Parent prompt?")}
	tree.Transcripts.Insert("parent", attnTail(&mp, 0))
	treeCommitted.Turns.Insert("parent", store.CommittedTurn{PendingFormTimes: map[string]int64{"qp": 500}})
	publish(&prevTree, &tree, treeCommitted)
	entries, _ = store.CardEntries(&tree)
	phone = phoneIDs(entries)
	const wantQP = `["form","parent","qp",500]`
	if len(phone) != 3 || alertCount(entries) != 1 {
		t.Fatalf("parent+children entries = %+v, want 3 phone-eligible and 1 alert", entries)
	}
	if got := phone[wantQP]; got.Session != "parent" || got.Holder != "parent" || got.SuppressAlert {
		t.Fatalf("parent form = %+v", got)
	}
	for id, wantHolder := range map[string]string{wantP1: "c1", wantP2: "c2"} {
		got := phone[id]
		if got.Session != wantHolder || got.Holder != wantHolder || !got.SuppressAlert {
			t.Fatalf("child under parent form %s = %+v", id, got)
		}
	}
}
