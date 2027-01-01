// Port of mj-tui/src/dialogs/render.rs.
//
// Drawing for the standard dashboard dialogs, and the button lists and body
// text their key handling shares.

package tui

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	uv "github.com/charmbracelet/ultraviolet"
	"rsc.io/qr/coding"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// webDialogMinInnerWidth is render_web_dialog's MIN_INNER_WIDTH: text that
// names the natural body width. The box hugs the QR, and longer URLs wrap
// beneath it rather than stretching the dialog across the screen.
const webDialogMinInnerWidth = 40

// qrQuietZone is render_qr's QUIET_ZONE: the blank modules around the code.
const qrQuietZone = 4

// confirmationButtons is the button labels for a confirmation dialog,
// ordered Cancel first and the primary action last. This is the single
// declaration used by both key handling and rendering.
func confirmationButtons(confirmation Confirmation) []string {
	switch c := confirmation.(type) {
	case ConfirmationRepairRepositoryRemotes:
		return []string{l10n.T("Cancel"), l10n.T("Repair and continue")}
	case ConfirmationConfigurationRepair:
		return []string{l10n.T("Dismiss"), l10n.T("Open transcript"), l10n.T("Open settings")}
	case ConfirmationLaunchFailed:
		if c.Retry != nil {
			return []string{l10n.T("Dismiss"), l10n.T("Retry launch"), l10n.T("Settings")}
		}
		return []string{l10n.T("Dismiss"), l10n.T("Settings")}
	case ConfirmationImportFailed:
		return []string{l10n.T("Dismiss")}
	case ConfirmationDismiss:
		if c.Intent == DismissalIntentCancelImport {
			return []string{l10n.T("Keep importing"), l10n.T("Cancel import")}
		}
		return []string{l10n.T("Keep editing"), l10n.T("Discard settings")}
	case ConfirmationInstallMbx:
		if c.Upgrading {
			return []string{l10n.T("Cancel"), l10n.T("Upgrade mbx")}
		}
		return []string{l10n.T("Cancel"), l10n.T("Install mbx")}
	case ConfirmationConvertRawCheckout:
		return []string{l10n.T("Cancel"), l10n.T("Confirm")}
	case ConfirmationDestroyStopped:
		return []string{l10n.T("Cancel"), l10n.T("Destroy session")}
	case ConfirmationSuspendInterrupt:
		return []string{l10n.T("Cancel"), l10n.T("Retry"), l10n.T("Interrupt & suspend")}
	case ConfirmationCloseFailed:
		return []string{l10n.T("Cancel"), l10n.T("Retry suspension"), l10n.T("Suspend without checkpoint…")}
	case ConfirmationSuspendSession:
		if c.ConfirmingHistoryOnly {
			return []string{l10n.T("Back"), l10n.T("Suspend with history only")}
		}
		preflight := c.Preflight
		if preflight == nil {
			return []string{l10n.T("Cancel")}
		}
		if preflight.HasBlockers() {
			buttons := []string{l10n.T("Cancel")}
			if preflight.HasAutoFixableBlockers() {
				buttons = append(buttons, l10n.T("Fix safe blockers"))
			}
			if c.CanPrompt {
				buttons = append(buttons, l10n.T("Ask session to fix"))
			}
			buttons = append(buttons, l10n.T("Suspend (history only)…"))
			return buttons
		}
		if !preflight.Raw && len(preflight.KeepDirs) > 0 {
			return []string{l10n.T("Cancel"), l10n.T("Discard and suspend")}
		}
		if untracked := preflight.UntrackedDiscardCount(); untracked > 0 {
			return []string{l10n.T("Cancel"), l10n.Count(untracked, "Discard %d file and continue", "Discard %d files and continue", untracked)}
		}
		if preflight.HasWarnings() {
			return []string{l10n.T("Cancel"), l10n.T("Continue anyway")}
		}
		return []string{l10n.T("Cancel"), l10n.T("Suspend")}
	case ConfirmationInterruptWork:
		if c.Restart {
			return []string{l10n.T("Cancel"), l10n.T("Restart now")}
		}
		return []string{l10n.T("Cancel"), l10n.T("Suspend now")}
	case ConfirmationRestartAgent:
		return []string{l10n.T("Cancel"), l10n.T("Restart agent")}
	case ConfirmationRestartContainer:
		if c.UpgradeOnly {
			if c.Preview.Settings != nil {
				return []string{l10n.T("Cancel"), l10n.T("Apply settings and restart…")}
			}
			return []string{l10n.T("Cancel"), l10n.T("Upgrade container and restart…")}
		}
		return []string{l10n.T("Cancel"), l10n.T("Restart agent"), l10n.T("Upgrade container and restart…")}
	case ConfirmationInterruptAll:
		return []string{l10n.T("Cancel"), l10n.T("Interrupt all")}
	case ConfirmationRecoverFailed:
		switch {
		case c.DestroyOnly:
			return []string{l10n.T("Cancel"), l10n.T("Open transcript"), l10n.T("Destroy session")}
		case c.RetryUpgrade:
			return []string{l10n.T("Cancel"), l10n.T("Open transcript"), l10n.T("Retry upgrade")}
		case c.RetryLaunch:
			return []string{l10n.T("Cancel"), l10n.T("Open transcript"), l10n.T("Retry launch")}
		case c.Recoverable:
			return []string{l10n.T("Cancel"), l10n.T("Open transcript"), l10n.T("Recover")}
		}
		return []string{l10n.T("Cancel"), l10n.T("Open transcript")}
	case ConfirmationRecoverMove:
		if c.Operation.QueueAdmissionIncomplete() {
			return []string{l10n.T("Cancel"), l10n.T("Open transcript"), l10n.T("Retry move")}
		}
		if c.Operation.AwaitsWorkerReload() && !c.Operation.QueueAdmissionStarted {
			return []string{l10n.T("Cancel"), l10n.T("Open transcript"), l10n.T("Retry move"), l10n.T("Resume previous settings"), l10n.T("Cancel move")}
		}
		return []string{l10n.T("Cancel"), l10n.T("Open transcript"), l10n.T("Retry move"), l10n.T("Resume previous settings")}
	case ConfirmationForceDestroy:
		return []string{l10n.T("Cancel"), l10n.T("Destroy session")}
	}
	panic(fmt.Sprintf("unknown confirmation %T", confirmation))
}

// confirmationAccelerators is one letter per button, in button order, so
// every confirmation answers a key without Tab. The letter is the first
// letter of the label's first word that no earlier button took, then of a
// later word, then any later letter of the label; a label with nothing left
// gets no letter (0).
//
// `Cancel` and `Continue anyway` therefore answer `c` and `o`; `Yes` and
// `No` answer `y` and `n`.
func confirmationAccelerators(labels []string) []rune {
	var taken []rune
	accelerators := make([]rune, 0, len(labels))
	for _, label := range labels {
		lower := strings.ToLower(label)
		var candidates []rune
		// Rust's char::is_alphanumeric: alphabetic or numeric.
		words := strings.FieldsFunc(lower, func(character rune) bool {
			return !unicode.IsLetter(character) && !unicode.IsNumber(character)
		})
		for _, word := range words {
			first, _ := utf8.DecodeRuneInString(word)
			candidates = append(candidates, first)
		}
		for _, character := range lower {
			if character < utf8.RuneSelf && (unicode.IsLetter(character) || unicode.IsDigit(character)) {
				candidates = append(candidates, character)
			}
		}
		letter := rune(0)
		for _, candidate := range candidates {
			if !dialogsContainsRune(taken, candidate) {
				letter = candidate
				break
			}
		}
		taken = append(taken, letter)
		accelerators = append(accelerators, letter)
	}
	return accelerators
}

func dialogsContainsRune(runes []rune, wanted rune) bool {
	for _, candidate := range runes {
		if candidate == wanted {
			return true
		}
	}
	return false
}

// confirmationKeyLine is the line under a confirmation's text naming each
// button's letter, in the same order the buttons are drawn:
// `c Cancel · o Continue anyway`.
func confirmationKeyLine(labels []string) chat.Line {
	accelerators := confirmationAccelerators(labels)
	var spans []chat.Span
	for index, label := range labels {
		if index > 0 {
			spans = append(spans, chat.StyledSpan("  ·  ", chat.Muted()))
		}
		if letter := accelerators[index]; letter != 0 {
			spans = append(spans, chat.StyledSpan(
				string(letter)+" ",
				chat.Style{}.Foreground(chat.ThemePalette().Secondary).Bold(),
			))
		}
		spans = append(spans, chat.StyledSpan(label, chat.Muted()))
	}
	return chat.LineFrom(spans...)
}

// primaryButton is the index of the primary (rightmost) button, which is
// focused when a dialog opens.
func primaryButton(labels []string) int {
	return max(len(labels)-1, 0)
}

func initialConfirmationButton(confirmation Confirmation, labels []string) int {
	switch confirmation.(type) {
	case ConfirmationDismiss, ConfirmationConfigurationRepair, ConfirmationLaunchFailed,
		ConfirmationImportFailed, ConfirmationForceDestroy, ConfirmationDestroyStopped,
		ConfirmationCloseFailed, ConfirmationSuspendInterrupt, ConfirmationSuspendSession, ConfirmationInterruptWork,
		ConfirmationRestartContainer, ConfirmationRestartAgent, ConfirmationInterruptAll,
		ConfirmationRepairRepositoryRemotes, ConfirmationInstallMbx, ConfirmationConvertRawCheckout:
		return 0
	default:
		return primaryButton(labels)
	}
}

func importProgressStatus(progress *ImportProgress) chat.Line {
	stalledFor := time.Since(progress.lastUpdated)
	if stalledFor >= importStallWarningAfter {
		return chat.StyledLine(
			l10n.F("No progress for %ds; the filesystem may be stalled.", int64(stalledFor/time.Second)),
			chat.Style{}.Foreground(chat.ThemePalette().Warning),
		)
	}
	return chat.StyledLine(
		l10n.T("The dashboard remains responsive while the import runs."),
		chat.Style{}.Foreground(chat.ThemePalette().Muted),
	)
}

// dialogsInner is ratatui's `popup.inner(Margin { horizontal: 1, vertical: 1 })`.
func dialogsInner(popup uv.Rectangle) uv.Rectangle {
	return chat.RectInner(popup, chat.Margin{Horizontal: 1, Vertical: 1})
}

// dialogsParagraph is a paragraph of lines (ratatui's `Paragraph::new(lines)`).
func dialogsParagraph(lines []chat.Line) chat.Paragraph {
	return chat.NewParagraph(chat.TextFrom(lines...))
}

// dialogsTextParagraph is a paragraph of plain text (ratatui's
// `Paragraph::new("…")`).
func dialogsTextParagraph(text string) chat.Paragraph {
	return chat.NewParagraph(chat.RawText(text))
}

func dialogsWarningStyle() chat.Style {
	return chat.Style{}.Foreground(chat.ThemePalette().Warning)
}

// dialogsMessageLines is text in style, one line for each of its own.
func dialogsMessageLines(text string, style chat.Style) []chat.Line {
	var lines []chat.Line
	for _, line := range dialogsLines(text) {
		lines = append(lines, chat.StyledLine(line, style))
	}
	return lines
}

