// Port of mj-server/src/server/validation.rs.
//
// What every surface accepts as an action, a prompt, a target or a move.
// Failures are *apiError values (the phone surface's fixed strings); a nil
// error is the Rust `Ok(())`.

package server

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	acpschema "github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// decodePromptAttachmentsOffTask verifies staged blobs and normalizes inline
// images off the request goroutine. Rust moves this work to a blocking pool so
// the request task is never held; a Go request goroutine is its own thread of
// work, so the body runs in place, and, as there, finishes whether or not the
// client stays.
func decodePromptAttachmentsOffTask(ctx context.Context, action ControllerAction) (ControllerAction, error) {
	switch typed := action.(type) {
	case ControllerActionPrompt:
		if typed.CommandID != nil {
			if err := validatePublicID(*typed.CommandID); err != nil {
				return nil, err
			}
		}
	case ControllerActionRunShell:
		if typed.CommandID != nil {
			if err := validatePublicID(*typed.CommandID); err != nil {
				return nil, err
			}
		}
	default:
	}
	prompt, ok := action.(ControllerActionPrompt)
	if !ok {
		return action, nil
	}
	if len(prompt.Images) == 0 && len(prompt.Files) == 0 {
		return action, nil
	}
	// The action is the caller's; the normalized prompt is a copy.
	images := slices.Clone(prompt.Images)
	files := slices.Clone(prompt.Files)
	if err := validatePromptImages(images); err != nil {
		return nil, err
	}
	if err := validatePromptFiles(files); err != nil {
		return nil, err
	}
	store, err := core.AttachmentStoreController(prompt.SessionID)
	if err != nil {
		return nil, newApiErrorf(http.StatusInternalServerError, "could not open the attachment store")
	}
	for i := range files {
		if _, err := store.ReadFile(&files[i]); err != nil {
			return nil, apiErrorBadRequestf("the file attachment is unavailable")
		}
	}
	type pendingBlob struct {
		reference core.AttachmentRef
		bytes     []byte
	}
	var pendingBlobs []pendingBlob
	for i := range images {
		image := &images[i]
		if image.Attachment != nil {
			reference := *image.Attachment
			// Reading through this session's store both verifies the digest and
			// prevents a reference from another session being smuggled into a
			// prompt.
			if _, err := store.Read(&reference); err != nil {
				return nil, apiErrorBadRequestf("the image attachment is unavailable")
			}
			image.DataBase64 = ""
			image.MimeType = reference.MimeType
			image.Width = reference.Width
			image.Height = reference.Height
			continue
		}
		decoded, err := decodeStandardBase64(image.DataBase64)
		if err != nil {
			return nil, apiErrorBadRequestf("image data must be valid base64")
		}
		optimized, err := client.OptimizeImage(decoded)
		if err != nil {
			return nil, apiErrorBadRequestf("unsupported image format or image could not be decoded")
		}
		reference, err := core.NewAttachmentRef(optimized.Bytes, optimized.MimeType, optimized.Width, optimized.Height)
		if err != nil {
			return nil, apiErrorBadRequestf("the inline image could not become an attachment")
		}
		pendingBlobs = append(pendingBlobs, pendingBlob{reference: reference, bytes: optimized.Bytes})
		image.DataBase64 = ""
		image.Attachment = &reference
		image.MimeType = optimized.MimeType
		image.Width = optimized.Width
		image.Height = optimized.Height
	}
	// Every image is now the reference the worker will receive, so the whole
	// prompt is measured as its command.
	if err := ensurePromptCommandFits(prompt.Text, images, files); err != nil {
		return nil, err
	}
	for i := range pendingBlobs {
		if err := store.Install(&pendingBlobs[i].reference, pendingBlobs[i].bytes); err != nil {
			return nil, newApiErrorf(http.StatusInternalServerError, "could not store the image attachment")
		}
	}
	prompt.Images = images
	prompt.Files = files
	return prompt, nil
}

// decodeStandardBase64 is `base64::engine::general_purpose::STANDARD.decode`:
// canonical padding and no line breaks, which Go's decoder would skip.
func decodeStandardBase64(text string) ([]byte, error) {
	if strings.ContainsAny(text, "\r\n") {
		return nil, errors.New("invalid byte: line break")
	}
	return base64.StdEncoding.Strict().DecodeString(text)
}

func validatePromptFiles(files []core.FileAttachmentRef) error {
	if len(files) > core.MaxFiles {
		return apiErrorBadRequestf("a prompt may contain at most 10 files")
	}
	for i := range files {
		if err := files[i].Validate(); err != nil {
			return apiErrorBadRequest(err.Error())
		}
	}
	return nil
}

func validatePromptImages(images []ViewerPromptImage) error {
	if len(images) > MaxPromptImages {
		return apiErrorBadRequestf("a prompt may contain at most 10 images")
	}
	for _, image := range images {
		if !strings.HasPrefix(image.MimeType, "image/") {
			return apiErrorBadRequestf("image mime type must start with image/")
		}
		if image.Width == 0 || image.Height == 0 {
			return apiErrorBadRequestf("image dimensions must be greater than zero")
		}
		if reference := image.Attachment; reference != nil {
			if image.DataBase64 != "" {
				return apiErrorBadRequestf("an image cannot contain both inline data and an attachment")
			}
			if reference.MimeType != image.MimeType || reference.Width != image.Width || reference.Height != image.Height {
				return apiErrorBadRequestf("image attachment metadata does not match the prompt")
			}
			continue
		}
		decoded, err := decodeStandardBase64(image.DataBase64)
		if err != nil {
			return apiErrorBadRequestf("image data must be valid base64")
		}
		if len(decoded) == 0 {
			return apiErrorBadRequestf("image data must not be empty")
		}
	}
	return nil
}

// resumeRefusal is the refusal for a resume or move onto a target the session
// cannot use. The controller's own reason rides along in-process; the
// sentence still names the target when a snapshot carries none.
func resumeRefusal(session *ViewerSession, targetID string) *apiError {
	if reason, ok := session.ResumeRefusals[targetID]; ok {
		return apiErrorBadRequestf("this session cannot resume on target \"%s\": %s", targetID, reason)
	}
	return apiErrorBadRequestf("this session cannot resume on target \"%s\"", targetID)
}

