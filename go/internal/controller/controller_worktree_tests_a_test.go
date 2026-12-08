// The tests of mj-controller/src/controller/worktree/tests.rs, lines 28-1482
// (group A: clone creation, worktree choice, fetching origin, plain
// directories and project source resolution).

package controller

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

const worktreeLocalCheckoutWindowsSkip = "#1292: a local managed checkout runs mkdir and requires POSIX paths"

// worktreeTestsCanonical is `Path::canonicalize().unwrap()`.
func worktreeTestsCanonical(t *testing.T, path string) string {
	t.Helper()
	canonical, err := core.Canonicalize(path)
	requireNoError(t, err)
	return canonical
}

// worktreeTestsCapture runs git in directory and returns what Rust's
// `Command::output().unwrap()` returns.
func worktreeTestsCapture(t *testing.T, directory string, args ...string) core.ProcessOutput {
	t.Helper()
	output, err := core.Capture(context.Background(), exec.Command("git", append([]string{"-C", directory}, args...)...))
	requireNoError(t, err)
	return output
}

// worktreeTestsSession is `controller.state.sessions[&id]`.
func worktreeTestsSession(t *testing.T, controller *Controller, id string) *core.SessionRecord {
	t.Helper()
	session := controller.State.Sessions.GetShared(id)
	if session == nil {
		t.Fatalf("no session %s", id)
	}
	return session
}

// worktreeTestsController is the Controller the tests that never touch the
// database build: the configuration plus the sessions, each its own
// environment owner.
func worktreeTestsController(config core.Config, sessions ...core.SessionRecord) *Controller {
	state := core.NewStateState()
	for _, session := range sessions {
		state.Sessions.Insert(session.ID, session)
		state.EnvironmentOwners.Insert(session.ID, session.ID)
	}
	return &Controller{Config: config, State: state}
}

func worktreeTestsLocalBareConfig() core.Config {
	config := core.DefaultConfig()
	config.Targets["localhost"] = core.TargetTemplateLocalBare{}
	return config
}

// worktreeTestsCleanup is `worker_test_scope(id, || controller
// .cleanup_new_session_worktree_after_failure(id, executor))`.
func worktreeTestsCleanup(controller *Controller, id string, executor core.CommandExecutor) error {
	return store.WorkerTestScope(context.Background(), id, func(ctx context.Context) error {
		return controller.cleanupNewSessionWorktreeAfterFailure(ctx, id, executor)
	})
}

// worktreeRecordingExecutor records each command's purpose and runs it as
// Git 2.31 would (the tests' `RecordingExecutor`).
type worktreeRecordingExecutor struct {
	ctlTestExecutor
	mu       sync.Mutex
	purposes []string
}

func newWorktreeRecordingExecutor() *worktreeRecordingExecutor {
	executor := &worktreeRecordingExecutor{}
	executor.execute = func(command *core.CommandSpec) (core.CommandOutput, error) {
		executor.mu.Lock()
		executor.purposes = append(executor.purposes, command.Purpose)
		executor.mu.Unlock()
		return git231Executor{}.Execute(command)
	}
	return executor
}

func (e *worktreeRecordingExecutor) ExecuteWithStdin(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	e.mu.Lock()
	e.purposes = append(e.purposes, command.Purpose)
	e.mu.Unlock()
	return git231Executor{}.ExecuteWithStdin(command, input)
}

