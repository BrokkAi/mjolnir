// The cards of the Priority stream: what each kind of card is laid out from,
// and the rows that makes. Activity cards preview their message unless active.

package tui

import (
	"reflect"
	"slices"
	"strings"

	uv "github.com/charmbracelet/ultraviolet"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// cardShape is which layout a card gets.
type cardShape uint8

const (
	cardShapeNotification cardShape = iota
	cardShapeDecision
	cardShapeLoadingDecision
	cardShapeElicitation
)

// cardInputs is everything a card's rows are laid out from. Laying out
// (the cardLayout methods) reads nothing else, so rows are current exactly
// while their inputs are equal. The deck position and the stream row are not
// here either: a layout counts rows from the card's own first row, and stays
// good when the cards above come and go. What changes without moving a row
// (ages, live state, focus, drafts) is read by a row's paint when it is drawn.
type cardInputs struct {
	cardContent
	cardSurroundings
}

// cardContent is what the long part of a card is laid out from: the Decision
// Card's body when it has a decision, the question's preview when it has a
// request, else its message. It is laid out from this alone, so a card whose
// surroundings change keeps it.
type cardContent struct {
	cardContentFacts
	// These are compared by content. Each points to a copy: a kept layout
	// holds only its own card's data, never a pointer into a published list,
	// which would keep every card in that list. The copies of decision and
	// request are shallow, because nothing edits what is published.
	decision *core.DecisionCard
	previews []*decisionImage
	request  *core.ElicitationRequest
	draft    *chat.ElicitationDraft
}

// cardContentFacts are the content inputs compared with ==, so a new one is
// always compared.
type cardContentFacts struct {
	imageHeight int
	zoom        bool
	cardSurface
	prefix, text string
	// Markdown before and after the message, including the joining newlines.
	before, after string
}

// cardSurroundings contains the controls and presentation state around the
// retained text, including which decision controls are highlighted or open.
type cardSurroundings struct {
	shape cardShape
	key   priorityCardKey
	// conversation is the card in its session's pane, outside the stream.
	conversation bool
	chained      bool
	// preview clips the message to its first rows.
	preview bool

	actions      core.PriorityActions
	canReply     bool
	canOpenInbox bool
	canDismiss   bool

	// An interactive Decision Card's client-local state. expanded has one
	// byte for each context item, '1' when it is open.
	selected, expanded string
	blocked            bool

	// The buttons of an interactive Decision Card.
	canSend                  bool
	askSending, steerSending bool
	sent                     bool

	// The form of the active card, or the question the card previews.
	headline             string
	permission           bool
	formHeight           int
	formMessage          string
	status               string
	statusAfter          bool
	sessionID, requestID string
}

// cardSurface is what every card is laid out for. Layout code reads the theme,
// the symbols and the language from the process, not from here.
type cardSurface struct {
	width    int
	theme    core.UiTheme
	ascii    bool
	language l10n.Localizer
}

func (in *cardContent) equal(other *cardContent) bool {
	sameRequest := in.request == other.request || in.request != nil && other.request != nil && in.request.Equal(other.request)
	sameDraft := in.draft == other.draft || in.draft != nil && other.draft != nil && in.draft.Equal(other.draft)
	return in.cardContentFacts == other.cardContentFacts && slices.Equal(in.previews, other.previews) && sameRequest && sameDraft && reflect.DeepEqual(in.decision, other.decision)
}

func (in *cardInputs) equal(other *cardInputs) bool {
	return in.cardSurroundings == other.cardSurroundings && in.cardContent.equal(&other.cardContent)
}

// cardLayout is one card laid out: its rows, and what they were made from.
type cardLayout struct {
	inputs cardInputs
	rows   []streamRow
	// reply is the card's Quick reply row, or -1.
	reply int
	// image is the card's first row of image pixels, or -1.
	image int
	// content is the content the card last showed, or nil. A live form takes
	// its place without dropping it; shownContent says whether it is current.
	content *laidContent
	// block is the rows of the live form, or nil.
	block *streamBlock
	// text is the rows a selection copies from, one for each of rows.
	text       chat.SelectableText
	selectable bool
	// signature is text's, so a stream can tell whether what it copies
	// changed without reading it.
	signature uint64
}

// laidContent is a card's content laid out: its message, or the rows of its
// question or decision, and what they were made from.
type laidContent struct {
	from     cardContent
	message  wrappedText
	decision *decisionBody
	rows     []streamRow
}

func layoutContent(in *cardContent, previous *laidContent) *laidContent {
	content := &laidContent{from: *in}
	switch {
	case in.decision != nil:
		content.decision = &decisionBody{}
	case in.request != nil:
		content.rows = elicitationContentRows(in)
	default:
		var old *wrappedText
		if previous != nil && previous.from.cardSurface == in.cardSurface && previous.from.text == in.text {
			old = &previous.message
		}
		content.message = rewrapNotificationText(in.prefix, in.before+in.text+in.after, in.width, old)
	}
	return content
}

// shownContent is the card's content for a layout that shows it: the kept one
// when that was made from the same inputs, else a new one.
func (l *cardLayout) shownContent() *laidContent {
	if l.content == nil || !l.content.from.equal(&l.inputs.cardContent) {
		l.content = layoutContent(&l.inputs.cardContent, l.content)
	}
	return l.content
}

// layoutCard is the card laid out from inputs: previous, when that was made
// from the same inputs, else a new layout, which starts from the content
// previous kept.
func layoutCard(previous *cardLayout, inputs cardInputs) *cardLayout {
	if previous != nil && previous.inputs.equal(&inputs) {
		// The equal inputs may be a newer publication. Take them, so the next
		// comparison finds the same storage and need not read the text.
		previous.inputs = inputs
		return previous
	}
	l := &cardLayout{inputs: inputs, reply: -1, image: -1}
	if previous != nil {
		l.content = previous.content
	}
	switch inputs.shape {
	case cardShapeDecision:
		l.buildDecision()
	case cardShapeLoadingDecision:
		l.buildLoadingDecision()
	case cardShapeElicitation:
		l.buildElicitation()
	case cardShapeNotification:
		l.buildNotification()
	}
	l.text, l.selectable = joinRowText(l.rows, inputs.width)
	l.signature = l.text.CopySignature()
	return l
}

// joinRowText is the text of rows as a selection copies it.
func joinRowText(rows []streamRow, width int) (chat.SelectableText, bool) {
	var parts []chat.SelectableText
	selectable := false
	for index := range rows {
		row := &rows[index]
		if row.continuation {
			continue
		}
		if row.selectable != nil {
			parts = append(parts, *row.selectable)
		} else {
			parts = append(parts, chat.NewSelectableText(row.text, width))
		}
		selectable = selectable || row.text != ""
	}
	return chat.JoinSelectableTexts(width, parts...), selectable
}

// preview is the question the card previews, or nil.
func (l *cardLayout) preview() *priorityPreviewKey {
	if l.inputs.request == nil {
		return nil
	}
	return &priorityPreviewKey{card: l.inputs.key, sessionID: l.inputs.sessionID, requestID: l.inputs.requestID}
}

func (l *cardLayout) appendRow(row streamRow) { l.rows = append(l.rows, row) }

func (l *cardLayout) add(paint cardPaint) { l.appendRow(streamRow{paint: paint}) }

// addLine adds a row of styled text that cannot be selected.
func (l *cardLayout) addLine(line chat.Line) { l.add(paintLine(line)) }

func paintLine(line chat.Line) cardPaint {
	return func(_ *streamContext, _ *NotificationEntry, frame *chat.Frame, row uv.Rectangle) {
		frame.RenderWidget(chat.NewParagraph(chat.TextFrom(line)), row)
	}
}

type priorityPreviewKey struct {
	card                 priorityCardKey
	sessionID, requestID string
}

// elicitationContentRows is a snapshot of the question without its controls.
func elicitationContentRows(in *cardContent) []streamRow {
	rendered := chat.ElicitationPreview(*in.request, in.draft, in.width)
	var rows []streamRow
	for _, line := range rendered.Message {
		rows = append(rows, streamRow{text: line.Text, continuation: line.Continuation, paint: paintLine(line.Paint)})
	}
	for i := range rendered.Focus {
		rows = append(rows, streamRow{text: rendered.FocusText[i], continuation: rendered.FocusContinuation[i], paint: paintLine(rendered.Focus[i])})
	}
	for y := range rendered.Buffer.Bounds().Dy() {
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
		rows = append(rows, streamRow{text: strings.TrimRight(text.String(), " "), paint: func(_ *streamContext, _ *NotificationEntry, frame *chat.Frame, area uv.Rectangle) {
			for x := range area.Dx() {
				// A wide glyph's continuation column (width 0) belongs to the
				// glyph already copied; writing it would erase the glyph.
				if cell := rendered.Buffer.CellAt(x, y); cell != nil && cell.Width > 0 {
					frame.Buffer().SetCell(area.Min.X+x, area.Min.Y, cell)
				}
			}
		}})
	}
	for index := range rows {
		if row := &rows[index]; !row.continuation {
			part := chat.NewSelectableText(row.text, in.width)
			row.selectable = &part
		}
	}
	return rows
}

// quickReplyLabel is the label in front of a card's Quick reply input, and the
// columns it takes, which are the input's left edge.
func quickReplyLabel() (string, int) {
	label := l10n.T("Quick reply:") + " "
	return label, chat.RawLine(label).Width()
}

// inputs gathers what the entry's card is laid out from in the stream. It
// runs for every card in every frame, so it must do no layout work itself.
func (c *streamContext) inputs(entry *NotificationEntry, grouped, active, chained bool) cardInputs {
	switch {
	case grouped && entry.item.Kind == core.PriorityKindDecision && entry.decision != nil:
		return c.decisionInputs(entry)
	case grouped && entry.item.Kind == core.PriorityKindDecision:
		return c.newInputs(cardShapeLoadingDecision, entry)
	case grouped && entry.item.Kind == core.PriorityKindElicitation:
		return c.elicitationInputs(entry, active)
	default:
		return c.notificationInputs(entry, active, chained)
	}
}

func (c *streamContext) newInputs(shape cardShape, entry *NotificationEntry) cardInputs {
	var in cardInputs
	in.cardSurface = cardSurface{width: c.width, theme: c.theme, ascii: c.ascii, language: c.language}
	in.cardSurroundings = cardSurroundings{shape: shape, key: entry.key(), conversation: c.conversation, actions: entry.item.Actions}
	return in
}

func (c *streamContext) decisionInputs(entry *NotificationEntry) cardInputs {
	in := c.newInputs(cardShapeDecision, entry)
	state := &c.dashboard.notifications.decisions
	state.ensure()
	card := *entry.decision
	in.decision = &card
	in.previews = state.images.prepare(&card, c.conversation || c.isActive(entry), c.width, 2*c.viewport.Dy())
	if len(in.previews) > 0 {
		in.imageHeight = c.viewport.Dy()
		in.zoom = state.images.zoom == card.DecisionID && (c.conversation || c.isActive(entry))
	}
	in.selected = state.selected[card.DecisionID]
	if open := state.expanded[card.DecisionID]; len(open) > 0 {
		expanded := make([]byte, len(card.ContextQA))
		for index := range card.ContextQA {
			expanded[index] = '0'
			if open[decisionQAKey(card.ContextQA, index)] {
				expanded[index] = '1'
			}
		}
		in.expanded = string(expanded)
	}
	flight, blocked := state.inFlight[card.DecisionID]
	in.blocked = blocked
	in.sent = blocked && flight.done
	in.askSending = blocked && !flight.done && flight.question
	in.steerSending = blocked && !flight.done && !flight.question
	in.canSend = c.dashboard.decisionCanSend(&card)
	return in
}

// buildDecision lays out a Decision Card: header, everything it says, a
// status row, its own quick reply and its buttons.
func (l *cardLayout) buildDecision() {
	in := &l.inputs
	card := in.decision
	control := func(kind decisionControlKind) SurfaceControlDecision {
		return SurfaceControlDecision{DecisionID: card.DecisionID, Kind: kind, Conversation: in.conversation}
	}
	l.add((*streamContext).drawDecisionHeader)
	for _, section := range l.shownContent().decision.sections(in) {
		l.addDecisionRows(section)
	}
	l.add(func(c *streamContext, entry *NotificationEntry, frame *chat.Frame, row uv.Rectangle) {
		text, style := c.decisionStatusText(entry.decision, c.isActive(entry))
		frame.RenderWidget(
			chat.NewParagraph(chat.TextFrom(chat.StyledLine(truncateToCells(text, row.Dx(), TruncatePlain), style))),
			row,
		)
	})

	l.reply = len(l.rows)
	l.add((*streamContext).drawDecisionReply)
	askLabel, steerLabel := l10n.T("Ask"), l10n.T("Steer")
	if card.IsReviewCheckin() {
		askLabel, steerLabel = l10n.T("Ask (keep paused)"), l10n.T("Steer & resume")
	}
	switch {
	case in.sent:
		steerLabel = l10n.T("Sent")
	case in.askSending:
		askLabel = l10n.T("Sending…")
	case in.steerSending:
		steerLabel = l10n.T("Sending…")
	}
	buttons := []streamButton{{control(decisionControlAsk), askLabel, in.canSend}, {control(decisionControlSteer), steerLabel, in.canSend}}
	if card.IsReviewCheckin() {
		// Keep the longer check-in actions together above navigation.
		l.addButtonRows(buttons)
		buttons = nil
	}

	// Buttons: confirm a highlighted option, resume or open the session,
	// dismiss, skip.
	if _, choice, hasChoice := decisionOption(card, in.selected); hasChoice {
		buttons = append(buttons, streamButton{
			control(decisionControlConfirm),
			l10n.F("Confirm option %d", choice+1), !in.blocked,
		})
	}
	if !in.conversation && in.actions.OpenSession {
		buttons = append(buttons, l.command(CommandIdNotificationOpen, l10n.T("Go to Session"), true))
	}
	if (in.conversation || in.actions.Dismiss) && !card.IsReviewCheckin() {
		buttons = append(buttons, streamButton{control(decisionControlDismiss), l10n.T("Dismiss"), !in.blocked})
	}
	// Only the Notifications inbox defers; Activity keeps the order.
	if !in.conversation && in.actions.Skip {
		buttons = append(buttons, l.command(CommandIdNotificationSkip, l10n.T("Skip"), true))
	}
	l.addButtonRows(buttons)
}

// addDecisionRows registers options and context items when drawn.
func (l *cardLayout) addDecisionRows(rows []decisionRow) {
	for _, body := range rows {
		if l.image < 0 && len(body.strips) > 0 {
			l.image = len(l.rows)
		}
		enabled := body.control != nil && (body.control.Kind == decisionControlQA || !l.inputs.blocked)
		l.appendRow(streamRow{text: body.text, selectable: body.selectable, continuation: body.continuation, paint: func(c *streamContext, _ *NotificationEntry, frame *chat.Frame, row uv.Rectangle) {
			frame.RenderWidget(chat.NewParagraph(chat.TextFrom(body.line)), row)
			for _, strip := range body.strips {
				strip.draw(frame.Buffer(), row)
			}
			if body.control != nil {
				target := *body.control
				target.Conversation = c.conversation
				c.dashboard.surfaceForm.Register(target, chat.ControlKindButton{}, row, enabled)
			}
		}})
	}
}

// command is a button that runs a notification command on the card.
func (l *cardLayout) command(command CommandId, label string, enabled bool) streamButton {
	return streamButton{SurfaceControlNotification{Command: command, ItemID: string(l.inputs.key)}, label, enabled}
}

// Keep the ordinary header and its clipping behavior unless the short ID
// would be lost. Give up trailing metadata, then the workspace, then badge cells.
func (e *NotificationEntry) headerParts(width int, badge, before, after string) (string, string) {
	name := e.title
	if name.Suffix == "" {
		return badge, before + name.String() + after
	}
	room := width - cellWidth(badge) - cellWidth(before)
	if available := room - cellWidth(after); available > cellWidth(name.Suffix) {
		return badge, before + name.Fit(available, TruncatePlain) + after
	}
	if room < cellWidth(name.Suffix) {
		before = " "
		badge = truncateToCells(badge, max(0, width-cellWidth(name.Suffix)), TruncatePlain)
		if badge == "" {
			before = ""
		}
		room = width - cellWidth(badge) - cellWidth(before)
	}
	return badge, before + name.Fit(max(0, room), TruncatePlain)
}

func (e *NotificationEntry) badgedHeader(width int, badge string, style chat.Style, where, age string) chat.Line {
	badge, text := e.headerParts(width, badge, " "+where+" · ", " · "+age)
	return chat.LineFrom(chat.StyledSpan(badge, style), chat.StyledSpan(text, chat.Style{}.Foreground(chat.ThemePalette().Secondary).Add(chat.ModifierBold)))
}

// drawDecisionHeader draws the badge, origin, age and live state.
func (c *streamContext) drawDecisionHeader(entry *NotificationEntry, frame *chat.Frame, row uv.Rectangle) {
	dashboard, card := c.dashboard, entry.decision
	palette := chat.ThemePalette()
	workspace := entry.project
	if session := dashboard.state.Get().Sessions.GetShared(card.SessionID); session != nil {
		workspace = dashboard.workspaceDisplayName(session.WorkspaceID)
	}
	status, statusStyle := "", chat.Style{}
	if dashboard.sessionIsWorking(card.SessionID) {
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
			name, ok := core.ProjectFileName(card.ReviewRoot)
			if !ok {
				name = card.ReviewRoot
			}
			where = core.VisiblePath(name) + " · " + workspace
		}
	}
	leftWidth := max(row.Dx()-statusWidth, 0)
	left := entry.badgedHeader(leftWidth, badge, chat.FocusControl(), where, decisionAge(c.now.UnixMilli(), card.CreatedAtMs))
	area := uv.Rect(row.Min.X, row.Min.Y, leftWidth, 1)
	if !c.conversation {
		dashboard.surfaceForm.Register(c.cardControl(entry), chat.ControlKindButton{}, area, true)
	}
	frame.RenderWidget(chat.NewParagraph(chat.TextFrom(chat.TruncateLineToWidth(left, leftWidth))), area)
	if statusWidth > 0 {
		frame.RenderWidget(
			chat.NewParagraph(chat.TextFrom(chat.StyledLine(truncateToCells(status, statusWidth-1, TruncatePlain), statusStyle))),
			uv.Rect(row.Max.X-statusWidth+1, row.Min.Y, statusWidth-1, 1),
		)
	}
}

