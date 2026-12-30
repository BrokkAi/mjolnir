// Port of the lost-host conversion tests of
// mj-controller/src/controller/resume/tests.rs.

package controller

import (
	"context"
	"errors"
	"fmt"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
)

// preflightProbe is an executor that answers every command with one status.
func preflightProbe(status int) *ctlTestExecutor {
	return &ctlTestExecutor{execute: func(*core.CommandSpec) (core.CommandOutput, error) {
		return core.CommandOutput{Status: status, Stdout: []byte{}, Stderr: []byte{}}, nil
	}}
}

// preflightStopAfterAdmission runs Git through the fixture until the resume
// was accepted, and refuses every command after it.
func preflightStopAfterAdmission(accepted *atomic.Bool, remote string) *ctlTestExecutor {
	git := &FixtureRemoteExecutor{remote: remote}
	return &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		if accepted.Load() {
			return core.CommandOutput{}, fmt.Errorf("stop after resume admission")
		}
		return git.Execute(command)
	}}
}

func preflightLostHostSession(t *testing.T, checkout string) core.SessionRecord {
	t.Helper()
	session := RawSessionOn("lost-host", checkout)
	session.State = core.SessionStateError
	lostHost, err := core.NewMachineID("lost-host")
	requireNoError(t, err)
	session.MachineID = &lostHost
	session.Target = core.TargetLocatorSshBare{
		Host:      "gone.example.test",
		Workspace: fmt.Sprintf("/lost/%s", session.ID),
		WorkerID:  nil,
	}
	return session
}

// posixHostPath is where a path of this machine lies on a stand-in POSIX host:
// the path itself on Unix, and on Windows the same path without its drive.
func posixHostPath(path string) string {
	return filepath.ToSlash(path[len(filepath.VolumeName(path)):])
}

// mirroredRawHost is a session on a lost POSIX SSH host whose attached checkout
// has a published mirror, with the local directory that stands in for that
// checkout, its remote and its captured commit. The session records the
// checkout as posixHostPath of the directory.
func mirroredRawHost(t *testing.T) (*Controller, string, string, string, string) {
	t.Helper()
	installIsolatedWriter(t)
	providePortableLinuxWorker(t)

	checkout, _, remote := CheckoutWithNetworkRemote(t)
	executor := &FixtureRemoteExecutor{remote: remote}
	store.TestGit(checkout, []string{"checkout", "-b", "captured"})
	requireNoError(t, os.WriteFile(filepath.Join(checkout, "nested", "file.txt"), []byte("committed change\n"), 0o666))
	store.TestGit(checkout, []string{"add", "nested/file.txt"})
	store.TestGit(checkout, []string{"commit", "-m", "captured"})
	expected := store.TestGit(checkout, []string{"rev-parse", "HEAD"})
	requireNoError(t, os.WriteFile(filepath.Join(checkout, "nested", "file.txt"), []byte("tracked edit\n"), 0o666))
	session := preflightLostHostSession(t, posixHostPath(checkout))
	mirroredAt := int64(1)
	session.PublishedMirrorAtMs = &mirroredAt
	bundle := store.LocalBundle(checkout)
	bundle.PrimaryRepo = "accepted"
	bundle.Repositories[0].ID = "accepted"
	bundle.Repositories[0].Destination = "destination"
	project, err := mjimport.Snapshot(&bundle, executor, false)
	requireNoError(t, err)
	session.Project = &project
	snapshot, err := checkpoint.CaptureLiveWorkspaceSnapshot(checkpoint.SystemGit{}, checkout, filepath.Join(checkout, "snapshot.pack"), nil, nil)
	requireNoError(t, err)
	id := session.ID
	root := core.CurrentDataLayout().SessionMirrorBuildDir(id, "")
	host := HostCheckoutRepository
	files := MirrorGitParts(id, []string{host})
	fileIndex := slices.IndexFunc(files, func(file checkpoint.ManifestFile) bool {
		return strings.HasSuffix(file.Path, "metadata.json")
	})
	if fileIndex < 0 {
		t.Fatal("no metadata.json part")
	}
	file := &files[fileIndex]
	metadataBytes, err := core.SerdeJSON(snapshot.Metadata)
	requireNoError(t, err)
	requireNoError(t, os.WriteFile(filepath.Join(root, file.Storage), metadataBytes, 0o666))
	*file = wholeFileManifestEntry(file.Path, file.Storage, metadataBytes)
	if snapshot.Pack != nil {
		data, err := os.ReadFile(*snapshot.Pack)
		requireNoError(t, err)
		requireNoError(t, os.WriteFile(filepath.Join(root, "captured-pack"), data, 0o666))
		files = append(files, wholeFileManifestEntry(fmt.Sprintf("git/%s/pack", host), "captured-pack", data))
	}
	ordinal := uint64(0)
	manifest := checkpoint.Manifest{
		Files:               files,
		RepositoriesCovered: []string{host},
		PrimaryRepository:   ctlStr(host),
		WorkerFieldsOrdinal: 0,
		Trigger:             "test",
		Git:                 core.GitCaptureCaptured{},
		GitOrdinal:          &ordinal,
		GitOrdinals:         map[string]uint64{},
		RetainedCheckouts:   map[string]string{},
		GitCaptureTimes:     nil,
		HistoryOnly:         false,
		GitNotices:          []string{},
	}
	config := ResumeCompatibilityConfig()
	config.Bundles[session.BundleID] = bundle
	controller := preflightController(config, session)
	requireNoError(t, store.SaveState(&controller.State))
	input := CheckpointArchiveInput(id, 0, nil, nil)
	projection, err := transcript.MaterializedSessionFromCanonical(id, &input.CanonicalSession)
	requireNoError(t, err)
	requireNoError(t, store.SaveMaterializedSession(&projection))
	preflightPublishManifest(t, id, 1, "one", &manifest)
	configPath := filepath.Join(t.TempDir(), "config.toml")
	requireNoError(t, os.WriteFile(configPath, []byte("version = 1\n[machines.lost-host]\nkind = \"ssh\"\nhost = \"gone.example.test\"\n[targets.lost-host]\nkind = \"bare\"\nmachine = \"lost-host\"\n"), 0o666))
	hostConfig, err := core.ConfigLoadFrom(configPath)
	requireNoError(t, err)
	controller.Config.Machines = hostConfig.Machines
	for name, target := range hostConfig.Targets {
		controller.Config.Targets[name] = target
	}
	return controller, id, checkout, remote, expected
}

