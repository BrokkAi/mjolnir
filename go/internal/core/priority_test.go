package core

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestPrioritySubjects(t *testing.T) {
	for _, tc := range []struct {
		subject, kind, id string
		ordinal           uint64
		ok                bool
	}{
		{PriorityReplyItemID("s", "agent:a:b"), "reply", "agent:a:b", 0, true},
		{PriorityTurnItemID("s", "ep:a"), "turn", "ep:a", 0, true},
		{PriorityAnswerOrdinalItemID("s", 12), "answer", "", 12, true},
		{"answer:s:012", "", "", 0, false}, {"reply:other:id", "", "", 0, false},
	} {
		kind, id, ordinal, ok := ParsePriorityFollowUpSubject("s", tc.subject)
		if kind != tc.kind || id != tc.id || ordinal != tc.ordinal || ok != tc.ok {
			t.Fatalf("%q: %q %q %d %v", tc.subject, kind, id, ordinal, ok)
		}
	}
	if PriorityFormItemID(PriorityKindForm, "a:b", true, "c", 1) == PriorityFormItemID(PriorityKindForm, "a", true, "b:c", 1) {
		t.Fatal("form subjects collide")
	}
}

func TestPriorityTerminalActivity(t *testing.T) {
	a := &PriorityActivity{Revision: 3, ReadThroughSeq: 4, HighWaterSeq: 7, UnreadCount: 1, Items: []PriorityItem{{Kind: PriorityKindLaunch}, {Kind: PriorityKindFollowUp, Seq: 7}}}
	b := TerminalPriorityActivity(a)
	if b == a || len(b.Items) != 1 || b.Items[0].Seq != 7 || b.Revision != 3 || b.ReadThroughSeq != 4 || b.HighWaterSeq != 7 || b.UnreadCount != 1 {
		t.Fatalf("terminal activity: %+v", b)
	}
	if TerminalPriorityActivity(b) != b || TerminalPriorityActivity(nil) != nil {
		t.Fatal("unnecessary copy")
	}
}

func TestPriorityCoalescingAndVisibility(t *testing.T) {
	answer := ActivityFeedEntry{Seq: 42, Kind: ActivityCompletion, SessionID: "s", CreatedAtMs: 20, Completion: &NotificationStackEntry{CompletedOrdinal: 5, Message: EntryMessageFound{Value: "agent:r"}, MessageRevision: 7, Relevance: &TurnRelevance{Answer: true, Importance: 3}}}
	work := ActivityFeedEntry{Seq: 40, Kind: ActivityWorkComplete, SessionID: "s", CreatedAtMs: 10, EpisodeID: "ep", ReplyID: "agent:r"}
	notice := &WorkCompleteNotice{EpisodeID: "ep", ReplyID: "agent:r", IdleSinceMs: 10, CompletedOrdinal: 5}
	session := PriorityProjectionSession{Record: SessionRecord{ID: "s", State: SessionStateRunning}, DecisionVisible: true, WorkComplete: notice, LiveWorkComplete: notice, ContentRevisions: map[string]uint64{"agent:r": 9}}
	for _, reverse := range []bool{false, true} {
		entries := []ActivityFeedEntry{work, answer}
		if reverse {
			entries = []ActivityFeedEntry{answer, work}
			entries[0].Seq = 40
			entries[1].Seq = 42
		}
		in := PriorityProjectionInput{Incarnation: "i", Sessions: map[string]PriorityProjectionSession{"s": session}, Feed: &ActivityFeed{Entries: entries, Answers: []ActivityFeedEntry{answer}, ReadThroughSeq: 40, HighWaterSeq: 42}}
		d, a := ProjectPriority(in)
		if len(d.Items) != 1 || d.Items[0].ID != "reply:s:agent:r" || d.Items[0].CreatedAtMs != 10 || len(d.Items[0].Reasons) != 2 || d.Items[0].Message.Revision != 9 {
			t.Fatalf("decisions: %+v", d)
		}
		if len(a.Items) != 1 || a.Items[0].Seq != 40 || a.Items[0].UnreadSeq != 42 || a.Items[0].Historical || a.UnreadCount != 1 {
			t.Fatalf("activity: %+v", a)
		}
		if a.Items[0].Actions.Dismiss || a.Items[0].Actions.IgnoreFollowUps || a.Items[0].Actions.Skip || a.Items[0].Actions.AckWorkOnOpen {
			t.Fatalf("activity actions: %+v", a.Items[0].Actions)
		}
		in.Sessions["s"] = func() PriorityProjectionSession { s := session; s.Record.WorkCompleteIgnored = true; return s }()
		d, a = ProjectPriority(in)
		if d.Count != 0 || len(a.Items) != 1 || a.Items[0].Historical || !a.Items[0].Actions.Suspend {
			t.Fatalf("ignored: %+v %+v", d, a)
		}
		in.Sessions["s"] = func() PriorityProjectionSession { s := session; s.Record.NotificationsIgnored = true; return s }()
		d, a = ProjectPriority(in)
		if d.Count != 0 || len(a.Items) != 0 || a.UnreadCount != 0 {
			t.Fatalf("muted: %+v %+v", d, a)
		}
	}
}

