// Port of the tests of mj-controller/src/controller/lifecycle/tests.rs from
// `destroying_a_managed_clone_releases_its_mbx_build_state_once_the_checkout_is_gone`
// through `report_removal_failure_does_not_fail_child_destroy` (part B, first
// third): releasing mbx build state when a workspace goes, and destroying
// sessions and sub-agents.

package controller

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/buildcache"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// Hard-won: 741163fe: removed cross-filesystem clone state remained in the shared mbx store
func TestDestroyingAManagedCloneReleasesItsMbxBuildStateOnceTheCheckoutIsGone(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	t.Cleanup(buildcache.EnableForTest())
	directory := t.TempDir()
	repository := CommittedRepository(t)
	sessionID := "0123456789abcdef0123456789abcdef"
	workerRoot := filepath.Join(directory, sessionID)
	requireNoError(t, os.MkdirAll(workerRoot, 0o777))
	controller := runningManagedCloneController(repository, workerRoot, sessionID)
	checkout := filepath.Join(repository, ".mj/clones", sessionID)
	if _, err := os.Stat(checkout); err != nil {
		t.Fatalf("the clone checkout does not exist: %v", err)
	}
	executor := &realTargetsRecordedRelease{releaseStatus: 0, checkout: checkout}

	PersistControllerFixture(&controller)
	err := store.WorkerTestScope(context.Background(), sessionID, func(ctx context.Context) error {
		_, err := controller.forceDestroySessionWith(ctx, sessionID, executor, BranchDispositionKeep, func(string) error { return nil })
		return err
	})
	requireNoError(t, err)

	releases := executor.recorded()
	if len(releases) != 1 {
		t.Fatalf("%+v", releases)
	}
	release := releases[0]
	if release.checkoutPresent {
		t.Fatal("mbx is told only after the checkout is gone")
	}
	arguments := releaseArguments(t, &release.command)
	if arguments[0] != "native" {
		t.Fatalf("%+v", release)
	}
	// `$5` is the root newer mbx cleans with `clean --under`; the paths after
	// it are the fallback for older mbx. A clone's root is its checkout.
	if arguments[4] != checkout {
		t.Fatalf("the clone is the released root: %q != %q", arguments[4], checkout)
	}
	if !slices.Equal(arguments[5:], []string{checkout}) {
		t.Fatalf("the clone is the only fallback workspace: %q", arguments[5:])
	}
	if controller.State.Sessions.ContainsKey(sessionID) {
		t.Fatal("the session record remains")
	}
}

func TestAFailedMbxReleaseStillDestroysTheSessionAndIsReportedByDoctor(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	t.Cleanup(buildcache.EnableForTest())
	directory := t.TempDir()
	repository := CommittedRepository(t)
	sessionID := "0123456789abcdef0123456789abcdef"
	workerRoot := filepath.Join(directory, sessionID)
	requireNoError(t, os.MkdirAll(workerRoot, 0o777))
	controller := runningManagedCloneController(repository, workerRoot, sessionID)
	checkout := filepath.Join(repository, ".mj/clones", sessionID)
	executor := &realTargetsRecordedRelease{releaseStatus: 1, checkout: checkout}

	PersistControllerFixture(&controller)
	err := store.WorkerTestScope(context.Background(), sessionID, func(ctx context.Context) error {
		_, err := controller.forceDestroySessionWith(ctx, sessionID, executor, BranchDispositionKeep, func(string) error { return nil })
		return err
	})
	requireNoError(t, err)

	if len(executor.recorded()) != 1 {
		t.Fatalf("%+v", executor.recorded())
	}
	if _, err := os.Stat(checkout); err == nil {
		t.Fatal("the checkout remains")
	}
	if _, err := os.Stat(workerRoot); err == nil {
		t.Fatal("the worker root remains")
	}
	if controller.State.Sessions.ContainsKey(sessionID) {
		t.Fatal("the session record remains")
	}
	failures := buildcache.RecentReleaseFailures()
	if len(failures) != 1 {
		t.Fatalf("%+v", failures)
	}
	if failures[0].Host != "local" {
		t.Fatalf("host = %q", failures[0].Host)
	}
	if !strings.Contains(failures[0].Error, "permission denied") {
		t.Fatalf("%+v", failures)
	}
	if !strings.Contains(failures[0].Remediation, "mbx clean "+checkout) {
		t.Fatalf("%+v", failures)
	}
}

