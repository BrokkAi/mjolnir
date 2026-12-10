// Port of the tests of mj-controller/src/controller/lifecycle/tests.rs from
// `suspend_without_checkpoint_runs_before_close_before_parent_teardown` through
// `legacy_destroying_finishes_from_installed_checkpoint_without_relay_or_export`
// (part C). The helpers and executors they share are in
// controller_lifecycle_tests_support_test.go.
//
// Go-only changes:
//
//   - Rust's `#[cfg_attr(windows, ignore = ..)]` and `#[cfg(unix)]` are
//     `runtime.GOOS` skips at the top of the test, before any child starts.
//   - A Rust `unwrap_err()` / `expect_err()` on an `Ok` panics; here
//     `lifecycleCError` fails the test.
//   - `{error:#}` is `alternateErrorText(err)` (the chain joined by ": ").
//   - `downcast_ref::<LifecycleFailureReason>()` is `errors.As` with a
//     `sessiontypes.LifecycleFailureReason`.
//   - Executors Rust declares inside a test body are package-level types
//     prefixed with the test they belong to.

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// Rust: `#[cfg_attr(windows, ignore = reason)]`.
func lifecycleCSkipOnWindows(t *testing.T, reason string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip(reason)
	}
}

// Rust: `#[cfg(unix)]`.
func lifecycleCRequireUnix(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("Rust: #[cfg(unix)]")
	}
}

// Rust: `#[cfg(target_os = "linux")]`.
func lifecycleCRequireLinux(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip(`Rust: #[cfg(target_os = "linux")]`)
	}
}

// The windows `ignore` reason of the tests that run a local bare fixture.
const lifecycleCLocalBareIgnored = "#1291: local bare fixture; a Windows controller runs no local bare sessions"

// Rust `Result::unwrap_err` / `expect_err`: an `Ok` is the test's failure.
func lifecycleCError(t *testing.T, err error, what string) error {
	t.Helper()
	if err == nil {
		t.Fatalf("%s", what)
	}
	return err
}

// A controller whose state holds one session. Rust spells it out as
// `Controller { config, state: State { sessions: [(id, session)].collect(),
// ..State::default() } }`.
func lifecycleCController(config core.Config, sessionID string, session core.SessionRecord) Controller {
	state := core.NewStateState()
	state.Sessions.Insert(sessionID, session)
	return Controller{Config: config, State: state}
}

// A default configuration with the named local bare target.
func lifecycleCLocalBareConfig(name string) core.Config {
	config := core.DefaultConfig()
	config.Targets[name] = core.TargetTemplateLocalBare{}
	return config
}

func lifecycleCLossyChain(err error) string { return alternateErrorText(err) }

// Rust: `error.downcast_ref::<LifecycleFailureReason>()`.
func lifecycleCReason(err error) (sessiontypes.LifecycleFailureReason, bool) {
	var reason sessiontypes.LifecycleFailureReason
	if errors.As(err, &reason) {
		return reason, true
	}
	return 0, false
}

func lifecycleCRequireSuspendPending(t *testing.T, err error) {
	t.Helper()
	reason, ok := lifecycleCReason(err)
	if !ok || reason != sessiontypes.LifecycleFailureReasonSuspendPending {
		t.Fatalf("reason = %v, %v; error: %s", reason, ok, lifecycleCLossyChain(err))
	}
}

// The consent an explicit suspend without a checkpoint carries.
func lifecycleCWithoutCheckpointConsent(confirm bool) core.SuspendConsent {
	return core.SuspendConsent{WithoutCheckpoint: true, ConfirmNoCheckpoint: confirm, HistoryOnly: false}
}

func lifecycleCGit(directory string, args ...string) string {
	return store.TestGit(directory, args)
}

