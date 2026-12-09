// Drawing the Priority viewport: one full-height stream of fully drawn cards.
//
// Every card is drawn at its full height, one under another, so nothing that
// is waiting is folded away. The stream is laid out as rows in a virtual
// column taller than the viewport; the viewport shows a window of it, which
// the wheel and the card-navigation keys move. A rail at the left of each card
// shows which one the keyboard is on.

package tui

import (
	"fmt"
	"strings"
	"time"

	uv "github.com/charmbracelet/ultraviolet"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
)

const (
	// priorityRailWidth is the rail at the left of every card row: a bar and
	// a space.
	priorityRailWidth = 2
	// priorityRightMargin keeps the text off the border and the scroll marks.
	priorityRightMargin = 1
	// priorityFormMinimum is the rows a form needs to be answered inline: its
	// two borders and one interior row.
	priorityFormMinimum = 3
	// priorityFormChrome is the rows of the card around the form: its header
	// and its buttons.
	priorityFormChrome = 2
)

// priorityTabChips is the tab's two chips with their counts, or with the
// counts dropped when the title is too narrow for them.
func priorityTabChips(width, waiting, decisions int) [2]string {
	full := [2]string{
		fmt.Sprintf(" %s (%d) ", PriorityTabActivity.label(), waiting),
		fmt.Sprintf(" %s (%d) ", PriorityTabDecisions.label(), decisions),
	}
	if chat.RawLine(full[0]).Width()+chat.RawLine(full[1]).Width()+1 <= width {
		return full
	}
	return [2]string{" " + PriorityTabActivity.label() + " ", " " + PriorityTabDecisions.label() + " "}
}

// streamRow is one row of the virtual stream.
type streamRow struct {
	// card is the deck position of the card the row belongs to, or -1 for the
	// chrome between cards.
	card int
	// text is the plain text of the logical line the row starts, when the row
	// can be selected and copied. A line that wraps takes several rows: the
	// first carries the text and the rest are continuation rows, so a copy
	// joins what wrapping split.
	text         string
	continuation bool
	// paint draws the row into the one-row rectangle of the stream's text
	// column. It runs only for a row in view, so the controls it registers are
	// the controls on screen.
	paint func(frame *chat.Frame, row uv.Rectangle)
}

// streamSpan is where one card sits in the stream.
type streamSpan struct {
	// start and end are the card's rows, end exclusive.
	start, end int
	// reveal is the first row to bring into view: the card's group header
	// when it opens a group, else its first row.
	reveal int
	// reply is the card's Quick Reply row, or -1.
	reply int
}

// streamBlock is an inline form: rows whose content is drawn live, as one
// block, when all of them are in view.
type streamBlock struct {
	start, height int
	live          func(frame *chat.Frame, area uv.Rectangle)
}

// priorityStream is the whole stream, laid out.
type priorityStream struct {
	rows  []streamRow
	spans []streamSpan
	block *streamBlock
}

func (s *priorityStream) add(card int, text string, paint func(*chat.Frame, uv.Rectangle)) {
	s.rows = append(s.rows, streamRow{card: card, text: text, paint: paint})
}

// addLine adds a row of styled text that cannot be selected.
func (s *priorityStream) addLine(card int, line chat.Line) {
	s.add(card, "", func(frame *chat.Frame, row uv.Rectangle) {
		frame.RenderWidget(chat.NewParagraph(chat.TextFrom(line)), row)
	})
}

// addText adds text, wrapped to width, as rows that can be selected. A hard
// line break starts a new logical line.
func (s *priorityStream) addText(card int, text string, width int) {
	for _, logical := range strings.Split(text, "\n") {
		for index, line := range wrappedRows(logical, width) {
			shown := ""
			if index == 0 {
				shown = logical
			}
			s.rows = append(s.rows, streamRow{card: card, text: shown, continuation: index > 0, paint: func(frame *chat.Frame, row uv.Rectangle) {
				frame.RenderWidget(chat.NewParagraph(chat.TextFrom(line)), row)
			}})
		}
	}
}

// streamContext is what laying out and drawing the stream's cards shares.
type streamContext struct {
	dashboard *DashboardState
	// width is the text column's width.
	width int
	// height is the viewport's.
	height int
	// focused is whether the keyboard is on Priority.
	focused bool
	// activeChat is the warm chat of the active card's form, or nil.
	activeChat *chat.ActiveChat
	now        time.Time
}