func TestDestroyingAnSshBareSessionReleasesEachRepositoryOnItsHost(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	t.Cleanup(buildcache.EnableForTest())
	sessionID := "0123456789abcdef0123456789abcdef"
	workspace := ".local/share/hel/workspaces/" + sessionID
	template, err := core.UnmarshalTargetTemplateJSON([]byte(
		`{"kind": "ssh-bare", "host": "build.test", "user": "ubuntu", "permissions": "guardian"}`))
	requireNoError(t, err)
	session := store.CheckpointTestSession(sessionID)
	session.TargetTemplateID = "ssh"
	runtime := core.TargetRuntimeSettingsFromTemplate(template)
	session.TargetRuntime = &runtime
	session.Checkpoint = nil
	session.Target = core.TargetLocatorSshBare{Host: "build.test", Workspace: workspace, WorkerID: nil}
	config := core.DefaultConfig()
	config.Targets["ssh"] = template
	if config.Bundles == nil {
		config.Bundles = map[string]core.ProjectBundle{}
	}
	config.Bundles["project"] = twoRepositoryBundle()
	state := core.NewStateState()
	state.Sessions.Insert(sessionID, session)
	controller := Controller{Config: config, State: state}
	executor := &recordingTargets{}

	PersistControllerFixture(&controller)
	err = store.WorkerTestScope(context.Background(), sessionID, func(ctx context.Context) error {
		_, err := controller.forceDestroySessionWith(ctx, sessionID, executor, BranchDispositionKeep, func(string) error { return nil })
		return err
	})
	requireNoError(t, err)

	releases := executor.releases()
	if len(releases) != 1 {
		t.Fatalf("%d releases: %+v", len(releases), executor.recorded())
	}
	release := releases[0]
	if release.Program != "ssh" {
		t.Fatalf("program = %q", release.Program)
	}
	remote := release.Args[len(release.Args)-1]
	if !strings.Contains(remote, "native") {
		t.Fatal(remote)
	}
	for _, repository := range []string{"app", "lib"} {
		if !strings.Contains(remote, workspace+"/"+repository) {
			t.Fatalf("%s is released: %s", repository, remote)
		}
	}
	removal, ok := executor.position("rm -rf")
	if !ok {
		t.Fatal("the workspace removal ran")
	}
	released, ok := executor.position(releaseLabel)
	if !ok {
		t.Fatal("the release ran")
	}
	if removal >= released {
		t.Fatal("the workspace and its worker go before mbx is told")
	}
	if controller.State.Sessions.ContainsKey(sessionID) {
		t.Fatal("the session record remains")
	}
}

// Hard-won: 741163fe: container workspace state remained cached after the container was removed
func TestRemovingACachedContainerReleasesItsWorkspacesFromTheSharedCache(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	t.Cleanup(buildcache.EnableForTest())
	sessionID := "0123456789abcdef0123456789abcdef"
	controller := stoppedCachedPodmanController(t, sessionID, true)
	archiveDirectory := t.TempDir()
	archive := WriteCheckpointGateArchive(archiveDirectory, sessionID, 7)
	controller.State.Sessions.GetMut(sessionID).Checkpoint = &archive
	executor := &recordingTargets{}

	PersistControllerFixture(&controller)
	manifest, err := core.SerdeJSON(map[string]any{
		"files":                 MirrorGitParts(sessionID, []string{"app", "lib"}),
		"repositories_covered":  []string{"app", "lib"},
		"primary_repository":    "app",
		"worker_fields_ordinal": 0,
		"trigger":               "test",
		"git":                   map[string]any{"type": "borrowed"},
		"git_ordinal":           nil,
		"git_notices":           []string{},
	})
	requireNoError(t, err)
	_, err = store.PublishTestGeneration(sessionID, 1, 0, "complete", string(manifest), false)
	requireNoError(t, err)
	err = store.WorkerTestScope(context.Background(), sessionID, func(ctx context.Context) error {
		return controller.cleanupStoppedTargetWith(ctx, sessionID, executor, func(*core.SessionRecord) error { return nil }, false)
	})
	requireNoError(t, err)

	releases := executor.releases()
	if len(releases) != 1 {
		t.Fatalf("%d releases: %+v", len(releases), executor.recorded())
	}
	arguments := releaseArguments(t, &releases[0])
	// Mode, the recorded store, and no recorded target root (the release script
	// resolves any legacy in-cache root on the host or falls back to `<store>/targets`).
	if !slices.Equal(arguments[:3], []string{"shared", "/srv/mbx-cache", ""}) {
		t.Fatalf("%q", arguments[:3])
	}
	if arguments[3] != core.CurrentDataLayout().MbxDir() {
		t.Fatalf("%q != %q", arguments[3], core.CurrentDataLayout().MbxDir())
	}
	// `$5` is the session's own root for `mbx clean --under`; the
	// repository paths after it are the fallback for older mbx.
	if arguments[4] != "/workspace/"+sessionID {
		t.Fatalf("%q", arguments[4])
	}
	if !slices.Equal(arguments[5:], []string{"/workspace/" + sessionID + "/app", "/workspace/" + sessionID + "/lib"}) {
		t.Fatalf("%q", arguments[5:])
	}
	podmanRemoval, ok := executor.position("podman rm")
	if !ok {
		t.Fatal("the container removal ran")
	}
	released, ok := executor.position(releaseLabel)
	if !ok {
		t.Fatal("the release ran")
	}
	if podmanRemoval >= released {
		t.Fatal("the container goes before mbx is told")
	}
	if controller.State.Sessions.Index(sessionID).Target != nil {
		t.Fatal("the session still has a target")
	}
}

