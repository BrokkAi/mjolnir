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
	"slices"
	"strings"
	"time"

	uv "github.com/charmbracelet/ultraviolet"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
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
		fmt.Sprintf(" %s (%d) ", PriorityTabNotifications.label(), decisions),
	}
	if chat.RawLine(full[0]).Width()+chat.RawLine(full[1]).Width()+1 <= width {
		return full
	}
	return [2]string{" " + PriorityTabActivity.label() + " ", " " + PriorityTabNotifications.label() + " "}
}

// priorityVisibleEvent is an event's clipped viewport projection.
type priorityVisibleEvent struct {
	area      uv.Rectangle
	key       priorityCardKey
	sessionID string
	preview   *priorityPreviewKey
	reply     uv.Rectangle
}

// projectPriorityEvents clips the stream spans to the viewport once, for
// both pointer targeting and the title of a run whose heading scrolled away.
func projectPriorityEvents(deck []NotificationEntry, stream *priorityStream, area uv.Rectangle, width, top int, activity bool) ([]priorityVisibleEvent, string) {
	var events []priorityVisibleEvent
	origin := ""
	for index, span := range stream.spans {
		first, last := max(span.start, top), min(span.end, top+area.Dy())
		if first >= last {
			continue
		}
		visible := priorityVisibleEvent{key: deck[index].key(), sessionID: deck[index].item.SessionID, area: uv.Rect(area.Min.X, area.Min.Y+first-top, width+priorityRailWidth, last-first)}
		if key, ok := stream.previews[index]; ok {
			visible.preview = &key
		}
		if span.reply >= top && span.reply < top+area.Dy() {
			visible.reply = uv.Rect(area.Min.X, area.Min.Y+span.reply-top, width+priorityRailWidth, 1)
		}

		events = append(events, visible)
		if len(events) == 1 && activity && (span.start < top || (index > 0 && deck[index-1].item.SessionID == deck[index].item.SessionID)) {
			origin = core.SanitizeTerminalLine(deck[index].title)
		}
	}
	return events, origin
}

// streamRow is one row of the virtual stream.
type streamRow struct {
	// card is the deck position of the card the row belongs to, or -1 for the
	// chrome between cards.
	card int
	// chained marks the blank separator rows between adjacent cards of the same
	// session so the rail stays connected across the whitespace.
	chained bool
	// text is the plain text of the logical line the row starts, when the row
	// can be selected and copied. A line that wraps takes several rows: the
	// first carries the text and the rest are continuation rows, so a copy
	// joins what wrapping split.
	text               string
	continuation       bool
	selectable         *chat.SelectableText
	selectionWidth     int
	textHash           uint64
	focusedButton      bool
	buttonContinuation bool // part of the same wrapped hitbox as the previous row
	// paint draws the row into the one-row rectangle of the stream's text
	// column. It runs only for a row in view, so the controls it registers are
	// the controls on screen.
	paint          func(frame *chat.Frame, row uv.Rectangle)
	previewMessage bool
	previewPaint   chat.Line
	previewFocus   *chat.Line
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
	rows     []streamRow
	spans    []streamSpan
	block    *streamBlock
	previews map[int]priorityPreviewKey
	// signature hashes every row's card, continuation flag and text as the
	// stream is laid out, so registering the stream's text can tell an
	// unchanged deck from a changed one without rescanning it.
	signature uint64
}

// priorityTextHash lets cached layouts contribute long text to a signature once.
func priorityTextHash(text string) uint64 {
	hash := uint64(14695981039346656037)
	for i := range len(text) {
		hash ^= uint64(text[i])
		hash *= 1099511628211
	}
	return hash
}

// appendRow adds a row and folds it into the stream signature.
func (s *priorityStream) appendRow(row streamRow) {
	hash := s.signature
	mixByte := func(b byte) {
		hash ^= uint64(b)
		hash *= 1099511628211
	}
	mixUint := func(value uint64) {
		for range 8 {
			mixByte(byte(value))
			value >>= 8
		}
	}
	mixUint(uint64(int64(row.card)))
	if row.continuation {
		mixByte(1)
	} else {
		mixByte(0)
	}
	mixUint(uint64(row.selectionWidth))
	mixUint(uint64(len(row.text)))
	if row.textHash != 0 {
		mixUint(row.textHash)
	} else {
		for index := range len(row.text) {
			mixByte(row.text[index])
		}
	}
	s.signature = hash
	s.rows = append(s.rows, row)
}