func TestPriorityOrderingAndSelectors(t *testing.T) {
	s := PriorityProjectionSession{Record: SessionRecord{ID: "s", State: SessionStateRunning}, DecisionVisible: true, WorkComplete: &WorkCompleteNotice{EpisodeID: "e", IdleSinceMs: 5, CompletedOrdinal: 8}}
	other := PriorityProjectionSession{Record: SessionRecord{ID: "other", State: SessionStateRunning}, DecisionVisible: true, WorkComplete: &WorkCompleteNotice{EpisodeID: "ep", IdleSinceMs: 99}}
	ans := ActivityFeedEntry{Seq: 2, SessionID: "s", CreatedAtMs: 6, Completion: &NotificationStackEntry{CompletedOrdinal: 7, Message: EntryMessageNone{}, Relevance: &TurnRelevance{Answer: true}}}
	in := PriorityProjectionInput{Sessions: map[string]PriorityProjectionSession{"s": s, "other": other}, Cards: []DecisionCard{{SessionID: "s", DecisionID: "d", CreatedAtMs: 1}}, Feed: &ActivityFeed{Answers: []ActivityFeedEntry{ans}}}
	d, _ := ProjectPriority(in)
	if d.Count != 3 || len(d.WaitingSessionIDs) != 2 || d.WaitingSessionIDs[0] != "s" || d.Items[0].Kind != PriorityKindDecision || d.Items[1].ID != "answer:s:7" || d.Items[2].ID != "turn:other:ep" {
		t.Fatalf("ordering: %+v", d)
	}
	if d.Items[1].Message.ThroughOrdinal != 7 || d.Items[1].Message.MessageID != "" {
		t.Fatalf("selector: %+v", d.Items[1].Message)
	}
	s.Record.Archived = true
	in.Sessions["s"] = s
	d, _ = ProjectPriority(in)
	if d.Count != 1 || d.Items[0].SessionID != "other" {
		t.Fatalf("archived: %+v", d)
	}
}

func TestPriorityEvictedAndDuplicateRows(t *testing.T) {
	wc := &WorkCompleteNotice{EpisodeID: "ep", ReplyID: "r", IdleSinceMs: 5}
	session := PriorityProjectionSession{Record: SessionRecord{ID: "s", State: SessionStateRunning}, DecisionVisible: true, WorkComplete: wc, LiveWorkComplete: wc}
	answer := ActivityFeedEntry{Seq: 7, SessionID: "s", Kind: ActivityCompletion, CreatedAtMs: 8, Completion: &NotificationStackEntry{CompletedOrdinal: 10, Message: EntryMessageFound{Value: "r"}, MessageRevision: 11, Relevance: &TurnRelevance{Answer: true, Importance: 2}}}
	duplicate := answer
	duplicate.Seq = 9
	duplicate.CreatedAtMs = 9
	completion := *answer.Completion
	completion.MessageRevision = 12
	completion.Relevance = &TurnRelevance{Answer: true, Importance: 4}
	duplicate.Completion = &completion
	in := PriorityProjectionInput{Sessions: map[string]PriorityProjectionSession{"s": session}, Feed: &ActivityFeed{Entries: []ActivityFeedEntry{answer, duplicate}, Answers: []ActivityFeedEntry{answer, duplicate}, HighWaterSeq: 9}}
	d, a := ProjectPriority(in)
	if len(d.Items) != 1 || len(a.Items) != 1 || d.Items[0].CreatedAtMs != 5 || d.Items[0].Message.Revision != 12 || d.Items[0].Importance != 4 || a.Items[0].Seq != 7 || a.Items[0].UnreadSeq != 9 || a.Items[0].Historical || !a.Items[0].Actions.Suspend {
		t.Fatalf("duplicates: %+v %+v", d, a)
	}
	in.Feed.Entries = nil
	d, a = ProjectPriority(in)
	if len(d.Items) != 1 || len(a.Items) != 0 {
		t.Fatalf("evicted answer: %+v %+v", d, a)
	}
}

