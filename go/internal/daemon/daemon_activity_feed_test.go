package daemon

import (
	"fmt"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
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
	if feed.HighWaterSeq != activityWindow+1 || len(feed.Entries) != activityWindow-1 || feed.Entries[0].DecisionID != "2" || s.EvictedThroughSeq != 1 {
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
	state.activity.publish(load())
	p.ActivityFeed = state.activity.current.Load().feed
	cards := core.NewSnapshotMap[string, wiretypes.NotificationCard]()
	for id := range p.Records.Keys() {
		cards.Insert(id, wiretypes.NotificationCard{Entries: []core.NotificationStackEntry{{CompletedOrdinal: 12, Kind: core.NotificationKindImportant, Message: core.EntryMessageFound{Value: "agent:" + id}}}})
	}
	p.Metadata.NotificationCards = &cards
	feed, err := state.updateActivity(&p, 0)
	if err != nil || len(feed.Entries) != 2 {
		t.Fatalf("capture: %+v, %v", feed, err)
	}
	p.ActivityFeed = feed
	p.Records.GetMut("parent").ViewedThroughEventOrdinal = 12
	if again, err := state.updateActivity(&p, 0); err != nil || again != feed {
		t.Fatalf("conversation changed Activity: %+v %v", again, err)
	}
	result, err := state.MarkActivityRead(t.Context(), feed.HighWaterSeq)
	if err != nil || result.ReadThroughSeq != 2 {
		t.Fatalf("read: %+v %v", result, err)
	}
	s := load()
	if s.Cutoffs["parent"] != 12 || s.Cutoffs["child"] != 12 || s.ReadThroughSeq != 2 {
		t.Fatalf("reopened state: %+v", s)
	}
	state.activity.publish(s)
	p.ActivityFeed = state.activity.current.Load().feed
	p.ActivityCutoffs = s.Cutoffs
	p.Metadata.NotificationCards = nil
	after, err := state.updateActivity(&p, 0)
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

func TestActivityFeedHiddenRequestsKeepIdentity(t *testing.T) {
	p := attnRuntime()
	m := core.MaterializedSessionEmpty("parent")
	m.PendingElicitations = []core.ElicitationRequest{attnRequest("a", "first"), attnRequest("b", "second")}
	p.Transcripts.Insert("parent", attnTail(&m, 0))
	p.ActivityOpenCards.Insert("hidden", core.DecisionCard{SessionID: "parent", DecisionID: "hidden"})
	for _, entry := range []core.ActivityFeedEntry{
		{Kind: core.ActivityDecision, SessionID: "parent", DecisionID: "hidden"},
		{Kind: core.ActivityForm, SessionID: "parent", Holder: "parent", RequestID: "a"},
	} {
		if activityResolved(&p, store.ActivityRow{ActivityFeedEntry: entry}) {
			t.Fatalf("hidden request resolved: %+v", entry)
		}
	}
}

func TestActivityFeedReusedSlots(t *testing.T) {
	p := attnRuntime()
	s := store.ActivityState{Rows: map[string]store.ActivityRow{}, Cutoffs: map[string]uint64{}}
	cards := core.NewSnapshotMap[string, wiretypes.NotificationCard]()
	p.Metadata.NotificationCards = &cards
	publish := func(raised int64, condition core.SessionAttention) {
		cards.Insert("parent", wiretypes.NotificationCard{Form: &wiretypes.CardForm{RequestID: "reused", RaisedAtMs: raised}})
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
	if s.HighWaterSeq != 4 || len(s.Rows) != 2 {
		t.Fatalf("replacements: %+v", s)
	}
	for _, r := range s.Rows {
		if r.Seq <= s.ReadThroughSeq || r.State != store.ActivityRetained {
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
	form := wiretypes.CardFormNative("a", 1, request, 10, "")
	row := store.ActivityRow{ActivityFeedEntry: core.ActivityFeedEntry{Kind: core.ActivityForm, SessionID: "parent", Holder: "parent", RequestID: form.RequestID}}
	if activityResolved(&p, row) {
		t.Fatal("still pending on a")
	}
	p.NativeAgents.GetMut("a").GenerationOrdinal++
	if !activityResolved(&p, row) {
		t.Fatal("new generation or sibling retained resolved form")
	}
}
