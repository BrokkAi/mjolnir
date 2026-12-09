// Tests of the Priority centerpiece (#1891): the pinned Sessions row, the
// chronological deck and its filter, the review check-in card, what survives
// a trip to a session, and the `N waiting` chip.

package tui

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// priorityDashboard is notificationsPaneDashboard (questions q1 at 30 ms and
// q2 at 20 ms, an important update i1 at 10 ms, all inferred from session
// activity) with two quiet sessions, d1 and d2, that decisions can belong to.
// The Priority view is shown.
func priorityDashboard() *DashboardState {
	dashboard := notificationsPaneDashboard()
	for _, id := range []string{"d1", "d2"} {
		session := runningSession()
		session.ID = id
		session.Title = "Decider " + id
		session.ACPSessionTitle = nil
		session.UpdatedAt = ""
		dashboard.state.Mut().Sessions.Insert(id, session)
		serveAttention(dashboard, []string{id}, core.SessionAttentionIdle)
	}
	return dashboard
}

func decisionAt(id, sessionID string, createdAtMs int64) core.DecisionCard {
	card := decisionFixtureCard(id, sessionID)
	card.CreatedAtMs = createdAtMs
	return card
}

// The deck lists everything by time, newest first, whatever kind it is. A tie
// goes to the Decision Card, and two cards of one kind to the lower id.
func TestPriorityDeckInterleavesDecisionsAndNotificationsNewestFirst(t *testing.T) {
	dashboard := priorityDashboard()
	dashboard.SetDecisionCards([]core.DecisionCard{
		decisionAt("dec_t", "d2", 20), // ties q2
		decisionAt("dec_z", "d1", 35),
		decisionAt("dec_b", "d1", 25), // ties dec_a
		decisionAt("dec_a", "d2", 25),
	})
	want := []string{"dec_z", "q1", "dec_a", "dec_b", "dec_t", "q2", "i1"}
	if got := entryIDs(dashboard); !slices.Equal(got, want) {
		t.Fatalf("deck %q, want %q", got, want)
	}
	if dashboard.PriorityWaiting() != 7 || dashboard.priorityDecisionCount() != 4 {
		t.Fatalf("counts %d and %d", dashboard.PriorityWaiting(), dashboard.priorityDecisionCount())
	}

	// Skip sends the head behind everything not skipped, across both kinds.
	dashboard.focus = FocusNotifications
	dashboard.HandleKey(altKey('s'))
	want = []string{"q1", "dec_a", "dec_b", "dec_t", "q2", "i1", "dec_z"}
	if got := entryIDs(dashboard); !slices.Equal(got, want) {
		t.Fatalf("after Skip %q, want %q", got, want)
	}

	// Decisions only keeps just the Decision Cards, in the same order, and
	// the count of what waits does not shrink with it.
	dashboard.SetPriorityFilter(PriorityFilterDecisions)
	want = []string{"dec_a", "dec_b", "dec_t", "dec_z"}
	if got := entryIDs(dashboard); !slices.Equal(got, want) {
		t.Fatalf("Decisions only %q, want %q", got, want)
	}
	if dashboard.PriorityWaiting() != 7 {
		t.Fatalf("waiting %d", dashboard.PriorityWaiting())
	}
	// Alt+a flips the filter back.
	dashboard.HandleKey(altKey('a'))
	if dashboard.PriorityFilter() != PriorityFilterAll || len(entryIDs(dashboard)) != 7 {
		t.Fatal("Alt+a returns to All")
	}
}

// A session's open Decision Card does not stand in for its other cards: a
// prose question asked about something else, and a session with a review
// check-in, keep their notification beside the card. Only Decisions only
// leaves them out.
func TestAPriorityDecisionCardLeavesTheSessionsOtherCardsAlone(t *testing.T) {
	dashboard := priorityDashboard()
	checkin := reviewCheckinCard()
	checkin.SessionID = "q2"
	checkin.CreatedAtMs = 50
	dashboard.SetDecisionCards([]core.DecisionCard{decisionAt("dec_q1", "q1", 60), checkin})
	want := []string{"dec_q1", "dec_review", "q1", "q2", "i1"}
	if got := entryIDs(dashboard); !slices.Equal(got, want) {
		t.Fatalf("All %q, want %q", got, want)
	}
	dashboard.SetPriorityFilter(PriorityFilterDecisions)
	if got, want := entryIDs(dashboard), []string{"dec_q1", "dec_review"}; !slices.Equal(got, want) {
		t.Fatalf("Decisions only %q, want %q", got, want)
	}
}

// However many cards wait, the expanded card keeps rows for its message, and
// a taller terminal gives the extra rows to it rather than to previews.
func TestTheExpandedPriorityCardKeepsItsMessageWhenManyCardsWait(t *testing.T) {
	dashboard := dashboardWithSession(runningSession())
	dashboard.state.Mut().Sessions.Clear()
	for index := range 25 {
		session := runningSession()
		session.ID = fmt.Sprintf("n%02d", index)
		session.Title = fmt.Sprintf("Waiter %02d", index)
		session.ACPSessionTitle = nil
		session.UpdatedAt = ""
		dashboard.state.Mut().Sessions.Insert(session.ID, session)
		serveAttention(dashboard, []string{session.ID}, core.SessionAttentionNeedsInput)
		recency := uint64(1000 + index)
		message := fmt.Sprintf("Question body for waiter %02d?", index)
		details := dashboard.sessionDetails.Mut()
		if *details == nil {
			*details = map[string]*SessionDetail{}
		}
		(*details)[session.ID] = &SessionDetail{lastActivityAtMs: &recency, lastAgentMessage: &message}
	}
	dashboard.ShowPriority()
	dashboard.focus = FocusNotifications
	expanded := func(height int) int {
		terminal := newRatatuiTestTerminal(100, height)
		lines := terminal.drawPriority(dashboard, map[string]*chat.ActiveChat{})
		// The newest waiter leads and is expanded.
		if !anyLineContains(lines, "Question body for waiter 24?") {
			t.Fatalf("height %d lost the selected message:\n%s", height, strings.Join(lines, "\n"))
		}
		buttons := slices.IndexFunc(lines, func(line string) bool { return strings.Contains(line, "Go to Session") })
		if buttons < 0 {
			t.Fatalf("height %d lost the buttons", height)
		}
		return buttons
	}
	if short, tall := expanded(20), expanded(44); tall <= short {
		t.Fatalf("expanded card ends at row %d on 20 rows and %d on 44: the extra rows went to previews", short, tall)
	}
}

