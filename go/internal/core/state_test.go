// Port of mj-core/src/state/tests.rs.

package core

import (
	"encoding/json"
	"maps"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"unicode"

	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

func stateStr(text string) *string { return &text }

func stateU64(value uint64) *uint64 { return &value }

func TestTargetEnvironmentReferencesUseTargetKeyRules(t *testing.T) {
	for _, tc := range []struct {
		name string
		os   SshHostOs
		want map[string]string
	}{
		{"Windows", SshHostOsWindows, map[string]string{"PATH": "referenced"}},
		{"POSIX", SshHostOsPosix, map[string]string{"Path": "literal", "PATH": "referenced"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			settings := TargetRuntimeSettings{
				Connection:            TargetConnectionSsh{SSH: SshConnection{Os: tc.os}},
				Environment:           map[string]string{"Path": "literal"},
				EnvironmentReferences: map[string]EnvironmentValue{"PATH": EnvironmentValueLiteral{Value: "referenced"}},
			}
			got, err := settings.LaunchEnvironment()
			if err != nil || !maps.Equal(got, tc.want) {
				t.Fatalf("environment = %v, error = %v; want %v", got, err, tc.want)
			}
		})
	}
}

// Hard-won: e569a20c5: unanswered input must follow the latest outcome and user response.
func TestUnansweredInputOutcomeTracksAnswersAndCurrentCompletion(t *testing.T) {
	session := MaterializedSessionEmpty("input")
	session.LastTurnOutcome = &MaterializedTurnOutcome{
		CommandID:        "turn",
		CompletedOrdinal: 10,
		CompletedAtMs:    10,
		Outcome:          TurnOutcomeKindCompleted{StopReason: "AwaitingInput"},
	}
	if session.UnansweredInputOutcome(nil, nil) == nil {
		t.Fatal("awaiting input is not unanswered")
	}
	assessment := TurnAssessmentPending("turn", 10, 10, CompletionEvidence{StopReason: "EndTurn"})
	assessment.Status = StatusAssessed
	await := AssessmentActionAwaitInput
	assessment.Action = &await
	session.LastTurnOutcome.Outcome = TurnOutcomeKindCompleted{StopReason: "EndTurn"}
	if session.UnansweredInputOutcome(&assessment, nil) == nil {
		t.Fatal("assessed await input is not unanswered")
	}
	assessment.CompletedOrdinal = 9
	if session.UnansweredInputOutcome(&assessment, nil) != nil {
		t.Fatal("a stale assessment still asks")
	}
	assessment.CompletedOrdinal = 10
	session.Transcript = append(session.Transcript, stateUserItem(11, ""))
	if session.UnansweredInputOutcome(&assessment, nil) != nil {
		t.Fatal("a later user item did not answer")
	}
	var watermark *uint64
	if position, ok := session.LatestUserPosition(); ok {
		watermark = &position
	}
	session.Transcript = nil
	if session.UnansweredInputOutcome(&assessment, watermark) != nil {
		t.Fatal("the published user position did not answer")
	}
	session.QueuedPrompts = append(session.QueuedPrompts, MaterializedQueuedPrompt{
		CommandID:  "queued",
		Kind:       QueuedCommandKindPrompt{},
		Content:    []any{},
		QueuedAtMs: 11,
	})
	if session.UnansweredInputOutcome(&assessment, nil) != nil {
		t.Fatal("a queued prompt did not answer")
	}
	session.QueuedPrompts = nil
	session.ActiveTurn = &MaterializedTurn{CommandID: "active", TurnStartPosition: 11, StartedAtMs: 11}
	if session.UnansweredInputOutcome(&assessment, nil) != nil {
		t.Fatal("an active turn did not answer")
	}
}

func TestSessionBuildCacheDefaultsOptionalLegacyFields(t *testing.T) {
	var cache SessionBuildCache
	if err := json.Unmarshal([]byte(`{"host": "local", "directory": "/srv/mbx-cache"}`), &cache); err != nil {
		t.Fatal(err)
	}
	if cache.Directory != "/srv/mbx-cache" || cache.MaxSize != nil || cache.TargetRoot != nil {
		t.Fatalf("cache = %+v", cache)
	}
}

func stateUserItem(position uint64, text string) *TranscriptItem {
	content, _ := json.Marshal(map[string]string{"type": "text", "text": text})
	return &TranscriptItem{
		StableID:        "user:" + itoa(position),
		Position:        position,
		CreatedAtMs:     1_000,
		LastChangedAtMs: 1_000,
		Body:            TranscriptBodyUser{Content: []json.RawMessage{content}},
	}
}

func stateAgentItem(position uint64) *TranscriptItem {
	return &TranscriptItem{
		StableID:                  "agent:" + itoa(position),
		Position:                  position,
		LatestContentEventOrdinal: stateU64(position),
		CreatedAtMs:               1_000,
		LastChangedAtMs:           1_000,
		Body: TranscriptBodyAgent{
			Chunks: []json.RawMessage{json.RawMessage(`{"content":{"type":"text","text":"working"},"messageId":"answer"}`)},
		},
	}
}

func itoa(value uint64) string {
	encoded, _ := json.Marshal(value)
	return string(encoded)
}

func stateTurns(count uint64, text string) []*TranscriptItem {
	var items []*TranscriptItem
	for position := uint64(1); position <= count; position++ {
		if position%100 == 1 {
			items = append(items, stateUserItem(position, text))
		} else {
			items = append(items, stateAgentItem(position))
		}
	}
	return items
}

func TestProjectionWindowKeepsWholeTurnsAndUnsettledContent(t *testing.T) {
	session := MaterializedSessionEmpty("windowed")
	session.Transcript = stateTurns(2500, "original request")
	window := ProjectionWindowOf(&session)
	window.Trim(&session, 1024)
	if session.Transcript[0].Position != 1401 {
		t.Fatalf("first retained = %d", session.Transcript[0].Position)
	}
	if window.OmittedItems != 1400 {
		t.Fatalf("omitted = %d", window.OmittedItems)
	}
	if window.LatestTurnStartPosition == nil || *window.LatestTurnStartPosition != 2401 {
		t.Fatalf("latest turn start = %v", window.LatestTurnStartPosition)
	}
	if window.ProvisionalTitle == nil || *window.ProvisionalTitle != "original request" {
		t.Fatalf("provisional title = %v", window.ProvisionalTitle)
	}
	retained := append([]*TranscriptItem{}, session.Transcript...)
	window.Trim(&session, 1024)
	if len(session.Transcript) != len(retained) || session.Transcript[0] != retained[0] {
		t.Fatal("a second trim changed the window")
	}
	if window.OmittedItems != 1400 {
		t.Fatalf("omitted = %d", window.OmittedItems)
	}

	longTurn := MaterializedSessionEmpty("long-turn")
	longTurn.Transcript = append(longTurn.Transcript, stateUserItem(1, "large turn"))
	for position := uint64(2); position <= 2500; position++ {
		longTurn.Transcript = append(longTurn.Transcript, stateAgentItem(position))
	}
	longWindow := ProjectionWindowOf(&longTurn)
	longWindow.Trim(&longTurn, 1024)
	if len(longTurn.Transcript) != 2500 {
		t.Fatalf("never cut an active turn in half: %d", len(longTurn.Transcript))
	}

	pending := MaterializedSessionEmpty("pending")
	pending.Transcript = stateTurns(2500, "request")
	streaming := *pending.Transcript[1]
	body := streaming.Body.(TranscriptBodyAgent)
	body.Streaming = true
	streaming.Body = body
	pending.Transcript[1] = &streaming
	pendingWindow := ProjectionWindowOf(&pending)
	pendingWindow.Trim(&pending, 1024)
	if len(pending.Transcript) != 1200 {
		t.Fatalf("late streaming data keeps its original turn: %d", len(pending.Transcript))
	}
}

func stateSnapshot(session MaterializedSession, window ProjectionWindow) ManagedSessionSnapshot {
	// The Rust test decodes an idle operational state here; neither
	// assertion reads it.
	return ManagedSessionSnapshot{Materialized: session, Window: window}
}

// A polled projection carries only the end of the transcript. The title
// comes from the first user message and the completed turn from the last
// one, so both have to survive the head being outside the window.
func TestAWindowedProjectionAnswersTheSameTitleAndTurnAsAWholeOne(t *testing.T) {
	whole := MaterializedSessionEmpty("session-1")
	whole.Transcript = []*TranscriptItem{
		stateUserItem(1, "build the relay"),
		stateAgentItem(2),
		stateAgentItem(3),
		stateUserItem(4, "now test it"),
		stateAgentItem(5),
	}
	complete := stateSnapshot(whole, ProjectionWindowOf(&whole))

	// The same session, loaded as a two-item window: the head is gone and so
	// is the last user message.
	windowedSession := whole
	windowedSession.Transcript = whole.Transcript[3:]
	windowed := stateSnapshot(windowedSession, ProjectionWindowOf(&whole))
	windowed.Window.OmittedItems = 3

	title, ok := complete.ResolvedTitle()
	if !ok || title != "build the relay" {
		t.Fatalf("title = %q", title)
	}
	if other, otherOK := windowed.ResolvedTitle(); other != title || otherOK != ok {
		t.Fatalf("windowed title = %q", other)
	}
	turn, ok := complete.LatestCompletedTurnOrdinal()
	if !ok || turn != 4 {
		t.Fatalf("turn = %d", turn)
	}
	if other, otherOK := windowed.LatestCompletedTurnOrdinal(); other != turn || otherOK != ok {
		t.Fatalf("windowed turn = %d", other)
	}
}

// A session still working has not completed a turn, whatever its
// transcript says.
func TestARunningSessionReportsNoCompletedTurn(t *testing.T) {
	session := MaterializedSessionEmpty("session-1")
	session.Transcript = []*TranscriptItem{stateUserItem(1, "build it")}
	session.Execution = MaterializedExecutionStateRunning{StartedAtMs: 1}
	window := ProjectionWindowOf(&session)
	snapshot := stateSnapshot(session, window)
	if _, ok := snapshot.LatestCompletedTurnOrdinal(); ok {
		t.Fatal("a running session reported a completed turn")
	}
}

func stateSampleState() StateState {
	session := SessionRecord{
		WorkspaceID:      DefaultWorkspaceID,
		ID:               "0123456789abcdef",
		Title:            "Build Hel",
		HarnessKind:      HarnessKindCodex,
		LastProfile:      "codex-1",
		BundleID:         "hel",
		TargetTemplateID: "podman",
		AdditionalMounts: []AdditionalMount{{
			Source:      "/home/test/cache",
			Destination: "/mnt/cache",
			Access:      MountAccessCow,
		}},
		State: SessionStateRunning,
		Target: TargetLocatorLocalPodman{
			ContainerID:      "afb67d",
			WorkspaceStorage: PodmanWorkspaceLocatorContainerLayer{},
		},
		NativeSessionID: stateStr("native-1"),
		ACPSessionTitle: stateStr("Build Hel"),
		CreatedAt:       "2026-08-09T12:00:00Z",
		UpdatedAt:       "2026-08-09T12:01:00Z",
		Checkpoint: &CheckpointMetadata{
			ArchivePath:   "sessions/0123456789abcdef.hel.zip",
			Sha256:        strings.Repeat("a", 64),
			CreatedAt:     "2026-08-09T12:01:00Z",
			EventFrontier: 42,
		},
	}
	state := NewStateState()
	state.EnvironmentOwners.Insert(session.ID, session.ID)
	state.Sessions.Insert(session.ID, session)
	state.MountHistory.Insert("local", []string{"/home/test/cache"})
	return state
}

func stateSampleSession() SessionRecord {
	state := stateSampleState()
	session, ok := state.Sessions.Remove("0123456789abcdef")
	if !ok {
		panic("sample session")
	}
	return session
}

func stateSampleConfig() Config {
	// Rust's sample_config takes Default::default() for every section it
	// does not name; DefaultConfig supplies those defaults here.
	config := DefaultConfig()
	config.Profiles = map[string]HarnessProfile{
		"codex-1": NewHarnessProfile(HarnessKindCodex, "/home/test/.codex"),
	}
	config.Bundles = map[string]ProjectBundle{
		"hel": {
			PrimaryRepo: "hel",
			Repositories: []ProjectRepository{{
				ID:          "hel",
				Github:      stateStr("BrokkAi/hel"),
				Destination: "hel",
			}},
		},
	}
	config.Targets = map[string]TargetTemplate{
		"podman": TargetTemplateLocalPodman{ContainerTemplate: ContainerTemplate{
			Image:            "ubuntu:24.04",
			PullPolicy:       ImagePullPolicyAuto,
			Environment:      NewEnvironment(),
			WorkspaceStorage: PodmanWorkspaceStoragePodmanVolume{},
		}},
	}
	return config
}

// The directories a session's agent opens follow the environment the session
// has, not a target definition edited or removed since: a live Nitro sandbox
// opens none and a live container keeps its own.
func TestAttachedDirectoriesFollowTheSessionsEnvironment(t *testing.T) {
	mounts := []AdditionalMount{{Source: "/saved", Destination: "/saved", Access: MountAccessRo}}
	nitro := TargetTemplateSshNitro{SSH: SshConnection{Host: "nitro"}}
	podman := TargetTemplateLocalPodman{ContainerTemplate: ContainerTemplate{Image: "test"}}
	configWith := func(target TargetTemplate) *Config {
		config := DefaultConfig()
		config.Targets = map[string]TargetTemplate{}
		if target != nil {
			config.Targets["target"] = target
		}
		return &config
	}
	live := func(locator TargetLocator, template TargetTemplate) SessionRecord {
		settings := TargetRuntimeSettingsFromTemplate(template)
		settings.ContainerSettings = &ContainerSettings{AdditionalMounts: mounts}
		return SessionRecord{TargetTemplateID: "target", Target: locator, TargetRuntime: &settings, AdditionalMounts: mounts}
	}
	sandbox := TargetLocatorSshNitro{Host: "nitro", ContainerID: "sandbox"}
	container := TargetLocatorLocalPodman{ContainerID: "container", WorkspaceStorage: PodmanWorkspaceLocatorContainerLayer{}}
	recorded := func(template TargetTemplate) SessionRecord { return live(nil, template) }
	for _, tc := range []struct {
		name    string
		session SessionRecord
		config  *Config
		opens   bool
	}{
		{"live Nitro", live(sandbox, nitro), configWith(nitro), false},
		{"live Nitro whose target was removed", live(sandbox, nitro), configWith(nil), false},
		{"live Nitro whose target is now Podman", live(sandbox, nitro), configWith(podman), false},
		{"live Nitro without a configuration", live(sandbox, nitro), nil, false},
		{"live container", live(container, podman), configWith(podman), true},
		{"live container whose target is now Nitro", live(container, podman), configWith(nitro), true},
		{"recorded Nitro access whose target is now Podman", recorded(nitro), configWith(podman), false},
		{"recorded container access whose target is now Nitro", recorded(podman), configWith(nitro), true},
		{"saved directories for a configured Nitro target", SessionRecord{TargetTemplateID: "target", AdditionalMounts: mounts}, configWith(nitro), false},
		{"saved directories for a configured container target", SessionRecord{TargetTemplateID: "target", AdditionalMounts: mounts}, configWith(podman), true},
		{"saved directories without a configuration", SessionRecord{TargetTemplateID: "target", AdditionalMounts: mounts}, nil, true},
	} {
		got := tc.session.AttachedDirectories(tc.config)
		if opens := len(got) != 0; opens != tc.opens {
			t.Errorf("%s: opens %v, want opens %v", tc.name, got, tc.opens)
		}
	}
}

func matchesCapacityHost(hostID string) func(ContainerPlacement) bool {
	return func(placement ContainerPlacement) bool { return placement.HostID == hostID }
}

func TestContainerCapacityCountsOwnersAndProvisioningButNotBorrowedChildren(t *testing.T) {
	state := stateSampleState()
	parent := *state.Sessions.Index("0123456789abcdef")
	parent.ResourceAllocation = SessionResourceAllocationContainer{Cpus: 4, MemoryBytes: 8 << 30}

	var runtime TargetRuntimeSettings
	if parent.TargetRuntime != nil {
		runtime = *parent.TargetRuntime
	} else {
		runtime = TargetRuntimeSettingsFromTemplate(stateSampleConfig().Targets["podman"])
	}
	requested := ContainerSettingsRequested(&parent)
	runtime.ContainerSettings = &requested
	parent.TargetRuntime = &runtime
	parent.ResourceAllocation = SessionResourceAllocationContainer{Cpus: 8, MemoryBytes: 16 << 30}
	child := parent
	child.ID = "fedcba9876543210"
	child.Target = TargetLocatorLocalPodman{
		BorrowedFrom:     stateStr(parent.ID),
		ContainerID:      "afb67d",
		WorkspaceStorage: PodmanWorkspaceLocatorContainerLayer{},
	}

	provisioning := parent
	provisioning.ID = "0011223344556677"
	provisioning.State = SessionStateProvisioning
	provisioning.Target = nil
	provisioning.ResourceAllocation = SessionResourceAllocationContainer{Cpus: 2, MemoryBytes: 4 << 30}
	// A removed locator during upgrade recovery does not erase its applied snapshot.
	if got, want := AppliedContainerSettingsOf(&provisioning).ResourceAllocation,
		parent.TargetRuntime.ContainerSettings.ResourceAllocation; got != want {
		t.Fatalf("applied allocation = %#v, want %#v", got, want)
	}

	// Only a session recorded on a bare target has no settings applied. One
	// without a snapshot is an older container, or borrows one.
	unrecorded := parent
	unrecorded.TargetRuntime = nil
	borrowed := child
	borrowed.TargetRuntime = nil
	for _, session := range []*SessionRecord{&unrecorded, &borrowed} {
		if got := AppliedContainerSettingsOf(session).ResourceAllocation; got != session.ResourceAllocation {
			t.Fatalf("applied allocation without a snapshot = %#v", got)
		}
	}
	for _, bare := range []TargetLocator{TargetLocatorLocalBare{}, TargetLocatorSshBare{}, TargetLocatorSshHostBare{}} {
		session := parent
		session.Target = bare
		session.AdditionalMounts = []AdditionalMount{{Source: "/saved", Destination: "/saved", Access: MountAccessRo}}
		if got := AppliedContainerSettingsOf(&session); got.ResourceAllocation != nil || len(got.AdditionalMounts) != 0 {
			t.Fatalf("%T runs with %#v", bare, got)
		}
	}

	total := HostContainerSize{Cpus: 10, MemoryBytes: 20 << 30}
	sessions := []*SessionRecord{&parent, &child, &provisioning}
	capacity := ComputeHostContainerCapacity(total, false, HostContainerCharges(matchesCapacityHost(LocalCapacityHostID), []string{"podman"}, nil, sessions, nil))
	// A boot-time pool is already net of the host's own needs: the same
	// commitments, from Nitro sandboxes, leave exactly the reserve more.
	var sandboxes []*SessionRecord
	for _, session := range sessions {
		sandbox := *session
		settings := TargetRuntimeSettingsFromTemplate(TargetTemplateSshNitro{SSH: SshConnection{Host: "nitro"}})
		settings.ContainerSettings = session.TargetRuntime.ContainerSettings
		sandbox.TargetRuntime = &settings
		if local, created := session.Target.(TargetLocatorLocalPodman); created {
			sandbox.Target = TargetLocatorSshNitro{Host: "nitro", ContainerID: local.ContainerID, BorrowedFrom: local.BorrowedFrom}
		}
		sandboxes = append(sandboxes, &sandbox)
	}
	pool := ComputeHostContainerCapacity(total, true, HostContainerCharges(matchesCapacityHost(SSHCapacityHostID("nitro")), nil, nil, sandboxes, nil))
	if pool.Reserved.MemoryBytes != 0 {
		t.Fatalf("pool reserve = %d", pool.Reserved.MemoryBytes)
	}
	if pool.Remaining.MemoryBytes != capacity.Remaining.MemoryBytes+capacity.Reserved.MemoryBytes {
		t.Fatalf("pool remaining = %d", pool.Remaining.MemoryBytes)
	}
	if capacity.Committed != (HostContainerSize{Cpus: 6, MemoryBytes: 12 << 30}) {
		t.Fatalf("committed = %+v", capacity.Committed)
	}
	if capacity.Reserved != (HostContainerSize{Cpus: 0, MemoryBytes: 4 << 30}) {
		t.Fatalf("reserved = %+v", capacity.Reserved)
	}
	if capacity.Remaining != (HostContainerSize{Cpus: 4, MemoryBytes: 4 << 30}) {
		t.Fatalf("remaining = %+v", capacity.Remaining)
	}
	if !capacity.Complete {
		t.Fatal("capacity incomplete")
	}
	cpuOvercommit := SessionResourceAllocationContainer{Cpus: 8, MemoryBytes: 4 << 30}
	if capacity.Refuses(cpuOvercommit, true) {
		t.Fatal("CPU overcommit refused")
	}
	if warning, ok := capacity.OvercommitWarning(cpuOvercommit); ok {
		t.Fatalf("CPU overcommit warned: %s", warning)
	}
	ramOvercommit := SessionResourceAllocationContainer{Cpus: 8, MemoryBytes: 8 << 30}
	if !capacity.Refuses(ramOvercommit, true) {
		t.Fatal("RAM overcommit allowed on a hard limit")
	}
	if capacity.Refuses(ramOvercommit, false) {
		t.Fatal("RAM overcommit refused without a hard limit")
	}
	if warning, _ := capacity.OvercommitWarning(ramOvercommit); warning != "Asks for more RAM than the 4 GiB left on this host; it will still start." {
		t.Fatalf("warning = %q", warning)
	}

	// Hard-won: #1538: a container created at the target's defaults was
	// counted at a later, smaller Container settings request.
	defaults := parent
	defaultsRuntime := *defaults.TargetRuntime
	settings := *defaultsRuntime.ContainerSettings
	settings.ResourceAllocation = nil
	defaultsRuntime.ContainerSettings = &settings
	defaults.TargetRuntime = &defaultsRuntime
	unknown := ComputeHostContainerCapacity(total, false, HostContainerCharges(matchesCapacityHost(LocalCapacityHostID), []string{"podman"}, nil, []*SessionRecord{&defaults}, nil))
	if unknown.Complete {
		t.Fatal("an unrecorded applied allocation was counted")
	}
}

// A regular container can stay on a host whose targets are all Nitro now. Its
// RAM is outside the pool that the sandboxes use.
func TestRegularContainersTakeNoRAMFromANitroPool(t *testing.T) {
	const gib = 1 << 30
	hostID := SSHCapacityHostID("shared")
	podman := TargetLocatorSshPodman{Host: "shared", ContainerID: "regular", WorkspaceStorage: PodmanWorkspaceLocatorContainerLayer{}}
	record := func(id string, target TargetLocator, allocation SessionResourceAllocation) *SessionRecord {
		return &SessionRecord{ID: id, State: SessionStateRunning, Target: target, ResourceAllocation: allocation}
	}
	size := func(cpus, memory uint64) SessionResourceAllocation {
		return SessionResourceAllocationContainer{Cpus: cpus, MemoryBytes: memory * gib}
	}
	access := TargetRuntimeSettingsFromTemplate(TargetTemplateSshDocker{SSH: SshConnection{Host: "shared"}})
	provisioning := record("provisioning", nil, size(1, 100))
	provisioning.State, provisioning.TargetRuntime = SessionStateProvisioning, &access
	regular := ContainerPlacement{HostID: hostID}
	sandbox := ContainerPlacement{HostID: hostID, Nitro: true}
	capacity := ComputeHostContainerCapacity(HostContainerSize{Cpus: 64, MemoryBytes: 32 * gib}, true, HostContainerCharges(matchesCapacityHost(hostID), nil, nil,
		[]*SessionRecord{
			record("sandbox", TargetLocatorSshNitro{Host: "shared", ContainerID: "sandbox"}, size(2, 8)),
			record("regular", podman, size(4, 100)),
			record("unsized", podman, nil),
			record("moving", podman, size(16, 100)),
			provisioning,
		},
		[]ContainerCharge{
			// The moving session's sandbox replaces its regular container.
			{ContainerPlacement: sandbox, SessionID: "moving", Allocation: size(8, 4)},
			{ContainerPlacement: regular, SessionID: "admitted", Allocation: size(1, 100)},
			{ContainerPlacement: regular, Allocation: size(1, 100)},
			{ContainerPlacement: regular, Allocation: nil},
		}))
	if want := (HostContainerSize{Cpus: 2 + 4 + 16 + 1 + 1 + 1, MemoryBytes: 12 * gib}); capacity.Committed != want || !capacity.Complete {
		t.Fatalf("committed = %+v (complete %v), want %+v", capacity.Committed, capacity.Complete, want)
	}
	if capacity.Refuses(size(2, 20), true) {
		t.Fatal("a sandbox that fits the pool was refused")
	}
	unsized := []ContainerCharge{{ContainerPlacement: sandbox}}
	if ComputeHostContainerCapacity(capacity.Total, true, HostContainerCharges(matchesCapacityHost(hostID), nil, nil, nil, unsized)).Complete {
		t.Fatal("a sandbox of unknown size was not counted against the pool")
	}
}

// A host that runs Nitro sandboxes and other containers has two memory
// budgets. The pool is carved out of physical RAM, so a sandbox is charged to
// both, and it must fit the pool and what the host has left of physical memory
// less the reserve. Other containers draw on physical memory only. CPU is one
// budget for all of them.
func TestANitroSandboxOnAMixedHostMustFitThePoolAndPhysicalMemory(t *testing.T) {
	const gib = 1 << 30
	hostID := SSHCapacityHostID("shared")
	podmanTarget := TargetLocatorSshPodman{Host: "shared", ContainerID: "regular", WorkspaceStorage: PodmanWorkspaceLocatorContainerLayer{}}
	size := func(cpus, memory uint64) SessionResourceAllocation {
		return SessionResourceAllocationContainer{Cpus: cpus, MemoryBytes: memory * gib}
	}
	running := func(id string, target TargetLocator, allocation SessionResourceAllocation) *SessionRecord {
		return &SessionRecord{ID: id, State: SessionStateRunning, Target: target, ResourceAllocation: allocation}
	}
	sandbox := func(id string, memory uint64) *SessionRecord {
		return running(id, TargetLocatorSshNitro{Host: "shared", ContainerID: id}, size(4, memory))
	}
	podman := func(id string, memory uint64) *SessionRecord {
		return running(id, podmanTarget, size(6, memory))
	}
	// Provisioning sessions have recorded no placement: their target decides.
	provisioning := func(id, targetID string, memory uint64) *SessionRecord {
		return &SessionRecord{ID: id, State: SessionStateProvisioning, TargetTemplateID: targetID, ResourceAllocation: size(2, memory)}
	}
	physical := HostContainerSize{Cpus: 16, MemoryBytes: 64 * gib}
	pool := HostContainerSize{Cpus: 16, MemoryBytes: 8 * gib}
	physicalLess := ReservedContainerCapacity(physical).MemoryBytes

	for _, test := range []struct {
		name     string
		sessions []*SessionRecord
		// Sizes in GiB: the largest sandbox that fits (0 when none is
		// checked), and the smallest sandbox and Podman container that do not.
		sandboxFits, sandboxRefused uint64
		podmanRefused               uint64
		wantCommittedCPUs           uint64
		wantComplete                bool
		wantPoolCommitted           uint64
		wantPhysicalCommitted       uint64
	}{
		{
			name:         "an empty host: the pool limits a sandbox",
			wantComplete: true, sandboxFits: 6, sandboxRefused: 12, podmanRefused: 52,
		},
		{
			name:     "a sandbox is charged to the pool and to physical memory",
			sessions: []*SessionRecord{sandbox("sandbox", 6)}, wantComplete: true,
			sandboxFits: 2, sandboxRefused: 3, podmanRefused: 46,
			wantCommittedCPUs: 4, wantPoolCommitted: 6, wantPhysicalCommitted: 6,
		},
		{
			name:     "a Podman container takes physical memory but nothing of the pool, and its CPUs count",
			sessions: []*SessionRecord{sandbox("sandbox", 2), podman("podman", 20)}, wantComplete: true,
			sandboxFits: 6, sandboxRefused: 7, podmanRefused: 30,
			wantCommittedCPUs: 10, wantPoolCommitted: 2, wantPhysicalCommitted: 22,
		},
		{
			name:     "physical memory tighter than the pool refuses a sandbox the pool has room for",
			sessions: []*SessionRecord{podman("podman", 50)}, wantComplete: true,
			sandboxFits: 1, sandboxRefused: 2, podmanRefused: 2,
			wantCommittedCPUs: 6, wantPoolCommitted: 0, wantPhysicalCommitted: 50,
		},
		{
			name:           "a Podman container of unknown size leaves physical memory unknown",
			sessions:       []*SessionRecord{running("unsized", podmanTarget, nil)},
			sandboxRefused: 1, podmanRefused: 1,
		},
		{
			name:     "a provisioning session is charged by its target",
			sessions: []*SessionRecord{provisioning("sandbox-first", "nitro", 6), provisioning("podman-first", "podman", 30)}, wantComplete: true,
			sandboxFits: 2, sandboxRefused: 3, podmanRefused: 16,
			wantCommittedCPUs: 4, wantPoolCommitted: 6, wantPhysicalCommitted: 36,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			targetIDs, nitroTargetIDs := []string{"nitro", "podman"}, []string{"nitro"}
			charges := HostContainerCharges(matchesCapacityHost(hostID), targetIDs, nitroTargetIDs, test.sessions, nil)
			poolView := ComputeHostContainerCapacity(pool, true, charges)
			physicalView := ComputeHostContainerCapacity(physical, false, charges)
			sandboxView := NitroSandboxCapacity(poolView, physicalView)

			if sandboxView.Complete != test.wantComplete || physicalView.Complete != test.wantComplete {
				t.Errorf("complete: sandbox %t, physical %t, want %t", sandboxView.Complete, physicalView.Complete, test.wantComplete)
			}
			if sandboxView.Total != pool || sandboxView.Reserved != (HostContainerSize{}) {
				t.Errorf("a sandbox's budget is the pool with no reserve: total %+v, reserved %+v", sandboxView.Total, sandboxView.Reserved)
			}
			if physicalView.Total != physical || physicalView.Reserved.MemoryBytes != physicalLess {
				t.Errorf("a Podman container's budget is physical memory less the reserve: total %+v, reserved %+v", physicalView.Total, physicalView.Reserved)
			}
			if test.wantComplete {
				if got := poolView.Committed.MemoryBytes; got != test.wantPoolCommitted*gib {
					t.Errorf("pool committed %d GiB, want %d", got/gib, test.wantPoolCommitted)
				}
				if got := physicalView.Committed.MemoryBytes; got != test.wantPhysicalCommitted*gib {
					t.Errorf("physical committed %d GiB, want %d", got/gib, test.wantPhysicalCommitted)
				}
				if sandboxView.Committed.Cpus != test.wantCommittedCPUs || physicalView.Committed.Cpus != test.wantCommittedCPUs {
					t.Errorf("committed CPUs: sandbox %d, physical %d, want %d for both", sandboxView.Committed.Cpus, physicalView.Committed.Cpus, test.wantCommittedCPUs)
				}
			}
			if test.sandboxFits != 0 && sandboxView.Refuses(size(1, test.sandboxFits), true) {
				t.Errorf("a %d GiB sandbox was refused: %+v", test.sandboxFits, sandboxView)
			}
			if !sandboxView.Refuses(size(1, test.sandboxRefused), true) {
				t.Errorf("a %d GiB sandbox was admitted: %+v", test.sandboxRefused, sandboxView)
			}
			if !physicalView.Refuses(size(1, test.podmanRefused), true) {
				t.Errorf("a %d GiB Podman container was admitted: %+v", test.podmanRefused, physicalView)
			}
			if test.wantComplete && physicalView.Refuses(size(1, test.podmanRefused-1), true) {
				t.Errorf("a %d GiB Podman container was refused: %+v", test.podmanRefused-1, physicalView)
			}
		})
	}
}

