// Port of mj-server/src/server/viewer_types.rs.

package server

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"iter"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// LaunchingState is the state a session shows while it launches.
const LaunchingState = "launching"

// ViewerBackgroundTask is one command the active agent left running in the
// background. Rust: deny_unknown_fields.
type ViewerBackgroundTask struct {
	ID          string `json:"id"`
	Command     string `json:"command"`
	StartedAtMs int64  `json:"started_at_ms"`
	CanStop     bool   `json:"can_stop"`
}

// ViewerScheduledWake is one wakeup or cron job the agent scheduled. It is a
// future event, not running work: the viewer lists it apart from background
// tasks and offers no way to stop it.
type ViewerScheduledWake struct {
	ID           string `json:"id"`
	Description  string `json:"description"`
	NextFireAtMs int64  `json:"next_fire_at_ms"`
}

// ViewerOperationKind is the kind of a running operation (kebab-case).
type ViewerOperationKind string

const (
	ViewerOperationKindCreate  ViewerOperationKind = "create"
	ViewerOperationKindResume  ViewerOperationKind = "resume"
	ViewerOperationKindMove    ViewerOperationKind = "move"
	ViewerOperationKindSuspend ViewerOperationKind = "suspend"
	ViewerOperationKindDestroy ViewerOperationKind = "destroy"
	// ViewerOperationKindStop: a sub-agent stopped because its parent is
	// being suspended.
	ViewerOperationKindStop       ViewerOperationKind = "stop"
	ViewerOperationKindCleanup    ViewerOperationKind = "cleanup"
	ViewerOperationKindCheckpoint ViewerOperationKind = "checkpoint"
)

// ViewerOperationStage is one stage of a running operation, with the clock
// it started on. Rust: deny_unknown_fields.
type ViewerOperationStage struct {
	Label                 string `json:"label"`
	StartedAtEpochSeconds uint64 `json:"started_at_epoch_seconds"`
}

// ViewerOperation is a provision, resume, stop or checkpoint the controller
// is running now.
//
// A phone that asked for one of these got `202 Accepted` and an identifier
// rather than a result, because the work outlives the request. This is how
// it finds out what happened. Rust: deny_unknown_fields.
type ViewerOperation struct {
	ID                    string                 `json:"id"`
	SessionID             string                 `json:"session_id"`
	Kind                  ViewerOperationKind    `json:"kind"`
	StartedAtEpochSeconds uint64                 `json:"started_at_epoch_seconds"`
	Stages                []ViewerOperationStage `json:"stages,omitempty" serde:"default"`
	// Notice is controller-authored and already meant for a person to read,
	// unlike the error text this projection keeps on the controller.
	Notice      *string `json:"notice,omitempty" serde:"default"`
	Cancellable bool    `json:"cancellable"`
}

// ViewerChatPhase is what the agent is doing, mirroring
// `RelayExecutionState` (kebab-case; the zero value is not a phase, the
// default is ViewerChatPhaseIdle).
type ViewerChatPhase string

const (
	ViewerChatPhaseIdle    ViewerChatPhase = "idle"
	ViewerChatPhaseRunning ViewerChatPhase = "running"
	ViewerChatPhaseClosing ViewerChatPhase = "closing"
	ViewerChatPhaseClosed  ViewerChatPhase = "closed"
)

// ViewerConfigChoice is one value a harness setting accepts. Rust:
// deny_unknown_fields.
type ViewerConfigChoice struct {
	Value       string  `json:"value"`
	Name        string  `json:"name"`
	Description *string `json:"description,omitempty" serde:"default"`
}

// ViewerConfigOption is one setting the harness advertised, with the values
// it will accept.
//
// The browser completes `/model` and `/effort` from this rather than from a
// list of its own, so a harness that offers something new needs no viewer
// change, and a viewer can never offer a value the harness would refuse.
// Rust: deny_unknown_fields.
type ViewerConfigOption struct {
	Key     string               `json:"key"`
	Label   string               `json:"label"`
	Current *string              `json:"current,omitempty" serde:"default"`
	Choices []ViewerConfigChoice `json:"choices"`
}

// ViewerTurnReview is a turn review as a phone renders it. Rust:
// deny_unknown_fields.
type ViewerTurnReview struct {
	ChildSessionID *string `json:"child_session_id,omitempty" serde:"default"`
	// Status is what the review is doing, in one line.
	Status string `json:"status"`
	// Roles has one row per reviewing agent: its label and where it has got
	// to.
	Roles []ViewerReviewRole `json:"roles,omitempty" serde:"default"`
	// Verdict is present once the review has reached a verdict.
	Verdict *ViewerReviewVerdict `json:"verdict,omitempty" serde:"default"`
	// Source is the review this was made from, which In words for each client.
	// Never sent.
	Source *wiretypes.RuntimeReviewView `json:"-"`
}

// In is the review as a client that reads l's language is shown it.
func (r ViewerTurnReview) In(l l10n.Localizer) ViewerTurnReview {
	if r.Source == nil {
		return r
	}
	worded := r.Source.In(l)
	return ViewerTurnReviewFromRuntime(&worded)
}

// drawn is the review as a browser draws it: SanitizeTerminalText removes
// escape sequences and other draw controls from its status, its roles' labels
// and its verdict's text, which a reviewing agent or its harness may have
// written. IDs and states stay as received. r itself stays raw, because it
// shares its roles and verdict with every reader.
func (r ViewerTurnReview) drawn() ViewerTurnReview {
	r.Status = core.SanitizeTerminalText(r.Status)
	r.Roles = slices.Clone(r.Roles)
	for i := range r.Roles {
		r.Roles[i].Label = core.SanitizeTerminalText(r.Roles[i].Label)
	}
	if r.Verdict != nil {
		verdict := *r.Verdict
		verdict.Text = core.SanitizeTerminalText(verdict.Text)
		r.Verdict = &verdict
	}
	return r
}

// ViewerReviewRole is one reviewing agent of a ViewerTurnReview. Rust:
// deny_unknown_fields.
type ViewerReviewRole struct {
	Label string `json:"label"`
	// State is `pending`, `running`, `done`, `findings`, or `failed`.
	State          string  `json:"state"`
	ChildSessionID *string `json:"child_session_id,omitempty" serde:"default"`
}

// ViewerReviewVerdict is a review's verdict. Rust: deny_unknown_fields.
type ViewerReviewVerdict struct {
	// Kind is `clean`, `findings`, or `failed`.
	Kind string `json:"kind"`
	// Text is the findings, or the failure's reason.
	Text string `json:"text"`
}

// Rust keeps two thread-local counters that tests read through
// take_viewer_row_visits and take_viewer_session_scan_visits. Go counts on
// process-wide atomics, which the tests that use them reset first.
var (
	viewerRowVisits         atomic.Int64
	viewerSessionScanVisits atomic.Int64
)

// TakeViewerRowVisits reads and resets the number of session rows the
// projection visited (test hook, `#[doc(hidden)]`).
func TakeViewerRowVisits() int {
	return int(viewerRowVisits.Swap(0))
}

// takeViewerSessionScanVisits is Rust's `#[cfg(test)]` counter of full
// session scans.
func takeViewerSessionScanVisits() int {
	return int(viewerSessionScanVisits.Swap(0))
}

// ViewerSnapshot is the public projection of controller state, redacted for
// a browser. Rust: deny_unknown_fields.
type ViewerSnapshot struct {
	PriorityNotifications *core.PriorityNotifications `json:"priority_notifications,omitempty" serde:"default"`
	PriorityActivity      *core.PriorityActivity      `json:"priority_activity,omitempty" serde:"default"`
	// OperatorAway is the daemon's operator presence. OperatorAwayRevision
	// counts its changes, so a client that asked to leave an AFK period can
	// tell a stale "away" from a new period.
	OperatorAway         bool                                                  `json:"operator_away" serde:"default"`
	OperatorAwayRevision uint64                                                `json:"operator_away_revision" serde:"default"`
	AutoAfkMinutes       uint32                                                `json:"auto_afk_minutes" serde:"default"`
	ToolOutput           core.ToolOutput                                       `json:"tool_output" serde:"default"`
	ToolOutputLines      int                                                   `json:"tool_output_lines" serde:"default"`
	Language             core.LanguageChoice                                   `json:"language" serde:"default"`
	ProfileCapabilities  core.SharedSnapshot[core.ProfileCapabilitiesSnapshot] `json:"profile_capabilities" serde:"default"`
	// LastSubagentPolicies is read through `core.DeserializePolicyMap` and
	// also accepts the older member name `last_subagent_policy`.
	LastSubagentPolicies    map[string]core.SubagentPolicy `json:"last_subagent_policies" serde:"default"`
	OracleConfigured        bool                           `json:"oracle_configured" serde:"default"`
	OrchestratorsConfigured bool                           `json:"orchestrators_configured" serde:"default"`
	PrimaryConfigured       bool                           `json:"primary_configured" serde:"default"`
	SubagentsConfigured     bool                           `json:"subagents_configured" serde:"default"`
	Revision                uint64                         `json:"revision"`
	GeneratedAt             string                         `json:"generated_at"`
	// ServerTimeMs is Unix time in milliseconds, refreshed when serving the
	// projection. Clients use this as the clock for live activity cards.
	ServerTimeMs int64 `json:"server_time_ms" serde:"default"`
	// ServerVersion is the controller build serving this viewer, so a browser
	// or the desktop window can name the Mjolnir it is talking to. Absent
	// from a snapshot written by an older controller.
	ServerVersion string            `json:"server_version,omitempty" serde:"default"`
	Workspaces    []ViewerWorkspace `json:"workspaces,omitempty" serde:"default"`
	Sessions      ViewerSessions    `json:"sessions"`
	// RetiredSessionIDs are controller-private IDs that can still be
	// destroyed through the API (`#[serde(skip)]`).
	RetiredSessionIDs core.SharedSnapshot[map[string]struct{}] `json:"-"`
	Profiles          []ViewerProfile                          `json:"profiles"`
	// DisabledProfileIDs are configured profiles left out of Profiles
	// because they are disabled. Pickers never offer them, but a request that
	// names one explicitly may use it. Controller-private: never sent to
	// clients (`#[serde(skip)]`).
	DisabledProfileIDs map[string]struct{} `json:"-"`
	// TargetRefusals are configured runtimes left out of Targets because
	// they take no new work, each with Config.EnsureTargetEnabled's refusal,
	// so a request naming one is refused with that reason rather than as an
	// unknown target. Controller-private: never sent to clients.
	TargetRefusals          map[string]core.Refusal      `json:"-"`
	Targets                 []ViewerTarget               `json:"targets"`
	TargetAvailabilityNotes []wiretypes.AvailabilityNote `json:"target_availability_notes,omitempty" serde:"default"`
	// NoContainerEngine is the daemon's RuntimeAvailability.NoContainerEngine.
	NoContainerEngine bool           `json:"no_container_engine,omitempty" serde:"default"`
	Bundles           []ViewerBundle `json:"bundles"`
	// ReviewConfig is the bounded part of `[review]` needed to report whether
	// review is armed. Reviewer model and effort remain controller-private.
	ReviewConfig ViewerReviewConfig `json:"review_config" serde:"default"`
	// Capacity has one entry per host or fleet that can be probed. Empty until
	// the phone server's capacity poller has published a reading.
	Capacity []ViewerTargetCapacity `json:"capacity,omitempty" serde:"default"`
	// LaunchFailures are recent failed launches, independent of provisional
	// session rollback.
	LaunchFailures    []ViewerLaunchFailure `json:"launch_failures,omitempty" serde:"default"`
	HasStagingWarning bool                  `json:"-"`
	// Notices are safe background notices, retained even after a session is
	// destroyed.
	Notices []wiretypes.RuntimeNotice `json:"notices,omitempty" serde:"default"`
	// DecisionCards is the open Decision Cards by decision ID. Never part of
	// the snapshot or delta wire: the viewer feed sends them one frame per
	// card.
	DecisionCards core.SnapshotMap[string, core.DecisionCard] `json:"-"`
}