func (s *priorityStream) add(card int, text string, paint func(*chat.Frame, uv.Rectangle)) {
	s.appendRow(streamRow{card: card, text: text, paint: paint})
}

// addLine adds a row of styled text that cannot be selected.
func (s *priorityStream) addLine(card int, line chat.Line) {
	s.add(card, "", func(frame *chat.Frame, row uv.Rectangle) {
		frame.RenderWidget(chat.NewParagraph(chat.TextFrom(line)), row)
	})
}

// streamContext is what laying out and drawing the stream's cards shares.
type streamContext struct {
	conversation bool
	dashboard    *DashboardState
	// width is the text column's width.
	width int
	// viewport clips controls that span multiple rows.
	viewport uv.Rectangle
	// focused is whether the keyboard is on Priority.
	focused bool
	// activeChat is the warm chat of the active card's form, or nil.
	activeChat *chat.ActiveChat
	chats      map[string]*chat.ActiveChat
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
	return SurfaceControlNotification{Command: command, ItemID: entry.item.ID}
}

func priorityCardControl(key priorityCardKey) SurfaceControlPriority {
	return SurfaceControlPriority{Kind: priorityControlCard, ItemID: string(key)}
}

func (c *streamContext) cardControl(entry *NotificationEntry) SurfaceControlPriority {
	return priorityCardControl(entry.key())
}

// cardReplyControl is the control over a card's Quick reply input. It is a
// control of its own: one control has one hitbox, so sharing the header's
// would move the header's hitbox onto the Quick reply row.
func (c *streamContext) cardReplyControl(entry *NotificationEntry) SurfaceControlPriority {
	control := c.cardControl(entry)
	control.Index = priorityCardReply
	return control
}

// streamButton is one action on a card.
type streamButton struct {
	control SurfaceControl
	label   string
	enabled bool
}

func (b streamButton) width() int { return cellWidth(b.label) + 2 }

func (c *streamContext) buttonFocused(b streamButton) bool {
	d := c.dashboard
	return b.enabled && (d.focus == FocusDecisionButton || d.focus == FocusPriorityButton) && b.control == d.notifications.decisions.button
}

func (c *streamContext) buttonStyle(b streamButton) chat.Style {
	if c.buttonFocused(b) {
		return chat.FocusControl()
	}
	if b.enabled {
		return chat.Actionable().Patch(chat.Raised())
	}
	return chat.Muted()
}

// addButtonRows packs whole buttons onto each row. A label wider than
// the pane wraps on its own, with one hitbox covering its visible rows.
func (c *streamContext) addButtonRows(stream *priorityStream, index int, entry *NotificationEntry, buttons []streamButton) {
	for len(buttons) > 0 {
		n, used := 0, 0
		for _, b := range buttons {
			width := b.width()
			if used+width > c.width {
				break
			}
			used += width + 1
			n++
		}
		if n > 0 {
			group := buttons[:n]
			paint := func(frame *chat.Frame, row uv.Rectangle) {
				c.drawButtons(frame, row, entry, group)
			}
			stream.appendRow(streamRow{card: index, focusedButton: slices.ContainsFunc(group, c.buttonFocused), paint: paint})
			buttons = buttons[n:]
			continue
		}

		b := buttons[0]
		buttons = buttons[1:]
		padding := min(1, (c.width-1)/2)
		lines := chat.WrapStyledLine(chat.RawLine(b.label), c.width-2*padding, 0)
		for i, line := range lines {
			paint := func(frame *chat.Frame, row uv.Rectangle) {
				visible := uv.Rect(row.Min.X, row.Min.Y-i, row.Dx(), len(lines)).Intersect(c.viewport)
				if row.Min.Y == visible.Min.Y {
					c.registerControl(b.control, entry, visible, b.enabled)
				}
				label := strings.Repeat(" ", padding) + line.String()
				frame.RenderWidget(chat.NewParagraph(chat.RawText(label)).WithStyle(c.buttonStyle(b)), row)
			}
			stream.appendRow(streamRow{card: index, buttonContinuation: i > 0, focusedButton: c.buttonFocused(b), paint: paint})
		}
	}
}

// Show the whole focused button when possible, otherwise its first row.
// Pinned buttons are outside the scrolling rows and need no adjustment.
func (s *priorityStream) revealButton(top, height, start, end int) int {
	for i := start; i < end; i++ {
		if s.rows[i].focusedButton {
			last := i + 1
			for last < end && s.rows[last].buttonContinuation {
				last++
			}
			return min(i, max(top, last-height))
		}
	}
	return top
}