// Hard-won: #2388: a session being provisioned on a bare target counted as a
// container of unknown size, which left its host no RAM to give.
func TestProvisioningWithoutAContainerChargesNoHost(t *testing.T) {
	ssh := SshConnection{Host: "shared"}
	for _, entry := range []struct {
		template TargetTemplate
		charged  bool
	}{
		{TargetTemplateLocalBare{}, false},
		{TargetTemplateSshBare{SSH: ssh}, false},
		{TargetTemplateAwsEc2{}, false},
		{TargetTemplateLocalDocker{}, true},
		{TargetTemplateSshPodman{SSH: ssh}, true},
	} {
		for _, state := range []SessionState{SessionStateProvisioning, SessionStateStartupCleanup} {
			access := TargetRuntimeSettingsFromTemplate(entry.template)
			session := SessionRecord{ID: "session", State: state, TargetTemplateID: "target", TargetRuntime: &access}
			charged := false
			for _, hostID := range []string{LocalCapacityHostID, SSHCapacityHostID("shared")} {
				capacity := ComputeHostContainerCapacity(HostContainerSize{Cpus: 8, MemoryBytes: 16 << 30}, false, HostContainerCharges(matchesCapacityHost(hostID), []string{"target"}, nil, []*SessionRecord{&session}, nil))
				charged = charged || !capacity.Complete
			}
			if charged != entry.charged {
				t.Errorf("%s %s: charged = %v, want %v", entry.template.KindName(), state, charged, entry.charged)
			}
		}
	}
}

// Stored rows from builds that recorded the creation image still load: the
// field is gone, so it is ignored whether it holds an image or null.
func TestContainerSettingsIgnoreTheRetiredDefaultImageField(t *testing.T) {
	for _, recorded := range []string{`"ghcr.io/brokkai/mjolnir/session-base:latest"`, `null`} {
		var settings ContainerSettings
		if err := json.Unmarshal([]byte(`{"additional_mounts":[],"resource_allocation":null,"default_image":`+recorded+`}`), &settings); err != nil {
			t.Fatal(err)
		}
		if len(settings.AdditionalMounts) != 0 || settings.ResourceAllocation != nil {
			t.Fatalf("%+v", settings)
		}
		rewritten, err := json.Marshal(settings)
		if err != nil {
			t.Fatal(err)
		}
		var members map[string]json.RawMessage
		if err := json.Unmarshal(rewritten, &members); err != nil {
			t.Fatal(err)
		}
		if _, ok := members["default_image"]; ok {
			t.Fatalf("rewritten %s", rewritten)
		}
	}
}

func TestAnUnrecordedOwnerAllocationMakesRemainingCapacityUnknown(t *testing.T) {
	state := stateSampleState()
	var sessions []*SessionRecord
	for session := range state.Sessions.Values() {
		sessions = append(sessions, session)
	}
	capacity := ComputeHostContainerCapacity(HostContainerSize{Cpus: 10, MemoryBytes: 20 << 30}, false, HostContainerCharges(matchesCapacityHost(LocalCapacityHostID), []string{"podman"}, nil, sessions, nil))
	if capacity.Complete {
		t.Fatal("capacity complete")
	}
	if capacity.Remaining.Cpus != 0 || capacity.Remaining.MemoryBytes != 0 {
		t.Fatalf("remaining = %+v", capacity.Remaining)
	}
	allocation := SessionResourceAllocationContainer{Cpus: 2, MemoryBytes: 4 << 30}
	if !capacity.Refuses(allocation, true) {
		t.Fatal("unknown usage allowed on a hard limit")
	}
	if capacity.Refuses(allocation, false) {
		t.Fatal("unknown usage refused without a hard limit")
	}
	if warning, ok := capacity.OvercommitWarning(allocation); !ok || !strings.Contains(warning, "no recorded size") {
		t.Fatalf("warning = %q", warning)
	}
}

func TestCapacityGibTextNeverRoundsALimitUp(t *testing.T) {
	if got := FloorGibTenths((8 << 30) - 1); got != "7.9" {
		t.Fatalf("got %q", got)
	}
	if got := FloorGibTenths(64 << 30); got != "64" {
		t.Fatalf("got %q", got)
	}
}

// Hard-won: 1b293a48e: container sessions never used the YOLO sub-agent set because the predicate required ssh-bare.
func TestRecordedContainerExecutionPolicySelectsYoloSubagents(t *testing.T) {
	config := stateSampleConfig()
	container := stateSampleSession()
	container.TargetTemplateID = "podman"
	runtime := TargetRuntimeSettingsFromTemplate(config.Targets["podman"])
	if runtime.ExecutionPolicy != ExecutionPolicyUnconstrained {
		t.Fatalf("policy = %v", runtime.ExecutionPolicy)
	}
	container.TargetRuntime = &runtime
	if !container.IsYoloTarget(&config) {
		t.Fatal("container is not a YOLO target")
	}
	if _, ok := container.ExecutionEnforcement(&config); !ok {
		t.Fatal("no execution enforcement")
	}

	localhost := stateSampleSession()
	config.Targets["local"] = TargetTemplateLocalBare{}
	localhost.TargetTemplateID = "local"
	if localhost.IsYoloTarget(&config) {
		t.Fatal("localhost is a YOLO target")
	}
}

func TestSessionRecordsWrittenBeforeContainerOverridesStillLoad(t *testing.T) {
	session := stateSampleSession()
	session.NoGithubEvents = true
	encoded, err := json.Marshal(session)
	if err != nil {
		t.Fatal(err)
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &object); err != nil {
		t.Fatal(err)
	}
	object["no_mailbox"] = object["no_github_events"]
	delete(object, "no_github_events")
	if _, ok := object["container_cpus"]; ok {
		t.Fatal("container_cpus is written")
	}
	if _, ok := object["container_memory"]; ok {
		t.Fatal("container_memory is written")
	}
	older, _ := json.Marshal(object)
	var loaded SessionRecord
	if err := json.Unmarshal(older, &loaded); err != nil {
		t.Fatal(err)
	}
	stateAssertSameJSON(t, loaded, session)

	var roundTripped SessionRecord
	if err := json.Unmarshal(encoded, &roundTripped); err != nil {
		t.Fatal(err)
	}
	stateAssertSameJSON(t, roundTripped, session)
}

// stateAssertSameJSON compares records by their encoding, which covers every
// serialized field (the Rust test compares with derived equality).
func stateAssertSameJSON(t *testing.T, got, want any) {
	t.Helper()
	gotJSON, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	wantJSON, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	if string(gotJSON) != string(wantJSON) {
		t.Fatalf("got %s\nwant %s", gotJSON, wantJSON)
	}
}

func stateSubagent(kind SubagentKind, child, parent *SessionRecord, taskName, requestKey string) SubagentMetadata {
	return SubagentMetadata{
		Kind:            kind,
		ChildSessionID:  child.ID,
		ParentSessionID: parent.ID,
		TaskName:        taskName,
		ProfileID:       child.LastProfile,
		RequestKey:      requestKey,
		CreatedAt:       child.CreatedAt,
	}
}

