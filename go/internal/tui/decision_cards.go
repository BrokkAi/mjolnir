// Decision Cards in the Priority view (#1889, #1891).
//
// The daemon publishes open Decision Cards independently of notification
// cards. The deck merges them with the notification entries by time (see
// priority.go). Go-only: the Rust TUI has no Decision Cards.

package tui

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"unicode"

	tea "charm.land/bubbletea/v2"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// decisionReplyKeyPrefix keys a card's quick-reply draft, so unsent text
// survives switching between cards and republished cards.
const decisionReplyKeyPrefix = "decision:"

// The suspended hint is also an unavailable command's reason, so these stay
// untyped: each place that draws one translates it.
const (
	decisionSuspendedTag = "Suspended — resume to answer"
)

type decisionControlKind uint8

const (
	decisionControlOption decisionControlKind = iota
	decisionControlQA
	decisionControlConfirm
	decisionControlAsk
	decisionControlReply
	decisionControlSteer
	decisionControlDismiss
)

// SurfaceControlDecision is a control that belongs to one Decision Card. It
// names the card, so a click that lands after the card changed is dropped
// instead of acting on whichever card is displayed now.
type SurfaceControlDecision struct {
	Conversation bool
	DecisionID   string
	Kind         decisionControlKind
	// Index is the option or context item the control belongs to.
	Index int
}

func (SurfaceControlDecision) isSurfaceControl() {}

// decisionInFlight is a response the daemon has not confirmed, or one it
// confirmed whose card the feed has not dropped yet.
type decisionInFlight struct {
	question  bool
	commandID string
	kind      core.DecisionResponseKind
	// text is the note sent, so the draft is only cleared when it still
	// holds exactly what went out.
	text string
	done bool
}

// decisionPaneState is the pane's client-local state for Decision Cards,
// keyed by decision id. It is pruned when the daemon stops publishing a card.
type decisionPaneState struct {
	images decisionImages
	// Only a button focus may activate this exact card and action.
	button SurfaceControlDecision
	// selected is the option highlighted for confirmation. Selecting never
	// submits.
	selected map[string]string
	// expanded are the context items opened inline.
	expanded map[string]map[string]bool
	inFlight map[string]decisionInFlight
	errors   map[string]string
	// replies are per-card draft editors, keyed decisionReplyKeyPrefix+id.
	replies map[string]*QuickReply
	// qaArmed names the decision whose next digit opens a context item.
	qaArmed string
}

func (s *decisionPaneState) ensure() {
	if s.selected == nil {
		s.selected = map[string]string{}
		s.expanded = map[string]map[string]bool{}
		s.inFlight = map[string]decisionInFlight{}
		s.errors = map[string]string{}
		s.replies = map[string]*QuickReply{}
	}
}

// publishedDecisions is one publication of the daemon's open Decision Cards.
// Its fields are immutable once published: SetDecisionCards replaces the whole
// value, so byID and sessions always match list.
type publishedDecisions struct {
	// received is the cards as the daemon published them, to tell whether a
	// publication changed anything.
	received []core.DecisionCard
	// list has the cards in the order the daemon publishes them, as a
	// terminal draws them (core.DecisionCard.Drawn). Every surface reads
	// this copy, so none draws or copies an agent's escape sequences.
	list []core.DecisionCard
	// byID points into list.
	byID map[string]*core.DecisionCard
	// sessions are the sessions that have a card.
	sessions map[string]struct{}
}

func newPublishedDecisions(cards []core.DecisionCard) publishedDecisions {
	published := publishedDecisions{
		received: slices.Clone(cards),
		list:     make([]core.DecisionCard, len(cards)),
		byID:     make(map[string]*core.DecisionCard, len(cards)),
		sessions: make(map[string]struct{}, len(cards)),
	}
	for index := range published.list {
		published.list[index] = cards[index].Drawn()
		card := &published.list[index]
		published.byID[card.DecisionID] = card
		published.sessions[card.SessionID] = struct{}{}
	}
	return published
}

// SetDecisionCards updates the daemon's open cards.
func (d *DashboardState) SetDecisionCards(cards []core.DecisionCard) {
	if decisionCardsEqual(d.decisionCards.Get().received, cards) {
		return
	}
	state := &d.notifications.decisions
	state.ensure()
	published := newPublishedDecisions(cards)
	state.images.prune(published)
	prune := func(id string) bool { return published.byID[id] == nil }
	for id := range state.selected {
		if prune(id) {
			delete(state.selected, id)
		}
	}
	for id := range state.expanded {
		if prune(id) {
			delete(state.expanded, id)
		}
	}
	for id := range state.inFlight {
		if prune(id) {
			delete(state.inFlight, id)
		}
	}
	for id := range state.errors {
		if prune(id) {
			delete(state.errors, id)
		}
	}
	for key := range state.replies {
		if prune(strings.TrimPrefix(key, decisionReplyKeyPrefix)) {
			delete(state.replies, key)
		}
	}
	if prune(d.inlineDecisions.active) {
		d.inlineDecisions.active, d.inlineDecisions.layout = "", nil
	}
	if state.qaArmed != "" && prune(state.qaArmed) {
		state.qaArmed = ""
	}
	d.decisionCards.Set(published)
}

func decisionCardsEqual(a, b []core.DecisionCard) bool {
	if len(a) == 0 || len(b) == 0 {
		return len(a) == len(b)
	}
	return reflect.DeepEqual(a, b)
}