// registerControl registers a control of a card, drawn at rect. A button also
// takes the gesture a click on it will run, as it was when drawn.
func (c *streamContext) registerControl(control SurfaceControl, entry *NotificationEntry, rect uv.Rectangle, enabled bool) {
	dashboard := c.dashboard
	dashboard.surfaceForm.Register(control, chat.ControlKindButton{}, rect, enabled)
	if notification, ok := control.(SurfaceControlNotification); ok {
		dashboard.notifications.controls = append(
			dashboard.notifications.controls,
			dashboard.gestureForNotification(entry, notification.Command),
		)
	}
}

func (c *streamContext) notificationControl(entry *NotificationEntry, command CommandId) SurfaceControlNotification {
	return SurfaceControlNotification{Command: command, SessionID: entry.sessionID, DecisionID: entry.decisionID()}
}

func (c *streamContext) cardControl(entry *NotificationEntry) SurfaceControlPriority {
	return SurfaceControlPriority{Kind: priorityControlCard, SessionID: entry.sessionID, DecisionID: entry.decisionID()}
}

// cardReplyControl is the control over a card's Quick reply input. It is a
// control of its own: one control has one hitbox, so sharing the header's
// would move the header's hitbox onto the Quick reply row.
func (c *streamContext) cardReplyControl(entry *NotificationEntry) SurfaceControlPriority {
	control := c.cardControl(entry)
	control.Index = priorityCardReply
	return control
}

// button is one button of a card's last row.
type streamButton struct {
	control SurfaceControl
	label   string
	enabled bool
}

// drawButtons draws buttons along row, as many as fit.
func (c *streamContext) drawButtons(frame *chat.Frame, row uv.Rectangle, entry *NotificationEntry, buttons []streamButton) {
	x := row.Min.X
	for _, button := range buttons {
		width := chat.RawLine(button.label).Width() + 2
		if x+width > row.Max.X {
			break
		}
		area := uv.Rect(x, row.Min.Y, width, 1)
		c.registerControl(button.control, entry, area, button.enabled)
		style := chat.Muted()
		if button.enabled {
			style = chat.Actionable().Patch(chat.Raised())
		}
		frame.RenderWidget(chat.NewParagraph(chat.RawText(" "+button.label+" ")).WithStyle(style), area)
		x += width + 1
	}
}

// layoutPriorityStream lays out every card of the deck. On the Decisions tab a
// session's cards share one header row.
func layoutPriorityStream(c *streamContext, deck []NotificationEntry, active int) *priorityStream {
	dashboard := c.dashboard
	stream := &priorityStream{spans: make([]streamSpan, len(deck))}
	grouped := dashboard.PriorityTab() == PriorityTabDecisions
	for index := range deck {
		entry := &deck[index]
		opensGroup := grouped && (index == 0 || deck[index-1].sessionID != entry.sessionID)
		reveal := len(stream.rows)
		if index > 0 && !opensGroup {
			stream.addLine(-1, chat.StyledLine(strings.Repeat("─", c.width), chat.Muted()))
			reveal = len(stream.rows)
		}
		if opensGroup {
			count := 0
			for _, other := range deck[index:] {
				if other.sessionID != entry.sessionID {
					break
				}
				count++
			}
			title := fmt.Sprintf("%s · %s (%d)", entry.title, entry.project, count)
			stream.addLine(-1, chat.StyledLine(
				truncateToCells(title, c.width, TruncateSummary),
				chat.Style{}.Foreground(chat.ThemePalette().Secondary).Add(chat.ModifierBold),
			))
		}
		start := len(stream.rows)
		var reply int
		if entry.decision != nil {
			reply = c.addDecisionCard(stream, index, entry, index == active)
		} else {
			reply = c.addNotificationCard(stream, index, entry, index == active)
		}
		stream.spans[index] = streamSpan{start: start, end: len(stream.rows), reveal: reveal, reply: reply}
	}
	return stream
}