func renderImportProgress(frame *chat.Frame, area uv.Rectangle, progress *ImportProgress, surfaces *chat.FrameSurfaces) {
	total := "?"
	if progress.total != nil {
		total = strconv.Itoa(*progress.total)
	}
	lines := []chat.Line{
		chat.StyledLine(truncateToCells(progress.sessionTitle, 60, TruncateSummary), chat.Style{}.Bold()),
		chat.RawLine(""),
	}
	lines = append(lines, dialogsMessageLines(progress.message, chat.Style{})...)
	lines = append(lines, importProgressStatus(progress))
	paragraph := dialogsParagraph(lines).WithWrap(chat.Wrap{Trim: false})
	popup := centeredModal(frame, surfaces, 76, popupHeight(&paragraph, 76, 7, 2, area), area)
	inner := dialogsInner(popup)
	if inner.Dy() == 0 {
		clearDialogFormGeometry(&progress.form)
		return
	}
	form := &progress.form
	form.BeginFrame()
	rows := paragraph.LineCount(inner.Dx())
	title := dismissibleModalTitle(
		&form.Form,
		popup,
		l10n.F("Importing session · progress %d/%s", progress.step, total),
		chat.Title(true),
		progress.cancellable,
	)
	body := uv.Rect(inner.Min.X, inner.Min.Y, inner.Dx(), inner.Dy()-1)
	viewport := renderScrollingModal(frame, form, popup, chat.Modal().WithTitle(title), body, rows, nil)
	renderViewportText(frame, viewport, paragraph, 0, rows)
	chat.ButtonRender(
		frame,
		uv.Rect(inner.Min.X, max(inner.Max.Y-1, 0), inner.Dx(), 1),
		l10n.T("Cancel"),
		progress.cancellable,
		&form.Form,
		DialogControlCancel,
	)
	form.EndFrame(DialogControlCancel)
}

func renderImportBundleConfirmation(frame *chat.Frame, area uv.Rectangle, confirmation *ImportBundleConfirmation, surfaces *chat.FrameSurfaces) {
	var lines []chat.Line
	if len(confirmation.dirtyGitRoots) > 0 {
		lines = append(lines, chat.RawLine(l10n.T("These checkouts have uncommitted changes:")))
		for _, root := range confirmation.dirtyGitRoots {
			lines = append(lines, chat.StyledLine(root, dialogsWarningStyle()))
		}
	}
	if len(confirmation.omittedNonGitDirs) > 0 {
		if len(lines) > 0 {
			lines = append(lines, chat.RawLine(""))
		}
		lines = append(lines, chat.RawLine(l10n.T("These changed directories are outside Git and won't be included:")))
		for _, directory := range confirmation.omittedNonGitDirs {
			lines = append(lines, chat.StyledLine(directory, dialogsWarningStyle()))
		}
	}
	if len(confirmation.scratchGitRoots) > 0 {
		if len(lines) > 0 {
			lines = append(lines, chat.RawLine(""))
		}
		lines = append(lines, chat.RawLine(
			l10n.T("These scratch repositories are in temporary directories and stay outside the import:"),
		))
		for _, root := range confirmation.scratchGitRoots {
			lines = append(lines, chat.StyledLine(root, dialogsWarningStyle()))
		}
	}
	if len(confirmation.leftOutCheckouts) > 0 {
		if len(lines) > 0 {
			lines = append(lines, chat.RawLine(""))
		}
		lines = append(lines, chat.RawLine(
			l10n.T("Only one checkout of each repository is imported. These other checkouts the session changed stay outside the import:"),
		))
		for _, checkout := range confirmation.leftOutCheckouts {
			lines = append(lines, chat.StyledLine(checkout, dialogsWarningStyle()))
		}
	}
	lines = append(lines, chat.RawLine(""))
	if len(confirmation.dirtyGitRoots) == 0 && len(confirmation.leftOutCheckouts) == 0 {
		lines = append(lines, chat.RawLine(l10n.T("Git checkouts are clean.")))
	}
	if confirmation.managedWorktree.Available {
		lines = append(lines, chat.RawLine(
			l10n.T("Checked creates a clean, separate checkout. Unchecked uses the original directory with its current files."),
		))
	} else {
		lines = append(lines, chat.RawLine(l10n.T("The imported session will use this project on the daemon host.")))
	}
	fieldRows := 2
	if confirmation.managedWorktree.Available {
		fieldRows++
	}
	bodyParagraph := dialogsParagraph(lines).WithWrap(chat.Wrap{Trim: false})
	popup := centeredModal(frame, surfaces, 76, popupHeight(&bodyParagraph, 76, 7, fieldRows+3, area), area)
	inner := dialogsInner(popup)
	if inner.Dy() == 0 {
		clearDialogFormGeometry(&confirmation.form)
		return
	}
	// The fields follow the text and scroll with it, above the fixed buttons.
	// Spare rows go between the text and the fields.
	body := uv.Rect(inner.Min.X, inner.Min.Y, inner.Dx(), inner.Dy()-1)
	textRows := bodyParagraph.LineCount(inner.Dx())
	fields := max(textRows, body.Dy()-1-fieldRows)
	if fields+fieldRows > body.Dy() {
		// The body scrolls anyway, so it has room to set the fields apart.
		fields++
	}
	form := &confirmation.form
	var focusedRows *chat.RowRange
	switch {
	case form.IsFocused(DialogControlField):
		// The label shows with the input when there is room for both.
		focusedRows = &chat.RowRange{Start: fields + 2 - min(2, max(body.Dy(), 1)), End: fields + 2}
	case form.IsFocused(DialogControlImportManagedWorktree):
		focusedRows = &chat.RowRange{Start: fields + 2, End: fields + 3}
	}
	form.BeginFrame()
	title := dismissibleModalTitle(&form.Form, popup, l10n.T("Confirm import"), chat.Title(true), true)
	viewport := renderScrollingModal(frame, form, popup, chat.Modal().WithTitle(title), body, fields+fieldRows, focusedRows)
	renderViewportText(frame, viewport, bodyParagraph, 0, textRows)
	renderViewportText(frame, viewport, dialogsTextParagraph(l10n.T("Project root on daemon host:")), fields, 1)
	chat.TextFieldRender(frame, viewport.Row(fields+1, 1), &confirmation.projectRoot, &form.Form, DialogControlField)
	// The worktree choice only exists when the import can create one.
	if confirmation.managedWorktree.Available {
		chat.CheckboxRender(
			frame,
			viewport.Row(fields+2, 1),
			l10n.T("Create isolated checkout"),
			confirmation.createManagedWorktree,
			true,
			&form.Form,
			DialogControlImportManagedWorktree,
		)
	}
	footer := uv.Rect(inner.Min.X, max(inner.Max.Y-1, 0), inner.Dx(), 1)
	form.RenderActions(frame, footer, []chat.ButtonSpec[DialogControl]{
		{ID: DialogControlImportCancel, Label: l10n.T("Cancel"), Enabled: true},
		{ID: DialogControlImportContinue, Label: l10n.T("Continue"), Enabled: true},
	})
	form.EndFrame(DialogControlImportContinue)
}

// renderTextPrompt draws a one-field modal: a header line naming what is
// being renamed, the field itself, and a Cancel/Save footer. The rename
// editors are the two dialogs shaped this way.
func renderTextPrompt(frame *chat.Frame, area uv.Rectangle, form *chat.Dialog[DialogControl], value *chat.TextInput, header string, title string, surfaces *chat.FrameSurfaces) {
	popup := centeredModal(frame, surfaces, 60, 8, area)
	inner := dialogsInner(popup)
	if inner.Dy() == 0 {
		clearDialogFormGeometry(form)
		return
	}
	body := uv.Rect(inner.Min.X, inner.Min.Y, inner.Dx(), inner.Dy()-1)
	footer := uv.Rect(inner.Min.X, inner.Max.Y-1, inner.Dx(), 1)
	form.BeginFrame()
	titleLine := dismissibleModalTitle(&form.Form, popup, title, chat.Title(true), true)
	// The header, a blank row and the field.
	viewport := renderScrollingModal(frame, form, popup, chat.Modal().WithTitle(titleLine), body, 3, &chat.RowRange{Start: 2, End: 3})
	frame.RenderWidget(dialogsTextParagraph(FitSessionName(header, inner.Dx())), viewport.Row(0, 1))
	chat.TextFieldRender(frame, viewport.Row(2, 1), value, &form.Form, DialogControlField)
	form.RenderActions(frame, footer, []chat.ButtonSpec[DialogControl]{
		{ID: DialogControlCancel, Label: l10n.T("Cancel"), Enabled: true},
		{ID: DialogControlSave, Label: l10n.T("Save"), Enabled: true},
	})
	form.EndFrame(DialogControlField)
}

// noticeLogAges is the age column of the notice log, one cell per age in
// seconds: each "… ago" right-aligned to the widest one and followed by a
// space, so the messages start in the same column whether an age reads "44s"
// or "1m17s".
func noticeLogAges(ages []uint64) []string {
	formatted := make([]string, 0, len(ages))
	width := 0
	for _, secs := range ages {
		age := l10n.F("%s ago", client.FormatClock(secs))
		width = max(width, chat.RawLine(age).Width())
		formatted = append(formatted, age)
	}
	column := make([]string, 0, len(formatted))
	for _, age := range formatted {
		column = append(column, strings.Repeat(" ", width-chat.RawLine(age).Width())+age+" ")
	}
	return column
}

// renderNoticeLog draws the notice log: one row per remembered notice,
// newest first, with how long ago it was reported.
func renderNoticeLog(frame *chat.Frame, area uv.Rectangle, dashboard *DashboardState, dialog *NoticeLogDialog, surfaces *chat.FrameSurfaces) {
	history := dashboard.notices.History()
	popup := centeredModal(frame, surfaces, 80, min(max(len(history)+5, 8), 30), area)
	inner := dialogsInner(popup)
	if inner.Dy() < 2 {
		clearDialogFormGeometry(&dialog.form)
		return
	}
	form := &dialog.form
	form.BeginFrame()
	title := dismissibleModalTitle(&form.Form, popup, l10n.T("Recent messages"), chat.Title(true), true)
	frame.RenderWidget(chat.Modal().WithTitle(title), popup)
	listArea := uv.Rect(inner.Min.X, inner.Min.Y, inner.Dx(), max(inner.Dy()-2, 0))
	footer := uv.Rect(inner.Min.X, max(inner.Max.Y-1, 0), inner.Dx(), 1)
	if len(history) == 0 {
		frame.RenderWidget(dialogsTextParagraph(l10n.T("Nothing has been reported yet.")).WithStyle(chat.Muted()), listArea)
	} else {
		now := dashboard.notices.Now()
		seconds := make([]uint64, 0, len(history))
		for _, record := range history {
			seconds = append(seconds, uint64(max(now.Sub(record.At), 0)/time.Second))
		}
		ages := noticeLogAges(seconds)
		// Every message is kept whole: a long failure wraps after its age
		// column rather than losing its tail, which is the part that says
		// what went wrong. The widget wraps by cell, so an unbroken path or
		// token still wraps instead of running off the edge.
		lines := make([]chat.Line, 0, len(history))
		for index, record := range history {
			style := chat.Style{}.Foreground(chat.ThemePalette().Text)
			if record.Failure {
				style = dialogsWarningStyle()
			}
			lines = append(lines, chat.LineFrom(
				chat.StyledSpan(ages[index], chat.Muted()),
				chat.StyledSpan(record.Text, style),
			))
		}
		paragraph := dialogsParagraph(lines).WithWrap(chat.Wrap{Trim: false})
		total := paragraph.LineCount(max(listArea.Dx(), 1))
		maxScroll := max(total-listArea.Dy(), 0)
		dialog.maxScroll = maxScroll
		scroll := min(dialog.scroll, maxScroll)
		frame.RenderWidget(paragraph.WithScroll(min(scroll, dialogsMaxU16), 0), listArea)
	}
	form.RenderActions(frame, footer, []chat.ButtonSpec[DialogControl]{
		{ID: DialogControlNoticeLogClose, Label: l10n.T("Close"), Enabled: true},
	})
	form.EndFrame(DialogControlNoticeLogClose)
}

