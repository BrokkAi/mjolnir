// Port of mj-server/src/server/actions.rs.

package server

import (
	"encoding/json"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// IsTurnControlCommand reports whether a relay command is one the turn-control
// action may carry.
func IsTurnControlCommand(command core.RelayCommand) bool {
	panic("unported: mj-server/src/server/actions.rs is_turn_control_command")
}

// ControllerAction is the complete set of operations a phone may ask the
// controller to perform. Secret/config editing is intentionally not
// representable here: the signed-in viewer edits configuration through its own
// Settings routes (server_settings.go), which never send a literal secret to
// the browser. The one destructive variant, ControllerActionDestroy, is not
// representable on the wire: Rust marks it `#[serde(skip)]` so only in-process
// callers such as the HTTP API can build it; its MarshalJSON fails and
// DecodeControllerAction never produces it.
//
// The wire form is serde's internally tagged enum: `tag = "action"`,
// `rename_all = "kebab-case"`, `deny_unknown_fields`. A variant struct writes
// its own tag; DecodeControllerAction reads it.
type ControllerAction interface {
	json.Marshaler
	isControllerAction()
}

// DecodeControllerAction decodes the wire form of a ControllerAction: a JSON
// object whose `action` member names the variant, refusing an unknown member
// and an unknown or skipped variant as serde does.
func DecodeControllerAction(data []byte) (ControllerAction, error) {
	panic("unported: mj-server/src/server/actions.rs ControllerAction::deserialize")
}

// controllerActionJSON writes `{"action": tag, ...fields}` for a variant's
// plain struct.
func controllerActionJSON(tag string, fields any) ([]byte, error) {
	panic("unported: mj-server/src/server/actions.rs ControllerAction::serialize")
}

type ControllerActionPushSubscribe struct {
	Subscription store.Subscription `json:"subscription"`
}

type ControllerActionPushRenew struct {
	OldEndpoint  string             `json:"old_endpoint"`
	Subscription store.Subscription `json:"subscription"`
}

type ControllerActionPushUnsubscribe struct {
	Endpoint string `json:"endpoint"`
}

type ControllerActionPushTest struct {
	Endpoint string `json:"endpoint"`
}

type ControllerActionDismissNotification struct {
	SessionID string                     `json:"session_id"`
	Target    core.NotificationDismissal `json:"target"`
}

type ControllerActionSetSessionNotificationsIgnored struct {
	SessionID string `json:"session_id"`
	Ignored   bool   `json:"ignored"`
}

type ControllerActionRecordOperatorActivity struct{}

type ControllerActionSetOperatorAway struct {
	Away bool `json:"away"`
}

type ControllerActionTurnControl struct {
	SessionID string            `json:"session_id"`
	Command   core.RelayCommand `json:"command"`
}

// ControllerActionNew creates a session.
type ControllerActionNew struct {
	// RememberLaunchChoices is `#[serde(skip)]`: never on the wire.
	RememberLaunchChoices bool `json:"-"`
	// RememberContainerSize saves this session's selected container size as
	// the default for its physical host. This is independent of the
	// interactive profile, target, and recent-launch defaults.
	RememberContainerSize bool  `json:"remember_container_size,omitempty" serde:"default"`
	CreateManagedWorktree *bool `json:"create_managed_worktree" serde:"default"`
	// At is the full commit object ID to start the bundle's primary
	// repository at.
	At *string `json:"at,omitempty" serde:"default"`
	// Branch is, with At, the new branch created there; otherwise an existing
	// branch.
	Branch *string `json:"branch,omitempty" serde:"default"`
	// Base is the diff base; defaults to At. Without At, also the starting
	// revision for a raw managed worktree.
	Base *string `json:"base,omitempty" serde:"default"`
	// NoLaterHistory, with At, starts with At, Base and their ancestors only.
	NoLaterHistory bool `json:"no_later_history,omitempty" serde:"default"`
	// Subagents omitted uses the selected profile's subagent setting.
	Subagents    *core.SubagentPolicy `json:"subagents" serde:"default"`
	Oracle       *bool                `json:"oracle,omitempty" serde:"default"`
	OracleChoice *core.SubagentChoice `json:"oracle_choice,omitempty" serde:"default"`
	// Review for this session. Omitted (nil) follows `[review]`; decoded by
	// deserializeSessionReview.
	Review core.SessionReview `json:"review,omitempty" serde:"default"`
	// NoProjectMemory starts the session with no project memory.
	NoProjectMemory bool `json:"no_project_memory,omitempty" serde:"default"`
	// NoGithubEvents excludes this session from GitHub watcher delivery
	// targets.
	NoGithubEvents bool `json:"no_github_events,omitempty" serde:"default"`
	// NoGithubCredentials withholds GitHub credentials; inherited by
	// children.
	NoGithubCredentials bool `json:"no_github_credentials,omitempty" serde:"default"`
	// NotificationsIgnored starts with notifications ignored.
	NotificationsIgnored bool `json:"notifications_ignored,omitempty" serde:"default"`
	// WorkspaceID is which workspace the session belongs to. Optional on the
	// wire so a viewer cached from before workspaces reached the phone still
	// parses, but a controller holding more than one workspace refuses an
	// empty one rather than guessing.
	WorkspaceID string `json:"workspace_id" serde:"default"`
	// ProfileID: a `null` reads as the empty string (deserializeNullAsEmpty).
	ProfileID string `json:"profile_id" serde:"default"`
	BundleID  string `json:"bundle_id"`
	TargetID  string `json:"target_id"`
	// AdditionalMounts are the host directories attached when the session is
	// first provisioned.
	AdditionalMounts []core.AdditionalMount `json:"additional_mounts,omitempty" serde:"default"`
	// ResourceAllocation is the explicit container or EC2 sizing selected in
	// the create wizard. Omitted preserves the historical target defaults for
	// older clients.
	ResourceAllocation *core.SessionResourceAllocation `json:"resource_allocation,omitempty" serde:"default"`
	// Title absent means "derive it", which is what the terminal does.
	Title            *string `json:"title" serde:"default"`
	ProjectDirectory *string `json:"project_directory" serde:"default"`
	// DirtyAck is the repositories the person was shown as having
	// uncommitted changes and chose to launch over anyway.
	//
	// This names them rather than being a bare yes, so an acknowledgement
	// cannot be replayed against a set the person never saw: if a different
	// repository has gone dirty since the preflight, the launch stops and asks
	// again.
	DirtyAck []string `json:"dirty_ack,omitempty" serde:"default"`
}

// ControllerActionRename gives a session a new title. The terminal calls this
// a rename.
type ControllerActionRename struct {
	SessionID string `json:"session_id"`
	Title     string `json:"title"`
}

// ControllerActionInterruptTurn stops the turn the agent is working on,
// leaving the session alive. This is not ControllerActionCancel, which stops a
// provision, resume or stop.
type ControllerActionInterruptTurn struct {
	SessionID string `json:"session_id"`
}

// ControllerActionSetConfig changes one setting the harness advertised, such
// as `model` or `effort`.
type ControllerActionSetConfig struct {
	SessionID string `json:"session_id"`
	Key       string `json:"key"`
	Value     string `json:"value"`
}

// ControllerActionSetPlanMode turns plan mode on or off. The harness decides
// how, which is why this carries an intent rather than a mode id.
type ControllerActionSetPlanMode struct {
	SessionID string `json:"session_id"`
	Active    bool   `json:"active"`
}

// ControllerActionChangeWorkspace moves a session, and the sub-agents under
// it, to another workspace.
type ControllerActionChangeWorkspace struct {
	SessionID   string `json:"session_id"`
	WorkspaceID string `json:"workspace_id"`
}

// ControllerActionSetContainerSettings saves settings for the next creation
// or previews a preserving replacement.
type ControllerActionSetContainerSettings struct {
	SessionID          string                          `json:"session_id"`
	ResourceAllocation *core.SessionResourceAllocation `json:"resource_allocation" serde:"default"`
	Mounts             []core.AdditionalMount          `json:"mounts" serde:"default"`
}

// ControllerActionRestart suspends the session if it is live, then resumes it
// with the profile, target and mounts it last ran with.
type ControllerActionRestart struct {
	SessionID                      string `json:"session_id"`
	AcknowledgeContainerRecreation bool   `json:"acknowledge_container_recreation,omitempty" serde:"default"`
}

type ControllerActionUpgradeContainer struct {
	Request core.ContainerUpgradeRequest `json:"request"`
}

// ControllerActionInterruptAll stops the turn this session is working on and
// the turns of every sub-agent under it, leaving the sessions alive.
type ControllerActionInterruptAll struct {
	SessionID string `json:"session_id"`
}

type ControllerActionRefreshQuota struct {
	ProfileID string `json:"profile_id"`
}

type ControllerActionCheckAvailability struct{}

type ControllerActionRefreshCapacity struct {
	TargetID string `json:"target_id"`
}

type ControllerActionResume struct {
	SessionID   string                      `json:"session_id"`
	WorkspaceID string                      `json:"workspace_id"`
	ProfileID   string                      `json:"profile_id"`
	TargetID    string                      `json:"target_id"`
	Queue       core.ResumeQueueDisposition `json:"queue"`
	// AdditionalMounts: a failed Move supplies the settings recorded before
	// source teardown. Ordinary Resume requests leave these absent (nil) and
	// retain the historical inheritance behavior.
	AdditionalMounts   *[]core.AdditionalMount         `json:"additional_mounts" serde:"default"`
	ResourceAllocation *core.SessionResourceAllocation `json:"resource_allocation" serde:"default"`
}

// ControllerActionMove confirms a previously prepared move. Preparation is a
// separate authenticated request so changing the destination cannot be
// smuggled into a confirmation from an older browser form.
type ControllerActionMove struct {
	Request *core.MoveSessionRequest `json:"request"`
}

type ControllerActionOpen struct {
	SessionID string `json:"session_id"`
}

type ControllerActionPrompt struct {
	CommandID *string `json:"command_id,omitempty" serde:"default"`
	SessionID string  `json:"session_id"`
	Text      string  `json:"text"`
	// Images are sent with the prompt. The controller turns each one into the
	// ACP image content block its prompt path already speaks.
	Images []ViewerPromptImage      `json:"images,omitempty" serde:"default"`
	Files  []core.FileAttachmentRef `json:"files,omitempty" serde:"default"`
}

type ControllerActionRunShell struct {
	CommandID *string `json:"command_id,omitempty" serde:"default"`
	SessionID string  `json:"session_id"`
	Command   string  `json:"command"`
}

type ControllerActionCancelShell struct {
	SessionID      string `json:"session_id"`
	ShellCommandID string `json:"shell_command_id"`
}

type ControllerActionSuspend struct {
	SessionID           string                `json:"session_id"`
	Interrupt           bool                  `json:"interrupt,omitempty" serde:"default"`
	DiscardUntracked    core.UntrackedConsent `json:"discard_untracked" serde:"default"`
	AbortOperations     core.OperationConsent `json:"abort_operations" serde:"default"`
	WithoutCheckpoint   bool                  `json:"without_checkpoint" serde:"default"`
	ConfirmNoCheckpoint bool                  `json:"confirm_no_checkpoint,omitempty" serde:"default"`
	HistoryOnly         bool                  `json:"history_only,omitempty" serde:"default"`
}

// ControllerActionDestroy destroys a session without checkpointing it: the
// live target is torn down, the recovery archive is removed, and sub-agent
// children are destroyed first. This is irreversible.
//
// Skipped by serde on purpose. The browser viewer posts this enum to
// `/actions`, so a wire request must never be able to name this variant; it is
// reachable only from the HTTP API, which builds it in process.
type ControllerActionDestroy struct {
	SessionID string `json:"session_id"`
}

type ControllerActionCancel struct {
	SessionID string `json:"session_id"`
}

type ControllerActionCancelContainerUpgrade struct {
	SessionID string `json:"session_id"`
}

// ControllerActionStartReview reviews the turn this session just finished.
type ControllerActionStartReview struct {
	SessionID string `json:"session_id"`
}

type ControllerActionRemoveQueuedPrompt struct {
	SessionID string `json:"session_id"`
	QueueID   string `json:"queue_id"`
}

// ControllerActionRespondElicitation answers one of the session's pending
// form questions.
type ControllerActionRespondElicitation struct {
	SessionID     string                   `json:"session_id"`
	ElicitationID string                   `json:"elicitation_id"`
	Response      core.ElicitationResponse `json:"response"`
}

func (ControllerActionPushSubscribe) isControllerAction()                  {}
func (ControllerActionPushRenew) isControllerAction()                      {}
func (ControllerActionPushUnsubscribe) isControllerAction()                {}
func (ControllerActionPushTest) isControllerAction()                       {}
func (ControllerActionDismissNotification) isControllerAction()            {}
func (ControllerActionSetSessionNotificationsIgnored) isControllerAction() {}
func (ControllerActionRecordOperatorActivity) isControllerAction()         {}
func (ControllerActionSetOperatorAway) isControllerAction()                {}
func (ControllerActionTurnControl) isControllerAction()                    {}
func (ControllerActionNew) isControllerAction()                            {}
func (ControllerActionRename) isControllerAction()                         {}
func (ControllerActionInterruptTurn) isControllerAction()                  {}
func (ControllerActionSetConfig) isControllerAction()                      {}
func (ControllerActionSetPlanMode) isControllerAction()                    {}
func (ControllerActionChangeWorkspace) isControllerAction()                {}
func (ControllerActionSetContainerSettings) isControllerAction()           {}
func (ControllerActionRestart) isControllerAction()                        {}
func (ControllerActionUpgradeContainer) isControllerAction()               {}
func (ControllerActionInterruptAll) isControllerAction()                   {}
func (ControllerActionRefreshQuota) isControllerAction()                   {}
func (ControllerActionCheckAvailability) isControllerAction()              {}
func (ControllerActionRefreshCapacity) isControllerAction()                {}
func (ControllerActionResume) isControllerAction()                         {}
func (ControllerActionMove) isControllerAction()                           {}
func (ControllerActionOpen) isControllerAction()                           {}
func (ControllerActionPrompt) isControllerAction()                         {}
func (ControllerActionRunShell) isControllerAction()                       {}
func (ControllerActionCancelShell) isControllerAction()                    {}
func (ControllerActionSuspend) isControllerAction()                        {}
func (ControllerActionDestroy) isControllerAction()                        {}
func (ControllerActionCancel) isControllerAction()                         {}
func (ControllerActionCancelContainerUpgrade) isControllerAction()         {}
func (ControllerActionStartReview) isControllerAction()                    {}
func (ControllerActionRemoveQueuedPrompt) isControllerAction()             {}
func (ControllerActionRespondElicitation) isControllerAction()             {}

// MarshalJSON writes the serde-tagged form of each variant (`action` in
// kebab-case).
func (v ControllerActionPushSubscribe) MarshalJSON() ([]byte, error) {
	type plain ControllerActionPushSubscribe
	return controllerActionJSON("push-subscribe", plain(v))
}
func (v ControllerActionPushRenew) MarshalJSON() ([]byte, error) {
	type plain ControllerActionPushRenew
	return controllerActionJSON("push-renew", plain(v))
}
func (v ControllerActionPushUnsubscribe) MarshalJSON() ([]byte, error) {
	type plain ControllerActionPushUnsubscribe
	return controllerActionJSON("push-unsubscribe", plain(v))
}
func (v ControllerActionPushTest) MarshalJSON() ([]byte, error) {
	type plain ControllerActionPushTest
	return controllerActionJSON("push-test", plain(v))
}
func (v ControllerActionDismissNotification) MarshalJSON() ([]byte, error) {
	type plain ControllerActionDismissNotification
	return controllerActionJSON("dismiss-notification", plain(v))
}
func (v ControllerActionSetSessionNotificationsIgnored) MarshalJSON() ([]byte, error) {
	type plain ControllerActionSetSessionNotificationsIgnored
	return controllerActionJSON("set-session-notifications-ignored", plain(v))
}
func (v ControllerActionRecordOperatorActivity) MarshalJSON() ([]byte, error) {
	type plain ControllerActionRecordOperatorActivity
	return controllerActionJSON("record-operator-activity", plain(v))
}
func (v ControllerActionSetOperatorAway) MarshalJSON() ([]byte, error) {
	type plain ControllerActionSetOperatorAway
	return controllerActionJSON("set-operator-away", plain(v))
}
func (v ControllerActionTurnControl) MarshalJSON() ([]byte, error) {
	type plain ControllerActionTurnControl
	return controllerActionJSON("turn-control", plain(v))
}
func (v ControllerActionNew) MarshalJSON() ([]byte, error) {
	type plain ControllerActionNew
	return controllerActionJSON("new", plain(v))
}
func (v ControllerActionRename) MarshalJSON() ([]byte, error) {
	type plain ControllerActionRename
	return controllerActionJSON("rename", plain(v))
}
func (v ControllerActionInterruptTurn) MarshalJSON() ([]byte, error) {
	type plain ControllerActionInterruptTurn
	return controllerActionJSON("interrupt-turn", plain(v))
}
func (v ControllerActionSetConfig) MarshalJSON() ([]byte, error) {
	type plain ControllerActionSetConfig
	return controllerActionJSON("set-config", plain(v))
}
func (v ControllerActionSetPlanMode) MarshalJSON() ([]byte, error) {
	type plain ControllerActionSetPlanMode
	return controllerActionJSON("set-plan-mode", plain(v))
}
func (v ControllerActionChangeWorkspace) MarshalJSON() ([]byte, error) {
	type plain ControllerActionChangeWorkspace
	return controllerActionJSON("change-workspace", plain(v))
}
func (v ControllerActionSetContainerSettings) MarshalJSON() ([]byte, error) {
	type plain ControllerActionSetContainerSettings
	return controllerActionJSON("set-container-settings", plain(v))
}
func (v ControllerActionRestart) MarshalJSON() ([]byte, error) {
	type plain ControllerActionRestart
	return controllerActionJSON("restart", plain(v))
}
func (v ControllerActionUpgradeContainer) MarshalJSON() ([]byte, error) {
	type plain ControllerActionUpgradeContainer
	return controllerActionJSON("upgrade-container", plain(v))
}
func (v ControllerActionInterruptAll) MarshalJSON() ([]byte, error) {
	type plain ControllerActionInterruptAll
	return controllerActionJSON("interrupt-all", plain(v))
}
func (v ControllerActionRefreshQuota) MarshalJSON() ([]byte, error) {
	type plain ControllerActionRefreshQuota
	return controllerActionJSON("refresh-quota", plain(v))
}
func (v ControllerActionCheckAvailability) MarshalJSON() ([]byte, error) {
	type plain ControllerActionCheckAvailability
	return controllerActionJSON("check-availability", plain(v))
}
func (v ControllerActionRefreshCapacity) MarshalJSON() ([]byte, error) {
	type plain ControllerActionRefreshCapacity
	return controllerActionJSON("refresh-capacity", plain(v))
}
func (v ControllerActionResume) MarshalJSON() ([]byte, error) {
	type plain ControllerActionResume
	return controllerActionJSON("resume", plain(v))
}
func (v ControllerActionMove) MarshalJSON() ([]byte, error) {
	type plain ControllerActionMove
	return controllerActionJSON("move", plain(v))
}
func (v ControllerActionOpen) MarshalJSON() ([]byte, error) {
	type plain ControllerActionOpen
	return controllerActionJSON("open", plain(v))
}
func (v ControllerActionPrompt) MarshalJSON() ([]byte, error) {
	type plain ControllerActionPrompt
	return controllerActionJSON("prompt", plain(v))
}
func (v ControllerActionRunShell) MarshalJSON() ([]byte, error) {
	type plain ControllerActionRunShell
	return controllerActionJSON("run-shell", plain(v))
}
func (v ControllerActionCancelShell) MarshalJSON() ([]byte, error) {
	type plain ControllerActionCancelShell
	return controllerActionJSON("cancel-shell", plain(v))
}
func (v ControllerActionSuspend) MarshalJSON() ([]byte, error) {
	type plain ControllerActionSuspend
	return controllerActionJSON("suspend", plain(v))
}

// MarshalJSON fails: the variant is `#[serde(skip)]`.
func (v ControllerActionDestroy) MarshalJSON() ([]byte, error) {
	panic("unported: mj-server/src/server/actions.rs ControllerAction::Destroy serialize (skipped variant)")
}
func (v ControllerActionCancel) MarshalJSON() ([]byte, error) {
	type plain ControllerActionCancel
	return controllerActionJSON("cancel", plain(v))
}
func (v ControllerActionCancelContainerUpgrade) MarshalJSON() ([]byte, error) {
	type plain ControllerActionCancelContainerUpgrade
	return controllerActionJSON("cancel-container-upgrade", plain(v))
}
func (v ControllerActionStartReview) MarshalJSON() ([]byte, error) {
	type plain ControllerActionStartReview
	return controllerActionJSON("start-review", plain(v))
}
func (v ControllerActionRemoveQueuedPrompt) MarshalJSON() ([]byte, error) {
	type plain ControllerActionRemoveQueuedPrompt
	return controllerActionJSON("remove-queued-prompt", plain(v))
}
func (v ControllerActionRespondElicitation) MarshalJSON() ([]byte, error) {
	type plain ControllerActionRespondElicitation
	return controllerActionJSON("respond-elicitation", plain(v))
}

// ViewerPromptImage is one image a phone attached to a prompt. Legacy callers
// may send inline base64 data; the server normalizes it into an attachment
// before dispatch. Rust: deny_unknown_fields.
type ViewerPromptImage struct {
	// DataBase64 is the legacy inline image bytes. New browser uploads and
	// normalized inline prompts carry an attachment reference and leave this
	// empty.
	DataBase64 string `json:"data_base64" serde:"default"`
	MimeType   string `json:"mime_type"`
	Width      uint32 `json:"width"`
	Height     uint32 `json:"height"`
	// Attachment is the session-scoped, immutable image bytes. The worker
	// resolves this just before dispatch, keeping browser actions and durable
	// commands small.
	Attachment *core.AttachmentRef `json:"attachment,omitempty" serde:"default"`
}

// ActionOutcome is the controller's answer to one phone action.
//
// The answer means "accepted", not "finished": provisioning, resume and close
// run for minutes, and a phone on a mobile network drops a request held open
// that long. How the action then goes travels in snapshots: session state,
// queued prompts, transcripts, and `has_error`.
//
// Only the outcome crosses this boundary. The controller's own failure text
// names profile homes, project paths and SSH hosts, so it stays on the
// controller. A caller therefore gets one of two things: a Refusal, whose
// sentence was written for it at the place the failure was produced, or a
// generic internal failure carrying a reference that also appears in the
// daemon log.
type ActionOutcome interface {
	isActionOutcome()
	// SessionID is the published session id, when this outcome carries one.
	SessionID() *string
	// rejection is the reply an outcome owes the phone, or nil when it was
	// accepted.
	rejection() *apiError
}

// ActionOutcomeAccepted: admitted and now running; watch the snapshot for what
// happens next.
//
// A `new` action carries the published session id, which is the only way its
// caller learns what it just created. Notice is something the caller should
// tell the person about what was created, such as review being turned off for
// it.
type ActionOutcomeAccepted struct {
	ID     *string
	Notice *string
}

// ActionOutcomeSessionBusy: this session already has an operation running.
type ActionOutcomeSessionBusy struct{}

// ActionOutcomeNotCancellable: a cancel found no operation to cancel.
type ActionOutcomeNotCancellable struct{}

// ActionOutcomeRefused: the action was refused for a reason the caller can
// act on, and the refusal says what it is.
type ActionOutcomeRefused struct{ Refusal core.Refusal }

// ActionOutcomeFailed: the controller could not start the action, for a
// reason that stays server-side. Reference is logged with the failure, so the
// person who owns the daemon can find the entry that explains it.
type ActionOutcomeFailed struct{ Reference string }

func (ActionOutcomeAccepted) isActionOutcome()       {}
func (ActionOutcomeSessionBusy) isActionOutcome()    {}
func (ActionOutcomeNotCancellable) isActionOutcome() {}
func (ActionOutcomeRefused) isActionOutcome()        {}
func (ActionOutcomeFailed) isActionOutcome()         {}

// AcceptedOutcome is admitted, with no session id to report.
func AcceptedOutcome() ActionOutcome { return ActionOutcomeAccepted{} }

func (o ActionOutcomeAccepted) SessionID() *string     { return o.ID }
func (ActionOutcomeSessionBusy) SessionID() *string    { return nil }
func (ActionOutcomeNotCancellable) SessionID() *string { return nil }
func (ActionOutcomeRefused) SessionID() *string        { return nil }
func (ActionOutcomeFailed) SessionID() *string         { return nil }

func (ActionOutcomeAccepted) rejection() *apiError { return nil }
func (ActionOutcomeSessionBusy) rejection() *apiError {
	panic("unported: mj-server/src/server/actions.rs ActionOutcome::rejection")
}
func (ActionOutcomeNotCancellable) rejection() *apiError {
	panic("unported: mj-server/src/server/actions.rs ActionOutcome::rejection")
}
func (ActionOutcomeRefused) rejection() *apiError {
	panic("unported: mj-server/src/server/actions.rs ActionOutcome::rejection")
}
func (ActionOutcomeFailed) rejection() *apiError {
	panic("unported: mj-server/src/server/actions.rs ActionOutcome::rejection")
}

// ControllerRequest is one action with the channel its outcome returns on.
type ControllerRequest struct {
	Action ControllerAction
	Reply  *sessionruntime.OneshotSender[ActionOutcome]
}

// CreateBundleResponse answers a bundle creation.
type CreateBundleResponse struct {
	BundleID string             `json:"bundle_id"`
	Project  *core.SavedProject `json:"project,omitempty"`
}

// BundleFailure is a safe failure class for bundle creation. Detailed
// controller errors stay in daemon logs; a browser only needs to know whether
// to fix its source or report a server-side failure.
type BundleFailure interface{ isBundleFailure() }

type BundleFailureInvalidSource struct{}
type BundleFailureRefused struct{ Refusal core.Refusal }
type BundleFailureController struct{}

func (BundleFailureInvalidSource) isBundleFailure() {}
func (BundleFailureRefused) isBundleFailure()       {}
func (BundleFailureController) isBundleFailure()    {}

// PreflightResume is what a resume preflight found.
//
// PreflightResumeReady covers every resume that changes nothing about where
// repository content comes from. PreflightResumeConvertingRawCheckout means
// this resume moves a local checkout into an isolated workspace, and carries
// the preview the person has to confirm. PreflightResumeUnavailable reports
// why the conversion cannot be planned, in the plan's own words, because that
// message says what to do about it (add a remote, commit a submodule) and the
// browser has no other way to learn it.
//
// Wire form: serde's internally tagged enum, `tag = "kind"`, kebab-case;
// DecodePreflightResume reads it.
type PreflightResume interface {
	json.Marshaler
	isPreflightResume()
}

type PreflightResumeReady struct{}
type PreflightResumeConvertingRawCheckout struct {
	Preview *core.RawConversionPreview `json:"preview"`
}
type PreflightResumeUnavailable struct {
	Detail string `json:"detail"`
}

func (PreflightResumeReady) isPreflightResume()                 {}
func (PreflightResumeConvertingRawCheckout) isPreflightResume() {}
func (PreflightResumeUnavailable) isPreflightResume()           {}

// MarshalJSON writes the serde-tagged form (`{"kind":"ready"}`,
// `"converting-raw-checkout"`, `"unavailable"`).
func (PreflightResumeReady) MarshalJSON() ([]byte, error) { return []byte(`{"kind":"ready"}`), nil }
func (v PreflightResumeConvertingRawCheckout) MarshalJSON() ([]byte, error) {
	type plain PreflightResumeConvertingRawCheckout
	return preflightResumeJSON("converting-raw-checkout", plain(v))
}
func (v PreflightResumeUnavailable) MarshalJSON() ([]byte, error) {
	type plain PreflightResumeUnavailable
	return preflightResumeJSON("unavailable", plain(v))
}

func preflightResumeJSON(tag string, fields any) ([]byte, error) {
	panic("unported: mj-server/src/server/actions.rs PreflightResume::serialize")
}

// DecodePreflightResume decodes the wire form of a PreflightResume.
func DecodePreflightResume(data []byte) (PreflightResume, error) {
	panic("unported: mj-server/src/server/actions.rs PreflightResume::deserialize")
}

// PreflightFailure is why a preflight failed: the requested bare directory is
// unusable, an isolated repository lacks a usable network source, or the
// controller-side check itself could not complete. The HTTP surface keeps
// those outcomes distinct without carrying filesystem, Git, or SSH details to
// the phone.
type PreflightFailure interface{ isPreflightFailure() }

type PreflightFailureTerminal struct{ Message string }
type PreflightFailureInvalidMount struct{}
type PreflightFailureValidation struct{}

// PreflightFailureInvalidRepository: a configured isolated-session
// repository cannot be used as a network source. The detail is safe for the
// phone and tells the person how to choose the supported raw-local path
// instead.
type PreflightFailureInvalidRepository struct{ Detail string }
type PreflightFailureController struct{ Message string }

func (PreflightFailureTerminal) isPreflightFailure()          {}
func (PreflightFailureInvalidMount) isPreflightFailure()      {}
func (PreflightFailureValidation) isPreflightFailure()        {}
func (PreflightFailureInvalidRepository) isPreflightFailure() {}
func (PreflightFailureController) isPreflightFailure()        {}

// ViewerClientState is one viewer's draft and read frontier for a session.
// Rust: deny_unknown_fields.
type ViewerClientState struct {
	Draft               string `json:"draft"`
	ThroughEventOrdinal uint64 `json:"through_event_ordinal"`
}

// ViewerPromptHistory is the answer of a prompt-history search. Rust:
// deny_unknown_fields.
type ViewerPromptHistory struct {
	Entries []string `json:"entries"`
	// Truncated is whether the search stopped before it ran out of history, so
	// a phone can say the answer is partial rather than presenting it as
	// complete.
	Truncated bool `json:"truncated"`
}

// BackgroundTaskStopFailure is why a background task stop was refused.
type BackgroundTaskStopFailure int

const (
	// BackgroundTaskStopFailureSessionUnavailable: the session manager could
	// not resolve the live session handle.
	BackgroundTaskStopFailureSessionUnavailable BackgroundTaskStopFailure = iota
	// BackgroundTaskStopFailureProvider: the provider or relay rejected the
	// stop request.
	BackgroundTaskStopFailureProvider
	// BackgroundTaskStopFailureInternal: the stop task itself failed before
	// reaching the provider.
	BackgroundTaskStopFailureInternal
)

// turnReviewRemoved is what a public request that asks for per-turn review is
// told. Stored actions that still say `turn` read as `push` instead.
const turnReviewRemoved = "Per-turn review was removed. Use review.mode \"push\", or omit review to review before push when reviewers are configured."

// deserializeNullAsEmpty reads a JSON string, or `null` as the empty string.
func deserializeNullAsEmpty(data []byte) (string, error) {
	panic("unported: mj-server/src/server/actions.rs deserialize_null_as_empty")
}

// deserializeSessionReview reads the review member of a stored action: a
// legacy `turn` still loads (as `push`), so an accepted request survives an
// upgrade.
func deserializeSessionReview(data []byte) (core.SessionReview, error) {
	panic("unported: mj-server/src/server/actions.rs deserialize_session_review")
}

// deserializeAPISessionReview reads the review member of a public request.
// Public requests accept only current reviewer fields; the durable action
// reader above still loads an accepted legacy request after an upgrade.
func deserializeAPISessionReview(data []byte) (core.SessionReview, error) {
	panic("unported: mj-server/src/server/actions.rs deserialize_api_session_review")
}

// LifecycleFailureMessage renders only trusted boundary guidance; raw
// diagnostic chains stay in logs.
func LifecycleFailureMessage(prefix string, refusal *core.Refusal, reason *sessiontypes.LifecycleFailureReason, reference string) string {
	panic("unported: mj-server/src/server/actions.rs lifecycle_failure_message")
}
