// Port of the tests of mj-controller/src/controller/resume/repair.rs.

package controller

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

// Rust: a manifest file with no recorded hashes beyond the ones given.
func repairManifestFile(path string, syncType core.SyncType, storage string, length uint64, sha *string, chunkHashes []string) checkpoint.ManifestFile {
	return checkpoint.ManifestFile{
		Path:        path,
		SyncType:    syncType,
		Inode:       nil,
		Storage:     storage,
		Len:         length,
		Sha256:      sha,
		ChunkHashes: chunkHashes,
		TailSha256:  nil,
		PageSize:    nil,
		PageHashes:  []string{},
		Patches:     []checkpoint.SqlitePatch{},
	}
}

func repairSha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return core.LowerHex(sum[:])
}

// Rust: the `git` closure of `mirror_restore_checkout_retry_preserves_parent_state`.
func repairGit(t *testing.T, directory string, args ...string) string {
	t.Helper()
	// With Git 2.56 a commit can return while its background maintenance still
	// holds objects/maintenance.lock, which a listing of the checkout would see.
	command := exec.Command("git", append([]string{"-c", "maintenance.auto=false"}, args...)...)
	command.Dir = directory
	var stdout, stderr bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = &stderr
	if err := command.Run(); err != nil {
		t.Fatalf("git %v: %v: %s", args, err, stderr.String())
	}
	return strings.TrimSpace(stdout.String())
}

// Hard-won: retained-container recovery submitted a receipt path as a relay command ID.
func TestMirrorRestoreRetainedContainerNoticeIdIsValidAndStable(t *testing.T) {
	source := restoreSourceIdMirror{
		buildDir:       "/session-mirrors/" + strings.Repeat("a", 200) + "/generation",
		manifestSHA256: strings.Repeat("b", 64),
	}
	for _, prefix := range []string{"resume-parent-recovery", "resume-checkout-recovery"} {
		id := recoveryNoticeID(prefix, source)
		if !core.ValidCommandID(id) {
			t.Fatalf("notice ID %q is not a valid command ID", id)
		}
		if again := recoveryNoticeID(prefix, source); id != again {
			t.Fatalf("notice ID changed between calls: %q then %q", id, again)
		}
		changed := source
		changed.manifestSHA256 = strings.Repeat("c", 64)
		if id == recoveryNoticeID(prefix, changed) {
			t.Fatalf("notice ID %q is the same for a different manifest", id)
		}
	}
}

