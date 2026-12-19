// The cards of the Priority stream: how a Decision Card and an ordinary
// notification card lay out as rows. Activity cards preview their message unless active.

package tui

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	uv "github.com/charmbracelet/ultraviolet"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

type priorityPreviewKey struct {
	card                 priorityCardKey
	sessionID, requestID string
}

type priorityPreview struct {
	request  core.ElicitationRequest
	draft    *chat.ElicitationDraft
	width    int
	theme    core.UiTheme
	ascii    bool
	language l10n.Localizer
	active   *chat.ActiveChat
	rows     []streamRow
}

func (c *streamContext) cachedElicitationPreview(entry *NotificationEntry, sessionID, requestID string, request core.ElicitationRequest) []streamRow {
	state := &c.dashboard.notifications.priority
	if state.previews == nil {
		state.previews = make(map[priorityPreviewKey]*priorityPreview)
	}
	key := priorityPreviewKey{card: entry.key(), sessionID: sessionID, requestID: requestID}
	active := c.chats[sessionID]
	draft := chat.ElicitationPreviewDraft(request, active, requestID)
	cached := state.previews[key]
	sameDraft := cached != nil && ((cached.draft == nil && draft == nil) || (cached.draft != nil && draft != nil && cached.draft.Equal(draft)))
	if cached != nil && cached.width == c.width && cached.theme == chat.Current() && cached.ascii == chat.ASCII() && cached.language == l10n.Current() && cached.request.Equal(&request) && sameDraft {
		cached.active = active
		return cached.rows
	}
	rendered := chat.ElicitationPreview(request, draft, c.width)
	lines := make([]string, rendered.Buffer.Bounds().Dy())
	for y := range lines {
		var text strings.Builder
		for x := range rendered.Buffer.Bounds().Dx() {
			cell := rendered.Buffer.CellAt(x, y)
			if cell == nil {
				text.WriteByte(' ')
				continue
			}
			if cell.Width == 0 {
				continue
			}
			if cell.Content == "" {
				text.WriteByte(' ')
			} else {
				text.WriteString(cell.Content)
			}
		}
		lines[y] = strings.TrimRight(text.String(), " ")
	}
	cached = &priorityPreview{request: request, draft: draft, width: c.width, theme: chat.Current(), ascii: chat.ASCII(), language: l10n.Current(), active: active}
	for _, line := range rendered.Message {
		cached.rows = append(cached.rows, streamRow{text: line.Text, continuation: line.Continuation, previewMessage: true, previewPaint: line.Paint})
	}
	for i := range rendered.Focus {
		line := &rendered.Focus[i]
		row := streamRow{text: rendered.FocusText[i], continuation: rendered.FocusContinuation[i], previewFocus: line}

		cached.rows = append(cached.rows, row)
	}
	for y, line := range lines {
		row := streamRow{text: line, paint: func(frame *chat.Frame, area uv.Rectangle) {
			for x := range area.Dx() {
				// A wide glyph's continuation column (width 0) belongs to the
				// glyph already copied; writing it would erase the glyph.
				if cell := rendered.Buffer.CellAt(x, y); cell != nil && cell.Width > 0 {
					frame.Buffer().SetCell(area.Min.X+x, area.Min.Y, cell)
				}
			}
		}}
		cached.rows = append(cached.rows, row)
	}
	state.previews[key] = cached
	return cached.rows
}

// quickReplyLabel is the label in front of a card's Quick reply input, and the
// columns it takes, which are the input's left edge.
func quickReplyLabel() (string, int) {
	label := l10n.T("Quick reply:") + " "
	return label, chat.RawLine(label).Width()
}

