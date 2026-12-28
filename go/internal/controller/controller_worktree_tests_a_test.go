// The tests of mj-controller/src/controller/worktree/tests.rs, lines 28-1482
// (group A: clone creation, worktree choice, fetching origin, plain
// directories and project source resolution).

package controller

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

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
	requireNoError(t, createManagedClone(executor, &checkout, nil))
	requireNoError(t, os.RemoveAll(objectSource))
	if _, err := os.Stat(filepath.Join(checkout.WorktreeRoot, ".git/objects/info/alternates")); err == nil {
		t.Fatal("the clone still depends on an alternate object store")
	}
	store.TestGit(checkout.WorktreeRoot, []string{"cat-file", "-e", cachedOnly + "^{commit}"})
	copied := store.TestGit(checkout.WorktreeRoot, []string{"for-each-ref", "--format=update %(refname) %(objectname)", "refs/remotes/origin"})
	var comparable []string
	for _, line := range strings.Split(copied, "\n") {
		if !strings.HasPrefix(line, "update refs/remotes/origin/HEAD ") {
			comparable = append(comparable, line)
		}
	}
	if want, got := strings.TrimRight(refs.String(), " \t\r\n"), strings.Join(comparable, "\n"); got != want {
		t.Fatalf("the clone's origin refs differ from the source's (%d vs %d bytes)", len(got), len(want))
	}
	if got := store.TestGit(checkout.WorktreeRoot, []string{"symbolic-ref", "--quiet", "refs/remotes/origin/HEAD"}); got != "refs/remotes/origin/branch-0000" {
		t.Fatalf("origin HEAD = %q", got)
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
	requireNoError(t, createManagedClone(core.ProcessExecutor{}, &checkout, nil))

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
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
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
		requireNoError(t, createManagedWorktree(core.ProcessExecutor{}, owned, nil, primaryCheckoutRequirementAny, nil))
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

func cloneWithConfiguredOrigin(t *testing.T, source string) string {
	t.Helper()
	return cloneWithOriginOnTarget(t, source, core.ManagedWorktreeTargetLocal{})
}

func cloneWithOriginOnTarget(t *testing.T, source string, target core.ManagedWorktreeTarget) string {
	t.Helper()
	clone, err := tryCloneWithOrigin(t, source, target)
	requireNoError(t, err)
	return clone
}

func tryCloneWithOrigin(t *testing.T, source string, target core.ManagedWorktreeTarget) (string, error) {
	t.Helper()
	base := store.TestGit(source, []string{"rev-parse", "HEAD"})
	checkout := core.ManagedWorktree{
		Kind:                   core.ManagedCheckoutKindClone,
		SourceProjectDirectory: source,
		SourceRepository:       source,
		WorktreeRoot:           filepath.Join(source, ".mj/clones/several-urls"),
		Branch:                 "master",
		Target:                 target,
		BaseCommit:             &base,
	}
	return checkout.WorktreeRoot, createManagedClone(core.ProcessExecutor{}, &checkout, nil)
}

func TestManagedCloneRefusesPushRewriteAtPublishedPath(t *testing.T) {
	configDir := t.TempDir()
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(configDir, "gitconfig"))
	source := worktreeTestsCanonical(t, CommittedRepository(t))
	store.TestGit(source, []string{"config", "remote.origin.url", "fetch.git"})
	store.TestGit(source, []string{"config", "remote.origin.pushurl", "push.git"})
	anchored := core.AnchorGitURL(core.ThisMachineOS(), source, "push.git")
	included := filepath.Join(configDir, "redirect")
	store.TestGit(source, []string{"config", "--file", included, "url.https://example.invalid/redirect.insteadOf", anchored})
	// The exact Git directory excludes the sibling .provisioning checkout.
	gitDir := filepath.ToSlash(filepath.Join(source, ".mj/clones/several-urls/.git"))
	store.TestGit(source, []string{"config", "--global", "includeIf.gitdir:" + gitDir + ".path", filepath.ToSlash(included)})

	clone, err := tryCloneWithOrigin(t, source, core.ManagedWorktreeTargetLocal{})
	refusal, ok := core.RefusalOf(err)
	if !ok || refusal.Kind() != core.RefusalKindUnusable || !strings.Contains(refusal.Message(), "rewrites") {
		t.Errorf("expected actionable refusal for Git URL rewrites, got %v", err)
	}
	if _, err := os.Lstat(clone); !os.IsNotExist(err) {
		t.Errorf("expected published clone to be removed, lstat returned %v", err)
	}
}

func TestManagedCloneRefusesRewrittenRelocatedOrigin(t *testing.T) {
	for _, scope := range []string{"--local", "--global"} {
		for _, scenario := range []string{"aliasFetch", "implicitPush", "explicitPush"} {
			t.Run(strings.TrimPrefix(scope, "--")+"/"+scenario, func(t *testing.T) {
				t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "gitconfig"))
				source := CommittedRepository(t)
				origin, destination, rule := "fetch.git", "fetch.git", "insteadOf"
				switch scenario {
				case "aliasFetch":
					origin = "team:repo.git"
					store.TestGit(source, []string{"config", scope, "url.fetch.git.insteadOf", origin})
				case "implicitPush":
					rule = "pushInsteadOf"
				case "explicitPush":
					destination = "push.git"
					store.TestGit(source, []string{"config", "remote.origin.pushurl", destination})
				}
				store.TestGit(source, []string{"config", "remote.origin.url", origin})
				// Only relocation makes the absolute path match this second rule.
				anchored := core.AnchorGitURL(core.ThisMachineOS(), source, destination)
				redirect := t.TempDir()
				store.TestGit(source, []string{"config", scope, "url." + redirect + "." + rule, anchored})

				_, err := tryCloneWithOrigin(t, source, core.ManagedWorktreeTargetLocal{})
				refusal, ok := core.RefusalOf(err)
				if !ok || refusal.Kind() != core.RefusalKindUnusable || !strings.Contains(refusal.Message(), "rewrites") {
					t.Fatalf("expected actionable refusal for Git URL rewrites, got %v", err)
				}
				if strings.Contains(refusal.Message(), source) || strings.Contains(refusal.Message(), redirect) {
					t.Fatalf("rewrite refusal exposes a path: %q", refusal.Message())
				}
			})
		}
	}

	t.Run("helperWrappedCredentialRedirect", func(t *testing.T) {
		globalConfig := filepath.Join(t.TempDir(), "gitconfig")
		t.Setenv("GIT_CONFIG_GLOBAL", globalConfig)
		source := CommittedRepository(t)
		store.TestGit(source, []string{"config", "remote.origin.url", "fetch.git"})
		destination := "fetch.git"
		anchored := core.AnchorGitURL(core.ThisMachineOS(), source, destination)
		config := fmt.Sprintf("[url \"https::https://host/repo?token=secret\"]\n\tinsteadOf = %q\n", anchored)
		if err := os.WriteFile(globalConfig, []byte(config), 0o600); err != nil {
			t.Fatal(err)
		}

		_, err := tryCloneWithOrigin(t, source, core.ManagedWorktreeTargetLocal{})
		refusal, ok := core.RefusalOf(err)
		if !ok || refusal.Kind() != core.RefusalKindUnusable || !strings.Contains(refusal.Message(), "rewrites") {
			t.Fatalf("expected actionable refusal for Git URL rewrites, got %v", err)
		}
		if strings.Contains(refusal.Message(), source) || strings.Contains(refusal.Message(), "token=secret") {
			t.Fatalf("rewrite refusal exposes a path or credential: %q", refusal.Message())
		}
	})
}