// renderPriority draws the Priority stream into area. chats are the warm
// conversations, which hold the forms an inline card answers.
func renderPriority(frame *chat.Frame, area uv.Rectangle, dashboard *DashboardState, chats map[string]*chat.ActiveChat) {
	pane := &dashboard.notifications
	state := pane.priority.current()
	pane.formArea = nil
	pane.controls = nil
	dashboard.notificationsArea = &area
	focused := dashboard.focus == FocusNotifications

	deck := dashboard.priorityDeck()
	active := dashboard.priorityActiveIndex(deck)
	if len(deck) > 0 {
		dashboard.syncNotificationSelection(&deck[active])
	} else {
		dashboard.syncNotificationSelection(nil)
	}
	dashboard.refreshNotificationItems(dashboard.displayableNotificationEntries())
	presentation := notificationPresentation{selectionRevision: pane.selectionRevision, shown: true}
	if len(deck) > 0 {
		presentation.sessionID, presentation.decisionID = deck[active].sessionID, deck[active].decisionID()
	}
	pane.renderedPresentation = &presentation
	waiting, decisions := dashboard.priorityCounts()

	clearing := 0
	for _, detail := range *dashboard.sessionDetails.Get() {
		if _, submitting := detail.notificationDismissal.(NotificationDismissalStateSubmitting); submitting {
			clearing++
		}
	}
	clearingLabel := ""
	if clearing > 0 {
		clearingLabel = " clearing…"
	}
	// On the Decisions tab the title steps from decision to decision; stepStart
	// is where its buttons begin, counted from the title's first cell, or -1.
	stepStart := -1
	title := fmt.Sprintf(" Priority (%d)%s ", waiting, clearingLabel)
	if dashboard.PriorityTab() == PriorityTabDecisions && len(deck) > 0 {
		lead := fmt.Sprintf(" Priority (%d)%s · ", waiting, clearingLabel)
		if len(deck) > 1 {
			stepStart = chat.RawLine(lead).Width()
			title = fmt.Sprintf("%s‹ %d/%d › ", lead, active+1, len(deck))
		} else {
			title = fmt.Sprintf("%s1/1 ", lead)
		}
	}

	// The tab chips sit in the title's right-hand end, clear of the border's
	// corner.
	chips := priorityTabChips(area.Dx()-2-chat.RawLine(title).Width(), waiting, decisions)
	chipsWidth := chat.RawLine(chips[0]).Width() + 1 + chat.RawLine(chips[1]).Width()
	chipLine := func() chat.Line {
		spans := make([]chat.Span, 0, 3)
		for index, label := range chips {
			style := chat.Actionable().Background(chat.ThemePalette().Surface)
			if PriorityTab(index) == dashboard.PriorityTab() {
				style = chat.ActiveControl()
			}
			if index > 0 {
				spans = append(spans, chat.RawSpan(" "))
			}
			spans = append(spans, chat.StyledSpan(label, style))
		}
		return chat.LineFrom(spans...).RightAligned()
	}
	var activeChat *chat.ActiveChat
	block := chat.Panel(focused).WithTitle(chat.RawLine(title))
	if len(deck) > 0 {
		if session, ok := dashboard.NotificationFormSession(); ok {
			activeChat = chats[session]
		}
		if errorText, ok := pane.errors[deck[active].sessionID]; ok && activeChat != nil && activeChat.HasElicitation() {
			block = block.WithTitleBottom(chat.StyledLine(
				fmt.Sprintf(" Could not clear: %s ", errorText),
				chat.Style{}.Foreground(chat.ThemePalette().Error),
			))
		}
	}
	if chipsWidth+chat.RawLine(title).Width()+2 <= area.Dx() {
		block = block.WithTitle(chipLine())
	} else {
		chipsWidth = 0
	}
	frame.RenderWidget(block, area)
	if chipsWidth > 0 {
		x := area.Max.X - 1 - chipsWidth
		for index, label := range chips {
			width := chat.RawLine(label).Width()
			dashboard.surfaceForm.Register(
				SurfaceControlPriority{Kind: priorityControlFilter, Index: index},
				chat.ControlKindButton{},
				uv.Rect(x, area.Min.Y, width, 1),
				true,
			)
			x += width + 1
		}
	}
	if stepStart >= 0 {
		// The title starts one cell in, after the border's corner.
		x := area.Min.X + 1 + stepStart
		label := fmt.Sprintf("%d/%d", active+1, len(deck))
		for _, step := range []struct {
			delta   int
			at      int
			glyph   string
			enabled bool
		}{
			{-1, x, "‹", active > 0},
			{1, x + 2 + chat.RawLine(label).Width() + 1, "›", active < len(deck)-1},
		} {
			rect := uv.Rect(step.at, area.Min.Y, 1, 1)
			dashboard.surfaceForm.Register(
				SurfaceControlPriority{Kind: priorityControlStep, Index: step.delta},
				chat.ControlKindButton{},
				rect,
				step.enabled,
			)
			style := chat.Muted()
			if step.enabled {
				style = chat.Actionable().Add(chat.ModifierBold)
			}
			frame.RenderWidget(chat.NewParagraph(chat.RawText(step.glyph)).WithStyle(style), rect)
		}
	}
	inner := block.Inner(area)
	if inner.Dy() == 0 || inner.Dx() == 0 {
		return
	}
	if len(deck) == 0 {
		renderPriorityEmpty(frame, inner, dashboard, waiting)
		return
	}

	context := &streamContext{
		dashboard:  dashboard,
		width:      max(inner.Dx()-priorityRailWidth-priorityRightMargin, 1),
		height:     inner.Dy(),
		focused:    focused,
		activeChat: activeChat,
		now:        time.Now(),
	}
	stream := layoutPriorityStream(context, deck, active)
	total := len(stream.rows)
	height := inner.Dy()

	// Bring the active card into view when asked to, with the least scrolling;
	// then keep the window inside the stream.
	if state.reveal {
		span := stream.spans[active]
		scroll := state.scroll
		inWindow := func(row int) bool { return row >= scroll && row < scroll+height }
		switch {
		case state.revealInput && span.reply >= 0 && inWindow(span.reply):
			// The person is typing in a Quick reply that is in view.
		case span.end-span.reveal <= height:
			scroll = min(max(scroll, span.end-height), span.reveal)
		default:
			// A card taller than the viewport opens at its top, unless its
			// top is already in view; typing keeps its Quick reply in view.
			if !inWindow(span.reveal) {
				scroll = span.reveal
			}
			if state.revealInput && span.reply >= scroll+height {
				scroll = max(span.reply+1-height, span.reveal)
			}
		}
		state.scroll = scroll
		state.reveal, state.revealInput = false, false
	}
	maxScroll := max(total-height, 0)
	state.scroll = min(max(state.scroll, 0), maxScroll)
	top := state.scroll

	textX := inner.Min.X + priorityRailWidth
	live := stream.block != nil && stream.block.start >= top && stream.block.start+stream.block.height <= top+height
	for offset := range min(height, total-top) {
		y := inner.Min.Y + offset
		row := &stream.rows[top+offset]
		if row.card >= 0 {
			rail, style := "│ ", chat.Muted()
			if row.card == active {
				rail, style = "┃ ", chat.Style{}.Foreground(chat.ThemePalette().Secondary)
				if focused {
					style = chat.Style{}.Foreground(chat.ThemePalette().Accent).Add(chat.ModifierBold)
				}
			}
			frame.RenderWidget(chat.NewParagraph(chat.RawText(rail)).WithStyle(style), uv.Rect(inner.Min.X, y, priorityRailWidth, 1))
		}
		if block := stream.block; live && top+offset >= block.start && top+offset < block.start+block.height {
			if top+offset == block.start {
				block.live(frame, uv.Rect(textX, y, context.width, block.height))
			}
			continue
		}
		if row.paint != nil {
			row.paint(frame, uv.Rect(textX, y, context.width, 1))
		}
	}
	if !live || stream.block == nil {
		registerPriorityText(frame, dashboard, stream, uv.Rect(textX, inner.Min.Y, context.width, height), top)
	}

	// Marks on the border say what lies beyond the window.
	mark := func(glyph string, y int) {
		frame.RenderWidget(
			chat.NewParagraph(chat.RawText(glyph)).WithStyle(chat.Actionable()),
			uv.Rect(area.Max.X-1, y, 1, 1),
		)
	}
	if top > 0 {
		mark("▲", inner.Min.Y)
	}
	if top < maxScroll {
		mark("▼", inner.Max.Y-1)
	}
}