// dialogsMaxU16 is u16::MAX, where Rust converts a count into a terminal coordinate.
const dialogsMaxU16 = 1<<16 - 1

func renderSessionCpuReport(frame *chat.Frame, area uv.Rectangle, dashboard *DashboardState, dialog *SessionCpuReportDialog, surfaces *chat.FrameSurfaces) {
	metric := dialog.metric
	groups := reportGroups(dashboard, metric)
	groupIndex, hasGroup := reconcileSessionCpuReport(dashboard, dialog, groups)
	// Sized for the longest machine, so switching tabs never resizes it.
	popupH := 9
	if len(groups) > 0 {
		longest := 0
		for _, group := range groups {
			longest = max(longest, len(group.rows))
		}
		popupH = min(max(longest+8, 9), 30)
	}
	popup := centeredModal(frame, surfaces, 80, popupH, area)
	inner := dialogsInner(popup)
	if inner.Dy() < 4 {
		clearDialogFormGeometry(&dialog.form)
		return
	}
	form := &dialog.form
	form.BeginFrame()
	title := dismissibleModalTitle(&form.Form, popup, l10n.T("CPU by session"), chat.Title(true), true)
	frame.RenderWidget(chat.Modal().WithTitle(title), popup)
	tabsArea := uv.Rect(inner.Min.X, inner.Min.Y, inner.Dx(), 1)
	// A blank row parts the tabs from the list.
	bodyArea := uv.Rect(inner.Min.X, inner.Min.Y+2, inner.Dx(), inner.Dy()-4)
	hintArea := uv.Rect(inner.Min.X, max(inner.Max.Y-2, 0), inner.Dx(), 1)
	footer := uv.Rect(inner.Min.X, max(inner.Max.Y-1, 0), inner.Dx(), 1)
	check := chat.ThemeGlyphs().Check
	mark := func(shown CpuMetric, label string) string {
		if shown == metric {
			return check + " " + label
		}
		return strings.Repeat(" ", chat.RawSpan(check).Width()) + " " + label
	}
	metricButtons := []chat.ButtonSpec[DialogControl]{
		{ID: DialogControlSessionCpuReportHourly, Label: mark(CpuMetricHourly, l10n.T("Hourly")), Enabled: true},
		{ID: DialogControlSessionCpuReportRecent, Label: mark(CpuMetricRecent, l10n.Tc("CPU metric", "Recent")), Enabled: true},
	}
	split := chat.ButtonColumnSplit(bodyArea, metricButtons)
	listArea, metricArea := split.Body, split.Actions
	// Padded like a button, so each tab reads as one.
	labels := make([]string, 0, len(groups))
	for index := range groups {
		labels = append(labels, "  "+groups[index].tabLabel()+"  ")
	}
	selectedTab := 0
	if hasGroup {
		selectedTab = groupIndex
	}
	if len(groups) == 0 {
		chat.TabStripRenderEnabled(frame, tabsArea, labels, 0, cpuTabIdentity(groups), false, &form.Form, DialogControlSessionCpuReportTabs)
		form.DeclareWithEnabled(
			DialogControlSessionCpuReportRows,
			chat.ControlKindChoiceList{Len: 0, Selected: 0},
			false,
		)
		frame.RenderWidget(dialogsTextParagraph(l10n.T("No active sessions.")).WithStyle(chat.Muted()), listArea)
	} else {
		group := &groups[selectedTab]
		chat.TabStripRender(frame, tabsArea, labels, selectedTab, cpuTabIdentity(groups), &form.Form, DialogControlSessionCpuReportTabs)
		chat.ChoiceListRenderWithRows(
			frame,
			listArea,
			group.lines(listArea.Dx()),
			dialog.selectedRow,
			group.listKind(dialog.selectedRow).Identity,
			group.rowMap,
			nil,
			&form.Form,
			DialogControlSessionCpuReportRows,
		)
	}
	chat.ButtonColumnRender(frame, metricArea, metricButtons, &form.Form)
	if _, focused := form.Focused(); !focused && len(groups) > 0 {
		form.Focus(DialogControlSessionCpuReportRows)
	}
	frame.RenderWidget(
		dialogsTextParagraph(l10n.T("←/→ tabs · ↑/↓ sessions · Enter opens · Esc closes")).WithStyle(chat.Muted()),
		hintArea,
	)
	form.RenderActions(frame, footer, []chat.ButtonSpec[DialogControl]{
		{ID: DialogControlSessionCpuReportClose, Label: l10n.T("Close"), Enabled: true},
	})
	form.EndFrame(DialogControlSessionCpuReportClose)
}

// renderChangedFiles draws the changed-files overlay: the branch line and the
// totals, then one row per file with its kind and line counts, or why there is
// nothing to list.
func renderChangedFiles(frame *chat.Frame, area uv.Rectangle, dashboard *DashboardState, dialog *ChangedFilesDialog, surfaces *chat.FrameSurfaces) {
	status, present := dashboard.gitStatus[dialog.sessionID]
	var files []core.ChangedFile
	var message []chat.Line
	switch {
	case !present:
		message = []chat.Line{chat.StyledLine(l10n.T("Reading the checkout")+chat.ThemeGlyphs().Ellipsis, chat.Muted())}
	case status.Err != nil:
		message = dialogsMessageLines(l10n.F("Could not read the checkout: %s", *status.Err), dialogsWarningStyle())
	case status.Ok.Problem != "":
		message = dialogsMessageLines(status.Ok.Problem.MessageIn(l10n.Current()), chat.Muted())
	default:
		files = status.Ok.Changed
	}
	text := dialogsParagraph(message).WithWrap(chat.Wrap{Trim: false})
	// Around the list: the branch line and a blank row above it, a blank row
	// and the buttons below.
	const controls = 4
	height := min(max(len(files)+controls+3, 9), 40)
	if message != nil {
		height = max(popupHeight(&text, 80, 1, 2, area), 9)
	}
	popup := centeredModal(frame, surfaces, 80, height, area)
	inner := dialogsInner(popup)
	if inner.Dy() == 0 {
		clearDialogFormGeometry(&dialog.form)
		return
	}
	form := &dialog.form
	form.BeginFrame()
	name := chat.SessionName{Title: dialog.sessionID}
	if session := dashboard.state.Get().Sessions.GetShared(dialog.sessionID); session != nil {
		name = dashboard.sessionName(session)
	}
	// The name gets what the title's own words and the border leave.
	shown := name.Fit(max(popup.Dx()-8-chat.RawLine(l10n.F("Changed files · %s", "")).Width(), 0), TruncateSummary)
	title := dismissibleModalTitle(&form.Form, popup, l10n.F("Changed files · %s", shown), chat.Title(true), true)
	modal := chat.Modal().WithTitle(title)
	footer := uv.Rect(inner.Min.X, inner.Max.Y-1, inner.Dx(), 1)
	if message != nil {
		body := uv.Rect(inner.Min.X, inner.Min.Y, inner.Dx(), inner.Dy()-1)
		rows := text.LineCount(max(body.Dx(), 1))
		viewport := renderScrollingModal(frame, form, popup, modal, body, rows, nil)
		renderViewportText(frame, viewport, text, 0, rows)
	} else {
		header, gap := 1, 1
		if inner.Dy() <= controls {
			// The list takes the blank rows when it has no other, and on the
			// shortest terminal the branch line.
			header, gap = min(max(inner.Dy()-2, 0), 1), 0
		}
		top := inner.Min.Y + header + gap
		listArea := uv.Rect(inner.Min.X, top, max(inner.Dx()-1, 0), max(footer.Min.Y-gap-top, 0))
		viewport := renderScrollingModal(frame, form, popup, modal, listArea, len(files), nil)
		frame.RenderWidget(changedFilesHeader(&status.Ok), uv.Rect(inner.Min.X, inner.Min.Y, inner.Dx(), header))
		if len(files) == 0 {
			frame.RenderWidget(dialogsTextParagraph(l10n.T("Nothing has changed since the last commit.")).WithStyle(chat.Muted()), listArea)
		}
		for index := viewport.Offset(); index < min(viewport.Offset()+listArea.Dy(), len(files)); index++ {
			frame.RenderWidget(changedFileLine(&files[index], listArea.Dx()), viewport.Row(index, 1))
		}
		renderSessionScrollbar(
			frame,
			uv.Rect(listArea.Max.X, listArea.Min.Y, 1, listArea.Dy()),
			len(files),
			viewport.Offset(),
			max(listArea.Dy(), 1),
		)
	}
	form.RenderActions(frame, footer, []chat.ButtonSpec[DialogControl]{
		{ID: DialogControlChangedFilesRefresh, Label: l10n.T("Refresh (r)"), Enabled: true},
		{ID: DialogControlChangedFilesClose, Label: l10n.T("Close"), Enabled: true},
	})
	form.EndFrame(DialogControlChangedFilesClose)
}

// changedFilesHeader is the branch and the totals over the list.
func changedFilesHeader(git *core.SessionGitStatus) chat.Line {
	added, removed := git.Totals()
	branch := git.RowText()
	if branch == "" {
		branch = git.Branch
	}
	return chat.LineFrom(
		chat.StyledSpan(branch, chat.Title(true)),
		chat.StyledSpan(
			fmt.Sprintf("   %s · +%d −%d", l10n.Count(len(git.Changed), "%d file", "%d files", len(git.Changed)), added, removed),
			chat.Muted(),
		),
	)
}

// changedFileLine is one listed file: its kind, its path and its line counts.
func changedFileLine(file *core.ChangedFile, listWidth int) chat.Line {
	// The longest status word is eight cells (`modified`, `conflict`), so
	// the column is nine: a word that fills it must still leave a space
	// before the path.
	const kindWidth = 9
	const countWidth = 12
	pathWidth := max(listWidth-(kindWidth+countWidth+2), 0)
	counts := ""
	if file.Added != nil && file.Removed != nil {
		counts = fmt.Sprintf("+%d −%d", *file.Added, *file.Removed)
	}
	width := min(
		max(listWidth-(kindWidth+min(pathWidth, utf8.RuneCountInString(file.Path))), 0),
		countWidth+2,
	)
	return chat.LineFrom(
		chat.StyledSpan(fmt.Sprintf("%-*s", kindWidth, file.Kind()), chat.Muted()),
		chat.RawSpan(truncateToCells(file.Path, pathWidth, TruncatePlain)),
		chat.StyledSpan(fmt.Sprintf("%*s", width, counts), chat.Muted()),
	)
}

func renderRenameEditor(frame *chat.Frame, area uv.Rectangle, editor *RenameEditor, surfaces *chat.FrameSurfaces) {
	renderTextPrompt(frame, area, &editor.form, &editor.title, sessionLine(editor.sessionID, &editor.sessionName, popupInnerWidth(60, area)).String(), l10n.T("Rename session"), surfaces)
}

func renderConfigIDEditor(frame *chat.Frame, area uv.Rectangle, editor *ConfigIdEditor, surfaces *chat.FrameSurfaces) {
	header, title := l10n.F("Current profile ID: %s", editor.oldID), l10n.T("Rename profile ID")
	if editor.kind == ConfigEntryKindTarget {
		header, title = l10n.F("Current target ID: %s", editor.oldID), l10n.T("Rename target ID")
	}
	renderTextPrompt(frame, area, &editor.form, &editor.value, header, title, surfaces)
}

