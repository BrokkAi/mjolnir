// Port of mj-controller/src/controller/test_support.rs.

// Fixtures shared by the controller submodule test suites.
//
// Rust keeps this module public (doc-hidden, behind the `test-support`
// feature) so mj-daemon's tests can build their fixtures from it; Go test
// files cannot be imported by other packages, so it is an ordinary file here
// too. A Rust `unwrap()` is a panic; so is a failed fixture step here.
//
// Rust's `tempfile::TempDir` removes its directory when dropped. Go cannot
// drop, so the fixtures that create directories take the test (anything with
// `TempDir`) and leave the cleanup to it. This changes the generated
// declarations of CommittedRepository, CheckoutWithNetworkRemote and
// NetworkRemoteFor, which returned bare paths.

package controller

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// TempDirer is the part of a test that hands out a directory it removes when
// the test ends (`testing.TB.TempDir`).
type TempDirer interface {
	TempDir() string
}

func WriteCheckpointGateArchive(directory string, sessionID string, eventFrontier uint64) core.CheckpointMetadata {
	return writeCheckpointArchive(directory, sessionID, eventFrontier, nil, nil)
}

// The same archive for a session whose harness is not Codex. Whether a resume
// keeps native continuity is decided by the archived harness kind, so a test
// about a same-harness move has to be able to name it. Its only callers are
// Unix-gated, so on Windows it would be dead code.
//
// With `native_history`, the archive also holds a conversation file of its
// native session where that harness keeps one, so a restore asks the harness
// to load the archived session. Without it, the archive is that of a session
// that never received a prompt.
// Rust: #[cfg(unix)]
func writeCheckpointGateArchiveForHarness(directory string, sessionID string, eventFrontier uint64, harnessKind core.HarnessKind, profileID string, nativeHistory bool) core.CheckpointMetadata {
	var nativeArtifacts []core.NativeArtifact
	if nativeHistory {
		nativeArtifacts = []core.NativeArtifact{{
			RelativePath: filepath.Join(harnessKind.NativeSessionDirs()[0], "native-session.jsonl"),
			Data:         core.NativeArtifactDataBytes([]byte("{\"type\":\"message\"}\n")),
			Mode:         0o600,
		}}
	}
	input := CheckpointArchiveInput(sessionID, eventFrontier, nil, nativeArtifacts)
	input.Session.HarnessKind = harnessKind
	input.Session.ProfileID = profileID
	return WriteCheckpointArchiveInput(directory, sessionID, input)
}

// A raw session's archive with native harness state in it, which is what a
// conversion has to carry across unchanged.
func WriteCheckpointArchiveWithNativeState(directory string, sessionID string, eventFrontier uint64) core.CheckpointMetadata {
	return writeCheckpointArchive(directory, sessionID, eventFrontier, nil, []core.NativeArtifact{{
		RelativePath: "sessions/native-session.jsonl",
		Data:         core.NativeArtifactDataBytes([]byte("{\"type\":\"message\"}\n")),
		Mode:         0o600,
	}})
}

// Published Git part files for mirror selection and cleanup fixtures.
func MirrorGitParts(sessionID string, repositories []string) []checkpoint.ManifestFile {
	root := core.CurrentDataLayout().SessionMirrorBuildDir(sessionID, "")
	fixturePanic(os.MkdirAll(root, 0o777))
	files := []checkpoint.ManifestFile{}
	for _, id := range repositories {
		for _, name := range []string{"metadata.json", "checkout.json"} {
			storage := fmt.Sprintf("fixture-%s-%s", id, name)
			var bytes []byte
			if name == "metadata.json" {
				bytes = []byte(`{"origin_url":"https://example.com/repo.git","object_format":"sha1","notices":[],"head":{"Detached":"abc"},"refs":{},"branch_tracking":{},"stash":[],"working_state":null,"working_state_skipped":false,"has_uncommitted_state":false,"worktrees":[],"initialized_submodules":[],"index_gitlinks":[],"remote_refs_stale":false,"prerequisites":[]}`)
			} else {
				bytes = []byte(`{"checkout_subdirectory":null}`)
			}
			fixturePanic(os.WriteFile(filepath.Join(root, storage), bytes, 0o666))
			files = append(files, wholeFileManifestEntry(fmt.Sprintf("git/%s/%s", id, name), storage, bytes))
		}
	}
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
	bytes, err := core.SerdeJSON(fields)
	fixturePanic(err)
	fixturePanic(os.WriteFile(filepath.Join(root, "fixture-fields"), bytes, 0o666))
	files = append(files, wholeFileManifestEntry("fields.json", "fixture-fields", bytes))
	return files
}

