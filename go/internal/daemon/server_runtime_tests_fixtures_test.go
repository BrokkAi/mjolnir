// Port of the helpers of mj-daemon/src/server_runtime/tests.rs that its tests
// share (dmn-t, second half of the file): `prompt_action`, `new_action`,
// `insert_session_fixture`, `phone_session`, `fixture_runtime_sessions`,
// `publish_fixture`, `materialized_at` and `phone_move_action`. The helpers
// `controller_with_profiles` and `snapshot_with_project_sources` of the first
// half have a copy here under a suffixed name for the tests that use them.

package daemon

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// phoneMoveAction is `phone_move_action`.
func phoneMoveAction(t *testing.T, sessionID string) server.ControllerAction {
	t.Helper()
	var moveRequest core.MoveSessionRequest
	if err := json.Unmarshal([]byte(fmt.Sprintf(`{
		"preparation": {
			"selection": {"session_id": %q},
			"source_profile_id": "codex", "source_target_template_id": "podman",
			"cross_harness": false, "active": false, "queued_commands": [],
			"fingerprint": "prepared", "operation_id": "move-operation"
		},
		"queue": null, "acknowledge_interruption": true
	}`, sessionID)), &moveRequest); err != nil {
		t.Fatalf("decode the move request: %v", err)
	}
	return server.ControllerActionMove{Request: &moveRequest}
}

// promptAction is `prompt_action`.
func promptAction() server.ControllerActionPrompt {
	return server.ControllerActionPrompt{
		CommandID: nil,
		SessionID: "session-1",
		Text:      "ship it",
		Files:     nil,
		Images:    nil,
	}
}

// newAction is `new_action`.
func newAction() server.ControllerActionNew {
	title := "Phone launch"
	return server.ControllerActionNew{
		RememberLaunchChoices: true,
		RememberContainerSize: true,
		WorkspaceID:           "",
		ProfileID:             "codex",
		BundleID:              "project",
		TargetID:              "podman",
		Title:                 &title,
	}
}

// insertSessionFixture is `insert_session_fixture`: a record and the
// environment owner it names (its own id when owner is nil).
func insertSessionFixture(controllerArg *controller.Controller, record core.SessionRecord, owner *string) {
	id := record.ID
	ownerID := id
	if owner != nil {
		ownerID = *owner
	}
	controllerArg.State.EnvironmentOwners.Insert(id, ownerID)
	controllerArg.State.Sessions.Insert(id, record)
}

// phoneSession is `phone_session`.
func phoneSession(id string, viewedThroughEventOrdinal uint64) core.SessionRecord {
	override := "Phone launch"
	return core.SessionRecord{
		Oracle:                    true,
		WorkspaceID:               core.DefaultWorkspaceID,
		ID:                        id,
		Title:                     "Phone launch",
		HarnessKind:               core.HarnessKindCodex,
		LastProfile:               "codex",
		BundleID:                  "project",
		TargetTemplateID:          "podman",
		State:                     core.SessionStateProvisioning,
		SessionTitleOverride:      &override,
		CreatedAt:                 "2026-08-14T00:00:00Z",
		UpdatedAt:                 "2026-08-14T00:00:00Z",
		ViewedThroughEventOrdinal: viewedThroughEventOrdinal,
	}
}

// controllerWithProfilesS2 is `controller_with_profiles`: a controller whose
// config has a Codex profile for each id.
func controllerWithProfilesS2(ids ...string) controller.Controller {
	config := core.DefaultConfig()
	for _, id := range ids {
		config.Profiles[id] = core.NewHarnessProfile(core.HarnessKindCodex, filepath.Join("/home/agent", id))
	}
	return controller.Controller{Config: config, State: core.NewStateState()}
}

// snapshotWithProjectSourcesS2 is `snapshot_with_project_sources`.
func snapshotWithProjectSourcesS2(controllerArg *controller.Controller, sources *phoneProjectSources) server.ViewerSnapshot {
	resolved := sources.resolved(controllerArg)
	return viewerSnapshot(
		controllerArg,
		nil,
		nil,
		&phoneSessionViews{
			nativeAgents:   map[string][]core.NativeAgent{},
			conversations:  &core.SnapshotMap[string, conversationPreview]{},
			sessions:       &core.SnapshotMap[string, wiretypes.RuntimeSessionView]{},
			projectSources: &resolved,
			operations:     map[string]server.ViewerOperation{},
			moveRecoveries: nil,
			capacity:       nil,
			launchFailures: nil,
			reviews:        map[string][]wiretypes.RuntimeReviewView{},
		},
		1,
	)
}

