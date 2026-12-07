// Port of mj-server/src/server/validation.rs.
//
// What every surface accepts as an action, a prompt, a target or a move.
// Failures are *apiError values (the phone surface's fixed strings); a nil
// error is the Rust `Ok(())`.

package server

import (
	"context"

	acpschema "github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// decodePromptAttachmentsOffTask verifies staged blobs and normalizes inline
// images off the request goroutine.
func decodePromptAttachmentsOffTask(ctx context.Context, action ControllerAction) (ControllerAction, error) {
	panic("unported: mj-server/src/server/validation.rs decode_prompt_attachments_off_task")
}

func validatePromptFiles(files []core.FileAttachmentRef) error {
	panic("unported: mj-server/src/server/validation.rs validate_prompt_files")
}

func validatePromptImages(images []ViewerPromptImage) error {
	panic("unported: mj-server/src/server/validation.rs validate_prompt_images")
}

// resumeRefusal is the refusal for a resume or move onto a target the session
// cannot use. The controller's own reason rides along in-process; the
// sentence still names the target when a snapshot carries none.
func resumeRefusal(session *ViewerSession, targetID string) *apiError {
	panic("unported: mj-server/src/server/validation.rs resume_refusal")
}

const (
	maxMoveQueueItems = 256
	maxMoveMounts     = 32
)

func validateMoveSelection(selection *core.MoveSelection, snapshot *ViewerSnapshot) error {
	panic("unported: mj-server/src/server/validation.rs validate_move_selection")
}

func validateMoveMounts(mounts []core.AdditionalMount) error {
	panic("unported: mj-server/src/server/validation.rs validate_move_mounts")
}

func validateResumeSettings(additionalMounts *[]core.AdditionalMount, resourceAllocation *core.SessionResourceAllocation) error {
	panic("unported: mj-server/src/server/validation.rs validate_resume_settings")
}

func validateMoveRequest(request *core.MoveSessionRequest, snapshot *ViewerSnapshot) error {
	panic("unported: mj-server/src/server/validation.rs validate_move_request")
}

// validatePromptText is what every surface accepts as prompt text.
//
// Session creation carries a first prompt before any session record exists,
// so this is separate from validateAction's prompt arm rather than being
// restated there: both must refuse the same text.
func validatePromptText(text string, hasAttachments bool) error {
	panic("unported: mj-server/src/server/validation.rs validate_prompt_text")
}

// textPromptCommandBytes is the serialized bytes of the relay command a text
// prompt becomes, counted without copying the text, since callers hold the
// snapshot while they validate: the command around an empty text block, with
// the text as JSON writes it in place of that empty string.
func textPromptCommandBytes(text string) int {
	panic("unported: mj-server/src/server/validation.rs text_prompt_command_bytes")
}

// serializedLen is the length of a value's compact serde_json encoding.
func serializedLen(value any) int {
	panic("unported: mj-server/src/server/validation.rs serialized_len")
}

// ensurePromptCommandFits holds the relay command a phone prompt becomes, once
// its images are attachment references, to the worker's budget.
func ensurePromptCommandFits(text string, images []ViewerPromptImage, files []core.FileAttachmentRef) error {
	panic("unported: mj-server/src/server/validation.rs ensure_prompt_command_fits")
}

// validateAction checks an action against a snapshot.
func validateAction(action ControllerAction, snapshot *ViewerSnapshot) error {
	panic("unported: mj-server/src/server/validation.rs validate_action")
}

// liveSessionConfigOptions is the configuration options the running session
// reports right now, or nil when no live session actor can answer; with the
// keys the target's policy owns.
//
// The controller snapshot is republished asynchronously, so it still lists the
// previous model's choices for a few seconds after a model change. Validating
// a dependent selector against it refuses an effort the new model does offer.
func liveSessionConfigOptions(ctx context.Context, state *serverState, sessionID string, harness core.HarnessKind) (options []ViewerConfigOption, policyKeys []string, ok bool) {
	panic("unported: mj-server/src/server/validation.rs live_session_config_options")
}

// policyOwnedSetting is the refusal for a setting the target's permission
// policy owns.
const policyOwnedSetting = "The target's permission policy sets this setting. Use plan mode to enter or leave Plan."

// validateActionLive validates an action against the live session where that
// matters.
//
// Only SetConfig depends on choices the session can change mid-flight, so only
// it pays for the extra lookup; everything else validates against the
// snapshot exactly as before.
func validateActionLive(ctx context.Context, state *serverState, action ControllerAction) error {
	panic("unported: mj-server/src/server/validation.rs validate_action_live")
}

// validationLaunchTarget (Rust `launch_target`, renamed: options.rs owns that name) is the target a launch, resume or move would put a session on.
func validationLaunchTarget(action ControllerAction) *string {
	panic("unported: mj-server/src/server/validation.rs launch_target")
}

// requireWorkerSource refuses a New, Resume or Move whose target has no worker
// binary the daemon can install, the way a missing runtime is refused: at
// admission, with the reason, instead of admitting the session and failing it
// seconds later.
//
// Which worker a bare SSH host needs depends on its operating system, which
// only the host can say, so the check may contact it; it runs off the request
// goroutine. A server built without a check (tests, the viewer alone) admits.
func requireWorkerSource(ctx context.Context, state *serverState, action ControllerAction) error {
	panic("unported: mj-server/src/server/validation.rs require_worker_source")
}

func validateActionAgainst(action ControllerAction, snapshot *ViewerSnapshot, liveConfigOptions []ViewerConfigOption) error {
	panic("unported: mj-server/src/server/validation.rs validate_action_against")
}

func validatePublicIDField(field, id string) error {
	panic("unported: mj-server/src/server/validation.rs validate_public_id_field")
}

func validatePublicID(id string) error {
	panic("unported: mj-server/src/server/validation.rs validate_public_id")
}

func validateTitle(title string) error {
	panic("unported: mj-server/src/server/validation.rs validate_title")
}

func requireSessionRecord(snapshot *ViewerSnapshot, id string) (*ViewerSession, error) {
	panic("unported: mj-server/src/server/validation.rs require_session_record")
}

// requireListedWorkspace refuses a workspace the store does not list.
//
// The store owns which workspaces exist, and it lists `default` only while
// that workspace holds a session. The snapshot's copy of the list is
// republished on a few daemon actions, so it can lag behind the store; a
// session that has just landed in `default` made the lag a refusal (#1334).
// Every check that a workspace exists therefore asks the store here.
func requireListedWorkspace(ctx context.Context, state *serverState, id string) error {
	panic("unported: mj-server/src/server/validation.rs require_listed_workspace")
}

func requireProfile(snapshot *ViewerSnapshot, id string) (*ViewerProfile, error) {
	panic("unported: mj-server/src/server/validation.rs require_profile")
}

// requireNamedProfile accepts a profile the request names explicitly: enabled,
// or configured but disabled. Automatic choices use requireProfile instead.
func requireNamedProfile(snapshot *ViewerSnapshot, id string) error {
	panic("unported: mj-server/src/server/validation.rs require_named_profile")
}

func requireTarget(snapshot *ViewerSnapshot, id string) (*ViewerTarget, error) {
	panic("unported: mj-server/src/server/validation.rs require_target")
}

// requireLaunchableTarget is a target a session may be launched on: it
// exists, and its runtime is on this host. A target whose runtime is not
// installed is refused by name with the reason, the same sentence the launch
// options and `mj doctor` give.
func requireLaunchableTarget(snapshot *ViewerSnapshot, id string) (*ViewerTarget, error) {
	panic("unported: mj-server/src/server/validation.rs require_launchable_target")
}

// engineName is how a person names the engine behind a local container target
// kind.
func engineName(kind string) string {
	panic("unported: mj-server/src/server/validation.rs engine_name")
}

func requireBundle(snapshot *ViewerSnapshot, id string) error {
	panic("unported: mj-server/src/server/validation.rs require_bundle")
}

// PhonePromptBlocks is the ACP content blocks one phone prompt becomes: its
// text, then each attached image as the image block the prompt path already
// carries.
func PhonePromptBlocks(text string, images []ViewerPromptImage, files []core.FileAttachmentRef) []acpschema.ContentBlock {
	panic("unported: mj-server/src/server/validation.rs phone_prompt_blocks")
}