// wholeFileManifestEntry is a published whole-file mirror entry for bytes
// stored under storage.
func wholeFileManifestEntry(path string, storage string, bytes []byte) checkpoint.ManifestFile {
	digest := sha256.Sum256(bytes)
	hash := core.LowerHex(digest[:])
	return checkpoint.ManifestFile{
		Path:        path,
		SyncType:    core.SyncTypeWholeFile,
		Inode:       nil,
		Storage:     storage,
		Len:         uint64(len(bytes)),
		Sha256:      &hash,
		ChunkHashes: []string{},
		TailSha256:  nil,
		PageSize:    nil,
		PageHashes:  []string{},
		Patches:     []checkpoint.SqlitePatch{},
	}
}

func NetworkCheckpointRepository(sessionID string) checkpoint.RepositorySnapshot {
	branch := "mj/" + sessionID
	return checkpoint.RepositorySnapshot{
		OriginDeltaPack: nil,
		Metadata: core.RepositoryMetadata{
			OriginDelta:            nil,
			ReviewBaselineRef:      nil,
			ReviewRefsMetadataOnly: false,
			SavedRefs:              map[string]string{},
			StashStack:             []core.SavedStashEntry{},
			GitOperation:           nil,
			ID:                     "project",
			RelativeDestination:    "project",
			CheckoutSubdirectory:   nil,
			Origin:                 "https://fetch.example.test/project.git",
			PushURLs:               []string{"https://push.example.test/project.git"},
			RemoteWorkspace:        true,
			PlainDirectory:         false,
			BaseCommit:             strings.Repeat("a", 40),
			HeadCommit:             strings.Repeat("a", 40),
			Branch:                 &branch,
		},
		CommittedBundle:   []byte{},
		StagedPatch:       []byte{},
		UnstagedPatch:     []byte{},
		UntrackedTar:      []byte{},
		OperationPayloads: nil,
		LinkedWorktrees:   []checkpoint.LinkedWorktreeSnapshot{},
	}
}

func WriteNetworkCheckpointArchive(directory string, sessionID string, eventFrontier uint64) core.CheckpointMetadata {
	return writeCheckpointArchive(directory, sessionID, eventFrontier, []checkpoint.RepositorySnapshot{NetworkCheckpointRepository(sessionID)}, nil)
}

func writeCheckpointArchive(directory string, sessionID string, eventFrontier uint64, repositories []checkpoint.RepositorySnapshot, nativeArtifacts []core.NativeArtifact) core.CheckpointMetadata {
	input := CheckpointArchiveInput(sessionID, eventFrontier, repositories, nativeArtifacts)
	return WriteCheckpointArchiveInput(directory, sessionID, input)
}

func WriteCheckpointArchiveInput(directory string, sessionID string, input checkpoint.ArchiveInput) core.CheckpointMetadata {
	archivePath := filepath.Join(directory, sessionID+".hel.zip")
	verified, err := checkpoint.WriteArchiveAtomic(archivePath, &input)
	fixturePanic(err)
	return core.CheckpointMetadata{
		ArchivePath:   archivePath,
		Sha256:        verified.ArchiveSha256,
		CreatedAt:     "2026-08-14T12:00:00Z",
		EventFrontier: input.CanonicalSession.EventFrontier,
	}
}

