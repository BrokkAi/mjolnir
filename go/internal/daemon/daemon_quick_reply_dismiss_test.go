package daemon

import (
	"context"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func quickReplyAnswerRow(sessionID string, ordinal uint64, replyID string) store.ActivityRow {
	var message core.EntryMessage = core.EntryMessageNone{}
	if replyID != "" {
		message = core.EntryMessageFound{Value: replyID}
	}
	entry := core.ActivityFeedEntry{
		Seq:       ordinal,
		SessionID: sessionID,
		Kind:      core.ActivityCompletion,
		Completion: &core.NotificationStackEntry{
			CompletedOrdinal: ordinal,
			CompletedAtMs:    int64(ordinal),
			Kind:             core.NotificationKindImportant,
			Message:          message,
			Relevance:        &core.TurnRelevance{Answer: true},
		},
	}
	return store.ActivityRow{ActivityFeedEntry: entry, State: store.ActivityRetained}
}

func seedQuickReplyActivity(t *testing.T, state *RuntimeState, rows ...store.ActivityRow) {
	t.Helper()
	activity, err := store.LoadActivityState()
	if err != nil {
		t.Fatal(err)
	}
	before := cloneActivityState(activity)
	if activity.Rows == nil {
		activity.Rows = map[string]store.ActivityRow{}
	}
	for _, row := range rows {
		activity.Rows[activityKey(row.ActivityFeedEntry)] = row
	}
	activity.Revision++
	if err := store.CommitActivity(&before, activity); err != nil {
		t.Fatal(err)
	}
	state.activity.publish(activity)
}

func quickReplyAnswerPending(state *RuntimeState, sessionID string, ordinal uint64) bool {
	publication := state.activity.current.Load()
	if publication == nil {
		return false
	}
	for _, entry := range publication.feed.Answers {
		if entry.SessionID == sessionID && entry.Completion != nil && entry.Completion.CompletedOrdinal == ordinal {
			return true
		}
	}
	return false
}

func requireQuickReplyAnswerPending(t *testing.T, state *RuntimeState, sessionID string, ordinal uint64, want bool) {
	t.Helper()
	startupPollUntil(t, 5*time.Second, 5*time.Millisecond, "answer dismissal did not reach the activity publication", func() bool {
		return quickReplyAnswerPending(state, sessionID, ordinal) == want
	})
}

func openQuickReplyWork(t *testing.T, sessionID, episodeID, replyID string) {
	t.Helper()
	_, err := store.ApplyWorkCompleteTransitions([]store.WorkCompleteMutation{{Row: store.WorkCompleteRow{
		SessionID: sessionID,
		EpisodeID: episodeID,
		ReplyID:   replyID,
		State:     store.WorkCompleteStateOpen,
	}}})
	if err != nil {
		t.Fatal(err)
	}
}

func requireQuickReplyWorkState(t *testing.T, sessionID string, want store.WorkCompleteState) {
	t.Helper()
	startupPollUntil(t, 5*time.Second, 5*time.Millisecond, "work-complete dismissal did not reach the store", func() bool {
		rows, err := store.LoadWorkCompleteStates()
		return err == nil && rows[sessionID].State == want
	})
}

func TestQuickReplyStartupQueueValidatesAndPersistsDismissalSubject(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	manager := newTestRemoteManager(t, "session-1")
	state := durableRuntimeStateWithManager(t, manager)
	insertStartingSession(t, state, "")
	for index, item := range []string{"", "garbage", "answer:session-1:0", "reply:another-session:message"} {
		request := queuedPromptAction("invalid")
		request.CommandID = "invalid-" + string(rune('a'+index))
		request.DismissPriorityItem = &item
		err := state.TerminalQueueStartupPrompt(t.Context(), "session-1", request, startupCancellation(t))
		if err == nil {
			t.Fatalf("invalid dismissal subject %q was queued", item)
		}
		if _, ok := core.RefusalOf(err); !ok {
			t.Fatalf("invalid dismissal subject %q returned %T, want a refusal", item, err)
		}
		delivery, loadErr := store.LoadStartupDelivery(request.CommandID)
		if loadErr != nil || delivery != nil {
			t.Fatalf("invalid dismissal subject %q persisted %#v: %v", item, delivery, loadErr)
		}
	}
	item := "reply:session-1:message:with:colons"
	request := queuedPromptAction("valid")
	request.DismissPriorityItem = &item
	if err := state.TerminalQueueStartupPrompt(t.Context(), "session-1", request, startupCancellation(t)); err != nil {
		t.Fatal(err)
	}
	delivery, err := store.LoadStartupDelivery(request.CommandID)
	if err != nil || delivery == nil {
		t.Fatalf("valid startup prompt was not persisted: %#v, %v", delivery, err)
	}
	step, err := store.UnmarshalStartupStep([]byte(delivery.StepJSON))
	if err != nil {
		t.Fatal(err)
	}
	prompt, ok := step.(store.StartupStepPrompt)
	if !ok || prompt.DismissPriorityItem == nil || *prompt.DismissPriorityItem != item {
		t.Fatalf("persisted startup step = %#v", step)
	}
}

func TestQuickReplyAcceptedStartupPromptDismissesEveryFollowUpSubject(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	manager := newTestRemoteManager(t, "session-1")
	state := durableRuntimeStateWithManager(t, manager)
	insertStartingSession(t, state, "")
	seedQuickReplyActivity(t, state,
		quickReplyAnswerRow("session-1", 1, "reply-pinned"),
		quickReplyAnswerRow("session-1", 2, ""),
		quickReplyAnswerRow("session-1", 9, "sibling"),
	)
	openQuickReplyWork(t, "session-1", "episode-turn", "")
	cancellation := startupCancellation(t)
	items := []string{
		core.PriorityReplyItemID("session-1", "reply-pinned"),
		core.PriorityAnswerOrdinalItemID("session-1", 2),
		core.PriorityReplyItemID("session-1", "reply-work"),
		core.PriorityTurnItemID("session-1", "episode-turn"),
	}
	for index := range items {
		request := queuedPromptAction(items[index])
		request.CommandID = "accepted-" + string(rune('a'+index))
		request.DismissPriorityItem = &items[index]
		if err := state.TerminalQueueStartupPrompt(t.Context(), "session-1", request, cancellation); err != nil {
			t.Fatal(err)
		}
	}
	publishStartupView(t, manager, readyStartupView())
	for index := range items {
		_, reply := nextSubmit(t, manager)
		answerStartupSubmit(t, reply, replyAccepted(uint64(index+1)))
		switch index {
		case 0:
			requireQuickReplyAnswerPending(t, state, "session-1", 1, false)
			requireQuickReplyAnswerPending(t, state, "session-1", 9, true)
		case 1:
			requireQuickReplyAnswerPending(t, state, "session-1", 2, false)
		case 2:
			startupPollUntil(t, 5*time.Second, 5*time.Millisecond, "reply work-complete subject was not tombstoned", func() bool {
				publication := state.activity.current.Load()
				_, dismissed := publication.state.DismissedReplies["session-1"]["reply-work"]
				return dismissed
			})
			effective := filterDismissedWorkComplete(
				map[string]core.WorkCompleteNotice{"session-1": {EpisodeID: "episode-reply", ReplyID: "reply-work"}},
				state.activity.current.Load(),
			)
			if len(effective) != 0 {
				t.Fatalf("reply work-complete remained visible after dismissal: %+v", effective)
			}
			requireQuickReplyWorkState(t, "session-1", store.WorkCompleteStateOpen)
		case 3:
			requireQuickReplyWorkState(t, "session-1", store.WorkCompleteStateDismissed)
		}
	}
	seedQuickReplyActivity(t, state, quickReplyAnswerRow("session-1", 10, "reply-pinned"))
	if quickReplyAnswerPending(state, "session-1", 10) {
		t.Fatal("a late-arriving answer with the dismissed reply ID became pending")
	}
	requireQuickReplyAnswerPending(t, state, "session-1", 9, true)
}

func TestQuickReplyUnacceptedStartupPromptsKeepTheirCards(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	manager := newTestRemoteManager(t, "session-1")
	state := durableRuntimeStateWithManager(t, manager)
	insertStartingSession(t, state, "")
	seedQuickReplyActivity(t, state,
		quickReplyAnswerRow("session-1", 1, "refused"),
		quickReplyAnswerRow("session-1", 2, "failed"),
		quickReplyAnswerRow("session-1", 3, "withdrawn"),
	)
	cancellation := startupCancellation(t)
	for _, kind := range []string{"refused", "failed", "withdrawn"} {
		item := core.PriorityReplyItemID("session-1", kind)
		request := queuedPromptAction(kind)
		request.DismissPriorityItem = &item
		if err := state.TerminalQueueStartupPrompt(t.Context(), "session-1", request, cancellation); err != nil {
			t.Fatal(err)
		}
	}
	withdrawn, err := state.TerminalWithdrawStartupPrompt(t.Context(), "session-1", "startup-withdrawn")
	if err != nil || !withdrawn {
		t.Fatalf("withdraw startup prompt = %v, %v", withdrawn, err)
	}
	publishStartupView(t, manager, readyStartupView())
	_, reply := nextSubmit(t, manager)
	answerStartupSubmit(t, reply, replyFailed(refused("not accepted")))
	_, reply = nextSubmit(t, manager)
	answerStartupSubmit(t, reply, replyFailed(unconfirmed("connection lost")))
	waitForStartupPause(t, state)
	for ordinal := uint64(1); ordinal <= 3; ordinal++ {
		requireQuickReplyAnswerPending(t, state, "session-1", ordinal, true)
	}
}

func submitQuickReplyHumanPrompt(t *testing.T, ctx context.Context, state *RuntimeState, manager *testRemoteManager, handle *client.SessionHandle, commandID string, item *string, response sessionruntime.ClientSubmitReply) error {
	t.Helper()
	result := make(chan error, 1)
	go func() {
		_, err := state.submitHumanPrompt(ctx, "session-1", handle, commandID, nil, nil, item)
		result <- err
	}()
	submitted := nextRawSubmit(t, manager)
	answerStartupSubmit(t, submitted.Reply, response)
	select {
	case err := <-result:
		return err
	case <-time.After(30 * time.Second):
		t.Fatal("prompt submission did not return")
		return nil
	}
}

func TestQuickReplyReplayAndDismissalFailureStillAcceptPrompt(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	manager := newTestRemoteManager(t, "session-1")
	state := durableRuntimeStateWithManager(t, manager)
	insertStartingSession(t, state, "")
	seedQuickReplyActivity(t, state,
		quickReplyAnswerRow("session-1", 1, "old"),
		quickReplyAnswerRow("session-1", 2, "sibling"),
	)
	openQuickReplyWork(t, "session-1", "new-episode", "")
	view := readyStartupView()
	view.Snapshot.Materialized.AppliedEventOrdinal = 10
	publishStartupView(t, manager, view)
	managed, err := manager.control.Session(t.Context(), "session-1")
	if err != nil {
		t.Fatal(err)
	}
	handle := managed.Client()
	old := core.PriorityReplyItemID("session-1", "old")
	for _, commandID := range []string{"replayed", "replayed-again"} {
		if err := submitQuickReplyHumanPrompt(t, t.Context(), state, manager, &handle, commandID, &old, replyAccepted(10)); err != nil {
			t.Fatalf("replayed prompt: %v", err)
		}
		requireQuickReplyAnswerPending(t, state, "session-1", 1, false)
		requireQuickReplyAnswerPending(t, state, "session-1", 2, true)
	}
	staleTurn := core.PriorityTurnItemID("session-1", "old-episode")
	if err := submitQuickReplyHumanPrompt(t, t.Context(), state, manager, &handle, "stale-turn", &staleTurn, replyAccepted(10)); err != nil {
		t.Fatalf("stale dismissal failed the prompt: %v", err)
	}
	requireQuickReplyWorkState(t, "session-1", store.WorkCompleteStateOpen)
	if got := noticeTexts(state); len(got) != 0 {
		t.Fatalf("replay or stale dismissal pushed notices: %#v", got)
	}

	state.activity.current.Store(nil)
	sibling := core.PriorityReplyItemID("session-1", "sibling")
	if err := submitQuickReplyHumanPrompt(t, t.Context(), state, manager, &handle, "dismissal-error", &sibling, replyAccepted(11)); err != nil {
		t.Fatalf("dismissal error failed an accepted prompt: %v", err)
	}
	const wantNotice = "Your quick reply was sent, but the card could not be dismissed. If it is still in Notifications, use Dismiss."
	notices := state.notices.Lock()
	captured := append([]surfaceNotice(nil), (*notices)...)
	state.notices.Unlock()
	if len(captured) != 1 {
		t.Fatalf("dismissal failure notices = %#v, want 1", captured)
	}
	if captured[0].notice.SessionID != "session-1" || captured[0].notice.Text != wantNotice ||
		captured[0].publicText == nil || *captured[0].publicText != wantNotice ||
		captured[0].publicWords == nil || captured[0].publicWords.IsZero() {
		t.Fatalf("dismissal failure notice = %#v", captured[0])
	}
}

func TestQuickReplyWebPromptDismissesAfterCallerCancellation(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	manager := newTestRemoteManager(t, "session-1")
	state := durableRuntimeStateWithManager(t, manager)
	insertStartingSession(t, state, "")
	seedQuickReplyActivity(t, state,
		quickReplyAnswerRow("session-1", 1, "web-accepted"),
		quickReplyAnswerRow("session-1", 2, "web-refused"),
	)
	publishStartupView(t, manager, readyStartupView())
	item := core.PriorityReplyItemID("session-1", "web-accepted")
	ctx, cancel := context.WithCancel(t.Context())
	result := make(chan error, 1)
	state.activity.mu.Lock()
	activityLocked := true
	defer func() {
		if activityLocked {
			state.activity.mu.Unlock()
		}
	}()
	go func() {
		result <- applyPhoneAction(ctx, nil, phoneActionServices{sessions: &manager.control, daemonRuntime: state}, server.ControllerActionPrompt{
			SessionID:           "session-1",
			Text:                "follow up",
			DismissPriorityItem: &item,
		}, 1, nil, nil)
	}()
	submitted := nextRawSubmit(t, manager)
	answerStartupSubmit(t, submitted.Reply, replyAccepted(1))
	time.Sleep(100 * time.Millisecond)
	select {
	case err := <-result:
		t.Fatalf("web prompt returned before dismissal was released: %v", err)
	default:
	}
	cancel()
	activityLocked = false
	state.activity.mu.Unlock()
	select {
	case err := <-result:
		if err != nil {
			t.Fatalf("accepted web prompt: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("accepted web prompt did not return")
	}
	requireQuickReplyAnswerPending(t, state, "session-1", 1, false)

	refusedItem := core.PriorityReplyItemID("session-1", "web-refused")
	result = make(chan error, 1)
	go func() {
		result <- applyPhoneAction(t.Context(), nil, phoneActionServices{sessions: &manager.control, daemonRuntime: state}, server.ControllerActionPrompt{
			SessionID:           "session-1",
			Text:                "refuse this",
			DismissPriorityItem: &refusedItem,
		}, 2, nil, nil)
	}()
	submitted = nextRawSubmit(t, manager)
	answerStartupSubmit(t, submitted.Reply, replyFailed(refused("not accepted")))
	if err := <-result; err == nil {
		t.Fatal("refused web prompt was accepted")
	}
	requireQuickReplyAnswerPending(t, state, "session-1", 2, true)
}
