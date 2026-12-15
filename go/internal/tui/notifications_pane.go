// Port of mj-tui/src/notifications_pane.rs.

// The daemon publishes notification cards. This pane owns item selection,
// deferrals, per-session reply editors and their submission feedback.

package tui

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// NotificationsPane is the Priority view's card state: the active tab and
// each tab's active card and scroll, deferrals, per-card reply editors and
// their submission feedback. Make one with newNotificationsPane (Rust's
// Default).
type NotificationsPane struct {
	scrollbar chat.ScrollbarDrag
	// priority is the tabs, and each tab's active card and scroll.
	priority          priorityState
	previewTextCards  []priorityPreviewTextCard
	priorityCardAreas []priorityCardArea
	skipped           []SkippedCard
	errors            map[string]string
	gesture           *NotificationGesture
	// controls are the gestures of the buttons the last frame drew, on every
	// card in view.
	controls    []NotificationGesture
	messageRead *NotificationMessageRead
	// messages are the messages already read, by where they were read from,
	// so every card in the stream shows its own text and not only the active
	// one. A nil value is a read that found nothing, at the selection
	// revision it ran in.
	messages map[notificationMessageKey]notificationMessage
	// replies is keyed by session; iterate it in sorted key order, as
	// Rust's BTreeMap does.
	replies    map[string]*QuickReply
	formErrors map[string]string
	formArea   *uv.Rectangle
	// formBurstPress is the press-time absorption decision for the current
	// left-button gesture; see AbsorbsLiveFormBurstClick.
	formBurstPress liveFormBurstPress
	// scrollCard is the last active card, used to notice a change of card, and
	// syncedTab the tab it was the active card of.
	scrollCard *CardIdentity
	syncedTab  PriorityTab
	// items is the stacked message each session's card shows.
	items                map[string]cardItem
	decisions            decisionPaneState
	selectionRevision    uint64
	renderedPresentation *notificationPresentation
	textGeneration       uint64
	// formTextGeneration is the identity of the inline form's message as a
	// selection surface; it changes with the message and not with the stream.
	formTextGeneration uint64
	textRows           *chat.SelectableText
	// textSignature and textSignatureWidth identify the stream textRows was
	// built from, so a redraw that changes neither reuses it untouched.
	textSignature      uint64
	textSignatureWidth int
	textSignatureValid bool
	// textSelection pins the stream text rows a Priority drag started on.
	textSelection *priorityTextSelection
	// textOnSelect installs the pin callback on the stream text surface.
	textOnSelect func()
	formText     *notificationFormText
	// wrappedCache is the last wrapped layout of each session's card text,
	// keyed by session: one entry per session, replaced when its text or
	// width changes and pruned when the session leaves the deck.
	wrappedCache map[string]wrappedTextEntry
	// submissions is the single shared tracker for in-flight and acknowledged
	// elicitation/permission answers across all warm chats in this dashboard.
	submissions *chat.ElicitationSubmissions
}

// wrappedTextEntry is one card text's wrapped rows, grouped by source
// line, with the source line each group wraps.
type wrappedTextEntry struct {
	text    string
	width   int
	logical []string
	parts   []chat.SelectableText
	hashes  []uint64
	rows    int
}

// cardItem is the message of a stacked card that is shown, found again across
// a republished card by [NotificationEntry.retainedItemIndex].
type cardItem struct {
	card  CardIdentity
	index int
}

// notificationMessageKey is where a message was read from.
type notificationMessageKey struct {
	sessionID string
	// item is the located message's id, or empty for a read through ordinal.
	item    string
	ordinal uint64
}

type notificationMessage struct {
	text *string
	// revision is the selection revision a read that found nothing ran in; a
	// later selection reads again.
	revision uint64
}

func messageKey(sessionID string, source NotificationReadSource) notificationMessageKey {
	switch source := source.(type) {
	case NotificationReadSourceItem:
		return notificationMessageKey{sessionID: sessionID, item: source.Value}
	case NotificationReadSourceThrough:
		return notificationMessageKey{sessionID: sessionID, ordinal: source.Value}
	}
	return notificationMessageKey{sessionID: sessionID}
}

// notificationPresentation is NotificationsPane.renderedPresentation: the
// selection revision a frame drew and whether Priority was on screen.
type notificationPresentation struct {
	selectionRevision uint64
	shown             bool
	// sessionID and decisionID name the card the frame expanded, so input
	// queued behind a selection change waits for the frame that draws the
	// new card's form.
	sessionID  string
	decisionID string
	episodeID  string
}

// notificationFormText is NotificationsPane.formText's `(text, width)`
// pair: the inline form's message and the width it was laid out at.
type notificationFormText struct {
	text    string
	width   int
	heading string
}

// priorityTextSelection is the Priority stream text row space a drag started
// on. The row space stays alive until the next selection starts, so the drag
// copies the text it began on even after stream updates replace the surface.
type priorityTextSelection struct {
	generation uint64
	rows       *chat.SelectableText
}

// liveFormBurstPress is the press-time decision of the dashboard's
// quick-second-click guard for the left-button gesture in progress. An
// absorbed press keeps its drag and release; any other press releases them
// to whatever captured the gesture.
type liveFormBurstPress struct {
	active   bool
	absorbed bool
}

// newNotificationsPane is NotificationsPane::default.
func newNotificationsPane() NotificationsPane {
	return NotificationsPane{
		errors:     map[string]string{},
		replies:    map[string]*QuickReply{},
		formErrors: map[string]string{},
	}
}

// QuickReply is one session's detached reply editor.
type QuickReply struct {
	editor  *chat.ChatState
	pending []ReplySubmission
	error   *string
	// recoverable holds failed submissions and drafts displaced by recovery.
	// They remain recoverable independently of the current editor, until
	// that text is sent successfully.
	recoverable []RecoverableReply
}

type RecoverableReply struct {
	text  string
	error *string
}

func (r *QuickReply) restoreCandidate() (string, bool) {
	current := r.editor.SingleLinePromptText()
	for _, reply := range r.recoverable {
		if reply.text != current {
			return reply.text, true
		}
	}
	return "", false
}

func (r *QuickReply) keepUnsent(text string, err *string) {
	for index := range r.recoverable {
		if r.recoverable[index].text == text {
			if err != nil {
				r.recoverable[index].error = err
			}
			return
		}
	}
	if strings.TrimSpace(text) != "" {
		r.recoverable = append(r.recoverable, RecoverableReply{text: text, error: err})
	}
}

// GoString is QuickReply's Debug, which shows only the pending submissions.
func (r *QuickReply) GoString() string {
	return fmt.Sprintf("QuickReply { pending: %#v, .. }", r.pending)
}

type ReplySubmission struct {
	card      CardIdentity
	commandID string
	text      string
}

// NotificationReadSource is where a notification item's message is read
// from: a located message (NotificationReadSourceItem) or the transcript
// through a completed ordinal (NotificationReadSourceThrough).
//
//sumtype:decl
type NotificationReadSource interface {
	isNotificationReadSource()
}

type NotificationReadSourceItem struct{ Value string }

type NotificationReadSourceThrough struct{ Value uint64 }

func (NotificationReadSourceItem) isNotificationReadSource()    {}
func (NotificationReadSourceThrough) isNotificationReadSource() {}

// CompareNotificationReadSource is NotificationReadSource's derived Ord:
// Item before Through, then by value.
func CompareNotificationReadSource(a, b NotificationReadSource) int {
	rank := func(source NotificationReadSource) int {
		if _, through := source.(NotificationReadSourceThrough); through {
			return 1
		}
		return 0
	}
	if order := cmp.Compare(rank(a), rank(b)); order != 0 {
		return order
	}
	switch a := a.(type) {
	case NotificationReadSourceItem:
		return strings.Compare(a.Value, b.(NotificationReadSourceItem).Value)
	case NotificationReadSourceThrough:
		return cmp.Compare(a.Value, b.(NotificationReadSourceThrough).Value)
	}
	return 0
}

type NotificationReadRequest struct {
	SessionID string
	Source    NotificationReadSource
	// SelectionRevision changes on each card or item transition, including a
	// return to the same item.
	SelectionRevision uint64
}

// Compare is NotificationReadRequest's derived Ord, field by field.
func (r NotificationReadRequest) Compare(other NotificationReadRequest) int {
	if order := strings.Compare(r.SessionID, other.SessionID); order != 0 {
		return order
	}
	if order := CompareNotificationReadSource(r.Source, other.Source); order != 0 {
		return order
	}
	return cmp.Compare(r.SelectionRevision, other.SelectionRevision)
}

type CardIdentity struct {
	action    NotificationCard
	published *wiretypes.NotificationCard
	// decisionID is set for a Decision Card, which several of one session
	// can share a session id and a nil target with.
	decisionID string
}

// equal is CardIdentity's derived PartialEq; the published card compares by
// value, as Rust's Arc does.
func (c *CardIdentity) equal(other *CardIdentity) bool {
	return c.decisionID == other.decisionID &&
		reflect.DeepEqual(c.action, other.action) && reflect.DeepEqual(c.published, other.published)
}

// SkippedCard is a deferred card: a published card by its session, or a
// legacy card by its full identity.
//
//sumtype:decl
type SkippedCard interface {
	isSkippedCard()
}

type SkippedCardPublished struct{ Value string }

type SkippedCardLegacy struct{ Value NotificationCard }

// SkippedCardDecision is a deferred Decision Card, by decision id.
type SkippedCardDecision struct{ Value string }

// SkippedCardElicitation is a deferred vanilla elicitation request, by the
// session its card belongs to and that request's id.
type SkippedCardElicitation struct {
	SessionID string
	RequestID string
}

type SkippedCardGlide struct {
	SessionID        string
	Target           core.NotificationDismissal
	SinceMs          int64
	CompletedOrdinal uint64
}

func publishedCardLatestOrdinal(card *wiretypes.NotificationCard) uint64 {
	if card == nil || len(card.Entries) == 0 {
		return 0
	}
	return card.Entries[len(card.Entries)-1].CompletedOrdinal
}

func (SkippedCardGlide) isSkippedCard() {}

type SkippedCardWorkComplete struct{ SessionID, EpisodeID string }

func (SkippedCardWorkComplete) isSkippedCard() {}

