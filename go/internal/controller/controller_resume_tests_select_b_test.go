// Port of the history-cutoff resume preflight test of
// mj-controller/src/controller/resume/tests.rs.

package controller

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

func TestHistoryCutoffOriginDeltaArchivePassesResumePreflightWithoutOrigin(t *testing.T) {
	const child = "MJ_TEST_CUTOFF_ORIGIN_DELTA_PREFLIGHT"
	if _, inChild := os.LookupEnv(child); !inChild {
		// The resume preflights a worker for the container before it is
		// admitted. The default stand-in is a shell script no Windows host
		// gets; a file carrying this build's stamp is a source on every host.
		directory := t.TempDir()
		worker := filepath.Join(directory, "worker-source")
		requireNoError(t, os.WriteFile(worker, []byte(core.WorkerBuildStamp()), 0o644))
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName("controller::resume::tests", t.Name())).
			Env(child, "1").
			Env("MJ_WORKER_BINARY", worker).
			IsolatedStore(directory))
		return
	}
	installIsolatedWriter(t)
	temp := t.TempDir()
	checkoutDirectory := filepath.Join(temp, "cutoff-repo")
	requireNoError(t, os.MkdirAll(checkoutDirectory, 0o777))
	runGit := func(args ...string) string {
		t.Helper()
		command := exec.Command("git", append([]string{"-C", checkoutDirectory}, args...)...)
		command.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com")
		var stdout, stderr bytes.Buffer
		command.Stdout = &stdout
		command.Stderr = &stderr
		if err := command.Run(); err != nil {
			t.Fatalf("git %v: %s", args, stderr.String())
		}
		return strings.TrimSpace(stdout.String())
	}
	runGit("init", "--initial-branch=main")
	requireNoError(t, os.WriteFile(filepath.Join(checkoutDirectory, "README.md"), []byte("cutoff\n"), 0o666))
	runGit("add", "README.md")
	runGit("commit", "-m", "cutoff")
	cutoffSha := runGit("rev-parse", "HEAD")

	input, err := checkpoint.CutoffSnapshotInput("repo", checkoutDirectory, ctlStr("cutoff-resume-preflight"), []string{cutoffSha}, filepath.Join(temp, "cutoff.pack"))
	requireNoError(t, err)
	captured, err := checkpoint.CaptureSessionSnapshot(checkpoint.SystemGit{}, []checkpoint.RepositoryInput{input}, checkpoint.SessionCaptureConsent{})
	requireNoError(t, err)
	snapshot, ok := captured.Repositories["repo"]
	if !ok {
		t.Fatal("the cutoff snapshot has no repository")
	}
	if !snapshot.Metadata.HistoryCutoff {
		t.Fatal("the snapshot is not a history cutoff")
	}
	if snapshot.Metadata.OriginURL != nil {
		t.Fatal("the cutoff snapshot has an origin")
	}

	profileHome := filepath.Join(temp, "profile")
	requireNoError(t, os.MkdirAll(profileHome, 0o777))
	sessionID := "cutoff-resume-preflight"
	session := store.CheckpointTestSession(sessionID)
	session.TargetTemplateID = "podman"
	session.State = core.SessionStateStopped
	session.Checkout = &core.ExactCheckout{
		RepositoryID:   "repo",
		Commit:         cutoffSha,
		Branch:         nil,
		NoLaterHistory: true,
	}
	archivePath := filepath.Join(temp, "cutoff.hel.zip")
	archiveInput := CheckpointArchiveInput(sessionID, 0, nil, nil)
	archiveInput.Session = core.SessionManifest{
		ID:              sessionID,
		Title:           session.Title,
		HarnessKind:     session.HarnessKind,
		ProfileID:       session.LastProfile,
		NativeSessionID: "native-cutoff",
		CreatedAt:       "2026-11-21T00:00:00Z",
		CheckpointedAt:  "2026-11-21T00:00:00Z",
		HelVersion:      "test",
		RelayVersion:    "",
		AdapterVersion:  "",
	}
	archiveInput.Target = core.TargetManifest{TemplateID: "podman", TargetKind: "local-podman", Details: map[string]string{}}
	archiveInput.Bundle = core.BundleManifest{ID: "default", PrimaryRepository: "repo"}
	archiveInput.CanonicalSession.AssessmentState = nil
	delta := snapshot.Metadata
	archiveInput.Repositories = []checkpoint.RepositorySnapshot{{
		OriginDeltaPack: snapshot.Pack,
		Metadata: core.RepositoryMetadata{
			ID:                     "repo",
			RelativeDestination:    "repo",
			CheckoutSubdirectory:   nil,
			Origin:                 "",
			PushURLs:               nil,
			RemoteWorkspace:        false,
			PlainDirectory:         false,
			BaseCommit:             "",
			HeadCommit:             cutoffSha,
			Branch:                 ctlStr("refs/heads/main"),
			ReviewRefsMetadataOnly: false,
			ReviewBaselineRef:      nil,
			SavedRefs:              nil,
			StashStack:             nil,
			GitOperation:           nil,
			OriginDelta:            &delta,
		},
		CommittedBundle: []byte{},
		StagedPatch:     []byte{},
		UnstagedPatch:   []byte{},
		UntrackedTar:    []byte{},
	}}
	archiveSha, err := checkpoint.WriteArchiveHashed(archivePath, &archiveInput)
	requireNoError(t, err)
	session.Checkpoint = &core.CheckpointMetadata{
		ArchivePath:   archivePath,
		Sha256:        archiveSha,
		EventFrontier: 0,
		CreatedAt:     "2026-11-21T00:00:00Z",
	}

	// Resume publishes its acceptance into the stored session
	// (accept_resumed_session reads the session's context row and fails
	// without one), so the session has to be stored first, as the sibling
	// Rust tests that resume past admission do (save_state, save_session).
	// This Rust test saves nothing and installs no writer, and its child is
	// started with concat!(module_path!(), ...), a name libtest's --exact
	// filter rejects (test_name strips that crate prefix): the child runs no
	// test, exits 0, and the Rust body has never executed. The Go body does
	// run, so it needs the stored session.
	requireNoError(t, store.SaveSession(&session))

	emptyConfig := core.DefaultConfig()
	selection, err := selectRestoreSource(&session, &emptyConfig, restoreScopeFullRestore, nil)
	requireNoError(t, err)
	if len(selection.MissingRepositories) != 0 {
		t.Fatalf("missing = %v (failures: %v)", selection.MissingRepositories, selection.Failures.text())
	}

	cutoff, err := checkpointHasHistoryCutoffOriginDelta(&session)
	requireNoError(t, err)
	if !cutoff {
		t.Fatal("the checkpoint has no history-cutoff origin delta")
	}
	verified, err := checkpoint.VerifyArchiveStreaming(archivePath)
	requireNoError(t, err)
	if !manifestHasHistoryCutoffOriginDelta(&verified.Manifest) {
		t.Fatal("the manifest has no history-cutoff origin delta")
	}
	if _, err := bundleFromManifest(&verified.Manifest); err == nil {
		t.Fatal("empty-origin cutoff manifest must not pass bundle_from_manifest")
	}

	nonCutoff := verified.Manifest
	nonCutoff.Repositories = slices.Clone(verified.Manifest.Repositories)
	nonCutoffDelta := *nonCutoff.Repositories[0].Metadata.OriginDelta
	nonCutoffDelta.HistoryCutoff = false
	nonCutoff.Repositories[0].Metadata.OriginDelta = &nonCutoffDelta
	if manifestHasHistoryCutoffOriginDelta(&nonCutoff) {
		t.Fatal("a manifest whose delta is not a cutoff has one")
	}

	baseConfig := ResumeCompatibilityConfig()
	podman, err := core.UnmarshalTargetTemplateJSON([]byte(`{"kind":"local-podman","image":"session-base:latest"}`))
	requireNoError(t, err)
	baseConfig.Targets["podman"] = podman
	baseConfig.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, profileHome)
	for _, variant := range []struct {
		permission core.PermissionMode
		expected   core.ExecutionPolicy
	}{
		{core.PermissionModeYolo, core.ExecutionPolicyUnconstrained},
		{core.PermissionModeGuardian, core.ExecutionPolicyConfiguredApprovals},
	} {
		config := cloneConfigForTest(baseConfig)
		config.Guardian.ContainerPermissions = variant.permission
		state := core.NewStateState()
		state.EnvironmentOwners.Insert(sessionID, sessionID)
		state.Sessions.Insert(sessionID, session)
		controller := &Controller{Config: config, State: state}
		var accepted atomic.Bool
		skipWhenUnported(t, func() {
			err := store.WorkerTestScopeAsync(context.Background(), sessionID, func(ctx context.Context) error {
				_, err := controller.ResumeSessionControlledWithRepositoryPreflightAndAdmission(
					ctx,
					sessionID,
					"codex",
					"podman",
					store.SessionResumeOptions{},
					nil,
					&RefusingExecutor{Value: "reached provisioning past resume preflight"},
					func() {
						accepted.Store(true)
						record, err := store.LoadSessionRecord(sessionID)
						requireNoError(t, err)
						if record == nil || record.TargetRuntime == nil {
							t.Error("the accepted record has no target runtime")
							return
						}
						if record.TargetRuntime.ExecutionPolicy != variant.expected {
							t.Errorf("execution policy = %s, want %s", record.TargetRuntime.ExecutionPolicy, variant.expected)
						}
					},
				)
				return err
			})
			if err == nil {
				t.Fatal("RefusingExecutor stops after preflight")
			}
			if !accepted.Load() {
				t.Fatalf("resume never reached admission: %s", alternateErrorText(err))
			}
			detail := alternateErrorText(err)
			if strings.Contains(detail, "has no origin") || strings.Contains(detail, "repository provenance") || strings.Contains(detail, "original target") {
				t.Fatalf("cutoff origin-delta resume should pass preflight past bundle_from_manifest: %s", detail)
			}
		})
	}
}
