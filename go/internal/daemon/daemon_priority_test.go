package daemon

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

func TestPriorityActionSubjects(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	record := runtimeTestSession("priority-session", core.DefaultWorkspaceID, core.SessionStateRunning)
	initial := core.NewStateState()
	initial.Sessions.Insert(record.ID, record)
	initial.EnvironmentOwners.Insert(record.ID, record.ID)
	state := testRuntimeStateHolding(t, initial)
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
		if _, err := state.priorityAction(t.Context(), core.PriorityActionRequest{SessionID: record.ID, ItemID: item, Action: kind, EpisodeID: episode}); err != nil {
			t.Fatal(err)
		}
	}
	open("ep1", "agent:one")
	id := core.PriorityReplyItemID(record.ID, "agent:one")
	api := startTestDashboardHTTPAPI(t, state)
	defer api.Stop(t)
	verify := func(req core.PriorityActionRequest) {
		t.Helper()
		result, err := api.HTTP.PriorityAction(t.Context(), req)
		if err != nil {
			t.Fatal(err)
		}
		history := state.feed.Lock()
		matches := result.Incarnation != "" && result.Incarnation == history.incarnation && result.DecisionsRevision == history.full.PriorityDecisions.Revision && result.ActivityRevision == history.full.PriorityActivity.Revision
		state.feed.Unlock()
		if !matches {
			t.Fatalf("marker: %+v", result)
		}
		replay, err := api.HTTP.PriorityAction(t.Context(), req)
		if err != nil || replay != result {
			t.Fatalf("replay: %+v, want %+v: %v", replay, result, err)
		}
	}
	verify(core.PriorityActionRequest{SessionID: record.ID, ItemID: id, Action: core.PriorityActionAcknowledgeWork, EpisodeID: "ep1"})
	if len(state.activity.current.Load().feed.Answers) != 2 {
		t.Fatal("acknowledging work dismissed answer")
	}
	open("ep1", "agent:one")
	verify(core.PriorityActionRequest{SessionID: record.ID, ItemID: id, Action: core.PriorityActionDismiss})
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
	if _, err = state.priorityAction(t.Context(), core.PriorityActionRequest{SessionID: record.ID, ItemID: id, Action: core.PriorityActionAcknowledgeWork}); err == nil {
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

func TestPriorityDecisionsOmitsHeadlineWhileActivityAndStreamPreserveFullText(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	workspace, err := store.CreateWorkspace("priority-headlines")
	if err != nil {
		t.Fatal(err)
	}
	lead := runtimeTestSession("priority-headlines", workspace.ID, core.SessionStateRunning)
	if err = store.SaveSession(&lead); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	saved, err := store.LoadActivityState()
	if err != nil {
		t.Fatal(err)
	}
	state.activity.publish(saved)
	api := startTestDashboardHTTPAPI(t, state)
	defer api.Stop(t)
	first, err := api.HTTP.DashboardStartup(t.Context(), "terminal", workspace.ID)
	if err != nil {
		t.Fatal(err)
	}
	headline := strings.Repeat("x", 128*1024)
	for i := 0; i < 65; i++ {
		_, err = state.ProposeDecision(t.Context(), store.ProposeDecisionInput{SessionID: lead.ID, RequestID: fmt.Sprintf("card-%d", i), Proposal: core.DecisionProposalInput{Headline: headline, Options: []core.DecisionOption{{ID: "a", Label: "A"}}}})
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := state.drainActivity(); err != nil {
		t.Fatal(err)
	}
	frame, err := api.HTTP.RuntimeChanges(t.Context(), &first.Runtime.Cursor, false)
	if err != nil {
		t.Fatal(err)
	}

	if frame.Kind == wiretypes.RuntimeFrameResetRequired {
		frame, err = api.HTTP.RuntimeChanges(t.Context(), nil, false)
		if err != nil {
			t.Fatal(err)
		}
	}
	var priority *core.PriorityActivity
	var legacy *core.ActivityFeed
	if frame.Kind == wiretypes.RuntimeFrameSnapshot && frame.Projection != nil {
		priority = frame.Projection.PriorityActivity
		legacy = frame.Projection.ActivityFeed
	} else if frame.Kind == wiretypes.RuntimeFrameDelta && frame.Changes != nil {
		priority = frame.Changes.PriorityActivity
		legacy = frame.Changes.ActivityFeed
	} else {
		t.Fatalf("unexpected runtime frame: %v", frame.Kind)
	}
	verifyActivity := func(a *core.PriorityActivity, f *core.ActivityFeed) {
		t.Helper()
		if a == nil || f == nil {
			t.Fatal("missing activity views")
		}
		var decisions, legacyDecisions int
		for _, item := range a.Items {
			if item.Kind == core.PriorityKindDecision {
				decisions++
				if item.Headline != headline {
					t.Fatal("Priority Activity lost headline")
				}
			}
		}
		for _, item := range f.Entries {
			if item.Kind == core.ActivityDecision {
				legacyDecisions++
				if item.Headline != headline {
					t.Fatal("legacy Activity lost headline")
				}
			}
		}
		if decisions != 65 || legacyDecisions != 65 {
			t.Fatalf("decision counts: %d %d", decisions, legacyDecisions)
		}
	}
	verifyActivity(priority, legacy)
	startup, err := api.HTTP.DashboardStartup(t.Context(), "terminal", workspace.ID)
	if err != nil {
		t.Fatal(err)
	}
	d := startup.Runtime.Projection.PriorityDecisions
	if d == nil || d.Count != 65 {
		t.Fatalf("decisions: %+v", d)
	}
	encoded, err := json.Marshal(d)
	if err != nil || len(encoded) >= core.MaxFrameBytes/100 {
		t.Fatalf("decisions size %d: %v", len(encoded), err)
	}
	for _, item := range d.Items {
		if item.Headline != "" {
			t.Fatal("decision contains headline")
		}
	}
	verifyActivity(startup.Runtime.Projection.PriorityActivity, startup.Runtime.Projection.ActivityFeed)

	count := 0
	reset, err := api.HTTP.StreamDecisionCards(t.Context(), nil, startup.Runtime.Cursor, func(c wiretypes.KeyChange[core.DecisionCard]) error {
		if c.Value == nil || c.Value.Headline != headline {
			return fmt.Errorf("truncated card")
		}
		count++
		return nil
	})
	if err != nil || reset || count != 65 {
		t.Fatalf("stream count=%d reset=%v err=%v", count, reset, err)
	}
}

func TestPriorityFormReuseSameTimeAfterRestart(t *testing.T) {
	for _, native := range []bool{false, true} {
		t.Run(fmt.Sprint(native), func(t *testing.T) {
			if !isolatedTestStore(t, daemonTestsModule) {
				return
			}
			state := testRuntimeState(t)
			p := attnRuntime()
			saved, err := store.LoadActivityState()
			if err != nil {
				t.Fatal(err)
			}
			state.activity.publish(saved)
			request := attnRequest("reused", "prompt")
			view := nativeAgentTestView("child-native", 1, 1)
			view.Agent.OwnerSessionID = "parent"
			view.Agent.State = core.NativeAgentStateRunning
			var committed store.CommittedState
			set := func(seq uint64) {
				if native {
					if seq > 1 {
						empty := []core.ElicitationRequest{}
						view.ApplyActivity(7, &empty)
					}
					requests := []core.ElicitationRequest{request}
					view.ApplyActivity(7, &requests)
					p.NativeAgents.Insert(view.Agent.ViewID(), core.NativeAgentSummaryOf(&view))
				} else {
					materialized := core.MaterializedSessionEmpty("parent")
					materialized.PendingElicitations = []core.ElicitationRequest{request}
					p.Transcripts.Insert("parent", attnTail(&materialized, 0))
					committed.Turns.Insert("parent", store.CommittedTurn{PendingFormTimes: map[string]int64{"reused": 7}, PendingFormSeqs: map[string]uint64{"reused": seq}})
				}
				with := attnWithTestVerdicts(&p)
				projected := projectStates(&with, attnIDs("parent"), &committed)
				p.ActivityForms = projected.forms
				p.LiveFormSessions = core.SnapshotMap[string, struct{}]{}
				for id, live := range projected.liveFormSessions {
					if live {
						p.LiveFormSessions.Insert(id, struct{}{})
					}
				}
			}
			show := func() (*core.PriorityDecisions, *core.PriorityActivity) {
				t.Helper()
				p.ActivityFeed = state.activity.current.Load().feed
				feed, err := state.updateActivity(&p, 0)
				if err != nil {
					t.Fatal(err)
				}
				p.ActivityFeed = feed
				h := runtimeHistory{incarnation: "test"}
				h.projectPriority(&p)
				return p.PriorityDecisions, p.PriorityActivity
			}
			set(1)
			d, a := show()
			if d.Count != 1 || len(a.Items) != 1 {
				t.Fatalf("initial: %+v %+v", d, a)
			}
			firstD, firstA := d.Items[0].ID, a.Items[0].ID
			saved, err = store.LoadActivityState()
			if err != nil {
				t.Fatal(err)
			}
			state.activity.publish(saved)
			set(2)
			d, a = show()
			if d.Count != 1 || d.Items[0].ID == firstD || len(a.Items) != 2 || a.Items[0].ID != firstA || !a.Items[0].Historical || a.Items[1].ID == firstA || a.Items[1].Historical {
				t.Fatalf("reused: %+v %+v", d, a)
			}
		})
	}
}

func TestPriorityTailRevisionCache(t *testing.T) {
	h := runtimeHistory{incarnation: "i"}
	var p wiretypes.RuntimeProjection
	p.Records.Insert("s", core.SessionRecord{ID: "s", State: core.SessionStateRunning})
	p.Records.Insert("unreferenced", core.SessionRecord{ID: "unreferenced", State: core.SessionStateRunning})
	var tail, unused wiretypes.SessionTail
	value := uint64(10)
	item := &core.TranscriptItem{StableID: "reply", Position: 1, LatestContentEventOrdinal: &value}
	key := wiretypes.TailKey{Position: 1, StableID: "reply"}.MapKey()
	tail.Items.Insert(key, item)
	for i := 0; i < 512; i++ {
		unused.Items.Insert(wiretypes.TailKey{Position: uint64(i), StableID: fmt.Sprint(i)}.MapKey(), &core.TranscriptItem{StableID: fmt.Sprint(i)})
	}
	p.Transcripts.Insert("s", tail)
	p.Transcripts.Insert("unreferenced", unused)
	p.ActivityFeed = &core.ActivityFeed{Entries: []core.ActivityFeedEntry{{SessionID: "s", Seq: 1, Kind: core.ActivityCompletion, Completion: &core.NotificationStackEntry{CompletedOrdinal: 1, Message: core.EntryMessageFound{Value: "reply"}}}}}
	check := func(want uint64) {
		t.Helper()
		h.projectPriority(&p)
		if got := p.PriorityActivity.Items[0].Message.Revision; got != want {
			t.Fatalf("revision=%d want %d", got, want)
		}
	}
	check(10)
	if _, ok := h.priorityTailRevs["unreferenced"]; ok {
		t.Fatal("cached unreferenced transcript")
	}
	cached := h.priorityTailRevs["s"].revs
	check(10)
	cached["sentinel"] = 1
	if h.priorityTailRevs["s"].revs["sentinel"] != 1 {
		t.Fatal("unchanged cache replaced")
	}
	delete(cached, "sentinel")
	next := uint64(20)
	updated := *item
	updated.LatestContentEventOrdinal = &next
	tail.Items.Insert(key, &updated)
	p.Transcripts.Insert("s", tail)
	check(20)
	tail.Items.Remove(key)
	moved := updated
	moved.Position = 2
	movedKey := wiretypes.TailKey{Position: 2, StableID: "reply"}.MapKey()
	tail.Items.Insert(movedKey, &moved)
	p.Transcripts.Insert("s", tail)
	check(20)
	tail.Items.Remove(movedKey)
	p.Transcripts.Insert("s", tail)
	check(0)
	p.ActivityFeed = nil
	h.projectPriority(&p)
	if len(h.priorityTailRevs) != 0 {
		t.Fatal("unreferenced cache retained")
	}
}

func TestPriorityActivityVisibilityImmediate(t *testing.T) {
	h := runtimeHistory{incarnation: "i"}
	var p wiretypes.RuntimeProjection
	record := core.SessionRecord{ID: "s", State: core.SessionStateRunning}
	p.Records.Insert("s", record)
	p.ActivityFeed = &core.ActivityFeed{Entries: []core.ActivityFeedEntry{{Seq: 1, SessionID: "s", Kind: core.ActivityFailure}, {Seq: 2, SessionID: "s", Kind: core.ActivityDecision, DecisionID: "check", ReviewCheckin: true}, {Seq: 3, SessionID: "s", Kind: core.ActivityResponse, DecisionID: "check", ReviewCheckin: true}, {Seq: 4, SessionID: "s", Kind: core.ActivityLaunch, LaunchID: "l"}, {Seq: 5, Kind: core.ActivityLaunch, LaunchID: "orphan"}}, HighWaterSeq: 5}
	h.projectPriority(&p)
	h.full = p
	record.NotificationsIgnored = true
	p.Records.Insert("s", record)
	h.projectPriority(&p)
	if len(p.PriorityActivity.Items) != 3 || p.PriorityActivity.UnreadCount != 2 {
		t.Fatalf("muted: %+v", p.PriorityActivity)
	}
	h.full = p
	record.Archived = true
	p.Records.Insert("s", record)
	h.projectPriority(&p)
	if len(p.PriorityActivity.Items) != 1 || p.PriorityActivity.Items[0].ID != "launch:orphan" || p.PriorityActivity.UnreadCount != 0 {
		t.Fatalf("archived: %+v", p.PriorityActivity)
	}
}

func TestPriorityFormEligibility(t *testing.T) {
	for _, tc := range []struct {
		name   string
		modify func(*wiretypes.RuntimeProjection)
		card   bool
	}{
		{"checkpoint", func(p *wiretypes.RuntimeProjection) {
			p.Records.GetMut("parent").State = core.SessionStateCheckpointing
		}, false},
		{"checkpoint-card", func(p *wiretypes.RuntimeProjection) {
			p.Records.GetMut("parent").State = core.SessionStateCheckpointing
		}, true},
		{"move", func(p *wiretypes.RuntimeProjection) {
			p.Moves.Insert("parent", core.MoveOperation{Phase: core.MovePhaseCapturing})
		}, false},
		{"lifecycle", func(p *wiretypes.RuntimeProjection) {
			p.Metadata.Lifecycles = []wiretypes.RuntimeLifecycleView{feedResumeLifecycle("parent")}
		}, false},
		{"failed", func(p *wiretypes.RuntimeProjection) { p.Records.GetMut("parent").State = core.SessionStateError }, false},
		{"failed-review", func(p *wiretypes.RuntimeProjection) {
			p.Metadata.Reviews = []wiretypes.RuntimeReviewView{attnReview("parent", core.TurnReviewPhaseVerdict{Verdict: core.ReviewVerdictFailed{Reason: "failed"}})}
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var prev wiretypes.RuntimeProjection
			p := attnRuntime()
			m := core.MaterializedSessionEmpty("parent")
			m.PendingElicitations = []core.ElicitationRequest{attnRequest("q", "prompt")}
			p.Transcripts.Insert("parent", attnTail(&m, 0))
			if tc.card {
				card := core.DecisionCard{SessionID: "parent", DecisionID: "d"}
				p.DecisionCards.Insert("d", card)
				p.ActivityOpenCards.Insert("d", card)
			}
			tc.modify(&p)
			attnUpdate(&prev, &p)
			h := runtimeHistory{incarnation: "i"}
			h.projectPriority(&p)
			if tc.card {
				if p.PriorityDecisions.Count != 1 || p.PriorityDecisions.Items[0].Kind != core.PriorityKindDecision {
					t.Fatalf("card: %+v", p.PriorityDecisions)
				}
			} else if p.PriorityDecisions.Count != 0 {
				t.Fatalf("ineligible form: %+v", p.PriorityDecisions)
			}
		})
	}
}

func TestPriorityLiveFormSurvivesUnrelatedUpdate(t *testing.T) {
	var prev wiretypes.RuntimeProjection
	p := attnRuntime()
	m := core.MaterializedSessionEmpty("parent")
	m.PendingElicitations = []core.ElicitationRequest{attnRequest("q", "prompt")}
	p.Transcripts.Insert("parent", attnTail(&m, 0))
	attnUpdate(&prev, &p)
	if !p.LiveFormSessions.ContainsKey("parent") {
		t.Fatal("missing live form")
	}
	prev = p
	p.Records.GetMut("child").Title = "changed"
	attnUpdate(&prev, &p)
	h := runtimeHistory{incarnation: "i"}
	h.projectPriority(&p)
	if p.PriorityDecisions.Count != 1 || p.PriorityDecisions.Items[0].Kind != core.PriorityKindElicitation {
		t.Fatalf("lost form: %+v", p.PriorityDecisions)
	}
}

func TestPriorityUnreachableNativeOwnerHasNoLiveForm(t *testing.T) {
	for _, routed := range []bool{false, true} {
		t.Run(fmt.Sprint(routed), func(t *testing.T) {
			var prev wiretypes.RuntimeProjection
			p := attnRuntime()
			owner := "parent"
			if routed {
				owner = "child"
				p.Subagents.Insert("child", attnSubagent("child", "parent"))
				p.Records.GetMut("child").NotificationsIgnored = true
			}
			request := "q"
			agent := core.NativeAgent{OwnerSessionID: owner, SessionID: "native", State: core.NativeAgentStateRunning}
			p.NativeAgents.Insert(agent.ViewID(), core.NativeAgentSummary{Agent: agent, GenerationOrdinal: 1, PendingInput: true, PendingInputRequestID: &request})
			view := p.Sessions.GetMut(owner)
			view.Connected = false
			view.Error = &wiretypes.ViewError{Kind: wiretypes.ViewErrorKindUnreachable, Message: "offline"}
			attnUpdate(&prev, &p)
			if len(p.ActivityForms) != 1 {
				t.Fatalf("expected retained form: %+v", p.ActivityForms)
			}
			if routed && p.ActivityForms[0].SessionID != "parent" {
				t.Fatalf("wrong route: %+v", p.ActivityForms)
			}
			h := runtimeHistory{incarnation: "i"}
			h.projectPriority(&p)
			if p.PriorityDecisions.Count != 0 {
				t.Fatalf("unreachable form: %+v", p.PriorityDecisions)
			}
		})
	}
}
