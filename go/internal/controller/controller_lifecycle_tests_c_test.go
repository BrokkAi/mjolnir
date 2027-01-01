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
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// Rust: `#[cfg(target_os = "linux")]`.
func lifecycleCRequireLinux(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip(`Rust: #[cfg(target_os = "linux")]`)
	}
}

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
	skipLocalBareOnWindows(t)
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
		SuspendSettlementSuspend, CheckpointRetryWithoutCheckpoint,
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
	// A container placement: a local one is a Windows session on a Windows
	// host, which refuses suspend before it looks at the checkpoint.
	session.TargetTemplateID = "remote"
	session.Target = core.TargetLocatorLocalPodman{
		ContainerID:      "mj-refusal",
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
		SuspendSettlementSuspend, CheckpointRetryWithoutCheckpoint,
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

func TestSuspendPreflightAndCaptureAlignSessionKeepDirConsent(t *testing.T) {
	skipLocalBareOnWindows(t)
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
	for _, entry := range preflight.KeepDirs {
		keepPaths = append(keepPaths, entry.Path)
	}
	if len(keepPaths) != 3 || preflight.KeepDirBytes != 0 {
		t.Fatalf("expected three directories without size: %+v", preflight)
	}
	for _, want := range []string{checkoutKeep, keepDir, filepath.Join(checkoutKeep, "other-session")} {
		if !slices.Contains(keepPaths, want) {
			t.Fatalf("keep paths %v lack %s", keepPaths, want)
		}
	}
	if len(preflight.Untracked) != 0 {
		t.Fatalf("keep files must not be duplicated in untracked: %v", preflight.Untracked)
	}
	admission := store.SessionAdmission(sessionID)
	_, err = controller.PreflightOriginDeltaSuspension(t.Context(), &admission, sessionID, &core.SuspendConsent{}, CheckpointRetryWithoutCheckpoint, core.ProcessExecutor{})
	preflightRefused := lifecycleCError(t, err, "preflight_origin_delta_suspension must refuse unconsented keep files")
	preflightRefusedText := lifecycleCLossyChain(preflightRefused)
	if strings.Count(preflightRefusedText, ".mj/keep/") != 1 {
		t.Fatal(preflightRefusedText)
	}
	shown := preflight.ShownConsent()
	requireNoError(t, os.WriteFile(filepath.Join(keepDir, "ignored.txt"), []byte("changed"), 0o600))
	requireNoError(t, os.WriteFile(filepath.Join(keepDir, "added"), []byte("new"), 0o600))
	_, err = controller.PreflightOriginDeltaSuspension(t.Context(), &admission, sessionID, &shown, CheckpointRetryWithoutCheckpoint, core.ProcessExecutor{})
	requireNoError(t, err)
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
		t.Fatalf("capture check_keep_dir_consent must accept session consent: %v", err)
	}
	_, err = checkpoint.CaptureSessionSnapshot(
		checkpoint.SystemGit{},
		[]checkpoint.RepositoryInput{input},
		checkpoint.SessionCaptureConsent{},
	)
	refused := lifecycleCError(t, err, "capture_session_snapshot must refuse unconsented keep_dir contents")
	if !strings.Contains(lifecycleCLossyChain(refused), ".mj/keep/") {
		t.Fatalf("expected keep directory in refusal: %s", lifecycleCLossyChain(refused))
	}
	requireNoError(t, os.WriteFile(filepath.Join(repo, "after-preflight.txt"), []byte("late"), 0o600))
	sessionConsent := checkpoint.SessionCaptureConsent{Repositories: map[string]core.CaptureConsent{"workspace": consent}}
	if _, err := checkpoint.CaptureSessionSnapshot(checkpoint.SystemGit{}, []checkpoint.RepositoryInput{input}, sessionConsent); err != nil {
		t.Fatalf("capture_session_snapshot must succeed with session consent: %v", err)
	}
}

