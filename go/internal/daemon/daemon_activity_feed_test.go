package daemon

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

func TestActivityFeedRetentionAndCoveredPrefix(t *testing.T) {
	p := attnRuntime()
	s := store.ActivityState{Rows: map[string]store.ActivityRow{}, Cutoffs: map[string]uint64{}}
	cards := core.NewSnapshotMap[string, wiretypes.NotificationCard]()
	p.Metadata.NotificationCards = &cards
	publish := func(ordinals ...uint64) {
		var card wiretypes.NotificationCard
		for _, o := range ordinals {
			card.Entries = append(card.Entries, core.NotificationStackEntry{CompletedOrdinal: o, CompletedAtMs: int64(100 - o), Kind: core.NotificationKindImportant, Message: core.EntryMessageFound{Value: fmt.Sprint(o)}})
		}
		cards.Insert("parent", card)
		reconcileActivity(&s, &p)
	}
	publish(12)
	publish(10, 12)
	advanceActivity(&s, 1)
	if s.Cutoffs["parent"] != 0 {
		t.Fatal("read through an unseen lower ordinal")
	}
	advanceActivity(&s, 100)
	advanceActivity(&s, 1)
	if s.Cutoffs["parent"] != 12 || s.ReadThroughSeq != 2 {
		t.Fatalf("read: %+v", s)
	}
	publish()
	var owner activityOwner
	owner.publish(&s)
	entries := owner.current.Load().feed.Entries
	if len(entries) != 2 || entries[0].Completion.CompletedOrdinal != 12 || entries[1].Completion.CompletedOrdinal != 10 {
		t.Fatalf("lost retained references: %+v", entries)
	}
	p.Records.GetMut("parent").NotificationsIgnored = true
	publish(13)
	advanceActivity(&s, 0)
	if s.Cutoffs["parent"] != 13 || s.ReadThroughSeq != 2 {
		t.Fatal("mute did not advance only its session")
	}
	p.ActivityCutoffs = s.Cutoffs
	p.Records.GetMut("parent").NotificationsIgnored = false
	publish(13, 15, 14)
	owner.publish(&s)
	entries = owner.current.Load().feed.Entries
	if len(entries) != 2 || entries[0].Completion.CompletedOrdinal != 14 {
		t.Fatalf("replayed muted history or misordered batch: %+v", entries)
	}
}

func TestActivityFeedEvictionDoesNotBackfill(t *testing.T) {
	p := attnRuntime()
	s := store.ActivityState{Rows: map[string]store.ActivityRow{}, Cutoffs: map[string]uint64{}}
	for i := 0; i <= activityWindow; i++ {
		id := fmt.Sprint(i)
		p.DecisionCards.Insert(id, core.DecisionCard{DecisionID: id, SessionID: "parent", CreatedAtMs: int64(i)})
	}
	reconcileActivity(&s, &p)
	reconcileActivity(&s, &p)
	p.DecisionCards.Remove("1")
	reconcileActivity(&s, &p)
	var owner activityOwner
	owner.publish(&s)
	feed := owner.current.Load().feed
	if feed.HighWaterSeq != activityWindow+1 || len(feed.Entries) != activityWindow || feed.Entries[0].DecisionID != "1" || s.EvictedThroughSeq != 1 {
		t.Fatalf("high=%d retained=%d oldest=%s", feed.HighWaterSeq, len(feed.Entries), feed.Entries[0].DecisionID)
	}
}

