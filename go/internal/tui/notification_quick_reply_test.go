package tui

import (
	"slices"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func quickReplyAnswerDashboard(message core.EntryMessage, answer bool) *DashboardState {
	d := decisionCardOnlyDashboard()
	id := core.PriorityAnswerOrdinalItemID("d1", 7)
	ref := &core.PriorityMessageRef{ThroughOrdinal: 7}
	if found, ok := message.(core.EntryMessageFound); ok {
		id = core.PriorityReplyItemID("d1", found.Value)
		ref = &core.PriorityMessageRef{MessageID: found.Value}
	}
	item := core.PriorityItem{ID: id, SessionID: "d1", Kind: core.PriorityKindUpdate, Seq: 1, UnreadSeq: 1, Message: ref, Actions: core.PriorityActions{QuickReply: true, OpenSession: true}}
	var decisions []core.PriorityItem
	if answer {
		item.Kind = core.PriorityKindFollowUp
		item.Reasons = []core.PriorityReason{core.PriorityReasonAnswer}
		decisions = []core.PriorityItem{item}
	}
	d.SetPriority(&core.PriorityNotifications{Incarnation: testPriorityIncarnation, Revision: 1, Items: decisions, Count: len(decisions)},
		&core.PriorityActivity{Incarnation: testPriorityIncarnation, Revision: 1, HighWaterSeq: 1, UnreadCount: 1, Items: []core.PriorityItem{item}})
	d.ShowPriority()
	d.focus = FocusNotifications
	return d
}

func quickReplyWorkCompleteDashboard(replyID string) *DashboardState {
	d := priorityDashboard()
	id := core.PriorityTurnItemID("d1", "episode-1")
	var ref *core.PriorityMessageRef
	if replyID != "" {
		id = core.PriorityReplyItemID("d1", replyID)
		ref = &core.PriorityMessageRef{MessageID: replyID}
	}
	item := core.PriorityItem{ID: id, SessionID: "d1", Kind: core.PriorityKindFollowUp, EpisodeID: "episode-1", Message: ref, Reasons: []core.PriorityReason{core.PriorityReasonWorkComplete}, Actions: core.PriorityActions{QuickReply: true, Suspend: true, OpenSession: true}}
	d.SetPriority(&core.PriorityNotifications{Incarnation: testPriorityIncarnation, Revision: 1, Count: 1, Items: []core.PriorityItem{item}},
		&core.PriorityActivity{Incarnation: testPriorityIncarnation, Revision: 1, HighWaterSeq: 1, UnreadCount: 1, Items: []core.PriorityItem{item}})
	d.SetPriorityTab(PriorityTabNotifications)
	d.ShowPriority()
	d.focus = FocusNotifications
	return d
}

func sendQuickReplyForTest(t *testing.T, d *DashboardState, matches func(NotificationEntry) bool, text string) DashboardActionNotificationReply {
	t.Helper()
	deck := d.priorityDeck()
	index := slices.IndexFunc(deck, matches)
	if index < 0 {
		t.Fatal("quick-reply card is missing")
	}
	entry := deck[index]
	if !d.focusPriorityCard(entry.key()) {
		t.Fatal("quick-reply card cannot be focused")
	}
	gesture := d.gestureForNotification(&entry, CommandIdNotificationSend)
	gesture.text = text
	action, ok := d.activateNotification(&entry, gesture).(DashboardActionNotificationReply)
	if !ok {
		t.Fatal("quick reply was not submitted")
	}
	return action
}

func requireQuickReplyDismissItem(t *testing.T, reply DashboardActionNotificationReply, want string) {
	t.Helper()
	got := reply.Prompt.DismissPriorityItem
	if want == "" {
		if got != nil {
			t.Fatalf("dismiss priority item = %q, want nil", *got)
		}
		return
	}
	if got == nil || *got != want {
		t.Fatalf("dismiss priority item = %v, want %q", got, want)
	}
}

func answerNotificationEntry(entry NotificationEntry) bool {
	return entry.item.SessionID == "d1" && slices.Contains(entry.item.Reasons, core.PriorityReasonAnswer)
}

func workCompleteNotificationEntry(entry NotificationEntry) bool {
	return entry.item.SessionID == "d1" && entry.item.EpisodeID == "episode-1"
}

func TestNotificationQuickReplyCapturesAnswerSubject(t *testing.T) {
	t.Run("DecisionsReply", func(t *testing.T) {
		d := quickReplyAnswerDashboard(core.EntryMessageFound{Value: "message:with:colons"}, true)
		d.SetPriorityTab(PriorityTabNotifications)
		reply := sendQuickReplyForTest(t, d, answerNotificationEntry, "follow up")
		requireQuickReplyDismissItem(t, reply, "reply:d1:message:with:colons")
	})
	t.Run("DecisionsOrdinal", func(t *testing.T) {
		d := quickReplyAnswerDashboard(core.EntryMessageNone{}, true)
		d.SetPriorityTab(PriorityTabNotifications)
		reply := sendQuickReplyForTest(t, d, answerNotificationEntry, "follow up")
		requireQuickReplyDismissItem(t, reply, "answer:d1:7")
	})
	t.Run("RetainedActivityReply", func(t *testing.T) {
		d := quickReplyWorkCompleteDashboard("message-1")
		d.SetPriorityTab(PriorityTabActivity)
		deck := d.priorityDeck()
		index := slices.IndexFunc(deck, workCompleteNotificationEntry)
		if index < 0 || deck[index].item.Historical {
			t.Fatalf("retained Activity answer = %#v", deck)
		}
		reply := sendQuickReplyForTest(t, d, workCompleteNotificationEntry, "follow up")
		requireQuickReplyDismissItem(t, reply, "reply:d1:message-1")
		if availability := spec(CommandIdNotificationClear).available(d); availability != (AvailabilityHidden{}) {
			t.Fatalf("retained Activity answer offers manual Dismiss: %#v", availability)
		}
	})
}

func TestNotificationQuickReplyCapturesWorkCompleteSubject(t *testing.T) {
	t.Run("Reply", func(t *testing.T) {
		d := quickReplyWorkCompleteDashboard("reply:with:colons")
		reply := sendQuickReplyForTest(t, d, workCompleteNotificationEntry, "follow up")
		requireQuickReplyDismissItem(t, reply, "reply:d1:reply:with:colons")
	})
	t.Run("Turn", func(t *testing.T) {
		d := quickReplyWorkCompleteDashboard("")
		reply := sendQuickReplyForTest(t, d, workCompleteNotificationEntry, "follow up")
		requireQuickReplyDismissItem(t, reply, "turn:d1:episode-1")
	})
}

func TestQuickReplyWithoutFollowUpSubjectLeavesDismissalUnset(t *testing.T) {
	t.Run("ImportanceOnly", func(t *testing.T) {
		d := quickReplyAnswerDashboard(core.EntryMessageFound{Value: "message-1"}, false)
		d.SetPriorityTab(PriorityTabActivity)
		reply := sendQuickReplyForTest(t, d, func(entry NotificationEntry) bool {
			return entry.item.SessionID == "d1" && entry.item.Kind == core.PriorityKindUpdate
		}, "follow up")
		requireQuickReplyDismissItem(t, reply, "")
	})
	t.Run("NativeElicitation", func(t *testing.T) {
		d := publishedDashboard()
		item := core.PriorityItem{ID: "native:test", SessionID: "d1", TargetSessionID: "holder", Kind: core.PriorityKindNative, Form: &core.PriorityFormRef{Holder: "holder", RequestID: "req", Native: true, Message: "Confirm?"}, Actions: core.PriorityActions{QuickReply: true, Skip: true, OpenSession: true}}
		setTestPriority(d, []core.PriorityItem{item}, nil)
		d.SetPriorityTab(PriorityTabNotifications)
		reply := sendQuickReplyForTest(t, d, func(entry NotificationEntry) bool {
			return entry.item.Kind == core.PriorityKindNative
		}, "follow up")
		requireQuickReplyDismissItem(t, reply, "")
		if reply.SessionID != "holder" {
			t.Fatalf("destination = %q, want holder", reply.SessionID)
		}
	})
	t.Run("StandbyComposer", func(t *testing.T) {
		d := dashboardWithSession(runningSession())
		d.BeginSessionOperation("session-1", SessionOperationKindLaunching, nil)
		d.FocusSessions()
		d.HandleKey(key(tea.KeyEnter))
		d.HandleKey(key('h'))
		action, ok := d.HandleKey(key(tea.KeyEnter)).(DashboardActionQueueStartupPrompt)
		if !ok {
			t.Fatal("standby composer did not queue a startup prompt")
		}
		if action.Prompt.DismissPriorityItem != nil {
			t.Fatalf("standby dismissal subject = %q", *action.Prompt.DismissPriorityItem)
		}
	})
}