// decisionEntry wraps a Decision Card for the inline conversation pane.
func (d *DashboardState) decisionEntry(card *core.DecisionCard) NotificationEntry {
	session := d.state.Get().Sessions.GetShared(card.SessionID)
	var title chat.SessionName
	var project string
	if session != nil {
		title = d.sessionName(session)
		project = d.sessionProjectName(session.ID)
	} else {
		title.Title = card.SessionID
	}
	return NotificationEntry{
		item: core.PriorityItem{
			ID:            core.PriorityDecisionItemID(card.DecisionID),
			SessionID:     card.SessionID,
			Kind:          core.PriorityKindDecision,
			DecisionID:    card.DecisionID,
			ReviewCheckin: card.IsReviewCheckin(),
			CreatedAtMs:   card.CreatedAtMs,
			Actions: core.PriorityActions{
				Dismiss:     !card.IsReviewCheckin(),
				OpenSession: true,
			},
		},
		title:    title,
		project:  project,
		decision: card,
	}
}

func (d *DashboardState) decisionCard(decisionID string) *core.DecisionCard {
	return d.decisionCards.Get().byID[decisionID]
}

func (d *DashboardState) decisionReplyMut(decisionID, sessionID string) *QuickReply {
	state := &d.notifications.decisions
	state.ensure()
	key := decisionReplyKeyPrefix + decisionID
	if reply, ok := state.replies[key]; ok {
		return reply
	}
	// The editor needs no session history: a card note is not a prompt.
	editor := chat.ChatStateStandby(sessionID, d.config.Get(), chat.SessionHeaderIdentity{}, d.notices)
	reply := &QuickReply{editor: editor}
	state.replies[key] = reply
	return reply
}

// replyMut is the editor of entry: the card's own draft for an interactive
// Decision Card, occurrence-scoped by item ID for a native input request, or
// per target session for follow-ups.
func (d *DashboardState) replyMut(entry *NotificationEntry) *QuickReply {
	if entry.item.Kind == core.PriorityKindDecision && entry.item.DecisionID != "" {
		return d.decisionReplyMut(entry.item.DecisionID, entry.item.SessionID)
	}
	draftKey, sessionID := d.quickReplyKey(entry)
	return d.quickReplyMut(draftKey, sessionID)
}

// existingReply is replyMut without creating an editor.
func (d *DashboardState) existingReply(entry *NotificationEntry) (*QuickReply, bool) {
	if entry.item.Kind == core.PriorityKindDecision && entry.item.DecisionID != "" {
		reply, ok := d.notifications.decisions.replies[decisionReplyKeyPrefix+entry.item.DecisionID]
		return reply, ok
	}
	draftKey, _ := d.quickReplyKey(entry)
	reply, ok := d.notifications.replies[draftKey]
	return reply, ok
}

func (d *DashboardState) decisionBlocked(card *core.DecisionCard) bool {
	_, busy := d.notifications.decisions.inFlight[card.DecisionID]
	return busy
}

func decisionKeyDigit(key tea.KeyPressMsg) (int, bool) {
	if key.Mod != 0 && key.Mod != tea.ModAlt {
		return 0, false
	}
	character := key.Code
	if character < '1' || character > '9' {
		chars := []rune(key.Text)
		if len(chars) != 1 {
			return 0, false
		}
		character = chars[0]
	}
	return int(character - '0'), character >= '1' && character <= '9'
}

func (d *DashboardState) handleDecisionKey(key tea.KeyPressMsg, card *core.DecisionCard, conversation bool) DashboardAction {
	state := &d.notifications.decisions
	state.ensure()
	pressed := readPaneKey(key)
	key.Mod, key.Code = pressed.modifiers, pressed.code
	digit, isDigit := decisionKeyDigit(key)
	if state.qaArmed != "" && state.qaArmed != card.DecisionID {
		state.qaArmed = ""
	}
	if state.qaArmed == card.DecisionID {
		state.qaArmed = ""
		if key.Code == tea.KeyEscape {
			return DashboardActionNone{}
		}
		if isDigit {
			if digit <= len(card.ContextQA) {
				d.toggleDecisionContext(card, digit-1)
			}
			return DashboardActionNone{}
		}
	}
	if key.Mod == 0 && (key.Code == 'z' || key.Code == 'v') && d.focus != FocusNotifications && d.focus != FocusDecisionReply {
		if id, ok := readyArtifact(card, ""); ok {
			if !key.IsRepeat {
				if key.Code == 'v' {
					dialog := webDialogLoading()
					dialog.decisionID, dialog.artifactID = card.DecisionID, id
					d.mode = ModeWeb{&dialog}
					return DashboardActionLoadWebAccess{}
				}
				// z on a failed preview fetches it again instead of zooming.
				if state.images.clearFailed(card.DecisionID) {
					return DashboardActionNone{}
				}
				if state.images.zoom == card.DecisionID {
					state.images.zoom, state.images.reveal = "", ""
				} else {
					state.images.zoom, state.images.reveal, state.images.zoomButton = card.DecisionID, card.DecisionID, state.button
				}
			}
			return DashboardActionNone{}
		}
	}
	if action := d.decisionReplyKey(pressed, key.IsRepeat, card, conversation); action != nil {
		return action
	}
	// Decision drafts have no prompt history service. Do not let the
	// editor enter a search that can never get a result.
	editorKey := standbyPromptKey(key).Key()
	if code, mod := chat.NormalizeKey(editorKey.Code, editorKey.Mod); code == 'r' && mod.Contains(tea.ModCtrl) {
		return DashboardActionNone{}
	}
	if key.Mod == tea.ModAlt && isDigit {
		if digit <= len(card.Options) {
			d.toggleDecisionOption(card, digit-1)
		}
		return DashboardActionNone{}
	}
	if key.Mod == tea.ModAlt && (key.Code == 'q' || key.Code == 'Q') && len(card.ContextQA) > 0 {
		state.qaArmed = card.DecisionID
		return DashboardActionNone{}
	}
	return nil
}