// The sidebar's first row is Priority, always: above every project, through a
// filter that matches no session, and in every workspace. It names a view, so
// choosing it never adds or selects a session record.
func TestThePriorityRowIsPinnedFirstAndSwitchesTheViewport(t *testing.T) {
	dashboard := pinDashboard()
	dashboard.SetDecisionCards([]core.DecisionCard{decisionAt("dec_1", "session-3", 1)})
	sessionsBefore := len(dashboard.orderedSessions())
	if _, ok := dashboard.sessionOrder().rows()[0].(SessionsRowPriority); !ok {
		t.Fatalf("first row %T", dashboard.sessionOrder().rows()[0])
	}
	rowsOf := func() []string { return drawn(dashboard, 140, 40) }
	priorityRow := func(lines []string) int {
		return slices.IndexFunc(lines, func(line string) bool { return strings.Contains(line, "Priority (1)") })
	}
	sessionRow := func(lines []string) int {
		return slices.IndexFunc(lines, func(line string) bool { return strings.Contains(line, "ACP pretty name") })
	}
	lines := rowsOf()
	if priorityRow(lines) < 0 || priorityRow(lines) > sessionRow(lines) {
		t.Fatalf("Priority row is not first:\n%s", strings.Join(lines, "\n"))
	}

	// A filter that leaves one session still shows Priority above it.
	dashboard.FocusSessions()
	dashboard.HandleKey(key('/'))
	for _, ch := range "session-2" {
		dashboard.HandleKey(key(ch))
	}
	lines = rowsOf()
	if priorityRow(lines) < 0 || priorityRow(lines) > sessionRow(lines) {
		t.Fatalf("a filter hid or reordered Priority:\n%s", strings.Join(lines, "\n"))
	}
	dashboard.HandleKey(key(tea.KeyEscape))
	dashboard.HandleKey(key(tea.KeyEscape))

	// The keyboard: Up from the first session reaches Priority, which shows
	// the deck and leaves the session the conversation will return to.
	dashboard.FocusSessions()
	dashboard.SelectActiveSession("session-1")
	dashboard.HandleKey(key(tea.KeyUp))
	if !dashboard.ViewingPriority() {
		t.Fatal("Up from the first session shows Priority")
	}
	if attached, _ := dashboard.AttachedSessionID(); attached != "session-1" {
		t.Fatalf("the remembered session is %q", attached)
	}
	lines = rowsOf()
	if !strings.Contains(strings.Join(lines, "\n"), "Priority (1) · ") && !slices.ContainsFunc(lines, func(line string) bool { return strings.Contains(line, "╭ Priority") }) {
		t.Fatalf("the main viewport is not Priority:\n%s", strings.Join(lines, "\n"))
	}
	dashboard.HandleKey(key(tea.KeyDown))
	if dashboard.ViewingPriority() {
		t.Fatal("Down leaves Priority for the first session")
	}
	if len(dashboard.orderedSessions()) != sessionsBefore {
		t.Fatal("Priority is not a session record")
	}

	// The pointer: a click on the row shows Priority; a click on a session
	// row shows that session.
	rowArea := *dashboard.priorityRowArea
	paneControlsClick(dashboard, uv.Pos(rowArea.Min.X+2, rowArea.Min.Y))
	if !dashboard.ViewingPriority() {
		t.Fatal("a click on the Priority row shows Priority")
	}
	rowsOf()
	for _, area := range dashboard.sessionRowAreas {
		if dashboard.orderedSessions()[area.First].ID == "session-2" {
			paneControlsClick(dashboard, uv.Pos(area.Second.Min.X+2, area.Second.Min.Y))
		}
	}
	if dashboard.ViewingPriority() {
		t.Fatal("a click on a session row shows the session")
	}
	pinRequireSelected(t, dashboard, "session-2")

	// Every workspace keeps the row.
	dashboard.SetActiveWorkspace(nil)
	if _, ok := dashboard.sessionOrder().rows()[0].(SessionsRowPriority); !ok {
		t.Fatal("the row follows a workspace change")
	}
}

// Priority keeps its place when the person goes to a session and comes back:
// the selected card, the scroll, the filter, and what they were typing.
func TestPriorityRemembersItsStateAcrossGoToSession(t *testing.T) {
	dashboard := priorityDashboard()
	dashboard.SetDecisionCards([]core.DecisionCard{decisionAt("dec_1", "d1", 40), decisionAt("dec_2", "d2", 35)})
	// dec_1, dec_2, q1, q2, i1: choose the third card, scroll it, type to it.
	dashboard.HandleKey(altKey(']'))
	dashboard.HandleKey(altKey(']'))
	drawn(dashboard, 140, 50)
	if got := entryIDs(dashboard)[0]; got != "q1" {
		t.Fatalf("selected %q", got)
	}
	var long []string
	for i := range 80 {
		long = append(long, fmt.Sprintf("line %d", i))
	}
	text := strings.Join(long, "\n")
	mutableSessionDetail(dashboard, "q1").lastAgentMessage = &text
	drawn(dashboard, 140, 50)
	dashboard.scrollNotification(7)
	drawn(dashboard, 140, 50)
	scroll := dashboard.notifications.scroll
	typeDecisionText(dashboard, "draft for q1")
	dashboard.SetPriorityFilter(PriorityFilterAll)
	top := dashboard.notifications.priority.top

	// Go to Session shows that session's conversation.
	dashboard.HandleKey(altKey('g'))
	if dashboard.ViewingPriority() {
		t.Fatal("Go to Session leaves Priority")
	}
	if selected, _ := dashboard.SelectedSessionID(); selected != "q1" {
		t.Fatalf("went to %q", selected)
	}
	drawn(dashboard, 140, 50)

	dashboard.ShowPriority()
	dashboard.focus = FocusNotifications
	drawn(dashboard, 140, 50)
	if got := entryIDs(dashboard)[0]; got != "q1" {
		t.Fatalf("returned to %q", got)
	}
	if dashboard.notifications.scroll != scroll || dashboard.notifications.priority.top != top {
		t.Fatalf("scroll %d top %d, want %d and %d", dashboard.notifications.scroll, dashboard.notifications.priority.top, scroll, top)
	}
	if draft := dashboard.quickReplyMut("q1").editor.SingleLinePromptText(); draft != "draft for q1" {
		t.Fatalf("draft %q", draft)
	}
	if dashboard.PriorityFilter() != PriorityFilterAll {
		t.Fatal("the filter changed")
	}

	// The filter survives too.
	dashboard.SetPriorityFilter(PriorityFilterDecisions)
	dashboard.HandleKey(altKey('g'))
	dashboard.ShowPriority()
	if dashboard.PriorityFilter() != PriorityFilterDecisions {
		t.Fatal("the filter was lost")
	}
}

func reviewCheckinCard() core.DecisionCard {
	card := decisionFixtureCard("dec_review", "d1")
	card.Kind = core.DecisionCardKindReviewCheckin
	card.ReviewRoot = "/work/mj-1891-worktree"
	card.ReviewRound = 3
	card.Headline = "Round 3 is not converging"
	card.Options = []core.DecisionOption{
		{ID: "continue", Label: "Continue", Consequence: "Continue fixing findings on the current approach."},
		{ID: "redesign", Label: "Redesign", Consequence: "Pause and simplify or redesign the approach."},
		{ID: "subset", Label: "Push a clean subset", Consequence: "Push a clean subset first while tricky pieces iterate."},
	}
	card.ContextQA = nil
	card.Evidence = nil
	return card
}