func (SkippedCardPublished) isSkippedCard()   {}
func (SkippedCardLegacy) isSkippedCard()      {}
func (SkippedCardDecision) isSkippedCard()    {}
func (SkippedCardElicitation) isSkippedCard() {}

// skippedCardEqual is SkippedCard's derived PartialEq.
func skippedCardEqual(a, b SkippedCard) bool {
	return reflect.DeepEqual(a, b)
}

func (d *DashboardState) skipIdentity(c *CardIdentity) SkippedCard {
	if work, ok := c.action.Target.(core.NotificationDismissalWorkComplete); ok {
		return SkippedCardWorkComplete{SessionID: c.action.SessionID, EpisodeID: work.EpisodeID}
	}
	if c.decisionID != "" {
		return SkippedCardDecision{Value: c.decisionID}
	}
	if reqID, ok := d.elicitationRequestID(c.action.SessionID, AttentionLevelWaiting, c.published); ok {
		return SkippedCardElicitation{SessionID: c.action.SessionID, RequestID: reqID}
	}
	if c.published == nil || (c.published.Badge == core.NotificationKindNeedsInput && c.published.DecisionForm() == nil) {
		since := int64(0)
		if c.published != nil {
			since = c.published.SinceMs
		}
		return SkippedCardGlide{
			SessionID:        c.action.SessionID,
			Target:           c.action.Target,
			SinceMs:          since,
			CompletedOrdinal: publishedCardLatestOrdinal(c.published),
		}
	}
	if c.published != nil {
		return SkippedCardPublished{Value: c.action.SessionID}
	}
	return SkippedCardLegacy{Value: c.action}
}

func (d *DashboardState) pruneSkippedCards() {
	published := d.publishedCards
	d.notifications.skipped = slices.DeleteFunc(d.notifications.skipped, func(card SkippedCard) bool {
		switch skipped := card.(type) {
		case SkippedCardGlide:
			if published == nil {
				if servedPresentationAttention(d, skipped.SessionID) != AttentionLevelWaiting {
					return true
				}
				target, ok := d.notificationDismissalTarget(skipped.SessionID)
				return (!ok && skipped.Target != nil) || !notificationDismissalEqual(target, skipped.Target)
			}
			card := published.GetShared(skipped.SessionID)
			return card == nil || card.Badge != core.NotificationKindNeedsInput || card.DecisionForm() != nil ||
				card.SinceMs != skipped.SinceMs || publishedCardLatestOrdinal(card) != skipped.CompletedOrdinal ||
				!notificationDismissalEqual(card.Dismissal, skipped.Target)
		case SkippedCardWorkComplete:
			notice := d.verdict(skipped.SessionID).WorkComplete
			return notice == nil || notice.EpisodeID != skipped.EpisodeID
		case SkippedCardPublished:
			return published == nil || published.GetShared(skipped.Value) == nil
		case SkippedCardElicitation:
			if published != nil {
				form := published.GetShared(skipped.SessionID).DecisionForm()
				return form == nil || form.RequestID != skipped.RequestID
			}
			reqID, ok := d.elicitationRequestID(skipped.SessionID, AttentionLevelWaiting, nil)
			return !ok || reqID != skipped.RequestID
		default:
			return false
		}
	})
}

type NotificationMessageRead struct {
	request NotificationReadRequest
	status  TranscriptHydration
	text    *string
}

type NotificationGesture struct {
	command           CommandId
	identity          CardIdentity
	selectionRevision uint64
	sessionID         string
	text              string
	restoreText       *string
}

type NotificationEntry struct {
	sessionID string
	level     AttentionLevel
	title     string
	project   string
	recency   uint64
	target    core.NotificationDismissal
	published *wiretypes.NotificationCard
	// decision is the Decision Card this entry shows; nil for notification
	// entries.
	decision     *core.DecisionCard
	workComplete *core.WorkCompleteNotice
}

func (e *NotificationEntry) decisionID() string {
	if e.decision == nil {
		return ""
	}
	return e.decision.DecisionID
}

func (e *NotificationEntry) actionCard() NotificationCard {
	return NotificationCard{SessionID: e.sessionID, Target: e.target}
}

func (e *NotificationEntry) identity() CardIdentity {
	return CardIdentity{action: e.actionCard(), published: e.published, decisionID: e.decisionID()}
}

func (e *NotificationEntry) matches(card *CardIdentity) bool {
	return e.sessionID == card.action.SessionID &&
		e.decisionID() == card.decisionID &&
		reflect.DeepEqual(e.target, card.action.Target) &&
		reflect.DeepEqual(e.published, card.published)
}

// entryMatchesSkip is whether entry is the card skipped names. It needs
// the dashboard only for a deferred elicitation with no published card,
// whose liveness comes from the session's pending requests.
func (d *DashboardState) entryMatchesSkip(entry *NotificationEntry, skipped SkippedCard) bool {
	switch skipped := skipped.(type) {
	case SkippedCardGlide:
		if !d.entryIsGlideQuestion(entry) || entry.sessionID != skipped.SessionID || !notificationDismissalEqual(entry.target, skipped.Target) {
			return false
		}
		if entry.published == nil {
			return skipped.SinceMs == 0 && skipped.CompletedOrdinal == 0
		}
		return entry.published.SinceMs == skipped.SinceMs && publishedCardLatestOrdinal(entry.published) == skipped.CompletedOrdinal
	case SkippedCardWorkComplete:
		return entry.sessionID == skipped.SessionID && entry.workComplete != nil && entry.workComplete.EpisodeID == skipped.EpisodeID
	case SkippedCardPublished:
		return entry.published != nil && entry.sessionID == skipped.Value
	case SkippedCardLegacy:
		return entry.published == nil && entry.decision == nil &&
			entry.sessionID == skipped.Value.SessionID &&
			reflect.DeepEqual(entry.target, skipped.Value.Target)
	case SkippedCardDecision:
		return entry.decision != nil && entry.decision.DecisionID == skipped.Value
	case SkippedCardElicitation:
		if entry.sessionID != skipped.SessionID || entry.decision != nil {
			return false
		}
		reqID, ok := d.elicitationRequestID(entry.sessionID, entry.level, entry.published)
		return ok && reqID == skipped.RequestID
	}
	return false
}

// elicitationRequestID returns the request ID driving an elicitation entry:
// the published form's ID when present, or the active pending request ID from
// served attention when no published cards exist.
func (d *DashboardState) elicitationRequestID(sessionID string, level AttentionLevel, published *wiretypes.NotificationCard) (string, bool) {
	if published != nil {
		if form := published.DecisionForm(); form != nil {
			return form.RequestID, true
		}
		return "", false
	}
	if _, pending, ok := d.PendingElicitations(sessionID); ok && len(pending) > 0 {
		return pending[0].ID, true
	}
	destination := d.notificationContentSession(sessionID, level)
	if destination != sessionID {
		if _, pending, ok := d.PendingElicitations(destination); ok && len(pending) > 0 {
			return pending[0].ID, true
		}
	}
	return "", false
}

// hasPendingElicitations is whether the latest accepted full projection of
// sessionID carries live pending elicitation requests.
func (d *DashboardState) hasPendingElicitations(sessionID string) bool {
	_, pending, ok := d.PendingElicitations(sessionID)
	return ok && len(pending) > 0
}

// candidateIsElicitation is the one predicate for a vanilla elicitation: a
// waiting card whose form needs an elicitation, or, with no published card,
// a waiting session with live pending requests to answer.
func (d *DashboardState) candidateIsElicitation(candidate *priorityCandidate) bool {
	if candidate.published != nil {
		return candidate.published.DecisionForm() != nil
	}
	if candidate.level != AttentionLevelWaiting {
		return false
	}
	if d.hasPendingElicitations(candidate.id) {
		return true
	}
	destination := d.notificationContentSession(candidate.id, candidate.level)
	return destination != candidate.id && d.hasPendingElicitations(destination)
}

// entryIsElicitation is [DashboardState.candidateIsElicitation] for a deck
// entry.
func (d *DashboardState) entryIsElicitation(entry *NotificationEntry) bool {
	if entry.decision != nil || entry.workComplete != nil {
		return false
	}
	return d.candidateIsElicitation(&priorityCandidate{
		id: entry.sessionID, level: entry.level, published: entry.published,
	})
}

func (d *DashboardState) entryIsGlideQuestion(entry *NotificationEntry) bool {
	return entry.decision == nil && entry.workComplete == nil && entry.level == AttentionLevelWaiting && !d.entryIsElicitation(entry)
}

// entryIsDecision is the one predicate for the Decisions tab: a Decision
// Card, or a vanilla elicitation beside it.
func (d *DashboardState) entryIsDecision(entry *NotificationEntry) bool {
	return entry.decision != nil || entry.workComplete != nil || d.entryIsElicitation(entry) || d.entryIsGlideQuestion(entry)
}

// candidateIsDecision is [DashboardState.entryIsDecision] for a candidate.
func (d *DashboardState) candidateIsDecision(candidate *priorityCandidate) bool {
	return candidate.decision != nil || candidate.workComplete != nil || d.candidateIsElicitation(candidate) || (candidate.level == AttentionLevelWaiting && (candidate.published == nil || candidate.published.DecisionForm() == nil))
}

func (e *NotificationEntry) retainedItemIndex(previous *CardIdentity, index int) (int, bool) {
	if e.matches(previous) {
		return index, true
	}
	if e.sessionID != previous.action.SessionID {
		return 0, false
	}
	card := e.published
	if card == nil || previous.published == nil {
		return 0, false
	}
	earlier := previous.published
	if index < len(earlier.Entries) {
		item := &earlier.Entries[index]
		for position := range card.Entries {
			if card.Entries[position].CompletedOrdinal == item.CompletedOrdinal {
				return position, true
			}
		}
		return 0, false
	}
	if earlier.Form == nil || card.Form == nil {
		return 0, false
	}
	if card.ItemDestination(e.sessionID, len(card.Entries)) == earlier.ItemDestination(e.sessionID, len(earlier.Entries)) &&
		card.Form.RequestID == earlier.Form.RequestID {
		return len(card.Entries), true
	}
	return 0, false
}

func (e *NotificationEntry) itemCount() int {
	if e.published == nil {
		return 1
	}
	count := len(e.published.Entries)
	if e.published.Form != nil {
		count++
	}
	return count
}

