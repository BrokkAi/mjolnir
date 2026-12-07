// Port of mj-server/src/server/viewer_wire.rs.
//
// Compact browser-only projection of the complete in-process viewer snapshot.

package server

import (
	"encoding/json"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// internedFields are the session members whose values are sent once and
// referenced by key.
var internedFields = [5]string{
	"available_commands",
	"capabilities",
	"config_options",
	"compatible_resume_targets",
	"incompatible_resume_targets",
}

// metadataFields are the snapshot members that are not sessions.
var metadataFields = [21]string{
	"profile_capabilities",
	"last_subagent_policies",
	"last_oracle_choices",
	"oracle_configured",
	"orchestrators_configured",
	"operator_away",
	"auto_afk_minutes",
	"subagents_configured",
	"revision",
	"generated_at",
	"server_time_ms",
	"server_version",
	"workspaces",
	"profiles",
	"targets",
	"target_availability_notes",
	"bundles",
	"review_config",
	"capacity",
	"launch_failures",
	"notices",
}

// summaryFields: summary rows retain exactly these serialized session
// fields: `id`, `workspace_id`, `bundle_id`, `title`, `given_title`,
// `subagent_parent_id`, `subagent_session_ids`, `reviewer_session_ids`,
// `publication_state`, `profile_id`, `target_id`, `state`,
// `container_upgrade_supported`, `created_at`, `updated_at`, `has_error`,
// `configuration_issue`, `launch_error`, `storage_problem`, `project_label`,
// `display_location`, `lifecycle`, `transitioning`, `last_activity_at_ms`,
// `last_message_at_ms`, `capacity_retry`, `retry_assessment_pending`,
// `quota_recovery`, `operation`, `move_recovery`, `chat_phase`, `is_idle`,
// `active`, `activity_details`, `activity`, and `capabilities`. Prompt and
// elicitation bodies become `queued_prompt_count`,
// `pending_elicitation_count` and `pending_elicitation_ids`. These are the
// dashboard, resume-list, session-index, and sub-agent workspace/count fields
// read by viewer.js; resume detail, Move, and conversation fields are fetched
// from the row route.
var summaryFields = []string{
	"attention",
	"notification_dismissal",
	"notification_card",
	"form_holder",
	"unread_frontier",
	"id",
	"workspace_id",
	"bundle_id",
	"title",
	"given_title",
	"subagent_parent_id",
	"subagent_session_ids",
	"reviewer_session_ids",
	"publication_state",
	"profile_id",
	"target_id",
	"state",
	"container_upgrade_supported",
	"resource_allocation",
	"created_at",
	"updated_at",
	"has_error",
	"configuration_issue",
	"launch_error",
	"storage_problem",
	"project_label",
	"display_location",
	"lifecycle",
	"transitioning",
	"verdict",
	"last_activity_at_ms",
	"last_message_at_ms",
	"capacity_retry",
	"retry_assessment_pending",
	"question_message",
	"quota_recovery",
	"operation",
	"move_recovery",
	"chat_phase",
	"is_idle",
	"active",
	"activity_details",
	"activity",
	"capabilities",
}

// WireRow is one session projected for the browser: the row, and the values
// it interned.
type WireRow struct {
	Row      json.RawMessage
	Interned map[string]json.RawMessage
}

// snapshotMetadata is the non-session members of a snapshot, written in this
// order (serde's struct order).
type snapshotMetadata struct {
	OperatorAway            bool                              `json:"operator_away"`
	AutoAfkMinutes          uint32                            `json:"auto_afk_minutes"`
	ProfileCapabilities     *core.ProfileCapabilitiesSnapshot `json:"profile_capabilities"`
	LastSubagentPolicies    map[string]core.SubagentPolicy    `json:"last_subagent_policies"`
	LastOracleChoices       map[string]bool                   `json:"last_oracle_choices"`
	OracleConfigured        bool                              `json:"oracle_configured"`
	OrchestratorsConfigured bool                              `json:"orchestrators_configured"`
	SubagentsConfigured     bool                              `json:"subagents_configured"`
	Revision                uint64                            `json:"revision"`
	GeneratedAt             string                            `json:"generated_at"`
	ServerTimeMs            int64                             `json:"server_time_ms"`
	ServerVersion           string                            `json:"server_version,omitempty"`
	Workspaces              []ViewerWorkspace                 `json:"workspaces,omitempty"`
	Profiles                []ViewerProfile                   `json:"profiles"`
	Targets                 []ViewerTarget                    `json:"targets"`
	TargetAvailabilityNotes []client.AvailabilityNote         `json:"target_availability_notes,omitempty"`
	Bundles                 []ViewerBundle                    `json:"bundles"`
	ReviewConfig            ViewerReviewConfig                `json:"review_config"`
	Capacity                []ViewerTargetCapacity            `json:"capacity,omitempty"`
	LaunchFailures          []ViewerLaunchFailure             `json:"launch_failures,omitempty"`
	Notices                 []client.RuntimeNotice            `json:"notices,omitempty"`
}

// wireSnapshot is the whole projection for a browser: metadata, then the
// session rows with their interned values.
func wireSnapshot(snapshot *ViewerSnapshot, cursor *client.RuntimeCursor, serverTimeMs int64) (json.RawMessage, error) {
	panic("unported: mj-server/src/server/viewer_wire.rs snapshot")
}

// wireMetadata is the snapshot's metadata members as an ordered object.
func wireMetadata(snapshot *ViewerSnapshot, serverTimeMs int64) (jsonvalue.Object, error) {
	panic("unported: mj-server/src/server/viewer_wire.rs metadata")
}

// WireRowOf is `viewer_wire::row`: the session projected for a browser, with
// interned members replaced by their keys.
func WireRowOf(session *ViewerSession) (WireRow, error) {
	panic("unported: mj-server/src/server/viewer_wire.rs row")
}

func projectRow(session *ViewerSession, summary bool) (WireRow, error) {
	panic("unported: mj-server/src/server/viewer_wire.rs project_row")
}

func wireDetailRow(session *ViewerSession) (json.RawMessage, error) {
	panic("unported: mj-server/src/server/viewer_wire.rs detail_row")
}

func internedKeysFromSessions(sessions *ViewerSessions) (map[string]struct{}, error) {
	panic("unported: mj-server/src/server/viewer_wire.rs interned_keys_from_sessions")
}

// isSummary: a session whose row the snapshot sends as a summary.
func isSummary(session *ViewerSession) bool {
	panic("unported: mj-server/src/server/viewer_wire.rs is_summary")
}

func isEmptyDefault(value json.RawMessage) bool {
	panic("unported: mj-server/src/server/viewer_wire.rs is_empty_default")
}

func internKey(value json.RawMessage) (string, error) {
	panic("unported: mj-server/src/server/viewer_wire.rs intern_key")
}