// A review check-in is answered, never dismissed: it says what it is, offers
// no Dismiss, and refuses the clear command by key, by click and by the
// action itself.
func TestAReviewCheckinHasNoDismissal(t *testing.T) {
	dashboard := priorityDashboard()
	checkin := reviewCheckinCard()
	// The check-in is the newest card, so it is the expanded one.
	checkin.CreatedAtMs = time.Now().UnixMilli()
	dashboard.SetDecisionCards([]core.DecisionCard{checkin, decisionFixtureCard("dec_plain", "d2")})
	dashboard.focus = FocusNotifications
	lines := drawn(dashboard, 140, 50)
	text := strings.Join(lines, "\n")
	for _, want := range []string{"Review check-in (round 3)", "mj-1891-worktree", "Go to Session", "Skip"} {
		if !strings.Contains(text, want) {
			t.Fatalf("%q missing:\n%s", want, text)
		}
	}
	// The expanded check-in has no Dismiss button; the next card does.
	expanded := strings.Join(lines[:strings.Index(text, "DECISION")/140+1], "\n")
	if strings.Contains(expanded, "Dismiss") {
		t.Fatalf("the check-in offers Dismiss:\n%s", expanded)
	}
	if availability := spec(CommandIdNotificationClear).available(dashboard); availability != (AvailabilityHidden{}) {
		t.Fatalf("Clear availability %#v", availability)
	}
	requireDashboardAction(t, dashboard.HandleKey(altKey('n')), DashboardActionNone{})
	requireDashboardAction(t, dashboard.notificationAction(CommandIdNotificationClear), DashboardActionNone{})
	if len(entryIDs(dashboard)) != 5 || dashboard.notifications.decisions.inFlight["dec_review"].commandID != "" {
		t.Fatal("a response was sent")
	}

	// Choosing an option still answers it.
	dashboard.HandleKey(altKey('1'))
	action := dashboard.HandleKey(key(tea.KeyEnter))
	respond, ok := action.(DashboardActionRespondDecision)
	if !ok || respond.DecisionID != "dec_review" || respond.OptionID != "continue" {
		t.Fatalf("action %#v", action)
	}
}

// The `N waiting` chip is on a conversation's top border while cards wait,
// beside a collapsed or stacked sidebar too, and a click or the chord shows
// Priority.
func TestTheWaitingChipAndShortcutReachPriorityFromAConversation(t *testing.T) {
	for _, layout := range []struct {
		name   string
		width  int
		minify bool
	}{
		{"wide with Sessions minimized", 140, true},
		{"narrow, Sessions stacked", 70, false},
	} {
		t.Run(layout.name, func(t *testing.T) {
			dashboard := pinDashboard()
			dashboard.SetDecisionCards([]core.DecisionCard{decisionAt("dec_1", "session-3", 1), decisionAt("dec_2", "session-4", 2)})
			if layout.minify {
				dashboard.SetPaneSize(SupportPaneSessions, core.PaneSizeMinimized)
			}
			dashboard.FocusPrompt()
			lines := drawn(dashboard, layout.width, 40)
			if !slices.ContainsFunc(lines, func(line string) bool { return strings.Contains(line, " 2 waiting ") }) {
				t.Fatalf("no chip:\n%s", strings.Join(lines, "\n"))
			}
			// The chip is a control: its click shows Priority.
			area, ok := dashboard.surfaceForm.ControlArea(SurfaceControlPriority{Kind: priorityControlWaiting})
			if !ok {
				t.Fatal("the chip is not registered")
			}
			paneControlsClick(dashboard, uv.Pos(area.Min.X+1, area.Min.Y))
			if !dashboard.ViewingPriority() {
				t.Fatal("clicking the chip shows Priority")
			}
			if dashboard.focus != FocusNotifications {
				t.Fatalf("focus %v: the keyboard follows the view", dashboard.focus)
			}

			// Back to the conversation, then the chord from its composer.
			dashboard.SelectActiveSession("session-1")
			dashboard.FocusPrompt()
			route := dashboard.RouteBoundKey(prefixKey())
			if _, consumed := route.(KeyRouteConsumed); !consumed {
				t.Fatalf("the prefix is %#v", route)
			}
			route = dashboard.RouteBoundKey(tea.KeyPressMsg{Code: 'P', Text: "P", Mod: tea.ModShift})
			command, ok := route.(KeyRouteCommand)
			if !ok || command.ID != CommandIdShowPriority {
				t.Fatalf("the chord routes to %#v", route)
			}
			dashboard.DispatchCommand(command.ID)
			if !dashboard.ViewingPriority() {
				t.Fatal("the chord shows Priority")
			}
			// From Priority there is nothing to jump to.
			if spec(CommandIdShowPriority).available(dashboard) != (AvailabilityHidden{}) {
				t.Fatal("Show Priority is offered on Priority")
			}
		})
	}
}

// The Tab ring has the deck in it only while the deck is on screen.
func TestTheTabRingFollowsTheMainViewport(t *testing.T) {
	dashboard := pinDashboard()
	ring := func() []Focus { return dashboard.focusRing() }
	if slices.Contains(ring(), FocusNotifications) || !slices.Contains(ring(), FocusPrompt) {
		t.Fatalf("conversation ring %v", ring())
	}
	dashboard.FocusPrompt()
	dashboard.ShowPriority()
	if dashboard.focus != FocusNotifications {
		t.Fatalf("the keyboard left on a prompt that is not drawn: %v", dashboard.focus)
	}
	if slices.Contains(ring(), FocusPrompt) || slices.Contains(ring(), FocusTranscript) || !slices.Contains(ring(), FocusNotifications) {
		t.Fatalf("Priority ring %v", ring())
	}
	dashboard.SelectActiveSession("session-2")
	if dashboard.focus == FocusNotifications {
		t.Fatal("the keyboard stayed on a deck that is gone")
	}
}

// `mj ui show --right` and `--below` name panes that no longer exist; they
// show the session in the one viewport instead of failing.
func TestAShowSessionRequestWithAPlacementShowsTheSessionInTheOneViewport(t *testing.T) {
	for _, placement := range []wiretypes.SessionPlacement{
		wiretypes.SessionPlacementMain, wiretypes.SessionPlacementRight, wiretypes.SessionPlacementBelow,
	} {
		dashboard := pinDashboard()
		dashboard.ShowPriority()
		dashboard.ApplyUIRequest(wiretypes.UiRequest{Action: wiretypes.UiActionShowSession{SessionID: "session-4", Placement: placement}})
		if dashboard.ViewingPriority() {
			t.Fatalf("%v left Priority on screen", placement)
		}
		pinRequireSelected(t, dashboard, "session-4")
		if count := dashboard.navigation.layout().PaneCount(); count != 1 {
			t.Fatalf("%v made %d panes", placement, count)
		}
	}
}

// The checked-in golden: the deck with its expanded card and neighbours, the
// filter, the empty Decisions-only hint, a review check-in, and a conversation
// carrying the waiting chip.
func TestGoldenPriorityViewport(t *testing.T) {
	var output strings.Builder
	dashboard := priorityDashboard()
	now := time.Now().UnixMilli()
	dashboard.SetDecisionCards([]core.DecisionCard{
		decisionAt("dec_1", "d1", now-5*60*1000),
		decisionAt("dec_2", "d2", now-4*60*1000),
	})
	dashboard.focus = FocusNotifications
	renderAppendDashboardGolden(&output, "newest first: decisions and notifications interleaved", 120, 44, dashboard)

	dashboard.HandleKey(altKey(']'))
	dashboard.HandleKey(altKey(']'))
	renderAppendDashboardGolden(&output, "the third card selected, the others stay as previews", 120, 44, dashboard)

	dashboard.SetPriorityFilter(PriorityFilterDecisions)
	renderAppendDashboardGolden(&output, "Decisions only", 120, 44, dashboard)

	dashboard.SetDecisionCards(nil)
	renderAppendDashboardGolden(&output, "Decisions only with nothing decided, other cards waiting", 120, 20, dashboard)

	checkin := reviewCheckinCard()
	checkin.CreatedAtMs = now - 3*60*1000
	dashboard.SetPriorityFilter(PriorityFilterAll)
	dashboard.clearPriorityPin()
	dashboard.SetDecisionCards([]core.DecisionCard{checkin})
	renderAppendDashboardGolden(&output, "a review check-in has no Dismiss", 120, 40, dashboard)

	dashboard.ShowSession()
	dashboard.FocusPrompt()
	renderAppendDashboardGolden(&output, "a conversation carries the waiting chip", 120, 24, dashboard)

	empty := dashboardWithSession(runningSession())
	empty.ShowPriority()
	renderAppendDashboardGolden(&output, "nothing waits", 100, 20, empty)

	core.AssertGolden(t, "testdata", "priority-viewport", output.String())
}