// ViewerSessions is the public wire shape of the session rows: an array in
// the JSON (serde `from = "Vec<ViewerSession>", into = "Vec<ViewerSession>"`),
// shared rows in process. The rows are keyed by id.
type ViewerSessions struct {
	Rows        core.SnapshotMap[string, ViewerSession]
	indexedRows core.SnapshotMap[string, ViewerSession]
	feedRows    core.SnapshotMap[string, struct{}]
}

// IndexBrowserFeed updates candidate membership for these exact rows.
func (s *ViewerSessions) IndexBrowserFeed() {
	candidate := func(row *ViewerSession) bool {
		return row != nil && isDirectlyIncludedInBrowserFeed(row, nil, nil)
	}
	sameMembership := func(a, b *ViewerSession) bool { return candidate(a) == candidate(b) }
	for id, row := range s.indexedRows.Changes(s.Rows, sameMembership) {
		if candidate(row) {
			s.feedRows.Insert(id, struct{}{})
		} else {
			s.feedRows.Remove(id)
		}
	}
	s.indexedRows = s.Rows
}

// Get is the session with this id.
func (s ViewerSessions) Get(id string) (*ViewerSession, bool) {
	row := s.Rows.GetShared(id)
	return row, row != nil
}

// getShared is the shared row for this id.
func (s ViewerSessions) getShared(id string) *ViewerSession {
	return s.Rows.GetShared(id)
}

// Iter walks the rows in id order.
func (s ViewerSessions) Iter() iter.Seq[*ViewerSession] {
	return func(yield func(*ViewerSession) bool) {
		for row := range s.Rows.Values() {
			if core.TestFixturesEnabled() {
				viewerSessionScanVisits.Add(1)
			}
			if !yield(row) {
				return
			}
		}
	}
}

func (s ViewerSessions) Len() int {
	return s.Rows.Len()
}

func (s ViewerSessions) IsEmpty() bool {
	return s.Rows.IsEmpty()
}

// Push adds or replaces the row with this session's id.
func (s *ViewerSessions) Push(session ViewerSession) {
	s.Rows.Insert(session.ID, session)
}

// ViewerSessionsFromRows is `From<Vec<ViewerSession>>` and FromIterator.
func ViewerSessionsFromRows(rows []ViewerSession) ViewerSessions {
	var sessions ViewerSessions
	for _, row := range rows {
		sessions.Rows.Insert(row.ID, row)
	}
	return sessions
}

// IntoRows is `From<ViewerSessions> for Vec<ViewerSession>`: the rows in id
// order.
func (s ViewerSessions) IntoRows() []ViewerSession {
	rows := make([]ViewerSession, 0, s.Rows.Len())
	for row := range s.Rows.IntoValues() {
		rows = append(rows, row)
	}
	return rows
}

// MarshalJSON writes the array form.
func (s ViewerSessions) MarshalJSON() ([]byte, error) {
	return core.SerdeJSON(s.IntoRows())
}

// UnmarshalJSON reads the array form.
func (s *ViewerSessions) UnmarshalJSON(data []byte) error {
	var members []json.RawMessage
	if err := json.Unmarshal(data, &members); err != nil {
		return err
	}
	rows := make([]ViewerSession, len(members))
	for i, member := range members {
		if err := core.SerdeDecodeStruct(member, &rows[i], true); err != nil {
			return err
		}
	}
	*s = ViewerSessionsFromRows(rows)
	return nil
}

// ViewerChildren is each parent's direct children with their durable kind, so
// the projection can tell reviewers from workers without loading the child
// records.
type ViewerChildren = core.SnapshotMap[string, core.SnapshotMap[string, core.SubagentKind]]

// ViewerLaunchFailure carries the launch failure's reason so a client can
// show why a session never came up. The reason is the provisioning error
// chain, the same text the session's `last_error` already publishes through
// `mj events`; it is not the full local diagnostic file, which can hold
// credentials.
type ViewerLaunchFailure struct {
	CreatedAtMs int64 `json:"created_at_ms,omitempty" serde:"default"`
	// ID identifies the notice itself, so the browser can dismiss one. It is
	// not a session id.
	ID          string `json:"id"`
	WorkspaceID string `json:"workspace_id"`
	// SessionID is the session the failed launch was for, when one had been
	// published. Absent when the launch failed before any session record
	// existed.
	SessionID *string `json:"session_id,omitempty" serde:"default"`
	// Error is why the launch failed, when the action recorded a reason.
	Error *string `json:"error,omitempty" serde:"default"`
	// Dismissed is set when a person dismissed the alert in a browser. The
	// entry stays so `mj wait` still reports the failure; browsers omit it.
	Dismissed bool `json:"-"`
}

// launchFailuresDrawn is a copy of failures as a browser draws them: each
// error, which a provisioning tool may have written, has its controls escaped
// in place (core.VisibleReport), and the dismissed ones left out. failures
// itself stays raw, because `mj wait` reports the error as written and a
// dismissed failure is still a failure. A nil list stays nil.
func launchFailuresDrawn(failures []ViewerLaunchFailure) []ViewerLaunchFailure {
	if failures == nil {
		return nil
	}
	drawn := make([]ViewerLaunchFailure, 0, len(failures))
	for _, failure := range failures {
		if failure.Dismissed {
			continue
		}
		if text := failure.Error; text != nil {
			escaped := core.VisibleReport(*text)
			failure.Error = &escaped
		}
		drawn = append(drawn, failure)
	}
	return drawn
}

// ViewerKeptEnvironment is the size and attached directories of the
// environment a sub-agent's Move keeps (ViewerSession.MoveKeepsTarget).
type ViewerKeptEnvironment struct {
	ResourceAllocation core.SessionResourceAllocation `json:"resource_allocation,omitempty" serde:"default"`
	AdditionalMounts   []core.AdditionalMount         `json:"additional_mounts,omitempty" serde:"default"`
}

// UnmarshalJSON decodes the interface-typed size, which json cannot.
func (e *ViewerKeptEnvironment) UnmarshalJSON(data []byte) error {
	var decoded struct {
		ResourceAllocation json.RawMessage        `json:"resource_allocation" serde:"default"`
		AdditionalMounts   []core.AdditionalMount `json:"additional_mounts" serde:"default"`
	}
	if err := core.SerdeDecodeStruct(data, &decoded, true); err != nil {
		return err
	}
	kept := ViewerKeptEnvironment{AdditionalMounts: decoded.AdditionalMounts}
	if decoded.ResourceAllocation != nil && string(decoded.ResourceAllocation) != "null" {
		allocation, err := core.UnmarshalSessionResourceAllocationJSON(decoded.ResourceAllocation)
		if err != nil {
			return err
		}
		kept.ResourceAllocation = allocation
	}
	*e = kept
	return nil
}

// ViewerSnapshotFromConfigState builds the public projection. In particular,
// this never copies profile homes/environment, SSH hosts/keys, container
// environment, AWS details, concrete resource locators, native session IDs,
// or raw error strings.
func ViewerSnapshotFromConfigState(config *core.Config, state *core.StateState, revision uint64) ViewerSnapshot {
	var children ViewerChildren
	for _, relation := range state.Subagents.All() {
		byChild := children.Entry(relation.ParentSessionID).OrInsertWith(core.NewSnapshotMap[string, core.SubagentKind])
		byChild.Insert(relation.ChildSessionID, relation.Kind)
	}
	snapshot := ViewerSnapshotFromConfigRecords(config, state, revision, state.Sessions.Values(), children, chat.NewSessionNames(state).Suffixes, nil)
	if viewerSnapshotFixtureAdjust != nil {
		viewerSnapshotFixtureAdjust(&snapshot, state)
	}
	return snapshot
}

// viewerSnapshotFixtureAdjust is Rust's `#[cfg(test)]` block of
// `ViewerSnapshot::from_config_state`, which makes each fixture row live,
// transitioning or suspendable as its record says. Only this package's tests
// set it (server_viewer_types_test.go).
var viewerSnapshotFixtureAdjust func(snapshot *ViewerSnapshot, state *core.StateState)