func (d *DashboardState) quickReplyMut(sessionID string) *QuickReply {
	if reply, ok := d.notifications.replies[sessionID]; ok {
		return reply
	}
	editor := chat.ChatStateStandby(sessionID, d.config.Get(), chat.SessionHeaderIdentity{}, d.notices)
	editor.SetPromptHistoryProject(d.sessionBundleID(sessionID))
	editor.RequestSessionHistory()
	reply := &QuickReply{editor: editor}
	if d.notifications.replies == nil {
		d.notifications.replies = map[string]*QuickReply{}
	}
	d.notifications.replies[sessionID] = reply
	return reply
}

// sessionBundleID is the session's bundle, which its prompt history is kept
// under; nil for a session this dashboard does not hold.
func (d *DashboardState) sessionBundleID(sessionID string) *string {
	session := d.state.Get().Sessions.GetShared(sessionID)
	if session == nil {
		return nil
	}
	bundleID := session.BundleID
	return &bundleID
}

// handleNotificationKey returns nil (Rust's None) when the key is not the
// Notifications pane's to handle.
func (d *DashboardState) handleNotificationKey(key tea.KeyPressMsg) DashboardAction {
	if d.focus != FocusNotifications {
		return nil
	}
	// Bubble Tea reports crossterm's BackTab as Tab with Shift.
	if key.Code == tea.KeyTab {
		d.CycleFocus(key.Mod.Contains(tea.ModShift))
		return DashboardActionNone{}
	}
	entries := d.notificationEntries()
	if len(entries) == 0 {
		return nil
	}
	sessionID := d.notificationDestination(&entries[0])
	if _, form := d.NotificationFormSession(); form {
		d.recordEventHandled()
		if command, ok := paneCommandForKey(key, d.focus); ok {
			return d.runAvailableCommand(command)
		}
		return DashboardActionNone{}
	}
	if card := entries[0].decision; card != nil && d.handleDecisionKey(key, card) {
		d.recordEventHandled()
		return DashboardActionNone{}
	}
	if entries[0].isFailure() {
		// A failure has nothing to reply to: its keys are the pane's alone.
		d.recordEventHandled()
		if command, ok := paneCommandForKey(key, d.focus); ok {
			return d.runAvailableCommand(command)
		}
		return DashboardActionNone{}
	}
	result := d.replyMut(entries[0].identity(), sessionID).editor.HandleSingleLinePromptKey(standbyPromptKey(key).(tea.KeyPressMsg))
	switch action := result.Action.(type) {
	case chat.ChatActionCycleFocus:
		d.CycleFocus(action.Reverse)
	case chat.ChatActionPasteFromClipboard:
		return DashboardActionPasteFromClipboard{}
	default:
	}
	if !result.Consumed {
		if command, ok := paneCommandForKey(key, d.focus); ok {
			return d.runAvailableCommand(command)
		}
	}
	d.revealPriorityInput()
	d.recordEventHandled()
	return DashboardActionNone{}
}

// revealPriorityInput keeps the active card's Quick Reply in view while the
// person types in it.
func (d *DashboardState) revealPriorityInput() {
	state := d.notifications.priority.current()
	state.reveal, state.revealInput = true, true
}

func (d *DashboardState) pasteNotificationReply(text string) {
	if _, form := d.NotificationFormSession(); form {
		return
	}
	if entries := d.notificationEntries(); len(entries) > 0 && entries[0].allowsQuickReply() {
		sessionID := d.notificationDestination(&entries[0])
		d.replyMut(entries[0].identity(), sessionID).editor.PasteSingleLinePrompt(text)
		d.revealPriorityInput()
	}
}

// ServiceNotificationComposers pumps detached editors through the same
// history owner as ActiveChat. persistence returns nil when a session's
// editor cannot reach the daemon.
func (d *DashboardState) ServiceNotificationComposers(
	control client.SessionControl,
	persistence func(sessionID string) chat.ChatDaemonSender,
) bool {
	changed := false
	for _, sessionID := range slices.Sorted(maps.Keys(d.notifications.replies)) {
		reply := d.notifications.replies[sessionID]
		changed = reply.editor.HasComposerUpdates() || changed
		reply.editor.DrainComposerUpdates()
		reply.editor.SetPromptHistoryProject(d.sessionBundleID(sessionID))
		bridge := persistence(sessionID)
		reply.editor.DispatchComposerRequests(
			func(ctx context.Context) (client.SessionHandle, error) {
				return control.Session(ctx, sessionID)
			},
			bridge,
		)
	}
	return changed
}

func (d *DashboardState) ReportNotificationReplyFailure(sessionID, text, errorText, recovery string) {
	d.SetFailureNotice(l10n.F(
		"Quick reply to %s: %s. %s\nUnsent text:\n%s",
		d.sessionNoticeName(sessionID), errorText, recovery, text,
	))
}

func (d *DashboardState) revealNotificationReplyError(sessionID string) {
	if displayed, ok := d.DisplayedNotificationSessionID(); ok && displayed == sessionID {
		d.notifications.priority.current().reveal = true
	}
}

func (d *DashboardState) NotificationReplyUnconfirmed(sessionID, commandID, errorText string) bool {
	reply, ok := d.notifications.replies[sessionID]
	if !ok {
		return false
	}
	index := slices.IndexFunc(reply.pending, func(pending ReplySubmission) bool {
		return pending.commandID == commandID
	})
	if index < 0 {
		return false
	}
	message := l10n.F("Could not confirm the reply: %s; checking its status.", errorText)
	reply.error = &message
	text := reply.pending[index].text
	d.revealNotificationReplyError(sessionID)
	d.ReportNotificationReplyFailure(
		sessionID,
		text,
		errorText,
		l10n.T("Admission is unconfirmed; checking its status. The text is kept in this notice."),
	)
	return true
}

// NotificationReplyFinished: a durable prompt outcome belongs to its
// original session and command, even when another notification has
// replaced the displayed card. A nil result is Rust's Ok(()); a non-nil one
// carries the failure text.
func (d *DashboardState) NotificationReplyFinished(sessionID, commandID string, result error) bool {
	reply, ok := d.notifications.replies[sessionID]
	if !ok {
		return false
	}
	index := slices.IndexFunc(reply.pending, func(pending ReplySubmission) bool {
		return pending.commandID == commandID
	})
	if index < 0 {
		return false
	}
	pending := reply.pending[index]
	reply.pending = slices.Delete(reply.pending, index, index+1)
	if result == nil {
		if reply.editor.SingleLinePromptText() == pending.text {
			reply.editor.ClearDraft()
		}
		reply.editor.RecordPromptHistory(pending.text)
		reply.editor.RequestSessionHistory()
		reply.recoverable = slices.DeleteFunc(reply.recoverable, func(unsent RecoverableReply) bool {
			return unsent.text == pending.text
		})
		reply.error = nil
	} else {
		message := result.Error()
		reply.keepUnsent(pending.text, &message)
		reply.error = nil
		d.revealNotificationReplyError(sessionID)
	}
	return true
}

func (d *DashboardState) notificationAction(command CommandId) DashboardAction {
	gesture := d.notificationGesture(command)
	if gesture == nil {
		return DashboardActionNone{}
	}
	return d.activateNotification(*gesture)
}

// priorityCandidate is one card the deck can show, before the work of
// describing it: what the counts and the entries are both made from, so they
// cannot disagree about what is visible.
type priorityCandidate struct {
	// decision is the Decision Card, nil for a notification or a failure.
	decision     *core.DecisionCard
	id           string
	level        AttentionLevel
	target       core.NotificationDismissal
	published    *wiretypes.NotificationCard
	workComplete *core.WorkCompleteNotice
}

// notificationSession is the session an ordinary card of id belongs to, nil
// when it is unknown or muted.
func (d *DashboardState) notificationSession(id string) *core.SessionRecord {
	session := d.state.Get().Sessions.GetShared(id)
	if session == nil || session.NotificationsIgnored {
		return nil
	}
	return session
}

// priorityCandidates is every card the deck can show, shared across one
// frame's draws when a frame snapshot is live.
func (d *DashboardState) priorityCandidates() []priorityCandidate {
	if snapshot := d.frameSnapshot; snapshot != nil {
		if !snapshot.candidatesBuilt {
			snapshot.candidates = d.buildPriorityCandidates()
			snapshot.candidatesBuilt = true
		}
		return snapshot.candidates
	}
	return d.buildPriorityCandidates()
}

// buildPriorityCandidates is every card the deck can show: visible Decision
// Cards first, then published cards (or, with no published cards, the served
// questions and updates), and finally failed or unreachable sessions that have
// no card of their own.
func (d *DashboardState) buildPriorityCandidates() []priorityCandidate {
	var candidates []priorityCandidate
	cards := *d.decisionCards.Get()
	for index := range cards {
		card := &cards[index]
		if !card.HiddenInPriority && d.state.Get().Sessions.ContainsKey(card.SessionID) {
			candidates = append(candidates, priorityCandidate{decision: card, id: card.SessionID})
		}
	}
	shown := map[string]struct{}{}
	add := func(candidate priorityCandidate) {
		if d.notificationSession(candidate.id) != nil {
			candidates = append(candidates, candidate)
			shown[candidate.id] = struct{}{}
		}
	}
	if published := d.notificationCards; published != nil {
		for id := range published.Keys() {
			card := published.GetShared(id)
			if card == nil {
				continue
			}
			level := AttentionLevelImportant
			if card.Badge == core.NotificationKindNeedsInput {
				level = AttentionLevelWaiting
			}
			add(priorityCandidate{id: id, level: level, target: card.Dismissal, published: card})
		}
	} else {
		for id := range d.servedAttention.Get().Keys() {
			// The served level: an open Decision Card lifts a session's row
			// to Waiting, but that is the card's own entry, not a
			// notification of its own.
			level := servedPresentationAttention(d, id)
			if level != AttentionLevelWaiting && level != AttentionLevelImportant {
				continue
			}
			target, _ := d.notificationDismissalTarget(id)
			if level == AttentionLevelWaiting && d.hasOpenDecisionSession(id) && target == nil && !d.candidateIsElicitation(&priorityCandidate{id: id, level: level}) {
				continue
			}
			add(priorityCandidate{id: id, level: level, target: target})
		}
	}
	// A failed or unreachable session has no card of its own: the daemon
	// publishes one for a question or an update, not for a session that
	// broke. A muted session, and one whose dismissal is already on its way,
	// shows nothing.
	for id := range d.servedAttention.Get().Keys() {
		if _, has := shown[id]; has {
			continue
		}
		level := servedPresentationAttention(d, id)
		if level != AttentionLevelFailed && level != AttentionLevelUnreachable {
			continue
		}
		if d.notificationDismissalPending(id) {
			continue
		}
		target, _ := d.notificationDismissalTarget(id)
		add(priorityCandidate{id: id, level: level, target: target})
	}
	for id, session := range d.state.Get().Sessions.All() {
		notice := d.verdict(id).WorkComplete
		if notice == nil || session.NotificationsIgnored || !session.State.HasLiveWorker() || d.hasOpenDecisionSession(id) {
			continue
		}
		if d.notificationCards != nil {
			if card := d.notificationCards.GetShared(id); card != nil && (card.Badge == core.NotificationKindNeedsInput || card.DecisionForm() != nil) {
				continue
			}
		}
		level := servedPresentationAttention(d, id)
		if level == AttentionLevelWaiting || level == AttentionLevelFailed || level == AttentionLevelUnreachable || d.candidateIsElicitation(&priorityCandidate{id: id, level: AttentionLevelWaiting}) {
			continue
		}
		target := core.NotificationDismissalWorkComplete{EpisodeID: notice.EpisodeID}
		if detail := (*d.sessionDetails.Get())[id]; detail != nil {
			if held, ok := notificationDismissalTarget(detail.workCompleteDismissal); ok && notificationDismissalEqual(held, target) {
				continue
			}
		}
		add(priorityCandidate{id: id, level: AttentionLevelIdle, target: target, workComplete: notice})
	}
	return candidates
}

