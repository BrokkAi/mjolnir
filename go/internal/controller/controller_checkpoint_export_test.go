// Port of the `#[cfg(test)]` module of mj-controller/src/controller/checkpoint/export.rs.

package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

const exportSession = "0123456789abcdef0123456789abcdef"

type exportFixture struct {
	temp      string
	originURL string
	// A clone of the origin at the launch base, standing in for the user's
	// own checkout a managed clone is made from.
	source string
	// The session's checkout, with its work in it.
	work string
	base string
}

func exportWriteFile(t *testing.T, path string, data []byte) {
	t.Helper()
	requireNoError(t, os.WriteFile(path, data, 0o666))
}

// An origin with one commit, and a session checkout holding what an
// agent leaves behind: one commit (when asked), and edits that are
// staged, unstaged, binary, not UTF-8, and of line endings alone.
func newExportFixture(t *testing.T, commit bool) exportFixture {
	t.Helper()
	temp := t.TempDir()
	origin := filepath.Join(temp, "origin.git")
	requireNoError(t, os.MkdirAll(origin, 0o777))
	store.TestGit(origin, []string{"init", "--bare", "--initial-branch=main"})
	originURL := origin
	source := filepath.Join(temp, "source")
	store.TestGit(temp, []string{"clone", "-c", "core.autocrlf=false", originURL, source})
	store.TestGit(source, []string{"config", "user.name", "Test"})
	store.TestGit(source, []string{"config", "user.email", "test@example.com"})
	exportWriteFile(t, filepath.Join(source, "latin.txt"), []byte("caf\xe9\nkeep\n"))
	exportWriteFile(t, filepath.Join(source, "both.txt"), []byte("one\ntwo\nthree\n"))
	exportWriteFile(t, filepath.Join(source, "blob.bin"), []byte{0, 1, 2, 3, 255})
	exportWriteFile(t, filepath.Join(source, "eol.txt"), []byte("one\ntwo\n"))
	store.TestGit(source, []string{"add", "."})
	store.TestGit(source, []string{"commit", "-m", "base"})
	store.TestGit(source, []string{"push", "-u", "origin", "main"})
	base := store.TestGit(source, []string{"rev-parse", "HEAD"})

	work := filepath.Join(temp, "work")
	store.TestGit(temp, []string{"clone", "-c", "core.autocrlf=false", originURL, work})
	store.TestGit(work, []string{"config", "user.name", "Test"})
	store.TestGit(work, []string{"config", "user.email", "test@example.com"})
	store.TestGit(work, []string{"checkout", "-b", "feature/export"})
	if commit {
		exportWriteFile(t, filepath.Join(work, "committed.txt"), []byte("committed\n"))
		store.TestGit(work, []string{"add", "committed.txt"})
		store.TestGit(work, []string{"commit", "-m", "session commit"})
	}
	exportWriteFile(t, filepath.Join(work, "latin.txt"), []byte("caf\xe9 \xff au lait\nkeep\n"))
	exportWriteFile(t, filepath.Join(work, "blob.bin"), []byte{0, 9, 8, 7, 254, 253})
	exportWriteFile(t, filepath.Join(work, "eol.txt"), []byte("one\r\ntwo\r\n"))
	exportWriteFile(t, filepath.Join(work, "both.txt"), []byte("ONE\ntwo\nthree\n"))
	store.TestGit(work, []string{"add", "both.txt"})
	exportWriteFile(t, filepath.Join(work, "both.txt"), []byte("ONE\ntwo\nTHREE\n"))
	return exportFixture{temp: temp, originURL: originURL, source: source, work: work, base: base}
}

// Write the checkpoint of `repository` and a stopped session that names it.
func stoppedExportSession(t *testing.T, fixture *exportFixture, repository checkpoint.RepositorySnapshot) core.SessionRecord {
	t.Helper()
	return stoppedExportSessionOf(t, fixture, []checkpoint.RepositorySnapshot{repository})
}

func stoppedExportSessionOf(t *testing.T, fixture *exportFixture, repositories []checkpoint.RepositorySnapshot) core.SessionRecord {
	t.Helper()
	directory := filepath.Join(fixture.temp, "checkpoints")
	requireNoError(t, os.MkdirAll(directory, 0o777))
	input := CheckpointArchiveInput(exportSession, 0, repositories, []core.NativeArtifact{})
	record := store.CheckpointTestSession(exportSession)
	record.State = core.SessionStateStopped
	archive := WriteCheckpointArchiveInput(directory, exportSession, input)
	record.Checkpoint = &archive
	return record
}

func exportOriginDeltaRepository(t *testing.T, fixture *exportFixture, baseCommit string) checkpoint.RepositorySnapshot {
	t.Helper()
	originURL := fixture.originURL
	captured, err := checkpoint.CaptureSessionSnapshot(checkpoint.SystemGit{}, []checkpoint.RepositoryInput{{
		ID:             "project",
		Checkout:       fixture.work,
		Ownership:      checkpoint.CheckoutOwnershipManaged(),
		OriginOverride: &originURL,
		PackPath:       filepath.Join(fixture.temp, "origin.pack"),
		Exclusions:     checkpoint.ExclusionSource{Kind: checkpoint.ExclusionSourceOrigin},
		KeepDir:        nil,
	}}, checkpoint.SessionCaptureConsent{
		Repositories: map[string]checkpoint.CaptureConsent{"project": {}},
	})
	requireNoError(t, err)
	snapshot, ok := captured.Repositories["project"]
	if !ok {
		t.Fatal("the capture holds no project repository")
	}
	branch := "feature/export"
	delta := snapshot.Metadata
	return checkpoint.RepositorySnapshot{
		Metadata: core.RepositoryMetadata{
			ID:                     "project",
			RelativeDestination:    "project",
			CheckoutSubdirectory:   nil,
			Origin:                 fixture.originURL,
			PushURLs:               []string{},
			RemoteWorkspace:        false,
			PlainDirectory:         false,
			BaseCommit:             baseCommit,
			HeadCommit:             snapshot.Metadata.Head.Commit,
			Branch:                 &branch,
			ReviewRefsMetadataOnly: false,
			ReviewBaselineRef:      nil,
			SavedRefs:              map[string]string{},
			StashStack:             []core.SavedStashEntry{},
			GitOperation:           nil,
			OriginDelta:            &delta,
		},
		OriginDeltaPack:   snapshot.Pack,
		CommittedBundle:   []byte{},
		StagedPatch:       []byte{},
		UnstagedPatch:     []byte{},
		UntrackedTar:      []byte{},
		OperationPayloads: nil,
		LinkedWorktrees:   []checkpoint.LinkedWorktreeSnapshot{},
	}
}

