// Port of the pointer-selection tests of mj-cli/src/dashboard/tests.rs: a
// drag inside a pane, over a failed session's error, and from the prompt.

package cli

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/tui"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// requireRouting is `assert_eq!(routing, want)`.
func requireRouting(t *testing.T, got, want selectionRouting) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("selection routing = %#v, want %#v", got, want)
	}
}

// A drag inside a pane belongs to that pane: the range stops at its last
// row even though the pointer left it, and the copied text is the pane's
// own rows without borders or anything drawn around it.
func TestDraggingInsideAPaneCopiesOnlyThatPanesRows(t *testing.T) {
	dashboard := populatedDashboard()
	terminal := newDashboardTerminal(120, 30)
	selection := chat.NewSelectionState()
	// Hard-won: quota review: the Profiles rows raced background provider
	// discovery, so the copied rows sometimes read "CODEX (RESOLVING)".
	// Each draw polls discovery; redraw until the Codex profile is placed.
	deadline := time.Now().Add(30 * time.Second)
	for {
		drawWithSelection(terminal, dashboard, &selection)
		screen := strings.Join(terminal.rows(), "\n")
		if !strings.Contains(screen, "RESOLVING") {
			break
		}
		if !time.Now().Before(deadline) {
			t.Fatal("quota provider discovery did not finish")
		}
		time.Sleep(10 * time.Millisecond)
	}
	registered := dashboard.FrameSurfaces().Surface(chat.SurfaceIdDashboardPane(2))
	if registered == nil {
		t.Fatal("quotas pane registered")
	}
	quotas := *registered
	rect := quotas.Rect

	pressX, pressY := rect.Min.X, rect.Min.Y+1
	// Drag out past the pane's bottom-right corner, into the footer.
	releaseX, releaseY := rect.Max.X+10, rect.Max.Y+5
	requireRouting(t,
		routeSelectionEvent(&selection, dashboard.FrameSurfaces(), leftMouseDown(pressX, pressY)),
		selectionRoutingConsumed{})
	requireRouting(t,
		routeSelectionEvent(&selection, dashboard.FrameSurfaces(), leftMouseDrag(releaseX, releaseY)),
		selectionRoutingConsumed{})
	requireRouting(t,
		routeSelectionEvent(&selection, dashboard.FrameSurfaces(), leftMouseUp(releaseX, releaseY)),
		selectionRoutingCopy{
			surface: chat.SurfaceIdDashboardPane(2),
			selectionRange: chat.SelectionRange{
				Start: chat.NewContentPos(1, 0),
				End:   chat.NewContentPos(rect.Dy()-1, rect.Dx()-1),
			},
		})

	text := drawWithSelection(terminal, dashboard, &selection)
	if text == nil {
		t.Fatal("the selection covers text")
	}
	want := []string{" + refreshing…", "OPENAI", " + refreshing…"}
	if got := rustLines(*text); !reflect.DeepEqual(got, want) {
		t.Fatalf("copied lines = %q, want %q", got, want)
	}
	// Exactly the two selected pane rows are reversed, border columns and
	// the pane above included.
	var expected []cellPosition
	for y := rect.Min.Y + 1; y < rect.Max.Y; y++ {
		for x := rect.Min.X; x < rect.Max.X; x++ {
			expected = append(expected, cellPosition{x, y})
		}
	}
	if got := reversedCells(terminal); !reflect.DeepEqual(got, expected) {
		t.Fatalf("reversed cells = %v, want %v", got, expected)
	}
}