func TestPriorityFormsMuteAndCheckin(t *testing.T) {
	s := PriorityProjectionSession{Record: SessionRecord{ID: "s", State: SessionStateRunning}, DecisionVisible: true, WorkComplete: &WorkCompleteNotice{EpisodeID: "ep", IdleSinceMs: 10}}
	message := "prompt"
	in := PriorityProjectionInput{Sessions: map[string]PriorityProjectionSession{"s": s}, Forms: []ActivityFeedEntry{{SessionID: "s", Holder: "reviewer", RequestID: "review.reviewer.q", CreatedAtMs: 3, FormMessage: &message}, {SessionID: "s", Holder: "s", RequestID: "native", Native: true, CreatedAtMs: 4, FormMessage: &message}}, Cards: []DecisionCard{{SessionID: "s", DecisionID: "d", Kind: DecisionCardKindReviewCheckin, CreatedAtMs: 2}}, Feed: &ActivityFeed{Answers: []ActivityFeedEntry{{SessionID: "s", CreatedAtMs: 5, Completion: &NotificationStackEntry{CompletedOrdinal: 2, Message: EntryMessageNone{}, Relevance: &TurnRelevance{Answer: true}}}}}}
	d, _ := ProjectPriority(in)
	if d.Count != 4 || d.Items[0].Kind != PriorityKindNative || !d.Items[0].Actions.QuickReply || d.Items[1].Kind != PriorityKindElicitation || d.Items[1].ID != PriorityFormItemID(PriorityKindElicitation, "reviewer", false, "q", 0)+":t:3" || d.Items[2].Kind != PriorityKindDecision || d.Items[2].Actions.Dismiss || d.Items[3].Kind != PriorityKindFollowUp {
		t.Fatalf("forms: %+v", d)
	}
	in.Cards = append(in.Cards, DecisionCard{SessionID: "s", DecisionID: "ordinary", CreatedAtMs: 1})
	s.Record.NotificationsIgnored = true
	in.Sessions["s"] = s
	d, _ = ProjectPriority(in)
	if d.Count != 4 || d.Items[0].Kind != PriorityKindNative || d.Items[1].Kind != PriorityKindElicitation || !d.Items[2].ReviewCheckin || d.Items[3].DecisionID != "ordinary" {
		t.Fatalf("muted checkin: %+v", d)
	}
}