// drawButtons draws buttons along row, as many as fit.
func (c *streamContext) drawButtons(frame *chat.Frame, row uv.Rectangle, entry *NotificationEntry, buttons []streamButton) {
	x := row.Min.X
	for _, button := range buttons {
		width := button.width()
		if x+width > row.Max.X {
			break
		}
		area := uv.Rect(x, row.Min.Y, width, 1)
		c.registerControl(button.control, entry, area, button.enabled)
		frame.RenderWidget(chat.NewParagraph(chat.RawText(" "+button.label+" ")).WithStyle(c.buttonStyle(button)), area)
		x += width + 1
	}
}

// fnvOffsetBasis64 is the 64-bit FNV-1a offset basis. Starting at zero
// would leave any number of leading all-zero rows (card 0, non-continuation,
// empty text) hashing to zero, colliding different row counts.
const fnvOffsetBasis64 uint64 = 14695981039346656037

// priorityCardGap is the number of blank rows between adjacent cards.
const priorityCardGap = 2

// layoutPriorityStream lays out every card of the deck. Whitespace separates
// cards (no horizontal rules). On the Decisions tab a session's cards share one
// header row; on Activity adjacent cards from the same session chain together
// without repeating the session title.
func layoutPriorityStream(c *streamContext, deck []NotificationEntry, active int) *priorityStream {
	dashboard := c.dashboard
	stream := &priorityStream{
		spans:     make([]streamSpan, len(deck)),
		signature: fnvOffsetBasis64,
	}
	grouped := dashboard.PriorityTab() == PriorityTabNotifications
	for index := range deck {
		entry := &deck[index]
		sameSession := index > 0 && deck[index-1].item.SessionID == entry.item.SessionID
		opensGroup := grouped && !sameSession
		chained := !grouped && sameSession
		if index > 0 {
			for range priorityCardGap {
				stream.appendRow(streamRow{card: -1, chained: sameSession})
			}
		}
		reveal := len(stream.rows)
		if opensGroup {
			count := 0
			for _, other := range deck[index:] {
				if other.item.SessionID != entry.item.SessionID {
					break
				}
				count++
			}
			title := fmt.Sprintf("%s · %s (%d)", entry.title, entry.project, count)
			if entry.project == "" {
				title = fmt.Sprintf("%s (%d)", entry.title, count)
			}
			stream.addLine(-1, chat.StyledLine(
				truncateToCells(title, c.width, TruncateSummary),
				chat.Style{}.Foreground(chat.ThemePalette().Secondary).Add(chat.ModifierBold),
			))
		}
		start := len(stream.rows)
		var reply int
		switch {
		case grouped && entry.item.Kind == core.PriorityKindDecision && entry.decision != nil:
			reply = c.addDecisionCard(stream, index, entry, index == active, chained)
		case grouped && entry.item.Kind == core.PriorityKindDecision:
			reply = c.addLoadingDecisionCard(stream, index, entry)
		case grouped && entry.item.Kind == core.PriorityKindElicitation:
			reply = c.addElicitationCard(stream, index, entry, index == active)
		default:
			reply = c.addNotificationCard(stream, index, entry, index == active, chained)
		}

		stream.spans[index] = streamSpan{start: start, end: len(stream.rows), reveal: reveal, reply: reply}
	}
	return stream
}