func decisionQAKey(items []core.DecisionQA, index int) string {
	id := items[index].ID
	if id != "" {
		count := 0
		for _, item := range items {
			if item.ID == id {
				count++
			}
		}
		if count == 1 {
			return "id:" + id
		}
	}
	return fmt.Sprintf("idx:%d", index)
}

func (d *DashboardState) toggleDecisionOption(card *core.DecisionCard, index int) {
	state := &d.notifications.decisions
	state.ensure()
	if index < 0 || index >= len(card.Options) || d.decisionBlocked(card) {
		return
	}
	id := card.Options[index].ID
	if state.selected[card.DecisionID] == id {
		delete(state.selected, card.DecisionID)
	} else {
		state.selected[card.DecisionID] = id
	}
	delete(state.errors, card.DecisionID)
}

func (d *DashboardState) toggleDecisionContext(card *core.DecisionCard, index int) {
	state := &d.notifications.decisions
	state.ensure()
	if index < 0 || index >= len(card.ContextQA) {
		return
	}
	open := state.expanded[card.DecisionID]
	if open == nil {
		open = map[string]bool{}
		state.expanded[card.DecisionID] = open
	}
	id := decisionQAKey(card.ContextQA, index)
	open[id] = !open[id]
}

// selectedDecisionOption is the highlighted option, if the card still has it.
func (d *DashboardState) selectedDecisionOption(card *core.DecisionCard) (core.DecisionOption, int, bool) {
	return decisionOption(card, d.notifications.decisions.selected[card.DecisionID])
}

func decisionOption(card *core.DecisionCard, id string) (core.DecisionOption, int, bool) {
	if index := slices.IndexFunc(card.Options, func(option core.DecisionOption) bool { return option.ID == id }); id != "" && index >= 0 {
		return card.Options[index], index, true
	}
	return core.DecisionOption{}, 0, false
}

// Decision cards submit through their own buttons. The generic
// notification commands must never submit or open one on Enter.
func (d *DashboardState) activateDecision(entry *NotificationEntry, command CommandId) (DashboardAction, bool) {
	card := entry.decision
	switch command {
	case CommandIdNotificationSend, CommandIdNotificationDefault:
		return DashboardActionNone{}, true
	case CommandIdNotificationClear:
		if card == nil || !d.priorityCanDismiss(entry) {
			return DashboardActionNone{}, true
		}
		return d.dismissDecision(card), true
	case CommandIdNotificationIgnoreSession,
		CommandIdNotificationRestore:
		// Restoring a draft already happened; muting is not part of a decision.
		return DashboardActionNone{}, true
	default:
		// Every other command (Go to Session, Skip, scrolling and the
		// dashboard's own commands) means the same on a Decision Card as on
		// any card, so the generic card code handles it.
		return nil, false
	}
}

func (d *DashboardState) dismissDecision(card *core.DecisionCard) DashboardAction {
	// A review check-in is answered, never dismissed: dismissing it
	// would leave the review waiting on a gate nobody opened.
	if card.IsReviewCheckin() {
		return DashboardActionNone{}
	}
	return d.submitDecision(card, core.DecisionResponseKindDismiss, "", "")
}

func (d *DashboardState) submitDecision(
	card *core.DecisionCard,
	kind core.DecisionResponseKind,
	optionID, note string,
) DashboardAction {
	state := &d.notifications.decisions
	state.ensure()
	if d.decisionBlocked(card) {
		return DashboardActionNone{}
	}
	commandID, err := client.NewCommandID("decision-response")
	if err != nil {
		d.decisionFailure(card.DecisionID, l10n.F("Could not send: %v", err))
		return DashboardActionNone{}
	}
	state.inFlight[card.DecisionID] = decisionInFlight{commandID: commandID, kind: kind, text: note}
	delete(state.errors, card.DecisionID)
	return DashboardActionRespondDecision{
		SessionID:  card.SessionID,
		DecisionID: card.DecisionID,
		CommandID:  commandID,
		Kind:       kind,
		OptionID:   optionID,
		Note:       note,
	}
}

func (d *DashboardState) submitDecisionQuestion(card *core.DecisionCard) DashboardAction {
	if d.decisionBlocked(card) {
		return DashboardActionNone{}
	}
	id := card.DecisionID
	reply := d.decisionReplyMut(id, card.SessionID)
	text := reply.editor.SingleLinePromptText()
	if strings.TrimSpace(text) == "" {
		return DashboardActionNone{}
	}
	state := &d.notifications.decisions
	cmd, err := client.NewCommandID("decision-question")
	if err != nil {
		d.decisionFailure(id, l10n.F("Could not send: %v", err))
		return DashboardActionNone{}
	}
	if reply.askID == "" {
		reply.askID = cmd
	}
	state.inFlight[id] = decisionInFlight{commandID: cmd, question: true, text: text}
	delete(state.errors, id)
	return DashboardActionAskDecisionQuestion{SessionID: card.SessionID, DecisionID: id, CommandID: cmd, RequestID: reply.askID, Question: text}
}

// Returning from a button must reveal the editor even when the two
// controls cannot fit together. Conversation drafts are already pinned.
func (d *DashboardState) focusDecisionReply(conversation bool) {
	if conversation {
		d.focus = FocusDecisionReply
		return
	}
	d.focus = FocusNotifications
	d.revealPriorityInput()
}

