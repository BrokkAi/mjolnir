// Port of mj-chat/src/chat/elicitation/tests.rs.

package chat

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func elText(value string) *string { return &value }

func elTextKind() core.ElicitationFieldKindText { return core.ElicitationFieldKindText{} }

func elRequest(kind core.ElicitationFieldKind, required bool) core.ElicitationRequest {
	return core.ElicitationRequest{
		ID:      "ask-1",
		Message: "Choose an architecture",
		Fields: []core.ElicitationField{{
			ID:       "question_0",
			Title:    "Architecture",
			Required: required,
			Kind:     kind,
		}},
	}
}

func elPairedRequest(questionCount int, multiSelect bool) core.ElicitationRequest {
	var fields []core.ElicitationField
	for index := range questionCount {
		id := fmt.Sprintf("question_%d", index)
		options := []core.ElicitationOption{
			{Value: "alpha", Title: "Alpha", Description: elText("Choose alpha")},
			{Value: "beta", Title: "Beta", Description: elText("Choose beta")},
		}
		var kind core.ElicitationFieldKind = core.ElicitationFieldKindSingleSelect{Options: options}
		if multiSelect {
			kind = core.ElicitationFieldKindMultiSelect{Options: options, Default: []string{}}
		}
		fields = append(fields, core.ElicitationField{
			ID:          id,
			Title:       fmt.Sprintf("Question %d", index+1),
			Description: elText(fmt.Sprintf("Prompt %d", index+1)),
			Kind:        kind,
		})
		fields = append(fields, core.ElicitationField{
			ID:              id + "__other",
			Title:           "Other",
			Description:     elText("Type your own answer instead of choosing an option above."),
			CustomAnswerFor: elText(id),
			Kind:            elTextKind(),
		})
	}
	return core.ElicitationRequest{ID: "ask-paired", Message: "Input requested", Fields: fields}
}

// elKey presses code with modifiers, carrying a character's text as a
// terminal reports it (Rust's test-only ElicitationDialog::handle_key).
func elKey(dialog *elicitationDialog, code rune, modifiers tea.KeyMod) *core.ElicitationResponse {
	press := tea.KeyPressMsg{Code: code, Mod: modifiers}
	if isCharacterKey(code) && unicode.IsPrint(code) && modifiers&^tea.ModShift == 0 {
		press.Text = string(code)
	}
	return dialog.handleKeyEvent(press)
}

// elBackTab is crossterm's KeyCode::BackTab with Shift.
func elBackTab(dialog *elicitationDialog) *core.ElicitationResponse {
	return elKey(dialog, tea.KeyTab, tea.ModShift)
}

func elRendered(dialog *elicitationDialog) string {
	surfaces := NewFrameSurfaces()
	return elRenderedWithSurfaces(dialog, &surfaces)
}

func elRenderedInPane(dialog *elicitationDialog, width, height int) *uv.Buffer {
	buffer := uv.NewBuffer(width, height)
	frame := NewFrame(buffer)
	surfaces := NewFrameSurfaces()
	renderElicitationIn(frame, dialog, &surfaces, frame.Area(), true)
	return buffer
}

// elCellSymbol is ratatui's Cell::symbol: a wide glyph's continuation cell
// reads as the blank ratatui resets it to.
func elCellSymbol(buffer *uv.Buffer, x, y int) string {
	cell := buffer.CellAt(x, y)
	if cell == nil || cell.Content == "" {
		return " "
	}
	return cell.Content
}

func elBufferRow(buffer *uv.Buffer, row, start, end int) string {
	var text strings.Builder
	for column := start; column < end; column++ {
		text.WriteString(elCellSymbol(buffer, column, row))
	}
	return text.String()
}

func elBufferText(buffer *uv.Buffer) string {
	return strings.Join(BufferLines(buffer), "\n")
}

func elRenderedWithSurfaces(dialog *elicitationDialog, surfaces *FrameSurfaces) string {
	buffer := uv.NewBuffer(100, 30)
	frame := NewFrame(buffer)
	renderElicitationIn(frame, dialog, surfaces, frame.Area(), true)
	rows := make([]string, buffer.Height())
	for y := range rows {
		rows[y] = elBufferRow(buffer, y, 0, buffer.Width())
	}
	return strings.Join(rows, "\n")
}

// elFind is the screen column where label starts in row text: Rust's
// `line[..line.find(label)].chars().count()`.
func elFind(line, label string) (int, bool) {
	byteOffset := strings.Index(line, label)
	if byteOffset < 0 {
		return 0, false
	}
	return utf8.RuneCountInString(line[:byteOffset]), true
}

func elPlanReview(lineCount int) *elicitationDialog {
	lines := make([]string, lineCount)
	for line := range lines {
		lines[line] = fmt.Sprintf("plan-line-%02d", line)
	}
	return elPlanReviewMessage(strings.Join(lines, "\n"))
}

func elPlanReviewMessage(message string) *elicitationDialog {
	request := elRequest(core.ElicitationFieldKindSingleSelect{
		Options: []core.ElicitationOption{
			{Value: "implement", Title: "Implement", Description: elText("Approve and continue")},
			{Value: "revise", Title: "Revise"},
		},
		Default: elText("implement"),
	}, true)
	request.ID = "plan-review-test"
	request.Title = elText("Plan review")
	request.Fields = append(request.Fields, core.ElicitationField{
		ID:                 "feedback",
		Title:              "Revision feedback",
		Description:        elText("Describe what the agent should change"),
		CustomAnswerFor:    elText("question_0"),
		CustomAnswerOption: elText("revise"),
		Kind:               elTextKind(),
	})
	request.Message = message
	return newElicitationDialog(request)
}

// elMessagePane is the pane a plan-review dialog registered on its last
// frame.
func elMessagePane(t *testing.T, dialog *elicitationDialog) SurfaceFrame {
	t.Helper()
	surfaces := NewFrameSurfaces()
	elRenderedWithSurfaces(dialog, &surfaces)
	pane := surfaces.Surface(SurfaceIdElicitationMessage{})
	if pane == nil {
		t.Fatal("the message pane is registered")
	}
	return *pane
}

func elRange(start, end [2]int) SelectionRange {
	return SelectionRange{Start: NewContentPos(start[0], start[1]), End: NewContentPos(end[0], end[1])}
}

func elAccept(content map[string]core.ElicitationValue) *core.ElicitationResponse {
	return &core.ElicitationResponse{Action: core.ElicitationResponseAccept, Content: content}
}

// elAssertResponse compares two optional responses as Rust's PartialEq does.
func elAssertResponse(t *testing.T, got, want *core.ElicitationResponse) {
	t.Helper()
	if (got == nil) != (want == nil) || (got != nil && !got.Equal(*want)) {
		t.Fatalf("response = %s, want %s", elOptionResponseDebug(got), elOptionResponseDebug(want))
	}
}

// elValueDebug is Rust's Debug of an ElicitationValue.
func elValueDebug(value core.ElicitationValue) string {
	switch value := value.(type) {
	case core.ElicitationValueString:
		return "String(" + core.RustDebugString(string(value)) + ")"
	case core.ElicitationValueStringArray:
		items := make([]string, len(value))
		for i, item := range value {
			items[i] = core.RustDebugString(item)
		}
		return "StringArray([" + strings.Join(items, ", ") + "])"
	case core.ElicitationValueInteger:
		return fmt.Sprintf("Integer(%d)", int64(value))
	case core.ElicitationValueNumber:
		text := strconv.FormatFloat(float64(value), 'f', -1, 64)
		if !strings.ContainsAny(text, ".eE") {
			text += ".0"
		}
		return "Number(" + text + ")"
	case core.ElicitationValueBoolean:
		return fmt.Sprintf("Boolean(%t)", bool(value))
	}
	return fmt.Sprintf("%v", value)
}

// elContentDebug is Rust's Debug of a BTreeMap<String, ElicitationValue>.
func elContentDebug(content map[string]core.ElicitationValue) string {
	keys := slices.Sorted(maps.Keys(content))
	entries := make([]string, len(keys))
	for i, key := range keys {
		entries[i] = core.RustDebugString(key) + ": " + elValueDebug(content[key])
	}
	return "{" + strings.Join(entries, ", ") + "}"
}

// elResponseDebug is Rust's Debug of an ElicitationResponse.
func elResponseDebug(response core.ElicitationResponse) string {
	switch response.Action {
	case core.ElicitationResponseAccept:
		return "Accept { content: " + elContentDebug(response.Content) + " }"
	case core.ElicitationResponseDecline:
		return "Decline"
	case core.ElicitationResponseCancel:
		return "Cancel"
	}
	panic(fmt.Sprintf("unclassified ElicitationResponse %v", response.Action))
}

func elOptionResponseDebug(response *core.ElicitationResponse) string {
	if response == nil {
		return "None"
	}
	return "Some(" + elResponseDebug(*response) + ")"
}

func elResultResponseDebug(response core.ElicitationResponse, err error) string {
	if err != nil {
		return "Err(" + core.RustDebugString(err.Error()) + ")"
	}
	return "Ok(" + elResponseDebug(response) + ")"
}

func elResultContentDebug(content map[string]core.ElicitationValue, err error) string {
	if err != nil {
		return "Err(" + core.RustDebugString(err.Error()) + ")"
	}
	return "Ok(" + elContentDebug(content) + ")"
}

func elOptionIntDebug(value *int) string {
	if value == nil {
		return "None"
	}
	return fmt.Sprintf("Some(%d)", *value)
}

// elTextInputDebug is Rust's derived Debug of TextInput.
func elTextInputDebug(input *TextInput) string {
	filter := map[InputFilter]string{InputFilterAny: "Any"}[input.filter]
	if filter == "" {
		filter = fmt.Sprintf("%d", int(input.filter))
	}
	history := "None"
	if input.history != nil {
		entries := make([]string, len(input.history.entries))
		for i, entry := range input.history.entries {
			entries[i] = core.RustDebugString(entry)
		}
		history = fmt.Sprintf("Some(InputHistory { entries: [%s], index: %s, draft: %s })",
			strings.Join(entries, ", "), elOptionIntDebug(input.history.index), core.RustDebugString(input.history.draft))
	}
	return fmt.Sprintf("TextInput { value: %s, cursor: %d, kill_buffer: %s, chain_kill: %t, max_chars: %s, filter: %s, multiline: %t, preferred_column: %s, history: %s }",
		core.RustDebugString(input.value), input.cursor, core.RustDebugString(input.killBuffer), input.chainKill,
		elOptionIntDebug(input.maxChars), filter, input.multiline, elOptionIntDebug(input.preferredColumn), history)
}

// elFieldValueDebug is Rust's derived Debug of FieldValue.
func elFieldValueDebug(value fieldValue) string {
	switch value := value.(type) {
	case *fieldValueText:
		return "Text(" + elTextInputDebug(&value.Input) + ")"
	case *fieldValueSingle:
		return "Single(" + elOptionIntDebug(value.Selected) + ")"
	case *fieldValueMulti:
		items := make([]string, len(value.Selected))
		for i, item := range value.Selected {
			items[i] = strconv.Itoa(item)
		}
		return "Multi({" + strings.Join(items, ", ") + "})"
	case *fieldValueBoolean:
		return fmt.Sprintf("Boolean(%t)", value.Value)
	}
	return "?"
}

func elFieldValuesDebug(values []fieldValue) string {
	items := make([]string, len(values))
	for i, value := range values {
		items[i] = elFieldValueDebug(value)
	}
	return "[" + strings.Join(items, ", ") + "]"
}

func elFixture(t *testing.T, name string) map[string]any {
	t.Helper()
	data, err := os.ReadFile("testdata/chat/elicitation/" + name)
	if err != nil {
		t.Fatal(err)
	}
	var params map[string]any
	if err := json.Unmarshal(data, &params); err != nil {
		t.Fatal(err)
	}
	return params
}

// elFromParams builds a request from ACP params, as serde_json::Value hands
// them over: object keys in sorted order.
func elFromParams(t *testing.T, id string, params any) core.ElicitationRequest {
	t.Helper()
	data, err := json.Marshal(params)
	if err != nil {
		t.Fatal(err)
	}
	request, err := core.ElicitationRequestFromACPParams(id, data)
	if err != nil {
		t.Fatal(err)
	}
	return request
}

// elPath walks nested JSON objects and arrays by key or index.
func elPath(value any, path ...any) any {
	for _, step := range path {
		switch step := step.(type) {
		case string:
			value = value.(map[string]any)[step]
		case int:
			value = value.([]any)[step]
		}
	}
	return value
}

func TestAnUpgradePreservesUnsubmittedFormAnswers(t *testing.T) {
	request := elRequest(elTextKind(), true)
	dialog := newElicitationDialog(request)
	text := strings.Repeat("Keep this answer 🦀 ", 8_000)
	dialog.paste(text)
	encoded, err := json.Marshal(dialog.draft())
	if err != nil {
		t.Fatal(err)
	}
	if len(encoded) <= 64*1024 {
		t.Fatalf("draft is only %d bytes", len(encoded))
	}
	var draft ElicitationDraft
	if err := json.Unmarshal(encoded, &draft); err != nil {
		t.Fatal(err)
	}
	restored := elicitationDialogFromDraft(request, draft)
	if restored == nil {
		t.Fatal("the draft does not restore")
	}
	restored.focusControl(1)
	elAssertResponse(t, elKey(restored, tea.KeyEnter, 0),
		elAccept(map[string]core.ElicitationValue{"question_0": core.ElicitationValueString(text)}))
}