// requireResumeTarget is requireLaunchableTarget for a resume or move of
// session. A configured target that takes no new work is not among the
// snapshot's targets, but the session lists it as incompatible, so it is
// refused with the session's reason; only an id nothing configures is an
// unknown target.
func requireResumeTarget(snapshot *ViewerSnapshot, session *ViewerSession, targetID string) error {
	if _, err := requireTarget(snapshot, targetID); err != nil {
		if slices.Contains(session.IncompatibleResumeTargets, targetID) {
			return resumeRefusal(session, targetID)
		}
		return err
	}
	_, err := requireLaunchableTarget(snapshot, targetID)
	return err
}

const (
	maxMoveQueueItems = 256
	maxMoveMounts     = 32
)

func validateMoveSelection(selection *core.MoveSelection, snapshot *ViewerSnapshot) error {
	if err := validatePublicID(selection.SessionID); err != nil {
		return err
	}
	// A size alone is a change: it resizes the destination container on the
	// target the session already names.
	if selection.ProfileID == nil &&
		selection.TargetTemplateID == nil &&
		selection.ResourceAllocation == nil &&
		selection.AdditionalMounts == nil &&
		!selection.ClearResourceAllocation {
		return apiErrorBadRequestf("move must select a profile, a target, or container settings")
	}
	if selection.ClearResourceAllocation && selection.ResourceAllocation != nil {
		return apiErrorBadRequestf("clear resource sizing cannot be combined with an explicit allocation")
	}
	if selection.ProfileID != nil {
		if err := validatePublicID(*selection.ProfileID); err != nil {
			return err
		}
		if err := requireNamedProfile(snapshot, *selection.ProfileID); err != nil {
			return err
		}
	}
	if selection.TargetTemplateID != nil {
		targetID := *selection.TargetTemplateID
		if err := validatePublicID(targetID); err != nil {
			return err
		}
		session, err := requireSessionRecord(snapshot, selection.SessionID)
		if err != nil {
			return err
		}
		if err := requireResumeTarget(snapshot, session, targetID); err != nil {
			return err
		}
		if slices.Contains(session.IncompatibleResumeTargets, targetID) {
			return resumeRefusal(session, targetID)
		}
	} else if _, err := requireSessionRecord(snapshot, selection.SessionID); err != nil {
		return err
	}
	if selection.AdditionalMounts != nil {
		if err := validateMoveMounts(*selection.AdditionalMounts); err != nil {
			return err
		}
	}
	return validateMoveSession(selection.SessionID, snapshot)
}

func validateMoveSession(sessionID string, snapshot *ViewerSnapshot) error {
	if err := validatePublicID(sessionID); err != nil {
		return err
	}
	session, err := requireSessionRecord(snapshot, sessionID)
	if err != nil {
		return err
	}
	if !session.Capabilities.MoveSession {
		return newApiErrorf(http.StatusConflict, "this session cannot be moved now")
	}
	return nil
}

func validateMoveMounts(mounts []core.AdditionalMount) error {
	if len(mounts) > maxMoveMounts {
		return apiErrorBadRequestf("at most 32 attached directories are allowed")
	}
	for _, mount := range mounts {
		// A source names this controller or an SSH container host; the
		// destination is always inside the container.
		for _, path := range []struct {
			text     string
			absolute bool
		}{
			{mount.Source, core.IsAbsoluteOnHostOrTarget(mount.Source)},
			{mount.Destination, core.IsAbsolute(mount.Destination)},
		} {
			if !path.absolute || slices.Contains(core.PathComponents(path.text), "..") {
				return apiErrorBadRequestf("mount paths must be absolute and must not contain '..'")
			}
		}
	}
	return nil
}

func validateResumeSettings(additionalMounts *[]core.AdditionalMount, resourceAllocation *core.SessionResourceAllocation) error {
	if additionalMounts != nil {
		if err := validateMoveMounts(*additionalMounts); err != nil {
			return err
		}
	}
	if resourceAllocation != nil && *resourceAllocation != nil {
		if err := (*resourceAllocation).Validate(); err != nil {
			return apiErrorBadRequestf("resource allocation is invalid")
		}
	}
	return nil
}

func validateMoveRequest(request *core.MoveSessionRequest, snapshot *ViewerSnapshot) error {
	preparation := &request.Preparation
	if err := validateMoveSelection(&preparation.Selection, snapshot); err != nil {
		return err
	}
	if _, err := requireSessionRecord(snapshot, preparation.Selection.SessionID); err != nil {
		return err
	}
	if hint, ok := preparation.RecoveryHint(); ok {
		return newApiError(http.StatusConflict, hint)
	}
	if strings.TrimSpace(preparation.OperationID) == "" || strings.TrimSpace(preparation.Fingerprint) == "" {
		return apiErrorBadRequestf("move confirmation is missing its preparation identity")
	}
	if len(preparation.QueuedCommands) > maxMoveQueueItems {
		return apiErrorBadRequestf("move queue is too large; prepare again")
	}
	// The controller checks interruption and queued work against its source
	// lease after the daemon has classified a potentially lost source.
	return nil
}

// validatePromptText is what every surface accepts as prompt text.
//
// Session creation carries a first prompt before any session record exists,
// so this is separate from validateAction's prompt arm rather than being
// restated there: both must refuse the same text.
func validatePromptText(text string, hasAttachments bool) error {
	if strings.HasPrefix(text, "!") {
		return apiErrorBadRequestf("leading ! is reserved for shell commands")
	}
	// The worker refuses a relay command over its budget, so a prompt is
	// held to that budget here, measured as the command the worker receives
	// and with the worker's own limit (#1556). Images are measured once they
	// are attachment references, in decodePromptAttachmentsOffTask.
	if err := core.EnsureByteBudget(textPromptCommandBytes(text), core.RelayCommandByteBudget, "prompt"); err != nil {
		return apiErrorBadRequest(err.Error())
	}
	if strings.TrimSpace(text) == "" && !hasAttachments {
		return apiErrorBadRequestf("prompt must contain text or an attachment")
	}
	return nil
}

// textPromptCommandBytes is the serialized bytes of the relay command a text
// prompt becomes, counted without copying the text, since callers hold the
// snapshot while they validate: the command around an empty text block, with
// the text as JSON writes it in place of that empty string.
func textPromptCommandBytes(text string) int {
	empty := core.RelayCommandPrompt{Prompt: []acpschema.ContentBlock{
		{Kind: acpschema.ContentBlockKindText, Text: &acpschema.TextContent{Text: ""}},
	}}
	return serializedLen(empty) - serializedLen("") + jsonStringLen(text)
}