// priorityCounts is how many cards wait, and how many of them belong on
// the Decisions tab (Decision Cards and vanilla elicitations), counted from
// the same candidates the deck is built from, without describing or sorting
// any of them.
func (d *DashboardState) priorityCounts() (all, decisions int) {
	if snapshot := d.frameSnapshot; snapshot != nil && snapshot.countsBuilt {
		return snapshot.countsAll, snapshot.countsDecisions
	}
	candidates := d.priorityCandidates()
	for index := range candidates {
		all++
		if d.candidateIsDecision(&candidates[index]) {
			decisions++
		}
	}
	if snapshot := d.frameSnapshot; snapshot != nil {
		snapshot.countsAll, snapshot.countsDecisions, snapshot.countsBuilt = all, decisions, true
	}
	return all, decisions
}

// displayableNotificationEntries is every displayable card, in no
// particular order.
func (d *DashboardState) displayableNotificationEntries() []NotificationEntry {
	if snapshot := d.frameSnapshot; snapshot != nil {
		if !snapshot.displayableBuilt {
			snapshot.displayable = d.buildDisplayableNotificationEntries()
			snapshot.displayableBuilt = true
		}
		return slices.Clone(snapshot.displayable)
	}
	return d.buildDisplayableNotificationEntries()
}

func (d *DashboardState) buildDisplayableNotificationEntries() []NotificationEntry {
	candidates := d.priorityCandidates()
	entries := make([]NotificationEntry, 0, len(candidates))
	for _, candidate := range candidates {
		if candidate.decision != nil {
			entries = append(entries, d.decisionEntry(candidate.decision))
		} else if entry := d.notificationEntry(candidate.id, candidate.level, candidate.target, candidate.published); entry != nil {
			if candidate.workComplete != nil {
				entry.workComplete = candidate.workComplete
				entry.recency = uint64(max(candidate.workComplete.IdleSinceMs, 0))
			}
			entries = append(entries, *entry)
		}
	}
	return entries
}

// isFailure is whether the entry is a session that failed or cannot be
// reached, which has no conversation to reply to.
func (e *NotificationEntry) isFailure() bool {
	return e.level == AttentionLevelFailed || e.level == AttentionLevelUnreachable
}

// allowsQuickReply is whether the card has a reply to send: a failure has no
// conversation to answer, so it never reads, restores or submits a draft,
// including one left by an earlier card of the same session.
func (e *NotificationEntry) allowsQuickReply() bool {
	return !e.isFailure()
}

// marker is the glyph that opens the entry's header: `?` for a question, `!`
// for an update, and the failure glyph for a session that broke.
func (e *NotificationEntry) marker() string {
	switch {
	case e.isFailure():
		return attentionGlyph(e.level)
	case e.level == AttentionLevelWaiting:
		return "?"
	}
	return "!"
}

// notificationRecency returns a notification card's newest timestamp across
// its published entries and form (preserving the maximum even if the worker
// clock moved backward between unread completions); with nothing stamped on
// the card, the session's last activity stands in.
func (d *DashboardState) notificationRecency(
	id string,
	session *core.SessionRecord,
	published *wiretypes.NotificationCard,
) uint64 {
	var recency uint64
	if published != nil {
		recency = uint64(max(published.SinceMs, 0))
		if published.Form != nil {
			recency = max(recency, uint64(max(published.Form.RaisedAtMs, 0)))
		}
		for _, item := range published.Entries {
			recency = max(recency, uint64(max(item.CompletedAtMs, 0)))
		}
	}
	if recency == 0 {
		detail := (*d.sessionDetails.Get())[id]
		if detail != nil && detail.lastActivityAtMs != nil && *detail.lastActivityAtMs > 0 {
			recency = *detail.lastActivityAtMs
		} else {
			if session == nil {
				session = d.state.Get().Sessions.GetShared(id)
			}
			if session != nil {
				if millis, ok := sessionUpdatedAtEpochMillis(session); ok {
					recency = millis
				}
			}
		}
	}
	return recency
}

// elicitationRecency is when a vanilla elicitation was raised: the published
// form's raised_at_ms when stamped, else the card's since_ms, else the
// session's last activity (matching the web Decisions tab). Unrelated stack
// completions on the same Activity card never reorder Decisions or its sidebar
// preview.
func (d *DashboardState) elicitationRecency(
	id string,
	session *core.SessionRecord,
	published *wiretypes.NotificationCard,
) uint64 {
	if published != nil {
		if published.Form != nil && published.Form.RaisedAtMs > 0 {
			return uint64(published.Form.RaisedAtMs)
		}
		if published.SinceMs > 0 {
			return uint64(published.SinceMs)
		}
	}
	return d.notificationRecency(id, session, nil)
}

func (d *DashboardState) notificationEntry(
	id string,
	level AttentionLevel,
	target core.NotificationDismissal,
	published *wiretypes.NotificationCard,
) *NotificationEntry {
	session := d.state.Get().Sessions.GetShared(id)
	if session == nil || session.NotificationsIgnored {
		return nil
	}
	return &NotificationEntry{
		sessionID: id,
		level:     level,
		title:     session.ListedTitle(),
		project:   d.state.Get().ProjectIdentitySession(session).ProjectName(d.config.Get()),
		recency:   d.notificationRecency(id, session, published),
		target:    target,
		published: published,
	}
}

func (d *DashboardState) notificationDestination(entry *NotificationEntry) string {
	if entry.decision != nil || entry.workComplete != nil {
		return entry.sessionID
	}
	if card := entry.published; card != nil {
		if d.cardFormRequested(entry) && card.Form != nil {
			return d.notificationFormDestination(entry)
		}
		return card.ItemDestination(entry.sessionID, d.selectedNotificationItem(entry))
	}
	return d.notificationContentSession(entry.sessionID, entry.level)
}

// resetNotificationItem drops what belongs to the card that was active: its
// text selection, its form and its message read.
func (d *DashboardState) resetNotificationItem() {
	pane := &d.notifications
	pane.textGeneration++
	pane.textRows = nil
	pane.textSignatureValid = false
	pane.formText = nil
	pane.formArea = nil
	pane.messageRead = nil
	pane.selectionRevision++
}

// syncNotificationSelection notices that the active card changed.
func (d *DashboardState) syncNotificationSelection(entry *NotificationEntry) {
	card := d.notifications.scrollCard
	var changed bool
	switch {
	case entry != nil && card != nil:
		changed = !entry.matches(card)
	case entry == nil && card == nil:
		changed = false
	default:
		changed = true
	}
	if !changed {
		return
	}
	// The message shown stays when the same session's card was republished
	// with it still in the stack; a different card starts afresh.
	// A new card in the same tab is read from its start, if the window was
	// reading the card it replaces; the window never moves for a card the
	// person is not at. A change of tab leaves each tab where it was.
	tab := d.notifications.priority.tab
	if anchor := d.notifications.priority.current().anchor; d.notifications.syncedTab == tab &&
		entry != nil && anchor != nil && anchor.key == entry.key() {
		anchor.offset = 0
	}
	d.notifications.syncedTab = tab
	kept := false
	if entry != nil {
		if stored, ok := d.notifications.items[entry.sessionID]; ok && card != nil {
			_, kept = entry.retainedItemIndex(card, stored.index)
		}
		identity := entry.identity()
		d.notifications.scrollCard = &identity
	} else {
		d.notifications.scrollCard = nil
	}
	if !kept {
		d.resetNotificationItem()
	}
}

// refreshNotificationItems remembers the message each card of the deck shows
// under its current identity, so a republished card keeps it, and forgets the
// sessions that left.
func (d *DashboardState) refreshNotificationItems(deck []NotificationEntry) {
	items := make(map[string]cardItem, len(deck))
	sessions := make(map[string]struct{}, len(deck))
	decisionsTab := d.PriorityTab() == PriorityTabDecisions
	for index := range deck {
		entry := &deck[index]
		sessions[entry.sessionID] = struct{}{}
		if entry.published != nil {
			if decisionsTab && d.entryIsElicitation(entry) {
				if existing, ok := d.notifications.items[entry.sessionID]; ok {
					items[entry.sessionID] = existing
					continue
				}
			}
			items[entry.sessionID] = cardItem{card: entry.identity(), index: d.selectedNotificationItem(entry)}
		}
	}
	d.notifications.items = items
	// A wrapped layout belongs to its session's card; forget the sessions
	// that left so the cache holds one entry per card on screen.
	for sessionID := range d.notifications.wrappedCache {
		if _, live := sessions[sessionID]; !live {
			delete(d.notifications.wrappedCache, sessionID)
		}
	}
}

