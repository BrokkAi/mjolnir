// The Resume step that asks for another directory when a session's own
// working directory is gone (#2429).
//
// The dialog checks the directory a person types on the daemon, in the
// background, with the project-directory validation the new-session wizard
// uses. An answer counts only while the dialog still shows the text it was
// asked about: every changed edit moves DashboardState.pathChecks on, and the
// path context a check carries includes that counter, the preflight
// generation and the text (pathInputContext), so a late answer for an edited,
// cancelled or reopened dialog is dropped.

package tui

import (
	"strings"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// missingDirectoryPhase is where the check of the typed directory stands.
// Resume is possible only in missingDirectoryAccepted, and every edit of the
// text leaves it for missingDirectoryUnchecked.
type missingDirectoryPhase int

const (
	missingDirectoryUnchecked missingDirectoryPhase = iota
	missingDirectoryChecking
	missingDirectoryAccepted
	missingDirectoryRefused
)

// MissingDirectoryDialog asks for the existing directory a Resume continues
// in. Cancelling returns to the Resume wizard it was opened from.
type MissingDirectoryDialog struct {
	previous            Mode
	preflightGeneration uint64
	sessionID           string
	targetID            string
	originalDirectory   string
	// savedEdits is the daemon's advice that the recovery copy holds tracked
	// edits. Whether they can be restored depends on the directory.
	savedEdits bool
	receipt    core.ResumeRepositorySourceReceipt
	launch     DashboardActionResumeSession
	directory  chat.PathInput
	phase      missingDirectoryPhase
	// checked is the trimmed text the last check was asked about. A phase
	// counts only while the field still holds it (currentPhase), whichever
	// path changed the text.
	checked string
	// resolved and plain are the daemon's answer while phase is accepted: the
	// directory it resolved the text to, and why it is not a committed Git
	// checkout (empty for one).
	resolved string
	plain    core.PlainDirectoryReason
	// failure is why the text was refused, while phase is refused.
	failure string
	// restore is the person's opt-in to restoring saved edits. It is only
	// meaningful while offersRestore, and starts false for every directory.
	restore bool
	form    chat.Dialog[DialogControl]
}

// Clone is Rust's derived Clone: the form is copied, not shared.
func (d *MissingDirectoryDialog) Clone() MissingDirectoryDialog {
	clone := *d
	clone.form = d.form.Clone()
	return clone
}

func (d *MissingDirectoryDialog) updatePrevious(update modeUpdate) {
	d.previous = update(d.previous, &d.preflightGeneration)
}

// offersRestore is whether restoring saved edits can be asked for: the
// recovery copy may hold some, and the checked directory is a Git checkout.
func (d *MissingDirectoryDialog) offersRestore() bool {
	return d.savedEdits && d.currentPhase() == missingDirectoryAccepted && d.plain == ""
}

// restoresEdits is the opt-in a launch carries.
func (d *MissingDirectoryDialog) restoresEdits() bool {
	return d.offersRestore() && d.restore
}

// currentPhase is the phase for the text the field holds now: unchecked
// unless that is the text the last check was asked about.
func (d *MissingDirectoryDialog) currentPhase() missingDirectoryPhase {
	if d.phase == missingDirectoryUnchecked || strings.TrimSpace(d.directory.Value()) != d.checked {
		return missingDirectoryUnchecked
	}
	return d.phase
}

// edited ends whatever the check said about the earlier text, including the
// opt-in, which a person must give again for the next directory.
func (d *MissingDirectoryDialog) edited() {
	d.phase = missingDirectoryUnchecked
	d.checked = ""
	d.resolved = ""
	d.plain = ""
	d.failure = ""
	d.restore = false
}

// ShowMissingDirectoryDialog opens the replacement-directory step over the
// Resume wizard the preflight was started from. It is a result of that
// preflight, so it moves the generation on: any other result sent under the
// old one is dropped instead of launching behind the dialog. A dialog opened
// again starts with no directory, no check and no opt-in.
func (d *DashboardState) ShowMissingDirectoryDialog(launch DashboardActionResumeSession, preflight core.ResumeRepositorySourcePreflightMissingDirectory) {
	d.underOverlays(func() {
		d.invalidateSessionPreflight()
		d.mode = ModeMissingDirectory{&MissingDirectoryDialog{
			previous:            d.mode,
			preflightGeneration: d.SessionPreflightGeneration(),
			sessionID:           launch.SessionID,
			targetID:            preflight.TargetID,
			originalDirectory:   preflight.OriginalDirectory,
			savedEdits:          preflight.HasSavedUncommittedEdits,
			receipt:             preflight.Receipt,
			launch:              launch,
			directory:           chat.NewPathInput(),
			form: dialogForm(
				[]DialogControl{DialogControlField, DialogControlCancel, DialogControlPrimary},
				DialogControlField,
			),
		}}
	})
}

// ApplyReplacementDirectoryValidation applies the daemon's answer about the
// directory the dialog asked for under context: resolved is where the text
// points, plain why it is not a committed Git checkout, or err why it was
// refused. An answer for a dialog that has moved on is dropped.
func (d *DashboardState) ApplyReplacementDirectoryValidation(context string, resolved string, plain core.PlainDirectoryReason, err error) {
	d.inPathDraft(context, func() {
		mode, ok := d.mode.(ModeMissingDirectory)
		if !ok || mode.currentPhase() != missingDirectoryChecking {
			return
		}
		dialog := mode.MissingDirectoryDialog
		if err != nil {
			dialog.phase = missingDirectoryRefused
			dialog.failure = client.FailureText(err)
			dialog.form.Focus(DialogControlField)
			dialog.form.RevealTop()
			return
		}
		dialog.phase = missingDirectoryAccepted
		dialog.resolved = resolved
		dialog.plain = plain
		dialog.failure = ""
		dialog.restore = false
		if dialog.offersRestore() {
			dialog.form.Focus(DialogControlRestoreEdits)
		} else {
			dialog.form.Focus(DialogControlPrimary)
		}
	})
}

func (d *DashboardState) handleMissingDirectoryEvent(event tea.Msg, dialog MissingDirectoryDialog) DashboardAction {
	// The field's kind carries its popup state, so it is re-declared on every
	// event before the form reads keys against it.
	dialog.form.Declare(DialogControlField, dialog.directory.ControlKind())
	result := dialog.form.Handle(event)
	d.lastEventConsumed = result.Consumed
	before := dialog.directory.Value()
	// Accepting a completion changes the text without an edit interaction, so
	// every way the value can change is caught by comparing it.
	action, interaction, consumed := routePathCompletion(d, &dialog, result.Action)
	d.mode = ModeMissingDirectory{&dialog}
	if consumed {
		d.invalidateIfChanged(&dialog, before)
		return action
	}
	switch interaction := interaction.(type) {
	case chat.InteractionCancel[DialogControl]:
		return d.restoreDismissedMode(dialog.previous)
	case chat.InteractionActivate[DialogControl]:
		switch interaction.ID {
		case DialogControlCancel:
			return d.restoreDismissedMode(dialog.previous)
		case DialogControlPrimary:
			if dialog.currentPhase() == missingDirectoryAccepted {
				return d.confirmMissingDirectory(dialog)
			}
			return d.checkMissingDirectory(&dialog)
		case DialogControlField:
			// Enter only checks, so a quick second Enter cannot resume before
			// the opt-in has been seen.
			switch dialog.currentPhase() {
			case missingDirectoryChecking:
			case missingDirectoryAccepted:
				if dialog.offersRestore() {
					dialog.form.Focus(DialogControlRestoreEdits)
				} else {
					dialog.form.Focus(DialogControlPrimary)
				}
			default:
				return d.checkMissingDirectory(&dialog)
			}
		default:
		}
	case chat.InteractionToggle[DialogControl]:
		if interaction.ID == DialogControlRestoreEdits && dialog.offersRestore() {
			dialog.restore = !dialog.restore
		}
	case chat.InteractionEdit[DialogControl]:
		if interaction.ID == DialogControlField {
			chat.PathFieldApply(&dialog.directory, interaction.Edit)
			d.invalidateIfChanged(&dialog, before)
		}
	}
	return DashboardActionNone{}
}

// invalidateIfChanged ends the check and the opt-in when the field no longer
// holds before. A check asked for the old text is stale from here on.
func (d *DashboardState) invalidateIfChanged(dialog *MissingDirectoryDialog, before string) {
	if dialog.directory.Value() != before {
		d.pathChecks++
		dialog.edited()
	}
}

// checkMissingDirectory asks for the typed directory to be checked in the
// background. The dialog shows "Checking" until the answer for exactly this
// text arrives.
func (d *DashboardState) checkMissingDirectory(dialog *MissingDirectoryDialog) DashboardAction {
	directory := strings.TrimSpace(dialog.directory.Value())
	if directory == "" {
		dialog.phase = missingDirectoryRefused
		dialog.failure = l10n.T("Enter an existing directory to resume in.")
		dialog.form.Focus(DialogControlField)
		dialog.form.RevealTop()
		return DashboardActionNone{}
	}
	d.pathChecks++
	dialog.directory.DismissCompletion()
	dialog.phase = missingDirectoryChecking
	dialog.checked = directory
	dialog.failure = ""
	return DashboardActionValidateReplacementDirectory{
		TargetTemplateID: dialog.targetID,
		Directory:        directory,
	}
}

// confirmMissingDirectory ends the dialog with a launch that names the
// checked directory and carries the opt-in, which is false unless the person
// ticked it for this directory.
func (d *DashboardState) confirmMissingDirectory(dialog MissingDirectoryDialog) DashboardAction {
	launch := dialog.launch
	directory := dialog.resolved
	launch.ProjectDirectory = &directory
	launch.RestoreUncommittedEdits = dialog.restoresEdits()
	d.CancelModal()
	return DashboardActionConfirmMissingDirectoryResume{Launch: launch, Receipt: dialog.receipt}
}

// focusedPathInput is CompletesPaths::focused_path_input. The directory is
// on the session's target, so that machine completes it.
func (d *MissingDirectoryDialog) focusedPathInput(dashboard *DashboardState) (*chat.PathInput, core.CompletionHost, core.CompletionKind, bool) {
	if d.currentPhase() == missingDirectoryChecking || !d.form.IsFocused(DialogControlField) {
		return nil, nil, 0, false
	}
	return &d.directory, core.CompletionHostTarget{ID: d.targetID}, core.CompletionKindDirectories, true
}

// dismissUnfocusedCompletions is CompletesPaths::dismiss_unfocused_completions.
func (d *MissingDirectoryDialog) dismissUnfocusedCompletions() {
	if !d.form.IsFocused(DialogControlField) {
		d.directory.DismissCompletion()
	}
}

func renderMissingDirectory(frame *chat.Frame, area uv.Rectangle, dialog *MissingDirectoryDialog, surfaces *chat.FrameSurfaces) {
	const widthPercent = 76
	var top []chat.Line
	// A short terminal cuts the text off at the bottom, so the reason comes first.
	phase := dialog.currentPhase()
	if phase == missingDirectoryRefused {
		top = append(dialogsMessageLines(dialog.failure, dialogsWarningStyle()), chat.RawLine(""))
	}
	top = append(top,
		chat.RawLine(l10n.T("This session's working directory no longer exists:")),
		chat.RawLine(dialog.originalDirectory),
		chat.RawLine(l10n.F("Target: %s", dialog.targetID)),
		chat.RawLine(""),
		chat.RawLine(l10n.T("Resume in an existing directory on this target instead:")),
	)
	var status []chat.Line
	switch phase {
	case missingDirectoryUnchecked:
		status = append(status, chat.StyledLine(l10n.T("Press Enter to check the directory."), chat.Muted()))
	case missingDirectoryChecking:
		status = append(status, chat.StyledLine(l10n.T("Checking the directory…"), chat.Muted()))
	case missingDirectoryAccepted:
		status = append(status, chat.RawLine(l10n.F("Resume in %s", dialog.resolved)))
		if dialog.savedEdits && dialog.plain != "" {
			status = append(status, chat.StyledLine(
				l10n.T("This directory is not a Git checkout, so saved uncommitted edits cannot be restored into it."),
				chat.Muted(),
			))
		}
	case missingDirectoryRefused:
	}
	help := chat.NewParagraph(chat.TextFrom())
	if dialog.offersRestore() {
		help = dialogsParagraph([]chat.Line{chat.StyledLine(
			l10n.T("Saved tracked edits may be available. Staging is not kept. Resume checks that they apply before writing anything, and refuses without changing the directory if they conflict."),
			chat.Muted(),
		)}).WithWrap(chat.Wrap{Trim: false})
	}
	topParagraph := dialogsParagraph(top).WithWrap(chat.Wrap{Trim: false})
	statusParagraph := dialogsParagraph(status).WithWrap(chat.Wrap{Trim: false})
	width := popupInnerWidth(widthPercent, area)
	topRows := topParagraph.LineCount(width)
	statusRows := statusParagraph.LineCount(width)
	helpRows := 0
	checkboxRows := 0
	if dialog.offersRestore() {
		helpRows = help.LineCount(width)
		checkboxRows = 1
	}
	fieldRow := topRows
	statusRow := fieldRow + 1
	checkboxRow := statusRow + statusRows
	helpRow := checkboxRow + checkboxRows
	total := helpRow + helpRows

	popup := centeredModal(frame, surfaces, widthPercent, total+1+2, area)
	inner := dialogsInner(popup)
	if inner.Dy() == 0 {
		clearDialogFormGeometry(&dialog.form)
		return
	}
	body := uv.Rect(inner.Min.X, inner.Min.Y, inner.Dx(), max(inner.Dy()-1, 0))
	var focusedRows *chat.RowRange
	switch {
	case dialog.form.IsFocused(DialogControlField):
		focusedRows = &chat.RowRange{Start: fieldRow, End: fieldRow + 1}
	case dialog.form.IsFocused(DialogControlRestoreEdits):
		focusedRows = &chat.RowRange{Start: checkboxRow, End: checkboxRow + 1}
	}
	form := &dialog.form
	form.BeginFrame()
	title := dismissibleModalTitle(&form.Form, popup, l10n.T("Working directory is missing"), chat.Title(true), true)
	viewport := renderScrollingModal(frame, form, popup, chat.Modal().WithTitle(title), body, total, focusedRows)
	renderViewportText(frame, viewport, topParagraph, 0, topRows)
	// The field starts one column after the label, however long the language
	// makes it.
	label := l10n.Tc("replacement directory", "Directory:")
	labelCells := chat.RawLine(label).Width() + 1
	labelWidth := min(labelCells, inner.Dx())
	if labelRect := viewport.Row(fieldRow, 1); labelRect.Dy() > 0 {
		frame.RenderWidget(dialogsTextParagraph(label), uv.Rect(labelRect.Min.X, labelRect.Min.Y, labelWidth, 1))
		field := uv.Rect(labelRect.Min.X+labelWidth, labelRect.Min.Y, max(labelRect.Dx()-labelCells, 0), 1)
		chat.PathFieldRenderWithin(frame, body, field, &dialog.directory, &form.Form, DialogControlField)
	}
	renderViewportText(frame, viewport, statusParagraph, statusRow, statusRows)
	if dialog.offersRestore() {
		chat.CheckboxRender(
			frame,
			viewport.Row(checkboxRow, 1),
			l10n.T("Restore saved uncommitted edits"),
			dialog.restore,
			true,
			&form.Form,
			DialogControlRestoreEdits,
		)
		renderViewportText(frame, viewport, help, helpRow, helpRows)
	}
	footer := uv.Rect(inner.Min.X, max(inner.Max.Y-1, 0), inner.Dx(), 1)
	form.RenderActions(frame, footer, []chat.ButtonSpec[DialogControl]{
		{ID: DialogControlCancel, Label: l10n.T("Cancel"), Enabled: true},
		{ID: DialogControlPrimary, Label: l10n.T("Resume"), Enabled: phase == missingDirectoryAccepted},
	})
	form.EndFrame(DialogControlField)
}
