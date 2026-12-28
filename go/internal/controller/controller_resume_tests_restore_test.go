// Port of the restore-tail tests of
// mj-controller/src/controller/resume/tests.rs: the resume onto a local bare
// target against the stand-in relay (`fresh_native_resume`) and its callers.
//
// The stand-in relay is this test binary run again (lib_test.go), and the
// durable store is process-global, so each harness variant runs alone in a
// child of this test binary with its own data directory.

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/aws/aws-sdk-go-v2/aws"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

const (
	freshNativeResumeChild = "MJ_TEST_FRESH_NATIVE_RESUME_CHILD"
	freshNativeRestoreSpec = "MJ_TEST_FRESH_NATIVE_RESTORE_SPEC"
)

// How the stand-in worker of freshNativeResume opens its session.
type freshNativeOpening int

const (
	// The archive holds no native files, as for a session that never
	// received a prompt. The restore names no native session to load, so
	// the worker opens a new one and has nothing to explain.
	freshNativeOpeningNothingToLoad freshNativeOpening = iota
	// The archive holds the native session's files, but the harness has no
	// record of the session. The worker opens a new one and names the
	// archived one it replaced because this session never used it.
	freshNativeOpeningReplacesUnused
	// The archive holds the native session's files, and the worker opens a
	// new session with no reason given for the change.
	freshNativeOpeningUnexplained
	// A second harness switch must carry the prior hidden handoff too.
	freshNativeOpeningCrossHarness
)

// Whether the suspend before a freshNativeResume stopped a sub-agent.
type freshNativeStoppedSubagents int

const (
	freshNativeStoppedSubagentsNone freshNativeStoppedSubagents = iota
	freshNativeStoppedSubagentsOne
)

// freshNativeResumeForEachHarness runs freshNativeResume for Claude and for
// Codex, each alone in a child of this test binary: the durable store it
// writes is process-global.
func freshNativeResumeForEachHarness(t *testing.T, opening freshNativeOpening, stoppedSubagents freshNativeStoppedSubagents) {
	t.Helper()
	if harness, ok := os.LookupEnv(freshNativeResumeChild); ok {
		if harness == "restore" {
			path, ok := os.LookupEnv(freshNativeRestoreSpec)
			if !ok {
				t.Fatal("the restore child has no spec path")
			}
			bytes, err := os.ReadFile(path)
			requireNoError(t, err)
			var spec checkpoint.CheckpointRestoreSpec
			requireNoError(t, json.Unmarshal(bytes, &spec))
			requireNoError(t, checkpoint.RestoreCheckpoint(&spec, checkpoint.SystemGit{}))
			return
		}
		var kind core.HarnessKind
		switch harness {
		case "claude":
			kind = core.HarnessKindClaude
		case "codex":
			kind = core.HarnessKindCodex
		default:
			t.Fatalf("unexpected harness %q", harness)
		}
		freshNativeResume(t, kind, opening, stoppedSubagents)
		return
	}
	for _, harness := range []string{"claude", "codex"} {
		liveSync := "0"
		if strings.HasPrefix(t.Name(), "TestLiveSync") {
			liveSync = "1"
		}
		generation := ""
		if t.Name() == "TestRestoreFencesOldGenerationWithAndWithoutRebuild" {
			generation = "matching"
			if harness == "codex" {
				generation = "rebuild"
			}
		}
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName("controller::resume::tests", t.Name())).
			Env(freshNativeResumeChild, harness).
			Env("MJ_TEST_LIVE_SYNC_RESTORE", liveSync).
			Env("MJ_TEST_RESTORE_GENERATION", generation).
			Env("MJ_WORKER_BINARY", core.FakeWorkerDispatcher()).
			IsolatedStore(t.TempDir()))
	}
}

// freshNativeResume is the tail of a resume onto a local bare target, where
// `mj resume` hands over once the target exists, with a stand-in worker in
// the worker root.
//
// The stand-in serves a real durable relay over the worker's proxy command
// and journals what a restored worker does when it opens a new native
// session: only a `session_opened` when its launch names none, and
// otherwise, because the harness cannot reload the archived one, a restart,
// the warning, and a `session_opened` with a new identity.
func freshNativeResume(t *testing.T, harness core.HarnessKind, opening freshNativeOpening, stoppedSubagents freshNativeStoppedSubagents) {
	t.Helper()
	installIsolatedWriter(t)
	skipWhenUnported(t, func() {
		freshNativeResumeBody(t, harness, opening, stoppedSubagents)
	})
}

