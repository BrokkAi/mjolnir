package daemon

import (
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

func TestActiveChildrenIndexMatchesScan(t *testing.T) {
	var index activeChildrenIndex
	var p wiretypes.RuntimeProjection
	check := func() {
		t.Helper()
		if got, want := index.update(&p), verdictsChildren(&p); !reflect.DeepEqual(got, want) {
			t.Fatalf("children: got %#v, want %#v", got, want)
		}
	}
	check()
	p.Records.Insert("child", runtimeTestSession("child", "default", core.SessionStateRunning))
	p.Subagents.Insert("child", verdSubagentLink("parent", "child"))
	check()
	p.Subagents.Insert("child", verdSubagentLink("other", "child"))
	check()
	link := verdSubagentLink("other", "child")
	link.Kind = core.SubagentKindReviewer
	p.Subagents.Insert("child", link)
	check()
	p.Records.GetMut("child").Archived = true
	check()
	p.Records.GetMut("child").Archived = false
	check()
	managedBefore := &index.lists["other"][0]
	p.Records.GetMut("child").State = core.SessionStateStopped
	check()
	if &index.lists["other"][0] != managedBefore {
		t.Fatal("unrelated managed record update rebuilt sibling slice")
	}
	native := verdNative("native", true, core.NativeAgentStateRunning)
	p.NativeAgents.Insert(native.Agent.ViewID(), native)
	check()
	nativeParent := native.Agent.ParentViewID()
	nativeBefore := &index.lists[nativeParent][0]
	native.Agent.Name = "updated"
	p.NativeAgents.Insert(native.Agent.ViewID(), native)
	check()
	if &index.lists[nativeParent][0] != nativeBefore {
		t.Fatal("unrelated native summary update rebuilt sibling slice")
	}
	oldNativeID := native.Agent.ViewID()
	native.Agent.OwnerSessionID = "other"
	p.NativeAgents.Remove(oldNativeID)
	p.NativeAgents.Insert(native.Agent.ViewID(), native)
	check()
	p.NativeAgents.Remove(native.Agent.ViewID())
	p.Records.Remove("child")
	check()
	p.Subagents.Remove("child")
	check()
}

func TestMetadataSizeCacheMatchesJSON(t *testing.T) {
	var cache metadataSizeCache
	metadata := wiretypes.RuntimeMetadata{}
	check := func() {
		t.Helper()
		delta := wiretypes.RuntimeDelta{Metadata: &metadata}
		got, err := cache.deltaSize(delta)
		if err != nil {
			t.Fatal(err)
		}
		encoded, err := core.SerdeJSON(delta)
		if err != nil {
			t.Fatal(err)
		}
		if got != len(encoded) {
			t.Fatalf("size got %d want %d", got, len(encoded))
		}
	}
	check()
	var cards core.SnapshotMap[string, wiretypes.NotificationCard]
	metadata.NotificationCards = &cards
	check()
	metadata.SessionAttention.Insert("a<&", core.SessionAttentionUnknown)
	metadata.UnreadFrontiers.Insert("a", 12)
	metadata.FormHolders.Insert("a", "b")
	metadata.NotificationDismissals.Insert("a", core.NotificationDismissalReadThrough{Value: 42})
	cards.Insert("a", wiretypes.NotificationCard{})
	metadata.NotificationCards = &cards
	check()
	metadata.SessionAttention.Insert("b", core.SessionAttentionUnknown)
	metadata.UnreadFrontiers.Insert("a", 10000)
	check()
	metadata.SessionAttention.Remove("a<&")
	metadata.SessionAttention.Remove("b")
	metadata.UnreadFrontiers.Remove("a")
	metadata.FormHolders.Remove("a")
	metadata.NotificationDismissals.Remove("a")
	cards.Remove("a")
	metadata.NotificationCards = &cards
	check()
	metadata.NotificationCards = nil
	check()
}

func TestIncrementalAttentionRelations(t *testing.T) {
	p := attnRuntime()
	for _, id := range []string{"other", "unrelated"} {
		p.Records.Insert(id, runtimeTestSession(id, "workspace", core.SessionStateRunning))
	}
	var empty wiretypes.RuntimeProjection
	attnUpdate(&empty, &p)
	steps := []func(*wiretypes.RuntimeProjection){
		func(p *wiretypes.RuntimeProjection) { p.Subagents.Insert("child", verdSubagentLink("parent", "child")) },
		func(p *wiretypes.RuntimeProjection) {
			p.Metadata.Reviews = []wiretypes.RuntimeReviewView{attnReview("child", core.TurnReviewPhaseCapturingDelta{})}
		},
		func(p *wiretypes.RuntimeProjection) {
			p.Metadata.Lifecycles = []wiretypes.RuntimeLifecycleView{feedResumeLifecycle("child")}
		},
		func(p *wiretypes.RuntimeProjection) { p.Subagents.Insert("child", verdSubagentLink("other", "child")) },
		func(p *wiretypes.RuntimeProjection) { p.Subagents.Remove("child") },
		func(p *wiretypes.RuntimeProjection) { p.Metadata.Reviews = nil; p.Metadata.Lifecycles = nil },
	}
	for i, edit := range steps {
		next := p
		edit(&next)
		attnUpdate(&p, &next)
		full := projectStates(&next, attnRecordIDs(&next), nil, nil)
		if got := attnValues(next.Metadata.SessionAttention); !reflect.DeepEqual(got, full.states) {
			t.Fatalf("step %d: attention got %v want %v", i, got, full.states)
		}
		if got := attnValues(next.Metadata.FormHolders); !reflect.DeepEqual(got, full.holders) {
			t.Fatalf("step %d: holders got %v want %v", i, got, full.holders)
		}
		if got := attnValues(*next.Metadata.NotificationCards); !reflect.DeepEqual(got, full.cards) {
			t.Fatalf("step %d: cards got %v want %v", i, got, full.cards)
		}
		p = next
	}
}

func TestCaptureRuntimeUnchangedAndNotice(t *testing.T) {
	const child = "MJ_TEST_CAPTURE_INCREMENTAL"
	if os.Getenv(child) == "" {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName("mj_daemon::capture", t.Name())).Env(child, "1").Env("MJ_INSTANCE", "capture-incremental").IsolatedStore(t.TempDir()))
		return
	}
	installIsolatedWriter(t)
	state := testRuntimeState(t)
	first, err := state.captureRuntime()
	if err != nil {
		t.Fatal(err)
	}
	held := state.feed.Lock().lastInputs
	state.feed.Unlock()
	second, err := state.captureRuntime()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(first, second) {
		t.Fatalf("unchanged cursor: %v != %v", first, second)
	}
	after := state.feed.Lock().lastInputs
	state.feed.Unlock()
	if held != after {
		t.Fatal("unchanged capture did not take fast path")
	}
	expired := time.Now().Add(-CapacityPollInterval - time.Second)
	history := state.feed.Lock()
	history.installedEngines.checkedAt = &expired
	state.feed.Unlock()
	if _, err := state.captureRuntime(); err != nil {
		t.Fatal(err)
	}
	refreshed := state.feed.Lock().lastInputs
	state.feed.Unlock()
	if refreshed == after {
		t.Fatal("expired installed-engines cache did not bypass capture fast path")
	}
	state.pushPublicNotice("", "incremental capture test")
	third, err := state.captureRuntime()
	if err != nil {
		t.Fatal(err)
	}
	if third.Sequence <= second.Sequence {
		t.Fatalf("notice did not advance cursor: %v -> %v", second, third)
	}
}

