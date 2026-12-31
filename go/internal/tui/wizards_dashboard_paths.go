// Port of mj-tui/src/wizards/dashboard/paths.rs.

// The shared path-completion popup: which path field of a screen it serves,
// and the replies that come back for it from background completion and
// validation.

package tui

import (
	"fmt"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// CompletesPaths is a screen that owns path fields the shared completion
// popup can serve.
//
// Rust's dismiss_unfocused_completions has an empty default; Go interfaces
// have no defaults, so a screen without path fields to close declares an
// empty method.
//
//sumtype:decl
type CompletesPaths interface {
	// focusedPathInput is the focused path field, the host that owns its
	// path, and what to list; ok is false when the focused control is not a
	// completable path.
	focusedPathInput(dashboard *DashboardState) (input *chat.PathInput, host core.CompletionHost, kind core.CompletionKind, ok bool)

	// dismissUnfocusedCompletions closes the popup of any path field the
	// keyboard has left. Only the focused field may keep one: Tab moves focus
	// before the form reports the dismissal, and a popup over a field nobody
	// is editing is noise.
	dismissUnfocusedCompletions()
}

// routePathCompletion consumes the completion interactions every screen
// shares, so no screen repeats the popup's key handling. consumed true is
// Rust's Ok(action); false hands the interaction back (rest, nil for Rust's
// None) for the screen's own match.
func routePathCompletion[K comparable](dashboard *DashboardState, screen CompletesPaths, interaction chat.Interaction[K]) (action DashboardAction, rest chat.Interaction[K], consumed bool) {
	screen.dismissUnfocusedCompletions()
	switch it := interaction.(type) {
	case chat.InteractionComplete[K]:
		input, host, kind, ok := screen.focusedPathInput(dashboard)
		if !ok {
			return DashboardActionNone{}, nil, true
		}
		if prefix, ok := input.RequestCompletion(); ok {
			return DashboardActionCompletePath{Host: host, Kind: kind, Prefix: prefix}, nil, true
		}
		return DashboardActionNone{}, nil, true
	case chat.InteractionPathCommit[K]:
		if input, _, _, ok := screen.focusedPathInput(dashboard); ok {
			input.SelectCompletion(it.Index)
			input.AcceptCompletion()
		}
		return DashboardActionNone{}, nil, true
	case chat.InteractionPathDismiss[K]:
		if input, _, _, ok := screen.focusedPathInput(dashboard); ok {
			input.DismissCompletion()
		}
		return DashboardActionNone{}, nil, true
	case chat.InteractionSelect[K]:
		// A list elsewhere on the screen still owns its own selection, so
		// only a field with an open popup takes this one.
		if input, _, _, ok := screen.focusedPathInput(dashboard); ok && input.IsCompleting() {
			input.SelectCompletion(it.Index)
			return DashboardActionNone{}, nil, true
		}
	}
	return nil, interaction, false
}

// focusedWizardPathInput is the focused path field of either wizard: the
// shared mount source, or a field the wizard alone has.
func focusedWizardPathInput(wizard WizardDraft, dashboard *DashboardState) (*chat.PathInput, core.CompletionHost, core.CompletionKind, bool) {
	if focused, ok := wizard.Form().Focused(); ok && focused == WizardControlMountSource {
		host := core.CompletionHostTarget{ID: wizard.TargetID(dashboard)}
		return &wizard.MountsMut().source, host, core.CompletionKindDirectories, true
	}
	input, host, kind := wizard.FocusedExtraPathInput(dashboard)
	if input == nil {
		return nil, nil, 0, false
	}
	return input, host, kind, true
}

// dismissUnfocusedWizardCompletions closes the popup of every wizard path
// field that is not focused.
func dismissUnfocusedWizardCompletions(wizard WizardDraft) {
	focused, ok := wizard.Form().Focused()
	if !ok || focused != WizardControlMountSource {
		wizard.MountsMut().source.DismissCompletion()
	}
	if ok {
		wizard.DismissUnfocusedExtraCompletions(&focused)
	} else {
		wizard.DismissUnfocusedExtraCompletions(nil)
	}
}

func (w *NewWizard) focusedPathInput(dashboard *DashboardState) (*chat.PathInput, core.CompletionHost, core.CompletionKind, bool) {
	return focusedWizardPathInput(w, dashboard)
}

func (w *NewWizard) dismissUnfocusedCompletions() {
	dismissUnfocusedWizardCompletions(w)
}

func (w *ResumeWizard) focusedPathInput(dashboard *DashboardState) (*chat.PathInput, core.CompletionHost, core.CompletionKind, bool) {
	return focusedWizardPathInput(w, dashboard)
}

func (w *ResumeWizard) dismissUnfocusedCompletions() {
	dismissUnfocusedWizardCompletions(w)
}

// ApplyPathCompletions applies a completion reply, or err when the request
// failed, to the field that asked for it. A reply for a draft the screen has
// moved on from is dropped: typed input always outranks a suggestion.
func (d *DashboardState) ApplyPathCompletions(context string, prefix string, completion core.PathCompletion, err error) {
	d.inPathDraft(context, func() { d.applyPathCompletions(prefix, completion, err) })
}

func (d *DashboardState) applyPathCompletions(prefix string, completion core.PathCompletion, err error) {
	// The screen is detached so it can be handed its dashboard while the
	// dashboard's own mode is not borrowed through it.
	mode := d.mode
	d.mode = ModeDashboard{}
	switch screen := mode.(type) {
	case ModeNew:
		applyFocusedCompletion(screen.NewWizard, d, prefix, completion, err)
	case ModeResume:
		applyFocusedCompletion(screen.ResumeWizard, d, prefix, completion, err)
	case ModeEditContainer:
		if applyFocusedCompletion(screen.ContainerEditor, d, prefix, completion, err) {
			// The user may have scrolled the field away while waiting.
			screen.form.RevealFocused()
			screen.prepare()
			screen.settlePathCheck()
		}
	case ModeSetup:
		if applyFocusedCompletion(screen.SetupDialog, d, prefix, completion, err) {
			screen.prepare()
		}
	case ModeRepositoryOrigin:
		applyFocusedCompletion(screen.RepositoryOriginDialog, d, prefix, completion, err)
	case ModeMissingDirectory:
		before := screen.directory.Value()
		applyFocusedCompletion(screen.MissingDirectoryDialog, d, prefix, completion, err)
		d.invalidateIfChanged(screen.MissingDirectoryDialog, before)
	default:
	}
	d.mode = mode
}

// ApplyMountSourceValidation applies the host's answer about one mount
// source: forced is why the overlay cannot be used, err why the source was
// refused. A source whose filesystem cannot hold the overlay is remembered,
// so the entry is attached read-only and the editor locks the checkbox from
// then on.
func (d *DashboardState) ApplyMountSourceValidation(source string, forced *string, err error) DashboardAction {
	enteredMoveReview := false
	enteredNewReview := false
	_, newSession := d.mode.(ModeNew)
	var mounts *MountWizard
	var form *chat.Dialog[WizardControl]
	var step *WizardStep
	moving := false
	switch wizard := d.mode.(type) {
	case ModeNew:
		if wizard.step == WizardStepMounts && wizard.mounts.source.Value() == source {
			mounts, form, step = &wizard.mounts, &wizard.form, &wizard.step
		}
	case ModeResume:
		if wizard.step == WizardStepMounts && wizard.mounts.source.Value() == source {
			mounts, form, step = &wizard.mounts, &wizard.form, &wizard.step
			moving = wizard.moving
		}
	default:
	}
	if mounts == nil {
		return DashboardActionNone{}
	}
	form.SetSubmissionPending(false)
	if err == nil {
		// The host resolved the source (`~` expanded, links followed), so only
		// now is it the text a launch would use.
		if reason, refused := mounts.refusedCandidate(); refused {
			mounts.error = &reason
			form.Focus(WizardControlMountSource)
			return DashboardActionNone{}
		}
		if forced != nil {
			if mounts.forcedSources == nil {
				mounts.forcedSources = make(map[string]string)
			}
			mounts.forcedSources[strings.TrimSpace(source)] = *forced
			mounts.forbidOverlay()
		}
		mounts.addValidatedMount()
		form.ForgetDraftPart("attachment editor")
		mounts.selectedMount = max(len(mounts.mounts)-1, 0)
		form.Focus(WizardControlReviewAttachments)
		*step = WizardStepReview
		enteredMoveReview = moving
		enteredNewReview = newSession
	} else {
		message := client.FailureText(err)
		mounts.error = &message
		form.Focus(WizardControlMountSource)
	}
	// A changed directory list needs a new prerequisite check, and a
	// corrected directory must not leave its earlier failure on the review.
	if enteredNewReview {
		mode, ok := d.mode.(ModeNew)
		if !ok {
			panic("new-session mount validation entered review without a new wizard")
		}
		d.mode = ModeDashboard{}
		d.invalidateNewRemotePreflight(mode.NewWizard)
		d.mode = mode
	}
	if enteredMoveReview {
		mode, ok := d.mode.(ModeResume)
		if !ok {
			panic("move mount validation entered review without a resume wizard")
		}
		d.mode = ModeDashboard{}
		return d.requestMovePreparationForReview(mode.ResumeWizard)
	}
	return DashboardActionNone{}
}

// ApplyResolvedProjectDirectory applies the resolved project directory, its
// managed-worktree options and whether review turns off there, or err when
// it could not be resolved.
func (d *DashboardState) ApplyResolvedProjectDirectory(context string, directory string, resolved string, options core.ManagedWorktreeOptions, reviewNotice *string, err error) {
	d.underOverlays(func() {
		d.applyResolvedProjectDirectory(context, directory, resolved, options, reviewNotice, err)
	})
}

func (d *DashboardState) applyResolvedProjectDirectory(context string, directory string, resolved string, options core.ManagedWorktreeOptions, reviewNotice *string, err error) {
	if !d.endPathCheck(context) {
		return
	}
	if err != nil {
		if mode, ok := d.mode.(ModeNew); ok {
			mode.remotePreflightInFlight = false
			if mode.step == WizardStepReview || mode.step == WizardStepLaunching {
				message := PrerequisiteFailure(err)
				mode.remotePreflightError = &message
				mode.form.Focus(WizardControlSubmit)
			}
		}
		d.ApplyProjectDirectoryValidation(directory, err)
		return
	}
	value := resolved
	if mode, ok := d.mode.(ModeNew); ok {
		wizard := mode.NewWizard
		target := wizard.target
		if previous := wizard.worktreeOptions; previous == nil ||
			previous.TargetID != target || previous.Directory != value {
			if d.goMode == nil {
				wizard.createManagedWorktree = options.DefaultCreate
			} else {
				recipe := d.goMode.Recipe
				wizard.createManagedWorktree = recipe != nil &&
					recipe.CreateManagedWorktree != nil && *recipe.CreateManagedWorktree
			}
		}
		if !options.Available {
			wizard.createManagedWorktree = false
		}
		wizard.worktreeOptions = &WorktreeDirectoryCheck{
			TargetID:     target,
			Directory:    value,
			Options:      options,
			ReviewNotice: reviewNotice,
		}
		wizard.remotePreflightInFlight = false
		wizard.remotePreflightError = nil
		wizard.projectDirectory.SetValue(value)
	}
	d.ApplyProjectDirectoryValidation(value, nil)
}

// ApplyResolvedMountSource applies the resolved mount source and why its
// overlay is forced off, or err when it could not be resolved.
func (d *DashboardState) ApplyResolvedMountSource(context string, source string, resolved string, forced *string, err error) (action DashboardAction) {
	action = DashboardActionNone{}
	d.underOverlays(func() { action = d.applyResolvedMountSource(context, source, resolved, forced, err) })
	return action
}

func (d *DashboardState) applyResolvedMountSource(context string, source string, resolved string, forced *string, err error) DashboardAction {
	if !d.endPathCheck(context) {
		return DashboardActionNone{}
	}
	if err != nil {
		return d.ApplyMountSourceValidation(source, nil, err)
	}
	value := resolved
	switch wizard := d.mode.(type) {
	case ModeNew:
		wizard.mounts.source.SetValue(value)
	case ModeResume:
		wizard.mounts.source.SetValue(value)
	default:
		return DashboardActionNone{}
	}
	return d.ApplyMountSourceValidation(value, forced, nil)
}

// startPathCheck numbers a new check of the path in input, which makes every
// earlier path answer stale. The field forgets the completion it waits for,
// whose answer is now stale too, so it can ask for that completion again.
func (d *DashboardState) startPathCheck(input *chat.PathInput) {
	d.pathChecks++
	input.DismissCompletion()
}

// startWizardPathCheck starts a check of the path in input and makes wizard,
// which it puts on screen, wait for its answer.
func (d *DashboardState) startWizardPathCheck(wizard WizardDraft, input *chat.PathInput) {
	d.startPathCheck(input)
	d.mode = wizard.IntoMode()
	*wizard.PathCheck() = d.pathInputContext(d.mode)
	d.settlePathCheck()
}

// settlePathCheck decides whether the open wizard still waits for its path
// check: only while the draft is the one the check was asked for. It runs
// before every event and frame and before every answer, so nothing that
// changes a draft has to end the wait itself.
func (d *DashboardState) settlePathCheck() {
	wizard := d.openWizard()
	if wizard == nil || *wizard.PathCheck() == "" {
		return
	}
	waiting := *wizard.PathCheck() == d.pathInputContext(d.mode)
	if !waiting {
		*wizard.PathCheck() = ""
	}
	// The form ends its submission on any edit, but only a changed draft ends
	// the check. The review's own check locks only its launch button.
	submitted := wizard.Step() == WizardStepProjectDirectory || wizard.Step() == WizardStepMounts
	wizard.FormMut().SetSubmissionPending(waiting && submitted)
}

// endPathCheck ends the open wizard's wait for the check asked under context.
// It reports false, and changes nothing, when the wizard waits for no such
// check.
func (d *DashboardState) endPathCheck(context string) bool {
	d.settlePathCheck()
	wizard := d.openWizard()
	if wizard == nil || *wizard.PathCheck() == "" || *wizard.PathCheck() != context {
		return false
	}
	*wizard.PathCheck() = ""
	wizard.FormMut().SetSubmissionPending(false)
	return true
}

// PathInputContext identifies the draft asking for a path operation.
// Settings can ask for its own paths while another draft waits beneath it.
func (d *DashboardState) PathInputContext() (context string) {
	d.inMode(func(mode Mode) bool { return !isMode[ModeConfirm](mode) }, func() {
		context = d.pathInputContext(d.mode)
	})
	return context
}

// HasPathDraft reports whether the requesting draft is still open and unchanged.
func (d *DashboardState) HasPathDraft(context string) bool {
	return d.inPathDraft(context, func() {})
}

func (d *DashboardState) inPathDraft(context string, run func()) bool {
	return d.inMode(func(mode Mode) bool {
		return !isMode[ModeConfirm](mode) && d.pathInputContext(mode) == context
	}, run)
}

func (d *DashboardState) pathInputContext(mode Mode) string {
	config := d.config.Get()
	var draft string
	switch mode := mode.(type) {
	case ModeNew:
		w := mode.NewWizard
		draft = fmt.Sprintf(
			"new:%s:%d:%q:%t:%q:%q:%q:%v:%s",
			pathContextTarget(config, w.target),
			w.step,
			w.projectDirectory.Value(),
			w.newRepository.enabled,
			w.newBundleSource.Value(),
			w.mounts.source.Value(),
			w.mounts.destination.Value(),
			w.mounts.access,
			w.projectPicker.context(),
		)
	case ModeResume:
		w := mode.ResumeWizard
		draft = fmt.Sprintf(
			"resume:%s:%s:%d:%q:%q:%v",
			w.sessionID,
			pathContextTarget(config, w.target),
			w.step,
			w.mounts.source.Value(),
			w.mounts.destination.Value(),
			w.mounts.access,
		)
	case ModeSetup:
		// Settings owns its generation. A wizard closing underneath it
		// can advance the session generation without changing this draft.
		return mode.pathInputContext()
	case ModeEditContainer:
		e := mode.ContainerEditor
		target := "None"
		if session := d.state.Get().Sessions.GetShared(e.sessionID); session != nil {
			target = pathContextTarget(config, session.TargetTemplateID)
		}
		draft = fmt.Sprintf(
			"container:%s:%s:%s",
			e.sessionID,
			target,
			e.directoryDraft(),
		)
	case ModeRepositoryOrigin:
		draft = fmt.Sprintf(
			"origin:%s:%s:%s",
			mode.sessionID,
			mode.repositoryID,
			mode.replacement.Value(),
		)
	case ModeMissingDirectory:
		draft = fmt.Sprintf(
			"missing-directory:%s:%s:%q",
			mode.sessionID,
			pathContextTarget(config, mode.targetID),
			mode.directory.Value(),
		)
	default:
	}
	return fmt.Sprintf("%d:%d:%s", d.SessionPreflightGeneration(), d.pathChecks, draft)
}

func (d *DashboardState) ApplyProjectDirectoryValidation(directory string, err error) {
	mode, ok := d.mode.(ModeNew)
	if !ok {
		return
	}
	wizard := mode.NewWizard
	if (wizard.step != WizardStepProjectDirectory && wizard.step != WizardStepReview &&
		wizard.step != WizardStepLaunching) ||
		strings.TrimSpace(wizard.projectDirectory.Value()) != directory {
		return
	}
	wizard.form.SetSubmissionPending(false)
	if err == nil {
		wizard.projectDirectoryError = nil
		if wizard.SkipsReview() {
			wizard.step = WizardStepLaunching
			wizard.form.RevealTop()
		} else {
			wizard.step = WizardStepReview
		}
		wizard.form.Focus(WizardControlSubmit)
		return
	}
	message := client.FailureText(err)
	if wizard.projectDirectoryError == nil || *wizard.projectDirectoryError != message {
		wizard.projectDirectoryError = &message
	}
}

// applyFocusedCompletion applies a reply to whichever field of screen is
// focused, answering whether the field took it. A failure is reported only
// while the field still holds the text it asked about.
func applyFocusedCompletion(screen CompletesPaths, dashboard *DashboardState, prefix string, completion core.PathCompletion, err error) bool {
	input, _, _, ok := screen.focusedPathInput(dashboard)
	if !ok {
		return false
	}
	if err != nil {
		if input.EndCompletion(prefix) {
			dashboard.SetNotice(l10n.F("Path completion failed: %s", client.FailureText(err)))
		}
		return false
	}
	return input.ApplyCompletion(prefix, completion)
}

// pathContextTarget names a target and its machine for PathInputContext:
// "None" when the target is gone.
func pathContextTarget(config *core.Config, id string) string {
	template, ok := config.Targets[id]
	if !ok {
		return "None"
	}
	return fmt.Sprintf("%q on %s", id, core.TargetMachineKey(template))
}
