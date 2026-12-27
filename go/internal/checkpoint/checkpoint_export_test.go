// Port of mj-checkpoint/src/checkpoint/tests.rs: the export fixture and the
// export, staging and repository restore tests.

package checkpoint

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// checkpointFixture is a Codex session with one native rollout and one
// repository "app" with a base commit and an origin, exported to
// worker/source.hel.zip; it returns the spec and that output path.
func checkpointFixture(t testing.TB, temp string) (CheckpointExportSpec, string) {
	t.Helper()
	workerRoot := filepath.Join(temp, "worker")
	checkpointMkdirAll(t, workerRoot)
	harnessHome := filepath.Join(temp, "codex")
	native := filepath.Join(harnessHome, "sessions/2026/08/09")
	checkpointMkdirAll(t, native)
	checkpointWriteFile(t, filepath.Join(native, "rollout-"+checkpointTestNative+".jsonl"), []byte("native"))
	workspace := filepath.Join(temp, "workspace")
	repository := filepath.Join(workspace, "app")
	checkpointMkdirAll(t, repository)
	gitLine(repository, "init")
	gitLine(repository, "config", "user.email", "hel@example.test")
	gitLine(repository, "config", "user.name", "Hel Test")
	checkpointWriteFile(t, filepath.Join(repository, "README.md"), []byte("hello"))
	gitLine(repository, "add", ".")
	gitLine(repository, "commit", "-m", "base")
	gitLine(repository, "remote", "add", "origin", "https://github.com/example/app.git")
	base := gitLine(repository, "rev-parse", "HEAD")
	output := filepath.Join(workerRoot, "source.hel.zip")
	lastActivity := int64(1)
	title := "test"
	return CheckpointExportSpec{
		ProtocolVersion: CheckpointExportProtocolVersion,
		Session: core.SessionManifest{
			ID:              checkpointTestSession,
			Title:           "test",
			HarnessKind:     core.HarnessKindCodex,
			ProfileID:       "codex-1",
			NativeSessionID: checkpointTestNative,
			CreatedAt:       "2026-08-09T00:00:00Z",
			CheckpointedAt:  "2026-08-09T00:01:00Z",
			HelVersion:      "0.1.0",
			RelayVersion:    "0.1.0",
			AdapterVersion:  "test",
		},
		Target: core.TargetManifest{
			TemplateID: "local",
			TargetKind: "podman",
			Details:    map[string]string{},
		},
		Bundle: core.BundleManifest{
			ID:                "bundle",
			PrimaryRepository: "app",
		},
		RelayRoot:     workerRoot,
		HarnessHome:   harnessHome,
		WorkspaceRoot: workspace,
		Repositories: []CheckpointRepositorySpec{{
			ID:                  "app",
			RelativeDestination: "app",
			Capture:             CheckpointRepositoryCapture{Mode: CheckpointRepositoryCaptureDeltaFrom, BaseCommit: base},
		}},
		CanonicalSession: core.CanonicalSessionSnapshot{
			EventFrontier:       1,
			EventFrontierDigest: strings.Repeat("a", 64),
			Session: core.CanonicalSessionState{
				Execution:        core.CanonicalExecutionState{State: core.CanonicalExecutionStateIdle},
				LastActivityAtMs: &lastActivity,
				SessionTitle:     &title,
			},
			Transcript: []core.CanonicalTranscriptItem{{
				StableID:        "user-1",
				Position:        1,
				CreatedAtMs:     1,
				LastChangedAtMs: 1,
				Body: core.CanonicalTranscriptBodyUser{
					Content: []json.RawMessage{json.RawMessage(`{"type":"text","text":"hello"}`)},
				},
			}},
			QueuedPrompts: []core.CanonicalQueuedPrompt{{
				CommandID:  "queued-1",
				Kind:       core.CanonicalQueuedCommandKind{Kind: core.CanonicalQueuedCommandKindPrompt},
				Content:    []json.RawMessage{json.RawMessage(`{"type":"text","text":"next"}`)},
				QueuedAtMs: 2,
			}},
		},
		OutputPath: output,
	}, output
}

// cloneRepositorySpecs copies a spec's repository list so a test can change
// one entry without changing another spec that shares it.
func cloneRepositorySpecs(specs []CheckpointRepositorySpec) []CheckpointRepositorySpec {
	return slices.Clone(specs)
}

// noGit is a runner for a plain project folder, where any Git use is a bug,
// so it refuses to answer.
type noGit struct{ t testing.TB }

func (g noGit) Run(_ string, command *GitCommand) (GitOutput, error) {
	g.t.Fatalf("plain project directory ran git %q", command.Arguments)
	return GitOutput{}, nil
}

// A plain project folder is the user's own directory, not a checkout: the
// archive says so, captures nothing about it, and a restore never touches
// it.
func TestAPlainProjectDirectoryIsRecordedButNeverCapturedOrRestored(t *testing.T) {
	t.Parallel()
	temp := t.TempDir()
	spec, archivePath := checkpointFixture(t, temp)
	plain := filepath.Join(spec.WorkspaceRoot, "notes")
	checkpointMkdirAll(t, filepath.Join(plain, "drafts"))
	checkpointWriteFile(t, filepath.Join(plain, "todo.md"), []byte("# todo\n"))
	checkpointWriteFile(t, filepath.Join(plain, "drafts/one.md"), []byte("draft one\n"))
	spec.Repositories = []CheckpointRepositorySpec{{
		ID:                  "notes",
		RelativeDestination: "notes",
		Capture:             CheckpointRepositoryCapture{Mode: CheckpointRepositoryCapturePlainDirectory},
	}}
	spec.Bundle.PrimaryRepository = "notes"
	checkpointMust(ExportCheckpointWithGit(&spec, noGit{t}))(t)

	archive := checkpointMust(ReadArchiveVerified(archivePath))(t)
	if len(archive.Manifest.Repositories) != 1 {
		t.Fatalf("one repository was exported, not %d", len(archive.Manifest.Repositories))
	}
	repository := archive.Manifest.Repositories[0]
	if !repository.Metadata.PlainDirectory {
		t.Fatal("the repository is not recorded as a plain directory")
	}
	if !checkpointPathEqual(repository.Metadata.RelativeDestination, "notes") {
		t.Fatalf("destination = %s", repository.Metadata.RelativeDestination)
	}
	if repository.Metadata.HeadCommit != "" || repository.Metadata.Origin != "" || len(repository.Metadata.SavedRefs) != 0 {
		t.Fatalf("metadata = %+v", repository.Metadata)
	}
	for _, payload := range archive.Manifest.Payloads {
		switch payload.Role.Kind {
		case core.PayloadRoleGitBundle, core.PayloadRoleGitStagedPatch, core.PayloadRoleGitUnstagedPatch, core.PayloadRoleGitUntrackedTar:
			if payload.Size != 0 {
				t.Fatalf("a plain folder contributes no Git payload content: %+v", payload)
			}
		default:
		}
	}

	// The same persisted repository record must survive mirror synthesis.
	mirror := Manifest{
		RepositoriesCovered: []string{},
		PrimaryRepository:   nil,
		Files:               []ManifestFile{},
		WorkerFieldsOrdinal: 0,
		Trigger:             "test",
		Git:                 core.GitCaptureCaptured{},
		GitOrdinal:          nil,
		GitOrdinals:         map[string]uint64{},
		RetainedCheckouts:   map[string]string{},
		GitCaptureTimes:     &map[string]string{},
		HistoryOnly:         false,
		GitNotices:          []string{},
	}
	synthesized := checkpointMust(SynthesizeMirrorArchive(temp, &mirror, spec.CanonicalSession, spec.Session,
		spec.Target, spec.Bundle, []core.RepositoryMetadata{repository.Metadata}, nil, temp))(t)
	synthesizedArchive := checkpointMust(ReadArchiveVerified(synthesized.Path))(t)
	if !core.ValueEqual(synthesizedArchive.Manifest.Repositories[0].Metadata, repository.Metadata) {
		t.Fatalf("synthesized metadata = %+v, want %+v", synthesizedArchive.Manifest.Repositories[0].Metadata, repository.Metadata)
	}
	checkpointNoError(t, RestoreCheckpoint(&CheckpointRestoreSpec{
		ArchivePath:           synthesized.Path,
		WorkspaceRoot:         spec.WorkspaceRoot,
		ReportRoot:            nil,
		RelayRoot:             filepath.Join(temp, "mirror-relay"),
		HarnessHome:           filepath.Join(temp, "mirror-home"),
		RestoreRepositories:   true,
		RestoreNative:         true,
		QueuePolicy:           QueueRestorePolicyRestore,
		PrimaryRepositoryRoot: &plain,
	}, noGit{t}))

	// The user keeps working in the folder, and a restore must leave it
	// alone: no checkout, no overwrite, no removal of anything added since.
	checkpointWriteFile(t, filepath.Join(plain, "todo.md"), []byte("# todo\n\nnew work\n"))
	checkpointWriteFile(t, filepath.Join(plain, "later.md"), []byte("written later\n"))
	restoreRoot := filepath.Join(temp, "restore-workspace")
	checkpointMkdirAll(t, filepath.Join(restoreRoot, "notes"))
	checkpointWriteFile(t, filepath.Join(restoreRoot, "notes/todo.md"), checkpointReadFile(t, filepath.Join(plain, "todo.md")))
	checkpointNoError(t, RestoreRepositories(archivePath, restoreRoot, noGit{t}))
	if body := checkpointReadFile(t, filepath.Join(restoreRoot, "notes/todo.md")); string(body) != "# todo\n\nnew work\n" {
		t.Fatalf("todo = %q", body)
	}
	if checkpointExists(filepath.Join(restoreRoot, "notes/drafts")) {
		t.Fatal("the restore wrote into the plain folder")
	}
}

// appendAtEOF is a reader that appends to the file it reads when it reaches
// the end, as a harness can append just after a capture's stream reached
// EOF.
type appendAtEOF struct {
	source   *os.File
	path     string
	appended bool
}

func (r *appendAtEOF) Read(data []byte) (int, error) {
	count, err := r.source.Read(data)
	if count == 0 && !r.appended {
		r.appended = true
		file, openErr := os.OpenFile(r.path, os.O_APPEND|os.O_WRONLY, 0)
		if openErr != nil {
			return count, openErr
		}
		_, writeErr := file.Write([]byte("later harness bytes"))
		file.Close()
		if writeErr != nil {
			return count, writeErr
		}
	}
	return count, err
}

// appendDuringGit appends to a native file at the first Git command, as an
// asynchronous native write during repository collection does.
type appendDuringGit struct {
	path     string
	appended atomic.Bool
}

func (g *appendDuringGit) Run(repository string, command *GitCommand) (GitOutput, error) {
	if !g.appended.Swap(true) {
		file, err := os.OpenFile(g.path, os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			return GitOutput{}, err
		}
		_, err = file.Write([]byte("async native write during Git"))
		file.Close()
		if err != nil {
			return GitOutput{}, err
		}
	}
	return SystemGit{}.Run(repository, command)
}

// captureSpecFromExport is the capture spec for the same session, target and
// repositories as an export spec.
func captureSpecFromExport(spec *CheckpointExportSpec, stagePath string) CheckpointCaptureSpec {
	return CheckpointCaptureSpec{
		ProtocolVersion:  CheckpointStagingProtocolVersion,
		Session:          spec.Session,
		Target:           spec.Target,
		Bundle:           spec.Bundle,
		RelayRoot:        spec.RelayRoot,
		HarnessHome:      spec.HarnessHome,
		WorkspaceRoot:    spec.WorkspaceRoot,
		Repositories:     cloneRepositorySpecs(spec.Repositories),
		AllowEmptyNative: false,
		StagePath:        stagePath,
		RefreshExisting:  false,
	}
}

