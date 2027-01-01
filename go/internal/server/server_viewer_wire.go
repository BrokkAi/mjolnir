// Port of mj-server/src/server/viewer_wire.rs.
//
// Compact browser-only projection of the complete in-process viewer snapshot.

package server

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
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
var metadataFields = [...]string{
	"priority_notifications",
	"priority_activity",
	"profile_capabilities",
	"last_subagent_policies",
	"oracle_configured",
	"orchestrators_configured",
	"operator_away",
	"operator_away_revision",
	"auto_afk_minutes",
	"tool_output",
	"tool_output_lines",
	"language",
	"subagents_configured",
	"revision",
	"generated_at",
	"server_time_ms",
	"server_version",
	"total_sessions",
	"workspaces",
	"profiles",
	"targets",
	"target_availability_notes",
	"no_container_engine",
	"bundles",
	"review_config",
	"capacity",
	"launch_failures",
	"staging_warning",
	"notices",
}

// summaryFields: summary rows retain exactly these serialized session
// fields: `attention`, `notification_dismissal`, `notification_card`,
// `form_holder`, `notifications_ignored`, `work_complete_ignored`, `unread_frontier`, `id`,
// `workspace_id`, `bundle_id`, `title`, `display_title`, `given_title`,
// `subagent_parent_id`, `subagent_session_ids`, `reviewer_session_ids`,
// `publication_state`, `profile_id`, `target_id`, `state`,
// `container_upgrade_supported`, `resource_allocation`, `created_at`,
// `updated_at`, `has_error`, `configuration_issue`, `launch_error`,
// `launch_error_kind`,
// `storage_problem`, `review_unavailable`, `push_unavailable`, `project_label`, `display_location`, `lifecycle`,
// `transitioning`, `waking`, `verdict`, `last_activity_at_ms`, `last_message_at_ms`,
// `capacity_retry`, `retry_assessment_pending`,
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
	"work_complete_ignored",
	"unread_frontier",
	"id",
	"workspace_id",
	"bundle_id",
	"title",
	"display_title",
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
	"launch_error_kind",
	"storage_problem",
	"review_unavailable",
	"push_unavailable",
	"project_label",
	"display_location",
	"lifecycle",
	"transitioning",
	"waking",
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

var summaryFieldSet = func() map[string]struct{} {
	set := make(map[string]struct{}, len(summaryFields))
	for _, field := range summaryFields {
		set[field] = struct{}{}
	}
	return set
}()

func isBrowserFeedStopped(row *ViewerSession) bool {
	if row == nil {
		return false
	}
	return row.State == "suspended" ||
		row.State == core.SessionStateLost.AsStr() ||
		row.State == core.SessionStateDestroyedWithDataLoss.AsStr() ||
		(row.SubagentParentID != nil && row.State == core.SessionStateParked.AsStr())
}

func viewerSuspendedRow(row *ViewerSession) bool {
	return row != nil && row.SubagentParentID == nil && (row.Lifecycle == sessionruntime.ViewerLifecycleCategorySuspended ||
		row.Capabilities.Resume ||
		(row.State == core.SessionStateLost.AsStr() && row.Verdict.RecoveryHold() == core.RecoveryHoldFailedDestroy) ||
		(row.State == core.SessionStateError.AsStr() && row.Verdict.RecoveryHold() != core.RecoveryHoldNone))
}

func viewerStoppedRoot(row *ViewerSession) bool {
	return row != nil && row.SubagentParentID == nil && (viewerSuspendedRow(row) || isBrowserFeedStopped(row))
}

type browserFeedScope struct {
	snapshot           *ViewerSnapshot
	direct             map[string]struct{}
	openDecisionCounts map[string]int
	activityCounts     map[string]int
	directHolders      map[string][]string
	holderCounts       map[string]int
	heldBy             map[string]map[string]struct{}
}

func (s browserFeedScope) includes(id string) bool {
	_, direct := s.direct[id]
	return (direct || s.holderCounts[id] > 0) && s.snapshot.Sessions.getShared(id) != nil
}

