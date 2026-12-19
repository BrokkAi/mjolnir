package tui

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

func activityStreamCards() *core.SnapshotMap[string, wiretypes.NotificationCard] {
	cards := core.NewSnapshotMap[string, wiretypes.NotificationCard]()
	entry := func(ordinal uint64, at int64, message string) core.NotificationStackEntry {
		return core.NotificationStackEntry{CompletedOrdinal: ordinal, CompletedAtMs: at,
			Kind: core.NotificationKindImportant, Message: core.EntryMessageFound{Value: message}}
	}
	cards.Insert("q1", wiretypes.NotificationCard{SinceMs: 10, Badge: core.NotificationKindImportant,
		Entries:   []core.NotificationStackEntry{entry(1, 10, "first"), entry(2, 30, "third")},
		Dismissal: core.NotificationDismissalReadThrough{Value: 2}})
	cards.Insert("i1", wiretypes.NotificationCard{SinceMs: 20, Badge: core.NotificationKindImportant,
		Entries:   []core.NotificationStackEntry{entry(1, 20, "second"), entry(2, 30, "tie")},
		Dismissal: core.NotificationDismissalReadThrough{Value: 2}})
	return &cards
}

func TestActivityStreamMergesEventsAndPreservesTheirTargets(t *testing.T) {
	d := notificationsPaneDashboard()
	setNotificationCardsForTest(d, activityStreamCards())
	deck := d.priorityDeck()
	want := []struct {
		session, message string
		at               int64
	}{
		{"q1", "first", 10}, {"i1", "second", 20}, {"q1", "third", 30}, {"i1", "tie", 30},
	}
	if len(deck) != len(want) {
		t.Fatalf("got %d events, want %d", len(deck), len(want))
	}
	keys := make([]priorityCardKey, len(deck))
	for i, entry := range deck {
		if entry.item.SessionID != want[i].session || entry.item.Message == nil || entry.item.Message.MessageID != want[i].message || entry.item.CreatedAtMs != want[i].at {
			t.Fatalf("event %d: %+v, want %+v", i, entry.item, want[i])
		}
		keys[i] = entry.key()
	}
	if keys[0] == keys[2] || keys[1] == keys[3] {
		t.Fatalf("events share a target: %v", keys)
	}
	if !d.focusPriorityCard(keys[0]) {
		t.Fatal("cannot select first event")
	}
	setNotificationCardsForTest(d, activityStreamCards())
	var again []priorityCardKey
	for _, entry := range d.priorityDeck() {
		again = append(again, entry.key())
	}
	if !slices.Equal(keys, again) {
		t.Fatalf("republication reordered events: %v -> %v", keys, again)
	}
	if got := d.notifications.priority.current().active; got == nil || *got != keys[0] {
		t.Fatalf("republication changed selection: %v", got)
	}
}

func TestActivityStreamIgnoresConversationReceipts(t *testing.T) {
	d := notificationsPaneDashboard()
	setNotificationCardsForTest(d, activityStreamCards())
	state := *d.state.Get()
	state.Sessions.GetMut("q1").ViewedThroughEventOrdinal = 1
	d.SetState(state)
	check := func() {
		t.Helper()
		var got []string
		count := 0
		for _, e := range d.priorityDeck() {
			if e.item.SessionID == "q1" {
				got = append(got, e.item.Message.MessageID)
			}
			if e.item.SessionID == "i1" {
				count++
			}
		}
		if !slices.Equal(got, []string{"first", "third"}) {
			t.Fatalf("q1 events after receipt: %v", got)
		}
		if count != 2 {
			t.Fatalf("reading q1 changed i1: %d events", count)
		}
	}
	check()
	setNotificationCardsForTest(d, activityStreamCards())
	check()
}

func TestActivityStreamCoalescesOnlyAdjacentSessionHeaders(t *testing.T) {
	d := notificationsPaneDashboard()
	cards := activityStreamCards()
	q1 := editCard(cards, "q1")
	q1.Entries[1].CompletedAtMs = 15
	q1.Entries = append(q1.Entries, core.NotificationStackEntry{CompletedOrdinal: 3, CompletedAtMs: 40,
		Kind: core.NotificationKindImportant, Message: core.EntryMessageFound{Value: "fourth"}})
	setNotificationCardsForTest(d, cards)
	d.notifications.priority = priorityState{}
	if d.notifications.messages == nil {
		d.notifications.messages = make(map[notificationMessageKey]notificationMessage)
	}
	for session, messages := range map[string][]string{"q1": {"first", "third", "fourth"}, "i1": {"second", "tie"}} {
		for _, message := range messages {
			text := message
			d.notifications.messages[messageKey(session, NotificationReadSourceItem{Value: message})] = notificationMessage{text: &text}
		}
	}
	lines := newRatatuiTestTerminal(120, 60).drawPriority(d, nil)
	count := func(text string) int {
		n := 0
		for _, line := range lines {
			if strings.Contains(line, text) {
				n++
			}
		}
		return n
	}
	if got := count("Newest question"); got != 2 {
		t.Fatalf("q1 has %d headers, want 2:\n%s", got, strings.Join(lines, "\n"))
	}
	if got := count("Important update"); got != 1 {
		t.Fatalf("i1 has %d headers, want 1:\n%s", got, strings.Join(lines, "\n"))
	}
	for _, message := range []string{"first", "third", "second", "tie", "fourth"} {
		if count(message) != 1 {
			t.Fatalf("message %q missing or duplicated:\n%s", message, strings.Join(lines, "\n"))
		}
	}
	deck := d.priorityDeck()
	key := deck[1].key()
	control := priorityCardControl(key)
	area, ok := d.surfaceForm.ControlArea(control)
	if !ok {
		t.Fatal("headerless continuation has no clickable control")
	}
	paneControlsClick(d, uv.Pos(area.Min.X, area.Min.Y))
	if active := d.notifications.priority.current().active; active == nil || *active != key {
		t.Fatalf("continuation click selected %v, want %v", active, key)
	}

}