func TestRemovedRawHostPreviewsTheSelectedMirrorWithoutASourceProbe(t *testing.T) {
	if !preflightIsolatedRestoreSource(t) {
		return
	}
	skipWhenUnported(t, func() {
		controller, id, checkout, remote, expected := mirroredRawHost(t)
		ctx := context.Background()
		executor := &FixtureRemoteExecutor{remote: remote}
		// A host that answers, or that SSH reports unreachable, is a reason
		// with a next step; a probe that could not run is not. Restoring access
		// to an unreachable host lets the same request succeed, so only that
		// refusal asks for a retry.
		for _, probe := range []struct {
			status int
			want   string
			final  bool
		}{{0, "is reachable", true}, {255, "is unreachable and not confirmed gone", false}} {
			_, err := controller.PreflightResumeRepositorySourcesWithToken(context.Background(), id, nil, "podman", nil, preflightProbe(probe.status))
			if refusal, ok := core.RefusalOf(err); !ok || refusal.IsFinal() != probe.final || !strings.Contains(refusal.Message(), probe.want) {
				t.Fatalf("status %d: %v", probe.status, err)
			}
		}
		unrunnable := &ctlTestExecutor{execute: func(*core.CommandSpec) (core.CommandOutput, error) {
			return core.CommandOutput{}, errors.New("injected executor failure")
		}}
		if _, err := controller.PreflightResumeRepositorySourcesWithToken(context.Background(), id, nil, "podman", nil, unrunnable); err == nil {
			t.Fatal("a probe that could not run succeeded")
		} else if _, refused := core.RefusalOf(err); refused || !strings.Contains(err.Error(), "could not be checked") {
			t.Fatalf("a probe that could not run answered %v", err)
		}
		profileDirectory := t.TempDir()
		controller.Config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, profileDirectory)
		// After Suspend, Resume onto another target refuses a reachable host
		// in the words its preflight uses, and a host the daemon did not
		// classify as an unconfirmed loss (#3037). Resume on the reachable host
		// itself is not refused.
		suspended := *controller.State.Sessions.GetShared(id)
		withoutTarget := suspended
		withoutTarget.State = core.SessionStateStopped
		withoutTarget.Target = nil
		requireNoError(t, store.SaveSession(&withoutTarget))
		controller.State.Sessions.Insert(id, withoutTarget)
		reachable, err := ClassifyTargetLoss(controller, id, preflightProbe(0))
		requireNoError(t, err)
		_, err = controller.PreflightResumeRepositorySourcesWithToken(context.Background(), id, nil, "podman", nil, preflightProbe(0))
		previewRefusal, _ := core.RefusalOf(err)
		if previewRefusal.Message() != "The recorded SSH host gone.example.test is reachable. Resume this session there." {
			t.Fatalf("preflight answered %v", err)
		}
		resume := func(profile, targetID string, classification TargetLossClassification, executor core.CommandExecutor, accepted *atomic.Bool) error {
			_, err := store.WorkerTestScopeAsync(ctx, id, func(ctx context.Context) preflightResumeOutcome {
				materialized, err := controller.ResumeSessionWithConfirmedLoss(
					ctx, id, profile, targetID, store.SessionResumeOptions{}, nil, classification,
					executor, func() { accepted.Store(true) },
					nil,
					LifecycleWorker{},
					nil,
				)
				return preflightResumeOutcome{materialized: materialized, err: err}
			}).unpack()
			return err
		}
		// The refusal comes before Resume runs a command or builds a
		// temporary archive: a file where the archive directory belongs makes
		// building one fail.
		var commands atomic.Int32
		counting := func(executor core.CommandExecutor) *ctlTestExecutor {
			return &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
				commands.Add(1)
				return executor.Execute(command)
			}}
		}
		archiveDirectory := core.CurrentDataLayout().MirrorArchiveTempDir()
		withoutArchiveDirectory := func(check func()) {
			t.Helper()
			requireNoError(t, os.RemoveAll(archiveDirectory))
			requireNoError(t, os.MkdirAll(filepath.Dir(archiveDirectory), 0o777))
			requireNoError(t, os.WriteFile(archiveDirectory, nil, 0o666))
			commands.Store(0)
			check()
			if ran := commands.Load(); ran != 0 {
				t.Errorf("Resume ran %d commands before refusing", ran)
			}
			requireNoError(t, os.Remove(archiveDirectory))
		}
		withoutArchiveDirectory(func() {
			for _, check := range []struct {
				classification TargetLossClassification
				want           string
			}{
				{reachable, previewRefusal.Message()},
				{nil, "Loss of SSH host gone.example.test is unconfirmed. Restore access and resume this session there."},
			} {
				var accepted atomic.Bool
				err := resume("codex", "podman", check.classification, counting(preflightProbe(0)), &accepted)
				if refusal, ok := core.RefusalOf(err); !ok || !refusal.IsFinal() || refusal.Message() != check.want || accepted.Load() {
					t.Errorf("%#v: Resume answered %v, want %q", check.classification, err, check.want)
				}
			}
		})
		if _, err := controller.PreflightResumeRepositorySourcesWithToken(context.Background(), id, nil, "lost-host", nil, preflightProbe(0)); err != nil {
			t.Fatalf("preflight on the reachable host answered %v", err)
		}
		// Resuming there checks the checkout on the host, past the point where
		// Resume onto another target is refused.
		var hostChecked atomic.Bool
		reachableHost := &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
			hostChecked.Store(hostChecked.Load() || command.Program == "ssh")
			return core.CommandOutput{Status: 0, Stdout: []byte{}, Stderr: []byte{}}, nil
		}}
		err = resume("codex", "lost-host", reachable, reachableHost, new(atomic.Bool))
		if refusal, ok := core.RefusalOf(err); (ok && strings.Contains(refusal.Message(), "gone.example.test")) || !hostChecked.Load() {
			t.Fatalf("Resume on the reachable host answered %v", err)
		}
		requireNoError(t, store.SaveSession(&suspended))
		controller.State.Sessions.Insert(id, suspended)
		// In Error, the host decision still governs conversion, even if
		// probing the retained worker would fail.
		_, err = controller.PreflightResumeRepositorySourcesWithToken(context.Background(), id, nil, "podman", nil, preflightProbe(0))
		if refusal, ok := core.RefusalOf(err); !ok || !refusal.IsFinal() || refusal.Message() != previewRefusal.Message() {
			t.Fatalf("Error preflight answered %v", err)
		}
		var probed, acceptedRepair atomic.Bool
		workerProbe := func(fail bool) *ctlTestExecutor {
			return &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
				if acceptedRepair.Load() {
					return core.CommandOutput{}, errors.New("stop after repair admission")
				}
				switch command.Purpose {
				case "probe Mjolnir worker daemon liveness":
					if fail {
						return core.CommandOutput{Status: 1, Stderr: []byte("probe failed")}, nil
					}
					return core.CommandOutput{Stdout: []byte("dead")}, nil
				case "probe retained environment directory":
					return core.CommandOutput{Stdout: []byte("present")}, nil
				case "probe Mjolnir worker root":
					probed.Store(command.Program == "ssh")
					return core.CommandOutput{Stdout: []byte("recoverable")}, nil
				}
				return core.CommandOutput{}, nil
			}}
		}
		const unconfirmed = "Loss of SSH host gone.example.test is unconfirmed. Restore access and resume this session there."
		for _, check := range []struct {
			classification TargetLossClassification
			fail           bool
			want           string
		}{
			{reachable, false, previewRefusal.Message()},
			{reachable, true, previewRefusal.Message()},
			{nil, false, unconfirmed},
			{TargetLossClassificationMissing{}, false, unconfirmed},
		} {
			withoutArchiveDirectory(func() {
				var admitted atomic.Bool
				err := resume("codex", "podman", check.classification, counting(workerProbe(check.fail)), &admitted)
				if refusal, ok := core.RefusalOf(err); !ok || !refusal.IsFinal() || refusal.Message() != check.want || admitted.Load() {
					t.Errorf("%T probe failure=%v: Resume answered %v, accepted=%v, want %q", check.classification, check.fail, err, admitted.Load(), check.want)
				}
			})
		}
		checkRepair := func(profile, target string) {
			t.Helper()
			var admitted atomic.Bool
			err := resume(profile, target, reachable, workerProbe(false), &admitted)
			if refusal, ok := core.RefusalOf(err); !ok || !refusal.IsFinal() || refusal.Message() != fmt.Sprintf("Resume repairs the existing environment. Resume with profile %s on target %s, then use Move to change them.", suspended.LastProfile, suspended.TargetTemplateID) || admitted.Load() {
				t.Errorf("Resume answered %v, accepted=%v", err, admitted.Load())
			}
		}
		managed := suspended
		managed.ProjectDirectory = nil
		requireNoError(t, store.SaveSession(&managed))
		controller.State.Sessions.Insert(id, managed)
		checkRepair("codex", "podman")
		requireNoError(t, store.SaveSession(&suspended))
		controller.State.Sessions.Insert(id, suspended)
		controller.Config.Profiles["other"] = core.NewHarnessProfile(core.HarnessKindCodex, t.TempDir())
		checkRepair("other", "lost-host")
		probed.Store(false)
		err = resume(suspended.LastProfile, "lost-host", reachable, workerProbe(false), &acceptedRepair)
		if !probed.Load() || !acceptedRepair.Load() {
			t.Fatalf("same-host repair: probed=%v accepted=%v err=%v", probed.Load(), acceptedRepair.Load(), err)
		}
		requireNoError(t, store.SaveSession(&suspended))
		controller.State.Sessions.Insert(id, suspended)
		controller.Config.Targets["lost-host"] = core.TargetTemplateLocalBare{}
		_, err = controller.PreflightResumeRepositorySourcesWithToken(context.Background(), id, nil, "podman", nil, preflightProbe(0))
		if refusal, ok := core.RefusalOf(err); !ok || !strings.Contains(refusal.Message(), "differs from recorded kind") {
			t.Fatalf("%v", err)
		}
		source := *controller.State.Sessions.GetShared(id)
		_, _, err = controller.validateMoveDestinationPaths(&source, "podman", preflightProbe(0))
		if err == nil || !strings.Contains(alternateErrorText(err), "gone.example.test") {
			t.Fatalf("%v", err)
		}
		controller.Config.Machines = map[core.MachineID]core.Machine{}
		delete(controller.Config.Targets, "lost-host")
		requireNoError(t, os.RemoveAll(checkout))
		result, err := controller.PreflightResumeRepositorySourcesWithToken(context.Background(), id, nil, "podman", nil, executor)
		requireNoError(t, err)
		converting, ok := result.(core.ResumeRepositorySourcePreflightConvertingRawCheckout)
		if !ok {
			t.Fatal("missing conversion preview")
		}
		preview := converting.Preview
		if preview.HostCheckoutRetained {
			t.Fatal("the removed host checkout is retained")
		}
		sessionToken := "session-token"
		withoutNetwork, err := controller.PreflightResumeRepositorySourcesWithToken(context.Background(),
			id, nil, "podman", &sessionToken, &RefusingExecutor{Value: "unexpected network probe"})
		requireNoError(t, err)
		offline, ok := withoutNetwork.(core.ResumeRepositorySourcePreflightConvertingRawCheckout)
		if !ok {
			t.Fatal("expected captured preview without network access")
		}
		if offline.Preview.DefaultBranch != "unknown" {
			t.Fatalf("default branch = %q", offline.Preview.DefaultBranch)
		}
		current := controller.State.Sessions.GetShared(id)
		selection, err := selectRestoreSource(current, &controller.Config, restoreScopeFullRestore, nil)
		requireNoError(t, err)
		prepared, err := store.WorkerTestScopeAsync(ctx, id, func(ctx context.Context) preflightPrepared {
			owner, err := store.Require(ctx, id)
			requireNoError(t, err)
			gate, _ := owner.Admission().GateAndSession()
			slot := gate.ProjectMemorySyncSlot(id)
			guard, err := slot.Checkpoint(ctx)
			requireNoError(t, err)
			defer guard.Release()
			archive, err := controller.prepareMirrorArchive(current, &selection, true, nil, guard, false)
			return preflightPrepared{archive: archive, err: err}
		}).unpack()
		requireNoError(t, err)
		defer prepared.Archive.Close()
		conversion, err := planRawToWorkspaceFromOriginDelta(current, &prepared.Archive.Manifest, &controller.Config, executor)
		requireNoError(t, err)
		if conversion.repositoryID != "accepted" {
			t.Fatalf("repository id = %q", conversion.repositoryID)
		}
		spec, err := bundleFromManifestForSession(&prepared.Archive.Manifest, current, &controller.Config)
		requireNoError(t, err)
		if spec.Primary != "destination" {
			t.Fatalf("primary = %q", spec.Primary)
		}
		destination := t.TempDir()
		target := filepath.Join(destination, "destination")
		preflightClone(t, remote, target)
		requireNoError(t, checkpoint.RestoreCheckpoint(&checkpoint.CheckpointRestoreSpec{
			ArchivePath:           prepared.Archive.Path,
			WorkspaceRoot:         destination,
			ReportRoot:            nil,
			RelayRoot:             filepath.Join(destination, "relay"),
			HarnessHome:           filepath.Join(destination, "home"),
			RestoreRepositories:   true,
			RestoreNative:         true,
			QueuePolicy:           checkpoint.QueueRestorePolicyRestore,
			PrimaryRepositoryRoot: &target,
		}, checkpoint.SystemGit{}))
		if actual := store.TestGit(target, []string{"rev-parse", "HEAD"}); actual != expected {
			t.Fatalf("HEAD = %s, want %s", actual, expected)
		}
		restored, err := os.ReadFile(filepath.Join(target, "nested", "file.txt"))
		requireNoError(t, err)
		if string(restored) != "tracked edit\n" {
			t.Fatalf("nested/file.txt = %q", restored)
		}
		// Suspend cleared the worker locator, but the reclaimed environment keeps
		// the attached checkout's host identity for normal Resume admission.
		environment, err := store.SessionEnvironment(id)
		requireNoError(t, err)
		if environment == nil {
			t.Fatal("the session has no environment")
		}
		_, _, err = store.BeginEnvironmentRetirement(environment.ID)
		requireNoError(t, err)
		requireNoError(t, store.FinishEnvironmentRetirement(environment.ID))
		stopped := *controller.State.Sessions.GetShared(id)
		stopped.State = core.SessionStateStopped
		stopped.Target = nil
		// Older session records may lack a machine ID even though the retained
		// environment has the original machine and SSH placement.
		stopped.MachineID = nil
		requireNoError(t, store.SaveSession(&stopped))
		controller.State.Sessions.Insert(id, stopped)
		loss := preflightClassifyLoss(t, controller, id, executor)
		profileDirectory = t.TempDir()
		controller.Config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, profileDirectory)
		var accepted atomic.Bool
		resumeExecutor := preflightStopAfterAdmission(&accepted, remote)
		_, resumeErr := store.WorkerTestScopeAsync(ctx, id, func(ctx context.Context) preflightResumeOutcome {
			materialized, err := controller.ResumeSessionWithConfirmedLoss(
				ctx, id, "codex", "podman", store.SessionResumeOptions{}, nil, loss,
				resumeExecutor, func() { accepted.Store(true) },
				nil,
				LifecycleWorker{},
				nil,
			)
			return preflightResumeOutcome{materialized: materialized, err: err}
		}).unpack()
		if !accepted.Load() {
			t.Fatalf("Resume did not admit conversion: %v", resumeErr)
		}
		if preview.FetchURL != FixtureFetchURL {
			t.Fatalf("fetch url = %q", preview.FetchURL)
		}
		if preview.CaptureDescription == nil || !strings.Contains(*preview.CaptureDescription, "untracked files") {
			t.Fatalf("capture description = %v", preview.CaptureDescription)
		}
	})
}