func TestSuspendWithoutCheckpointRunsBeforeCloseBeforeParentTeardown(t *testing.T) {
	lifecycleCSkipOnWindows(t, lifecycleCLocalBareIgnored)
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	ctx := t.Context()
	directory := t.TempDir()
	sessionID := "before-close-order"
	workerRoot := filepath.Join(directory, sessionID)
	requireNoError(t, os.MkdirAll(workerRoot, 0o777))

	session := store.CheckpointTestSession(sessionID)
	session.State = core.SessionStateRunning
	session.TargetTemplateID = "local"
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: workerRoot}
	controller := lifecycleCController(lifecycleCLocalBareConfig("local"), sessionID, session)
	PersistControllerFixture(&controller)

	var order async.Mutex[[]string]
	beforeClose := BeforeClose(func(context.Context) error {
		order.With(func(recorded *[]string) { *recorded = append(*recorded, "before_close") })
		return nil
	})
	channels, err := sessionruntime.SpawnSessionManager(ctx)
	requireNoError(t, err)
	admission := store.SessionAdmission(sessionID)
	consent := lifecycleCWithoutCheckpointConsent(true)
	_, err = controller.SuspendSessionManagedControlled(
		ctx,
		&admission,
		sessionID,
		core.ProcessExecutor{},
		&channels.Control,
		&consent,
		beforeClose,
		SuspendSettlementSuspend,
	)
	requireNoError(t, err)
	requireNoError(t, channels.Shutdown.Shutdown(ctx))
	var recorded []string
	order.With(func(order *[]string) { recorded = slices.Clone(*order) })
	if !slices.Equal(recorded, []string{"before_close"}) {
		t.Fatalf("order = %v", recorded)
	}
	if got := controller.State.Sessions.Index(sessionID).State; got != core.SessionStateStopped {
		t.Fatalf("state = %v", got)
	}
}

func TestSuspendPreflightWithoutCheckpointSkipsUnreachableTarget(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	directory := t.TempDir()
	sessionID := "preflight-offline-target"
	archivePath := filepath.Join(directory, "corrupt.zip")
	requireNoError(t, os.WriteFile(archivePath, []byte("corrupted bytes"), 0o666))

	session := store.CheckpointTestSession(sessionID)
	session.State = core.SessionStateRunning
	session.TargetTemplateID = "remote"
	session.Target = core.TargetLocatorLocalPodman{
		ContainerID:      "mj-offline",
		BorrowedFrom:     nil,
		WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{},
	}
	session.Checkpoint = &core.CheckpointMetadata{
		ArchivePath:   archivePath,
		Sha256:        "0000000000000000000000000000000000000000000000000000000000000000",
		CreatedAt:     "2026-11-21T00:00:00Z",
		EventFrontier: 1,
	}
	controller := lifecycleCController(core.DefaultConfig(), sessionID, session)
	PersistControllerFixture(&controller)

	preflight, err := controller.SuspendPreflight(sessionID, false, true, false, failingExecutor{})
	if err != nil {
		t.Fatalf("without_checkpoint preflight must not contact unreachable target: %v", err)
	}
	existing := preflight.ExistingCheckpoint
	if existing == nil {
		t.Fatal("existing_checkpoint summary")
	}
	if existing.Verified {
		t.Fatal("corrupt archive must report verified=false")
	}
}

func TestSuspendWithoutCheckpointRefusalDoesNotInvokeBeforeClose(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	ctx := t.Context()
	directory := t.TempDir()
	sessionID := "before-close-refusal"
	archivePath := filepath.Join(directory, "corrupt.zip")
	requireNoError(t, os.WriteFile(archivePath, []byte("corrupted bytes"), 0o666))

	session := store.CheckpointTestSession(sessionID)
	session.State = core.SessionStateRunning
	session.TargetTemplateID = "local"
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: "/workers/" + sessionID}
	session.Checkpoint = &core.CheckpointMetadata{
		ArchivePath:   archivePath,
		Sha256:        "0000000000000000000000000000000000000000000000000000000000000000",
		CreatedAt:     "2026-11-21T00:00:00Z",
		EventFrontier: 1,
	}
	controller := lifecycleCController(lifecycleCLocalBareConfig("local"), sessionID, session)
	PersistControllerFixture(&controller)

	var called atomic.Bool
	beforeClose := BeforeClose(func(context.Context) error {
		called.Store(true)
		return nil
	})
	channels, err := sessionruntime.SpawnSessionManager(ctx)
	requireNoError(t, err)
	admission := store.SessionAdmission(sessionID)
	consent := lifecycleCWithoutCheckpointConsent(false)
	_, err = controller.SuspendSessionManagedControlled(
		ctx,
		&admission,
		sessionID,
		failingExecutor{},
		&channels.Control,
		&consent,
		beforeClose,
		SuspendSettlementSuspend,
	)
	err = lifecycleCError(t, err, "the suspend without a verified checkpoint succeeded")
	requireNoError(t, channels.Shutdown.Shutdown(ctx))
	if !strings.Contains(lifecycleCLossyChain(err), "No verified checkpoint exists") {
		t.Fatalf("expected refusal, got: %s", lifecycleCLossyChain(err))
	}
	if called.Load() {
		t.Fatal("before_close must not be invoked when without_checkpoint is refused")
	}
}