// Hard-won: 68ea3d747: cached refs must keep alternate-only objects and copy in one batch.
func TestManagedCloneCopiesLargeOriginRefSetsInOneCommand(t *testing.T) {
	checkpointTestsSkipOnWindows(t, worktreeLocalCheckoutWindowsSkip)
	objectSource := CommittedRepository(t)
	base := store.TestGit(objectSource, []string{"rev-parse", "HEAD"})
	tree := store.TestGit(objectSource, []string{"rev-parse", "HEAD^{tree}"})
	cachedOnly := store.TestGit(objectSource, []string{"commit-tree", tree, "-p", base, "-m", "cached branch only"})
	source := t.TempDir()
	store.TestGit(objectSource, []string{"clone", "--shared", "--no-checkout", objectSource, source})
	if _, err := os.Stat(filepath.Join(source, ".git/objects/info/alternates")); err != nil {
		t.Fatalf("the source has no alternates file: %v", err)
	}
	store.TestGit(source, []string{"remote", "remove", "origin"})
	var refs strings.Builder
	for i := 0; i < 1500; i++ {
		oid := base
		if i == 0 {
			oid = cachedOnly
		}
		fmt.Fprintf(&refs, "update refs/remotes/origin/branch-%04d %s\n", i, oid)
	}
	if refs.Len() <= 64*1024 {
		t.Fatalf("the ref set is only %d bytes", refs.Len())
	}
	command := core.NewCommandSpec("git", []string{"-C", source, "update-ref", "--stdin"})
	output, err := core.ProcessExecutor{}.ExecuteWithStdin(&command, strings.NewReader(refs.String()))
	requireNoError(t, err)
	if output.Status != 0 {
		t.Fatalf("update-ref --stdin status = %d: %s", output.Status, output.Stderr)
	}
	store.TestGit(source, []string{"remote", "add", "origin", FixtureFetchURL})
	store.TestGit(source, []string{"symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/branch-0000"})
	checkout := core.ManagedWorktree{
		Kind:                   core.ManagedCheckoutKindClone,
		SourceProjectDirectory: source,
		SourceRepository:       source,
		WorktreeRoot:           filepath.Join(source, ".mj/clones/batched-refs"),
		Branch:                 "master",
		Target:                 core.ManagedWorktreeTargetLocal{},
		BaseCommit:             &base,
	}
	executor := newWorktreeRecordingExecutor()
	requireNoError(t, createManagedClone(executor, &checkout))
	requireNoError(t, os.RemoveAll(objectSource))
	if _, err := os.Stat(filepath.Join(checkout.WorktreeRoot, ".git/objects/info/alternates")); err == nil {
		t.Fatal("the clone still depends on an alternate object store")
	}
	store.TestGit(checkout.WorktreeRoot, []string{"cat-file", "-e", cachedOnly + "^{commit}"})
	copied := store.TestGit(checkout.WorktreeRoot, []string{"for-each-ref", "--format=update %(refname) %(objectname)", "refs/remotes/origin"})
	if want := strings.TrimRight(refs.String(), " \t\r\n"); copied != want {
		t.Fatalf("the clone's origin refs differ from the source's (%d vs %d bytes)", len(copied), len(want))
	}
	if _, err := os.Stat(filepath.Join(checkout.WorktreeRoot, ".git/FETCH_HEAD")); err == nil {
		t.Fatal("the clone wrote FETCH_HEAD")
	}
	executor.mu.Lock()
	defer executor.mu.Unlock()
	copies := 0
	for _, purpose := range executor.purposes {
		if strings.HasPrefix(purpose, "preserve cached origin branch") {
			copies++
		}
	}
	if copies != 1 {
		t.Fatalf("%d commands copied the cached origin branches: %q", copies, executor.purposes)
	}
}

// crossDeviceTempdirs is two writable directories on different filesystems,
// or false on a host that has only one. Each probe is a real temporary
// directory so a read-only candidate such as a read-only `$TMPDIR` is skipped
// rather than failing the test.
func crossDeviceTempdirs() (string, string, bool) {
	candidates := []string{os.TempDir(), "/dev/shm", "/tmp", "/var/tmp"}
	if target, ok := os.LookupEnv("CARGO_TARGET_DIR"); ok {
		candidates = append(candidates, target)
	}
	if executable, err := os.Executable(); err == nil {
		directory := executable
		for i := 0; i < 4; i++ {
			parent := filepath.Dir(directory)
			if parent == directory {
				break
			}
			directory = parent
			// `ancestors().skip(1).take(3)`: the executable's own directory
			// and the two above it.
			if i < 3 {
				if info, err := os.Stat(directory); err == nil && info.IsDir() {
					candidates = append(candidates, directory)
				}
			}
		}
	}
	type found struct {
		device    uint64
		directory string
	}
	var directories []found
	for _, candidate := range candidates {
		directory, err := os.MkdirTemp(candidate, ".tmp")
		if err != nil {
			continue
		}
		device, err := pathDevice(directory)
		if err != nil {
			os.RemoveAll(directory)
			continue
		}
		if slices.ContainsFunc(directories, func(existing found) bool { return existing.device == device }) {
			os.RemoveAll(directory)
			continue
		}
		directories = append(directories, found{device, directory})
		if len(directories) == 2 {
			return directories[0].directory, directories[1].directory, true
		}
	}
	for _, leftover := range directories {
		os.RemoveAll(leftover.directory)
	}
	return "", "", false
}