// What a live export of the session's checkout would answer.
func exportLivePatch(t *testing.T, fixture *exportFixture, base string) []byte {
	t.Helper()
	patch, err := checkpoint.SessionDiffPatchBytes(checkpoint.SystemGit{}, fixture.work, &base, nil)
	if err != nil {
		t.Fatal(err)
	}
	return patch
}

// Apply `patch` to a fresh checkout of the base and compare the files the
// session changed with the session's own.
func assertPatchReproducesTheWork(t *testing.T, fixture *exportFixture, patch []byte, files []string) {
	t.Helper()
	// Cloned as the session's checkout was: the patch carries the session's
	// bytes, and a checkout that converts line endings writes them its own
	// way.
	fresh := filepath.Join(fixture.temp, "fresh")
	store.TestGit(fixture.temp, []string{"clone", "-c", "core.autocrlf=false", fixture.originURL, fresh})
	store.TestGit(fresh, []string{"checkout", "-q", fixture.base})
	patchFile := filepath.Join(fixture.temp, "export.patch")
	requireNoError(t, os.WriteFile(patchFile, patch, 0o666))
	store.TestGit(fresh, []string{"apply", "--binary", patchFile})
	for _, file := range files {
		restored, err := os.ReadFile(filepath.Join(fresh, file))
		requireNoError(t, err)
		original, err := os.ReadFile(filepath.Join(fixture.work, file))
		requireNoError(t, err)
		if !bytes.Equal(restored, original) {
			t.Fatalf("%s: %q, want %q", file, restored, original)
		}
	}
	requireNoError(t, os.RemoveAll(fresh))
}

func managedExportRecord(fixture *exportFixture, record *core.SessionRecord) {
	record.ManagedWorktree = &core.ManagedWorktree{
		Kind:                   core.ManagedCheckoutKindClone,
		SourceProjectDirectory: fixture.source,
		SourceRepository:       fixture.source,
		WorktreeRoot:           fixture.work,
		Branch:                 "feature/export",
		Target:                 core.ManagedWorktreeTargetLocal{},
		BaseCommit:             &fixture.base,
	}
}

func TestAStoppedSessionWithEditsAndNoCommitsExportsAPatchThatAppliesToItsBase(t *testing.T) {
	fixture := newExportFixture(t, false)
	record := stoppedExportSession(t, &fixture, exportOriginDeltaRepository(t, &fixture, ""))
	// The record names the launch base, as every managed checkout's does.
	managedExportRecord(&fixture, &record)
	worktree := *record.ManagedWorktree

	patch, err := ExportCheckpointPatch(&record, core.ProcessExecutor{}, nil)
	requireNoError(t, err)
	if patch.Notice != nil {
		t.Fatalf("notice = %q", *patch.Notice)
	}
	if !bytes.Equal(patch.Bytes, exportLivePatch(t, &fixture, fixture.base)) {
		t.Fatal("the patch is not the live export's")
	}
	if utf8.Valid(patch.Bytes) {
		t.Fatal("the patch holds non-UTF-8 bytes")
	}
	if !strings.Contains(strings.ToValidUTF8(string(patch.Bytes), "�"), "GIT binary patch") {
		t.Fatal("the patch holds no binary patch")
	}
	assertPatchReproducesTheWork(t, &fixture, patch.Bytes, []string{"latin.txt", "both.txt", "blob.bin", "eol.txt"})

	// A source repository on another machine is not seeded from here; the
	// origin seeds the checkout and the export is the same.
	worktree.Target = core.ManagedWorktreeTargetSsh{Destination: "remote.example.test", SSHArgs: []string{}}
	record.ManagedWorktree = &worktree
	fromOrigin, err := ExportCheckpointPatch(&record, core.ProcessExecutor{}, nil)
	requireNoError(t, err)
	if !bytes.Equal(fromOrigin.Bytes, patch.Bytes) {
		t.Fatal("the patch seeded from origin differs")
	}
}

// Hard-won: #2347: GIT_DIFF_OPTS in the environment took the context lines out of the patches, so the export could not rebuild the checkout.
func TestAStoppedSessionExportsItsEditsWithGitDiffOptsInTheEnvironment(t *testing.T) {
	fixture := newExportFixture(t, false)
	record := stoppedExportSession(t, &fixture, exportOriginDeltaRepository(t, &fixture, ""))
	managedExportRecord(&fixture, &record)
	t.Setenv("GIT_DIFF_OPTS", "--unified=0")

	patch, err := ExportCheckpointPatch(&record, core.ProcessExecutor{}, nil)
	requireNoError(t, err)
	assertPatchReproducesTheWork(t, &fixture, patch.Bytes, []string{"latin.txt", "both.txt", "blob.bin", "eol.txt"})
}

func TestAStoppedSessionExportsItsCommitsAndEditsFromTheBaseTheCheckpointRecorded(t *testing.T) {
	// The export rebuilds the session's checkout on this host, whose
	// core.autocrlf must not change the bytes the patch carries: true is
	// Git for Windows' default, and input reads CRLF as LF everywhere.
	for _, autocrlf := range []string{"", "true", "input"} {
		name := "core.autocrlf=" + autocrlf
		if autocrlf == "" {
			name = "core.autocrlf unset"
		}
		t.Run(name, func(t *testing.T) {
			// Only this setting, whatever the host's Git configuration is.
			global := filepath.Join(t.TempDir(), "gitconfig")
			configuration := ""
			if autocrlf != "" {
				configuration = "[core]\n\tautocrlf = " + autocrlf + "\n"
			}
			requireNoError(t, os.WriteFile(global, []byte(configuration), 0o666))
			t.Setenv("GIT_CONFIG_GLOBAL", global)
			t.Setenv("GIT_CONFIG_NOSYSTEM", "1")

			fixture := newExportFixture(t, true)
			record := stoppedExportSession(t, &fixture, exportOriginDeltaRepository(t, &fixture, fixture.base))

			patch, err := ExportCheckpointPatch(&record, core.ProcessExecutor{}, nil)
			requireNoError(t, err)
			if patch.Notice != nil {
				t.Fatalf("notice = %q", *patch.Notice)
			}
			if !bytes.Equal(patch.Bytes, exportLivePatch(t, &fixture, fixture.base)) {
				t.Fatal("the patch is not the live export's")
			}
			if !strings.Contains(string(patch.Bytes), "committed.txt") {
				t.Fatal("the patch lacks the session's commit")
			}
			assertPatchReproducesTheWork(t, &fixture, patch.Bytes, []string{"committed.txt", "latin.txt", "both.txt", "blob.bin", "eol.txt"})
		})
	}
}