func TestActivityStreamFollowsBottomUntilScrolledUp(t *testing.T) {
	d := notificationsPaneDashboard()
	d.notifications.priority = priorityState{}
	cards := core.NewSnapshotMap[string, wiretypes.NotificationCard]()
	card := wiretypes.NotificationCard{Badge: core.NotificationKindImportant}
	appendEntry := func(n uint64) {
		card.Entries = append(card.Entries, core.NotificationStackEntry{CompletedOrdinal: n, CompletedAtMs: int64(n),
			Kind: core.NotificationKindImportant, Message: core.EntryMessageNone{}})
		cards.Insert("q1", card)
		setNotificationCardsForTest(d, &cards)
	}
	for n := uint64(1); n <= 20; n++ {
		appendEntry(n)
	}
	terminal := newRatatuiTestTerminal(100, 12)
	terminal.drawPriority(d, nil)
	state := d.notifications.priority.current()
	geometry, ok := d.notifications.scrollbar.Geometry()
	if !ok || geometry.MaxScroll == 0 || state.scroll != geometry.MaxScroll || state.active != nil {
		t.Fatalf("initial Activity should be compact at bottom: state=%+v geometry=%+v", *state, geometry)
	}
	appendEntry(21)
	terminal.drawPriority(d, nil)
	geometry, _ = d.notifications.scrollbar.Geometry()
	if state.scroll != geometry.MaxScroll || state.active != nil {
		t.Fatalf("append did not follow bottom: %+v", *state)
	}
	d.scrollNotification(-3)
	terminal.drawPriority(d, nil)
	before := state.scroll
	if before >= geometry.MaxScroll {
		t.Fatal("scroll up did not leave bottom")
	}
	appendEntry(22)
	terminal.drawPriority(d, nil)
	if state.scroll != before {
		t.Fatalf("append moved scroll from %d to %d", before, state.scroll)
	}
}

func TestCollapsedFeedHydratesAllEventsWithoutSelection(t *testing.T) {
	d := notificationsPaneDashboard()
	cards := activityStreamCards()
	i1 := editCard(cards, "i1")
	i1.Entries = i1.Entries[:1]
	setNotificationCardsForTest(d, cards)
	d.notifications.priority = priorityState{}
	terminal := newRatatuiTestTerminal(120, 60)
	lines := terminal.drawPriority(d, nil)
	if !d.notifications.priority.current().collapsed || d.notifications.priority.current().active != nil {
		t.Fatal("Activity did not open collapsed without a selection")
	}
	reads := map[string]bool{}
	for range 3 {
		request := d.WantedNotificationMessage()
		if request == nil {
			t.Fatal("read sequence ended before all events")
		}
		source, ok := request.Source.(NotificationReadSourceItem)
		if !ok {
			t.Fatalf("unexpected read source %#v", request.Source)
		}
		reads[request.SessionID+":"+source.Value] = true
		d.SyncNotificationMessageRead(request, true)
		text := "hydrated " + source.Value
		if !d.NotificationMessageReadFinished(request, &text) {
			t.Fatalf("read was not accepted: %#v", request)
		}
		lines = terminal.drawPriority(d, nil)
		if !d.notifications.priority.current().collapsed || d.notifications.priority.current().active != nil {
			t.Fatal("read or redraw selected a card")
		}
	}
	for _, key := range []string{"q1:first", "q1:third", "i1:second"} {
		if !reads[key] {
			t.Fatalf("missing read %q: %v", key, reads)
		}
	}
	if len(reads) != 3 {
		t.Fatalf("unexpected reads %v", reads)
	}
	for _, message := range []string{"hydrated first", "hydrated third", "hydrated second"} {
		if !anyLineContains(lines, message) {
			t.Fatalf("missing %q from rendered feed:\n%s", message, strings.Join(lines, "\n"))
		}
	}
	if request := d.WantedNotificationMessage(); request != nil {
		t.Fatalf("still wants %#v", request)
	}
}

func TestActivityProjectionShowsClippedOriginAndSelectsVisibleEvents(t *testing.T) {
	d := notificationsPaneDashboard()
	d.notifications.priority = priorityState{}
	cards := core.NewSnapshotMap[string, wiretypes.NotificationCard]()
	card := wiretypes.NotificationCard{Badge: core.NotificationKindImportant}
	for i := uint64(1); i <= 20; i++ {
		card.Entries = append(card.Entries, core.NotificationStackEntry{CompletedOrdinal: i, CompletedAtMs: int64(i),
			Kind: core.NotificationKindImportant, Message: core.EntryMessageNone{}})
	}
	cards.Insert("q1", card)
	setNotificationCardsForTest(d, &cards)
	terminal := newRatatuiTestTerminal(70, 12)
	lines := terminal.drawPriority(d, nil)
	if !strings.Contains(lines[0], "Priority · Newest question") {
		t.Fatalf("missing offscreen origin:\n%s", strings.Join(lines, "\n"))
	}
	visible := d.notifications.visiblePriorityEvents
	if len(visible) < 2 {
		t.Fatalf("only %d visible events", len(visible))
	}
	event := visible[len(visible)-2]
	if event.key == d.priorityDeck()[0].key() {
		t.Fatalf("event is not headerless: %#v", event.key)
	}
	selection := chat.NewSelectionState()
	at := uv.Pos(event.area.Min.X+2, event.area.Min.Y)
	for _, kind := range []tea.MouseMsg{leftButtonDown, leftButtonUp} {
		if handled, _ := d.RoutePriorityPreviewGesture(mouseAt(kind, at), &selection); !handled {
			t.Fatal("event click was not routed")
		}
	}
	if active := d.notifications.priority.current().active; active == nil || *active != event.key {
		t.Fatalf("clicked event %v, active %v", event.key, active)
	}
	d.notifications.priority.current().collapsed = true
	d.notifications.priority.current().active = nil
	d.scrollPriorityTo(0, false)
	lines = terminal.drawPriority(d, nil)
	if strings.Contains(lines[0], "Priority · Newest question") {
		t.Fatalf("title duplicated while run heading visible:\n%s", strings.Join(lines, "\n"))
	}
	// Resize while the first run is clipped: hit geometry remains keyed to
	// the same visible completion, including a partially clipped event.
	d.scrollPriorityTo(4, false)
	terminal = newRatatuiTestTerminal(45, 9)
	lines = terminal.drawPriority(d, nil)
	if !strings.Contains(lines[0], "Newest question") {
		t.Fatalf("origin lost after resize:\n%s", strings.Join(lines, "\n"))
	}
	visible = d.notifications.visiblePriorityEvents
	if len(visible) == 0 {
		t.Fatal("no visible events after resize")
	}
	event = visible[0]
	at = uv.Pos(event.area.Min.X+2, event.area.Min.Y)
	for _, kind := range []tea.MouseMsg{leftButtonDown, leftButtonUp} {
		if handled, _ := d.RoutePriorityPreviewGesture(mouseAt(kind, at), &selection); !handled {
			t.Fatal("clipped event click was not routed")
		}
	}
	if active := d.notifications.priority.current().active; active == nil || *active != event.key {
		t.Fatalf("clipped click wanted %v, got %v", event.key, active)
	}
}

