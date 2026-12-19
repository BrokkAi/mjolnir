package tui

import (
	"slices"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func quickReplyAnswerDashboard(message core.EntryMessage, answer bool) *DashboardState {
	d := decisionCardOnlyDashboard()
	entry := core.ActivityFeedEntry{
		Seq:       1,
		SessionID: "d1",
		Kind:      core.ActivityCompletion,
		Completion: &core.NotificationStackEntry{
			CompletedOrdinal: 7,
			CompletedAtMs:    10,
			Kind:             core.NotificationKindImportant,
			Message:          message,
			Relevance:        &core.TurnRelevance{Answer: answer},
		},
	}
	feed := core.ActivityFeed{Revision: 1, HighWaterSeq: 1, Entries: []core.ActivityFeedEntry{entry}}
	if answer {
		feed.Answers = []core.ActivityFeedEntry{entry}
	}
	d.SetActivityFeed(&feed)
	d.ShowPriority()
	d.focus = FocusNotifications
	return d
}

func quickReplyWorkCompleteDashboard(replyID string) *DashboardState {
	d := priorityDashboard()
	verdict := d.verdict("d1")
	verdict.OwnIdle, verdict.SubtreeIdle = true, true
	verdict.WorkComplete = &core.WorkCompleteNotice{EpisodeID: "episode-1", ReplyID: replyID, IdleSinceMs: 100}
	d.setSessionVerdict("d1", verdict)
	d.SetPriorityTab(PriorityTabDecisions)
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
	action, ok := d.activateNotification(gesture).(DashboardActionNotificationReply)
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
	return entry.sessionID == "d1" && entry.answer
}

func workCompleteNotificationEntry(entry NotificationEntry) bool {
	return entry.sessionID == "d1" && entry.workComplete != nil && entry.workComplete.EpisodeID == "episode-1"
}

func TestNotificationQuickReplyCapturesAnswerSubject(t *testing.T) {
	t.Run("DecisionsReply", func(t *testing.T) {
		d := quickReplyAnswerDashboard(core.EntryMessageFound{Value: "message:with:colons"}, true)
		d.SetPriorityTab(PriorityTabDecisions)
		reply := sendQuickReplyForTest(t, d, answerNotificationEntry, "follow up")
		requireQuickReplyDismissItem(t, reply, "reply:d1:message:with:colons")
	})
	t.Run("DecisionsOrdinal", func(t *testing.T) {
		d := quickReplyAnswerDashboard(core.EntryMessageNone{}, true)
		d.SetPriorityTab(PriorityTabDecisions)
		reply := sendQuickReplyForTest(t, d, answerNotificationEntry, "follow up")
		requireQuickReplyDismissItem(t, reply, "answer:d1:7")
	})
	t.Run("RetainedActivityReply", func(t *testing.T) {
		d := quickReplyAnswerDashboard(core.EntryMessageFound{Value: "message-1"}, true)
		d.SetPriorityTab(PriorityTabActivity)
		deck := d.priorityDeck()
		index := slices.IndexFunc(deck, answerNotificationEntry)
		if index < 0 || deck[index].target != nil {
			t.Fatalf("retained Activity answer = %#v", deck)
		}
		reply := sendQuickReplyForTest(t, d, answerNotificationEntry, "follow up")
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
			return entry.sessionID == "d1" && !entry.answer
		}, "follow up")
		requireQuickReplyDismissItem(t, reply, "")
	})
	t.Run("NativeElicitation", func(t *testing.T) {
		d := publishedDashboard()
		d.SetPriorityTab(PriorityTabDecisions)
		reply := sendQuickReplyForTest(t, d, func(entry NotificationEntry) bool {
			return entry.published != nil && entry.published.Form != nil
		}, "follow up")
		requireQuickReplyDismissItem(t, reply, "")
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