// buildLoadingDecision lays out an inert placeholder in Notifications while a
// Decision Card's body streams independently from PriorityNotifications.
func (l *cardLayout) buildLoadingDecision() {
	l.add(func(c *streamContext, entry *NotificationEntry, frame *chat.Frame, row uv.Rectangle) {
		dashboard := c.dashboard
		workspace := entry.project
		if session := dashboard.state.Get().Sessions.GetShared(entry.item.SessionID); session != nil {
			workspace = dashboard.workspaceDisplayName(session.WorkspaceID)
		}
		badge := " " + l10n.T("DECISION") + " "
		if entry.item.ReviewCheckin {
			badge = " " + l10n.T("Review check-in") + " "
		}
		age := decisionAge(c.now.UnixMilli(), entry.item.CreatedAtMs)
		left := entry.badgedHeader(row.Dx(), badge, chat.FocusControl(), workspace, age)
		dashboard.surfaceForm.Register(c.cardControl(entry), chat.ControlKindButton{}, row, true)
		frame.RenderWidget(chat.NewParagraph(chat.TextFrom(chat.TruncateLineToWidth(left, row.Dx()))), row)
	})
	l.addStatus(l10n.T("Loading decision…"))
	var buttons []streamButton
	if l.inputs.actions.OpenSession {
		buttons = append(buttons, l.command(CommandIdNotificationOpen, l10n.T("Go to Session"), true))
	}
	if l.inputs.actions.Skip {
		buttons = append(buttons, l.command(CommandIdNotificationSkip, l10n.T("Skip"), true))
	}
	l.addButtonRows(buttons)
}