func TestNarrowActivityDecisionHeaderKeepsSessionTitle(t *testing.T) {
	d := priorityDashboard()
	d.notifications.priority = priorityState{}
	checkin := reviewCheckinCard()
	checkin.SessionID = "d1"
	checkin.ReviewRound = 12345
	checkin.CreatedAtMs = 100
	setDecisionCardsForTest(d, []core.DecisionCard{checkin})
	lines := newRatatuiTestTerminal(28, 14).drawPriority(d, nil)
	if !anyLineContains(lines, "Decider d1") {
		t.Fatalf("narrow decision lost session title:\n%s", strings.Join(lines, "\n"))
	}
}

func TestCollapsedActivityKeyboardStartsInVisibleWindow(t *testing.T) {
	for _, delta := range []int{-1, 1} {
		name := "next"
		if delta < 0 {
			name = "previous"
		}
		t.Run(name, func(t *testing.T) {
			d := notificationsPaneDashboard()
			d.notifications.priority = priorityState{}
			cards := core.NewSnapshotMap[string, wiretypes.NotificationCard]()
			card := wiretypes.NotificationCard{Badge: core.NotificationKindImportant}
			for i := uint64(1); i <= 60; i++ {
				card.Entries = append(card.Entries, core.NotificationStackEntry{CompletedOrdinal: i, CompletedAtMs: int64(i), Kind: core.NotificationKindImportant, Message: core.EntryMessageNone{}})
			}
			cards.Insert("q1", card)
			setNotificationCardsForTest(d, &cards)
			terminal := newRatatuiTestTerminal(80, 12)
			terminal.drawPriority(d, nil)
			d.scrollNotification(-40)
			terminal.drawPriority(d, nil)
			visible := d.notifications.visiblePriorityEvents
			if len(visible) < 2 {
				t.Fatalf("visible entries: %d", len(visible))
			}
			want := visible[0].key
			if delta < 0 {
				want = visible[len(visible)-1].key
			}
			d.movePriorityCard(delta)
			if active := d.notifications.priority.current().active; active == nil || *active != want {
				t.Fatalf("movement selected %v, want visible %v", active, want)
			}
		})
	}
}

func TestCollapsedActivityKeepsVisibleSelectionAndRejectsStaleProjection(t *testing.T) {
	d := notificationsPaneDashboard()
	d.notifications.priority = priorityState{}
	cards := activityStreamCards()
	setNotificationCardsForTest(d, cards)
	newRatatuiTestTerminal(80, 25).drawPriority(d, nil)
	deck := d.priorityDeck()
	selected := deck[1].key()
	d.notifications.priority.current().active = &selected
	d.movePriorityCard(1)
	if active := d.notifications.priority.current().active; active == nil || *active != deck[2].key() {
		t.Fatalf("visible selection did not advance: %v", active)
	}
	// Switching tabs invalidates the last drawn geometry, even before a redraw.
	d.SetPriorityTab(PriorityTabNotifications)
	d.SetPriorityTab(PriorityTabActivity)
	if len(d.notifications.visiblePriorityEvents) != 0 {
		t.Fatal("geometry from another tab survived")
	}
}

func TestChainedCompletionsKeepTheirSeverityWhenSelected(t *testing.T) {
	d := notificationsPaneDashboard()
	d.notifications.priority = priorityState{}
	cards := core.NewSnapshotMap[string, wiretypes.NotificationCard]()
	card := wiretypes.NotificationCard{Badge: core.NotificationKindNeedsInput, Entries: []core.NotificationStackEntry{
		{CompletedOrdinal: 1, CompletedAtMs: 1, Kind: core.NotificationKindImportant, Message: core.EntryMessageFound{Value: "first"}},
		{CompletedOrdinal: 2, CompletedAtMs: 2, Kind: core.NotificationKindNeedsInput, Message: core.EntryMessageFound{Value: "question"}},
		{CompletedOrdinal: 3, CompletedAtMs: 3, Kind: core.NotificationKindImportant, Message: core.EntryMessageFound{Value: "update"}},
	}}
	cards.Insert("q1", card)
	setNotificationCardsForTest(d, &cards)
	d.notifications.messages = make(map[notificationMessageKey]notificationMessage)
	for _, message := range []string{"first", "question", "update"} {
		text := message
		d.notifications.messages[messageKey("q1", NotificationReadSourceItem{Value: message})] = notificationMessage{text: &text}
	}
	terminal := newRatatuiTestTerminal(120, 35)
	check := func(lines []string) {
		t.Helper()
		for _, text := range []string{"! question", "! update"} {
			if !anyLineContains(lines, text) {
				t.Fatalf("missing %q:\n%s", text, strings.Join(lines, "\n"))
			}
		}
		count := 0
		for _, line := range lines {
			if strings.Contains(line, "Newest question") {
				count++
			}
		}
		if count != 1 {
			t.Fatalf("session title appears %d times:\n%s", count, strings.Join(lines, "\n"))
		}
	}
	check(terminal.drawPriority(d, nil))
	deck := d.priorityDeck()
	for _, index := range []int{1, 2} {
		if !d.focusPriorityCard(deck[index].key()) {
			t.Fatal("completion unavailable")
		}
		check(terminal.drawPriority(d, nil))
	}
}