// crossDeviceLinkedWorktree is a main repository on one filesystem with a
// linked worktree on another. The worktree's `.git` is a file naming the main
// repository's common object store, so cloning from the worktree reaches
// objects on the other device.
type crossDeviceLinkedWorktree struct {
	mainRoot    string
	linked      string
	base        string
	sessionHead string
	branch      string
}

// newCrossDeviceLinkedWorktree builds the fixture, or skips t on a host with
// a single filesystem (Rust returns from the test without a verdict there).
func newCrossDeviceLinkedWorktree(t *testing.T) crossDeviceLinkedWorktree {
	t.Helper()
	checkpointTestsRequireUnix(t)
	mainRoot, linkedRoot, ok := crossDeviceTempdirs()
	if !ok {
		t.Skip("this host has only one writable filesystem")
	}
	t.Cleanup(func() {
		os.RemoveAll(mainRoot)
		os.RemoveAll(linkedRoot)
	})
	mainDirectory := filepath.Join(mainRoot, "main")
	linked := filepath.Join(linkedRoot, "linked")
	requireNoError(t, os.MkdirAll(mainDirectory, 0o777))
	store.TestGit(mainDirectory, []string{"init", "--initial-branch=main"})
	store.TestGit(mainDirectory, []string{"config", "user.name", "Hel Tests"})
	store.TestGit(mainDirectory, []string{"config", "user.email", "hel@example.invalid"})
	requireNoError(t, os.WriteFile(filepath.Join(mainDirectory, "base.txt"), []byte("base\n"), 0o666))
	store.TestGit(mainDirectory, []string{"add", "base.txt"})
	store.TestGit(mainDirectory, []string{"commit", "-m", "base"})
	base := store.TestGit(mainDirectory, []string{"rev-parse", "HEAD"})

	branch := "mj/cross-device"
	requireNoError(t, os.MkdirAll(filepath.Dir(linked), 0o777))
	store.TestGit(mainDirectory, []string{"worktree", "add", "-q", "-b", branch, linked, base})
	mainDirectory = worktreeTestsCanonical(t, mainDirectory)
	linked = worktreeTestsCanonical(t, linked)
	mainDevice, err := pathDevice(mainDirectory)
	requireNoError(t, err)
	linkedDevice, err := pathDevice(linked)
	requireNoError(t, err)
	if mainDevice == linkedDevice {
		t.Fatal("fixture did not create a cross-device linked worktree")
	}
	if info, err := os.Stat(filepath.Join(linked, ".git")); err != nil || !info.Mode().IsRegular() {
		t.Fatal("fixture source must be a linked worktree, not a clone")
	}
	common := worktreeTestsCanonical(t, store.TestGit(linked, []string{"rev-parse", "--path-format=absolute", "--git-common-dir"}))
	if !core.PathStartsWith(common, mainDirectory) {
		t.Fatal("fixture worktree's object store must live in the main repository")
	}

	requireNoError(t, os.WriteFile(filepath.Join(linked, "session.txt"), []byte("session\n"), 0o666))
	store.TestGit(linked, []string{"add", "session.txt"})
	store.TestGit(linked, []string{"commit", "-m", "session"})
	sessionHead := store.TestGit(linked, []string{"rev-parse", "HEAD"})
	requireNoError(t, os.WriteFile(filepath.Join(linked, "untracked.txt"), []byte("untracked\n"), 0o666))
	return crossDeviceLinkedWorktree{
		mainRoot:    mainRoot,
		linked:      linked,
		base:        base,
		sessionHead: sessionHead,
		branch:      branch,
	}
}