// A `[keys]` file written for tiled panes still loads and still binds the
// retired commands. Running one explains itself and changes nothing; none is
// offered in the palette.
func TestRetiredPaneCommandsStayBindableAndChangeNothing(t *testing.T) {
	retired := []CommandId{
		CommandIdPinSession, CommandIdOpenSessionSplitRight, CommandIdOpenSessionSplitBelow, CommandIdClosePane,
		CommandIdFocusPaneLeft, CommandIdFocusPaneDown, CommandIdFocusPaneUp, CommandIdFocusPaneRight,
		CommandIdFocusLastPane, CommandIdZoomPane, CommandIdResizeMode,
		CommandIdSwapPaneLeft, CommandIdSwapPaneDown, CommandIdSwapPaneUp, CommandIdSwapPaneRight,
		CommandIdResizePaneLeft, CommandIdResizePaneDown, CommandIdResizePaneUp, CommandIdResizePaneRight,
	}
	// Every action a configuration can bind still names a command, so no
	// file written for tiled panes fails to resolve.
	for _, action := range core.KeyActionAll {
		_ = commandForAction(action)
	}
	dashboard := pinDashboard()
	before := dashboard.ExportConversationLayout()
	for _, id := range retired {
		if spec(id).available(dashboard) != (AvailabilityHidden{}) {
			t.Fatalf("%v is offered", id)
		}
		dashboard.ClearNotice()
		requireDashboardAction(t, dashboard.DispatchCommand(id), DashboardActionNone{})
		if notice, _ := dashboard.Notice(); !strings.Contains(notice, "retired") {
			t.Fatalf("%v says %q", id, notice)
		}
	}
	if after := dashboard.ExportConversationLayout(); !reflect.DeepEqual(after, before) {
		t.Fatalf("layout changed: %#v", after)
	}
	for _, query := range []string{"split", "swap pane", "zoom", "pin session"} {
		for _, entry := range paletteEntries(dashboard, query) {
			if slices.Contains(retired, entry.id) {
				t.Fatalf("the palette lists %v for %q", entry.id, query)
			}
		}
	}
}

// The deck is as clickable as it is keyboard-driven: a preview row selects its
// card, and the two filter chips set the filter.
func TestPriorityPreviewsAndFilterChipsAreClickable(t *testing.T) {
	dashboard := priorityDashboard()
	dashboard.SetDecisionCards([]core.DecisionCard{decisionAt("dec_1", "d1", 40)})
	dashboard.focus = FocusSessions
	drawn(dashboard, 140, 40)
	if head := entryIDs(dashboard)[0]; head != "dec_1" {
		t.Fatalf("head %q", head)
	}
	// dec_1, q1, q2, i1: click the preview of q2.
	preview, ok := dashboard.surfaceForm.ControlArea(SurfaceControlPriority{Kind: priorityControlCard, SessionID: "q2"})
	if !ok {
		t.Fatal("the third card has no preview row")
	}
	paneControlsClick(dashboard, uv.Pos(preview.Min.X+2, preview.Min.Y))
	if head := entryIDs(dashboard)[0]; head != "q2" || dashboard.focus != FocusNotifications {
		t.Fatalf("head %q focus %v", head, dashboard.focus)
	}
	drawn(dashboard, 140, 40)
	chip, ok := dashboard.surfaceForm.ControlArea(SurfaceControlPriority{Kind: priorityControlFilter, Index: int(PriorityFilterDecisions)})
	if !ok {
		t.Fatal("no Decisions only chip")
	}
	paneControlsClick(dashboard, uv.Pos(chip.Min.X+2, chip.Min.Y))
	if dashboard.PriorityFilter() != PriorityFilterDecisions || len(entryIDs(dashboard)) != 1 {
		t.Fatalf("filter %v shows %q", dashboard.PriorityFilter(), entryIDs(dashboard))
	}
}

// Muting hides a session's ordinary cards, never its review check-in: that
// gate can only be answered here.
func TestMutingASessionKeepsItsReviewCheckinOnPriority(t *testing.T) {
	dashboard := priorityDashboard()
	dashboard.SetDecisionCards([]core.DecisionCard{decisionAt("dec_plain", "d1", 70), reviewCheckinCard()})
	for _, id := range []string{"d1", "q1"} {
		dashboard.state.Mut().Sessions.GetMut(id).NotificationsIgnored = true
	}
	// d1 is muted and holds both an ordinary decision and the check-in; q1 is
	// muted and holds a prose question.
	if got, want := entryIDs(dashboard), []string{"dec_review", "q2", "i1"}; !slices.Equal(got, want) {
		t.Fatalf("All %q, want %q", got, want)
	}
	if dashboard.PriorityWaiting() != 3 {
		t.Fatalf("waiting %d", dashboard.PriorityWaiting())
	}
	dashboard.SetPriorityFilter(PriorityFilterDecisions)
	if got, want := entryIDs(dashboard), []string{"dec_review"}; !slices.Equal(got, want) {
		t.Fatalf("Decisions only %q, want %q", got, want)
	}
}

// A session that failed or cannot be reached needs a person even though the
// daemon publishes no card for it: it joins the deck beside the published
// cards, as a `×` row with its reason, and Decisions only leaves it out.
func TestFailedAndUnreachableSessionsJoinPriorityBesidePublishedCards(t *testing.T) {
	dashboard := publishedDashboard()
	for _, fixture := range []struct {
		id        string
		attention core.SessionAttention
		reason    string
	}{
		{"broken", core.SessionAttentionFailed, "target exploded during launch"},
		{"gone", core.SessionAttentionUnreachable, ""},
		{"muted", core.SessionAttentionFailed, "muted failure"},
	} {
		session := runningSession()
		session.ID = fixture.id
		session.Title = "Session " + fixture.id
		session.ACPSessionTitle = nil
		session.UpdatedAt = "2099-01-01T00:00:00Z"
		if fixture.reason != "" {
			reason := fixture.reason
			session.LastError = &reason
		}
		session.NotificationsIgnored = fixture.id == "muted"
		dashboard.state.Mut().Sessions.Insert(fixture.id, session)
		serveAttention(dashboard, []string{fixture.id}, fixture.attention)
	}
	waiting := dashboard.PriorityWaiting()
	ids := entryIDs(dashboard)
	if !slices.Contains(ids, "broken") || !slices.Contains(ids, "gone") || slices.Contains(ids, "muted") {
		t.Fatalf("deck %q", ids)
	}
	if waiting != 4 {
		t.Fatalf("waiting %d, want the two published cards and the two failures", waiting)
	}
	dashboard.notifications.priority.selected = &priorityPin{sessionID: "broken"}
	dashboard.focus = FocusNotifications
	text := strings.Join(drawn(dashboard, 140, 44), "\n")
	for _, want := range []string{"× Session broken", "target exploded during launch", "× Session gone", "Go to Session", "Skip", "Ignore Session"} {
		if !strings.Contains(text, want) {
			t.Fatalf("%q missing:\n%s", want, text)
		}
	}
	if strings.Contains(text, "Quick reply") {
		t.Fatal("a failed session has nothing to reply to")
	}
	// The unreachable one, expanded, says why.
	dashboard.notifications.priority.selected = &priorityPin{sessionID: "gone"}
	if text := strings.Join(drawn(dashboard, 140, 44), "\n"); !strings.Contains(text, "cannot be reached") {
		t.Fatalf("no reason for the unreachable session:\n%s", text)
	}
	dashboard.SetPriorityFilter(PriorityFilterDecisions)
	if len(entryIDs(dashboard)) != 0 {
		t.Fatalf("Decisions only shows %q", entryIDs(dashboard))
	}
	if dashboard.PriorityWaiting() != waiting {
		t.Fatal("the count follows the filter")
	}
}