// addDecisionCard lays out a Decision Card: header, everything it says, a
// status row, its own quick reply and its buttons. A chained Activity card
// has no header. It returns the quick reply's row.
func (c *streamContext) addDecisionCard(stream *priorityStream, index int, entry *NotificationEntry, active, chained bool) int {
	dashboard := c.dashboard
	state := &dashboard.notifications.decisions
	state.ensure()
	card := entry.decision
	blocked := dashboard.decisionBlocked(card)
	activity := !c.conversation && dashboard.PriorityTab() == PriorityTabActivity
	control := func(kind decisionControlKind) SurfaceControlDecision {
		return SurfaceControlDecision{DecisionID: card.DecisionID, Kind: kind, Conversation: c.conversation}
	}

	if !chained {
		stream.add(index, "", func(frame *chat.Frame, row uv.Rectangle) {
			if activity {
				drawActivityHeaderBand(frame, row)
			}
			palette := chat.ThemePalette()
			// Header: badge, origin, age and live state.
			workspace := entry.project
			if session := dashboard.state.Get().Sessions.GetShared(card.SessionID); session != nil {
				workspace = dashboard.workspaceDisplayName(session.WorkspaceID)
			}
			status, statusStyle := "", chat.Style{}
			switch {
			case dashboard.sessionIsWorking(card.SessionID):
				status, statusStyle = chat.ThemeGlyphs().Bullet+" "+l10n.T("working"), chat.Style{}.Foreground(palette.SessionActivity)
			}
			statusWidth := cellWidth(status)
			if statusWidth > 0 {
				statusWidth = min(statusWidth+1, row.Dx())
			}
			badge := " " + l10n.T("DECISION") + " "
			where := workspace
			if card.IsReviewCheckin() {
				badge = " " + l10n.F("Review check-in (round %d)", card.ReviewRound) + " "
				if card.ReviewRoot != "" {
					where = filepath.Base(card.ReviewRoot) + " · " + workspace
				}
			}
			age := decisionAge(c.now.UnixMilli(), card.CreatedAtMs)
			leftWidth := max(row.Dx()-statusWidth, 0)
			textStyle := chat.Style{}.Foreground(palette.Secondary).Add(chat.ModifierBold)
			var left chat.Line
			if activity {
				left = chat.LineFrom(
					chat.StyledSpan(entry.title+" ", textStyle),
					chat.StyledSpan(badge, chat.Style{}.Foreground(palette.Accent).Add(chat.ModifierBold)),
					chat.StyledSpan(fmt.Sprintf(" %s · %s", where, age), textStyle),
				)
				// Drop status before it can crowd out the session title.
				if leftWidth < cellWidth(entry.title)+1 {
					statusWidth = 0
					leftWidth = row.Dx()
				}
			} else {
				left = chat.LineFrom(chat.StyledSpan(badge, chat.FocusControl()),
					chat.StyledSpan(fmt.Sprintf(" %s · %s · %s", where, entry.title, age), textStyle))
			}
			area := uv.Rect(row.Min.X, row.Min.Y, leftWidth, 1)
			if !c.conversation && !activity {
				dashboard.surfaceForm.Register(c.cardControl(entry), chat.ControlKindButton{}, area, true)
			}
			frame.RenderWidget(chat.NewParagraph(chat.TextFrom(chat.TruncateLineToWidth(left, leftWidth))), area)
			if statusWidth > 0 {
				frame.RenderWidget(
					chat.NewParagraph(chat.TextFrom(chat.StyledLine(truncateToCells(status, statusWidth-1, TruncatePlain), statusStyle))),
					uv.Rect(row.Max.X-statusWidth+1, row.Min.Y, statusWidth-1, 1),
				)
			}
		})
	}

	body := dashboard.decisionBody(card, c.width)
	if activity && !active {
		var groups []activityPreviewGroup
		for i := 0; i < min(len(body), 5); {
			row := body[i]
			groups = append(groups, activityPreviewGroup{text: row.text, textHash: row.textHash, layout: *row.selectable})
			i += len(row.selectable.Rows())
		}
		c.addActivityPreview(stream, index, groups, len(body))
		return -1
	}

	for _, body := range body {
		stream.appendRow(streamRow{card: index, text: body.text, textHash: body.textHash, selectable: body.selectable, continuation: body.continuation, paint: func(frame *chat.Frame, row uv.Rectangle) {
			frame.RenderWidget(chat.NewParagraph(chat.TextFrom(body.line)), row)
			if body.control != nil {
				enabled := body.control.Kind == decisionControlQA || !blocked
				target := *body.control
				target.Conversation = c.conversation
				dashboard.surfaceForm.Register(target, chat.ControlKindButton{}, row, enabled)
			}
		}})
	}

	stream.add(index, "", func(frame *chat.Frame, row uv.Rectangle) {
		text, style := c.decisionStatusText(card, active)
		frame.RenderWidget(
			chat.NewParagraph(chat.TextFrom(chat.StyledLine(truncateToCells(text, row.Dx(), TruncatePlain), style))),
			row,
		)
	})

	replyRow := len(stream.rows)
	buttons := c.addDecisionReply(stream, index, entry, active, blocked)
	if card.IsReviewCheckin() {
		// Keep the longer check-in actions together above navigation.
		c.addButtonRows(stream, index, entry, buttons)
		buttons = nil
	}

	// Buttons: confirm a highlighted option, resume or open the session,
	// dismiss, skip.
	if _, choice, hasChoice := dashboard.selectedDecisionOption(card); hasChoice {
		buttons = append(buttons, streamButton{
			control(decisionControlConfirm),
			l10n.F("Confirm option %d", choice+1), !blocked,
		})
	}
	if !c.conversation && entry.item.Actions.OpenSession {
		buttons = append(buttons, streamButton{c.notificationControl(entry, CommandIdNotificationOpen), l10n.T("Go to Session"), true})
	}
	if (c.conversation || entry.item.Actions.Dismiss) && !card.IsReviewCheckin() {
		buttons = append(buttons, streamButton{control(decisionControlDismiss), l10n.T("Dismiss"), !blocked})
	}
	// Only the Notifications inbox defers; Activity keeps the order.
	if !c.conversation && entry.item.Actions.Skip {
		buttons = append(buttons, streamButton{c.notificationControl(entry, CommandIdNotificationSkip), l10n.T("Skip"), true})
	}
	c.addButtonRows(stream, index, entry, buttons)
	return replyRow
}

// addLoadingDecisionCard renders an inert placeholder in Notifications while a
// Decision Card's body streams independently from PriorityNotifications.
func (c *streamContext) addLoadingDecisionCard(stream *priorityStream, index int, entry *NotificationEntry) int {
	dashboard := c.dashboard
	stream.add(index, "", func(frame *chat.Frame, row uv.Rectangle) {
		palette := chat.ThemePalette()
		workspace := entry.project
		if session := dashboard.state.Get().Sessions.GetShared(entry.item.SessionID); session != nil {
			workspace = dashboard.workspaceDisplayName(session.WorkspaceID)
		}
		badge := " " + l10n.T("DECISION") + " "
		if entry.item.ReviewCheckin {
			badge = " " + l10n.T("Review check-in") + " "
		}
		age := decisionAge(c.now.UnixMilli(), entry.item.CreatedAtMs)
		textStyle := chat.Style{}.Foreground(palette.Secondary).Add(chat.ModifierBold)
		left := chat.LineFrom(
			chat.StyledSpan(badge, chat.FocusControl()),
			chat.StyledSpan(fmt.Sprintf(" %s · %s · %s", workspace, entry.title, age), textStyle),
		)
		dashboard.surfaceForm.Register(c.cardControl(entry), chat.ControlKindButton{}, row, true)
		frame.RenderWidget(chat.NewParagraph(chat.TextFrom(chat.TruncateLineToWidth(left, row.Dx()))), row)
	})
	c.addWrappedText(stream, index, entry.key(), "", l10n.T("Loading decision…"))
	var buttons []streamButton
	if entry.item.Actions.OpenSession {
		buttons = append(buttons, streamButton{c.notificationControl(entry, CommandIdNotificationOpen), l10n.T("Go to Session"), true})
	}
	if entry.item.Actions.Skip {
		buttons = append(buttons, streamButton{c.notificationControl(entry, CommandIdNotificationSkip), l10n.T("Skip"), true})
	}
	if len(buttons) > 0 {
		c.addButtonRows(stream, index, entry, buttons)
	}
	return -1
}