// Hard-won: 90fc17a2b: managed clone seed failed with EXDEV on cross-device linked worktrees
func TestCrossDeviceLinkedWorktreeSeedsAManagedClone(t *testing.T) {
	fixture := newCrossDeviceLinkedWorktree(t)
	checkout := core.ManagedWorktree{
		Kind:                   core.ManagedCheckoutKindClone,
		SourceProjectDirectory: fixture.linked,
		SourceRepository:       fixture.linked,
		WorktreeRoot:           filepath.Join(fixture.linked, ".mj/clones/cross-device"),
		Branch:                 fixture.branch,
		Target:                 core.ManagedWorktreeTargetLocal{},
		BaseCommit:             &fixture.sessionHead,
	}
	requireNoError(t, createManagedClone(core.ProcessExecutor{}, &checkout))

	if info, err := os.Stat(filepath.Join(checkout.WorktreeRoot, ".git")); err != nil || !info.IsDir() {
		t.Fatal("the clone has no .git directory")
	}
	if got, want := worktreeTestsCanonical(t, store.TestGit(checkout.WorktreeRoot, []string{"rev-parse", "--show-toplevel"})), worktreeTestsCanonical(t, checkout.WorktreeRoot); got != want {
		t.Fatalf("top level = %q, want %q", got, want)
	}
	if got := store.TestGit(checkout.WorktreeRoot, []string{"rev-parse", "HEAD"}); got != fixture.sessionHead {
		t.Fatalf("HEAD = %q, want %q", got, fixture.sessionHead)
	}
	if got := store.TestGit(checkout.WorktreeRoot, []string{"branch", "--show-current"}); got != fixture.branch {
		t.Fatalf("branch = %q, want %q", got, fixture.branch)
	}
}