func TestLedgerOwnershipControlsCheckoutProjectAndReviewAcrossLogicalAncestry(t *testing.T) {
	config := stateSampleConfig()
	parent := stateSampleSession()
	parent.ID = "parent-session"
	parent.ManagedWorktree = &ManagedWorktree{
		Kind:                   ManagedCheckoutKindWorktree,
		SourceProjectDirectory: "/home/test/Projects/source",
		SourceRepository:       "/home/test/Projects/source",
		WorktreeRoot:           "/worktrees/parent-session",
		Branch:                 "mj/parent-session",
		Target:                 ManagedWorktreeTargetLocal{},
	}
	parent.ProjectDirectory = stateStr("/worktrees/parent-session")
	var off SessionReview = SessionReviewOff{}
	parent.Review = &off
	// A child is launched into the parent's worktree checkout, which is
	// named after the parent session, and owns no worktree of its own.
	child := stateSampleSession()
	child.ID = "child-session"
	child.ManagedWorktree = nil
	child.ProjectDirectory = stateStr("/worktrees/parent-session")

	state := NewStateState()
	state.Sessions.Insert(parent.ID, parent)
	state.Sessions.Insert(child.ID, child)
	state.EnvironmentOwners.Insert(parent.ID, parent.ID)
	state.EnvironmentOwners.Insert(child.ID, parent.ID)
	state.Subagents.Insert(child.ID, stateSubagent(SubagentKindWorker, &child, &parent, "Inspect parser", "request-1"))
	owned := stateCheckoutSession("owned")
	owned.ProjectDirectory = stateStr("/worktrees/owned")
	var push SessionReview = SessionReviewPush{}
	owned.Review = &push
	state.Sessions.Insert(owned.ID, owned)
	state.EnvironmentOwners.Insert(owned.ID, owned.ID)
	relation, _ := state.Subagents.Get(child.ID)
	relation.ChildSessionID = owned.ID
	state.Subagents.Insert(owned.ID, relation)
	nested := stateCheckoutSession("nested")
	nested.State = SessionStateRunning
	state.Sessions.Insert(nested.ID, nested)
	state.EnvironmentOwners.Insert(nested.ID, owned.ID)
	relation.ChildSessionID = nested.ID
	relation.ParentSessionID = owned.ID
	state.Subagents.Insert(nested.ID, relation)
	state.Sessions.GetMut(child.ID).State = SessionStateRunning

	if name := child.ProjectName(&config); name != "parent-session" {
		t.Fatalf("child project name = %q", name)
	}
	if got, want := state.ProjectIdentitySession(&child).ProjectSource(&config).Key, parent.ProjectSource(&config).Key; got != want {
		t.Fatalf("a child groups under the project its parent works in: %q != %q", got, want)
	}
	if state.ProjectIdentitySession(&parent).ID != parent.ID {
		t.Fatal("a session that is not a sub-agent keeps its own project identity")
	}
	if state.ProjectIdentitySession(&owned).ID != owned.ID || state.ProjectIdentitySession(&nested).ID != owned.ID {
		t.Fatal("project identity follows the environment owner")
	}
	for _, c := range []struct{ session, owner string }{
		{child.ID, parent.ID}, {owned.ID, owned.ID}, {nested.ID, owned.ID},
	} {
		got, err := state.WorkspaceOwner(c.session)
		if err != nil || got.ID != c.owner {
			t.Fatalf("workspace owner of %s: %v, %v", c.session, got, err)
		}
		review, failed, ok := state.reviewOwner(c.session)
		if !ok || review == nil || review.ID != c.owner {
			t.Fatalf("review owner of %s: %v, %q, %v", c.session, review, failed, ok)
		}
	}
	if got := state.ActiveBorrowers(parent.ID); !slices.Equal(got, []string{child.ID}) {
		t.Fatalf("parent borrowers %v", got)
	}
	if got := state.ActiveBorrowers(owned.ID); !slices.Equal(got, []string{nested.ID}) {
		t.Fatalf("owned borrowers %v", got)
	}
	if got := state.DirectOwnedChildIDs(parent.ID); !slices.Equal(got, []string{owned.ID}) {
		t.Fatalf("parent's owned children %v", got)
	}
	if got := state.DirectOwnedChildIDs(owned.ID); len(got) != 0 {
		t.Fatalf("owned's owned children %v", got)
	}
	if owns, known := state.OwnsEnvironment(owned.ID); !known || !owns {
		t.Fatal("owned owns its environment")
	}
	if owns, known := state.OwnsEnvironment(child.ID); !known || owns {
		t.Fatal("child borrows its environment")
	}

	native := ViewID(parent.ID, "native")
	state.Sessions.Insert(native, stateCheckoutSession(native))
	state.EnvironmentOwners.Insert(native, native)
	state.EnvironmentOwners.Insert("unknown", "unknown")
	if _, known := state.OwnsEnvironment(native); known {
		t.Fatal("a native view has no environment ownership")
	}
	if _, known := state.OwnsEnvironment("unknown"); known {
		t.Fatal("an unknown session has no environment ownership")
	}
	state.Sessions.Remove(parent.ID)
	if owner, ok := state.EnvironmentOwnerID(child.ID); !ok || owner != parent.ID {
		t.Fatalf("the ledger owner outlives its record: %q, %v", owner, ok)
	}
	if _, err := state.WorkspaceOwner(child.ID); err == nil {
		t.Fatal("a missing owner record is unavailable")
	}
	state.Subagents.Remove(child.ID)
	state.EnvironmentOwners.Remove(child.ID)
	if _, known := state.OwnsEnvironment(child.ID); known {
		t.Fatal("an unbound session has no environment ownership")
	}
	if _, err := state.Checkout(child.ID); err == nil {
		t.Fatal("an unbound session has no checkout")
	}
}

func TestManagedAndNativeChildrenAreSubAgentsAndTheirOwnerIsNot(t *testing.T) {
	parent := stateSampleSession()
	parent.ID = "0123456789abcdef0123456789abcdef"
	child := stateSampleSession()
	child.ID = "fedcba9876543210fedcba9876543210"
	state := NewStateState()
	state.Sessions.Insert(parent.ID, parent)
	state.Sessions.Insert(child.ID, child)
	state.Subagents.Insert(child.ID, stateSubagent(SubagentKindWorker, &child, &parent, "Inspect parser", "request-1"))
	native := ViewID(parent.ID, "a0c7080aee7ead7c5:generation:2")

	if !IsViewID(native) || IsViewID(parent.ID) {
		t.Fatal("view id recognition")
	}
	if !state.IsSubagentSession(child.ID) {
		t.Fatal("a managed child")
	}
	if !state.IsSubagentSession(native) {
		t.Fatal("a harness-owned child")
	}
	if state.IsSubagentSession(parent.ID) {
		t.Fatal("the owner")
	}
}

func TestOnlyASubAgentWithoutALiveWorkerIsStopped(t *testing.T) {
	parent := stateSampleSession()
	parent.ID = "0123456789abcdef0123456789abcdef"
	parent.State = SessionStateStopped
	child := stateSampleSession()
	child.ID = "fedcba9876543210fedcba9876543210"
	state := NewStateState()
	state.Sessions.Insert(parent.ID, parent)
	state.Sessions.Insert(child.ID, child)
	state.Subagents.Insert(child.ID, stateSubagent(SubagentKindReviewer, &child, &parent, "Review", "request-1"))

	for _, c := range []struct {
		state   SessionState
		stopped bool
	}{
		{SessionStateRunning, false},
		{SessionStateClosing, false},
		{SessionStateParked, true},
		{SessionStateStopped, true},
		{SessionStateError, true},
	} {
		state.Sessions.GetMut(child.ID).State = c.state
		if state.IsStoppedSubagent(child.ID) != c.stopped {
			t.Fatalf("%v", c.state)
		}
	}
	if state.IsStoppedSubagent(parent.ID) {
		t.Fatal("a stopped owner")
	}
	if state.IsStoppedSubagent("missing") {
		t.Fatal("a missing session")
	}
}

func stateCheckoutSession(id string) SessionRecord {
	session := stateSampleSession()
	session.ID = id
	return session
}

func stateManagedCheckoutRecord(id string, kind ManagedCheckoutKind, projectDirectory *string, target ManagedWorktreeTarget) SessionRecord {
	session := stateCheckoutSession(id)
	directory, branch := "worktrees", "mj/"+id
	if kind == ManagedCheckoutKindClone {
		directory, branch = "clones", "main"
	}
	session.ProjectDirectory = projectDirectory
	session.ManagedWorktree = &ManagedWorktree{
		Kind:                   kind,
		SourceProjectDirectory: "/srv/project/packages/app",
		SourceRepository:       "/srv/project",
		WorktreeRoot:           "/srv/project/.mj/" + directory + "/" + id,
		Branch:                 branch,
		Target:                 target,
	}
	return session
}

func TestCheckoutDerivationCoversAttachedManagedBundleAndBorrowedRecords(t *testing.T) {
	state := NewStateState()

	localNonGit := stateCheckoutSession("local-non-git")
	localNonGit.ProjectDirectory = stateStr("/work/plain-directory")
	create := true
	localNonGit.CreateManagedWorktree = &create
	localNonGit.Target = TargetLocatorLocalBare{WorkerRoot: "/var/lib/mj/workers/local-non-git"}
	state.Sessions.Insert(localNonGit.ID, localNonGit)

	sshRaw := stateCheckoutSession("ssh-raw")
	sshRaw.ProjectDirectory = stateStr("/home/dev/project")
	sshRaw.Target = TargetLocatorSshBare{Host: "dev.example.test", Workspace: "/home/dev"}
	state.Sessions.Insert(sshRaw.ID, sshRaw)

	rawWorktreePath := "/srv/project/.mj/worktrees/managed-worktree/packages/app"
	// The record stores no path: the checkout derives it from the descriptor.
	managedWorktree := stateManagedCheckoutRecord("managed-worktree", ManagedCheckoutKindWorktree,
		nil, ManagedWorktreeTargetLocal{})
	state.Sessions.Insert(managedWorktree.ID, managedWorktree)

	// Records written before the path became derivable carry a copy, which
	// is still honored.
	rawClonePath := "/srv/project/.mj/clones/managed-clone/packages/app"
	managedClone := stateManagedCheckoutRecord("managed-clone", ManagedCheckoutKindClone, stateStr(rawClonePath),
		ManagedWorktreeTargetSsh{Destination: "dev@example.test", SSHArgs: []string{"-p", "2222"}})
	state.Sessions.Insert(managedClone.ID, managedClone)

	bundleWorkspace := stateCheckoutSession("bundle-workspace")
	state.Sessions.Insert(bundleWorkspace.ID, bundleWorkspace)
	savedProjectWorkspace := stateCheckoutSession("saved-project-workspace")
	identity := RepositoryIdentityFromRemote("https://github.com/BrokkAi/hel.git")
	if identity == nil {
		t.Fatal("valid repository identity")
	}
	savedProjectWorkspace.Project = &ProjectBundleSnapshot{
		Identities: map[string]RepositoryIdentity{"hel": identity},
		Bundle:     stateSampleConfig().Bundles["hel"],
	}
	state.Sessions.Insert(savedProjectWorkspace.ID, savedProjectWorkspace)

	// A legacy record with neither checkout field is still a managed bundle
	// workspace, even when its accepted project snapshot was not persisted.
	legacyWorkspace := stateCheckoutSession("legacy-workspace")
	legacyWorkspace.Project = nil
	state.Sessions.Insert(legacyWorkspace.ID, legacyWorkspace)

	// A descriptor whose source project lies outside its repository cannot
	// derive a path: it keeps managed ownership, and its project directory
	// is unknown instead of being silently treated as user-owned.
	incompleteManaged := stateManagedCheckoutRecord("incomplete-managed", ManagedCheckoutKindWorktree, nil, ManagedWorktreeTargetLocal{})
	incompleteManaged.ManagedWorktree.SourceProjectDirectory = "/elsewhere/app"
	state.Sessions.Insert(incompleteManaged.ID, incompleteManaged)

	// Invalid legacy data with a managed descriptor and unrelated raw path
	// still gets one deterministic result: cleanup follows the descriptor,
	// while location readers retain the recorded project path. State
	// validation rejects this shape before it can be persisted again.
	inconsistentManaged := stateManagedCheckoutRecord("inconsistent-managed", ManagedCheckoutKindWorktree,
		stateStr("/home/dev/other-project"), ManagedWorktreeTargetLocal{})
	state.Sessions.Insert(inconsistentManaged.ID, inconsistentManaged)

	for id := range state.Sessions.Keys() {
		state.EnvironmentOwners.Insert(id, id)
	}
	addChild := func(id string, parent *SessionRecord) {
		// A borrowed child records no checkout of its own.
		child := stateCheckoutSession(id)
		child.ProjectDirectory = nil
		child.ManagedWorktree = nil
		state.Sessions.Insert(child.ID, child)
		state.EnvironmentOwners.Insert(child.ID, parent.ID)
		state.Subagents.Insert(child.ID, stateSubagent(SubagentKindWorker, &child, parent, "Borrow checkout", "request-"+id))
	}
	addChild("child-attached", &localNonGit)
	addChild("child-managed-worktree", &managedWorktree)
	addChild("child-managed-clone", &managedClone)
	addChild("child-bundle-workspace", &bundleWorkspace)
	addChild("child-saved-project-workspace", &savedProjectWorkspace)

	checkout := func(id string) Checkout {
		t.Helper()
		value, err := state.Checkout(id)
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	if c, ok := checkout("local-non-git").(CheckoutAttached); !ok || c.Path != "/work/plain-directory" {
		t.Fatalf("local-non-git = %#v", c)
	}
	if c, ok := checkout("ssh-raw").(CheckoutAttached); !ok || c.Path != "/home/dev/project" {
		t.Fatalf("ssh-raw = %#v", c)
	}
	if c, ok := checkout("managed-worktree").(CheckoutManagedWorktree); !ok ||
		c.Worktree.Kind != ManagedCheckoutKindWorktree || c.ProjectDir == nil || *c.ProjectDir != rawWorktreePath {
		t.Fatalf("managed-worktree = %#v", c)
	}
	if c, ok := checkout("managed-clone").(CheckoutManagedWorktree); !ok ||
		c.Worktree.Kind != ManagedCheckoutKindClone || c.ProjectDir == nil || *c.ProjectDir != rawClonePath {
		t.Fatalf("managed-clone = %#v", c)
	}
	for _, id := range []string{"bundle-workspace", "saved-project-workspace", "legacy-workspace"} {
		if _, ok := checkout(id).(CheckoutManagedWorkspace); !ok {
			t.Fatalf("%s is not a managed workspace", id)
		}
	}
	if c, ok := checkout("incomplete-managed").(CheckoutManagedWorktree); !ok || c.ProjectDir != nil {
		t.Fatalf("incomplete-managed = %#v", c)
	}
	if c, ok := checkout("inconsistent-managed").(CheckoutManagedWorktree); !ok ||
		c.ProjectDir == nil || *c.ProjectDir != "/home/dev/other-project" {
		t.Fatalf("inconsistent-managed = %#v", c)
	}

	for _, c := range []struct{ child, parent, kind string }{
		{"child-attached", "local-non-git", "attached"},
		{"child-managed-worktree", "managed-worktree", "managed-worktree"},
		{"child-managed-clone", "managed-clone", "managed-worktree"},
		{"child-bundle-workspace", "bundle-workspace", "managed-workspace"},
		{"child-saved-project-workspace", "saved-project-workspace", "managed-workspace"},
	} {
		value := checkout(c.child)
		borrowed, ok := value.(CheckoutBorrowed)
		if !ok {
			t.Fatalf("%s must borrow its parent's checkout", c.child)
		}
		if borrowed.OwnerRecord.ID != c.parent {
			t.Fatalf("%s owner = %s", c.child, borrowed.OwnerRecord.ID)
		}
		matches := false
		switch value.Effective().(type) {
		case CheckoutAttached:
			matches = c.kind == "attached"
		case CheckoutManagedWorktree:
			matches = c.kind == "managed-worktree"
		case CheckoutManagedWorkspace:
			matches = c.kind == "managed-workspace"
		default:
		}
		if !matches {
			t.Fatalf("%s effective checkout = %#v", c.child, value.Effective())
		}
	}

	projectedChild := *state.Sessions.Index("child-managed-worktree")
	projectedChild.ProjectDirectory = stateStr("/wrong/copied/path")
	value, err := state.CheckoutForRecord("child-managed-worktree", &projectedChild)
	if err != nil {
		t.Fatal(err)
	}
	borrowed, ok := value.(CheckoutBorrowed)
	if !ok {
		t.Fatalf("projected child = %#v", value)
	}
	if directory, ok := borrowed.Checkout.ProjectDirectory(); !ok || directory != rawWorktreePath {
		t.Fatalf("projected child directory = %q", directory)
	}
}

func TestProjectSourceUsesBundleRepositoryAndIgnoresManagedWorktreeDestinations(t *testing.T) {
	config := stateSampleConfig()
	session := stateSampleSession()
	source := session.ProjectSource(&config)
	if source.Key != "github:brokkai/hel" || source.Short != "hel" || source.Full != "BrokkAi/hel" {
		t.Fatalf("source = %+v", source)
	}
	ssh := ProjectSourceIdentityGitRemote("git@github.com:BrokkAi/bifrost-dev.git", ShorthandAllowed)
	https := ProjectSourceIdentityGitRemote("https://github.com/BrokkAi/bifrost-dev.git", ShorthandAllowed)
	if (ssh == nil) != (https == nil) || (ssh != nil && *ssh != *https) {
		t.Fatalf("ssh %+v != https %+v", ssh, https)
	}
	brokk := ProjectSourceIdentityGitRemote("BrokkAi/bifrost-dev", ShorthandAllowed)
	other := ProjectSourceIdentityGitRemote("OtherOrg/bifrost-dev", ShorthandAllowed)
	if (brokk == nil) == (other == nil) && (brokk == nil || *brokk == *other) {
		t.Fatal("different owners share an identity")
	}

	session.ProjectDirectory = stateStr("/home/test/Projects/source/.mj/worktrees/0123456789abcdef")
	session.ManagedWorktree = &ManagedWorktree{
		Kind:                   ManagedCheckoutKindWorktree,
		SourceProjectDirectory: "/home/test/Projects/source/crate",
		SourceRepository:       "/home/test/Projects/source",
		WorktreeRoot:           "/home/test/Projects/source/.mj/worktrees/0123456789abcdef",
		Branch:                 "mj/0123456789abcdef",
		Target:                 ManagedWorktreeTargetLocal{},
	}
	source = session.ProjectSource(&config)
	if source.Short != "source" || source.Full != "/home/test/Projects/source" || strings.Contains(source.Full, ".mj/worktrees") {
		t.Fatalf("source = %+v", source)
	}
}

func TestMultiRepositoryBundlesIncludeAllRepositoriesInSortedIdentityOrder(t *testing.T) {
	config := stateSampleConfig()
	primary := config.Bundles["hel"].Repositories[0]
	secondary := ProjectRepository{ID: "docs", Github: stateStr("BrokkAi/docs"), Destination: "docs"}
	config.Bundles["with-docs"] = ProjectBundle{PrimaryRepo: primary.ID, Repositories: []ProjectRepository{primary, secondary}}
	session := stateSampleSession()
	session.BundleID = "with-docs"

	if name := session.ProjectName(&config); name != "docs + hel" {
		t.Fatalf("name = %q", name)
	}
	want := ProjectSourceIdentity{
		Key:   `bundle:["github:brokkai/docs","github:brokkai/hel"]`,
		Short: "docs + hel",
		Full:  "BrokkAi/docs + BrokkAi/hel",
	}
	if got := session.ProjectSource(&config); got != want {
		t.Fatalf("source = %+v", got)
	}

	otherSecondary := secondary
	otherSecondary.Github = stateStr("OtherOrg/docs")
	config.Bundles["with-other-docs"] = ProjectBundle{PrimaryRepo: primary.ID, Repositories: []ProjectRepository{primary, otherSecondary}}
	otherSession := session
	otherSession.BundleID = "with-other-docs"
	if session.ProjectSource(&config).Key == otherSession.ProjectSource(&config).Key {
		t.Fatal("different bundles share a key")
	}
}

func TestMultiRepositoryBundleIdentityIgnoresRepositoryOrderAndPrimarySelection(t *testing.T) {
	config := stateSampleConfig()
	primary := config.Bundles["hel"].Repositories[0]
	secondary := ProjectRepository{ID: "docs", Github: stateStr("BrokkAi/docs"), Destination: "docs"}
	config.Bundles["first-order"] = ProjectBundle{PrimaryRepo: primary.ID, Repositories: []ProjectRepository{primary, secondary}}
	config.Bundles["second-order"] = ProjectBundle{PrimaryRepo: secondary.ID, Repositories: []ProjectRepository{secondary, primary}}

	first := stateSampleSession()
	first.BundleID = "first-order"
	second := first
	second.BundleID = "second-order"
	if first.ProjectSource(&config) != second.ProjectSource(&config) {
		t.Fatal("repository order changed the identity")
	}
}

// Stored identities (RepositoryIdentity in sessions, project locations and
// project-memory directory names) come from these functions, so each remote
// spelling must keep mapping to the identity recorded before the shared
// GitHub parser. The expected values were captured from the parsers it
// replaced. The last four rows are the defects it fixed.
func TestGitRemoteKeepsTheIdentitiesStoredForEachRemoteSpelling(t *testing.T) {
	type expected struct{ key, short, full string }
	table := []struct {
		input string
		want  *expected
	}{
		{"owner/repo", &expected{"github:owner/repo", "repo", "owner/repo"}},
		{"owner/repo.git", &expected{"github:owner/repo", "repo", "owner/repo"}},
		{"mirror/repo.git", &expected{"github:mirror/repo", "repo", "mirror/repo"}},
		{"https://github.com/o/r", &expected{"github:o/r", "r", "o/r"}},
		{"https://github.com/o/r.git", &expected{"github:o/r", "r", "o/r"}},
		{"https://github.com/o/r/", &expected{"github:o/r", "r", "o/r"}},
		{"https://github.com/o/r/extra", &expected{"git:https://github.com/o/r/extra", "extra", "https://github.com/o/r/extra"}},
		{"http://github.com/o/r", &expected{"github:o/r", "r", "o/r"}},
		{"https://user:pass@github.com/o/r.git", &expected{"github:o/r", "r", "o/r"}},
		{"https://github.com:443/o/r", &expected{"github:o/r", "r", "o/r"}},
		{"https://github.com:444/o/r", &expected{"git:https://github.com:444/o/r", "r", "https://github.com:444/o/r"}},
		{"git@github.com:o/r.git", &expected{"github:o/r", "r", "o/r"}},
		{"github.com:o/r.git", &expected{"github:o/r", "r", "o/r"}},
		{"ssh://git@github.com/o/r.git", &expected{"github:o/r", "r", "o/r"}},
		{"ssh://github.com/o/r.git", &expected{"github:o/r", "r", "o/r"}},
		{"foo@github.com:o/r", &expected{"github:o/r", "r", "o/r"}},
		{"ssh://git@github.com:22/o/r.git", &expected{"git:ssh://github.com:22/o/r", "r", "ssh://github.com:22/o/r"}},
		{"ssh://git@ssh.github.com:443/o/r.git", &expected{"git:ssh://ssh.github.com:443/o/r", "r", "ssh://ssh.github.com:443/o/r"}},
		{"ssh://ssh.github.com:443/o/r.git", &expected{"git:ssh://ssh.github.com:443/o/r", "r", "ssh://ssh.github.com:443/o/r"}},
		// `git://` is a GitHub spelling to the parser, never a GitHub identity.
		{"git://github.com/o/r.git", &expected{"git:git://github.com/o/r", "r", "git://github.com/o/r"}},
		// An owner/repo parse must not turn this route into the GitHub
		// identity: identities are stored, and it was a network remote.
		{"git@ssh.github.com:o/r.git", &expected{"git:ssh.github.com:o/r", "r", "ssh.github.com:o/r"}},
		{"git@EXAMPLE.COM:o/r.git", &expected{"git:example.com:o/r", "r", "example.com:o/r"}},
		{"https://GITHUB.com/O/R", &expected{"github:o/r", "R", "O/R"}},
		{"./o/r", nil},
		{"/o/r", nil},
		{"https://gist.github.com/o/r", &expected{"git:https://gist.github.com/o/r", "r", "https://gist.github.com/o/r"}},
		{"https://github.example.com/o/r", &expected{"git:https://github.example.com/o/r", "r", "https://github.example.com/o/r"}},
		{"https://notgithub.com/o/r", &expected{"git:https://notgithub.com/o/r", "r", "https://notgithub.com/o/r"}},
		// Fixed: the host's letter case defeated the GitHub match, which
		// stored `Network("github.com:O/R")` and no label.
		{"git@GitHub.com:O/R.git", &expected{"github:o/r", "R", "O/R"}},
		// Fixed: a query was taken for part of the repository name. The
		// stored key keeps it as written; the labels do not show it, since a
		// query can carry an access token (#2967).
		{"https://github.com/o/r?x=1", &expected{"git:https://github.com/o/r?x=1", "r", "https://github.com/o/r"}},
		{"https://ci:pw@git.example.com/acme/repo.git?access_token=secret#top", &expected{"git:https://git.example.com/acme/repo.git?access_token=secret#top", "repo", "https://git.example.com/acme/repo"}},
		// Fixed: a name GitHub cannot have was a GitHub identity.
		{"https://github.com/o/r$", &expected{"git:https://github.com/o/r$", "r$", "https://github.com/o/r$"}},
	}
	asExpected := func(source *ProjectSourceIdentity) *expected {
		if source == nil {
			return nil
		}
		return &expected{source.Key, source.Short, source.Full}
	}
	for _, row := range table {
		actual := asExpected(ProjectSourceIdentityGitRemote(row.input, ShorthandAllowed))
		if (actual == nil) != (row.want == nil) || (actual != nil && *actual != *row.want) {
			t.Fatalf("%q: got %+v, want %+v", row.input, actual, row.want)
		}
		// A remote read from `git config` cannot be shorthand.
		rejected := asExpected(ProjectSourceIdentityGitRemote(row.input, ShorthandRejected))
		shorthand := row.input == "owner/repo" || row.input == "owner/repo.git" || row.input == "mirror/repo.git"
		wantRejected := actual
		if shorthand {
			wantRejected = nil
		}
		if (rejected == nil) != (wantRejected == nil) || (rejected != nil && *rejected != *wantRejected) {
			t.Fatalf("%q rejected shorthand: got %+v, want %+v", row.input, rejected, wantRejected)
		}
	}
	for _, c := range []struct{ input, want string }{
		{"git@github.com:O/R.git", `{"github":["o","r"]}`},
		{"ssh://git@ssh.github.com:443/o/r.git", `{"network":"ssh://ssh.github.com:443/o/r"}`},
	} {
		encoded, err := json.Marshal(RepositoryIdentityFromRemote(c.input))
		if err != nil {
			t.Fatal(err)
		}
		if string(encoded) != c.want {
			t.Fatalf("%q encodes as %s", c.input, encoded)
		}
	}
}

func TestDuplicateRepositorySourcesCollapseToTheSingleRepositoryIdentity(t *testing.T) {
	config := stateSampleConfig()
	primary := config.Bundles["hel"].Repositories[0]
	duplicate := ProjectRepository{ID: "hel-copy", Github: cloneStringPointer(primary.Github), Destination: "hel-copy"}
	config.Bundles["duplicate"] = ProjectBundle{PrimaryRepo: primary.ID, Repositories: []ProjectRepository{primary, duplicate}}
	session := stateSampleSession()
	session.BundleID = "duplicate"

	want := ProjectSourceIdentityGitRemote("BrokkAi/hel", ShorthandAllowed)
	if want == nil || session.ProjectSource(&config) != *want {
		t.Fatalf("source = %+v, want %+v", session.ProjectSource(&config), want)
	}
}

func TestSessionsOrderByCreationTimeAndFallBackToTheID(t *testing.T) {
	older := stateSampleSession()
	newer := stateSampleSession()
	newer.ID = "0000000000000001"
	newer.CreatedAt = "2026-08-09T13:00:00Z"
	unparsable := stateSampleSession()
	unparsable.ID = "0000000000000002"
	unparsable.CreatedAt = "not a timestamp"
	sameTime := stateSampleSession()
	sameTime.ID = "zzzzzzzzzzzzzzzz"

	sessions := []*SessionRecord{&unparsable, &newer, &sameTime, &older}
	slices.SortStableFunc(sessions, func(left, right *SessionRecord) int { return left.CompareByCreation(right) })
	var ids []string
	for _, session := range sessions {
		ids = append(ids, session.ID)
	}
	want := []string{older.ID, sameTime.ID, newer.ID, unparsable.ID}
	if strings.Join(ids, ",") != strings.Join(want, ",") {
		t.Fatalf("order = %v, want %v", ids, want)
	}
}

// stateMutateSessionJSON encodes the sample state, edits the sample
// session's object, and returns the edited encoding.
func stateMutateSessionJSON(t *testing.T, edit func(session map[string]json.RawMessage)) []byte {
	t.Helper()
	encoded, err := json.Marshal(stateSampleState())
	if err != nil {
		t.Fatal(err)
	}
	var state map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &state); err != nil {
		t.Fatal(err)
	}
	var sessions map[string]map[string]json.RawMessage
	if err := json.Unmarshal(state["sessions"], &sessions); err != nil {
		t.Fatal(err)
	}
	edit(sessions["0123456789abcdef"])
	state["sessions"], _ = json.Marshal(sessions)
	edited, _ := json.Marshal(state)
	return edited
}