// activateDecisionControl runs a card control by click or keyboard.
func (d *DashboardState) activateDecisionControl(control SurfaceControlDecision) DashboardAction {
	card := d.decisionCard(control.DecisionID)
	if card == nil {
		return DashboardActionNone{}
	}
	replyAction := control.Kind == decisionControlAsk || control.Kind == decisionControlSteer || control.Kind == decisionControlConfirm
	if control.Conversation {
		if card != d.sessionDecision() {
			return DashboardActionNone{}
		}
	} else {
		if d.PriorityTab() != PriorityTabNotifications {
			return DashboardActionNone{}
		}
		if (replyAction || control.Kind == decisionControlDismiss) && d.priorityScrollUnseen() {
			d.notifications.priority.current().reveal = true
			return DashboardActionNone{}
		}
		if !d.focusPriorityCard(priorityCardKey(core.PriorityDecisionItemID(card.DecisionID))) {
			return DashboardActionNone{}
		}
		d.focus = FocusNotifications
	}
	if replyAction {
		d.focusDecisionReply(control.Conversation)
	}
	switch control.Kind {
	case decisionControlOption:
		d.toggleDecisionOption(card, control.Index)
	case decisionControlQA:
		d.toggleDecisionContext(card, control.Index)
	case decisionControlReply:
		if !d.decisionBlocked(card) {
			d.focusDecisionReply(control.Conversation)
		}
	case decisionControlSteer:
		text := d.decisionReplyMut(card.DecisionID, card.SessionID).editor.SingleLinePromptText()
		if strings.TrimSpace(text) != "" {
			return d.submitDecision(card, core.DecisionResponseKindNote, "", text)
		}
	case decisionControlAsk:
		return d.submitDecisionQuestion(card)
	case decisionControlConfirm:
		option, _, chosen := d.selectedDecisionOption(card)
		if !chosen {
			return DashboardActionNone{}
		}
		note := strings.TrimSpace(d.decisionReplyMut(card.DecisionID, card.SessionID).editor.SingleLinePromptText())
		return d.submitDecision(card, core.DecisionResponseKindOption, option.ID, note)
	case decisionControlDismiss:
		return d.dismissDecision(card)
	}
	return DashboardActionNone{}
}

// DecisionResponseFinished applies the daemon's answer to a response this
// pane sent. A failure keeps the draft and shows the reason on the card; a
// successful answer holds the card until the feed drops it, while a question
// leaves it open for another submission. False when the response
// is not the one the card is waiting for.
func (d *DashboardState) DecisionResponseFinished(decisionID, commandID string, result error) bool {
	state := &d.notifications.decisions
	flight, ok := state.inFlight[decisionID]
	if !ok || flight.commandID != commandID || flight.done {
		return false
	}
	reply := state.replies[decisionReplyKeyPrefix+decisionID]
	if result != nil {
		delete(state.inFlight, decisionID)
		d.decisionFailure(decisionID, decisionFailureText(result))
		return true
	}
	if flight.question {
		delete(state.inFlight, decisionID)
	} else {
		flight.done = true
		state.inFlight[decisionID] = flight
		delete(state.selected, decisionID)
	}
	if reply != nil && flight.text != "" && reply.editor.SingleLinePromptText() == flight.text {
		reply.editor.ClearDraft()
		reply.askID = ""
	}
	return true
}

// The status row can be above the viewport even while the buttons are
// visible. Report failures in the shared notice bar and keep them on the card.
func (d *DashboardState) decisionFailure(id, message string) {
	d.notifications.decisions.errors[id] = message
	d.SetFailureNotice(message)
}

func decisionFailureText(err error) string {
	if refusal, refused := client.RefusalText(err); refused {
		return l10n.F("Not sent — %s", refusal)
	}
	return l10n.F("Not sent: %s", err.Error())
}

// decisionRow is one drawn row of a card's body. The control is on the
// first row of an item only, because a control has one hitbox.
type decisionRow struct {
	strips       []decisionStrip
	line         chat.Line
	control      *SurfaceControlDecision
	selectable   *chat.SelectableText
	text         string
	continuation bool
}

type decisionRows struct {
	previews []*decisionImage
	height   int
	zoom     bool
	rows     []decisionRow
	width    int
}

func (r *decisionRows) blank() { r.rows = append(r.rows, decisionRow{}) }

func (r *decisionRows) add(spans []chat.Span, indent int, control *SurfaceControlDecision) {
	line := chat.LineFrom(spans...)
	selectable := chat.NewSelectableStyledText(line, r.width, indent)
	for index, row := range selectable.Rows() {
		item := decisionRow{line: row, continuation: index > 0}
		if index == 0 {
			item.control = control
			item.selectable = &selectable
			item.text = line.String()
		}
		r.rows = append(r.rows, item)
	}
}

// Keep decorations and controls outside the Markdown source. In particular,
// an option number must not turn its label into a Markdown list.
func (r *decisionRows) text(text string, style chat.Style, indent int) {
	r.prose(text, style, indent, nil, nil, nil)
}

func (r *decisionRows) prose(text string, style chat.Style, indent int, prefix, suffix []chat.Span, control *SurfaceControlDecision) {
	lines := chat.MarkdownLines(text, r.width-indent, style)
	for i, line := range lines {
		spans := line.Spans
		if i == 0 {
			spans = append(prefix, spans...)
		} else if indent > 0 {
			spans = append([]chat.Span{chat.RawSpan(strings.Repeat(" ", indent))}, spans...)
		}
		if i == len(lines)-1 {
			spans = append(spans, suffix...)
		}
		r.add(spans, indent+line.ContinuationIndent, control)
		control = nil
	}
}