func TestEmptyDecisionsHintDoesNotDescribeSeenActivityAsWaiting(t *testing.T) {
	d := notificationsPaneDashboard()
	d.notifications.priority = priorityState{}
	cards := core.NewSnapshotMap[string, wiretypes.NotificationCard]()
	card := wiretypes.NotificationCard{Badge: core.NotificationKindImportant, Entries: []core.NotificationStackEntry{{CompletedOrdinal: 1, Kind: core.NotificationKindImportant, Message: core.EntryMessageNone{}}}}
	cards.Insert("q1", card)
	setNotificationCardsForTest(d, &cards)
	terminal := newRatatuiTestTerminal(120, 30)
	terminal.drawPriority(d, nil)
	d.SetActivityReadPending(d.TakeDrawnActivity())
	d.SetPriorityTab(PriorityTabNotifications)
	check := func(wantUnseen int) {
		t.Helper()
		lines := terminal.drawPriority(d, nil)
		if !anyLineContains(lines, "Choose Activity (Alt+a) to see updates.") || anyLineContains(lines, "updates need you") || anyLineContains(lines, "update needs you") {
			t.Fatalf("misleading empty Decisions hint:\n%s", strings.Join(lines, "\n"))
		}
		if got := d.PriorityWaiting(); got != wantUnseen {
			t.Fatalf("unseen updates = %d, want %d", got, wantUnseen)
		}
	}
	check(0)
	card.Entries = append(card.Entries, core.NotificationStackEntry{CompletedOrdinal: 2, Kind: core.NotificationKindImportant, Message: core.EntryMessageNone{}})
	cards.Insert("q1", card)
	setNotificationCardsForTest(d, &cards)
	check(1)
}

func TestActivityCountsOnlyEventsRenderedInStream(t *testing.T) {
	d := notificationsPaneDashboard()
	d.notifications.priority = priorityState{}
	cards := core.NewSnapshotMap[string, wiretypes.NotificationCard]()
	card := wiretypes.NotificationCard{Badge: core.NotificationKindImportant, Entries: []core.NotificationStackEntry{{CompletedOrdinal: 1, Kind: core.NotificationKindImportant, Message: core.EntryMessageNone{}}}}
	cards.Insert("q1", card)
	setNotificationCardsForTest(d, &cards)
	if got := d.PriorityWaiting(); got != 1 {
		t.Fatalf("undrawn Activity count = %d, want 1", got)
	}
	tabOnly := newRatatuiTestTerminal(120, 3).drawPriority(d, nil)
	if !anyLineContains(tabOnly, "Activity (1)") {
		t.Fatalf("tab-only Activity hid the unseen count:\n%s", strings.Join(tabOnly, "\n"))
	}
	d.SelectActiveSession("q2")
	if got := d.PriorityWaiting(); got != 1 {
		t.Fatalf("tab-only Activity marked viewed: %d", got)
	}
	d.ShowPriority()
	lines := drawn(d, 120, 30)
	d.SetActivityReadPending(d.TakeDrawnActivity())
	lines = drawn(d, 120, 30)
	if d.PriorityWaiting() != 0 || !anyLineContains(lines, "Activity (0)") || !anyLineContains(lines, "0 updates") {
		t.Fatalf("visible Activity did not clear counts in the same frame:\n%s", strings.Join(lines, "\n"))
	}
	card.Entries = append(card.Entries, core.NotificationStackEntry{CompletedOrdinal: 2, Kind: core.NotificationKindImportant, Message: core.EntryMessageNone{}})
	cards.Insert("q1", card)
	setNotificationCardsForTest(d, &cards)
	lines = drawn(d, 120, 30)
	d.SetActivityReadPending(d.TakeDrawnActivity())
	lines = drawn(d, 120, 30)
	if d.PriorityWaiting() != 0 || !anyLineContains(lines, "Activity (0)") || !anyLineContains(lines, "0 updates") {
		t.Fatalf("live arrival blinked as unseen:\n%s", strings.Join(lines, "\n"))
	}
}

func TestChainedFormKeepsQuestionMarker(t *testing.T) {
	d := notificationsPaneDashboard()
	d.notifications.priority = priorityState{}
	cards := core.NewSnapshotMap[string, wiretypes.NotificationCard]()
	request := question("q1")
	request.Message = "Choose a direction"
	mutableSessionDetail(d, "q1").pendingElicitations = []core.ElicitationRequest{request}
	form := wiretypes.CardFormElicitation(&request, 2)
	cards.Insert("q1", wiretypes.NotificationCard{Badge: core.NotificationKindNeedsInput,
		Entries: []core.NotificationStackEntry{{CompletedOrdinal: 1, CompletedAtMs: 1, Kind: core.NotificationKindImportant, Message: core.EntryMessageFound{Value: "done"}}},
		Form:    &form,
	})
	setNotificationCardsForTest(d, &cards)
	message := "Completed work"
	d.notifications.messages = map[notificationMessageKey]notificationMessage{messageKey("q1", NotificationReadSourceItem{Value: "done"}): {text: &message}}
	terminal := newRatatuiTestTerminal(120, 30)
	lines := terminal.drawPriority(d, nil)
	if !anyLineContains(lines, "? Choose a direction") {
		t.Fatalf("collapsed form is missing question marker:\n%s", strings.Join(lines, "\n"))
	}
	deck := d.priorityDeck()
	if len(deck) != 2 || !d.focusPriorityCard(deck[1].key()) {
		t.Fatalf("cannot select the form: %+v", deck)
	}
	lines = terminal.drawPriority(d, nil)
	if !anyLineContains(lines, "Choose a direction") {
		t.Fatalf("selected form lost prompt:\n%s", strings.Join(lines, "\n"))
	}
	for _, line := range lines {
		if strings.Contains(line, "? ? ") {
			t.Fatalf("duplicate question marker: %s", line)
		}
	}
}