func (s browserFeedScope) ids() []string {
	ids := make(map[string]struct{}, len(s.direct)+len(s.holderCounts))
	for id := range s.direct {
		ids[id] = struct{}{}
	}
	for id := range s.holderCounts {
		ids[id] = struct{}{}
	}
	return slices.Sorted(maps.Keys(ids))
}

func isDirectlyIncludedInBrowserFeed(s *ViewerSession, decisions, activity map[string]int) bool {
	decision := decisions[s.ID] > 0 || activity[s.ID] > 0
	exceptional := s.Operation != nil || s.Transitioning || s.MoveRecovery != nil || len(s.PendingElicitations) > 0 || s.NotificationCard != nil || decision || (s.Verdict.NeedsPerson && (s.Attention == core.SessionAttentionNeedsInput || s.Attention == core.SessionAttentionImportant || s.Attention == core.SessionAttentionFailed || s.Attention == core.SessionAttentionUnreachable))
	return exceptional || !isBrowserFeedStopped(s)
}

// browserFeedHolders returns the FormHolder and SubagentParentID ancestor chain
// needed to keep every live/exceptional session attached to its hierarchy in
// the browser feed. Missing intermediate IDs are still recorded so advance()
// re-evaluates the chain if that ancestor later appears.
func browserFeedHolders(snapshot *ViewerSnapshot, s *ViewerSession) []string {
	if s.FormHolder == nil && s.SubagentParentID == nil {
		return nil
	}
	var holders []string
	seen := map[string]struct{}{s.ID: {}}
	addChain := func(start *string) {
		for curr := start; curr != nil && *curr != ""; {
			id := *curr
			if _, ok := seen[id]; ok {
				break
			}
			seen[id] = struct{}{}
			holders = append(holders, id)
			row := snapshot.Sessions.getShared(id)
			if row == nil {
				break
			}
			curr = row.SubagentParentID
		}
	}
	addChain(s.FormHolder)
	addChain(s.SubagentParentID)
	return holders
}

func (s *browserFeedScope) addHolders(sourceID string, holders []string) {
	if len(holders) == 0 {
		return
	}
	s.directHolders[sourceID] = holders
	for _, holder := range holders {
		s.holderCounts[holder]++
		by := s.heldBy[holder]
		if by == nil {
			by = map[string]struct{}{}
			s.heldBy[holder] = by
		}
		by[sourceID] = struct{}{}
	}
}

func (s *browserFeedScope) removeHolders(sourceID string) {
	for _, holder := range s.directHolders[sourceID] {
		s.holderCounts[holder]--
		if s.holderCounts[holder] == 0 {
			delete(s.holderCounts, holder)
		}
		if by := s.heldBy[holder]; by != nil {
			delete(by, sourceID)
			if len(by) == 0 {
				delete(s.heldBy, holder)
			}
		}
	}
	delete(s.directHolders, sourceID)
}

// Retained updates and launch failures can reference stopped sessions.
func activityReferences(snapshot *ViewerSnapshot) map[string]int {
	refs := map[string]int{}
	for _, failure := range snapshot.LaunchFailures {
		if failure.SessionID != nil && *failure.SessionID != "" {
			refs[*failure.SessionID]++
		}
	}
	for item := range core.PriorityReferences(snapshot.PriorityNotifications, snapshot.PriorityActivity) {
		if item.Kind != core.PriorityKindLaunch {
			if item.SessionID != "" {
				refs[item.SessionID]++
			}
			if item.TargetSessionID != "" {
				refs[item.TargetSessionID]++
			}
			if item.Form != nil && item.Form.Holder != "" {
				refs[item.Form.Holder]++
			}
		}
	}
	return refs
}

