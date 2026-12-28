// Port of the failed-resume tests of
// mj-controller/src/controller/resume/tests.rs: the worker-binary preflight,
// the lost-bundle refusal, the rollback after a failed provisioning and the
// projection fence a failed resume leaves behind.
//
// The durable store, the data directory and MJ_WORKER_BINARY are
// process-global, so each test that reaches them runs alone in a child of
// this test binary, as the Rust tests do.

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/buildcache"
	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
)

const (
	failedResumeRollbackChild        = "MJ_RESUME_ROLLBACK_TEST_CHILD"
	failedRetiredWorktreeResumeChild = "MJ_RETIRED_WORKTREE_RESUME_TEST_CHILD"
	failedWorkerPreflightChild       = "MJ_WORKER_PREFLIGHT_TEST_CHILD"
	failedLostBundleResumeChild      = "MJ_TEST_LOST_BUNDLE_RESUME_CHILD"
	failedMatchingFenceChild         = "MJ_TEST_FAILED_RESUME_MATCHING_FENCE"
	failedBorrowedLegacyResumeChild  = "MJ_TEST_BORROWED_LEGACY_RESUME_CHILD"

	failedSessionID = "0123456789abcdef0123456789abcdef"
)

// failedRequireSameJSON is Rust's `assert_eq!` on a projection value. A
// projection built in memory from a canonical snapshot holds a queued
// prompt's content as raw JSON where the one read back from the store holds
// decoded values, and an empty list is nil on one side and empty on the
// other, so Go's structural equality would tell equal values apart. Both
// sides are compared as the serde bytes that describe them, in full.
func failedRequireSameJSON(t *testing.T, what string, got any, want any) {
	t.Helper()
	gotJSON, err := core.SerdeJSON(got)
	requireNoError(t, err)
	wantJSON, err := core.SerdeJSON(want)
	requireNoError(t, err)
	if string(gotJSON) != string(wantJSON) {
		t.Fatalf("%s:\n got %s\nwant %s", what, gotJSON, wantJSON)
	}
}

// failedIsolatedTest is `IsolatedTest::new(test_name)` for the running test.
func failedIsolatedTest(t *testing.T) *targets.IsolatedTest {
	t.Helper()
	return targets.NewIsolatedTest(targets.TestName("controller::resume::tests", t.Name()))
}

// Compaction costs minutes and paid model requests; resolving the worker
// binary is local and costs microseconds. A cross-harness resume that
// cannot produce a worker must say so before it compacts anything.
// Hard-won: 721bea6b94f2: a missing worker binary was discovered only after minutes of paid transcript compaction.
func TestAResumePreflightsTheWorkerBinaryBeforeCompacting(t *testing.T) {
	// MJ_WORKER_BINARY, MJ_DATA_DIR, and MJ_CONFIG_DIR are process-global,
	// so run the half that sets them in an exact child test.
	if _, ok := os.LookupEnv(failedWorkerPreflightChild); !ok {
		directory := t.TempDir()
		runIsolatedChild(t, failedIsolatedTest(t).
			Env(failedWorkerPreflightChild, "1").
			Env("MJ_DATA_DIR", filepath.Join(directory, "data")).
			Env("MJ_CONFIG_DIR", filepath.Join(directory, "config")).
			// Names a worker binary that is not there, which is how a
			// machine without an installed worker fails the same lookup.
			Env("MJ_WORKER_BINARY", filepath.Join(directory, "absent-worker")))
		return
	}
	// Alone in this child process, so it installs the one writer.
	installIsolatedWriter(t)

	dataDirectory, ok := os.LookupEnv("MJ_DATA_DIR")
	if !ok {
		t.Fatal("the child has no MJ_DATA_DIR")
	}
	archiveDirectory := filepath.Join(dataDirectory, "archives")
	requireNoError(t, os.MkdirAll(archiveDirectory, 0o777))
	sessionID := failedSessionID
	checkpointMetadata := WriteCheckpointGateArchive(archiveDirectory, sessionID, 7)
	repository := CommittedRepository(t)
	session := ManagedWorktreeSession(repository, sessionID)
	session.Checkpoint = &checkpointMetadata

	profileHome := filepath.Join(dataDirectory, "profile")
	requireNoError(t, os.MkdirAll(profileHome, 0o777))
	config := ResumeCompatibilityConfig()
	// The archive was written by Codex, so resuming onto Claude is a
	// cross-harness resume and would compact the transcript.
	config.Profiles["claude"] = core.NewHarnessProfile(core.HarnessKindClaude, profileHome)
	controller := preflightController(config, session)
	requireNoError(t, store.SaveState(&controller.State))

	err := store.WorkerTestScopeAsync(context.Background(), sessionID, func(ctx context.Context) error {
		_, err := controller.ResumeSessionControlled(
			ctx,
			sessionID,
			"claude",
			"local-bare",
			store.SessionResumeOptions{},
			core.ProcessExecutor{},
		)
		return err
	})
	if err == nil {
		t.Fatal("a resume without a worker binary succeeded")
	}

	detail := alternateErrorText(err)
	if !strings.Contains(detail, "preflight the worker binary before provisioning") {
		t.Fatalf("%s", detail)
	}
	if !strings.Contains(detail, "absent-worker") {
		t.Fatalf("%s", detail)
	}
	if strings.Contains(detail, "compact the cross-harness handoff transcript") {
		t.Fatalf("compaction must not run for a resume that cannot install a worker: %s", detail)
	}
	if got := controller.State.Sessions.GetShared(sessionID).State; got != core.SessionStateStopped {
		t.Fatalf("state = %q, want stopped", got)
	}
}