// registerPriorityText makes the stream's message text selectable: one row
// space over the whole stream, so a selection can run from card to card.
func registerPriorityText(frame *chat.Frame, dashboard *DashboardState, stream *priorityStream, area uv.Rectangle, top int) {
	pane := &dashboard.notifications
	pane.formText = nil
	var source strings.Builder
	selectable := false
	for index := range stream.rows {
		if stream.rows[index].continuation {
			continue
		}
		if index > 0 {
			source.WriteByte('\n')
		}
		source.WriteString(stream.rows[index].text)
		selectable = selectable || stream.rows[index].text != ""
	}
	if !selectable {
		pane.textRows = nil
		return
	}
	if pane.textRows == nil || !pane.textRows.Matches(source.String(), area.Dx()) {
		pane.textGeneration++
		rows := chat.NewSelectableText(source.String(), area.Dx())
		pane.textRows = &rows
	}
	rows := pane.textRows.Rows()
	if len(rows) != len(stream.rows) {
		return
	}
	dashboard.frameSurfaces.Push(chat.SurfaceFrameScrollable(
		chat.SurfaceIdNotificationText(pane.textGeneration),
		area,
		top,
		len(rows),
	))
}

// renderPriorityEmpty says why the stream is empty, and when only the tab
// hides cards, how to see them.
func renderPriorityEmpty(frame *chat.Frame, inner uv.Rectangle, dashboard *DashboardState, waiting int) {
	lines := []chat.Line{chat.RawLine("Nothing needs you")}
	// With no live session the main area used to say how to start one, and
	// a person who lands here has the same need.
	if len(dashboard.orderedSessions()) == 0 {
		create, hasCreate := dashboard.FirstKeyLabel(CommandIdNewSessionWizard)
		sessions, hasSessions := dashboard.FirstKeyLabel(CommandIdResumeDialog)
		advice := "Create a session, or find an existing one, from the buttons at the left."
		if hasCreate && hasSessions {
			advice = fmt.Sprintf("Press %s to create a session or %s to find one.", create, sessions)
		}
		lines = append(lines, chat.Line{}, chat.RawLine("No live session in this workspace."), chat.RawLine(advice))
	}
	if dashboard.PriorityTab() == PriorityTabDecisions && waiting > 0 {
		lines = []chat.Line{chat.RawLine("No decisions are waiting")}
		hint := "Other updates need you"
		if waiting == 1 {
			hint = "One other update needs you"
		}
		if key, ok := dashboard.FirstKeyLabel(CommandIdPriorityFilter); ok {
			hint += fmt.Sprintf("; choose Activity (%s) to see them.", key)
		} else {
			hint += "; choose Activity to see them."
		}
		lines = append(lines, chat.StyledLine(hint, chat.Muted()))
	}
	frame.RenderWidget(chat.NewParagraph(chat.TextFrom(lines...)).WithStyle(chat.Muted()).WithWrap(chat.Wrap{Trim: true}), inner)
}