func TestMirrorRestoreCheckoutRetryPreservesParentState(t *testing.T) {
	const child = "MJ_MIRROR_CHECKOUT_RETRY_CHILD"
	if _, inChild := os.LookupEnv(child); !inChild {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName("controller::resume::repair::mirror_tests", t.Name())).
			Env(child, "1").
			IsolatedStore(t.TempDir()))
		return
	}
	installIsolatedWriter(t)
	temp := t.TempDir()
	origin := filepath.Join(temp, "origin.git")
	repairGit(t, temp, "init", "--bare", origin)
	repairGit(t, temp, "clone", "-c", "core.autocrlf=false", origin, "source")
	source := filepath.Join(temp, "source")
	repairGit(t, source, "config", "user.email", "test@example.com")
	repairGit(t, source, "config", "user.name", "Test")
	requireNoError(t, os.WriteFile(filepath.Join(source, "tracked"), []byte("base\n"), 0o666))
	repairGit(t, source, "add", "tracked")
	repairGit(t, source, "commit", "-m", "base")
	repairGit(t, source, "push", "origin", "HEAD")
	requireNoError(t, os.WriteFile(filepath.Join(source, "tracked"), []byte("commit\n"), 0o666))
	repairGit(t, source, "commit", "-am", "unpushed")
	head := repairGit(t, source, "rev-parse", "HEAD")
	requireNoError(t, os.WriteFile(filepath.Join(source, "tracked"), []byte("edited\n"), 0o666))
	session := store.CheckpointTestSession("mirror-checkout-retry")
	requireNoError(t, store.SaveSession(&session))
	projection := core.MaterializedSessionEmpty(session.ID)
	title := "retained projection"
	projection.SessionTitle = &title
	requireNoError(t, store.SaveMaterializedSession(&projection))
	config := core.DefaultConfig()
	config.Bundles[session.BundleID] = store.LocalBundle(origin)
	state := core.NewStateState()
	state.EnvironmentOwners.Insert(session.ID, session.ID)
	state.Sessions.Insert(session.ID, session)
	controller := &Controller{Config: config, State: state}
	root := core.CurrentDataLayout().SessionMirrorBuildDir(session.ID, "")
	requireNoError(t, os.MkdirAll(root, 0o777))
	snapshot, err := checkpoint.CaptureLiveWorkspaceSnapshot(checkpoint.SystemGit{}, source, filepath.Join(root, "pack"), nil, nil)
	requireNoError(t, err)
	if snapshot.Pack != nil {
		packBytes, err := os.ReadFile(*snapshot.Pack)
		requireNoError(t, err)
		requireNoError(t, os.WriteFile(filepath.Join(root, "pack"), packBytes, 0o666))
	}
	snapshot.Metadata.OriginURL = ctlStr("https://example.com/repo.git")
	metadataBytes, err := core.SerdeJSON(snapshot.Metadata)
	requireNoError(t, err)
	requireNoError(t, os.WriteFile(filepath.Join(root, "metadata"), metadataBytes, 0o666))
	requireNoError(t, os.WriteFile(filepath.Join(root, "checkout"), []byte(`{"checkout_subdirectory":null}`), 0o666))
	var files []checkpoint.ManifestFile
	for _, part := range []struct{ path, storage string }{
		{"git/metadata.json", "metadata"},
		{"git/checkout.json", "checkout"},
		{"git/pack", "pack"},
	} {
		bytes, err := os.ReadFile(filepath.Join(root, part.storage))
		requireNoError(t, err)
		files = append(files, repairManifestFile(part.path, core.SyncTypeWholeFile, part.storage, uint64(len(bytes)), ctlStr(repairSha256Hex(bytes)), []string{}))
	}
	files = append(files, repairManifestFile("native/corrupt", core.SyncTypeWholeFile, "missing-native", 1, nil, []string{}))
	manifest := checkpoint.Manifest{
		Files:               files,
		RepositoriesCovered: []string{"project"},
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
	publishTestGeneration(t, session.ID, 1, "build", mustMarshalManifest(t, &manifest))
	published, err := store.LoadPublishedGeneration(session.ID)
	requireNoError(t, err)
	if published == nil {
		t.Fatal("the published generation is missing")
	}
	_, digest, err := published.ReadManifest()
	requireNoError(t, err)
	selectedGeneration := newSelectedMirror(published, digest)

	fullRestore, err := selectRestoreSource(&session, &controller.Config, restoreScopeFullRestore, nil)
	requireNoError(t, err)
	if _, err := fullRestore.intoSource(); err == nil {
		t.Fatal("a full restore over corrupt native data was accepted")
	}
	gitSelection, err := selectRestoreSource(&session, &controller.Config, restoreScopeGitOnly, nil)
	requireNoError(t, err)
	gitSource, err := gitSelection.intoSource()
	requireNoError(t, err)
	if _, ok := gitSource.(restoreSourceMirror); !ok {
		t.Fatalf("git-only source = %T, want a mirror", gitSource)
	}
	receipt := restoreSourceIdReceiptKey(resumeRestoreSourceId(restoreSourceMirror{value: selectedGeneration}))
	first, err := controller.mirrorRepairArchiveSelected(t.Context(), &session, &selectedGeneration, true, &gitSelection)
	requireNoError(t, err)
	stale := first.Path
	requireNoError(t, first.Close())
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("the dropped archive %s still exists: %v", stale, err)
	}
	stage := filepath.Join(temp, "stage")
	requireNoError(t, os.Mkdir(stage, 0o777))
	repairGit(t, stage, "clone", "-c", "core.autocrlf=false", origin, "project")
	relay := filepath.Join(temp, "relay")
	requireNoError(t, os.Mkdir(relay, 0o777))
	durable, err := worker.DurableRelayOpen(relay, session.ID, "test")
	requireNoError(t, err)
	_, err = durable.RecordObservation(core.RelayObservationWarning{Message: "retained journal"})
	requireNoError(t, err)
	journalOrdinal := durable.LatestOrdinal()
	journalDigest := durable.LatestDigest()
	durable.Shutdown()
	spec := checkpoint.CheckoutRecoverySpec{
		Version:             1,
		CheckpointSha256:    receipt,
		StagingRoot:         stage,
		StagedCheckout:      filepath.Join(stage, "project"),
		DestinationCheckout: filepath.Join(temp, "restored/project"),
		AdditionalCheckouts: []checkpoint.CheckoutRecoveryPublication{},
		Restore: checkpoint.CheckpointRestoreSpec{
			ArchivePath:           stale,
			WorkspaceRoot:         stage,
			ReportRoot:            nil,
			RelayRoot:             relay,
			HarnessHome:           filepath.Join(temp, "home"),
			RestoreRepositories:   true,
			RestoreNative:         false,
			QueuePolicy:           checkpoint.QueueRestorePolicyRestore,
			PrimaryRepositoryRoot: nil,
		},
	}
	specPath := filepath.Join(temp, "recovery.json")
	writeSpec := func() {
		encoded, err := core.SerdeJSON(spec)
		requireNoError(t, err)
		requireNoError(t, os.WriteFile(specPath, encoded, 0o666))
	}
	writeSpec()
	if err := worker.RestoreCheckoutFromSpecFile(specPath); err == nil {
		t.Fatal("restoring from the dropped archive succeeded")
	}
	// Completion reselects after the staged attempt; corrupt native data
	// must not change the source identity recorded in the receipt.
	retrySelection, err := selectRestoreSource(&session, &controller.Config, restoreScopeGitOnly, nil)
	requireNoError(t, err)
	if got := restoreSourceIdReceiptKey(resumeRestoreSourceId(retrySelection.Source)); got != receipt {
		t.Fatalf("retry receipt = %q, want %q", got, receipt)
	}
	retry, err := controller.mirrorRepairArchiveSelected(t.Context(), &session, &selectedGeneration, true, &retrySelection)
	requireNoError(t, err)
	if stale == retry.Path {
		t.Fatalf("the retry reused the archive path %s", stale)
	}
	if got := restoreSourceIdReceiptKey(resumeRestoreSourceId(restoreSourceMirror{value: selectedGeneration})); got != receipt {
		t.Fatalf("receipt = %q, want %q", got, receipt)
	}
	spec.Restore.ArchivePath = retry.Path
	writeSpec()
	requireNoError(t, worker.RestoreCheckoutFromSpecFile(specPath))
	if got := repairGit(t, spec.DestinationCheckout, "rev-parse", "HEAD"); got != head {
		t.Fatalf("restored HEAD = %s, want %s", got, head)
	}
	tracked, err := os.ReadFile(filepath.Join(spec.DestinationCheckout, "tracked"))
	requireNoError(t, err)
	if string(tracked) != "edited\n" {
		t.Fatalf("restored tracked = %q", tracked)
	}
	reopened, err := worker.DurableRelayOpen(spec.Restore.RelayRoot, session.ID, "test")
	requireNoError(t, err)
	defer reopened.Shutdown()
	if reopened.LatestOrdinal() != journalOrdinal {
		t.Fatalf("journal ordinal = %d, want %d", reopened.LatestOrdinal(), journalOrdinal)
	}
	if reopened.LatestDigest() != journalDigest {
		t.Fatalf("journal digest = %s, want %s", reopened.LatestDigest(), journalDigest)
	}
	retained, err := store.LoadMaterializedSession(session.ID)
	requireNoError(t, err)
	if retained == nil {
		t.Fatal("the retained projection is gone")
	}
	// Rust compares the values; Go leaves an empty collection nil in one
	// and empty in the other, which the serde encoding does not tell apart.
	retainedBytes, err := core.SerdeJSON(retained)
	requireNoError(t, err)
	projectionBytes, err := core.SerdeJSON(&projection)
	requireNoError(t, err)
	if !bytes.Equal(retainedBytes, projectionBytes) {
		t.Fatalf("projection = %s, want %s", retainedBytes, projectionBytes)
	}
	restoredMarker, err := os.ReadFile(filepath.Join(stage, ".mj-checkouts-restored"))
	requireNoError(t, err)
	if string(restoredMarker) != receipt {
		t.Fatalf("restored marker = %q, want %q", restoredMarker, receipt)
	}

	// A manifest can report a repository whose Git files were never captured.
	// Resume must synthesize and restore the captured repository and name the other.
	partial := manifest
	partial.Files = nil
	for _, file := range manifest.Files {
		if strings.HasPrefix(file.Path, "git/") {
			partial.Files = append(partial.Files, file)
		}
	}
	partial.RepositoriesCovered = append(slices.Clone(manifest.RepositoriesCovered), "second")
	orphanIndex := slices.IndexFunc(partial.Files, func(file checkpoint.ManifestFile) bool { return file.Path == "git/metadata.json" })
	if orphanIndex < 0 {
		t.Fatal("git/metadata.json is missing from the manifest")
	}
	orphan := partial.Files[orphanIndex]
	orphan.Path = "git/second/metadata.json"
	partial.Files = append(partial.Files, orphan)
	fields := core.SyncWorkerFields{
		Ordinal:              0,
		AssessmentState:      nil,
		NotificationStack:    nil,
		Mailbox:              core.CheckpointMailboxRead{Mailbox: core.CanonicalMailbox{}, WakePrompts: map[string][]json.RawMessage{}},
		NativeUseEvidence:    nil,
		PendingPromptContext: nil,
	}
	fieldBytes, err := core.SerdeJSON(fields)
	requireNoError(t, err)
	requireNoError(t, os.WriteFile(filepath.Join(root, "fields"), fieldBytes, 0o666))
	partial.Files = append(partial.Files, repairManifestFile("fields.json", core.SyncTypeWholeFile, "fields", uint64(len(fieldBytes)), ctlStr(repairSha256Hex(fieldBytes)), []string{}))
	bundle := controller.Config.Bundles[session.BundleID]
	second := bundle.Repositories[0]
	second.ID = "second"
	second.Destination = "second"
	bundle.Repositories = append(slices.Clone(bundle.Repositories), second)
	controller.Config.Bundles[session.BundleID] = bundle
	publishTestGeneration(t, session.ID, 2, "partial", mustMarshalManifest(t, &partial))
	selection, err := selectRestoreSource(&session, &controller.Config, restoreScopeFullRestore, nil)
	requireNoError(t, err)
	if !slices.Equal(selection.MissingRepositories, []string{"second"}) {
		t.Fatalf("missing repositories = %v, want [second]", selection.MissingRepositories)
	}
	controller.Config.Targets["preflight-test"] = core.TargetTemplateLocalPodman{
		ContainerTemplate: core.ContainerTemplate{
			Gpus:             nil,
			ShmSize:          nil,
			MemoryHardLimit:  nil,
			BuildCache:       nil,
			Image:            "example.invalid/test",
			PullPolicy:       core.ImagePullPolicyAuto,
			Platform:         nil,
			CPUs:             nil,
			Memory:           nil,
			Environment:      core.NewEnvironment(),
			WorkspaceStorage: core.PodmanWorkspaceStoragePodmanVolume{},
		},
	}
	_, err = controller.preflightRepositorySourcesWithSource(session.ID, "preflight-test", false, core.FixedGithubToken(nil), &RefusingExecutor{Value: "mirror preflight"}, &selection)
	requireNoError(t, err)
	// Checkout repair preflights the Git-only selection even when native data is corrupt.
	corruptNative := partial
	corruptNative.Files = slices.Clone(partial.Files)
	nativeIndex := slices.IndexFunc(manifest.Files, func(file checkpoint.ManifestFile) bool { return file.Path == "native/corrupt" })
	if nativeIndex < 0 {
		t.Fatal("native/corrupt is missing from the manifest")
	}
	corruptNative.Files = append(corruptNative.Files, manifest.Files[nativeIndex])
	publishTestGeneration(t, session.ID, 3, "corrupt-native", mustMarshalManifest(t, &corruptNative))
	corruptSelection, err := selectRestoreSource(&session, &controller.Config, restoreScopeFullRestore, nil)
	requireNoError(t, err)
	if _, err := corruptSelection.intoSource(); err == nil {
		t.Fatal("a full restore over corrupt native data was accepted")
	}
	checkoutSelection, err := selectRestoreSource(&session, &controller.Config, restoreScopeGitOnly, nil)
	requireNoError(t, err)
	_, err = controller.preflightRepositorySourcesWithSource(session.ID, "preflight-test", false, core.FixedGithubToken(nil), &RefusingExecutor{Value: "checkout preflight"}, &checkoutSelection)
	requireNoError(t, err)
	notice, ok := mirrorMissingRepositoriesNotice(selection.MissingRepositories)
	if !ok || notice.English() != "The mirror did not restore these repositories: second." {
		t.Fatalf("notice = %q, %v", notice, ok)
	}
	slot := &core.ProjectMemorySyncSlot{}
	guard, err := slot.Checkpoint(context.Background())
	requireNoError(t, err)
	prepared, err := controller.prepareMirrorArchive(&session, &selection, false, nil, guard, false)
	requireNoError(t, err)
	workspace := filepath.Join(temp, "partial-workspace")
	requireNoError(t, os.Mkdir(workspace, 0o777))
	repairGit(t, workspace, "clone", "-c", "core.autocrlf=false", origin, "project")
	requireNoError(t, checkpoint.RestoreRepositories(prepared.Archive.Path, workspace, checkpoint.SystemGit{}))
	if got := repairGit(t, filepath.Join(workspace, "project"), "rev-parse", "HEAD"); got != head {
		t.Fatalf("partial restore HEAD = %s, want %s", got, head)
	}
	partialTracked, err := os.ReadFile(filepath.Join(workspace, "project", "tracked"))
	requireNoError(t, err)
	if string(partialTracked) != "edited\n" {
		t.Fatalf("partial restore tracked = %q", partialTracked)
	}
	if _, err := os.Stat(filepath.Join(workspace, "second")); !os.IsNotExist(err) {
		t.Fatalf("the uncaptured repository was restored: %v", err)
	}
}