func TestLostBundleSessionsReachResumeCompatibilityBeforeTheRecordChanges(t *testing.T) {
	// Resume reads the session's saved record, so the test needs its own store.
	directory := t.TempDir()
	if _, ok := os.LookupEnv(failedLostBundleResumeChild); !ok {
		runIsolatedChild(t, failedIsolatedTest(t).
			Env(failedLostBundleResumeChild, "1").
			IsolatedStore(directory))
		return
	}
	sessionID := failedSessionID
	checkpointMetadata := WriteCheckpointGateArchive(directory, sessionID, 3)
	// Each call builds a record of its own, so the comparison against the
	// previous record cannot be satisfied by memory the resume shares.
	lostSession := func() core.SessionRecord {
		session := store.CheckpointTestSession(sessionID)
		session.State = core.SessionStateLost
		archive := checkpointMetadata
		session.Checkpoint = &archive
		return session
	}
	session := lostSession()
	previous := lostSession()
	profileHome := filepath.Join(directory, "profile")
	requireNoError(t, os.MkdirAll(profileHome, 0o777))
	config := core.DefaultConfig()
	config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, profileHome)
	if config.Targets == nil {
		config.Targets = map[string]core.TargetTemplate{}
	}
	config.Targets["localhost"] = core.TargetTemplateLocalBare{}
	controller := preflightController(config, session)

	resume := func(target string, executor core.CommandExecutor) error {
		return store.WorkerTestScopeAsync(context.Background(), sessionID, func(ctx context.Context) error {
			_, err := controller.ResumeSessionControlled(
				ctx,
				sessionID,
				"codex",
				target,
				store.SessionResumeOptions{},
				executor,
			)
			return err
		})
	}

	err := resume("localhost", &RefusingExecutor{Value: "resume before rejecting the target"})
	if err == nil {
		t.Fatal("resuming a lost bundle session onto a local bare target succeeded")
	}
	detail := alternateErrorText(err)
	if (core.TargetTemplateLocalBare{}).HostOS().IsWindows() {
		// A cross-OS resume is refused before inspecting the bundle.
		if !strings.Contains(detail, "#1957") {
			t.Fatalf("%s", detail)
		}
	} else {
		if !strings.Contains(detail, "created from a project bundle") {
			t.Fatalf("%s", detail)
		}
		if !strings.Contains(detail, "resume it on a container, SSH, or EC2 target") {
			t.Fatalf("%s", detail)
		}
	}
	if got := *controller.State.Sessions.GetShared(sessionID); !reflect.DeepEqual(got, previous) {
		t.Fatalf("the refused resume changed the record:\n got %#v\nwant %#v", got, previous)
	}

	retired, err := core.UnmarshalTargetTemplateJSON([]byte(
		`{"kind": "aws-ec2", "region": "us-east-1", "launch_template": "lt-old", "ssh_user": "ubuntu"}`))
	requireNoError(t, err)
	controller.Config.Targets["retired-ec2"] = retired
	err = resume("retired-ec2", &RefusingExecutor{Value: "retired EC2 resume must not execute a command"})
	if err == nil {
		t.Fatal("resuming onto a retired EC2 target succeeded")
	}
	if !strings.Contains(alternateErrorText(err), core.LegacyEC2TargetRefusal().Message()) {
		t.Fatalf("%s", alternateErrorText(err))
	}
	if got := *controller.State.Sessions.GetShared(sessionID); !reflect.DeepEqual(got, previous) {
		t.Fatalf("the refused resume changed the record:\n got %#v\nwant %#v", got, previous)
	}
}

// failedRollbackPreviousSession is the stopped record a failed resume
// returns to. Every call builds a new one, as `previous.clone()` does.
func failedRollbackPreviousSession() core.SessionRecord {
	runtimeSettings := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalBare{})
	nativeSessionID := "native-session"
	return core.SessionRecord{
		PublishedMirrorAtMs:       nil,
		LifecycleGenerationPinned: false,
		OracleChoice:              nil,

		NotificationsIgnored:      false,
		Project:                   nil,
		TargetRuntime:             &runtimeSettings,
		MachineID:                 nil,
		LaunchBase:                nil,
		LaunchBranch:              nil,
		Checkout:                  nil,
		Publication:               nil,
		BuildCache:                nil,
		ContainerWorkspace:        nil,
		Subagents:                 nil,
		CreateManagedWorktree:     nil,
		WorkspaceID:               core.DefaultWorkspaceID,
		Archived:                  false,
		ID:                        failedSessionID,
		Title:                     "imported session",
		HarnessKind:               core.HarnessKindCodex,
		LastProfile:               "codex-old",
		StagedAwsProfile:          nil,
		BundleID:                  "project",
		ProjectDirectory:          nil,
		ManagedWorktree:           nil,
		Review:                    nil,
		NoProjectMemory:           false,
		NoGithubEvents:            false,
		NoGithubCredentials:       false,
		TargetTemplateID:          "podman-old",
		AdditionalMounts:          []core.AdditionalMount{},
		State:                     core.SessionStateStopped,
		Target:                    nil,
		NativeSessionID:           &nativeSessionID,
		ACPSessionTitle:           nil,
		SessionTitleOverride:      nil,
		CreatedAt:                 "2026-08-12T00:00:00Z",
		UpdatedAt:                 "2026-08-12T00:00:00Z",
		ViewedThroughEventOrdinal: 0,
		DraftInput:                "",
		LastError:                 nil,
		DismissedFailure:          nil,
		FailureGeneration:         0,
		LastCheckpointError:       nil,
		Checkpoint:                nil,
	}
}

