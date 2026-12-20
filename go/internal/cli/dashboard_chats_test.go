// Port of the conversation tests of mj-cli/src/dashboard/tests.rs: the read
// frontier of a detached chat, a remote stop, a title from the harness, the
// pumping of every warm chat, and the pane chrome over a conversation's
// title.

package cli

import (
	tea "charm.land/bubbletea/v2"
	"context"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/tui"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

func TestDetachingHiddenChatPreservesUnreadBackgroundEvents(t *testing.T) {
	if got := detachReadFrontier(false, 20, 12); got != 12 {
		t.Fatalf("detachReadFrontier(false, 20, 12) = %d, want 12", got)
	}
	if got := detachReadFrontier(true, 20, 12); got != 20 {
		t.Fatalf("detachReadFrontier(true, 20, 12) = %d, want 20", got)
	}
	if got := detachReadFrontier(true, 10, 12); got != 12 {
		t.Fatalf("detachReadFrontier(true, 10, 12) = %d, want 12", got)
	}
}

func TestARemoteStopMarksTheOpenChatRetiringBeforeItsFeedCloses(t *testing.T) {
	stopped := actionsOpenChat("session-open")
	markActiveChatRetiringForRemoteLifecycle(stopped, "session-open", tui.SessionOperationKindSuspending)
	if !stopped.SessionRetiring() {
		t.Fatal("a remote suspend must mark the open chat retiring")
	}

	launched := actionsOpenChat("session-open")
	markActiveChatRetiringForRemoteLifecycle(launched, "session-open", tui.SessionOperationKindLaunching)
	if launched.SessionRetiring() {
		t.Fatal("a remote launch must not mark the open chat retiring")
	}
}

// Launch finding R5-7: during a session's first turn the Sessions row showed
// the harness's title while the conversation header still said "project via
// fake", until the turn ended. The terminal used to title the record from
// its own copy of the worker poll, so the daemon's later record was
// identical and refreshed nothing. Now only the daemon titles the record:
// the poll leaves the name alone, and the daemon's record carries the new
// title to the row and the header together.
// Hard-won: f2c36f6900: Harness title updates changed the session row but left the open conversation stale until the turn ended; the test checks the title reaches the header immediately.
// Hard-won: e3e9d9fc21: the terminal titled sessions from its own copy of worker polls, so its names could disagree with the web viewer's.
func TestATitleFromTheHarnessReachesTheConversationHeaderWithTheRow(t *testing.T) {
	sessionID := "title-lag"
	record := restLiveSession(sessionID, "2026-09-24T22:30:00Z")
	record.Title = "project via fake"
	state := core.NewStateState()
	state.Sessions.Insert(sessionID, record)
	ctrl := &controller.Controller{Config: core.DefaultConfig(), State: state}
	dashboard := populatedDashboard()
	dashboard.SetState(ctrl.State)
	fixture := client.NewReplacementSessionTestFixture(sessionID, 1)
	active := chat.ActiveChatOpen(
		fixture.Stopped,
		"bundle-1",
		&chat.ChatSessionContext{Config: ctrl.Config, Session: record},
		fixture.Control,
		chat.SessionHeaderIdentity{Title: record.ListedTitle()},
		"",
		chat.NewNotices(),
	)
	chats := map[string]*chat.ActiveChat{sessionID: active}
	if got := chats[sessionID].HeaderTitle(); got != "project via fake" {
		t.Fatalf("header title = %q, want %q", got, "project via fake")
	}

	materialized := core.MaterializedSessionEmpty(sessionID)
	harnessTitle := "r5 suspend probe"
	materialized.SessionTitle = &harnessTitle
	relay := core.NewRelaySnapshot(sessionID)
	update := sessionruntime.SessionManagerUpdateFromView(sessionID, client.ManagedSessionView{
		Attention: core.SessionAttentionUnknown,
		Snapshot: &core.ManagedSessionSnapshot{
			Window:                     core.ProjectionWindowOf(&materialized),
			Materialized:               materialized,
			Operational:                core.NewSharedSnapshot(relay.OperationalState()),
			LatestCredentialSyncSignal: nil,
			WorkerBuild:                nil,
			SubagentRequests:           core.SharedSnapshot[[]core.SubagentToolRequest]{},
			SubagentCompletions:        core.SharedSnapshot[[]core.SubagentCompletion]{},
			SubagentQueueError:         nil,
		},
		Connected:            true,
		ConnectionGeneration: 1,
		Error:                nil,
	})

	projection := applyWorkerPollUpdate(dashboard, update)

	if projection == nil {
		t.Fatal("the poll carried a snapshot but produced no projection")
	}
	if got := ctrl.State.Sessions.Index(sessionID).ListedTitle(); got != "project via fake" {
		t.Fatalf("the poll named the session %q, want it left as %q", got, "project via fake")
	}

	// The daemon's record arrives as `apply_runtime_records` installs it.
	titled := record
	titled.ACPSessionTitle = &harnessTitle
	sessions := ctrl.State.Sessions
	sessions.Insert(sessionID, titled)
	sameRecord := func(a, b *core.SessionRecord) bool { return reflect.DeepEqual(*a, *b) }
	if sessions.Equal(ctrl.State.Sessions, sameRecord) {
		t.Fatal("the record changed")
	}
	ctrl.State.Sessions = sessions
	dashboard.SetState(ctrl.State)
	refreshOpenChats(chats, ctrl, dashboard, core.NewSnapshotMap[string, wiretypes.RuntimeSessionView]())

	row := dashboard.SessionRecord(sessionID)
	if row == nil {
		t.Fatal("the dashboard lost the session record")
	}
	if got := row.ListedTitle(); got != "r5 suspend probe" {
		t.Fatalf("the Sessions row's title = %q, want %q", got, "r5 suspend probe")
	}
	if got := chats[sessionID].HeaderTitle(); got != "r5 suspend probe" {
		t.Fatalf("header title = %q, want %q", got, "r5 suspend probe")
	}
}

// Every warm conversation is pumped on every loop iteration, not only the
// one the focused pane shows. Each of these chats starts on a stopped
// session handle and only reaches its replacement actor while it is being
// pumped, so acquiring both replacement actors proves both were driven.
func TestEveryWarmChatIsPumpedNotOnlyTheFocusedOne(t *testing.T) {
	var fixtures []client.ReplacementSessionTestFixture
	var notices []chat.Notices
	chats := map[string]*chat.ActiveChat{}
	for _, sessionID := range []string{"session-1", "session-2"} {
		fixture := client.NewReplacementSessionTestFixture(sessionID, 1)
		chatNotices := chat.NewNotices()
		chats[sessionID] = chat.ActiveChatOpen(
			fixture.Stopped,
			"bundle-1",
			nil,
			fixture.Control,
			chat.SessionHeaderIdentity{},
			"",
			chatNotices,
		)
		notices = append(notices, chatNotices)
		fixtures = append(fixtures, fixture)
	}

	reconnected := func() bool {
		for _, active := range chats {
			if _, hasNotice := active.Notice(); !active.SessionFeedOpen() || hasNotice {
				return false
			}
		}
		return true
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for !reconnected() {
		if ctx.Err() != nil {
			t.Fatal("both warm conversations reconnected while being pumped: timed out")
		}
		pumpChats(ctx, chats)
	}

	for sessionID, active := range chats {
		if !active.SessionFeedOpen() {
			t.Fatalf("%s: the session feed is not open", sessionID)
		}
	}
	for _, chatNotices := range notices {
		if current, ok := chatNotices.Current(); ok {
			t.Fatalf("a chat reported %q while being pumped", current)
		}
	}
	// The fixtures own the replacement actors the chats reached: keep them
	// alive to here, as Rust's `fixtures` vector does.
	runtime.KeepAlive(fixtures)
}

// A conversation opened on session-1 for the pane-chrome tests, with the
// header identity they read.
func titledPaneChat() *chat.ActiveChat {
	fixture := client.NewReplacementSessionTestFixture("session-1", 1)
	return chat.ActiveChatOpen(
		fixture.Stopped,
		"bundle-1",
		nil,
		fixture.Control,
		chat.SessionHeaderIdentity{
			Target:  "podman-target",
			Profile: "fake",
			Title:   "S4",
		},
		"",
		chat.NewNotices(),
	)
}

// Launch findings B-2 and D-1: a label drawn over the start of the
// conversation's own title made the row read `Conversation e` for Idle. The
// main viewport has no pane chrome now, and the title row must start with the
// target, profile and title, whole.
// Hard-won: bf7797a1ca: Launch findings B-2/D-1 recorded pane chrome overwriting the conversation title; the render assertion checks the target, profile, and title stay visible.
func TestTheConversationTitleKeepsTheTargetProfileAndTitleWhole(t *testing.T) {
	dashboard := populatedDashboard()
	chats := focusedChats(dashboard, titledPaneChat())
	terminal := newDashboardTerminal(140, 40)
	terminal.draw(func(frame *chat.Frame) {
		tui.RenderCombined(frame, dashboard, chats, map[tui.PaneId]string{}, false)
	})
	rows := terminal.rows()
	var title string
	found := false
	for _, row := range rows {
		if strings.Contains(row, "podman-target") && strings.Contains(row, "╭") {
			title, found = row, true
			break
		}
	}
	if !found {
		t.Fatalf("no conversation title row:\n%s", strings.Join(rows, "\n"))
	}
	if !strings.Contains(title, "╭ podman-target  ") {
		t.Fatalf("%s", title)
	}
	if !strings.Contains(title, "  fake  S4") {
		t.Fatalf("%s", title)
	}
}

// An attached conversation hidden behind Priority is not being read: it is
// not on screen, so it neither advances read receipts nor hides its own
// notification card; showing it again restores both.
func TestAConversationBehindPriorityIsNotOnScreen(t *testing.T) {
	dashboard := populatedDashboard()
	chats := focusedChats(dashboard, titledPaneChat())
	context := &dashboardContext{dashboard: dashboard, chats: chats}
	card := wiretypes.NotificationCard{
		SinceMs: 1,
		Badge:   core.NotificationKindImportant,
		Entries: []core.NotificationStackEntry{{
			CompletedAtMs: 1, CompletedOrdinal: 1, Kind: core.NotificationKindImportant, Message: core.EntryMessageNone{},
		}},
		Dismissal: core.NotificationDismissalReadThrough{Value: 1},
	}
	cards := core.NewSnapshotMap[string, wiretypes.NotificationCard]()
	cards.Insert("session-1", card)
	dashboard.SetNotificationCards(&cards)
	item := core.PriorityItem{ID: "answer:session-1:1", Seq: 1, UnreadSeq: 1, SessionID: "session-1", Kind: core.PriorityKindFollowUp, Actions: core.PriorityActions{QuickReply: true, OpenSession: true}}
	dashboard.SetPriority(
		&core.PriorityNotifications{Incarnation: "test", Count: 1, WaitingSessionIDs: []string{"session-1"}, Items: []core.PriorityItem{item}},
		&core.PriorityActivity{Incarnation: "test", HighWaterSeq: 1, UnreadCount: 1, Items: []core.PriorityItem{item}},
	)
	waiting := func() bool {
		return dashboard.PriorityWaiting() == 1
	}

	if got := context.conversationsOnScreen(); len(got) != 1 || got[0] != "session-1" || !waiting() {
		t.Fatalf("a shown conversation is read: on screen %v, card waiting %v", got, waiting())
	}
	dashboard.ShowPriority()
	if got := context.conversationsOnScreen(); len(got) != 0 {
		t.Fatalf("on screen behind Priority: %v", got)
	}
	if context.visibleChat() != nil {
		t.Fatal("the attached chat is visible behind Priority")
	}
	if !waiting() {
		t.Fatal("the hidden conversation still suppresses its card")
	}
	dashboard.ShowSession()
	if got := context.conversationsOnScreen(); len(got) != 1 || !waiting() {
		t.Fatalf("showing the session restores it: on screen %v", got)
	}

	// Events arriving for the hidden conversation do not move its read
	// receipt.
	dashboard.ShowPriority()
	projection := core.MaterializedSessionEmpty("session-1")
	projection.AppliedEventOrdinal = 40
	chats["session-1"].ApplyMaterialized(&projection, nil, nil)
	if chats["session-1"].LatestEventOrdinal() == 0 {
		t.Fatal("the fixture received no events")
	}
	state := core.NewStateState()
	record := *dashboard.SessionRecord("session-1")
	record.ViewedThroughEventOrdinal = 0
	state.Sessions.Insert("session-1", record)
	context.controller = controller.Controller{State: state}
	context.acknowledgeVisibleChats()
	if through := context.controller.State.Sessions.GetShared("session-1").ViewedThroughEventOrdinal; through != 0 {
		t.Fatalf("the hidden conversation's receipt advanced to %d", through)
	}
}

// Escape cancels an attach only for the conversation the viewport shows.
// Behind Priority the remembered session's attach is not that, so the key is
// not its cancel.
func TestEscapeDoesNotCancelAnAttachHiddenBehindPriority(t *testing.T) {
	dashboard := populatedDashboard()
	focusedChats(dashboard, titledPaneChat())
	context := &dashboardContext{
		dashboard:           dashboard,
		openingChatSessions: map[tui.PaneId]string{dashboard.FocusedPane(): "session-1"},
	}
	escape := tea.KeyPressMsg{Code: tea.KeyEscape}
	cancels := func() bool {
		return openingCancelEvent(escape, context.focusedPaneIsOpening(), false, false)
	}
	if !cancels() {
		t.Fatal("Escape does not cancel the attach of the conversation on screen")
	}
	dashboard.ShowPriority()
	if cancels() {
		t.Fatal("Escape on Priority cancelled the hidden conversation's attach")
	}
	dashboard.ShowSession()
	if !cancels() {
		t.Fatal("showing the session does not restore the cancel")
	}
}