func TestLiveActivityIndexedMatchesFullScan(t *testing.T) {
	var p wiretypes.RuntimeProjection
	for _, id := range []string{"failed", "unreachable", "muted", "work", "parked", "archived", "card", "idle", "missingVerdict"} {
		p.Records.Insert(id, runtimeTestSession(id, "default", core.SessionStateRunning))
	}
	p.Records.GetMut("muted").NotificationsIgnored = true
	p.Records.GetMut("archived").Archived = true
	p.Records.GetMut("parked").State = core.SessionStateParked
	for id, a := range map[string]core.SessionAttention{"failed": core.SessionAttentionFailed, "unreachable": core.SessionAttentionUnreachable, "archived": core.SessionAttentionFailed} {
		p.Metadata.SessionAttention.Insert(id, a)
		p.ActivityFailureTimes.Insert(id, 123)
	}
	card := wiretypes.NotificationCard{Entries: []core.NotificationStackEntry{{CompletedOrdinal: 1, Message: core.EntryMessageNone{}}}}
	cards := core.NewSnapshotMap[string, wiretypes.NotificationCard]()
	p.Metadata.NotificationCards = &cards
	for _, id := range []string{"parked", "archived", "card", "failed", "missing"} {
		cards.Insert(id, card)
	}
	p.ActivityMutedCards.Insert("muted", card)
	p.ActivityWork = map[string]core.WorkCompleteNotice{}
	for _, id := range []string{"muted", "work", "missingVerdict", "failed", "archived"} {
		p.ActivityWork[id] = core.WorkCompleteNotice{EpisodeID: id}
		if id != "missingVerdict" {
			p.Verdicts.Insert(id, wiretypes.SessionVerdict{SubtreeIdle: true})
		}
	}
	var previous map[string]struct{}
	check := func(count int) {
		t.Helper()
		want := p
		stampWorkComplete(&want, p.ActivityWork)
		previous = stampWorkCompleteIncremental(&p, p.ActivityWork, previous)
		for id := range p.Records.Keys() {
			if !reflect.DeepEqual(p.Verdicts.GetShared(id), want.Verdicts.GetShared(id)) {
				t.Fatalf("verdict mismatch for %s", id)
			}
		}
		p.ActivityIndexed = true
		want.ActivityIndexed = false
		if got, scan := liveActivity(&p), liveActivity(&want); len(got) != count || !reflect.DeepEqual(got, scan) {
			t.Fatalf("indexed %+v, scan %+v", got, scan)
		}
	}
	check(7)
	p.Records.GetMut("work").NotificationsIgnored = true
	check(7)
	p.Records.GetMut("work").NotificationsIgnored = false
	check(7)
	p.ActivityWork = nil
	p.Metadata.NotificationCards = nil
	p.ActivityMutedCards.Remove("muted")
	for id := range p.ActivityFailureTimes.Keys() {
		p.ActivityFailureTimes.Remove(id)
		p.Metadata.SessionAttention.Remove(id)
	}
	check(0)
}