func TestPaneResizePreservesTheVisibleWordInsideAnIndentedParagraph(t *testing.T) {
	for _, c := range []struct {
		indent             string
		oldWidth, newWidth int
	}{
		{"", 42, 62},
		{strings.Repeat(" ", 13), 33, 57},
		{strings.Repeat(" ", 23), 57, 37},
		{strings.Repeat(" ", 80), 42, 62},
	} {
		words := make([]string, 200)
		for n := range words {
			words[n] = fmt.Sprintf("word%03d", n)
		}
		dialog := elPlanReviewMessage(c.indent + strings.Join(words, " "))
		elRenderedInPane(dialog, c.oldWidth, 18)
		dialog.scrollMessage(8)
		before := elRenderedInPane(dialog, c.oldWidth, 18)
		area := *dialog.view.messageArea
		beforeRow := elBufferRow(before, area.Min.Y, area.Min.X, area.Max.X)
		fields := strings.Fields(beforeRow)
		if len(fields) == 0 {
			t.Fatalf("no visible word in %q", beforeRow)
		}
		anchor := fields[0]
		after := elRenderedInPane(dialog, c.newWidth, 18)
		area = *dialog.view.messageArea
		afterRow := elBufferRow(after, area.Min.Y, area.Min.X, area.Max.X)
		if !strings.Contains(afterRow, anchor) {
			t.Fatalf("anchor %q disappeared from top row %q, indent length %d", anchor, afterRow, len(c.indent))
		}
	}

	words := make([]string, 400)
	for index := range words {
		words[index] = fmt.Sprintf("word-%03d", index)
	}
	dialog := elPlanReviewMessage(strings.Join(words, " "))
	elRenderedInPane(dialog, 42, 18)
	dialog.scrollMessage(8)
	if dialog.view.messageAnchor == nil {
		t.Fatal("scroll anchor")
	}
	anchor := *dialog.view.messageAnchor
	for _, width := range []int{34, 62, 42} {
		elRenderedInPane(dialog, width, 18)
		if dialog.view.messageAnchor == nil || *dialog.view.messageAnchor != anchor {
			t.Fatalf("anchor moved to %v at width %d, want %v", dialog.view.messageAnchor, width, anchor)
		}
	}

	var boundary strings.Builder
	for n := range 400 {
		fmt.Fprintf(&boundary, "w%04d", n)
	}
	dialog = elPlanReviewMessage(boundary.String())
	elRenderedInPane(dialog, 42, 18)
	dialog.scrollMessage(8)
	before := elRenderedInPane(dialog, 42, 18)
	area := *dialog.view.messageArea
	beforeRow := elBufferRow(before, area.Min.Y, area.Min.X, area.Max.X)
	after := elRenderedInPane(dialog, 34, 18)
	area = *dialog.view.messageArea
	afterRow := elBufferRow(after, area.Min.Y, area.Min.X, area.Max.X)
	if !strings.HasPrefix(afterRow, beforeRow[:8]) {
		t.Fatalf("reading position moved from %q to %q", beforeRow, afterRow)
	}
}

func TestSixRowPlanPaneKeepsTextAndPageDownActionable(t *testing.T) {
	words := make([]string, 80)
	for index := range words {
		words[index] = fmt.Sprintf("plan-%03d", index)
	}
	dialog := elPlanReviewMessage(strings.Join(words, " "))
	screen := func(buffer *uv.Buffer) string {
		rows := make([]string, 6)
		for row := range rows {
			rows[row] = elBufferRow(buffer, row, 0, 60)
		}
		return strings.Join(rows, "\n")
	}
	beforeText := screen(elRenderedInPane(dialog, 60, 6))
	for _, want := range []string{"plan-000", "Confirm option 1", "PgUp/PgDn"} {
		if !strings.Contains(beforeText, want) {
			t.Fatalf("%q is hidden: %s", want, beforeText)
		}
	}
	elKey(dialog, tea.KeyPgDown, 0)
	afterText := screen(elRenderedInPane(dialog, 60, 6))
	if strings.Contains(afterText, "plan-000") {
		t.Fatalf("PageDown did not scroll: %s", afterText)
	}
	if !strings.Contains(afterText, "plan-") {
		t.Fatalf("scrolled plan text is hidden: %s", afterText)
	}
}

func TestPlanReviewPreservesContentOutsideScopedBounds(t *testing.T) {
	const width, height = 100, 30
	dialog := elPlanReview(20)
	questionBounds := uv.Rect(10, 5, 80, 20)
	buffer := uv.NewBuffer(width, height)
	frame := NewFrame(buffer)
	background := make([]Line, height)
	for i := range background {
		background[i] = RawLine(strings.Repeat("X", width))
	}
	frame.RenderWidget(NewParagraph(TextFrom(background...)), frame.Area())
	surfaces := NewFrameSurfaces()
	renderElicitationIn(frame, dialog, &surfaces, questionBounds, true)
	for y := range height {
		for x := range width {
			if !uv.Pos(x, y).In(questionBounds) && elCellSymbol(buffer, x, y) != "X" {
				t.Fatalf("scoped question changed content outside (%d, %d)", x, y)
			}
		}
	}
	if got := elCellSymbol(buffer, questionBounds.Min.X, questionBounds.Min.Y); got != "╭" {
		t.Fatalf("top-left corner = %q", got)
	}
	if got := elCellSymbol(buffer, questionBounds.Max.X-1, questionBounds.Min.Y); got != "╮" {
		t.Fatalf("top-right corner = %q", got)
	}
}

// The point of the feature: a range over whole logical lines comes back as
// the plan wrote them, without the newlines word wrap introduced, even
// though most of those rows were scrolled out of the pane.
func TestCopyingAPlanRangePastTheViewportReturnsTheUnwrappedSourceLines(t *testing.T) {
	paragraph := "This step is long enough that the plan pane wraps it over several rows, which is exactly the fugliness copying is meant to undo."
	steps := make([]string, 12)
	for step := range steps {
		steps[step] = fmt.Sprintf("Step %d: %s", step, paragraph)
	}
	message := strings.Join(steps, "\n\n")
	dialog := elPlanReviewMessage(message)
	pane := elMessagePane(t, dialog)
	if pane.TotalRows <= pane.Rect.Dy() {
		t.Fatal("the fixture has to outgrow the pane")
	}
	selection := elRange([2]int{0, 0}, [2]int{pane.TotalRows - 1, pane.Rect.Dx() - 1})
	if got := dialog.selectionText(&selection, pane.Rect.Dx()); got != message {
		t.Fatalf("copied %q", got)
	}
}

func TestPartialFirstAndLastPlanLinesAreCutAtTheSelectedColumns(t *testing.T) {
	dialog := elPlanReviewMessage("alpha beta gamma\n世界 wide row\nomega")
	// At this width the pane draws "alpha beta" / "gamma" / "世界 wide" /
	// "row" / "omega"; the wide graphemes take two cells each.
	selection := elRange([2]int{0, 6}, [2]int{3, 2})
	if got := dialog.selectionText(&selection, 10); got != "beta gamma\n世界 wide row" {
		t.Fatalf("copied %q", got)
	}
}

func TestARangeInsideOneWrappedLineRejoinsTheRowsWordWrapSplit(t *testing.T) {
	dialog := elPlanReviewMessage("alpha beta gamma\n世界 wide row\nomega")
	selection := elRange([2]int{0, 6}, [2]int{1, 2})
	if got := dialog.selectionText(&selection, 10); got != "beta gam" {
		t.Fatalf("copied %q", got)
	}
}

func TestMouseWheelScrollsThePlanWithoutMovingTheDecision(t *testing.T) {
	dialog := elPlanReview(80)
	elRendered(dialog)
	area := *dialog.view.messageArea
	dialog.handleMouse(tea.MouseWheelMsg{X: area.Min.X, Y: area.Min.Y, Button: tea.MouseWheelDown})
	if dialog.view.messageScroll != 3 {
		t.Fatalf("message scroll = %d", dialog.view.messageScroll)
	}
	if dialog.focusIndex() != 0 {
		t.Fatalf("focus index = %d", dialog.focusIndex())
	}
	if !strings.Contains(elRendered(dialog), "plan-line-03") {
		t.Fatal("the scrolled plan is not drawn")
	}
}

func TestLeavingReviseKeepsItsDraftOutOfTheAnswer(t *testing.T) {
	dialog := elPlanReview(4)
	elKey(dialog, tea.KeyDown, 0)
	dialog.paste("stale revision")
	elKey(dialog, tea.KeyUp, 0)
	elKey(dialog, '1', tea.ModAlt)
	elAssertResponse(t, elKey(dialog, tea.KeyEnter, 0),
		elAccept(map[string]core.ElicitationValue{"question_0": core.ElicitationValueString("implement")}))
}

func elAppendGoldenState(output *strings.Builder, label string, buffer *uv.Buffer, details []string) {
	if output.Len() > 0 {
		output.WriteByte('\n')
	}
	fmt.Fprintf(output, "=== %s (%dx%d) ===\n", label, buffer.Width(), buffer.Height())
	output.WriteString(elBufferText(buffer))
	output.WriteByte('\n')
	for _, detail := range details {
		output.WriteString(detail + "\n")
	}
}