func (c *streamContext) addDecisionReply(stream *priorityStream, index int, entry *NotificationEntry, active, blocked bool) []streamButton {
	dashboard := c.dashboard
	state := &dashboard.notifications.decisions
	card := entry.decision
	// Both surfaces edit the same draft. The conversation has its own
	// navigation, so its controls must never change the Priority selection.
	var input SurfaceControl = c.cardReplyControl(entry)
	if c.conversation {
		input = SurfaceControlDecision{DecisionID: card.DecisionID, Conversation: true, Kind: decisionControlReply}
	}
	stream.add(index, "", func(frame *chat.Frame, row uv.Rectangle) {
		dashboard.surfaceForm.Register(input, chat.ControlKindButton{}, row, !blocked)
		label, labelWidth := quickReplyLabel()
		if labelWidth < row.Dx() {
			frame.RenderWidget(chat.NewParagraph(chat.RawText(label)).WithStyle(chat.Muted()),
				uv.Rect(row.Min.X, row.Min.Y, labelWidth, 1))
			row.Min.X += labelWidth
		}
		editor := dashboard.decisionReplyMut(card.DecisionID, card.SessionID).editor
		editing := dashboard.focus.quickReplyField()
		editor.DrawSingleLinePrompt(frame, row, editing && !blocked && active && c.focused && !dashboard.ModalOpen())
	})
	askLabel, steerLabel := l10n.T("Ask"), l10n.T("Steer")
	if card.IsReviewCheckin() {
		askLabel, steerLabel = l10n.T("Ask (keep paused)"), l10n.T("Steer & resume")
	}
	if flight, ok := state.inFlight[card.DecisionID]; ok {
		switch {
		case flight.done:
			steerLabel = l10n.T("Sent")
		case flight.question:
			askLabel = l10n.T("Sending…")
		default:
			steerLabel = l10n.T("Sending…")
		}
	}
	canSend := dashboard.decisionCanSend(card)
	steer := SurfaceControlDecision{DecisionID: card.DecisionID, Conversation: c.conversation, Kind: decisionControlSteer}
	ask := SurfaceControlDecision{DecisionID: card.DecisionID, Conversation: c.conversation, Kind: decisionControlAsk}
	return []streamButton{{ask, askLabel, canSend}, {steer, steerLabel, canSend}}
}

// notificationCardText is everything a notification card says above its
// buttons: unsent replies and errors, then the message, then why a form is not
// drawn here.
func (c *streamContext) notificationCardText(entry *NotificationEntry, active, inlineForm, formOpen, replyNotes bool) string {
	dashboard := c.dashboard
	pane := &dashboard.notifications
	text := dashboard.selectedNotificationText(entry)
	draftKey, sessionID := dashboard.quickReplyKey(entry)
	if dashboard.cardFormRequested(entry) {
		sessionID = dashboard.notificationFormDestination(entry)
	}
	replyError := ""
	// Unsent-reply notes are for a card that can be replied to.
	if reply, ok := pane.replies[draftKey]; ok && replyNotes && dashboard.priorityCanQuickReply(entry) {
		var messages []string
		if reply.error != nil {
			messages = append(messages, *reply.error)
		}
		for _, unsent := range reply.recoverable {
			shown := strings.ReplaceAll(unsent.text, "\n", "⏎")
			current := unsent.text == reply.editor.SingleLinePromptText()
			switch {
			case unsent.error != nil && current:
				messages = append(messages, l10n.F("Not sent: %s — %s; Enter sends this text.", shown, *unsent.error))
			case unsent.error != nil:
				messages = append(messages, l10n.F("Not sent: %s — %s; Alt+Enter restores; Enter sends restored text.", shown, *unsent.error))
			case current:
				messages = append(messages, l10n.F("Saved draft: %s; Enter sends this text.", shown))
			default:
				messages = append(messages, l10n.F("Saved draft: %s; Alt+Enter restores; Enter sends restored text.", shown))
			}
		}
		replyError = strings.Join(messages, "\n")
	}
	if errorText, ok := pane.priorityActionErrors[entry.item.ID]; ok {
		text = l10n.F("Could not clear: %s", errorText) + "\n" + text
	}
	if replyError != "" {
		text = fmt.Sprintf("%s\n%s", replyError, text)
	}
	if !dashboard.cardFormRequested(entry) || inlineForm {
		return text
	}
	if status, after := c.formStatusText(sessionID, active, formOpen); after {
		text += "\n" + status
	} else {
		text = status + "\n" + text
	}
	return text
}