func TestFailedResumeRollsBackOnlyAfterTargetCleanup(t *testing.T) {
	previous := failedRollbackPreviousSession()
	partialTarget := func() core.TargetLocator {
		return core.TargetLocatorLocalPodman{
			BorrowedFrom:     nil,
			ContainerID:      "partial-container",
			WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{},
		}
	}
	destination, err := core.UnmarshalTargetTemplateJSON([]byte(`{"kind":"local-podman","image":"test"}`))
	requireNoError(t, err)
	destinationRuntime := func() *core.TargetRuntimeSettings {
		settings := core.TargetRuntimeSettingsFromTemplate(destination)
		return &settings
	}

	cleaned := failedRollbackPreviousSession()
	cleaned.State = core.SessionStateError
	cleaned.LastProfile = "codex-new"
	cleaned.Target = partialTarget()
	cleaned.TargetRuntime = destinationRuntime()

	failure := wtcApplyFailedResumeRollback(&cleaned, &previous, "worker upload failed", nil)

	if cleaned.State != core.SessionStateStopped {
		t.Fatalf("state = %q, want stopped", cleaned.State)
	}
	if cleaned.LastProfile != "codex-old" {
		t.Fatalf("last profile = %q, want codex-old", cleaned.LastProfile)
	}
	if cleaned.Target != nil {
		t.Fatalf("target = %#v, want none", cleaned.Target)
	}
	if !reflect.DeepEqual(cleaned.TargetRuntime, previous.TargetRuntime) {
		t.Fatalf("target runtime = %#v, want %#v", cleaned.TargetRuntime, previous.TargetRuntime)
	}
	if failure.Error() != "worker upload failed" {
		t.Fatalf("failure = %q", failure.Error())
	}
	if cleaned.LastError == nil || *cleaned.LastError != "resume failed: worker upload failed" {
		t.Fatalf("last error = %v", cleaned.LastError)
	}

	cleanupFailed := failedRollbackPreviousSession()
	cleanupFailed.State = core.SessionStateError
	cleanupFailed.LastProfile = "codex-new"
	cleanupFailed.Target = partialTarget()
	cleanupFailed.TargetRuntime = destinationRuntime()
	partialCheckout := ManagedRawSession(core.ManagedWorktreeTargetLocal{})
	cleanupFailed.ProjectDirectory = cloneOptionalString(partialCheckout.ProjectDirectory)
	if partialCheckout.ManagedWorktree != nil {
		worktree := *partialCheckout.ManagedWorktree
		cleanupFailed.ManagedWorktree = &worktree
	}

	cleanupError := "podman rm failed"
	failure = wtcApplyFailedResumeRollback(&cleanupFailed, &previous, "worker upload failed", &cleanupError)

	if cleanupFailed.State != core.SessionStateError {
		t.Fatalf("state = %q, want error", cleanupFailed.State)
	}
	if cleanupFailed.LastProfile != "codex-new" {
		t.Fatalf("last profile = %q, want codex-new", cleanupFailed.LastProfile)
	}
	if !reflect.DeepEqual(cleanupFailed.Target, partialTarget()) {
		t.Fatalf("target = %#v, want %#v", cleanupFailed.Target, partialTarget())
	}
	if !reflect.DeepEqual(cleanupFailed.TargetRuntime, destinationRuntime()) {
		t.Fatalf("target runtime = %#v, want %#v", cleanupFailed.TargetRuntime, destinationRuntime())
	}
	if !reflect.DeepEqual(cleanupFailed.ProjectDirectory, partialCheckout.ProjectDirectory) {
		t.Fatalf("project directory = %v, want %v", cleanupFailed.ProjectDirectory, partialCheckout.ProjectDirectory)
	}
	if !reflect.DeepEqual(cleanupFailed.ManagedWorktree, partialCheckout.ManagedWorktree) {
		t.Fatalf("managed worktree = %#v, want %#v", cleanupFailed.ManagedWorktree, partialCheckout.ManagedWorktree)
	}
	if !strings.Contains(failure.Error(), "cleanup") {
		t.Fatalf("failure = %q", failure.Error())
	}
}

// Provisioning runs after the resumed record is persisted, so the durable
// mounts the executor reads are the ones resume just committed
// (`FailingPreflightExecutor`).
type failedPreflightObservation struct {
	mu                       sync.Mutex
	mountsDuringProvisioning *[]core.AdditionalMount
	admissionNotified        atomic.Bool
}

func (o *failedPreflightObservation) executor(t *testing.T) *ctlTestExecutor {
	return &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		// Provisioning probes the mount source's filesystem before it
		// builds the run arguments; a local disk keeps the overlay.
		if command.Purpose == "probe mount source filesystem" {
			return core.CommandOutput{Status: 0, Stdout: []byte("ext4\n"), Stderr: []byte{}}, nil
		}
		if command.Program != "podman" {
			t.Errorf("provisioning ran %q, want podman", command.Program)
		}
		if !o.admissionNotified.Load() {
			t.Error("provisioning preceded durable acceptance")
		}
		o.mu.Lock()
		defer o.mu.Unlock()
		if o.mountsDuringProvisioning == nil {
			durable, err := store.LoadState()
			if err != nil {
				t.Errorf("load the durable state: %v", err)
				return core.CommandOutput{}, err
			}
			record := durable.Sessions.GetShared(failedSessionID)
			if record == nil {
				t.Errorf("the durable state has no session %s", failedSessionID)
				return core.CommandOutput{}, fmt.Errorf("unknown session %s", failedSessionID)
			}
			if record.TargetRuntime == nil || record.TargetRuntime.Kind != "local-podman" {
				t.Errorf("resume persists destination settings before provisioning: %#v", record.TargetRuntime)
			}
			mounts := slices.Clone(record.AdditionalMounts)
			o.mountsDuringProvisioning = &mounts
		}
		return core.CommandOutput{
			Status: 1,
			Stdout: []byte{},
			Stderr: []byte("podman is temporarily unavailable"),
		}, nil
	}}
}

