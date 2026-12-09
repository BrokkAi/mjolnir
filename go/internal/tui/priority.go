// The Priority view: the one place everything that wants a person is
// listed, newest first, as a scrolling deck of cards.
//
// The right-hand side of the dashboard is one full-height viewport that shows
// either Priority or the selected session's conversation. [MainView] is the
// single owner of which; nothing else records it. Priority is reached by its
// pinned row at the top of Sessions, by the `N waiting` chip drawn over a
// conversation, or by its command, and it is left by choosing a session.
//
// The deck merges Decision Cards and ordinary notification cards by time. A
// Decision Card does not replace a session's other cards: a prose question
// about something else, or a form, stays beside it.

package tui

import (
	"cmp"
	"slices"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// MainView is what the dashboard's single main viewport shows.
type MainView uint8

const (
	// MainViewSession shows the selected session's conversation and composer.
	MainViewSession MainView = iota
	// MainViewPriority shows the Priority deck.
	MainViewPriority
)

// PriorityFilter is which cards the Priority deck lists.
type PriorityFilter uint8

const (
	PriorityFilterAll PriorityFilter = iota
	PriorityFilterDecisions
)

func (f PriorityFilter) label() string {
	if f == PriorityFilterDecisions {
		return "Decisions only"
	}
	return "All"
}

// priorityPin is the card the person chose, found again by session and
// decision id. index is where it sat, so that when it resolves the card that
// takes its place is its neighbour rather than the head of the deck.
type priorityPin struct {
	sessionID  string
	decisionID string
	index      int
}

// priorityState is the Priority view's own state. It survives a trip to a
// session: leaving Priority changes only [DashboardState.mainView].
type priorityState struct {
	filter PriorityFilter
	// selected is nil while the deck's head is the selection.
	selected *priorityPin
	// top is the first deck index the viewport drew.
	top int
}

var (
	// priorityPrefixChord shows Priority after the prefix key, and
	// priorityDirectChord in `mj simple`. Priority has no `[keys]` action, so
	// neither can be rebound; a binding on the same key wins over both.
	priorityPrefixChord = core.NormalizeKeyCombo(core.NewKeyCombo(core.KeyNameChar{Value: 'p'}, core.Modifiers{Shift: true}))
	priorityDirectChord = core.NormalizeKeyCombo(core.NewKeyCombo(core.KeyNameChar{Value: 'p'}, core.Modifiers{Ctrl: true, Alt: true, Shift: true}))
)

// priorityShortcutLabel is the key that shows Priority, as it is written.
// False when the person bound that very key to something else, which wins
// (see [DashboardState.RouteBoundKey]): advertising it would mislead.
func (d *DashboardState) priorityShortcutLabel() (string, bool) {
	if d.simpleMode {
		if _, taken := d.keybinds.ResolveDirect(priorityDirectChord); taken {
			return "", false
		}
		return core.FormatKeyCombo(priorityDirectChord), true
	}
	if _, taken := d.keybinds.ResolvePrefix(priorityPrefixChord); taken {
		return "", false
	}
	return d.keybinds.PrefixLabel() + " " + core.FormatKeyCombo(priorityPrefixChord), true
}

// SurfaceControlPriority is a click on the Priority deck itself. A card
// control names its card, not its place in the deck: the deck can change
// between the press and the release.
type SurfaceControlPriority struct {
	Kind priorityControlKind
	// SessionID and DecisionID name the card for priorityControlCard.
	SessionID  string
	DecisionID string
	// Index is the filter for priorityControlFilter.
	Index int
}

type priorityControlKind uint8

const (
	// priorityControlCard selects the named card.
	priorityControlCard priorityControlKind = iota
	// priorityControlFilter sets the filter to PriorityFilter(Index).
	priorityControlFilter
	// priorityControlStep moves the selection by Index (-1 or 1), for a
	// viewport too short to draw previews.
	priorityControlStep
	// priorityControlWaiting shows Priority from a conversation.
	priorityControlWaiting
)

func (SurfaceControlPriority) isSurfaceControl() {}

// VisibleConversationSessionID is the session whose conversation the person
// is looking at: none while Priority fills the viewport, whatever session the
// list remembers behind it. Alerts, read receipts and visibility all ask here.
func (d *DashboardState) VisibleConversationSessionID() (string, bool) {
	if d.ViewingPriority() {
		return "", false
	}
	return d.CurrentSessionID()
}

// ViewingPriority is whether the main viewport shows Priority.
func (d *DashboardState) ViewingPriority() bool {
	return d.mainView == MainViewPriority
}

// ShowPriority makes Priority the main viewport. The keyboard moves to it
// from a conversation, which is no longer on screen.
func (d *DashboardState) ShowPriority() {
	d.mainView = MainViewPriority
	d.attentionNavigation = nil
	d.normalizeFocus()
}

// ShowSession makes the selected session the main viewport.
func (d *DashboardState) ShowSession() {
	// Leaving the deck remembers the card that is expanded right now, even
	// when it is only the head by default or the neighbour of a pin that
	// resolved: a newer card must not take its place while the person is
	// away.
	if d.mainView == MainViewPriority {
		if deck := d.priorityDeck(); len(deck) > 0 {
			d.selectPriorityCard(d.prioritySelectedIndex(deck))
		}
	}
	d.mainView = MainViewSession
	d.normalizeFocus()
}

// normalizeFocus keeps the keyboard on something the main viewport draws:
// the Priority deck while it is shown, the conversation while it is not.
func (d *DashboardState) normalizeFocus() {
	switch d.mainView {
	case MainViewPriority:
		if d.focus == FocusPrompt || d.focus == FocusTranscript {
			d.focus = FocusNotifications
		}
	case MainViewSession:
		if d.focus == FocusNotifications {
			d.focus = FocusSessions
		}
	}
}

// focusRing is the Tab ring for the main viewport on screen.
func (d *DashboardState) focusRing() []Focus {
	ring := make([]Focus, 0, len(focusOrder))
	for _, focus := range focusOrder {
		switch {
		case focus == FocusNotifications && d.mainView != MainViewPriority:
		case (focus == FocusTranscript || focus == FocusPrompt) && d.mainView == MainViewPriority:
		default:
			ring = append(ring, focus)
		}
	}
	return ring
}

// PriorityFilter is the deck's filter.
func (d *DashboardState) PriorityFilter() PriorityFilter {
	return d.notifications.priority.filter
}

// SetPriorityFilter chooses which cards the deck lists. The pinned card is
// kept when the new filter still lists it.
func (d *DashboardState) SetPriorityFilter(filter PriorityFilter) {
	state := &d.notifications.priority
	if state.filter == filter {
		return
	}
	state.filter = filter
	state.top = 0
}

// PriorityWaiting is how many cards want the person, whatever the filter: the
// count the Sessions row and the `N waiting` chip show.
func (d *DashboardState) PriorityWaiting() int {
	return len(d.priorityEntries(PriorityFilterAll))
}

// priorityDecisionCount is how many of the waiting cards are Decision Cards.
func (d *DashboardState) priorityDecisionCount() int {
	return len(d.priorityEntries(PriorityFilterDecisions))
}

// priorityEntries is the deck for filter: every waiting card, with the
// skipped ones last, and the rest newest first. A tie goes to the Decision
// Card, then to the lower id.
func (d *DashboardState) priorityEntries(filter PriorityFilter) []NotificationEntry {
	entries := d.displayableNotificationEntries()
	if filter == PriorityFilterDecisions {
		entries = slices.DeleteFunc(entries, func(entry NotificationEntry) bool { return entry.decision == nil })
	}
	skipRank := func(entry *NotificationEntry) int {
		return slices.IndexFunc(d.notifications.skipped, entry.matchesSkip)
	}
	slices.SortStableFunc(entries, func(a, b NotificationEntry) int {
		return cmp.Or(
			cmp.Compare(skipRank(&a), skipRank(&b)),
			cmp.Compare(b.recency, a.recency),
			cmp.Compare(combinedFlag(a.decision == nil), combinedFlag(b.decision == nil)),
			strings.Compare(a.sortID(), b.sortID()),
		)
	})
	return entries
}

// sortID is the id a tie in time is broken by.
func (e *NotificationEntry) sortID() string {
	if e.decision != nil {
		return e.decision.DecisionID
	}
	return e.sessionID
}

// matches is whether entry is the card the pin names.
func (p *priorityPin) matches(entry *NotificationEntry) bool {
	return entry.sessionID == p.sessionID && entry.decisionID() == p.decisionID
}

// priorityDeck is the deck as the filter shows it.
func (d *DashboardState) priorityDeck() []NotificationEntry {
	return d.priorityEntries(d.notifications.priority.filter)
}

// prioritySelectedIndex is the deck position of the selected card: the
// pinned one, else the one that took its place, else the head.
func (d *DashboardState) prioritySelectedIndex(deck []NotificationEntry) int {
	if len(deck) == 0 {
		return 0
	}
	pin := d.notifications.priority.selected
	if pin == nil {
		return 0
	}
	if index := slices.IndexFunc(deck, func(entry NotificationEntry) bool { return pin.matches(&entry) }); index >= 0 {
		return index
	}
	return min(pin.index, len(deck)-1)
}

// notificationEntries is the deck with the selected card first. Every reader
// that acts on "the displayed card" reads entries[0], so the selection has
// one owner.
func (d *DashboardState) notificationEntries() []NotificationEntry {
	deck := d.priorityDeck()
	if selected := d.prioritySelectedIndex(deck); selected > 0 {
		head := deck[selected]
		copy(deck[1:selected+1], deck[:selected])
		deck[0] = head
	}
	return deck
}

// selectPriorityCard pins the card at deck position index.
func (d *DashboardState) selectPriorityCard(index int) {
	deck := d.priorityDeck()
	if index < 0 || index >= len(deck) {
		return
	}
	entry := &deck[index]
	d.notifications.priority.selected = &priorityPin{
		sessionID:  entry.sessionID,
		decisionID: entry.decisionID(),
		index:      index,
	}
	d.notifications.decisions.qaArmed = false
}

// movePriorityCard moves the selection by delta cards, stopping at the ends.
func (d *DashboardState) movePriorityCard(delta int) {
	deck := d.priorityDeck()
	if len(deck) == 0 {
		return
	}
	d.selectPriorityCard(min(max(d.prioritySelectedIndex(deck)+delta, 0), len(deck)-1))
}

// clearPriorityPin returns the selection to the head of the deck, as a Skip
// does: the card just skipped has moved behind the rest.
func (d *DashboardState) clearPriorityPin() {
	d.notifications.priority.selected = nil
}

func (d *DashboardState) priorityNavigationAvailable(delta int) Availability {
	deck := d.priorityDeck()
	index := d.prioritySelectedIndex(deck) + delta
	if len(deck) == 0 || index < 0 || index >= len(deck) {
		return AvailabilityHidden{}
	}
	return AvailabilityReady{}
}

// togglePriorityFilter flips between All and Decisions only.
func (d *DashboardState) togglePriorityFilter() DashboardAction {
	if d.notifications.priority.filter == PriorityFilterAll {
		d.SetPriorityFilter(PriorityFilterDecisions)
	} else {
		d.SetPriorityFilter(PriorityFilterAll)
	}
	return DashboardActionNone{}
}

// activatePriorityControl runs a click on the deck's own controls.
func (d *DashboardState) activatePriorityControl(control SurfaceControlPriority) DashboardAction {
	switch control.Kind {
	case priorityControlCard:
		// A card that resolved before the release is gone, and nothing
		// takes its place under the pointer.
		deck := d.priorityDeck()
		index := slices.IndexFunc(deck, func(entry NotificationEntry) bool {
			return entry.sessionID == control.SessionID && entry.decisionID() == control.DecisionID
		})
		if index >= 0 {
			d.selectPriorityCard(index)
			d.focus = FocusNotifications
		}
	case priorityControlStep:
		d.movePriorityCard(control.Index)
		d.focus = FocusNotifications
	case priorityControlFilter:
		d.SetPriorityFilter(PriorityFilter(control.Index))
	case priorityControlWaiting:
		d.ShowPriority()
	}
	return DashboardActionNone{}
}

// wheelPriority is one wheel notch over the Priority viewport: over the
// expanded card it scrolls the card, anywhere else it steps through the deck,
// which the next frame scrolls into view.
func (d *DashboardState) wheelPriority(direction, column, row int) {
	if area := d.notifications.priorityExpandedArea; area != nil && rectContains(*area, column, row) {
		d.scrollNotification(int16(3 * direction))
		return
	}
	d.movePriorityCard(direction)
}