func TestACheckpointWithNoRecordedBaseExportsEditsFromItsSavedHeadAndSaysSo(t *testing.T) {
	fixture := newExportFixture(t, true)
	// An archive written before the base was recorded, for a session whose
	// record names none either.
	record := stoppedExportSession(t, &fixture, exportOriginDeltaRepository(t, &fixture, ""))

	t.Setenv(core.InstanceEnv, "")
	patch, err := ExportCheckpointPatch(&record, core.ProcessExecutor{}, nil)
	requireNoError(t, err)
	if !bytes.Equal(patch.Bytes, exportLivePatch(t, &fixture, "HEAD")) {
		t.Fatal("the patch is not the live export's from HEAD")
	}
	patchText := strings.ToValidUTF8(string(patch.Bytes), "�")
	if !strings.Contains(patchText, "latin.txt") {
		t.Fatal("the patch lacks the edits")
	}
	if strings.Contains(patchText, "committed.txt") {
		t.Fatal("the patch holds the session's commit")
	}
	if patch.Notice == nil {
		t.Fatal("a patch from the saved HEAD says so")
	}
	notice := *patch.Notice
	if !strings.Contains(notice, "records no launch base") {
		t.Fatalf("%s", notice)
	}
	head := store.TestGit(fixture.work, []string{"rev-parse", "HEAD"})
	if !strings.Contains(notice, "saved HEAD "+head) {
		t.Fatalf("%s", notice)
	}
	if !strings.Contains(notice, "unpushed commits are in `mj export --kind bundle`") {
		t.Fatalf("%s", notice)
	}
	if !strings.Contains(notice, "already pushed are on origin") {
		t.Fatalf("%s", notice)
	}
	t.Setenv(core.InstanceEnv, "-work")
	patch, err = ExportCheckpointPatch(&record, core.ProcessExecutor{}, nil)
	requireNoError(t, err)
	if patch.Notice == nil || !strings.Contains(*patch.Notice, "unpushed commits are in `mj --instance=-work export --kind bundle`") {
		t.Fatal("missing named instance in export notice")
	}
}

func TestAStoppedSessionWithALegacyCheckpointExportsItsPatch(t *testing.T) {
	fixture := newExportFixture(t, true)
	repository, err := checkpoint.CollectGitSnapshot(checkpoint.SystemGit{}, fixture.work, &checkpoint.GitCollectionSpec{
		ID:                  "project",
		RelativeDestination: "project",
		History:             checkpoint.GitHistoryModeDeltaFrom(fixture.base),
		OriginOverride:      nil,
	})
	requireNoError(t, err)
	repository.Metadata.BaseCommit = fixture.base
	record := stoppedExportSession(t, &fixture, repository)

	patch, err := ExportCheckpointPatch(&record, core.ProcessExecutor{}, nil)
	requireNoError(t, err)
	if patch.Notice != nil {
		t.Fatalf("notice = %q", *patch.Notice)
	}
	if !bytes.Equal(patch.Bytes, exportLivePatch(t, &fixture, fixture.base)) {
		t.Fatal("the patch is not the live export's")
	}
	assertPatchReproducesTheWork(t, &fixture, patch.Bytes, []string{"committed.txt", "latin.txt", "both.txt", "blob.bin", "eol.txt"})
}

// Records every command and cancels the operation once the origin fetch has
// run, as a client leaving or a daemon handoff would mid-export.
type cancelAfterFetch struct {
	core.CancellableProcessExecutor
	cancelAfterFetch bool
	commands         *struct {
		sync.Mutex
		recorded []string
	}
}

func newCancelAfterFetch(cancelled bool, cancelAfterFetchArg bool) cancelAfterFetch {
	flag := new(atomic.Bool)
	flag.Store(cancelled)
	return cancelAfterFetch{
		CancellableProcessExecutor: core.NewCancellableProcessExecutor(flag),
		cancelAfterFetch:           cancelAfterFetchArg,
		commands: &struct {
			sync.Mutex
			recorded []string
		}{},
	}
}

func (c cancelAfterFetch) ran(word string) bool {
	c.commands.Lock()
	defer c.commands.Unlock()
	for _, command := range c.commands.recorded {
		if slices.Contains(strings.Split(command, " "), word) {
			return true
		}
	}
	return false
}

func (c cancelAfterFetch) recordedCommands() []string {
	c.commands.Lock()
	defer c.commands.Unlock()
	return slices.Clone(c.commands.recorded)
}

func (c cancelAfterFetch) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	c.commands.Lock()
	c.commands.recorded = append(c.commands.recorded, command.Program+" "+strings.Join(command.Args, " "))
	c.commands.Unlock()
	output, err := c.CancellableProcessExecutor.Execute(command)
	if c.cancelAfterFetch && slices.Contains(command.Args, "fetch") {
		c.CancellationFlag().Store(true)
	}
	return output, err
}

// Hard-won: d2a0f9806: only the clone ran through the cancellable executor, so archive verification, restore and diff ran on after a disconnect.
func TestACancelledExportStopsBeforeItRestoresOrReadsTheWork(t *testing.T) {
	fixture := newExportFixture(t, true)
	record := stoppedExportSession(t, &fixture, exportOriginDeltaRepository(t, &fixture, fixture.base))

	// Cancelled before it starts: the archive is not even verified, so no
	// command runs.
	executor := newCancelAfterFetch(true, false)
	_, err := ExportCheckpointPatch(&record, executor, nil)
	var failed CheckpointExportErrorFailed
	if !errors.As(err, &failed) {
		t.Fatalf("a cancelled export is a failure, not a refusal: %v", err)
	}
	if !checkpoint.ArchiveVerificationCancelled(failed.Value) {
		t.Fatalf("%v", failed.Value)
	}
	if commands := executor.recordedCommands(); len(commands) != 0 {
		t.Fatalf("commands ran: %v", commands)
	}

	// Cancelled after fetching the seed: restore and diff never run.
	executor = newCancelAfterFetch(false, true)
	started := time.Now()
	_, err = ExportCheckpointPatch(&record, executor, nil)
	if !errors.As(err, &failed) {
		t.Fatalf("err = %v", err)
	}
	if !executor.ran("fetch") {
		t.Fatal("the checkout was never fetched")
	}
	if executor.ran("diff") {
		t.Fatalf("%v", executor.recordedCommands())
	}
	if time.Since(started) >= 30*time.Second {
		t.Fatalf("the export took %v", time.Since(started))
	}

	executor = newCancelAfterFetch(false, true)
	_, err = ExportCheckpointBundle(&record, executor, nil)
	if !errors.As(err, &failed) {
		t.Fatalf("err = %v", err)
	}
	if executor.ran("bundle") {
		t.Fatalf("%v", executor.recordedCommands())
	}
}

