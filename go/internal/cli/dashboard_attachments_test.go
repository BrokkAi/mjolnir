// Port of the attachment tests of mj-cli/src/dashboard/tests.rs: Esc during an
// attach, a delayed attachment result against navigation and layout
// restores, the notification lease, and a delayed lifecycle completion.
//
// The tests that spawn an attachment run sessionAttachmentSpawn, which is
// still `panic("unported: ...SessionAttachment::spawn")` in
// dashboard_attachment.go; they fail with that panic until its unit lands.

package cli

import (
	"context"
	"reflect"
	"slices"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/tui"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

func TestEscapeCancelsOpeningWithoutStealingModalOrQuitKeys(t *testing.T) {
	if !openingCancelEvent(escape(), true, false, false) {
		t.Fatal("Esc must cancel an opening conversation")
	}
	if openingCancelEvent(escape(), true, true, false) {
		t.Fatal("Esc must not cancel an opening conversation behind a modal")
	}
	if openingCancelEvent(escape(), false, false, false) {
		t.Fatal("Esc must not cancel when nothing is opening")
	}
	// Hard-won: 4c23909e0: attaching a conversation stole Esc from the focused inline form.
	if openingCancelEvent(plainKey(tea.KeyEscape), true, false, true) {
		t.Fatal("Esc must stay with the focused inline form")
	}
	quit := plainKey('q')
	if openingCancelEvent(quit, true, false, false) {
		t.Fatal("q must not cancel an opening conversation")
	}
	dashboard := populatedDashboard()
	got := route(dashboard, prefixKey(), plainKey('q'))
	want := tui.KeyRouteCommand{ID: tui.CommandIdQuitDetach, Index: nil}
	if !reflect.DeepEqual(got, tui.KeyRoute(want)) {
		t.Fatalf("route = %#v, want %#v", got, want)
	}
}

// pendingAttachResult is what an attachment's report callback delivers, the
// stand-in for a Rust oneshot channel carrying (generation, result).
type pendingAttachResult struct {
	generation uint64
	err        error
}

// gatedAttachWork is work that finishes when finish is sent to, with the
// error text Rust's `wait.await.map_err(|error| error.to_string())` makes of
// a dropped sender.
func gatedAttachWork(finish <-chan struct{}) func(ctx context.Context) (struct{}, error) {
	return func(ctx context.Context) (struct{}, error) {
		select {
		case <-finish:
			return struct{}{}, nil
		case <-ctx.Done():
			return struct{}{}, ctx.Err()
		}
	}
}

// reportAttachResult sends the attachment's report on received.
func reportAttachResult(received chan<- pendingAttachResult) func(uint64, struct{}, error) {
	return func(generation uint64, _ struct{}, err error) {
		received <- pendingAttachResult{generation: generation, err: err}
	}
}

// immediateAttachWork is `async { Ok(()) }`.
func immediateAttachWork(context.Context) (struct{}, error) { return struct{}{}, nil }

func requirePaneAssignment(t *testing.T, dashboard *tui.DashboardState, pane tui.PaneId) tui.PaneAssignment {
	t.Helper()
	assignment, ok := dashboard.PaneAssignment(pane)
	if !ok {
		t.Fatalf("pane %d has no assignment", pane)
	}
	return assignment
}

func TestDelayedAttachmentCannotLandAfterAToBToAOrLayoutRestore(t *testing.T) {
	dashboard := populatedDashboard()
	dashboard.SelectActiveSession("session-1")
	pane := dashboard.FocusedPane()
	assignment := requirePaneAssignment(t, dashboard, pane)
	attachment := newSessionAttachment()
	attachment.bind(pane, assignment)
	finish := make(chan struct{}, 1)
	received := make(chan pendingAttachResult, 1)
	sessionAttachmentSpawn(attachment, "session-1", 5*time.Second, gatedAttachWork(finish), reportAttachResult(received))
	// No supervisor pass occurs between these input events and the reply.
	dashboard.SelectActiveSession("session-2")
	dashboard.SelectActiveSession("session-1")
	finish <- struct{}{}
	landed := <-received
	if landed.err != nil {
		t.Fatalf("the attachment failed: %v", landed.err)
	}
	generation := landed.generation
	// Hard-won: a882023b6: reconciliation rebound an old task to a new A-to-B-to-A assignment.
	attachment.observePane(dashboard, pane, "session-1")
	if attachment.acceptsPaneResult(generation, assignment, dashboard, pane, "session-1") {
		t.Fatal("a result from before A-to-B-to-A was accepted for the pane")
	}
	if attachment.acceptsSurfaceResult(generation, dashboard, "session-1") {
		t.Fatal("a result from before A-to-B-to-A was accepted for the surface")
	}
	requireSelected(t, dashboard, "session-1")

	// A new attempt for the current assignment can complete.
	current := requirePaneAssignment(t, dashboard, pane)
	attachment.bind(pane, current)
	generations := make(chan uint64, 1)
	sessionAttachmentSpawn(attachment, "session-1", 5*time.Second, immediateAttachWork,
		func(generation uint64, _ struct{}, _ error) { generations <- generation })
	generation = <-generations
	session2 := "session-2"
	if !attachment.acceptsPaneResult(generation, current, dashboard, pane, "session-1") {
		t.Fatal("the new attempt's result was not accepted for its pane")
	}
	if !attachment.acceptsSurfaceResult(generation, dashboard, "session-1") {
		t.Fatal("the new attempt's result was not accepted for its surface")
	}
	requireSelected(t, dashboard, "session-1")

	saved := dashboard.ExportConversationLayout()
	anotherWorkspace, defaultWorkspace := "another-workspace", "default"
	dashboard.SetActiveWorkspace(&anotherWorkspace)
	dashboard.SetActiveWorkspace(&defaultWorkspace)
	if restored := dashboard.ExportConversationLayout(); !reflect.DeepEqual(restored, saved) {
		t.Fatalf("the layout after the workspace round trip = %#v, want %#v", restored, saved)
	}
	if attachment.acceptsPaneResult(generation, current, dashboard, pane, "session-1") {
		t.Fatal("a result was accepted for a restored pane")
	}
	restored := requirePaneAssignment(t, dashboard, pane)
	dashboard.SetPaneSession(pane, nil)
	if attachment.acceptsPaneResult(generation, restored, dashboard, pane, "session-1") {
		t.Fatal("a result was accepted for an emptied pane")
	}
	// Hard-won: 9739e9996: a queued result joined a restored pane that had never bound an interest.
	session1 := "session-1"
	dashboard.SetPaneSession(pane, &session1)
	if attachment.acceptsSurfaceResult(generation, dashboard, "session-1") {
		t.Fatal("a queued result joined a pane that never bound an interest")
	}
	attachment.observePane(dashboard, pane, "session-1")
	if attachment.acceptsSurfaceResult(generation, dashboard, "session-1") {
		t.Fatal("a queued result joined a pane that had only just been observed")
	}
	// Hard-won: e1b4abc81: departed session records accumulated; retiring them must not revive queued old results.
	attachments := map[string]*sessionAttachment{"session-1": attachment}
	dashboard.SetPaneSession(pane, &session2)
	retireUnusedAttachments(dashboard, attachments)
	if len(attachments) != 0 {
		t.Fatalf("attachments after retiring = %d records, want none", len(attachments))
	}
	dashboard.SetPaneSession(pane, &session1)
	fresh := newSessionAttachment()
	attachments["session-1"] = fresh
	fresh.observePane(dashboard, pane, "session-1")
	newGenerations := make(chan uint64, 1)
	sessionAttachmentSpawn(fresh, "session-1", 5*time.Second, immediateAttachWork,
		func(generation uint64, _ struct{}, _ error) { newGenerations <- generation })
	newGeneration := <-newGenerations
	if !fresh.acceptsSurfaceResult(newGeneration, dashboard, "session-1") {
		t.Fatal("the fresh attachment's own result was not accepted")
	}
	if fresh.acceptsSurfaceResult(generation, dashboard, "session-1") {
		t.Fatal("the retired attachment's result was accepted by the fresh record")
	}
}

// Hard-won: a882023b6: Esc on a pane cancelled the notification's shared attachment and left its form loading forever.
func TestCancellingAPaneAttachmentPreservesTheNotificationLease(t *testing.T) {
	dashboard := populatedDashboard()
	dashboard.SelectActiveSession("session-1")
	pane := dashboard.FocusedPane()
	assignment := requirePaneAssignment(t, dashboard, pane)
	card := wiretypes.NotificationCard{
		SinceMs: 1,
		Badge:   core.NotificationKindNeedsInput,
		Entries: []core.NotificationStackEntry{},
		Form: &wiretypes.CardForm{
			Source:     wiretypes.CardFormSourceElicitation,
			RaisedAtMs: 1,
			RequestID:  "form",
			Message:    "Answer",
		},
	}
	cards := core.NewSnapshotMap[string, wiretypes.NotificationCard]()
	cards.Insert("session-1", card)
	dashboard.SetNotificationCards(&cards)
	dashboard.SetPriority(&core.PriorityNotifications{Incarnation: "test", Count: 1, WaitingSessionIDs: []string{"session-1"}, Items: []core.PriorityItem{{ID: "form", SessionID: "session-1", TargetSessionID: "session-1", Kind: core.PriorityKindElicitation, Form: &core.PriorityFormRef{Holder: "session-1", RequestID: "form", RaisedAtMs: 1, Message: "Answer"}, Actions: core.PriorityActions{Skip: true, OpenSession: true}}}}, nil)
	dashboard.ShowPriority()
	// Activity opens collapsed, so only Decisions keeps a form's chat requested.
	dashboard.SetPriorityTab(tui.PriorityTabNotifications)
	if form, ok := dashboard.NotificationFormSession(); !ok || form != "session-1" {
		t.Fatalf("notification form session = %q (present %v), want Some(%q)", form, ok, "session-1")
	}
	attachment := newSessionAttachment()
	attachment.bind(pane, assignment)
	attachment.bindNotification(true)
	finish := make(chan struct{}, 1)
	received := make(chan pendingAttachResult, 1)
	sessionAttachmentSpawn(attachment, "session-1", 5*time.Second, gatedAttachWork(finish), reportAttachResult(received))
	attachment.releasePane(dashboard, pane, "session-1")
	if !attachment.pending() {
		t.Fatal("the notification's lease must keep the attachment pending")
	}
	if attachment.panePending(pane) {
		t.Fatal("the cancelled pane must not be pending")
	}
	// Refreshes retain the cancellation, and never create a competing attach.
	attachment.bind(pane, assignment)
	attachment.bindNotification(true)
	if attachment.selectSession("session-1") {
		t.Fatal("a refresh created a competing attach")
	}
	if attachment.panePending(pane) {
		t.Fatal("a refresh rejoined the cancelled pane")
	}
	finish <- struct{}{}
	landed := <-received
	if landed.err != nil {
		t.Fatalf("the attachment failed: %v", landed.err)
	}
	generation := landed.generation
	if !attachment.acceptsSurfaceResult(generation, dashboard, "session-1") {
		t.Fatal("the notification's surface must accept the result")
	}
	if attachment.acceptsPaneResult(generation, assignment, dashboard, pane, "session-1") {
		t.Fatal("the cancelled pane must not accept the result")
	}
	attachment.finish()
	// Hard-won: b817d9202: a notification completion made the cancelled conversation visible again.
	chats := map[string]*chat.ActiveChat{"session-1": actionsOpenChat("session-1")}
	terminal := newDashboardTerminal(140, 40)
	allowed := attachment.paneCanShow(dashboard, pane)
	if allowed {
		t.Fatal("a cancelled pane must not show its conversation")
	}
	terminal.draw(func(frame *chat.Frame) {
		drawn := tui.RenderCombinedWithChatAccess(
			frame,
			dashboard,
			chats,
			map[tui.PaneId]string{},
			false,
			func(tui.PaneId, string) bool { return allowed },
		)
		if len(drawn) != 0 {
			t.Fatalf("drew conversations %v for a cancelled pane", drawn)
		}
	})
	// The notification still owns this chat after the conversation moves to
	// another session. Retirement consults this same owner instead of
	// removing the session unconditionally.
	attachment.requestPane(pane, assignment)
	session2 := "session-2"
	dashboard.SetPaneSession(pane, &session2)
	attachments := map[string]*sessionAttachment{"session-1": attachment}
	if _, wanted := wantedChatSessions(dashboard, attachments, chats)["session-1"]; !wanted {
		t.Fatal("the notification's chat was not wanted after its pane left it")
	}
	attachment = attachments["session-1"]
	// Restore the original assignment to continue the cancellation transitions.
	session1 := "session-1"
	dashboard.SetPaneSession(dashboard.FocusedPane(), &session1)
	pane = dashboard.FocusedPane()
	assignment = requirePaneAssignment(t, dashboard, pane)
	attachment.bind(pane, assignment)
	attachment.selectSession("session-1")
	// Without the notification, Esc really cancels. A later notification
	// request or explicit pane retry can still start its own accepted work.
	empty := core.NewSnapshotMap[string, wiretypes.NotificationCard]()
	dashboard.SetNotificationCards(&empty)
	attachment.bindNotification(false)
	attachment.releasePane(dashboard, pane, "session-1")
	if attachment.pending() {
		t.Fatal("Esc without a notification must cancel the attachment")
	}
	if attachment.selectSession("session-1") {
		t.Fatal("a cancelled attachment must not select again")
	}
	// Hard-won: 4c23909e0: discarding the last notification completion rearmed a cancelled pane.
	attachment.deferAttach()
	attachment.observePane(dashboard, pane, "session-1")
	if attachment.selectForPane(pane, "session-1") {
		t.Fatal("a cancelled pane was rearmed")
	}
	attachment.bindNotification(true)
	if !attachment.selectSession("session-1") {
		t.Fatal("a new notification request must start its own attach")
	}
	attachment.bindNotification(false)
	attachment.releasePane(dashboard, pane, "session-1")
	attachment.requestPane(pane, assignment)
	if !attachment.selectSession("session-1") {
		t.Fatal("an explicit pane retry must start its own attach")
	}
}

func TestSelectingALoadingSessionNeverRendersThePreviousChat(t *testing.T) {
	dashboard := populatedDashboard()
	dashboard.SelectActiveSession("session-1")
	chats := map[string]*chat.ActiveChat{"session-1": actionsOpenChat("session-1")}
	dashboard.SelectActiveSession("session-2")
	pane := dashboard.FocusedPane()
	opening := "session-2"
	dashboard.SetOpeningSession(&opening)
	terminal := newDashboardTerminal(140, 40)
	var drawn []string
	terminal.draw(func(frame *chat.Frame) {
		drawn = tui.RenderCombined(frame, dashboard, chats, map[tui.PaneId]string{pane: "session-2"}, false)
	})
	if slices.Contains(drawn, "session-1") {
		t.Fatalf("drew the previous chat while session-2 loads: %v", drawn)
	}
	requireSelected(t, dashboard, "session-2")
	if current, ok := dashboard.CurrentSessionID(); !ok || current != "session-2" {
		t.Fatalf("current session = %q (present %v), want Some(%q)", current, ok, "session-2")
	}
}

// The transcript on screen must belong to the row the selection is on.
// An attach for another session hides the chat that is still loaded; a
// reattach of the same one does not, because there is nothing to correct.
// Hard-won: 684cdfdd7c: A different-session attach previously left the old transcript and composer visible under the new row; the attach-visibility guard now hides that stale chat.
func TestOnlyAnAttachForAnotherSessionHidesTheWarmChat(t *testing.T) {
	sessionA, sessionB := "session-a", "session-b"
	if !chatIsVisible(nil, "session-a") {
		t.Fatal("a chat with no attach running must be visible")
	}
	if !chatIsVisible(&sessionA, "session-a") {
		t.Fatal("a reattach of the same session must not hide the chat")
	}
	if chatIsVisible(&sessionB, "session-a") {
		t.Fatal("an attach for another session must hide the chat")
	}
}

func TestDelayedLifecycleCompletionCannotRetireReplacementChatOrAttach(t *testing.T) {
	chats := map[string]*chat.ActiveChat{"session": actionsOpenChat("session")}
	attachments := map[string]*sessionAttachment{}
	captured := chatRetirementCapture("session", chats, attachments)
	if !captured.isCurrent(chats, attachments) {
		t.Fatal("a fresh capture must be current")
	}
	chats["session"] = actionsOpenChat("session")
	if captured.isCurrent(chats, attachments) {
		t.Fatal("a capture of the replaced chat must not be current")
	}

	captured = chatRetirementCapture("session", chats, attachments)
	attachment := newSessionAttachment()
	attachments["session"] = attachment
	sessionAttachmentSpawn(attachment, "session", 30*time.Second,
		func(ctx context.Context) (struct{}, error) {
			<-ctx.Done()
			return struct{}{}, ctx.Err()
		},
		func(uint64, struct{}, error) {})
	if captured.isCurrent(chats, attachments) {
		t.Fatal("a capture from before the new attachment must not be current")
	}
	captured.retireAttachments(attachments)
	// Retiring an old operation leaves the new attachment selected and alive.
	if attachments["session"].selectSession("session") {
		t.Fatal("retiring an old operation deselected the new attachment")
	}
}