func TestMirrorRestoreNativeRepairResynthesizesAfterFailure(t *testing.T) {
	const child = "MJ_MIRROR_REPAIR_SYNTHESIS_CHILD"
	if _, inChild := os.LookupEnv(child); !inChild {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName("controller::resume::repair::mirror_tests", t.Name())).
			Env(child, "1").
			IsolatedStore(t.TempDir()))
		return
	}
	installIsolatedWriter(t)
	session := store.CheckpointTestSession("mirror-repair-synthesis")
	config := core.DefaultConfig()
	config.Bundles[session.BundleID] = store.LocalBundle("/project")
	state := core.NewStateState()
	state.EnvironmentOwners.Insert(session.ID, session.ID)
	state.Sessions.Insert(session.ID, session)
	controller := &Controller{Config: config, State: state}
	root := core.CurrentDataLayout().SessionMirrorBuildDir(session.ID, "")
	requireNoError(t, os.MkdirAll(root, 0o777))
	data := []byte("complete\npartial")
	manifest := checkpoint.Manifest{
		Files:               []checkpoint.ManifestFile{repairManifestFile("native/session.jsonl", core.SyncTypeAppendLog, "log", uint64(len(data)), nil, []string{repairSha256Hex(data)})},
		RepositoriesCovered: []string{},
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
	generation := store.SessionMirrorRecord{
		SessionID:          session.ID,
		Generation:         1,
		CaptureOrdinal:     0,
		PublishedAt:        "2026-01-01T00:00:00Z",
		BuildDir:           "one",
		LegacyManifestJSON: mustMarshalManifest(t, &manifest),
		IsSealed:           false,
	}
	if _, err := controller.mirrorRepairArchive(&session, &generation, false); err == nil {
		t.Fatal("repair without the native log succeeded")
	}
	requireNoError(t, os.WriteFile(filepath.Join(root, "log"), data, 0o666))
	first, err := controller.mirrorRepairArchive(&session, &generation, false)
	requireNoError(t, err)
	firstPath := first.Path
	archive, err := checkpoint.ReadArchiveVerified(firstPath)
	requireNoError(t, err)
	if got := archive.Payloads["native/session.jsonl"]; string(got) != "complete\n" {
		t.Fatalf("first payload = %q, want %q", got, "complete\n")
	}
	requireNoError(t, first.Close())
	if _, err := os.Stat(firstPath); !os.IsNotExist(err) {
		t.Fatalf("the dropped archive %s still exists: %v", firstPath, err)
	}
	second, err := controller.mirrorRepairArchive(&session, &generation, false)
	requireNoError(t, err)
	if firstPath == second.Path {
		t.Fatalf("the second archive reused the path %s", firstPath)
	}
	secondArchive, err := checkpoint.ReadArchiveVerified(second.Path)
	requireNoError(t, err)
	if got := secondArchive.Payloads["native/session.jsonl"]; string(got) != "complete\n" {
		t.Fatalf("second payload = %q, want %q", got, "complete\n")
	}
	secondPath := second.Path
	requireNoError(t, second.Close())
	if _, err := os.Stat(secondPath); !os.IsNotExist(err) {
		t.Fatalf("the dropped archive %s still exists: %v", secondPath, err)
	}
}