// Hard-won: #1265: async Codex questions must expose both suggested and custom answers.
// Hard-won: #1312: Claude's Other dropped the picks beside it and a required Codex question's own field.
func TestGoldenElicitationDialog(t *testing.T) {
	var output strings.Builder

	// Recorded ACP form from the Codex bridge's async-user-input regression.
	billing := newElicitationDialog(elFromParams(t, "async-billing-question", elFixture(t, "codex-async-user-input.json")))
	elAppendGoldenState(&output, "Codex async question with a suggested answer", elRenderedInPane(billing, 100, 20), nil)
	elKey(billing, tea.KeyDown, 0)
	elKey(billing, tea.KeyDown, 0)
	billing.paste("Use a third AWS billing account")
	elAppendGoldenState(&output, "Codex async question with a custom answer", elRenderedInPane(billing, 100, 20), nil)
	elKey(billing, tea.KeyEnter, 0)
	elKey(billing, tea.KeyDown, 0)
	elKey(billing, '2', tea.ModAlt)
	elKey(billing, tea.KeyEnter, 0)
	billing.paste("BedrockCI")
	answer := elKey(billing, tea.KeyEnter, 0)
	if answer == nil {
		t.Fatal("the last answer submits the form")
	}
	harness, harnessErr := billing.req.HarnessResponse(*answer)
	elAppendGoldenState(&output, "Codex answers as submitted and as the harness receives them",
		elRenderedInPane(billing, 100, 20), []string{
			"submitted: " + elResponseDebug(*answer),
			"harness: " + elResultResponseDebug(harness, harnessErr),
		})

	// Recorded ACP form from claude-agent-acp 0.90.0 for an Air client
	// (askUserQuestionsToCreateRequest): a single-select and a multi-select
	// question, each with its "Other" companion.
	claude := newElicitationDialog(elFromParams(t, "claude-questions", elFixture(t, "claude-ask-user-question.json")))
	elAppendGoldenState(&output, "Claude question starts with no option picked", elRenderedInPane(claude, 100, 20), nil)
	// Arrows to the text box under the choices pass Memcached without picking it.
	elKey(claude, tea.KeyDown, 0)
	elKey(claude, tea.KeyDown, 0)
	claude.paste("Keep TTLs short")
	elAppendGoldenState(&output, "Claude pick kept while writing Other", elRenderedInPane(claude, 100, 20), nil)
	elKey(claude, tea.KeyEnter, 0)
	elKey(claude, ' ', 0)
	elKey(claude, tea.KeyDown, 0)
	elKey(claude, ' ', 0)
	elKey(claude, tea.KeyEnd, 0)
	claude.paste("freebsd")
	elAppendGoldenState(&output, "Claude multi-select picks with Other text", elRenderedInPane(claude, 100, 20), nil)
	answer = elKey(claude, tea.KeyEnter, 0)
	if answer == nil {
		t.Fatal("the last answer submits the form")
	}
	harness, harnessErr = claude.req.HarnessResponse(*answer)
	elAppendGoldenState(&output, "Claude answers as submitted and as the harness receives them",
		elRenderedInPane(claude, 100, 20), []string{
			"submitted: " + elResponseDebug(*answer),
			"harness: " + elResultResponseDebug(harness, harnessErr),
		})
	// Pick Redis explicitly, then type Other while the pick remains available.
	own := newElicitationDialog(claude.req)
	elKey(own, ' ', 0)
	elKey(own, tea.KeyDown, 0)
	elKey(own, tea.KeyDown, 0)
	for _, character := range "Valkey" {
		elKey(own, character, 0)
	}
	buffer := elRenderedInPane(own, 100, 20)
	elKey(own, tea.KeyEnter, 0)
	elKey(own, tea.KeyEnter, 0)
	if !own.confirmingUnanswered {
		t.Fatal("the targets question is unanswered")
	}
	answer = elClickQuestionButton(t, own, "Confirm")
	if answer == nil {
		t.Fatal("submitting with an unanswered question still answers")
	}
	elAppendGoldenState(&output, "Claude explicit pick stays while arrows go to Other",
		buffer, []string{"submitted: " + elResponseDebug(*answer)})

	// A click or Space toggles an option: it picks it, replacing any other
	// pick, and takes back the option already picked. A mouse-only answer
	// can therefore still end with nothing picked.
	pageAnswer := func(dialog *elicitationDialog) string {
		return elResultContentDebug(dialog.questionContent(0))
	}
	// Clicks on a fixed clock, each well past the double-click interval.
	start := time.Now()
	later := func(clicks int) time.Time { return start.Add(DoubleClickInterval * 3 * time.Duration(clicks)) }
	toggles := newElicitationDialog(claude.req)
	elKey(toggles, ' ', 0)
	steps := []string{"Space picks Redis: " + pageAnswer(toggles)}
	for click, step := range []struct{ label, target string }{
		{"click Redis", "Redis"},
		{"click Memcached", "Memcached"},
		{"click Memcached again, later", "Memcached"},
	} {
		elClickQuestionButtonAt(t, toggles, step.target, later(click))
		steps = append(steps, step.label+": "+pageAnswer(toggles))
	}
	elKey(toggles, tea.KeyUp, 0)
	elKey(toggles, ' ', 0)
	steps = append(steps, "Space on Redis: "+pageAnswer(toggles))
	elKey(toggles, ' ', 0)
	steps = append(steps, "Space on Redis again: "+pageAnswer(toggles))
	elClickQuestionButtonAt(t, toggles, "Other", later(3))
	toggles.paste("Valkey")
	steps = append(steps, "click Other, write Valkey: "+pageAnswer(toggles))
	elAppendGoldenState(&output, "Claude clicks and Space toggle the pick", elRenderedInPane(toggles, 100, 20), steps)

	// A second completed click on a different row after reflow picks that
	// row instead of confirming the first option.

	withDragonfly := elFixture(t, "claude-ask-user-question.json")
	question := elPath(withDragonfly, "requestedSchema", "properties", "question_0").(map[string]any)
	question["oneOf"] = append(question["oneOf"].([]any), map[string]any{
		"const":       "Dragonfly",
		"title":       "Dragonfly",
		"description": "Redis-compatible, multi-threaded",
	})
	steps = nil
	var double *elicitationDialog
	for _, c := range []struct {
		label   string
		request core.ElicitationRequest
	}{
		{"recorded form", claude.req},
		{"with Dragonfly after Memcached", elFromParams(t, "claude-questions", withDragonfly)},
	} {
		double = newElicitationDialog(c.request)
		column, row := elLabelCell(t, double, "Memcached")
		first := start.Add(DoubleClickInterval * 3)
		elClickCellAt(double, column, row, first)
		redrawn := elRenderedInPane(double, 110, 22)
		underCell := strings.TrimFunc(elBufferRow(redrawn, row, 0, redrawn.Width()), func(character rune) bool {
			return character == '│' || unicode.IsSpace(character)
		})
		response := elClickCellAt(double, column, row, first.Add(DoubleClickInterval/2))
		if response != nil || double.currentQuestion != 0 || double.confirmed.contains(0) {
			t.Fatalf("%s: changed-target click confirmed the question", c.label)
		}
		if c.label == "with Dragonfly after Memcached" {
			selected := double.values[double.displayFields[0].field].(*fieldValueSingle).Selected
			if selected == nil || *selected != 2 {
				t.Fatalf("changed-target click selected %v, want Dragonfly", selected)
			}
		}
		steps = append(steps, fmt.Sprintf("%s: second click lands on %s; %s, answered=%t, now on question %d, response=%s",
			c.label, core.RustDebugString(underCell), pageAnswer(double), double.confirmed.contains(0),
			double.currentQuestion+1, elOptionResponseDebug(response)))
	}
	elAppendGoldenState(&output, "Claude second click after reflow picks its current target", elRenderedInPane(double, 100, 20), steps)
	// The conversation card is bottom anchored. Collapsing a focused preview
	// can move its close control onto the option's old screen cell.
	closeRequest := elPairedRequest(1, false)
	closeKind := closeRequest.Fields[0].Kind.(core.ElicitationFieldKindSingleSelect)
	preview := strings.Repeat("preview content ", 13)
	closeKind.Options[1].Preview = &preview
	closeRequest.Fields[0].Kind = closeKind
	closeDialog := newElicitationDialog(closeRequest)
	elKey(closeDialog, tea.KeyDown, 0)
	const closeWidth, closeHeight = 40, 30
	drawBottom := func() (*uv.Buffer, int) {
		buffer := uv.NewBuffer(closeWidth, closeHeight)
		frame := NewFrame(buffer)
		height := min(closeDialog.naturalHeight(closeWidth), closeHeight)
		top := closeHeight - height
		surfaces := NewFrameSurfaces()
		renderElicitationIn(frame, closeDialog, &surfaces, uv.Rect(0, top, closeWidth, height), true)
		return buffer, top
	}
	beforeClose, _ := drawBottom()
	optionRow := -1
	for y := range beforeClose.Height() {
		if _, ok := elFind(elBufferRow(beforeClose, y, 0, closeWidth), "Alpha"); ok {
			optionRow = y
			break
		}
	}
	if optionRow < 0 {
		t.Fatal("Alpha is not visible")
	}
	closeAt := start.Add(DoubleClickInterval * 12)
	elClickCellAt(closeDialog, 2, optionRow, closeAt)
	afterClose, closeTop := drawBottom()
	if optionRow != closeTop {
		t.Fatalf("close control did not move onto option: option=%d close=%d", optionRow, closeTop)
	}
	closeResponse := elClickCellAt(closeDialog, 2, closeTop, closeAt.Add(DoubleClickInterval/2))
	if closeResponse != nil {
		t.Fatalf("nearby close cancelled: %v", closeResponse)
	}
	elAppendGoldenState(&output, "bottom anchored reflow does not close the question", afterClose, []string{"nearby close: " + elOptionResponseDebug(closeResponse), "answer: " + pageAnswer(closeDialog)})
	multiClick := newElicitationDialog(elPairedRequest(1, true))
	multiColumn, multiRow := elLabelCell(t, multiClick, "Alpha")
	multiAt := start.Add(DoubleClickInterval * 10)
	firstMulti := elClickCellAt(multiClick, multiColumn, multiRow, multiAt)
	multiClick.resetComponentGeometry()
	elRenderedInPane(multiClick, 110, 22)
	secondMulti := elClickCellAt(multiClick, multiColumn, multiRow, multiAt.Add(DoubleClickInterval/2))
	multiAnswer := elKey(multiClick, tea.KeyEnter, 0)
	elAppendGoldenState(&output, "multi-select repeated click needs Enter", elRenderedInPane(multiClick, 100, 14), []string{
		"first click: " + elOptionResponseDebug(firstMulti), "second click: " + elOptionResponseDebug(secondMulti), "Enter: " + elOptionResponseDebug(multiAnswer),
	})

	// Repeated clicks with one-cell drift count once. An explicit Enter
	// confirms, and focusing its accompanying text keeps it confirmed.
	drift := newElicitationDialog(claude.req)
	driftAt := start.Add(DoubleClickInterval * 5)
	column, row := elLabelCell(t, drift, "Memcached")
	elClickCellAt(drift, column, row, driftAt)
	column, row = elLabelCell(t, drift, "Memcached")
	elClickCellAt(drift, column+1, row, driftAt.Add(DoubleClickInterval/2))
	revisit := newElicitationDialog(claude.req)
	revisitAt := start.Add(DoubleClickInterval * 7)
	elClickQuestionButtonAt(t, revisit, "Memcached", revisitAt)
	elClickQuestionButtonAt(t, revisit, "Memcached", revisitAt.Add(DoubleClickInterval/2))
	elKey(revisit, tea.KeyEnter, 0)
	elKey(revisit, tea.KeyLeft, tea.ModAlt)
	elClickQuestionButtonAt(t, revisit, "Other", revisitAt.Add(DoubleClickInterval*3))
	if drift.confirmed.contains(0) || !revisit.confirmed.contains(0) {
		t.Fatalf("drifted double-click answered=%t, confirmed answer after clicking Other=%t", drift.confirmed.contains(0), revisit.confirmed.contains(0))
	}
	elAppendGoldenState(&output, "Claude repeated click and the Other label keep the answer", elRenderedInPane(revisit, 100, 20), []string{
		fmt.Sprintf("repeated click on Memcached with a one-cell drift: answered=%t, now on question %d", drift.confirmed.contains(0), drift.currentQuestion+1),
		fmt.Sprintf("back to question 1, click Other: %s, answered=%t", pageAnswer(revisit), revisit.confirmed.contains(0)),
	})

	// Enter submits what is already there; it never turns the cursor into a
	// pick. A required question with no pick or Other text stays unanswered.
	empty := newElicitationDialog(claude.req)
	elKey(empty, tea.KeyDown, 0)
	elKey(empty, tea.KeyEnter, 0)
	written := newElicitationDialog(claude.req)
	elKey(written, tea.KeyDown, 0)
	elKey(written, tea.KeyDown, 0)
	written.paste("Valkey")
	elKey(written, tea.KeyUp, 0)
	buffer = elRenderedInPane(written, 100, 20)
	elKey(written, tea.KeyEnter, 0)
	elAppendGoldenState(&output, "Claude Enter does not pick the cursor option", buffer, []string{
		"Enter on Memcached, nothing picked, Other blank: " + pageAnswer(empty),
		"Enter on Memcached, nothing picked, Other holds Valkey: " + pageAnswer(written),
	})

	ordinary := elRequest(core.ElicitationFieldKindSingleSelect{Options: []core.ElicitationOption{
		{Value: "alpha", Title: "Alpha"},
		{Value: "beta", Title: "Beta"},
	}}, true)
	ordinary.Fields[0].Title = "Required choice"
	ordinary.Fields[0].Description = elText("Choose one option.")
	ordinaryDialog := newElicitationDialog(ordinary)
	ordinaryBuffer := elRenderedInPane(ordinaryDialog, 100, 14)
	elKey(ordinaryDialog, tea.KeyEnter, 0)
	ordinaryError := "none"
	if ordinaryDialog.error != nil {
		ordinaryError = *ordinaryDialog.error
	}
	elKey(ordinaryDialog, ' ', 0)
	ordinaryResponse := elKey(ordinaryDialog, tea.KeyEnter, 0)
	elAppendGoldenState(&output, "ordinary required single-select Enter requires a deliberate pick", ordinaryBuffer,
		[]string{
			"Enter on Alpha, nothing picked: error=" + core.RustDebugString(ordinaryError),
			"Space then Enter: " + elOptionResponseDebug(ordinaryResponse),
		})

	shortcuts := newElicitationDialog(ordinary)
	elKey(shortcuts, tea.KeyDown, 0)
	states := []string{"Down only moves: " + pageAnswer(shortcuts)}
	elKey(shortcuts, '2', tea.ModAlt)
	states = append(states, "Alt+2 picks: "+pageAnswer(shortcuts))
	elKey(shortcuts, '2', tea.ModAlt)
	states = append(states, "Alt+2 clears: "+pageAnswer(shortcuts))
	elKey(shortcuts, '1', tea.ModAlt)
	elAppendGoldenState(&output, "number shortcuts select and clear", elRenderedInPane(shortcuts, 100, 14), states)
	custom := newElicitationDialog(elPairedRequest(1, false))
	elKey(custom, '3', tea.ModAlt)
	custom.paste("draft")
	elKey(custom, tea.KeyUp, 0)
	states = []string{"move away keeps Other: " + pageAnswer(custom)}
	elKey(custom, '2', tea.ModAlt)
	states = append(states, "Alt+2 replaces Other: "+pageAnswer(custom))
	elAppendGoldenState(&output, "custom choice follows deliberate selection", elRenderedInPane(custom, 100, 14), states)
	cursorOnly := newElicitationDialog(elPairedRequest(1, false))
	elKey(cursorOnly, '1', tea.ModAlt)
	elKey(cursorOnly, tea.KeyEnd, 0)
	cursorOnly.confirmed.insert(0)
	elKey(cursorOnly, tea.KeyLeft, 0)
	elKey(cursorOnly, tea.KeyRight, 0)
	cursorBuffer := elRenderedInPane(cursorOnly, 100, 14)
	stillConfirmed := cursorOnly.confirmed.contains(0)
	cursorAnswer := elKey(cursorOnly, tea.KeyEnter, 0)
	elAppendGoldenState(&output, "write-in cursor movement keeps the picked option", cursorBuffer, []string{
		fmt.Sprintf("still confirmed: %t", stillConfirmed), "Enter: " + elOptionResponseDebug(cursorAnswer),
	})
	detailCursor := elPlanReview(4)
	elKey(detailCursor, tea.KeyDown, 0)
	detailCursor.confirmed.insert(0)
	elKey(detailCursor, tea.KeyLeft, 0)
	elKey(detailCursor, tea.KeyRight, 0)
	detailBuffer := elRenderedInPane(detailCursor, 100, 14)
	detailConfirmed := detailCursor.confirmed.contains(0)
	detailAnswer := elKey(detailCursor, tea.KeyEnter, 0)
	elAppendGoldenState(&output, "detail cursor movement keeps the picked option", detailBuffer, []string{
		fmt.Sprintf("still confirmed: %t", detailConfirmed), "Enter: " + elOptionResponseDebug(detailAnswer),
	})
	typedOther := newElicitationDialog(elPairedRequest(1, false))
	elKey(typedOther, '1', tea.ModAlt)
	elKey(typedOther, tea.KeyEnd, 0)
	typedOther.confirmed.insert(0)
	elKey(typedOther, 'x', 0)
	typedDetail := elPlanReview(4)
	elKey(typedDetail, tea.KeyDown, 0)
	typedDetail.confirmed.insert(0)
	elKey(typedDetail, 'x', 0)
	elAppendGoldenState(&output, "editing a companion changes the answer", elRenderedInPane(typedDetail, 100, 14), []string{
		fmt.Sprintf("other confirmed: %t; %s", typedOther.confirmed.contains(0), pageAnswer(typedOther)),
		fmt.Sprintf("detail confirmed: %t; %s", typedDetail.confirmed.contains(0), pageAnswer(typedDetail)),
	})
	ten := ordinary
	options := make([]core.ElicitationOption, 10)
	for index := range options {
		options[index] = core.ElicitationOption{Value: fmt.Sprintf("option-%d", index+1), Title: fmt.Sprintf("Option %d", index+1)}
	}
	ten.Fields = slices.Clone(ordinary.Fields)
	ten.Fields[0].Kind = core.ElicitationFieldKindSingleSelect{Options: options}
	tenth := newElicitationDialog(ten)
	elKey(tenth, tea.KeyEnd, 0)
	elKey(tenth, ' ', 0)
	elAppendGoldenState(&output, "option ten has no shortcut hint", elRenderedInPane(tenth, 100, 20), nil)

	multiShortcut := newElicitationDialog(elPairedRequest(1, true))
	elKey(multiShortcut, '1', tea.ModAlt)
	elKey(multiShortcut, '3', tea.ModAlt)
	multiShortcut.paste("other")
	elAppendGoldenState(&output, "multi-select shortcuts and Other", elRenderedInPane(multiShortcut, 100, 14), []string{"answer: " + pageAnswer(multiShortcut)})

	// Tool permissions share the three form actions; rejection is chosen
	// from their permission options. Preserve the harness response
	// semantics for one-time rejection and persistent network rules.
	for _, c := range []struct {
		label, id, message string
		options            []any
		skip               bool
	}{
		{
			"Claude permission form uses the same three actions",
			"tool-permission-1",
			"Claude Code requests permission:\nRun cargo test",
			[]any{
				map[string]any{"const": "allow-once", "title": "Yes"},
				map[string]any{"const": "allow-with-updates", "title": "Yes, and don't ask again for `cargo test` commands"},
				map[string]any{"const": "reject", "title": "No"},
			},
			true,
		},
		{
			"persistent permission form uses the same three actions",
			"tool-permission-2",
			"Codex requests permission:\nReach crates.io",
			[]any{
				map[string]any{"const": "network_policy_amendment:0", "title": "Yes, and allow this host in the future"},
				map[string]any{"const": "network_policy_amendment:1", "title": "No, and block this host in the future"},
			},
			false,
		},
	} {
		request := elFromParams(t, c.id, map[string]any{
			"mode": "form", "sessionId": "session-1",
			"message": c.message,
			"requestedSchema": map[string]any{"type": "object", "required": []any{"choice"}, "properties": map[string]any{
				"choice": map[string]any{"type": "string", "title": "Permission", "oneOf": c.options},
			}},
		})
		request.ToolPermission = &core.ToolPermissionForm{Skip: c.skip}
		if c.skip {
			declining := newElicitationDialog(request)
			saved := declining.draft()
			for _, offset := range []int{1, 2, 3} {
				saved.focus = len(declining.displayFields) + offset
				restored := elicitationDialogFromDraft(request, saved)
				want := elicitationControlKindCancel
				if offset == 3 {
					want = elicitationControlKindDecline
				}
				if restored.focus == nil || restored.focus.kind != want {
					t.Fatalf("restored focus offset %d: %+v", offset, restored.focus)
				}
			}
			response := elClickQuestionButton(t, declining, "Decline")
			elAppendGoldenState(&output, "permission decline", elRenderedInPane(declining, 100, 14), []string{"action: " + elOptionResponseDebug(response)})
		}
		dialog := newElicitationDialog(request)
		skip, skipErr := dialog.req.HarnessResponse(core.ElicitationResponse{Action: core.ElicitationResponseDecline})
		elAppendGoldenState(&output, c.label, elRenderedInPane(dialog, 100, 14),
			[]string{"skip: " + elResultResponseDebug(skip, skipErr)})
		if c.skip {
			errorPane := newElicitationDialog(request)
			elKey(errorPane, tea.KeyEnter, 0)
			errorBuffer := elRenderedInPane(errorPane, 30, 6)
			if !strings.Contains(elBufferText(errorBuffer), "Permission is required") {
				t.Fatal("required error is hidden in the six-row permission pane")
			}
			elAppendGoldenState(&output, "narrow six-row permission shows validation", errorBuffer, nil)
			// A fieldless request in a compact frame whose actions wrap onto
			// three rows still shows its message: it is all there is to read.
			fieldless := newElicitationDialog(core.ElicitationRequest{ID: "fieldless", Message: "Proceed now?"})
			fieldlessBuffer := elRenderedInPane(fieldless, 14, 5)
			if !strings.Contains(elBufferText(fieldlessBuffer), "Proceed") {
				t.Fatal("the compact fieldless prompt hides its message")
			}
			elAppendGoldenState(&output, "compact fieldless prompt keeps its message", fieldlessBuffer, nil)
			narrow := newElicitationDialog(request)
			narrowBuffer := elRenderedInPane(narrow, 30, 12)
			narrowColumn, narrowRow, found := 0, 0, false
			for y := 0; y < narrowBuffer.Height() && !found; y++ {
				narrowColumn, found = elFind(elBufferRow(narrowBuffer, y, 0, narrowBuffer.Width()), "Cancel turn")
				narrowRow = y
			}
			if !found {
				t.Fatal("wrapped Cancel turn is not visible")
			}
			narrowResponse := elClickCellAt(narrow, narrowColumn, narrowRow, time.Now())
			elAppendGoldenState(&output, "narrow permission wraps its actions", narrowBuffer, []string{"last action: " + elOptionResponseDebug(narrowResponse)})
			capped := newElicitationDialog(request)
			elRenderedInPane(capped, 30, 5)
			elKey(capped, tea.KeyTab, 0)
			elKey(capped, tea.KeyTab, 0)
			cappedBuffer := elRenderedInPane(capped, 30, 5)
			cappedColumn, cappedRow, cappedFound := 0, 0, false
			for y := 0; y < cappedBuffer.Height() && !cappedFound; y++ {
				cappedColumn, cappedFound = elFind(elBufferRow(cappedBuffer, y, 0, cappedBuffer.Width()), "Cancel turn")
				cappedRow = y
			}
			if !cappedFound {
				t.Fatal("focused wrapped action is hidden in a capped pane")
			}
			cappedResponse := elClickCellAt(capped, cappedColumn, cappedRow, time.Now())
			elAppendGoldenState(&output, "capped permission reveals the focused action", cappedBuffer, []string{"last action: " + elOptionResponseDebug(cappedResponse)})
			cleared := newElicitationDialog(request)
			elKey(cleared, tea.KeyEnter, 0)
			if cleared.error == nil {
				t.Fatal("blank required permission did not report an error")
			}
			elClickQuestionButton(t, cleared, "Yes")
			clearedError := "none"
			if cleared.error != nil {
				clearedError = *cleared.error
			}
			if cleared.error != nil {
				t.Fatalf("click retained error: %s", clearedError)
			}
			elAppendGoldenState(&output, "click clears the required error", elRenderedInPane(cleared, 100, 14), []string{"error after click: " + clearedError})
			unpicked := newElicitationDialog(request)
			unpickedSubmit := elKey(unpicked, tea.KeyEnter, 0)
			errorText := "none"
			if unpicked.error != nil {
				errorText = *unpicked.error
			}
			picked := newElicitationDialog(request)
			elKey(picked, ' ', 0)
			pickedSubmit := elKey(picked, tea.KeyEnter, 0)
			// Workers before 6fefea316 sent every permission form a default.
			defaulted := elFromParams(t, c.id, map[string]any{
				"mode": "form", "sessionId": "session-1",
				"message": c.message,
				"requestedSchema": map[string]any{"type": "object", "required": []any{"choice"}, "properties": map[string]any{
					"choice": map[string]any{"type": "string", "title": "Permission", "oneOf": c.options, "default": c.options[0].(map[string]any)["const"]},
				}},
			})
			defaulted.ToolPermission = &core.ToolPermissionForm{Skip: c.skip}
			defaultedDialog := newElicitationDialog(defaulted)
			defaultedSubmit := elKey(defaultedDialog, tea.KeyEnter, 0)
			defaultedError := "none"
			if defaultedDialog.error != nil {
				defaultedError = *defaultedDialog.error
			}
			// The arrows and the wheel only move; a click picks.
			moved := newElicitationDialog(request)
			elKey(moved, tea.KeyDown, 0)
			movedSubmit := elKey(moved, tea.KeyEnter, 0)
			wheeled := newElicitationDialog(request)
			column, row := elLabelCell(t, wheeled, "Yes, and don")
			wheeled.handleMouse(tea.MouseWheelMsg{X: column, Y: row, Button: tea.MouseWheelDown})
			wheeledSubmit := elKey(wheeled, tea.KeyEnter, 0)
			clicked := newElicitationDialog(request)
			elClickQuestionButton(t, clicked, "No")
			clickedSubmit := elKey(clicked, tea.KeyEnter, 0)
			start := time.Unix(1_700_000_000, 0)
			doubled := newElicitationDialog(request)
			doubleColumn, doubleRow := elLabelCell(t, doubled, "Yes")
			elClickCellAt(doubled, doubleColumn, doubleRow, start)
			elRendered(doubled)
			doubledSubmit := elClickCellAt(doubled, doubleColumn, doubleRow, start.Add(100*time.Millisecond))
			if doubledSubmit != nil {
				t.Fatal("repeated click submitted permission")
			}
			doubledEnter := elKey(doubled, tea.KeyEnter, 0)
			dragged := newElicitationDialog(request)
			yesColumn, yesRow := elLabelCell(t, dragged, "Yes")
			noColumn, noRow := elLabelCell(t, dragged, "No")
			elClickCellAt(dragged, yesColumn, yesRow, start)
			dragged.handleMouseAt(tea.MouseClickMsg{X: noColumn, Y: noRow, Button: tea.MouseLeft}, start.Add(50*time.Millisecond))
			draggedSubmit := dragged.handleMouseAt(tea.MouseReleaseMsg{X: yesColumn, Y: yesRow, Button: tea.MouseLeft}, start.Add(100*time.Millisecond))
			// In a short prompt the actions sit right under the options. A
			// click on an action beside the cell an option click just landed
			// on, inside the double-click interval, is that double-click's
			// second click moved by reflow: it does nothing. After the
			// interval it acts; a click on Next elsewhere acts at once (see
			// TestMouseNavigationAndSubmissionShareTheKeyboardConfirmationRules).
			quick := newElicitationDialog(request)
			quickFind := func(label string) (int, int) {
				buffer := elRenderedInPane(quick, 30, 6)
				for y := range buffer.Height() {
					if x, ok := elFind(elBufferRow(buffer, y, 0, buffer.Width()), label); ok {
						return x, y
					}
				}
				t.Fatalf("%q not rendered in the short prompt", label)
				return 0, 0
			}
			_, optionRow := quickFind("1  Yes")
			actionColumn, _ := quickFind("Confirm")
			elClickCellAt(quick, actionColumn, optionRow, start)
			actionColumn, actionRow := quickFind("Confirm")
			if actionRow-optionRow > 1 || optionRow-actionRow > 1 {
				t.Fatalf("Confirm on row %d is not beside the option row %d", actionRow, optionRow)
			}
			quick.resetComponentGeometry()
			quickFind("Confirm")
			quickSubmit := elClickCellAt(quick, actionColumn, actionRow, start.Add(DoubleClickInterval/2))
			quick.resetComponentGeometry()
			quickFind("Confirm")
			burstSubmit := elClickCellAt(quick, actionColumn, actionRow, start.Add(DoubleClickInterval))
			lateSubmit := elClickCellAt(quick, actionColumn, actionRow, start.Add(DoubleClickInterval*3))
			shortcut := newElicitationDialog(request)
			elKey(shortcut, tea.KeyEnter, 0)
			elKey(shortcut, '1', tea.ModAlt)
			shortcutError := "none"
			if shortcut.error != nil {
				shortcutError = *shortcut.error
			}
			kept := newElicitationDialog(request)
			elKey(kept, ' ', 0)
			elKey(kept, tea.KeyDown, 0)
			keptSubmit := elKey(kept, tea.KeyEnter, 0)
			steps := []string{
				"Enter with nothing picked: response=" + elOptionResponseDebug(unpickedSubmit) + ", error=" + core.RustDebugString(errorText),
				"Space then Enter: " + elOptionResponseDebug(pickedSubmit),
				"Enter on a form that carries a default: response=" + elOptionResponseDebug(defaultedSubmit) + ", error=" + core.RustDebugString(defaultedError),
				"Down then Enter: " + elOptionResponseDebug(movedSubmit),
				"Wheel over the options then Enter: " + elOptionResponseDebug(wheeledSubmit),
				"Click No then Enter: " + elOptionResponseDebug(clickedSubmit),
				"Enter with nothing picked, then Alt+1: error=" + core.RustDebugString(shortcutError),
				"Repeated click Yes: " + elOptionResponseDebug(doubledSubmit) + "; Enter: " + elOptionResponseDebug(doubledEnter),
				"Short prompt: click Yes, then nearby Confirm twice: " + elOptionResponseDebug(quickSubmit) + ", " + elOptionResponseDebug(burstSubmit) + "; Confirm after interval: " + elOptionResponseDebug(lateSubmit),
				"Click Yes, then press on No and release on Yes: " + elOptionResponseDebug(draggedSubmit) + ", value=" + elFieldValueDebug(dragged.values[0]),
				"Space, Down, Enter: " + elOptionResponseDebug(keptSubmit),
			}
			elAppendGoldenState(&output, "Claude permission requires a deliberate pick", elRenderedInPane(unpicked, 100, 14), steps)
		}
	}

	smallest := newElicitationDialog(elPairedRequest(1, true))
	elKey(smallest, tea.KeyEnd, 0)
	smallest.paste("custom draft")
	buffer = elRenderedInPane(smallest, 60, 6)
	elAppendGoldenState(&output, "small question pane keeps the focused custom answer and actions", buffer,
		[]string{"focused value=" + elFieldValuesDebug(smallest.values)})

	plan := elPlanReview(80)
	before := elRenderedInPane(plan, 100, 30)
	elAppendGoldenState(&output, "plan review before scrolling", before,
		[]string{fmt.Sprintf("focus index=%d", plan.focusIndex())})
	for range 10 {
		elKey(plan, tea.KeyPgDown, 0)
		elRenderedInPane(plan, 100, 30)
	}
	after := elRenderedInPane(plan, 100, 30)
	elAppendGoldenState(&output, "plan review after paging to the end", after,
		[]string{fmt.Sprintf("focus index=%d", plan.focusIndex())})

	for _, c := range []struct {
		label      string
		clickTitle bool
	}{{"boolean checkbox click", false}, {"boolean field title click", true}} {
		defaultFalse := false
		dialog := newElicitationDialog(elRequest(core.ElicitationFieldKindBoolean{Default: &defaultFalse}, false))
		initial := elRenderedInPane(dialog, 100, 30)
		column, row, found := 0, 0, false
		if c.clickTitle {
			title := dialog.req.Fields[0].Title
			for y := 0; y < initial.Height() && !found; y++ {
				column, found = elFind(elBufferRow(initial, y, 0, initial.Width()), title)
				row = y
			}
		} else {
			for x := 0; x < initial.Width() && !found; x++ {
				for y := 0; y < initial.Height() && !found; y++ {
					if elCellSymbol(initial, x, y) == "☐" {
						column, row, found = x, y, true
					}
				}
			}
		}
		if !found {
			t.Fatalf("%s: the target is not rendered", c.label)
		}
		dialog.handleMouse(tea.MouseClickMsg{X: column, Y: row, Button: tea.MouseLeft})
		dialog.handleMouse(tea.MouseReleaseMsg{X: column, Y: row, Button: tea.MouseLeft})
		elAppendGoldenState(&output, c.label, elRenderedInPane(dialog, 100, 30),
			[]string{"field value=" + elFieldValueDebug(dialog.values[0])})
	}

	detailSpace := elPlanReview(4)
	elKey(detailSpace, tea.KeyDown, 0)
	elKey(detailSpace, ' ', 0)
	firstSpace := elResultContentDebug(detailSpace.questionContent(0))
	detailField := *detailSpace.displayFields[0].custom
	firstText := detailSpace.values[detailField].(*fieldValueText).Input.Value()
	elKey(detailSpace, ' ', 0)
	secondText := detailSpace.values[detailField].(*fieldValueText).Input.Value()
	if firstText != "" || secondText != " " {
		t.Fatalf("detail Space text: first %q, second %q", firstText, secondText)
	}
	elAppendGoldenState(&output, "Space picks then edits detail", elRenderedInPane(detailSpace, 100, 14), []string{
		"first Space: " + firstSpace + "; text=" + core.RustDebugString(firstText),
		"second Space: " + elResultContentDebug(detailSpace.questionContent(0)) + "; text=" + core.RustDebugString(secondText),
	})

	alternativeSpace := newElicitationDialog(elPairedRequest(1, false))
	elKey(alternativeSpace, ' ', 0)
	elKey(alternativeSpace, tea.KeyDown, 0)
	elKey(alternativeSpace, tea.KeyDown, 0)
	elKey(alternativeSpace, ' ', 0)
	otherField := *alternativeSpace.displayFields[0].custom
	otherFirst := alternativeSpace.values[otherField].(*fieldValueText).Input.Value()
	otherActive := alternativeSpace.activeCustomFields.contains(otherField)
	elKey(alternativeSpace, ' ', 0)
	otherSecond := alternativeSpace.values[otherField].(*fieldValueText).Input.Value()
	if otherFirst != "" || !otherActive || otherSecond != " " {
		t.Fatalf("alternative Space: first %q (active %t), second %q", otherFirst, otherActive, otherSecond)
	}
	elAppendGoldenState(&output, "Space picks then edits the free-text alternative", elRenderedInPane(alternativeSpace, 100, 14), []string{
		fmt.Sprintf("Space on Alpha, then Space on Other: text=%s, Other picked=%t", core.RustDebugString(otherFirst), otherActive),
		"second Space: text=" + core.RustDebugString(otherSecond),
	})

	revise := elPlanReview(4)
	elAppendGoldenState(&output, "plan review implement option selected", elRenderedInPane(revise, 100, 30), nil)
	elKey(revise, tea.KeyDown, 0)
	elAppendGoldenState(&output, "revise option exposes inline feedback", elRenderedInPane(revise, 100, 30), nil)
	revise.paste("add a regression test")
	action := elKey(revise, tea.KeyEnter, 0)
	elAppendGoldenState(&output, "revise submits its feedback with the selected action", elRenderedInPane(revise, 100, 30),
		[]string{"action: " + elOptionResponseDebug(action)})

	paired := newElicitationDialog(elPairedRequest(3, false))
	elAppendGoldenState(&output, "paired custom answer starts on question one of three", elRenderedInPane(paired, 100, 30),
		[]string{fmt.Sprintf("display fields=%d", len(paired.displayFields))})
	elKey(paired, tea.KeyEnter, 0)
	elAppendGoldenState(&output, "paired custom answer advances to question two of three", elRenderedInPane(paired, 100, 30),
		[]string{fmt.Sprintf("display fields=%d", len(paired.displayFields))})

	elKey(paired, tea.KeyEnter, 0)
	elAppendGoldenState(&output, "last question keeps the same three actions", elRenderedInPane(paired, 100, 20), nil)
	elClickQuestionButton(t, paired, "Previous")
	elAppendGoldenState(&output, "previous returns to the confirmed answer", elRenderedInPane(paired, 100, 20), nil)

	partial := newElicitationDialog(elPairedRequest(1, true))
	elKey(partial, tea.KeyEnter, 0)
	elAppendGoldenState(&output, "unanswered warning keeps the same three actions", elRenderedInPane(partial, 100, 20), nil)
	response := elClickQuestionButton(t, partial, "Cancel")
	elAppendGoldenState(&output, "cancel remains available from the unanswered warning", elRenderedInPane(partial, 100, 20),
		[]string{"action: " + elOptionResponseDebug(response)})

	core.AssertGolden(t, "testdata", "elicitation-dialog", output.String())
}

