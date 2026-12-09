// Decision Cards in the Notifications pane (#1889).
//
// The daemon publishes open Decision Cards independently of notification
// cards, in the order it wants them shown. The pane draws them ahead of the
// notification entries it already had, so those keep their order. Go-only:
// the Rust TUI has no Decision Cards.

package tui

import (
	"errors"
	"fmt"
	"net/http"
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

// pendingDecisionAlert waits out the configured notify delay.
type pendingDecisionAlert struct {
	decisionID string
	sessionID  string
	title      string
	headline   string
	received   time.Time
}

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
	// qaArmed: `?` was pressed, so the next digit opens that context item.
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

// SetDecisionCards takes the daemon's open Decision Cards. The first call
// only records what is already open, so attaching does not alert for old
// cards; later calls alert once per decision id, never again when an append
// changes a card already seen.
func (d *DashboardState) SetDecisionCards(cards []core.DecisionCard) {
	if d.decisionAlertSeen != nil && decisionCardsEqual(*d.decisionCards.Get(), cards) {
		return
	}
	state := &d.notifications.decisions
	state.ensure()
	present := make(map[string]struct{}, len(cards))
	sessions := make(map[string]struct{}, len(cards))
	for index := range cards {
		present[cards[index].DecisionID] = struct{}{}
		sessions[cards[index].SessionID] = struct{}{}
	}
	primed := d.decisionAlertSeen != nil
	if !primed {
		d.decisionAlertSeen = map[string]struct{}{}
	}
	notify := d.config.Get().Notify
	for index := range cards {
		card := &cards[index]
		if _, seen := d.decisionAlertSeen[card.DecisionID]; seen {
			continue
		}
		d.decisionAlertSeen[card.DecisionID] = struct{}{}
		if primed && notify.Mode != core.NotifyModeOff {
			d.decisionAlerts = append(d.decisionAlerts, pendingDecisionAlert{
				decisionID: card.DecisionID,
				sessionID:  card.SessionID,
				title:      d.decisionAlertTitle(card.SessionID),
				headline:   card.Headline,
				received:   time.Now(),
			})
		}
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
}

func decisionCardsEqual(a, b []core.DecisionCard) bool {
	if len(a) == 0 || len(b) == 0 {
		return len(a) == len(b)
	}
	return reflect.DeepEqual(a, b)
}

func (d *DashboardState) decisionAlertTitle(sessionID string) string {
	if session := d.state.Get().Sessions.GetShared(sessionID); session != nil {
		return session.ListedTitle()
	}
	return sessionID
}

// dueDecisionAlerts are the queued card alerts whose delay has passed and
// whose card is still open on a session that is not muted or on screen.
func (d *DashboardState) dueDecisionAlerts(pending []pendingDecisionAlert, now time.Time, delay time.Duration) []Notification {
	var due []Notification
	current, hasCurrent := d.CurrentSessionID()
	for _, alert := range pending {
		if max(now.Sub(alert.received), 0) < delay {
			d.decisionAlerts = append(d.decisionAlerts, alert)
			continue
		}
		open := slices.ContainsFunc(*d.decisionCards.Get(), func(card core.DecisionCard) bool {
			return card.DecisionID == alert.decisionID
		})
		session := d.state.Get().Sessions.GetShared(alert.sessionID)
		if !open || session == nil || session.NotificationsIgnored || (hasCurrent && current == alert.sessionID) {
			continue
		}
		due = append(due, Notification{
			SessionID:    alert.sessionID,
			SessionTitle: alert.title,
			Level:        AttentionLevelWaiting,
			Body:         alert.headline,
		})
	}
	return due
}

// decisionEntries are the cards the pane shows, in the daemon's order. A
// muted session shows none, as it shows no other notification.
func (d *DashboardState) decisionEntries() []NotificationEntry {
	var entries []NotificationEntry
	cards := *d.decisionCards.Get()
	for index := range cards {
		card := &cards[index]
		session := d.state.Get().Sessions.GetShared(card.SessionID)
		if session == nil || session.NotificationsIgnored {
			continue
		}
		entries = append(entries, NotificationEntry{
			sessionID: card.SessionID,
			level:     AttentionLevelWaiting,
			title:     session.ListedTitle(),
			project:   d.state.Get().ProjectIdentitySession(session).ProjectName(d.config.Get()),
			recency:   uint64(max(card.CreatedAtMs, 0)),
			decision:  card,
		})
	}
	return entries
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
	if key.Mod.Contains(tea.ModCtrl) || key.Mod.Contains(tea.ModAlt) || key.Mod.Contains(tea.ModSuper) || key.Mod.Contains(tea.ModMeta) {
		return 0, false
	}
	character := key.Code
	if key.Text != "" {
		character = []rune(key.Text)[0]
	}
	if character >= '1' && character <= '9' {
		return int(character - '0'), true
	}
	return 0, false
}

func decisionKeyIsQuestionMark(key tea.KeyPressMsg) bool {
	return key.Text == "?" || (key.Text == "" && key.Code == '?')
}

// handleDecisionKey takes the keys that choose rather than type: a digit
// highlights an option, `?` then a digit opens a context item. They only
// act while the draft is empty, so typing a note never changes a choice.
// Nothing here submits; Enter or the Confirm button does.
func (d *DashboardState) handleDecisionKey(key tea.KeyPressMsg, card *core.DecisionCard) bool {
	state := &d.notifications.decisions
	state.ensure()
	armed := state.qaArmed
	state.qaArmed = false
	if d.decisionReplyMut(card.DecisionID, card.SessionID).editor.SingleLinePromptText() != "" {
		return false
	}
	digit, isDigit := decisionKeyDigit(key)
	if armed && isDigit {
		if digit <= len(card.ContextQA) {
			d.toggleDecisionContext(card, digit-1)
		}
		return true
	}
	switch {
	case isDigit && !card.Suspended:
		if digit <= len(card.Options) {
			d.toggleDecisionOption(card, digit-1)
		}
		return true
	case decisionKeyIsQuestionMark(key) && len(card.ContextQA) > 0:
		state.qaArmed = true
		return true
	}
	return false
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
	id := card.ContextQA[index].ID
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
	case CommandIdNotificationSend, CommandIdNotificationDefault:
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

// decisionTableLines lays a table out in aligned columns. Columns shrink,
// widest first, when the table is wider than width.
func decisionTableLines(table core.DecisionEvidenceTable, width int) []chat.Line {
	cell := func(text string) string { return strings.Join(strings.Fields(text), " ") }
	const gap = 2
	widths := make([]int, len(table.Headers))
	for column, header := range table.Headers {
		widths[column] = cellWidth(cell(header))
	}
	for _, row := range table.Rows {
		for column := range min(len(row), len(widths)) {
			widths[column] = max(widths[column], cellWidth(cell(row[column])))
		}
	}
	total := func() int {
		sum := gap * max(len(widths)-1, 0)
		for _, w := range widths {
			sum += w
		}
		return sum
	}
	for total() > width {
		widest := 0
		for column, w := range widths {
			if w > widths[widest] {
				widest = column
			}
		}
		if widths[widest] <= 3 {
			break
		}
		widths[widest]--
	}
	format := func(cells []string, style chat.Style) chat.Line {
		var text strings.Builder
		for column, w := range widths {
			if column > 0 {
				text.WriteString(strings.Repeat(" ", gap))
			}
			value := ""
			if column < len(cells) {
				value = truncateToCells(cell(cells[column]), w, TruncatePlain)
			}
			text.WriteString(value + strings.Repeat(" ", max(w-cellWidth(value), 0)))
		}
		return chat.LineFrom(chat.StyledSpan(strings.TrimRight(text.String(), " "), style))
	}
	rule := make([]string, len(widths))
	for column, w := range widths {
		rule[column] = strings.Repeat("─", w)
	}
	lines := []chat.Line{
		format(table.Headers, chat.Style{}.Add(chat.ModifierBold)),
		format(rule, chat.Muted()),
	}
	for _, row := range table.Rows {
		lines = append(lines, format(row, chat.Style{}))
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
		open := state.expanded[card.DecisionID][qa.ID]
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
	left := chat.LineFrom(
		chat.StyledSpan(badge, chat.FocusControl()),
		chat.StyledSpan(fmt.Sprintf(" %s · %s · %s", workspace, entry.title, decisionAge(time.Now().UnixMilli(), card.CreatedAtMs)),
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
	canSend := !blocked && (strings.TrimSpace(text) != "" || hasChoice)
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
		button{SurfaceControlNotification(CommandIdNotificationClear), "Dismiss", !blocked},
		button{SurfaceControlNotification(CommandIdNotificationSkip), "Skip", true},
	)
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
	if hasChoice {
		_, index, _ := dashboard.selectedDecisionOption(card)
		return fmt.Sprintf("Option %d chosen — Enter or Confirm sends it; press %d again to clear.", index+1, index+1), chat.Muted()
	}
	hint := "1-9 choose an option, then Enter to confirm"
	if len(card.ContextQA) > 0 {
		hint += " · ?1-?5 context"
	}
	return hint, chat.Muted()
}
