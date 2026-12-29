// Tests of mj-daemon/src/server_runtime/api/tests.rs for the SubagentBackend
// half of api.rs (list_targets, the startup status readers, prompt,
// live_checkpoint_published_at, refreshed_profile_choices and
// subagent_message_result), as of Rust 1087a9799.

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// apiParentRecord is `parent_record`: a running Mjolnir-delegating session of
// the `podman` target.
func apiParentRecord(id string, profile string) core.SessionRecord {
	runtime := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalPodman{})
	return core.SessionRecord{

		Subagents:   &core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir},
		WorkspaceID: core.DefaultWorkspaceID,
		ID:          id,
		Title:       "parent",
		HarnessKind: core.HarnessKindCodex,
		LastProfile: profile,
		BundleID:    "hel",

		TargetTemplateID: "podman",
		TargetRuntime:    &runtime,
		State:            core.SessionStateRunning,
		CreatedAt:        "2026-08-09T12:00:00Z",
		UpdatedAt:        "2026-08-09T12:01:00Z",
	}
}

// storeParentAndChild is `store_parent_and_child`: a parent and its child
// `childID`, so the sub-agent tools accept the child as the parent's.
func storeParentAndChild(t *testing.T, childID string) {
	t.Helper()
	storeParentAndChildIn(t, childID, core.SessionStateRunning)
}

// A child registered in `Provisioning` has the create intent of an unfinished
// start.
func storeParentAndChildIn(t *testing.T, childID string, state core.SessionState) {
	t.Helper()
	parent := apiParentRecord("parent-1", "parent")
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	child := apiParentRecord(childID, "helper")
	child.State = state
	relation := core.SubagentRecord{
		Kind:             core.SubagentKindWorker,
		ChildSessionID:   childID,
		ParentSessionID:  "parent-1",
		TaskName:         "audit deps",
		ProfileID:        "helper",
		WorkingDirectory: "",
		InitialPrompt:    "check the lockfile",
		RequestKey:       "request-" + childID,
		CreatedAt:        "2026-09-24T00:00:00Z",
		HandbackTool:     true,
	}
	if err := store.SaveSubagentSession(&child, &relation); err != nil {
		t.Fatal(err)
	}
}

// apiNoExports is `NoExports`: an export runtime with nothing in it. It
// answers the trait defaults the tests reach.
type apiNoExports struct{ ExportRuntime }

func (apiNoExports) SessionRecord(string) (core.SessionRecord, bool) {
	return core.SessionRecord{}, false
}

func (apiNoExports) StartupContext(context.Context, string) (*string, sessionruntime.StartStatus, error) {
	return nil, nil, nil
}

func (apiNoExports) StartupStatus(context.Context, string) (sessionruntime.StartStatus, error) {
	return nil, nil
}

func (apiNoExports) DismissStartupStatus(context.Context, string, *string) error { return nil }

// apiStartupExports is the part of `ParkingExports` the startup tests use:
// the startup status comes from the store, as the daemon's does.
type apiStartupExports struct{ ExportRuntime }

func (apiStartupExports) SessionRecord(string) (core.SessionRecord, bool) {
	return core.SessionRecord{}, false
}

func (apiStartupExports) StartupStatus(ctx context.Context, sessionID string) (sessionruntime.StartStatus, error) {
	return loadStartupStatus(ctx, sessionID)
}

func (apiStartupExports) StartupContext(ctx context.Context, sessionID string) (*string, sessionruntime.StartStatus, error) {
	return loadStartupContext(ctx, sessionID)
}

// apiControl is `FakeControl` for a session `sessionID` that has no actor to
// speak of: asking for any other session fails.
type apiControl struct{ sessionID string }

func (c apiControl) Session(_ context.Context, sessionID string) (client.SessionHandle, error) {
	if sessionID != c.sessionID {
		return client.SessionHandle{}, errors.New("unknown session")
	}
	return client.SessionHandle{}, nil
}

