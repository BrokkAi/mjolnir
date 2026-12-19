// Port of mj-tui/src/notifications_pane.rs.
//
// The daemon projects PriorityDecisions and PriorityActivity. This pane owns
// item selection, local Skip deferrals, Priority action flights, detached
// reply editors, lazy transcript message reads, and submission feedback.

package tui

import (
	"cmp"
	"context"
	"fmt"
	"maps"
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

type priorityActionFlightKey struct {
	incarnation string
	itemID      string
	action      core.PriorityActionKind
}

type priorityActionFlight struct {
	flightID          uint64
	incarnation       string
	request           core.PriorityActionRequest
	settled           bool
	decisionsRevision uint64
	activityRevision  uint64
}

// NotificationsPane is the Priority view's card state: the active tab and
// each tab's active card and scroll, local Skip deferrals, Priority action
// flights, per-scope reply editors and their submission feedback. Make one
// with newNotificationsPane (Rust's Default).
type NotificationsPane struct {
	scrollbar chat.ScrollbarDrag
	// priority is the tabs, and each tab's active card and scroll.
	priority              priorityState
	visiblePriorityEvents []priorityVisibleEvent
	// skipped is the tab-local FIFO of deferred PriorityItem.ID values on
	// Notifications. Never pruned on transient feed omission; cleared on
	// incarnation reset.
	skipped []string
	// errors holds session-level dismissal errors from legacy Sessions-pane
	// failure dismissals.
	errors map[string]string
	// Single-owner flight tracking for /api/v1/priority/action requests.
	nextPriorityFlightID  uint64
	priorityActionFlights map[priorityActionFlightKey]*priorityActionFlight
	priorityActionErrors  map[string]string
	// stickyActivityReplyKey keeps a focused live Activity follow-up editor
	// mounted after its episode closes until blur, card switch, or send.
	stickyActivityReplyKey priorityCardKey
	gesture                *NotificationGesture
	// controls are the gestures of the buttons the last frame drew, on every
	// card in view.
	controls    []NotificationGesture
	messageRead *NotificationMessageRead
	// messages are the messages already read, by where they were read from,
	// so every card in the stream shows its own text and not only the active
	// one. A nil value is a read that found nothing, at the selection
	// revision it ran in.
	messages map[notificationMessageKey]notificationMessage
	// replies stores detached Quick Reply editors: keyed by target session ID
	// for follow-ups, and by PriorityItem.ID for occurrence-scoped native
	// input requests. Iterate in sorted key order.
	replies    map[string]*QuickReply
	formErrors map[string]string
	formArea   *uv.Rectangle
	// formBurstPress is the press-time absorption decision for the current
	// left-button gesture; see AbsorbsLiveFormBurstClick.
	formBurstPress liveFormBurstPress
	// scrollCard is the last active card, used to notice a change of card, and
	// syncedTab the tab it was the active card of.
	scrollCard           *CardIdentity
	syncedTab            PriorityTab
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
	// wrappedCache retains each event's last wrapped layout until it leaves the deck.
	wrappedCache map[priorityCardKey]wrappedTextEntry
	// submissions is the single shared tracker for in-flight and acknowledged
	// elicitation/permission answers across all warm chats in this dashboard.
	submissions *chat.ElicitationSubmissions
}

// wrappedTextEntry is one card text's wrapped rows, grouped by source
// line, with the source line each group wraps.
type wrappedTextEntry struct {
	prefix   string
	theme    core.UiTheme
	ascii    bool
	language l10n.Localizer
	text     string
	width    int
	logical  []string
	parts    []chat.SelectableText
	hashes   []uint64
	rows     int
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
		return notificationMessageKey{sessionID: sessionID, item: source.Value, ordinal: source.Revision}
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
	// Input queued behind a selection change must wait until the frame
	// that draws the new event's form, even within the same session.
	key priorityCardKey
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
		errors:                map[string]string{},
		priorityActionFlights: map[priorityActionFlightKey]*priorityActionFlight{},
		priorityActionErrors:  map[string]string{},
		replies:               map[string]*QuickReply{},
		formErrors:            map[string]string{},
	}
}

