// The Priority view shows recent summaries and outstanding decisions.
//
// The right-hand side of the dashboard is one full-height viewport that shows
// either Priority or the selected session's conversation. [MainView] is the
// single owner of which; nothing else records it. Priority is reached by its
// pinned row at the top of Sessions, by the `N waiting` chip drawn over a
// conversation, or by its command, and it is left by choosing a session.
//
// Activity interleaves summaries by event time. Decisions keeps open
// Decision Cards, questions and answers together by session.

package tui

import (
	"cmp"
	"slices"
	"strings"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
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
	// PriorityTabDecisions lists the open Decision Cards, grouped by session.
	PriorityTabDecisions
)

func (t PriorityTab) label() string {
	if t == PriorityTabDecisions {
		return l10n.T("Decisions")
	}
	return l10n.T("Activity")
}

type priorityEventKind uint8

const (
	_ priorityEventKind = iota
	priorityEventCompletion
	priorityEventHistory
	priorityEventForm
	priorityEventRecordedFailure
	priorityEventFallbackFailure
)

type priorityEventKey struct {
	kind       priorityEventKind
	ordinal    uint64
	requestID  string
	holder     string
	raisedAtMs int64
}

// priorityCardKey names a card by what it is, never by where it sits.
// Activity distinguishes each event in a session's notification stack.
type priorityCardKey struct {
	sessionID  string
	decisionID string
	episodeID  string
	event      priorityEventKey
}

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
	previews       map[priorityPreviewKey]*priorityPreview
	previewGesture *priorityPreviewGesture
	previewClick   *priorityPreviewClick
}

func (s *priorityState) current() *priorityTabState { return &s.tabs[s.tab] }

// priorityPreviewGesture owns a press until its release, even if the card reflows.
type priorityPreviewGesture struct {
	key          priorityPreviewKey
	inactive     bool
	transitioned bool
	ignored      bool
	moved        bool
	x, y         int
}

// priorityPreviewClick is the latest completed preview click. Its follow-up
// window belongs to the card, not the request the preview showed: whatever
// live form replaces that preview, a new question's included, is guarded.
type priorityPreviewClick struct {
	card         priorityCardKey
	completed    time.Time
	transitioned bool
}