func TestPriorityActivityKindsAndActions(t *testing.T) {
	session := PriorityProjectionSession{Record: SessionRecord{ID: "s", State: SessionStateRunning}, DecisionVisible: true}
	prompt := "approve"
	in := PriorityProjectionInput{Sessions: map[string]PriorityProjectionSession{"s": session}, Cards: []DecisionCard{{SessionID: "s", DecisionID: "d", Headline: "choose"}}, Feed: &ActivityFeed{ReadThroughSeq: 1, HighWaterSeq: 6, Entries: []ActivityFeedEntry{
		{Seq: 1, SessionID: "s", Kind: ActivityDecision, DecisionID: "d", Headline: "choose"},
		{Seq: 2, SessionID: "s", Kind: ActivityResponse, DecisionID: "old", Headline: "old", Response: &ActivityResponseContent{Note: "yes"}},
		{Seq: 3, SessionID: "s", Kind: ActivityForm, Holder: "child", RequestID: "r", FormMessage: &prompt},
		{Seq: 4, SessionID: "s", Kind: ActivityFailure, Headline: "failed"},
		{Seq: 5, SessionID: "s", Kind: ActivityCompletion, Completion: &NotificationStackEntry{CompletedOrdinal: 7, Message: EntryMessageNone{}, Relevance: &TurnRelevance{Importance: 2}}},
		{Seq: 6, Kind: ActivityLaunch, LaunchID: "l", LaunchWorkspaceID: "w", Headline: "error"},
	}}}
	_, a := ProjectPriority(in)
	if len(a.Items) != 6 || a.UnreadCount != 4 || a.Items[0].Historical || !a.Items[0].Actions.OpenInNotifications || a.Items[1].Kind != PriorityKindResponse || a.Items[2].Kind != PriorityKindForm || a.Items[2].TargetSessionID != "child" || a.Items[3].Kind != PriorityKindFailure || a.Items[4].Kind != PriorityKindUpdate || a.Items[5].Kind != PriorityKindLaunch || a.Items[5].Actions.OpenSession {
		t.Fatalf("activity: %+v", a)
	}
	for _, item := range a.Items {
		if item.Actions.Dismiss || item.Actions.IgnoreFollowUps || item.Actions.AckWorkOnOpen || item.Actions.Skip {
			t.Fatalf("activity action: %+v", item)
		}
		if item.Message != nil && item.Message.MessageID != "" && item.Message.ThroughOrdinal != 0 {
			t.Fatalf("mixed selector: %+v", item)
		}
	}
}

func TestPriorityDecisionHeadlineAndActivityDiagnostics(t *testing.T) {
	headline := strings.Repeat("界", 100)
	in := PriorityProjectionInput{Sessions: map[string]PriorityProjectionSession{"s": {Record: SessionRecord{State: SessionStateRunning}, DecisionVisible: true}}, Cards: []DecisionCard{{SessionID: "s", DecisionID: "d", Headline: headline}}, Feed: &ActivityFeed{Entries: []ActivityFeedEntry{
		{SessionID: "s", Seq: 1, Kind: ActivityDecision, DecisionID: "d", Headline: headline},
		{SessionID: "s", Seq: 2, Kind: ActivityResponse, DecisionID: "d", Headline: headline},
		{SessionID: "s", Seq: 3, Kind: ActivityFailure, Headline: headline, FailureAttention: SessionAttentionUnreachable},
		{SessionID: "s", Seq: 4, Kind: ActivityFailure, FailureAttention: SessionAttentionFailed},
		{SessionID: "s", Seq: 5, Kind: ActivityFailure, FailureAttention: SessionAttentionUnreachable},
	}}}
	d, a := ProjectPriority(in)
	if len(d.Items) != 1 || d.Items[0].Headline != "" {
		t.Fatalf("decision: %+v", d)
	}
	if len(a.Items) != 5 || a.Items[0].Headline != headline || a.Items[1].Headline != headline || a.Items[2].Headline != headline || a.Items[2].FailureAttention != SessionAttentionUnreachable || a.Items[3].Headline != "" || a.Items[3].FailureAttention != SessionAttentionFailed || a.Items[4].Headline != "" || a.Items[4].FailureAttention != SessionAttentionUnreachable {
		t.Fatalf("activity: %+v", a)
	}
	for i := 0; i < 65; i++ {
		in.Cards = append(in.Cards, DecisionCard{SessionID: "s", DecisionID: fmt.Sprint(i), Headline: strings.Repeat("x", 128*1024)})
	}
	d, _ = ProjectPriority(in)
	data, err := json.Marshal(d)
	if err != nil || len(data) >= MaxFrameBytes/100 {
		t.Fatalf("decisions size %d: %v", len(data), err)
	}
}

