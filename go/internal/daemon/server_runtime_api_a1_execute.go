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
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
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
//
// By default the listing omits children already stopped and children
// settled into their park with nothing undelivered to them, counted in
// the top-level `omitted`, without reading those children's turns,
// handbacks, or reports: a parent with a long history lists its living
// children quickly. Target
// and limit narrow further before any per-child read. An explicit state
// filter disables the default hiding and filters the computed entries
// instead; include_parked shows settled parked children. Children
// actually listed read their turns, handbacks, and mailbox deliveries
// once, from the one snapshot childSnapshotsWithDeliveries loads.
func (a *ApiBackend) executeListAgents(ctx context.Context, parentSessionID string, action core.SubagentToolActionListAgents) (any, error) {
	if err := action.Validate(); err != nil {
		return nil, err
	}
	// This request was read from the parent's queue, so the queue
	// is known here unless the parent's actor went away since; the
	// listing then shows the mailbox's part, and decides nothing.
	var snapshot *core.ManagedSessionSnapshot
	if queued, found, err := a.subagentQueueSnapshot(ctx, parentSessionID); err != nil {
		slog.Debug("parent queue unavailable for list_agents", "parent_session_id", parentSessionID, "error", err)
	} else if found {
		snapshot = &queued
	}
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
	nowMs := uint64(max(core.EpochMillis(), 0))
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
	messages, err := apiBlocking(ctx, "read sub-agent mailbox messages", func() ([]store.SubagentMailboxMessage, error) {
		return store.SubagentMailboxMessages(parentSessionID)
	})
	if err != nil {
		return nil, err
	}
	inputs := inputProgress{}
	if snapshot != nil {
		inputs = inputProgressFromSnapshot(snapshot)
	}
	// Visibility is decided here from the record and park life the daemon
	// already holds, plus the parent's queue snapshot above, before any
	// child's turns, handbacks, or reports are read. A settled parked
	// child with a queued input stays listed, and one with an
	// undelivered mailbox event stays listed as well: work is coming
	// to it. The mailbox check runs after this loop, batched over only
	// the settled parked candidates, because the recent-messages list
	// above is windowed and must not decide it.
	stateFilter := len(action.State) > 0
	// An identity filter names the child sought, so hiding it by
	// default would defeat the lookup: like a state filter, it turns
	// the default hiding off. Both combine with the other filters as
	// AND, and both are applied here, before any per-child read.
	identityFilter := action.ChildSessionID != nil || action.SpawnRequestID != nil
	hideDefault := !stateFilter && !identityFilter
	var omittedStopped, omittedParked, omittedFiltered, omittedLimit int
	type listCandidate struct {
		detail      store.SubagentListingDetails
		observation childLifecycleObservation
		// parked marks a settled parked child whose hiding depends on
		// the batched undelivered-outbox check after this loop.
		parked bool
	}
	candidates := make([]listCandidate, 0, len(details))
	for index := range details {
		detail := &details[index]
		childID := detail.Relation.ChildSessionID
		// One observation decides visibility, progress, state, and
		// the rendered entry: the record ChildParkSnapshot returns
		// with the life was read under the owner lock, and the close
		// intent is read with it, so the stopped check, the parked
		// decision, the computed state, and the rendered record
		// cannot disagree even if a close finishes during this
		// listing. Only a child the park snapshot does not know falls
		// back to the projection or controller record, with its life
		// derived from that record and the same close answer.
		var record *core.SessionRecord
		var life core.ChildLife
		var lifePtr *core.ChildLife
		parkRecord, parkLife, closeRequested, known := a.exports.ChildParkSnapshot(childID)
		if known {
			record, life, lifePtr = &parkRecord, parkLife, &parkLife
		} else {
			if hasProjection {
				if held, found := projection.Records.Get(childID); found {
					record = &held
				}
			}
			if record == nil {
				if held, found := a.exports.SessionRecord(childID); found {
					record = &held
				}
			}
			if record != nil {
				closeRequested = a.exports.CloseIsRequested(childID)
				_, derived := childParkView(*record, false, closeRequested)
				life, lifePtr = derived, &derived
			}
		}
		observation := childLifecycleObservation{record: record, life: lifePtr, closeRequested: closeRequested}
		if action.Target != nil && (record == nil || record.TargetTemplateID != *action.Target) {
			omittedFiltered++
			continue
		}
		if action.ChildSessionID != nil && !sessionIDMatches(childID, *action.ChildSessionID) {
			omittedFiltered++
			continue
		}
		if action.SpawnRequestID != nil && detail.Relation.RequestKey != *action.SpawnRequestID {
			omittedFiltered++
			continue
		}
		if hideDefault {
			if record == nil || record.State == core.SessionStateStopped || record.State == core.SessionStateDestroyedWithDataLoss {
				omittedStopped++
				continue
			}
			if !action.IncludeParked {
				_, queuePending := inputs.pending[childID]
				if life == core.ChildLifeParked && !queuePending {
					candidates = append(candidates, listCandidate{detail: *detail, observation: observation, parked: true})
					continue
				}
			}
		}
		candidates = append(candidates, listCandidate{detail: *detail, observation: observation})
	}
	parkedIDs := make([]string, 0)
	for _, cand := range candidates {
		if cand.parked {
			parkedIDs = append(parkedIDs, cand.detail.Relation.ChildSessionID)
		}
	}
	if len(parkedIDs) > 0 {
		undelivered, err := apiBlocking(ctx, "check undelivered mailbox events for parked children", func() (map[string]bool, error) {
			return store.SessionsWithUndeliveredMailboxEvents(parkedIDs)
		})
		if err != nil {
			return nil, err
		}
		keptCandidates := make([]listCandidate, 0, len(candidates))
		for _, cand := range candidates {
			if cand.parked && !undelivered[cand.detail.Relation.ChildSessionID] {
				omittedParked++
				continue
			}
			cand.parked = false
			keptCandidates = append(keptCandidates, cand)
		}
		candidates = keptCandidates
	}
	if !stateFilter && action.Limit != nil && len(candidates) > *action.Limit {
		omittedLimit += len(candidates) - *action.Limit
		candidates = candidates[len(candidates)-*action.Limit:]
	}
	childIDs := make([]string, 0, len(candidates))
	lifecycle := make(map[string]childLifecycleObservation, len(candidates))
	for _, cand := range candidates {
		childIDs = append(childIDs, cand.detail.Relation.ChildSessionID)
		lifecycle[cand.detail.Relation.ChildSessionID] = cand.observation
	}
	var starts map[string]sessionruntime.StartStatus
	deliveries := map[string][]store.ProjectedMailboxDelivery{}
	type observedChild struct {
		summary  *core.MaterializedSessionSummary
		progress childProgress
	}
	summaries := map[string]observedChild{}
	if len(candidates) > 0 {
		observed, observedStarts, observedDeliveries, err := a.childSnapshotsWithDeliveries(ctx, childIDs, lifecycle)
		if err != nil {
			return nil, err
		}
		starts, deliveries = observedStarts, observedDeliveries
		for _, child := range observed {
			summaries[child.V0] = observedChild{child.V1, child.V2}
		}
	}
	inputs.addMailboxMessages(messages, deliveries)
	type preparedChild struct {
		detail   store.SubagentListingDetails
		record   *core.SessionRecord
		progress childProgress
		state    string
		output   *string
	}
	prepared := make([]preparedChild, 0, len(candidates))
	for _, cand := range candidates {
		childID := cand.detail.Relation.ChildSessionID
		// This listing reports state; the mailbox carries reports.
		unknown := childProgress{
			reportView: childReportSelectionUnloaded{},
			Report:     core.ReportStateFallback{},
			state:      childStateWaitingForWorker{},
		}
		var summary *core.MaterializedSessionSummary
		progress := &unknown
		if observedChild, found := summaries[childID]; found {
			summary, progress = observedChild.summary, &observedChild.progress
		}
		state, output, finished := subagentStatus(cand.observation.record, summary, starts[childID], nil, cand.observation.closeRequested, progress)
		state, output, _ = inputs.Status(childID, cand.observation.record, struct {
			V0 string
			V1 *string
			V2 bool
		}{state, output, finished})
		if stateFilter && !slices.Contains(action.State, state) {
			omittedFiltered++
			continue
		}
		prepared = append(prepared, preparedChild{detail: cand.detail, record: cand.observation.record, progress: *progress, state: state, output: output})
	}
	if stateFilter && action.Limit != nil && len(prepared) > *action.Limit {
		omittedLimit += len(prepared) - *action.Limit
		prepared = prepared[len(prepared)-*action.Limit:]
	}
	agents := make([]any, 0, len(prepared))
	for index := range prepared {
		item := &prepared[index]
		detail := &item.detail
		relation := &detail.Relation
		record := item.record
		progress := &item.progress
		state, output := item.state, item.output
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
		if record != nil {
			entry.Set("title", record.ListedTitle())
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
		selection := liveAgentSelection(projectionPtr, detail, currentProfile)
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
		if worktree, found := listedWorktree(progress); found {
			entry.Set("worktree", worktree)
		}
		var materialized *wiretypes.RuntimeMaterializedSession
		if hasProjection {
			if view := projection.Sessions.GetShared(relation.ChildSessionID); view != nil && view.Materialized != nil {
				materialized = view.Materialized.Get()
			}
		}
		var lastActivity any
		if materialized != nil && materialized.LastActivityAtMs != nil {
			lastActivity = *materialized.LastActivityAtMs
		} else if progress.Answer != nil && progress.Answer.CompletedAtMs > 0 {
			lastActivity = progress.Answer.CompletedAtMs
		}
		entry.Set("last_activity_at_ms", lastActivity)
		if materialized != nil {
			entry.Set("queued_messages", int64(len(materialized.QueuedPrompts)))
		}
		agents = append(agents, *entry)
	}
	listing := &jsonvalue.Object{
		{Key: "agents", Value: agents},
		{Key: "as_of_ms", Value: nowMs},
	}
	var revision any
	if hasProjection {
		revision = projection.Revision
	}
	listing.Set("projection_revision", revision)
	if omittedStopped+omittedParked+omittedFiltered+omittedLimit > 0 {
		omitted := &jsonvalue.Object{}
		if omittedStopped > 0 {
			omitted.Set("stopped", int64(omittedStopped))
		}
		if omittedParked > 0 {
			omitted.Set("parked", int64(omittedParked))
		}
		if omittedFiltered > 0 {
			omitted.Set("filtered", int64(omittedFiltered))
		}
		if omittedLimit > 0 {
			omitted.Set("limit", int64(omittedLimit))
		}
		listing.Set("omitted", *omitted)
	}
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

// The `worktree` object of a list_agents entry: the directory the
// child's worker observed it working in when its last turn ended, with
// the commit and branch observed there, structured where `facts`
// renders the same observation as lines (and only a short sha). The
// worker owns this fact for every checkout kind, borrowed or owned, so
// the listing never resolves a path per kind itself. Omitted when the
// last finish recorded no worktree observation.
func listedWorktree(progress *childProgress) (any, bool) {
	if progress.Answer == nil || progress.Answer.WorkFacts == nil {
		return nil, false
	}
	facts := progress.Answer.WorkFacts
	worktree := facts.Worktree.Known()
	if worktree == nil {
		return nil, false
	}
	var head any
	if worktree.Head != nil {
		head = worktree.Head.Sha
	}
	return jsonvalue.Object{
		{Key: "directory", Value: worktree.Directory},
		{Key: "head", Value: head},
		{Key: "branch", Value: optionalValue(worktree.Branch)},
		{Key: "observed_at_ms", Value: facts.ObservedAtMs},
	}, true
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