// decisionTableLines wraps cells in columns or stacks records when the columns
// cannot remain readable at the available width.
func decisionTableLines(table core.DecisionEvidenceTable, width int) []chat.Line {
	width = max(width, 1)
	cell := func(text string) string { return strings.Join(strings.Fields(text), " ") }
	const gap, minReadableCol = 2, 8
	widths := make([]int, len(table.Headers))
	minimums := make([]int, len(widths))
	for col, header := range table.Headers {
		widths[col] = max(1, cellWidth(cell(header)))
	}
	for _, row := range table.Rows {
		for col := range min(len(row), len(widths)) {
			widths[col] = max(widths[col], cellWidth(cell(row[col])))
		}
	}
	minTotal := gap * max(len(widths)-1, 0)
	for col, w := range widths {
		minimums[col] = min(w, minReadableCol)
		minTotal += minimums[col]
	}
	bold := chat.Style{}.Add(chat.ModifierBold)
	if minTotal > width {
		var lines []chat.Line
		if len(table.Rows) == 0 {
			headers := make([]string, len(table.Headers))
			for i, header := range table.Headers {
				headers[i] = cell(header)
			}
			return chat.WrapStyledLine(chat.LineFrom(chat.StyledSpan(strings.Join(headers, " · "), bold)), width, 0)
		}
		for r, row := range table.Rows {
			if r > 0 {
				lines = append(lines, chat.Line{})
			}
			for col, header := range table.Headers {
				value := ""
				if col < len(row) {
					value = cell(row[col])
				}
				prefix := cell(header) + ": "
				indent := min(2, max(width-1, 0))
				valueSpan := chat.StyledSpan(value, bold)
				if col > 0 {
					prefix = "  " + prefix
					indent = min(4, max(width-1, 0))
					valueSpan = chat.RawSpan(value)
				}
				lines = append(lines, chat.WrapStyledLine(chat.LineFrom(chat.StyledSpan(prefix, chat.Muted()), valueSpan), width, indent)...)
			}
		}
		return lines
	}
	total := func() int {
		sum := gap * max(len(widths)-1, 0)
		for _, w := range widths {
			sum += w
		}
		return sum
	}
	for total() > width {
		widest := -1
		for col, w := range widths {
			if w > minimums[col] && (widest < 0 || w > widths[widest]) {
				widest = col
			}
		}
		if widest < 0 {
			break
		}
		widths[widest]--
	}
	format := func(cells []string, style chat.Style) []chat.Line {
		wrapped := make([][]chat.Line, len(widths))
		height := 1
		for col, w := range widths {
			value := ""
			if col < len(cells) {
				value = cell(cells[col])
			}
			wrapped[col] = chat.WrapStyledLine(chat.LineFrom(chat.RawSpan(value)), w, 0)
			height = max(height, len(wrapped[col]))
		}
		lines := make([]chat.Line, 0, height)
		for i := range height {
			var text strings.Builder
			for col, w := range widths {
				if col > 0 {
					text.WriteString(strings.Repeat(" ", gap))
				}
				part := ""
				if i < len(wrapped[col]) {
					part = wrapped[col][i].String()
				}
				text.WriteString(part)
				text.WriteString(strings.Repeat(" ", max(w-cellWidth(part), 0)))
			}
			lines = append(lines, chat.LineFrom(chat.StyledSpan(strings.TrimRight(text.String(), " "), style)))
		}
		return lines
	}
	rule := make([]string, len(widths))
	for col, w := range widths {
		rule[col] = strings.Repeat("─", w)
	}
	lines := format(table.Headers, bold)
	lines = append(lines, format(rule, chat.Muted())...)
	for _, row := range table.Rows {
		lines = append(lines, format(row, chat.Style{})...)
	}
	return lines
}

// A decisionBody belongs to one decision and surface. Only the latest
// label and disclosure layouts are kept as the user interacts with it.
type decisionBody struct {
	intro, contextHeading, questions []decisionRow
	options                          []decisionOptionLayout
	context                          []decisionQALayout
}

type decisionOptionLayout struct {
	label, consequence []decisionRow
	selected, blocked  bool
}

type decisionQALayout struct {
	rows []decisionRow
	open bool
}

// take finishes copy parts for blank and table rows and starts a new section.
func (r *decisionRows) take() []decisionRow {
	for index := range r.rows {
		row := &r.rows[index]
		if !row.continuation && row.selectable == nil {
			part := chat.NewSelectableLine(row.line, r.width)
			row.selectable = &part
			row.text = row.line.String()
		}
	}
	section := r.rows
	r.rows = nil
	return section
}

// decisionImageName is the caption for an image: the
// agent's label, else the file's name. The label was sanitized by Drawn; the
// path is data, shown escaped.
func decisionImageName(ref core.DecisionImageRef) string {
	if ref.Label != "" {
		return ref.Label
	}
	if name, ok := core.ProjectFileName(ref.Path); ok {
		return core.VisiblePath(name)
	}
	return core.VisiblePath(ref.Path)
}

func (r *decisionRows) loaded(id string) *decisionImage {
	for _, p := range r.previews {
		if p.request.ArtifactID == id {
			return p
		}
	}
	return nil
}