func TestLiveActivityIndexTransitions(t *testing.T) {
	var idx liveActivityIndex
	p := wiretypes.RuntimeProjection{ActivityIndexed: true}
	check := func() {
		t.Helper()
		before := idx.cachedEvents
		changed := idx.update(&p)
		want := liveActivity(&p)
		if !reflect.DeepEqual(idx.cachedEvents, want) || changed == reflect.DeepEqual(before, want) {
			t.Fatalf("changed %v events %+v want %+v", changed, idx.cachedEvents, want)
		}
	}
	p.Records.Insert("z", runtimeTestSession("z", "default", core.SessionStateError))
	p.Metadata.SessionAttention.Insert("z", core.SessionAttentionFailed)
	p.ActivityFailureTimes.Insert("z", 11)
	check()
	p.Metadata.NotificationDismissals.Insert("z", core.NotificationDismissalFailure{Value: core.FailureIdentity{Generation: 4}})
	check()
	seq := idx.seq
	if n := testing.AllocsPerRun(20, func() { p.Revision++; idx.update(&p) }); n != 0 || idx.seq != seq {
		t.Fatalf("unrelated tick allocated %v times or changed seq", n)
	}
	verdInsertRunningSession(&p, "a")
	w := core.WorkCompleteNotice{EpisodeID: "episode"}
	p.ActivityWork = map[string]core.WorkCompleteNotice{"a": w}
	p.Verdicts.Insert("a", wiretypes.SessionVerdict{WorkComplete: &w})
	check()
	p.Records.GetMut("a").NotificationsIgnored = true
	p.Verdicts.Remove("a")
	check()
	p.ActivityMutedCards.Insert("a", wiretypes.NotificationCard{Entries: []core.NotificationStackEntry{{CompletedOrdinal: 1}}})
	check()
	p.DecisionCards.Insert("d", core.DecisionCard{DecisionID: "d", SessionID: "z"})
	p.ActivityForms = []core.ActivityFeedEntry{{Kind: core.ActivityForm, SessionID: "a"}}
	p.ActivityLaunches = []core.ActivityFeedEntry{{Kind: core.ActivityLaunch, LaunchID: "l"}}
	check()
	p.ActivityLaunches = nil
	p.Records.GetMut("z").Archived = true
	check()
	p.ActivityForms = nil
	p.DecisionCards.Remove("d")
	p.Records.Remove("a")
	check()
}