func (c *streamContext) drawDecisionReply(entry *NotificationEntry, frame *chat.Frame, row uv.Rectangle) {
	dashboard, card := c.dashboard, entry.decision
	blocked := dashboard.decisionBlocked(card)
	// Both surfaces edit the same draft. The conversation has its own
	// navigation, so its controls must never change the Priority selection.
	var input SurfaceControl = c.cardReplyControl(entry)
	if c.conversation {
		input = SurfaceControlDecision{DecisionID: card.DecisionID, Conversation: true, Kind: decisionControlReply}
	}
	dashboard.surfaceForm.Register(input, chat.ControlKindButton{}, row, !blocked)
	label, labelWidth := quickReplyLabel()
	if labelWidth < row.Dx() {
		frame.RenderWidget(chat.NewParagraph(chat.RawText(label)).WithStyle(chat.Muted()),
			uv.Rect(row.Min.X, row.Min.Y, labelWidth, 1))
		row.Min.X += labelWidth
	}
	editor := dashboard.decisionReplyMut(card.DecisionID, card.SessionID).editor
	editing := dashboard.focus.quickReplyField()
	editor.DrawSingleLinePrompt(frame, row, editing && !blocked && c.isActive(entry) && c.focused && !dashboard.ModalOpen())
}

// Keep the message separate until layout. Status and errors can change how
// Markdown parses across the joining newlines.
func (c *streamContext) notificationCardText(in *cardInputs, entry *NotificationEntry, active, formOpen bool) {
	dashboard := c.dashboard
	pane := &dashboard.notifications
	in.text = dashboard.selectedNotificationText(entry)
	draftKey, sessionID := dashboard.quickReplyKey(entry)
	if dashboard.cardFormRequested(entry) {
		sessionID = dashboard.notificationFormDestination(entry)
	}
	replyError := ""
	// Unsent-reply notes are for a card that can be replied to.
	if reply, ok := pane.replies[draftKey]; ok && in.canReply {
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
	if replyError != "" {
		in.before = replyError + "\n"
	}
	if errorText, ok := pane.priorityActionErrors[entry.item.ID]; ok {
		in.before += l10n.F("Could not clear: %s", errorText) + "\n"
	}
	if dashboard.cardFormRequested(entry) {
		if status, after := c.formStatusText(sessionID, active, formOpen); after {
			in.after = "\n" + status
		} else {
			in.before = status + "\n" + in.before
		}
	}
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

// notificationInputs also points the active card's chat at its form.
func (c *streamContext) notificationInputs(entry *NotificationEntry, active, chained bool) cardInputs {
	dashboard := c.dashboard
	activity := dashboard.PriorityTab() == PriorityTabActivity
	in := c.newInputs(cardShapeNotification, entry)
	in.chained = chained
	if activity && chained {
		in.prefix = entry.marker() + " "
	}
	if activity && !active {
		in.preview = true
		in.text = dashboard.selectedNotificationText(entry)
		return in
	}

	// The form is answered inline only on the active card, only when the
	// holder chat has the published request selected, and only when it fits
	// the viewport.
	formOpen := false
	if active && dashboard.cardFormRequested(entry) && c.activeChat != nil && c.activeChat.SelectElicitationRequest(entry.item.Form.RequestID) {
		var natural int
		natural, formOpen = c.activeChat.ElicitationHeight(c.width)
		if formOpen && c.viewport.Dy() >= priorityFormChrome+priorityFormMinimum {
			in.formHeight = min(max(natural, priorityFormMinimum), max(c.viewport.Dy()-priorityFormChrome-2, priorityFormMinimum))
			in.formMessage = entry.item.Form.Message
		}
	}
	in.canReply = dashboard.priorityCanQuickReply(entry)
	if in.formHeight == 0 {
		c.notificationCardText(&in, entry, active, formOpen)
	}
	in.canOpenInbox = dashboard.priorityCanOpenInNotifications(entry)
	in.canDismiss = dashboard.priorityCanDismiss(entry)
	in.actions.OpenInNotifications = in.actions.OpenInNotifications && entry.item.DecisionID != ""
	return in
}

// buildNotification lays out an ordinary card: header, message (or the form
// when it is the active card's and fits), quick reply and buttons. A chained
// Activity card has no header.
func (l *cardLayout) buildNotification() {
	in := &l.inputs
	if !in.chained {
		l.add((*streamContext).drawNotificationHeader)
	}
	if in.preview {
		l.addMessagePreview()
		return
	}
	if in.formHeight > 0 {
		l.addFormBlock()
	} else {
		l.addMessage(&l.shownContent().message)
	}
	if in.canReply {
		l.reply = len(l.rows)
		l.add((*streamContext).drawNotificationReply)
	}
	var buttons []streamButton
	if in.actions.OpenInNotifications {
		buttons = append(buttons, l.command(CommandIdNotificationOpenInNotifications, l10n.T("Open in Notifications"), in.canOpenInbox))
	}
	if in.actions.OpenSession {
		buttons = append(buttons, l.command(CommandIdNotificationOpen, l10n.T("Go to Session"), true))
	}
	if in.actions.Suspend {
		buttons = append(buttons, l.command(CommandIdNotificationSuspend, l10n.T("Suspend"), true))
	}
	if in.actions.Dismiss {
		buttons = append(buttons, l.command(CommandIdNotificationClear, l10n.T("Dismiss"), in.canDismiss))
	}
	if in.actions.IgnoreFollowUps {
		buttons = append(buttons, l.command(CommandIdNotificationIgnoreSession, l10n.T("Ignore"), true))
	}
	if in.actions.Skip {
		buttons = append(buttons, l.command(CommandIdNotificationSkip, l10n.T("Skip"), true))
	}
	l.addButtonRows(buttons)
}

func (c *streamContext) drawNotificationHeader(entry *NotificationEntry, frame *chat.Frame, row uv.Rectangle) {
	activity := c.dashboard.PriorityTab() == PriorityTabActivity
	if activity {
		drawActivityHeaderBand(frame, row)
	}
	age := decisionAge(c.now.UnixMilli(), entry.item.CreatedAtMs)
	prefix := entry.marker()
	baseStyle := chat.Style{}.Foreground(chat.ThemePalette().Secondary).Add(chat.ModifierBold)
	tail := " · " + age
	if entry.project != "" {
		tail = " · " + entry.project + tail
	}
	prefix, suffix := entry.headerParts(row.Dx(), prefix, " ", tail)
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
		c.dashboard.surfaceForm.Register(c.cardControl(entry), chat.ControlKindButton{}, area, true)
	}
	frame.RenderWidget(chat.NewParagraph(chat.TextFrom(header)), area)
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

// elicitationInputs also points the active card's chat at its form.
func (c *streamContext) elicitationInputs(entry *NotificationEntry, active bool) cardInputs {
	dashboard := c.dashboard
	in := c.newInputs(cardShapeElicitation, entry)
	in.sessionID = dashboard.notificationFormDestination(entry)
	if entry.item.Form != nil {
		in.requestID = entry.item.Form.RequestID
	}
	formOpen := false
	natural := 0
	if active && dashboard.cardFormRequested(entry) && c.activeChat != nil && c.activeChat.HasLiveComposer() && dashboard.ChatInputAvailable(in.sessionID) && c.activeChat.SelectElicitationRequest(in.requestID) {
		natural, formOpen = c.activeChat.ElicitationCardHeight(c.width)
	}
	in.permission = formOpen && c.activeChat.ElicitationIsToolPermission()
	request := dashboard.entryElicitationRequest(in.sessionID, in.requestID)
	if request != nil {
		in.permission = request.ToolPermission != nil
		if request.Title != nil {
			in.headline = core.SanitizeTerminalLine(*request.Title)
		}
	}

	// The request's title stays above its form while it is answered: the
	// borderless form draws the field and message, not the request title.
	if formOpen {
		minimum, _ := c.activeChat.ElicitationCardMinimum(c.width)
		chrome := priorityFormChrome + 2
		if in.headline != "" {
			chrome++
		}
		if available := max(c.viewport.Dy()-chrome, 0); available >= minimum {
			in.formHeight = min(max(natural, minimum), available)
		}
	}
	switch {
	case in.formHeight > 0:
		if entry.item.Form != nil {
			in.formMessage = entry.item.Form.Message
		}
	case request != nil:
		copied := *request
		in.request = &copied
		in.draft = chat.ElicitationPreviewDraft(copied, c.chats[in.sessionID], in.requestID)
		if active {
			in.status, in.statusAfter = c.formStatusText(in.sessionID, true, formOpen)
		}
	default:
		c.notificationCardText(&in, entry, active, formOpen)
	}
	return in
}

// buildElicitation lays out a structured question or permission in
// Notifications.
func (l *cardLayout) buildElicitation() {
	in := &l.inputs
	permission, sessionID := in.permission, in.sessionID
	l.add(func(c *streamContext, entry *NotificationEntry, frame *chat.Frame, row uv.Rectangle) {
		c.drawElicitationHeader(entry, permission, sessionID, frame, row)
	})
	if in.headline != "" {
		l.addLine(chat.StyledLine(in.headline, chat.Style{}.Add(chat.ModifierBold)))
	}
	switch {
	case in.formHeight > 0:
		l.addFormBlock()
	case in.request != nil:
		// Loading and failure lead, where a tall card revealed from its top
		// shows them; the enlarge hint follows the question, as in the
		// fallback text.
		if in.status != "" && !in.statusAfter {
			l.addStatus(in.status)
		}
		rows := l.shownContent().rows
		if in.status != "" {
			// The active card's status replaces the preview's "Click to
			// answer" hint, the last row.
			rows = rows[:len(rows)-1]
		}
		for _, row := range rows {
			l.appendRow(row)
		}
		if in.status != "" && in.statusAfter {
			l.addStatus(in.status)
		}
	default:
		l.addMessage(&l.shownContent().message)
	}
	l.add(func(c *streamContext, entry *NotificationEntry, frame *chat.Frame, row uv.Rectangle) {
		// Go to Session leads: the row draws only the buttons that fit, and it
		// is the way to answer when the form itself does not fit.
		var buttons []streamButton
		if entry.item.Actions.OpenSession {
			buttons = append(buttons, streamButton{c.notificationControl(entry, CommandIdNotificationOpen), l10n.T("Go to Session"), true})
		}
		if c.dashboard.priorityCanResume(entry) {
			buttons = append(buttons, streamButton{c.notificationControl(entry, CommandIdNotificationResume), l10n.T("Resume"), true})
		}
		if entry.item.Actions.Skip {
			buttons = append(buttons, streamButton{c.notificationControl(entry, CommandIdNotificationSkip), l10n.T("Skip"), true})
		}
		c.drawButtons(frame, row, entry, buttons)
	})
}

func (c *streamContext) drawElicitationHeader(entry *NotificationEntry, permission bool, sessionID string, frame *chat.Frame, row uv.Rectangle) {
	dashboard := c.dashboard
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
	left := entry.badgedHeader(leftWidth, badge, badgeStyle, entry.project, age)
	area := uv.Rect(row.Min.X, row.Min.Y, leftWidth, 1)
	control := c.cardControl(entry)
	dashboard.surfaceForm.Register(control, chat.ControlKindButton{}, area, true)
	frame.RenderWidget(chat.NewParagraph(chat.TextFrom(chat.TruncateLineToWidth(left, leftWidth))), area)
	if statusWidth > 0 {
		frame.RenderWidget(chat.NewParagraph(chat.TextFrom(chat.StyledLine(truncateToCells(status, statusWidth-1, TruncatePlain), style))), uv.Rect(row.Max.X-statusWidth+1, row.Min.Y, statusWidth-1, 1))
	}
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

// previewTextRows is how many rows of its message an unselected Activity card
// shows.
const previewTextRows = 5

// addMessagePreview adds the first rows of the message, marked where it is cut.
func (l *cardLayout) addMessagePreview() {
	width := l.inputs.width
	wrapped := &l.shownContent().message
	remaining := min(wrapped.rows, previewTextRows)
	for group, part := range wrapped.parts {
		if remaining == 0 {
			break
		}
		lines := part.Rows()
		count := min(len(lines), remaining)
		cut := wrapped.rows > previewTextRows && count == remaining
		selected := part.Prefix(count)
		selectionWidth := width
		marker := chat.ClipLineToWidth(chat.RawLine(chat.ThemeGlyphs().Ellipsis), width)
		if cut {
			selectionWidth = max(width-marker.Width(), 0)
			selected = selected.ClipLastRow(selectionWidth)
		}
		for i, line := range lines[:count] {
			if cut && i == count-1 {
				line = chat.ClipLineToWidth(line, selectionWidth)
				line.Spans = append(line.Spans, marker.Spans...)
			}
			row := streamRow{continuation: i > 0, paint: paintLine(line)}
			if i == 0 {
				row.text = wrapped.logical[group]
				row.selectable = &selected
			}
			l.appendRow(row)
		}
		remaining -= count
	}
}

// addStatus adds a short text that is not the card's content.
func (l *cardLayout) addStatus(text string) {
	wrapped := wrapNotificationText("", text, l.inputs.width)
	l.addMessage(&wrapped)
}

func (l *cardLayout) addMessage(wrapped *wrappedText) {
	for group, part := range wrapped.parts {
		for index, line := range part.Rows() {
			row := streamRow{continuation: index > 0, paint: paintLine(line)}
			if index == 0 {
				row.text = wrapped.logical[group]
				row.selectable = &wrapped.parts[group]
			}
			l.appendRow(row)
		}
	}
}

// addFormBlock reserves rows for the active card's inline form. Drawn live
// when the whole block is in view; otherwise its rows say so, since a form
// cut by the window cannot be answered.
func (l *cardLayout) addFormBlock() {
	height := l.inputs.formHeight
	l.block = &streamBlock{start: len(l.rows), height: height}
	lines := wrappedRows(l.inputs.formMessage, l.inputs.width)
	hint := chat.StyledLine(l10n.T("Scroll the form into view to answer it here, or use Go to Session."), chat.Muted())
	for offset := range height {
		switch {
		case offset == height-1:
			l.addLine(hint)
		case offset < len(lines):
			l.addLine(lines[offset])
		default:
			l.addLine(chat.Line{})
		}
	}
}

// drawFormBlock draws the active card's live form over its reserved rows. A
// question's form has no border.
func (c *streamContext) drawFormBlock(entry *NotificationEntry, borderless bool, frame *chat.Frame, body uv.Rectangle) {
	dashboard, activeChat := c.dashboard, c.activeChat
	pane := &dashboard.notifications
	sessionID := dashboard.notificationFormDestination(entry)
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
}

// drawNotificationReply draws a card's Quick reply row. Only the active card
// has a cursor, so a stream of cards has one.
func (c *streamContext) drawNotificationReply(entry *NotificationEntry, frame *chat.Frame, row uv.Rectangle) {
	active := c.isActive(entry)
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
// It draws the text as a notification does (wrapNotificationText), escape
// sequences removed.
func wrappedRows(text string, width int) []chat.Line {
	var rows []chat.Line
	for _, part := range wrapNotificationText("", text, width).parts {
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
	// layout is the last layout of the active card, for layoutCard to reuse.
	layout *cardLayout
}

// Keep a reading row above the editor and as many complete buttons as
// fit. Leave overflow actions in the scrolling body. A wrapped button
// has one hitbox, so it must stay entirely in one region. It returns the
// scrolling rows and the pinned ones, leaving the card's own rows alone.
func pinDecisionReply(rows []streamRow, reply, height int) (body, footer []streamRow) {
	end := min(len(rows), reply+height-1)
	if end < len(rows) {
		for rows[end].buttonContinuation {
			end--
		}
		return slices.Concat(rows[:reply], rows[end:]), rows[reply:end]
	}
	if end-reply < height-1 {
		reply-- // room for the status above the editor
	}
	return rows[:reply], rows[reply:]
}

func (d *DashboardState) drawSessionDecisions(frame *chat.Frame, available uv.Rectangle) uv.Rectangle {
	id, ok := d.CurrentSessionID()
	// The lower half must fit a top border, a scrolling row and the draft.
	if !ok || available.Dy()/2 < 3 || available.Dx() < 5 {
		return available
	}
	if _, open := d.decisionCards.Get().sessions[id]; !open || !d.state.Get().Sessions.ContainsKey(id) {
		return available
	}
	var cards []*core.DecisionCard
	all := d.decisionCards.Get().list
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
	ctx := newStreamContext(d, panel.Inner(available).Dx(), focused)
	ctx.conversation = true
	_, ctx.viewport = chat.SplitConversation(available, available.Dy())
	entry := d.decisionEntry(card)
	if focused {
		ctx.active = entry.key()
	}
	pane.layout = layoutCard(pane.layout, ctx.decisionInputs(&entry))
	layout := pane.layout
	upper, area := chat.SplitConversation(available, len(layout.rows)+2)
	if area.Dy() == 3 {
		panel = panel.WithBorders(chat.BordersAll &^ chat.BordersBottom)
	}
	pane.area = area
	body := panel.Inner(area)
	rows, footer := pinDecisionReply(layout.rows, layout.reply, body.Dy())
	body.Max.Y -= len(footer)
	pane.rows, pane.height = len(rows), body.Dy()
	pane.top = min(max(0, pane.top), pane.rows-pane.height)
	switch {
	case layout.image >= 0 && d.notifications.decisions.images.takeReveal(card.DecisionID):
		pane.top = max(0, min(layout.image, pane.rows-pane.height))
	case d.focus == FocusDecisionButton && !d.zoomHoldsView(card.DecisionID):
		pane.top = ctx.revealButton(rows, min(layout.reply, len(rows)), 0, pane.top, pane.height)
	}
	frame.RenderWidget(panel, area)
	if len(cards) > 1 {
		d.drawCardSteps(frame, area, cardStepLabel(index, len(cards)), index, len(cards), pane.active)
	}
	paint := func(rows []streamRow, y int) {
		// Wrapped button hit areas must stay inside their own region.
		ctx.viewport = uv.Rect(body.Min.X, y, ctx.width, len(rows))
		for offset, row := range rows {
			row.paint(ctx, &entry, frame, uv.Rect(body.Min.X, y+offset, ctx.width, 1))
		}
	}
	paint(rows[pane.top:pane.top+pane.height], body.Min.Y)
	paint(footer, body.Max.Y)
	// The pinned footer changes the selectable row space as the pane resizes.
	signature := foldString(foldUint(layout.signature, uint64(len(rows))), card.DecisionID)
	registerPriorityText(d, signature, len(rows), body, pane.top, func() (chat.SelectableText, bool) {
		return joinRowText(rows, body.Dx())
	})
	d.drawCardScrollbar(frame, area, body, len(rows), pane.top)
	return upper
}
