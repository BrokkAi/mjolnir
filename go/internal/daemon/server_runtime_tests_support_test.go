// The `#[cfg(test)]` items of mj-daemon/src/server_runtime/{preflight,
// phone_actions,project_sources,projection,publication,snapshot}.rs, which the
// tests of server_runtime/tests.rs use (ported by dmn-u05 with those files).

package daemon

import (
	"context"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// runNewPreflight is preflight.rs `run_new_preflight`: the preflight for a new
// session with an executor nothing cancels.
func runNewPreflight(config core.Config, bundleID string, targetID string, projectDirectory *string) (client.PreflightNew, error) {
	return runNewPreflightWithExecutor(
		config,
		bundleID,
		targetID,
		projectDirectory,
		core.NewCancellableProcessExecutor(new(atomic.Bool)),
	)
}

// readReceiptPlan is what one phone read receipt actually needs.
type readReceiptPlan int

const (
	readReceiptPlanUnknownSession readReceiptPlan = iota
	// The cursor has not advanced, so the receipt needs no work at all.
	readReceiptPlanAlreadyRead
	// The cursor advanced: persist it, then refresh the snapshot.
	readReceiptPlanPersist
)

func planReadReceipt(state *core.StateState, sessionID string, through uint64) readReceiptPlan {
	session := state.Sessions.GetShared(sessionID)
	if session == nil {
		return readReceiptPlanUnknownSession
	}
	if through > session.ViewedThroughEventOrdinal {
		return readReceiptPlanPersist
	}
	return readReceiptPlanAlreadyRead
}

// applyReadReceipt records a persisted receipt in the in-memory projection,
// reporting whether the cursor moved. That is exactly when the snapshot
// revision has to move, so surfaces showing unread state refresh and nothing
// else does.
func applyReadReceipt(state *core.StateState, sessionID string, receipt uint64) bool {
	session := state.Sessions.GetMut(sessionID)
	if session == nil {
		return false
	}
	if receipt <= session.ViewedThroughEventOrdinal {
		return false
	}
	session.ViewedThroughEventOrdinal = receipt
	return true
}

func (p *phoneActionControl) grantNewCommit() bool {
	return p.lifecycle != nil && p.lifecycle.GrantCommit()
}

// retryNow makes the entry's retry due now (project_sources.rs
// `PhoneProjectSources::retry_now`).
func (p *phoneProjectSources) retryNow(id string) {
	entry, found := p.entries[id]
	if !found {
		panic("retry entry")
	}
	if entry.retryAt != nil {
		delete(p.retries, projectSourceRetry{V0: *entry.retryAt, V1: id})
	}
	deadline := time.Now()
	entry.retryAt = &deadline
	p.retries[projectSourceRetry{V0: deadline, V1: id}] = struct{}{}
	p.entries[id] = entry
}

// resolved is project_sources.rs `PhoneProjectSources::resolved`: the sources
// the current entries resolved.
func (p *phoneProjectSources) resolved(controllerArg *controller.Controller) core.SnapshotMap[string, resolvedProjectSource] {
	result := core.NewSnapshotMap[string, resolvedProjectSource]()
	for id, entry := range p.entries {
		if !entry.key.matches(id, controllerArg) || entry.source == nil {
			continue
		}
		result.Insert(id, resolvedProjectSource{key: entry.key, source: *entry.source})
	}
	return result
}

func (g *conversationProjectionGate) addPermits(n int) {
	g.mu.Lock()
	g.capacity += n
	g.inUse += n
	g.mu.Unlock()
	for range n {
		g.release()
	}
}

// newConversationProjectionDispatcherWithPermits is projection.rs
// `ConversationProjectionDispatcher::with_permits`.
func newConversationProjectionDispatcherWithPermits(results async.MpscSender[conversationProjectionResult], shutdown context.Context, permits int) conversationProjectionDispatcher {
	return newConversationProjectionDispatcherWithGate(results, shutdown, newConversationProjectionGate(permits))
}

// snapshot is publication.rs `ViewerPublication::snapshot`.
func (v *viewerPublication) snapshot(controllerArg *controller.Controller, workspaces []core.WorkspaceRecord, quotas map[string]wiretypes.ProfileQuota, views *phoneSessionViews, revision uint64) server.ViewerSnapshot {
	return v.snapshotAt(controllerArg, workspaces, quotas, views, struct {
		V0 uint64
		V1 uint64
	}{revision, nowSeconds()})
}

// nowSeconds is snapshot.rs `now_seconds`.
func nowSeconds() uint64 {
	return uint64(max(core.EpochMillis(), 0)) / 1_000
}

// viewerSnapshot is snapshot.rs `viewer_snapshot`: the snapshot of a
// controller, with the capture a daemon would have published for it.
func viewerSnapshot(controllerArg *controller.Controller, workspaces []core.WorkspaceRecord, quotas map[string]wiretypes.ProfileQuota, views *phoneSessionViews, revision uint64) server.ViewerSnapshot {
	return viewerSnapshotAt(controllerArg, workspaces, quotas, views, revision, nowSeconds())
}

// viewerSnapshotAt is viewerSnapshot taken at now, for a test whose fixture
// is dated from the same reading of the clock.
func viewerSnapshotAt(controllerArg *controller.Controller, workspaces []core.WorkspaceRecord, quotas map[string]wiretypes.ProfileQuota, views *phoneSessionViews, revision, now uint64) server.ViewerSnapshot {
	var children server.ViewerChildren
	for _, relation := range controllerArg.State.Subagents.All() {
		byChild := children.Entry(relation.ParentSessionID).OrInsertWith(core.NewSnapshotMap[string, core.SubagentKind])
		byChild.Insert(relation.ChildSessionID, relation.Kind)
	}
	capture := wiretypes.RuntimeProjection{
		Records:           controllerArg.State.Sessions,
		EnvironmentOwners: controllerArg.State.EnvironmentOwners,
		Subagents:         controllerArg.State.Subagents,
		Sessions:          *views.sessions,
		Metadata: wiretypes.RuntimeMetadata{
			Config:     core.NewSharedSnapshot(controllerArg.Config),
			Workspaces: slices.Clone(workspaces),
		},
	}
	for id, operation := range views.operations {
		var kind wiretypes.RuntimeLifecycleKind
		switch operation.Kind {
		case server.ViewerOperationKindCreate:
			kind = wiretypes.RuntimeLifecycleKindCreate
		case server.ViewerOperationKindResume:
			kind = wiretypes.RuntimeLifecycleKindResume
		case server.ViewerOperationKindSuspend:
			kind = wiretypes.RuntimeLifecycleKindSuspend
		case server.ViewerOperationKindDestroy:
			kind = wiretypes.RuntimeLifecycleKindForceDestroy
		case server.ViewerOperationKindStop:
			kind = wiretypes.RuntimeLifecycleKindStopSubagent
		case server.ViewerOperationKindCleanup:
			kind = wiretypes.RuntimeLifecycleKindCleanup
		case server.ViewerOperationKindMove:
			kind = wiretypes.RuntimeLifecycleKindMove
		case server.ViewerOperationKindCheckpoint:
			continue
		}
		capture.Metadata.Lifecycles = append(capture.Metadata.Lifecycles, wiretypes.RuntimeLifecycleView{
			OperationID:           "fixture-" + id,
			SessionID:             id,
			Kind:                  kind,
			Cancellable:           operation.Cancellable,
			StartedAtEpochSeconds: operation.StartedAtEpochSeconds,
		})
	}
	// The lifecycles of a map are in session order, as a BTreeMap iterates.
	slices.SortFunc(capture.Metadata.Lifecycles, func(left, right wiretypes.RuntimeLifecycleView) int {
		return strings.Compare(left.SessionID, right.SessionID)
	})
	for _, agents := range views.nativeAgents {
		for _, agent := range agents {
			capture.NativeAgents.Insert(agent.ViewID(), core.NativeAgentSummary{Agent: agent})
		}
	}
	failedLaunchRetries := map[string]struct{}{}
	for id, record := range capture.Records.All() {
		if store.FailedFirstLaunch(record, capture.Subagents.ContainsKey(id), nil) {
			failedLaunchRetries[id] = struct{}{}
		}
	}
	capture.Metadata.FailedLaunchRetries = failedLaunchRetries
	committed, err := store.WriterCommittedState()
	if err != nil {
		committed = nil
	}
	projectActivity(&capture, &wiretypes.RuntimeProjection{}, committed, nil)
	stampNeedsPerson(&capture, &wiretypes.RuntimeProjection{})
	ids := map[string]struct{}{}
	for id := range controllerArg.State.Sessions.Keys() {
		ids[id] = struct{}{}
	}
	return viewerSnapshotSelected(
		controllerArg,
		workspaces,
		quotas,
		views,
		struct {
			V0 uint64
			V1 uint64
		}{revision, now},
		viewerRecordSelection{ids: ids, children: children, suffixes: chat.NewSessionNames(&controllerArg.State).Suffixes},
		&capture,
	)
}

// turnStatusCorpusViewer is snapshot.rs `turn_status_corpus_viewer`: the
// snapshot of a captured projection and its durable state.
func turnStatusCorpusViewer(capture *wiretypes.RuntimeProjection, committed *store.CommittedState) server.ViewerSnapshot {
	controllerArg := controller.ConfigOnlyController(*capture.Metadata.Config.Get())
	controllerArg.State = committed.State
	var children server.ViewerChildren
	for _, relation := range capture.Subagents.All() {
		byChild := children.Entry(relation.ParentSessionID).OrInsertWith(core.NewSnapshotMap[string, core.SubagentKind])
		byChild.Insert(relation.ChildSessionID, relation.Kind)
	}
	nativeAgents := map[string][]core.NativeAgent{}
	for _, native := range capture.NativeAgents.All() {
		nativeAgents[native.Agent.OwnerSessionID] = append(nativeAgents[native.Agent.OwnerSessionID], native.Agent)
	}
	operations := map[string]server.ViewerOperation{}
	for i := range capture.Metadata.Lifecycles {
		view := &capture.Metadata.Lifecycles[i]
		operations[view.SessionID] = viewerOperation(view)
	}
	var conversations core.SnapshotMap[string, conversationPreview]
	var projectSources core.SnapshotMap[string, resolvedProjectSource]
	views := &phoneSessionViews{
		nativeAgents:   nativeAgents,
		conversations:  &conversations,
		sessions:       &capture.Sessions,
		projectSources: &projectSources,
		operations:     operations,
		moveRecoveries: nil,
		capacity:       nil,
		launchFailures: nil,
		reviews:        viewerReviews(capture.Metadata.Reviews),
	}
	ids := map[string]struct{}{}
	for id := range capture.Records.Keys() {
		ids[id] = struct{}{}
	}
	return viewerSnapshotSelected(
		&controllerArg,
		nil,
		nil,
		views,
		struct {
			V0 uint64
			V1 uint64
		}{1, 1},
		viewerRecordSelection{ids: ids, children: children, suffixes: chat.NewSessionNames(&controllerArg.State).Suffixes},
		capture,
	)
}