// formStatusText says why a requested form is not drawn on this card, and
// whether that goes after the card's message rather than before it.
func (c *streamContext) formStatusText(sessionID string, active, formOpen bool) (string, bool) {
	dashboard := c.dashboard
	pane := &dashboard.notifications
	switch {
	case !active:
		return l10n.T("Click this card, or move to it with Alt+[ and Alt+], to answer the form here; or use Go to Session."), true
	case pane.formErrors[sessionID] != "":
		return l10n.F("Could not load form: %s. Use Go to Session to answer it there.", pane.formErrors[sessionID]), false
	case c.activeChat == nil && dashboard.SessionFailed(sessionID):
		// No attach will run for a failed session, so no attach error will
		// arrive either; say why instead of loading forever.
		return l10n.F("Could not load form: %s", dashboard.sessionFailureText(sessionID)), false
	case c.activeChat == nil && dashboard.PaneSessionIsSuspended(sessionID):
		return l10n.T("Could not load form: the session is suspended."), false
	case formOpen:
		// The question comes first: it is what a cramped card must keep.
		return l10n.T("Enlarge this pane to answer here, or use Go to Session."), true
	case c.activeChat == nil:
		return l10n.T("Loading form…"), false
	default:
		return l10n.T("Waiting for the session's form update…"), false
	}
}

// addNotificationCard lays out an ordinary card: header, message (or the form
// when it is the active card's and fits), quick reply and buttons. A chained
// Activity card has no header. It returns the quick reply's row, or -1.
func (c *streamContext) addNotificationCard(stream *priorityStream, index int, entry *NotificationEntry, active, chained bool) int {
	dashboard := c.dashboard
	formRequested := dashboard.cardFormRequested(entry)

	activity := dashboard.PriorityTab() == PriorityTabActivity
	if !chained {
		stream.add(index, "", func(frame *chat.Frame, row uv.Rectangle) {
			if activity {
				drawActivityHeaderBand(frame, row)
			}
			age := decisionAge(c.now.UnixMilli(), entry.item.CreatedAtMs)
			prefix := entry.marker()
			baseStyle := chat.Style{}.Foreground(chat.ThemePalette().Secondary).Add(chat.ModifierBold)
			suffix := fmt.Sprintf(" %s · %s · %s", entry.title, entry.project, age)
			if entry.project == "" {
				suffix = fmt.Sprintf(" %s · %s", entry.title, age)
			}
			var header chat.Line
			if entry.item.Kind == core.PriorityKindFailure && !entry.item.Historical {
				prefixStyle := chat.Style{}.Foreground(attentionColor(entry.failureAttentionLevel())).Add(chat.ModifierBold)
				header = chat.LineFrom(
					chat.StyledSpan(prefix, prefixStyle),
					chat.StyledSpan(suffix, baseStyle),
				)
			} else {
				header = chat.StyledLine(prefix+suffix, baseStyle)
			}
			headerWidth := row.Dx()
			area := uv.Rect(row.Min.X, row.Min.Y, headerWidth, 1)
			if !activity {
				dashboard.surfaceForm.Register(c.cardControl(entry), chat.ControlKindButton{}, area, true)
			}
			frame.RenderWidget(chat.NewParagraph(chat.TextFrom(header)), area)
		})
	}

	prefix := ""
	if activity && chained {
		prefix = entry.marker() + " "
	}
	if activity && !active {
		text := dashboard.selectedNotificationText(entry)
		c.addNotificationPreview(stream, index, entry.key(), prefix, text)
		return -1
	}

	// The form is answered inline only on the active card, only when the
	// holder chat has the published request selected, and only when it fits
	// the viewport.
	formOpen, inlineForm := false, false
	formHeight := 0
	if active && formRequested && c.activeChat != nil {
		publishedRequestID := ""
		if entry.item.Form != nil {
			publishedRequestID = entry.item.Form.RequestID
		}
		if c.activeChat.SelectElicitationRequest(publishedRequestID) {
			var natural int
			natural, formOpen = c.activeChat.ElicitationHeight(c.width)
			if formOpen && c.viewport.Dy() >= priorityFormChrome+priorityFormMinimum {
				inlineForm = true
				formHeight = min(max(natural, priorityFormMinimum), max(c.viewport.Dy()-priorityFormChrome-2, priorityFormMinimum))
			}
		}
	}
	if inlineForm {
		c.addFormBlock(stream, index, entry, dashboard.notificationFormDestination(entry), formHeight)
	} else {
		text := c.notificationCardText(entry, active, false, formOpen, true)
		c.addWrappedText(stream, index, entry.key(), prefix, text)
	}

	replyRow := -1
	if dashboard.priorityCanQuickReply(entry) {
		replyRow = len(stream.rows)
		stream.add(index, "", func(frame *chat.Frame, row uv.Rectangle) {
			c.drawNotificationReply(frame, row, entry, active)
		})
	}
	var buttons []streamButton
	if entry.item.Actions.OpenInNotifications && entry.item.DecisionID != "" {
		buttons = append(buttons, streamButton{
			c.notificationControl(entry, CommandIdNotificationOpenInNotifications),
			l10n.T("Open in Notifications"),
			dashboard.priorityCanOpenInNotifications(entry),
		})
	}
	if entry.item.Actions.OpenSession {
		buttons = append(buttons, streamButton{c.notificationControl(entry, CommandIdNotificationOpen), l10n.T("Go to Session"), true})
	}
	if entry.item.Actions.Suspend {
		buttons = append(buttons, streamButton{c.notificationControl(entry, CommandIdNotificationSuspend), l10n.T("Suspend"), true})
	}
	if entry.item.Actions.Dismiss {
		buttons = append(buttons, streamButton{c.notificationControl(entry, CommandIdNotificationClear), l10n.T("Dismiss"), dashboard.priorityCanDismiss(entry)})
	}
	if entry.item.Actions.IgnoreFollowUps {
		buttons = append(buttons, streamButton{c.notificationControl(entry, CommandIdNotificationIgnoreSession), l10n.T("Ignore"), true})
	}
	if entry.item.Actions.Skip {
		buttons = append(buttons, streamButton{c.notificationControl(entry, CommandIdNotificationSkip), l10n.T("Skip"), true})
	}
	if len(buttons) > 0 {
		c.addButtonRows(stream, index, entry, buttons)
	}
	return replyRow
}

