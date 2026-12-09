// Port of mj-tui/src/notifications_pane.rs.

// The daemon publishes notification cards. This pane owns item selection,
// deferrals, per-session reply editors and their submission feedback.

package tui

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"math"
	"reflect"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// NotificationsPane is the Priority view's card state: the deck's selection
// and filter, deferrals, per-card reply editors and their submission
// feedback. Make one with newNotificationsPane (Rust's Default).
type NotificationsPane struct {
	// priority is the deck's filter, selection and scroll position.
	priority priorityState
	// priorityExpandedArea is where the last frame drew the expanded card;
	// nil when Priority is not on screen. The wheel scrolls the card there
	// and steps through the deck elsewhere in the viewport.
	priorityExpandedArea *uv.Rectangle
	skipped              []SkippedCard
	errors               map[string]string
	gesture              *NotificationGesture
	controls             []NotificationGesture
	messageRead          *NotificationMessageRead
	// replies is keyed by session; iterate it in sorted key order, as
	// Rust's BTreeMap does.
	replies    map[string]*QuickReply
	formErrors map[string]string
	formArea   *uv.Rectangle
	scroll     uint16
	// scrollCard is the last displayed card, used to match the selected
	// item across publications.
	scrollCard           *CardIdentity
	decisions            decisionPaneState
	selectedItem         int
	selectionRevision    uint64
	renderedPresentation *notificationPresentation
	textGeneration       uint64
	textRows             *chat.SelectableText
	formText             *notificationFormText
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
}

