// The helpers of mj-daemon/src/server_runtime/tests.rs that the tests of its
// first half (lines 1-1814: the web and phone projection, preflight and
// listener tests) use alone: `bare_preflight_config`, `move_recovery_fixture`
// and `controller_with_profiles` (`phone_move_action` is in
// server_runtime_tests_fixtures_test.go), plus S1-suffixed
// copies of the helpers of the second half (`insert_session_fixture`,
// `phone_session`, `fixture_runtime_sessions`), which another unit ports
// under their own names.

package daemon

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// bareProjectConfig is `bare_preflight_config`.
func bareProjectConfig() core.Config {
	config := core.DefaultConfig()
	config.Targets["raw"] = core.TargetTemplateLocalBare{}
	return config
}

// moveRecoveryFixture is `move_recovery_fixture`.
func moveRecoveryFixture() core.MoveOperation {
	destinationProfile, destinationTarget := "destination-profile", "destination-target"
	nativeSessionID := "private-native-id"
	failure := "private path and token"
	destinationMounts := []core.AdditionalMount{{
		Source:      "/destination/source",
		Destination: "/destination/target",
		Access:      core.MountAccessRo,
	}}
	return core.MoveOperation{
		InPlaceState:           core.InPlaceMoveState{Kind: core.InPlaceMoveStateUnfenced},
		OperationID:            "move-1",
		SourceProfileID:        "source-profile",
		SourceTargetTemplateID: "source-target",
		Selection: core.MoveSelection{
			ClearResourceAllocation: true,
			SessionID:               "session-1",
			ProfileID:               &destinationProfile,
			TargetTemplateID:        &destinationTarget,
			AdditionalMounts:        &destinationMounts,
		},
		SourceNativeSessionID: &nativeSessionID,
		SourceAdditionalMounts: []core.AdditionalMount{{
			Source:      "/source/source",
			Destination: "/source/target",
			Access:      core.MountAccessCow,
		}},
		SourceResourceAllocation: core.SessionResourceAllocationContainer{Cpus: 2, MemoryBytes: 4096},
		ConfigurationFingerprint: "private-fingerprint",
		Queue:                    core.ResumeQueueDispositionStart,
		Phase:                    core.MovePhaseCancelled,
		CancellationRequested:    true,
		CreatedAt:                "now",
		UpdatedAt:                "now",
		Error:                    &failure,
	}
}

// controllerWithProfiles is `controller_with_profiles`: the default
// configuration with a Codex profile for each id, and an empty state.
func controllerWithProfiles(ids ...string) controller.Controller {
	config := core.DefaultConfig()
	for _, id := range ids {
		config.Profiles[id] = core.NewHarnessProfile(core.HarnessKindCodex, filepath.Join("/home/agent", id))
	}
	return controller.Controller{Config: config, State: core.NewStateState()}
}

// insertSessionFixtureS1 is `insert_session_fixture`.
func insertSessionFixtureS1(controllerArg *controller.Controller, record core.SessionRecord, owner *string) {
	id := record.ID
	ownerID := id
	if owner != nil {
		ownerID = *owner
	}
	controllerArg.State.EnvironmentOwners.Insert(id, ownerID)
	controllerArg.State.Sessions.Insert(id, record)
}

// phoneSessionS1 is `phone_session`.
func phoneSessionS1(id string, viewedThroughEventOrdinal uint64) core.SessionRecord {
	title := "Phone launch"
	return core.SessionRecord{
		Oracle:                    true,
		WorkspaceID:               core.DefaultWorkspaceID,
		ID:                        id,
		Title:                     title,
		HarnessKind:               core.HarnessKindCodex,
		LastProfile:               "codex",
		BundleID:                  "project",
		TargetTemplateID:          "podman",
		State:                     core.SessionStateProvisioning,
		SessionTitleOverride:      &title,
		CreatedAt:                 "2026-08-14T00:00:00Z",
		UpdatedAt:                 "2026-08-14T00:00:00Z",
		ViewedThroughEventOrdinal: viewedThroughEventOrdinal,
	}
}

// fixtureRuntimeSessionsS1 is `fixture_runtime_sessions`.
func fixtureRuntimeSessionsS1(operational map[string]core.SharedSnapshot[core.RelayOperationalState], materialized map[string]wiretypes.RuntimeMaterializedSession) *core.SnapshotMap[string, wiretypes.RuntimeSessionView] {
	views := core.NewSnapshotMap[string, wiretypes.RuntimeSessionView]()
	ids := map[string]struct{}{}
	for id := range operational {
		ids[id] = struct{}{}
	}
	for id := range materialized {
		ids[id] = struct{}{}
	}
	for id := range ids {
		// `ManagedSessionView::default()` has the default attention, Unknown.
		view := client.RuntimeSessionViewFromManaged(id, client.ManagedSessionView{Attention: core.SessionAttentionUnknown})
		if live, found := operational[id]; found {
			view.Operational = &live
		}
		view.Connected = view.Operational != nil
		if session, found := materialized[id]; found {
			shared := core.NewSharedSnapshot(session)
			view.Materialized = &shared
		}
		views.Insert(id, view)
	}
	return &views
}

// viewerTestViews is `PhoneSessionViews` with every view `Default::default()`.
func viewerTestViews() phoneSessionViews {
	var conversations core.SnapshotMap[string, conversationPreview]
	var sessions core.SnapshotMap[string, wiretypes.RuntimeSessionView]
	var projectSources core.SnapshotMap[string, resolvedProjectSource]
	return phoneSessionViews{
		conversations:  &conversations,
		sessions:       &sessions,
		projectSources: &projectSources,
	}
}

// viewerTestValue is `serde_json::to_value(value)`: the JSON the value serialises
// to, as an ordered `serde_json::Value`.
func viewerTestValue(t *testing.T, value any) any {
	t.Helper()
	encoded, err := core.SerdeJSON(value)
	if err != nil {
		t.Fatalf("could not serialise %T: %v", value, err)
	}
	parsed, err := jsonvalue.Parse(encoded)
	if err != nil {
		t.Fatalf("could not parse the JSON of %T: %v", value, err)
	}
	return parsed
}

// viewerTestMember is `serde_json::to_value(value)[name]`.
func viewerTestMember(t *testing.T, value any, name string) any {
	t.Helper()
	object, ok := viewerTestValue(t, value).(jsonvalue.Object)
	if !ok {
		t.Fatalf("%T does not serialise to an object", value)
	}
	member, _ := object.Get(name)
	return member
}

// viewerTestPretty is `serde_json::to_string_pretty` of a `serde_json::Value`.
func viewerTestPretty(t *testing.T, value any) string {
	t.Helper()
	compact, err := jsonvalue.Marshal(value)
	if err != nil {
		t.Fatalf("could not write the value: %v", err)
	}
	var out bytes.Buffer
	if err := json.Indent(&out, compact, "", "  "); err != nil {
		t.Fatalf("could not indent the value: %v", err)
	}
	return out.String()
}
