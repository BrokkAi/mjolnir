// Decision Cards in the Priority view (#1889, #1891).
//
// The daemon publishes open Decision Cards independently of notification
// cards. The deck merges them with the notification entries by time (see
// priority.go). Go-only: the Rust TUI has no Decision Cards.

package tui

import (
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// decisionReplyKeyPrefix keys a card's quick-reply draft, so unsent text
// survives switching between cards and republished cards.
const decisionReplyKeyPrefix = "decision:"

const (
	decisionSuspendedHint = "Suspended — resume session to answer"
	decisionSuspendedTag  = "Suspended — resume to answer"
)

type decisionControlKind uint8

const (
	decisionControlOption decisionControlKind = iota
	decisionControlQA
	decisionControlConfirm
	decisionControlResume
)

// SurfaceControlDecision is a control that belongs to one Decision Card. It
// names the card, so a click that lands after the card changed is dropped
// instead of acting on whichever card is displayed now.
type SurfaceControlDecision struct {
	DecisionID string
	Kind       decisionControlKind
	// Index is the option or context item the control belongs to.
	Index int
}

func (SurfaceControlDecision) isSurfaceControl() {}

// decisionInFlight is a response the daemon has not confirmed, or one it
// confirmed whose card the feed has not dropped yet.
type decisionInFlight struct {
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
	// selected is the option highlighted for confirmation. Selecting never
	// submits.
	selected map[string]string
	// expanded are the context items opened inline.
	expanded map[string]map[string]bool
	inFlight map[string]decisionInFlight
	errors   map[string]string
	// replies are per-card draft editors, keyed decisionReplyKeyPrefix+id.
	replies map[string]*QuickReply
	// qaArmed means the next digit opens a context item.
	qaArmed bool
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

// SetDecisionCards updates the daemon's open cards.
func (d *DashboardState) SetDecisionCards(cards []core.DecisionCard) {
	if decisionCardsEqual(*d.decisionCards.Get(), cards) {
		return
	}
	before := d.notificationEntries()
	state := &d.notifications.decisions
	state.ensure()
	present := make(map[string]struct{}, len(cards))
	sessions := make(map[string]struct{}, len(cards))
	for index := range cards {
		present[cards[index].DecisionID] = struct{}{}
		sessions[cards[index].SessionID] = struct{}{}
	}
	prune := func(id string) bool { _, ok := present[id]; return !ok }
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
	d.notifications.skipped = slices.DeleteFunc(d.notifications.skipped, func(card SkippedCard) bool {
		decision, ok := card.(SkippedCardDecision)
		return ok && prune(decision.Value)
	})
	d.decisionSessions = sessions
	d.decisionCards.Set(slices.Clone(cards))
	after := d.notificationEntries()
	if len(before) == 0 || len(after) == 0 {
		state.qaArmed = false
	} else if identity := after[0].identity(); !before[0].matches(&identity) {
		state.qaArmed = false
	}
}

func decisionCardsEqual(a, b []core.DecisionCard) bool {
	if len(a) == 0 || len(b) == 0 {
		return len(a) == len(b)
	}
	return reflect.DeepEqual(a, b)
}

// decisionEntries are the cards the deck can show. A muted session shows
// none, as it shows no other notification, except its review check-in.
func (d *DashboardState) decisionEntries() []NotificationEntry {
	var entries []NotificationEntry
	for _, candidate := range d.priorityCandidates() {
		if candidate.decision != nil {
			entries = append(entries, d.decisionEntry(candidate.decision))
		}
	}
	return entries
}

// decisionVisible is whether the deck can show the card: its session is
// listed, and either not muted or the card is a review check-in, a gate that
// only this view can answer.
func (d *DashboardState) decisionVisible(card *core.DecisionCard) bool {
	session := d.state.Get().Sessions.GetShared(card.SessionID)
	return session != nil && (!session.NotificationsIgnored || card.IsReviewCheckin())
}

// decisionEntry is the deck entry of a visible card.
func (d *DashboardState) decisionEntry(card *core.DecisionCard) NotificationEntry {
	session := d.state.Get().Sessions.GetShared(card.SessionID)
	return NotificationEntry{
		sessionID: card.SessionID,
		level:     AttentionLevelWaiting,
		title:     session.ListedTitle(),
		project:   d.state.Get().ProjectIdentitySession(session).ProjectName(d.config.Get()),
		recency:   uint64(max(card.CreatedAtMs, 0)),
		decision:  card,
	}
}

func (d *DashboardState) decisionCard(decisionID string) *core.DecisionCard {
	cards := *d.decisionCards.Get()
	if index := slices.IndexFunc(cards, func(card core.DecisionCard) bool { return card.DecisionID == decisionID }); index >= 0 {
		return &cards[index]
	}
	return nil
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

// replyMut is the editor of the card identity names: the card's own draft
// for a Decision Card, else the session's quick reply.
func (d *DashboardState) replyMut(identity CardIdentity, sessionID string) *QuickReply {
	if identity.decisionID != "" {
		return d.decisionReplyMut(identity.decisionID, sessionID)
	}
	return d.quickReplyMut(sessionID)
}

// existingReply is replyMut without creating an editor.
func (d *DashboardState) existingReply(entry *NotificationEntry, sessionID string) (*QuickReply, bool) {
	if entry.decision != nil {
		reply, ok := d.notifications.decisions.replies[decisionReplyKeyPrefix+entry.decision.DecisionID]
		return reply, ok
	}
	reply, ok := d.notifications.replies[sessionID]
	return reply, ok
}

func (d *DashboardState) decisionBlocked(card *core.DecisionCard) bool {
	if card.Suspended {
		return true
	}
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

func (d *DashboardState) handleDecisionKey(key tea.KeyPressMsg, card *core.DecisionCard) bool {
	state := &d.notifications.decisions
	state.ensure()
	digit, isDigit := decisionKeyDigit(key)
	if state.qaArmed {
		state.qaArmed = false
		if key.Code == tea.KeyEscape {
			return true
		}
		if isDigit {
			if digit <= len(card.ContextQA) {
				d.toggleDecisionContext(card, digit-1)
			}
			return true
		}
	}
	if key.Mod == tea.ModAlt && isDigit {
		if !card.Suspended && digit <= len(card.Options) {
			d.toggleDecisionOption(card, digit-1)
		}
		return true
	}
	if key.Mod == tea.ModAlt && (key.Code == 'q' || key.Code == 'Q') && len(card.ContextQA) > 0 {
		state.qaArmed = true
		return true
	}
	return false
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
	selected := d.notifications.decisions.selected[card.DecisionID]
	if selected == "" {
		return core.DecisionOption{}, 0, false
	}
	for index, option := range card.Options {
		if option.ID == selected {
			return option, index, true
		}
	}
	return core.DecisionOption{}, 0, false
}

// activateDecision handles the commands that mean something different on a
// Decision Card. It reports false for those the generic card code handles
// (Go to Session, Skip, and Enter on an empty draft with nothing chosen).
func (d *DashboardState) activateDecision(gesture NotificationGesture, blank bool) (DashboardAction, bool) {
	card := d.decisionCard(gesture.identity.decisionID)
	if card == nil {
		return DashboardActionNone{}, true
	}
	switch gesture.command {
	case CommandIdNotificationSend:
		// The Send button beside Quick Reply sends the draft as a note, and
		// only a draft: confirming a highlighted option is Enter, or its own
		// button.
		if blank {
			return DashboardActionNone{}, true
		}
		if card.Suspended {
			d.SetNotice(decisionSuspendedHint)
			return DashboardActionNone{}, true
		}
		return d.submitDecision(card, core.DecisionResponseKindNote, "", gesture.text), true
	case CommandIdNotificationDefault:
		option, _, chosen := d.selectedDecisionOption(card)
		if blank && !chosen {
			return nil, false
		}
		if card.Suspended {
			d.SetNotice(decisionSuspendedHint)
			return DashboardActionNone{}, true
		}
		if chosen {
			return d.submitDecision(card, core.DecisionResponseKindOption, option.ID, strings.TrimSpace(gesture.text)), true
		}
		return d.submitDecision(card, core.DecisionResponseKindNote, "", gesture.text), true
	case CommandIdNotificationClear:
		// A review check-in is answered, never dismissed: dismissing it
		// would leave the review waiting on a gate nobody opened.
		if card.IsReviewCheckin() {
			return DashboardActionNone{}, true
		}
		if card.Suspended {
			d.SetNotice(decisionSuspendedHint)
			return DashboardActionNone{}, true
		}
		return d.submitDecision(card, core.DecisionResponseKindDismiss, "", ""), true
	case CommandIdNotificationIgnoreSession,
		CommandIdNotificationRestore,
		CommandIdNotificationPreviousMessage,
		CommandIdNotificationNextMessage:
		// Restoring a draft already happened; a card has no other items
		// to move between, and muting a session is not part of a decision.
		return DashboardActionNone{}, true
	}
	return nil, false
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
		state.errors[card.DecisionID] = fmt.Sprintf("Could not send: %v", err)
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

// activateDecisionControl runs a click on one of the card's own controls.
func (d *DashboardState) activateDecisionControl(control SurfaceControlDecision) DashboardAction {
	entries := d.notificationEntries()
	if len(entries) == 0 || entries[0].decision == nil || entries[0].decision.DecisionID != control.DecisionID {
		return DashboardActionNone{}
	}
	card := entries[0].decision
	switch control.Kind {
	case decisionControlOption:
		d.toggleDecisionOption(card, control.Index)
	case decisionControlQA:
		d.toggleDecisionContext(card, control.Index)
	case decisionControlConfirm:
		option, _, chosen := d.selectedDecisionOption(card)
		if !chosen {
			return DashboardActionNone{}
		}
		note := strings.TrimSpace(d.decisionReplyMut(card.DecisionID, card.SessionID).editor.SingleLinePromptText())
		return d.submitDecision(card, core.DecisionResponseKindOption, option.ID, note)
	case decisionControlResume:
		return d.BeginResumeFor(card.SessionID)
	}
	return DashboardActionNone{}
}

// DecisionResponseFinished applies the daemon's answer to a response this
// pane sent. A failure keeps the draft and shows the reason on the card; a
// success holds the card until the feed drops it. False when the response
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
		message := decisionFailureText(result)
		state.errors[decisionID] = message
		if reply != nil && flight.text != "" && reply.editor.SingleLinePromptText() != flight.text {
			reply.keepUnsent(flight.text, &message)
		}
		return true
	}
	flight.done = true
	state.inFlight[decisionID] = flight
	delete(state.selected, decisionID)
	if reply != nil && flight.text != "" && reply.editor.SingleLinePromptText() == flight.text {
		reply.editor.ClearDraft()
	}
	return true
}

func decisionFailureText(err error) string {
	var api *client.HttpApiError
	if errors.As(err, &api) && api.Status == http.StatusConflict {
		return "Not sent — " + api.Message
	}
	return "Not sent: " + err.Error()
}

// decisionRow is one drawn row of a card's body. The control is on the
// first row of an item only, because a control has one hitbox.
type decisionRow struct {
	line    chat.Line
	control *SurfaceControlDecision
}

type decisionRows struct {
	rows  []decisionRow
	width int
}

func (r *decisionRows) blank() { r.rows = append(r.rows, decisionRow{}) }

func (r *decisionRows) add(spans []chat.Span, indent int, control *SurfaceControlDecision) {
	for index, row := range chat.WrapStyledLine(chat.LineFrom(spans...), max(r.width, 1), indent) {
		item := decisionRow{line: row}
		if index == 0 {
			item.control = control
		}
		r.rows = append(r.rows, item)
	}
}

// text adds text, one wrapped paragraph per source line.
func (r *decisionRows) text(text string, style chat.Style, indent int) {
	for _, line := range strings.Split(text, "\n") {
		if strings.TrimSpace(line) == "" {
			r.blank()
			continue
		}
		r.add([]chat.Span{chat.StyledSpan(line, style)}, indent, nil)
	}
}

// markdown draws markdown source as wrapped text, headings in bold. It
// does not interpret the rest of the syntax.
func (r *decisionRows) markdown(text string) {
	for _, line := range strings.Split(text, "\n") {
		trimmed := strings.TrimLeft(line, "#")
		switch {
		case strings.TrimSpace(line) == "":
			r.blank()
		case trimmed != line && strings.HasPrefix(trimmed, " "):
			r.add([]chat.Span{chat.StyledSpan(strings.TrimSpace(trimmed), chat.Style{}.Add(chat.ModifierBold))}, 0, nil)
		default:
			r.add([]chat.Span{chat.RawSpan(line)}, 2, nil)
		}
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

// decisionBody is everything the card says, laid out for width.
func (d *DashboardState) decisionBody(card *core.DecisionCard, width int) []decisionRow {
	state := &d.notifications.decisions
	rows := decisionRows{width: width}
	bold := chat.Style{}.Add(chat.ModifierBold)
	rows.text(card.Headline, bold, 0)
	if card.Summary != "" {
		rows.text(card.Summary, chat.Style{}, 0)
	}
	if card.Recommendation != "" {
		rows.add([]chat.Span{
			chat.StyledSpan("Recommendation: ", chat.Muted()),
			chat.RawSpan(card.Recommendation),
		}, 0, nil)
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
			rows.markdown(block.Text)
		}
	}
	selected := state.selected[card.DecisionID]
	glyphs := chat.ThemeGlyphs()
	blocked := d.decisionBlocked(card)
	rows.blank()
	for index, option := range card.Options {
		caret := "  "
		numberStyle := chat.Actionable().Add(chat.ModifierBold)
		labelStyle := bold
		if option.ID == selected {
			caret = glyphs.Selected + " "
			numberStyle = chat.ActiveControl()
			labelStyle = bold.Patch(chat.Selection(true))
		}
		if blocked {
			numberStyle, labelStyle = chat.Muted(), chat.Muted()
		}
		spans := []chat.Span{
			chat.RawSpan(caret),
			chat.StyledSpan(fmt.Sprintf("%d", index+1), numberStyle),
			chat.RawSpan("  "),
			chat.StyledSpan(option.Label, labelStyle),
		}
		if option.Recommended {
			spans = append(spans, chat.StyledSpan("  recommended", chat.Muted()))
		}
		rows.add(spans, 5, &SurfaceControlDecision{DecisionID: card.DecisionID, Kind: decisionControlOption, Index: index})
		if option.Consequence != "" {
			rows.add([]chat.Span{chat.RawSpan("     "), chat.StyledSpan(option.Consequence, chat.Muted())}, 5, nil)
		}
	}
	if len(card.ContextQA) > 0 {
		rows.blank()
		rows.text("Context", chat.Muted().Add(chat.ModifierBold), 0)
	}
	for index, qa := range card.ContextQA {
		open := state.expanded[card.DecisionID][decisionQAKey(card.ContextQA, index)]
		mark := glyphs.Dropdown
		if open {
			mark = glyphs.Dropup
		}
		rows.add([]chat.Span{
			chat.RawSpan(mark + " "),
			chat.StyledSpan(fmt.Sprintf("?%d", index+1), chat.Actionable().Add(chat.ModifierBold)),
			chat.RawSpan(" " + qa.Question),
		}, 5, &SurfaceControlDecision{DecisionID: card.DecisionID, Kind: decisionControlQA, Index: index})
		if open {
			rows.add([]chat.Span{chat.RawSpan("    " + qa.Answer)}, 4, nil)
			if qa.Citation != "" {
				rows.add([]chat.Span{chat.StyledSpan("    — "+qa.Citation, chat.Muted())}, 6, nil)
			}
		}
	}
	return rows.rows
}

func decisionAge(nowMs, createdMs int64) string {
	if createdMs <= 0 {
		return "age unknown"
	}
	seconds := max((nowMs-createdMs)/1000, 0)
	switch {
	case seconds < 60:
		return "just now"
	case seconds < 3600:
		return fmt.Sprintf("%dm ago", seconds/60)
	case seconds < 86400:
		return fmt.Sprintf("%dh ago", seconds/3600)
	default:
		return fmt.Sprintf("%dd ago", seconds/86400)
	}
}

// renderDecisionCard draws the displayed Decision Card inside the pane's
// frame: a header, a scrollable body, a status row, the quick reply and
// the buttons.
func renderDecisionCard(
	frame *chat.Frame,
	inner uv.Rectangle,
	dashboard *DashboardState,
	entry *NotificationEntry,
	focused bool,
) {
	pane := &dashboard.notifications
	state := &pane.decisions
	state.ensure()
	card := entry.decision
	palette := chat.ThemePalette()
	flight, inFlight := state.inFlight[card.DecisionID]
	blocked := dashboard.decisionBlocked(card)
	_, _, hasChoice := dashboard.selectedDecisionOption(card)
	pane.textRows = nil
	pane.formText = nil

	// Header: badge, where it is from, how old it is, and the live state.
	workspace := entry.project
	if session := dashboard.state.Get().Sessions.GetShared(card.SessionID); session != nil {
		workspace = dashboard.workspaceDisplayName(session.WorkspaceID)
	}
	status, statusStyle := "", chat.Style{}
	switch {
	case card.Suspended:
		status, statusStyle = decisionSuspendedTag, chat.Style{}.Foreground(palette.Warning)
	case dashboard.sessionIsWorking(card.SessionID):
		status, statusStyle = chat.ThemeGlyphs().Bullet+" working", chat.Style{}.Foreground(palette.SessionActivity)
	}
	statusWidth := cellWidth(status)
	if statusWidth > 0 {
		statusWidth = min(statusWidth+1, inner.Dx())
	}
	badge := " DECISION "
	where := workspace
	if card.IsReviewCheckin() {
		badge = fmt.Sprintf(" Review check-in (round %d) ", card.ReviewRound)
		if card.ReviewRoot != "" {
			where = filepath.Base(card.ReviewRoot) + " · " + workspace
		}
	}
	left := chat.LineFrom(
		chat.StyledSpan(badge, chat.FocusControl()),
		chat.StyledSpan(fmt.Sprintf(" %s · %s · %s", where, entry.title, decisionAge(time.Now().UnixMilli(), card.CreatedAtMs)),
			chat.Style{}.Foreground(palette.Secondary).Add(chat.ModifierBold)),
	)
	leftWidth := max(inner.Dx()-statusWidth, 0)
	frame.RenderWidget(
		chat.NewParagraph(chat.TextFrom(chat.TruncateLineToWidth(left, leftWidth))),
		uv.Rect(inner.Min.X, inner.Min.Y, leftWidth, 1),
	)
	if statusWidth > 0 {
		frame.RenderWidget(
			chat.NewParagraph(chat.TextFrom(chat.StyledLine(truncateToCells(status, statusWidth-1, TruncatePlain), statusStyle))),
			uv.Rect(inner.Max.X-statusWidth+1, inner.Min.Y, statusWidth-1, 1),
		)
	}

	height := inner.Dy()
	if height < 3 {
		return
	}
	buttonsY := inner.Max.Y - 1
	replyY := inner.Max.Y - 2
	bodyBottom := replyY
	statusY := -1
	if height >= 5 {
		statusY = replyY - 1
		bodyBottom = statusY
	}
	body := uv.Rect(inner.Min.X+1, inner.Min.Y+1, max(inner.Dx()-2, 0), max(bodyBottom-(inner.Min.Y+1), 0))
	rows := dashboard.decisionBody(card, body.Dx())
	maxScroll := min(max(len(rows)-body.Dy(), 0), 1<<16-1)
	pane.scroll = min(pane.scroll, uint16(maxScroll))
	registered := map[SurfaceControlDecision]bool{}
	for offset := range body.Dy() {
		index := int(pane.scroll) + offset
		if index >= len(rows) {
			break
		}
		row := rows[index]
		area := uv.Rect(body.Min.X, body.Min.Y+offset, body.Dx(), 1)
		frame.RenderWidget(chat.NewParagraph(chat.TextFrom(row.line)), area)
		if row.control != nil && !registered[*row.control] {
			registered[*row.control] = true
			enabled := row.control.Kind == decisionControlQA || !blocked
			dashboard.surfaceForm.Register(*row.control, chat.ControlKindButton{}, area, enabled)
		}
	}

	// Status row: the one thing to know right now.
	if statusY >= 0 {
		text, style := decisionStatusText(dashboard, card, flight, inFlight, hasChoice)
		frame.RenderWidget(
			chat.NewParagraph(chat.TextFrom(chat.StyledLine(truncateToCells(text, max(inner.Dx()-2, 0), TruncatePlain), style))),
			uv.Rect(inner.Min.X+1, statusY, max(inner.Dx()-2, 0), 1),
		)
	}

	// Quick reply: this card's own draft, answered through RespondDecision.
	reply := dashboard.decisionReplyMut(card.DecisionID, card.SessionID)
	text := reply.editor.SingleLinePromptText()
	canSend := !blocked && strings.TrimSpace(text) != ""
	sendLabel := " Send "
	switch {
	case inFlight && flight.done:
		sendLabel = " Sent "
	case inFlight:
		sendLabel = " Sending… "
	}
	sendWidth := min(chat.RawLine(sendLabel).Width(), inner.Dx())
	sendArea := uv.Rect(max(inner.Max.X-sendWidth, 0), replyY, sendWidth, 1)
	frame.RenderWidget(
		chat.NewParagraph(chat.RawText("Quick reply: ")).WithStyle(chat.Muted()),
		uv.Rect(inner.Min.X, replyY, min(13, inner.Dx()), 1),
	)
	input := uv.Rect(inner.Min.X+13, replyY, max(sendArea.Min.X-(inner.Min.X+14), 0), 1)
	reply.editor.DrawSingleLinePrompt(frame, input, focused && !dashboard.ModalOpen())
	dashboard.surfaceForm.Register(SurfaceControlNotification(CommandIdNotificationSend), chat.ControlKindButton{}, sendArea, canSend)
	sendStyle := chat.Muted()
	if canSend {
		sendStyle = chat.Actionable().Patch(chat.Raised())
	}
	frame.RenderWidget(chat.NewParagraph(chat.RawText(sendLabel)).WithStyle(sendStyle), sendArea)

	// Buttons: confirm a highlighted option, resume or open the session,
	// dismiss, skip.
	type button struct {
		control SurfaceControl
		label   string
		enabled bool
	}
	var buttons []button
	if hasChoice {
		_, index, _ := dashboard.selectedDecisionOption(card)
		buttons = append(buttons, button{
			SurfaceControlDecision{DecisionID: card.DecisionID, Kind: decisionControlConfirm},
			fmt.Sprintf("Confirm option %d", index+1), !blocked,
		})
	}
	if card.Suspended {
		buttons = append(buttons, button{SurfaceControlDecision{DecisionID: card.DecisionID, Kind: decisionControlResume}, "Resume", true})
	}
	buttons = append(buttons,
		button{SurfaceControlNotification(CommandIdNotificationOpen), "Go to Session", true},
	)
	if !card.IsReviewCheckin() {
		buttons = append(buttons, button{SurfaceControlNotification(CommandIdNotificationClear), "Dismiss", !blocked})
	}
	buttons = append(buttons, button{SurfaceControlNotification(CommandIdNotificationSkip), "Skip", true})
	x := inner.Min.X
	for _, item := range buttons {
		width := chat.RawLine(item.label).Width() + 2
		if x+width > inner.Max.X {
			break
		}
		area := uv.Rect(x, buttonsY, width, 1)
		dashboard.surfaceForm.Register(item.control, chat.ControlKindButton{}, area, item.enabled)
		style := chat.Muted()
		if item.enabled {
			style = chat.Actionable().Patch(chat.Raised())
		}
		frame.RenderWidget(chat.NewParagraph(chat.RawText(" "+item.label+" ")).WithStyle(style), area)
		x += width + 1
	}
}

func decisionStatusText(
	dashboard *DashboardState,
	card *core.DecisionCard,
	flight decisionInFlight,
	inFlight, hasChoice bool,
) (string, chat.Style) {
	palette := chat.ThemePalette()
	state := &dashboard.notifications.decisions
	switch {
	case inFlight && flight.done:
		return "Sent — waiting for the card to clear.", chat.Muted()
	case inFlight && flight.kind == core.DecisionResponseKindDismiss:
		return "Dismissing…", chat.Muted()
	case inFlight:
		return "Sending your answer…", chat.Muted()
	case state.errors[card.DecisionID] != "":
		return state.errors[card.DecisionID], chat.Style{}.Foreground(palette.Error)
	case card.Suspended:
		return decisionSuspendedHint, chat.Style{}.Foreground(palette.Warning)
	}
	if reply := state.replies[decisionReplyKeyPrefix+card.DecisionID]; reply != nil {
		if _, restorable := reply.restoreCandidate(); restorable {
			return "Unsent reply kept; Alt+Enter restores it.", chat.Muted()
		}
	}
	if state.qaArmed {
		return fmt.Sprintf("Context: press 1–%d to toggle, Esc to cancel.", len(card.ContextQA)), chat.Muted()
	}
	if hasChoice {
		_, index, _ := dashboard.selectedDecisionOption(card)
		return fmt.Sprintf("Option %d chosen — Enter or Confirm sends it; Alt+%d clears.", index+1, index+1), chat.Muted()
	}
	hint := "Alt+1-9 choose option, Enter confirms"
	if len(card.ContextQA) > 0 {
		hint += " · Alt+q 1-9 context"
	}
	return hint, chat.Muted()
}
