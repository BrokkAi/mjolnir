// Port of the arms of `ApiBackend::execute_subagent_tool_inner` in
// mj-daemon/src/server_runtime/api.rs.
//
// The Rust function is one match of some six hundred lines. Go gives the
// longer arms a method each, here, and keeps the dispatch in
// server_runtime_api.go. The JSON helpers stand for `json!` and
// `serde_json::to_value`, which Rust writes inline.

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// apiValueObject is the object a `serde_json::Value` holds, for `value[key] =
// ...`. A null becomes an empty object, as `IndexMut` makes it; any other
// value that is not an object panics there, and here.
func apiValueObject(value any) *jsonvalue.Object {
	switch held := value.(type) {
	case *jsonvalue.Object:
		return held
	case jsonvalue.Object:
		return &held
	case nil:
		return &jsonvalue.Object{}
	}
	parsed, err := serdeValue(value)
	if err != nil {
		panic(fmt.Sprintf("a JSON value always encodes: %v", err))
	}
	switch held := parsed.(type) {
	case jsonvalue.Object:
		return &held
	case nil:
		return &jsonvalue.Object{}
	}
	panic(fmt.Sprintf("cannot access key in a JSON value that is not an object: %T", value))
}

// serdeValue is `serde_json::to_value(value)`.
func serdeValue(value any) (any, error) {
	encoded, err := core.SerdeJSON(value)
	if err != nil {
		return nil, err
	}
	return jsonvalue.Parse(encoded)
}

// optionalValue is an `Option<String>` as `json!` holds it: null when absent.
func optionalValue(value *string) any {
	if value == nil {
		return nil
	}
	return *value
}

// finishedReportOf is `serde_json::from_value::<SubagentFinishedReport>(entry)`.
func finishedReportOf(entry *jsonvalue.Object) (core.SubagentFinishedReport, error) {
	encoded, err := jsonvalue.Marshal(*entry)
	if err != nil {
		return core.SubagentFinishedReport{}, err
	}
	var report core.SubagentFinishedReport
	if err := json.Unmarshal(encoded, &report); err != nil {
		return core.SubagentFinishedReport{}, err
	}
	return report, nil
}

// finishIdentityEqual is `==` on two `Option<SubagentFinishIdentity>`.
func finishIdentityEqual(left, right *core.SubagentFinishIdentity) bool {
	return reflect.DeepEqual(left, right)
}

// loadedTurnProfile is what `load_session_turn_profile_model` answers: the
// profile a turn ran on and its model, when the turn stored a selection.
type loadedTurnProfile struct {
	profile string
	model   *string
	found   bool
}

// reportCoversRecovery is whether the child's report already answers the turn
// a quota recovery waits on, so the recovery is not what the parent sees.
func reportCoversRecovery(progress *childProgress, recovery *core.QuotaRecovery) bool {
	switch selection := progress.reportView.(type) {
	case childReportSelectionSelected:
		return selection.value != nil && selection.value.Handback != nil &&
			selection.value.Turn.CommandID == recovery.CompletedCommandID
	case childReportSelectionUnloaded:
		_, delivered := progress.Report.(core.ReportStateDelivered)
		return delivered
	}
	return false
}

// stringsValue is a `Vec<String>` as `json!` holds it.
func stringsValue(values []string) []any {
	items := make([]any, 0, len(values))
	for _, value := range values {
		items = append(items, value)
	}
	return items
}

// exportFailure is the error `fetch_error` makes of an `ExportError`: the
// refusal's reason, or the failure itself.
func exportFailure(err error) error {
	var refused server.ExportErrorRefused
	if errors.As(err, &refused) {
		return errors.New(refused.Message)
	}
	var failed server.ExportErrorFailed
	if errors.As(err, &failed) {
		return failed.Err
	}
	return err
}

// apiFailureText is `failure.message` of the `ApiFailure` a server helper
// refused with.
func apiFailureText(err error) string {
	var failure *server.ApiFailure
	if errors.As(err, &failure) {
		return failure.Message
	}
	return err.Error()
}