func TestRetiredCheckpointAndDetachCursorNamesAreRejected(t *testing.T) {
	oldCheckpoint := stateMutateSessionJSON(t, func(session map[string]json.RawMessage) {
		var checkpoint map[string]json.RawMessage
		_ = json.Unmarshal(session["checkpoint"], &checkpoint)
		checkpoint["event_sequence"] = checkpoint["event_frontier"]
		delete(checkpoint, "event_frontier")
		session["checkpoint"], _ = json.Marshal(checkpoint)
	})
	var state StateState
	if json.Unmarshal(oldCheckpoint, &state) == nil {
		t.Fatal("a retired checkpoint field loaded")
	}

	oldDetachCursor := stateMutateSessionJSON(t, func(session map[string]json.RawMessage) {
		session["last_viewed_event_sequence"] = session["viewed_through_event_ordinal"]
		delete(session, "viewed_through_event_ordinal")
	})
	if json.Unmarshal(oldDetachCursor, &state) == nil {
		t.Fatal("a retired cursor field loaded")
	}
}

func TestDetachedCursorFieldLoadsAsTheViewedCursor(t *testing.T) {
	legacy := stateMutateSessionJSON(t, func(session map[string]json.RawMessage) {
		session["detached_after_event_ordinal"] = session["viewed_through_event_ordinal"]
		delete(session, "viewed_through_event_ordinal")
	})
	var loaded StateState
	if err := json.Unmarshal(legacy, &loaded); err != nil {
		t.Fatal(err)
	}
	sample := stateSampleState()
	if loaded.Sessions.Index("0123456789abcdef").ViewedThroughEventOrdinal !=
		sample.Sessions.Index("0123456789abcdef").ViewedThroughEventOrdinal {
		t.Fatal("cursor changed")
	}
}

func TestStateWrittenBeforeDraftsLoadsWithAnEmptyDraft(t *testing.T) {
	withoutDraft := stateMutateSessionJSON(t, func(session map[string]json.RawMessage) {
		delete(session, "draft_input")
	})
	var state StateState
	if err := json.Unmarshal(withoutDraft, &state); err != nil {
		t.Fatal(err)
	}
	if draft := state.Sessions.Index("0123456789abcdef").DraftInput; draft != "" {
		t.Fatalf("draft = %q", draft)
	}
}

func TestMountHistoryKeepsUniqueRecentSourcesPerHost(t *testing.T) {
	state := NewStateState()
	state.RememberMountSources("builder.example.test", []AdditionalMount{
		{Source: "/srv/first", Destination: "/mnt/first", Access: MountAccessCow},
		{Source: "/srv/second", Destination: "/mnt/second", Access: MountAccessCow},
	})
	state.RememberMountSources("builder.example.test", []AdditionalMount{
		{Source: "/srv/first", Destination: "/mnt/again", Access: MountAccessCow},
	})
	if got := *state.MountHistory.Index("builder.example.test"); strings.Join(got, ",") != "/srv/first,/srv/second" {
		t.Fatalf("history = %v", got)
	}
}

func TestMaterializedActivityWatermarkDoesNotRegressWhenDetailIsRemoved(t *testing.T) {
	materialized := MaterializedSessionEmpty("session-1")
	if materialized.GetLastActivityAtMs() != nil {
		t.Fatal("an empty session has activity")
	}
	materialized.Execution = MaterializedExecutionStateRunning{StartedAtMs: 300}
	materialized.Transcript = append(materialized.Transcript, &TranscriptItem{
		StableID:        "system:1",
		Position:        1,
		CreatedAtMs:     350,
		LastChangedAtMs: 400,
		Body:            TranscriptBodySystem{Text: "working"},
	})
	materialized.QueuedPrompts = append(materialized.QueuedPrompts, MaterializedQueuedPrompt{
		CommandID:  "prompt-2",
		Kind:       QueuedCommandKindPrompt{},
		Content:    []any{},
		QueuedAtMs: 500,
	})
	watermark := int64(500)
	materialized.LastActivityAtMs = &watermark
	check := func() {
		t.Helper()
		if got := materialized.GetLastActivityAtMs(); got == nil || *got != 500 {
			t.Fatalf("activity = %v", got)
		}
	}
	check()
	materialized.QueuedPrompts = nil
	check()
	materialized.Transcript = nil
	check()
	materialized.Execution = MaterializedExecutionStateIdle{}
	check()
}

func TestMaterializedEventFrontierRequiresTheMatchingDigestKind(t *testing.T) {
	materialized := MaterializedSessionEmpty("session-1")
	if err := materialized.Validate(); err != nil {
		t.Fatal(err)
	}
	materialized.AppliedEventOrdinal = 1
	if err := materialized.Validate(); err == nil || !strings.Contains(err.Error(), "inconsistent ordinal") {
		t.Fatalf("err = %v", err)
	}
	materialized.AppliedEventDigest = strings.Repeat("A", 64)
	if err := materialized.Validate(); err == nil || !strings.Contains(err.Error(), "lowercase SHA-256") {
		t.Fatalf("err = %v", err)
	}
}

func TestProjectDirectoryHistoryIsRecentAndIsolatedPerRemoteHost(t *testing.T) {
	state := NewStateState()
	state.RememberProjectDirectory("builder-a", "/srv/one")
	state.RememberProjectDirectory("builder-a", "/srv/two")
	state.RememberProjectDirectory("builder-a", "/srv/one")
	state.RememberProjectDirectory("builder-b", "/work/other")
	if got := state.ProjectDirectories("builder-a"); strings.Join(got, ",") != "/srv/one,/srv/two" {
		t.Fatalf("builder-a = %v", got)
	}
	if got := state.ProjectDirectories("builder-b"); strings.Join(got, ",") != "/work/other" {
		t.Fatalf("builder-b = %v", got)
	}
}

// stateCloneConfig is Config::clone for the maps these tests edit.
func stateCloneConfig(config Config) Config {
	clone := config
	clone.Profiles = maps.Clone(config.Profiles)
	clone.Bundles = maps.Clone(config.Bundles)
	clone.Targets = maps.Clone(config.Targets)
	return clone
}

// A refused Setup change names the running session and what it uses the
// way the screen names them, and only what the change touches. Launch
// campaign finding C-20.
// Hard-won: 006bb14c: Setup refusal text exposed an internal session id and bundle key instead of display names.
func TestARefusedSetupChangeNamesTheSessionAndSettingByDisplayName(t *testing.T) {
	state := stateSampleState()
	before := stateSampleConfig()
	session := state.Sessions.FirstValueMut()
	session.SessionTitleOverride = stateStr("Fix the login page")
	project := session.ProjectName(&before)
	// Sub-agents are on no session list, so they are named through the
	// top-level session that owns them, a nested one included, and all of
	// them are reported in the same refusal as their owner.
	addSession := func(id, title string, sessionState SessionState, parent *SessionRecord, kind SubagentKind) *SessionRecord {
		record := stateSampleSession()
		record.ID = id
		record.Title = title
		record.ACPSessionTitle = nil
		record.State = sessionState
		state.Sessions.Insert(record.ID, record)
		state.EnvironmentOwners.Insert(record.ID, record.ID)
		if parent != nil {
			state.Subagents.Insert(record.ID, stateSubagent(kind, &record, parent, title, "request-"+id))
		}
		return state.Sessions.Index(id)
	}
	addSession("child-a", "Collect evidence", SessionStateParked, session, SubagentKindWorker)
	addSession("child-b", "Check logs", SessionStateRunning, session, SubagentKindWorker)
	other := addSession("other", "Other work", SessionStateStopped, nil, SubagentKindWorker)
	middle := addSession("middle", "Middle", SessionStateStopped, other, SubagentKindWorker)
	addSession("deep", "Deep review", SessionStateParked, middle, SubagentKindReviewer)
	after := stateCloneConfig(before)
	delete(after.Bundles, "hel")
	err := state.ValidateSetupUpdate(&before, &after)
	if err == nil {
		t.Fatal("setup change accepted")
	}
	text := err.Error()
	want := `Setup would change the project "` + project + `", which 4 live sessions still use. Stop those sessions first, or save the new settings under a new name. Sessions using it, each after the sessions you open to reach it: "Fix the login page"; "Fix the login page" › "Check logs"; "Fix the login page" › "Collect evidence"; "Other work" › "Middle" › "Deep review".`
	if text != want {
		t.Fatalf("got  %s\nwant %s", text, want)
	}
	for _, internal := range []string{"0123456789abcdef", "child-a", "deep", "codex-1", "podman"} {
		if strings.Contains(text, internal) {
			t.Fatal(text)
		}
	}
}

// A project stays while any session would read it again on resume, and
// only sessions that no longer need it let it go.
func TestBundleRemovalIsRefusedWhileASessionStillResumesFromIt(t *testing.T) {
	state := stateSampleState()
	session := state.Sessions.FirstValueMut()
	session.State = SessionStateStopped
	session.SessionTitleOverride = stateStr("Fix the login page")
	refusal, ok := state.BundleRemovalRefusal("hel")
	if !ok || !strings.Contains(refusal.Message(), `"hel" is used by a session: "Fix the login page"`) {
		t.Fatal(refusal)
	}
	if refusal, ok := state.BundleRemovalRefusal("other"); ok {
		t.Fatal(refusal)
	}
	for _, release := range []func(*SessionRecord){
		func(session *SessionRecord) { session.ProjectDirectory = stateStr("/work/hel") },
		func(session *SessionRecord) { session.State = SessionStateDestroyedWithDataLoss },
	} {
		released := state
		release(released.Sessions.FirstValueMut())
		if refusal, ok := released.BundleRemovalRefusal("hel"); ok {
			t.Fatal(refusal)
		}
	}
}

