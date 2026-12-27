// Tests of the Priority centerpiece (#1891): the pinned Sessions row, the
// chronological stream of fully drawn cards and its Activity and Notifications
// tabs, the review check-in card, what survives a trip to a session, and the
// `N waiting` chip.

package tui

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"

	"github.com/BrokkAi/mjolnir/go/internal/async"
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
	dashboard.nowFunc = nil
	for _, id := range []string{"d1", "d2"} {
		session := runningSession()
		session.ID = id
		session.Title = "Decider " + id
		session.ACPSessionTitle = nil
		session.UpdatedAt = ""
		dashboard.state.Mut().Sessions.Insert(id, session)
		serveAttention(dashboard, []string{id}, core.SessionAttentionIdle)
	}
	projectTestPriority(dashboard)
	return dashboard
}

// decisionCardOnlyDashboard keeps ordinary updates in Activity while exercising
// tests that specifically need a deck containing only Decision Cards.
func decisionCardOnlyDashboard() *DashboardState {
	d := priorityDashboard()
	serveAttention(d, []string{"q1", "q2"}, core.SessionAttentionImportant)
	projectTestPriority(d)
	return d
}

func decisionAt(id, sessionID string, createdAtMs int64) core.DecisionCard {
	card := decisionFixtureCard(id, sessionID)
	card.CreatedAtMs = createdAtMs
	return card
}

func activePriorityID(dashboard *DashboardState) string {
	entry := dashboard.activeNotification()
	if entry == nil {
		return ""
	}
	if id := entry.decisionID(); id != "" {
		return id
	}
	return entry.item.SessionID
}

// priorityKeyOfSession is the key of the first card of sessionID on tab, in
// the order the tab draws them.
func priorityKeyOfSession(d *DashboardState, tab PriorityTab, sessionID string) priorityCardKey {
	for _, entry := range d.priorityEntries(tab) {
		if entry.item.SessionID == sessionID {
			return entry.key()
		}
	}
	return ""
}

// activeCardIsSession is whether the tab's active card is the first card of
// sessionID on that tab.
func activeCardIsSession(d *DashboardState, tab PriorityTab, sessionID string) bool {
	state := d.notifications.priority.current()
	return state.active != nil && *state.active == priorityKeyOfSession(d, tab, sessionID)
}

// notificationControlOf is the control of command on the first card of
// sessionID on the tab on screen.
func notificationControlOf(d *DashboardState, command CommandId, sessionID string) SurfaceControlNotification {
	return SurfaceControlNotification{Command: command, ItemID: string(priorityKeyOfSession(d, d.PriorityTab(), sessionID))}
}

// setActivityAtForTest sets when sessionID last had activity, which the test
// projection reads as the creation time of the session's update or failure.
func setActivityAtForTest(d *DashboardState, sessionID string, ms uint64) {
	detail := sessionDetailForTest(d, sessionID)
	detail.lastActivityAtMs = &ms
}

func sessionDetailForTest(d *DashboardState, sessionID string) *SessionDetail {
	details := d.sessionDetails.Mut()
	if *details == nil {
		*details = map[string]*SessionDetail{}
	}
	detail := (*details)[sessionID]
	if detail == nil {
		detail = &SessionDetail{}
		(*details)[sessionID] = detail
	}
	return detail
}

// setUpdateBodyForTest gives sessionID's update (the one at completed
// ordinal 1 that the test projection synthesizes) the text the transcript read
// would supply: the daemon's projection names a message but does not carry it.
func setUpdateBodyForTest(d *DashboardState, sessionID, text string) {
	sessionDetailForTest(d, sessionID).lastAgentMessage = &text
	cacheNotificationMessage(d, sessionID, 1, text)
}

// workCompleteForTest marks sessionID idle with finished work, which the
// daemon offers as a follow-up that takes a Quick reply, on both tabs.
func workCompleteForTest(d *DashboardState, sessionID, episode string, idleSinceMs int64) {
	verdict := d.verdict(sessionID)
	verdict.OwnIdle, verdict.SubtreeIdle = true, true
	verdict.WorkComplete = &core.WorkCompleteNotice{CanIgnore: true, EpisodeID: episode, IdleSinceMs: idleSinceMs, CompletedAtMs: idleSinceMs}
	d.setSessionVerdict(sessionID, verdict)
	projectTestPriority(d)
}

// acknowledgeDrawnActivityForTest reports everything the Activity tab has
// drawn as read, the way the daemon's read-through does after a frame.
func acknowledgeDrawnActivityForTest(d *DashboardState) {
	if through := d.TakeDrawnActivity(); through > 0 {
		d.SetActivityReadPending(through)
	}
}

// Activity displays older cards above newer cards, reversing the tie order too.
func TestPriorityDeckInterleavesDecisionsAndNotificationsOldestFirst(t *testing.T) {
	dashboard := priorityDashboard()
	setDecisionCardsForTest(dashboard, []core.DecisionCard{
		decisionAt("dec_t", "d2", 20), // ties q2
		decisionAt("dec_z", "d1", 35),
		decisionAt("dec_b", "d1", 25), // ties dec_a
		decisionAt("dec_a", "d2", 25),
	})
	want := []string{"i1", "q2", "dec_t", "dec_b", "dec_a", "q1", "dec_z"}
	if got := entryIDs(dashboard); !slices.Equal(got, want) {
		t.Fatalf("deck %q, want %q", got, want)
	}
	if dashboard.PriorityWaiting() != 7 || dashboard.priorityDecisionCount() != 4 {
		t.Fatalf("counts %d and %d", dashboard.PriorityWaiting(), dashboard.priorityDecisionCount())
	}

	// Activity keeps the order things happened in: it offers no Skip, and the
	// key moves nothing.
	dashboard.focus = FocusNotifications
	if spec(CommandIdNotificationSkip).available(dashboard) != (AvailabilityHidden{}) {
		t.Fatal("Skip is offered on Activity")
	}
	dashboard.HandleKey(altKey('s'))
	if got := entryIDs(dashboard); !slices.Equal(got, want) {
		t.Fatalf("after Alt+s on Activity %q, want %q", got, want)
	}

	// The Notifications tab keeps just the Decision Cards, in the order the
	// daemon projected them (the daemon-first card is at the bottom, active).
	dashboard.SetPriorityTab(PriorityTabNotifications)
	want = []string{"dec_t", "dec_a", "dec_b", "dec_z"}
	if got := entryIDs(dashboard); !slices.Equal(got, want) {
		t.Fatalf("Notifications tab %q, want %q", got, want)
	}
	// Skip defers the active decision behind every other one, in the order
	// skipped: a first-in-first-out deferral that does not regroup sessions.
	dashboard.HandleKey(altKey('s'))
	want = []string{"dec_z", "dec_t", "dec_a", "dec_b"}
	if got := entryIDs(dashboard); !slices.Equal(got, want) {
		t.Fatalf("Notifications after Skip %q, want %q", got, want)
	}
	if dashboard.PriorityWaiting() != 7 {
		t.Fatalf("unseen Activity changed on Notifications: %d", dashboard.PriorityWaiting())
	}
	// Alt+a flips the tab back.
	dashboard.HandleKey(altKey('a'))
	if dashboard.PriorityTab() != PriorityTabActivity || len(entryIDs(dashboard)) != 7 {
		t.Fatal("Alt+a returns to Activity")
	}
	// ...and the skip did not touch Activity's order.
	if got, want := entryIDs(dashboard), []string{"i1", "q2", "dec_t", "dec_b", "dec_a", "q1", "dec_z"}; !slices.Equal(got, want) {
		t.Fatalf("Activity after a skip on Notifications %q, want %q", got, want)
	}
}

// A session's open Decision Card does not stand in for its other cards: a
// prose question asked about something else, and a session with a review
// check-in, keep their notification beside the card. Only the Decisions tab
// leaves them out.
func TestAPriorityDecisionCardLeavesTheSessionsOtherCardsAlone(t *testing.T) {
	dashboard := priorityDashboard()
	checkin := reviewCheckinCard()
	checkin.SessionID = "q2"
	checkin.CreatedAtMs = 50
	setDecisionCardsForTest(dashboard, []core.DecisionCard{decisionAt("dec_q1", "q1", 60), checkin})
	want := []string{"i1", "q2", "q1", "dec_review", "dec_q1"}
	if got := entryIDs(dashboard); !slices.Equal(got, want) {
		t.Fatalf("Activity %q, want %q", got, want)
	}
	dashboard.SetPriorityTab(PriorityTabNotifications)
	if got, want := entryIDs(dashboard), []string{"dec_review", "dec_q1"}; !slices.Equal(got, want) {
		t.Fatalf("Decisions %q, want %q", got, want)
	}
}

// A short viewport shows a window of the stream, with actions on the selected card.
func TestPriorityDrawsEveryCardInFullAndTheViewportIsAWindowOfTheStream(t *testing.T) {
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
		cacheNotificationMessage(dashboard, session.ID, 1, message)
	}
	projectTestPriority(dashboard)
	dashboard.ShowPriority()
	dashboard.focus = FocusNotifications
	dashboard.focusPriorityCard(dashboard.priorityDeck()[24].key())
	count := func(lines []string, text string) int {
		total := 0
		for _, line := range lines {
			if strings.Contains(line, text) {
				total++
			}
		}
		return total
	}
	tall := newRatatuiTestTerminal(100, 60).drawPriority(dashboard, map[string]*chat.ActiveChat{})
	// The newest waiter is selected; each visible card has its message.
	for _, want := range []string{"Question body for waiter 24?", "Question body for waiter 23?", "Question body for waiter 22?"} {
		if !anyLineContains(tall, want) {
			t.Fatalf("a card is missing %q:\n%s", want, strings.Join(tall, "\n"))
		}
	}
	// An Activity update takes no Quick reply: only follow-ups do.
	if cards := count(tall, "Go to Session"); cards != 1 || count(tall, "Quick reply:") != 0 {
		t.Fatalf("%d cards with buttons and %d Quick replies:\n%s", cards, count(tall, "Quick reply:"), strings.Join(tall, "\n"))
	}
	// A tab opening in a short viewport also opens on the newest card, with a
	// mark for the rest of the stream above it.
	dashboard.notifications.priority = priorityState{}
	short := newRatatuiTestTerminal(100, 12).drawPriority(dashboard, map[string]*chat.ActiveChat{})
	if !anyLineContains(short, "Question body for waiter 24?") || !anyLineContains(short, "▐") {
		t.Fatalf("a short viewport opens on the newest card of the same stream, with a mark for the rest:\n%s", strings.Join(short, "\n"))
	}
}