// Hard-won: #1660: Move asked for discard consent for files its keep stream carries.
func TestMoveKeepPreflightAndCaptureShareSourceSelection(t *testing.T) {
	skipLocalBareOnWindows(t)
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
	requireNoError(t, core.InstallDirectoryLink(filepath.Join(temp, "resolved"), filepath.Join(temp, "linked")))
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
	keep := core.MoveKeepSpec{Directory: sourceKeepDirectory, Skipped: []string{"./excluded"}}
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
	_, err = controller.checkOriginDeltaPreflight(name, &core.SuspendConsent{}, &keep, nil, CheckpointRetryAfterRepair, core.ProcessExecutor{})
	refusal := lifecycleCError(t, err, "the Move preflight accepted an unrepresented worktree")
	if stated, ok := core.RefusalOf(refusal); !ok || !strings.HasPrefix(stated.Message(), "cannot move until") || !strings.Contains(stated.Message(), blocker) {
		t.Fatalf("%s", lifecycleCLossyChain(refusal))
	}
	captureRefusal := lifecycleCError(t, capture(core.CaptureConsent{}), "the capture accepted an unrepresented worktree")
	if !strings.Contains(lifecycleCLossyChain(captureRefusal), blocker) {
		t.Fatalf("%s", lifecycleCLossyChain(captureRefusal))
	}
	lifecycleCGit(repo, "worktree", "unlock", outside)
	lifecycleCGit(repo, "worktree", "remove", outside)

	// The preview can fail to load. The final source-side check still has
	// to reject an invalid exclusion before accepting the stop.
	invalid := core.MoveKeepSpec{Directory: sourceKeepDirectory, Skipped: []string{"../outside"}}
	_, err = controller.checkOriginDeltaPreflight(name, &core.SuspendConsent{DiscardUntracked: true}, &invalid, nil, CheckpointRetryAfterRepair, core.ProcessExecutor{})
	if err == nil || !strings.Contains(err.Error(), "../outside") {
		t.Fatalf("invalid Move exclusion: %v", err)
	}

	preflight, skips, err := controller.checkpointPreflight(
		name,
		true,
		false,
		false,
		preflightCapture{V0: &keep, V1: nil},
		core.ProcessExecutor{},
	)
	requireNoError(t, err)
	wantSkips := []core.SkipKeepSize{{Path: "excluded", Bytes: 10}}
	if !reflect.DeepEqual(skips, wantSkips) {
		t.Fatalf("skips = %v", skips)
	}
	lost := preflight.UntrackedDisplayPaths()
	if !slices.Equal(lost, []string{"project:untracked.txt"}) || len(preflight.KeepDirs) != 3 {
		t.Fatalf("lost: %v, dirs: %v", lost, preflight.KeepDirs)
	}
	const paths = "project:untracked.txt, project:.mj/keep/"
	const discard = "2 untracked files will not be kept: " + paths + " `git add` (or commit) anything you want to keep, or pass `--discard-untracked`."
	const repair = "2 untracked items will not be kept: " + paths + "\nCommit files you want to keep or move them outside the workspace. Save any other work you need, then remove the remaining untracked items and try again."
	for _, check := range []struct {
		keep  *core.MoveKeepSpec
		retry CheckpointRetry
		want  string
	}{
		{&keep, CheckpointRetryAfterRepair, discard},
		{nil, CheckpointRetryWithoutCheckpoint, discard + " Ignored files are never kept."},
		{nil, CheckpointRetryAfterRepair, repair},
	} {
		_, err = controller.checkOriginDeltaPreflight(name, &core.SuspendConsent{}, check.keep, nil, check.retry, core.ProcessExecutor{})
		stated, ok := core.RefusalOf(err)
		if !ok || stated.Message() != check.want {
			t.Errorf("want %q, got %v", check.want, err)
			continue
		}
		for _, tr := range []struct {
			lang                 l10n.Language
			pass, retry, ignored string
		}{
			{"es", "o pasa", "inténtalo de nuevo", "archivos ignorados"},
			{"fr", "ou passez", "réessayez", "fichiers ignorés"},
			{"pt-BR", "ou passe", "tente novamente", "Arquivos ignorados"},
		} {
			got := stated.MessageIn(l10n.For(tr.lang))
			instruction := tr.pass + " `--discard-untracked`"
			if check.want == repair {
				instruction = tr.retry
			}
			if !strings.Contains(got, paths) || !strings.Contains(got, instruction) ||
				strings.Contains(got, "--") != (check.want != repair) ||
				strings.Contains(got, tr.ignored) != (check.retry == CheckpointRetryWithoutCheckpoint) ||
				strings.Contains(got, "will not be kept") || strings.Contains(got, "Ignored files") {
				t.Errorf("%s translation of %q: %q", tr.lang, check.want, got)
			}
		}
	}

	// Follow the stop instructions without granting discard consent.
	scratch := filepath.Join(repo, "untracked.txt")
	saved := filepath.Join(directory, "saved")
	requireNoError(t, os.Rename(scratch, saved))
	requireNoError(t, os.Rename(keepRoot, outside))
	_, err = controller.checkOriginDeltaPreflight(name, &core.SuspendConsent{}, nil, nil, CheckpointRetryAfterRepair, core.ProcessExecutor{})
	requireNoError(t, err)

	// The stash must stay visible even when ordinary files fill the preview.
	const stashMessage = "save my draft"
	draft := filepath.Join(repo, "draft.txt")
	requireNoError(t, os.WriteFile(draft, []byte("wanted"), 0o600))
	lifecycleCGit(repo, "stash", "push", "-u", "-m", stashMessage)
	var files [6]string
	for i := range files {
		files[i] = fmt.Sprintf("note-%d.txt", i)
		requireNoError(t, os.WriteFile(filepath.Join(repo, files[i]), []byte("note"), 0o600))
	}
	checkStash := func(prefix string) {
		t.Helper()
		_, err := controller.checkOriginDeltaPreflight(name, &core.SuspendConsent{}, nil, nil, CheckpointRetryAfterRepair, core.ProcessExecutor{})
		stated, ok := core.RefusalOf(err)
		if !ok {
			t.Fatalf("expected stash refusal, got %v", err)
		}
		got := stated.Message()
		if !strings.HasPrefix(got, prefix) || !strings.Contains(got, stashMessage) || strings.Contains(got, "--discard-untracked") ||
			!strings.Contains(got, "Save the contents of any Git stashes with untracked files, then drop those stashes.") {
			t.Fatalf("unexpected stash refusal: %q", got)
		}
	}
	checkStash("7 untracked items")
	for _, file := range files {
		requireNoError(t, os.Rename(filepath.Join(repo, file), filepath.Join(directory, file)))
	}
	checkStash("1 untracked item")
	lifecycleCGit(repo, "stash", "apply")
	requireNoError(t, os.Rename(draft, filepath.Join(directory, "draft.txt")))
	lifecycleCGit(repo, "stash", "drop")
	_, err = controller.checkOriginDeltaPreflight(name, &core.SuspendConsent{}, nil, nil, CheckpointRetryAfterRepair, core.ProcessExecutor{})
	requireNoError(t, err)

	// Git stash -u can remove the empty .mj directory.
	requireNoError(t, os.MkdirAll(filepath.Dir(keepRoot), 0o777))
	requireNoError(t, os.Rename(outside, keepRoot))
	requireNoError(t, os.Rename(saved, scratch))

	shown := preflight.ShownConsent()
	requireNoError(t, os.WriteFile(filepath.Join(repo, "arrived-after-consent.txt"), []byte("late work"), 0o666))
	_, err = controller.checkOriginDeltaPreflight(name, &shown, &keep, nil, CheckpointRetryAfterRepair, core.ProcessExecutor{})
	requireNoError(t, err)
	currentWorker := shown.CaptureConsent()
	moveKeep := keep
	currentWorker.MoveKeep = &moveKeep
	// Files added after preview still travel.
	requireNoError(t, os.WriteFile(filepath.Join(sourceRoot, "after-preview.txt"), []byte("also carried"), 0o666))
	_, err = controller.checkOriginDeltaPreflight(name, &shown, &keep, nil, CheckpointRetryAfterRepair, core.ProcessExecutor{})
	requireNoError(t, err)
	requireNoError(t, capture(currentWorker))

	// Move and Suspend share the check for an unfinished Git operation, and
	// each refusal names the operation that was asked for.
	head := lifecycleCGit(repo, "rev-parse", "HEAD")
	requireNoError(t, os.WriteFile(filepath.Join(repo, ".git/MERGE_HEAD"), []byte(head+"\n"), 0o666))
	for _, check := range []struct {
		keep  *core.MoveKeepSpec
		retry CheckpointRetry
		want  string
	}{
		{&keep, CheckpointRetryAfterRepair, "in-progress project: merge requires `--abort-operation` consent before moving"},
		{nil, CheckpointRetryAfterRepair, "Finish or abort the in-progress project: merge before stopping the session."},
		{nil, CheckpointRetryWithoutCheckpoint, "in-progress project: merge requires `--abort-operation` consent before suspending"},
	} {
		_, err = controller.checkOriginDeltaPreflight(name, &shown, check.keep, nil, check.retry, core.ProcessExecutor{})
		if stated, ok := core.RefusalOf(err); !ok || stated.Message() != check.want {
			t.Fatalf("want %q, got %v", check.want, err)
		}
	}
}

