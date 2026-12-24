package tui

import (
	"reflect"
	"strconv"
	"strings"

	uv "github.com/charmbracelet/ultraviolet"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// newRepositoryRows is the height of the name field, a gap and the visibility
// checkbox.
const newRepositoryRows = 3

// newRepositoryDraft is the GitHub repository the new-session wizard can
// create, on the project picker's New tab or on the directory step.
type newRepositoryDraft struct {
	// enabled is the directory step's checkbox; the New tab needs none.
	enabled bool
	name    chat.PathInput
	public  bool
	// exists offers the repository that is already on GitHub, after a refusal
	// that said so.
	exists bool
	// targetID and target are where the directory step asked for the
	// repository to be cloned, as configured then.
	targetID string
	target   core.TargetTemplate
}

func (r *newRepositoryDraft) equal(other *newRepositoryDraft) bool {
	return r.enabled == other.enabled && r.name.Equal(&other.name) && r.public == other.public && r.exists == other.exists &&
		r.targetID == other.targetID && reflect.DeepEqual(r.target, other.target)
}

func (r *newRepositoryDraft) draftValues() []string {
	return []string{strconv.FormatBool(r.enabled), r.name.String(), strconv.FormatBool(r.public)}
}

func (r *newRepositoryDraft) declare(form *chat.Dialog[WizardControl], ready bool) {
	form.DeclareWithEnabled(WizardControlNewRepositoryName, chat.ControlKindTextField{}, ready)
	form.DeclareWithEnabled(WizardControlNewRepositoryPublic, chat.ControlKindCheckbox{}, ready)
	if r.exists {
		form.DeclareWithEnabled(WizardControlNewRepositoryUseExisting, chat.ControlKindButton{}, ready)
	}
}

// render draws the name field at row first and the visibility below it.
func (r *newRepositoryDraft) render(frame *chat.Frame, body uv.Rectangle, row func(int) uv.Rectangle, first int, form *chat.Dialog[WizardControl], ready bool) {
	chat.PathFieldRenderWithin(frame, body, row(first), &r.name, &form.Form, WizardControlNewRepositoryName)
	chat.CheckboxRender(frame, row(first+newRepositoryRows-1), l10n.T("Public (anyone can see it; otherwise private)"), r.public, ready, &form.Form, WizardControlNewRepositoryPublic)
}

func useExistingRepositoryAction(ready bool) []chat.ButtonSpec[WizardControl] {
	return []chat.ButtonSpec[WizardControl]{
		{ID: WizardControlNewRepositoryUseExisting, Label: l10n.T("Use the existing repository"), Enabled: ready},
	}
}

// newRepositoryChanged drops what was said about the repository as it was
// named before.
func (w *NewWizard) newRepositoryChanged() {
	w.newRepository.exists = false
	w.clearProjectErrors()
}

// newRepositoryFolderChanged is newRepositoryChanged for a changed folder. An
// empty name means the folder's; a repository named by itself is still there,
// whichever folder it goes to.
func (w *NewWizard) newRepositoryFolderChanged() {
	w.newRepository.dropUnnamedOffer()
	w.clearProjectErrors()
}

// dropUnnamedOffer withdraws an offer whose repository only the folder names.
func (r *newRepositoryDraft) dropUnnamedOffer() {
	if strings.TrimSpace(r.name.Value()) == "" {
		r.exists = false
	}
}

func (w *NewWizard) clearProjectErrors() {
	w.projectDirectoryError = nil
	w.projectPicker.creationError = nil
}

// refuseNewRepository shows message on the step the draft is on.
func (w *NewWizard) refuseNewRepository(message string) {
	if w.step == WizardStepProjectDirectory {
		w.projectDirectoryError = &message
	} else {
		w.projectPicker.creationError = &message
	}
}

// submitNewRepository asks for the repository, or for the one that already
// exists under its name.
func (d *DashboardState) submitNewRepository(wizard *NewWizard, useExisting bool) DashboardAction {
	request := core.CreateProjectRequest{
		Repository:  strings.TrimSpace(wizard.newRepository.name.Value()),
		Public:      wizard.newRepository.public,
		UseExisting: useExisting,
	}
	wizard.newRepositoryChanged()
	d.mode = ModeNew{wizard}
	if wizard.step == WizardStepProjectDirectory {
		directory := strings.TrimSpace(wizard.projectDirectory.Value())
		if directory == "" {
			wizard.refuseNewRepository(l10n.T("Project directory cannot be empty."))
			return DashboardActionNone{}
		}
		if err := core.ValidateAbsoluteInput(directory); err != nil {
			wizard.refuseNewRepository(err.Error())
			return DashboardActionNone{}
		}
		request.TargetID, request.Directory = wizard.target, directory
		wizard.newRepository.targetID, wizard.newRepository.target = wizard.target, d.config.Get().Targets[wizard.target]
		if request.Repository == "" {
			request.Repository, _ = core.ProjectFileName(directory)
		}
	}
	if err := core.ValidateNewRepository(request.Repository); err != nil {
		message := err.Error()
		if refusal, ok := core.RefusalOf(err); ok {
			message = refusal.MessageIn(l10n.Current())
		}
		wizard.refuseNewRepository(message)
		wizard.form.Focus(WizardControlNewRepositoryName)
		return DashboardActionNone{}
	}
	// A check of the folder as it was must not move the draft on while the
	// repository is created.
	d.invalidateNewRemotePreflight(wizard)
	wizard.form.SetSubmissionPending(false)
	return DashboardActionCreateProject{Request: request, RequestID: d.askProject(wizard, false)}
}

// ApplyCreatedProjectDirectory goes on to the review with the folder the new
// repository, named owner/name, was cloned into. TakePrerequisiteCheck then
// checks it like any other project directory. After a reload moved the draft to
// another machine, which does not have the folder, the draft offers the
// repository instead, so it is not created a second time.
func (d *DashboardState) ApplyCreatedProjectDirectory(requestID uint64, repository, directory string) {
	d.answerProject(requestID, func(wizard *NewWizard) {
		d.applyCreatedProjectDirectory(wizard, repository, directory)
	})
	d.notices.Set(l10n.F("Created project in %s.", directory))
}

func (d *DashboardState) applyCreatedProjectDirectory(wizard *NewWizard, repository, directory string) {
	asked, now := &wizard.newRepository, d.config.Get().Targets[wizard.target]
	if asked.targetID != wizard.target || asked.target == nil || now == nil || !core.SameTargetMachine(asked.target, now) {
		// The offer must name this repository whatever the folder is next.
		asked.name.SetValue(repository)
		asked.exists = true
		return
	}
	asked.enabled = false
	wizard.projectDirectory.SetValue(directory)
	d.invalidateNewRemotePreflight(wizard)
	// What an earlier check said about the folder was said of an empty one.
	wizard.worktreeOptions = nil
	if !wizard.onProjectStep() {
		return
	}
	wizard.step = WizardStepReview
	if wizard.SkipsReview() {
		wizard.step = WizardStepLaunching
	}
	wizard.form.Focus(WizardControlSubmit)
}

// FailProjectCreation reopens the draft after its project could not be
// created. exists says that the repository is on GitHub all the same.
func (d *DashboardState) FailProjectCreation(requestID uint64, reason string, exists bool) {
	d.answerProject(requestID, func(wizard *NewWizard) {
		wizard.newRepository.exists = exists
		if !wizard.onProjectStep() {
			return
		}
		wizard.refuseNewRepository(reason)
		if exists {
			declareWizardControls(d, wizard)
			wizard.form.Focus(WizardControlNewRepositoryUseExisting)
		}
	})
	d.notices.Set(l10n.F("Could not create project: %s", reason))
}