func CheckpointArchiveInput(sessionID string, eventFrontier uint64, repositories []checkpoint.RepositorySnapshot, nativeArtifacts []core.NativeArtifact) checkpoint.ArchiveInput {
	context := core.DefaultContextHistory()
	assessment, err := core.SerdeJSON(core.Checkpoint{
		OpenRequest: nil,
		Version:     1,
		Context:     &context,
		Assessment:  nil,
		Continuation: core.ContinuationState{
			Suppressed: true,
		},
		CapacityRetry:  nil,
		TurnCompletion: nil,
	})
	fixturePanic(err)
	digest := core.EventFrontierGenesisDigest
	if eventFrontier != 0 {
		digest = strings.Repeat("a", 64)
	}
	var lastActivityAtMs *int64
	if eventFrontier > 0 {
		activity := int64(1_234)
		lastActivityAtMs = &activity
	}
	return checkpoint.ArchiveInput{
		Session: core.SessionManifest{
			ID:              sessionID,
			Title:           "checkpoint gate",
			HarnessKind:     core.HarnessKindCodex,
			ProfileID:       "codex",
			NativeSessionID: "native-session",
			CreatedAt:       "2026-08-12T00:00:00Z",
			CheckpointedAt:  "2026-08-14T12:00:00Z",
			HelVersion:      "test",
			RelayVersion:    "test",
			AdapterVersion:  "test",
		},
		Target: core.TargetManifest{
			TemplateID: "local",
			TargetKind: "local-bare",
			Details:    map[string]string{},
		},
		Bundle: core.BundleManifest{
			ID:                "project",
			PrimaryRepository: "project",
		},
		CanonicalSession: core.CanonicalSessionSnapshot{
			UncertainSteering:    nil,
			PendingPromptContext: nil,
			CommandLedger:        nil,
			NotificationStack:    nil,
			NativeUseEvidence:    nil,
			AssessmentState:      assessment,
			EventFrontier:        eventFrontier,
			EventFrontierDigest:  digest,
			Session: core.CanonicalSessionState{
				Execution:        core.CanonicalExecutionState{State: core.CanonicalExecutionStateIdle},
				LastActivityAtMs: lastActivityAtMs,
				SessionTitle:     nil,
				Configuration:    core.SessionConfiguration{},
			},
			Transcript:    []core.CanonicalTranscriptItem{},
			QueuedPrompts: []core.CanonicalQueuedPrompt{},
			Mailbox:       nil,
		},
		NativeArtifacts: nativeArtifacts,
		Repositories:    repositories,
	}
}

// Config with one container target, one local bare target, and one SSH
// bare target, which is every shape `resume_compatibility` distinguishes.
func ResumeCompatibilityConfig() core.Config {
	config := core.DefaultConfig()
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
	config.Targets["local-bare"] = core.TargetTemplateLocalBare{}
	user := "dev"
	config.Targets["ssh-bare"] = core.TargetTemplateSshBare{
		SSH: core.SshConnection{
			Host:         "builder",
			User:         &user,
			IdentityFile: nil,
			ExtraArgs:    []string{},
		},
		Permissions:     core.PermissionModeYolo,
		WorkspacePrefix: ".local/share/hel/workspaces",
	}
	return config
}

func RawSessionOn(targetTemplateID string, directory string) core.SessionRecord {
	session := store.CheckpointTestSession("0123456789abcdef0123456789abcdef")
	session.State = core.SessionStateStopped
	session.BundleID = "remote-project-abcdef"
	session.ProjectDirectory = &directory
	session.TargetTemplateID = targetTemplateID
	return session
}

func ManagedRawSession(target core.ManagedWorktreeTarget) core.SessionRecord {
	sessionID := "0123456789abcdef0123456789abcdef"
	repository := "/home/dev/project"
	worktreeRoot := filepath.Join(repository, ".mj", "worktrees", sessionID)
	targetTemplateID := "local-bare"
	if _, local := target.(core.ManagedWorktreeTargetLocal); !local {
		targetTemplateID = "ssh-bare"
	}
	session := RawSessionOn(targetTemplateID, worktreeRoot)
	session.ManagedWorktree = &core.ManagedWorktree{
		Kind:                   core.ManagedCheckoutKindWorktree,
		SourceProjectDirectory: repository,
		SourceRepository:       repository,
		WorktreeRoot:           worktreeRoot,
		Branch:                 "mj/" + sessionID,
		Target:                 target,
		BaseCommit:             nil,
	}
	return session
}

func SSHWorktreeTarget() core.ManagedWorktreeTarget {
	target, err := client.ManagedWorktreeTarget(ResumeCompatibilityConfig().Targets["ssh-bare"])
	fixturePanic(err)
	return target
}

