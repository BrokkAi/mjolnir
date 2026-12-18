package daemon

import (
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

func TestPriorityActionSubjects(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	state := testRuntimeState(t)
	record := runtimeTestSession("priority-session", core.DefaultWorkspaceID, core.SessionStateRunning)
	insertTestSession(state, record)
	if err := store.SaveSession(&record); err != nil {
		t.Fatal(err)
	}
	saved, err := store.LoadActivityState()
	if err != nil {
		t.Fatal(err)
	}
	state.activity.publish(saved)
	p := wiretypes.RuntimeProjection{}
	p.Records.Insert(record.ID, record)
	cards := core.NewSnapshotMap[string, wiretypes.NotificationCard]()
	cards.Insert(record.ID, wiretypes.NotificationCard{Entries: []core.NotificationStackEntry{
		{CompletedOrdinal: 1, Kind: core.NotificationKindImportant, Message: core.EntryMessageFound{Value: "agent:one"}, Relevance: &core.TurnRelevance{Answer: true}},
		{CompletedOrdinal: 2, Kind: core.NotificationKindImportant, Message: core.EntryMessageNone{}, Relevance: &core.TurnRelevance{Answer: true}},
	}})
	p.Metadata.NotificationCards = &cards
	p.ActivityFeed = state.activity.current.Load().feed
	if _, err = state.updateActivity(&p, 0); err != nil {
		t.Fatal(err)
	}
	open := func(ep, reply string) {
		t.Helper()
		_, err := store.ApplyWorkCompleteTransitions([]store.WorkCompleteMutation{{Row: store.WorkCompleteRow{SessionID: record.ID, State: store.WorkCompleteStateOpen, EpisodeID: ep, ReplyID: reply}}})
		if err != nil {
			t.Fatal(err)
		}
	}
	action := func(kind core.PriorityActionKind, item, episode string) {
		t.Helper()
		if err := state.priorityAction(t.Context(), core.PriorityActionRequest{SessionID: record.ID, ItemID: item, Action: kind, EpisodeID: episode}); err != nil {
			t.Fatal(err)
		}
	}
	open("ep1", "agent:one")
	id := core.PriorityReplyItemID(record.ID, "agent:one")
	action(core.PriorityActionAcknowledgeWork, id, "ep1")
	if len(state.activity.current.Load().feed.Answers) != 2 {
		t.Fatal("acknowledging work dismissed answer")
	}
	open("ep1", "agent:one")
	action(core.PriorityActionDismiss, id, "")
	rows, err := store.LoadWorkCompleteStates()
	if err != nil || rows[record.ID].State != store.WorkCompleteStateDismissed {
		t.Fatalf("matching work not dismissed: %+v %v", rows, err)
	}
	open("ep2", "agent:new")
	action(core.PriorityActionDismiss, id, "")
	rows, err = store.LoadWorkCompleteStates()
	if err != nil || rows[record.ID].State != store.WorkCompleteStateOpen {
		t.Fatalf("newer episode touched: %+v %v", rows, err)
	}
	if len(state.activity.current.Load().feed.Answers) != 1 {
		t.Fatal("reply answer not dismissed")
	}
	action(core.PriorityActionDismiss, core.PriorityAnswerOrdinalItemID(record.ID, 2), "")
	if len(state.activity.current.Load().feed.Answers) != 0 {
		t.Fatal("ordinal answer not dismissed")
	}
	action(core.PriorityActionDismiss, core.PriorityTurnItemID(record.ID, "old"), "")
	rows, err = store.LoadWorkCompleteStates()
	if err != nil || rows[record.ID].State != store.WorkCompleteStateOpen {
		t.Fatalf("old episode touched newer episode: %+v %v", rows, err)
	}
	action(core.PriorityActionDismiss, core.PriorityTurnItemID(record.ID, "ep2"), "")
	rows, err = store.LoadWorkCompleteStates()
	if err != nil || rows[record.ID].State != store.WorkCompleteStateDismissed {
		t.Fatalf("episode not dismissed: %+v %v", rows, err)
	}
	if err = state.priorityAction(t.Context(), core.PriorityActionRequest{SessionID: record.ID, ItemID: id, Action: core.PriorityActionAcknowledgeWork}); err == nil {
		t.Fatal("accepted missing episode")
	}
}

func TestPriorityProjectionIndependentRevisions(t *testing.T) {
	h := runtimeHistory{incarnation: "feed"}
	var p wiretypes.RuntimeProjection
	record := core.SessionRecord{ID: "s", State: core.SessionStateRunning}
	p.Records.Insert("s", record)
	notice := core.WorkCompleteNotice{EpisodeID: "ep", ReplyID: "reply", IdleSinceMs: 10}
	p.ActivityWork = map[string]core.WorkCompleteNotice{"s": notice}
	p.Verdicts.Insert("s", wiretypes.SessionVerdict{WorkComplete: &notice})
	p.ActivityFeed = &core.ActivityFeed{Entries: []core.ActivityFeedEntry{{Seq: 1, Kind: core.ActivityWorkComplete, SessionID: "s", EpisodeID: "ep", ReplyID: "reply", CreatedAtMs: 10}}, HighWaterSeq: 1}
	h.projectPriority(&p)
	before := p
	h.full = p
	h.projectPriority(&p)
	if p.PriorityDecisions != before.PriorityDecisions || p.PriorityActivity != before.PriorityActivity {
		t.Fatal("unchanged projection replaced pointers")
	}
	record.WorkCompleteIgnored = true
	p.Records.Insert("s", record)
	h.projectPriority(&p)
	if p.PriorityDecisions.Revision <= before.PriorityDecisions.Revision || p.PriorityActivity != before.PriorityActivity {
		t.Fatalf("ignore revisions: %+v %+v", p.PriorityDecisions, p.PriorityActivity)
	}
	delta := wiretypes.RuntimeDeltaBetween(&before, &p)
	if delta.PriorityDecisions == nil || delta.PriorityActivity != nil {
		t.Fatalf("delta: %+v", delta)
	}
	h.full = p
	prev := p
	feed := *p.ActivityFeed
	feed.ReadThroughSeq = 1
	p.ActivityFeed = &feed
	h.projectPriority(&p)
	if p.PriorityDecisions != prev.PriorityDecisions || p.PriorityActivity.Revision <= prev.PriorityActivity.Revision {
		t.Fatal("read changed wrong revision")
	}
}

func TestPriorityDecisionActivityRevisionOnCardResolution(t *testing.T) {
	h := runtimeHistory{incarnation: "i"}
	var p wiretypes.RuntimeProjection
	p.Records.Insert("s", core.SessionRecord{ID: "s", State: core.SessionStateRunning})
	p.ActivityOpenCards.Insert("d", core.DecisionCard{DecisionID: "d", SessionID: "s", Headline: "Question", CreatedAtMs: 1})
	p.ActivityFeed = &core.ActivityFeed{HighWaterSeq: 1, Entries: []core.ActivityFeedEntry{{Seq: 1, Kind: core.ActivityDecision, SessionID: "s", DecisionID: "d", Headline: "Question"}}}
	h.projectPriority(&p)
	h.full = p
	before := p
	p.ActivityOpenCards.Remove("d")
	h.projectPriority(&p)
	if p.PriorityActivity.Revision <= before.PriorityActivity.Revision || !p.PriorityActivity.Items[0].Historical || p.PriorityActivity.Items[0].Actions.OpenInDecisions {
		t.Fatalf("resolved activity: %+v", p.PriorityActivity)
	}
	if p.PriorityDecisions.Revision <= before.PriorityDecisions.Revision {
		t.Fatal("decision revision unchanged")
	}
	delta := wiretypes.RuntimeDeltaBetween(&before, &p)
	if delta.PriorityActivity == nil || delta.PriorityDecisions == nil {
		t.Fatalf("missing changed views: %+v", delta)
	}
}

func TestPriorityCaptureReusesUnchangedViews(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	state := testRuntimeState(t)
	if _, err := state.captureRuntime(); err != nil {
		t.Fatal(err)
	}
	history := state.feed.Lock()
	beforeD, beforeA := history.full.PriorityDecisions, history.full.PriorityActivity
	state.feed.Unlock()
	if beforeD == nil || beforeA == nil || beforeD.Incarnation == "" || beforeD.Incarnation != beforeA.Incarnation {
		t.Fatal("missing initial views")
	}
	state.publishRevision()
	if _, err := state.captureRuntime(); err != nil {
		t.Fatal(err)
	}
	history = state.feed.Lock()
	defer state.feed.Unlock()
	if history.full.PriorityDecisions != beforeD || history.full.PriorityActivity != beforeA {
		t.Fatal("unrelated tick replaced views")
	}
}

func TestPriorityKeepsCardDuringActiveMove(t *testing.T) {
	h := runtimeHistory{incarnation: "i"}
	var p wiretypes.RuntimeProjection
	p.Records.Insert("s", core.SessionRecord{ID: "s", State: core.SessionStateStopped})
	p.ActivityOpenCards.Insert("d", core.DecisionCard{DecisionID: "d", SessionID: "s"})
	p.Moves.Insert("s", core.MoveOperation{Phase: core.MovePhaseCapturing})
	h.projectPriority(&p)
	if p.PriorityDecisions.Count != 1 {
		t.Fatalf("active move hid card: %+v", p.PriorityDecisions)
	}
	// Retryable failed Move with retained checkpoint also keeps its preserved card visible,
	// while a Stopped Move's preserved ActivityWork does NOT get live QuickReply/Suspend in Activity.
	p.Moves.Insert("s", core.MoveOperation{Phase: core.MovePhaseFailed, Checkpoint: &core.CheckpointMetadata{ArchivePath: "/tmp/cp.tar"}})
	p.ActivityWork = map[string]core.WorkCompleteNotice{"s": {EpisodeID: "ep", ReplyID: "agent:r"}}
	p.ActivityFeed = &core.ActivityFeed{Entries: []core.ActivityFeedEntry{{Seq: 1, Kind: core.ActivityWorkComplete, SessionID: "s", EpisodeID: "ep", ReplyID: "agent:r"}}}
	h.full = p
	h.projectPriority(&p)
	if p.PriorityDecisions.Count != 1 {
		t.Fatalf("retryable move hid card: %+v", p.PriorityDecisions)
	}
	if len(p.PriorityActivity.Items) != 1 || !p.PriorityActivity.Items[0].Historical || p.PriorityActivity.Items[0].Actions.QuickReply || p.PriorityActivity.Items[0].Actions.Suspend {
		t.Fatalf("stopped move got live activity controls: %+v", p.PriorityActivity.Items)
	}
	p.Moves.Remove("s")
	h.full = p
	h.projectPriority(&p)
	if p.PriorityDecisions.Count != 0 {
		t.Fatalf("stopped session retained card: %+v", p.PriorityDecisions)
	}
}
