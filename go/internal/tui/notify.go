// Port of mj-tui/src/notify.rs.

// Desktop and bell alerts consume the daemon notify-once event stream.

package tui

import (
	"iter"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// Notification is one thing worth interrupting the person for.
type Notification struct {
	SessionID string
	// SessionTitle is the session's display name, for the notification's
	// title.
	SessionTitle string
	Level        AttentionLevel
	// Body is one line saying what happened: the question, the failure, or
	// that the agent finished.
	Body string
}

// PendingAlert is an alert event waiting out the configured notify delay.
type PendingAlert struct {
	event    wiretypes.AlertEvent
	received time.Time
}

func (d *DashboardState) attentionNoticeLevel(sessionID string) AttentionLevel {
	level := d.AttentionLevel(sessionID)
	// Published cards choose which session interrupts for a shared question.
	if (level == AttentionLevelWaiting || level == AttentionLevelImportant) && d.notificationCards != nil {
		card := d.notificationCards.GetShared(sessionID)
		switch {
		case card == nil:
			return AttentionLevelIdle
		case card.Badge == core.NotificationKindNeedsInput:
			return AttentionLevelWaiting
		default:
			return AttentionLevelImportant
		}
	}
	return level
}

func (d *DashboardState) failureDrawn(sessionID string) {
	if d.ModalOpen() {
		return
	}
	if target, ok := d.notificationDismissalTarget(sessionID); ok {
		if _, failure := target.(core.NotificationDismissalFailure); failure {
			if d.renderedFailureDismissals == nil {
				d.renderedFailureDismissals = map[string]struct{}{}
			}
			d.renderedFailureDismissals[sessionID] = struct{}{}
		}
	}
}

// TakeDrawnFailureDismissals drains only failures actually drawn; the host
// submits these through the same supervised action as an explicit
// notification dismissal.
func (d *DashboardState) TakeDrawnFailureDismissals() []DashboardAction {
	drawn := d.renderedFailureDismissals
	d.renderedFailureDismissals = map[string]struct{}{}
	var actions []DashboardAction
	for _, id := range slices.Sorted(maps.Keys(drawn)) {
		if action, ok := d.beginDismissNotificationFor(id); ok {
			actions = append(actions, action)
		}
	}
	return actions
}

// SetAlertEvents advances the durable stream, suppressing history on initial
// attachment.
func (d *DashboardState) SetAlertEvents(high uint64, events []wiretypes.AlertEvent) {
	if d.alertSequence == nil {
		d.alertSequence = &high
		return
	}
	after := *d.alertSequence
	visible, hasVisible := d.CurrentSessionID()
	for _, event := range events {
		if event.Sequence <= after ||
			(hasVisible && visible == event.Destination) ||
			d.config.Get().Notify.Mode == core.NotifyModeOff {
			continue
		}
		d.pendingAlerts = append(d.pendingAlerts, PendingAlert{event: event, received: time.Now()})
	}
	next := max(after, high)
	d.alertSequence = &next
}

func (d *DashboardState) NotificationEvents() []Notification {
	return d.notificationEventsAt(time.Now())
}

func (d *DashboardState) notificationEventsAt(now time.Time) []Notification {
	pending := d.pendingAlerts
	d.pendingAlerts = nil
	notify := d.config.Get().Notify
	if notify.Mode == core.NotifyModeOff {
		return nil
	}
	delay := time.Duration(notify.DelaySeconds) * time.Second
	var notices []Notification
	for _, alert := range pending {
		// Rust's Instant::saturating_duration_since.
		if max(now.Sub(alert.received), 0) < delay {
			d.pendingAlerts = append(d.pendingAlerts, alert)
			continue
		}
		event := alert.event
		// The daemon made the event from a published item, so with no delay
		// it rings as is. A delayed event rings only if its item survived the
		// delay; the card map may lag the event batch, which a delay absorbs.
		published := delay == 0 || d.alertItemStillPublished(&event)
		if current, ok := d.CurrentSessionID(); !published || (ok && current == event.Destination) {
			continue
		}
		level := AttentionLevelImportant
		if event.Kind == core.NotificationKindNeedsInput {
			level = AttentionLevelWaiting
		}
		notices = append(notices, Notification{
			SessionID:    event.Destination,
			SessionTitle: event.SessionTitle,
			Body:         event.Text,
			Level:        level,
		})
	}
	return notices
}

// alertItemStillPublished reports whether a published card still holds the
// item an alert event was made from, on a session that is not muted.
func (d *DashboardState) alertItemStillPublished(event *wiretypes.AlertEvent) bool {
	for _, card := range d.decisionCards.Get().list {
		if card.SessionID == event.Destination && "decision:"+card.DecisionID == event.Identity {
			record := d.state.Get().Sessions.GetShared(card.SessionID)
			return record != nil && !record.NotificationsIgnored
		}
	}
	if d.notificationCards == nil {
		return false
	}
	state := d.state.Get()
	for session, card := range d.notificationCards.All() {
		if record := state.Sessions.GetShared(session); record != nil && record.NotificationsIgnored {
			continue
		}
		items := len(card.Entries)
		if card.Form != nil {
			items++
		}
		for item := range items {
			identity, ok := card.ItemIdentity(session, item)
			if card.ItemDestination(session, item) == event.Destination && ok && identity == event.Identity {
				return true
			}
		}
	}
	return false
}

func (d *DashboardState) notificationContentSession(sessionID string, level AttentionLevel) string {
	if level == AttentionLevelWaiting {
		if child, ok := d.waitingChildOf(sessionID); ok {
			return child
		}
	}
	return sessionID
}

func (d *DashboardState) notificationCardText(sessionID string, level AttentionLevel) string {
	holder := d.notificationContentSession(sessionID, level)
	detail, found := (*d.sessionDetails.Get())[holder]
	loading := found && detail.transcriptHydration == TranscriptHydrationLoading
	missingContent := !found || (detail.lastAgentMessage == nil &&
		len(detail.pendingElicitations) == 0 &&
		detail.questionMessage == nil)
	if loading && missingContent {
		return l10n.T("loading…")
	}
	return d.notificationMessage(sessionID, level)
}

func notificationItemSource(item *core.NotificationStackEntry) NotificationReadSource {
	if found, ok := item.Message.(core.EntryMessageFound); ok {
		return NotificationReadSourceItem{Value: found.Value, Revision: item.MessageRevision}
	}
	return NotificationReadSourceThrough{Value: item.CompletedOrdinal}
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
	return d.resolveTranscriptMessage(destination, notificationItemSource(item), core.NotificationMessagePlaceholder(item.Kind))
}

// notificationMessage is what to say about a session at level: the
// question's own message, the recorded error, or the last line the agent
// wrote.
func (d *DashboardState) notificationMessage(sessionID string, level AttentionLevel) string {
	if (level == AttentionLevelWaiting || level == AttentionLevelImportant) && d.notificationCards != nil {
		if card := d.notificationCards.GetShared(sessionID); card != nil {
			items := len(card.Entries)
			if card.Form != nil {
				items++
			}
			return d.notificationItemText(sessionID, card, max(items-1, 0))
		}
	}
	holder := d.notificationContentSession(sessionID, level)
	sessionID = holder
	detail := (*d.sessionDetails.Get())[sessionID]
	var locatedRead *NotificationMessageRead
	if read := d.notifications.messageRead; read != nil && read.request.SessionID == holder &&
		detail != nil && detail.questionMessage != nil {
		if item, ok := read.request.Source.(NotificationReadSourceItem); ok && item.Value == *detail.questionMessage {
			locatedRead = read
		}
	}
	switch level {
	case AttentionLevelWaiting, AttentionLevelImportant:
		kind := core.NotificationKindImportant
		if level == AttentionLevelWaiting {
			kind = core.NotificationKindNeedsInput
		}
		facts := core.NotificationMessageFacts{SupportsOpenRequest: detail == nil || detail.supportsOpenRequest}
		if detail != nil && len(detail.pendingElicitations) > 0 {
			message := detail.pendingElicitations[len(detail.pendingElicitations)-1].Message
			facts.PendingRequest = &message
		}
		if activity, ok := wiretypes.CombinedActivityLabel(notifyReviewViews(d.sessionReviews(sessionID))); ok {
			facts.ReviewActivity = &activity
		}
		if detail != nil {
			facts.QuestionMessage = detail.questionMessage
		}
		for _, source := range core.NotificationMessageSources(kind, &facts) {
			switch source := source.(type) {
			case core.NotificationMessageSourcePendingRequest:
				return source.Value
			case core.NotificationMessageSourceReviewActivity:
				return source.Value
			case core.NotificationMessageSourceQuestionMessage:
				if detail == nil {
					continue
				}
				if text, ok := notifyAgentMessageText(detail.projection.transcript, source.Value); ok {
					return text
				}
				// A message read for a card that is no longer the one being
				// read is kept by where it was read from.
				if read, done := d.notifications.messages[messageKey(holder, NotificationReadSourceItem{Value: source.Value})]; done && read.text != nil {
					return *read.text
				}
				if locatedRead != nil {
					if locatedRead.status == TranscriptHydrationLoading {
						return l10n.T("loading…")
					}
					if locatedRead.text != nil {
						return *locatedRead.text
					}
					return l10n.T("message not available")
				}
			case core.NotificationMessageSourceLastAgentMessage:
				if detail != nil && detail.lastAgentMessage != nil {
					return *detail.lastAgentMessage
				}
			}
		}
		return core.NotificationMessagePlaceholder(kind)
	case AttentionLevelFailed:
		if session := d.state.Get().Sessions.GetShared(sessionID); session != nil && session.LastError != nil {
			return *session.LastError
		}
		return l10n.T("Session failed")
	case AttentionLevelUnreachable:
		return l10n.T("The session's worker cannot be reached.")
	case AttentionLevelUnread:
		if detail != nil && detail.unreadInterruptions > 0 {
			return l10n.T("Work was interrupted")
		}
	default:
	}
	if detail != nil && detail.lastAgentMessage != nil {
		return *detail.lastAgentMessage
	}
	return l10n.T("Finished")
}

// notifyReviewViews yields each review view by reference, for
// wiretypes.CombinedActivityLabel.
func notifyReviewViews(reviews []wiretypes.RuntimeReviewView) iter.Seq[*wiretypes.RuntimeReviewView] {
	return func(yield func(*wiretypes.RuntimeReviewView) bool) {
		for index := range reviews {
			if !yield(&reviews[index]) {
				return
			}
		}
	}
}

// notifyAgentMessageText is core.MaterializedAgentMessageText over the
// shared transcript items a projection holds.
func notifyAgentMessageText(items []*core.TranscriptItem, stableID string) (string, bool) {
	for _, item := range items {
		if item.StableID != stableID {
			continue
		}
		if agent, ok := item.Body.(core.TranscriptBodyAgent); ok {
			return core.MaterializedChunksText(agent.Chunks), true
		}
		return "", false
	}
	return "", false
}

// ReportSessionUnreachable reports that a session's worker cannot be
// reached, in one plain sentence. The host keeps the relay's own error and
// any worker diagnostics for its log; the footer only says what happened.
func (d *DashboardState) ReportSessionUnreachable(sessionID string) {
	if _, reported := d.unreachableNotices[sessionID]; reported {
		return
	}
	name := d.SessionNoticeLabel(sessionID)
	text := l10n.F("Session %s cannot be reached. The log has the worker's details.", name.String())
	if d.unreachableNotices == nil {
		d.unreachableNotices = map[string]chat.NoticeID{}
	}
	d.unreachableNotices[sessionID] = d.SetNotice(text, name)
}

// ClearSessionUnreachable forgets an unreachable episode when its worker is
// no longer expected.
func (d *DashboardState) ClearSessionUnreachable(sessionID string) {
	d.ClearNotice(d.unreachableNotices[sessionID])
	delete(d.unreachableNotices, sessionID)
}

// ReportSessionReachable withdraws the unreachable notice for a session
// whose worker answered again, if that notice is still the one showing.
func (d *DashboardState) ReportSessionReachable(sessionID string) {
	notice, reported := d.unreachableNotices[sessionID]
	if !reported {
		return
	}
	delete(d.unreachableNotices, sessionID)
	name := d.SessionNoticeLabel(sessionID)
	d.ReplaceNotice(notice, l10n.F("Session %s is reachable again.", name.String()), name)
}

// openReport is the last notice about opening a conversation: the "Opening
// session" progress while opening is set, and the failure otherwise. One is
// enough, because the bar shows one notice and a newer report displaces it.
type openReport struct {
	session string
	notice  chat.NoticeID
	opening bool
}

// ReportOpening reports that sessionID's conversation is being opened.
func (d *DashboardState) ReportOpening(sessionID, text string) {
	d.openReport = openReport{session: sessionID, notice: d.SetNotice(text), opening: true}
}

// SyncOpening keeps the opening notice true: it reads text while pending says
// its session is still being opened, and is withdrawn once it is not.
func (d *DashboardState) SyncOpening(pending func(sessionID string) bool, text string) {
	if !d.openReport.opening {
		return
	}
	if pending(d.openReport.session) {
		d.ReplaceNotice(d.openReport.notice, text)
		return
	}
	d.withdrawOpenReport()
}

func (d *DashboardState) withdrawOpenReport() {
	d.ClearNotice(d.openReport.notice)
	d.openReport = openReport{}
}

// SetFeedFailure records what keeps this dashboard from following the daemon,
// or nil once it follows it again.
func (d *DashboardState) SetFeedFailure(failure *string) {
	d.feedFailure = failure
	d.showContinuingFailure()
}

// ReportStoreFailure records that the daemon cannot keep a session current
// because its own store fails.
func (d *DashboardState) ReportStoreFailure(sessionID string, detail string) {
	if len(d.storeFailureSessions) == 0 {
		d.storeFailure = l10n.F("Mjolnir cannot use its database: %s", detail)
	}
	d.storeFailureSessions[sessionID] = struct{}{}
	d.showContinuingFailure()
}

// ClearStoreFailure ends a session's part in a failure of the daemon's store.
func (d *DashboardState) ClearStoreFailure(sessionID string) {
	if _, reported := d.storeFailureSessions[sessionID]; !reported {
		return
	}
	delete(d.storeFailureSessions, sessionID)
	d.showContinuingFailure()
}

// SetStagingWarning applies the current warning, including an empty
// string when staging has recovered.
func (d *DashboardState) SetStagingWarning(warning string) {
	if warning == "" {
		d.notices.SetStandingWarning(nil)
	} else {
		d.notices.SetStandingWarning(&warning)
	}
}

// showContinuingFailure is the one place that decides which continuing failure
// the notices show, until it ends. A feed failure comes first: while the
// dashboard cannot follow the daemon, what it knows of the store is old.
func (d *DashboardState) showContinuingFailure() {
	switch {
	case d.feedFailure != nil:
		d.notices.SetPersistentFailure(d.feedFailure)
	case len(d.storeFailureSessions) > 0:
		d.notices.SetPersistentFailure(&d.storeFailure)
	default:
		d.notices.SetPersistentFailure(nil)
	}
}

// ReportOpenFailure reports that a session could not be opened, naming it,
// so a failure from a restored pane says which of its sessions it was
// about.
func (d *DashboardState) ReportOpenFailure(sessionID string, errorText string) {
	label := d.SessionNoticeLabel(sessionID)
	name := label.String()
	text := l10n.F("Could not open Session %s: %s. Press Enter in Sessions to retry, or select another session.", name, errorText)
	if key, ok := d.FirstKeyLabel(CommandIdQuitDetach); ok {
		text = l10n.F("Could not open Session %s: %s. Press Enter in Sessions to retry, or select another session. %s quits.", name, errorText, key)
	}
	d.openReport = openReport{session: sessionID, notice: d.SetNotice(text, label)}
}

// PaneSessionIsSuspended reports whether a pane holding sessionID must let
// it go rather than attach to it: the session is suspended (or otherwise
// not running) and no transition is bringing it back.
//
// A harness-native child and a stopped Mjolnir sub-agent have no worker
// either, but their panes draw them from the store, so they stay (R10-2: a
// finished native child's row is Stopped, and Browse let it go as soon as
// the selection put it there).
func (d *DashboardState) PaneSessionIsSuspended(sessionID string) bool {
	// A parked root still has an input handle.
	session := d.state.Get().Sessions.GetShared(sessionID)
	return session != nil && session.State != core.SessionStateParked && !session.State.HasLiveWorker() &&
		d.TransitionKind(sessionID) == nil && !d.IsNativeAgent(sessionID) && !d.state.Get().Subagents.ContainsKey(sessionID)
}

// PaneSessionCanAttach reports whether a pane showing sessionID may start
// attaching to it: no lifecycle owns it, it has not failed, and it still
// has an input handle. A suspended session has none, so an attach would only wait
// out its timeout and report "Session opening did not respond" (R4-11).
func (d *DashboardState) PaneSessionCanAttach(sessionID string) bool {
	return d.TransitionKind(sessionID) == nil &&
		d.TransitionFailureKind(sessionID) == nil &&
		!d.SessionFailed(sessionID) &&
		!d.PaneSessionIsSuspended(sessionID)
}

// ReleaseSuspendedPane lets the conversation go of a suspended session
// instead of attaching to a session with no worker. The host cancels the
// attach and saves the layout.
//
// The conversation keeps a stopped row that is still listed because its
// failure needs a person: emptying it would clear the selection the row's
// keys act on. Any other suspended session has left the list, and the
// conversation just empties.
func (d *DashboardState) ReleaseSuspendedPane(pane PaneId, sessionID string) {
	if !d.stoppedNotificationRow(sessionID) {
		d.SetPaneSession(pane, nil)
	}
}

// sessionNoticeName is "Session" and the shared notice name, cut to fit a
// notice, with the name itself so the notice bar can keep its short ID.
// See chat.SessionNames.NoticeLabel.
func (d *DashboardState) sessionNoticeName(sessionID string) (string, chat.SessionName) {
	name := d.SessionNoticeLabel(sessionID)
	return l10n.F("Session %s", name.String()), name
}

// SessionNoticeLabel is the shared notice name with its title and short ID
// apart, for a notice that passes it to the bar with its text.
func (d *DashboardState) SessionNoticeLabel(sessionID string) chat.SessionName {
	return d.sessionNames().NoticeLabel(sessionID)
}

// SessionNoticeTitle is the shared notice name alone, cut to fit a notice,
// for a sentence that says "Session" itself so a translation can word it.
func (d *DashboardState) SessionNoticeTitle(sessionID string) string {
	return d.sessionNames().NoticeTitle(sessionID)
}

// TerminalTitle is the terminal title the host should show: `mj` alone when
// nothing needs a person, otherwise counts such as `mj · 1 unreachable · 2
// waiting · 1 unread`. False when the configuration keeps the title alone.
func (d *DashboardState) TerminalTitle() (string, bool) {
	if !d.config.Get().Notify.Title {
		return "", false
	}
	// Questions, unreachable workers and failures each get their own word,
	// most urgent first: "waiting" means a question for a person.
	var failed, unreachable, waiting, important, unread int
	for _, entry := range d.AttentionQueue() {
		switch entry.Level {
		case AttentionLevelFailed:
			failed++
		case AttentionLevelUnreachable:
			unreachable++
		case AttentionLevelWaiting:
			waiting++
		case AttentionLevelImportant:
			important++
		case AttentionLevelUnread:
			unread++
		default:
		}
	}
	// Each count is its own message: a language may make the word agree
	// with the number.
	parts := []string{"mj"}
	if failed > 0 {
		parts = append(parts, l10n.Count(failed, "%d failed", "%d failed", failed))
	}
	if unreachable > 0 {
		parts = append(parts, l10n.Count(unreachable, "%d unreachable", "%d unreachable", unreachable))
	}
	if waiting > 0 {
		parts = append(parts, l10n.Count(waiting, "%d waiting", "%d waiting", waiting))
	}
	if important > 0 {
		parts = append(parts, l10n.Count(important, "%d important", "%d important", important))
	}
	if unread > 0 {
		parts = append(parts, l10n.Count(unread, "%d unread", "%d unread", unread))
	}
	return strings.Join(parts, " · "), true
}