func TestActivityWorkCompleteBodyClickSelectsAndExpandsCard(t *testing.T) {
	d := decisionCardOnlyDashboard()
	v := d.verdict("d1")
	v.WorkComplete = &core.WorkCompleteNotice{EpisodeID: "ep-click-1", IdleSinceMs: 100}
	d.setSessionVerdict("d1", v)
	projectTestPriority(d)
	d.notifications.priority = priorityState{}
	newRatatuiTestTerminal(120, 30).drawPriority(d, nil)
	if !d.notifications.priority.current().collapsed {
		t.Fatal("precondition: Activity did not open collapsed")
	}

	deck := d.priorityDeck()
	var workKey *priorityCardKey
	var otherKey *priorityCardKey
	for i := range deck {
		k := deck[i].key()
		if deck[i].item.EpisodeID == "ep-click-1" {
			workKey = &k
		} else if otherKey == nil {
			otherKey = &k
		}
	}
	if workKey == nil || otherKey == nil {
		t.Fatalf("expected both work-complete and another entry in Activity deck: %+v", deck)
	}
	area, ok := d.surfaceForm.ControlArea(priorityCardControl(*workKey))
	if !ok {
		t.Fatalf("work-complete Activity body missing clickable control for key %+v", *workKey)
	}
	paneControlsClick(d, uv.Pos(area.Min.X, area.Min.Y))
	state := d.notifications.priority.current()
	if state.active == nil || *state.active != *workKey || state.collapsed {
		t.Fatalf("clicking work-complete body gave active=%v collapsed=%v, want %+v expanded", state.active, state.collapsed, *workKey)
	}

	// Switch to another card and verify RoutePriorityPreviewGesture (component_events.go)
	// also preserves EpisodeID when clicking an inactive Work Complete card body.
	if !d.focusPriorityCard(*otherKey) {
		t.Fatalf("could not focus other card %+v", *otherKey)
	}
	newRatatuiTestTerminal(120, 30).drawPriority(d, nil)
	area, ok = d.surfaceForm.ControlArea(priorityCardControl(*workKey))
	if !ok {
		t.Fatalf("inactive work-complete body missing clickable control for key %+v", *workKey)
	}
	var selection chat.SelectionState
	point := uv.Pos(area.Min.X, area.Min.Y)
	if handled, _ := d.RoutePriorityPreviewGesture(mouseAt(tea.MouseClickMsg{Button: tea.MouseLeft}, point), &selection); !handled {
		t.Fatal("RoutePriorityPreviewGesture did not claim work-complete press")
	}
	if handled, _ := d.RoutePriorityPreviewGesture(mouseAt(tea.MouseReleaseMsg{Button: tea.MouseLeft}, point), &selection); !handled {
		t.Fatal("RoutePriorityPreviewGesture did not handle work-complete release")
	}
	state = d.notifications.priority.current()
	if state.active == nil || *state.active != *workKey || state.collapsed {
		t.Fatalf("preview-gesture click on work-complete gave active=%v collapsed=%v, want %+v expanded", state.active, state.collapsed, *workKey)
	}
}

func TestDecisionsOrdinaryCardHeaderClickSelectsInactiveCard(t *testing.T) {
	d := decisionCardOnlyDashboard()
	now := decisionFixtureNow.UnixMilli()
	// Add an open Decision Card on q1, a native input request on d2, and a Work
	// Complete card on d1 so Decisions has all three card kinds visible.
	d.SetDecisionCards([]core.DecisionCard{decisionAt("dec_open", "q1", now-1_000)})
	form := wiretypes.CardFormNative("agent", 1, "req", now-5_000, "Confirm?")
	qCard := wiretypes.NotificationCard{
		Form:    &form,
		SinceMs: now - 5_000,
		Badge:   core.NotificationKindNeedsInput,
		Entries: []core.NotificationStackEntry{{
			CompletedOrdinal: 3,
			CompletedAtMs:    now - 5_000,
			Kind:             core.NotificationKindNeedsInput,
			Message:          core.EntryMessageNone{},
		}},
		Dismissal: core.NotificationDismissalStack{Revision: 3},
	}
	cards := core.NewSnapshotMap[string, wiretypes.NotificationCard]()
	cards.Insert("d2", qCard)
	setNotificationCardsForTest(d, &cards)
	attn := core.NewSnapshotMap[string, core.SessionAttention]()
	for id, level := range d.servedAttention.Get().All() {
		attn.Insert(id, *level)
	}
	attn.Insert("d2", core.SessionAttentionNeedsInput)
	d.SetSessionAttention(attn)

	v := d.verdict("d1")
	v.WorkComplete = &core.WorkCompleteNotice{EpisodeID: "ep-header-1", IdleSinceMs: now - 10_000}
	d.setSessionVerdict("d1", v)
	projectTestPriority(d)

	d.SetPriorityTab(PriorityTabNotifications)
	newRatatuiTestTerminal(120, 80).drawPriority(d, nil)

	deck := d.priorityDeck()
	var workKey, questionKey, decisionKey *priorityCardKey
	for i := range deck {
		k := deck[i].key()
		switch {
		case deck[i].item.EpisodeID != "":
			workKey = &k
		case deck[i].decision != nil:
			decisionKey = &k
		case deck[i].item.SessionID == "d2":
			questionKey = &k
		}
	}
	if workKey == nil || questionKey == nil || decisionKey == nil {
		t.Fatalf("expected decision, question, and work-complete cards in Decisions deck: %+v", deck)
	}

	// Start with the Decision Card selected, then click the Work Complete header.
	if !d.focusPriorityCard(*decisionKey) {
		t.Fatalf("could not focus decision card %+v", *decisionKey)
	}
	newRatatuiTestTerminal(120, 80).drawPriority(d, nil)
	workHeader, ok := d.surfaceForm.ControlArea(priorityCardControl(*workKey))
	if !ok {
		t.Fatalf("Work Complete Decisions header missing clickable control for key %+v", *workKey)
	}
	paneControlsClick(d, uv.Pos(workHeader.Min.X, workHeader.Min.Y))
	if active := d.notifications.priority.current().active; active == nil || *active != *workKey {
		t.Fatalf("clicking Work Complete Decisions header gave active=%v, want %+v", active, *workKey)
	}

	// Now click the inactive native request header.
	newRatatuiTestTerminal(120, 80).drawPriority(d, nil)
	questionHeader, ok := d.surfaceForm.ControlArea(priorityCardControl(*questionKey))
	if !ok {
		t.Fatalf("native request Decisions header missing clickable control for key %+v", *questionKey)
	}
	paneControlsClick(d, uv.Pos(questionHeader.Min.X, questionHeader.Min.Y))
	if active := d.notifications.priority.current().active; active == nil || *active != *questionKey {
		t.Fatalf("clicking native request Decisions header gave active=%v, want %+v", active, *questionKey)
	}
	setDecisionCardsForTest(d, nil)
	if title, _, ok := d.newestDecisionPreview(); !ok || title != form.Message {
		t.Fatalf("expected the native request alone in the preview, got %q", title)
	}
}