func renderTargetActions(frame *chat.Frame, area uv.Rectangle, dashboard *DashboardState, dialog *TargetActionsDialog, surfaces *chat.FrameSurfaces) {
	config := dashboard.config.Get()
	rows := make([]chat.Line, 0, len(dialog.targetIDs))
	for _, id := range dialog.targetIDs {
		kind := l10n.Tc("target kind", "missing")
		if target, ok := config.Targets[id]; ok {
			kind = targetKindLabel(target)
		}
		rows = append(rows, chat.LineFrom(
			chat.StyledSpan(fmt.Sprintf("%-24s ", id), chat.Title(false)),
			chat.StyledSpan(kind, chat.Muted()),
		))
	}
	listRows := rows
	if len(rows) == 0 {
		listRows = []chat.Line{chat.StyledLine(l10n.T("No targets configured."), chat.Style{}.Foreground(chat.ThemePalette().Muted))}
	}
	var statusLines []chat.Line
	if dialog.testing != nil {
		cancelKey := "Esc"
		if key, ok := dashboard.FirstKeyLabel(CommandIdCancelOperation); ok {
			cancelKey = key
		}
		cancelHint := l10n.F(" %s cancels test", cancelKey)
		statusLines = []chat.Line{chat.LineFrom(
			chat.CompactSpan(config.Spinner, chat.ElapsedMs()),
			chat.StyledSpan(
				l10n.F(" Testing %s", dialog.testing.TargetID)+chat.ThemeGlyphs().Ellipsis,
				chat.Style{}.Foreground(chat.ThemePalette().Accent),
			),
			chat.StyledSpan(cancelHint, chat.Muted()),
		)}
	} else if result := dialog.result; result != nil {
		text := l10n.F("%s: ready", result.targetID)
		color := chat.ThemePalette().Success
		switch {
		case result.cancelled:
			text = l10n.T("Target test: cancelled")
			color = chat.ThemePalette().Warning
		case result.failure != nil:
			text = result.targetID + ": " + *result.failure
			color = chat.ThemePalette().Warning
		case len(result.warnings) > 0:
			text += "\n" + strings.Join(result.warnings, "\n")
			color = chat.ThemePalette().Warning
		}
		statusLines = dialogsMessageLines(text, chat.Style{}.Foreground(color))
	}
	status := dialogsParagraph(statusLines).WithWrap(chat.Wrap{Trim: false})
	// Around the list and the status: a blank row between them, another below,
	// the hint and the buttons.
	const spacedRows = 4
	height := max(popupHeight(&status, 72, 1, len(listRows)+spacedRows+1, area), 12)
	popup := centeredModal(frame, surfaces, 72, height, area)
	inner := dialogsInner(popup)
	if inner.Dy() == 0 {
		clearDialogFormGeometry(&dialog.form)
		return
	}
	statusRows := status.LineCount(inner.Dx())
	gap, controls := 1, spacedRows-1
	if len(listRows)+statusRows+spacedRows > inner.Dy() {
		// The list and the status share the rows of the hint and the blanks.
		gap, controls = 0, 1
	}
	shared := max(inner.Dy()-gap-controls, 0)
	listHeight := max(min(len(listRows), max(shared-statusRows, shared/2)), 1)
	listArea := uv.Rect(inner.Min.X, inner.Min.Y, inner.Dx(), listHeight)
	footer := uv.Rect(inner.Min.X, max(inner.Max.Y-1, 0), inner.Dx(), 1)
	form := &dialog.form
	form.BeginFrame()
	statusArea := uv.Rect(inner.Min.X, listArea.Max.Y+gap, inner.Dx(), max(shared-listHeight, 0))
	title := dismissibleModalTitle(&form.Form, popup, l10n.T("Target actions"), chat.Title(true), true)
	viewport := renderScrollingModal(frame, form, popup, chat.Modal().WithTitle(title), statusArea, statusRows, nil)
	renderViewportText(frame, viewport, status, 0, statusRows)
	if gap > 0 {
		frame.RenderWidget(
			dialogsTextParagraph(l10n.T("Up/Down selects target · Tab selects action · Esc closes")).
				WithStyle(chat.Style{}.Foreground(chat.ThemePalette().Muted)),
			uv.Rect(inner.Min.X, inner.Max.Y-2, inner.Dx(), 1),
		)
	}
	chat.ChoiceListRender(frame, listArea, listRows, dialog.targetIndex, chat.ListKeys(dialog.targetIDs...), &form.Form, DialogControlTargetList)
	form.RenderActions(frame, footer, []chat.ButtonSpec[DialogControl]{
		{ID: DialogControlTargetRename, Label: l10n.T("Rename"), Enabled: dialog.canAct()},
		{ID: DialogControlTargetTest, Label: l10n.T("Test"), Enabled: dialog.canAct()},
		{ID: DialogControlTargetSettings, Label: l10n.T("Settings"), Enabled: dialog.canAct()},
	})
	form.EndFrame(DialogControlTargetList)
}

func targetKindLabel(target core.TargetTemplate) string {
	switch target.(type) {
	case core.TargetTemplateLocalBare:
		return l10n.T("local bare")
	case core.TargetTemplateLocalPodman:
		return l10n.T("local Podman")
	case core.TargetTemplateLocalDocker:
		return l10n.T("local Docker")
	case core.TargetTemplateAppleContainer:
		return l10n.T("Apple container")
	case core.TargetTemplateAwsEc2:
		return "AWS EC2"
	case core.TargetTemplateSshBare:
		return l10n.T("SSH bare")
	case core.TargetTemplateSshPodman:
		return "SSH Podman"
	case core.TargetTemplateSshDocker:
		return "SSH Docker"
	case core.TargetTemplateSshAppleContainer:
		return l10n.T("SSH Apple container")
	case core.TargetTemplateSshNitro:
		return l10n.T("EC2 Nitro sandbox")
	}
	panic(fmt.Sprintf("unknown target template %T", target))
}

// dialogsLines is Rust's str::lines: the text split at line feeds, without a
// trailing empty line and with a carriage return before each feed removed.
func dialogsLines(text string) []string {
	if text == "" {
		return nil
	}
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	for index, line := range lines {
		lines[index] = strings.TrimSuffix(line, "\r")
	}
	return lines
}

func renderWebDialog(frame *chat.Frame, area uv.Rectangle, dialog *WebDialog, surfaces *chat.FrameSurfaces) {
	// The QR is the widest single element, so it decides the box width and
	// only shows when the terminal can hold it plus a border and the footer
	// rows.
	var qrLines []string
	if dialog.qr != nil {
		qrLines = dialogsLines(*dialog.qr)
	}
	qrWidth, hasQR := 0, len(qrLines) > 0
	for _, line := range qrLines {
		qrWidth = max(qrWidth, utf8.RuneCountInString(line))
	}
	// Size against the region a modal may occupy so the QR fit and the box
	// width both respect the screen-edge margin that centering will enforce.
	innerArea := modalArea(area)
	maxInner := max(innerArea.Dx()-2, 0)
	maxQRHeight := max(innerArea.Dy()-6, 0)
	showQR := hasQR && qrWidth <= maxInner && len(qrLines) <= maxQRHeight

	innerWidth := webDialogMinInnerWidth
	var lines []chat.Line
	switch {
	case dialog.confirmStop != nil:
		process := dialog.confirmStop
		innerWidth = 60
		lines = append(lines,
			chat.StyledLine(l10n.T("Stop this Mjolnir server?"), dialogsWarningStyle()),
			chat.RawLine(fmt.Sprintf("%s · PID %d", process.Name, process.Pid)), //l10n:ignore a process name and its PID: PID is written the same everywhere
			chat.RawLine(process.Executable),
			chat.RawLine(""),
			chat.RawLine(l10n.T("Other viewers and dashboards using that server will be disconnected. Mjolnir will request a graceful stop, then retry this port.")),
		)
	case dialog.loading:
		lines = append(lines, chat.StyledLine(l10n.T("Starting web viewer")+chat.ThemeGlyphs().Ellipsis, dialogsWarningStyle()))
	case dialog.message != nil:
		innerWidth = 60
		for _, line := range dialogsLines(*dialog.message) {
			lines = append(lines, chat.StyledLine(line, dialogsWarningStyle()))
		}
		if address := dialog.failedAddress; address != nil {
			lines = append(lines,
				chat.RawLine(l10n.F("Address: %s", address.String())),
				chat.RawLine(""),
				chat.RawLine(l10n.T("Use another port to get connected now. The new port lasts until the daemon restarts.")),
			)
			if dialog.portConflict {
				lines = append(lines, chat.RawLine(l10n.T("Inspect the port to see which process is using it.")))
			}
		}
		if dialog.inspecting {
			lines = append(lines, chat.StyledLine(
				l10n.T("Inspecting listener")+chat.ThemeGlyphs().Ellipsis,
				chat.Style{}.Foreground(chat.ThemePalette().Accent),
			))
		}
		if message := dialog.inspectionMessage; message != nil {
			lines = append(lines, chat.RawLine(""))
			for _, line := range dialogsLines(*message) {
				lines = append(lines, chat.RawLine(line))
			}
		}
		if dialog.listenerIndex >= 0 && dialog.listenerIndex < len(dialog.listeners) {
			process := dialog.listeners[dialog.listenerIndex]
			lines = append(lines,
				chat.RawLine(""),
				chat.RawLine(l10n.F(
					"Process %d of %d: %s (PID %d)",
					dialog.listenerIndex+1,
					len(dialog.listeners),
					process.Name,
					process.Pid,
				)),
				chat.RawLine(process.Executable),
			)
			if reason := process.StopDisabledReason; reason != nil {
				lines = append(lines, chat.RawLine(*reason))
			}
		}
	default:
		if showQR {
			innerWidth = max(innerWidth, qrWidth)
			for _, line := range qrLines {
				lines = append(lines, chat.RawLine(line).Centered())
			}
			lines = append(lines, chat.RawLine(""))
		} else if hasQR {
			lines = append(lines,
				chat.StyledLine(l10n.T("Terminal is too small for a scannable QR code."), dialogsWarningStyle()).Centered(),
				chat.RawLine(""),
			)
		}
		if url := dialog.viewerURL; url != nil {
			// The QR encodes this URL; the text is the fallback for hand
			// entry, so it wraps within the box instead of widening it.
			lines = append(lines, chat.LineFrom(
				chat.StyledSpan(l10n.T("Web: "), chat.Style{}.Foreground(chat.ThemePalette().Muted)),
				chat.StyledSpan(*url, chat.Actionable().Underlined()),
			))
		}
		if code := dialog.viewerCode; code != nil {
			lines = append(lines, chat.LineFrom(
				chat.StyledSpan(l10n.T("Viewer code: "), chat.Style{}.Foreground(chat.ThemePalette().Muted)),
				chat.StyledSpan(*code, chat.Style{}.Foreground(chat.ThemePalette().Accent)),
			))
		}
		if reason := dialog.fallbackReason; reason != nil {
			lines = append(lines, chat.StyledLine(l10n.F("Local fallback: %s", *reason), dialogsWarningStyle()))
		}
	}
	lines = append(lines, chat.RawLine(""))

	innerWidth = max(min(innerWidth, maxInner), 1)
	boxWidth := innerWidth + 2
	paragraph := dialogsParagraph(lines).WithWrap(chat.Wrap{Trim: false})
	wrapped := min(paragraph.LineCount(max(boxWidth-2, 0)), dialogsMaxU16)
	buttonRows := dialog.buttonRows()
	if len(buttonRows) > 1 && len(buttonRows)+2 >= innerArea.Dy() {
		// One row, which scrolls to the focused button, leaves room for the text.
		buttonRows = [][]chat.ButtonSpec[DialogControl]{slices.Concat(buttonRows...)}
	}
	footerHeight := len(buttonRows)
	boxHeight := min(wrapped+2+footerHeight, innerArea.Dy())
	popup := centeredModalFixed(frame, surfaces, boxWidth, boxHeight, area)
	inner := dialogsInner(popup)
	if inner.Dy() == 0 {
		clearDialogFormGeometry(&dialog.form)
		return
	}
	body := uv.Rect(inner.Min.X, inner.Min.Y, inner.Dx(), max(inner.Dy()-footerHeight, 0))
	form := &dialog.form
	form.BeginFrame()
	title := dismissibleModalTitle(&form.Form, popup, l10n.T("Web viewer"), chat.Title(true), true)
	// The text ends in a blank row, which a full body gives up.
	rows := max(wrapped-1, 0)
	viewport := renderScrollingModal(frame, form, popup, chat.Modal().WithTitle(title), body, rows, nil)
	renderViewportText(frame, viewport, paragraph, 0, rows)
	footerTop := max(max(inner.Max.Y-footerHeight, 0), inner.Min.Y)
	for index, buttons := range buttonRows {
		y := footerTop + index
		footer := uv.Rectangle{}
		if y < inner.Max.Y {
			footer = uv.Rect(inner.Min.X, y, inner.Dx(), 1)
		}
		form.RenderActions(frame, footer, buttons)
	}
	form.EndFrame(dialog.defaultControl())
}