func TestAClaudeQuestionStartsAtTheFirstOptionWithoutPickingIt(t *testing.T) {
	params := elFixture(t, "claude-ask-user-question.json")
	elPath(params, "requestedSchema", "properties", "question_0", "oneOf", 1).(map[string]any)["title"] = "Memcached (Recommended)"
	dialog := newElicitationDialog(elFromParams(t, "claude-recommended", params))
	if dialog.optionCursors[0] != 0 {
		t.Fatalf("the cursor starts at the first option: %d", dialog.optionCursors[0])
	}
	if selected := dialog.values[dialog.displayFields[0].field].(*fieldValueSingle).Selected; selected != nil {
		t.Fatalf("the option was preselected: %d", *selected)
	}
}

func TestClaudeQuestionsStartAtTheFirstOptionWithoutPickingIt(t *testing.T) {
	params := elFixture(t, "claude-ask-user-question.json")
	elPath(params, "requestedSchema", "properties", "question_0", "oneOf", 1).(map[string]any)["title"] = "Memcached (Recommended)"
	question := elPath(params, "requestedSchema", "properties", "question_1").(map[string]any)
	question["type"] = "string"
	items := question["items"].(map[string]any)
	delete(question, "items")
	question["oneOf"] = items["anyOf"]
	dialog := newElicitationDialog(elFromParams(t, "claude-mixed-recommendations", params))
	if dialog.optionCursors[0] != 0 || dialog.optionCursors[1] != 0 {
		t.Fatalf("cursors start at the first options: %v", dialog.optionCursors)
	}
	for index := range 2 {
		single := dialog.values[dialog.displayFields[index].field].(*fieldValueSingle)
		if single.Selected != nil {
			t.Fatalf("question %d starts with %v selected", index, *single.Selected)
		}
	}
}

