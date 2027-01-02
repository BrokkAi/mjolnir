// Port of the recovery-copy selection tests of
// mj-controller/src/controller/resume/tests.rs.

package controller

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// Rust: a manifest file written whole, with no recorded hash.
func unhashedManifestFile(path string, storage string, length int) checkpoint.ManifestFile {
	return checkpoint.ManifestFile{
		Path:        path,
		SyncType:    core.SyncTypeWholeFile,
		Storage:     storage,
		Len:         uint64(length),
		ChunkHashes: []string{},
		PageHashes:  []string{},
		Patches:     []checkpoint.SqlitePatch{},
	}
}

func TestOriginlessCloneMirrorVerifiesAndRestoresOnItsSourceHost(t *testing.T) {
	source := CommittedRepository(t)
	session := ManagedCloneSession(source, "local-mirror")
	worktree := session.ManagedWorktree
	checkout := worktree.WorktreeRoot
	store.TestGit(checkout, []string{"config", "user.name", "Tests"})
	store.TestGit(checkout, []string{"config", "user.email", "tests@example.invalid"})
	requireNoError(t, os.WriteFile(filepath.Join(checkout, "nested", "file.txt"), []byte("committed\n"), 0o666))
	store.TestGit(checkout, []string{"add", "nested/file.txt"})
	store.TestGit(checkout, []string{"commit", "-m", "work"})
	head := store.TestGit(checkout, []string{"rev-parse", "HEAD"})
	requireNoError(t, os.WriteFile(filepath.Join(checkout, "nested", "file.txt"), []byte("dirty\n"), 0o666))
	mirror := t.TempDir()
	snapshot, err := checkpoint.CaptureLiveWorkspaceSnapshot(checkpoint.SystemGit{}, checkout, filepath.Join(mirror, "pack"), &source, nil)
	requireNoError(t, err)
	metadata, err := core.SerdeJSON(snapshot.Metadata)
	requireNoError(t, err)
	var files []checkpoint.ManifestFile
	for _, part := range []struct {
		name  string
		bytes []byte
	}{
		{"metadata.json", metadata},
		{"checkout.json", []byte(`{"checkout_subdirectory":null}`)},
	} {
		requireNoError(t, os.WriteFile(filepath.Join(mirror, part.name), part.bytes, 0o666))
		files = append(files, unhashedManifestFile("git/"+part.name, part.name, len(part.bytes)))
	}
	ordinal := uint64(0)
	manifest := checkpoint.Manifest{
		Files:               files,
		RepositoriesCovered: []string{"project"},
		PrimaryRepository:   ctlStr("project"),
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
	executor := core.ProcessExecutor{}
	requireNoError(t, validateMirrorGitPreflight(mirror, &manifest, worktree, worktree.Target, nil, "test", executor))
	missingSource := *worktree
	missingSource.SourceRepository = filepath.Join(source, "removed-source")
	requireNoError(t, validateMirrorGitPreflight(mirror, &manifest, &missingSource, worktree.Target, nil, "test", executor))
	if err := validateMirrorGitPreflight(mirror, &manifest, worktree, nil, nil, "test", executor); err == nil {
		t.Fatal("a mirror without a destination was accepted")
	}
	if err := validateSnapshotOrigin(
		snapshotOriginConfigured{value: source},
		[]string{"0000000000000000000000000000000000000001"},
		worktree,
		worktree.Target,
		executor,
	); err == nil {
		t.Fatal("an origin without the required commit was accepted")
	}
	retained := manifest
	retained.Files = nil
	retained.RepositoriesCovered = nil
	retained.PrimaryRepository = ctlStr("project")
	retained.Git = core.GitCaptureRetained{Checkout: checkout}
	retained.GitOrdinal = nil
	retained.RetainedCheckouts = map[string]string{"project": checkout}
	owner := &mirrorCheckoutOwner{worktree.Target, checkout}
	requireNoError(t, validateMirrorGitPreflight(mirror, &retained, worktree, worktree.Target, owner, "local-mirror", executor))
	err = validateMirrorGitPreflight(mirror, &retained, worktree, nil, owner, "local-mirror", executor)
	if err == nil {
		t.Fatal("a retained checkout without a destination was accepted")
	}
	if refusal, ok := core.RefusalOf(err); !ok || !strings.Contains(refusal.Message(), "This repository has no remote. Resume on local-mirror") {
		t.Fatalf("error = %s", alternateErrorText(err))
	}
	// Git failing on the retained checkout says nothing about the checkout.
	unreadable := &ctlTestExecutor{execute: func(*core.CommandSpec) (core.CommandOutput, error) {
		return core.CommandOutput{Status: 128, Stdout: []byte{}, Stderr: []byte("fatal: injected failure")}, nil
	}}
	err = validateMirrorGitPreflight(mirror, &retained, worktree, worktree.Target, owner, "local-mirror", unreadable)
	if _, refused := core.RefusalOf(err); err == nil || refused || !strings.Contains(err.Error(), "check retained checkout") || !strings.Contains(err.Error(), "injected failure") {
		t.Fatalf("a failed Git check answered %v", err)
	}
	restored := filepath.Join(source, "restored")
	store.TestGit(source, []string{"clone", "--no-checkout", source, restored})
	_, err = checkpoint.RestoreWorkspaceSnapshot(checkpoint.SystemGit{}, snapshot, restored)
	requireNoError(t, err)
	if got := store.TestGit(restored, []string{"rev-parse", "HEAD"}); got != head {
		t.Fatalf("restored HEAD = %s, want %s", got, head)
	}
	restoredBytes, err := os.ReadFile(filepath.Join(restored, "nested", "file.txt"))
	requireNoError(t, err)
	if string(restoredBytes) != "dirty\n" {
		t.Fatalf("restored file = %q", restoredBytes)
	}
	requireNoError(t, os.RemoveAll(checkout))
	if err := validateMirrorGitPreflight(mirror, &retained, worktree, worktree.Target, owner, "local-mirror", executor); err == nil {
		t.Fatal("a retained checkout that is gone was accepted")
	}
}

// The preflight asks Git about the retained checkout itself: a repository in
// a parent directory is not the checkout (#3319), and neither is a `.git`
// configured bare, which has no working tree (#3432).
func TestRetainedCheckoutPreflightIgnoresTheRepositoryAroundIt(t *testing.T) {
	outer := CommittedRepository(t)
	nested := filepath.Join(outer, "nested checkout")
	store.TestGit(outer, []string{"init", nested})
	linked := filepath.Join(outer, "linked worktree")
	store.TestGit(outer, []string{"worktree", "add", "--detach", linked})
	configuredBare := filepath.Join(outer, "checkout configured bare")
	store.TestGit(outer, []string{"init", configuredBare})
	store.TestGit(configuredBare, []string{"config", "core.bare", "true"})
	plain := filepath.Join(outer, "plain directory")
	requireNoError(t, os.Mkdir(plain, 0o777))
	emptyGit := filepath.Join(outer, "empty git directory")
	requireNoError(t, os.MkdirAll(filepath.Join(emptyGit, ".git"), 0o777))
	broken := filepath.Join(outer, "broken gitfile")
	requireNoError(t, os.Mkdir(broken, 0o777))
	requireNoError(t, os.WriteFile(filepath.Join(broken, ".git"), []byte("gitdir: "+filepath.Join(outer, "missing")+"\n"), 0o666))

	targetShell, err := core.POSIXShell()
	requireNoError(t, err)
	sshShim := &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		if command.Program != "ssh" || len(command.Args) == 0 {
			t.Fatalf("expected an ssh command: %+v", command)
		}
		shell := core.NewCommandSpec(targetShell, []string{"-c", command.Args[len(command.Args)-1]})
		return core.ProcessExecutor{}.Execute(&shell)
	}}
	for _, on := range []struct {
		name     string
		target   core.ManagedWorktreeTarget
		executor core.CommandExecutor
		path     func(string) string
	}{
		{"local", core.ManagedWorktreeTargetLocal{}, core.ProcessExecutor{}, func(path string) string { return path }},
		{"ssh", core.ManagedWorktreeTargetSsh{Destination: "remote-box", SSHArgs: []string{}}, sshShim, filepath.ToSlash},
	} {
		check := func(checkout string) error {
			checkout = on.path(checkout)
			owner := &mirrorCheckoutOwner{on.target, checkout}
			origin := snapshotOriginRetained{checkout: checkout, owner: owner, ownerName: on.name}
			return validateSnapshotOrigin(origin, nil, nil, on.target, on.executor)
		}
		for _, checkout := range []string{nested, linked} {
			if err := check(checkout); err != nil {
				t.Errorf("%s: retained checkout %s was refused: %v", on.name, checkout, err)
			}
		}
		for _, checkout := range []string{configuredBare, plain, emptyGit, broken, filepath.Join(outer, "removed")} {
			err := check(checkout)
			if _, refused := core.RefusalOf(err); err == nil || refused || !strings.Contains(err.Error(), "check retained checkout") {
				t.Errorf("%s: retained checkout %s answered %v", on.name, checkout, err)
			}
		}
	}
}