func TestSetupProtectsActiveDependenciesButAllowsAdditionsRepairsAndDefaults(t *testing.T) {
	state := stateSampleState()
	before := stateSampleConfig()
	session := state.Sessions.Index("0123456789abcdef")
	for _, section := range []string{"profile", "bundle", "target"} {
		after := stateCloneConfig(before)
		switch section {
		case "profile":
			delete(after.Profiles, session.LastProfile)
		case "bundle":
			delete(after.Bundles, session.BundleID)
		default:
			delete(after.Targets, session.TargetTemplateID)
		}
		if err := state.ValidateSetupUpdate(&before, &after); err == nil || !strings.Contains(err.Error(), "live session") {
			t.Fatalf("%s: %v", section, err)
		}
		// Restoring a removed entry is always permitted.
		if err := state.ValidateSetupUpdate(&after, &before); err != nil {
			t.Fatalf("%s restore: %v", section, err)
		}
	}
	after := stateCloneConfig(before)
	profile := after.Profiles[session.LastProfile]
	profile.Home = "/new/home"
	after.Profiles[session.LastProfile] = profile
	if state.ValidateSetupUpdate(&before, &after) == nil {
		t.Fatal("a changed profile home was accepted")
	}
	after = stateCloneConfig(before)
	profile = after.Profiles[session.LastProfile]
	profile.Enabled = false
	after.Profiles[session.LastProfile] = profile
	after.Advanced.DetailedActivityClocks = !before.Advanced.DetailedActivityClocks
	after.Targets["alternative"] = TargetTemplateLocalBare{}
	if err := state.ValidateSetupUpdate(&before, &after); err != nil {
		t.Fatal(err)
	}
	// Build cache settings are read when a session is provisioned, so
	// editing them is allowed while that session runs.
	after = stateCloneConfig(before)
	podman, ok := after.Targets[session.TargetTemplateID].(TargetTemplateLocalPodman)
	if !ok {
		t.Fatal("sample session uses a podman target")
	}
	podman.ContainerTemplate.BuildCache = &TargetBuildCache{MaxTotalSize: stateStr("20GB")}
	after.Targets[session.TargetTemplateID] = podman
	if err := state.ValidateSetupUpdate(&before, &after); err != nil {
		t.Fatal(err)
	}
	after = stateCloneConfig(before)
	podman, ok = after.Targets[session.TargetTemplateID].(TargetTemplateLocalPodman)
	if !ok {
		t.Fatal("sample session uses a podman target")
	}
	hardLimit := true
	podman.ContainerTemplate.MemoryHardLimit = &hardLimit
	after.Targets[session.TargetTemplateID] = podman
	if err := state.ValidateSetupUpdate(&before, &after); err != nil {
		t.Fatal(err)
	}
	// Any other container change is still refused.
	after = stateCloneConfig(before)
	podman = after.Targets[session.TargetTemplateID].(TargetTemplateLocalPodman)
	podman.ContainerTemplate.Image = "ubuntu:22.04"
	after.Targets[session.TargetTemplateID] = podman
	if state.ValidateSetupUpdate(&before, &after) == nil {
		t.Fatal("a changed image was accepted")
	}
	stopped := state
	stopped.Sessions.FirstValueMut().State = SessionStateStopped
	defaults := DefaultConfig()
	if err := stopped.ValidateSetupUpdate(&before, &defaults); err != nil {
		t.Fatal(err)
	}
}

func TestConfigurationRepairReportsAllMissingEntriesAndClearsAfterRestoration(t *testing.T) {
	state := stateSampleState()
	session := state.Sessions.Index("0123456789abcdef")
	config := stateSampleConfig()
	config.Profiles = map[string]HarnessProfile{}
	config.Bundles = map[string]ProjectBundle{}
	config.Targets = map[string]TargetTemplate{}
	issue, ok := session.ConfigurationIssue(&config)
	if !ok {
		t.Fatal("no issue")
	}
	for _, part := range []string{"missing profile", "missing bundle", "missing target template", "config.toml"} {
		if !strings.Contains(issue, part) {
			t.Fatalf("%q lacks %q", issue, part)
		}
	}
	for _, err := range []error{session.ValidateConfiguration(&config), state.ValidateSessionConfiguration(session, &config)} {
		refusal, ok := RefusalOf(err)
		if !ok || refusal.MessageIn(l10n.For("en")) != issue {
			t.Fatalf("configuration refusal = %v, want %q", err, issue)
		}
		french := refusal.MessageIn(l10n.For("fr"))
		for _, part := range []string{"profil manquant", "bundle manquant", "modèle de cible manquant", "config.toml"} {
			if !strings.Contains(french, part) {
				t.Errorf("%q lacks %q", french, part)
			}
		}
	}
	sample := stateSampleConfig()
	if issue, ok := session.ConfigurationIssue(&sample); ok {
		t.Fatal(issue)
	}
	raw := *session
	raw.ProjectDirectory = stateStr("/project")
	withoutBundles := stateSampleConfig()
	withoutBundles.Bundles = map[string]ProjectBundle{}
	if issue, ok := raw.ConfigurationIssue(&withoutBundles); ok {
		t.Fatal(issue)
	}
	stopped := *session
	stopped.State = SessionStateStopped
	defaults := DefaultConfig()
	if issue, ok := stopped.ConfigurationIssue(&defaults); ok {
		t.Fatal(issue)
	}
}

func TestActiveStateValidatesReferencesAndHarnessKind(t *testing.T) {
	state := stateSampleState()
	config := stateSampleConfig()
	if err := state.ValidateAgainstConfig(&config); err != nil {
		t.Fatal(err)
	}
	profile := config.Profiles["codex-1"]
	profile.Kind = HarnessKindClaude
	config.Profiles["codex-1"] = profile
	if err := state.ValidateAgainstConfig(&config); err == nil || !strings.Contains(err.Error(), "expects Codex") {
		t.Fatalf("err = %v", err)
	}
}

// A child's working directory is a launch choice, not a containment
// boundary, so a stored record may name any path on the parent's target.
func TestAStoredSubagentMayLaunchOutsideTheParentWorkspace(t *testing.T) {
	state := stateSampleState()
	parentID := "0123456789abcdef"
	childID := "fedcba9876543210"
	child := *state.Sessions.Index(parentID)
	child.ID = childID
	state.Sessions.Insert(childID, child)
	state.Subagents.Insert(childID, SubagentMetadata{
		Kind:            SubagentKindWorker,
		ChildSessionID:  childID,
		ParentSessionID: parentID,
		TaskName:        "lane",
		ProfileID:       "codex-1",
		RequestKey:      "request-1",
		CreatedAt:       "2026-09-16T00:00:00Z",
	})
	for _, workingDirectory := range []string{"/mnt/optane/bifrost-sg-c2", "../shared-checkout"} {
		state.Subagents.GetMut(childID).WorkingDirectory = workingDirectory
		if err := state.Validate(); err != nil {
			t.Fatal(err)
		}
	}
}

// Records written before the verb was renamed say "archived". They must
// still load, and they must be written back with the new name.
func TestTheStoppedStateReadsTheRetiredArchivedNameAndWritesTheNewOne(t *testing.T) {
	for _, text := range []string{`"archived"`, `"stopped"`} {
		var state SessionState
		if err := json.Unmarshal([]byte(text), &state); err != nil || state != SessionStateStopped {
			t.Fatalf("%s = %v, %v", text, state, err)
		}
	}
	if encoded, _ := json.Marshal(SessionStateStopped); string(encoded) != `"stopped"` {
		t.Fatalf("stopped encodes as %s", encoded)
	}
	if SessionStateStopped.IsActive() {
		t.Fatal("stopped is active")
	}
}

// The archived flag is a later addition, so records written without it
// load as visible and stay out of the serialized form until it is set.
func TestTheArchivedFlagDefaultsOffAndIsOmittedWhenItIsOff(t *testing.T) {
	state := stateSampleState()
	session := state.Sessions.FirstValueMut()
	if session.Archived {
		t.Fatal("archived by default")
	}
	encoded, _ := json.Marshal(session)
	if strings.Contains(string(encoded), "archived") {
		t.Fatal(string(encoded))
	}
	session.Archived = true
	encoded, _ = json.Marshal(session)
	if !strings.Contains(string(encoded), `"archived":true`) {
		t.Fatal(string(encoded))
	}
	var loaded SessionRecord
	if err := json.Unmarshal(encoded, &loaded); err != nil || !loaded.Archived {
		t.Fatalf("loaded archived = %v, %v", loaded.Archived, err)
	}
}

func TestStoppedSessionDoesNotPinRenamedConfigEntries(t *testing.T) {
	state := stateSampleState()
	state.Sessions.FirstValueMut().State = SessionStateStopped
	defaults := DefaultConfig()
	if err := state.ValidateAgainstConfig(&defaults); err != nil {
		t.Fatal(err)
	}
}

func TestOnlyInactiveSessionsCanBeRemovedFromTheArchive(t *testing.T) {
	state := stateSampleState()
	if _, err := state.DestroyStoppedSession("0123456789abcdef"); err == nil || !strings.Contains(err.Error(), "active session") {
		t.Fatalf("err = %v", err)
	}
	if !state.Sessions.ContainsKey("0123456789abcdef") {
		t.Fatal("the active session was removed")
	}
	state.Sessions.FirstValueMut().State = SessionStateStopped
	removed, err := state.DestroyStoppedSession("0123456789abcdef")
	if err != nil || removed.ID != "0123456789abcdef" || !state.Sessions.IsEmpty() {
		t.Fatalf("removed %q, %v", removed.ID, err)
	}
}

func TestForceRemovalPermitsAnActiveSession(t *testing.T) {
	state := stateSampleState()
	removed, err := state.DestroySessionForce("0123456789abcdef")
	if err != nil || removed.ID != "0123456789abcdef" || !state.Sessions.IsEmpty() {
		t.Fatalf("removed %q, %v", removed.ID, err)
	}
	if _, err := state.DestroySessionForce("0123456789abcdef"); err == nil || !strings.Contains(err.Error(), "unknown session") {
		t.Fatalf("err = %v", err)
	}
}

func TestFirstPromptIsNotUsedAsAnACPSessionTitle(t *testing.T) {
	events := []SequencedEvent{{
		Seq:       1,
		RequestID: stateStr("prompt-1"),
		Event: WorkerEventPromptAccepted{
			RequestID:   "prompt-1",
			Text:        "Do not use me as a title",
			Attachments: []Attachment{},
		},
	}}
	if title, ok := HarnessSessionTitle(events); ok {
		t.Fatal(title)
	}
}

func TestSessionTitlesAreBoundedByCharactersAtWordBoundaries(t *testing.T) {
	if title, ok := NormalizeSessionTitle(" \n\t "); ok {
		t.Fatal(title)
	}
	if title, _ := NormalizeSessionTitle("  short\n title \t"); title != "short title" {
		t.Fatal(title)
	}
	exact := strings.Repeat("界", 256)
	if title, _ := NormalizeSessionTitle(exact); title != exact {
		t.Fatal(title)
	}
	if title, _ := NormalizeSessionTitle(strings.Repeat("界", 257)); title != strings.Repeat("界", 255)+"…" {
		t.Fatal(title)
	}
	words := strings.Repeat("word ", 20_000)
	if len(words) != 100_000 {
		t.Fatal(len(words))
	}
	if title, _ := NormalizeSessionTitle(words); title != strings.Repeat("word ", 50)+"word…" {
		t.Fatal(title)
	}
}

// An agent sets its own title, and `mj sessions` prints stored titles to the
// operator's terminal, so a title must not carry a working escape sequence.
func TestSessionTitlesDropTerminalControlsAnAgentSupplies(t *testing.T) {
	clipboardWrite := "pwn\x1b]52;c;Y3VybCBldmlsfHNo\x07 build\x1b[31m red\x1b\\\u009b2J"
	if title, _ := NormalizeSessionTitle(clipboardWrite); title != "pwn build red2J" {
		t.Fatalf("%q", title)
	}
	if title, ok := NormalizeSessionTitle("\x1b]0;only a title\x07"); ok {
		t.Fatalf("%q", title)
	}
}

// stateExternalMailboxEventsPrompt is the exact prompt a mailbox wake sends:
// rendered external events.
func stateExternalMailboxEventsPrompt() string {
	return RenderMailboxEvents([]MailboxEvent{{
		Key:         "github:owner/repo#7:merged",
		Source:      "github",
		Wake:        true,
		CreatedAtMs: 1,
		Body: MailboxEventBodyGithubPullRequestLifecycle{
			Change:    MailboxPullRequestChangeMerged,
			Number:    7,
			Title:     "Fix the parser",
			Actor:     "dana",
			Recipient: LifecycleRecipientInterested,
			Repo:      nil,
		},
	}})
}

func TestProvisionalTitleIsCleanedAndBounded(t *testing.T) {
	if title, _ := ProvisionalSessionTitle("<mj-project-memory>private</mj-project-memory> " +
		"  fix the flaky\nresume test  "); title != "fix the flaky resume test" {
		t.Fatalf("%q", title)
	}
	eventWrapper := stateExternalMailboxEventsPrompt()
	if !strings.HasPrefix(eventWrapper, "<untrusted-mailbox-events>") {
		t.Fatalf("%q", eventWrapper)
	}
	if title, ok := ProvisionalSessionTitle(eventWrapper); ok {
		t.Fatalf("%q", title)
	}
	prompt := strings.Repeat("word ", 20) + "overflow"
	if title, _ := ProvisionalSessionTitle(prompt); title != strings.Repeat("word ", 11)+"word…" {
		t.Fatalf("%q", title)
	}
}

func stateTitledEvent(title string) SequencedEvent {
	payload, _ := json.Marshal(map[string]any{
		"type": "session_update",
		"update": map[string]any{
			"sessionUpdate": "session_title",
			"title":         title,
		},
	})
	return SequencedEvent{Seq: 1, Event: WorkerEventAdapter{Kind: "session_update", Payload: payload}}
}

func TestHarnessTitleElidesHiddenContextInsteadOfNamingTheSessionFromIt(t *testing.T) {
	events := []SequencedEvent{stateTitledEvent("<mj-project-memory>private</mj-project-memory> " + "Visible session name")}
	if title, _ := HarnessSessionTitle(events); title != "Visible session name" {
		t.Fatalf("%q", title)
	}
	if title, ok := HarnessSessionTitle([]SequencedEvent{stateTitledEvent("<mj-project-memory>truncated")}); ok {
		t.Fatalf("%q", title)
	}

	// A harness titles a new thread from the first prompt's text. A mailbox
	// wake's prompt is the external-events wrapper, which names nothing.
	eventWrapper := stateExternalMailboxEventsPrompt()
	if title, ok := HarnessSessionTitle([]SequencedEvent{stateTitledEvent(eventWrapper)}); ok {
		t.Fatalf("%q", title)
	}
	if title, ok := HarnessSessionTitle([]SequencedEvent{stateTitledEvent("<untrusted-mailbox-events> The following")}); ok {
		t.Fatalf("%q", title)
	}
	combined := eventWrapper + " fix the flaky resume test"
	if title, _ := HarnessSessionTitle([]SequencedEvent{stateTitledEvent(combined)}); title != "fix the flaky resume test" {
		t.Fatalf("%q", title)
	}
}

func TestHarnessTitlesAreNormalizedToOneCompleteLine(t *testing.T) {
	events := []SequencedEvent{stateTitledEvent("first\nsecond\tthird fourth fifth sixth seventh eighth ninth tenth eleventh twelfth thirteenth")}
	if title, _ := HarnessSessionTitle(events); title != "first second third fourth fifth sixth seventh eighth ninth tenth eleventh twelfth thirteenth" {
		t.Fatalf("%q", title)
	}
}

func TestLocatorRejectsParentTraversal(t *testing.T) {
	state := stateSampleState()
	state.Sessions.FirstValueMut().Target = TargetLocatorSshBare{Host: "builder", Workspace: "~/hel/../other"}
	if err := state.Validate(); err == nil || !strings.Contains(err.Error(), "safe path ending") {
		t.Fatalf("err = %v", err)
	}
}

// A sub-agent child on a bare SSH target runs its own worker in the parent's
// workspace (borrowed_locator), so its workspace ends in the parent's id and
// its worker_id names the child.
// Hard-won: 70c93757: A valid borrowed child locator stopped the DB writer and made later daemon starts reject the store.
func TestBorrowedSshBareLocatorValidatesByItsWorkerIdentity(t *testing.T) {
	state := stateSampleState()
	session := state.Sessions.FirstValueMut()
	childID := session.ID
	borrowed := func(workerID, workspace string) TargetLocator {
		return TargetLocatorSshBare{Host: "builder", Workspace: workspace, WorkerID: stateStr(workerID)}
	}

	session.Target = borrowed(childID, ".local/share/hel/workspaces/parent-session")
	if err := state.Validate(); err != nil {
		t.Fatal(err)
	}

	state.Sessions.FirstValueMut().Target = borrowed("someone-else", ".local/share/hel/workspaces/parent-session")
	if err := state.Validate(); err == nil || !strings.Contains(err.Error(), "worker identity") {
		t.Fatalf("err = %v", err)
	}

	state.Sessions.FirstValueMut().Target = borrowed(childID, ".local/share/hel/../parent-session")
	if state.Validate() == nil {
		t.Fatal("a traversing workspace validated")
	}
}

