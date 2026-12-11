// Port of mj-server/src/server/viewer_wire.rs.
//
// Compact browser-only projection of the complete in-process viewer snapshot.

package server

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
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
var metadataFields = [23]string{
	"profile_capabilities",
	"last_subagent_policies",
	"oracle_configured",
	"orchestrators_configured",
	"operator_away",
	"operator_away_revision",
	"auto_afk_minutes",
	"language",
	"subagents_configured",
	"revision",
	"generated_at",
	"server_time_ms",
	"server_version",
	"workspaces",
	"profiles",
	"targets",
	"target_availability_notes",
	"no_container_engine",
	"bundles",
	"review_config",
	"capacity",
	"launch_failures",
	"notices",
}

// summaryFields: summary rows retain exactly these serialized session
// fields: `attention`, `notification_dismissal`, `notification_card`,
// `form_holder`, `notifications_ignored`, `unread_frontier`, `id`,
// `workspace_id`, `bundle_id`, `title`, `given_title`,
// `subagent_parent_id`, `subagent_session_ids`, `reviewer_session_ids`,
// `publication_state`, `profile_id`, `target_id`, `state`,
// `container_upgrade_supported`, `resource_allocation`, `created_at`,
// `updated_at`, `has_error`, `configuration_issue`, `launch_error`,
// `storage_problem`, `project_label`, `display_location`, `lifecycle`,
// `transitioning`, `verdict`, `last_activity_at_ms`, `last_message_at_ms`,
// `last_agent_text_at_ms`, `capacity_retry`, `retry_assessment_pending`,
// `question_message`,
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
	"notifications_ignored",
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
	"last_agent_text_at_ms",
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
// it interned. Row and the interned values are serde_json `Value`s, held as
// jsonvalue values (members in insertion order, as serde_json's
// `preserve_order` keeps them).
type WireRow struct {
	Row      jsonvalue.Object
	Interned map[string]any
}

// snapshotMetadata is the non-session members of a snapshot, written in this
// order (serde's struct order).
type snapshotMetadata struct {
	OperatorAway            bool                              `json:"operator_away"`
	OperatorAwayRevision    uint64                            `json:"operator_away_revision"`
	AutoAfkMinutes          uint32                            `json:"auto_afk_minutes"`
	Language                core.LanguageChoice               `json:"language"`
	ProfileCapabilities     *core.ProfileCapabilitiesSnapshot `json:"profile_capabilities"`
	LastSubagentPolicies    map[string]core.SubagentPolicy    `json:"last_subagent_policies"`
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
	TargetAvailabilityNotes []wiretypes.AvailabilityNote      `json:"target_availability_notes,omitempty"`
	NoContainerEngine       bool                              `json:"no_container_engine,omitempty"`
	Bundles                 []ViewerBundle                    `json:"bundles"`
	ReviewConfig            ViewerReviewConfig                `json:"review_config"`
	Capacity                []ViewerTargetCapacity            `json:"capacity,omitempty"`
	LaunchFailures          []ViewerLaunchFailure             `json:"launch_failures,omitempty"`
	Notices                 []wiretypes.RuntimeNotice         `json:"notices,omitempty"`
}

// serdeValue is `serde_json::to_value`: the value as serde writes it, parsed
// into a jsonvalue value.
func serdeValue(value any) (any, error) {
	encoded, err := core.SerdeJSON(value)
	if err != nil {
		return nil, err
	}
	return jsonvalue.Parse(encoded)
}

// serdeObject is serdeValue of a value that serializes as an object.
func serdeObject(value any, what string) (jsonvalue.Object, error) {
	parsed, err := serdeValue(value)
	if err != nil {
		return nil, err
	}
	object, ok := parsed.(jsonvalue.Object)
	if !ok {
		return nil, fmt.Errorf("%s must serialize as an object", what)
	}
	return object, nil
}

// wireSnapshot is the whole projection for a browser: metadata, then the
// session rows with their interned values.
func wireSnapshot(snapshot *ViewerSnapshot, cursor *wiretypes.RuntimeCursor, serverTimeMs int64, language l10n.Localizer) (jsonvalue.Object, error) {
	top, err := wireMetadata(snapshot, serverTimeMs, language)
	if err != nil {
		return nil, err
	}
	rows := make([]any, 0, snapshot.Sessions.Len())
	interned := map[string]any{}
	for session := range snapshot.Sessions.Iter() {
		wire, err := WireRowOf(session)
		if err != nil {
			return nil, err
		}
		rows = append(rows, wire.Row)
		maps.Copy(interned, wire.Interned)
	}
	top.Set("sessions", rows)
	cursorValue, err := serdeValue(cursor)
	if err != nil {
		return nil, err
	}
	top.Set("cursor", cursorValue)
	top.Set("interned", jsonvalue.ObjectOf(interned))
	return top, nil
}