// ViewerSnapshotFromConfigRecords is ViewerSnapshotFromConfigState over an
// explicit record iterator; failedLaunchRetries is nil when unknown.
func ViewerSnapshotFromConfigRecords(
	config *core.Config,
	state *core.StateState,
	revision uint64,
	records iter.Seq[*core.SessionRecord],
	children ViewerChildren,
	suffixes core.SnapshotMap[string, string],
	failedLaunchRetries map[string]struct{},
) ViewerSnapshot {
	// Snapshot-local interning shares storage without caching compatibility
	// decisions.
	targetIDs := slices.Sorted(maps.Keys(config.Targets))
	targetLists := map[string][]string{}
	internList := func(ids []string) []string {
		key := strings.Join(ids, "\x00")
		if existing, ok := targetLists[key]; ok {
			return existing
		}
		targetLists[key] = ids
		return ids
	}
	countSuspendable := func(parentID string) int {
		direct := children.GetShared(parentID)
		if direct == nil {
			return 0
		}
		count := 0
		for childID := range direct.Keys() {
			if state.CanSuspendOwnedChild(childID) {
				count++
			}
		}
		return count
	}
	var sessions ViewerSessions
	for session := range records {
		if core.TestFixturesEnabled() {
			viewerRowVisits.Add(1)
		}
		checkout, err := state.Checkout(session.ID)
		if err != nil {
			panic("viewer session has a valid checkout owner: " + err.Error())
		}
		configurationIssue, hasConfigurationIssue := session.ConfigurationIssueIn(checkout, config)
		resumeRefusals := map[string]l10n.Message{}
		var incompatibleIDs, compatibleIDs []string
		for _, targetID := range targetIDs {
			if _, err := client.ResumeCompatibilityWithCheckout(session, checkout, config, targetID); err != nil {
				resumeRefusals[targetID] = ResumeRefusalWords(err)
				incompatibleIDs = append(incompatibleIDs, targetID)
			} else {
				compatibleIDs = append(compatibleIDs, targetID)
			}
		}
		// A sub-agent child works in its parent's checkout and owns no
		// worktree, so its project identity has to come from the parent; its
		// own record would name the parent's session id.
		project := state.ProjectIdentitySession(session)
		source := project.ProjectSource(config)
		var subagentParentID, subagentTaskName *string
		subagentOrchestrator, borrowed := false, false
		reviewerLaunch := false
		if subagent := state.Subagents.GetShared(session.ID); subagent != nil {
			parent, task := subagent.ParentSessionID, subagent.TaskName
			subagentParentID, subagentTaskName = &parent, &task
			subagentOrchestrator = subagent.Orchestrator
			owns, _ := state.OwnsEnvironment(session.ID)
			borrowed = !owns
			reviewerLaunch = subagent.Kind == core.SubagentKindReviewer
		}
		var subagentSessionIDs, reviewerSessionIDs []string
		if own := children.GetShared(session.ID); own != nil {
			for id, kind := range own.All() {
				subagentSessionIDs = append(subagentSessionIDs, id)
				if *kind == core.SubagentKindReviewer {
					reviewerSessionIDs = append(reviewerSessionIDs, id)
				}
			}
		}
		start := session.StartSelection()
		review := state.EffectiveReviewConfig(&config.Review, session.ID)
		var failedLaunchRetry bool
		if failedLaunchRetries == nil {
			failedLaunchRetry = store.FailedFirstLaunch(session, state.IsSubagentSession(session.ID), nil)
		} else {
			_, failedLaunchRetry = failedLaunchRetries[session.ID]
		}
		lifecycle := sessionruntime.ViewerLifecycleCategoryOf(session.State)
		if failedLaunchRetry {
			lifecycle = sessionruntime.ViewerLifecycleCategoryFailed
		}
		var subagents core.SubagentPolicy
		if session.Subagents != nil {
			subagents = *session.Subagents
		}
		var publicationState *core.PublicationState
		if value, ok := session.PublicationStateIn(checkout); ok {
			publicationState = &value
		}
		var managedCheckoutKind *core.ManagedCheckoutKind
		if worktree := checkout.ManagedWorktree(); worktree != nil {
			kind := worktree.Kind
			managedCheckoutKind = &kind
		}
		var givenTitle *string
		if name, ok := session.GivenName(); ok {
			givenTitle = &name
		}
		stateName := session.State.AsStr()
		switch session.State {
		case core.SessionStateClosing:
			stateName = "suspending"
		case core.SessionStateStopped:
			stateName = "suspended"
		default:
		}
		var launchError *string
		if failedLaunchRetry || session.State == core.SessionStateError || session.State == core.SessionStateStopped {
			launchError = cloneStringPointer(session.LastError)
		}
		if launchError == nil {
			if publicError, ok := session.PublicError(); ok {
				launchError = &publicError
			}
		}
		var launchErrorKind core.SessionFailureKind
		var launchErrorWords *l10n.Message
		if launchError != nil {
			launchErrorKind = session.FailureKind()
			launchErrorWords = session.LastErrorWords()
		}
		var reviewUnavailable *string
		var reviewUnavailableWords *l10n.Message
		if reason, ok := session.ReviewUnavailable(); ok {
			english := reason.English()
			reviewUnavailable = &english
			reviewUnavailableWords = &reason
		}
		var executionEnforcement *core.ExecutionEnforcement
		if enforcement, ok := session.ExecutionEnforcement(config); ok {
			executionEnforcement = &enforcement
		}
		var resourceAllocation *core.SessionResourceAllocation
		if session.ResourceAllocation != nil {
			allocation := session.ResourceAllocation
			resourceAllocation = &allocation
		}
		var moveKeepsTarget *ViewerKeptEnvironment
		if state.MoveKeepsTarget(session.ID) {
			applied := core.AppliedContainerSettingsOf(session)
			moveKeepsTarget = &ViewerKeptEnvironment{
				ResourceAllocation: applied.ResourceAllocation,
				AdditionalMounts:   slices.Clone(applied.AdditionalMounts),
			}
		}
		row := ViewerSession{
			MoveKeepsTarget:           moveKeepsTarget,
			MoveExcludedHarnesses:     core.MoveProfileEligibility(session, checkout, config, reviewerLaunch).ExcludedHarnesses(),
			Attention:                 core.SessionAttentionUnknown,
			NotificationsIgnored:      session.NotificationsIgnored,
			WorkCompleteIgnored:       session.WorkCompleteIgnored,
			OracleChoice:              cloneSubagentChoice(session.OracleChoice),
			Subagents:                 subagents,
			At:                        start.At,
			Branch:                    start.Branch,
			Base:                      start.Base,
			NoLaterHistory:            start.NoLaterHistory,
			ContainerUpgradeSupported: core.ContainerSettingsUpgradeSupported(session),
			isSubagentSession:         state.IsSubagentSession(session.ID),
			owningChildrenToSuspend:   countSuspendable(session.ID),
			ID:                        session.ID,
			PublicationState:          publicationState,
			ManagedCheckoutKind:       managedCheckoutKind,
			WorkspaceID:               session.WorkspaceID,
			Title:                     session.ListedTitle(),
			GivenTitle:                givenTitle,
			SubagentParentID:          subagentParentID,
			SubagentTaskName:          subagentTaskName,
			SubagentOrchestrator:      subagentOrchestrator,
			BorrowedWorkspace:         borrowed,
			SubagentSessionIDs:        subagentSessionIDs,
			ReviewerSessionIDs:        reviewerSessionIDs,
			HarnessKind:               session.HarnessKind.ID(),
			ProfileID:                 session.LastProfile,
			BundleID:                  session.BundleID,
			TargetID:                  session.TargetTemplateID,
			State:                     stateName,
			Active:                    session.State.IsActive(),
			CreatedAt:                 session.CreatedAt,
			UpdatedAt:                 session.UpdatedAt,
			HasError:                  session.LastError != nil || hasConfigurationIssue,
			HasCheckpoint:             session.HasRecoveryCopy(),
			FailedLaunchRetry:         failedLaunchRetry,
			ResumeSource:              session.HasResumeSource(state.EnvironmentOwners.GetShared(session.ID)),
			// A session that failed to launch (or a close that left it dead)
			// carries its reason here so a client need not open the local
			// diagnostic to learn why. A failed resume rolls the record back to
			// stopped and leaves its reason in the same field, so that state
			// reports it too; every successful transition clears `last_error`.
			// A new turn also retires a live session's public lifecycle
			// failure.
			//
			// A live session's `last_error` is not published here: it can hold
			// a raw provisioning chain naming profile homes and SSH hosts. A
			// failed lifecycle operation can leave the session alive and still
			// owes the person a reason, so the controller's safe sentence is
			// published whatever state the session is in (#1081).
			LaunchError:               launchError,
			LaunchErrorKind:           launchErrorKind,
			LaunchErrorWords:          launchErrorWords,
			ReviewTrigger:             review.Trigger(),
			ReviewCount:               len(review.Reviewers),
			ReviewUnavailable:         reviewUnavailable,
			ReviewUnavailableWords:    reviewUnavailableWords,
			IncompatibleResumeTargets: internList(incompatibleIDs),
			ResumeRefusals:            resumeRefusals,
			CompatibleResumeTargets:   internList(compatibleIDs),
			ProjectLabel:              source.Short,
			ProjectKey:                projectKey(source.Key),
			DisplayLocation:           project.ProjectTarget(config, session.TargetTemplateID),
			AdditionalMounts:          slices.Clone(session.AdditionalMounts),
			ResourceAllocation:        resourceAllocation,
			Lifecycle:                 lifecycle,
			// Both are replaced for every session by the phone projection,
			// from the one shared activity state.
			ChatPhase:            ViewerChatPhaseIdle,
			ExecutionEnforcement: executionEnforcement,
			// What the durable record alone can justify. The phone server
			// widens these once it knows whether the session manager holds the
			// session and what the agent has advertised.
			Capabilities: ViewerSessionCapabilities{Destroy: true, Rename: true},
		}
		if hasConfigurationIssue {
			row.ConfigurationIssue = new(configurationIssue.English())
			row.ConfigurationIssueWords = &configurationIssue
		}
		if suffix := suffixes.GetShared(session.ID); suffix != nil {
			row.DisplayTitle = row.Title + *suffix
		}
		sessions.Push(row)
	}
	var profiles []ViewerProfile
	for id, profile := range config.EnabledProfiles() {
		var quotaPools []string
		if profile.Kind == core.HarnessKindAntigravity {
			for _, pool := range profile.AntigravityPools() {
				quotaPools = append(quotaPools, pool.Label())
			}
		}
		profiles = append(profiles, ViewerProfile{
			ID:                    id,
			HarnessKind:           profile.Kind.ID(),
			DelegationUnavailable: !profile.Kind.SupportsDelegationTools(),
			QuotaPools:            quotaPools,
			CapabilitiesKey:       profile.CapabilitiesKey(id),
		})
	}
	disabledProfileIDs := map[string]struct{}{}
	for id, profile := range config.Profiles {
		if !profile.Enabled {
			disabledProfileIDs[id] = struct{}{}
		}
	}
	targetRefusals := map[string]core.Refusal{}
	for id := range config.Targets {
		_, err := config.EnsureTargetEnabled(id)
		if refusal, refused := core.RefusalOf(err); refused {
			targetRefusals[id] = refusal
		}
	}
	var viewerTargets []ViewerTarget
	for id, target := range config.EnabledTargets() {
		viewerTarget := ViewerTarget{
			ID:                        id,
			Kind:                      target.KindName(),
			OffersAttachedDirectories: core.OffersAttachedDirectories(target),
			Yolo:                      target.ExecutionPolicyWith(config.Guardian.ContainerPermissions) == core.ExecutionPolicyUnconstrained,
			SubagentsConfigured:       config.Subagents.IsConfigured(),
			OracleConfigured:          config.Subagents.OracleConfigured(),
			ResourceAllocationKind:    core.ResourceAllocationKindFrom(target),
			DefaultCandidate:          config.IsDefaultTarget(id),
		}
		if machine, ok := config.TemplateMachineID(id); ok {
			viewerTarget.Machine = string(machine)
		}
		if mode, ok := target.PermissionModeWith(config.Guardian.ContainerPermissions); ok {
			viewerTarget.PermissionMode = &mode
		}
		switch target.(type) {
		case core.TargetTemplateLocalBare, core.TargetTemplateSshBare:
			viewerTarget.RequiresProjectDirectory = true
		default:
		}
		if reason, ok := core.ContainerMemoryHardLimitReason(target); ok {
			explanation := reason.Explanation()
			viewerTarget.ContainerMemoryHardLimitReason = &explanation
		}
		if host, ok := core.ProjectHistoryHost(target); ok {
			viewerTarget.RecentProjectDirectories = slices.Clone(state.ProjectDirectories(host))
		}
		viewerTargets = append(viewerTargets, viewerTarget)
	}
	var bundles []ViewerBundle
	for _, id := range slices.Sorted(maps.Keys(config.Bundles)) {
		bundle := config.Bundles[id]
		viewerBundle := ViewerBundle{ID: id, PrimaryRepository: bundle.PrimaryRepo, DefaultContainerSize: bundle.DefaultHostContainerSize()}
		for _, repository := range bundle.Repositories {
			viewerBundle.Repositories = append(viewerBundle.Repositories, ViewerRepository{
				ID:          repository.ID,
				Github:      repository.DisplayGithub(),
				Destination: repository.Destination,
			})
		}
		bundles = append(bundles, viewerBundle)
	}
	language := config.Language
	if language == "" {
		language = core.DefaultLanguageChoice()
	}
	toolOutput := config.Advanced.ToolOutput
	if toolOutput == "" {
		toolOutput = core.DefaultToolOutput()
	}
	return ViewerSnapshot{
		LastSubagentPolicies:    maps.Clone(state.LastSubagentPolicies),
		OracleConfigured:        config.Subagents.OracleConfigured(),
		OrchestratorsConfigured: config.OrchestratorsConfigured(),
		PrimaryConfigured:       config.Subagents.PrimaryConfigured(),
		OperatorAway:            state.OperatorPresence.Away,
		OperatorAwayRevision:    state.OperatorPresence.Revision,
		AutoAfkMinutes:          config.Advanced.AutoAfkMinutes,
		ToolOutput:              toolOutput,
		ToolOutputLines:         config.Advanced.ToolOutputLines,
		Language:                language,
		SubagentsConfigured:     config.Subagents.IsConfigured(),
		Revision:                revision,
		GeneratedAt:             strconv.FormatUint(nowUnix(), 10),
		ServerTimeMs:            core.EpochMillis(),
		ServerVersion:           core.PackageVersion,
		Sessions:                sessions,
		Profiles:                profiles,
		DisabledProfileIDs:      disabledProfileIDs,
		TargetRefusals:          targetRefusals,
		Targets:                 viewerTargets,
		Bundles:                 bundles,
		ReviewConfig: ViewerReviewConfig{
			Trigger:   config.Review.Trigger(),
			Reviewers: slices.Clone(config.Review.Reviewers),
		},
	}
}