// settlePriorityView lays the stream out, decides what the window shows, and
// returns the card the keyboard is on, which is always one the window shows.
// It runs before anything is drawn, so the header, the rail and the input all
// agree on the card.
func (d *DashboardState) settlePriorityView(
	chats map[string]*chat.ActiveChat,
	deck []NotificationEntry,
	active int,
	inner uv.Rectangle,
	focused bool,
) (int, *streamContext, *priorityStream, int, int) {
	state := d.notifications.priority.current()
	activity := d.PriorityTab() == PriorityTabActivity
	opening := !state.opened
	if state.reveal {
		state.collapsed = false
	}
	// Whether the person is still on the card they chose, and whether they
	// asked the window to move, decide below what a window that has left
	// the active card does.
	live := state.active != nil && *state.active == deck[active].key()
	scrolled := state.scrollPending || state.scrollToEnd
	// A resolved active card leaves the last card standing in for it. That
	// stand-in is the card the keyboard is on now: a newer card arriving
	// below must not take its place.
	// After a deselect the remembered card is only a position: when it goes,
	// its stand-in takes the position and nothing becomes selected.
	if key := deck[active].key(); state.active != nil && *state.active != key {
		state.active = &key
	}
	height := inner.Dy()
	layout := func(active int) (*streamContext, *priorityStream) {
		context := &streamContext{
			dashboard: d,
			chats:     chats,
			width:     max(inner.Dx()-priorityRailWidth-priorityRightMargin, 1),
			viewport:  inner,
			focused:   focused,
			now:       d.now(),
		}
		if session, ok := d.NotificationFormSession(); ok {
			context.activeChat = chats[session]
		}
		selected := active
		if state.collapsed {
			selected = -1
		}
		return context, layoutPriorityStream(context, deck, selected)
	}
	context, stream := layout(active)

	// The active card's live form replaced its preview (unless the person
	// scrolled in this same frame): below, the window moves once, as little
	// as the form itself needs to be wholly in view.
	handoff := !state.collapsed && state.previewed != nil && *state.previewed == deck[active].key() && stream.block != nil && !scrolled
	// A tab opens on its newest card, the last.
	if opening {
		state.opened = true
		state.reveal = !state.collapsed
	}
	// Bring the active card into view when asked to, with the least scrolling;
	// else keep what the person was reading under the window, whatever above
	// it grew or went away; then keep the window inside the stream.
	revealed := state.reveal
	toEnd := state.scrollToEnd || (activity && state.collapsed && !state.scrollPending && (opening || state.bottomPinned))
	switch {
	case revealed:
		// The card revealed is the one the keyboard is on from now: a newer
		// card arriving below must not take its place.
		key := deck[active].key()
		state.active = &key
		span := stream.spans[active]
		scroll := state.scroll
		inWindow := func(row int) bool { return row >= scroll && row < scroll+height }
		switch {
		case state.revealInput && deck[active].isInteractiveDecision(d.PriorityTab(), false) && span.reply >= 0:
			scroll = decisionReplyScroll(scroll, height, span.reply, span.end)
		case state.revealInput && span.reply >= 0 && inWindow(span.reply):
			// The person is typing in a Quick reply that is in view.
		case span.end-span.reveal <= height:
			scroll = min(max(scroll, span.end-height), span.reveal)
		default:
			// A card taller than the viewport opens at its top, unless its
			// top is already in view and the person was reading there (a tab
			// that is opening was not); typing keeps its Quick reply in view.
			if opening || !inWindow(span.reveal) {
				scroll = span.reveal
			}
			if state.revealInput && span.reply >= scroll+height {
				scroll = max(span.reply+1-height, span.reveal)
			}
		}
		state.scroll = scroll
	case !toEnd && !state.scrollPending && state.anchor != nil:
		if index := slices.IndexFunc(deck, func(entry NotificationEntry) bool { return entry.key() == state.anchor.key }); index >= 0 {
			span := stream.spans[index]
			earliest := -span.start
			if index > 0 {
				earliest = stream.spans[index-1].end - span.start
			}
			state.scroll = span.start + min(max(state.anchor.offset, earliest), max(span.end-span.start-1, 0))
		}
	}
	if handoff && !revealed {
		block := stream.block
		state.scroll = min(max(state.scroll, block.start+block.height-height), block.start)
	}
	state.reveal, state.revealInput, state.scrollPending, state.scrollToEnd = false, false, false, false
	maxScroll := max(len(stream.rows)-height, 0)
	if toEnd {
		state.scroll = maxScroll
	} else {
		state.scroll = min(max(state.scroll, 0), maxScroll)
	}

	// The keyboard acts on the active card, so it must be one the person can
	// see. When cards around it grew or shrank while the person stayed on it,
	// the window follows it back into view: a keystroke never lands on a card
	// they did not choose. When they scrolled away, or the card resolved, the
	// topmost card in view takes over.
	if span := stream.spans[active]; !state.collapsed && !revealed && live && !scrolled && (span.end <= state.scroll || span.start >= state.scroll+height) {
		if span.end-span.reveal <= height {
			state.scroll = min(max(state.scroll, span.end-height), span.reveal)
		} else {
			state.scroll = span.reveal
		}
		state.scroll = min(max(state.scroll, 0), maxScroll)
	} else if span := stream.spans[active]; !state.collapsed && !revealed && (span.end <= state.scroll || span.start >= state.scroll+height) {
		next := slices.IndexFunc(stream.spans, func(span streamSpan) bool { return span.end > state.scroll })
		if next < 0 {
			next = len(deck) - 1
		}
		// Keep the newly active card at its same viewport row if the previous
		// active card above it changes height (for example, collapsing a live form).
		oldOffset := state.scroll - stream.spans[next].start
		key := deck[next].key()
		state.active = &key
		active = next
		d.notifications.decisions.qaArmed = ""
		d.syncNotificationSelection(&deck[active])
		// Nothing asked for this card to be revealed: it is already in view.
		state.reveal, state.revealInput = false, false
		context, stream = layout(active)
		maxScroll = max(len(stream.rows)-height, 0)
		if toEnd {
			state.scroll = maxScroll
		} else {
			state.scroll = min(max(stream.spans[next].start+oldOffset, 0), maxScroll)
		}
	}

	if d.focus == FocusPriorityButton {
		span := stream.spans[active]
		if span.reply >= 0 {
			state.scroll = stream.revealButton(state.scroll, height, span.reply, span.end)
		}
	}
	state.bottomPinned = state.scroll == maxScroll

	// Remember from the final layout whether the active card is a preview.
	state.previewed = nil
	if _, ok := stream.previews[active]; ok {
		key := deck[active].key()
		state.previewed = &key
	}
	// Remember the card at the top of the window, so the view keeps its place
	// as cards above it grow or resolve and new ones arrive below.
	state.anchor = nil
	if state.scroll > 0 || state.active != nil {
		if index := slices.IndexFunc(stream.spans, func(span streamSpan) bool { return span.end > state.scroll }); index >= 0 {
			state.anchor = &priorityScrollAnchor{key: deck[index].key(), offset: state.scroll - stream.spans[index].start}
		}
	}
	return active, context, stream, state.scroll, maxScroll
}