func publishTestGeneration(t *testing.T, sessionID string, generation int64, buildDir string, manifest string) {
	t.Helper()
	_, err := store.PublishTestGeneration(sessionID, generation, 0, buildDir, manifest, false)
	requireNoError(t, err)
}

func mustMarshalManifest(t *testing.T, manifest *checkpoint.Manifest) string {
	t.Helper()
	encoded, err := core.SerdeJSON(manifest)
	requireNoError(t, err)
	return string(encoded)
}

func requireMirrorSource(t *testing.T, selection restoreSelection) selectedMirror {
	t.Helper()
	mirror, ok := selection.Source.(restoreSourceMirror)
	if !ok {
		t.Fatalf("source = %T, want a mirror", selection.Source)
	}
	return mirror.value
}

func TestLocalFileOriginProbesThePathGitClones(t *testing.T) {
	source := CommittedRepository(t)
	session := ManagedCloneSession(source, "file-origin-probe")
	worktree := session.ManagedWorktree
	head := store.TestGit(source, []string{"rev-parse", "HEAD"})
	outer := t.TempDir()
	nested := filepath.Join(outer, "nested")
	elsewhere := filepath.Join(nested, "elsewhere")
	requireNoError(t, os.MkdirAll(elsewhere, 0o777))
	// URL parsing drops `session/..` and would name this decoy repository.
	// On POSIX, Git follows the symlink to `nested/elsewhere`, so
	// `session/..` is `nested` and the clone comes from `nested/origin.git`.
	// Windows applies `..` to the path text before it follows a link, so
	// there `session/..` is `outer` and Git clones the decoy.
	decoy := filepath.Join(outer, "origin.git")
	output, err := exec.Command("git", "init", "--bare", decoy).CombinedOutput()
	if err != nil {
		t.Fatalf("git init: %v: %s", err, output)
	}
	store.TestGit(source, []string{"push", decoy, "HEAD:refs/heads/master"})
	requireNoError(t, core.InstallDirectoryLink(elsewhere, filepath.Join(outer, "session")))
	// On Windows this is `file://C:\…`: Git reads a drive where a URL has
	// its host as the start of the path.
	url := "file://" + outer + "/session/../origin.git"
	err = validateSnapshotOrigin(
		snapshotOriginConfigured{value: url},
		[]string{head},
		worktree,
		worktree.Target,
		core.ProcessExecutor{},
	)
	if runtime.GOOS == "windows" {
		requireNoError(t, err)
	} else if err == nil || !strings.Contains(alternateErrorText(err), "unavailable") {
		t.Fatalf("error = %v, want an unavailable origin", err)
	}

	real := filepath.Join(nested, "origin.git")
	output, err = exec.Command("git", "init", "--bare", real).CombinedOutput()
	if err != nil {
		t.Fatalf("git init: %v: %s", err, output)
	}
	store.TestGit(source, []string{"push", real, "HEAD:refs/heads/master"})
	requireNoError(t, validateSnapshotOrigin(
		snapshotOriginConfigured{value: url},
		[]string{head},
		worktree,
		worktree.Target,
		core.ProcessExecutor{},
	))
}

func TestLocalOriginReplacedByAPlainDirectoryRefuses(t *testing.T) {
	source := CommittedRepository(t)
	session := ManagedCloneSession(source, "plain-origin")
	worktree := session.ManagedWorktree
	head := store.TestGit(source, []string{"rev-parse", "HEAD"})
	plain := filepath.Join(source, "plain")
	requireNoError(t, os.Mkdir(plain, 0o777))
	err := validateSnapshotOrigin(
		snapshotOriginConfigured{value: plain},
		[]string{head},
		worktree,
		worktree.Target,
		core.ProcessExecutor{},
	)
	if err == nil || !strings.Contains(alternateErrorText(err), "unavailable") {
		t.Fatalf("error = %v, want an unavailable origin", err)
	}
}

// batchProbeRecordingExecutor records every command and runs it as a process.
type batchProbeRecordingExecutor struct {
	core.ProcessExecutor
	mutex    sync.Mutex
	commands []core.CommandSpec
}

func (e *batchProbeRecordingExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	e.mutex.Lock()
	e.commands = append(e.commands, *command)
	e.mutex.Unlock()
	return core.ProcessExecutor{}.Execute(command)
}

func TestLocalOriginPrerequisitesUseOneBatchProbe(t *testing.T) {
	source := CommittedRepository(t)
	session := ManagedCloneSession(source, "batched-prerequisites")
	worktree := session.ManagedWorktree
	head := store.TestGit(source, []string{"rev-parse", "HEAD"})
	tree := store.TestGit(source, []string{"rev-parse", "HEAD^{tree}"})
	executor := &batchProbeRecordingExecutor{}
	requireNoError(t, validateSnapshotOrigin(
		snapshotOriginConfigured{value: source},
		[]string{head, tree},
		worktree,
		worktree.Target,
		executor,
	))
	executor.mutex.Lock()
	defer executor.mutex.Unlock()
	var probes []core.CommandSpec
	for _, command := range executor.commands {
		if slices.Contains(command.Args, "cat-file") {
			probes = append(probes, command)
		}
	}
	if len(probes) != 1 {
		t.Fatalf("cat-file probes = %d, want 1: %v", len(probes), executor.commands)
	}
	batched := 0
	for _, arg := range probes[0].Args {
		if arg == "--batch-check=%(objectname) %(objecttype)" {
			batched++
		}
	}
	if batched != 1 {
		t.Fatalf("batch-check arguments = %d, want 1: %v", batched, probes[0].Args)
	}
}

func TestLocalOriginMissingAPrerequisiteRefusesWithItsName(t *testing.T) {
	source := CommittedRepository(t)
	session := ManagedCloneSession(source, "missing-prerequisite")
	worktree := session.ManagedWorktree
	head := store.TestGit(source, []string{"rev-parse", "HEAD"})
	missing := "0000000000000000000000000000000000000001"
	err := validateSnapshotOrigin(
		snapshotOriginConfigured{value: source},
		[]string{head, missing},
		worktree,
		worktree.Target,
		core.ProcessExecutor{},
	)
	if err == nil {
		t.Fatal("an origin missing a prerequisite was accepted")
	}
	text := alternateErrorText(err)
	if !strings.Contains(text, "missing required Git objects") {
		t.Fatalf("%s", text)
	}
	if !strings.Contains(text, missing) {
		t.Fatalf("%s", text)
	}
}