func TestPriorityActivityReadKeepsMessageAfterPrune(t *testing.T) {
	d := notificationsPaneDashboard()
	item := core.PriorityItem{ID: "reply:q1:retained", SessionID: "q1", Kind: core.PriorityKindUpdate, Seq: 42, UnreadSeq: 42, Historical: true, Message: &core.PriorityMessageRef{MessageID: "retained"}, Actions: core.PriorityActions{OpenSession: true}}
	feed := core.PriorityActivity{Incarnation: testPriorityIncarnation, Revision: 1, HighWaterSeq: 42, UnreadCount: 1, Items: []core.PriorityItem{item}}
	d.SetPriority(nil, &feed)
	if d.PriorityWaiting() != 1 {
		t.Fatalf("unseen = %d", d.PriorityWaiting())
	}
	d.SetOperatorPresence(core.OperatorPresence{Away: true, Revision: 1})
	newRatatuiTestTerminal(120, 30).drawPriority(d, nil)
	if d.TakeDrawnActivity() != 0 {
		t.Fatal("acknowledged behind AFK")
	}
	d.SetOperatorPresence(core.OperatorPresence{Revision: 2})
	newRatatuiTestTerminal(120, 30).drawPriority(d, nil)
	if d.TakeDrawnActivity() != 42 {
		t.Fatal("missing acknowledgement")
	}
	read := feed
	read.Revision++
	read.ReadThroughSeq, read.UnreadCount = 42, 0
	d.SetPriority(nil, &read)
	deck := d.priorityDeck()
	if d.PriorityWaiting() != 0 || len(deck) != 1 || d.notificationReadRequest(&deck[0]) == nil {
		t.Fatal("read removed the retained message or lost its selector")
	}
}

func TestPriorityActivityInterleavesFormsFromOneSession(t *testing.T) {
	d := notificationsPaneDashboard()
	items := []core.PriorityItem{
		{ID: "form:a", SessionID: "q1", Kind: core.PriorityKindForm, Form: &core.PriorityFormRef{Holder: "q1", RequestID: "a", Message: "first"}, Actions: core.PriorityActions{OpenSession: true}},
		{ID: "update:i1", SessionID: "i1", Kind: core.PriorityKindUpdate, Actions: core.PriorityActions{OpenSession: true}},
		{ID: "form:b", SessionID: "q1", Kind: core.PriorityKindForm, Form: &core.PriorityFormRef{Holder: "q1", RequestID: "b", Message: "second"}, Actions: core.PriorityActions{OpenSession: true}},
	}
	setTestPriority(d, nil, items)
	deck := d.priorityDeck()
	if len(deck) != 3 || deck[0].item.Form.Message != "first" || deck[1].item.SessionID != "i1" || deck[2].item.Form.Message != "second" || d.PriorityWaiting() != 3 {
		t.Fatalf("deck: %+v", deck)
	}
	lines := newRatatuiTestTerminal(120, 30).drawPriority(d, nil)
	if !anyLineContains(lines, "first") || !anyLineContains(lines, "second") {
		t.Fatalf("form messages missing: %v", lines)
	}
}

func TestActivityQuestionIsReadableWithoutLiveCard(t *testing.T) {
	d := notificationsPaneDashboard()
	card := decisionAt("in-transit", "q1", 20)
	items := []core.PriorityItem{
		{ID: "update:41", SessionID: "i1", Kind: core.PriorityKindUpdate, Seq: 41, UnreadSeq: 41, Historical: true, Actions: core.PriorityActions{OpenSession: true}},
		{ID: core.PriorityDecisionItemID(card.DecisionID), SessionID: "q1", Kind: core.PriorityKindDecision, DecisionID: card.DecisionID, Seq: 43, UnreadSeq: 43, Headline: "Which region?", Actions: core.PriorityActions{OpenInNotifications: true, OpenSession: true}},
		{ID: "update:45", SessionID: "i1", Kind: core.PriorityKindUpdate, Seq: 45, UnreadSeq: 45, Historical: true, Actions: core.PriorityActions{OpenSession: true}},
	}
	setTestPriority(d, []core.PriorityItem{items[1]}, items)
	lines := newRatatuiTestTerminal(120, 30).drawPriority(d, nil)
	if got := d.TakeDrawnActivity(); got != 45 || !anyLineContains(lines, "Which region?") {
		t.Fatalf("read through %d with no live card: %v", got, lines)
	}
	if entry := d.priorityDeck()[1]; d.priorityCanQuickReply(&entry) || entry.isInteractiveDecision(PriorityTabActivity, false) {
		t.Fatal("Activity offered an interactive decision")
	}
	d.SetDecisionCards([]core.DecisionCard{card})
	if !d.focusPriorityCard(priorityCardKey(items[1].ID)) {
		t.Fatal("cannot select Activity decision")
	}
	lines = newRatatuiTestTerminal(120, 30).drawPriority(d, nil)
	if got := d.TakeDrawnActivity(); got != 45 {
		t.Fatalf("acknowledged %d after card arrived, want 45", got)
	}
	if !anyLineContains(lines, "Open in Notifications") {
		t.Fatalf("missing link to Notifications: %v", lines)
	}
}