// renderQR draws data as a QR code of half-block characters, two module rows
// per text line, with a quiet zone of qrQuietZone modules.
//
// The symbol is the one Rust's qrcode crate builds for the same data at
// error-correction level L: its segmentation into numeric, alphanumeric,
// byte and Kanji runs (qrSegments), the smallest version that holds them,
// and the mask with the lowest penalty score (qrPenalty), the first on a
// tie. rsc.io/qr/coding does the encoding, error correction and placement.
func renderQR(data string) (string, error) {
	code, err := qrEncode([]byte(data))
	if err != nil {
		return "", fmt.Errorf("encode web login QR: %w", err)
	}
	total := code.Size + qrQuietZone*2
	module := func(x, y int) bool {
		x -= qrQuietZone
		y -= qrQuietZone
		if x < 0 || y < 0 {
			return false
		}
		return x < code.Size && y < code.Size && code.Black(x, y)
	}
	var output strings.Builder
	for y := 0; y < total; y += 2 {
		for x := 0; x < total; x++ {
			switch top, bottom := module(x, y), module(x, y+1); {
			case top && bottom:
				output.WriteRune('█')
			case top:
				output.WriteRune('▀')
			case bottom:
				output.WriteRune('▄')
			default:
				output.WriteRune(' ')
			}
		}
		output.WriteByte('\n')
	}
	return output.String(), nil
}

// errQRDataTooLong is the qrcode crate's QrError::DataTooLong.
var errQRDataTooLong = errors.New("data too long")

// qrMode is a QR data mode (the qrcode crate's Mode).
type qrMode uint8

const (
	qrModeNumeric qrMode = iota
	qrModeAlphanumeric
	qrModeByte
	qrModeKanji
)

// qrModeMax is the lowest mode both a and b can encode with (Mode::max over
// its partial order: Numeric < Alphanumeric, everything < Byte).
func qrModeMax(a, b qrMode) qrMode {
	switch {
	case a == b:
		return a
	case (a == qrModeNumeric && b == qrModeAlphanumeric) || b == qrModeByte:
		return b
	case (a == qrModeAlphanumeric && b == qrModeNumeric) || a == qrModeByte:
		return a
	default:
		return qrModeByte
	}
}

// qrSizeClass is which of the three character-count widths a version uses.
func qrSizeClass(version coding.Version) int {
	switch {
	case version <= 9:
		return 0
	case version <= 26:
		return 1
	default:
		return 2
	}
}

var qrLengthBits = [4][3]int{
	qrModeNumeric:      {10, 12, 14},
	qrModeAlphanumeric: {9, 11, 13},
	qrModeByte:         {8, 16, 16},
	qrModeKanji:        {8, 10, 12},
}

// qrSegment is the qrcode crate's Segment: data[begin:end] in one mode.
type qrSegment struct {
	mode       qrMode
	begin, end int
}

// encodedLen is Segment::encoded_len: the mode indicator, the character
// count and the data bits.
func (s qrSegment) encodedLen(version coding.Version) int {
	chars := s.end - s.begin
	data := 0
	switch s.mode {
	case qrModeNumeric:
		data = (chars*10 + 2) / 3
	case qrModeAlphanumeric:
		data = (chars*11 + 1) / 2
	case qrModeByte:
		data = chars * 8
	case qrModeKanji:
		chars /= 2
		data = chars * 13
	}
	return 4 + qrLengthBits[s.mode][qrSizeClass(version)] + data
}

// qrCharSet is the qrcode crate's ExclCharSet: the groups a byte falls in
// when choosing a mode.
func qrCharSet(c byte) int {
	switch {
	case c == 0x20 || c == 0x24 || c == 0x25 || c == 0x2a || c == 0x2b || (0x2d <= c && c <= 0x2f) || c == 0x3a:
		return 1 // Symbol
	case '0' <= c && c <= '9':
		return 2 // Numeric
	case 'A' <= c && c <= 'Z':
		return 3 // Alpha
	case 0x81 <= c && c <= 0x9f:
		return 4 // KanjiHi1
	case 0xe0 <= c && c <= 0xea:
		return 5 // KanjiHi2
	case c == 0xeb:
		return 6 // KanjiHi3
	case c == 0x40 || (0x5b <= c && c <= 0x7e) || c == 0x80 || (0xa0 <= c && c <= 0xbf):
		return 7 // KanjiLo1
	case (0xc0 <= c && c <= 0xdf) || (0xec <= c && c <= 0xfc):
		return 8 // KanjiLo2
	default:
		return 9 // Byte
	}
}

// The parser's states and actions (the qrcode crate's State and Action).
const (
	qrStateInit      = 0
	qrStateNumeric   = 10
	qrStateAlpha     = 20
	qrStateByte      = 30
	qrStateKanjiHi12 = 40
	qrStateKanjiHi3  = 50
	qrStateKanji     = 60
)

type qrAction uint8

const (
	qrActionIdle qrAction = iota
	qrActionNumeric
	qrActionAlpha
	qrActionByte
	qrActionKanji
	qrActionKanjiAndSingleByte
)

type qrTransition struct {
	state  int
	action qrAction
}

// qrStateTransition is STATE_TRANSITION[state + character set]. The columns
// are End, Symbol, Numeric, Alpha, KanjiHi1, KanjiHi2, KanjiHi3, KanjiLo1,
// KanjiLo2, Byte.
var qrStateTransition = [70]qrTransition{
	// Init state:
	{qrStateInit, qrActionIdle}, {qrStateAlpha, qrActionIdle}, {qrStateNumeric, qrActionIdle},
	{qrStateAlpha, qrActionIdle}, {qrStateKanjiHi12, qrActionIdle}, {qrStateKanjiHi12, qrActionIdle},
	{qrStateKanjiHi3, qrActionIdle}, {qrStateByte, qrActionIdle}, {qrStateByte, qrActionIdle},
	{qrStateByte, qrActionIdle},
	// Numeric state:
	{qrStateInit, qrActionNumeric}, {qrStateAlpha, qrActionNumeric}, {qrStateNumeric, qrActionIdle},
	{qrStateAlpha, qrActionNumeric}, {qrStateKanjiHi12, qrActionNumeric}, {qrStateKanjiHi12, qrActionNumeric},
	{qrStateKanjiHi3, qrActionNumeric}, {qrStateByte, qrActionNumeric}, {qrStateByte, qrActionNumeric},
	{qrStateByte, qrActionNumeric},
	// Alpha state:
	{qrStateInit, qrActionAlpha}, {qrStateAlpha, qrActionIdle}, {qrStateNumeric, qrActionAlpha},
	{qrStateAlpha, qrActionIdle}, {qrStateKanjiHi12, qrActionAlpha}, {qrStateKanjiHi12, qrActionAlpha},
	{qrStateKanjiHi3, qrActionAlpha}, {qrStateByte, qrActionAlpha}, {qrStateByte, qrActionAlpha},
	{qrStateByte, qrActionAlpha},
	// Byte state:
	{qrStateInit, qrActionByte}, {qrStateAlpha, qrActionByte}, {qrStateNumeric, qrActionByte},
	{qrStateAlpha, qrActionByte}, {qrStateKanjiHi12, qrActionByte}, {qrStateKanjiHi12, qrActionByte},
	{qrStateKanjiHi3, qrActionByte}, {qrStateByte, qrActionIdle}, {qrStateByte, qrActionIdle},
	{qrStateByte, qrActionIdle},
	// KanjiHi12 state:
	{qrStateInit, qrActionKanjiAndSingleByte}, {qrStateAlpha, qrActionKanjiAndSingleByte},
	{qrStateNumeric, qrActionKanjiAndSingleByte}, {qrStateKanji, qrActionIdle}, {qrStateKanji, qrActionIdle},
	{qrStateKanji, qrActionIdle}, {qrStateKanji, qrActionIdle}, {qrStateKanji, qrActionIdle},
	{qrStateKanji, qrActionIdle}, {qrStateByte, qrActionKanjiAndSingleByte},
	// KanjiHi3 state:
	{qrStateInit, qrActionKanjiAndSingleByte}, {qrStateAlpha, qrActionKanjiAndSingleByte},
	{qrStateNumeric, qrActionKanjiAndSingleByte}, {qrStateKanji, qrActionIdle}, {qrStateKanji, qrActionIdle},
	{qrStateKanjiHi12, qrActionKanjiAndSingleByte}, {qrStateKanjiHi3, qrActionKanjiAndSingleByte},
	{qrStateKanji, qrActionIdle}, {qrStateByte, qrActionKanjiAndSingleByte},
	{qrStateByte, qrActionKanjiAndSingleByte},
	// Kanji state:
	{qrStateInit, qrActionKanji}, {qrStateAlpha, qrActionKanji}, {qrStateNumeric, qrActionKanji},
	{qrStateAlpha, qrActionKanji}, {qrStateKanjiHi12, qrActionIdle}, {qrStateKanjiHi12, qrActionIdle},
	{qrStateKanjiHi3, qrActionIdle}, {qrStateByte, qrActionKanji}, {qrStateByte, qrActionKanji},
	{qrStateByte, qrActionKanji},
}

// qrParse is the qrcode crate's Parser: data split into runs that each fit
// one mode exactly, before any merging.
func qrParse(data []byte) []qrSegment {
	var segments []qrSegment
	state, begin := qrStateInit, 0
	for index := 0; index <= len(data); index++ {
		set := 0 // End
		if index < len(data) {
			set = qrCharSet(data[index])
		}
		transition := qrStateTransition[state+set]
		state = transition.state
		var mode qrMode
		switch transition.action {
		case qrActionIdle:
			continue
		case qrActionNumeric:
			mode = qrModeNumeric
		case qrActionAlpha:
			mode = qrModeAlphanumeric
		case qrActionByte:
			mode = qrModeByte
		case qrActionKanji:
			mode = qrModeKanji
		case qrActionKanjiAndSingleByte:
			nextBegin := index - 1
			if begin == nextBegin {
				mode = qrModeByte
			} else {
				segments = append(segments,
					qrSegment{mode: qrModeKanji, begin: begin, end: nextBegin},
					qrSegment{mode: qrModeByte, begin: nextBegin, end: nextBegin + 1},
				)
				begin = nextBegin + 1
				continue
			}
		}
		segments = append(segments, qrSegment{mode: mode, begin: begin, end: index})
		begin = index
	}
	return segments
}