// serializedLen is the length of a value's compact serde_json encoding.
func serializedLen(value any) int {
	encoded, err := core.SerdeJSON(value)
	if err != nil {
		panic(fmt.Sprintf("prompt text serializes to JSON: %v", err))
	}
	return len(encoded)
}

// jsonStringLen is serializedLen(text) without building the encoding: the two
// quotes, and each character as serde_json writes it (a quote, a backslash and
// the named control characters as two bytes, any other control character as a
// six byte \u escape, everything else as UTF-8).
func jsonStringLen(text string) int {
	size := 2
	for _, r := range text {
		switch {
		case r == '"' || r == '\\' || r == '\b' || r == '\f' || r == '\n' || r == '\r' || r == '\t':
			size += 2
		case r < 0x20:
			size += 6
		default:
			size += utf8.RuneLen(r)
		}
	}
	return size
}

// ensurePromptCommandFits holds the relay command a phone prompt becomes, once
// its images are attachment references, to the worker's budget.
func ensurePromptCommandFits(text string, images []ViewerPromptImage, files []core.FileAttachmentRef) error {
	command := core.RelayCommandPrompt{Prompt: PhonePromptBlocks(text, images, files)}
	if err := core.EnsureSerializedBudget(command, core.RelayCommandByteBudget, "prompt"); err != nil {
		return apiErrorBadRequest(err.Error())
	}
	return nil
}

// validateAction checks an action against a snapshot.
func validateAction(action ControllerAction, snapshot *ViewerSnapshot) error {
	return validateActionAgainst(action, snapshot, nil)
}

// liveSessionConfigOptions is the configuration options the running session
// reports right now, or nil when no live session actor can answer; with the
// keys the target's policy owns.
//
// The controller snapshot is republished asynchronously, so it still lists the
// previous model's choices for a few seconds after a model change. Validating
// a dependent selector against it refuses an effort the new model does offer.
func liveSessionConfigOptions(ctx context.Context, state *serverState, session *ViewerSession, harness core.HarnessKind) (options []ViewerConfigOption, policyKeys []string, ok bool) {
	if state.subagent == nil {
		return nil, nil, false
	}
	handle, err := state.subagent.SessionHandle(ctx, session.ID)
	if err != nil || handle == nil {
		return nil, nil, false
	}
	managed := handle.View().Snapshot
	if managed == nil {
		return nil, nil, false
	}
	operational := managed.Operational.Get()
	options = SessionConfigView(harness, operational)
	// An empty list is the absence of an answer, not an agent that offers
	// nothing, so it must not become the authority the request is refused by.
	owned := []string{}
	if session.ExecutionEnforcement != nil {
		owned = session.ExecutionEnforcement.OwnedConfigKeys(operational.ConfigOptions)
	}
	if len(options) == 0 {
		return nil, nil, false
	}
	return options, owned, true
}

// policyOwnedSetting is the refusal for a setting the target's permission
// policy owns.
const policyOwnedSetting = "The target's permission policy sets this setting. Use plan mode to enter or leave Plan."

// validateActionLive validates an action against the live session where that
// matters.
//
// Only SetConfig depends on choices the session can change mid-flight, so only
// it pays for the extra lookup. An action that checks a profile, target or
// bundle validates against the daemon's newest view (decidesOnConfiguration),
// because a settings save or a new bundle does not wait for the watch. The
// other actions validate against the watch and read the newest view only for
// a session the watch does not list yet (decideOnView), so a failed capture
// refuses only those.
func validateActionLive(ctx context.Context, state *serverState, action ControllerAction) error {
	decide := func(snapshot *ViewerSnapshot) error {
		var live []ViewerConfigOption
		if setConfig, ok := action.(ControllerActionSetConfig); ok {
			if session := snapshot.Sessions.Rows.GetShared(setConfig.SessionID); session != nil {
				if harness, err := core.ParseHarnessKind(session.HarnessKind); err == nil {
					var owned []string
					var answered bool
					live, owned, answered = liveSessionConfigOptions(ctx, state, session, harness)
					if answered && slices.Contains(owned, setConfig.Key) {
						return apiErrorBadRequestf(policyOwnedSetting)
					}
				}
			}
		}
		if err := validateActionAgainst(action, snapshot, live); err != nil {
			return err
		}
		switch typed := action.(type) {
		case ControllerActionResume:
			// The daemon decides the placement first; checking the requested
			// workspace or contacting the requested host would come before it.
			if session := snapshot.Sessions.Rows.GetShared(typed.SessionID); session != nil && session.daemonDecidesResume() {
				return nil
			}
			if err := requireListedWorkspace(ctx, state, typed.WorkspaceID); err != nil {
				return err
			}
		case ControllerActionChangeWorkspace:
			if err := requireListedWorkspace(ctx, state, typed.WorkspaceID); err != nil {
				return err
			}
		default:
		}
		return requireWorkerSource(ctx, state, snapshot, action)
	}
	if decidesOnConfiguration(action) {
		current, err := currentViewerSnapshot(state)
		if err != nil {
			return err
		}
		return decide(current)
	}
	snapshot := state.snapshotRx.Borrow()
	_, err := decideOnView(state, &snapshot, decide)
	return err
}

// decidesOnConfiguration reports whether validating action checks a profile,
// target or bundle (requireProfile, requireTarget, requireBundle and the
// helpers built on them).
func decidesOnConfiguration(action ControllerAction) bool {
	switch action.(type) {
	case ControllerActionNew, ControllerActionResume, ControllerActionMove, ControllerActionRefreshQuota:
		return true
	default:
		return false
	}
}

// validationLaunchTarget (Rust `launch_target`, renamed: options.rs owns that name) is the target a launch, resume or move would put a session on.
func validationLaunchTarget(action ControllerAction) *string {
	switch typed := action.(type) {
	case ControllerActionNew:
		return &typed.TargetID
	case ControllerActionResume:
		return &typed.TargetID
	case ControllerActionMove:
		return typed.Request.Preparation.Selection.TargetTemplateID
	default:
		return nil
	}
}