func TestPriorityActivityUsesDaemonOrderAndReplacesProjection(t *testing.T) {
	d := notificationsPaneDashboard()
	items := make([]core.PriorityItem, 1003)
	for i := range items {
		items[i] = core.PriorityItem{ID: fmt.Sprintf("item:%d", i), SessionID: "q1", Kind: core.PriorityKindUpdate, Seq: uint64(i + 1), UnreadSeq: uint64(i + 1), CreatedAtMs: int64(len(items) - i), Historical: true, Actions: core.PriorityActions{OpenSession: true}}
	}
	setTestPriority(d, nil, items)
	deck := d.priorityEntries(PriorityTabActivity)
	if len(deck) != len(items) {
		t.Fatalf("daemon supplied %d items, got %d", len(items), len(deck))
	}
	for i := range items {
		if deck[i].item.ID != items[i].ID || deck[i].item.CreatedAtMs != items[i].CreatedAtMs {
			t.Fatalf("item %d = %+v, want %+v", i, deck[i].item, items[i])
		}
	}
	replacement := []core.PriorityItem{items[1002], items[0]}
	notice := core.PriorityItem{ID: "reply:q1:answer", SessionID: "q1", Kind: core.PriorityKindFollowUp, Actions: core.PriorityActions{Dismiss: true, OpenSession: true}}
	setTestPriority(d, []core.PriorityItem{notice}, replacement)
	deck = d.priorityEntries(PriorityTabActivity)
	if len(deck) != 2 || deck[0].item.ID != replacement[0].ID || deck[1].item.ID != replacement[1].ID {
		t.Fatalf("replacement Activity = %+v", deck)
	}
	if deck = d.priorityEntries(PriorityTabNotifications); len(deck) != 1 || deck[0].item.ID != notice.ID {
		t.Fatalf("replacement Notifications = %+v", deck)
	}
}

func TestPriorityActivityDrawnUsesUnreadSequenceAndResets(t *testing.T) {
	d := notificationsPaneDashboard()
	d.ShowPriority()
	items := []core.PriorityItem{
		{ID: "older", SessionID: "q1", Kind: core.PriorityKindUpdate, Seq: 1, UnreadSeq: 9, Actions: core.PriorityActions{OpenSession: true}},
		{ID: "newer", SessionID: "i1", Kind: core.PriorityKindUpdate, Seq: 5, UnreadSeq: 7, Actions: core.PriorityActions{OpenSession: true}},
	}
	activity := &core.PriorityActivity{Incarnation: "first", Revision: 1, HighWaterSeq: 9, UnreadCount: 2, Items: items}
	d.SetPriority(nil, activity)
	newRatatuiTestTerminal(120, 30).drawPriority(d, nil)
	if got := d.TakeDrawnActivity(); got != 9 {
		t.Fatalf("drawn = %d, want max UnreadSeq 9", got)
	}
	d.SetActivityReadPending(9)
	newRatatuiTestTerminal(120, 30).drawPriority(d, nil)
	next := *activity
	next.Incarnation = "second"
	next.HighWaterSeq = 5
	next.Items = []core.PriorityItem{{ID: "reset", SessionID: "q1", Kind: core.PriorityKindUpdate, Seq: 5, UnreadSeq: 5}}
	if !d.SetPriority(nil, &next) || d.TakeDrawnActivity() != 0 {
		t.Fatal("incarnation change did not reset read state")
	}
	newRatatuiTestTerminal(120, 30).drawPriority(d, nil)
	if got := d.TakeDrawnActivity(); got != 5 {
		t.Fatalf("new incarnation drawn = %d", got)
	}
	d.SetActivityReadPending(5)
	rewound := next
	rewound.Revision++
	rewound.HighWaterSeq = 3
	rewound.Items = []core.PriorityItem{{ID: "rewind", SessionID: "q1", Kind: core.PriorityKindUpdate, Seq: 3, UnreadSeq: 3}}
	if !d.SetPriority(nil, &rewound) {
		t.Fatal("backwards high-water did not reset")
	}
	newRatatuiTestTerminal(120, 30).drawPriority(d, nil)
	if got := d.TakeDrawnActivity(); got != 3 {
		t.Fatalf("rewound sequence drawn = %d", got)
	}
}

func TestPriorityActivityHistoricalFormsAndFailures(t *testing.T) {
	d := notificationsPaneDashboard()
	reason := "current failure"
	d.state.Mut().Sessions.GetMut("q1").LastError = &reason
	items := []core.PriorityItem{
		{ID: "form:old", SessionID: "q1", Kind: core.PriorityKindForm, Historical: true, Form: &core.PriorityFormRef{Holder: "q1", RequestID: "same", Message: "Old prompt"}, Actions: core.PriorityActions{OpenSession: true}},
		{ID: "failure:old", SessionID: "q1", Kind: core.PriorityKindFailure, Historical: true, FailureAttention: core.SessionAttentionFailed, Actions: core.PriorityActions{OpenSession: true}},
		{ID: "failure:live", SessionID: "q1", Kind: core.PriorityKindFailure, FailureAttention: core.SessionAttentionFailed, Actions: core.PriorityActions{OpenSession: true}},
		{ID: "form:live", SessionID: "q1", Kind: core.PriorityKindForm, Form: &core.PriorityFormRef{Holder: "q1", RequestID: "same", Message: "New prompt"}, Actions: core.PriorityActions{OpenSession: true}},
	}
	setTestPriority(d, nil, items)
	deck := d.priorityDeck()
	if len(deck) != 4 {
		t.Fatalf("deck = %+v", deck)
	}
	if d.selectedNotificationText(&deck[0]) != "Old prompt" || d.selectedNotificationText(&deck[3]) != "New prompt" {
		t.Fatal("form occurrence messages changed")
	}
	if text := d.selectedNotificationText(&deck[1]); text != "Session failed" {
		t.Fatalf("historical failure borrowed current detail: %q", text)
	}
	if text := d.selectedNotificationText(&deck[2]); !strings.Contains(text, reason) {
		t.Fatalf("live failure omitted current detail: %q", text)
	}
	for i := range deck {
		if d.priorityCanQuickReply(&deck[i]) || d.priorityCanDismiss(&deck[i]) || d.priorityCanSkip(&deck[i]) {
			t.Fatalf("Activity item acquired actions: %+v", deck[i].item)
		}
	}
	if d.cardFormRequested(&deck[0]) || !d.cardFormRequested(&deck[3]) {
		t.Fatal("form history did not determine whether the request is live")
	}
}