func TestSuspendPreflightAndCaptureAlignSessionKeepDirShownConsent(t *testing.T) {
	lifecycleCSkipOnWindows(t, lifecycleCLocalBareIgnored)
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	directory := t.TempDir()
	sessionID := "keep-dir-roundtrip"
	repo := filepath.Join(directory, sessionID)
	requireNoError(t, os.MkdirAll(repo, 0o777))
	lifecycleCGit(repo, "init", "-b", "main")
	lifecycleCGit(repo, "config", "user.name", "Test")
	lifecycleCGit(repo, "config", "user.email", "test@example.com")
	requireNoError(t, os.WriteFile(filepath.Join(repo, "README.md"), []byte("hello\n"), 0o666))
	lifecycleCGit(repo, "add", "README.md")
	lifecycleCGit(repo, "commit", "-m", "init")
	head := lifecycleCGit(repo, "rev-parse", "HEAD")

	requireNoError(t, os.WriteFile(filepath.Join(repo, ".git/info/exclude"), []byte("/.mj/keep/\n"), 0o666))
	keepDir, err := checkpoint.SessionKeepDir(repo, sessionID)
	requireNoError(t, err)
	requireNoError(t, os.MkdirAll(filepath.Join(keepDir, "sub"), 0o777))
	requireNoError(t, os.WriteFile(filepath.Join(keepDir, "sub", "notes.txt"), []byte("keep note\n"), 0o666))
	requireNoError(t, os.WriteFile(filepath.Join(keepDir, "ignored.txt"), []byte("direct keep file\n"), 0o666))
	// Legacy direct file under `.mj/keep/` and another subdirectory must also
	// be surfaced and require consent before deleting a managed checkout.
	checkoutKeep := checkpoint.CheckoutKeepDir(repo)
	requireNoError(t, os.WriteFile(filepath.Join(checkoutKeep, "legacy.txt"), []byte("legacy keep file\n"), 0o666))
	requireNoError(t, os.MkdirAll(filepath.Join(checkoutKeep, "other-session"), 0o777))
	requireNoError(t, os.WriteFile(filepath.Join(checkoutKeep, "other-session", "sibling.txt"), []byte("sibling keep file\n"), 0o666))

	session := store.CheckpointTestSession(sessionID)
	session.State = core.SessionStateRunning
	session.TargetTemplateID = "local"
	session.Project = nil
	session.ProjectDirectory = nil
	session.ManagedWorktree = nil
	session.Checkout = &core.ExactCheckout{
		RepositoryID:   "workspace",
		Commit:         head,
		Branch:         nil,
		NoLaterHistory: true,
	}
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(directory, sessionID)}
	launchBase := head
	session.LaunchBase = &launchBase
	controller := lifecycleCController(lifecycleCLocalBareConfig("local"), sessionID, session)
	PersistControllerFixture(&controller)

	preflight, err := controller.SuspendPreflight(sessionID, false, false, false, core.ProcessExecutor{})
	requireNoError(t, err)
	keepPaths := []string{}
	for _, entry := range preflight.KeepDirEntries {
		keepPaths = append(keepPaths, entry.Path)
	}
	if len(keepPaths) != 4 {
		t.Fatalf("expected legacy, sibling, and session keep files: %v", keepPaths)
	}
	for _, want := range []string{
		"legacy.txt",
		filepath.FromSlash("other-session/sibling.txt"),
		filepath.Join(sessionID, "ignored.txt"),
		filepath.Join(sessionID, filepath.FromSlash("sub/notes.txt")),
	} {
		if !slices.Contains(keepPaths, want) {
			t.Fatalf("keep paths %v lack %s", keepPaths, want)
		}
	}
	if len(preflight.Untracked) != 0 {
		t.Fatalf("keep files must not be duplicated in untracked: %v", preflight.Untracked)
	}
	_, err = controller.PreflightOriginDeltaSuspension(sessionID, &core.SuspendConsent{}, core.ProcessExecutor{})
	preflightRefused := lifecycleCError(t, err, "preflight_origin_delta_suspension must refuse unconsented keep files")
	preflightRefusedText := lifecycleCLossyChain(preflightRefused)
	if !(strings.Contains(preflightRefusedText, ".mj/keep/legacy.txt") &&
		strings.Contains(preflightRefusedText, fmt.Sprintf(".mj/keep/%s/ignored.txt", sessionID)) &&
		!strings.Contains(preflightRefusedText, fmt.Sprintf(".mj/keep/%s/%s/", sessionID, sessionID))) {
		t.Fatalf("refusal must show actual keep paths without doubling session_id: %s", preflightRefusedText)
	}

	shown := preflight.ShownConsent()
	consent := shown.CaptureConsent()
	input, err := checkpoint.CutoffSnapshotInput(
		"workspace",
		repo,
		&sessionID,
		[]string{head},
		filepath.Join(directory, "workspace.pack"),
	)
	requireNoError(t, err)
	checkout := core.CheckoutKey{RepositoryID: "workspace", CheckoutPath: ""}
	if input.KeepDir == nil {
		t.Fatal("the cutoff input has no keep dir")
	}
	if err := checkpoint.CheckKeepDirConsent(checkout, *input.KeepDir, consent.Untracked, nil); err != nil {
		t.Fatalf("capture check_keep_dir_consent must accept Shown consent built from preflight: %v", err)
	}
	_, err = checkpoint.CaptureSessionSnapshot(
		checkpoint.SystemGit{},
		[]checkpoint.RepositoryInput{input},
		checkpoint.SessionCaptureConsent{},
	)
	refused := lifecycleCError(t, err, "capture_session_snapshot must refuse unconsented keep_dir contents")
	if !strings.Contains(lifecycleCLossyChain(refused), "legacy.txt") {
		t.Fatalf("expected legacy.txt in refusal: %s", lifecycleCLossyChain(refused))
	}
	sessionConsent := checkpoint.SessionCaptureConsent{Repositories: map[string]core.CaptureConsent{"workspace": consent}}
	if _, err := checkpoint.CaptureSessionSnapshot(checkpoint.SystemGit{}, []checkpoint.RepositoryInput{input}, sessionConsent); err != nil {
		t.Fatalf("capture_session_snapshot must succeed with Shown consent built from preflight: %v", err)
	}
}

