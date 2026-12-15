// Port of mj-daemon/src/daemon/tests.rs, lines 18237 to 18529 (dmn-t): the
// daemon operation the web and TUI menus call to dismiss a notification.

package daemon

import (
	"context"
	"os"
	"reflect"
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

// The whole dismiss seam: a served question target, the daemon operation the
// web and TUI menus call, and the next view the worker publishes once the
// command lands. The attention must drop so the card glyph clears.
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
	if attention, found := served.Metadata.SessionAttention.Get("session-1"); !found || attention != core.SessionAttentionNeedsInput {
		t.Fatalf("served attention = %q (found %v), want needs input", attention, found)
	}
	target, found := served.Metadata.NotificationDismissals.Get("session-1")
	if !found {
		t.Fatal("a needs-input session serves its dismissal target")
	}
	if want := (core.NotificationDismissalStack{Revision: 9}); !reflect.DeepEqual(target, core.NotificationDismissal(want)) {
		t.Fatalf("dismissal target = %#v, want %#v", target, want)
	}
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

	// The worker's next view closes the request; the publication must lower
	// the attention it serves, which is what clears the card glyph.
	if err := state.publishSession(ctx, "session-1", questionView(true)); err != nil {
		t.Fatal(err)
	}
	cleared, err := state.runtimePublication()
	if err != nil {
		t.Fatal(err)
	}
	if recordOfSession, found := cleared.Records.Get("session-1"); !found || recordOfSession.ViewedThroughEventOrdinal != 7 {
		t.Fatalf("viewed through = %d (found %v), want 7", recordOfSession.ViewedThroughEventOrdinal, found)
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
	target, found = served.Metadata.NotificationDismissals.Get(failed.ID)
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