func TestPriorityTextlessWorkHasNoMessage(t *testing.T) {
	notice := &WorkCompleteNotice{EpisodeID: "ep", CompletedOrdinal: 42, IdleSinceMs: 5}
	input := PriorityProjectionInput{Sessions: map[string]PriorityProjectionSession{"s": {Record: SessionRecord{State: SessionStateRunning}, DecisionVisible: true, WorkComplete: notice, LiveWorkComplete: notice}}, Feed: &ActivityFeed{Entries: []ActivityFeedEntry{{Kind: ActivityWorkComplete, SessionID: "s", EpisodeID: "ep", Seq: 1}}}}
	d, a := ProjectPriority(input)
	if len(d.Items) != 1 || d.Items[0].ID != "turn:s:ep" || d.Items[0].Message != nil || len(a.Items) != 1 || a.Items[0].Message != nil {
		t.Fatalf("textless: %+v %+v", d, a)
	}
	input.Sessions["s"] = PriorityProjectionSession{Record: SessionRecord{State: SessionStateRunning}, DecisionVisible: true}
	input.Feed.Answers = []ActivityFeedEntry{{SessionID: "s", Completion: &NotificationStackEntry{CompletedOrdinal: 42, Message: EntryMessageNone{}, Relevance: &TurnRelevance{Answer: true}}}}
	d, _ = ProjectPriority(input)
	if len(d.Items) != 1 || d.Items[0].Message == nil || d.Items[0].Message.ThroughOrdinal != 42 {
		t.Fatalf("answer: %+v", d)
	}
}

func TestPriorityFormOccurrences(t *testing.T) {
	s := PriorityProjectionSession{Record: SessionRecord{State: SessionStateRunning}, DecisionVisible: true}
	f := ActivityFeedEntry{SessionID: "s", Holder: "s", Kind: ActivityForm, RequestID: "q", CreatedAtMs: 5, OccurrenceSeq: 11, Seq: 2}
	input := PriorityProjectionInput{Sessions: map[string]PriorityProjectionSession{"s": s}, Forms: []ActivityFeedEntry{f}, Feed: &ActivityFeed{Entries: []ActivityFeedEntry{f}}}
	d, a := ProjectPriority(input)
	did, aid := d.Items[0].ID, a.Items[0].ID
	f.Historical = true
	input.Feed.Entries[0] = f
	_, a = ProjectPriority(input)
	if a.Items[0].ID != aid {
		t.Fatal("live form ID changed on historical transition")
	}
	f.Historical = false
	f.Seq = 3
	f.OccurrenceSeq = 12
	input.Forms[0] = f
	input.Feed.Entries = append(input.Feed.Entries, f)
	d, a = ProjectPriority(input)
	if d.Items[0].ID == did || a.Items[0].ID == a.Items[1].ID {
		t.Fatalf("reused form IDs: %+v %+v", d, a)
	}
}

func TestNativeAgentPendingOccurrenceLegacy(t *testing.T) {
	reqs := []ElicitationRequest{{ID: "q"}}
	view := NativeAgentView{Projection: MaterializedSessionEmpty("native"), PendingInputTimes: map[string]int64{"q": 7}}
	view.Projection.PendingElicitations = reqs
	view.ApplyActivity(7, &reqs)
	if view.PendingInputSeqs["q"] != 0 || view.NextPendingInputSeq != 0 {
		t.Fatalf("legacy occurrence changed: %+v", view)
	}
	empty := []ElicitationRequest{}
	view.ApplyActivity(7, &empty)
	view.ApplyActivity(7, &reqs)
	if view.PendingInputSeqs["q"] != 1 || view.NextPendingInputSeq != 1 {
		t.Fatalf("new occurrence: %+v", view)
	}
	view.ApplyActivity(7, &reqs)
	if view.PendingInputSeqs["q"] != 1 {
		t.Fatal("pending occurrence moved")
	}
}