// requireWorkerSource refuses a New, Resume or Move whose target has no worker
// binary the daemon can install, the way a missing runtime is refused: at
// admission, with the reason, instead of admitting the session and failing it
// seconds later.
//
// Which worker a bare SSH host needs depends on its operating system, which
// only the host can say, so the check may contact it; it runs off the request
// goroutine. A server built without a check (tests, the viewer alone) admits.
func requireWorkerSource(ctx context.Context, state *serverState, snapshot *ViewerSnapshot, action ControllerAction) error {
	check := state.workerSourceCheck
	targetID := validationLaunchTarget(action)
	if check == nil || targetID == nil {
		return nil
	}
	var bundleID string
	var creating bool
	bundleOf := func(sessionID string) string {
		if session := snapshot.Sessions.Rows.GetShared(sessionID); session != nil {
			return session.BundleID
		}
		return ""
	}
	switch typed := action.(type) {
	case ControllerActionNew:
		if typed.DirectoryLaunch && typed.BundleID == "" && typed.ProjectDirectory != nil {
			// The daemon checks the worker once it knows the project's image.
			return nil
		}
		bundleID = typed.BundleID
		creating = true
	case ControllerActionResume:
		bundleID = bundleOf(typed.SessionID)
	case ControllerActionMove:
		bundleID = bundleOf(typed.Request.Preparation.Selection.SessionID)
	default:
	}
	target := *targetID
	type answer struct {
		problem *string
		err     error
	}
	answered := make(chan answer, 1)
	go func() {
		problem, err := check(target, bundleID, creating)
		answered <- answer{problem, err}
	}()
	var problem *string
	select {
	case result := <-answered:
		if result.err != nil {
			slog.Error("could not check the launch worker", "target", target, "error", result.err)
			return apiErrorControllerUnavailable()
		}
		problem = result.problem
	case <-ctx.Done():
		return apiErrorControllerUnavailable()
	}
	if problem != nil {
		return apiErrorFromCallerRefusal(WorkerSourceRefusal(target, *problem))
	}
	return nil
}

// WorkerSourceRefusal reports the same failure before or after project discovery.
func WorkerSourceRefusal(target, problem string) core.Refusal {
	return core.RefusalUnusablef(
		"target \"%s\" cannot run sessions: %s. Build the worker for that platform, install it beside `mj`, or set MJ_WORKER_BINARY, MJ_WORKER_DIR, or MJ_WORKER_URL with MJ_WORKER_SHA256.",
		target, problem)
}

// restartRefusal is why a session without the Restart capability cannot take
// one, or a container upgrade, which restarts the agent too. The verdict hides
// Restart only for a state that does not admit it. A session changing state, or
// one whose environment a Move keeps, is not told to resume; one that is
// starting or resuming is told to wait for that.
func restartRefusal(session *ViewerSession) error {
	// A teardown that began under a kept container upgrade leaves only Destroy,
	// whether the session is still marked as closing or already failed with a
	// resume source.
	intent, held, err := store.ContainerUpgradeHold(session.ID)
	if err != nil {
		return fmt.Errorf("check the session for a recorded container upgrade: %w", err)
	}
	upgrade := core.ContainerUpgradeDispositionNone
	if held {
		upgrade = core.ContainerUpgradeDispositionHeld
	} else if intent.IsCommittedContainerUpgrade() {
		upgrade = core.ContainerUpgradeDispositionCommitted
	}
	if refusal, ok := upgrade.Refusal(session.ID, session.Verdict.Transition); ok {
		return apiErrorWording(http.StatusBadRequest, refusal)
	}
	state := core.SessionState(session.State)
	transition := session.Verdict.Transition
	starting := state == core.SessionStateProvisioning && transition != nil &&
		(*transition == core.SessionTransitionKindStarting || *transition == core.SessionTransitionKindResuming)
	retained := session.MoveRecovery != nil && session.MoveRecovery.EnvironmentRetained
	if session.Verdict.Restart != wiretypes.SessionOfferHidden || (session.Transitioning && !starting) || retained {
		return apiErrorBadRequestf("this session cannot be restarted now")
	}
	if session.State == "suspended" {
		state = core.SessionStateStopped
	}
	return apiErrorWording(http.StatusBadRequest, core.RestartRefusal(session.ID, state, session.FailedLaunchRetry, session.ResumeSource))
}