func TestLiveSyncDetailReadsPublishedStoreTime(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	backend := NewApiBackend(client.NewSessionControl(apiControl{"child-1"}), nil, apiNoExports{})
	published, err := backend.LiveCheckpointPublishedAt(t.Context(), "child-1")
	if err != nil {
		t.Fatal(err)
	}
	if published != nil {
		t.Fatalf("published before any generation: %q", *published)
	}
	if _, err := store.PublishGeneration("child-1", 1, 1, "build-test", store.MirrorManifestSHA256([]byte("{}")), false); err != nil {
		t.Fatal(err)
	}
	row, err := store.LoadPublishedGeneration("child-1")
	if err != nil || row == nil {
		t.Fatalf("published generation: %v, %v", row, err)
	}
	published, err = backend.LiveCheckpointPublishedAt(t.Context(), "child-1")
	if err != nil {
		t.Fatal(err)
	}
	if published == nil || *published != row.PublishedAt {
		t.Errorf("published at %v, want %q", published, row.PublishedAt)
	}
}

// apiRecordExports gives the backend one stored session record.
type apiRecordExports struct {
	apiNoExports
	record core.SessionRecord
}

func (e apiRecordExports) SessionRecord(sessionID string) (core.SessionRecord, bool) {
	return e.record, sessionID == e.record.ID
}