func TestPriorityActivitySessionVisibility(t *testing.T) {
	s := PriorityProjectionSession{Record: SessionRecord{ID: "s", State: SessionStateRunning}, DecisionVisible: true}
	entries := []ActivityFeedEntry{
		{Seq: 1, SessionID: "s", Kind: ActivityCompletion, Completion: &NotificationStackEntry{CompletedOrdinal: 1, Message: EntryMessageNone{}}},
		{Seq: 2, SessionID: "s", Kind: ActivityWorkComplete, EpisodeID: "ep"},
		{Seq: 3, SessionID: "s", Kind: ActivityForm, Holder: "s", RequestID: "r"},
		{Seq: 4, SessionID: "s", Kind: ActivityFailure},
		{Seq: 5, SessionID: "s", Kind: ActivityDecision, DecisionID: "d"},
		{Seq: 6, SessionID: "s", Kind: ActivityResponse, DecisionID: "d"},
		{Seq: 7, SessionID: "s", Kind: ActivityLaunch, LaunchID: "l"},
		{Seq: 8, SessionID: "s", Kind: ActivityDecision, DecisionID: "check", ReviewCheckin: true},
		{Seq: 9, SessionID: "s", Kind: ActivityResponse, DecisionID: "check", ReviewCheckin: true},
		{Seq: 10, Kind: ActivityLaunch, LaunchID: "orphan"},
	}
	in := PriorityProjectionInput{Sessions: map[string]PriorityProjectionSession{"s": s}, Feed: &ActivityFeed{Entries: entries, HighWaterSeq: 10}}
	_, a := ProjectPriority(in)
	if len(a.Items) != 10 || a.UnreadCount != 8 {
		t.Fatalf("baseline: %+v", a)
	}
	s.Record.NotificationsIgnored = true
	in.Sessions["s"] = s
	_, a = ProjectPriority(in)
	if len(a.Items) != 6 || a.UnreadCount != 5 || a.Items[0].Kind != PriorityKindForm || a.Items[1].ID != "decision:d" || a.Items[2].ID != "response:d" || a.Items[3].ID != "decision:check" || a.Items[4].ID != "response:check" || a.Items[5].ID != "launch:orphan" {
		t.Fatalf("muted: %+v", a)
	}
	s.Record.Archived = true
	in.Sessions["s"] = s
	_, a = ProjectPriority(in)
	if len(a.Items) != 1 || a.Items[0].ID != "launch:orphan" || a.UnreadCount != 0 {
		t.Fatalf("archived: %+v", a)
	}
}

func TestPriorityLateAnswerKeepsWorkPosition(t *testing.T) {
	work := &WorkCompleteNotice{ReplyID: "agent:r1", EpisodeID: "ep", CompletedAtMs: 1000, IdleSinceMs: 2000}
	input := PriorityProjectionInput{Sessions: map[string]PriorityProjectionSession{
		"s":     {Record: SessionRecord{State: SessionStateRunning}, DecisionVisible: true, WorkComplete: work},
		"other": {Record: SessionRecord{State: SessionStateRunning}, DecisionVisible: true, WorkComplete: &WorkCompleteNotice{EpisodeID: "child", CompletedAtMs: 500, IdleSinceMs: 1500}},
	}, Feed: &ActivityFeed{}}
	recorded := uint64(4)
	input.RecordedSeq = func(e ActivityFeedEntry) uint64 {
		if e.Kind == ActivityWorkComplete && e.EpisodeID == "ep" {
			return recorded
		}
		return 0
	}
	before, _ := ProjectPriority(input)
	if len(before.Items) != 2 || before.Items[1].Seq != 4 || before.Items[0].ID != "turn:other:child" || before.Items[1].CreatedAtMs != 1000 || before.Items[0].CreatedAtMs != 1500 {
		t.Fatalf("before: %+v", before)
	}
	input.Feed.Answers = []ActivityFeedEntry{{Seq: 6, SessionID: "s", CreatedAtMs: 1000, Completion: &NotificationStackEntry{CompletedOrdinal: 1, Message: EntryMessageFound{Value: "agent:r1"}, Relevance: &TurnRelevance{Answer: true}}}}
	after, _ := ProjectPriority(input)
	if len(after.Items) != 2 || before.Items[0].ID != after.Items[0].ID || before.Items[1].ID != after.Items[1].ID || after.Items[1].Seq != 4 || after.Items[1].CreatedAtMs != 1000 {
		t.Fatalf("after: %+v", after)
	}
	recorded = 0
	if unrecorded, _ := ProjectPriority(input); unrecorded.Items[1].Seq != 6 {
		t.Fatalf("work not recorded yet: %+v", unrecorded)
	}
	child := input.Sessions["other"]
	child.WorkComplete.IdleSinceMs = 2000
	input.Sessions["other"] = child
	after, _ = ProjectPriority(input)
	if after.Items[0].ID != "turn:other:child" || after.Items[0].CreatedAtMs != 2000 {
		t.Fatalf("child-only: %+v", after)
	}
}