// Hard-won: 7d68f8bde: the staged copy must own its size when the live source changes at EOF.
func TestStagedCheckpointPreservesExportContentsAndDefersCanonicalHistory(t *testing.T) {
	t.Parallel()
	temp := t.TempDir()
	exportSpec, legacyPath := checkpointFixture(t, temp)
	largeNative := filepath.Join(exportSpec.HarnessHome, "sessions/2026/08/09/rollout-"+checkpointTestNative+".jsonl")
	checkpointWriteFile(t, largeNative, []byte(strings.Repeat("n", 128*1024)))
	// The same stream used by capture can reach EOF just before the harness
	// appends. Its result must describe the sealed destination, not the
	// source.
	source := checkpointMust(os.Open(largeNative))(t)
	copied := checkpointMust(writePrivateReader(temp, "owned-native-copy", &appendAtEOF{source: source, path: largeNative}, 0o600))(t)
	source.Close()
	if info := checkpointMust(os.Stat(filepath.Join(temp, "owned-native-copy")))(t); uint64(info.Size()) != copied {
		t.Fatalf("copied %d bytes, wrote %d", copied, info.Size())
	}
	if info := checkpointMust(os.Stat(largeNative))(t); uint64(info.Size()) <= copied {
		t.Fatal("the source did not grow")
	}
	captured := checkpointReadFile(t, largeNative)
	checkpointMust(ExportCheckpointWithGit(&exportSpec, &appendDuringGit{path: largeNative}))(t)
	legacy := checkpointMust(ReadArchiveVerified(exportSpec.OutputPath))(t)
	nativeIndex := slices.IndexFunc(legacy.Manifest.Payloads, func(payload core.PayloadDescriptor) bool {
		return payload.Role.Kind == core.PayloadRoleNativeArtifact
	})
	if nativeIndex < 0 {
		t.Fatal("the archive has no native artifact")
	}
	if payload := checkpointMust(legacy.Payload(&legacy.Manifest.Payloads[nativeIndex]))(t); string(payload) != string(captured) {
		t.Fatal("the archive holds native bytes written after the capture")
	}
	if info := checkpointMust(os.Stat(largeNative))(t); info.Size() <= int64(len(captured)) {
		t.Fatal("the source did not grow during Git")
	}
	checkpointWriteFile(t, largeNative, captured)

	reports := filepath.Join(exportSpec.WorkspaceRoot, core.ReportRootDir, "large-child")
	checkpointMkdirAll(t, reports)
	artifact := checkpointMust(os.Create(filepath.Join(reports, "build-artifact")))(t)
	checkpointNoError(t, artifact.Truncate(int64(core.MaxCheckpointReportBytes+1)))
	checkpointNoError(t, artifact.Close())

	stagePath := filepath.Join(exportSpec.RelayRoot, "checkpoint-stage-test")
	captureSpec := captureSpecFromExport(&exportSpec, stagePath)
	captureJSON := checkpointMust(json.Marshal(captureSpec))(t)
	if strings.Contains(string(captureJSON), "queued-1") {
		t.Fatal("canonical history crossed the barrier in the capture request")
	}
	capturedStage := checkpointMust(CaptureCheckpoint(&captureSpec, SystemGit{}))(t)
	if capturedStage.ReusedNative {
		t.Fatal("a fresh capture reused native history")
	}
	if capturedStage.OmittedReports.Files != 1 || capturedStage.OmittedReports.Bytes != core.MaxCheckpointReportBytes+1 {
		t.Fatalf("omitted reports = %+v", capturedStage.OmittedReports)
	}
	if capturedStage.NativeBytes < 128*1024 {
		t.Fatalf("native bytes = %d", capturedStage.NativeBytes)
	}
	if info, err := os.Stat(filepath.Join(stagePath, captureCheckpointStageManifest)); err != nil || !info.Mode().IsRegular() {
		t.Fatalf("stage manifest: %v", err)
	}
	nativeStage := filepath.Join(stagePath, "native/00000000")
	nativeStageModified := checkpointMust(os.Stat(nativeStage))(t).ModTime()
	refreshSpec := captureSpec
	refreshSpec.RefreshExisting = true
	refreshed := checkpointMust(CaptureCheckpoint(&refreshSpec, SystemGit{}))(t)
	if !refreshed.ReusedNative {
		t.Fatal("an unchanged prestage was recaptured")
	}
	if !reflect.DeepEqual(refreshed.OmittedReports, capturedStage.OmittedReports) {
		t.Fatalf("omitted reports = %+v, want %+v", refreshed.OmittedReports, capturedStage.OmittedReports)
	}
	if refreshed.NativeBytes != capturedStage.NativeBytes {
		t.Fatalf("native bytes = %d, want %d", refreshed.NativeBytes, capturedStage.NativeBytes)
	}
	if modified := checkpointMust(os.Stat(nativeStage))(t).ModTime(); !modified.Equal(nativeStageModified) {
		t.Fatal("barrier catch-up rewrote unchanged native history")
	}

	stagedPath := filepath.Join(exportSpec.RelayRoot, "staged.hel.zip")
	packSpec := CheckpointPackSpec{
		ProtocolVersion:  CheckpointStagingProtocolVersion,
		RelayRoot:        exportSpec.RelayRoot,
		StagePath:        stagePath,
		CanonicalSession: exportSpec.CanonicalSession,
		OutputPath:       stagedPath,
	}
	packed := checkpointMust(PackCheckpoint(&packSpec))(t)
	if packed.EventFrontier != exportSpec.CanonicalSession.EventFrontier {
		t.Fatalf("event frontier = %d", packed.EventFrontier)
	}
	if checkpointExists(stagePath) {
		t.Fatal("consumed stage was not removed")
	}

	legacy = checkpointMust(ReadArchiveVerified(legacyPath))(t)
	staged := checkpointMust(ReadArchiveVerified(stagedPath))(t)
	if !reflect.DeepEqual(staged.Manifest, legacy.Manifest) {
		t.Fatalf("staged manifest = %+v, want %+v", staged.Manifest, legacy.Manifest)
	}
	if !reflect.DeepEqual(staged.Payloads, legacy.Payloads) {
		t.Fatal("staged payloads differ from the export's")
	}
}

func TestLegacyCheckpointStreamsLargeRepositoryAndLinkedWorktreePayloads(t *testing.T) {
	t.Parallel()
	temp := t.TempDir()
	spec, _ := checkpointFixture(t, temp)
	repository := filepath.Join(spec.WorkspaceRoot, "app")
	origin := filepath.Join(temp, "origin.git")
	git(repository, "clone", "--bare", ".", origin)
	git(repository, "remote", "set-url", "origin", origin)

	// Incompressible binary data keeps both the bundle and binary patch
	// streams larger than a pipe buffer, including after Git compresses them.
	const size = 2 * 1024 * 1024
	seed := uint64(1588)
	data := func() []byte {
		bytes := make([]byte, size)
		for index := range bytes {
			seed ^= seed << 13
			seed ^= seed >> 7
			seed ^= seed << 17
			bytes[index] = byte(seed)
		}
		return bytes
	}
	committed := data()
	checkpointWriteFile(t, filepath.Join(repository, "binary"), committed)
	git(repository, "add", "binary")
	git(repository, "commit", "-m", "binary history")

	linked := filepath.Join(repository, "linked")
	git(repository, "worktree", "add", "--detach", "linked")
	type dirtyState struct{ staged, unstaged, untracked []byte }
	var dirty []dirtyState
	for _, worktree := range []string{repository, linked} {
		state := dirtyState{staged: data(), unstaged: data(), untracked: data()}
		checkpointWriteFile(t, filepath.Join(worktree, "binary"), state.staged)
		git(worktree, "add", "binary")
		checkpointWriteFile(t, filepath.Join(worktree, "binary"), state.unstaged)
		checkpointWriteFile(t, filepath.Join(worktree, "untracked"), state.untracked)
		dirty = append(dirty, state)
	}

	stagePath := filepath.Join(spec.RelayRoot, "checkpoint-stage-stream")
	captured := checkpointMust(CaptureCheckpoint(&CheckpointCaptureSpec{
		ProtocolVersion:   CheckpointStagingProtocolVersion,
		Session:           spec.Session,
		Target:            spec.Target,
		Bundle:            spec.Bundle,
		RelayRoot:         spec.RelayRoot,
		HarnessHome:       spec.HarnessHome,
		WorkspaceRoot:     spec.WorkspaceRoot,
		Repositories:      cloneRepositorySpecs(spec.Repositories),
		ReportDirectories: nil,
		AllowEmptyNative:  false,
		StagePath:         stagePath,
		RefreshExisting:   false,
	}, SystemGit{}))(t)
	var stagedManifest checkpointStageManifest
	checkpointNoError(t, json.Unmarshal(checkpointReadFile(t, filepath.Join(stagePath, captureCheckpointStageManifest)), &stagedManifest))
	repositories := checkpointMust(readSealedCheckpointRepositories(stagePath, stagedManifest.Repositories))(t)
	snapshot := &repositories[0]
	worktree := &snapshot.LinkedWorktrees[0]
	var payloadBytes uint64
	for _, payload := range []stagedPayload{
		snapshot.CommittedBundle,
		snapshot.StagedPatch,
		snapshot.UnstagedPatch,
		snapshot.UntrackedTar,
		worktree.StagedPatch,
		worktree.UnstagedPatch,
		worktree.UntrackedTar,
	} {
		if payload.file == nil {
			t.Fatal("repository payload was buffered in memory")
		}
		path := *payload.file
		if !checkpointPathStartsWith(path, stagePath) {
			t.Fatalf("%s is outside the stage %s", path, stagePath)
		}
		payloadSize := checkpointMust(repositoryPayloadSize(payload))(t)
		if payloadSize < size {
			t.Fatalf("%s contains only %d bytes", path, payloadSize)
		}
		payloadBytes += payloadSize
	}
	if captured.RepositoryBytes != payloadBytes {
		t.Fatalf("repository bytes = %d, want %d", captured.RepositoryBytes, payloadBytes)
	}

	atomicPath := filepath.Join(spec.RelayRoot, "atomic.hel.zip")
	nativeArtifacts := make([]core.NativeArtifact, 0, len(stagedManifest.NativeArtifacts))
	for _, artifact := range stagedManifest.NativeArtifacts {
		nativeArtifacts = append(nativeArtifacts, core.NativeArtifact{
			RelativePath: artifact.RelativePath,
			Data:         core.NativeArtifactDataFile(filepath.Join(stagePath, artifact.BodyPath)),
			Mode:         artifact.Mode,
		})
	}
	atomic := checkpointMust(writeArchiveAtomicWithPayloads(atomicPath, &ArchiveInputOf[stagedPayload]{
		Session:          stagedManifest.Session,
		Target:           stagedManifest.Target,
		Bundle:           stagedManifest.Bundle,
		CanonicalSession: spec.CanonicalSession,
		NativeArtifacts:  nativeArtifacts,
		Repositories:     repositories,
	}))(t)
	checkpointMust(PackCheckpoint(&CheckpointPackSpec{
		ProtocolVersion:  CheckpointStagingProtocolVersion,
		RelayRoot:        spec.RelayRoot,
		StagePath:        stagePath,
		CanonicalSession: spec.CanonicalSession,
		OutputPath:       spec.OutputPath,
	}))(t)
	if checkpointExists(stagePath) {
		t.Fatal("consumed stage was not removed")
	}
	verified := checkpointMust(VerifyArchiveStreaming(spec.OutputPath))(t)
	if !reflect.DeepEqual(verified.Manifest, atomic.Manifest) {
		t.Fatalf("packed manifest = %+v, want %+v", verified.Manifest, atomic.Manifest)
	}

	restoredRoot := filepath.Join(temp, "restored")
	checkpointNoError(t, os.Mkdir(restoredRoot, 0o777))
	git(restoredRoot, "clone", origin, "app")
	checkpointNoError(t, RestoreCheckpoint(&CheckpointRestoreSpec{
		ReportRoot:            nil,
		ArchivePath:           spec.OutputPath,
		WorkspaceRoot:         restoredRoot,
		RelayRoot:             filepath.Join(temp, "restored-relay"),
		HarnessHome:           filepath.Join(temp, "restored-home"),
		RestoreRepositories:   true,
		RestoreNative:         false,
		QueuePolicy:           QueueRestorePolicyDiscard,
		PrimaryRepositoryRoot: nil,
	}, SystemGit{}))
	for index, name := range []string{"app", "app/linked"} {
		path := filepath.Join(restoredRoot, name)
		readGit := func(revision string) []byte {
			output := checkpointMust(SystemGit{}.Run(path, &GitCommand{Arguments: []string{"show", revision}}))(t)
			if output.Status != 0 {
				t.Fatalf("git show %s in %s: status %d", revision, name, output.Status)
			}
			return output.Stdout
		}
		if !slices.Equal(readGit("HEAD:binary"), committed) {
			t.Fatalf("%s commit changed", name)
		}
		if !slices.Equal(readGit(":binary"), dirty[index].staged) {
			t.Fatalf("%s index changed", name)
		}
		if !slices.Equal(checkpointReadFile(t, filepath.Join(path, "binary")), dirty[index].unstaged) {
			t.Fatalf("%s edit changed", name)
		}
		if !slices.Equal(checkpointReadFile(t, filepath.Join(path, "untracked")), dirty[index].untracked) {
			t.Fatalf("%s untracked file changed", name)
		}
	}
}

