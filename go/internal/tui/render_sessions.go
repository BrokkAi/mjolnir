// Port of mj-tui/src/render/sessions.rs.
package tui

import (
	"fmt"
	"iter"
	"math"
	"slices"
	"strings"
	"time"

	uv "github.com/charmbracelet/ultraviolet"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// SessionRowsRendered is the session-row rendering results that the caller
// folds back into the combined surface's mouse hitboxes once the borrow of
// the session list has ended.
//
// The pairs name what each row drew, a session ID or a project key, in the
// shape DashboardState keeps them.
type SessionRowsRendered struct {
	sessionRowAreas     []wiretypes.DaemonPair[string, uv.Rectangle]
	projectHeadingAreas []wiretypes.DaemonPair[string, uv.Rectangle]
	priorityRowArea     *uv.Rectangle
}

// priorityRowHeight is the rows the pinned Priority row takes below the
// action row when nothing waits; see [DashboardState.prioritySidebarRows].
const priorityRowHeight = 1

// priorityRowSpacing is the blank row separating the pinned Priority row(s)
// from the project lists below when space permits.
const priorityRowSpacing = 1

// paneSizeControlsWidthWithMaximum is the width of the three size controls.
// Rust's PANE_SIZE_CONTROLS_WIDTH; renamed because its camelCase form is the
// function paneSizeControlsWidth.
const paneSizeControlsWidthWithMaximum = 11

// paneSizeControlsWidthWithoutMaximum is the width of the controls without
// the maximize chip.
const paneSizeControlsWidthWithoutMaximum = 7

// paneSizeControlWidth is the width of one padded control chip.
const paneSizeControlWidth = 3

// paneSizeControlsWidth is the width a pane's visible size controls take.
func paneSizeControlsWidth(maximizeEnabled bool) int {
	if maximizeEnabled {
		return paneSizeControlsWidthWithMaximum
	}
	return paneSizeControlsWidthWithoutMaximum
}

// paneTitleContentWidth is the width left for a pane's left title after
// preserving the border, a gap, and the currently visible right-aligned size
// controls.
func paneTitleContentWidth(width int, maximizeEnabled bool) int {
	return max(width-(2+1+paneSizeControlsWidth(maximizeEnabled)), 0)
}

// displayedPaneSize is the size the controls mark as active: a maximized
// pane whose maximize control is hidden shows as standard.
func displayedPaneSize(active core.PaneSize, maximizeEnabled bool) core.PaneSize {
	if active == core.PaneSizeMaximized && !maximizeEnabled {
		return core.PaneSizeStandard
	}
	return active
}

// paneSizeControls is the title-bar controls. Their padded backgrounds are
// the buttons; the unstyled cells between them keep inactive controls
// visually distinct.
func paneSizeControls(active core.PaneSize, maximizeEnabled bool) chat.Line {
	active = displayedPaneSize(active, maximizeEnabled)
	glyphs := chat.ThemeGlyphs()
	controls := []struct {
		size  core.PaneSize
		glyph string
	}{
		{core.PaneSizeMinimized, glyphs.SizeMinimized},
		{core.PaneSizeStandard, glyphs.SizeStandard},
		{core.PaneSizeMaximized, glyphs.SizeMaximized},
	}
	var spans []chat.Span
	for _, control := range controls {
		if control.size == core.PaneSizeMaximized && !maximizeEnabled {
			continue
		}
		if len(spans) > 0 {
			spans = append(spans, chat.RawSpan(" "))
		}
		style := chat.Actionable().Background(chat.ThemePalette().Surface)
		if control.size == active {
			style = chat.ActiveControl()
		}
		spans = append(spans, chat.StyledSpan(" "+control.glyph+" ", style))
	}
	return chat.LineFrom(spans...).RightAligned()
}

// minimizedPaneSizeControls: minimized panes have no right border, but keep
// its column as horizontal rule so their controls line up with those in a
// fully bordered pane.
func minimizedPaneSizeControls(focused bool, maximizeEnabled bool) chat.Line {
	controls := paneSizeControls(core.PaneSizeMinimized, maximizeEnabled)
	controls.Spans = append(controls.Spans, chat.RawSpan(chat.ThemeGlyphs().Rule))
	return controls
}

// PaneSizeControlArea is one size control chip on screen (Rust's
// `(SupportPane, PaneSize, Rect)`).
type PaneSizeControlArea struct {
	Pane SupportPane
	Size core.PaneSize
	Area uv.Rectangle
}

// paneSizeControlAreas is the screen rectangles occupied by the padded
// control chips in a bordered pane's right-aligned title.
func paneSizeControlAreas(area uv.Rectangle, pane SupportPane, maximizeEnabled bool) []PaneSizeControlArea {
	start := max(area.Max.X-1-paneSizeControlsWidth(maximizeEnabled), 0)
	var areas []PaneSizeControlArea
	for _, size := range []core.PaneSize{core.PaneSizeMinimized, core.PaneSizeStandard, core.PaneSizeMaximized} {
		if size == core.PaneSizeMaximized && !maximizeEnabled {
			continue
		}
		x := start + len(areas)*4
		areas = append(areas, PaneSizeControlArea{Pane: pane, Size: size, Area: uv.Rect(x, area.Min.Y, paneSizeControlWidth, 1)})
	}
	return areas
}

// DrawnSessionRow is one table row of the Sessions pane, already laid out.
type DrawnSessionRow struct {
	// sessionID is the session this row draws.
	sessionID string
	// heading is the project key of the heading this row carries, if it
	// opens a group.
	heading *string
	lines   []chat.Line
	// spacing is the blank rows drawn under this one, to separate groups.
	spacing int
}

// SessionRowsRenderOptions says which form of the Sessions rows to draw.
type SessionRowsRenderOptions struct {
	summaryOnly         bool
	showProjectHeadings bool
	showSelection       bool
}

// sessionRowsRenderOptionsDashboard is SessionRowsRenderOptions::DASHBOARD,
// the full pane.
var sessionRowsRenderOptionsDashboard = SessionRowsRenderOptions{
	summaryOnly:         false,
	showProjectHeadings: true,
	showSelection:       true,
}

// sessionRowsRenderOptionsMinimized is SessionRowsRenderOptions::MINIMIZED,
// one terse row per session.
var sessionRowsRenderOptionsMinimized = SessionRowsRenderOptions{
	summaryOnly:         true,
	showProjectHeadings: true,
	showSelection:       true,
}

func (r *DrawnSessionRow) contentHeight() int {
	return len(r.lines)
}

// drawnSessionRows lays the pane out without drawing it, so the layout can
// ask how tall it wants to be before it has any rows to give it. Only tests
// use this.
func drawnSessionRows(dashboard *DashboardState, width int) []DrawnSessionRow {
	return drawnSessionRowsWithOptions(dashboard, width, sessionRowsRenderOptionsDashboard)
}

// drawnSessionRowsWithOptions is drawnSessionRows in the given form. Only
// tests use this.
func drawnSessionRowsWithOptions(dashboard *DashboardState, width int, options SessionRowsRenderOptions) []DrawnSessionRow {
	layout := newSessionsLayout(dashboard, width)
	return drawnSessionRowsInRange(dashboard, &layout, options, 0, math.MaxInt)
}

// drawnSessionRowsInRange builds the rows at positions [rangeStart,
// rangeEnd) of the layout (Rust's `range: Range<usize>`).
func drawnSessionRowsInRange(dashboard *DashboardState, layout *SessionsLayout, options SessionRowsRenderOptions, rangeStart, rangeEnd int) []DrawnSessionRow {
	width := layout.width
	nowEpochSeconds := uint64(max(time.Now().Unix(), 0))
	animationMs := chat.ElapsedMs()
	sessions := dashboard.orderedSessions()
	order := dashboard.sessionOrder()
	targets := order.targets()
	config := dashboard.config.Get()
	inRange := func(position int) bool { return position >= rangeStart && position < rangeEnd }
	var rows []DrawnSessionRow
	type heading struct {
		key  string
		line chat.Line
	}
	var pendingHeading *heading
	position := 0
	for _, row := range order.rows() {
		switch row := row.(type) {
		case SessionsRowPriority:
			// Drawn pinned above the table, not as one of its rows.
		case SessionsRowProjectHeading:
			if !options.showProjectHeadings || !inRange(position) {
				continue
			}
			hotkey := ""
			if row.Number != nil {
				hotkey = fmt.Sprintf("[%d] ", *row.Number)
			}
			// A heading is drawn inside the row beneath it, so the table's
			// selection index keeps counting sessions and nothing else.
			spans := []chat.Span{
				chat.StyledSpan(hotkey, chat.KeyHint()),
				chat.StyledSpan(row.Label, chat.Actionable().Bold()),
			}
			// A folded project hides its rows, so the heading says what is
			// waiting inside it. An unfolded one shows every symbol.
			if _, collapsed := (*dashboard.collapsedProjectKeys.Get())[row.Key]; collapsed {
				if badge := attentionBadge(dashboard.projectAttentionSummary(row.Key)); badge != nil {
					spans = append(spans, *badge)
				}
			}
			used := 0
			for _, span := range spans {
				used += span.Width()
			}
			if remaining := max(width-used, 0); remaining > 2 {
				spans = append(spans, chat.StyledSpan(" "+strings.Repeat(chat.ThemeGlyphs().Rule, remaining-1), chat.Border(false)))
			}
			pendingHeading = &heading{key: row.Key, line: chat.LineFrom(spans...)}
		case SessionsRowSession:
			index := row.Index
			presentation := layout.presentation(position, options.summaryOnly)
			visible := inRange(position)
			position++
			if !visible {
				pendingHeading = nil
				continue
			}
			if index < 0 || index >= len(sessions) {
				continue
			}
			session := sessions[index]
			displayName := dashboard.ListedSessionName(session)
			detail := (*dashboard.sessionDetails.Get())[session.ID]
			reviews := dashboard.sessionReviews(session.ID)
			attention := dashboard.AttentionLevel(session.ID)
			// An unreachable session on a full disk says why.
			diskFull := false
			if attention == AttentionLevelUnreachable {
				_, diskFull = dashboard.sessionStorageProblem(session.ID)
			}
			verdict, hasVerdict := dashboard.verdictOK(session.ID)
			facts := SessionRowFacts{
				detail:          detail,
				state:           session.State,
				nowEpochSeconds: nowEpochSeconds,
				attention:       attention,
				ownIdle:         verdict.OwnIdle,
				subtreeIdle:     verdict.SubtreeIdle,
				working:         verdict.Working,
				hasVerdict:      hasVerdict,
			}
			busy := dashboard.sessionIsWorking(session.ID)
			workingDescendants := dashboard.WorkingSubagentCountFor(session.ID)
			var spinner *string
			if busy {
				frame := chat.CompactFrame(config.Spinner, animationMs)
				spinner = &frame
			}
			operation := dashboard.sessionOperations.Get().GetShared(session.ID)
			target := ""
			if index < len(targets) {
				target = targets[index]
			}
			var git *string
			if text, ok := dashboard.gitRowText(session.ID); ok {
				git = &text
			}
			permission := sessionPermissionBadge(session, operation, config)
			// The selection drives which conversation is on screen, so the
			// caret marks it in both forms.
			selectedID, hasSelection := dashboard.SelectedSessionID()
			selected := options.showSelection && hasSelection && selectedID == session.ID && !dashboard.ViewingPriority()
			glyphs := chat.ThemeGlyphs()
			var symbol string
			if form, ok := presentation.form.(SessionRowFormTransition); ok && !form.Failed {
				switch form.Kind {
				case core.SessionTransitionKindStarting:
					symbol = glyphs.Starting
				case core.SessionTransitionKindResuming:
					symbol = glyphs.Resuming
				case core.SessionTransitionKindMoving:
					symbol = glyphs.Moving
				case core.SessionTransitionKindSuspending, core.SessionTransitionKindStopping:
					symbol = glyphs.Stopping
				case core.SessionTransitionKindDestroying:
					symbol = glyphs.Destroying
				}
			} else {
				symbol = facts.statusSymbol()
			}
			caret := "  "
			if selected {
				caret = glyphs.Selected
			}
			prefix := caret + symbol + " "
			var headingKey *string
			var lines []chat.Line
			if pendingHeading != nil && presentation.heading {
				key := pendingHeading.key
				headingKey = &key
				lines = append(lines, pendingHeading.line)
			}
			pendingHeading = nil
			// The minimized pane keeps one terse row per session, so it
			// omits CPU.
			var cpu *CpuShare
			if !options.summaryOnly {
				if share, ok := dashboard.cpuShare(session.ID); ok {
					cpu = &share
				}
			}
			titleWidth := sessionTitleWidth(width)
			var waitingChild *core.SubagentKind
			if kind, ok := dashboard.waitingChildKind(session.ID); ok {
				waitingChild = &kind
			}
			// A sub-agent's row is led by its role, so a list of children
			// says which is the oracle or the orchestrator.
			role := ""
			if relation, isChild := dashboard.state.Get().Subagents.Get(session.ID); isChild {
				role = relation.Role()
			}
			switch form := presentation.form.(type) {
			case SessionRowFormRepair:
				errorStyle := chat.Style{}.Foreground(chat.ThemePalette().SessionError)
				lines = append(lines,
					chat.StyledLine(prefix+fitRoleAndName(role, displayName, titleWidth-cellWidth(prefix)), errorStyle),
					chat.StyledLine("  "+l10n.T("Needs config repair"), errorStyle))
				if form.Hint {
					hint := l10n.T("Enter for repair details")
					if key, ok := dashboard.FirstKeyLabel(CommandIdOpenConfig); ok {
						hint = l10n.F("Enter for repair details · %s settings", key)
					}
					lines = append(lines, chat.RawLine("  "+hint))
				}
			case SessionRowFormTransition:
				if !form.Failed {
					lines = append(lines, sessionTransitionLine(prefix, session, displayName, role, form.Kind,
						operation, nowEpochSeconds, target, width, nil))
				} else {
					lines = append(lines, sessionTransitionLine(prefix, session, displayName, role, form.Kind,
						nil, nowEpochSeconds, target, width, session.LastError))
				}
			case SessionRowFormExpanded:
				expandedSessionLines(&lines, session, displayName, role, detail, reviews, diskFull,
					attention, waitingChild, workingDescendants, operation, nowEpochSeconds, target, cpu, permission, width,
					titleWidth, prefix, spinner, config.Advanced.DetailedActivityClocks, git, verdict, hasVerdict, dashboard.SessionWaking(session.ID))
			case SessionRowFormCompact:
				compactSessionLines(&lines, prefix, session, displayName, role, detail, reviews,
					diskFull, attention, waitingChild, workingDescendants, operation, nowEpochSeconds, target, cpu, permission,
					spinner, width, titleWidth, verdict, hasVerdict, dashboard.SessionWaking(session.ID))
			}
			if presentation.outsideFilter {
				lines = append(lines, chat.StyledLine("  "+l10n.T("Outside filter"), chat.Muted()))
			}
			if selected {
				skip := 0
				if headingKey != nil {
					skip = 1
				}
				for i := skip; i < len(lines); i++ {
					lines[i].Style = chat.Selection(false).Patch(lines[i].Style)
				}
			}
			rows = append(rows, DrawnSessionRow{
				sessionID: session.ID,
				heading:   headingKey,
				lines:     lines,
				spacing:   presentation.spacing,
			})
		}
	}
	return rows
}

// fitGitRowText is the most of the git row text — `⎇ main ↑1 ↓2 ±4` — that
// fits free cells, or false when not even a marker and a readable name fit.
//
// Every session created with a managed worktree gets an `mj/<32 hex>`
// branch, which is wider than the sidebar on its own. Giving up the whole
// marker there also gave up the counts, which are the part that says the
// checkout moved, so the name gives up its middle first:
// `⎇ mj/d45dc…0580 ±2`. The middle of a generated name is what nobody reads;
// its start and its last few characters are what tells two branches apart.
func fitGitRowText(git string, free int) (string, bool) {
	// nameFloor: below this many cells an elided name says nothing worth
	// the room.
	const nameFloor = 9
	// tail is the characters of the name's tail that survive the elision.
	const tail = 4

	if chat.RawLine(git).Width() <= free {
		return git, true
	}
	// The marker and the branch name are the first two words; a branch name
	// never contains a space. Whatever follows is the counts, kept with the
	// space that separates them.
	marker, rest, found := strings.Cut(git, " ")
	if !found {
		return "", false
	}
	name, counts, hasCounts := rest, "", false
	if at := strings.Index(rest, " "); at >= 0 {
		name, counts, hasCounts = rest[:at], rest[at:], true
	}
	markerRoom := chat.RawLine(marker).Width() + 1
	elided := func(room int) (string, bool) {
		if room < nameFloor {
			return "", false
		}
		if chat.RawLine(name).Width() <= room {
			return name, true
		}
		// The last characters are what tell two generated names apart, so
		// they are kept and the truncated head carries the ellipsis.
		characters := []rune(name)
		tailText := string(characters[max(len(characters)-tail, 0):])
		head := truncateToCells(name, max(room-chat.RawLine(tailText).Width(), 0), TruncatePlain)
		return head + tailText, true
	}
	// The counts are worth more than the middle of the name, so they are
	// what the elision makes room for.
	if hasCounts {
		if fitted, ok := elided(max(free-(markerRoom+chat.RawLine(counts).Width()), 0)); ok {
			return marker + " " + fitted + counts, true
		}
	}
	if fitted, ok := elided(max(free-markerRoom, 0)); ok {
		return marker + " " + fitted, true
	}
	return "", false
}

// OutputPreviewCache is the output rows an expanded session row shows for
// its message, kept with the session's detail until that message, or what
// its rendering depends on, changes.
//
// Rendering a reply's markdown is the costly part of a Sessions frame, and a
// session's message changes far less often than the pane is drawn. Each
// frame compares the message with the one these rows were made from and
// reuses them when nothing changed. The zero value is empty.
type OutputPreviewCache struct {
	cached *OutputPreview
	// renders is how many times the rows were rendered, for tests to count.
	renders int
}

// OutputPreview is the rows rendered for one message and what they depend
// on.
type OutputPreview struct {
	label   string
	message string
	width   int
	theme   core.UiTheme
	ascii   bool
	rows    []chat.Line
}

// rows is at most two rows of message, after label, at width cells.
func (c *OutputPreviewCache) rows(label string, message string, width int) []chat.Line {
	theme := chat.Current()
	ascii := chat.ASCII()
	if preview := c.cached; preview != nil &&
		preview.label == label &&
		preview.width == width &&
		preview.theme == theme &&
		preview.ascii == ascii &&
		preview.message == message {
		return slices.Clone(preview.rows)
	}
	c.renders++
	// An agent's message is summarized as one paragraph; the user's prompt
	// keeps its lines after the label.
	// Sanitize before joining lines: a line break ends an escape sequence
	// the agent left open, so the answer after it stays visible.
	drawn := core.SanitizeTerminalText(message)
	text := label + drawn
	if label == "" {
		text = strings.ReplaceAll(drawn, "\n", " ")
	}
	rows := chat.RenderAgentMessageHead(text, width, 2)
	c.cached = &OutputPreview{
		label:   label,
		message: message,
		width:   width,
		theme:   theme,
		ascii:   ascii,
		rows:    rows,
	}
	return slices.Clone(rows)
}

// expandedSessionLines appends the four rows an expanded session draws:
// name, status and identity, and two wrapped rows of the current output. The
// output block is always two rows, even with nothing to say, so every
// expanded session is the same height and the layout can be computed from a
// count.
func expandedSessionLines(
	lines *[]chat.Line,
	session *core.SessionRecord,
	displayName chat.SessionName,
	role string,
	detail *SessionDetail,
	reviews []wiretypes.RuntimeReviewView,
	diskFull bool,
	attention AttentionLevel,
	waitingChild *core.SubagentKind,
	workingDescendants int,
	operation *SessionOperationDisplay,
	nowEpochSeconds uint64,
	target string,
	cpu *CpuShare,
	permission *chat.Span,
	width int,
	titleWidth int,
	prefix string,
	spinner *string,
	detailedActivityClocks bool,
	git *string,
	verdict wiretypes.SessionVerdict,
	hasVerdict, waking bool,
) {
	style := chat.Style{}.Foreground(sessionBandColor(attention, session.State, verdict.SubtreeIdle)).Bold()
	name := displayName
	name.Title = recoveryWarningName(session, name.Title, nowEpochSeconds)
	// The pin and ellipsis actions occupy the right of the first line only.
	// Keep the activity and output lines at the full content width so a
	// running clock and queued count remain readable in a compact pane.
	*lines = append(*lines,
		chat.LineFrom(sessionTitleSpans(prefix, role, name, style, git, cpu, titleWidth)...),
		sessionActivityLine("  ", session, detail, reviews, diskFull, attention, waitingChild,
			workingDescendants, operation, nowEpochSeconds, target, permission, spinner, width, detailedActivityClocks, verdict, hasVerdict, waking))

	label, message, hasMessage, muted := "", "", false, false
	if detail != nil {
		if excerpt, ok := currentAgentExcerpt(detail); ok {
			message, hasMessage = excerpt, true
		} else if detail.lastUserMessage != nil {
			label, message, hasMessage, muted = l10n.T("You: "), *detail.lastUserMessage, true, true
		}
	}
	outputPrefix := "  " + chat.ThemeGlyphs().RoleGutter
	outputWidth := max(width-chat.RawLine(outputPrefix).Width(), 0)
	var output []chat.Line
	if detail != nil && hasMessage {
		output = detail.outputPreview.rows(label, message, outputWidth)
	}
	if len(output) == 0 {
		output = append(output, chat.RawLine(l10n.T("No messages yet")))
	}
	for len(output) < 2 {
		output = append(output, chat.Line{})
	}
	for _, line := range output[:2] {
		spans := append([]chat.Span{chat.StyledSpan(outputPrefix, chat.Border(false))}, line.Spans...)
		row := chat.LineFrom(spans...)
		if muted {
			row.Style = chat.Muted()
		} else {
			row.Style = chat.Style{}.Foreground(chat.ThemePalette().Text)
		}
		*lines = append(*lines, row)
	}
}

// minNameCellsWithCPU is the fewest name cells worth showing next to a CPU
// figure. A name that is shorter than this needs only its own width.
const minNameCellsWithCPU = 8

// cpuRowLabel is the CPU text a row shows, or false below the display
// threshold (1.0%).
func cpuRowLabel(cpu *CpuShare) (string, bool) {
	if cpu == nil || !(cpu.included || cpu.permille >= 10) {
		return "", false
	}
	return cpu.label(), true
}

func fitRoleAndName(role string, name chat.SessionName, room int) string {
	badge := roleBadge(role, name.Title, max(room-cellWidth(name.Suffix), 0))
	return badge + name.Fit(max(room-cellWidth(badge), 0), TruncatePlain)
}

// Drop the badge when the name would lose its first minRoleNameCells.
func roleBadge(role, name string, room int) string {
	if role == "" {
		return ""
	}
	badge := "[" + role + "] "
	shown := truncateToCells(name, max(room-cellWidth(badge), 0), TruncatePlain)
	if shown != name {
		shown = strings.TrimSuffix(shown, chat.ThemeGlyphs().Ellipsis)
	}
	if cellWidth(shown) < min(cellWidth(name), minRoleNameCells) {
		return ""
	}
	return badge
}

// minRoleNameCells is the fewest name cells worth showing beside a role badge.
const minRoleNameCells = 12

// sessionTitleSpans is the first row of a session: the name, the branch
// when there is room, and the CPU figure right-justified to titleWidth, the
// edge the row's controls leave clear. A narrow row truncates the name before
// it gives up the CPU; the CPU goes only when the name would get fewer than
// [minNameCellsWithCPU] cells (or its own width, if shorter).
func sessionTitleSpans(prefix string, role string, name chat.SessionName, style chat.Style, branch *string, cpu *CpuShare, titleWidth int) []chat.Span {
	prefixWidth := chat.RawLine(prefix).Width()
	nameRoom := max(titleWidth-prefixWidth, 0)
	cpuText, hasCPU := cpuRowLabel(cpu)
	if hasCPU {
		cpuWidth := chat.RawLine(cpuText).Width() + 1
		nameWidth := chat.RawLine(name.Title).Width()
		hasCPU = max(nameRoom-cpuWidth, 0) >= min(nameWidth, minNameCellsWithCPU)+cellWidth(name.Suffix)
	}
	cpuWidth := 0
	if hasCPU {
		cpuWidth = chat.RawLine(cpuText).Width() + 1
	}
	room := max(nameRoom-cpuWidth, 0)
	title := fitRoleAndName(role, name, room)
	titleCells := chat.RawLine(title).Width()
	spans := []chat.Span{chat.StyledSpan(prefix+title, style)}
	used := prefixWidth + titleCells
	// The branch follows the name when the line has room before the CPU.
	if branch != nil {
		if text, ok := fitGitRowText(*branch, max(max(titleWidth-(used+cpuWidth), 0)-2, 0)); ok {
			text = "  " + text
			used += chat.RawLine(text).Width()
			spans = append(spans, chat.StyledSpan(text, chat.Muted()))
		}
	}
	if hasCPU {
		pad := max(titleWidth-(used+chat.RawLine(cpuText).Width()), 0)
		spans = append(spans, chat.RawSpan(strings.Repeat(" ", pad)), chat.StyledSpan(cpuText, chat.Muted()))
	}
	return spans
}

// sessionActivityLine is the second row of a session. Actionable state and
// queued work come first so a narrow pane cannot hide them behind the target
// or profile identity.
func sessionActivityLine(
	prefix string,
	session *core.SessionRecord,
	detail *SessionDetail,
	reviews []wiretypes.RuntimeReviewView,
	diskFull bool,
	attention AttentionLevel,
	waitingChild *core.SubagentKind,
	workingDescendants int,
	operation *SessionOperationDisplay,
	nowEpochSeconds uint64,
	target string,
	permission *chat.Span,
	spinner *string,
	width int,
	detailedActivityClocks bool,
	verdict wiretypes.SessionVerdict,
	hasVerdict, waking bool,
) chat.Line {
	facts := SessionRowFacts{
		detail:          detail,
		state:           session.State,
		nowEpochSeconds: nowEpochSeconds,
		attention:       attention,
		ownIdle:         verdict.OwnIdle,
		subtreeIdle:     verdict.SubtreeIdle,
		working:         verdict.Working,
		hasVerdict:      hasVerdict,
	}
	lastKnownActivity := func(kind core.ActivityStateKind) bool {
		if detail == nil {
			return false
		}
		state := detail.activity.State()
		return state.LastKnownState().Kind == kind
	}
	var status string
	// unreachableStatus is whether status says the worker cannot be reached,
	// which a narrow row says in a shorter word.
	unreachableStatus := false
	switch {
	case operation != nil:
		label, startedAt := operationStatus(operation)
		status = label + " " + client.FormatClock(saturatingSubUint64(nowEpochSeconds, startedAt))
	case facts.state == core.SessionStateError:
		status = l10n.T("Error")
	case waking:
		status = l10n.T("Waking…")
	case facts.state == core.SessionStateParked:
		status = l10n.T("Parked")
	case session.State == core.SessionStateProvisioning:
		startedAt, ok := sessionUpdatedAtEpochSeconds(session)
		if !ok {
			startedAt = nowEpochSeconds
		}
		status = l10n.F("Launch %s", client.FormatClock(saturatingSubUint64(nowEpochSeconds, startedAt)))
	case diskFull:
		status = l10n.T("Disk full")
	case attention == AttentionLevelUnknown:
		status = l10n.T("Connecting")
	case attention == AttentionLevelUnreachable:
		status = l10n.T("Unreachable")
		unreachableStatus = true
	case lastKnownActivity(core.ActivityStateCheckingQuota):
		status = l10n.T("Checking quota")
	case facts.state.IsActive() && facts.needsInput() && waitingChild == nil:
		status = l10n.T("Question")
	default:
		if label, ok := reviewStatusLabel(reviews); ok {
			status = label
			break
		}
		switch {
		case attention == AttentionLevelWaiting:
			// Waiting with no question or review of its own: one of its
			// Mjolnir children holds an open form (see
			// DashboardState.AttentionLevel). Reviewers live in their own
			// workspace, so the row says which.
			if waitingChild != nil && *waitingChild == core.SubagentKindReviewer {
				status = l10n.T("Reviewer question")
			} else {
				status = l10n.T("Sub-agent question")
			}
		case lastKnownActivity(core.ActivityStateExpecting):
			status = l10n.T("expecting the agent to continue")
		case facts.state.IsActive():
			switch {
			case workingDescendants > 0 && verdict.OwnIdle:
				status = l10n.Count(workingDescendants, "%d subagent", "%d subagents", workingDescendants)
			case hasVerdict && verdict.OwnIdle && !verdict.Working && verdict.DescendantsDisconnected:
				// Something is wrong under an idle session, and nothing is
				// running to say otherwise: say so in place of the idle clock.
				status = l10n.T("Sub-agent disconnected")
			case verdict.WaitingFor != "":
				status = l10n.F("Waiting for: %s", verdict.WaitingFor)
			default:
				status = facts.clock(detailedActivityClocks)
			}
		default:
			status = facts.state.DisplayLabel()
		}
	}
	var queue *string
	if detail != nil && len(detail.queuedPrompts) > 0 {
		count := len(detail.queuedPrompts)
		text := l10n.F("[Q %d]", count)
		if width <= 24 {
			text = l10n.F("Q%d", count)
		}
		queue = &text
	}
	// At the minimum sidebar width, retain both the attention marker and the
	// queue count while using a compact status word.
	if width <= 24 && unreachableStatus {
		status = l10n.T("Offline")
	}
	available := width
	// A minimized cell's second line is reserved for activity and its
	// queue. Keep it two cells in from the pane edge so the summary reads as
	// a continuation of the title line while retaining enough room for
	// status.
	compact := width <= 24
	if compact {
		prefix = "  "
	}
	queueWidth := 0
	if queue != nil {
		queueWidth = chat.RawLine(*queue).Width() + 1
	}
	prefixWidth := chat.RawLine(prefix).Width()
	if spinner != nil && prefixWidth+chat.RawLine(*spinner).Width()+1+chat.RawLine(status).Width()+queueWidth > available {
		spinner = nil
	}
	spinnerWidth := 0
	if spinner != nil {
		spinnerWidth = chat.RawLine(*spinner).Width() + 1
	}
	status = truncateToCells(status, max(available-(prefixWidth+spinnerWidth+queueWidth), 0), TruncatePlain)
	statusWidth := chat.RawLine(status).Width() + queueWidth + 2
	identityWidth := 0
	if !compact {
		identityWidth = max(available-(prefixWidth+spinnerWidth+statusWidth), 0)
	}
	badgeText := ""
	if permission != nil {
		badgeText = " " + permission.Content
	}
	badgeWidth := chat.RawLine(badgeText).Width()
	showPermission := badgeWidth > 0 && identityWidth >= badgeWidth+1
	if showPermission {
		identityWidth = max(identityWidth-badgeWidth, 0)
	}
	profile := session.LastProfile
	if operation != nil && operation.resumeDestination != nil {
		profile = operation.resumeDestination.ProfileID
	}
	targetWidth, profileWidth := chat.RawLine(target).Width(), chat.RawLine(profile).Width()
	if targetWidth+2+profileWidth > identityWidth {
		half := max(identityWidth-2, 0) / 2
		targetWidth, profileWidth = half, max(max(identityWidth-2, 0)-half, 0)
	}
	target = truncateToCells(target, targetWidth, TruncatePlain)
	profile = truncateToCells(profile, profileWidth, TruncatePlain)
	var identity string
	switch {
	case target == "" && profile == "":
	case target == "":
		identity = profile
	case profile == "":
		identity = target
	default:
		identity = target + "  " + profile
	}
	spans := []chat.Span{chat.RawSpan(prefix)}
	if spinner != nil {
		spans = append(spans, chat.StyledSpan(*spinner+" ", facts.style()))
	}
	statusStyle := facts.style()
	if facts.needsInput() {
		statusStyle = statusStyle.Bold()
	}
	spans = append(spans, chat.StyledSpan(status, statusStyle))
	if queue != nil {
		spans = append(spans, chat.StyledSpan(" "+*queue, facts.style().Bold()))
	}
	if identity != "" || showPermission {
		spans = append(spans, chat.StyledSpan("  "+identity, chat.Muted()))
	}
	if showPermission {
		spans = append(spans, chat.RawSpan(" "), *permission)
	}
	return chat.LineFrom(spans...)
}

// saturatingSubUint64 is u64::saturating_sub.
func saturatingSubUint64(a, b uint64) uint64 {
	if b > a {
		return 0
	}
	return a - b
}

// compactSessionLines appends a folded or minimized session's fixed
// two-line summary: identity on the first line, then status, clock, and
// queued work on the second.
func compactSessionLines(
	lines *[]chat.Line,
	prefix string,
	session *core.SessionRecord,
	displayName chat.SessionName,
	role string,
	detail *SessionDetail,
	reviews []wiretypes.RuntimeReviewView,
	diskFull bool,
	attention AttentionLevel,
	waitingChild *core.SubagentKind,
	workingDescendants int,
	operation *SessionOperationDisplay,
	nowEpochSeconds uint64,
	target string,
	cpu *CpuShare,
	permission *chat.Span,
	spinner *string,
	width int,
	titleWidth int,
	verdict wiretypes.SessionVerdict,
	hasVerdict, waking bool,
) {
	facts := SessionRowFacts{
		detail:          detail,
		state:           session.State,
		nowEpochSeconds: nowEpochSeconds,
		attention:       attention,
		ownIdle:         verdict.OwnIdle,
		subtreeIdle:     verdict.SubtreeIdle,
		working:         verdict.Working,
		hasVerdict:      hasVerdict,
	}
	style := facts.style().Bold()
	name := displayName
	name.Title = recoveryWarningName(session, name.Title, nowEpochSeconds)
	// The pin and ellipsis actions occupy the right of the first line only;
	// retain the full width for the status line below it.
	*lines = append(*lines,
		chat.LineFrom(sessionTitleSpans(prefix, role, name, style, nil, cpu, titleWidth)...),
		sessionActivityLine("  ", session, detail, reviews, diskFull, attention, waitingChild,
			workingDescendants, operation, nowEpochSeconds, target, permission, spinner, width, false, verdict, hasVerdict, waking))
}

// SessionRowFacts is the shared state used to derive a session's status,
// activity clock, and colour.
type SessionRowFacts struct {
	ownIdle         bool
	subtreeIdle     bool
	working         bool
	hasVerdict      bool
	detail          *SessionDetail
	state           core.SessionState
	nowEpochSeconds uint64
	// attention is how much this session needs a person, from the one shared
	// ladder. The symbol and the band colour both read it, so a row cannot
	// say one thing with its glyph and another with its colour.
	attention AttentionLevel
}

// statusSymbol is the one status symbol used in expanded, compact, and
// minimized rows so lifecycle and attention state remains visible at every
// width.
func (f SessionRowFacts) statusSymbol() string {
	glyphs := chat.ThemeGlyphs()
	// The same scale the attention queue and the badges read, so a row can
	// never show a symbol the queue disagrees with.
	switch f.attention {
	case AttentionLevelFailed:
		return glyphs.Failed
	case AttentionLevelUnreachable:
		return glyphs.Unreachable
	case AttentionLevelWaiting:
		return glyphs.Waiting
	case AttentionLevelImportant:
		return glyphs.Important
	case AttentionLevelUnread:
		return glyphs.Unread
	case AttentionLevelWorking:
		return glyphs.Working
	case AttentionLevelUnknown:
		return glyphs.Unknown
	case AttentionLevelIdle, AttentionLevelInactive:
	}
	// What is left is a session that wants nothing: name the lifecycle
	// state it is in, or say how idle it is.
	switch f.state {
	case core.SessionStateStopped:
		return glyphs.Stopped
	case core.SessionStateProvisioning:
		return glyphs.Starting
	case core.SessionStateCheckpointing:
		return glyphs.Checkpointing
	case core.SessionStateClosing, core.SessionStateStartupCleanup:
		return glyphs.Stopping
	case core.SessionStateDestroying:
		return glyphs.Destroying
	case core.SessionStateParked:
		return glyphs.Idle
	default:
		if detail := f.detail; detail != nil &&
			(detail.materializedAppliedEventOrdinal != nil ||
				detail.activity.Execution != nil ||
				detail.activity.IdleSinceMs != nil) {
			return glyphs.Idle
		}
		return glyphs.Unknown
	}
}

func (f SessionRowFacts) style() chat.Style {
	return chat.Style{}.Foreground(sessionBandColor(f.attention, f.state, f.subtreeIdle))
}

func (f SessionRowFacts) clock(detailed bool) string {
	activity := emptyActivity
	var currentTurnStartedAt, currentStepStartedAtMs *uint64
	if f.detail != nil {
		activity = f.detail.activity
		currentTurnStartedAt = f.detail.currentTurnStartedAt
		currentStepStartedAtMs = f.detail.currentStepStartedAtMs
	}
	if f.hasVerdict && currentTurnStartedAt == nil {
		adjusted, ok := activity.WithDaemonIdle(f.ownIdle)
		if ok {
			activity = adjusted
		} else if f.working {
			return l10n.T("Working")
		} else if f.detail != nil && f.detail.activity.ReportedState != nil {
			return f.state.DisplayLabel()
		}
	}
	label := activity.DisplayClock(f.nowEpochSeconds, currentTurnStartedAt, currentStepStartedAtMs, detailed)
	if count := len(activity.ScheduledWakes); count > 0 {
		label += " · " + l10n.F("Scheduled (%d)", count)
	}
	return label
}

func (f SessionRowFacts) needsInput() bool {
	return f.attention == AttentionLevelWaiting
}

// sessionDisplayClock returns the moving value currently used in a
// session's activity line. Keeping this decision beside the renderer
// prevents invalidation from inventing a second precedence order for
// operation, lifecycle, and activity clocks.
func sessionDisplayClock(
	dashboard *DashboardState,
	session *core.SessionRecord,
	detail *SessionDetail,
	reviews []wiretypes.RuntimeReviewView,
	operation *SessionOperationDisplay,
	nowEpochSeconds uint64,
) (string, bool) {
	var startedAt uint64
	hasStart := false
	switch {
	case operation != nil:
		_, startedAt = operationStatus(operation)
		hasStart = true
	case dashboard.TransitionKind(session.ID) != nil ||
		dashboard.TransitionFailureKind(session.ID) != nil ||
		session.State == core.SessionStateProvisioning:
		startedAt, hasStart = sessionUpdatedAtEpochSeconds(session)
	}
	if hasStart {
		return client.FormatClock(saturatingSubUint64(nowEpochSeconds, startedAt)), true
	}

	attention := dashboard.AttentionLevel(session.ID)
	if _, reviewing := wiretypes.CombinedActivityLabel(sessionsReviewViews(reviews)); session.LastError != nil ||
		attention == AttentionLevelUnknown || attention.NeedsPerson() ||
		reviewing ||
		!session.State.IsActive() {
		return "", false
	}
	if detail == nil {
		return "", false
	}
	verdict, hasVerdict := dashboard.verdictOK(session.ID)
	if verdict.OwnIdle ||
		(detail.activity.Execution != nil &&
			(*detail.activity.Execution == core.RelayExecutionStateClosing ||
				*detail.activity.Execution == core.RelayExecutionStateClosed)) {
		return "", false
	}
	detailed := dashboard.PaneSize(SupportPaneSessions) != core.PaneSizeMinimized &&
		dashboard.ProjectIsExpanded(session) &&
		dashboard.config.Get().Advanced.DetailedActivityClocks
	return SessionRowFacts{
		detail:          detail,
		state:           session.State,
		nowEpochSeconds: nowEpochSeconds,
		attention:       attention,
		ownIdle:         verdict.OwnIdle,
		subtreeIdle:     verdict.SubtreeIdle,
		working:         verdict.Working,
		hasVerdict:      hasVerdict,
	}.clock(detailed), true
}

// currentAgentExcerpt selects only content authored by the agent for the
// expanded output rows. The user prompt is a fallback for the compact
// summary, never an agent excerpt with a misleading prefix.
func currentAgentExcerpt(detail *SessionDetail) (string, bool) {
	// A question waiting for an answer is what the session is doing now;
	// the tool call that raised it only carries the harness's internal tool
	// name.
	if len(detail.pendingElicitations) > 0 {
		return detail.pendingElicitations[0].Message, true
	}
	if detail.lastAgentMessageFollowsLastUser && detail.lastAgentMessage != nil {
		return *detail.lastAgentMessage, true
	}
	if detail.latestAgentActivityAfterLastUser != nil {
		return *detail.latestAgentActivityAfterLastUser, true
	}
	return "", false
}

// sessionDisplayTargets is the target label shown for each of sessions,
// given each one's project key in projects.
//
// A target repeated inside one project is ambiguous on its own, so repeats
// are numbered `[1]`, `[2]`, … in the order they appear. The Sessions order
// keeps these labels for ordered_sessions(), and every Sessions
// representation reads them from there so labels remain consistent.
func sessionDisplayTargets(dashboard *DashboardState, sessions []*core.SessionRecord, projects []string) []string {
	type projectTarget struct{ project, target string }
	count := min(len(sessions), len(projects))
	keys := make([]projectTarget, count)
	for i := range count {
		keys[i] = projectTarget{
			project: projects[i],
			target: sessionTargetLabel(dashboard.state.Get(), sessions[i],
				dashboard.sessionOperations.Get().GetShared(sessions[i].ID), dashboard.config.Get()),
		}
	}
	counts := map[projectTarget]int{}
	for _, key := range keys {
		counts[key]++
	}
	occurrences := map[projectTarget]int{}
	labels := make([]string, count)
	for i, key := range keys {
		occurrences[key]++
		if counts[key] > 1 {
			labels[i] = fmt.Sprintf("%s [%d]", key.target, occurrences[key])
		} else {
			labels[i] = key.target
		}
	}
	return labels
}

// SessionRowForm is one decision about which lines a session row contains.
//
//sumtype:decl
type SessionRowForm interface {
	isSessionRowForm()
}

// SessionRowFormRepair is a session whose configuration needs repair; Hint
// adds the line saying how.
type SessionRowFormRepair struct{ Hint bool }

// SessionRowFormTransition is the single row of a session a lifecycle owns,
// or whose lifecycle failed.
type SessionRowFormTransition struct {
	Kind   core.SessionTransitionKind
	Failed bool
}

// SessionRowFormExpanded is the four-row form.
type SessionRowFormExpanded struct{}

// SessionRowFormCompact is the two-row form.
type SessionRowFormCompact struct{}

func (SessionRowFormRepair) isSessionRowForm()     {}
func (SessionRowFormTransition) isSessionRowForm() {}
func (SessionRowFormExpanded) isSessionRowForm()   {}
func (SessionRowFormCompact) isSessionRowForm()    {}

// RowPresentation is a session row's form and what surrounds it.
type RowPresentation struct {
	form          SessionRowForm
	heading       bool
	outsideFilter bool
	spacing       int
}

// height is the row's lines, its heading and filter notice included and
// its spacing excluded.
func (p RowPresentation) height() int {
	body := 0
	switch form := p.form.(type) {
	case SessionRowFormRepair:
		body = 2
		if form.Hint {
			body++
		}
	case SessionRowFormTransition:
		body = 1
	case SessionRowFormExpanded:
		body = 4
	case SessionRowFormCompact:
		body = 2
	}
	if p.heading {
		body++
	}
	if p.outsideFilter {
		body++
	}
	return body
}

func rowPresentation(dashboard *DashboardState, session *core.SessionRecord, expanded bool, minimized bool, heading bool) RowPresentation {
	var form SessionRowForm
	if _, issue := dashboard.configurationRepairIssue(session); issue {
		form = SessionRowFormRepair{Hint: expanded && !minimized}
	} else if kind := dashboard.TransitionKind(session.ID); kind != nil {
		form = SessionRowFormTransition{Kind: *kind, Failed: false}
	} else if kind := dashboard.TransitionFailureKind(session.ID); kind != nil {
		form = SessionRowFormTransition{Kind: *kind, Failed: true}
	} else if expanded && !minimized {
		form = SessionRowFormExpanded{}
	} else {
		form = SessionRowFormCompact{}
	}
	spacing := 0
	if expanded && !minimized {
		spacing = 1
	}
	return RowPresentation{
		form:          form,
		heading:       heading,
		outsideFilter: dashboard.sessionOutsideFilter(session),
		spacing:       spacing,
	}
}

// RowShape is a row's presentation in both forms of the pane.
type RowShape struct {
	full      RowPresentation
	minimized RowPresentation
}

// SessionsLayout is the Sessions pane's row decisions for both forms in one
// frame. Only the form actually drawn builds text, and only for visible
// rows.
type SessionsLayout struct {
	width            int
	shapes           []RowShape
	minimizedHeights []int
	fullHeights      []int
}

// newSessionsLayout is SessionsLayout::new: decide each row's form, height,
// and spacing before the pane size is known.
func newSessionsLayout(dashboard *DashboardState, width int) SessionsLayout {
	sessions := dashboard.orderedSessions()
	var shapes []RowShape
	heading := false
	for _, row := range dashboard.sessionOrder().rows() {
		switch row := row.(type) {
		case SessionsRowPriority:
		case SessionsRowProjectHeading:
			if len(shapes) > 0 {
				last := &shapes[len(shapes)-1]
				last.full.spacing = 1
				last.minimized.spacing = 1
			}
			heading = true
		case SessionsRowSession:
			session := sessions[row.Index]
			shapes = append(shapes, RowShape{
				full:      rowPresentation(dashboard, session, row.Expanded, false, heading),
				minimized: rowPresentation(dashboard, session, row.Expanded, true, heading),
			})
			heading = false
		}
	}
	if len(shapes) > 0 {
		last := &shapes[len(shapes)-1]
		last.full.spacing = 0
		last.minimized.spacing = 0
	}
	minimizedHeights := make([]int, len(shapes))
	fullHeights := make([]int, len(shapes))
	for i, shape := range shapes {
		minimizedHeights[i] = shape.minimized.height() + shape.minimized.spacing
		fullHeights[i] = shape.full.height() + shape.full.spacing
	}
	return SessionsLayout{
		width:            width,
		shapes:           shapes,
		minimizedHeights: minimizedHeights,
		fullHeights:      fullHeights,
	}
}

// minimizedContentHeight is the content rows the minimized form wants,
// excluding its border.
func (l *SessionsLayout) minimizedContentHeight() int {
	total := 0
	for _, height := range l.minimizedHeights {
		total = min(total+min(height, math.MaxUint16), math.MaxUint16)
	}
	return total
}

// contentHeight is the content rows the full form wants, including actions,
// the pinned Priority row(s) with trailing spacing, and excluding its border.
func (l *SessionsLayout) contentHeight(priorityRows int) int {
	total := sessionActionsHeight + priorityRows
	if priorityRows > 0 {
		total += priorityRowSpacing
	}
	for _, height := range l.fullHeights {
		total = min(total+min(height, math.MaxUint16), math.MaxUint16)
	}
	return total
}

func (l *SessionsLayout) heights(minimized bool) []int {
	if minimized {
		return l.minimizedHeights
	}
	return l.fullHeights
}

func (l *SessionsLayout) presentation(position int, minimized bool) RowPresentation {
	shape := l.shapes[position]
	if minimized {
		return shape.minimized
	}
	return shape.full
}

// offsetShowingSelected is the first row to draw so that the selected row,
// at or below offset, is on screen. heights include each row's trailing
// spacing; content is the selected row's height without it.
//
// This is ratatui's Table rule, which the pane used while it handed the
// table every row: a selected row whose content fits below the rows above it
// stays put, and otherwise the pane scrolls only until the rows through it,
// spacing included, fit. One difference: when the selected row and its
// spacing are taller than the pane, ratatui scrolls past it and hides it,
// and here it stays at the top.
func offsetShowingSelected(offset int, selected int, content int, heights []int, viewport int) int {
	above := 0
	for _, height := range heights[offset:selected] {
		above += height
	}
	if above+content <= viewport {
		return offset
	}
	occupied := above + heights[selected]
	for offset < selected && occupied > viewport {
		occupied -= heights[offset]
		offset++
	}
	return offset
}

// fullTitlePrefix is the pane name the title carries when there is room for
// it beside a label.
func fullTitlePrefix() string {
	return " " + l10n.T("Sessions") + " · "
}

// titleEnd is what ends a Sessions title after its label: a closing space,
// or, while a filter is in force, the chip that clears it (` × `, or ` x `
// with ASCII symbols), whose own padding takes the place of that space.
func titleEnd(clear bool) string {
	if clear {
		return chat.ThemeGlyphs().Close
	}
	return " "
}

// labelKeepsFullPrefix reports whether a label is short enough for the pane
// to keep its full name rather than falling back to `S · `. Callers that want
// to add to the label ask this first, so the pane name never loses its place
// to something optional. clear says whether the title ends with the filter's
// clear chip.
func labelKeepsFullPrefix(label string, width int, maximizeEnabled bool, clear bool) bool {
	budget := paneTitleContentWidth(width, maximizeEnabled)
	return cellWidth(fullTitlePrefix())+cellWidth(label)+cellWidth(titleEnd(clear)) <= budget
}

// SessionsTitle is a Sessions pane title, and where its filter clear chip
// starts, counted in cells from the title's first cell, when the title shows
// one.
type SessionsTitle struct {
	line      chat.Line
	clearChip *int
}

// sessionsTitle: the Sessions title keeps the workspace ahead of the long
// pane label when the screen is narrow, while visible size controls retain
// their cells. With clear, the label ends with the chip that clears the
// filter, and the label gives up its cells to it first.
func sessionsTitle(workspaceName string, width int, maximizeEnabled bool, clear bool) SessionsTitle {
	budget := paneTitleContentWidth(width, maximizeEnabled)
	if workspaceName == "" {
		// Padded like every other pane title when it fits; a narrow
		// minimized pane spends its few cells on letters instead.
		name := l10n.T("Sessions")
		title := " " + name + " "
		if cellWidth(title) > budget {
			title = truncateToCells(name, budget, TruncateSummary)
		}
		return SessionsTitle{line: chat.RawLine(title)}
	}
	prefix := " " + l10n.Tc("initial of the Sessions pane", "S") + " · "
	if labelKeepsFullPrefix(workspaceName, width, maximizeEnabled, clear) {
		prefix = fullTitlePrefix()
	}
	end := titleEnd(clear)
	workspaceRoom := max(budget-(cellWidth(prefix)+cellWidth(end)), 0)
	label := chat.StyledSpan(truncateToCells(workspaceName, workspaceRoom, TruncateSummary),
		chat.Style{}.Foreground(chat.ThemePalette().Muted))
	chipStart := chat.RawSpan(prefix).Width() + label.Width()
	var clearChip *int
	if clear && chipStart+chat.RawSpan(end).Width() <= budget && chipStart <= math.MaxUint16 {
		clearChip = &chipStart
	}
	endSpan := chat.RawSpan(end)
	if clear {
		endSpan = chat.StyledSpan(end, chat.Muted())
	}
	return SessionsTitle{
		line:      chat.LineFrom(chat.RawSpan(prefix), label, endSpan),
		clearChip: clearChip,
	}
}

// sessionsTitleWithAttention reserves a title suffix for the sessions that
// want a person. At narrow widths a compact form keeps that count visible
// while preserving the Sessions label; the narrowest form is the most urgent
// level's own glyph. The compact forms give up the filter label before they
// give up its clear chip.
//
// The badge (Rust's `Option<(AttentionLevel, usize)>`) is badgeLevel and
// badgeCount when hasBadge.
func sessionsTitleWithAttention(workspaceName string, width int, badgeLevel AttentionLevel, badgeCount int, hasBadge bool, maximizeEnabled bool, clear bool) SessionsTitle {
	base := sessionsTitle(workspaceName, width, maximizeEnabled, clear)
	if !hasBadge {
		return base
	}
	budget := paneTitleContentWidth(width, maximizeEnabled)
	style := chat.Style{}.Foreground(attentionColor(badgeLevel)).Bold()
	glyph := attentionGlyph(badgeLevel)
	suffix := chat.StyledSpan(" · "+l10n.F("Attention: %d", badgeCount), style)
	if base.line.Width()+suffix.Width() <= budget {
		spans := append(slices.Clone(base.line.Spans), suffix)
		return SessionsTitle{line: chat.LineFrom(spans...), clearChip: base.clearChip}
	}
	// The compact forms lead with the count. A filter still says it is on:
	// the label follows in whatever room is left, and the clear chip always
	// ends the title, so the label is what gives way first.
	compactForms := []string{
		" " + l10n.F("Sessions [%s%d]", glyph, badgeCount),
		fmt.Sprintf(" %s%d", glyph, badgeCount),
	}
	for _, form := range compactForms {
		lead := chat.StyledSpan(form, style)
		if !clear {
			if lead.Width() <= budget {
				return SessionsTitle{line: chat.LineFrom(lead)}
			}
			continue
		}
		end := titleEnd(true)
		endWidth := chat.RawSpan(end).Width()
		if lead.Width()+endWidth > budget {
			continue
		}
		room := budget - lead.Width() - endWidth
		spans := []chat.Span{lead}
		// A separating space, then at least one cell of label.
		if room >= 2 && workspaceName != "" {
			spans = append(spans, chat.StyledSpan(
				" "+truncateToCells(workspaceName, room-1, TruncateSummary),
				chat.Style{}.Foreground(chat.ThemePalette().Muted)))
		}
		chipStart := 0
		for _, span := range spans {
			chipStart += span.Width()
		}
		spans = append(spans, chat.StyledSpan(end, chat.Muted()))
		var clearChip *int
		if chipStart <= math.MaxUint16 {
			clearChip = &chipStart
		}
		return SessionsTitle{line: chat.LineFrom(spans...), clearChip: clearChip}
	}
	return base
}

// sessionsBlock is the Sessions pane's frame, and where its title's filter
// clear chip starts, as [SessionsTitle].clearChip counts it. The badge is
// shown only while the pane is minimized.
func sessionsBlock(focused bool, workspaceName string, width int, size core.PaneSize, badgeLevel AttentionLevel, badgeCount int, hasBadge bool, maximizeEnabled bool, clear bool) (chat.Block, *int) {
	title := sessionsTitleWithAttention(workspaceName, width, badgeLevel, badgeCount,
		hasBadge && size == core.PaneSizeMinimized, maximizeEnabled, clear)
	block := chat.Panel(focused).WithTitle(title.line).WithTitle(paneSizeControls(size, maximizeEnabled))
	return block, title.clearChip
}

// attentionGlyph is the glyph that stands for an attention level wherever it
// is named: a row symbol, a badge, or a pane title.
func attentionGlyph(level AttentionLevel) string {
	glyphs := chat.ThemeGlyphs()
	switch level {
	case AttentionLevelFailed:
		return glyphs.Failed
	case AttentionLevelUnreachable:
		return glyphs.Unreachable
	case AttentionLevelWaiting:
		return glyphs.Waiting
	case AttentionLevelImportant:
		return glyphs.Important
	case AttentionLevelUnread:
		return glyphs.Unread
	case AttentionLevelWorking:
		return glyphs.Working
	default:
		return glyphs.Idle
	}
}

// attentionColor is the colour an attention level carries: red for
// something broken, the attention colour for something that is only waiting
// on a person.
func attentionColor(level AttentionLevel) chat.Color {
	palette := chat.ThemePalette()
	switch level {
	case AttentionLevelFailed, AttentionLevelUnreachable:
		return palette.SessionError
	case AttentionLevelWaiting, AttentionLevelImportant, AttentionLevelUnread:
		return palette.SessionAttention
	case AttentionLevelWorking, AttentionLevelInactive, AttentionLevelUnknown:
		return palette.SessionActivity
	default:
		return palette.SessionIdle
	}
}

// attentionBadge is the ` ×1` or ` ✓3` a folded heading, a workspace tab, or
// the footer carries: the most urgent unseen level's glyph and its session
// count. The arguments are Rust's `Option<(AttentionLevel, usize)>`, so a
// summary returning (level, count, ok) passes straight in; nil when !ok.
func attentionBadge(level AttentionLevel, count int, ok bool) *chat.Span {
	if !ok {
		return nil
	}
	span := chat.StyledSpan(fmt.Sprintf(" %s%d", attentionGlyph(level), count),
		chat.Style{}.Foreground(attentionColor(level)).Bold())
	return &span
}

// sessionsEmptyStateParagraph builds the muted message shown in an empty
// Sessions list so measurement and rendering always agree on wrapped height.
func sessionsEmptyStateParagraph(dashboard *DashboardState, clear bool) chat.Paragraph {
	var lines []chat.Line
	switch {
	case dashboard.sessionsText.Get().isPending():
		lines = []chat.Line{chat.RawLine(l10n.T("Searching conversations…"))}
	case clear:
		lines = []chat.Line{chat.RawLine(l10n.T("No sessions match · Esc clears the filter"))}
	default:
		lines = []chat.Line{
			chat.StyledLine(l10n.T("No sessions yet"), chat.Title(false)),
			chat.RawLine(l10n.T("Create new work or open a session.")),
		}
	}
	return chat.NewParagraph(chat.TextFrom(lines...)).WithStyle(chat.Muted()).WithWrap(chat.Wrap{Trim: true})
}

// sessionsMinimumHeight is the minimum outer pane height (including borders)
// needed to show the action bar, optional sync line, priorityRows Priority
// rows, and the first list item (project heading plus clickable session title
// when sessions exist, else one empty-state row). Shared by combined layout's
// sessionsFloor and priorityHeaderLayout's Priority detail collapse check.
func sessionsMinimumHeight(priorityRows int, hasSyncLine bool, hasSessions bool) int {
	minListRows := 1
	if hasSessions {
		minListRows = 2
	}
	return 2 + sessionActionsHeight + combinedFlag(hasSyncLine) + priorityRows + minListRows
}

// priorityHeaderLayout drops the spacer below the band first, then the
// shaded top padding, then the decision preview, before taking space from
// the list.
// Minimized and stacked panes have neither padding nor preview.
func priorityHeaderLayout(areaHeight, priorityRows int, minimized, hasSyncLine, hasSessions bool, emptyLines int) (drawnRows, spacing int, padded bool) {
	if priorityRows == 0 {
		return 0, 0, false
	}
	if minimized {
		return priorityRows, 0, false
	}
	// Whitespace (the spacer below the band, then the padding above its
	// text) shows only with room for a whole first session entry: heading,
	// title and status, or the whole empty-state guidance.
	minListRows := max(emptyLines, 1)
	if hasSessions {
		minListRows = 3
	}
	roomy := areaHeight - 2 - sessionActionsHeight - combinedFlag(hasSyncLine) - minListRows
	spacing = priorityRowSpacing
	if priorityRows+spacing > roomy {
		spacing = 0
	}
	padded = true
	if priorityRows > roomy {
		priorityRows--
		padded = false
	}
	// The decision preview is content: it yields only when the list could
	// not show a heading and one clickable session title beside it.
	if priorityRows > priorityRowHeight && areaHeight < sessionsMinimumHeight(priorityRows, hasSyncLine, hasSessions) {
		priorityRows--
	}
	return priorityRows, spacing, padded
}

// renderSessions draws the Sessions pane from the frame's layout of it, and
// reports the per-row mouse hitboxes. The layout must be for this area's
// content width.
func renderSessions(frame *chat.Frame, area uv.Rectangle, dashboard *DashboardState, layout *SessionsLayout) SessionRowsRendered {
	content := chat.RectInner(area, chat.Margin{Horizontal: 1, Vertical: 1})
	// Keep three cells at the right edge clear for the session ellipsis
	// control on each session's title line. The activity and output lines
	// use the full content width; a narrow sidebar must not hide their clock
	// or queued count behind the action button.
	actionsArea := uv.Rect(content.Min.X, content.Min.Y, content.Dx(), min(content.Dy(), sessionActionsHeight))
	syncLine, hasSyncLine := dashboard.sessionsSyncLine(content.Dx())
	// While a filter is in force, the title ends with a chip that clears it.
	clear := *dashboard.sessionsFilter.Get() != nil
	minimized := dashboard.SessionsMinimized()
	emptyLines := 1
	if len(layout.shapes) == 0 && content.Dx() > 0 {
		emptyLines = max(sessionsEmptyStateParagraph(dashboard, clear).LineCount(content.Dx()), 1)
	}
	priorityHeight := dashboard.prioritySidebarHeight()
	layoutPriority := func(withSync bool) (int, int, bool) {
		return priorityHeaderLayout(area.Dy(), priorityHeight, minimized, withSync, len(layout.shapes) > 0, emptyLines)
	}
	syncInHeader := hasSyncLine
	priorityRows, priorityGap, priorityPadded := layoutPriority(syncInHeader)
	if syncInHeader && sessionActionsHeight+1+priorityRows+priorityGap >= content.Dy() {
		// Leave the last list row available for a match or the empty state.
		syncInHeader = false
		priorityRows, priorityGap, priorityPadded = layoutPriority(false)
	}
	headerHeight := sessionActionsHeight + combinedFlag(syncInHeader)
	priorityArea := uv.Rect(content.Min.X, content.Min.Y+headerHeight, content.Dx(), min(max(content.Dy()-headerHeight, 0), priorityRows))
	headerHeight += priorityRows + priorityGap
	rowsArea := uv.Rect(content.Min.X, content.Min.Y+headerHeight, content.Dx(), max(content.Dy()-headerHeight, 0))
	// Rust debug-asserts here that layout.width == content.Dx(): the
	// Sessions layout must be made for this width.
	rowHeights := layout.heights(minimized)
	focused := dashboard.Focus() == FocusSessions
	maximizeEnabled := dashboard.paneMaximizeEnabled(SupportPaneSessions)
	filterLabel := dashboard.sessionsFilterLabel()
	// The count is the first thing to give up its place. Below the width
	// that keeps both, the pane name is worth more than the number.
	if hidden := dashboard.sessionsHiddenCount(); hidden != 0 {
		// The count leads, so the label's tail is what a narrow title cuts.
		counted := l10n.Count(hidden, "%d hidden", "%d hidden", hidden)
		if filterLabel != "" {
			counted = l10n.Count(hidden, "%d hidden · %s", "%d hidden · %s", hidden, filterLabel)
		}
		if labelKeepsFullPrefix(counted, area.Dx(), maximizeEnabled, clear) {
			filterLabel = counted
		}
	}
	badgeLevel, badgeCount, hasBadge := dashboard.sessionsAttentionSummary()
	block, clearChip := sessionsBlock(focused, filterLabel, area.Dx(), dashboard.PaneSize(SupportPaneSessions),
		badgeLevel, badgeCount, hasBadge, maximizeEnabled, clear)
	if hasSyncLine && !syncInHeader && area.Dy() >= 2 {
		block = block.WithTitleBottom(syncLine)
	}
	frame.RenderWidget(block, area)
	if clearChip != nil {
		// The title starts one cell in, after the border's corner.
		chipWidth := min(chat.RawLine(chat.ThemeGlyphs().Close).Width(), math.MaxUint16)
		renderSessionsFilterClear(frame, uv.Rect(area.Min.X+1+*clearChip, area.Min.Y, chipWidth, min(area.Dy(), 1)), dashboard)
	}
	renderSessionButtons(frame, actionsArea, dashboard)
	if syncInHeader {
		frame.RenderWidget(chat.NewParagraph(chat.TextFrom(syncLine)), uv.Rect(
			content.Min.X,
			content.Min.Y+sessionActionsHeight,
			content.Dx(),
			min(max(content.Dy()-sessionActionsHeight, 0), 1)))
	}
	selected, hasSelected := dashboard.selectedVisibleIndex()
	hasSelected = hasSelected && selected < len(rowHeights)
	viewport := rowsArea.Dy()
	// When the last row is taller than the pane, no page fits it and the
	// clamp allows an offset past it. The list always keeps its last row.
	offset := min(chat.ClampOffsetToLastPage(dashboard.sessionsScroll, rowHeights, viewport), max(len(rowHeights)-1, 0))
	// A moved selection, or none at all, ends the wheel's hold on the
	// offset.
	selectedID, hasSelectedID := dashboard.SelectedSessionID()
	if held := dashboard.sessionsWheelScrolledFrom; !hasSelected || held == nil || !hasSelectedID || *held != selectedID {
		dashboard.sessionsWheelScrolledFrom = nil
	}
	wheelScrolled := dashboard.sessionsWheelScrolledFrom != nil
	if hasSelected {
		contentHeight := layout.presentation(selected, minimized).height()
		switch {
		case takeSelectionRecenter(dashboard, FocusSessions):
			offset = chat.CenteredOffset(selected, rowHeights, viewport)
		case wheelScrolled:
			// The wheel moved the list, not the selection, so the selected
			// row may be off screen; preserve the wheel's offset.
		case selected < offset:
			offset = selected
		default:
			offset = offsetShowingSelected(offset, selected, contentHeight, rowHeights, viewport)
		}
	}
	end, used := offset, 0
	for end < len(rowHeights) && used < viewport {
		used += rowHeights[end]
		end++
	}
	options := sessionRowsRenderOptionsDashboard
	if minimized {
		options = sessionRowsRenderOptionsMinimized
	}
	// A lone line belongs to the clickable session title.
	options.showProjectHeadings = viewport > 1
	drawn := drawnSessionRowsInRange(dashboard, layout, options, offset, end)
	tableRows := make([]TableRow, len(drawn))
	for i := range drawn {
		row := &drawn[i]
		tableRows[i] = NewTableRow(NewTableCell(chat.TextFrom(slices.Clone(row.lines)...))).
			WithHeight(row.contentHeight()).
			WithBottomMargin(row.spacing)
	}
	table := NewTable(tableRows, []chat.Constraint{chat.ConstraintMin(1)})
	table.Render(rowsArea, frame.Buffer())
	if len(drawn) == 0 && rowsArea.Dy() > 0 {
		frame.RenderWidget(sessionsEmptyStateParagraph(dashboard, clear), rowsArea)
	}
	// Remember the pane's offset so the next frame preserves its scroll
	// position.
	dashboard.sessionsScroll = offset

	rowY := rowsArea.Min.Y
	var rendered SessionRowsRendered
	if priorityRows > 0 {
		rendered.priorityRowArea = renderPriorityRow(frame, priorityArea, dashboard, priorityPadded)
	}
	for i := range drawn {
		row := &drawn[i]
		headingRows := 0
		if row.heading != nil {
			headingRows = 1
		}
		if rowY >= rowsArea.Max.Y {
			break
		}
		if row.heading != nil {
			rendered.projectHeadingAreas = append(rendered.projectHeadingAreas, wiretypes.DaemonPair[string, uv.Rectangle]{
				First:  *row.heading,
				Second: uv.Rect(rowsArea.Min.X, rowY, rowsArea.Dx(), 1),
			})
		}
		sessionY := rowY + headingRows
		height := max(row.contentHeight()-headingRows, 0)
		visibleHeight := min(height, max(rowsArea.Max.Y-sessionY, 0))
		if sessionY < rowsArea.Max.Y && visibleHeight > 0 {
			rendered.sessionRowAreas = append(rendered.sessionRowAreas, wiretypes.DaemonPair[string, uv.Rectangle]{
				First:  row.sessionID,
				Second: uv.Rect(rowsArea.Min.X, sessionY, rowsArea.Dx(), visibleHeight),
			})
		}
		rowY += row.contentHeight() + row.spacing
	}
	renderSessionScrollbar(frame, area, len(rowHeights), offset, len(drawn))
	return rendered
}

// renderPriorityRow draws the Priority row pinned above the session rows,
// and returns its hitbox. It is not a session: it names the view the main
// area shows. While cards wait it takes a second row that says which are
// newest, and the whole of both rows is the hitbox.
func renderPriorityRow(frame *chat.Frame, area uv.Rectangle, dashboard *DashboardState, padded bool) *uv.Rectangle {
	if area.Dx() == 0 || area.Dy() == 0 {
		return nil
	}
	for y := area.Min.Y; y < area.Max.Y; y++ {
		drawActivityHeaderBand(frame, uv.Rect(area.Min.X, y, area.Dx(), 1))
	}
	bandStyle := activityHeaderBandStyle()
	textY := area.Min.Y
	if padded {
		textY++
	}
	if textY >= area.Max.Y {
		return &area
	}
	if dashboard.ViewingPriority() {
		caretStyle := chat.Selection(false).Patch(bandStyle)
		frame.RenderWidget(chat.NewParagraph(chat.RawText(chat.ThemeGlyphs().Selected)).WithStyle(caretStyle), uv.Rect(area.Min.X, textY, min(2, area.Dx()), 1))
	}
	nameStyle := bandStyle
	if dashboard.ViewingPriority() {
		nameStyle = nameStyle.Bold()
	}
	name := l10n.T("Priority")
	x := min(area.Min.X+2, area.Max.X)
	draw := func(value string, style chat.Style) {
		width := min(cellWidth(value), area.Max.X-x)
		if width <= 0 {
			return
		}
		frame.RenderWidget(chat.NewParagraph(chat.RawText(truncateToCells(value, width, TruncatePlain))).WithStyle(style), uv.Rect(x, textY, width, 1))
		x += width
	}
	draw(name, nameStyle)
	counts := dashboard.priorityTotals()
	if counts.activity == 0 && counts.decisions == 0 {
		draw(" — "+l10n.T("nothing needs you"), bandStyle.Foreground(chat.ThemePalette().Muted))
		return &area
	}
	type countPart struct {
		tab   PriorityTab
		forms []string
		style chat.Style
	}
	parts := []countPart{}
	if counts.decisions > 0 {
		parts = append(parts, countPart{PriorityTabNotifications, []string{l10n.Count(counts.decisions, "%d notification", "%d notifications", counts.decisions), fmt.Sprintf("%d", counts.decisions)}, bandStyle.Foreground(attentionColor(AttentionLevelWaiting)).Bold()})
	}
	if counts.unseen > 0 || (counts.decisions == 0 && counts.activity > 0) {
		parts = append(parts, countPart{PriorityTabActivity, []string{l10n.Count(counts.unseen, "%d update", "%d updates", counts.unseen), fmt.Sprintf("%d", counts.unseen)}, bandStyle.Foreground(chat.ThemePalette().Muted)})
	}
	form := 0
	needed := func(index int) int {
		n := 2
		for i, part := range parts {
			if i > 0 {
				n += cellWidth(" · ")
			}
			n += cellWidth(part.forms[index])
		}
		return n
	}
	// Shorter forms first, then the updates count goes, so a waiting
	// decision stays visible as long as its count fits at all.
	fits := func(index int) bool { return cellWidth(name)+needed(index) <= max(area.Dx()-2, 0) }
	if !fits(0) {
		form = 1
	}
	if !fits(form) && len(parts) > 1 {
		parts = parts[:1]
		form = 0
		if !fits(0) {
			form = 1
		}
	}
	if fits(form) {
		draw("  ", bandStyle)
		for i, part := range parts {
			if i > 0 {
				draw(" · ", bandStyle)
			}
			start := x
			draw(part.forms[form], part.style)
			dashboard.surfaceForm.Register(SurfaceControlPriority{Kind: priorityControlSidebarTab, Index: int(part.tab)}, chat.ControlKindButton{}, uv.Rect(start, textY, x-start, 1), true)
		}
	}
	if textY+1 < area.Max.Y && counts.decisions > 0 {
		if title, recencyMs, ok := dashboard.newestDecisionPreview(); ok {
			prefix := decisionAge(dashboard.now().UnixMilli(), recencyMs) + "  "
			title.Title = prefix + strings.Join(strings.Fields(core.SanitizeTerminalLine(title.Title)), " ")
			previewArea := uv.Rect(min(area.Min.X+2, area.Max.X), textY+1, max(area.Dx()-2, 0), 1)
			frame.RenderWidget(chat.NewParagraph(chat.RawText(title.Fit(previewArea.Dx(), TruncatePlain))).WithStyle(bandStyle), previewArea)
			dashboard.surfaceForm.Register(SurfaceControlPriority{Kind: priorityControlSidebarPreview, Index: int(PriorityTabNotifications)}, chat.ControlKindButton{}, previewArea, true)
		}
	}
	return &area
}

// sessionTransitionLine is the single row used while a lifecycle owns a
// session. It deliberately contains no transcript excerpt: the identity,
// operation, active stages, and elapsed time remain stable across expanded,
// collapsed, and minimized layouts while another session can still be
// selected and used.
func sessionTransitionLine(
	prefix string,
	session *core.SessionRecord,
	displayName chat.SessionName,
	role string,
	transition core.SessionTransitionKind,
	operation *SessionOperationDisplay,
	nowEpochSeconds uint64,
	target string,
	width int,
	failure *string,
) chat.Line {
	startedAt := nowEpochSeconds
	if operation != nil {
		startedAt = operation.startedAtEpochSeconds
		for i, stage := range operation.activeStages {
			if i == 0 || stage.StartedAt < startedAt {
				startedAt = stage.StartedAt
			}
		}
	} else if updated, ok := sessionUpdatedAtEpochSeconds(session); ok {
		startedAt = updated
	}
	stages := l10n.T("waiting")
	if operation != nil && len(operation.activeStages) > 0 {
		labels := make([]string, len(operation.activeStages))
		for i, stage := range operation.activeStages {
			labels[i] = stage.Stage.DisplayLabel()
		}
		if joined := strings.Join(labels, ", "); joined != "" {
			stages = joined
		}
	}
	elapsed := client.FormatClock(saturatingSubUint64(nowEpochSeconds, startedAt))
	profile := session.LastProfile
	if operation != nil && operation.resumeDestination != nil {
		profile = operation.resumeDestination.ProfileID
	}
	// Lead with the name, as every other session row does. A transition row
	// is a single line, so anything after it is what truncation drops first;
	// sessions starting together on one target differ only by their names.
	// Keep the name to half the row so the stage and clock always survive.
	lineWidth := max(width-3, 0)
	if displayName.Suffix != "" {
		lineWidth = sessionTitleWidth(width)
	}
	contentWidth := max(lineWidth-cellWidth(prefix), 0)
	nameRoom := min(max(contentWidth/2, 12), contentWidth)
	name := fitRoleAndName(role, displayName, nameRoom)
	failed := ""
	if failure != nil {
		failed = " · " + l10n.F("failed: %s", core.SanitizeTerminalLine(*failure))
	}
	line := fmt.Sprintf("%s%s  %s · %s · %s  %s · %s%s",
		prefix, name, transition.Label(), stages, elapsed, target, profile, failed)
	color := chat.ThemePalette().SessionActivity
	if failure != nil {
		color = chat.ThemePalette().SessionError
	}
	// With no room for the stage, truncating the whole line would
	// replace the final digit of the ID with the ellipsis.
	if displayName.Suffix != "" && cellWidth(prefix+name)+cellWidth(chat.ThemeGlyphs().Ellipsis) > lineWidth {
		line = prefix + name
	}
	return chat.StyledLine(
		truncateToCells(line, lineWidth, TruncateSummary),
		chat.Style{}.Foreground(color).Bold())
}

// emptyActivity is a session the dashboard has heard nothing operational
// about yet (SessionActivity::default()).
var emptyActivity client.SessionActivity

// sessionTargetLabel is the target a session row names, as
// `<target>/<project>` where the target runs the project directly.
//
// The target id is the session's own, but the project comes from whichever
// session owns the project identity: a sub-agent child works in its
// parent's checkout, so naming it from its own record would label every
// child with the parent's session id.
func sessionTargetLabel(state *core.StateState, session *core.SessionRecord, operation *SessionOperationDisplay, config *core.Config) string {
	return state.ProjectIdentitySession(session).ProjectTarget(config, sessionDestinationTarget(session, operation))
}

// sessionDestinationTarget is the target a session runs on, or the one an
// in-flight resume is moving it to.
func sessionDestinationTarget(session *core.SessionRecord, operation *SessionOperationDisplay) string {
	if operation != nil && operation.resumeDestination != nil {
		return operation.resumeDestination.TargetTemplateID
	}
	return session.TargetTemplateID
}

// sessionPermissionBadge is the permission badge of the target the session
// runs on, or is moving to.
//
// A container session that recorded configured approvals (the setting for
// new containerized sessions was guardian when it was created) keeps the
// guardian badge whatever the setting says now.
func sessionPermissionBadge(session *core.SessionRecord, operation *SessionOperationDisplay, config *core.Config) *chat.Span {
	target, ok := config.Targets[sessionDestinationTarget(session, operation)]
	if operation == nil || operation.resumeDestination == nil {
		if ok && target.Container() != nil && session.TargetRuntime != nil &&
			session.TargetRuntime.ExecutionPolicy == core.ExecutionPolicyConfiguredApprovals {
			mode := core.PermissionModeGuardian
			return permissionBadge(&mode)
		}
	}
	if !ok {
		return nil
	}
	if mode, ok := target.PermissionMode(); ok {
		return permissionBadge(&mode)
	}
	return nil
}

// permissionBadge is `[G]` for guardian and `[Y]` for yolo; nil for a
// target with no permission mode.
func permissionBadge(mode *core.PermissionMode) *chat.Span {
	if mode == nil {
		return nil
	}
	var span chat.Span
	switch *mode {
	case core.PermissionModeGuardian:
		span = chat.StyledSpan("[G]", chat.Style{}.Foreground(chat.ThemePalette().Success).Bold()) //l10n:ignore a badge, the mode's initial
	case core.PermissionModeYolo:
		span = chat.StyledSpan("[Y]", chat.Style{}.Foreground(chat.ThemePalette().Error).Bold()) //l10n:ignore a badge, the mode's initial
	default:
		return nil
	}
	return &span
}

// listedCapacityTargets is the targets a Targets row lists. Switched-off
// runtimes and standard runtimes whose engines are absent are omitted. Other
// missing runtimes appear as unavailable.
func listedCapacityTargets(targetIDs []string, dashboard *DashboardState) []string {
	config := dashboard.config.Get()
	var listed []string
	for _, id := range targetIDs {
		if _, disabled := config.DisabledTargets[id]; disabled {
			continue
		}
		if !dashboard.defaultEngineMissing(id) {
			listed = append(listed, id)
		}
	}
	return listed
}

// capacityTargetLabels is the Targets cell of a capacity row: the listed
// targets, each with its permission badge or marked unavailable.
func capacityTargetLabels(targetIDs []string, dashboard *DashboardState) chat.Line {
	config := dashboard.config.Get()
	var spans []chat.Span
	for index, targetID := range listedCapacityTargets(targetIDs, dashboard) {
		if index > 0 {
			spans = append(spans, chat.RawSpan(", "))
		}
		if _, missing := dashboard.targetMissingLine(targetID); missing {
			spans = append(spans, chat.StyledSpan(l10n.F("%s (unavailable)", targetID),
				chat.Style{}.Foreground(chat.ThemePalette().Muted)))
			continue
		}
		spans = append(spans, chat.RawSpan(targetID))
		if target, ok := config.Targets[targetID]; ok {
			if mode, ok := target.PermissionModeWith(config.Guardian.ContainerPermissions); ok {
				if badge := permissionBadge(&mode); badge != nil {
					spans = append(spans, chat.RawSpan(" "), *badge)
				}
			}
		}
	}
	return chat.LineFrom(spans...)
}

// renderSessionScrollbar draws a pane's scrollbar on its right border when
// the content overflows the viewport.
func renderSessionScrollbar(frame *chat.Frame, area uv.Rectangle, contentLength int, position int, viewportContentLength int) {
	if geometry, ok := sessionScrollbarGeometry(area, contentLength, position, viewportContentLength); ok {
		chat.RenderScrollbar(frame, geometry)
	}
}

// sessionScrollbarGeometry is the scrollbar on a pane's right border, inside
// its corners; false when the content fits.
func sessionScrollbarGeometry(area uv.Rectangle, contentLength int, position int, viewportContentLength int) (chat.ScrollbarGeometry, bool) {
	if area.Dx() == 0 || contentLength <= viewportContentLength {
		return chat.ScrollbarGeometry{}, false
	}
	track := uv.Rect(max(area.Max.X-1, 0), area.Min.Y+1, 1, max(area.Dy()-2, 0))
	return chat.NewScrollbarGeometry(track, contentLength, position, viewportContentLength)
}

// operationStatus is the label an operation's row shows and when that work
// started: the active launch stages while a launch, resume or move has any,
// otherwise the operation's own label.
func operationStatus(operation *SessionOperationDisplay) (string, uint64) {
	switch operation.kind {
	case SessionOperationKindLaunching, SessionOperationKindResuming, SessionOperationKindMoving:
		if len(operation.activeStages) > 0 {
			labels := make([]string, len(operation.activeStages))
			startedAt := operation.activeStages[0].StartedAt
			for i, stage := range operation.activeStages {
				labels[i] = stage.Stage.DisplayLabel()
				startedAt = min(startedAt, stage.StartedAt)
			}
			return strings.Join(labels, ", "), startedAt
		}
	default:
	}
	return operation.kind.Label(), operation.startedAtEpochSeconds
}

// sessionUpdatedAtEpochSeconds is when the session record last changed;
// false when its timestamp is unreadable or before the epoch.
func sessionUpdatedAtEpochSeconds(session *core.SessionRecord) (uint64, bool) {
	updated, ok := core.ParseChronoRFC3339(session.UpdatedAt)
	if !ok || updated.Unix() < 0 {
		return 0, false
	}
	return uint64(updated.Unix()), true
}

// ListedSessionName keeps the session list and conversation headers in sync,
// including Go mode's numbered conversations.
func (d *DashboardState) ListedSessionName(session *core.SessionRecord) chat.SessionName {
	if d.goMode != nil && !session.HasGivenName() {
		return chat.SessionName{Title: d.goConversationTitle(session)}
	}
	return d.sessionName(session)
}

// Share the collision index across rows, dialogs and notices for this state.
func (d *DashboardState) sessionNames() *chat.SessionNames {
	if revision := d.state.Revision(); d.sessionNamesRevision != revision {
		d.sessionNamesField.Update(d.state.Get())
		d.sessionNamesRevision = revision
	}
	return &d.sessionNamesField
}

func (d *DashboardState) sessionName(session *core.SessionRecord) chat.SessionName {
	return d.sessionNames().Name(session)
}

// NoticeNameCells is how many cells a notice gives a session's name.
const NoticeNameCells = chat.NoticeNameCells

// FitSessionName is a session's name as one line of at most room cells, cut
// with the theme's ellipsis. A session named by its initial prompt can have
// a title of many paragraphs; the Sessions row shows the start of it, and so
// does every dialog and notice that names the session.
func FitSessionName(name string, room int) string {
	return chat.TruncateToCells(name, room, chat.TruncateSummary)
}

// reviewStatusLabel maps the controller's review projection to the short
// overlay that fits in every session row. The controller owns the detailed
// wording and verdict; the TUI only compresses that authoritative view for
// the list.
func reviewStatusLabel(reviews []wiretypes.RuntimeReviewView) (string, bool) {
	return wiretypes.CombinedActivityLabel(sessionsReviewViews(reviews))
}

// sessionsReviewViews is the reviews as the sequence the client's review
// helpers read.
func sessionsReviewViews(reviews []wiretypes.RuntimeReviewView) iter.Seq[*wiretypes.RuntimeReviewView] {
	return func(yield func(*wiretypes.RuntimeReviewView) bool) {
		for i := range reviews {
			if !yield(&reviews[i]) {
				return
			}
		}
	}
}

// sessionBandColor is the colour a session's summary rows carry.
//
// A session that wants a person takes that level's colour, so the band and
// the row symbol always agree: red for a failure or an unreachable worker,
// the attention colour for a question or unread output. What is left is a
// live session: blue when it is genuinely idle, amber while it or its
// lifecycle is busy.
func sessionBandColor(level AttentionLevel, state core.SessionState, subtreeIdle bool) chat.Color {
	if level == AttentionLevelIdle {
		if state == core.SessionStateRunning && subtreeIdle {
			return chat.ThemePalette().SessionIdle
		}
		return chat.ThemePalette().SessionActivity
	}
	return attentionColor(level)
}

// checkpointAge is how long ago checkpointedAt was, as `42s`, `5m`, `3h` or
// `2d`; `unknown` when the timestamp is unreadable.
func checkpointAge(nowEpochSeconds uint64, checkpointedAt string) string {
	parsed, ok := core.ParseChronoRFC3339(checkpointedAt)
	if !ok {
		return l10n.Tc("age", "unknown")
	}
	return checkpointAgeMs(nowEpochSeconds, parsed.UnixMilli())
}

// checkpointAgeMs is the age of a recovery copy made at checkpointedAtMs.
func checkpointAgeMs(nowEpochSeconds uint64, checkpointedAtMs int64) string {
	at := uint64(max(checkpointedAtMs/1000, 0))
	age := max(nowEpochSeconds, at) - at
	switch {
	case age < 60:
		return l10n.F("%ds", age)
	case age < 3_600:
		return l10n.F("%dm", age/60)
	case age < 86_400:
		return l10n.F("%dh", age/3_600)
	default:
		return l10n.F("%dd", age/86_400)
	}
}

// recoveryWarningName is name with a warning when the session's last
// checkpoint failed: how old its recovery copy is, or that it has none.
func recoveryWarningName(session *core.SessionRecord, name string, nowEpochSeconds uint64) string {
	if session.LastCheckpointError == nil {
		return name
	}
	warning := chat.ThemeGlyphs().Warning
	if time := session.LatestRecoveryCopyAtMs(); time != nil {
		return name + "  " + warning + " " + l10n.F("Recovery copy %s old", checkpointAgeMs(nowEpochSeconds, *time))
	}
	if session.Checkpoint != nil {
		return name + "  " + warning + " " +
			l10n.F("Recovery copy %s old", checkpointAge(nowEpochSeconds, session.Checkpoint.CreatedAt))
	}
	return name + "  " + warning + " " + l10n.T("Recovery unavailable")
}
