// Port of mj-daemon/src/server_runtime/publication.rs.

// Incremental public rows; raw daemon configuration never crosses the web API.

package daemon

import (
	"iter"
	"maps"
	"reflect"
	"slices"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// Rust derives: Clone, Default. The zero value is usable: the maps are made on
// first use. A copy shares them, as the persistent maps of the Rust value
// share their trees only until one side edits; the owner never edits a copy.
type viewerPublication struct {
	records           core.SnapshotMap[string, core.SessionRecord]
	browser           browserInputs
	nativeAgents      map[string][]core.NativeAgent
	moveRecoveries    viewerMoveRecoveries
	subagents         core.SnapshotMap[string, core.SubagentMetadata]
	environmentOwners core.SnapshotMap[string, string]
	children          server.ViewerChildren
	config            *core.Config
	rows              server.ViewerSessions
	operations        map[string]server.ViewerOperation
	reviews           map[string][]wiretypes.RuntimeReviewView
	runtime           wiretypes.RuntimeProjection
	dirty             map[string]struct{}
	projectDirty      map[string]struct{}
	workspaceCount    int
	capabilities      core.SharedSnapshot[core.ProfileCapabilitiesSnapshot]
	capabilitiesDirty bool
}

// initialized makes the zero value usable as `Default::default()` is.
func (v *viewerPublication) initialized() {
	if v.dirty == nil {
		v.dirty = map[string]struct{}{}
	}
	if v.projectDirty == nil {
		v.projectDirty = map[string]struct{}{}
	}
}

func (v *viewerPublication) project(runtimeArg *wiretypes.RuntimeProjection, browser *browserInputs, sequence uint64, capturedAt uint64) server.ViewerSnapshot {
	v.initialized()
	for id := range v.browser.conversations.Changes(browser.conversations, deepEqualValues[conversationPreview]) {
		v.dirty[id] = struct{}{}
	}
	for id := range v.browser.projectSources.Changes(browser.projectSources, deepEqualValues[resolvedProjectSource]) {
		v.dirty[id] = struct{}{}
		v.projectDirty[id] = struct{}{}
	}
	v.browser = *browser
	// `mem::take`: the maps are this call's until they are stored back.
	nativeAgents := v.nativeAgents
	if nativeAgents == nil {
		nativeAgents = map[string][]core.NativeAgent{}
	}
	moveRecoveries := v.moveRecoveries
	if moveRecoveries == nil {
		moveRecoveries = viewerMoveRecoveries{}
	}
	v.nativeAgents, v.moveRecoveries = nil, nil
	v.observeRuntime(runtimeArg, nativeAgents, moveRecoveries)
	controllerArg := controller.Controller{
		Config: runtimeArg.Metadata.InstalledConfig(),
		State:  core.NewStateState(),
	}
	installCapturedRecords(&controllerArg, runtimeArg)
	for id, message := range browser.actionErrors.All() {
		if record := controllerArg.State.Sessions.GetShared(id); record != nil && record.LastError == nil {
			text := *message
			controllerArg.State.Sessions.GetMut(id).LastError = &text
		}
	}
	operations := map[string]server.ViewerOperation{}
	for i := range runtimeArg.Metadata.Lifecycles {
		view := &runtimeArg.Metadata.Lifecycles[i]
		operations[view.SessionID] = viewerOperation(view)
	}
	snapshot := v.snapshotAt(
		&controllerArg,
		runtimeArg.Metadata.Workspaces,
		runtimeArg.Metadata.Quotas.Get().Reports,
		&phoneSessionViews{
			nativeAgents:   nativeAgents,
			conversations:  &browser.conversations,
			sessions:       &runtimeArg.Sessions,
			projectSources: &browser.projectSources,
			operations:     operations,
			moveRecoveries: moveRecoveries,
			capacity:       viewerCapacity(&runtimeArg.Metadata, capturedAt),
			launchFailures: *browser.launchFailures.Get(),
			reviews:        viewerReviews(runtimeArg.Metadata.Reviews),
		},
		struct {
			V0 uint64
			V1 uint64
		}{sequence, capturedAt},
	)
	v.nativeAgents = nativeAgents
	v.moveRecoveries = moveRecoveries
	snapshot.HasStagingWarning = runtimeArg.Metadata.StagingWarning != ""
	snapshot.Notices = slices.Clone(*browser.notices.Get())
	snapshot.PriorityNotifications = runtimeArg.PriorityNotifications
	snapshot.PriorityActivity = runtimeArg.PriorityActivity
	snapshot.DecisionCards = runtimeArg.DecisionCards
	snapshot.RetiredSessionIDs = browser.retiredSessionIDs
	return snapshot
}

// Update only metadata named by the daemon's persistent-map differences.
func (v *viewerPublication) observeRuntime(next *wiretypes.RuntimeProjection, native map[string][]core.NativeAgent, moves viewerMoveRecoveries) {
	v.initialized()
	previous := &v.runtime.Metadata
	current := &next.Metadata
	capabilitiesDiffer := !previous.ProfileCapabilities.Equal(current.ProfileCapabilities, deepEqualValues[core.ProfileCapabilitiesSnapshot]) ||
		!previous.Config.Equal(current.Config, deepEqualValues[core.Config])
	v.capabilitiesDirty = v.capabilitiesDirty || capabilitiesDiffer
	previousStorage := previous.Storage
	storage := current.Storage
	if !previousStorage.PtrEq(storage) && storageProblemInputsDiffer(*previousStorage.Get(), *storage.Get()) {
		// A borrower writes where its owner's checkout is, so the problem is
		// read through the bindings of the same projection.
		records := core.NewStateState()
		records.Sessions, records.EnvironmentOwners = next.Records, next.EnvironmentOwners
		for id, record := range next.Records.All() {
			paths, err := records.SessionStorage(record, current.Config.Get())
			if err != nil {
				continue
			}
			before, hadBefore := paths.ProblemIn(*previousStorage.Get())
			after, hasAfter := paths.ProblemIn(*storage.Get())
			if hadBefore != hasAfter || before != after {
				v.dirty[id] = struct{}{}
			}
		}
	}
	for id := range previous.FailedLaunchRetries {
		if _, found := current.FailedLaunchRetries[id]; !found {
			v.dirty[id] = struct{}{}
		}
	}
	for id := range current.FailedLaunchRetries {
		if _, found := previous.FailedLaunchRetries[id]; !found {
			v.dirty[id] = struct{}{}
		}
	}
	// A peer can gain or lose a suffix without changing its own record.
	for id := range v.runtime.SessionNameSuffixes.Changes(next.SessionNameSuffixes, deepEqualValues[string]) {
		v.dirty[id] = struct{}{}
	}
	for id := range v.runtime.Verdicts.Changes(next.Verdicts, deepEqualValues[wiretypes.SessionVerdict]) {
		v.dirty[id] = struct{}{}
	}
	for id := range v.runtime.Sessions.Changes(next.Sessions, deepEqualValues[wiretypes.RuntimeSessionView]) {
		v.dirty[id] = struct{}{}
	}
	for id, summary := range v.runtime.NativeAgents.Changes(next.NativeAgents, deepEqualValues[core.NativeAgentSummary]) {
		old := v.runtime.NativeAgents.GetShared(id)
		if old != nil && summary != nil && reflect.DeepEqual(old.Agent, summary.Agent) {
			continue
		}
		if old == nil && summary == nil {
			continue
		}
		if old != nil {
			owner := old.Agent.OwnerSessionID
			if summary == nil || summary.Agent.OwnerSessionID != owner {
				if children, found := native[owner]; found {
					children = slices.DeleteFunc(slices.Clone(children), func(child core.NativeAgent) bool { return child.ViewID() == id })
					if len(children) == 0 {
						delete(native, owner)
					} else {
						native[owner] = children
					}
				}
			}
			v.dirty[owner] = struct{}{}
		}
		if summary != nil {
			owner := summary.Agent.OwnerSessionID
			children := slices.Clone(native[owner])
			if index := slices.IndexFunc(children, func(child core.NativeAgent) bool { return child.SessionID == summary.Agent.SessionID }); index >= 0 {
				children[index] = summary.Agent
			} else {
				children = append(children, summary.Agent)
				slices.SortStableFunc(children, func(left, right core.NativeAgent) int {
					switch {
					case left.SessionID < right.SessionID:
						return -1
					case left.SessionID > right.SessionID:
						return 1
					}
					return 0
				})
			}
			native[owner] = children
			v.dirty[owner] = struct{}{}
		}
	}
	moveChanges := map[string]struct{}{}
	for id := range v.runtime.Moves.Changes(next.Moves, deepEqualValues[core.MoveOperation]) {
		moveChanges[id] = struct{}{}
	}
	for id := range v.runtime.Records.Changes(next.Records, deepEqualValues[core.SessionRecord]) {
		moveChanges[id] = struct{}{}
	}
	for _, id := range slices.Sorted(maps.Keys(moveChanges)) {
		var recovery *sessiontypes.ViewerMoveRecovery
		if operation := next.Moves.GetShared(id); operation != nil {
			recovery = sessiontypes.ViewerMoveRecoveryFromOperation(operation)
		}
		if recovery != nil {
			if record := next.Records.GetShared(id); record != nil && record.LifecycleGenerationPinned {
				recovery.CheckpointRetained = true
			}
			moves[id] = *recovery
		} else {
			delete(moves, id)
		}
		v.dirty[id] = struct{}{}
	}
	for id := range previous.SessionAttention.Changes(current.SessionAttention, deepEqualValues[core.SessionAttention]) {
		v.dirty[id] = struct{}{}
		for _, runtime := range []*wiretypes.RuntimeProjection{&v.runtime, next} {
			if agent := runtime.NativeAgents.GetShared(id); agent != nil {
				v.dirty[agent.Agent.OwnerSessionID] = struct{}{}
			}
		}
	}
	if !maps.Equal(previous.WakingSessions, current.WakingSessions) {
		maps.Copy(v.dirty, previous.WakingSessions)
		maps.Copy(v.dirty, current.WakingSessions)
	}
	for id := range previous.FormHolders.Changes(current.FormHolders, deepEqualValues[string]) {
		v.dirty[id] = struct{}{}
	}
	for id := range previous.NotificationDismissals.Changes(current.NotificationDismissals, deepEqualValues[core.NotificationDismissal]) {
		v.dirty[id] = struct{}{}
	}
	for id := range previous.UnreadFrontiers.Changes(current.UnreadFrontiers, deepEqualValues[uint64]) {
		v.dirty[id] = struct{}{}
	}
	var empty core.SnapshotMap[string, wiretypes.NotificationCard]
	previousCards, currentCards := empty, empty
	if previous.NotificationCards != nil {
		previousCards = *previous.NotificationCards
	}
	if current.NotificationCards != nil {
		currentCards = *current.NotificationCards
	}
	for id := range previousCards.Changes(currentCards, deepEqualValues[wiretypes.NotificationCard]) {
		v.dirty[id] = struct{}{}
	}
	v.runtime = *next
}

func (v *viewerPublication) snapshotAt(controllerArg *controller.Controller, workspaces []core.WorkspaceRecord, quotas map[string]wiretypes.ProfileQuota, views *phoneSessionViews, stamp struct {
	V0 uint64
	V1 uint64
}) server.ViewerSnapshot {
	v.initialized()
	configChanged := v.config == nil || !reflect.DeepEqual(*v.config, controllerArg.Config)
	if configChanged || v.workspaceCount != len(workspaces) {
		for id := range controllerArg.State.Sessions.Keys() {
			v.dirty[id] = struct{}{}
		}
	}
	checkoutChanges := map[string]struct{}{}
	projectDirectory := func(record *core.SessionRecord) (string, bool) {
		if record == nil {
			return "", false
		}
		return record.RecordCheckout().ProjectDirectory()
	}
	for id, record := range v.records.Changes(controllerArg.State.Sessions, deepEqualValues[core.SessionRecord]) {
		v.dirty[id] = struct{}{}
		v.projectDirty[id] = struct{}{}
		beforeDirectory, hadDirectory := projectDirectory(v.records.GetShared(id))
		afterDirectory, hasDirectory := projectDirectory(record)
		if hadDirectory != hasDirectory || beforeDirectory != afterDirectory {
			checkoutChanges[id] = struct{}{}
		}
	}
	for id := range v.environmentOwners.Changes(controllerArg.State.EnvironmentOwners, deepEqualValues[string]) {
		v.dirty[id] = struct{}{}
	}
	// A borrower reads the physical owner's checkout, even when that owner
	// is not its sub-agent parent. Only the project directory affects Move
	// eligibility and the filesystems the borrower writes to, so ordinary
	// changes to an owner do not scan the bindings.
	if len(checkoutChanges) != 0 {
		for id, owner := range controllerArg.State.EnvironmentOwners.All() {
			if _, changed := checkoutChanges[*owner]; changed {
				v.dirty[id] = struct{}{}
			}
		}
	}
	for id, relation := range v.subagents.Changes(controllerArg.State.Subagents, deepEqualValues[core.SubagentMetadata]) {
		v.dirty[id] = struct{}{}
		v.projectDirty[id] = struct{}{}
		if before := v.subagents.GetShared(id); before != nil {
			v.dirty[before.ParentSessionID] = struct{}{}
			if children := v.children.GetMut(before.ParentSessionID); children != nil {
				children.Remove(id)
				if children.IsEmpty() {
					v.children.Remove(before.ParentSessionID)
				}
			}
		}
		if relation != nil {
			v.dirty[relation.ParentSessionID] = struct{}{}
			byChild := v.children.Entry(relation.ParentSessionID).OrInsertWith(core.NewSnapshotMap[string, core.SubagentKind])
			byChild.Insert(id, relation.Kind)
		}
	}
	for id := range v.operations {
		if !sameViewerOperation(v.operations, views.operations, id) {
			v.dirty[id] = struct{}{}
		}
	}
	for id := range views.operations {
		if !sameViewerOperation(v.operations, views.operations, id) {
			v.dirty[id] = struct{}{}
		}
	}
	for id := range v.reviews {
		if !sameRuntimeReviews(v.reviews, views.reviews, id) {
			v.dirty[id] = struct{}{}
		}
	}
	for id := range views.reviews {
		if !sameRuntimeReviews(v.reviews, views.reviews, id) {
			v.dirty[id] = struct{}{}
		}
	}
	// Each row also reads its children's captured facts. Use both
	// relationship versions so a reparent invalidates both parents.
	var parents []string
	for id := range v.dirty {
		for _, subagents := range []*core.SnapshotMap[string, core.SubagentMetadata]{&v.subagents, &controllerArg.State.Subagents} {
			if relation := subagents.GetShared(id); relation != nil {
				parents = append(parents, relation.ParentSessionID)
			}
		}
	}
	for _, parent := range parents {
		v.dirty[parent] = struct{}{}
	}
	// Descendants inherit project identity from their parent. Only that
	// dependency subtree is invalidated when the parent changes.
	pending := slices.Sorted(maps.Keys(v.projectDirty))
	v.projectDirty = map[string]struct{}{}
	visited := map[string]struct{}{}
	for _, id := range pending {
		visited[id] = struct{}{}
	}
	for len(pending) != 0 {
		id := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		if children := v.children.GetShared(id); children != nil {
			for child := range children.Keys() {
				v.dirty[child] = struct{}{}
				if _, seen := visited[child]; !seen {
					visited[child] = struct{}{}
					pending = append(pending, child)
				}
			}
		}
	}
	failedLaunchRetries := map[string]struct{}(v.runtime.Metadata.FailedLaunchRetries)
	snapshot := viewerSnapshotSelected(
		controllerArg,
		workspaces,
		quotas,
		views,
		stamp,
		viewerRecordSelection{
			suffixes:            v.runtime.SessionNameSuffixes,
			ids:                 v.dirty,
			children:            v.children,
			failedLaunchRetries: &failedLaunchRetries,
		},
		&v.runtime,
	)
	for id := range v.dirty {
		// A row the snapshot holds is shared with it; one it does not is gone.
		v.rows.Rows.CopyEntry(snapshot.Sessions.Rows, id, true)
	}
	v.rows.IndexBrowserFeed()
	snapshot.Sessions = v.rows
	if v.capabilitiesDirty || configChanged {
		v.capabilities = core.NewSharedSnapshot(core.DaemonCapabilitiesView(v.runtime.Metadata.ProfileCapabilities.Get(), &controllerArg.Config).ForConfig())
		v.capabilitiesDirty = false
	}
	snapshot.ProfileCapabilities = v.capabilities
	v.workspaceCount = len(workspaces)
	v.records = controllerArg.State.Sessions
	v.subagents = controllerArg.State.Subagents
	v.environmentOwners = controllerArg.State.EnvironmentOwners
	if configChanged {
		config := controllerArg.Config
		v.config = &config
	}
	v.operations = maps.Clone(views.operations)
	v.reviews = maps.Clone(views.reviews)
	clear(v.dirty)
	return snapshot
}

// sameViewerOperation is `a.get(id) == b.get(id)` for two operation maps.
func sameViewerOperation(left, right map[string]server.ViewerOperation, id string) bool {
	leftOperation, inLeft := left[id]
	rightOperation, inRight := right[id]
	return inLeft == inRight && reflect.DeepEqual(leftOperation, rightOperation)
}

// sameRuntimeReviews is `a.get(id) == b.get(id)` for two review maps.
func sameRuntimeReviews(left, right map[string][]wiretypes.RuntimeReviewView, id string) bool {
	leftReviews, inLeft := left[id]
	rightReviews, inRight := right[id]
	return inLeft == inRight && slices.EqualFunc(leftReviews, rightReviews, func(a, b wiretypes.RuntimeReviewView) bool {
		return reflect.DeepEqual(a, b)
	})
}

// storageProblemInputsDiffer is `storage_problem_inputs(a).ne(storage_problem_inputs(b))`.
func storageProblemInputsDiffer(previous, next []core.TargetStorageView) bool {
	return !slices.EqualFunc(
		slices.Collect(storageProblemInputs(previous)),
		slices.Collect(storageProblemInputs(next)),
		func(a, b any) bool { return reflect.DeepEqual(a, b) },
	)
}

// A healthy host has no session warning. Sample time is target metadata
// even for full hosts; path routing and warning text use the other fields.
//
// Each item is a `storageProblemInput`: compare items by value, not with `==`.
func storageProblemInputs(views []core.TargetStorageView) iter.Seq[any] {
	return func(yield func(any) bool) {
		for i := range views {
			view := &views[i]
			worst := view.Worst()
			if len(view.HeldPaths) == 0 && view.UnattributedNoSpace == nil && (worst == nil || worst.Condition != core.StorageConditionFull) {
				continue
			}
			if !yield(storageProblemInput{
				host:                view.Host,
				connection:          view.Connection,
				home:                view.Home,
				filesystems:         view.Filesystems,
				heldPaths:           view.HeldPaths,
				unattributedNoSpace: view.UnattributedNoSpace,
			}) {
				return
			}
		}
	}
}

// storageProblemInput is the tuple `storage_problem_inputs` yields.
type storageProblemInput struct {
	host                string
	connection          string
	home                *string
	filesystems         []core.FilesystemView
	heldPaths           []string
	unattributedNoSpace *string
}