func TestDestroyingASubagentNeverReleasesTheWorkspaceItBorrows(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	t.Cleanup(buildcache.EnableForTest())
	directory := t.TempDir()
	sessionID := "0123456789abcdef0123456789abcdef"
	parentID := "fedcba9876543210fedcba9876543210"
	controller := failedSubagentController(directory, sessionID)
	if controller.Config.Bundles == nil {
		controller.Config.Bundles = map[string]core.ProjectBundle{}
	}
	controller.Config.Bundles["project"] = twoRepositoryBundle()
	podman := StoppedPodmanCleanupController(sessionID).Config.Targets["podman"]
	controller.Config.Targets["podman"] = podman
	child := controller.State.Sessions.GetMut(sessionID)
	// A child runs in its parent's container, workspace and build cache.
	child.TargetTemplateID = "podman"
	parentContainer, err := core.ResourceName(parentID)
	requireNoError(t, err)
	child.Target = core.TargetLocatorLocalPodman{
		BorrowedFrom:     &parentID,
		ContainerID:      parentContainer,
		WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{},
	}
	childWorkspace, err := core.NewContainerWorkspace(parentID)
	requireNoError(t, err)
	child.ContainerWorkspace = &childWorkspace
	child.BuildCache = &core.SessionBuildCache{
		Host:       "local",
		Directory:  "/srv/mbx-cache",
		MaxSize:    nil,
		TargetRoot: nil,
	}
	parent := store.CheckpointTestSession(parentID)
	parent.Target = core.TargetLocatorLocalPodman{
		BorrowedFrom:     nil,
		ContainerID:      parentContainer,
		WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{},
	}
	requireNoError(t, store.SaveSession(&parent))
	controller.State.Sessions.Insert(parentID, parent)
	relation := failedSubagentRelation(sessionID)
	relation.ParentSessionID = parentID
	requireNoError(t, store.SaveSubagentSession(controller.State.Sessions.Index(sessionID), &relation))
	controller.State.Subagents.Insert(sessionID, core.SubagentMetadataFrom(&relation))
	executor := &recordingTargets{}

	PersistControllerFixture(&controller)
	err = store.WorkerTestScope(context.Background(), sessionID, func(ctx context.Context) error {
		_, err := controller.forceDestroySessionWith(ctx, sessionID, executor, BranchDispositionKeep, func(string) error { return nil })
		return err
	})
	requireNoError(t, err)

	if !slices.ContainsFunc(executor.recorded(), func(command core.CommandSpec) bool {
		return command.Purpose == "stop Mjolnir worker daemon"
	}) {
		t.Fatalf("the child's worker was never stopped: %+v", executor.recorded())
	}
	position, ok := executor.position("rm -rf")
	if !ok {
		t.Fatal("the child's private worker state is removed")
	}
	cleanup := executor.recorded()[position]
	if !slices.ContainsFunc(cleanup.Args, func(argument string) bool {
		return strings.Contains(argument, "/workers/"+sessionID)
	}) {
		t.Fatalf("cleanup targets the child's private worker root: %+v", cleanup)
	}
	if slices.ContainsFunc(cleanup.Args, func(argument string) bool {
		return strings.Contains(argument, "/workspace/")
	}) {
		t.Fatalf("cleanup never removes the workspace borrowed from the parent: %+v", cleanup)
	}
	if releases := executor.releases(); len(releases) != 0 {
		t.Fatalf("%+v", releases)
	}
	if controller.State.Sessions.ContainsKey(sessionID) {
		t.Fatal("the session record remains")
	}
}