func TestFailedResumeProvisioningPreservesCheckpointAndProjectionLineage(t *testing.T) {
	if runtime.GOOS == "darwin" {
		t.Skip("local Podman is unavailable on macOS; Linux provides the target proof")
	}
	// MJ_DATA_DIR is process-global, so run the database-backed half in an
	// exact child test instead of racing unrelated tests in this process.
	if _, ok := os.LookupEnv(failedResumeRollbackChild); !ok {
		runIsolatedChild(t, failedIsolatedTest(t).
			Env(failedResumeRollbackChild, "1").
			// A remote target needs a portable worker; any existing file
			// satisfies the preflight so the test reaches provisioning.
			Env("MJ_WORKER_BINARY", core.TestWorkerExecutable()).
			Env("MJ_DATA_DIR", t.TempDir()).
			Env("GH_TOKEN", "test-token"))
		return
	}
	// Alone in this child process, so it installs the one writer.
	installIsolatedWriter(t)

	dataDirectory, ok := os.LookupEnv("MJ_DATA_DIR")
	if !ok {
		t.Fatal("the child has no MJ_DATA_DIR")
	}
	archiveDirectory := filepath.Join(dataDirectory, "archives")
	requireNoError(t, os.MkdirAll(archiveDirectory, 0o777))
	sessionID := failedSessionID
	checkpointMetadata := WriteNetworkCheckpointArchive(archiveDirectory, sessionID, 7)
	archive, err := checkpoint.VerifyArchiveStreaming(checkpointMetadata.ArchivePath)
	requireNoError(t, err)
	expectedProjection, err := transcript.MaterializedSessionFromCanonical(sessionID, &archive.CanonicalSession)
	requireNoError(t, err)

	newSession := func() core.SessionRecord {
		session := store.CheckpointTestSession(sessionID)
		session.State = core.SessionStateStopped
		archived := checkpointMetadata
		session.Checkpoint = &archived
		session.AdditionalMounts = []core.AdditionalMount{{
			Source:      "/host/old",
			Destination: "/mnt/old",
			Access:      core.MountAccessCow,
		}}
		return session
	}
	session := newSession()
	previous := newSession()
	resumedMounts := []core.AdditionalMount{{
		Source:      "/host/new",
		Destination: "/mnt/new",
		Access:      core.MountAccessCow,
	}}
	profileHome := filepath.Join(dataDirectory, "profile")
	requireNoError(t, os.MkdirAll(profileHome, 0o777))
	config := core.DefaultConfig()
	config.Profiles["codex"] = loggedInCodexProfile(t, profileHome)
	hostClone := filepath.Join(dataDirectory, "host-clone-that-no-longer-exists")
	config.Bundles["project"] = core.ProjectBundle{
		PrimaryRepo: "project",
		Repositories: []core.ProjectRepository{{
			ID:          "project",
			Github:      nil,
			Local:       &hostClone,
			Destination: "project",
			GitRef:      nil,
		}},
	}
	if config.Targets == nil {
		config.Targets = map[string]core.TargetTemplate{}
	}
	config.Targets["podman"] = core.TargetTemplateLocalPodman{
		ContainerTemplate: core.ContainerTemplate{
			Gpus:             nil,
			ShmSize:          nil,
			MemoryHardLimit:  nil,
			BuildCache:       nil,
			Image:            "example.invalid/hel-test:latest",
			PullPolicy:       core.ImagePullPolicyAuto,
			Platform:         nil,
			CPUs:             nil,
			Memory:           nil,
			Environment:      core.NewEnvironment(),
			WorkspaceStorage: core.PodmanWorkspaceStoragePodmanVolume{},
		},
	}
	controller := preflightController(config, session)
	requireNoError(t, store.SaveState(&controller.State))
	requireNoError(t, store.SaveMaterializedSession(&expectedProjection))

	requestedMounts := slices.Clone(resumedMounts)
	observation := &failedPreflightObservation{}
	executor := observation.executor(t)
	err = store.WorkerTestScopeAsync(context.Background(), sessionID, func(ctx context.Context) error {
		_, err := controller.ResumeSessionControlledWithRepositoryPreflightAndAdmission(
			ctx,
			sessionID,
			"codex",
			"podman",
			store.SessionResumeOptions{AdditionalMounts: &requestedMounts},
			nil,
			executor,
			func() {
				durable, err := store.LoadState()
				if err != nil {
					t.Errorf("load the durable state: %v", err)
					return
				}
				accepted := durable.Sessions.GetShared(sessionID)
				if accepted == nil {
					t.Errorf("the durable state has no session %s", sessionID)
					return
				}
				if accepted.State != core.SessionStateProvisioning {
					t.Errorf("accepted state = %q, want provisioning", accepted.State)
				}
				if accepted.LastProfile != "codex" {
					t.Errorf("accepted profile = %q, want codex", accepted.LastProfile)
				}
				if accepted.TargetTemplateID != "podman" {
					t.Errorf("accepted target = %q, want podman", accepted.TargetTemplateID)
				}
				if !reflect.DeepEqual(accepted.AdditionalMounts, resumedMounts) {
					t.Errorf("accepted mounts = %#v, want %#v", accepted.AdditionalMounts, resumedMounts)
				}
				observation.mu.Lock()
				observed := observation.mountsDuringProvisioning
				observation.mu.Unlock()
				if observed != nil {
					t.Errorf("provisioning began before acceptance: %#v", *observed)
				}
				if observation.admissionNotified.Swap(true) {
					t.Error("the admission callback ran twice")
				}
			},
		)
		return err
	})
	if err == nil {
		t.Fatal("a resume whose provisioning failed succeeded")
	}
	if !observation.admissionNotified.Load() {
		t.Fatal("the resume was never accepted")
	}
	detail := alternateErrorText(err)
	if !strings.Contains(detail, "podman is temporarily unavailable") {
		t.Fatalf("%s", detail)
	}
	if strings.Contains(detail, "returned to stopped") {
		t.Fatalf("%s", detail)
	}
	if strings.Contains(detail, "unknown session") {
		t.Fatalf("%s", detail)
	}
	if observation.mountsDuringProvisioning == nil || !reflect.DeepEqual(*observation.mountsDuringProvisioning, resumedMounts) {
		t.Fatalf("mounts during provisioning = %v, want %#v", observation.mountsDuringProvisioning, resumedMounts)
	}

	retained := controller.State.Sessions.GetShared(sessionID)
	if retained == nil {
		t.Fatal("the resume dropped the session")
	}
	if retained.State != core.SessionStateStopped {
		t.Fatalf("state = %q, want stopped", retained.State)
	}
	if !reflect.DeepEqual(retained.Checkpoint, previous.Checkpoint) {
		t.Fatalf("checkpoint = %#v, want %#v", retained.Checkpoint, previous.Checkpoint)
	}
	if !reflect.DeepEqual(retained.ManagedWorktree, previous.ManagedWorktree) {
		t.Fatalf("managed worktree = %#v, want %#v", retained.ManagedWorktree, previous.ManagedWorktree)
	}
	if info, err := os.Stat(checkpointMetadata.ArchivePath); err != nil || !info.Mode().IsRegular() {
		t.Fatalf("the checkpoint archive is gone: %v", err)
	}

	durable, err := store.LoadState()
	requireNoError(t, err)
	durableSession := durable.Sessions.GetShared(sessionID)
	if durableSession == nil {
		t.Fatal("the durable state dropped the session")
	}
	if durableSession.State != core.SessionStateStopped {
		t.Fatalf("durable state = %q, want stopped", durableSession.State)
	}
	if !reflect.DeepEqual(durableSession.Checkpoint, previous.Checkpoint) {
		t.Fatalf("durable checkpoint = %#v, want %#v", durableSession.Checkpoint, previous.Checkpoint)
	}
	if !reflect.DeepEqual(durableSession.AdditionalMounts, resumedMounts) {
		t.Fatalf("durable mounts = %#v, want %#v", durableSession.AdditionalMounts, resumedMounts)
	}
	loaded, err := store.LoadMaterializedSession(sessionID)
	requireNoError(t, err)
	if loaded == nil {
		t.Fatal("the durable projection is gone")
	}
	failedRequireSameJSON(t, "durable projection", *loaded, expectedProjection)
}