// entryElicitationRequest is the pending request a card's form names, from
// the holder session's pending requests or, for a reviewer's question, the
// review that asked it; nil while neither has it.
func (d *DashboardState) entryElicitationRequest(sessionID, requestID string) *core.ElicitationRequest {
	role, inner, reviewer := wiretypes.ParseReviewerQuestionID(requestID)
	if detail := (*d.sessionDetails.Get())[sessionID]; detail != nil {
		for i := range detail.pendingElicitations {
			request := &detail.pendingElicitations[i]
			if request.ID == requestID || reviewer && request.ID == inner {
				return request
			}
		}
	}
	if reviewer {
		return d.sessionReviewerQuestion(sessionID, role, inner)
	}
	return nil
}

// addElicitationCard renders a structured question/permission in Notifications.
func (c *streamContext) addElicitationCard(stream *priorityStream, index int, entry *NotificationEntry, active bool) int {
	dashboard := c.dashboard
	sessionID := dashboard.notificationFormDestination(entry)
	requestID := ""
	if entry.item.Form != nil {
		requestID = entry.item.Form.RequestID
	}
	formOpen := false
	natural := 0
	if active && dashboard.cardFormRequested(entry) && c.activeChat != nil && c.activeChat.HasLiveComposer() && dashboard.ChatInputAvailable(sessionID) && c.activeChat.SelectElicitationRequest(requestID) {
		natural, formOpen = c.activeChat.ElicitationCardHeight(c.width)
	}
	permission := formOpen && c.activeChat.ElicitationIsToolPermission()
	headline := ""
	previewRequest := dashboard.entryElicitationRequest(sessionID, requestID)
	if previewRequest != nil {
		permission = previewRequest.ToolPermission != nil
		if previewRequest.Title != nil {
			headline = *previewRequest.Title
		}
	}

	// The request's title stays above its form while it is answered: the
	// borderless form draws the field and message, not the request title.
	height := 0
	if formOpen {
		minimum, _ := c.activeChat.ElicitationCardMinimum(c.width)
		chrome := priorityFormChrome + 2
		if headline != "" {
			chrome++
		}
		available := max(c.viewport.Dy()-chrome, 0)
		if available >= minimum {
			height = min(max(natural, minimum), available)
		}
	}
	showPreview := height == 0 && previewRequest != nil
	stream.add(index, "", func(frame *chat.Frame, row uv.Rectangle) {
		badge := " " + l10n.T("QUESTION") + " "
		badgeStyle := chat.FocusControl()
		if permission {
			badge = " " + l10n.T("PERMISSION") + " "
			badgeStyle = chat.Style{}.Foreground(chat.ThemePalette().Warning).Add(chat.ModifierBold)
		}
		status := ""
		style := chat.Style{}.Foreground(chat.ThemePalette().SessionActivity)
		if dashboard.PaneSessionIsSuspended(sessionID) {
			status = l10n.T(decisionSuspendedTag)
			style = chat.Style{}.Foreground(chat.ThemePalette().Warning)
		} else if dashboard.sessionIsWorking(sessionID) {
			status = chat.ThemeGlyphs().Bullet + " " + l10n.T("working")
		}
		statusWidth := 0
		if status != "" {
			statusWidth = min(cellWidth(status)+1, row.Dx())
		}
		leftWidth := max(row.Dx()-statusWidth, 0)
		age := decisionAge(c.now.UnixMilli(), entry.item.CreatedAtMs)
		left := chat.LineFrom(chat.StyledSpan(badge, badgeStyle), chat.StyledSpan(fmt.Sprintf(" %s · %s · %s", entry.project, entry.title, age), chat.Style{}.Foreground(chat.ThemePalette().Secondary).Add(chat.ModifierBold)))
		area := uv.Rect(row.Min.X, row.Min.Y, leftWidth, 1)
		control := c.cardControl(entry)
		dashboard.surfaceForm.Register(control, chat.ControlKindButton{}, area, true)
		frame.RenderWidget(chat.NewParagraph(chat.TextFrom(chat.TruncateLineToWidth(left, leftWidth))), area)
		if statusWidth > 0 {
			frame.RenderWidget(chat.NewParagraph(chat.TextFrom(chat.StyledLine(truncateToCells(status, statusWidth-1, TruncatePlain), style))), uv.Rect(row.Max.X-statusWidth+1, row.Min.Y, statusWidth-1, 1))
		}
	})
	if headline != "" {
		stream.addLine(index, chat.StyledLine(headline, chat.Style{}.Add(chat.ModifierBold)))
	}
	if height > 0 {
		c.addCardFormBlock(stream, index, entry, sessionID, height, true)
	} else if showPreview {
		if stream.previews == nil {
			stream.previews = make(map[int]priorityPreviewKey)
		}
		stream.previews[index] = priorityPreviewKey{card: entry.key(), sessionID: sessionID, requestID: requestID}
		rows := c.cachedElicitationPreview(entry, sessionID, requestID, *previewRequest)
		// The active card's status replaces the preview's "Click to answer"
		// hint, the last row. Loading and failure lead, where a tall card
		// revealed from its top shows them; the enlarge hint follows the
		// question, as in the fallback text.
		status, after := "", false
		if active {
			rows = rows[:len(rows)-1]
			status, after = c.formStatusText(sessionID, true, formOpen)
			if !after {
				c.addWrappedText(stream, index, entry.key(), "", status)
			}
		}
		for _, row := range rows {
			row.card = index
			stream.appendRow(row)
		}
		if active && after {
			c.addWrappedText(stream, index, entry.key(), "", status)
		}
	} else {
		c.addWrappedText(stream, index, entry.key(), "", c.notificationCardText(entry, active, false, formOpen, false))
	}
	stream.add(index, "", func(frame *chat.Frame, row uv.Rectangle) {
		// Go to Session leads: the row draws only the buttons that fit, and it
		// is the way to answer when the form itself does not fit.
		var buttons []streamButton
		if entry.item.Actions.OpenSession {
			buttons = append(buttons, streamButton{c.notificationControl(entry, CommandIdNotificationOpen), l10n.T("Go to Session"), true})
		}
		if dashboard.priorityCanResume(entry) {
			buttons = append(buttons, streamButton{c.notificationControl(entry, CommandIdNotificationResume), l10n.T("Resume"), true})
		}
		if entry.item.Actions.Skip {
			buttons = append(buttons, streamButton{c.notificationControl(entry, CommandIdNotificationSkip), l10n.T("Skip"), true})
		}
		c.drawButtons(frame, row, entry, buttons)
	})
	return -1
}