// Hard-won: d2a0f9806: the scratch restore appended `/.mj/clones/` to the user's own `.git/info/exclude`.
func TestAnExportLeavesTheSourceRepositorysExcludeFileAlone(t *testing.T) {
	fixture := newExportFixture(t, false)
	record := stoppedExportSession(t, &fixture, exportOriginDeltaRepository(t, &fixture, ""))
	managedExportRecord(&fixture, &record)
	exclude := filepath.Join(fixture.source, ".git/info/exclude")
	before, err := os.ReadFile(exclude)
	requireNoError(t, err)
	// A write would fail outright, not just change the file.
	info, err := os.Stat(exclude)
	requireNoError(t, err)
	requireNoError(t, os.Chmod(exclude, info.Mode().Perm()&^0o222))

	_, err = ExportCheckpointPatch(&record, core.ProcessExecutor{}, nil)
	requireNoError(t, err)
	after, err := os.ReadFile(exclude)
	requireNoError(t, err)
	if !bytes.Equal(after, before) {
		t.Fatalf("exclude = %q, want %q", after, before)
	}
}

// Hard-won: d2a0f9806: export ran Git in the recorded checkout subdirectory, which a restore does not create when it holds nothing tracked.
func TestAnExportWorksWhenTheSessionsSubdirectoryWasNotRestored(t *testing.T) {
	fixture := newExportFixture(t, true)
	repository := exportOriginDeltaRepository(t, &fixture, fixture.base)
	subdirectory := "ignored-or-empty"
	repository.Metadata.CheckoutSubdirectory = &subdirectory
	record := stoppedExportSession(t, &fixture, repository)

	scratch, err := MaterializeScratchCheckout(&record, core.ProcessExecutor{}, nil)
	requireNoError(t, err)
	if _, err := os.Stat(filepath.Join(scratch.TopLevel, "ignored-or-empty")); err == nil {
		t.Fatal("the subdirectory was restored")
	}
	requireNoError(t, scratch.Close())

	patch, err := ExportCheckpointPatch(&record, core.ProcessExecutor{}, nil)
	requireNoError(t, err)
	if !bytes.Equal(patch.Bytes, exportLivePatch(t, &fixture, fixture.base)) {
		t.Fatal("the patch is not the live export's")
	}
	bundle, err := ExportCheckpointBundle(&record, core.ProcessExecutor{}, nil)
	requireNoError(t, err)
	if len(bundle.Bytes) == 0 {
		t.Fatal("the bundle is empty")
	}
}

// Fetch `bundle` into a clone of the base, and return the commits it
// brought beyond the base, newest first, plus the session's saved heads.
func importExportBundle(t *testing.T, fixture *exportFixture, bundle []byte) ([]string, string) {
	t.Helper()
	if !bytes.HasPrefix(bundle, []byte("# v")) {
		t.Fatal("a native Git bundle")
	}
	file := filepath.Join(fixture.temp, "export.bundle")
	requireNoError(t, os.WriteFile(file, bundle, 0o666))
	fresh := filepath.Join(fixture.temp, "fresh-bundle")
	_ = os.RemoveAll(fresh)
	store.TestGit(fixture.temp, []string{"clone", fixture.source, fresh})
	store.TestGit(fresh, []string{"bundle", "verify", file})
	store.TestGit(fresh, []string{"fetch", "-q", file, "HEAD:refs/heads/imported"})
	commits := rustLines(store.TestGit(fresh, []string{"rev-list", "imported", "^" + fixture.base}))
	heads := store.TestGit(fresh, []string{"bundle", "list-heads", file})
	return commits, heads
}

// exportMirrorChild is the environment marker of the isolated child of the
// mirror-only bundle test.
const exportMirrorChild = "MJ_MIRROR_BUNDLE_TEST_CHILD"