func priorityStreamArea(dashboard *DashboardState, area uv.Rectangle) uv.Rectangle {
	inner := chat.Panel(dashboard.focus.tabStop() == FocusNotifications).Inner(area)
	if inner.Dy() == 2 {
		return uv.Rect(inner.Min.X, inner.Min.Y+1, inner.Dx(), 1)
	}
	return uv.Rect(inner.Min.X, inner.Min.Y+min(inner.Dy(), 2), inner.Dx(), max(inner.Dy()-2, 0))
}

// preparePriorityActivity records a visible stream before its frame's counts are drawn.
func preparePriorityActivity(dashboard *DashboardState, area uv.Rectangle) {
	stream := priorityStreamArea(dashboard, area)
	if dashboard.PriorityTab() != PriorityTabActivity || stream.Dx() <= 0 || stream.Dy() <= 0 {
		return
	}
	dashboard.markActivityViewed(dashboard.priorityEntries(PriorityTabActivity))
	if snapshot := dashboard.frameSnapshot; snapshot != nil {
		snapshot.counts = nil
	}
}

// renderPriority draws the Priority stream into area. chats are the warm
// conversations, which hold the forms an inline card answers.
func renderPriority(frame *chat.Frame, area uv.Rectangle, dashboard *DashboardState, chats map[string]*chat.ActiveChat) {
	dashboard.syncSharedElicitationSubmissions(chats)
	pane := &dashboard.notifications
	pane.formArea = nil
	pane.controls = nil
	dashboard.notificationsArea = &area
	focused := dashboard.focus.tabStop() == FocusNotifications

	deck := dashboard.priorityDeck()
	// Discard preview renderings as soon as their request leaves the deck.
	if len(pane.priority.previews) > 0 {
		present := make(map[priorityPreviewKey]struct{}, len(deck))
		for i := range deck {
			entry := &deck[i]
			if !entry.item.Historical && entry.item.Form != nil && !entry.item.Form.Native && entry.item.Form.RequestID != "" {
				present[priorityPreviewKey{card: entry.key(), requestID: entry.item.Form.RequestID, sessionID: dashboard.notificationFormDestination(entry)}] = struct{}{}
			}
		}
		for key := range pane.priority.previews {
			if _, ok := present[key]; !ok {
				delete(pane.priority.previews, key)
			}
		}
	}
	if state := pane.priority.current(); dashboard.PriorityTab() == PriorityTabActivity && !state.opened && !state.reveal && state.active == nil {
		state.collapsed = true
	}
	active := dashboard.priorityActiveIndex(deck)
	if dashboard.focus == FocusPriorityButton && (len(deck) == 0 || !deck[active].isInteractiveDecision(dashboard.PriorityTab(), false) || deck[active].decision.DecisionID != pane.decisions.button.DecisionID) {
		dashboard.focus = FocusNotifications
	}
	if last := pane.priority.previewClick; last != nil && (len(deck) == 0 || !last.matches(deck[active].key(), deck[active].item.SessionID)) {
		pane.priority.previewClick = nil
	}
	if len(deck) > 0 && !pane.priority.current().collapsed {
		dashboard.syncNotificationSelection(&deck[active])
		dashboard.syncStickyActivityReply(&deck[active])
	} else {
		dashboard.syncNotificationSelection(nil)
		dashboard.syncStickyActivityReply(nil)
	}
	dashboard.pruneNotificationCaches(deck)
	inner := chat.Panel(focused).Inner(area)
	tabsArea := uv.Rect(inner.Min.X, inner.Min.Y, inner.Dx(), min(inner.Dy(), 1))
	streamArea := priorityStreamArea(dashboard, area)
	var (
		context *streamContext
		stream  *priorityStream
		top     int
	)
	if len(deck) > 0 && streamArea.Dy() > 0 && streamArea.Dx() > 0 {
		active, context, stream, top, _ = dashboard.settlePriorityView(chats, deck, active, streamArea, focused)
	}
	presentation := notificationPresentation{selectionRevision: pane.selectionRevision, shown: true}
	if len(deck) > 0 && !pane.priority.current().collapsed {
		presentation.key = deck[active].key()
	}
	pane.renderedPresentation = &presentation
	waiting, decisions := dashboard.PriorityWaiting(), dashboard.priorityDecisionCount()

	clearing := dashboard.hasPriorityDismissInFlight()
	if !clearing {
		for _, detail := range *dashboard.sessionDetails.Get() {
			if _, submitting := detail.notificationDismissal.(NotificationDismissalStateSubmitting); submitting {
				clearing = true
				break
			}
		}
	}
	pane.visiblePriorityEvents = nil
	origin := ""
	if stream != nil {
		pane.visiblePriorityEvents, origin = projectPriorityEvents(deck, stream, streamArea, context.width, top, dashboard.PriorityTab() == PriorityTabActivity)
	}
	name := l10n.T("Priority")
	if clearing {
		name = l10n.T("Priority · clearing…")
	}
	if origin != "" {
		name += " · " + origin
	}
	block := chat.Panel(focused).WithTitle(chat.RawLine(" " + name + " "))
	if context != nil {
		errorText := pane.priorityActionErrors[deck[active].item.ID]
		if errorText == "" {
			errorText = pane.errors[deck[active].item.SessionID]
		}
		if errorText != "" && context.activeChat != nil && context.activeChat.HasElicitation() {
			block = block.WithTitleBottom(chat.StyledLine(
				" "+l10n.F("Could not clear: %s", errorText)+" ",
				chat.Style{}.Foreground(chat.ThemePalette().Error),
			))
		}
	}
	frame.RenderWidget(block, area)
	if tabsArea.Dy() > 0 && tabsArea.Dx() > 0 {
		stepLabel := ""
		if dashboard.PriorityTab() == PriorityTabNotifications && len(deck) > 0 {
			stepLabel = cardStepLabel(active, len(deck))
		}
		stepWidth := chat.RawLine(stepLabel).Width()
		chips := priorityTabChips(tabsArea.Dx(), waiting, decisions)
		if stepWidth > 0 {
			withStep := priorityTabChips(tabsArea.Dx()-stepWidth-2, waiting, decisions)
			if chat.RawLine(withStep[0]).Width()+1+chat.RawLine(withStep[1]).Width()+1+stepWidth+1 <= tabsArea.Dx() {
				chips = withStep
			}
		}
		x := tabsArea.Min.X
		for index, label := range chips {
			if x >= tabsArea.Max.X {
				break
			}
			width := min(chat.RawLine(label).Width(), tabsArea.Max.X-x)
			style := chat.Actionable()
			if PriorityTab(index) == dashboard.PriorityTab() {
				style = chat.ActiveControl()
			}
			rect := uv.Rect(x, tabsArea.Min.Y, width, 1)
			frame.RenderWidget(chat.NewParagraph(chat.RawText(label)).WithStyle(style), rect)
			dashboard.surfaceForm.Register(SurfaceControlPriority{Kind: priorityControlFilter, Index: index}, chat.ControlKindButton{}, rect, true)
			x += width + 1
		}
		if stepWidth > 0 && x <= tabsArea.Max.X-1-stepWidth {
			dashboard.drawCardSteps(frame, tabsArea, stepLabel, active, len(deck), "")
		}
	}
	dashboard.drawCardScrollbar(frame, area, streamArea, stream, top)
	if stream == nil {
		if len(deck) == 0 && streamArea.Dy() > 0 && streamArea.Dx() > 0 {
			all, _ := dashboard.priorityCounts()
			renderPriorityEmpty(frame, streamArea, dashboard, all > 0)
		}
		return
	}
	height := streamArea.Dy()
	total := len(stream.rows)

	textX := streamArea.Min.X + priorityRailWidth
	live := stream.block != nil && stream.block.start >= top && stream.block.start+stream.block.height <= top+height
	// The stream's text is registered first: where the live form's own
	// surfaces overlap it, the later registration wins the pointer, so the
	// form owns its rectangle and the cards around it stay selectable.
	if !live {
		pane.formText = nil
	}
	registerPriorityText(frame, dashboard, stream, uv.Rect(textX, streamArea.Min.Y, context.width, height), top)
	if dashboard.PriorityTab() == PriorityTabActivity {
		for _, visible := range pane.visiblePriorityEvents {
			dashboard.surfaceForm.Register(priorityCardControl(visible.key), chat.ControlKindButton{}, visible.area, true)
		}
	}
	for offset := range min(height, total-top) {
		y := streamArea.Min.Y + offset
		row := &stream.rows[top+offset]
		if row.card >= 0 {
			rail, style := "│ ", chat.Muted()
			if row.card == active && !pane.priority.current().collapsed {
				rail, style = "┃ ", chat.Style{}.Foreground(chat.ThemePalette().Secondary)
				if focused {
					style = chat.Style{}.Foreground(chat.ThemePalette().Accent).Add(chat.ModifierBold)
				}
			}
			frame.RenderWidget(chat.NewParagraph(chat.RawText(rail)).WithStyle(style), uv.Rect(streamArea.Min.X, y, priorityRailWidth, 1))
		} else if row.chained {
			frame.RenderWidget(chat.NewParagraph(chat.RawText("│ ")).WithStyle(chat.Muted()), uv.Rect(streamArea.Min.X, y, priorityRailWidth, 1))
		}
		if block := stream.block; live && top+offset >= block.start && top+offset < block.start+block.height {
			if top+offset == block.start {
				block.live(frame, uv.Rect(textX, y, context.width, block.height))
			}
			continue
		}
		area := uv.Rect(textX, y, context.width, 1)
		if row.previewMessage {
			frame.RenderWidget(chat.NewParagraph(chat.TextFrom(row.previewPaint)), area)
		} else if row.previewFocus != nil {
			frame.RenderWidget(chat.NewParagraph(chat.TextFrom(*row.previewFocus)), area)
		} else if row.paint != nil {
			row.paint(frame, area)
		}
	}
}