type rollbackNoticeRecorder struct {
	core.CommandExecutor
	retained []string
}

func (r *rollbackNoticeRecorder) ReportSessionNotice(notice core.SessionNotice) {
	r.retained = append(r.retained, notice.Words.English())
}

func TestRollbackNoticesThroughExecutorViews(t *testing.T) {
	var progress noticeRecorder
	recorder := rollbackNoticeRecorder{CommandExecutor: &progress}
	view := core.NewWithoutDeadline(core.NewCleanupTimeout(core.NewShutdownOnly(&recorder), time.Second))
	defer view.End()
	cross := &crossHarnessProvisionExecutor[*core.WithoutDeadline]{inner: view, cancellation: t.Context()}
	staged := newStagedExecutor(cross, core.ProvisionStage{Kind: core.ProvisionStageCloning})
	defer staged.End()

	core.NotifySessionNotice(&staged, l10n.Msg("cleanup warning"))
	staged.NotifyNotice(l10n.Msg("progress"))
	core.NotifySessionNotice(&progress, l10n.Msg("plain executor warning"))
	if !slices.Equal(recorder.retained, []string{"cleanup warning"}) || !slices.Equal(progress.notices, []string{"progress", "plain executor warning"}) {
		t.Fatalf("retained=%q progress=%q", recorder.retained, progress.notices)
	}
}

func TestFailedResumeRetiresACheckoutItRecreated(t *testing.T) {
	mirrorCase, inChild := os.LookupEnv(failedRetiredWorktreeResumeChild)
	if !inChild {
		for _, mirrorCase := range []string{"missing", "invalid"} {
			directory := t.TempDir()
			runIsolatedChild(t, failedIsolatedTest(t).
				Env(failedRetiredWorktreeResumeChild, mirrorCase).
				// A remote target needs a portable worker; any existing file
				// satisfies the preflight so the test reaches provisioning.
				Env("MJ_WORKER_BINARY", core.TestWorkerExecutable()).
				Env("MJ_DATA_DIR", filepath.Join(directory, "data")).
				Env("MJ_CONFIG_DIR", filepath.Join(directory, "config")))
		}
		return
	}
	// Alone in this child process, so it installs the one writer.
	installIsolatedWriter(t)

	// FailAfterWorktreeRestore: Git and mkdir restore the checkout, and
	// everything after it fails.
	executor := &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		if command.Program == "git" || command.Program == "mkdir" {
			return core.ProcessExecutor{}.Execute(command)
		}
		return core.CommandOutput{
			Status: 1,
			Stdout: []byte{},
			Stderr: []byte("stop after recreating the checkout"),
		}, nil
	}}

	dataDirectory, ok := os.LookupEnv("MJ_DATA_DIR")
	if !ok {
		t.Fatal("the child has no MJ_DATA_DIR")
	}
	archiveDirectory := filepath.Join(dataDirectory, "archives")
	requireNoError(t, os.MkdirAll(archiveDirectory, 0o777))
	sessionID := failedSessionID
	checkpointMetadata := WriteCheckpointGateArchive(archiveDirectory, sessionID, 7)
	repository := CommittedRepository(t)
	session := ManagedWorktreeSession(repository, sessionID)
	session.Checkpoint = &checkpointMetadata
	worktree := *session.ManagedWorktree
	requireNoError(t, cleanupUnstartedCheckout(core.ProcessExecutor{}, &worktree, BranchDispositionKeep))
	if _, err := os.Stat(worktree.WorktreeRoot); err == nil {
		t.Fatal("the cleanup left the worktree behind")
	}

	profileHome := filepath.Join(dataDirectory, "profile")
	requireNoError(t, os.MkdirAll(profileHome, 0o777))
	config := ResumeCompatibilityConfig()
	config.Profiles["codex"] = loggedInCodexProfile(t, profileHome)
	controller := preflightController(config, session)
	requireNoError(t, store.SaveState(&controller.State))
	mirrorJSON := "{"
	if mirrorCase != "invalid" {
		encoded, err := json.Marshal(map[string]any{
			"files": []any{map[string]any{
				"path": "missing", "sync_type": "whole_file", "inode": nil,
				"storage": "missing", "len": 1, "sha256": nil, "chunk_hashes": []any{},
				"tail_sha256": nil, "page_size": nil, "page_hashes": []any{}, "patches": []any{},
			}},
			"repositories_covered": []any{"project"}, "primary_repository": "project",
			"worker_fields_ordinal": 0, "trigger": "test", "git": map[string]any{"type": "borrowed"},
			"git_ordinal": nil, "git_notices": []any{},
		})
		requireNoError(t, err)
		mirrorJSON = string(encoded)
	}
	_, err := store.PublishTestGeneration(sessionID, 1, 0, "bad", mirrorJSON, false)
	requireNoError(t, err)

	// The local mbx release runs through a POSIX shell.
	var progress noticeRecorder
	executor.notice = func(notice string) { progress.notices = append(progress.notices, notice) }
	recorder := rollbackNoticeRecorder{CommandExecutor: executor}
	if runtime.GOOS != "windows" {
		bin := t.TempDir()
		core.InstallScriptOnlyFake(bin, "mbx", `#!/bin/sh
[ "$1" = --version ] && exit 0
echo "rollback cache failure" >&2
exit 1
`)
		t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
		t.Cleanup(buildcache.EnableForTest())
	}

	err = store.WorkerTestScopeAsync(context.Background(), sessionID, func(ctx context.Context) error {
		_, err := controller.ResumeSessionControlled(
			ctx,
			sessionID,
			"codex",
			"local-bare",
			store.SessionResumeOptions{},
			&recorder,
		)
		return err
	})
	if err == nil {
		t.Fatal("a resume that stopped after recreating the checkout succeeded")
	}

	if got := alternateErrorText(err); !strings.Contains(got, "stop after recreating the checkout") || strings.Contains(got, "rollback cache failure") {
		t.Fatalf("%s", alternateErrorText(err))
	}
	if _, err := os.Stat(worktree.WorktreeRoot); err == nil {
		t.Fatal("the failed resume left the recreated checkout behind")
	}
	if got := controller.State.Sessions.GetShared(sessionID).State; got != core.SessionStateStopped {
		t.Fatalf("state = %q, want stopped", got)
	}
	output, err := core.Capture(context.Background(), exec.Command(
		"git", "-C", repository, "show-ref", "--verify", "refs/heads/"+worktree.Branch))
	requireNoError(t, err)
	if !output.Status.Success() {
		t.Fatalf("resume rollback must retain the branch: %s", core.LossyUTF8(output.Stderr))
	}
	if runtime.GOOS != "windows" {
		failures := buildcache.RecentReleaseFailures()
		if len(failures) != 1 || !strings.Contains(failures[0].Error, "rollback cache failure") {
			t.Fatalf("expected failed mbx cleanup, got %+v", failures)
		}
		if !slices.ContainsFunc(recorder.retained, func(n string) bool {
			return strings.Contains(n, "rollback cache failure") && strings.Contains(n, "mj doctor")
		}) {
			t.Fatalf("Resume cleanup warning: retained=%q progress=%q", recorder.retained, progress.notices)
		}
	}
}