func TestCustomAnswerUsesTheAdapterFieldInsteadOfTheStaleSelection(t *testing.T) {
	dialog := newElicitationDialog(elPairedRequest(1, false))
	elKey(dialog, tea.KeyDown, 0)
	elKey(dialog, tea.KeyDown, 0)
	for _, character := range "custom answer" {
		elKey(dialog, character, 0)
	}
	elAssertResponse(t, elKey(dialog, tea.KeyEnter, 0),
		elAccept(map[string]core.ElicitationValue{"question_0__other": core.ElicitationValueString("custom answer")}))
}

func TestChoosingAnOptionAfterTypingOtherOmitsTheCustomDraft(t *testing.T) {
	dialog := newElicitationDialog(elPairedRequest(1, false))
	elKey(dialog, tea.KeyEnd, 0)
	dialog.paste("custom draft")
	elKey(dialog, tea.KeyUp, 0)
	elKey(dialog, '2', tea.ModAlt)
	elAssertResponse(t, elKey(dialog, tea.KeyEnter, 0),
		elAccept(map[string]core.ElicitationValue{"question_0": core.ElicitationValueString("beta")}))
}

func TestTogglingAMultiSelectOptionDeactivatesOther(t *testing.T) {
	dialog := newElicitationDialog(elPairedRequest(1, true))
	elKey(dialog, tea.KeyEnd, 0)
	dialog.paste("custom draft")
	elKey(dialog, tea.KeyUp, 0)
	elKey(dialog, ' ', 0)
	elAssertResponse(t, elKey(dialog, tea.KeyEnter, 0),
		elAccept(map[string]core.ElicitationValue{"question_0": core.ElicitationValueStringArray{"beta"}}))
}

func TestDanglingCustomMetadataRemainsAStandalonePage(t *testing.T) {
	request := elPairedRequest(1, false)
	request.Fields[1].CustomAnswerFor = elText("missing")
	dialog := newElicitationDialog(request)
	if len(dialog.displayFields) != 2 {
		t.Fatalf("display fields = %d", len(dialog.displayFields))
	}
	elKey(dialog, tea.KeyRight, tea.ModAlt)
	screen := elRendered(dialog)
	if !strings.Contains(screen, "2/2") || !strings.Contains(screen, "Other") {
		t.Fatalf("the second page is not drawn:\n%s", screen)
	}
}

func elComponentForm() core.ElicitationRequest {
	defaultFalse := false
	return core.ElicitationRequest{
		ID:      "ask-component",
		Message: "Component form: edit the label and choose the options.",
		Fields: []core.ElicitationField{
			{ID: "label", Title: "Label", Kind: elTextKind()},
			{ID: "enabled", Title: "Enabled", Kind: core.ElicitationFieldKindBoolean{Default: &defaultFalse}},
			{ID: "choice", Title: "Choice", Kind: core.ElicitationFieldKindSingleSelect{Options: []core.ElicitationOption{
				{Value: "one", Title: "One"},
				{Value: "two", Title: "Two"},
			}}},
		},
	}
}

// Hard-won: 9651f8c: compact forms scrolled the focused field title away from its control
func TestCompactQuestionPaneShowsTheFocusedFieldTitleWithItsControl(t *testing.T) {
	dialog := newElicitationDialog(elComponentForm())
	elKey(dialog, tea.KeyRight, tea.ModAlt)
	if dialog.focusIndex() != 1 {
		t.Fatalf("focus index = %d", dialog.focusIndex())
	}
	const width = 78
	for _, height := range []int{dialog.naturalHeight(width), 10, 8, 6, 5} {
		text := elBufferText(elRenderedInPane(dialog, width, height))
		if !strings.Contains(text, "Enabled") {
			t.Fatalf("field title missing at height %d:\n%s", height, text)
		}
		if !strings.Contains(text, "☐ No") {
			t.Fatalf("boolean control missing at height %d:\n%s", height, text)
		}
		if !strings.Contains(text, "Next") {
			t.Fatalf("actions missing:\n%s", text)
		}
	}
}

func TestCompactQuestionKeepsValidationErrorsAndTheLabeledControlVisible(t *testing.T) {
	dialog := newElicitationDialog(elRequest(elTextKind(), true))
	dialog.focusControl(1)
	elAssertResponse(t, elKey(dialog, tea.KeyEnter, 0), nil)
	text := elBufferText(elRenderedInPane(dialog, 78, 5))
	if !strings.Contains(text, "Architecture") || !strings.Contains(text, "1/1") {
		t.Fatalf("field title missing:\n%s", text)
	}
	if !strings.Contains(text, "Architecture is required") {
		t.Fatalf("error missing:\n%s", text)
	}
	if !strings.Contains(text, "Confirm") {
		t.Fatalf("actions missing:\n%s", text)
	}
}

// Hard-won: 9651f8c: scrolling an option list hid the title identifying its field
func TestAScrolledOptionListKeepsShowingTheFieldItAnswers(t *testing.T) {
	options := make([]core.ElicitationOption, 12)
	for index := range options {
		options[index] = core.ElicitationOption{Value: fmt.Sprintf("option-%d", index), Title: fmt.Sprintf("Option %d", index)}
	}
	dialog := newElicitationDialog(elRequest(core.ElicitationFieldKindSingleSelect{Options: options}, false))
	for range 11 {
		elKey(dialog, tea.KeyDown, 0)
	}
	text := elBufferText(elRenderedInPane(dialog, 78, 12))
	if !strings.Contains(text, "Architecture") {
		t.Fatalf("field title missing while the last option is focused:\n%s", text)
	}
	if !strings.Contains(text, "Option 11") {
		t.Fatalf("focused option missing:\n%s", text)
	}
}

func TestAnsweringAdvancesOneQuestionAndOnlySendsConfirmedAnswers(t *testing.T) {
	dialog := newElicitationDialog(elPairedRequest(3, false))
	if len(dialog.unanswered()) != 3 {
		t.Fatalf("unanswered = %v", dialog.unanswered())
	}
	elKey(dialog, ' ', 0)
	elAssertResponse(t, elKey(dialog, tea.KeyEnter, 0), nil)
	if dialog.currentQuestion != 1 || len(dialog.unanswered()) != 2 {
		t.Fatalf("question %d, unanswered %v", dialog.currentQuestion, dialog.unanswered())
	}
	elKey(dialog, tea.KeyDown, 0)
	elKey(dialog, ' ', 0)
	elAssertResponse(t, elKey(dialog, tea.KeyEnter, 0), nil)
	if dialog.currentQuestion != 2 {
		t.Fatalf("question %d", dialog.currentQuestion)
	}
	elKey(dialog, ' ', 0)
	elAssertResponse(t, elKey(dialog, tea.KeyEnter, 0), elAccept(map[string]core.ElicitationValue{
		"question_0": core.ElicitationValueString("alpha"),
		"question_1": core.ElicitationValueString("beta"),
		"question_2": core.ElicitationValueString("alpha"),
	}))
}

func TestNavigatingPastUnansweredQuestionsRequiresASeparateDeliberatePartialSubmission(t *testing.T) {
	dialog := newElicitationDialog(elPairedRequest(3, false))
	elKey(dialog, tea.KeyRight, tea.ModAlt)
	elKey(dialog, tea.KeyRight, tea.ModAlt)
	elKey(dialog, ' ', 0)
	elAssertResponse(t, elKey(dialog, tea.KeyEnter, 0), nil)
	warning := elRendered(dialog)
	for _, want := range []string{"2 unanswered", "Question 1", "Question 2"} {
		if !strings.Contains(warning, want) {
			t.Fatalf("%q missing from the warning:\n%s", want, warning)
		}
	}
	// Enter on the default warning action goes back, never submits.
	elAssertResponse(t, elKey(dialog, tea.KeyEnter, 0), nil)
	if dialog.currentQuestion != 0 || dialog.confirmingUnanswered {
		t.Fatalf("question %d, confirming %t", dialog.currentQuestion, dialog.confirmingUnanswered)
	}
	elKey(dialog, tea.KeyRight, tea.ModAlt)
	elKey(dialog, tea.KeyRight, tea.ModAlt)
	elAssertResponse(t, elKey(dialog, tea.KeyEnter, 0), nil)
	elBackTab(dialog)
	elAssertResponse(t, elKey(dialog, tea.KeyEnter, 0),
		elAccept(map[string]core.ElicitationValue{"question_2": core.ElicitationValueString("alpha")}))
}