// A failed session has no chat, so nothing else registers its pane: the
// error a bug report needs must still copy without the box around it,
// whether the target failed or a close failed after it.
// Hard-won: #1247: a failed session's error could not be selected.
func TestDraggingOverAFailedSessionCopiesItsError(t *testing.T) {
	const failure = "worker socket /run/hel/abc: no such file"
	for _, step := range []struct {
		state     core.SessionState
		errorLine string
	}{
		{core.SessionStateError, failure},
		{core.SessionStateClosing, "Operation failed: " + failure},
	} {
		state, errorLine := step.state, step.errorLine
		dashboard := populatedDashboardWith(func(sessions *core.StateState) {
			session := sessions.Sessions.GetMut("session-1")
			if session == nil {
				t.Fatal("session-1")
			}
			session.State = state
			lastError := failure
			session.LastError = &lastError
		})
		var transitionFailure *core.SessionTransitionKind
		if kind, ok := state.TransitionKind(); ok {
			transitionFailure = &kind
		}
		verdicts := core.NewSnapshotMap[string, wiretypes.SessionVerdict]()
		verdicts.Insert("session-1", wiretypes.SessionVerdict{
			LiveDashboard:     state.IsActive(),
			TransitionFailure: transitionFailure,
			NeedsPerson:       true,
		})
		dashboard.SetSessionVerdicts(verdicts)
		dashboard.SelectActiveSession("session-1")
		terminal := newDashboardTerminal(120, 30)
		selection := chat.NewSelectionState()
		drawWithSelection(terminal, dashboard, &selection)
		registered := dashboard.FrameSurfaces().Surface(chat.SurfaceIdFailurePane(dashboard.FocusedPane().Raw()))
		if registered == nil {
			t.Fatalf("%v: no failure pane registered:\n%s", state, strings.Join(terminal.rows(), "\n"))
		}
		failurePane := *registered
		rect := failurePane.Rect

		// Drag out past the bottom-right corner, over the borders around it.
		pressX, pressY := rect.Min.X, rect.Min.Y
		releaseX, releaseY := rect.Max.X+10, rect.Max.Y+5
		for _, event := range []tea.Msg{
			leftMouseDown(pressX, pressY),
			leftMouseDrag(releaseX, releaseY),
		} {
			requireRouting(t,
				routeSelectionEvent(&selection, dashboard.FrameSurfaces(), event),
				selectionRoutingConsumed{})
		}
		released := routeSelectionEvent(&selection, dashboard.FrameSurfaces(), leftMouseUp(releaseX, releaseY))
		if copied, ok := released.(selectionRoutingCopy); !ok || copied.surface != failurePane.ID {
			t.Fatalf("%v: release routed %#v, want a copy of %#v", state, released, failurePane.ID)
		}

		text := drawWithSelection(terminal, dashboard, &selection)
		if text == nil {
			t.Fatalf("%v: the selection covers the error", state)
		}
		if !slices.Contains(rustLines(*text), errorLine) {
			t.Fatalf("%v: %q", state, *text)
		}
		if strings.ContainsAny(*text, "│╭╰─") {
			t.Fatalf("%v: %q", state, *text)
		}
	}
}

func TestPromptPressFocusesBeforeReleaseAndPreservesDragSelection(t *testing.T) {
	dashboard := populatedDashboard()
	dashboard.FocusSessions()
	fixture := client.NewReplacementSessionTestFixture("session-1", 1)
	notices := chat.NewNotices()
	active := chat.ActiveChatOpen(
		fixture.Stopped,
		"bundle-1",
		nil,
		fixture.Control,
		chat.SessionHeaderIdentity{},
		"select this prompt text",
		notices,
	)
	notices.Clear()
	chats := focusedChats(dashboard, active)
	terminal := newDashboardTerminal(120, 40)
	terminal.draw(func(frame *chat.Frame) {
		tui.RenderCombined(frame, dashboard, chats, map[tui.PaneId]string{}, false)
	})
	registered := dashboard.FrameSurfaces().Surface(chat.SurfaceIdPromptInput{})
	if registered == nil {
		t.Fatal("the prompt input is not registered")
	}
	prompt := registered.Rect
	selection := chat.NewSelectionState()
	requireRouting(t,
		routePromptSelection(&selection, dashboard, leftMouseDown(prompt.Min.X, prompt.Min.Y)),
		selectionRoutingConsumed{})
	if !dashboard.PromptHasFocus() {
		t.Fatal("focus must change before mouse-up")
	}
	requireNoSelectionRange(t, &selection, "the press remains a click candidate")
	requireRouting(t,
		routePromptSelection(&selection, dashboard, leftMouseDrag(prompt.Min.X+5, prompt.Min.Y)),
		selectionRoutingConsumed{})
	if _, ok := selection.Range(); !ok {
		t.Fatal("the drag must start a selection")
	}
	released := routePromptSelection(&selection, dashboard, leftMouseUp(prompt.Min.X+5, prompt.Min.Y))
	if copied, ok := released.(selectionRoutingCopy); !ok || copied.surface != (chat.SurfaceIdPromptInput{}) {
		t.Fatalf("release routed %#v, want a copy of the prompt input", released)
	}
}