// A preview's click is bound to the card it was drawn for. If the deck
// changes between the press and the release, the release selects that card,
// not whichever one now sits at its old position, and a card that resolved
// meanwhile selects nothing.
func TestAPreviewClickFollowsItsCardWhenTheDeckChangesUnderIt(t *testing.T) {
	dashboard := priorityDashboard()
	dashboard.SetDecisionCards([]core.DecisionCard{decisionAt("dec_1", "d1", 40)})
	dashboard.focus = FocusSessions
	drawn(dashboard, 140, 40)
	// dec_1, q1, q2, i1: press on the preview of q2.
	preview, ok := dashboard.surfaceForm.ControlArea(SurfaceControlPriority{Kind: priorityControlCard, SessionID: "q2"})
	if !ok {
		t.Fatal("q2 has no preview row")
	}
	at := uv.Pos(preview.Min.X+2, preview.Min.Y)
	dashboard.HandleMouse(mouseAt(tea.MouseClickMsg{Button: tea.MouseLeft}, at))
	// A newer card arrives above q2 before the release.
	dashboard.SetDecisionCards([]core.DecisionCard{decisionAt("dec_new", "d2", 90), decisionAt("dec_1", "d1", 40)})
	dashboard.HandleMouse(mouseAt(tea.MouseReleaseMsg{Button: tea.MouseLeft}, at))
	if head := entryIDs(dashboard)[0]; head != "q2" {
		t.Fatalf("the click selected %q, not the card it pressed", head)
	}

	// A card that resolves between press and release selects nothing.
	dashboard.clearPriorityPin()
	drawn(dashboard, 140, 40)
	preview, ok = dashboard.surfaceForm.ControlArea(SurfaceControlPriority{Kind: priorityControlCard, SessionID: "i1"})
	if !ok {
		t.Fatal("i1 has no preview row")
	}
	at = uv.Pos(preview.Min.X+2, preview.Min.Y)
	dashboard.HandleMouse(mouseAt(tea.MouseClickMsg{Button: tea.MouseLeft}, at))
	dashboard.notificationDismissals.Mut().Insert("i1", core.NotificationDismissalReadThrough{Value: 99})
	dashboard.state.Mut().Sessions.GetMut("i1").NotificationsIgnored = true
	dashboard.HandleMouse(mouseAt(tea.MouseReleaseMsg{Button: tea.MouseLeft}, at))
	if head := entryIDs(dashboard)[0]; head != "dec_new" {
		t.Fatalf("a resolved card's click selected %q", head)
	}
}

// Skipping a notification, then a decision under Decisions only, keeps the
// notification deferred when All returns.
func TestASkippedNotificationSurvivesSkippingADecisionUnderTheFilter(t *testing.T) {
	dashboard := priorityDashboard()
	dashboard.SetDecisionCards([]core.DecisionCard{decisionAt("dec_1", "d1", 5), decisionAt("dec_2", "d2", 4)})
	dashboard.focus = FocusNotifications
	// The decisions (5 and 4 ms) are older than q1, q2 and i1 (30, 20, 10).
	if got := entryIDs(dashboard)[0]; got != "q1" {
		t.Fatalf("head %q", got)
	}
	dashboard.HandleKey(altKey('s')) // skip q1
	dashboard.SetPriorityFilter(PriorityFilterDecisions)
	dashboard.HandleKey(altKey('s')) // skip dec_1
	dashboard.SetPriorityFilter(PriorityFilterAll)
	want := []string{"q2", "i1", "dec_2", "q1", "dec_1"}
	if got := entryIDs(dashboard); !slices.Equal(got, want) {
		t.Fatalf("deck %q, want %q: q1 is still deferred", got, want)
	}
}

// The Priority chord is advertised only while it reaches Priority: a binding
// the person wrote on the same key wins in the router, so the label goes.
func TestThePriorityShortcutIsNotAdvertisedOverAUserBinding(t *testing.T) {
	dashboard := pinDashboard()
	label, ok := dashboard.FirstKeyLabel(CommandIdShowPriority)
	if !ok || !strings.HasSuffix(label, "shift+p") {
		t.Fatalf("default label %q, %v", label, ok)
	}
	configured := *dashboard.config.Get()
	configured.Keys.Help = core.BindingConfigFrom("prefix+shift+p")
	dashboard.SetConfig(configured)
	if label, ok := dashboard.FirstKeyLabel(CommandIdShowPriority); ok || label != "" {
		t.Fatalf("a bound chord is still advertised: %q", label)
	}
	if labels := dashboard.keyLabels(CommandIdShowPriority); len(labels) != 0 {
		t.Fatalf("key labels %q", labels)
	}
	// The router agrees: the person's binding runs.
	dashboard.RouteBoundKey(prefixKey())
	route := dashboard.RouteBoundKey(tea.KeyPressMsg{Code: 'P', Text: "P", Mod: tea.ModShift})
	if command, ok := route.(KeyRouteCommand); !ok || command.ID == CommandIdShowPriority {
		t.Fatalf("the built-in chord won over the user's: %#v", route)
	}
}

// Card navigation and the filter keep working while the selected card holds
// an interactive inline form: those keys are the deck's, not the form's.
func TestPriorityNavigationKeysPassAroundAnInlineForm(t *testing.T) {
	dashboard := priorityDashboard()
	request := booleanQuestion("q1", false)
	mutableSessionDetail(dashboard, "q1").pendingElicitations = []core.ElicitationRequest{request}
	serveFormCard(dashboard, "q1", nil, &request)
	dashboard.focus = FocusNotifications
	active, _ := formChat("q1", request)
	chats := map[string]*chat.ActiveChat{"q1": active}
	newRatatuiTestTerminal(120, 44).drawCombined(dashboard, chats)
	if dashboard.notifications.formArea == nil {
		t.Fatal("the form is not interactive")
	}
	for _, key := range []tea.KeyPressMsg{altKey('['), altKey(']'), altKey('a')} {
		if _, routed := dashboard.HandleNotificationFormEvent(chats, key); routed {
			t.Fatalf("the form took %v", key)
		}
	}
	// A plain key still belongs to the form.
	if _, routed := dashboard.HandleNotificationFormEvent(chats, key(tea.KeyEnter)); !routed {
		t.Fatal("the form no longer takes its own keys")
	}
}