// wrappedNotificationText wraps text to width, reusing the session's last
// layout when neither its text nor the width changed. Scrolling and
// redraws therefore never re-wrap a card whose words stayed put.
func (d *DashboardState) wrappedNotificationText(sessionID, text string, width int) wrappedTextEntry {
	pane := &d.notifications
	if pane.wrappedCache == nil {
		pane.wrappedCache = map[string]wrappedTextEntry{}
	}
	if entry, ok := pane.wrappedCache[sessionID]; ok && entry.text == text && entry.width == width {
		return entry
	}
	logical := strings.Split(text, "\n")
	parts := make([]chat.SelectableText, 0, len(logical))
	hashes := make([]uint64, 0, len(logical))
	rows := 0
	for _, line := range logical {
		part := chat.NewSelectableText(line, width)
		rows += len(part.Rows())
		parts = append(parts, part)
		hashes = append(hashes, priorityTextHash(line))
	}
	entry := wrappedTextEntry{text: text, width: width, logical: logical, parts: parts, hashes: hashes, rows: rows}
	pane.wrappedCache[sessionID] = entry
	return entry
}

func (d *DashboardState) canNavigateNotification(command CommandId) bool {
	entries := d.notificationEntries()
	if len(entries) == 0 || entries[0].published == nil {
		return false
	}
	_, ok := d.notificationItemInDirection(&entries[0], command)
	return ok
}

func (d *DashboardState) retainedNotificationItem(entry *NotificationEntry) (int, bool) {
	stored, ok := d.notifications.items[entry.sessionID]
	if !ok || entry.published == nil {
		return 0, false
	}
	return entry.retainedItemIndex(&stored.card, stored.index)
}

func (d *DashboardState) selectedNotificationItem(entry *NotificationEntry) int {
	// On the Decisions tab an elicitation card shows only its elicitation
	// item, never earlier prose stack entries ahead of it.
	if d.PriorityTab() == PriorityTabDecisions && d.entryIsElicitation(entry) &&
		entry.published != nil && entry.published.Form != nil {
		return len(entry.published.Entries)
	}
	if index, ok := d.retainedNotificationItem(entry); ok {
		return index
	}
	return max(entry.itemCount()-1, 0)
}

// showNotificationItem makes index the message the entry's card shows.
func (d *DashboardState) showNotificationItem(entry *NotificationEntry, index int) {
	if d.notifications.items == nil {
		d.notifications.items = map[string]cardItem{}
	}
	d.notifications.items[entry.sessionID] = cardItem{card: entry.identity(), index: index}
}

func (d *DashboardState) notificationItemInDirection(entry *NotificationEntry, command CommandId) (int, bool) {
	if d.PriorityTab() == PriorityTabDecisions && d.entryIsElicitation(entry) {
		return 0, false
	}
	index := d.selectedNotificationItem(entry)
	switch command {
	case CommandIdNotificationPreviousMessage:
		if index > 0 {
			return index - 1, true
		}
	case CommandIdNotificationNextMessage:
		if index+1 < entry.itemCount() {
			return index + 1, true
		}
	default:
	}
	return 0, false
}

// DisplayedNotificationSessionID is the session whose content the displayed
// card needs, including a child form promoted to its parent's row.
func (d *DashboardState) DisplayedNotificationSessionID() (string, bool) {
	entries := d.notificationEntries()
	if !d.ViewingPriority() || len(entries) == 0 {
		return "", false
	}
	return d.notificationDestination(&entries[0]), true
}

// cardFormRequested is whether the card's own form is the item it shows.
// On the Decisions tab an elicitation always shows its form: there the
// visit is to answer it, not to read the stack items ahead of it. On
// Activity the form is shown only while it is the selected item.
func (d *DashboardState) cardFormRequested(entry *NotificationEntry) bool {
	if !d.entryIsElicitation(entry) {
		return false
	}
	if d.PriorityTab() == PriorityTabDecisions {
		return true
	}
	card := entry.published
	return card != nil && d.selectedNotificationItem(entry) == len(card.Entries)
}

func (d *DashboardState) sessionHasPendingElicitationID(sessionID, requestID, inner string) bool {
	if _, pending, ok := d.PendingElicitations(sessionID); ok {
		for index := range pending {
			id := pending[index].ID
			if id == requestID || (inner != "" && id == inner) {
				return true
			}
		}
	}
	return false
}

func (d *DashboardState) sessionHasReviewerQuestion(sessionID, requestID, role, inner string) bool {
	if d.sessionHasPendingElicitationID(sessionID, requestID, "") {
		return true
	}
	return d.sessionReviewerQuestion(sessionID, role, inner) != nil
}

// sessionReviewerQuestion resolves a review projection by its owner and id.
func (d *DashboardState) sessionReviewerQuestion(sessionID, role, inner string) *core.ElicitationRequest {
	for _, review := range d.sessionReviews(sessionID) {
		switch review.Phase.(type) {
		case core.TurnReviewPhaseWritingBrief, core.TurnReviewPhaseRunning:
		default:
			continue
		}
		for _, question := range review.Questions {
			if review.OwnsReviewer(question.Role) && question.Role == role && question.Request.ID == inner && !core.IsPlanReviewID(inner) {
				return &question.Request
			}
		}
	}
	return nil
}

// notificationFormDestination is the session whose chat holds the entry's
// form: the form item's destination, wherever earlier stack items point.
// When a reviewer permission (`review.<role>.<inner>`) is published from
// review metadata with a reviewer holder whose transcript lacks the raw
// request, resolve it to the reviewed parent (the reviewer's subagent parent,
// or the card's own session when unlinked) that projects and answers it.
func (d *DashboardState) notificationFormDestination(entry *NotificationEntry) string {
	if card := entry.published; card != nil && card.Form != nil {
		destination := card.ItemDestination(entry.sessionID, len(card.Entries))
		if role, inner, isReviewer := wiretypes.ParseReviewerQuestionID(card.Form.RequestID); isReviewer &&
			!d.sessionHasPendingElicitationID(destination, card.Form.RequestID, inner) {
			reviewedParent := entry.sessionID
			if relation := d.state.Get().Subagents.GetShared(destination); relation != nil && relation.ParentSessionID != "" {
				reviewedParent = relation.ParentSessionID
			}
			if reviewedParent != destination && d.sessionHasReviewerQuestion(reviewedParent, card.Form.RequestID, role, inner) {
				return reviewedParent
			}
		}
		return destination
	}
	return d.notificationDestination(entry)
}

// notificationFormContentSession: a card requests a warm chat; only that
// chat decides which form it shows. Only the active card asks for one.
func (d *DashboardState) notificationFormContentSession() (string, bool) {
	entries := d.notificationEntries()
	if len(entries) == 0 || !d.cardFormRequested(&entries[0]) {
		return "", false
	}
	return d.notificationFormDestination(&entries[0]), true
}

// ElicitationSubmissions is the dashboard-wide submission tracker shared by
// all warm chats so reviewer permissions submitted through the reviewed parent
// stay closed on the reviewer child's own raw projection (and vice versa).
func (d *DashboardState) ElicitationSubmissions() *chat.ElicitationSubmissions {
	if d.notifications.submissions == nil {
		d.notifications.submissions = chat.NewSharedElicitationSubmissions()
	}
	return d.notifications.submissions
}

// syncSharedElicitationSubmissions binds every warm chat to the dashboard's
// shared tracker and retires acknowledged markers only once every cached
// session, review, notification card, and warm chat projection has dropped
// the request.
func (d *DashboardState) syncSharedElicitationSubmissions(chats map[string]*chat.ActiveChat) {
	shared := d.ElicitationSubmissions()
	liveOwners := make(map[*chat.ChatState]struct{}, len(chats))
	for _, active := range chats {
		if active != nil && active.ChatState != nil {
			liveOwners[active.ChatState] = struct{}{}
		}
	}
	shared.RetainPendingOwners(liveOwners)
	for _, active := range chats {
		if active != nil {
			active.ShareElicitationSubmissions(shared)
		}
	}
	if !shared.HasAnswered() {
		return
	}
	live := map[string]struct{}{}
	if d.notificationCards != nil {
		for sessionID, card := range d.notificationCards.All() {
			if card != nil && card.Form != nil &&
				card.Form.Source == wiretypes.CardFormSourceElicitation &&
				card.Form.RequestID != "" {
				dest := card.ItemDestination(sessionID, len(card.Entries))
				live[chat.CanonicalElicitationKey(dest, card.Form.RequestID)] = struct{}{}
			}
		}
	}
	for sessionID, detail := range *d.sessionDetails.Get() {
		if detail == nil || detail.pendingElicitationsAppliedEventOrdinal == nil {
			continue
		}
		for index := range detail.pendingElicitations {
			live[chat.CanonicalElicitationKey(sessionID, detail.pendingElicitations[index].ID)] = struct{}{}
		}
	}
	for _, reviews := range *d.sessionReviewsField.Get() {
		for index := range reviews {
			review := &reviews[index]
			switch review.Phase.(type) {
			case core.TurnReviewPhaseWritingBrief, core.TurnReviewPhaseRunning:
			default:
				continue
			}
			for _, question := range review.Questions {
				if review.OwnsReviewer(question.Role) && !core.IsPlanReviewID(question.Request.ID) {
					live[question.Role+":"+question.Request.ID] = struct{}{}
				}
			}
		}
	}
	for _, active := range chats {
		if active != nil {
			active.AppendPendingElicitationCanonicalKeys(live)
		}
	}
	shared.PruneAnswered(live)
}

// NotificationFormSession is the session whose form the Priority deck draws
// inline. Nothing is drawn while a conversation is the main viewport.
func (d *DashboardState) NotificationFormSession() (string, bool) {
	if !d.ViewingPriority() {
		return "", false
	}
	return d.notificationFormContentSession()
}

func (d *DashboardState) notificationPresentationChanged() bool {
	rendered := d.notifications.renderedPresentation
	current := notificationPresentation{
		selectionRevision: d.notifications.selectionRevision,
		shown:             d.ViewingPriority(),
	}
	if entries := d.notificationEntries(); len(entries) > 0 {
		current.sessionID, current.decisionID, current.episodeID = entries[0].sessionID, entries[0].decisionID(), entries[0].key().episodeID
	}
	return rendered == nil || *rendered != current
}