func browserFeedScopeOf(snapshot *ViewerSnapshot) browserFeedScope {
	scope := browserFeedScope{
		snapshot:           snapshot,
		direct:             map[string]struct{}{},
		openDecisionCounts: map[string]int{},
		activityCounts:     activityReferences(snapshot),
		directHolders:      map[string][]string{},
		holderCounts:       map[string]int{},
		heldBy:             map[string]map[string]struct{}{},
	}
	for card := range snapshot.DecisionCards.Values() {
		if card.Status == core.DecisionCardStatusOpen {
			scope.openDecisionCounts[card.SessionID]++
		}
	}
	sessions := snapshot.Sessions
	sessions.IndexBrowserFeed()
	for id := range sessions.feedRows.Keys() {
		scope.direct[id] = struct{}{}
	}
	for id := range scope.openDecisionCounts {
		if sessions.getShared(id) != nil {
			scope.direct[id] = struct{}{}
		}
	}
	for id := range scope.activityCounts {
		if sessions.getShared(id) != nil {
			scope.direct[id] = struct{}{}
		}
	}
	for id := range scope.direct {
		scope.addHolders(id, browserFeedHolders(snapshot, sessions.getShared(id)))
	}
	return scope
}

// advance updates membership from persistent-map changes and returns the old
// membership of every row whose projection or membership may have changed.
func (s *browserFeedScope) advance(previous, current *ViewerSnapshot) map[string]bool {
	rowChanged := map[string]struct{}{}
	for id := range previous.Sessions.Rows.Changes(current.Sessions.Rows, (*ViewerSession).Equal) {
		rowChanged[id] = struct{}{}
	}
	for id, card := range previous.DecisionCards.Changes(current.DecisionCards, DecisionCardWireEqual) {
		if old := previous.DecisionCards.GetShared(id); old != nil && old.Status == core.DecisionCardStatusOpen {
			s.openDecisionCounts[old.SessionID]--
			if s.openDecisionCounts[old.SessionID] == 0 {
				delete(s.openDecisionCounts, old.SessionID)
			}
			rowChanged[old.SessionID] = struct{}{}
		}
		if card != nil && card.Status == core.DecisionCardStatusOpen {
			s.openDecisionCounts[card.SessionID]++
			rowChanged[card.SessionID] = struct{}{}
		}
	}
	nextActivityCounts := activityReferences(current)
	for id, count := range s.activityCounts {
		if nextActivityCounts[id] != count {
			rowChanged[id] = struct{}{}
		}
	}
	for id, count := range nextActivityCounts {
		if s.activityCounts[id] != count {
			rowChanged[id] = struct{}{}
		}
	}
	s.activityCounts = nextActivityCounts

	nextParentID := func(row *ViewerSession) string {
		if row == nil || row.SubagentParentID == nil {
			return ""
		}
		return *row.SubagentParentID
	}
	recompute := maps.Clone(rowChanged)
	for id := range rowChanged {
		if nextParentID(previous.Sessions.getShared(id)) == nextParentID(current.Sessions.getShared(id)) {
			continue
		}
		for sourceID := range s.heldBy[id] {
			recompute[sourceID] = struct{}{}
		}
	}
	candidates := map[string]bool{}
	for id := range rowChanged {
		candidates[id] = s.includes(id)
	}
	for id := range recompute {
		for _, holder := range s.directHolders[id] {
			candidates[holder] = s.includes(holder)
		}
		if row := current.Sessions.getShared(id); row != nil && isDirectlyIncludedInBrowserFeed(row, s.openDecisionCounts, s.activityCounts) {
			for _, holder := range browserFeedHolders(current, row) {
				candidates[holder] = s.includes(holder)
			}
		}
	}
	for id := range recompute {
		s.removeHolders(id)
		delete(s.direct, id)
		if row := current.Sessions.getShared(id); row != nil && isDirectlyIncludedInBrowserFeed(row, s.openDecisionCounts, s.activityCounts) {
			s.direct[id] = struct{}{}
			s.addHolders(id, browserFeedHolders(current, row))
		}
	}
	s.snapshot = current
	for id, wasIn := range candidates {
		if _, changed := rowChanged[id]; !changed && wasIn == s.includes(id) {
			delete(candidates, id)
		}
	}
	return candidates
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
	PriorityNotifications   *core.PriorityNotifications       `json:"priority_notifications,omitempty"`
	PriorityActivity        *core.PriorityActivity            `json:"priority_activity,omitempty"`
	OperatorAway            bool                              `json:"operator_away"`
	OperatorAwayRevision    uint64                            `json:"operator_away_revision"`
	AutoAfkMinutes          uint32                            `json:"auto_afk_minutes"`
	ToolOutput              core.ToolOutput                   `json:"tool_output"`
	ToolOutputLines         int                               `json:"tool_output_lines"`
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
	TotalSessions           int                               `json:"total_sessions"`
	Workspaces              []ViewerWorkspace                 `json:"workspaces,omitempty"`
	Profiles                []ViewerProfile                   `json:"profiles"`
	Targets                 []ViewerTarget                    `json:"targets"`
	TargetAvailabilityNotes []wiretypes.AvailabilityNote      `json:"target_availability_notes,omitempty"`
	NoContainerEngine       bool                              `json:"no_container_engine,omitempty"`
	Bundles                 []ViewerBundle                    `json:"bundles"`
	ReviewConfig            ViewerReviewConfig                `json:"review_config"`
	Capacity                []ViewerTargetCapacity            `json:"capacity,omitempty"`
	LaunchFailures          []ViewerLaunchFailure             `json:"launch_failures,omitempty"`
	StagingWarning          string                            `json:"staging_warning"`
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
	scope := browserFeedScopeOf(snapshot)
	return wireSnapshotWithScope(snapshot, scope, cursor, serverTimeMs, language)
}