func freshNativeResumeBody(t *testing.T, harness core.HarnessKind, opening freshNativeOpening, stoppedSubagents freshNativeStoppedSubagents) {
	ctx := context.Background()
	sessionID := core.LatchRelaySession
	profileID := "codex"
	if harness == core.HarnessKindClaude {
		profileID = "claude"
	}
	directory := t.TempDir()
	// A local bare worker root has to end in the session id.
	workerRoot := filepath.Join(directory, sessionID)
	movedToBare := t.Name() == "TestMoveToBareRecordsDroppedSettingsInTranscript"
	resumedOnBare := t.Name() == "TestResumeOnBareKeepsTheSavedContainerSettings"
	if movedToBare || resumedOnBare {
		// The whole resume runs, so it provisions the root itself.
		workerRoot = core.CurrentDataLayout().WorkerRoot(sessionID)
	}
	// A checkout at its repository's root is recorded with a trailing
	// separator, as `<repo>/.mj/clones/<id>/`.
	checkout := filepath.Join(directory, "checkout") + string(filepath.Separator)
	archives := filepath.Join(directory, "archives")
	restoreSpec := filepath.Join(directory, "restore-spec.json")
	home := filepath.Join(directory, "profile")
	for _, path := range []string{workerRoot, checkout, archives, home} {
		requireNoError(t, os.MkdirAll(path, 0o777))
	}
	requireNoError(t, os.WriteFile(filepath.Join(home, "settings.json"), []byte("{}"), 0o666))
	requireNoError(t, os.WriteFile(filepath.Join(home, "auth.json"), []byte("{}"), 0o666))

	// Never prompted: the archived transcript is empty, and the archive names
	// the native session the harness was given at launch.
	savedContext := ""
	if opening == freshNativeOpeningCrossHarness {
		savedContext = strings.Repeat("x", core.MaxFrameBytes-4_096)
	}
	newHandoff := strings.Repeat("new generated handoff ", 300)
	var archiveMetadata core.CheckpointMetadata
	if opening == freshNativeOpeningCrossHarness {
		input := CheckpointArchiveInput(sessionID, 2, nil, nil)
		input.Session.HarnessKind = harness
		input.Session.ProfileID = profileID
		input.CanonicalSession.PendingPromptContext = &savedContext
		archiveMetadata = WriteCheckpointArchiveInput(archives, sessionID, input)
	} else {
		archiveMetadata = writeCheckpointGateArchiveForHarness(
			archives,
			sessionID,
			2,
			harness,
			profileID,
			opening != freshNativeOpeningNothingToLoad,
		)
	}
	verified, err := verifyResumeCheckpoint(sessionID, &archiveMetadata)
	requireNoError(t, err)
	if verified.Manifest.Session.NativeSessionID != "native-session" {
		t.Fatalf("archived native session = %q", verified.Manifest.Session.NativeSessionID)
	}
	archivedProjection, err := transcript.MaterializedSessionFromCanonical(sessionID, verified.CanonicalSession)
	requireNoError(t, err)

	quote := func(path string) string {
		return "'" + strings.ReplaceAll(path, "'", `'\''`) + "'"
	}
	replaced := ""
	if opening == freshNativeOpeningReplacesUnused {
		replaced = fmt.Sprintf("%s=native-session\n    export %s\n    ", core.LatchRelayReplacedUnused, core.LatchRelayReplacedUnused)
	}
	binary, err := os.Executable()
	requireNoError(t, err)
	var restoreCommand string
	if opening == freshNativeOpeningCrossHarness {
		restoreCommand = fmt.Sprintf(
			"%s=restore %s=%s %s -test.run %s -test.v || exit $?",
			freshNativeResumeChild, freshNativeRestoreSpec, quote(restoreSpec), quote(binary), quote("^"+t.Name()+"$"),
		)
	} else {
		restoreCommand = fmt.Sprintf(
			"cat >%s <<'SEED'\n{\"event_frontier\":2,\"event_frontier_digest\":\"%s\",\"queued_prompts\":[],\"native_session_unused\":true}\nSEED",
			quote(core.RestoredRelaySeedPath(workerRoot)),
			verified.CanonicalSession.EventFrontierDigest,
		)
	}
	script := fmt.Sprintf(`case "${2:-}" in
proxy)
    %s%s=%s
    %s=fresh-native
    %s=1
    export %s %s %s
    %s -test.run %s
    ;;
restore-checkpoint)
    # The spec arrives on standard input (`+"`--spec -`"+`), never as an uploaded file.
    [ "$4" = - ] || exit 64
    cat >%s
    %s
    ;;
esac
exit 0
`,
		replaced, core.LatchRelayRoot, quote(workerRoot),
		core.LatchRelayFreshNative,
		core.LatchRelayAnswerPrompts,
		core.LatchRelayRoot, core.LatchRelayFreshNative, core.LatchRelayAnswerPrompts,
		quote(binary), quote("^"+LatchRelayChildTest+"$"),
		quote(restoreSpec),
		restoreCommand,
	)
	enableFencedWorkerFixture(t)
	// Only the behaviour goes in: the resume installs `MJ_WORKER_BINARY`, the
	// checked-in dispatcher, as `hel`, and that reads `hel.script` beside it.
	// A `hel` link planted here would make that install write through it into
	// the checked-in dispatcher.
	requireNoError(t, os.WriteFile(filepath.Join(workerRoot, "hel.script"), []byte(script), 0o666))

	config, _, err := core.ConfigUpdate(func(config *core.Config) (struct{}, error) {
		profile := core.NewHarnessProfile(harness, home)
		profile.LegacySubagents = nil
		config.Profiles[profileID] = profile
		config.Targets["local-bare"] = core.TargetTemplateLocalBare{}
		return struct{}{}, nil
	})
	requireNoError(t, err)
	// The record as `resume_session_controlled` leaves it once the target
	// is provisioned: still provisioning, expecting the archived identity
	// when the archive holds that session's conversation.
	session := store.CheckpointTestSession(sessionID)
	policy := core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir}
	session.Subagents = &policy
	session.HarnessKind = harness
	session.LastProfile = profileID
	session.TargetTemplateID = "local-bare"
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: workerRoot}
	session.ProjectDirectory = &checkout
	session.State = core.SessionStateProvisioning
	session.NativeSessionID = nil
	if native, ok := verified.nativeSessionToLoad(true); ok {
		session.NativeSessionID = &native
	}
	session.Checkpoint = &archiveMetadata
	if resumedOnBare {
		// Neither the directory checkout nor the worker uses a GitHub token.
		session.NoGithubCredentials = true
		config.Github.SessionTokenPath = ctlStr(t.TempDir())
	}
	// Claude has a size and a directory saved for a container, Codex a size.
	savedSize := core.SessionResourceAllocationContainer{Cpus: 2, MemoryBytes: 1024 * 1024 * 1024}
	var savedMounts []core.AdditionalMount
	if harness == core.HarnessKindClaude {
		savedMounts = []core.AdditionalMount{{Source: "/saved/library", Destination: "/library", Access: core.MountAccessRo}}
	}
	if movedToBare || resumedOnBare {
		session.State = core.SessionStateStopped
		session.Target = nil
		session.ResourceAllocation = savedSize
		session.AdditionalMounts = savedMounts
	}
	requireNoError(t, store.SaveSession(&session))
	requireNoError(t, store.SaveMaterializedSession(&archivedProjection))
	stopped := core.StoppedSubagent{
		ChildSessionID: "11111111111111111111111111111111",
		Title:          "Fix the parser",
		Task:           ctlStr("Fix the off-by-one in the parser."),
		HandedBack:     false,
	}
	if stoppedSubagents == freshNativeStoppedSubagentsOne {
		requireNoError(t, store.RecordStoppedSubagents(sessionID, []core.StoppedSubagent{stopped}))
	}
	controller := &Controller{Config: config}
	controller.State.EnvironmentOwners.Insert(sessionID, sessionID)
	controller.State.Sessions.Insert(sessionID, session)
	// Automatic eligibility may change while a session is suspended.
	disabled := controller.Config.Profiles[profileID]
	disabled.Enabled = false
	controller.Config.Profiles[profileID] = disabled
	profile := controller.Config.Profiles[profileID]

	generationMode := os.Getenv("MJ_TEST_RESTORE_GENERATION")
	preRestoreGeneration, err := store.ReadProjectionGeneration(sessionID)
	requireNoError(t, err)
	applyFencePage := func(generation uint64, ordinal uint64, previous string) (core.ProjectionApplyOutcome, error) {
		return store.ApplyProjectionPage(sessionID, generation, func(page *store.ProjectionPage) (core.ProjectionApplyOutcome, error) {
			return page.Apply(ordinal, previous, strings.Repeat("f", 64), &core.MaterializedSessionMutation{})
		})
	}
	// The pre-provisioning decision chose no build at the archive frontier.
	// Model an old relay committing one more page before restore takes ownership.
	if generationMode == "matching" {
		_, err := applyFencePage(preRestoreGeneration, archivedProjection.AppliedEventOrdinal+1, archivedProjection.AppliedEventDigest)
		requireNoError(t, err)
	}
	if generationMode == "matching" {
		requireNoError(t, restoreArchiveProjection(ctx, sessionID, verified.CanonicalSession, nil, checkpoint.QueueRestorePolicyRestore, false, nil, mirrorProjectedResults{}))
		rebuilt, err := store.LoadMaterializedSession(sessionID)
		requireNoError(t, err)
		if rebuilt == nil {
			t.Fatal("no projection after the rebuild")
		}
		if rebuilt.AppliedEventOrdinal != verified.CanonicalSession.EventFrontier {
			t.Fatalf("rebuilt ordinal = %d", rebuilt.AppliedEventOrdinal)
		}
		if rebuilt.AppliedEventDigest != verified.CanonicalSession.EventFrontierDigest {
			t.Fatalf("rebuilt digest = %s", rebuilt.AppliedEventDigest)
		}
		generation, err := store.ReadProjectionGeneration(sessionID)
		requireNoError(t, err)
		if generation != preRestoreGeneration+1 {
			t.Fatalf("generation = %d, want %d", generation, preRestoreGeneration+1)
		}
		preRestoreGeneration++
		_, err = applyFencePage(preRestoreGeneration, rebuilt.AppliedEventOrdinal+1, rebuilt.AppliedEventDigest)
		requireNoError(t, err)
	}
	testKeep := t.Name() == "TestInPlaceRestorePreservesLiveKeep"
	keepPath := filepath.Join(checkout, ".mj", "keep", sessionID, "live")
	keepRestoreCalls := 0
	if testKeep {
		requireNoError(t, os.MkdirAll(filepath.Dir(keepPath), 0700))
		requireNoError(t, os.WriteFile(keepPath, []byte("live"), 0600))
		requireNoError(t, store.SaveSessionKeepS3(&store.SessionKeepS3Record{SessionID: sessionID, Bucket: "bucket", Prefix: "prefix/", Region: "us-west-2", Manifest: store.KeepS3Manifest{Files: []store.KeepS3ManifestFile{{Path: "live", SHA256: "old"}}}}))
		old := ec2KeepS3Hooks.loadConfig
		oldRestore := ec2KeepS3Hooks.restoreViaWorker
		ec2KeepS3Hooks.loadConfig = func(context.Context, *string) (aws.Config, error) {
			return aws.Config{}, errors.New("unexpected S3 access")
		}
		ec2KeepS3Hooks.restoreViaWorker = func(*core.TargetsTargetLocator, string, []byte, core.CommandExecutor) error {
			keepRestoreCalls++
			return errors.New("unexpected S3 restore")
		}
		defer func() { ec2KeepS3Hooks.loadConfig = old; ec2KeepS3Hooks.restoreViaWorker = oldRestore }()
	}
	var restoreErr error
	var settingsNotices []store.SessionNotice
	store.WorkerTestScopeAsync(ctx, sessionID, func(ctx context.Context) struct{} {
		if resumedOnBare {
			_, restoreErr = controller.ResumeSessionControlled(ctx, sessionID, profileID, "local-bare", store.SessionResumeOptions{}, core.ProcessExecutor{})
			return struct{}{}
		}
		if movedToBare {
			operation := SourceRecoveryOperation(&session)
			operation.Selection.ProfileID = &profileID
			operation.Selection.ClearResourceAllocation = true
			operation.Selection.AdditionalMounts = &[]core.AdditionalMount{}
			operation.Checkpoint = &archiveMetadata
			operation.RecoverySession = &session
			operation.Phase = core.MovePhaseDestinationStarting
			requireNoError(t, store.SaveMoveOperation(&operation))
			if _, restoreErr = controller.resumeSessionForCrossTargetMove(ctx, &operation, "", core.ProcessExecutor{}); restoreErr != nil {
				return struct{}{}
			}
			destination := *controller.State.Sessions.GetShared(sessionID)
			core.MoveMachineStep(&operation, core.MoveMachineEventDestinationIdentified(&destination))
			core.MoveMachineStep(&operation, core.MoveMachineEvent{Kind: core.MoveMachineEventKindDestinationReady})
			requireNoError(t, controller.commitMoveDestinationOwns(&operation, &destination, operation.RecoverySession))
			settingsNotices, err = store.LoadSessionNotices(sessionID)
			requireNoError(t, err)
			operation.Queue = core.ResumeQueueDispositionStart
			content, err := json.Marshal(textPrompt("queued before the Move")[0])
			requireNoError(t, err)
			operation.SourceSnapshot = &core.MoveSourceSnapshot{QueuedPrompts: []core.CanonicalQueuedPrompt{{
				CommandID: "queued-before-move", Content: []json.RawMessage{content}, QueuedAtMs: 1,
			}}}
			restoreErr = controller.admitMoveQueue(ctx, &operation, core.ProcessExecutor{})
			return struct{}{}
		}
		owner, err := store.Require(ctx, sessionID)
		requireNoError(t, err)
		gate, _ := owner.Admission().GateAndSession()
		slot := gate.ProjectMemorySyncSlot(sessionID)
		var writerDone chan struct{}
		if os.Getenv("MJ_TEST_LIVE_SYNC_RESTORE") == "1" {
			guard, cancel, ok := slot.StartTurn()
			if !ok {
				t.Fatal("the sync slot refused its first turn")
			}
			writerDone = make(chan struct{})
			go func() {
				defer close(writerDone)
				<-cancel.Done()
				if _, _, started := slot.StartTurn(); started {
					t.Error("restore must exclude a new sync")
				}
				guard.Release()
			}()
		}
		syncExclusion, err := slot.Checkpoint(ctx)
		requireNoError(t, err)
		defer syncExclusion.Release()
		if writerDone != nil {
			<-writerDone
		}
		var projectionBuild *core.JoinHandle[async.Result[core.MaterializedSession]]
		if generationMode == "rebuild" {
			projection := archivedProjection
			projectionBuild = core.SpawnBlocking(func() async.Result[core.MaterializedSession] {
				return async.Result[core.MaterializedSession]{Value: projection}
			})
		}
		var utilityHandoff *string
		if opening == freshNativeOpeningCrossHarness {
			utilityHandoff = &newHandoff
		}
		_, restoreErr = controller.restoreIntoTarget(
			ctx,
			sessionID,
			syncExclusion,
			restoreIntoTarget{
				Profile:                   &profile,
				Archive:                   &verified,
				RestoredArchive:           verified.ArchivePath,
				RestoredArchiveManifest:   &verified.Manifest,
				ResumedProjectDirectory:   &checkout,
				ResumedContainerWorkspace: nil,
				RestoreRepositories:       false,
				NativeContinuity:          opening != freshNativeOpeningCrossHarness,
				DiscardQueuedPrompts:      opening == freshNativeOpeningCrossHarness,
				ReplayQueue:               opening != freshNativeOpeningCrossHarness,
				QueuePolicyOverride:       QueuePolicyImport,
				MoveTransfer:              nil,
				UtilityHandoff:            utilityHandoff,
				ProjectionBuild:           projectionBuild,
				MirrorMailbox:             nil,
				ResumeNotices:             nil,
				IncludeInPlaceSubagents:   false,
				InstallAttachedResources:  true,
				WorkerRootReset:           workerRootResetFreshTarget{},
				RetireAfterReady:          nil,
			},
			core.ProcessExecutor{},
		)
		return struct{}{}
	})
	if testKeep {
		data, err := os.ReadFile(keepPath)
		if err != nil || string(data) != "live" || keepRestoreCalls != 0 {
			t.Fatalf("live keep changed or S3 restore attempted: %q, %v, calls %d", data, err, keepRestoreCalls)
		}
	}
	if _, err := os.Stat(restoreSpec); err != nil {
		t.Fatalf("resume did not reach restore: %v", restoreErr)
	}
	// The restore keys the harness's native session by the directory the
	// worker launches the harness in, spelled the same way: Grok Build keys
	// its session storage by that text, trailing separator included.
	specBytes, err := os.ReadFile(restoreSpec)
	requireNoError(t, err)
	var restoredSpec checkpoint.CheckpointRestoreSpec
	requireNoError(t, json.Unmarshal(specBytes, &restoredSpec))
	if _, err := os.Stat(filepath.Join(workerRoot, "restore-spec.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the restore spec was uploaded to the worker root: %v", err)
	}
	launchBytes, err := os.ReadFile(filepath.Join(workerRoot, core.FencedWorkerSettingsFile))
	requireNoError(t, err)
	var launch core.WorkerLaunchConfig
	requireNoError(t, json.Unmarshal(launchBytes, &launch))
	destinationMemory, err := checkpoint.DestinationMemoryFromSettings(launchBytes)
	requireNoError(t, err)
	if !reflect.DeepEqual(restoredSpec.DestinationMemory, destinationMemory) {
		t.Fatal("restore memory paths differ from the published launch")
	}
	if launch.Cwd != checkout {
		t.Fatalf("launch cwd = %q, want %q", launch.Cwd, checkout)
	}
	// Only an archive with the native session's files makes the restored
	// worker try to load it; Codex cannot load a thread it never wrote.
	var wantNative *string
	if opening != freshNativeOpeningNothingToLoad && opening != freshNativeOpeningCrossHarness {
		wantNative = ctlStr("native-session")
	}
	if !reflect.DeepEqual(launch.NativeSessionID, wantNative) {
		t.Fatalf("launch native session = %v, want %v", launch.NativeSessionID, wantNative)
	}
	if restoredSpec.PrimaryRepositoryRoot == nil || *restoredSpec.PrimaryRepositoryRoot != launch.Cwd {
		t.Fatalf("primary repository root = %v, want %q", restoredSpec.PrimaryRepositoryRoot, launch.Cwd)
	}
	mentions := func(projection *core.MaterializedSession, text string) int {
		count := 0
		for i := range projection.Transcript {
			encoded, err := core.SerdeJSON(&projection.Transcript[i])
			requireNoError(t, err)
			if strings.Contains(string(encoded), text) {
				count++
			}
		}
		return count
	}

	switch opening {
	case freshNativeOpeningNothingToLoad, freshNativeOpeningReplacesUnused, freshNativeOpeningCrossHarness:
		if restoreErr != nil {
			t.Fatalf("%v resume failed: %s", harness, alternateErrorText(restoreErr))
		}
		// The new identity is the session's now, in memory and on disk, so
		// the next suspend archives it and the next resume expects it.
		record := controller.State.Sessions.GetShared(sessionID)
		if record.State != core.SessionStateRunning {
			t.Fatalf("session state = %v", record.State)
		}
		if record.NativeSessionID == nil || *record.NativeSessionID != "fresh-native" {
			t.Fatalf("native session = %v", record.NativeSessionID)
		}
		durable, err := store.LoadState()
		requireNoError(t, err)
		durableRecord := durable.Sessions.GetShared(sessionID)
		if durableRecord.NativeSessionID == nil || *durableRecord.NativeSessionID != "fresh-native" {
			t.Fatalf("durable native session = %v", durableRecord.NativeSessionID)
		}
		if resumedOnBare {
			for _, kept := range []*core.SessionRecord{record, durableRecord} {
				if !reflect.DeepEqual(kept.ResourceAllocation, core.SessionResourceAllocation(savedSize)) || !slices.Equal(kept.AdditionalMounts, savedMounts) {
					t.Fatalf("the resume left %v and %v saved", kept.ResourceAllocation, kept.AdditionalMounts)
				}
			}
		}
		if movedToBare {
			for _, moved := range []*core.SessionRecord{record, durableRecord} {
				if moved.ResourceAllocation != nil || len(moved.AdditionalMounts) != 0 {
					t.Fatalf("the Move left %v and %v saved", moved.ResourceAllocation, moved.AdditionalMounts)
				}
			}
		}
		wantPolicy := core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir}
		if !reflect.DeepEqual(durableRecord.Subagents, &wantPolicy) {
			t.Fatalf("Resume retains legacy policy across differing creation defaults: %#v", durableRecord.Subagents)
		}
		if stoppedSubagents == freshNativeStoppedSubagentsOne {
			// The relay holds the note for the first prompt, so the
			// record has let the child go.
			snapshot, err := worker.ReadRelaySnapshot(workerRoot)
			requireNoError(t, err)
			encoded, err := core.SerdeJSON(snapshot)
			requireNoError(t, err)
			relayState := string(encoded)
			if !strings.Contains(relayState, "<mj-stopped-subagents>") || !strings.Contains(relayState, "Fix the parser") {
				t.Fatalf("%s", relayState)
			}
			remaining, err := store.LoadStoppedSubagents(sessionID)
			requireNoError(t, err)
			if len(remaining) != 0 {
				t.Fatalf("the record kept %v", remaining)
			}
		}
		if opening == freshNativeOpeningCrossHarness {
			snapshot, err := worker.ReadRelaySnapshot(workerRoot)
			requireNoError(t, err)
			if snapshot.PendingPromptContext == nil {
				t.Fatal("no pending prompt context")
			}
			pending := snapshot.PendingPromptContext.Text
			if !strings.Contains(pending, savedContext) {
				t.Fatal("the saved context was lost")
			}
			if strings.Count(pending, savedContext) != 1 {
				t.Fatal("the saved context is there more than once")
			}
			if !strings.Contains(pending, newHandoff) {
				t.Fatal("the new handoff is missing")
			}
			if !strings.Contains(pending, "<mj-stopped-subagents>") {
				t.Fatal("the stopped sub-agent note is missing")
			}
		}

		// The resumed session takes a prompt and answers it.
		spec, err := controller.ReconnectCommand(sessionID)
		requireNoError(t, err)
		relay, err := sessionruntime.ConnectCommand(ctx, &spec, sessionID)
		requireNoError(t, err)
		defer relay.Close()
		if movedToBare {
			remaining, err := store.LoadSessionNotices(sessionID)
			requireNoError(t, err)
			if len(settingsNotices) != 1 || len(remaining) != 0 {
				t.Fatalf("queued %+v, and %+v remains after the queue was admitted", settingsNotices, remaining)
			}
			// A daemon that stopped before it deleted the row delivers it again.
			_, err = relay.Submit(ctx, settingsNotices[0].CommandID, settingsNotices[0].Command())
			requireNoError(t, err)
		}
		if resumedOnBare {
			// Hard-won: #2491: a line given to the same worker again was recorded twice.
			_, _, dropped := destinationSettings(core.TargetTemplateLocalBare{}, savedSize, savedMounts, nil, nil)
			line, _ := dropped.resumeNotice()
			requireNoError(t, recordResumeNotice(ctx, relay, line))
		}
		_, err = relay.Submit(ctx, "prompt-after-resume", core.RelayCommandPrompt{Prompt: textPrompt("hello again")})
		requireNoError(t, err)
		deadline := time.Now().Add(20 * time.Second)
		var answered core.MaterializedSession
		for {
			snapshot, err := relay.Sync(ctx)
			requireNoError(t, err)
			if mentions(&snapshot.Materialized, core.LatchRelayAnswer) > 0 {
				answered = snapshot.Materialized
				break
			}
			if !time.Now().Before(deadline) {
				t.Fatalf("the resumed session never answered: %#v", snapshot.Materialized.Transcript)
			}
			time.Sleep(50 * time.Millisecond)
		}
		if generationMode != "" {
			generation, err := store.ReadProjectionGeneration(sessionID)
			requireNoError(t, err)
			if generation != preRestoreGeneration+1 {
				t.Fatalf("generation = %d, want %d", generation, preRestoreGeneration+1)
			}
			before, err := store.LoadMaterializedSession(sessionID)
			requireNoError(t, err)
			ordinal := before.AppliedEventOrdinal + 1
			previous := before.AppliedEventDigest
			_, err = applyFencePage(preRestoreGeneration, ordinal, previous)
			var superseded *store.ProjectionSupersededError
			if !errors.As(err, &superseded) {
				t.Fatalf("a page from the old generation was not fenced: %v", err)
			}
			after, err := store.LoadMaterializedSession(sessionID)
			requireNoError(t, err)
			beforeJSON, err := core.SerdeJSON(before)
			requireNoError(t, err)
			afterJSON, err := core.SerdeJSON(after)
			requireNoError(t, err)
			if string(beforeJSON) != string(afterJSON) {
				t.Fatal("a fenced page changed the projection")
			}
			applied, err := applyFencePage(generation, ordinal, previous)
			requireNoError(t, err)
			if applied != core.ProjectionApplyOutcomeApplied {
				t.Fatalf("outcome = %v", applied)
			}
		}
		// A replaced session gets one line saying the conversation started
		// fresh. With nothing to load, nothing was replaced or restarted.
		replacedLines := 0
		if opening == freshNativeOpeningReplacesUnused {
			replacedLines = 1
		}
		durableProjection, err := store.LoadMaterializedSession(sessionID)
		requireNoError(t, err)
		for _, projection := range []*core.MaterializedSession{&answered, durableProjection} {
			if got := mentions(projection, "continuing in a new empty session"); got != replacedLines {
				t.Fatalf("%d, want %d: %#v", got, replacedLines, projection.Transcript)
			}
			if got := mentions(projection, "[session restarted]"); got != replacedLines {
				t.Fatalf("%d, want %d", got, replacedLines)
			}
			settingsNotice, sizeWords := "", "container size"
			switch {
			case movedToBare && len(savedMounts) > 0:
				settingsNotice, sizeWords = "This session's saved size and attached directories /saved/library don't apply on a bare target and were dropped.", "saved size"
			case movedToBare:
				settingsNotice, sizeWords = "This session's saved size doesn't apply on a bare target and was dropped.", "saved size"
			case resumedOnBare && len(savedMounts) > 0:
				settingsNotice = "This session started without its container size and attached directories /saved/library, which don't apply on a bare target. They stay saved for a later resume in a container."
			case resumedOnBare:
				settingsNotice = "This session started without its container size, which doesn't apply on a bare target. It stays saved for a later resume in a container."
			}
			if settingsNotice != "" && (mentions(projection, settingsNotice) != 1 || mentions(projection, sizeWords) != 1) {
				t.Fatalf("want one line %q: %#v", settingsNotice, projection.Transcript)
			}
			if movedToBare {
				position := func(text string) int {
					return slices.IndexFunc(projection.Transcript, func(item *core.TranscriptItem) bool {
						encoded, err := core.SerdeJSON(item)
						requireNoError(t, err)
						return strings.Contains(string(encoded), text)
					})
				}
				if line, prompt := position(settingsNotice), position("queued before the Move"); prompt < 0 || line > prompt {
					t.Fatalf("the settings line is item %d and the queued prompt item %d", line, prompt)
				}
			}
			// The person sees one line about the stopped sub-agent.
			wantStopped := 0
			if stoppedSubagents == freshNativeStoppedSubagentsOne {
				wantStopped = 1
			}
			if got := mentions(projection, "Suspend stopped 1 working sub-agent"); got != wantStopped {
				t.Fatalf("%d, want %d: %#v", got, wantStopped, projection.Transcript)
			}
		}
	case freshNativeOpeningUnexplained:
		if restoreErr == nil {
			t.Fatal("a substituted native session must be refused")
		}
		if !strings.Contains(alternateErrorText(restoreErr), "expected native-session") {
			t.Fatalf("%s", alternateErrorText(restoreErr))
		}
		// Nothing was delivered, so the next resume still tells the model.
		if stoppedSubagents == freshNativeStoppedSubagentsOne {
			remaining, err := store.LoadStoppedSubagents(sessionID)
			requireNoError(t, err)
			if !reflect.DeepEqual(remaining, []core.StoppedSubagent{stopped}) {
				t.Fatalf("the record lost the stopped sub-agents: %v", remaining)
			}
		}
		if native := controller.State.Sessions.GetShared(sessionID).NativeSessionID; native == nil || *native != "native-session" {
			t.Fatalf("native session = %v", native)
		}
		// The failed attempt's lines reached the durable projection while
		// the controller waited for the worker. The rollback puts the
		// archived projection back, so a failed attempt leaves no lines.
		synced, err := store.LoadMaterializedSession(sessionID)
		requireNoError(t, err)
		if mentions(synced, "continuing in a new empty session") == 0 {
			t.Fatalf("%#v", synced.Transcript)
		}
		restoreProjectionAfterFailedResume(sessionID, verified.CanonicalSession, false)
		loaded, err := store.LoadMaterializedSession(sessionID)
		requireNoError(t, err)
		if loaded == nil {
			t.Fatal("no projection after the rollback")
		}
		loadedJSON, err := core.SerdeJSON(loaded)
		requireNoError(t, err)
		archivedJSON, err := core.SerdeJSON(&archivedProjection)
		requireNoError(t, err)
		if string(loadedJSON) != string(archivedJSON) {
			t.Fatal("the rollback did not restore the archived projection")
		}
	}
}