// validateActionAgainst is the validation proper. liveConfigOptions is the
// running session's own list when it answered (Rust's `Some(options)`); it is
// never empty then (liveSessionConfigOptions reports an empty list as no
// answer), so nil is the absence of one.
func validateActionAgainst(action ControllerAction, snapshot *ViewerSnapshot, liveConfigOptions []ViewerConfigOption) error {
	switch typed := action.(type) {
	case ControllerActionNew:
		return newActionHTTPError(validateNewAction(typed, snapshot))
	case ControllerActionResume:
		if err := validatePublicID(typed.SessionID); err != nil {
			return err
		}
		if err := validatePublicID(typed.WorkspaceID); err != nil {
			return err
		}
		if err := validatePublicID(typed.ProfileID); err != nil {
			return err
		}
		if err := validatePublicID(typed.TargetID); err != nil {
			return err
		}
		session, err := requireSessionRecord(snapshot, typed.SessionID)
		if err != nil {
			return err
		}
		if err := validateResumeOnto(snapshot, session, typed.ProfileID, typed.TargetID); err != nil {
			return err
		}
		return validateResumeSettings(typed.AdditionalMounts, typed.ResourceAllocation)
	case ControllerActionMove:
		return validateMoveRequest(typed.Request, snapshot)
	case ControllerActionOpen:
		return requireValidSession(snapshot, typed.SessionID)
	case ControllerActionSuspend:
		return requireValidSession(snapshot, typed.SessionID)
	case ControllerActionCancel:
		return requireValidSession(snapshot, typed.SessionID)
	case ControllerActionCancelContainerUpgrade:
		return requireValidSession(snapshot, typed.SessionID)
	case ControllerActionStartReview:
		return requireValidSession(snapshot, typed.SessionID)
	case ControllerActionDestroy:
		if err := validatePublicID(typed.SessionID); err != nil {
			return err
		}
		if _, retired := (*snapshot.RetiredSessionIDs.Get())[typed.SessionID]; !retired {
			if _, err := requireSessionRecord(snapshot, typed.SessionID); err != nil {
				return err
			}
		}
		return nil
	case ControllerActionRename:
		if err := validatePublicID(typed.SessionID); err != nil {
			return err
		}
		if err := validateTitle(typed.Title); err != nil {
			return err
		}
		session, err := requireSessionRecord(snapshot, typed.SessionID)
		if err != nil {
			return err
		}
		if !session.Capabilities.Rename {
			return apiErrorBadRequestf("this session cannot be renamed")
		}
		return nil
	case ControllerActionPriorityAction:
		return requireValidSession(snapshot, typed.PriorityAction.SessionID)
	case ControllerActionDismissNotification:
		return requireValidSession(snapshot, typed.SessionID)
	case ControllerActionSetSessionNotificationsIgnored:
		return requireValidSession(snapshot, typed.SessionID)
	case ControllerActionTurnControl:
		if err := requireValidSession(snapshot, typed.SessionID); err != nil {
			return err
		}
		// These commands carry exact worker-owned targets. A dashboard's older
		// activity/capability snapshot cannot admit or refuse them. The worker
		// validates availability and identity atomically.
		if !IsTurnControlCommand(typed.Command) {
			return apiErrorBadRequestf("unsupported turn-control command")
		}
		return nil
	case ControllerActionInterruptTurn:
		if err := validatePublicID(typed.SessionID); err != nil {
			return err
		}
		session, err := requireSessionRecord(snapshot, typed.SessionID)
		if err != nil {
			return err
		}
		if !session.Capabilities.InterruptTurn {
			return newApiErrorf(http.StatusConflict, "this session has no turn to cancel")
		}
		return nil
	case ControllerActionSetConfig:
		return validateSetConfig(typed, snapshot, liveConfigOptions)
	case ControllerActionSetPlanMode:
		if err := validatePublicID(typed.SessionID); err != nil {
			return err
		}
		session, err := requireSessionRecord(snapshot, typed.SessionID)
		if err != nil {
			return err
		}
		if !session.Capabilities.SetPlanMode {
			return apiErrorBadRequestf("this session cannot change plan mode now")
		}
		return nil
	case ControllerActionChangeWorkspace:
		if err := validatePublicID(typed.SessionID); err != nil {
			return err
		}
		if err := validatePublicID(typed.WorkspaceID); err != nil {
			return err
		}
		session, err := requireSessionRecord(snapshot, typed.SessionID)
		if err != nil {
			return err
		}
		if !session.Capabilities.ChangeWorkspace {
			return apiErrorBadRequestf("this session cannot change workspace now")
		}
		return nil
	case ControllerActionSetContainerSettings:
		if err := validatePublicID(typed.SessionID); err != nil {
			return err
		}
		session, err := requireSessionRecord(snapshot, typed.SessionID)
		if err != nil {
			return err
		}
		if !session.Capabilities.ContainerSettings {
			return apiErrorBadRequestf("this session cannot change container settings now")
		}
		return nil
	case ControllerActionUpgradeContainer:
		sessionID := typed.Request.Selection.SessionID
		if err := validatePublicID(sessionID); err != nil {
			return err
		}
		session, err := requireSessionRecord(snapshot, sessionID)
		if err != nil {
			return err
		}
		settingsReplacement := typed.Request.Selection.Settings != nil && session.ContainerUpgradeSupported
		// A committed upgrade that no teardown holds may be retried even when
		// the session has no worker to restart. The daemon compares the
		// selection with the recorded one and checks again under the
		// lifecycle owner.
		committedRetry := false
		if session.Verdict.Restart == wiretypes.SessionOfferHidden && !settingsReplacement {
			intent, held, err := store.ContainerUpgradeHold(session.ID)
			if err != nil {
				return fmt.Errorf("check the session for a recorded container upgrade: %w", err)
			}
			switch {
			case held:
				return apiErrorWording(http.StatusBadRequest, core.HeldContainerUpgradeRefusal(session.ID))
			case intent.IsCommittedContainerUpgrade():
				committedRetry = true
			default:
				return restartRefusal(session)
			}
		}
		if !(session.Capabilities.Restart || settingsReplacement || committedRetry) || !typed.Request.AcknowledgeWritableLayerLoss {
			return apiErrorBadRequestf("container upgrade is unavailable or writable-layer loss has not been acknowledged")
		}
		return nil
	case ControllerActionRestart:
		if err := validatePublicID(typed.SessionID); err != nil {
			return err
		}
		session, err := requireSessionRecord(snapshot, typed.SessionID)
		if err != nil {
			return err
		}
		if !session.Capabilities.Restart {
			return restartRefusal(session)
		}
		return nil
	case ControllerActionInterruptAll:
		if err := validatePublicID(typed.SessionID); err != nil {
			return err
		}
		session, err := requireSessionRecord(snapshot, typed.SessionID)
		if err != nil {
			return err
		}
		if !session.Capabilities.InterruptAll {
			return newApiErrorf(http.StatusConflict, "no turn is running here or in its sub-agents")
		}
		return nil
	case ControllerActionPushSubscribe:
		if err := typed.Subscription.Validate(); err != nil {
			return apiErrorBadRequestf("invalid Web Push subscription")
		}
		return nil
	case ControllerActionPushRenew:
		if err := typed.Subscription.Validate(); err != nil {
			return apiErrorBadRequestf("invalid Web Push subscription")
		}
		return nil
	case ControllerActionPushUnsubscribe, ControllerActionPushTest, ControllerActionCheckAvailability,
		ControllerActionRecordOperatorActivity, ControllerActionSetOperatorAway:
		return nil
	case ControllerActionRefreshQuota:
		if err := validatePublicID(typed.ProfileID); err != nil {
			return err
		}
		_, err := requireProfile(snapshot, typed.ProfileID)
		return err
	// The daemon decides whether a capacity row lists the target: a row
	// also lists a switched-off target, which snapshot.Targets omits.
	case ControllerActionRefreshCapacity:
		return validatePublicID(typed.TargetID)
	case ControllerActionPrompt:
		if err := validatePublicID(typed.SessionID); err != nil {
			return err
		}
		session, err := requireSessionRecord(snapshot, typed.SessionID)
		if err != nil {
			return err
		}
		if len(typed.Images) > MaxPromptImages {
			return apiErrorBadRequestf("a prompt may contain at most 10 images")
		}
		if err := validatePromptFiles(typed.Files); err != nil {
			return err
		}
		if err := validatePromptText(typed.Text, len(typed.Images) != 0 || len(typed.Files) != 0); err != nil {
			return err
		}
		if typed.DismissPriorityItem != nil {
			if _, _, _, ok := core.ParsePriorityFollowUpSubject(typed.SessionID, *typed.DismissPriorityItem); !ok {
				return apiErrorBadRequestf("invalid priority item")
			}
		}
		if len(typed.Images) != 0 && !session.PromptImagesSupported {
			return apiErrorBadRequestf("this session does not support image prompts")
		}
		return nil
	case ControllerActionRunShell:
		if err := requireValidSession(snapshot, typed.SessionID); err != nil {
			return err
		}
		if strings.TrimSpace(typed.Command) == "" || utf8.RuneCountInString(typed.Command) > maxShellCommandChars {
			return apiErrorBadRequestf("shell command must contain 1-65536 characters")
		}
		return nil
	case ControllerActionCancelShell:
		if err := validatePublicID(typed.SessionID); err != nil {
			return err
		}
		if err := validatePublicID(typed.ShellCommandID); err != nil {
			return err
		}
		session, err := requireSessionRecord(snapshot, typed.SessionID)
		if err != nil {
			return err
		}
		if !slices.ContainsFunc(session.ActiveUserShells, func(shell ViewerUserShell) bool { return shell.ID == typed.ShellCommandID }) {
			return apiErrorBadRequestf("unknown active shell command")
		}
		return nil
	case ControllerActionRemoveQueuedPrompt:
		if err := validatePublicID(typed.SessionID); err != nil {
			return err
		}
		// A restart continuation wraps a queued prompt's own ID in the worker's
		// envelope, which can exceed the public length; the root it carries is
		// what must be a valid public ID.
		queueRoot := typed.QueueID
		if core.ValidCommandID(typed.QueueID) {
			queueRoot = core.CarriedCommand(typed.QueueID)
		}
		if err := validatePublicID(queueRoot); err != nil {
			return err
		}
		_, err := requireSessionRecord(snapshot, typed.SessionID)
		return err
	case ControllerActionAskDecisionQuestion:
		return validatePublicID(typed.SessionID)
	case ControllerActionRespondDecision:
		return validatePublicID(typed.SessionID)
	case ControllerActionRespondElicitation:
		return validateRespondElicitation(typed, snapshot)
	}
	return fmt.Errorf("unknown controller action %T", action)
}