func TestSuspendRefusalIncludesPathsForGroupedExternalWorktrees(t *testing.T) {
	skipLocalBareOnWindows(t)
	name := "suspend_refusal_includes_paths_for_grouped_external_worktrees"
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	// Git reports canonical worktree paths, including macOS /private/var.
	fixtureRoot, err := core.EvalSymlinks(t.TempDir())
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

	for retry, heading := range map[CheckpointRetry]string{
		CheckpointRetryWithoutCheckpoint: "Cannot suspend until these blockers are resolved:",
		CheckpointRetryAfterRepair:       "cannot stop the session until these blockers are resolved:",
	} {
		admission := store.SessionAdmission(name)
		_, err = controller.PreflightOriginDeltaSuspension(t.Context(), &admission, name, &core.SuspendConsent{}, retry, core.ProcessExecutor{})
		refusal := lifecycleCError(t, err, "the preflight accepted grouped external worktrees")
		message := lifecycleCLossyChain(refusal)
		if !strings.Contains(message, heading) {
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
	t.Setenv(core.InstanceEnv, "-work")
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
	if remedy := preflight.Blockers[0].Remedy; !strings.Contains(remedy, "mj --instance=-work resume") || !strings.Contains(remedy, "mj --instance=-work destroy --session <id>") {
		t.Fatalf("remedy = %q", preflight.Blockers[0].Remedy)
	}
	remedy := sessiontypes.UnsealedMoveSourceRemedy()
	for _, lang := range []l10n.Language{"es", "fr", "pt-BR"} {
		loc := l10n.For(lang)
		preflight.Localize(loc)
		if got, want := preflight.Blockers[0].Remedy, remedy.In(loc); got != want || got == remedy.English() {
			t.Errorf("%s preflight remedy = %q, want %q", lang, got, want)
		}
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

// Closing a cancelled Move retires its provisional destination and removes
// that checkout, but never one that may be the source checkout: an SSH
// spelling read with doubt (a quoted port) keeps it, while a destination on a
// port that certainly differs is still removed.
func TestSupersededMoveKeepsADestinationThatMayBeTheSourceCheckout(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	for _, tc := range []struct {
		name   string
		args   []string
		remove bool
	}{
		{"quoted-port", []string{"-o", `Port="2222"`}, false},
		{"different-port", []string{"-p", "2200"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := tc.name
			checkout := func(args []string) *core.ManagedWorktree {
				return &core.ManagedWorktree{
					Kind:                   core.ManagedCheckoutKindClone,
					WorktreeRoot:           "/repo/.mj/clones/" + id,
					SourceProjectDirectory: "/repo",
					SourceRepository:       "/repo",
					Branch:                 "mj/" + id,
					Target:                 core.ManagedWorktreeTargetSsh{Destination: "host", SSHArgs: args},
				}
			}
			source := store.CheckpointTestSession(id)
			source.ManagedWorktree = checkout([]string{"-p", "2222"})
			source.Target = core.TargetLocatorSshBare{Host: "host", Workspace: source.ManagedWorktree.WorktreeRoot}
			source.ProjectDirectory = &source.ManagedWorktree.WorktreeRoot
			controller := lifecycleCController(core.DefaultConfig(), id, source)
			PersistControllerFixture(&controller)
			operation := core.MoveOperation{
				InPlaceState:             core.InPlaceMoveState{Kind: core.InPlaceMoveStateUnfenced},
				OperationID:              "move-" + id,
				Selection:                core.MoveSelection{SessionID: id},
				SourceProfileID:          source.LastProfile,
				SourceTargetTemplateID:   source.TargetTemplateID,
				SourceTarget:             source.Target,
				ConfigurationFingerprint: "test",
				RecoverySession:          &source,
				Queue:                    core.ResumeQueueDispositionDiscard,
				Phase:                    core.MovePhaseRestoring,
				CreatedAt:                source.CreatedAt,
				UpdatedAt:                source.UpdatedAt,
			}
			requireNoError(t, store.SaveMoveOperation(&operation))
			destination := source
			destination.State = core.SessionStateProvisioning
			destination.Target = nil
			destination.ManagedWorktree = checkout(tc.args)
			requireNoError(t, store.SaveResumedSession(&destination, nil))
			controller.State.Sessions.Insert(id, destination)
			operation.Phase = core.MovePhaseCancelled
			operation.CancellationRequested = true
			requireNoError(t, store.SaveMoveOperation(&operation))

			var purposes []string
			executor := &ctlTestExecutor{execute: func(cmd *core.CommandSpec) (core.CommandOutput, error) {
				purposes = append(purposes, cmd.Purpose)
				if cmd.Purpose == "check managed worktree path" {
					return core.CommandOutput{}, nil
				}
				return core.CommandOutput{}, errors.New("stop at cleanup")
			}}
			admission := store.SessionAdmission(id)
			defer admission.Release()
			owner, err := store.WorkerPermitAcquire(t.Context(), id, &admission)
			requireNoError(t, err)
			defer owner.Release()
			settled, err := controller.SettleSupersededMoveForClose(owner.Scope(t.Context()), &admission, id, executor, nil, nil, SuspendSettlementSuspend)
			if settled || slices.Contains(purposes, "remove managed clone after its worker stopped") != tc.remove {
				t.Fatalf("settled = %v, commands = %v, error = %v", settled, purposes, err)
			}
			if !tc.remove && (err == nil || !strings.Contains(err.Error(), "still names the source checkout")) {
				t.Fatalf("expected source checkout refusal, got %v", err)
			}
		})
	}
}
