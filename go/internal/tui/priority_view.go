// Drawing the Priority viewport: the full-height deck of cards.
//
// The selected card is expanded, with its message or form, quick reply and
// buttons. The cards around it stay on screen as one-row previews that a
// click or a card-navigation key selects, so what else is waiting is never
// out of sight.

package tui

import (
	"fmt"
	"strings"
	"time"

	uv "github.com/charmbracelet/ultraviolet"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
)

// priorityExpandedMinimum is the rows the expanded card keeps before a
// preview may take one: six of chrome (header, margins, status, quick reply,
// buttons) and four of message.
const priorityExpandedMinimum = 10

// priorityMaxPreviewRows bounds the previews drawn around the expanded card,
// so a taller viewport grows the card rather than the list.
const priorityMaxPreviewRows = 6

// priorityFilterChips is the filter's two chips with their counts, or with the
// counts dropped when the title is too narrow for them.
func priorityFilterChips(width, waiting, decisions int) [2]string {
	full := [2]string{
		fmt.Sprintf(" %s (%d) ", PriorityFilterAll.label(), waiting),
		fmt.Sprintf(" %s (%d) ", PriorityFilterDecisions.label(), decisions),
	}
	if chat.RawLine(full[0]).Width()+chat.RawLine(full[1]).Width()+1 <= width {
		return full
	}
	return [2]string{" All ", " Decisions "}
}

// priorityWindow is how many deck cards fit a viewport innerHeight rows
// tall: the expanded one and the previews around it.
func priorityWindow(innerHeight, cards int) int {
	previewRows := min(priorityMaxPreviewRows, max(innerHeight-priorityExpandedMinimum, 0))
	if innerHeight > priorityExpandedMinimum {
		previewRows = min(previewRows, max(innerHeight/3, 1))
	}
	return min(cards, previewRows+1)
}