// registerPriorityText makes the stream's message text selectable: one row
// space over the whole stream, so a selection can run from card to card.
// The stream's signature and the width say whether the rows already
// registered are this stream's; a scroll, a spinner tick or a pointer
// move then registers them again without rescanning every row or
// rebuilding the source text.
func registerPriorityText(frame *chat.Frame, dashboard *DashboardState, stream *priorityStream, area uv.Rectangle, top int) {
	pane := &dashboard.notifications
	if pane.textRows == nil || !pane.textSignatureValid ||
		pane.textSignature != stream.signature || pane.textSignatureWidth != area.Dx() {
		var parts []chat.SelectableText
		selectable := false
		for index := range stream.rows {
			row := &stream.rows[index]
			if row.continuation {
				continue
			}
			if row.selectable != nil {
				parts = append(parts, *row.selectable)
			} else {
				parts = append(parts, chat.NewSelectableText(row.text, area.Dx()))
			}
			selectable = selectable || row.text != ""
		}
		if !selectable {
			pane.textRows = nil
			pane.textSignatureValid = false
			pane.textOnSelect = nil
			return
		}
		pane.textGeneration++
		rows := chat.JoinSelectableTexts(area.Dx(), parts...)
		pane.textRows = &rows
		generation, textRows := pane.textGeneration, pane.textRows
		pane.textOnSelect = func() { dashboard.pinPriorityTextSelection(generation, textRows) }
		pane.textSignature = stream.signature
		pane.textSignatureWidth = area.Dx()
		pane.textSignatureValid = true
	}
	rows := pane.textRows.Rows()
	if len(rows) != len(stream.rows) {
		return
	}
	surfaceFrame := chat.SurfaceFrameScrollable(
		chat.SurfaceIdNotificationText(pane.textGeneration),
		area,
		top,
		len(rows),
	)
	surfaceFrame.OnSelect = pane.textOnSelect
	dashboard.frameSurfaces.Push(surfaceFrame)
}

