// Port of the arms of `ApiBackend::execute_subagent_tool_inner` in
// mj-daemon/src/server_runtime/api.rs.
//
// The Rust function is one match of some six hundred lines. Go gives the
// longer arms a method each, here, and keeps the dispatch in
// server_runtime_api.go. The JSON helpers stand for `json!` and
// `serde_json::to_value`, which Rust writes inline.

package daemon

import (
	"bytes"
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
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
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

// exportFailure is the error `fetch_error` makes of an export's error: a
// refusal as it is, whose English the agent reads, or the failure itself.
func exportFailure(err error) error {
	var failed server.ExportErrorFailed
	if errors.As(err, &failed) {
		return failed.Err
	}
	return err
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
			return "", core.RefusalUnusablef("target session %s does not exist or was destroyed", requestedID)
		}
		return targetID, nil
	})
}

// agentPath is the path a tool call names. JSON cannot carry one that is not
// UTF-8 as text, so the agent gives the encoded path that a listing shows.
func agentPath(path string, encoded bool) (string, error) {
	if !encoded {
		return path, nil
	}
	decoded, err := core.DecodePath(path)
	if err != nil {
		return "", fmt.Errorf("path is not a percent-encoded path: %w", err)
	}
	return decoded, nil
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
	path, err := agentPath(action.Path, action.Encoded)
	if err != nil {
		return nil, err
	}
	mode := checkpoint.FetchMode{List: action.Ls}
	if !action.Ls {
		// Both sessions on one remote host: the payload stays there.
		if err := requireLiveTarget(ctx, a.exports, targetID); err != nil {
			return nil, exportFailure(err)
		}
		if err := requireLiveTarget(ctx, a.exports, parentSessionID); err != nil {
			return nil, exportFailure(err)
		}
		output, found, err := a.exports.TryFetchSameHost(ctx, parentSessionID, targetID, path)
		if err != nil {
			return nil, exportFailure(err)
		}
		if found {
			return decodeSavedFetch(output)
		}
	}
	fetched, err := a.readFile(ctx, targetID, path, mode)
	if err != nil {
		return nil, exportFailure(err)
	}
	defer fetched.Close() //nolint:errcheck // anonymous fetch spool: discarded on close, nothing to keep
	if action.Ls {
		listing, err := apiBlocking(ctx, "decode fetched listing", func() (wiretypes.SessionListing, error) {
			var listing wiretypes.SessionListing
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
	if err := requireLiveTarget(ctx, a.exports, parentSessionID); err != nil {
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
	path, err := agentPath(action.Path, action.Encoded)
	if err != nil {
		return nil, err
	}
	if err := requireLiveTarget(ctx, a.exports, targetID); err != nil {
		return nil, exportFailure(err)
	}
	layout, err := exportLayout(ctx, targetID)
	if err != nil {
		return nil, exportFailure(a.lostCheckoutRefusal(ctx, targetID, err))
	}
	arguments, err := readLinesArguments(&layout, path, action)
	if err != nil {
		return nil, exportFailure(err)
	}
	body, err := readLinesRemote(ctx, layout, targetID, arguments)
	if err != nil {
		return nil, exportFailure(a.lostCheckoutRefusal(ctx, targetID, err))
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
		resolved, err := server.ResolveSubagentPolicySelection(ctx, server.CandidateHost{SessionID: parentSessionID, NoGithubCredentials: action.NoGithubCredentials}, backend, parent.LastProfile, &policy, action.TaskType)
		if err != nil {
			return nil, server.RefusalFromFailure(err, l10n.Message{})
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
			return nil, server.RefusalFromFailure(err, l10n.Message{})
		}
		selected := store.PreparedSpawn{
			Harness:   &resolved.SelectedHarness,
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
		ExpectedHarness:     selection.Harness,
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
// By default the listing omits children already stopped, counted in
// the top-level `omitted`, without reading those children's turns,
// handbacks, or reports: a parent with a long history lists its living
// children quickly. Settled parked children are listed: they are one
// message away from running again. Target and identity filters narrow
// further before any per-child read; limit keeps the newest entries
// that survive every filter. An explicit state filter, an identity
// filter, or include_stopped disables the default hiding; the state
// filter then filters the computed entries instead. Children actually
// listed read their turns, handbacks, and mailbox deliveries once,
// from the one snapshot childSnapshotsWithDeliveries loads.
//
// Facts come from two snapshots, each owning its group. Lifecycle
// facts (visibility and stopped hiding, computed state, parked,
// wake failure, close intent) come from the single lifecycle
// observation captured per child. Identity and display facts
// (profile_id, model and effort via liveAgentSelection, target and
// the target filter, title, repos, name, provisioning stages) come
// from the RuntimeProjection's record for the child when it has
// one, falling back to the observed record only when the
// projection lacks the child: mixing the observation's newer
// profile with the projection's older live selection would
// attribute one profile's model to another. Child relations are
// read first so the filters and limit run before the category and
// turn-selection reads. General listings omit successful deliveries and
// replace finish lines already accepted in a report with an in_report
// marker. Identity lookups show the lines and the latest three successes.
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
	// A child_session_id lookup can never match a pending spawn (a
	// pending spawn has no child id yet), so its delegations are not
	// loaded at all.
	pendingSpawns := map[string]any{}
	if action.ChildSessionID == nil {
		loaded, err := pendingSpawnEntries(ctx, parentSessionID, snapshot, action.SpawnRequestID)
		if err != nil {
			return nil, err
		}
		pendingSpawns = loaded
	}
	listed, err := apiBlocking(ctx, "load child relations", func() ([]core.SubagentRecord, error) {
		return store.ListSubagents(parentSessionID)
	})
	if err != nil {
		return nil, err
	}
	relations := make([]core.SubagentRecord, 0, len(listed))
	for _, relation := range listed {
		if relation.Kind == core.SubagentKindWorker {
			relations = append(relations, relation)
		}
	}
	for _, relation := range relations {
		delete(pendingSpawns, relation.RequestKey)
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
	// Visibility is decided here from the one lifecycle observation
	// captured per child below, before any child's turns, handbacks,
	// or reports are read: only stopped children are hidden by
	// default.
	stateFilter := len(action.State) > 0
	// A state or identity lookup names what the caller is looking
	// for, so hiding stopped children by default would defeat it:
	// either turns the default hiding off, as does
	// include_stopped. The listing filters (state, target, limit,
	// include_stopped) combine as AND, applied here before any
	// per-child read; an identity lookup stands alone (Validate
	// refuses combinations).
	identityFilter := action.ChildSessionID != nil || action.SpawnRequestID != nil
	hideDefault := !stateFilter && !identityFilter && !action.IncludeStopped
	var omittedStopped, omittedFiltered, omittedLimit int
	// A child_session_id names one of the parent's own worker
	// children: a full id, or a unique hexadecimal prefix among
	// them; an unknown, too-short or ambiguous id is refused the
	// way close refuses it.
	resolvedChildID := ""
	if action.ChildSessionID != nil {
		resolved, err := a.resolveListedChild(ctx, parentSessionID, *action.ChildSessionID)
		if err != nil {
			return nil, err
		}
		resolvedChildID = resolved
	}
	type listCandidate struct {
		relation      core.SubagentRecord
		observation   childLifecycleObservation
		displayRecord *core.SessionRecord
	}
	candidates := make([]listCandidate, 0, len(relations))
	for index := range relations {
		relation := &relations[index]
		childID := relation.ChildSessionID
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
		var lifePtr *core.ChildLife
		parkRecord, parkLife, closeRequested, known := a.exports.ChildParkSnapshot(childID)
		if known {
			record, lifePtr = &parkRecord, &parkLife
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
				lifePtr = &derived
			}
		}
		observation := childLifecycleObservation{record: record, life: lifePtr, closeRequested: closeRequested}
		// Identity and display facts come from the projection's
		// record when it has one; the observation above owns the
		// lifecycle facts. The fallback is the observed record.
		displayRecord := record
		if hasProjection {
			if held, found := projection.Records.Get(childID); found {
				displayRecord = &held
			}
		}
		if action.Target != nil && (displayRecord == nil || displayRecord.TargetTemplateID != *action.Target) {
			omittedFiltered++
			continue
		}
		if action.ChildSessionID != nil && childID != resolvedChildID {
			omittedFiltered++
			continue
		}
		if action.SpawnRequestID != nil && relation.RequestKey != *action.SpawnRequestID {
			omittedFiltered++
			continue
		}
		if hideDefault && (record == nil || (record.IsCleanlyStopped() && !observation.isAutoSuspended())) {
			omittedStopped++
			continue
		}
		candidates = append(candidates, listCandidate{relation: *relation, observation: observation, displayRecord: displayRecord})
	}
	childIDs := make([]string, 0, len(candidates))
	lifecycle := make(map[string]childLifecycleObservation, len(candidates))
	for _, cand := range candidates {
		childIDs = append(childIDs, cand.relation.ChildSessionID)
		lifecycle[cand.relation.ChildSessionID] = cand.observation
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
		relation      core.SubagentRecord
		displayRecord *core.SessionRecord
		observation   childLifecycleObservation
		progress      childProgress
		state         string
		output        *string
	}
	prepared := make([]preparedChild, 0, len(candidates))
	for _, cand := range candidates {
		childID := cand.relation.ChildSessionID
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
		state, output, _ := inputs.childStatus(childID, cand.observation, summary, starts[childID], progress, deliveries[childID], a.accountRefusal)
		if stateFilter && !slices.Contains(action.State, state) {
			omittedFiltered++
			continue
		}
		// The pre-read skip above covers only the cases
		// SubagentStatusFor answers stopped without reading the
		// child (missing record, cleanly stopped). A child read
		// anyway can still compute stopped (destroyed with data
		// loss, or stopped with an error but no failed start);
		// the default listing never shows a stopped entry.
		if hideDefault && state == "stopped" {
			omittedStopped++
			continue
		}
		prepared = append(prepared, preparedChild{relation: cand.relation, displayRecord: cand.displayRecord, observation: cand.observation, progress: *progress, state: state, output: output})
	}
	// The limit is applied once, to the entries that survived every
	// filter, so a child hidden only after its status is computed can
	// never take a slot from a visible one.
	if action.Limit != nil && len(prepared) > *action.Limit {
		omittedLimit += len(prepared) - *action.Limit
		prepared = prepared[len(prepared)-*action.Limit:]
	}
	var reportFacts map[string][]core.WorkFacts
	reportChildren := map[string]string{}
	versions := map[string]string{}
	detailsByChild := map[string]store.SubagentListingDetails{}
	if len(prepared) > 0 {
		detailIDs := make([]string, 0, len(prepared))
		for _, item := range prepared {
			detailIDs = append(detailIDs, item.relation.ChildSessionID)
			record := item.observation.record
			if item.state == "error" && record != nil && record.State == core.SessionStateError {
				versions[item.relation.ChildSessionID] = record.UpdatedAt
			}
		}
		listedDetails, err := apiBlocking(ctx, "load child listing details", func() ([]store.SubagentListingDetails, error) {
			return store.ListSubagentDetailsAmong(parentSessionID, detailIDs)
		})
		if err != nil {
			return nil, err
		}
		for _, detail := range listedDetails {
			detailsByChild[detail.Relation.ChildSessionID] = detail
		}
	}
	if !identityFilter {
		for _, item := range prepared {
			id := item.relation.ChildSessionID
			finish := detailsByChild[id].Relation.ReportedFinish
			if finish != nil && item.progress.Answer != nil && item.progress.Answer.WorkFacts != nil {
				reportChildren[core.SubagentUnansweredCorrectionKey(parentSessionID, id, finish)] = id
				reportChildren[core.SubagentReportKey(parentSessionID, id, finish)] = id
			}
		}
	}
	if len(reportChildren) > 0 {
		reportFacts, err = apiBlocking(ctx, "load accepted child report facts", func() (map[string][]core.WorkFacts, error) {
			return store.AcceptedReportFacts(parentSessionID, reportChildren)
		})
		if err != nil {
			return nil, err
		}
	}
	var pendingAutoResume map[string]bool
	if len(versions) > 0 {
		pendingAutoResume, err = apiBlocking(ctx, "check child EC2 auto-resumes", func() (map[string]bool, error) {
			return store.PendingEc2AutoResumeSessions(versions)
		})
		if err != nil {
			return nil, err
		}
	}
	const recentSuccesses = 3
	keepSuccesses := 0
	if identityFilter {
		keepSuccesses = recentSuccesses
	}
	agents := make([]any, 0, len(prepared))
	for index := range prepared {
		item := &prepared[index]
		detail, found := detailsByChild[item.relation.ChildSessionID]
		if !found {
			detail = store.SubagentListingDetails{Relation: item.relation}
		}
		relation := &detail.Relation
		displayRecord := item.displayRecord
		progress := &item.progress
		state, output := item.state, item.output
		name := liveChildName(displayRecord, relation.TaskName)
		var target any
		profileID := relation.ProfileID
		if displayRecord != nil {
			target = displayRecord.TargetTemplateID
			profileID = displayRecord.LastProfile
		}
		entry := &jsonvalue.Object{
			{Key: "child_session_id", Value: relation.ChildSessionID},
			{Key: "task_name", Value: relation.TaskName},
			{Key: "spawn_request_id", Value: relation.RequestKey},
			{Key: "name", Value: name},
			{Key: "role", Value: listedAgentRole(relation, detail.Category)},
			{Key: "target", Value: target},
			{Key: "repos", Value: stringsValue(agentRepoURLs(displayRecord, projectionPtr))},
			{Key: "profile_id", Value: profileID},
			{Key: "state", Value: state},
			{Key: "active_children", Value: int64(activeChildren[relation.ChildSessionID])},
		}
		if displayRecord != nil {
			entry.Set("title", displayRecord.ListedTitle())
		}
		if relation.Orchestrator && hasProjection && progress.ReportDir != nil {
			if owner, found := projection.EnvironmentOwners.Get(relation.ChildSessionID); found && owner == relation.ChildSessionID {
				entry.Set("report_dir", *progress.ReportDir)
			}
		}
		var currentProfile *string
		if displayRecord != nil {
			currentProfile = &displayRecord.LastProfile
		}
		selection := liveAgentSelection(projectionPtr, &detail, currentProfile)
		entry.Set("model", selection.Model)
		entry.Set("effort", optionalValue(selection.Effort))
		inputs.Annotate(relation.ChildSessionID, entry)
		compactDeliveredEntries(entry, keepSuccesses)
		if progress.accountHeld() && output != nil {
			entry.Set("error", *output)
		} else if state == "error" {
			if output != nil {
				entry.Set("error", *output)
			}
			if pendingAutoResume[relation.ChildSessionID] {
				entry.Set("auto_resume_pending", true)
				entry.Set("next_action", core.PendingEc2AutoResumeGuidance)
			} else if output != nil {
				entry.Set("next_action", core.FailedChildCloseGuidance)
			}
		}
		if displayRecord != nil && displayRecord.State == core.SessionStateProvisioning && hasProjection {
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
		markParkedObserved(entry, item.observation)
		markPromptable(entry, state, progress, item.observation.record, item.observation.isAutoSuspended())
		if held, ok := progress.Report.(core.ReportStateHeld); ok {
			entry.Set("waiting_on", jsonvalue.Object{
				{Key: "processes", Value: stringsValue(held.WaitingOn)},
				{Key: "since_ms", Value: held.SinceMs},
				{Key: "give_up_at_ms", Value: core.SaturatingAddInt64(held.SinceMs, core.HoldGiveUpMs)},
			})
		}
		if progress.Answer != nil && progress.Answer.WorkFacts != nil {
			facts := progress.Answer.WorkFacts
			// The report proves the parent has these facts only when it
			// carries this very observation; serde form ignores nil versus
			// empty collections.
			listed, err := core.SerdeJSON(facts)
			if err != nil {
				return nil, err
			}
			inReport := slices.ContainsFunc(reportFacts[relation.ChildSessionID], func(reported core.WorkFacts) bool {
				encoded, err := core.SerdeJSON(reported)
				return err == nil && bytes.Equal(encoded, listed)
			})
			entry.Set("facts", workFactsEntry(facts, nowMs, inReport))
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
	if omittedStopped+omittedFiltered+omittedLimit > 0 {
		omitted := &jsonvalue.Object{}
		if omittedStopped > 0 {
			omitted.Set("stopped", int64(omittedStopped))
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
func (a *ApiBackend) executeHandback(ctx context.Context, childID string, request *core.SubagentToolRequest, prepared *store.PreparedDelegation, handbackReview *childReview, action *core.SubagentToolActionHandback) (any, error) {
	relation, err := apiBlocking(ctx, "load sub-agent record", func() (*core.SubagentRecord, error) {
		return store.LoadSubagent(childID)
	})
	if err != nil {
		return nil, err
	}
	if relation == nil || !relation.HandbackTool {
		return nil, errors.New("handback is only for a Mjolnir sub-agent that was given the tool")
	}
	mayHaveSubmitted := prepared != nil && prepared.ExecutionResumed
	// The worker journal answers first. A report it already keeps for the
	// turn settles this request whatever the review or the report's checks
	// say now: an earlier execution may have submitted it and lost the
	// acknowledgement, and the worker can already be sending it to the
	// parent. The checks below guard only a new submission.
	journalChecked := prepared != nil && prepared.HandbackJournalChecked
	if prepared != nil && prepared.TurnTarget != nil && !journalChecked {
		handback := core.SubagentHandback{CommandID: *prepared.TurnTarget, Message: action.Message, RecordedAtMs: request.CreatedAtMs}
		settled, delivered, checked, err := a.handbackFromJournal(ctx, childID, mayHaveSubmitted, &handback)
		journalChecked = checked
		if err != nil {
			return nil, err
		}
		if settled {
			return handbackReply(delivered), nil
		}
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
			// An agent cannot close an oracle that never answers, so an oracle
			// does not refuse a handback. A late answer starts the orchestrator.
			active = slices.DeleteFunc(active, func(child activeChildSummary) bool { return child.Oracle })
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
	// Every field comes from the durable request (the worker stamps its
	// creation time), so a retry of this request submits the same report
	// and is recognized as the one already accepted.
	handback := core.SubagentHandback{
		CommandID:    commandID,
		Message:      action.Message,
		RecordedAtMs: request.CreatedAtMs,
	}
	recorded, err := a.recordHandbackWithWorker(ctx, childID, request.RequestID, mayHaveSubmitted, journalChecked, &handback)
	if err != nil {
		return nil, err
	}
	return handbackReply(recorded), nil
}

// handbackReply is the handback tool's answer: whether this report is the
// one its turn keeps.
func handbackReply(delivered bool) jsonvalue.Object {
	if delivered {
		return jsonvalue.Object{
			{Key: "delivered", Value: true},
			{Key: "message", Value: "Report delivered to the session that started you."},
		}
	}
	return jsonvalue.Object{
		{Key: "delivered", Value: false},
		{Key: "message", Value: "Nothing was sent: your report for this turn was already delivered. Stop now."},
	}
}

// workerNotConnected is why a child's report cannot be recorded with its worker
// while the child's view, which has viewError, is not connected.
func workerNotConnected(viewError *wiretypes.ViewError) error {
	if outage := sessionruntime.StoreOutage(viewError); outage != nil {
		return fmt.Errorf("Mjolnir cannot use its database: %w", outage)
	}
	return errors.New("your worker is not connected to Mjolnir")
}

// handbackFromJournal settles a handback from the report the child's journal
// already keeps for its turn, if any. settled false means the journal keeps
// none (or, before any submit could have happened, cannot be read now), so
// the request goes on as a new submission. Once an earlier execution may
// have submitted, an unreadable journal leaves the outcome unknown, and the
// request stays unanswered rather than being decided by today's checks.
func (a *ApiBackend) handbackFromJournal(ctx context.Context, childID string, mayHaveSubmitted bool, handback *core.SubagentHandback) (settled bool, delivered bool, checked bool, err error) {
	unknown := func(cause error) (bool, bool, bool, error) {
		if mayHaveSubmitted {
			return false, false, false, &retryableDelegationError{cause}
		}
		return false, false, false, nil
	}
	handle, found, err := a.sessionHandleOf(ctx, childID)
	if err != nil {
		return false, false, false, err
	}
	if !found {
		return unknown(workerNotConnected(nil))
	}
	view := handle.View()
	if !view.Connected || view.Snapshot == nil {
		return unknown(workerNotConnected(view.Error))
	}
	if protocol := view.Snapshot.Operational.Get().RelayProtocolVersion; protocol != nil && *protocol < core.RelayColocatedP2PProtocol {
		return false, false, false, nil
	}
	if err := handle.SyncNow(ctx); err != nil {
		return unknown(fmt.Errorf("Mjolnir could not read your worker's journal: %w", err))
	}
	kept := keptHandback(&handle, handback.CommandID)
	if kept == nil {
		return false, false, true, nil
	}
	if err := mirrorKeptHandback(ctx, childID, kept); err != nil {
		return false, false, false, err
	}
	return true, sameHandback(kept, handback), true, nil
}

// mirrorKeptHandback copies the report the worker journal kept into SQLite.
// The worker already kept it, so a failure only leaves the mirror missing,
// and the retry writes it.
func mirrorKeptHandback(ctx context.Context, childID string, kept *core.SubagentHandback) error {
	if _, err := apiBlocking(ctx, "record sub-agent report", func() (struct{}, error) {
		return struct{}{}, store.MirrorSubagentHandback(childID, kept)
	}); err != nil {
		return &retryableDelegationError{fmt.Errorf("Mjolnir could not store the report your worker kept yet: %w", err)}
	}
	return nil
}

// recordHandbackWithWorker records a child's report for its turn and returns
// whether this report is the one the turn keeps.
//
// The child's worker journal owns "the report accepted for this turn": the
// worker's own local handback route writes there, and the journal keeps the
// first report for each carried turn. The daemon route therefore submits the
// report to the worker and mirrors whatever report the journal kept into
// SQLite, so the finish report the worker sends its parent and the daemon's
// record can never name different text. Writing SQLite on its own would let
// the worker accept a second, different report locally once a review closed.
//
// The journal is read first. A report it already keeps for the turn settles
// the request without a submit; otherwise no command for this request was
// accepted yet, so its command ID is still free for whichever report is
// submitted. One command ID per durable request means a retry after a lost
// acknowledgement resubmits the same command, which the relay deduplicates
// instead of running its quota settlement again.
//
// mayHaveSubmitted is whether an earlier execution of this request may have
// reached the worker. Before any submit could have happened, a worker that
// cannot be reached gets a visible failure, and nothing is written that the
// worker could later contradict. After one may have happened, the outcome is
// the journal's: every failure is a retryableDelegationError, the durable
// request stays unanswered and is executed again, and the retry finds the
// outcome in the journal instead of a stored error. Only a worker older than
// the colocated protocol, which has no local route and so no second writer,
// keeps SQLite as the sole record.
func (a *ApiBackend) recordHandbackWithWorker(ctx context.Context, childID string, requestID string, mayHaveSubmitted bool, journalChecked bool, handback *core.SubagentHandback) (bool, error) {
	unreachable := func(cause error) error {
		if mayHaveSubmitted {
			return &retryableDelegationError{cause}
		}
		return fmt.Errorf("%w, so the report was not recorded; call handback again in a moment", cause)
	}
	handle, found, err := a.sessionHandleOf(ctx, childID)
	if err != nil {
		return false, err
	}
	if !found {
		return false, unreachable(workerNotConnected(nil))
	}
	view := handle.View()
	if !view.Connected || view.Snapshot == nil {
		return false, unreachable(workerNotConnected(view.Error))
	}
	if protocol := view.Snapshot.Operational.Get().RelayProtocolVersion; protocol != nil && *protocol < core.RelayColocatedP2PProtocol {
		return apiBlocking(ctx, "record sub-agent report", func() (bool, error) {
			return store.RecordSubagentHandback(childID, handback)
		})
	}
	if !journalChecked {
		if err := handle.SyncNow(ctx); err != nil {
			return false, unreachable(fmt.Errorf("Mjolnir could not read your worker's journal: %w", err))
		}
	}
	kept := keptHandback(&handle, handback.CommandID)
	if kept == nil {
		// A report SQLite already accepted for this turn, before the worker
		// journal owned reports (an older daemon on the same live turn), is
		// the turn's report: the worker adopts it rather than admitting this
		// one.
		submitted, err := apiBlocking(ctx, "load sub-agent report", func() (*core.SubagentHandback, error) {
			return store.LoadSubagentTurnHandback(childID, handback.CommandID)
		})
		if err != nil {
			return false, unreachable(err)
		}
		if submitted == nil {
			submitted = handback
		}
		if _, err := handle.Submit(ctx, "handback-"+requestID, core.RelayCommandRecordLocalHandback{Handback: core.DeepClone(*submitted)}); err != nil {
			// An explicit refusal means the worker did not accept the
			// command, so its reason is a true answer. Any other failure
			// may have lost an acceptance and is settled from the journal.
			var refused client.Refused
			var unconfirmed client.DeliveryUnconfirmed
			if errors.As(err, &refused) && !errors.As(err, &unconfirmed) {
				return false, fmt.Errorf("your worker refused the report, so it was not recorded; call handback again in a moment: %w", err)
			}
			return false, &retryableDelegationError{fmt.Errorf("your worker did not confirm the report yet: %w", err)}
		}
		if err := handle.SyncNow(ctx); err != nil {
			return false, &retryableDelegationError{fmt.Errorf("Mjolnir could not read the report back from your worker yet: %w", err)}
		}
		kept = keptHandback(&handle, handback.CommandID)
		if kept == nil {
			return false, &retryableDelegationError{errors.New("your worker's journal does not show the report for this turn yet")}
		}
	}
	if err := mirrorKeptHandback(ctx, childID, kept); err != nil {
		return false, err
	}
	return sameHandback(kept, handback), nil
}

// keptHandback is the report the child's journal, as last synced, keeps for
// the carried turn commandID names; nil when it keeps none.
func keptHandback(handle *client.SessionHandle, commandID string) *core.SubagentHandback {
	snapshot := handle.View().Snapshot
	if snapshot == nil {
		return nil
	}
	for _, existing := range snapshot.Operational.Get().RecordedHandbacks {
		if existing.Answers(commandID) {
			copied := existing
			return &copied
		}
	}
	return nil
}

// sameHandback is whether two reports for one carried turn are the same
// report. A stored report carries its turn's root command ID, so the turn is
// matched by the caller and only the report itself is compared here.
func sameHandback(a, b *core.SubagentHandback) bool {
	return a.Message == b.Message
}