func TestManagedClonePreservesRewriteFragments(t *testing.T) {
	source := CommittedRepository(t)
	store.TestGit(source, []string{"remote", "add", "origin", "git://example.invalid/project"})
	store.TestGit(source, []string{"config", "url.ssh.insteadOf", "git"})
	clone := cloneWithConfiguredOrigin(t, source)
	if got := store.TestGit(clone, []string{"remote", "get-url", "origin"}); got != "ssh://example.invalid/project" {
		t.Fatalf("rewritten URL = %q", got)
	}
}

func TestManagedCloneRelativeOrigin(t *testing.T) {
	checkManagedCloneRelativeOrigin(t, core.ManagedWorktreeTargetLocal{})
}

func checkManagedCloneRelativeOrigin(t *testing.T, target core.ManagedWorktreeTarget) {
	t.Helper()
	for _, scenario := range []string{"fetch", "pushurl", "pushInsteadOf", "alias", "shallow", "globalPushInsteadOf", "globalAlias", "absolute"} {
		t.Run(scenario, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(root, "gitconfig"))
			upstream := CommittedRepository(t)
			parent := store.TestGit(upstream, []string{"rev-parse", "HEAD"})
			store.TestGit(upstream, []string{"commit", "--allow-empty", "-m", "tip"})
			fetch := filepath.Join(root, "fetch.git")
			store.TestGit(root, []string{"clone", "--bare", upstream, fetch})
			source := filepath.Join(root, "source")
			args := []string{"clone", "--no-local"}
			if scenario == "shallow" {
				args = append(args, "--depth=1")
			}
			store.TestGit(root, append(args, fetch, source))

			origin, push := "../fetch.git", fetch
			switch scenario {
			case "pushurl", "pushInsteadOf", "globalPushInsteadOf", "alias":
				push = filepath.Join(root, "push.git")
				store.TestGit(root, []string{"init", "--bare", push})
			}
			switch scenario {
			case "pushurl":
				origin = fetch
				store.TestGit(source, []string{"config", "remote.origin.pushurl", "../push.git"})
			case "pushInsteadOf":
				store.TestGit(source, []string{"config", "url." + push + ".pushInsteadOf", origin})
			case "globalPushInsteadOf":
				store.TestGit(source, []string{"config", "--global", "url." + push + ".pushInsteadOf", origin})
			case "globalAlias":
				origin = "team:repo.git"
				store.TestGit(source, []string{"config", "--global", "url.../fetch.git.insteadOf", origin})
			case "absolute":
				origin = filepath.ToSlash(source) + "/../fetch.git"
				store.TestGit(source, []string{"config", "url.../wrong.git.insteadOf", "../fetch.git"})
			case "alias":
				origin = "team:repo.git"
				store.TestGit(source, []string{"config", "url.../fetch.git.insteadOf", origin})
				store.TestGit(source, []string{"config", "url.../push.git.pushInsteadOf", origin})
			}
			store.TestGit(source, []string{"remote", "set-url", "origin", origin})
			clone := cloneWithOriginOnTarget(t, source, target)
			if scenario == "shallow" {
				if got := store.TestGit(clone, []string{"rev-parse", "HEAD^"}); got != parent {
					t.Fatalf("seeded parent = %q, want %q", got, parent)
				}
			}

			// Publish a new ref after seeding so only the fetch endpoint has it.
			store.TestGit(fetch, []string{"branch", "later", parent})
			if out := worktreeTestsCapture(t, clone, "fetch", "origin", "refs/heads/later"); !out.Status.Success() {
				t.Fatalf("fetch origin: %s", out.Stderr)
			}
			if got := store.TestGit(clone, []string{"rev-parse", "FETCH_HEAD"}); got != parent {
				t.Fatalf("fetched %q, want %q", got, parent)
			}
			if out := worktreeTestsCapture(t, clone, "push", "origin", "HEAD:refs/heads/published"); !out.Status.Success() {
				t.Fatalf("push origin: %s", out.Stderr)
			}
			if !branchExists(push, "published") {
				t.Fatalf("push did not reach %s", push)
			}
			if got, want := store.TestGit(push, []string{"rev-parse", "refs/heads/published"}), store.TestGit(clone, []string{"rev-parse", "HEAD"}); got != want {
				t.Fatalf("published %q, want %q", got, want)
			}
			if push != fetch && branchExists(fetch, "published") {
				t.Fatal("push also updated the fetch repository")
			}
		})
	}
}

// Git fetches from the first of origin's URLs, while `git config --get`
// answers the last. The clone keeps the URL as configured, because the local
// rewrites it copies give it the same fetch and push destinations.
func TestManagedCloneOriginIsTheURLGitFetchesFromAsConfigured(t *testing.T) {
	source := CommittedRepository(t)
	fetch, push := t.TempDir(), t.TempDir()
	store.TestGit(source, []string{"remote", "add", "origin", "team:project.git"})
	store.TestGit(source, []string{"config", "--add", "remote.origin.url", "mirror:project.git"})
	store.TestGit(source, []string{"config", "url." + fetch + "/.insteadOf", "team:"})
	store.TestGit(source, []string{"config", "url." + push + "/.pushInsteadOf", "team:"})
	store.TestGit(source, []string{"config", "url." + t.TempDir() + "/.pushInsteadOf", "mirror:"})
	clone := cloneWithConfiguredOrigin(t, source)
	for _, args := range [][]string{
		{"config", "--get-all", "remote.origin.url"},
		{"remote", "get-url", "origin"},
		{"remote", "get-url", "--push", "--all", "origin"},
	} {
		if got, want := store.TestGit(clone, args), store.TestGit(source, args); got != want {
			t.Errorf("git %s = %q in the clone, %q in the source", strings.Join(args, " "), got, want)
		}
	}
}

func TestManagedClonePreservesPushURLsAfterReset(t *testing.T) {
	source := CommittedRepository(t)
	store.TestGit(source, []string{"remote", "add", "origin", "team:project.git"})
	for _, url := range []string{"old:project.git", "", "first:project.git", "second:project.git"} {
		store.TestGit(source, []string{"config", "--add", "remote.origin.pushurl", url})
	}
	clone := cloneWithConfiguredOrigin(t, source)
	if got := store.TestGit(clone, []string{"config", "--get-all", "remote.origin.pushurl"}); got != "first:project.git\nsecond:project.git" {
		t.Fatalf("clone push URLs after reset = %q", got)
	}
}