func TestPriorityFollowUpDismissOnlyInNotifications(t *testing.T) {
	d := notificationsPaneDashboard()
	item := core.PriorityItem{ID: "reply:q1:one", SessionID: "q1", Kind: core.PriorityKindFollowUp, Reasons: []core.PriorityReason{core.PriorityReasonAnswer}, Message: &core.PriorityMessageRef{MessageID: "one"}, Actions: core.PriorityActions{QuickReply: true, Dismiss: true, Skip: true, OpenSession: true}}
	history := item
	history.Historical = true
	history.Actions = core.PriorityActions{OpenSession: true}
	setTestPriority(d, []core.PriorityItem{item}, []core.PriorityItem{history})
	d.ShowPriority()
	d.SetPriorityTab(PriorityTabActivity)
	if !d.focusPriorityCard(priorityCardKey(item.ID)) {
		t.Fatal("missing Activity item")
	}
	if availability := spec(CommandIdNotificationClear).available(d); availability != (AvailabilityHidden{}) {
		t.Fatalf("Activity dismiss = %#v", availability)
	}
	d.SetPriorityTab(PriorityTabNotifications)
	if !d.focusPriorityCard(priorityCardKey(item.ID)) {
		t.Fatal("missing Notification item")
	}
	action, ok := d.notificationClear().(DashboardActionPriorityAction)
	if !ok || action.Request.ItemID != item.ID || action.Request.SessionID != item.SessionID || action.Request.Action != core.PriorityActionDismiss {
		t.Fatalf("dismiss action = %#v", action)
	}
}

func TestPriorityActivityDecisionResponsesRemainReadOnly(t *testing.T) {
	d := notificationsPaneDashboard()
	items := []core.PriorityItem{
		{ID: "response:one", SessionID: "q1", Kind: core.PriorityKindResponse, Historical: true, Headline: "Old choice", Response: &core.ActivityResponseContent{Dismissed: true}, Actions: core.PriorityActions{OpenSession: true}},
		{ID: "response:two", SessionID: "q1", Kind: core.PriorityKindResponse, Historical: true, Headline: "New choice", Response: &core.ActivityResponseContent{Choice: "Continue", Note: "Use green"}, Actions: core.PriorityActions{OpenSession: true}},
	}
	setTestPriority(d, nil, items)
	lines := newRatatuiTestTerminal(120, 40).drawPriority(d, nil)
	deck := d.priorityDeck()
	if len(deck) != 2 || deck[0].key() == deck[1].key() || !anyLineContains(lines, "Your decision") || !anyLineContains(lines, "Continue") || !anyLineContains(lines, "Use green") || !strings.Contains(d.selectedNotificationText(&deck[0]), "Dismissed") {
		t.Fatalf("responses: %v", lines)
	}
	for i := range deck {
		if d.priorityCanQuickReply(&deck[i]) || d.cardFormRequested(&deck[i]) || d.notificationReadRequest(&deck[i]) != nil {
			t.Fatal("response treated as an active request")
		}
	}
}

func TestPriorityAnswersRetainMessageAndSkipIdentity(t *testing.T) {
	d := notificationsPaneDashboard()
	first := core.PriorityItem{ID: "reply:q1:first", SessionID: "q1", Kind: core.PriorityKindFollowUp, Message: &core.PriorityMessageRef{MessageID: "first"}, Reasons: []core.PriorityReason{core.PriorityReasonAnswer}, Actions: core.PriorityActions{QuickReply: true, Dismiss: true, Skip: true, IgnoreFollowUps: true, OpenSession: true}}
	second := first
	second.ID = "reply:q1:second"
	second.Message = &core.PriorityMessageRef{MessageID: "second"}
	history := []core.PriorityItem{first, second}
	for i := range history {
		history[i].Historical = true
		history[i].Actions = core.PriorityActions{OpenSession: true}
	}
	setTestPriority(d, []core.PriorityItem{second, first}, history)
	d.SetPriorityTab(PriorityTabNotifications)
	deck := d.priorityDeck()
	if len(deck) != 2 {
		t.Fatalf("answers = %+v", deck)
	}
	for i := range deck {
		request := d.notificationReadRequest(&deck[i])
		if request == nil || request.Source != (NotificationReadSourceItem{Value: deck[i].item.Message.MessageID}) {
			t.Fatalf("answer read = %+v", request)
		}
	}
	if !d.focusPriorityCard(priorityCardKey(second.ID)) {
		t.Fatal("newest answer missing")
	}
	if _, ok := d.notificationSkip().(DashboardActionNotificationSkip); !ok {
		t.Fatal("skip failed")
	}
	deck = d.priorityDeck()
	if len(deck) != 2 || deck[0].item.ID != second.ID || deck[1].item.ID != first.ID {
		t.Fatalf("skip changed another answer: %+v", deck)
	}
	d.SetPriorityTab(PriorityTabActivity)
	if len(d.priorityDeck()) != 2 {
		t.Fatal("skipping notification hid Activity")
	}
}

func TestPriorityWorkCompleteOpenAcknowledges(t *testing.T) {
	d := notificationsPaneDashboard()
	item := core.PriorityItem{ID: "turn:q1:episode", SessionID: "q1", Kind: core.PriorityKindFollowUp, EpisodeID: "episode", Reasons: []core.PriorityReason{core.PriorityReasonWorkComplete}, Actions: core.PriorityActions{OpenSession: true, AckWorkOnOpen: true}}
	setTestPriority(d, []core.PriorityItem{item}, nil)
	d.SetPriorityTab(PriorityTabNotifications)
	if !d.focusPriorityCard(priorityCardKey(item.ID)) {
		t.Fatal("missing Work Complete")
	}
	entry := d.activeNotification()
	action, ok := d.activateNotification(entry, d.gestureForNotification(entry, CommandIdNotificationOpen)).(DashboardActionPriorityAction)
	if !ok || action.Request.Action != core.PriorityActionAcknowledgeWork || action.Request.EpisodeID != item.EpisodeID || action.Request.ItemID != item.ID {
		t.Fatalf("acknowledgement = %#v", action)
	}
}