func TestPrestageCatchUpRecapturesNativeHistoryThatChangedBeforeTheBarrier(t *testing.T) {
	t.Parallel()
	temp := t.TempDir()
	exportSpec, _ := checkpointFixture(t, temp)
	captureSpec := captureSpecFromExport(&exportSpec, filepath.Join(exportSpec.RelayRoot, "checkpoint-stage-test"))
	first := checkpointMust(CaptureCheckpoint(&captureSpec, SystemGit{}))(t)
	if first.ReusedNative {
		t.Fatal("a fresh capture reused native history")
	}
	rollout := filepath.Join(captureSpec.HarnessHome, "sessions/2026/08/09/rollout-"+checkpointTestNative+".jsonl")
	checkpointWriteFile(t, rollout, []byte("native changed before barrier"))

	captureSpec.RefreshExisting = true
	refreshed := checkpointMust(CaptureCheckpoint(&captureSpec, SystemGit{}))(t)
	if refreshed.ReusedNative {
		t.Fatal("a changed prestage was reused")
	}
	if refreshed.NativeBytes <= first.NativeBytes {
		t.Fatalf("native bytes = %d, first = %d", refreshed.NativeBytes, first.NativeBytes)
	}
}

func TestCheckpointPackagingThroughput(t *testing.T) {
	t.Parallel()
	source := os.Getenv("MJ_CHECKPOINT_BENCH_ARCHIVE")
	if source == "" {
		t.Skip("timing measurement against MJ_CHECKPOINT_BENCH_ARCHIVE")
	}
	readStarted := time.Now()
	archive := checkpointMust(ReadArchiveVerified(source))(t)
	canonicalSession := checkpointMust(archive.CanonicalSession())(t)
	var nativeArtifacts []core.NativeArtifact
	for i := range archive.Manifest.Payloads {
		descriptor := &archive.Manifest.Payloads[i]
		if descriptor.Role.Kind != core.PayloadRoleNativeArtifact {
			continue
		}
		nativeArtifacts = append(nativeArtifacts, core.NativeArtifact{
			RelativePath: descriptor.Role.RelativePath,
			Data:         core.NativeArtifactDataBytes(slices.Clone(checkpointMust(archive.Payload(descriptor))(t))),
			Mode:         descriptor.Mode,
		})
	}
	repositories := make([]RepositorySnapshot, 0, len(archive.Manifest.Repositories))
	for i := range archive.Manifest.Repositories {
		repositories = append(repositories, checkpointMust(archivedRepositorySnapshot(&archive, &archive.Manifest.Repositories[i]))(t))
	}
	var payloadBytes uint64
	for i := range nativeArtifacts {
		payloadBytes += checkpointMust(nativeArtifacts[i].Size())(t)
	}
	for _, repository := range repositories {
		payloadBytes += uint64(len(repository.CommittedBundle) + len(repository.StagedPatch) +
			len(repository.UnstagedPatch) + len(repository.UntrackedTar))
	}
	payloadBytes += uint64(len(checkpointMust(json.Marshal(canonicalSession))(t)))
	readElapsed := time.Since(readStarted)
	stageFixture := t.TempDir()
	relayRoot := filepath.Join(stageFixture, "worker")
	harnessHome := filepath.Join(stageFixture, "harness")
	workspaceRoot := filepath.Join(stageFixture, "workspace")
	repositoryRoot := filepath.Join(workspaceRoot, "app")
	checkpointMkdirAll(t, relayRoot)
	checkpointMkdirAll(t, harnessHome)
	checkpointMkdirAll(t, repositoryRoot)
	for i := range nativeArtifacts {
		artifact := &nativeArtifacts[i]
		checkpointNoError(t, writePrivateFile(harnessHome, artifact.RelativePath,
			checkpointMust(core.NativeArtifactDataBytesOf(artifact.Data))(t), artifact.Mode))
	}
	gitLine(repositoryRoot, "init")
	gitLine(repositoryRoot, "config", "user.email", "hel@example.test")
	gitLine(repositoryRoot, "config", "user.name", "Hel Test")
	checkpointWriteFile(t, filepath.Join(repositoryRoot, "README.md"), []byte("benchmark"))
	gitLine(repositoryRoot, "add", ".")
	gitLine(repositoryRoot, "commit", "-m", "benchmark")
	captureSpec := CheckpointCaptureSpec{
		ProtocolVersion: CheckpointStagingProtocolVersion,
		Session:         archive.Manifest.Session,
		Target:          archive.Manifest.Target,
		Bundle:          archive.Manifest.Bundle,
		RelayRoot:       relayRoot,
		HarnessHome:     harnessHome,
		WorkspaceRoot:   workspaceRoot,
		Repositories: []CheckpointRepositorySpec{{
			ID:                  "app",
			RelativeDestination: "app",
			Capture:             CheckpointRepositoryCapture{Mode: CheckpointRepositoryCaptureMetadataOnly},
		}},
		AllowEmptyNative: false,
		StagePath:        filepath.Join(stageFixture, "worker/checkpoint-stage"),
		RefreshExisting:  false,
	}
	prestageStarted := time.Now()
	checkpointMust(CaptureCheckpoint(&captureSpec, SystemGit{}))(t)
	prestageElapsed := time.Since(prestageStarted)
	catchUpStarted := time.Now()
	catchUp := captureSpec
	catchUp.RefreshExisting = true
	checkpointMust(CaptureCheckpoint(&catchUp, SystemGit{}))(t)
	catchUpElapsed := time.Since(catchUpStarted)
	output := filepath.Join(t.TempDir(), "benchmark.hel.zip")
	packStarted := time.Now()
	checkpointMust(WriteArchiveHashed(output, &ArchiveInput{
		Session:          archive.Manifest.Session,
		Target:           archive.Manifest.Target,
		Bundle:           archive.Manifest.Bundle,
		CanonicalSession: canonicalSession,
		NativeArtifacts:  nativeArtifacts,
		Repositories:     repositories,
	}))(t)
	fmt.Fprintf(os.Stderr, "checkpoint benchmark: payload_bytes=%d read_ms=%d prestage_ms=%d catch_up_ms=%d pack_ms=%d\n",
		payloadBytes, readElapsed.Milliseconds(), prestageElapsed.Milliseconds(), catchUpElapsed.Milliseconds(), time.Since(packStarted).Milliseconds())
}

func TestCodexRootArchiveThroughput(t *testing.T) {
	t.Parallel()
	const baselineMs = 46_124
	source := os.Getenv("MJ_CHECKPOINT_BENCH_ARCHIVE")
	harnessHome := os.Getenv("MJ_CHECKPOINT_BENCH_HARNESS_HOME")
	if source == "" || harnessHome == "" {
		t.Skip("timing measurement against a real Codex archive and harness home")
	}
	metadata := checkpointMust(VerifyArchiveStreaming(source))(t)
	if metadata.Manifest.Session.HarnessKind != core.HarnessKindCodex {
		t.Fatalf("harness = %s", metadata.Manifest.Session.HarnessKind)
	}
	for _, payload := range metadata.Manifest.Payloads {
		switch payload.Role.Kind {
		case core.PayloadRoleGitBundle, core.PayloadRoleGitStagedPatch, core.PayloadRoleGitUnstagedPatch, core.PayloadRoleGitUntrackedTar:
			if payload.Size != 0 {
				t.Fatal("benchmark source must use metadata-only repository capture")
			}
		default:
		}
	}

	// Prime the persistent negative verdicts exactly as a prior checkpoint
	// does. The timed run models the repeat-checkpoint path.
	nativeSessionID := metadata.Manifest.Session.NativeSessionID
	scanCache := codexScanCacheEmpty(nativeSessionID)
	warm := checkpointMust(collectNativeArtifactsCached(core.HarnessKindCodex, harnessHome, nativeSessionID, false, &scanCache))(t)
	if len(warm) != 1 {
		t.Fatalf("benchmark must capture only the root rollout, captured %d", len(warm))
	}

	outputDirectory := checkpointMust(os.MkdirTemp(filepath.Dir(source), ".tmp*"))(t)
	defer os.RemoveAll(outputDirectory)
	output := filepath.Join(outputDirectory, "export.hel.zip")
	installed := filepath.Join(outputDirectory, "installed.hel.zip")
	started := time.Now()
	collectStarted := time.Now()
	nativeArtifacts := checkpointMust(collectNativeArtifactsCached(core.HarnessKindCodex, harnessHome, nativeSessionID, false, &scanCache))(t)
	var nativeBytes uint64
	for i := range nativeArtifacts {
		nativeBytes += checkpointMust(nativeArtifacts[i].Size())(t)
	}
	collectMs := time.Since(collectStarted).Milliseconds()
	repositories := make([]RepositorySnapshot, 0, len(metadata.Manifest.Repositories))
	for _, repository := range metadata.Manifest.Repositories {
		repositories = append(repositories, RepositorySnapshot{
			Metadata:        repository.Metadata,
			CommittedBundle: []byte{},
			StagedPatch:     []byte{},
			UnstagedPatch:   []byte{},
			UntrackedTar:    []byte{},
			LinkedWorktrees: []LinkedWorktreeSnapshot{},
		})
	}
	archiveStarted := time.Now()
	sha := checkpointMust(WriteArchiveHashedBorrowed(output, &metadata.Manifest.Session, &metadata.Manifest.Target,
		&metadata.Manifest.Bundle, &metadata.CanonicalSession, nativeArtifacts, repositories))(t)
	archiveMs := time.Since(archiveStarted).Milliseconds()
	copyStarted := time.Now()
	checkpointWriteFile(t, installed, checkpointReadFile(t, output))
	copyMs := time.Since(copyStarted).Milliseconds()
	checksumStarted := time.Now()
	installedSha := checkpointMust(CheckpointSha256(installed))(t)
	checksumMs := time.Since(checksumStarted).Milliseconds()
	totalMs := time.Since(started).Milliseconds()
	if installedSha != sha {
		t.Fatalf("installed digest %s, exported %s", installedSha, sha)
	}
	fmt.Fprintf(os.Stderr, "Codex root archive benchmark: native_bytes=%d archive_bytes=%d collect_ms=%d archive_ms=%d copy_ms=%d checksum_ms=%d total_ms=%d target_ms=%d\n",
		nativeBytes, checkpointMust(os.Stat(installed))(t).Size(), collectMs, archiveMs, copyMs, checksumMs, totalMs, baselineMs/10)
	if totalMs > baselineMs/10 {
		t.Fatalf("root-only repeat export took %dms; 10x target is %dms", totalMs, baselineMs/10)
	}
}