// qrOptimize is the qrcode crate's Optimizer: adjacent runs merge, left to
// right, while the merged run is no longer than the two apart.
func qrOptimize(segments []qrSegment, version coding.Version) []qrSegment {
	if len(segments) == 0 {
		return nil
	}
	var optimized []qrSegment
	last := segments[0]
	lastSize := last.encodedLen(version)
	for _, segment := range segments[1:] {
		size := segment.encodedLen(version)
		merged := qrSegment{mode: qrModeMax(last.mode, segment.mode), begin: last.begin, end: segment.end}
		mergedSize := merged.encodedLen(version)
		if lastSize+size >= mergedSize {
			last, lastSize = merged, mergedSize
		} else {
			optimized = append(optimized, last)
			last, lastSize = segment, size
		}
	}
	return append(optimized, last)
}

// qrKanji is the Kanji mode encoding (the qrcode crate's push_kanji_data),
// which rsc.io/qr/coding does not provide: Shift JIS byte pairs, 13 bits
// each.
type qrKanji string

func (s qrKanji) Check() error {
	if len(s)%2 != 0 {
		return errors.New("invalid character")
	}
	return nil
}

func (s qrKanji) Bits(version coding.Version) int {
	return 4 + qrLengthBits[qrModeKanji][qrSizeClass(version)] + 13*(len(s)/2)
}

func (s qrKanji) Encode(bits *coding.Bits, version coding.Version) {
	bits.Write(8, 4)
	bits.Write(uint(len(s)/2), qrLengthBits[qrModeKanji][qrSizeClass(version)])
	for index := 0; index+1 < len(s); index += 2 {
		point := uint(s[index])<<8 | uint(s[index+1])
		if point < 0xe040 {
			point -= 0x8140
		} else {
			point -= 0xc140
		}
		bits.Write(((point>>8)*0xc0+(point&0xff))&0x1fff, 13)
	}
}

// qrEncode builds the symbol the qrcode crate builds for data at level L.
func qrEncode(data []byte) (*coding.Code, error) {
	segments := qrParse(data)
	for _, optimizeFor := range []coding.Version{9, 26, 40} {
		optimized := qrOptimize(segments, optimizeFor)
		totalBits := 0
		for _, segment := range optimized {
			totalBits += segment.encodedLen(optimizeFor)
		}
		if totalBits > optimizeFor.DataBytes(coding.L)*8 {
			continue
		}
		version := coding.Version(coding.MinVersion)
		for version.DataBytes(coding.L)*8 < totalBits {
			version++
		}
		encodings := make([]coding.Encoding, 0, len(optimized))
		for _, segment := range optimized {
			text := string(data[segment.begin:segment.end])
			switch segment.mode {
			case qrModeNumeric:
				encodings = append(encodings, coding.Num(text))
			case qrModeAlphanumeric:
				encodings = append(encodings, coding.Alpha(text))
			case qrModeByte:
				encodings = append(encodings, coding.String(text))
			case qrModeKanji:
				encodings = append(encodings, qrKanji(text))
			}
		}
		var best *coding.Code
		bestPenalty := 0
		for mask := coding.Mask(0); mask < 8; mask++ {
			plan, err := coding.NewPlan(version, coding.L, mask)
			if err != nil {
				return nil, err
			}
			code, err := plan.Encode(encodings...)
			if err != nil {
				return nil, err
			}
			// The first mask with the lowest penalty wins, as Rust's
			// min_by_key keeps the first minimum.
			if penalty := qrPenalty(code); best == nil || penalty < bestPenalty {
				best, bestPenalty = code, penalty
			}
		}
		return best, nil
	}
	return nil, errQRDataTooLong
}

// qrPenalty is the qrcode crate's compute_total_penalty_scores for a normal
// QR symbol: runs of one colour, 2×2 blocks, finder-like patterns and the
// dark/light balance.
func qrPenalty(code *coding.Code) int {
	width := code.Size
	dark := func(x, y int) bool { return code.Black(x, y) }
	total := 0
	for _, horizontal := range []bool{true, false} {
		at := func(i, j int) bool {
			if horizontal {
				return dark(j, i)
			}
			return dark(i, j)
		}
		// Every 5+N adjacent modules of one colour in a row or column score
		// 3+N.
		for i := 0; i < width; i++ {
			run := 1
			for j := 1; j <= width; j++ {
				if j < width && at(i, j) == at(i, j-1) {
					run++
					continue
				}
				if run >= 5 {
					total += run - 2
				}
				run = 1
			}
		}
	}
	// Every 2×2 block of one colour, overlapping blocks counted, scores 3.
	for i := 0; i < width-1; i++ {
		for j := 0; j < width-1; j++ {
			this := dark(i, j)
			if this == dark(i+1, j) && this == dark(i, j+1) && this == dark(i+1, j+1) {
				total += 3
			}
		}
	}
	// Every `#.###.#` without four light modules on one side scores 40; the
	// three real finder patterns account for the 360 taken off.
	pattern := [7]bool{true, false, true, true, true, false, true}
	for _, horizontal := range []bool{true, false} {
		score := 0
		for i := 0; i < width; i++ {
			at := func(k int) bool {
				if horizontal {
					return dark(k, i)
				}
				return dark(i, k)
			}
			for j := 0; j < width-6; j++ {
				matches := true
				for k := range pattern {
					if at(j+k) != pattern[k] {
						matches = false
						break
					}
				}
				if !matches {
					continue
				}
				check := func(k int) bool { return 0 <= k && k < width && at(k) }
				before, after := false, false
				for k := j - 4; k < j; k++ {
					before = before || check(k)
				}
				for k := j + 7; k < j+11; k++ {
					after = after || check(k)
				}
				if !before || !after {
					score += 40
				}
			}
		}
		total += score - 360
	}
	// The deviation from half dark modules, scored linearly up to 100.
	darkModules := 0
	for y := 0; y < width; y++ {
		for x := 0; x < width; x++ {
			if dark(x, y) {
				darkModules++
			}
		}
	}
	ratio := darkModules * 200 / (width * width)
	if ratio >= 100 {
		total += ratio - 100
	} else {
		total += 100 - ratio
	}
	return total
}

func renderRepositoryOrigin(frame *chat.Frame, area uv.Rectangle, dialog *RepositoryOriginDialog, surfaces *chat.FrameSurfaces) {
	var lines []chat.Line
	// A short terminal cuts the text off at the bottom, so the reason comes first.
	if dialog.error != nil {
		lines = append(dialogsMessageLines(*dialog.error, dialogsWarningStyle()), chat.RawLine(""))
	}
	lines = append(lines,
		chat.RawLine(l10n.F("Repository: %s", dialog.repositoryID)),
		chat.RawLine(""),
		chat.RawLine(l10n.F("The configured source does not contain checkpoint base %s.", dialog.missingCommit)),
		chat.RawLine(l10n.F("Checkpoint origin: %s", dialog.archivedOrigin)),
		chat.RawLine(l10n.F("Configured source checked: %s", dialog.configuredOrigin)),
		chat.RawLine(""),
		chat.RawLine(l10n.T("Enter a GitHub origin or absolute local path that contains this history:")),
	)
	bodyParagraph := dialogsParagraph(lines).WithWrap(chat.Wrap{Trim: false})
	const controlsHeight = 5
	popup := centeredModal(frame, surfaces, 76, popupHeight(&bodyParagraph, 76, 7, controlsHeight, area), area)
	inner := dialogsInner(popup)
	if inner.Dy() == 0 {
		clearDialogFormGeometry(&dialog.form)
		return
	}
	// When the text does not fit, it takes the rows of the hint and its blank
	// lines, leaving the field and the buttons.
	total := bodyParagraph.LineCount(inner.Dx())
	controls := controlsHeight
	if total+controlsHeight > inner.Dy() {
		controls = 2
	}
	text := uv.Rect(inner.Min.X, inner.Min.Y, inner.Dx(), max(inner.Dy()-controls, 0))
	form := &dialog.form
	form.BeginFrame()
	title := dismissibleModalTitle(&form.Form, popup, l10n.T("Repository history is missing"), chat.Title(true), true)
	viewport := renderScrollingModal(frame, form, popup, chat.Modal().WithTitle(title), text, total, nil)
	renderViewportText(frame, viewport, bodyParagraph, 0, total)
	footer := uv.Rect(inner.Min.X, max(inner.Max.Y-1, 0), inner.Dx(), 1)
	fieldY := inner.Min.Y + text.Dy()
	fieldRows := min(footer.Min.Y-fieldY, 1)
	// The field starts one column after the label, however long the
	// language makes it.
	label := l10n.Tc("repository origin", "Source:")
	labelCells := chat.RawLine(label).Width() + 1
	labelWidth := min(labelCells, inner.Dx())
	frame.RenderWidget(dialogsTextParagraph(label), uv.Rect(inner.Min.X, fieldY, labelWidth, fieldRows))
	field := uv.Rect(inner.Min.X+labelWidth, fieldY, max(inner.Dx()-labelCells, 0), fieldRows)
	if controls == controlsHeight {
		frame.RenderWidget(
			dialogsTextParagraph(l10n.T("Type or paste into Source · Tab moves · Enter checks")).
				WithStyle(chat.Style{}.Foreground(chat.ThemePalette().Muted)),
			uv.Rect(inner.Min.X, inner.Max.Y-3, inner.Dx(), 1),
		)
	}
	chat.PathFieldRender(frame, field, &dialog.replacement, &form.Form, DialogControlField)
	form.RenderActions(frame, footer, []chat.ButtonSpec[DialogControl]{
		{ID: DialogControlCancel, Label: l10n.T("Cancel"), Enabled: true},
		{ID: DialogControlPrimary, Label: l10n.T("Check origin"), Enabled: !dialog.submitting},
	})
	form.EndFrame(DialogControlField)
}

// sessionLine is the line that says which session a dialog is about: its
// name when the caller knows one (sessionName non-nil and not empty), else
// its id.
func sessionLine(sessionID string, sessionName *chat.SessionName, width int) chat.Line {
	name := chat.SessionName{Title: sessionID}
	if sessionName != nil && sessionName.Title != "" {
		name = *sessionName
	}
	shown := name.Fit(max(width-chat.RawLine(l10n.F("Session: %s", "")).Width(), 0), TruncateSummary)
	return chat.RawLine(l10n.F("Session: %s", shown))
}