// projectKey is a stable, opaque grouping key for a project.
//
// The controller's own project identity is a bundle, filesystem path, or Git
// remote, and this projection publishes neither. A digest groups exactly as
// well and says nothing: two sessions in the same project share a key, and a
// key on its own reveals no source.
func projectKey(identity string) string {
	digest := sha256.Sum256([]byte(identity))
	return core.LowerHex(digest[:8])
}

// HasResumeSource is whether Resume has something to work from:
// SessionRecord.HasResumeSource, or a failed first launch, which Resume
// runs again.
func (s *ViewerSession) HasResumeSource() bool {
	return s.FailedLaunchRetry || s.ResumeSource
}

// ApiActivity is one interpretation for both current-state persistence and
// live API delivery.
func (s *ViewerSession) ApiActivity() core.ApiActivityState {
	return core.ApiActivityState{
		State:           s.State,
		Details:         cloneActivityDetails(s.ActivityDetails),
		IsIdle:          s.IsIdle,
		WaitingForInput: len(s.PendingElicitations) > 0,
		CapacityRetry:   s.CapacityRetry != nil,
	}
}

// ViewerSession is one session in the public projection. Rust:
// deny_unknown_fields. Members that are private to the daemon are
// `#[serde(skip)]` (`json:"-"`).
//
// ResumeRefusalWords is the reason client.ResumeCompatibilityWithCheckout
// gives for a target, which that function writes for the person choosing it.
func ResumeRefusalWords(err error) l10n.Message {
	if refusal, ok := core.RefusalOf(err); ok {
		return refusalWords(&refusal)
	}
	return l10n.Msg("%s", err.Error())
}