func TestFailedResumeMatchingFrontierFencesDelayedPages(t *testing.T) {
	if _, ok := os.LookupEnv(failedMatchingFenceChild); !ok {
		runIsolatedChild(t, failedIsolatedTest(t).
			Env(failedMatchingFenceChild, "1").
			IsolatedStore(t.TempDir()))
		return
	}
	installIsolatedWriter(t)
	directory := t.TempDir()
	sessionID := failedSessionID
	session, _ := resumeOriginMissingNativeHistorySession(t, directory, sessionID)
	requireNoError(t, store.SaveSession(&session))
	canonical := resumeOriginClaudePriorSnapshot()
	canonical.QueuedPrompts = []core.CanonicalQueuedPrompt{{
		CommandID:  "held",
		Content:    []json.RawMessage{json.RawMessage(`{"text":"held","type":"text"}`)},
		QueuedAtMs: 1,
	}}
	projection, err := transcript.MaterializedSessionFromCanonical(sessionID, &canonical)
	requireNoError(t, err)
	for _, discard := range []bool{false, true} {
		requireNoError(t, store.SaveMaterializedSession(&projection))
		if discard {
			requireNoError(t, store.ReplaceMaterializedQueuedPrompts(sessionID, []core.MaterializedQueuedPrompt{}))
		}
		generation, err := store.ReadProjectionGeneration(sessionID)
		requireNoError(t, err)
		restoreProjectionAfterFailedResume(sessionID, &canonical, discard)
		advanced, err := store.ReadProjectionGeneration(sessionID)
		requireNoError(t, err)
		if advanced != generation+1 {
			t.Fatalf("discard=%v: generation = %d, want %d", discard, advanced, generation+1)
		}
		before, err := store.LoadMaterializedSession(sessionID)
		requireNoError(t, err)
		if before == nil {
			t.Fatalf("discard=%v: the projection is gone", discard)
		}
		failedRequireSameJSON(t, fmt.Sprintf("discard=%v: queued prompts", discard), before.QueuedPrompts, projection.QueuedPrompts)
		ordinal := canonical.EventFrontier + 1
		digest := canonical.EventFrontierDigest
		_, err = store.ApplyProjectionPage(sessionID, generation, func(page *store.ProjectionPage) (core.ProjectionApplyOutcome, error) {
			return page.Apply(ordinal, digest, strings.Repeat("f", 64), &core.MaterializedSessionMutation{})
		})
		var superseded *store.ProjectionSupersededError
		if !errors.As(err, &superseded) {
			t.Fatalf("discard=%v: a page from the old generation was not fenced: %v", discard, err)
		}
		after, err := store.LoadMaterializedSession(sessionID)
		requireNoError(t, err)
		if after == nil || !reflect.DeepEqual(after, before) {
			t.Fatalf("discard=%v: a fenced page changed the projection:\n got %#v\nwant %#v", discard, after, before)
		}
	}
}