func TestActivityFeedReadAndRestart(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	p := attnRuntime()
	for _, r := range p.Records.All() {
		record := *r
		record.WorkspaceID = core.DefaultWorkspaceID
		if err := store.SaveSession(&record); err != nil {
			t.Fatal(err)
		}
	}
	state := testRuntimeState(t)
	load := func() *store.ActivityState {
		s, err := store.LoadActivityState()
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	state.activity.incarnation = "current"
	state.activity.publish(load())
	cards := core.NewSnapshotMap[string, wiretypes.NotificationCard]()
	for id := range p.Records.Keys() {
		cards.Insert(id, wiretypes.NotificationCard{Entries: []core.NotificationStackEntry{{CompletedOrdinal: 12, Kind: core.NotificationKindImportant, Message: core.EntryMessageFound{Value: "agent:" + id}}}})
	}
	p.Metadata.NotificationCards = &cards
	feed, err := state.updateActivity(&p, state.activity.current.Load().feed, 0)
	if err != nil || len(feed.Entries) != 2 {
		t.Fatalf("capture: %+v, %v", feed, err)
	}

	p.Records.GetMut("parent").ViewedThroughEventOrdinal = 12
	if again, err := state.updateActivity(&p, state.activity.current.Load().feed, 0); err != nil || again != feed {
		t.Fatalf("conversation changed Activity: %+v %v", again, err)
	}
	if _, err := state.MarkActivityRead(t.Context(), 100, "obsolete"); err == nil || state.activity.current.Load().feed.ReadThroughSeq != 0 {
		t.Fatal("accepted an old client's read on this daemon")
	}
	result, err := state.MarkActivityRead(t.Context(), feed.HighWaterSeq, feed.Incarnation)
	if err != nil || result.ReadThroughSeq != 2 {
		t.Fatalf("read: %+v %v", result, err)
	}
	s := load()
	if s.Cutoffs["parent"] != 12 || s.Cutoffs["child"] != 12 || s.ReadThroughSeq != 2 {
		t.Fatalf("reopened state: %+v", s)
	}
	state.activity.publish(s)
	p.ActivityCutoffs = s.Cutoffs
	p.Metadata.NotificationCards = nil
	after, err := state.updateActivity(&p, state.activity.current.Load().feed, 0)
	if err != nil || len(after.Entries) != 2 || after.Revision != s.Revision {
		t.Fatalf("pruned: %+v %v", after, err)
	}
}

func TestActivityFeedLegacyReceiptCoversOnlyImportant(t *testing.T) {
	p := attnRuntime()
	live := runtimeTestOperational("parent")
	protocol := core.RelayNotificationStackProtocol
	live.RelayProtocolVersion = &protocol
	live.NotificationStack.Entries = []core.NotificationStackEntry{
		{CompletedOrdinal: 4, Kind: core.NotificationKindImportant, Message: core.EntryMessageNone{}},
		{CompletedOrdinal: 5, Kind: core.NotificationKindNeedsInput, Message: core.EntryMessageNone{}},
	}
	attnSetOperational(&p, "parent", &live)
	p.LegacyImportant = map[string]uint64{"parent": 7}
	projected := attnProjectStates(&p, attnIDs("parent"))
	entries := projected.cards["parent"].Entries
	if len(entries) != 1 || entries[0].CompletedOrdinal != 5 || entries[0].Kind != core.NotificationKindImportant {
		t.Fatalf("upgrade: %+v", entries)
	}
	p.ActivityCutoffs = map[string]uint64{"parent": 5}
	if _, exists := attnProjectStates(&p, attnIDs("parent")).cards["parent"]; exists {
		t.Fatal("read inferred question returned")
	}
}

func TestActivityFeedPendingFormsAreIndependent(t *testing.T) {
	p := attnRuntime()
	s := store.ActivityState{Rows: map[string]store.ActivityRow{}, Cutoffs: map[string]uint64{}}
	publish := func(requests ...core.ElicitationRequest) []core.ActivityFeedEntry {
		m := core.MaterializedSessionEmpty("parent")
		m.PendingElicitations = requests
		p.Transcripts.Insert("parent", attnTail(&m, 0))
		p.ActivityForms = attnProjectStates(&p, attnIDs("parent")).forms
		reconcileActivity(&s, &p)
		var owner activityOwner
		owner.publish(&s)
		return owner.current.Load().feed.Entries
	}
	a, b := attnRequest("9", "first"), attnRequest("10", "second")
	entries := publish(a, b)
	if len(entries) != 2 || *entries[0].FormMessage != "first" || *entries[1].FormMessage != "second" {
		t.Fatalf("forms: %+v", entries)
	}
	advanceActivity(&s, 2)
	entries = publish(a)
	if len(entries) != 2 || entries[0].Seq != 1 || entries[0].RequestID != "9" || !entries[1].Historical || *entries[1].FormMessage != b.Message {
		t.Fatalf("after answering b: %+v", entries)
	}
}

func TestActivityFeedReusedSlots(t *testing.T) {
	p := attnRuntime()
	s := store.ActivityState{Rows: map[string]store.ActivityRow{}, Cutoffs: map[string]uint64{}}
	publish := func(raised int64, condition core.SessionAttention) {
		message := "prompt"
		p.ActivityForms = []core.ActivityFeedEntry{{Kind: core.ActivityForm, SessionID: "parent", Holder: "parent", RequestID: "reused", CreatedAtMs: raised, FormMessage: &message}}
		p.Metadata.SessionAttention.Insert("child", condition)
		reconcileActivity(&s, &p)
	}
	publish(0, core.SessionAttentionUnreachable)
	advanceActivity(&s, 2)
	publish(10, core.SessionAttentionUnreachable)
	if s.HighWaterSeq != 2 {
		t.Fatal("learning the raise time replayed the form")
	}
	publish(20, core.SessionAttentionFailed)
	publish(20, core.SessionAttentionFailed)
	if s.HighWaterSeq != 4 || len(s.Rows) != 4 {
		t.Fatalf("replacements: %+v", s)
	}
	for _, r := range s.Rows {
		if (r.Seq <= s.ReadThroughSeq) != r.Historical || r.State != store.ActivityRetained {
			t.Fatalf("new occurrence inherited old state: %+v", r)
		}
	}
}

func TestActivityFeedNativeRequestLifetime(t *testing.T) {
	p := attnRuntime()
	request := "input"
	for _, source := range []string{"a", "b"} {
		p.NativeAgents.Insert(source, core.NativeAgentSummary{Agent: core.NativeAgent{OwnerSessionID: "parent", State: core.NativeAgentStateRunning}, GenerationOrdinal: 1, PendingInput: true, PendingInputRequestID: &request})
	}
	s := store.ActivityState{Rows: map[string]store.ActivityRow{}, Cutoffs: map[string]uint64{}}
	publish := func() { p.ActivityForms = attnProjectStates(&p, attnIDs("parent")).forms; reconcileActivity(&s, &p) }
	publish()
	if len(s.Rows) != 2 {
		t.Fatalf("native forms: %+v", s.Rows)
	}
	p.NativeAgents.GetMut("a").GenerationOrdinal++
	publish()
	if len(s.Rows) != 3 || s.HighWaterSeq != 3 {
		t.Fatalf("lost native input history: %+v", s.Rows)
	}
}

func TestActivityFeedSettlesLocatorAfterRead(t *testing.T) {
	p := attnRuntime()
	live := runtimeTestOperational("parent")
	protocol := core.RelayNotificationStackProtocol
	live.RelayProtocolVersion = &protocol
	s := store.ActivityState{Rows: map[string]store.ActivityRow{}, Cutoffs: map[string]uint64{}}
	publish := func(message core.EntryMessage) {
		live.NotificationStack.Entries = []core.NotificationStackEntry{{CompletedOrdinal: 5, Kind: core.NotificationKindNeedsInput, Message: message}}
		attnSetOperational(&p, "parent", &live)
		p.ActivityCutoffs = s.Cutoffs
		cards := core.NewSnapshotMap[string, wiretypes.NotificationCard]()
		for id, card := range attnProjectStates(&p, attnIDs("parent")).cards {
			cards.Insert(id, card)
		}
		p.Metadata.NotificationCards = &cards
		reconcileActivity(&s, &p)
	}
	publish(core.EntryMessageLocating{})
	advanceActivity(&s, 1)
	publish(core.EntryMessageFound{Value: "earlier"})
	var o activityOwner
	o.publish(&s)
	entries := o.current.Load().feed.Entries
	if len(entries) != 1 || entries[0].Seq != 1 || entries[0].Completion.Message != (core.EntryMessageFound{Value: "earlier"}) {
		t.Fatalf("selector after read: %+v", entries)
	}
}

func TestActivityFeedReviewerPermissionHasOnePosition(t *testing.T) {
	p := attnRuntime()
	p.Subagents.Insert("child", attnSubagent("child", "parent"))
	p.Records.GetMut("child").NotificationsIgnored = true
	m := core.MaterializedSessionEmpty("child")
	request := attnRequest("permission", "Allow?")
	request.ToolPermission = &core.ToolPermissionForm{Skip: true}
	m.PendingElicitations = []core.ElicitationRequest{request}
	p.Transcripts.Insert("child", attnTail(&m, 0))
	question := wiretypes.ReviewerQuestion{Role: "child", Request: request}
	review := attnReview("parent", core.TurnReviewPhaseRunning{Roles: []core.RoleStatus{}})
	review.Questions = []wiretypes.ReviewerQuestion{question}
	p.Metadata.Reviews = []wiretypes.RuntimeReviewView{review}
	s := store.ActivityState{Rows: map[string]store.ActivityRow{}, Cutoffs: map[string]uint64{}}
	publish := func() core.ActivityFeedEntry {
		p.ActivityForms = attnProjectStates(&p, attnRecordIDs(&p)).forms
		reconcileActivity(&s, &p)
		var o activityOwner
		o.publish(&s)
		entries := o.current.Load().feed.Entries
		if len(entries) != 1 || entries[0].SessionID != "parent" || entries[0].Holder != "child" {
			t.Fatalf("mirrored request: %+v", entries)
		}
		return entries[0]
	}
	direct := publish()
	p.Transcripts.Remove("child")
	mirrored := publish()
	if direct.Seq != mirrored.Seq || direct.RequestID != request.ID || mirrored.RequestID != question.SessionRequest().ID {
		t.Fatalf("route changed identity: %+v -> %+v", direct, mirrored)
	}
}

func TestActivityFeedRequestFollowsHolderWithoutReplaying(t *testing.T) {
	p := attnRuntime()
	p.Subagents.Insert("child", attnSubagent("child", "parent"))
	m := core.MaterializedSessionEmpty("child")
	req := attnRequest("id", "permission")
	req.ToolPermission = &core.ToolPermissionForm{Skip: true}
	m.PendingElicitations = []core.ElicitationRequest{req}
	p.Transcripts.Insert("child", attnTail(&m, 0))
	p.NativeAgents.Insert("source", core.NativeAgentSummary{
		Agent:        core.NativeAgent{OwnerSessionID: "child", State: core.NativeAgentStateRunning},
		PendingInput: true, PendingInputRequestID: &req.ID,
	})
	s := store.ActivityState{Rows: map[string]store.ActivityRow{}, Cutoffs: map[string]uint64{}}
	publish := func(display string) {
		t.Helper()
		p.Records.GetMut("child").NotificationsIgnored = display == "parent"
		p.ActivityForms = attnProjectStates(&p, attnRecordIDs(&p)).forms
		if len(p.ActivityForms) != 2 {
			t.Fatalf("expected one route per request: %+v", p.ActivityForms)
		}
		reconcileActivity(&s, &p)
		for _, form := range p.ActivityForms {
			row := s.Rows[activityKey(form)]
			if row.SessionID != display || row.Holder != "child" || row.Seq == 0 || row.Seq > 2 {
				t.Fatalf("request replayed when routed to %s: %+v", display, row)
			}
		}
	}
	publish("child")
	advanceActivity(&s, 2)
	p.DecisionCards.Insert("later", core.DecisionCard{SessionID: "parent", DecisionID: "later"})
	// The parent reattaches first. Neither the read nor a later eviction
	// can be undone by an incomplete view of the holder.
	child := p.Sessions.GetShared("child")
	p.Sessions.Remove("child")
	p.ActivityForms = nil
	p.Records.GetMut("child").NotificationsIgnored = true
	reconcileActivity(&s, &p)
	p.Sessions.Insert("child", *child)
	publish("parent")
	for _, form := range p.ActivityForms {
		if s.Rows[activityKey(form)].State != store.ActivityRetained {
			t.Fatal("muting the previous route during reconnect hid a live request")
		}
	}
	p.Sessions.Remove("child")
	p.ActivityForms = nil
	reconcileActivity(&s, &p)
	p.Sessions.Insert("child", *child)
	publish("child")
	if len(s.Rows) != 3 || s.HighWaterSeq != 3 || s.ReadThroughSeq != 2 {
		t.Fatalf("routing changed read state: %+v", s)
	}
	for i := 0; i < activityWindow; i++ {
		id := fmt.Sprint(i)
		p.DecisionCards.Insert(id, core.DecisionCard{SessionID: "parent", DecisionID: id})
	}
	publish("child")
	publish("parent")
	for _, form := range p.ActivityForms {
		if s.Rows[activityKey(form)].State != store.ActivityEvicted {
			t.Fatal("routing restored an evicted request")
		}
	}
	p.Sessions.Remove("parent")
	p.ActivityForms = nil
	reconcileActivity(&s, &p)
	if len(s.Rows) != activityWindow+1 {
		t.Fatal("connected holder's resolution waited for the display session")
	}
}

func TestActivityFeedFailureAndLaunchShareArrivalOrder(t *testing.T) {
	p := attnRuntime()
	p.Records.GetMut("child").UpdatedAt = "1970-01-01T00:00:00.010Z"
	p.Metadata.SessionAttention.Insert("child", core.SessionAttentionFailed)
	p.Metadata.NotificationDismissals.Insert("child", core.NotificationDismissalFailure{Value: core.FailureIdentity{Generation: 1}})
	p.Metadata.SessionAttention.Insert("parent", core.SessionAttentionUnreachable)
	p.ActivityFailureTimes.Insert("parent", 15)
	cards := core.NewSnapshotMap[string, wiretypes.NotificationCard]()
	cards.Insert("parent", wiretypes.NotificationCard{Entries: []core.NotificationStackEntry{
		{CompletedOrdinal: 1, CompletedAtMs: 20}, {CompletedOrdinal: 2, CompletedAtMs: 40},
	}})
	p.Metadata.NotificationCards = &cards
	p.ActivityLaunches = []core.ActivityFeedEntry{
		{Kind: core.ActivityLaunch, LaunchID: "z", SessionID: "parent", CreatedAtMs: 30},
		{Kind: core.ActivityLaunch, LaunchID: "a", CreatedAtMs: 30},
	}
	s := store.ActivityState{Rows: map[string]store.ActivityRow{}, Cutoffs: map[string]uint64{}}
	reconcileActivity(&s, &p)
	p.Records.GetMut("child").UpdatedAt = "1970-01-01T00:00:00.060Z"
	reconcileActivity(&s, &p)
	var owner activityOwner
	owner.publish(&s)
	entries := owner.current.Load().feed.Entries
	if len(entries) != 6 || entries[0].CreatedAtMs != 10 || entries[1].CreatedAtMs != 15 ||
		entries[2].Kind != core.ActivityCompletion || entries[3].LaunchID != "z" ||
		entries[4].LaunchID != "a" || entries[5].Kind != core.ActivityCompletion {
		t.Fatalf("arrival order: %+v", entries)
	}
	p.ActivityLaunches = nil
	reconcileActivity(&s, &p)
	if s.HighWaterSeq != 6 || len(s.Rows) != 6 {
		t.Fatalf("retiring launches changed shared positions: %+v", s)
	}
}

func TestActivityFeedMutedLaunchDoesNotEvict(t *testing.T) {
	p := attnRuntime()
	s := store.ActivityState{Rows: map[string]store.ActivityRow{}, Cutoffs: map[string]uint64{}}
	for i := range activityWindow {
		id := fmt.Sprint(i)
		p.DecisionCards.Insert(id, core.DecisionCard{SessionID: "parent", DecisionID: id})
	}
	reconcileActivity(&s, &p)
	p.Records.GetMut("child").NotificationsIgnored = true
	launch := core.ActivityFeedEntry{Kind: core.ActivityLaunch, LaunchID: "failure", SessionID: "child"}
	p.ActivityLaunches = []core.ActivityFeedEntry{launch}
	reconcileActivity(&s, &p)
	p.ActivityLaunches = nil
	p.Records.GetMut("child").NotificationsIgnored = false
	reconcileActivity(&s, &p)
	if _, retained := s.Rows[activityKey(launch)]; s.EvictedThroughSeq != 0 || retained {
		t.Fatal("a muted launch took a visible slot")
	}
}

func TestActivityFeedEvictionRetiresOnlyTheActivityReminder(t *testing.T) {
	p := attnRuntime()
	live := runtimeTestOperational("parent")
	protocol := core.RelayNotificationStackProtocol
	live.RelayProtocolVersion = &protocol
	live.NotificationStack.Entries = []core.NotificationStackEntry{
		{CompletedOrdinal: 12, Kind: core.NotificationKindImportant, Message: core.EntryMessageNone{}},
	}
	attnSetOperational(&p, "parent", &live)
	p.Records.GetMut("parent").ViewedThroughEventOrdinal = 3
	s := store.ActivityState{Rows: map[string]store.ActivityRow{}, Cutoffs: map[string]uint64{}}
	project := func() core.SessionAttention {
		p.ActivityCutoffs = s.Cutoffs
		rows := attnProjectStates(&p, attnIDs("parent"))
		cards := core.NewSnapshotMap[string, wiretypes.NotificationCard]()
		if card, ok := rows.cards["parent"]; ok {
			cards.Insert("parent", card)
		}
		p.Metadata.NotificationCards = &cards
		reconcileActivity(&s, &p)
		advanceActivity(&s, 0)
		return rows.states["parent"]
	}
	if project() != core.SessionAttentionImportant || len(s.Rows) != 1 {
		t.Fatal("unread reply did not raise Activity attention")
	}
	for i := range activityWindow {
		id := fmt.Sprint(i)
		p.DecisionCards.Insert(id, core.DecisionCard{DecisionID: id, SessionID: "child"})
	}
	project()
	if s.Cutoffs["parent"] != 12 || s.ReadThroughSeq != 0 || len(s.Rows) != activityWindow {
		t.Fatalf("eviction: cutoff=%d shared=%d rows=%d", s.Cutoffs["parent"], s.ReadThroughSeq, len(s.Rows))
	}
	// The queued snapshot still has the evicted reply. It predates the
	// cutoff and must not evict another event or replay that reply.
	p.ActivityCutoffs = nil
	seq := s.HighWaterSeq
	reconcileActivity(&s, &p)
	if s.HighWaterSeq != seq {
		t.Fatal("stale capture replayed an evicted reply")
	}
	p.DecisionCards = core.NewSnapshotMap[string, core.DecisionCard]()
	if project() == core.SessionAttentionImportant || len(s.Rows) != activityWindow || p.Records.GetShared("parent").ViewedThroughEventOrdinal != 3 {
		t.Fatal("evicted completion kept the reminder or consumed the conversation receipt")
	}
}

func TestActivityDecisionSurvivesSessionFailureAndResolution(t *testing.T) {
	p := attnRuntime()
	s := store.ActivityState{Rows: map[string]store.ActivityRow{}}
	card := core.DecisionCard{DecisionID: "pending", SessionID: "parent", Headline: "Which region?"}
	p.ActivityOpenCards.Insert(card.DecisionID, card)
	var owner activityOwner
	show := func(state core.SessionState) int {
		p.Records.GetMut("parent").State = state
		var index decisionCardIndex
		index.reconcile(&card, p.Records)
		p.DecisionCards = index.visible
		reconcileActivity(&s, &p)
		owner.publish(&s)
		return len(owner.current.Load().feed.Entries)
	}
	if show(core.SessionStateRunning) != 1 || show(core.SessionStateError) != 1 || show(core.SessionStateRunning) != 1 || !p.DecisionCards.ContainsKey(card.DecisionID) {
		t.Fatal("session failure changed the FIFO")
	}
	p.DecisionCards.Remove(card.DecisionID)
	p.ActivityOpenCards.Remove(card.DecisionID)
	reconcileActivity(&s, &p)
	owner.publish(&s)
	entries := owner.current.Load().feed.Entries
	if len(entries) != 1 || entries[0].Seq != 1 || entries[0].Headline != card.Headline {
		t.Fatalf("question after resolution: %+v", entries)
	}
}

func TestActivityHistorySurvivesSlotReuseAndRestart(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	state := testRuntimeState(t)
	reload := func() {
		s, err := store.LoadActivityState()
		if err != nil {
			t.Fatal(err)
		}
		state.activity.publish(s)
	}
	reload()
	p := attnRuntime()
	publish := func() []core.ActivityFeedEntry {

		f, err := state.updateActivity(&p, state.activity.current.Load().feed, 0)
		if err != nil {
			t.Fatal(err)
		}
		return f.Entries
	}
	first := "first failure"
	p.Records.GetMut("parent").LastError = &first
	p.Records.GetMut("parent").UpdatedAt = "1970-01-01T00:00:00.010Z"
	p.Metadata.SessionAttention.Insert("parent", core.SessionAttentionFailed)
	fail := func(gen uint64) {
		p.Metadata.NotificationDismissals.Insert("parent", core.NotificationDismissalFailure{Value: core.FailureIdentity{Generation: gen}})
	}
	fail(1)
	p.Verdicts.Insert("child", wiretypes.SessionVerdict{WorkComplete: &core.WorkCompleteNotice{EpisodeID: "done", IdleSinceMs: 20}})
	publish()
	fail(2)
	second := "second failure"
	p.Records.GetMut("parent").LastError = &second
	p.Verdicts.Remove("child")
	publish()
	p.Metadata.SessionAttention.Remove("parent")
	p.Metadata.NotificationDismissals.Remove("parent")
	publish()
	reload()
	entries := publish()
	if len(entries) != 3 || entries[0].Headline != first || entries[1].EpisodeID != "done" || entries[2].Headline != second {
		t.Fatalf("history: %+v", entries)
	}
	for i, e := range entries {
		if e.Seq != uint64(i+1) || !e.Historical {
			t.Fatalf("event %d: %+v", i, e)
		}
	}
}

func TestActivityTransitionsBetweenWriterPasses(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	state := testRuntimeStateWith(t, controller.Controller{Config: runtimeTestConfig(), State: core.NewStateState()})
	s, err := store.LoadActivityState()
	if err != nil {
		t.Fatal(err)
	}
	state.activity.publish(s)
	record := runtimeTestSession("session-1", core.DefaultWorkspaceID, core.SessionStateRunning)
	insertTestSession(state, record)
	withOwner(state, func(o *runtimeStateOwner) struct{} {
		o.installRelaySessions(map[string]struct{}{record.ID: {}})
		return struct{}{}
	})
	for _, text := range []string{"First", "", "Second", ""} {
		v := readyStartupView()
		if text != "" {
			v.Snapshot.Materialized.PendingElicitations = []core.ElicitationRequest{attnRequest("reused", text)}
		}
		if err := state.publishSession(t.Context(), record.ID, v); err != nil {
			t.Fatal(err)
		}
	}
	// Follow-up input clears the worker stack before the writer runs.
	for _, revision := range []uint64{3, 4} {
		v := readyStartupView()
		live := *v.Snapshot.Operational.Get()
		live.NotificationStack.Revision = revision
		if revision == 3 {
			live.NotificationStack.Entries = []core.NotificationStackEntry{{CompletedOrdinal: 3, CompletedAtMs: 100, Kind: core.NotificationKindImportant, Message: core.EntryMessageNone{}}}
		}
		v.Snapshot.Operational = core.NewSharedSnapshot(live)
		if err := state.publishSession(t.Context(), record.ID, v); err != nil {
			t.Fatal(err)
		}
	}
	for _, connected := range []bool{false, true} {
		v := readyStartupView()
		v.Connected = connected
		if err := state.publishSession(t.Context(), record.ID, v); err != nil {
			t.Fatal(err)
		}
	}
	// The first alert is displaced from the live browser list before
	// either a dashboard or the Activity writer has seen any of them.
	for i := range maxBrowserLaunchFailures + 1 {
		id := fmt.Sprint(i)
		reason := "failure " + id
		state.recordBrowserAction(nil, nil, &server.ViewerLaunchFailure{ID: id, WorkspaceID: "project", Error: &reason})
	}
	// Handoff cancels the tracker before it has reconciled any of these.
	for range 2 {
		if err := state.drainActivity(); err != nil {
			t.Fatal(err)
		}
		s, err = store.LoadActivityState()
		if err != nil {
			t.Fatal(err)
		}
		state.activity.publish(s)
	}
	entries := state.activity.current.Load().feed.Entries
	if len(entries) != maxBrowserLaunchFailures+5 {
		t.Fatalf("arrivals: %+v", entries)
	}
	for i, want := range []string{"First", "Second"} {
		e := entries[i]
		if e.Kind != core.ActivityForm || e.FormMessage == nil || *e.FormMessage != want || !e.Historical {
			t.Fatalf("form %d: %+v", i, e)
		}
	}
	if e := entries[2]; e.Completion == nil || e.Completion.CompletedOrdinal != 3 {
		t.Fatalf("lost a reply before follow-up: %+v", e)
	}
	if e := entries[3]; e.Kind != core.ActivityFailure || !e.Historical {
		t.Fatalf("lost a transient disconnect: %+v", e)
	}
	if e := entries[4]; e.Kind != core.ActivityLaunch || e.LaunchID != "0" || e.Headline != "failure 0" || e.LaunchWorkspaceID != "project" {
		t.Fatalf("displaced alert: %+v", e)
	}
}

func TestActivityMutedSessionKeepsDecisionsResponsesAndForms(t *testing.T) {
	p := attnRuntime()
	p.Records.GetMut("child").NotificationsIgnored = true
	s := store.ActivityState{Rows: map[string]store.ActivityRow{}}
	var events []core.ActivityFeedEntry
	for _, review := range []bool{true, false} {
		e := core.ActivityFeedEntry{Kind: core.ActivityDecision, SessionID: "child", DecisionID: fmt.Sprint(review), ReviewCheckin: review}
		events = append(events, e)
		e.Kind = core.ActivityResponse
		e.Response = &core.ActivityResponseContent{Choice: "Continue"}
		events = append(events, e)
	}
	p.ActivityForms = []core.ActivityFeedEntry{{Kind: core.ActivityForm, SessionID: "child", Holder: "child", RequestID: "permission", CreatedAtMs: 1}}
	events = append(events, core.ActivityFeedEntry{Kind: core.ActivityLaunch, SessionID: "child", LaunchID: "l"}, core.ActivityFeedEntry{Kind: core.ActivityFailure, SessionID: "child"}, core.ActivityFeedEntry{Kind: core.ActivityWorkComplete, SessionID: "child", EpisodeID: "ep"}, core.ActivityFeedEntry{Kind: core.ActivityCompletion, SessionID: "child", Completion: &core.NotificationStackEntry{CompletedOrdinal: 1, Message: core.EntryMessageNone{}}})
	reconcileActivity(&s, &p, events...)
	reconcileActivity(&s, &p)
	var o activityOwner
	o.publish(&s)
	entries := o.current.Load().feed.Entries
	if len(entries) != 5 || entries[4].Kind != core.ActivityForm || entries[2].ReviewCheckin || entries[3].ReviewCheckin || entries[3].Response == nil || !entries[0].ReviewCheckin || !entries[1].ReviewCheckin || entries[1].Response == nil {
		t.Fatalf("muted Activity: %+v", entries)
	}

	// Pre-upgrade suppressed rows for still-open exempt requests promote back
	// to retained inside the window and stay evicted behind the eviction floor.
	upgraded := store.ActivityState{EvictedThroughSeq: 10, HighWaterSeq: 13, Rows: map[string]store.ActivityRow{}}
	stale := core.ActivityFeedEntry{Seq: 5, Kind: core.ActivityDecision, SessionID: "child", DecisionID: "stale"}
	openDec := core.ActivityFeedEntry{Seq: 11, Kind: core.ActivityDecision, SessionID: "child", DecisionID: "open"}
	openForm := core.ActivityFeedEntry{Seq: 12, Kind: core.ActivityForm, SessionID: "child", Holder: "child", RequestID: "perm", CreatedAtMs: 2}
	for _, entry := range []core.ActivityFeedEntry{stale, openDec, openForm} {
		upgraded.Rows[activityKey(entry)] = store.ActivityRow{ActivityFeedEntry: entry, State: store.ActivitySuppressed}
	}
	p.DecisionCards.Insert("stale", core.DecisionCard{DecisionID: "stale", SessionID: "child"})
	p.DecisionCards.Insert("open", core.DecisionCard{DecisionID: "open", SessionID: "child"})
	p.ActivityForms = []core.ActivityFeedEntry{openForm}
	reconcileActivity(&upgraded, &p)
	o.publish(&upgraded)
	entries = o.current.Load().feed.Entries
	if len(entries) != 2 || entries[0].DecisionID != "open" || entries[0].Seq != 11 || entries[1].RequestID != "perm" || entries[1].Seq != 12 {
		t.Fatalf("upgraded suppressed requests: %+v", entries)
	}
	if upgraded.Rows[activityKey(stale)].State != store.ActivityEvicted {
		t.Fatalf("stale suppressed decision backfilled: %+v", upgraded.Rows[activityKey(stale)])
	}
	// Resolving the promoted form keeps its historical row in Activity.
	p.ActivityForms = nil
	reconcileActivity(&upgraded, &p)
	o.publish(&upgraded)
	entries = o.current.Load().feed.Entries
	if len(entries) != 2 || entries[1].RequestID != "perm" || !entries[1].Historical {
		t.Fatalf("resolved promoted form lost history: %+v", entries)
	}
}

func TestActivityNativeArrivalBetweenCaptures(t *testing.T) {
	isolateTestStore(t)
	writer := store.InstallIsolatedTestWriter()
	t.Cleanup(func() {
		if err := writer.Shutdown(); err != nil {
			t.Error(err)
		}
	})
	owner := runtimeTestSession("owner", core.DefaultWorkspaceID, core.SessionStateRunning)
	if err := store.SaveSession(&owner); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateFollowingStore(t)
	persisted, err := store.LoadActivityState()
	if err != nil {
		t.Fatal(err)
	}
	state.activity.publish(persisted)
	withOwner(state, func(o *runtimeStateOwner) struct{} {
		o.installRelaySessions(map[string]struct{}{owner.ID: {}})
		return struct{}{}
	})
	live := readyStartupView()
	live.Snapshot.Materialized = core.MaterializedSessionEmpty(owner.ID)
	if err := state.publishSession(t.Context(), owner.ID, live); err != nil {
		t.Fatal(err)
	}
	view := nativeAgentTestView("child", 1, 1)
	publish := func(requests ...core.ElicitationRequest) {
		view.Projection.PendingElicitations = requests
		body, err := core.SerdeJSON(view)
		if err != nil {
			t.Fatal(err)
		}
		_, err = store.DatabaseWriterExecute(writer.Writer(), "publish native input", func(c *store.Connection) (struct{}, error) {
			_, err := c.Exec("INSERT INTO native_agents(owner,child,staging,body) VALUES('owner','child',0,?) ON CONFLICT(owner,child,staging) DO UPDATE SET body=excluded.body", string(body))
			return struct{}{}, err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	first := attnRequest("first", "Which region?")
	second := attnRequest("second", "Which color?")
	third := attnRequest("third", "Which size?")
	// All requests share a timestamp. Closing the second one exposes
	// the first again without issuing it a second time.
	publish(first)
	publish(first, second)
	publish(first)
	publish(first, third)
	for range 2 {
		if err := state.drainActivity(); err != nil {
			t.Fatal(err)
		}
	}
	nativeForms := func() []core.ActivityFeedEntry {
		var forms []core.ActivityFeedEntry
		for _, e := range state.activity.current.Load().feed.Entries {
			if e.Native {
				forms = append(forms, e)
			}
		}
		return forms
	}
	forms := nativeForms()
	if len(forms) != 3 {
		t.Fatalf("native requests: %+v", forms)
	}
	for i, request := range []core.ElicitationRequest{first, second, third} {
		if forms[i].Historical != (i == 1) || forms[i].FormMessage == nil || *forms[i].FormMessage != request.Message {
			t.Fatalf("native request %d: %+v", i, forms[i])
		}
	}
	publish(first)
	if err := state.drainActivity(); err != nil {
		t.Fatal(err)
	}
	if entries := nativeForms(); len(entries) != 3 || entries[0].Historical || !entries[2].Historical {
		t.Fatalf("re-exposed request moved or duplicated: %+v", entries)
	}
	// Close and reopen the same native slot, without a clock tick or
	// an intervening publication of the empty slot.
	publish()
	publish(attnRequest("first", "New occurrence"))
	if err := state.drainActivity(); err != nil {
		t.Fatal(err)
	}
	if entries := nativeForms(); len(entries) != 4 || !entries[0].Historical || entries[3].Historical || *entries[3].FormMessage != "New occurrence" {
		t.Fatalf("reopened native request: %+v", entries)
	}
	if pending, err := store.LoadNativeArrivals(0, state.activity.current.Load().state.NativeSeq); err != nil || len(pending) != 0 {
		t.Fatalf("consumed native requests: %+v %v", pending, err)
	}
}

func TestActivityAnswerDismissalIsIndependentOfReadAndEviction(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	p := attnRuntime()
	record := *p.Records.GetShared("parent")
	record.WorkspaceID = core.DefaultWorkspaceID
	if err := store.SaveSession(&record); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeState(t)
	restart := func() *core.ActivityFeed {
		s, err := store.LoadActivityState()
		if err != nil {
			t.Fatal(err)
		}
		state.activity.publish(s)
		return state.activity.current.Load().feed
	}

	restart()
	cards := core.NewSnapshotMap[string, wiretypes.NotificationCard]()
	p.Metadata.NotificationCards = &cards
	var card wiretypes.NotificationCard
	for _, id := range []uint64{12, 15} {
		card.Entries = append(card.Entries, core.NotificationStackEntry{CompletedOrdinal: id, Kind: core.NotificationKindImportant, Message: core.EntryMessageFound{Value: fmt.Sprint(id)}, Relevance: &core.TurnRelevance{Answer: true}})
	}
	cards.Insert("parent", card)
	update := func(through uint64) *core.ActivityFeed {
		t.Helper()
		f, err := state.updateActivity(&p, state.activity.current.Load().feed, through)
		if err != nil || f == nil {
			t.Fatalf("update: %v, %v", f, err)
		}
		return f
	}
	if f := update(0); len(f.Answers) != 2 || len(f.Entries) != 2 {
		t.Fatalf("capture: %+v", f)
	}
	dismiss := func(ordinal uint64) error {
		_, err := state.dismissNotification(t.Context(), "parent", core.NotificationDismissalAnswer{CompletedOrdinal: ordinal})
		return err
	}
	if err := dismiss(15); err != nil {
		t.Fatal(err)
	}
	refreshed := card
	refreshed.Entries = append([]core.NotificationStackEntry(nil), card.Entries...)
	refreshed.Entries[0].Relevance = &core.TurnRelevance{Importance: 3}
	refreshed.Entries[0].Message = core.EntryMessageFound{Value: "other"}
	cards.Insert("parent", refreshed)
	if f := update(0); len(f.Answers) != 1 || len(f.Entries) != 2 || f.ReadThroughSeq != 0 || f.Answers[0].Completion.Message != (core.EntryMessageFound{Value: "12"}) {
		t.Fatalf("dismiss changed Activity or refresh restored answer: %+v", f)
	}
	if err := dismiss(15); err == nil {
		t.Fatal("accepted a stale dismissal")
	}
	cards.Remove("parent")
	update(2)
	for i := range activityWindow {
		id := fmt.Sprint(i)
		p.DecisionCards.Insert(id, core.DecisionCard{DecisionID: id, SessionID: "parent", CreatedAtMs: int64(i)})
	}
	update(0)
	if f := restart(); len(f.Answers) != 1 || f.Answers[0].Completion.CompletedOrdinal != 12 || f.Entries[0].Seq != 3 {
		t.Fatalf("after read, eviction and restart: %d pending, oldest seq %d", len(f.Answers), f.Entries[0].Seq)
	}
	if err := dismiss(12); err != nil {
		t.Fatal(err)
	}
	if f := restart(); len(f.Answers) != 0 || len(f.Entries) != activityWindow {
		t.Fatalf("after dismissal: %d pending, %d in Activity", len(f.Answers), len(f.Entries))
	}
}

func TestActivityFeedReadsInPublicationOrderWhenAnEarlierAnswerArrivesLate(t *testing.T) {
	p := attnRuntime()
	s := store.ActivityState{Rows: map[string]store.ActivityRow{}, Cutoffs: map[string]uint64{}}
	cards := core.NewSnapshotMap[string, wiretypes.NotificationCard]()
	p.Metadata.NotificationCards = &cards
	entry := func(turn, published uint64) core.NotificationStackEntry {
		return core.NotificationStackEntry{Kind: core.NotificationKindImportant, CompletedOrdinal: turn, PublishedOrdinal: published, Message: core.EntryMessageNone{}, Relevance: &core.TurnRelevance{Answer: true}}
	}
	cards.Insert("parent", wiretypes.NotificationCard{Entries: []core.NotificationStackEntry{entry(20, 25)}})
	reconcileActivity(&s, &p)
	advanceActivity(&s, 1)
	cards.Insert("parent", wiretypes.NotificationCard{Entries: []core.NotificationStackEntry{entry(10, 30)}})
	reconcileActivity(&s, &p)
	advanceActivity(&s, 1)
	var o activityOwner
	o.publish(&s)
	feed := o.current.Load().feed
	if len(feed.Answers) != 2 || len(feed.Entries) != 2 || feed.Entries[1].Completion.CompletedOrdinal != 10 || s.Cutoffs["parent"] != 25 {
		t.Fatalf("late publication: %+v, %+v", feed, s.Cutoffs)
	}
	advanceActivity(&s, 2)
	if s.Cutoffs["parent"] != 30 {
		t.Fatalf("stale receipt %v", s.Cutoffs)
	}
}

func TestActivityFeedResumedMessageKeepsReadAndDismissal(t *testing.T) {
	p := attnRuntime()
	s := store.ActivityState{Rows: map[string]store.ActivityRow{}, Cutoffs: map[string]uint64{}}
	cards := core.NewSnapshotMap[string, wiretypes.NotificationCard]()
	p.Metadata.NotificationCards = &cards
	send := func(revision uint64) *core.ActivityFeed {
		entry := core.NotificationStackEntry{
			CompletedOrdinal: 5, PublishedOrdinal: 10, MessageRevision: revision,
			Kind: core.NotificationKindImportant, Message: core.EntryMessageFound{Value: "agent:a"}, Relevance: &core.TurnRelevance{Answer: true, Importance: 2},
		}
		cards.Insert("parent", wiretypes.NotificationCard{Entries: []core.NotificationStackEntry{entry}})
		reconcileActivity(&s, &p)
		advanceActivity(&s, 1)
		var o activityOwner
		o.publish(&s)
		return o.current.Load().feed
	}
	send(10)
	if f := send(20); len(f.Answers) != 1 || len(f.Entries) != 1 || f.Answers[0].Completion.MessageRevision != 20 || f.Entries[0].Seq != 1 || s.Cutoffs["parent"] != 20 {
		t.Fatalf("resumed answer: %+v", f)
	}
	for key, row := range s.Rows {
		row.AnswerDismissed = true
		s.Rows[key] = row
	}
	if f := send(25); len(f.Answers) != 0 || len(f.Entries) != 1 || f.Entries[0].Completion.MessageRevision != 25 {
		t.Fatalf("dismissed answer: %+v", f)
	}
	for key, row := range s.Rows {
		row.State = store.ActivityEvicted
		s.Rows[key] = row
	}
	advanceActivity(&s, 1)
	if f := send(30); len(f.Answers) != 0 || len(f.Entries) != 0 || s.Cutoffs["parent"] != 30 {
		t.Fatalf("evicted answer: %+v", f)
	}
}

func TestActivityFeedFirstAnswerReplacesEvictedUpdate(t *testing.T) {
	p := attnRuntime()
	s := store.ActivityState{Rows: map[string]store.ActivityRow{}, Cutoffs: map[string]uint64{}}
	cards := core.NewSnapshotMap[string, wiretypes.NotificationCard]()
	p.Metadata.NotificationCards = &cards
	send := func(publication, revision uint64, answer bool) *core.ActivityFeed {
		t.Helper()
		entry := core.NotificationStackEntry{
			CompletedOrdinal: 5, PublishedOrdinal: publication, MessageRevision: revision,
			Kind: core.NotificationKindImportant, Message: core.EntryMessageFound{Value: "agent:build"}, Relevance: &core.TurnRelevance{Answer: answer, Importance: 4},
		}
		cards.Insert("parent", wiretypes.NotificationCard{Entries: []core.NotificationStackEntry{entry}})
		reconcileActivity(&s, &p)
		var owner activityOwner
		owner.publish(&s)
		return owner.current.Load().feed
	}
	send(10, 10, false)
	// Eviction can leave a row behind until earlier unread messages
	// permit the worker's read frontier to advance.
	for key, row := range s.Rows {
		row.State = store.ActivityEvicted
		s.Rows[key] = row
	}
	s.EvictedThroughSeq = 1
	if f := send(10, 12, false); len(f.Entries) != 0 || len(f.Answers) != 0 {
		t.Fatal("an ordinary revision revived an evicted update")
	}
	for _, feed := range []*core.ActivityFeed{send(15, 15, true), send(15, 20, true), send(10, 12, false)} {
		if len(feed.Entries) != 1 || len(feed.Answers) != 1 || feed.Entries[0].Seq != 2 || feed.Answers[0].Seq != 2 || !feed.Entries[0].Completion.Relevance.Answer {
			t.Fatalf("first answer did not get one new slot in both lists: %+v", feed)
		}
	}
}

func TestActivityDiscardWatermarkRetiresLateAnswer(t *testing.T) {
	p := attnRuntime()
	p.Records.GetMut("parent").DecisionsDiscardedThroughOrdinal = 10
	s := store.ActivityState{Rows: map[string]store.ActivityRow{}, Cutoffs: map[string]uint64{}}
	cards := core.NewSnapshotMap[string, wiretypes.NotificationCard]()
	cards.Insert("parent", wiretypes.NotificationCard{Entries: []core.NotificationStackEntry{
		{CompletedOrdinal: 10, PublishedOrdinal: 20, Kind: core.NotificationKindImportant, Relevance: &core.TurnRelevance{Answer: true}, Message: core.EntryMessageFound{Value: "old"}},
		{CompletedOrdinal: 11, PublishedOrdinal: 21, Kind: core.NotificationKindImportant, Relevance: &core.TurnRelevance{Answer: true}, Message: core.EntryMessageFound{Value: "new"}},
	}})
	p.Metadata.NotificationCards = &cards
	reconcileActivity(&s, &p)
	var owner activityOwner
	owner.publish(&s)
	feed := owner.current.Load().feed
	if len(feed.Answers) != 1 || feed.Answers[0].Completion.CompletedOrdinal != 11 {
		t.Fatalf("answers: %+v", feed.Answers)
	}
	if len(feed.Entries) != 1 || feed.Entries[0].Completion.CompletedOrdinal != 11 {
		t.Fatalf("late discarded answer appeared in activity: %+v", feed.Entries)
	}
}

func TestActivityDiscardKeepsExistingHistoryAndQuietNewEntries(t *testing.T) {
	p := attnRuntime()
	p.Records.GetMut("parent").DecisionsDiscardedThroughOrdinal = 10
	cards := core.NewSnapshotMap[string, wiretypes.NotificationCard]()
	p.Metadata.NotificationCards = &cards
	answer := func(ord, pub, rev uint64) core.NotificationStackEntry {
		return core.NotificationStackEntry{CompletedOrdinal: ord, PublishedOrdinal: pub, MessageRevision: rev, Kind: core.NotificationKindImportant, Relevance: &core.TurnRelevance{Answer: true}, Message: core.EntryMessageFound{Value: fmt.Sprint(ord)}}
	}
	old := answer(10, 20, 20)
	namedRev := core.NotificationStackEntry{CompletedOrdinal: 5, PublishedOrdinal: 8, MessageRevision: 20, Kind: core.NotificationKindImportant, Relevance: &core.TurnRelevance{Answer: false, Importance: 4}, Message: core.EntryMessageFound{Value: "agent:5"}}
	fresh := answer(11, 21, 21)
	for _, tc := range []struct {
		name    string
		entry   core.NotificationStackEntry
		prior   *store.ActivityRow
		cut     uint64
		cutoff  uint64
		blocked bool
		read    bool
	}{
		{name: "late-new", entry: old},
		{name: "late-retained", entry: old, prior: &store.ActivityRow{State: store.ActivityRetained}},
		{name: "late-retained-read", entry: old, prior: &store.ActivityRow{State: store.ActivityRetained}, read: true},
		{name: "late-evicted", entry: old, prior: &store.ActivityRow{State: store.ActivityEvicted}},
		{name: "closing-window-uncaptured", entry: answer(10, 9, 9)},
		{name: "named-revision-absent", entry: namedRev},
		{name: "named-revision-pruned", entry: namedRev, cutoff: 8},
		{name: "named-revision-retained", entry: namedRev, prior: &store.ActivityRow{State: store.ActivityRetained}, read: true},
		{name: "blocked-cutoff", entry: old, blocked: true},
		{name: "second-suspend-blocked", entry: namedRev, cut: 25, blocked: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cut := tc.cut
			if cut == 0 {
				cut = 10
			}
			p.Records.GetMut("parent").DecisionsDiscardedThroughOrdinal = cut
			s := store.ActivityState{Rows: map[string]store.ActivityRow{}, Cutoffs: map[string]uint64{}}
			if tc.cutoff > 0 {
				s.Cutoffs["parent"] = tc.cutoff
			}
			entry := tc.entry
			if tc.prior != nil {
				row := *tc.prior
				priorEntry := entry
				if tc.name == "named-revision-retained" {
					priorEntry.MessageRevision = 8
				}
				row.ActivityFeedEntry = core.ActivityFeedEntry{Kind: core.ActivityCompletion, SessionID: "parent", Seq: 1, Completion: &priorEntry}
				s.Rows[activityKey(row.ActivityFeedEntry)] = row
				s.HighWaterSeq = 1
				if tc.read {
					s.ReadThroughSeq = 1
				}
			}
			if tc.blocked {
				earlier := answer(1, 2, 2)
				row := store.ActivityRow{ActivityFeedEntry: core.ActivityFeedEntry{Kind: core.ActivityCompletion, SessionID: "parent", Seq: 1, Completion: &earlier}, State: store.ActivityRetained}
				s.Rows[activityKey(row.ActivityFeedEntry)] = row
				s.HighWaterSeq = 1
			}
			cards.Insert("parent", wiretypes.NotificationCard{Entries: []core.NotificationStackEntry{entry}})
			reconcileActivity(&s, &p)
			advanceActivity(&s, 0)
			var owner activityOwner
			owner.publish(&s)
			feed := owner.current.Load().feed
			switch tc.name {
			case "late-new", "named-revision-absent", "named-revision-pruned":
				if len(feed.Entries) != 0 || len(feed.Answers) != 0 || s.Cutoffs["parent"] != 20 || len(s.Rows) != 0 {
					t.Fatalf("%s: %+v %+v", tc.name, feed, s)
				}
			case "closing-window-uncaptured":
				if len(feed.Entries) != 0 || len(feed.Answers) != 0 || s.Cutoffs["parent"] != 10 || len(s.Rows) != 0 {
					t.Fatalf("closing-window: %+v %+v", feed, s)
				}
			case "late-retained", "late-retained-read":
				if len(feed.Entries) != 1 || feed.Entries[0].Seq != 1 || len(feed.Answers) != 0 || !feed.Entries[0].AnswerDismissed || (tc.read && feed.ReadThroughSeq != 1) {
					t.Fatalf("retained: %+v", feed)
				}
			case "named-revision-retained":
				if len(feed.Entries) != 1 || feed.Entries[0].Seq != 1 || feed.Entries[0].Completion.MessageRevision != 20 || len(feed.Answers) != 0 || !feed.Entries[0].AnswerDismissed || feed.ReadThroughSeq != 1 {
					t.Fatalf("named-revision-retained: %+v", feed)
				}
			case "late-evicted":
				if len(feed.Entries) != 0 || len(feed.Answers) != 0 {
					t.Fatalf("evicted: %+v", feed)
				}
			case "blocked-cutoff", "second-suspend-blocked":
				if len(feed.Entries) != 1 || feed.Entries[0].Seq != 1 || len(feed.Answers) != 0 || s.Cutoffs["parent"] != 0 {
					t.Fatalf("%s: %+v %+v", tc.name, feed, s)
				}
			}
		})
	}
	p.Records.GetMut("parent").DecisionsDiscardedThroughOrdinal = 10
	cards.Insert("parent", wiretypes.NotificationCard{Entries: []core.NotificationStackEntry{old, namedRev, fresh}})
	cards.Insert("child", wiretypes.NotificationCard{Entries: []core.NotificationStackEntry{answer(4, 4, 4)}})
	s := store.ActivityState{Rows: map[string]store.ActivityRow{}, Cutoffs: map[string]uint64{}}
	reconcileActivity(&s, &p)
	advanceActivity(&s, 0)
	var owner activityOwner
	owner.publish(&s)
	feed := owner.current.Load().feed
	if len(feed.Entries) != 2 || len(feed.Answers) != 2 || s.Cutoffs["parent"] != 20 {
		t.Fatalf("mixed: %+v %+v", feed, s)
	}
}

func TestActivityPublicationPreservesStoredHeadlines(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	headline := strings.Repeat("界", 100)
	before, err := store.LoadActivityState()
	if err != nil {
		t.Fatal(err)
	}
	state := *before
	state.Revision++
	state.HighWaterSeq = 2
	state.Rows = map[string]store.ActivityRow{
		"decision": {ActivityFeedEntry: core.ActivityFeedEntry{Seq: 1, Kind: core.ActivityDecision, Headline: headline}, State: store.ActivityRetained},
		"failure":  {ActivityFeedEntry: core.ActivityFeedEntry{Seq: 2, Kind: core.ActivityFailure, Headline: headline}, State: store.ActivityRetained},
	}
	if err := store.CommitActivity(before, &state); err != nil {
		t.Fatal(err)
	}
	restored, err := store.LoadActivityState()
	if err != nil {
		t.Fatal(err)
	}
	var owner activityOwner
	owner.publish(restored)
	for _, entry := range owner.current.Load().feed.Entries {
		if entry.Headline != headline {
			t.Fatalf("changed headline: %q", entry.Headline)
		}
	}
}

func TestActivityDismissedReplyPromotionDoesNotResurrect(t *testing.T) {
	p := attnRuntime()
	s := store.ActivityState{Rows: map[string]store.ActivityRow{}, Cutoffs: map[string]uint64{}, DismissedReplies: map[string]map[string]struct{}{}}
	cards := core.NewSnapshotMap[string, wiretypes.NotificationCard]()
	publish := func(published, revision uint64, answer bool) *core.ActivityFeed {
		t.Helper()
		cards.Insert("parent", wiretypes.NotificationCard{Entries: []core.NotificationStackEntry{{CompletedOrdinal: 5, PublishedOrdinal: published, MessageRevision: revision, Kind: core.NotificationKindImportant, Message: core.EntryMessageFound{Value: "agent:r"}, Relevance: &core.TurnRelevance{Answer: answer}}}})
		p.Metadata.NotificationCards = &cards
		reconcileActivity(&s, &p)
		var o activityOwner
		o.publish(&s)
		return o.current.Load().feed
	}
	first := publish(10, 0, false)
	if len(first.Entries) != 1 {
		t.Fatalf("initial: %+v", first)
	}
	seq := first.Entries[0].Seq
	advanceActivity(&s, seq)
	s.DismissedReplies["parent"] = map[string]struct{}{"agent:r": {}}
	promoted := publish(15, 0, true)
	if len(promoted.Answers) != 0 || len(promoted.Entries) != 1 || promoted.Entries[0].Seq <= seq || promoted.Entries[0].AnswerDismissed {
		t.Fatalf("promotion: %+v", promoted)
	}
	_, activity := core.ProjectPriority(core.PriorityProjectionInput{Sessions: map[string]core.PriorityProjectionSession{"parent": {Record: *p.Records.GetShared("parent"), DecisionVisible: true}}, Feed: promoted})
	if activity.UnreadCount != 1 {
		t.Fatalf("promoted answer was not unread: %+v", activity)
	}
	promotedSeq := promoted.Entries[0].Seq
	revised := publish(15, 20, true)
	if len(revised.Answers) != 0 || len(revised.Entries) != 1 || revised.Entries[0].Seq != promotedSeq || revised.Entries[0].Completion.MessageRevision != 20 {
		t.Fatalf("revision: %+v", revised)
	}
}

func TestActivityDismissedRepliesPrunedOnArchiveAndDestroy(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	base := *attnRuntime().Records.GetShared("parent")
	base.WorkspaceID = core.DefaultWorkspaceID
	makeRecord := func(id string) core.SessionRecord {
		rec := base
		rec.ID = id
		rec.Title = id
		return rec
	}
	live := makeRecord("live")
	archived := makeRecord("arch")
	destroyed := makeRecord("gone")
	for _, rec := range []*core.SessionRecord{&live, &archived, &destroyed} {
		if err := store.SaveSession(rec); err != nil {
			t.Fatal(err)
		}
	}
	state := testRuntimeState(t)
	loaded, err := store.LoadActivityState()
	if err != nil {
		t.Fatal(err)
	}
	state.activity.publish(loaded)
	seed := func(sessionID, replyID string) {
		t.Helper()
		if _, err := state.editActivity(nil, func(after *store.ActivityState) error {
			if after.DismissedReplies[sessionID] == nil {
				after.DismissedReplies[sessionID] = map[string]struct{}{}
			}
			after.DismissedReplies[sessionID][replyID] = struct{}{}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	seed(live.ID, "r-live")
	seed(archived.ID, "r-arch")
	seed(destroyed.ID, "r-gone")

	// A stale queued snapshot omitting live (or marking it archived), and even
	// a final snapshot racing live's creation/unarchive, must preserve live's
	// tombstone while live exists unarchived in the committed store.
	var stalePending wiretypes.RuntimeProjection
	stalePending.Records.Insert(live.ID, core.SessionRecord{ID: live.ID, Archived: true})
	var racingFinal wiretypes.RuntimeProjection
	racingFinal.Records.Insert(archived.ID, archived)
	racingFinal.Records.Insert(destroyed.ID, destroyed)
	if _, err := state.updateActivity(&racingFinal, state.activity.current.Load().feed, 0, stalePending); err != nil {
		t.Fatal(err)
	}
	if _, ok := state.activity.current.Load().state.DismissedReplies[live.ID]["r-live"]; !ok {
		t.Fatal("stale or racing snapshot pruned live session dismissal")
	}

	// Archiving arch and destroying gone in SQLite prunes both from memory on
	// the next Activity reconciliation, while leaving live intact.
	archived.Archived = true
	if err := store.SaveSession(&archived); err != nil {
		t.Fatal(err)
	}
	if err := store.DeleteSession(destroyed.ID); err != nil {
		t.Fatal(err)
	}
	var current wiretypes.RuntimeProjection
	current.Records.Insert(live.ID, live)
	current.Records.Insert(archived.ID, archived)
	if _, err := state.updateActivity(&current, state.activity.current.Load().feed, 0); err != nil {
		t.Fatal(err)
	}
	got := state.activity.current.Load().state.DismissedReplies
	if _, ok := got[live.ID]["r-live"]; !ok {
		t.Fatalf("live dismissal dropped: %+v", got)
	}
	if _, ok := got[archived.ID]; ok {
		t.Fatalf("archived dismissal retained in memory: %+v", got)
	}
	if _, ok := got[destroyed.ID]; ok {
		t.Fatalf("destroyed dismissal retained in memory: %+v", got)
	}
	reloaded, err := store.LoadActivityState()
	if err != nil {
		t.Fatal(err)
	}
	if len(reloaded.DismissedReplies) != 1 {
		t.Fatalf("reloaded dismissed replies: %+v", reloaded.DismissedReplies)
	}
}

func TestActivityDismissedEvictedAnswerIsCollected(t *testing.T) {
	entry := core.ActivityFeedEntry{Kind: core.ActivityCompletion, SessionID: "s", Seq: 1, Completion: &core.NotificationStackEntry{CompletedOrdinal: 1, Message: core.EntryMessageFound{Value: "r"}, Relevance: &core.TurnRelevance{Answer: true}}}
	key := activityKey(entry)
	s := store.ActivityState{Rows: map[string]store.ActivityRow{key: {ActivityFeedEntry: entry, State: store.ActivityEvicted}}, Cutoffs: map[string]uint64{}, DismissedReplies: map[string]map[string]struct{}{"s": {"r": {}}}}
	advanceActivity(&s, 1)
	if len(s.Rows) != 0 {
		t.Fatalf("dismissed evicted answer retained: %+v", s.Rows)
	}
}

func TestParkedRootActivityReplay(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	const id = "session-1"
	record := runtimeTestSession(id, core.DefaultWorkspaceID, core.SessionStateParked)
	if err := store.SaveSession(&record); err != nil {
		t.Fatal(err)
	}
	restart := func() *RuntimeState {
		state := testRuntimeStateLoadingTheStore(t)
		feedInstallConfig(state, runtimeTestConfig())
		rows, err := store.LoadActivityState()
		if err != nil {
			t.Fatal(err)
		}
		if err := state.initActivity("", rows); err != nil {
			t.Fatal(err)
		}
		return state
	}
	state := restart()
	view := readyStartupView()
	view.Snapshot.Operational.Mut().NotificationStack.Entries = []core.NotificationStackEntry{{CompletedOrdinal: 7, Kind: core.NotificationKindImportant, Message: core.EntryMessageFound{Value: "r"}, Relevance: &core.TurnRelevance{Answer: true}}}
	wake := func() {
		feedEditSessions(state, func(sessions *core.SnapshotMap[string, core.SessionRecord]) {
			sessions.GetMut(id).State = core.SessionStateRunning
		})
		feedWithOwner(state, func(owner *runtimeStateOwner) { owner.installRelaySessions(attnIDs(id)); owner.publishView(id, view) })
	}
	check := func(important, answer bool) {
		t.Helper()
		p, err := state.runtimePublication()
		if err != nil {
			t.Fatal(err)
		}
		card := p.Metadata.NotificationCards.GetShared(id)
		attention, ok := p.Metadata.SessionAttention.Get(id)
		if !ok || (attention == core.SessionAttentionImportant) != important || (card != nil) != important {
			t.Fatalf("important=%v, attention=%v card=%+v", important, attention, card)
		}
		if (len(p.PriorityNotifications.Items) == 1) != answer || answer && !p.PriorityNotifications.Items[0].Actions.QuickReply {
			t.Fatalf("answer=%v notifications=%+v", answer, p.PriorityNotifications)
		}
		for _, event := range liveActivity(&p) {
			if event.Kind == core.ActivityCompletion && p.Records.GetShared(id).State == core.SessionStateParked {
				t.Fatal("parked badge became a live completion")
			}
		}
	}
	wake()
	live, err := state.runtimePublication()
	if err != nil {
		t.Fatal(err)
	}
	feedEditSessions(state, func(sessions *core.SnapshotMap[string, core.SessionRecord]) {
		sessions.GetMut(id).State = core.SessionStateParked
	})
	feedWithOwner(state, func(owner *runtimeStateOwner) { owner.installRelaySessions(nil) })
	check(false, false)
	// A writer publication alone must update the parked badge.
	if _, err := state.updateActivity(&live, nil, 0); err != nil {
		t.Fatal(err)
	}
	check(true, true)
	state = restart()
	check(true, true)
	wake()
	check(true, true)
	state = restart()
	if err := state.dismissPriorityFollowUp(t.Context(), id, core.PriorityReplyItemID(id, "r")); err != nil {
		t.Fatal(err)
	}
	check(true, false)
	state = restart()
	wake()
	check(true, false)
	state = restart()
	check(true, false)
	if _, err := state.MarkActivityRead(t.Context(), 1, ""); err != nil {
		t.Fatal(err)
	}
	check(false, false)
	state = restart()
	check(false, false)
	wake()
	check(false, false)
	if _, err := state.flushActivity(); err != nil {
		t.Fatal(err)
	}
	if feed := state.activity.current.Load().feed; len(feed.Entries) != 1 || len(feed.Answers) != 0 || feed.ReadThroughSeq != 1 {
		t.Fatalf("replayed a read or dismissed item: %+v", feed)
	}
}

// A person who dismisses a launch failure in one browser dismisses it for every
// browser, including one opened later; `mj wait` still reports the failure.
func TestDismissedLaunchFailureLeavesTheBrowserSnapshotButNotTheWait(t *testing.T) {
	isolateTestStore(t)
	ctx := t.Context()
	record := runtimeTestSession("failed-launch", core.DefaultWorkspaceID, core.SessionStateStopped)
	// The session stays in what a controller reload loads, as a stopped session
	// of a failed launch does.
	load := func() (controller.Controller, error) {
		sessions := core.NewStateState()
		sessions.Sessions.Insert(record.ID, record)
		sessions.EnvironmentOwners.Insert(record.ID, record.ID)
		return controller.Controller{Config: core.DefaultConfig(), State: sessions}, nil
	}
	loaded, err := load()
	if err != nil {
		t.Fatal(err)
	}
	remote, err := sessionruntime.SpawnRemoteSessionManager(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(remote.Shutdown.Close)
	gate := remote.Control.SessionGate
	upgrades := WorkerUpgradeCoordinatorSpawn(remote.Control, gate)
	state := runtimeStateNewWithControllerLoader(remote.Control, loaded, gate, upgrades.Observer(), load)
	t.Cleanup(func() {
		if err := state.ReviewHost().Shutdown(context.Background()); err != nil {
			t.Errorf("shut down the review host: %v", err)
		}
	})
	reason := "worker bootstrap failed"
	state.recordBrowserAction(&record.ID, &reason, &server.ViewerLaunchFailure{
		ID: "launch-ref", WorkspaceID: record.WorkspaceID, SessionID: &record.ID, Error: &reason,
	})
	api := startTestHTTPAPI(t, state)
	defer api.Stop(t)

	shown := func() []string {
		t.Helper()
		snapshot, err := client.HttpGetJSON[struct {
			LaunchFailures []struct {
				ID string `json:"id"`
			} `json:"launch_failures"`
		}](ctx, api.HTTP, "/api/v1/snapshot")
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, failure := range snapshot.LaunchFailures {
			ids = append(ids, failure.ID)
		}
		return ids
	}
	waited := func() string {
		t.Helper()
		response, err := client.HttpPostJSON[server.WaitResponse](ctx, api.HTTP, "/api/v1/sessions/"+record.ID+"/wait", map[string]any{"timeout_secs": 5})
		if err != nil {
			t.Fatal(err)
		}
		if response.Message == nil {
			return ""
		}
		return *response.Message
	}
	if got := shown(); len(got) != 1 || got[0] != "launch-ref" {
		t.Fatalf("launch failures shown before dismissal = %v", got)
	}
	if got := waited(); !strings.Contains(got, reason) {
		t.Fatalf("wait before dismissal = %q, want the launch failure %q", got, reason)
	}

	dismiss := map[string]any{"action": "dismiss-launch-failure", "id": "launch-ref"}
	// Dismissing twice, or a failure the ring already evicted, is not an error.
	for range 2 {
		if err := api.HTTP.PostJSONNoContent(ctx, "/api/v1/actions", dismiss); err != nil {
			t.Fatalf("dismiss launch failure: %v", err)
		}
	}
	if err := api.HTTP.PostJSONNoContent(ctx, "/api/v1/actions", map[string]any{"action": "dismiss-launch-failure", "id": "evicted"}); err != nil {
		t.Fatalf("dismiss an unknown launch failure: %v", err)
	}
	// The browser views follow the published revision, so a new browser sees
	// the dismissal as soon as they catch up.
	eventually(t, "a new browser no longer shows the dismissed launch failure", func() bool { return len(shown()) == 0 })
	if got := waited(); !strings.Contains(got, reason) {
		t.Fatalf("wait after dismissal = %q, want the launch failure %q", got, reason)
	}
}

func TestActivityFlushSkipsUnrelatedChanges(t *testing.T) {
	var r RuntimeState
	p := attnRuntime()
	s := &store.ActivityState{Rows: map[string]store.ActivityRow{}, Cutoffs: map[string]uint64{}, DismissedReplies: map[string]map[string]struct{}{"dismissed": {"reply": {}}}}
	p.Records.Insert("dismissed", runtimeTestSession("dismissed", "default", core.SessionStateRunning))
	event := core.ActivityFeedEntry{Kind: core.ActivityDecision, SessionID: "parent", DecisionID: "decision"}
	s.Rows[activityKey(event)] = store.ActivityRow{ActivityFeedEntry: event, State: store.ActivityRetained}
	r.activity.publish(s)
	flush := func() {
		t.Helper()
		h := r.feed.Lock()
		h.full = p
		h.lastActivityFeed = r.activity.current.Load().feed
		r.feed.Unlock()
		if ok, err := r.flushActivity(); !ok || err != nil {
			t.Fatalf("flush: %v, %v", ok, err)
		}
	}
	flush()
	c := r.activity.reconciled
	flush()
	p.Records.GetMut("child").Archived = true
	p.Sessions.Remove("child")
	flush()
	// Streamed output changes a tracked session's transcript and nothing else.
	streamed := core.MaterializedSessionEmpty("parent")
	p.Transcripts.Insert("parent", attnTail(&streamed, 0))
	flush()
	if c == nil || r.activity.reconciled != c {
		t.Fatal("unrelated changes repeated reconciliation")
	}
	for name, change := range map[string]func(*wiretypes.RuntimeProjection){
		"record":  func(q *wiretypes.RuntimeProjection) { q.Records.Remove("parent") },
		"session": func(q *wiretypes.RuntimeProjection) { q.Sessions.Remove("parent") },
		"move":    func(q *wiretypes.RuntimeProjection) { q.Moves.Insert("parent", core.MoveOperation{}) },
		"open":    func(q *wiretypes.RuntimeProjection) { q.ActivityOpenCards.Insert("decision", core.DecisionCard{}) },
		"work": func(q *wiretypes.RuntimeProjection) {
			q.ActivityWork = map[string]core.WorkCompleteNotice{"parent": {}}
		},
		"lifecycle": func(q *wiretypes.RuntimeProjection) {
			q.Metadata.Lifecycles = []wiretypes.RuntimeLifecycleView{{SessionID: "parent"}}
		},
		"live": func(q *wiretypes.RuntimeProjection) {
			q.ActivityForms = []core.ActivityFeedEntry{{Kind: core.ActivityForm, SessionID: "parent"}}
		},
		"native":    func(q *wiretypes.RuntimeProjection) { q.ActivityNativeSeq++ },
		"decision":  func(q *wiretypes.RuntimeProjection) { q.ActivityDecisionSeq++ },
		"dismissed": func(q *wiretypes.RuntimeProjection) { q.Records.Remove("dismissed") },
	} {
		q := p
		change(&q)
		if c.unchanged(r.activity.current.Load(), &q, 0, liveActivity(&q)) {
			t.Errorf("skipped %s change", name)
		}
	}
	p.Sessions.Remove("parent")
	flush()
	if r.activity.reconciled == c {
		t.Fatal("tracked session change skipped reconciliation")
	}
	r.activity.publish(s)
	if r.activity.reconciled != nil {
		t.Fatal("publication retained stale reconciliation")
	}
}

func TestReconcileLiveActivityPreservesIndexedCompletion(t *testing.T) {
	p := attnRuntime()
	cards := core.NewSnapshotMap[string, wiretypes.NotificationCard]()
	cards.Insert("parent", wiretypes.NotificationCard{Entries: []core.NotificationStackEntry{{CompletedOrdinal: 12, Message: core.EntryMessageNone{}}}})
	p.Metadata.NotificationCards = &cards
	var idx liveActivityIndex
	idx.update(&p)
	live := idx.cachedEvents
	if len(live) != 1 || live[0].Completion == nil {
		t.Fatalf("expected one indexed completion, got %+v", live)
	}
	input := live[0].Completion
	prior := live[0]
	located := *input
	located.Message = core.EntryMessageFound{Value: "reply"}
	prior.Completion = &located
	prior.Seq = 1
	key := activityKey(prior)
	s := store.ActivityState{Rows: map[string]store.ActivityRow{key: {ActivityFeedEntry: prior, State: store.ActivityRetained}}, HighWaterSeq: 1, Cutoffs: map[string]uint64{}}
	reconcileLiveActivity(&s, &p, live, nil)
	if got := s.Rows[key].Completion; got == nil || got.Message != located.Message {
		t.Fatalf("lost located reply: %+v", got)
	}
	if _, ok := input.Message.(core.EntryMessageNone); !ok || live[0].Completion != input || idx.bySession["parent"][0].Completion != input {
		t.Fatal("reconciliation changed the indexed completion")
	}
}