// A failure has nothing to reply to. Neither Enter nor Ctrl+Enter submits a
// draft left on its session by an earlier card, a paste does not fill the
// reply behind it, and Enter opens the session instead.
func TestAFailureCardNeverSubmitsOrFillsAReply(t *testing.T) {
	dashboard := priorityDashboard()
	session := runningSession()
	session.ID = "broken"
	session.Title = "Session broken"
	session.ACPSessionTitle = nil
	session.UpdatedAt = "2099-01-01T00:00:00Z"
	dashboard.state.Mut().Sessions.Insert("broken", session)
	serveAttention(dashboard, []string{"broken"}, core.SessionAttentionFailed)
	dashboard.quickReplyMut("broken").editor.SetDraft("stale draft from an earlier question")
	dashboard.ShowPriority()
	dashboard.focus = FocusNotifications
	if head := entryIDs(dashboard)[0]; head != "broken" {
		t.Fatalf("head %q", head)
	}
	stale := func() string { return dashboard.quickReplyMut("broken").editor.SingleLinePromptText() }
	before := stale()
	dashboard.HandlePaste("pasted into nothing")
	if stale() != before {
		t.Fatalf("a paste reached the hidden reply: %q", stale())
	}
	for _, press := range []tea.KeyPressMsg{{Code: tea.KeyEnter, Mod: tea.ModCtrl}, {Code: tea.KeyEnter, Mod: tea.ModAlt}} {
		if action := dashboard.HandleKey(press); action != (DashboardActionNone{}) {
			t.Fatalf("%v produced %#v", press, action)
		}
	}
	if spec(CommandIdNotificationSend).available(dashboard) != (AvailabilityHidden{}) ||
		spec(CommandIdNotificationRestore).available(dashboard) != (AvailabilityHidden{}) {
		t.Fatal("Send or Restore is offered on a failure")
	}
	// The same through a click on a drawn control.
	if gesture := dashboard.gestureForNotification(&dashboard.notificationEntries()[0], CommandIdNotificationSend); gesture.text != "" {
		t.Fatalf("the gesture carries %q", gesture.text)
	}
	// Unsent text kept for the session is not offered on the failure either.
	dashboard.quickReplyMut("broken").keepUnsent("older reply", nil)
	rendered := strings.Join(drawn(dashboard, 140, 44), "\n")
	for _, banned := range []string{"Saved draft", "Not sent", "Alt+Enter restores"} {
		if strings.Contains(rendered, banned) {
			t.Fatalf("the failure card offers %q:\n%s", banned, rendered)
		}
	}
	if !strings.Contains(rendered, "Go to Session") {
		t.Fatal("the failure card lost its buttons")
	}
	if action := dashboard.HandleKey(key(tea.KeyEnter)); action == nil {
		t.Fatal("Enter does nothing")
	} else if _, sent := action.(DashboardActionNotificationReply); sent {
		t.Fatal("Enter sent the stale draft")
	}
}

// With no room for a preview row the title steps through the deck, so a
// pointer can still reach every card.
func TestAShortPriorityViewportStepsThroughTheDeckFromItsTitle(t *testing.T) {
	dashboard := priorityDashboard()
	dashboard.focus = FocusSessions
	terminal := newRatatuiTestTerminal(100, 12)
	lines := terminal.drawPriority(dashboard, map[string]*chat.ActiveChat{})
	if len(lines) == 0 || !strings.Contains(lines[0], "‹ 1/3 ›") {
		t.Fatalf("no step buttons in the title:\n%s", strings.Join(lines, "\n"))
	}
	click := func(delta int) {
		t.Helper()
		area, ok := dashboard.surfaceForm.ControlArea(SurfaceControlPriority{Kind: priorityControlStep, Index: delta})
		if !ok {
			t.Fatalf("no step control for %d", delta)
		}
		paneControlsClick(dashboard, uv.Pos(area.Min.X, area.Min.Y))
		terminal.drawPriority(dashboard, map[string]*chat.ActiveChat{})
	}
	head := func() string { return entryIDs(dashboard)[0] }
	if head() != "q1" {
		t.Fatalf("head %q", head())
	}
	click(1)
	if head() != "q2" {
		t.Fatalf("› selected %q", head())
	}
	click(1)
	if head() != "i1" {
		t.Fatalf("› selected %q", head())
	}
	click(-1)
	if head() != "q2" {
		t.Fatalf("‹ selected %q", head())
	}
	// A tall viewport shows previews and no buttons.
	lines = newRatatuiTestTerminal(100, 44).drawPriority(dashboard, map[string]*chat.ActiveChat{})
	if strings.Contains(lines[0], "‹") {
		t.Fatalf("step buttons beside previews: %s", lines[0])
	}
}

// Leaving the deck remembers the card that was expanded by default: a newer
// card that arrives while the person is in the conversation does not take its
// place.
func TestPriorityReturnsToTheCardThatWasExpandedByDefault(t *testing.T) {
	dashboard := priorityDashboard()
	dashboard.SetDecisionCards([]core.DecisionCard{decisionAt("dec_a", "d1", 40)})
	dashboard.focus = FocusNotifications
	if dashboard.notifications.priority.selected != nil || entryIDs(dashboard)[0] != "dec_a" {
		t.Fatal("the fixture starts on the default head")
	}
	dashboard.HandleKey(altKey('g'))
	if dashboard.ViewingPriority() {
		t.Fatal("Go to Session stayed on Priority")
	}
	dashboard.SetDecisionCards([]core.DecisionCard{decisionAt("dec_a", "d1", 40), decisionAt("dec_b", "d2", 90)})
	dashboard.ShowPriority()
	if head := entryIDs(dashboard)[0]; head != "dec_a" {
		t.Fatalf("returned to %q, not the card that was left", head)
	}
}

// The wheel scrolls the expanded card where the pointer is over it, and steps
// through the deck anywhere else, so cards hidden below the previews are
// reachable.
func TestThePriorityWheelScrollsTheCardOrStepsTheDeck(t *testing.T) {
	dashboard := dashboardWithSession(runningSession())
	dashboard.state.Mut().Sessions.Clear()
	for index := range 12 {
		session := runningSession()
		session.ID = fmt.Sprintf("n%02d", index)
		session.Title = fmt.Sprintf("Waiter %02d", index)
		session.ACPSessionTitle = nil
		session.UpdatedAt = ""
		dashboard.state.Mut().Sessions.Insert(session.ID, session)
		serveAttention(dashboard, []string{session.ID}, core.SessionAttentionNeedsInput)
		recency := uint64(1000 - index)
		var lines []string
		for line := range 60 {
			lines = append(lines, fmt.Sprintf("body line %d", line))
		}
		message := strings.Join(lines, "\n")
		details := dashboard.sessionDetails.Mut()
		if *details == nil {
			*details = map[string]*SessionDetail{}
		}
		(*details)[session.ID] = &SessionDetail{lastActivityAtMs: &recency, lastAgentMessage: &message}
	}
	dashboard.ShowPriority()
	dashboard.focus = FocusNotifications
	drawn(dashboard, 140, 44)
	expanded := *dashboard.notifications.priorityExpandedArea
	if head := entryIDs(dashboard)[0]; head != "n00" {
		t.Fatalf("head %q", head)
	}
	wheel := func(at uv.Position) {
		dashboard.HandleMouse(mouseAt(tea.MouseWheelMsg{Button: tea.MouseWheelDown}, at))
		drawn(dashboard, 140, 44)
	}
	// Over the card: its body scrolls, the selection stays.
	wheel(uv.Pos(expanded.Min.X+4, expanded.Min.Y+2))
	if dashboard.notifications.scroll == 0 || entryIDs(dashboard)[0] != "n00" {
		t.Fatalf("scroll %d head %q", dashboard.notifications.scroll, entryIDs(dashboard)[0])
	}
	// Over a preview row: the deck steps.
	expanded = *dashboard.notifications.priorityExpandedArea
	wheel(uv.Pos(expanded.Min.X+4, expanded.Max.Y))
	if head := entryIDs(dashboard)[0]; head != "n01" {
		t.Fatalf("head %q after the wheel over a preview", head)
	}
	if dashboard.notifications.scroll != 0 {
		t.Fatal("the new card opens at its beginning")
	}
	// Enough steps reach cards that were hidden behind the ▼ count.
	for range 10 {
		expanded = *dashboard.notifications.priorityExpandedArea
		wheel(uv.Pos(expanded.Min.X+4, expanded.Max.Y))
	}
	if head := entryIDs(dashboard)[0]; head != "n11" {
		t.Fatalf("the last card is not reachable: head %q", head)
	}
}