func TestRestoreFencesOldGenerationWithAndWithoutRebuild(t *testing.T) {
	skipLocalBareOnWindows(t)
	freshNativeResumeForEachHarness(t, freshNativeOpeningNothingToLoad, freshNativeStoppedSubagentsNone)
}

// The Move restores its destination while the session still has the settings
// saved. The conversation gets the Move's line and not the Resume's, once and
// before the queued work that the destination starts.
//
// Hard-won: live Move to bare omitted its dropped-settings transcript notice.
func TestMoveToBareRecordsDroppedSettingsInTranscript(t *testing.T) {
	skipLocalBareOnWindows(t)
	freshNativeResumeForEachHarness(t, freshNativeOpeningNothingToLoad, freshNativeStoppedSubagentsNone)
}

// Hard-won: #2376: the line after a Resume said the saved settings were dropped, although the session keeps them.
func TestResumeOnBareKeepsTheSavedContainerSettings(t *testing.T) {
	skipLocalBareOnWindows(t)
	freshNativeResumeForEachHarness(t, freshNativeOpeningNothingToLoad, freshNativeStoppedSubagentsNone)
}

func TestLiveSyncNonrouteRestoreCancelsAndExcludesWriter(t *testing.T) {
	skipLocalBareOnWindows(t)
	freshNativeResumeForEachHarness(t, freshNativeOpeningNothingToLoad, freshNativeStoppedSubagentsNone)
}