func TestLostRawLegacyArchiveRestoresHistoryOnFreshOrigin(t *testing.T) {
	if !preflightIsolatedRestoreSource(t) {
		return
	}
	skipWhenUnported(t, func() {
		installIsolatedWriter(t)
		providePortableLinuxWorker(t)
		ctx := context.Background()
		checkout, _, remote := CheckoutWithNetworkRemote(t)
		executor := &FixtureRemoteExecutor{remote: remote}
		originHead := store.TestGit(checkout, []string{"rev-parse", "HEAD"})
		requireNoError(t, os.WriteFile(filepath.Join(checkout, "nested", "file.txt"), []byte("lost commit\n"), 0o666))
		store.TestGit(checkout, []string{"add", "nested/file.txt"})
		store.TestGit(checkout, []string{"commit", "-m", "lost"})
		requireNoError(t, os.WriteFile(filepath.Join(checkout, "nested", "file.txt"), []byte("lost edit\n"), 0o666))
		session := preflightLostHostSession(t, checkout)
		bundle := store.LocalBundle(checkout)
		bundle.PrimaryRepo = "accepted"
		bundle.Repositories[0].ID = "accepted"
		bundle.Repositories[0].Destination = "destination"
		// This predates accepted project snapshots; its configured source path
		// disappears with the host before preflight.
		if session.Project != nil {
			t.Fatal("the session has an accepted project snapshot")
		}
		snapshot, err := checkpoint.CollectGitMetadataSnapshot(checkpoint.SystemGit{}, checkout, &checkpoint.GitCollectionSpec{
			ID:                  HostCheckoutRepository,
			RelativeDestination: "source",
			History:             checkpoint.GitHistoryModeNoBundle{},
			OriginOverride:      nil,
		})
		requireNoError(t, err)
		if !snapshot.Metadata.ReviewRefsMetadataOnly {
			t.Fatal("the snapshot keeps Git history")
		}
		temp := t.TempDir()
		nativePath := filepath.Join("sessions", "2026", "08", "09", "rollout-native-session.jsonl")
		input := CheckpointArchiveInput(session.ID, 0, []checkpoint.RepositorySnapshot{snapshot}, []core.NativeArtifact{{
			RelativePath: nativePath,
			Data:         core.NativeArtifactDataBytes("history\n"),
			Mode:         0o600,
		}})
		checkpointMetadata := WriteCheckpointArchiveInput(temp, session.ID, input)
		session.Checkpoint = &checkpointMetadata
		id := session.ID
		config := ResumeCompatibilityConfig()
		config.Bundles[session.BundleID] = bundle
		controller := preflightController(config, session)
		requireNoError(t, store.SaveState(&controller.State))
		requireNoError(t, os.RemoveAll(checkout))
		result, err := controller.PreflightResumeRepositorySourcesWithToken(context.Background(), id, nil, "podman", nil, executor)
		requireNoError(t, err)
		converting, ok := result.(core.ResumeRepositorySourcePreflightConvertingRawCheckout)
		if !ok {
			t.Fatal("missing history-only preview")
		}
		if converting.Preview.CaptureDescription == nil || !strings.Contains(*converting.Preview.CaptureDescription, "local changes cannot be recovered") {
			t.Fatalf("capture description = %v", converting.Preview.CaptureDescription)
		}
		verified, err := verifyResumeCheckpoint(id, controller.State.Sessions.GetShared(id).Checkpoint)
		requireNoError(t, err)
		current := controller.State.Sessions.GetShared(id)
		conversion, err := planRawToWorkspaceFromOriginDelta(current, &verified.Manifest, &controller.Config, executor)
		requireNoError(t, err)
		withoutBundle := cloneConfigForTest(controller.Config)
		withoutBundle.Bundles = map[string]core.ProjectBundle{}
		fallback, err := planRawToWorkspaceFromOriginDelta(current, &verified.Manifest, &withoutBundle, executor)
		requireNoError(t, err)
		if fallback.source.Network.FetchURL != FixtureFetchURL {
			t.Fatalf("fetch url = %q", fallback.source.Network.FetchURL)
		}
		githubConversion := conversion
		githubConversion.source.Network.FetchURL = "https://github.com/archived/project.git"
		githubProject := githubConversion.project
		githubProject.Bundle.Repositories = slices.Clone(githubProject.Bundle.Repositories)
		other := "other/project"
		githubProject.Bundle.Repositories[0].Github = &other
		githubProject.Bundle.Repositories[0].Local = nil
		githubConversion.project = githubProject
		credentialState, err := rawRecoveryCredentialState(current, &githubConversion)
		requireNoError(t, err)
		credentialProject := credentialState.Sessions.GetShared(id).Project
		if credentialProject == nil {
			t.Fatal("the credential state has no project snapshot")
		}
		repositories := credentialProject.GithubRepositories()
		if want := []core.GithubRepository{{Owner: "archived", Repository: "project"}}; !slices.Equal(repositories, want) {
			t.Fatalf("repositories = %v, want %v", repositories, want)
		}
		// A missing signing key reports which repository the deferred
		// lookup used, without contacting GitHub.
		config.Github.App = &core.GithubAppConfig{AppID: 1, PrivateKeyPath: filepath.Join(temp, "missing.pem")}
		source := snapshotSessionGithubToken(ctx, config, credentialState, id)
		config.Github.App = nil
		converted := *current
		requireNoError(t, applyRawToWorkspace(&converted, &conversion))
		if _, err := source(); err == nil || !strings.Contains(alternateErrorText(err), "archived/project") {
			t.Fatalf("credential lookup after conversion = %v", err)
		}
		if converted.ProjectDirectory != nil {
			t.Fatalf("project directory = %q", *converted.ProjectDirectory)
		}
		workspace := filepath.Join(temp, "workspace")
		requireNoError(t, os.Mkdir(workspace, 0o777))
		target := filepath.Join(workspace, "destination")
		preflightClone(t, remote, target)
		home := filepath.Join(temp, "home")
		requireNoError(t, checkpoint.RestoreCheckpoint(&checkpoint.CheckpointRestoreSpec{
			ArchivePath:           verified.ArchivePath,
			WorkspaceRoot:         workspace,
			ReportRoot:            nil,
			RelayRoot:             filepath.Join(temp, "relay"),
			HarnessHome:           home,
			RestoreRepositories:   false,
			RestoreNative:         true,
			QueuePolicy:           checkpoint.QueueRestorePolicyRestore,
			PrimaryRepositoryRoot: &target,
		}, checkpoint.SystemGit{}))
		if head := store.TestGit(target, []string{"rev-parse", "HEAD"}); head != originHead {
			t.Fatalf("HEAD = %s, want %s", head, originHead)
		}
		// The lost edit and commit are gone: the file is origin's, as this
		// host's Git checked it out.
		restored, err := os.ReadFile(filepath.Join(target, "nested", "file.txt"))
		requireNoError(t, err)
		if string(restored) != checkedOut(t, target, "nested/file.txt", []byte("base\n")) {
			t.Fatalf("nested/file.txt = %q", restored)
		}
		history, err := os.ReadFile(filepath.Join(home, nativePath))
		requireNoError(t, err)
		if string(history) != "history\n" {
			t.Fatalf("native history = %q", history)
		}
		loss := preflightClassifyLoss(t, controller, id, executor)
		profileDirectory := t.TempDir()
		controller.Config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, profileDirectory)
		var accepted atomic.Bool
		resumeExecutor := preflightStopAfterAdmission(&accepted, remote)
		_, resumeErr := store.WorkerTestScopeAsync(ctx, id, func(ctx context.Context) preflightResumeOutcome {
			materialized, err := controller.ResumeSessionWithConfirmedLoss(
				ctx, id, "codex", "podman", store.SessionResumeOptions{}, nil, loss,
				resumeExecutor, func() { accepted.Store(true) },
				nil,
				LifecycleWorker{},
				nil,
			)
			return preflightResumeOutcome{materialized: materialized, err: err}
		}).unpack()
		if !accepted.Load() {
			t.Fatalf("history-only Resume did not admit conversion: %v", resumeErr)
		}
	})
}

