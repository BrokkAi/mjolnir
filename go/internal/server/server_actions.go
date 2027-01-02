// Port of mj-server/src/server/actions.rs.

package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// IsTurnControlCommand reports whether a relay command is one the turn-control
// action may carry.
func IsTurnControlCommand(command core.RelayCommand) bool {
	switch command.(type) {
	case core.RelayCommandSteer, core.RelayCommandApplyQueuedFor, core.RelayCommandCancelTurnFor,
		core.RelayCommandCancelTurnTarget, core.RelayCommandResolveSteering:
		return true
	default:
		return false
	}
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
//
//sumtype:decl
type ControllerAction interface {
	json.Marshaler
	isControllerAction()
}

// DecodeControllerAction decodes the wire form of a ControllerAction: a JSON
// object whose `action` member names the variant, refusing an unknown member
// and an unknown or skipped variant as serde does.
func DecodeControllerAction(data []byte) (ControllerAction, error) {
	members, tag, err := decodeTaggedObject(data, "action", "ControllerAction")
	if err != nil {
		return nil, err
	}
	decode, ok := controllerActionDecoders[tag]
	if !ok {
		return nil, serdeUnknownVariantError(tag, controllerActionTags())
	}
	return decode(members)
}

// controllerActionTags are the variant names serde lists for an unknown one,
// in declaration order. The skipped `destroy` variant is not among them.
func controllerActionTags() []string {
	return []string{
		"push-subscribe", "push-renew", "push-unsubscribe", "push-test",
		"dismiss-notification", "priority-action", "set-session-notifications-ignored",
		"record-operator-activity", "set-operator-away", "turn-control", "new",
		"rename", "interrupt-turn", "set-config", "set-plan-mode",
		"change-workspace", "set-container-settings", "restart",
		"upgrade-container", "interrupt-all", "refresh-quota",
		"check-availability", "refresh-capacity", "resume", "move", "open",
		"prompt", "run-shell", "cancel-shell", "suspend", "cancel",
		"cancel-container-upgrade", "start-review", "remove-queued-prompt",
		"respond-elicitation", "respond-decision", "ask-decision-question",
		"dismiss-launch-failure",
	}
}

// serdeUnknownVariantError is serde's error for an enum tag it does not know.
func serdeUnknownVariantError(variant string, expected []string) error {
	quoted := make([]string, len(expected))
	for i, name := range expected {
		quoted[i] = "`" + name + "`"
	}
	switch len(quoted) {
	case 1:
		return fmt.Errorf("unknown variant `%s`, expected %s", variant, quoted[0])
	case 2:
		return fmt.Errorf("unknown variant `%s`, expected %s or %s", variant, quoted[0], quoted[1])
	}
	return fmt.Errorf("unknown variant `%s`, expected one of %s", variant, strings.Join(quoted, ", "))
}

// taggedMembers are the members of an internally tagged object other than its
// tag, as raw JSON.
type taggedMembers map[string]json.RawMessage

// decodeTaggedObject reads an internally tagged enum value: an object whose
// tag member names the variant. It returns the other members.
func decodeTaggedObject(data []byte, tagName, enumName string) (taggedMembers, string, error) {
	var members map[string]json.RawMessage
	if err := json.Unmarshal(data, &members); err != nil || members == nil {
		return nil, "", fmt.Errorf("invalid type: %s, expected internally tagged enum %s", jsonKindDescription(data), enumName)
	}
	rawTag, ok := members[tagName]
	if !ok {
		return nil, "", fmt.Errorf("missing field `%s`", tagName)
	}
	var tag string
	if err := json.Unmarshal(rawTag, &tag); err != nil {
		return nil, "", fmt.Errorf("invalid type: %s, expected variant identifier", jsonKindDescription(rawTag))
	}
	delete(members, tagName)
	return members, tag, nil
}

// jsonKindDescription is serde's `Unexpected` text for a JSON value.
func jsonKindDescription(data []byte) string {
	text := strings.TrimSpace(string(data))
	switch {
	case text == "null":
		return "unit value"
	case text == "true" || text == "false":
		return "boolean `" + text + "`"
	case strings.HasPrefix(text, "["):
		return "sequence"
	case strings.HasPrefix(text, "{"):
		return "map"
	case strings.HasPrefix(text, `"`):
		var value string
		if err := json.Unmarshal(data, &value); err == nil {
			return "string " + strconv.Quote(value)
		}
		return "string"
	case strings.ContainsAny(text, ".eE"):
		return "floating point `" + text + "`"
	}
	return "integer `" + text + "`"
}

// rest is the members as an object for the variant's own struct decode.
func (m taggedMembers) rest(taken ...string) ([]byte, error) {
	remaining := make(map[string]json.RawMessage, len(m))
	for name, value := range m {
		if !slices.Contains(taken, name) {
			remaining[name] = value
		}
	}
	return json.Marshal(remaining)
}

// decodeActionStruct decodes a variant whose members are all plain.
func decodeActionStruct[T ControllerAction](members taggedMembers) (ControllerAction, error) {
	data, err := members.rest()
	if err != nil {
		return nil, err
	}
	var value T
	if err := core.SerdeDecodeStruct(data, &value, true); err != nil {
		return nil, err
	}
	return value, nil
}

// decodeActionWith decodes a variant that has members of an interface type: the
// named members are read by decode, the others by the struct's own decode, and
// the variant is rebuilt from both.
func decodeActionWith[T ControllerAction](members taggedMembers, taken []string, assign func(value *T, taken map[string]json.RawMessage) error) (ControllerAction, error) {
	data, err := members.rest(taken...)
	if err != nil {
		return nil, err
	}
	var value T
	if err := core.SerdeDecodeStruct(data, &value, true); err != nil {
		return nil, err
	}
	extracted := map[string]json.RawMessage{}
	for _, name := range taken {
		if raw, ok := members[name]; ok {
			extracted[name] = raw
		}
	}
	if err := assign(&value, extracted); err != nil {
		return nil, err
	}
	return value, nil
}

func isJSONNull(raw json.RawMessage) bool { return strings.TrimSpace(string(raw)) == "null" }

var controllerActionDecoders = map[string]func(members taggedMembers) (ControllerAction, error){
	"push-subscribe":                    decodeActionStruct[ControllerActionPushSubscribe],
	"push-renew":                        decodeActionStruct[ControllerActionPushRenew],
	"push-unsubscribe":                  decodeActionStruct[ControllerActionPushUnsubscribe],
	"push-test":                         decodeActionStruct[ControllerActionPushTest],
	"priority-action":                   decodeActionStruct[ControllerActionPriorityAction],
	"set-session-notifications-ignored": decodeActionStruct[ControllerActionSetSessionNotificationsIgnored],
	"record-operator-activity":          decodeActionStruct[ControllerActionRecordOperatorActivity],
	"set-operator-away":                 decodeActionStruct[ControllerActionSetOperatorAway],
	"rename":                            decodeActionStruct[ControllerActionRename],
	"interrupt-turn":                    decodeActionStruct[ControllerActionInterruptTurn],
	"set-config":                        decodeActionStruct[ControllerActionSetConfig],
	"set-plan-mode":                     decodeActionStruct[ControllerActionSetPlanMode],
	"change-workspace":                  decodeActionStruct[ControllerActionChangeWorkspace],
	"restart":                           decodeActionStruct[ControllerActionRestart],
	"upgrade-container":                 decodeActionStruct[ControllerActionUpgradeContainer],
	"interrupt-all":                     decodeActionStruct[ControllerActionInterruptAll],
	"refresh-quota":                     decodeActionStruct[ControllerActionRefreshQuota],
	"check-availability":                decodeActionStruct[ControllerActionCheckAvailability],
	"refresh-capacity":                  decodeActionStruct[ControllerActionRefreshCapacity],
	"open":                              decodeActionStruct[ControllerActionOpen],
	"prompt":                            decodeActionStruct[ControllerActionPrompt],
	"run-shell":                         decodeActionStruct[ControllerActionRunShell],
	"cancel-shell":                      decodeActionStruct[ControllerActionCancelShell],
	"suspend":                           decodeActionStruct[ControllerActionSuspend],
	"cancel":                            decodeActionStruct[ControllerActionCancel],
	"cancel-container-upgrade":          decodeActionStruct[ControllerActionCancelContainerUpgrade],
	"start-review":                      decodeActionStruct[ControllerActionStartReview],
	"remove-queued-prompt":              decodeActionStruct[ControllerActionRemoveQueuedPrompt],
	"respond-elicitation":               decodeActionStruct[ControllerActionRespondElicitation],
	"respond-decision":                  decodeActionStruct[ControllerActionRespondDecision],
	"ask-decision-question":             decodeActionStruct[ControllerActionAskDecisionQuestion],
	"dismiss-launch-failure":            decodeActionStruct[ControllerActionDismissLaunchFailure],
	"dismiss-notification": func(members taggedMembers) (ControllerAction, error) {
		var wire struct {
			SessionID string          `json:"session_id"`
			Target    json.RawMessage `json:"target"`
		}
		data, err := members.rest()
		if err != nil {
			return nil, err
		}
		if err := core.SerdeDecodeStruct(data, &wire, true); err != nil {
			return nil, err
		}
		target, err := core.UnmarshalNotificationDismissal(wire.Target)
		if err != nil {
			return nil, err
		}
		return ControllerActionDismissNotification{SessionID: wire.SessionID, Target: target}, nil
	},
	"turn-control": func(members taggedMembers) (ControllerAction, error) {
		var wire struct {
			SessionID string          `json:"session_id"`
			Command   json.RawMessage `json:"command"`
		}
		data, err := members.rest()
		if err != nil {
			return nil, err
		}
		if err := core.SerdeDecodeStruct(data, &wire, true); err != nil {
			return nil, err
		}
		command, err := core.UnmarshalRelayCommandJSON(wire.Command)
		if err != nil {
			return nil, err
		}
		return ControllerActionTurnControl{SessionID: wire.SessionID, Command: command}, nil
	},
	"new": func(members taggedMembers) (ControllerAction, error) {
		return decodeActionWith(members, []string{"profile_id", "review", "resource_allocation"}, func(value *ControllerActionNew, taken map[string]json.RawMessage) error {
			if raw, ok := taken["profile_id"]; ok {
				profileID, err := deserializeNullAsEmpty(raw)
				if err != nil {
					return err
				}
				value.ProfileID = profileID
			}
			if raw, ok := taken["review"]; ok {
				review, err := deserializeSessionReview(raw)
				if err != nil {
					return err
				}
				value.Review = review
			}
			if raw, ok := taken["resource_allocation"]; ok && !isJSONNull(raw) {
				allocation, err := core.UnmarshalSessionResourceAllocationJSON(raw)
				if err != nil {
					return err
				}
				value.ResourceAllocation = &allocation
			}
			return nil
		})
	},
	"set-container-settings": func(members taggedMembers) (ControllerAction, error) {
		return decodeActionWith(members, []string{"resource_allocation"}, func(value *ControllerActionSetContainerSettings, taken map[string]json.RawMessage) error {
			if raw, ok := taken["resource_allocation"]; ok && !isJSONNull(raw) {
				allocation, err := core.UnmarshalSessionResourceAllocationJSON(raw)
				if err != nil {
					return err
				}
				value.ResourceAllocation = &allocation
			}
			return nil
		})
	},
	"resume": func(members taggedMembers) (ControllerAction, error) {
		return decodeActionWith(members, []string{"resource_allocation"}, func(value *ControllerActionResume, taken map[string]json.RawMessage) error {
			if raw, ok := taken["resource_allocation"]; ok && !isJSONNull(raw) {
				allocation, err := core.UnmarshalSessionResourceAllocationJSON(raw)
				if err != nil {
					return err
				}
				value.ResourceAllocation = &allocation
			}
			return nil
		})
	},
	"move": func(members taggedMembers) (ControllerAction, error) {
		return decodeActionWith(members, []string{"request"}, func(value *ControllerActionMove, taken map[string]json.RawMessage) error {
			raw, ok := taken["request"]
			if !ok {
				return errors.New("missing field `request`")
			}
			var request core.MoveSessionRequest
			if err := json.Unmarshal(raw, &request); err != nil {
				return err
			}
			value.Request = &request
			return nil
		})
	},
}

// controllerActionJSON writes `{"action": tag, ...fields}` for a variant's
// plain struct.
func controllerActionJSON(tag string, fields any) ([]byte, error) {
	return taggedJSON("action", tag, fields)
}

// taggedJSON writes serde's internally tagged form: the tag member first,
// then the variant's own members.
func taggedJSON(tagName, tag string, fields any) ([]byte, error) {
	body, err := core.SerdeJSON(fields)
	if err != nil {
		return nil, err
	}
	head, err := core.SerdeJSON(map[string]string{tagName: tag})
	if err != nil {
		return nil, err
	}
	if string(body) == "{}" {
		return head, nil
	}
	out := make([]byte, 0, len(head)+len(body))
	out = append(out, head[:len(head)-1]...)
	out = append(out, ',')
	return append(out, body[1:]...), nil
}

type ControllerActionPushSubscribe struct {
	Subscription store.Subscription `json:"subscription"`
	// Language is the language the request asked for, which the device's
	// notifications are worded in.
	Language l10n.Language `json:"-"`
}

type ControllerActionPushRenew struct {
	OldEndpoint  string             `json:"old_endpoint"`
	Subscription store.Subscription `json:"subscription"`
	// Language is as in ControllerActionPushSubscribe.
	Language l10n.Language `json:"-"`
}

type ControllerActionPushUnsubscribe struct {
	Endpoint string `json:"endpoint"`
}

type ControllerActionPushTest struct {
	Endpoint string `json:"endpoint"`
}

type ControllerActionPriorityAction struct {
	PriorityAction core.PriorityActionRequest `json:"priority_action"`
}

type ControllerActionDismissNotification struct {
	SessionID string                     `json:"session_id"`
	Target    core.NotificationDismissal `json:"target"`
}

type ControllerActionSetSessionNotificationsIgnored struct {
	SessionID string `json:"session_id"`
	core.NotificationIgnoreChange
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
	CreateCommand  *store.CreateCommand     `json:"-"`
	InitialStartup []store.StartupStepEntry `json:"-"`
	StartupGroup   *string                  `json:"-"`
	// Preparation ends with the HTTP request or server shutdown. Once
	// registered, the session belongs to the daemon.
	Preparation  context.Context `json:"-"`
	LaunchConfig *core.Config    `json:"-"`
	// DirectoryLaunch asks the daemon to bind ProjectDirectory at admission.
	// An empty DiscoveredSource uses the local checkout as the source.
	DirectoryLaunch  bool   `json:"-"`
	DiscoveredSource string `json:"-"`
	// GitURLCredentialsRemoved records removal during project discovery.
	GitURLCredentialsRemoved bool              `json:"-"`
	DelegationFallback       bool              `json:"-"`
	ExpectedHarness          *core.HarnessKind `json:"-"`
	// ContainerSizeOverride is the CPU count or memory limit an API caller
	// named without the other; the default size supplies the rest. Never set
	// together with ResourceAllocation.
	ContainerSizeOverride core.ContainerSizeOverride `json:"-"`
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
	// WorkCompleteIgnored starts with answers and work completions ignored
	// in Decisions.
	WorkCompleteIgnored bool `json:"work_complete_ignored,omitempty" serde:"default"`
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
	// ResourceAllocation is the container size the person chose. Omitted
	// takes the default size, which the daemon resolves when it admits the
	// launch.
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
	// ProjectDirectory is the existing directory on the session's target to
	// resume an attached session in after its own directory was deleted.
	// Absent for every other Resume.
	ProjectDirectory        *string `json:"project_directory,omitempty" serde:"default"`
	RestoreUncommittedEdits bool    `json:"restore_uncommitted_edits,omitempty" serde:"default"`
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
	CommandID           *string `json:"command_id,omitempty" serde:"default"`
	DismissPriorityItem *string `json:"dismiss_priority_item,omitempty" serde:"default"`
	SessionID           string  `json:"session_id"`
	Text                string  `json:"text"`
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
	SessionID           string              `json:"session_id"`
	Interrupt           bool                `json:"interrupt,omitempty" serde:"default"`
	DiscardUntracked    core.DiscardConsent `json:"discard_untracked" serde:"default"`
	AbortOperations     core.DiscardConsent `json:"abort_operations" serde:"default"`
	WithoutCheckpoint   bool                `json:"without_checkpoint" serde:"default"`
	ConfirmNoCheckpoint bool                `json:"confirm_no_checkpoint,omitempty" serde:"default"`
	HistoryOnly         bool                `json:"history_only,omitempty" serde:"default"`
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

type ControllerActionAskDecisionQuestion struct {
	SessionID  string `json:"session_id"`
	DecisionID string `json:"decision_id"`
	RequestID  string `json:"request_id"`
	Question   string `json:"question"`
}

func (ControllerActionAskDecisionQuestion) isControllerAction() {}
func (v ControllerActionAskDecisionQuestion) MarshalJSON() ([]byte, error) {
	type plain ControllerActionAskDecisionQuestion
	return controllerActionJSON("ask-decision-question", plain(v))
}

// ControllerActionDismissLaunchFailure is a person's dismissal of one browser
// launch-failure alert. ID is ViewerLaunchFailure.ID.
type ControllerActionDismissLaunchFailure struct {
	ID string `json:"id"`
}

func (ControllerActionDismissLaunchFailure) isControllerAction() {}
func (v ControllerActionDismissLaunchFailure) MarshalJSON() ([]byte, error) {
	type plain ControllerActionDismissLaunchFailure
	return controllerActionJSON("dismiss-launch-failure", plain(v))
}

type ControllerActionRespondDecision struct {
	SessionID  string                    `json:"session_id"`
	DecisionID string                    `json:"decision_id"`
	Kind       core.DecisionResponseKind `json:"kind"`
	OptionID   string                    `json:"option_id,omitempty"`
	Note       string                    `json:"note,omitempty"`
}

func (ControllerActionRespondDecision) isControllerAction() {}
func (v ControllerActionRespondDecision) MarshalJSON() ([]byte, error) {
	type plain ControllerActionRespondDecision
	return controllerActionJSON("respond-decision", plain(v))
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
func (ControllerActionPriorityAction) isControllerAction()                 {}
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
func (v ControllerActionPriorityAction) MarshalJSON() ([]byte, error) {
	type plain ControllerActionPriorityAction
	return controllerActionJSON("priority-action", plain(v))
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
	return nil, errors.New("the enum variant ControllerAction::Destroy cannot be serialized")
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
// controller. A caller therefore gets one of three things: a Refusal, whose
// sentence was written for it at the place the failure was produced, the
// sentence for a daemon service that is not running, or a generic internal
// failure carrying a reference that also appears in the daemon log.
//
//sumtype:decl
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
// caller learns what it just created. New and Move can include notices
// about the accepted action, localized by the route (NoticeIn).
type ActionOutcomeAccepted struct {
	ID      *string
	Notices []l10n.Message
}

// NoticeIn is the notices in l's language, one per line, or nil for none.
func (o ActionOutcomeAccepted) NoticeIn(l l10n.Localizer) *string {
	return noticesIn(o.Notices, l)
}

func noticesIn(notices []l10n.Message, l l10n.Localizer) *string {
	if len(notices) == 0 {
		return nil
	}
	lines := make([]string, 0, len(notices))
	for _, notice := range notices {
		lines = append(lines, notice.In(l))
	}
	joined := strings.Join(lines, "\n")
	return &joined
}

// ActionOutcomeSessionBusy: this session already has an operation running.
type ActionOutcomeSessionBusy struct{}

// ActionOutcomeNotCancellable: a cancel found no operation to cancel.
type ActionOutcomeNotCancellable struct{}

// ActionOutcomeRefused: the action was refused for a reason the caller can
// act on, and the refusal says what it is.
type ActionOutcomeRefused struct{ Refusal core.Refusal }

// ActionOutcomeUnavailable means a daemon service the action needs is
// not running. Words names it in the reader's language.
type ActionOutcomeUnavailable struct{ Words l10n.Message }

// ActionOutcomeFailed: the controller could not start the action, for a
// reason that stays server-side. Reference is logged with the failure, so the
// person who owns the daemon can find the entry that explains it.
type ActionOutcomeFailed struct{ Reference string }

func (ActionOutcomeAccepted) isActionOutcome()       {}
func (ActionOutcomeSessionBusy) isActionOutcome()    {}
func (ActionOutcomeNotCancellable) isActionOutcome() {}
func (ActionOutcomeRefused) isActionOutcome()        {}
func (ActionOutcomeUnavailable) isActionOutcome()    {}
func (ActionOutcomeFailed) isActionOutcome()         {}

// AcceptedOutcome is admitted, with no session id to report.
func AcceptedOutcome() ActionOutcome { return ActionOutcomeAccepted{} }

func (o ActionOutcomeAccepted) SessionID() *string     { return o.ID }
func (ActionOutcomeSessionBusy) SessionID() *string    { return nil }
func (ActionOutcomeNotCancellable) SessionID() *string { return nil }
func (ActionOutcomeRefused) SessionID() *string        { return nil }
func (ActionOutcomeUnavailable) SessionID() *string    { return nil }
func (ActionOutcomeFailed) SessionID() *string         { return nil }

func (ActionOutcomeAccepted) rejection() *apiError { return nil }
func (ActionOutcomeSessionBusy) rejection() *apiError {
	return newApiErrorf(http.StatusConflict, "another operation is already running for this session")
}
func (ActionOutcomeNotCancellable) rejection() *apiError {
	return newApiErrorf(http.StatusConflict, "the session has no cancellable operation")
}

// rejection: a refusal is a precondition the caller can fix, so it answers 4xx
// with the sentence written for it: 409 for a state that has to change first,
// 422 for a request naming something unusable. A handoff refusal is the
// handoff failure instead (apiErrorWording).
func (o ActionOutcomeRefused) rejection() *apiError {
	status := http.StatusUnprocessableEntity
	if o.Refusal.Kind() == core.RefusalKindPrecondition {
		status = http.StatusConflict
	}
	return apiErrorFromRefusal(status, o.Refusal)
}
func (o ActionOutcomeUnavailable) rejection() *apiError {
	return &apiError{status: http.StatusServiceUnavailable, message: o.Words.English(), words: o.Words}
}
func (o ActionOutcomeFailed) rejection() *apiError {
	words := LifecycleFailureWords(l10n.Msg("the controller could not start this action"), nil, nil, o.Reference)
	return &apiError{status: http.StatusInternalServerError, message: words.English(), words: words}
}

// ControllerRequest is one action with the channel its outcome returns on.
type ControllerRequest struct {
	Action ControllerAction
	Reply  *async.OneshotSender[ActionOutcome]
}

// NewControllerQueue releases callers waiting for unread requests when the
// controller drops its receiver. Once dequeued, the controller owns the reply.
func NewControllerQueue(capacity int) (async.MpscSender[ControllerRequest], *async.MpscReceiver[ControllerRequest]) {
	return async.NewMpscWithDrop(capacity, func(req ControllerRequest) { req.Reply.Drop() })
}

// CreateBundleResponse answers a bundle creation.
type CreateBundleResponse struct {
	Notices  []l10n.Message     `json:"-"`
	Notice   *string            `json:"notice,omitempty" serde:"default"`
	BundleID string             `json:"bundle_id"`
	Project  *core.SavedProject `json:"project,omitempty"`
}

// BundleFailure is a safe failure class for bundle creation. Detailed
// controller errors stay in daemon logs; a browser only needs the refusal
// that tells it what to change, or to know the server failed.
//
//sumtype:decl
type BundleFailure interface{ isBundleFailure() }

type BundleFailureRefused struct{ Refusal core.Refusal }
type BundleFailureController struct{}

func (BundleFailureRefused) isBundleFailure()    {}
func (BundleFailureController) isBundleFailure() {}

// PreflightResume is what a resume preflight found.
//
// PreflightResumeReady covers every resume that changes nothing about where
// repository content comes from. PreflightResumeConvertingRawCheckout means
// this resume moves a local checkout into an isolated workspace, and carries
// the preview the person has to confirm. PreflightResumeUnavailable reports
// why the session cannot resume there, in the words of the refusal that says
// what to do about it (choose another target, add a remote, commit a
// submodule), because the browser has no other way to learn it. A check that
// could not complete is not such a reason: it is PreflightFailureController.
//
// Wire form: serde's internally tagged enum, `tag = "kind"`, kebab-case;
// DecodePreflightResume reads it.
//
//sumtype:decl
type PreflightResume interface {
	json.Marshaler
	isPreflightResume()
}

type PreflightResumeReady struct{}
type PreflightResumeConvertingRawCheckout struct {
	Preview *core.RawConversionPreview `json:"preview"`
}

// PreflightResumeMissingDirectory means an attached session's working
// directory is confirmed gone. Resume needs another existing directory on the
// same target (`project_directory`). HasSavedUncommittedEdits says the
// recovery copy holds tracked edits that `restore_uncommitted_edits` may
// apply; Resume verifies the directory first and refuses without changing it.
type PreflightResumeMissingDirectory struct {
	OriginalDirectory        string `json:"original_directory"`
	TargetID                 string `json:"target_id"`
	HasSavedUncommittedEdits bool   `json:"has_saved_uncommitted_edits,omitempty"`
}
type PreflightResumeUnavailable struct {
	Detail string `json:"detail"`
	// Words is Detail for the reader's language to word where the answer is
	// delivered.
	Words l10n.Message `json:"-"`
}

func (PreflightResumeReady) isPreflightResume()                 {}
func (PreflightResumeConvertingRawCheckout) isPreflightResume() {}
func (PreflightResumeUnavailable) isPreflightResume()           {}
func (PreflightResumeMissingDirectory) isPreflightResume()      {}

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

func (v PreflightResumeMissingDirectory) MarshalJSON() ([]byte, error) {
	type plain PreflightResumeMissingDirectory
	return preflightResumeJSON("missing-directory", plain(v))
}

func preflightResumeJSON(tag string, fields any) ([]byte, error) {
	return taggedJSON("kind", tag, fields)
}

// DecodePreflightResume decodes the wire form of a PreflightResume.
func DecodePreflightResume(data []byte) (PreflightResume, error) {
	members, tag, err := decodeTaggedObject(data, "kind", "PreflightResume")
	if err != nil {
		return nil, err
	}
	rest, err := members.rest()
	if err != nil {
		return nil, err
	}
	switch tag {
	case "ready":
		return PreflightResumeReady{}, nil
	case "converting-raw-checkout":
		if _, ok := members["preview"]; !ok {
			return nil, errors.New("missing field `preview`")
		}
		var value PreflightResumeConvertingRawCheckout
		if err := core.SerdeDecodeStruct(rest, &value, false); err != nil {
			return nil, err
		}
		return value, nil
	case "unavailable":
		var value PreflightResumeUnavailable
		if err := core.SerdeDecodeStruct(rest, &value, false); err != nil {
			return nil, err
		}
		return value, nil
	case "missing-directory":
		var value PreflightResumeMissingDirectory
		if err := core.SerdeDecodeStruct(rest, &value, false); err != nil {
			return nil, err
		}
		return value, nil
	}
	return nil, serdeUnknownVariantError(tag, []string{"ready", "converting-raw-checkout", "unavailable", "missing-directory"})
}

// PreflightFailure is why a preflight failed: the requested bare directory is
// unusable, an isolated repository lacks a usable network source, or the
// controller-side check itself could not complete. The HTTP surface keeps
// those outcomes distinct without carrying filesystem, Git, or SSH details to
// the phone.
//
//sumtype:decl
type PreflightFailure interface{ isPreflightFailure() }

// PreflightFailureTerminal carries the original error only for authenticated
// loopback requests, so HTTP can word it in the caller's language.
type PreflightFailureTerminal struct{ Err error }
type PreflightFailureInvalidMount struct{}
type PreflightFailureValidation struct{}
type PreflightFailureInvalidRepository struct{}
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
	// Entries are the matching prompts as written, which picking one puts
	// back in the composer.
	Entries []string `json:"entries"`
	// Drawn is each of Entries as a reader sees it, which the list shows:
	// Drawn[i] is Entries[i] without escape sequences and other draw
	// controls.
	Drawn []string `json:"drawn"`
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
	if isJSONNull(data) {
		return "", nil
	}
	if err := core.SerdeStringLiteralError(data); err != nil {
		return "", err
	}
	var text string
	if err := json.Unmarshal(data, &text); err != nil {
		return "", fmt.Errorf("invalid type: %s, expected a string", jsonKindDescription(data))
	}
	return text, nil
}

// deserializeSessionReview reads the review member of a stored action: a
// legacy `turn` still loads (as `push`), so an accepted request survives an
// upgrade.
func deserializeSessionReview(data []byte) (core.SessionReview, error) {
	if isJSONNull(data) {
		return nil, nil
	}
	switch reviewMode(data) {
	case "inherit", "off", "turn", "push":
	default:
		return nil, errors.New("review.mode must be inherit, off, turn, or push")
	}
	return core.UnmarshalSessionReviewJSON(data)
}

// reviewMode is the `mode` member of a JSON object when it is a string, and ""
// for anything else (`value.get("mode").and_then(Value::as_str)`).
func reviewMode(data []byte) string {
	var object struct {
		Mode json.RawMessage `json:"mode"`
	}
	if err := json.Unmarshal(data, &object); err != nil {
		return ""
	}
	var mode string
	if err := json.Unmarshal(object.Mode, &mode); err != nil {
		return ""
	}
	return mode
}

// deserializeAPISessionReview reads the review member of a public request.
// Public requests accept only current reviewer fields; the durable action
// reader above still loads an accepted legacy request after an upgrade.
func deserializeAPISessionReview(data []byte) (core.SessionReview, error) {
	if isJSONNull(data) {
		return nil, nil
	}
	mode := reviewMode(data)
	if mode == "turn" {
		return nil, errors.New(turnReviewRemoved)
	}
	switch mode {
	case "inherit", "off", "push":
	default:
		return nil, errors.New("review.mode must be inherit, off, or push")
	}
	var members map[string]json.RawMessage
	if err := json.Unmarshal(data, &members); err != nil || members == nil {
		return nil, errors.New("review must be an object")
	}
	for key := range members {
		if key != "mode" && (mode == "off" || key != "reviewers") {
			return nil, errors.New("review accepts only mode and reviewers")
		}
	}
	return core.UnmarshalSessionReviewJSON(data)
}

// LifecycleFailureMessage renders only trusted boundary guidance; raw
// diagnostic chains stay in logs.
func LifecycleFailureMessage(prefix string, refusal *core.Refusal, reason *sessiontypes.LifecycleFailureReason, reference string) string {
	return LifecycleFailureWords(l10n.Msg("%s", prefix), refusal, reason, reference).English()
}

// LifecycleFailureWords is the sentence published for a lifecycle operation
// that did not finish, in pieces. prefix names the operation.
func LifecycleFailureWords(prefix l10n.Message, refusal *core.Refusal, reason *sessiontypes.LifecycleFailureReason, reference string) l10n.Message {
	var text l10n.Message
	switch {
	case refusal != nil && reason != nil && *reason == sessiontypes.LifecycleFailureReasonRestartCheckpoint:
		text = l10n.Msg("Environment kept; the worker refused the checkpoint: %s", refusal.Sentence())
	case refusal != nil && refusal.IsFinal():
		text = refusal.Sentence()
	case refusal != nil:
		text = l10n.Msg("%s Follow this guidance, then retry the action.", refusal.Sentence())
	case reason != nil:
		text = reason.Words()
	default:
		text = l10n.Msg("The lifecycle operation could not finish. Retry the action; if the runtime is unavailable, Resume the session to repair it first.")
	}
	return l10n.Msg("%s: %s Reference %s.", prefix, text, reference)
}

// refusalWords is the refusal in pieces: its English sentence as it stands
// when it was not made in pieces.
func refusalWords(refusal *core.Refusal) l10n.Message {
	if words := refusal.Words(); !words.IsZero() {
		return words
	}
	return l10n.Msg("%s", refusal.Message())
}