func TestWorktreeChoiceSurvivesReloadAndControlsCreation(t *testing.T) {
	skipLocalBareOnWindows(t)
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

// plainDirectoryRefusal is what refuses a managed checkout in a plain
// directory on the local bare target: a Git project is required.
func plainDirectoryRefusal(posix, windows string) string {
	return posix
}

func TestExplicitWorktreeCreationRejectsPlainDirectories(t *testing.T) {
	directory := t.TempDir()
	record := RawSessionOn("localhost", directory)
	explicit := true
	record.CreateManagedWorktree = &explicit
	id := record.ID
	controller := worktreeTestsController(worktreeTestsLocalBareConfig(), record)
	options, err := controller.ManagedWorktreeOptions("localhost", directory, core.ProcessExecutor{})
	requireNoError(t, err)
	if options != (core.ManagedWorktreeOptions{}) {
		t.Fatalf("options for a plain directory = %+v", options)
	}
	_, err = controller.prepareManagedRawWorktree(id, core.ProcessExecutor{})
	requireErrorContains(t, err, plainDirectoryRefusal("not in a Git repository", "a managed clone is not yet supported on Windows targets (#1791)"))
	if _, err := os.Stat(filepath.Join(directory, ".git")); err == nil {
		t.Fatal("the plain directory became a repository")
	}
}

func TestALaunchBaseStartsTheWorktreeAtThatCommit(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !inRegistrationChild(t, "MJ_TEST_WORKTREE_LAUNCH_BASE_CHILD") {
		return
	}
	installIsolatedWriter(t)
	repository := CommittedRepository(t)
	root := worktreeTestsCanonical(t, repository)
	first := store.TestGit(root, []string{"rev-parse", "HEAD"})
	requireNoError(t, os.WriteFile(filepath.Join(root, "nested/file.txt"), []byte("second\n"), 0o666))
	store.TestGit(root, []string{"commit", "-am", "second"})

	config := worktreeTestsLocalBareConfig()
	requireNoError(t, config.Save())
	controller := &Controller{Config: config, State: core.NewStateState()}
	executor := core.ProcessExecutor{}

	record := RawSessionOn("localhost", filepath.Join(root, "nested"))
	record.LaunchBase = ctlStr("HEAD~1")
	requireNoError(t, store.SaveSession(&record))
	requireNoError(t, controller.Reload())
	prepared, err := controller.prepareManagedRawWorktree(record.ID, executor)
	requireNoError(t, err)
	if !prepared {
		t.Fatal("a launch base got no managed worktree")
	}
	requireNoError(t, controller.Reload())
	managed := *worktreeTestsSession(t, controller, record.ID).ManagedWorktree
	// The revision is resolved once, at creation, and the checkout starts there.
	if managed.BaseCommit == nil || *managed.BaseCommit != first {
		t.Fatalf("base commit = %v, want %q", managed.BaseCommit, first)
	}
	if got := store.TestGit(managed.WorktreeRoot, []string{"rev-parse", "HEAD"}); got != first {
		t.Fatalf("HEAD = %q, want %q", got, first)
	}
	// The start outlives a rewrite of every branch and Git's pruning, so the
	// session's changes can still be compared with it (#2712).
	clone := managed.WorktreeRoot
	store.TestGit(clone, []string{"commit", "-q", "--amend", "--allow-empty", "-m", "rewritten"})
	for line := range strings.Lines(store.TestGit(clone, []string{"for-each-ref", "--format=%(refname)", "refs/heads"})) {
		if name := strings.TrimSpace(line); name != "refs/heads/"+managed.Branch {
			store.TestGit(clone, []string{"update-ref", "-d", name})
		}
	}
	store.TestGit(clone, []string{"reflog", "expire", "--expire=now", "--expire-unreachable=now", "--all"})
	store.TestGit(clone, []string{"gc", "-q", "--prune=now"})
	if got := store.TestGit(clone, []string{"rev-parse", "--verify", first + "^{commit}"}); got != first {
		t.Fatalf("pruned start resolves to %q, want %q", got, first)
	}
	requireNoError(t, worktreeTestsCleanup(controller, record.ID, executor))

	// A revision the repository does not hold fails provisioning rather than
	// launching at HEAD and ignoring what the caller asked for.
	record = RawSessionOn("localhost", filepath.Join(root, "nested"))
	record.ManagedWorktree = nil
	record.LaunchBase = ctlStr("no-such-revision")
	requireNoError(t, store.SaveSession(&record))
	requireNoError(t, controller.Reload())
	_, err = controller.prepareManagedRawWorktree(record.ID, executor)
	if err == nil || !strings.Contains(err.Error(), "resolve the launch base") {
		t.Fatalf("unexpected error: %v", err)
	}
}

// Hard-won: 90fc17a2b: a new clone started from the host's stale cached origin ref.
func TestANewCloneStartsAtTheRemoteTipTheHostHadNotFetched(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !inRegistrationChild(t, "MJ_TEST_WORKTREE_FETCHES_ORIGIN_CHILD") {
		return
	}
	installIsolatedWriter(t)
	repository := CommittedRepository(t)
	root := worktreeTestsCanonical(t, repository)
	remote := t.TempDir()
	store.TestGit(remote, []string{"init", "--bare", "--initial-branch=master"})
	store.TestGit(root, []string{"remote", "add", "origin", remote})
	store.TestGit(root, []string{"push", "--set-upstream", "origin", "master"})
	store.TestGit(root, []string{"remote", "set-head", "origin", "master"})
	store.TestGit(root, []string{"fetch", "origin"})
	fetchHead, err := os.ReadFile(filepath.Join(root, ".git/FETCH_HEAD"))
	requireNoError(t, err)
	hostHead := store.TestGit(root, []string{"rev-parse", "HEAD"})
	// A teammate pushes after the host's last fetch.
	teammate := t.TempDir()
	store.TestGit(teammate, []string{"clone", remote, "."})
	store.TestGit(teammate, []string{"config", "user.name", "Teammate"})
	store.TestGit(teammate, []string{"config", "user.email", "teammate@example.invalid"})
	requireNoError(t, os.WriteFile(filepath.Join(teammate, "nested/file.txt"), []byte("pushed\n"), 0o666))
	store.TestGit(teammate, []string{"commit", "-am", "pushed"})
	store.TestGit(teammate, []string{"push"})
	pushed := store.TestGit(teammate, []string{"rev-parse", "HEAD"})

	config := worktreeTestsLocalBareConfig()
	requireNoError(t, config.Save())
	controller := &Controller{Config: config, State: core.NewStateState()}
	record := RawSessionOn("localhost", filepath.Join(root, "nested"))
	requireNoError(t, store.SaveSession(&record))
	requireNoError(t, controller.Reload())
	prepared, err := controller.prepareManagedRawWorktree(record.ID, git231Executor{})
	requireNoError(t, err)
	if !prepared {
		t.Fatal("the session got no managed worktree")
	}
	managed := *worktreeTestsSession(t, controller, record.ID).ManagedWorktree
	if managed.BaseCommit == nil || *managed.BaseCommit != pushed {
		t.Fatalf("base commit = %v, want %q", managed.BaseCommit, pushed)
	}
	if after, err := os.ReadFile(filepath.Join(root, ".git/FETCH_HEAD")); err != nil || !bytes.Equal(after, fetchHead) {
		t.Fatalf("FETCH_HEAD changed: %q, %v", after, err)
	}
	if got := store.TestGit(managed.WorktreeRoot, []string{"rev-parse", "HEAD"}); got != pushed {
		t.Fatalf("HEAD = %q, want %q", got, pushed)
	}
	// The base reached the source repository, where clone recovery looks for
	// it, and the host's own branch and files did not move.
	if got := store.TestGit(root, []string{"rev-parse", "refs/remotes/origin/master"}); got != pushed {
		t.Fatalf("origin/master = %q, want %q", got, pushed)
	}
	if got := store.TestGit(root, []string{"rev-parse", "master"}); got != hostHead {
		t.Fatalf("master moved to %q", got)
	}
	if got := store.TestGit(root, []string{"status", "--porcelain"}); got != "" {
		t.Fatalf("the host checkout changed: %q", got)
	}
	requireNoError(t, worktreeTestsCleanup(controller, record.ID, core.ProcessExecutor{}))

	// A workspace session moving into a checkout gets its clone the same way.
	requireNoError(t, os.WriteFile(filepath.Join(teammate, "nested/file.txt"), []byte("pushed again\n"), 0o666))
	store.TestGit(teammate, []string{"commit", "-am", "pushed again"})
	store.TestGit(teammate, []string{"push"})
	pushedAgain := store.TestGit(teammate, []string{"rev-parse", "HEAD"})
	controller.Config.Bundles["project"] = store.LocalBundle(root)
	workspace := store.CheckpointTestSession("fedcba9876543210fedcba9876543210")
	workspace.State = core.SessionStateStopped
	workspace.BundleID = "project"
	conversion, err := controller.planWorkspaceToRaw(&workspace, "localhost", false, git231Executor{})
	requireNoError(t, err)
	if conversion.worktree.BaseCommit == nil || *conversion.worktree.BaseCommit != pushedAgain {
		t.Fatalf("base commit = %v, want %q", conversion.worktree.BaseCommit, pushedAgain)
	}
}

func TestConcurrentSessionStartsFetchOneRepositoryOneAtATime(t *testing.T) {
	var fetching, most, fetches atomic.Int64
	executor := &ctlTestExecutor{}
	executor.execute = func(command *core.CommandSpec) (core.CommandOutput, error) {
		if slices.Contains(command.Args, "fetch") {
			now := fetching.Add(1)
			for {
				seen := most.Load()
				if now <= seen || most.CompareAndSwap(seen, now) {
					break
				}
			}
			time.Sleep(50 * time.Millisecond)
			fetching.Add(-1)
			fetches.Add(1)
		}
		return core.CommandOutput{Status: 0, Stdout: []byte("https://example.test/repo.git\n"), Stderr: []byte{}}, nil
	}
	repository := "/home/dev/concurrent-fetch-project"
	var wait sync.WaitGroup
	var failures [4]error
	for i := range failures {
		wait.Add(1)
		go func() {
			defer wait.Done()
			failures[i] = refreshSourceOrigin(executor, core.ManagedWorktreeTargetLocal{}, repository, "https://example.test/repo.git", core.FixedGithubToken(nil))
		}()
	}
	wait.Wait()
	for i, err := range failures {
		if err != nil {
			t.Fatalf("fetch %d: %v", i, err)
		}
	}
	if got := fetches.Load(); got != 4 {
		t.Fatalf("fetches = %d, want 4", got)
	}
	if got := most.Load(); got != 1 {
		t.Fatalf("most simultaneous fetches = %d, want 1", got)
	}
}

func TestAGithubSSHOriginWithoutAKeyIsFetchedOverHTTPS(t *testing.T) {
	type fetchResult struct {
		err     error
		fetches [][]string
	}
	fetch := func(url string, httpsWorks bool, token *string) fetchResult {
		var mu sync.Mutex
		var fetches [][]string
		executor := &ctlTestExecutor{}
		executor.execute = func(command *core.CommandSpec) (core.CommandOutput, error) {
			if output, ok := gitSSHCommandUnset(command); ok {
				return output, nil
			}
			if _, ok := command.SensitiveEnv("GH_TOKEN"); ok {
				t.Fatal("host-only Git command received a token")
			}
			if slices.Contains(command.Args, "get-url") {
				return core.CommandOutput{Stdout: []byte("https://github.com/owner/repo.git\n")}, nil
			}
			mu.Lock()
			fetches = append(fetches, slices.Clone(command.Args))
			mu.Unlock()
			https := slices.ContainsFunc(command.Args, func(arg string) bool { return strings.Contains(arg, "insteadOf") })
			if https && httpsWorks {
				return core.CommandOutput{Status: 0, Stdout: []byte{}, Stderr: []byte{}}, nil
			}
			stderr := "publickey"
			if https {
				stderr = "https refused"
			}
			return core.CommandOutput{Status: 128, Stdout: []byte{}, Stderr: []byte(stderr)}, nil
		}
		err := refreshSourceOrigin(executor, core.ManagedWorktreeTargetLocal{}, "/home/dev/ssh-origin-project", url, core.FixedGithubToken(token))
		mu.Lock()
		defer mu.Unlock()
		return fetchResult{err, fetches}
	}

	for _, url := range []string{"git@github.com:owner/repo.git", "ssh://git@github.com/owner/repo.git"} {
		result := fetch(url, true, nil)
		requireNoError(t, result.err)
		if len(result.fetches) != 2 {
			t.Fatalf("%s: %d fetches, want 2", url, len(result.fetches))
		}
		for _, prefix := range []string{"git@github.com:", "ssh://git@github.com/"} {
			rewrite := "url.https://github.com/.insteadOf=" + prefix
			if !slices.Contains(result.fetches[1], rewrite) {
				t.Fatalf("%s: %q", url, result.fetches[1])
			}
		}
		if last := result.fetches[1][len(result.fetches[1])-1]; last != "origin" {
			t.Fatalf("%s: the retry ends with %q, want origin", url, last)
		}
	}

	// Both failures reach the person, so neither credential problem hides.
	result := fetch("git@github.com:owner/repo.git", false, nil)
	if result.err == nil {
		t.Fatal("two refused fetches succeeded")
	}
	if text := result.err.Error(); !strings.Contains(text, "publickey") || !strings.Contains(text, "https refused") {
		t.Fatalf("%s", text)
	}

	// Even with a configured token, other hosts keep their own credentials.
	fetch("https://github.com.example.org/owner/repo.git", false, ctlStr("checkout-only"))
	// Another server's SSH failure is not retried against GitHub.
	result = fetch("git@gitlab.com:owner/repo.git", true, ctlStr("checkout-only"))
	if result.err == nil || !strings.Contains(result.err.Error(), "publickey") {
		t.Fatalf("error = %v", result.err)
	}
	if len(result.fetches) != 1 {
		t.Fatalf("%d fetches, want 1", len(result.fetches))
	}
}

func TestManagedCloneAuthenticatesFetchAndDefaultBranch(t *testing.T) {
	// Git's HTTPS transport asks the real credential helper, then serves
	// this repository over Git's remote-helper protocol without a network.
	const transport = `#!/bin/sh
set -eu
printf 'url=%s\n\n' "$2" | git credential fill | grep -qx 'password=checkout-only' || exit 1
read -r request
test "$request" = capabilities
printf 'connect\n\n'
read -r request
test "$request" = 'connect git-upload-pack'
printf '\n'
exec git upload-pack .
`
	for _, tc := range []struct {
		name      string
		target    core.ManagedWorktreeTarget
		url       string
		hostLogin bool
	}{
		{"local HTTPS", core.ManagedWorktreeTargetLocal{}, "https://github.com/example/private.git", false},
		{"GitHub alias", core.ManagedWorktreeTargetLocal{}, "team:private.git", false},
		{"SSH alias without a key", core.ManagedWorktreeTargetSsh{Destination: "fixture"}, "team-ssh:private.git", false},
		{"SSH alias with host login", core.ManagedWorktreeTargetSsh{Destination: "fixture"}, "team-ssh:private.git", true},
		{"SSH host without a key", core.ManagedWorktreeTargetSsh{Destination: "fixture"}, "git@github.com:example/private.git", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := CommittedRepository(t)
			store.TestGit(root, []string{"remote", "add", "origin", tc.url})
			store.TestGit(root, []string{"config", "url.https://github.com/example/.insteadOf", "team:"})
			store.TestGit(root, []string{"config", "url.git@github.com:example/.insteadOf", "team-ssh:"})
			store.TestGit(root, []string{"config", "remote.origin.followRemoteHEAD", "never"})
			store.TestGit(root, []string{"config", "--add", "remote.origin.fetch", "+refs/heads/master:refs/extra/tip"})
			store.TestGit(root, []string{"config", "remote.origin.prune", "true"})
			store.TestGit(root, []string{"update-ref", "refs/remotes/origin/retired", "HEAD"})
			bin := t.TempDir()
			requireNoError(t, os.WriteFile(filepath.Join(bin, "git-remote-https"), []byte(transport), 0o755))
			const secret = "checkout-only"
			token := ctlStr(secret)
			if tc.hostLogin {
				token = nil
				store.TestGit(root, []string{"config", "credential.https://github.com.helper", "!f() { echo username=host; echo password=checkout-only; }; f"})
			}
			var lookups int
			executor := &ctlTestExecutor{execute: func(cmd *core.CommandSpec) (core.CommandOutput, error) {
				if strings.Contains(fmt.Sprint(cmd.Args, cmd.Env), secret) {
					t.Fatal("token visible in command arguments or public environment")
				}
				if strings.HasPrefix(cmd.Purpose, "resolve remote default branch") {
					lookups++
				}
				run := *cmd
				if cmd.Program == "ssh" {
					run = newLocalSSH(root).shellCommand(cmd)
					if input, ok := cmd.SensitiveStdin(); ok {
						if !strings.HasSuffix(cmd.Purpose, " over HTTPS") {
							t.Fatal("token sent outside the HTTPS retry")
						}
						run = run.WithSensitiveStdin(input)
					}
				}
				run.ClearEnv = true
				run.Env["PATH"] = os.Getenv("PATH")
				run.Env["HOME"] = root
				run.Env["GIT_CONFIG_NOSYSTEM"] = "1"
				run.Env["GIT_EXEC_PATH"] = bin
				run.Env["GIT_SSH_COMMAND"] = "false"
				return core.ProcessExecutor{}.Execute(&run)
			}}
			repo := root
			if _, remote := tc.target.(core.ManagedWorktreeTargetSsh); remote {
				repo = "."
			}
			branch, start, err := managedCloneStartingBranch(executor, tc.target, repo, nil, core.FixedGithubToken(token))
			if got := store.TestGit(root, []string{"config", "--get", "remote.origin.url"}); got != tc.url {
				t.Fatalf("origin changed to %q", got)
			}
			if tc.url == "team-ssh:private.git" {
				// Probe the target's Git, which may differ from the local Git.
				// Older Git appends to the URL list even after an empty value.
				const https = "https://github.com/example/private.git"
				got, probeErr := managedGitStdout(executor, tc.target, repo,
					[]string{"-c", "remote.origin.url=", "-c", "remote.origin.url=" + https, "remote", "get-url", "origin"}, "probe origin URL reset")
				requireNoError(t, probeErr)
				if got != https {
					requireErrorContains(t, err, "fetch origin failed")
					return
				}
			}
			requireNoError(t, err)
			store.TestGit(root, []string{"show-ref", "--verify", "refs/extra/tip"})
			if got := store.TestGit(root, []string{"branch", "-r", "--list", "origin/retired"}); got != "" {
				t.Fatalf("fetch ignored remote.origin.prune and retained %q", got)
			}
			if start != "refs/remotes/origin/master" || branch != "master" || lookups == 0 {
				t.Fatalf("branch=%q start=%q lookups=%d", branch, start, lookups)
			}
		})
	}
}

