// The Priority view: the one place everything that wants a person is
// listed, as one scrolling stream of fully drawn cards.
//
// The right-hand side of the dashboard is one full-height viewport that shows
// either Priority or the selected session's conversation. [MainView] is the
// single owner of which; nothing else records it. Priority is reached by its
// pinned row at the top of Sessions, by the `N waiting` chip drawn over a
// conversation, or by its command, and it is left by choosing a session.
//
// The Activity tab merges Decision Cards and ordinary notification cards by
// time. A Decision Card does not replace a session's other cards: a prose
// question about something else, or a form, stays beside it. The Decisions tab
// lists the Decision Cards alone, a session's together.

package tui

import (
	"cmp"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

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
	// PriorityTabActivity lists every waiting card, oldest first.
	PriorityTabActivity PriorityTab = iota
	// PriorityTabDecisions lists the open Decision Cards, grouped by session.
	PriorityTabDecisions
)

func (t PriorityTab) label() string {
	if t == PriorityTabDecisions {
		return l10n.T("Decisions")
	}
	return l10n.T("Activity")
}

// priorityCardKey names a card by what it is, never by where it sits: the
// deck changes between frames, and a position would then name another card.
type priorityCardKey struct {
	sessionID  string
	decisionID string
}

// priorityTabState is one tab's own place in its stream. Each tab keeps it
// while the other is shown, and while a conversation is.
type priorityTabState struct {
	// active is the card the keyboard is on; nil while the stream's last card is.
	active *priorityCardKey
	// scroll is the first virtual row of the stream the viewport shows.
	scroll int
	// reveal asks the next frame to bring the active card into view, once.
	reveal bool
	// revealInput asks the same frame to keep the card's Quick Reply row in
	// view when the card is taller than the viewport.
	revealInput bool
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
	tab          PriorityTab
	tabs         [2]priorityTabState
	previews     map[priorityPreviewKey]*priorityPreview
	pendingPicks []*priorityPreviewPick
	previewPress *priorityPreviewPress
}

func (s *priorityState) current() *priorityTabState { return &s.tabs[s.tab] }

type priorityPreviewPress struct {
	key  priorityPreviewKey
	x, y int
	at   time.Time
}

type priorityPreviewPick struct {
	key     priorityPreviewKey
	request core.ElicitationRequest
	option  *chat.ElicitationPreviewOption
	x, y    int
	at      time.Time
}

func (p *priorityPreviewPick) apply(active *chat.ActiveChat) {
	if p.option == nil {
		active.GuardElicitationPreviewClick(p.key.requestID, p.request, p.x, p.y, p.at)
		return
	}
	active.PickElicitationPreviewOption(p.key.requestID, p.request, *p.option, p.x, p.y, p.at)
}

// drainPreviewPicks applies the queued clicks in order once the live form
// holds their request; until then they wait. A click that no longer fits the
// live form (its request or option changed) is stale and is dropped rather
// than blocking the clicks after it.
func (s *priorityState) drainPreviewPicks(active *chat.ActiveChat) {
	if len(s.pendingPicks) == 0 || !active.SelectElicitationRequest(s.pendingPicks[0].key.requestID) {
		return
	}
	for _, pick := range s.pendingPicks {
		pick.apply(active)
	}
	s.pendingPicks = nil
}

func (d *DashboardState) handoffPreview(control SurfaceControlPriority, option *chat.ElicitationPreviewOption, mouse tea.Mouse) {
	state := &d.notifications.priority
	key := priorityCardKey{sessionID: control.SessionID, decisionID: control.DecisionID}
	for k, preview := range state.previews {
		if k.card != key || k.requestID != control.RequestID {
			continue
		}
		at := time.Now()
		if press := state.previewPress; press != nil && press.key == k && press.x == mouse.X && press.y == mouse.Y {
			at = press.at
		}
		state.previewPress = nil
		pick := &priorityPreviewPick{key: k, request: preview.request, option: option, x: mouse.X, y: mouse.Y, at: at}
		if len(state.pendingPicks) > 0 && state.pendingPicks[0].key != k {
			state.pendingPicks = nil
		}
		state.pendingPicks = append(state.pendingPicks, pick)
		if preview.active != nil && preview.active.HasLiveComposer() && d.ChatInputAvailable(k.sessionID) {
			state.drainPreviewPicks(preview.active)
		}
		return
	}
}