// waitingChipLabel is the `N waiting` chip drawn over a conversation while
// cards are waiting, empty when none are.
func (d *DashboardState) waitingChipLabel() string {
	if d.mainView != MainViewSession {
		return ""
	}
	count := d.PriorityWaiting()
	if count == 0 {
		return ""
	}
	return fmt.Sprintf(" %d waiting ", count)
}

// waitingChipReserve is the columns a conversation's title leaves clear for
// the `N waiting` chip.
func waitingChipReserve(d *DashboardState) int {
	if label := d.waitingChipLabel(); label != "" {
		return chat.RawLine(label).Width() + 1
	}
	return 0
}

// renderWaitingChip draws the `N waiting` chip at the right of a
// conversation's top border. A click shows Priority.
func renderWaitingChip(frame *chat.Frame, dashboard *DashboardState, transcript uv.Rectangle) {
	label := dashboard.waitingChipLabel()
	width := chat.RawLine(label).Width()
	if label == "" || transcript.Dx() < width+2 || transcript.Dy() == 0 {
		return
	}
	area := uv.Rect(transcript.Max.X-1-width, transcript.Min.Y, width, 1)
	control := SurfaceControlPriority{Kind: priorityControlWaiting}
	dashboard.surfaceForm.Register(control, chat.ControlKindButton{}, area, true)
	style := chat.Style{}.Foreground(attentionColor(AttentionLevelWaiting)).Bold().Patch(chat.Raised())
	if dashboard.surfaceForm.IsArmed(control) {
		style = chat.Selection(true)
	}
	frame.RenderWidget(chat.NewParagraph(chat.RawText(label)).WithStyle(style), area)
}
