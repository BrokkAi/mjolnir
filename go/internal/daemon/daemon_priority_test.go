package daemon

import (
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

func TestPriorityActionSubjects(t *testing.T) {
	var priorityFeed *core.ActivityFeed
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
	priorityFeed = state.activity.current.Load().feed
	if _, err = state.updateActivity(&p, priorityFeed, 0); err != nil {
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
		matches := result.Incarnation != "" && result.Incarnation == history.incarnation && result.NotificationsRevision == history.full.PriorityNotifications.Revision && result.ActivityRevision == history.full.PriorityActivity.Revision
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
	if len(state.activity.current.Load().state.DismissedReplies) != 0 {
		t.Fatal("acknowledging work dismissed subject")
	}
	open("ep1", "agent:one")
	verify(core.PriorityActionRequest{SessionID: record.ID, ItemID: id, Action: core.PriorityActionDismiss})
	rows, err := store.LoadWorkCompleteStates()
	if err != nil || rows[record.ID].State != store.WorkCompleteStateOpen {
		t.Fatalf("reply dismissal unexpectedly changed work state: %+v %v", rows, err)
	}
	effective := filterDismissedWorkComplete(map[string]core.WorkCompleteNotice{record.ID: {ReplyID: "agent:one"}}, state.activity.current.Load())
	if len(effective) != 0 {
		t.Fatal("matching work remained visible")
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

func TestPriorityActionSucceedsWhenCaptureFails(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	record := runtimeTestSession("priority-session", core.DefaultWorkspaceID, core.SessionStateRunning)
	if err := store.SaveSession(&record); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	activity, err := store.LoadActivityState()
	if err != nil {
		t.Fatal(err)
	}
	if err := state.initActivity("test-daemon", activity); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ApplyWorkCompleteTransitions([]store.WorkCompleteMutation{{Row: store.WorkCompleteRow{
		SessionID: record.ID, State: store.WorkCompleteStateOpen, EpisodeID: "ep", ReplyID: "agent:one",
	}}}); err != nil {
		t.Fatal(err)
	}
	api := startTestDashboardHTTPAPI(t, state)
	defer api.Stop(t)
	restore := failViewerCapture(t, state)
	req := core.PriorityActionRequest{SessionID: record.ID, ItemID: core.PriorityReplyItemID(record.ID, "agent:one"), EpisodeID: "ep"}
	for _, action := range []core.PriorityActionKind{core.PriorityActionAcknowledgeWork, core.PriorityActionDismiss} {
		req.Action = action
		result, err := api.HTTP.PriorityAction(t.Context(), req)
		if err != nil {
			t.Errorf("%s: %v", action, err)
		} else if result != (core.PriorityActionResult{Incarnation: "test-daemon"}) {
			t.Errorf("%s returned a marker without capturing the dismissal: %+v", action, result)
		}
	}
	restore()
	rows, err := store.LoadWorkCompleteStates()
	if err != nil || rows[record.ID].State != store.WorkCompleteStateDismissed {
		t.Fatalf("work acknowledgement: %+v, %v", rows, err)
	}
	activity, err = store.LoadActivityState()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := activity.DismissedReplies[record.ID]["agent:one"]; !ok {
		t.Error("reply dismissal was not saved")
	}
	replay, err := api.HTTP.PriorityAction(t.Context(), req)
	if err != nil || replay.Incarnation != "test-daemon" || replay.NotificationsRevision == 0 || replay.ActivityRevision == 0 {
		t.Errorf("replay after recovery returned %+v, %v", replay, err)
	}
}

func TestPriorityProjectionIndependentRevisions(t *testing.T) {
	var priorityFeed *core.ActivityFeed
	h := runtimeHistory{incarnation: "feed"}
	var p wiretypes.RuntimeProjection
	record := core.SessionRecord{ID: "s", State: core.SessionStateRunning}
	p.Records.Insert("s", record)
	notice := core.WorkCompleteNotice{EpisodeID: "ep", ReplyID: "reply", IdleSinceMs: 10}
	p.ActivityWork = map[string]core.WorkCompleteNotice{"s": notice}
	p.Verdicts.Insert("s", wiretypes.SessionVerdict{WorkComplete: &notice})
	priorityFeed = &core.ActivityFeed{Entries: []core.ActivityFeedEntry{{Seq: 1, Kind: core.ActivityWorkComplete, SessionID: "s", EpisodeID: "ep", ReplyID: "reply", CreatedAtMs: 10}}, HighWaterSeq: 1}
	h.projectPriority(&p, priorityFeed, nil)
	before := p
	h.full = p
	h.projectPriority(&p, priorityFeed, nil)
	if p.PriorityNotifications != before.PriorityNotifications || p.PriorityActivity != before.PriorityActivity {
		t.Fatal("unchanged projection replaced pointers")
	}
	record.WorkCompleteIgnored = true
	p.Records.Insert("s", record)
	h.projectPriority(&p, priorityFeed, nil)
	if p.PriorityNotifications.Revision <= before.PriorityNotifications.Revision || p.PriorityActivity != before.PriorityActivity {
		t.Fatalf("ignore revisions: %+v %+v", p.PriorityNotifications, p.PriorityActivity)
	}
	delta := wiretypes.RuntimeDeltaBetween(&before, &p)
	if delta.PriorityNotifications == nil || delta.PriorityActivity != nil {
		t.Fatalf("delta: %+v", delta)
	}
	h.full = p
	prev := p
	feed := *priorityFeed
	feed.ReadThroughSeq = 1
	priorityFeed = &feed
	h.projectPriority(&p, priorityFeed, nil)
	if p.PriorityNotifications != prev.PriorityNotifications || p.PriorityActivity.Revision <= prev.PriorityActivity.Revision {
		t.Fatal("read changed wrong revision")
	}
}

func TestPriorityDecisionActivityRevisionOnCardResolution(t *testing.T) {
	var priorityFeed *core.ActivityFeed
	h := runtimeHistory{incarnation: "i"}
	var p wiretypes.RuntimeProjection
	p.Records.Insert("s", core.SessionRecord{ID: "s", State: core.SessionStateRunning})
	p.DecisionCards.Insert("d", core.DecisionCard{DecisionID: "d", SessionID: "s", Headline: "Question", CreatedAtMs: 1})
	priorityFeed = &core.ActivityFeed{HighWaterSeq: 1, Entries: []core.ActivityFeedEntry{{Seq: 1, Kind: core.ActivityDecision, SessionID: "s", DecisionID: "d", Headline: "Question"}}}
	h.projectPriority(&p, priorityFeed, nil)
	h.full = p
	before := p
	p.DecisionCards.Remove("d")
	h.projectPriority(&p, priorityFeed, nil)
	if p.PriorityActivity.Revision <= before.PriorityActivity.Revision || !p.PriorityActivity.Items[0].Historical || p.PriorityActivity.Items[0].Actions.OpenInNotifications {
		t.Fatalf("resolved activity: %+v", p.PriorityActivity)
	}
	if p.PriorityNotifications.Revision <= before.PriorityNotifications.Revision {
		t.Fatal("decision revision unchanged")
	}
	delta := wiretypes.RuntimeDeltaBetween(&before, &p)
	if delta.PriorityActivity == nil || delta.PriorityNotifications == nil {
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
	beforeD, beforeA := history.full.PriorityNotifications, history.full.PriorityActivity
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
	if history.full.PriorityNotifications != beforeD || history.full.PriorityActivity != beforeA {
		t.Fatal("unrelated tick replaced views")
	}
}

func TestPriorityKeepsCardDuringActiveMove(t *testing.T) {
	var priorityFeed *core.ActivityFeed
	h := runtimeHistory{incarnation: "i"}
	var p wiretypes.RuntimeProjection
	p.Records.Insert("s", core.SessionRecord{ID: "s", State: core.SessionStateStopped})
	p.DecisionCards.Insert("d", core.DecisionCard{DecisionID: "d", SessionID: "s"})
	p.Moves.Insert("s", core.MoveOperation{Phase: core.MovePhaseCapturing})
	h.projectPriority(&p, priorityFeed, nil)
	if p.PriorityNotifications.Count != 1 {
		t.Fatalf("active move hid card: %+v", p.PriorityNotifications)
	}
	// Retryable failed Move with retained checkpoint also keeps its preserved card visible,
	// while a Stopped Move's preserved ActivityWork does NOT get live QuickReply/Suspend in Activity.
	p.Moves.Insert("s", core.MoveOperation{Phase: core.MovePhaseFailed, Checkpoint: &core.CheckpointMetadata{ArchivePath: "/tmp/cp.tar"}})
	p.ActivityWork = map[string]core.WorkCompleteNotice{"s": {EpisodeID: "ep", ReplyID: "agent:r"}}
	priorityFeed = &core.ActivityFeed{Entries: []core.ActivityFeedEntry{{Seq: 1, Kind: core.ActivityWorkComplete, SessionID: "s", EpisodeID: "ep", ReplyID: "agent:r"}}}
	h.full = p
	h.projectPriority(&p, priorityFeed, nil)
	if p.PriorityNotifications.Count != 1 {
		t.Fatalf("retryable move hid card: %+v", p.PriorityNotifications)
	}
	if len(p.PriorityActivity.Items) != 1 || !p.PriorityActivity.Items[0].Historical || p.PriorityActivity.Items[0].Actions.QuickReply || p.PriorityActivity.Items[0].Actions.Suspend {
		t.Fatalf("stopped move got live activity controls: %+v", p.PriorityActivity.Items)
	}
	p.Moves.Remove("s")
	h.full = p
	h.projectPriority(&p, priorityFeed, nil)
	if p.PriorityNotifications.Count != 0 {
		t.Fatalf("stopped session retained card: %+v", p.PriorityNotifications)
	}
}

func TestPriorityNotificationsOmitsHeadlineWhileActivityAndStreamPreserveFullText(t *testing.T) {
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
	if frame.Kind == wiretypes.RuntimeFrameSnapshot && frame.Projection != nil {
		priority = frame.Projection.PriorityActivity
	} else if frame.Kind == wiretypes.RuntimeFrameDelta && frame.Changes != nil {
		priority = frame.Changes.PriorityActivity
	} else {
		t.Fatalf("unexpected runtime frame: %v", frame.Kind)
	}
	verifyActivity := func(a *core.PriorityActivity) {
		t.Helper()
		if a == nil {
			t.Fatal("missing activity views")
		}
		var decisions int
		for _, item := range a.Items {
			if item.Kind == core.PriorityKindDecision {
				decisions++
				if item.Headline != headline {
					t.Fatal("Priority Activity lost headline")
				}
			}
		}
		if decisions != 65 {
			t.Fatalf("decision count: %d", decisions)
		}
	}
	verifyActivity(priority)
	startup, err := api.HTTP.DashboardStartup(t.Context(), "terminal", workspace.ID)
	if err != nil {
		t.Fatal(err)
	}
	d := startup.Runtime.Projection.PriorityNotifications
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
	verifyActivity(startup.Runtime.Projection.PriorityActivity)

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
	var priorityFeed *core.ActivityFeed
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
				projected := projectStates(&with, attnIDs("parent"), &committed, nil)
				p.ActivityForms = projected.forms
				p.LiveFormSessions = core.SnapshotMap[string, struct{}]{}
				for id, live := range projected.liveFormSessions {
					if live {
						p.LiveFormSessions.Insert(id, struct{}{})
					}
				}
			}
			show := func() (*core.PriorityNotifications, *core.PriorityActivity) {
				t.Helper()
				priorityFeed = state.activity.current.Load().feed
				feed, err := state.updateActivity(&p, priorityFeed, 0)
				if err != nil {
					t.Fatal(err)
				}
				priorityFeed = feed
				h := runtimeHistory{incarnation: "test"}
				h.projectPriority(&p, priorityFeed, nil)
				return p.PriorityNotifications, p.PriorityActivity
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

// The store forgets when a question was asked as it records the answer, before
// the worker stops showing the question. A client that saw the ID change would
// take it for another question.
func TestPriorityFormKeepsItsIDUntilItLeaves(t *testing.T) {
	previous := attnRuntime()
	var empty wiretypes.RuntimeProjection
	update(&empty, &previous, nil)
	h := runtimeHistory{incarnation: "test"}
	revision := 0
	// show publishes the worker's question, if it has one, and what the store
	// knows of it, and returns the listed IDs.
	show := func(asked bool, seq uint64) []string {
		t.Helper()
		revision++
		materialized := core.MaterializedSessionEmpty("parent")
		if asked {
			materialized.PendingElicitations = []core.ElicitationRequest{attnRequest("q1", fmt.Sprint("prompt ", revision))}
		}
		turn := store.CommittedTurn{}
		if seq > 0 {
			turn.PendingFormTimes, turn.PendingFormSeqs = map[string]int64{"q1": 7}, map[string]uint64{"q1": seq}
		}
		var committed store.CommittedState
		committed.Turns.Insert("parent", turn)
		next := previous
		next.Transcripts.Insert("parent", attnTail(&materialized, 0))
		update(&previous, &next, &committed)
		h.projectPriority(&next, nil, nil)
		previous = next
		var ids []string
		for _, item := range next.PriorityNotifications.Items {
			ids = append(ids, item.ID)
		}
		return ids
	}
	first := show(true, 3)
	if len(first) != 1 {
		t.Fatalf("listed %v", first)
	}
	for range 2 {
		if answered := show(true, 0); !slices.Equal(answered, first) {
			t.Fatalf("answered: %v, want %v", answered, first)
		}
	}
	// The worker asks again under the same request ID, in the same millisecond.
	second := show(true, 4)
	if len(second) != 1 || second[0] == first[0] {
		t.Fatalf("asked again: %v after %v", second, first)
	}
	if left := show(false, 0); len(left) != 0 {
		t.Fatalf("left: %v", left)
	}
	if undated := show(true, 0); len(undated) != 1 || undated[0] == first[0] || undated[0] == second[0] {
		t.Fatalf("undated: %v after %v and %v", undated, first, second)
	}
}

func TestPriorityTailRevisionCache(t *testing.T) {
	var priorityFeed *core.ActivityFeed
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
	priorityFeed = &core.ActivityFeed{Entries: []core.ActivityFeedEntry{{SessionID: "s", Seq: 1, Kind: core.ActivityCompletion, Completion: &core.NotificationStackEntry{CompletedOrdinal: 1, Message: core.EntryMessageFound{Value: "reply"}}}}}
	check := func(want uint64) {
		t.Helper()
		h.projectPriority(&p, priorityFeed, nil)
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
	priorityFeed = nil
	h.projectPriority(&p, priorityFeed, nil)
	if len(h.priorityTailRevs) != 0 {
		t.Fatal("unreferenced cache retained")
	}
}

func TestPriorityActivityVisibilityImmediate(t *testing.T) {
	var priorityFeed *core.ActivityFeed
	h := runtimeHistory{incarnation: "i"}
	var p wiretypes.RuntimeProjection
	record := core.SessionRecord{ID: "s", State: core.SessionStateError}
	p.Records.Insert("s", record)
	p.Metadata.SessionAttention.Insert("s", core.SessionAttentionFailed)
	p.Metadata.NotificationDismissals.Insert("s", core.NotificationDismissalFailure{Value: core.FailureIdentity{Generation: 2}})
	priorityFeed = &core.ActivityFeed{Entries: []core.ActivityFeedEntry{{Seq: 1, SessionID: "s", Kind: core.ActivityFailure, FailureAttention: core.SessionAttentionFailed, FailureGen: 2}, {Seq: 2, SessionID: "s", Kind: core.ActivityDecision, DecisionID: "check", ReviewCheckin: true}, {Seq: 3, SessionID: "s", Kind: core.ActivityResponse, DecisionID: "check", ReviewCheckin: true}, {Seq: 4, SessionID: "s", Kind: core.ActivityLaunch, LaunchID: "l"}, {Seq: 5, Kind: core.ActivityLaunch, LaunchID: "orphan"}}, HighWaterSeq: 5}
	h.projectPriority(&p, priorityFeed, nil)
	if p.PriorityActivity.Items[0].Historical {
		t.Fatalf("live failure marked historical: %+v", p.PriorityActivity.Items[0])
	}
	h.full = p
	p.Metadata.SessionAttention.Insert("s", core.SessionAttentionIdle)
	h.projectPriority(&p, priorityFeed, nil)
	if !p.PriorityActivity.Items[0].Historical || p.PriorityActivity.Revision <= h.full.PriorityActivity.Revision {
		t.Fatalf("cleared failure stayed live: %+v", p.PriorityActivity)
	}
	h.full = p
	record.NotificationsIgnored = true
	p.Records.Insert("s", record)
	h.projectPriority(&p, priorityFeed, nil)
	if len(p.PriorityActivity.Items) != 3 || p.PriorityActivity.UnreadCount != 2 {
		t.Fatalf("muted: %+v", p.PriorityActivity)
	}
	h.full = p
	record.Archived = true
	p.Records.Insert("s", record)
	h.projectPriority(&p, priorityFeed, nil)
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
				p.DecisionCards.Insert("d", card)
			}
			tc.modify(&p)
			attnUpdate(&prev, &p)
			h := runtimeHistory{incarnation: "i"}
			h.projectPriority(&p, nil, nil)
			if tc.card {
				if p.PriorityNotifications.Count != 1 || p.PriorityNotifications.Items[0].Kind != core.PriorityKindDecision {
					t.Fatalf("card: %+v", p.PriorityNotifications)
				}
			} else if p.PriorityNotifications.Count != 0 {
				t.Fatalf("ineligible form: %+v", p.PriorityNotifications)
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
	h.projectPriority(&p, nil, nil)
	if p.PriorityNotifications.Count != 1 || p.PriorityNotifications.Items[0].Kind != core.PriorityKindElicitation {
		t.Fatalf("lost form: %+v", p.PriorityNotifications)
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
			h.projectPriority(&p, nil, nil)
			if p.PriorityNotifications.Count != 0 || len(p.PriorityNotifications.UnlistedItems) != 1 || p.PriorityNotifications.UnlistedItems[0].Kind != core.PriorityKindNative {
				t.Fatalf("unreachable form: %+v", p.PriorityNotifications)
			}
		})
	}
}

// Before its worker reports after a restart, a recorded question waits only
// while the store holds the same request pending, though the Activity writer
// keeps its row open while a checkpoint runs. A native request never waits on
// its row: the committed native agents report it.
func TestPriorityRecordedFormWaitsOnlyWhileTheStoreHoldsIt(t *testing.T) {
	native := core.ActivityFeedEntry{Seq: 4, Kind: core.ActivityForm, SessionID: "parent", Holder: "parent", Native: true, RequestID: "n", CreatedAtMs: 5}
	asked := core.ActivityFeedEntry{Seq: 5, Kind: core.ActivityForm, SessionID: "parent", Holder: "parent", RequestID: "q", OccurrenceSeq: 3, CreatedAtMs: 7}
	// The review host's mirror routes a reviewer's question under its own ID.
	mirrored := core.ActivityFeedEntry{Seq: 6, Kind: core.ActivityForm, SessionID: "parent", Holder: "parent", RequestID: "review.parent.r", OccurrenceSeq: 2, CreatedAtMs: 8}
	rows := map[string]store.ActivityRow{}
	for _, e := range []core.ActivityFeedEntry{native, asked, mirrored} {
		rows[activityKey(e)] = store.ActivityRow{ActivityFeedEntry: e, State: store.ActivityRetained}
	}
	var r RuntimeState
	r.activity.publish(&store.ActivityState{Rows: rows})
	published := r.activity.current.Load()
	waiting := core.PriorityFormItemID(core.PriorityKindElicitation, "parent", false, "q", 3)
	reviewer := core.PriorityFormItemID(core.PriorityKindElicitation, "parent", false, mirrored.RequestID, 2)
	recordedAt := map[string]uint64{waiting: asked.Seq, reviewer: mirrored.Seq}
	for _, step := range []struct {
		name     string
		pending  map[string]uint64
		reported bool
		want     []string
	}{
		{"pending", map[string]uint64{"q": 3}, false, []string{waiting}},
		{"answered", map[string]uint64{}, false, nil},
		{"asked again", map[string]uint64{"q": 9}, false, nil},
		{"reported without it", map[string]uint64{"q": 3}, true, nil},
		{"mirrored reviewer question", map[string]uint64{"r": 2}, false, []string{reviewer}},
	} {
		p := attnRuntime()
		p.Records.GetMut("parent").State = core.SessionStateCheckpointing
		p.Sessions.Remove("parent")
		if step.reported {
			m := core.MaterializedSessionEmpty("parent")
			p.Transcripts.Insert("parent", attnTail(&m, 0))
		}
		var committed store.CommittedState
		committed.Turns.Insert("parent", store.CommittedTurn{PendingFormSeqs: step.pending, PendingFormTimes: map[string]int64{"q": 7, "r": 8}})
		var empty wiretypes.RuntimeProjection
		update(&empty, &p, &committed)
		h := runtimeHistory{incarnation: "i", activityRows: published.state.Rows, activityForms: published.forms}
		h.projectPriority(&p, nil, &committed)
		var got []string
		for _, item := range p.PriorityNotifications.UnlistedItems {
			got = append(got, item.ID)
			if item.Seq != recordedAt[item.ID] {
				t.Fatalf("%s: %s has sequence %d, want the recorded %d", step.name, item.ID, item.Seq, recordedAt[item.ID])
			}
		}
		if len(p.PriorityNotifications.Items) != 0 || !slices.Equal(got, step.want) {
			t.Fatalf("%s: listed %+v, still waiting %v, want %v", step.name, p.PriorityNotifications.Items, got, step.want)
		}
	}
}

func TestPriorityActivityFormFollowsLiveEligibility(t *testing.T) {
	var priorityFeed *core.ActivityFeed
	var prev wiretypes.RuntimeProjection
	p := attnRuntime()
	p.Subagents.Insert("child", attnSubagent("child", "parent"))
	p.Records.GetMut("child").NotificationsIgnored = true
	m := core.MaterializedSessionEmpty("child")
	question := l10n.Msg("Resume this goal?")
	req := attnRequest("q", question.English())
	req.Words = &core.ElicitationWords{Message: &question}
	req.ToolPermission = &core.ToolPermissionForm{}
	m.PendingElicitations = []core.ElicitationRequest{req}
	p.Transcripts.Insert("child", attnTail(&m, 0))
	attnUpdate(&prev, &p)
	prompt := question.English()
	feed := &core.ActivityFeed{
		Revision:     1,
		HighWaterSeq: 1,
		Entries: []core.ActivityFeedEntry{{
			Seq:           1,
			SessionID:     "parent",
			Holder:        "child",
			Kind:          core.ActivityForm,
			RequestID:     "q",
			CreatedAtMs:   p.ActivityForms[0].CreatedAtMs,
			OccurrenceSeq: p.ActivityForms[0].OccurrenceSeq,
			FormMessage:   &prompt,
			FormWords:     p.ActivityForms[0].FormWords,
		}},
	}
	priorityFeed = feed
	h := runtimeHistory{incarnation: "i"}
	h.projectPriority(&p, priorityFeed, nil)
	live := p.PriorityActivity.Items[0]
	if p.PriorityNotifications.Count != 1 || live.Historical || live.Form == nil || live.Form.Message != prompt || p.PriorityActivity.UnreadCount != 1 {
		t.Fatalf("initial eligible: d=%+v a=%+v", p.PriorityNotifications, p.PriorityActivity)
	}
	// The card and both views word the question for the client that reads them.
	shown := wiretypes.RuntimeFrame{Kind: wiretypes.RuntimeFrameSnapshot, Projection: &p}.In(l10n.For("fr")).Projection
	for where, message := range map[string]string{
		"card":          shown.Metadata.NotificationCards.GetShared("parent").Form.Message,
		"notifications": shown.PriorityNotifications.Items[0].Form.Message,
		"activity":      shown.PriorityActivity.Items[0].Form.Message,
	} {
		if message != "Reprendre cet objectif ?" {
			t.Errorf("the %s asks a French reader %q", where, message)
		}
	}
	rev1 := p.PriorityActivity.Revision
	listedID := p.PriorityNotifications.Items[0].ID
	h.full = p
	prev = p

	// Child becomes unreachable while ActivityFeed stays unchanged: Decisions drops
	// the form and PriorityActivity marks the row historical without losing its
	// prompt, ID, FIFO sequence, or unread count.
	childView := p.Sessions.GetMut("child")
	childView.Connected = false
	childView.Error = &wiretypes.ViewError{Kind: wiretypes.ViewErrorKindUnreachable, Message: "offline"}
	attnUpdate(&prev, &p)
	priorityFeed = feed
	h.projectPriority(&p, priorityFeed, nil)
	paused := p.PriorityActivity.Items[0]
	if p.PriorityNotifications.Count != 0 || !paused.Historical || paused.ID != live.ID || paused.Seq != live.Seq || paused.UnreadSeq != live.UnreadSeq || paused.Form.Message != prompt || p.PriorityActivity.UnreadCount != 1 || p.PriorityActivity.Revision <= rev1 {
		t.Fatalf("unreachable: d=%+v a=%+v", p.PriorityNotifications, p.PriorityActivity)
	}
	// Notifications still says the question waits, under its listed ID and in
	// the reader's language.
	if unlisted := p.PriorityNotifications.UnlistedItems; len(unlisted) != 1 || unlisted[0].ID != listedID || unlisted[0].Form.Message != prompt {
		t.Fatalf("unreachable: unlisted %+v", unlisted)
	}
	shown = wiretypes.RuntimeFrame{Kind: wiretypes.RuntimeFrameSnapshot, Projection: &p}.In(l10n.For("fr")).Projection
	if message := shown.PriorityNotifications.UnlistedItems[0].Form.Message; message != "Reprendre cet objectif ?" {
		t.Errorf("the unlisted question asks a French reader %q", message)
	}
	rev2 := p.PriorityActivity.Revision
	h.full = p
	prev = p

	// Child reconnects with the same form occurrence: both views become live again.
	childView = p.Sessions.GetMut("child")
	childView.Connected = true
	childView.Error = nil
	attnUpdate(&prev, &p)
	priorityFeed = feed
	h.projectPriority(&p, priorityFeed, nil)
	resumed := p.PriorityActivity.Items[0]
	if p.PriorityNotifications.Count != 1 || len(p.PriorityNotifications.UnlistedItems) != 0 || resumed.Historical || resumed.ID != live.ID || resumed.Seq != live.Seq || p.PriorityActivity.UnreadCount != 1 || p.PriorityActivity.Revision <= rev2 {
		t.Fatalf("reconnected: d=%+v a=%+v", p.PriorityNotifications, p.PriorityActivity)
	}
}

func TestPriorityDismissedReplyNeverResurrects(t *testing.T) {
	var priorityFeed *core.ActivityFeed
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	record := runtimeTestSession("s", core.DefaultWorkspaceID, core.SessionStateRunning)
	if err := store.SaveSession(&record); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeState(t)
	saved, err := store.LoadActivityState()
	if err != nil {
		t.Fatal(err)
	}
	state.activity.publish(saved)
	if _, err := store.ApplyWorkCompleteTransitions([]store.WorkCompleteMutation{{Row: store.WorkCompleteRow{SessionID: "s", State: store.WorkCompleteStateOpen, EpisodeID: "ep", ReplyID: "agent:r1"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := state.priorityAction(t.Context(), core.PriorityActionRequest{SessionID: "s", ItemID: core.PriorityReplyItemID("s", "agent:r1"), Action: core.PriorityActionDismiss}); err != nil {
		t.Fatal(err)
	}
	for round := 0; round < 2; round++ {
		if round == 1 {
			saved, err = store.LoadActivityState()
			if err != nil {
				t.Fatal(err)
			}
			state.activity.publish(saved)
		}
		var p wiretypes.RuntimeProjection
		p.Records.Insert("s", record)
		cards := core.NewSnapshotMap[string, wiretypes.NotificationCard]()
		cards.Insert("s", wiretypes.NotificationCard{Entries: []core.NotificationStackEntry{
			{CompletedOrdinal: 1, PublishedOrdinal: uint64(round + 2), Kind: core.NotificationKindImportant, Message: core.EntryMessageFound{Value: "agent:r1"}, Relevance: &core.TurnRelevance{Answer: true}},
			{CompletedOrdinal: 2, PublishedOrdinal: 2, Kind: core.NotificationKindImportant, Message: core.EntryMessageFound{Value: "agent:r2"}, Relevance: &core.TurnRelevance{Answer: true}},
		}})
		p.Metadata.NotificationCards = &cards
		priorityFeed = state.activity.current.Load().feed
		feed, err := state.updateActivity(&p, priorityFeed, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, answer := range feed.Answers {
			msg := answer.Completion.Message.(core.EntryMessageFound)
			if msg.Value == "agent:r1" {
				t.Fatal("dismissed answer resurrected")
			}
		}
		if len(feed.Answers) != 1 {
			t.Fatalf("different answer missing: %+v", feed.Answers)
		}
		found := false
		for _, e := range feed.Entries {
			if e.Completion != nil {
				if msg, ok := e.Completion.Message.(core.EntryMessageFound); ok && msg.Value == "agent:r1" {
					found = true
				}
			}
		}
		if !found {
			t.Fatal("dismissed answer missing from Activity history")
		}
	}
}

func TestPriorityReplyDismissalSinglePublication(t *testing.T) {
	var priorityFeed *core.ActivityFeed
	for _, mode := range []string{"answer-first", "work-first", "combined"} {
		t.Run(mode, func(t *testing.T) {
			if !isolatedTestStore(t, daemonTestsModule) {
				return
			}
			record := runtimeTestSession("s", core.DefaultWorkspaceID, core.SessionStateRunning)
			if err := store.SaveSession(&record); err != nil {
				t.Fatal(err)
			}
			initial := core.NewStateState()
			initial.Sessions.Insert("s", record)
			initial.EnvironmentOwners.Insert("s", "s")
			state := testRuntimeStateHolding(t, initial)
			saved, err := store.LoadActivityState()
			if err != nil {
				t.Fatal(err)
			}
			state.activity.publish(saved)
			var p wiretypes.RuntimeProjection
			p.Records.Insert("s", record)
			p.Verdicts.Insert("s", wiretypes.SessionVerdict{SubtreeIdle: true})
			addAnswer := func() {
				t.Helper()
				cards := core.NewSnapshotMap[string, wiretypes.NotificationCard]()
				cards.Insert("s", wiretypes.NotificationCard{Entries: []core.NotificationStackEntry{{CompletedOrdinal: 1, PublishedOrdinal: 2, Kind: core.NotificationKindImportant, Message: core.EntryMessageFound{Value: "r1"}, Relevance: &core.TurnRelevance{Answer: true}}}})
				p.Metadata.NotificationCards = &cards
				priorityFeed = state.activity.current.Load().feed
				if _, err := state.updateActivity(&p, priorityFeed, 0); err != nil {
					t.Fatal(err)
				}
			}
			w := core.WorkCompleteNotice{EpisodeID: "ep", ReplyID: "r1", IdleSinceMs: 10}
			render := func(pub *activityPublication, notice *core.WorkCompleteNotice) (*core.PriorityNotifications, *core.WorkCompleteNotice) {
				t.Helper()
				open := map[string]core.WorkCompleteNotice{}
				if notice != nil {
					open["s"] = *notice
				}
				effective := filterDismissedWorkComplete(open, pub)
				p.ActivityWork = effective
				priorityFeed = pub.feed
				stampWorkComplete(&p, effective)
				h := runtimeHistory{incarnation: "i"}
				h.projectPriority(&p, priorityFeed, nil)
				return p.PriorityNotifications, p.Verdicts.GetShared("s").WorkComplete
			}
			if mode != "work-first" {
				addAnswer()
			}
			before := state.activity.current.Load()
			var oldWork *core.WorkCompleteNotice
			if mode != "answer-first" {
				oldWork = &w
			}
			d, _ := render(before, oldWork)
			if d.Count != 1 {
				t.Fatalf("before %s: %+v", mode, d)
			}
			if _, err := state.priorityAction(t.Context(), core.PriorityActionRequest{SessionID: "s", ItemID: core.PriorityReplyItemID("s", "r1"), Action: core.PriorityActionDismiss}); err != nil {
				t.Fatal(err)
			}
			after := state.activity.current.Load()
			if after == before {
				t.Fatal("no publication")
			}
			d, live := render(after, &w)
			if d.Count != 0 || live != nil {
				t.Fatalf("after %s: %+v %+v", mode, d, live)
			}
			oldD, _ := render(before, oldWork)
			if oldD.Count != 1 {
				t.Fatal("old publication mutated")
			}
			if mode == "work-first" {
				addAnswer()
			}
			saved, err = store.LoadActivityState()
			if err != nil {
				t.Fatal(err)
			}
			state.activity.publish(saved)
			d, live = render(state.activity.current.Load(), &w)
			if d.Count != 0 || live != nil {
				t.Fatalf("restarted %s: %+v %+v", mode, d, live)
			}
			other := w
			other.ReplyID = "r2"
			d, live = render(state.activity.current.Load(), &other)
			if d.Count != 1 || live == nil {
				t.Fatalf("different reply suppressed: %+v", d)
			}
			other.ReplyID = ""
			d, live = render(state.activity.current.Load(), &other)
			if d.Count != 1 || live == nil {
				t.Fatalf("child-only suppressed: %+v", d)
			}
		})
	}
}

func TestPriorityDecisionDeckMoveAlignment(t *testing.T) {
	card := core.DecisionCard{SessionID: "s", DecisionID: "d"}
	move := core.MoveOperation{Phase: core.MovePhaseFailed, Checkpoint: &core.CheckpointMetadata{ArchivePath: "/tmp/cp.tar"}}
	for _, tc := range []struct {
		state           core.SessionState
		moving, visible bool
	}{
		{core.SessionStateStopped, true, true}, {core.SessionStateStopped, false, false},
		{core.SessionStateError, true, false}, {core.SessionStateClosing, true, false},
	} {
		var p wiretypes.RuntimeProjection
		p.Records.Insert("s", core.SessionRecord{ID: "s", State: tc.state})
		if tc.moving {
			p.Moves.Insert("s", move)
		}
		var deck decisionCardIndex
		deck.reconcile(&card, p.Records)
		p.DecisionCards = deck.visible
		h := runtimeHistory{incarnation: "i"}
		h.projectPriority(&p, nil, nil)
		// Stopped non-moving cards remain in the streamed deck but are not in Decisions.
		if p.PriorityNotifications.Count != 0 && !p.DecisionCards.ContainsKey("d") {
			t.Fatal("priority references absent card")
		}
		if (p.PriorityNotifications.Count == 1) != tc.visible {
			t.Fatalf("state %s moving %v: %+v", tc.state, tc.moving, p.PriorityNotifications)
		}
		if tc.state != core.SessionStateStopped && p.DecisionCards.ContainsKey("d") {
			t.Fatalf("hidden state %s streamed card", tc.state)
		}
	}
}

func TestPriorityActivityReadUsesUnifiedRuntimeIncarnation(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	workspace, err := store.CreateWorkspace("priority-read-incarnation")
	if err != nil {
		t.Fatal(err)
	}
	lead := runtimeTestSession("priority-read-incarnation", workspace.ID, core.SessionStateRunning)
	if err := store.SaveSession(&lead); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	saved, err := store.LoadActivityState()
	if err != nil {
		t.Fatal(err)
	}
	if err := state.initActivity("", saved); err != nil {
		t.Fatal(err)
	}
	if _, err := state.ProposeDecision(t.Context(), store.ProposeDecisionInput{
		SessionID: lead.ID,
		RequestID: "read-incarnation-card",
		Proposal:  core.DecisionProposalInput{Headline: "Choose", Options: []core.DecisionOption{{ID: "a", Label: "A"}}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := state.drainActivity(); err != nil {
		t.Fatal(err)
	}
	api := startTestDashboardHTTPAPI(t, state)
	defer api.Stop(t)
	startup, err := api.HTTP.DashboardStartup(t.Context(), "terminal", workspace.ID)
	if err != nil {
		t.Fatal(err)
	}
	p := startup.Runtime.Projection
	want := startup.Runtime.Cursor.Incarnation
	if want == "" || p.PriorityNotifications == nil || p.PriorityActivity == nil {
		t.Fatalf("missing projection fields: %+v", p)
	}
	if p.PriorityNotifications.Incarnation != want || p.PriorityActivity.Incarnation != want {
		t.Fatalf("incarnation mismatch: %q", want)
	}
	if p.PriorityActivity.UnreadCount == 0 || len(p.PriorityActivity.Items) == 0 {
		t.Fatalf("expected unread Activity items, got %+v", p.PriorityActivity)
	}
	var through uint64
	for _, item := range p.PriorityActivity.Items {
		through = max(through, item.UnreadSeq)
	}
	if through == 0 {
		t.Fatalf("expected positive UnreadSeq, got %+v", p.PriorityActivity.Items)
	}
	if _, err := api.HTTP.MarkActivityRead(t.Context(), through, "previous-incarnation"); err == nil {
		t.Fatal("MarkActivityRead accepted stale incarnation")
	}
	read, err := api.HTTP.MarkActivityRead(t.Context(), through, p.PriorityActivity.Incarnation)
	if err != nil {
		t.Fatalf("MarkActivityRead with PriorityActivity.Incarnation failed: %v", err)
	}
	if read.ReadThroughSeq != through {
		t.Fatalf("read.ReadThroughSeq = %d, want %d", read.ReadThroughSeq, through)
	}
	reloaded, err := store.LoadActivityState()
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.ReadThroughSeq != through {
		t.Fatalf("persisted ReadThroughSeq = %d, want %d", reloaded.ReadThroughSeq, through)
	}
	after, err := api.HTTP.DashboardStartup(t.Context(), "terminal", workspace.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.Runtime.Projection.PriorityActivity.UnreadCount != 0 || after.Runtime.Projection.PriorityActivity.ReadThroughSeq != through {
		t.Fatalf("post-read PriorityActivity = %+v", after.Runtime.Projection.PriorityActivity)
	}
}

// One runtimeHistory keeps session inputs between publications, so after a
// change to any one per-session input it must project what a new one does.
func TestPriorityCachedSessionsFollowEveryInput(t *testing.T) {
	notice := core.WorkCompleteNotice{EpisodeID: "ep", ReplyID: "reply", IdleSinceMs: 10}
	record := core.SessionRecord{ID: "s", State: core.SessionStateRunning}
	completion := core.ActivityFeedEntry{Seq: 1, SessionID: "s", Kind: core.ActivityCompletion, Completion: &core.NotificationStackEntry{CompletedOrdinal: 1, Message: core.EntryMessageFound{Value: "reply"}, Relevance: &core.TurnRelevance{Answer: true}}}
	feed := &core.ActivityFeed{HighWaterSeq: 3, Answers: []core.ActivityFeedEntry{completion}, Entries: []core.ActivityFeedEntry{
		completion,
		{Seq: 2, SessionID: "s", Kind: core.ActivityFailure, FailureAttention: core.SessionAttentionFailed, FailureGen: 2},
		{Seq: 3, SessionID: "s", Kind: core.ActivityWorkComplete, EpisodeID: "ep", ReplyID: "reply"},
	}}
	key := wiretypes.TailKey{Position: 1, StableID: "reply"}.MapKey()
	// tail holds "reply" at revision, and "reply2" at the revision in later.
	tail := func(revision uint64, later ...uint64) wiretypes.SessionTail {
		var result wiretypes.SessionTail
		result.Items.Insert(key, &core.TranscriptItem{StableID: "reply", Position: 1, LatestContentEventOrdinal: &revision})
		for i := range later {
			result.Items.Insert(wiretypes.TailKey{Position: 2, StableID: "reply2"}.MapKey(), &core.TranscriptItem{StableID: "reply2", Position: 2, LatestContentEventOrdinal: &later[i]})
		}
		return result
	}
	failure := func(generation uint64) core.NotificationDismissal {
		return core.NotificationDismissalFailure{Value: core.FailureIdentity{Generation: generation}}
	}

	var p wiretypes.RuntimeProjection
	p.Records.Insert("s", record)
	p.Records.Insert("other", core.SessionRecord{ID: "other", State: core.SessionStateRunning})
	p.DecisionCards.Insert("d", core.DecisionCard{DecisionID: "d", SessionID: "other"})
	p.Verdicts.Insert("s", wiretypes.SessionVerdict{WorkComplete: &notice})
	p.Transcripts.Insert("s", tail(10))

	cached := runtimeHistory{incarnation: "i"}
	cached.projectPriority(&p, feed, nil)
	for _, step := range []struct {
		name   string
		change func(*wiretypes.RuntimeProjection)
	}{
		{"stopped", func(p *wiretypes.RuntimeProjection) { p.Records.GetMut("s").State = core.SessionStateStopped }},
		{"move retains the stopped session", func(p *wiretypes.RuntimeProjection) {
			p.Moves.Insert("s", core.MoveOperation{Phase: core.MovePhaseCapturing})
		}},
		{"move removed", func(p *wiretypes.RuntimeProjection) { p.Moves.Remove("s") }},
		{"running", func(p *wiretypes.RuntimeProjection) { p.Records.GetMut("s").State = core.SessionStateRunning }},
		{"archived", func(p *wiretypes.RuntimeProjection) { p.Records.GetMut("s").Archived = true }},
		{"unarchived", func(p *wiretypes.RuntimeProjection) { p.Records.GetMut("s").Archived = false }},
		{"notifications ignored", func(p *wiretypes.RuntimeProjection) { p.Records.GetMut("s").NotificationsIgnored = true }},
		{"notifications followed", func(p *wiretypes.RuntimeProjection) { p.Records.GetMut("s").NotificationsIgnored = false }},
		{"work complete ignored", func(p *wiretypes.RuntimeProjection) { p.Records.GetMut("s").WorkCompleteIgnored = true }},
		{"work complete followed", func(p *wiretypes.RuntimeProjection) { p.Records.GetMut("s").WorkCompleteIgnored = false }},
		{"became a sub-agent", func(p *wiretypes.RuntimeProjection) { p.Subagents.Insert("s", core.SubagentMetadata{}) }},
		{"left the sub-agents", func(p *wiretypes.RuntimeProjection) { p.Subagents.Remove("s") }},
		{"attention failed", func(p *wiretypes.RuntimeProjection) {
			p.Metadata.SessionAttention.Insert("s", core.SessionAttentionFailed)
		}},
		{"failure generation", func(p *wiretypes.RuntimeProjection) { p.Metadata.NotificationDismissals.Insert("s", failure(2)) }},
		{"newer failure generation", func(p *wiretypes.RuntimeProjection) { p.Metadata.NotificationDismissals.Insert("s", failure(3)) }},
		{"attention cleared", func(p *wiretypes.RuntimeProjection) { p.Metadata.SessionAttention.Remove("s") }},
		{"verdict loses work complete", func(p *wiretypes.RuntimeProjection) { p.Verdicts.GetMut("s").WorkComplete = nil }},
		{"verdict gains work complete", func(p *wiretypes.RuntimeProjection) { p.Verdicts.GetMut("s").WorkComplete = &notice }},
		{"verdict removed", func(p *wiretypes.RuntimeProjection) { p.Verdicts.Remove("s") }},
		{"verdict added", func(p *wiretypes.RuntimeProjection) {
			p.Verdicts.Insert("s", wiretypes.SessionVerdict{WorkComplete: &notice})
		}},
		{"reply revised", func(p *wiretypes.RuntimeProjection) { p.Transcripts.Insert("s", tail(20)) }},
		{"reply tail dropped", func(p *wiretypes.RuntimeProjection) { p.Transcripts.Remove("s") }},
		{"reply tail loaded", func(p *wiretypes.RuntimeProjection) { p.Transcripts.Insert("s", tail(30)) }},
		{"session removed", func(p *wiretypes.RuntimeProjection) { p.Records.Remove("s") }},
		{"session returned", func(p *wiretypes.RuntimeProjection) { p.Records.Insert("s", record) }},
		// What still waits unlisted in an unreachable session changes without
		// any session fact changing. Nothing else names that session's replies.
		{"open notice while unreachable", func(p *wiretypes.RuntimeProjection) {
			p.Records.Insert("w", core.SessionRecord{ID: "w", State: core.SessionStateRunning})
			p.Metadata.SessionAttention.Insert("w", core.SessionAttentionUnreachable)
			p.ActivityWork = map[string]core.WorkCompleteNotice{"w": {EpisodeID: "ep", ReplyID: "reply2", IdleSinceMs: 20}}
			p.Transcripts.Insert("w", tail(1, 5))
		}},
		{"unlisted reply revised", func(p *wiretypes.RuntimeProjection) { p.Transcripts.Insert("w", tail(1, 6)) }},
		{"withheld form", func(p *wiretypes.RuntimeProjection) {
			p.ActivityForms = []core.ActivityFeedEntry{{Kind: core.ActivityForm, SessionID: "w", Holder: "w", RequestID: "q", OccurrenceSeq: 1, CreatedAtMs: 30}}
		}},
		{"form ended", func(p *wiretypes.RuntimeProjection) { p.ActivityForms = nil }},
		{"notice without reply", func(p *wiretypes.RuntimeProjection) {
			p.ActivityWork = map[string]core.WorkCompleteNotice{"w": {EpisodeID: "ep2", IdleSinceMs: 25}}
		}},
		// No tail revision follows a notice without a reply.
		{"notice closed", func(p *wiretypes.RuntimeProjection) { p.ActivityWork = nil }},
	} {
		previous := p
		cached.full = previous
		step.change(&p)
		cached.projectPriority(&p, feed, nil)
		rebuilt := p
		fresh := runtimeHistory{incarnation: "i"}
		fresh.projectPriority(&rebuilt, feed, nil)
		if !reflect.DeepEqual(p.PriorityNotifications.Items, rebuilt.PriorityNotifications.Items) || !reflect.DeepEqual(p.PriorityNotifications.UnlistedItems, rebuilt.PriorityNotifications.UnlistedItems) {
			t.Fatalf("%s: notifications\ncached %+v %+v\nfresh  %+v %+v", step.name, p.PriorityNotifications.Items, p.PriorityNotifications.UnlistedItems, rebuilt.PriorityNotifications.Items, rebuilt.PriorityNotifications.UnlistedItems)
		}
		if !reflect.DeepEqual(p.PriorityActivity.Items, rebuilt.PriorityActivity.Items) {
			t.Fatalf("%s: activity\ncached %+v\nfresh  %+v", step.name, p.PriorityActivity.Items, rebuilt.PriorityActivity.Items)
		}
		// A step that changes nothing would pass with a stale cache.
		if reflect.DeepEqual(previous.PriorityNotifications.Items, p.PriorityNotifications.Items) && reflect.DeepEqual(previous.PriorityNotifications.UnlistedItems, p.PriorityNotifications.UnlistedItems) && reflect.DeepEqual(previous.PriorityActivity.Items, p.PriorityActivity.Items) {
			t.Fatalf("%s: the step did not change the projection", step.name)
		}
	}
}

// A client decides whether an item is news by its Activity sequence, so a
// question and finished work must keep theirs while their session cannot list
// them, and across a daemon restart.
func TestPriorityItemKeepsItsSequenceWhileUnlisted(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	const asked, finished, late = "asked", "finished", "late"
	for _, id := range []string{asked, finished, late} {
		record := runtimeTestSession(id, core.DefaultWorkspaceID, core.SessionStateRunning)
		if err := store.SaveSession(&record); err != nil {
			t.Fatal(err)
		}
	}
	start := func() *RuntimeState {
		t.Helper()
		state := testRuntimeStateFollowingStore(t)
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
	requests := []core.ElicitationRequest{attnRequest("q1", "Which?")}
	working := map[string]bool{}
	// show publishes each worker's report, and the store keeps the questions
	// the worker reports, as the worker's events do.
	show := func(state *RuntimeState, connected bool) {
		t.Helper()
		materialized := core.MaterializedSessionEmpty(asked)
		materialized.PendingElicitations = requests
		if err := store.SaveMaterializedSession(&materialized); err != nil {
			t.Fatal(err)
		}
		feedWithOwner(state, func(owner *runtimeStateOwner) {
			owner.installRelaySessions(attnIDs(asked, finished, late))
			for _, id := range []string{asked, finished, late} {
				view := readyStartupView()
				view.Snapshot.Materialized = core.MaterializedSessionEmpty(id)
				live := view.Snapshot.Operational.Mut()
				status := "idle"
				if working[id] {
					status = "running"
				}
				live.SessionID, live.Goal = id, core.GoalState{Known: true, Execution: &core.GoalExecution{Status: status}}
				if id == asked {
					view.Snapshot.Materialized.PendingElicitations = requests
				}
				view.Snapshot.Window = core.ProjectionWindowOf(&view.Snapshot.Materialized)
				if !connected {
					view.Connected = false
					view.Error = &wiretypes.ViewError{Kind: wiretypes.ViewErrorKindUnreachable, Message: "offline"}
				}
				owner.publishView(id, view)
			}
		})
	}
	// capture returns the sequence of each item the projection lists and of
	// each item it says still waits without a listing, read as a client reads
	// them.
	capture := func(state *RuntimeState) (listed, waiting map[string]uint64, high uint64) {
		t.Helper()
		if _, err := state.captureRuntime(); err != nil {
			t.Fatal(err)
		}
		p, err := state.runtimePublication()
		if err != nil {
			t.Fatal(err)
		}
		encoded, err := json.Marshal(p.PriorityNotifications)
		if err != nil {
			t.Fatal(err)
		}
		var wire struct {
			Items    []core.PriorityItem `json:"items"`
			Unlisted []core.PriorityItem `json:"unlisted_items"`
		}
		if err := json.Unmarshal(encoded, &wire); err != nil {
			t.Fatal(err)
		}
		seqs := func(items []core.PriorityItem) map[string]uint64 {
			byID := map[string]uint64{}
			for _, item := range items {
				byID[item.ID] = item.Seq
			}
			return byID
		}
		return seqs(wire.Items), seqs(wire.Unlisted), p.PriorityActivity.HighWaterSeq
	}
	// list first records what the projection holds, as the Activity tracker does.
	list := func(state *RuntimeState) (listed, waiting map[string]uint64, high uint64) {
		t.Helper()
		if err := state.drainActivity(); err != nil {
			t.Fatal(err)
		}
		return capture(state)
	}
	// still checks that nothing is listed and that the items in want still wait.
	still := func(state *RuntimeState, when string, want map[string]uint64) uint64 {
		t.Helper()
		listed, waiting, high := list(state)
		if len(listed) != 0 || !reflect.DeepEqual(waiting, want) {
			t.Fatalf("%s: listed %v, still waiting %v, want %v", when, listed, waiting, want)
		}
		return high
	}
	back := func(state *RuntimeState, when string, want map[string]uint64) {
		t.Helper()
		if listed, waiting, _ := list(state); !reflect.DeepEqual(listed, want) || len(waiting) != 0 {
			t.Fatalf("%s: listed %v, still waiting %v, want %v listed", when, listed, waiting, want)
		}
	}
	if _, err := store.ApplyWorkCompleteTransitions([]store.WorkCompleteMutation{{Row: store.WorkCompleteRow{SessionID: finished, State: store.WorkCompleteStateOpen, EpisodeID: "episode"}}}); err != nil {
		t.Fatal(err)
	}
	state := start()
	show(state, true)
	first, waiting, _ := list(state)
	if len(first) != 2 || len(waiting) != 0 {
		t.Fatalf("listed %v, still waiting %v", first, waiting)
	}
	for id, seq := range first {
		if seq == 0 {
			t.Fatalf("%s has no sequence: %v", id, first)
		}
	}
	show(state, false)
	still(state, "unreachable", first)
	show(state, true)
	back(state, "after an unreachable worker", first)
	setState := func(next core.SessionState) {
		feedEditSessions(state, func(sessions *core.SnapshotMap[string, core.SessionRecord]) {
			sessions.GetMut(asked).State, sessions.GetMut(finished).State = next, next
		})
	}
	fail := func(failure *string) {
		feedEditSessions(state, func(sessions *core.SnapshotMap[string, core.SessionRecord]) {
			sessions.GetMut(asked).LastError, sessions.GetMut(finished).LastError = failure, failure
		})
	}
	failure := "checkpoint failed"
	fail(&failure)
	still(state, "failed", first)
	fail(nil)
	back(state, "after a failure", first)
	state = start()
	still(state, "restarted", first)
	// Each worker's actor starts with a view that has no report yet.
	feedWithOwner(state, func(owner *runtimeStateOwner) { owner.installRelaySessions(attnIDs(asked, finished)) })
	opened := still(state, "connecting", first)
	// A lifecycle operation holds the question; the session shows no finished
	// work while it runs, as before.
	setState(core.SessionStateCheckpointing)
	asking := map[string]uint64{}
	for id, seq := range first {
		if strings.HasPrefix(id, "elicitation:") {
			asking[id] = seq
		}
	}
	still(state, "checkpointing", asking)
	setState(core.SessionStateRunning)
	requests = append(requests, attnRequest("q2", "And this?"))
	show(state, true)
	now, waiting, _ := list(state)
	if len(now) != 3 || len(waiting) != 0 {
		t.Fatalf("listed %v, still waiting %v", now, waiting)
	}
	for id, seq := range now {
		if want, before := first[id]; before && seq != want || !before && seq <= opened {
			t.Fatalf("%s has sequence %d, was %v, newest before it %d", id, seq, first, opened)
		}
	}
	// Finished work does not wait once its worker reports work again, even
	// before the open notice closes.
	working[finished] = true
	show(state, true)
	if listed, waiting, _ := list(state); len(listed) != 2 || len(waiting) != 0 {
		t.Fatalf("working again: listed %v, still waiting %v", listed, waiting)
	}
	working[finished] = false
	show(state, true)
	back(state, "idle again", now)
	// A question answered while its worker reports no longer waits once the
	// worker becomes unreachable, even after a restart; the others still do.
	answered := ""
	for id := range first {
		if strings.Contains(id, `"q1"`) {
			answered = id
		}
	}
	requests = requests[1:]
	show(state, true)
	show(state, false)
	delete(now, answered)
	still(state, "answered, then unreachable", now)
	state = start()
	still(state, "restarted after an answer", now)
	// A question answered just before a lifecycle operation starts does not
	// wait while the operation runs, though the Activity writer has not yet
	// seen the answer.
	show(state, true)
	back(state, "reconnected after an answer", now)
	second := ""
	for id := range now {
		if strings.Contains(id, `"q2"`) {
			second = id
		}
	}
	requests = nil
	show(state, true)
	setState(core.SessionStateCheckpointing)
	held, unlisted, _ := capture(state)
	_, isListed := held[second]
	_, isWaiting := unlisted[second]
	if second == "" || isListed || isWaiting {
		t.Fatalf("answered, then checkpointing: listed %v, still waiting %v, want neither to hold %q", held, unlisted, second)
	}
	setState(core.SessionStateRunning)
	delete(now, second)
	back(state, "after the operation", now)
	// Finished work listed before the Activity writer records it still waits
	// when its worker becomes unreachable.
	if _, err := store.ApplyWorkCompleteTransitions([]store.WorkCompleteMutation{{Row: store.WorkCompleteRow{SessionID: late, State: store.WorkCompleteStateOpen, EpisodeID: "episode"}}}); err != nil {
		t.Fatal(err)
	}
	show(state, true)
	news := core.PriorityTurnItemID(late, "episode")
	if listed, _, _ := capture(state); listed[news] != 0 {
		t.Fatalf("listed %v before the writer recorded %s", listed, news)
	} else if _, ok := listed[news]; !ok {
		t.Fatalf("listed %v, want %s", listed, news)
	}
	show(state, false)
	want := maps.Clone(now)
	want[news] = 0
	if listed, waiting, _ := capture(state); len(listed) != 0 || !reflect.DeepEqual(waiting, want) {
		t.Fatalf("unreachable before the writer ran: listed %v, still waiting %v, want %v", listed, waiting, want)
	}
}

func TestPriorityMutedParentAndChildKeepOnlyHumanRequests(t *testing.T) {
	var prev wiretypes.RuntimeProjection
	p := attnRuntime()
	p.Subagents.Insert("child", attnSubagent("child", "parent"))
	p.Records.GetMut("parent").NotificationsIgnored = true
	p.Records.GetMut("child").NotificationsIgnored = true
	p.DecisionCards.Insert("d", core.DecisionCard{DecisionID: "d", SessionID: "parent"})
	m := core.MaterializedSessionEmpty("child")
	permission := attnRequest("permission", "Allow?")
	permission.ToolPermission = &core.ToolPermissionForm{}
	m.PendingElicitations = []core.ElicitationRequest{permission, attnRequest("agent", "Which file?")}
	p.Transcripts.Insert("child", attnTail(&m, 0))
	attnUpdate(&prev, &p)
	p.Verdicts.GetMut("parent").WorkComplete = &core.WorkCompleteNotice{EpisodeID: "ep", IdleSinceMs: 10}
	feed := &core.ActivityFeed{Answers: []core.ActivityFeedEntry{{SessionID: "parent", Completion: &core.NotificationStackEntry{CompletedOrdinal: 1, Message: core.EntryMessageNone{}, Relevance: &core.TurnRelevance{Answer: true}}}}}
	h := runtimeHistory{incarnation: "i"}
	h.projectPriority(&p, feed, nil)
	var decision, form bool
	for _, item := range p.PriorityNotifications.Items {
		if item.Kind == core.PriorityKindDecision {
			decision = item.SessionID == "parent" && item.DecisionID == "d"
		} else if item.Kind == core.PriorityKindElicitation {
			form = item.SessionID == "child" && item.TargetSessionID == "child" && item.Form.RequestID == "permission"
		} else {
			t.Fatalf("unexpected muted item: %+v", item)
		}
	}
	if p.PriorityNotifications.Count != 2 || !decision || !form {
		t.Fatalf("muted requests: %+v", p.PriorityNotifications)
	}
}