type ViewerSession struct {
	Attention             core.SessionAttention       `json:"attention" serde:"default"`
	UnreadFrontier        *uint64                     `json:"unread_frontier,omitempty" serde:"default"`
	NotificationDismissal core.NotificationDismissal  `json:"notification_dismissal" serde:"default"`
	NotificationCard      *wiretypes.NotificationCard `json:"notification_card" serde:"default"`
	FormHolder            *string                     `json:"form_holder,omitempty" serde:"default"`
	// NotificationsIgnored: the session raises no notifications; its
	// attention still renders.
	NotificationsIgnored bool                 `json:"notifications_ignored,omitempty" serde:"default"`
	WorkCompleteIgnored  bool                 `json:"work_complete_ignored,omitempty" serde:"default"`
	OracleChoice         *core.SubagentChoice `json:"oracle_choice,omitempty" serde:"default"`
	ReviewTrigger        core.ReviewTrigger   `json:"review_trigger" serde:"default"`
	ReviewCount          int                  `json:"review_count" serde:"default"`
	// Reasons for unavailable actions, worded for each reader in shownIn.
	PushUnavailable   *string `json:"push_unavailable,omitempty" serde:"default"`
	ReviewUnavailable *string `json:"review_unavailable,omitempty" serde:"default"`
	// ReviewUnavailableWords is ReviewUnavailable in pieces: each delivery
	// words it in the language of the client it goes to (shownIn). Not on
	// the wire.
	ReviewUnavailableWords *l10n.Message `json:"-"`
	// ContainerUpgradeSupported is the daemon's creation-settings comparison,
	// also used by Restart itself.
	ContainerUpgradeSupported bool `json:"container_upgrade_supported,omitempty" serde:"default"`
	// isSubagentSession is the in-process identity used by `mj sessions`;
	// deliberately not part of the viewer or API JSON contract.
	isSubagentSession       bool `json:"-"`
	owningChildrenToSuspend int  `json:"-"`
	// SupportsOpenRequest is whether the session's worker keeps a persistent
	// open request (relay protocol 64 and later). In-process only, like
	// isSubagentSession: the notification message rule needs it, the JSON
	// contract does not.
	SupportsOpenRequest bool `json:"-"`
	// RelayState is session-detail diagnostics from the same observation as
	// IsIdle.
	RelayState *RelayState         `json:"-"`
	Subagents  core.SubagentPolicy `json:"subagents" serde:"default"`
	// At is the commit the workspace started checked out at, when one was
	// named.
	At *string `json:"at,omitempty" serde:"default"`
	// Branch is the branch created at At, or the existing branch checked out
	// without it.
	Branch *string `json:"branch,omitempty" serde:"default"`
	// Base is the diff base the session was started with; At unless another
	// was named.
	Base *string `json:"base,omitempty" serde:"default"`
	// NoLaterHistory is whether the workspace started with At, Base and their
	// ancestors only, as StartSessionRequest.NoLaterHistory asked.
	NoLaterHistory               bool                             `json:"no_later_history,omitempty" serde:"default"`
	TargetedTurnControlSupported bool                             `json:"targeted_turn_control_supported" serde:"default"`
	TurnControls                 *core.TurnControls               `json:"turn_controls,omitempty" serde:"default"`
	NativeSubagents              []core.NativeAgent               `json:"native_subagents,omitempty" serde:"default"`
	NativeSubagentAttention      map[string]core.SessionAttention `json:"native_subagent_attention,omitempty" serde:"default"`
	Steering                     *core.SteeringOperation          `json:"steering,omitempty" serde:"default"`
	ActivePromptID               *string                          `json:"active_prompt_id,omitempty" serde:"default"`
	CancellingPromptID           *string                          `json:"cancelling_prompt_id,omitempty" serde:"default"`
	CapacityRetry                *core.CapacityRetry              `json:"capacity_retry,omitempty" serde:"default"`
	RetryAssessmentPending       bool                             `json:"retry_assessment_pending" serde:"default"`
	QuotaRecovery                *core.QuotaRecovery              `json:"quota_recovery,omitempty" serde:"default"`
	ID                           string                           `json:"id"`
	PublicationState             *core.PublicationState           `json:"publication_state,omitempty" serde:"default"`
	ManagedCheckoutKind          *core.ManagedCheckoutKind        `json:"managed_checkout_kind,omitempty" serde:"default"`
	WorkspaceID                  string                           `json:"workspace_id,omitempty" serde:"default"`
	Title                        string                           `json:"title"`
	// DisplayTitle includes a disambiguating suffix only when names collide.
	DisplayTitle string `json:"display_title,omitempty" serde:"default"`
	// GivenTitle is the name a person or the harness gave the session, which
	// a rename prompt starts from. Absent while the listed Title is only the
	// title the session was created with.
	GivenTitle *string `json:"given_title,omitempty" serde:"default"`
	// SubagentParentID is the parent ownership for a borrowed-target child
	// session.
	SubagentParentID *string `json:"subagent_parent_id,omitempty" serde:"default"`
	// SubagentTaskName is the stable task label chosen by the parent when it
	// spawned this child.
	SubagentTaskName *string `json:"subagent_task_name,omitempty" serde:"default"`
	// SubagentOrchestrator is whether this child is a depth-1 orchestrator
	// that may delegate to its own workers.
	SubagentOrchestrator bool `json:"subagent_orchestrator,omitempty" serde:"default"`
	BorrowedWorkspace    bool `json:"borrowed_workspace,omitempty" serde:"default"`
	// MoveKeepsTarget is present when a Move must leave this session on its
	// current target, size and attached directories (state.MoveKeepsTarget):
	// a sub-agent working in another session's environment. It holds the size
	// and directories that environment runs with
	// (core.AppliedContainerSettingsOf), which preparation compares a Move's
	// request with and which can differ from the ones saved on the record for
	// a later container (ResourceAllocation, AdditionalMounts).
	MoveKeepsTarget *ViewerKeptEnvironment `json:"move_keeps_target,omitempty" serde:"default"`
	// SubagentSessionIDs are the direct children of this parent, workers and
	// reviewers alike. Children are deliberately never nested.
	SubagentSessionIDs []string `json:"subagent_session_ids,omitempty" serde:"default"`
	// ReviewerSessionIDs are the children in SubagentSessionIDs that are
	// reviewers. The rest are workers, so a client lists each kind from this
	// one field.
	ReviewerSessionIDs []string `json:"reviewer_session_ids,omitempty" serde:"default"`
	// MoveExcludedHarnesses are harness IDs that cannot carry this session.
	MoveExcludedHarnesses []string `json:"move_excluded_harnesses,omitempty" serde:"default"`
	HarnessKind           string   `json:"harness_kind"`
	ProfileID             string   `json:"profile_id"`
	BundleID              string   `json:"bundle_id"`
	TargetID              string   `json:"target_id"`
	State                 string   `json:"state"`
	// Active is `SessionState::is_active`: the one definition of an open
	// session, which the terminal also uses for its reviewer count.
	Active    bool   `json:"active" serde:"default"`
	CreatedAt string `json:"created_at"`
	UpdatedAt string `json:"updated_at"`
	HasError  bool   `json:"has_error"`
	// HasCheckpoint is whether a legacy archive or published mirror exists,
	// whether or not Resume may restore from it (see ResumeSource).
	HasCheckpoint     bool `json:"has_checkpoint" serde:"default"`
	FailedLaunchRetry bool `json:"failed_launch_retry,omitempty" serde:"default"`
	// ResumeSource is SessionRecord.HasResumeSource for this session,
	// decided at projection (`#[serde(skip)]`).
	ResumeSource bool `json:"-"`
	// ConfigurationIssue is public identifiers and repair guidance only; never
	// raw runtime errors.
	ConfigurationIssue      *string       `json:"configuration_issue,omitempty" serde:"default"`
	ConfigurationIssueWords *l10n.Message `json:"-"`
	// LaunchError is why a launch failed, for a session that ended in the
	// error state. This is the same provisioning error text `last_error`
	// already publishes through `mj events`, surfaced here so `mj
	// sessions`/`mj wait` can show the reason instead of a bare "failed to
	// launch".
	LaunchError *string `json:"launch_error,omitempty" serde:"default"`
	// LaunchErrorKind is what kind of failure LaunchError is, when the
	// controller recorded one: readers decide by it, never by the text.
	LaunchErrorKind core.SessionFailureKind `json:"launch_error_kind,omitempty" serde:"default"`
	// LaunchErrorWords is LaunchError in pieces, when the controller made it
	// in pieces: each delivery words it in the language of the client it
	// goes to (shownIn). Not on the wire.
	LaunchErrorWords *l10n.Message `json:"-"`
	// StorageProblem is "disk full: precision-3260 has 0 B free on / ..."
	// while the disk this session's target writes to is full. The daemon's
	// storage owner decides; automatic recovery waits on the same fact.
	StorageProblem      *string       `json:"storage_problem,omitempty" serde:"default"`
	StorageProblemWords *l10n.Message `json:"-"`
	// Preview is the newest lines of the session's conversation, in
	// English. Each delivery words them in the language of the client it
	// goes to, from PreviewEntries (shownIn), which are not on
	// the wire.
	Preview          []string                         `json:"preview,omitempty" serde:"default"`
	PreviewEntries   []*client.BrowserTranscriptEntry `json:"-"`
	QueuedPrompts    []ViewerQueuedPrompt             `json:"queued_prompts,omitempty" serde:"default"`
	ActiveUserShells []ViewerUserShell                `json:"active_user_shells,omitempty" serde:"default"`
	BackgroundTasks  []ViewerBackgroundTask           `json:"background_tasks,omitempty" serde:"default"`
	ScheduledWakes   []ViewerScheduledWake            `json:"scheduled_wakes,omitempty" serde:"default"`
	// PendingElicitations are the form questions the session is blocked on,
	// published so a phone can answer them. These are the agent's own
	// questions, already visible in the transcript, so they travel whole
	// rather than redacted.
	PendingElicitations   []core.ElicitationRequest `json:"pending_elicitations,omitempty" serde:"default"`
	ConversationAvailable bool                      `json:"conversation_available"`
	// PromptImagesSupported is whether this session's agent advertised support
	// for image content in prompts. The viewer offers the image controls only
	// when it did, and the server refuses images for a session that did not.
	PromptImagesSupported bool `json:"prompt_images_supported" serde:"default"`
	// IncompatibleResumeTargets are the target ids this session cannot resume
	// on. Only the ids travel: the controller's reasons name project paths
	// and SSH hosts, which this projection deliberately keeps on the
	// controller.
	//
	// Retained beside CompatibleResumeTargets so a viewer cached from before
	// that field existed keeps working through a deployment.
	IncompatibleResumeTargets []string `json:"incompatible_resume_targets,omitempty" serde:"default"`
	// ResumeRefusals is the controller's reason for each id in
	// IncompatibleResumeTargets. It names project paths and SSH hosts, so it
	// is never serialized: only in-process validation reads it, to tell the
	// caller why a resume or move was refused, in the language of that caller.
	ResumeRefusals map[string]l10n.Message `json:"-"`
	// CompatibleResumeTargets are the target ids this session can resume on, so
	// the browser never has to subtract one set from another to find out.
	CompatibleResumeTargets []string `json:"compatible_resume_targets,omitempty" serde:"default"`
	// ProjectLabel is the canonical short source label for this session: a
	// bundle name, path leaf, or repository name, never a source path itself.
	ProjectLabel string `json:"project_label,omitempty" serde:"default"`
	// ProjectKey is a stable key for grouping sessions by project. The
	// controller's own source identity stays private, so what travels is a
	// digest of it: enough to group by, and nothing to read.
	ProjectKey string `json:"project_key,omitempty" serde:"default"`
	// DisplayLocation is the configured target's human-facing project
	// location. This is the same target projection the terminal uses while a
	// session is running.
	DisplayLocation string `json:"display_location" serde:"default"`
	// AdditionalMounts are the extra directories attached to this session's
	// container, in the same persisted shape the terminal's container dialog
	// edits.
	AdditionalMounts   []core.AdditionalMount                 `json:"additional_mounts,omitempty" serde:"default"`
	ResourceAllocation *core.SessionResourceAllocation        `json:"resource_allocation,omitempty" serde:"default"`
	Lifecycle          sessionruntime.ViewerLifecycleCategory `json:"lifecycle"`
	Waking             bool                                   `json:"waking,omitempty" serde:"default"`
	// Transitioning: a lifecycle transition temporarily owns this session's
	// conversation. This remains separate from the coarse lifecycle category
	// so Move can hide the old transcript while its durable record is still
	// `Running`.
	Transitioning bool                     `json:"transitioning" serde:"default"`
	Verdict       wiretypes.SessionVerdict `json:"verdict" serde:"default"`
	// LatestEventOrdinal is how far the controller's projection of this
	// session has advanced. A phone compares it against its own read frontier
	// to know what is unread, without fetching a transcript to find out.
	LatestEventOrdinal uint64 `json:"latest_event_ordinal" serde:"default"`
	// LastActivityAtMs is the durable relay receipt watermark from the
	// materialized projection. It remains absent when the background snapshot
	// pipeline has not yet delivered a projection for this session.
	LastActivityAtMs *int64 `json:"last_activity_at_ms,omitempty" serde:"default"`
	// LastMessageAtMs is the durable watermark of the newest non-blank agent
	// text or user-authored text message, in epoch milliseconds. Tool calls,
	// thoughts, generated prompts and status lines do not move it. Absent
	// until the materialized projection records such a message.
	LastMessageAtMs *int64 `json:"last_message_at_ms,omitempty" serde:"default"`
	// ActivityDetails is the structured live activity, absent when no
	// operational relay snapshot is available for this session.
	ActivityDetails *ViewerActivityDetails `json:"activity_details,omitempty" serde:"default"`
	Operation       *ViewerOperation       `json:"operation,omitempty" serde:"default"`
	// MoveRecovery is the safe recovery choices for a failed or cancelled
	// Move. Diagnostics and checkpoint paths remain on the controller; this
	// contains only the settings a person may choose again.
	MoveRecovery *sessiontypes.ViewerMoveRecovery `json:"move_recovery,omitempty" serde:"default"`
	ChatPhase    ViewerChatPhase                  `json:"chat_phase" serde:"default"`
	// IsIdle is: known live activity is idle: no foreground turn, tool, or
	// background work. Missing operational state must not be presented as
	// confirmed idle.
	IsIdle bool `json:"is_idle" serde:"default"`
	// ActivityState is what this session is doing, in the shared vocabulary
	// every part of Mjolnir now uses. Richer than ChatPhase, which has only
	// four values and must keep them: this can also say that the daemon cannot
	// see the worker and report what was last known about it.
	ActivityState *core.ActivityState `json:"activity_state,omitempty" serde:"default"`
	// QuestionMessage is the transcript entry containing the current
	// unanswered question.
	QuestionMessage *string `json:"question_message,omitempty" serde:"default"`
	// Activity is what this session is doing, in the words the dashboard row
	// uses: `Turn 43m36s  Step 12s`, `BG 43m36s`, or `[idle]`.
	Activity string `json:"activity,omitempty" serde:"default"`
	// ConfigOptions are the settings the harness advertised, with the values
	// it accepts.
	ConfigOptions        []ViewerConfigOption       `json:"config_options,omitempty" serde:"default"`
	ExecutionEnforcement *core.ExecutionEnforcement `json:"-"`
	PolicyConfigKeys     []string                   `json:"policy_config_keys,omitempty" serde:"default"`
	// PlanModeActive is whether plan mode is on, or nil when this harness has
	// no plan mode.
	PlanModeActive *bool `json:"plan_mode_active,omitempty" serde:"default"`
	// TurnReview is the review the daemon is running for this session, if
	// any. A phone shows its status as the daemon delivers the verdict
	// automatically.
	TurnReview *ViewerTurnReview `json:"turn_review,omitempty" serde:"default"`
	// AvailableCommands are the Mjolnir commands this session accepts,
	// published rather than hardcoded in the browser: a command list kept in
	// two places is a command list that drifts, which is how `/review` went
	// missing from the phone.
	AvailableCommands []ViewerMjCommand         `json:"available_commands,omitempty" serde:"default"`
	Capabilities      ViewerSessionCapabilities `json:"capabilities"`
}