func TestMultiRepoLiveMirrorRestoreSelectsNewestCompleteSource(t *testing.T) {
	const child = "MJ_MIRROR_SELECT_TEST_CHILD"
	if _, inChild := os.LookupEnv(child); !inChild {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName("controller::resume::tests", t.Name())).
			Env(child, "1").
			IsolatedStore(t.TempDir()))
		return
	}
	installIsolatedWriter(t)
	session := store.CheckpointTestSession("mirror-select")
	state := core.NewStateState()
	state.Sessions.Insert(session.ID, session)
	requireNoError(t, store.SaveState(&state))
	config := core.DefaultConfig()
	bundle := store.LocalBundle("/project")
	second := bundle.Repositories[0]
	second.ID = "second"
	second.Destination = "second"
	bundle.Repositories = append(bundle.Repositories, second)
	config.Bundles[session.BundleID] = bundle
	manifest := checkpoint.Manifest{
		Files:               MirrorGitParts(session.ID, []string{"project", "second"}),
		RepositoriesCovered: []string{"project", "second"},
		PrimaryRepository:   nil,
		WorkerFieldsOrdinal: 0,
		Trigger:             "test",
		Git:                 core.GitCaptureBorrowed{},
		GitOrdinal:          nil,
		GitOrdinals:         map[string]uint64{},
		RetainedCheckouts:   map[string]string{},
		GitCaptureTimes:     nil,
		HistoryOnly:         false,
		GitNotices:          []string{},
	}
	publishTestGeneration(t, session.ID, 1, "one", mustMarshalManifest(t, &manifest))
	generation, err := store.LoadPublishedGeneration(session.ID)
	requireNoError(t, err)
	if generation == nil {
		t.Fatal("the published generation is missing")
	}
	_, digest, err := generation.ReadManifest()
	requireNoError(t, err)
	selected := newSelectedMirror(generation, digest)
	notice, ok := mirrorRestoreNotice(&selected)
	wantNotice := "Restored from the live checkpoint taken at " + generation.PublishedAt + "; work after that time isn't included."
	if !ok || notice.English() != wantNotice {
		t.Fatalf("notice = %q, %v", notice, ok)
	}
	sealed := *generation
	sealed.IsSealed = true
	sealedSelection := newSelectedMirror(&sealed, digest)
	if _, ok := mirrorRestoreNotice(&sealedSelection); ok {
		t.Fatal("a sealed generation has a restore notice")
	}
	missing := mirrorMissingRepositories(&session, &config, &manifest)
	if len(missing) != 0 {
		t.Fatalf("missing = %v", missing)
	}
	if _, ok := mirrorMissingRepositoriesNotice(missing); ok {
		t.Fatal("no repository is missing, yet there is a notice")
	}
	rawSession := session
	rawDirectory := "/project"
	rawSession.ProjectDirectory = &rawDirectory
	rawConfig := cloneConfigForTest(config)
	rawBundle := rawConfig.Bundles[session.BundleID]
	rawBundle.PrimaryRepo = "renamed-primary"
	rawBundle.Repositories = slices.Clone(rawBundle.Repositories)
	rawBundle.Repositories[0].ID = "renamed-primary"
	rawConfig.Bundles[session.BundleID] = rawBundle
	rawMissing := mirrorMissingRepositories(&rawSession, &rawConfig, &manifest)
	if len(rawMissing) != 0 {
		t.Fatalf("raw missing = %v", rawMissing)
	}

	session.Checkpoint = &core.CheckpointMetadata{
		ArchivePath:   "archive",
		Sha256:        strings.Repeat("a", 64),
		CreatedAt:     "2000-01-01T00:00:00Z",
		EventFrontier: 0,
	}
	selection, err := selectRestoreSource(&session, &config, restoreScopeFullRestore, nil)
	requireNoError(t, err)
	requireMirrorSource(t, selection)
	recoveryController := &Controller{Config: config, State: core.NewStateState()}
	recoveryController.State.Sessions.Insert(session.ID, session)
	mirrorPlan, err := ResumeMoveRecoverySource(recoveryController, session.ID)
	requireNoError(t, err)
	if !mirrorPlan.Notice.LiveCheckpoint {
		t.Fatal("the mirror plan is not a live checkpoint")
	}
	session.Checkpoint.CreatedAt = "9999-01-01T00:00:00Z"
	selection, err = selectRestoreSource(&session, &config, restoreScopeFullRestore, nil)
	requireNoError(t, err)
	requireMirrorSource(t, selection)
	recoveryController.State.Sessions.Insert(session.ID, session)
	legacyPlan, err := ResumeMoveRecoverySource(recoveryController, session.ID)
	requireNoError(t, err)
	if !legacyPlan.Notice.LiveCheckpoint {
		t.Fatal("the plan is not a live checkpoint")
	}
	session.Checkpoint.CreatedAt = "2000-01-01T00:00:00Z"
	manifest.RepositoriesCovered = []string{"project"}
	publishTestGeneration(t, session.ID, 2, "two", mustMarshalManifest(t, &manifest))
	selection, err = selectRestoreSource(&session, &config, restoreScopeFullRestore, nil)
	requireNoError(t, err)
	requireMirrorSource(t, selection)
	manifest.RepositoriesCovered = nil
	emptyTimes := map[string]string{}
	manifest.GitCaptureTimes = &emptyTimes
	publishTestGeneration(t, session.ID, 3, "three", mustMarshalManifest(t, &manifest))
	selection, err = selectRestoreSource(&session, &config, restoreScopeFullRestore, nil)
	requireNoError(t, err)
	requireMirrorSource(t, selection)
	manifest.RepositoriesCovered = []string{"project"}
	publishTestGeneration(t, session.ID, 4, "four", mustMarshalManifest(t, &manifest))
	session.Checkpoint = nil
	selection, err = selectRestoreSource(&session, &config, restoreScopeFullRestore, nil)
	requireNoError(t, err)
	chosen := requireMirrorSource(t, selection)
	controller := &Controller{Config: config, State: core.NewStateState()}
	controller.State.Sessions.Insert(session.ID, session)
	controller.State.EnvironmentOwners.Insert(session.ID, "missing-owner")
	// A sub-agent that borrows another session's environment is restored
	// from no recovery copy, a live mirror or a legacy archive alike.
	legacyCopy := restoreSourceLegacyArchive{value: core.CheckpointMetadata{
		ArchivePath: "archive",
		Sha256:      strings.Repeat("a", 64),
		CreatedAt:   "2000-01-01T00:00:00Z",
	}}
	for _, source := range []restoreSource{restoreSourceMirror{value: chosen}, legacyCopy} {
		err := controller.ensureRecoveryCopyOwned(source, session.ID)
		refusal, ok := core.RefusalOf(err)
		if !ok || refusal.Kind() != core.RefusalKindPrecondition || !refusal.IsFinal() || err.Error() != core.BorrowedRecoveryRefusal().Error() {
			t.Fatalf("%T: error = %v", source, err)
		}
	}
	if err := controller.ensureRecoveryCopyOwned(restoreSourceNone{}, session.ID); err != nil {
		t.Fatalf("no recovery copy: error = %v", err)
	}
	controller.State.EnvironmentOwners.Insert(session.ID, session.ID)
	if err := controller.ensureRecoveryCopyOwned(legacyCopy, session.ID); err != nil {
		t.Fatalf("owner: error = %v", err)
	}
	missing = selection.MissingRepositories
	if !slices.Equal(missing, []string{"second"}) {
		t.Fatalf("missing = %v", missing)
	}
	notice, ok = mirrorMissingRepositoriesNotice(missing)
	if !ok || notice.English() != "The mirror did not restore these repositories: second." {
		t.Fatalf("notice = %q, %v", notice, ok)
	}

	legacy := store.CheckpointTestSession("legacy-only-select")
	legacy.Checkpoint = &core.CheckpointMetadata{
		ArchivePath:   "legacy-archive",
		Sha256:        strings.Repeat("b", 64),
		CreatedAt:     "2000-01-01T00:00:00Z",
		EventFrontier: 0,
	}
	legacySelection, err := selectRestoreSource(&legacy, &config, restoreScopeFullRestore, nil)
	requireNoError(t, err)
	if _, err := legacySelection.intoSource(); err == nil {
		t.Fatal("a session whose only copy fails verification selected a source")
	}
}