// asSubagentBackend is `self.clone()` coerced to `Arc<dyn SubagentBackend>`.
// Rust checks at compile time that the backend implements the trait; the
// assertion here is the same check made when the call runs.
func (a *ApiBackend) asSubagentBackend() server.SubagentBackend {
	backend, ok := any(a).(server.SubagentBackend)
	if !ok {
		panic("ApiBackend does not implement server.SubagentBackend")
	}
	return backend
}

// resolveFetchTarget resolves a peer session id (full ID or unique hex
// prefix) for fetch and read_remote, refusing sessions hidden from agents
// as if they did not exist.
func resolveFetchTarget(ctx context.Context, requestedID string) (string, error) {
	return apiBlocking(ctx, "resolve fetch target", func() (string, error) {
		loaded, err := controller.ControllerLoad()
		if err != nil {
			return "", err
		}
		targetID, err := resolveSessionTarget(&loaded.State, targetResolutionScopeAgentPeer{}, requestedID)
		if err != nil {
			return "", err
		}
		relation, err := store.LoadSubagent(targetID)
		if err != nil {
			return "", err
		}
		if relation != nil && relation.Kind.IsHiddenFromAgents() {
			return "", core.RefusalUnusable(fmt.Sprintf("target session %s does not exist or was destroyed", requestedID))
		}
		return targetID, nil
	})
}

// The `Fetch` arm: read a file of another session and store it on the
// requester's target.
func (a *ApiBackend) executeFetch(ctx context.Context, parentSessionID string, action *core.SubagentToolActionFetch) (any, error) {
	targetID, err := resolveFetchTarget(ctx, action.SessionID)
	if err != nil {
		return nil, err
	}
	if action.Path == "" {
		return nil, errors.New("path must name a file or directory on the session's target")
	}
	mode := checkpoint.FetchModeContent
	if action.Ls {
		mode = checkpoint.FetchModeListing
	}
	if !action.Ls {
		// Both sessions on one remote host: the payload stays there.
		if err := a.requireLiveTarget(targetID); err != nil {
			return nil, exportFailure(err)
		}
		if err := a.requireLiveTarget(parentSessionID); err != nil {
			return nil, exportFailure(err)
		}
		output, found, err := a.exports.TryFetchSameHost(ctx, parentSessionID, targetID, action.Path)
		if err != nil {
			return nil, exportFailure(err)
		}
		if found {
			return decodeSavedFetch(output)
		}
	}
	fetched, err := a.ReadFile(ctx, targetID, action.Path, mode)
	if err != nil {
		return nil, exportFailure(err)
	}
	defer fetched.Close()
	if action.Ls {
		listing, err := apiBlocking(ctx, "decode fetched listing", func() (checkpoint.SessionListing, error) {
			var listing checkpoint.SessionListing
			body, err := io.ReadAll(fetched.Reader())
			if err == nil {
				err = json.Unmarshal(body, &listing)
			}
			if err != nil {
				return listing, fmt.Errorf("decode the listing: %w", err)
			}
			return listing, nil
		})
		if err != nil {
			return nil, err
		}
		return serdeValue(listing)
	}
	if err := a.requireLiveTarget(parentSessionID); err != nil {
		return nil, exportFailure(err)
	}
	output, err := fetchTransferStore(ctx, parentSessionID, targetID, fetched)
	if err != nil {
		return nil, exportFailure(err)
	}
	return decodeSavedFetch(output)
}

// The `ReadRemote` arm: slice a text file of another session on its own
// target and return the bounded slice. Like fetch's listing, it needs the
// source's live target but stores nothing on the requester's.
func (a *ApiBackend) executeReadRemote(ctx context.Context, action *core.SubagentToolActionReadRemote) (any, error) {
	targetID, err := resolveFetchTarget(ctx, action.SessionID)
	if err != nil {
		return nil, err
	}
	if action.Path == "" {
		return nil, errors.New("path must name a file on the session's target")
	}
	if err := a.requireLiveTarget(targetID); err != nil {
		return nil, exportFailure(err)
	}
	layout, err := exportLayout(ctx, targetID)
	if err != nil {
		return nil, exportFailure(err)
	}
	arguments, err := readLinesArguments(&layout, action.Path, action)
	if err != nil {
		return nil, exportFailure(err)
	}
	body, err := readLinesRemote(ctx, layout, targetID, arguments)
	if err != nil {
		return nil, exportFailure(err)
	}
	var result checkpoint.ReadLinesResult
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, fmt.Errorf("decode the read-lines result: %w", err)
	}
	return serdeValue(result)
}