// What the older worker's nested `CaptureConsent` reads of the consent: it
// accepts unknown fields, so it drops `move_keep`.
type moveKeepPreflightLegacyCaptureConsent struct {
	Untracked  core.UntrackedConsent `json:"untracked"`
	Operations core.OperationConsent `json:"operations"`
}

// Hard-won: #1660: Move asked for discard consent for files its keep stream carries.
func TestMoveKeepPreflightAndCaptureShareSourceSelection(t *testing.T) {
	lifecycleCRequireUnix(t)
	name := "move_keep_preflight_and_capture_share_source_selection"
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	ctx := t.Context()
	temp := t.TempDir()
	// Reach the checkout through a symlink, as macOS reaches its temporary
	// directory (`/var` is `/private/var`): Git reports the resolved top
	// level, and the keep stream must still match the recorded checkout.
	requireNoError(t, os.Mkdir(filepath.Join(temp, "resolved"), 0o777))
	requireNoError(t, os.Symlink(filepath.Join(temp, "resolved"), filepath.Join(temp, "linked")))
	directory := filepath.Join(temp, "linked")
	origin, repo := initManagedCloneWithOrigin(t, directory, name)
	sourceRoot, err := checkpoint.SessionKeepDir(repo, name)
	requireNoError(t, err)
	keepRoot := checkpoint.CheckoutKeepDir(repo)
	outside := filepath.Join(directory, "outside")
	lifecycleCGit(repo, "worktree", "add", "--detach", outside)
	lifecycleCGit(repo, "worktree", "lock", outside)
	requireNoError(t, os.WriteFile(filepath.Join(repo, ".git/info/exclude"), []byte("/.mj/keep/\n"), 0o666))
	requireNoError(t, os.MkdirAll(filepath.Join(sourceRoot, "excluded"), 0o777))
	requireNoError(t, os.WriteFile(filepath.Join(sourceRoot, "evidence.txt"), []byte("carry this"), 0o666))
	requireNoError(t, os.WriteFile(filepath.Join(sourceRoot, "excluded/cache.dat"), []byte("cache data"), 0o666))
	requireNoError(t, os.WriteFile(filepath.Join(keepRoot, "legacy.txt"), []byte("older scratch"), 0o666))
	requireNoError(t, os.Mkdir(filepath.Join(keepRoot, "sibling"), 0o777))
	requireNoError(t, os.WriteFile(filepath.Join(keepRoot, "sibling/note.txt"), []byte("sibling scratch"), 0o666))
	requireNoError(t, os.WriteFile(filepath.Join(repo, "untracked.txt"), []byte("untracked data"), 0o666))

	session := store.CheckpointTestSession(name)
	session.State = core.SessionStateRunning
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(directory, name)}
	attachLocalManagedClone(&session, repo, origin)
	controller := lifecycleCController(core.DefaultConfig(), name, session)
	PersistControllerFixture(&controller)

	source := controller.State.Sessions.Index(name)
	backend, _, err := controller.workerPlacement(ctx, name)
	requireNoError(t, err)
	sourceKeepDirectory, err := controller.moveSourceKeepDir(source, &backend, core.ProcessExecutor{})
	requireNoError(t, err)
	keep, err := core.NewMoveKeep(sourceKeepDirectory, []string{"./excluded"})
	requireNoError(t, err)
	captureInput, err := checkpoint.ManagedCloneSnapshotInput(
		HostCheckoutRepository,
		repo,
		&name,
		filepath.Join(directory, "workspace.pack"),
		nil,
	)
	requireNoError(t, err)
	capture := func(consent core.CaptureConsent) error {
		_, err := checkpoint.CaptureSessionSnapshot(
			checkpoint.SystemGit{},
			[]checkpoint.RepositoryInput{captureInput},
			checkpoint.SessionCaptureConsent{Repositories: map[string]core.CaptureConsent{captureInput.ID: consent}},
		)
		return err
	}
	blocked, _, err := controller.checkpointPreflight(
		name,
		true,
		false,
		false,
		preflightCapture{V0: &keep, V1: nil},
		core.ProcessExecutor{},
	)
	requireNoError(t, err)
	if len(blocked.Blockers) == 0 {
		t.Fatal("the unrepresented worktree raised no blocker")
	}
	blocker := blocked.Blockers[0].Remedy
	if !strings.Contains(blocker, "unrepresented worktree") {
		t.Fatalf("%s", blocker)
	}
	if !strings.Contains(blocker, "worktree unlock") {
		t.Fatalf("%s", blocker)
	}
	_, err = controller.checkOriginDeltaPreflight(name, &core.SuspendConsent{}, &keep, nil, core.ProcessExecutor{})
	refusal := lifecycleCError(t, err, "the Move preflight accepted an unrepresented worktree")
	if !strings.Contains(lifecycleCLossyChain(refusal), blocker) {
		t.Fatalf("%s", lifecycleCLossyChain(refusal))
	}
	captureRefusal := lifecycleCError(t, capture(core.CaptureConsent{}), "the capture accepted an unrepresented worktree")
	if !strings.Contains(lifecycleCLossyChain(captureRefusal), blocker) {
		t.Fatalf("%s", lifecycleCLossyChain(captureRefusal))
	}
	lifecycleCGit(repo, "worktree", "unlock", outside)
	lifecycleCGit(repo, "worktree", "remove", outside)

	preflight, skips, err := controller.checkpointPreflight(
		name,
		true,
		false,
		false,
		preflightCapture{V0: &keep, V1: nil},
		core.ProcessExecutor{},
	)
	requireNoError(t, err)
	wantSkips := []struct {
		V0 string
		V1 uint64
	}{{V0: "excluded", V1: 10}}
	if !reflect.DeepEqual(skips, wantSkips) {
		t.Fatalf("skips = %v", skips)
	}
	lost := preflight.UntrackedDisplayPaths()
	wantLost := []string{
		"untracked.txt",
		".mj/keep/legacy.txt",
		fmt.Sprintf(".mj/keep/%s/excluded/cache.dat", name),
		".mj/keep/sibling/note.txt",
	}
	if !slices.Equal(lost, wantLost) {
		t.Fatalf("lost = %v", lost)
	}
	_, err = controller.checkOriginDeltaPreflight(name, &core.SuspendConsent{}, &keep, nil, core.ProcessExecutor{})
	refusalText := lifecycleCLossyChain(lifecycleCError(t, err, "the Move preflight accepted unconsented scratch"))
	for _, path := range lost {
		if !strings.Contains(refusalText, path) {
			t.Fatalf("%s", refusalText)
		}
	}
	if strings.Contains(refusalText, "evidence.txt") {
		t.Fatalf("%s", refusalText)
	}

	shown := preflight.ShownConsent()
	requireNoError(t, os.WriteFile(filepath.Join(repo, "arrived-after-consent.txt"), []byte("late work"), 0o666))
	_, err = controller.checkOriginDeltaPreflight(name, &shown, &keep, nil, core.ProcessExecutor{})
	late := lifecycleCError(t, err, "the Move preflight accepted a file that arrived after consent")
	if !strings.Contains(lifecycleCLossyChain(late), "arrived-after-consent.txt") {
		t.Fatalf("%s", lifecycleCLossyChain(late))
	}
	requireNoError(t, os.Remove(filepath.Join(repo, "arrived-after-consent.txt")))
	currentWorker := shown.CaptureConsent()
	moveKeep := keep
	currentWorker.MoveKeep = &moveKeep
	// The older worker's nested CaptureConsent accepts unknown fields. Its
	// capture still sees carried scratch as uncovered and refuses safely.
	encoded, err := core.SerdeJSON(currentWorker)
	requireNoError(t, err)
	var legacy moveKeepPreflightLegacyCaptureConsent
	requireNoError(t, json.Unmarshal(encoded, &legacy))
	legacyRefusal := lifecycleCError(t, capture(core.CaptureConsent{
		Untracked:  legacy.Untracked,
		Operations: legacy.Operations,
		MoveKeep:   nil,
	}), "the older worker's capture accepted carried scratch")
	if !strings.Contains(lifecycleCLossyChain(legacyRefusal), "evidence.txt") {
		t.Fatalf("%s", lifecycleCLossyChain(legacyRefusal))
	}

	// Files created after preview still travel even though the user's consent
	// only covers the exact lost files they saw.
	requireNoError(t, os.WriteFile(filepath.Join(sourceRoot, "after-preview.txt"), []byte("also carried"), 0o666))
	_, err = controller.checkOriginDeltaPreflight(name, &shown, &keep, nil, core.ProcessExecutor{})
	requireNoError(t, err)
	requireNoError(t, capture(currentWorker))
}

