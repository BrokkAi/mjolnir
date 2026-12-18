package tui

import (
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
	d.SetNotificationCards(activityStreamCards())
	deck := d.priorityDeck()
	if len(deck) != 4 {
		t.Fatalf("got %d events, want 4", len(deck))
	}
	for i, want := range []struct {
		session string
		ordinal uint64
		at      uint64
	}{
		{"q1", 1, 10}, {"i1", 1, 20}, {"q1", 2, 30}, {"i1", 2, 30},
	} {
		e := &deck[i]
		if e.sessionID != want.session || e.key().event.ordinal != want.ordinal || e.recency != want.at {
			t.Fatalf("event %d: session=%s ordinal=%d time=%d, want %+v", i, e.sessionID, e.key().event.ordinal, e.recency, want)
		}
		item := e.itemIndex
		if item < 0 || item >= len(e.published.Entries) || e.published.Entries[item].CompletedOrdinal != want.ordinal {
			t.Fatalf("event %d targets item %d, want ordinal %d", i, item, want.ordinal)
		}
	}
	keys := make([]priorityCardKey, len(deck))
	for i := range deck {
		keys[i] = deck[i].key()
	}
	if keys[0] == keys[2] || keys[1] == keys[3] {
		t.Fatalf("events in one session share a target: %v", keys)
	}
	if !d.focusPriorityCard(keys[0]) {
		t.Fatal("cannot select first event")
	}
	d.SetNotificationCards(activityStreamCards())
	republished := d.priorityDeck()
	var again []priorityCardKey
	for i := range republished {
		again = append(again, republished[i].key())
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
	d.SetNotificationCards(activityStreamCards())
	state := *d.state.Get()
	state.Sessions.GetMut("q1").ViewedThroughEventOrdinal = 1
	d.SetState(state)
	check := func() {
		t.Helper()
		deck := d.priorityDeck()
		var got []string
		for _, e := range deck {
			if e.sessionID == "q1" {
				got = append(got, e.published.Entries[e.itemIndex].Message.(core.EntryMessageFound).Value)
			}
		}
		if !slices.Equal(got, []string{"first", "third"}) {
			t.Fatalf("q1 events after receipt: %v", got)
		}
		count := 0
		for _, e := range deck {
			if e.sessionID == "i1" {
				count++
			}
		}
		if count != 2 {
			t.Fatalf("reading q1 changed i1: %d events", count)
		}
	}
	check()
	d.SetNotificationCards(activityStreamCards())
	check()
}

func TestActivityStreamCoalescesOnlyAdjacentSessionHeaders(t *testing.T) {
	d := notificationsPaneDashboard()
	cards := activityStreamCards()
	q1 := editCard(cards, "q1")
	q1.Entries[1].CompletedAtMs = 15
	q1.Entries = append(q1.Entries, core.NotificationStackEntry{CompletedOrdinal: 3, CompletedAtMs: 40,
		Kind: core.NotificationKindImportant, Message: core.EntryMessageFound{Value: "fourth"}})
	d.SetNotificationCards(cards)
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
	control := SurfaceControlPriority{Kind: priorityControlCard, SessionID: key.sessionID,
		DecisionID: key.decisionID, Event: key.event}
	area, ok := d.surfaceForm.ControlArea(control)
	if !ok {
		t.Fatal("headerless continuation has no clickable control")
	}
	paneControlsClick(d, uv.Pos(area.Min.X, area.Min.Y))
	if active := d.notifications.priority.current().active; active == nil || *active != key {
		t.Fatalf("continuation click selected %v, want %v", active, key)
	}

}

func TestActivityStreamCapAndUnseenAcrossVisits(t *testing.T) {
	d := notificationsPaneDashboard()
	cards := core.NewSnapshotMap[string, wiretypes.NotificationCard]()
	card := wiretypes.NotificationCard{Badge: core.NotificationKindImportant, Dismissal: core.NotificationDismissalReadThrough{Value: 1002}}
	for i := uint64(1); i <= 1001; i++ {
		card.Entries = append(card.Entries, core.NotificationStackEntry{CompletedOrdinal: i, CompletedAtMs: int64(i),
			Kind: core.NotificationKindImportant, Message: core.EntryMessageFound{Value: "update"}})
	}
	cards.Insert("q1", card)
	d.SetNotificationCards(&cards)
	d.notifications.priority = priorityState{}
	newRatatuiTestTerminal(120, 30).drawPriority(d, nil)
	deck := d.priorityDeck()
	if len(deck) != 1000 || deck[0].key().event.ordinal != 2 || deck[999].key().event.ordinal != 1001 {
		t.Fatalf("cap did not retain the latest 1000 events: len=%d", len(deck))
	}
	if got := d.PriorityWaiting(); got != 0 {
		t.Fatalf("live Activity has %d unseen events", got)
	}
	d.SelectActiveSession("q2")
	card.Entries = append(card.Entries, core.NotificationStackEntry{CompletedOrdinal: 1002, CompletedAtMs: 1001,
		Kind: core.NotificationKindImportant, Message: core.EntryMessageFound{Value: "new at same time"}})
	cards.Insert("q1", card)
	d.SetNotificationCards(&cards)
	if got := d.PriorityWaiting(); got != 1 {
		t.Fatalf("away with one new event: %d unseen", got)
	}
	d.SetNotificationCards(&cards)
	if got := d.PriorityWaiting(); got != 1 {
		t.Fatalf("republishing changed unseen count to %d", got)
	}
	d.ShowPriority()
	newRatatuiTestTerminal(120, 30).drawPriority(d, nil)
	if got := d.PriorityWaiting(); got != 0 {
		t.Fatalf("returning to Activity left %d unseen", got)
	}
	card.Entries = append(card.Entries, core.NotificationStackEntry{CompletedOrdinal: 1003, CompletedAtMs: 1001,
		Kind: core.NotificationKindImportant, Message: core.EntryMessageFound{Value: "live at same time"}})
	cards.Insert("q1", card)
	d.SetNotificationCards(&cards)
	newRatatuiTestTerminal(120, 30).drawPriority(d, nil)
	if got := d.PriorityWaiting(); got != 0 {
		t.Fatalf("live arrival left %d unseen", got)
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
		d.SetNotificationCards(&cards)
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

func TestActivityFailureIdentitySurvivesRepublicationAndChangesForNewEpisodes(t *testing.T) {
	for _, recorded := range []bool{true, false} {
		name := "unreachable"
		level := core.SessionAttentionUnreachable
		if recorded {
			name, level = "recorded failure", core.SessionAttentionFailed
		}
		t.Run(name, func(t *testing.T) {
			d := notificationsPaneDashboard()
			id := "failure"
			session := runningSession()
			session.ID = id
			d.state.Mut().Sessions.Insert(id, session)
			serveAttention(d, []string{id}, level)
			setGeneration := func(generation uint64) {
				d.notificationDismissals.Mut().Insert(id, core.NotificationDismissalFailure{Value: core.FailureIdentity{Generation: generation}})
			}
			if recorded {
				setGeneration(1)
			}
			key := func() priorityCardKey {
				t.Helper()
				for _, entry := range d.priorityEntries(PriorityTabActivity) {
					if entry.sessionID == id {
						return entry.key()
					}
				}
				t.Fatal("missing failure")
				return priorityCardKey{}
			}
			first := key()
			var firstTime uint64
			for _, entry := range d.priorityEntries(PriorityTabActivity) {
				if entry.sessionID == id {
					firstTime = entry.recency
				}
			}
			d.state.Mut().Sessions.GetMut(id).UpdatedAt = "2099-01-01T00:00:00Z"
			for _, entry := range d.priorityEntries(PriorityTabActivity) {
				if entry.sessionID == id && entry.recency != firstTime {
					t.Fatalf("failure timestamp changed from %d to %d", firstTime, entry.recency)
				}
			}
			d.notifications.priority = priorityState{}
			newRatatuiTestTerminal(120, 30).drawPriority(d, nil)
			d.SelectActiveSession("q2")
			if recorded {
				setGeneration(1)
			} else {
				serveAttention(d, []string{id}, level)
			}
			if got := key(); got != first {
				t.Fatalf("republication changed key: %v -> %v", first, got)
			}
			if got := d.PriorityWaiting(); got != 0 {
				t.Fatalf("republication counted %d unseen", got)
			}
			if recorded {
				setGeneration(2)
			} else {
				serveAttention(d, []string{id}, core.SessionAttentionIdle)
				d.priorityEntries(PriorityTabActivity)
				serveAttention(d, []string{id}, level)
			}
			if got := key(); got == first {
				t.Fatalf("new episode reused key %v", got)
			}
			if got := d.PriorityWaiting(); got != 1 {
				t.Fatalf("new episode counted %d unseen, want 1", got)
			}
		})
	}
}

func TestActivityEvictionDoesNotBackfillAfterNewerEventDisappears(t *testing.T) {
	d := notificationsPaneDashboard()
	d.notifications.priority = priorityState{}
	cards := core.NewSnapshotMap[string, wiretypes.NotificationCard]()
	card := wiretypes.NotificationCard{Badge: core.NotificationKindImportant}
	for ordinal := uint64(1); ordinal <= 1001; ordinal++ {
		card.Entries = append(card.Entries, core.NotificationStackEntry{CompletedOrdinal: ordinal, CompletedAtMs: 10,
			Kind: core.NotificationKindImportant, Message: core.EntryMessageNone{}})
	}
	cards.Insert("q1", card)
	d.BeginPriorityPublication()
	d.SetNotificationCards(&cards)
	d.SetDecisionCards([]core.DecisionCard{decisionAt("old_decision", "q2", 1)})
	d.EndPriorityPublication()
	newRatatuiTestTerminal(120, 30).drawPriority(d, nil)
	deck := d.priorityEntries(PriorityTabActivity)
	if len(deck) != 1000 || deck[0].key().event.ordinal != 2 || deck[999].key().event.ordinal != 1001 {
		t.Fatalf("initial capped deck has %d events; first and last should be 2 and 1001", len(deck))
	}
	d.SelectActiveSession("q2")
	card.Entries = card.Entries[:1000]
	cards.Insert("q1", card)
	d.SetNotificationCards(&cards)
	all, decisions := d.priorityCounts()
	deck = d.priorityEntries(PriorityTabActivity)
	if len(deck) != 999 || all != 999 || deck[0].key().event.ordinal != 2 {
		t.Fatalf("discarded events returned: deck=%d activity=%d", len(deck), all)
	}
	if unseen := d.PriorityWaiting(); unseen != 0 {
		t.Fatalf("removed event produced %d unseen", unseen)
	}
	if decisions != 1 || len(d.priorityEntries(PriorityTabDecisions)) != 1 {
		t.Fatalf("old decision was removed: decisions=%d", decisions)
	}
	// Repeated publication, including the discarded oldest event, cannot
	// restore it after the deck has shrunk below the cap.
	d.SetNotificationCards(&cards)
	if deck := d.priorityEntries(PriorityTabActivity); len(deck) != 999 || deck[0].key().event.ordinal != 2 {
		t.Fatalf("republication restored a discarded event: %d events", len(deck))
	}
	late := runningSession()
	late.ID = "late"
	late.UpdatedAt = ""
	d.state.Mut().Sessions.Insert(late.ID, late)
	oldTime := uint64(1)
	(*d.sessionDetails.Mut())[late.ID] = &SessionDetail{lastActivityAtMs: &oldTime}
	serveAttention(d, []string{late.ID}, core.SessionAttentionUnreachable)
	deck = d.priorityEntries(PriorityTabActivity)
	if len(deck) != 1000 || deck[len(deck)-1].sessionID != "late" || deck[0].key().event.ordinal != 2 {
		t.Fatalf("late older event missing or discarded event returned: %d entries", len(deck))
	}
	if unseen := d.PriorityWaiting(); unseen != 1 {
		t.Fatalf("late event counted %d unseen, want 1", unseen)
	}
	card.Entries = card.Entries[1:]
	cards.Insert("q1", card)
	d.SetNotificationCards(&cards)
	d.priorityEntries(PriorityTabActivity)
	for key := range d.activity.discarded {
		if key.sessionID == "q1" && key.event.ordinal == 1 {
			t.Fatal("unpublished discarded key was retained")
		}
	}
}

func TestCollapsedFeedHydratesAllEventsWithoutSelection(t *testing.T) {
	d := notificationsPaneDashboard()
	cards := activityStreamCards()
	i1 := editCard(cards, "i1")
	i1.Entries = i1.Entries[:1]
	d.SetNotificationCards(cards)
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
	d.SetNotificationCards(&cards)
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
	if event.key.event.ordinal <= 1 {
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
	checkin.Suspended = true
	d.SetDecisionCards([]core.DecisionCard{checkin})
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
			d.SetNotificationCards(&cards)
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
	d.SetNotificationCards(cards)
	newRatatuiTestTerminal(80, 25).drawPriority(d, nil)
	deck := d.priorityDeck()
	selected := deck[1].key()
	d.notifications.priority.current().active = &selected
	d.movePriorityCard(1)
	if active := d.notifications.priority.current().active; active == nil || *active != deck[2].key() {
		t.Fatalf("visible selection did not advance: %v", active)
	}
	// Switching tabs invalidates the last drawn geometry, even before a redraw.
	d.SetPriorityTab(PriorityTabDecisions)
	d.SetPriorityTab(PriorityTabActivity)
	if len(d.notifications.visiblePriorityEvents) != 0 {
		t.Fatal("geometry from another tab survived")
	}
}

func TestActivityMissingTimesUseCardAndSessionRecency(t *testing.T) {
	d := notificationsPaneDashboard()
	cards := core.NewSnapshotMap[string, wiretypes.NotificationCard]()
	cards.Insert("q1", wiretypes.NotificationCard{SinceMs: 80, Badge: core.NotificationKindImportant,
		Entries: []core.NotificationStackEntry{
			{CompletedOrdinal: 1, CompletedAtMs: 0, Kind: core.NotificationKindImportant, Message: core.EntryMessageNone{}},
			{CompletedOrdinal: 2, CompletedAtMs: 100, Kind: core.NotificationKindImportant, Message: core.EntryMessageNone{}},
			{CompletedOrdinal: 3, CompletedAtMs: -1, Kind: core.NotificationKindImportant, Message: core.EntryMessageNone{}},
		}, Form: &wiretypes.CardForm{RaisedAtMs: 0, RequestID: "form", Message: "question"}})
	cards.Insert("i1", wiretypes.NotificationCard{Badge: core.NotificationKindImportant,
		Entries: []core.NotificationStackEntry{{CompletedOrdinal: 1, Kind: core.NotificationKindImportant, Message: core.EntryMessageNone{}}}})
	sessionTime := uint64(75)
	mutableSessionDetail(d, "i1").lastActivityAtMs = &sessionTime
	d.SetNotificationCards(&cards)
	deck := d.priorityEntries(PriorityTabActivity)
	type stamp struct {
		session string
		kind    priorityEventKind
		ordinal uint64
		at      uint64
	}
	var got []stamp
	for _, event := range deck {
		got = append(got, stamp{event.sessionID, event.key().event.kind, event.key().event.ordinal, event.recency})
	}
	want := []stamp{{"i1", priorityEventCompletion, 1, 75}, {"q1", priorityEventForm, 0, 80},
		{"q1", priorityEventCompletion, 1, 100}, {"q1", priorityEventCompletion, 2, 100}, {"q1", priorityEventCompletion, 3, 100}}
	if !slices.Equal(got, want) {
		t.Fatalf("events and times %+v, want %+v", got, want)
	}
}

func TestActivityMissingTimeEventSurvivesCap(t *testing.T) {
	d := notificationsPaneDashboard()
	cards := core.NewSnapshotMap[string, wiretypes.NotificationCard]()
	card := wiretypes.NotificationCard{Badge: core.NotificationKindImportant}
	for ordinal := uint64(1); ordinal <= 1001; ordinal++ {
		at := int64(ordinal)
		if ordinal == 1 {
			at = 0
		}
		card.Entries = append(card.Entries, core.NotificationStackEntry{CompletedOrdinal: ordinal, CompletedAtMs: at, Kind: core.NotificationKindImportant, Message: core.EntryMessageNone{}})
	}
	cards.Insert("q1", card)
	d.SetNotificationCards(&cards)
	deck := d.priorityEntries(PriorityTabActivity)
	if len(deck) != 1000 || !slices.ContainsFunc(deck, func(event NotificationEntry) bool { return event.key().event.ordinal == 1 && event.recency == 1001 }) {
		t.Fatalf("unstamped event evicted or incorrect recency: %d events", len(deck))
	}
}

func TestActivityShowsFailureAfterPublishedEventWithoutAnotherTitle(t *testing.T) {
	for _, attention := range []core.SessionAttention{core.SessionAttentionFailed, core.SessionAttentionUnreachable} {
		t.Run(string(attention), func(t *testing.T) {
			d := notificationsPaneDashboard()
			d.notifications.priority = priorityState{}
			cards := core.NewSnapshotMap[string, wiretypes.NotificationCard]()
			cards.Insert("q1", wiretypes.NotificationCard{Badge: core.NotificationKindImportant, SinceMs: 10,
				Entries:   []core.NotificationStackEntry{{CompletedOrdinal: 1, CompletedAtMs: 10, Kind: core.NotificationKindImportant, Message: core.EntryMessageNone{}}},
				Dismissal: core.NotificationDismissalReadThrough{Value: 1}})
			d.SetNotificationCards(&cards)
			when := uint64(40)
			mutableSessionDetail(d, "q1").lastActivityAtMs = &when
			serveAttention(d, []string{"q1"}, attention)
			reason := "target exploded during launch"
			d.state.Mut().Sessions.GetMut("q1").LastError = &reason
			// Even while the transcript is loading, the failure reason is known.
			mutableSessionDetail(d, "q1").transcriptHydration = TranscriptHydrationLoading
			terminal := newRatatuiTestTerminal(120, 30)
			lines := terminal.drawPriority(d, nil)
			deck := d.priorityDeck()
			if len(deck) != 2 || deck[0].published == nil || !deck[1].isFailure() {
				t.Fatalf("events %+v", deck)
			}
			failureKey := deck[1].key()
			if deck[1].target != nil {
				t.Fatalf("failure inherited notification target %#v", deck[1].target)
			}
			body := "× target exploded during launch"
			if attention == core.SessionAttentionUnreachable {
				body = "× The session's worker cannot be reached."
			}
			if !anyLineContains(lines, body) {
				t.Fatalf("failure status %q missing:\n%s", body, strings.Join(lines, "\n"))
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
			empty := core.NewSnapshotMap[string, wiretypes.NotificationCard]()
			d.SetNotificationCards(&empty)
			deck = d.priorityDeck()
			if len(deck) != 1 || deck[0].key() != failureKey {
				t.Fatalf("failure identity changed after notification removal: %+v", deck)
			}
			decision := decisionAt("decision", "q1", 50)
			d.SetDecisionCards([]core.DecisionCard{decision})
			d.SetPriorityTab(PriorityTabDecisions)
			if !d.focusPriorityCard(priorityCardKey{sessionID: "q1", decisionID: decision.DecisionID}) {
				t.Fatal("decision unavailable")
			}
			d.focus = FocusNotifications
			terminal.drawPriority(d, nil)
			d.HandleKey(altKey('1'))
			if action, ok := tabDecisionAction(d, 1).(DashboardActionRespondDecision); !ok || action.DecisionID != decision.DecisionID {
				t.Fatalf("decision action changed: %#v", action)
			}
		})
	}
}

func TestActivityUnstampedEventKeepsAgeUnknownDespiteSortFallback(t *testing.T) {
	for _, fixture := range []struct {
		name string
		form bool
		at   int64
		want string
	}{
		{"completion missing", false, 0, "age unknown"},
		{"completion negative", false, -1, "age unknown"},
		{"completion stamped", false, 30_000, "1m ago"},
		{"form missing", true, 0, "age unknown"},
		{"form negative", true, -1, "age unknown"},
		{"form stamped", true, 30_000, "1m ago"},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			d := notificationsPaneDashboard()
			d.notifications.priority = priorityState{}
			d.nowFunc = func() time.Time { return time.Unix(100, 0) }
			card := wiretypes.NotificationCard{SinceMs: 30_000, Badge: core.NotificationKindImportant}
			if fixture.form {
				card.Form = &wiretypes.CardForm{RaisedAtMs: fixture.at, RequestID: "request", Message: "question"}
			} else {
				card.Entries = []core.NotificationStackEntry{{CompletedOrdinal: 1, CompletedAtMs: fixture.at, Kind: core.NotificationKindImportant, Message: core.EntryMessageNone{}}}
			}
			cards := core.NewSnapshotMap[string, wiretypes.NotificationCard]()
			cards.Insert("q1", card)
			d.SetNotificationCards(&cards)
			deck := d.priorityDeck()
			if len(deck) != 1 || deck[0].recency != 30_000 {
				t.Fatalf("sort fallback: %+v", deck)
			}
			lines := newRatatuiTestTerminal(100, 25).drawPriority(d, nil)
			if !anyLineContains(lines, fixture.want) {
				t.Fatalf("missing %q:\n%s", fixture.want, strings.Join(lines, "\n"))
			}
		})
	}
}

func TestActivityFIFOReconcilesPublicationsWhileAway(t *testing.T) {
	d := notificationsPaneDashboard()
	d.ShowSession()
	d.BeginPriorityPublication()
	cards := core.NewSnapshotMap[string, wiretypes.NotificationCard]()
	q1 := wiretypes.NotificationCard{SinceMs: 100_000, Badge: core.NotificationKindImportant,
		Entries: []core.NotificationStackEntry{{CompletedOrdinal: 1, CompletedAtMs: 100_000, Kind: core.NotificationKindImportant, Message: core.EntryMessageNone{}}}}
	i1 := wiretypes.NotificationCard{SinceMs: 200_000, Badge: core.NotificationKindImportant,
		Entries: []core.NotificationStackEntry{{CompletedOrdinal: 1, CompletedAtMs: 200_000, Kind: core.NotificationKindImportant, Message: core.EntryMessageNone{}}}}
	cards.Insert("q1", q1)
	cards.Insert("i1", i1)
	d.SetNotificationCards(&cards)
	d.EndPriorityPublication()
	ids := func() []priorityCardKey {
		var keys []priorityCardKey
		for _, event := range d.priorityEntries(PriorityTabActivity) {
			keys = append(keys, event.key())
		}
		return keys
	}
	initial := ids()
	if len(initial) != 2 || initial[0].sessionID != "q1" || initial[1].sessionID != "i1" {
		t.Fatalf("bootstrap order %v", initial)
	}
	if d.PriorityWaiting() != 2 {
		t.Fatalf("initial unseen %d", d.PriorityWaiting())
	}
	// One publication carries an old completion and an old unreachable
	// episode: both append, with the failure last, before Activity is opened.
	d.BeginPriorityPublication()
	q1.Entries = append(q1.Entries, core.NotificationStackEntry{CompletedOrdinal: 2, CompletedAtMs: 1, Kind: core.NotificationKindImportant, Message: core.EntryMessageNone{}})
	cards.Insert("q1", q1)
	d.SetNotificationCards(&cards)
	failure := runningSession()
	failure.ID = "offline"
	failure.UpdatedAt = ""
	d.state.Mut().Sessions.Insert(failure.ID, failure)
	old := uint64(1)
	(*d.sessionDetails.Mut())[failure.ID] = &SessionDetail{lastActivityAtMs: &old}
	serveAttention(d, []string{failure.ID}, core.SessionAttentionUnreachable)
	// A read during a publication sees the previous complete queue.
	if got := ids(); !slices.Equal(got, initial) {
		t.Fatalf("intermediate publication visible: %v", got)
	}
	d.EndPriorityPublication()
	got := ids()
	if len(got) != 4 || !slices.Equal(got[:2], initial) || got[2].sessionID != "q1" || got[2].event.ordinal != 2 || got[3].sessionID != "offline" {
		t.Fatalf("arrivals not appended: %v", got)
	}
	deck := d.priorityDeck()
	if !deck[3].unstamped {
		t.Fatal("new failure showed transcript age as failure age")
	}
	if d.PriorityWaiting() != 4 {
		t.Fatalf("unseen before visit %d", d.PriorityWaiting())
	}
	d.SetNotificationCards(&cards)
	if again := ids(); !slices.Equal(got, again) {
		t.Fatalf("republication reordered %v -> %v", got, again)
	}
	d.ShowPriority()
	newRatatuiTestTerminal(120, 30).drawPriority(d, nil)
	if d.PriorityWaiting() != 0 {
		t.Fatalf("live unseen %d", d.PriorityWaiting())
	}
	d.SelectActiveSession("q2")
	d.BeginPriorityPublication()
	q1.Entries = q1.Entries[1:]
	cards.Insert("q1", q1)
	i1.Entries = append(i1.Entries, core.NotificationStackEntry{CompletedOrdinal: 2, CompletedAtMs: 1, Kind: core.NotificationKindImportant, Message: core.EntryMessageNone{}})
	cards.Insert("i1", i1)
	d.SetNotificationCards(&cards)
	d.EndPriorityPublication()
	got = ids()
	if len(got) != 4 || got[0] != initial[1] || got[1].event.ordinal != 2 || got[1].sessionID != "q1" || got[2].sessionID != "offline" || got[3].sessionID != "i1" || got[3].event.ordinal != 2 {
		t.Fatalf("withdrawal or new arrival reordered survivors: %v", got)
	}
	if d.PriorityWaiting() != 1 {
		t.Fatalf("unseen after visit %d", d.PriorityWaiting())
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
	d.SetNotificationCards(&cards)
	d.notifications.messages = make(map[notificationMessageKey]notificationMessage)
	for _, message := range []string{"first", "question", "update"} {
		text := message
		d.notifications.messages[messageKey("q1", NotificationReadSourceItem{Value: message})] = notificationMessage{text: &text}
	}
	terminal := newRatatuiTestTerminal(120, 35)
	check := func(lines []string) {
		t.Helper()
		for _, text := range []string{"? question", "! update"} {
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

func TestActivityUnmuteSuppressesPublishedHistory(t *testing.T) {
	d := notificationsPaneDashboard()
	d.notifications.priority = priorityState{}
	cards := core.NewSnapshotMap[string, wiretypes.NotificationCard]()
	card := wiretypes.NotificationCard{Badge: core.NotificationKindImportant}
	for i := uint64(1); i <= 1001; i++ {
		card.Entries = append(card.Entries, core.NotificationStackEntry{CompletedOrdinal: i, CompletedAtMs: int64(i), Kind: core.NotificationKindImportant, Message: core.EntryMessageNone{}})
	}
	cards.Insert("q1", card)
	oldDecision := decisionAt("old", "q1", 1)
	checkin := decisionAt("checkin", "q1", 2000)
	checkin.Kind = core.DecisionCardKindReviewCheckin
	d.BeginPriorityPublication()
	d.SetNotificationCards(&cards)
	d.SetDecisionCards([]core.DecisionCard{oldDecision, checkin})
	d.EndPriorityPublication()
	if len(d.priorityEntries(PriorityTabActivity)) != 1000 || len(d.activity.discarded) == 0 {
		t.Fatal("initial history should be capped")
	}
	newRatatuiTestTerminal(120, 30).drawPriority(d, nil)
	d.SelectActiveSession("q2")
	// The daemon drops notification cards while muted; decision cards can
	// arrive on a separate feed and initially still carry the old flag.
	d.BeginPriorityPublication()
	d.state.Mut().Sessions.GetMut("q1").NotificationsIgnored = true
	cards.Remove("q1")
	d.SetNotificationCards(&cards)
	serveAttention(d, []string{"q1"}, core.SessionAttentionUnreachable)
	d.EndPriorityPublication()
	foundCheckin := false
	for _, event := range d.priorityEntries(PriorityTabActivity) {
		if event.sessionID == "q1" && (event.decision == nil || !event.decision.IsReviewCheckin()) {
			t.Fatalf("muted event remains: %+v", event.key())
		}
		foundCheckin = foundCheckin || event.decision != nil && event.decision.IsReviewCheckin()
	}
	if !foundCheckin {
		t.Fatal("mute hid the review check-in")
	}
	for key := range d.activity.discarded {
		if key.sessionID == "q1" && key.decisionID != "checkin" {
			t.Fatalf("muted event retained a slot: %+v", key)
		}
	}
	oldDecision.HiddenInPriority = true
	d.SetDecisionCards([]core.DecisionCard{oldDecision, checkin})
	// Completion and form appeared while muted; the restored card and the
	// unmute state arrive in one runtime publication.
	card.Entries = append(card.Entries, core.NotificationStackEntry{CompletedOrdinal: 1002, CompletedAtMs: 1002, Kind: core.NotificationKindImportant, Message: core.EntryMessageNone{}})
	card.Form = &wiretypes.CardForm{RequestID: "muted-form", RaisedAtMs: 1002, Message: "question"}
	d.BeginPriorityPublication()
	d.state.Mut().Sessions.GetMut("q1").NotificationsIgnored = false
	cards.Insert("q1", card)
	d.SetNotificationCards(&cards)

	d.EndPriorityPublication()

	oldDecision.HiddenInPriority = false
	d.SetDecisionCards([]core.DecisionCard{oldDecision, checkin})
	deck := d.priorityEntries(PriorityTabActivity)
	for _, event := range deck {
		if event.sessionID == "q1" && (event.decision == nil || !event.decision.IsReviewCheckin()) {
			t.Fatalf("unmute backfilled history: %+v", event.key())
		}
	}
	if got := d.PriorityWaiting(); got != 0 {
		t.Fatalf("unmute yielded %d unseen", got)
	}
	if got := len(d.priorityEntries(PriorityTabDecisions)); got < 2 {
		t.Fatalf("Decisions should remain independent: got %d", got)
	}
	card.Entries = append(card.Entries, core.NotificationStackEntry{CompletedOrdinal: 1003, CompletedAtMs: 1, Kind: core.NotificationKindImportant, Message: core.EntryMessageNone{}})
	cards.Insert("q1", card)
	d.SetNotificationCards(&cards)
	deck = d.priorityEntries(PriorityTabActivity)
	if len(deck) == 0 || deck[len(deck)-1].key().event.ordinal != 1003 {
		t.Fatalf("new completion did not append: %+v", deck)
	}
	if got := d.PriorityWaiting(); got != 1 {
		t.Fatalf("new completion yielded %d unseen", got)
	}
	newDecision := decisionAt("new", "q1", 1)
	d.SetDecisionCards([]core.DecisionCard{oldDecision, checkin, newDecision})
	deck = d.priorityEntries(PriorityTabActivity)
	if deck[len(deck)-1].key().decisionID != "new" || d.PriorityWaiting() != 2 {
		t.Fatalf("new decision did not append and count: last=%+v, unseen=%d", deck[len(deck)-1].key(), d.PriorityWaiting())
	}
	// Once withdrawn, discarded identities need no retained bookkeeping.
	card.Entries = card.Entries[len(card.Entries)-1:]
	card.Form = nil
	cards.Insert("q1", card)
	d.SetNotificationCards(&cards)
	d.priorityEntries(PriorityTabActivity)
	for key := range d.activity.discarded {
		if key.sessionID == "q1" && key.event.kind == priorityEventCompletion {
			t.Fatalf("withdrawn completion retained: %+v", key)
		}
	}
}

func TestActivityFailureKeepsPositionDuringUnrelatedDismissal(t *testing.T) {
	d := notificationsPaneDashboard()
	d.ShowSession()
	cards := core.NewSnapshotMap[string, wiretypes.NotificationCard]()
	d.SetNotificationCards(&cards)
	id := "failure"
	session := runningSession()
	session.ID = id
	d.state.Mut().Sessions.Insert(id, session)
	serveAttention(d, []string{id}, core.SessionAttentionUnreachable)
	read := core.NotificationDismissalReadThrough{Value: 7}
	d.notificationDismissals.Mut().Insert(id, read)
	deck := d.priorityEntries(PriorityTabActivity)
	if len(deck) != 1 || deck[0].sessionID != id {
		t.Fatalf("initial failure: %+v", deck)
	}
	failure := deck[0].key()
	cards.Insert("q1", wiretypes.NotificationCard{Badge: core.NotificationKindImportant, Entries: []core.NotificationStackEntry{{CompletedOrdinal: 1, Kind: core.NotificationKindImportant, Message: core.EntryMessageNone{}}}})
	d.SetNotificationCards(&cards)
	if _, ok := d.beginDismissNotificationFor(id); ok {
		t.Fatal("offered a read-through dismissal")
	}
	d.submitNotificationTarget(id, read)
	deck = d.priorityEntries(PriorityTabActivity)
	if len(deck) != 2 || deck[0].key() != failure || deck[1].sessionID != "q1" {
		t.Fatalf("read-through dismissal changed FIFO position: %+v", deck)
	}
	if _, ok := d.beginDismissNotificationFor(id); ok {
		t.Fatal("allowed a second concurrent dismissal")
	}
	// An accepted read receipt also must not hide the independent failure.
	mutableSessionDetail(d, id).notificationDismissal = NotificationDismissalStateAccepted{Target: read}
	deck = d.priorityEntries(PriorityTabActivity)
	if len(deck) != 2 || deck[0].key() != failure {
		t.Fatalf("accepted read-through hid or moved failure: %+v", deck)
	}
	// A previous failure generation may still be in flight when another is
	// published; only the matching failure is suppressed.
	old := core.NotificationDismissalFailure{Value: core.FailureIdentity{Generation: 1}}
	current := core.NotificationDismissalFailure{Value: core.FailureIdentity{Generation: 2}}
	mutableSessionDetail(d, id).notificationDismissal = NotificationDismissalStateSubmitting{Value: old}
	d.notificationDismissals.Mut().Insert(id, current)
	deck = d.priorityEntries(PriorityTabActivity)
	if len(deck) != 2 || deck[1].sessionID != id || deck[1].key().event.ordinal != 2 {
		t.Fatalf("old failure dismissal hid new generation: %+v", deck)
	}
	mutableSessionDetail(d, id).notificationDismissal = NotificationDismissalStateSubmitting{Value: current}
	deck = d.priorityEntries(PriorityTabActivity)
	if len(deck) != 1 || deck[0].sessionID != "q1" {
		t.Fatalf("matching dismissal did not hide failure: %+v", deck)
	}
	mutableSessionDetail(d, id).notificationDismissal = NotificationDismissalStateAccepted{Target: current}
	if deck = d.priorityEntries(PriorityTabActivity); len(deck) != 1 || deck[0].sessionID != "q1" {
		t.Fatalf("accepted matching dismissal did not hide failure: %+v", deck)
	}
}

func TestEmptyDecisionsHintDoesNotDescribeSeenActivityAsWaiting(t *testing.T) {
	d := notificationsPaneDashboard()
	d.notifications.priority = priorityState{}
	cards := core.NewSnapshotMap[string, wiretypes.NotificationCard]()
	card := wiretypes.NotificationCard{Badge: core.NotificationKindImportant, Entries: []core.NotificationStackEntry{{CompletedOrdinal: 1, Kind: core.NotificationKindImportant, Message: core.EntryMessageNone{}}}}
	cards.Insert("q1", card)
	d.SetNotificationCards(&cards)
	terminal := newRatatuiTestTerminal(120, 30)
	terminal.drawPriority(d, nil)
	d.SetPriorityTab(PriorityTabDecisions)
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
	d.SetNotificationCards(&cards)
	check(1)
}

func TestActivityCountsOnlyEventsRenderedInStream(t *testing.T) {
	d := notificationsPaneDashboard()
	d.notifications.priority = priorityState{}
	cards := core.NewSnapshotMap[string, wiretypes.NotificationCard]()
	card := wiretypes.NotificationCard{Badge: core.NotificationKindImportant, Entries: []core.NotificationStackEntry{{CompletedOrdinal: 1, Kind: core.NotificationKindImportant, Message: core.EntryMessageNone{}}}}
	cards.Insert("q1", card)
	d.SetNotificationCards(&cards)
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
	if d.PriorityWaiting() != 0 || !anyLineContains(lines, "Activity (0)") || !anyLineContains(lines, "0 updates") {
		t.Fatalf("visible Activity did not clear counts in the same frame:\n%s", strings.Join(lines, "\n"))
	}
	card.Entries = append(card.Entries, core.NotificationStackEntry{CompletedOrdinal: 2, Kind: core.NotificationKindImportant, Message: core.EntryMessageNone{}})
	cards.Insert("q1", card)
	d.SetNotificationCards(&cards)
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
	d.SetNotificationCards(&cards)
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
	if !anyLineContains(lines, "? Loading form") {
		t.Fatalf("selected form is missing question marker:\n%s", strings.Join(lines, "\n"))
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
		if deck[i].workComplete != nil && deck[i].workComplete.EpisodeID == "ep-click-1" {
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
	d.SetNotificationCards(&cards)
	attn := core.NewSnapshotMap[string, core.SessionAttention]()
	for id, level := range d.servedAttention.Get().All() {
		attn.Insert(id, *level)
	}
	attn.Insert("d2", core.SessionAttentionNeedsInput)
	d.SetSessionAttention(attn)

	v := d.verdict("d1")
	v.WorkComplete = &core.WorkCompleteNotice{EpisodeID: "ep-header-1", IdleSinceMs: now - 10_000}
	d.setSessionVerdict("d1", v)

	d.SetPriorityTab(PriorityTabDecisions)
	newRatatuiTestTerminal(120, 80).drawPriority(d, nil)

	deck := d.priorityDeck()
	var workKey, questionKey, decisionKey *priorityCardKey
	for i := range deck {
		k := deck[i].key()
		switch {
		case deck[i].workComplete != nil:
			workKey = &k
		case deck[i].decision != nil:
			decisionKey = &k
		case deck[i].sessionID == "d2":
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
	d.SetDecisionCards(nil)
	if title, _, ok := d.newestDecisionPreview(); !ok || title != form.Message {
		t.Fatalf("expected the native request alone in the preview, got %q", title)
	}
}

func TestActivityFeedReadKeepsMessageAfterPrune(t *testing.T) {
	d := notificationsPaneDashboard()
	item := core.NotificationStackEntry{CompletedOrdinal: 5, CompletedAtMs: 10, Kind: core.NotificationKindImportant, Message: core.EntryMessageFound{Value: "retained"}}
	feed := core.ActivityFeed{Revision: 1, HighWaterSeq: 42, Entries: []core.ActivityFeedEntry{{Kind: core.ActivityCompletion, SessionID: "q1", Seq: 42, Completion: &item, CreatedAtMs: 10}}}
	d.SetActivityFeed(&feed)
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
	read.ReadThroughSeq = 42
	d.SetActivityFeed(&read)
	deck := d.priorityDeck()
	if d.PriorityWaiting() != 0 || len(deck) != 1 || d.notificationReadRequest(&deck[0]) == nil {
		t.Fatal("read removed the retained message or lost its selector")
	}
}

func TestActivityFeedInterleavesFormsFromOneSession(t *testing.T) {
	d := notificationsPaneDashboard()
	first, second := "first", "second"
	feed := core.ActivityFeed{Revision: 1, HighWaterSeq: 3, Entries: []core.ActivityFeedEntry{
		{Kind: core.ActivityForm, Seq: 1, SessionID: "q1", Holder: "q1", RequestID: "a", FormMessage: &first},
		{Kind: core.ActivityCompletion, Seq: 2, SessionID: "i1", Completion: &core.NotificationStackEntry{CompletedOrdinal: 1, Message: core.EntryMessageNone{}}},
		{Kind: core.ActivityForm, Seq: 3, SessionID: "q1", Holder: "q1", RequestID: "b", FormMessage: &second},
	}}
	d.SetActivityFeed(&feed)
	deck := d.priorityDeck()
	if len(deck) != 3 || deck[0].published.Form.Message != first || deck[1].sessionID != "i1" || deck[2].published.Form.Message != second || d.PriorityWaiting() != 3 {
		t.Fatalf("deck: %+v", deck)
	}
}

func TestActivityQuestionIsReadableWithoutLiveCard(t *testing.T) {
	d := notificationsPaneDashboard()
	card := decisionAt("in-transit", "q1", 20)
	d.SetActivityFeed(&core.ActivityFeed{Revision: 1, HighWaterSeq: 45, Entries: []core.ActivityFeedEntry{
		{Kind: core.ActivityCompletion, SessionID: "i1", Seq: 41, Completion: &core.NotificationStackEntry{CompletedOrdinal: 1, Message: core.EntryMessageNone{}}},
		{Kind: core.ActivityDecision, SessionID: "q1", Seq: 43, DecisionID: card.DecisionID, Headline: "Which region?"},
		{Kind: core.ActivityCompletion, SessionID: "i1", Seq: 45, Completion: &core.NotificationStackEntry{CompletedOrdinal: 2, Message: core.EntryMessageNone{}}},
	}})
	lines := newRatatuiTestTerminal(120, 30).drawPriority(d, nil)
	if got := d.TakeDrawnActivity(); got != 45 || !anyLineContains(lines, "Which region?") {
		t.Fatalf("read through %d with no live card: %v", got, lines)
	}
	if entry := d.priorityDeck()[1]; entry.allowsQuickReply() || d.entryIsDecision(&entry) {
		t.Fatal("history offered a response")
	}
	d.SetDecisionCards([]core.DecisionCard{card})
	newRatatuiTestTerminal(120, 30).drawPriority(d, nil)
	if got := d.TakeDrawnActivity(); got != 45 {
		t.Fatalf("acknowledged %d after the card arrived, want 45", got)
	}
}

func TestActivityHistoryDoesNotActOnReusedForm(t *testing.T) {
	d := notificationsPaneDashboard()
	first, next := "First request", "Second request"
	d.SetActivityFeed(&core.ActivityFeed{Revision: 1, HighWaterSeq: 4, Entries: []core.ActivityFeedEntry{
		{Seq: 1, Kind: core.ActivityForm, SessionID: "q1", Historical: true, Holder: "q1", RequestID: "same", FormMessage: &first},
		{Seq: 2, Kind: core.ActivityWorkComplete, SessionID: "q1", Historical: true, EpisodeID: "done"},
		{Seq: 3, Kind: core.ActivityFailure, SessionID: "q1", Historical: true, Headline: "Worker stopped"},
		{Seq: 4, Kind: core.ActivityForm, SessionID: "q1", Holder: "q1", RequestID: "same", FormMessage: &next},
	}})
	deck := d.priorityDeck()
	if len(deck) != 4 || !d.cardFormRequested(&deck[3]) {
		t.Fatalf("deck: %+v", deck)
	}
	for i, want := range []string{first, "Agent has finished its work", "Worker stopped"} {
		e := &deck[i]
		if d.selectedNotificationText(e) != want || e.key() == deck[3].key() || d.cardFormRequested(e) || e.allowsQuickReply() || d.entryIsDecision(e) || e.target != nil {
			t.Fatalf("history %d picked up live actions or changed content: %+v", i, e)
		}
	}
}

func TestActivityDecisionResponseIsReadOnly(t *testing.T) {
	d := notificationsPaneDashboard()
	d.SetDecisionCards([]core.DecisionCard{decisionAt("other", "q1", 10)})
	d.SetActivityFeed(&core.ActivityFeed{Revision: 1, HighWaterSeq: 2, Entries: []core.ActivityFeedEntry{
		{Seq: 1, SessionID: "q1", Kind: core.ActivityResponse, Historical: true, DecisionID: "one", Headline: "Old choice", Response: &core.ActivityResponseContent{Dismissed: true}},
		{Seq: 2, SessionID: "q1", Kind: core.ActivityResponse, Historical: true, DecisionID: "two", Headline: "New choice", Response: &core.ActivityResponseContent{Choice: "Continue", Note: "Use green"}},
	}})
	lines := newRatatuiTestTerminal(120, 40).drawPriority(d, nil)
	deck := d.priorityDeck()
	if len(deck) != 2 || deck[0].key() == deck[1].key() || !anyLineContains(lines, "Your decision") || !anyLineContains(lines, "Continue") || !anyLineContains(lines, "Use green") || !strings.Contains(d.selectedNotificationText(&deck[0]), "Dismissed") {
		t.Fatalf("responses:\n%s", strings.Join(lines, "\n"))
	}
	for i := range deck {
		entry := &deck[i]
		if entry.allowsQuickReply() || d.entryIsDecision(entry) || d.cardFormRequested(entry) || d.notificationReadRequest(entry) != nil {
			t.Fatal("response treated as an active request")
		}
	}
}

func TestActivityReviewAnswerOnMutedSession(t *testing.T) {
	d := notificationsPaneDashboard()
	d.state.Mut().Sessions.GetMut("q1").NotificationsIgnored = true
	d.SetActivityFeed(&core.ActivityFeed{Revision: 1, HighWaterSeq: 1, Entries: []core.ActivityFeedEntry{
		{Seq: 1, SessionID: "q1", Kind: core.ActivityResponse, Historical: true, ReviewCheckin: true, DecisionID: "gate", Response: &core.ActivityResponseContent{Choice: "Continue"}},
	}})
	if deck := d.priorityDeck(); len(deck) != 1 || !strings.Contains(d.selectedNotificationText(&deck[0]), "Continue") {
		t.Fatalf("review on muted session: %+v", deck)
	}
}

func TestPriorityAnswersRetainTheirOwnMessageAndSkipIdentity(t *testing.T) {
	d := decisionCardOnlyDashboard()
	feed := core.ActivityFeed{Revision: 1, HighWaterSeq: 3}
	for i, id := range []string{"first", "update", "second"} {
		seq := uint64(i + 1)
		entry := core.NotificationStackEntry{CompletedOrdinal: seq, CompletedAtMs: int64(seq), Kind: core.NotificationKindImportant, Message: core.EntryMessageFound{Value: id}, Relevance: &core.TurnRelevance{Answer: id != "update", Importance: 1}}
		if id == "update" {
			entry.Relevance.Importance = 4
		}
		feed.Entries = append(feed.Entries, core.ActivityFeedEntry{Seq: seq, SessionID: "d1", CreatedAtMs: int64(seq), Kind: core.ActivityCompletion, Completion: &entry})
	}
	feed.Answers = []core.ActivityFeedEntry{feed.Entries[0], feed.Entries[2]}
	d.SetActivityFeed(&feed)
	d.SetPriorityTab(PriorityTabDecisions)
	if all, decisions := d.priorityCounts(); all != 3 || decisions != 2 {
		t.Fatalf("Activity %d, Decisions %d", all, decisions)
	}
	deck := d.priorityDeck()
	if len(deck) != 2 || deck[1].event.ordinal != 3 || deck[0].event.ordinal != 1 {
		t.Fatalf("answers = %+v", deck)
	}
	if request := d.notificationReadRequest(&deck[1]); request == nil || request.Source != (NotificationReadSourceItem{Value: "second"}) {
		t.Fatalf("read = %+v", request)
	}
	drawn(d, 140, 90)
	ignore := SurfaceControlNotification{Command: CommandIdNotificationIgnoreSession, SessionID: "d1", Event: deck[1].event}
	area, ok := d.surfaceForm.ControlArea(ignore)
	if !ok {
		t.Fatal("missing Ignore on the answer without a work completion")
	}
	want := DashboardActionSetSessionNotificationsIgnored{SessionID: "d1", NotificationIgnoreChange: core.NotificationIgnoreChange{Ignored: true, WorkCompleteOnly: true}}
	if got := paneControlsClick(d, uv.Pos(area.Min.X+1, area.Min.Y)); got != want {
		t.Fatalf("ignore answer: %#v", got)
	}
	d.state.Mut().Sessions.GetMut("d1").WorkCompleteIgnored = true
	if _, _, shown := d.newestDecisionPreview(); shown || d.priorityDecisionCount() != 0 || len(d.priorityDeck()) != 0 {
		t.Fatal("ignored answers still in Decisions")
	}
	d.SetPriorityTab(PriorityTabActivity)
	if len(d.priorityDeck()) != 3 {
		t.Fatal("Ignore hid Activity entries")
	}
	d.state.Mut().Sessions.GetMut("d1").WorkCompleteIgnored = false
	d.SetPriorityTab(PriorityTabDecisions)
	if len(d.priorityDeck()) != 2 {
		t.Fatal("restoring work completions did not restore both answers")
	}
	d.focusPriorityCard(deck[1].key())
	d.notificationSkip()
	if deck := d.priorityDeck(); deck[1].event.ordinal != 1 {
		t.Fatal("skipping the newest answer also skipped the older one")
	}
	d.focusPriorityCard(deck[0].key())
	action, ok := d.notificationClear().(DashboardActionDismissNotification)
	if !ok || action.SessionID != "d1" || action.Target != (core.NotificationDismissalAnswer{CompletedOrdinal: 1}) {
		t.Fatalf("dismiss action = %+v", action)
	}
	if d.TakeDrawnActivity() != 0 {
		t.Fatal("Decisions marked Activity read")
	}
}