// After a confirmed host loss, an older checkpoint that captured the checkout
// against its origin cannot rebuild it. Resume gives the answer its preview
// gave, not the one for a loss nobody has confirmed.
func TestLostRawOriginDeltaArchiveGetsTheSameRefusalFromPreflightAndResume(t *testing.T) {
	if !preflightIsolatedRestoreSource(t) {
		return
	}
	installIsolatedWriter(t)
	providePortableLinuxWorker(t)
	checkout, _, remote := CheckoutWithNetworkRemote(t)
	executor := &FixtureRemoteExecutor{remote: remote}
	temp := t.TempDir()
	snapshot, err := checkpoint.CaptureLiveWorkspaceSnapshot(checkpoint.SystemGit{}, checkout, filepath.Join(temp, "live"), nil, nil)
	requireNoError(t, err)
	session := preflightLostHostSession(t, checkout)
	checkpointMetadata := WriteCheckpointArchiveInput(temp, session.ID, CheckpointArchiveInput(session.ID, 0, []checkpoint.RepositorySnapshot{{
		Metadata: core.RepositoryMetadata{
			ID: HostCheckoutRepository, RelativeDestination: "source", Origin: FixtureFetchURL,
			HeadCommit: snapshot.Metadata.Head.Commit, OriginDelta: &snapshot.Metadata,
		},
		OriginDeltaPack: snapshot.Pack,
	}}, nil))
	session.Checkpoint = &checkpointMetadata
	config := ResumeCompatibilityConfig()
	config.Bundles[session.BundleID] = store.LocalBundle(checkout)
	config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, t.TempDir())
	controller := preflightController(config, session)
	requireNoError(t, store.SaveState(&controller.State))
	requireNoError(t, os.RemoveAll(checkout))

	const want = "This older checkpoint cannot restore a lost checkout."
	_, err = controller.PreflightResumeRepositorySourcesWithToken(context.Background(), session.ID, nil, "podman", nil, executor)
	if refusal, ok := core.RefusalOf(err); !ok || !refusal.IsFinal() || refusal.Message() != want {
		t.Fatalf("preflight = %v, want the final refusal %q", err, want)
	}
	loss := preflightClassifyLoss(t, controller, session.ID, executor)
	var accepted atomic.Bool
	_, err = store.WorkerTestScopeAsync(context.Background(), session.ID, func(ctx context.Context) preflightResumeOutcome {
		materialized, err := controller.ResumeSessionWithConfirmedLoss(
			ctx, session.ID, "codex", "podman", store.SessionResumeOptions{}, nil, loss,
			preflightStopAfterAdmission(&accepted, remote), func() { accepted.Store(true) },
			nil,
			LifecycleWorker{},
			nil,
		)
		return preflightResumeOutcome{materialized: materialized, err: err}
	}).unpack()
	if refusal, ok := core.RefusalOf(err); accepted.Load() || !ok || !refusal.IsFinal() || refusal.Message() != want {
		t.Fatalf("Resume = %v (accepted %t), want the final refusal %q", err, accepted.Load(), want)
	}
}

