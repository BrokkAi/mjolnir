// Port of the conversion-preflight tests of
// mj-controller/src/controller/resume/tests.rs.

package controller

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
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
)

// preflightPublishManifest publishes manifest as the session's next mirror
// generation.
func preflightPublishManifest(t *testing.T, sessionID string, generation int64, buildDir string, manifest *checkpoint.Manifest) {
	t.Helper()
	encoded, err := core.SerdeJSON(manifest)
	requireNoError(t, err)
	_, err = store.PublishTestGeneration(sessionID, generation, 0, buildDir, string(encoded), false)
	requireNoError(t, err)
}

func preflightClassifyLoss(t *testing.T, controller *Controller, sessionID string, executor core.CommandExecutor) TargetLossClassification {
	t.Helper()
	classification, err := ClassifyTargetLoss(controller, sessionID, executor)
	requireNoError(t, err)
	if _, ok := classification.(TargetLossClassificationLost); !ok {
		t.Fatalf("expected lost host: %#v", classification)
	}
	return classification
}

// preflightClone clones remote into target with the system Git.
func preflightClone(t *testing.T, remote string, target string) {
	t.Helper()
	output, err := exec.Command("git", "clone", remote, target).CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, output)
	}
}

// checkedOut is content as Git checks it out at path in repository, through
// the line-ending conversion the host's and the repository's configuration
// choose: Git for Windows, whose core.autocrlf is true, writes an LF file
// with CRLF.
func checkedOut(t *testing.T, repository string, path string, content []byte) string {
	t.Helper()
	stored, err := core.RunWithInput(exec.Command("git", "-C", repository, "hash-object", "-w", "--no-filters", "--stdin"), content)
	if err != nil || !stored.Status.Success() {
		t.Fatalf("store %s: %v %s", path, err, stored.Stderr)
	}
	blob := strings.TrimSpace(string(stored.Stdout))
	written, err := core.Capture(context.Background(), exec.Command("git", "-C", repository, "cat-file", "--filters", "--path="+path, blob))
	if err != nil || !written.Status.Success() {
		t.Fatalf("check out %s: %v %s", path, err, written.Stderr)
	}
	return string(written.Stdout)
}