func TestALaunchBaseOnAPlainDirectoryFailsInsteadOfBeingIgnored(t *testing.T) {
	directory := t.TempDir()
	record := RawSessionOn("localhost", directory)
	record.LaunchBase = ctlStr("HEAD")
	id := record.ID
	controller := worktreeTestsController(worktreeTestsLocalBareConfig(), record)
	_, err := controller.prepareManagedRawWorktree(id, core.ProcessExecutor{})
	requireErrorContains(t, err, plainDirectoryRefusal("not in a Git repository", "`branch` and `base` need a managed clone"))
}

func TestLocalBareValidationAcceptsProjectsAndPlainDirectoriesButRejectsMissingPaths(t *testing.T) {
	project := CommittedRepository(t)
	plain := t.TempDir()
	unborn := t.TempDir()
	if output, err := exec.Command("git", "init", "-q", unborn).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, output)
	}
	controller := &Controller{Config: worktreeTestsLocalBareConfig(), State: core.NewStateState()}
	requireNoError(t, controller.ValidateProjectDirectory("localhost", project, core.ProcessExecutor{}))
	requireNoError(t, controller.ValidateProjectDirectory("localhost", plain, core.ProcessExecutor{}))
	requireNoError(t, controller.ValidateProjectDirectory("localhost", unborn, core.ProcessExecutor{}))
	if err := controller.ValidateProjectDirectory("localhost", filepath.Join(plain, "missing"), core.ProcessExecutor{}); err == nil {
		t.Fatal("a missing directory was accepted")
	}
}