// Hard-won: live restore rejected per-repository Git metadata during preflight.
func TestMirrorRestorePreflightReadsRepositoryParts(t *testing.T) {
	dir := t.TempDir()
	var files []checkpoint.ManifestFile
	metadata := []byte(`{"origin_url":"https://example.com/repo.git","object_format":"sha1","notices":[],"head":{"Detached":"abc"},"refs":{},"branch_tracking":{},"stash":[],"working_state":null,"working_state_skipped":false,"has_uncommitted_state":false,"worktrees":[],"initialized_submodules":[],"index_gitlinks":[],"remote_refs_stale":false,"prerequisites":[]}`)
	for _, id := range []string{"origin", "second"} {
		for _, part := range []struct {
			name  string
			bytes []byte
		}{
			{"metadata.json", metadata},
			{"checkout.json", []byte(`{"checkout_subdirectory":null}`)},
		} {
			storage := id + "-" + part.name
			requireNoError(t, os.WriteFile(filepath.Join(dir, storage), part.bytes, 0o666))
			files = append(files, repairManifestFile("git/"+id+"/"+part.name, core.SyncTypeWholeFile, storage, uint64(len(part.bytes)), nil, []string{}))
		}
	}
	ordinal := uint64(1)
	manifest := checkpoint.Manifest{
		Files:               files,
		RepositoriesCovered: []string{"origin", "second"},
		PrimaryRepository:   ctlStr("origin"),
		WorkerFieldsOrdinal: 1,
		Trigger:             "test",
		Git:                 core.GitCaptureCaptured{},
		GitOrdinal:          &ordinal,
		GitOrdinals:         map[string]uint64{},
		RetainedCheckouts:   map[string]string{},
		GitCaptureTimes:     nil,
		HistoryOnly:         false,
		GitNotices:          []string{},
	}
	requireNoError(t, validateMirrorGitPreflight(dir, &manifest, nil, nil, nil, "test", core.ProcessExecutor{}))
	incomplete := manifest
	incomplete.Files = nil
	for _, file := range manifest.Files {
		if file.Path != "git/second/checkout.json" {
			incomplete.Files = append(incomplete.Files, file)
		}
	}
	if len(incomplete.Files) != len(manifest.Files)-1 {
		t.Fatalf("incomplete manifest has %d files, want %d", len(incomplete.Files), len(manifest.Files)-1)
	}
	if err := validateMirrorGitPreflight(dir, &incomplete, nil, nil, nil, "test", core.ProcessExecutor{}); err == nil {
		t.Fatal("a manifest without a repository's checkout.json was accepted")
	}
}