func TestMirrorOnlyCheckpointExportsAFetchableGitBundle(t *testing.T) {
	if _, inChild := os.LookupEnv(exportMirrorChild); !inChild {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName("controller::checkpoint::export::tests", t.Name())).
			Env(exportMirrorChild, "1").
			IsolatedStore(t.TempDir()))
		return
	}
	installIsolatedWriter(t)
	ctx := context.Background()
	fixture := newExportFixture(t, true)
	record := store.CheckpointTestSession(exportSession)
	record.State = core.SessionStateStopped
	record.ProjectDirectory = &fixture.source
	state := core.NewStateState()
	state.Sessions.Insert(record.ID, record)
	state.EnvironmentOwners.Insert(record.ID, record.ID)
	requireNoError(t, store.SaveState(&state))
	config := core.DefaultConfig()
	bundle := store.LocalBundle(fixture.source)
	second := bundle.Repositories[0]
	second.ID = "second"
	second.Destination = "second"
	bundle.Repositories = append(bundle.Repositories, second)
	config.Bundles[record.BundleID] = bundle
	controller := &Controller{State: state, Config: config}
	dir := core.CurrentDataLayout().SessionMirrorBuildDir(exportSession, "build")
	requireNoError(t, os.MkdirAll(dir, 0o777))
	snapshot, err := checkpoint.CaptureLiveWorkspaceSnapshot(checkpoint.SystemGit{}, fixture.work, filepath.Join(dir, "pack"), nil, nil)
	requireNoError(t, err)
	if snapshot.Pack != nil {
		packBytes, err := os.ReadFile(*snapshot.Pack)
		requireNoError(t, err)
		requireNoError(t, os.WriteFile(filepath.Join(dir, "pack"), packBytes, 0o666))
	}
	metadata, err := core.SerdeJSON(snapshot.Metadata)
	requireNoError(t, err)
	requireNoError(t, os.WriteFile(filepath.Join(dir, "metadata"), metadata, 0o666))
	requireNoError(t, os.WriteFile(filepath.Join(dir, "checkout"), []byte(`{"checkout_subdirectory":null}`), 0o666))
	var files []checkpoint.ManifestFile
	for _, part := range []struct{ name, storage string }{
		{"git/project/metadata.json", "metadata"},
		{"git/project/checkout.json", "checkout"},
		{"git/project/pack", "pack"},
	} {
		stored, err := os.ReadFile(filepath.Join(dir, part.storage))
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			t.Fatal(err)
		}
		files = append(files, wholeFileManifestEntry(part.name, "build/"+part.storage, stored))
	}
	// The secondary repository was only half captured. Its orphan part must
	// not reach archive synthesis, while the primary remains restorable.
	orphan := files[0]
	orphan.Path = "git/second/metadata.json"
	files = append(files, orphan)
	fields := core.SyncWorkerFields{
		Ordinal:           0,
		AssessmentState:   nil,
		NotificationStack: nil,
		Mailbox: core.CheckpointMailboxRead{
			Mailbox:     core.CanonicalMailbox{},
			WakePrompts: map[string][]json.RawMessage{},
		},
		NativeUseEvidence:    nil,
		PendingPromptContext: nil,
	}
	fieldsBytes, err := core.SerdeJSON(fields)
	requireNoError(t, err)
	requireNoError(t, os.WriteFile(filepath.Join(dir, "fields"), fieldsBytes, 0o666))
	files = append(files, wholeFileManifestEntry("fields.json", "build/fields", fieldsBytes))
	empty := core.MaterializedSessionEmpty(exportSession)
	requireNoError(t, store.SaveMaterializedSession(&empty))
	manifest := checkpoint.Manifest{
		Files:               files,
		RepositoriesCovered: []string{"project"},
		PrimaryRepository:   ctlStr("project"),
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
	manifestJSON, err := core.SerdeJSON(manifest)
	requireNoError(t, err)
	_, err = store.PublishTestGeneration(exportSession, 1, 0, "build", string(manifestJSON), false)
	requireNoError(t, err)
	selected, err := selectRestoreSource(&record, &controller.Config, restoreScopeFullRestore, nil)
	requireNoError(t, err)
	if _, mirror := selected.Source.(restoreSourceMirror); !mirror {
		t.Fatalf("source = %T", selected.Source)
	}
	if !slices.Equal(selected.MissingRepositories, []string{"second"}) {
		t.Fatalf("missing repositories = %v", selected.MissingRepositories)
	}
	gate := core.NewRecoveryGate()
	slot := gate.ProjectMemorySyncSlot(exportSession)
	guard, err := slot.Checkpoint(ctx)
	requireNoError(t, err)
	prepared, err := controller.prepareMirrorArchive(&record, &selected, false, nil, guard, false)
	requireNoError(t, err)
	defer prepared.Archive.Close()
	workspace := filepath.Join(fixture.temp, "partial-restore")
	requireNoError(t, os.Mkdir(workspace, 0o777))
	checkout := filepath.Join(workspace, "source")
	store.TestGit(workspace, []string{"clone", "-c", "core.autocrlf=false", fixture.originURL, checkout})
	requireNoError(t, checkpoint.RestoreRepositories(prepared.Archive.Path, workspace, checkpoint.SystemGit{}))
	if restored, original := store.TestGit(checkout, []string{"rev-parse", "HEAD"}), store.TestGit(fixture.work, []string{"rev-parse", "HEAD"}); restored != original {
		t.Fatalf("HEAD = %s, want %s", restored, original)
	}
	restoredLatin, err := os.ReadFile(filepath.Join(checkout, "latin.txt"))
	requireNoError(t, err)
	originalLatin, err := os.ReadFile(filepath.Join(fixture.work, "latin.txt"))
	requireNoError(t, err)
	if !bytes.Equal(restoredLatin, originalLatin) {
		t.Fatalf("latin.txt = %q, want %q", restoredLatin, originalLatin)
	}
	// A generation captured under a harness this build no longer knows still
	// serves checkout repair and export, which carry no native history; only
	// a restore of its native history refuses it.
	retired := record
	retired.HarnessKind = core.HarnessKind("retired-harness")
	requireNoError(t, store.SaveSession(&retired))
	_, err = store.PublishTestGeneration(exportSession, 2, 0, "build", string(manifestJSON), false)
	requireNoError(t, err)
	requireNoError(t, store.SaveSession(&record))
	selected, err = selectRestoreSource(&record, &controller.Config, restoreScopeFullRestore, nil)
	requireNoError(t, err)
	if _, err := controller.prepareMirrorArchive(&record, &selected, false, nil, guard, false); err == nil || !strings.Contains(err.Error(), "retired-harness") {
		t.Fatalf("a native restore of the retired harness's mirror: %v", err)
	}
	generation := requireMirrorSource(t, selected)
	repair, err := controller.mirrorRepairArchiveSelected(ctx, &record, &generation, true, &selected)
	requireNoError(t, err)
	requireNoError(t, repair.Close())
	// Export only consumes Git and must tolerate corrupt worker fields.
	requireNoError(t, os.WriteFile(filepath.Join(dir, "fields"), []byte("corrupt"), 0o666))
	record.State = core.SessionStateLost
	source, err := controller.CheckpointForExport(ctx, &record, guard)
	requireNoError(t, err)
	stored, ok := source.(ExportSourceStoredCopy)
	if !ok {
		t.Fatalf("lost session export selected %T", source)
	}
	exported := stored.Checkpoint
	defer exported.Archive.Close()
	guard.Release()
	if got, want := exported.Notice.English(), "This export uses the recovery copy from "+generation.PublishedAt+". Later work may be missing."; got != want {
		t.Fatalf("notice = %q, want %q", got, want)
	}
	exportedBundle, err := ExportCheckpointBundle(&exported.Record, core.ProcessExecutor{}, nil)
	requireNoError(t, err)
	commits, _ := importExportBundle(t, &fixture, exportedBundle.Bytes)
	if !slices.Contains(commits, store.TestGit(fixture.work, []string{"rev-parse", "HEAD"})) {
		t.Fatalf("commits = %v", commits)
	}
}