func TestReplacementShutdownRollbackRequiresCleanDestination(t *testing.T) {
	previous := failedRollbackPreviousSession()
	previous.State = core.SessionStateError
	previous.Target = nil
	previous.SetLastFailure(core.SessionFailureTargetMissing, "spot host lost")
	partial := core.TargetLocatorLocalPodman{ContainerID: "partial", WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
	current := core.SessionRecord{State: core.SessionStateProvisioning, Target: partial, WorkspaceID: "accepted"}
	cleanup := "podman rm failed"
	failure := applyFailedResumeRollbackWithOwnership(&current, &previous, false, "interrupted", &cleanup, true)
	if errors.Is(failure, core.ErrOperationCancelled) || !strings.Contains(failure.Error(), cleanup) ||
		current.State != core.SessionStateError || !reflect.DeepEqual(current.Target, partial) || current.UpdatedAt == previous.UpdatedAt {
		t.Fatalf("partial target lost: %+v, %v", current, failure)
	}
	failure = applyFailedResumeRollbackWithOwnership(&current, &previous, false, "interrupted", nil, true)
	want := previous
	want.WorkspaceID = "accepted"
	if !errors.Is(failure, core.ErrOperationCancelled) || !reflect.DeepEqual(current, want) {
		t.Fatalf("clean rollback: %+v, %v", current, failure)
	}
}

func TestReplacementShutdownRollbackPreservesDurableSource(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	previous := store.CheckpointTestSession(failedSessionID)
	previous.State = core.SessionStateError
	previous.SetLastFailure(core.SessionFailureTargetMissing, "spot host lost")
	requireNoError(t, store.SaveSession(&previous))
	for _, preserve := range []bool{true, false} {
		current := previous
		current.State = core.SessionStateProvisioning
		current.LastError = nil
		current.UpdatedAt = now()
		requireNoError(t, store.SaveResumedSession(&current, nil))
		c, err := ControllerLoad()
		requireNoError(t, err)
		failure, err := c.RollbackFailedResume(t.Context(), previous.ID, &previous, nil, false, errors.New("upload interrupted"), preserve, nil)
		requireNoError(t, err)
		got, err := store.ReadDurableSessionRecord(previous.ID)
		requireNoError(t, err)
		if preserve {
			if !errors.Is(failure, core.ErrOperationCancelled) || got.State != previous.State || got.Target != nil || got.UpdatedAt != previous.UpdatedAt ||
				!reflect.DeepEqual(got.LastError, previous.LastError) || !reflect.DeepEqual(got.LastFailure, previous.LastFailure) {
				t.Fatalf("shutdown rollback: %+v, %v", got, failure)
			}
		} else if errors.Is(failure, core.ErrOperationCancelled) || got.State != core.SessionStateStopped || got.UpdatedAt == previous.UpdatedAt ||
			got.LastError == nil || *got.LastError != "resume failed: upload interrupted" {
			t.Fatalf("ordinary rollback: %+v, %v", got, failure)
		}
	}
}

// Releases before 2.61.0 closed a running sub-agent through the ordinary
// checkpoint, so an upgraded store can hold a stopped sub-agent that borrows
// its parent's checkout and still names that archive. Its harness starts in
// the parent's checkout (here a subdirectory of it), so a restore of its own
// would key its history to a directory the harness never opens. Resume
// refuses it before provisioning anything or touching the parent's checkout.
func TestResumeRefusesABorrowedSubagentsLegacyCheckpoint(t *testing.T) {
	if _, ok := os.LookupEnv(failedBorrowedLegacyResumeChild); !ok {
		directory := t.TempDir()
		runIsolatedChild(t, failedIsolatedTest(t).
			Env(failedBorrowedLegacyResumeChild, "1").
			Env("MJ_DATA_DIR", filepath.Join(directory, "data")).
			Env("MJ_CONFIG_DIR", filepath.Join(directory, "config")))
		return
	}
	// Alone in this child process, so it installs the one writer.
	installIsolatedWriter(t)

	archives := filepath.Join(os.Getenv("MJ_DATA_DIR"), "archives")
	requireNoError(t, os.MkdirAll(archives, 0o777))
	const parentID = "11111111111111111111111111111111"
	childID := failedSessionID
	checkout := CommittedRepository(t)
	// The release that wrote the archive captured a raw checkout's Git
	// metadata, and the harness's history under the directory it ran in.
	snapshot, err := checkpoint.CollectGitMetadataSnapshot(checkpoint.SystemGit{}, checkout, &checkpoint.GitCollectionSpec{
		ID:                  "project",
		RelativeDestination: "project",
		History:             checkpoint.GitHistoryModeNoBundle{},
	})
	requireNoError(t, err)
	input := CheckpointArchiveInput(childID, 2, []checkpoint.RepositorySnapshot{snapshot}, []core.NativeArtifact{{
		RelativePath: filepath.Join("projects", checkpoint.ClaudeProjectSlug(filepath.Join(checkout, "nested")), "native-session.jsonl"),
		Data:         core.NativeArtifactDataBytes("history\n"),
		Mode:         0o600,
	}})
	input.Session.HarnessKind = core.HarnessKindClaude
	input.Session.ProfileID = "claude"
	archived := WriteCheckpointArchiveInput(archives, childID, input)
	// The parent kept working after the child closed.
	requireNoError(t, os.WriteFile(filepath.Join(checkout, "nested", "file.txt"), []byte("parent edit\n"), 0o666))

	parent := store.CheckpointTestSession(parentID)
	parent.HarnessKind = core.HarnessKindClaude
	parent.LastProfile = "claude"
	parent.TargetTemplateID = "local-bare"
	runtimeSettings := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalBare{})
	parent.TargetRuntime = &runtimeSettings
	parent.ProjectDirectory = &checkout
	parent.Target = core.TargetLocatorLocalBare{WorkerRoot: core.CurrentDataLayout().WorkerRoot(parentID)}
	requireNoError(t, store.SaveSession(&parent))
	// The child keeps the parent's directory, as the upgrade preserved it.
	child := parent
	child.ID = childID
	child.State = core.SessionStateStopped
	child.Target = nil
	child.Checkpoint = &archived
	relation := core.SubagentRecord{
		Kind:             core.SubagentKindWorker,
		ChildSessionID:   childID,
		ParentSessionID:  parentID,
		TaskName:         "inspect",
		ProfileID:        "claude",
		WorkingDirectory: "nested",
		InitialPrompt:    "inspect",
		RequestKey:       "inspect",
		CreatedAt:        child.CreatedAt,
	}
	requireNoError(t, store.SaveSubagentSession(&child, &relation))
	state, err := store.LoadState()
	requireNoError(t, err)
	if owner, ok := state.EnvironmentOwnerID(childID); !ok || owner != parentID {
		t.Fatalf("environment owner = %q, %v", owner, ok)
	}
	config := ResumeCompatibilityConfig()
	config.Profiles["claude"] = core.NewHarnessProfile(core.HarnessKindClaude, t.TempDir())
	controller := &Controller{Config: config, State: state}

	parentCheckout := func() string {
		data, err := os.ReadFile(filepath.Join(checkout, "nested", "file.txt"))
		requireNoError(t, err)
		return string(data) +
			store.TestGit(checkout, []string{"status", "--porcelain", "--ignored"}) +
			store.TestGit(checkout, []string{"show-ref", "--head"})
	}
	before := parentCheckout()
	var commands []string
	executor := &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		commands = append(commands, command.Program+" "+strings.Join(command.Args, " "))
		return core.CommandOutput{Status: 1, Stderr: []byte("the test runs nothing")}, nil
	}}
	err = store.WorkerTestScopeAsync(context.Background(), childID, func(ctx context.Context) error {
		_, err := controller.ResumeSessionControlled(ctx, childID, "claude", "local-bare", store.SessionResumeOptions{}, executor)
		return err
	})
	if refusal, ok := core.RefusalOf(err); !ok || refusal.Kind() != core.RefusalKindPrecondition || refusal.Error() != core.BorrowedRecoveryRefusal().Error() {
		t.Fatalf("resume error = %v; commands: %q", err, commands)
	}
	if len(commands) != 0 {
		t.Fatalf("the refused resume ran commands: %q", commands)
	}
	stored, err := store.LoadSessionRecord(childID)
	requireNoError(t, err)
	if stored == nil || stored.State != core.SessionStateStopped || stored.Target != nil ||
		stored.Checkpoint == nil || stored.Checkpoint.Sha256 != archived.Sha256 {
		t.Fatalf("stored child = %+v", stored)
	}
	if stored.HasResumeSource(state.EnvironmentOwners.GetShared(childID)) {
		t.Fatal("borrowed checkpoint offered as a resume source")
	}
	if _, err := os.Stat(core.CurrentDataLayout().WorkerRoot(childID)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("child worker root: %v", err)
	}
	if _, err := os.Stat(filepath.Join(checkout, core.ProjectReportRootDir)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("report directory in the parent's checkout: %v", err)
	}
	if after := parentCheckout(); after != before {
		t.Fatalf("parent checkout changed:\n%s\nbecame\n%s", before, after)
	}
}