// wireMetadata is the snapshot's metadata members as an ordered object.
//
// The notices are worded in language, the language of the browser it is for.
func wireMetadata(snapshot *ViewerSnapshot, serverTimeMs int64, language l10n.Localizer) (jsonvalue.Object, error) {
	return serdeObject(snapshotMetadata{
		OperatorAway:            snapshot.OperatorAway,
		OperatorAwayRevision:    snapshot.OperatorAwayRevision,
		AutoAfkMinutes:          snapshot.AutoAfkMinutes,
		Language:                snapshot.Language,
		ProfileCapabilities:     snapshot.ProfileCapabilities.Get(),
		LastSubagentPolicies:    snapshot.LastSubagentPolicies,
		OracleConfigured:        snapshot.OracleConfigured,
		OrchestratorsConfigured: snapshot.OrchestratorsConfigured,
		SubagentsConfigured:     snapshot.SubagentsConfigured,
		Revision:                snapshot.Revision,
		GeneratedAt:             snapshot.GeneratedAt,
		ServerTimeMs:            serverTimeMs,
		ServerVersion:           snapshot.ServerVersion,
		Workspaces:              snapshot.Workspaces,
		Profiles:                snapshot.Profiles,
		Targets:                 snapshot.Targets,
		TargetAvailabilityNotes: snapshot.TargetAvailabilityNotes,
		NoContainerEngine:       snapshot.NoContainerEngine,
		Bundles:                 snapshot.Bundles,
		ReviewConfig:            snapshot.ReviewConfig,
		Capacity:                snapshot.Capacity,
		LaunchFailures:          snapshot.LaunchFailures,
		Notices:                 wiretypes.NoticesIn(snapshot.Notices, language),
	}, "viewer metadata")
}

// WireRowOf is `viewer_wire::row`: the session projected for a browser, with
// interned members replaced by their keys.
func WireRowOf(session *ViewerSession) (WireRow, error) {
	return projectRow(session, isSummary(session))
}

func projectRow(session *ViewerSession, summary bool) (WireRow, error) {
	row, err := serdeObject(session, "viewer session")
	if err != nil {
		return WireRow{}, err
	}
	if summary {
		row = slices.DeleteFunc(row, func(member jsonvalue.Member) bool {
			return !slices.Contains(summaryFields, member.Key)
		})
		row.Set("detail", false)
		row.Set("queued_prompt_count", int64(len(session.QueuedPrompts)))
		row.Set("pending_elicitation_count", int64(len(session.PendingElicitations)))
		// The ids name which requests are pending, so a card that shows one
		// can tell a new form from the one it already read.
		ids := make([]any, 0, len(session.PendingElicitations))
		for _, request := range session.PendingElicitations {
			ids = append(ids, request.ID)
		}
		row.Set("pending_elicitation_ids", ids)
	}
	if agents, ok := row.Get("native_subagents"); ok {
		if agents, ok := agents.([]any); ok {
			for i, agent := range agents {
				if agent, ok := agent.(jsonvalue.Object); ok {
					agent.SwapDelete("task")
					agents[i] = agent
				}
			}
		}
	}
	interned := map[string]any{}
	for _, field := range internedFields {
		value, ok := row.Get(field)
		if !ok {
			continue
		}
		row.SwapDelete(field)
		if isEmptyDefault(value) {
			row.Set(field, value)
			continue
		}
		key, err := internKey(value)
		if err != nil {
			return WireRow{}, err
		}
		row.Set(field+"_ref", key)
		interned[key] = value
	}
	return WireRow{Row: row, Interned: interned}, nil
}

func wireDetailRow(session *ViewerSession) (jsonvalue.Object, error) {
	wire, err := projectRow(session, false)
	if err != nil {
		return nil, err
	}
	row := wire.Row
	for _, field := range internedFields {
		reference, ok := row.Get(field + "_ref")
		if !ok {
			continue
		}
		key, isString := reference.(string)
		if !isString {
			continue
		}
		row.SwapDelete(field + "_ref")
		value, ok := wire.Interned[key]
		if !ok {
			return nil, errors.New("detail row refers to a missing interned value")
		}
		row.Set(field, jsonvalueClone(value))
	}
	return row, nil
}

func internedKeysFromSessions(sessions *ViewerSessions) (map[string]struct{}, error) {
	keys := map[string]struct{}{}
	for session := range sessions.Iter() {
		wire, err := WireRowOf(session)
		if err != nil {
			return nil, err
		}
		for key := range wire.Interned {
			keys[key] = struct{}{}
		}
	}
	return keys, nil
}

// isSummary: a session whose row the snapshot sends as a summary.
func isSummary(session *ViewerSession) bool {
	return !session.Verdict.LiveDashboard && !session.Capabilities.Open
}

func isEmptyDefault(value any) bool {
	switch value := value.(type) {
	case []any:
		return len(value) == 0
	case jsonvalue.Object:
		return len(value) == 0
	case nil:
		return true
	}
	return false
}

func internKey(value any) (string, error) {
	// serde_json::Map keeps the members in insertion order, which is the
	// struct's field order for a serialized value, so this serialization is
	// canonical while preserving array order.
	encoded, err := jsonvalue.Marshal(value)
	if err != nil {
		return "", fmt.Errorf("serialize viewer interned value: %w", err)
	}
	digest := sha256.Sum256(encoded)
	return core.LowerHex(digest[:])[:16], nil
}

// jsonvalueClone is `Value::clone`.
func jsonvalueClone(value any) any {
	switch value := value.(type) {
	case jsonvalue.Object:
		return value.Clone()
	case []any:
		cloned := make([]any, len(value))
		for i, item := range value {
			cloned[i] = jsonvalueClone(item)
		}
		return cloned
	}
	return value
}