// A plain directory's mirror holds no Git parts, so export must still select
// it and then refuse as a directory without a committed checkout.
func TestPlainDirectoryMirrorExportIsRefusedAsADirectoryWithoutACommittedCheckout(t *testing.T) {
	if !preflightIsolatedRestoreSource(t) {
		return
	}
	installIsolatedWriter(t)
	ctx := context.Background()
	directory := plainDirectories(t)["folder"]
	project := acceptPlainDirectory(t, "folder", directory)
	session := RawSessionOn("local-bare", directory)
	session.Project = &project
	session.State = core.SessionStateStopped
	id := session.ID
	controller := preflightController(ResumeCompatibilityConfig(), session)
	requireNoError(t, store.SaveState(&controller.State))
	projection := core.MaterializedSessionEmpty(id)
	requireNoError(t, store.SaveMaterializedSession(&projection))
	encoded, err := core.SerdeJSON(&checkpoint.Manifest{
		Files:   []checkpoint.ManifestFile{},
		Trigger: "test",
		Git:     core.GitCaptureCaptured{},
	})
	requireNoError(t, err)
	_, err = store.PublishTestGeneration(id, 1, 0, "one", string(encoded), false)
	requireNoError(t, err)

	guard, err := core.NewRecoveryGate().ProjectMemorySyncSlot(id).Checkpoint(ctx)
	requireNoError(t, err)
	defer guard.Release()
	source, err := controller.CheckpointForExport(ctx, controller.State.Sessions.GetShared(id), guard)
	requireNoError(t, err)
	stored, ok := source.(ExportSourceStoredCopy)
	if !ok || stored.Checkpoint.Archive == nil {
		t.Fatalf("export selected %T, want the plain directory's mirror as a stored copy", source)
	}
	defer stored.Checkpoint.Archive.Close()

	_, err = MaterializeScratchCheckout(&stored.Checkpoint.Record, core.ProcessExecutor{}, nil)
	var refused CheckpointExportErrorRefused
	if !errors.As(err, &refused) {
		t.Fatalf("err = %v, want a refusal", err)
	}
	if !strings.Contains(refused.Error(), "a directory without a committed Git checkout") {
		t.Fatalf("refusal = %q", refused.Error())
	}
}

func TestAStoppedSessionExportsABundleOfItsCommitsWithoutItsStashOrEdits(t *testing.T) {
	fixture := newExportFixture(t, true)
	// One commit is already on origin, a second is not, a stash holds one
	// edit, and the rest stay as uncommitted edits.
	store.TestGit(fixture.work, []string{"push", "-q", "origin", "HEAD:main"})
	exportWriteFile(t, filepath.Join(fixture.work, "second.txt"), []byte("second\n"))
	store.TestGit(fixture.work, []string{"add", "second.txt"})
	store.TestGit(fixture.work, []string{"commit", "-q", "-m", "unpushed"})
	store.TestGit(fixture.work, []string{"stash", "push", "-q", "--", "latin.txt"})
	stash := store.TestGit(fixture.work, []string{"rev-parse", "refs/stash"})
	head := store.TestGit(fixture.work, []string{"rev-parse", "HEAD"})
	worktreeRecord := stoppedExportSession(t, &fixture, exportOriginDeltaRepository(t, &fixture, fixture.base))
	worktreeRecord.ManagedWorktree = nil

	bundle, err := ExportCheckpointBundle(&worktreeRecord, core.ProcessExecutor{}, nil)
	requireNoError(t, err)
	if bundle.Repository != "project" {
		t.Fatalf("repository = %q", bundle.Repository)
	}
	commits, heads := importExportBundle(t, &fixture, bundle.Bytes)
	if len(commits) != 2 {
		t.Fatalf("pushed and unpushed commits: %v", commits)
	}
	if commits[0] != head {
		t.Fatalf("commits[0] = %s, want %s", commits[0], head)
	}
	if strings.Contains(heads, "refs/stash") {
		t.Fatalf("%s", heads)
	}
	if len(bundle.Bytes) == 0 {
		t.Fatal("the bundle is empty")
	}
	fresh := filepath.Join(fixture.temp, "fresh-bundle")
	missing := exec.Command("git", "cat-file", "-e", stash)
	missing.Dir = fresh
	if err := missing.Run(); err == nil {
		t.Fatal("the stash commit is not in the bundle")
	}
}

func TestAStoppedSessionWithOnlyEditsIsRefusedABundleAndPointedAtThePatch(t *testing.T) {
	// #1674: the commit-free session whose bundle export used to fail.
	fixture := newExportFixture(t, false)
	record := stoppedExportSession(t, &fixture, exportOriginDeltaRepository(t, &fixture, ""))
	managedExportRecord(&fixture, &record)
	_, err := ExportCheckpointBundle(&record, core.ProcessExecutor{}, nil)
	var refused CheckpointExportErrorRefused
	if !errors.As(err, &refused) {
		t.Fatalf("a session without commits has no bundle: %v", err)
	}
	if !strings.Contains(refused.Error(), "no commits beyond the session base") {
		t.Fatalf("%s", refused.Error())
	}
	if !strings.Contains(refused.Error(), "mj export --kind patch") {
		t.Fatalf("%s", refused.Error())
	}

	// The same checkpoint with no recorded base is compared with origin.
	record.ManagedWorktree = nil
	_, err = ExportCheckpointBundle(&record, core.ProcessExecutor{}, nil)
	if !errors.As(err, &refused) {
		t.Fatalf("a session without commits has no bundle: %v", err)
	}
	if !strings.Contains(refused.Error(), "no commits beyond origin") {
		t.Fatalf("%s", refused.Error())
	}
	if !strings.Contains(refused.Error(), "mj export --kind patch") {
		t.Fatalf("%s", refused.Error())
	}
}

func TestAnOlderCheckpointWithNoBaseBundlesTheCommitsOriginLacks(t *testing.T) {
	fixture := newExportFixture(t, true)
	record := stoppedExportSession(t, &fixture, exportOriginDeltaRepository(t, &fixture, ""))
	head := store.TestGit(fixture.work, []string{"rev-parse", "HEAD"})

	bundle, err := ExportCheckpointBundle(&record, core.ProcessExecutor{}, nil)
	requireNoError(t, err)
	commits, _ := importExportBundle(t, &fixture, bundle.Bytes)
	if !slices.Equal(commits, []string{head}) {
		t.Fatalf("commits = %v, want [%s]", commits, head)
	}
}

