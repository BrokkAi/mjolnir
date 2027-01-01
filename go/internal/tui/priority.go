// The Priority view shows recent Activity and outstanding Notifications.
//
// The right-hand side of the dashboard is one full-height viewport that shows
// either Priority or the selected session's conversation. [MainView] is the
// single owner of which; nothing else records it. Priority is reached by its
// pinned row at the top of Sessions, by the `N waiting` chip drawn over a
// conversation, or by its command, and it is left by choosing a session.
//
// The daemon projects both immutable streams (PriorityActivity and
// PriorityNotifications); the TUI adapts them into cards and applies only local
// Skip ordering on Notifications.

package tui

import (
	"cmp"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// MainView is what the dashboard's single main viewport shows.
type MainView uint8

const (
	// MainViewSession shows the selected session's conversation and composer.
	MainViewSession MainView = iota
	// MainViewPriority shows the Priority deck.
	MainViewPriority
)

// PriorityTab is which stream the Priority viewport shows.
type PriorityTab uint8

const (
	// PriorityTabActivity lists the latest events, oldest first.
	PriorityTabActivity PriorityTab = iota
	// PriorityTabNotifications lists the open notifications, grouped by session.
	PriorityTabNotifications
)

func (t PriorityTab) label() string {
	if t == PriorityTabNotifications {
		return l10n.T("Notifications")
	}
	return l10n.T("Activity")
}

// priorityCardKey names a card by the daemon-assigned PriorityItem.ID, never
// by where it sits in the stream.
type priorityCardKey string

// priorityTabState is one tab's own place in its stream. Each tab keeps it
// while the other is shown, and while a conversation is.
type priorityTabState struct {
	// Follow new summaries while the compact Activity stream is at the bottom.
	bottomPinned bool
	// active is the card the keyboard is on; nil while the stream's last card is.
	active *priorityCardKey
	// collapsed keeps the last active position without selecting a card.
	collapsed bool
	// scroll is the first virtual row of the stream the viewport shows.
	scroll int
	// reveal asks the next frame to bring the active card into view, once.
	reveal bool
	// revealInput asks the same frame to keep the card's Quick Reply row in
	// view when the card is taller than the viewport.
	revealInput bool
	// previewed is the active card when the last frame drew it as a preview.
	// When that card's live form replaces the preview (its conversation
	// attached, or the pane grew), the frame reveals it once, so the form
	// is not left half out of view where it cannot be answered.
	previewed *priorityCardKey
	// anchor is the card at the top of the viewport and how far into it the
	// viewport starts, so that a card above that grows, shrinks or resolves
	// moves the window with it instead of leaving it over other content. Nil
	// when no position has been recorded.
	anchor *priorityScrollAnchor
	// scrollPending is a scroll that no frame has drawn yet: what the person
	// saw is not what the keyboard would act on.
	scrollPending bool
	// scrollToEnd asks the next frame to pin the viewport to the stream's end,
	// even if promoting the newly visible card expands an inline form.
	scrollToEnd bool
	// opened is whether the tab has drawn a frame. Its first frame reveals
	// the stream's last card, the newest.
	opened bool
	// layouts are the tab's cards as last laid out. layoutPriorityStream
	// compares each with the card's inputs before it reuses one. SetPriority
	// drops those of cards that left the tab, whether it is shown or not.
	layouts map[priorityCardKey]*cardLayout
}

// priorityScrollAnchor is a position in the stream that survives the stream
// changing height: a card, and a row offset from its first row.
type priorityScrollAnchor struct {
	key    priorityCardKey
	offset int
}

// priorityState is the Priority view's own state. It survives a trip to a
// session: leaving Priority changes only [DashboardState.mainView].
type priorityState struct {
	tab            PriorityTab
	tabs           [2]priorityTabState
	previewGesture *priorityPreviewGesture
	previewClick   *priorityPreviewClick
}

func (s *priorityState) current() *priorityTabState { return &s.tabs[s.tab] }

// priorityPreviewGesture owns a press until its release, even if the card reflows.
type priorityPreviewGesture struct {
	key          priorityPreviewKey
	cardSession  string
	inactive     bool
	transitioned bool
	ignored      bool
	moved        bool
	x, y         int
}

// priorityPreviewClick is the latest completed preview click. Its follow-up
// window belongs to the card's session, not the request the preview showed:
// whatever live form replaces that preview, a new question's included, is guarded.
type priorityPreviewClick struct {
	card         priorityCardKey
	sessionID    string
	completed    time.Time
	transitioned bool
}

func (c *priorityPreviewClick) matches(card priorityCardKey, sessionID string) bool {
	return c.card == card || (c.sessionID != "" && c.sessionID == sessionID)
}

// prioritySnapshot is one frame's shared Priority work: the adapted tab decks
// and counts, each built at most once however many readers the frame has. It
// lives only for the frame (see beginSurfaceFrame); outside one, readers
// compute fresh.
type prioritySnapshot struct {
	decks      [2][]NotificationEntry
	decksBuilt [2]bool
	counts     *priorityTotals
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
// control names its card by PriorityItem.ID, not its place in the deck: the
// deck can change between the press and the release.
type SurfaceControlPriority struct {
	Kind priorityControlKind
	// ItemID names the card for priorityControlCard, whose Index is
	// priorityCardHeader or priorityCardReply.
	ItemID string
	// DecisionID names the inline conversation card for priorityControlStep.
	DecisionID string
	// Index is the tab for priorityControlFilter or delta for priorityControlStep.
	Index int
}

type priorityControlKind uint8

// The two places on a card that focus it: its header, and its Quick reply.
const (
	priorityCardHeader = 0
	priorityCardReply  = 1
)

const (
	// priorityControlCard selects the named card.
	priorityControlCard priorityControlKind = iota
	// priorityControlFilter shows the tab PriorityTab(Index).
	priorityControlFilter
	// priorityControlStep moves the active card by Index (-1 or 1).
	priorityControlStep
	// priorityControlWaiting shows Priority from a conversation.
	priorityControlWaiting
	priorityControlSidebarTab
	priorityControlSidebarPreview
)

func (SurfaceControlPriority) isSurfaceControl() {}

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
	// Leaving the stream remembers the active card, even when it is only the
	// last card by default: a newer card must not take its place while the person
	// is away.
	if d.mainView == MainViewPriority {
		if deck := d.priorityDeck(); len(deck) > 0 {
			state := d.notifications.priority.current()
			key := deck[d.priorityActiveIndex(deck)].key()
			state.active = &key
			// Newer cards that arrive while the person is away must not move
			// what they come back to.
			if state.anchor == nil {
				state.anchor = &priorityScrollAnchor{key: key}
			}
		}
	}
	d.mainView = MainViewSession
	d.notifications.visiblePriorityEvents = nil
	d.notifications.stickyActivityReplyKey = ""
	d.normalizeFocus()
}

// normalizeFocus keeps the keyboard on something the main viewport draws:
// the Priority deck while it is shown, the conversation while it is not.
func (d *DashboardState) normalizeFocus() {
	switch d.mainView {
	case MainViewPriority:
		if d.focus == FocusPrompt || d.focus == FocusTranscript || d.focus.tabStop() == FocusSessionDecisions {
			d.focus = FocusNotifications
		}
	case MainViewSession:
		if d.focus.tabStop() == FocusNotifications {
			d.focus = FocusSessions
			d.notifications.stickyActivityReplyKey = ""
		}
	}
}

// focusRing is the Tab ring for the main viewport on screen.
func (d *DashboardState) focusRing() []Focus {
	ring := make([]Focus, 0, len(focusOrder))
	for _, focus := range focusOrder {
		switch {
		case focus == FocusSessionDecisions && (d.mainView == MainViewPriority || d.inlineDecisions.area.Empty()):
		case focus == FocusNotifications && d.mainView != MainViewPriority:
		case (focus == FocusTranscript || focus == FocusPrompt) && d.mainView == MainViewPriority:
		default:
			ring = append(ring, focus)
		}
	}
	return ring
}

// PriorityTab is the tab the viewport shows.
func (d *DashboardState) PriorityTab() PriorityTab {
	return d.notifications.priority.tab
}

// SetPriorityTab shows a tab. Each tab keeps its own active card and scroll.
func (d *DashboardState) SetPriorityTab(tab PriorityTab) {
	if d.notifications.priority.tab != tab {
		if d.focus == FocusPriorityButton {
			d.focus = FocusNotifications
		}
		d.notifications.scrollbar.Clear()
		d.notifications.visiblePriorityEvents = nil
		d.notifications.stickyActivityReplyKey = ""
	}
	d.notifications.priority.tab = tab
	d.notifications.decisions.qaArmed = ""
}

func (d *DashboardState) scrollPriorityTo(offset int, toEnd bool) {
	state := d.notifications.priority.current()
	state.scroll = max(offset, 0)
	state.anchor = nil
	state.scrollPending = true
	state.scrollToEnd = toEnd
	state.reveal = false
	state.revealInput = false
	// Scrolling releases a focused action so it won't pull the viewport
	// back to itself. Wheel events must preserve focus outside Priority.
	if d.focus == FocusPriorityButton {
		d.focus = FocusNotifications
	}
}

// PriorityWaiting counts unread events in the daemon's Activity projection.
func (d *DashboardState) PriorityWaiting() int {
	return d.priorityTotals().unseen
}

func (d *DashboardState) prioritySessionTitle(sessionID string) chat.SessionName {
	if session := d.state.Get().Sessions.GetShared(sessionID); session != nil {
		return d.sessionName(session)
	}
	return chat.SessionName{Title: sessionID}
}

// newestDecisionPreview is the Priority band's second row: the leading
// server-ordered notification's headline and timestamp, without rebuilding
// decks or blocking.
func (d *DashboardState) newestDecisionPreview() (title chat.SessionName, recencyMs int64, ok bool) {
	dec := d.activity.decisions
	if dec == nil || len(dec.Items) == 0 {
		return chat.SessionName{}, 0, false
	}
	item := &dec.Items[0]
	recencyMs = item.CreatedAtMs
	switch item.Kind {
	case core.PriorityKindDecision:
		if card := d.decisionCard(item.DecisionID); card != nil && card.Headline != "" {
			return chat.SessionName{Title: card.Headline}, recencyMs, true
		}
		if item.Headline != "" {
			return chat.SessionName{Title: item.Headline}, recencyMs, true
		}
		return chat.SessionName{Title: l10n.T("Decision")}, recencyMs, true
	case core.PriorityKindElicitation:
		if item.Form != nil {
			entry := d.priorityEntry(*item)
			dest := d.notificationFormDestination(&entry)
			if question := d.entryElicitationRequest(dest, item.Form.RequestID); question != nil {
				if question.Title != nil && *question.Title != "" {
					title.Title = *question.Title
				} else if question.Message != "" {
					title.Title = strings.SplitN(question.Message, "\n", 2)[0]
				}
			}
			if title.Title == "" && item.Form.Message != "" {
				title.Title = strings.SplitN(item.Form.Message, "\n", 2)[0]
			}
		}
		if title.Title == "" {
			title = d.prioritySessionTitle(item.SessionID)
		}
		return title, recencyMs, true
	case core.PriorityKindNative:
		if item.Form != nil && item.Form.Message != "" {
			title.Title = strings.SplitN(item.Form.Message, "\n", 2)[0]
		}
		if title.Title == "" {
			title = d.prioritySessionTitle(item.SessionID)
		}
		return title, recencyMs, true
	case core.PriorityKindFollowUp, core.PriorityKindUpdate:
		if slices.Contains(item.Reasons, core.PriorityReasonAnswer) {
			title = d.prioritySessionTitle(item.SessionID)
			title.Title = l10n.T("Answer") + " · " + title.Title
			return title, recencyMs, true
		}
		if slices.Contains(item.Reasons, core.PriorityReasonWorkComplete) {
			return chat.SessionName{Title: l10n.T("Agent has finished its work")}, recencyMs, true
		}
	case core.PriorityKindForm, core.PriorityKindResponse, core.PriorityKindFailure, core.PriorityKindLaunch:
		// Fall through to Headline or session title below.
	}
	if item.Headline != "" {
		return chat.SessionName{Title: item.Headline}, recencyMs, true
	}
	return d.prioritySessionTitle(item.SessionID), recencyMs, true
}

// prioritySidebarVisible is whether the Sessions pane shows its pinned
// Priority row at all: inside a subagent or reviewer virtual workspace the
// pane lists one parent's children, and Priority belongs to the top level.
func (d *DashboardState) prioritySidebarVisible() bool {
	_, inChildWorkspace := d.SubagentParentID()
	return !inChildWorkspace
}

// prioritySidebarRows is the rows the Priority row takes in the Sessions
// pane: a text row and shaded top padding, plus a preview while a notification
// waits. Minimized panes use one text row. It owns the requested height.
func (d *DashboardState) prioritySidebarRows(minimized bool) int {
	if !d.prioritySidebarVisible() {
		return 0
	}
	if minimized {
		return priorityRowHeight
	}
	if _, decisions := d.priorityCounts(); decisions > 0 {
		return priorityRowHeight + 2
	}
	return priorityRowHeight + 1
}

// prioritySidebarHeight is [DashboardState.prioritySidebarRows] for the pane
// as it is now.
func (d *DashboardState) prioritySidebarHeight() int {
	return d.prioritySidebarRows(d.SessionsMinimized())
}

// priorityDecisionCount is how many notifications are waiting on Notifications.
func (d *DashboardState) priorityDecisionCount() int {
	_, decisions := d.priorityCounts()
	return decisions
}

// priorityEntries is the stream of tab, shared across one frame when a
// snapshot is live (each caller gets its own slice).
func (d *DashboardState) priorityEntries(tab PriorityTab) []NotificationEntry {
	if snapshot := d.frameSnapshot; snapshot != nil {
		index := int(tab)
		if !snapshot.decksBuilt[index] {
			snapshot.decks[index] = d.buildPriorityEntries(tab)
			snapshot.decksBuilt[index] = true
		}
		return slices.Clone(snapshot.decks[index])
	}
	return d.buildPriorityEntries(tab)
}

// activityQueue holds the daemon's immutable Priority projections and local
// Activity read progress.
type activityQueue struct {
	decisions         *core.PriorityNotifications
	activity          *core.PriorityActivity
	drawn, optimistic uint64
}

func (d *DashboardState) priorityEntry(item core.PriorityItem) NotificationEntry {
	var title chat.SessionName
	var project string
	if session := d.state.Get().Sessions.GetShared(item.SessionID); session != nil {
		title = d.sessionName(session)
		project = d.sessionProjectName(session.ID)
	} else if item.Kind == core.PriorityKindLaunch {
		title.Title = l10n.T("Launch failed")
		if item.Launch != nil && item.Launch.WorkspaceID != "" {
			project = d.workspaceDisplayName(item.Launch.WorkspaceID)
		}
	} else {
		title.Title = item.SessionID
	}
	var decision *core.DecisionCard
	if item.Kind == core.PriorityKindDecision && item.DecisionID != "" {
		decision = d.decisionCard(item.DecisionID)
	}
	return NotificationEntry{
		item:     item,
		title:    title,
		project:  project,
		decision: decision,
	}
}

func (d *DashboardState) buildPriorityEntries(tab PriorityTab) []NotificationEntry {
	if tab == PriorityTabActivity {
		act := d.activity.activity
		if act == nil || len(act.Items) == 0 {
			return nil
		}
		entries := make([]NotificationEntry, len(act.Items))
		for i, item := range act.Items {
			entries[i] = d.priorityEntry(item)
		}
		return entries
	}
	dec := d.activity.decisions
	if dec == nil || len(dec.Items) == 0 {
		return nil
	}
	// Partition daemon-ordered items into ready (exact server order) and
	// locally deferred (FIFO skip order), then reverse once for bottom-up display.
	ready := make([]NotificationEntry, 0, len(dec.Items))
	type deferredEntry struct {
		rank  int
		entry NotificationEntry
	}
	var deferred []deferredEntry
	for _, item := range dec.Items {
		entry := d.priorityEntry(item)
		if rank := slices.Index(d.notifications.skipped, item.ID); rank >= 0 {
			deferred = append(deferred, deferredEntry{rank: rank, entry: entry})
		} else {
			ready = append(ready, entry)
		}
	}
	slices.SortStableFunc(deferred, func(a, b deferredEntry) int {
		return cmp.Compare(a.rank, b.rank)
	})
	ordered := make([]NotificationEntry, 0, len(dec.Items))
	ordered = append(ordered, ready...)
	for _, item := range deferred {
		ordered = append(ordered, item.entry)
	}
	slices.Reverse(ordered)
	return ordered
}

// keepLayouts drops the layouts of cards that are not among items.
func (s *priorityTabState) keepLayouts(items []core.PriorityItem) {
	present := make(map[priorityCardKey]struct{}, len(items))
	for i := range items {
		present[priorityCardKey(items[i].ID)] = struct{}{}
	}
	maps.DeleteFunc(s.layouts, func(key priorityCardKey, _ *cardLayout) bool {
		_, ok := present[key]
		return !ok
	})
}

func (e *NotificationEntry) key() priorityCardKey {
	return priorityCardKey(e.item.ID)
}

// priorityDeck is the stream of the tab on screen.
func (d *DashboardState) priorityDeck() []NotificationEntry {
	return d.priorityEntries(d.notifications.priority.tab)
}

// priorityActiveIndex is the deck position of the active card: the one the
// tab names, else the last card. A resolved card falls back to the last.
func (d *DashboardState) priorityActiveIndex(deck []NotificationEntry) int {
	active := d.notifications.priority.current().active
	if active == nil {
		return max(len(deck)-1, 0)
	}
	if index := priorityCardIndex(deck, *active); index >= 0 {
		return index
	}
	return max(len(deck)-1, 0)
}

// activeNotification returns the displayed card, or nil when the tab is collapsed.
func (d *DashboardState) activeNotification() *NotificationEntry {
	if d.notifications.priority.current().collapsed {
		return nil
	}
	deck := d.priorityDeck()
	if len(deck) == 0 {
		return nil
	}
	return &deck[d.priorityActiveIndex(deck)]
}

func priorityCardIndex(deck []NotificationEntry, key priorityCardKey) int {
	return slices.IndexFunc(deck, func(entry NotificationEntry) bool { return entry.key() == key })
}

// focusPriorityCard makes the card the keyboard's if it is still in the deck.
func (d *DashboardState) focusPriorityCard(key priorityCardKey) bool {
	return d.focusPriorityCardInDeck(d.priorityDeck(), key)
}

func (d *DashboardState) focusPriorityCardInDeck(deck []NotificationEntry, key priorityCardKey) bool {
	if priorityCardIndex(deck, key) < 0 {
		return false
	}
	state := d.notifications.priority.current()
	if state.active == nil || *state.active != key {
		d.notifications.decisions.qaArmed = ""
		if d.notifications.stickyActivityReplyKey != key {
			d.notifications.stickyActivityReplyKey = ""
		}
	}
	state.active = &key
	state.collapsed = false
	return true
}

// visiblePriorityStart returns the first navigation target when a collapsed
// Activity selection is not on screen.
func (d *DashboardState) visiblePriorityStart(deck []NotificationEntry, delta int) (int, bool) {
	state := d.notifications.priority.current()
	if !d.ViewingPriority() || d.PriorityTab() != PriorityTabActivity || !state.collapsed || state.scrollPending {
		return 0, false
	}
	visible := d.notifications.visiblePriorityEvents
	if state.active != nil && slices.ContainsFunc(visible, func(event priorityVisibleEvent) bool {
		return event.key == *state.active && priorityCardIndex(deck, event.key) >= 0
	}) {
		return 0, false
	}
	if delta < 0 {
		for i := len(visible) - 1; i >= 0; i-- {
			if index := priorityCardIndex(deck, visible[i].key); index >= 0 {
				return index, true
			}
		}
	} else {
		for _, event := range visible {
			if index := priorityCardIndex(deck, event.key); index >= 0 {
				return index, true
			}
		}
	}
	return 0, false
}

// movePriorityCard moves the active card by delta cards, stopping at the
// ends, and has the next frame scroll it into view.
func (d *DashboardState) movePriorityCard(delta int) {
	deck := d.priorityDeck()
	if len(deck) == 0 {
		return
	}
	target := min(max(d.priorityActiveIndex(deck)+delta, 0), len(deck)-1)
	if visible, ok := d.visiblePriorityStart(deck, delta); ok {
		target = visible
	}
	if d.focusPriorityCardInDeck(deck, deck[target].key()) {
		d.notifications.priority.current().reveal = true
	}
}

// clearPriorityActive returns the active card to the end of the stream, as a
// Skip does: the card just skipped has moved above the rest.
func (d *DashboardState) clearPriorityActive() {
	state := d.notifications.priority.current()
	state.active = nil
	state.collapsed = false
	state.reveal = true
}

func (d *DashboardState) priorityNavigationAvailable(delta int) Availability {
	deck := d.priorityDeck()
	index := d.priorityActiveIndex(deck) + delta
	// With nothing selected, either direction selects a card again; at an
	// end of the stream it selects the collapsed card itself.
	if len(deck) > 0 && d.notifications.priority.current().collapsed {
		return AvailabilityReady{}
	}
	if len(deck) == 0 || index < 0 || index >= len(deck) {
		return AvailabilityHidden{}
	}
	return AvailabilityReady{}
}

// togglePriorityTab flips between Activity and Notifications.
func (d *DashboardState) togglePriorityTab() DashboardAction {
	if d.notifications.priority.tab == PriorityTabActivity {
		d.SetPriorityTab(PriorityTabNotifications)
	} else {
		d.SetPriorityTab(PriorityTabActivity)
	}
	return DashboardActionNone{}
}

// activatePriorityControl runs a click on the deck's own controls.
func (d *DashboardState) activatePriorityControl(control SurfaceControlPriority) DashboardAction {
	switch control.Kind {
	case priorityControlCard:
		key := priorityCardKey(control.ItemID)
		state := d.notifications.priority.current()
		deck := d.priorityDeck()
		if d.PriorityTab() == PriorityTabActivity && control.Index == priorityCardHeader && !state.collapsed && len(deck) > 0 && deck[d.priorityActiveIndex(deck)].key() == key {
			state.active = &key
			state.collapsed = true
			state.reveal, state.revealInput = false, false
			// Deselecting ends whatever the card's keys had started, like
			// moving to another card does.
			d.notifications.decisions.qaArmed = ""
			d.notifications.stickyActivityReplyKey = ""
			d.syncNotificationSelection(nil)
			d.focus = FocusNotifications
			return DashboardActionNone{}
		}
		if d.focusPriorityCardInDeck(deck, key) {
			state := d.notifications.priority.current()
			state.reveal = true
			state.revealInput = control.Index == priorityCardReply
			d.focus = FocusNotifications
		}
	case priorityControlStep:
		if control.DecisionID != "" {
			if !d.inlineDecisions.area.Empty() && d.inlineDecisions.active == control.DecisionID {
				d.inlineDecisions.step = control.Index
			}
			return DashboardActionNone{}
		}
		d.movePriorityCard(control.Index)
		d.focus = FocusNotifications
	case priorityControlFilter:
		d.SetPriorityTab(PriorityTab(control.Index))
	case priorityControlWaiting:
		d.ShowPriority()
		d.SetPriorityTab(PriorityTabActivity)
	case priorityControlSidebarTab, priorityControlSidebarPreview:
		// A count or notification preview opens its tab. Like every surface control,
		// its click has already ended any session-row click pairing (handleSurfaceMouse).
		d.showPriorityFromBand()
		d.SetPriorityTab(PriorityTab(control.Index))
	}
	return DashboardActionNone{}
}

// wheelPriority is one wheel notch over the Priority viewport: the one stream
// scrolls, wherever the pointer is.
func (d *DashboardState) wheelPriority(direction int) {
	d.scrollNotification(int16(3 * direction))
}