func requireLegacyArchiveSource(t *testing.T, selection restoreSelection) {
	t.Helper()
	if _, ok := selection.Source.(restoreSourceLegacyArchive); !ok {
		t.Fatalf("source = %T, want a legacy archive (failures: %v)", selection.Source, selection.Failures.text())
	}
}

func requireVerificationRefusal(t *testing.T, selection restoreSelection) {
	t.Helper()
	_, err := selection.intoSource()
	refusal, ok := core.RefusalOf(err)
	const public = "No recovery copy could be verified. Check the daemon log for details, then try again."
	if !ok || refusal.Kind() != core.RefusalKindPrecondition || refusal.IsFinal() || refusal.Words().IsZero() || alternateErrorText(err) != public {
		t.Fatalf("want retryable verification refusal without copy details, got %T: %s", err, alternateErrorText(err))
	}
}

func invalidCheckoutMirrorFiles(t *testing.T, sessionID string) []checkpoint.ManifestFile {
	t.Helper()
	files := MirrorGitParts(sessionID, []string{"project"})
	// The published checksum matches. Only Git preflight rejects the path.
	for i, part := range files {
		if part.Path == "git/project/checkout.json" {
			data := []byte(`{"checkout_subdirectory":"../outside"}`)
			root := core.CurrentDataLayout().SessionMirrorBuildDir(sessionID, "")
			requireNoError(t, os.WriteFile(filepath.Join(root, part.Storage), data, 0o666))
			files[i] = wholeFileManifestEntry(part.Path, part.Storage, data)
		}
	}
	return files
}