func CommittedRepository(t TempDirer) string {
	directory := t.TempDir()
	store.TestGit(directory, []string{"init", "--initial-branch=master"})
	store.TestGit(directory, []string{"config", "user.name", "Hel Tests"})
	store.TestGit(directory, []string{"config", "user.email", "hel@example.invalid"})
	fixturePanic(os.Mkdir(filepath.Join(directory, "nested"), 0o777))
	fixturePanic(os.WriteFile(filepath.Join(directory, "nested", "file.txt"), []byte("base\n"), 0o666))
	store.TestGit(directory, []string{"add", "."})
	store.TestGit(directory, []string{"commit", "-m", "base"})
	return directory
}

// The network URL a fixture checkout records for its remote. Git reaches the
// bare repository on disk through `insteadOf`, so the code under test sees
// real network provenance without a network.
const FixtureFetchURL = "https://fetch.example.test/repo.git"

// A committed checkout whose `origin` is a bare repository on disk behind
// [`FIXTURE_FETCH_URL`], with `master` already pushed.
func CheckoutWithNetworkRemote(t TempDirer) (string, string, string) {
	checkout := CommittedRepository(t)
	remoteParent, remote := NetworkRemoteFor(t, checkout)
	return checkout, remoteParent, remote
}

// Give an existing checkout the pushed network remote a conversion requires.
func NetworkRemoteFor(t TempDirer, checkout string) (string, string) {
	remoteParent := t.TempDir()
	remote := filepath.Join(remoteParent, "remote.git")
	output, err := core.Capture(context.Background(), exec.Command("git", "init", "--bare", "--initial-branch=master", remote))
	fixturePanic(err)
	if !output.Status.Success() {
		panic(fmt.Sprintf("git init --bare failed: %s", core.LossyUTF8(output.Stderr)))
	}
	store.TestGit(checkout, []string{"remote", "add", "origin", remote})
	store.TestGit(checkout, []string{"push", "--set-upstream", "origin", "master"})
	// `git remote get-url` applies `insteadOf` rewrites, so the rewrite cannot
	// live in this repository's configuration: the checkout records the network
	// URL, and only the commands that really reach a remote are rewritten, by
	// `FixtureRemoteExecutor`.
	store.TestGit(checkout, []string{"remote", "set-url", "origin", FixtureFetchURL})
	return remoteParent, remote
}

// Rewrites the fixture's network URL for the steps that really contact a
// remote, the way `FixtureTransport` does in `network_git`.
type FixtureRemoteExecutor struct {
	core.CommandExecutorDefaults
	remote string
}

// Rust: `CommandExecutor::pause_deadline`.
func (f *FixtureRemoteExecutor) PauseDeadline() *core.DeadlinePause {
	return core.DeadlinePauseNone()
}

// Rust: `CommandExecutor::cancellation_requested_without_deadline`.
func (f *FixtureRemoteExecutor) CancellationRequestedWithoutDeadline() bool {
	return f.CancellationRequested()
}

// Rust: `CommandExecutor::execute_without_deadline`.
func (f *FixtureRemoteExecutor) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	return f.Execute(command)
}

// Rust: `CommandExecutor::execute_with_stdin_without_deadline`.
func (f *FixtureRemoteExecutor) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	return f.ExecuteWithStdin(command, input)
}

// Rust: the trait default of `CommandExecutor::execute_cleanup`.
func (f *FixtureRemoteExecutor) ExecuteCleanup(command *core.CommandSpec) (core.CommandOutput, error) {
	return f.Execute(command)
}

// Rust: the trait default of `CommandExecutor::execute_cleanup_with_timeout`.
func (f *FixtureRemoteExecutor) ExecuteCleanupWithTimeout(command *core.CommandSpec, _ time.Duration) (core.CommandOutput, error) {
	return f.ExecuteCleanup(command)
}

// Rust: `CommandExecutor::execute`.
func (f *FixtureRemoteExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	rewritten := f.rewrite(command)
	return core.ProcessExecutor{}.Execute(&rewritten)
}

// Rust: `CommandExecutor::execute_with_stdin`.
func (f *FixtureRemoteExecutor) ExecuteWithStdin(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	rewritten := f.rewrite(command)
	return core.ProcessExecutor{}.ExecuteWithStdin(&rewritten, input)
}

