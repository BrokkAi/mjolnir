// Port of mj-tui/src/combined.rs tests.
package tui

import (
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// renderCombinedForTest is Rust's #[cfg(test)] render_combined_for_test:
// the combined surface in the golden theme and Unicode symbols, independent
// of NO_COLOR and of the terminal, with the quota provider discovery
// settled.
func renderCombinedForTest(frame *chat.Frame, dashboard *DashboardState, chats map[string]*chat.ActiveChat, openingPanes map[PaneId]string, transcriptSelected bool) []string {
	dashboard.quotaProviders.settle()
	// Golden output defaults to Unicode; cases can request ASCII in config.
	symbols := core.SymbolSetUnicode
	if configured := dashboard.config.Get().Advanced.Symbols; configured != nil {
		symbols = *configured
	}
	return renderCombinedWithThemeAndSymbols(
		frame,
		dashboard,
		chats,
		ConversationAccess{opening: openingPanes, canShow: func(PaneId, string) bool { return true }},
		transcriptSelected,
		// Golden output is independent of NO_COLOR and of the terminal.
		chat.Resolve(dashboard.config.Get().Theme, false, nil).Theme,
		symbols,
	)
}

// combinedRender is Rust's #[cfg(test)] render::render: the combined
// surface with no conversation on it, as a workspace with no live session
// draws.
func combinedRender(frame *chat.Frame, dashboard *DashboardState) {
	withNoColorOverrideForTest(true, func() []string {
		return renderCombinedForTest(frame, dashboard, map[string]*chat.ActiveChat{}, map[PaneId]string{}, false)
	})
}

// combinedDraw is one ratatui Terminal::draw on a TestBackend of the given
// size: a fresh buffer, a frame over it, and what draw left in both.
func combinedDraw(width, height int, draw func(frame *chat.Frame)) (*uv.Buffer, *chat.Frame) {
	buffer := uv.NewBuffer(width, height)
	frame := chat.NewFrame(buffer)
	draw(frame)
	return buffer, frame
}

// combinedRect is ratatui's Debug of a Rect.
func combinedRect(rect uv.Rectangle) string {
	return fmt.Sprintf("Rect { x: %d, y: %d, width: %d, height: %d }", rect.Min.X, rect.Min.Y, rect.Dx(), rect.Dy())
}

// combinedOptionString is Rust's Debug of an `Option<&str>`.
func combinedOptionString(value string, ok bool) string {
	if !ok {
		return "None"
	}
	return "Some(" + core.RustDebugString(value) + ")"
}

// combinedOptionBool is Rust's Debug of an `Option<bool>`.
func combinedOptionBool(value *bool) string {
	if value == nil {
		return "None"
	}
	return fmt.Sprintf("Some(%t)", *value)
}

// combinedDismissalDebug is Rust's Debug of a NotificationDismissal.
func combinedDismissalDebug(target core.NotificationDismissal) string {
	switch target := target.(type) {
	case core.NotificationDismissalQuestion:
		return fmt.Sprintf("Question(InferredQuestion { turn_id: %s, completed_ordinal: %d })",
			core.RustDebugString(target.Value.TurnID), target.Value.CompletedOrdinal)
	case core.NotificationDismissalReadThrough:
		return fmt.Sprintf("ReadThrough(%d)", target.Value)
	case core.NotificationDismissalStack:
		return fmt.Sprintf("Stack { revision: %d }", target.Revision)
	default:
		return fmt.Sprintf("%#v", target)
	}
}

// combinedSubagentPolicyDebug is Rust's Debug of a SubagentPolicy.
func combinedSubagentPolicyDebug(policy core.SubagentPolicy) string {
	choice := func(choice *core.SubagentChoice) string {
		if choice == nil {
			return "None"
		}
		effort := "None"
		if choice.Effort != nil {
			effort = "Some(" + core.RustDebugString(*choice.Effort) + ")"
		}
		return fmt.Sprintf("Some(SubagentChoice { model: %s, effort: %s })", core.RustDebugString(choice.Model), effort)
	}
	switch policy.Mode {
	case core.SubagentPolicyMjolnir:
		return fmt.Sprintf("Mjolnir { straightforward: %s, subtle: %s, orchestrators: %t }",
			choice(policy.Straightforward), choice(policy.Subtle), policy.Orchestrators)
	case core.SubagentPolicyNone:
		return "None"
	default:
		return "Native"
	}
}

// combinedActionDebug is Rust's derived Debug of the DashboardAction
// variants the goldens of the combined surface, the palette and the
// workspace manager print.
func combinedActionDebug(action DashboardAction) string {
	switch action := action.(type) {
	case nil:
		return "None"
	case DashboardActionNone:
		return "None"
	case DashboardActionOpen:
		return fmt.Sprintf("Open { session_id: %s }", core.RustDebugString(action.SessionID))
	case DashboardActionCopySessionId:
		return fmt.Sprintf("CopySessionId { session_id: %s }", core.RustDebugString(action.SessionID))
	case DashboardActionSuspendPreflight:
		return fmt.Sprintf("SuspendPreflight { session_id: %s, request_id: %d }", core.RustDebugString(action.SessionID), action.RequestID)
	case DashboardActionSelectWorkspace:
		return fmt.Sprintf("SelectWorkspace { workspace_id: %s }", core.RustDebugString(action.WorkspaceID))
	case DashboardActionLoadWorkspaceManagement:
		return fmt.Sprintf("LoadWorkspaceManagement { generation: %d }", action.Generation)
	case DashboardActionRecoverWorkspaceDraft:
		return fmt.Sprintf("RecoverWorkspaceDraft { generation: %d, draft_id: %s, session_id: %s }",
			action.Generation, core.RustDebugString(action.DraftID), combinedOptionStringDebug(action.SessionID))
	case DashboardActionDiscardWorkspaceDrafts:
		return fmt.Sprintf("DiscardWorkspaceDrafts { generation: %d, workspace_id: %s, draft_id: %s }",
			action.Generation, core.RustDebugString(action.WorkspaceID), combinedOptionStringDebug(action.DraftID))
	case DashboardActionChangeWorkspace:
		return fmt.Sprintf("ChangeWorkspace { session_id: %s, workspace_id: %s, workspace_name: %s }",
			core.RustDebugString(action.SessionID), core.RustDebugString(action.WorkspaceID), core.RustDebugString(action.WorkspaceName))
	case DashboardActionDismissNotification:
		return fmt.Sprintf("DismissNotification { session_id: %s, target: %s }",
			core.RustDebugString(action.SessionID), combinedDismissalDebug(action.Target))
	case DashboardActionGoLaunch:
		recipe := action.Recipe
		bundle := "None"
		if recipe.BundleID != nil {
			bundle = "Some(" + core.RustDebugString(*recipe.BundleID) + ")"
		}
		project := "None"
		if recipe.ProjectDirectory != nil {
			project = "Some(" + core.RustDebugString(*recipe.ProjectDirectory) + ")"
		}
		subagents := "None"
		if recipe.Subagents != nil {
			subagents = "Some(" + combinedSubagentPolicyDebug(*recipe.Subagents) + ")"
		}
		allocation := "None"
		if recipe.ResourceAllocation != nil {
			allocation = fmt.Sprintf("Some(%#v)", recipe.ResourceAllocation)
		}
		mounts := "[]"
		if len(recipe.AdditionalMounts) > 0 {
			mounts = fmt.Sprintf("%#v", recipe.AdditionalMounts)
		}
		return fmt.Sprintf(
			"GoLaunch { recipe: GoRecipe { profile_id: %s, target_id: %s, bundle_id: %s, project_directory: %s, create_managed_worktree: %s, subagents: %s, additional_mounts: %s, resource_allocation: %s } }",
			core.RustDebugString(recipe.ProfileID), core.RustDebugString(recipe.TargetID), bundle, project,
			combinedOptionBool(recipe.CreateManagedWorktree), subagents, mounts, allocation,
		)
	default:
		return fmt.Sprintf("%#v", action)
	}
}

// Launch finding E-8 (right edge): a conversation title too long for its
// row stopped at the chips with no ellipsis ("End to follo ◇"). The title
// must end in an ellipsis before the `N waiting` chip, and before the corner
// when no chip is drawn.
//
// Hard-won: 41bf4a6f83: the launch re-verification capture showed long titles overlapping the pin and menu chips.
func TestALongConversationTitleEndsInAnEllipsisBeforeTheWaitingChip(t *testing.T) {
	session := runningSession()
	sessionID := session.ID
	for _, waiting := range []bool{false, true} {
		for _, width := range []int{140, 100, 80} {
			dashboard := dashboardWithSession(session)
			if waiting {
				serveAttention(dashboard, []string{sessionID}, core.SessionAttentionNeedsInput)
				projectTestPriority(dashboard)
			}
			fixture := client.NewReplacementSessionTestFixture(sessionID, 1)
			active := chat.ActiveChatOpen(
				fixture.Stopped,
				"hel",
				nil,
				fixture.Control,
				chat.SessionHeaderIdentity{Title: chat.SessionName{Title: strings.Repeat("a very long session title ", 8)}},
				"",
				chat.NewNotices(),
			)
			chats := map[string]*chat.ActiveChat{sessionID: active}
			buffer, _ := combinedDraw(width, 40, func(frame *chat.Frame) {
				renderCombinedForTest(frame, dashboard, chats, map[PaneId]string{}, false)
			})
			lines := bufferLines(buffer)
			transcript, ok := dashboard.focusedTranscriptArea()
			if !ok {
				t.Fatalf("%d: no transcript area", width)
			}
			row := lines[transcript.Min.Y]
			_, title, found := strings.Cut(row, "Conversation")
			if !found {
				t.Fatalf("%d: no pane title in %s", width, row)
			}
			chip, hasChip := strings.CutSuffix(strings.TrimRight(title, "─╮ "), " 1 waiting")
			if hasChip != waiting {
				t.Fatalf("%d: the waiting chip is %v in %s", width, hasChip, row)
			}
			if !strings.HasSuffix(strings.TrimRight(chip, " ─╮"), "…") {
				t.Fatalf("%d: %s", width, row)
			}
		}
	}
}

// Launch finding A-12 / R1-2: the composer footer drew the host's unlabeled
// first chord over the "ctrl+b then " label, so the row read "g sessionsn g
// sessions". The label and the chord after it must read as one intact hint
// at every width the campaign captured.
//
// Hard-won: 125232cbba: the first chord overwrote the composer footer label.
func TestComposerFooterKeepsTheChordLabelAndFirstChordApart(t *testing.T) {
	session := runningSession()
	sessionID := session.ID
	openChat := func() *chat.ActiveChat {
		fixture := client.NewReplacementSessionTestFixture(sessionID, 1)
		return chat.ActiveChatOpen(
			fixture.Stopped,
			"hel",
			nil,
			fixture.Control,
			chat.SessionHeaderIdentity{},
			"",
			chat.NewNotices(),
		)
	}
	for _, width := range []int{140, 100, 80} {
		dashboard := dashboardWithSession(session)
		dashboard.focus = FocusPrompt
		chats := map[string]*chat.ActiveChat{sessionID: openChat()}
		buffer, _ := combinedDraw(width, 40, func(frame *chat.Frame) {
			renderCombinedForTest(frame, dashboard, chats, map[PaneId]string{}, false)
		})
		lines := bufferLines(buffer)
		footer := lines[len(lines)-1]
		groups := strings.Split(footer, chat.FooterGroupSeparator())
		if len(groups) < 2 {
			t.Fatalf("%d: no chord group in %q", width, footer)
		}
		label, found := strings.CutPrefix(strings.TrimLeft(groups[1], " "), "ctrl+b then ")
		if !found {
			t.Fatalf("%d: label overdrawn in %q", width, footer)
		}
		first, _, _ := strings.Cut(label, chat.FooterSeparator())
		chords := footerCommands(dashboard, FooterGroupChord)
		if !slices.ContainsFunc(chords, func(chord chat.FooterItem[CommandId]) bool {
			return chord.Text == strings.TrimRight(first, " ")
		}) {
			t.Fatalf("%d: %q is not a whole chord in %q", width, first, footer)
		}
	}

	dashboard := dashboardWithSession(session)
	dashboard.focus = FocusPrompt
	config := *dashboard.config.Get()
	config.Keys.Prefix = "ctrl+a"
	config.Keys.Help = core.BindingConfigFromMany("prefix+?", "ctrl+alt+p")
	dashboard.SetConfig(config)
	chats := map[string]*chat.ActiveChat{sessionID: openChat()}
	buffer, _ := combinedDraw(140, 40, func(frame *chat.Frame) {
		renderCombinedForTest(frame, dashboard, chats, map[PaneId]string{}, false)
	})
	lines := bufferLines(buffer)
	footer := lines[len(lines)-1]
	for _, want := range []string{"ctrl+a then", ": / ? palette", "ctrl+alt+p palette"} {
		if !strings.Contains(footer, want) {
			t.Fatalf("%q missing from %s", want, footer)
		}
	}

	chords := footerCommands(dashboard, FooterGroupChord)
	direct := directPaletteCommands(dashboard)
	directCommandIndex := len(chords)
	if direct[0].Key != CommandIdPalette {
		t.Fatalf("first direct command = %v", direct[0].Key)
	}
	index := slices.IndexFunc(chats[sessionID].FooterCommandAreas(), func(area chat.FooterCommandArea) bool {
		return area.Command == directCommandIndex && area.Text == "ctrl+alt+p palette"
	})
	if index < 0 {
		t.Fatal("direct palette footer is connected to the host command list")
	}
}

// The focused composer draws the shared notice bar itself, so its clipped
// notice must carry the same history hint, and drop it while a modal blocks
// Recent messages.
func TestFocusedComposerFooterPointsClippedNoticesToRecentMessages(t *testing.T) {
	session := runningSession()
	dashboard := dashboardWithSession(session)
	dashboard.focus = FocusPrompt
	fixture := client.NewReplacementSessionTestFixture(session.ID, 1)
	chats := map[string]*chat.ActiveChat{session.ID: chat.ActiveChatOpen(
		fixture.Stopped, "hel", nil, fixture.Control, chat.SessionHeaderIdentity{}, "", dashboard.notices,
	)}
	footer := func() string {
		buffer, _ := combinedDraw(80, 40, func(frame *chat.Frame) {
			renderCombinedForTest(frame, dashboard, chats, map[PaneId]string{}, false)
		})
		lines := bufferLines(buffer)
		return strings.TrimRight(lines[len(lines)-1], " ")
	}
	dashboard.SetNotice("Cannot open the selected session because the server is unavailable. Try again later, or check the daemon log.")
	const hint = " · ctrl+b : › Recent messages"
	if got := footer(); !strings.HasSuffix(got, "…"+hint) || chat.RawLine(got).Width() != 80 {
		t.Fatalf("composer footer = %q", got)
	}
	dashboard.DispatchCommand(CommandIdNoticeLog)
	if !dashboard.ModalOpen() {
		t.Fatal("Recent messages opened as a modal")
	}
	if got := footer(); strings.Contains(got, "Recent messages") || !strings.HasSuffix(got, "…") {
		t.Fatalf("composer footer under a modal = %q", got)
	}
}

func TestFailedTranscriptSanitizesMultilineErrorCells(t *testing.T) {
	buffer, _ := combinedDraw(100, 16, func(frame *chat.Frame) {
		failure := "target\n\x1b[31mfailed\x1b[0m\twith\rreason"
		renderEmptyTranscript(
			frame,
			frame.Area(),
			EmptyConversationFailed,
			core.DefaultSpinnerStyle(),
			&failure,
			0,
			false,
		)
	})
	var text strings.Builder
	for y := range buffer.Height() {
		for x := range buffer.Width() {
			text.WriteString(renderCellSymbol(buffer, x, y))
		}
	}
	if !strings.Contains(text.String(), "failed with") {
		t.Fatal(text.String())
	}
	if !strings.Contains(text.String(), "reason") {
		t.Fatal(text.String())
	}
	if strings.IndexFunc(text.String(), unicode.IsControl) >= 0 {
		t.Fatalf("the failed transcript carries a control character: %q", text.String())
	}
}

// Launch campaign finding A-15: the "Opening session" advice kept a
// hard-coded "·" in ASCII symbol mode.
//
// Hard-won: 987af2e4b4: an open transcript kept stale Unicode glyphs after symbol mode changed.
func TestTheOpeningAdviceUsesTheSymbolSetInForce(t *testing.T) {
	dashboard := dashboardWithSession(runningSession())
	var lines []string
	chat.WithSymbols(core.SymbolSetAscii, func() {
		buffer, _ := combinedDraw(100, 6, func(frame *chat.Frame) {
			renderEmptyPromptAdvice(frame, frame.Area(), false, EmptyConversationOpening, dashboard)
		})
		lines = bufferLines(buffer)
	})
	text := strings.Join(lines, "\n")
	if !strings.Contains(text, "Esc cancels") {
		t.Fatal(text)
	}
	for _, character := range text {
		if character > 0x7f {
			t.Fatal(text)
		}
	}
}

func TestMinimizedSessionsCapContentLinesAtFourShortAndTenTall(t *testing.T) {
	for _, check := range []struct{ frame, content, want int }{
		{40, 0, 1},
		{40, 1, 1},
		{40, 3, 3},
		{40, 4, 4},
		{39, 6, 4},
		{39, 100, 4},
		{40, 15, 10},
		{100, 100, 10},
	} {
		if got := minimizedSessionRows(check.frame, check.content); got != check.want {
			t.Fatalf("minimizedSessionRows(%d, %d) = %d, want %d", check.frame, check.content, got, check.want)
		}
	}
}

// Hard-won: 7e71f7eccce4: focusing a mode-two pane changed the prompt split size.
func TestPromptTargetClampsBetweenTheMinimumAndAThird(t *testing.T) {
	// Below the minimum is raised to it; within range is kept; above a third
	// of the frame is capped there.
	if got := promptTarget(2, 60); got != promptMinimum {
		t.Fatalf("promptTarget(2, 60) = %d", got)
	}
	if got := promptTarget(5, 60); got != 5 {
		t.Fatalf("promptTarget(5, 60) = %d", got)
	}
	if got := promptTarget(50, 60); got != 20 {
		t.Fatalf("promptTarget(50, 60) = %d", got)
	}
}

// A Starting transition turns the prompt band into the standby composer —
// the real chat prompt: the draft is on screen, the cancel chord moved onto
// the pane's bottom border, and the old status panel is gone.
func TestAStartingTransitionDrawsTheStandbyComposerWithTheCancelChordAtItsBottom(t *testing.T) {
	dashboard := dashboardWithSession(runningSession())
	dashboard.BeginSessionOperation("session-1", SessionOperationKindLaunching, nil)
	dashboard.FocusPrompt()
	for _, character := range "first message ahead" {
		dashboard.HandleKey(key(character))
	}
	buffer, _ := combinedDraw(100, 40, func(frame *chat.Frame) { combinedRender(frame, dashboard) })

	prompt, ok := dashboard.focusedPromptArea()
	if !ok {
		t.Fatal("prompt pane rendered")
	}
	lines := bufferLines(buffer)
	// The draft is editable text inside the pane...
	content := lines[prompt.Min.Y+1 : prompt.Max.Y-1]
	if !slices.ContainsFunc(content, func(line string) bool { return strings.Contains(line, "first message ahead") }) {
		t.Fatalf("draft missing from %#v", content)
	}
	// ...and the cancel chord sits on the pane's bottom border row.
	border := lines[prompt.Max.Y-1]
	if !strings.Contains(border, "ctrl+b shift+c to cancel starting") {
		t.Fatalf("cancel chord missing from %q", border)
	}
	if slices.ContainsFunc(lines, func(line string) bool { return strings.Contains(line, " Status ") }) {
		t.Fatalf("the status panel should not replace the composer: %#v", lines)
	}
	if draft, ok := dashboard.TakeStandbyPromptDraft("session-1"); !ok || draft != "first message ahead" {
		t.Fatalf("standby draft = %q, %v", draft, ok)
	}
	// The keystrokes were input, not actions.
	if action := dashboard.HandleKey(key(tea.KeyEnter)); action != DashboardAction(DashboardActionNone{}) {
		t.Fatalf("Enter = %s", combinedActionDebug(action))
	}
}

// Hard-won: c90e988448: single-pane transitions confused border highlighting with caret focus.
func TestTransitionCaretFollowsKeyboardFocusWithoutAHighlightedPaneBorder(t *testing.T) {
	for _, kind := range []SessionOperationKind{
		SessionOperationKindLaunching,
		SessionOperationKindResuming,
		SessionOperationKindMoving,
	} {
		dashboard := dashboardWithSession(runningSession())
		dashboard.BeginSessionOperation("session-1", kind, nil)
		for _, draft := range []struct {
			text   string
			column int
		}{{"", 0}, {"a界b", 3}} {
			for _, character := range draft.text {
				dashboard.HandleKey(key(character))
			}
			if draft.text != "" {
				dashboard.HandleKey(key(tea.KeyLeft))
			}
			for _, focused := range []bool{true, false} {
				if focused {
					dashboard.FocusPrompt()
				} else {
					dashboard.FocusSessions()
				}
				_, frame := combinedDraw(100, 40, func(frame *chat.Frame) { combinedRender(frame, dashboard) })
				cursor, shown := frame.CursorPosition()
				if shown != focused {
					t.Fatalf("%v, focus=%v: cursor shown = %v", kind, focused, shown)
				}
				if focused {
					prompt, _ := dashboard.focusedPromptArea()
					want := uv.Pos(prompt.Min.X+3+draft.column, prompt.Min.Y+1)
					if cursor != want {
						t.Fatalf("%v: cursor at %v, want %v", kind, cursor, want)
					}
				}
			}
			dashboard.FocusPrompt()
		}
	}
}

// Launch findings B-2 / D-1 for Suspending: the transition panel's title
// started under the pane chrome label, so the row read "Conversation g". It
// starts after the label, as the chat title does.
//
// Hard-won: 8bdf82815c: transition titles were covered by pane chrome.
func TestThePaneChromeDoesNotCoverTheTransitionTitle(t *testing.T) {
	for _, check := range []struct {
		kind SessionOperationKind
		word string
	}{
		{SessionOperationKindSuspending, "Suspending"},
		{SessionOperationKindLaunching, "Starting"},
	} {
		dashboard := dashboardWithSession(runningSession())
		dashboard.BeginSessionOperation("session-1", check.kind, nil)
		for _, width := range []int{140, 100} {
			buffer, _ := combinedDraw(width, 40, func(frame *chat.Frame) { combinedRender(frame, dashboard) })
			lines := bufferLines(buffer)
			if !slices.ContainsFunc(lines, func(line string) bool {
				return strings.Contains(line, "Transition · "+check.word)
			}) {
				t.Fatalf("%d: %s title covered: %#v", width, check.word, lines)
			}
		}
	}
}

func TestSizedBandsEncodeEachStatesMinimumAndCap(t *testing.T) {
	if got := sizedBand(core.PaneSizeMinimized, 7, 40, 20); got != (PaneBand{minimum: 7, full: 7, cap: 7}) {
		t.Fatalf("minimized: %+v", got)
	}
	if got := sizedBand(core.PaneSizeStandard, 1, 40, 20); got != (PaneBand{minimum: 3, full: 40, cap: 20}) {
		t.Fatalf("standard: %+v", got)
	}
	if got := sizedBand(core.PaneSizeMaximized, 1, 40, 20); got != (PaneBand{minimum: 3, full: 40, cap: 40}) {
		t.Fatalf("maximized: %+v", got)
	}
}

func TestAllocationReportsTheDynamicStateMinimum(t *testing.T) {
	fixed := func(height int) PaneBand {
		return PaneBand{minimum: height, full: height, cap: height}
	}
	result := allocateCombinedHeights(
		12,
		fixed(4),
		fixed(1),
		fixed(1),
		UpperNeeds{desiredPrompt: 3, sidebarFloor: 0},
		[3]supportPaneSize{
			{SupportPaneSessions, core.PaneSizeMinimized},
			{SupportPaneTargets, core.PaneSizeMinimized},
			{SupportPaneQuota, core.PaneSizeMinimized},
		},
	)
	if result != CombinedAllocation(CombinedAllocationTooSmall{RequiredFrameHeight: 13}) {
		t.Fatalf("allocation = %#v", result)
	}
}

func TestResizingSidebarRelayoutsSupportPanesWithoutResizingTerminal(t *testing.T) {
	for _, side := range []core.SessionsSide{core.SessionsSideLeft, core.SessionsSideRight} {
		dashboard := dashboardWithSession(runningSession())
		dashboard.config.Mut().SessionsSide = side
		required := max(capacityTableWidth(dashboard), quotaPaneWidth(dashboard))
		width := -1
		for candidate := minimumTerminalWidth; candidate <= 480; candidate++ {
			if candidate-sessionsSidebarWidth(candidate, core.PaneSizeMinimized) >= required &&
				candidate-sessionsSidebarWidth(candidate, core.PaneSizeMaximized) < required {
				width = candidate
				break
			}
		}
		if width < 0 {
			t.Fatal("sidebar sizes straddle the support layout threshold")
		}
		for _, size := range []core.PaneSize{core.PaneSizeMaximized, core.PaneSizeMinimized, core.PaneSizeMaximized} {
			dashboard.SetPaneSize(SupportPaneSessions, size)
			combinedDraw(width, 40, func(frame *chat.Frame) { combinedRender(frame, dashboard) })
			areas := *dashboard.paneAreas
			sessions, targets, quota := areas[0], areas[1], areas[2]
			if targets.Min.X != quota.Min.X || targets.Dx() != quota.Dx() || targets.Max.Y != quota.Min.Y {
				t.Fatalf("%v %v: targets %v, quota %v", side, size, targets, quota)
			}
			if size == core.PaneSizeMinimized {
				wantX := 0
				if side == core.SessionsSideLeft {
					wantX = sessions.Max.X
				}
				if targets.Dx() != width-sessions.Dx() || sessions.Max.Y != 39 || targets.Min.X != wantX {
					t.Fatalf("%v minimized: sessions %v, targets %v", side, sessions, targets)
				}
			} else if targets.Dx() != width || targets.Min.Y != sessions.Max.Y {
				t.Fatalf("%v %v: sessions %v, targets %v", side, size, sessions, targets)
			}
		}
	}
}

func renderCombinedGolden(dashboard *DashboardState, width, height int) []string {
	buffer, _ := combinedDraw(width, height, func(frame *chat.Frame) { combinedRender(frame, dashboard) })
	lines := bufferLines(buffer)
	pinSpinnerGlyphs(lines)
	return lines
}

func appendCombinedGolden(output *strings.Builder, label string, width, height int, lines []string) {
	if output.Len() > 0 {
		output.WriteByte('\n')
	}
	fmt.Fprintf(output, "=== %s (%dx%d) ===\n", label, width, height)
	output.WriteString(strings.Join(lines, "\n"))
	output.WriteByte('\n')
}

func combinedAppendPaneGeometry(t *testing.T, output *strings.Builder, dashboard *DashboardState) {
	t.Helper()
	if dashboard.paneAreas == nil {
		t.Fatal("rendered support panes")
	}
	areas := *dashboard.paneAreas
	if dashboard.ViewingPriority() {
		if dashboard.notificationsArea == nil {
			t.Fatal("rendered Priority view")
		}
		fmt.Fprintf(
			output,
			"layout: sessions=%s; priority=%s; targets=%s; quota=%s\n",
			combinedRect(areas[0]), combinedRect(*dashboard.notificationsArea),
			combinedRect(areas[1]), combinedRect(areas[2]),
		)
		return
	}
	transcript, ok := dashboard.focusedTranscriptArea()
	if !ok {
		t.Fatal("rendered transcript")
	}
	prompt, ok := dashboard.focusedPromptArea()
	if !ok {
		t.Fatal("rendered prompt")
	}
	fmt.Fprintf(
		output,
		"layout: sessions=%s; transcript=%s; prompt=%s; targets=%s; quota=%s\n",
		combinedRect(areas[0]), combinedRect(transcript), combinedRect(prompt),
		combinedRect(areas[1]), combinedRect(areas[2]),
	)
}

func pinCombinedGoldenOperationClock(t *testing.T, dashboard *DashboardState) {
	t.Helper()
	operation := dashboard.sessionOperations.Mut().GetMut("session-1")
	if operation == nil {
		t.Fatal("golden session operation")
	}
	operation.startedAtEpochSeconds = ^uint64(0)
}

// combinedFormChat is notifications_pane's test helper form_chat: a warm
// chat whose session holds request as its open form.
func combinedFormChat(session string, request core.ElicitationRequest) *chat.ActiveChat {
	active, _ := formChat(session, request)
	return active
}

func TestGoldenCombinedDashboardRender(t *testing.T) {
	var output strings.Builder
	midsizeSupport := dashboardWithSession(runningSession())
	targets := make([]core.DeploymentCapacityTarget, 0, 12)
	for index := 1; index <= 12; index++ {
		host := fmt.Sprintf("host-%02d", index)
		target := testCapacityTarget()
		target.ID = host
		target.Host = host
		target.Local = false
		targets = append(targets, target)
	}
	midsizeSupport.setDeploymentCapacityTargets(targets)
	config := *midsizeSupport.config.Get()
	config.Profiles = maps.Clone(config.Profiles)
	for index := 1; index <= 12; index++ {
		profile := fmt.Sprintf("claude-%02d", index)
		config.Profiles[profile] = core.NewHarnessProfile(core.HarnessKindClaude, filepath.Join("/profiles", profile))
	}
	midsizeSupport.SetConfig(config)
	serveAttention(midsizeSupport, []string{"session-1"}, core.SessionAttentionNeedsInput)
	questionLines := make([]string, 0, 12)
	for index := 1; index <= 12; index++ {
		questionLines = append(questionLines, fmt.Sprintf("Question line %d", index))
	}
	questionText := strings.Join(questionLines, "\n")
	details := midsizeSupport.sessionDetails.Mut()
	if *details == nil {
		*details = map[string]*SessionDetail{}
	}
	if (*details)["session-1"] == nil {
		(*details)["session-1"] = &SessionDetail{}
	}
	(*details)["session-1"].lastAgentMessage = &questionText
	// The daemon lists the question as an Answer, which takes a Quick reply on
	// the Notifications tab; its text is read from the transcript.
	answerAtMs := testSessionFallbackMs(runningSession(), nil)
	answers := core.NewSnapshotMap[string, wiretypes.NotificationCard]()
	answers.Insert("session-1", wiretypes.NotificationCard{
		SinceMs: answerAtMs,
		Badge:   core.NotificationKindNeedsInput,
		Entries: []core.NotificationStackEntry{{
			CompletedAtMs:    answerAtMs,
			CompletedOrdinal: 1,
			Kind:             core.NotificationKindNeedsInput,
			Message:          core.EntryMessageNone{},
			Relevance:        &core.TurnRelevance{Answer: true},
		}},
	})
	setNotificationCardsForTest(midsizeSupport, &answers)
	cacheNotificationMessage(midsizeSupport, "session-1", 1, questionText)
	for _, pane := range []SupportPane{SupportPaneTargets, SupportPaneQuota} {
		midsizeSupport.SetPaneSize(pane, core.PaneSizeStandard)
	}
	for _, check := range []struct {
		label    string
		height   int
		priority bool
	}{
		{"midsize support panes show nine content rows", 100, false},
		{"a conversation carries the waiting chip", 31, false},
		{"short frame keeps the Priority question and reply controls", 31, true},
	} {
		if check.priority {
			midsizeSupport.ShowPriority()
			midsizeSupport.SetPriorityTab(PriorityTabNotifications)
		}
		lines := renderCombinedGolden(midsizeSupport, 160, check.height)
		appendCombinedGolden(&output, check.label, 160, check.height, lines)
		combinedAppendPaneGeometry(t, &output, midsizeSupport)
	}

	standby := dashboardWithSession(runningSession())
	standby.BeginSessionOperation("session-1", SessionOperationKindResuming, nil)
	pinCombinedGoldenOperationClock(t, standby)
	standby.FocusPrompt()
	lines := renderCombinedGolden(standby, 100, 40)
	appendCombinedGolden(&output, "empty standby composer", 100, 40, lines)
	combinedAppendPaneGeometry(t, &output, standby)

	suspending := dashboardWithSession(runningSession())
	suspending.BeginSessionOperation("session-1", SessionOperationKindSuspending, nil)
	pinCombinedGoldenOperationClock(t, suspending)
	lines = renderCombinedGolden(suspending, 100, 40)
	appendCombinedGolden(&output, "suspending status panel", 100, 40, lines)
	combinedAppendPaneGeometry(t, &output, suspending)

	draft := dashboardWithSession(runningSession())
	draft.BeginSessionOperation("session-1", SessionOperationKindLaunching, nil)
	pinCombinedGoldenOperationClock(t, draft)
	draft.SeedStandbyPrompt("session-1", "a\nb\nc\nd\ne\nf\ng")
	draft.FocusPrompt()
	launchDraft := draft.standbyPrompts["session-1"]
	if launchDraft == nil {
		t.Fatal("launch draft")
	}
	desired := launchDraft.DesiredPromptHeight(100)
	lines = renderCombinedGolden(draft, 100, 40)
	appendCombinedGolden(&output, "wrapped standby draft", 100, 40, lines)
	combinedAppendPaneGeometry(t, &output, draft)
	fmt.Fprintf(&output, "desired prompt height: %d\n", desired)
	draft.FinishSessionOperation("session-1")
	draft.BeginSessionOperation("session-1", SessionOperationKindSuspending, nil)
	pinCombinedGoldenOperationClock(t, draft)
	_, standbyDuringSuspension := draft.standbyPromptSession()
	fmt.Fprintf(&output, "standby prompt during suspension: %t\n", standbyDuringSuspension)

	priority := dashboardWithSession(runningSession())
	priority.SetPaneSize(SupportPaneSessions, core.PaneSizeStandard)
	priority.SetPaneSize(SupportPaneTargets, core.PaneSizeMaximized)
	priority.SetPaneSize(SupportPaneQuota, core.PaneSizeStandard)
	priority.BeginSessionOperation("session-1", SessionOperationKindLaunching, nil)
	pinCombinedGoldenOperationClock(t, priority)
	priority.SeedStandbyPrompt("session-1", "first\nsecond\nthird")
	priority.FocusPrompt()
	lines = renderCombinedGolden(priority, 100, 40)
	appendCombinedGolden(&output, "prompt then maximized then standard pane allocation", 100, 40, lines)
	combinedAppendPaneGeometry(t, &output, priority)
	band := func(full, cap int) PaneBand {
		return PaneBand{minimum: 3, full: full, cap: cap}
	}
	sizes := [3]supportPaneSize{
		{SupportPaneSessions, core.PaneSizeStandard},
		{SupportPaneTargets, core.PaneSizeMaximized},
		{SupportPaneQuota, core.PaneSizeStandard},
	}
	fits, ok := allocateCombinedHeights(40, band(12, 10), band(15, 15), band(8, 8), UpperNeeds{desiredPrompt: 6, sidebarFloor: 0}, sizes).(CombinedAllocationFits)
	if !ok {
		t.Fatal("40 rows should fit")
	}
	heights := CombinedHeights(fits)
	fmt.Fprintf(&output, "layout allocation: prompt=%d; targets=%d; sessions=%d; quota=%d; transcript=%d\n",
		heights.prompt, heights.targets, heights.sessions, heights.quota, heights.transcript)

	for _, side := range []core.SessionsSide{core.SessionsSideLeft, core.SessionsSideRight} {
		for _, size := range []core.PaneSize{core.PaneSizeMinimized, core.PaneSizeStandard, core.PaneSizeMaximized} {
			dashboard := dashboardWithSession(runningSession())
			dashboard.config.Mut().SessionsSide = side
			dashboard.SetPaneSize(SupportPaneSessions, size)
			required := max(capacityTableWidth(dashboard), quotaPaneWidth(dashboard))
			threshold := -1
			for width := minimumTerminalWidth; width <= 480; width++ {
				if width-sessionsSidebarWidth(width, size) >= required {
					threshold = width
					break
				}
			}
			if threshold < 0 {
				t.Fatal("support panes fit in a wide terminal")
			}
			for _, width := range []int{max(threshold-1, minimumTerminalWidth), threshold, 80, 480} {
				lines := renderCombinedGolden(dashboard, width, 40)
				label := fmt.Sprintf("support panes side=%s sessions=%s threshold=%d",
					combinedSessionsSideDebug(side), combinedPaneSizeDebug(size), threshold)
				appendCombinedGolden(&output, label, width, 40, lines)
				combinedAppendPaneGeometry(t, &output, dashboard)
			}
		}
	}

	for _, frameSize := range [][2]int{{70, 25}, {80, 16}, {160, 16}} {
		width, height := frameSize[0], frameSize[1]
		dashboard := dashboardWithSession(runningSession())
		names := map[string]string{}
		for index := range 48 {
			names[fmt.Sprintf("workspace-%d", index)] = fmt.Sprintf("Project %02d", index)
		}
		dashboard.SetWorkspaceNames(names)
		active := "workspace-0"
		dashboard.SetActiveWorkspace(&active)
		lines := renderCombinedGolden(dashboard, width, height)
		if dashboard.workspacePaneArea == nil || dashboard.paneAreas == nil {
			t.Fatal("workspaces and support panes fit")
		}
		workspace := *dashboard.workspacePaneArea
		areas := *dashboard.paneAreas
		sessions, targets := areas[0], areas[1]
		if workspace.Dy() < paneMinimum || sessions.Dy() < paneMinimum || workspace.Max.Y != sessions.Min.Y {
			t.Fatalf("%dx%d: workspace %v, sessions %v", width, height, workspace, sessions)
		}
		if width == minimumTerminalWidth && targets.Dx() != width {
			t.Fatal("exercise support panes below the sidebar")
		}
		if width >= minimumTerminalWidth && targets.Dx() == width && sessions.Max.Y != targets.Min.Y {
			t.Fatalf("%dx%d: sessions %v, targets %v", width, height, sessions, targets)
		}
		if _, ok := dashboard.workspaceScrollbar.Geometry(); !ok {
			t.Fatalf("%dx%d: no workspace scrollbar", width, height)
		}
		// Hard-won: 1b13e4a69: workspace rows overflowed the allocated sidebar band on short terminals.
		appendCombinedGolden(&output, "short terminal scrolls workspaces within its sidebar band", width, height, lines)
		combinedAppendPaneGeometry(t, &output, dashboard)
	}

	session := runningSession()
	session.ACPSessionTitle = nil
	checkout := "/actual/checkout"
	session.ProjectDirectory = &checkout
	sessionID := session.ID
	goDashboard := dashboardWithSession(session)
	workspaceID := core.DefaultWorkspaceID
	bundle := "hel"
	createWorktree := false
	mode := GoMode{
		WorkspaceID:   &workspaceID,
		LastSessionID: nil,
		Directory:     "/projects/current",
		SaveAsDefault: false,
		Simple:        false,
		Recipe: &core.GoRecipe{
			ProfileID:             "codex-1",
			TargetID:              "podman",
			BundleID:              &bundle,
			ProjectDirectory:      nil,
			CreateManagedWorktree: &createWorktree,
			Subagents:             &core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir},
			AdditionalMounts:      nil,
			ResourceAllocation:    nil,
		},
	}
	var startup *core.SessionRecord
	for _, record := range goDashboard.state.Get().Sessions.All() {
		copied := *record
		startup = &copied
		break
	}
	goDashboard.BeginGo(mode, false, startup)
	goDashboard.SetGoContext(sessionID, client.DaemonResult[wiretypes.DaemonPair[string, string]]{
		Ok: wiretypes.DaemonPair[string, string]{First: "/actual/checkout", Second: "feature-x"},
	})
	buffer, _ := combinedDraw(140, 45, func(frame *chat.Frame) { combinedRender(frame, goDashboard) })
	lines = bufferLines(buffer)
	appendCombinedGolden(&output, "selected checkout and branch", 140, 45, lines)
	newRow := slices.IndexFunc(lines, func(line string) bool { return strings.Contains(line, " New ") })
	if newRow < 0 {
		t.Fatal("New action in workspace banner")
	}
	column := cellColumn(lines[newRow], " New ") + 1
	goDashboard.HandleMouse(mouseAt(tea.MouseClickMsg{Button: tea.MouseLeft}, uv.Pos(column, newRow)))
	action := goDashboard.HandleMouse(mouseAt(tea.MouseReleaseMsg{Button: tea.MouseLeft}, uv.Pos(column, newRow)))
	fmt.Fprintf(&output, "action: %s\n", combinedActionDebug(action))

	failedSession := runningSession()
	failedSession.State = core.SessionStateDestroying
	failure := "Podman exited before the workspace was removed"
	failedSession.LastError = &failure
	failedSessionID := failedSession.ID
	failed := dashboardWithSession(failedSession)
	var attention core.SnapshotMap[string, core.SessionAttention]
	attention.Insert(failedSessionID, core.SessionAttentionFailed)
	failed.SetSessionAttention(attention)
	projectTestPriority(failed)
	// The shared fixture resets updated_at, so pin the clock after building
	// the dashboard.
	state := failed.state.Mut()
	record := state.Sessions.GetMut(failedSessionID)
	if record == nil {
		t.Fatal("failed destroy session remains in the dashboard")
	}
	record.UpdatedAt = "2099-01-01T00:00:00Z"
	lines = renderCombinedGolden(failed, 100, 40)
	appendCombinedGolden(&output, "failed destroy transition and recovery guidance", 100, 40, lines)

	inline := dashboardWithSession(runningSession())
	serveAttention(inline, []string{"session-1"}, core.SessionAttentionNeedsInput)
	request := question("session-1")
	request.Fields[0].Title = "Which deployment path should be used?"
	description := "Keep the question visible on short terminals."
	request.Fields[0].Description = &description
	inlineDetails := *inline.sessionDetails.Mut()
	inlineDetails["session-1"].pendingElicitations = []core.ElicitationRequest{request}
	serveFormCard(inline, "session-1", nil, &request)
	zero := uint64(0)
	(*inline.sessionDetails.Mut())["session-1"].lastActivityAtMs = &zero
	inline.ShowPriority()
	inline.notifications.priority.current().reveal = true
	inline.focus = FocusNotifications
	for _, check := range []struct {
		label string
		err   *string
	}{
		{"notification form attaches in the background", nil},
		{"notification form attachment fails visibly", func() *string { text := "Worker unavailable"; return &text }()},
	} {
		inline.SetNotificationFormError("session-1", check.err)
		lines := renderCombinedGolden(inline, 120, 44)
		appendCombinedGolden(&output, check.label, 120, 44, lines)
		// Hard-won: b817d9202: compact loading/error cards reserved a hidden reply row and lost their status.
		buffer, _ := combinedDraw(120, 8, func(frame *chat.Frame) {
			renderPriority(frame, frame.Area(), inline, map[string]*chat.ActiveChat{})
		})
		lines = bufferLines(buffer)
		want := "Loading form"
		if check.err != nil {
			want = "Could not load form"
		}
		if !slices.ContainsFunc(lines, func(line string) bool { return strings.Contains(line, want) }) {
			t.Fatalf("%q missing from %#v", want, lines)
		}
		appendCombinedGolden(&output, "compact form attachment status", 120, 8, lines)
	}
	inline.SetNotificationFormError("session-1", nil)
	chats := map[string]*chat.ActiveChat{"session-1": combinedFormChat("session-1", request)}
	drawInline := func(height int) []string {
		var buffer *uv.Buffer
		withNoColorOverrideForTest(true, func() []string {
			buffer, _ = combinedDraw(120, height, func(frame *chat.Frame) {
				renderCombinedForTest(frame, inline, chats, map[PaneId]string{}, false)
			})
			return nil
		})
		lines := bufferLines(buffer)
		pinSpinnerGlyphs(lines)
		return lines
	}
	lines = drawInline(44)
	appendCombinedGolden(&output, "notification and conversation share an inline form", 120, 44, lines)

	// Hard-won: 1f62bc101: a dismissal failure was hidden when the form replaced the card text.
	var cards core.SnapshotMap[string, wiretypes.NotificationCard]
	cards.Insert("session-1", wiretypes.NotificationCard{
		SinceMs: 1,
		Badge:   core.NotificationKindNeedsInput,
		Entries: []core.NotificationStackEntry{{
			CompletedAtMs:    1,
			CompletedOrdinal: 1,
			Kind:             core.NotificationKindImportant,
			Message:          core.EntryMessageNone{},
		}},
		Dismissal: core.NotificationDismissalStack{Revision: 1},
		Holder:    nil,
		Form: &wiretypes.CardForm{
			Source:     wiretypes.CardFormSourceElicitation,
			RaisedAtMs: 2,
			RequestID:  request.ID,
			Message:    "Choose a path",
		},
	})
	setNotificationCardsForTest(inline, &cards)
	requireDashboardAction(t, inline.notificationAction(CommandIdNotificationClear), DashboardActionNone{})
	// A legacy dismissal may still be in flight across an upgrade.
	target := core.NotificationDismissalStack{Revision: 1}
	inline.submitNotificationTarget("session-1", target)
	inline.NotificationDismissalFinished("session-1", target, 0, fmt.Errorf("permission denied"))
	buffer, _ = combinedDraw(120, 44, func(frame *chat.Frame) {
		renderCombinedForTest(frame, inline, chats, map[PaneId]string{}, false)
	})
	lines = bufferLines(buffer)
	pinSpinnerGlyphs(lines)
	for _, want := range []string{"Could not clear: permission denied", "Which deployment path should be used?"} {
		if !slices.ContainsFunc(lines, func(line string) bool { return strings.Contains(line, want) }) {
			t.Fatalf("%q missing from %#v", want, lines)
		}
	}
	appendCombinedGolden(&output, "inline form keeps dismissal failure visible", 120, 44, lines)
	serveFormCard(inline, "session-1", nil, &request)
	clear(inline.notifications.errors)
	inline.notices.ClearAny()

	for _, height := range []int{21, 25, 31, 39} {
		lines := drawInline(height)
		card := *inline.notificationsArea
		if !slices.ContainsFunc(lines[card.Min.Y:card.Max.Y], func(line string) bool {
			return strings.Contains(line, "Which deployment path should be used?")
		}) {
			t.Fatalf("height %d: question missing from the card", height)
		}
		// Hard-won: 4c23909e0: attaching a form replaced an otherwise usable short dashboard with the resize screen.
		if !slices.ContainsFunc(lines, func(line string) bool { return strings.Contains(line, "Workspaces") }) {
			t.Fatalf("height %d: the dashboard was replaced: %#v", height, lines)
		}
		label := "short priority form keeps the dashboard usable"
		if height >= 31 {
			label = "standard priority form keeps its question readable"
		}
		appendCombinedGolden(&output, label, 120, height, lines)
	}

	core.AssertGolden(t, "testdata", "combined-dashboard-render", output.String())
}

// combinedSessionsSideDebug is Rust's Debug of a SessionsSide.
func combinedSessionsSideDebug(side core.SessionsSide) string {
	if side == core.SessionsSideRight {
		return "Right"
	}
	return "Left"
}

// combinedPaneSizeDebug is Rust's Debug of a PaneSize.
func combinedPaneSizeDebug(size core.PaneSize) string {
	switch size {
	case core.PaneSizeMinimized:
		return "Minimized"
	case core.PaneSizeMaximized:
		return "Maximized"
	default:
		return "Standard"
	}
}

// combinedOptionStringDebug is Rust's Debug of an Option<String>.
func combinedOptionStringDebug(value *string) string {
	if value == nil {
		return "None"
	}
	return "Some(" + core.RustDebugString(*value) + ")"
}