func TestRestoreSourceVerificationFallsBackAndReportsEveryFailure(t *testing.T) {
	if !preflightIsolatedRestoreSource(t) {
		return
	}
	installIsolatedWriter(t)
	directory := t.TempDir()
	session := store.CheckpointTestSession("dddddddddddddddddddddddddddddddd")
	config := core.DefaultConfig()
	config.Bundles[session.BundleID] = store.LocalBundle("/project")
	fixture := filepath.Join("testdata", "tests", "fixtures", "legacy-untracked-checkpoint.hel.zip")
	archivePath := filepath.Join(directory, "legacy.hel.zip")
	fixtureBytes, err := os.ReadFile(fixture)
	requireNoError(t, err)
	requireNoError(t, os.WriteFile(archivePath, fixtureBytes, 0o666))
	verifiedFixture, err := checkpoint.VerifyArchiveStreaming(archivePath)
	requireNoError(t, err)
	archive := core.CheckpointMetadata{
		Sha256:        verifiedFixture.ArchiveSha256,
		ArchivePath:   archivePath,
		CreatedAt:     "2000-01-01T00:00:00Z",
		EventFrontier: 0,
	}
	session.Checkpoint = &archive
	requireNoError(t, store.SaveSession(&session))
	manifest := checkpoint.Manifest{
		Files:               []checkpoint.ManifestFile{unhashedManifestFile("native/missing", "missing", 1)},
		RepositoriesCovered: []string{"project"},
		PrimaryRepository:   nil,
		WorkerFieldsOrdinal: 0,
		Trigger:             "test",
		Git:                 core.GitCaptureBorrowed{},
		GitOrdinal:          nil,
		GitOrdinals:         map[string]uint64{},
		RetainedCheckouts:   map[string]string{},
		GitCaptureTimes:     nil,
		HistoryOnly:         false,
		GitNotices:          []string{},
	}
	// A checksum-valid mirror without seed fields must never outrank the archive
	// or qualify as a complete recovery copy for checkout retirement.
	missingFields := manifest
	missingFields.Files = slices.DeleteFunc(MirrorGitParts(session.ID, []string{"project"}), func(file checkpoint.ManifestFile) bool { return file.Path == "fields.json" })
	publishTestGeneration(t, session.ID, 1, "no-fields", mustMarshalManifest(t, &missingFields))
	generation, err := store.LoadPublishedGeneration(session.ID)
	requireNoError(t, err)
	if _, err := verifyPublishedMirror(t.Context(), generation, restoreScopeFullRestore); err == nil {
		t.Fatal("a mirror without worker fields verified")
	}
	selection, err := selectRestoreSource(&session, &config, restoreScopeFullRestore, nil)
	requireNoError(t, err)
	requireLegacyArchiveSource(t, selection)
	wrongOrdinal := missingFields
	wrongOrdinal.Files = MirrorGitParts(session.ID, []string{"project"})
	wrongOrdinal.WorkerFieldsOrdinal = 1
	publishTestGeneration(t, session.ID, 2, "wrong-ordinal", mustMarshalManifest(t, &wrongOrdinal))
	generation, err = store.LoadPublishedGeneration(session.ID)
	requireNoError(t, err)
	if _, err := verifyPublishedMirror(t.Context(), generation, restoreScopeFullRestore); err == nil {
		t.Fatal("a mirror with the wrong worker fields ordinal verified")
	}
	selection, err = selectRestoreSource(&session, &config, restoreScopeFullRestore, nil)
	requireNoError(t, err)
	requireLegacyArchiveSource(t, selection)
	for _, bad := range []struct {
		ordinal int64
		json    string
	}{
		{3, mustMarshalManifest(t, &manifest)},
		{4, "{"},
	} {
		publishTestGeneration(t, session.ID, bad.ordinal, "bad", bad.json)
		selected, err := selectRestoreSource(&session, &config, restoreScopeFullRestore, nil)
		requireNoError(t, err)
		requireLegacyArchiveSource(t, selected)
		if len(selected.MissingRepositories) != 0 {
			t.Fatalf("missing = %v", selected.MissingRepositories)
		}
		verified := selected.Archive
		canonical, err := core.Canonicalize(archive.ArchivePath)
		requireNoError(t, err)
		if verified.ArchivePath != canonical {
			t.Fatalf("archive path = %s, want %s", verified.ArchivePath, canonical)
		}
		workspace := t.TempDir()
		checkout := filepath.Join(workspace, "project")
		requireNoError(t, os.Mkdir(checkout, 0o777))
		git := func(args ...string) {
			t.Helper()
			command := exec.Command("git", args...)
			command.Dir = checkout
			command.Env = append(os.Environ(), "GIT_AUTHOR_DATE=1700000000 +0000", "GIT_COMMITTER_DATE=1700000000 +0000")
			var stderr bytes.Buffer
			command.Stderr = &stderr
			if err := command.Run(); err != nil {
				t.Fatalf("git %v: %s", args, stderr.String())
			}
		}
		git("init", "-b", "main")
		git("config", "core.autocrlf", "false")
		git("config", "user.name", "Fixture")
		git("config", "user.email", "fixture@example.test")
		requireNoError(t, os.WriteFile(filepath.Join(checkout, "tracked.txt"), []byte("base line\n"), 0o666))
		git("add", "tracked.txt")
		git("commit", "-m", "initial base")
		requireNoError(t, checkpoint.RestoreRepositories(verified.ArchivePath, workspace, checkpoint.SystemGit{}))
		feature, err := os.ReadFile(filepath.Join(checkout, "feature.txt"))
		requireNoError(t, err)
		if string(feature) != "committed legacy feature\n" {
			t.Fatalf("feature.txt = %q", feature)
		}
		if len(selected.Failures) != 1 {
			t.Fatalf("failures = %v", selected.Failures.text())
		}
		if !strings.Contains(selected.Failures.text(), "mirror") {
			t.Fatalf("failure = %q", selected.Failures.text())
		}
	}
	// Older records can have no configured bundle; the archive names its primary checkout.
	emptyConfig := core.DefaultConfig()
	legacy, err := selectRestoreSource(&session, &emptyConfig, restoreScopeFullRestore, nil)
	requireNoError(t, err)
	requireLegacyArchiveSource(t, legacy)
	if len(legacy.MissingRepositories) != 0 {
		t.Fatalf("missing = %v", legacy.MissingRepositories)
	}

	plainRepo := NetworkCheckpointRepository(session.ID)
	plainRepo.Metadata.PlainDirectory = true
	plainRepo.Metadata.RemoteWorkspace = false
	plainRepo.Metadata.Origin = ""
	plainRepo.Metadata.PushURLs = nil
	plainRepo.Metadata.BaseCommit = ""
	plainRepo.Metadata.HeadCommit = ""
	plainRepo.Metadata.Branch = nil
	input := CheckpointArchiveInput(session.ID, 7, []checkpoint.RepositorySnapshot{plainRepo}, nil)
	plainArchive := WriteCheckpointArchiveInput(t.TempDir(), session.ID, input)
	plainSession := session
	plainSession.Checkpoint = &plainArchive
	plain, err := selectRestoreSource(&plainSession, &emptyConfig, restoreScopeFullRestore, nil)
	requireNoError(t, err)
	requireLegacyArchiveSource(t, plain)
	if len(plain.MissingRepositories) != 0 {
		t.Fatalf("missing = %v", plain.MissingRepositories)
	}

	// A newer, verifying mirror with no Git parts is partial; prefer the complete archive.
	manifest.Files = nil
	publishTestGeneration(t, session.ID, 5, "partial", mustMarshalManifest(t, &manifest))
	preferred, err := selectRestoreSource(&session, &config, restoreScopeFullRestore, nil)
	requireNoError(t, err)
	requireLegacyArchiveSource(t, preferred)
	if len(preferred.MissingRepositories) != 0 {
		t.Fatalf("missing = %v", preferred.MissingRepositories)
	}
	t.Run("invalid mirror checkout falls back to archive", func(t *testing.T) {
		complete := manifest
		complete.Git = core.GitCaptureCaptured{}
		complete.PrimaryRepository = ctlStr("project")
		complete.Files = invalidCheckoutMirrorFiles(t, session.ID)
		publishTestGeneration(t, session.ID, 6, "invalid-checkout", mustMarshalManifest(t, &complete))
		selected, err := selectRestoreSource(&session, &config, restoreScopeFullRestore, nil)
		requireNoError(t, err)
		requireLegacyArchiveSource(t, selected)
	})

	primary := config.Bundles[session.BundleID].Repositories[0]
	secondRepository := primary
	secondRepository.ID = "second"
	secondRepository.Destination = "second"
	bundle := config.Bundles[session.BundleID]
	bundle.Repositories = append(slices.Clone(bundle.Repositories), secondRepository)
	config.Bundles[session.BundleID] = bundle
	t.Run("export prefers partial archive with primary", func(t *testing.T) {
		secondary := manifest
		secondary.Git = core.GitCaptureCaptured{}
		secondary.PrimaryRepository = ctlStr("project")
		secondary.RepositoriesCovered = []string{"second"}
		secondary.Files = MirrorGitParts(session.ID, secondary.RepositoriesCovered)
		publishTestGeneration(t, session.ID, 7, "secondary-only", mustMarshalManifest(t, &secondary))

		record := session
		record.State = core.SessionStateLost
		state := core.NewStateState()
		state.Sessions.Insert(record.ID, record)
		state.EnvironmentOwners.Insert(record.ID, record.ID)
		controller := &Controller{Config: config, State: state}
		guard, err := core.NewRecoveryGate().ProjectMemorySyncSlot(record.ID).Checkpoint(t.Context())
		requireNoError(t, err)
		defer guard.Release()
		source, err := controller.CheckpointForExport(t.Context(), &record, guard)
		requireNoError(t, err)
		stored, ok := source.(ExportSourceStoredCopy)
		if !ok {
			t.Fatalf("export selected %T", source)
		}
		if stored.Checkpoint.Archive != nil {
			defer stored.Checkpoint.Archive.Close()
		}
		if got := stored.Checkpoint.Record.Checkpoint; got == nil || got.Sha256 != archive.Sha256 {
			t.Fatalf("export selected %+v, want archive containing project", got)
		}
	})

	// Put an undecodable candidate back so the diagnostic names both sources.
	publishTestGeneration(t, session.ID, 8, "bad-again", "{")

	requireNoError(t, os.WriteFile(archive.ArchivePath, []byte("corrupt"), 0o666))
	failed, err := selectRestoreSource(&session, &config, restoreScopeFullRestore, nil)
	requireNoError(t, err)
	requireVerificationRefusal(t, failed)
	detail := failed.Failures.text()
	if !strings.Contains(detail, "archive "+archive.ArchivePath) || !strings.Contains(detail, "mirror bad-again") {
		t.Fatalf("%s", detail)
	}

	session.Checkpoint = nil
	manifest.Files = MirrorGitParts(session.ID, []string{"project"})
	manifest.RepositoriesCovered = []string{"project", "second"}
	manifest.Git = core.GitCaptureCaptured{}
	publishTestGeneration(t, session.ID, 9, "partial", mustMarshalManifest(t, &manifest))
	selected, err := selectRestoreSource(&session, &config, restoreScopeFullRestore, nil)
	requireNoError(t, err)
	requireMirrorSource(t, selected)
	if !slices.Equal(selected.MissingRepositories, []string{"second"}) {
		t.Fatalf("missing = %v", selected.MissingRepositories)
	}
	state := core.NewStateState()
	state.Sessions.Insert(session.ID, session)
	state.EnvironmentOwners.Insert(session.ID, session.ID)
	controller := &Controller{Config: config, State: state}
	{
		_, templates, err := controller.mirrorRepositoryTemplates(&session, selected.Mirror.Manifest(), selected.MissingRepositories)
		requireNoError(t, err)
		var ids []string
		for _, template := range templates {
			ids = append(ids, template.ID)
		}
		if !slices.Equal(ids, []string{"project"}) {
			t.Fatalf("template ids = %v", ids)
		}
	}
	notice, ok := mirrorMissingRepositoriesNotice(selected.MissingRepositories)
	if !ok || notice.English() != "The mirror did not restore these repositories: second." {
		t.Fatalf("notice = %q, %v", notice, ok)
	}
	sources := map[string]core.NetworkGitSource{}
	for _, id := range []string{"project", "second"} {
		sources[id] = core.NetworkGitSource{FetchURL: "https://example.com/" + id + ".git", PushURLs: []string{}}
	}
	session.Project = &core.ProjectBundleSnapshot{
		Bundle:           config.Bundles[session.BundleID],
		Identities:       map[string]core.RepositoryIdentity{},
		NetworkSources:   sources,
		PlainDirectories: nil,
	}
	manifest.HistoryOnly = true
	{
		_, templates, err := controller.mirrorRepositoryTemplates(&session, &manifest, []string{})
		requireNoError(t, err)
		if len(templates) != 2 {
			t.Fatalf("templates = %d", len(templates))
		}
		for _, template := range templates {
			if !template.ReviewRefsMetadataOnly {
				t.Fatalf("template %s is not metadata only", template.ID)
			}
			if template.Origin != "https://example.com/"+template.ID+".git" {
				t.Fatalf("origin = %s", template.Origin)
			}
		}
	}
	session.Project = nil
	config.Bundles = map[string]core.ProjectBundle{}
	unknown, err := selectRestoreSource(&session, &config, restoreScopeFullRestore, nil)
	requireNoError(t, err)
	requireMirrorSource(t, unknown)
	if len(unknown.MissingRepositories) != 0 {
		t.Fatalf("missing = %v", unknown.MissingRepositories)
	}
}