func TestStartingClosePersistsItsIntentBeforeCheckpointing(t *testing.T) {
	session := store.CheckpointTestSession("0123456789abcdef0123456789abcdef")
	session.State = core.SessionStateRunning
	oldFailure := "old failure"
	session.LastCheckpointError = &oldFailure

	applyCloseCheckpointStarted(&session, "2026-08-14T12:00:00Z")

	if session.State != core.SessionStateClosing {
		t.Fatalf("state = %v", session.State)
	}
	if session.UpdatedAt != "2026-08-14T12:00:00Z" {
		t.Fatalf("updated_at = %q", session.UpdatedAt)
	}
	if session.LastCheckpointError != nil {
		t.Fatalf("last_checkpoint_error = %q", *session.LastCheckpointError)
	}
}

// Hard-won: DSH campaign 2026-10-23 (B-5): destroy after a Move left the Move's checkpoint archive behind
func TestSessionMirrorDestroyRemovesArchivesAndOnlyItsMirror(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	sessionID := "0123456789abcdef0123456789abcdef"
	otherID := "fedcba9876543210fedcba9876543210"
	layout := core.CurrentDataLayout()
	sessions := layout.SessionsDir()
	mirror := layout.SessionMirrorBuildDir(sessionID, core.SessionMirrorLiveDir)
	otherMirror := layout.SessionMirrorBuildDir(otherID, "build")
	requireNoError(t, os.MkdirAll(mirror, 0o777))
	requireNoError(t, os.MkdirAll(otherMirror, 0o777))
	// The record points at the newest archive; the Move's handoff archive is
	// an older file no record refers to.
	requireNoError(t, os.MkdirAll(sessions, 0o777))
	managed := func(id string, frontier uint64, nonce byte) core.CheckpointMetadata {
		archive := WriteCheckpointGateArchive(sessions, id, frontier)
		path := filepath.Join(sessions, id+"-"+strconv.FormatUint(frontier, 10)+"-archive-"+strings.Repeat(string(nonce), 32)+".hel.zip")
		requireNoError(t, os.Rename(archive.ArchivePath, path))
		archive.ArchivePath = path
		return archive
	}
	moveHandoff := managed(sessionID, 317, 'a')
	current := managed(sessionID, 400, 'b')
	other := managed(otherID, 317, 'c')
	session := store.CheckpointTestSession(sessionID)
	session.State = core.SessionStateStopped
	session.Target = nil
	checkpointCopy := current
	session.Checkpoint = &checkpointCopy
	state := core.NewStateState()
	state.Sessions.Insert(sessionID, session)
	controller := Controller{Config: core.DefaultConfig(), State: state}

	PersistControllerFixture(&controller)
	// A lost checkpoint has no transcript to retain. Its absence must
	// not prevent ordinary stopped-session cleanup.
	missing := current
	missing.ArchivePath = filepath.Join(t.TempDir(), "missing.hel.zip")
	requireNoError(t, retainHistoryBeforeDestroy(sessionID, &missing, false))

	// The archive is the only copy. A failed write must leave the session
	// resumable, including its environment.
	db, err := store.OpenConnection(store.DatabasePath())
	requireNoError(t, err)
	defer db.Close()
	_, err = db.Exec("CREATE TRIGGER reject_seed BEFORE INSERT ON history_sessions BEGIN SELECT RAISE(ABORT,'reject seed'); END")
	requireNoError(t, err)
	err = store.WorkerTestScope(context.Background(), sessionID, func(ctx context.Context) error {
		return controller.DestroySessionControlled(ctx, sessionID, core.ProcessExecutor{})
	})
	if err == nil || !strings.Contains(err.Error(), "reject seed") {
		t.Fatalf("checkpoint retention error = %v", err)
	}
	if err := retainHistoryBeforeDestroy(sessionID, &current, true); err == nil || !strings.Contains(err.Error(), "reject seed") {
		t.Fatalf("forced checkpoint retention error = %v", err)
	}
	environments, err := store.WorkerEnvironments(sessionID)
	requireNoError(t, err)
	if len(environments) != 1 || environments[0].Phase == store.EnvironmentPhaseReclaimed {
		t.Fatalf("environment lost after failed retention: %+v", environments)
	}
	_, err = os.Stat(current.ArchivePath)
	requireNoError(t, err)
	_, err = db.Exec("DROP TRIGGER reject_seed")
	requireNoError(t, err)
	err = store.WorkerTestScope(context.Background(), sessionID, func(ctx context.Context) error {
		_, err := controller.forceDestroySessionWith(ctx, sessionID, core.ProcessExecutor{}, BranchDispositionDelete, func(string) error { return nil })
		return err
	})
	requireNoError(t, err)

	if _, err := os.Stat(mirror); err == nil {
		t.Fatal("the session's mirror remains")
	}
	if _, err := os.Stat(otherMirror); err != nil {
		t.Fatalf("the other session's mirror went: %v", err)
	}
	if _, err := os.Stat(moveHandoff.ArchivePath); err == nil {
		t.Fatal("Move archive remains")
	}
	if _, err := os.Stat(current.ArchivePath); err == nil {
		t.Fatal("current archive remains")
	}
	if _, err := os.Stat(other.ArchivePath); err != nil {
		t.Fatalf("another session's archive went: %v", err)
	}
}