func TestEscapeFromTheWarningReturnsToTheFirstUnansweredQuestion(t *testing.T) {
	dialog := newElicitationDialog(elPairedRequest(2, false))
	elKey(dialog, tea.KeyRight, tea.ModAlt)
	elKey(dialog, tea.KeyEnter, 0)
	elAssertResponse(t, elKey(dialog, tea.KeyEscape, 0), nil)
	if dialog.currentQuestion != 0 || dialog.confirmingUnanswered {
		t.Fatalf("question %d, confirming %t", dialog.currentQuestion, dialog.confirmingUnanswered)
	}
}

func TestEditingAConfirmedAnswerRequiresConfirmationAgain(t *testing.T) {
	dialog := newElicitationDialog(elPairedRequest(2, false))
	elKey(dialog, ' ', 0)
	elKey(dialog, tea.KeyEnter, 0)
	elKey(dialog, tea.KeyLeft, tea.ModAlt)
	if len(dialog.unanswered()) != 1 {
		t.Fatalf("unanswered = %v", dialog.unanswered())
	}
	elKey(dialog, tea.KeyDown, 0)
	elKey(dialog, ' ', 0)
	if len(dialog.unanswered()) != 2 {
		t.Fatalf("unanswered = %v", dialog.unanswered())
	}
	elKey(dialog, tea.KeyRight, tea.ModAlt)
	elAssertResponse(t, elKey(dialog, tea.KeyEnter, 0), nil)
	if !dialog.confirmingUnanswered {
		t.Fatal("the warning is not shown")
	}
}

func TestRequiredUnconfirmedDefaultsReturnToTheRequiredQuestion(t *testing.T) {
	request := elPairedRequest(2, false)
	request.Fields[0].Required = true
	dialog := newElicitationDialog(request)
	elKey(dialog, tea.KeyRight, tea.ModAlt)
	elAssertResponse(t, elKey(dialog, tea.KeyEnter, 0), nil)
	if dialog.currentQuestion != 0 {
		t.Fatalf("question %d", dialog.currentQuestion)
	}
	if dialog.error == nil || *dialog.error != "Question 1 is required" {
		t.Fatalf("error = %v", dialog.error)
	}
	if dialog.confirmingUnanswered {
		t.Fatal("the warning is shown")
	}
}

func TestFalseIsAnAnswerButOptionalWhitespaceIsNot(t *testing.T) {
	dialog := newElicitationDialog(elRequest(core.ElicitationFieldKindBoolean{}, true))
	if !strings.Contains(elRendered(dialog), "Space toggle") {
		t.Fatal("the toggle hint is missing")
	}
	elAssertResponse(t, elKey(dialog, tea.KeyEnter, 0),
		elAccept(map[string]core.ElicitationValue{"question_0": core.ElicitationValueBoolean(false)}))
	request := elPairedRequest(1, false)
	request.Fields = []core.ElicitationField{request.Fields[1]}
	dialog = newElicitationDialog(request)
	dialog.paste("   ")
	elAssertResponse(t, elKey(dialog, tea.KeyEnter, 0), nil)
	if !dialog.confirmingUnanswered {
		t.Fatal("the warning is not shown")
	}
}

func TestEmptyFormsStillSubmitAndButtonFocusKeepsTheQuestionVisible(t *testing.T) {
	empty := elPairedRequest(0, false)
	empty.Message = "Continue?"
	// Hard-won: 9739e9996: compact fieldless and confirmation forms lost their clickable action row.
	for _, height := range []int{3, 4} {
		dialog := newElicitationDialog(empty)
		buffer := elRenderedInPane(dialog, 100, height)
		column, row, found := 0, 0, false
		for y := 0; y < height && !found; y++ {
			column, found = elFind(elBufferRow(buffer, y, 0, 100), "Confirm")
			row = y
		}
		if !found {
			t.Fatal("compact action button remains visible")
		}
		elAssertResponse(t, elClickCellAt(dialog, column, row, time.Now()), elAccept(map[string]core.ElicitationValue{}))
	}
	dialog := newElicitationDialog(empty)
	if !strings.Contains(elBufferText(elRenderedInPane(dialog, 60, 4)), "Continue?") {
		t.Fatal("the message is hidden")
	}
	elAssertResponse(t, elKey(dialog, tea.KeyEnter, 0), elAccept(map[string]core.ElicitationValue{}))
	dialog = newElicitationDialog(elPairedRequest(2, false))
	elKey(dialog, tea.KeyTab, 0)
	screen := elRendered(dialog)
	if !strings.Contains(screen, "Question 1") || !strings.Contains(screen, "Alpha") {
		t.Fatalf("the question is hidden:\n%s", screen)
	}
	if dialog.currentQuestion != 0 {
		t.Fatalf("question %d", dialog.currentQuestion)
	}
}

func TestUpgradeDraftsPreserveConfirmationAndOldDraftsStartUnconfirmed(t *testing.T) {
	request := elPairedRequest(3, false)
	dialog := newElicitationDialog(request)
	elKey(dialog, tea.KeyEnd, 0)
	dialog.paste("custom text")
	elKey(dialog, tea.KeyEnter, 0)
	encoded, err := json.Marshal(dialog.draft())
	if err != nil {
		t.Fatal(err)
	}
	var draft ElicitationDraft
	if err := json.Unmarshal(encoded, &draft); err != nil {
		t.Fatal(err)
	}
	restored := elicitationDialogFromDraft(request, draft)
	if restored == nil {
		t.Fatal("the draft does not restore")
	}
	if restored.currentQuestion != 1 {
		t.Fatalf("question %d", restored.currentQuestion)
	}
	if !slices.Equal(restored.confirmed, indexSet{0}) {
		t.Fatalf("confirmed = %v", restored.confirmed)
	}
	var old map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &old); err != nil {
		t.Fatal(err)
	}
	delete(old, "confirmed")
	delete(old, "current_question")
	oldEncoded, err := json.Marshal(old)
	if err != nil {
		t.Fatal(err)
	}
	var oldDraft ElicitationDraft
	if err := json.Unmarshal(oldEncoded, &oldDraft); err != nil {
		t.Fatal(err)
	}
	restored = elicitationDialogFromDraft(request, oldDraft)
	if restored == nil {
		t.Fatal("the old draft does not restore")
	}
	if len(restored.unanswered()) != 3 {
		t.Fatalf("unanswered = %v", restored.unanswered())
	}
	elKey(restored, tea.KeyLeft, tea.ModAlt)
	if !strings.Contains(elRendered(restored), "custom text") {
		t.Fatal("the custom text is lost")
	}
}

func elClickQuestionButton(t *testing.T, dialog *elicitationDialog, label string) *core.ElicitationResponse {
	t.Helper()
	return elClickQuestionButtonAt(t, dialog, label, time.Now())
}

// elClickQuestionButtonAt clicks label at an explicit time, so two clicks
// are a double-click exactly when the test places them within the interval.
func elClickQuestionButtonAt(t *testing.T, dialog *elicitationDialog, label string, now time.Time) *core.ElicitationResponse {
	t.Helper()
	column, row := elLabelCell(t, dialog, label)
	return elClickCellAt(dialog, column, row, now)
}

// elLabelCell is the screen cell where label starts once the dialog is
// drawn.
func elLabelCell(t *testing.T, dialog *elicitationDialog, label string) (int, int) {
	t.Helper()
	buffer := elRenderedInPane(dialog, 110, 22)
	for row := range buffer.Height() {
		if column, ok := elFind(elBufferRow(buffer, row, 0, buffer.Width()), label); ok {
			return column, row
		}
	}
	t.Fatalf("label %q not rendered", label)
	return 0, 0
}

// handleMouse handles a mouse event whose time does not matter to the test.
func (d *elicitationDialog) handleMouse(mouse tea.MouseMsg) *core.ElicitationResponse {
	return d.handleMouseAt(mouse, time.Now())
}

// elClickCellAt presses and releases the left button on one screen cell, as
// a real click does, whatever is drawn there.
func elClickCellAt(dialog *elicitationDialog, column, row int, now time.Time) *core.ElicitationResponse {
	dialog.handleMouseAt(tea.MouseClickMsg{X: column, Y: row, Button: tea.MouseLeft}, now)
	return dialog.handleMouseAt(tea.MouseReleaseMsg{X: column, Y: row, Button: tea.MouseLeft}, now)
}

func TestMouseNavigationAndSubmissionShareTheKeyboardConfirmationRules(t *testing.T) {
	dialog := newElicitationDialog(elPairedRequest(2, false))
	elKey(dialog, tea.KeyEnd, 0)
	dialog.paste(" ")
	base := time.Unix(1_700_000_000, 0)
	column, row := elLabelCell(t, dialog, "Alpha")
	elClickCellAt(dialog, column, row, base)
	elAssertResponse(t, elClickQuestionButtonAt(t, dialog, "Next", base.Add(DoubleClickInterval*2)), nil)
	elAssertResponse(t, elClickQuestionButtonAt(t, dialog, "Confirm", base.Add(DoubleClickInterval*4)), nil)
	if !dialog.confirmingUnanswered {
		t.Fatal("the warning is not shown")
	}
	// Hard-won: 9739e9996: compact confirmations had no mouse action to finish the answer.
	buffer := elRenderedInPane(dialog, 100, 4)
	column, row, found := 0, 0, false
	for y := 0; y < 4 && !found; y++ {
		column, found = elFind(elBufferRow(buffer, y, 0, 100), "Confirm")
		row = y
	}
	if !found {
		t.Fatal("confirmation action remains visible")
	}
	elAssertResponse(t, elClickCellAt(dialog, column, row, base.Add(DoubleClickInterval*6)),
		elAccept(map[string]core.ElicitationValue{"question_0": core.ElicitationValueString("alpha")}))
}

func TestAScrolledShortQuestionKeepsItsTitlePinnedWithItsInput(t *testing.T) {
	request := elRequest(elTextKind(), true)
	request.Fields[0].Description = elText("Pick one implementation approach")
	dialog := newElicitationDialog(request)
	before := elBufferText(elRenderedInPane(dialog, 64, 5))
	if !strings.Contains(before, "Architecture") {
		t.Fatalf("field title missing before scroll:\n%s", before)
	}
	elKey(dialog, tea.KeyPgDown, 0)
	if dialog.view.messageMaxScroll != 0 || dialog.view.messageScroll != 0 {
		t.Fatalf("one-row prompt exposed hidden scroll: scroll=%d max=%d", dialog.view.messageScroll, dialog.view.messageMaxScroll)
	}
	after := elBufferText(elRenderedInPane(dialog, 64, 5))
	for _, want := range []string{"Architecture", ">", "Confirm"} {
		if !strings.Contains(after, want) {
			t.Fatalf("%q missing after paging the short prompt:\n%s", want, after)
		}
	}
	// Scrolling back to the top leaves the title there without a second copy.
	elKey(dialog, tea.KeyPgUp, 0)
	top := elBufferText(elRenderedInPane(dialog, 64, 5))
	if got := strings.Count(top, "Architecture"); got != 1 {
		t.Fatalf("field title appears %d times at the top:\n%s", got, top)
	}
}

func TestScrolledQuestionKeepsTitlePinnedAndBodySelectable(t *testing.T) {
	request := elRequest(elTextKind(), true)
	request.Fields[0].Description = elText("Pick one implementation approach")
	request.Message = "message line one\nmessage line two\nmessage line three\nmessage line four"
	dialog := newElicitationDialog(request)
	render := func() (*uv.Buffer, *FrameSurfaces) {
		buffer := uv.NewBuffer(48, 12)
		frame := NewFrame(buffer)
		surfaces := NewFrameSurfaces()
		renderElicitationIn(frame, dialog, &surfaces, frame.Area(), true)
		return buffer, &surfaces
	}
	before, surfaces := render()
	pane := surfaces.Surface(SurfaceIdElicitationMessage{})
	if pane == nil || pane.Rect.Dy() < 1 {
		t.Fatalf("message pane = %#v\n%s", pane, elBufferText(before))
	}
	headingY := pane.Rect.Min.Y - 1
	if headingY < 0 {
		t.Fatal("no row above the selectable body for the pinned heading")
	}
	if hit := surfaces.SurfaceAt(pane.Rect.Min.X, headingY); hit == nil {
		t.Fatalf("pinned heading has no surface:\n%s", elBufferText(before))
	} else if _, ok := hit.ID.(SurfaceIdElicitationHeading); !ok {
		t.Fatalf("pinned heading surface = %#v, want ElicitationHeading", hit.ID)
	}
	// The wheel over the pinned heading scrolls the message body.
	dialog.handleMouse(tea.MouseWheelMsg{X: pane.Rect.Min.X, Y: headingY, Button: tea.MouseWheelDown})
	if dialog.view.messageScroll == 0 {
		t.Fatal("wheel over the pinned heading did not scroll the message")
	}
	buffer, surfaces := render()
	pane = surfaces.Surface(SurfaceIdElicitationMessage{})
	if pane == nil {
		t.Fatal("scrolled message pane is missing")
	}
	text := elBufferText(buffer)
	if !strings.Contains(text, "Architecture") {
		t.Fatalf("pinned title missing after scroll:\n%s", text)
	}
	// Copying the top visible body row returns that row, not the pinned title.
	selected := SelectionRange{
		Start: NewContentPos(pane.TopRow, 0),
		End:   NewContentPos(pane.TopRow, pane.Rect.Dx()-1),
	}
	got := strings.TrimSpace(dialog.selectionText(&selected, pane.Rect.Dx()))
	drawn := strings.TrimSpace(elBufferRow(buffer, pane.Rect.Min.Y, pane.Rect.Min.X, pane.Rect.Max.X))
	if got != drawn {
		t.Fatalf("selection copied %q, drawn row is %q", got, drawn)
	}
	if strings.Contains(got, "Architecture") {
		t.Fatalf("selection copied the pinned title instead of body text: %q", got)
	}
	// The footer range counts only the six scrolling body rows (description,
	// separator, and four message lines), not the pinned heading.
	footer := elBufferText(buffer)
	if !strings.Contains(footer, "Text ") || !strings.Contains(footer, "/6 ") || strings.Contains(footer, "/7 ") {
		t.Fatalf("body range footer names the wrong rows:\n%s", footer)
	}
}