func TestInPlaceSubagentPromptRosterUsesLatestChildState(t *testing.T) {
	skipLocalBareOnWindows(t)
	const child = "MJ_IN_PLACE_ROSTER_FRESHNESS_TEST_CHILD"
	if _, inChild := os.LookupEnv(child); !inChild {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName("controller::resume::tests", t.Name())).
			Env(child, "1").
			IsolatedStore(t.TempDir()))
		return
	}
	installIsolatedWriter(t)
	skipWhenUnported(t, func() {
		parentID := "0123456789abcdef0123456789abcdef"
		parent := store.CheckpointTestSession(parentID)
		parent.Subagents = &core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir, Orchestrators: false}
		requireNoError(t, store.SaveSession(&parent))
		childDirectory := t.TempDir()
		childRecord := parent
		childRecord.ID = "fresh-child"
		childRecord.State = core.SessionStateRunning
		childRecord.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(childDirectory, childRecord.ID)}
		relation := core.SubagentRecord{
			TaskType:         nil,
			SpawnWorktree:    nil,
			Kind:             core.SubagentKindWorker,
			ReviewerLaunch:   nil,
			ChildSessionID:   childRecord.ID,
			ParentSessionID:  parentID,
			TaskName:         "inspect current child state",
			ProfileID:        "claude",
			Model:            nil,
			Effort:           nil,
			WorkingDirectory: "",
			InitialPrompt:    "inspect current child state",
			RequestKey:       "fresh-child-request",
			CreatedAt:        "2026-10-05T00:00:00Z",
			NoticedTurn:      nil,
			ReportedFinish:   nil,
		}
		requireNoError(t, store.SaveSubagentSession(&childRecord, &relation))

		prompt, notice, err := loadInPlaceSubagentPromptData(parentID)
		requireNoError(t, err)
		if prompt == nil || !strings.Contains(*prompt, "fresh-child; running") {
			t.Fatalf("prompt = %v", prompt)
		}
		if notice == nil || !strings.Contains(notice.English(), "kept 1 sub-agent attached") {
			t.Fatalf("notice = %v", notice)
		}

		childRecord.State = core.SessionStateParked
		requireNoError(t, store.SaveSession(&childRecord))
		prompt, notice, err = loadInPlaceSubagentPromptData(parentID)
		requireNoError(t, err)
		if prompt == nil || !strings.Contains(*prompt, "fresh-child; parked") {
			t.Fatalf("prompt = %v", prompt)
		}
		if notice == nil || !strings.Contains(notice.English(), "kept 1 sub-agent attached") {
			t.Fatalf("notice = %v", notice)
		}
	})
}

// resumeMissingCheckoutExecutor answers the probes a repair of a session whose
// checkout is gone makes (Rust: `MissingCheckout`).
func resumeMissingCheckoutExecutor() *ctlTestExecutor {
	return &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		var stdout string
		switch command.Purpose {
		case "probe retained target before Restart":
			stdout = ""
		case "probe Mjolnir worker daemon liveness":
			stdout = "alive"
		case "probe retained environment directory":
			stdout = "absent"
		case "probe Mjolnir worker root":
			stdout = "recoverable"
		default:
			return core.CommandOutput{}, &unexpectedRepairCommand{purpose: command.Purpose}
		}
		return core.CommandOutput{Status: 0, Stdout: []byte(stdout), Stderr: []byte{}}, nil
	}}
}

type unexpectedRepairCommand struct{ purpose string }

func (e *unexpectedRepairCommand) Error() string {
	return "unexpected repair command: " + e.purpose
}

func TestResumeMissingCheckoutWithoutUsableRecoveryCopy(t *testing.T) {
	if !preflightIsolatedRestoreSource(t) {
		return
	}
	installIsolatedWriter(t)
	history := mustMarshalManifest(t, &checkpoint.Manifest{HistoryOnly: true, Git: core.GitCaptureBorrowed{}})
	const restore = "resume --session "
	const lost = "This session's checkout is missing and no recovery copy holds its files, so Resume cannot restore it. Its conversation is still readable; start a new session to continue its work."
	for i, tc := range []struct {
		name, manifest          string
		missingArchive, managed bool
		want                    string
	}{
		{name: "attached no copy", want: restore},
		{name: "attached history only", manifest: history, want: restore},
		{name: "managed no copy", managed: true, want: lost},
		{name: "managed history only", manifest: history, managed: true, want: lost},
		{name: "invalid mirror", manifest: "{"},
		{name: "history and missing archive", manifest: history, missingArchive: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := strings.Repeat(string("123456"[i]), 32)
			session := store.CheckpointTestSession(id)
			session.State = core.SessionStateError
			session.TargetTemplateID = "ssh-bare"
			session.Target = core.TargetLocatorSshBare{Host: "builder", Workspace: "/workers/" + id}
			missingCheckout := "/missing-checkout"
			if !tc.managed {
				session.ProjectDirectory = &missingCheckout
			}
			session.Checkpoint = nil
			if tc.missingArchive {
				session.Checkpoint = &core.CheckpointMetadata{
					Sha256:      strings.Repeat("b", 64),
					CreatedAt:   "2000-01-01T00:00:00Z",
					ArchivePath: filepath.Join(t.TempDir(), "missing"),
				}
			}
			config := ResumeCompatibilityConfig()
			config.Bundles[session.BundleID] = store.LocalBundle(missingCheckout)
			controller := preflightController(config, session)
			requireNoError(t, store.SaveState(&controller.State))
			if tc.manifest != "" {
				publishTestGeneration(t, id, 1, "private-mirror", tc.manifest)
			}
			// Resume preflight and Resume refuse alike, except that a preflight
			// offers another directory only where one can be launched in.
			check := func(what string, err error) {
				t.Helper()
				refusal, ok := core.RefusalOf(err)
				if !ok || refusal.IsFinal() != tc.managed || refusal.Kind() != core.RefusalKindPrecondition {
					t.Fatalf("%s: want precondition (final=%t), got %T: %v", what, tc.managed, err, err)
				}
				if tc.want == restore {
					command := core.MjCommand(restore + id + " --project-directory <path>")
					if !strings.Contains(refusal.Message(), command) {
						t.Fatalf("%s: want %q, got %v", what, command, err)
					}
				} else if tc.want != "" {
					if refusal.Message() != tc.want {
						t.Fatalf("%s: want %q, got %v", what, tc.want, err)
					}
				} else if refusal.Words().IsZero() || strings.Contains(err.Error(), "private-mirror") {
					t.Fatalf("%s: want localized verification refusal without mirror details, got %v", what, err)
				}
			}
			preflight, err := controller.PreflightResumeRepositorySources(context.Background(), id, nil, session.TargetTemplateID, resumeMissingCheckoutExecutor())
			switch {
			case tc.name == "attached no copy":
				// Resume asks for another directory; so does its preflight.
				missing, ok := preflight.(core.ResumeRepositorySourcePreflightMissingDirectory)
				if err != nil || !ok || missing.OriginalDirectory != missingCheckout || missing.TargetID != session.TargetTemplateID {
					t.Fatalf("preflight: want a request for another directory than %q, got %#v: %v", missingCheckout, preflight, err)
				}
			case tc.want == restore:
				// This fixture's mirror cannot supply native history, which a
				// launch in another directory needs, so choosing one would fail
				// with the verification refusal. Preflight gives it up front.
				refusal, ok := core.RefusalOf(err)
				if !ok || refusal.Words().IsZero() || strings.Contains(err.Error(), "private-mirror") {
					t.Fatalf("preflight: want the localized verification refusal without mirror details, got %#v: %v", preflight, err)
				}
			default:
				check("preflight", err)
			}
			var accepted atomic.Bool
			err = store.WorkerTestScopeAsync(context.Background(), id, func(ctx context.Context) error {
				_, err := controller.ResumeSessionControlledWithRepositoryPreflightAndAdmission(
					ctx, id, session.LastProfile, session.TargetTemplateID,
					store.SessionResumeOptions{}, nil, resumeMissingCheckoutExecutor(),
					func() { accepted.Store(true) },
				)
				return err
			})
			if accepted.Load() != tc.managed {
				t.Fatalf("Resume accepted=%t, managed=%t: %v", accepted.Load(), tc.managed, err)
			}
			check("resume", err)
		})
	}
}