func TestPreviewTextGestureOwnsReplayAcrossLiveHandoff(t *testing.T) {
	dashboard := populatedDashboard()
	sessionID := "session-1"
	request := core.ElicitationRequest{ID: "preview-gesture", Message: "Choose a path", Fields: []core.ElicitationField{{ID: "choice", Title: "Choice", Kind: core.ElicitationFieldKindSingleSelect{Options: []core.ElicitationOption{{Value: "a", Title: "Alpha"}, {Value: "b", Title: "Beta"}}}}}}
	materialized := core.MaterializedSessionEmpty(sessionID)
	materialized.PendingElicitations = []core.ElicitationRequest{request}
	dashboard.ApplyMaterializedSession(&materialized)
	form := wiretypes.CardFormElicitation(&request, 1)
	var cards core.SnapshotMap[string, wiretypes.NotificationCard]
	cards.Insert(sessionID, wiretypes.NotificationCard{SinceMs: 1, Badge: core.NotificationKindNeedsInput, Form: &form})
	dashboard.SetNotificationCards(&cards)
	dashboard.ShowPriority()
	dashboard.SetPriorityTab(tui.PriorityTabDecisions)
	fixture := client.NewReplacementSessionTestFixture(sessionID, 1)
	relay := core.NewRelaySnapshot(sessionID)
	fixture.ReplacementView.SendReplace(client.ManagedSessionView{Connected: true, ConnectionGeneration: 1, Snapshot: &core.ManagedSessionSnapshot{Materialized: materialized, Operational: core.NewSharedSnapshot(relay.OperationalState())}})
	handle, err := fixture.Control.Session(context.Background(), sessionID)
	if err != nil {
		t.Fatal(err)
	}
	active := chat.ActiveChatOpen(handle, "bundle-1", nil, fixture.Control, chat.SessionHeaderIdentity{}, "", chat.NewNotices())
	chats := map[string]*chat.ActiveChat{}
	context := &dashboardContext{dashboard: dashboard, chats: chats, selection: chat.NewSelectionState()}
	terminal := newDashboardTerminal(120, 40)
	draw := func() {
		terminal.draw(func(frame *chat.Frame) { tui.RenderCombined(frame, dashboard, chats, map[tui.PaneId]string{}, false) })
	}
	draw()
	// Press a point in the preview's selectable text, then attach before release.
	rows := terminal.rows()
	x, y := -1, -1
	for row, line := range rows {
		if i := strings.Index(line, "Decline"); i >= 0 {
			x = chat.RawLine(line[:i]).Width()
		}
		if strings.Contains(line, "Loading form…") {
			y = row
		}
	}
	if x < 0 {
		t.Fatalf("preview missing: %s", strings.Join(rows, "\n"))
	}
	route := context.routeSelection(leftMouseDown(x, y))
	if _, ok := route.(selectionRoutingConsumed); !ok {
		t.Fatalf("preview press routed %T", route)
	}
	chats[sessionID] = active
	draw()
	route = context.routeSelection(leftMouseUp(x, y))
	if forward, ok := route.(selectionRoutingForward); ok {
		var action tui.DashboardAction
		var outcome chat.ChatEventOutcome
		dispatchEvent(context, forward.event, &action, &outcome)
	}
	rows = terminal.rows()
	dx, dy := -1, -1
	for row, line := range rows {
		if i := strings.Index(line, "Decline"); i >= 0 {
			dx = chat.RawLine(line[:i]).Width()
			dy = row
			break
		}
	}
	if dx != x || dy != y {
		t.Fatalf("fixture did not reflow Decline under preview click: preview=(%d,%d) live=(%d,%d)", x, y, dx, dy)
	}
	if dx < 0 {
		t.Fatalf("live Decline missing: %s", strings.Join(rows, "\n"))
	}
	for _, event := range []tea.Msg{leftMouseDown(dx+2, dy), leftMouseUp(dx+2, dy)} {
		if forward, ok := context.routeSelection(event).(selectionRoutingForward); ok {
			var action tui.DashboardAction
			var outcome chat.ChatEventOutcome
			dispatchEvent(context, forward.event, &action, &outcome)
		}
	}
	if !active.HasElicitation() {
		t.Fatal("quick follow-up answered the request")
	}
	// An ignored click must not extend the window from the original release.
	time.Sleep(chat.DoubleClickInterval / 2)
	for _, event := range []tea.Msg{leftMouseDown(dx+2, dy), leftMouseUp(dx+2, dy)} {
		if _, ok := context.routeSelection(event).(selectionRoutingForward); ok {
			t.Fatal("follow-up inside the window escaped")
		}
	}
	time.Sleep(chat.DoubleClickInterval/2 + 25*time.Millisecond)
	for _, event := range []tea.Msg{leftMouseDown(dx+2, dy), leftMouseUp(dx+2, dy)} {
		if forward, ok := context.routeSelection(event).(selectionRoutingForward); ok {
			var action tui.DashboardAction
			var outcome chat.ChatEventOutcome
			dispatchEvent(context, forward.event, &action, &outcome)
		}
	}
	if active.HasElicitation() {
		t.Fatal("later click did not act")
	}
}