func exportLegacyRepository(t *testing.T, fixture *exportFixture, id string) checkpoint.RepositorySnapshot {
	t.Helper()
	repository, err := checkpoint.CollectGitSnapshot(checkpoint.SystemGit{}, fixture.work, &checkpoint.GitCollectionSpec{
		ID:                  id,
		RelativeDestination: id,
		History:             checkpoint.GitHistoryModeDeltaFrom(fixture.base),
		OriginOverride:      nil,
	})
	requireNoError(t, err)
	repository.Metadata.BaseCommit = fixture.base
	return repository
}

// Hard-won: b5c722d: a legacy checkpoint's bundle was rebuilt through a scratch checkout, which needs origin and refuses several repositories.
func TestALegacyCheckpointExportsItsStoredBundleWithoutOriginOrACheckout(t *testing.T) {
	fixture := newExportFixture(t, true)
	record := stoppedExportSessionOf(t, &fixture, []checkpoint.RepositorySnapshot{
		exportLegacyRepository(t, &fixture, "project"),
		exportLegacyRepository(t, &fixture, "other"),
	})
	head := store.TestGit(fixture.work, []string{"rev-parse", "HEAD"})
	// The origin is gone, and the checkpoint holds two repositories.
	requireNoError(t, os.RemoveAll(filepath.Join(fixture.temp, "origin.git")))

	bundle, err := ExportCheckpointBundle(&record, core.ProcessExecutor{}, nil)
	requireNoError(t, err)
	if bundle.Repository != "project" {
		t.Fatalf("repository = %q", bundle.Repository)
	}
	commits, _ := importExportBundle(t, &fixture, bundle.Bytes)
	if !slices.Equal(commits, []string{head}) {
		t.Fatalf("commits = %v, want [%s]", commits, head)
	}
	// The patch still needs a checkout it cannot rebuild from two repositories.
	var refused CheckpointExportErrorRefused
	if _, err := ExportCheckpointPatch(&record, core.ProcessExecutor{}, nil); !errors.As(err, &refused) {
		t.Fatalf("err = %v", err)
	}

	// A legacy checkpoint with no commits is refused, not served empty.
	fixture = newExportFixture(t, false)
	record = stoppedExportSession(t, &fixture, exportLegacyRepository(t, &fixture, "project"))
	for _, tc := range []struct{ instance, prefix string }{{"", "mj"}, {"-work", "mj --instance=-work"}} {
		t.Setenv(core.InstanceEnv, tc.instance)
		_, err = ExportCheckpointBundle(&record, core.ProcessExecutor{}, nil)
		if !errors.As(err, &refused) {
			t.Fatalf("a checkpoint without commits has no bundle: %v", err)
		}
		if !strings.Contains(refused.Error(), tc.prefix+" export --kind patch") {
			t.Fatalf("%s", refused.Error())
		}
	}
}

// Commit and tag on the seed repository and on origin after the session
// was checkpointed, as other work on the default branch does.
func seedGainsACommitAndTag(t *testing.T, fixture *exportFixture) {
	t.Helper()
	exportWriteFile(t, filepath.Join(fixture.source, "later.txt"), []byte("later\n"))
	store.TestGit(fixture.source, []string{"add", "later.txt"})
	store.TestGit(fixture.source, []string{"commit", "-q", "-m", "later"})
	store.TestGit(fixture.source, []string{"tag", "post-suspend"})
	store.TestGit(fixture.source, []string{"push", "-q", "origin", "main", "post-suspend"})
}

// Bundling every branch and tag of the seeded scratch checkout would export
// what origin gained after the session stopped.
func TestABundleHoldsOnlyTheRefsTheSessionSavedNotWhatItsSeedGained(t *testing.T) {
	fixture := newExportFixture(t, true)
	record := stoppedExportSession(t, &fixture, exportOriginDeltaRepository(t, &fixture, fixture.base))
	head := store.TestGit(fixture.work, []string{"rev-parse", "HEAD"})
	seedGainsACommitAndTag(t, &fixture)

	// Seeded from the session's source repository, then from origin alone.
	for _, withSource := range []bool{true, false} {
		if withSource {
			managedExportRecord(&fixture, &record)
		} else {
			record.ManagedWorktree = nil
		}
		bundle, err := ExportCheckpointBundle(&record, core.ProcessExecutor{}, nil)
		requireNoError(t, err)
		commits, heads := importExportBundle(t, &fixture, bundle.Bytes)
		if !slices.Equal(commits, []string{head}) {
			t.Fatalf("seeded from source: %v: commits = %v, want [%s]", withSource, commits, head)
		}
		if strings.Contains(heads, "post-suspend") {
			t.Fatalf("%s", heads)
		}
		if !strings.Contains(heads, "refs/heads/feature/export") {
			t.Fatalf("%s", heads)
		}
		if strings.Contains(heads, "refs/heads/main") {
			t.Fatalf("%s", heads)
		}
	}
}

// A tag the seed gained after suspend must not make a session with no
// commits of its own look like it has a bundle to export.
func TestASessionWithNoCommitsIsRefusedABundleEvenWhenItsSeedGainedATag(t *testing.T) {
	fixture := newExportFixture(t, false)
	record := stoppedExportSession(t, &fixture, exportOriginDeltaRepository(t, &fixture, ""))
	managedExportRecord(&fixture, &record)
	seedGainsACommitAndTag(t, &fixture)

	_, err := ExportCheckpointBundle(&record, core.ProcessExecutor{}, nil)
	var refused CheckpointExportErrorRefused
	if !errors.As(err, &refused) {
		t.Fatalf("a session without commits has no bundle: %v", err)
	}
	if !strings.Contains(refused.Error(), "mj export --kind patch") {
		t.Fatalf("%s", refused.Error())
	}
}