// ReportChatAttachmentResult: a notification-only attach reports in its
// card; a requested conversation's open keeps its shared opening/retry
// feedback. A nil errorText is a successful attach.
func (d *DashboardState) ReportChatAttachmentResult(session string, errorText *string, conversationOpening bool) {
	d.SetNotificationFormError(session, errorText)
	if conversationOpening {
		if errorText != nil {
			d.ReportOpenFailure(session, *errorText)
		} else {
			d.ClearNotice()
		}
	}
}

func (d *DashboardState) SetNotificationFormError(session string, errorText *string) {
	if errorText != nil {
		if d.notifications.formErrors == nil {
			d.notifications.formErrors = map[string]string{}
		}
		d.notifications.formErrors[session] = *errorText
	} else {
		delete(d.notifications.formErrors, session)
	}
}

// NotificationInputNeedsFrame: input batching refreshes newly selected form
// content before any next event.
func (d *DashboardState) NotificationInputNeedsFrame() bool {
	_, form := d.NotificationFormSession()
	return form && (d.notificationPresentationChanged() || d.priorityScrollUnseen())
}

func (d *DashboardState) NotificationFormOwnsKeyboard() bool {
	if d.focus != FocusNotifications || d.notifications.formArea == nil {
		return false
	}
	session, ok := d.NotificationFormSession()
	return ok && d.ChatInputAvailable(session)
}

// ConversationPointerSession: pointer capture remains with its owning
// conversation across sessions.
func (d *DashboardState) ConversationPointerSession(chats map[string]*chat.ActiveChat) (string, bool) {
	for _, entry := range d.PaneSessions() {
		session := entry.SessionID
		if !d.ChatInputAvailable(session) {
			continue
		}
		if active, ok := chats[session]; ok && active.ConversationPointerCaptured() {
			return session, true
		}
	}
	return "", false
}

// AbsorbsLiveFormBurstClick decides once at left press whether the live dialog's
// burst rule takes the pointer gesture, then keeps that decision through its
// drag and release. A press that was not absorbed never lets a later probe
// absorb its release; dashboard pointer capture is checked before the guard.
func (d *DashboardState) AbsorbsLiveFormBurstClick(chats map[string]*chat.ActiveChat, mouse tea.MouseMsg) bool {
	at := mouse.Mouse()
	switch mouse.(type) {
	case tea.MouseClickMsg:
		if at.Button != tea.MouseLeft {
			return false
		}
		absorbed := d.liveFormBurstAbsorbsPress(chats, at.X, at.Y)
		d.notifications.formBurstPress = liveFormBurstPress{active: true, absorbed: absorbed}
		return absorbed
	case tea.MouseMotionMsg:
		if !d.notifications.formBurstPress.active {
			return false
		}
		return d.notifications.formBurstPress.absorbed
	case tea.MouseReleaseMsg:
		if at.Button != tea.MouseLeft || !d.notifications.formBurstPress.active {
			return false
		}
		absorbed := d.notifications.formBurstPress.absorbed
		d.notifications.formBurstPress = liveFormBurstPress{}
		return absorbed
	default:
		return false
	}
}

func (d *DashboardState) liveFormBurstAbsorbsPress(chats map[string]*chat.ActiveChat, x, y int) bool {
	if d.ModalOpen() || !d.ViewingPriority() || d.ComponentPointerCaptured() {
		return false
	}
	if _, captured := d.ConversationPointerSession(chats); captured {
		return false
	}
	session, ok := d.NotificationFormSession()
	if !ok || !d.ChatInputAvailable(session) {
		return false
	}
	active := chats[session]
	if active == nil || !active.HasLiveComposer() {
		return false
	}
	if _, captured := active.ElicitationPointerSurface(); captured {
		return false
	}
	return active.AbsorbsLiveFormBurstClick(x, y, time.Now())
}

// NotificationFormMouseOwnership reports (owned, true) when this
// presentation decides the pointer, and ok false (Rust's None) when it does
// not. owned false is message/chrome in this presentation: another
// conversation's geometry must not claim text that is drawn here.
func (d *DashboardState) NotificationFormMouseOwnership(chats map[string]*chat.ActiveChat, mouse tea.MouseMsg) (owned bool, ok bool) {
	if d.ModalOpen() || d.ComponentPointerCaptured() {
		return false, false
	}
	if _, captured := d.ConversationPointerSession(chats); captured {
		return false, false
	}
	area := d.notifications.formArea
	session, form := d.NotificationFormSession()
	if !form {
		return false, false
	}
	active, found := chats[session]
	if !found || !active.HasElicitation() {
		return false, false
	}
	if surface, captured := active.ElicitationPointerSurface(); captured {
		return surface == chat.ElicitationSurfaceNotification, surface == chat.ElicitationSurfaceNotification
	}
	position := mouse.Mouse()
	if area == nil || !rectContains(*area, position.X, position.Y) {
		return false, false
	}

	// A notch the form cannot scroll belongs to the stream behind it.
	if wheel, isWheel := mouse.(tea.MouseWheelMsg); isWheel {
		return active.ElicitationHandlesWheelIn(chat.ElicitationSurfaceNotification, wheel), true
	}
	return active.ElicitationComponentHandlesMouseIn(chat.ElicitationSurfaceNotification, position), true
}

// HandleNotificationFormEvent applies notification input to the owning
// chat's ordinary event dispatcher; ok false is Rust's None.
func (d *DashboardState) HandleNotificationFormEvent(
	chats map[string]*chat.ActiveChat,
	event tea.Msg,
) (chat.EventResult[chat.ChatEventOutcome], bool) {
	var none chat.EventResult[chat.ChatEventOutcome]
	_, mouse := event.(tea.MouseMsg)
	if d.ModalOpen() {
		return none, false
	}
	session, form := d.NotificationFormSession()
	if !form {
		return none, false
	}
	if !d.ChatInputAvailable(session) {
		if active, ok := chats[session]; ok {
			active.CancelComponentPointer()
		}
		return none, false
	}
	active, ok := chats[session]
	if !ok {
		return none, false
	}
	// The live composer owns input, exactly as for the conversation pane:
	// a parked composer's replacement attach would lose any result started
	// here.
	if !active.HasLiveComposer() {
		active.CancelComponentPointer()
		return none, false
	}
	if !active.HasElicitation() {
		return none, false
	}

	if mouse && d.ComponentPointerCaptured() {
		return none, false
	}
	if mouse {
		if _, captured := d.ConversationPointerSession(chats); captured {
			return none, false
		}
	}
	var routed bool
	if surface, captured := active.ElicitationPointerSurface(); mouse && captured {
		routed = surface == chat.ElicitationSurfaceNotification
	} else {
		routed = d.notificationFormHandlesEvent(event)
		// A wheel notch the form cannot scroll goes on to scroll the stream.
		if wheel, isWheel := event.(tea.MouseWheelMsg); routed && isWheel {
			routed = active.ElicitationHandlesWheelIn(chat.ElicitationSurfaceNotification, wheel)
		}
	}
	if !routed {
		return none, false
	}
	return active.HandleElicitationEvent(event), true
}

// notificationFormHandlesEvent routes only the form body here; the host
// still owns card buttons and menus.
func (d *DashboardState) notificationFormHandlesEvent(event tea.Msg) bool {
	// A scroll no frame has drawn yet may have moved the form out of sight:
	// input does not reach what the person has not seen.
	if d.ModalOpen() || d.notifications.formArea == nil || d.priorityScrollUnseen() {
		return false
	}
	switch event := event.(type) {
	case tea.MouseMsg:
		position := event.Mouse()
		inside := rectContains(*d.notifications.formArea, position.X, position.Y)
		if click, ok := event.(tea.MouseClickMsg); inside && ok && click.Button == tea.MouseLeft {
			d.beginPointerPress()
			d.focus = FocusNotifications
		}
		return inside
	case tea.KeyMsg:
		if command, ok := paneCommandForKey(tea.KeyPressMsg(event.Key()), FocusNotifications); ok {
			switch command {
			case CommandIdNotificationOpen,
				CommandIdNotificationClear,
				CommandIdNotificationSkip,
				CommandIdNotificationIgnoreSession,
				CommandIdNotificationPreviousMessage,
				CommandIdNotificationNextMessage,
				CommandIdPriorityPreviousCard,
				CommandIdPriorityNextCard,
				CommandIdPriorityFilter:
				return false
			default:
			}
		}
		return d.focus == FocusNotifications
	case tea.PasteMsg:
		return d.focus == FocusNotifications
	}
	return false
}

// DisplayedNotificationParentID keeps the existing child-family runtime
// subscription while its approval is displayed, even when the family is
// outside the active workspace.
func (d *DashboardState) DisplayedNotificationParentID() (string, bool) {
	entries := d.notificationEntries()
	if !d.ViewingPriority() || len(entries) == 0 {
		return "", false
	}
	entry := &entries[0]
	if d.notificationDestination(entry) == entry.sessionID {
		return "", false
	}
	return entry.sessionID, true
}

// WantedSummarySessions is the one owner for the existing background
// summary-hydration selection: session id to its viewed-through ordinal.
func (d *DashboardState) WantedSummarySessions() map[string]uint64 {
	panes := map[string]struct{}{}
	for _, entry := range d.PaneSessions() {
		panes[entry.SessionID] = struct{}{}
	}
	state := d.state.Get()
	activeWorkspace, hasWorkspace := d.ActiveWorkspaceID()
	subagentParent, hasSubagentParent := d.SubagentParentID()
	wanted := map[string]uint64{}
	for session := range state.Sessions.Values() {
		if d.IsNativeAgent(session.ID) {
			continue
		}
		_, shown := panes[session.ID]
		inWorkspace := hasWorkspace && session.WorkspaceID == activeWorkspace && session.State.IsActive()
		child := state.Subagents.GetShared(session.ID)
		inFamily := child != nil && hasSubagentParent && child.ParentSessionID == subagentParent
		if shown || inWorkspace || inFamily {
			wanted[session.ID] = session.ViewedThroughEventOrdinal
		}
	}
	if session, ok := d.DisplayedNotificationSessionID(); ok {
		var viewed uint64
		if record := state.Sessions.GetShared(session); record != nil {
			viewed = record.ViewedThroughEventOrdinal
		}
		wanted[session] = viewed
	}
	return wanted
}

func (d *DashboardState) loadedNotificationText(sessionID, stableID string) (string, bool) {
	detail := (*d.sessionDetails.Get())[sessionID]
	if detail == nil {
		return "", false
	}
	return detail.projection.agentMessageText(stableID)
}