// Hard-won: c77d71fc3 review: a retained failed target skipped conversion confirmation.
// Resumes into a local Podman target, which only Linux hosts support.
func TestALocalCheckoutResumingIntoAContainerPreflightsItsConversion(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Rust: #[cfg(target_os = \"linux\")]")
	}
	if !preflightIsolatedRestoreSource(t) {
		return
	}
	skipWhenUnported(t, func() {
		installIsolatedWriter(t)
		ctx := context.Background()
		for _, failed := range []bool{true, false} {
			checkout, _, remote := CheckoutWithNetworkRemote(t)
			requireNoError(t, os.WriteFile(filepath.Join(checkout, "untracked.txt"), []byte(strings.Repeat("u", 2048)), 0o666))
			session := RawSessionOn("local-bare", checkout)
			if failed {
				session.State = core.SessionStateError
				session.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(checkout, "missing-worker")}
			}
			config := ResumeCompatibilityConfig()
			config.Bundles[session.BundleID] = store.LocalBundle(checkout)
			archiveDirectory := t.TempDir()
			checkpointMetadata := WriteCheckpointGateArchive(archiveDirectory, session.ID, 3)
			session.Checkpoint = &checkpointMetadata
			sessionID := session.ID
			controller := preflightController(config, session)
			executor := &FixtureRemoteExecutor{remote: remote}

			converting, err := controller.PreflightResumeRepositorySources(ctx, sessionID, nil, "podman", executor)
			requireNoError(t, err)
			conversion, ok := converting.(core.ResumeRepositorySourcePreflightConvertingRawCheckout)
			if !ok {
				t.Fatalf("a container destination converts the checkout, got %#v", converting)
			}
			if conversion.Receipt.SessionID != sessionID {
				t.Fatalf("receipt session = %q", conversion.Receipt.SessionID)
			}
			if conversion.Preview.FetchURL != FixtureFetchURL {
				t.Fatalf("fetch url = %q", conversion.Preview.FetchURL)
			}
			if conversion.Preview.UntrackedFiles != 1 {
				t.Fatalf("untracked files = %d", conversion.Preview.UntrackedFiles)
			}
			if !conversion.Preview.HostCheckoutRetained {
				t.Fatal("the host checkout is not retained")
			}

			inPlace, err := controller.PreflightResumeRepositorySources(ctx, sessionID, nil, "local-bare", executor)
			requireNoError(t, err)
			if _, ok := inPlace.(core.ResumeRepositorySourcePreflightReady); !ok {
				t.Fatal("resuming in place asks nothing")
			}
			if failed {
				continue
			}
			controller.State.Sessions.GetMut(sessionID).Checkpoint = nil
			requireNoError(t, store.SaveState(&controller.State))
			files := MirrorGitParts(sessionID, []string{"project"})
			files = slices.DeleteFunc(files, func(file checkpoint.ManifestFile) bool {
				return strings.HasPrefix(file.Path, "git/")
			})
			manifest := checkpoint.Manifest{
				Files:               files,
				RepositoriesCovered: []string{},
				PrimaryRepository:   nil,
				WorkerFieldsOrdinal: 0,
				Trigger:             "test",
				Git:                 core.GitCaptureCaptured{},
				GitOrdinal:          nil,
				GitOrdinals:         map[string]uint64{},
				RetainedCheckouts:   map[string]string{},
				GitCaptureTimes:     nil,
				HistoryOnly:         false,
				GitNotices:          []string{},
			}
			preflightPublishManifest(t, sessionID, 1, "one", &manifest)
			result, err := controller.PreflightResumeRepositorySources(ctx, sessionID, nil, "podman", executor)
			requireNoError(t, err)
			live, ok := result.(core.ResumeRepositorySourcePreflightConvertingRawCheckout)
			if !ok {
				t.Fatal("expected live conversion preview")
			}
			if live.Preview.UntrackedFiles != 1 {
				t.Fatalf("untracked files = %d", live.Preview.UntrackedFiles)
			}
			if live.Preview.CaptureDescription != nil {
				t.Fatalf("capture description = %q", *live.Preview.CaptureDescription)
			}

			// A different checkout with the same path on this daemon is not
			// a recovery source when the recorded remote host is gone.
			record := controller.State.Sessions.GetMut(sessionID)
			record.State = core.SessionStateError
			record.TargetTemplateID = "lost-host"
			lostHost, err := core.NewMachineID("lost-host")
			requireNoError(t, err)
			record.MachineID = &lostHost
			record.Target = core.TargetLocatorSshBare{
				Host:      "gone.example.test",
				Workspace: fmt.Sprintf("/lost/%s", sessionID),
				WorkerID:  nil,
			}
			mirroredAt := int64(1)
			record.PublishedMirrorAtMs = &mirroredAt
			requireNoError(t, store.SaveState(&controller.State))
			empty := core.MaterializedSessionEmpty(sessionID)
			requireNoError(t, store.SaveMaterializedSession(&empty))
			profileDirectory := t.TempDir()
			controller.Config.Profiles["codex"] = loggedInCodexProfile(t, profileDirectory)
			loss := preflightClassifyLoss(t, controller, sessionID, &RefusingExecutor{Value: "unexpected source probe"})
			preflight := func() error {
				_, err := controller.PreflightResumeRepositorySourcesWithToken(context.Background(),
					sessionID, nil, "podman", nil, &RefusingExecutor{Value: "unexpected source probe"})
				return err
			}
			resume := func() error {
				_, err := store.WorkerTestScopeAsync(ctx, sessionID, func(ctx context.Context) preflightResumeOutcome {
					materialized, err := controller.ResumeSessionWithConfirmedLoss(
						ctx, sessionID, "codex", "podman", store.SessionResumeOptions{}, nil, loss,
						&RefusingExecutor{Value: "unexpected source probe"}, func() {},
						nil,
						LifecycleWorker{},
						nil,
					)
					return preflightResumeOutcome{materialized: materialized, err: err}
				}).unpack()
				return err
			}
			// While the session also records an archive, that archive might
			// restore it, so neither preflight nor Resume refuses for good:
			// not when the archive fails to verify, nor when it verifies but
			// the newer mirror outranks it.
			snapshot, err := checkpoint.CollectGitMetadataSnapshot(checkpoint.SystemGit{}, checkout, &checkpoint.GitCollectionSpec{
				ID:                  HostCheckoutRepository,
				RelativeDestination: "source",
				History:             checkpoint.GitHistoryModeNoBundle{},
				OriginOverride:      nil,
			})
			requireNoError(t, err)
			historyOnlyArchive := WriteCheckpointArchiveInput(t.TempDir(), sessionID, CheckpointArchiveInput(sessionID, 0, []checkpoint.RepositorySnapshot{snapshot}, nil))
			historyOnlyArchive.CreatedAt = "2020-01-01T00:00:00Z"
			unreadable := checkpointMetadata
			unreadable.ArchivePath = filepath.Join(archiveDirectory, "unreadable.tar")
			for _, archive := range []struct {
				name     string
				metadata core.CheckpointMetadata
			}{{"unreadable archive", unreadable}, {"outranked history-only archive", historyOnlyArchive}} {
				controller.State.Sessions.GetMut(sessionID).Checkpoint = &archive.metadata
				requireNoError(t, store.SaveState(&controller.State))
				selected, err := selectRestoreSource(controller.State.Sessions.GetShared(sessionID), &controller.Config, restoreScopeFullRestore, nil)
				requireNoError(t, err)
				if _, mirror := selected.Source.(restoreSourceMirror); !mirror {
					t.Fatalf("%s: selected %T, want the mirror", archive.name, selected.Source)
				}
				for what, err := range map[string]error{"preflight": preflight(), "resume": resume()} {
					if _, refused := core.RefusalOf(err); refused || err == nil {
						t.Fatalf("%s, %s: want a plain error, got %T: %v", archive.name, what, err, err)
					}
				}
			}
			controller.State.Sessions.GetMut(sessionID).Checkpoint = nil
			requireNoError(t, store.SaveState(&controller.State))
			// Without it, both refuse for good, in the reader's language: a
			// copy without Git cannot rebuild the lost checkout.
			for what, err := range map[string]error{"preflight": preflight(), "resume": resume()} {
				refusal, ok := core.RefusalOf(err)
				if !ok || !refusal.IsFinal() || refusal.Kind() != core.RefusalKindPrecondition || refusal.Message() != "This session's checkout is missing and no recovery copy holds its files, so Resume cannot restore it. Its conversation is still readable; start a new session to continue its work." {
					t.Fatalf("%s: want final precondition refusal, got %T: %v", what, err, err)
				}
				if french := refusal.MessageIn(l10n.For("fr")); !strings.HasPrefix(french, "La copie de travail de cette session est introuvable") {
					t.Fatalf("%s: French words = %q", what, french)
				}
			}

			// A marker alone does not invent an origin or probe the lost path.
			manifest.HistoryOnly = true
			preflightPublishManifest(t, sessionID, 2, "two", &manifest)
			_, err = controller.PreflightResumeRepositorySourcesWithToken(context.Background(),
				sessionID, nil, "podman", nil, &RefusingExecutor{Value: "unexpected source probe"})
			if refusal, ok := core.RefusalOf(err); !ok || !refusal.IsFinal() || !strings.Contains(refusal.Message(), "no recorded network origin") {
				t.Fatalf("%v", err)
			}

			// The explicit marker changes a no-Git generation into a
			// deliberate history-only recovery, using only recorded origin.
			requireNoError(t, os.WriteFile(filepath.Join(checkout, "nested", "file.txt"), []byte("lost edit\n"), 0o666))
			fresh := t.TempDir()
			freshCheckout := filepath.Join(fresh, "origin")
			preflightClone(t, remote, freshCheckout)
			baseText, err := os.ReadFile(filepath.Join(freshCheckout, "nested", "file.txt"))
			requireNoError(t, err)
			if string(baseText) != "base\n" {
				t.Fatalf("nested/file.txt = %q", baseText)
			}
			bundle := controller.Config.Bundles[controller.State.Sessions.GetShared(sessionID).BundleID]
			project, err := mjimport.Snapshot(&bundle, executor, false)
			requireNoError(t, err)
			project.NetworkSources[project.Bundle.PrimaryRepo] = core.NetworkGitSource{FetchURL: FixtureFetchURL, PushURLs: []string{}}
			controller.State.Sessions.GetMut(sessionID).Project = &project
			requireNoError(t, store.SaveState(&controller.State))
			root := core.CurrentDataLayout().SessionMirrorBuildDir(sessionID, "")
			nativeBytes := []byte("{\"type\":\"session_meta\"}\n")
			requireNoError(t, os.WriteFile(filepath.Join(root, "history-native"), nativeBytes, 0o666))
			manifest.Files = append(manifest.Files, wholeFileManifestEntry(
				"native/sessions/2026/08/09/rollout-native-session.jsonl", "history-native", nativeBytes))
			manifest.HistoryOnly = true
			preflightPublishManifest(t, sessionID, 3, "three", &manifest)
			previewResult, err := controller.PreflightResumeRepositorySourcesWithToken(context.Background(),
				sessionID, nil, "podman", nil, &RefusingExecutor{Value: "unexpected source probe"})
			requireNoError(t, err)
			historyOnly, ok := previewResult.(core.ResumeRepositorySourcePreflightConvertingRawCheckout)
			if !ok {
				t.Fatal("expected history-only preview")
			}
			if historyOnly.Preview.CaptureDescription == nil || !strings.Contains(*historyOnly.Preview.CaptureDescription, "local changes cannot be recovered") {
				t.Fatalf("capture description = %v", historyOnly.Preview.CaptureDescription)
			}
			current := controller.State.Sessions.GetShared(sessionID)
			selected, err := selectRestoreSource(current, &controller.Config, restoreScopeFullRestore, nil)
			requireNoError(t, err)
			if len(selected.MissingRepositories) != 0 {
				t.Fatalf("missing repositories = %v", selected.MissingRepositories)
			}
			gitOnly, err := selectRestoreSource(current, &controller.Config, restoreScopeGitOnly, nil)
			requireNoError(t, err)
			requireVerificationRefusal(t, gitOnly)
			if detail := gitOnly.Failures.text(); !strings.Contains(detail, "history-only mirror has no captured Git") {
				t.Fatal(detail)
			}
			missing := mirrorMissingRepositories(current, &controller.Config, selected.Mirror.Manifest())
			if len(missing) == 0 {
				t.Fatal("the history-only mirror holds every repository")
			}
			conversionSource := core.NetworkGitSource{
				FetchURL: "https://example.com/current.git",
				PushURLs: []string{"https://example.com/push.git"},
			}
			prepared, err := store.WorkerTestScopeAsync(ctx, sessionID, func(ctx context.Context) preflightPrepared {
				owner, err := store.Require(ctx, sessionID)
				requireNoError(t, err)
				gate, _ := owner.Admission().GateAndSession()
				slot := gate.ProjectMemorySyncSlot(sessionID)
				guard, err := slot.Checkpoint(ctx)
				requireNoError(t, err)
				defer guard.Release()
				archive, err := controller.prepareMirrorArchive(current, &selected, true, &conversionSource, guard, false)
				return preflightPrepared{archive: archive, err: err}
			}).unpack()
			requireNoError(t, err)
			defer prepared.Archive.Close()
			repository := &prepared.Archive.Manifest.Repositories[0].Metadata
			if !repository.ReviewRefsMetadataOnly {
				t.Fatal("the conversion archive keeps Git history")
			}
			if repository.Origin != conversionSource.FetchURL {
				t.Fatalf("origin = %q", repository.Origin)
			}
			if !slices.Equal(repository.PushURLs, conversionSource.PushURLs) {
				t.Fatalf("push urls = %v", repository.PushURLs)
			}
			_, err = checkpoint.RestoreSingleRepositoryIntoCheckout(prepared.Archive.Path, freshCheckout, checkpoint.SystemGit{})
			requireNoError(t, err)
			home := t.TempDir()
			requireNoError(t, checkpoint.RestoreCheckpoint(&checkpoint.CheckpointRestoreSpec{
				ArchivePath:           prepared.Archive.Path,
				WorkspaceRoot:         home,
				ReportRoot:            nil,
				RelayRoot:             filepath.Join(home, "relay"),
				HarnessHome:           filepath.Join(home, "native-home"),
				RestoreRepositories:   false,
				RestoreNative:         true,
				QueuePolicy:           checkpoint.QueueRestorePolicyRestore,
				PrimaryRepositoryRoot: nil,
			}, checkpoint.SystemGit{}))
			restored, err := os.ReadFile(filepath.Join(home, "native-home", "sessions", "2026", "08", "09", "rollout-native-session.jsonl"))
			requireNoError(t, err)
			if !bytes.Equal(restored, nativeBytes) {
				t.Fatalf("native file = %q", restored)
			}
			// Local Podman provisioning is supported only on Linux; the
			// conversion preflight and archive assertions above still run
			// on other Unix hosts.
			var accepted atomic.Bool
			stopAtProvisioning := &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
				if command.Program != "podman" {
					t.Errorf("program = %q, want podman", command.Program)
				}
				return core.CommandOutput{}, fmt.Errorf("reached destination provisioning")
			}}
			lossAgain := preflightClassifyLoss(t, controller, sessionID, &RefusingExecutor{Value: "unexpected source probe"})
			_, err = store.WorkerTestScopeAsync(ctx, sessionID, func(ctx context.Context) preflightResumeOutcome {
				materialized, err := controller.ResumeSessionWithConfirmedLoss(
					ctx, sessionID, "codex", "podman", store.SessionResumeOptions{}, nil, lossAgain,
					stopAtProvisioning, func() { accepted.Store(true) },
					nil,
					LifecycleWorker{},
					nil,
				)
				return preflightResumeOutcome{materialized: materialized, err: err}
			}).unpack()
			if !accepted.Load() {
				t.Fatal("the resume was not accepted")
			}
			if err == nil || !strings.Contains(alternateErrorText(err), "reached destination provisioning") {
				t.Fatalf("%v", err)
			}
		}
	})
}

