// The cards of the Priority stream: how a Decision Card and an ordinary
// notification card lay out as rows. Activity cards preview their message unless active.

package tui

import (
	"fmt"
	"path/filepath"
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

// titleVisiblyShown reports whether a card header of availableWidth cells
// leaves enough room past prefixWidth to display a readable portion of the
// session title (instead of truncating it away behind a long badge/worktree
// prefix). When withEllipsis is true, truncation reserves the final cell for
// the ellipsis glyph.
func titleVisiblyShown(prefixWidth, titleWidth, fullWidth, availableWidth int, withEllipsis bool) bool {
	if titleWidth == 0 || availableWidth <= prefixWidth {
		return false
	}
	if fullWidth <= availableWidth {
		return true
	}
	budget := availableWidth
	if withEllipsis {
		budget = max(availableWidth-1, 0)
	}
	return budget-prefixWidth >= min(titleWidth, 4)
}

func (c *streamContext) predecessorVisiblyTitled(index int, chained bool) bool {
	return chained && index > 0 && index-1 < len(c.chainTitled) && c.chainTitled[index-1]
}

func (c *streamContext) markChainTitled(index int) {
	if index >= 0 && index < len(c.chainTitled) {
		c.chainTitled[index] = true
	}
}

// addDecisionCard lays out a Decision Card: header, everything it says, a
// status row, its own quick reply and its buttons. When chained is true
// (immediately following another card from the same session in Activity) and a
// visible predecessor in the viewport already displayed the session title, the
// repeated workspace and session title are omitted from the header. It returns
// the quick reply's row.
func (c *streamContext) addDecisionCard(stream *priorityStream, index int, entry *NotificationEntry, active, chained bool) int {
	dashboard := c.dashboard
	state := &dashboard.notifications.decisions
	state.ensure()
	card := entry.decision
	blocked := dashboard.decisionBlocked(card)
	cardControl := c.cardControl(entry)

	stream.add(index, "", func(frame *chat.Frame, row uv.Rectangle) {
		if dashboard.PriorityTab() == PriorityTabActivity {
			drawActivityHeaderBand(frame, row)
		}
		palette := chat.ThemePalette()
		// Header: badge, where it is from (unless a visible predecessor already named the session), how old it is, and the live state.
		workspace := entry.project
		if session := dashboard.state.Get().Sessions.GetShared(card.SessionID); session != nil {
			workspace = dashboard.workspaceDisplayName(session.WorkspaceID)
		}
		status, statusStyle := "", chat.Style{}
		switch {
		case card.Suspended:
			status, statusStyle = l10n.T(decisionSuspendedTag), chat.Style{}.Foreground(palette.Warning)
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
		omitTitle := c.predecessorVisiblyTitled(index, chained)
		prefix := fmt.Sprintf(" %s · ", where)
		meta := fmt.Sprintf("%s%s · %s", prefix, entry.title, age)
		if omitTitle {
			if card.IsReviewCheckin() && card.ReviewRoot != "" {
				meta = fmt.Sprintf(" %s · %s", filepath.Base(card.ReviewRoot), age)
			} else {
				meta = " " + age
			}
		}
		badgeStyle := chat.FocusControl()
		if dashboard.PriorityTab() == PriorityTabActivity {
			badgeStyle = chat.Style{}.Foreground(palette.Accent).Add(chat.ModifierBold)
		}
		left := chat.LineFrom(
			chat.StyledSpan(badge, badgeStyle),
			chat.StyledSpan(meta, chat.Style{}.Foreground(palette.Secondary).Add(chat.ModifierBold)),
		)
		if omitTitle || titleVisiblyShown(cellWidth(badge)+cellWidth(prefix), cellWidth(entry.title), left.Width(), leftWidth, true) {
			c.markChainTitled(index)
		}
		area := uv.Rect(row.Min.X, row.Min.Y, leftWidth, 1)
		c.dashboard.surfaceForm.Register(cardControl, chat.ControlKindButton{}, area, true)
		frame.RenderWidget(chat.NewParagraph(chat.TextFrom(chat.TruncateLineToWidth(left, leftWidth))), area)
		if statusWidth > 0 {
			frame.RenderWidget(
				chat.NewParagraph(chat.TextFrom(chat.StyledLine(truncateToCells(status, statusWidth-1, TruncatePlain), statusStyle))),
				uv.Rect(row.Max.X-statusWidth+1, row.Min.Y, statusWidth-1, 1),
			)
		}
	})

	body := dashboard.decisionBody(card, c.width)
	if dashboard.PriorityTab() == PriorityTabActivity && !active {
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
		stream.add(index, "", func(frame *chat.Frame, row uv.Rectangle) {
			frame.RenderWidget(chat.NewParagraph(chat.TextFrom(body.line)), row)
			if body.control != nil {
				enabled := body.control.Kind == decisionControlQA || !blocked
				dashboard.surfaceForm.Register(*body.control, chat.ControlKindButton{}, row, enabled)
			}
		})
	}

	stream.add(index, "", func(frame *chat.Frame, row uv.Rectangle) {
		flight, inFlight := state.inFlight[card.DecisionID]
		_, _, hasChoice := dashboard.selectedDecisionOption(card)
		text, style := decisionStatusText(dashboard, card, flight, inFlight, hasChoice, active)
		frame.RenderWidget(
			chat.NewParagraph(chat.TextFrom(chat.StyledLine(truncateToCells(text, row.Dx(), TruncatePlain), style))),
			row,
		)
	})

	// Quick reply: this card's own draft, answered through RespondDecision.
	replyRow := len(stream.rows)
	stream.add(index, "", func(frame *chat.Frame, row uv.Rectangle) {
		flight, inFlight := state.inFlight[card.DecisionID]
		reply := dashboard.decisionReplyMut(card.DecisionID, card.SessionID)
		canSend := !blocked && strings.TrimSpace(reply.editor.SingleLinePromptText()) != ""
		sendLabel := " " + l10n.T("Send") + " "
		switch {
		case inFlight && flight.done:
			sendLabel = " " + l10n.T("Sent") + " "
		case inFlight:
			sendLabel = " " + l10n.T("Sending…") + " "
		}
		sendWidth := min(chat.RawLine(sendLabel).Width(), row.Dx())
		sendArea := uv.Rect(max(row.Max.X-sendWidth, 0), row.Min.Y, sendWidth, 1)
		label, labelWidth := quickReplyLabel()
		frame.RenderWidget(
			chat.NewParagraph(chat.RawText(label)).WithStyle(chat.Muted()),
			uv.Rect(row.Min.X, row.Min.Y, min(labelWidth, row.Dx()), 1),
		)
		input := uv.Rect(row.Min.X+labelWidth, row.Min.Y, max(sendArea.Min.X-(row.Min.X+labelWidth+1), 0), 1)
		reply.editor.DrawSingleLinePrompt(frame, input, active && c.focused && !dashboard.ModalOpen())
		if input.Dx() > 0 && (!active || !c.focused) {
			dashboard.surfaceForm.Register(c.cardReplyControl(entry), chat.ControlKindButton{}, input, true)
		}
		c.registerControl(c.notificationControl(entry, CommandIdNotificationSend), entry, sendArea, canSend)
		sendStyle := chat.Muted()
		if canSend {
			sendStyle = chat.Actionable().Patch(chat.Raised())
		}
		frame.RenderWidget(chat.NewParagraph(chat.RawText(sendLabel)).WithStyle(sendStyle), sendArea)
	})

	// Buttons: confirm a highlighted option, resume or open the session,
	// dismiss, skip.
	stream.add(index, "", func(frame *chat.Frame, row uv.Rectangle) {
		var buttons []streamButton
		if _, choice, hasChoice := dashboard.selectedDecisionOption(card); hasChoice {
			buttons = append(buttons, streamButton{
				SurfaceControlDecision{DecisionID: card.DecisionID, Kind: decisionControlConfirm},
				l10n.F("Confirm option %d", choice+1), !blocked,
			})
		}
		if card.Suspended {
			buttons = append(buttons, streamButton{SurfaceControlDecision{DecisionID: card.DecisionID, Kind: decisionControlResume}, l10n.T("Resume"), true})
		}
		buttons = append(buttons, streamButton{c.notificationControl(entry, CommandIdNotificationOpen), l10n.T("Go to Session"), true})
		if !card.IsReviewCheckin() {
			buttons = append(buttons, streamButton{c.notificationControl(entry, CommandIdNotificationClear), l10n.T("Dismiss"), !blocked})
		}
		// Only the Decisions inbox defers; Activity keeps the order.
		if dashboard.PriorityTab() == PriorityTabDecisions {
			buttons = append(buttons, streamButton{c.notificationControl(entry, CommandIdNotificationSkip), l10n.T("Skip"), true})
		}
		c.drawButtons(frame, row, entry, buttons)
	})
	return replyRow
}

// notificationCardText is everything a notification card says above its
// buttons: unsent replies and errors, then the message, then why a form is not
// drawn here.
func (c *streamContext) notificationCardText(entry *NotificationEntry, active, inlineForm, formOpen, replyNotes bool) string {
	dashboard := c.dashboard
	pane := &dashboard.notifications
	text := dashboard.selectedNotificationText(entry)
	sessionID := dashboard.notificationDestination(entry)
	if dashboard.cardFormRequested(entry) {
		sessionID = dashboard.notificationFormDestination(entry)
	}
	replyError := ""
	// Unsent-reply notes are for a card that can be replied to.
	if reply, ok := pane.replies[sessionID]; ok && replyNotes && entry.allowsQuickReply() {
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
	if errorText, ok := pane.errors[entry.sessionID]; ok {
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
// when it is the active card's and fits), quick reply and buttons. When chained
// is true (immediately following another card from the same session in
// Activity) and a visible predecessor in the viewport already displayed the
// session title, the repeated session title and project are omitted from the
// header. It returns the quick reply's row, or -1.
func (c *streamContext) addNotificationCard(stream *priorityStream, index int, entry *NotificationEntry, active, chained bool) int {
	dashboard := c.dashboard
	cardControl := c.cardControl(entry)
	sessionID := dashboard.notificationDestination(entry)
	formRequested := dashboard.cardFormRequested(entry)

	activity := dashboard.PriorityTab() == PriorityTabActivity
	stream.add(index, "", func(frame *chat.Frame, row uv.Rectangle) {
		if activity {
			drawActivityHeaderBand(frame, row)
		}
		now := uint64(max(c.now.Unix(), 0))
		recencySeconds := entry.recency / 1_000
		age := l10n.T("age unknown")
		if recencySeconds != 0 {
			var elapsed uint64
			if now > recencySeconds {
				elapsed = now - recencySeconds
			}
			age = l10n.Count(elapsed, "%ds ago", "%ds ago", elapsed)
		}
		omitTitle := c.predecessorVisiblyTitled(index, chained)
		prefix := entry.marker() + " "
		if entry.workComplete != nil {
			prefix = l10n.T("Work complete") + " · "
		}
		headerText := fmt.Sprintf("%s%s · %s · %s", prefix, entry.title, entry.project, age)
		if omitTitle {
			headerText = fmt.Sprintf("%s%s", prefix, age)
		}
		header := chat.RawLine(headerText)
		headerWidth := c.drawMessageNavigation(frame, row, entry, active && c.focused, header.Width())
		if omitTitle || titleVisiblyShown(cellWidth(prefix), cellWidth(entry.title), header.Width(), headerWidth, false) {
			c.markChainTitled(index)
		}
		area := uv.Rect(row.Min.X, row.Min.Y, headerWidth, 1)
		if headerWidth > 0 {
			dashboard.surfaceForm.Register(cardControl, chat.ControlKindButton{}, area, true)
		}
		frame.RenderWidget(
			chat.NewParagraph(chat.TextFrom(header)).WithStyle(
				chat.Style{}.Foreground(chat.ThemePalette().Secondary).Add(chat.ModifierBold),
			),
			area,
		)
	})

	if activity && !active {
		c.addNotificationPreview(stream, index, entry.sessionID, dashboard.selectedNotificationText(entry))
		return -1
	}

	// The form is answered inline only on the active card, only when the
	// holder chat has the published request selected, and only when it fits
	// the viewport.
	formOpen, inlineForm := false, false
	formHeight := 0
	if active && formRequested && c.activeChat != nil {
		publishedRequestID := ""
		if entry.published != nil && entry.published.Form != nil {
			publishedRequestID = entry.published.Form.RequestID
		}
		if c.activeChat.SelectElicitationRequest(publishedRequestID) {
			var natural int
			natural, formOpen = c.activeChat.ElicitationHeight(c.width)
			if formOpen && c.height >= priorityFormChrome+priorityFormMinimum {
				inlineForm = true
				formHeight = min(max(natural, priorityFormMinimum), max(c.height-priorityFormChrome-2, priorityFormMinimum))
			}
		}
	}
	if inlineForm {
		c.addFormBlock(stream, index, entry, dashboard.notificationFormDestination(entry), formHeight)
	} else {
		c.addWrappedText(stream, index, entry.sessionID, c.notificationCardText(entry, active, false, formOpen, true))
	}

	replyRow := -1
	if !formRequested && entry.allowsQuickReply() {
		replyRow = len(stream.rows)
		stream.add(index, "", func(frame *chat.Frame, row uv.Rectangle) {
			c.drawNotificationReply(frame, row, entry, sessionID, active)
		})
	}
	// An ordinary card is a feed item: it offers the way to its session and,
	// on the Decisions tab, the deferral an elicitation shares with the
	// Decision Cards beside it. Inbox triage (clearing, ignoring) is gone.
	stream.add(index, "", func(frame *chat.Frame, row uv.Rectangle) {
		buttons := []streamButton{
			{c.notificationControl(entry, CommandIdNotificationOpen), l10n.T("Go to Session"), true},
		}
		if entry.workComplete != nil {
			buttons = append(buttons, streamButton{c.notificationControl(entry, CommandIdNotificationSuspend), l10n.T("Suspend"), true})
		}
		if entry.workComplete != nil || dashboard.entryIsGlideQuestion(entry) {
			buttons = append(buttons, streamButton{c.notificationControl(entry, CommandIdNotificationClear), l10n.T("Dismiss"), entry.target != nil && !dashboard.notificationTargetPending(entry.sessionID, entry.target)})
		}
		if dashboard.PriorityTab() == PriorityTabDecisions && dashboard.entryIsDecision(entry) {
			buttons = append(buttons, streamButton{c.notificationControl(entry, CommandIdNotificationSkip), l10n.T("Skip"), true})
		}
		c.drawButtons(frame, row, entry, buttons)
	})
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

// addElicitationCard renders a question in the Decisions stream.
func (c *streamContext) addElicitationCard(stream *priorityStream, index int, entry *NotificationEntry, active bool) int {
	dashboard := c.dashboard
	sessionID := dashboard.notificationFormDestination(entry)
	// The published form names the request, or, before any card is
	// published, the session's pending requests do.
	requestID, _ := dashboard.elicitationRequestID(entry.sessionID, entry.level, entry.published)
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
		available := max(c.height-chrome, 0)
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
		age := decisionAge(c.now.UnixMilli(), int64(entry.recency))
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
				c.addWrappedText(stream, index, sessionID, status)
			}
		}
		for _, row := range rows {
			row.card = index
			stream.appendRow(row)
		}
		if active && after {
			c.addWrappedText(stream, index, sessionID, status)
		}
	} else {
		c.addWrappedText(stream, index, entry.sessionID, c.notificationCardText(entry, active, false, formOpen, false))
	}
	stream.add(index, "", func(frame *chat.Frame, row uv.Rectangle) {
		// Go to Session leads: the row draws only the buttons that fit, and it
		// is the way to answer when the form itself does not fit.
		buttons := []streamButton{{c.notificationControl(entry, CommandIdNotificationOpen), l10n.T("Go to Session"), true}}
		if dashboard.PaneSessionIsSuspended(sessionID) {
			buttons = append(buttons, streamButton{c.notificationControl(entry, CommandIdNotificationResume), l10n.T("Resume"), true})
		}
		buttons = append(buttons, streamButton{c.notificationControl(entry, CommandIdNotificationSkip), l10n.T("Skip"), true})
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

func (c *streamContext) addNotificationPreview(stream *priorityStream, card int, sessionID, text string) {
	wrapped := c.dashboard.wrappedNotificationText(sessionID, text, c.width)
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
func (c *streamContext) addWrappedText(stream *priorityStream, card int, sessionID, text string) {
	wrapped := c.dashboard.wrappedNotificationText(sessionID, text, c.width)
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
	if card := entry.published; card != nil && card.Form != nil {
		message = card.Form.Message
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
			if state.previewGesture != nil && state.previewGesture.key.card == entry.key() {
				state.previewGesture.transitioned = true
			}
			if state.previewClick != nil && state.previewClick.card == entry.key() {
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
	sessionID string,
	active bool,
) {
	dashboard := c.dashboard
	currentCard := entry.identity()
	// Only the active card makes an editor; the others show the draft they
	// already have.
	var reply *QuickReply
	if active {
		reply = dashboard.quickReplyMut(sessionID)
	} else if existing, ok := dashboard.notifications.replies[sessionID]; ok {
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
	if input.Dx() > 0 && (!active || !c.focused) {
		dashboard.surfaceForm.Register(c.cardReplyControl(entry), chat.ControlKindButton{}, input, true)
	}
	c.registerControl(c.notificationControl(entry, CommandIdNotificationSend), entry, sendArea, canSend)
	sendStyle := chat.Muted()
	if canSend {
		sendStyle = chat.Actionable().Patch(chat.Raised())
	}
	frame.RenderWidget(chat.NewParagraph(chat.RawText(sendLabel)).WithStyle(sendStyle), sendArea)
}

// drawMessageNavigation draws a stacked card's `n of M` position and its Next
// and Previous buttons at the right of its header row, and returns how many
// columns the header text may keep.
func (c *streamContext) drawMessageNavigation(
	frame *chat.Frame,
	row uv.Rectangle,
	entry *NotificationEntry,
	focused bool,
	headerWidth int,
) int {
	dashboard := c.dashboard
	if entry.published == nil || entry.itemCount() == 0 ||
		(dashboard.PriorityTab() == PriorityTabDecisions && dashboard.entryIsElicitation(entry)) {
		return row.Dx()
	}
	index := dashboard.selectedNotificationItem(entry)
	position := l10n.F("%d of %d", index+1, entry.itemCount())
	positionWidth := chat.RawLine(position).Width()
	right := row.Max.X
	next := l10n.Tc("notification message", "Next")
	previous := l10n.Tc("notification message", "Previous")
	fullLabels := [2]string{" " + next + " Alt+PgDn ", " " + previous + " Alt+PgUp "}
	fullWidth := chat.RawLine(fullLabels[0]).Width() + chat.RawLine(fullLabels[1]).Width() + positionWidth + 1
	labels := [2]string{" " + next + " ", " " + previous + " "}
	if focused && row.Dx() >= headerWidth+fullWidth {
		labels = fullLabels
	}
	// One message has nowhere to go, so the buttons would only be noise.
	var buttons []CommandId
	if entry.itemCount() > 1 {
		buttons = []CommandId{CommandIdNotificationNextMessage, CommandIdNotificationPreviousMessage}
	}
	for index, command := range buttons {
		label := labels[index]
		width := chat.RawLine(label).Width()
		if max(right-row.Min.X, 0) < width+positionWidth+1 {
			continue
		}
		right -= width
		area := uv.Rect(right, row.Min.Y, width, 1)
		_, enabled := dashboard.notificationItemInDirection(entry, command)
		c.registerControl(c.notificationControl(entry, command), entry, area, enabled)
		style := chat.Muted()
		if enabled {
			style = chat.Actionable().Patch(chat.Raised())
		}
		frame.RenderWidget(chat.NewParagraph(chat.RawText(label)).WithStyle(style), area)
	}
	width := min(positionWidth, right-row.Min.X)
	right -= width
	frame.RenderWidget(chat.NewParagraph(chat.RawText(position)).WithStyle(chat.Muted()), uv.Rect(right, row.Min.Y, width, 1))
	return max(right-row.Min.X-1, 0)
}

// wrappedRows is text as the rows a selection copies from, wrapped to width.
func wrappedRows(text string, width int) []chat.Line {
	rows := chat.NewSelectableText(text, width)
	return rows.Rows()
}