func TestWrappedQuestionTitleStaysFullyPinnedWhilePaging(t *testing.T) {
	request := elRequest(elTextKind(), true)
	request.Fields[0].Title = "A long question title that wraps across several rows when narrow"
	request.Message = "first body line\nsecond body line\nthird body line\nfourth body line"
	dialog := newElicitationDialog(request)
	before := elBufferText(elRenderedInPane(dialog, 32, 14))
	for _, want := range []string{"A long question title", "wraps across", "narrow"} {
		if !strings.Contains(before, want) {
			t.Fatalf("wrapped title %q missing before paging:\n%s", want, before)
		}
	}
	elKey(dialog, tea.KeyPgDown, 0)
	if dialog.view.messageScroll == 0 {
		t.Fatalf("paging did not scroll the body:\n%s", before)
	}
	after := elBufferText(elRenderedInPane(dialog, 32, 14))
	for _, want := range []string{"A long question title", "wraps across", "narrow"} {
		if !strings.Contains(after, want) {
			t.Fatalf("wrapped title %q missing after paging:\n%s", want, after)
		}
	}
	if !strings.Contains(after, "third body line") || !strings.Contains(after, "fourth body line") {
		t.Fatalf("scrolled body text missing after paging:\n%s", after)
	}
}

func TestMultilineQuestionTextWrapsScrollsAndSurvivesResize(t *testing.T) {
	request := elPairedRequest(1, false)
	details := make([]string, 100)
	for index := range details {
		details[index] = fmt.Sprintf("detail%03d", index)
	}
	request.Fields[0].Title = "How should we handle JPEG support given that our existing linearization differs?\n" +
		strings.Join(details, " ") + "\nFinal authored line"
	dialog := newElicitationDialog(request)
	first := elBufferText(elRenderedInPane(dialog, 48, 16))
	for _, want := range []string{"How should we handle JPEG", "existing linearization", "Confirm"} {
		if !strings.Contains(first, want) {
			t.Fatalf("%q missing:\n%s", want, first)
		}
	}
	elKey(dialog, tea.KeyPgDown, 0)
	before := elRenderedInPane(dialog, 48, 16)
	area, _ := dialog.messageArea()
	top := elBufferRow(before, area.Min.Y, area.Min.X, area.Max.X)
	anchor := strings.Fields(top)[0]
	after := elRenderedInPane(dialog, 64, 16)
	area, _ = dialog.messageArea()
	if !strings.Contains(elBufferRow(after, area.Min.Y, area.Min.X, area.Max.X), anchor) {
		t.Fatalf("anchor %q moved off the top row", anchor)
	}
	dialog.scrollMessage(int(^uint(0) >> 1))
	last := elBufferText(elRenderedInPane(dialog, 48, 16))
	if !strings.Contains(last, "Final authored line") || !strings.Contains(last, "Confirm") {
		t.Fatalf("the end of the question is hidden:\n%s", last)
	}
}

func TestWarningButtonsDoNotEditTheCustomAnswerBehindThem(t *testing.T) {
	dialog := newElicitationDialog(elPairedRequest(2, false))
	elKey(dialog, tea.KeyRight, tea.ModAlt)
	elKey(dialog, tea.KeyEnd, 0)
	dialog.paste("custom answer")
	elAssertResponse(t, elKey(dialog, tea.KeyEnter, 0), nil)
	if !dialog.confirmingUnanswered {
		t.Fatal("the warning is not shown")
	}
	dialog.paste("accidental paste")
	elKey(dialog, 'x', 0)
	elBackTab(dialog)
	elAssertResponse(t, elKey(dialog, ' ', 0),
		elAccept(map[string]core.ElicitationValue{"question_1__other": core.ElicitationValueString("custom answer")}))
}

func TestSimultaneousSurfacesKeepHitboxesCaptureAndScrollIndependent(t *testing.T) {
	defaultFalse := false
	request := elRequest(core.ElicitationFieldKindBoolean{Default: &defaultFalse}, true)
	lines := make([]string, 30)
	for i := range lines {
		lines[i] = fmt.Sprintf("Question line %d", i)
	}
	request.Fields[0].Title = strings.Join(lines, "\n")
	dialog := newElicitationDialog(request)
	buffer := uv.NewBuffer(110, 44)
	frame := NewFrame(buffer)
	var notificationField, conversationField uv.Rectangle
	// Both presentations are rendered in the same frame, as in the
	// dashboard.
	for _, c := range []struct {
		surface ElicitationSurface
		bounds  uv.Rectangle
	}{
		{ElicitationSurfaceNotification, uv.Rect(0, 0, 70, 18)},
		{ElicitationSurfaceConversation, uv.Rect(0, 22, 110, 22)},
	} {
		dialog.selectSurface(c.surface)
		surfaces := NewFrameSurfaces()
		renderElicitationIn(frame, dialog, &surfaces, c.bounds, true)
		field := surfaces.Surface(SurfaceIdModalBody{}).Rect
		if c.surface == ElicitationSurfaceNotification {
			notificationField = field
		} else {
			conversationField = field
		}
	}
	dialog.selectSurface(ElicitationSurfaceNotification)
	dialog.handleMouse(tea.MouseClickMsg{X: notificationField.Min.X + 1, Y: notificationField.Min.Y, Button: tea.MouseLeft})
	if surface, ok := dialog.pointerSurface(); !ok || surface != ElicitationSurfaceNotification {
		t.Fatalf("pointer surface = %v, %t", surface, ok)
	}
	dialog.selectSurface(ElicitationSurfaceConversation)
	if surface, ok := dialog.pointerSurface(); !ok || surface != ElicitationSurfaceNotification {
		t.Fatalf("pointer surface after switching = %v, %t", surface, ok)
	}
	dialog.selectSurface(ElicitationSurfaceNotification)
	dialog.handleMouse(tea.MouseReleaseMsg{X: notificationField.Min.X + 1, Y: notificationField.Min.Y, Button: tea.MouseLeft})
	if value, ok := dialog.values[0].(*fieldValueBoolean); !ok || !value.Value {
		t.Fatalf("value = %s", elFieldValueDebug(dialog.values[0]))
	}
	dialog.scrollMessage(3)
	notificationScroll := dialog.view.messageScroll
	if notificationScroll <= 0 {
		t.Fatal("the notification did not scroll")
	}
	dialog.selectSurface(ElicitationSurfaceConversation)
	if dialog.view.messageScroll != 0 {
		t.Fatalf("conversation scroll = %d", dialog.view.messageScroll)
	}
	if !dialog.componentHandlesMouseAt(conversationField.Min.X+1, conversationField.Min.Y) {
		t.Fatal("the conversation field does not take the click")
	}
	elClickCellAt(dialog, conversationField.Min.X+1, conversationField.Min.Y, time.Now())
	if value, ok := dialog.values[0].(*fieldValueBoolean); !ok || value.Value {
		t.Fatalf("value = %s", elFieldValueDebug(dialog.values[0]))
	}
	dialog.selectSurface(ElicitationSurfaceNotification)
	if dialog.view.messageScroll != notificationScroll {
		t.Fatalf("notification scroll = %d, want %d", dialog.view.messageScroll, notificationScroll)
	}
	// Hard-won: a882023b6: a notification-only draft restored its scroll into the conversation slot.
	// Hard-won: 4c23909e0: the conversation's later render overwrote the notification viewport in the saved draft.
	dialog.selectSurface(ElicitationSurfaceConversation)
	stored, err := json.Marshal(dialog.draft())
	if err != nil {
		t.Fatal(err)
	}
	var draft ElicitationDraft
	if err := json.Unmarshal(stored, &draft); err != nil {
		t.Fatal(err)
	}
	restored := elicitationDialogFromDraft(*dialog.request(), draft)
	if restored == nil {
		t.Fatal("the draft does not restore")
	}
	restored.selectSurface(ElicitationSurfaceNotification)
	if restored.view.messageScroll != notificationScroll {
		t.Fatalf("restored notification scroll = %d, want %d", restored.view.messageScroll, notificationScroll)
	}
	restored.selectSurface(ElicitationSurfaceConversation)
	if restored.view.messageScroll != 0 {
		t.Fatalf("restored conversation scroll = %d", restored.view.messageScroll)
	}
	elAssertResponse(t, elKey(dialog, tea.KeyEnter, 0),
		elAccept(map[string]core.ElicitationValue{"question_0": core.ElicitationValueBoolean(false)}))
}

func TestAntigravityElicitationPresentsChoicesAndOtherOnOnePageLikeCodex(t *testing.T) {
	request, err := core.ElicitationRequestFromACPParams("agy-questions", []byte(`{
		"sessionId": "session-1",
		"mode": "form",
		"message": "The agent has 2 questions.",
		"requestedSchema": {
			"type": "object",
			"properties": {
				"q1": {
					"type": "string",
					"title": "Which cache?",
					"oneOf": [
						{"const": "opt_redis", "title": "Redis"},
						{"const": "opt_memcached", "title": "Memcached"}
					]
				},
				"q1_other": {
					"type": "string",
					"title": "Other",
					"description": "Optional free-form answer to: Which cache?"
				},
				"q2": {
					"type": "array",
					"title": "Which targets?",
					"items": {
						"anyOf": [
							{"const": "t_linux", "title": "Linux"},
							{"const": "t_macos", "title": "macOS"}
						]
					}
				},
				"q2_other": {
					"type": "string",
					"title": "Other",
					"description": "Optional free-form answer to: Which targets?"
				}
			}
		}
	}`))
	if err != nil {
		t.Fatal(err)
	}

	dialog := newElicitationDialog(request)
	if len(dialog.displayFields) != 2 {
		t.Fatalf("qN and qN_other must share one page per question, got %d", len(dialog.displayFields))
	}

	firstPage := elRendered(dialog)
	for _, want := range []string{"Redis", "Memcached", "Other"} {
		if !strings.Contains(firstPage, want) {
			t.Fatalf("the first page lacks %q:\n%s", want, firstPage)
		}
	}

	// Move past the two prefilled options to Other, type a free-form answer,
	// and advance directly to question 2 without selecting a prefilled option.
	elKey(dialog, tea.KeyDown, 0)
	elKey(dialog, tea.KeyDown, 0)
	dialog.paste("Valkey")
	elAssertResponse(t, elKey(dialog, tea.KeyEnter, 0), nil)
	if dialog.currentQuestion != 1 {
		t.Fatalf("question %d", dialog.currentQuestion)
	}

	// On multi-select question 2, move to Other and submit a free-form answer.
	elKey(dialog, tea.KeyEnd, 0)
	dialog.paste("FreeBSD")
	answer := elKey(dialog, tea.KeyEnter, 0)
	if answer == nil {
		t.Fatal("submitting the last question answers the form")
	}

	expected := elAccept(map[string]core.ElicitationValue{
		"q1_other": core.ElicitationValueString("Valkey"),
		"q2_other": core.ElicitationValueString("FreeBSD"),
	})
	elAssertResponse(t, answer, expected)
	harness, harnessErr := dialog.request().HarnessResponse(*answer)
	if harnessErr != nil || !harness.Equal(*expected) {
		t.Fatalf("harness response = %s", elResultResponseDebug(harness, harnessErr))
	}
}

func TestPreviewKeepsLargeOptionsAndPreviewOutOfCellGrid(t *testing.T) {
	options := make([]core.ElicitationOption, 5000)
	for i := range options {
		options[i] = core.ElicitationOption{Value: fmt.Sprintf("v%d", i), Title: fmt.Sprintf("Option %d", i)}
	}
	long := strings.Repeat("x\n", 20000)
	options[0].Preview = &long
	request := elRequest(core.ElicitationFieldKindSingleSelect{Options: options}, false)
	preview := ElicitationPreview(request, nil, 100)
	if h := preview.Buffer.Bounds().Dy(); h > 10 {
		t.Fatalf("cell grid has %d rows for request-derived options", h)
	}
	if len(preview.Focus) < len(options) {
		t.Fatalf("only %d focus rows for %d options", len(preview.Focus), len(options))
	}

	var text strings.Builder
	for _, line := range preview.Focus {
		text.WriteString(line.String())
	}
	if got := strings.Count(text.String(), "x"); got != 20000 {
		t.Fatalf("option Preview retained %d of 20000 characters", got)
	}
	if !strings.Contains(text.String(), "Option 4999") {
		t.Fatal("last option is missing")
	}
}

func TestCancelledOptionPressDoesNotRenewTheRepeatWindow(t *testing.T) {
	dialog := newElicitationDialog(elPairedRequest(1, true))
	column, row := elLabelCell(t, dialog, "Alpha")
	start := time.Unix(1_700_000_000, 0)
	alphaPicked := func() bool {
		return dialog.values[dialog.displayFields[0].field].(*fieldValueMulti).Selected.contains(0)
	}
	elClickCellAt(dialog, column, row, start)
	if !alphaPicked() {
		t.Fatal("first click did not pick Alpha")
	}
	// A press on the option dragged off and released back over it is no
	// click: the form cancels it, so the repeat window must not restart.
	dialog.handleMouseAt(tea.MouseClickMsg{X: column, Y: row, Button: tea.MouseLeft}, start.Add(DoubleClickInterval*2/5))
	dialog.handleMouseAt(tea.MouseMotionMsg{X: 0, Y: 0, Button: tea.MouseLeft}, start.Add(DoubleClickInterval*3/5))
	dialog.handleMouseAt(tea.MouseReleaseMsg{X: column, Y: row, Button: tea.MouseLeft}, start.Add(DoubleClickInterval*4/5))
	// A deliberate click after the pick's own window acts.
	elClickCellAt(dialog, column, row, start.Add(DoubleClickInterval*6/5))
	if alphaPicked() {
		t.Fatal("click after the pick's window was swallowed")
	}
}