// fixtureRuntimeSessions is `fixture_runtime_sessions`: a runtime view for
// every session that has operational or materialized state.
func fixtureRuntimeSessions(operational map[string]core.SharedSnapshot[core.RelayOperationalState], materialized map[string]wiretypes.RuntimeMaterializedSession) core.SnapshotMap[string, wiretypes.RuntimeSessionView] {
	views := core.NewSnapshotMap[string, wiretypes.RuntimeSessionView]()
	build := func(id string) {
		view := client.RuntimeSessionViewFromManaged(id, client.ManagedSessionView{})
		if live, found := operational[id]; found {
			view.Operational = &live
		}
		view.Connected = view.Operational != nil
		if projected, found := materialized[id]; found {
			snapshot := core.NewSharedSnapshot(projected)
			view.Materialized = &snapshot
		}
		views.Insert(id, view)
	}
	for id := range operational {
		build(id)
	}
	for id := range materialized {
		build(id)
	}
	return views
}

// publishFixture is `publish_fixture`: the snapshot a publisher gives for a
// runtime capture of controllerArg, as the daemon publishes it.
func publishFixture(t *testing.T, publisher *viewerPublication, controllerArg *controller.Controller, runtimeArg *wiretypes.RuntimeProjection) server.ViewerSnapshot {
	t.Helper()
	// A copy of the projection shares nothing a later edit can reach: every
	// map in it is copy-on-write and the rest is only read.
	capture := *runtimeArg
	capture.Metadata.Config = core.NewSharedSnapshot(controllerArg.Config)
	projectActivity(&capture, &wiretypes.RuntimeProjection{}, nil, nil)
	stampNeedsPerson(&capture, &wiretypes.RuntimeProjection{})
	nativeAgents := map[string][]core.NativeAgent{}
	moveRecoveries := viewerMoveRecoveries{}
	publisher.observeRuntime(&capture, nativeAgents, moveRecoveries)
	return publisher.snapshot(
		controllerArg,
		capture.Metadata.Workspaces,
		nil,
		&phoneSessionViews{
			nativeAgents:   nativeAgents,
			conversations:  &core.SnapshotMap[string, conversationPreview]{},
			sessions:       &capture.Sessions,
			projectSources: &core.SnapshotMap[string, resolvedProjectSource]{},
			operations:     map[string]server.ViewerOperation{},
			moveRecoveries: moveRecoveries,
			capacity:       nil,
			launchFailures: nil,
			reviews:        map[string][]wiretypes.RuntimeReviewView{},
		},
		capture.Revision,
	)
}

// materializedAt is `materialized_at`.
func materializedAt(ordinal uint64) core.MaterializedSession {
	materialized := core.MaterializedSessionEmpty("session-1")
	materialized.AppliedEventOrdinal = ordinal
	materialized.AppliedEventDigest = fmt.Sprintf("digest-%d", ordinal)
	return materialized
}

// moveRecoveryFixtureS2 is `move_recovery_fixture`: a cancelled Move with the
// private fields a recovery projection must not publish.
func moveRecoveryFixtureS2() core.MoveOperation {
	destinationProfile, destinationTarget := "destination-profile", "destination-target"
	destinationMounts := []core.AdditionalMount{{Source: "/destination/source", Destination: "/destination/target", Access: core.MountAccessRo}}
	nativeSessionID, failure := "private-native-id", "private path and token"
	return core.MoveOperation{
		AcknowledgeInterruption: false,
		InPlaceState:            core.InPlaceMoveState{Kind: core.InPlaceMoveStateUnfenced},
		InPlace:                 false,
		SourceCheckpointOnly:    false,
		OperationID:             "move-1",
		Selection: core.MoveSelection{
			ClearResourceAllocation: true,
			SessionID:               "session-1",
			ProfileID:               &destinationProfile,
			TargetTemplateID:        &destinationTarget,
			AdditionalMounts:        &destinationMounts,
		},
		SourceProfileID:        "source-profile",
		SourceTargetTemplateID: "source-target",
		SourceNativeSessionID:  &nativeSessionID,
		SourceAdditionalMounts: []core.AdditionalMount{{Source: "/source/source", Destination: "/source/target", Access: core.MountAccessCow}},
		SourceResourceAllocation: core.SessionResourceAllocationContainer{
			Cpus:        2,
			MemoryBytes: 4096,
		},
		ConfigurationFingerprint: "private-fingerprint",
		Queue:                    core.ResumeQueueDispositionStart,
		Phase:                    core.MovePhaseCancelled,
		QueueAdmissionStarted:    false,
		QueueAdmissionFinished:   false,
		CancellationRequested:    true,
		CreatedAt:                "now",
		UpdatedAt:                "now",
		Error:                    &failure,
	}
}