func TestForceDestroyWithoutATargetOrArchiveStillRemovesTheRecord(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	sessionID := "0123456789abcdef0123456789abcdef"
	session := store.CheckpointTestSession(sessionID)
	session.State = core.SessionStateProvisioning
	session.Target = nil
	session.Checkpoint = nil
	state := core.NewStateState()
	state.Sessions.Insert(sessionID, session)
	controller := Controller{Config: core.DefaultConfig(), State: state}
	deleted := []string{}

	PersistControllerFixture(&controller)
	err := store.WorkerTestScope(context.Background(), sessionID, func(ctx context.Context) error {
		_, err := controller.forceDestroySessionWith(ctx, sessionID, core.ProcessExecutor{}, BranchDispositionDelete, func(id string) error {
			deleted = append(deleted, id)
			return nil
		})
		return err
	})
	requireNoError(t, err)

	if controller.State.Sessions.ContainsKey(sessionID) {
		t.Fatal("the session record remains")
	}
	if !slices.Equal(deleted, []string{sessionID}) {
		t.Fatalf("deleted = %q", deleted)
	}
}

func TestForceDestroyRemovesAFailedSubagent(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	directory := t.TempDir()
	sessionID := "0123456789abcdef0123456789abcdef"
	workerRoot := filepath.Join(directory, sessionID)
	requireNoError(t, os.MkdirAll(workerRoot, 0o777))
	profile := targets.LocalNestedProfileRoot(sessionID)
	requireNoError(t, os.MkdirAll(profile, 0o777))
	controller := failedSubagentController(workerRoot, sessionID)
	reports := seedChildReports(t, &controller, sessionID, directory)
	deleted := []string{}

	PersistControllerFixture(&controller)
	err := store.WorkerTestScope(context.Background(), sessionID, func(ctx context.Context) error {
		_, err := controller.forceDestroySessionWith(ctx, sessionID, core.ProcessExecutor{}, BranchDispositionKeep, func(id string) error {
			deleted = append(deleted, id)
			return nil
		})
		return err
	})
	requireNoError(t, err)

	if _, err := os.Stat(workerRoot); err == nil {
		t.Fatal("the worker root remains")
	}
	if _, err := os.Stat(profile); err == nil {
		t.Fatal("the nested profile root remains")
	}
	if controller.State.Sessions.ContainsKey(sessionID) {
		t.Fatal("the session record remains")
	}
	if controller.State.Subagents.ContainsKey(sessionID) {
		t.Fatal("the sub-agent record remains")
	}
	if !slices.Equal(deleted, []string{sessionID}) {
		t.Fatalf("deleted = %q", deleted)
	}
	if _, err := os.Stat(filepath.Join(reports, sessionID)); err != nil {
		t.Fatalf("the parent still owns these reports: %v", err)
	}
	if info, err := os.Stat(filepath.Join(reports, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")); err != nil || !info.IsDir() {
		t.Fatalf("the unrelated report directory went: %v", err)
	}
}

// Hard-won: #1331: stopped children have no target and left reports behind on destroy.
func TestDestroyingAStoppedChildRetainsReportsUntilItsParentRetires(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	directory := t.TempDir()
	childID := "0123456789abcdef0123456789abcdef"
	controller := failedSubagentController(filepath.Join(directory, childID), childID)
	reports := seedChildReports(t, &controller, childID, directory)
	child := controller.State.Sessions.GetMut(childID)
	child.State = core.SessionStateStopped
	child.Target = nil
	requireNoError(t, store.SaveSession(child))
	PersistControllerFixture(&controller)
	err := store.WorkerTestScope(context.Background(), childID, func(ctx context.Context) error {
		return controller.DestroySessionControlled(ctx, childID, core.ProcessExecutor{})
	})
	requireNoError(t, err)
	if _, err := os.Stat(filepath.Join(reports, childID)); err != nil {
		t.Fatalf("the child's reports went with the child: %v", err)
	}
	parentID := "abcdefabcdefabcdefabcdefabcdefab"
	err = store.WorkerTestScope(context.Background(), parentID, func(ctx context.Context) error {
		_, err := controller.ForceDestroySession(ctx, parentID, core.ProcessExecutor{}, BranchDispositionKeep)
		return err
	})
	requireNoError(t, err)
	if _, err := os.Stat(filepath.Join(reports, childID)); err == nil {
		t.Fatal("the child's reports remain after the parent retired")
	}
	if info, err := os.Stat(filepath.Join(reports, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")); err != nil || !info.IsDir() {
		t.Fatalf("the unrelated report directory went: %v", err)
	}
}

// Fails the removal of sub-agent report directories and runs every other
// command for real. Rust: `ReportFailureExecutor`, a struct local to
// `report_removal_failure_does_not_fail_child_destroy`.
type reportRemovalFailureExecutor struct {
	core.CommandExecutorDefaults
}

func (reportRemovalFailureExecutor) PauseDeadline() *core.DeadlinePause {
	return core.DeadlinePauseNone()
}

func (e reportRemovalFailureExecutor) CancellationRequestedWithoutDeadline() bool {
	return e.CancellationRequested()
}

func (e reportRemovalFailureExecutor) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.Execute(command)
}

func (e reportRemovalFailureExecutor) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	return e.ExecuteWithStdin(command, input)
}