func TestAPlainLocalDirectoryStartsWithoutCreatingAGitWorktree(t *testing.T) {
	plain := t.TempDir()
	session := RawSessionOn("localhost", plain)
	sessionID := session.ID
	controller := worktreeTestsController(worktreeTestsLocalBareConfig(), session)
	prepared, err := controller.prepareManagedRawWorktree(sessionID, core.ProcessExecutor{})
	requireNoError(t, err)
	if prepared {
		t.Fatal("a plain directory got a managed worktree")
	}
	recorded := worktreeTestsSession(t, controller, sessionID)
	if recorded.ProjectDirectory == nil || *recorded.ProjectDirectory != plain {
		t.Fatalf("project directory = %v, want %q", recorded.ProjectDirectory, plain)
	}
	if recorded.ManagedWorktree != nil {
		t.Fatal("a managed worktree was recorded")
	}
	if _, err := os.Stat(filepath.Join(plain, ".git")); err == nil {
		t.Fatal("the plain directory became a repository")
	}
}

// plainDirectories are the directories a bare local session accepts as
// plain: a folder, and a clone of an empty GitHub repository, which also
// records its GitHub source (#2815).
func plainDirectories(t *testing.T) map[string]string {
	t.Helper()
	clone := t.TempDir()
	for _, args := range [][]string{
		{"init", "-q", clone},
		{"-C", clone, "remote", "add", "origin", "https://github.com/acme/widgets.git"},
	} {
		if output, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, output)
		}
	}
	return map[string]string{"folder": t.TempDir(), "empty GitHub clone": clone}
}