// requireValidSession is the common arm: a public session id the snapshot has.
func requireValidSession(snapshot *ViewerSnapshot, sessionID string) error {
	if err := validatePublicID(sessionID); err != nil {
		return err
	}
	_, err := requireSessionRecord(snapshot, sessionID)
	return err
}

// invalidReviewText is what the reviewer fields refuse: empty, longer than 256
// bytes, or holding a control character.
func invalidReviewText(value string) bool {
	return strings.TrimSpace(value) == "" || len(value) > 256 || strings.ContainsFunc(value, unicode.IsControl)
}

// New actions and preflight share validation errors. Keep their wording
// until the HTTP response can use the request's language.
func newActionHTTPError(err error) error {
	if err == nil {
		return nil
	}
	var failure *apiError
	if errors.As(err, &failure) {
		return failure
	}
	if refusal, ok := core.RefusalOf(err); ok {
		return apiErrorFromRefusal(http.StatusBadRequest, refusal)
	}
	return apiErrorBadRequest(strings.Join(core.ErrorChain(err), ": "))
}

// parkedTopLevel is a parked session that a prompt or Resume wakes where it
// is. A parked sub-agent is resumed like a stopped one.
func (session *ViewerSession) parkedTopLevel() bool {
	return session.State == core.SessionStateParked.AsStr() && !session.isSubagentSession
}

// daemonDecidesResume is a session whose Resume restores nothing: a parked
// wake or a failed-launch retry. The daemon alone decides its placement
// (RuntimeState.ResumeWithoutRestore), for the terminal and the web alike, so
// the web runs none of the checks that depend on the requested placement.
func (session *ViewerSession) daemonDecidesResume() bool {
	return session.FailedLaunchRetry || session.parkedTopLevel()
}

// validateResumeOnto is where the Resume action refuses a restore's profile
// and target before the daemon decides anything. The resume preflight asks it
// too (ValidateResumePreflight).
func validateResumeOnto(snapshot *ViewerSnapshot, session *ViewerSession, profileID, targetID string) error {
	if session.daemonDecidesResume() {
		return nil
	}
	if err := requireNamedProfile(snapshot, profileID); err != nil {
		return err
	}
	if err := requireResumeTarget(snapshot, session, targetID); err != nil {
		return err
	}
	if slices.Contains(session.IncompatibleResumeTargets, targetID) {
		return resumeRefusal(session, targetID)
	}
	return nil
}