func TestPreviewLoadingClicksDoNotRenewWindow(t *testing.T) {
	dashboard := populatedDashboard()
	sessionID := "session-1"
	request := core.ElicitationRequest{ID: "preview-gesture", Message: "Choose a path", Fields: []core.ElicitationField{{ID: "choice", Title: "Choice", Kind: core.ElicitationFieldKindSingleSelect{Options: []core.ElicitationOption{{Value: "a", Title: "Alpha"}, {Value: "b", Title: "Beta"}}}}}}
	materialized := core.MaterializedSessionEmpty(sessionID)
	materialized.PendingElicitations = []core.ElicitationRequest{request}
	dashboard.ApplyMaterializedSession(&materialized)
	form := wiretypes.CardFormElicitation(&request, 1)
	var cards core.SnapshotMap[string, wiretypes.NotificationCard]
	cards.Insert(sessionID, wiretypes.NotificationCard{SinceMs: 1, Badge: core.NotificationKindNeedsInput, Form: &form})
	dashboard.SetNotificationCards(&cards)
	dashboard.ShowPriority()
	dashboard.SetPriorityTab(tui.PriorityTabDecisions)
	fixture := client.NewReplacementSessionTestFixture(sessionID, 1)
	relay := core.NewRelaySnapshot(sessionID)
	fixture.ReplacementView.SendReplace(client.ManagedSessionView{Connected: true, ConnectionGeneration: 1, Snapshot: &core.ManagedSessionSnapshot{Materialized: materialized, Operational: core.NewSharedSnapshot(relay.OperationalState())}})
	handle, err := fixture.Control.Session(context.Background(), sessionID)
	if err != nil {
		t.Fatal(err)
	}
	active := chat.ActiveChatOpen(handle, "bundle-1", nil, fixture.Control, chat.SessionHeaderIdentity{}, "", chat.NewNotices())
	chats := map[string]*chat.ActiveChat{}
	context := &dashboardContext{dashboard: dashboard, chats: chats, selection: chat.NewSelectionState()}
	terminal := newDashboardTerminal(120, 40)
	draw := func() {
		terminal.draw(func(frame *chat.Frame) { tui.RenderCombined(frame, dashboard, chats, map[tui.PaneId]string{}, false) })
	}
	draw()
	// Press a point in the preview's selectable text, then attach before release.
	rows := terminal.rows()
	x, y := -1, -1
	for row, line := range rows {
		if i := strings.Index(line, "Decline"); i >= 0 {
			x = chat.RawLine(line[:i]).Width()
		}
		if strings.Contains(line, "Loading form…") {
			y = row
		}
	}
	if x < 0 {
		t.Fatalf("preview missing: %s", strings.Join(rows, "\n"))
	}
	for _, event := range []tea.Msg{leftMouseDown(x, y), leftMouseUp(x, y)} {
		if _, ok := context.routeSelection(event).(selectionRoutingConsumed); !ok {
			t.Fatal("first preview click escaped")
		}
	}
	time.Sleep(chat.DoubleClickInterval / 2)
	for _, event := range []tea.Msg{leftMouseDown(x, y), leftMouseUp(x, y)} {
		if _, ok := context.routeSelection(event).(selectionRoutingConsumed); !ok {
			t.Fatal("second preview click escaped")
		}
	}
	chats[sessionID] = active
	draw()
	time.Sleep(chat.DoubleClickInterval/2 + 30*time.Millisecond)
	for _, event := range []tea.Msg{leftMouseDown(x+2, y), leftMouseUp(x+2, y)} {
		if forward, ok := context.routeSelection(event).(selectionRoutingForward); ok {
			var action tui.DashboardAction
			var outcome chat.ChatEventOutcome
			dispatchEvent(context, forward.event, &action, &outcome)
		}
	}
	if active.HasElicitation() {
		t.Fatal("second loading click extended the window")
	}
}