// renderPriorityEmpty says why the stream is empty, and when only the tab
// hides cards, how to see them.
func renderPriorityEmpty(frame *chat.Frame, inner uv.Rectangle, dashboard *DashboardState, hasActivity bool) {
	lines := []chat.Line{chat.RawLine(l10n.T("Nothing needs you"))}
	// With no live session the main area used to say how to start one, and
	// a person who lands here has the same need.
	if len(dashboard.orderedSessions()) == 0 {
		create, hasCreate := dashboard.FirstKeyLabel(CommandIdNewSessionWizard)
		sessions, hasSessions := dashboard.FirstKeyLabel(CommandIdResumeDialog)
		advice := l10n.T("Create a session, or find an existing one, from the buttons at the left.")
		if hasCreate && hasSessions {
			advice = l10n.F("Press %s to create a session or %s to find one.", create, sessions)
		}
		lines = append(lines, chat.Line{}, chat.RawLine(l10n.T("No live session in this workspace.")), chat.RawLine(advice))
	}
	if dashboard.PriorityTab() == PriorityTabNotifications && hasActivity {
		lines = []chat.Line{chat.RawLine(l10n.T("No notifications waiting"))}
		var hint string
		if key, ok := dashboard.FirstKeyLabel(CommandIdPriorityFilter); ok {
			hint = l10n.F("Choose Activity (%s) to see updates.", key)
		} else {
			hint = l10n.T("Choose Activity to see updates.")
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
	return " " + l10n.Count(count, "%d waiting", "%d waiting", count) + " "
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

// Priority and the conversation decision pane are mutually exclusive.
func (d *DashboardState) drawCardScrollbar(frame *chat.Frame, area, streamArea uv.Rectangle, stream *priorityStream, top int) {
	var geometry chat.ScrollbarGeometry
	hasGeometry := false
	if stream != nil && len(stream.rows) > streamArea.Dy() && area.Dx() > 0 && streamArea.Dy() > 0 {
		geometry, hasGeometry = chat.NewScrollbarGeometry(uv.Rect(area.Max.X-1, streamArea.Min.Y, 1, streamArea.Dy()), len(stream.rows), top, streamArea.Dy())
	}
	d.notifications.scrollbar.SetGeometry(geometry, hasGeometry)
	if hasGeometry {
		chat.RenderScrollbar(frame, geometry)
	}
}

func cardStepLabel(active, count int) string {
	label := fmt.Sprintf("%d/%d", active+1, count)
	if count > 1 {
		return "‹ " + label + " ›"
	}
	return label
}

// drawCardSteps puts the same step controls on the Priority tabs and the
// conversation pane's top border. Only the latter names an inline card.
func (d *DashboardState) drawCardSteps(frame *chat.Frame, area uv.Rectangle, label string, active, count int, inlineID string) {
	width := cellWidth(label)
	x := area.Max.X - 1 - width
	if x < area.Min.X {
		return
	}
	frame.RenderWidget(chat.NewParagraph(chat.RawText(label)).WithStyle(chat.Muted()), uv.Rect(x, area.Min.Y, width, 1))
	if count < 2 {
		return
	}
	for _, step := range []struct {
		delta, at int
		glyph     string
		enabled   bool
	}{
		{-1, x, "‹", active > 0}, {1, x + width - 1, "›", active < count-1},
	} {
		rect := uv.Rect(step.at, area.Min.Y, 1, 1)
		d.surfaceForm.Register(SurfaceControlPriority{Kind: priorityControlStep, Index: step.delta, DecisionID: inlineID}, chat.ControlKindButton{}, rect, step.enabled)
		style := chat.Muted()
		if step.enabled {
			style = chat.Actionable().Add(chat.ModifierBold)
		}
		frame.RenderWidget(chat.NewParagraph(chat.RawText(step.glyph)).WithStyle(style), rect)
	}
}