// UnmarshalJSON reads a row as serde's derived Deserialize does
// (deny_unknown_fields): an absent `attention` is
// unknown and an absent `chat_phase` is idle.
func (s *ViewerSession) UnmarshalJSON(data []byte) error {
	type plain ViewerSession
	decoded := plain{
		Attention: core.SessionAttentionUnknown,
		ChatPhase: ViewerChatPhaseIdle,
	}
	if err := core.SerdeDecodeStruct(data, &decoded, true); err != nil {
		return err
	}
	*s = ViewerSession(decoded)
	return nil
}

// Equal is the derived `PartialEq` of the row: every member, the ones the
// wire skips included. The members the wire writes are compared through their
// serde form, which also reads an absent collection as an empty one.
func (s *ViewerSession) Equal(other *ViewerSession) bool {
	if s == other {
		return true
	}
	if s == nil || other == nil {
		return false
	}
	mine, err := core.SerdeJSON(s)
	if err != nil {
		return false
	}
	theirs, err := core.SerdeJSON(other)
	if err != nil {
		return false
	}
	return bytes.Equal(mine, theirs) &&
		s.isSubagentSession == other.isSubagentSession &&
		s.owningChildrenToSuspend == other.owningChildrenToSuspend &&
		s.SupportsOpenRequest == other.SupportsOpenRequest &&
		s.ResumeSource == other.ResumeSource &&
		reflect.DeepEqual(s.RelayState, other.RelayState) &&
		reflect.DeepEqual(s.ResumeRefusals, other.ResumeRefusals) &&
		// Preview is English: a reader of another language can see a
		// change it does not show, such as one past where English clips.
		slices.EqualFunc(s.PreviewEntries, other.PreviewEntries, (*client.BrowserTranscriptEntry).SameRendering) &&
		reflect.DeepEqual(s.ExecutionEnforcement, other.ExecutionEnforcement)
}

// SetProjectSource applies a resolved controller source while keeping paths
// and remotes out of the public projection.
func (s *ViewerSession) SetProjectSource(source *core.ProjectSourceIdentity) {
	s.ProjectLabel = source.Short
	s.ProjectKey = projectKey(source.Key)
}

// One wire representation for the UI and native API activity facts.
type (
	ViewerActivityDetails = core.ApiActivityDetails
	ViewerActivityKind    = core.ApiActivityKind
)

// ViewerMjCommand is one Mjolnir command a phone may offer for this session.
// Rust: deny_unknown_fields.
type ViewerMjCommand struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	// Source is whether Mjolnir handles this command locally or forwards it
	// to the active agent.
	Source ViewerCommandSource `json:"source"`
	// Argument is what the argument is called, when the command takes one.
	Argument *string `json:"argument,omitempty" serde:"default"`
}

// ViewerCommandSource is where a command runs (snake_case).
type ViewerCommandSource string

const (
	ViewerCommandSourceMj    ViewerCommandSource = "mj"
	ViewerCommandSourceAgent ViewerCommandSource = "agent"
)

// ViewerReviewConfig is the public review configuration: exactly what
// `/review status` needs. Rust: deny_unknown_fields.
type ViewerReviewConfig struct {
	Trigger   core.ReviewTrigger    `json:"trigger"`
	Reviewers []core.SubagentChoice `json:"reviewers" serde:"default"`
}

// ViewerTurnReviewFromRuntime is the phone's view of one review the daemon is
// running.
func ViewerTurnReviewFromRuntime(review *wiretypes.RuntimeReviewView) ViewerTurnReview {
	result := ViewerTurnReview{
		ChildSessionID: cloneStringPointer(review.ChildSessionID),
		Status:         review.Status,
		Source:         review,
	}
	for _, role := range review.Roles {
		result.Roles = append(result.Roles, ViewerReviewRole{
			Label:          role.Label,
			State:          role.State.Label(),
			ChildSessionID: cloneStringPointer(role.ChildSessionID),
		})
	}
	if verdict := review.Verdict; verdict != nil {
		var kind string
		switch verdict.Kind {
		case wiretypes.VerdictKindClean:
			kind = "clean"
		case wiretypes.VerdictKindFindings:
			kind = "findings"
		case wiretypes.VerdictKindFailed:
			kind = "failed"
		default:
			panic("unknown verdict kind " + string(verdict.Kind))
		}
		result.Verdict = &ViewerReviewVerdict{Kind: kind, Text: verdict.Text}
	}
	return result
}

// ViewerWorkspace is one workspace in the projection. Rust:
// deny_unknown_fields.
type ViewerWorkspace struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// LastOpenedAt: workspaces arrive in name order; the viewer opens the most
	// recently opened one when the route names none.
	LastOpenedAt string `json:"last_opened_at"`
}

// ViewerQueuedPrompt is one queued prompt. Rust: deny_unknown_fields.
type ViewerQueuedPrompt struct {
	ID string `json:"id"`
	// Kind is omitted when it is the prompt kind (`QueuedCommandKind::is_prompt`).
	Kind      core.QueuedCommandKind `json:"kind,omitempty" serde:"default"`
	Text      string                 `json:"text"`
	CreatedAt string                 `json:"created_at"`
}

// MarshalJSON omits the default prompt kind, matching serde's is_prompt predicate.
func (p ViewerQueuedPrompt) MarshalJSON() ([]byte, error) {
	type plain ViewerQueuedPrompt
	if p.Kind != nil && p.Kind.IsPrompt() {
		p.Kind = nil
	}
	return json.Marshal(plain(p))
}

// UnmarshalJSON decodes the externally tagged kind and defaults it to prompt.
func (p *ViewerQueuedPrompt) UnmarshalJSON(data []byte) error {
	var decoded struct {
		ID        string          `json:"id"`
		Kind      json.RawMessage `json:"kind" serde:"default"`
		Text      string          `json:"text"`
		CreatedAt string          `json:"created_at"`
	}
	if err := core.SerdeDecodeStruct(data, &decoded, true); err != nil {
		return err
	}
	kind := core.QueuedCommandKind(core.QueuedCommandKindPrompt{})
	if decoded.Kind != nil {
		var err error
		kind, err = core.UnmarshalQueuedCommandKindJSON(decoded.Kind)
		if err != nil {
			return err
		}
	}
	*p = ViewerQueuedPrompt{ID: decoded.ID, Kind: kind, Text: decoded.Text, CreatedAt: decoded.CreatedAt}
	return nil
}

// ViewerUserShell is one running user shell. Rust: deny_unknown_fields.
type ViewerUserShell struct {
	ID          string `json:"id"`
	Command     string `json:"command"`
	StartedAtMs *int64 `json:"started_at_ms"`
}

// ViewerProfile is one profile. Rust: deny_unknown_fields.
type ViewerProfile struct {
	ID                    string                        `json:"id"`
	Availability          wiretypes.AvailabilityVerdict `json:"availability" serde:"default"`
	CapabilitiesKey       string                        `json:"capabilities_key" serde:"default"`
	HarnessKind           string                        `json:"harness_kind"`
	DelegationUnavailable bool                          `json:"delegation_unavailable,omitempty" serde:"default"`
	// QuotaPools: rows exist before the first reading and survive a failed
	// quota probe.
	QuotaPools []string     `json:"quota_pools,omitempty" serde:"default"`
	Quota      *ViewerQuota `json:"quota,omitempty" serde:"default"`
}

// ViewerQuotaWindow is one usage window a harness reports, such as a weekly or
// five-hour limit.
//
// PercentUsed is the complement of the provider's remaining headroom. Quota
// bars show remaining headroom, so viewers convert it back to what is left.
// Rust: deny_unknown_fields.
type ViewerQuotaWindow struct {
	Label string `json:"label"`
	// Pool is the independent model pool, displayed as a separate row for the
	// profile.
	Pool                 *string                       `json:"pool,omitempty" serde:"default"`
	ResetsAtEpochSeconds *int64                        `json:"resets_at_epoch_seconds,omitempty" serde:"default"`
	ResetCountdownStyle  wiretypes.ResetCountdownStyle `json:"reset_countdown_style" serde:"default"`
	BankedResets         *uint64                       `json:"banked_resets,omitempty" serde:"default"`
	PercentUsed          *uint8                        `json:"percent_used,omitempty" serde:"default"`
	// FableRemainingPercent is Claude's remaining Fable allowance, attached
	// only to the master weekly window so surfaces can show both readings
	// without another meter.
	FableRemainingPercent *uint8  `json:"fable_remaining_percent,omitempty" serde:"default"`
	ResetsAt              *string `json:"resets_at,omitempty" serde:"default"`
	// ProjectsExhaustionBeforeReset is whether this window is on course to run
	// out before it resets. The controller already computes this; a phone
	// should not have to.
	ProjectsExhaustionBeforeReset bool `json:"projects_exhaustion_before_reset"`
}