func validateNewAction(action ControllerActionNew, snapshot *ViewerSnapshot) error {
	if action.Review != nil {
		var reviewers []core.SubagentChoice
		invalidLegacy := false
		switch review := action.Review.(type) {
		case core.SessionReviewInherit:
			if review.Reviewers != nil {
				reviewers = *review.Reviewers
			}
		case core.SessionReviewPush:
			if review.Reviewers != nil {
				reviewers = *review.Reviewers
			}
		case core.SessionReviewLegacy:
			invalidLegacy = review.Model != nil && invalidReviewText(*review.Model) ||
				review.Effort != nil && invalidReviewText(*review.Effort)
		case core.SessionReviewOff:
		}
		if invalidLegacy ||
			len(reviewers) > core.MaxReviewers ||
			slices.ContainsFunc(reviewers, func(choice core.SubagentChoice) bool {
				return invalidReviewText(choice.Model) || choice.Effort != nil && invalidReviewText(*choice.Effort)
			}) {
			return apiErrorBadRequestf("reviewers must name 1-3 plain-text models and optional efforts")
		}
	}
	if action.WorkspaceID != "" {
		if err := validatePublicIDField("workspace_id", action.WorkspaceID); err != nil {
			return err
		}
	}
	if err := validatePublicIDField("profile_id", action.ProfileID); err != nil {
		return err
	}
	if err := validatePublicIDField("target_id", action.TargetID); err != nil {
		return err
	}
	if action.Title != nil {
		if err := validateTitle(*action.Title); err != nil {
			return err
		}
	}
	// An acknowledgement names repositories the preflight reported. Unbounded
	// or malformed entries would travel to the controller and be compared
	// against a real set, so they are refused here.
	if len(action.DirtyAck) > maxDirtyAcknowledgements ||
		slices.ContainsFunc(action.DirtyAck, func(repository string) bool {
			return strings.TrimSpace(repository) == "" || len(repository) > 256
		}) {
		return apiErrorBadRequestf("dirty acknowledgement must name 0-32 repositories")
	}
	if err := requireNamedProfile(snapshot, action.ProfileID); err != nil {
		return err
	}
	target, err := requireLaunchableTarget(snapshot, action.TargetID)
	if err != nil {
		return err
	}
	if err := validateMoveMounts(action.AdditionalMounts); err != nil {
		return err
	}
	if err := core.ValidateAdditionalMounts(action.AdditionalMounts); err != nil {
		if refusal, ok := core.RefusalOf(err); ok {
			return apiErrorWording(http.StatusBadRequest, refusal)
		}
		return apiErrorBadRequest(err.Error())
	}
	if target.RequiresProjectDirectory && len(action.AdditionalMounts) != 0 {
		return apiErrorBadRequestf("attached directories are unsupported for bare targets")
	}
	var allocation core.SessionResourceAllocation
	if action.ResourceAllocation != nil {
		allocation = *action.ResourceAllocation
	} else if override := action.ContainerSizeOverride; override != (core.ContainerSizeOverride{}) {
		// The daemon fills the field the caller left out. The smallest size
		// the request can mean is checked here: if that is refused, so is
		// whatever the daemon would resolve.
		allocation = core.SessionResourceAllocationContainer(override.Apply(core.HostContainerSize{
			Cpus:        core.MinimumContainerCpus,
			MemoryBytes: core.MinimumContainerMemoryBytes,
		}))
	}
	if err := targets.ValidateResourceAllocation(target.ResourceAllocationKind, allocation); err != nil {
		if refusal, ok := core.RefusalOf(err); ok {
			return apiErrorFromRefusal(http.StatusBadRequest, refusal)
		}
		return apiErrorBadRequest(err.Error())
	}
	if allocation != nil {
		if err := allocation.ValidateMinimumUsefulContainer(); err != nil {
			return apiErrorBadRequest(err.Error())
		}
	}
	if allocation != nil && target.ContainerCapacity != nil && target.ContainerMemoryHardLimitReason != nil &&
		target.ContainerCapacity.Refuses(allocation, true) {
		return apiErrorBadRequest(target.ContainerCapacity.RefusalMessage(allocation, *target.ContainerMemoryHardLimitReason))
	}
	if container, ok := allocation.(core.SessionResourceAllocationContainer); ok && target.ContainerHostLimits != nil {
		limits := target.ContainerHostLimits
		if container.Cpus > limits.Cpus || container.MemoryBytes > limits.MemoryBytes {
			return apiErrorBadRequestf("container resource allocation exceeds this host's reported CPU or memory limit")
		}
	}
	if action.DirectoryLaunch && action.ProjectDirectory != nil && action.BundleID == "" {
		// The daemon chooses bare or container against its admission config.
		return core.ValidateAbsoluteInput(*action.ProjectDirectory)
	}
	// Bare sessions open the selected directory; the browser has no bundle
	// selection to supply for that flow.
	if !target.RequiresProjectDirectory && action.BundleID == "" {
		if action.ProjectDirectory != nil {
			return apiErrorBadRequestf("container targets require `bundle_id`, not `project_directory`")
		}
		return apiErrorBadRequestf("`bundle_id` is required for container targets")
	}
	if !target.RequiresProjectDirectory || action.BundleID != "" {
		if err := validatePublicIDField("bundle_id", action.BundleID); err != nil {
			return err
		}
		if err := requireBundle(snapshot, action.BundleID); err != nil {
			return err
		}
	}
	if action.CreateManagedWorktree != nil && *action.CreateManagedWorktree && !target.RequiresProjectDirectory {
		return apiErrorBadRequestf("managed worktree creation requires a bare Git project")
	}
	if target.RequiresProjectDirectory != (action.ProjectDirectory != nil) {
		return apiErrorBadRequestf("`project_directory` is required exactly for bare targets")
	}
	if directory := action.ProjectDirectory; directory != nil {
		return core.ValidateAbsoluteInput(*directory)
	}
	return nil
}

func validateSetConfig(action ControllerActionSetConfig, snapshot *ViewerSnapshot, liveConfigOptions []ViewerConfigOption) error {
	if err := validatePublicID(action.SessionID); err != nil {
		return err
	}
	session, err := requireSessionRecord(snapshot, action.SessionID)
	if err != nil {
		return err
	}
	if slices.Contains(session.PolicyConfigKeys, action.Key) {
		return apiErrorBadRequestf(policyOwnedSetting)
	}
	if !session.Capabilities.SetConfig {
		return apiErrorBadRequestf("this session cannot change configuration now")
	}
	// The harness decides what it accepts. Forwarding a key it never
	// advertised, or a value outside the ones it offered, asks it to refuse
	// something the viewer should not have offered.
	//
	// The live session's own list wins when there is one: a model change
	// replaces the effort catalogue immediately, while the snapshot still
	// carries the previous model's choices.
	options := session.ConfigOptions
	if liveConfigOptions != nil {
		options = liveConfigOptions
	}
	index := slices.IndexFunc(options, func(option ViewerConfigOption) bool { return option.Key == action.Key })
	if index < 0 {
		var harness *core.HarnessKind
		if parsed, err := core.ParseHarnessKind(session.HarnessKind); err == nil {
			harness = &parsed
		}
		return apiErrorBadRequest(core.MissingConfigSelectorRefusal(harness, action.Key))
	}
	if !slices.ContainsFunc(options[index].Choices, func(choice ViewerConfigChoice) bool { return choice.Value == action.Value }) {
		if action.Key == "model" {
			// Antigravity also hides its third-party pool's models.
			if session.HarnessKind == core.HarnessKindAntigravity.ID() {
				return apiErrorBadRequestf("this agent does not offer that model; check profile %s's models and third_party_models settings",
					core.RustDebugString(session.ProfileID))
			}
			return apiErrorBadRequestf("this agent does not offer that model; check profile %s's models setting",
				core.RustDebugString(session.ProfileID))
		}
		return apiErrorBadRequestf("this agent does not offer that value for that setting")
	}
	return nil
}

func validateRespondElicitation(action ControllerActionRespondElicitation, snapshot *ViewerSnapshot) error {
	if err := validatePublicID(action.SessionID); err != nil {
		return err
	}
	if err := validatePublicID(action.ElicitationID); err != nil {
		return err
	}
	session, err := requireSessionRecord(snapshot, action.SessionID)
	if err != nil {
		return err
	}
	index := slices.IndexFunc(session.PendingElicitations, func(request core.ElicitationRequest) bool {
		return request.ID == action.ElicitationID
	})
	if index < 0 {
		return apiErrorNotFoundf("unknown elicitation")
	}
	encoded, encodeErr := core.SerdeJSON(action.Response)
	if encodeErr != nil || len(encoded) > core.MaxElicitationBytes {
		return apiErrorBadRequestf("elicitation answer is too large")
	}
	// The answer has to satisfy the question the agent actually asked. A phone
	// can post one for a request the session has already replaced, and
	// forwarding that would answer a live question with content the agent never
	// offered.
	if err := session.PendingElicitations[index].ValidateResponse(&action.Response); err != nil {
		return apiErrorBadRequestf("the answer does not match this elicitation request")
	}
	return nil
}