func TestSuspendRefusalIncludesPathsForGroupedExternalWorktrees(t *testing.T) {
	lifecycleCRequireUnix(t)
	name := "suspend_refusal_includes_paths_for_grouped_external_worktrees"
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	// Git reports canonical worktree paths, including macOS /private/var.
	fixtureRoot, err := filepath.EvalSymlinks(t.TempDir())
	requireNoError(t, err)
	origin, repo := initManagedCloneWithOrigin(t, fixtureRoot, name)
	worktrees := []string{
		filepath.Join(fixtureRoot, "outside/first"),
		filepath.Join(fixtureRoot, "outside/second"),
	}
	for _, worktree := range worktrees {
		requireNoError(t, os.MkdirAll(filepath.Dir(worktree), 0o777))
		lifecycleCGit(repo, "worktree", "add", "--detach", worktree)
	}

	for _, worktree := range worktrees {
		requireNoError(t, os.RemoveAll(worktree))
	}

	session := store.CheckpointTestSession(name)
	session.State = core.SessionStateRunning
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(fixtureRoot, name)}
	attachLocalManagedClone(&session, repo, origin)
	controller := lifecycleCController(core.DefaultConfig(), name, session)
	PersistControllerFixture(&controller)

	_, err = controller.PreflightOriginDeltaSuspension(name, &core.SuspendConsent{}, core.ProcessExecutor{})
	refusal := lifecycleCError(t, err, "the preflight accepted grouped external worktrees")
	message := lifecycleCLossyChain(refusal)
	if !strings.Contains(message, "Cannot suspend until these blockers are resolved:") {
		t.Fatalf("%s", message)
	}
	if !strings.Contains(message, "1. External worktrees & Git state (2 items)") {
		t.Fatalf("%s", message)
	}
	for _, worktree := range worktrees {
		if !strings.Contains(message, fmt.Sprintf("\n  - %s", worktree)) {
			t.Fatalf("refusal omitted bulleted %s: %s", worktree, message)
		}
	}
	if !strings.Contains(message, "\n  Fix:") {
		t.Fatalf("refusal omitted Fix line: %s", message)
	}
	if !strings.Contains(message, "worktree remove --force <path>") {
		t.Fatalf("refusal omitted grouped removal command: %s", message)
	}
}