func TestACheckpointThatCannotBeRebuiltIsRefusedWithAWayForward(t *testing.T) {
	fixture := newExportFixture(t, false)
	record := stoppedExportSession(t, &fixture, exportOriginDeltaRepository(t, &fixture, ""))
	refusal := func(record *core.SessionRecord) string {
		t.Helper()
		_, err := ExportCheckpointPatch(record, core.ProcessExecutor{}, nil)
		var refused CheckpointExportErrorRefused
		if !errors.As(err, &refused) {
			t.Fatalf("expected a refusal, got %v", err)
		}
		return refused.Error()
	}

	// A raw checkpoint with no origin can be exported only from its own
	// checkout. The daemon cannot tell here whether that checkout's target is
	// gone, so the refusal names no target and claims no checkout survived.
	originless := exportOriginDeltaRepository(t, &fixture, "")
	originless.Metadata.Origin = ""
	originless.OriginDeltaPack = nil
	originless.Metadata.OriginDelta.OriginURL = nil
	originlessRecord := stoppedExportSession(t, &fixture, originless)
	reason := refusal(&originlessRecord)
	if !strings.Contains(reason, "if that checkout still exists") {
		t.Fatalf("%s", reason)
	}
	for _, stale := range []string{"bundle", "stayed in place", "original target"} {
		if strings.Contains(reason, stale) {
			t.Fatalf("the refusal says %q: %s", stale, reason)
		}
	}
	// After a confirmed host loss the same sentence is still true.
	originlessRecord.PlacementLoss = core.SessionFailureTargetMissing
	if lost := refusal(&originlessRecord); lost != reason {
		t.Fatalf("after a host loss the refusal is %q, want %q", lost, reason)
	}

	// A suspend without a checkpoint leaves nothing to read.
	record.Checkpoint = nil
	reason = refusal(&record)
	if !strings.Contains(reason, "no checkpoint") {
		t.Fatalf("%s", reason)
	}
}

// Hard-won: #2517: a branch with no commit stopped the capture, and an export needs a HEAD that names a commit.
func TestAStoppedSessionOnABranchWithNoCommitExportsItsWork(t *testing.T) {
	fixture := newExportFixture(t, true)
	head := store.TestGit(fixture.work, []string{"rev-parse", "HEAD"})
	store.TestGit(fixture.work, []string{"checkout", "-q", "--orphan", "pages"})
	repository := exportOriginDeltaRepository(t, &fixture, "")
	if repository.Metadata.HeadCommit != "" {
		t.Fatalf("saved HEAD = %q, want none", repository.Metadata.HeadCommit)
	}
	record := stoppedExportSession(t, &fixture, repository)
	record.ManagedWorktree = nil

	patch, err := ExportCheckpointPatch(&record, core.ProcessExecutor{}, nil)
	requireNoError(t, err)
	empty := filepath.Join(fixture.temp, "empty")
	store.TestGit(fixture.temp, []string{"init", "-q", empty})
	exportWriteFile(t, filepath.Join(fixture.temp, "patch"), patch.Bytes)
	store.TestGit(empty, []string{"-c", "core.autocrlf=false", "apply", filepath.Join(fixture.temp, "patch")})
	for _, name := range []string{"both.txt", "committed.txt", "latin.txt"} {
		want, err := os.ReadFile(filepath.Join(fixture.work, name))
		requireNoError(t, err)
		if got, err := os.ReadFile(filepath.Join(empty, name)); err != nil || !bytes.Equal(got, want) {
			t.Fatalf("%s = %q, %v, want %q", name, got, err, want)
		}
	}

	bundle, err := ExportCheckpointBundle(&record, core.ProcessExecutor{}, nil)
	requireNoError(t, err)
	live, exportErr := checkpoint.SessionBundleBytes(checkpoint.SystemGit{}, fixture.work, &fixture.base, nil, false, nil)
	if exportErr != nil {
		t.Fatal(exportErr)
	}
	for _, data := range [][]byte{bundle.Bytes, live} {
		exportWriteFile(t, filepath.Join(fixture.temp, "bundle"), data)
		heads := store.TestGit(fixture.source, []string{"bundle", "list-heads", filepath.Join(fixture.temp, "bundle")})
		if !strings.Contains(heads, head+" refs/heads/feature/export") || strings.Contains(heads, "HEAD") {
			t.Fatalf("bundled refs = %s", heads)
		}
	}

	// A linked worktree bundles only its own branch, which has no commit here.
	lane := filepath.Join(fixture.temp, "lane")
	store.TestGit(fixture.work, []string{"worktree", "add", "-q", "--detach", lane, "feature/export"})
	store.TestGit(lane, []string{"checkout", "-q", "--orphan", "lane"})
	_, exportErr = checkpoint.SessionBundleBytes(checkpoint.SystemGit{}, lane, &fixture.base, nil, false, nil)
	var refused checkpoint.SessionExportErrorRefused
	if !errors.As(exportErr, &refused) || !strings.Contains(refused.Error(), "no commits beyond the session base") {
		t.Fatalf("bundle of a branch with no commit: %v", exportErr)
	}
}

// The commit disappears between checking its availability and resolving it for the diff.
type disappearingPatchBase struct{ core.ProcessExecutor }

func (e disappearingPatchBase) Execute(c *core.CommandSpec) (core.CommandOutput, error) {
	if i := slices.Index(c.Args, "rev-parse"); i >= 0 && len(c.Args) == i+4 && c.Args[i+1] == "--verify" && c.Args[i+2] == "--end-of-options" && strings.HasSuffix(c.Args[i+3], "^{commit}") {
		return core.CommandOutput{Status: 128}, nil
	}
	return e.ProcessExecutor.Execute(c)
}

func TestCheckpointPatchRefusesADisappearingBase(t *testing.T) {
	for _, name := range []string{"recorded", "saved HEAD"} {
		t.Run(name, func(t *testing.T) {
			f := newExportFixture(t, true)
			record := stoppedExportSession(t, &f, exportOriginDeltaRepository(t, &f, ""))
			if name == "recorded" {
				managedExportRecord(&f, &record)
			}
			_, err := ExportCheckpointPatch(&record, disappearingPatchBase{}, nil)
			var refused CheckpointExportErrorRefused
			var failed CheckpointExportErrorFailed
			if !errors.As(err, &refused) || errors.As(err, &failed) {
				t.Fatalf("want only a refusal, got %T: %v", err, err)
			}
			en, fr := refused.Words.English(), refused.Words.In(l10n.For("fr"))
			if !strings.Contains(en, "choose one with `mj diff --base <commit>`") || fr == en {
				t.Errorf("unexpected advice: %q / %q", en, fr)
			}
			for _, msg := range []string{en, fr} {
				if strings.Contains(msg, "mj-export-") || strings.Contains(msg, f.temp) {
					t.Errorf("local path in %q", msg)
				}
			}
		})
	}
}