func activityHeaderBandStyle() chat.Style {
	if chat.ReverseVideo() {
		return chat.Style{}.Add(chat.ModifierReversed)
	}
	return chat.Style{}.Background(chat.ThemePalette().SurfaceRaised)
}

func drawActivityHeaderBand(frame *chat.Frame, row uv.Rectangle) {
	style := activityHeaderBandStyle()
	frame.RenderWidget(chat.NewParagraph(chat.RawText(strings.Repeat(" ", row.Dx()))).WithStyle(style), row)
}

type activityPreviewGroup struct {
	textHash uint64
	text     string
	layout   chat.SelectableText
}

// addActivityPreview paints cached rows and retains their copy metadata.
func (c *streamContext) addActivityPreview(stream *priorityStream, card int, groups []activityPreviewGroup, total int) {
	remaining := min(total, 5)
	for _, group := range groups {
		if remaining == 0 {
			break
		}
		lines := group.layout.Rows()
		count := min(len(lines), remaining)
		cut := total > 5 && count == remaining
		selected := group.layout.Prefix(count)
		selectionWidth := c.width
		if cut {
			marker := chat.ClipLineToWidth(chat.RawLine(chat.ThemeGlyphs().Ellipsis), c.width)
			selectionWidth = max(c.width-marker.Width(), 0)
			selected = selected.ClipLastRow(selectionWidth)
		}
		for i, line := range lines[:count] {
			if cut && i == count-1 {
				marker := chat.ClipLineToWidth(chat.RawLine(chat.ThemeGlyphs().Ellipsis), c.width)
				line = chat.ClipLineToWidth(line, selectionWidth)
				line.Spans = append(line.Spans, marker.Spans...)
			}
			row := streamRow{card: card, continuation: i > 0, paint: func(frame *chat.Frame, row uv.Rectangle) {
				frame.RenderWidget(chat.NewParagraph(chat.TextFrom(line)), row)
			}}
			if i == 0 {
				row.text = group.text
				row.textHash = group.textHash
				row.selectable = &selected
				row.selectionWidth = selectionWidth
			}
			stream.appendRow(row)
		}
		remaining -= count
	}
}

func (c *streamContext) addNotificationPreview(stream *priorityStream, card int, key priorityCardKey, prefix, text string) {
	wrapped := c.dashboard.wrappedNotificationText(key, prefix, text, c.width)
	var groups []activityPreviewGroup
	remaining := 5
	for i, part := range wrapped.parts {
		if remaining <= 0 {
			break
		}
		groups = append(groups, activityPreviewGroup{text: wrapped.logical[i], textHash: wrapped.hashes[i], layout: part})
		remaining -= len(part.Rows())
	}
	c.addActivityPreview(stream, card, groups, wrapped.rows)
}

// addWrappedText uses the cached layout for both paint and selection.
func (c *streamContext) addWrappedText(stream *priorityStream, card int, key priorityCardKey, prefix, text string) {
	wrapped := c.dashboard.wrappedNotificationText(key, prefix, text, c.width)
	for group, part := range wrapped.parts {
		for index, line := range part.Rows() {
			row := streamRow{card: card, continuation: index > 0, paint: func(frame *chat.Frame, row uv.Rectangle) {
				frame.RenderWidget(chat.NewParagraph(chat.TextFrom(line)), row)
			}}
			if index == 0 {
				row.text = wrapped.logical[group]
				row.textHash = wrapped.hashes[group]
				row.selectable = &wrapped.parts[group]
			}
			stream.appendRow(row)
		}
	}
}

// addFormBlock reserves height rows for the active card's inline form. Drawn
// live when the whole block is in view; otherwise its rows say so, since a form
// cut by the window cannot be answered.
func (c *streamContext) addFormBlock(stream *priorityStream, index int, entry *NotificationEntry, sessionID string, height int) {
	c.addCardFormBlock(stream, index, entry, sessionID, height, false)
}