// notificationReadRequest is the read that would bring the entry's message,
// or nil when it is already here: in the session's projection, read before, or
// not read from anywhere.
func (d *DashboardState) notificationReadRequest(entry *NotificationEntry) *NotificationReadRequest {
	if entry.decision != nil {
		return nil
	}
	var sessionID string
	var source NotificationReadSource
	if card := entry.published; card != nil {
		index := d.selectedNotificationItem(entry)
		if index >= len(card.Entries) {
			return nil
		}
		source = notificationItemSource(&card.Entries[index])
		sessionID = entry.sessionID
	} else {
		legacy := d.legacyQuestionSource(entry)
		if legacy == nil {
			return nil
		}
		sessionID, source = legacy.sessionID, legacy.source
	}
	if item, ok := source.(NotificationReadSourceItem); ok {
		if _, loaded := d.loadedNotificationText(sessionID, item.Value); loaded {
			return nil
		}
	}
	if read, done := d.notifications.messages[messageKey(sessionID, source)]; done &&
		(read.text != nil || read.revision == d.notifications.selectionRevision) {
		return nil
	}
	return &NotificationReadRequest{
		SessionID:         sessionID,
		Source:            source,
		SelectionRevision: d.notifications.selectionRevision,
	}
}

// legacyMessageSource is where a served question with no published card is
// read from.
type legacyMessageSource struct {
	sessionID string
	source    NotificationReadSource
}

// legacyQuestionSource is the message of a prose question that has no
// published card, or nil when the entry has none to read.
func (d *DashboardState) legacyQuestionSource(entry *NotificationEntry) *legacyMessageSource {
	if entry.decision != nil || entry.published != nil || entry.level != AttentionLevelWaiting {
		return nil
	}
	sessionID := d.notificationDestination(entry)
	detail := (*d.sessionDetails.Get())[sessionID]
	if detail == nil || len(detail.pendingElicitations) > 0 || detail.questionMessage == nil {
		return nil
	}
	return &legacyMessageSource{sessionID: sessionID, source: NotificationReadSourceItem{Value: *detail.questionMessage}}
}

// notificationItemSource is where a published item's message is read from:
// the located message, or else the transcript through its completion.
func notificationItemSource(item *core.NotificationStackEntry) NotificationReadSource {
	if found, ok := item.Message.(core.EntryMessageFound); ok {
		return NotificationReadSourceItem{Value: found.Value}
	}
	return NotificationReadSourceThrough{Value: item.CompletedOrdinal}
}

// WantedNotificationMessage is the message to read next: the active card's,
// else the first of the other cards whose message is not here yet, so every
// card in the stream fills in. One read runs at a time.
func (d *DashboardState) WantedNotificationMessage() *NotificationReadRequest {
	if !d.ViewingPriority() {
		return nil
	}
	deck := d.priorityDeck()
	if len(deck) == 0 {
		d.syncNotificationSelection(nil)
		return nil
	}
	active := d.priorityActiveIndex(deck)
	if d.notifications.priority.current().collapsed {
		d.syncNotificationSelection(nil)
	} else {
		d.syncNotificationSelection(&deck[active])
	}
	// What a card remembers outlives a visit to the other tab, which lists
	// only some of the cards: it is kept for every card that can be shown.
	every := d.displayableNotificationEntries()
	d.refreshNotificationItems(every)
	d.pruneNotificationMessages(every)
	// Load outward from the active card, a card above it before the one
	// below at each distance: the cards nearest it are the ones the window
	// shows, whichever end of the stream it opened at.
	for distance := range len(deck) {
		for _, index := range [2]int{active - distance, active + distance} {
			if index < 0 || index >= len(deck) || (distance == 0 && index != active) {
				continue
			}
			if request := d.notificationReadRequest(&deck[index]); request != nil {
				return request
			}
			if distance == 0 {
				break
			}
		}
	}
	return nil
}

// pruneNotificationMessages forgets the messages of cards that left.
func (d *DashboardState) pruneNotificationMessages(deck []NotificationEntry) {
	if len(d.notifications.messages) == 0 {
		return
	}
	live := map[notificationMessageKey]struct{}{}
	for index := range deck {
		entry := &deck[index]
		if card := entry.published; card != nil {
			for item := range card.Entries {
				live[messageKey(entry.sessionID, notificationItemSource(&card.Entries[item]))] = struct{}{}
			}
		} else if request := d.legacyQuestionSource(entry); request != nil {
			live[messageKey(request.sessionID, request.source)] = struct{}{}
		}
	}
	maps.DeleteFunc(d.notifications.messages, func(key notificationMessageKey, _ notificationMessage) bool {
		_, kept := live[key]
		return !kept
	})
}

func (d *DashboardState) SyncNotificationMessageRead(wanted *NotificationReadRequest, loading bool) {
	if wanted == nil {
		d.notifications.messageRead = nil
		return
	}
	if read := d.notifications.messageRead; read == nil || read.request.Compare(*wanted) != 0 {
		d.notifications.messageRead = &NotificationMessageRead{
			request: *wanted,
			status:  TranscriptHydrationUnavailable,
		}
	}
	read := d.notifications.messageRead
	if loading {
		read.status = TranscriptHydrationLoading
	} else if read.status == TranscriptHydrationLoading {
		read.status = TranscriptHydrationUnavailable
	}
}

func (d *DashboardState) NotificationMessageReadFinished(request *NotificationReadRequest, text *string) bool {
	if wanted := d.WantedNotificationMessage(); wanted == nil || wanted.Compare(*request) != 0 {
		return false
	}
	if read := d.notifications.messageRead; read != nil && read.request.Compare(*request) == 0 {
		read.status = TranscriptHydrationReady
		read.text = text
		if d.notifications.messages == nil {
			d.notifications.messages = map[notificationMessageKey]notificationMessage{}
		}
		d.notifications.messages[messageKey(request.SessionID, request.Source)] = notificationMessage{
			text:     text,
			revision: request.SelectionRevision,
		}
		return true
	}
	return false
}

func (d *DashboardState) selectedNotificationText(entry *NotificationEntry) string {
	if entry.decision != nil {
		return ""
	}
	if entry.workComplete != nil {
		if detail := (*d.sessionDetails.Get())[entry.sessionID]; detail != nil && detail.lastAgentMessage != nil && *detail.lastAgentMessage != "" {
			return l10n.T("Agent has finished its work") + "\n\n" + *detail.lastAgentMessage
		}
		return l10n.T("Agent has finished its work")
	}
	if entry.published == nil {
		return d.notificationCardText(entry.sessionID, entry.level)
	}
	return d.notificationItemText(entry.sessionID, entry.published, d.selectedNotificationItem(entry))
}

func (d *DashboardState) notificationItemText(session string, card *wiretypes.NotificationCard, index int) string {
	destination := card.ItemDestination(session, index)
	if index >= len(card.Entries) {
		if card.Form != nil {
			return card.Form.Message
		}
		if label, ok := wiretypes.CombinedActivityLabel(sessionsReviewViews(d.sessionReviews(destination))); ok {
			return label
		}
		return core.NotificationMessagePlaceholder(card.Badge)
	}
	item := &card.Entries[index]
	if found, ok := item.Message.(core.EntryMessageFound); ok {
		if text, loaded := d.loadedNotificationText(destination, found.Value); loaded {
			return text
		}
	}
	source := notificationItemSource(item)
	if read, done := d.notifications.messages[messageKey(destination, source)]; done && read.text != nil {
		return *read.text
	}
	read := d.notifications.messageRead
	if read != nil && (read.request.SessionID != destination || CompareNotificationReadSource(read.request.Source, source) != 0) {
		read = nil
	}
	if read != nil && read.status == TranscriptHydrationLoading {
		return l10n.T("loading…")
	}
	if read != nil && read.text != nil {
		return *read.text
	}
	if _, ok := source.(NotificationReadSourceItem); ok {
		return l10n.T("message not available")
	}
	return core.NotificationMessagePlaceholder(item.Kind)
}

func (d *DashboardState) notificationGesture(command CommandId) *NotificationGesture {
	entries := d.notificationEntries()
	if len(entries) == 0 {
		return nil
	}
	gesture := d.gestureForNotification(&entries[0], command)
	return &gesture
}

func (d *DashboardState) gestureForNotification(entry *NotificationEntry, command CommandId) NotificationGesture {
	sessionID := d.notificationDestination(entry)
	var text string
	var restoreText *string
	if reply, ok := d.existingReply(entry, sessionID); ok && entry.allowsQuickReply() {
		text = reply.editor.SingleLinePromptText()
		if command == CommandIdNotificationRestore {
			if candidate, ok := reply.restoreCandidate(); ok {
				restoreText = &candidate
			}
		}
	}
	return NotificationGesture{
		command:           command,
		identity:          entry.identity(),
		selectionRevision: d.notifications.selectionRevision,
		sessionID:         sessionID,
		text:              text,
		restoreText:       restoreText,
	}
}

// control is the surface control the gesture was taken from.
func (g *NotificationGesture) control() SurfaceControlNotification {
	return SurfaceControlNotification{
		Command:    g.command,
		SessionID:  g.identity.action.SessionID,
		DecisionID: g.identity.decisionID,
		EpisodeID:  g.identity.episodeID(),
	}
}

// activateCardGesture runs a click on a button of one card in the stream. The
// card takes the keyboard, so what the button does is done to the card the
// person clicked. The gesture carries the card as it was when the button was
// pressed, so a card that was republished or resolved meanwhile is still the
// one the click names; the daemon refuses what is no longer current.
func (d *DashboardState) activateCardGesture(gesture NotificationGesture) DashboardAction {
	if d.focusPriorityCard(priorityCardKey{sessionID: gesture.identity.action.SessionID, decisionID: gesture.identity.decisionID, episodeID: gesture.identity.episodeID()}) {
		d.focus = FocusNotifications
	}
	return d.activateNotification(gesture)
}

