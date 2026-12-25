package controller

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// The restore runs in a worker process on the target, so what it has to tell
// the person who resumes crosses that process's standard output. This test
// binary runs worker commands as the worker does (see TestMain).
func TestTheRestoreCommandsNoticesReachTheResume(t *testing.T) {
	temp := t.TempDir()
	origin, work := filepath.Join(temp, "origin.git"), filepath.Join(temp, "work")
	store.TestGit(temp, []string{"init", "-q", "--bare", "--initial-branch=main", origin})
	store.TestGit(temp, []string{"clone", "-q", origin, work})
	store.TestGit(work, []string{"config", "user.name", "Test"})
	store.TestGit(work, []string{"config", "user.email", "test@example.com"})
	write := func(name, content string) {
		requireNoError(t, os.WriteFile(filepath.Join(work, name), []byte(content), 0o666))
	}
	commit := func(content string) {
		write("file", content)
		store.TestGit(work, []string{"add", "."})
		store.TestGit(work, []string{"commit", "-q", "-m", strings.TrimSpace(content)})
	}
	write("other", "other\n")
	commit("base\n")
	store.TestGit(work, []string{"push", "-q", "origin", "main"})
	store.TestGit(work, []string{"checkout", "-q", "-b", "side"})
	commit("side\n")
	store.TestGit(work, []string{"checkout", "-q", "main"})
	commit("main\n")
	write("other", "set aside\n")
	merge := checkpoint.GitCommand{Arguments: []string{"merge", "--autostash", "side"}}
	merged, err := checkpoint.SystemGit{}.Run(work, &merge)
	requireNoError(t, err)
	if merged.Status == 0 {
		t.Fatal("the merge has no conflict")
	}
	write("other", "edited during the merge\n")

	snapshot, err := checkpoint.CaptureLiveWorkspaceSnapshotWithCutoff(checkpoint.SystemGit{}, work, filepath.Join(temp, "live"), nil, nil, nil, false, true)
	requireNoError(t, err)
	captured := snapshot.Metadata.Notices
	for _, wanted := range []string{"(merge) was not saved", "saved in the stash"} {
		if !slices.ContainsFunc(captured, func(notice string) bool { return strings.Contains(notice, wanted) }) {
			t.Fatalf("the capture's notices %q lack %q", captured, wanted)
		}
	}
	sessionID := core.LatchRelaySession
	archive := WriteCheckpointArchiveInput(temp, sessionID, CheckpointArchiveInput(sessionID, 0, []checkpoint.RepositorySnapshot{{
		Metadata: core.RepositoryMetadata{
			ID: "project", RelativeDestination: "project", Origin: origin,
			HeadCommit: snapshot.Metadata.Head.Commit, OriginDelta: &snapshot.Metadata,
		},
		OriginDeltaPack: snapshot.Pack,
	}}, nil))
	verified, err := verifyResumeCheckpoint(sessionID, &archive)
	requireNoError(t, err)

	workerRoot, workspace := filepath.Join(temp, sessionID), filepath.Join(temp, "workspace")
	requireNoError(t, os.MkdirAll(workerRoot, 0o777))
	requireNoError(t, os.MkdirAll(workspace, 0o777))
	restored := filepath.Join(workspace, "project")
	store.TestGit(workspace, []string{"clone", "-q", "--no-checkout", origin, restored})
	binary, err := os.Executable()
	requireNoError(t, err)
	name := "hel"
	if runtime.GOOS == "windows" {
		name = "hel.exe"
	}
	_, err = core.InstallFileLink(binary, filepath.Join(workerRoot, name))
	requireNoError(t, err)

	var notices []l10n.Message
	backend := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: workerRoot}
	requireNoError(t, (&Controller{}).runRestoreCommand(sessionID, &backend, restoreFreshWorker{
		restore: &restoreIntoTarget{RestoredArchive: archive.ArchivePath, RestoredArchiveManifest: &verified.Manifest},
		spec: &checkpoint.CheckpointRestoreSpec{
			ArchivePath: archive.ArchivePath, WorkspaceRoot: workspace,
			RelayRoot: filepath.Join(workerRoot, "relay"), HarnessHome: filepath.Join(temp, "home"),
			RestoreRepositories: true, QueuePolicy: checkpoint.QueueRestorePolicyRestore,
		},
	}, &notices, core.ProcessExecutor{}))
	var shown []string
	for _, notice := range notices {
		shown = append(shown, notice.English())
	}
	if !slices.Equal(shown, captured) {
		t.Fatalf("the resume shows %q, want %q", shown, captured)
	}
	content, err := os.ReadFile(filepath.Join(restored, "other"))
	requireNoError(t, err)
	if string(content) != "edited during the merge\n" {
		t.Fatalf("other = %q", content)
	}
}