// Hard-won: 90fc17a2b: managed clone seed failed with EXDEV on cross-device linked worktrees
func TestCrossDeviceLinkedWorktreeRestoresAnOriginlessLegacyClone(t *testing.T) {
	fixture := newCrossDeviceLinkedWorktree(t)
	snapshot, err := checkpoint.CollectGitSnapshot(checkpoint.SystemGit{}, fixture.linked, &checkpoint.GitCollectionSpec{
		ID:                  "repo",
		RelativeDestination: "repo",
		History:             checkpoint.GitHistoryModeDeltaFrom(fixture.base),
		OriginOverride:      nil,
	})
	requireNoError(t, err)
	if snapshot.Metadata.Origin != "" {
		t.Fatal("fixture archive must exercise the originless clone branch")
	}
	snapshot.Metadata.BaseCommit = fixture.base

	archivePath := filepath.Join(fixture.mainRoot, "cross-device.hel.zip")
	canonical := core.CanonicalSessionSnapshot{
		UncertainSteering:    nil,
		PendingPromptContext: nil,
		CommandLedger:        nil,
		AssessmentState:      nil,
		NotificationStack:    nil,
		EventFrontier:        0,
		EventFrontierDigest:  core.RelayEventGenesisDigest,
		Session: core.CanonicalSessionState{
			Execution:        core.CanonicalExecutionState{State: core.CanonicalExecutionStateIdle},
			LastActivityAtMs: nil,
			SessionTitle:     nil,
			Configuration:    core.SessionConfiguration{},
		},
		Transcript:        []core.CanonicalTranscriptItem{},
		QueuedPrompts:     []core.CanonicalQueuedPrompt{},
		Mailbox:           nil,
		NativeUseEvidence: nil,
	}
	_, err = checkpoint.WriteArchiveAtomic(archivePath, &checkpoint.ArchiveInput{
		Session: core.SessionManifest{
			ID:              "cross-device-legacy",
			Title:           "Cross-device legacy",
			HarnessKind:     core.HarnessKindClaude,
			ProfileID:       "default",
			NativeSessionID: "native-1",
			CreatedAt:       "2026-11-21T00:00:00Z",
			CheckpointedAt:  "2026-11-21T00:00:00Z",
			HelVersion:      core.PackageVersion,
			RelayVersion:    "",
			AdapterVersion:  "",
		},
		Target: core.TargetManifest{
			TemplateID: "local-bare",
			TargetKind: "local-bare",
			Details:    map[string]string{},
		},
		Bundle: core.BundleManifest{
			ID:                "repo",
			PrimaryRepository: "repo",
		},
		CanonicalSession: canonical,
		Repositories:     []checkpoint.RepositorySnapshot{snapshot},
		NativeArtifacts:  []core.NativeArtifact{},
	})
	requireNoError(t, err)
	verified, err := checkpoint.ReadArchiveVerified(archivePath)
	requireNoError(t, err)

	legacy := core.ManagedWorktree{
		Kind:                   core.ManagedCheckoutKindWorktree,
		SourceProjectDirectory: fixture.linked,
		SourceRepository:       fixture.linked,
		WorktreeRoot:           fixture.linked,
		Branch:                 fixture.branch,
		Target:                 core.ManagedWorktreeTargetLocal{},
		BaseCommit:             &fixture.base,
	}
	upgraded := upgradeLegacyWorktreeToClone(&legacy, "cross-device-legacy")
	if want := filepath.Join(fixture.linked, ".mj/clones/cross-device-legacy"); upgraded.WorktreeRoot != want {
		t.Fatalf("upgraded root = %q, want %q", upgraded.WorktreeRoot, want)
	}
	notices, err := restoreLegacyWorktreeAsManagedClone(core.ProcessExecutor{}, &upgraded, archivePath, &verified.Manifest, nil)
	requireNoError(t, err)

	if len(notices) != 0 {
		t.Fatalf("unexpected notices: %q", notices)
	}
	if info, err := os.Stat(filepath.Join(upgraded.WorktreeRoot, ".git")); err != nil || !info.IsDir() {
		t.Fatal("the clone has no .git directory")
	}
	if got := store.TestGit(upgraded.WorktreeRoot, []string{"rev-parse", "HEAD"}); got != fixture.sessionHead {
		t.Fatalf("HEAD = %q, want %q", got, fixture.sessionHead)
	}
	if got := store.TestGit(upgraded.WorktreeRoot, []string{"branch", "--show-current"}); got != fixture.branch {
		t.Fatalf("branch = %q, want %q", got, fixture.branch)
	}
	untracked, err := os.ReadFile(filepath.Join(upgraded.WorktreeRoot, "untracked.txt"))
	requireNoError(t, err)
	if string(untracked) != "untracked\n" {
		t.Fatalf("untracked.txt = %q", untracked)
	}
}

func TestIndependentClonesShareAStartingBranchAndPushNormally(t *testing.T) {
	checkpointTestsSkipOnWindows(t, worktreeLocalCheckoutWindowsSkip)
	source := CommittedRepository(t)
	remote := t.TempDir()
	store.TestGit(remote, []string{"init", "--bare", "--initial-branch=master"})
	store.TestGit(source, []string{"remote", "add", "origin", remote})
	store.TestGit(source, []string{"push", "-u", "origin", "master"})
	base := store.TestGit(source, []string{"rev-parse", "HEAD"})
	clone := func(id string) *core.ManagedWorktree {
		return &core.ManagedWorktree{
			Kind:                   core.ManagedCheckoutKindClone,
			SourceProjectDirectory: source,
			SourceRepository:       source,
			WorktreeRoot:           filepath.Join(source, ".mj/clones", id),
			Branch:                 "master",
			Target:                 core.ManagedWorktreeTargetLocal{},
			BaseCommit:             &base,
		}
	}
	first := clone("first")
	second := clone("second")
	for _, owned := range []*core.ManagedWorktree{first, second} {
		requireNoError(t, createManagedWorktree(core.ProcessExecutor{}, owned, nil, primaryCheckoutRequirementAny))
		if got := store.TestGit(owned.WorktreeRoot, []string{"branch", "--show-current"}); got != "master" {
			t.Fatalf("branch = %q, want master", got)
		}
		if got := store.TestGit(owned.WorktreeRoot, []string{"config", "user.email"}); got != "hel@example.invalid" {
			t.Fatalf("user.email = %q", got)
		}
	}
	for _, entry := range []struct {
		owned   *core.ManagedWorktree
		content string
	}{{first, "first"}, {second, "second"}} {
		requireNoError(t, os.WriteFile(filepath.Join(entry.owned.WorktreeRoot, "nested/file.txt"), []byte(entry.content), 0o666))
		store.TestGit(entry.owned.WorktreeRoot, []string{"commit", "-am", entry.content})
	}
	store.TestGit(first.WorktreeRoot, []string{"push"})
	rejected := worktreeTestsCapture(t, second.WorktreeRoot, "push")
	if rejected.Status.Success() {
		t.Fatal("a divergent second clone must see a push conflict")
	}
	if got := store.TestGit(source, []string{"rev-parse", "master"}); got != base {
		t.Fatalf("the source's master moved to %q", got)
	}
	if store.TestGit(second.WorktreeRoot, []string{"rev-parse", "HEAD"}) == base {
		t.Fatal("the second clone's HEAD did not move")
	}
	if got, want := store.TestGit(remote, []string{"rev-parse", "master"}), store.TestGit(first.WorktreeRoot, []string{"rev-parse", "HEAD"}); got != want {
		t.Fatalf("remote master = %q, want %q", got, want)
	}
	for _, owned := range []*core.ManagedWorktree{first, second} {
		requireNoError(t, cleanupUnstartedCheckout(core.ProcessExecutor{}, owned, BranchDispositionKeep))
	}
}