func TestCheckpointCollectsTheConfiguredMemoryReplicaForNonClaudeHarnesses(t *testing.T) {
	t.Parallel()
	temp := t.TempDir()
	spec, _ := checkpointFixture(t, temp)
	memoryRoot := filepath.Join(spec.HarnessHome, "projects/replica/memory")
	checkpointMkdirAll(t, memoryRoot)
	checkpointWriteFile(t, filepath.Join(memoryRoot, "MEMORY.md"), []byte("remember this"))
	baseline := filepath.Join(spec.HarnessHome, "projects/replica/.hel-memory-baseline")
	checkpointMkdirAll(t, filepath.Join(baseline, "nested"))
	baselineBody := strings.Repeat("baseline before unsynced edit\n", 4096)
	checkpointWriteFile(t, filepath.Join(baseline, "nested/note.md"), []byte(baselineBody))
	record := `{"base":{"files":{}},"base_version":null,"handout":null,"incoming":null}`
	checkpointWriteFile(t, filepath.Join(baseline, ".hel-memory-record.json"), []byte(record))
	native := checkpointTestNative
	launch := core.WorkerLaunchConfig{
		CPUAccounting:         core.CpuAccountingModeProcessTree,
		SessionID:             checkpointTestSession,
		Harness:               core.HarnessKindCodex,
		HarnessHome:           spec.HarnessHome,
		BridgeCommand:         "codex-acp",
		BridgeArgs:            []string{},
		HarnessRuntime:        core.HarnessRuntimePolicyAmbient,
		Environment:           map[string]string{},
		Cwd:                   filepath.Join(spec.WorkspaceRoot, "app"),
		AdditionalDirectories: []string{},
		NativeSessionID:       &native,
		Subagents:             core.SubagentPolicy{Mode: core.SubagentPolicyNative},
		AgentMailboxesEnabled: true,
		SubtleSubagents:       true,
		ReviewTrigger:         core.ReviewTriggerOff,
		ProjectMemory: &core.ProjectMemoryLaunchConfig{
			ProjectKey:      "project",
			Root:            memoryRoot,
			BaselineRoot:    filepath.Join(spec.HarnessHome, "projects/replica/.hel-memory-baseline"),
			RepositoryRoots: map[string]string{},
			MCPDelivery:     core.ProjectMemoryMcpDeliveryAcp,
		},
		ExecutionPolicy:      core.ExecutionPolicyUnconstrained,
		ClaudePermissionMode: core.ClaudePermissionModeAuto,
		MjolnirGuardian:      true,
	}
	checkpointNoError(t, launch.Write(filepath.Join(spec.RelayRoot, "launch.json")))

	artifacts := checkpointMust(collectCheckpointNativeArtifacts(&spec.Session, spec.RelayRoot, spec.HarnessHome,
		spec.WorkspaceRoot, nil, false, noNativeCheckpointState{}))(t)
	if !slices.ContainsFunc(artifacts, func(artifact core.NativeArtifact) bool {
		return checkpointPathEqual(artifact.RelativePath, "projects/replica/memory/MEMORY.md") &&
			string(artifactBytes(t, &artifact)) == "remember this"
	}) {
		t.Fatalf("artifacts = %v", artifactPaths(artifacts))
	}
	checkpointMust(ExportCheckpoint(&spec))(t)
	readText := func(path string) string { return string(checkpointReadFile(t, path)) }
	restored := filepath.Join(temp, "restored-home")
	checkpointNoError(t, RestoreCheckpoint(&CheckpointRestoreSpec{
		ReportRoot:            nil,
		ArchivePath:           spec.OutputPath,
		WorkspaceRoot:         spec.WorkspaceRoot,
		RelayRoot:             filepath.Join(temp, "restored-relay"),
		HarnessHome:           restored,
		RestoreRepositories:   false,
		RestoreNative:         true,
		QueuePolicy:           QueueRestorePolicyRestore,
		PrimaryRepositoryRoot: nil,
	}, SystemGit{}))
	if got := readText(filepath.Join(restored, "projects/replica/.hel-memory-baseline/nested/note.md")); got != baselineBody {
		t.Fatalf("restored baseline %q", got)
	}
	if got := readText(filepath.Join(restored, "projects/replica/memory/MEMORY.md")); got != "remember this" {
		t.Fatalf("restored replica %q", got)
	}
	// A cross-harness resume discards native history, but memory still belongs
	// to the session and must come from the archived replica and baseline.
	crossHome := filepath.Join(temp, "cross-harness-home")
	crossRelay := filepath.Join(temp, "cross-harness-relay")
	checkpointMkdirAll(t, crossRelay)
	crossLaunch := checkpointMust(core.WorkerLaunchConfigRead(filepath.Join(spec.RelayRoot, "launch.json")))(t)
	crossLaunch.ProjectMemory.Root = filepath.Join(crossHome, "projects/replica/memory")
	crossLaunch.ProjectMemory.BaselineRoot = filepath.Join(crossHome, "projects/replica/.hel-memory-baseline")
	// A fenced root still contains the source settings until publication.
	checkpointNoError(t, launch.Write(filepath.Join(crossRelay, core.FencedWorkerSettingsFile)))
	checkpointNoError(t, launch.Write(filepath.Join(crossRelay, "launch.json")))
	if runtime.GOOS != "windows" {
		// Model the installed fenced worker's read-launch response.
		checkpointNoError(t, os.WriteFile(filepath.Join(crossRelay, "hel"), []byte(`#!/bin/sh
printf '%s' '{"revision":1}'
`), 0o700))
	}
	destinationSettings := checkpointMust(json.Marshal(crossLaunch))(t)
	destinationMemory := checkpointMust(DestinationMemoryFromSettings(destinationSettings))(t)
	checkpointNoError(t, RestoreCheckpoint(&CheckpointRestoreSpec{
		ReportRoot:            nil,
		ArchivePath:           spec.OutputPath,
		WorkspaceRoot:         spec.WorkspaceRoot,
		RelayRoot:             crossRelay,
		DestinationMemory:     destinationMemory,
		HarnessHome:           crossHome,
		RestoreRepositories:   false,
		RestoreNative:         false,
		QueuePolicy:           QueueRestorePolicyRestore,
		PrimaryRepositoryRoot: nil,
	}, SystemGit{}))
	if got := readText(filepath.Join(crossHome, "projects/replica/memory/MEMORY.md")); got != "remember this" {
		t.Fatalf("cross-harness replica %q", got)
	}
	if got := readText(filepath.Join(crossHome, "projects/replica/.hel-memory-baseline/nested/note.md")); got != baselineBody {
		t.Fatalf("cross-harness baseline %q", got)
	}
	if got := readText(filepath.Join(crossHome, "projects/replica/.hel-memory-baseline/.hel-memory-record.json")); got != record {
		t.Fatalf("cross-harness record %q", got)
	}

	// Claude remaps project directories for native history. The private memory
	// slug must remain stable instead of being remapped to the workspace slug.
	spec.Session.HarnessKind = core.HarnessKindClaude
	transcript := filepath.Join(spec.HarnessHome, "projects/old/"+checkpointTestNative+".jsonl")
	checkpointMkdirAll(t, filepath.Dir(transcript))
	checkpointWriteFile(t, transcript, []byte("transcript"))
	spec.OutputPath = filepath.Join(spec.RelayRoot, "claude-memory.zip")
	checkpointMust(ExportCheckpoint(&spec))(t)
	claudeHome := filepath.Join(temp, "claude-restored-home")
	claudeRelay := filepath.Join(temp, "claude-restored-relay")
	checkpointMkdirAll(t, claudeRelay)
	claudeLaunch := checkpointMust(core.WorkerLaunchConfigRead(filepath.Join(spec.RelayRoot, "launch.json")))(t)
	claudeLaunch.ProjectMemory.Root = filepath.Join(claudeHome, "projects/replica/memory")
	claudeLaunch.ProjectMemory.BaselineRoot = filepath.Join(claudeHome, "projects/replica/.hel-memory-baseline")
	checkpointNoError(t, claudeLaunch.Write(filepath.Join(claudeRelay, "launch.json")))
	checkpointNoError(t, RestoreCheckpoint(&CheckpointRestoreSpec{
		ReportRoot:            nil,
		ArchivePath:           spec.OutputPath,
		WorkspaceRoot:         spec.WorkspaceRoot,
		RelayRoot:             claudeRelay,
		HarnessHome:           claudeHome,
		RestoreRepositories:   false,
		RestoreNative:         true,
		QueuePolicy:           QueueRestorePolicyRestore,
		PrimaryRepositoryRoot: nil,
	}, SystemGit{}))
	if got := readText(filepath.Join(claudeHome, "projects/replica/memory/MEMORY.md")); got != "remember this" {
		t.Fatalf("Claude replica %q", got)
	}
	if got := readText(filepath.Join(claudeHome, "projects/replica/.hel-memory-baseline/nested/note.md")); got != baselineBody {
		t.Fatalf("Claude baseline %q", got)
	}
	spec.Session.HarnessKind = core.HarnessKindCodex

	// The archive has only file entries. Empty roots must survive as roots,
	// including an empty replica that represents a deletion of the last note.
	for _, emptyReplica := range []bool{true, false} {
		replica := filepath.Join(spec.HarnessHome, "projects/replica/memory")
		for _, root := range []string{replica, baseline} {
			checkpointNoError(t, os.RemoveAll(root))
			checkpointMkdirAll(t, root)
		}
		nonempty := replica
		if emptyReplica {
			nonempty = baseline
		}
		checkpointWriteFile(t, filepath.Join(nonempty, "note.md"), []byte(baselineBody))
		spec.OutputPath = filepath.Join(spec.RelayRoot, fmt.Sprintf("empty-%t.zip", emptyReplica))
		checkpointMust(ExportCheckpoint(&spec))(t)
		home := filepath.Join(temp, fmt.Sprintf("restored-%t", emptyReplica))
		checkpointNoError(t, RestoreCheckpoint(&CheckpointRestoreSpec{
			ReportRoot:            nil,
			ArchivePath:           spec.OutputPath,
			WorkspaceRoot:         spec.WorkspaceRoot,
			RelayRoot:             filepath.Join(temp, fmt.Sprintf("relay-%t", emptyReplica)),
			HarnessHome:           home,
			RestoreRepositories:   false,
			RestoreNative:         true,
			QueuePolicy:           QueueRestorePolicyRestore,
			PrimaryRepositoryRoot: nil,
		}, SystemGit{}))
		restoredReplica := filepath.Join(home, "projects/replica/memory")
		restoredBaseline := filepath.Join(home, "projects/replica/.hel-memory-baseline")
		if !checkpointIsDir(restoredReplica) || !checkpointIsDir(restoredBaseline) {
			t.Fatalf("empty replica %t: a root did not survive", emptyReplica)
		}
		replicaStore := core.NewProjectMemoryStore(restoredReplica)
		replicaTree := checkpointMust(replicaStore.Snapshot())(t)
		baselineStore := core.NewProjectMemoryStore(restoredBaseline)
		baselineTree := checkpointMust(baselineStore.Snapshot())(t)
		if replicaTree.IsEmpty() != emptyReplica {
			t.Fatalf("empty replica %t: replica empty %t", emptyReplica, replicaTree.IsEmpty())
		}
		if baselineTree.IsEmpty() != !emptyReplica {
			t.Fatalf("empty replica %t: baseline empty %t", emptyReplica, baselineTree.IsEmpty())
		}
	}
}

func TestCheckpointCollectsMemoryFromALegacyWorkerLaunchConfig(t *testing.T) {
	t.Parallel()
	temp := t.TempDir()
	spec, _ := checkpointFixture(t, temp)
	memoryRoot := filepath.Join(spec.HarnessHome, "projects/replica/memory")
	checkpointMkdirAll(t, memoryRoot)
	checkpointWriteFile(t, filepath.Join(memoryRoot, "MEMORY.md"), []byte("legacy memory"))
	legacyLaunch := map[string]any{
		"session_id":        checkpointTestSession,
		"harness":           "codex",
		"bridge_command":    "codex-acp",
		"bridge_args":       []any{},
		"environment":       map[string]any{},
		"cwd":               filepath.Join(spec.WorkspaceRoot, "app"),
		"native_session_id": checkpointTestNative,
		"project_memory": map[string]any{
			"project_key":      "project",
			"root":             memoryRoot,
			"baseline_root":    filepath.Join(spec.HarnessHome, "projects/replica/.hel-memory-baseline"),
			"repository_roots": map[string]any{},
		},
		"force_unrestricted_mode": true,
	}
	checkpointWriteFile(t, filepath.Join(spec.RelayRoot, "launch.json"), checkpointMust(json.MarshalIndent(legacyLaunch, "", "  "))(t))

	artifacts := checkpointMust(collectCheckpointNativeArtifacts(&spec.Session, spec.RelayRoot, spec.HarnessHome,
		spec.WorkspaceRoot, nil, false, noNativeCheckpointState{}))(t)

	if !slices.ContainsFunc(artifacts, func(artifact core.NativeArtifact) bool {
		return checkpointPathEqual(artifact.RelativePath, "projects/replica/memory/MEMORY.md") &&
			string(artifactBytes(t, &artifact)) == "legacy memory"
	}) {
		t.Fatalf("artifacts = %v", artifactPaths(artifacts))
	}
}

func TestProjectMemoryReplicaAcceptsAnSSHHomeRelativePath(t *testing.T) {
	t.Parallel()
	relative := ".local/share/hel/profiles/session/projects/replica/memory"
	home, ok := core.UserHome()
	if !ok {
		t.Fatal("the test has no home directory")
	}

	if resolved := checkpointMust(resolveHomeRelativeTargetPath(relative))(t); !checkpointPathEqual(resolved, core.Join(home, relative)) {
		t.Fatalf("resolved = %s", resolved)
	}
	if _, err := resolveHomeRelativeTargetPath("../memory"); err == nil {
		t.Fatal("a parent traversal resolved")
	}
}