// confirmationBody is the title and body of one confirmation, without its
// buttons.
//
// Split out so the wording a dialog shows can be asserted without rendering
// a frame and reading cells back.
func (dashboard *DashboardState) confirmationBody(confirmation Confirmation, sessionName *chat.SessionName, width int) (string, []chat.Line) {
	warning := dialogsWarningStyle()
	switch c := confirmation.(type) {
	case ConfirmationRepairRepositoryRemotes:
		lines := make([]chat.Line, 0, 6*len(c.Repairs))
		for _, repair := range c.Repairs {
			lines = append(lines,
				chat.RawLine(repair.Path),
				chat.RawLine(l10n.F("Branch %s tracks missing remote %s.", repair.Branch, repair.MissingRemote)),
				chat.RawLine(l10n.F("Set its tracking remote to %s.", repair.ReplacementRemote)),
				chat.RawLine(l10n.F("Fetch: %s", repair.FetchURL)),
				chat.RawLine(l10n.F("Push: %s", strings.Join(repair.PushURLs, ", "))),
				chat.RawLine(""),
			)
		}
		return l10n.T("Repair Git tracking?"), lines
	case ConfirmationConfigurationRepair:
		return l10n.T(" Configuration repair "), append(dialogsMessageLines(c.Error, chat.Style{}),
			chat.RawLine(""),
			chat.RawLine(l10n.T("Open settings to restore the named entries. The session and its history are retained.")),
		)
	case ConfirmationLaunchFailed:
		var resolve string
		switch {
		case c.Final && c.Kept:
			resolve = l10n.T("The same settings cannot start this session. Dismiss, follow the guidance below, then select the failed session to remove it.")
		case c.Final:
			resolve = l10n.T("The same settings cannot start this session. Dismiss, then follow the guidance below.")
		case c.Retry != nil:
			resolve = l10n.T("Resolve the problem below, then Retry launch with the same settings.")
		default:
			resolve = l10n.T("Dismiss, resolve the problem below, then select the failed session to retry or remove it.")
		}
		lines := []chat.Line{
			chat.RawLine(l10n.T("The session could not start. This message stays until you dismiss it.")),
			chat.RawLine(resolve),
			chat.RawLine(""),
		}
		if strings.Contains(c.Error, "Operation not permitted") && strings.Contains(c.Error, "chmod") {
			lines = append(lines,
				chat.RawLine(l10n.T("The container user cannot change the uploaded worker's permissions. If using a custom image, try the standard Mjolnir agent image. Include the diagnostic below when reporting this problem.")),
				chat.RawLine(""),
			)
		}
		for _, line := range dialogsLines(c.Error) {
			lines = append(lines, chat.RawLine(line))
		}
		return l10n.T(" Launch failed "), lines
	case ConfirmationImportFailed:
		lines := []chat.Line{
			chat.RawLine(l10n.T("The session was not imported.")),
			chat.RawLine(l10n.T("Resolve the problem below, then import the session again.")),
			chat.RawLine(""),
		}
		for _, line := range dialogsLines(c.Error) {
			lines = append(lines, chat.RawLine(line))
		}
		return l10n.T(" Import failed "), lines
	case ConfirmationDismiss:
		if c.Intent == DismissalIntentCancelImport {
			return l10n.T(" Cancel import? "), []chat.Line{
				chat.RawLine(l10n.T("The active import has not finished.")),
				chat.RawLine(l10n.T("Keep importing, or cancel the operation?")),
			}
		}
		return l10n.T(" Discard Settings changes? "), []chat.Line{
			chat.RawLine(l10n.T("Settings has unsaved changes.")),
			chat.RawLine(l10n.T("Keep editing to preserve them, or discard the draft.")),
		}
	case ConfirmationInstallMbx:
		lines := []chat.Line{
			chat.RawLine(l10n.F(
				"This installs the pinned mbx release (a build cache shared by your sessions) on %s and runs `mbx setup --yes`.",
				c.Host,
			)),
			chat.RawLine(""),
			chat.RawLine(l10n.F("It edits `%s` to add mbx to PATH.", c.ProfileFile)),
		}
		if c.ProfileWarning != nil {
			lines = append(lines, chat.RawLine(""), chat.RawLine(*c.ProfileWarning))
		} else {
			lines = append(lines, chat.RawLine(l10n.T("New login shells will pick up the PATH change.")))
		}
		if c.ManualPathLine != nil {
			lines = append(lines, chat.RawLine(*c.ManualPathLine))
		}
		if c.Upgrading {
			return l10n.T(" Upgrade mbx? "), lines
		}
		return l10n.T(" Install mbx? "), lines
	case ConfirmationConvertRawCheckout:
		preview := c.Preview
		lines := []chat.Line{chat.RawLine(preview.SummaryLine()), chat.RawLine("")}
		for _, line := range preview.WarningLines() {
			lines = append(lines, chat.StyledLine(line, warning))
		}
		return l10n.T(" Move this checkout into the target? "), lines
	case ConfirmationDestroyStopped:
		return l10n.T(" Destroy suspended session? "), []chat.Line{
			sessionLine(c.SessionID, sessionName, width),
			chat.RawLine(""),
			chat.RawLine(l10n.T("Mjolnir will permanently destroy the recovery archive and session record.")),
			chat.RawLine(l10n.T("The managed clone and any unpublished work in its recovery copy will be removed.")),
		}
	case ConfirmationSuspendInterrupt:
		lines := []chat.Line{sessionLine(c.SessionID, sessionName, width), chat.RawLine("")}
		lines = append(lines, dialogsMessageLines(l10n.F("Suspension refused: %s", c.Error), warning)...)
		lines = append(lines,
			chat.RawLine(""),
			chat.RawLine(l10n.T("Wait for active work to finish and retry, or interrupt it and suspend now.")),
		)
		if c.Consent.DiscardUntracked || c.Consent.AbortOperations {
			lines = append(lines, chat.RawLine(l10n.T("Previously confirmed workspace discard and operation consent is preserved.")))
		}
		return l10n.T(" Interrupt work to suspend? "), lines
	case ConfirmationCloseFailed:
		lines := []chat.Line{
			sessionLine(c.SessionID, sessionName, width),
			chat.RawLine(""),
			chat.StyledLine(l10n.T("Without a checkpoint, work stored only in the deleted environment is lost forever."), warning),
			chat.RawLine(""),
		}
		lines = append(lines, dialogsMessageLines(l10n.F("Suspension failed: %s", c.Error), warning)...)
		if nestedRepositoryCheckpointFailure(c.Error) {
			lines = append(lines,
				chat.RawLine(""),
				chat.StyledLine(l10n.T("Ignore and Suspend omits untracked nested Git repositories from the recovery copy."), warning),
				chat.StyledLine(l10n.T("Files inside them will not be recoverable after suspension removes the environment."), warning),
			)
		}
		return l10n.T(" Suspension could not complete "), lines
	case ConfirmationRestartAgent:
		interrupted := ""
		if c.Interrupting {
			interrupted = l10n.T("Any running turn will be interrupted.")
		}
		return l10n.T(" Restart agent? "), []chat.Line{
			sessionLine(c.SessionID, sessionName, width),
			chat.RawLine(""),
			chat.RawLine(l10n.T("Restart the worker and harness inside the existing container.")),
			chat.RawLine(l10n.T("The container filesystem, workspace, and caches are preserved.")),
			chat.RawLine(interrupted),
		}
	case ConfirmationRestartContainer:
		title := l10n.T(" Restart agent ")
		switch {
		case c.Preview.Settings != nil:
			title = l10n.T(" Apply container settings and restart? ")
		case c.UpgradeOnly:
			title = l10n.T(" Upgrade container and restart? ")
		}
		targetImageID := l10n.T("not cached")
		if c.Preview.TargetImageID != nil {
			targetImageID = *c.Preview.TargetImageID
		}
		return title, []chat.Line{
			sessionLine(c.SessionID, sessionName, width),
			chat.RawLine(""),
			chat.RawLine(l10n.F("Current image: %s (%s)", c.Preview.CurrentImage, c.Preview.CurrentImageID)),
			chat.RawLine(l10n.F("Target image: %s (%s)", c.Preview.TargetImage, targetImageID)),
			chat.RawLine(l10n.T("Restart agent keeps the current container and its filesystem; it interrupts any running turn.")),
			chat.RawLine(l10n.T("Container upgrade reattaches the existing workspace and build cache mounts.")),
			chat.StyledLine(l10n.T("Writable-layer state, including manually installed packages, may be lost."), warning),
			chat.RawLine(l10n.T("A checkpoint does not preserve the whole environment.")),
			chat.RawLine(l10n.T("Upgrades wait for accepted work; pending upgrades can be cancelled.")),
		}
	case ConfirmationInterruptWork:
		title := l10n.T(" Suspend while working? ")
		consequence := l10n.T("Suspending ends that turn, saves a recovery copy, and frees the target.")
		if c.Restart {
			title = l10n.T(" Restart while working? ")
			consequence = l10n.T("Restarting ends that turn; the workspace and the conversation so far are kept.")
		}
		return title, []chat.Line{
			sessionLine(c.SessionID, sessionName, width),
			chat.RawLine(""),
			chat.StyledLine(l10n.T("The agent is in the middle of a turn."), warning),
			chat.RawLine(consequence),
		}
	case ConfirmationInterruptAll:
		var running string
		switch {
		case c.ParentRunning && c.SubagentsRunning == 0:
			running = l10n.T("This session's turn is running.")
		case c.ParentRunning:
			running = l10n.Count(c.SubagentsRunning,
				"This session and %d sub-agent have turns running.",
				"This session and %d sub-agents have turns running.",
				c.SubagentsRunning)
		default:
			running = l10n.Count(c.SubagentsRunning,
				"%d sub-agent has a turn running.",
				"%d sub-agents have turns running.",
				c.SubagentsRunning)
		}
		return l10n.T(" Interrupt all? "), []chat.Line{
			sessionLine(c.SessionID, sessionName, width),
			chat.RawLine(""),
			chat.StyledLine(running, warning),
			chat.RawLine(l10n.T("Interrupting ends those turns. The sessions keep running, and their workspaces and conversations are kept.")),
		}
	case ConfirmationSuspendSession:
		return l10n.T(" Suspend session? "), suspendSessionBody(c, sessionName, width)
	case ConfirmationRecoverFailed:
		lines := []chat.Line{sessionLine(c.SessionID, sessionName, width), chat.RawLine("")}
		if c.Error != nil {
			lines = append(lines, dialogsMessageLines(l10n.F("Failed: %s", *c.Error), warning)...)
		} else {
			lines = append(lines, chat.RawLine(l10n.T("This session failed without a recorded error.")))
		}
		lines = append(lines, chat.RawLine(""))
		switch {
		case c.RetryLaunch:
			lines = append(lines,
				chat.RawLine(l10n.T("Relaunch this session with its saved settings.")),
				chat.RawLine(l10n.T("Prompts that failed with the previous launch are not resent.")),
			)
		case c.Recoverable:
			lines = append(lines,
				chat.RawLine(l10n.T("Recover repairs the existing environment, or restores its recovery copy if absent.")),
				chat.RawLine(l10n.T("Its transcript is readable either way; opening it changes nothing.")),
			)
		case c.Refusal != "":
			lines = append(lines, dialogsMessageLines(c.Refusal, chat.Style{})...)
		default:
			lines = append(lines,
				chat.RawLine(l10n.T("There is no retained environment or verified recovery copy to resume.")),
				chat.RawLine(l10n.T("Its transcript is still readable.")),
			)
		}
		return l10n.T(" Session failed "), lines
	case ConfirmationRecoverMove:
		operation := &c.Operation
		profile := l10n.T("current profile")
		if operation.Selection.ProfileID != nil {
			profile = *operation.Selection.ProfileID
		}
		target := l10n.T("current target")
		if operation.Selection.TargetTemplateID != nil {
			target = *operation.Selection.TargetTemplateID
		}
		outcome := l10n.F("Move needs recovery at destination %s / %s.", profile, target)
		switch operation.Phase {
		case core.MovePhaseFailed:
			outcome = l10n.F("Move failed at destination %s / %s.", profile, target)
		case core.MovePhaseCancelled:
			outcome = l10n.F("Move was cancelled at destination %s / %s.", profile, target)
		default:
		}
		lines := []chat.Line{
			chat.RawLine(l10n.F("Session: %s", operation.Selection.SessionID)),
			chat.RawLine(""),
			chat.StyledLine(outcome, warning),
		}
		review := dashboard.moveRecoveryReview(operation)
		if review.subagentChoiceApplies(dashboard) {
			review.subagents.locked = true
			for _, box := range review.subagents.boxes() {
				lines = append(lines, chat.RawLine(chat.CheckboxMarker(box.checked)+" "+box.label))
			}
		}
		if operation.Error != nil {
			lines = append(lines, chat.StyledLine(l10n.F("Error: %s", *operation.Error), warning))
		}
		lines = append(lines, chat.RawLine(""))
		if operation.QueueAdmissionIncomplete() {
			lines = append(lines,
				chat.RawLine(l10n.T("Some queued work may already have been accepted; only retry on this exact destination.")),
				chat.RawLine(l10n.T("Resume with previous settings is unavailable until queue admission finishes.")),
			)
		} else {
			lines = append(lines,
				chat.RawLine(l10n.T("Retry move keeps the failed destination and queue choice.")),
				chat.RawLine(l10n.T("Resume with previous settings restores the source configuration instead.")),
			)
		}
		if operation.Queue == core.ResumeQueueDispositionStart {
			lines = append(lines, chat.RawLine(l10n.T("Queued work was selected to run after the move.")))
		} else {
			lines = append(lines, chat.RawLine(l10n.T("Queued work was selected for discard.")))
		}
		return l10n.T(" Move recovery "), lines
	case ConfirmationForceDestroy:
		return l10n.T(" Destroy session? "), []chat.Line{
			sessionLine(c.SessionID, sessionName, width),
			chat.RawLine(""),
			chat.RawLine(l10n.T("Permanently destroy this session, its environment, and its recovery archive?")),
			chat.RawLine(l10n.T("Cleanup failures warn about remaining resources; the session is still removed.")),
			chat.RawLine(l10n.T("The managed clone and any unpublished work in its recovery copy will be removed.")),
		}
	}
	panic(fmt.Sprintf("unknown confirmation %T", confirmation))
}