type preflightResumeOutcome struct {
	materialized core.MaterializedSession
	err          error
}

func (o preflightResumeOutcome) unpack() (core.MaterializedSession, error) {
	return o.materialized, o.err
}

type preflightPrepared struct {
	archive preparedMirrorArchive
	err     error
}

func (p preflightPrepared) unpack() (preparedMirrorArchive, error) { return p.archive, p.err }

// Resume builds its archive from the published mirror, and the archive refuses
// a plain directory that carries Git state.
func TestHistoryOnlyMirrorOfPlainDirectoryPreparesResumeArchive(t *testing.T) {
	if !preflightIsolatedRestoreSource(t) {
		return
	}
	historyOnlyMirrorOfPlainDirectoryPreparesResumeArchive(t, "folder")
}

// An empty GitHub clone records its remote, and its archive is still that of
// a plain directory (#2815).
func TestHistoryOnlyMirrorOfAnEmptyGithubClonePreparesAPlainResumeArchive(t *testing.T) {
	if !preflightIsolatedRestoreSource(t) {
		return
	}
	historyOnlyMirrorOfPlainDirectoryPreparesResumeArchive(t, "empty GitHub clone")
}

// historyOnlyMirrorOfPlainDirectoryPreparesResumeArchive runs in an isolated
// child, so its store holds this one session and its first publication.
func historyOnlyMirrorOfPlainDirectoryPreparesResumeArchive(t *testing.T, name string) {
	installIsolatedWriter(t)
	ctx := context.Background()
	directory := plainDirectories(t)[name]
	project := acceptPlainDirectory(t, name, directory)
	session := RawSessionOn("local-bare", directory)
	session.Project = &project
	id := session.ID
	controller := preflightController(ResumeCompatibilityConfig(), session)
	requireNoError(t, store.SaveState(&controller.State))
	projection := core.MaterializedSessionEmpty(id)
	requireNoError(t, store.SaveMaterializedSession(&projection))
	encoded, err := core.SerdeJSON(&checkpoint.Manifest{
		Files:       MirrorGitParts(id, nil),
		Trigger:     "test",
		Git:         core.GitCaptureCaptured{},
		HistoryOnly: true,
	})
	requireNoError(t, err)
	outcome, err := store.PublishTestGeneration(id, 1, 0, "one", string(encoded), false)
	requireNoError(t, err)
	if _, published := outcome.(store.PublishOutcomePublished); !published {
		t.Fatalf("publication = %#v, want the session's first mirror", outcome)
	}
	current := controller.State.Sessions.GetShared(id)
	selected, err := selectRestoreSource(current, &controller.Config, restoreScopeFullRestore, nil)
	requireNoError(t, err)
	prepared, err := store.WorkerTestScopeAsync(ctx, id, func(ctx context.Context) preflightPrepared {
		owner, err := store.Require(ctx, id)
		requireNoError(t, err)
		gate, _ := owner.Admission().GateAndSession()
		guard, err := gate.ProjectMemorySyncSlot(id).Checkpoint(ctx)
		requireNoError(t, err)
		defer guard.Release()
		archive, err := controller.prepareMirrorArchive(current, &selected, false, nil, guard, false)
		return preflightPrepared{archive: archive, err: err}
	}).unpack()
	requireNoError(t, err)
	defer prepared.Archive.Close()
	repositories := prepared.Archive.Manifest.Repositories
	if len(repositories) != 1 || !repositories[0].Metadata.PlainDirectory {
		t.Fatalf("repositories = %+v, want one plain directory", repositories)
	}
}