// The viewer lists each prompt as drawn and puts it back as written, so the
// answer carries both: the search matches a word a colour code splits.
func TestPromptHistoryAnswersEachPromptAsWrittenAndAsDrawn(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	record := apiParentRecord("parent-1", "parent")
	if err := store.SaveSession(&record); err != nil {
		t.Fatal(err)
	}
	written := "find the nee\x1b[31mdle\x1b[0m in \u202ecba\u202c"
	if err := store.RecordUserPrompt(record.ID, "command-1", written); err != nil {
		t.Fatal(err)
	}
	backend := NewApiBackend(client.SessionControl{}, nil, apiRecordExports{record: record})
	result, err := backend.PromptHistory(t.Context(), record.ID, "needle", "session")
	if err != nil || result.Failed {
		t.Fatalf("prompt history: %#v, %v", result, err)
	}
	encoded, err := json.Marshal(result.Value)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"entries":["find the nee\u001b[31mdle\u001b[0m in ` + "\u202ecba\u202c" + `"],"drawn":["find the needle in cba"],"truncated":false}`
	if string(encoded) != want {
		t.Fatalf("answer %s\nwant   %s", encoded, want)
	}
}

func enqueueApiPrompt(t *testing.T, group string) {
	t.Helper()
	step, err := core.SerdeJSON(store.StartupStepApiPrompt{Text: group})
	if err != nil {
		t.Fatal(err)
	}
	groupID := group
	if _, err := store.EnqueueStartupDeliveries([]store.StartupDelivery{{
		SessionID:       "child-1",
		CommandID:       group + ":prompt",
		StepJSON:        string(step),
		Phase:           "pending",
		GroupID:         &groupID,
		AcceptedOrdinal: nil,
		Error:           nil,
	}}); err != nil {
		t.Fatal(err)
	}
}

func startupStatusIs(t *testing.T, got sessionruntime.StartStatus, want sessionruntime.StartStatus) {
	t.Helper()
	if got != want {
		t.Errorf("startup status = %#v, want %#v", got, want)
	}
}

func TestStartupStatusSurvivesBackendRecreationAndKeepsAcceptanceOrdinal(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	step, err := core.SerdeJSON(store.StartupStepApiPrompt{Text: "first prompt"})
	if err != nil {
		t.Fatal(err)
	}
	group := "startup"
	if _, err := store.EnqueueStartupDeliveries([]store.StartupDelivery{{
		SessionID: "child-1",
		CommandID: "startup:prompt",
		StepJSON:  string(step),
		Phase:     "pending",
		GroupID:   &group,
	}}); err != nil {
		t.Fatal(err)
	}
	status, err := loadStartupStatus(t.Context(), "child-1")
	if err != nil {
		t.Fatal(err)
	}
	startupStatusIs(t, status, sessionruntime.StartStatusPending{})
	for _, settle := range []func() error{
		func() error { return store.SetStartupDeliveryPhase("startup:prompt", "delivering", nil) },
		func() error {
			ordinal := uint64(73)
			return store.SetStartupDeliveryAccepted("startup:prompt", &ordinal)
		},
		func() error { return store.SetStartupDeliveryPhase("startup:prompt", "done", nil) },
	} {
		if err := settle(); err != nil {
			t.Fatal(err)
		}
	}
	backend := NewApiBackend(client.NewSessionControl(apiControl{"child-1"}), nil, apiStartupExports{})
	status, err = backend.StartStatus(t.Context(), "child-1")
	if err != nil {
		t.Fatal(err)
	}
	startupStatusIs(t, status, sessionruntime.StartStatusSubmitted{TurnID: 73})
	if err := store.CancelStartupGroups("child-1", nil); err != nil {
		t.Fatal(err)
	}
	status, err = backend.StartStatus(t.Context(), "child-1")
	if err != nil {
		t.Fatal(err)
	}
	if status != nil {
		t.Errorf("startup status after cancellation = %#v, want none", status)
	}
}

func TestDismissingObservedStartupPreservesANewerFollowup(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	for _, group := range []string{"old", "new"} {
		enqueueApiPrompt(t, group)
		if group == "old" {
			if err := store.SetStartupDeliveryPhase("old:prompt", "delivering", nil); err != nil {
				t.Fatal(err)
			}
			ordinal := uint64(1)
			if err := store.SetStartupDeliveryAccepted("old:prompt", &ordinal); err != nil {
				t.Fatal(err)
			}
			if err := store.SetStartupDeliveryPhase("old:prompt", "done", nil); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := store.DismissStartupGroup("child-1", "old"); err != nil {
		t.Fatal(err)
	}
	status, err := loadStartupStatus(t.Context(), "child-1")
	if err != nil {
		t.Fatal(err)
	}
	startupStatusIs(t, status, sessionruntime.StartStatusPending{})
	next, err := store.NextStartupDelivery("child-1")
	if err != nil || next == nil {
		t.Fatalf("next startup delivery: %v, %v", next, err)
	}
	if next.CommandID != "new:prompt" {
		t.Errorf("next command = %q", next.CommandID)
	}
}

func TestPromptReportsASessionTheManagerDoesNotHold(t *testing.T) {
	backend := NewApiBackend(client.NewSessionControl(apiControl{"session-1"}), nil, apiNoExports{})
	_, err := backend.Prompt(t.Context(), "session-2", "hello")
	if err == nil {
		t.Fatal("a prompt to a session the manager does not hold succeeded")
	}
	if !strings.Contains(errorChainText(err), "session-2 is not running") {
		t.Errorf("unexpected error: %s", errorChainText(err))
	}
}

// Hard-won: 193e758af: refresh exempted the old default instead of the new one.
func TestForcedRefreshUsesTheNewDefaultForTheAllowlist(t *testing.T) {
	allowed := "allowed"
	for _, selected := range []*string{nil, &allowed} {
		var calls []*string
		choices, def, err := refreshedProfileChoices(t.Context(), selected, func(_ context.Context, model *string) (core.ProfileConfig, error) {
			calls = append(calls, clonedPointer(model))
			resolved := clonedPointer(model)
			if resolved == nil {
				fallback := "new-default"
				resolved = &fallback
			}
			models := []core.SessionConfigChoice{}
			for _, value := range []string{"old-default", "new-default", "allowed"} {
				models = append(models, core.SessionConfigChoice{Value: value, Name: value, Description: nil})
			}
			return core.ProfileConfig{Model: resolved, Models: models, Efforts: []core.SessionConfigChoice{}, ObservedAt: 0}, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(calls) == 0 || calls[0] != nil {
			t.Errorf("the first discovery names a model: %v", calls)
		}
		want := "new-default"
		if selected != nil {
			want = *selected
		}
		if choices.Model == nil || *choices.Model != want {
			t.Errorf("choices.model = %v, want %q", choices.Model, want)
		}
		choices.Model = def
		choices = choices.RestrictedTo(&core.ModelOffer{Models: []string{"allowed"}})
		var values []string
		for _, choice := range choices.Models {
			values = append(values, choice.Value)
		}
		if strings.Join(values, ",") != "new-default,allowed" {
			t.Errorf("restricted models = %v", values)
		}
	}
}

// listingBackend is `run_listing`'s backend: `ListingExports` over a
// projection.
type listingExports struct {
	ExportRuntime
	projection wiretypes.RuntimeProjection
}

func (e listingExports) SessionRecord(id string) (core.SessionRecord, bool) {
	record, found := e.projection.Records.Get(id)
	return record, found
}

// The trait defaults a listing reads: a child is neither parking nor in a
// review nor closing, and no startup is pending.
func (e listingExports) ChildParkSnapshot(id string) (core.SessionRecord, core.ChildLife, bool, bool) {
	record, found := e.SessionRecord(id)
	if !found {
		return core.SessionRecord{}, 0, false, false
	}
	record, life := childParkView(record, false, false)
	return record, life, false, true
}

func (listingExports) ChildReview(context.Context, string) childReview { return childReviewClosed }

func (listingExports) InProgressCloseKind(string) (core.CloseKind, bool) { return "", false }

func (listingExports) CloseIsRequested(string) bool { return false }

func (listingExports) StartupStatus(context.Context, string) (sessionruntime.StartStatus, error) {
	return nil, nil
}

func (e listingExports) RuntimeProjection() (wiretypes.RuntimeProjection, bool, error) {
	return e.projection, true, nil
}

func runListing(t *testing.T, projection wiretypes.RuntimeProjection, action core.SubagentToolAction) core.SubagentToolResult {
	t.Helper()
	// The Rust fixture gives the parent a connected view with an empty queue;
	// here the parent has no actor, and the listing reads the mailbox alone.
	backend := NewApiBackend(client.NewSessionControl(noActorBackend{}), nil, listingExports{projection: projection})
	return backend.executeSubagentToolPrepared(t.Context(), "parent-1", core.SubagentToolRequest{
		RequestID:            "list",
		CreatedAtMs:          0,
		OriginatingCommandID: nil,
		Action:               action,
	}, nil, nil, core.PeerEvidenceFromMailbox(false), nil)
}

func TestListTargetsJoinsEnabledTargetsToTheDaemonHostAndAdmissionBudgets(t *testing.T) {
	size := func(cpus uint64, gib uint64) core.HostContainerSize {
		return core.HostContainerSize{Cpus: cpus, MemoryBytes: gib << 30}
	}
	var projection wiretypes.RuntimeProjection
	config := core.DefaultConfig()
	nitro, err := core.UnmarshalTargetTemplateJSON([]byte(`{"kind":"ssh-nitro","host":"ec2-host","user":"ec2-user","cpus":"16","memory":"32g"}`))
	if err != nil {
		t.Fatal(err)
	}
	config.Targets["nitro"] = nitro
	builder, err := core.NewMachineID("builder")
	if err != nil {
		t.Fatal(err)
	}
	machine, err := core.UnmarshalMachineJSON([]byte(`{"kind":"ssh","host":"ec2-host","user":"ec2-user"}`))
	if err != nil {
		t.Fatal(err)
	}
	config.Machines[builder] = machine
	config.Targets["bare"] = core.TargetTemplateLocalBare{}
	config.Targets["disabled"] = core.TargetTemplateLocalBare{}
	config.DisabledTargets["disabled"] = struct{}{}
	projection.Metadata.Config = core.NewSharedSnapshot(config)
	parent := apiParentRecord("parent-1", "parent")
	parent.TargetTemplateID = "nitro"
	projection.Records.Insert(parent.ID, parent)
	denied := runListing(t, projection, core.SubagentToolActionListTargets{})
	if !denied.IsError || !strings.Contains(denied.Message, "requires orchestrators enabled") {
		t.Fatalf("a parent without orchestrators was answered: %+v", denied)
	}

	if parent.Subagents == nil || parent.Subagents.Mode != core.SubagentPolicyMjolnir {
		t.Fatal("fixture requires Mjolnir delegation")
	}
	policy := *parent.Subagents
	policy.Orchestrators = true
	parent.Subagents = &policy
	projection.Records.Insert(parent.ID, parent)
	parked := apiParentRecord("parked", "helper")
	parked.TargetTemplateID = "nitro"
	parked.State = core.SessionStateParked
	projection.Records.Insert(parked.ID, parked)
	sampledAt := core.EpochSeconds() - 14
	cpuPercent, cpuMax := uint8(38), uint8(74)
	cpuAverage := 31.5
	hostCapacities := []wiretypes.RuntimeHostCapacity{{
		Reading: core.HostCapacityRow{
			StorageWarning:        nil,
			ID:                    "host",
			Host:                  "builder",
			TargetIDs:             []string{"nitro"},
			Kind:                  core.DeploymentCapacityKindHost,
			FleetInstances:        nil,
			HasReading:            true,
			CPUPercent:            &cpuPercent,
			EC2InstanceType:       apiTextPtr("c8id.16xlarge"),
			PhysicalMemory:        &core.HostMemoryUsage{UsedBytes: 40 << 30, TotalBytes: 128 << 30},
			MemoryUsedBytes:       32 << 30,
			MemoryTotalBytes:      96 << 30,
			LogicalCores:          64,
			Filesystems:           nil,
			SampledAtEpochSeconds: &sampledAt,
			ProbeError:            apiTextPtr("probe timed out"),
			OnDemand:              false,
		},
		Refreshing:     false,
		DiskTotalBytes: nil,
		Last1h: &core.CapacityWindowSummary{
			WindowSeconds:      301,
			SampleCount:        11,
			CPUPercentAvg:      &cpuAverage,
			CPUPercentMax:      &cpuMax,
			MemoryUsedBytesAvg: 39 << 30,
			MemoryUsedBytesMax: 51 << 30,
		},
	}}
	projection.Metadata.HostCapacities = core.NewSharedSnapshot(hostCapacities)
	projection.Metadata.ContainerCapacities = core.NewSharedSnapshot(map[string]wiretypes.RuntimeContainerCapacity{
		"host": {
			TargetIDs: []string{"nitro"},
			Capacity: core.HostContainerCapacity{
				Total:     size(64, 96),
				Reserved:  size(0, 0),
				Committed: size(16, 32),
				Remaining: size(48, 64),
				Complete:  true,
			},
		},
	})
	// The parent's bundle (`hel`, from apiParentRecord) configures a size,
	// and the host holds a stale remembered row. The bundle size governs.
	bundleCPUs, bundleMemory := "20", "40g"
	config.Bundles["hel"] = core.ProjectBundle{
		PrimaryRepo:  "app",
		Repositories: []core.ProjectRepository{{ID: "app", Destination: "app"}},
		CPUs:         &bundleCPUs,
		Memory:       &bundleMemory,
	}
	projection.Metadata.Config = core.NewSharedSnapshot(config)
	projection.Metadata.ContainerSizes.Insert("ec2-host", size(6, 64))
	response := runListing(t, projection, core.SubagentToolActionListTargets{})
	if response.IsError {
		t.Fatal(response.Message)
	}
	parsed, err := jsonvalue.Parse([]byte(response.Message))
	if err != nil {
		t.Fatal(err)
	}
	object, ok := parsed.(jsonvalue.Object)
	if !ok {
		t.Fatalf("the listing is not an object: %s", response.Message)
	}
	listed, _ := object.Get("targets")
	targets, ok := listed.([]any)
	if !ok {
		t.Fatalf("the listing has no targets: %s", response.Message)
	}
	find := func(id string) (jsonvalue.Object, bool) {
		for _, entry := range targets {
			target, ok := entry.(jsonvalue.Object)
			if !ok {
				continue
			}
			if value, _ := target.Get("target_id"); value == id {
				return target, true
			}
		}
		return nil, false
	}
	target, found := find("nitro")
	if !found {
		t.Fatal("nitro is not listed")
	}
	bare, found := find("bare")
	if !found {
		t.Fatal("bare is not listed")
	}
	if _, listedDisabled := find("disabled"); listedDisabled {
		t.Error("a disabled target is listed")
	}
	if value, _ := bare.Get("is_current_target"); value != false {
		t.Errorf("bare is_current_target = %v", value)
	}
	if value, _ := bare.Get("default_container_size"); value != nil {
		t.Errorf("bare default_container_size = %v", value)
	}
	if value, _ := bare.Get("default_container_size_source"); value != nil {
		t.Errorf("bare default_container_size_source = %v", value)
	}
	usage, _ := target.Get("usage")
	recent, _ := usage.(jsonvalue.Object).Get("recent")
	ageValue, _ := recent.(jsonvalue.Object).Get("sampled_age_seconds")
	age, ok := ageValue.(int64)
	if !ok {
		t.Fatalf("sampled_age_seconds = %#v", ageValue)
	}
	if age < 14 {
		t.Errorf("sampled age = %d, want at least 14", age)
	}
	// The whole entry, as the Rust test writes it.
	want := jsonvalue.Object{
		{Key: "target_id", Value: "nitro"},
		{Key: "kind", Value: "ssh-nitro"},
		{Key: "permissions", Value: "yolo"},
		{Key: "is_current_target", Value: true},
		{Key: "host", Value: jsonvalue.Object{
			{Key: "machine_id", Value: "builder"},
			{Key: "ec2_instance_type", Value: "c8id.16xlarge"},
			{Key: "total_cpus", Value: int64(64)},
			{Key: "total_memory_gib", Value: 128.0},
		}},
		{Key: "default_container_size", Value: jsonvalue.Object{
			{Key: "cpus", Value: int64(20)},
			{Key: "memory_gib", Value: 40.0},
		}},
		{Key: "default_container_size_source", Value: "bundle"},
		{Key: "active_sessions", Value: int64(2)},
		{Key: "capacity", Value: jsonvalue.Object{
			{Key: "committed_cpus", Value: int64(16)},
			{Key: "remaining_cpus", Value: int64(48)},
			{Key: "committed_memory_gib", Value: 32.0},
			{Key: "remaining_memory_gib", Value: 64.0},
		}},
		{Key: "usage", Value: jsonvalue.Object{
			{Key: "recent", Value: jsonvalue.Object{
				{Key: "sampled_age_seconds", Value: age},
				{Key: "cpu_percent", Value: int64(38)},
				{Key: "memory_used_gib", Value: 40.0},
				{Key: "memory_total_gib", Value: 128.0},
			}},
			{Key: "last_1h", Value: jsonvalue.Object{
				{Key: "window_seconds", Value: int64(301)},
				{Key: "sample_count", Value: int64(11)},
				{Key: "cpu_percent_avg", Value: 31.5},
				{Key: "cpu_percent_max", Value: int64(74)},
				{Key: "memory_used_gib_avg", Value: 39.0},
				{Key: "memory_used_gib_max", Value: 51.0},
			}},
			{Key: "probe_error", Value: "probe timed out"},
		}},
	}
	if !jsonvalue.Equal(target, want) {
		got, _ := jsonvalue.Marshal(target)
		expected, _ := jsonvalue.Marshal(want)
		t.Errorf("nitro entry\n got: %s\nwant: %s", got, expected)
	}

	// Without a bundle size, the target's configured size governs, still
	// over the stale remembered row.
	config.Bundles["hel"] = core.ProjectBundle{
		PrimaryRepo:  "app",
		Repositories: []core.ProjectRepository{{ID: "app", Destination: "app"}},
	}
	projection.Metadata.Config = core.NewSharedSnapshot(config)
	response = runListing(t, projection, core.SubagentToolActionListTargets{})
	if response.IsError {
		t.Fatal(response.Message)
	}
	parsed, err = jsonvalue.Parse([]byte(response.Message))
	if err != nil {
		t.Fatal(err)
	}
	object, _ = parsed.(jsonvalue.Object)
	listed, _ = object.Get("targets")
	targets, _ = listed.([]any)
	target, found = find("nitro")
	if !found {
		t.Fatal("nitro is not listed without a bundle size")
	}
	if value, _ := target.Get("default_container_size_source"); value != "target" {
		t.Errorf("nitro default_container_size_source = %v, want target", value)
	}
	sized, _ := target.Get("default_container_size")
	sizedObject, _ := sized.(jsonvalue.Object)
	if value, _ := sizedObject.Get("cpus"); value != int64(16) {
		t.Errorf("nitro default cpus = %v, want 16 (the target's configured size)", value)
	}
	if value, _ := sizedObject.Get("memory_gib"); value != 32.0 {
		t.Errorf("nitro default memory_gib = %v, want 32 (the target's configured size)", value)
	}
}

// receiptKey is the event key a mailbox delivery of the request has.
const receiptKey = "subagent-message-before-attachment"

// The durable receipt `subagent_message_result` reads, through every state the
// delivery of one message can be in. (The Rust test that holds these steps,
// send_to_registered_child_before_attachment_queues_mailbox_without_a_turn,
// first queues the message through the sub-agent input path; the steps here
// are its second half, on a mailbox event queued directly.)
func TestSubagentMessageResultReadsTheMailboxReceiptInEveryOrder(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	event := core.MailboxEvent{
		Key:         receiptKey,
		Source:      "parent",
		Wake:        false,
		CreatedAtMs: 1,
		Body:        core.MailboxEventBodyParentMessage{Text: "queued during startup"},
	}
	encoded, err := core.SerdeJSON(event)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.EnqueueMailboxEvent(event.Key, "child-1", string(encoded), false, false); err != nil {
		t.Fatal(err)
	}
	response := server.SessionMessageResponse{
		SessionID:       "child-1",
		Via:             "mailbox",
		Note:            nil,
		MailboxDelivery: nil,
		TurnID:          nil,
		ManagedChild:    true,
	}
	resultOf := func() (jsonvalue.Object, error) {
		value, err := subagentMessageResult(t.Context(), response, "before-attachment")
		if err != nil {
			return nil, err
		}
		object, ok := value.(jsonvalue.Object)
		if !ok {
			t.Fatalf("the result is not an object: %#v", value)
		}
		return object, nil
	}
	member := func(object jsonvalue.Object, key string) any {
		value, _ := object.Get(key)
		return value
	}
	queued, err := resultOf()
	if err != nil {
		t.Fatal(err)
	}
	if member(queued, "status") != "queued" || member(queued, "event_key") != receiptKey {
		t.Fatalf("queued = %v", queued)
	}
	began, err := store.BeginMailboxAttempt(receiptKey, "delivery-command", "test-attempt")
	if err != nil || !began {
		t.Fatalf("begin attempt: %v, %v", began, err)
	}
	inFlight, err := resultOf()
	if err != nil {
		t.Fatal(err)
	}
	if member(inFlight, "status") != "queued" {
		t.Errorf("in flight = %v", inFlight)
	}
	if err := store.MarkMailboxEventFailed(receiptKey, "recipient unavailable"); err != nil {
		t.Fatal(err)
	}
	uncertain, err := resultOf()
	if err != nil {
		t.Fatal(err)
	}
	if member(uncertain, "status") != "uncertain" {
		t.Errorf("uncertain = %v", uncertain)
	}
	if note, _ := member(uncertain, "note").(string); !strings.Contains(note, "recipient unavailable") {
		t.Errorf("uncertain note = %q", note)
	}
	if err := store.MarkMailboxEventAcceptedForAttempt(receiptKey, "delivery-command", 9, "test-attempt"); err != nil {
		t.Fatal(err)
	}
	accepted, err := resultOf()
	if err != nil {
		t.Fatal(err)
	}
	if member(accepted, "status") != "accepted" || member(accepted, "event_key") != member(queued, "event_key") {
		t.Errorf("accepted = %v", accepted)
	}
	connection, err := store.OpenConnection(store.DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	if _, err := connection.Exec("INSERT INTO mailbox_delivery_state(session_id,event_key,updated_at_ms,discarded_reason) VALUES ('child-1',?1,1,?2)", receiptKey, store.MailboxClearedReason); err != nil {
		t.Fatal(err)
	}
	if _, err := resultOf(); err == nil || !strings.Contains(err.Error(), "message was discarded by /clear") {
		t.Errorf("a cleared message: %v", err)
	}
}

func apiTextPtr(text string) *string { return &text }

func (e listingExports) HoldChildSettlement(ctx context.Context, id string) (childReview, func()) {
	return e.ChildReview(ctx, id), func() {}
}