func TestCheckpointsCollectMemoryThroughALegacyWorkerProfileLink(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("unix symlinks")
	}
	for _, statesHome := range []bool{true, false} {
		temp := t.TempDir()
		spec, _ := checkpointFixture(t, temp)
		installedHome := spec.HarnessHome
		memory := filepath.Join(installedHome, "projects/legacy/memory")
		checkpointMkdirAll(t, memory)
		body := strings.Repeat("legacy memory survives upgrade\n", 4096)
		if len(body) <= 64*1024 {
			t.Fatal("the memory must be larger than a pipe buffer")
		}
		checkpointWriteFile(t, filepath.Join(memory, "MEMORY.md"), []byte(body))
		launch := map[string]any{
			"harness":                 "codex",
			"environment":             map[string]any{"CODEX_HOME": installedHome},
			"project_memory":          map[string]any{"root": memory},
			"force_unrestricted_mode": true,
		}
		if statesHome {
			launch["harness_home"] = installedHome
		}
		checkpointWriteFile(t, filepath.Join(spec.RelayRoot, "launch.json"), checkpointMust(json.Marshal(launch))(t))
		spec.HarnessHome = filepath.Join(spec.RelayRoot, "profile")
		checkpointNoError(t, os.Symlink(installedHome, spec.HarnessHome))

		checkpointMust(ExportCheckpoint(&spec))(t)
		legacy := checkpointMust(ReadArchiveVerified(spec.OutputPath))(t)
		if !slices.ContainsFunc(legacy.Manifest.Payloads, func(descriptor core.PayloadDescriptor) bool {
			return descriptor.Role.Kind == core.PayloadRoleNativeArtifact &&
				checkpointPathEqual(descriptor.Role.RelativePath, "projects/legacy/memory/MEMORY.md") &&
				string(checkpointMust(legacy.Payload(&descriptor))(t)) == body
		}) {
			t.Fatalf("states home %v: the memory is missing from the archive", statesHome)
		}

		stagePath := filepath.Join(spec.RelayRoot, "checkpoint-stage")
		captureSpec := captureSpecFromExport(&spec, stagePath)
		checkpointMust(CaptureCheckpoint(&captureSpec, SystemGit{}))(t)
		packedPath := filepath.Join(spec.RelayRoot, "packed.zip")
		checkpointMust(PackCheckpoint(&CheckpointPackSpec{
			ProtocolVersion:  CheckpointStagingProtocolVersion,
			RelayRoot:        spec.RelayRoot,
			StagePath:        stagePath,
			CanonicalSession: spec.CanonicalSession,
			OutputPath:       packedPath,
		}))(t)
		packed := checkpointMust(ReadArchiveVerified(packedPath))(t)
		if !reflect.DeepEqual(packed.Manifest, legacy.Manifest) || !reflect.DeepEqual(packed.Payloads, legacy.Payloads) {
			t.Fatalf("states home %v: the packed archive differs from the export", statesHome)
		}

		// Accepting the home alias must not relax the memory containment
		// rule.
		outside := filepath.Join(temp, "outside-memory")
		checkpointMkdirAll(t, outside)
		checkpointWriteFile(t, filepath.Join(outside, "MEMORY.md"), []byte("must not be archived"))
		launch["project_memory"] = map[string]any{"root": outside}
		checkpointWriteFile(t, filepath.Join(spec.RelayRoot, "launch.json"), checkpointMust(json.Marshal(launch))(t))
		if _, err := ExportCheckpoint(&spec); err == nil || !strings.Contains(err.Error(), "outside the harness home") {
			t.Fatalf("states home %v: error = %v", statesHome, err)
		}
	}
}

func TestAManagedWorkspaceWithoutAnOriginCheckpointsWithTheOriginItIsGiven(t *testing.T) {
	t.Parallel()
	// A checkout started without later history has no `origin` remote; the
	// controller supplies the URL the session was created from.
	temp := t.TempDir()
	spec, archivePath := checkpointFixture(t, temp)
	repository := filepath.Join(spec.WorkspaceRoot, "app")
	launchBase := gitLine(repository, "rev-parse", "HEAD")
	gitLine(repository, "remote", "remove", "origin")
	gitLine(repository, "config", "--local", "mj.remoteWorkspace", "true")
	gitLine(repository, "config", "--local", "mj.baseCommit", launchBase)
	spec.Repositories[0].Capture = CheckpointRepositoryCapture{Mode: CheckpointRepositoryCaptureRemoteWorkspace}
	checkpointWriteFile(t, filepath.Join(repository, "review.md"), []byte("findings"))
	gitLine(repository, "add", ".")
	gitLine(repository, "commit", "-m", "review notes")

	if _, err := ExportCheckpoint(&spec); err == nil || !strings.Contains(err.Error(), "managed workspace has no Git origin") {
		t.Fatalf("error = %v", err)
	}
	if checkpointExists(archivePath) {
		t.Fatal("a refused export left an archive")
	}

	origin := "https://github.com/example/app.git"
	spec.Repositories[0].OriginOverride = &origin
	checkpointMust(ExportCheckpoint(&spec))(t)
	archive := checkpointMust(VerifyArchiveStreaming(archivePath))(t)
	metadata := archive.Manifest.Repositories[0].Metadata
	if !metadata.RemoteWorkspace || metadata.Origin != origin || len(metadata.PushURLs) != 0 || metadata.BaseCommit != launchBase {
		t.Fatalf("metadata = %+v", metadata)
	}
	if head := gitLine(repository, "rev-parse", "HEAD"); metadata.HeadCommit != head {
		t.Fatalf("head = %s, want %s", metadata.HeadCommit, head)
	}
	// Capture reads the override; it does not give the checkout a remote.
	if remotes := gitLine(repository, "remote"); remotes != "" {
		t.Fatalf("remotes = %q", remotes)
	}
}

func TestCheckpointRefusesAHomeDifferentFromTheInstalledWorker(t *testing.T) {
	t.Parallel()
	temp := t.TempDir()
	spec, _ := checkpointFixture(t, temp)
	other := filepath.Join(temp, "another-home")
	checkpointMkdirAll(t, other)
	checkpointWriteFile(t, filepath.Join(spec.RelayRoot, "launch.json"), checkpointMust(json.Marshal(map[string]any{"harness_home": other}))(t))
	if _, err := ExportCheckpoint(&spec); err == nil || !strings.Contains(err.Error(), "does not match the installed worker") {
		t.Fatalf("error = %v", err)
	}
	if checkpointExists(spec.OutputPath) {
		t.Fatal("a refused export left an archive")
	}
}

// gitSucceeds runs Git in repository and reports whether it exited 0.
func gitSucceeds(t testing.TB, repository string, arguments ...string) bool {
	t.Helper()
	command := exec.Command("git", arguments...)
	command.Dir = repository
	output := checkpointMust(core.RunWithInput(command, nil))(t)
	return output.Status.Success()
}

func TestACheckoutRestoreLandsOnTheBranchTheCallerNames(t *testing.T) {
	t.Parallel()
	temp := t.TempDir()
	spec, archivePath := checkpointFixture(t, temp)
	repository := filepath.Join(spec.WorkspaceRoot, "app")
	launchBase := gitLine(repository, "rev-parse", "HEAD")
	archivedOrigin := "https://archive-fetch.example.test/app.git"
	archivedPushURL := "https://archive-push.example.test/app.git"
	gitLine(repository, "config", "--local", "remote.origin.url", archivedOrigin)
	gitLine(repository, "config", "--local", "--replace-all", "remote.origin.pushurl", archivedPushURL)
	gitLine(repository, "config", "--local", "push.default", "current")
	gitLine(repository, "config", "--local", "push.autoSetupRemote", "true")
	gitLine(repository, "config", "--local", "mj.remoteWorkspace", "true")
	gitLine(repository, "config", "--local", "mj.baseCommit", launchBase)
	spec.Repositories[0].Capture = CheckpointRepositoryCapture{Mode: CheckpointRepositoryCaptureRemoteWorkspace}
	checkpointWriteFile(t, filepath.Join(repository, "feature.txt"), []byte("session work"))
	gitLine(repository, "add", ".")
	gitLine(repository, "commit", "-m", "session work")
	checkpointWriteFile(t, filepath.Join(repository, "README.md"), []byte("edited"))
	head := gitLine(repository, "rev-parse", "HEAD")
	archivedBranch := gitLine(repository, "rev-parse", "--abbrev-ref", "HEAD")
	checkpointMust(ExportCheckpoint(&spec))(t)
	archive := checkpointMust(VerifyArchiveStreaming(archivePath))(t)
	metadata := archive.Manifest.Repositories[0].Metadata
	if !metadata.RemoteWorkspace || metadata.Origin != archivedOrigin || !slices.Equal(metadata.PushURLs, []string{archivedPushURL}) {
		t.Fatalf("metadata = %+v", metadata)
	}

	hostOrigin := "https://host-fetch.example.test/app.git"
	hostPushURL := "https://host-push.example.test/app.git"
	gitLine(repository, "config", "--local", "remote.origin.url", hostOrigin)
	gitLine(repository, "config", "--local", "--replace-all", "remote.origin.pushurl", hostPushURL)
	gitLine(repository, "config", "--local", "push.default", "simple")
	gitLine(repository, "config", "--local", "push.autoSetupRemote", "false")
	gitLine(repository, "config", "--local", "--unset-all", "mj.remoteWorkspace")
	gitLine(repository, "config", "--local", "--unset-all", "mj.baseCommit")

	checkout := filepath.Join(temp, "worktrees/session")
	gitLine(repository, "worktree", "add", "-b", "mj/session", checkout, "HEAD~1")

	notices := checkpointMust(RestoreSingleRepositoryOntoBranch(archivePath, checkout, "mj/session", SystemGit{}))(t)

	if len(notices) != 0 {
		t.Fatalf("notices = %q", notices)
	}
	_ = archivedBranch
	if got := gitLine(checkout, "rev-parse", "HEAD"); got != head {
		t.Fatalf("HEAD = %s, want %s", got, head)
	}
	if got := gitLine(checkout, "rev-parse", "--abbrev-ref", "HEAD"); got != "mj/session" {
		t.Fatalf("branch = %s", got)
	}
	if body := checkpointReadFile(t, filepath.Join(checkout, "README.md")); string(body) != "edited" {
		t.Fatalf("the session's uncommitted work comes with it: %q", body)
	}
	if got := gitLine(repository, "config", "--local", "--get", "remote.origin.url"); got != hostOrigin {
		t.Fatalf("host origin is unchanged by the raw restore: %s", got)
	}
	if got := gitLine(repository, "config", "--local", "--get-all", "remote.origin.pushurl"); got != hostPushURL {
		t.Fatalf("host push URL is unchanged by the raw restore: %s", got)
	}
	if got := gitLine(repository, "config", "--local", "--get", "push.default"); got != "simple" {
		t.Fatalf("host push default is unchanged by the raw restore: %s", got)
	}
	if got := gitLine(repository, "config", "--local", "--get", "push.autoSetupRemote"); got != "false" {
		t.Fatalf("host automatic push setup is unchanged by the raw restore: %s", got)
	}
	for _, key := range []string{"mj.remoteWorkspace", "mj.baseCommit"} {
		if gitSucceeds(t, repository, "config", "--local", "--get", key) {
			t.Fatalf("host config unexpectedly has %s", key)
		}
	}

	// Restoring onto the archived branch is exactly what the override
	// avoids: that branch is checked out in the user's own working tree.
	_, err := RestoreSingleRepositoryOntoBranch(archivePath, checkout, archivedBranch, SystemGit{})
	if err == nil || !strings.Contains(err.Error(), "restore committed branch") {
		t.Fatalf("error = %v", err)
	}
	if got := gitLine(checkout, "rev-parse", "--abbrev-ref", "HEAD"); got != "mj/session" {
		t.Fatalf("a rejected restore leaves the checkout on its session branch: %s", got)
	}
	if body := checkpointReadFile(t, filepath.Join(checkout, "README.md")); string(body) != "edited" {
		t.Fatalf("a rejected restore leaves the worktree unchanged: %q", body)
	}
}

// Hard-won: 5dd34548: workspace restore could check out a branch already held by another worktree or return a raw Git error.
// Hard-won: d1e6bd62c: Git 2.25 has no `worktree list -z`, so the occupied-branch check failed.
func TestAWorkspaceRestoreRefusesABranchCheckedOutInAnotherWorktree(t *testing.T) {
	t.Parallel()
	temp := t.TempDir()
	spec, archivePath := checkpointFixture(t, temp)
	repository := filepath.Join(spec.WorkspaceRoot, "app")
	checkpointWriteFile(t, filepath.Join(repository, "feature.txt"), []byte("session work"))
	gitLine(repository, "add", ".")
	gitLine(repository, "commit", "-m", "session work")
	archivedBranch := gitLine(repository, "rev-parse", "--abbrev-ref", "HEAD")
	checkpointMust(ExportCheckpoint(&spec))(t)

	// The restore destination is a sibling worktree of the same repository,
	// so the archived branch is already owned by the main checkout.
	restoreRoot := filepath.Join(temp, "restore-workspace")
	destination := filepath.Join(restoreRoot, "app")
	gitLine(repository, "worktree", "add", "-b", "mj/session", destination, "HEAD~1")
	before := gitLine(destination, "rev-parse", "HEAD")

	err := RestoreRepositories(archivePath, restoreRoot, git231{})

	if err == nil || !strings.Contains(err.Error(), "is checked out in another worktree") {
		t.Fatalf("error = %v", err)
	}
	if got := gitLine(destination, "rev-parse", "--abbrev-ref", "HEAD"); got != "mj/session" {
		t.Fatalf("a rejected restore leaves the destination on its own branch: %s", got)
	}
	if got := gitLine(destination, "rev-parse", "HEAD"); got != before {
		t.Fatalf("a rejected restore leaves the destination checkout unchanged: %s", got)
	}
	if got := gitLine(repository, "rev-parse", "--abbrev-ref", "HEAD"); got != archivedBranch {
		t.Fatalf("branch = %s, want %s", got, archivedBranch)
	}
}