// The sidebar's first row is Priority, always: above every project, through a
// filter that matches no session, and in every workspace. It names a view, so
// choosing it never adds or selects a session record.
func TestThePriorityRowIsPinnedFirstAndSwitchesTheViewport(t *testing.T) {
	dashboard := pinDashboard()
	setDecisionCardsForTest(dashboard, []core.DecisionCard{decisionAt("dec_1", "session-3", 1)})
	sessionsBefore := len(dashboard.orderedSessions())
	if _, ok := dashboard.sessionOrder().rows()[0].(SessionsRowPriority); !ok {
		t.Fatalf("first row %T", dashboard.sessionOrder().rows()[0])
	}
	rowsOf := func() []string { return drawn(dashboard, 140, 40) }
	priorityRow := func(lines []string) int {
		return slices.IndexFunc(lines, func(line string) bool {
			return strings.Contains(line, "Priority") && strings.Contains(line, "1 update")
		})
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
	pinRequireSelected(t, dashboard, "session-1")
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
		if area.First == "session-2" {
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
// the active card, the scroll, the tab, and what they were typing. Each tab
// keeps its own.
func TestPriorityRemembersItsStateAcrossGoToSession(t *testing.T) {
	dashboard := priorityDashboard()
	setDecisionCardsForTest(dashboard, []core.DecisionCard{decisionAt("dec_1", "q2", 40), decisionAt("dec_2", "i1", 35)})
	// d1's finished work is a follow-up, which takes a Quick reply on Activity.
	workCompleteForTest(dashboard, "d1", "ep-d1", 32)
	// dec_1, dec_2, d1, q1, q2, i1: choose the third card, type to it, scroll it.
	dashboard.HandleKey(altKey('['))
	dashboard.HandleKey(altKey('['))
	drawn(dashboard, 140, 50)
	if got := activePriorityID(dashboard); got != "d1" {
		t.Fatalf("active %q", got)
	}
	var long []string
	for i := range 80 {
		long = append(long, fmt.Sprintf("line %d", i))
	}
	text := strings.Join(long, "\n")
	sessionDetailForTest(dashboard, "d1").lastAgentMessage = &text
	typeDecisionText(dashboard, "draft for d1")
	drawn(dashboard, 140, 50)
	dashboard.scrollNotification(7)
	drawn(dashboard, 140, 50)
	scroll := dashboard.notifications.priority.current().scroll
	if scroll == 0 {
		t.Fatal("the stream did not scroll")
	}

	// Go to Session shows that session's conversation.
	dashboard.HandleKey(altKey('g'))
	if dashboard.ViewingPriority() {
		t.Fatal("Go to Session leaves Priority")
	}
	if selected, _ := dashboard.SelectedSessionID(); selected != "d1" {
		t.Fatalf("went to %q", selected)
	}
	drawn(dashboard, 140, 50)

	dashboard.ShowPriority()
	dashboard.focus = FocusNotifications
	drawn(dashboard, 140, 50)
	if got := activePriorityID(dashboard); got != "d1" {
		t.Fatalf("returned to %q", got)
	}
	if got := dashboard.notifications.priority.current().scroll; got != scroll {
		t.Fatalf("scroll %d, want %d", got, scroll)
	}
	if draft := dashboard.quickReplyMut("d1", "d1").editor.SingleLinePromptText(); draft != "draft for d1" {
		t.Fatalf("draft %q", draft)
	}

	// The other tab has a place of its own: switching never carries the
	// active card or the scroll over, and coming back finds them as left.
	dashboard.SetPriorityTab(PriorityTabNotifications)
	drawn(dashboard, 140, 50)
	if deck, tab := dashboard.priorityDeck(), dashboard.notifications.priority.current(); tab.active == nil || *tab.active != deck[len(deck)-1].key() {
		t.Fatalf("the Notifications tab did not open on its own newest card: %#v", *tab)
	}
	dashboard.HandleKey(altKey('['))
	dashboard.HandleKey(altKey('g'))
	dashboard.ShowPriority()
	if dashboard.PriorityTab() != PriorityTabNotifications || activePriorityID(dashboard) != "dec_2" {
		t.Fatalf("the Notifications tab came back on %v at %q", dashboard.PriorityTab(), activePriorityID(dashboard))
	}
	dashboard.SetPriorityTab(PriorityTabActivity)
	drawn(dashboard, 140, 50)
	if got := activePriorityID(dashboard); got != "d1" || dashboard.notifications.priority.current().scroll != scroll {
		t.Fatalf("Activity came back on %q at %d", got, dashboard.notifications.priority.current().scroll)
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
	// The check-in is the newest card, so it is the expanded one on Notifications.
	checkin.CreatedAtMs = decisionFixtureNow.UnixMilli()
	setDecisionCardsForTest(dashboard, []core.DecisionCard{checkin, decisionFixtureCard("dec_plain", "d2")})
	dashboard.SetPriorityTab(PriorityTabNotifications)
	dashboard.focus = FocusNotifications
	lines := drawn(dashboard, 140, 70)
	text := strings.Join(lines, "\n")
	for _, want := range []string{"Review check-in (round 3)", "mj-1891-worktree", "Go to Session"} {
		if !strings.Contains(text, want) {
			t.Fatalf("%q missing:\n%s", want, text)
		}
	}
	// The check-in's buttons row has no Dismiss; the plain decision's, drawn
	// above it in the same stream, does.
	var buttons []string
	for _, line := range lines {
		if strings.Contains(line, "Go to Session") {
			buttons = append(buttons, line)
		}
	}
	if len(buttons) != 2 || !strings.Contains(buttons[0], "Dismiss") || strings.Contains(buttons[1], "Dismiss") {
		t.Fatalf("buttons rows %q:\n%s", buttons, text)
	}
	if availability := spec(CommandIdNotificationClear).available(dashboard); availability != (AvailabilityHidden{}) {
		t.Fatalf("Clear availability %#v", availability)
	}
	requireDashboardAction(t, dashboard.HandleKey(altKey('n')), DashboardActionNone{})
	requireDashboardAction(t, dashboard.notificationAction(CommandIdNotificationClear), DashboardActionNone{})
	if len(entryIDs(dashboard)) != 2 || dashboard.notifications.decisions.inFlight["dec_review"].commandID != "" {
		t.Fatal("a response was sent")
	}

	// The selected option can still be sent by tabbing to Confirm.
	dashboard.HandleKey(altKey('1'))
	action := tabDecisionAction(dashboard, 1)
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
			setDecisionCardsForTest(dashboard, []core.DecisionCard{decisionAt("dec_1", "session-3", 1), decisionAt("dec_2", "session-4", 2)})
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

func expandedDecisionFixture() (*DashboardState, map[string]*chat.ActiveChat) {
	d := priorityDashboard()
	var cards core.SnapshotMap[string, wiretypes.NotificationCard]
	chats := make(map[string]*chat.ActiveChat)
	for _, id := range []string{"q1", "q2"} {
		req := question(id)
		req.Message = "Choose an option for " + id
		req.Fields[0].Required = true
		req.Fields[0].Kind = core.ElicitationFieldKindSingleSelect{Options: []core.ElicitationOption{{Value: "first", Title: "First (recommended)"}, {Value: "second", Title: "Second"}}}
		if id == "q2" {
			req.ToolPermission = &core.ToolPermissionForm{Skip: true}
			// Wide glyphs in a preview must survive the copy into the stream.
			req.Fields[0].Kind = core.ElicitationFieldKindSingleSelect{Options: []core.ElicitationOption{{Value: "first", Title: "First (recommended)"}, {Value: "second", Title: "Second 第二"}}}
		}
		mutableSessionDetail(d, id).pendingElicitations = []core.ElicitationRequest{req}
		form := wiretypes.CardFormElicitation(&req, 0)
		cards.Insert(id, wiretypes.NotificationCard{Badge: core.NotificationKindNeedsInput, Form: &form})
		chats[id], _ = formChat(id, req)
	}
	setNotificationCardsForTest(d, &cards)
	d.SetPriorityTab(PriorityTabNotifications)
	d.ShowPriority()
	d.focus = FocusNotifications
	d.focusPriorityCard(priorityKeyOfSession(d, PriorityTabNotifications, "q1"))
	return d, chats
}

// The checked-in golden: the Activity stream of full cards with its rail, the
// Notifications tab grouped by session, the empty Notifications hint, a review
// check-in, and a conversation carrying the waiting chip.
func TestGoldenPriorityViewport(t *testing.T) {
	var output strings.Builder
	dashboard := priorityDashboard()
	nowTime := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	dashboard.nowFunc = func() time.Time { return nowTime }
	now := nowTime.UnixMilli()
	serveAttention(dashboard, []string{"d1", "d2"}, core.SessionAttentionNeedsInput)
	setDecisionCardsForTest(dashboard, []core.DecisionCard{
		decisionAt("dec_1", "d1", now-5*60*1000),
		decisionAt("dec_2", "d2", now-4*60*1000),
	})
	dashboard.focus = FocusNotifications
	renderAppendDashboardGolden(&output, "Activity: compact cards and the selected card", 120, 60, dashboard)

	dashboard.HandleKey(altKey('['))
	dashboard.HandleKey(altKey('['))
	renderAppendDashboardGolden(&output, "the third card active: the rail moves, the others stay drawn", 120, 30, dashboard)

	dashboard.SetPriorityTab(PriorityTabNotifications)
	renderAppendDashboardGolden(&output, "Notifications: one header per session, cards in full", 120, 44, dashboard)

	setDecisionCardsForTest(dashboard, nil)
	serveAttention(dashboard, []string{"d1", "d2"}, core.SessionAttentionIdle)
	projectTestPriority(dashboard)
	renderAppendDashboardGolden(&output, "Notifications with nothing decided, other cards waiting", 120, 20, dashboard)

	checkin := reviewCheckinCard()
	checkin.CreatedAtMs = now - 3*60*1000
	dashboard.SetPriorityTab(PriorityTabActivity)
	dashboard.clearPriorityActive()
	setDecisionCardsForTest(dashboard, []core.DecisionCard{checkin})
	renderAppendDashboardGolden(&output, "a review check-in has no Dismiss", 120, 40, dashboard)

	dashboard.ShowSession()
	dashboard.FocusPrompt()
	renderAppendDashboardGolden(&output, "a conversation carries the waiting chip", 120, 24, dashboard)

	empty := dashboardWithSession(runningSession())
	empty.ShowPriority()
	renderAppendDashboardGolden(&output, "nothing waits", 100, 20, empty)

	expanded, chats := expandedDecisionFixture()
	lines := newRatatuiTestTerminal(120, 44).drawPriority(expanded, chats)
	renderAppendGoldenState(&output, "Notifications: inactive permission preview and live question", 120, 44, lines)

	compact := priorityDashboard()
	longMessage := strings.Repeat("A long activity message wraps across the pane. ", 16)
	setUpdateBodyForTest(compact, "q2", longMessage)
	compact.focusPriorityCard(priorityKeyOfSession(compact, PriorityTabActivity, "q1"))
	compact.quickReplyMut("q2", "q2").recoverable = []RecoverableReply{{text: strings.Repeat("saved draft ", 100)}}
	renderAppendDashboardGolden(&output, "Activity: wrapped preview with saved draft", 100, 35, compact)
	compact.quickReplyMut("q2", "q2").recoverable = nil
	compact.focusPriorityCard(priorityKeyOfSession(compact, PriorityTabActivity, "q2"))
	renderAppendDashboardGolden(&output, "Activity: selected message expands", 100, 35, compact)
	header, _ := compact.surfaceForm.ControlArea(SurfaceControlPriority{Kind: priorityControlCard, ItemID: string(priorityKeyOfSession(compact, PriorityTabActivity, "q2"))})
	paneControlsClick(compact, uv.Pos(header.Min.X+2, header.Min.Y))
	renderAppendDashboardGolden(&output, "Activity: no selected card", 100, 35, compact)
	decisionPreview := decisionAt("long_decision", "d1", 1)
	decisionPreview.Summary = strings.Repeat("A long decision summary needs a compact preview. ", 14)
	decisionDashboard := priorityDashboard()
	setDecisionCardsForTest(decisionDashboard, []core.DecisionCard{decisionPreview})
	decisionDashboard.focusPriorityCard(priorityKeyOfSession(decisionDashboard, PriorityTabActivity, "q1"))
	renderAppendDashboardGolden(&output, "Activity: decision preview", 100, 45, decisionDashboard)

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
		dashboard.notices.ClearAny()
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

// The stream is as clickable as it is keyboard-driven: a card's header
// focuses it, a button or Quick reply on any card acts on that card, and the
// two tab chips switch tabs.
func TestPriorityCardsAndTabChipsAreClickable(t *testing.T) {
	dashboard := priorityDashboard()
	setDecisionCardsForTest(dashboard, []core.DecisionCard{decisionAt("dec_1", "d1", 40)})
	dashboard.focus = FocusSessions
	drawn(dashboard, 140, 80)
	if head := activePriorityID(dashboard); head != "dec_1" {
		t.Fatalf("head %q", head)
	}
	// dec_1, q1, q2, i1 are all on screen: click q2's header.
	header, ok := dashboard.surfaceForm.ControlArea(SurfaceControlPriority{Kind: priorityControlCard, ItemID: string(priorityKeyOfSession(dashboard, PriorityTabActivity, "q2"))})
	if !ok {
		t.Fatal("the third card has no header control")
	}
	paneControlsClick(dashboard, uv.Pos(header.Min.X+2, header.Min.Y))
	if head := activePriorityID(dashboard); head != "q2" || dashboard.focus != FocusNotifications {
		t.Fatalf("head %q focus %v", head, dashboard.focus)
	}
	drawn(dashboard, 140, 80)
	chip, ok := dashboard.surfaceForm.ControlArea(SurfaceControlPriority{Kind: priorityControlFilter, Index: int(PriorityTabNotifications)})
	if !ok {
		t.Fatal("no Notifications chip")
	}
	paneControlsClick(dashboard, uv.Pos(chip.Min.X+2, chip.Min.Y))
	if dashboard.PriorityTab() != PriorityTabNotifications || len(entryIDs(dashboard)) != 1 {
		t.Fatalf("tab %v shows %q", dashboard.PriorityTab(), entryIDs(dashboard))
	}
}

// A card's header and its Quick reply are two controls with two hitboxes:
// registering both under one key would leave only the Quick reply's. A click
// on either focuses the card; one in the Quick reply also keeps it in view for
// typing.
func TestACardsHeaderAndQuickReplyAreSeparateHitboxes(t *testing.T) {
	dashboard := priorityDashboard()
	// Finished work is a follow-up, which takes a Quick reply on Activity.
	workCompleteForTest(dashboard, "d1", "ep-d1", 40)
	workCompleteForTest(dashboard, "d2", "ep-d2", 25)
	dashboard.focus = FocusNotifications
	drawn(dashboard, 140, 80)
	// Inactive cards have a header but no reply until selected.
	for _, session := range []string{"q1", "d2"} {
		if _, ok := dashboard.surfaceForm.ControlArea(SurfaceControlPriority{Kind: priorityControlCard, ItemID: string(priorityKeyOfSession(dashboard, PriorityTabActivity, session)), Index: priorityCardReply}); ok {
			t.Fatalf("%s has an inactive reply", session)
		}
	}
	d2 := priorityKeyOfSession(dashboard, PriorityTabActivity, "d2")
	header, ok := dashboard.surfaceForm.ControlArea(SurfaceControlPriority{Kind: priorityControlCard, ItemID: string(d2), Index: priorityCardHeader})
	if !ok {
		t.Fatal("missing header")
	}
	paneControlsClick(dashboard, uv.Pos(header.Min.X+2, header.Min.Y))
	dashboard.focusPriorityCard(d2)
	dashboard.notifications.priority.current().reveal = true
	dashboard.focus = FocusSessions
	drawn(dashboard, 140, 80)
	header, headerOK := dashboard.surfaceForm.ControlArea(SurfaceControlPriority{Kind: priorityControlCard, ItemID: string(d2), Index: priorityCardHeader})
	reply, replyOK := dashboard.surfaceForm.ControlArea(SurfaceControlPriority{Kind: priorityControlCard, ItemID: string(d2), Index: priorityCardReply})
	if !headerOK || !replyOK || header.Min.Y == reply.Min.Y {
		t.Fatalf("header %v (%v), reply %v (%v)", header, headerOK, reply, replyOK)
	}

}

// Sending a selected card’s reply addresses that card.
func TestAButtonOnAnyCardInTheStreamActsOnThatCard(t *testing.T) {
	dashboard := priorityDashboard()
	// Finished work is a follow-up, which takes a Quick reply on Activity.
	workCompleteForTest(dashboard, "d1", "ep-d1", 40)
	workCompleteForTest(dashboard, "d2", "ep-d2", 25)
	dashboard.focus = FocusNotifications
	drawn(dashboard, 140, 60)
	// Select d2 before sending its reply.
	d2 := priorityKeyOfSession(dashboard, PriorityTabActivity, "d2")
	dashboard.focusPriorityCard(d2)
	dashboard.quickReplyMut("d2", "d2").editor.SetDraft("answer for d2")
	drawn(dashboard, 140, 60)
	send := SurfaceControlNotification{Command: CommandIdNotificationSend, ItemID: string(d2)}
	area, ok := dashboard.surfaceForm.ControlArea(send)
	if !ok || !dashboard.surfaceForm.IsEnabled(send) {
		t.Fatalf("d2's Send is not drawn and enabled: %v", ok)
	}
	// The newest card's Send is a different control: it is off, with no draft.
	if first := (SurfaceControlNotification{Command: CommandIdNotificationSend, ItemID: string(priorityKeyOfSession(dashboard, PriorityTabActivity, "d1"))}); dashboard.surfaceForm.IsEnabled(first) {
		t.Fatal("d1 has no draft to send")
	}
	action := paneControlsClick(dashboard, uv.Pos(area.Min.X+1, area.Min.Y))
	reply, sent := action.(DashboardActionNotificationReply)
	if !sent || reply.SessionID != "d2" || reply.Prompt.Payload.Text != "answer for d2" {
		t.Fatalf("Send on the second card did %#v", action)
	}
	if head := activePriorityID(dashboard); head != "d2" {
		t.Fatalf("the clicked card is not active: %q", head)
	}

	// Ordinary Activity cards offer no inbox triage: neither Ignore
	// Session nor Clear & Next is drawn on any card.
	drawn(dashboard, 140, 60)
	for _, sessionID := range []string{"q1", "q2", "i1"} {
		for _, command := range []CommandId{CommandIdNotificationIgnoreSession} {
			control := SurfaceControlNotification{Command: command, ItemID: string(priorityKeyOfSession(dashboard, PriorityTabActivity, sessionID))}
			if _, drawn := dashboard.surfaceForm.ControlArea(control); drawn {
				t.Fatalf("%s on %s is drawn", spec(command).label, sessionID)
			}
		}
	}
	if spec(CommandIdNotificationIgnoreSession).available(dashboard) != (AvailabilityHidden{}) {
		t.Fatal("Ignore Session is offered")
	}
	if got, want := entryIDs(dashboard), []string{"i1", "q2", "d2", "q1", "d1"}; !slices.Equal(got, want) {
		// The Send click above made d2 active without changing deck order.
		t.Fatalf("deck %q, want %q", got, want)
	}
}

// Muting hides a session's ordinary cards, never its review check-in: that
// gate can only be answered here.
func TestMutingASessionKeepsItsReviewCheckinOnPriority(t *testing.T) {
	dashboard := priorityDashboard()
	ordinary := decisionAt("dec_plain", "d1", 70)
	ordinary.HiddenInPriority = true
	setDecisionCardsForTest(dashboard, []core.DecisionCard{ordinary, reviewCheckinCard()})
	for _, id := range []string{"d1", "q1"} {
		dashboard.state.Mut().Sessions.GetMut(id).NotificationsIgnored = true
	}
	projectTestPriority(dashboard)
	// d1 is muted and holds both an ordinary decision and the check-in; q1 is
	// muted and holds a prose question.
	if got, want := entryIDs(dashboard), []string{"i1", "q2", "dec_review"}; !slices.Equal(got, want) {
		t.Fatalf("All %q, want %q", got, want)
	}
	newRatatuiTestTerminal(120, 30).drawPriority(dashboard, nil)
	acknowledgeDrawnActivityForTest(dashboard)
	if dashboard.PriorityWaiting() != 0 {
		t.Fatalf("waiting %d", dashboard.PriorityWaiting())
	}
	dashboard.SetPriorityTab(PriorityTabNotifications)
	if got, want := entryIDs(dashboard), []string{"dec_review"}; !slices.Equal(got, want) {
		t.Fatalf("Notifications %q, want %q", got, want)
	}
}

// A session that failed or cannot be reached needs a person even though the
// daemon publishes no card for it: it joins the deck beside the published
// cards, as a `×` row with its reason, and the Notifications tab leaves it out.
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
	projectTestPriority(dashboard)
	newRatatuiTestTerminal(120, 30).drawPriority(dashboard, nil)
	acknowledgeDrawnActivityForTest(dashboard)
	waiting := dashboard.PriorityWaiting()
	ids := entryIDs(dashboard)
	if !slices.Contains(ids, "broken") || !slices.Contains(ids, "gone") || slices.Contains(ids, "muted") {
		t.Fatalf("deck %q", ids)
	}
	if waiting != 0 {
		t.Fatalf("waiting %d, want zero while viewing Activity", waiting)
	}
	deck := dashboard.priorityDeck()
	broken := slices.IndexFunc(deck, func(entry NotificationEntry) bool { return entry.item.SessionID == "broken" })
	if broken < 0 {
		t.Fatal("missing failed session")
	}
	dashboard.focusPriorityCard(deck[broken].key())
	dashboard.focus = FocusNotifications
	text := strings.Join(drawn(dashboard, 140, 70), "\n")
	for _, want := range []string{"× Session broken", "target exploded during launch", "× Session gone", "cannot be reached", "Go to Session"} {
		if !strings.Contains(text, want) {
			t.Fatalf("%q missing:\n%s", want, text)
		}
	}
	// The failure cards have no Quick reply row: nothing between a failure's
	// header and the whitespace separator under it mentions one.
	paneX0 := dashboard.notificationsArea.Min.X + 1
	paneX1 := dashboard.notificationsArea.Max.X - 1
	lines := strings.Split(text, "\n")
	for _, header := range []string{"× Session broken", "× Session gone"} {
		start := slices.IndexFunc(lines, func(line string) bool { return strings.Contains(line, header) })
		for _, line := range lines[start:] {
			runes := []rune(line)
			inner := string(runes[min(paneX0, len(runes)):min(paneX1, len(runes))])
			if strings.TrimSpace(inner) == "" {
				break
			}
			if strings.Contains(inner, "Quick reply") {
				t.Fatalf("%s has a Quick reply:\n%s", header, text)
			}
		}
	}
	dashboard.SetPriorityTab(PriorityTabNotifications)
	// q1's published card carries a vanilla elicitation, which belongs on
	// Notifications beside the Decision Cards; the failures do not.
	if got, want := entryIDs(dashboard), []string{"q1"}; !slices.Equal(got, want) {
		t.Fatalf("the Notifications tab shows %q, want %q", got, want)
	}
	if dashboard.PriorityWaiting() != waiting {
		t.Fatal("the count follows the tab")
	}
}

// A card control's click is bound to the card it was drawn for. If the deck
// changes between the press and the release, the release focuses that card,
// not whichever one now sits at its old position, and a card that resolved
// meanwhile focuses nothing.
func TestACardClickFollowsItsCardWhenTheDeckChangesUnderIt(t *testing.T) {
	dashboard := priorityDashboard()
	setDecisionCardsForTest(dashboard, []core.DecisionCard{decisionAt("dec_1", "d1", 40)})
	dashboard.focus = FocusSessions
	drawn(dashboard, 140, 80)
	// dec_1, q1, q2, i1: press on the header of q2.
	header, ok := dashboard.surfaceForm.ControlArea(SurfaceControlPriority{Kind: priorityControlCard, ItemID: string(priorityKeyOfSession(dashboard, PriorityTabActivity, "q2"))})
	if !ok {
		t.Fatal("q2 has no header control")
	}
	at := uv.Pos(header.Min.X+2, header.Min.Y)
	dashboard.HandleMouse(mouseAt(tea.MouseClickMsg{Button: tea.MouseLeft}, at))
	// A newer card arrives above q2 before the release.
	setDecisionCardsForTest(dashboard, []core.DecisionCard{decisionAt("dec_new", "d2", 90), decisionAt("dec_1", "d1", 40)})
	dashboard.HandleMouse(mouseAt(tea.MouseReleaseMsg{Button: tea.MouseLeft}, at))
	if head := activePriorityID(dashboard); head != "q2" {
		t.Fatalf("the click focused %q, not the card it pressed", head)
	}

	// A card that resolves between press and release focuses nothing.
	dashboard.clearPriorityActive()
	drawn(dashboard, 140, 80)
	header, ok = dashboard.surfaceForm.ControlArea(SurfaceControlPriority{Kind: priorityControlCard, ItemID: string(priorityKeyOfSession(dashboard, PriorityTabActivity, "i1"))})
	if !ok {
		t.Fatal("i1 has no header control")
	}
	at = uv.Pos(header.Min.X+2, header.Min.Y)
	dashboard.HandleMouse(mouseAt(tea.MouseClickMsg{Button: tea.MouseLeft}, at))
	dashboard.state.Mut().Sessions.GetMut("i1").NotificationsIgnored = true
	projectTestPriority(dashboard)
	dashboard.HandleMouse(mouseAt(tea.MouseReleaseMsg{Button: tea.MouseLeft}, at))
	if head := activePriorityID(dashboard); head != "dec_new" {
		t.Fatalf("a resolved card's click focused %q", head)
	}
}

// Skip is the Notifications inbox's: it defers a decision behind every other
// one there, in the order skipped, and Activity, the order things happened in,
// neither moves a card for it nor offers the button.
func TestSkipDefersADecisionOnTheDecisionsTabAndLeavesActivityInOrder(t *testing.T) {
	dashboard := priorityDashboard()
	setDecisionCardsForTest(dashboard, []core.DecisionCard{decisionAt("dec_new", "d1", 90), decisionAt("dec_old", "d1", 5), decisionAt("dec_other", "d2", 50)})
	dashboard.focus = FocusNotifications
	activity := []string{"dec_old", "i1", "q2", "q1", "dec_other", "dec_new"}
	if got := entryIDs(dashboard); !slices.Equal(got, activity) {
		t.Fatalf("Activity %q, want %q", got, activity)
	}
	lines := drawn(dashboard, 140, 90)
	if slices.ContainsFunc(lines, func(line string) bool { return strings.Contains(line, " Skip ") }) {
		t.Fatalf("Activity draws a Skip button:\n%s", strings.Join(lines, "\n"))
	}
	dashboard.SetPriorityTab(PriorityTabNotifications)
	if got, want := entryIDs(dashboard), []string{"dec_other", "dec_old", "dec_new"}; !slices.Equal(got, want) {
		t.Fatalf("Notifications %q, want %q", got, want)
	}
	lines = drawn(dashboard, 140, 90)
	skip, ok := dashboard.surfaceForm.ControlArea(SurfaceControlNotification{Command: CommandIdNotificationSkip, ItemID: core.PriorityDecisionItemID("dec_new")})
	if !ok {
		t.Fatalf("Notifications draws no Skip:\n%s", strings.Join(lines, "\n"))
	}
	if action, ok := paneControlsClick(dashboard, uv.Pos(skip.Min.X+1, skip.Min.Y)).(DashboardActionNotificationSkip); !ok || action.Card.SessionID != "d1" {
		t.Fatal("clicking Skip skips the decision")
	}
	// dec_new goes behind every card that was not skipped, whichever session
	// holds it; the active card is the stream's head again.
	if got, want := entryIDs(dashboard), []string{"dec_new", "dec_other", "dec_old"}; !slices.Equal(got, want) {
		t.Fatalf("Notifications after Skip %q, want %q", got, want)
	}
	dashboard.SetPriorityTab(PriorityTabActivity)
	if got := entryIDs(dashboard); !slices.Equal(got, activity) {
		t.Fatalf("Activity after the skip %q, want %q", got, activity)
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

// Card navigation and the tab keep working while the active card holds an
// interactive inline form: those keys are the stream's, not the form's.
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
	for _, key := range []tea.KeyPressMsg{altKey(']'), altKey('['), altKey('a')} {
		if _, routed := dashboard.HandleNotificationFormEvent(chats, key); routed {
			t.Fatalf("the form took %v", key)
		}
	}
	// A plain key still belongs to the form.
	if _, routed := dashboard.HandleNotificationFormEvent(chats, key(tea.KeyEnter)); !routed {
		t.Fatal("the form no longer takes its own keys")
	}
}

func TestPriorityNotificationsDrawsAnInlinePermissionWithoutAnInnerFrame(t *testing.T) {
	dashboard := priorityDashboard()
	request := booleanQuestion("q1", false)
	request.ToolPermission = &core.ToolPermissionForm{Skip: true}
	title := "Deploy the release to production?"
	request.Title = &title
	mutableSessionDetail(dashboard, "q1").pendingElicitations = []core.ElicitationRequest{request}
	serveFormCard(dashboard, "q1", nil, &request)
	dashboard.SetPriorityTab(PriorityTabNotifications)
	dashboard.ShowPriority()
	dashboard.focus = FocusNotifications
	active, _ := formChat("q1", request)
	lines := newRatatuiTestTerminal(120, 44).drawCombined(dashboard, map[string]*chat.ActiveChat{"q1": active})
	text := strings.Join(lines, "\n")
	for _, want := range []string{"PERMISSION", title, "Decline", "Cancel turn", "Go to Session", "Skip"} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %q in permission card:\n%s", want, text)
		}
	}
	if strings.Contains(text, "╭ ×") {
		t.Fatalf("permission form has an inner frame:\n%s", text)
	}
	if dashboard.notifications.formArea == nil {
		t.Fatal("the permission form is not interactive")
	}
}

func TestDecisionCardAbsorbsReflowedButtonClicks(t *testing.T) {
	dashboard := dashboardWithSession(runningSession())
	advance := stopClickClock(dashboard)
	request := question("session-1")
	preview := strings.Repeat("preview content ", 18)
	request.Fields[0].Required = true
	request.Fields[0].Kind = core.ElicitationFieldKindSingleSelect{Options: []core.ElicitationOption{{Value: "first", Title: "First", Preview: &preview}, {Value: "second", Title: "Second"}}}
	mutableSessionDetail(dashboard, "session-1").pendingElicitations = []core.ElicitationRequest{request}
	serveFormCard(dashboard, "session-1", nil, &request)
	dashboard.SetPriorityTab(PriorityTabNotifications)
	dashboard.ShowPriority()
	dashboard.focus = FocusNotifications
	active, answers := formChat("session-1", request)
	chats := map[string]*chat.ActiveChat{"session-1": active}
	terminal := newRatatuiTestTerminal(120, 44)
	lines := terminal.drawCombined(dashboard, chats)
	if dashboard.notifications.formArea == nil {
		t.Fatal("form is not shown")
	}
	form := *dashboard.notifications.formArea
	label := point(lines[form.Min.Y:form.Max.Y], "Second")
	openArea, ok := dashboard.surfaceForm.ControlArea(notificationControlOf(dashboard, CommandIdNotificationOpen, "session-1"))
	if !ok {
		t.Fatal("no Go to Session button")
	}
	clickAt := uv.Pos(openArea.Min.X+1, form.Min.Y+label.Y)
	selection := chat.NewSelectionState()
	route := func(kind tea.MouseMsg, at uv.Position) {
		event := mouseAt(kind, at)
		if handled, _ := dashboard.RoutePriorityPreviewGesture(event, &selection); handled {
			return
		}
		if !selection.OwnsPointer() && dashboard.AbsorbsLiveFormBurstClick(chats, event) {
			dashboard.CancelComponentPointer()
			return
		}
		if _, routed := dashboard.HandleNotificationFormEvent(chats, event); !routed {
			if _, skipped := dashboard.HandleMouse(event).(DashboardActionNotificationSkip); skipped {
				t.Fatal("nearby click skipped the unanswered request")
			}
		}
	}
	route(leftButtonDown, clickAt)
	route(leftButtonUp, clickAt)
	lines = terminal.drawCombined(dashboard, chats)
	openArea, ok = dashboard.surfaceForm.ControlArea(notificationControlOf(dashboard, CommandIdNotificationOpen, "session-1"))
	if !ok {
		t.Fatal("no Go to Session button after reflow")
	}
	target := uv.Pos(openArea.Min.X+1, openArea.Min.Y)
	if target != clickAt {
		t.Fatalf("button did not move beside click %v -> %v:\n%s", clickAt, target, strings.Join(lines, "\n"))
	}
	if !anyLineContains(lines, "›  2  Second") {
		t.Fatalf("the option was not picked:\n%s", strings.Join(lines, "\n"))
	}
	for range 2 {
		route(leftButtonDown, target)
		route(leftButtonUp, target)
		terminal.drawCombined(dashboard, chats)
	}
	if !dashboard.ViewingPriority() || !active.HasElicitation() {
		t.Fatal("nearby clicks left the pending card")
	}
	noAnswer(t, answers)
	advance(chat.DoubleClickInterval + time.Millisecond)
	route(leftButtonDown, target)
	route(leftButtonUp, target)
	if dashboard.ViewingPriority() {
		t.Fatal("later Go to Session click did not open the session")
	}

	// A newer card below the active form can move under the same click too.
	other := runningSession()
	other.ID = "session-2"
	dashboard.state.Mut().Sessions.Insert(other.ID, other)
	(*dashboard.sessionDetails.Mut())[other.ID] = &SessionDetail{}
	secondRequest := question(other.ID)
	longPreview := strings.Repeat("preview content ", 51)
	firstKind := request.Fields[0].Kind.(core.ElicitationFieldKindSingleSelect)
	firstKind.Options[0].Preview = &longPreview
	request.Fields[0].Kind = firstKind
	mutableSessionDetail(dashboard, "session-1").pendingElicitations = []core.ElicitationRequest{request}
	// Keep the second request in the compact fallback while the first reflows.
	var cards core.SnapshotMap[string, wiretypes.NotificationCard]
	firstForm := wiretypes.CardFormElicitation(&request, 10)
	secondForm := wiretypes.CardFormElicitation(&secondRequest, 20)
	cards.Insert("session-1", wiretypes.NotificationCard{SinceMs: 10, Badge: core.NotificationKindNeedsInput, Form: &firstForm})
	cards.Insert(other.ID, wiretypes.NotificationCard{SinceMs: 20, Badge: core.NotificationKindNeedsInput, Form: &secondForm})
	setNotificationCardsForTest(dashboard, &cards)
	dashboard.ShowPriority()
	dashboard.focus = FocusNotifications
	dashboard.focusPriorityCard(priorityKeyOfSession(dashboard, PriorityTabNotifications, "session-1"))
	active, answers = formChat("session-1", request)
	chats = map[string]*chat.ActiveChat{"session-1": active}
	lines = terminal.drawCombined(dashboard, chats)
	if dashboard.notifications.formArea == nil {
		t.Fatal("older form is not shown")
	}
	form = *dashboard.notifications.formArea
	label = point(lines[form.Min.Y:form.Max.Y], "Second")
	clickAt = uv.Pos(form.Min.X+1, form.Min.Y+label.Y)
	route(leftButtonDown, clickAt)
	route(leftButtonUp, clickAt)
	lines = terminal.drawCombined(dashboard, chats)
	if !anyLineContains(lines, "›  2  Second") {
		t.Fatalf("older card option was not picked:\n%s", strings.Join(lines, "\n"))
	}
	otherOpen, ok := dashboard.surfaceForm.ControlArea(notificationControlOf(dashboard, CommandIdNotificationOpen, other.ID))
	if !ok || otherOpen.Dx() == 0 {
		t.Fatalf("newer card button is not visible:\n%s", strings.Join(lines, "\n"))
	}
	target = uv.Pos(otherOpen.Min.X+1, otherOpen.Min.Y)
	if target != clickAt {
		t.Fatalf("newer button did not move beside click %v -> %v:\n%s", clickAt, target, strings.Join(lines, "\n"))
	}
	if !dashboard.AbsorbsLiveFormBurstClick(chats, mouseAt(leftButtonDown, target)) {
		t.Fatal("the handoff guard did not claim the reflowed target")
	}
	route(leftButtonDown, target)
	route(leftButtonUp, target)
	terminal.drawCombined(dashboard, chats)
	route(leftButtonDown, target)
	route(leftButtonUp, target)
	if !dashboard.ViewingPriority() || !active.HasElicitation() {
		t.Fatal("newer card click interrupted the pending request")
	}
	if len(dashboard.priorityEntries(PriorityTabNotifications)) != 2 {
		t.Fatal("newer card click changed the decision deck")
	}
	noAnswer(t, answers)
}

func TestNextPageChangeArmsBurstGuardForPriorityControls(t *testing.T) {
	dashboard := dashboardWithSession(runningSession())
	advance := stopClickClock(dashboard)
	request := question("session-1")
	options := make([]core.ElicitationOption, 3)
	for i := range options {
		options[i] = core.ElicitationOption{Value: fmt.Sprintf("option-%d", i), Title: fmt.Sprintf("Option %d", i)}
	}
	request.Fields = []core.ElicitationField{
		{ID: "first", Title: "First question", Kind: core.ElicitationFieldKindSingleSelect{Options: options}},
		{ID: "second", Title: "Second question", Kind: core.ElicitationFieldKindText{}},
		{ID: "third", Title: "Third question", Kind: core.ElicitationFieldKindText{}},
	}
	mutableSessionDetail(dashboard, "session-1").pendingElicitations = []core.ElicitationRequest{request}
	serveFormCard(dashboard, "session-1", nil, &request)
	dashboard.SetPriorityTab(PriorityTabNotifications)
	dashboard.ShowPriority()
	dashboard.focus = FocusNotifications
	active, answers := formChat("session-1", request)
	chats := map[string]*chat.ActiveChat{"session-1": active}
	terminal := newRatatuiTestTerminal(120, 44)
	lines := terminal.drawCombined(dashboard, chats)
	if dashboard.notifications.formArea == nil {
		t.Fatal("form is not shown")
	}
	nextX, nextY := -1, -1
	for y, line := range lines {
		if index := strings.Index(line, "Next"); index >= 0 {
			nextX, nextY = len([]rune(line[:index])), y
			break
		}
	}
	if nextX < 0 {
		t.Fatalf("no Next action:\n%s", strings.Join(lines, "\n"))
	}
	selection := chat.NewSelectionState()
	route := func(kind tea.MouseMsg, at uv.Position) {
		event := mouseAt(kind, at)
		if handled, _ := dashboard.RoutePriorityPreviewGesture(event, &selection); handled {
			return
		}
		if !selection.OwnsPointer() && dashboard.AbsorbsLiveFormBurstClick(chats, event) {
			dashboard.CancelComponentPointer()
			return
		}
		if _, routed := dashboard.HandleNotificationFormEvent(chats, event); !routed {
			dashboard.HandleMouse(event)
		}
	}
	next := uv.Pos(nextX, nextY)
	route(leftButtonDown, next)
	route(leftButtonUp, next)
	lines = terminal.drawCombined(dashboard, chats)
	if !anyLineContains(lines, "Second question") {
		t.Fatalf("Next did not move to the shorter question:\n%s", strings.Join(lines, "\n"))
	}
	openArea, ok := dashboard.surfaceForm.ControlArea(notificationControlOf(dashboard, CommandIdNotificationOpen, "session-1"))
	if !ok {
		t.Fatal("no Go to Session button after reflow")
	}
	target := uv.Pos(nextX, openArea.Min.Y)
	if !uv.Pos(target.X, target.Y).In(openArea) {
		t.Fatalf("Go to Session %v does not cover the reflowed Next column %d", openArea, target.X)
	}
	if target.Y-nextY > 1 || nextY-target.Y > 1 {
		t.Fatalf("Go to Session did not move beside the Next click: Next=(%d,%d), target=%v", nextX, nextY, target)
	}
	for range 2 {
		route(leftButtonDown, target)
		route(leftButtonUp, target)
		terminal.drawCombined(dashboard, chats)
	}
	if !dashboard.ViewingPriority() || !active.HasElicitation() {
		t.Fatal("quick second click activated the reflowed Go to Session control")
	}
	noAnswer(t, answers)
	advance(chat.DoubleClickInterval + time.Millisecond)
	route(leftButtonDown, target)
	route(leftButtonUp, target)
	if dashboard.ViewingPriority() {
		t.Fatal("later Go to Session click did not open the session")
	}
}

func priorityEdgeOptionForm(t *testing.T) (*DashboardState, map[string]*chat.ActiveChat, *chat.ActiveChat, *async.Unbounded[historyAnswer], *ratatuiTestTerminal) {
	t.Helper()
	dashboard := dashboardWithSession(runningSession())
	request := question("session-1")
	request.Fields[0].Kind = core.ElicitationFieldKindSingleSelect{Options: []core.ElicitationOption{
		{Value: "alpha", Title: "Alpha"},
		{Value: "beta", Title: "Beta"},
	}}
	mutableSessionDetail(dashboard, "session-1").pendingElicitations = []core.ElicitationRequest{request}
	serveFormCard(dashboard, "session-1", nil, &request)
	dashboard.SetPriorityTab(PriorityTabNotifications)
	dashboard.ShowPriority()
	dashboard.focus = FocusNotifications
	active, answers := formChat("session-1", request)
	chats := map[string]*chat.ActiveChat{"session-1": active}
	return dashboard, chats, active, answers, newRatatuiTestTerminal(120, 44)
}

func routePriorityBurstMouse(dashboard *DashboardState, chats map[string]*chat.ActiveChat, selection *chat.SelectionState, kind tea.MouseMsg, at uv.Position) {
	event := mouseAt(kind, at)
	if handled, _ := dashboard.RoutePriorityPreviewGesture(event, selection); handled {
		return
	}
	if dashboard.AbsorbsLiveFormBurstClick(chats, event) && !selection.OwnsPointer() {
		selection.Clear()
		dashboard.CancelComponentPointer()
		return
	}
	if _, routed := dashboard.HandleNotificationFormEvent(chats, event); !routed {
		dashboard.HandleMouse(event)
	}
}

func TestPriorityBurstReleaseFlowsToCapturedFormControl(t *testing.T) {
	dashboard, chats, active, answers, terminal := priorityEdgeOptionForm(t)
	lines := terminal.drawCombined(dashboard, chats)
	form := *dashboard.notifications.formArea
	alpha := point(lines, "Alpha")
	clickAt := uv.Pos(form.Min.X, alpha.Y)
	selection := chat.NewSelectionState()
	routePriorityBurstMouse(dashboard, chats, &selection, leftButtonDown, clickAt)
	routePriorityBurstMouse(dashboard, chats, &selection, leftButtonUp, clickAt)
	lines = terminal.drawCombined(dashboard, chats)
	cancel := point(lines, "Cancel")
	if max(cancel.X-clickAt.X, clickAt.X-cancel.X) <= 1 && max(cancel.Y-clickAt.Y, clickAt.Y-cancel.Y) <= 1 {
		t.Fatalf("Cancel %v is beside the option click %v", cancel, clickAt)
	}
	routePriorityBurstMouse(dashboard, chats, &selection, leftButtonDown, cancel)
	if _, captured := active.ElicitationPointerSurface(); !captured {
		t.Fatal("pressing Cancel did not capture the form pointer")
	}
	// The press was not absorbed; its release near the original option click
	// must flow to the captured control even though the old click is still
	// within the burst window, so the control is not left capturing the pointer.
	outside := uv.Pos(form.Min.X-1, clickAt.Y)
	if !active.AbsorbsLiveFormBurstClick(outside.X, outside.Y, dashboard.now()) {
		t.Fatal("fixture release cell is not near the armed burst")
	}
	routePriorityBurstMouse(dashboard, chats, &selection, leftButtonUp, outside)
	if _, captured := active.ElicitationPointerSurface(); captured {
		t.Fatal("release near the burst left the form control capturing the pointer")
	}
	if !active.HasElicitation() || !dashboard.ViewingPriority() {
		t.Fatal("the non-absorbed gesture answered or left the card")
	}
	noAnswer(t, answers)
}

func TestPriorityBurstPressDecisionPersistsThroughDragAndExpiry(t *testing.T) {
	dashboard, chats, _, answers, terminal := priorityEdgeOptionForm(t)
	advance := stopClickClock(dashboard)
	lines := terminal.drawCombined(dashboard, chats)
	form := *dashboard.notifications.formArea
	alpha := point(lines, "Alpha")
	clickAt := uv.Pos(form.Min.X, alpha.Y)
	selection := chat.NewSelectionState()
	routePriorityBurstMouse(dashboard, chats, &selection, leftButtonDown, clickAt)
	routePriorityBurstMouse(dashboard, chats, &selection, leftButtonUp, clickAt)
	lines = terminal.drawCombined(dashboard, chats)
	cancel := point(lines, "Cancel")
	outside := uv.Pos(form.Min.X-1, clickAt.Y)
	if !dashboard.AbsorbsLiveFormBurstClick(chats, mouseAt(leftButtonDown, outside)) {
		t.Fatal("nearby press was not absorbed")
	}
	terminal.drawCombined(dashboard, chats)
	advance(chat.DoubleClickInterval + time.Millisecond)
	if !dashboard.AbsorbsLiveFormBurstClick(chats, mouseAt(tea.MouseMotionMsg{Button: tea.MouseLeft}, cancel)) {
		t.Fatal("absorbed press did not keep its drag")
	}
	if !dashboard.AbsorbsLiveFormBurstClick(chats, mouseAt(leftButtonUp, cancel)) {
		t.Fatal("absorbed press did not keep its release")
	}
	if dashboard.AbsorbsLiveFormBurstClick(chats, mouseAt(leftButtonDown, outside)) {
		t.Fatal("expired burst absorbed a new press")
	}
	if dashboard.AbsorbsLiveFormBurstClick(chats, mouseAt(leftButtonUp, outside)) {
		t.Fatal("non-absorbed press's release was absorbed")
	}
	noAnswer(t, answers)
}

func TestPriorityBurstChecksDashboardCaptureBeforeGuard(t *testing.T) {
	dashboard, chats, _, answers, terminal := priorityEdgeOptionForm(t)
	lines := terminal.drawCombined(dashboard, chats)
	form := *dashboard.notifications.formArea
	alpha := point(lines, "Alpha")
	clickAt := uv.Pos(form.Min.X, alpha.Y)
	selection := chat.NewSelectionState()
	routePriorityBurstMouse(dashboard, chats, &selection, leftButtonDown, clickAt)
	routePriorityBurstMouse(dashboard, chats, &selection, leftButtonUp, clickAt)
	terminal.drawCombined(dashboard, chats)
	openArea, ok := dashboard.surfaceForm.ControlArea(notificationControlOf(dashboard, CommandIdNotificationOpen, "session-1"))
	if !ok {
		t.Fatal("no Go to Session button")
	}
	routePriorityBurstMouse(dashboard, chats, &selection, leftButtonDown, uv.Pos(openArea.Min.X+1, openArea.Min.Y))
	if !dashboard.ComponentPointerCaptured() {
		t.Fatal("dashboard control did not capture the pointer on press")
	}
	outside := uv.Pos(form.Min.X-1, clickAt.Y)
	if dashboard.AbsorbsLiveFormBurstClick(chats, mouseAt(leftButtonDown, outside)) {
		t.Fatal("guard absorbed a press while a dashboard control captured the pointer")
	}
	if dashboard.AbsorbsLiveFormBurstClick(chats, mouseAt(leftButtonUp, outside)) {
		t.Fatal("guard absorbed the release of a press taken while a control captured the pointer")
	}
	dashboard.CancelComponentPointer()
	noAnswer(t, answers)
}

func TestShortDecisionsQuestionKeepsItsTitleWhilePaging(t *testing.T) {
	dashboard := priorityDashboard()
	request := question("q1")
	request.Message = "Choose an architecture"
	request.Fields[0].Title = "Architecture"
	request.Fields[0].Required = true
	mutableSessionDetail(dashboard, "q1").pendingElicitations = []core.ElicitationRequest{request}
	serveFormCard(dashboard, "q1", nil, &request)
	dashboard.SetPriorityTab(PriorityTabNotifications)
	dashboard.ShowPriority()
	dashboard.focus = FocusNotifications
	active, answers := formChat("q1", request)
	chats := map[string]*chat.ActiveChat{"q1": active}
	var lines []string
	for height := 4; height <= 30; height++ {
		lines = newRatatuiTestTerminal(120, height).drawPriority(dashboard, chats)
		if dashboard.notifications.formArea != nil {
			break
		}
	}
	if dashboard.notifications.formArea == nil {
		t.Fatal("no height drew the inline form")
	}
	if !anyLineContains(lines, "Architecture") {
		t.Fatalf("field title missing at the smallest inline height:\n%s", strings.Join(lines, "\n"))
	}
	requireFormEvent(t)(dashboard.HandleNotificationFormEvent(chats, key(tea.KeyPgDown)))
	lines = newRatatuiTestTerminal(120, len(lines)).drawPriority(dashboard, chats)
	if !anyLineContains(lines, "Architecture") {
		t.Fatalf("field title scrolled away in a short inline form:\n%s", strings.Join(lines, "\n"))
	}
	if !anyLineContains(lines, ">") {
		t.Fatalf("field input missing after paging:\n%s", strings.Join(lines, "\n"))
	}
	if _, ok, _ := answers.TryRecv(); ok {
		t.Fatal("paging submitted the form")
	}
}

func TestDecisionsFormFallsBackBelowItsMinimumAndKeepsDraft(t *testing.T) {
	dashboard := priorityDashboard()
	request := question("q1")
	mutableSessionDetail(dashboard, "q1").pendingElicitations = []core.ElicitationRequest{request}
	serveFormCard(dashboard, "q1", nil, &request)
	dashboard.SetPriorityTab(PriorityTabNotifications)
	dashboard.ShowPriority()
	dashboard.focus = FocusNotifications
	active, answers := formChat("q1", request)
	chats := map[string]*chat.ActiveChat{"q1": active}
	large := newRatatuiTestTerminal(120, 30)
	large.drawPriority(dashboard, chats)
	if dashboard.notifications.formArea == nil {
		t.Fatal("large pane has no form")
	}
	requireFormEvent(t)(dashboard.HandleNotificationFormEvent(chats, tea.PasteMsg{Content: "kept draft"}))
	small := newRatatuiTestTerminal(120, 11)
	lines := small.drawPriority(dashboard, chats)
	if dashboard.notifications.formArea != nil {
		t.Fatal("short pane still exposes the form")
	}
	if !anyLineContains(lines, "kept draft") {
		t.Fatalf("short pane lost its preview draft:\n%s", strings.Join(lines, "\n"))
	}
	dashboard.scrollNotification(1000)
	lines = small.drawPriority(dashboard, chats)
	text := strings.Join(lines, "\n")
	if !strings.Contains(text, "Enlarge this pane") || !strings.Contains(text, "Go to Session") {
		t.Fatalf("fallback missing guidance:\n%s", text)
	}
	if _, routed := dashboard.HandleNotificationFormEvent(chats, key(tea.KeyEnter)); routed {
		t.Fatal("hidden form accepted Enter")
	}
	if _, ok, _ := answers.TryRecv(); ok {
		t.Fatal("hidden form submitted")
	}
	openArea, ok := dashboard.surfaceForm.ControlArea(notificationControlOf(dashboard, CommandIdNotificationOpen, "q1"))
	if !ok || openArea.Dx() == 0 {
		t.Fatal("Go to Session button is not visible")
	}
	surfaceControlsClick(t, dashboard, uv.Pos(openArea.Min.X+1, openArea.Min.Y))
	if dashboard.ViewingPriority() {
		t.Fatal("Go to Session did not open the session")
	}
	dashboard.ShowPriority()
	dashboard.focus = FocusNotifications
	large.drawPriority(dashboard, chats)
	if dashboard.notifications.formArea == nil {
		t.Fatal("form did not return after growing")
	}
	requireFormEvent(t)(dashboard.HandleNotificationFormEvent(chats, key(tea.KeyEnter)))
	answer := recvAnswer(t, answers)
	if !answer.response.Equal(acceptResponse("path", core.ElicitationValueString("kept draft"))) {
		t.Fatalf("answer lost draft: %#v", answer.response)
	}
}

func TestDecisionsMinimalFieldlessAndUnansweredFormsAcceptInput(t *testing.T) {
	for _, unanswered := range []bool{false, true} {
		t.Run(fmt.Sprintf("unanswered=%t", unanswered), func(t *testing.T) {
			dashboard := priorityDashboard()
			request := question("q1")
			if !unanswered {
				request.Fields = nil
			}
			mutableSessionDetail(dashboard, "q1").pendingElicitations = []core.ElicitationRequest{request}
			serveFormCard(dashboard, "q1", nil, &request)
			dashboard.SetPriorityTab(PriorityTabNotifications)
			dashboard.ShowPriority()
			dashboard.focus = FocusNotifications
			active, answers := formChat("q1", request)
			chats := map[string]*chat.ActiveChat{"q1": active}
			terminal := newRatatuiTestTerminal(120, 12)
			terminal.drawPriority(dashboard, chats)
			if dashboard.notifications.formArea == nil {
				t.Fatal("minimal form is not exposed")
			}
			if unanswered {
				requireFormEvent(t)(dashboard.HandleNotificationFormEvent(chats, key(tea.KeyEnter)))
				terminal.drawPriority(dashboard, chats)
				if dashboard.notifications.formArea == nil {
					t.Fatal("unanswered form lost its message row")
				}
				requireFormEvent(t)(dashboard.HandleNotificationFormEvent(chats, tea.KeyPressMsg{Code: tea.KeyTab, Mod: tea.ModShift}))
			}
			requireFormEvent(t)(dashboard.HandleNotificationFormEvent(chats, key(tea.KeyEnter)))
			answer := recvAnswer(t, answers)
			if answer.response.Action != core.ElicitationResponseAccept {
				t.Fatalf("response: %#v", answer.response)
			}
		})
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
	setActivityAtForTest(dashboard, "broken", 1<<40)
	projectTestPriority(dashboard)
	dashboard.quickReplyMut("broken", "broken").editor.SetDraft("stale draft from an earlier question")
	dashboard.ShowPriority()
	dashboard.focus = FocusNotifications
	if head := activePriorityID(dashboard); head != "broken" {
		t.Fatalf("head %q", head)
	}
	stale := func() string { return dashboard.quickReplyMut("broken", "broken").editor.SingleLinePromptText() }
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
	if gesture := dashboard.gestureForNotification(dashboard.activeNotification(), CommandIdNotificationSend); gesture.text != "" {
		t.Fatalf("the gesture carries %q", gesture.text)
	}
	// Unsent text kept for the session is not offered on the failure either.
	dashboard.quickReplyMut("broken", "broken").keepUnsent("older reply", nil)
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

// The Notifications tab groups a session's cards under one header, and its title
// steps from decision to decision with `‹ k/D ›`, as Alt+[ and Alt+] do: the
// target scrolls into view even when it starts far below the window.
func TestTheNotificationsTabStepsFromGroupToGroupAndScrollsToTheTarget(t *testing.T) {
	dashboard := decisionCardOnlyDashboard()
	setDecisionCardsForTest(dashboard, []core.DecisionCard{
		decisionAt("dec_a", "d1", 50), decisionAt("dec_b", "d2", 40), decisionAt("dec_c", "d1", 30),
	})
	dashboard.SetPriorityTab(PriorityTabNotifications)
	dashboard.focus = FocusSessions
	// d1 (dec_a, dec_c) then d2 (dec_b), each decision taller than the window's
	// third.
	if got, want := entryIDs(dashboard), []string{"dec_b", "dec_c", "dec_a"}; !slices.Equal(got, want) {
		t.Fatalf("deck %q, want %q", got, want)
	}
	terminal := newRatatuiTestTerminal(100, 24)
	chats := map[string]*chat.ActiveChat{}
	lines := terminal.drawPriority(dashboard, chats)
	if !strings.Contains(lines[1], "‹ 3/3 ›") {
		t.Fatalf("no steps in the title, or no group header:\n%s", strings.Join(lines, "\n"))
	}
	if groups := strings.Count(strings.Join(lines, "\n"), "Decider d2 ("); groups > 1 {
		t.Fatalf("a group header repeated:\n%s", strings.Join(lines, "\n"))
	}
	click := func(delta int) {
		t.Helper()
		area, ok := dashboard.surfaceForm.ControlArea(SurfaceControlPriority{Kind: priorityControlStep, Index: delta})
		if !ok {
			t.Fatalf("no step control for %d", delta)
		}
		paneControlsClick(dashboard, uv.Pos(area.Min.X, area.Min.Y))
		lines = terminal.drawPriority(dashboard, chats)
	}
	head := func() string { return activePriorityID(dashboard) }
	if head() != "dec_a" {
		t.Fatalf("head %q", head())
	}
	click(-1)
	if head() != "dec_c" {
		t.Fatalf("› selected %q", head())
	}
	click(-1)
	if head() != "dec_b" || !anyLineContains(lines, "Decider d2 · hel (1)") || !strings.Contains(lines[1], "‹ 1/3 ›") {
		t.Fatalf("› selected %q and brought its group into view:\n%s", head(), strings.Join(lines, "\n"))
	}
	if _, ok := dashboard.surfaceForm.ControlArea(SurfaceControlPriority{Kind: priorityControlStep, Index: -1}); !ok || dashboard.surfaceForm.IsEnabled(SurfaceControlPriority{Kind: priorityControlStep, Index: -1}) {
		t.Fatal("› is off on the last decision")
	}
	click(1)
	if head() != "dec_c" {
		t.Fatalf("‹ selected %q", head())
	}
	// The keys do the same, from the first card to the last.
	dashboard.focus = FocusNotifications
	dashboard.HandleKey(altKey(']'))
	dashboard.HandleKey(altKey(']'))
	dashboard.HandleKey(altKey('['))
	if head() != "dec_c" || !dashboard.notifications.priority.current().reveal {
		t.Fatalf("Alt+] selected %q", head())
	}
}

// Leaving the deck remembers the card that was expanded by default: a newer
// card that arrives while the person is in the conversation does not take its
// place.
func TestPriorityReturnsToTheCardThatWasExpandedByDefault(t *testing.T) {
	dashboard := priorityDashboard()
	setDecisionCardsForTest(dashboard, []core.DecisionCard{decisionAt("dec_a", "d1", 40)})
	dashboard.focus = FocusNotifications
	if dashboard.notifications.priority.current().active != nil || activePriorityID(dashboard) != "dec_a" {
		t.Fatal("the fixture starts on the default head")
	}
	dashboard.HandleKey(altKey('g'))
	if dashboard.ViewingPriority() {
		t.Fatal("Go to Session stayed on Priority")
	}
	setDecisionCardsForTest(dashboard, []core.DecisionCard{decisionAt("dec_a", "d1", 40), decisionAt("dec_b", "d2", 90)})
	dashboard.ShowPriority()
	if head := activePriorityID(dashboard); head != "dec_a" {
		t.Fatalf("returned to %q, not the card that was left", head)
	}
}

// The wheel scrolls the one stream wherever the pointer is: it moves the
// window, never the active card, and stops at both ends.
func TestThePriorityWheelScrollsTheOneStream(t *testing.T) {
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
		cacheNotificationMessage(dashboard, session.ID, 1, message)
	}
	projectTestPriority(dashboard)
	dashboard.ShowPriority()
	dashboard.focus = FocusNotifications
	dashboard.notifications.priority.current().reveal = true
	drawn(dashboard, 140, 44)
	area := *dashboard.notificationsArea
	if head := activePriorityID(dashboard); head != "n00" {
		t.Fatalf("head %q", head)
	}
	wheel := func(kind tea.MouseButton, at uv.Position, notches int) {
		for range notches {
			dashboard.HandleMouse(mouseAt(tea.MouseWheelMsg{Button: kind}, at))
		}
		drawn(dashboard, 140, 44)
	}
	scroll := func() int { return dashboard.notifications.priority.current().scroll }
	for _, at := range []uv.Position{uv.Pos(area.Min.X+6, area.Min.Y+3), uv.Pos(area.Min.X+6, area.Max.Y-3)} {
		before := scroll()
		wheel(tea.MouseWheelUp, at, 1)
		if scroll() != before-3 || activePriorityID(dashboard) != "n00" {
			t.Fatalf("scroll %d after %d, head %q", scroll(), before, activePriorityID(dashboard))
		}
	}
	// Enough notches reach the last card, and no further.
	wheel(tea.MouseWheelDown, uv.Pos(area.Min.X+6, area.Min.Y+3), 400)
	end := scroll()
	lines := drawn(dashboard, 140, 44)
	if !anyLineContains(lines, "body line 59") || anyLineContains(lines, "▼") {
		t.Fatalf("the last card is not reachable (scroll %d):\n%s", end, strings.Join(lines, "\n"))
	}
	wheel(tea.MouseWheelDown, uv.Pos(area.Min.X+6, area.Min.Y+3), 1)
	if scroll() != end {
		t.Fatalf("scrolled past the end: %d then %d", end, scroll())
	}
	wheel(tea.MouseWheelUp, uv.Pos(area.Min.X+6, area.Min.Y+3), 400)
	if scroll() != 0 {
		t.Fatalf("scroll %d at the top", scroll())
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
	setNotificationCardsForTest(dashboard, &cards)
	dashboard.focus = FocusNotifications
	terminal := newRatatuiTestTerminal(120, 44)
	terminal.drawCombined(dashboard, chats)
	if dashboard.NotificationInputNeedsFrame() {
		t.Fatal("the drawn card's form is ready for input")
	}
	first := activePriorityID(dashboard)
	dashboard.HandleKey(altKey('['))
	if activePriorityID(dashboard) == first {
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
	dashboard.HandleKey(altKey(']'))
	dashboard.SetPriorityTab(PriorityTabActivity)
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
		projectTestPriority(dashboard)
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

// What leaves with the person is the card actually active, not a stale key.
func TestPriorityRemembersTheFallbackCardItLeft(t *testing.T) {
	dashboard := priorityDashboard()
	setDecisionCardsForTest(dashboard, []core.DecisionCard{decisionAt("dec_a", "d1", 40), decisionAt("dec_b", "d2", 35)})
	dashboard.focus = FocusNotifications
	dashboard.focusPriorityCard(priorityCardKey(core.PriorityDecisionItemID("dec_a")))
	// A is active; resolving it leaves nothing to find, so the head, B,
	// stands in for it.
	setDecisionCardsForTest(dashboard, []core.DecisionCard{decisionAt("dec_b", "d2", 35)})
	if head := activePriorityID(dashboard); head != "dec_b" {
		t.Fatalf("head %q", head)
	}
	dashboard.ShowSession()
	setDecisionCardsForTest(dashboard, []core.DecisionCard{decisionAt("dec_b", "d2", 35), decisionAt("dec_c", "d1", 90)})
	dashboard.ShowPriority()
	if head := activePriorityID(dashboard); head != "dec_b" {
		t.Fatalf("returned to %q, not the card that was expanded", head)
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

// A failed ordinary reply stays recoverable in its card whichever tab is
// shown, so the host does not also restore it into the composer. A failure card
// has no reply to keep.
func TestAReplyStaysRecoverableInItsCardOnTheNotificationsTab(t *testing.T) {
	dashboard := priorityDashboard()
	setDecisionCardsForTest(dashboard, []core.DecisionCard{decisionAt("dec_1", "d1", 50)})
	workCompleteForTest(dashboard, "d2", "ep-d2", 20)
	if !dashboard.hasQuickReplyDraft("d2") {
		t.Fatal("d2's card can keep a reply")
	}
	dashboard.SetPriorityTab(PriorityTabNotifications)
	if !dashboard.hasQuickReplyDraft("d2") {
		t.Fatal("the Notifications tab hides the card, not its recoverable reply")
	}
	if dashboard.hasQuickReplyDraft("d1") {
		t.Fatal("a Decision Card is not an ordinary reply target")
	}
	session := runningSession()
	session.ID = "broken"
	session.UpdatedAt = "2099-01-01T00:00:00Z"
	dashboard.state.Mut().Sessions.Insert("broken", session)
	serveAttention(dashboard, []string{"broken"}, core.SessionAttentionFailed)
	projectTestPriority(dashboard)
	dashboard.SetPriorityTab(PriorityTabActivity)
	if dashboard.hasQuickReplyDraft("broken") {
		t.Fatal("a failure card has no reply to keep")
	}
}

// Every card in the stream fills in its own message, not only the active one:
// the next read is for the first card whose message is not here yet, and a
// message read once is kept by where it was read from.
func TestEveryCardInTheStreamReadsItsOwnMessage(t *testing.T) {
	dashboard := publishedDashboard()
	dashboard.ShowPriority()
	seen := map[string]bool{}
	for range 2 {
		request := requireReadRequest(t, dashboard.WantedNotificationMessage())
		seen[request.SessionID] = true
		if request.SessionID == "i1" && !reflect.DeepEqual(request.Source, NotificationReadSource(NotificationReadSourceThrough{Value: 7})) {
			t.Fatalf("i1 read source %#v, want through ordinal 7", request.Source)
		}
		dashboard.SyncNotificationMessageRead(&request, true)
		text := request.SessionID + " update body"
		if !dashboard.NotificationMessageReadFinished(&request, &text) {
			t.Fatal("read did not finish")
		}
	}
	if !seen["q1"] || !seen["i1"] {
		t.Fatalf("reads targeted %v", seen)
	}
	if dashboard.WantedNotificationMessage() != nil {
		t.Fatal("a loaded event is requested again")
	}
	lines := drawn(dashboard, 120, 50)
	for _, want := range []string{"q1 update body", "i1 update body"} {
		if !anyLineContains(lines, want) {
			t.Fatalf("missing %q", want)
		}
	}
	// A missing read is attempted once for each selection, then retried
	// after the selected event changes.
	dashboard.notifications.messages = nil
	dashboard.notifications.messageRead = nil
	deck := dashboard.priorityDeck()
	q1 := slices.IndexFunc(deck, func(entry NotificationEntry) bool {
		return entry.item.SessionID == "q1" && entry.item.Message != nil
	})
	i1 := slices.IndexFunc(deck, func(entry NotificationEntry) bool { return entry.item.SessionID == "i1" })
	if q1 < 0 || i1 < 0 {
		t.Fatal("missing completion events")
	}
	dashboard.focusPriorityCard(deck[q1].key())
	missing := requireReadRequest(t, dashboard.WantedNotificationMessage())
	if missing.SessionID != "q1" {
		t.Fatalf("selected read targets %s", missing.SessionID)
	}
	dashboard.SyncNotificationMessageRead(&missing, true)
	if !dashboard.NotificationMessageReadFinished(&missing, nil) {
		t.Fatal("missing read did not finish")
	}
	other := requireReadRequest(t, dashboard.WantedNotificationMessage())
	if other.SessionID != "i1" {
		t.Fatalf("missing read repeated before other event: %#v", other)
	}
	dashboard.SyncNotificationMessageRead(&other, true)
	otherText := "i1 body"
	if !dashboard.NotificationMessageReadFinished(&other, &otherText) {
		t.Fatal("other read did not finish")
	}
	if dashboard.WantedNotificationMessage() != nil {
		t.Fatal("missing read repeated for the same selection")
	}
	dashboard.focusPriorityCard(deck[i1].key())
	retry := requireReadRequest(t, dashboard.WantedNotificationMessage())
	if retry.SessionID != "q1" {
		t.Fatalf("selection change retried %#v, want q1", retry)
	}
}

// A prose question with no published card keeps the message it was read from,
// so the read is not asked for again and the cards after it fill in, nearest
// the active card first: the window shows those.
func TestAReadFallbackQuestionDoesNotStarveTheCardsAfterIt(t *testing.T) {
	dashboard := notificationsPaneDashboard()
	// An older question at the far end of the stream, above i1.
	oldest := runningSession()
	oldest.ID, oldest.Title, oldest.ACPSessionTitle, oldest.UpdatedAt = "q3", "Oldest question", nil, ""
	dashboard.state.Mut().Sessions.Insert("q3", oldest)
	serveAttention(dashboard, []string{"q3"}, core.SessionAttentionNeedsInput)
	recency, body := uint64(5), "Which approach should we take?"
	(*dashboard.sessionDetails.Mut())["q3"] = &SessionDetail{lastActivityAtMs: &recency, lastAgentMessage: &body}
	dashboard.ShowPriority()
	first, second, third := "first question", "second question", "third question"
	dashboard.SetQuestionMessage("q1", &first, true)
	dashboard.SetQuestionMessage("q2", &second, true)
	dashboard.SetQuestionMessage("q3", &third, true)
	projectTestPriority(dashboard)
	var order []string
	for range 6 {
		request := dashboard.WantedNotificationMessage()
		if request == nil {
			break
		}
		order = append(order, request.SessionID)
		dashboard.SyncNotificationMessageRead(request, true)
		text := request.SessionID + " body"
		if !dashboard.NotificationMessageReadFinished(request, &text) {
			t.Fatalf("the read for %s did not finish", request.SessionID)
		}
	}
	if !slices.Equal(order, []string{"q1", "q2", "q3"}) {
		t.Fatalf("reads in order %q, want the active card, then outward from it", order)
	}
	text := strings.Join(drawn(dashboard, 120, 50), "\n")
	for _, want := range []string{"q1 body", "q2 body"} {
		if !strings.Contains(text, want) {
			t.Fatalf("%q missing:\n%s", want, text)
		}
	}
}

// What an Activity card remembers survives a visit to the Notifications tab, which
// lists only some of the events: the selection and messages already read.
func TestVisitingNotificationsKeepsActivityMessagesAndSelections(t *testing.T) {
	dashboard := publishedDashboard()
	setDecisionCardsForTest(dashboard, []core.DecisionCard{decisionAt("dec_1", "q2", 5)})
	dashboard.ShowPriority()
	dashboard.focus = FocusNotifications
	drawn(dashboard, 120, 60)
	// Select the completed event separately from q1's live form.
	deck := dashboard.priorityDeck()
	index := slices.IndexFunc(deck, func(entry NotificationEntry) bool {
		return entry.item.SessionID == "q1" && entry.item.Message != nil
	})
	if index < 0 {
		t.Fatal("missing q1 completion")
	}
	key := deck[index].key()
	dashboard.focusPriorityCard(key)
	drawn(dashboard, 120, 60)
	request := requireReadRequest(t, dashboard.WantedNotificationMessage())
	dashboard.SyncNotificationMessageRead(&request, true)
	text := "the older message"
	if !dashboard.NotificationMessageReadFinished(&request, &text) {
		t.Fatal("the read finished")
	}

	dashboard.SetPriorityTab(PriorityTabNotifications)
	drawn(dashboard, 120, 60)
	dashboard.WantedNotificationMessage()
	dashboard.SetPriorityTab(PriorityTabActivity)
	lines := drawn(dashboard, 120, 60)
	if !anyLineContains(lines, text) || dashboard.notifications.priority.current().active == nil || *dashboard.notifications.priority.current().active != key {
		t.Fatalf("the message index or its text was lost:\n%s", strings.Join(lines, "\n"))
	}
	if again := dashboard.notificationReadRequest(dashboard.activeNotification()); again != nil {
		t.Fatalf("the message is read again: %#v", again)
	}
}

// waitersDashboard has n waiting questions, waiter 00 the oldest, each with a
// one-line message.
func waitersDashboard(n int) *DashboardState {
	dashboard := dashboardWithSession(runningSession())
	dashboard.state.Mut().Sessions.Clear()
	for index := range n {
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
		cacheNotificationMessage(dashboard, session.ID, 1, message)
	}
	projectTestPriority(dashboard)
	dashboard.ShowPriority()
	dashboard.focus = FocusNotifications
	return dashboard
}

// The keyboard acts on a card the person can see. When the window has left the
// active card, the topmost card in view takes over, and Enter does not confirm
// the option chosen on the card that scrolled away.
func TestScrollingTheActiveCardOffScreenMovesTheKeyboardToACardInView(t *testing.T) {
	dashboard := decisionCardOnlyDashboard()
	setDecisionCardsForTest(dashboard, []core.DecisionCard{
		decisionAt("dec_1", "d1", 40), decisionAt("dec_2", "d2", 35),
		decisionAt("dec_3", "q1", 30), decisionAt("dec_4", "q2", 25),
	})
	dashboard.SetPriorityTab(PriorityTabNotifications)
	dashboard.ShowPriority()
	dashboard.focus = FocusNotifications
	terminal := newRatatuiTestTerminal(100, 40)
	chats := map[string]*chat.ActiveChat{}
	terminal.drawPriority(dashboard, chats)
	requireDashboardAction(t, dashboard.HandleKey(altKey('2')), DashboardActionNone{}, "choosing is not submitting")
	if _, _, chosen := dashboard.selectedDecisionOption(dashboard.decisionCard("dec_1")); !chosen {
		t.Fatal("option 2 was not chosen on dec_1")
	}

	// Focus Confirm, then scroll until the first card is wholly above the window.
	dashboard.HandleKey(key(tea.KeyTab))
	for range 20 {
		dashboard.wheelPriority(-1)
	}
	lines := terminal.drawPriority(dashboard, chats)
	head := activePriorityID(dashboard)
	if head == "dec_1" {
		t.Fatalf("the keyboard stayed on a card that is not in view:\n%s", strings.Join(lines, "\n"))
	}
	deck := dashboard.priorityDeck()
	index := slices.IndexFunc(deck, func(entry NotificationEntry) bool { return entry.decisionID() == head })
	if want := fmt.Sprintf("‹ %d/4 ›", index+1); !strings.Contains(lines[1], want) {
		t.Fatalf("the title says %q, want %s", lines[1], want)
	}
	action := dashboard.HandleKey(key(tea.KeyEnter))
	if _, confirmed := action.(DashboardActionRespondDecision); confirmed {
		t.Fatalf("Enter answered a decision that was scrolled away: %#v", action)
	}
	if _, _, chosen := dashboard.selectedDecisionOption(dashboard.decisionCard("dec_1")); !chosen {
		t.Fatal("the choice on dec_1 was dropped")
	}

	// Within one batch of input, before any frame shows the scroll,
	// trying to confirm must bring the card back without submitting.
	dashboard.focusPriorityCard(priorityCardKey(core.PriorityDecisionItemID("dec_1")))
	dashboard.notifications.priority.current().reveal = true
	terminal.drawPriority(dashboard, chats)
	for range 20 {
		dashboard.wheelPriority(-1)
	}
	action = tabDecisionAction(dashboard, 1)
	if _, confirmed := action.(DashboardActionRespondDecision); confirmed || action != (DashboardActionNone{}) {
		t.Fatalf("Enter in the same batch as the scroll did %#v", action)
	}
	if !dashboard.notifications.priority.current().reveal {
		t.Fatal("the card the keyboard is on was not asked for")
	}
}

// What the person is reading stays where it is when the stream above it grows
// or shrinks: while they read, while a card above resolves, and while they are
// away in a session.
func TestTheWindowHoldsItsCardWhenTheStreamAboveChangesHeight(t *testing.T) {
	const reading = "Question body for waiter 22?"
	rowOf := func(lines []string) int {
		return slices.IndexFunc(lines, func(line string) bool { return strings.Contains(line, reading) })
	}
	dashboard := waitersDashboard(25)
	terminal := newRatatuiTestTerminal(100, 14)
	chats := map[string]*chat.ActiveChat{}
	terminal.drawPriority(dashboard, chats)
	dashboard.scrollNotification(-4)
	lines := terminal.drawPriority(dashboard, chats)
	row := rowOf(lines)
	if row < 0 {
		t.Fatalf("the third card is not at the top after scrolling:\n%s", strings.Join(lines, "\n"))
	}

	// A card above hydrates into several more lines.
	long := strings.Repeat("a longer message line\n", 5) + "end"
	setUpdateBodyForTest(dashboard, "n24", long)
	if got := rowOf(terminal.drawPriority(dashboard, chats)); got != row {
		t.Fatalf("the reading card moved from row %d to %d when a card above grew", row, got)
	}
	// A card above resolves.
	dashboard.state.Mut().Sessions.GetMut("n23").NotificationsIgnored = true
	projectTestPriority(dashboard)
	if got := rowOf(terminal.drawPriority(dashboard, chats)); got != row {
		t.Fatalf("the reading card moved from row %d to %d when a card above resolved", row, got)
	}

	// The same across a trip to a session.
	dashboard.ShowSession()
	dashboard.state.Mut().Sessions.GetMut("n24").NotificationsIgnored = true
	projectTestPriority(dashboard)
	dashboard.ShowPriority()
	dashboard.focus = FocusNotifications
	if got := rowOf(terminal.drawPriority(dashboard, chats)); got < 0 {
		t.Fatalf("the reading card disappeared while away: row %d", got)
	}
}

// When the decision the keyboard is on resolves while the person is reading
// further down, the window stays beside where it was and the keyboard takes
// the card now there; nothing sends it back to the top.
func TestAResolvedDecisionLeavesTheWindowBesideWhereItSat(t *testing.T) {
	cards := func(without string) []core.DecisionCard {
		all := []core.DecisionCard{
			decisionAt("dec_1", "d1", 40), decisionAt("dec_2", "d2", 35),
			decisionAt("dec_3", "q1", 30), decisionAt("dec_4", "q2", 25), decisionAt("dec_5", "i1", 20),
		}
		return slices.DeleteFunc(all, func(card core.DecisionCard) bool { return card.DecisionID == without })
	}
	for _, check := range []struct {
		name   string
		anchor bool
	}{
		{"the active card was in view", false},
		{"the resolved card was the one at the top of the window", true},
	} {
		t.Run(check.name, func(t *testing.T) {
			dashboard := decisionCardOnlyDashboard()
			setDecisionCardsForTest(dashboard, cards(""))
			dashboard.SetPriorityTab(PriorityTabNotifications)
			dashboard.ShowPriority()
			dashboard.focus = FocusNotifications
			terminal := newRatatuiTestTerminal(100, 40)
			chats := map[string]*chat.ActiveChat{}
			state := dashboard.notifications.priority.current()
			if check.anchor {
				terminal.drawPriority(dashboard, chats)
				// The person scrolled to dec_3, which made it the card the
				// keyboard is on.
				dec3 := priorityCardKey(core.PriorityDecisionItemID("dec_3"))
				state.anchor = &priorityScrollAnchor{key: dec3}
				state.active = &dec3
			} else {
				dashboard.focusPriorityCard(priorityCardKey(core.PriorityDecisionItemID("dec_3")))
				state.reveal = true
			}
			lines := terminal.drawPriority(dashboard, chats)
			if !anyLineContains(lines, "Newest question") || anyLineContains(lines, "Decider d1 ·") {
				t.Fatalf("the window is not at the third card:\n%s", strings.Join(lines, "\n"))
			}
			if head := activePriorityID(dashboard); head != "dec_3" && check.anchor == false {
				t.Fatalf("active %q", head)
			}
			before := state.scroll
			if before == 0 {
				t.Fatal("the window did not leave the head of the stream")
			}

			setDecisionCardsForTest(dashboard, cards("dec_3"))
			lines = terminal.drawPriority(dashboard, chats)
			// The keyboard takes the topmost card in view: the one that took
			// the place, or, when the window began in the tail of the card
			// above it, that card.
			head := activePriorityID(dashboard)
			if head != "dec_4" && head != "dec_2" && !(check.anchor && head == "dec_1") {
				t.Fatalf("the keyboard is on %q, before %d after %d, lines:\n%s", head, before, state.scroll, strings.Join(lines, "\n"))
			}
			if !anyLineContains(lines, "Decider d2") || state.scroll == 0 || (check.anchor && state.scroll != before) {
				t.Fatalf("the window went back to the top (scroll %d):\n%s", state.scroll, strings.Join(lines, "\n"))
			}
		})
	}
}

// Skipping always moves on: with every decision deferred, the one deferred
// longest ago leads, so repeated Skips alternate rather than sticking.
func TestSkipAlternatesWhenEveryDecisionIsDeferred(t *testing.T) {
	dashboard := decisionCardOnlyDashboard()
	setDecisionCardsForTest(dashboard, []core.DecisionCard{decisionAt("dec_a", "d1", 40), decisionAt("dec_b", "d2", 35)})
	dashboard.SetPriorityTab(PriorityTabNotifications)
	dashboard.ShowPriority()
	dashboard.focus = FocusNotifications
	for _, want := range []string{"dec_a", "dec_b", "dec_a", "dec_b"} {
		if head := activePriorityID(dashboard); head != want {
			t.Fatalf("head %q, want %q", head, want)
		}
		dashboard.HandleKey(altKey('s'))
	}
}

// inlineFormStream is a Priority stream whose newest card, q1, holds a live
// inline form with the given message, and whose older card, q2, holds another
// below it.
func inlineFormStream(t *testing.T, message string) (*DashboardState, map[string]*chat.ActiveChat, *ratatuiTestTerminal) {
	t.Helper()
	dashboard := priorityDashboard()
	var cards core.SnapshotMap[string, wiretypes.NotificationCard]
	chats := map[string]*chat.ActiveChat{}
	for _, id := range []string{"q1", "q2"} {
		request := booleanQuestion(id, false)
		if id == "q1" {
			request.Message = message
		}
		mutableSessionDetail(dashboard, id).pendingElicitations = []core.ElicitationRequest{request}
		form := wiretypes.CardFormElicitation(&request, 0)
		since := int64(100)
		if id == "q2" {
			since = 50
		}
		cards.Insert(id, wiretypes.NotificationCard{SinceMs: since, Badge: core.NotificationKindNeedsInput, Form: &form})
		chats[id], _ = formChat(id, request)
	}
	setNotificationCardsForTest(dashboard, &cards)
	dashboard.ShowPriority()
	dashboard.focus = FocusNotifications
	terminal := newRatatuiTestTerminal(120, 54)
	terminal.drawCombined(dashboard, chats)
	if dashboard.notifications.formArea == nil {
		t.Fatal("the form is not live")
	}
	return dashboard, chats, terminal
}

// A scroll no frame has drawn yet may have moved the inline form out of sight:
// the form takes no input until a frame settles it, and the loop is told to
// draw first.
func TestAFormTakesNoInputUntilAFrameSettlesAScroll(t *testing.T) {
	dashboard, chats, terminal := inlineFormStream(t, "Choose a path")
	dashboard.scrollNotification(3)
	if !dashboard.NotificationInputNeedsFrame() {
		t.Fatal("a scrolled stream needs a frame before the next input")
	}
	if _, routed := dashboard.HandleNotificationFormEvent(chats, key(tea.KeyEnter)); routed {
		t.Fatal("Enter reached a form the person may have scrolled away from")
	}
	terminal.drawCombined(dashboard, chats)
	if dashboard.NotificationInputNeedsFrame() {
		t.Fatal("the frame did not settle the scroll")
	}
}

// A form scrolls what it holds and no more: a wheel notch it cannot use goes on
// to scroll the Priority stream, so a short Yes/No form does not trap it.
func TestTheWheelPassesAFormThatCannotScrollAndStopsAtTheEndOfOneThatCan(t *testing.T) {
	wheel := func(dashboard *DashboardState, kind tea.MouseButton) (tea.MouseMsg, uv.Position) {
		area := *dashboard.notifications.formArea
		at := uv.Pos(area.Min.X+area.Dx()/2, area.Min.Y+2)
		return mouseAt(tea.MouseWheelMsg{Button: kind}, at), at
	}

	// A short form: nothing to scroll, so the stream gets the notch.
	dashboard, chats, _ := inlineFormStream(t, "Choose a path")
	down, _ := wheel(dashboard, tea.MouseWheelDown)
	if _, routed := dashboard.HandleNotificationFormEvent(chats, down); routed {
		t.Fatal("a short form kept the wheel")
	}
	if owned, ok := dashboard.NotificationFormMouseOwnership(chats, down); !ok || owned {
		t.Fatalf("pointer ownership %v, %v: a short form does not own the wheel", owned, ok)
	}
	before := dashboard.notifications.priority.current().scroll
	dashboard.HandleMouse(down)
	if dashboard.notifications.priority.current().scroll != before+3 {
		t.Fatal("the wheel did not scroll the stream past the form")
	}

	// A form whose message overflows takes the wheel while it can scroll, and
	// lets it go at the end.
	var long []string
	for line := range 120 {
		long = append(long, fmt.Sprintf("message line %d", line))
	}
	dashboard, chats, terminal := inlineFormStream(t, strings.Join(long, "\n"))
	taken := 0
	for range 200 {
		down, _ = wheel(dashboard, tea.MouseWheelDown)
		if _, routed := dashboard.HandleNotificationFormEvent(chats, down); !routed {
			break
		}
		taken++
		terminal.drawCombined(dashboard, chats)
	}
	if taken == 0 || taken == 200 {
		t.Fatalf("the form took %d notches: it should scroll, then let go", taken)
	}
	down, _ = wheel(dashboard, tea.MouseWheelDown)
	if _, routed := dashboard.HandleNotificationFormEvent(chats, down); routed {
		t.Fatal("a form at the end of its message kept the wheel")
	}
	// Going back up, the form takes the notch again.
	up, _ := wheel(dashboard, tea.MouseWheelUp)
	if _, routed := dashboard.HandleNotificationFormEvent(chats, up); !routed {
		t.Fatal("a form scrolled down does not take a wheel up")
	}
}

func TestPinnedInlineQuestionHeadingIsItsOwnSurface(t *testing.T) {
	dashboard, chats, terminal := inlineFormStream(t, "Choose a path")
	dashboard.SetPriorityTab(PriorityTabNotifications)
	lines := terminal.drawCombined(dashboard, chats)
	form := *dashboard.notifications.formArea
	at := point(lines[form.Min.Y:form.Max.Y], "path")
	column, row := form.Min.X+at.X, form.Min.Y+at.Y
	surfaces := dashboard.FrameSurfaces()
	hit := surfaces.SurfaceAt(column, row)
	if hit == nil {
		t.Fatalf("no surface on the pinned heading row:\n%s", strings.Join(lines, "\n"))
	}
	if _, ok := hit.ID.(chat.SurfaceIdNotificationFormHeading); !ok {
		t.Fatalf("pinned heading surface = %#v, want NotificationFormHeading", hit.ID)
	}
	selection := chat.NewSelectionState()
	if dashboard.RouteQuestionPress(&selection, true, mouseAtCell(leftButtonDown, column, row)) == nil {
		t.Fatal("a press on the pinned heading did not route to the question")
	}
	if _, ok := selection.ActiveSurface().(chat.SurfaceIdNotificationFormHeading); !ok {
		t.Fatalf("heading press selected %#v", selection.ActiveSurface())
	}
	dashboard.SettleQuestionPress(&selection, chats)
}

// The stream's text and a live inline form's message are separate selection
// surfaces: beside a live form the neighbouring cards stay selectable and copy
// their own text, and the form's rectangle belongs to the form. Once scrolling
// clips the form, it has no surface and the stream owns everything.
func TestNeighbouringCardsStaySelectableBesideALiveInlineForm(t *testing.T) {
	dashboard, chats, terminal := inlineFormStream(t, "Choose a path")
	lines := terminal.drawCombined(dashboard, chats)
	surfaces := dashboard.FrameSurfaces()

	form := surfaces.Surface(chat.SurfaceIdNotificationFormText(dashboard.notifications.formTextGeneration))
	if form == nil {
		t.Fatal("the live form's message is a surface of its own")
	}
	if hit := surfaces.SurfaceAt(form.Rect.Min.X, form.Rect.Min.Y); hit == nil || hit.ID != form.ID {
		t.Fatalf("inside the form the pointer reaches %#v, not the form's text", hit)
	}
	// The neighbouring card's message belongs to the stream.
	header := point(lines, "? Older question · hel")
	below := uv.Pos(header.X, header.Y+1)
	hit := surfaces.SurfaceAt(below.X, below.Y)
	if hit == nil || hit.ID != chat.SurfaceIdNotificationText(dashboard.notifications.textGeneration) {
		t.Fatalf("the neighbouring card is not the stream's text: %#v", hit)
	}
	if dashboard.NotificationFormSelectionIsCurrent(dashboard.notifications.textGeneration+1000) ||
		!dashboard.NotificationFormSelectionIsCurrent(dashboard.notifications.formTextGeneration) ||
		!dashboard.NotificationSelectionIsCurrent(dashboard.notifications.textGeneration) {
		t.Fatal("each surface is current by its own generation")
	}
	selection := chat.NewSelectionState()
	selection.OnMouseDown(below.X, below.Y, surfaces)
	selection.OnMouseDrag(below.X+11, below.Y, surfaces)
	copied, ok := selection.OnMouseUp(below.X+11, below.Y, surfaces).(chat.SelectionActionCopyRequested)
	generation, isStream := copied.Surface.(chat.SurfaceIdNotificationText)
	if !ok || !isStream {
		t.Fatalf("dragging over the neighbouring card selects %#v", copied.Surface)
	}
	if text, ok := dashboard.NotificationSelectionText(uint64(generation), &copied.Range); !ok || !strings.HasPrefix(text, "Choose a pa") {
		t.Fatalf("copied %q", text)
	}

	// Scrolled until the form is clipped, it is no surface, and the neighbour
	// is still the stream's.
	terminal = newRatatuiTestTerminal(120, 16)
	terminal.drawCombined(dashboard, chats)
	for range 100 {
		dashboard.scrollNotification(-1)
		lines = terminal.drawCombined(dashboard, chats)
		if dashboard.notifications.formArea == nil && anyLineContains(lines, "? Older question · hel") {
			break
		}
	}
	if dashboard.notifications.formArea != nil ||
		dashboard.FrameSurfaces().Surface(chat.SurfaceIdNotificationFormText(dashboard.notifications.formTextGeneration)) != nil {
		t.Fatal("a clipped form still holds a surface")
	}
	header = point(lines, "? Older question · hel")
	below = uv.Pos(header.X, header.Y+1)
	if hit := dashboard.FrameSurfaces().SurfaceAt(below.X, below.Y); hit == nil || hit.ID != chat.SurfaceIdNotificationText(dashboard.notifications.textGeneration) {
		t.Fatalf("the neighbour after the form was clipped: %#v", hit)
	}
}

// sidebarPriorityRows is the Sessions pane's Priority row as drawn: the row
// holding its name, and the row under it.
func sidebarPriorityRows(t *testing.T, dashboard *DashboardState, width int) (first, second string) {
	t.Helper()
	lines := drawn(dashboard, width, 40)
	index := slices.IndexFunc(lines, func(line string) bool { return strings.Contains(line, "Priority") && !strings.Contains(line, "╭") })
	if index < 0 {
		t.Fatalf("no Priority row:\n%s", strings.Join(lines, "\n"))
	}
	return lines[index], lines[index+1]
}

// The band counts cards and previews the first decision.
func TestThePrioritySidebarRowSaysWhatIsNewest(t *testing.T) {
	dashboard := priorityDashboard()
	stopClickClock(dashboard)
	now := dashboard.now().UnixMilli()
	cards := []core.DecisionCard{decisionAt("dec_a", "d1", now-4*60*1000), decisionAt("dec_b", "d1", now-9*60*1000)}
	setDecisionCardsForTest(dashboard, cards)
	// Everything so far has been seen: the Activity tab was open.
	dashboard.SetActivityReadPending(dashboard.activity.activity.HighWaterSeq)
	first, second := sidebarPriorityRows(t, dashboard, 140)
	if !strings.Contains(first, "2 notifications") || strings.Contains(first, "update") || !strings.Contains(second, "4m ago  Which storage backend") {
		t.Fatalf("rows %q and %q", first, second)
	}
	click := func(tab PriorityTab) {
		t.Helper()
		area, ok := dashboard.surfaceForm.ControlArea(SurfaceControlPriority{Kind: priorityControlSidebarTab, Index: int(tab)})
		if !ok {
			t.Fatalf("no control for %v", tab)
		}
		paneControlsClick(dashboard, area.Min)
		if !dashboard.ViewingPriority() || dashboard.PriorityTab() != tab {
			t.Fatalf("click %v: view %v tab %v", tab, dashboard.ViewingPriority(), dashboard.PriorityTab())
		}
	}
	// An unseen decision alone uses the same Activity chip as any update.
	dashboard.ShowSession()
	cards = append(cards, decisionAt("dec_new", "d1", now))
	setDecisionCardsForTest(dashboard, cards)
	first, _ = sidebarPriorityRows(t, dashboard, 140)
	if !strings.Contains(first, "1 update") {
		t.Fatalf("unseen decision: %q", first)
	}
	click(PriorityTabActivity)
	sidebarPriorityRows(t, dashboard, 140) // draws Activity
	acknowledgeDrawnActivityForTest(dashboard)
	first, _ = sidebarPriorityRows(t, dashboard, 140)
	if strings.Contains(first, "update") {
		t.Fatalf("visit did not clear count: %q", first)
	}
	// A fresh decision and an update share one count; the preview opens Notifications.
	dashboard.ShowSession()
	cards = append(cards, decisionAt("dec_later", "d1", now+1))
	setDecisionCardsForTest(dashboard, cards)
	session := runningSession()
	session.ID = "new-update"
	dashboard.state.Mut().Sessions.Insert(session.ID, session)
	serveAttention(dashboard, []string{session.ID}, core.SessionAttentionImportant)
	setActivityAtForTest(dashboard, session.ID, uint64(now+2))
	projectTestPriority(dashboard)
	first, _ = sidebarPriorityRows(t, dashboard, 140)
	if !strings.Contains(first, "4 notifications · 2 updates") {
		t.Fatalf("mixed unseen events: %q", first)
	}
	decisionsArea, ok := dashboard.surfaceForm.ControlArea(SurfaceControlPriority{Kind: priorityControlSidebarTab, Index: int(PriorityTabNotifications)})
	if !ok {
		t.Fatal("no sidebar Notifications count control")
	}
	activityArea, ok := dashboard.surfaceForm.ControlArea(SurfaceControlPriority{Kind: priorityControlSidebarTab, Index: int(PriorityTabActivity)})
	if !ok {
		t.Fatal("no sidebar Activity count control")
	}
	previewArea, ok := dashboard.surfaceForm.ControlArea(SurfaceControlPriority{Kind: priorityControlSidebarPreview, Index: int(PriorityTabNotifications)})
	if !ok {
		t.Fatal("no sidebar Notifications preview control")
	}
	if decisionsArea.Min.Y != activityArea.Min.Y || previewArea.Min.Y <= decisionsArea.Min.Y {
		t.Fatalf("expected Notifications count (%v) on Activity row (%v) above preview (%v)", decisionsArea, activityArea, previewArea)
	}
	// Clicking either the Notifications count or the preview below it opens Notifications.
	click(PriorityTabNotifications)
	dashboard.ShowSession()
	drawn(dashboard, 140, 40)
	click(PriorityTabActivity)
	sidebarPriorityRows(t, dashboard, 140) // draws Activity
	acknowledgeDrawnActivityForTest(dashboard)
	first, _ = sidebarPriorityRows(t, dashboard, 140)
	if strings.Contains(first, "update") {
		t.Fatalf("visited Activity: %q", first)
	}
	// With Activity selected and both rows visible, clicking the Notifications count
	// on row 1 (not just the preview on row 2) switches to Notifications.
	click(PriorityTabNotifications)
	dashboard.SetPriorityTab(PriorityTabActivity)
	drawn(dashboard, 140, 40)
	previewArea, ok = dashboard.surfaceForm.ControlArea(SurfaceControlPriority{Kind: priorityControlSidebarPreview, Index: int(PriorityTabNotifications)})
	if !ok {
		t.Fatal("no sidebar Notifications preview control while viewing Activity")
	}
	paneControlsClick(dashboard, previewArea.Min)
	if !dashboard.ViewingPriority() || dashboard.PriorityTab() != PriorityTabNotifications {
		t.Fatalf("preview click: view %v tab %v", dashboard.ViewingPriority(), dashboard.PriorityTab())
	}
	dashboard.SetPaneSize(SupportPaneSessions, core.PaneSizeMinimized)
	if rows := dashboard.prioritySidebarHeight(); rows != 1 {
		t.Fatalf("minimized rows = %d", rows)
	}
	dashboard.ShowSession()
	cards = append(cards, decisionAt("dec_last", "d1", now+2))
	setDecisionCardsForTest(dashboard, cards)
	buffer := uv.NewBuffer(16, 1)
	renderPriorityRow(chat.NewFrame(buffer), uv.Rect(0, 0, 16, 1), dashboard, false)
	if row := strings.TrimRight(bufferLines(buffer)[0], " "); row != "  Priority  5" {
		t.Fatalf("narrow band %q, want the notification count kept", row)
	}
}

// The band's preview is the card the Notifications deck leads with.
func TestPriorityBandPreviewTie(t *testing.T) {
	// A Decision Card and a question at the same time: the daemon lists the
	// card first, and the band previews what the daemon lists first.
	dashboard, _ := expandedDecisionFixture()
	tie := decisionAt("zz_after_q1", "d1", 0)
	setDecisionCardsForTest(dashboard, []core.DecisionCard{tie})
	deck := dashboard.priorityEntries(PriorityTabNotifications)
	if newest := deck[len(deck)-1]; newest.decision == nil || newest.decision.DecisionID != tie.DecisionID {
		t.Fatalf("deck put %+v first", newest)
	}
	if title, _, ok := dashboard.newestDecisionPreview(); !ok || title != tie.Headline {
		t.Fatalf("preview %q, want the Decision Card's headline %q", title, tie.Headline)
	}
}

// When Sessions is squeezed to a short pane where a project heading plus one
// session row needs both list rows, Priority drops its trailing blank row
// first, then its second detail row, so a clickable session title hitbox stays
// visible. With room to spare, a blank row separates Priority from the project
// lists.
func TestPrioritySidebarCollapsesDetailToKeepASessionRow(t *testing.T) {
	dashboard := decisionFixtureDashboard()
	now := decisionFixtureNow.UnixMilli()
	setDecisionCardsForTest(dashboard, []core.DecisionCard{decisionAt("dec_1", "d1", now-2*60*1000)})
	layout := newSessionsLayout(dashboard, 38)
	for _, tc := range []struct {
		height         int
		wantPriority   int
		wantGap        int
		wantSessionRow bool
	}{
		// 5-row pane (3 interior rows) only has 1 list row after action + 1-row Priority.
		{5, 1, 0, false},
		// 6-row pane (4 interior rows) collapses Priority to 1 row so both the
		// project heading and a clickable session title row fit.
		{6, 1, 0, true},
		// 7 rows: the padding yields but the decision preview stays, beside
		// the project heading and a clickable session title, as before the
		// padding existed.
		{7, 2, 0, true},
		{8, 2, 0, true},
		{9, 3, 0, true},
		{10, 3, 1, true},
	} {
		area := uv.Rect(0, 0, 40, tc.height)
		terminal := newRatatuiTestTerminal(40, tc.height)
		var rendered SessionRowsRendered
		terminal.draw(func(frame *chat.Frame) {
			rendered = renderSessions(frame, area, dashboard, &layout)
		})
		if rendered.priorityRowArea == nil || rendered.priorityRowArea.Dy() != tc.wantPriority {
			t.Fatalf("height %d: Priority area %v, want %d rows", tc.height, rendered.priorityRowArea, tc.wantPriority)
		}
		if len(rendered.projectHeadingAreas) == 0 {
			t.Fatalf("height %d: Sessions pane left zero project headings", tc.height)
		}
		if gap := rendered.projectHeadingAreas[0].Second.Min.Y - rendered.priorityRowArea.Max.Y; gap != tc.wantGap {
			t.Fatalf("height %d: gap between Priority (%v) and heading (%v) = %d, want %d",
				tc.height, rendered.priorityRowArea, rendered.projectHeadingAreas[0].Second, gap, tc.wantGap)
		}
		if tc.wantGap == 1 {
			blankRow := bufferLines(terminal.buffer)[rendered.priorityRowArea.Max.Y]
			if strings.TrimSpace(strings.Trim(blankRow, "│")) != "" {
				t.Fatalf("height %d: expected blank separator row between Priority and project list, got %q", tc.height, blankRow)
			}
		}
		if tc.wantSessionRow && len(rendered.sessionRowAreas) == 0 {
			t.Fatalf("height %d: Sessions pane left zero clickable session row hitboxes", tc.height)
		}
		if !tc.wantSessionRow && len(rendered.sessionRowAreas) == 0 && len(rendered.projectHeadingAreas) == 0 {
			t.Fatalf("height %d: Sessions pane left zero list rows below Priority", tc.height)
		}
	}
	// Combined layout: when Workspaces can spare a row above paneMinimum,
	// sessionsFloor reserves the Priority preview and its
	// trailing blank row render alongside the project heading and a clickable session row.
	dashboard.ShowSession()
	terminal := newRatatuiTestTerminal(120, 22)
	dashboard.SetPaneSize(SupportPaneTargets, core.PaneSizeStandard)
	terminal.drawCombined(dashboard, nil)
	if dashboard.paneAreas == nil || dashboard.priorityRowArea == nil {
		t.Fatal("combined layout did not record pane areas")
	}
	if dashboard.paneAreas[0].Dy() >= 9 && dashboard.priorityRowArea.Dy() != 3 {
		t.Fatalf("Sessions got %d rows but Priority collapsed to %d", dashboard.paneAreas[0].Dy(), dashboard.priorityRowArea.Dy())
	}
	if len(dashboard.sessionRowAreas) == 0 || len(dashboard.projectHeadingAreas) == 0 {
		t.Fatal("combined layout left zero clickable session hitboxes")
	}
	if gap := dashboard.projectHeadingAreas[0].Second.Min.Y - dashboard.priorityRowArea.Max.Y; gap != 1 {
		t.Fatalf("combined layout gap between Priority and heading = %d, want 1", gap)
	}
	// Clicking the blank spacer row does not activate Priority or collapse the project.
	paneControlsClick(dashboard, uv.Pos(dashboard.priorityRowArea.Min.X+2, dashboard.priorityRowArea.Max.Y))
	if dashboard.ViewingPriority() {
		t.Fatal("clicking the blank spacer row opened Priority")
	}
	// Side-by-side: the optional blank Priority spacer yields before hiding a
	// second row of workspace tabs, and appears as soon as another row fits.
	wsDash := dashboardWithSession(runningSession())
	wsDash.workspaceOrder = []string{core.DefaultWorkspaceID, "alpha-workspace", "beta-workspace", "gamma-workspace"}
	wsDash.SetPaneSize(SupportPaneTargets, core.PaneSizeStandard)
	wsDash.SetPaneSize(SupportPaneQuota, core.PaneSizeStandard)
	// At width 95, Targets and Profiles are full-width below the conversation.
	// Find the exact terminal height where the sidebar gets 10 rows (4 for two
	// workspace tab rows + 6 for Sessions without the spacer), and verify height+1
	// keeps both workspace tab rows while adding the 1-row Priority spacer.
	tightHeight := 0
	for h := 14; h <= 30; h++ {
		out := strings.Join(drawn(wsDash, 95, h), "\n")
		if strings.Contains(out, "Terminal too small") || wsDash.workspacePaneArea == nil || wsDash.paneAreas == nil {
			continue
		}
		if wsDash.workspacePaneArea.Dy()+wsDash.paneAreas[0].Dy() == 10 {
			tightHeight = h
			break
		}
	}
	if tightHeight == 0 {
		t.Fatal("could not find a 95-column frame with a 10-row sidebar")
	}
	wsTight := strings.Join(drawn(wsDash, 95, tightHeight), "\n")
	if wsDash.workspacePaneArea == nil || wsDash.paneAreas == nil || wsDash.priorityRowArea == nil {
		t.Fatalf("side-by-side workspace test missing areas:\n%s", wsTight)
	}
	if got := wsDash.workspacePaneArea.Dy(); got != 4 {
		t.Fatalf("optional Priority spacer stole a workspace row at 95x%d: workspace height = %d, want 4:\n%s", tightHeight, got, wsTight)
	}
	if len(wsDash.sessionRowAreas) == 0 {
		t.Fatalf("side-by-side workspace test left no clickable session:\n%s", wsTight)
	}
	roomHeight := 0
	for h := tightHeight + 1; h <= 30; h++ {
		out := strings.Join(drawn(wsDash, 95, h), "\n")
		if strings.Contains(out, "Terminal too small") || wsDash.workspacePaneArea == nil || wsDash.paneAreas == nil {
			continue
		}
		if wsDash.workspacePaneArea.Dy()+wsDash.paneAreas[0].Dy() >= 13 {
			roomHeight = h
			break
		}
	}
	if roomHeight == 0 {
		t.Fatal("could not find a 95-column frame with a 13-row sidebar")
	}
	wsRoom := strings.Join(drawn(wsDash, 95, roomHeight), "\n")
	if wsDash.workspacePaneArea.Dy() != 4 {
		t.Fatalf("side-by-side workspace test shrank workspaces at 95x%d: %d\n%s", roomHeight, wsDash.workspacePaneArea.Dy(), wsRoom)
	}
	if gap := wsDash.projectHeadingAreas[0].Second.Min.Y - wsDash.priorityRowArea.Max.Y; gap != 1 {
		t.Fatalf("side-by-side workspace test at 95x%d gap = %d, want 1:\n%s", roomHeight, gap, wsRoom)
	}
	// Narrow 18-cell Priority row keeps a bare numeric count instead of dropping it.
	narrow := newRatatuiTestTerminal(18, 1)
	narrow.draw(func(frame *chat.Frame) {
		renderPriorityRow(frame, uv.Rect(0, 0, 18, 1), dashboard, false)
	})
	// The narrow form keeps the total unseen count.
	if line := bufferLines(narrow.buffer)[0]; !strings.Contains(line, "Priority") || !strings.Contains(line, "5") {
		t.Fatalf("narrow Priority row dropped count: %q", line)
	}
	// At narrow width right on the stacked hard minimum (without the optional
	// Priority gap), the dashboard still renders instead of "Terminal too small".
	stacked := dashboardWithSession(runningSession())
	stacked.SetPaneSize(SupportPaneTargets, core.PaneSizeMinimized)
	stacked.SetPaneSize(SupportPaneQuota, core.PaneSizeMinimized)
	// Hard minimum: Sessions compact (3 session rows + actions + Priority + 2 borders = 7)
	// + Workspaces minimum (3) + transcript (3) + prompt (3) + Targets (1) + Quota (1) + footer (1) = 19.
	// The blank Priority spacer must yield so the compact session's status line stays visible.
	stackedOut := strings.Join(drawn(stacked, 60, 19), "\n")
	if strings.Contains(stackedOut, "Terminal too small") {
		t.Fatalf("optional Priority gap broke stacked hard minimum:\n%s", stackedOut)
	}
	if !strings.Contains(stackedOut, "ACP pretty name") || !strings.Contains(stackedOut, "Idle  podman  codex-1") {
		t.Fatalf("Priority gap clipped compact session status line at 60x19 stacked minimum:\n%s", stackedOut)
	}
	// With two compact sessions in the same project, the stacked minimum reserves
	// four list rows (project heading, first session title+status, second session
	// clickable title). The optional spacer must yield so the second session stays
	// visible and clickable, and appear once one more row is available.
	first := runningSession()
	first.UpdatedAt = "2026-08-09T01:00:00Z"
	second := runningSession()
	second.ID = "sess-2"
	secondTitle := "Second stacked session"
	second.Title = secondTitle
	second.ACPSessionTitle = &secondTitle
	second.UpdatedAt = "2026-08-09T00:59:00Z"
	twoState := core.StateState{Version: core.StateVersion}
	twoState.EnvironmentOwners.Insert(first.ID, first.ID)
	twoState.EnvironmentOwners.Insert(second.ID, second.ID)
	twoState.Sessions.Insert(first.ID, first)
	twoState.Sessions.Insert(second.ID, second)
	stackedTwo := NewDashboardState(config(), twoState, map[string]wiretypes.ProfileQuota{})
	publishFixtureVerdicts(stackedTwo)
	serveAttention(stackedTwo, []string{first.ID, second.ID}, core.SessionAttentionIdle)
	stackedTwo.SetPaneSize(SupportPaneTargets, core.PaneSizeMinimized)
	stackedTwo.SetPaneSize(SupportPaneQuota, core.PaneSizeMinimized)
	stackedTwoMin := strings.Join(drawn(stackedTwo, 60, 20), "\n")
	if strings.Contains(stackedTwoMin, "Terminal too small") {
		t.Fatalf("two-session stacked minimum broke:\n%s", stackedTwoMin)
	}
	if !strings.Contains(stackedTwoMin, "ACP pretty name") || !strings.Contains(stackedTwoMin, "Idle  podman") || !strings.Contains(stackedTwoMin, "Second stacked session") {
		t.Fatalf("Priority gap clipped second compact session at 60x20 stacked minimum:\n%s", stackedTwoMin)
	}
	if len(stackedTwo.sessionRowAreas) < 2 {
		t.Fatalf("60x20 stacked minimum left %d clickable session hitboxes, want at least 2", len(stackedTwo.sessionRowAreas))
	}
	// Minimized and stacked Sessions omit the optional blank Priority spacer
	// altogether, keeping compact rows intact across stacked minimums and tall
	// frames alike.
	stackedTwoRoom := strings.Join(drawn(stackedTwo, 60, 30), "\n")
	if !strings.Contains(stackedTwoRoom, "Second stacked session") {
		t.Fatalf("60x30 stacked layout lost second compact session:\n%s", stackedTwoRoom)
	}
	if stackedTwo.priorityRowArea == nil || len(stackedTwo.projectHeadingAreas) == 0 {
		t.Fatal("60x30 stacked layout missing Priority or project heading areas")
	}
	if gap := stackedTwo.projectHeadingAreas[0].Second.Min.Y - stackedTwo.priorityRowArea.Max.Y; gap != 0 {
		t.Fatalf("60x30 stacked layout drew Priority spacer in minimized Sessions: gap = %d, want 0", gap)
	}
	minWide := dashboardWithSession(runningSession())
	minWide.SetPaneSize(SupportPaneSessions, core.PaneSizeMinimized)
	drawn(minWide, 120, 30)
	if minWide.priorityRowArea == nil || len(minWide.projectHeadingAreas) == 0 {
		t.Fatal("minimized wide sidebar missing Priority or project heading areas")
	}
	if gap := minWide.projectHeadingAreas[0].Second.Min.Y - minWide.priorityRowArea.Max.Y; gap != 0 {
		t.Fatalf("minimized wide sidebar drew Priority spacer: gap = %d, want 0", gap)
	}
	// Empty-state instructions keep all their lines before the optional gap is drawn:
	// a 6-row empty Sessions pane shows both "No sessions yet" and its guidance.
	empty := NewDashboardState(config(), core.NewStateState(), map[string]wiretypes.ProfileQuota{})
	emptyLayout := newSessionsLayout(empty, 38)
	emptyTerm := newRatatuiTestTerminal(40, 6)
	emptyTerm.draw(func(frame *chat.Frame) {
		renderSessions(frame, uv.Rect(0, 0, 40, 6), empty, &emptyLayout)
	})
	if out := strings.Join(bufferLines(emptyTerm.buffer), "\n"); !strings.Contains(out, "No sessions yet") || !strings.Contains(out, "Create new work or open a session.") {
		t.Fatalf("6-row empty Sessions pane clipped instructions:\n%s", out)
	}
	// A narrow filtered empty Sessions pane keeps the wrapped "Esc clears the filter" line.
	filtered := NewDashboardState(config(), core.NewStateState(), map[string]wiretypes.ProfileQuota{})
	filtered.sessionsFilter.Set(&SessionsFilter{Query: chat.TextInputFromValue("needle")})
	filteredLayout := newSessionsLayout(filtered, 18)
	filteredTerm := newRatatuiTestTerminal(20, 7)
	filteredTerm.draw(func(frame *chat.Frame) {
		renderSessions(frame, uv.Rect(0, 0, 20, 7), filtered, &filteredLayout)
	})
	if out := strings.Join(bufferLines(filteredTerm.buffer), "\n"); !strings.Contains(out, "Esc clears the") || !strings.Contains(out, "filter") {
		t.Fatalf("narrow filtered Sessions pane clipped clear-filter instruction:\n%s", out)
	}
}

// Activity separates cards with whitespace instead of horizontal rules, and
// chains adjacent cards from the same session together without repeating the
// session title.
func TestPriorityActivityChainsAdjacentSameSessionCardsWithoutHR(t *testing.T) {
	dashboard := decisionFixtureDashboard()
	now := decisionFixtureNow.UnixMilli()
	first := decisionAt("dec_1", "d1", now-3000)
	first.Headline = "First cache decision"
	second := decisionAt("dec_2", "d1", now-2000)
	second.Headline = "Second cache decision"
	other := decisionAt("dec_3", "d2", now-4000)
	other.Headline = "Billing decision"
	setDecisionCardsForTest(dashboard, []core.DecisionCard{first, second, other})
	dashboard.ShowPriority()
	dashboard.SetPriorityTab(PriorityTabActivity)
	dashboard.focus = FocusNotifications
	lines := drawn(dashboard, 120, 90)
	for _, label := range []string{"First cache decision", "Second cache decision", "Billing decision"} {
		if !anyLineContains(lines, label) {
			t.Fatalf("missing %q:\n%s", label, strings.Join(lines, "\n"))
		}
	}
	area := *dashboard.notificationsArea
	for row := area.Min.Y + 1; row < area.Max.Y-1; row++ {
		runes := []rune(lines[row])
		inner := string(runes[min(area.Min.X+1, len(runes)):min(area.Max.X-1, len(runes))])
		if strings.Contains(inner, strings.Repeat("─", 20)) {
			t.Fatalf("unexpected horizontal rule: %q", inner)
		}
	}
	paneControlsClick(dashboard, point(lines, "Second cache decision"))
	if active := dashboard.priorityDeck()[dashboard.priorityActiveIndex(dashboard.priorityDeck())]; active.decisionID() != "dec_2" {
		t.Fatalf("clicking chained decision selected %q", active.decisionID())
	}
	dashboard.SetPriorityTab(PriorityTabNotifications)
	lines = drawn(dashboard, 120, 90)
	area = *dashboard.notificationsArea
	groupRow := -1
	for row := area.Min.Y + 1; row < area.Max.Y-1; row++ {
		runes := []rune(lines[row])
		inner := string(runes[min(area.Min.X+1, len(runes)):min(area.Max.X-1, len(runes))])
		if strings.Contains(inner, strings.Repeat("─", 20)) {
			t.Fatalf("unexpected Decisions rule: %q", inner)
		}
		if strings.Contains(inner, "Migrate the cache · hel (2)") {
			groupRow = row
		}
	}
	if groupRow <= area.Min.Y+1 {
		t.Fatalf("missing Decisions group header:\n%s", strings.Join(lines, "\n"))
	}
	runes := []rune(lines[groupRow-1])
	if separator := string(runes[min(area.Min.X+1, len(runes)):min(area.Max.X-1, len(runes))]); strings.TrimSpace(separator) != "" {
		t.Fatalf("expected whitespace between Decisions groups: %q", separator)
	}
}

// The counts come from the same projections as the deck, so they equal its
// length for every tab across every kind of card and every way one is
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
	muted := decisionAt("dec_muted", "d2", 60)
	muted.HiddenInPriority = true
	setDecisionCardsForTest(dashboard, []core.DecisionCard{decisionAt("dec_plain", "d1", 70), muted, checkin, decisionAt("dec_orphan", "nowhere", 50)})
	all, decisions := dashboard.priorityCounts()
	if want := len(dashboard.priorityEntries(PriorityTabActivity)); all != want {
		t.Fatalf("all %d, the deck has %d: %q", all, want, entryIDs(dashboard))
	}
	if want := len(dashboard.priorityEntries(PriorityTabNotifications)); decisions != want {
		t.Fatalf("decisions %d, the deck has %d", decisions, want)
	}
	// Two decisions (including the muted session's check-in), q1's form,
	// two completions, two failures and one unreachable session. The pending
	// read leaves its failure visible. The muted failure and orphan stay hidden.
	if all != 8 || decisions != 3 {
		t.Fatalf("counts %d and %d: %q", all, decisions, entryIDs(dashboard))
	}
	newRatatuiTestTerminal(120, 30).drawPriority(dashboard, nil)
	acknowledgeDrawnActivityForTest(dashboard)
	if dashboard.PriorityWaiting() != 0 {
		t.Fatal("live Activity has unseen events")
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

func TestActivityDropsTriageChromeWhileNotificationsKeepsDismiss(t *testing.T) {
	dashboard := publishedDashboard()
	dashboard.ShowPriority()
	dashboard.focus = FocusNotifications
	dashboard.SetPriorityTab(PriorityTabActivity)
	lines := drawn(dashboard, 120, 40)
	rendered := strings.Join(lines, "\n")
	if strings.Contains(rendered, "Clear & Next") || strings.Contains(rendered, "Ignore Session") {
		t.Fatalf("ordinary Activity cards must not render inbox triage buttons:\n%s", rendered)
	}
	if !strings.Contains(rendered, "Go to Session") {
		t.Fatalf("ordinary Activity cards must keep Go to Session:\n%s", rendered)
	}
	if avail := spec(CommandIdNotificationClear).available(dashboard); avail != Availability(AvailabilityHidden{}) {
		t.Fatalf("CommandIdNotificationClear on ordinary card = %#v, want Hidden", avail)
	}
	if avail := spec(CommandIdNotificationIgnoreSession).available(dashboard); avail != Availability(AvailabilityHidden{}) {
		t.Fatalf("CommandIdNotificationIgnoreSession = %#v, want Hidden", avail)
	}

	// Decision Cards keep Dismiss; review check-ins do not.
	plain := decisionAt("dec_plain", "q1", 200)
	checkin := reviewCheckinCard()
	checkin.SessionID = "i1"
	checkin.CreatedAtMs = 150
	setDecisionCardsForTest(dashboard, []core.DecisionCard{plain, checkin})
	dashboard.SetPriorityTab(PriorityTabNotifications)
	decLines := drawn(dashboard, 120, 50)
	decRendered := strings.Join(decLines, "\n")
	if !strings.Contains(decRendered, "Dismiss") {
		t.Fatalf("Decision Card must keep Dismiss button:\n%s", decRendered)
	}
	if avail := spec(CommandIdNotificationClear).available(dashboard); avail != Availability(AvailabilityReady{}) {
		t.Fatalf("CommandIdNotificationClear on plain Decision Card = %#v, want Ready", avail)
	}
}

func TestVanillaElicitationInNotificationsTabAndRequestScopedSkip(t *testing.T) {
	dashboard := publishedDashboard()
	// Add a Decision Card on q1 at the same timestamp as q1's elicitation (60ms)
	// plus a second elicitation on i1 so grouping, tie-breaking, and Skip are exercised.
	cards := *dashboard.notificationCards
	q1Card := *cards.GetShared("q1")
	q1Card.Entries = []core.NotificationStackEntry{{
		CompletedOrdinal: 1,
		CompletedAtMs:    50,
		Kind:             core.NotificationKindNeedsInput,
		Message:          core.EntryMessageNone{},
	}}
	q1Card.Form = &wiretypes.CardForm{
		Source:     wiretypes.CardFormSourceElicitation,
		RequestID:  "req-1",
		RaisedAtMs: 60,
		Message:    "Choose deployment target",
	}
	cards.Insert("q1", q1Card)
	i1Card := *cards.GetShared("i1")
	i1Card.Badge = core.NotificationKindNeedsInput
	i1Card.Form = &wiretypes.CardForm{
		Source:     wiretypes.CardFormSourceElicitation,
		RequestID:  "req-i1",
		RaisedAtMs: 40,
		Message:    "Approve migration",
	}
	cards.Insert("i1", i1Card)
	setNotificationCardsForTest(dashboard, &cards)
	setDecisionCardsForTest(dashboard, []core.DecisionCard{decisionAt("dec_q1", "q1", 60)})

	// Select q1's prose event, then verify Decisions shows the form independently.
	dashboard.ShowPriority()
	dashboard.focus = FocusNotifications
	dashboard.SetPriorityTab(PriorityTabActivity)
	actDeck := dashboard.priorityEntries(PriorityTabActivity)
	var q1Entry *NotificationEntry
	for i := range actDeck {
		if actDeck[i].item.SessionID == "q1" && actDeck[i].item.Kind == core.PriorityKindUpdate {
			q1Entry = &actDeck[i]
			break
		}
	}
	if q1Entry == nil {
		t.Fatal("expected q1 elicitation entry in Activity")
	}
	dashboard.focusPriorityCard(q1Entry.key())

	// Switch to Notifications: q1's Decision Card + q1's elicitation + i1's elicitation = 3.
	dashboard.SetPriorityTab(PriorityTabNotifications)
	decDeck := dashboard.priorityEntries(PriorityTabNotifications)
	if len(decDeck) != 3 {
		t.Fatalf("Notifications deck len = %d, want 3", len(decDeck))
	}
	// Decision Card precedes elicitation on equal recency (60ms) in both deck and sidebar summary.
	if decDeck[2].decision == nil || decDeck[2].decision.DecisionID != "dec_q1" {
		t.Fatalf("expected Decision Card first on tie, got %+v", decDeck[2])
	}
	if decDeck[1].item.SessionID != "q1" || decDeck[1].decision != nil {
		t.Fatalf("expected q1 elicitation grouped second, got %+v", decDeck[1])
	}
	decLines := strings.Join(drawn(dashboard, 120, 60), "\n")
	if strings.Contains(decLines, "1 of 2") || strings.Contains(decLines, "2 of 2") {
		t.Fatalf("Decisions elicitation card must not render stack navigation:\n%s", decLines)
	}
	if !strings.Contains(decLines, "QUESTION") {
		t.Fatalf("Decisions card has no question badge:\n%s", decLines)
	}
	if !strings.Contains(decLines, "Choose deployment target") {
		t.Fatalf("Decisions elicitation card must show elicitation message:\n%s", decLines)
	}

	// Switching back to Activity preserves its selected event.
	dashboard.SetPriorityTab(PriorityTabActivity)
	if active := dashboard.notifications.priority.current().active; active == nil || *active != q1Entry.key() {
		t.Fatalf("Activity did not retain its selected event: %v", active)
	}

	// A newer unrelated stack completion on q1 (at 500ms) must NOT move q1's
	// older elicitation (raised at 60ms) ahead of a newer Decision Card (at 200ms)
	// in the Decisions tab or in the sidebar preview.
	q1WithNewerCompletion := *cards.GetShared("q1")
	q1WithNewerCompletion.Entries = append(slices.Clone(q1WithNewerCompletion.Entries), core.NotificationStackEntry{
		CompletedOrdinal: 9,
		CompletedAtMs:    500,
		Kind:             core.NotificationKindImportant,
		Message:          core.EntryMessageNone{},
	})
	cards.Insert("q1", q1WithNewerCompletion)
	setNotificationCardsForTest(dashboard, &cards)
	setDecisionCardsForTest(dashboard, []core.DecisionCard{decisionAt("dec_i1_new", "i1", 200)})
	decByFormTime := dashboard.priorityEntries(PriorityTabNotifications)
	if len(decByFormTime) != 3 || decByFormTime[2].item.SessionID != "i1" || decByFormTime[2].decision == nil || decByFormTime[2].decision.DecisionID != "dec_i1_new" {
		t.Fatalf("Decisions order with newer stack completion = %+v, want i1 dec_i1_new (200ms) ahead of q1 elicitation (60ms)", decByFormTime)
	}
	// Restore q1's original card before testing Skip.
	cards.Insert("q1", q1Card)
	setNotificationCardsForTest(dashboard, &cards)

	// Skip defers q1's req-1 specifically; replacing it with req-2 clears the skip.
	dashboard.SetPriorityTab(PriorityTabNotifications)
	setDecisionCardsForTest(dashboard, nil)
	drawn(dashboard, 120, 40)
	if _, ok := dashboard.DispatchCommand(CommandIdNotificationSkip).(DashboardActionNotificationSkip); !ok {
		t.Fatal("expected DashboardActionNotificationSkip on Decisions elicitation")
	}
	afterSkip := dashboard.priorityEntries(PriorityTabNotifications)
	if len(afterSkip) != 2 || afterSkip[1].item.SessionID != "i1" || afterSkip[0].item.SessionID != "q1" {
		t.Fatalf("after skipping q1 req-1, order = %v, want [i1 q1]", afterSkip)
	}
	q1Card.Form = &wiretypes.CardForm{
		Source:     wiretypes.CardFormSourceElicitation,
		RequestID:  "req-2",
		RaisedAtMs: 80,
		Message:    "New question",
	}
	cards.Insert("q1", q1Card)

	setNotificationCardsForTest(dashboard, &cards)
	afterNewReq := dashboard.priorityEntries(PriorityTabNotifications)
	if len(afterNewReq) != 2 || afterNewReq[1].item.SessionID != "q1" {
		t.Fatalf("after new request_id req-2, q1 must not stay skipped: %v", afterNewReq)
	}
}

func TestSubagentVirtualWorkspaceHidesPriorityRow(t *testing.T) {
	parent := runningSession()
	parent.ID = "parent-1"
	parent.Title = "Parent session"
	parent.ACPSessionTitle = nil
	child := runningSession()
	child.ID = "child-1"
	child.Title = "Worker child"
	child.ACPSessionTitle = nil
	dashboard := dashboardWithSession(parent)
	dashboard.state.Mut().Sessions.Insert(child.ID, child)
	dashboard.state.Mut().Subagents.Insert(child.ID, core.SubagentMetadata{
		ChildSessionID:  child.ID,
		ParentSessionID: parent.ID,
		Kind:            core.SubagentKindWorker,
		TaskName:        "worker",
		ProfileID:       child.LastProfile,
		RequestKey:      "req-child",
		CreatedAt:       child.CreatedAt,
	})
	serveAttention(dashboard, []string{parent.ID}, core.SessionAttentionNeedsInput)

	dashboard.ShowPriority()
	if !dashboard.ViewingPriority() || dashboard.prioritySidebarHeight() == 0 {
		t.Fatalf("top-level workspace must show Priority")
	}

	dashboard.openChildWorkspace(parent.ID, core.SubagentKindWorker)
	if dashboard.ViewingPriority() {
		t.Fatal("entering a subagent virtual workspace must leave Priority view")
	}
	if rows := dashboard.prioritySidebarHeight(); rows != 0 {
		t.Fatalf("child workspace prioritySidebarHeight = %d, want 0", rows)
	}
	lines := drawn(dashboard, 120, 30)
	if dashboard.priorityRowArea != nil {
		t.Fatalf("child workspace rendered priorityRowArea = %v, want nil", dashboard.priorityRowArea)
	}
	for _, line := range lines {
		if strings.Contains(line, "Priority") {
			t.Fatalf("child workspace sidebar must not render Priority row:\n%s", strings.Join(lines, "\n"))
		}
	}

	// Arrow Up / Home inside Sessions stays on child-1 and never enters Priority.
	dashboard.FocusSessions()
	dashboard.HandleEventResult(tea.KeyPressMsg{Code: tea.KeyUp})
	dashboard.HandleEventResult(tea.KeyPressMsg{Code: tea.KeyHome})
	if dashboard.ViewingPriority() {
		t.Fatal("Up/Home in child workspace Sessions must not open Priority")
	}
}

func TestPriorityLayoutAndTextCachesInvalidateOnChanges(t *testing.T) {
	dashboard := priorityDashboard()
	card := decisionAt("dec_cache", "d1", 100)
	card.ContextQA = []core.DecisionQA{{ID: "q1", Question: "Why?", Answer: "Because."}}
	setDecisionCardsForTest(dashboard, []core.DecisionCard{card})
	dashboard.ShowPriority()
	dashboard.SetPriorityTab(PriorityTabActivity)

	inputs := func() cardInputs {
		entry := dashboard.decisionEntry(&card)
		return newStreamContext(dashboard, 60, true).decisionInputs(&entry)
	}
	first := layoutCard(nil, inputs())
	if layoutCard(first, inputs()) != first {
		t.Fatal("an unchanged card must reuse its layout")
	}
	chat.WithSymbols(core.SymbolSetAscii, func() {
		if layoutCard(first, inputs()) == first {
			t.Fatal("changing symbol set must lay the card out again")
		}
	})

	// Scrolling Priority keeps textGeneration stable (no rebuild of selectable text).
	drawn(dashboard, 100, 14)
	gen1 := dashboard.notifications.textGeneration
	dashboard.scrollNotification(2)
	drawn(dashboard, 100, 14)
	if dashboard.notifications.textGeneration != gen1 {
		t.Fatalf("scrolling Priority rebuilt selectable text: gen %d -> %d", gen1, dashboard.notifications.textGeneration)
	}
}

func TestNotificationsInlineFormBindsToPublishedRequestID(t *testing.T) {
	dashboard := priorityDashboard()
	reqFirst := booleanQuestion("req-first", false)
	reqFirst.Message = "First older question"
	reqSecond := booleanQuestion("req-second", false)
	reqSecond.Message = "Second published question"

	// Warm chat receives BOTH pending requests; ActiveChat opens req-first by default.
	activeChat, _ := formChatRequests("q1", reqFirst, reqSecond)
	if msg, ok := activeChat.ElicitationMessageText(); !ok || !strings.Contains(msg, "First older question") {
		t.Fatalf("expected chat to start on req-first, got %q (%v)", msg, ok)
	}

	// Daemon publishes the newest request (req-second) in notification_card.Form.
	formSecond := wiretypes.CardFormElicitation(&reqSecond, 200)
	var cards core.SnapshotMap[string, wiretypes.NotificationCard]
	cards.Insert("q1", wiretypes.NotificationCard{
		SinceMs: 100,
		Badge:   core.NotificationKindNeedsInput,
		Form:    &formSecond,
	})
	setNotificationCardsForTest(dashboard, &cards)
	dashboard.ShowPriority()
	dashboard.SetPriorityTab(PriorityTabNotifications)
	dashboard.focus = FocusNotifications

	chats := map[string]*chat.ActiveChat{"q1": activeChat}
	terminal := newRatatuiTestTerminal(120, 44)
	lines := terminal.drawCombined(dashboard, chats)
	if dashboard.notifications.formArea == nil {
		t.Fatal("expected inline form to render for matching published request")
	}
	if msg, ok := activeChat.ElicitationMessageText(); !ok || !strings.Contains(msg, "Second published question") {
		t.Fatalf("Decisions inline form did not switch to published request: got %q (%v)", msg, ok)
	}
	if !anyLineContains(lines, "Second published question") || anyLineContains(lines, "First older question") {
		t.Fatalf("expected only published request inline:\n%s", strings.Join(lines, "\n"))
	}

	// When the daemon publishes a request ID not yet present in the chat,
	// do not draw the mismatched open form inline.
	reqThird := booleanQuestion("req-third", false)
	reqThird.Message = "Unseen third question"
	formThird := wiretypes.CardFormElicitation(&reqThird, 300)
	cards.Insert("q1", wiretypes.NotificationCard{
		SinceMs: 100,
		Badge:   core.NotificationKindNeedsInput,
		Form:    &formThird,
	})
	setNotificationCardsForTest(dashboard, &cards)
	lines = terminal.drawCombined(dashboard, chats)
	if dashboard.notifications.formArea != nil {
		t.Fatal("mismatched open form must not claim inline formArea")
	}
	if !anyLineContains(lines, "Waiting for the session's form update") {
		t.Fatalf("expected waiting hint for unseen published request:\n%s", strings.Join(lines, "\n"))
	}

	// Submitting an answer closes the dialog while the answer is in flight;
	// redrawing Priority must NOT reopen the dialog from pendingElicitations.
	submitChat, _ := formChat("q1", reqSecond)
	cards.Insert("q1", wiretypes.NotificationCard{
		SinceMs: 100,
		Badge:   core.NotificationKindNeedsInput,
		Form:    &formSecond,
	})
	setNotificationCardsForTest(dashboard, &cards)
	submitChats := map[string]*chat.ActiveChat{"q1": submitChat}
	terminal.drawCombined(dashboard, submitChats)
	if dashboard.notifications.formArea == nil {
		t.Fatal("expected inline form live before submit")
	}
	if _, routed := dashboard.HandleNotificationFormEvent(submitChats, key(tea.KeyEnter)); !routed {
		t.Fatal("expected Enter to submit inline form")
	}
	if submitChat.HasElicitation() {
		t.Fatal("submitting inline form must close dialog while answer is in flight")
	}
	// Redrawing while the answer operation is still in flight keeps it closed.
	terminal.drawCombined(dashboard, submitChats)
	if submitChat.HasElicitation() || dashboard.notifications.formArea != nil {
		t.Fatal("in-flight primary elicitation answer must not reopen the dialog on redraw")
	}

	// Daemon-prefixed reviewer permission IDs (`review.<role>.<inner>`) match
	// the reviewer child's own raw pending request ID (`<inner>`).
	reviewerPerm := booleanQuestion("perm-raw", false)
	reviewerPerm.Message = "Allow reviewer command?"
	reviewerChat, _ := formChat("q1", reviewerPerm)
	prefixed := reviewerPerm
	prefixed.ID = "review.q1." + reviewerPerm.ID
	formReviewer := wiretypes.CardFormElicitation(&prefixed, 400)
	cards.Insert("q1", wiretypes.NotificationCard{
		SinceMs: 100,
		Badge:   core.NotificationKindNeedsInput,
		Form:    &formReviewer,
	})
	setNotificationCardsForTest(dashboard, &cards)
	reviewerChats := map[string]*chat.ActiveChat{"q1": reviewerChat}
	lines = terminal.drawCombined(dashboard, reviewerChats)
	if dashboard.notifications.formArea == nil {
		t.Fatal("expected reviewer prefixed request ID to bind to reviewer child's raw pending request")
	}
	if !anyLineContains(lines, "Allow reviewer command?") {
		t.Fatalf("expected reviewer permission form inline:\n%s", strings.Join(lines, "\n"))
	}

	// When the daemon publishes `review.<role>.<inner>` from review metadata
	// with a reviewer holder whose transcript lacks the raw request, Decisions
	// must route the inline form to the reviewed parent that holds the review
	// projection so the operator can answer immediately.
	reviewerChild := "q2"
	metaPerm := booleanQuestion("meta-perm", false)
	metaPerm.Message = "Allow reviewer metadata permission?"
	prefixedMeta := metaPerm
	prefixedMeta.ID = "review." + reviewerChild + "." + metaPerm.ID
	formMeta := wiretypes.CardFormElicitation(&prefixedMeta, 500)
	var metaCards core.SnapshotMap[string, wiretypes.NotificationCard]
	metaCards.Insert("q1", wiretypes.NotificationCard{
		SinceMs: 100,
		Badge:   core.NotificationKindNeedsInput,
		Holder:  &reviewerChild,
		Form:    &formMeta,
	})
	setNotificationCardsForTest(dashboard, &metaCards)
	reviewView := wiretypes.RuntimeReviewView{
		ChildSessionID: &reviewerChild,
		SessionID:      "q1",
		ReviewID:       "rev-1",
		Phase:          core.TurnReviewPhaseRunning{},
		Roles: []core.RoleStatus{{
			Role:           "reviewer",
			ChildSessionID: &reviewerChild,
		}},
		Questions: []wiretypes.ReviewerQuestion{{
			Role:    reviewerChild,
			Request: metaPerm,
		}},
	}
	(*dashboard.sessionReviewsField.Mut())["q1"] = []wiretypes.RuntimeReviewView{reviewView}
	parentChat, _ := formChat("q1", booleanQuestion("unrelated", false))
	parentChat.ApplyReviewViews([]wiretypes.RuntimeReviewView{reviewView})
	childChat, _ := formChat("q2", booleanQuestion("child-other", false))
	if session, ok := dashboard.NotificationFormSession(); !ok || session != "q1" {
		t.Fatalf("NotificationFormSession() = (%q, %v), want (q1, true)", session, ok)
	}
	if dest := dashboard.notificationDestination(dashboard.activeNotification()); dest != "q1" {
		t.Fatalf("Go to Session destination on metadata-only reviewer permission = %q, want q1", dest)
	}
	lines = terminal.drawCombined(dashboard, map[string]*chat.ActiveChat{
		"q1": parentChat,
		"q2": childChat,
	})
	if dashboard.notifications.formArea == nil {
		t.Fatal("expected reviewed parent's inline reviewer permission form to render")
	}
	if !anyLineContains(lines, "Allow reviewer metadata permission?") {
		t.Fatalf("expected parent-projected reviewer permission form inline:\n%s", strings.Join(lines, "\n"))
	}

	// Nested 3-level case: unmuted grandparent (q1) publishes a metadata-only
	// reviewer permission for a muted reviewer (q3) whose muted orchestrator
	// parent (q2) owns the review projection. Both inline form and Go to Session
	// must route through q2 (the reviewed parent), not q1 (the grandparent).
	grandparent := "q1"
	orchestrator := "q2"
	nestedReviewer := "i1"
	nestedPerm := booleanQuestion("nested-perm", false)
	nestedPerm.Message = "Allow nested reviewer permission?"
	prefixedNested := nestedPerm
	prefixedNested.ID = "review." + nestedReviewer + "." + nestedPerm.ID
	formNested := wiretypes.CardFormElicitation(&prefixedNested, 600)
	dashboard.state.Mut().Subagents.Insert(nestedReviewer, core.SubagentMetadata{
		ParentSessionID: orchestrator,
		ChildSessionID:  nestedReviewer,
		Kind:            core.SubagentKindReviewer,
	})
	var nestedCards core.SnapshotMap[string, wiretypes.NotificationCard]
	nestedCards.Insert(grandparent, wiretypes.NotificationCard{
		SinceMs: 100,
		Badge:   core.NotificationKindNeedsInput,
		Holder:  &nestedReviewer,
		Form:    &formNested,
	})
	setNotificationCardsForTest(dashboard, &nestedCards)
	nestedReviewView := wiretypes.RuntimeReviewView{
		ChildSessionID: &nestedReviewer,
		SessionID:      orchestrator,
		ReviewID:       "rev-nested",
		Phase:          core.TurnReviewPhaseRunning{},
		Roles:          []core.RoleStatus{{Role: "reviewer", ChildSessionID: &nestedReviewer}},
		Questions:      []wiretypes.ReviewerQuestion{{Role: nestedReviewer, Request: nestedPerm}},
	}
	(*dashboard.sessionReviewsField.Mut())[grandparent] = nil
	(*dashboard.sessionReviewsField.Mut())[orchestrator] = []wiretypes.RuntimeReviewView{nestedReviewView}
	orchChat, _ := formChat(orchestrator, booleanQuestion("orch-unrelated", false))
	orchChat.ApplyReviewViews([]wiretypes.RuntimeReviewView{nestedReviewView})
	nestedReviewerChat, _ := formChat(nestedReviewer, booleanQuestion("rev-other", false))
	if session, ok := dashboard.NotificationFormSession(); !ok || session != orchestrator {
		t.Fatalf("nested NotificationFormSession() = (%q, %v), want (%q, true)", session, ok, orchestrator)
	}
	if dest := dashboard.notificationDestination(dashboard.activeNotification()); dest != orchestrator {
		t.Fatalf("nested Go to Session destination = %q, want %q", dest, orchestrator)
	}
	lines = terminal.drawCombined(dashboard, map[string]*chat.ActiveChat{
		orchestrator:   orchChat,
		nestedReviewer: nestedReviewerChat,
	})
	if dashboard.notifications.formArea == nil || !anyLineContains(lines, "Allow nested reviewer permission?") {
		t.Fatalf("expected nested orchestrator-projected reviewer permission inline:\n%s", strings.Join(lines, "\n"))
	}
}

func TestLegacyElicitationSkipExpiresWhenRequestChanges(t *testing.T) {
	dashboard := priorityDashboard()
	// No published cards: served attention plus pending elicitations.
	serveAttention(dashboard, []string{"q1", "q2"}, core.SessionAttentionNeedsInput)

	setActivityAtForTest(dashboard, "q1", 200)
	setActivityAtForTest(dashboard, "q2", 100)

	applyPending := func(sessionID string, ordinal uint64, req core.ElicitationRequest) {
		session := core.MaterializedSession{
			SessionID:           sessionID,
			AppliedEventOrdinal: ordinal,
			PendingElicitations: []core.ElicitationRequest{req},
		}
		prepared := PreparedMaterializedSessionDetailFromMaterialized(session, 0, MaterializedProjectionCache{})
		dashboard.ApplyPreparedMaterializedSession(prepared)
		projectTestPriority(dashboard)
	}
	applyPending("q1", 1, booleanQuestion("legacy-req-1", false))
	applyPending("q2", 1, booleanQuestion("legacy-req-q2", false))

	dashboard.ShowPriority()
	dashboard.SetPriorityTab(PriorityTabNotifications)
	dashboard.focus = FocusNotifications
	before := dashboard.priorityEntries(PriorityTabNotifications)
	if len(before) != 2 || before[1].item.SessionID != "q1" || before[0].item.SessionID != "q2" {
		t.Fatalf("expected q1 before q2 initially, got %v", before)
	}

	// Skip q1's legacy-req-1 -> q1 sorts behind q2.
	skippedID := before[1].item.ID
	dashboard.runAvailableCommand(CommandIdNotificationSkip)
	afterSkip := dashboard.priorityEntries(PriorityTabNotifications)
	if len(afterSkip) != 2 || afterSkip[1].item.SessionID != "q2" || afterSkip[0].item.SessionID != "q1" {
		t.Fatalf("expected q1 skipped behind q2, got %v", afterSkip)
	}

	// A new permission arrives on q1: the skip names the old request's item, so
	// the new request is not skipped and q1 returns ahead of q2. The old skip
	// is only forgotten with the incarnation.
	applyPending("q1", 2, booleanQuestion("legacy-req-2", false))
	if !slices.Equal(dashboard.notifications.skipped, []string{skippedID}) {
		t.Fatalf("expected the old skip to be kept until a reset, got %#v", dashboard.notifications.skipped)
	}
	afterNewReq := dashboard.priorityEntries(PriorityTabNotifications)
	if len(afterNewReq) != 2 || afterNewReq[1].item.SessionID != "q1" || afterNewReq[1].item.ID == skippedID {
		t.Fatalf("expected q1 with new legacy-req-2 to return ahead of q2, got %v", afterNewReq)
	}
}

func TestPriorityReviewerSubmissionStaysClosedAcrossProjectionSwitch(t *testing.T) {
	dashboard := priorityDashboard()
	reviewerID := "q2"
	perm := booleanQuestion("rev-perm-shared", false)
	perm.Message = "Allow reviewer command?"
	prefixed := perm
	prefixed.ID = "review." + reviewerID + "." + perm.ID
	form := wiretypes.CardFormElicitation(&prefixed, 500)

	var cards core.SnapshotMap[string, wiretypes.NotificationCard]
	cards.Insert("q1", wiretypes.NotificationCard{
		SinceMs: 100,
		Badge:   core.NotificationKindNeedsInput,
		Holder:  &reviewerID,
		Form:    &form,
	})
	setNotificationCardsForTest(dashboard, &cards)

	reviewView := wiretypes.RuntimeReviewView{
		ChildSessionID: &reviewerID,
		SessionID:      "q1",
		ReviewID:       "rev-shared",
		Phase:          core.TurnReviewPhaseRunning{},
		Roles:          []core.RoleStatus{{Role: "reviewer", ChildSessionID: &reviewerID}},
		Questions:      []wiretypes.ReviewerQuestion{{Role: reviewerID, Request: perm}},
	}
	(*dashboard.sessionReviewsField.Mut())["q1"] = []wiretypes.RuntimeReviewView{reviewView}

	parentChat, _ := formChat("q1", booleanQuestion("parent-other", false))
	parentChat.ApplyReviewViews([]wiretypes.RuntimeReviewView{reviewView})
	childChat, _ := formChat(reviewerID, perm)

	dashboard.ShowPriority()
	dashboard.SetPriorityTab(PriorityTabNotifications)
	dashboard.focus = FocusNotifications
	terminal := newRatatuiTestTerminal(100, 32)
	chats := map[string]*chat.ActiveChat{"q1": parentChat, reviewerID: childChat}

	// Initially child detail hasn't reported pending elicitations in dashboard.state,
	// so Priority renders the permission via parentChat.
	lines := terminal.drawCombined(dashboard, chats)
	if dashboard.notifications.formArea == nil || !anyLineContains(lines, "Allow reviewer command?") {
		t.Fatalf("expected parent-projected reviewer permission inline:\n%s", strings.Join(lines, "\n"))
	}

	// Simulate submitting through parentChat (in-flight in shared submissions),
	// then child's raw pending projection arrives so NotificationFormSession switches to reviewerID.
	canonical := chat.CanonicalElicitationKey("q1", prefixed.ID)
	dashboard.ElicitationSubmissions().MarkPending(canonical, parentChat.ChatState)
	childSession := core.MaterializedSession{
		SessionID:           reviewerID,
		AppliedEventOrdinal: 1,
		PendingElicitations: []core.ElicitationRequest{perm},
	}
	dashboard.ApplyPreparedMaterializedSession(PreparedMaterializedSessionDetailFromMaterialized(childSession, 0, MaterializedProjectionCache{}))
	if session, ok := dashboard.NotificationFormSession(); !ok || session != reviewerID {
		t.Fatalf("NotificationFormSession() = (%q, %v), want (%q, true)", session, ok, reviewerID)
	}

	lines = terminal.drawCombined(dashboard, chats)
	if dashboard.notifications.formArea != nil {
		t.Fatalf("in-flight parent submission must keep switched child form closed:\n%s", strings.Join(lines, "\n"))
	}

	// Now parent submission completes and parent review metadata clears, while child lags.
	dashboard.ElicitationSubmissions().ClearPending(canonical, parentChat.ChatState)
	dashboard.ElicitationSubmissions().MarkAnswered(canonical)
	(*dashboard.sessionReviewsField.Mut())["q1"] = nil
	parentChat.ApplyReviewViews(nil)

	lines = terminal.drawCombined(dashboard, chats)
	if dashboard.notifications.formArea != nil {
		t.Fatalf("acknowledged parent submission must keep lagging child form closed:\n%s", strings.Join(lines, "\n"))
	}
	if !dashboard.ElicitationSubmissions().HasAnswered() {
		t.Fatal("answered marker must remain while child projection still lists permission")
	}

	// Once child and notification card also clear, the shared answered marker is pruned.
	emptyChild := core.MaterializedSession{
		SessionID:           reviewerID,
		AppliedEventOrdinal: 2,
	}
	dashboard.ApplyPreparedMaterializedSession(PreparedMaterializedSessionDetailFromMaterialized(emptyChild, 0, MaterializedProjectionCache{}))
	var emptyCards core.SnapshotMap[string, wiretypes.NotificationCard]
	setNotificationCardsForTest(dashboard, &emptyCards)
	childCleared, _ := formChatRequests(reviewerID)
	chats[reviewerID] = childCleared
	terminal.drawCombined(dashboard, chats)
	if dashboard.ElicitationSubmissions().HasAnswered() {
		t.Fatal("answered marker should be pruned once every projection clears")
	}
}

func TestPriorityScrollbarPointerAndInteriorTabs(t *testing.T) {
	d := decisionCardOnlyDashboard()
	setDecisionCardsForTest(d, []core.DecisionCard{decisionAt("dec_a", "d1", 50), decisionAt("dec_b", "d2", 40), decisionAt("dec_c", "d1", 30)})
	d.SetPriorityTab(PriorityTabNotifications)
	terminal := newRatatuiTestTerminal(100, 14)
	chats := map[string]*chat.ActiveChat{}
	lines := terminal.drawPriority(d, chats)
	if !strings.Contains(lines[0], "╭ Priority ") || strings.Contains(lines[0], "(") || !strings.Contains(lines[1], "‹ 3/3 ›") {
		t.Fatalf("unexpected header: %q %q", lines[0], lines[1])
	}
	for _, index := range []int{0, 1} {
		rect, ok := d.surfaceForm.ControlArea(SurfaceControlPriority{Kind: priorityControlFilter, Index: index})
		if !ok || rect.Min.Y != 1 {
			t.Fatalf("tab %d: %v %v", index, rect, ok)
		}
	}
	geometry, ok := d.notifications.scrollbar.Geometry()
	if !ok || geometry.MaxScroll == 0 {
		t.Fatal("missing scrollbar")
	}
	at := uv.Pos(geometry.Track.Min.X, geometry.Thumb.Min.Y)
	down := mouseAt(leftButtonDown, at)
	if !d.ComponentHandlesMouse(down) {
		t.Fatal("track not claimed")
	}
	d.HandleMouse(down)
	if !d.ComponentPointerCaptured() {
		t.Fatal("drag not captured")
	}
	for _, y := range []int{geometry.Track.Min.Y + geometry.Track.Dy()/2, geometry.Track.Max.Y - 1} {
		d.HandleMouse(mouseAt(tea.MouseMotionMsg{Button: tea.MouseLeft}, uv.Pos(at.X, y)))
		terminal.drawPriority(d, chats)
	}
	geometry, _ = d.notifications.scrollbar.Geometry()
	if d.notifications.priority.current().scroll != geometry.MaxScroll {
		t.Fatalf("bottom: %d / %d", d.notifications.priority.current().scroll, geometry.MaxScroll)
	}
	d.HandleMouse(mouseAt(tea.MouseMotionMsg{Button: tea.MouseLeft}, uv.Pos(at.X, geometry.Track.Min.Y)))
	terminal.drawPriority(d, chats)
	if d.notifications.priority.current().scroll != 0 {
		t.Fatalf("top: %d", d.notifications.priority.current().scroll)
	}
	d.HandleMouse(mouseAt(leftButtonUp, at))
	if d.ComponentPointerCaptured() {
		t.Fatal("release retained capture")
	}
	d.HandleMouse(down)
	d.SetPriorityTab(PriorityTabActivity)
	if d.notifications.scrollbar.IsDragging() {
		t.Fatal("tab change retained drag")
	}
	terminal.drawPriority(d, chats)
	geometry, ok = d.notifications.scrollbar.Geometry()
	if !ok {
		t.Fatal("activity scrollbar missing")
	}
	trackEnd := uv.Pos(geometry.Track.Min.X, geometry.Track.Max.Y-1)
	d.HandleMouse(mouseAt(leftButtonDown, trackEnd))
	terminal.drawPriority(d, chats)
	if d.notifications.priority.current().scroll == 0 || !d.ComponentPointerCaptured() {
		t.Fatal("track click did not seek and capture")
	}
	d.HandleMouse(mouseAt(leftButtonUp, trackEnd))
	newRatatuiTestTerminal(100, 200).drawPriority(d, chats)
	if _, ok := d.notifications.scrollbar.Geometry(); ok {
		t.Fatal("fitting content retains scrollbar")
	}
	terminal.drawPriority(d, chats)
	d.ShowSession()
	terminal.drawCombined(d, chats)
	if _, ok := d.notifications.scrollbar.Geometry(); ok {
		t.Fatal("hidden priority retains scrollbar")
	}
}

func TestPriorityScrollbarStaysAtBottomWhenSeekingExpandsInlineForm(t *testing.T) {
	d := priorityDashboard()
	setDecisionCardsForTest(d, []core.DecisionCard{decisionAt("dec_top", "d1", 10)})
	var cards core.SnapshotMap[string, wiretypes.NotificationCard]
	chats := map[string]*chat.ActiveChat{}
	for _, spec := range []struct {
		id    string
		since int64
	}{{"q1", 50}, {"q2", 40}} {
		request := question(spec.id)
		mutableSessionDetail(d, spec.id).pendingElicitations = []core.ElicitationRequest{request}
		form := wiretypes.CardFormElicitation(&request, spec.since)
		cards.Insert(spec.id, wiretypes.NotificationCard{SinceMs: spec.since, Badge: core.NotificationKindNeedsInput, Form: &form})
		chats[spec.id], _ = formChat(spec.id, request)
	}
	setNotificationCardsForTest(d, &cards)
	d.SetPriorityTab(PriorityTabNotifications)

	terminal := newRatatuiTestTerminal(100, 14)
	terminal.drawPriority(d, chats)
	d.scrollPriorityTo(0, false)
	terminal.drawPriority(d, chats)
	before, ok := d.notifications.scrollbar.Geometry()
	if !ok || before.MaxScroll == 0 {
		t.Fatal("missing initial scrollbar")
	}

	at := uv.Pos(before.Track.Min.X, before.Thumb.Min.Y)
	d.HandleMouse(mouseAt(leftButtonDown, at))
	d.HandleMouse(mouseAt(tea.MouseMotionMsg{Button: tea.MouseLeft}, uv.Pos(at.X, before.Track.Max.Y-1)))
	terminal.drawPriority(d, chats)
	after, ok := d.notifications.scrollbar.Geometry()
	if !ok {
		t.Fatal("missing scrollbar after drag")
	}
	if after.MaxScroll == before.MaxScroll {
		t.Fatalf("expected the active form to change maxScroll: before=%d after=%d", before.MaxScroll, after.MaxScroll)
	}
	if got := d.notifications.priority.current().scroll; got != after.MaxScroll {
		t.Fatalf("scroll = %d, want bottom %d after inline form expansion", got, after.MaxScroll)
	}
	if after.Thumb.Max.Y != after.Track.Max.Y {
		t.Fatalf("thumb bottom = %d, want track bottom %d", after.Thumb.Max.Y, after.Track.Max.Y)
	}
}

func TestPriorityOpensOnTheNewestCardAndStaysPut(t *testing.T) {
	d := priorityDashboard()
	setDecisionCardsForTest(d, []core.DecisionCard{decisionAt("dec_1", "d1", 40), decisionAt("dec_2", "d2", 35)})
	d.SetPriorityTab(PriorityTabNotifications)
	terminal := newRatatuiTestTerminal(100, 14)
	state := d.notifications.priority.current()
	active := func() string { return d.priorityDeck()[d.priorityActiveIndex(d.priorityDeck())].decisionID() }
	// A tab opens on its newest card, the last; one taller than the window
	// opens at its top, so its question is read before its answer controls.
	terminal.drawPriority(d, nil)
	fresh, ok := d.notifications.scrollbar.Geometry()
	if !ok || fresh.MaxScroll == 0 || state.scroll >= fresh.MaxScroll || state.active == nil || active() != "dec_1" {
		t.Fatalf("fresh stream: scroll %d of %d, active %q", state.scroll, fresh.MaxScroll, active())
	}
	// Scrolling down to its controls stays there.
	d.scrollNotification(1000)
	terminal.drawPriority(d, nil)
	terminal.drawPriority(d, nil)
	if state.scroll != fresh.MaxScroll {
		t.Fatalf("the end did not hold: scroll %d of %d", state.scroll, fresh.MaxScroll)
	}
	// A newer card lands below: neither the window nor the keyboard moves.
	setDecisionCardsForTest(d, []core.DecisionCard{decisionAt("dec_1", "d1", 40), decisionAt("dec_2", "d2", 35), decisionAt("dec_3", "d1", 50)})
	terminal.drawPriority(d, nil)
	if state.scroll != fresh.MaxScroll || active() != "dec_1" {
		t.Fatalf("arrival moved the window to %d (was %d) or the keyboard to %q", state.scroll, fresh.MaxScroll, active())
	}
	// Returning to the default card, as Skip does, opens the newest at its top.
	d.clearPriorityActive()
	terminal.drawPriority(d, nil)
	arrived, _ := d.notifications.scrollbar.Geometry()
	if active() != "dec_3" || state.scroll >= arrived.MaxScroll {
		t.Fatalf("default card: scroll %d of %d, active %q", state.scroll, arrived.MaxScroll, active())
	}
}

// A tab opening on a newest card taller than the window starts that card at
// the top of the window, even when its header would already show below an
// older card.
func TestPriorityOpensATallNewestCardAtTheTopOfTheWindow(t *testing.T) {
	dashboard := priorityDashboard()
	dashboard.state.Mut().Sessions.Clear()
	for index, message := range []string{"Short older question?", strings.Repeat("Tall newest line\n", 30) + "End of the newest question?"} {
		session := runningSession()
		session.ID = fmt.Sprintf("n%02d", index)
		session.Title = fmt.Sprintf("Waiter %02d", index)
		session.ACPSessionTitle = nil
		session.UpdatedAt = ""
		dashboard.state.Mut().Sessions.Insert(session.ID, session)
		serveAttention(dashboard, []string{session.ID}, core.SessionAttentionNeedsInput)
		recency := uint64(1000 + index)
		details := dashboard.sessionDetails.Mut()
		if *details == nil {
			*details = map[string]*SessionDetail{}
		}
		text := message
		(*details)[session.ID] = &SessionDetail{lastActivityAtMs: &recency, lastAgentMessage: &text}
		cacheNotificationMessage(dashboard, session.ID, 1, text)
	}
	projectTestPriority(dashboard)
	dashboard.ShowPriority()
	dashboard.focus = FocusNotifications
	lines := newRatatuiTestTerminal(100, 24).drawPriority(dashboard, map[string]*chat.ActiveChat{})
	if anyLineContains(lines, "Short older question?") || !anyLineContains(lines, "Waiter 01") {
		t.Fatalf("the newest card does not start at the top of the window:\n%s", strings.Join(lines, "\n"))
	}
}

// When the active card resolves, the card standing in for it stays the one
// the keyboard is on: a newer card arriving afterwards does not take over.
func TestPriorityKeepsTheStandInForAResolvedCard(t *testing.T) {
	d := priorityDashboard()
	d.SetPriorityTab(PriorityTabNotifications)
	terminal := newRatatuiTestTerminal(100, 120)
	active := func() string { return d.priorityDeck()[d.priorityActiveIndex(d.priorityDeck())].decisionID() }
	setDecisionCardsForTest(d, []core.DecisionCard{decisionAt("dec_1", "d1", 40), decisionAt("dec_2", "d2", 35)})
	terminal.drawPriority(d, nil)
	if active() != "dec_1" {
		t.Fatalf("opened on %q", active())
	}
	setDecisionCardsForTest(d, []core.DecisionCard{decisionAt("dec_2", "d2", 35)})
	terminal.drawPriority(d, nil)
	setDecisionCardsForTest(d, []core.DecisionCard{decisionAt("dec_2", "d2", 35), decisionAt("dec_3", "d1", 50)})
	terminal.drawPriority(d, nil)
	if active() != "dec_2" {
		t.Fatalf("after a resolution and an arrival the keyboard is on %q, want the stand-in dec_2", active())
	}
}

// A tab that empties keeps no place: when several cards arrive afterwards,
// more than the window holds, it opens on the newest, as a first open does.
func TestPriorityReopensAnEmptiedTabOnTheNewestCard(t *testing.T) {
	d := decisionCardOnlyDashboard()
	d.SetPriorityTab(PriorityTabNotifications)
	terminal := newRatatuiTestTerminal(100, 40)
	active := func() string { return d.priorityDeck()[d.priorityActiveIndex(d.priorityDeck())].decisionID() }
	setDecisionCardsForTest(d, []core.DecisionCard{decisionAt("dec_1", "d1", 40)})
	terminal.drawPriority(d, nil)
	setDecisionCardsForTest(d, nil)
	terminal.drawPriority(d, nil)
	setDecisionCardsForTest(d, []core.DecisionCard{decisionAt("dec_2", "d1", 50), decisionAt("dec_3", "d2", 60), decisionAt("dec_4", "d1", 70)})
	lines := terminal.drawPriority(d, nil)
	geometry, ok := d.notifications.scrollbar.Geometry()
	if !ok || geometry.MaxScroll == 0 || d.notifications.priority.current().scroll == 0 || active() != "dec_4" {
		t.Fatalf("refilled tab: scroll %d of %d, active %q:\n%s", d.notifications.priority.current().scroll, geometry.MaxScroll, active(), strings.Join(lines, "\n"))
	}

	// The same holds when the tab empties and refills while another is shown.
	terminal.drawPriority(d, nil)
	d.SetPriorityTab(PriorityTabActivity)
	terminal.drawPriority(d, nil)
	setDecisionCardsForTest(d, nil)
	terminal.drawPriority(d, nil)
	setDecisionCardsForTest(d, []core.DecisionCard{decisionAt("dec_5", "d2", 80), decisionAt("dec_6", "d1", 90), decisionAt("dec_7", "d2", 100)})
	terminal.drawPriority(d, nil)
	d.SetPriorityTab(PriorityTabNotifications)
	lines = terminal.drawPriority(d, nil)
	geometry, _ = d.notifications.scrollbar.Geometry()
	if geometry.MaxScroll == 0 || d.notifications.priority.current().scroll == 0 || active() != "dec_7" {
		t.Fatalf("tab refilled while hidden: scroll %d of %d, active %q:\n%s", d.notifications.priority.current().scroll, geometry.MaxScroll, active(), strings.Join(lines, "\n"))
	}
}

// Only an empty tab starts afresh: when the one card in the window resolves
// while others remain, the window stays where it was.
func TestPriorityKeepsItsPlaceWhenTheOnlyCardInViewResolves(t *testing.T) {
	d := priorityDashboard()
	d.SetPriorityTab(PriorityTabNotifications)
	terminal := newRatatuiTestTerminal(100, 14)
	all := []core.DecisionCard{decisionAt("dec_a", "d1", 30), decisionAt("dec_b", "d2", 40), decisionAt("dec_c", "q1", 50)}
	setDecisionCardsForTest(d, all)
	terminal.drawPriority(d, nil)
	d.scrollNotification(-1000)
	terminal.drawPriority(d, nil)
	d.scrollNotification(3)
	terminal.drawPriority(d, nil)
	state := d.notifications.priority.current()
	before := state.scroll
	setDecisionCardsForTest(d, all[1:])
	terminal.drawPriority(d, nil)
	if state.scroll != before {
		t.Fatalf("the window moved from %d to %d when the card in view resolved", before, state.scroll)
	}
}

// A card above the active one that grows while the person stays put, as a
// message that was still loading arrives, never takes the keyboard: the
// window follows the active card back into view.
func TestPriorityKeepsTheActiveCardInViewWhenACardAboveGrows(t *testing.T) {
	dashboard := notificationsPaneDashboard()
	lines := drawn(dashboard, 140, 30)
	if got := activePriorityID(dashboard); got != "q1" || !anyLineContains(lines, "Newest question") {
		t.Fatalf("opened on %q:\n%s", got, strings.Join(lines, "\n"))
	}
	var long []string
	for i := range 80 {
		long = append(long, fmt.Sprintf("loaded line %d", i))
	}
	text := strings.Join(long, "\n")
	(*dashboard.sessionDetails.Mut())["q2"].lastAgentMessage = &text
	lines = drawn(dashboard, 140, 30)
	if got := activePriorityID(dashboard); got != "q1" || !anyLineContains(lines, "Newest question") {
		t.Fatalf("after the card above grew the keyboard is on %q:\n%s", got, strings.Join(lines, "\n"))
	}
}

// A waiting session can reach Decisions through its pending requests before
// any card is published; its card still names the request and its kind.
func TestPriorityNotificationsNamesAnUnpublishedPermission(t *testing.T) {
	dashboard := priorityDashboard()
	request := booleanQuestion("q1", false)
	request.ToolPermission = &core.ToolPermissionForm{Skip: true}
	title := "Run the database migration?"
	request.Title = &title
	detail := mutableSessionDetail(dashboard, "q1")
	ordinal := uint64(1)
	detail.pendingElicitations = []core.ElicitationRequest{request}
	detail.pendingElicitationsAppliedEventOrdinal = &ordinal
	projectTestPriority(dashboard)
	dashboard.SetPriorityTab(PriorityTabNotifications)
	dashboard.ShowPriority()
	text := strings.Join(newRatatuiTestTerminal(120, 44).drawCombined(dashboard, map[string]*chat.ActiveChat{}), "\n")
	for _, want := range []string{"PERMISSION", title} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %q in the unpublished card:\n%s", want, text)
		}
	}
}

// A suspended question card on a narrow pane keeps Go to Session, the way to
// answer it, ahead of Resume and Skip in a row that draws what fits.
func TestDecisionsSuspendedCardKeepsGoToSessionAndHonorsResumeOffer(t *testing.T) {
	for _, offer := range []wiretypes.SessionOffer{wiretypes.SessionOfferReady, wiretypes.SessionOfferOperationInProgress} {
		dashboard := priorityDashboard()
		request := question("q1")
		mutableSessionDetail(dashboard, "q1").pendingElicitations = []core.ElicitationRequest{request}
		serveFormCard(dashboard, "q1", nil, &request)
		dashboard.state.Mut().Sessions.GetMut("q1").State = core.SessionStateStopped
		verdict := dashboard.verdict("q1")
		verdict.Resume = offer
		dashboard.setSessionVerdict("q1", verdict)
		dashboard.SetPriorityTab(PriorityTabNotifications)
		dashboard.ShowPriority()
		dashboard.focus = FocusNotifications
		newRatatuiTestTerminal(28, 30).drawPriority(dashboard, map[string]*chat.ActiveChat{})
		if !dashboard.PaneSessionIsSuspended("q1") {
			t.Fatal("the session is not suspended")
		}
		area, ok := dashboard.surfaceForm.ControlArea(notificationControlOf(dashboard, CommandIdNotificationOpen, "q1"))
		if !ok || area.Dx() == 0 {
			t.Fatal("Go to Session is not visible on the narrow suspended card")
		}

		terminal := newRatatuiTestTerminal(120, 44)
		terminal.drawPriority(dashboard, map[string]*chat.ActiveChat{})
		_, visible := dashboard.surfaceForm.ControlArea(notificationControlOf(dashboard, CommandIdNotificationResume, "q1"))
		if visible != offer.Offered() {
			t.Fatalf("Resume visible = %t for offer %v", visible, offer)
		}
	}
}

func TestDecisionsPreviewBecomesLiveOnClick(t *testing.T) {
	d, chats := expandedDecisionFixture()
	req := mutableSessionDetail(d, "q2").pendingElicitations[0]
	var answers *async.Unbounded[historyAnswer]
	chats["q2"], answers = formChat("q2", req)
	terminal := newRatatuiTestTerminal(120, 44)
	lines := terminal.drawPriority(d, chats)
	at := point(lines, "2  Second")
	selection := chat.NewSelectionState()
	for _, event := range []tea.MouseMsg{leftButtonDown, leftButtonUp} {
		if handled, _ := d.RoutePriorityPreviewGesture(mouseAt(event, at), &selection); !handled {
			t.Fatal("preview click escaped")
		}
	}
	lines = terminal.drawPriority(d, chats)
	if d.notifications.formArea == nil || !activeCardIsSession(d, PriorityTabNotifications, "q2") || anyLineContains(lines, "Confirm option 2") {
		t.Fatalf("preview should open without picking: %s", strings.Join(lines, "\n"))
	}
	noAnswer(t, answers)
}

func TestDecisionsPreviewShowsCompleteMessageWithNoOptions(t *testing.T) {
	d, chats := expandedDecisionFixture()
	detail := mutableSessionDetail(d, "q2")
	req := detail.pendingElicitations[0]
	req.Message = "First message line\nSecond message line\nThird message line"
	req.Fields[0].Kind = core.ElicitationFieldKindSingleSelect{}
	detail.pendingElicitations = []core.ElicitationRequest{req}
	chats["q2"], _ = formChat("q2", req)
	lines := newRatatuiTestTerminal(120, 44).drawPriority(d, chats)
	for _, want := range []string{"First message line", "Second message line", "Third message line"} {
		if !anyLineContains(lines, want) {
			t.Fatalf("missing %q: %s", want, strings.Join(lines, "\n"))
		}
	}
}

func TestDecisionsPreviewPickDoesNotReplayAfterLoading(t *testing.T) {
	d, chats := expandedDecisionFixture()
	request := mutableSessionDetail(d, "q2").pendingElicitations[0]
	delete(chats, "q2")
	terminal := newRatatuiTestTerminal(120, 44)
	lines := terminal.drawPriority(d, chats)
	at := point(lines, "2  Second")
	selection := chat.NewSelectionState()
	for _, kind := range []tea.MouseMsg{leftButtonDown, leftButtonUp} {
		if handled, _ := d.RoutePriorityPreviewGesture(mouseAt(kind, at), &selection); !handled {
			t.Fatal("preview gesture escaped")
		}
	}
	lines = terminal.drawPriority(d, chats)
	if !activeCardIsSession(d, PriorityTabNotifications, "q2") || !anyLineContains(lines, "Loading form…") {
		t.Fatalf("clicked card did not show loading: %s", strings.Join(lines, "\n"))
	}
	chats["q2"], _ = formChat("q2", request)
	lines = terminal.drawPriority(d, chats)
	if anyLineContains(lines, "Confirm option 2") {
		t.Fatalf("loading-time pick replayed: %s", strings.Join(lines, "\n"))
	}
	if _, routed := d.HandleNotificationFormEvent(chats, altKey('2')); !routed {
		t.Fatal("live form did not receive option pick")
	}
	if lines = terminal.drawPriority(d, chats); !anyLineContains(lines, "Confirm option 2") {
		t.Fatal("live option was not picked")
	}
}

func TestDecisionsPreviewTextSelectionAndClick(t *testing.T) {
	d, chats := expandedDecisionFixture()
	terminal := newRatatuiTestTerminal(120, 44)
	lines := terminal.drawPriority(d, chats)
	start := point(lines, "Choose an option for q2")
	down := mouseAt(leftButtonDown, start)
	if d.ComponentHandlesMouse(down) {
		t.Fatal("preview message claims the selection gesture")
	}
	selection := chat.NewSelectionState()
	if handled, _ := d.RoutePriorityPreviewGesture(down, &selection); !handled {
		t.Fatal("preview press escaped")
	}
	end := uv.Pos(start.X+len("Choose an option for q2")-1, start.Y)
	if handled, _ := d.RoutePriorityPreviewGesture(mouseAt(tea.MouseMotionMsg{Button: tea.MouseLeft}, end), &selection); !handled {
		t.Fatal("preview drag escaped")
	}
	handled, copied := d.RoutePriorityPreviewGesture(mouseAt(leftButtonUp, end), &selection)
	if !handled || copied == nil {
		t.Fatal("drag did not copy preview message")
	}

	generation, ok := copied.Surface.(chat.SurfaceIdNotificationText)
	if !ok {
		t.Fatal("preview message did not use stream text")
	}
	text, ok := d.NotificationSelectionText(uint64(generation), &copied.Range)
	if !ok || text != "Choose an option for q2" {
		t.Fatalf("copied %q", text)
	}
	if !activeCardIsSession(d, PriorityTabNotifications, "q1") {
		t.Fatal("drag changed the active card")
	}
	// A stationary text gesture selects the card.
	for _, kind := range []tea.MouseMsg{leftButtonDown, leftButtonUp} {
		if handled, _ := d.RoutePriorityPreviewGesture(mouseAt(kind, start), &selection); !handled {
			t.Fatal("preview click escaped")
		}
	}
	if !activeCardIsSession(d, PriorityTabNotifications, "q2") {
		t.Fatal("message click did not select its card")
	}
}

func TestPreviewSelectionSurvivesLiveFormHandoff(t *testing.T) {
	d, chats := expandedDecisionFixture()
	req := mutableSessionDetail(d, "q1").pendingElicitations[0]
	delete(chats, "q1")
	terminal := newRatatuiTestTerminal(120, 44)
	lines := terminal.drawPriority(d, chats)
	start := point(lines, "Choose an option for q1")
	end := uv.Pos(start.X+len("Choose an option for q1")-1, start.Y)
	oldGeneration := d.notifications.textGeneration
	selection := chat.NewSelectionState()
	if handled, _ := d.RoutePriorityPreviewGesture(mouseAt(leftButtonDown, start), &selection); !handled {
		t.Fatal("preview press escaped")
	}
	if handled, _ := d.RoutePriorityPreviewGesture(mouseAt(tea.MouseMotionMsg{Button: tea.MouseLeft}, end), &selection); !handled {
		t.Fatal("preview drag escaped")
	}
	// The conversation attaches mid-drag, replacing the preview with its live form.
	chats["q1"], _ = formChat("q1", req)
	terminal.drawPriority(d, chats)
	if d.notifications.formArea == nil {
		t.Fatal("the live form did not replace the preview")
	}
	if d.notifications.textGeneration == oldGeneration {
		t.Fatal("live form handoff did not change the stream generation")
	}
	selection.ReconcileSurfaces(d.FrameSurfaces())
	if selection.ActiveSurface() == nil {
		t.Fatal("redraw invalidated the in-progress selection")
	}
	handled, copied := d.RoutePriorityPreviewGesture(mouseAt(leftButtonUp, end), &selection)
	if !handled || copied == nil {
		t.Fatal("release did not copy the text the drag started on")
	}
	generation, ok := copied.Surface.(chat.SurfaceIdNotificationText)
	if !ok || uint64(generation) != oldGeneration {
		t.Fatalf("wrong selection surface %#v, want generation %d", copied.Surface, oldGeneration)
	}
	text, ok := d.NotificationSelectionText(uint64(generation), &copied.Range)
	if !ok || text != "Choose an option for q1" {
		t.Fatalf("copied %q, want the original preview text", text)
	}
}

func TestActivitySelectionSurvivesCardResolutionAbove(t *testing.T) {
	d := waitersDashboard(3)
	terminal := newRatatuiTestTerminal(110, 30)
	chats := map[string]*chat.ActiveChat{}
	lines := terminal.drawPriority(d, chats)
	oldGeneration := d.notifications.textGeneration
	start := point(lines, "Question body for waiter 00?")
	end := uv.Pos(start.X+len("Question body for waiter 00?")-1, start.Y)
	selection := chat.NewSelectionState()
	selection.OnMouseDown(start.X, start.Y, d.FrameSurfaces())
	selection.OnMouseDrag(end.X, end.Y, d.FrameSurfaces())
	// Cards above resolve while the drag is held.
	for index, above := range []string{"n02", "n01"} {
		d.state.Mut().Sessions.GetMut(above).NotificationsIgnored = true
		projectTestPriority(d)
		lines = terminal.drawPriority(d, chats)
		if !anyLineContains(lines, "Question body for waiter 00?") {
			t.Fatalf("selected card disappeared:\n%s", strings.Join(lines, "\n"))
		}
		if index == 0 && d.notifications.textGeneration == oldGeneration {
			t.Fatal("card resolution did not change the stream generation")
		}
		selection.ReconcileSurfaces(d.FrameSurfaces())
		if selection.ActiveSurface() == nil {
			t.Fatalf("resolution of %s above invalidated the in-progress selection", above)
		}
	}
	copied, ok := selection.OnMouseUp(end.X, end.Y, d.FrameSurfaces()).(chat.SelectionActionCopyRequested)
	if !ok {
		t.Fatal("release did not copy the text the drag started on")
	}
	generation, ok := copied.Surface.(chat.SurfaceIdNotificationText)
	if !ok || uint64(generation) != oldGeneration {
		t.Fatalf("wrong selection surface %#v, want generation %d", copied.Surface, oldGeneration)
	}
	text, ok := d.NotificationSelectionText(uint64(generation), &copied.Range)
	if !ok || text != "Question body for waiter 00?" {
		t.Fatalf("copied %q, want the original card text", text)
	}
}

func TestPinnedTextPressDoesNotReplayClickAfterStreamChange(t *testing.T) {
	d := waitersDashboard(3)
	terminal := newRatatuiTestTerminal(110, 30)
	chats := map[string]*chat.ActiveChat{}
	lines := terminal.drawPriority(d, chats)
	at := point(lines, "Question body for waiter 00?")
	oldGeneration := d.notifications.textGeneration
	selection := chat.NewSelectionState()
	selection.OnMouseDown(at.X, at.Y, d.FrameSurfaces())
	if selection.ActiveSurface() == nil {
		t.Fatal("press did not start on the stream text")
	}
	d.state.Mut().Sessions.GetMut("n02").NotificationsIgnored = true
	projectTestPriority(d)
	terminal.drawPriority(d, chats)
	if d.notifications.textGeneration == oldGeneration {
		t.Fatal("fixture did not change the stream generation")
	}
	selection.ReconcileSurfaces(d.FrameSurfaces())
	action := selection.OnMouseUp(at.X, at.Y, d.FrameSurfaces())
	if _, click := action.(chat.SelectionActionClick); click {
		t.Fatal("replaced press replayed a click against the new layout")
	}
	if _, copy := action.(chat.SelectionActionCopyRequested); copy {
		t.Fatal("a press without drag copied text")
	}
	if selection.ActiveSurface() != nil {
		t.Fatal("release retained the selection")
	}
}

func TestSelectedDecisionShowsPreviewUntilChatLoads(t *testing.T) {
	d, chats := expandedDecisionFixture()
	req := mutableSessionDetail(d, "q1").pendingElicitations[0]
	delete(chats, "q1")
	terminal := newRatatuiTestTerminal(120, 44)
	lines := terminal.drawPriority(d, chats)
	if d.notifications.formArea != nil || !anyLineContains(lines, "Choose an option for q1") || !anyLineContains(lines, "2  Second") {
		t.Fatalf("selected preview missing while loading: %s", strings.Join(lines, "\n"))
	}
	chats["q1"], _ = formChat("q1", req)
	lines = terminal.drawPriority(d, chats)
	if d.notifications.formArea == nil || !anyLineContains(lines, "Alt+1-9") {
		t.Fatalf("live form did not replace preview: %s", strings.Join(lines, "\n"))
	}
}

func TestDecisionPreviewCacheTracksDeferredDraft(t *testing.T) {
	d, chats := expandedDecisionFixture()
	first := mutableSessionDetail(d, "q1").pendingElicitations[0]
	second := question("q1-second")
	mutableSessionDetail(d, "q1").pendingElicitations = []core.ElicitationRequest{first, second}
	chats["q1"], _ = formChatRequests("q1", first, second)
	deck := d.priorityDeck()
	var entry *NotificationEntry
	for i := range deck {
		if deck[i].item.SessionID == "q1" {
			entry = &deck[i]
			break
		}
	}
	if entry == nil {
		t.Fatal("missing q1 card")
	}
	context := newStreamContext(d, 100, false)
	context.chats = chats
	prior := layoutCard(nil, context.elicitationInputs(entry, false))
	newRatatuiTestTerminal(120, 44).drawPriority(d, chats)
	if _, routed := d.HandleNotificationFormEvent(chats, altKey('2')); !routed {
		t.Fatal("could not pick first request")
	}
	if !chats["q1"].SelectElicitationRequest(second.ID) {
		t.Fatal("could not edit and defer first request")
	}
	current := layoutCard(prior, context.elicitationInputs(entry, false))
	if prior == current {
		t.Fatal("changed deferred draft did not invalidate preview")
	}
	found := false
	for _, row := range current.rows {
		found = found || strings.Contains(row.text, "Confirm option 2")
	}
	if !found {
		t.Fatal("deferred pick is absent from cached preview")
	}
}

func TestPreviewWideOptionCanBeSelectedAndCopied(t *testing.T) {
	d, chats := expandedDecisionFixture()
	terminal := newRatatuiTestTerminal(120, 44)
	lines := terminal.drawPriority(d, chats)
	start := point(lines, "Second ")
	selection := chat.NewSelectionState()
	if handled, _ := d.RoutePriorityPreviewGesture(mouseAt(leftButtonDown, start), &selection); !handled {
		t.Fatal("preview option did not permit selection")
	}
	end := uv.Pos(start.X+10, start.Y)
	d.RoutePriorityPreviewGesture(mouseAt(tea.MouseMotionMsg{Button: tea.MouseLeft}, end), &selection)
	handled, copied := d.RoutePriorityPreviewGesture(mouseAt(leftButtonUp, end), &selection)
	if !handled || copied == nil {
		t.Fatal("wide option drag did not copy")
	}

	generation, ok := copied.Surface.(chat.SurfaceIdNotificationText)
	if !ok {
		t.Fatal("wide option did not use the stream text")
	}
	text, ok := d.NotificationSelectionText(uint64(generation), &copied.Range)
	if !ok || text != "Second 第二" {
		t.Fatalf("copied %q, want %q", text, "Second 第二")
	}
	if !activeCardIsSession(d, PriorityTabNotifications, "q1") {
		t.Fatal("drag activated preview")
	}
	// A row whose wide characters reach the right edge must still be one
	// selectable stream row, rather than wrapping its continuation cells.
	d, chats = expandedDecisionFixture()
	req := mutableSessionDetail(d, "q2").pendingElicitations[0]
	kind := req.Fields[0].Kind.(core.ElicitationFieldKindSingleSelect)
	kind.Options[1].Title = strings.Repeat("x", 106) + "第二"
	req.Fields[0].Kind = kind
	mutableSessionDetail(d, "q2").pendingElicitations = []core.ElicitationRequest{req}
	chats["q2"], _ = formChat("q2", req)
	lines = terminal.drawPriority(d, chats)
	edge := point(lines, strings.Repeat("x", 30))
	if surface := d.FrameSurfaces().SurfaceAt(edge.X, edge.Y); surface == nil {
		t.Fatal("wide row disabled stream selection")
	}
}

func TestPreviewLongMessageKeepsTextOutOfCellGrid(t *testing.T) {
	d, chats := expandedDecisionFixture()
	req := mutableSessionDetail(d, "q2").pendingElicitations[0]
	req.Message = strings.Repeat("x\n", 20000)
	mutableSessionDetail(d, "q2").pendingElicitations = []core.ElicitationRequest{req}
	chats["q2"], _ = formChat("q2", req)
	draft := chat.ElicitationPreviewDraft(req, chats["q2"], req.ID)
	rendered := chat.ElicitationPreview(req, draft, 100)
	if len(rendered.Message) < 20000 {
		t.Fatalf("only %d message rows", len(rendered.Message))
	}
	if height := rendered.Buffer.Bounds().Dy(); height > 100 {
		t.Fatalf("preview grid has %d rows for a long message", height)
	}
	deck := d.priorityDeck()
	var entry *NotificationEntry
	for i := range deck {
		if deck[i].item.SessionID == "q2" {
			entry = &deck[i]
			break
		}
	}
	if entry == nil {
		t.Fatal("missing q2")
	}
	context := newStreamContext(d, 100, false)
	context.chats = chats
	layout := layoutCard(nil, context.elicitationInputs(entry, false))
	messageRows := 0
	for _, row := range layout.rows {
		if strings.TrimSpace(row.text) == "x" {
			messageRows++
		}
	}
	if messageRows < 20000 {
		t.Fatalf("only %d laid out message rows", messageRows)
	}
}

func TestActiveShortPreviewClickDoesNotScrollOrPick(t *testing.T) {
	d := priorityDashboard()
	req := question("q1")
	req.Message = strings.Repeat("A long question body. ", 25)
	req.Fields[0].Kind = core.ElicitationFieldKindSingleSelect{Options: []core.ElicitationOption{{Value: "a", Title: "Alpha"}, {Value: "b", Title: "Beta"}}}
	mutableSessionDetail(d, "q1").pendingElicitations = []core.ElicitationRequest{req}
	serveFormCard(d, "q1", nil, &req)
	d.SetPriorityTab(PriorityTabNotifications)
	d.ShowPriority()
	active, answers := formChat("q1", req)
	chats := map[string]*chat.ActiveChat{"q1": active}
	terminal := newRatatuiTestTerminal(120, 11)
	lines := terminal.drawPriority(d, chats)
	for i := 0; i < 30 && !anyLineContains(lines, "Beta"); i++ {
		d.scrollNotification(1)
		lines = terminal.drawPriority(d, chats)
	}
	at := point(lines, "Beta")
	scroll := d.notifications.priority.current().scroll
	selection := chat.NewSelectionState()
	for _, event := range []tea.MouseMsg{leftButtonDown, leftButtonUp} {
		if handled, _ := d.RoutePriorityPreviewGesture(mouseAt(event, at), &selection); !handled {
			t.Fatal("preview click escaped")
		}
	}
	lines = terminal.drawPriority(d, chats)
	if d.notifications.priority.current().scroll != scroll || !anyLineContains(lines, "2  Beta") || anyLineContains(lines, "›  2  Beta") {
		t.Fatalf("active preview click changed the view: %s", strings.Join(lines, "\n"))
	}
	noAnswer(t, answers)
}

func TestDecisionsPreviewIndentedWideWordSelection(t *testing.T) {
	d, chats := expandedDecisionFixture()
	terminal := newRatatuiTestTerminal(100, 44)
	terminal.drawPriority(d, chats)
	width := 0
	for _, layout := range d.notifications.priority.current().layouts {
		if layout.inputs.request != nil && layout.inputs.sessionID == "q2" {
			width = layout.inputs.width
		}
	}
	if width == 0 {
		t.Fatal("missing preview")
	}
	req := mutableSessionDetail(d, "q2").pendingElicitations[0]
	req.Message = "  " + strings.Repeat("x", width+1)
	mutableSessionDetail(d, "q2").pendingElicitations = []core.ElicitationRequest{req}
	chats["q2"], _ = formChat("q2", req)
	lines := terminal.drawPriority(d, chats)
	at := point(lines, strings.Repeat("x", width-3))
	selection := chat.NewSelectionState()
	d.RoutePriorityPreviewGesture(mouseAt(leftButtonDown, at), &selection)
	d.RoutePriorityPreviewGesture(mouseAt(tea.MouseMotionMsg{Button: tea.MouseLeft}, uv.Pos(at.X+3, at.Y)), &selection)
	_, copied := d.RoutePriorityPreviewGesture(mouseAt(leftButtonUp, uv.Pos(at.X+3, at.Y)), &selection)
	if copied == nil {
		t.Fatal("indented preview message is not selectable")
	}
	generation, ok := copied.Surface.(chat.SurfaceIdNotificationText)
	if !ok {
		t.Fatalf("wrong selection surface %T", copied.Surface)
	}
	text, ok := d.NotificationSelectionText(uint64(generation), &copied.Range)
	if !ok || text != "xxxx" {
		t.Fatalf("copied %q, want xxxx", text)
	}
}

func TestDecisionsPreviewMultilineDescriptionCopyAcrossCards(t *testing.T) {
	d, chats := expandedDecisionFixture()
	delete(chats, "q1")
	req := mutableSessionDetail(d, "q2").pendingElicitations[0]
	kind := req.Fields[0].Kind.(core.ElicitationFieldKindSingleSelect)
	description := "first description\n\nsecond description"
	kind.Options[0].Description = &description
	req.Fields[0].Kind = kind
	mutableSessionDetail(d, "q2").pendingElicitations = []core.ElicitationRequest{req}
	chats["q2"], _ = formChat("q2", req)
	lines := newRatatuiTestTerminal(120, 44).drawPriority(d, chats)
	start := point(lines, "first description")
	end := point(lines, "Choose an option for q1")
	end.X += len("Choose an option for q1") - 1
	selection := chat.NewSelectionState()
	d.RoutePriorityPreviewGesture(mouseAt(leftButtonDown, start), &selection)
	d.RoutePriorityPreviewGesture(mouseAt(tea.MouseMotionMsg{Button: tea.MouseLeft}, end), &selection)
	_, copied := d.RoutePriorityPreviewGesture(mouseAt(leftButtonUp, end), &selection)
	if copied == nil {
		t.Fatal("multiline description selection failed")
	}
	generation, ok := copied.Surface.(chat.SurfaceIdNotificationText)
	if !ok {
		t.Fatalf("wrong surface %T", copied.Surface)
	}
	text, ok := d.NotificationSelectionText(uint64(generation), &copied.Range)
	if !ok || !strings.Contains(text, "first description\n\nsecond description") || !strings.Contains(text, "Choose an option for q1") {
		t.Fatalf("wrong copied text %q", text)
	}
}

func TestDecisionsPreviewCopyKeepsSoftWrappedMessageLogical(t *testing.T) {
	d, chats := expandedDecisionFixture()
	req := mutableSessionDetail(d, "q2").pendingElicitations[0]
	req.Message = strings.TrimSpace(strings.Repeat("longword ", 20))
	mutableSessionDetail(d, "q2").pendingElicitations = []core.ElicitationRequest{req}
	chats["q2"], _ = formChat("q2", req)
	terminal := newRatatuiTestTerminal(100, 44)
	lines := terminal.drawPriority(d, chats)
	at := point(lines, "longword longword")
	endY := at.Y
	for endY+1 < len(lines) && strings.Contains(lines[endY+1], "longword") {
		endY++
	}
	if endY == at.Y {
		t.Fatal("fixture did not soft-wrap")
	}
	line := strings.TrimRight(lines[endY], " │")
	endX := cellWidth(line) - 1
	selection := chat.NewSelectionState()
	if handled, _ := d.RoutePriorityPreviewGesture(mouseAt(leftButtonDown, at), &selection); !handled {
		t.Fatal("preview press escaped")
	}
	d.RoutePriorityPreviewGesture(mouseAt(tea.MouseMotionMsg{Button: tea.MouseLeft}, uv.Pos(endX, endY)), &selection)
	handled, copied := d.RoutePriorityPreviewGesture(mouseAt(leftButtonUp, uv.Pos(endX, endY)), &selection)
	if !handled || copied == nil {
		t.Fatal("preview message drag did not copy")
	}

	generation, ok := copied.Surface.(chat.SurfaceIdNotificationText)
	if !ok {
		t.Fatal("wrong selection surface")
	}
	text, ok := d.NotificationSelectionText(uint64(generation), &copied.Range)
	if !ok || text != req.Message {
		t.Fatalf("copied %q, want %q", text, req.Message)
	}
}

func TestDecisionsPreviewCopyKeepsSoftWrappedOptionLogical(t *testing.T) {
	d, chats := expandedDecisionFixture()
	req := mutableSessionDetail(d, "q2").pendingElicitations[0]
	kind := req.Fields[0].Kind.(core.ElicitationFieldKindSingleSelect)
	label := strings.TrimSpace(strings.Repeat("longoption ", 20))
	kind.Options[1].Title = label
	req.Fields[0].Kind = kind
	mutableSessionDetail(d, "q2").pendingElicitations = []core.ElicitationRequest{req}
	chats["q2"], _ = formChat("q2", req)
	terminal := newRatatuiTestTerminal(100, 44)
	lines := terminal.drawPriority(d, chats)
	at := point(lines, "longoption longoption")
	endY := at.Y
	for endY+1 < len(lines) && strings.Contains(lines[endY+1], "longoption") {
		endY++
	}
	if endY == at.Y {
		t.Fatal("option did not soft-wrap")
	}
	endX := cellWidth(strings.TrimRight(lines[endY], " │")) - 1
	selection := chat.NewSelectionState()
	if handled, _ := d.RoutePriorityPreviewGesture(mouseAt(leftButtonDown, at), &selection); !handled {
		t.Fatal("preview press escaped")
	}
	d.RoutePriorityPreviewGesture(mouseAt(tea.MouseMotionMsg{Button: tea.MouseLeft}, uv.Pos(endX, endY)), &selection)
	handled, copied := d.RoutePriorityPreviewGesture(mouseAt(leftButtonUp, uv.Pos(endX, endY)), &selection)
	if !handled || copied == nil {
		t.Fatal("option drag did not copy")
	}
	generation, ok := copied.Surface.(chat.SurfaceIdNotificationText)
	if !ok {
		t.Fatal("wrong selection surface")
	}
	text, ok := d.NotificationSelectionText(uint64(generation), &copied.Range)
	if !ok || text != label {
		t.Fatalf("copied %q, want %q", text, label)
	}
}

func TestCancelledPreviewPressReleaseDoesNothing(t *testing.T) {
	d, chats := expandedDecisionFixture()
	terminal := newRatatuiTestTerminal(120, 44)
	lines := terminal.drawPriority(d, chats)
	prompt := point(lines, "Choose an option for q2")
	at := uv.Pos(-1, -1)
	for y := prompt.Y + 1; y < len(lines); y++ {
		if strings.Contains(lines[y], "2  Second") {
			at = uv.Pos(cellColumn(lines[y], "2  Second"), y)
			break
		}
	}
	if at.X < 0 {
		t.Fatal("preview option missing")
	}
	activeCard := func() priorityCardKey {
		if active := d.notifications.priority.current().active; active != nil {
			return *active
		}
		return ""
	}
	before := activeCard()
	selection := chat.NewSelectionState()
	if handled, _ := d.RoutePriorityPreviewGesture(mouseAt(leftButtonDown, at), &selection); !handled {
		t.Fatal("preview press escaped")
	}
	// Focus loss (like a shortcut opening a dialog) cancels pointers mid-press.
	d.HandleEventResult(tea.BlurMsg{})
	if handled, _ := d.RoutePriorityPreviewGesture(mouseAt(leftButtonUp, at), &selection); !handled {
		t.Fatal("cancelled preview release reached another control")
	}
	if selection.OwnsPointer() {
		t.Fatal("cancelled press kept its selection")
	}
	if activeCard() != before {
		t.Fatal("cancelled press changed the active card")
	}
	lines = terminal.drawPriority(d, chats)
	if anyLineContains(lines, "›  2  Second") || anyLineContains(lines, "Confirm option 2") {
		t.Fatalf("cancelled press picked an option:\n%s", strings.Join(lines, "\n"))
	}
}

func TestActiveLoadingPreviewClickGuardsTheLiveForm(t *testing.T) {
	// The window belongs to the card: a live form for a question that
	// replaced the clicked one is guarded too.
	for _, replaced := range []bool{false, true} {
		t.Run(fmt.Sprintf("replaced=%v", replaced), func(t *testing.T) {
			activeLoadingPreviewClickGuardsTheLiveForm(t, replaced)
		})
	}
}

func activeLoadingPreviewClickGuardsTheLiveForm(t *testing.T, replaced bool) {
	d, chats := expandedDecisionFixture()
	clock := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	d.nowFunc = func() time.Time { return clock }
	req := mutableSessionDetail(d, "q1").pendingElicitations[0]
	delete(chats, "q1")
	terminal := newRatatuiTestTerminal(120, 44)
	lines := terminal.drawPriority(d, chats)
	if d.notifications.formArea != nil {
		t.Fatal("form shown before its conversation loaded")
	}
	press := point(lines, "Choose an option for q1")
	// Loading status leads the question, where a tall card revealed from
	// its top still shows it.
	if loading := point(lines, "Loading form…"); loading.Y >= press.Y {
		t.Fatalf("loading status follows the question:\n%s", strings.Join(lines, "\n"))
	}
	selection := chat.NewSelectionState()
	for _, kind := range []tea.MouseMsg{leftButtonDown, leftButtonUp} {
		if handled, _ := d.RoutePriorityPreviewGesture(mouseAt(kind, press), &selection); !handled {
			t.Fatal("loading preview click escaped")
		}
	}
	if replaced {
		req.ID += "-next"
		mutableSessionDetail(d, "q1").pendingElicitations = []core.ElicitationRequest{req}
		serveFormCard(d, "q1", nil, &req)
	}
	// The conversation attaches before the second click of a double-click.
	var answers *async.Unbounded[historyAnswer]
	chats["q1"], answers = formChat("q1", req)
	lines = terminal.drawPriority(d, chats)
	if d.notifications.formArea == nil {
		t.Fatal("live form did not replace the preview")
	}
	prompt := point(lines, "Choose an option for q1")
	at := uv.Pos(-1, -1)
	for y := prompt.Y + 1; y < len(lines); y++ {
		if strings.Contains(lines[y], "2  Second") {
			at = uv.Pos(cellColumn(lines[y], "2  Second"), y)
			break
		}
	}
	if at.X < 0 {
		t.Fatal("live option missing")
	}
	for _, kind := range []tea.MouseMsg{leftButtonDown, leftButtonUp} {
		event := mouseAt(kind, at)
		if handled, _ := d.RoutePriorityPreviewGesture(event, &selection); !handled {
			d.HandleNotificationFormEvent(chats, event)
		}
	}
	lines = terminal.drawPriority(d, chats)
	if anyLineContains(lines, "Confirm option 2") {
		t.Fatalf("second click of the double-click picked in the live form:\n%s", strings.Join(lines, "\n"))
	}
	// The window runs from the preview click and ignored clicks never renew
	// it: one just inside it is ignored, one just past it acts.
	clickOption := func() {
		for _, kind := range []tea.MouseMsg{leftButtonDown, leftButtonUp} {
			event := mouseAt(kind, at)
			if handled, _ := d.RoutePriorityPreviewGesture(event, &selection); !handled {
				d.HandleNotificationFormEvent(chats, event)
			}
		}
	}
	clock = clock.Add(chat.DoubleClickInterval)
	clickOption()
	if lines = terminal.drawPriority(d, chats); anyLineContains(lines, "Confirm option 2") {
		t.Fatalf("a click inside the window picked:\n%s", strings.Join(lines, "\n"))
	}
	clock = clock.Add(time.Millisecond)
	clickOption()
	if lines = terminal.drawPriority(d, chats); !anyLineContains(lines, "Confirm option 2") {
		t.Fatalf("a click past the preview click's window was ignored:\n%s", strings.Join(lines, "\n"))
	}
	noAnswer(t, answers)
}

func TestScrolledLoadingPreviewRevealsItsLiveForm(t *testing.T) {
	d, chats := expandedDecisionFixture()
	req := mutableSessionDetail(d, "q2").pendingElicitations[0]
	req.Message = strings.Repeat("A long question body that makes the loading preview tall. ", 100)
	mutableSessionDetail(d, "q2").pendingElicitations = []core.ElicitationRequest{req}
	delete(chats, "q2")
	terminal := newRatatuiTestTerminal(120, 24)
	terminal.drawPriority(d, chats)
	// The loading card has another card after it.
	d.movePriorityCard(-1)
	lines := terminal.drawPriority(d, chats)
	if !anyLineContains(lines, "Loading form…") {
		t.Fatalf("q2 is not the active loading card:\n%s", strings.Join(lines, "\n"))
	}
	// Read down into the tall preview, then the conversation attaches.
	d.scrollNotification(45)
	terminal.drawPriority(d, chats)
	var answers *async.Unbounded[historyAnswer]
	chats["q2"], answers = formChat("q2", req)
	lines = terminal.drawPriority(d, chats)
	if d.notifications.formArea == nil {
		t.Fatalf("the first live frame left the form out of view:\n%s", strings.Join(lines, "\n"))
	}
	// The window moved only as far as the form needs: coming from below, the
	// form's first row is the window's first, with none of the card above it.
	if above := lines[d.notifications.formArea.Min.Y-1]; strings.Contains(above, "┃") {
		t.Fatalf("the handoff scrolled past the form to its heading:\n%s", strings.Join(lines, "\n"))
	}
	noAnswer(t, answers)
}

func TestOpeningLiveDecisionWithoutPreviewRespondsImmediately(t *testing.T) {
	d, chats := expandedDecisionFixture()
	terminal := newRatatuiTestTerminal(120, 44)
	lines := terminal.drawPriority(d, chats)
	prompt := point(lines, "Choose an option for q1")
	at := uv.Pos(-1, -1)
	for y := prompt.Y + 1; y < len(lines); y++ {
		if strings.Contains(lines[y], "2  Second") {
			at = uv.Pos(cellColumn(lines[y], "2  Second"), y)
			break
		}
	}
	if at.X < 0 {
		t.Fatal("live option missing")
	}
	selection := chat.NewSelectionState()
	for _, kind := range []tea.MouseMsg{leftButtonDown, leftButtonUp} {
		event := mouseAt(kind, at)
		if handled, _ := d.RoutePriorityPreviewGesture(event, &selection); handled {
			t.Fatal("ordinary live click was suppressed")
		}
		if _, routed := d.HandleNotificationFormEvent(chats, event); !routed {
			t.Fatal("live option did not receive click")
		}
	}
	lines = terminal.drawPriority(d, chats)
	if !anyLineContains(lines, "Confirm option 2") {
		t.Fatalf("ordinary live option did not pick: %s", strings.Join(lines, "\n"))
	}
}

func TestActivityPreviewSelectionAndHeaderBand(t *testing.T) {
	d := priorityDashboard()
	setDecisionCardsForTest(d, []core.DecisionCard{decisionAt("preview_decision", "d1", 1)})
	message := strings.Repeat("Preview words wrap across this message. ", 30)
	setUpdateBodyForTest(d, "q2", message)
	d.focusPriorityCard(priorityKeyOfSession(d, PriorityTabActivity, "q1"))
	terminal := newRatatuiTestTerminal(100, 45)
	lines := terminal.drawPriority(d, nil)
	start := point(lines, "Preview words")
	endRow := -1
	for y := start.Y; y < len(lines); y++ {
		if strings.Contains(lines[y], chat.ThemeGlyphs().Ellipsis) {
			endRow = y
			break
		}
	}
	if endRow != start.Y+4 {
		t.Fatalf("preview ends at %d, starts at %d", endRow, start.Y)
	}
	end := uv.Pos(strings.Index(lines[endRow], chat.ThemeGlyphs().Ellipsis), endRow)
	// The fixture is ASCII before the ellipsis, but the rail is not; count cells.
	end.X = cellColumn(lines[endRow], chat.ThemeGlyphs().Ellipsis)
	selection := chat.NewSelectionState()
	selection.OnMouseDown(start.X, start.Y, d.FrameSurfaces())
	selection.OnMouseDrag(end.X, end.Y, d.FrameSurfaces())
	action := selection.OnMouseUp(end.X, end.Y, d.FrameSurfaces())
	copied, ok := action.(chat.SelectionActionCopyRequested)
	if !ok {
		t.Fatalf("preview copy: %#v", action)
	}
	generation, ok := copied.Surface.(chat.SurfaceIdNotificationText)
	if !ok {
		t.Fatal("preview did not use stream selection")
	}
	text, ok := d.NotificationSelectionText(uint64(generation), &copied.Range)
	if !ok || strings.Contains(text, "\n") || strings.Contains(text, chat.ThemeGlyphs().Ellipsis) || !strings.HasPrefix(message, text) || len(text) >= len(message) {
		t.Fatalf("copied %q", text)
	}
	lastStart := uv.Pos(start.X, endRow)
	selection = chat.NewSelectionState()
	selection.OnMouseDown(lastStart.X, lastStart.Y, d.FrameSurfaces())
	selection.OnMouseDrag(end.X, end.Y, d.FrameSurfaces())
	lastAction := selection.OnMouseUp(end.X, end.Y, d.FrameSurfaces())
	lastCopy, ok := lastAction.(chat.SelectionActionCopyRequested)
	if !ok {
		t.Fatalf("last row copy: %#v", lastAction)
	}
	lastText, ok := d.NotificationSelectionText(uint64(generation), &lastCopy.Range)
	if !ok || !strings.HasSuffix(text, lastText) || strings.Contains(lastText, chat.ThemeGlyphs().Ellipsis) {
		t.Fatalf("last row copied %q from %q", lastText, text)
	}
	decision := point(lines, "Which storage backend")
	selection = chat.NewSelectionState()
	selection.OnMouseDown(decision.X, decision.Y, d.FrameSurfaces())
	selection.OnMouseDrag(decision.X+19, decision.Y, d.FrameSurfaces())
	decisionAction := selection.OnMouseUp(decision.X+19, decision.Y, d.FrameSurfaces())
	decisionCopy, ok := decisionAction.(chat.SelectionActionCopyRequested)
	if !ok {
		t.Fatalf("decision preview copy: %#v", decisionAction)
	}
	decisionText, ok := d.NotificationSelectionText(uint64(generation), &decisionCopy.Range)
	if !ok || decisionText != "Which storage backen" {
		t.Fatalf("decision preview copied %q", decisionText)
	}
	for _, title := range []string{"Older question · hel", "Newest question · hel", "Decider d1"} {
		p := point(lines, title)
		style := chat.CellStyle(terminal.buffer.CellAt(p.X, p.Y))
		if chat.ReverseVideo() {
			if !style.AddModifier.Contains(chat.ModifierReversed) {
				t.Fatalf("%s is not reversed", title)
			}
		} else if style.Bg != chat.ThemePalette().SurfaceRaised {
			t.Fatalf("%s has background %v", title, style.Bg)
		}
	}
}

// Whitespace and wide glyphs can make a truncated source rewrap to fewer
// rows; selection must retain the actual layout at every pane width.
func TestActivityPreviewSelectionKeepsWrappedRows(t *testing.T) {
	rng := rand.New(rand.NewSource(431))
	characters := []string{"a", "b", " ", " ", "界", "é"}
	for width := 1; width <= 80; width++ {
		for range 100 {
			var text strings.Builder
			for range 120 {
				text.WriteString(characters[rng.Intn(len(characters))])
			}
			layout := layoutCard(nil, cardInputs{
				cardContent:      cardContent{cardContentFacts: cardContentFacts{cardSurface: cardSurface{width: width}, text: text.String()}},
				cardSurroundings: cardSurroundings{chained: true, preview: true},
			})
			if len(layout.text.Rows()) != len(layout.rows) {
				t.Fatalf("width %d, input %q: %d selection rows, %d painted rows", width, text.String(), len(layout.text.Rows()), len(layout.rows))
			}
		}
	}
}

func TestPriorityClickDeselect(t *testing.T) {
	d := priorityDashboard()
	d.focus = FocusNotifications
	first := d.priorityDeck()[0].item.SessionID
	d.focusPriorityCard(d.priorityDeck()[0].key())
	clickCard := func(key priorityCardKey) {
		t.Helper()
		drawn(d, 140, 80)
		control := SurfaceControlPriority{Kind: priorityControlCard, ItemID: string(key)}
		header, ok := d.surfaceForm.ControlArea(control)
		if !ok {
			t.Fatalf("no header for %v", key)
		}
		paneControlsClick(d, uv.Pos(header.Min.X+2, header.Min.Y))
	}
	click := func(session string) {
		t.Helper()
		clickCard(priorityKeyOfSession(d, d.PriorityTab(), session))
	}
	click(first)
	if !d.notifications.priority.current().collapsed || d.activeNotification() != nil {
		t.Fatal("click did not deselect")
	}
	click(first)
	if d.notifications.priority.current().collapsed || d.activeNotification().item.SessionID != first {
		t.Fatal("click did not select")
	}
	click(first)
	deck := d.priorityDeck()
	next := deck[d.priorityActiveIndex(deck)+1].key()
	d.HandleKey(altKey(']'))
	if d.notifications.priority.current().collapsed || d.activeNotification().key() != next {
		t.Fatal("Alt+] did not select next card")
	}
	// With no card beyond the collapsed one (a lone card, or the last), the
	// keyboard still selects it again.
	last := deck[len(deck)-1].key()
	d.focusPriorityCard(last)
	clickCard(last)
	if !d.notifications.priority.current().collapsed {
		t.Fatal("click did not deselect the last card")
	}
	// The footer and palette offer what is available: reselecting at the end
	// of the stream, and scrolling, which moves the whole stream.
	offered := available(d, nil)
	if !slices.Contains(offered, CommandIdPriorityNextCard) {
		t.Fatal("Alt+] is not offered with nothing selected at the end of the stream")
	}
	if !slices.Contains(offered, CommandIdNotificationScrollDown) {
		t.Fatal("Alt+Down is not offered with nothing selected")
	}
	d.HandleKey(altKey(']'))
	if d.notifications.priority.current().collapsed || d.activeNotification().key() != last {
		t.Fatal("Alt+] did not reselect the last card")
	}
	// On Activity, clicking an active decision row collapses it; removing it
	// while collapsed leaves nothing selected. On Notifications, switching
	// away clears a context shortcut armed on the card.
	setDecisionCardsForTest(d, []core.DecisionCard{decisionAt("gone", "d1", 1)})
	gone := priorityCardKey(core.PriorityDecisionItemID("gone"))
	if !d.focusPriorityCard(gone) {
		t.Fatal("decision card is not on Activity")
	}
	clickCard(gone)
	if !d.notifications.priority.current().collapsed {
		t.Fatal("click did not deselect the Activity decision row")
	}
	// A deselected card that leaves the stream leaves nothing selected.
	setDecisionCardsForTest(d, nil)
	drawn(d, 140, 80)
	if !d.notifications.priority.current().collapsed || d.activeNotification() != nil {
		t.Fatal("a card was selected when the deselected one left")
	}
	setDecisionCardsForTest(d, []core.DecisionCard{decisionAt("dec_1", "d1", 40)})
	d.SetPriorityTab(PriorityTabNotifications)
	dec1 := priorityCardKey(core.PriorityDecisionItemID("dec_1"))
	d.focusPriorityCard(dec1)
	d.HandleKey(altKey('q'))
	if d.notifications.decisions.qaArmed == "" {
		t.Fatal("Alt+q did not arm the context shortcut on Notifications")
	}
	clickCard(dec1)
	if d.notifications.priority.current().collapsed || d.activeNotification() == nil {
		t.Fatal("decision deselected on Notifications")
	}
	d.SetPriorityTab(PriorityTabActivity)
	if d.notifications.decisions.qaArmed != "" {
		t.Fatal("switching tabs kept the context shortcut armed")
	}
}

func TestPriorityHeaderCollapseOrder(t *testing.T) {
	// Two borders, one action row and three list rows leave these band slots.
	base := 2 + sessionActionsHeight + 3
	for _, tc := range []struct {
		space, rows, gap int
		pad              bool
	}{
		// The spacer goes first, then the padding, each needing room for a
		// whole session entry. The decision preview stays while the list
		// keeps a heading and a clickable title (space 1 is a seven-row pane).
		{4, 3, 1, true}, {3, 3, 0, true}, {2, 2, 0, false}, {1, 2, 0, false}, {0, 1, 0, false},
	} {
		rows, gap, pad := priorityHeaderLayout(base+tc.space, 3, false, false, true, 1)
		if rows != tc.rows || gap != tc.gap || pad != tc.pad {
			t.Errorf("space %d: got %d, %d, %v", tc.space, rows, gap, pad)
		}
	}
}

func TestServedDecisionAttentionDoesNotCreateNotification(t *testing.T) {
	d := priorityDashboard()
	setDecisionCardsForTest(d, []core.DecisionCard{decisionAt("decision", "d1", 1)})
	serveAttention(d, []string{"d1"}, core.SessionAttentionNeedsInput)
	projectTestPriority(d)
	for _, entry := range d.priorityEntries(PriorityTabNotifications) {
		if entry.item.SessionID == "d1" && entry.item.Kind != core.PriorityKindDecision {
			t.Fatal("served decision attention created a duplicate notification")
		}
	}
	d.submitNotificationTarget("d1", core.NotificationDismissalFailure{Value: core.FailureIdentity{Generation: 1}})
	if got := servedPresentationAttention(d, "d1"); got != AttentionLevelWaiting {
		t.Fatalf("pending dismissal masked open decision: %v", got)
	}
	setDecisionCardsForTest(d, nil)
	if got := servedPresentationAttention(d, "d1"); got != AttentionLevelWaiting {
		t.Fatalf("pending failure dismissal masked a request: %v", got)
	}
	serveAttention(d, []string{"d1"}, core.SessionAttentionImportant)
	if got := servedPresentationAttention(d, "d1"); got != AttentionLevelImportant {
		t.Fatalf("pending failure dismissal masked a reply: %v", got)
	}
}

func TestWorkCompleteGoToSessionAcknowledgesDisplayedEpisode(t *testing.T) {
	d := priorityDashboard()
	workCompleteForTest(d, "d1", "later", 200)
	d.SetPriorityTab(PriorityTabNotifications)
	d.ShowPriority()
	d.focus = FocusNotifications
	drawn(d, 140, 90)
	area, ok := d.surfaceForm.ControlArea(notificationControlOf(d, CommandIdNotificationOpen, "d1"))
	if !ok {
		t.Fatal("later work missing")
	}
	open, ok := paneControlsClick(d, uv.Pos(area.Min.X+1, area.Min.Y)).(DashboardActionPriorityAction)
	want := core.PriorityActionRequest{SessionID: "d1", ItemID: core.PriorityTurnItemID("d1", "later"), Action: core.PriorityActionAcknowledgeWork, EpisodeID: "later"}
	if !ok || open.OpenSession == nil || open.Request != want || open.Incarnation != testPriorityIncarnation {
		t.Fatalf("go to session: %#v, want %#v", open, want)
	}
}

func TestWorkCompleteCardActionsAndIndependentDismissal(t *testing.T) {
	d := priorityDashboard()
	workCompleteForTest(d, "d1", "episode-1", 100)
	d.SetPriorityTab(PriorityTabNotifications)
	d.ShowPriority()
	d.focus = FocusNotifications
	deck := d.priorityDeck()
	idx := slices.IndexFunc(deck, func(e NotificationEntry) bool { return e.item.EpisodeID == "episode-1" })
	if idx < 0 {
		t.Fatal("work complete missing from Notifications")
	}
	entry := deck[idx]
	if !d.focusPriorityCard(entry.key()) {
		t.Fatal("cannot focus work complete")
	}
	lines := drawn(d, 140, 90)
	for _, command := range []CommandId{CommandIdNotificationSuspend, CommandIdNotificationOpen, CommandIdNotificationClear, CommandIdNotificationSkip, CommandIdNotificationIgnoreSession} {
		control := SurfaceControlNotification{Command: command, ItemID: string(entry.key())}
		if _, ok := d.surfaceForm.ControlArea(control); !ok {
			t.Fatalf("missing %v\n%s", command, strings.Join(lines, "\n"))
		}
	}
	// The selected sidebar session is unrelated to the card's owner.
	selected, _ := d.SelectedSessionID()
	if selected == "d1" {
		t.Fatal("fixture selected the card's session")
	}
	control := SurfaceControlNotification{Command: CommandIdNotificationSuspend, ItemID: string(entry.key())}
	area, _ := d.surfaceForm.ControlArea(control)
	if action, ok := paneControlsClick(d, uv.Pos(area.Min.X+1, area.Min.Y)).(DashboardActionSuspendPreflight); !ok || action.SessionID != "d1" {
		t.Fatalf("suspend: %#v", action)
	}
	if mode, ok := d.mode.(ModeConfirm); !ok {
		t.Fatalf("confirmation: %#v", d.mode)
	} else if _, ok := mode.confirmation.(ConfirmationSuspendSession); !ok {
		t.Fatalf("confirmation: %#v", mode)
	}
}

func TestIgnoreWorkCompleteInNotificationsOnly(t *testing.T) {
	d := priorityDashboard()
	workCompleteForTest(d, "d1", "one", 100)
	d.SetPriorityTab(PriorityTabNotifications)
	d.ShowPriority()
	drawn(d, 140, 90)
	control := notificationControlOf(d, CommandIdNotificationIgnoreSession, "d1")
	area, ok := d.surfaceForm.ControlArea(control)
	if !ok {
		t.Fatal("missing Ignore")
	}
	action := paneControlsClick(d, uv.Pos(area.Min.X+1, area.Min.Y))
	if action != (DashboardActionSetSessionNotificationsIgnored{SessionID: "d1", NotificationIgnoreChange: core.NotificationIgnoreChange{Ignored: true, WorkCompleteOnly: true}}) {
		t.Fatalf("ignore: %#v", action)
	}
	d.state.Mut().Sessions.GetMut("d1").WorkCompleteIgnored = true
	for _, id := range []string{"one", "two"} {
		workCompleteForTest(d, "d1", id, 200)
		if _, _, shown := d.newestDecisionPreview(); shown || d.priorityDecisionCount() != 0 || len(d.priorityDeck()) != 0 {
			t.Fatalf("ignored episode %s still in Notifications", id)
		}
	}
	d.SetPriorityTab(PriorityTabActivity)
	if !slices.ContainsFunc(d.priorityDeck(), func(e NotificationEntry) bool { return e.item.EpisodeID == "two" }) {
		t.Fatal("ignore hid the next completion from Activity")
	}
	d.SelectActiveSession("d1")
	if !slices.ContainsFunc(sessionMenuEntries(d), func(e PaletteEntry) bool { return e.id == CommandIdShowWorkComplete }) {
		t.Fatal("missing restore command")
	}
	if got := d.DispatchCommand(CommandIdShowWorkComplete); got != (DashboardActionSetSessionNotificationsIgnored{SessionID: "d1", NotificationIgnoreChange: core.NotificationIgnoreChange{WorkCompleteOnly: true}}) {
		t.Fatalf("restore: %#v", got)
	}
}

func TestWorkCompleteReplyDismissAndSkip(t *testing.T) {
	d := priorityDashboard()
	workCompleteForTest(d, "d1", "ep", 100)
	d.SetPriorityTab(PriorityTabNotifications)
	d.ShowPriority()
	d.focus = FocusNotifications
	deck := d.priorityDeck()
	idx := slices.IndexFunc(deck, func(e NotificationEntry) bool { return e.item.EpisodeID == "ep" })
	if idx < 0 {
		t.Fatal("missing work complete")
	}
	entry := deck[idx]
	d.focusPriorityCard(entry.key())
	gesture := d.gestureForNotification(&entry, CommandIdNotificationSend)
	gesture.text = "follow up"
	if action, ok := d.activateNotification(&entry, gesture).(DashboardActionNotificationReply); !ok || action.SessionID != "d1" || action.Prompt.Payload.Text != "follow up" {
		t.Fatalf("reply: %#v", action)
	}
	drawn(d, 140, 90)
	gesture = d.gestureForNotification(&entry, CommandIdNotificationSkip)
	if _, ok := d.activateNotification(&entry, gesture).(DashboardActionNotificationSkip); !ok {
		t.Fatal("skip did not defer work complete")
	}
	d.focusPriorityCard(entry.key())
	drawn(d, 140, 90)
	gesture = d.gestureForNotification(&entry, CommandIdNotificationClear)
	dismiss, ok := d.activateNotification(&entry, gesture).(DashboardActionPriorityAction)
	want := core.PriorityActionRequest{SessionID: "d1", ItemID: core.PriorityTurnItemID("d1", "ep"), Action: core.PriorityActionDismiss}
	if !ok || dismiss.Request != want || dismiss.Incarnation != testPriorityIncarnation || dismiss.OpenSession != nil {
		t.Fatalf("dismiss: %#v, want %#v", dismiss, want)
	}
	if d.notificationDismissalPending("d1") {
		t.Fatal("work complete dismissal masked notifications")
	}
}

func TestGlideQuestionDismissControls(t *testing.T) {
	d := priorityDashboard()
	target := core.NotificationDismissalStack{Revision: 42}
	var targets core.SnapshotMap[string, core.NotificationDismissal]
	targets.Insert("q1", target)
	d.SetNotificationDismissals(targets)
	if _, _, ok := d.newestDecisionPreview(); ok || d.priorityDecisionCount() != 0 {
		t.Fatal("inferred question appeared in the Notifications sidebar")
	}
	d.SetPriorityTab(PriorityTabActivity)
	d.ShowPriority()
	d.focus = FocusNotifications
	d.focusPriorityCard(priorityKeyOfSession(d, PriorityTabActivity, "q1"))
	lines := drawn(d, 140, 90)
	if _, ok := d.surfaceForm.ControlArea(notificationControlOf(d, CommandIdNotificationOpen, "q1")); !ok {
		t.Fatalf("missing Open: %s", strings.Join(lines, "\n"))
	}
	for _, cmd := range []CommandId{CommandIdNotificationSuspend, CommandIdNotificationClear} {
		if _, ok := d.surfaceForm.ControlArea(notificationControlOf(d, cmd, "q1")); ok {
			t.Fatalf("question offered %v", cmd)
		}
	}
	requireDashboardAction(t, d.notificationAction(CommandIdNotificationClear), DashboardActionNone{})
}

func TestDecisionKindsAndWorkCompleteSuppression(t *testing.T) {
	d := priorityDashboard()
	detail := mutableSessionDetail(d, "q1")
	detail.pendingElicitations = []core.ElicitationRequest{booleanQuestion("q1", false)}
	ordinal := uint64(1)
	detail.pendingElicitationsAppliedEventOrdinal = &ordinal
	setDecisionCardsForTest(d, []core.DecisionCard{decisionAt("decision", "d1", 40)})
	workCompleteForTest(d, "d2", "ep", 50)
	all, decisions := d.priorityCounts()
	if all != 5 || decisions != 3 {
		t.Fatalf("counts %d, %d", all, decisions)
	}
	seen := map[core.PriorityItemKind]bool{}
	for _, entry := range d.priorityEntries(PriorityTabNotifications) {
		seen[entry.item.Kind] = true
	}
	if len(seen) != 3 {
		t.Fatalf("kinds = %v", seen)
	}
	d.SetPriorityTab(PriorityTabNotifications)
	d.ShowPriority()
	d.focus = FocusNotifications
	// Skip defers in the order skipped: three skips visit three different cards.
	skipped := map[string]bool{}
	for range 3 {
		drawn(d, 140, 90)
		entry := d.activeNotification()
		if entry == nil {
			t.Fatal("empty Notifications deck")
		}
		if skipped[entry.item.ID] {
			t.Fatalf("skip repeated %q before visiting all cards", entry.item.ID)
		}
		skipped[entry.item.ID] = true
		if _, ok := d.HandleKey(altKey('s')).(DashboardActionNotificationSkip); !ok {
			t.Fatalf("%q did not skip", entry.item.ID)
		}
	}
	// A decision on the same session suppresses a completion notice.
	setDecisionCardsForTest(d, []core.DecisionCard{decisionAt("decision", "d2", 40)})
	for _, entry := range d.priorityEntries(PriorityTabNotifications) {
		if entry.item.SessionID == "d2" && entry.item.Kind == core.PriorityKindFollowUp {
			t.Fatal("decision did not suppress completion")
		}
	}
}

func TestWorkCompleteDismissalDoesNotMaskAnUpdate(t *testing.T) {
	d := priorityDashboard()
	serveAttention(d, []string{"d1"}, core.SessionAttentionImportant)
	setActivityAtForTest(d, "d1", 40)
	workCompleteForTest(d, "d1", "ep", 50)
	target := core.NotificationDismissalWorkComplete{EpisodeID: "ep"}
	d.submitNotificationTarget("d1", target)
	if servedPresentationAttention(d, "d1") != AttentionLevelImportant {
		t.Fatal("work dismissal hid update attention")
	}
	count := 0
	for _, entry := range d.priorityEntries(PriorityTabActivity) {
		if entry.item.SessionID == "d1" && entry.item.Kind == core.PriorityKindUpdate {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("updates during pending dismissal: %d", count)
	}
	d.NotificationDismissalFinished("d1", target, 1, nil)
	if servedPresentationAttention(d, "d1") != AttentionLevelImportant {
		t.Fatal("an accepted work dismissal hid update attention")
	}
}

func TestWorkCompleteActivityHasNoSkip(t *testing.T) {
	d := priorityDashboard()
	workCompleteForTest(d, "d1", "ep", 1000)
	d.ShowPriority()
	d.SetPriorityTab(PriorityTabActivity)
	d.focus = FocusNotifications
	key := priorityCardKey(core.PriorityTurnItemID("d1", "ep"))
	d.focusPriorityCard(key)
	lines := drawn(d, 140, 90)
	if !anyLineContains(lines, "Work complete") || !anyLineContains(lines, "Agent has finished its work") {
		t.Fatal("work complete summary missing")
	}
	if _, ok := d.surfaceForm.ControlArea(SurfaceControlNotification{Command: CommandIdNotificationSkip, ItemID: string(key)}); ok {
		t.Fatal("Activity offered Skip")
	}
}

func TestPriorityBandPreviewPrefersDecisionOverNewerWorkComplete(t *testing.T) {
	d := decisionFixtureDashboard()
	now := decisionFixtureNow.UnixMilli()
	card := decisionAt("dec_open", "d1", now-60_000)
	setDecisionCardsForTest(d, []core.DecisionCard{card})
	workCompleteForTest(d, "d2", "ep-new", now-1_000)
	title, recency, ok := d.newestDecisionPreview()
	if !ok || title != card.Headline || recency != card.CreatedAtMs {
		t.Fatalf("preview = (%q, %d, %v), want open decision (%q, %d, true)", title, recency, ok, card.Headline, card.CreatedAtMs)
	}
	deck := d.priorityEntries(PriorityTabNotifications)
	if len(deck) == 0 || deck[len(deck)-1].decision == nil || deck[len(deck)-1].decision.DecisionID != card.DecisionID {
		t.Fatalf("Notifications deck first card = %+v, want open decision %q ahead of newer Work Complete", deck[len(deck)-1], card.DecisionID)
	}
	// Once the Decision Card clears, an older waiting question still precedes Work Complete.
	setDecisionCardsForTest(d, nil)
	title, _, ok = d.newestDecisionPreview()
	if !ok || title == "Agent has finished its work" {
		t.Fatalf("preview after decision cleared = (%q, %v), want waiting question ahead of Work Complete", title, ok)
	}
	deck = d.priorityEntries(PriorityTabNotifications)
	if len(deck) == 0 || deck[len(deck)-1].item.Kind == core.PriorityKindFollowUp {
		t.Fatalf("Notifications deck first card after decision cleared = %+v, want waiting question ahead of Work Complete", deck[len(deck)-1])
	}
	// With only Work Complete waiting, the preview shows it.
	onlyWork := decisionCardOnlyDashboard()
	workCompleteForTest(onlyWork, "d1", "ep-only", now-1_000)
	title, recency, ok = onlyWork.newestDecisionPreview()
	if !ok || title != "Agent has finished its work" || recency != now-1_000 {
		t.Fatalf("work-complete-only preview = (%q, %d, %v)", title, recency, ok)
	}
}

func TestWorkCompleteActivityTracksEpisodeChanges(t *testing.T) {
	d := priorityDashboard()
	d.priorityTotals() // Build the queue before the verdict arrives.
	workCompleteForTest(d, "d1", "ep", 1000)
	hasLiveEpisode := func() bool {
		return slices.ContainsFunc(d.priorityEntries(PriorityTabActivity), func(e NotificationEntry) bool {
			return e.item.EpisodeID == "ep" && !e.item.Historical
		})
	}
	if !hasLiveEpisode() {
		t.Fatal("new episode missing from Activity")
	}
	v := d.verdict("d1")
	v.WorkComplete = nil
	d.setSessionVerdict("d1", v)
	projectTestPriority(d)
	if hasLiveEpisode() {
		t.Fatal("cleared episode still live in Activity")
	}
}

// Hard-won: #2395: a kept row copied the wrong columns after a message changed to one with the same text but another wrap indent.
func TestPriorityCopyAfterMessageChangeMatchesAFreshDraw(t *testing.T) {
	surfaces := map[string]func(r *priorityReuseRig){
		"activity":  func(r *priorityReuseRig) { r.d.SetPriorityTab(PriorityTabActivity) },
		"decisions": func(r *priorityReuseRig) { r.d.SetPriorityTab(PriorityTabNotifications) },
		"conversation": func(r *priorityReuseRig) {
			r.conversation = true
			r.d.ShowSession()
			r.d.SelectActiveSession("d1")
		},
	}
	// open is a dashboard of one answer and one Decision Card.
	open := func(surface func(r *priorityReuseRig)) *priorityReuseRig {
		r := newPriorityReuseRig()
		r.w = 16
		isAnswer := func(item core.PriorityItem) bool { return item.ID == "p0" }
		isDecision := func(item core.PriorityItem) bool { return item.ID == core.PriorityDecisionItemID("da") }
		r.act = r.act[slices.IndexFunc(r.act, isAnswer):][:1]
		r.dec = r.dec[slices.IndexFunc(r.dec, isDecision):][:1]
		r.cards = r.cards[:1]
		r.publish()
		surface(r)
		return r
	}
	show := func(r *priorityReuseRig, message string) {
		r.d.notifications.messages[notificationMessageKey{sessionID: "i1", item: "m0", ordinal: 1}] = notificationMessage{text: &message}
		r.cards[0].Summary = message
		r.publish()
		r.frame()
	}
	// copies is what each cell copies alone, and with all that follows it up to
	// the end of the next row.
	copies := func(r *priorityReuseRig) []string {
		rows := r.d.notifications.textRows
		if rows == nil {
			t.Fatal("nothing can be selected")
		}
		var all []string
		for row := range rows.Rows() {
			for col := range r.w {
				start := chat.ContentPos{Row: row, Col: col}
				for _, end := range []chat.ContentPos{start, {Row: row + 1, Col: r.w - 1}} {
					text := rows.SelectionText(&chat.SelectionRange{Start: start, End: end})
					all = append(all, fmt.Sprintf("%v to %v: %q", start, end, text))
				}
			}
		}
		return all
	}
	for name, surface := range surfaces {
		for _, pair := range [][2]string{
			{"- ab cd ef gh ij kl", "• ab cd ef gh ij kl"},
			{"1. ab cd ef gh ij kl", "1\\. ab cd ef gh ij kl"},
			{"- 界界界界界界界界界界", "• 界界界界界界界界界界"},
			{"- abcdefghijklmnopqrstuvwxyz", "• abcdefghijklmnopqrstuvwxyz"},
			// The accent joins its letter only when one span holds both.
			{"ab e**\u0301x** cd ef", "ab e\u0301x cd ef"},
		} {
			for _, change := range [][2]string{pair, {pair[1], pair[0]}} {
				kept, fresh := open(surface), open(surface)
				show(kept, change[0])
				show(kept, change[1])
				show(fresh, change[1])
				got, want := copies(kept), copies(fresh)
				if len(got) != len(want) {
					t.Fatalf("%s: %q to %q: %d copies, want %d", name, change[0], change[1], len(got), len(want))
				}
				for i := range want {
					if got[i] != want[i] {
						t.Errorf("%s: %q to %q: copied %s, want %s", name, change[0], change[1], got[i], want[i])
						break
					}
				}
			}
		}
	}
}

func TestPriorityClippedFormStripsTerminalEscapes(t *testing.T) {
	const red = "\x1b]0;OSC-TITLE\x07\x1b[31mred\x1b[0m"
	dashboard, chats, _ := inlineFormStream(t, "Choose "+red+" now")
	title := "Allow " + red + " here"
	mutableSessionDetail(dashboard, "q1").pendingElicitations[0].Title = &title
	dashboard.SetPriorityTab(PriorityTabNotifications)
	terminal := newRatatuiTestTerminal(120, 15)
	terminal.drawPriority(dashboard, chats)
	if dashboard.notifications.formArea == nil {
		t.Fatal("expected a live inline form before scrolling")
	}
	dashboard.scrollNotification(-4)
	lines := terminal.drawPriority(dashboard, chats)
	if dashboard.notifications.formArea != nil {
		t.Fatal("scroll did not clip the inline form")
	}
	text := strings.Join(lines, "\n")
	if !strings.Contains(text, "Allow red here") || !strings.Contains(text, "Choose red now") ||
		strings.Contains(text, "OSC-TITLE") || strings.Contains(text, "[31m") || strings.Contains(text, "[0m") {
		t.Fatalf("unexpected clipped form:\n%s", text)
	}
}
