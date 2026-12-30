// Port of mj-tui/src/setup/render.rs.

package tui

import (
	"fmt"
	"math"
	"math/bits"
	"slices"
	"strings"

	uv "github.com/charmbracelet/ultraviolet"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// settingGutter is the indent in front of every setting row.
const settingGutter = "  "

// preferredSize is the dialog size the draft's widest and tallest page
// needs, clamped to what Settings ever draws.
func preferredSize(draft any) SetupSize {
	maxWidth := 0
	maxHeight := 20
	var walk func(path []string)
	walk = func(path []string) {
		value, ok := setupLookup(draft, path)
		if !ok {
			return
		}
		paths := client.VisiblePaths(path, value)
		maxWidth = max(maxWidth, chat.RawLine(client.Breadcrumb(path, draft)).Width())
		// Rust's height is a u16 and saturates there.
		maxHeight = max(maxHeight, min(min(len(client.PagePlan(path, value, paths)), math.MaxUint16)+10, math.MaxUint16))
		for _, childPath := range paths {
			key := ""
			if len(childPath) > 0 {
				key = childPath[len(childPath)-1]
			}
			parent := slices.Clone(childPath[:max(len(childPath)-1, 0)])
			child, ok := setupLookup(draft, childPath)
			if !ok {
				continue
			}
			parentValue, ok := setupLookup(draft, parent)
			if !ok {
				parentValue = value
			}
			name := client.RowLabel(parent, parentValue, key, child)
			summary := rowSummary(parent, key, child, draft, nil)
			if _, isBool := setupValueBool(child); !setupValueIsObject(child) && !setupValueIsArray(child) && !isBool &&
				len(client.Choices(client.StoragePath(childPath), draft)) == 0 {
				if runes := []rune(summary); len(runes) > 24 {
					summary = string(runes[:24])
				}
			}
			// The gutter, the name, the gap the value is pushed away by, and
			// the trailing column the row ends with.
			line := settingGutter + name + "    " + summary + " "
			maxWidth = max(maxWidth, chat.RawLine(line).Width())
			// `interface` resolves to the draft root, which holds most of the
			// settings its page gathers; the prefix has its own nested
			// mapping.
			if (setupValueIsObject(child) || setupValueIsArray(child)) && !slices.Equal(childPath, []string{"review"}) {
				walk(childPath)
			}
		}
	}
	walk([]string{})
	// The page's own actions stack in a column at its right edge, so the
	// dialog is as wide as the widest page body plus that column. Back and
	// the commit sit in the footer row instead and take no width here.
	column := 0
	for _, label := range []l10n.Text{"Add", "Add machine", "Create", "Remove", "Detect profiles", "Detect runtimes", "Apply"} {
		column = max(column, chat.RawLine(label.T()).Width()+4)
	}
	column += chat.ButtonColumnBodyGap
	maxWidth += column
	return SetupSize{
		// The body, its gap to the column, the column, and the inner margin.
		width: min(max(min(maxWidth+4, math.MaxUint16), 64), 96),
		// One extra row over the page body for the footer action row.
		height: min(max(min(maxHeight+1, math.MaxUint16), 21), 33),
	}
}

// setupWarning is the style of a refused value or a missing runtime.
func setupWarning() chat.Style {
	return chat.Style{}.Foreground(chat.ThemePalette().Warning)
}

// setupNoticeIndicator is the last row of a notice that outgrew the dialog:
// how many of its lines sit above and below the window, and the keys that
// move the window.
func setupNoticeIndicator(above, below int) string {
	switch {
	case above == 0:
		return l10n.Count(below, "%d more line below · PgDn scrolls", "%d more lines below · PgDn scrolls", below)
	case below == 0:
		return l10n.Count(above, "%d line above · PgUp scrolls", "%d lines above · PgUp scrolls", above)
	default:
		return l10n.F("%d above · %d below · PgUp/PgDn scroll", above, below)
	}
}

// setupEditorRows is the prompt and the field that name a new entry.
const setupEditorRows = 2

// setupHeaderRows is how many of the want rows of text above a Settings body
// are drawn, and of the blank rows after them, when room rows are left above
// the buttons. The body keeps bodyRows of them, or all when there are fewer.
func setupHeaderRows(room, want, bodyRows int) (rows, gap int) {
	spare := max(room-bodyRows, 0)
	rows = min(want, spare)
	return rows, min(spare-rows, 1)
}

// renderSetup draws the Settings dialog.
func renderSetup(frame *chat.Frame, area uv.Rectangle, dashboard *DashboardState, dialog *SetupDialog, surfaces *chat.FrameSurfaces) {
	popup := centeredModalFixed(frame, surfaces, dialog.preferredWidth, dialog.preferredHeight, area)
	if review := dialog.reviewEditor; review != nil {
		renderReviewSettings(frame, popup, review, dialog.saving)
		return
	}
	inner := chat.RectInner(popup, chat.Margin{Horizontal: 2, Vertical: 1})
	if dialog.managedSetup != nil {
		renderManagedSetup(frame, popup, inner, dialog)
		return
	}
	if dialog.search != nil {
		renderSetupSearch(frame, popup, inner, dialog)
		return
	}
	if dialog.report != nil {
		renderReport(frame, popup, inner, dialog)
		return
	}
	form := &dialog.form
	form.BeginFrame()
	_, comboOpen := dialog.combo.OpenID()
	title := dismissibleModalTitle(&form.Form, popup, l10n.T("Settings"), chat.Title(true), !dialog.saving && !comboOpen)
	frame.RenderWidget(
		chat.Modal().WithTitle(title).WithTitleBottom(chat.RawLine(l10n.T(" ↑/↓ move · Enter apply/open · Tab moves · Esc back "))),
		popup,
	)
	footerRow := chat.DialogShellLayout(inner, 0).Actions
	help := chat.NewParagraph(chat.RawText(client.PageHelp(dialog.path, dialog.draft))).
		WithWrap(chat.Wrap{Trim: false}).
		WithStyle(chat.Muted())
	helpRows := min(max(min(help.LineCount(inner.Dx()), math.MaxUint16), 2), max(inner.Dy()/3, 2))
	breadcrumbRows := min(len(dialog.path), 1)
	// The rows the page keeps under its header.
	pageRows := 1
	if dialog.editor != nil {
		pageRows = setupEditorRows
	}
	room := footerRow.Min.Y - inner.Min.Y
	// A notice gets a row for its text and one for more text or the
	// hidden-lines indicator, once the page has a row.
	var notice chat.Paragraph
	noticeLines := 0
	if dialog.notice != nil {
		notice = chat.NewParagraph(chat.RawText(*dialog.notice)).WithWrap(chat.Wrap{Trim: false})
		noticeLines = notice.LineCount(inner.Dx())
	}
	noticeFloor := min(noticeLines, 2, max(room-1, 0))
	headerRows, headerGap := setupHeaderRows(room-noticeFloor, breadcrumbRows+helpRows, pageRows)
	breadcrumbRows = min(breadcrumbRows, headerRows)
	if breadcrumbRows > 0 {
		frame.RenderWidget(
			chat.StyledLine(client.Breadcrumb(dialog.path, dialog.draft), chat.Title(true)),
			uv.Rect(inner.Min.X, inner.Min.Y, inner.Dx(), breadcrumbRows),
		)
	}
	frame.RenderWidget(help, uv.Rect(inner.Min.X, inner.Min.Y+breadcrumbRows, inner.Dx(), headerRows-breadcrumbRows))
	top := inner.Min.Y + headerRows + headerGap
	noticeRows := min(noticeLines, max(noticeFloor, footerRow.Min.Y-top-2))
	// A notice taller than the rows it gets scrolls in place: its last row is
	// the hidden-lines indicator, unless it has only the one row.
	noticeTextRows := noticeRows
	if noticeLines > noticeRows && noticeRows > 1 {
		noticeTextRows--
	}
	dialog.noticeMaxScroll = 0
	if noticeTextRows > 0 {
		dialog.noticeMaxScroll = noticeLines - noticeTextRows
	}
	dialog.noticeScroll = min(max(dialog.noticeScroll, 0), dialog.noticeMaxScroll)
	dialog.noticeArea = uv.Rect(inner.Min.X, footerRow.Min.Y-noticeRows, inner.Dx(), noticeRows)
	band := uv.Rect(inner.Min.X, top, inner.Dx(), max(footerRow.Min.Y-(top+noticeRows), 0))
	pageActions := dialog.pageActions()
	split := splitPage(form, band, pageActions)
	body, column := split.Body, split.Actions
	var expanded *uv.Rectangle
	var pathPopup *setupPathPopup
	var initial SetupControl
	if editor := dialog.editor; editor != nil {
		viewport := form.Viewport(body, setupEditorRows, &chat.RowRange{Start: 1, End: setupEditorRows})
		frame.RenderWidget(chat.RawLine(client.AddPrompt(editor.path)), viewport.Row(0, 1))
		chat.TextFieldRender(frame, viewport.Row(1, 1), editor.input.text(), &form.Form, SetupControlField)
		initial = SetupControlField
	} else {
		bounds := uv.Rect(inner.Min.X, inner.Min.Y, inner.Dx(), max(footerRow.Min.Y-inner.Min.Y, 0))
		expanded, pathPopup = renderControls(frame, bounds, body, dashboard, dialog, form)
		initial = SetupControlSave
		if isSubagentCategoryPage(dialog.path) {
			initial = SetupControlAdd
		}
		for _, control := range dialog.descriptors {
			if _, readOnly := control.kind.(SettingKindReadOnly); !readOnly {
				initial = control.id
				break
			}
		}
	}
	if comboOpen {
		form.RenderActionsStackedInert(frame, column, pageActions, chat.ColumnAlignRight)
		form.RenderActionsInert(frame, footerRow, dialog.footerActions())
	} else {
		form.RenderActionsStacked(frame, column, pageActions, chat.ColumnAlignRight)
		form.RenderActions(frame, footerRow, dialog.footerActions())
	}
	if noticeRows > 0 {
		area := dialog.noticeArea
		frame.RenderWidget(notice.WithScroll(dialog.noticeScroll, 0), uv.Rect(area.Min.X, area.Min.Y, area.Dx(), noticeTextRows))
		if noticeRows > noticeTextRows {
			indicate := setupNoticeIndicator(dialog.noticeScroll, dialog.noticeMaxScroll-dialog.noticeScroll)
			frame.RenderWidget(
				chat.StyledLine(indicate, chat.Muted()),
				uv.Rect(area.Min.X, area.Min.Y+noticeTextRows, area.Dx(), 1),
			)
		} else if dialog.noticeMaxScroll > 0 && area.Max.X < popup.Max.X-1 {
			// The one row has no room for the indicator, so a mark in the
			// blank column between it and the border says that other lines
			// are hidden.
			frame.RenderWidget(chat.StyledLine("…", chat.Muted()), uv.Rect(area.Max.X, area.Min.Y, 1, 1))
		}
	}
	// Popups draw last, above both the page controls and its action column.
	if openID, ok := dialog.combo.OpenID(); ok {
		if control, ok := dialog.descriptor(openID); ok {
			if _, isChoices := control.kind.(SettingKindChoices); isChoices && expanded != nil {
				renderCombo(frame, inner, *expanded, control, dialog, form, true)
			}
		}
	}
	if pathPopup != nil {
		if control, ok := dialog.descriptor(pathPopup.id); ok {
			if input := dialog.fieldOf(control.path).input.pathInput(); input != nil {
				bounds := uv.Rect(inner.Min.X, inner.Min.Y, inner.Dx(), max(footerRow.Min.Y-inner.Min.Y, 0))
				chat.PathFieldRenderWithin(frame, bounds, pathPopup.field, input, &form.Form, pathPopup.id)
			}
		}
	}
	form.EndFrame(initial)
}

// fieldOf is Rust's `fields[&path]`: the buffer a declared field always has.
func (d *SetupDialog) fieldOf(path []string) *PendingField {
	field, ok := d.fields.get(path)
	if !ok {
		panic(fmt.Sprintf("no field buffer for %v", path))
	}
	return field
}

func renderCombo(frame *chat.Frame, bounds uv.Rectangle, field uv.Rectangle, control *SettingControl, dialog *SetupDialog, form *chat.Dialog[SetupControl], expanded bool) {
	choices, ok := control.kind.(SettingKindChoices)
	if !ok {
		return
	}
	committed := dialog.choicePosition(control.path, choices.values)
	selected := dialog.combo.Selection(control.id, committed)
	rows := make([]chat.Line, 0, len(choices.values))
	for _, value := range choices.values {
		rows = append(rows, chat.RawLine(dialog.choiceLabel(control.path, value)))
	}
	value := ""
	if selected >= 0 && selected < len(choices.values) {
		value = dialog.choiceLabel(control.path, choices.values[selected])
	}
	openID, open := dialog.combo.OpenID()
	chat.ComboBoxRender(
		frame,
		bounds,
		field,
		value,
		rows,
		selected,
		choices.identity(control.path),
		expanded,
		!open || openID == control.id,
		l10n.T(" values · ↑/↓ select · Tab/Enter accept "),
		chat.PopupSideBelow,
		chat.ComboBoxDefaultMaxVisibleRows,
		&form.Form,
		control.id,
	)
}

// setupRowBlock is one block of a settings page: a heading or gap
// (index < 0), or a setting row and the notes under it.
type setupRowBlock struct {
	start int
	index int
	notes []chat.Line
}

// renderControls draws the page's setting rows and returns where an
// expanded combobox and a path completion popup are anchored, to draw them
// last.
func renderControls(frame *chat.Frame, bounds uv.Rectangle, body uv.Rectangle, dashboard *DashboardState, dialog *SetupDialog, form *chat.Dialog[SetupControl]) (*uv.Rectangle, *setupPathPopup) {
	if isSubagentCategoryPage(dialog.path) {
		return renderSubagentControls(frame, bounds, body, dialog, form)
	}
	var expanded *uv.Rectangle
	var pathPopup *setupPathPopup
	// Layout entries refer to descriptors; no separate interactive row
	// identity exists.
	var blocks []setupRowBlock
	at := 0
	paths := make([][]string, 0, len(dialog.descriptors))
	for _, control := range dialog.descriptors {
		paths = append(paths, slices.Clone(control.path))
	}
	for _, row := range client.PagePlan(dialog.path, dialog.current(), paths) {
		switch row := row.(type) {
		case client.PageRowGap:
			blocks = append(blocks, setupRowBlock{start: at, index: -1, notes: []chat.Line{chat.RawLine("")}})
			at++
		case client.PageRowHeading:
			blocks = append(blocks, setupRowBlock{start: at, index: -1, notes: []chat.Line{
				chat.StyledLine("  "+row.Value, chat.Muted().Add(chat.ModifierBold)),
			}})
			at++
		case client.PageRowSetting:
			index := row.Value
			control := &dialog.descriptors[index]
			key := control.path[len(control.path)-1]
			var notes []chat.Line
			if field, ok := dialog.fields.get(control.path); ok && field.err != nil {
				notes = append(notes, chat.WrapLines([]chat.Line{chat.StyledLine(*field.err, setupWarning())}, body.Dx())...)
			}
			if client.IsBuildCacheField(control.path, "enabled") {
				if preview := dialog.currentBuildCachePreview(); preview != nil {
					effective := l10n.T("Effective: On")
					if preview.OffReason != nil {
						effective = l10n.T("Effective: Off")
					}
					notes = append(notes, chat.StyledLine(effective, chat.Muted()))
				}
				if reason, ok := dialog.mbxUnavailable(); ok {
					notes = append(notes, chat.WrapLines([]chat.Line{chat.StyledLine(l10n.F("mbx: %s", reason), chat.Muted())}, body.Dx())...)
				}
			}
			if key == "archive_after_days" {
				if estimate, ok := dialog.archiveSpaceEstimate(); ok {
					notes = append(notes, chat.StyledLine(estimate, chat.Muted()))
				}
			}
			if slices.Equal(dialog.path, []string{"machines"}) {
				if note, ok := machineWithoutRuntimeNote(dashboard, dialog, key); ok {
					wrapped := chat.WrapLines([]chat.Line{chat.StyledLine(note, setupWarning())}, body.Dx())
					notes = append(notes, wrapped[:min(len(wrapped), machineNoteLines)]...)
				}
			}
			if form.IsFocused(control.id) {
				// A setting without help of its own would repeat the
				// generic hint, and one whose help is the page's would
				// repeat the page.
				help, specific := client.SpecificHelp(control.path)
				if specific && help != client.PageHelp(dialog.path, dialog.draft) {
					notes = append(notes, chat.WrapLines([]chat.Line{chat.StyledLine(help, chat.Muted())}, body.Dx())...)
				}
			}
			blocks = append(blocks, setupRowBlock{start: at, index: index, notes: notes})
			at += 1 + len(notes)
		}
	}
	tail := dialog.buildCachePolicyLines()
	if dialog.buildCacheUserManaged() {
		tail = append(tail, l10n.T("This machine's mbx installation owns its budgets. Mjolnir does not modify them."))
	}
	if stats, ok := dialog.buildCacheStatsLine(); ok {
		tail = append(tail, stats)
	}
	tailLines := make([]chat.Line, 0, len(tail))
	for _, line := range tail {
		tailLines = append(tailLines, chat.StyledLine(line, chat.Muted()))
	}
	tailLines = chat.WrapLines(tailLines, body.Dx())
	// What the machine answered comes first, set off from its settings.
	if check := dialog.machineCheckLines(body.Dx()); len(check) > 0 {
		tailLines = append(append([]chat.Line{chat.RawLine("")}, check...), tailLines...)
	}
	if slices.Equal(dialog.path, []string{"guardian"}) {
		tailLines = append(tailLines, guardianStatsLines(dialog.guardianStats, body.Dx())...)
	}
	focused, hasFocused := form.Focused()
	var focusedBlock *chat.RowRange
	for _, block := range blocks {
		if block.index >= 0 && hasFocused && dialog.descriptors[block.index].id == focused {
			focusedBlock = &chat.RowRange{Start: block.start, End: block.start + 1 + len(block.notes)}
			break
		}
	}
	viewport := form.Viewport(body, at+len(tailLines), focusedBlock)
	openID, comboOpen := dialog.combo.OpenID()
	for _, block := range blocks {
		if block.index < 0 {
			for i, note := range block.notes {
				frame.RenderWidget(note, viewport.Row(block.start+i, 1))
			}
			continue
		}
		control := &dialog.descriptors[block.index]
		enabled := !comboOpen || openID == control.id
		key := control.path[len(control.path)-1]
		value, ok := setupLookup(dialog.draft, control.path)
		if !ok {
			panic("a drawn setting exists")
		}
		parent := control.path[:len(control.path)-1]
		parentValue, ok := setupLookup(dialog.draft, parent)
		if !ok {
			panic("a drawn setting's page exists")
		}
		label := client.RowLabel(parent, parentValue, key, value)
		row := viewport.Row(block.start, 1)
		labelWidth := min(body.Dx()/2, 34)
		labelArea := uv.Rect(row.Min.X, row.Min.Y, min(labelWidth, row.Dx()), row.Dy())
		fieldArea := uv.Rect(row.Min.X+labelArea.Dx(), row.Min.Y, max(row.Dx()-labelArea.Dx(), 0), row.Dy())
		switch control.kind.(type) {
		case SettingKindPage:
			chat.ButtonRenderAligned(frame, row, label, enabled, &form.Form, control.id, chat.AlignmentLeft)
			var automatic *string
			if key == "build_cache" {
				if unavailable, ok := dialog.buildCacheRowUnavailable(); ok {
					automatic = &unavailable
				}
			}
			summary := rowSummary(dialog.path, key, value, dialog.draft, automatic)
			if slices.Equal(dialog.path, []string{"profiles"}) && dialog.savedIdentityMatches(key) {
				if status, ok := dashboard.profileLoginStatus(key); ok {
					label := status.Label()
					// The login itself is fine, but the account cannot be used.
					if quota := dashboard.quotas[key]; quota.AccountVerificationURL != nil {
						label, _ = quota.DisplayErrorLabel()
					}
					summary = fmt.Sprintf("%s  %s  ›", strings.TrimSuffix(summary, "  ›"), label)
				}
			}
			if slices.Equal(dialog.path, []string{"machines"}) {
				if _, ok := machineWithoutRuntimeNote(dashboard, dialog, key); ok {
					summary = l10n.T("No runtime") + "  ›"
				}
			}
			frame.RenderWidget(chat.StyledLine(summary, chat.Muted()), fieldArea)
		case SettingKindCheckbox:
			checked, _ := setupValueBool(value)
			chat.CheckboxRender(frame, row, label, checked, enabled, &form.Form, control.id)
		case SettingKindChoices:
			frame.RenderWidget(chat.RawLine(label), labelArea)
			renderCombo(frame, bounds, fieldArea, control, dialog, form, false)
			if dialog.combo.IsOpen(control.id) {
				area := fieldArea
				expanded = &area
			}
		case SettingKindField:
			frame.RenderWidget(chat.RawLine(label), labelArea)
			field := dialog.fieldOf(control.path)
			if !enabled {
				frame.RenderWidget(chat.RawLine(field.input.String()), fieldArea)
			} else if input := field.input.pathInput(); input != nil {
				chat.PathFieldRenderWithin(frame, bounds, fieldArea, input, &form.Form, control.id)
			} else {
				chat.TextFieldRender(frame, fieldArea, field.input.text(), &form.Form, control.id)
			}
			if input := field.input.pathInput(); enabled && form.IsFocused(control.id) && input != nil &&
				chat.PathFieldPopupRows(input) > 0 {
				pathPopup = &setupPathPopup{id: control.id, field: fieldArea}
			}
			if field.input.text().IsEmpty() {
				if hint, ok := dialog.emptyFieldHint(control.path); ok {
					frame.RenderWidget(chat.StyledLine(hint, chat.Muted().Add(chat.ModifierItalic)), fieldArea)
				}
			}
		case SettingKindManagedHarness:
			panic("managed chooser renders separately")
		case SettingKindRemoveEntry:
			panic("subagent remove renders in render_subagent_controls")
		case SettingKindReadOnly:
			frame.RenderWidget(chat.StyledLine(label, chat.Muted()), labelArea)
			summary, ok := dialog.buildCacheAutomaticLabel(key)
			if !ok {
				summary = rowSummary(dialog.path, key, value, dialog.draft, nil)
			}
			frame.RenderWidget(chat.StyledLine(summary, chat.Muted()), fieldArea)
		}
		for i, note := range block.notes {
			frame.RenderWidget(note, viewport.Row(block.start+1+i, 1))
		}
	}
	for i, note := range tailLines {
		frame.RenderWidget(note, viewport.Row(at+i, 1))
	}
	return expanded, pathPopup
}

// guardianPercent is `(part * 100 + total / 2) / total` over u128, 0 for no
// total.
func guardianPercent(part, total uint64) uint64 {
	if total == 0 {
		return 0
	}
	return guardianMulDivRound(part, 100, total)
}

// guardianMulDivRound is `(value * scale + total / 2) / total` over u128.
func guardianMulDivRound(value, scale, total uint64) uint64 {
	high, low := bits.Mul64(value, scale)
	low, carry := bits.Add64(low, total/2, 0)
	quotient, _ := bits.Div64(high+carry, low, total)
	return quotient
}

// guardianStatsLines is the Guardian page's statistics block: the totals,
// then each provider's share of local (Wolf) and Stage 2 reviews as a bar.
func guardianStatsLines(state GuardianStatsState, width int) []chat.Line {
	lines := []chat.Line{
		chat.RawLine(""),
		chat.StyledLine(l10n.T("Local classifier stats"), chat.Muted().Add(chat.ModifierBold)),
	}
	var stats core.GuardianStats
	switch state := state.(type) {
	case GuardianStatsStateIdle, GuardianStatsStateLoading:
		return append(lines, chat.RawLine(l10n.T("Loading Guardian stats…")))
	case GuardianStatsStateFailed:
		return append(lines, chat.WrapLines([]chat.Line{chat.RawLine(l10n.F("Guardian stats: %s", state.message))}, width)...)
	case GuardianStatsStateLoaded:
		if state.stats.TotalReviews == 0 {
			return append(lines, chat.RawLine(l10n.T("No Guardian reviews recorded yet.")))
		}
		stats = state.stats
	}
	latency := func(scored uint64, p50 *uint64, average *float64) string {
		if scored == 0 || p50 == nil || average == nil {
			return "—"
		}
		return l10n.F("p50 %d ms · avg %.0f ms", *p50, *average)
	}
	local := guardianPercent(stats.LocalReviews, stats.TotalReviews)
	summary := l10n.Count(stats.TotalReviews, "%d review · Local %d%% · Stage 2 %d%% · %s",
		"%d reviews · Local %d%% · Stage 2 %d%% · %s",
		stats.TotalReviews, local, 100-local,
		latency(stats.LocalScored, stats.P50LocalLatencyMs, stats.AvgLocalLatencyMs))
	lines = append(lines, chat.WrapLines([]chat.Line{chat.RawLine(summary)}, width)...)
	localGlyph, stage2Glyph := "█", "▓"
	if chat.ASCII() {
		localGlyph, stage2Glyph = "#", ":"
	}
	palette := chat.ThemePalette()
	localStyle := chat.Style{}.Foreground(palette.Success)
	stage2Style := chat.Style{}.Foreground(palette.Warning)
	lines = append(lines, chat.LineFrom(
		chat.StyledSpan(localGlyph, localStyle),
		chat.RawSpan(" "+l10n.T("Local (Wolf)")+"  "),
		chat.StyledSpan(stage2Glyph, stage2Style),
		chat.RawSpan(" "+l10n.T("Stage 2")),
	))
	for _, provider := range stats.Providers {
		if provider.TotalReviews == 0 {
			continue
		}
		local := guardianPercent(provider.LocalReviews, provider.TotalReviews)
		details := l10n.Count(provider.TotalReviews, "%s · %d review · Local %d%% · Stage 2 %d%% · %s",
			"%s · %d reviews · Local %d%% · Stage 2 %d%% · %s",
			provider.DisplayName, provider.TotalReviews, local, 100-local,
			latency(provider.LocalScored, provider.P50LocalLatencyMs, provider.AvgLocalLatencyMs))
		lines = append(lines, chat.WrapLines([]chat.Line{chat.RawLine(details)}, width)...)
		barWidth := min(width, 40)
		localCells := min(int(guardianMulDivRound(provider.LocalReviews, uint64(barWidth), provider.TotalReviews)), barWidth)
		if barWidth >= 2 && provider.LocalReviews > 0 && provider.Stage2Reviews > 0 {
			localCells = min(max(localCells, 1), barWidth-1)
		}
		lines = append(lines, chat.LineFrom(
			chat.StyledSpan(strings.Repeat(localGlyph, localCells), localStyle),
			chat.StyledSpan(strings.Repeat(stage2Glyph, barWidth-localCells), stage2Style),
		))
	}
	return lines
}

// setupPathPopup is the focused path field whose completion popup draws
// last: its control and its field area (Rust's `(SetupControl, Rect)`).
type setupPathPopup struct {
	id    SetupControl
	field uv.Rectangle
}

// SubagentRowControls are the controls of one subagent entry.
type SubagentRowControls struct {
	index  int
	model  *SettingControl
	effort *SettingControl
	remove *SettingControl
}

func renderSubagentValue(frame *chat.Frame, bounds uv.Rectangle, fieldArea uv.Rectangle, control *SettingControl, dialog *SetupDialog, form *chat.Dialog[SetupControl], expanded **uv.Rectangle) {
	openID, open := dialog.combo.OpenID()
	enabled := !open || openID == control.id
	switch control.kind.(type) {
	case SettingKindChoices:
		renderCombo(frame, bounds, fieldArea, control, dialog, form, false)
		if dialog.combo.IsOpen(control.id) {
			area := fieldArea
			*expanded = &area
		}
	case SettingKindField:
		field := dialog.fieldOf(control.path)
		switch input := field.input.pathInput(); {
		case !enabled:
			frame.RenderWidget(chat.RawLine(field.input.String()), fieldArea)
		case input != nil:
			chat.PathFieldRenderWithin(frame, bounds, fieldArea, input, &form.Form, control.id)
		default:
			chat.TextFieldRender(frame, fieldArea, field.input.text(), &form.Form, control.id)
		}
	default:
	}
}

// renderManagedKey draws the key page: what the key is for, the typed key
// masked, a refusal if the last save had one, and the page's buttons.
func renderManagedKey(frame *chat.Frame, popup uv.Rectangle, inner uv.Rectangle, title chat.Line, dialog *SetupDialog) {
	entry := dialog.managedKey
	envKey, _ := entry.kind.APIKeyVariable()
	message := l10n.F("Enter %s. Mjolnir saves it in secrets.toml beside your configuration, so it does not need to be exported.", envKey)
	if entry.kind == core.HarnessKindVibe {
		message = l10n.F("Enter %s to save it in secrets.toml. For an existing Vibe profile, you can run `%s` to sign in to Mistral instead.", envKey, core.MjCommand("login --profile <id>"))
	}
	paragraph := func(text string, style chat.Style) (chat.Paragraph, int) {
		wrapped := chat.NewParagraph(chat.RawText(text)).WithWrap(chat.Wrap{Trim: false}).WithStyle(style)
		return wrapped, wrapped.LineCount(max(inner.Dx(), 1))
	}
	intro, introRows := paragraph(message, chat.Muted())
	var refusal chat.Paragraph
	refusalRows := 0
	if entry.err != nil {
		refusal, refusalRows = paragraph(*entry.err, setupWarning())
	}
	fieldRow := introRows + 1
	rows := fieldRow + 1 + refusalRows
	layout := chat.DialogShellLayout(inner, 0)
	form := &dialog.form
	viewport := renderScrollingModal(frame, form, popup, chat.Modal().WithTitle(title), layout.Body, rows, &chat.RowRange{Start: fieldRow, End: rows})
	renderViewportText(frame, viewport, intro, 0, introRows)
	field := viewport.Row(fieldRow, 1)
	form.Register(SetupControlField, chat.ControlKindTextField{}, field, true)
	chat.TextFieldRenderInline(frame, field, &entry.input, true, true, &form.Form, SetupControlField)
	renderViewportText(frame, viewport, refusal, fieldRow+1, refusalRows)
	form.RenderActions(frame, layout.Actions, dialog.actions())
	form.EndFrame(SetupControlField)
}

// setupSubagentBlock is one inline subagent row and the notes under it.
type setupSubagentBlock struct {
	start  int
	height int
	entry  *SubagentRowControls
	notes  []chat.Line
}

// setupStackedSubagentBlock is one subagent entry stacked over several rows
// on a narrow body: model, then effort when it has one, then Remove.
type setupStackedSubagentBlock struct {
	modelRow  int
	effortRow *int
	removeRow int
	entry     *SubagentRowControls
	notes     []chat.Line
}

func renderSubagentControls(frame *chat.Frame, bounds uv.Rectangle, body uv.Rectangle, dialog *SetupDialog, form *chat.Dialog[SetupControl]) (*uv.Rectangle, *setupPathPopup) {
	count := 0
	if entries, ok := setupValueArray(dialog.current()); ok {
		count = len(entries)
	}
	if count == 0 {
		frame.RenderWidget(
			chat.NewParagraph(chat.RawText("  "+l10n.T("No agents configured. Choose Add to add one."))).
				WithWrap(chat.Wrap{Trim: false}).
				WithStyle(chat.Muted()),
			body,
		)
		return nil, nil
	}
	rows := make([]SubagentRowControls, 0, count)
	for index := 0; index < count; index++ {
		var model, effort, remove *SettingControl
		for i := range dialog.descriptors {
			control := &dialog.descriptors[i]
			if row, ok := subagentRowIndex(control.path); !ok || row != index {
				continue
			}
			last := control.path[len(control.path)-1]
			if _, isRemove := control.kind.(SettingKindRemoveEntry); isRemove {
				remove = control
			} else if last == "model" {
				model = control
			} else if last == "effort" {
				effort = control
			}
		}
		if model != nil && remove != nil {
			rows = append(rows, SubagentRowControls{index: index, model: model, effort: effort, remove: remove})
		}
	}
	focused, hasFocused := form.Focused()
	isFocused := func(id SetupControl) bool { return hasFocused && focused == id }
	_, comboOpen := dialog.combo.OpenID()
	var expanded *uv.Rectangle
	errorNotes := func(path []string) []chat.Line {
		if field, ok := dialog.fields.get(path); ok && field.err != nil {
			return chat.WrapLines([]chat.Line{chat.StyledLine(*field.err, setupWarning())}, body.Dx())
		}
		return nil
	}
	removeButton := func(area uv.Rectangle, id SetupControl, label string) {
		if comboOpen {
			form.RenderActionsInert(frame, area, []chat.ButtonSpec[SetupControl]{setupButton(id, label, false)})
		} else {
			form.RenderActions(frame, area, []chat.ButtonSpec[SetupControl]{setupButton(id, label, true)})
		}
	}
	inline := body.Dx() >= 60
	if inline {
		modelWidth := body.Dx() - (4 + 28 + chat.RawLine(l10n.T("Remove")).Width() + 4 + 2)
		for _, entry := range rows {
			if choices, ok := entry.model.kind.(SettingKindChoices); ok {
				for _, choice := range choices.values {
					if chat.RawLine(dialog.choiceLabel(entry.model.path, choice)).Width()+2 > modelWidth {
						inline = false
						break
					}
				}
			}
		}
	}
	if inline {
		const indexWidth = 4
		removeWidth := chat.RawLine(l10n.T("Remove")).Width() + 4
		const effortWidth = 28
		const gap = 1
		modelWidth := max(body.Dx()-(indexWidth+effortWidth+removeWidth+gap*2), 0)
		blocks := make([]setupSubagentBlock, 0, len(rows))
		at := 1 // line 0 is the column header
		for i := range rows {
			entry := &rows[i]
			notes := errorNotes(entry.model.path)
			if entry.effort != nil {
				notes = append(notes, errorNotes(entry.effort.path)...)
			}
			height := 1 + len(notes)
			blocks = append(blocks, setupSubagentBlock{start: at, height: height, entry: entry, notes: notes})
			at += height
		}
		var focusedBlock *chat.RowRange
		for _, block := range blocks {
			hit := isFocused(block.entry.model.id) ||
				(block.entry.effort != nil && isFocused(block.entry.effort.id)) ||
				isFocused(block.entry.remove.id)
			if hit {
				focusedBlock = &chat.RowRange{Start: block.start, End: block.start + block.height}
				break
			}
		}
		viewport := form.Viewport(body, at, focusedBlock)
		header := viewport.Row(0, 1)
		headerStyle := chat.Muted().Add(chat.ModifierBold)
		frame.RenderWidget(
			chat.StyledLine(l10n.T("Model"), headerStyle),
			uv.Rect(header.Min.X+indexWidth, header.Min.Y, min(modelWidth, max(header.Dx()-indexWidth, 0)), header.Dy()),
		)
		effortX := header.Min.X + indexWidth + modelWidth + gap
		frame.RenderWidget(
			chat.StyledLine(l10n.T("Effort"), headerStyle),
			uv.Rect(effortX, header.Min.Y, min(effortWidth, max(header.Max.X-effortX, 0)), header.Dy()),
		)
		for _, block := range blocks {
			row := viewport.Row(block.start, 1)
			indexArea := uv.Rect(row.Min.X, row.Min.Y, min(indexWidth, row.Dx()), row.Dy())
			modelArea := uv.Rect(row.Min.X+indexArea.Dx(), row.Min.Y, min(modelWidth, max(row.Dx()-indexArea.Dx(), 0)), row.Dy())
			effortX := modelArea.Max.X + gap
			effortArea := uv.Rect(effortX, row.Min.Y, min(effortWidth, max(row.Max.X-effortX, 0)), row.Dy())
			removeX := effortArea.Max.X + gap
			removeArea := uv.Rect(removeX, row.Min.Y, min(removeWidth, max(row.Max.X-removeX, 0)), row.Dy())
			frame.RenderWidget(chat.StyledLine(fmt.Sprintf("%3d ", block.entry.index+1), chat.Muted()), indexArea)
			renderSubagentValue(frame, bounds, modelArea, block.entry.model, dialog, form, &expanded)
			if effort := block.entry.effort; effort != nil {
				renderSubagentValue(frame, bounds, effortArea, effort, dialog, form, &expanded)
			} else {
				frame.RenderWidget(chat.StyledLine("—", chat.Muted()), effortArea)
			}
			removeButton(removeArea, block.entry.remove.id, l10n.T("Remove"))
			for i, note := range block.notes {
				frame.RenderWidget(note, viewport.Row(block.start+1+i, 1))
			}
		}
		return expanded, nil
	}
	blocks := make([]setupStackedSubagentBlock, 0, len(rows))
	at := 0
	for position := range rows {
		entry := &rows[position]
		notes := errorNotes(entry.model.path)
		modelRow := at
		at += 1 + len(notes)
		var effortRow *int
		if entry.effort != nil {
			row := at
			effortRow = &row
			at++
		}
		removeRow := at
		at++
		if position+1 < len(rows) {
			at++
		}
		blocks = append(blocks, setupStackedSubagentBlock{
			modelRow:  modelRow,
			effortRow: effortRow,
			removeRow: removeRow,
			entry:     entry,
			notes:     notes,
		})
	}
	var focusedBlock *chat.RowRange
	for _, block := range blocks {
		switch {
		case isFocused(block.entry.model.id):
			focusedBlock = &chat.RowRange{Start: block.modelRow, End: block.modelRow + 1}
		case block.entry.effort != nil && block.effortRow != nil && isFocused(block.entry.effort.id):
			focusedBlock = &chat.RowRange{Start: *block.effortRow, End: *block.effortRow + 1}
		case isFocused(block.entry.remove.id):
			focusedBlock = &chat.RowRange{Start: block.removeRow, End: block.removeRow + 1}
		default:
			continue
		}
		break
	}
	viewport := form.Viewport(body, at, focusedBlock)
	// The label column fits the widest label in this language.
	labelWidth := 12
	for _, block := range blocks {
		index := block.entry.index + 1
		labelWidth = max(labelWidth,
			chat.RawLine(l10n.F("  %d model", index)).Width()+1,
			chat.RawLine(l10n.F("  %d effort", index)).Width()+1)
	}
	labelWidth = min(labelWidth, body.Dx())
	labelled := func(rowIndex int, label string, control *SettingControl) {
		row := viewport.Row(rowIndex, 1)
		labelArea := uv.Rect(row.Min.X, row.Min.Y, min(labelWidth, row.Dx()), row.Dy())
		fieldArea := uv.Rect(row.Min.X+labelArea.Dx(), row.Min.Y, max(row.Dx()-labelArea.Dx(), 0), row.Dy())
		frame.RenderWidget(chat.RawLine(label), labelArea)
		renderSubagentValue(frame, bounds, fieldArea, control, dialog, form, &expanded)
	}
	for _, block := range blocks {
		labelled(block.modelRow, l10n.F("  %d model", block.entry.index+1), block.entry.model)
		for i, note := range block.notes {
			frame.RenderWidget(note, viewport.Row(block.modelRow+1+i, 1))
		}
		if block.entry.effort != nil && block.effortRow != nil {
			labelled(*block.effortRow, l10n.F("  %d effort", block.entry.index+1), block.entry.effort)
		}
		removeButton(viewport.Row(block.removeRow, 1), block.entry.remove.id, l10n.F("Remove %d", block.entry.index+1))
	}
	return expanded, nil
}

func renderSetupSearch(frame *chat.Frame, popup uv.Rectangle, inner uv.Rectangle, dialog *SetupDialog) {
	search := dialog.search
	if search == nil {
		panic("an open search")
	}
	form := &dialog.form
	form.BeginFrame()
	title := dismissibleModalTitle(&form.Form, popup, l10n.T("Settings"), chat.Title(true), !dialog.saving)
	frame.RenderWidget(
		chat.Modal().WithTitle(title).WithTitle(
			chat.StyledLine(" "+l10n.Count(len(search.matches), "%d setting", "%d settings", len(search.matches))+" ", chat.Muted()).RightAligned(),
		),
		popup,
	)
	footerRow := chat.DialogShellLayout(inner, 0).Actions
	room := footerRow.Min.Y - inner.Min.Y
	// The body is the query and one result.
	introRows, gap := setupHeaderRows(room, 2, 2)
	frame.RenderWidget(
		chat.NewParagraph(chat.RawText(l10n.T("Search every setting by name, by what it does, or by its value. Esc returns to the list."))).
			WithWrap(chat.Wrap{Trim: false}).
			WithStyle(chat.Muted()),
		uv.Rect(inner.Min.X, inner.Min.Y, inner.Dx(), introRows),
	)
	// Up, Down and Enter in the query act on the selected result, so the query
	// gives its row up to it.
	query := uv.Rect(inner.Min.X, inner.Min.Y+introRows, inner.Dx(), min(max(room-1, 0), 1))
	chat.TextFieldRender(frame, query, &search.input, &form.Form, SetupControlSearch)
	if search.input.IsEmpty() {
		frame.RenderWidget(chat.StyledLine(l10n.T("Type to filter…"), chat.Muted().Add(chat.ModifierItalic)), query)
	}
	top := query.Max.Y + gap
	results := uv.Rect(inner.Min.X, top, inner.Dx(), footerRow.Min.Y-top)
	if len(search.matches) == 0 {
		frame.RenderWidget(chat.RawLine(l10n.T("No matching setting")), results)
		form.Register(SetupControlResults, chat.ControlKindChoiceList{Len: 0, Selected: 0}, results, false)
	} else {
		rows := make([]chat.Line, 0, len(search.matches))
		for _, index := range search.matches {
			if index >= 0 && index < len(search.entries) {
				rows = append(rows, setupSearchRow(&search.entries[index], results.Dx()))
			}
		}
		chat.ChoiceListRender(frame, results, rows, search.selected, search.identity(), &form.Form, SetupControlResults)
	}
	form.RenderActions(frame, footerRow, dialog.footerActions())
	form.EndFrame(SetupControlSearch)
}

// splitPage splits a settings page into its body and the stacked column of
// actions.
//
// A page with no actions of its own keeps the full width; splitting on an
// empty list would still surrender the body gap to an empty column.
func splitPage(form *chat.Dialog[SetupControl], area uv.Rectangle, actions []chat.ButtonSpec[SetupControl]) chat.ColumnSplit {
	if len(actions) == 0 {
		return chat.ColumnSplit{
			Body:    area,
			Actions: uv.Rect(area.Max.X, area.Min.Y, 0, area.Dy()),
		}
	}
	return form.SplitActions(area, actions)
}

func managedHarnessDescription(kind core.HarnessKind) string {
	return client.ManagedHarnessDescriptionIn(l10n.Current(), kind)
}

func renderManagedSetup(frame *chat.Frame, popup uv.Rectangle, inner uv.Rectangle, dialog *SetupDialog) {
	form := &dialog.form
	form.BeginFrame()
	title := dismissibleModalTitle(&form.Form, popup, " "+l10n.T("Set up a managed agent")+" ", chat.Title(true), !dialog.saving)
	if dialog.managedKey != nil {
		renderManagedKey(frame, popup, inner, title, dialog)
		return
	}
	frame.RenderWidget(chat.Modal().WithTitle(title), popup)
	intro := chat.NewParagraph(chat.RawText(l10n.T("Choose an agent. Mjolnir prepares its exact pinned version and opens its sign-in flow."))).
		WithWrap(chat.Wrap{Trim: false}).
		WithStyle(chat.Muted())
	footer := chat.DialogShellLayout(inner, 0).Actions
	guidance := chat.NewParagraph(chat.RawText(l10n.T("Where it runs is chosen when you create a session. Use a local Podman, Docker, or Apple container when you want the agent isolated from your normal host account."))).
		WithWrap(chat.Wrap{Trim: false}).
		WithStyle(chat.Muted())
	room := footer.Min.Y - inner.Min.Y
	// The body is one agent and its description. The guidance is drawn whole
	// or not at all.
	introHeight, gap := setupHeaderRows(room, intro.LineCount(inner.Dx()), 2)
	guidanceY := footer.Min.Y
	if height := guidance.LineCount(inner.Dx()); introHeight+gap+2+height+1 <= room {
		guidanceY -= height + 1
		frame.RenderWidget(guidance, uv.Rect(inner.Min.X, guidanceY, inner.Dx(), height))
	}
	frame.RenderWidget(intro, uv.Rect(inner.Min.X, inner.Min.Y, inner.Dx(), introHeight))
	top := inner.Min.Y + introHeight + gap
	body := uv.Rect(inner.Min.X, top, inner.Dx(), guidanceY-top)
	// The entries register below, after the viewport is laid out, so
	// IsFocused would still report none of them here. Focused reads the
	// focus owner directly, which keeps a keyboard-focused entry in view.
	focused, hasFocus := form.Focused()
	var focusedBlock *chat.RowRange
	for position, control := range dialog.descriptors {
		if hasFocus && focused == control.id {
			focusedBlock = &chat.RowRange{Start: position * 2, End: position*2 + 2}
			break
		}
	}
	viewport := form.Viewport(body, len(dialog.descriptors)*2, focusedBlock)
	for position, control := range dialog.descriptors {
		managed, ok := control.kind.(SettingKindManagedHarness)
		if !ok {
			continue
		}
		kind := managedSetupHarnesses[managed.index]
		chat.ButtonRenderAligned(frame, viewport.Row(position*2, 1), kind.DisplayName(), !dialog.saving, &form.Form, control.id, chat.AlignmentLeft)
		frame.RenderWidget(chat.StyledLine(managedHarnessDescription(kind), chat.Muted()), viewport.Row(position*2+1, 1))
	}
	form.RenderActions(frame, footer, dialog.actions())
	initial := SetupControlBack
	if len(dialog.descriptors) > 0 {
		initial = dialog.descriptors[0].id
	}
	form.EndFrame(initial)
}