func (r *decisionRows) pair(pair core.DecisionEvidenceImagePair, artifacts []core.DecisionArtifact) {
	left, right := r.loaded(pair.Left.ArtifactID), r.loaded(pair.Right.ArtifactID)
	a, b := decisionImageName(pair.Left), decisionImageName(pair.Right)
	column := (r.width - 1) / 2
	if !r.zoom && left != nil && right != nil && left.pixels != nil && right.pixels != nil && column >= max(cellWidth(a), cellWidth(b), 1) {
		r.text(a+strings.Repeat(" ", column+1-cellWidth(a))+b, chat.Style{}, 0)
		r.preview(left, right)
		return
	}
	r.image(pair.Left, artifacts)
	r.image(pair.Right, artifacts)
}

func (r *decisionRows) image(ref core.DecisionImageRef, artifacts []core.DecisionArtifact) {
	r.text(decisionImageName(ref), chat.Style{}, 0)
	for _, a := range artifacts {
		if a.ArtifactID != ref.ArtifactID {
			continue
		}
		switch a.Status {
		case core.DecisionArtifactStatusPending:
			r.text(l10n.T("Copying image…"), chat.Muted(), 0)
		case core.DecisionArtifactStatusReady:
			switch p := r.loaded(a.ArtifactID); {
			case p == nil:
				r.text(l10n.T("Image ready"), chat.Muted(), 0)
			case p.err != nil:
				r.text(l10n.F("Image preview failed: %s", core.SanitizeTerminalText(p.err.Error())), chat.Style{}.Foreground(chat.ThemePalette().Error), 0)
			case p.pixels == nil:
				r.text(l10n.T("Loading image…"), chat.Muted(), 0)
			default:
				r.preview(p)
			}
		case core.DecisionArtifactStatusFailed:
			message := l10n.T("Image could not be copied")
			if a.Error != "" {
				message = l10n.F("Image could not be copied: %s", a.Error)
			}
			r.text(message, chat.Style{}.Foreground(chat.ThemePalette().Error), 0)
		}
		return
	}
}

func (b *decisionBody) layoutStatic(in *cardInputs) {
	card, width := in.decision, in.width
	rows := decisionRows{width: width, height: in.imageHeight, zoom: in.zoom, previews: in.previews}
	bold := chat.Style{}.Add(chat.ModifierBold)
	rows.text(card.Headline, bold, 0)
	if strings.TrimSpace(card.Summary) != "" {
		rows.text(card.Summary, chat.Style{}, 0)
	}
	if strings.TrimSpace(card.Recommendation) != "" {
		if strings.TrimSpace(card.Summary) != "" {
			rows.blank()
		}
		rows.prose(card.Recommendation, chat.Style{}, 0, []chat.Span{chat.StyledSpan(l10n.T("Recommendation:")+" ", chat.Muted())}, nil, nil)
	}
	for _, block := range card.Evidence {
		rows.blank()
		switch block := block.(type) {
		case core.DecisionEvidenceTable:
			if block.Title != "" {
				rows.text(block.Title, bold, 0)
			}
			for _, line := range decisionTableLines(block, width) {
				rows.rows = append(rows.rows, decisionRow{line: line})
			}
			if block.Note != "" {
				rows.text(block.Note, chat.Muted(), 0)
			}
		case core.DecisionEvidenceMarkdown:
			if block.Title != "" {
				rows.text(block.Title, bold, 0)
			}
			rows.text(block.Text, chat.Style{}, 0)
		case core.DecisionEvidenceImage:
			if block.Title != "" {
				rows.text(block.Title, bold, 0)
			}
			rows.image(block.Ref(), card.Artifacts)
		case core.DecisionEvidenceImagePair:
			if block.Title != "" {
				rows.text(block.Title, bold, 0)
			}
			rows.pair(block, card.Artifacts)
		}
	}
	rows.blank()
	b.intro = rows.take()
	b.options = make([]decisionOptionLayout, len(card.Options))
	for index, option := range card.Options {
		if option.Consequence != "" {
			rows.prose(option.Consequence, chat.Muted(), 5, []chat.Span{chat.RawSpan("     ")}, nil, nil)
		}
		b.options[index].consequence = rows.take()
	}
	b.context = make([]decisionQALayout, len(card.ContextQA))
	if len(card.ContextQA) > 0 {
		rows.blank()
		rows.text(l10n.T("Context"), chat.Muted().Add(chat.ModifierBold), 0)
	}
	b.contextHeading = rows.take()
	if len(card.UserQuestions) > 0 {
		rows.blank()
		rows.text(l10n.T("You asked"), bold, 0)
		for _, q := range card.UserQuestions {
			rows.text(q.Question, chat.Style{}, 2)
		}
	}
	b.questions = rows.take()
}