// suspendBlockerLines lists what stops a checkpoint and how to fix it.
func suspendBlockerLines(blockers []core.SuspendBlocker, all bool) []chat.Line {
	var lines []chat.Line
	for index := range blockers {
		blocker := &blockers[index]
		if index > 0 {
			lines = append(lines, chat.RawLine(""))
		}
		title := blocker.DisplayTitle()
		if len(blocker.Paths) != 0 {
			title = l10n.Count(len(blocker.Paths), "%d. %s (%d item)", "%d. %s (%d items)", index+1, title, len(blocker.Paths))
		}
		lines = append(lines, chat.StyledLine(title, dialogsWarningStyle()))
		limit := len(blocker.Paths)
		if !all {
			limit = min(limit, 5)
		}
		for _, path := range blocker.Paths[:limit] {
			lines = append(lines, chat.RawLine("  - "+core.VisiblePath(path)))
		}
		if more := len(blocker.Paths) - limit; more > 0 {
			lines = append(lines, chat.RawLine(l10n.Count(more, "  and %d more (v to view all)", "  and %d more (v to view all)", more)))
		}
		lines = append(lines, chat.RawLine(l10n.F("  Fix: %s", core.VisibleText(blocker.Remedy))))
	}
	return lines
}

func abortedOperationsLine(operations []core.GitOperation) chat.Line {
	return chat.StyledLine(core.DisplayOperationsToAbort(operations), dialogsWarningStyle())
}

// untrackedPathLines lists paths, only the first few unless all.
func untrackedPathLines(paths []string, all bool) []chat.Line {
	limit := len(paths)
	if !all {
		limit = min(limit, 5)
	}
	lines := make([]chat.Line, 0, limit+1)
	for _, path := range paths[:limit] {
		lines = append(lines, chat.RawLine("  "+path))
	}
	if more := len(paths) - limit; more > 0 {
		lines = append(lines, chat.StyledLine(
			l10n.Count(more, "  and %d more (v to view all)", "  and %d more (v to view all)", more),
			chat.Style{}.Foreground(chat.ThemePalette().Muted),
		))
	}
	return lines
}

// suspendSessionBody is the body of the suspend confirmation.
func suspendSessionBody(c ConfirmationSuspendSession, sessionName *chat.SessionName, width int) []chat.Line {
	warning := dialogsWarningStyle()
	lines := []chat.Line{sessionLine(c.SessionID, sessionName, width)}
	preflight := c.Preflight
	if c.ConfirmingHistoryOnly {
		lines = append(lines,
			chat.RawLine(l10n.T("Discard workspace Git changes and save session history only?")),
			chat.RawLine(l10n.T("Resuming will start from a fresh checkout with your conversation history intact.")),
			chat.RawLine(l10n.T("Removing the clone removes its shared .git directory, invalidating linked worktrees outside the clone (including locked ones) and discarding their unpushed commits and staged changes.")),
		)
	}
	switch {
	case preflight != nil && c.ConfirmingHistoryOnly:
	case preflight == nil:
		if c.ResolvingBlockers {
			lines = append(lines, chat.RawLine(l10n.T("Fixing safe blockers…")))
		} else {
			lines = append(lines, chat.RawLine(l10n.T("Checking workspace…")))
		}
		return lines
	case preflight.HasBlockers():
		lines = append(lines, chat.StyledLine(
			l10n.T("Cannot suspend until these blockers are resolved:"),
			chat.Style{}.Foreground(chat.ThemePalette().Error),
		))
		lines = append(lines, suspendBlockerLines(preflight.Blockers, c.ViewingAllUntracked)...)
	default:
		lines = append(lines,
			chat.RawLine(l10n.T("Save a recovery copy and release the environment.")),
			chat.RawLine(l10n.T("You can resume this session later.")),
		)
		if preflight.Raw {
			lines = append(lines, chat.StyledLine(
				l10n.T("Raw checkout is kept in place; untracked files do not travel with the snapshot."),
				warning,
			))
		}
		if operations := preflight.OperationsToAbort(); len(operations) > 0 {
			lines = append(lines, abortedOperationsLine(operations))
		}
		if notice, ok := preflight.DisplayOperationsLeftBehind(); ok {
			lines = append(lines, chat.StyledLine(notice, warning))
		}
		if untrackedPaths := preflight.UntrackedDisplayPaths(); len(untrackedPaths) > 0 {
			count := len(untrackedPaths)
			heading := l10n.Count(count,
				"%d untracked file will not be kept (ignored files are never kept):",
				"%d untracked files will not be kept (ignored files are never kept):",
				count)
			if preflight.Raw {
				heading = l10n.Count(count,
					"%d untracked file stay in the raw checkout:",
					"%d untracked files stay in the raw checkout:",
					count)
			}
			lines = append(lines, chat.StyledLine(heading, warning))
			lines = append(lines, untrackedPathLines(untrackedPaths, c.ViewingAllUntracked)...)
		}
	}
	if warningText, ok := core.DisplayOwningChildrenSuspendWarning(preflight.OwningChildrenToSuspend); ok {
		lines = append(lines, chat.StyledLine(warningText, warning))
	}
	if preflight.Interrupting {
		lines = append(lines, chat.RawLine(l10n.T("A turn is currently running; suspend will ask before interrupting.")))
	}
	if warningText, ok := core.SuspendWarningNaming(c.ChildWarningTitles); ok {
		lines = append(lines, chat.StyledLine(warningText+".", warning))
	}
	return lines
}

func renderConfirmation(frame *chat.Frame, area uv.Rectangle, dashboard *DashboardState, dialog *ConfirmDialog, surfaces *chat.FrameSurfaces) {
	confirmation := dialog.confirmation
	// Minimum height per dialog; popupHeight grows it to fit wrapped content.
	var nominal int
	switch confirmation.(type) {
	case ConfirmationConfigurationRepair, ConfirmationLaunchFailed, ConfirmationImportFailed,
		ConfirmationRepairRepositoryRemotes:
		nominal = 16
	case ConfirmationDismiss:
		nominal = 8
	case ConfirmationInstallMbx:
		nominal = 12
	case ConfirmationConvertRawCheckout:
		nominal = 16
	case ConfirmationCloseFailed, ConfirmationSuspendInterrupt:
		nominal = 12
	case ConfirmationSuspendSession:
		nominal = 16
	case ConfirmationInterruptWork:
		nominal = 10
	case ConfirmationRestartContainer:
		nominal = 15
	case ConfirmationRestartAgent:
		nominal = 10
	case ConfirmationInterruptAll:
		nominal = 10
	case ConfirmationDestroyStopped:
		nominal = 10
	case ConfirmationRecoverFailed:
		nominal = 12
	case ConfirmationRecoverMove:
		nominal = 14
	case ConfirmationForceDestroy:
		nominal = 11
	}
	innerWidth := popupInnerWidth(72, area)
	title, lines := dashboard.confirmationBody(confirmation, dialog.sessionName, innerWidth)
	suspend, _ := confirmation.(ConfirmationSuspendSession)
	if suspend.keep != nil {
		if failure := suspend.keep.current().failure; failure != "" {
			lines = append(dialogsMessageLines(l10n.F("Could not list the keep directory: %s", failure), dialogsWarningStyle()), lines...)
		}
	}
	buttons := confirmationButtons(confirmation)
	lines = append(lines, chat.RawLine(""), confirmationKeyLine(buttons), chat.RawLine(""))
	paragraph := dialogsParagraph(lines).WithWrap(chat.Wrap{Trim: false})
	buttonsWidth := 0
	for _, label := range buttons {
		buttonsWidth += chat.RawLine(label).Width() + 5
	}
	// Without room for a column and a row of text, the buttons share one row,
	// which scrolls to the focused one.
	stacked := buttonsWidth-1 > innerWidth && len(buttons)+2 < modalArea(area).Dy()
	controlsHeight := 1
	if stacked {
		controlsHeight = len(buttons)
	}
	keepHeight := 0
	if suspend.keep != nil {
		nominal, keepHeight = 0, suspend.keep.height(innerWidth)
	}
	height := popupHeight(&paragraph, 72, nominal, keepHeight+controlsHeight, area)
	popup := centeredModal(frame, surfaces, 72, height, area)
	inner := dialogsInner(popup)
	if inner.Dy() == 0 {
		clearDialogFormGeometry(&dialog.form)
		return
	}
	body := uv.Rect(inner.Min.X, inner.Min.Y, inner.Dx(), max(inner.Dy()-controlsHeight, 0))
	form := &dialog.form
	form.BeginFrame()
	var browser uv.Rectangle
	if suspend.keep != nil {
		suspend.keep.hidden = !suspend.keep.fits(body)
		if suspend.keep.hidden {
			// Scroll one text, so that no warning is out of reach.
			paragraph = dialogsParagraph(suspend.keep.text(lines)).WithWrap(chat.Wrap{Trim: false})
			// Keep Retry reachable below the scrolling warning even when
			// the path and browsing hints do not fit.
			if suspend.keep.current().failure != "" && body.Dy() >= 2 {
				body.Max.Y--
				browser = uv.Rect(body.Min.X, body.Max.Y, body.Dx(), 1)
				suspend.keep.hidden = false
			}
		} else {
			body, browser = suspend.keep.split(body)
		}
	}
	// The text ends in a blank row, which a full body gives up.
	rows := min(paragraph.LineCount(max(body.Dx(), 1)), dialogsMaxU16) - 1
	errorStyle := chat.Style{}.Foreground(chat.ThemePalette().Error).Bold()
	titleLine := dismissibleModalTitle(&form.Form, popup, strings.TrimSpace(title), errorStyle, true)
	modal := chat.Modal().WithBorderStyle(chat.Style{}.Foreground(chat.ThemePalette().Error)).WithTitle(titleLine)
	viewport := renderScrollingModal(frame, form, popup, modal, body, rows, nil)
	renderViewportText(frame, viewport, paragraph, 0, rows)
	if !browser.Empty() {
		suspend.keep.render(frame, browser, form)
	}
	footer := uv.Rect(inner.Min.X, max(inner.Max.Y-controlsHeight, 0), inner.Dx(), controlsHeight)
	actions := make([]chat.ButtonSpec[DialogControl], 0, len(buttons))
	for index, label := range buttons {
		actions = append(actions, chat.ButtonSpec[DialogControl]{ID: DialogControlConfirmButton(index), Label: label, Enabled: true})
	}
	if stacked {
		for row, action := range actions {
			form.RenderActions(frame, uv.Rect(footer.Min.X, footer.Min.Y+row, footer.Dx(), 1), []chat.ButtonSpec[DialogControl]{action})
		}
	} else {
		form.RenderActions(frame, footer, actions)
	}
	form.EndFrame(DialogControlConfirmButton(initialConfirmationButton(confirmation, buttons)))
}