func wireSnapshotWithScope(snapshot *ViewerSnapshot, scope browserFeedScope, cursor *wiretypes.RuntimeCursor, serverTimeMs int64, language l10n.Localizer) (jsonvalue.Object, error) {
	top, err := wireMetadata(snapshot, serverTimeMs, language)
	if err != nil {
		return nil, err
	}
	rows := make([]any, 0, len(scope.direct)+len(scope.holderCounts))
	interned := map[string]any{}
	for _, id := range scope.ids() {
		session := snapshot.Sessions.getShared(id)
		if session == nil {
			continue
		}
		wire, err := WireRowOf(session, language)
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

func viewerStagingWarning(snapshot *ViewerSnapshot, language l10n.Localizer) string {
	if !snapshot.HasStagingWarning {
		return ""
	}
	return language.F("Run `%s` on the daemon host to check temporary private data.", core.MjCommand("doctor"))
}

func capacityShownIn(rows []ViewerTargetCapacity, language l10n.Localizer) []ViewerTargetCapacity {
	if language.Language() == l10n.English {
		return rows
	}
	shown := slices.Clone(rows)
	for i, row := range rows {
		storage := slices.Clone(row.Storage)
		for j, item := range storage {
			storage[j].Detail = viewerTextIn(item.Detail, item.DetailWords, language)
		}
		shown[i].Storage = storage
	}
	return shown
}

// wireMetadata is the snapshot's metadata members as an ordered object.
//
// The notices and the questions in Priority are worded in language, the language
// of the browser it is for. The browser draws Priority's text as it is, so it is
// drawn as the terminal draws it (PriorityItem.Drawn), and the launch failures'
// errors have their controls escaped as Priority's launch errors do.
func wireMetadata(snapshot *ViewerSnapshot, serverTimeMs int64, language l10n.Localizer) (jsonvalue.Object, error) {
	return serdeObject(snapshotMetadata{
		PriorityNotifications:   snapshot.PriorityNotifications.In(language).Drawn(),
		PriorityActivity:        snapshot.PriorityActivity.In(language).Drawn(),
		OperatorAway:            snapshot.OperatorAway,
		OperatorAwayRevision:    snapshot.OperatorAwayRevision,
		AutoAfkMinutes:          snapshot.AutoAfkMinutes,
		ToolOutput:              snapshot.ToolOutput,
		ToolOutputLines:         snapshot.ToolOutputLines,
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
		TotalSessions:           snapshot.Sessions.Len(),
		Workspaces:              snapshot.Workspaces,
		Profiles:                snapshot.Profiles,
		Targets:                 snapshot.Targets,
		TargetAvailabilityNotes: snapshot.TargetAvailabilityNotes,
		NoContainerEngine:       snapshot.NoContainerEngine,
		Bundles:                 snapshot.Bundles,
		ReviewConfig:            snapshot.ReviewConfig,
		Capacity:                capacityShownIn(snapshot.Capacity, language),
		LaunchFailures:          launchFailuresDrawn(snapshot.LaunchFailures),
		StagingWarning:          viewerStagingWarning(snapshot, language),
		Notices:                 wiretypes.NoticesIn(snapshot.Notices, language),
	}, "viewer metadata")
}

// A feed has one language. Rebuild just the top level in snapshotMetadata
// order (Object.Clone copies nested values too). Compare only candidates,
// preserving compareMetadata's delta order and removal defaults.
func wireMetadataDelta(prev *ViewerSnapshot, before jsonvalue.Object, snapshot *ViewerSnapshot, serverTimeMs int64, language l10n.Localizer) (jsonvalue.Object, jsonvalue.Object, error) {
	next := make(jsonvalue.Object, 0, len(metadataFields))
	var oldValues, newValues jsonvalue.Object
	var err error
	field := func(key string, same, omit bool, value any) {
		if err != nil {
			return
		}
		old, had := before.Get(key)
		if same {
			if had {
				next = append(next, jsonvalue.Member{Key: key, Value: old})
			}
			return
		}
		if had {
			oldValues.Set(key, old)
		}
		if omit {
			return
		}
		var encoded any
		encoded, err = serdeValue(value)
		if err != nil {
			return
		}
		next = append(next, jsonvalue.Member{Key: key, Value: encoded})
		newValues.Set(key, encoded)
	}
	if prev.PriorityNotifications == snapshot.PriorityNotifications {
		field("priority_notifications", true, false, nil)
	} else {
		field("priority_notifications", false, snapshot.PriorityNotifications == nil, snapshot.PriorityNotifications.In(language).Drawn())
	}
	if prev.PriorityActivity == snapshot.PriorityActivity {
		field("priority_activity", true, false, nil)
	} else {
		field("priority_activity", false, snapshot.PriorityActivity == nil, snapshot.PriorityActivity.In(language).Drawn())
	}
	field("operator_away", prev.OperatorAway == snapshot.OperatorAway, false, snapshot.OperatorAway)
	field("operator_away_revision", prev.OperatorAwayRevision == snapshot.OperatorAwayRevision, false, snapshot.OperatorAwayRevision)
	field("auto_afk_minutes", prev.AutoAfkMinutes == snapshot.AutoAfkMinutes, false, snapshot.AutoAfkMinutes)
	field("tool_output", prev.ToolOutput == snapshot.ToolOutput, false, snapshot.ToolOutput)
	field("tool_output_lines", prev.ToolOutputLines == snapshot.ToolOutputLines, false, snapshot.ToolOutputLines)
	field("language", prev.Language == snapshot.Language, false, snapshot.Language)
	field("profile_capabilities", prev.ProfileCapabilities.PtrEq(snapshot.ProfileCapabilities), false, snapshot.ProfileCapabilities.Get())
	policies := snapshot.LastSubagentPolicies
	if policies == nil {
		policies = map[string]core.SubagentPolicy{}
	}
	field("last_subagent_policies", reflect.DeepEqual(prev.LastSubagentPolicies, snapshot.LastSubagentPolicies), false, policies)
	field("oracle_configured", prev.OracleConfigured == snapshot.OracleConfigured, false, snapshot.OracleConfigured)
	field("orchestrators_configured", prev.OrchestratorsConfigured == snapshot.OrchestratorsConfigured, false, snapshot.OrchestratorsConfigured)
	field("subagents_configured", prev.SubagentsConfigured == snapshot.SubagentsConfigured, false, snapshot.SubagentsConfigured)
	field("revision", false, false, snapshot.Revision)
	field("generated_at", false, false, snapshot.GeneratedAt)
	field("server_time_ms", false, false, serverTimeMs)
	field("server_version", prev.ServerVersion == snapshot.ServerVersion, snapshot.ServerVersion == "", snapshot.ServerVersion)
	field("total_sessions", prev.Sessions.Len() == snapshot.Sessions.Len(), false, snapshot.Sessions.Len())
	field("workspaces", reflect.DeepEqual(prev.Workspaces, snapshot.Workspaces), len(snapshot.Workspaces) == 0, snapshot.Workspaces)
	profiles := snapshot.Profiles
	if profiles == nil {
		profiles = []ViewerProfile{}
	}
	field("profiles", reflect.DeepEqual(prev.Profiles, snapshot.Profiles), false, profiles)
	targets := snapshot.Targets
	if targets == nil {
		targets = []ViewerTarget{}
	}
	field("targets", reflect.DeepEqual(prev.Targets, snapshot.Targets), false, targets)
	field("target_availability_notes", reflect.DeepEqual(prev.TargetAvailabilityNotes, snapshot.TargetAvailabilityNotes), len(snapshot.TargetAvailabilityNotes) == 0, snapshot.TargetAvailabilityNotes)
	field("no_container_engine", prev.NoContainerEngine == snapshot.NoContainerEngine, !snapshot.NoContainerEngine, snapshot.NoContainerEngine)
	bundles := snapshot.Bundles
	if bundles == nil {
		bundles = []ViewerBundle{}
	}
	field("bundles", reflect.DeepEqual(prev.Bundles, snapshot.Bundles), false, bundles)
	field("review_config", reflect.DeepEqual(prev.ReviewConfig, snapshot.ReviewConfig), false, snapshot.ReviewConfig)
	if reflect.DeepEqual(prev.Capacity, snapshot.Capacity) {
		field("capacity", true, false, nil)
	} else {
		field("capacity", false, len(snapshot.Capacity) == 0, capacityShownIn(snapshot.Capacity, language))
	}
	if reflect.DeepEqual(prev.LaunchFailures, snapshot.LaunchFailures) {
		field("launch_failures", true, false, nil)
	} else {
		field("launch_failures", false, len(snapshot.LaunchFailures) == 0, launchFailuresDrawn(snapshot.LaunchFailures))
	}
	if prev.HasStagingWarning == snapshot.HasStagingWarning {
		field("staging_warning", true, false, nil)
	} else {
		field("staging_warning", false, false, viewerStagingWarning(snapshot, language))
	}
	if reflect.DeepEqual(prev.Notices, snapshot.Notices) {
		field("notices", true, false, nil)
	} else {
		field("notices", false, len(snapshot.Notices) == 0, wiretypes.NoticesIn(snapshot.Notices, language))
	}
	if err != nil {
		return nil, nil, err
	}
	return compareMetadata(oldValues, newValues), next, nil
}

// WireRowOf is `viewer_wire::row`: the session projected for a browser, with
// interned members replaced by their keys.
//
// The session's failure sentence, its review, its pending questions, the
// question on its card and its preview are worded in language, the language
// of the client the row is for.
func WireRowOf(session *ViewerSession, language l10n.Localizer) (WireRow, error) {
	return projectRow(session, isSummary(session), language)
}

func projectRow(session *ViewerSession, summary bool, language l10n.Localizer) (WireRow, error) {
	shown := session.shownIn(language, summary)
	row, err := serdeObject(&shown, "viewer session")
	if err != nil {
		return WireRow{}, err
	}
	if summary {
		row = slices.DeleteFunc(row, func(member jsonvalue.Member) bool {
			_, ok := summaryFieldSet[member.Key]
			return !ok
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

func wireDetailRow(session *ViewerSession, language l10n.Localizer) (jsonvalue.Object, error) {
	wire, err := projectRow(session, false, language)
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

func internedKeysFromSnapshot(snapshot *ViewerSnapshot, scope browserFeedScope) (map[string]struct{}, error) {
	keys := map[string]struct{}{}
	for _, id := range scope.ids() {
		session := snapshot.Sessions.getShared(id)
		if session == nil {
			continue
		}
		values := []any{session.AvailableCommands, session.Capabilities, session.ConfigOptions, session.CompatibleResumeTargets, session.IncompatibleResumeTargets}
		for i, value := range values {
			if isSummary(session) && internedFields[i] != "capabilities" {
				continue
			}
			parsed, err := serdeValue(value)
			if err != nil {
				return nil, err
			}
			if isEmptyDefault(parsed) {
				continue
			}
			key, err := internKey(parsed)
			if err != nil {
				return nil, err
			}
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