// A dry run that reports no blockers promises a suspend that is not refused
// outright. The close refuses a Move cancelled across targets before it
// sealed a checkpoint, so the preflight must report that Move, from the same
// decision. An in-place Move is reconciled with its worker instead and is
// not predicted.
func TestSuspendPreflightReportsTheUnsealedCancelledMoveTheCloseRefuses(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	sessionID := "preflight-unsealed-move"
	session := store.CheckpointTestSession(sessionID)
	session.State = core.SessionStateError
	session.TargetTemplateID = "remote"
	session.Target = core.TargetLocatorLocalPodman{
		ContainerID:      "mj-unsealed",
		BorrowedFrom:     nil,
		WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{},
	}
	controller := lifecycleCController(core.DefaultConfig(), sessionID, session)
	PersistControllerFixture(&controller)
	destination := "elsewhere"
	operation := core.MoveOperation{
		InPlaceState: core.InPlaceMoveState{Kind: core.InPlaceMoveStateUnfenced},
		OperationID:  "unsealed-move",
		Selection: core.MoveSelection{
			SessionID:        sessionID,
			TargetTemplateID: &destination,
		},
		SourceProfileID:          session.LastProfile,
		SourceTargetTemplateID:   session.TargetTemplateID,
		ConfigurationFingerprint: "test",
		Queue:                    core.ResumeQueueDispositionStart,
		Phase:                    core.MovePhaseCancelled,
		CancellationRequested:    true,
		CreatedAt:                session.CreatedAt,
		UpdatedAt:                session.UpdatedAt,
	}
	requireNoError(t, store.SaveMoveOperation(&operation))

	// Without a checkpoint the preflight reads no Git state, so the Move is
	// the only thing it can report.
	preflight, err := controller.SuspendPreflight(sessionID, true, true, false, failingExecutor{})
	requireNoError(t, err)
	if len(preflight.Blockers) != 1 || preflight.Blockers[0].Kind != core.SuspendBlockerUnsealedMoveSource {
		t.Fatalf("blockers = %+v, want the unsealed Move", preflight.Blockers)
	}
	if preflight.Blockers[0].Remedy != sessiontypes.UnsealedMoveSourceRemedy {
		t.Fatalf("remedy = %q", preflight.Blockers[0].Remedy)
	}
	admission := store.SessionAdmission(sessionID)
	defer admission.Release()
	_, err = controller.SettleSupersededMoveForClose(context.Background(), &admission, sessionID, failingExecutor{}, nil, nil, SuspendSettlementSuspend)
	if !errors.Is(err, sessiontypes.LifecycleFailureReasonUnsealedMoveSource) {
		t.Fatalf("close = %v, want the unsealed Move refusal", err)
	}

	operation.InPlace = true
	requireNoError(t, store.SaveMoveOperation(&operation))
	preflight, err = controller.SuspendPreflight(sessionID, true, true, false, failingExecutor{})
	requireNoError(t, err)
	if len(preflight.Blockers) != 0 {
		t.Fatalf("blockers for an in-place Move = %+v, want none", preflight.Blockers)
	}
}