// A session whose project is a subdirectory of its checkout still owns the
// whole checkout: Stop deletes a managed worktree, so work anywhere in it
// has to travel in the archive and come back at the same place in the
// checkout.
// Hard-won: c4322938: stop and resume lost tracked and untracked work outside the project subdirectory.
func TestASubdirectorySessionRestoresWorkAcrossItsWholeCheckout(t *testing.T) {
	t.Parallel()
	temp := t.TempDir()
	spec, archivePath := checkpointFixture(t, temp)
	repository := filepath.Join(spec.WorkspaceRoot, "app")
	checkpointMkdirAll(t, filepath.Join(repository, "docs"))
	checkpointWriteFile(t, filepath.Join(repository, "docs/guide.md"), []byte("guide"))
	gitLine(repository, "add", ".")
	gitLine(repository, "commit", "-m", "docs")
	base := gitLine(repository, "rev-parse", "HEAD")
	checkout := filepath.Join(temp, "clones/session")
	gitLine(repository, "worktree", "add", "-b", "mj/session", checkout, "HEAD")
	checkpointWriteFile(t, filepath.Join(checkout, "README.md"), []byte("edited at the root"))
	checkpointWriteFile(t, filepath.Join(checkout, "docs/guide.md"), []byte("staged in docs"))
	gitLine(checkout, "add", "docs/guide.md")
	checkpointWriteFile(t, filepath.Join(checkout, "notes.txt"), []byte("untracked at the root"))
	checkpointWriteFile(t, filepath.Join(checkout, "docs/draft.md"), []byte("untracked in docs"))
	// The controller describes a subdirectory project by its parent and its
	// own name, so the repository the worker captures is `<checkout>/docs`.
	spec.WorkspaceRoot = checkout
	spec.Repositories[0].RelativeDestination = "docs"
	spec.Repositories[0].Capture = CheckpointRepositoryCapture{Mode: CheckpointRepositoryCaptureDeltaFrom, BaseCommit: base}
	checkpointMust(ExportCheckpoint(&spec))(t)
	// An older build would unpack the untracked files inside `docs`; the
	// schema makes it refuse the archive instead.
	if version := checkpointMust(ReadArchiveVerified(archivePath))(t).Manifest.SchemaVersion; version != core.ArchiveSchemaVersionCheckoutSubdirectory {
		t.Fatalf("schema version = %d", version)
	}

	assertRestored := func(restored string) {
		t.Helper()
		read := func(path string) *string {
			body, err := os.ReadFile(filepath.Join(restored, path))
			if err != nil {
				return nil
			}
			text := string(body)
			return &text
		}
		expected := map[string]*string{
			"notes.txt":     ptrTo("untracked at the root"),
			"docs/draft.md": ptrTo("untracked in docs"),
			"draft.md":      nil,
			"README.md":     ptrTo("edited at the root"),
		}
		for _, path := range []string{"notes.txt", "docs/draft.md", "draft.md", "README.md"} {
			if got, want := read(path), expected[path]; !reflect.DeepEqual(got, want) {
				t.Fatalf("work in %s: %s = %v, want %v", restored, path, got, want)
			}
		}
		if staged := gitLine(restored, "diff", "--cached", "--name-only"); staged != "docs/guide.md" {
			t.Fatalf("the staged change is staged again: %q", staged)
		}
	}

	// Stop removes the managed worktree. An in-place resume recreates it
	// from the retained branch and restores the archive through the project
	// directory, in the same parent-and-name layout the export used.
	gitLine(repository, "worktree", "remove", "--force", checkout)
	gitLine(repository, "worktree", "add", checkout, "mj/session")
	checkpointNoError(t, RestoreRepositories(archivePath, checkout, SystemGit{}))
	assertRestored(checkout)

	// A restore onto a named branch is handed the checkout's top level.
	other := filepath.Join(temp, "clones/other")
	gitLine(repository, "worktree", "add", "-b", "mj/other", other, "mj/session")
	checkpointMust(RestoreSingleRepositoryOntoBranch(archivePath, other, "mj/other", SystemGit{}))(t)
	assertRestored(other)
}

// ptrTo is a pointer to a copy of value.
func ptrTo[T any](value T) *T { return &value }

func TestOriginDeltaExportAcceptsAPreservedLegacyCaptureLaunch(t *testing.T) {
	t.Parallel()
	temp := t.TempDir()
	spec, _ := checkpointFixture(t, temp)
	checkout := core.Join(spec.WorkspaceRoot, "app")
	origin := filepath.Join(temp, "origin.git")
	gitLine(checkout, "clone", "--bare", ".", origin)
	gitLine(checkout, "remote", "set-url", "origin", origin)
	spec.Repositories[0].Capture = CheckpointRepositoryCapture{Mode: CheckpointRepositoryCaptureOriginDelta}
	spec.ProtocolVersion = CheckpointRepositoryCaptureExportProtocolVersion(spec.Repositories)
	legacyLaunch := map[string]any{
		"run_mode":                "checkpoint_only",
		"session_id":              spec.Session.ID,
		"harness":                 "codex",
		"bridge_command":          "codex-acp",
		"bridge_args":             []any{},
		"environment":             map[string]any{},
		"cwd":                     checkout,
		"force_unrestricted_mode": true,
	}
	checkpointNoError(t, core.WorkerSuspendWrite(spec.RelayRoot, "launch.json", legacyLaunch))
	checkpointNoError(t, core.WorkerSuspendWrite(spec.RelayRoot, core.WorkerSuspendRequest, map[string]any{
		"operation": "origin-delta-suspend-legacy",
		"worker":    map[string]any{"pid": 42, "start": 0},
		"checkout":  checkout,
	}))
	checkpointNoError(t, core.WorkerSuspendWrite(spec.RelayRoot, core.WorkerSuspendReceipt, map[string]any{
		"operation": "other-suspend", "error": nil,
	}))
	if _, err := ExportCheckpoint(&spec); err == nil || !strings.Contains(err.Error(), "successful quiescence receipt") {
		t.Fatalf("export error = %v", err)
	}

	checkpointNoError(t, core.WorkerSuspendWrite(spec.RelayRoot, core.WorkerSuspendReceipt, map[string]any{
		"operation": "origin-delta-suspend-legacy", "error": nil,
	}))
	checkpointMust(ExportCheckpoint(&spec))(t)
	archive := checkpointMust(ReadArchiveVerified(spec.OutputPath))(t)
	if archive.Manifest.Repositories[0].Metadata.OriginDelta == nil {
		t.Fatal("no origin_delta metadata")
	}
}

func TestOriginDeltaRawExportCapturesPostLaunchWorkWithoutQuiescenceReceipt(t *testing.T) {
	t.Parallel()
	temp := t.TempDir()
	spec, _ := checkpointFixture(t, temp)
	checkout := core.Join(spec.WorkspaceRoot, spec.Repositories[0].RelativeDestination)
	gitLine(checkout, "branch", "pre-launch-branch")
	checkpointWriteFile(t, filepath.Join(checkout, "README.md"), []byte("pre-launch stash\n"))
	gitLine(checkout, "stash", "push", "-m", "pre-launch stash")

	checkpointNoError(t, RecordLaunchIfAbsent(SystemGit{}, checkout, spec.Session.ID))

	gitLine(checkout, "checkout", "-b", "post-launch-branch")
	checkpointWriteFile(t, filepath.Join(checkout, "post.txt"), []byte("post-launch commit\n"))
	gitLine(checkout, "add", "post.txt")
	gitLine(checkout, "commit", "-m", "post-launch commit")
	checkpointWriteFile(t, filepath.Join(checkout, "post.txt"), []byte("post-launch stash\n"))
	gitLine(checkout, "stash", "push", "-m", "post-launch stash")
	checkpointWriteFile(t, filepath.Join(checkout, "post.txt"), []byte("unstaged edit\n"))
	checkpointWriteFile(t, filepath.Join(checkout, "untracked.txt"), []byte("untracked file\n"))

	spec.Repositories[0].Capture = CheckpointRepositoryCapture{Mode: CheckpointRepositoryCaptureOriginDeltaRaw}
	spec.ProtocolVersion = CheckpointRepositoryCaptureExportProtocolVersion(spec.Repositories)
	if spec.ProtocolVersion != CheckpointOriginDeltaExportProtocolVersion {
		t.Fatalf("protocol = %d", spec.ProtocolVersion)
	}

	checkpointMust(ExportCheckpoint(&spec))(t)
	archive := checkpointMust(ReadArchiveVerified(spec.OutputPath))(t)
	repository := &archive.Manifest.Repositories[0]
	if repository.OriginDeltaPackPath == nil {
		t.Fatal("no origin delta pack")
	}
	delta := repository.Metadata.OriginDelta
	if delta == nil {
		t.Fatal("origin_delta metadata")
	}
	if delta.OriginURL == nil {
		t.Fatal("no origin URL")
	}
	if _, ok := delta.Refs["refs/heads/post-launch-branch"]; !ok {
		t.Fatalf("refs = %v", delta.Refs)
	}
	if _, ok := delta.Refs["refs/heads/pre-launch-branch"]; ok {
		t.Fatalf("refs = %v", delta.Refs)
	}
	if len(delta.Stash) != 1 {
		t.Fatalf("stash = %+v", delta.Stash)
	}
	if got := checkpointReadFile(t, filepath.Join(checkout, "untracked.txt")); string(got) != "untracked file\n" {
		t.Fatalf("untracked.txt = %q", got)
	}
}

func TestOriginDeltaRawExportHandlesOriginlessRepository(t *testing.T) {
	t.Parallel()
	temp := t.TempDir()
	spec, _ := checkpointFixture(t, temp)
	checkout := core.Join(spec.WorkspaceRoot, spec.Repositories[0].RelativeDestination)
	gitLine(checkout, "remote", "remove", "origin")

	spec.Repositories[0].Capture = CheckpointRepositoryCapture{Mode: CheckpointRepositoryCaptureOriginDeltaRaw}
	spec.ProtocolVersion = CheckpointRepositoryCaptureExportProtocolVersion(spec.Repositories)

	checkpointMust(ExportCheckpoint(&spec))(t)
	archive := checkpointMust(ReadArchiveVerified(spec.OutputPath))(t)
	repository := &archive.Manifest.Repositories[0]
	if repository.OriginDeltaPackPath != nil {
		t.Fatalf("pack = %s", *repository.OriginDeltaPackPath)
	}
	if repository.Metadata.Origin != "" {
		t.Fatalf("origin = %s", repository.Metadata.Origin)
	}
	delta := repository.Metadata.OriginDelta
	if delta == nil {
		t.Fatal("origin_delta metadata")
	}
	if delta.OriginURL != nil {
		t.Fatalf("origin URL = %s", *delta.OriginURL)
	}
}

func TestOriginDeltaCutoffExportAndRestoreRoundTripsWithoutOrigin(t *testing.T) {
	t.Parallel()
	temp := t.TempDir()
	spec, _ := checkpointFixture(t, temp)
	checkout := core.Join(spec.WorkspaceRoot, spec.Repositories[0].RelativeDestination)
	cutoff := gitLine(checkout, "rev-parse", "HEAD")
	gitLine(checkout, "remote", "remove", "origin")

	// Prepare a fresh cutoff destination clone before making post-cutoff
	// edits.
	restoreRoot := filepath.Join(temp, "restore-workspace")
	restoreCheckout := core.Join(restoreRoot, spec.Repositories[0].RelativeDestination)
	checkpointMkdirAll(t, restoreCheckout)
	gitLine(restoreCheckout, "init", "-b", "main")
	gitLine(restoreCheckout, "config", "user.name", "Test")
	gitLine(restoreCheckout, "config", "user.email", "test@example.com")
	gitLine(restoreCheckout, "fetch", checkout, cutoff)
	gitLine(restoreCheckout, "checkout", "-B", "main", "FETCH_HEAD")

	// Make commits, branch, stash, and staged/unstaged edits past cutoff.
	gitLine(checkout, "checkout", "-b", "cutoff-branch")
	checkpointWriteFile(t, filepath.Join(checkout, "README.md"), []byte("cutoff commit\n"))
	gitLine(checkout, "add", "README.md")
	gitLine(checkout, "commit", "-m", "cutoff commit")
	expectedHead := gitLine(checkout, "rev-parse", "HEAD")
	checkpointWriteFile(t, filepath.Join(checkout, "README.md"), []byte("stashed cutoff edit\n"))
	gitLine(checkout, "stash", "push", "-m", "cutoff stash")
	checkpointWriteFile(t, filepath.Join(checkout, "README.md"), []byte("staged cutoff edit\n"))
	gitLine(checkout, "add", "README.md")
	checkpointWriteFile(t, filepath.Join(checkout, "README.md"), []byte("unstaged cutoff edit\n"))

	spec.Repositories[0].Capture = CheckpointRepositoryCapture{
		Mode:           CheckpointRepositoryCaptureOriginDeltaCutoff,
		ExcludeCommits: []string{cutoff},
	}
	spec.Repositories[0].OriginOverride = nil
	spec.ProtocolVersion = CheckpointRepositoryCaptureExportProtocolVersion(spec.Repositories)
	if spec.ProtocolVersion != CheckpointOriginDeltaExportProtocolVersion {
		t.Fatalf("protocol = %d", spec.ProtocolVersion)
	}

	checkpointMust(ExportCheckpoint(&spec))(t)
	archive := checkpointMust(ReadArchiveVerified(spec.OutputPath))(t)
	repository := &archive.Manifest.Repositories[0]
	if repository.OriginDeltaPackPath == nil {
		t.Fatal("no origin delta pack")
	}
	if repository.Metadata.Origin != "" {
		t.Fatalf("origin = %s", repository.Metadata.Origin)
	}
	delta := repository.Metadata.OriginDelta
	if delta == nil {
		t.Fatal("origin_delta metadata")
	}
	if !delta.HistoryCutoff || delta.OriginURL != nil {
		t.Fatalf("history cutoff %v, origin %v", delta.HistoryCutoff, delta.OriginURL)
	}

	checkpointNoError(t, RestoreRepositories(spec.OutputPath, restoreRoot, SystemGit{}))
	if head := gitLine(restoreCheckout, "rev-parse", "HEAD"); head != expectedHead {
		t.Fatalf("HEAD %s, want %s", head, expectedHead)
	}
	if branch := gitLine(restoreCheckout, "branch", "--show-current"); branch != "cutoff-branch" {
		t.Fatalf("branch = %s", branch)
	}
	if got := checkpointReadFile(t, filepath.Join(restoreCheckout, "README.md")); string(got) != "unstaged cutoff edit\n" {
		t.Fatalf("README.md = %q", got)
	}
	if staged := gitLine(restoreCheckout, "show", ":README.md"); staged != "staged cutoff edit" {
		t.Fatalf("staged README.md = %q", staged)
	}
	if stashes := strings.Split(gitLine(restoreCheckout, "stash", "list"), "\n"); len(stashes) != 1 || stashes[0] == "" {
		t.Fatalf("stash list = %q", stashes)
	}
	origin := checkpointMust(SystemGit{}.Run(restoreCheckout, &GitCommand{Arguments: []string{"remote", "get-url", "origin"}}))(t)
	if origin.Status == 0 {
		t.Fatal("the restored checkout has an origin")
	}
}