func (f *FixtureRemoteExecutor) rewrite(command *core.CommandSpec) core.CommandSpec {
	rewritten := *command
	if rewritten.Program != "git" {
		panic(fmt.Sprintf("assertion `left == right` failed: the fixture executes only Git\n  left: %s\n right: \"git\"", core.RustDebugString(rewritten.Program)))
	}
	// Rewrite only the commands that contact the remote. Rewriting
	// `remote get-url` would hide the network URL the checkout records.
	if slices.ContainsFunc(rewritten.Args, func(argument string) bool { return argument == "ls-remote" || argument == "fetch" }) {
		args := []string{"-c", fmt.Sprintf("url.%s.insteadOf=%s", f.remote, FixtureFetchURL)}
		rewritten.Args = append(args, rewritten.Args...)
	}
	return rewritten
}

// A managed raw session whose worktree really exists in `repository`.
func ManagedWorktreeSession(repository string, sessionID string) core.SessionRecord {
	return managedCheckoutSession(repository, sessionID, core.ManagedCheckoutKindWorktree)
}

// A managed raw session on an isolated clone of `repository`, created the
// way a session's clone is, so its `origin` is the one `repository` has.
// Rust: #[cfg(unix)]
func ManagedCloneSession(repository string, sessionID string) core.SessionRecord {
	return managedCheckoutSession(repository, sessionID, core.ManagedCheckoutKindClone)
}

func managedCheckoutSession(repository string, sessionID string, kind core.ManagedCheckoutKind) core.SessionRecord {
	directory := ".mj/worktrees"
	if kind == core.ManagedCheckoutKindClone {
		directory = ".mj/clones"
	}
	// Production records the owning repository's head when the worktree is
	// created; tests need the same base.
	baseCommit := store.TestGit(repository, []string{"rev-parse", "HEAD"})
	worktree := core.ManagedWorktree{
		Kind:                   kind,
		SourceProjectDirectory: repository,
		SourceRepository:       repository,
		WorktreeRoot:           filepath.Join(repository, directory, sessionID),
		Branch:                 "mj/" + sessionID,
		Target:                 core.ManagedWorktreeTargetLocal{},
		BaseCommit:             &baseCommit,
	}
	fixturePanic(createManagedWorktree(&core.ProcessExecutor{}, &worktree, nil, primaryCheckoutRequirementClean, nil))
	session := store.CheckpointTestSession(sessionID)
	session.State = core.SessionStateStopped
	session.BundleID = "remote-project-abcdef"
	session.TargetTemplateID = "local-bare"
	runtimeSettings := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalBare{})
	session.TargetRuntime = &runtimeSettings
	root := worktree.WorktreeRoot
	session.ProjectDirectory = &root
	session.ManagedWorktree = &worktree
	return session
}

// An executor that fails the test if anything runs a command through it.
//
// `reason` names the step that was supposed to avoid running anything, so a
// failure says which expectation broke as well as which command ran.
type RefusingExecutor struct {
	core.CommandExecutorDefaults
	Value string
}

// Rust: `CommandExecutor::pause_deadline`.
func (r *RefusingExecutor) PauseDeadline() *core.DeadlinePause {
	return core.DeadlinePauseNone()
}

// Rust: `CommandExecutor::cancellation_requested_without_deadline`.
func (r *RefusingExecutor) CancellationRequestedWithoutDeadline() bool {
	return r.CancellationRequested()
}

// Rust: `CommandExecutor::execute_without_deadline`.
func (r *RefusingExecutor) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	return r.Execute(command)
}

// Rust: `CommandExecutor::execute_with_stdin_without_deadline`.
func (r *RefusingExecutor) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	return r.ExecuteWithStdin(command, input)
}

// Rust: the trait default of `CommandExecutor::execute_cleanup`.
func (r *RefusingExecutor) ExecuteCleanup(command *core.CommandSpec) (core.CommandOutput, error) {
	return r.Execute(command)
}

// Rust: the trait default of `CommandExecutor::execute_cleanup_with_timeout`.
func (r *RefusingExecutor) ExecuteCleanupWithTimeout(command *core.CommandSpec, _ time.Duration) (core.CommandOutput, error) {
	return r.ExecuteCleanup(command)
}

// Rust: `CommandExecutor::execute`.
func (r *RefusingExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	panic(fmt.Sprintf("%s unexpectedly ran %s: %+v", r.Value, command.Program, *command))
}