// decodeSavedFetch is `serde_json::from_slice::<SavedFetch>(output)` and
// `serde_json::to_value` of what it read.
func decodeSavedFetch(output []byte) (any, error) {
	var saved checkpoint.SavedFetch
	if err := json.Unmarshal(output, &saved); err != nil {
		return nil, fmt.Errorf("decode the saved fetch: %w", err)
	}
	return serdeValue(saved)
}

// The `Spawn` arm: pick the profile and model, register the worker, and tell
// the parent what it started.
func (a *ApiBackend) executeSpawn(ctx context.Context, parentSessionID string, request *core.SubagentToolRequest, prepared *store.PreparedDelegation, action *core.SubagentToolActionSpawn) (any, error) {
	var selection store.PreparedSpawn
	// The quota placement the selection reserved. Rust's slot releases it when
	// the last clone drops, on every early return. Here the slot is released by
	// one deferred call, taken the moment the reservation is, so an error
	// return, a cancelled context and a panic unwinding all give it back.
	// Release is a no-op once Commit has emptied the shared slot, so the
	// success path hands the placement to the child and releases nothing. The
	// zero slot holds nothing: a replay that already chose its model reserved
	// no placement.
	var reservation server.ReservationSlot
	if prepared != nil && prepared.Spawn != nil {
		selection = *prepared.Spawn
	} else {
		parent, found := a.exports.SessionRecord(parentSessionID)
		if !found {
			return nil, errors.New("parent session disappeared")
		}
		requestedOrchestrator := action.TaskType == core.SubagentTaskTypeOrchestrator
		parentSubagent, err := apiBlocking(ctx, "load parent subagent record", func() (*core.SubagentRecord, error) {
			return store.LoadSubagent(parentSessionID)
		})
		if err != nil {
			return nil, err
		}
		if err := core.ValidateSubagentParent(parentSubagent, false, core.SubagentKindWorker, requestedOrchestrator); err != nil {
			return nil, err
		}
		if requestedOrchestrator && (parent.Subagents == nil || !parent.Subagents.OrchestratorsEnabled()) {
			return nil, errors.New("orchestrators are not enabled for this session")
		}
		backend := a.asSubagentBackend()
		policy := core.SubagentPolicy{}
		if parent.Subagents != nil {
			policy = *parent.Subagents
		}
		resolved, err := server.ResolveSubagentPolicySelection(ctx, backend, parent.LastProfile, &policy, action.TaskType)
		if err != nil {
			return nil, errors.New(apiFailureText(err))
		}
		// Hold the atomic placement reservation until registration succeeds.
		reservation = resolved.Reservation
		defer reservation.Release()
		// This wire queue can contain requests accepted by older workers.
		var ranges []server.LegacySubagentSourceRange
		for _, entry := range action.Files {
			for _, lines := range entry.Ranges {
				ranges = append(ranges, server.LegacySubagentSourceRange{File: entry.File, Start: lines.Start, End: lines.End})
			}
		}
		prompt, err := server.BuildLegacySubagentPrompt(ctx, backend, parentSessionID, action.Instructions, action.Context, ranges)
		if err != nil {
			return nil, errors.New(apiFailureText(err))
		}
		selected := store.PreparedSpawn{
			ProfileID: resolved.ProfileID,
			Model:     resolved.Model,
			Effort:    resolved.Effort,
			FastMode:  resolved.FastMode,
			Prompt:    prompt,
		}
		if prepared != nil {
			requestID := request.RequestID
			selected, err = apiBlocking(ctx, "persist selected spawn", func() (store.PreparedSpawn, error) {
				return store.PrepareDelegationSpawn(parentSessionID, requestID, selected)
			})
			if err != nil {
				return nil, err
			}
		}
		selection = selected
	}
	model := selection.Model
	relation, err := a.StartSubagent(ctx, sessiontypes.RegisterSubagentRequest{
		SpawnWorktree:       action.SpawnWorktree,
		NoGithubCredentials: action.NoGithubCredentials,
		Kind:                core.SubagentKindWorker,
		Orchestrator:        action.TaskType == core.SubagentTaskTypeOrchestrator,
		ReviewerLaunch:      nil,
		ParentSessionID:     parentSessionID,
		TaskName:            action.TaskName,
		ProfileID:           selection.ProfileID,
		Model:               &model,
		Effort:              selection.Effort,
		FastMode:            selection.FastMode,
		WorkingDirectory:    action.WorkingDirectory,
		InitialPrompt:       selection.Prompt,
		RequestKey:          request.RequestID,
		ReportRoot:          nil,
		Category:            action.TaskType.ID(),
	})
	if err != nil {
		return nil, err
	}
	reservation.Commit(relation.ChildSessionID)
	report, err := apiBlocking(ctx, "load sub-agent report directory", func() (core.SubagentReport, error) {
		return store.LoadSubagentReport(relation.ChildSessionID)
	})
	if err != nil {
		return nil, err
	}
	var childRecord *core.SessionRecord
	if record, found := a.exports.SessionRecord(relation.ChildSessionID); found {
		childRecord = &record
	}
	name := liveChildName(childRecord, relation.TaskName)
	return jsonvalue.Object{
		{Key: "child_session_id", Value: relation.ChildSessionID},
		{Key: "task_name", Value: relation.TaskName},
		{Key: "name", Value: name},
		{Key: "profile_id", Value: relation.ProfileID},
		{Key: "model", Value: optionalValue(relation.Model)},
		{Key: "effort", Value: optionalValue(relation.Effort)},
		{Key: "report_dir", Value: optionalValue(report.ReportDir)},
	}, nil
}