func validatePublicIDField(field, id string) error {
	// The validator's own sentence quotes the id; this one states the rule
	// without echoing caller input back to a browser.
	if err := core.ValidateID(field, id); err != nil {
		return apiErrorBadRequestf("invalid `%s`; use 1-64 ASCII letters, digits, '.', '-' or '_'", field)
	}
	return nil
}

func validatePublicID(id string) error {
	return validatePublicIDField("id", id)
}

func validateTitle(title string) error {
	if strings.TrimSpace(title) == "" || utf8.RuneCountInString(title) > maxTitleChars {
		return apiErrorBadRequestf("title must contain 1-120 characters")
	}
	return nil
}

// unknownSessionError is requireSessionRecord's refusal. decideOnView checks
// the daemon's newest view before answering this 404.
type unknownSessionError struct{ *apiError }

func (e unknownSessionError) Unwrap() error { return e.apiError }

func requireSessionRecord(snapshot *ViewerSnapshot, id string) (*ViewerSession, error) {
	if session := snapshot.Sessions.Rows.GetShared(id); session != nil {
		return session, nil
	}
	return nil, unknownSessionError{apiErrorNotFoundf("unknown session")}
}

// requireListedWorkspace refuses a workspace the store does not list.
//
// The store owns which workspaces exist, and it lists `default` only while
// that workspace holds a session. The snapshot's copy of the list is
// republished on a few daemon actions, so it can lag behind the store; a
// session that has just landed in `default` made the lag a refusal (#1334).
// Every check that a workspace exists therefore asks the store here.
func requireListedWorkspace(ctx context.Context, state *serverState, id string) error {
	if state.subagent == nil {
		return apiErrorControllerUnavailable()
	}
	workspace, err := state.subagent.Workspace(ctx, id)
	if err != nil {
		slog.Warn("workspace lookup failed", "error", err.Error())
		return newApiErrorf(http.StatusInternalServerError, "could not read the workspace list")
	}
	if workspace == nil {
		return apiErrorBadRequestf("unknown workspace")
	}
	return nil
}

// Profile, target and bundle checks read configuration. Pass the daemon's
// newest view from currentViewerSnapshot so a settings change is visible.
func requireProfile(snapshot *ViewerSnapshot, id string) (*ViewerProfile, error) {
	for i := range snapshot.Profiles {
		if snapshot.Profiles[i].ID == id {
			return &snapshot.Profiles[i], nil
		}
	}
	return nil, apiErrorBadRequestf("unknown profile")
}

// requireNamedProfile accepts a profile the request names explicitly: enabled,
// or configured but disabled. Automatic choices use requireProfile instead.
func requireNamedProfile(snapshot *ViewerSnapshot, id string) error {
	if _, disabled := snapshot.DisabledProfileIDs[id]; disabled {
		return nil
	}
	_, err := requireProfile(snapshot, id)
	return err
}

// requireTarget is a target that takes new work. A configured runtime that is
// turned off, or whose kind takes no new sessions, is refused with the
// controller's reason, status and finality; only an id nothing configures is
// an unknown target.
func requireTarget(snapshot *ViewerSnapshot, id string) (*ViewerTarget, error) {
	for i := range snapshot.Targets {
		if snapshot.Targets[i].ID == id {
			return &snapshot.Targets[i], nil
		}
	}
	if refusal, configured := snapshot.TargetRefusals[id]; configured {
		return nil, apiErrorFromCallerRefusal(refusal)
	}
	return nil, apiErrorBadRequestf("unknown target")
}

// requireLaunchableTarget is a target a session may be launched on: it
// exists, and its runtime is on this host. A target whose runtime is not
// installed is refused by name with the reason, the same sentence the launch
// options and `mj doctor` give.
func requireLaunchableTarget(snapshot *ViewerSnapshot, id string) (*ViewerTarget, error) {
	target, err := requireTarget(snapshot, id)
	if err != nil {
		return nil, err
	}
	if target.RuntimeMissing {
		return nil, apiErrorBadRequestf(
			"target \"%s\" cannot run sessions: %s. Install it or choose another target.",
			id, targets.EngineNotInstalled(engineName(target.Kind)))
	}
	return target, nil
}

// engineName is how a person names the engine behind a local container target
// kind.
func engineName(kind string) string {
	switch kind {
	case "local-podman":
		return "Podman"
	case "local-docker":
		return "Docker"
	case "apple-container":
		return "Apple container"
	}
	return "The container engine"
}

func requireBundle(snapshot *ViewerSnapshot, id string) error {
	for _, bundle := range snapshot.Bundles {
		if bundle.ID == id {
			return nil
		}
	}
	return apiErrorBadRequestf("unknown bundle")
}

// PhonePromptBlocks is the ACP content blocks one phone prompt becomes: its
// text, then each attached image as the image block the prompt path already
// carries.
func PhonePromptBlocks(text string, images []ViewerPromptImage, files []core.FileAttachmentRef) []acpschema.ContentBlock {
	prompt := make([]acpschema.ContentBlock, 0, len(images)+len(files)+1)
	if text != "" {
		prompt = append(prompt, acpschema.ContentBlock{Kind: acpschema.ContentBlockKindText, Text: &acpschema.TextContent{Text: text}})
	}
	for _, image := range images {
		if reference := image.Attachment; reference != nil {
			uri := reference.URI()
			prompt = append(prompt, acpschema.ContentBlock{
				Kind:  acpschema.ContentBlockKindImage,
				Image: &acpschema.ImageContent{Data: "", MimeType: reference.MimeType, URI: &uri},
			})
			continue
		}
		prompt = append(prompt, acpschema.ContentBlock{
			Kind:  acpschema.ContentBlockKindImage,
			Image: &acpschema.ImageContent{Data: image.DataBase64, MimeType: image.MimeType},
		})
	}
	for i := range files {
		file := &files[i]
		mimeType := file.MimeType
		size := int64(file.Size)
		prompt = append(prompt, acpschema.ContentBlock{
			Kind:         acpschema.ContentBlockKindResourceLink,
			ResourceLink: &acpschema.ResourceLink{Name: file.Filename, URI: file.URI(), MimeType: &mimeType, Size: &size},
		})
	}
	return prompt
}