func TestRecoveryOfFailedCrossHarnessWindowsCheckpoint(t *testing.T) {
	recoverWindowsAttachment(t, false)
}

func TestRecoveryOfFailedCrossHarnessWindowsCheckpointAndMirror(t *testing.T) {
	recoverWindowsAttachment(t, true)
}

func recoverWindowsAttachment(t *testing.T, withMirror bool) {
	t.Helper()
	skipLocalBareOnWindows(t)
	if !stagedIsolated(t) {
		return
	}
	fixture := failedCrossHarnessParent(t)
	const id = core.LatchRelaySession
	data := []byte("review the changes")
	file, err := core.NewFileAttachmentRef(data, "request.txt", "text/plain")
	requireNoError(t, err)
	source := core.AttachmentStoreWorker(t.TempDir())
	requireNoError(t, source.InstallFile(&file, data))
	archive := olderParentCheckpoint(t, &source)
	// Reproduce the Windows writer: only the role uses a backslash.
	saved, err := checkpoint.ReadArchiveVerified(archive.ArchivePath)
	requireNoError(t, err)
	var entries []releaseEntry
	for i := range saved.Manifest.Payloads {
		p := &saved.Manifest.Payloads[i]
		if p.Role.Kind == core.PayloadRoleNativeArtifact {
			p.Role.RelativePath = core.ArchiveAttachmentDir + `\` + file.Sha256
		}
		entries = append(entries, releaseEntry{p.Path, saved.Payloads[p.Path]})
	}
	manifest, err := core.SerdeJSON(saved.Manifest)
	requireNoError(t, err)
	body := releaseZip(t, append(entries, releaseEntry{"manifest.json", manifest}))
	requireNoError(t, os.WriteFile(archive.ArchivePath, body, 0600))
	sum := sha256.Sum256(body)
	archive.Sha256 = core.LowerHex(sum[:])

	content := []any{file.ContentBlock()}
	ref, image := parentMirrorImage(t)
	if withMirror {
		fields := core.SyncWorkerFields{NativeUseEvidence: &core.NativeSessionUseEvidence{Version: 1, NativeSessionID: "claude-history", Usage: core.NativeSessionUseUnknown}}
		publishVerifiedMirror(t, fixture, fields, "projects/claude-history.jsonl", image)
		content = append(content, ref.ContentBlock())
	}
	record := fixture.Controller.State.Sessions.GetMut(id)
	record.Checkpoint = &archive
	requireNoError(t, store.SaveSession(record))
	projection := core.MaterializedSessionEmpty(id)
	projection.QueuedPrompts = []core.MaterializedQueuedPrompt{{CommandID: "inspect-file", QueuedAtMs: 2, Content: content}}
	requireNoError(t, store.SaveMaterializedSession(&projection))
	seed, _ := recoverCrossHarnessParent(t, fixture)
	spec := parentAttachmentRestoreSpec(t, fixture)
	if !spec.RestoreAttachments {
		t.Fatal("no attachment archive")
	}
	spec.ArchivePath = filepath.Join(fixture.WorkerRoot, "captured.hel.zip")
	spec.WorkspaceRoot, spec.RelayRoot = t.TempDir(), t.TempDir()
	_, err = checkpoint.RestoreMissingParentCheckpoint(&spec, nil, &seed)
	requireNoError(t, err)
	restored := core.AttachmentStoreWorker(spec.RelayRoot)
	_, err = restored.ReadFile(&file)
	requireNoError(t, err)
	if withMirror {
		_, err = restored.Read(&ref)
		requireNoError(t, err)
	}
}

// A repair may have finished before an upgrade changed which copy wins.
// The notice must describe the copy that actually supplied the history.
func TestCompletedParentRecoveryUsesArchiveReceipt(t *testing.T) {
	if !stagedIsolated(t) {
		return
	}
	installIsolatedWriter(t)
	fixture := TestFixturesInPlaceFixture(core.HarnessKindClaude, core.HarnessKindClaude)
	defer fixture.Drop()
	c := &fixture.Controller
	const id = core.LatchRelaySession
	relayRoot := worker.SeedSourceRelay(fixture.WorkerRoot)
	stagedInstallLatchRelayProxy(t, fixture.WorkerRoot, relayRoot)
	tbSeedSessionError(t, &fixture, nil)
	ctx := t.Context()
	backend, root, err := c.workerPlacement(ctx, id)
	requireNoError(t, err)
	write := func(name string, value any) {
		t.Helper()
		body, err := core.SerdeJSON(value)
		requireNoError(t, err)
		requireNoError(t, os.WriteFile(filepath.Join(root, name), body, 0o600))
	}
	const prefix = "resume-parent-recovery"
	expected := make(map[string]bool)
	check := func(name, key string, current *core.CheckpointMetadata, native bool, want, noticeID string) {
		t.Run(name, func(t *testing.T) {
			digest := repairSha256Hex([]byte(name))
			write("resume-parent-current-seed.json", core.RestoredRelaySeed{EventFrontierDigest: digest})
			if noticeID == "" {
				noticeID = "resume-parent-store-" + digest
			}
			if expected[noticeID] {
				t.Fatalf("fixture reused notice ID %q", noticeID)
			}
			expected[noticeID] = true
			c.State.Sessions.GetMut(id).Checkpoint = current
			for range 2 {
				write("resume-parent-recovery.json", checkpoint.CheckpointRestoreSpec{
					RestoreNative: native, QueuePolicy: checkpoint.QueueRestorePolicyRestore,
				})
				if key != "" {
					write("resume-parent-recovery-source.json", key)
				}
				executor := stagedMoveExecutor()
				recorded, err := c.finishParentRecoveryNotice(ctx, id, &backend, root, false, executor, nil)
				requireNoError(t, err)
				notices := executor.Notices()
				if !recorded || len(notices) != 1 || !strings.Contains(notices[0], want) {
					t.Fatalf("recorded=%v notices=%v, want %q", recorded, notices, want)
				}
				for _, file := range []string{"resume-parent-recovery.json", "resume-parent-recovery-source.json"} {
					if _, err := os.Stat(filepath.Join(root, file)); !os.IsNotExist(err) {
						t.Fatalf("expected %s to be removed, stat error %v", file, err)
					}
				}
				snapshot, err := worker.ReadRelaySnapshot(relayRoot)
				requireNoError(t, err)
				ids := make(map[string]bool)
				for command := range snapshot.HandledCommands {
					if strings.HasPrefix(command, "resume-parent-") {
						ids[command] = true
					}
				}
				if !maps.Equal(ids, expected) {
					t.Fatalf("recovery commands = %v, want %v", ids, expected)
				}
			}
		})
	}
	const undated = "recovery copy where it was missing"
	removed := restoreSourceIdMirror{buildDir: "old", manifestSHA256: strings.Repeat("a", 64)}
	check("removed mirror", restoreSourceIdReceiptKey(removed), nil, true, undated, recoveryNoticeID(prefix, removed))
	check("no receipt or archive", "", nil, true, undated, "")

	selected := publishVerifiedMirror(t, &fixture, core.SyncWorkerFields{}, "projects/native-session.jsonl")
	mirror := requireMirrorSource(t, selected)
	mirrorID := resumeRestoreSourceId(selected.Source)
	// Notice replay needs only the recorded identity, even if the payload is gone.
	requireNoError(t, os.Remove(filepath.Join(core.CurrentDataLayout().SessionMirrorBuildDir(id, ""), "history")))
	archive := func(label string) *core.CheckpointMetadata {
		return &core.CheckpointMetadata{Sha256: repairSha256Hex([]byte(label)), CreatedAt: "2000-01-01T00:00:00Z"}
	}
	receipt := func(copy *core.CheckpointMetadata) string {
		return restoreSourceIdReceiptKey(resumeRestoreSourceId(restoreSourceLegacyArchive{value: *copy}))
	}
	before, current := archive("before"), archive("current")
	replaced, gone := archive("replaced"), archive("gone")
	newer := archive("newer")
	newer.CreatedAt = "9999-01-01T00:00:00Z"
	check("before source receipts", "", before, true, before.CreatedAt, prefix+"-"+before.Sha256)
	check("recorded archive", receipt(current), current, true, current.CreatedAt, prefix+"-"+current.Sha256)
	check("replaced archive", receipt(replaced), newer, true, replaced.CreatedAt, prefix+"-"+replaced.Sha256)
	check("removed archive", receipt(gone), nil, true, gone.CreatedAt, prefix+"-"+gone.Sha256)
	check("recorded mirror", restoreSourceIdReceiptKey(mirrorID), newer, true, mirror.PublishedAt, recoveryNoticeID(prefix, mirrorID))
	old := restoreSourceIdMirror{buildDir: "old", manifestSHA256: strings.Repeat("b", 64)}
	check("replaced mirror", restoreSourceIdReceiptKey(old), newer, true, undated, recoveryNoticeID(prefix, old))
	check("store only", "", nil, false, "durable state", "")
	t.Run("interrupted directory replacement", func(t *testing.T) {
		// Staging the next directory did not commit. The original notice
		// must still deduplicate against the committed operation.
		bound, proposed := t.TempDir(), t.TempDir()
		c.State.Sessions.GetMut(id).ProjectDirectory = &bound
		write("resume-parent-current-seed.json", core.RestoredRelaySeed{})
		write("resume-parent-recovery.json", checkpoint.CheckpointRestoreSpec{
			QueuePolicy:      checkpoint.QueueRestorePolicyRestore,
			WorkspaceRoot:    restoreTargetPath(&backend, proposed),
			DirectoryHandoff: &core.ResumeDirectoryLaunch{OperationID: "proposed"},
			Previous: &checkpoint.ParentDirectoryReceipt{
				WorkspaceRoot:    restoreTargetPath(&backend, bound),
				DirectoryHandoff: &core.ResumeDirectoryLaunch{OperationID: "bound"},
			},
		})
		recorded, err := c.finishParentRecoveryNotice(ctx, id, &backend, root, false, stagedMoveExecutor(), nil)
		requireNoError(t, err)
		snapshot, err := worker.ReadRelaySnapshot(relayRoot)
		requireNoError(t, err)
		_, committed := snapshot.HandledCommands["resume-directory-bound"]
		_, candidate := snapshot.HandledCommands["resume-directory-proposed"]
		if !recorded || !committed || candidate {
			t.Fatalf("notice recorded=%v committed=%v proposed=%v", recorded, committed, candidate)
		}
	})
}