func (d *DashboardState) activateNotification(gesture NotificationGesture) DashboardAction {
	command := gesture.command
	switch command {
	case CommandIdNotificationDefault, CommandIdNotificationSend, CommandIdNotificationClear,
		CommandIdNotificationSkip, CommandIdNotificationIgnoreSession:
		// Never submit a card the person scrolled away from and has not seen
		// since: bring it back into view first.
		if d.priorityScrollUnseen() {
			d.notifications.priority.current().reveal = true
			return DashboardActionNone{}
		}
	default:
	}
	identity := gesture.identity
	sessionID := gesture.sessionID
	text := gesture.text
	card := identity.action
	if gesture.restoreText != nil {
		restore := *gesture.restoreText
		reply := d.replyMut(identity, sessionID)
		// The gesture carries the captured recovery. Preserve the current
		// draft too, including any edits made after this button was drawn.
		previous := reply.editor.SetSingleLinePromptText(restore)
		reply.keepUnsent(previous, nil)
		// Rotate the restored entry to the back so repeated restoration
		// reaches every retained reply, rather than alternating two drafts.
		if index := slices.IndexFunc(reply.recoverable, func(unsent RecoverableReply) bool {
			return unsent.text == restore
		}); index >= 0 {
			restored := reply.recoverable[index]
			reply.recoverable = append(slices.Delete(reply.recoverable, index, index+1), restored)
		}
		return DashboardActionNone{}
	}
	blank := strings.TrimSpace(text) == ""
	if identity.decisionID != "" {
		if action, handled := d.activateDecision(gesture, blank); handled {
			return action
		}
	}
	switch {
	case command == CommandIdNotificationSuspend:
		return d.beginSuspendSession(card.SessionID)
	case command == CommandIdNotificationResume:
		return d.BeginResumeFor(sessionID)
	case command == CommandIdNotificationOpen || (command == CommandIdNotificationDefault && blank):
		action := d.focusSessionFromCPUReport(sessionID)
		if !d.ViewingPriority() {
			d.focus = FocusPrompt
		}
		return action
	case command == CommandIdNotificationRestore:
		return DashboardActionNone{}
	case command == CommandIdNotificationSend || command == CommandIdNotificationDefault:
		if blank || slices.ContainsFunc(d.quickReplyMut(sessionID).pending, func(pending ReplySubmission) bool {
			return pending.text == text
		}) {
			return DashboardActionNone{}
		}
		commandID, err := client.NewCommandID("notification-reply")
		if err != nil {
			message := l10n.F("Could not send reply: %v", err)
			d.quickReplyMut(sessionID).keepUnsent(text, &message)
			d.revealNotificationReplyError(sessionID)
			return DashboardActionNone{}
		}
		reply := d.quickReplyMut(sessionID)
		reply.pending = append(reply.pending, ReplySubmission{
			card:      identity,
			commandID: commandID,
			text:      text,
		})
		reply.error = nil
		return DashboardActionNotificationReply{
			Card:      card,
			SessionID: sessionID,
			Prompt: chat.StartupPrompt{
				CommandID: commandID,
				Payload:   chat.PromptPayloadText(text),
			},
		}
	case command == CommandIdNotificationClear:
		target := card.Target
		if target == nil || d.notificationTargetPending(card.SessionID, target) {
			return DashboardActionNone{}
		}
		d.submitNotificationTarget(card.SessionID, target)
		return DashboardActionDismissNotification{
			SessionID: card.SessionID,
			Target:    target,
		}
	case command == CommandIdNotificationSkip && !d.skippable(&identity):
		// Only the Decisions inbox defers cards: Activity keeps the order
		// things happened in.
		return DashboardActionNone{}
	case command == CommandIdNotificationSkip || command == CommandIdNotificationIgnoreSession:
		d.notifications.decisions.qaArmed = false
		if command == CommandIdNotificationSkip {
			// Skipping again sends the card to the back again.
			skipped := d.skipIdentity(&identity)
			d.notifications.skipped = slices.DeleteFunc(d.notifications.skipped, func(previous SkippedCard) bool {
				return skippedCardEqual(previous, skipped)
			})
			d.notifications.skipped = append(d.notifications.skipped, skipped)
		}
		// The card just skipped is behind the rest, and an ignored one is
		// gone, so the stream's head is the next one.
		d.clearPriorityActive()
		if next := d.notificationEntries(); len(next) > 0 {
			d.syncNotificationSelection(&next[0])
		} else {
			d.syncNotificationSelection(nil)
		}
		if command == CommandIdNotificationIgnoreSession {
			return DashboardActionSetSessionNotificationsIgnored{
				SessionID: card.SessionID,
				Ignored:   true,
			}
		}
		return DashboardActionNotificationSkip{Card: card}
	case command == CommandIdNotificationPreviousMessage || command == CommandIdNotificationNextMessage:
		entries := d.notificationEntries()
		if len(entries) > 0 && entries[0].matches(&identity) && gesture.selectionRevision == d.notifications.selectionRevision {
			entry := &entries[0]
			d.syncNotificationSelection(entry)
			if index, ok := d.notificationItemInDirection(entry, command); ok {
				d.showNotificationItem(entry, index)
				d.resetNotificationItem()
				d.notifications.priority.current().reveal = true
			}
		}
		return DashboardActionNone{}
	}
	return DashboardActionNone{}
}

// skippable is whether the Decisions tab defers the card identity names:
// a Decision Card, or a vanilla elicitation beside it.
func (d *DashboardState) skippable(identity *CardIdentity) bool {
	if d.PriorityTab() != PriorityTabDecisions {
		return false
	}
	for _, entry := range d.notificationEntries() {
		if entry.matches(identity) {
			return d.entryIsDecision(&entry)
		}
	}
	return false
}

func (d *DashboardState) notificationSkip() DashboardAction {
	return d.notificationAction(CommandIdNotificationSkip)
}

func (d *DashboardState) notificationClear() DashboardAction {
	return d.notificationAction(CommandIdNotificationClear)
}

func (d *DashboardState) NotificationHasRecoverableReply() bool {
	entries := d.notificationEntries()
	if len(entries) == 0 {
		return false
	}
	reply, ok := d.existingReply(&entries[0], d.notificationDestination(&entries[0]))
	if !ok {
		return false
	}
	_, ok = reply.restoreCandidate()
	return ok
}

// HasNotificationForSession is whether an ordinary card of the session can
// keep an unsent reply: it asks the whole deck, not the tab on screen, so a
// failed reply stays recoverable in its card whichever tab is shown. A
// Decision Card keeps its own note, and a failure has no reply at all.
func (d *DashboardState) HasNotificationForSession(sessionID string) bool {
	for _, entry := range d.priorityEntries(PriorityTabActivity) {
		if entry.decision != nil || !entry.allowsQuickReply() {
			continue
		}
		if card := entry.published; card != nil {
			if (len(card.Entries) > 0 && entry.sessionID == sessionID) ||
				(card.Form != nil && card.ItemDestination(entry.sessionID, len(card.Entries)) == sessionID) {
				return true
			}
		} else if d.notificationDestination(&entry) == sessionID {
			return true
		}
	}
	return false
}

// NotificationSelectionIsCurrent: text copying uses the exact row space
// registered by the last render.
func (d *DashboardState) NotificationSelectionIsCurrent(generation uint64) bool {
	return d.notifications.textGeneration == generation &&
		d.frameSurfaces.Surface(chat.SurfaceIdNotificationText(generation)) != nil
}

// NotificationFormSelectionIsCurrent: the inline form's message is a selection
// surface of its own, current while the frame on screen registered it.
func (d *DashboardState) NotificationFormSelectionIsCurrent(generation uint64) bool {
	return d.notifications.formTextGeneration == generation &&
		d.frameSurfaces.Surface(chat.SurfaceIdNotificationFormText(generation)) != nil
}

func (d *DashboardState) NotificationSelectionText(generation uint64, selection *chat.SelectionRange) (string, bool) {
	pane := &d.notifications
	if snapshot := pane.textSelection; snapshot != nil && snapshot.generation == generation {
		return snapshot.rows.SelectionText(selection), true
	}
	if !d.NotificationSelectionIsCurrent(generation) || pane.textRows == nil {
		return "", false
	}
	return pane.textRows.SelectionText(selection), true
}

func (d *DashboardState) pinPriorityTextSelection(generation uint64, rows *chat.SelectableText) {
	if rows == nil {
		return
	}
	pane := &d.notifications
	if current := pane.textSelection; current != nil && current.generation == generation && current.rows == rows {
		return
	}
	pane.textSelection = &priorityTextSelection{generation: generation, rows: rows}
}

// ClearPriorityTextSelection releases the pinned row space once a copy has
// extracted it.
func (d *DashboardState) ClearPriorityTextSelection(generation uint64) {
	pane := &d.notifications
	if pane.textSelection != nil && pane.textSelection.generation == generation {
		pane.textSelection = nil
	}
}

// AutoscrollNotificationSelection: selection edge scrolling uses the stream's
// scroll offset.
func (d *DashboardState) AutoscrollNotificationSelection(direction int8) {
	d.scrollNotification(int16(direction))
}

// scrollNotification moves the stream by delta rows. The next frame clamps it
// to the stream's end.
func (d *DashboardState) scrollNotification(delta int16) {
	state := d.notifications.priority.current()
	state.scroll = max(state.scroll+int(delta), 0)
	state.reveal, state.revealInput, state.scrollToEnd = false, false, false
	// An explicit scroll moves freely, and until a frame draws it the card the
	// keyboard is on may be out of sight.
	state.anchor, state.scrollPending = nil, true
}

// priorityScrollUnseen is whether the stream was scrolled since the last frame
// drew it, so that the active card may no longer be the one the person sees.
// Nothing has been drawn to compare with before the first frame.
func (d *DashboardState) priorityScrollUnseen() bool {
	rendered := d.notifications.renderedPresentation
	return d.ViewingPriority() && rendered != nil && rendered.shown && d.notifications.priority.current().scrollPending
}

func (d *DashboardState) notificationTargetPending(id string, target core.NotificationDismissal) bool {
	if _, work := target.(core.NotificationDismissalWorkComplete); work {
		detail := (*d.sessionDetails.Get())[id]
		if detail == nil {
			return false
		}
		held, ok := notificationDismissalTarget(detail.workCompleteDismissal)
		return ok && notificationDismissalEqual(held, target)
	}
	return d.notificationDismissalPending(id)
}

func (c *CardIdentity) episodeID() string {
	if w, ok := c.action.Target.(core.NotificationDismissalWorkComplete); ok {
		return w.EpisodeID
	}
	return ""
}