func (c *streamContext) addCardFormBlock(stream *priorityStream, index int, entry *NotificationEntry, sessionID string, height int, borderless bool) {
	dashboard := c.dashboard
	pane := &dashboard.notifications
	start := len(stream.rows)
	message := ""
	if entry.item.Form != nil {
		message = entry.item.Form.Message
	}
	lines := wrappedRows(message, c.width)
	hint := chat.StyledLine(l10n.T("Scroll the form into view to answer it here, or use Go to Session."), chat.Muted())
	for offset := range height {
		switch {
		case offset == height-1:
			stream.addLine(index, hint)
		case offset < len(lines):
			stream.addLine(index, lines[offset])
		default:
			stream.addLine(index, chat.Line{})
		}
	}
	activeChat := c.activeChat
	stream.block = &streamBlock{start: start, height: height, live: func(frame *chat.Frame, body uv.Rectangle) {
		if !dashboard.ChatInputAvailable(sessionID) {
			activeChat.CancelComponentPointer()
		}
		var surfaces chat.FrameSurfaces
		if borderless {
			// The card's live form replaced its preview, whichever question it
			// now shows.
			state := &dashboard.notifications.priority
			if state.previewGesture != nil && (state.previewGesture.key.card == entry.key() || (state.previewGesture.cardSession != "" && state.previewGesture.cardSession == entry.item.SessionID)) {
				state.previewGesture.transitioned = true
			}
			if state.previewClick != nil && state.previewClick.matches(entry.key(), entry.item.SessionID) {
				state.previewClick.transitioned = true
			}
			surfaces = activeChat.DrawElicitationCardIn(frame, body, c.focused && !dashboard.ModalOpen())
		} else {
			surfaces = activeChat.DrawElicitationIn(frame, body, c.focused && !dashboard.ModalOpen())
		}
		var formText *notificationFormText
		if message, ok := activeChat.ElicitationMessageText(); ok {
			width := 0
			if surface := surfaces.Surface(chat.SurfaceIdElicitationMessage{}); surface != nil {
				width = surface.Rect.Dx()
			}
			formText = &notificationFormText{text: message, width: width, heading: activeChat.ElicitationPinnedHeading()}
		}
		sameText := (pane.formText == nil) == (formText == nil) && (formText == nil || *pane.formText == *formText)
		if !sameText {
			pane.formTextGeneration++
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
			{chat.SurfaceIdElicitationHeading{}, chat.SurfaceIdNotificationFormHeading(pane.formTextGeneration)},
			{chat.SurfaceIdElicitationMessage{}, chat.SurfaceIdNotificationFormText(pane.formTextGeneration)},
			{chat.SurfaceIdModalBody{}, chat.SurfaceIdNotificationFormBody(pane.formTextGeneration)},
		} {
			if surface := surfaces.Surface(mapping.source); surface != nil {
				copied := *surface
				copied.ID = mapping.target
				dashboard.frameSurfaces.Push(copied)
			}
		}
	}}
}

// drawNotificationReply draws a card's Quick reply row. Only the active card
// has a cursor, so a stream of cards has one.
func (c *streamContext) drawNotificationReply(
	frame *chat.Frame,
	row uv.Rectangle,
	entry *NotificationEntry,
	active bool,
) {
	dashboard := c.dashboard
	currentCard := entry.identity()
	draftKey, targetSession := dashboard.quickReplyKey(entry)
	// Only the active card makes an editor; the others show the draft they
	// already have.
	var reply *QuickReply
	if active {
		reply = dashboard.quickReplyMut(draftKey, targetSession)
	} else if existing, ok := dashboard.notifications.replies[draftKey]; ok {
		reply = existing
	}
	text := ""
	restoring := false
	var pending *ReplySubmission
	pendingCount := 0
	if reply != nil {
		text = reply.editor.SingleLinePromptText()
		_, restoring = reply.restoreCandidate()
		pendingCount = len(reply.pending)
		for index := range reply.pending {
			if reply.pending[index].text == text {
				pending = &reply.pending[index]
				break
			}
		}
	}
	var sendLabel string
	switch {
	case pending != nil && !pending.card.equal(&currentCard):
		sendLabel = " " + l10n.T("Sending earlier reply…") + " "
	case pending != nil:
		sendLabel = " " + l10n.T("Sending…") + " "
	case pendingCount > 0:
		sendLabel = " " + l10n.T("Send (reply in flight)") + " "
	default:
		sendLabel = " " + l10n.T("Send") + " "
	}
	canSend := pending == nil && strings.TrimSpace(text) != ""
	sendWidth := min(chat.RawLine(sendLabel).Width(), row.Dx())
	sendArea := uv.Rect(max(row.Max.X-sendWidth, 0), row.Min.Y, sendWidth, 1)
	restoreLabel := " " + l10n.T("Restore unsent") + " "
	restoreWidth := 0
	if restoring {
		restoreWidth = min(chat.RawLine(restoreLabel).Width(), max(sendArea.Min.X-row.Min.X, 0))
	}
	restoreArea := uv.Rect(max(sendArea.Min.X-restoreWidth, 0), row.Min.Y, restoreWidth, 1)
	if restoring && restoreWidth > 0 {
		c.registerControl(c.notificationControl(entry, CommandIdNotificationRestore), entry, restoreArea, true)
		frame.RenderWidget(
			chat.NewParagraph(chat.RawText(restoreLabel)).WithStyle(chat.Actionable().Patch(chat.Raised())),
			restoreArea,
		)
	}
	label, labelWidth := quickReplyLabel()
	frame.RenderWidget(
		chat.NewParagraph(chat.RawText(label)).WithStyle(chat.Muted()),
		uv.Rect(row.Min.X, row.Min.Y, min(labelWidth, row.Dx()), 1),
	)
	input := uv.Rect(
		min(row.Min.X+labelWidth, restoreArea.Min.X),
		row.Min.Y,
		max(restoreArea.Min.X-(row.Min.X+labelWidth+1), 0),
		1,
	)
	if reply != nil {
		reply.editor.DrawSingleLinePrompt(frame, input, active && c.focused && !dashboard.ModalOpen())
	}
	if input.Dx() > 0 {
		dashboard.surfaceForm.Register(c.cardReplyControl(entry), chat.ControlKindButton{}, input, true)
	}
	c.registerControl(c.notificationControl(entry, CommandIdNotificationSend), entry, sendArea, canSend)
	sendStyle := chat.Muted()
	if canSend {
		sendStyle = chat.Actionable().Patch(chat.Raised())
	}
	frame.RenderWidget(chat.NewParagraph(chat.RawText(sendLabel)).WithStyle(sendStyle), sendArea)
}