// A selection change is not a rendered one: input queued behind Alt+] waits
// for the frame that draws the newly selected card's form, whose answer the
// key would otherwise reach unseen.
func TestInputQueuedBehindACardChangeWaitsForTheFrameThatDrawsIt(t *testing.T) {
	dashboard := priorityDashboard()
	var cards core.SnapshotMap[string, wiretypes.NotificationCard]
	chats := map[string]*chat.ActiveChat{}
	for _, id := range []string{"q1", "q2"} {
		request := booleanQuestion(id, false)
		mutableSessionDetail(dashboard, id).pendingElicitations = []core.ElicitationRequest{request}
		form := wiretypes.CardFormElicitation(&request, 0)
		cards.Insert(id, wiretypes.NotificationCard{SinceMs: 1, Badge: core.NotificationKindNeedsInput, Form: &form})
		chats[id], _ = formChat(id, request)
	}
	dashboard.SetNotificationCards(&cards)
	dashboard.focus = FocusNotifications
	terminal := newRatatuiTestTerminal(120, 44)
	terminal.drawCombined(dashboard, chats)
	if dashboard.NotificationInputNeedsFrame() {
		t.Fatal("the drawn card's form is ready for input")
	}
	first := entryIDs(dashboard)[0]
	dashboard.HandleKey(altKey(']'))
	if entryIDs(dashboard)[0] == first {
		t.Fatal("Alt+] did not change the card")
	}
	if !dashboard.NotificationInputNeedsFrame() {
		t.Fatal("the next key would reach a form that was never drawn")
	}
	terminal.drawCombined(dashboard, chats)
	if dashboard.NotificationInputNeedsFrame() {
		t.Fatal("the frame did not settle the new card")
	}
	// The filter and the way back change the card the same way.
	dashboard.HandleKey(altKey('['))
	dashboard.SetPriorityFilter(PriorityFilterAll)
	if !dashboard.NotificationInputNeedsFrame() {
		t.Fatal("stepping back needs a frame too")
	}
}

// Alerts for the session whose conversation is hidden behind Priority are not
// suppressed, at arrival or when a delayed one is released; with the session
// shown they are.
func TestAlertsForAConversationBehindPriorityStillRing(t *testing.T) {
	cardFor := func(dashboard *DashboardState) {
		var cards core.SnapshotMap[string, wiretypes.NotificationCard]
		cards.Insert("asks", wiretypes.NotificationCard{
			Badge: core.NotificationKindNeedsInput,
			Form:  &wiretypes.CardForm{Source: wiretypes.CardFormSourceElicitation, RaisedAtMs: 1, RequestID: "elicitation-1", Message: "Question?"},
		})
		dashboard.notificationCards = &cards
	}
	event := func(sequence uint64) wiretypes.AlertEvent {
		identity, err := json.Marshal([]any{"form", "asks", "elicitation-1", 1})
		if err != nil {
			t.Fatal(err)
		}
		return wiretypes.AlertEvent{Sequence: sequence, Identity: string(identity), Destination: "asks", SessionTitle: "Title", Text: "Question?", Kind: core.NotificationKindNeedsInput}
	}
	for _, delayed := range []bool{false, true} {
		dashboard := notifyDashboard()
		cardFor(dashboard)
		if delayed {
			dashboard.config.Mut().Notify.DelaySeconds = 1
		} else {
			dashboard.config.Mut().Notify.DelaySeconds = 0
		}
		asks := "asks"
		dashboard.SetAlertEvents(1, nil)
		dashboard.SetCurrentSession(&asks)
		dashboard.ShowPriority()
		dashboard.SetAlertEvents(2, []wiretypes.AlertEvent{event(2)})
		at := time.Now().Add(2 * time.Second)
		if got := len(dashboard.notificationEventsAt(at)); got != 1 {
			t.Fatalf("delayed=%v: %d alerts rang for a hidden conversation", delayed, got)
		}
		// Shown, the same alert is suppressed, at arrival and at release.
		dashboard.SetAlertEvents(3, []wiretypes.AlertEvent{event(3)})
		dashboard.ShowSession()
		if got := len(dashboard.notificationEventsAt(at)); got != 0 {
			t.Fatalf("delayed=%v: an alert rang for the conversation on screen", delayed)
		}
	}
}

// What leaves with the person is the card actually expanded, not a stale pin.
func TestPriorityRemembersTheFallbackCardItLeft(t *testing.T) {
	dashboard := priorityDashboard()
	dashboard.SetDecisionCards([]core.DecisionCard{decisionAt("dec_a", "d1", 40), decisionAt("dec_b", "d2", 35)})
	dashboard.focus = FocusNotifications
	dashboard.selectPriorityCard(0)
	// A is pinned; Decisions only keeps it, so unpin by resolving A: B takes
	// A's place by fallback index.
	dashboard.SetDecisionCards([]core.DecisionCard{decisionAt("dec_b", "d2", 35)})
	if head := entryIDs(dashboard)[0]; head != "dec_b" {
		t.Fatalf("head %q", head)
	}
	dashboard.ShowSession()
	dashboard.SetDecisionCards([]core.DecisionCard{decisionAt("dec_b", "d2", 35), decisionAt("dec_c", "d1", 90)})
	dashboard.ShowPriority()
	if head := entryIDs(dashboard)[0]; head != "dec_b" {
		t.Fatalf("returned to %q, not the card that was expanded", head)
	}
}

// A card with no stamp of its own is ordered by the session's update time to
// the millisecond, as the web viewer reads it.
func TestFallbackTimestampsKeepTheirMilliseconds(t *testing.T) {
	dashboard := priorityDashboard()
	session := runningSession()
	session.ID = "broken"
	session.Title = "Session broken"
	session.ACPSessionTitle = nil
	session.UpdatedAt = "2026-12-09T12:00:00.900Z"
	dashboard.state.Mut().Sessions.Insert("broken", session)
	serveAttention(dashboard, []string{"broken"}, core.SessionAttentionFailed)
	created, err := time.Parse(time.RFC3339Nano, "2026-12-09T12:00:00.500Z")
	if err != nil {
		t.Fatal(err)
	}
	dashboard.SetDecisionCards([]core.DecisionCard{decisionAt("dec_half", "d1", created.UnixMilli())})
	// Only these two are at a comparable time; the legacy fixtures are far older.
	if got := entryIDs(dashboard); len(got) < 2 || got[0] != "broken" || got[1] != "dec_half" {
		t.Fatalf("deck %q: the failure at .900 must sort before the decision at .500", got)
	}
}