// The `ListAgents` arm: each worker the parent started, with its state.
func (a *ApiBackend) executeListAgents(ctx context.Context, parentSessionID string) (any, error) {
	// This request was read from the parent's queue, so the queue
	// is known here unless the parent's actor went away since; the
	// listing then shows the mailbox's part, and decides nothing.
	var snapshot *core.ManagedSessionSnapshot
	if queued, found, err := a.subagentQueueSnapshot(ctx, parentSessionID); err != nil {
		slog.Debug("parent queue unavailable for list_agents", "parent_session_id", parentSessionID, "error", err)
	} else if found {
		snapshot = &queued
	}
	inputs, err := a.inputProgressWithMailbox(ctx, parentSessionID, snapshot)
	if err != nil {
		return nil, err
	}
	pendingSpawns, err := pendingSpawnEntries(ctx, parentSessionID, snapshot)
	if err != nil {
		return nil, err
	}
	listed, err := apiBlocking(ctx, "load children and their selections", func() ([]store.SubagentListingDetails, error) {
		return store.ListSubagentDetails(parentSessionID)
	})
	if err != nil {
		return nil, err
	}
	details := make([]store.SubagentListingDetails, 0, len(listed))
	for _, detail := range listed {
		if detail.Relation.Kind == core.SubagentKindWorker {
			details = append(details, detail)
		}
	}
	for _, detail := range details {
		delete(pendingSpawns, detail.Relation.RequestKey)
	}
	childIDs := make([]string, 0, len(details))
	for _, detail := range details {
		childIDs = append(childIDs, detail.Relation.ChildSessionID)
	}
	observed, starts, err := a.childSnapshots(ctx, childIDs)
	if err != nil {
		return nil, err
	}
	type observedChild struct {
		summary  *core.MaterializedSessionSummary
		progress childProgress
	}
	summaries := make(map[string]observedChild, len(observed))
	for _, child := range observed {
		summaries[child.V0] = observedChild{child.V1, child.V2}
	}
	nowMs := uint64(max(core.EpochMillis(), 0))
	projection, hasProjection, err := a.exports.RuntimeProjection()
	if err != nil {
		return nil, err
	}
	var projectionPtr *wiretypes.RuntimeProjection
	activeChildren := map[string]int{}
	if hasProjection {
		projectionPtr = &projection
		activeChildren = liveDirectChildren(projectionPtr)
	}
	agents := make([]any, 0, len(details))
	for _, detail := range details {
		relation := &detail.Relation
		var record *core.SessionRecord
		if hasProjection {
			if held, found := projection.Records.Get(relation.ChildSessionID); found {
				record = &held
			}
		}
		if record == nil {
			if held, found := a.exports.SessionRecord(relation.ChildSessionID); found {
				record = &held
			}
		}
		// This listing reports state; the mailbox carries reports.
		unknown := childProgress{
			reportView: childReportSelectionUnloaded{},
			Report:     core.ReportStateFallback{},
			state:      childStateWaitingForWorker{},
		}
		var summary *core.MaterializedSessionSummary
		progress := &unknown
		if observedChild, found := summaries[relation.ChildSessionID]; found {
			summary, progress = observedChild.summary, &observedChild.progress
		}
		state, output, finished := subagentStatus(record, summary, starts[relation.ChildSessionID], nil, a.exports.CloseIsRequested(relation.ChildSessionID), progress)
		state, output, _ = inputs.Status(relation.ChildSessionID, record, struct {
			V0 string
			V1 *string
			V2 bool
		}{state, output, finished})
		name := liveChildName(record, relation.TaskName)
		var target any
		profileID := relation.ProfileID
		if record != nil {
			target = record.TargetTemplateID
			profileID = record.LastProfile
		}
		entry := &jsonvalue.Object{
			{Key: "child_session_id", Value: relation.ChildSessionID},
			{Key: "task_name", Value: relation.TaskName},
			{Key: "spawn_request_id", Value: relation.RequestKey},
			{Key: "name", Value: name},
			{Key: "role", Value: listedAgentRole(relation, detail.Category)},
			{Key: "target", Value: target},
			{Key: "repos", Value: stringsValue(agentRepoURLs(record, projectionPtr))},
			{Key: "profile_id", Value: profileID},
			{Key: "state", Value: state},
			{Key: "active_children", Value: int64(activeChildren[relation.ChildSessionID])},
		}
		if relation.Orchestrator && hasProjection && progress.ReportDir != nil {
			if owner, found := projection.EnvironmentOwners.Get(relation.ChildSessionID); found && owner == relation.ChildSessionID {
				entry.Set("report_dir", *progress.ReportDir)
			}
		}
		var currentProfile *string
		if record != nil {
			currentProfile = &record.LastProfile
		}
		selection := liveAgentSelection(projectionPtr, &detail, currentProfile)
		entry.Set("model", selection.Model)
		entry.Set("effort", optionalValue(selection.Effort))
		inputs.Annotate(relation.ChildSessionID, entry)
		compactDeliveredEntries(entry)
		if state == "error" && output != nil {
			entry.Set("error", *output)
			entry.Set("next_action", core.FailedChildCloseGuidance)
		}
		if record != nil && record.State == core.SessionStateProvisioning && hasProjection {
			for _, operation := range projection.Metadata.Lifecycles {
				if operation.SessionID == relation.ChildSessionID && len(operation.ActiveStages) != 0 {
					labels := make([]any, 0, len(operation.ActiveStages))
					for _, stage := range operation.ActiveStages {
						labels = append(labels, stage.First.Label())
					}
					entry.Set("provisioning_stages", labels)
					break
				}
			}
		}
		markParked(entry, record)
		markPromptable(entry, state, progress, record)
		if held, ok := progress.Report.(core.ReportStateHeld); ok {
			entry.Set("waiting_on", jsonvalue.Object{
				{Key: "processes", Value: stringsValue(held.WaitingOn)},
				{Key: "since_ms", Value: held.SinceMs},
				{Key: "give_up_at_ms", Value: held.GiveUpAtMs},
			})
		}
		if progress.Answer != nil && progress.Answer.WorkFacts != nil {
			entry.Set("facts", workFactsEntry(progress.Answer.WorkFacts, nowMs))
		}
		agents = append(agents, *entry)
	}
	listing := &jsonvalue.Object{{Key: "agents", Value: agents}}
	if !inputs.QueueKnown() {
		listing.Set("queue_status", "unavailable")
	}
	if len(pendingSpawns) != 0 {
		keys := slices.Sorted(maps.Keys(pendingSpawns))
		values := make([]any, 0, len(keys))
		for _, key := range keys {
			values = append(values, pendingSpawns[key])
		}
		listing.Set("pending_spawns", values)
	}
	return *listing, nil
}