func TestPriorityActivityFormAndFailureLiveness(t *testing.T) {
	prompt1, prompt2, other := "first", "second", "other"
	session := PriorityProjectionSession{
		Record:          SessionRecord{ID: "s", State: SessionStateRunning},
		DecisionVisible: true,
		Attention:       SessionAttentionFailed,
		FailureGen:      2,
	}
	liveQ1 := ActivityFeedEntry{SessionID: "s", Holder: "child", Kind: ActivityForm, RequestID: "review.child.q", CreatedAtMs: 10, OccurrenceSeq: 1, FormMessage: &prompt1}
	liveQ2 := ActivityFeedEntry{SessionID: "s", Holder: "s", Kind: ActivityForm, RequestID: "other", CreatedAtMs: 10, OccurrenceSeq: 1, FormMessage: &other}
	feed := &ActivityFeed{
		HighWaterSeq: 5,
		Entries: []ActivityFeedEntry{
			{Seq: 1, SessionID: "s", Holder: "child", Kind: ActivityForm, RequestID: "q", CreatedAtMs: 10, OccurrenceSeq: 1, Historical: true, FormMessage: &prompt1},
			{Seq: 2, SessionID: "s", Holder: "child", Kind: ActivityForm, RequestID: "q", CreatedAtMs: 10, OccurrenceSeq: 1, FormMessage: &prompt1},
			{Seq: 3, SessionID: "s", Holder: "s", Kind: ActivityForm, RequestID: "other", CreatedAtMs: 10, OccurrenceSeq: 1, FormMessage: &other},
			{Seq: 4, SessionID: "s", Kind: ActivityFailure, FailureAttention: SessionAttentionFailed, FailureGen: 2, Headline: "boom"},
			{Seq: 5, SessionID: "s", Kind: ActivityFailure, FailureAttention: SessionAttentionFailed, FailureGen: 2, Historical: true, Headline: "old"},
		},
	}
	in := PriorityProjectionInput{
		Sessions: map[string]PriorityProjectionSession{"s": session},
		Forms:    []ActivityFeedEntry{liveQ1, liveQ2},
		Feed:     feed,
	}
	_, a := ProjectPriority(in)
	if len(a.Items) != 5 || !a.Items[0].Historical || a.Items[1].Historical || a.Items[2].Historical || a.Items[3].Historical || !a.Items[4].Historical {
		t.Fatalf("live forms/failure: %+v", a.Items)
	}

	// Reused request ID with a new occurrence at the same millisecond marks the
	// un-reconciled old row historical while keeping the unrelated form live.
	reused := liveQ1
	reused.OccurrenceSeq = 2
	reused.FormMessage = &prompt2
	in.Forms = []ActivityFeedEntry{reused, liveQ2}
	_, a = ProjectPriority(in)
	if !a.Items[1].Historical || a.Items[2].Historical {
		t.Fatalf("reused occurrence: %+v", a.Items)
	}

	// Dropping live forms and changing failure generation marks both historical.
	in.Forms = nil
	session.FailureGen = 3
	in.Sessions["s"] = session
	_, a = ProjectPriority(in)
	if !a.Items[1].Historical || !a.Items[2].Historical || !a.Items[3].Historical {
		t.Fatalf("dropped forms and new failure gen: %+v", a.Items)
	}

	// Clearing failure attention marks failure historical even with matching gen.
	session.FailureGen = 2
	session.Attention = SessionAttentionIdle
	in.Sessions["s"] = session
	_, a = ProjectPriority(in)
	if !a.Items[3].Historical {
		t.Fatalf("cleared failure attention stayed live: %+v", a.Items[3])
	}
}