func TestMuseResumeWorkspaceRoots(t *testing.T) {
	const child = "MJ_TEST_MUSE_RESUME_ROOTS"
	if os.Getenv(child) == "" {
		// The in-place Nitro case reaches the worker preflight, which only
		// reads the source's build stamp, so it gets the same stamped worker
		// on every OS; the launcher supplies none on Windows.
		runIsolatedChild(t, failedIsolatedTest(t).Env(child, "1").Env("MJ_WORKER_BINARY", core.FakeWorkerDispatcher()).IsolatedStore(t.TempDir()))
		return
	}
	archive := WriteNetworkCheckpointArchive(t.TempDir(), failedSessionID, 3)
	t.Run("missing retained runtime", func(t *testing.T) {
		config := registrationConfig()
		config.Profiles["muse"] = core.NewHarnessProfile(core.HarnessKindMuse, t.TempDir())
		session := store.CheckpointTestSession(failedSessionID)
		session.State = core.SessionStateLost
		session.TargetTemplateID = "removed"
		session.Target = core.TargetLocatorLocalPodman{ContainerID: "test", WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
		session.Checkpoint = &archive
		c := preflightController(config, session)
		err := store.WorkerTestScopeAsync(t.Context(), session.ID, func(ctx context.Context) error {
			_, err := c.planInPlaceRestore(&session, "muse", session.TargetTemplateID, core.ProcessExecutor{}, inPlaceRestoreModeLegacyRecovery{}, nil)
			return err
		})
		_, missing := config.ConfiguredTarget(session.TargetTemplateID)
		want, _ := core.RefusalOf(missing)
		if got, ok := core.RefusalOf(err); !ok || !got.Equal(want) || got.Words().IsZero() {
			t.Fatalf("restore error = %v, want localized refusal %v", err, want)
		}
	})
	mounts := []core.AdditionalMount{{Source: t.TempDir(), Destination: "/extra", Access: core.MountAccessRo}}
	for _, tc := range []struct {
		name, target string
		roots        string
		refused      bool
	}{
		{"in place applied directories", "podman", "directories", true},
		{"in place multi", "podman", "multi", true},
		{"cross target multi", "other", "multi", true},
		{"destination directories", "other", "directories", true},
		{"single repository", "other", "single", false},
		{"single repository Nitro", "nitro", "single", false},
		{"folder", "other", "folder", false},
		{"folder Nitro", "nitro", "folder", false},
		{"saved directories Nitro", "nitro", "directories", false},
		{"multi saved directories Nitro", "nitro", "multi directories", true},
		{"in place applied directories Nitro", "nitro", "applied", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := registrationConfig()
			config.Profiles["muse"] = core.NewHarnessProfile(core.HarnessKindMuse, t.TempDir())
			config.Targets["other"] = config.Targets["podman"]
			config.Targets["nitro"] = core.TargetTemplateSshNitro{SSH: core.SshConnection{Host: "builder"}, ContainerTemplate: containerTarget("image", core.ImagePullPolicyAuto)}
			session := store.CheckpointTestSession(failedSessionID)
			session.State = core.SessionStateLost
			if tc.roots == "folder" {
				session.ProjectDirectory = ctlStr(t.TempDir())
				session.TargetTemplateID = "local"
				config.Targets["local"] = core.TargetTemplateLocalBare{}
			}
			if tc.roots == "multi" || tc.roots == "multi directories" || tc.roots == "folder" {
				b := config.Bundles[session.BundleID]
				b.Repositories = append(b.Repositories, core.ProjectRepository{ID: "second", Destination: "second", Github: ctlStr("owner/second")})
				config.Bundles[session.BundleID] = b
			}
			var options store.SessionResumeOptions
			if tc.target == "podman" {
				session.Target = core.TargetLocatorLocalPodman{ContainerID: "test", WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
				session.Checkpoint = &archive
				if tc.roots == "directories" {
					session.TargetRuntime = &core.TargetRuntimeSettings{ContainerSettings: &core.ContainerSettings{AdditionalMounts: mounts}}
				}
			} else if tc.roots == "applied" {
				session.TargetTemplateID = "nitro"
				containerID, err := core.ResourceName(session.ID)
				if err != nil {
					t.Fatal(err)
				}
				session.Target = core.TargetLocatorSshNitro{Host: "builder", ContainerID: containerID}
				session.Checkpoint = &archive
				settings := core.TargetRuntimeSettingsFromTemplate(config.Targets[tc.target])
				settings.ContainerSettings = &core.ContainerSettings{AdditionalMounts: mounts}
				session.TargetRuntime = &settings
			} else if tc.roots == "directories" || tc.roots == "multi directories" {
				if tc.target == "nitro" {
					session.AdditionalMounts = mounts
				} else {
					session.Checkpoint = &archive
					options.AdditionalMounts = &mounts
				}
			}
			c := preflightController(config, session)
			err := store.WorkerTestScopeAsync(t.Context(), session.ID, func(ctx context.Context) error {
				if tc.target == "podman" || tc.roots == "applied" {
					_, err := c.planInPlaceRestore(&session, "muse", tc.target, core.ProcessExecutor{}, inPlaceRestoreModeLegacyRecovery{}, nil)
					return err
				}
				_, err := c.ResumeSessionControlled(ctx, session.ID, "muse", tc.target, options, core.ProcessExecutor{})
				return err
			})
			// Without an archive, a single root reaches recovery. A multi-repository bundle must fail before that step.
			if tc.roots == "applied" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if !tc.refused {
				requireErrorContains(t, err, noRecoveryCopyRefusal().Error())
				return
			}
			requireUnusableRefusal(t, err, "one workspace root")
			refusal, _ := core.RefusalOf(err)
			words, _ := core.WorkspaceLaunchRefusal(core.HarnessKindMuse, nil, true)
			fr := l10n.For("fr")
			if got := refusal.MessageIn(fr); got != words.In(fr) || got == words.English() {
				t.Fatalf("French refusal = %q, want %q", got, words.In(fr))
			}
		})
	}
}
