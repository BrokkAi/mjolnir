// Port of mj-daemon/src/daemon/tests.rs, lines 18237 to 18529 (dmn-t): the
// daemon operation the web and TUI menus call to dismiss a notification.

package daemon

import (
	"context"
	"encoding/json"
	"os"

	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

func TestDismissNotificationRefusesAStaleTargetBeforeDispatch(t *testing.T) {
	isolateTestStore(t)
	state := testRuntimeState(t)
	_, err := state.DismissNotification(t.Context(), "session-no-longer-current",
		core.NotificationDismissalQuestion{Value: core.InferredQuestion{TurnID: "stale", CompletedOrdinal: 10}})
	if err == nil {
		t.Fatal("a dismissal of an unknown session was accepted")
	}
	if !strings.Contains(err.Error(), "notification is no longer current") {
		t.Fatalf("dismissal error = %v", err)
	}
}

func requireStaleNotificationRefusal(t *testing.T, err error) {
	t.Helper()
	refusal, ok := core.RefusalOf(err)
	if !ok || refusal.Kind() != core.RefusalKindPrecondition {
		t.Fatalf("dismissal error = %v, want a precondition refusal", err)
	}
	if code, ok := refusal.Code(); !ok || code != core.NotificationStaleCode {
		t.Fatalf("dismissal refusal code = %q (present %v), want %q", code, ok, core.NotificationStaleCode)
	}
}

func TestDismissNotificationStaleAnswerAndWorkCompleteHaveStableCode(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	t.Run("Answer", func(t *testing.T) {
		state := testRuntimeState(t)
		entry := core.ActivityFeedEntry{
			Kind:      core.ActivityCompletion,
			SessionID: "stale-answer",
			Completion: &core.NotificationStackEntry{
				CompletedOrdinal: 7,
				Relevance:        &core.TurnRelevance{Answer: true},
			},
		}
		state.activity.publish(&store.ActivityState{
			DismissedReplies: map[string]map[string]struct{}{},
			LegacyImportant:  map[string]uint64{},
			Rows: map[string]store.ActivityRow{
				activityKey(entry): {ActivityFeedEntry: entry, State: store.ActivityRetained},
			},
			Cutoffs: map[string]uint64{},
		})
		target := core.NotificationDismissalAnswer{CompletedOrdinal: 8}
		_, err := state.DismissNotification(t.Context(), entry.SessionID, target)
		requireStaleNotificationRefusal(t, err)
	})
	t.Run("WorkComplete", func(t *testing.T) {
		state := testRuntimeState(t)
		target := core.NotificationDismissalWorkComplete{EpisodeID: "old-episode"}
		_, err := state.DismissNotification(t.Context(), "stale-work", target)
		requireStaleNotificationRefusal(t, err)
	})
}

// A client crossing an upgrade may still submit a previous dismissal.
//
// Hard-won: 8dd7f63840: ignored cards prevented dismissal of visible attention.
func TestDismissNotificationClearsTheServedQuestionAttention(t *testing.T) {
	const child = "MJ_TEST_DISMISS_CLEARS_ATTENTION"
	if _, isChild := os.LookupEnv(child); !isChild {
		root := t.TempDir()
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(daemonTestsModule, t.Name())).
			Env(child, "1").
			Env("MJ_INSTANCE", "dismiss-clears-attention").
			IsolatedStore(root))
		return
	}
	installIsolatedWriter(t)
	ctx, cancel := context.WithTimeout(t.Context(), 120*time.Second)
	defer cancel()
	question := core.InferredQuestion{TurnID: "turn-1", CompletedOrdinal: 9}
	record := runtimeTestSession("session-1", core.DefaultWorkspaceID, core.SessionStateRunning)
	record.NotificationsIgnored = true
	if err := store.SaveSession(&record); err != nil {
		t.Fatal(err)
	}
	applied := core.MaterializedSessionEmpty("session-1")
	applied.AppliedEventOrdinal = question.CompletedOrdinal
	applied.AppliedEventDigest = strings.Repeat("11", 32)
	if err := store.SaveMaterializedSession(&applied); err != nil {
		t.Fatal(err)
	}

	manager := newTestRemoteManager(t, "session-1")
	recovery := manager.control.SessionGate
	upgrades := WorkerUpgradeCoordinatorSpawn(manager.control, recovery)
	state, _ := newRuntimeState(manager.control,
		controller.Controller{Config: runtimeTestConfig(), State: core.NewStateState()},
		recovery, upgrades.Observer(), nil)
	insertTestSession(state, record)
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		owner.installRelaySessions(map[string]struct{}{"session-1": {}})
		return struct{}{}
	})

	questionView := func(dismissed bool) client.ManagedSessionView {
		view := readyStartupView()
		snapshot := view.Snapshot
		snapshot.Materialized.AppliedEventOrdinal = question.CompletedOrdinal
		snapshot.Materialized.AppliedEventDigest = strings.Repeat("11", 32)
		snapshot.Materialized.Execution = core.MaterializedExecutionStateIdle{}
		snapshot.Window = core.ProjectionWindowOf(&snapshot.Materialized)
		operational := snapshot.Operational.Mut()
		operational.Goal = core.GoalState{Known: true, Execution: &core.GoalExecution{Status: "idle"}}
		operational.PersonInputThrough = 0
		operational.OpenRequest = &core.OpenRequest{Question: question, QuestionMessage: nil}
		operational.NotificationStack = core.NotificationStack{
			Revision: 9,
			Entries: []core.NotificationStackEntry{
				{CompletedAtMs: 0, CompletedOrdinal: 7, Kind: core.NotificationKindImportant, Message: core.EntryMessageNone{}},
				{CompletedAtMs: 0, CompletedOrdinal: 9, Kind: core.NotificationKindNeedsInput, Message: core.EntryMessageNone{}},
			},
		}
		if dismissed {
			operational.PersonInputThrough = 10
			operational.OpenRequest = nil
			operational.NotificationStack = core.NotificationStack{Revision: 10, Entries: []core.NotificationStackEntry{}}
		}
		return view
	}
	if err := state.publishSession(ctx, "session-1", questionView(false)); err != nil {
		t.Fatal(err)
	}
	served, err := state.runtimePublication()
	if err != nil {
		t.Fatal(err)
	}
	if attention, found := served.Metadata.SessionAttention.Get("session-1"); !found || attention != core.SessionAttentionImportant {
		t.Fatalf("served attention = %q (found %v), want important", attention, found)
	}
	if served.Metadata.NotificationDismissals.ContainsKey("session-1") {
		t.Fatal("inferred question advertised a dismissal")
	}
	var target core.NotificationDismissal = core.NotificationDismissalStack{Revision: 9}
	hasCard := func(publication wiretypes.RuntimeProjection, id string) bool {
		if publication.Metadata.NotificationCards == nil {
			t.Fatal("the daemon publishes no notification cards")
		}
		return publication.Metadata.NotificationCards.ContainsKey(id)
	}
	if hasCard(served, "session-1") {
		t.Fatal("a needs-input session serves a notification card")
	}
	_, stale := state.DismissNotification(ctx, "session-1", core.NotificationDismissalStack{Revision: 8})
	if stale == nil || !strings.Contains(stale.Error(), "notification is no longer current") {
		t.Fatalf("a stale dismissal ended with %v", stale)
	}

	// A stale target, a read receipt, and a failed worker submission never
	// describe a question as dismissed.
	if _, err := state.DismissNotification(ctx, "session-1", core.NotificationDismissalReadThrough{Value: 0}); err != nil {
		t.Fatal(err)
	}
	failedReply := make(chan struct{})
	go func() {
		defer close(failedReply)
		req, ok := manager.requests.Recv(ctx)
		if !ok {
			t.Error("missing failed submission")
			return
		}
		req.(sessionruntime.RemoteSessionRequestSubmit).Reply.Send(sessionruntime.ClientSubmitReply{Failure: &client.SubmitFailure{Message: "injected refusal", Refused: true}})
	}()
	if _, err := state.DismissNotification(ctx, "session-1", target); err == nil {
		t.Fatal("failed submit succeeded")
	}
	<-failedReply
	empty, err := core.JevRead(core.ControllerLogDir(), "session-1", nil)
	if err != nil || len(empty.Decisions) != 0 {
		t.Fatalf("refusal wrote diagnostic: %+v %v", empty, err)
	}
	answered := make(chan struct{})
	go func() {
		defer close(answered)
		waitCtx, stopWaiting := context.WithTimeout(ctx, 30*time.Second)
		defer stopWaiting()
		request, ok := manager.requests.Recv(waitCtx)
		if !ok {
			t.Error("the dismissal submit reached the worker bridge")
			return
		}
		submit, isSubmit := request.(sessionruntime.RemoteSessionRequestSubmit)
		if !isSubmit {
			t.Errorf("the dismissal is a submit, got %T", request)
			return
		}
		if submit.CommandID != "clear-notifications-9" {
			t.Errorf("dismissal command id = %q, want clear-notifications-9", submit.CommandID)
		}
		if command, isClear := submit.Command.(core.RelayCommandClearNotifications); !isClear || command.Revision != 9 {
			t.Errorf("dismissal command = %#v, want a clear of revision 9", submit.Command)
		}
		submit.Reply.Send(sessionruntime.ClientSubmitReply{Ordinal: 10})
	}()
	ordinal, err := state.DismissNotification(ctx, "session-1", target)
	if err != nil {
		t.Fatal(err)
	}
	if ordinal != 10 {
		t.Fatalf("dismissal ordinal = %d, want 10", ordinal)
	}
	<-answered
	id := "question-dismissed-session-1-clear-notifications-9-9"
	page, readErr := core.JevRead(core.ControllerLogDir(), "session-1", &id)
	if readErr != nil || len(page.Decisions) != 1 {
		t.Fatalf("dismissal diagnostic: %+v %v", page, readErr)
	}
	var fields map[string]any
	if err := json.Unmarshal(page.Decisions[0].Technical, &fields); err != nil {
		t.Fatal(err)
	}
	if fields["dismissal_kind"] != "stack" || fields["mixed_stack"] != true {
		t.Fatalf("dismissal details: %+v", fields)
	}

	// Older workers serve a single question dismissal when no stack exists.
	legacy := questionView(false)
	legacyLive := legacy.Snapshot.Operational.Mut()
	legacyLive.NotificationStack = core.NotificationStack{}
	version := uint32(core.RelayOpenRequestProtocol)
	legacyLive.RelayProtocolVersion = &version
	if err := state.publishSession(ctx, "session-1", legacy); err != nil {
		t.Fatal(err)
	}
	served, err = state.runtimePublication()
	if err != nil {
		t.Fatal(err)
	}
	if served.Metadata.NotificationDismissals.ContainsKey("session-1") {
		t.Fatal("legacy question advertised a dismissal")
	}
	legacyTarget := core.NotificationDismissalQuestion{Value: question}
	answeredLegacy := make(chan struct{})
	go func() {
		defer close(answeredLegacy)
		request, ok := manager.requests.Recv(ctx)
		if !ok {
			t.Error("missing legacy submit")
			return
		}
		submit := request.(sessionruntime.RemoteSessionRequestSubmit)
		if submit.CommandID != "dismiss-question-9" {
			t.Errorf("legacy command: %s", submit.CommandID)
		}
		submit.Reply.Send(sessionruntime.ClientSubmitReply{Ordinal: 11})
	}()
	if _, err := state.DismissNotification(ctx, "session-1", legacyTarget); err != nil {
		t.Fatal(err)
	}
	<-answeredLegacy
	legacyID := "question-dismissed-session-1-dismiss-question-9-9"
	legacyPage, err := core.JevRead(core.ControllerLogDir(), "session-1", &legacyID)
	if err != nil || len(legacyPage.Decisions) != 1 {
		t.Fatalf("legacy diagnostic: %+v %v", legacyPage, err)
	}
	// The worker's next view closes the request; the publication must lower
	// the attention it serves, which is what clears the card glyph.
	if err := state.publishSession(ctx, "session-1", questionView(true)); err != nil {
		t.Fatal(err)
	}
	cleared, err := state.runtimePublication()
	if err != nil {
		t.Fatal(err)
	}
	if recordOfSession, found := cleared.Records.Get("session-1"); !found || recordOfSession.ViewedThroughEventOrdinal != 9 {
		t.Fatalf("viewed through = %d (found %v), want 9", recordOfSession.ViewedThroughEventOrdinal, found)
	}
	if hasCard(cleared, "session-1") {
		t.Fatal("the cleared session serves a notification card")
	}
	if attention, found := cleared.Metadata.SessionAttention.Get("session-1"); !found || attention != core.SessionAttentionIdle {
		t.Fatalf("cleared attention = %q (found %v), want idle", attention, found)
	}
	if cleared.Metadata.NotificationDismissals.ContainsKey("session-1") {
		t.Fatal("the cleared session still serves a dismissal target")
	}
	// Recorded failures use the same action without a worker: the database
	// writer publishes committed records before replying, and owner() observes
	// that publication before attention is projected.
	failed := runtimeTestSession("resume-failure", core.DefaultWorkspaceID, core.SessionStateStopped)
	lastError := "resume failed: operation cancelled"
	failed.LastError = &lastError
	if err := store.SaveSession(&failed); err != nil {
		t.Fatal(err)
	}
	served, err = state.runtimePublication()
	if err != nil {
		t.Fatal(err)
	}
	attentionOf := func(publication wiretypes.RuntimeProjection) core.SessionAttention {
		attention, found := publication.Metadata.SessionAttention.Get(failed.ID)
		if !found {
			t.Fatalf("the publication has no attention for %s", failed.ID)
		}
		return attention
	}
	if got := attentionOf(served); got != core.SessionAttentionFailed {
		t.Fatalf("failed session attention = %q, want failed", got)
	}
	target, found := served.Metadata.NotificationDismissals.Get(failed.ID)
	if !found {
		t.Fatalf("a failed session serves no dismissal target")
	}
	// Hard-won: 0db309adc: a delayed dismissal accepted a repeated identical failure.
	failed.State = core.SessionStateProvisioning
	if err := store.SaveSession(&failed); err != nil {
		t.Fatal(err)
	}
	failed.State = core.SessionStateStopped
	if err := store.SaveSession(&failed); err != nil {
		t.Fatal(err)
	}
	_, err = state.DismissNotification(ctx, failed.ID, target)
	if err == nil || !strings.Contains(err.Error(), "notification is no longer current") {
		t.Fatalf("a delayed dismissal of a repeated failure ended with %v", err)
	}
	served, err = state.runtimePublication()
	if err != nil {
		t.Fatal(err)
	}
	if got := attentionOf(served); got != core.SessionAttentionFailed {
		t.Fatalf("repeated failure attention = %q, want failed", got)
	}
	target, found = served.Metadata.NotificationDismissals.Get(failed.ID)
	if !found {
		t.Fatal("the repeated failure serves no dismissal target")
	}

	if _, isFailure := target.(core.NotificationDismissalFailure); !isFailure {
		t.Fatalf("failure dismissal target = %#v, want a failure", target)
	}
	if _, err := state.DismissNotification(ctx, failed.ID, target); err != nil {
		t.Fatal(err)
	}
	dismissed, err := state.runtimePublication()
	if err != nil {
		t.Fatal(err)
	}
	if got := attentionOf(dismissed); got != core.SessionAttentionInactive {
		t.Fatalf("dismissed failure attention = %q, want inactive", got)
	}
	if dismissed.Metadata.NotificationDismissals.ContainsKey(failed.ID) {
		t.Fatal("a dismissed failure still serves a dismissal target")
	}
	failed.Title = "renamed failure"
	if err := store.SaveSession(&failed); err != nil {
		t.Fatal(err)
	}
	renamed, err := state.runtimePublication()
	if err != nil {
		t.Fatal(err)
	}
	if got := attentionOf(renamed); got != core.SessionAttentionInactive {
		t.Fatalf("renamed failure attention = %q, want inactive", got)
	}
	differentError := "resume failed: different failure"
	failed.LastError = &differentError
	if err := store.SaveSession(&failed); err != nil {
		t.Fatal(err)
	}
	renewed, err := state.runtimePublication()
	if err != nil {
		t.Fatal(err)
	}
	if got := attentionOf(renewed); got != core.SessionAttentionFailed {
		t.Fatalf("renewed failure attention = %q, want failed", got)
	}
	if !renewed.Metadata.NotificationDismissals.ContainsKey(failed.ID) {
		t.Fatal("a renewed failure serves no dismissal target")
	}
}