// prioritySnapshot is one frame's shared Priority work: the candidates,
// displayable entries, tab decks and counts, each built
// at most once however many readers the frame has. It lives only for the
// frame (see beginSurfaceFrame); outside one, readers compute fresh.
type prioritySnapshot struct {
	candidates       []priorityCandidate
	candidatesBuilt  bool
	displayable      []NotificationEntry
	displayableBuilt bool
	decks            [2][]NotificationEntry
	decksBuilt       [2]bool
	counts           *priorityTotals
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
	EpisodeID  string
	Event      priorityEventKey
	// Index is the filter for priorityControlFilter.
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

// PriorityWaiting counts events since this dashboard last showed Activity.
func (d *DashboardState) PriorityWaiting() int {
	return d.priorityTotals().unseen
}

// newestDecisionPreview is the Priority band's second row: the newest
// waiting decision's headline (a Decision Card's, or a question's title or
// first message line) and time. The band draws with every frame, so it finds
// it in one pass over the lightweight candidates instead of building and
// ordering the Decisions deck.
func (d *DashboardState) newestDecisionPreview() (title string, recencyMs int64, ok bool) {
	var newest *priorityCandidate
	var newestRec uint64
	newestKey := ""
	previewTier := func(c *priorityCandidate) int {
		if c.workComplete != nil {
			return 1
		}
		return 0
	}
	candidates := d.priorityCandidates()
	for index := range candidates {
		candidate := &candidates[index]
		if !d.candidateIsDecision(candidate) {
			continue
		}
		// Prefer open decisions/questions ahead of Work Complete follow-ups,
		// then order by the same time, kind, and sort ID the decks use.
		rec, key := uint64(0), candidate.id
		if candidate.decision != nil {
			rec, key = uint64(max(candidate.decision.CreatedAtMs, 0)), candidate.decision.DecisionID
		} else if candidate.workComplete != nil {
			rec = uint64(max(candidate.workComplete.IdleSinceMs, 0))
		} else {
			rec = d.elicitationRecency(candidate.id, nil, candidate.published)
		}
		if newest == nil || cmp.Or(cmp.Compare(previewTier(candidate), previewTier(newest)), cmp.Compare(newestRec, rec), cmp.Compare(d.candidateDecisionKind(candidate), d.candidateDecisionKind(newest)), strings.Compare(key, newestKey)) < 0 {
			newest, newestRec, newestKey = candidate, rec, key
		}
	}
	answers := d.pendingAnswers()
	var answer *NotificationEntry
	for i := range answers {
		e := &answers[i]
		if answer == nil || e.recency > answer.recency {
			answer = e
		}
	}
	if answer != nil && (newest == nil || newest.workComplete != nil || answer.recency > newestRec) {
		return l10n.T("Answer") + " · " + answer.title, int64(answer.recency), true
	}
	if newest == nil {
		return "", 0, false
	}
	if newest.decision != nil {
		return newest.decision.Headline, int64(newestRec), true
	}
	if newest.workComplete != nil {
		return l10n.T("Agent has finished its work"), int64(newestRec), true
	}
	entry := NotificationEntry{sessionID: newest.id, level: newest.level, published: newest.published}
	if nativeInput(newest.published) {
		title = strings.SplitN(newest.published.Form.Message, "\n", 2)[0]
		if title == "" {
			title = d.notificationSession(newest.id).ListedTitle()
		}
		return title, int64(newestRec), true
	}
	requestID, _ := d.elicitationRequestID(newest.id, newest.level, newest.published)
	if question := d.entryElicitationRequest(d.notificationFormDestination(&entry), requestID); question != nil {
		if question.Title != nil {
			title = *question.Title
		}
		if title == "" {
			title = strings.SplitN(question.Message, "\n", 2)[0]
		}
	}
	if title == "" && newest.published != nil && newest.published.Form != nil {
		title = strings.SplitN(newest.published.Form.Message, "\n", 2)[0]
	}
	return title, int64(newestRec), true
}

// prioritySidebarVisible is whether the Sessions pane shows its pinned
// Priority row at all: inside a subagent or reviewer virtual workspace the
// pane lists one parent's children, and Priority belongs to the top level.
func (d *DashboardState) prioritySidebarVisible() bool {
	_, inChildWorkspace := d.SubagentParentID()
	return !inChildWorkspace
}

// prioritySidebarRows is the rows the Priority row takes in the Sessions
// pane: a text row and shaded top padding, plus a preview while a decision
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

const priorityActivityLimit = 1000

// activityQueue owns the retained events and discarded identities still published.
type activityQueue struct {
	feed              *core.ActivityFeed
	drawn, optimistic uint64
	events            []NotificationEntry
	discarded         map[priorityCardKey]struct{}
	muted             map[string]struct{}
	inputs            activityInputs
	ready             bool
	batch             int
}

type activityInputs struct {
	state, details, attention, dismissals, decisions, verdicts uint64
	cards                                                      *core.SnapshotMap[string, wiretypes.NotificationCard]
	feed                                                       *core.ActivityFeed
}

func (d *DashboardState) activityInputs() activityInputs {
	return activityInputs{d.state.Revision(), d.sessionDetails.Revision(), d.servedAttention.Revision(), d.notificationDismissals.Revision(), d.decisionCards.Revision(), d.sessionVerdicts.Revision(), d.notificationCards, d.activity.feed}
}

// BeginPriorityPublication groups setters from one coherent daemon publication.
func (d *DashboardState) BeginPriorityPublication() { d.activity.batch++ }

// EndPriorityPublication installs a coherent publication before readers see it.
func (d *DashboardState) EndPriorityPublication() {
	d.activity.batch--
	if d.activity.batch == 0 {
		d.reconcileActivity()
	}
}

func activityHistoricalOrder(a, b NotificationEntry) int {
	order := priorityRecencyOrder(b.recency, a.recency, b.decision != nil, a.decision != nil, b.sortID(), a.sortID())
	if order == 0 && a.event.kind == priorityEventCompletion && b.event.kind == priorityEventCompletion {
		order = cmp.Compare(a.event.ordinal, b.event.ordinal)
	}
	return cmp.Or(order, cmp.Compare(a.event.kind, b.event.kind), strings.Compare(a.event.requestID, b.event.requestID), strings.Compare(a.event.holder, b.event.holder), cmp.Compare(a.event.raisedAtMs, b.event.raisedAtMs))
}

// activityDiscarded tracks published identities excluded by eviction or unmute,
// including identities temporarily hidden by local filters or the decision feed.
func (d *DashboardState) activityDiscarded(fresh map[priorityCardKey]NotificationEntry, inputs activityInputs) {
	q := &d.activity
	var unmuted map[string]struct{}
	if !q.ready || q.inputs.state != inputs.state {
		muted := make(map[string]struct{})
		for id, session := range d.state.Get().Sessions.All() {
			if session.NotificationsIgnored {
				muted[id] = struct{}{}
			}
		}
		for id := range q.muted {
			if session := d.state.Get().Sessions.GetShared(id); session != nil && !session.NotificationsIgnored {
				if unmuted == nil {
					unmuted = make(map[string]struct{})
				}
				unmuted[id] = struct{}{}
			}
		}
		q.muted = muted
	}
	for key, event := range fresh {
		if _, muted := q.muted[key.sessionID]; muted && (event.decision == nil || !event.decision.IsReviewCheckin()) {
			delete(fresh, key)
		}
	}
	if len(q.discarded) == 0 && len(unmuted) == 0 {
		return
	}
	var next map[priorityCardKey]struct{}
	remember := func(key priorityCardKey, checkin bool) {
		if _, muted := q.muted[key.sessionID]; muted && !checkin {
			return
		}
		_, wasDiscarded := q.discarded[key]
		_, wasMuted := unmuted[key.sessionID]
		if wasDiscarded || (wasMuted && !checkin) {
			if next == nil {
				next = make(map[priorityCardKey]struct{})
			}
			next[key] = struct{}{}
		}
	}
	for key, event := range fresh {
		remember(key, event.decision != nil && event.decision.IsReviewCheckin())
	}
	if d.notificationCards != nil {
		for id := range d.notificationCards.Keys() {
			card := d.notificationCards.GetShared(id)
			if card != nil {
				priorityActivityEvents(&priorityCandidate{id: id, published: card}, func(key priorityCardKey, _ int) { remember(key, false) })
			}
		}
	} else {
		for id := range d.servedAttention.Get().Keys() {
			level := servedPresentationAttention(d, id)
			if level == AttentionLevelWaiting || level == AttentionLevelImportant {
				remember(priorityCardKey{sessionID: id}, false)
			}
		}
	}
	for id := range d.state.Get().Sessions.Keys() {
		if notice := d.verdict(id).WorkComplete; notice != nil {
			remember(priorityCardKey{sessionID: id, episodeID: notice.EpisodeID}, false)
		}
	}
	for _, card := range *d.decisionCards.Get() {
		remember(priorityCardKey{sessionID: card.SessionID, decisionID: card.DecisionID}, card.IsReviewCheckin())
	}
	for id, episode := range d.notifications.failureEpisodes {
		remember(priorityCardKey{sessionID: id, event: episode.event}, false)
	}
	q.discarded = next
	for key := range next {
		delete(fresh, key)
	}
}

func (d *DashboardState) reconcileActivity() {
	q := &d.activity
	inputs := d.activityInputs()
	if q.batch > 0 || (q.ready && q.inputs == inputs) {
		return
	}
	fresh := d.projectActivityEvents(d.displayableNotificationEntries())
	if q.feed != nil {
		q.events = d.daemonActivityDeck(fresh)
		q.inputs, q.ready = inputs, true
		return
	}
	d.activityDiscarded(fresh, inputs)
	previousEvents := q.events
	retained := previousEvents[:0]
	for _, previous := range q.events {
		key := previous.key()
		if current, ok := fresh[key]; ok {
			if current.isFailure() {
				current.unstamped = previous.unstamped
			}
			retained = append(retained, current)
			delete(fresh, key)
		}
	}
	clear(previousEvents[len(retained):])
	arrivals := make([]NotificationEntry, 0, len(fresh))
	for _, event := range fresh {
		arrivals = append(arrivals, event)
	}
	slices.SortFunc(arrivals, func(a, b NotificationEntry) int {
		if q.ready {
			if order := cmp.Compare(combinedFlag(a.isFailure()), combinedFlag(b.isFailure())); order != 0 {
				return order
			}
		}
		return activityHistoricalOrder(a, b)
	})
	for _, event := range arrivals {
		if q.ready && event.isFailure() {
			event.unstamped = true
		}
		retained = append(retained, event)
	}
	if len(retained) > priorityActivityLimit {
		cut := len(retained) - priorityActivityLimit
		if q.discarded == nil {
			q.discarded = make(map[priorityCardKey]struct{}, cut)
		}
		for i := range retained[:cut] {
			q.discarded[retained[i].key()] = struct{}{}
		}
		retained = slices.Clone(retained[cut:])
	}
	q.events, q.inputs, q.ready = retained, inputs, true
}

// priorityActivityEvents projects a candidate into its independently ordered events.
// Index is -1 for an unprojected card, or the index in Entries (the form follows it).
func priorityActivityEvents(candidate *priorityCandidate, yield func(priorityCardKey, int)) {
	key := priorityCardKey{sessionID: candidate.id, event: candidate.event}
	if candidate.decision != nil {
		key.decisionID = candidate.decision.DecisionID
	}
	card := candidate.published
	if card == nil || (len(card.Entries) == 0 && card.Form == nil) {
		yield(key, -1)
		return
	}
	for index, item := range card.Entries {
		key.event = priorityEventKey{kind: priorityEventCompletion, ordinal: item.CompletedOrdinal}
		yield(key, index)
	}
	if card.Form != nil {
		key.event = priorityEventKey{
			kind: priorityEventForm, requestID: card.Form.RequestID,
			holder: card.ItemDestination(candidate.id, len(card.Entries)), raisedAtMs: card.Form.RaisedAtMs,
		}
		yield(key, len(card.Entries))
	}
}

// projectActivityEvents expands each live card into events keyed by identity.
func (d *DashboardState) projectActivityEvents(entries []NotificationEntry) map[priorityCardKey]NotificationEntry {
	events := make(map[priorityCardKey]NotificationEntry, len(entries))
	for _, entry := range entries {
		candidate := priorityCandidate{id: entry.sessionID, level: entry.level, published: entry.published, decision: entry.decision, event: entry.event}
		priorityActivityEvents(&candidate, func(key priorityCardKey, index int) {
			event := entry
			event.event = key.event
			if index >= 0 {
				event.itemIndex = index
			}
			if key.event.kind == priorityEventCompletion {
				item := entry.published.Entries[index]
				event.unstamped = item.CompletedAtMs <= 0
				if item.CompletedAtMs > 0 {
					event.recency = uint64(item.CompletedAtMs)
				}
				event.level = AttentionLevelImportant
				if item.Kind == core.NotificationKindNeedsInput {
					event.level = AttentionLevelWaiting
				}
				if entry.published.Form != nil || index != len(entry.published.Entries)-1 {
					event.target = nil
				}
			} else if key.event.kind == priorityEventForm {
				event.unstamped = entry.published.Form.RaisedAtMs <= 0
				event.recency = d.elicitationRecency(entry.sessionID, nil, entry.published)
			}
			events[event.key()] = event
		})
	}
	return events
}

func (d *DashboardState) buildPriorityEntries(tab PriorityTab) []NotificationEntry {
	if tab == PriorityTabActivity {
		d.reconcileActivity()
		return slices.Clone(d.activity.events)
	}
	entries := d.displayableNotificationEntries()
	if tab == PriorityTabDecisions {
		entries = slices.DeleteFunc(entries, func(entry NotificationEntry) bool {
			return !d.entryIsDecision(&entry)
		})
		entries = append(entries, d.pendingAnswers()...)
		for index := range entries {
			if d.entryIsElicitation(&entries[index]) || nativeInput(entries[index].published) {
				entries[index].recency = d.elicitationRecency(entries[index].sessionID, nil, entries[index].published)
			}
		}
	}
	byRecency := func(a, b NotificationEntry) int {
		return cmp.Or(cmp.Compare(b.recency, a.recency), cmp.Compare(d.entryDecisionKind(&a), d.entryDecisionKind(&b)), strings.Compare(a.sortID(), b.sortID()))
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
	// Within a group a skipped card follows the unskipped ones, and actionable
	// decisions/questions precede Work Complete follow-ups.
	entryTier := func(entry *NotificationEntry) int {
		if entry.workComplete != nil {
			return 1
		}
		return 0
	}
	slices.SortStableFunc(entries, func(a, b NotificationEntry) int {
		return cmp.Or(cmp.Compare(rank(&a), rank(&b)), cmp.Compare(entryTier(&a), entryTier(&b)), byRecency(a, b))
	})
	// entries are now in the order inside a group. A group is as recent as
	// its newest unskipped card, or else its newest card.
	type group struct {
		sessionID string
		unskipped bool
		// workOnly is true when every unskipped card in this group (or every
		// card when all are skipped) is a Work Complete follow-up.
		workOnly bool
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
			g = &group{sessionID: entry.sessionID, skipRank: rank(&entry), workOnly: true}
			byID[entry.sessionID] = g
			groups = append(groups, g)
		}
		g.cards = append(g.cards, entry)
		if skipped := rank(&entry) >= 0; !skipped && !g.unskipped {
			g.unskipped, g.recency, g.workOnly = true, 0, true
		} else if skipped && g.unskipped {
			continue
		}
		if entry.workComplete == nil {
			g.workOnly = false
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
		if order == 0 && a.unskipped {
			// Among unskipped groups, open decisions and waiting questions come
			// ahead of Work Complete follow-ups, matching newestDecisionPreview.
			order = cmp.Compare(combinedFlag(a.workOnly), combinedFlag(b.workOnly))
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

func priorityRecencyOrder(aRecency, bRecency uint64, aDecisionCard, bDecisionCard bool, aID, bID string) int {
	return cmp.Or(cmp.Compare(bRecency, aRecency), cmp.Compare(combinedFlag(!aDecisionCard), combinedFlag(!bDecisionCard)), strings.Compare(aID, bID))
}

// sortID is the id a tie in time is broken by.
func (e *NotificationEntry) sortID() string {
	if e.decision != nil {
		return e.decision.DecisionID
	}
	return e.sessionID
}

func (e *NotificationEntry) key() priorityCardKey {
	key := priorityCardKey{sessionID: e.sessionID, decisionID: e.decisionID(), event: e.event}
	if e.workComplete != nil {
		key.episodeID = e.workComplete.EpisodeID
	}
	return key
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
func (d *DashboardState) activatePriorityControl(control SurfaceControlPriority) DashboardAction {
	switch control.Kind {
	case priorityControlCard:
		key := priorityCardKey{sessionID: control.SessionID, decisionID: control.DecisionID, episodeID: control.EpisodeID, event: control.Event}
		state := d.notifications.priority.current()
		deck := d.priorityDeck()
		if d.PriorityTab() == PriorityTabActivity && control.Index == priorityCardHeader && !state.collapsed && len(deck) > 0 && deck[d.priorityActiveIndex(deck)].key() == key {
			state.active = &key
			state.collapsed = true
			state.reveal, state.revealInput = false, false
			// Deselecting ends whatever the card's keys had started, like
			// moving to another card does.
			d.notifications.decisions.qaArmed = ""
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
		// A count or decision preview opens its tab. Like every surface control,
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

func (d *DashboardState) entryDecisionKind(e *NotificationEntry) int {
	if e.decision != nil {
		return 0
	}
	if d.entryIsElicitation(e) {
		return 1
	}
	if nativeInput(e.published) {
		return 2
	}
	return 3
}

func (d *DashboardState) candidateDecisionKind(c *priorityCandidate) int {
	if c.decision != nil {
		return 0
	}
	if d.candidateIsElicitation(c) {
		return 1
	}
	if c.workComplete != nil {
		return 3
	}
	return 2
}