func TestBurstGuardProbeDoesNotExtendTheRepeatWindow(t *testing.T) {
	dialog := newElicitationDialog(elPairedRequest(1, true))
	column, row := elLabelCell(t, dialog, "Alpha")
	start := time.Unix(1_700_000_000, 0)
	elClickCellAt(dialog, column, row, start)
	origin := dialog.view.lastOptionClick
	if origin == nil || !origin.at.Equal(start) {
		t.Fatalf("click did not arm the burst at %v: %#v", start, origin)
	}
	probe := start.Add(DoubleClickInterval * 3 / 4)
	for range 3 {
		if !dialog.view.absorbsNearbyAction(column, row, probe) {
			t.Fatal("nearby probe did not see the burst")
		}
		if !origin.at.Equal(start) {
			t.Fatalf("probe extended burst from %v to %v", start, origin.at)
		}
	}
	// Past the original window the same click acts, even though probes saw it.
	elClickCellAt(dialog, column, row, start.Add(DoubleClickInterval*6/5))
	if picked := dialog.values[dialog.displayFields[0].field].(*fieldValueMulti).Selected.contains(0); picked {
		t.Fatal("probe extended the burst window")
	}
}

func TestFreeTextRowClickArmsBurstGuardForNearbyActions(t *testing.T) {
	for _, multi := range []bool{false, true} {
		name := "single-select alternative"
		if multi {
			name = "multi-select custom row"
		}
		t.Run(name, func(t *testing.T) {
			request := elPairedRequest(1, multi)
			request.Fields[1].Description = nil
			if multi {
				kind := request.Fields[0].Kind.(core.ElicitationFieldKindMultiSelect)
				for i := range kind.Options {
					kind.Options[i].Description = nil
				}
				request.Fields[0].Kind = kind
			} else {
				kind := request.Fields[0].Kind.(core.ElicitationFieldKindSingleSelect)
				for i := range kind.Options {
					kind.Options[i].Description = nil
				}
				request.Fields[0].Kind = kind
			}
			dialog := newElicitationDialog(request)
			base := time.Unix(1_700_000_000, 0)
			buffer := elRenderedInPane(dialog, 40, 12)
			otherX, otherY := -1, -1
			confirmRow := -1
			for row := range buffer.Height() {
				line := elBufferRow(buffer, row, 0, buffer.Width())
				if x, ok := elFind(line, "Other"); ok && otherY < 0 {
					otherX, otherY = x, row
				}
				if _, ok := elFind(line, "Confirm"); ok && confirmRow < 0 {
					confirmRow = row
				}
			}
			if otherX < 0 || confirmRow < 0 {
				t.Fatalf("Other or Confirm not rendered:\n%s", elBufferText(buffer))
			}
			if confirmRow-otherY > 1 || otherY-confirmRow > 1 {
				t.Fatalf("Confirm row %d is not beside Other row %d:\n%s", confirmRow, otherY, elBufferText(buffer))
			}
			if response := elClickCellAt(dialog, otherX, otherY, base); response != nil {
				t.Fatalf("Other click answered: %v", response)
			}
			if dialog.view.lastOptionClick == nil {
				t.Fatal("free-text row click did not arm the burst guard")
			}
			elRenderedInPane(dialog, 40, 12)
			// A quick second click on the action beside the reflowed row is
			// absorbed; it must not open the unanswered-questions page.
			actionX, actionY := otherX, confirmRow
			if response := elClickCellAt(dialog, actionX, actionY, base.Add(DoubleClickInterval/2)); response != nil {
				t.Fatalf("quick second click answered: %v", response)
			}
			if dialog.error != nil || dialog.confirmingUnanswered {
				t.Fatalf("quick second click ran the action: error=%v confirming=%t", dialog.error, dialog.confirmingUnanswered)
			}
			if response := elClickCellAt(dialog, actionX, actionY, base.Add(DoubleClickInterval*2)); response != nil {
				t.Fatalf("deliberate action answered: %v", response)
			}
			if !dialog.confirmingUnanswered {
				t.Fatal("deliberate click on the action beside the free-text row did nothing")
			}
		})
	}
}

func TestPageChangeClickArmsBurstGuardForReplacedControls(t *testing.T) {
	dialog := newElicitationDialog(elPairedRequest(2, false))
	base := time.Unix(1_700_000_000, 0)
	nextX, nextY := elLabelCell(t, dialog, "Next")
	if response := elClickCellAt(dialog, nextX, nextY, base); response != nil {
		t.Fatalf("Next answered: %v", response)
	}
	if dialog.currentQuestion != 1 {
		t.Fatalf("Next moved to question %d", dialog.currentQuestion)
	}
	if dialog.view.lastOptionClick == nil {
		t.Fatal("Next click did not arm the burst guard")
	}
	elRenderedInPane(dialog, 110, 22)
	// The action row is now question 2's Confirm; a quick double-click on the
	// Next cell must not confirm it or show the unanswered-questions page.
	if response := elClickCellAt(dialog, nextX, nextY, base.Add(DoubleClickInterval/2)); response != nil {
		t.Fatalf("quick second click answered: %v", response)
	}
	if dialog.confirmingUnanswered || dialog.currentQuestion != 1 {
		t.Fatal("quick second click activated the replaced action")
	}
	if response := elClickCellAt(dialog, nextX, nextY, base.Add(DoubleClickInterval*2)); response != nil {
		t.Fatalf("Confirm answered: %v", response)
	}
	if !dialog.confirmingUnanswered {
		t.Fatal("Confirm did not open the unanswered-questions page")
	}
	elRenderedInPane(dialog, 110, 22)
	// The confirmation page replaced the action row too; a quick second click
	// on the same cell must not submit the answer.
	if response := elClickCellAt(dialog, nextX, nextY, base.Add(DoubleClickInterval*2+DoubleClickInterval/2)); response != nil {
		t.Fatalf("quick click on the confirmation page answered: %v", response)
	}
	if !dialog.confirmingUnanswered {
		t.Fatal("quick click left the unanswered-questions page")
	}
	if response := elClickCellAt(dialog, nextX, nextY, base.Add(DoubleClickInterval*4)); response == nil {
		t.Fatal("deliberate click on the confirmation page did not answer")
	}
}

func TestBurstGuardAllowsNearbyCompanionEditor(t *testing.T) {
	request := elPairedRequest(1, false)
	request.Fields[1].Description = nil
	detailFor := "alpha"
	request.Fields[1].CustomAnswerOption = &detailFor
	optionValue := "alpha"
	request.Fields[1].CustomAnswerOption = &optionValue
	kind := request.Fields[0].Kind.(core.ElicitationFieldKindSingleSelect)
	for i := range kind.Options {
		kind.Options[i].Description = nil
	}
	request.Fields[0].Kind = kind
	state := activeTestSnapshotChat()
	state.syncElicitation([]core.ElicitationRequest{request})
	active := &ActiveChat{ChatState: state}
	if !active.SelectElicitationRequest(request.ID) {
		t.Fatal("request did not open")
	}
	dialog := active.elicitation
	buffer := elRenderedInPane(dialog, 110, 22)
	otherRow := -1
	for y := range buffer.Height() {
		if strings.Contains(elBufferRow(buffer, y, 0, buffer.Width()), "Alpha") {
			otherRow = y
			break
		}
	}
	if otherRow < 0 {
		t.Fatal("Alpha row not drawn")
	}
	control := dialog.view.form.core.control(elicitationControlField(0))
	if control == nil {
		t.Fatal("choice list not registered")
	}
	column := control.area.Min.X + 2
	now := time.Now()
	if response := elClickCellAt(dialog, column, otherRow, now); response != nil {
		t.Fatal("option click answered")
	}
	if dialog.view.lastOptionClick == nil {
		t.Fatal("option pick did not arm the guard")
	}
	custom := *dialog.displayFields[0].custom
	if !dialog.activeCustomFields.contains(custom) {
		t.Fatal("option companion was not activated")
	}
	input := dialog.values[custom].(*fieldValueText)
	input.Input.SetValue("abcd")
	input.Input.SetCursor(4)
	elRenderedInPane(dialog, 110, 22)
	control = dialog.view.form.core.control(elicitationControlField(0))
	if control == nil || control.editorArea.Empty() {
		t.Fatal("companion editor not registered")
	}
	at := control.editorArea.Min
	if at.X != column || at.Y != otherRow+1 {
		t.Fatalf("editor must be within one cell: Other=(%d,%d), editor=%v", column, otherRow, at)
	}
	if dialog.burstClick(dialog.surface, at.X, at.Y, now.Add(DoubleClickInterval/2)) == burstClickAbsorb {
		t.Fatal("early guard swallowed the companion editor")
	}
	press := tea.MouseClickMsg{X: at.X, Y: at.Y, Button: tea.MouseLeft}
	if !active.ComponentHandlesMouse(press) {
		t.Fatal("companion editor did not own its click")
	}
	dialog.handleMouseAt(press, now.Add(DoubleClickInterval/2))
	dialog.handleMouseAt(tea.MouseReleaseMsg{X: at.X, Y: at.Y, Button: tea.MouseLeft}, now.Add(DoubleClickInterval/2))
	if input.Input.Cursor() != 0 {
		t.Fatalf("companion click left cursor at %d", input.Input.Cursor())
	}
}

func TestElicitationPromptMarkdownMatchesPreviewAndSelection(t *testing.T) {
	dialog := elPlanReviewMessage("Use **this** `plan`.")
	if screen := elRendered(dialog); !strings.Contains(screen, "Use this plan.") {
		t.Fatal(screen)
	}
	if got := dialog.displayedMessageText(); got != "Use this plan." {
		t.Fatalf("selection text = %q", got)
	}
	if got := ElicitationPreview(dialog.req, nil, 80).Message[0]; got.Text != "Use this plan." || got.Paint.String() != got.Text {
		t.Fatalf("preview = %+v", got)
	}
}

// Text an agent, an MCP server or the guardian model wrote reaches the
// dialog raw: an escape sequence in it draws nothing, neither its ESC nor its
// payload, and a bidirectional control cannot reorder what the person reads.
// The form keeps its identity as received, so its draft still matches the
// pending request.
func TestElicitationDialogDrawsEscapeSequencesInUntrustedTextAsNothing(t *testing.T) {
	escapes := "\x1b]0;OSC-TITLE\x07\x1b[31;1mred\x1b[0m\x1bP1;2|DCS-BODY\x1b\\\x1b_APC-BODY\x1b\\\u202eevil"
	high := core.RiskLevelHigh
	for _, c := range []struct {
		label      string
		permission bool
		message    string
	}{
		{"tool permission", true,
			core.DeniedEscalationPreface(&high, "rationale "+escapes+" from tool output") +
				"Codex requests permission:\nRun action" + escapes},
		{"agent question", false, "Question message" + escapes},
	} {
		parse := func() core.ElicitationRequest {
			request := elFromParams(t, "escape-"+c.label, map[string]any{
				"mode": "form", "sessionId": "session-1",
				"message": c.message,
				"requestedSchema": map[string]any{"type": "object", "title": "Form title" + escapes, "required": []any{"choice"}, "properties": map[string]any{
					"choice": map[string]any{"type": "string", "title": "Field title" + escapes, "description": "Field description" + escapes, "oneOf": []any{
						map[string]any{"const": "yes" + escapes, "title": "Option title" + escapes},
						map[string]any{"const": "no", "title": "No"},
					}},
				}},
			})
			if c.permission {
				request.ToolPermission = &core.ToolPermissionForm{}
			}
			return request
		}
		// Parsed twice, so a display copy that shares the request's storage
		// cannot make the identity checks below compare a request with itself.
		request, received := parse(), parse()
		dialog := newElicitationDialog(request)
		drawn := elBufferText(elRenderedInPane(dialog, 200, 30))
		for _, leaked := range []string{"OSC-TITLE", "[31;1m", "[0m", "DCS-BODY", "APC-BODY", "\u202e", "\x1b"} {
			if strings.Contains(drawn, leaked) {
				t.Errorf("%s: dialog draws %q:\n%s", c.label, leaked, drawn)
			}
			if strings.Contains(dialog.displayedMessageText(), leaked) {
				t.Errorf("%s: dialog copies %q:\n%s", c.label, leaked, dialog.displayedMessageText())
			}
		}
		visible := []string{"Field titlered", "Field descriptionred", "Option titlered"}
		if c.permission {
			visible = append(visible, "rationale redevil from tool output", "Run actionred")
		} else {
			visible = append(visible, "Question messagered")
		}
		for _, text := range visible {
			if !strings.Contains(drawn, text) {
				t.Errorf("%s: dialog lost %q:\n%s", c.label, text, drawn)
			}
		}
		// The answer and the draft carry the request as it arrived.
		if !dialog.request().Equal(&received) {
			t.Errorf("%s: dialog identity is not the received request", c.label)
		}
		elKey(dialog, ' ', 0)
		response := elKey(dialog, tea.KeyEnter, 0)
		if response == nil || response.Content["choice"] != core.ElicitationValueString("yes"+escapes) {
			t.Errorf("%s: answer lost the option value as received: %s", c.label, elOptionResponseDebug(response))
		}
		saved := newElicitationDialog(request).draft()
		data, err := json.Marshal(saved)
		if err != nil {
			t.Fatal(err)
		}
		var restored ElicitationDraft
		if err := json.Unmarshal(data, &restored); err != nil {
			t.Fatal(err)
		}
		if !restored.Matches(&received) || elicitationDialogFromDraft(received, restored) == nil {
			t.Errorf("%s: saved draft no longer matches the pending request", c.label)
		}
	}
}