func (b *decisionBody) sections(in *cardInputs) [][]decisionRow {
	card := in.decision
	if b.intro == nil {
		b.layoutStatic(in)
	}
	glyphs := chat.ThemeGlyphs()
	bold := chat.Style{}.Add(chat.ModifierBold)
	rows := decisionRows{width: in.width}
	sections := [][]decisionRow{b.intro}
	for index, option := range card.Options {
		layout := &b.options[index]
		selected := option.ID == in.selected
		if layout.label == nil || layout.selected != selected || layout.blocked != in.blocked {
			caret := "  "
			numberStyle := chat.Actionable().Add(chat.ModifierBold)
			labelStyle := bold
			if selected {
				caret = glyphs.Selected + " "
				numberStyle = chat.ActiveControl()
				labelStyle = bold.Patch(chat.Selection(true))
			}
			if in.blocked {
				numberStyle, labelStyle = chat.Muted(), chat.Muted()
			}
			spans := []chat.Span{
				chat.RawSpan(caret),
				chat.StyledSpan(fmt.Sprintf("%d", index+1), numberStyle),
				chat.RawSpan("  "),
			}
			var suffix []chat.Span
			if option.Recommended {
				suffix = append(suffix, chat.StyledSpan("  "+l10n.Tc("decision option", "recommended"), chat.Muted()))
			}
			rows.prose(option.Label, labelStyle, 5, spans, suffix, &SurfaceControlDecision{DecisionID: card.DecisionID, Kind: decisionControlOption, Index: index})
			layout.label = rows.take()
			layout.selected, layout.blocked = selected, in.blocked
		}
		sections = append(sections, layout.label, layout.consequence)
	}
	sections = append(sections, b.contextHeading)
	for index, qa := range card.ContextQA {
		open := in.expanded != "" && in.expanded[index] == '1'
		layout := &b.context[index]
		if layout.rows == nil || layout.open != open {
			mark := glyphs.Dropdown
			if open {
				mark = glyphs.Dropup
			}
			rows.prose(qa.Question, chat.Style{}, 5, []chat.Span{
				chat.RawSpan(mark + " "),
				chat.StyledSpan(fmt.Sprintf("?%d", index+1), chat.Actionable().Add(chat.ModifierBold)),
				chat.RawSpan(" "),
			}, nil, &SurfaceControlDecision{DecisionID: card.DecisionID, Kind: decisionControlQA, Index: index})
			if open {
				rows.prose(qa.Answer, chat.Style{}, 4, []chat.Span{chat.RawSpan("    ")}, nil, nil)
				if qa.Citation != "" {
					rows.prose(qa.Citation, chat.Muted(), 6, []chat.Span{chat.StyledSpan("    — ", chat.Muted())}, nil, nil)
				}
			}
			*layout = decisionQALayout{rows: rows.take(), open: open}
		}
		sections = append(sections, layout.rows)
	}
	return append(sections, b.questions)
}

func decisionAge(nowMs, createdMs int64) string {
	if createdMs < 1_000 {
		return l10n.T("age unknown")
	}
	seconds := max((nowMs-createdMs)/1000, 0)
	switch {
	case seconds < 60:
		return l10n.T("just now")
	case seconds < 3600:
		return l10n.Count(seconds/60, "%dm ago", "%dm ago", seconds/60)
	case seconds < 86400:
		return l10n.Count(seconds/3600, "%dh ago", "%dh ago", seconds/3600)
	default:
		return l10n.Count(seconds/86400, "%dd ago", "%dd ago", seconds/86400)
	}
}

func (c *streamContext) decisionStatusText(card *core.DecisionCard, active bool) (string, chat.Style) {
	palette := chat.ThemePalette()
	state := &c.dashboard.notifications.decisions
	flight, inFlight := state.inFlight[card.DecisionID]
	switch {
	case inFlight && flight.done:
		return l10n.T("Sent — waiting for the card to clear."), chat.Muted()
	case inFlight && flight.kind == core.DecisionResponseKindDismiss:
		return l10n.T("Dismissing…"), chat.Muted()
	case inFlight:
		return l10n.T("Sending your answer…"), chat.Muted()
	case state.errors[card.DecisionID] != "":
		return state.errors[card.DecisionID], chat.Style{}.Foreground(palette.Error)
	}
	if active && state.qaArmed == card.DecisionID {
		return l10n.F("Context: press 1–%d to toggle, Esc to cancel.", len(card.ContextQA)), chat.Muted()
	}
	prefix := ""
	if _, ok := readyArtifact(card, ""); active && ok {
		prefix = l10n.T("z zoom · v browser")
		if c.dashboard.focus == FocusNotifications || c.dashboard.focus == FocusDecisionReply {
			prefix = l10n.T("Tab then z zoom · v browser")
		}
		prefix += " · "
	}
	navigation := c.conversation && c.dashboard.focus == FocusSessionDecisions
	if _, index, chosen := c.dashboard.selectedDecisionOption(card); chosen && (active || !c.conversation) {
		if !navigation {
			return prefix + l10n.F("Option %d chosen · Tab to actions · Alt+%d clears", index+1, index+1), chat.Muted()
		}
		return prefix + l10n.F("Option %d chosen · Enter edit reply · Alt+%d clears", index+1, index+1), chat.Muted()
	}
	// The keys act on the active card, so only it advertises them.
	if !active {
		return "", chat.Muted()
	}
	hints := []string{l10n.T("Tab to Ask or Steer · Alt+1-9 choose")}
	if navigation {
		hints[0] = l10n.T("Enter edit reply · Alt+1-9 choose")
	}
	if len(card.ContextQA) > 0 {
		hints = append(hints, l10n.T("Alt+q 1-9 context"))
	}
	return prefix + strings.Join(hints, " · "), chat.Muted()
}

// sessionDecision uses the last painted card identity, so a feed update
// between frames cannot redirect a reply to its replacement.
func (d *DashboardState) sessionDecision() *core.DecisionCard {
	pane := &d.inlineDecisions
	id, ok := d.CurrentSessionID()
	if !ok || pane.area.Empty() || pane.step != 0 || !d.ChatInputAvailable(id) {
		return nil
	}
	card := d.decisionCard(pane.active)
	if card == nil || card.SessionID != id {
		return nil
	}
	return card
}