// `\` separates a bare SSH workspace only on a Windows host. On a POSIX host
// it is an ordinary file name character, so a stored workspace that holds one
// must keep validating.
func TestABareSshWorkspaceIsReadWithTheSeparatorsOfItsHost(t *testing.T) {
	template := func(os SshHostOs) TargetTemplate {
		return TargetTemplateSshBare{
			SSH:             SshConnection{Host: "builder", Os: os},
			Permissions:     PermissionModeGuardian,
			WorkspacePrefix: ".local/share/hel/workspaces",
		}
	}
	state := stateSampleState()
	id := state.Sessions.FirstValueMut().ID
	check := func(os SshHostOs, workspace string) bool {
		session := state.Sessions.FirstValueMut()
		settings := TargetRuntimeSettingsFromTemplate(template(os))
		session.TargetRuntime = &settings
		session.Target = TargetLocatorSshBare{Host: "builder", Workspace: workspace}
		return state.Validate() == nil
	}
	// POSIX: a backslash is part of a name, so `..` between two is not
	// traversal.
	if !check(SshHostOsPosix, `/srv/build\..\cache/`+id) {
		t.Error("a POSIX workspace with backslashes was refused")
	}
	// The last name is what follows the last `/`, not the last `\`.
	if check(SshHostOsPosix, `/srv/foo\`+id) {
		t.Error("a POSIX workspace ending in a backslash name was accepted")
	}
	if check(SshHostOsPosix, "/srv/../"+id) {
		t.Error("a traversing POSIX workspace was accepted")
	}
	// Windows: both separators count.
	if check(SshHostOsWindows, `C:\srv\build\..\cache\`+id) {
		t.Error("a traversing Windows workspace was accepted")
	}
	if !check(SshHostOsWindows, `C:\srv\workspaces\`+id) {
		t.Error("a Windows workspace was refused")
	}
	// A record with no runtime is a POSIX one.
	session := state.Sessions.FirstValueMut()
	session.TargetRuntime = nil
	session.Target = TargetLocatorSshBare{Host: "builder", Workspace: `/srv/build\..\cache/` + id}
	if err := state.Validate(); err != nil {
		t.Fatal(err)
	}
}

// A project path is absolute the way its host spells it: a Windows session's
// is a drive path, and a POSIX session's is not one, whatever the controller
// is.
func TestAProjectDirectoryIsAbsoluteInTheSpellingOfItsHost(t *testing.T) {
	state := stateSampleState()
	check := func(os *SshHostOs, directory string) bool {
		session := state.Sessions.FirstValueMut()
		session.TargetRuntime = nil
		if os != nil {
			settings := TargetRuntimeSettingsFromTemplate(TargetTemplateSshBare{
				SSH:             SshConnection{Host: "builder", Os: *os},
				Permissions:     PermissionModeGuardian,
				WorkspacePrefix: ".local/share/hel/workspaces",
			})
			session.TargetRuntime = &settings
		}
		session.ProjectDirectory = stateStr(directory)
		return state.Validate() == nil
	}
	posix, windows := SshHostOsPosix, SshHostOsWindows
	if !check(&windows, `C:\work\repo`) || !check(&windows, "C:/work/repo") {
		t.Error("a Windows drive path was refused")
	}
	if check(&windows, "/work/repo") {
		t.Error("a Windows project is a drive path")
	}
	if check(&windows, `relative\repo`) {
		t.Error("a relative Windows path was accepted")
	}
	if !check(&posix, "/work/repo") {
		t.Error("a POSIX path was refused")
	}
	// On a Windows controller a drive path is also a host path, which a POSIX
	// record may name; on any other it is not absolute.
	if runtime.GOOS != "windows" {
		if check(&posix, "C:/work/repo") || check(&posix, `C:\work\repo`) {
			t.Error("a drive path is not a POSIX path")
		}
		if check(nil, "C:/work/repo") {
			t.Error("a record with no runtime is POSIX")
		}
	}
}

func TestAwaitingInputIsAHandoffInsteadOfAnError(t *testing.T) {
	for _, reason := range []string{AwaitingInputStopReason, "AwaitingInput", "awaiting-input"} {
		if ClassifyPromptCompletion(reason) != PromptCompletionInputRequired {
			t.Fatal(reason)
		}
	}
	if ClassifyPromptCompletion("harness_inactive") != PromptCompletionError {
		t.Fatal("harness_inactive")
	}
}

// Launch finding R2-8: the dashboard titled a session with the full project
// path and its trailing slash ("/tmp/lab/project/ via fake"), while `mj new`
// titled it "project via fake". Both now use this.
// Hard-won: e7eb288e: Dashboard creation used a trailing-slash path title that differed from the CLI title.
func TestANewSessionIsTitledByItsDirectoryNameAndProfile(t *testing.T) {
	if title := DefaultSessionTitle(stateStr("/tmp/lab/project/"), "fixture", "fake"); title != "project via fake" {
		t.Fatal(title)
	}
	if title := DefaultSessionTitle(nil, "fixture", "fake"); title != "fixture via fake" {
		t.Fatal(title)
	}
}

// R2-8: until the harness names a dashboard session, its row showed the hex
// id. It shows the title the session was created with, as the API has since
// F-12; a rename or a harness title still wins.
// Hard-won: e7eb288e: Unnamed dashboard rows showed a hex id until the harness supplied a title.
func TestASessionNobodyNamedIsListedByTheTitleItWasCreatedWith(t *testing.T) {
	session := stateSampleSession()
	session.Title = "project via fake"
	session.ACPSessionTitle = nil
	session.SessionTitleOverride = nil
	if session.ListedTitle() != "project via fake" {
		t.Fatal(session.ListedTitle())
	}
	session.ACPSessionTitle = stateStr("Harness name")
	if session.ListedTitle() != "Harness name" {
		t.Fatal(session.ListedTitle())
	}
	session.SessionTitleOverride = stateStr("My name")
	if session.ListedTitle() != "My name" {
		t.Fatal(session.ListedTitle())
	}
	// A name that happens to equal the id is still a name.
	session.SessionTitleOverride = stateStr(session.ID)
	if session.ListedTitle() != session.ID {
		t.Fatal(session.ListedTitle())
	}
}

// A name a person typed beats one the harness generated, and neither is
// needed for the columns-only helper to agree with the record.
func TestATypedNameBeatsAHarnessNameAndTheColumnHelperAgrees(t *testing.T) {
	session := stateSampleSession()
	session.Title = "created with"
	session.SessionTitleOverride = nil
	session.ACPSessionTitle = nil
	if session.HasGivenName() {
		t.Fatal("given name without one")
	}
	if name, ok := session.GivenName(); ok {
		t.Fatal(name)
	}
	session.ACPSessionTitle = stateStr("Harness name")
	if name, ok := session.GivenName(); !ok || !session.HasGivenName() || name != "Harness name" {
		t.Fatal(name)
	}
	session.SessionTitleOverride = stateStr("Typed name")
	if name, _ := session.GivenName(); name != "Typed name" || session.ListedTitle() != "Typed name" {
		t.Fatal(name)
	}
	for _, c := range []struct{ titleOverride, acp *string }{
		{nil, nil},
		{nil, stateStr("Harness name")},
		{stateStr("Typed name"), nil},
		{stateStr("Typed name"), stateStr("Harness name")},
	} {
		session.SessionTitleOverride = c.titleOverride
		session.ACPSessionTitle = c.acp
		if ListedSessionTitle(session.ID, session.Title, c.titleOverride, c.acp) != session.ListedTitle() {
			t.Fatal(session.ListedTitle())
		}
	}
	if title := ListedSessionTitle("the-id", "  ", nil, nil); title != "the-id" {
		t.Fatal(title)
	}
}

func TestAMessageNamesASessionOnOneBoundedLine(t *testing.T) {
	session := stateSampleSession()
	session.SessionTitleOverride = nil
	session.ACPSessionTitle = nil
	session.Title = "Fix the parser\n\nThen the long tail of the prompt follows here, in paragraphs, until it runs well past the limit for a name in a message header."
	name := session.MessageName()
	if strings.Contains(name, "\n") || !strings.HasPrefix(name, "Fix the parser Then the long tail") ||
		!strings.HasSuffix(name, "…") || len([]rune(name)) > MessageNameChars {
		t.Fatalf("%q", name)
	}
	session.SessionTitleOverride = stateStr("Renamed")
	if session.MessageName() != "Renamed" {
		t.Fatal(session.MessageName())
	}
	// The creation title is stored as typed, so a terminal control in it
	// must not reach a message header.
	session.SessionTitleOverride = nil
	session.Title = "Copy \u001b]52;c;QQ==\u0007this"
	name = session.MessageName()
	if strings.ContainsFunc(name, unicode.IsControl) || !strings.HasPrefix(name, "Copy ") {
		t.Fatalf("%q", name)
	}
}

func TestActiveSessionsAllowCreationDefaultsButProtectTheirProfileInstallation(t *testing.T) {
	state := stateSampleState()
	before := stateSampleConfig()
	profileID := state.Sessions.Index("0123456789abcdef").LastProfile
	after := stateCloneConfig(before)
	after.Subagents.Straightforward = []SubagentChoice{{Model: "chosen"}}
	if err := state.ValidateSetupUpdate(&before, &after); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"harness", "home", "environment", "remove"} {
		changed := stateCloneConfig(after)
		profile := changed.Profiles[profileID]
		switch field {
		case "harness":
			profile.Kind = HarnessKindClaude
		case "home":
			profile.Home = "/different/home"
		case "environment":
			profile.Environment = EnvironmentFromMap(map[string]string{"NEW": "value"})
		}
		if field == "remove" {
			delete(changed.Profiles, profileID)
		} else {
			changed.Profiles[profileID] = profile
		}
		if state.ValidateSetupUpdate(&before, &changed) == nil {
			t.Fatal(field)
		}
	}
}

// statePolicyEqual is SubagentPolicy equality, where the zero mode is the
// default, native.
func statePolicyEqual(a, b SubagentPolicy) bool {
	if a.Mode == "" {
		a.Mode = SubagentPolicyNative
	}
	if b.Mode == "" {
		b.Mode = SubagentPolicyNative
	}
	return reflect.DeepEqual(a, b)
}

func TestSessionAndRememberedPolicyReadLegacySelectorAndBooleanJSON(t *testing.T) {
	both := &SubagentChoice{Model: "gpt-6-luna", Effort: stateStr("max")}
	mjolnir := SubagentPolicy{Mode: SubagentPolicyMjolnir}
	for _, c := range []struct {
		policy   string
		expected SubagentPolicy
	}{
		{`{"mode":"mjolnir", "model":"gpt-6-luna", "effort":"max"}`, SubagentPolicy{Mode: SubagentPolicyMjolnir, Straightforward: both, Subtle: both}},
		{`{"mode":"all_models"}`, mjolnir},
		{`{"mode":"native"}`, SubagentPolicy{Mode: SubagentPolicyNative}},
		{`{"mode":"none"}`, SubagentPolicy{Mode: SubagentPolicyNone}},
		{`{"mode":"single_model", "model":"chosen", "effort":"high"}`, mjolnir},
		{`{"mode":"single_model", "model":"chosen", "effort":"adaptive"}`, mjolnir},
		{`true`, mjolnir},
		{`false`, SubagentPolicy{Mode: SubagentPolicyNative}},
	} {
		session := stateSampleSession()
		encoded, _ := json.Marshal(session)
		var object map[string]json.RawMessage
		_ = json.Unmarshal(encoded, &object)
		object["subagents"] = json.RawMessage(c.policy)
		encoded, _ = json.Marshal(object)
		var loaded SessionRecord
		if err := json.Unmarshal(encoded, &loaded); err != nil {
			t.Fatalf("%s: %v", c.policy, err)
		}
		if loaded.Subagents == nil || !statePolicyEqual(*loaded.Subagents, c.expected) {
			t.Fatalf("%s: session policy = %+v", c.policy, loaded.Subagents)
		}

		encoded, _ = json.Marshal(stateSampleState())
		var stateObject map[string]json.RawMessage
		_ = json.Unmarshal(encoded, &stateObject)
		delete(stateObject, "last_subagent_policies")
		stateObject["last_subagent_policy"] = json.RawMessage(c.policy)
		encoded, _ = json.Marshal(stateObject)
		var state StateState
		if err := json.Unmarshal(encoded, &state); err != nil {
			t.Fatalf("%s: %v", c.policy, err)
		}
		if got := state.LastSubagentPolicyFor(""); !statePolicyEqual(got, c.expected) {
			t.Fatalf("%s: remembered policy = %+v", c.policy, got)
		}
	}
	for _, value := range []string{
		`{"version":` + itoa(uint64(StateVersion)) + `}`,
		`{"version":` + itoa(uint64(StateVersion)) + `,"last_subagent_policy":null}`,
	} {
		var state StateState
		if err := json.Unmarshal([]byte(value), &state); err != nil {
			t.Fatalf("%s: %v", value, err)
		}
		if got := state.LastSubagentPolicyFor("profile"); !statePolicyEqual(got, SubagentPolicy{}) {
			t.Fatalf("%s: %+v", value, got)
		}
	}
}

func TestCloseKindStateReadsExistingJSONAndSharesSnapshotOnClone(t *testing.T) {
	stored := `{"version": ` + itoa(uint64(StateVersion)) + `, "close_kinds": {"stopped": "suspend", "destroying": "close"}}`
	var original StateState
	if err := json.Unmarshal([]byte(stored), &original); err != nil {
		t.Fatal(err)
	}
	next := original
	if original.CloseKinds.GetShared("stopped") != next.CloseKinds.GetShared("stopped") {
		t.Fatal("a clone does not share its entries")
	}
	next.CloseKinds.Insert("destroying", CloseKindSuspend)
	if kind, _ := original.CloseKinds.Get("destroying"); kind != CloseKindClose {
		t.Fatalf("the original changed to %q", kind)
	}
	encoded, err := json.Marshal(original)
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	if got := string(decoded["close_kinds"]); got != `{"destroying":"close","stopped":"suspend"}` {
		t.Fatalf("close_kinds = %s", got)
	}
}

func TestOracleStateDiscardsLegacySessionAndPreferenceFields(t *testing.T) {
	session := stateSampleSession()
	session.Subagents = &SubagentPolicy{Mode: SubagentPolicyMjolnir}
	encoded, _ := json.Marshal(session)
	var object map[string]json.RawMessage
	_ = json.Unmarshal(encoded, &object)
	object["oracle"] = json.RawMessage(`false`)
	delete(object, "oracle_choice")
	encoded, _ = json.Marshal(object)
	var restored SessionRecord
	if err := json.Unmarshal(encoded, &restored); err != nil {
		t.Fatal(err)
	}
	if restored.OracleChoice != nil {
		t.Fatalf("choice = %v", restored.OracleChoice)
	}
	config := DefaultSubagentConfig()
	config.Oracle = []SubagentChoice{{Model: "advisor"}}
	if got := restored.EffectiveOracle(&config); len(got) != 1 || got[0].Model != "advisor" {
		t.Fatalf("legacy disabled session oracle choices = %v", got)
	}
	encoded, _ = json.Marshal(NewStateState())
	if strings.Contains(string(encoded), "last_oracle_choices") {
		t.Fatal(string(encoded))
	}
	var state StateState
	if err := json.Unmarshal([]byte(`{"last_oracle_choices":{"codex":false}}`), &state); err != nil {
		t.Fatal(err)
	}
	var move MoveSelection
	if err := json.Unmarshal([]byte(`{"session_id":"session","oracle":false}`), &move); err != nil {
		t.Fatal(err)
	}
}

func TestRememberedSubagentPolicyReadsLegacyPolicyObjectsAndProfileMaps(t *testing.T) {
	var old StateState
	if err := json.Unmarshal([]byte(`{
		"version": `+itoa(uint64(StateVersion))+`,
		"last_subagent_policy": {
			"mode": "mjolnir",
			"straightforward": {"model": "fast", "effort": "low"}
		}
	}`), &old); err != nil {
		t.Fatal(err)
	}
	if !statePolicyEqual(old.LastSubagentPolicyFor("profile-a"), old.LastSubagentPolicyFor("")) {
		t.Fatal("the legacy global policy is not the fallback")
	}
	if policy := old.LastSubagentPolicies[""]; !policy.UsesMjolnir() {
		t.Fatalf("%+v", policy)
	}

	var mapped StateState
	if err := json.Unmarshal([]byte(`{
		"version": `+itoa(uint64(StateVersion))+`,
		"last_subagent_policies": {
			"mode": {"mode": "none"},
			"profile-b": {"mode": "native"}
		}
	}`), &mapped); err != nil {
		t.Fatal(err)
	}
	if !statePolicyEqual(mapped.LastSubagentPolicyFor("mode"), SubagentPolicy{Mode: SubagentPolicyNone}) {
		t.Fatal("mode")
	}
	if !statePolicyEqual(mapped.LastSubagentPolicyFor("profile-b"), SubagentPolicy{Mode: SubagentPolicyNative}) {
		t.Fatal("profile-b")
	}
	if !statePolicyEqual(mapped.LastSubagentPolicyFor("unknown"), SubagentPolicy{}) {
		t.Fatal("unknown")
	}
}

func TestOperationOwnershipHidesIntermediateMoveStatesButNotOrdinaryLiveWork(t *testing.T) {
	moving := SessionTransitionKindMoving
	for _, state := range []SessionState{SessionStateStopped, SessionStateRunning, SessionStateDisconnected} {
		if kind, ok := SessionTransitionKindForSession(state, &moving); !ok || kind != SessionTransitionKindMoving {
			t.Errorf("%s with a move: got %q %v", state, kind, ok)
		}
		if kind, ok := SessionTransitionKindForSession(state, nil); ok {
			t.Errorf("%s without an operation: got %q", state, kind)
		}
	}
	if kind, ok := SessionStateCheckpointing.TransitionKind(); ok {
		t.Errorf("checkpointing: got %q", kind)
	}
	if kind, ok := SessionStateClosing.TransitionKind(); !ok || kind != SessionTransitionKindSuspending {
		t.Errorf("closing: got %q %v", kind, ok)
	}
}

func TestCloseFailurePrefixCoversEveryStop(t *testing.T) {
	words := SessionFailureClose.PrefixWords()
	if got := words.English(); got != "stopping the session did not finish" {
		t.Errorf("shared stop failure = %q", got)
	}
	// The migration and previously saved messages still use the old prefix.
	var saved l10n.Message
	if err := json.Unmarshal([]byte(`{"format":"the suspension did not finish"}`), &saved); err != nil {
		t.Fatal(err)
	}
	if got := saved.In(l10n.For("fr")); got != "la suspension ne s'est pas terminée" {
		t.Errorf("stored failure in French = %q", got)
	}
}

func TestStoredRecoveryAdviceStillTranslates(t *testing.T) {
	// A session failure saved before the entire command became an argument.
	const saved = "{\"format\":\"Destroy has already begun. Finish removing this session with `mj destroy --session %s`.\",\"args\":[{\"s\":\"session-1\"}]}"
	var words l10n.Message
	if err := json.Unmarshal([]byte(saved), &words); err != nil {
		t.Fatal(err)
	}
	if got := words.In(l10n.For("es")); got != "La destrucción ya comenzó. Termina de eliminar esta sesión con `mj destroy --session session-1`." {
		t.Errorf("stored failure in Spanish = %q", got)
	}
}

func TestUndersizedContainerIsAUserFacingRefusal(t *testing.T) {
	for _, size := range []SessionResourceAllocationContainer{
		{Cpus: 1, MemoryBytes: 4 << 30},
		{Cpus: 2, MemoryBytes: 3 << 30},
	} {
		// Older persisted allocations can still be loaded.
		if err := size.Validate(); err != nil {
			t.Fatal(err)
		}
		err := size.ValidateMinimumUsefulContainer()
		refusal, ok := RefusalOf(err)
		if !ok || refusal.Kind() != RefusalKindUnusable {
			t.Errorf("%+v: expected unusable refusal, got %v", size, err)
			continue
		}
		if code, _ := refusal.Code(); code != "container-size-too-small" {
			t.Errorf("%+v: refusal code = %q", size, code)
		}
	}
}

func TestResolveDefaultContainerSizePreservesPrecedenceAndClamping(t *testing.T) {
	size := func(cpus, memoryGiB uint64) HostContainerSize {
		return HostContainerSize{Cpus: cpus, MemoryBytes: memoryGiB << 30}
	}
	check := func(what string, defaults ContainerSizeDefaults, want HostContainerSize, source ContainerSizeSource) {
		t.Helper()
		got := ResolveDefaultContainerSize(defaults)
		if got.Size != want || got.Source != source {
			t.Fatalf("%s: got %+v (%s), want %+v (%s)", what, got.Size, got.Source, want, source)
		}
	}
	check("baseline", ContainerSizeDefaults{}, size(4, 8), ContainerSizeSourceBaseline)

	var template ContainerTemplate
	if err := json.Unmarshal([]byte(`{"cpus":"16","memory":"32768m"}`), &template); err != nil {
		t.Fatal(err)
	}
	configured := template.DefaultHostContainerSize()
	remembered, limits := size(6, 64), size(4, 48)
	bundle := size(24, 96)

	check("target", ContainerSizeDefaults{Target: configured}, size(16, 32), ContainerSizeSourceTarget)
	// A remembered row never beats a configured target or bundle size.
	check("target over remembered", ContainerSizeDefaults{Target: configured, Remembered: &remembered}, size(16, 32), ContainerSizeSourceTarget)
	check("bundle over target and remembered", ContainerSizeDefaults{Bundle: &bundle, Target: configured, Remembered: &remembered}, size(24, 96), ContainerSizeSourceBundle)
	check("remembered", ContainerSizeDefaults{Remembered: &remembered}, size(6, 64), ContainerSizeSourceRemembered)
	check("remembered clamped", ContainerSizeDefaults{Remembered: &remembered, Limits: &limits}, size(4, 48), ContainerSizeSourceRemembered)
	check("bundle clamped", ContainerSizeDefaults{Bundle: &bundle, Target: configured, Limits: &limits}, size(4, 48), ContainerSizeSourceBundle)
	zero := size(0, 0)
	check("zero limits", ContainerSizeDefaults{Bundle: &bundle, Limits: &zero}, HostContainerSize{Cpus: 1, MemoryBytes: 1}, ContainerSizeSourceBundle)
	if got, err := ParseContainerMemory("16Gi"); err != nil || got != 16<<30 {
		t.Fatalf("16Gi = %d, %v", got, err)
	}
	if got, err := ParseContainerMemory("8g"); err != nil || got != 8<<30 {
		t.Fatalf("8g = %d, %v", got, err)
	}
	if _, err := ParseContainerMemory("18446744073709551615g"); err == nil {
		t.Fatal("an overflowing limit parsed")
	}
}

// A secret-sourced target environment entry is recorded as its reference and
// resolved only when a launch asks, so the record never holds the secret, and
// a rotated or removed secret applies at the next launch.
func TestTargetRuntimeRecordsSecretReferencesAndResolvesThemOnlyPerLaunch(t *testing.T) {
	resolver := func(secret *string) SecretResolver {
		secrets := map[string]string{}
		if secret != nil {
			secrets["stored"] = *secret
		}
		return SecretResolverFixed(map[string]string{}, secrets)
	}
	decoded, err := UnmarshalTargetTemplateJSON([]byte(`{"kind":"local-podman","image":"test"}`))
	if err != nil {
		t.Fatal(err)
	}
	template, ok := decoded.(TargetTemplateLocalPodman)
	if !ok {
		t.Fatalf("decoded %#v", decoded)
	}
	first := "sk-first"
	template.ContainerTemplate.Environment = WithSecretResolver(resolver(&first), func() Environment {
		return EnvironmentFromSources(map[string]EnvironmentValue{
			"API_KEY": EnvironmentValueFromSecret{Value: "stored"},
			"MODE":    EnvironmentValueLiteral{Value: "fast"},
		})
	})
	runtime := TargetRuntimeSettingsFromTemplate(template)
	encoded, err := json.Marshal(runtime)
	if err != nil {
		t.Fatal(err)
	}
	stored := string(encoded)
	if strings.Contains(stored, "sk-first") {
		t.Fatal(stored)
	}
	if want := map[string]string{"MODE": "fast"}; !maps.Equal(runtime.Environment, want) {
		t.Fatalf("environment %v, want %v", runtime.Environment, want)
	}
	// A record read back from the store resolves the same way.
	var read TargetRuntimeSettings
	if err := json.Unmarshal([]byte(stored), &read); err != nil {
		t.Fatal(err)
	}
	launch := func(secret *string) (map[string]string, error) {
		type result struct {
			environment map[string]string
			err         error
		}
		got := WithSecretResolver(resolver(secret), func() result {
			environment, err := read.LaunchEnvironment()
			return result{environment, err}
		})
		return got.environment, got.err
	}
	mustLaunch := func(secret string) map[string]string {
		t.Helper()
		environment, err := launch(&secret)
		if err != nil {
			t.Fatal(err)
		}
		return environment
	}
	if got := mustLaunch("sk-first")["API_KEY"]; got != "sk-first" {
		t.Fatalf("API_KEY = %q", got)
	}
	if got := mustLaunch("sk-rotated")["API_KEY"]; got != "sk-rotated" {
		t.Fatalf("API_KEY = %q", got)
	}
	if got := mustLaunch("sk-rotated")["MODE"]; got != "fast" {
		t.Fatalf("MODE = %q", got)
	}
	_, err = launch(nil)
	if err == nil {
		t.Fatal("a removed secret resolved")
	}
	if message := err.Error(); !strings.Contains(message, "API_KEY") || !strings.Contains(message, "stored") {
		t.Fatal(message)
	}
	// A record written before references were recorded has no such field.
	legacyText := strings.ReplaceAll(stored, `"environment_references"`, `"unrelated"`)
	var legacy TargetRuntimeSettings
	if err := json.Unmarshal([]byte(legacyText), &legacy); err != nil {
		t.Fatal(err)
	}
	if len(legacy.EnvironmentReferences) != 0 {
		t.Fatalf("%v", legacy.EnvironmentReferences)
	}
}

// A sub-agent records no checkout of its own: it works in its owner's.
// Strict validation must judge it by that checkout, not demand a configured
// bundle for a parent that is a plain project directory.
func TestStrictValidationJudgesABorrowedSubAgentByItsOwnersCheckout(t *testing.T) {
	config := stateSampleConfig()
	clear(config.Bundles)
	parent := stateCheckoutSession("raw-parent")
	parent.Project = nil
	parent.ProjectDirectory = stateStr("/work/plain-directory")
	child := stateCheckoutSession("raw-child")
	child.Project = nil
	child.ProjectDirectory = nil
	state := NewStateState()
	state.Sessions.Insert(parent.ID, parent)
	state.Sessions.Insert(child.ID, child)
	state.EnvironmentOwners.Insert(parent.ID, parent.ID)
	state.EnvironmentOwners.Insert(child.ID, parent.ID)
	state.Subagents.Insert(child.ID, SubagentMetadata{
		Kind:             SubagentKindWorker,
		ChildSessionID:   child.ID,
		ParentSessionID:  parent.ID,
		TaskName:         "Borrow checkout",
		ProfileID:        child.LastProfile,
		Model:            nil,
		Effort:           nil,
		WorkingDirectory: "",
		RequestKey:       "request",
		CreatedAt:        child.CreatedAt,
		NoticedTurn:      nil,
		HandbackTool:     false,
		Orchestrator:     false,
		ReportedFinish:   nil,
	})
	if err := state.ValidateAgainstConfig(&config); err != nil {
		t.Fatal(err)
	}
	// The record alone cannot name the borrowed checkout.
	if _, ok := child.ConfigurationIssue(&config); !ok {
		t.Fatal("the record alone reported no configuration issue")
	}
}

func TestAManagedCheckoutDirectoryKeepsPosixSeparators(t *testing.T) {
	worktree := ManagedWorktree{
		Kind:                   ManagedCheckoutKindClone,
		SourceProjectDirectory: "/srv/repo/packages/app",
		SourceRepository:       "/srv/repo",
		WorktreeRoot:           "/srv/repo/.mj/clones/s1",
		Branch:                 "main",
		Target:                 ManagedWorktreeTargetSsh{Destination: "dev@example.test", SSHArgs: []string{}},
		BaseCommit:             nil,
	}
	directory, ok := worktree.CheckoutDirectory()
	if !ok {
		t.Fatal("no checkout directory")
	}
	if got := Text(directory); got != "/srv/repo/.mj/clones/s1/packages/app" {
		t.Fatalf("checkout directory %q", got)
	}
}

func TestWithCurrentSSHOptionsKeepsRecordedMachineFingerprint(t *testing.T) {
	settings := func(key string) TargetRuntimeSettings {
		return TargetRuntimeSettingsFromTemplate(TargetTemplateSshPodman{SSH: SshConnection{Host: "builder", IdentityFile: &key}})
	}
	current := settings("new")
	current.MachineFingerprint = strings.Repeat("b", 64)
	for _, fingerprint := range []string{"", strings.Repeat("a", 64)} {
		recorded := settings("old")
		recorded.MachineFingerprint = fingerprint
		data, err := json.Marshal(recorded)
		if err != nil {
			t.Fatal(err)
		}
		if fingerprint == "" && strings.Contains(string(data), "machine_fingerprint") {
			t.Fatalf("legacy settings wrote a fingerprint: %s", data)
		}
		var restored TargetRuntimeSettings
		if err := json.Unmarshal(data, &restored); err != nil {
			t.Fatal(err)
		}
		refreshed := restored.WithCurrentSSHOptions(&current)
		if refreshed == nil || refreshed.MachineFingerprint != fingerprint {
			t.Fatalf("refresh with recorded fingerprint %q gave %+v", fingerprint, refreshed)
		}
	}
}

func TestTargetRuntimeFollowsTheRecordedMachineWhenItsTemplateIsGone(t *testing.T) {
	machineID, err := NewMachineID("builder")
	if err != nil {
		t.Fatal(err)
	}
	ssh := func(key string) SshConnection {
		user := "dev"
		return SshConnection{
			Host:         "builder.test",
			User:         &user,
			IdentityFile: &key,
			ExtraArgs:    []string{"-p", "2222"},
		}
	}
	machine := func(key string) Machine {
		return MachineSsh{SSH: ssh(key), WorkspacePrefix: DefaultWorkspacePrefix}
	}
	template, err := UnmarshalTargetTemplateJSON([]byte(`{
		"kind": "ssh-podman", "host": "builder.test", "user": "dev",
		"identity_file": "/keys/old", "extra_args": ["-p", "2222"], "image": "test"
	}`))
	if err != nil {
		t.Fatal(err)
	}
	frozen := TargetRuntimeSettingsFromTemplate(template)
	// The runtime's template was deleted, so only the machine can refresh it.
	config := DefaultConfig()
	config.Machines[machineID] = machine("/keys/old")
	identity := func(config *Config) *string {
		settings, err := TargetRuntimeSettingsFor("session", "deleted-template", &machineID, nil, &frozen, config)
		if err != nil {
			t.Fatal(err)
		}
		connection, ok := settings.Connection.(TargetConnectionSsh)
		if !ok {
			t.Fatalf("expected an SSH connection, found %#v", settings.Connection)
		}
		return connection.SSH.IdentityFile
	}
	if got := identity(&config); got == nil || *got != "/keys/old" {
		t.Fatalf("identity %v", got)
	}

	config.Machines[machineID] = machine("/keys/new")
	if got := identity(&config); got == nil || *got != "/keys/new" {
		t.Fatalf("identity %v", got)
	}

	delete(config.Machines, machineID)
	if got := identity(&config); got == nil || *got != "/keys/old" {
		t.Fatalf("a machine that is gone leaves the frozen settings: %v", got)
	}

	// The template now names the same host with another key. While the
	// recorded machine reaches the placement it answers, even when its own
	// options have not changed since the placement was frozen.
	repointed, err := UnmarshalTargetTemplateJSON([]byte(`{
		"kind": "ssh-podman", "host": "builder.test", "user": "dev",
		"identity_file": "/keys/other", "extra_args": ["-p", "2222"], "image": "test"
	}`))
	if err != nil {
		t.Fatal(err)
	}
	config.Targets["deleted-template"] = repointed
	if got := identity(&config); got == nil || *got != "/keys/other" {
		t.Fatalf("with no machine, the template refreshes the placement: %v", got)
	}
	config.Machines[machineID] = machine("/keys/old")
	if got := identity(&config); got == nil || *got != "/keys/old" {
		t.Fatalf("a machine that reaches the placement is not overridden by the template: %v", got)
	}
}

func TestTargetRuntimeSettingsForDoesNotCrossEc2Operations(t *testing.T) {
	t.Setenv("MJOLNIR_CONFIG", filepath.Join(t.TempDir(), "config.toml"))
	root := Ec2RecordsDir()
	opOld := "11111111111111111111111111111111"
	opNew := "22222222222222222222222222222222"
	keyOld := filepath.Join(root, opOld, "id_ed25519")
	keyNew := filepath.Join(root, opNew, "id_ed25519")
	keyManual := filepath.Join(t.TempDir(), "rotated_id_ed25519")
	host := "198.51.100.10"
	user := "ubuntu"

	runtime := TargetRuntimeSettings{
		Kind: "ssh-podman",
		Connection: TargetConnectionSsh{SSH: SshConnection{
			Host:         host,
			User:         &user,
			IdentityFile: &keyOld,
			ExtraArgs:    []string{"-o", "IdentitiesOnly=yes"},
		}},
		ExecutionPolicy: ExecutionPolicyUnconstrained,
	}
	locator := TargetLocatorSshPodman{Host: host, ContainerID: "c1", WorkspaceStorage: PodmanWorkspaceLocatorContainerLayer{}}
	machineID := MachineID("spot-box")
	machine := func(key string, extra ...string) MachineSsh {
		return MachineSsh{SSH: SshConnection{Host: host, User: &user, IdentityFile: &key, ExtraArgs: extra}}
	}
	template := func(key string, extra ...string) TargetTemplate {
		return TargetTemplateSshPodman{
			SSH:               SshConnection{Host: host, User: &user, IdentityFile: &key, ExtraArgs: extra},
			ContainerTemplate: ContainerTemplate{Image: "test"},
		}
	}
	resolve := func(cfg *Config, mid *MachineID) *TargetRuntimeSettings {
		t.Helper()
		got, err := TargetRuntimeSettingsFor("s1", "spot-box", mid, locator, &runtime, cfg)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}

	// Reusing the same host name AND Elastic IP for a new EC2 operation must
	// never substitute the replacement operation's SSH key via machine or
	// template fallback, and MachineHostsPlacement must return false.
	cfg := DefaultConfig()
	cfg.Machines[machineID] = machine(keyNew, "-o", "IdentitiesOnly=yes")
	cfg.Targets["spot-box"] = template(keyNew, "-o", "IdentitiesOnly=yes")
	if MachineHostsPlacement(cfg.Machines[machineID], &host, &runtime) {
		t.Fatalf("MachineHostsPlacement matched a different EC2 operation")
	}
	for _, mid := range []*MachineID{&machineID, nil} {
		got := resolve(&cfg, mid)
		ssh := got.Connection.(TargetConnectionSsh).SSH
		if ssh.IdentityFile == nil || *ssh.IdentityFile != keyOld {
			t.Fatalf("different EC2 operation substituted key (mid=%v): got %v, want %s", mid, ssh.IdentityFile, keyOld)
		}
	}

	// Same EC2 operation at the same host/user/port refreshes extra args.
	cfg.Machines[machineID] = machine(keyOld, "-o", "IdentitiesOnly=yes", "-o", "ServerAliveInterval=30")
	if !MachineHostsPlacement(cfg.Machines[machineID], &host, &runtime) {
		t.Fatalf("MachineHostsPlacement rejected the same EC2 operation")
	}
	gotSame := resolve(&cfg, &machineID).Connection.(TargetConnectionSsh).SSH
	if !slices.Contains(gotSame.ExtraArgs, "ServerAliveInterval=30") {
		t.Fatalf("same EC2 operation did not refresh ExtraArgs: %v", gotSame.ExtraArgs)
	}

	// A hand-added non-EC2 machine at the reused address (with or without a
	// copied UserKnownHostsFile option) names no EC2 operation and must never
	// substitute its key onto an old EC2 placement.
	knownHostsArg := "UserKnownHostsFile=" + filepath.Join(root, opOld, "known_hosts")
	for _, extra := range [][]string{nil, {"-o", knownHostsArg}, {"-o", "UserKnownHostsFile=/etc/ssh/known_hosts " + filepath.Join(root, opOld, "known_hosts")}} {
		cfg.Machines[machineID] = machine(keyManual, extra...)
		cfg.Targets["spot-box"] = template(keyManual, extra...)
		if op, ok := Ec2OperationOf(cfg.Machines[machineID].(MachineSsh).SSH); ok {
			t.Fatalf("non-EC2 key inferred EC2 operation %q (extra=%v)", op, extra)
		}
		if MachineHostsPlacement(cfg.Machines[machineID], &host, &runtime) {
			t.Fatalf("MachineHostsPlacement matched a non-EC2 machine at reused address (extra=%v)", extra)
		}
		for _, mid := range []*MachineID{&machineID, nil} {
			got := resolve(&cfg, mid).Connection.(TargetConnectionSsh).SSH
			if got.IdentityFile == nil || *got.IdentityFile != keyOld {
				t.Fatalf("non-EC2 host at reused address substituted key (mid=%v, extra=%v): got %v, want %s", mid, extra, got.IdentityFile, keyOld)
			}
		}
	}

	// Symmetrically, a plain SSH placement must not adopt a new EC2 operation's
	// key at a reused address.
	plainRuntime := runtime
	plainRuntime.Connection = TargetConnectionSsh{SSH: SshConnection{Host: host, User: &user, IdentityFile: &keyManual}}
	cfg.Machines[machineID] = machine(keyNew, "-o", "IdentitiesOnly=yes")
	cfg.Targets["spot-box"] = template(keyNew, "-o", "IdentitiesOnly=yes")
	if MachineHostsPlacement(cfg.Machines[machineID], &host, &plainRuntime) {
		t.Fatalf("MachineHostsPlacement matched an EC2 machine onto a plain SSH placement")
	}
	gotPlain, err := TargetRuntimeSettingsFor("s1", "spot-box", &machineID, locator, &plainRuntime, &cfg)
	if err != nil {
		t.Fatal(err)
	}
	if ssh := gotPlain.Connection.(TargetConnectionSsh).SSH; ssh.IdentityFile == nil || *ssh.IdentityFile != keyManual {
		t.Fatalf("EC2 host substituted key onto plain SSH placement: got %v, want %s", ssh.IdentityFile, keyManual)
	}
}

// Hard-won: #1852: `mj simple` launches failed because a session record with a review choice did not decode.
func TestSessionRecordRoundTripsItsReviewChoice(t *testing.T) {
	reviewers := []SubagentChoice{}
	for _, review := range []SessionReview{SessionReviewOff{}, SessionReviewPush{Reviewers: &reviewers}, SessionReviewInherit{Reviewers: &reviewers}} {
		record := SessionRecord{
			ID: "review", WorkspaceID: DefaultWorkspaceID, HarnessKind: HarnessKindCodex, LastProfile: "codex", BundleID: "bundle",
			TargetTemplateID: "local", State: SessionStateStopped, CreatedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z",
			Review: &review,
		}
		encoded, err := json.Marshal(&record)
		if err != nil {
			t.Fatal(err)
		}
		var decoded SessionRecord
		if err := json.Unmarshal(encoded, &decoded); err != nil {
			t.Fatalf("%T: %v", review, err)
		}
		if decoded.Review == nil || !reflect.DeepEqual(*decoded.Review, review) {
			t.Fatalf("review %#v, want %#v", decoded.Review, review)
		}
	}
	record := SessionRecord{
		ID: "none", WorkspaceID: DefaultWorkspaceID, HarnessKind: HarnessKindCodex, LastProfile: "codex", BundleID: "bundle",
		TargetTemplateID: "local", State: SessionStateStopped, CreatedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z",
	}
	encoded, err := json.Marshal(&record)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), `"review"`) {
		t.Fatalf("an absent review was written: %s", encoded)
	}
	for name, body := range map[string]string{
		"omitted": string(encoded),
		"null":    strings.Replace(string(encoded), `"id":"none"`, `"id":"none","review":null`, 1),
	} {
		var decoded SessionRecord
		if err := json.Unmarshal([]byte(body), &decoded); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if decoded.Review != nil {
			t.Fatalf("%s: review %#v, want none", name, decoded.Review)
		}
	}
}

func TestManagedCheckoutWindowsPathComparison(t *testing.T) {
	relative, inside := managedCheckoutStripPrefix(`C:\Src\Repo\Pkg\App`, `c:/src/repo`, true)
	if !inside || !slices.Equal(relative, []string{"Pkg", "App"}) {
		t.Fatalf("relative = %q, inside = %v", relative, inside)
	}
	if !managedCheckoutPathEqual(`C:\Src\Repo\Pkg`, `c:/src/repo/Pkg`, true) {
		t.Fatal("mixed-case mixed-separator Windows paths should compare equal")
	}
	if managedCheckoutPathEqual(`C:\Src\Repo\Pkg`, `c:/src/repo/Other`, true) {
		t.Fatal("different Windows directory names should not compare equal")
	}
	if !ManagedCheckoutPathStartsWith(ManagedWorktreeTargetSsh{Destination: "dev@example.test"}, `/srv/repo/.mj/clones/s1`, `/srv/repo`) {
		t.Fatal("POSIX managed checkout path should start with its repository")
	}
}

func TestAManagedCheckoutOnTheControllersMachineUsesItsOwnPathRules(t *testing.T) {
	const id = "0123456789abcdef0123456789abcdef"
	if runtime.GOOS == "windows" {
		for _, tc := range []struct {
			source, repository, root, want string
		}{
			{
				source:     `C:\Users\x\repo\packages\app`,
				repository: `C:\Users\x\repo`,
				root:       `C:\Users\x\repo\.mj\clones\` + id,
				want:       `C:\Users\x\repo\.mj\clones\` + id + `\packages\app`,
			},
			{
				source:     `c:/users/x/repo\packages\app`,
				repository: `C:/Users/x/repo`,
				root:       `c:\users\x\repo/.mj/clones/` + id,
				want:       `c:\users\x\repo/.mj/clones/` + id + `\packages\app`,
			},
			{
				source:     `\\server\share\repo\packages\app`,
				repository: `\\server\share\repo`,
				root:       `\\server\share\repo\.mj\clones\` + id,
				want:       `\\server\share\repo\.mj\clones\` + id + `\packages\app`,
			},
		} {
			worktree := ManagedWorktree{
				Kind:                   ManagedCheckoutKindClone,
				SourceProjectDirectory: tc.source,
				SourceRepository:       tc.repository,
				WorktreeRoot:           tc.root,
				Branch:                 "main",
				Target:                 ManagedWorktreeTargetLocal{},
			}
			if err := worktree.validate(id, nil); err != nil {
				t.Errorf("validate(%q, %q, %q): %v", tc.source, tc.repository, tc.root, err)
			}
			stored := tc.want
			if err := worktree.validate(id, &stored); err != nil {
				t.Errorf("validate with stored project directory: %v", err)
			}
			directory, ok := worktree.CheckoutDirectory()
			if !ok || directory != tc.want {
				t.Errorf("CheckoutDirectory() = %q, %v; want %q", directory, ok, tc.want)
			}
			encoded, err := json.Marshal(worktree)
			if err != nil {
				t.Fatal(err)
			}
			var decoded ManagedWorktree
			if err := json.Unmarshal(encoded, &decoded); err != nil {
				t.Fatal(err)
			}
			if err := decoded.validate(id, nil); err != nil {
				t.Errorf("round-tripped record: %v", err)
			}
		}
		bad := ManagedWorktree{
			Kind:                   ManagedCheckoutKindClone,
			SourceProjectDirectory: `C:\Users\x\repo\..\elsewhere`,
			SourceRepository:       `C:\Users\x\repo`,
			WorktreeRoot:           `C:\Users\x\repo\.mj\clones\` + id,
			Branch:                 "main",
			Target:                 ManagedWorktreeTargetLocal{},
		}
		if err := bad.validate(id, nil); err == nil {
			t.Fatal("a local managed checkout with .. validated")
		}
		return
	}
	worktree := ManagedWorktree{
		Kind:                   ManagedCheckoutKindClone,
		SourceProjectDirectory: "/srv/repo/packages/app",
		SourceRepository:       "/srv/repo",
		WorktreeRoot:           "/srv/repo/.mj/clones/" + id,
		Branch:                 "main",
		Target:                 ManagedWorktreeTargetLocal{},
	}
	if err := worktree.validate(id, nil); err != nil {
		t.Fatal(err)
	}
	sshWorktree := worktree
	sshWorktree.Target = ManagedWorktreeTargetSsh{Destination: "dev@example.test"}
	if err := sshWorktree.validate(id, nil); err != nil {
		t.Fatalf("SSH managed checkout: %v", err)
	}
}

func TestManagedCloneSupportRefusesOnlyWindowsOverSSH(t *testing.T) {
	posixSSH := TargetTemplateSshBare{SSH: SshConnection{Host: "linux.test", Os: SshHostOsPosix}}
	windowsSSH := TargetTemplateSshBare{SSH: SshConnection{Host: "win.test", Os: SshHostOsWindows}}
	if !ManagedCloneSupported(posixSSH) || ManagedCloneSupported(windowsSSH) {
		t.Fatalf("SSH support: posix=%v windows=%v", ManagedCloneSupported(posixSSH), ManagedCloneSupported(windowsSSH))
	}
	if !ManagedCloneSupported(TargetTemplateLocalBare{}) {
		t.Fatal("a local bare target must support managed clones")
	}
	if !TargetsTargetTemplateManagedCloneSupported(&TargetsTargetTemplate{Kind: TargetsTargetTemplateLocalBare}) {
		t.Fatal("a local bare execution target must support managed clones")
	}
	if TargetsTargetTemplateManagedCloneSupported(&TargetsTargetTemplate{
		Kind: TargetsTargetTemplateSshBare,
		SSH:  &SshTarget{Destination: "win.test", Os: SshHostOsWindows},
	}) {
		t.Fatal("a Windows SSH execution target must refuse managed clones")
	}
}

// Every state is worded in every catalog: a state Words does not name, or a
// catalog without its entry, would leave the wire spelling in a translated
// sentence.
func TestEverySessionStateIsWordedInEveryLanguage(t *testing.T) {
	for _, state := range []SessionState{
		SessionStateProvisioning, SessionStateStartupCleanup, SessionStateRunning,
		SessionStateDisconnected, SessionStateCheckpointing, SessionStateClosing,
		SessionStateDestroying, SessionStateStopped, SessionStateParked,
		SessionStateLost, SessionStateError, SessionStateDestroyedWithDataLoss,
	} {
		if _, stored := SessionStateFromStored(state.AsStr()); !stored {
			t.Fatalf("%s is not a stored spelling", state.AsStr())
		}
		if got := state.Words().English(); got != state.AsStr() {
			t.Errorf("%s: English = %q", state.AsStr(), got)
		}
		for _, language := range l10n.Languages() {
			if language == l10n.English {
				continue
			}
			if got := state.Words().In(l10n.For(language)); got == state.AsStr() || got == "" {
				t.Errorf("%s in %s = %q", state.AsStr(), language, got)
			}
		}
	}
}

// A removed SSH machine stays removed when another configured machine shares
// its host name but certainly logs in as another user or on another port:
// the session's recorded access settings, not the locator's host alone, say
// where it runs. A user or port that only one side states may be what
// ~/.ssh/config gives the other, and a spelling this does not read (quoted,
// clustered, a service name, a % token) or a changed option that may move
// the connection (HostName) proves nothing, so such a machine may be the
// removed one renamed. Without recorded access settings only the host is
// known, which cannot prove removal either.
func TestPlacementNoLongerConfiguredComparesTheRecordedLoginAndPort(t *testing.T) {
	t.Setenv("MJOLNIR_CONFIG", filepath.Join(t.TempDir(), "config.toml"))
	removedID, err := NewMachineID("box")
	if err != nil {
		t.Fatal(err)
	}
	otherID, err := NewMachineID("other")
	if err != nil {
		t.Fatal(err)
	}
	const host = "box.example.test"
	alice, bob := "alice", "bob"
	keyOld := filepath.Join(Ec2RecordsDir(), "11111111111111111111111111111111", "id_ed25519")
	keyNew := filepath.Join(Ec2RecordsDir(), "22222222222222222222222222222222", "id_ed25519")
	ssh := func(user *string, key *string, args ...string) SshConnection {
		return SshConnection{Host: host, User: user, IdentityFile: key, ExtraArgs: args}
	}
	for _, c := range []struct {
		name            string
		recorded, other SshConnection
		removed         bool
	}{
		{"another user", ssh(&alice, nil), ssh(&bob, nil), true},
		{"another user by -l", ssh(&alice, nil), ssh(nil, nil, "-l", "bob"), true},
		{"a recorded -l over the destination's user", ssh(&alice, nil, "-l", "bob"), ssh(&alice, nil), true},
		{"another port", ssh(nil, nil, "-p", "2222"), ssh(nil, nil, "-p", "22"), true},
		{"another port by -o", ssh(nil, nil, "-o", "Port=2222"), ssh(nil, nil, "-p22"), true},
		{"another port after access options", ssh(nil, nil, "-vv", "-o", "ServerAliveInterval=30", "-p", "2222"), ssh(nil, nil, "-i", "-p", "-p", "22"), true},
		{"another port behind a clustered flag", ssh(nil, nil, "-vp2222"), ssh(nil, nil, "-p", "22"), true},
		{"another port after an option with digits", ssh(nil, nil, "-o", "ForwardX11=no", "-p", "2222"), ssh(nil, nil, "-o", "ForwardX11=no", "-p", "22"), true},
		{"another port behind the same config file", ssh(nil, nil, "-F", "cfg", "-p", "2222"), ssh(nil, nil, "-F", "cfg", "-p", "22"), true},
		{"renamed with the port written out", ssh(nil, nil), ssh(nil, nil, "-p", "22"), false},
		{"renamed with another port only the machine states", ssh(nil, nil), ssh(nil, nil, "-p2222"), false},
		{"renamed with the port spelled 022", ssh(nil, nil, "-p", "022"), ssh(nil, nil, "-p", "22"), false},
		{"renamed with a quoted port", ssh(nil, nil, "-o", `Port="2222"`), ssh(nil, nil, "-p", "22"), false},
		{"renamed with a port service name", ssh(nil, nil, "-p", "ssh"), ssh(nil, nil, "-p", "2222"), false},
		{"renamed with -p clustered", ssh(nil, nil, "-4p", "2222", "-p", "22"), ssh(nil, nil, "-p", "2222"), false},
		{"renamed with another HostName", ssh(nil, nil, "-o", "HostName=a", "-p", "2222"), ssh(nil, nil, "-o", "HostName=b", "-p", "22"), false},
		{"renamed with the user written out", ssh(nil, nil), ssh(&alice, nil), false},
		{"renamed with the user given by -l", ssh(&alice, nil), ssh(nil, nil, "-l", "alice"), false},
		{"renamed with the user given by -o", ssh(&alice, nil), ssh(nil, nil, "-o", "User=alice"), false},
		{"renamed with a quoted user", ssh(&alice, nil), ssh(nil, nil, "-o", `User="alice"`), false},
		{"renamed with a -l that overrides the user", ssh(&alice, nil, "-l", "bob"), ssh(&bob, nil), false},
		{"renamed with a user in other case", ssh(nil, nil, "-l", "Alice"), ssh(&alice, nil), false},
		{"renamed with a user token", ssh(&bob, nil, "-o", "User=%r"), ssh(&alice, nil), false},
		{"renamed with an escaped domain user", ssh(nil, nil, "-l", `DOMAIN\alice`), ssh(nil, nil, "-o", `User=DOMAIN\\alice`), false},
		{"renamed with another EC2 key", ssh(&alice, &keyOld), ssh(&alice, &keyNew), false},
		{"renamed with other options", ssh(&alice, &keyOld, "-p", "2222"), ssh(&alice, &keyOld, "-o", "ServerAliveInterval=30", "-p2222"), false},
	} {
		session := SessionRecord{
			State:         SessionStateRunning,
			MachineID:     &removedID,
			Target:        TargetLocatorSshBare{Host: host, Workspace: "/workspace/s1"},
			TargetRuntime: &TargetRuntimeSettings{Kind: TargetTemplateSshBare{}.KindName(), Connection: TargetConnectionSsh{SSH: c.recorded}},
		}
		config := DefaultConfig()
		config.Machines[otherID] = MachineSsh{SSH: c.other}
		if got := PlacementNoLongerConfigured(session.Target, session.MachineID, session.TargetRuntime, &config); got != c.removed {
			t.Errorf("%s: PlacementNoLongerConfigured = %v, want %v", c.name, got, c.removed)
		}
		if got := session.HasLiveCheckout(&config); got == c.removed {
			t.Errorf("%s: HasLiveCheckout = %v, want %v", c.name, got, !c.removed)
		}
		if c.name == "another user" {
			if PlacementNoLongerConfigured(session.Target, session.MachineID, nil, &config) {
				t.Error("a placement without recorded access settings proved removal from its host name")
			}
		}
	}
}

// An execution plan's SSH target proves its machine was removed only by the
// same evidence a session placement uses: the machine id is gone and no
// configured SSH machine may be it renamed. A login or port that certainly
// differs proves removal, one that is merely unstated on a side does not, and
// a missing, empty or local machine identity never does. The destination may
// hold the user, and so may a configured machine's host.
func TestSSHMachineNoLongerConfiguredSeparatesUncertainFromCertainlyDifferentPlaces(t *testing.T) {
	t.Setenv("MJOLNIR_CONFIG", filepath.Join(t.TempDir(), "config.toml"))
	removedID, err := NewMachineID("box")
	if err != nil {
		t.Fatal(err)
	}
	otherID, err := NewMachineID("other")
	if err != nil {
		t.Fatal(err)
	}
	emptyID, localID := MachineID(""), MachineID(LocalMachineID)
	const host = "box.example.test"
	alice, bob := "alice", "bob"
	ptr := func(connection SshConnection) *SshConnection { return &connection }
	machine := func(host string, user *string, args ...string) SshConnection {
		return SshConnection{Host: host, User: user, ExtraArgs: args}
	}
	for _, c := range []struct {
		name    string
		target  *SshTarget
		id      *MachineID
		other   *SshConnection
		removed bool
	}{
		{"no machine configured on the host", &SshTarget{Destination: host}, &removedID, nil, true},
		{"another host", &SshTarget{Destination: host}, &removedID, ptr(machine("else.example.test", nil)), true},
		{"another user in the destination", &SshTarget{Destination: "alice@" + host}, &removedID, ptr(machine(host, &bob)), true},
		{"another port", &SshTarget{Destination: host, SSHArgs: []string{"-p", "2222"}}, &removedID, ptr(machine(host, nil, "-p", "22")), true},
		{"a host that holds another user", &SshTarget{Destination: "alice@" + host}, &removedID, ptr(machine("bob@"+host, nil)), true},
		{"the same place", &SshTarget{Destination: host}, &removedID, ptr(machine(host, nil)), false},
		{"renamed with the user written out", &SshTarget{Destination: host}, &removedID, ptr(machine(host, &alice)), false},
		{"renamed with the user in the destination", &SshTarget{Destination: "alice@" + host}, &removedID, ptr(machine(host, nil)), false},
		{"renamed with the user in the machine's host", &SshTarget{Destination: "alice@" + host}, &removedID, ptr(machine("alice@"+host, nil)), false},
		{"renamed with the port only the machine states", &SshTarget{Destination: host}, &removedID, ptr(machine(host, nil, "-p2222")), false},
		{"a missing machine id", &SshTarget{Destination: host}, nil, nil, false},
		{"an empty machine id", &SshTarget{Destination: host}, &emptyID, nil, false},
		{"the local machine", &SshTarget{Destination: host}, &localID, nil, false},
		{"a missing target", nil, &removedID, nil, false},
	} {
		config := DefaultConfig()
		if c.other != nil {
			config.Machines[otherID] = MachineSsh{SSH: *c.other}
		}
		if got := SSHMachineNoLongerConfigured(c.target, c.id, &config); got != c.removed {
			t.Errorf("%s: SSHMachineNoLongerConfigured = %v, want %v", c.name, got, c.removed)
		}
	}
	config := DefaultConfig()
	config.Machines[removedID] = MachineSsh{SSH: machine("else.example.test", nil)}
	if SSHMachineNoLongerConfigured(&SshTarget{Destination: host}, &removedID, &config) {
		t.Error("a machine still configured under its id was reported removed")
	}
}

func TestSSHDestinationLabelUsesOnlyExplicitUserAndPort(t *testing.T) {
	for _, test := range []struct {
		target SshTarget
		want   string
	}{
		{SshTarget{Destination: "builder", SSHArgs: []string{"-i", "private-key"}}, "builder"},
		{SshTarget{Destination: "ops@builder", SSHArgs: []string{"-o", "Port=2222", "-p2223"}}, "ops@builder:2222"},
		{SshTarget{Destination: "2001:db8::1", SSHArgs: []string{"-l", "ops", "-6p2222"}}, "ops@[2001:db8::1]:2222"},
	} {
		if got := test.target.DestinationLabel(); got != test.want {
			t.Errorf("destination label = %q, want %q", got, test.want)
		}
	}
}

// Refreshing recorded SSH settings from the machine keeps the recorded
// host and user, which the placement's locator names, and takes how to
// connect from the machine, only when both give ssh the same destination.
// A host that holds the user (`bob@box`) is the same destination as that
// user and host, so a rotated key follows. A login moved between the user
// and -l is another destination text, so nothing follows it, and the
// address family is no reason to call two destinations one.
func TestRefreshedSSHSettingsKeepTheRecordedDestination(t *testing.T) {
	bob, alice := "bob", "alice"
	kind := TargetTemplateSshBare{}.KindName()
	refresh := func(recorded, now SshConnection) map[string]*TargetRuntimeSettings {
		settings := TargetRuntimeSettings{Kind: kind, Connection: TargetConnectionSsh{SSH: recorded}}
		current := TargetRuntimeSettings{Kind: kind, Connection: TargetConnectionSsh{SSH: now}}
		return map[string]*TargetRuntimeSettings{
			"FollowingMachine":      settings.FollowingMachine(MachineSsh{SSH: now}),
			"WithCurrentSSHOptions": settings.WithCurrentSSHOptions(&current),
		}
	}
	now := SshConnection{Host: "box", User: &bob, ExtraArgs: []string{"-i", "k2"}}
	for name, refreshed := range refresh(SshConnection{Host: "bob@box", ExtraArgs: []string{"-i", "k1"}}, now) {
		if refreshed == nil {
			t.Fatalf("%s did not follow bob@box to box with user bob", name)
		}
		connection := refreshed.Connection.(TargetConnectionSsh).SSH
		if connection.Host != "bob@box" || connection.User != nil || !slices.Equal(connection.ExtraArgs, now.ExtraArgs) {
			t.Errorf("%s refreshed bob@box to %+v", name, connection)
		}
	}
	for name, refreshed := range refresh(SshConnection{Host: "box", User: &bob, ExtraArgs: []string{"-l", "alice"}}, SshConnection{Host: "box", User: &alice}) {
		if refreshed != nil {
			t.Errorf("%s followed a login moved from -l to the user", name)
		}
	}
	// The address family may choose another machine, so any change of it
	// is unknown, while a key rotated under the same family follows.
	at := func(args ...string) SshConnection { return SshConnection{Host: "box", User: &alice, ExtraArgs: args} }
	for _, c := range []struct {
		a, b SshConnection
		want sshPlaceMatch
	}{
		{at("-4"), SshConnection{Host: "box", ExtraArgs: []string{"-6", "-l", "alice"}}, sshPlaceUnknown},
		{at("-4"), at("-6", "-l", "alice"), sshPlaceUnknown},
		{at("-4"), at("-6"), sshPlaceUnknown},
		{at("-4"), at(), sshPlaceUnknown},
		{at("-4", "-p", "2222"), at("-6", "-p", "2200"), sshPlaceUnknown},
		{at("-4", "-i", "/old"), at("-4i/new"), sshPlaceSame},
		{at("-4p2222", "-i", "/old"), at("-v4p", "2222", "-i", "/new"), sshPlaceSame},
		{at("-v", "-4", "-i", "/old"), at("-4", "-o", "ServerAliveInterval=30"), sshPlaceSame},
	} {
		if got := compareSSHPlaces(c.a, c.b); got != c.want {
			t.Errorf("%q and %q compare %v, want %v", c.a.ExtraArgs, c.b.ExtraArgs, got, c.want)
		}
	}
}

func TestPoolCountsPendingCPUsWithUnknownAppliedSize(t *testing.T) {
	session := &SessionRecord{
		ID: "podman", State: SessionStateRunning,
		Target: TargetLocatorLocalPodman{ContainerID: "regular", WorkspaceStorage: PodmanWorkspaceLocatorContainerLayer{}},
		TargetRuntime: &TargetRuntimeSettings{ContainerSettings: &ContainerSettings{
			UnconfirmedResize: &SessionResourceAllocationContainer{Cpus: 6, MemoryBytes: 12 << 30},
		}},
	}
	if got := CountedContainerAllocation(session); got != nil {
		t.Errorf("unknown applied allocation counted as %+v", got)
	}
	total := HostContainerSize{Cpus: 16, MemoryBytes: 32 << 30}
	charges := HostContainerCharges(matchesCapacityHost(LocalCapacityHostID), nil, nil, []*SessionRecord{session}, nil)
	if physical := ComputeHostContainerCapacity(total, false, charges); physical.Complete {
		t.Error("physical capacity is complete despite unknown applied size")
	}
	pool := ComputeHostContainerCapacity(total, true, charges)
	if !pool.Complete || pool.Committed != (HostContainerSize{Cpus: 6}) {
		t.Errorf("pool should count only the pending CPUs: %+v", pool)
	}
}