// QuickReply is one detached reply editor.
type QuickReply struct {
	// sessionID is the destination session this editor sends prompts to. For
	// native input requests the map key is PriorityItem.ID rather than sessionID.
	sessionID string
	// Like the web draft, an unchanged question keeps its ID through retries.
	askID   string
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

type NotificationReadSourceItem struct {
	Value    string
	Revision uint64
}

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
		item := b.(NotificationReadSourceItem)
		return cmp.Or(strings.Compare(a.Value, item.Value), cmp.Compare(a.Revision, item.Revision))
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

// CardIdentity tracks the active card's immutable identity and message/form
// pointers so selection resets when ID, message ID, ordinal, or revision changes.
type CardIdentity struct {
	key        priorityCardKey
	sessionID  string
	decisionID string
	episodeID  string
	kind       core.PriorityItemKind
	historical bool
	hasMessage bool
	message    core.PriorityMessageRef
	hasForm    bool
	formHolder string
	formReqID  string
	formRaised int64
	formNative bool
}

func (c *CardIdentity) equal(other *CardIdentity) bool {
	return *c == *other
}

type NotificationMessageRead struct {
	request NotificationReadRequest
	status  TranscriptHydration
	text    *string
}

type NotificationGesture struct {
	command             CommandId
	itemID              string
	episodeID           string
	historical          bool
	identity            CardIdentity
	selectionRevision   uint64
	sessionID           string
	text                string
	restoreText         *string
	dismissPriorityItem *string
}

// NotificationEntry is a thin display adapter over an immutable daemon
// core.PriorityItem.
type NotificationEntry struct {
	item     core.PriorityItem
	title    string
	project  string
	decision *core.DecisionCard
}

func (e *NotificationEntry) targetSessionID() string {
	if e.item.TargetSessionID != "" {
		return e.item.TargetSessionID
	}
	return e.item.SessionID
}

func (e *NotificationEntry) decisionID() string {
	if e.item.DecisionID != "" {
		return e.item.DecisionID
	}
	if e.decision != nil {
		return e.decision.DecisionID
	}
	return ""
}

func (e *NotificationEntry) hasReason(reason core.PriorityReason) bool {
	return slices.Contains(e.item.Reasons, reason)
}

func (e *NotificationEntry) isDecisionCard(tab PriorityTab) bool {
	return e != nil && tab == PriorityTabDecisions && e.item.Kind == core.PriorityKindDecision
}

func (e *NotificationEntry) isInteractiveDecision(tab PriorityTab, conversation bool) bool {
	return e != nil && (conversation || tab == PriorityTabDecisions) && e.item.Kind == core.PriorityKindDecision && e.decision != nil
}

func (e *NotificationEntry) isNativePrompt() bool {
	return e != nil && e.item.Kind == core.PriorityKindNative
}

func (e *NotificationEntry) followUpDismissItemID(targetSessionID string) *string {
	if e == nil || e.item.Historical || e.item.Kind != core.PriorityKindFollowUp || targetSessionID != e.item.SessionID {
		return nil
	}
	if _, _, _, ok := core.ParsePriorityFollowUpSubject(e.item.SessionID, e.item.ID); !ok {
		return nil
	}
	id := e.item.ID
	return &id
}

func (e *NotificationEntry) actionCard() NotificationCard {
	return NotificationCard{SessionID: e.item.SessionID}
}

func (e *NotificationEntry) identity() CardIdentity {
	id := CardIdentity{
		key:        e.key(),
		sessionID:  e.item.SessionID,
		decisionID: e.decisionID(),
		episodeID:  e.item.EpisodeID,
		kind:       e.item.Kind,
		historical: e.item.Historical,
	}
	if e.item.Message != nil {
		id.hasMessage = true
		id.message = *e.item.Message
	}
	if e.item.Form != nil {
		id.hasForm = true
		id.formHolder = e.item.Form.Holder
		id.formReqID = e.item.Form.RequestID
		id.formRaised = e.item.Form.RaisedAtMs
		id.formNative = e.item.Form.Native
	}
	return id
}

func (e *NotificationEntry) matches(card *CardIdentity) bool {
	identity := e.identity()
	return identity.equal(card)
}

// --- Single-owner Priority capability predicates ---

func (d *DashboardState) priorityDecisionsHas(itemID string) bool {
	if d.activity.decisions == nil {
		return false
	}
	return slices.ContainsFunc(d.activity.decisions.Items, func(item core.PriorityItem) bool {
		return item.ID == itemID
	})
}

func (d *DashboardState) syncStickyActivityReply(entry *NotificationEntry) {
	if d.PriorityTab() != PriorityTabActivity || d.focus != FocusNotifications || entry == nil || d.notifications.priority.current().collapsed {
		d.notifications.stickyActivityReplyKey = ""
		return
	}
	if entry.item.Actions.QuickReply && entry.item.Kind != core.PriorityKindDecision && !d.cardFormRequested(entry) {
		d.notifications.stickyActivityReplyKey = entry.key()
		return
	}
	if d.notifications.stickyActivityReplyKey != entry.key() {
		d.notifications.stickyActivityReplyKey = ""
	}
}

func (d *DashboardState) stickyActivityReplyActive(entry *NotificationEntry) bool {
	if d.PriorityTab() != PriorityTabActivity || d.focus != FocusNotifications || entry == nil || d.notifications.priority.current().collapsed {
		return false
	}
	if entry.item.Kind == core.PriorityKindDecision || d.cardFormRequested(entry) {
		return false
	}
	return d.notifications.stickyActivityReplyKey != "" && d.notifications.stickyActivityReplyKey == entry.key()
}

func (d *DashboardState) priorityCanQuickReply(entry *NotificationEntry) bool {
	if entry == nil || entry.item.Kind == core.PriorityKindDecision || d.cardFormRequested(entry) {
		return false
	}
	if entry.item.Actions.QuickReply {
		return true
	}
	return d.stickyActivityReplyActive(entry)
}

func (d *DashboardState) priorityCanOpenSession(entry *NotificationEntry) bool {
	return entry != nil && entry.item.Actions.OpenSession
}

func (d *DashboardState) priorityCanOpenInDecisions(entry *NotificationEntry) bool {
	return entry != nil && entry.item.Actions.OpenInDecisions && entry.item.DecisionID != "" &&
		d.priorityDecisionsHas(core.PriorityDecisionItemID(entry.item.DecisionID))
}

func (d *DashboardState) priorityCanDismiss(entry *NotificationEntry) bool {
	if entry == nil || !entry.item.Actions.Dismiss {
		return false
	}
	if entry.item.Kind == core.PriorityKindDecision {
		return entry.isInteractiveDecision(d.PriorityTab(), false) &&
			!entry.decision.IsReviewCheckin() &&
			!d.decisionBlocked(entry.decision)
	}
	return !d.priorityActionPending(entry.item.ID, core.PriorityActionDismiss)
}

func (d *DashboardState) priorityCanSkip(entry *NotificationEntry) bool {
	return entry != nil && entry.item.Actions.Skip
}

func (d *DashboardState) priorityCanIgnoreFollowUps(entry *NotificationEntry) bool {
	return entry != nil && entry.item.Actions.IgnoreFollowUps
}

func (d *DashboardState) priorityCanSuspend(entry *NotificationEntry) bool {
	return entry != nil && entry.item.Actions.Suspend
}

func (d *DashboardState) priorityCanResume(entry *NotificationEntry) bool {
	return entry != nil && entry.item.Kind == core.PriorityKindElicitation &&
		d.PaneSessionIsSuspended(d.notificationFormDestination(entry))
}

// --- Single-owner Priority action flights ---

func (d *DashboardState) priorityActionPending(itemID string, action core.PriorityActionKind) bool {
	if len(d.notifications.priorityActionFlights) == 0 {
		return false
	}
	key := priorityActionFlightKey{incarnation: d.priorityIncarnation(), itemID: itemID, action: action}
	return d.notifications.priorityActionFlights[key] != nil
}

func (d *DashboardState) hasPriorityDismissInFlight() bool {
	for _, flight := range d.notifications.priorityActionFlights {
		if flight.request.Action == core.PriorityActionDismiss && !flight.settled {
			return true
		}
	}
	return false
}

func (d *DashboardState) startPriorityAction(
	item core.PriorityItem,
	action core.PriorityActionKind,
	openSession DashboardAction,
) (DashboardAction, bool) {
	inc := d.priorityIncarnation()
	key := priorityActionFlightKey{incarnation: inc, itemID: item.ID, action: action}
	if d.notifications.priorityActionFlights == nil {
		d.notifications.priorityActionFlights = map[priorityActionFlightKey]*priorityActionFlight{}
	}
	if d.notifications.priorityActionFlights[key] != nil {
		return nil, false
	}
	req := core.PriorityActionRequest{
		SessionID: item.SessionID,
		ItemID:    item.ID,
		Action:    action,
	}
	if action == core.PriorityActionAcknowledgeWork {
		req.EpisodeID = item.EpisodeID
	}
	d.notifications.nextPriorityFlightID++
	flight := &priorityActionFlight{
		flightID:    d.notifications.nextPriorityFlightID,
		incarnation: inc,
		request:     req,
	}
	d.notifications.priorityActionFlights[key] = flight
	delete(d.notifications.priorityActionErrors, item.ID)
	return DashboardActionPriorityAction{
		Incarnation: inc,
		FlightID:    flight.flightID,
		Request:     req,
		OpenSession: openSession,
	}, true
}

// ApplyPriorityActionResult settles one /api/v1/priority/action flight by
// unique flight identity. Stale or superseded completions are ignored.
func (d *DashboardState) ApplyPriorityActionResult(
	incarnation string,
	flightID uint64,
	request core.PriorityActionRequest,
	result core.PriorityActionResult,
	err error,
) bool {
	key := priorityActionFlightKey{incarnation: incarnation, itemID: request.ItemID, action: request.Action}
	flight := d.notifications.priorityActionFlights[key]
	if flight == nil || flight.flightID != flightID {
		return false
	}
	if err != nil {
		delete(d.notifications.priorityActionFlights, key)
		if request.Action == core.PriorityActionAcknowledgeWork {
			d.SetFailureNotice(l10n.F("Could not acknowledge work complete for %s: %s", d.sessionNoticeName(request.SessionID), err.Error()))
		} else {
			if d.notifications.priorityActionErrors == nil {
				d.notifications.priorityActionErrors = map[string]string{}
			}
			d.notifications.priorityActionErrors[request.ItemID] = err.Error()
			d.SetFailureNotice(l10n.F("Could not dismiss notification for %s: %s", d.sessionNoticeName(request.SessionID), err.Error()))
		}
		return true
	}
	if result.Incarnation != "" && flight.incarnation != "" && result.Incarnation != flight.incarnation {
		delete(d.notifications.priorityActionFlights, key)
		return true
	}
	flight.settled = true
	flight.decisionsRevision = result.DecisionsRevision
	flight.activityRevision = result.ActivityRevision
	d.reconcilePriorityActionFlights()
	return true
}

func (d *DashboardState) reconcilePriorityActionFlights() {
	for key, flight := range d.notifications.priorityActionFlights {
		if !flight.settled {
			continue
		}
		decOK := flight.decisionsRevision == 0 ||
			(d.activity.decisions != nil &&
				(flight.incarnation == "" || d.activity.decisions.Incarnation == flight.incarnation) &&
				d.activity.decisions.Revision >= flight.decisionsRevision)
		actOK := flight.activityRevision == 0 ||
			(d.activity.activity != nil &&
				(flight.incarnation == "" || d.activity.activity.Incarnation == flight.incarnation) &&
				d.activity.activity.Revision >= flight.activityRevision)
		if decOK && actOK {
			delete(d.notifications.priorityActionFlights, key)
		}
	}
	if len(d.notifications.priorityActionErrors) > 0 {
		present := map[string]struct{}{}
		for item := range core.PriorityReferences(d.activity.decisions, d.activity.activity) {
			present[item.ID] = struct{}{}
		}
		maps.DeleteFunc(d.notifications.priorityActionErrors, func(id string, _ string) bool {
			_, ok := present[id]
			return !ok
		})
	}
}

// --- Drafts & Quick Reply ---

func (d *DashboardState) quickReplyKey(entry *NotificationEntry) (draftKey, sessionID string) {
	sessionID = d.notificationDestination(entry)
	if entry.isNativePrompt() {
		return entry.item.ID, sessionID
	}
	return sessionID, sessionID
}

func (d *DashboardState) quickReplyMut(draftKey, sessionID string) *QuickReply {
	if reply, ok := d.notifications.replies[draftKey]; ok {
		if sessionID != "" {
			reply.sessionID = sessionID
		}
		return reply
	}
	editor := chat.ChatStateStandby(sessionID, d.config.Get(), chat.SessionHeaderIdentity{}, d.notices)
	editor.SetPromptHistoryProject(d.sessionBundleID(sessionID))
	editor.RequestSessionHistory()
	reply := &QuickReply{sessionID: sessionID, editor: editor}
	if d.notifications.replies == nil {
		d.notifications.replies = map[string]*QuickReply{}
	}
	d.notifications.replies[draftKey] = reply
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

// Decision cards have a single draft, locked while the daemon acknowledges
// it. Ordinary notifications can still queue replies and restore failed ones.
func (d *DashboardState) canEditNotificationReply(entry *NotificationEntry) bool {
	if entry == nil {
		return false
	}
	if entry.isInteractiveDecision(d.PriorityTab(), false) {
		return !d.decisionBlocked(entry.decision)
	}
	return d.priorityCanQuickReply(entry)
}

func (d *DashboardState) notificationReplyHasText(entry *NotificationEntry) bool {
	if !d.priorityCanQuickReply(entry) {
		return false
	}
	reply, ok := d.existingReply(entry)
	return ok && strings.TrimSpace(reply.editor.SingleLinePromptText()) != ""
}

// handleNotificationKey returns nil (Rust's None) when the key is not the
// Notifications pane's to handle.
func (d *DashboardState) handleNotificationKey(key tea.KeyPressMsg) DashboardAction {
	if d.focus.tabStop() != FocusNotifications {
		return nil
	}
	entry := d.activeNotification()
	d.syncStickyActivityReply(entry)
	if d.focus == FocusPriorityButton && (entry == nil || !entry.isInteractiveDecision(d.PriorityTab(), false) || entry.decision.DecisionID != d.notifications.decisions.button.DecisionID) {
		d.focus = FocusNotifications
		if readPaneKey(key).code == tea.KeyEnter {
			return DashboardActionNone{}
		}
	}
	if entry != nil && entry.isInteractiveDecision(d.PriorityTab(), false) {
		if action := d.handleDecisionKey(key, entry.decision, false); action != nil {
			d.recordEventHandled()
			return action
		}
	}
	if key.Code == tea.KeyTab {
		d.CycleFocus(key.Mod.Contains(tea.ModShift))
		return DashboardActionNone{}
	}
	if entry == nil {
		return nil
	}
	if _, form := d.NotificationFormSession(); form {
		d.recordEventHandled()
		if command, ok := paneCommandForKey(key, d.focus); ok {
			return d.runAvailableCommand(command)
		}
		return DashboardActionNone{}
	}
	if !d.canEditNotificationReply(entry) {
		d.recordEventHandled()
		if command, ok := paneCommandForKey(key, d.focus); ok {
			return d.runAvailableCommand(command)
		}
		return DashboardActionNone{}
	}
	reply := d.replyMut(entry)
	if action := d.editQuickReply(reply, key); action != nil {
		d.revealPriorityInput()
		d.recordEventHandled()
		return action
	}
	if command, ok := paneCommandForKey(key, d.focus); ok {
		return d.runAvailableCommand(command)
	}
	d.revealPriorityInput()
	d.recordEventHandled()
	return DashboardActionNone{}
}

func (d *DashboardState) editQuickReply(reply *QuickReply, key tea.KeyPressMsg) DashboardAction {
	before := reply.editor.SingleLinePromptText()
	result := reply.editor.HandleSingleLinePromptKey(standbyPromptKey(key).(tea.KeyPressMsg))
	if reply.editor.SingleLinePromptText() != before {
		reply.askID = ""
		// Modified keys can edit the text without claiming the key.
		result.Consumed = true
	}
	switch action := result.Action.(type) {
	case chat.ChatActionCycleFocus:
		d.CycleFocus(action.Reverse)
	case chat.ChatActionPasteFromClipboard:
		return DashboardActionPasteFromClipboard{}
	default:
	}
	if !result.Consumed {
		return nil
	}
	return DashboardActionNone{}
}

func (reply *QuickReply) paste(text string) {
	before := reply.editor.SingleLinePromptText()
	reply.editor.PasteSingleLinePrompt(text)
	if reply.editor.SingleLinePromptText() != before {
		reply.askID = ""
	}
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
	entry := d.activeNotification()
	d.syncStickyActivityReply(entry)
	if entry != nil && d.canEditNotificationReply(entry) {
		reply := d.replyMut(entry)
		reply.paste(text)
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
	for _, key := range slices.Sorted(maps.Keys(d.notifications.replies)) {
		reply := d.notifications.replies[key]
		sessionID := reply.sessionID
		if sessionID == "" {
			sessionID = key
		}
		changed = reply.editor.HasComposerUpdates() || changed
		reply.editor.DrainComposerUpdates()
		reply.editor.SetPromptHistoryProject(d.sessionBundleID(sessionID))
		bridge := persistence(sessionID)
		targetSession := sessionID
		reply.editor.DispatchComposerRequests(
			func(ctx context.Context) (client.SessionHandle, error) {
				return control.Session(ctx, targetSession)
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

func (d *DashboardState) revealNotificationReplyError(draftKey string) {
	if entry := d.activeNotification(); d.ViewingPriority() && entry != nil {
		if key, _ := d.quickReplyKey(entry); key == draftKey {
			d.notifications.priority.current().reveal = true
		}
	}
}

func (d *DashboardState) findPendingReply(sessionID, commandID string) (string, *QuickReply, int) {
	if reply, ok := d.notifications.replies[sessionID]; ok {
		if index := slices.IndexFunc(reply.pending, func(pending ReplySubmission) bool {
			return pending.commandID == commandID
		}); index >= 0 {
			return sessionID, reply, index
		}
	}
	for _, key := range slices.Sorted(maps.Keys(d.notifications.replies)) {
		reply := d.notifications.replies[key]
		if reply.sessionID != "" && reply.sessionID != sessionID {
			continue
		}
		if index := slices.IndexFunc(reply.pending, func(pending ReplySubmission) bool {
			return pending.commandID == commandID
		}); index >= 0 {
			return key, reply, index
		}
	}
	return "", nil, -1
}

func (d *DashboardState) NotificationReplyUnconfirmed(sessionID, commandID, errorText string) bool {
	draftKey, reply, index := d.findPendingReply(sessionID, commandID)
	if reply == nil {
		return false
	}
	message := l10n.F("Could not confirm the reply: %s; checking its status.", errorText)
	reply.error = &message
	text := reply.pending[index].text
	d.revealNotificationReplyError(draftKey)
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
// carries the failure text. It reports whether the command belonged to a
// pending detached reply and whether a live Priority card still owns that
// exact draft key for in-pane recovery.
func (d *DashboardState) NotificationReplyFinished(sessionID, commandID string, result error) (settled, recoverableInCard bool) {
	draftKey, reply, index := d.findPendingReply(sessionID, commandID)
	if reply == nil {
		return false, false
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
		d.revealNotificationReplyError(draftKey)
	}
	recoverable := d.hasQuickReplyDraft(draftKey)
	d.pruneNotificationReplies()
	return true, recoverable
}

func (d *DashboardState) notificationAction(command CommandId) DashboardAction {
	entry := d.activeNotification()
	if entry == nil {
		return DashboardActionNone{}
	}
	gesture := d.gestureForNotification(entry, command)
	return d.activateNotification(entry, gesture)
}

// priorityCounts reports stream sizes. A viewed stream still has content
// and keeps its selection and scroll position.
func (d *DashboardState) priorityCounts() (all, decisions int) {
	counts := d.priorityTotals()
	return counts.activity, counts.decisions
}

type priorityTotals struct {
	activity, decisions int
	unseen              int
}

func (d *DashboardState) markActivityViewed(deck []NotificationEntry) {
	if d.activity.activity == nil || d.ModalOpen() {
		return
	}
	maxSeq := d.activity.drawn
	for i := range deck {
		if deck[i].item.Kind == core.PriorityKindLaunch {
			continue
		}
		maxSeq = max(maxSeq, deck[i].item.UnreadSeq)
	}
	d.activity.drawn = maxSeq
}

// priorityTotals reads counts directly from the daemon's projections,
// adjusting unseen only when an optimistic Activity read is ahead of the
// last published ReadThroughSeq.
func (d *DashboardState) priorityTotals() priorityTotals {
	if snapshot := d.frameSnapshot; snapshot != nil && snapshot.counts != nil {
		return *snapshot.counts
	}
	var counts priorityTotals
	if dec := d.activity.decisions; dec != nil {
		counts.decisions = dec.Count
	}
	if act := d.activity.activity; act != nil {
		counts.activity = len(act.Items)
		if d.activity.optimistic > act.ReadThroughSeq {
			for i := range act.Items {
				item := &act.Items[i]
				if item.Kind != core.PriorityKindLaunch && item.UnreadSeq > d.activity.optimistic {
					counts.unseen++
				}
			}
		} else {
			counts.unseen = act.UnreadCount
		}
	}
	if snapshot := d.frameSnapshot; snapshot != nil {
		snapshot.counts = &counts
	}
	return counts
}

func (e *NotificationEntry) failureAttentionLevel() AttentionLevel {
	if e.item.FailureAttention == core.SessionAttentionUnreachable {
		return AttentionLevelUnreachable
	}
	return AttentionLevelFailed
}

// marker is the prefix that opens an ordinary card's header.
func (e *NotificationEntry) marker() string {
	switch e.item.Kind {
	case core.PriorityKindFollowUp:
		answer := e.hasReason(core.PriorityReasonAnswer)
		work := e.hasReason(core.PriorityReasonWorkComplete)
		switch {
		case answer && work:
			return l10n.T("Answer") + " · " + l10n.T("Work complete") + " ·"
		case answer:
			return l10n.T("Answer") + " ·"
		case work:
			return l10n.T("Work complete") + " ·"
		default:
			return "!"
		}
	case core.PriorityKindUpdate:
		return "!"
	case core.PriorityKindDecision:
		return l10n.T("Decision") + " ·"
	case core.PriorityKindResponse:
		return l10n.T("Your decision") + " ·"
	case core.PriorityKindElicitation, core.PriorityKindNative:
		return "?"
	case core.PriorityKindForm:
		if !e.item.Historical {
			return "?"
		}
		return l10n.T("Input request") + " ·"
	case core.PriorityKindFailure:
		if !e.item.Historical {
			return attentionGlyph(e.failureAttentionLevel())
		}
		if e.item.FailureAttention == core.SessionAttentionUnreachable {
			return l10n.T("Unreachable") + " ·"
		}
		return l10n.T("Session failed") + " ·"
	case core.PriorityKindLaunch:
		return l10n.T("Launch failed") + " ·"
	default:
		return "!"
	}
}

func (d *DashboardState) notificationDestination(entry *NotificationEntry) string {
	if entry.item.Kind == core.PriorityKindDecision {
		return entry.item.SessionID
	}
	if d.cardFormRequested(entry) {
		return d.notificationFormDestination(entry)
	}
	return entry.targetSessionID()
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
	if entry == nil || entry.key() != d.notifications.stickyActivityReplyKey {
		d.notifications.stickyActivityReplyKey = ""
	}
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
	// A new card in the same tab is read from its start, if the window was
	// reading the card it replaces; the window never moves for a card the
	// person is not at. A change of tab leaves each tab where it was.
	tab := d.notifications.priority.tab
	if anchor := d.notifications.priority.current().anchor; d.notifications.syncedTab == tab &&
		entry != nil && anchor != nil && anchor.key == entry.key() && (card == nil || card.key != entry.key()) {
		anchor.offset = 0
	}
	d.notifications.syncedTab = tab
	if entry != nil {
		identity := entry.identity()
		d.notifications.scrollCard = &identity
	} else {
		d.notifications.scrollCard = nil
	}
	d.resetNotificationItem()
}

// Keep layouts for this tab and message reads still referenced by either
// Priority projection.
func (d *DashboardState) pruneNotificationCaches(deck []NotificationEntry) {
	live := make(map[priorityCardKey]struct{}, len(deck))
	for i := range deck {
		live[deck[i].key()] = struct{}{}
	}
	maps.DeleteFunc(d.notifications.wrappedCache, func(key priorityCardKey, _ wrappedTextEntry) bool {
		_, ok := live[key]
		return !ok
	})
	d.pruneNotificationMessages()
}

// wrappedNotificationText wraps text to width, reusing the event's last
// layout when neither its text nor the width changed. Scrolling and
// redraws therefore never re-wrap a card whose words stayed put.
func (d *DashboardState) wrappedNotificationText(key priorityCardKey, prefix, text string, width int) wrappedTextEntry {
	pane := &d.notifications
	if pane.wrappedCache == nil {
		pane.wrappedCache = map[priorityCardKey]wrappedTextEntry{}
	}
	theme, ascii, language := chat.Current(), chat.ASCII(), l10n.Current()
	if entry, ok := pane.wrappedCache[key]; ok && entry.prefix == prefix && entry.text == text && entry.width == width && entry.theme == theme && entry.ascii == ascii && entry.language == language {
		return entry
	}
	entry := wrappedTextEntry{prefix: prefix, text: text, width: width, theme: theme, ascii: ascii, language: language}
	for i, md := range chat.MarkdownLines(text, width, chat.Style{}) {
		line, indent := md.Line, md.ContinuationIndent
		if i == 0 && prefix != "" {
			line.Spans = append([]chat.Span{chat.RawSpan(prefix)}, line.Spans...)
		}

		part := chat.NewSelectableStyledText(line, width, indent)
		content := line.String()
		entry.rows += len(part.Rows())
		entry.parts = append(entry.parts, part)
		entry.logical = append(entry.logical, content)
		entry.hashes = append(entry.hashes, priorityTextHash(content))
	}
	pane.wrappedCache[key] = entry
	return entry
}

// DisplayedNotificationSessionID is the session whose content the displayed
// card needs, including a child form promoted to its parent's row.
func (d *DashboardState) DisplayedNotificationSessionID() (string, bool) {
	entry := d.activeNotification()
	if !d.ViewingPriority() || entry == nil {
		return "", false
	}
	dest := d.notificationDestination(entry)
	if dest == "" {
		return "", false
	}
	return dest, true
}

// cardFormRequested is whether the entry renders a live structured inline
// elicitation/permission form (not a native prompt or historical form).
func (d *DashboardState) cardFormRequested(entry *NotificationEntry) bool {
	if entry == nil || entry.item.Historical || entry.item.Form == nil || entry.item.Form.Native {
		return false
	}
	return entry.item.Kind == core.PriorityKindElicitation || entry.item.Kind == core.PriorityKindForm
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
// structured form. When a reviewer permission (`review.<role>.<inner>`) is
// published with a reviewer holder whose transcript lacks the raw request,
// resolve it to the reviewed parent that projects and answers it.
func (d *DashboardState) notificationFormDestination(entry *NotificationEntry) string {
	if entry == nil {
		return ""
	}
	if form := entry.item.Form; form != nil {
		destination := form.Holder
		if destination == "" {
			destination = entry.targetSessionID()
		}
		if role, inner, isReviewer := wiretypes.ParseReviewerQuestionID(form.RequestID); isReviewer &&
			!d.sessionHasPendingElicitationID(destination, form.RequestID, inner) {
			reviewedParent := entry.item.SessionID
			if relation := d.state.Get().Subagents.GetShared(destination); relation != nil && relation.ParentSessionID != "" {
				reviewedParent = relation.ParentSessionID
			}
			if reviewedParent != destination && d.sessionHasReviewerQuestion(reviewedParent, form.RequestID, role, inner) {
				return reviewedParent
			}
		}
		return destination
	}
	return entry.targetSessionID()
}

// notificationFormContentSession: a card requests a warm chat; only that
// chat decides which form it shows. Only the active card asks for one.
func (d *DashboardState) notificationFormContentSession() (string, bool) {
	entry := d.activeNotification()
	if entry == nil || !d.cardFormRequested(entry) {
		return "", false
	}
	dest := d.notificationFormDestination(entry)
	if dest == "" {
		return "", false
	}
	return dest, true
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
// session, review, notification card, Priority projection, and warm chat
// projection has dropped the request.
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
	for item := range core.PriorityReferences(d.activity.decisions, d.activity.activity) {
		if !item.Historical && item.Form != nil && !item.Form.Native && item.Form.RequestID != "" {
			dest := item.Form.Holder
			if dest == "" {
				dest = item.SessionID
			}
			live[chat.CanonicalElicitationKey(dest, item.Form.RequestID)] = struct{}{}
		}
	}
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
	if entry := d.activeNotification(); entry != nil {
		current.key = entry.key()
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
				CommandIdNotificationOpenInDecisions,
				CommandIdNotificationClear,
				CommandIdNotificationSkip,
				CommandIdNotificationIgnoreSession,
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
	entry := d.activeNotification()
	if !d.ViewingPriority() || entry == nil {
		return "", false
	}
	if d.notificationDestination(entry) == entry.item.SessionID {
		return "", false
	}
	return entry.item.SessionID, true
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

func (d *DashboardState) loadedNotificationText(sessionID, stableID string, revision uint64) (string, bool) {
	detail := (*d.sessionDetails.Get())[sessionID]
	if detail == nil || revision != 0 && (detail.materializedAppliedEventOrdinal == nil || *detail.materializedAppliedEventOrdinal < revision) {
		return "", false
	}
	return detail.projection.agentMessageText(stableID)
}

func priorityReadSource(ref *core.PriorityMessageRef) (NotificationReadSource, bool) {
	if ref == nil {
		return nil, false
	}
	if ref.MessageID != "" {
		return NotificationReadSourceItem{Value: ref.MessageID, Revision: ref.Revision}, true
	}
	if ref.ThroughOrdinal > 0 {
		return NotificationReadSourceThrough{Value: ref.ThroughOrdinal}, true
	}
	return nil, false
}

// notificationReadRequest is the read that would bring the entry's message,
// or nil when it is already here: in the session's projection, read before, or
// not backed by a lazy transcript message.
func (d *DashboardState) notificationReadRequest(entry *NotificationEntry) *NotificationReadRequest {
	if entry == nil || entry.item.Message == nil {
		return nil
	}
	source, ok := priorityReadSource(entry.item.Message)
	if !ok {
		return nil
	}
	sessionID := entry.item.SessionID
	if sessionID == "" {
		return nil
	}
	if item, ok := source.(NotificationReadSourceItem); ok {
		if _, loaded := d.loadedNotificationText(sessionID, item.Value, item.Revision); loaded {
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

// pruneNotificationMessages forgets messages no longer referenced by either
// Priority projection.
func (d *DashboardState) pruneNotificationMessages() {
	if len(d.notifications.messages) == 0 {
		return
	}
	live := map[notificationMessageKey]struct{}{}
	for item := range core.PriorityReferences(d.activity.decisions, d.activity.activity) {
		if source, ok := priorityReadSource(item.Message); ok && item.SessionID != "" {
			live[messageKey(item.SessionID, source)] = struct{}{}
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

func (d *DashboardState) resolveTranscriptMessage(sessionID string, source NotificationReadSource, fallback string) string {
	if item, ok := source.(NotificationReadSourceItem); ok {
		if text, loaded := d.loadedNotificationText(sessionID, item.Value, item.Revision); loaded {
			return text
		}
	}
	if read, done := d.notifications.messages[messageKey(sessionID, source)]; done && read.text != nil {
		return *read.text
	}
	read := d.notifications.messageRead
	if read != nil && (read.request.SessionID != sessionID || CompareNotificationReadSource(read.request.Source, source) != 0) {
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
	return fallback
}

func (d *DashboardState) resolvePriorityMessage(sessionID string, ref *core.PriorityMessageRef) (string, bool) {
	source, ok := priorityReadSource(ref)
	if !ok {
		return "", false
	}
	return d.resolveTranscriptMessage(sessionID, source, core.NotificationMessagePlaceholder(core.NotificationKindImportant)), true
}

func (d *DashboardState) selectedNotificationText(entry *NotificationEntry) string {
	item := &entry.item
	switch item.Kind {
	case core.PriorityKindDecision:
		if entry.isInteractiveDecision(d.PriorityTab(), false) {
			return ""
		}
		if d.PriorityTab() == PriorityTabDecisions {
			return l10n.T("Loading decision…")
		}
		headline := item.Headline
		if headline == "" && entry.decision != nil {
			headline = entry.decision.Headline
		}
		if !item.Historical && entry.decision != nil && strings.TrimSpace(entry.decision.Summary) != "" {
			if headline != "" {
				return headline + "\n" + entry.decision.Summary
			}
			return entry.decision.Summary
		}
		return headline
	case core.PriorityKindResponse:
		text := item.Headline
		if r := item.Response; r != nil {
			if r.Dismissed {
				return text + "\n" + l10n.T("Dismissed")
			}
			if r.Choice != "" {
				text += "\n" + r.Choice
			}
			if r.Note != "" {
				text += "\n" + r.Note
			}
		}
		return text
	case core.PriorityKindElicitation, core.PriorityKindNative, core.PriorityKindForm:
		if item.Form != nil && item.Form.Message != "" {
			return item.Form.Message
		}
		if item.Headline != "" {
			return item.Headline
		}
		return core.NotificationMessagePlaceholder(core.NotificationKindNeedsInput)
	case core.PriorityKindFailure:
		if item.Headline != "" {
			return item.Headline
		}
		// Only a live failure with an empty headline may borrow current
		// session diagnostics; historical failures never borrow live state.
		if !item.Historical {
			return d.notificationMessage(item.SessionID, entry.failureAttentionLevel())
		}
		if item.FailureAttention == core.SessionAttentionUnreachable {
			return l10n.T("Unreachable")
		}
		return l10n.T("Session failed")
	case core.PriorityKindLaunch:
		if item.Launch != nil && item.Launch.Error != "" {
			return item.Launch.Error
		}
		if item.Headline != "" {
			return item.Headline
		}
		return l10n.T("Launch failed")
	case core.PriorityKindFollowUp, core.PriorityKindUpdate:
		if text, ok := d.resolvePriorityMessage(item.SessionID, item.Message); ok {
			if entry.hasReason(core.PriorityReasonWorkComplete) && !entry.hasReason(core.PriorityReasonAnswer) {
				return l10n.T("Agent has finished its work") + "\n\n" + text
			}
			return text
		}
		if entry.hasReason(core.PriorityReasonWorkComplete) {
			if !item.Historical {
				if detail := (*d.sessionDetails.Get())[item.SessionID]; detail != nil && detail.lastAgentMessage != nil && *detail.lastAgentMessage != "" {
					return l10n.T("Agent has finished its work") + "\n\n" + *detail.lastAgentMessage
				}
			}
			return l10n.T("Agent has finished its work")
		}
		if item.Headline != "" {
			return item.Headline
		}
		return core.NotificationMessagePlaceholder(core.NotificationKindImportant)
	default:
		return item.Headline
	}
}

func (d *DashboardState) gestureForNotification(entry *NotificationEntry, command CommandId) NotificationGesture {
	sessionID := d.notificationDestination(entry)
	var text string
	var restoreText *string
	if d.priorityCanQuickReply(entry) {
		if reply, ok := d.existingReply(entry); ok {
			text = reply.editor.SingleLinePromptText()
			if command == CommandIdNotificationRestore {
				if candidate, ok := reply.restoreCandidate(); ok {
					restoreText = &candidate
				}
			}
		}
	}
	return NotificationGesture{
		command:             command,
		itemID:              entry.item.ID,
		episodeID:           entry.item.EpisodeID,
		historical:          entry.item.Historical,
		identity:            entry.identity(),
		selectionRevision:   d.notifications.selectionRevision,
		sessionID:           sessionID,
		text:                text,
		restoreText:         restoreText,
		dismissPriorityItem: entry.followUpDismissItemID(sessionID),
	}
}

// control is the surface control the gesture was taken from.
func (g *NotificationGesture) control() SurfaceControlNotification {
	return SurfaceControlNotification{
		Command: g.command,
		ItemID:  g.itemID,
	}
}

// activateCardGesture runs a click on a button of one card in the stream. The
// card takes the keyboard, so what the button does is done to the card the
// person clicked. The click is revalidated against the live projection entry
// so stale capabilities or episode transitions never execute.
func (d *DashboardState) activateCardGesture(gesture NotificationGesture) DashboardAction {
	deck := d.priorityDeck()
	index := priorityCardIndex(deck, priorityCardKey(gesture.itemID))
	if index < 0 {
		return DashboardActionNone{}
	}
	entry := &deck[index]
	switch gesture.command {
	case CommandIdNotificationClear, CommandIdNotificationSuspend, CommandIdNotificationIgnoreSession:
		if entry.item.EpisodeID != gesture.episodeID || entry.item.Historical != gesture.historical {
			return DashboardActionNone{}
		}
	default:
	}
	if !d.focusPriorityCardInDeck(deck, entry.key()) {
		return DashboardActionNone{}
	}
	d.focus = FocusNotifications
	d.syncStickyActivityReply(entry)
	return d.activateNotification(entry, gesture)
}

func (d *DashboardState) activateNotification(entry *NotificationEntry, gesture NotificationGesture) DashboardAction {
	if entry == nil {
		return DashboardActionNone{}
	}
	command := gesture.command
	switch command {
	case CommandIdNotificationDefault, CommandIdNotificationSend, CommandIdNotificationClear,
		CommandIdNotificationSkip, CommandIdNotificationIgnoreSession, CommandIdNotificationOpenInDecisions:
		// Never submit a card the person scrolled away from and has not seen
		// since: bring it back into view first.
		if d.priorityScrollUnseen() {
			d.notifications.priority.current().reveal = true
			return DashboardActionNone{}
		}
	default:
	}
	sessionID := d.notificationDestination(entry)
	text := gesture.text
	if !d.priorityCanQuickReply(entry) {
		text = ""
	}
	card := entry.actionCard()
	if gesture.restoreText != nil {
		if !d.priorityCanQuickReply(entry) {
			return DashboardActionNone{}
		}
		restore := *gesture.restoreText
		reply := d.replyMut(entry)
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
	if entry.isDecisionCard(d.PriorityTab()) {
		if action, handled := d.activateDecision(entry, command); handled {
			return action
		}
	}
	switch {
	case command == CommandIdNotificationOpenInDecisions:
		if !d.priorityCanOpenInDecisions(entry) {
			return DashboardActionNone{}
		}
		targetKey := priorityCardKey(core.PriorityDecisionItemID(entry.item.DecisionID))
		d.SetPriorityTab(PriorityTabDecisions)
		if d.focusPriorityCard(targetKey) {
			d.notifications.priority.current().reveal = true
			d.focus = FocusNotifications
		}
		return DashboardActionNone{}
	case command == CommandIdNotificationSuspend:
		if !d.priorityCanSuspend(entry) {
			return DashboardActionNone{}
		}
		return d.beginSuspendSession(entry.item.SessionID)
	case command == CommandIdNotificationResume:
		if !d.priorityCanResume(entry) {
			return DashboardActionNone{}
		}
		return d.BeginResumeFor(sessionID)
	case command == CommandIdNotificationOpen || (command == CommandIdNotificationDefault && blank):
		if !d.priorityCanOpenSession(entry) {
			return DashboardActionNone{}
		}
		action := d.focusSessionFromCPUReport(sessionID)
		if !d.ViewingPriority() {
			d.focus = FocusPrompt
		}
		if entry.item.Actions.AckWorkOnOpen && entry.item.EpisodeID != "" {
			if ack, started := d.startPriorityAction(entry.item, core.PriorityActionAcknowledgeWork, action); started {
				return ack
			}
		}
		return action
	case command == CommandIdNotificationRestore:
		return DashboardActionNone{}
	case command == CommandIdNotificationSend || command == CommandIdNotificationDefault:
		if !d.priorityCanQuickReply(entry) || blank {
			return DashboardActionNone{}
		}
		draftKey, targetSession := d.quickReplyKey(entry)
		reply := d.quickReplyMut(draftKey, targetSession)
		if slices.ContainsFunc(reply.pending, func(pending ReplySubmission) bool {
			return pending.text == text
		}) {
			return DashboardActionNone{}
		}
		commandID, err := client.NewCommandID("notification-reply")
		if err != nil {
			message := l10n.F("Could not send reply: %v", err)
			reply.keepUnsent(text, &message)
			d.revealNotificationReplyError(draftKey)
			return DashboardActionNone{}
		}
		reply.pending = append(reply.pending, ReplySubmission{
			card:      entry.identity(),
			commandID: commandID,
			text:      text,
		})
		reply.error = nil
		if d.notifications.stickyActivityReplyKey == entry.key() {
			d.notifications.stickyActivityReplyKey = ""
		}
		return DashboardActionNotificationReply{
			Card:      card,
			SessionID: targetSession,
			Prompt: chat.StartupPrompt{
				CommandID:           commandID,
				Payload:             chat.PromptPayloadText(text),
				DismissPriorityItem: entry.followUpDismissItemID(targetSession),
			},
		}
	case command == CommandIdNotificationClear:
		if !d.priorityCanDismiss(entry) {
			return DashboardActionNone{}
		}
		if action, started := d.startPriorityAction(entry.item, core.PriorityActionDismiss, nil); started {
			return action
		}
		return DashboardActionNone{}
	case command == CommandIdNotificationIgnoreSession:
		if !d.priorityCanIgnoreFollowUps(entry) {
			return DashboardActionNone{}
		}
		return DashboardActionSetSessionNotificationsIgnored{
			SessionID:                entry.item.SessionID,
			NotificationIgnoreChange: core.NotificationIgnoreChange{Ignored: true, WorkCompleteOnly: true},
		}
	case command == CommandIdNotificationSkip:
		if !d.priorityCanSkip(entry) {
			return DashboardActionNone{}
		}
		d.notifications.decisions.qaArmed = ""
		// Skipping again sends the card to the back of the FIFO again.
		d.notifications.skipped = slices.DeleteFunc(d.notifications.skipped, func(previous string) bool {
			return previous == entry.item.ID
		})
		d.notifications.skipped = append(d.notifications.skipped, entry.item.ID)
		d.clearPriorityActive()
		d.syncNotificationSelection(d.activeNotification())
		return DashboardActionNotificationSkip{Card: card}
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
	entry := d.activeNotification()
	if !d.priorityCanQuickReply(entry) {
		return false
	}
	reply, ok := d.existingReply(entry)
	if !ok {
		return false
	}
	_, ok = reply.restoreCandidate()
	return ok
}

// hasQuickReplyDraft is whether a live Quick-Reply-capable Priority item on
// either tab (or the sticky Activity editor) currently owns draftKey.
func (d *DashboardState) hasQuickReplyDraft(draftKey string) bool {
	for item := range core.PriorityReferences(d.activity.decisions, d.activity.activity) {
		if item.Kind == core.PriorityKindDecision || !item.Actions.QuickReply {
			continue
		}
		entry := d.priorityEntry(item)
		if key, _ := d.quickReplyKey(&entry); key == draftKey {
			return true
		}
	}
	if entry := d.activeNotification(); d.stickyActivityReplyActive(entry) {
		if key, _ := d.quickReplyKey(entry); key == draftKey {
			return true
		}
	}
	return false
}

// pruneNotificationReplies retires Quick Reply editors that have no live
// owner, no pending submission, no unsent draft, no recoverable reply, and no
// active error. Non-empty drafts are kept so a native prompt that temporarily
// leaves Priority during a checkpoint retains typed text when it returns.
func (d *DashboardState) pruneNotificationReplies() {
	maps.DeleteFunc(d.notifications.replies, func(key string, reply *QuickReply) bool {
		if reply == nil {
			return true
		}
		if len(reply.pending) > 0 || len(reply.recoverable) > 0 || reply.error != nil || reply.editor.Draft() != "" {
			return false
		}
		return !d.hasQuickReplyDraft(key)
	})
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
	if !d.inlineDecisions.area.Empty() {
		d.inlineDecisions.top = max(0, min(d.inlineDecisions.top+int(direction), d.inlineDecisions.rows-d.inlineDecisions.height))
		return
	}
	d.scrollNotification(int16(direction))
}

// scrollNotification moves the stream by delta rows. The next frame clamps it
// to the stream's end.
func (d *DashboardState) scrollNotification(delta int16) {
	d.scrollPriorityTo(d.notifications.priority.current().scroll+int(delta), false)
}

// priorityScrollUnseen is whether the stream was scrolled since the last frame
// drew it, so that the active card may no longer be the one the person sees.
// Nothing has been drawn to compare with before the first frame.
func (d *DashboardState) priorityScrollUnseen() bool {
	rendered := d.notifications.renderedPresentation
	return d.ViewingPriority() && rendered != nil && rendered.shown && d.notifications.priority.current().scrollPending
}