// Start a real checkpoint-only worker, hold its dispatch, then simulate a crash.
// Rust: #[cfg(unix)]
func SeedDeadWorkerMoveHold(ctx context.Context, controller *Controller, admission *core.SessionAdmission, operation *core.MoveOperation, executor core.CommandExecutor) error {
	id := operation.Selection.SessionID
	backend, root, err := controller.workerPlacement(ctx, id)
	if err != nil {
		return err
	}
	plan, err := targets.ReconnectPlan(&backend, id)
	if err != nil {
		return err
	}
	if len(plan.Commands) == 0 {
		return errors.New("missing reconnect command")
	}
	reconnect := plan.Commands[0]
	owner, err := store.WorkerPermitAcquire(ctx, id, admission)
	if err != nil {
		return err
	}
	defer owner.Release()
	relay, err := controller.restartWorkerForCheckpointOnly(owner.Scope(ctx), id, executor, &backend, root, &reconnect)
	if err != nil {
		return err
	}
	status, err := relay.Client.Status(ctx)
	if err != nil {
		relay.Close()
		return err
	}
	if status.StoreID == nil {
		relay.Close()
		return errors.New("missing relay store")
	}
	storeID := *status.StoreID
	operation.InPlaceState.FenceDispatch(storeID)
	if err := store.SaveMoveOperation(operation); err != nil {
		relay.Close()
		return err
	}
	held, err := relay.Client.HoldInPlaceMoveDispatch(ctx, operation.OperationID, storeID)
	if err != nil {
		relay.Close()
		return err
	}
	operation.InPlaceState.RecordHeldCommandIDs(held)
	if err := store.SaveMoveOperation(operation); err != nil {
		relay.Close()
		return err
	}
	relay.Close()
	// This fixture deliberately simulates an abrupt worker death.
	return workerstaging.KillRetiredWorker(owner, executor, &backend, root)
}

// fixturePanic is Rust's `unwrap()` on a fixture step.
func fixturePanic(err error) {
	if err != nil {
		panic(err)
	}
}

// PublicationTestMirror captures the clone's Git state in the test mirror.
func PublicationTestMirror(session *core.SessionRecord) checkpoint.Manifest {
	source := session.ManagedWorktree.SourceRepository
	primary := "project"
	dir := core.CurrentDataLayout().SessionMirrorBuildDir(session.ID, "")
	files := MirrorGitParts(session.ID, []string{"project"})
	snapshot, err := checkpoint.CaptureLiveWorkspaceSnapshot(checkpoint.SystemGit{}, source, filepath.Join(dir, "pack"), nil, nil)
	fixturePanic(err)
	metadata, err := core.SerdeJSON(snapshot.Metadata)
	fixturePanic(err)
	for i, part := range files {
		if part.Path == "git/project/metadata.json" {
			fixturePanic(os.WriteFile(filepath.Join(dir, part.Storage), metadata, 0o600))
			files[i] = wholeFileManifestEntry(part.Path, part.Storage, metadata)
		}
	}
	ordinal := uint64(0)
	return checkpoint.Manifest{
		Files:               files,
		RepositoriesCovered: []string{"project"},
		PrimaryRepository:   &primary,
		Trigger:             "suspend",
		Git:                 core.GitCaptureCaptured{},
		GitOrdinal:          &ordinal,
	}
}

// PublicationTestDeltaArchive saves the clone's current workspace snapshot.
func PublicationTestDeltaArchive(archiveDir string, session *core.SessionRecord) {
	source := session.ManagedWorktree.SourceRepository
	snapshot, err := checkpoint.CaptureWorkspaceSnapshot(checkpoint.SystemGit{}, source,
		checkpoint.CheckoutOwnershipManaged(), filepath.Join(archiveDir, "origin-delta.pack"), checkpoint.CaptureConsent{}, nil)
	fixturePanic(err)
	repository := checkpoint.RepositorySnapshot{
		OriginDeltaPack: snapshot.Pack,
		Metadata: core.RepositoryMetadata{
			ID: "project", RelativeDestination: "project",
			Origin:      *snapshot.Metadata.OriginURL,
			HeadCommit:  snapshot.Metadata.Head.Commit,
			OriginDelta: &snapshot.Metadata,
		},
	}
	input := CheckpointArchiveInput(session.ID, 0, []checkpoint.RepositorySnapshot{repository}, nil)
	record := WriteCheckpointArchiveInput(archiveDir, session.ID, input)
	session.Checkpoint = &record
}