// Hard-won: a second harness switch after suspend lost the pending handoff.
func TestACrossHarnessResumePreservesSavedContextAndStoppedSubagentNotes(t *testing.T) {
	skipLocalBareOnWindows(t)
	freshNativeResumeForEachHarness(t, freshNativeOpeningCrossHarness, freshNativeStoppedSubagentsOne)
}

// R7-5: a session suspended before its native session was ever prompted.
// Claude Code and Codex write nothing for a native session until its first
// prompt, so its archive holds no native files and the restore names no
// native session to load. The worker opens a fresh one, the resume accepts
// it, records the new identity, and the session answers prompts.
//
// Hard-won: 2f8ec62e13d6: retries of never-prompted sessions rejected the fresh native ID every time.
// Hard-won: #1618: the restore asked Codex to load an archived thread that had no native files.
func TestANeverPromptedSessionResumesIntoTheFreshNativeSessionItsWorkerOpened(t *testing.T) {
	skipLocalBareOnWindows(t)
	freshNativeResumeForEachHarness(t, freshNativeOpeningNothingToLoad, freshNativeStoppedSubagentsNone)
}

// The identity check still protects history: a worker that opens a different
// native session without saying it replaced an unused one is refused, and the
// failed attempt leaves nothing behind in the transcript.
//
// Hard-won: 2f8ec62e13d6: failed resume attempts left restart rows in the durable transcript.
func TestAResumeThatOpensAnotherNativeSessionWithoutCauseIsRefused(t *testing.T) {
	skipLocalBareOnWindows(t)
	freshNativeResumeForEachHarness(t, freshNativeOpeningUnexplained, freshNativeStoppedSubagentsNone)
}