// A missing attached checkout must offer a new directory before accepting
// repair, whether the saved copy contains Git files or just history.
func TestResumeOfALostAttachedCheckoutAnswersWhatToRestore(t *testing.T) {
	if !preflightIsolatedRestoreSource(t) {
		return
	}
	installIsolatedWriter(t)
	for i, tc := range []struct {
		name  string
		plain bool
	}{
		{"plain directory", true},
		{"Git checkout", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := strings.Repeat(string("56"[i]), 32)
			directory := plainDirectories(t)["folder"]
			session := store.CheckpointTestSession(id)
			session.State = core.SessionStateError
			session.TargetTemplateID = "ssh-bare"
			session.Target = core.TargetLocatorSshBare{Host: "builder", Workspace: "/workers/" + id}
			session.ProjectDirectory = &directory
			session.Checkpoint = nil
			repositories := []string{"project"}
			if tc.plain {
				project := acceptPlainDirectory(t, "folder", directory)
				session.Project = &project
				repositories = nil
			}
			config := ResumeCompatibilityConfig()
			config.Bundles[session.BundleID] = store.LocalBundle(directory)
			controller := preflightController(config, session)
			requireNoError(t, store.SaveState(&controller.State))
			publishTestGeneration(t, id, 1, "one", mustMarshalManifest(t, &checkpoint.Manifest{
				Files:               MirrorGitParts(id, repositories),
				RepositoriesCovered: repositories,
				Trigger:             "test",
				Git:                 core.GitCaptureCaptured{},
				RetainedCheckouts:   map[string]string{},
				GitOrdinals:         map[string]uint64{},
				GitNotices:          []string{},
			}))
			var accepted atomic.Bool
			err := store.WorkerTestScopeAsync(context.Background(), id, func(ctx context.Context) error {
				_, err := controller.ResumeSessionControlledWithRepositoryPreflightAndAdmission(
					ctx, id, session.LastProfile, session.TargetTemplateID,
					store.SessionResumeOptions{}, nil, resumeMissingCheckoutExecutor(),
					func() { accepted.Store(true) },
				)
				return err
			})
			if accepted.Load() {
				t.Fatal("accepted before a replacement directory was supplied")
			}
			refusal, ok := core.RefusalOf(err)
			command := core.MjCommand("resume --session " + id + " --project-directory <path>")
			if !ok || refusal.IsFinal() || refusal.Kind() != core.RefusalKindPrecondition || !strings.Contains(refusal.Message(), command) {
				t.Fatalf("want a retryable refusal with %q, got %T: %v", command, err, err)
			}
			if french := refusal.Words().In(l10n.For("fr")); !strings.Contains(french, command) || french == refusal.Message() {
				t.Fatalf("French: %q", french)
			}
		})
	}
}

func TestResumeMissingCheckoutRejectsANewMirrorAfterPreflight(t *testing.T) {
	if !preflightIsolatedRestoreSource(t) {
		return
	}
	installIsolatedWriter(t)
	skipWhenUnported(t, func() {
		id := "0123456789abcdef0123456789abcdef"
		session := store.CheckpointTestSession(id)
		session.State = core.SessionStateError
		// A bare SSH placement keeps its checkout as a local bare one does, and
		// stays resumable on a Windows host.
		session.TargetTemplateID = "ssh-bare"
		session.Target = core.TargetLocatorSshBare{Host: "example.test", Workspace: "/workers/" + id}
		missingCheckout := "/missing-checkout"
		session.ProjectDirectory = &missingCheckout
		config := ResumeCompatibilityConfig()
		config.Bundles[session.BundleID] = store.LocalBundle("/missing-checkout")
		state := core.NewStateState()
		state.EnvironmentOwners.Insert(id, id)
		state.Sessions.Insert(id, session)
		controller := &Controller{Config: config, State: state}
		requireNoError(t, store.SaveState(&controller.State))
		manifest := checkpoint.Manifest{
			Files:               MirrorGitParts(id, []string{"project"}),
			RepositoriesCovered: []string{"project"},
			PrimaryRepository:   nil,
			WorkerFieldsOrdinal: 0,
			Trigger:             "test",
			Git:                 core.GitCaptureBorrowed{},
			GitOrdinal:          nil,
			GitOrdinals:         map[string]uint64{},
			RetainedCheckouts:   map[string]string{},
			GitCaptureTimes:     nil,
			HistoryOnly:         false,
			GitNotices:          []string{},
		}
		encoded := mustMarshalManifest(t, &manifest)
		publishTestGeneration(t, id, 1, "one", encoded)
		first, err := selectRestoreSource(&session, &controller.Config, restoreScopeGitOnly, nil)
		requireNoError(t, err)
		receipt := core.ResumeRepositorySourceReceipt{
			SessionID:        id,
			BundleID:         session.BundleID,
			CheckpointSha256: restoreSourceIdReceiptKey(resumeRestoreSourceId(first.Source)),
			Repositories:     []core.ProjectRepository{},
		}
		publishTestGeneration(t, id, 2, "two", encoded)
		second, err := selectRestoreSource(&session, &controller.Config, restoreScopeGitOnly, nil)
		requireNoError(t, err)
		if restoreSourceIdReceiptKey(resumeRestoreSourceId(second.Source)) == receipt.CheckpointSha256 {
			t.Fatal("a new generation kept the receipt key")
		}
		var accepted atomic.Bool
		err = store.WorkerTestScopeAsync(context.Background(), id, func(ctx context.Context) error {
			_, err := controller.ResumeSessionControlledWithRepositoryPreflightAndAdmission(
				ctx,
				id,
				session.LastProfile,
				session.TargetTemplateID,
				store.SessionResumeOptions{},
				&receipt,
				resumeMissingCheckoutExecutor(),
				func() { accepted.Store(true) },
			)
			return err
		})
		if err == nil {
			t.Fatal("a resume with a stale receipt succeeded")
		}
		if !strings.Contains(alternateErrorText(err), "the session's checkpoint changed; run Resume again") {
			t.Fatalf("%s", alternateErrorText(err))
		}
		if accepted.Load() {
			t.Fatal("the resume was accepted")
		}
	})
}

func TestFullRestorePrefersWorkspaceOverUnsealedHistoryOnly(t *testing.T) {
	if !preflightIsolatedRestoreSource(t) {
		return
	}
	writer := store.InstallIsolatedTestWriter()
	t.Cleanup(func() { requireNoError(t, writer.Shutdown()) })
	session := store.CheckpointTestSession(preflightSessionID)
	config := core.DefaultConfig()
	config.Bundles[session.BundleID] = store.LocalBundle("/project")
	archive := WriteNetworkCheckpointArchive(t.TempDir(), session.ID, 0)
	archive.CreatedAt = "2000-01-01T00:00:00Z"
	session.Checkpoint = &archive
	requireNoError(t, store.SaveSession(&session))
	generation := int64(1)
	publishTestGeneration(t, session.ID, generation, "history", mustMarshalManifest(t, &checkpoint.Manifest{
		Files:       MirrorGitParts(session.ID, nil),
		Trigger:     "test",
		Git:         core.GitCaptureCaptured{},
		HistoryOnly: true,
	}))

	selectSource := func(scope restoreScope, exact *int64) restoreSelection {
		t.Helper()
		selected, err := selectRestoreSource(&session, &config, scope, exact)
		requireNoError(t, err)
		if len(selected.Failures) != 0 {
			t.Fatalf("verification failures: %v", selected.Failures)
		}
		return selected
	}
	requireLegacyArchiveSource(t, selectSource(restoreScopeFullRestore, nil))
	requireMirrorSource(t, selectSource(restoreScopeNativeHistory, nil))
	requireMirrorSource(t, selectSource(restoreScopeFullRestore, &generation))

	sealed, err := store.DatabaseWriterExecute(writer.Writer(), "seal test mirror", func(conn *store.Connection) (bool, error) {
		return store.SealPublishedGeneration(conn, session.ID, generation)
	})
	requireNoError(t, err)
	if !sealed {
		t.Fatal("mirror was not sealed")
	}
	requireMirrorSource(t, selectSource(restoreScopeFullRestore, nil))
}