// prioritySnapshot is one frame's shared Priority work: the candidates,
// displayable entries, tab decks, counts and sidebar summary, each built
// at most once however many readers the frame has. It lives only for the
// frame (see beginSurfaceFrame); outside one, readers compute fresh.
type prioritySnapshot struct {
	candidates       []priorityCandidate
	candidatesBuilt  bool
	displayable      []NotificationEntry
	displayableBuilt bool
	decks            [2][]NotificationEntry
	decksBuilt       [2]bool
	countsAll        int
	countsDecisions  int
	countsBuilt      bool
	summaries        [2]prioritySidebarSummary
	summariesBuilt   [2]bool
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
	// SessionID and DecisionID name the card for priorityControlCard, whose
	// Index is priorityCardHeader or priorityCardReply.
	SessionID  string
	DecisionID string
	RequestID  string
	Field      int
	// Index is the filter for priorityControlFilter.
	Index int
}

type priorityControlKind uint8

// The two places on a card that focus it: its header, and its Quick reply.
const (
	priorityCardHeader         = 0
	priorityCardReply          = 1
	priorityCardPreviewActions = 2
)

const (
	// priorityControlCard selects the named card.
	priorityControlCard priorityControlKind = iota
	priorityControlPreviewOption
	// priorityControlFilter shows the tab PriorityTab(Index).
	priorityControlFilter
	// priorityControlStep moves the active card by Index (-1 or 1).
	priorityControlStep
	// priorityControlWaiting shows Priority from a conversation.
	priorityControlWaiting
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

// PriorityTab is the tab the viewport shows.
func (d *DashboardState) PriorityTab() PriorityTab {
	return d.notifications.priority.tab
}

// SetPriorityTab shows a tab. Each tab keeps its own active card and scroll.
func (d *DashboardState) SetPriorityTab(tab PriorityTab) {
	if d.notifications.priority.tab != tab {
		d.notifications.scrollbar.Clear()
	}
	d.notifications.priority.tab = tab
	d.notifications.decisions.qaArmed = false
}

func (d *DashboardState) scrollPriorityTo(offset int, toEnd bool) {
	state := d.notifications.priority.current()
	state.scroll = max(offset, 0)
	state.anchor = nil
	state.scrollPending = true
	state.scrollToEnd = toEnd
	state.reveal = false
	state.revealInput = false
	d.focus = FocusNotifications
}

// PriorityWaiting is how many cards want the person, whatever the tab: the
// count the Sessions row and the `N waiting` chip show.
func (d *DashboardState) PriorityWaiting() int {
	all, _ := d.priorityCounts()
	return all
}

// prioritySidebarSummary is what the Sessions pane's Priority row says about
// what waits, made in one pass over the cards without ordering them.
type prioritySidebarSummary struct {
	// sessions is how many sessions wait: those with an open Decision Card,
	// or, when there are none, those with anything waiting.
	sessions int
	// open is the open Decision Cards of the newest one's session; zero when
	// no Decision Card is open.
	open int
	// title and recencyMs are the newest card's session title and time.
	title     string
	recencyMs int64
}

// prioritySidebarSummary summarizes what waits, sharing one computation
// per frame per detail level when a frame snapshot is live.
func (d *DashboardState) prioritySidebarSummary(includeDetail bool) prioritySidebarSummary {
	if snapshot := d.frameSnapshot; snapshot != nil {
		index := 0
		if includeDetail {
			index = 1
		}
		if !snapshot.summariesBuilt[index] {
			snapshot.summaries[index] = d.buildPrioritySidebarSummary(includeDetail)
			snapshot.summariesBuilt[index] = true
		}
		return snapshot.summaries[index]
	}
	return d.buildPrioritySidebarSummary(includeDetail)
}

// buildPrioritySidebarSummary summarizes what waits from lightweight
// candidates without building full deck entries, scanning notification
// stacks, or resolving project names. Decision Cards and vanilla
// elicitations come first: they are what the person must answer. When
// includeDetail is false (1-row or minimized sidebar), only the session
// count is computed.
func (d *DashboardState) buildPrioritySidebarSummary(includeDetail bool) prioritySidebarSummary {
	var (
		withDecisions     map[string]int
		waiting           map[string]struct{}
		newestDecision    *priorityCandidate
		newestDecisionRec uint64
		newestDecisionKey string
		newestOther       *priorityCandidate
		newestOtherRec    uint64
	)
	candidates := d.priorityCandidates()
	for index := range candidates {
		candidate := &candidates[index]
		if d.candidateIsDecision(candidate) {
			if withDecisions == nil {
				withDecisions = map[string]int{}
			}
			withDecisions[candidate.id]++
			if includeDetail {
				rec, key := uint64(0), candidate.id
				if candidate.decision != nil {
					rec = uint64(max(candidate.decision.CreatedAtMs, 0))
					key = candidate.decision.DecisionID
				} else {
					rec = d.elicitationRecency(candidate.id, nil, candidate.published)
				}
				if newestDecision == nil || cmp.Or(
					cmp.Compare(rec, newestDecisionRec),
					cmp.Compare(combinedFlag(newestDecision.decision == nil), combinedFlag(candidate.decision == nil)),
					strings.Compare(newestDecisionKey, key),
				) > 0 {
					newestDecision, newestDecisionRec, newestDecisionKey = candidate, rec, key
				}
			}
			continue
		}
		// Once a decision or elicitation exists, other cards affect
		// neither the session count nor the preview; the scan continues
		// because elicitations sit among the other candidates.
		if withDecisions != nil {
			continue
		}
		if waiting == nil {
			waiting = map[string]struct{}{}
		}
		waiting[candidate.id] = struct{}{}
		if includeDetail {
			rec := d.notificationRecency(candidate.id, nil, candidate.published)
			if newestOther == nil || rec > newestOtherRec ||
				(rec == newestOtherRec && candidate.id < newestOther.id) {
				newestOther = candidate
				newestOtherRec = rec
			}
		}
	}
	if len(withDecisions) > 0 {
		summary := prioritySidebarSummary{sessions: len(withDecisions)}
		if includeDetail && newestDecision != nil {
			summary.open = withDecisions[newestDecision.id]
			summary.recencyMs = int64(newestDecisionRec)
			if session := d.state.Get().Sessions.GetShared(newestDecision.id); session != nil {
				summary.title = session.ListedTitle()
			}
		}
		return summary
	}
	summary := prioritySidebarSummary{sessions: len(waiting)}
	if includeDetail && newestOther != nil {
		summary.recencyMs = int64(newestOtherRec)
		if session := d.state.Get().Sessions.GetShared(newestOther.id); session != nil {
			summary.title = session.ListedTitle()
		}
	}
	return summary
}

// prioritySidebarVisible is whether the Sessions pane shows its pinned
// Priority row at all: inside a subagent or reviewer virtual workspace the
// pane lists one parent's children, and Priority belongs to the top level.
func (d *DashboardState) prioritySidebarVisible() bool {
	_, inChildWorkspace := d.SubagentParentID()
	return !inChildWorkspace
}

// prioritySidebarRows is the rows the Priority row takes in the Sessions
// pane: two while something waits, for what is newest, and one when nothing
// does or the pane is minimized. It is the one owner of that height.
func (d *DashboardState) prioritySidebarRows(minimized bool) int {
	if !d.prioritySidebarVisible() {
		return 0
	}
	if minimized {
		return priorityRowHeight
	}
	if waiting, _ := d.priorityCounts(); waiting > 0 {
		return priorityRowHeight + 1
	}
	return priorityRowHeight
}

// prioritySidebarHeight is [DashboardState.prioritySidebarRows] for the pane
// as it is now.
func (d *DashboardState) prioritySidebarHeight() int {
	return d.prioritySidebarRows(d.SessionsMinimized())
}

// priorityDecisionCount is how many of the waiting cards are Decision Cards.
func (d *DashboardState) priorityDecisionCount() int {
	_, decisions := d.priorityCounts()
	return decisions
}

// priorityEntries is the stream of tab, shared across one frame when a
// snapshot is live (each caller gets its own slice to reorder).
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

// buildPriorityEntries returns the stream in display order. Activity puts older
// cards first; Decisions reverses the priority deck so the next card is last,
// with deferred groups and cards above the unskipped cards.
func (d *DashboardState) buildPriorityEntries(tab PriorityTab) []NotificationEntry {
	entries := d.displayableNotificationEntries()
	if tab == PriorityTabDecisions {
		entries = slices.DeleteFunc(entries, func(entry NotificationEntry) bool {
			return !d.entryIsDecision(&entry)
		})
		for index := range entries {
			if entries[index].decision == nil {
				entries[index].recency = d.elicitationRecency(entries[index].sessionID, nil, entries[index].published)
			}
		}
	}
	byRecency := func(a, b NotificationEntry) int {
		return cmp.Or(
			cmp.Compare(b.recency, a.recency),
			cmp.Compare(combinedFlag(a.decision == nil), combinedFlag(b.decision == nil)),
			strings.Compare(a.sortID(), b.sortID()),
		)
	}
	if tab != PriorityTabDecisions {
		slices.SortStableFunc(entries, byRecency)
		slices.Reverse(entries)
		return entries
	}
	// Each Decisions entry's skip rank is computed once, before sorting: the
	// comparators below read the map instead of rescanning the skips. Activity
	// never defers cards, so it skips this work entirely.
	ranks := make(map[priorityCardKey]int, len(entries))
	for index := range entries {
		entry := &entries[index]
		ranks[entry.key()] = slices.IndexFunc(d.notifications.skipped, func(skipped SkippedCard) bool {
			return d.entryMatchesSkip(entry, skipped)
		})
	}
	rank := func(entry *NotificationEntry) int {
		if rank, ok := ranks[entry.key()]; ok {
			return rank
		}
		return -1
	}
	// Within a group a skipped card follows the unskipped ones.
	slices.SortStableFunc(entries, func(a, b NotificationEntry) int {
		return cmp.Or(cmp.Compare(rank(&a), rank(&b)), byRecency(a, b))
	})
	// entries are now in the order inside a group. A group is as recent as
	// its newest unskipped card, or else its newest card.
	type group struct {
		sessionID string
		unskipped bool
		// skipRank is, for a group with every card skipped, how long ago its
		// earliest skipped card was deferred: the order of deferral.
		skipRank int
		recency  uint64
		cards    []NotificationEntry
	}
	var groups []*group
	byID := map[string]*group{}
	for _, entry := range entries {
		g := byID[entry.sessionID]
		if g == nil {
			g = &group{sessionID: entry.sessionID, skipRank: rank(&entry)}
			byID[entry.sessionID] = g
			groups = append(groups, g)
		}
		g.cards = append(g.cards, entry)
		if skipped := rank(&entry) >= 0; !skipped && !g.unskipped {
			g.unskipped, g.recency = true, 0
		} else if skipped && g.unskipped {
			continue
		}
		g.recency = max(g.recency, entry.recency)
	}
	slices.SortStableFunc(groups, func(a, b *group) int {
		order := cmp.Compare(combinedFlag(!a.unskipped), combinedFlag(!b.unskipped))
		if order == 0 && !a.unskipped {
			// Every group was deferred: the one deferred longest ago is next,
			// so skipping always moves on.
			order = cmp.Compare(a.skipRank, b.skipRank)
		}
		return cmp.Or(order, cmp.Compare(b.recency, a.recency), strings.Compare(a.sessionID, b.sessionID))
	})
	ordered := make([]NotificationEntry, 0, len(entries))
	for _, g := range groups {
		ordered = append(ordered, g.cards...)
	}
	slices.Reverse(ordered)
	return ordered
}

// sortID is the id a tie in time is broken by.
func (e *NotificationEntry) sortID() string {
	if e.decision != nil {
		return e.decision.DecisionID
	}
	return e.sessionID
}

func (e *NotificationEntry) key() priorityCardKey {
	return priorityCardKey{sessionID: e.sessionID, decisionID: e.decisionID()}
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
	if index := slices.IndexFunc(deck, func(entry NotificationEntry) bool { return entry.key() == *active }); index >= 0 {
		return index
	}
	return max(len(deck)-1, 0)
}

// notificationEntries is the deck with the active card first. Every reader
// that acts on "the displayed card" reads entries[0], so the selection has
// one owner.
func (d *DashboardState) notificationEntries() []NotificationEntry {
	deck := d.priorityDeck()
	if active := d.priorityActiveIndex(deck); active > 0 {
		head := deck[active]
		copy(deck[1:active+1], deck[:active])
		deck[0] = head
	}
	return deck
}

// focusPriorityCard makes the card the keyboard's. False when the card is no
// longer in the deck. It does not scroll: a click lands on what is in view.
func (d *DashboardState) focusPriorityCard(key priorityCardKey) bool {
	deck := d.priorityDeck()
	if !slices.ContainsFunc(deck, func(entry NotificationEntry) bool { return entry.key() == key }) {
		return false
	}
	state := d.notifications.priority.current()
	if state.active == nil || *state.active != key {
		d.notifications.decisions.qaArmed = false
	}
	state.active = &key
	return true
}

// movePriorityCard moves the active card by delta cards, stopping at the
// ends, and has the next frame scroll it into view.
func (d *DashboardState) movePriorityCard(delta int) {
	deck := d.priorityDeck()
	if len(deck) == 0 {
		return
	}
	target := min(max(d.priorityActiveIndex(deck)+delta, 0), len(deck)-1)
	if d.focusPriorityCard(deck[target].key()) {
		d.notifications.priority.current().reveal = true
	}
}

// clearPriorityActive returns the active card to the end of the stream, as a
// Skip does: the card just skipped has moved above the rest.
func (d *DashboardState) clearPriorityActive() {
	state := d.notifications.priority.current()
	state.active = nil
	state.reveal = true
}

func (d *DashboardState) priorityNavigationAvailable(delta int) Availability {
	deck := d.priorityDeck()
	index := d.priorityActiveIndex(deck) + delta
	if len(deck) == 0 || index < 0 || index >= len(deck) {
		return AvailabilityHidden{}
	}
	return AvailabilityReady{}
}

// togglePriorityTab flips between Activity and Decisions.
func (d *DashboardState) togglePriorityTab() DashboardAction {
	if d.notifications.priority.tab == PriorityTabActivity {
		d.SetPriorityTab(PriorityTabDecisions)
	} else {
		d.SetPriorityTab(PriorityTabActivity)
	}
	return DashboardActionNone{}
}

// activatePriorityControl runs a click on the deck's own controls.
func (d *DashboardState) activatePriorityControl(control SurfaceControlPriority, mouse tea.Mouse) DashboardAction {
	switch control.Kind {
	case priorityControlCard, priorityControlPreviewOption:
		key := priorityCardKey{sessionID: control.SessionID, decisionID: control.DecisionID}
		if d.focusPriorityCard(key) {
			state := d.notifications.priority.current()
			state.reveal = true
			state.revealInput = control.Kind == priorityControlCard && control.Index == priorityCardReply
			d.focus = FocusNotifications
			if control.RequestID != "" {
				var option *chat.ElicitationPreviewOption
				if control.Kind == priorityControlPreviewOption {
					option = &chat.ElicitationPreviewOption{Field: control.Field, Option: control.Index}
				}
				d.handoffPreview(control, option, mouse)
			}
		}
	case priorityControlStep:
		d.movePriorityCard(control.Index)
		d.focus = FocusNotifications
	case priorityControlFilter:
		d.SetPriorityTab(PriorityTab(control.Index))
	case priorityControlWaiting:
		d.ShowPriority()
	}
	return DashboardActionNone{}
}

// wheelPriority is one wheel notch over the Priority viewport: the one stream
// scrolls, wherever the pointer is.
func (d *DashboardState) wheelPriority(direction int) {
	d.scrollNotification(int16(3 * direction))
}