// A native agent selected before Priority was chosen stays attached behind
// it, but no key on the Priority row acts on it: `s` does not stop it and
// Enter hands the keyboard to the deck instead of reopening it.
func TestKeysOnThePriorityRowNeverActOnTheHiddenNativeAgent(t *testing.T) {
	parent := runningSession()
	dashboard := dashboardWithSession(parent)
	agent := core.NativeAgent{
		OwnerSessionID: parent.ID,
		SessionID:      "native-child",
		Name:           "Inspect parser",
		Task:           "Find parser errors",
		Capabilities:   core.NativeAgentCapabilities{Cancel: true},
		State:          core.NativeAgentStateRunning,
	}
	serveAttention(dashboard, []string{agent.ViewID()}, core.SessionAttentionWorking)
	dashboard.SetNativeAgents([]core.NativeAgentView{nativeAgentView(agent)})
	dashboard.OpenSubagentWorkspace(parent.ID)
	if !selectedSessionIs(dashboard, agent.ViewID()) {
		t.Fatal("the native child is selected")
	}
	// Choosing the Priority row hides the agent without forgetting it.
	dashboard.FocusSessions()
	dashboard.ShowPriority()
	if attached, ok := dashboard.AttachedSessionID(); !ok || attached != agent.ViewID() {
		t.Fatalf("the agent is no longer attached: %q", attached)
	}
	if _, ok := dashboard.CurrentSessionID(); ok {
		t.Fatal("a hidden session is the current one")
	}
	requireDashboardAction(t, dashboard.HandleKey(key('s')), DashboardActionNone{})
	if action := dashboard.HandleKey(key(tea.KeyEnter)); action != (DashboardActionNone{}) {
		t.Fatalf("Enter on the Priority row did %#v", action)
	}
	if dashboard.focus != FocusNotifications || !dashboard.ViewingPriority() {
		t.Fatalf("Enter did not hand the keyboard to the deck: focus %v", dashboard.focus)
	}
	// Shown again, the same key stops it.
	dashboard.ShowSession()
	dashboard.FocusSessions()
	if _, ok := dashboard.HandleKey(key('s')).(DashboardActionStopNativeAgent); !ok {
		t.Fatal("s no longer stops the agent once it is shown")
	}
}

// A failed ordinary reply stays recoverable in its card whichever filter is
// on, so the host does not also restore it into the composer. A failure card
// has no reply to keep.
func TestAReplyStaysRecoverableInItsCardUnderDecisionsOnly(t *testing.T) {
	dashboard := priorityDashboard()
	dashboard.SetDecisionCards([]core.DecisionCard{decisionAt("dec_1", "d1", 50)})
	if !dashboard.HasNotificationForSession("q1") {
		t.Fatal("q1's card can keep a reply")
	}
	dashboard.SetPriorityFilter(PriorityFilterDecisions)
	if !dashboard.HasNotificationForSession("q1") {
		t.Fatal("Decisions only hides the card, not its recoverable reply")
	}
	if dashboard.HasNotificationForSession("d1") {
		t.Fatal("a Decision Card is not an ordinary reply target")
	}
	session := runningSession()
	session.ID = "broken"
	session.UpdatedAt = "2099-01-01T00:00:00Z"
	dashboard.state.Mut().Sessions.Insert("broken", session)
	serveAttention(dashboard, []string{"broken"}, core.SessionAttentionFailed)
	dashboard.SetPriorityFilter(PriorityFilterAll)
	if dashboard.HasNotificationForSession("broken") {
		t.Fatal("a failure card has no reply to keep")
	}
}

// The counts are made from the same candidates as the deck, so they equal its
// length for every filter across every kind of card and every way one is
// hidden.
func TestPriorityCountsEqualTheDeckAcrossEveryKindOfCard(t *testing.T) {
	dashboard := publishedDashboard()
	for _, fixture := range []struct {
		id        string
		attention core.SessionAttention
		muted     bool
	}{
		{"d1", core.SessionAttentionIdle, false},
		{"d2", core.SessionAttentionIdle, true},
		{"broken", core.SessionAttentionFailed, false},
		{"gone", core.SessionAttentionUnreachable, false},
		{"mutedfail", core.SessionAttentionFailed, true},
		{"pending", core.SessionAttentionFailed, false},
	} {
		session := runningSession()
		session.ID = fixture.id
		session.Title = "Session " + fixture.id
		session.ACPSessionTitle = nil
		session.UpdatedAt = "2099-01-01T00:00:00Z"
		session.NotificationsIgnored = fixture.muted
		dashboard.state.Mut().Sessions.Insert(fixture.id, session)
		serveAttention(dashboard, []string{fixture.id}, fixture.attention)
	}
	dashboard.submitNotificationTarget("pending", core.NotificationDismissalReadThrough{Value: 1})
	checkin := reviewCheckinCard()
	checkin.SessionID = "d2"
	// d2 is muted: its plain decision hides, its check-in stays.
	dashboard.SetDecisionCards([]core.DecisionCard{decisionAt("dec_plain", "d1", 70), decisionAt("dec_muted", "d2", 60), checkin, decisionAt("dec_orphan", "nowhere", 50)})
	all, decisions := dashboard.priorityCounts()
	if want := len(dashboard.priorityEntries(PriorityFilterAll)); all != want {
		t.Fatalf("all %d, the deck has %d: %q", all, want, entryIDs(dashboard))
	}
	if want := len(dashboard.priorityEntries(PriorityFilterDecisions)); decisions != want {
		t.Fatalf("decisions %d, the deck has %d", decisions, want)
	}
	// Two decisions (d1's and the muted session's check-in), the two published
	// cards, and the failure and the unreachable session; nothing for the
	// muted failure, the pending dismissal or the card with no session.
	if all != 6 || decisions != 2 {
		t.Fatalf("counts %d and %d: %q", all, decisions, entryIDs(dashboard))
	}
	if dashboard.PriorityWaiting() != all {
		t.Fatal("PriorityWaiting disagrees with the counts")
	}
}

// A menu that named a session opens that session even while Priority is
// shown, instead of handing the keyboard to the deck.
func TestARowMenuOpenReachesItsSessionWhilePriorityIsShown(t *testing.T) {
	dashboard := pinDashboard()
	dashboard.ShowPriority()
	dashboard.FocusSessions()
	// The Sessions row itself still hands the keyboard to the deck.
	requireDashboardAction(t, dashboard.DispatchCommand(CommandIdOpenSession), DashboardActionNone{})
	if !dashboard.ViewingPriority() || dashboard.focus != FocusNotifications {
		t.Fatal("Open on the Priority row does not focus the deck")
	}
	dashboard.FocusSessions()
	dashboard.runSessionCommand("session-3", CommandIdOpenSession)
	if dashboard.ViewingPriority() {
		t.Fatal("Open from a row menu left Priority on screen")
	}
	pinRequireSelected(t, dashboard, "session-3")
}