// ViewerQuota is a profile's quota reading. Rust: deny_unknown_fields.
type ViewerQuota struct {
	// Summary is the one-line rendering, kept so a viewer cached from before
	// the structured windows existed keeps working. The Quota page renders
	// Windows.
	Summary  string              `json:"summary"`
	Windows  []ViewerQuotaWindow `json:"windows,omitempty" serde:"default"`
	ResetsAt *string             `json:"resets_at,omitempty" serde:"default"`
	Stale    bool                `json:"stale"`
	// RefreshedAtEpochSeconds is when the reading was taken. A pulled view
	// delivered by push cannot be told from a current one without its age, so
	// this is not optional.
	RefreshedAtEpochSeconds uint64 `json:"refreshed_at_epoch_seconds" serde:"default"`
	// RateLimitedUntilEpochSeconds: the provider said to wait: no probe before
	// this time. The windows are the last good reading, taken at
	// RefreshedAtEpochSeconds.
	RateLimitedUntilEpochSeconds *uint64 `json:"rate_limited_until_epoch_seconds,omitempty" serde:"default"`
	// NextCheckAtEpochSeconds is when the next check runs after a refused one,
	// from `ProfileQuota::next_check_at`; the viewer only formats it.
	NextCheckAtEpochSeconds *uint64 `json:"next_check_at_epoch_seconds,omitempty" serde:"default"`
	// HasError is the error state only. Raw vendor errors may contain paths or
	// account data and remain on the controller.
	HasError bool `json:"has_error"`
	// AccountVerificationURL is the provider's page where the account's owner
	// verifies it, while the provider refuses the account until then. The
	// probe has already checked that it is a page on the provider's sign-in
	// host.
	AccountVerificationURL *string `json:"account_verification_url,omitempty" serde:"default"`
	// AccountIdentityHash identifies the account whose allowance this reading
	// reports, so clients show one quota bar for profiles sharing it. It is a
	// PII-free digest and absent when the harness exposes no account identity.
	AccountIdentityHash *string `json:"account_identity_hash,omitempty" serde:"default"`
	// ExpiredLogin is set while sessions wait on this profile's confirmed
	// expired login, so the Quota page can say how many and give the command
	// that signs in again.
	ExpiredLogin *ViewerExpiredLogin `json:"expired_login,omitempty" serde:"default"`
}

// ViewerExpiredLogin is what the Quota page shows beside a profile whose
// confirmed expired login blocks sessions.
type ViewerExpiredLogin struct {
	BlockedSessions int `json:"blocked_sessions"`
	// LoginCommand is the command that signs the profile in again, worded for
	// the daemon's instance, which the web page does not know.
	LoginCommand string `json:"login_command"`
}

// ViewerTargetCapacity is what one host or fleet has, and how fresh the
// reading is.
//
// Every field that carries a reading is optional, and SampledAtEpochSeconds is
// present whenever any of them is: a reading without its age cannot be told
// from a stale one, which is exactly the case where it matters. Rust:
// deny_unknown_fields.
type ViewerTargetCapacity struct {
	ID string `json:"id"`
	// Label is the host or fleet as a person names it. Never a locator, an
	// address or a full path.
	Label            string   `json:"label"`
	TargetIDs        []string `json:"target_ids"`
	CPUPercent       *uint8   `json:"cpu_percent,omitempty" serde:"default"`
	MemoryUsedBytes  *uint64  `json:"memory_used_bytes,omitempty" serde:"default"`
	MemoryTotalBytes *uint64  `json:"memory_total_bytes,omitempty" serde:"default"`
	LogicalCores     *uint64  `json:"logical_cores,omitempty" serde:"default"`
	// ContainerCapacity is the hard CPU and RAM commitments for the container
	// targets on this host. AWS fleets do not have one shared container budget
	// and leave this absent.
	ContainerCapacity *core.HostContainerCapacity `json:"container_capacity,omitempty" serde:"default"`
	DiskTotalBytes    *uint64                     `json:"disk_total_bytes,omitempty" serde:"default"`
	// VirtualMachines is how many machines a fleet is running. Absent for a
	// plain host.
	VirtualMachines       *uint64 `json:"virtual_machines,omitempty" serde:"default"`
	SampledAtEpochSeconds *uint64 `json:"sampled_at_epoch_seconds,omitempty" serde:"default"`
	Refreshing            bool    `json:"refreshing"`
	Stale                 bool    `json:"stale"`
	// HasError is whether the last probe failed. The probe's own message names
	// hosts and commands, so it stays on the controller.
	HasError bool `json:"has_error"`
	// Storage is the storage owner's verdict on each filesystem Mjolnir writes
	// to here; for a fleet, on each instance.
	Storage []ViewerTargetStorage `json:"storage,omitempty" serde:"default"`
}

// ViewerTargetStorage is the verdict on one filesystem. Rust:
// deny_unknown_fields.
type ViewerTargetStorage struct {
	// Machine is the machine, for a fleet; absent for a plain host.
	Machine        *string `json:"machine,omitempty" serde:"default"`
	Mount          string  `json:"mount"`
	AvailableBytes uint64  `json:"available_bytes"`
	// ReservedBytes is the free bytes the filesystem keeps for root, which
	// Mjolnir cannot use.
	ReservedBytes uint64                `json:"reserved_bytes"`
	Condition     core.StorageCondition `json:"condition"`
	// Detail is the sentence a full or low filesystem owes the person.
	Detail      *string       `json:"detail,omitempty" serde:"default"`
	DetailWords *l10n.Message `json:"-"`
}

// ViewerTargetStorageList is `ViewerTargetStorage::list`.
func ViewerTargetStorageList(views []*core.TargetStorageView, fleet bool) []ViewerTargetStorage {
	var list []ViewerTargetStorage
	for _, view := range views {
		for i := range view.Filesystems {
			filesystem := &view.Filesystems[i]
			entry := ViewerTargetStorage{
				Mount:          filesystem.Mount,
				AvailableBytes: filesystem.AvailableBytes,
				ReservedBytes:  filesystem.ReservedBytes,
				Condition:      filesystem.Condition,
			}
			if fleet {
				host := view.Host
				entry.Machine = &host
			}
			if filesystem.Condition != core.StorageConditionOk {
				words := view.ExplanationWords(filesystem)
				entry.Detail = new(words.English())
				entry.DetailWords = &words
			}
			list = append(list, entry)
		}
	}
	return list
}

// ViewerTarget is one target. Rust: deny_unknown_fields.
type ViewerTarget struct {
	ID   string `json:"id"`
	Kind string `json:"kind"`
	// Machine is the id of the machine the target runs on (`local` for this
	// computer), so a surface can list runtimes by machine. Empty when the
	// target names a machine the configuration no longer has.
	Machine string `json:"machine,omitempty" serde:"default"`
	// PermissionMode is the approval mode of a bare target; nil for an
	// isolated runtime.
	PermissionMode *core.PermissionMode `json:"permission_mode,omitempty" serde:"default"`
	// Yolo is whether the harness runs without approvals here, which selects
	// the YOLO sub-agent and oracle choices.
	Yolo bool `json:"yolo" serde:"default"`
	// SubagentsConfigured is whether the Mjolnir sub-agent choices this target
	// would use are configured. A YOLO target reads its own set.
	SubagentsConfigured bool `json:"subagents_configured" serde:"default"`
	// OracleConfigured is whether the oracle this target would use is
	// configured.
	OracleConfigured bool `json:"oracle_configured" serde:"default"`
	// ResourceAllocationKind is the target sizing class, used for create
	// validation and the size picker.
	ResourceAllocationKind core.ResourceAllocationKind `json:"resource_allocation_kind" serde:"default"`
	// OffersAttachedDirectories is whether launch forms offer attaching host
	// directories here (core.OffersAttachedDirectories): false for Nitro and
	// bare targets.
	OffersAttachedDirectories bool `json:"offers_attached_directories"`
	RequiresProjectDirectory  bool `json:"requires_project_directory"`
	// RememberedContainerSize is the size last saved for this target's
	// physical container host. DefaultResourceAllocation already takes it
	// into account; a size the target configures outranks it.
	RememberedContainerSize *core.HostContainerSize `json:"remembered_container_size,omitempty" serde:"default"`
	// ContainerHostLimits is the latest reported host CPU and memory totals,
	// when available.
	ContainerHostLimits *core.HostContainerSize `json:"container_host_limits,omitempty" serde:"default"`
	// ContainerCapacity is the hard-budget projection to prefer for
	// new-session admission and for showing the RAM left. ContainerHostLimits
	// remains for older clients.
	ContainerCapacity *core.HostContainerCapacity `json:"container_capacity,omitempty" serde:"default"`
	// ContainerMemoryHardLimitReason is why the target refuses to overcommit
	// RAM, if it does.
	ContainerMemoryHardLimitReason *string `json:"container_memory_hard_limit_reason,omitempty" serde:"default"`
	// DefaultResourceAllocation is the size a session gets on this container
	// target when neither the launch nor its project sets one, to show: a
	// launch that leaves the size out gets the daemon's current default.
	DefaultResourceAllocation *core.SessionResourceAllocation `json:"default_resource_allocation,omitempty" serde:"default"`
	// DefaultContainerSizeSource is where DefaultResourceAllocation came
	// from: target, remembered or baseline.
	DefaultContainerSizeSource core.ContainerSizeSource `json:"default_container_size_source,omitempty" serde:"default"`
	// RuntimeMissing is whether the engine command is absent on the daemon
	// host. HTTP admission checks this installation fact independently of the
	// last probe.
	RuntimeMissing   bool                          `json:"runtime_missing,omitempty" serde:"default"`
	DefaultCandidate bool                          `json:"default_candidate,omitempty" serde:"default"`
	Availability     wiretypes.AvailabilityVerdict `json:"availability" serde:"default"`
	// RecentProjectDirectories are the recent raw project directories for this
	// target's physical host. Managed targets intentionally publish an empty
	// list because they select a configured bundle rather than a host
	// checkout.
	RecentProjectDirectories []string `json:"recent_project_directories" serde:"default"`
}