func TestOriginDeltaCaptureRecordsTheManagedLaunchBaseAndRestorePutsItBack(t *testing.T) {
	t.Parallel()
	temp := t.TempDir()
	spec, _ := checkpointFixture(t, temp)
	checkout := core.Join(spec.WorkspaceRoot, spec.Repositories[0].RelativeDestination)
	cutoff := gitLine(checkout, "rev-parse", "HEAD")
	gitLine(checkout, "remote", "remove", "origin")
	gitLine(checkout, "config", "mj.remoteWorkspace", "true")
	gitLine(checkout, "config", "mj.baseCommit", cutoff)

	// Provisioning marks the fresh workspace with its own HEAD as the base,
	// which after a restore is not the base the session started from.
	restoreRoot := filepath.Join(temp, "restore-workspace")
	restoreCheckout := core.Join(restoreRoot, spec.Repositories[0].RelativeDestination)
	checkpointMkdirAll(t, restoreCheckout)
	gitLine(restoreCheckout, "init", "-b", "main")
	gitLine(restoreCheckout, "fetch", checkout, cutoff)
	gitLine(restoreCheckout, "checkout", "-B", "main", "FETCH_HEAD")
	gitLine(checkout, "checkout", "-b", "later")
	checkpointWriteFile(t, filepath.Join(checkout, "later.txt"), []byte("later\n"))
	gitLine(checkout, "add", "later.txt")
	gitLine(checkout, "commit", "-m", "later")
	gitLine(restoreCheckout, "config", "mj.remoteWorkspace", "true")
	gitLine(restoreCheckout, "config", "mj.baseCommit", strings.Repeat("1", 40))

	spec.Repositories[0].Capture = CheckpointRepositoryCapture{
		Mode:           CheckpointRepositoryCaptureOriginDeltaCutoff,
		ExcludeCommits: []string{cutoff},
	}
	spec.Repositories[0].OriginOverride = nil
	spec.ProtocolVersion = CheckpointRepositoryCaptureExportProtocolVersion(spec.Repositories)
	checkpointMust(ExportCheckpoint(&spec))(t)
	archive := checkpointMust(ReadArchiveVerified(spec.OutputPath))(t)
	metadata := &archive.Manifest.Repositories[0].Metadata
	if metadata.BaseCommit != cutoff {
		t.Fatalf("base commit %q, want %q", metadata.BaseCommit, cutoff)
	}
	if metadata.RemoteWorkspace {
		t.Fatal("the origin-delta metadata says remote workspace")
	}

	checkpointNoError(t, RestoreRepositories(spec.OutputPath, restoreRoot, SystemGit{}))
	if got := gitLine(restoreCheckout, "config", "mj.baseCommit"); got != cutoff {
		t.Fatalf("mj.baseCommit = %q, want %q", got, cutoff)
	}
	if got := gitLine(restoreCheckout, "rev-parse", "refs/mj/base"); got != cutoff {
		t.Fatalf("refs/mj/base = %q, want %q", got, cutoff)
	}
	if got := gitLine(restoreCheckout, "config", "mj.remoteWorkspace"); got != "true" {
		t.Fatalf("mj.remoteWorkspace = %q", got)
	}
}

func TestOriginDeltaCutoffExportAllowsEmptyPackAtCutoff(t *testing.T) {
	t.Parallel()
	temp := t.TempDir()
	spec, _ := checkpointFixture(t, temp)
	checkout := core.Join(spec.WorkspaceRoot, spec.Repositories[0].RelativeDestination)
	cutoff := gitLine(checkout, "rev-parse", "HEAD")
	gitLine(checkout, "remote", "remove", "origin")

	spec.Repositories[0].Capture = CheckpointRepositoryCapture{
		Mode:           CheckpointRepositoryCaptureOriginDeltaCutoff,
		ExcludeCommits: []string{cutoff},
	}
	spec.Repositories[0].OriginOverride = nil
	spec.ProtocolVersion = CheckpointRepositoryCaptureExportProtocolVersion(spec.Repositories)

	checkpointMust(ExportCheckpoint(&spec))(t)
	archive := checkpointMust(ReadArchiveVerified(spec.OutputPath))(t)
	repository := &archive.Manifest.Repositories[0]
	if repository.OriginDeltaPackPath != nil {
		t.Fatalf("pack = %s", *repository.OriginDeltaPackPath)
	}
	if repository.Metadata.Origin != "" {
		t.Fatalf("origin = %s", repository.Metadata.Origin)
	}
	// A checkout that is not a managed workspace records no base, as every
	// archive written before the base was recorded does.
	if repository.Metadata.BaseCommit != "" {
		t.Fatalf("base commit = %q", repository.Metadata.BaseCommit)
	}
	delta := repository.Metadata.OriginDelta
	if delta == nil {
		t.Fatal("origin_delta metadata")
	}
	if !delta.HistoryCutoff || delta.OriginURL != nil {
		t.Fatalf("history cutoff %v, origin %v", delta.HistoryCutoff, delta.OriginURL)
	}
}

func TestRestoreCheckpointWithNoticesUsesPrimaryRepositoryRootForOriginDelta(t *testing.T) {
	t.Parallel()
	temp := t.TempDir()
	spec, _ := checkpointFixture(t, temp)
	checkout := core.Join(spec.WorkspaceRoot, spec.Repositories[0].RelativeDestination)
	origin := filepath.Join(temp, "origin.git")
	checkpointMkdirAll(t, origin)
	gitLine(origin, "init", "--bare", "--initial-branch=main")
	originURL := origin
	gitLine(checkout, "remote", "set-url", "origin", originURL)
	gitLine(checkout, "push", "-u", "origin", "HEAD:main")

	checkpointNoError(t, RecordLaunchIfAbsent(SystemGit{}, checkout, spec.Session.ID))

	// Make an unpushed commit and a working-tree edit in the source checkout.
	gitLine(checkout, "checkout", "-b", "feature/cross-target")
	checkpointWriteFile(t, filepath.Join(checkout, "cross.txt"), []byte("from raw checkout\n"))
	gitLine(checkout, "add", "cross.txt")
	gitLine(checkout, "commit", "-m", "cross-target commit")
	checkpointWriteFile(t, filepath.Join(checkout, "cross.txt"), []byte("dirty edit\n"))
	gitLine(checkout, "bisect", "start")

	// Capture under HOST_CHECKOUT_REPOSITORY ("project") with a different
	// relative_destination than the container's primary_repository_root.
	spec.Bundle.PrimaryRepository = "project"
	spec.Repositories[0].ID = "project"
	spec.Repositories[0].Capture = CheckpointRepositoryCapture{Mode: CheckpointRepositoryCaptureOriginDeltaRaw}
	spec.ProtocolVersion = CheckpointRepositoryCaptureExportProtocolVersion(spec.Repositories)
	checkpointMust(ExportCheckpoint(&spec))(t)

	// Provision a fresh container-style workspace where the primary repo sits
	// at `<workspace_root>/container-repo` (not
	// `<workspace_root>/<relative_destination>`).
	restoreWorkspace := filepath.Join(temp, "container-ws")
	primaryRoot := filepath.Join(restoreWorkspace, "container-repo")
	checkpointMkdirAll(t, restoreWorkspace)
	gitLine(restoreWorkspace, "clone", "--no-checkout", originURL, primaryRoot)

	restoreSpec := CheckpointRestoreSpec{
		ArchivePath:           spec.OutputPath,
		WorkspaceRoot:         restoreWorkspace,
		RelayRoot:             filepath.Join(temp, "relay"),
		HarnessHome:           filepath.Join(temp, "home"),
		RestoreRepositories:   true,
		RestoreNative:         false,
		QueuePolicy:           QueueRestorePolicyRestore,
		PrimaryRepositoryRoot: &primaryRoot,
	}
	notices := checkpointMust(RestoreCheckpointWithNotices(&restoreSpec, SystemGit{}, noNativeCheckpointState{}))(t)
	// The capture's notices say what the restored checkout lacks, so they
	// reach the person who resumes. The restore itself adds none.
	manifest := checkpointMust(ReadCheckpointManifest(spec.OutputPath))(t)
	if captured := manifest.Repositories[0].Metadata.OriginDelta.Notices; !slices.Equal(notices, captured) ||
		!slices.ContainsFunc(notices, func(notice string) bool { return strings.Contains(notice, "(bisect) was not saved") }) {
		t.Fatalf("notices %q, want those of the capture %q", notices, captured)
	}
	if branch := gitLine(primaryRoot, "symbolic-ref", "--short", "HEAD"); branch != "feature/cross-target" {
		t.Fatalf("branch = %s", branch)
	}
	if got := checkpointReadFile(t, filepath.Join(primaryRoot, "cross.txt")); string(got) != "dirty edit\n" {
		t.Fatalf("cross.txt = %q", got)
	}
}

func stopSessionRebaseOnConflict(t *testing.T, repository string) {
	t.Helper()
	upstream := filepath.Join(t.TempDir(), "upstream")
	gitLine(repository, "worktree", "add", "--detach", upstream, "HEAD~1")
	checkpointWriteFile(t, filepath.Join(upstream, "README.md"), []byte("upstream"))
	gitLine(upstream, "-c", "user.name=T", "-c", "user.email=t@example.invalid", "commit", "-am", "upstream")
	out, err := runGit(SystemGit{}, repository, []string{"-c", "user.name=T", "-c", "user.email=t@example.invalid", "rebase", "--merge", gitLine(upstream, "rev-parse", "HEAD")}, nil)
	checkpointNoError(t, err)
	if out.Status == 0 || gitLine(repository, "ls-files", "-u") == "" || gitLine(repository, "branch", "--show-current") != "" {
		t.Fatalf("expected a detached rebase conflict: %s", out.Stderr)
	}
}