// A parent whose suspend stopped a sub-agent tells its model on the first
// prompt after the resume, through the relay's hidden context, and tells the
// person in one conversation line. The record forgets the child once the
// relay has the note.
//
// Hard-won: d0e60898c487: after suspend stopped its children, the resumed model still believed they were running.
func TestAResumeTellsTheAgentAndThePersonWhichSubAgentsTheSuspendStopped(t *testing.T) {
	skipLocalBareOnWindows(t)
	freshNativeResumeForEachHarness(t, freshNativeOpeningReplacesUnused, freshNativeStoppedSubagentsOne)
}

// A resume that fails keeps the list, so the next resume tells the model.
func TestAFailedResumeKeepsTheStoppedSubAgentsForTheNextOne(t *testing.T) {
	skipLocalBareOnWindows(t)
	freshNativeResumeForEachHarness(t, freshNativeOpeningUnexplained, freshNativeStoppedSubagentsOne)
}

// A worker may stand a new native session in for the archived one only when
// it names that exact session as the unused one it replaced.
func TestOnlyTheArchivedUnusedSessionMayBeReplacedOnResume(t *testing.T) {
	another := "another"
	archived := "archived"
	if !store.RestoredNativeSessionAccepted("archived", "archived", nil) {
		t.Fatal("the archived session itself must be accepted")
	}
	if !store.RestoredNativeSessionAccepted("archived", "fresh", &archived) {
		t.Fatal("a fresh session replacing the archived unused one must be accepted")
	}
	if store.RestoredNativeSessionAccepted("archived", "fresh", nil) {
		t.Fatal("a fresh session with no reason must be refused")
	}
	if store.RestoredNativeSessionAccepted("archived", "fresh", &another) {
		t.Fatal("a fresh session replacing another session must be refused")
	}
}

func TestInPlaceRestorePreservesLiveKeep(t *testing.T) {
	skipLocalBareOnWindows(t)
	freshNativeResumeForEachHarness(t, freshNativeOpeningNothingToLoad, freshNativeStoppedSubagentsNone)
}