// acceptPlainDirectory is the project a bare local session records for a
// directory from plainDirectories.
func acceptPlainDirectory(t *testing.T, name string, directory string) core.ProjectBundleSnapshot {
	t.Helper()
	resolved, err := core.ResolveLocalDirectory(directory, core.ProcessExecutor{})
	requireNoError(t, err)
	project := mjimport.DirectorySnapshot(&resolved)
	if !project.PrimaryIsPlainDirectory() {
		t.Fatalf("the snapshot records no plain directory: %+v", project)
	}
	github := len(project.GithubRepositories()) != 0
	if want := name == "empty GitHub clone"; github != want {
		t.Fatalf("GitHub repositories = %v", project.GithubRepositories())
	}
	return project
}

func TestAPlainLocalDirectoryCannotConvertIntoABundleWorkspace(t *testing.T) {
	for name, plain := range plainDirectories(t) {
		t.Run(name, func(t *testing.T) {
			project := acceptPlainDirectory(t, name, plain)
			session := RawSessionOn("localhost", plain)
			session.TargetTemplateID = "local-bare"
			session.Project = &project
			config := ResumeCompatibilityConfig()

			_, err := client.ResumeCompatibility(&session, &config, "podman")
			if err == nil {
				t.Fatal("a plain directory resumed on a container")
			}
			detail := err.Error()
			if !strings.Contains(detail, "without a committed Git checkout") {
				t.Fatalf("%s", detail)
			}
			if !strings.Contains(detail, "resume it on a local bare target") {
				t.Fatalf("%s", detail)
			}

			checkout := session.RecordCheckout()
			_, err = planRawToWorkspaceForSession(&session, checkout, &config, core.ProcessExecutor{})
			requireWorkspaceRefusal(t, err, core.RefusalKindUnusable, true, "This session's project is a directory without a committed Git checkout, so it cannot move into an isolated workspace. Choose a local bare target.")
		})
	}
}

func TestManagedWorktreeOriginUsesSourceRepositoryWhileCheckoutIsRetired(t *testing.T) {
	executor := &ctlTestExecutor{}
	executor.execute = func(command *core.CommandSpec) (core.CommandOutput, error) {
		prefix := []string{"-C", "/home/dev/project", "-c", core.GitRefLockWaitConfig}
		if !slices.Equal(command.Args[:len(prefix)], prefix) {
			t.Errorf("args = %q, want the source repository", command.Args)
		}
		// Git fetches from the first of origin's URLs.
		switch args := command.Args[len(prefix):]; {
		case slices.Equal(args, []string{"config", "--null", "--get-all", "remote.origin.url"}):
			return core.CommandOutput{Stdout: []byte("git@github.com:example/project.git\x00git@github.com:example/mirror.git\x00")}, nil
		default:
			t.Errorf("unexpected Git command %q", args)
			return core.CommandOutput{Status: 1}, nil
		}
	}
	session := ManagedRawSession(core.ManagedWorktreeTargetLocal{})
	sessionID := session.ID
	controller := worktreeTestsController(core.DefaultConfig(), session)

	source, err := controller.ResolveSessionProjectSource(sessionID, executor)
	requireNoError(t, err)

	if source.Key != "github:example/project" {
		t.Fatalf("key = %q", source.Key)
	}
}

func TestRawNoOriginUsesTheCanonicalMainRepositoryRoot(t *testing.T) {
	// A local root is made canonical, so the directories Git names exist.
	directory := t.TempDir()
	side := filepath.Join(directory, "worktrees", "project-side")
	main := filepath.Join(directory, "projects", "project")
	requireNoError(t, os.MkdirAll(side, 0o777))
	requireNoError(t, os.MkdirAll(filepath.Join(main, ".git"), 0o777))
	main = worktreeTestsCanonical(t, main)
	session := RawSessionOn("localhost", side)
	sessionID := session.ID
	controller := worktreeTestsController(worktreeTestsLocalBareConfig(), session)
	executor := &ctlTestExecutor{}
	executor.execute = func(command *core.CommandSpec) (core.CommandOutput, error) {
		if slices.Contains(command.Args, "config") {
			return core.CommandOutput{Status: 1, Stdout: []byte{}, Stderr: []byte{}}, nil
		}
		var stdout string
		switch {
		case slices.Contains(command.Args, "--is-bare-repository"):
			stdout = "false\n"
		case slices.Contains(command.Args, "--show-toplevel"):
			stdout = side + "\n"
		case slices.Contains(command.Args, "--git-common-dir"):
			stdout = filepath.Join(main, ".git") + "\n"
		default:
			panic(fmt.Sprintf("unexpected command %q", command.Args))
		}
		return core.CommandOutput{Status: 0, Stdout: []byte(stdout), Stderr: []byte{}}, nil
	}

	source, err := controller.ResolveSessionProjectSource(sessionID, executor)
	requireNoError(t, err)

	if want := "path:" + main; source.Key != want {
		t.Fatalf("key = %q, want %q", source.Key, want)
	}
	if source.Short != "project" {
		t.Fatalf("short = %q", source.Short)
	}
	if source.Full != main {
		t.Fatalf("full = %q, want %q", source.Full, main)
	}
}