func TestAWorkspaceRestoreRefusesABranchBeingRebasedOnlyInAnotherWorktree(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name          string
		inDestination bool
	}{
		{name: "another worktree", inDestination: false},
		{name: "the destination itself", inDestination: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			temp := t.TempDir()
			spec, archivePath := checkpointFixture(t, temp)
			repo := filepath.Join(spec.WorkspaceRoot, "app")
			gitLine(repo, "switch", "-c", "mj/session")
			checkpointWriteFile(t, filepath.Join(repo, "README.md"), []byte("session"))
			gitLine(repo, "-c", "user.name=T", "-c", "user.email=t@example.invalid", "commit", "-am", "session")
			checkpointMust(ExportCheckpoint(&spec))(t)
			root := filepath.Join(temp, "restore")
			destination := filepath.Join(root, "app")
			gitLine(repo, "worktree", "add", "-b", "destination", destination, "HEAD~1")
			rebasing := repo
			if test.inDestination {
				// The destination takes the branch over and stops rebasing it.
				gitLine(repo, "switch", "--detach")
				gitLine(destination, "switch", "mj/session")
				rebasing = destination
			}
			stopSessionRebaseOnConflict(t, rebasing)
			head, err := os.ReadFile(gitLine(rebasing, "rev-parse", "--path-format=absolute", "--git-path", "rebase-merge/head-name"))
			checkpointNoError(t, err)
			if strings.TrimSpace(string(head)) != "refs/heads/mj/session" {
				t.Fatalf("rebase-merge/head-name = %q", head)
			}
			before := gitLine(destination, "rev-parse", "HEAD")
			err = RestoreRepositories(archivePath, root, git231{})
			if test.inDestination {
				// The restore goes on to fail on the unresolved rebase index; only the
				// refusal over the branch is wrong.
				if err != nil && strings.Contains(err.Error(), "is checked out in another worktree") {
					t.Fatalf("the destination's own rebase refused the restore: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "is checked out in another worktree") {
				t.Errorf("error = %v", err)
			}
			if gitLine(destination, "branch", "--show-current") != "destination" || gitLine(destination, "rev-parse", "HEAD") != before || gitLine(destination, "status", "--porcelain") != "" {
				t.Fatal("restore changed the destination")
			}
		})
	}
}

func TestCloneRestoreKeepsBranchesHeldByOtherWorktrees(t *testing.T) {
	t.Parallel()
	// The checkpoint saves B at a commit only B has. Afterwards the branch
	// "shared" starts from the base with a commit of its own, moved, and the
	// restore runs into a linked worktree beside the main one.
	for _, test := range []struct {
		name string
		// alias makes B a symbolic ref to shared; otherwise B is moved to
		// moved, unless holder is "unmoved".
		alias bool
		// holder is what the main worktree does: "HEAD" has B as its HEAD,
		// "shared" has shared, "rebase" is rebasing B, "unmoved" has B at the
		// saved commit, and "" is detached.
		holder string
		// kept: B keeps moved, and its saved commit is pinned and reported.
		kept bool
		// headAlias makes the checkpoint's own branch a symbolic ref to
		// shared, which the restore must refuse to check out.
		headAlias bool
	}{
		{name: "HEAD", holder: "HEAD", kept: true},
		{name: "rebase", holder: "rebase", kept: true},
		{name: "unmoved", holder: "unmoved"},
		{name: "none"},
		{name: "alias to a held branch", alias: true, holder: "shared", kept: true},
		{name: "alias held", alias: true, holder: "HEAD", kept: true},
		{name: "alias held nowhere", alias: true},
		{name: "checked-out alias", holder: "shared", headAlias: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			temp := t.TempDir()
			spec, path := checkpointFixture(t, temp)
			repo := filepath.Join(spec.WorkspaceRoot, "app")
			head := gitLine(repo, "symbolic-ref", "--short", "HEAD")
			base := gitLine(repo, "rev-parse", "HEAD")
			spec.Repositories[0].Capture = CheckpointRepositoryCapture{Mode: CheckpointRepositoryCaptureManagedClone, BaseCommit: base}
			gitLine(repo, "switch", "-c", "B")
			checkpointWriteFile(t, filepath.Join(repo, "b.txt"), []byte("B"))
			gitLine(repo, "add", "b.txt")
			gitLine(repo, "-c", "user.name=T", "-c", "user.email=t@example.invalid", "commit", "-m", "B only")
			saved := gitLine(repo, "rev-parse", "HEAD")
			gitLine(repo, "switch", head)
			checkpointMust(ExportCheckpoint(&spec))(t)
			archive := checkpointMust(ReadArchiveVerified(path))(t)
			metadata := archive.Manifest.Repositories[0].Metadata
			if metadata.BaseCommit != base || metadata.SavedRefs["refs/heads/B"] != saved {
				t.Fatalf("expected clone checkpoint with B at %s, got %+v", saved, metadata)
			}

			gitLine(repo, "switch", "-c", "shared")
			checkpointWriteFile(t, filepath.Join(repo, "README.md"), []byte("later"))
			gitLine(repo, "-c", "user.name=T", "-c", "user.email=t@example.invalid", "commit", "-am", "later")
			moved := gitLine(repo, "rev-parse", "HEAD")
			switch {
			case test.alias:
				gitLine(repo, "update-ref", "-d", "refs/heads/B")
				gitLine(repo, "symbolic-ref", "refs/heads/B", "refs/heads/shared")
			case test.headAlias:
				gitLine(repo, "update-ref", "-d", "refs/heads/"+head)
				gitLine(repo, "symbolic-ref", "refs/heads/"+head, "refs/heads/shared")
			case test.holder != "unmoved":
				gitLine(repo, "branch", "-f", "B", moved)
			}
			switch test.holder {
			case "HEAD":
				gitLine(repo, "symbolic-ref", "HEAD", "refs/heads/B")
			case "rebase":
				gitLine(repo, "switch", "B")
				stopSessionRebaseOnConflict(t, repo)
			case "unmoved":
				gitLine(repo, "switch", "B")
			case "":
				gitLine(repo, "switch", "--detach")
			}
			holderHead := gitLine(repo, "rev-parse", "HEAD")
			root := filepath.Join(temp, "restore")
			gitLine(repo, "worktree", "add", "--detach", filepath.Join(root, "app"), base)

			notices, err := restoreRepositoriesFromArchive(path, &archive, root, nil, nil, SystemGit{}, true)

			if test.headAlias {
				if err == nil || !strings.Contains(err.Error(), "is checked out in another worktree") {
					t.Fatalf("error = %v", err)
				}
			} else {
				checkpointNoError(t, err)
			}
			symbolic := func(name string) string {
				output, err := runGit(SystemGit{}, repo, []string{"symbolic-ref", "--quiet", name}, nil)
				checkpointNoError(t, err)
				return strings.TrimSpace(string(output.Stdout))
			}
			if got := gitLine(repo, "rev-parse", "refs/heads/shared"); got != moved {
				t.Fatalf("shared = %s, want %s", got, moved)
			}
			if test.holder != "rebase" && (gitLine(repo, "rev-parse", "HEAD") != holderHead || gitLine(repo, "status", "--porcelain") != "") {
				t.Fatal("the restore changed the main worktree")
			}
			if test.headAlias {
				if symbolic("refs/heads/"+head) != "refs/heads/shared" {
					t.Fatalf("the refused restore replaced the symbolic ref %s", head)
				}
				return
			}
			want, wantSymbolic := saved, ""
			if test.kept {
				want = moved
				if test.alias {
					wantSymbolic = "refs/heads/shared"
				}
			}
			if got := gitLine(repo, "rev-parse", "refs/heads/B"); got != want || symbolic("refs/heads/B") != wantSymbolic {
				t.Fatalf("B = %s (symbolic %q), want %s (symbolic %q); saved %s", got, symbolic("refs/heads/B"), want, wantSymbolic, saved)
			}
			recovery := gitLine(repo, "for-each-ref", "--format=%(refname) %(objectname)", "refs/mj/recovery/")
			if test.kept {
				ref := "refs/mj/recovery/" + archive.Manifest.Session.ID + "/" + saved
				if recovery != ref+" "+saved {
					t.Fatalf("recovery refs = %q, want %s at the saved commit", recovery, ref)
				}
				notice := "Kept branch 'B' at " + moved + " instead of restoring its saved commit " + saved + " (saved at " + ref + ")"
				if !strings.Contains(strings.Join(notices, "\n"), notice) {
					t.Fatalf("notices %q lack %q", notices, notice)
				}
				return
			}
			if recovery != "" || slices.ContainsFunc(notices, func(notice string) bool { return strings.Contains(notice, "branch 'B'") }) {
				t.Fatalf("recovery refs %q and notices %q for a branch the restore did not skip", recovery, notices)
			}
		})
	}
}

// A destination already on the restored branch may move it only when no
// other worktree has it checked out or will move it when its rebase
// finishes. The destination's own rebase does not count, whether the
// destination is the main worktree or a linked one.
func TestAWorkspaceRestoreOntoTheDestinationsOwnBranchChecksTheOtherWorktrees(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name string
		// destinationMain restores into the main worktree; otherwise into a
		// linked one.
		destinationMain bool
		// holder is how the branch is held besides the destination's HEAD:
		// "" not at all, "head" by another worktree's HEAD, "update-refs" by
		// another worktree's `rebase --update-refs`, "own update-refs" by
		// the destination's, and "tag" not at all while a tag has its name.
		holder  string
		refused bool
	}{
		{name: "linked, held nowhere else", holder: ""},
		{name: "main, held nowhere else", destinationMain: true, holder: ""},
		{name: "linked, beside a tag of its name", holder: "tag"},
		{name: "linked, on another worktree's HEAD", holder: "head", refused: true},
		{name: "main, on another worktree's HEAD", destinationMain: true, holder: "head", refused: true},
		{name: "linked, in another worktree's update-refs", holder: "update-refs", refused: true},
		{name: "main, in another worktree's update-refs", destinationMain: true, holder: "update-refs", refused: true},
		{name: "linked, in its own update-refs", holder: "own update-refs"},
		{name: "main, in its own update-refs", destinationMain: true, holder: "own update-refs"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			temp := t.TempDir()
			spec, archivePath := checkpointFixture(t, temp)
			repo := filepath.Join(spec.WorkspaceRoot, "app")
			gitLine(repo, "switch", "-c", "mj/session")
			checkpointWriteFile(t, filepath.Join(repo, "README.md"), []byte("session"))
			gitLine(repo, "commit", "-am", "session")
			saved := gitLine(repo, "rev-parse", "HEAD")
			checkpointMust(ExportCheckpoint(&spec))(t)
			// The branch moves on after the checkpoint, and a branch above it
			// gives a rebase something to carry it along with.
			checkpointWriteFile(t, filepath.Join(repo, "later.txt"), []byte("later"))
			gitLine(repo, "add", "later.txt")
			gitLine(repo, "commit", "-m", "later")
			moved := gitLine(repo, "rev-parse", "HEAD")
			gitLine(repo, "switch", "-c", "above")
			checkpointWriteFile(t, filepath.Join(repo, "above.txt"), []byte("above"))
			gitLine(repo, "add", "above.txt")
			gitLine(repo, "commit", "-m", "above")
			gitLine(repo, "switch", "--detach", moved)

			root, destination, other := spec.WorkspaceRoot, repo, filepath.Join(temp, "other")
			gitLine(repo, "worktree", "add", "--detach", other, moved)
			if !test.destinationMain {
				root = filepath.Join(temp, "restore")
				destination, other = filepath.Join(root, "app"), repo
				gitLine(repo, "worktree", "add", "--detach", destination, moved)
			}
			// A rebase that stops after its first commit, with the branch
			// listed in rebase-merge/update-refs and HEAD detached at it.
			rebase := func(checkout string) {
				gitLine(checkout, "switch", "above")
				output, err := runGit(SystemGit{}, checkout,
					[]string{"rebase", "--update-refs", "--exec", "false", saved}, nil)
				checkpointNoError(t, err)
				refs, err := os.ReadFile(gitLine(checkout, "rev-parse", "--path-format=absolute", "--git-path", "rebase-merge/update-refs"))
				if output.Status == 0 || err != nil || !strings.HasPrefix(string(refs), "refs/heads/mj/session\n") ||
					gitLine(checkout, "rev-parse", "HEAD") != moved {
					t.Fatalf("expected a stopped rebase holding the branch: %v %q %s", err, refs, output.Stderr)
				}
			}
			switch test.holder {
			case "head":
				gitLine(other, "symbolic-ref", "HEAD", "refs/heads/mj/session")
			case "update-refs":
				rebase(other)
			case "own update-refs":
				rebase(destination)
			case "tag":
				gitLine(repo, "tag", "mj/session", moved)
			}
			gitLine(destination, "symbolic-ref", "HEAD", "refs/heads/mj/session")

			err := RestoreRepositories(archivePath, root, git231{})

			if test.refused {
				if err == nil || !strings.Contains(err.Error(), "is checked out in another worktree") {
					t.Fatalf("error = %v; branch moved to the saved commit: %v", err,
						gitLine(repo, "rev-parse", "refs/heads/mj/session") == saved)
				}
				if gitLine(repo, "rev-parse", "refs/heads/mj/session") != moved ||
					gitLine(destination, "symbolic-ref", "HEAD") != "refs/heads/mj/session" ||
					gitLine(destination, "status", "--porcelain") != "" {
					t.Fatal("a refused restore changed the branch or the destination")
				}
				return
			}
			checkpointNoError(t, err)
			if gitLine(repo, "rev-parse", "refs/heads/mj/session") != saved ||
				gitLine(destination, "symbolic-ref", "HEAD") != "refs/heads/mj/session" {
				t.Fatal("the restore did not put the destination on the saved branch commit")
			}
		})
	}
}