// wrappedRows is text as the rows a selection copies from, wrapped to width.
func wrappedRows(text string, width int) []chat.Line {
	var rows []chat.Line
	for _, line := range chat.MarkdownLines(text, width, chat.Style{}) {
		part := chat.NewSelectableStyledText(line.Line, width, line.ContinuationIndent)
		rows = append(rows, part.Rows()...)
	}
	return rows
}

// Reveal the draft and as many of its actions as fit, moving only as far
// as needed. On very short screens the editor itself takes priority.
func decisionReplyScroll(top, height, reply, end int) int {
	return min(reply, max(top, end-height))
}

// inlineDecisionPane owns the viewport and visible card identity. The inbox and session
// share the decision body, selection, disclosures and pending response.
type inlineDecisionPane struct {
	area              uv.Rectangle
	active            string // last painted decision, independent of layout and feed order
	step              int    // explicit previous/next request, applied on the next draw
	top, rows, height int
}

// Keep a reading row above the editor and as many complete buttons as
// fit. Leave overflow actions in the scrolling body. A wrapped button
// has one hitbox, so it must stay entirely in one region.
func (s *priorityStream) pinDecisionReply(reply, height int) []streamRow {
	end := min(len(s.rows), reply+height-1)
	if end < len(s.rows) {
		for s.rows[end].buttonContinuation {
			end--
		}
		footer := slices.Clone(s.rows[reply:end])
		s.rows = slices.Delete(s.rows, reply, end)
		return footer
	}
	if end-reply < height-1 {
		reply-- // room for the status above the editor
	}
	footer := s.rows[reply:]
	s.rows = s.rows[:reply]
	return footer
}

func (d *DashboardState) drawSessionDecisions(frame *chat.Frame, available uv.Rectangle) uv.Rectangle {
	id, ok := d.CurrentSessionID()
	// The lower half must fit a top border, a scrolling row and the draft.
	if !ok || available.Dy()/2 < 3 || available.Dx() < 5 {
		return available
	}
	if _, open := d.decisionSessions[id]; !open || !d.state.Get().Sessions.ContainsKey(id) {
		return available
	}
	var cards []*core.DecisionCard
	all := *d.decisionCards.Get()
	for i := range all {
		card := &all[i]
		if card.SessionID == id && card.Status == core.DecisionCardStatusOpen {
			cards = append(cards, card)
		}
	}
	if len(cards) == 0 {
		return available
	}
	pane := &d.inlineDecisions
	index := slices.IndexFunc(cards, func(card *core.DecisionCard) bool { return card.DecisionID == pane.active })
	if index < 0 {
		index = 0
	} else {
		index = min(max(0, index+pane.step), len(cards)-1)
	}
	pane.step = 0
	card := cards[index]
	if pane.active != card.DecisionID {
		d.notifications.scrollbar.Clear()
		d.notifications.decisions.qaArmed = ""
		d.focus = d.focus.tabStop()
		*pane = inlineDecisionPane{active: card.DecisionID}
	}
	focused := d.focus.tabStop() == FocusSessionDecisions
	panel := chat.Panel(focused).WithPadding(chat.Padding{Left: 1, Right: 1})
	ctx := streamContext{dashboard: d, conversation: true, focused: focused, width: panel.Inner(available).Dx(), now: d.now()}
	entry := d.decisionEntry(card)
	var stream priorityStream
	replyRow := ctx.addDecisionCard(&stream, 0, &entry, focused, false)
	upper, area := chat.SplitConversation(available, len(stream.rows)+2)
	if area.Dy() == 3 {
		panel = panel.WithBorders(chat.BordersAll &^ chat.BordersBottom)
	}
	pane.area = area
	body := panel.Inner(area)
	footer := stream.pinDecisionReply(replyRow, body.Dy())
	// The pinned footer changes the selectable row space as the pane resizes.
	stream.signature ^= priorityTextHash(card.DecisionID) ^ uint64(len(stream.rows))
	body.Max.Y -= len(footer)
	pane.rows, pane.height = len(stream.rows), body.Dy()
	pane.top = min(max(0, pane.top), pane.rows-pane.height)
	if d.focus == FocusDecisionButton {
		pane.top = stream.revealButton(pane.top, pane.height, replyRow, pane.rows)
	}
	frame.RenderWidget(panel, area)
	if len(cards) > 1 {
		d.drawCardSteps(frame, area, cardStepLabel(index, len(cards)), index, len(cards), pane.active)
	}
	paint := func(rows []streamRow, y int) {
		// Wrapped button hit areas must stay inside their own region.
		ctx.viewport = uv.Rect(body.Min.X, y, ctx.width, len(rows))
		for offset, row := range rows {
			row.paint(frame, uv.Rect(body.Min.X, y+offset, ctx.width, 1))
		}
	}
	paint(stream.rows[pane.top:pane.top+pane.height], body.Min.Y)
	paint(footer, body.Max.Y)
	registerPriorityText(frame, d, &stream, body, pane.top)
	d.drawCardScrollbar(frame, area, body, &stream, pane.top)
	return upper
}
