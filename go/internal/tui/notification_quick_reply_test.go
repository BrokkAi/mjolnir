package tui

import (
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func quickReplyAnswerDashboard() *DashboardState {
	d := decisionCardOnlyDashboard()
	feed := core.ActivityFeed{Revision: 1, HighWaterSeq: 2}
	for _, ordinal := range []uint64{1, 3} {
		entry := core.ActivityFeedEntry{
			Seq:       ordinal,
			SessionID: "d1",
			Kind:      core.ActivityCompletion,
			Completion: &core.NotificationStackEntry{
				CompletedOrdinal: ordinal,
				CompletedAtMs:    int64(ordinal),
				Kind:             core.NotificationKindImportant,
				Message:          core.EntryMessageNone{},
				Relevance:        &core.TurnRelevance{Answer: true},
			},
		}
		feed.Entries = append(feed.Entries, entry)
		feed.Answers = append(feed.Answers, entry)
	}
	d.SetActivityFeed(&feed)
	d.SetPriorityTab(PriorityTabDecisions)
	d.ShowPriority()
	d.focus = FocusNotifications
	return d
}

func quickReplyWorkCompleteDashboard(episodeID string) *DashboardState {
	d := priorityDashboard()
	verdict := d.verdict("d1")
	verdict.OwnIdle, verdict.SubtreeIdle = true, true
	verdict.WorkComplete = &core.WorkCompleteNotice{EpisodeID: episodeID, IdleSinceMs: 100}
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

func answerEntry(ordinal uint64) func(NotificationEntry) bool {
	return func(entry NotificationEntry) bool {
		target, ok := entry.target.(core.NotificationDismissalAnswer)
		return ok && target.CompletedOrdinal == ordinal
	}
}

func workCompleteEntry(episodeID string) func(NotificationEntry) bool {
	return func(entry NotificationEntry) bool {
		return entry.workComplete != nil && entry.workComplete.EpisodeID == episodeID
	}
}

func TestNotificationQuickReplyAnswerDismissal(t *testing.T) {
	t.Run("Accepted", func(t *testing.T) {
		d := quickReplyAnswerDashboard()
		reply := sendQuickReplyForTest(t, d, answerEntry(1), "follow up")
		handled, dismissal := d.NotificationReplyFinished(reply.SessionID, reply.Prompt.CommandID, nil)
		if !handled || dismissal == nil {
			t.Fatalf("accepted reply produced no dismissal: handled %v, dismissal %#v", handled, dismissal)
		}
		wantTarget := core.NotificationDismissalAnswer{CompletedOrdinal: 1}
		if dismissal.SessionID != "d1" || dismissal.Target != wantTarget || !dismissal.Quiet {
			t.Fatalf("dismissal = %#v", dismissal)
		}
		detail := mutableSessionDetail(d, "d1")
		if !detail.answerDismissals[1] || detail.answerDismissals[3] {
			t.Fatalf("answer dismissals = %#v", detail.answerDismissals)
		}
		if duplicate := d.dismissRepliedCard(reply.Card); duplicate != nil {
			t.Fatalf("pending answer accepted a duplicate dismissal: %#v", duplicate)
		}
		if d.notificationTargetPending("d1", core.NotificationDismissalAnswer{CompletedOrdinal: 3}) {
			t.Fatal("sibling answer was dismissed")
		}
	})
	t.Run("Failure", func(t *testing.T) {
		d := quickReplyAnswerDashboard()
		reply := sendQuickReplyForTest(t, d, answerEntry(1), "keep me")
		handled, dismissal := d.NotificationReplyFinished(reply.SessionID, reply.Prompt.CommandID, errors.New("refused"))
		if !handled || dismissal != nil {
			t.Fatalf("failed reply dismissal = %#v", dismissal)
		}
		if d.notificationTargetPending("d1", core.NotificationDismissalAnswer{CompletedOrdinal: 1}) {
			t.Fatal("failed reply dismissed an answer")
		}
		quickReply := d.quickReplyMut("d1")
		if !slices.ContainsFunc(quickReply.recoverable, func(unsent RecoverableReply) bool {
			return unsent.text == "keep me" && unsent.error != nil && *unsent.error == "refused"
		}) {
			t.Fatalf("unsent reply = %#v", quickReply.recoverable)
		}
	})
}

func TestWorkCompleteQuickReplyDismissal(t *testing.T) {
	t.Run("Accepted", func(t *testing.T) {
		d := quickReplyWorkCompleteDashboard("episode-1")
		reply := sendQuickReplyForTest(t, d, workCompleteEntry("episode-1"), "follow up")
		handled, dismissal := d.NotificationReplyFinished(reply.SessionID, reply.Prompt.CommandID, nil)
		if !handled || dismissal == nil {
			t.Fatalf("accepted reply produced no dismissal: handled %v, dismissal %#v", handled, dismissal)
		}
		target := core.NotificationDismissalWorkComplete{EpisodeID: "episode-1"}
		if dismissal.SessionID != "d1" || dismissal.Target != target || !dismissal.Quiet {
			t.Fatalf("dismissal = %#v", dismissal)
		}
		if slices.ContainsFunc(d.priorityDeck(), workCompleteEntry("episode-1")) {
			t.Fatal("submitted work-complete episode remains visible")
		}
		if duplicate := d.dismissRepliedCard(reply.Card); duplicate != nil {
			t.Fatalf("pending episode accepted a duplicate dismissal: %#v", duplicate)
		}
		d.NotificationDismissalFinishedQuiet("d1", target, 10, true, nil)
		accepted, ok := mutableSessionDetail(d, "d1").workCompleteDismissal.(NotificationDismissalStateAccepted)
		if !ok || accepted.Target != target || accepted.Ordinal != 10 {
			t.Fatalf("work-complete dismissal = %#v", mutableSessionDetail(d, "d1").workCompleteDismissal)
		}
	})
	t.Run("RotatedEpisode", func(t *testing.T) {
		d := quickReplyWorkCompleteDashboard("old")
		reply := sendQuickReplyForTest(t, d, workCompleteEntry("old"), "follow up")
		verdict := d.verdict("d1")
		verdict.WorkComplete = &core.WorkCompleteNotice{EpisodeID: "new", IdleSinceMs: 200}
		d.setSessionVerdict("d1", verdict)
		handled, dismissal := d.NotificationReplyFinished(reply.SessionID, reply.Prompt.CommandID, nil)
		if !handled || dismissal != nil {
			t.Fatalf("rotated episode dismissal = %#v", dismissal)
		}
		if !slices.ContainsFunc(d.priorityDeck(), workCompleteEntry("new")) {
			t.Fatal("new episode was dismissed")
		}
	})
	t.Run("Failure", func(t *testing.T) {
		d := quickReplyWorkCompleteDashboard("episode-1")
		reply := sendQuickReplyForTest(t, d, workCompleteEntry("episode-1"), "keep me")
		handled, dismissal := d.NotificationReplyFinished(reply.SessionID, reply.Prompt.CommandID, errors.New("refused"))
		if !handled || dismissal != nil {
			t.Fatalf("failed reply dismissal = %#v", dismissal)
		}
		if d.notificationTargetPending("d1", core.NotificationDismissalWorkComplete{EpisodeID: "episode-1"}) {
			t.Fatal("failed reply dismissed work complete")
		}
		if !slices.ContainsFunc(d.priorityDeck(), workCompleteEntry("episode-1")) {
			t.Fatal("failed reply hid work complete")
		}
		if !slices.ContainsFunc(d.quickReplyMut("d1").recoverable, func(unsent RecoverableReply) bool {
			return unsent.text == "keep me" && unsent.error != nil && *unsent.error == "refused"
		}) {
			t.Fatal("failed work-complete reply is not recoverable")
		}
	})
}

func TestNotificationQuickReplyOtherTargetsDoNotDismiss(t *testing.T) {
	tests := []struct {
		name      string
		dashboard *DashboardState
		matches   func(NotificationEntry) bool
	}{
		{
			name:      "Question",
			dashboard: notificationsPaneDashboard(),
			matches: func(entry NotificationEntry) bool {
				_, ok := entry.target.(core.NotificationDismissalQuestion)
				return ok
			},
		},
		{
			name:      "Stack",
			dashboard: publishedDashboard(),
			matches: func(entry NotificationEntry) bool {
				_, ok := entry.target.(core.NotificationDismissalStack)
				return ok
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			test.dashboard.focus = FocusNotifications
			reply := sendQuickReplyForTest(t, test.dashboard, test.matches, "follow up")
			handled, dismissal := test.dashboard.NotificationReplyFinished(reply.SessionID, reply.Prompt.CommandID, nil)
			if !handled || dismissal != nil {
				t.Fatalf("%s reply dismissal = %#v", test.name, dismissal)
			}
		})
	}
}

func TestNotificationQuietDismissalRecognizesOnlyStaleCode(t *testing.T) {
	staleCode := core.NotificationStaleCode
	tests := []struct {
		name  string
		err   error
		stale bool
	}{
		{name: "HTTP", err: &client.HttpApiError{Status: http.StatusConflict, Code: &staleCode, Message: "stale"}, stale: true},
		{name: "Refusal", err: core.RefusalPreconditionf("stale").WithCode(core.NotificationStaleCode), stale: true},
		{name: "GenericConflict", err: &client.HttpApiError{Status: http.StatusConflict, Message: "conflict"}},
		{name: "ServerFailure", err: &client.HttpApiError{Status: http.StatusInternalServerError, Message: "failed"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			d := quickReplyWorkCompleteDashboard("episode-1")
			d.ShareNotices(chat.NewNotices())
			d.SetNotice("existing notice")
			target := core.NotificationDismissalWorkComplete{EpisodeID: "episode-1"}
			d.submitNotificationTarget("d1", target)
			d.NotificationDismissalFinishedQuiet("d1", target, 12, true, test.err)
			detail := mutableSessionDetail(d, "d1")
			notice, _ := d.Notice()
			if test.stale {
				accepted, ok := detail.workCompleteDismissal.(NotificationDismissalStateAccepted)
				if !ok || accepted.Target != target || accepted.Ordinal != 12 {
					t.Fatalf("stale dismissal = %#v", detail.workCompleteDismissal)
				}
				if notice != "existing notice" {
					t.Fatalf("stale dismissal notice = %q", notice)
				}
				if slices.ContainsFunc(d.priorityDeck(), workCompleteEntry("episode-1")) {
					t.Fatal("accepted stale episode is visible before its runtime delta")
				}
				return
			}
			if detail.workCompleteDismissal != nil {
				t.Fatalf("failed dismissal remains pending: %#v", detail.workCompleteDismissal)
			}
			if !strings.Contains(notice, "Could not dismiss notification:") {
				t.Fatalf("failed dismissal notice = %q", notice)
			}
		})
	}
}