// The `Handback` arm: record the report a child hands to its parent.
func (a *ApiBackend) executeHandback(ctx context.Context, childID string, prepared *store.PreparedDelegation, handbackReview *childReview, action *core.SubagentToolActionHandback) (any, error) {
	relation, err := apiBlocking(ctx, "load sub-agent record", func() (*core.SubagentRecord, error) {
		return store.LoadSubagent(childID)
	})
	if err != nil {
		return nil, err
	}
	if relation == nil || !relation.HandbackTool {
		return nil, errors.New("handback is only for a Mjolnir sub-agent that was given the tool")
	}
	// Refusing here means no report exists to release before the
	// child has read and addressed its verdict.
	if relation.Kind == core.SubagentKindWorker {
		if handbackReview == nil {
			return nil, errors.New("a handback is executed with its review state")
		}
		switch *handbackReview {
		case childReviewOpen:
			return nil, errors.New("your review has no verdict yet; wait for it, address it, then hand back")
		case childReviewUnknown:
			return nil, errors.New("Mjolnir is restarting and cannot check your review yet; call handback again in a moment")
		case childReviewClosed:
		}
		if relation.Orchestrator {
			active, err := a.orchestratorActiveChildren(ctx, childID)
			if err != nil {
				return nil, err
			}
			if len(active) != 0 {
				list := make([]string, 0, len(active))
				for _, child := range active {
					list = append(list, fmt.Sprintf("%s (%s)", child.TaskName, child.ChildSessionID))
				}
				return nil, fmt.Errorf("wait for or close your running sub-agents before calling handback: %s", strings.Join(list, ", "))
			}
		}
	}
	if err := core.ValidateHandbackMessage(relation.Kind, action.Message); err != nil {
		return nil, err
	}
	var commandID string
	if prepared != nil {
		if prepared.TurnTarget == nil {
			return nil, errors.New("no turn was running when this report was prepared")
		}
		commandID = *prepared.TurnTarget
	} else {
		// The live view knows the running turn first; the store
		// catches up a moment later.
		var liveTurn *core.MaterializedTurn
		handle, found, err := a.sessionHandleOf(ctx, childID)
		if err != nil {
			return nil, err
		}
		if found {
			if view := handle.View(); view.Snapshot != nil {
				liveTurn = view.Snapshot.Materialized.ActiveTurn
			}
		}
		activeTurn := liveTurn
		if activeTurn == nil {
			loaded, err := apiBlocking(ctx, "load child turn", func() (*store.MaterializedTurnState, error) {
				return store.LoadMaterializedTurnOutcome(childID)
			})
			if err != nil {
				return nil, err
			}
			if loaded != nil {
				activeTurn = loaded.ActiveTurn
			}
		}
		if activeTurn == nil {
			return nil, errors.New("no turn is running, so there is nothing to report on; hand back your report during the turn that did the work")
		}
		commandID = activeTurn.CommandID
	}
	handback := core.SubagentHandback{
		CommandID:    commandID,
		Message:      action.Message,
		RecordedAtMs: core.EpochMillis(),
	}
	recorded, err := apiBlocking(ctx, "record sub-agent report", func() (bool, error) {
		return store.RecordSubagentHandback(childID, &handback)
	})
	if err != nil {
		return nil, err
	}
	if recorded {
		return jsonvalue.Object{
			{Key: "delivered", Value: true},
			{Key: "message", Value: "Report delivered to the session that started you."},
		}, nil
	}
	return jsonvalue.Object{
		{Key: "delivered", Value: false},
		{Key: "message", Value: "Nothing was sent: your report for this turn was already delivered. Stop now."},
	}, nil
}