func TestCachedPriorityMatchesFresh(t *testing.T) {
	h := runtimeHistory{incarnation: "i"}
	feed := &core.ActivityFeed{}
	var p wiretypes.RuntimeProjection
	verdInsertRunningSession(&p, "s")
	check := func() {
		t.Helper()
		h.projectPriority(&p, feed, nil)
		fresh := runtimeHistory{incarnation: h.incarnation, activityRows: h.activityRows}
		want := p
		fresh.projectPriority(&want, feed, nil)
		want.PriorityNotifications.Revision = p.PriorityNotifications.Revision
		want.PriorityActivity.Revision = p.PriorityActivity.Revision
		if !reflect.DeepEqual(p.PriorityNotifications, want.PriorityNotifications) || !reflect.DeepEqual(p.PriorityActivity, want.PriorityActivity) {
			t.Fatalf("priority %+v %+v want %+v %+v", p.PriorityNotifications, p.PriorityActivity, want.PriorityNotifications, want.PriorityActivity)
		}
		h.full = p
	}
	check()
	p.Verdicts.Insert("s", wiretypes.SessionVerdict{Working: true})
	check()
	w := core.WorkCompleteNotice{EpisodeID: "e", ReplyID: "r"}
	p.Verdicts.Insert("s", wiretypes.SessionVerdict{WorkComplete: &w})
	check()
	e := core.ActivityFeedEntry{Kind: core.ActivityWorkComplete, SessionID: "s", EpisodeID: "e", Seq: 3}
	h.activityRows = map[string]store.ActivityRow{activityKey(e): {ActivityFeedEntry: e}}
	check()
	if len(p.PriorityNotifications.Items) != 1 || p.PriorityNotifications.Items[0].Seq != 3 {
		t.Fatal("new Activity sequence missing")
	}
	var tail wiretypes.SessionTail
	for _, n := range []uint64{10, 11} {
		tail.Items.Insert(wiretypes.TailKey{Position: 1, StableID: "r"}.MapKey(), &core.TranscriptItem{StableID: "r", Position: 1, LatestContentEventOrdinal: &n})
		p.Transcripts.Insert("s", tail)
		check()
	}
	p.Verdicts.Remove("s")
	check()
	p.DecisionCards.Insert("d", core.DecisionCard{SessionID: "s", DecisionID: "d"})
	check()
	p.LiveFormSessions.Insert("s", struct{}{})
	p.ActivityForms = []core.ActivityFeedEntry{{Kind: core.ActivityForm, SessionID: "s", Holder: "s", RequestID: "q"}}
	check()
	p.DecisionCards.Remove("d")
	check()
}

func TestCachedOwnVerdictsMatchTraversal(t *testing.T) {
	var p, prev wiretypes.RuntimeProjection
	var cache ownVerdictCache
	committed := &store.CommittedState{}
	now := int64(100)
	check := func() {
		t.Helper()
		now++
		want := p
		projectActivityWithChildren(&want, &prev, committed, committed, nil, now, nil)
		projectActivityWithChildren(&p, &prev, committed, committed, nil, now, &cache)
		if !p.Verdicts.Equal(want.Verdicts, sessionVerdictsEqual) || !p.DashboardIdle.Equal(want.DashboardIdle, deepEqualValues[wiretypes.DashboardIdleSnapshot]) {
			t.Fatal("cached family verdict differs")
		}
		prev = p
	}
	verdInsertRunningSession(&p, "parent")
	verdInsertManagedChild(&p)
	check()
	for _, state := range []core.SessionState{core.SessionStateParked, core.SessionStateStopped} {
		p.Records.GetMut("child").State = state
		check()
		p.Sessions.GetMut("parent").Connected = !p.Sessions.GetShared("parent").Connected
		check()
	}
	p.Metadata.Reviews = []wiretypes.RuntimeReviewView{{SessionID: "child", Phase: core.TurnReviewPhaseRunning{}}}
	check()
	p.Metadata.Config = core.NewSharedSnapshot(core.DefaultConfig())
	check()
	p.Metadata.Workspaces = make([]core.WorkspaceRecord, 2)
	check()
	p.Metadata.Reviews = nil
	p.Records.GetMut("child").State = core.SessionStateRunning
	p.Subagents.GetMut("child").HandbackTool = true
	p.Sessions.GetMut("child").Connected = true
	editOperational(t, &p, "child", func(live *core.RelayOperationalState) {
		live.HarnessTurn = nil
		live.WorkLiveness = &core.WorkLiveness{CompletedOrdinal: 12, Alive: 1, CheckedAtMs: 100}
	})
	check()
	now += 100000
	p.Sessions.GetMut("parent").Connected = !p.Sessions.GetShared("parent").Connected
	check()
	if _, ok := cache["child"]; ok {
		t.Fatal("cached clock-dependent worker")
	}
}
