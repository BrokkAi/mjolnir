// Port of mj-tui/src/dialogs/git_identity.rs.
//
// Asks for the host's Git author identity before the first new session of a
// run, when Git on this host has none. Sessions inherit the host's global
// identity, so without it no session can commit.
//
// The dashboard never touches Git itself: it returns
// DashboardActionCheckGitIdentity and DashboardActionSaveGitIdentity for the
// binary to ask the daemon in the background, since the daemon's Git
// environment is the one sessions inherit, and takes the results through
// DashboardState.ApplyGitIdentityCheck and
// DashboardState.ApplyGitIdentitySave.

package tui

import (
	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// gitIdentityExplanation is Rust's EXPLANATION, renamed for operator_away's
// EXPLANATION in the same package.
const gitIdentityExplanation l10n.Text = "Git on this host has no commit author, so sessions cannot commit. " +
	"Mjolnir saves this to your global Git configuration."

const gitIdentityUnsetNotice l10n.Text = "Git on this host has no commit author, so sessions cannot commit; start a new session to set one."

const gitIdentitySkippedNotice l10n.Text = "Sessions cannot commit until Git has an identity; Mjolnir will ask again next start."

// GitIdentityGateKind is where a GitIdentityGate stands.
type GitIdentityGateKind uint8

const (
	// GitIdentityGateSettled: no check is wanted, or this run already
	// decided. Embedders that never arm the gate, tests among them, start
	// here. It is the zero value, as it is Rust's Default.
	GitIdentityGateSettled GitIdentityGateKind = iota
	// GitIdentityGateUnchecked: the next new session asks for a check first.
	GitIdentityGateUnchecked
	// GitIdentityGateChecking: the check is running and holds the request
	// that started it in Resume.
	GitIdentityGateChecking
)

// GitIdentityGate is where this run stands on the host's Git identity. The
// dialog being open is not a state here: it is the GitIdentity mode, so
// closing it by any route can never leave the gate waiting on a dialog that
// is gone.
//
// Rust's enum with one data-carrying variant is a kind and the held request,
// so the zero value is Settled.
type GitIdentityGate struct {
	Kind GitIdentityGateKind
	// Resume is the request the check holds; set only while Kind is
	// GitIdentityGateChecking.
	Resume GitIdentityResume
	// Notice says that the check is running; set only while Kind is
	// GitIdentityGateChecking.
	Notice chat.NoticeID
}

// GitIdentityResume is the new-session request a check or the dialog holds,
// continued once the identity is settled.
//
//sumtype:decl
type GitIdentityResume interface {
	isGitIdentityResume()
}

// GitIdentityResumeBeginNew opens the new-session flow, as the new-session
// key does.
type GitIdentityResumeBeginNew struct{}

// GitIdentityResumeLaunch runs a launch that was already decided, such as a
// fast-start recipe.
type GitIdentityResumeLaunch struct {
	Launch DashboardAction
}

// GitIdentityResumeNewSessionWizard is the wizard "New session with these
// settings" opens when the copy cannot be built, held for the check: it
// keeps the copied settings and the reason the copy could not be built.
type GitIdentityResumeNewSessionWizard struct {
	Carried CarriedLaunchSettings
	Reason  string
}

func (GitIdentityResumeBeginNew) isGitIdentityResume()         {}
func (GitIdentityResumeLaunch) isGitIdentityResume()           {}
func (GitIdentityResumeNewSessionWizard) isGitIdentityResume() {}

// GitIdentityControl is a control of the Git identity dialog.
type GitIdentityControl int

const (
	GitIdentityControlName GitIdentityControl = iota
	GitIdentityControlEmail
	GitIdentityControlSkip
	GitIdentityControlSave
)

// GitIdentityDialog asks for the host's missing Git author identity.
type GitIdentityDialog struct {
	resume GitIdentityResume
	name   chat.TextInput
	email  chat.TextInput
	// saving: a save is running; input waits for its result.
	saving bool
	error  *string
	form   chat.Dialog[GitIdentityControl]
}

// newGitIdentityDialog is GitIdentityDialog::new; name and email are the
// parts Git already has, nil when missing.
func newGitIdentityDialog(resume GitIdentityResume, name *string, email *string) GitIdentityDialog {
	initial := GitIdentityControlName
	if name != nil {
		initial = GitIdentityControlEmail
	}
	form := chat.NewDialog[GitIdentityControl]()
	form.Declare(GitIdentityControlName, chat.ControlKindTextField{})
	form.Declare(GitIdentityControlEmail, chat.ControlKindTextField{})
	form.Declare(GitIdentityControlSkip, chat.ControlKindButton{})
	form.Declare(GitIdentityControlSave, chat.ControlKindButton{})
	form.EndFrame(initial)
	// The dialog opens on what a save changes, not on the first field.
	form.RevealTop()
	var nameValue, emailValue string
	if name != nil {
		nameValue = *name
	}
	if email != nil {
		emailValue = *email
	}
	return GitIdentityDialog{
		resume: resume,
		name:   chat.TextInputFromValue(nameValue),
		email:  chat.TextInputFromValue(emailValue),
		form:   form,
	}
}

// Clone is Rust's derived Clone: the form is copied, not shared.
func (d *GitIdentityDialog) Clone() GitIdentityDialog {
	clone := *d
	clone.form = d.form.Clone()
	return clone
}

func (d *GitIdentityDialog) textInputFocused() bool {
	if d.saving {
		return false
	}
	id, ok := d.form.Focused()
	return !ok || id == GitIdentityControlName || id == GitIdentityControlEmail
}

func (d *GitIdentityDialog) prepareDialogState() {
	values := []string{d.name.String(), d.email.String()}
	form := &d.form
	form.TrackDraft(values)
	form.SetDismissalEnabled(!d.saving)
	form.SetDismissActions([]GitIdentityControl{GitIdentityControlSkip})
	form.SetSubmit(GitIdentityControlName, GitIdentityControlSave)
	form.SetSubmit(GitIdentityControlEmail, GitIdentityControlSave)
	form.SetDefaultAction(GitIdentityControlSave)
}

// RequireGitIdentityCheck asks for a Git identity check before this run's
// first new session. The binary arms this; a dashboard that is never armed
// skips the check.
func (d *DashboardState) RequireGitIdentityCheck() {
	d.gitIdentityGate = GitIdentityGate{Kind: GitIdentityGateUnchecked}
}

// gitIdentityGateAction is what the new-session key does first, or nil once
// this run has settled the identity and the request can proceed.
func (d *DashboardState) gitIdentityGateAction() DashboardAction {
	return d.holdForGitIdentity(GitIdentityResumeBeginNew{})
}

// GateLaunchOnGitIdentity is the path every launch that bypasses the
// new-session key, such as a fast-start recipe, passes through: it runs now
// once the identity is settled, and otherwise waits for the check.
func (d *DashboardState) GateLaunchOnGitIdentity(launch DashboardAction) DashboardAction {
	if held := d.holdForGitIdentity(GitIdentityResumeLaunch{Launch: launch}); held != nil {
		return held
	}
	return launch
}

// holdForGitIdentity returns the action that holds the request for a check,
// or nil when the identity is settled.
func (d *DashboardState) holdForGitIdentity(resume GitIdentityResume) DashboardAction {
	switch d.gitIdentityGate.Kind {
	case GitIdentityGateUnchecked:
		d.gitIdentityGate = GitIdentityGate{
			Kind:   GitIdentityGateChecking,
			Resume: resume,
			Notice: d.SetNotice(l10n.T("Checking the Git identity on this host…")),
		}
		return DashboardActionCheckGitIdentity{}
	case GitIdentityGateChecking:
		d.gitIdentityGate.Notice = d.SetNotice(l10n.T("Still checking the Git identity on this host…"))
		return DashboardActionNone{}
	default:
		return nil
	}
}

// ApplyGitIdentityCheck takes the identity the daemon read, or the error
// that stopped the read: it continues the held request when no setup is
// needed, and otherwise asks for the missing part. A check that failed is
// reported and does not hold the session back.
func (d *DashboardState) ApplyGitIdentityCheck(identity client.GitIdentity, err error) {
	// Rust takes the gate (leaving it Settled) before looking at it.
	gate := d.gitIdentityGate
	d.gitIdentityGate = GitIdentityGate{}
	if gate.Kind != GitIdentityGateChecking {
		return
	}
	d.ClearNotice(gate.Notice)
	resume := gate.Resume
	switch {
	case err == nil && !identity.NeedsSetup():
		d.settleGitIdentity(resume)
	case err == nil:
		if _, dashboard := d.mode.(ModeDashboard); dashboard {
			// The dialog settles the gate; until then, the next new session
			// checks again.
			d.gitIdentityGate = GitIdentityGate{Kind: GitIdentityGateUnchecked}
			dialog := newGitIdentityDialog(resume, identity.Name, identity.Email)
			d.mode = ModeGitIdentity{&dialog}
		} else {
			// The user moved on while Git was read; the dialog does not open
			// over their work, and the request still runs.
			d.gitIdentityGate = GitIdentityGate{Kind: GitIdentityGateUnchecked}
			d.SetNotice(gitIdentityUnsetNotice.T())
			d.resumeAfterGitIdentity(resume)
		}
	default:
		d.SetFailureNotice(l10n.F("Could not read the Git identity on this host: %s", client.FailureText(err)))
		d.settleGitIdentity(resume)
	}
}

// ApplyGitIdentitySave takes the result of saving the identity. A failure
// keeps the dialog and what was typed, with the reason above the fields.
func (d *DashboardState) ApplyGitIdentitySave(identity client.GitIdentity, err error) {
	open, isOpen := openMode[ModeGitIdentity](d.mode)
	saving := isOpen && open.saving
	if err == nil {
		var name, email string
		if identity.Name != nil {
			name = *identity.Name
		}
		if identity.Email != nil {
			email = *identity.Email
		}
		d.SetNotice(l10n.F("Git identity saved: %s <%s>", name, email))
		if saving {
			// If New would open Settings instead, resume on the visible
			// screen so the existing editor keeps its draft and hydration.
			covered := setupDialogMut(d.mode) != nil && d.missingNewWizardSection() != ""
			d.inMode(isMode[ModeGitIdentity], func() {
				d.mode = ModeDashboard{}
				if !covered {
					d.settleGitIdentity(open.resume)
				}
			})
			if covered {
				d.settleGitIdentity(open.resume)
			}
		} else {
			d.gitIdentityGate = GitIdentityGate{Kind: GitIdentityGateSettled}
		}
		return
	}
	if saving {
		open.saving = false
		message := client.FailureText(err)
		open.error = &message
		open.form.RevealTop()
		return
	}
	d.SetFailureNotice(l10n.F("Could not save the Git identity: %s", client.FailureText(err)))
}

// TakeGitIdentityFollowup is the new-session action a settled identity check
// let through, for the binary to run as though the user had just asked for
// it; nil when there is none.
func (d *DashboardState) TakeGitIdentityFollowup() DashboardAction {
	followup := d.gitIdentityFollowup
	d.gitIdentityFollowup = nil
	return followup
}

func (d *DashboardState) settleGitIdentity(resume GitIdentityResume) {
	d.gitIdentityGate = GitIdentityGate{Kind: GitIdentityGateSettled}
	d.resumeAfterGitIdentity(resume)
}

func (d *DashboardState) resumeAfterGitIdentity(resume GitIdentityResume) {
	var action DashboardAction
	switch resume := resume.(type) {
	case GitIdentityResumeBeginNew:
		if !d.newSessionFlowCanResume() {
			return
		}
		action = d.beginNew()
	case GitIdentityResumeNewSessionWizard:
		if !d.newSessionFlowCanResume() {
			return
		}
		action = d.beginNewSessionWizard(resume)
	case GitIdentityResumeLaunch:
		action = resume.Launch
	}
	if _, none := action.(DashboardActionNone); action != nil && !none {
		d.gitIdentityFollowup = action
	}
}

// newSessionFlowCanResume says whether a held new-session request can open
// now: the new-session flow opens over the dashboard only, and a user who
// opened something else meanwhile is told how to continue.
func (d *DashboardState) newSessionFlowCanResume() bool {
	if _, dashboard := d.mode.(ModeDashboard); dashboard {
		return true
	}
	if d.gitIdentityGate.Kind == GitIdentityGateSettled {
		d.SetNotice(l10n.T("Git identity checked; start the new session again."))
	}
	return false
}

func (d *DashboardState) handleGitIdentityEvent(event tea.Msg, dialog GitIdentityDialog) DashboardAction {
	if dialog.saving {
		// The text still scrolls; nothing else may change until the save ends.
		if gitIdentityScrolls(event) {
			dialog.form.Handle(event)
		}
		d.lastEventConsumed = true
		d.mode = ModeGitIdentity{&dialog}
		return DashboardActionNone{}
	}
	result := dialog.form.Handle(event)
	d.lastEventConsumed = result.Consumed
	skip := false
	switch interaction := result.Action.(type) {
	case chat.InteractionCancel[GitIdentityControl]:
		skip = true
	case chat.InteractionEdit[GitIdentityControl]:
		var field *chat.TextInput
		switch interaction.ID {
		case GitIdentityControlName:
			field = &dialog.name
		case GitIdentityControlEmail:
			field = &dialog.email
		default:
		}
		if field != nil {
			chat.TextFieldApply(field, interaction.Edit)
		}
		d.mode = ModeGitIdentity{&dialog}
		return DashboardActionNone{}
	case chat.InteractionActivate[GitIdentityControl]:
		if interaction.ID == GitIdentityControlSkip {
			skip = true
			break
		}
		dialog.saving = true
		dialog.error = nil
		dialog.form.RevealTop()
		action := DashboardActionSaveGitIdentity{Name: dialog.name.String(), Email: dialog.email.String()}
		d.mode = ModeGitIdentity{&dialog}
		return action
	}
	if skip {
		d.mode = ModeDashboard{}
		d.SetNotice(gitIdentitySkippedNotice.T())
		d.settleGitIdentity(dialog.resume)
		return DashboardActionNone{}
	}
	d.mode = ModeGitIdentity{&dialog}
	return DashboardActionNone{}
}

// gitIdentityScrolls reports whether event is one that scrolls a form's body:
// Page Up, Page Down or the wheel.
func gitIdentityScrolls(event tea.Msg) bool {
	switch event := event.(type) {
	case tea.MouseWheelMsg:
		return true
	case tea.KeyPressMsg:
		code := chat.KeyPressCode(event)
		return code == tea.KeyPgUp || code == tea.KeyPgDown
	}
	return false
}

func renderGitIdentityDialog(frame *chat.Frame, area uv.Rectangle, dialog *GitIdentityDialog, surfaces *chat.FrameSurfaces) {
	var lines []chat.Line
	switch {
	case dialog.saving:
		lines = []chat.Line{chat.StyledLine(l10n.T("Saving Git identity…"), chat.Muted()), chat.RawLine("")}
	case dialog.error != nil:
		// A short terminal cuts the text off at the bottom, so the reason comes first.
		lines = append(dialogsMessageLines(*dialog.error, dialogsWarningStyle()), chat.RawLine(""))
	}
	lines = append(lines, chat.StyledLine(gitIdentityExplanation.T(), chat.Muted()), chat.RawLine(""))
	text := dialogsParagraph(lines).WithWrap(chat.Wrap{Trim: false})
	fields := []struct {
		label string
		input *chat.TextInput
		id    GitIdentityControl
	}{
		{l10n.T("Name:"), &dialog.name, GitIdentityControlName},
		{l10n.T("Email:"), &dialog.email, GitIdentityControlEmail},
	}
	popup := centeredModal(frame, surfaces, 60, popupHeight(&text, 60, 6, len(fields)+2, area), area)
	inner := dialogsInner(popup)
	form := &dialog.form
	if inner.Dy() == 0 {
		form.CancelPointer()
		form.ResetGeometry()
		return
	}
	// The fields follow the text and scroll with it, above the fixed buttons.
	// Spare rows go between the text and the fields.
	body := uv.Rect(inner.Min.X, inner.Min.Y, inner.Dx(), inner.Dy()-1)
	textRows := text.LineCount(inner.Dx())
	fieldsTop := max(textRows, body.Dy()-1-len(fields))
	// Both fields start one column after the wider label, whatever the
	// language makes that.
	fieldStart := 0
	var focusedRow *chat.RowRange
	for index, field := range fields {
		fieldStart = max(fieldStart, chat.RawLine(field.label).Width()+1)
		// Saving disables the buttons, which can move the focus to a field.
		// That must not scroll the status away.
		if !dialog.saving && form.IsFocused(field.id) {
			focusedRow = &chat.RowRange{Start: fieldsTop + index, End: fieldsTop + index + 1}
		}
	}
	form.BeginFrame()
	title := dismissibleModalTitle(&form.Form, popup, l10n.T("Set up Git identity"), chat.Title(true), !dialog.saving)
	viewport := renderScrollingModal(frame, form, popup, chat.Modal().WithTitle(title), body, fieldsTop+len(fields), focusedRow)
	renderViewportText(frame, viewport, text, 0, textRows)
	for index, field := range fields {
		rect := viewport.Row(fieldsTop+index, 1)
		labelWidth := min(fieldStart, rect.Dx())
		frame.RenderWidget(chat.RawLine(field.label), uv.Rect(rect.Min.X, rect.Min.Y, labelWidth, rect.Dy()))
		chat.TextFieldRender(
			frame,
			uv.Rect(rect.Min.X+labelWidth, rect.Min.Y, rect.Dx()-labelWidth, rect.Dy()),
			field.input,
			&form.Form,
			field.id,
		)
	}
	form.RenderActions(frame, uv.Rect(inner.Min.X, inner.Max.Y-1, inner.Dx(), 1), []chat.ButtonSpec[GitIdentityControl]{
		{ID: GitIdentityControlSkip, Label: l10n.T("Skip"), Enabled: !dialog.saving},
		{ID: GitIdentityControlSave, Label: l10n.T("Save"), Enabled: !dialog.saving},
	})
	form.EndFrame(GitIdentityControlName)
}