// notificationFormText is NotificationsPane.formText's `(text, width)`
// pair: the inline form's message and the width it was laid out at.
type notificationFormText struct {
	text  string
	width int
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

func (SkippedCardPublished) isSkippedCard() {}
func (SkippedCardLegacy) isSkippedCard()    {}
func (SkippedCardDecision) isSkippedCard()  {}

// skippedCardEqual is SkippedCard's derived PartialEq.
func skippedCardEqual(a, b SkippedCard) bool {
	return reflect.DeepEqual(a, b)
}

func (c *CardIdentity) skipIdentity() SkippedCard {
	if c.decisionID != "" {
		return SkippedCardDecision{Value: c.decisionID}
	}
	if c.published != nil {
		return SkippedCardPublished{Value: c.action.SessionID}
	}
	return SkippedCardLegacy{Value: c.action}
}

func (p *NotificationsPane) prunePublishedSkips(contains func(string) bool) {
	p.skipped = slices.DeleteFunc(p.skipped, func(card SkippedCard) bool {
		published, ok := card.(SkippedCardPublished)
		return ok && !contains(published.Value)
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
	decision *core.DecisionCard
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

func (e *NotificationEntry) matchesSkip(skipped SkippedCard) bool {
	switch skipped := skipped.(type) {
	case SkippedCardPublished:
		return e.published != nil && e.sessionID == skipped.Value
	case SkippedCardLegacy:
		return e.published == nil && e.decision == nil &&
			e.sessionID == skipped.Value.SessionID &&
			reflect.DeepEqual(e.target, skipped.Value.Target)
	case SkippedCardDecision:
		return e.decision != nil && e.decision.DecisionID == skipped.Value
	}
	return false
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
	d.recordEventHandled()
	return DashboardActionNone{}
}

func (d *DashboardState) pasteNotificationReply(text string) {
	if _, form := d.NotificationFormSession(); form {
		return
	}
	if entries := d.notificationEntries(); len(entries) > 0 && entries[0].allowsQuickReply() {
		sessionID := d.notificationDestination(&entries[0])
		d.replyMut(entries[0].identity(), sessionID).editor.PasteSingleLinePrompt(text)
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
	d.SetFailureNotice(fmt.Sprintf(
		"Quick reply to %s: %s. %s\nUnsent text:\n%s",
		d.sessionNoticeName(sessionID), errorText, recovery, text,
	))
}

func (d *DashboardState) revealNotificationReplyError(sessionID string) {
	if displayed, ok := d.DisplayedNotificationSessionID(); ok && displayed == sessionID {
		d.notifications.scroll = 0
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
	message := fmt.Sprintf("Could not confirm the reply: %s; checking its status.", errorText)
	reply.error = &message
	text := reply.pending[index].text
	d.revealNotificationReplyError(sessionID)
	d.ReportNotificationReplyFailure(
		sessionID,
		text,
		errorText,
		"Admission is unconfirmed; checking its status. The text is kept in this notice.",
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
	decision  *core.DecisionCard
	id        string
	level     AttentionLevel
	target    core.NotificationDismissal
	published *wiretypes.NotificationCard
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

// priorityCandidates is every card the deck can show, in no particular
// order: the visible Decision Cards, the published cards (or, with no
// published cards, the served questions and updates), and the failed or
// unreachable sessions that have no card of their own.
func (d *DashboardState) priorityCandidates() []priorityCandidate {
	var candidates []priorityCandidate
	cards := *d.decisionCards.Get()
	for index := range cards {
		if d.decisionVisible(&cards[index]) {
			candidates = append(candidates, priorityCandidate{decision: &cards[index], id: cards[index].SessionID})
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
	return candidates
}

// priorityCounts is how many cards wait, and how many of them are Decision
// Cards, counted from the same candidates the deck is built from, without
// describing or sorting any of them.
func (d *DashboardState) priorityCounts() (all, decisions int) {
	for _, candidate := range d.priorityCandidates() {
		all++
		if candidate.decision != nil {
			decisions++
		}
	}
	return all, decisions
}

// displayableNotificationEntries is every displayable card, in no
// particular order.
func (d *DashboardState) displayableNotificationEntries() []NotificationEntry {
	candidates := d.priorityCandidates()
	entries := make([]NotificationEntry, 0, len(candidates))
	for _, candidate := range candidates {
		if candidate.decision != nil {
			entries = append(entries, d.decisionEntry(candidate.decision))
		} else if entry := d.notificationEntry(candidate.id, candidate.level, candidate.target, candidate.published); entry != nil {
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
	// A card is as recent as the newest thing it carries; with none of those
	// stamped, the session's own last activity stands in.
	var recency uint64
	if published != nil {
		recency = uint64(max(published.SinceMs, 0))
		if published.Form != nil {
			recency = max(recency, uint64(max(published.Form.RaisedAtMs, 0)))
		}
		for index := range published.Entries {
			recency = max(recency, uint64(max(published.Entries[index].CompletedAtMs, 0)))
		}
	}
	if recency == 0 {
		detail := (*d.sessionDetails.Get())[id]
		if detail != nil && detail.lastActivityAtMs != nil && *detail.lastActivityAtMs > 0 {
			recency = *detail.lastActivityAtMs
		} else if millis, ok := sessionUpdatedAtEpochMillis(session); ok {
			recency = millis
		}
	}
	return &NotificationEntry{
		sessionID: id,
		level:     level,
		title:     session.ListedTitle(),
		project:   d.state.Get().ProjectIdentitySession(session).ProjectName(d.config.Get()),
		recency:   recency,
		target:    target,
		published: published,
	}
}

func (d *DashboardState) notificationDestination(entry *NotificationEntry) string {
	if entry.decision != nil {
		return entry.sessionID
	}
	if entry.published != nil {
		return entry.published.ItemDestination(entry.sessionID, d.selectedNotificationItem(entry))
	}
	return d.notificationContentSession(entry.sessionID, entry.level)
}

func (d *DashboardState) resetNotificationItem() {
	pane := &d.notifications
	pane.scroll = 0
	pane.textGeneration++
	pane.textRows = nil
	pane.formText = nil
	pane.formArea = nil
	pane.messageRead = nil
	pane.selectionRevision++
}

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
	retained, kept := 0, false
	if entry != nil {
		retained, kept = d.retainedNotificationItem(entry)
		identity := entry.identity()
		d.notifications.scrollCard = &identity
	} else {
		d.notifications.scrollCard = nil
	}
	switch {
	case kept:
		d.notifications.selectedItem = retained
	case entry != nil:
		d.notifications.selectedItem = max(entry.itemCount()-1, 0)
	default:
		d.notifications.selectedItem = 0
	}
	if !kept {
		d.resetNotificationItem()
	}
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
	previous := d.notifications.scrollCard
	if previous == nil {
		return 0, false
	}
	return entry.retainedItemIndex(previous, d.notifications.selectedItem)
}

func (d *DashboardState) selectedNotificationItem(entry *NotificationEntry) int {
	if index, ok := d.retainedNotificationItem(entry); ok {
		return index
	}
	return max(entry.itemCount()-1, 0)
}

func (d *DashboardState) notificationItemInDirection(entry *NotificationEntry, command CommandId) (int, bool) {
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

// notificationFormContentSession: a card requests a warm chat; only that
// chat decides which form it shows.
func (d *DashboardState) notificationFormContentSession() (string, bool) {
	entries := d.notificationEntries()
	if len(entries) == 0 {
		return "", false
	}
	entry := &entries[0]
	card := entry.published
	formSelected := card != nil && card.Form != nil && card.Form.RequiresElicitation() &&
		d.selectedNotificationItem(entry) == len(card.Entries)
	if entry.level != AttentionLevelWaiting || !formSelected {
		return "", false
	}
	return d.notificationDestination(entry), true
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
		current.sessionID, current.decisionID = entries[0].sessionID, entries[0].decisionID()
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
	return form && d.notificationPresentationChanged()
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
	if area == nil {
		return false, false
	}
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
	if rectContains(*area, position.X, position.Y) {
		return active.ElicitationComponentHandlesMouseIn(chat.ElicitationSurfaceNotification, position), true
	}
	return false, false
}

// HandleNotificationFormEvent applies notification input to the owning
// chat's ordinary event dispatcher; ok false is Rust's None.
func (d *DashboardState) HandleNotificationFormEvent(
	chats map[string]*chat.ActiveChat,
	event tea.Msg,
) (chat.EventResult[chat.ChatEventOutcome], bool) {
	var none chat.EventResult[chat.ChatEventOutcome]
	_, mouse := event.(tea.MouseMsg)
	if d.ModalOpen() || (mouse && d.ComponentPointerCaptured()) {
		return none, false
	}
	if mouse {
		if _, captured := d.ConversationPointerSession(chats); captured {
			return none, false
		}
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
	var routed bool
	if surface, captured := active.ElicitationPointerSurface(); mouse && captured {
		routed = surface == chat.ElicitationSurfaceNotification
	} else {
		routed = d.notificationFormHandlesEvent(event)
	}
	if !routed {
		return none, false
	}
	return active.HandleElicitationEvent(event), true
}

// notificationFormHandlesEvent routes only the form body here; the host
// still owns card buttons and menus.
func (d *DashboardState) notificationFormHandlesEvent(event tea.Msg) bool {
	if d.ModalOpen() || d.notifications.formArea == nil {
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
		if entry.level != AttentionLevelWaiting {
			return nil
		}
		sessionID = d.notificationDestination(entry)
		detail := (*d.sessionDetails.Get())[sessionID]
		if detail == nil || len(detail.pendingElicitations) > 0 || detail.questionMessage == nil {
			return nil
		}
		source = NotificationReadSourceItem{Value: *detail.questionMessage}
	}
	if item, ok := source.(NotificationReadSourceItem); ok {
		if _, loaded := d.loadedNotificationText(sessionID, item.Value); loaded {
			return nil
		}
	}
	return &NotificationReadRequest{
		SessionID:         sessionID,
		Source:            source,
		SelectionRevision: d.notifications.selectionRevision,
	}
}

// notificationItemSource is where a published item's message is read from:
// the located message, or else the transcript through its completion.
func notificationItemSource(item *core.NotificationStackEntry) NotificationReadSource {
	if found, ok := item.Message.(core.EntryMessageFound); ok {
		return NotificationReadSourceItem{Value: found.Value}
	}
	return NotificationReadSourceThrough{Value: item.CompletedOrdinal}
}

func (d *DashboardState) WantedNotificationMessage() *NotificationReadRequest {
	if !d.ViewingPriority() {
		return nil
	}
	entries := d.notificationEntries()
	if len(entries) == 0 {
		d.syncNotificationSelection(nil)
		return nil
	}
	d.syncNotificationSelection(&entries[0])
	return d.notificationReadRequest(&entries[0])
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
		return true
	}
	return false
}

func (d *DashboardState) selectedNotificationText(entry *NotificationEntry) string {
	if entry.decision != nil {
		return ""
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
	read := d.notifications.messageRead
	if read != nil && (read.request.SessionID != destination || CompareNotificationReadSource(read.request.Source, source) != 0) {
		read = nil
	}
	if read != nil && read.status == TranscriptHydrationLoading {
		return "loading…"
	}
	if read != nil && read.text != nil {
		return *read.text
	}
	if _, ok := source.(NotificationReadSourceItem); ok {
		return "message not available"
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

func (d *DashboardState) activateNotification(gesture NotificationGesture) DashboardAction {
	command := gesture.command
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
			message := fmt.Sprintf("Could not send reply: %v", err)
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
		if target == nil || d.notificationDismissalPending(card.SessionID) {
			return DashboardActionNone{}
		}
		d.submitNotificationTarget(card.SessionID, target)
		return DashboardActionDismissNotification{
			SessionID: card.SessionID,
			Target:    target,
		}
	case command == CommandIdNotificationSkip || command == CommandIdNotificationIgnoreSession:
		d.notifications.decisions.qaArmed = false
		// Deferrals follow the whole deck, not the filtered view: skipping a
		// decision under Decisions only must not forget a skipped
		// notification the filter is hiding.
		entries := d.priorityEntries(PriorityFilterAll)
		skipped := identity.skipIdentity()
		d.notifications.skipped = slices.DeleteFunc(d.notifications.skipped, func(previous SkippedCard) bool {
			return skippedCardEqual(previous, skipped) || !slices.ContainsFunc(entries, func(entry NotificationEntry) bool {
				return entry.matchesSkip(previous)
			})
		})
		_, published := skipped.(SkippedCardPublished)
		if !published || slices.ContainsFunc(entries, func(entry NotificationEntry) bool {
			return entry.matchesSkip(skipped)
		}) {
			d.notifications.skipped = append(d.notifications.skipped, skipped)
		}
		// The card just skipped is behind the rest, so the deck's head is the
		// next one.
		d.clearPriorityPin()
		if next := d.notificationEntries(); len(next) > 0 {
			d.syncNotificationSelection(&next[0])
		} else {
			d.syncNotificationSelection(nil)
		}
		d.notifications.scroll = 0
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
				d.notifications.selectedItem = index
				d.resetNotificationItem()
			}
		}
		return DashboardActionNone{}
	}
	return DashboardActionNone{}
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
// keep an unsent reply: it asks the whole deck, not the filtered view, so a
// failed reply stays recoverable in its card whichever filter is on. A
// Decision Card keeps its own note, and a failure has no reply at all.
func (d *DashboardState) HasNotificationForSession(sessionID string) bool {
	for _, entry := range d.priorityEntries(PriorityFilterAll) {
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

func (d *DashboardState) NotificationSelectionText(generation uint64, selection *chat.SelectionRange) (string, bool) {
	if !d.NotificationSelectionIsCurrent(generation) || d.notifications.textRows == nil {
		return "", false
	}
	return d.notifications.textRows.SelectionText(selection), true
}

// AutoscrollNotificationSelection: selection edge scrolling uses the pane's
// existing scroll offset.
func (d *DashboardState) AutoscrollNotificationSelection(direction int8) {
	d.scrollNotification(int16(direction))
}

func (d *DashboardState) scrollNotification(delta int16) {
	next := int(d.notifications.scroll) + int(delta)
	d.notifications.scroll = uint16(min(max(next, 0), math.MaxUint16))
}

// renderPriorityCard draws the selected card, expanded, into inner: its
// header, message or form, quick reply and buttons. text is the card's
// message; activeChat is the warm chat of the card's session, or nil.
func renderPriorityCard(
	frame *chat.Frame,
	inner uv.Rectangle,
	dashboard *DashboardState,
	entry *NotificationEntry,
	text string,
	activeChat *chat.ActiveChat,
	focused bool,
) {
	pane := &dashboard.notifications
	if inner.Dy() == 0 {
		return
	}
	pane.controls = nil
	now := uint64(max(time.Now().Unix(), 0))
	recencySeconds := entry.recency / 1_000
	age := "age unknown"
	if recencySeconds != 0 {
		var elapsed uint64
		if now > recencySeconds {
			elapsed = now - recencySeconds
		}
		age = fmt.Sprintf("%ds ago", elapsed)
	}
	for _, command := range [...]CommandId{
		CommandIdNotificationOpen,
		CommandIdNotificationSend,
		CommandIdNotificationRestore,
		CommandIdNotificationClear,
		CommandIdNotificationSkip,
		CommandIdNotificationIgnoreSession,
		CommandIdNotificationPreviousMessage,
		CommandIdNotificationNextMessage,
	} {
		pane.controls = append(pane.controls, dashboard.gestureForNotification(entry, command))
	}
	if entry.decision != nil {
		renderDecisionCard(frame, inner, dashboard, entry, focused)
		return
	}
	header := chat.RawLine(fmt.Sprintf("%s %s · %s · %s", entry.marker(), entry.title, entry.project, age))
	headerWidth := renderMessageNavigation(frame, inner, dashboard, entry, focused, header.Width())
	frame.RenderWidget(
		chat.NewParagraph(chat.TextFrom(header)).WithStyle(
			chat.Style{}.Foreground(chat.ThemePalette().Secondary).Add(chat.ModifierBold),
		),
		uv.Rect(inner.Min.X, inner.Min.Y, headerWidth, 1),
	)
	_, formRequested := dashboard.NotificationFormSession()
	formOpen := false
	if activeChat != nil {
		_, formOpen = activeChat.ElicitationHeight(inner.Dx())
	}
	// The form's panel needs its two borders and one interior row inside the
	// card body (the card's header and bottom margin take two rows).
	formFits := max(inner.Dy()-2, 0) >= 3
	inlineForm := formRequested && formOpen && formFits
	sessionID := dashboard.notificationDestination(entry)
	replyError := ""
	// Unsent-reply notes are for a card that can be replied to.
	if reply, ok := pane.replies[sessionID]; ok && entry.allowsQuickReply() {
		var messages []string
		if reply.error != nil {
			messages = append(messages, *reply.error)
		}
		for _, unsent := range reply.recoverable {
			shown := strings.ReplaceAll(unsent.text, "\n", "⏎")
			restore := "Alt+Enter restores; Enter sends restored text"
			if unsent.text == reply.editor.SingleLinePromptText() {
				restore = "Enter sends this text"
			}
			if unsent.error != nil {
				messages = append(messages, fmt.Sprintf("Not sent: %s — %s; %s.", shown, *unsent.error, restore))
			} else {
				messages = append(messages, fmt.Sprintf("Saved draft: %s; %s.", shown, restore))
			}
		}
		replyError = strings.Join(messages, "\n")
	}
	if errorText, ok := pane.errors[entry.sessionID]; ok {
		text = fmt.Sprintf("Could not clear: %s\n%s", errorText, text)
	}
	if replyError != "" {
		text = fmt.Sprintf("%s\n%s", replyError, text)
	}
	if formRequested && !inlineForm {
		if formError, ok := pane.formErrors[sessionID]; ok {
			text = fmt.Sprintf("Could not load form: %s. Use Go to Session to answer it there.\n%s", formError, text)
		} else if activeChat == nil && dashboard.SessionFailed(sessionID) {
			// No attach will run for a failed session, so no attach error
			// will arrive either; say why instead of loading forever.
			reason := dashboard.sessionFailureText(sessionID)
			text = fmt.Sprintf("Could not load form: %s\n%s", reason, text)
		} else if activeChat == nil && dashboard.PaneSessionIsSuspended(sessionID) {
			text = fmt.Sprintf("Could not load form: the session is suspended.\n%s", text)
		} else if formOpen {
			// The question comes first: it is what a cramped card must keep.
			text = fmt.Sprintf("%s\nEnlarge this pane to answer here, or use Go to Session.", text)
		} else if activeChat == nil {
			text = fmt.Sprintf("Loading form…\n%s", text)
		} else {
			text = fmt.Sprintf("Waiting for the session's form update…\n%s", text)
		}
	}
	// Header, top text margin, bottom margin, blank separator, reply and
	// buttons.
	top, reserved := 2, 6
	switch {
	case formRequested:
		top, reserved = 1, 2
	case entry.isFailure():
		// No quick reply row.
		reserved = 4
	}
	body := uv.Rect(inner.Min.X+1, inner.Min.Y+top, max(inner.Dx()-2, 0), max(inner.Dy()-reserved, 0))
	if inlineForm {
		pane.textRows = nil
		if !dashboard.ChatInputAvailable(sessionID) {
			activeChat.CancelComponentPointer()
		}
		surfaces := activeChat.DrawElicitationIn(frame, body, focused && !dashboard.ModalOpen())
		var formText *notificationFormText
		if message, ok := activeChat.ElicitationMessageText(); ok {
			width := 0
			if surface := surfaces.Surface(chat.SurfaceIdElicitationMessage{}); surface != nil {
				width = surface.Rect.Dx()
			}
			formText = &notificationFormText{text: message, width: width}
		}
		sameText := (pane.formText == nil) == (formText == nil) && (formText == nil || *pane.formText == *formText)
		if !sameText {
			pane.textGeneration++
			pane.formText = formText
		}
		// Claim input exactly when HandleNotificationFormEvent accepts it.
		if dashboard.ChatInputAvailable(sessionID) &&
			activeChat.HasLiveComposer() &&
			activeChat.ElicitationInputAvailableIn(chat.ElicitationSurfaceNotification) {
			formArea := body
			pane.formArea = &formArea
		} else {
			pane.formArea = nil
		}
		for _, mapping := range [...]struct{ source, target chat.SurfaceId }{
			{chat.SurfaceIdElicitationMessage{}, chat.SurfaceIdNotificationText(pane.textGeneration)},
			{chat.SurfaceIdModalBody{}, chat.SurfaceIdNotificationFormBody(pane.textGeneration)},
		} {
			if surface := surfaces.Surface(mapping.source); surface != nil {
				copied := *surface
				copied.ID = mapping.target
				dashboard.frameSurfaces.Push(copied)
			}
		}
	} else {
		pane.formText = nil
		if pane.textRows == nil || !pane.textRows.Matches(text, body.Dx()) {
			pane.textGeneration++
			rows := chat.NewSelectableText(text, body.Dx())
			pane.textRows = &rows
		}
		rows := pane.textRows.Rows()
		maxScroll := min(max(len(rows)-body.Dy(), 0), math.MaxUint16)
		pane.scroll = min(pane.scroll, uint16(maxScroll))
		if body.Dy() > 0 {
			frame.RenderWidget(chat.NewParagraph(chat.TextFrom(rows...)).WithScroll(int(pane.scroll), 0), body)
			dashboard.frameSurfaces.Push(chat.SurfaceFrameScrollable(
				chat.SurfaceIdNotificationText(pane.textGeneration),
				body,
				int(pane.scroll),
				len(rows),
			))
		}
	}
	if inner.Dy() < 3 {
		return
	}
	if !formRequested && !entry.isFailure() {
		currentCard := entry.identity()
		reply := dashboard.quickReplyMut(sessionID)
		_, restoring := reply.restoreCandidate()
		var pending *ReplySubmission
		for index := range reply.pending {
			if reply.pending[index].text == reply.editor.SingleLinePromptText() {
				pending = &reply.pending[index]
				break
			}
		}
		var sendLabel string
		switch {
		case pending != nil && !pending.card.equal(&currentCard):
			sendLabel = " Sending earlier reply… "
		case pending != nil:
			sendLabel = " Sending… "
		case len(reply.pending) > 0:
			sendLabel = " Send (reply in flight) "
		default:
			sendLabel = " Send "
		}
		canSend := pending == nil && strings.TrimSpace(reply.editor.SingleLinePromptText()) != ""
		sendWidth := min(chat.RawLine(sendLabel).Width(), inner.Dx())
		replyY := inner.Max.Y - 2
		sendArea := uv.Rect(max(inner.Max.X-sendWidth, 0), replyY, sendWidth, 1)
		const restoreLabel = " Restore unsent "
		restoreWidth := 0
		if restoring {
			restoreWidth = min(chat.RawLine(restoreLabel).Width(), max(sendArea.Min.X-inner.Min.X, 0))
		}
		restoreArea := uv.Rect(max(sendArea.Min.X-restoreWidth, 0), replyY, restoreWidth, 1)
		if restoring && restoreWidth > 0 {
			dashboard.surfaceForm.Register(
				SurfaceControlNotification(CommandIdNotificationRestore),
				chat.ControlKindButton{},
				restoreArea,
				true,
			)
			frame.RenderWidget(
				chat.NewParagraph(chat.RawText(restoreLabel)).WithStyle(chat.Actionable().Patch(chat.Raised())),
				restoreArea,
			)
		}
		frame.RenderWidget(
			chat.NewParagraph(chat.RawText("Quick reply: ")).WithStyle(chat.Muted()),
			uv.Rect(inner.Min.X, replyY, min(13, inner.Dx()), 1),
		)
		input := uv.Rect(
			min(inner.Min.X+13, restoreArea.Min.X),
			replyY,
			max(restoreArea.Min.X-(inner.Min.X+14), 0),
			1,
		)
		inputFocused := focused && !dashboard.ModalOpen()
		dashboard.quickReplyMut(sessionID).editor.DrawSingleLinePrompt(frame, input, inputFocused)
		dashboard.surfaceForm.Register(
			SurfaceControlNotification(CommandIdNotificationSend),
			chat.ControlKindButton{},
			sendArea,
			canSend,
		)
		sendStyle := chat.Muted()
		if canSend {
			sendStyle = chat.Actionable().Patch(chat.Raised())
		}
		frame.RenderWidget(chat.NewParagraph(chat.RawText(sendLabel)).WithStyle(sendStyle), sendArea)
	}
	x := inner.Min.X
	for _, button := range [...]struct {
		id      CommandId
		label   string
		enabled bool
	}{
		{CommandIdNotificationOpen, "Go to Session", true},
		{
			CommandIdNotificationClear,
			"Clear & Next",
			entry.target != nil && !dashboard.notificationDismissalPending(entry.sessionID),
		},
		{CommandIdNotificationSkip, "Skip", true},
		{CommandIdNotificationIgnoreSession, "Ignore Session", true},
	} {
		width := chat.RawLine(button.label).Width() + 2
		if x+width > inner.Max.X {
			break
		}
		rect := uv.Rect(x, inner.Max.Y-1, width, 1)
		dashboard.surfaceForm.Register(SurfaceControlNotification(button.id), chat.ControlKindButton{}, rect, button.enabled)
		style := chat.Muted()
		if button.enabled {
			style = chat.Actionable().Patch(chat.Raised())
		}
		frame.RenderWidget(chat.NewParagraph(chat.RawText(" "+button.label+" ")).WithStyle(style), rect)
		x += width + 1
	}
}

func renderMessageNavigation(
	frame *chat.Frame,
	inner uv.Rectangle,
	dashboard *DashboardState,
	entry *NotificationEntry,
	focused bool,
	headerWidth int,
) int {
	if entry.published == nil || entry.itemCount() == 0 {
		return inner.Dx()
	}
	index := dashboard.selectedNotificationItem(entry)
	position := fmt.Sprintf("%d of %d", index+1, entry.itemCount())
	right := inner.Max.X
	fullLabels := [2]string{" Next Alt+PgDn ", " Previous Alt+PgUp "}
	fullWidth := len(fullLabels[0]) + len(fullLabels[1]) + len(position) + 1
	labels := [2]string{" Next ", " Previous "}
	if focused && inner.Dx() >= headerWidth+fullWidth {
		labels = fullLabels
	}
	// One message has nowhere to go, so the buttons would only be noise.
	var buttons []CommandId
	if entry.itemCount() > 1 {
		buttons = []CommandId{CommandIdNotificationNextMessage, CommandIdNotificationPreviousMessage}
	}
	for index, command := range buttons {
		label := labels[index]
		width := len(label)
		if max(right-inner.Min.X, 0) < width+len(position)+1 {
			continue
		}
		right -= width
		area := uv.Rect(right, inner.Min.Y, width, 1)
		_, enabled := dashboard.notificationItemInDirection(entry, command)
		dashboard.surfaceForm.Register(SurfaceControlNotification(command), chat.ControlKindButton{}, area, enabled)
		style := chat.Muted()
		if enabled {
			style = chat.Actionable().Patch(chat.Raised())
		}
		frame.RenderWidget(chat.NewParagraph(chat.RawText(label)).WithStyle(style), area)
	}
	width := min(len(position), right-inner.Min.X)
	right -= width
	frame.RenderWidget(chat.NewParagraph(chat.RawText(position)).WithStyle(chat.Muted()), uv.Rect(right, inner.Min.Y, width, 1))
	return max(right-inner.Min.X-1, 0)
}