func (d *DashboardState) decisionCanSend(card *core.DecisionCard) bool {
	reply := d.notifications.decisions.replies[decisionReplyKeyPrefix+card.DecisionID]
	return !d.decisionBlocked(card) && reply != nil && strings.TrimSpace(reply.editor.SingleLinePromptText()) != ""
}

// The editor and enabled buttons are consecutive stops. At either end,
// Tab continues around the dashboard's pane ring.
func (d *DashboardState) nextDecisionControl(card *core.DecisionCard, reverse bool) (decisionControlKind, bool) {
	order := []decisionControlKind{decisionControlReply}
	if d.decisionCanSend(card) {
		order = append(order, decisionControlAsk, decisionControlSteer)
	}
	if _, _, chosen := d.selectedDecisionOption(card); chosen && !d.decisionBlocked(card) {
		order = append(order, decisionControlConfirm)
	}
	index := 0
	if d.focus == FocusPriorityButton || d.focus == FocusDecisionButton {
		index = slices.Index(order, d.notifications.decisions.button.Kind)
	}
	if reverse {
		index--
	} else {
		index++
	}
	if index < 0 || index >= len(order) {
		return 0, false
	}
	return order[index], true
}

// Both views use the same order and activate the same controls as a
// click. Focus names a specific card so it cannot follow a replacement.
func (d *DashboardState) decisionReplyKey(pressed paneKey, repeat bool, card *core.DecisionCard, conversation bool) DashboardAction {
	field, button := FocusNotifications, FocusPriorityButton
	if conversation {
		field, button = FocusDecisionReply, FocusDecisionButton
	}
	if d.focus != field && d.focus != button {
		return nil
	}
	target := &d.notifications.decisions.button
	// While z holds the view on the image, the focused control may be out of
	// view: Enter or Esc ends the zoom and shows it instead of acting.
	if d.focus == button && (pressed.code == tea.KeyEnter || pressed.code == tea.KeyEscape) && d.zoomHoldsView(card.DecisionID) {
		images := &d.notifications.decisions.images
		images.zoom, images.reveal = "", ""
		return DashboardActionNone{}
	}
	switch pressed.code {
	case tea.KeyEnter:
		if d.focus != button || pressed.modifiers != 0 || repeat || target.DecisionID != card.DecisionID {
			return DashboardActionNone{}
		}
		return d.activateDecisionControl(*target)
	case tea.KeyTab:
		next, ok := d.nextDecisionControl(card, pressed.backTab)
		switch {
		case !ok:
			d.CycleFocus(pressed.backTab)
		case next == decisionControlReply:
			d.focusDecisionReply(conversation)
		default:
			d.focus = button
			*target = SurfaceControlDecision{DecisionID: card.DecisionID, Conversation: conversation, Kind: next}
			if !conversation {
				d.revealPriorityInput()
			}
		}
		return DashboardActionNone{}
	default:
		if d.focus == button {
			d.focusDecisionReply(conversation)
			if pressed.code == tea.KeyEscape {
				return DashboardActionNone{}
			}
		}
		return nil
	}
}

func (d *DashboardState) sessionDecisionKey(key tea.KeyPressMsg) DashboardAction {
	card := d.sessionDecision()
	if card == nil {
		// Tab still navigates panes during a card change.
		return nil
	}
	if action := d.handleDecisionKey(key, card, true); action != nil {
		return action
	}
	pane := &d.inlineDecisions
	pressed := readPaneKey(key)
	switch pressed.code {
	case tea.KeyTab:
		return nil
	case tea.KeyEscape:
		if d.focus != FocusDecisionReply {
			return nil
		}
		d.focus = FocusSessionDecisions
		return DashboardActionNone{}
	}

	// Typing starts an edit from navigation. Readline shortcuts must
	// never change a saved draft before the editor has focus.
	editable := !d.decisionBlocked(card)
	if editable && pressed.modifiers&^tea.ModShift == 0 && unicode.IsPrint(pressed.code) {
		d.focus = FocusDecisionReply
	}
	// The pane owns scrolling. Cursor keys belong to the editor even
	// while delivery locks it.
	scroll := pressed.code == tea.KeyUp || pressed.code == tea.KeyDown ||
		pressed.code == tea.KeyPgUp || pressed.code == tea.KeyPgDown
	if d.focus == FocusDecisionReply && !scroll {
		if editable {
			reply := d.decisionReplyMut(card.DecisionID, card.SessionID)
			if action := d.editQuickReply(reply, key); action != nil {
				return action
			}
		}
		// Leave dashboard accelerators available, but never interpret
		// typing into a locked field as a dashboard command.
		if pressed.modifiers&^tea.ModShift == 0 || key.IsRepeat {
			return DashboardActionNone{}
		}
		return nil
	}
	if pressed.modifiers != 0 {
		return nil
	}
	height := pane.height
	switch pressed.code {
	case tea.KeyLeft:
		pane.step = -1
	case tea.KeyRight:
		pane.step = 1
	case tea.KeyUp:
		pane.top--
	case tea.KeyDown:
		pane.top++
	case tea.KeyPgUp:
		pane.top -= height
	case tea.KeyPgDown:
		pane.top += height
	case tea.KeyHome:
		pane.top = 0
	case tea.KeyEnd:
		pane.top = pane.rows - height
	case tea.KeyEnter:
		if key.IsRepeat {
			return DashboardActionNone{}
		}
		return d.activateDecisionControl(SurfaceControlDecision{Conversation: true, DecisionID: card.DecisionID, Kind: decisionControlReply})
	default:
		return nil
	}
	pane.top = min(max(0, pane.top), pane.rows-height)
	return DashboardActionNone{}
}