func mirrorConversationFile(t *testing.T, id string) checkpoint.ManifestFile {
	t.Helper()
	root := core.CurrentDataLayout().SessionMirrorBuildDir(id, "")
	data := []byte("latest conversation\n")
	requireNoError(t, os.WriteFile(filepath.Join(root, "log"), data, 0o600))
	return wholeFileManifestEntry("native/sessions/native-session.jsonl", "log", data)
}

func publishDamagedConversationMirror(t *testing.T, id string, generation int64, nativeID string) {
	t.Helper()
	files := MirrorGitParts(id, []string{"project"})
	root := core.CurrentDataLayout().SessionMirrorBuildDir(id, "")
	data, err := core.SerdeJSON(core.SyncWorkerFields{NativeUseEvidence: &core.NativeSessionUseEvidence{
		Version: 1, NativeSessionID: nativeID, Usage: core.NativeSessionUseUnknown,
	}})
	requireNoError(t, err)
	requireNoError(t, os.WriteFile(filepath.Join(root, "other-fields"), data, 0o600))
	fields := slices.IndexFunc(files, func(f checkpoint.ManifestFile) bool { return f.Path == "fields.json" })
	files[fields] = wholeFileManifestEntry("fields.json", "other-fields", data)
	log := mirrorConversationFile(t, id)
	log.Path = "native/sessions/" + nativeID + ".jsonl"
	preflightPublishManifest(t, id, generation, "other-thread", &checkpoint.Manifest{
		Files: append(files, log), Trigger: "test", Git: core.GitCaptureCaptured{},
	})
	requireNoError(t, os.Remove(filepath.Join(root, files[0].Storage)))
}

func verifiedNativeHistory(t *testing.T, session *core.SessionRecord, config *core.Config) restoreSelection {
	t.Helper()
	selected, err := selectRestoreSource(session, config, restoreScopeNativeHistory, nil)
	requireNoError(t, err)
	if len(selected.Failures) != 0 {
		t.Fatalf("native verification failed: %v", selected.Failures)
	}
	return selected
}

func TestNativeHistoryPrefersFreshMirrorWithoutUsableGit(t *testing.T) {
	if !preflightIsolatedRestoreSource(t) {
		return
	}
	installIsolatedWriter(t)
	session := store.CheckpointTestSession(preflightSessionID)
	config := core.DefaultConfig()
	config.Bundles[session.BundleID] = store.LocalBundle("/project")
	archive := writeCheckpointArchive(t.TempDir(), session.ID, 0, []checkpoint.RepositorySnapshot{NetworkCheckpointRepository(session.ID)}, []core.NativeArtifact{{
		RelativePath: "sessions/native-session.jsonl", Data: core.NativeArtifactDataBytes([]byte("older conversation\n")), Mode: 0o600,
	}})
	archive.CreatedAt = "2000-01-01T00:00:00Z"
	session.Checkpoint = &archive
	requireNoError(t, store.SaveSession(&session))
	controller := preflightController(config, session)
	root := core.CurrentDataLayout().SessionMirrorBuildDir(session.ID, "")
	files := MirrorGitParts(session.ID, nil)
	conversation := mirrorConversationFile(t, session.ID)
	publish := func(generation int64, build string, files []checkpoint.ManifestFile) {
		t.Helper()
		manifest := checkpoint.Manifest{
			Files:   files,
			Trigger: "test",
			Git:     core.GitCaptureCaptured{},
		}
		publishTestGeneration(t, session.ID, generation, build, mustMarshalManifest(t, &manifest))
	}
	checkRepair := func(t *testing.T) {
		t.Helper()
		selected, err := selectRestoreSource(&session, &config, restoreScopeNativeHistory, nil)
		requireNoError(t, err)
		mirror := requireMirrorSource(t, selected)
		transient, _, err := controller.openMirrorRepairArchive(&session, &mirror, false, &selected)
		requireNoError(t, err)
		defer func() { requireNoError(t, transient.Close()) }()
		repaired, err := checkpoint.ReadArchiveVerified(transient.Path)
		requireNoError(t, err)
		if got := repaired.Payloads[conversation.Path]; string(got) != "latest conversation\n" {
			t.Fatalf("repaired native log = %q", got)
		}
	}

	publish(1, "fields", files)
	t.Run("fields alone cannot replace recorded history", func(t *testing.T) {
		record := session
		selected, err := selectRestoreSource(&record, &config, restoreScopeNativeHistory, nil)
		requireNoError(t, err)
		requireLegacyArchiveSource(t, selected)
		record.NativeSessionID = nil
		selected, err = selectRestoreSource(&record, &config, restoreScopeNativeHistory, nil)
		requireNoError(t, err)
		requireMirrorSource(t, selected)
	})

	publish(2, "partial", append(files, conversation))
	t.Run("missing repository", func(t *testing.T) {
		full, err := selectRestoreSource(&session, &config, restoreScopeFullRestore, nil)
		requireNoError(t, err)
		requireLegacyArchiveSource(t, full)
		if len(full.Failures) != 0 {
			t.Fatalf("partial mirror failed verification: %v", full.Failures)
		}
		checkRepair(t)
	})

	files = MirrorGitParts(session.ID, []string{"project"})
	publish(3, "damaged", append(files, conversation))
	requireNoError(t, os.Remove(filepath.Join(root, files[0].Storage)))
	t.Run("missing Git blob", func(t *testing.T) {
		for _, scope := range []restoreScope{restoreScopeFullRestore, restoreScopeGitOnly, restoreScopeExport} {
			selected, err := selectRestoreSource(&session, &config, scope, nil)
			requireNoError(t, err)
			requireLegacyArchiveSource(t, selected)
			if len(selected.Failures) == 0 {
				t.Fatalf("scope %d did not reject the damaged mirror", scope)
			}
		}
		checkRepair(t)
	})

	t.Run("newer archive without Git and exact tie", func(t *testing.T) {
		history := WriteCheckpointArchiveWithNativeState(t.TempDir(), session.ID, 0)
		history.CreatedAt = "9999-01-01T00:00:00Z"
		record := session
		record.Checkpoint = &history
		selected, err := selectRestoreSource(&record, &config, restoreScopeNativeHistory, nil)
		requireNoError(t, err)
		requireLegacyArchiveSource(t, selected)
		generation, err := store.LoadPublishedGeneration(session.ID)
		requireNoError(t, err)
		history.CreatedAt = generation.PublishedAt
		selected, err = selectRestoreSource(&record, &config, restoreScopeNativeHistory, nil)
		requireNoError(t, err)
		requireMirrorSource(t, selected)
	})

	t.Run("unknown capture harness", func(t *testing.T) {
		db, err := store.OpenConnection(store.DatabasePath())
		requireNoError(t, err)
		_, err = db.Exec("UPDATE session_mirror_captures SET harness_kind = 'unknown' WHERE session_id = ?1", session.ID)
		requireNoError(t, db.Close())
		requireNoError(t, err)
		requireLegacyArchiveSource(t, verifiedNativeHistory(t, &session, &config))
	})

	publishDamagedConversationMirror(t, session.ID, 4, "other-thread")
	t.Run("newest conversation wins even when the handoff ID differs", func(t *testing.T) {
		record := session
		record.NativeSessionID = ctlStr("native-session")
		requireMirrorSource(t, verifiedNativeHistory(t, &record, &config))

		record.NativeSessionID = ctlStr("other-thread")
		future := archive
		future.CreatedAt = "9999-01-01T00:00:00Z"
		record.Checkpoint = &future
		requireLegacyArchiveSource(t, verifiedNativeHistory(t, &record, &config))
	})

	// Legacy Restart rebuilds a full archive after recreating the container.
	// With neither Git nor a usable archive, it must stop before recreation.
	requireNoError(t, os.Remove(archive.ArchivePath))
	err := controller.RecoverRemovedRestartContainer(t.Context(), session.ID, missingContainerExecutor())
	if err == nil || !strings.Contains(err.Error(), "No recovery copy could be verified") {
		t.Fatalf("legacy Restart accepted a native-only copy: %v", err)
	}
}