// renderPriority draws the Priority deck into area. chats are the warm
// conversations, which hold the forms an inline card answers.
func renderPriority(frame *chat.Frame, area uv.Rectangle, dashboard *DashboardState, chats map[string]*chat.ActiveChat) {
	pane := &dashboard.notifications
	state := &pane.priority
	pane.formArea = nil
	pane.controls = nil
	dashboard.notificationsArea = &area
	pane.priorityExpandedArea = nil
	focused := dashboard.focus == FocusNotifications

	deck := dashboard.priorityDeck()
	selected := dashboard.prioritySelectedIndex(deck)
	if len(deck) > 0 {
		dashboard.syncNotificationSelection(&deck[selected])
	} else {
		dashboard.syncNotificationSelection(nil)
	}
	presentation := notificationPresentation{selectionRevision: pane.selectionRevision, shown: true}
	if len(deck) > 0 {
		presentation.sessionID, presentation.decisionID = deck[selected].sessionID, deck[selected].decisionID()
	}
	pane.renderedPresentation = &presentation
	waiting := dashboard.PriorityWaiting()
	decisions := dashboard.priorityDecisionCount()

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
	title := fmt.Sprintf(" Priority (%d)%s ", waiting, clearingLabel)
	// stepStart is where the title's step buttons begin, counted from the
	// title's first cell; -1 while previews are the way to another card.
	stepStart := -1
	switch {
	case len(deck) > 1 && priorityWindow(max(area.Dy()-2, 0), len(deck)) == 1:
		// No preview row fits, so the title steps through the deck.
		lead := fmt.Sprintf(" Priority (%d)%s · ", waiting, clearingLabel)
		stepStart = chat.RawLine(lead).Width()
		title = fmt.Sprintf("%s‹ %d/%d › ", lead, selected+1, len(deck))
	case len(deck) > 1:
		title = fmt.Sprintf(" Priority (%d)%s · %d of %d ", waiting, clearingLabel, selected+1, len(deck))
	}

	// The filter chips sit in the title's right-hand end, clear of the
	// border's corner.
	chips := priorityFilterChips(area.Dx()-2-chat.RawLine(title).Width(), waiting, decisions)
	chipsWidth := chat.RawLine(chips[0]).Width() + 1 + chat.RawLine(chips[1]).Width()
	chipLine := func() chat.Line {
		spans := make([]chat.Span, 0, 3)
		for index, label := range chips {
			style := chat.Actionable().Background(chat.ThemePalette().Surface)
			if PriorityFilter(index) == state.filter {
				style = chat.ActiveControl()
			}
			if index > 0 {
				spans = append(spans, chat.RawSpan(" "))
			}
			spans = append(spans, chat.StyledSpan(label, style))
		}
		return chat.LineFrom(spans...).RightAligned()
	}
	var text string
	var activeChat *chat.ActiveChat
	block := chat.Panel(focused).WithTitle(chat.RawLine(title))
	if len(deck) > 0 {
		text = dashboard.selectedNotificationText(&deck[selected])
		if session, ok := dashboard.NotificationFormSession(); ok {
			activeChat = chats[session]
		}
		if errorText, ok := pane.errors[deck[selected].sessionID]; ok && activeChat != nil && activeChat.HasElicitation() {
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
		label := fmt.Sprintf("%d/%d", selected+1, len(deck))
		for _, step := range []struct {
			delta int
			at    int
		}{{-1, x}, {1, x + 2 + chat.RawLine(label).Width() + 1}} {
			dashboard.surfaceForm.Register(
				SurfaceControlPriority{Kind: priorityControlStep, Index: step.delta},
				chat.ControlKindButton{},
				uv.Rect(step.at, area.Min.Y, 1, 1),
				true,
			)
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

	// The window of the deck on screen: the selected card, expanded, and as
	// many of its neighbours as leave it room, one row each.
	window := priorityWindow(inner.Dy(), len(deck))
	top := min(max(state.top, 0), len(deck)-window)
	if selected < top {
		top = selected
	}
	if selected >= top+window {
		top = selected - window + 1
	}
	state.top = top
	expandedHeight := inner.Dy() - (window - 1)

	y := inner.Min.Y
	now := time.Now().UnixMilli()
	for index := top; index < top+window; index++ {
		entry := &deck[index]
		if index == selected {
			card := uv.Rect(inner.Min.X, y, inner.Dx(), expandedHeight)
			pane.priorityExpandedArea = &card
			renderPriorityCard(frame, card, dashboard, entry, text, activeChat, focused)
			y += expandedHeight
			continue
		}
		row := uv.Rect(inner.Min.X, y, inner.Dx(), 1)
		more := ""
		switch {
		case index == top && top > 0:
			more = fmt.Sprintf(" ▲%d", top)
		case index == top+window-1 && top+window < len(deck):
			more = fmt.Sprintf(" ▼%d", len(deck)-(top+window))
		}
		control := SurfaceControlPriority{Kind: priorityControlCard, SessionID: entry.sessionID, DecisionID: entry.decisionID()}
		dashboard.surfaceForm.Register(control, chat.ControlKindButton{}, row, true)
		style := chat.Muted()
		if dashboard.surfaceForm.IsArmed(control) {
			style = chat.Selection(true)
		}
		line := priorityPreviewLine(dashboard, entry, now, max(row.Dx()-chat.RawLine(more).Width(), 0))
		frame.RenderWidget(chat.NewParagraph(chat.TextFrom(line)).WithStyle(style), row)
		if more != "" {
			frame.RenderWidget(
				chat.NewParagraph(chat.RawText(more)).WithStyle(chat.Actionable()),
				uv.Rect(row.Max.X-chat.RawLine(more).Width(), row.Min.Y, chat.RawLine(more).Width(), 1),
			)
		}
		y++
	}
}

// renderPriorityEmpty says why the deck is empty, and when only the filter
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
	if dashboard.PriorityFilter() == PriorityFilterDecisions && waiting > 0 {
		lines = []chat.Line{chat.RawLine("No decisions are waiting")}
		hint := "Other updates need you"
		if waiting == 1 {
			hint = "One other update needs you"
		}
		if key, ok := dashboard.FirstKeyLabel(CommandIdPriorityFilter); ok {
			hint += fmt.Sprintf("; choose All (%s) to see them.", key)
		} else {
			hint += "; choose All to see them."
		}
		lines = append(lines, chat.StyledLine(hint, chat.Muted()))
	}
	frame.RenderWidget(chat.NewParagraph(chat.TextFrom(lines...)).WithStyle(chat.Muted()).WithWrap(chat.Wrap{Trim: true}), inner)
}

// priorityPreviewLine is a card that is not selected, in one row: what kind
// of card it is, whose, how old, and what it says.
func priorityPreviewLine(dashboard *DashboardState, entry *NotificationEntry, nowMs int64, width int) chat.Line {
	marker := entry.marker()
	var kind, summary string
	if card := entry.decision; card != nil {
		kind, summary = "DECISION", card.Headline
		if card.IsReviewCheckin() {
			kind = fmt.Sprintf("CHECK-IN r%d", card.ReviewRound)
		}
	}
	text := marker + " "
	if kind != "" {
		text += kind + " · "
	}
	text += entry.title + " · " + entry.project + " · " + decisionAge(nowMs, int64(entry.recency))
	if summary = strings.Join(strings.Fields(summary), " "); summary != "" {
		text += " — " + summary
	}
	return chat.RawLine(truncateToCells(text, width, TruncateSummary))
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