// ViewerBundle is one bundle. Rust: deny_unknown_fields.
type ViewerBundle struct {
	ID                string             `json:"id"`
	PrimaryRepository string             `json:"primary_repository"`
	Repositories      []ViewerRepository `json:"repositories"`
	// DefaultContainerSize is the bundle's configured default container
	// size (`[bundles.<id>]` cpus/memory), when it sets one. Surfaces show
	// it; the create path reads the size from live config instead.
	DefaultContainerSize *core.HostContainerSize `json:"default_container_size,omitempty" serde:"default"`
}

// ViewerRepository is one repository of a bundle. Rust: deny_unknown_fields.
type ViewerRepository struct {
	ID          string  `json:"id"`
	Github      *string `json:"github"`
	Destination string  `json:"destination"`
}

// ViewerSessionCapabilities is what a phone may do with one session, as the
// controller sees it.
//
// The viewer renders a control because a flag here is true, and for no other
// reason. Deciding legality in the browser means copying controller policy
// into JavaScript, where it drifts silently: the browser cannot know that a
// session is unmanaged, that a lifecycle operation holds it, or that the
// harness never advertised the option a control would change. Rust:
// deny_unknown_fields.
type ViewerSessionCapabilities struct {
	StartReview  bool `json:"start_review" serde:"default"`
	PushBranch   bool `json:"push_branch" serde:"default"`
	ClearContext bool `json:"clear_context" serde:"default"`
	Open         bool `json:"open"`
	// ReadHistory is a stopped sub-agent whose stored conversation can be read
	// but not opened live. Open still gates the live conversation and
	// composer.
	ReadHistory bool `json:"read_history" serde:"default"`
	Prompt      bool `json:"prompt"`
	RunShell    bool `json:"run_shell"`
	// InterruptTurn cancels the turn the agent is working on now, leaving the
	// session alive.
	InterruptTurn bool `json:"interrupt_turn"`
	// CancelOperation cancels the provision, resume or stop currently running.
	CancelOperation     bool `json:"cancel_operation"`
	Suspend             bool `json:"suspend"`
	Destroy             bool `json:"destroy"`
	Rename              bool `json:"rename"`
	DismissNotification bool `json:"dismiss_notification" serde:"default"`
	Resume              bool `json:"resume"`
	// MoveSession is prepare and confirm a daemon-owned move to a compatible
	// profile or target. The browser must never compose Stop and Resume
	// itself.
	MoveSession bool `json:"move_session" serde:"default"`
	SetConfig   bool `json:"set_config"`
	SetPlanMode bool `json:"set_plan_mode"`
	// ChangeWorkspace moves the session, and the sub-agents under it, to
	// another workspace.
	ChangeWorkspace       bool `json:"change_workspace" serde:"default"`
	RetryContainerUpgrade bool `json:"retry_container_upgrade,omitempty" serde:"default"`
	// ContainerSettings records the session's container size overrides and
	// attached directories. Only a session whose target runs in a container
	// has these, and they apply the next time its container is created.
	ContainerSettings bool `json:"container_settings" serde:"default"`
	// Restart suspends the session if it is live and immediately resumes it
	// with the profile, target and mounts it last ran with. A suspended
	// session needs a recovery copy to come back from.
	Restart bool `json:"restart" serde:"default"`
	// InterruptAll stops the turn of this session and of every sub-agent under
	// it, leaving the sessions alive.
	InterruptAll bool `json:"interrupt_all" serde:"default"`
}

// TransitionKind is the session transition this operation kind is, when it is
// one.
func (k ViewerOperationKind) TransitionKind() *core.SessionTransitionKind {
	var kind core.SessionTransitionKind
	switch k {
	case ViewerOperationKindCreate:
		kind = core.SessionTransitionKindStarting
	case ViewerOperationKindResume:
		kind = core.SessionTransitionKindResuming
	case ViewerOperationKindMove:
		kind = core.SessionTransitionKindMoving
	case ViewerOperationKindSuspend:
		kind = core.SessionTransitionKindSuspending
	case ViewerOperationKindDestroy, ViewerOperationKindCleanup:
		kind = core.SessionTransitionKindDestroying
	case ViewerOperationKindStop:
		kind = core.SessionTransitionKindStopping
	case ViewerOperationKindCheckpoint:
		// Checkpointing is an ordinary live-session operation. It must not
		// replace a readable conversation with a placeholder.
		return nil
	default:
		panic("unknown viewer operation kind " + string(k))
	}
	return &kind
}

// cloneStringPointer is Option<String>::clone.
func cloneStringPointer(value *string) *string {
	if value == nil {
		return nil
	}
	copied := *value
	return &copied
}

// cloneSubagentChoice is Option<SubagentChoice>::clone.
func cloneSubagentChoice(choice *core.SubagentChoice) *core.SubagentChoice {
	if choice == nil {
		return nil
	}
	copied := choice.Clone()
	return &copied
}

// cloneActivityDetails is Option<ApiActivityDetails>::clone.
func cloneActivityDetails(details *core.ApiActivityDetails) *core.ApiActivityDetails {
	if details == nil {
		return nil
	}
	copied := *details
	copied.TurnStartedAtMs = clonePointer(details.TurnStartedAtMs)
	copied.StepStartedAtMs = clonePointer(details.StepStartedAtMs)
	copied.BackgroundStartedAtMs = clonePointer(details.BackgroundStartedAtMs)
	copied.IdleSinceMs = clonePointer(details.IdleSinceMs)
	copied.LastActivityAtMs = clonePointer(details.LastActivityAtMs)
	copied.Label = cloneStringPointer(details.Label)
	return &copied
}

func clonePointer[T any](value *T) *T {
	if value == nil {
		return nil
	}
	copied := *value
	return &copied
}

// Keep plain text from a row without the corresponding message.
func viewerTextIn(text *string, words *l10n.Message, l l10n.Localizer) *string {
	if text == nil || words == nil {
		return text
	}
	return new(words.WordedAs(*text, l))
}

// shownIn is the session as a reader of l's language reads it: its pending
// questions, its card's question, its review, why review is unavailable, its
// configuration and disk problems, its launch error and the failed
// Move's notice that repeats it when that error was made in pieces and, unless
// summary, its preview are worded in l. A summary
// row does not carry the preview, so it is not worded for one, and a row
// that does not hold the entries Preview was made from has only Preview.
// Every delivery of a row and every search over rows reads this one answer,
// so a reader finds a session by the words they see.
//
// The browser draws that text as it is, and a browser shows an escape
// sequence's payload and reorders text around a bidirectional control. So the
// agent's text in the questions, the card's form and the review is drawn as
// the terminal draws it (ElicitationRequest.Drawn, ViewerTurnReview.drawn),
// and the launch error, a report whose exact characters matter, has its
// controls escaped in place (core.VisibleReport); IDs and answers stay as
// written.
func (s *ViewerSession) shownIn(l l10n.Localizer, summary bool) ViewerSession {
	shown := *s
	shown.ConfigurationIssue = viewerTextIn(s.ConfigurationIssue, s.ConfigurationIssueWords, l)
	shown.StorageProblem = viewerTextIn(s.StorageProblem, s.StorageProblemWords, l)
	if requests := core.ElicitationsIn(s.PendingElicitations, l); requests != nil {
		shown.PendingElicitations = make([]core.ElicitationRequest, len(requests))
		for i := range requests {
			shown.PendingElicitations[i] = requests[i].Drawn()
		}
	}
	if !summary && s.PreviewEntries != nil {
		shown.Preview = client.PreviewLines(s.PreviewEntries, l)
	}
	if card := s.NotificationCard; card != nil {
		worded := card.In(l)
		if worded.Form != nil {
			// In copied the form, so its message is ours to replace.
			worded.Form.Message = core.SanitizeTerminalText(worded.Form.Message)
		}
		shown.NotificationCard = &worded
	}
	if s.TurnReview != nil {
		drawn := s.TurnReview.In(l).drawn()
		shown.TurnReview = &drawn
	}
	if s.LaunchError != nil {
		text := *s.LaunchError
		if s.LaunchErrorWords != nil {
			text = s.LaunchErrorWords.In(l)
		}
		drawn := core.VisibleReport(text)
		shown.LaunchError = &drawn
	}
	switch s.Verdict.PushBranch {
	case wiretypes.SessionOfferTransitioning:
		reason := wiretypes.SessionTransitionReason().In(l)
		shown.PushUnavailable = &reason
	case wiretypes.SessionOfferNoLiveCheckout:
		reason := l.F("session %s has no live target; resume it first", s.ID)
		shown.PushUnavailable = &reason
	case wiretypes.SessionOfferActive:
		reason := l.T("this session is running a turn; cancel or wait for it before pushing")
		shown.PushUnavailable = &reason
	default:
		shown.PushUnavailable = nil
	}
	if s.ReviewUnavailable != nil && s.ReviewUnavailableWords != nil {
		worded := s.ReviewUnavailableWords.In(l)
		shown.ReviewUnavailable = &worded
	} else if reason := s.Verdict.StartReview.ReviewReason(); reason != nil {
		worded := reason.In(l)
		shown.ReviewUnavailable = &worded
	}
	shown.QuotaRecovery = s.QuotaRecovery.In(l)
	// The notice is the launch error the Move owns (WithPublicFailure), so
	// the error's words word it. The recovery is copied: s is shared by
	// every reader.
	if recovery := s.MoveRecovery; recovery != nil && recovery.FailureNotice != nil {
		copied := *recovery
		drawn := core.VisibleReport(s.LaunchErrorWords.WordedAs(*recovery.FailureNotice, l))
		copied.FailureNotice = &drawn
		shown.MoveRecovery = &copied
	}
	return shown
}