func TestQuestionDismissDiagnostics(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	state := &RuntimeState{}
	defer state.closeDecisionLog()
	action := core.AssessmentAction("await_input")
	live := &core.RelayOperationalState{Assessment: &core.TurnAssessment{TurnID: "turn", CompletedOrdinal: 9, Revision: 4, Reason: "glide", Action: &action, Glide: &core.Probabilities{}}}
	entry := core.NotificationStackEntry{CompletedOrdinal: 9, CompletedAtMs: 123, Kind: core.NotificationKindNeedsInput, Message: core.EntryMessageFound{Value: "message-id"}}
	id := "question-dismissed-s-dismiss-question-9-9"
	state.logQuestionDismissed("s", "dismiss-question-9", "question", false, entry, live)
	state.logQuestionDismissed("s", "dismiss-question-9", "question", false, entry, live)
	page, err := core.JevRead(core.ControllerLogDir(), "s", &id)
	if err != nil || len(page.Decisions) != 1 {
		t.Fatalf("deduplicated record: %+v %v", page, err)
	}
	record := page.Decisions[0]
	if record.Kind != "question-dismissed" || record.Status != "dismissed_without_answer" || record.Action != "dismissed" {
		t.Fatalf("record: %+v", record)
	}
	var fields map[string]any
	if err := json.Unmarshal(record.Technical, &fields); err != nil {
		t.Fatal(err)
	}
	if fields["source"] != "glide" || fields["turn_id"] != "turn" || fields["question_message"] != "message-id" || fields["glide"] == nil || fields["mixed_stack"] != false {
		t.Fatalf("matching details: %+v", fields)
	}
	live.Assessment.CompletedOrdinal = 8
	state.logQuestionDismissed("s", "clear-notifications-10", "stack", true, entry, live)
	id = "question-dismissed-s-clear-notifications-10-9"
	page, err = core.JevRead(core.ControllerLogDir(), "s", &id)
	if err != nil || len(page.Decisions) != 1 {
		t.Fatalf("stale: %+v %v", page, err)
	}
	fields = nil
	if err := json.Unmarshal(page.Decisions[0].Technical, &fields); err != nil {
		t.Fatal(err)
	}
	if fields["source"] != "unknown" || fields["mixed_stack"] != true || fields["glide"] != nil || fields["turn_id"] != nil {
		t.Fatalf("stale details: %+v", fields)
	}
	live.Assessment.CompletedOrdinal = 9
	live.Assessment.Reason = "explicit_handoff_or_cancellation"
	state.logQuestionDismissed("s", "clear-notifications-11", "stack", true, entry, live)
	id = "question-dismissed-s-clear-notifications-11-9"
	page, err = core.JevRead(core.ControllerLogDir(), "s", &id)
	if err != nil || len(page.Decisions) != 1 {
		t.Fatalf("handoff: %+v %v", page, err)
	}
	fields = nil
	if err := json.Unmarshal(page.Decisions[0].Technical, &fields); err != nil {
		t.Fatal(err)
	}
	if fields["source"] != "explicit_handoff" {
		t.Fatalf("handoff details: %+v", fields)
	}
}