func (e reportRemovalFailureExecutor) ExecuteCleanup(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.Execute(command)
}

func (e reportRemovalFailureExecutor) ExecuteCleanupWithTimeout(command *core.CommandSpec, _ time.Duration) (core.CommandOutput, error) {
	return e.ExecuteCleanup(command)
}

func (reportRemovalFailureExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	if command.Purpose == "remove sub-agent report directories" {
		return core.CommandOutput{}, errors.New("report directory is read-only")
	}
	return core.ProcessExecutor{}.Execute(command)
}

// Hard-won: #1331: report removal is best effort and must never prevent child destroy.
func TestReportRemovalFailureDoesNotFailChildDestroy(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	directory := t.TempDir()
	childID := "0123456789abcdef0123456789abcdef"
	controller := failedSubagentController(filepath.Join(directory, childID), childID)
	reports := seedChildReports(t, &controller, childID, directory)
	// A redirected report root makes the removal refuse without walking it.
	outside := filepath.Join(directory, "reports-outside")
	requireNoError(t, os.Rename(reports, outside))
	requireNoError(t, core.InstallDirectoryLink(outside, reports))
	PersistControllerFixture(&controller)
	err := store.WorkerTestScope(context.Background(), childID, func(ctx context.Context) error {
		_, err := controller.forceDestroySessionWith(ctx, childID, reportRemovalFailureExecutor{}, BranchDispositionKeep, func(string) error { return nil })
		return err
	})
	requireNoError(t, err)
	if info, err := os.Stat(filepath.Join(reports, childID)); err != nil || !info.IsDir() {
		t.Fatalf("failure did not secretly delete reports: %v", err)
	}
}