func TestRawNonGitDirectoryKeepsItsLocalPathSource(t *testing.T) {
	session := RawSessionOn("localhost", "/scratch/project")
	sessionID := session.ID
	controller := worktreeTestsController(worktreeTestsLocalBareConfig(), session)
	var mu sync.Mutex
	var commands []core.CommandSpec
	executor := &ctlTestExecutor{}
	executor.execute = func(command *core.CommandSpec) (core.CommandOutput, error) {
		mu.Lock()
		commands = append(commands, command.Clone())
		mu.Unlock()
		status := 1
		if !slices.Contains(command.Args, "config") {
			if !slices.Contains(command.Args, "--show-toplevel") {
				t.Errorf("unexpected command %q", command.Args)
			}
			status = 128
		}
		return core.CommandOutput{Status: status, Stdout: []byte{}, Stderr: []byte("fatal: not a git repository\n")}, nil
	}

	source, err := controller.ResolveSessionProjectSource(sessionID, executor)
	requireNoError(t, err)

	if source.Key != "path:/scratch/project" {
		t.Fatalf("key = %q", source.Key)
	}
	if source.Full != "/scratch/project" {
		t.Fatalf("full = %q", source.Full)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(commands) != 2 {
		t.Fatalf("%d commands ran, want 2", len(commands))
	}
}

func TestProjectRootLookupReportsGitFailuresInsteadOfTreatingThemAsNonGit(t *testing.T) {
	executor := &ctlTestExecutor{}
	executor.execute = func(*core.CommandSpec) (core.CommandOutput, error) {
		return core.CommandOutput{Status: 128, Stdout: []byte{}, Stderr: []byte("fatal: detected dubious ownership in repository")}, nil
	}
	_, _, err := resolveGitRoot(core.ManagedWorktreeTargetLocal{}, "/project", executor)
	requireErrorContains(t, err, "dubious ownership")

	// Git before 2.56, then later.
	for _, gone := range []string{"not a git repository: /unmounted", "gitfile does not point to a valid repository: /project/.git"} {
		executor.execute = func(*core.CommandSpec) (core.CommandOutput, error) {
			return core.CommandOutput{Status: 128, Stdout: []byte{}, Stderr: []byte("fatal: " + gone + "\n")}, nil
		}
		root, found, err := resolveGitRoot(core.ManagedWorktreeTargetLocal{}, "/project", executor)
		if err != nil || found {
			t.Errorf("%s: root = %q, %v, %v", gone, root, found, err)
		}
	}
}

// requireWorkspaceRefusal checks a refusal's kind, finality and whole
// sentence.
func requireWorkspaceRefusal(t *testing.T, err error, kind core.RefusalKind, final bool, want string) {
	t.Helper()
	r, ok := core.RefusalOf(err)
	if !ok {
		t.Fatalf("%v is not a refusal", err)
	}
	if r.Kind() != kind || r.IsFinal() != final || r.Error() != want {
		t.Fatalf("kind %v final %v: %q, want kind %v final %v: %q", r.Kind(), r.IsFinal(), r.Error(), kind, final, want)
	}
}

func TestRawToWorkspaceRefusals(t *testing.T) {
	for _, name := range []string{"subdirectory", "two repositories", "changed origin", "invalid identity", "missing source", "non-Git source", "damaged source"} {
		t.Run(name, func(t *testing.T) {
			repo, _, _ := CheckoutWithNetworkRemote(t)
			project, err := mjimport.Snapshot(&core.ProjectBundle{PrimaryRepo: "project", Repositories: []core.ProjectRepository{{ID: "project", Local: &repo, Destination: "project"}}}, core.ProcessExecutor{}, false)
			requireNoError(t, err)
			session := RawSessionOn("local-bare", repo)
			kind := core.RefusalKindUnusable
			final := true
			var want string
			switch name {
			case "subdirectory":
				sub := filepath.Join(repo, "sub")
				requireNoError(t, os.Mkdir(sub, 0755))
				session.ProjectDirectory = &sub
				want = "This session opens a subdirectory of its checkout, and only a whole checkout can move into an isolated workspace. Choose a local bare target."
			case "two repositories":
				other := CommittedRepository(t)
				project.Bundle.Repositories = append(project.Bundle.Repositories, core.ProjectRepository{ID: "other", Local: &other, Destination: "other"})
				want = "This session's project bundle has more than one repository, and only a single-repository bundle can move into an isolated workspace. Choose a local bare target."
			case "invalid identity":
				store.TestGit(repo, []string{"remote", "set-url", "origin", "git@file:private.git"})
				final = false
				want = "The Git remote cannot identify this project. Check `git remote -v` and set a valid network fetch URL."
			case "changed origin":
				store.TestGit(repo, []string{"remote", "set-url", "origin", "https://different.example.test/project.git"})
				kind = core.RefusalKindPrecondition
				final = false
				want = `Repository "project" now resolves to a different Git repository than the one this session started with. Restore its original Git remote or bundle source, or choose a local bare target.`
			default:
				session = ManagedRawSession(core.ManagedWorktreeTargetLocal{})
				session.ManagedWorktree.SourceRepository = repo
				git := filepath.Join(repo, ".git")
				if name == "missing source" {
					requireNoError(t, os.RemoveAll(repo))
				} else {
					requireNoError(t, os.RemoveAll(git))
					if name == "damaged source" {
						requireNoError(t, os.Mkdir(git, 0755))
					}
				}
				// Restoring the repository makes the same request work, and
				// the sentence names no host path.
				kind = core.RefusalKindPrecondition
				final = false
				want = "The repository this session's managed checkout was created from is missing or is no longer a Git repository. Restore it"
			}
			_, err = planRawToWorkspaceWithCheckout(session.RecordCheckout(), &project, false, core.ProcessExecutor{})
			if name == "damaged source" {
				if _, ok := core.RefusalOf(err); ok || err == nil {
					t.Fatalf("expected internal error, got %v", err)
				}
				return
			}
			requireWorkspaceRefusal(t, err, kind, final, want)
		})
	}
}

func acceptedRawSession(t *testing.T, path string) core.SessionRecord {
	t.Helper()
	project, err := mjimport.Snapshot(&core.ProjectBundle{PrimaryRepo: "project", Repositories: []core.ProjectRepository{{ID: "project", Local: &path, Destination: "project"}}}, core.ProcessExecutor{}, false)
	if err != nil {
		t.Fatal(err)
	}
	return core.SessionRecord{Project: &project, ProjectDirectory: &path}
}

func TestRawConversionRefusesRemovedCheckout(t *testing.T) {
	for _, part := range []string{"directory", ".git", "damaged"} {
		t.Run(part, func(t *testing.T) {
			path, _, _ := CheckoutWithNetworkRemote(t)
			accepted := acceptedRawSession(t, path)
			// An older record has no accepted project and reads its bundle
			// from configuration.
			older := core.SessionRecord{BundleID: "bundle", ProjectDirectory: &path}
			config := core.Config{Bundles: map[string]core.ProjectBundle{"bundle": accepted.Project.Bundle}}
			removed := path
			if part != "directory" {
				removed = filepath.Join(path, ".git")
			}
			if err := os.RemoveAll(removed); err != nil {
				t.Fatal(err)
			}
			if part == "damaged" {
				requireNoError(t, os.Mkdir(removed, 0700))
			}
			cases := map[string]struct {
				session  *core.SessionRecord
				checkout func(*core.SessionRecord) core.Checkout
			}{
				"attached": {&accepted, func(s *core.SessionRecord) core.Checkout { return s.RecordCheckout() }},
				"borrowed": {&accepted, func(s *core.SessionRecord) core.Checkout {
					return core.CheckoutBorrowed{OwnerRecord: s, Checkout: s.RecordCheckout()}
				}},
				"older attached": {&older, func(s *core.SessionRecord) core.Checkout { return s.RecordCheckout() }},
			}
			for name, c := range cases {
				t.Run(name, func(t *testing.T) {
					_, err := planRawToWorkspaceForSession(c.session, c.checkout(c.session), &config, core.ProcessExecutor{})
					refusal, ok := core.RefusalOf(err)
					if part == "damaged" {
						if err == nil || ok {
							t.Fatalf("want internal error for damaged .git, got %v", err)
						}
						return
					}
					if !ok || refusal.IsFinal() || strings.Contains(refusal.Message(), path) {
						t.Fatalf("want retryable refusal without checkout path, got %v", err)
					}
					if fr := refusal.Words().In(l10n.For("fr")); fr == "" || fr == refusal.Message() || strings.Contains(fr, path) {
						t.Errorf("unexpected French refusal %q", fr)
					}
				})
			}
		})
	}
}

func TestLaunchSnapshotAndRawConversionOmitRemoteCredentials(t *testing.T) {
	path, _, _ := CheckoutWithNetworkRemote(t)
	const origin = "https://example-user:password@example.test/repo.git"
	store.TestGit(path, []string{"remote", "set-url", "origin", origin})
	session := acceptedRawSession(t, path)
	project, err := mjimport.Snapshot(&session.Project.Bundle, core.ProcessExecutor{}, true)
	requireNoError(t, err)
	session.Project = &project
	conversion, err := planRawHistoryOnlyMirror(&session, &core.Config{}, core.ProcessExecutor{})
	requireNoError(t, err)
	source := conversion.source.Network
	if source.FetchURL != "https://example.test/repo.git" || !slices.Equal(source.PushURLs, []string{source.FetchURL}) {
		t.Fatalf("unexpected redacted source %+v", source)
	}
	if !slices.Equal(project.NetworkSources["project"].PushURLs, []string{source.FetchURL}) {
		t.Fatal("snapshot retained credentials in recorded push URLs")
	}
}

// A configured GitHub source replaces the archived origin it names, so its
// credentials are dropped as well.
func TestRawConversionRedactsTheConfiguredSourceItSelects(t *testing.T) {
	const configured = "ssh://git:secret@github.com/owner/repo.git"
	repository := core.ProjectRepository{ID: "project", Github: new(configured), Destination: "project"}
	identity := core.RepositoryIdentityFromRemote(configured)
	session := core.SessionRecord{Project: &core.ProjectBundleSnapshot{
		Identities:     map[string]core.RepositoryIdentity{"project": identity},
		Bundle:         core.ProjectBundle{PrimaryRepo: "project", Repositories: []core.ProjectRepository{repository}},
		NetworkSources: map[string]core.NetworkGitSource{},
	}}
	metadata := core.RepositoryMetadata{ID: "project", Origin: "ssh://git@github.com/owner/repo.git", ReviewRefsMetadataOnly: true}
	conversion, err := planRawToWorkspaceFromMetadata(&session, &metadata, &core.Config{}, core.ProcessExecutor{})
	requireNoError(t, err)
	want := "ssh://git@github.com/owner/repo.git"
	if source := conversion.source.Network; source.FetchURL != want || !slices.Equal(source.PushURLs, []string{want}) {
		t.Fatalf("unexpected planned source %+v", source)
	}
}

// A live conversion takes its source from the checkout's remote or from a
// configured GitHub source, and the new workspace's remote and its accepted
// project record that source, so its credentials are dropped as well. An SSH
// user name is a login, not a credential, and stays.
func TestLiveRawConversionRedactsTheSourceItSelects(t *testing.T) {
	requireSource := func(t *testing.T, session *core.SessionRecord, conversion *rawToWorkspaceConversion, fetch string, push string) {
		t.Helper()
		requireNoError(t, applyRawToWorkspace(session, conversion))
		for _, source := range []core.NetworkGitSource{conversion.source.Network, session.Project.NetworkSources["project"]} {
			if source.FetchURL != fetch || !slices.Equal(source.PushURLs, []string{push}) {
				t.Fatalf("source %+v, want fetch %s and push %s", source, fetch, push)
			}
		}
	}
	for _, c := range []struct {
		name, fetch, push, wantFetch, wantPush string
	}{
		{"https userinfo", "https://example-user:secret@example.test/repo.git", "ssh://pusher:secret@example.test/repo.git", "https://example.test/repo.git", "ssh://pusher@example.test/repo.git"},
		{"ssh password", "ssh://git:secret@example.test/repo.git", "https://token@example.test/repo.git", "ssh://git@example.test/repo.git", "https://example.test/repo.git"},
		{"ssh login", "ssh://git@example.test/repo.git", "git@example.test:repo.git", "ssh://git@example.test/repo.git", "git@example.test:repo.git"},
	} {
		t.Run("checkout remote "+c.name, func(t *testing.T) {
			path, _, _ := CheckoutWithNetworkRemote(t)
			store.TestGit(path, []string{"remote", "set-url", "origin", c.fetch})
			store.TestGit(path, []string{"remote", "set-url", "--push", "origin", c.push})
			session := acceptedRawSession(t, path)
			conversion, err := planRawToWorkspaceForSession(&session, session.RecordCheckout(), &core.Config{}, core.ProcessExecutor{})
			requireNoError(t, err)
			requireSource(t, &session, &conversion, c.wantFetch, c.wantPush)
		})
	}
	t.Run("configured GitHub source", func(t *testing.T) {
		path, _, _ := CheckoutWithNetworkRemote(t)
		const configured = "ssh://git:secret@github.com/owner/repo.git"
		repository := core.ProjectRepository{ID: "project", Github: new(configured), Destination: "project"}
		session := core.SessionRecord{ProjectDirectory: &path, Project: &core.ProjectBundleSnapshot{
			Identities:     map[string]core.RepositoryIdentity{"project": core.RepositoryIdentityFromRemote(configured)},
			Bundle:         core.ProjectBundle{PrimaryRepo: "project", Repositories: []core.ProjectRepository{repository}},
			NetworkSources: map[string]core.NetworkGitSource{},
		}}
		conversion, err := planRawToWorkspaceForSession(&session, session.RecordCheckout(), &core.Config{}, core.ProcessExecutor{})
		requireNoError(t, err)
		const want = "ssh://git@github.com/owner/repo.git"
		requireSource(t, &session, &conversion, want, want)
	})
}

// The planners that read recorded data also run after a confirmed host loss,
// when neither the original target nor a local bare target can take the
// checkout, so their refusals name no target.
func TestRawConversionRefusalsFromRecordedDataNameNoTarget(t *testing.T) {
	bundle := core.ProjectBundle{PrimaryRepo: "a", Repositories: []core.ProjectRepository{{ID: "a"}, {ID: "b"}}}
	cfg := core.Config{Bundles: map[string]core.ProjectBundle{"bundle": bundle}}
	legacy := core.SessionRecord{BundleID: "bundle"}
	session := core.SessionRecord{Project: &core.ProjectBundleSnapshot{Bundle: bundle}}
	metadata := core.RepositoryMetadata{ID: "a", Origin: FixtureFetchURL, ReviewRefsMetadataOnly: true}
	executor := core.ProcessExecutor{}
	requireRawRefusal := func(t *testing.T, err error) {
		t.Helper()
		refusal, ok := core.RefusalOf(err)
		if !ok || !refusal.IsFinal() || strings.Contains(refusal.Message(), "bare target") || strings.Contains(refusal.Message(), "original target") {
			t.Fatalf("want final refusal without target advice, got %v", err)
		}
	}
	for name, origin := range map[string]string{"originless": "", "local origin": "/srv/project.git"} {
		t.Run(name, func(t *testing.T) {
			recorded := core.RepositoryMetadata{ID: "a", Origin: origin, ReviewRefsMetadataOnly: true}
			_, err := planRawToWorkspaceFromMetadata(&session, &recorded, &cfg, executor)
			requireRawRefusal(t, err)
		})
	}
	t.Run("invalid archived identity", func(t *testing.T) {
		recorded := core.RepositoryMetadata{ID: "a", Origin: "git@file:private.git", ReviewRefsMetadataOnly: true}
		_, err := planRawToWorkspaceFromMetadata(&legacy, &recorded, &core.Config{}, executor)
		requireRawRefusal(t, err)
	})
	t.Run("config", func(t *testing.T) {
		_, err := planRawToWorkspaceFromMetadata(&legacy, &metadata, &cfg, executor)
		requireRawRefusal(t, err)
	})
	t.Run("snapshot", func(t *testing.T) {
		_, err := planRawToWorkspaceFromMetadata(&session, &metadata, &cfg, executor)
		requireRawRefusal(t, err)
	})
	t.Run("mirror", func(t *testing.T) {
		_, err := planRawHistoryOnlyMirror(&session, &cfg, executor)
		requireRawRefusal(t, err)
	})
}