func TestWorktreeChoiceSurvivesReloadAndControlsCreation(t *testing.T) {
	checkpointTestsSkipOnWindows(t, worktreeLocalCheckoutWindowsSkip)
	if !inRegistrationChild(t, "MJ_TEST_WORKTREE_CHOICE_CHILD") {
		return
	}
	installIsolatedWriter(t)
	repository := CommittedRepository(t)
	root := worktreeTestsCanonical(t, repository)
	linkedParent := t.TempDir()
	linked := filepath.Join(linkedParent, "linked")
	store.TestGit(root, []string{"worktree", "add", "-b", "side", linked})
	store.TestGit(linked, []string{"branch", "--set-upstream-to=master"})
	requireNoError(t, os.WriteFile(filepath.Join(linked, "nested/file.txt"), []byte("linked commit\n"), 0o666))
	store.TestGit(linked, []string{"commit", "-am", "side commit"})
	linked = worktreeTestsCanonical(t, linked)
	config := worktreeTestsLocalBareConfig()
	requireNoError(t, config.Save())
	controller := &Controller{Config: config, State: core.NewStateState()}
	executor := core.ProcessExecutor{}

	options, err := controller.ManagedWorktreeOptions("localhost", root, executor)
	requireNoError(t, err)
	if want := (core.ManagedWorktreeOptions{Available: true, DefaultCreate: true}); options != want {
		t.Fatalf("options for the primary checkout = %+v, want %+v", options, want)
	}
	options, err = controller.ManagedWorktreeOptions("localhost", linked, executor)
	requireNoError(t, err)
	if want := (core.ManagedWorktreeOptions{Available: true, DefaultCreate: false}); options != want {
		t.Fatalf("options for the linked checkout = %+v, want %+v", options, want)
	}

	// Both creation and first resume of an imported session enter this preparation.
	// A dirty source is usable directly, and cleanup must leave its files and branch alone.
	requireNoError(t, os.WriteFile(filepath.Join(root, "dirty.txt"), []byte("keep me\n"), 0o666))
	selected := filepath.Join(root, "nested")
	record := RawSessionOn("localhost", selected)
	disabled := false
	record.CreateManagedWorktree = &disabled
	requireNoError(t, store.SaveSession(&record))
	for i := 0; i < 2; i++ {
		requireNoError(t, controller.Reload())
		prepared, err := controller.prepareManagedRawWorktree(record.ID, executor)
		requireNoError(t, err)
		if prepared {
			t.Fatal("a session that opted out got a managed worktree")
		}
		session := worktreeTestsSession(t, controller, record.ID)
		if session.ProjectDirectory == nil || *session.ProjectDirectory != selected {
			t.Fatalf("project directory = %v, want %q", session.ProjectDirectory, selected)
		}
		if session.ManagedWorktree != nil {
			t.Fatal("a managed worktree was recorded")
		}
		requireNoError(t, worktreeTestsCleanup(controller, record.ID, executor))
	}
	if _, err := os.Stat(filepath.Join(root, "dirty.txt")); err != nil {
		t.Fatalf("cleanup removed the dirty file: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, ".mj/worktrees")); err == nil {
		t.Fatal("the worktree directory exists")
	}
	if got := store.TestGit(root, []string{"branch", "--show-current"}); got != "master" {
		t.Fatalf("branch = %q, want master", got)
	}
	requireNoError(t, os.Remove(filepath.Join(root, "dirty.txt")))

	// Explicit creation also works from a linked checkout and preserves its HEAD,
	// selected subdirectory rather than using the main checkout's HEAD.
	linkedNested := filepath.Join(linked, "nested")
	record.ProjectDirectory = &linkedNested
	record.CreateManagedWorktree = nil
	requireNoError(t, store.SaveSession(&record))
	requireNoError(t, controller.Reload())
	prepared, err := controller.prepareManagedRawWorktree(record.ID, executor)
	requireNoError(t, err)
	if prepared {
		t.Fatal("a linked checkout got a managed worktree without being asked")
	}
	explicit := true
	record.CreateManagedWorktree = &explicit
	requireNoError(t, store.SaveSession(&record))
	requireNoError(t, controller.Reload())
	prepared, err = controller.prepareManagedRawWorktree(record.ID, executor)
	requireNoError(t, err)
	if !prepared {
		t.Fatal("an explicit request got no managed worktree")
	}
	requireNoError(t, controller.Reload())
	managed := *worktreeTestsSession(t, controller, record.ID).ManagedWorktree
	if got, want := store.TestGit(managed.WorktreeRoot, []string{"rev-parse", "HEAD"}), store.TestGit(linked, []string{"rev-parse", "HEAD"}); got != want {
		t.Fatalf("HEAD = %q, want the linked checkout's %q", got, want)
	}
	if store.TestGit(managed.WorktreeRoot, []string{"rev-parse", "HEAD"}) == store.TestGit(root, []string{"rev-parse", "HEAD"}) {
		t.Fatal("the worktree started at the main checkout's HEAD")
	}
	if got := store.TestGit(managed.WorktreeRoot, []string{"branch", "--show-current"}); got != "side" {
		t.Fatalf("branch = %q, want side", got)
	}
	if managed.Kind != core.ManagedCheckoutKindClone {
		t.Fatalf("kind = %q, want clone", managed.Kind)
	}
	// The record stores no path for a managed checkout; it derives from the
	// descriptor.
	if directory := worktreeTestsSession(t, controller, record.ID).ProjectDirectory; directory != nil {
		t.Fatalf("project directory = %q, want none", *directory)
	}
	checkout, err := controller.State.Checkout(record.ID)
	requireNoError(t, err)
	if directory, ok := checkout.ProjectDirectory(); !ok || directory != filepath.Join(managed.WorktreeRoot, "nested") {
		t.Fatalf("checkout project directory = %q, %v", directory, ok)
	}
	requireNoError(t, worktreeTestsCleanup(controller, record.ID, executor))
	if _, err := os.Stat(filepath.Join(linked, "nested/file.txt")); err != nil {
		t.Fatalf("cleanup removed the linked checkout's file: %v", err)
	}
	if _, err := os.Stat(managed.WorktreeRoot); err == nil {
		t.Fatal("the managed checkout still exists")
	}

	record.ProjectDirectory = &root
	record.CreateManagedWorktree = nil
	requireNoError(t, store.SaveSession(&record))
	requireNoError(t, controller.Reload())
	prepared, err = controller.prepareManagedRawWorktree(record.ID, executor)
	requireNoError(t, err)
	if !prepared {
		t.Fatal("the primary checkout got no managed worktree by default")
	}
	requireNoError(t, worktreeTestsCleanup(controller, record.ID, executor))
}