// providePortableLinuxWorker gives a container resume the portable Linux
// worker of this build, as a release archive does beside mj. On Linux the
// test binary is one (a static Linux build carrying this build's stamp); on
// any other controller the preflight rightly finds none.
func providePortableLinuxWorker(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "linux" {
		return
	}
	worker := filepath.Join(t.TempDir(), "mj-worker-x86_64-unknown-linux-musl")
	requireNoError(t, os.WriteFile(worker, workerstaging.StampedWorker([]byte("portable linux worker")), 0o777))
	t.Setenv("MJ_WORKER_BINARY", worker)
}

func TestResumeConfirmedLossWithoutRecoveryCopy(t *testing.T) {
	if !preflightIsolatedRestoreSource(t) {
		return
	}
	t.Setenv(core.InstanceEnv, "qa")
	installIsolatedWriter(t)
	session := store.CheckpointTestSession(preflightSessionID)
	session.State = core.SessionStateError
	session.Target = core.TargetLocatorSshBare{Host: "gone.example.test", Workspace: "/lost/" + session.ID}
	config := ResumeCompatibilityConfig()
	config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, t.TempDir())
	controller := preflightController(config, session)
	requireNoError(t, store.SaveState(&controller.State))
	_, err := store.WorkerTestScopeAsync(context.Background(), session.ID, func(ctx context.Context) preflightResumeOutcome {
		m, err := controller.ResumeSessionWithConfirmedLoss(ctx, session.ID, "codex", "podman", store.SessionResumeOptions{}, nil, TargetLossClassificationLost{Value: &ConfirmedTargetLoss{}}, preflightProbe(0), func() {}, nil, LifecycleWorker{}, nil)
		return preflightResumeOutcome{materialized: m, err: err}
	}).unpack()
	r, ok := core.RefusalOf(err)

	if !ok || !r.IsFinal() || r.Kind() != core.RefusalKindPrecondition {
		t.Fatalf("expected final precondition refusal, got %v", err)
	}
	command := core.MjCommand("destroy --session " + session.ID)
	if !strings.Contains(r.Message(), command) {
		t.Fatalf("missing cleanup command in %q", r.Message())
	}
	for language, want := range map[l10n.Language]string{"fr": "aucun point de contrôle à restaurer", "es": "ningún punto de control para restaurar"} {
		if message := r.Words().In(l10n.For(language)); !strings.Contains(message, want) || !strings.Contains(message, command) {
			t.Errorf("%s refusal = %q", language, message)
		}
	}
	stored, err := store.LoadSessionRecord(session.ID)
	requireNoError(t, err)
	if stored == nil || stored.State != core.SessionStateLost || stored.Target != nil || stored.LastError == nil || *stored.LastError != r.Message() {
		t.Fatalf("expected lost session with no target and English refusal, got %+v", stored)
	}
}
