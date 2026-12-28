// Port of the `#[cfg(test)]` modules of
// mj-controller/src/controller/network_git.rs.

package controller

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// bundleFromManifest is `bundle_from_manifest`, which Rust compiles for tests
// only (and which the resume tests call).
func bundleFromManifest(manifest *core.ArchiveManifest) (core.ProjectBundleSpec, error) {
	return bundleFromManifestForSession(manifest, nil, nil)
}

// networkGitLocalBare is `TargetLocator::LocalBare { worker_root }`.
func networkGitLocalBare(workerRoot string) *core.TargetsTargetLocator {
	return &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: workerRoot}
}

// fixtureTransport is `FixtureTransport`. Substitute transport only:
// production clone/init/push Git arguments operate on real repositories
// without depending on an external server.
func fixtureTransport(fetch string, push string) *ctlTestExecutor {
	return &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		rewritten := *command
		if rewritten.Program != "git" && rewritten.Program != "sh" {
			return core.CommandOutput{}, errors.New("fixture executes Git and its step scripts")
		}
		// Environment configuration reaches Git inside the configuration
		// batch too; transport rewrites have one owner for both surfaces.
		env := maps.Clone(rewritten.Env)
		if env == nil {
			env = map[string]string{}
		}
		env["GIT_CONFIG_COUNT"] = "2"
		for index, rewrite := range [][2]string{
			{fetch, "https://fetch.example.test/repo.git"},
			{push, "https://push.example.test/repo.git"},
		} {
			env[fmt.Sprintf("GIT_CONFIG_KEY_%d", index)] = "url." + rewrite[0] + ".insteadOf"
			env[fmt.Sprintf("GIT_CONFIG_VALUE_%d", index)] = rewrite[1]
		}
		rewritten.Env = env
		return core.ProcessExecutor{}.Execute(&rewritten)
	}}
}

// networkGitChecked is the test module's `checked`: git -C directory, status
// 0 required, trimmed standard output.
func networkGitChecked(t *testing.T, executor core.CommandExecutor, directory string, arguments ...string) string {
	t.Helper()
	command := core.NewCommandSpec("git", append([]string{"-C", directory}, arguments...))
	output, err := executor.Execute(&command)
	if err != nil {
		t.Fatalf("git %v: %v", arguments, err)
	}
	if output.Status != 0 {
		t.Fatalf("%s", core.LossyUTF8(output.Stderr))
	}
	return strings.TrimSpace(string(output.Stdout))
}

func TestHistoryCutoffRejectsRemoteWhitespaceBeforeRemovingOrigin(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "session1")
	executor := core.ProcessExecutor{}
	networkGitChecked(t, executor, filepath.Dir(dir), "init", "-q", dir)
	networkGitChecked(t, executor, dir, "remote", "add", "origin", "origin.git")
	networkGitChecked(t, executor, dir, "remote", "add", "origin\u00a0", "other.git")

	_, checked, _ := networkGitRunners(executor, networkGitLocalBare(dir), "session1", dir, core.SshTrafficClassControl, "verify workspace history cutoff")
	if err := configureWorkspaceWithoutOrigin(checked, nil, "HEAD"); err == nil {
		t.Fatal("expected refusal for remote with trailing whitespace")
	}
	if got, err := checked([]string{"remote", "get-url", "origin"}); err != nil || got != "origin.git" {
		t.Fatalf("expected unchanged origin, got %q, %v", got, err)
	}
}

func TestResumeCloneUsesArchivedDestinationsAndRejectsLegacyProvenance(t *testing.T) {
	root := t.TempDir()
	sessionID := "11111111-1111-4111-8111-111111111111"
	session := store.CheckpointTestSession(sessionID)
	metadata := WriteNetworkCheckpointArchive(root, sessionID, 0)
	session.Checkpoint = &metadata
	config := core.DefaultConfig()
	bundle, err := checkpointBundle(&session, &config)
	if err != nil {
		t.Fatal(err)
	}
	if bundle.Primary != "project" {
		t.Fatalf("primary = %q", bundle.Primary)
	}
	if url := bundle.Repositories[0].URL; url == nil || *url != "https://fetch.example.test/project.git" {
		t.Fatalf("url = %v", url)
	}
	if !slices.Equal(bundle.Repositories[0].PushURLs, []string{"https://push.example.test/project.git"}) {
		t.Fatalf("push urls = %v", bundle.Repositories[0].PushURLs)
	}
	archive, err := checkpoint.VerifyArchiveStreaming(session.Checkpoint.ArchivePath)
	if err != nil {
		t.Fatal(err)
	}
	archive.Manifest.Repositories[0].Metadata.RemoteWorkspace = false
	archive.Manifest.Repositories[0].Metadata.Origin = "mj-local:project"
	_, err = bundleFromManifest(&archive.Manifest)
	if err == nil || !strings.Contains(err.Error(), "legacy") {
		t.Fatalf("legacy provenance error = %v", err)
	}
	if info, err := os.Stat(session.Checkpoint.ArchivePath); err != nil || !info.Mode().IsRegular() {
		t.Fatalf("the archive was not kept: %v", err)
	}
}

type exactFixture struct {
	host      string
	root      string
	directory string
	backend   *core.TargetsTargetLocator
	selection core.ExactCheckout
	later     string
}

const exactSession = "11111111-1111-4111-8111-111111111111"

func newExactFixture(t *testing.T) *exactFixture {
	t.Helper()
	host := CommittedRepository(t)
	commit := store.TestGit(host, []string{"rev-parse", "HEAD"})
	if err := os.WriteFile(filepath.Join(host, "nested", "file.txt"), []byte("later\n"), 0o666); err != nil {
		t.Fatal(err)
	}
	store.TestGit(host, []string{"commit", "-am", "later"})
	later := store.TestGit(host, []string{"rev-parse", "HEAD"})
	root := t.TempDir()
	directory := filepath.Join(root, exactSession)
	store.TestGit(root, []string{"clone", host, directory})
	branch := "town/run-123"
	return &exactFixture{
		host:      host,
		root:      root,
		directory: directory,
		backend:   networkGitLocalBare(directory),
		selection: core.ExactCheckout{
			RepositoryID:   "project",
			Commit:         commit,
			Branch:         &branch,
			NoLaterHistory: false,
		},
		later: later,
	}
}

func (f *exactFixture) prepare(executor core.CommandExecutor) error {
	return initializeWorkspace(executor, f.backend, exactSession, f.directory, nil, nil, &f.selection)
}

func TestExactCheckoutStartsAtAOnANewPrivateBranchWhileOriginIsAtB(t *testing.T) {
	skipLocalBareOnWindows(t)
	fixture := newExactFixture(t)
	sourceRefs := store.TestGit(fixture.host, []string{"show-ref"})
	if err := fixture.prepare(core.ProcessExecutor{}); err != nil {
		t.Fatal(err)
	}
	if got := store.TestGit(fixture.directory, []string{"rev-parse", "HEAD"}); got != fixture.selection.Commit {
		t.Fatalf("HEAD = %s", got)
	}
	if got := store.TestGit(fixture.directory, []string{"branch", "--show-current"}); got != "town/run-123" {
		t.Fatalf("branch = %s", got)
	}
	if got := store.TestGit(fixture.directory, []string{"rev-parse", "origin/master"}); got != fixture.later {
		t.Fatalf("origin/master = %s", got)
	}
	if got := store.TestGit(fixture.directory, []string{"config", "mj.baseCommit"}); got != fixture.selection.Commit {
		t.Fatalf("mj.baseCommit = %s", got)
	}
	if status := store.TestGit(fixture.directory, []string{"status", "--porcelain"}); status != "" {
		t.Fatalf("status = %q", status)
	}
	if got := store.TestGit(fixture.host, []string{"show-ref"}); got != sourceRefs {
		t.Fatalf("host refs changed: %s", got)
	}
	if err := fixture.prepare(core.ProcessExecutor{}); err != nil {
		t.Fatal(err)
	}
}

func TestExactCheckoutFetchesANewExactObjectAndCanLeaveHeadDetached(t *testing.T) {
	skipLocalBareOnWindows(t)
	fixture := newExactFixture(t)
	store.TestGit(fixture.host, []string{"commit", "--allow-empty", "-m", "after clone"})
	fixture.selection.Commit = store.TestGit(fixture.host, []string{"rev-parse", "HEAD"})
	fixture.selection.Branch = nil
	if err := fixture.prepare(core.ProcessExecutor{}); err != nil {
		t.Fatal(err)
	}
	if got := store.TestGit(fixture.directory, []string{"rev-parse", "HEAD"}); got != fixture.selection.Commit {
		t.Fatalf("HEAD = %s", got)
	}
	if got := store.TestGit(fixture.directory, []string{"branch", "--show-current"}); got != "" {
		t.Fatalf("branch = %q", got)
	}
	if got := store.TestGit(fixture.directory, []string{"rev-parse", "origin/master"}); got != fixture.later {
		t.Fatalf("origin/master = %s", got)
	}
}

func TestExactCheckoutRefusesUnavailableInvalidAndOccupiedSelectionsWithoutMovingHead(t *testing.T) {
	for _, name := range []string{"unknown", "invalid_branch", "occupied", "dirty", "tag"} {
		fixture := newExactFixture(t)
		switch name {
		case "unknown":
			fixture.selection.Commit = strings.Repeat("f", 40)
		case "invalid_branch":
			branch := "bad..branch"
			fixture.selection.Branch = &branch
		case "occupied":
			store.TestGit(fixture.directory, []string{"branch", "town/run-123", fixture.selection.Commit})
		case "dirty":
			if err := os.WriteFile(filepath.Join(fixture.directory, "untracked"), []byte("keep me"), 0o666); err != nil {
				t.Fatal(err)
			}
		case "tag":
			store.TestGit(fixture.directory, []string{
				"-c", "user.name=Test",
				"-c", "user.email=test@example.test",
				"tag", "-a", "test-tag", "-m", "tag",
			})
			fixture.selection.Commit = store.TestGit(fixture.directory, []string{"rev-parse", "test-tag"})
		default:
			panic("unreachable")
		}
		if err := fixture.prepare(core.ProcessExecutor{}); err == nil {
			t.Fatalf("%s: the selection was accepted", name)
		}
		if got := store.TestGit(fixture.directory, []string{"rev-parse", "HEAD"}); got != fixture.later {
			t.Fatalf("%s: HEAD = %s, want %s", name, got, fixture.later)
		}
	}
}

// interruptAfterSwitch is `InterruptAfterSwitch`.
func interruptAfterSwitch() *ctlTestExecutor {
	return &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		output, err := core.ProcessExecutor{}.Execute(command)
		if err != nil {
			return core.CommandOutput{}, err
		}
		if slices.Contains(command.Args, "switch") {
			return core.CommandOutput{}, errors.New("preparation interrupted after switch")
		}
		return output, nil
	}}
}

func TestExactCheckoutRetriesInterruptionButRefusesSubsequentBranchMovementOrDirtyWork(t *testing.T) {
	skipLocalBareOnWindows(t)
	for _, change := range []string{"none", "commit", "dirty", "selection"} {
		fixture := newExactFixture(t)
		err := fixture.prepare(interruptAfterSwitch())
		if err == nil || !strings.Contains(err.Error(), "interrupted") {
			t.Fatalf("%s: the interruption was lost: %v", change, err)
		}
		switch change {
		case "commit":
			store.TestGit(fixture.directory, []string{
				"-c", "user.name=Test",
				"-c", "user.email=test@example.test",
				"commit", "--allow-empty", "-m", "new work",
			})
		case "dirty":
			if err := os.WriteFile(filepath.Join(fixture.directory, "work"), []byte("retain"), 0o666); err != nil {
				t.Fatal(err)
			}
		case "selection":
			fixture.selection.Commit = fixture.later
		}
		head := store.TestGit(fixture.directory, []string{"rev-parse", "HEAD"})
		if ok := fixture.prepare(core.ProcessExecutor{}) == nil; ok != (change == "none") {
			t.Fatalf("%s: retry succeeded = %v", change, ok)
		}
		if got := store.TestGit(fixture.directory, []string{"rev-parse", "HEAD"}); got != head {
			t.Fatalf("%s: HEAD moved from %s to %s", change, head, got)
		}
	}
}

func TestCompletedExactCheckoutDoesNotResetAMovedPrivateBranch(t *testing.T) {
	skipLocalBareOnWindows(t)
	fixture := newExactFixture(t)
	if err := fixture.prepare(core.ProcessExecutor{}); err != nil {
		t.Fatal(err)
	}
	store.TestGit(fixture.directory, []string{
		"-c", "user.name=Test",
		"-c", "user.email=test@example.test",
		"commit", "--allow-empty", "-m", "new work",
	})
	head := store.TestGit(fixture.directory, []string{"rev-parse", "HEAD"})
	if err := fixture.prepare(core.ProcessExecutor{}); err == nil {
		t.Fatal("a moved private branch was reset")
	}
	if got := store.TestGit(fixture.directory, []string{"rev-parse", "HEAD"}); got != head {
		t.Fatalf("HEAD moved from %s to %s", head, got)
	}
}

func TestExactCheckoutAndItsBaseApplyOnlyToTheCheckedOutRepository(t *testing.T) {
	skipLocalBareOnWindows(t)
	fixture := newExactFixture(t)
	other := CommittedRepository(t)
	otherCommit := store.TestGit(other, []string{"rev-parse", "HEAD"})
	workspace := filepath.Join(t.TempDir(), exactSession)
	if err := os.Mkdir(workspace, 0o777); err != nil {
		t.Fatal(err)
	}
	for _, clone := range [][2]string{{fixture.host, "project"}, {other, "other"}} {
		store.TestGit(workspace, []string{"clone", clone[0], clone[1]})
	}
	bundle := store.LocalBundle(fixture.host)
	secondary := bundle.Repositories[0]
	secondary.ID = "other"
	secondary.Destination = "other"
	secondary.Local = &other
	bundle.Repositories = append(bundle.Repositories, secondary)
	config := ResumeCompatibilityConfig()
	config.Bundles["project"] = bundle
	session := store.CheckpointTestSession(exactSession)
	selection := fixture.selection
	session.Checkout = &selection
	// A base the other repository does not hold: applying it there would fail.
	session.LaunchBase = &fixture.later
	state := core.NewStateState()
	state.EnvironmentOwners.Insert(exactSession, exactSession)
	state.Sessions.Insert(exactSession, session)
	controller := Controller{Config: config, State: state}
	if err := controller.initializeNetworkWorkspaces(context.Background(), exactSession, networkGitLocalBare(workspace), core.ProcessExecutor{}); err != nil {
		t.Fatal(err)
	}
	if got := store.TestGit(filepath.Join(workspace, "project"), []string{"rev-parse", "HEAD"}); got != fixture.selection.Commit {
		t.Fatalf("project HEAD = %s", got)
	}
	if got := store.TestGit(filepath.Join(workspace, "other"), []string{"rev-parse", "HEAD"}); got != otherCommit {
		t.Fatalf("other HEAD = %s", got)
	}
	if got := store.TestGit(filepath.Join(workspace, "other"), []string{"branch", "--show-current"}); got != "master" {
		t.Fatalf("other branch = %s", got)
	}
	if got := store.TestGit(filepath.Join(workspace, "project"), []string{"config", "mj.baseCommit"}); got != fixture.later {
		t.Fatalf("project base = %s", got)
	}
	if got := store.TestGit(filepath.Join(workspace, "other"), []string{"config", "mj.baseCommit"}); got != otherCommit {
		t.Fatalf("other base = %s", got)
	}
}

// countingExecutor is `CountingExecutor`: it delegates to real processes
// while counting commands and, when a latch is set, holding each command
// until two have started together.
type countingExecutor struct {
	mu         sync.Mutex
	commands   [][]string
	started    int
	ready      chan struct{}
	overlapped atomic.Bool
}

func newCountingExecutor(latch bool) *countingExecutor {
	counting := &countingExecutor{}
	if latch {
		counting.ready = make(chan struct{})
	}
	return counting
}

func (c *countingExecutor) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.commands)
}

func (c *countingExecutor) executor() *ctlTestExecutor {
	return &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		c.mu.Lock()
		c.commands = append(c.commands, append([]string{command.Program}, command.Args...))
		if c.ready != nil {
			c.started++
			if c.started == 2 {
				close(c.ready)
			}
		}
		c.mu.Unlock()
		if c.ready != nil {
			// Two commands that are ever in flight together prove overlap; a
			// serial caller times out here and is reported by the test.
			select {
			case <-c.ready:
				c.overlapped.Store(true)
			case <-time.After(20 * time.Second):
			}
		}
		return core.ProcessExecutor{}.Execute(command)
	}}
}

func TestAFreshWorkspaceTakesTwoCommandsAndARetryOne(t *testing.T) {
	skipLocalBareOnWindows(t)
	host := CommittedRepository(t)
	root := t.TempDir()
	sessionID := "11111111-1111-4111-8111-111111111111"
	destination := filepath.Join(root, sessionID)
	store.TestGit(root, []string{"clone", host, destination})
	backend := networkGitLocalBare(destination)
	counting := newCountingExecutor(false)
	executor := counting.executor()
	initialize := func(base *string, branch *string) error {
		return initializeWorkspace(executor, backend, sessionID, destination, base, branch, nil)
	}
	if err := initialize(nil, nil); err != nil {
		t.Fatal(err)
	}
	// One probe command and one write command.
	if got := counting.count(); got != 2 {
		t.Fatalf("commands = %d, want 2", got)
	}
	if got := store.TestGit(destination, []string{"config", "mj.remoteWorkspace"}); got != "true" {
		t.Fatalf("marker = %s", got)
	}
	// A completed marker ends the probe script before it asks anything else.
	if err := initialize(nil, nil); err != nil {
		t.Fatal(err)
	}
	if got := counting.count(); got != 3 {
		t.Fatalf("commands = %d, want 3", got)
	}

	// Each refusal keeps its diagnostic. Values reach the script as
	// arguments, so shell syntax in them is only text.
	type refusal struct {
		clone    string
		id       string
		base     *string
		branch   *string
		expected string
	}
	refused := func(mark string, base *string, branch *string, expected string) refusal {
		clone := filepath.Join(root, mark+"-22222222-2222-4222-8222-222222222222")
		store.TestGit(root, []string{"clone", host, clone})
		return refusal{clone: clone, id: filepath.Base(clone), base: base, branch: branch, expected: expected}
	}
	injected := filepath.Join(root, "injected")
	hostile := fmt.Sprintf("x'; touch '%s'; '", injected)
	badBranch := "bad..branch"
	emptyBranch := ""
	cases := []refusal{
		refused("base", &hostile, nil, "is not in the clone"),
		refused("branch", nil, &badBranch, "check-ref-format failed"),
		refused("empty", nil, &emptyBranch, "check-ref-format failed"),
		refused("unset-head", nil, nil, "no usable default branch"),
		refused("marker", nil, nil, "invalid network workspace marker"),
	}
	for _, c := range cases {
		if strings.Contains(c.expected, "no usable default branch") {
			store.TestGit(c.clone, []string{"remote", "set-head", "origin", "-d"})
		}
		if strings.Contains(c.expected, "workspace marker") {
			store.TestGit(c.clone, []string{"config", "mj.remoteWorkspace", "nope"})
		}
		before := store.TestGit(c.clone, []string{"rev-parse", "HEAD"})
		err := initializeWorkspace(core.ProcessExecutor{}, networkGitLocalBare(c.clone), c.id, c.clone, c.base, c.branch, nil)
		if err == nil || !strings.Contains(err.Error(), c.expected) {
			t.Fatalf("%s: %v", c.expected, err)
		}
		if got := store.TestGit(c.clone, []string{"rev-parse", "HEAD"}); got != before {
			t.Fatalf("%s: HEAD moved", c.expected)
		}
	}
	if _, err := os.Stat(injected); err == nil {
		t.Fatal("a base reached the shell as code")
	}

	// A directory that is not a repository cannot answer the marker probe.
	missing := filepath.Join(root, "33333333-3333-4333-8333-333333333333")
	err := initializeWorkspace(core.ProcessExecutor{}, networkGitLocalBare(missing), "33333333-3333-4333-8333-333333333333", missing, nil, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "could not inspect network workspace marker") {
		t.Fatalf("a missing directory answered the marker probe: %v", err)
	}
}

// Hard-won: a914e4356d84083ebdb5da4fc7b02804: one dropped podman exec
// attach (status 125, write /dev/stdout: unexpected EOF) failed a whole
// launch after provisioning had succeeded. The probe only reads and the
// step script only switches and writes Git config, so both run again
// when the transport dies under them.
func TestWorkspaceInitRetriesATransientTransportFailure(t *testing.T) {
	skipLocalBareOnWindows(t)
	bound := workspaceInitRetryBound
	workspaceInitRetryBound = 30 * time.Millisecond
	delay := time.Millisecond
	core.SetSSHRetryBackoffForTest(&delay)
	t.Cleanup(func() {
		workspaceInitRetryBound = bound
		core.SetSSHRetryBackoffForTest(nil)
	})
	host := CommittedRepository(t)
	root := t.TempDir()
	freshClone := func(name string) string {
		destination := filepath.Join(root, name)
		store.TestGit(root, []string{"clone", host, destination})
		return destination
	}
	transportDead := core.CommandOutput{
		Status: 125,
		Stderr: []byte("Error: write /dev/stdout: unexpected EOF\n"),
	}
	// flaky answers the first failures of commands carrying marker with
	// output, and runs everything else for real.
	flaky := func(marker string, failures int, output core.CommandOutput) (*ctlTestExecutor, *int) {
		attempts := new(int)
		return &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
			if slices.Contains(command.Args, marker) {
				*attempts++
				if *attempts <= failures {
					return output, nil
				}
			}
			return core.ProcessExecutor{}.Execute(command)
		}}, attempts
	}
	assertMarker := func(destination string) {
		t.Helper()
		if got := store.TestGit(destination, []string{"config", "mj.remoteWorkspace"}); got != "true" {
			t.Fatalf("marker = %s", got)
		}
	}

	// The probe's transport dies once; the retry reads the answers and
	// the write command completes the initialization.
	probeClone := freshClone("11111111-1111-4111-8111-111111111111")
	probeExecutor, probes := flaky("mj-init-workspace", 1, transportDead)
	if err := initializeWorkspace(probeExecutor, networkGitLocalBare(probeClone), filepath.Base(probeClone), probeClone, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if *probes != 2 {
		t.Fatalf("probe attempts = %d, want 2", *probes)
	}
	assertMarker(probeClone)

	// The write command's transport dies once; the retry runs the whole
	// step script again.
	stepsClone := freshClone("22222222-2222-4222-8222-222222222222")
	stepsExecutor, steps := flaky("mj-steps", 1, transportDead)
	if err := initializeWorkspace(stepsExecutor, networkGitLocalBare(stepsClone), filepath.Base(stepsClone), stepsClone, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if *steps != 2 {
		t.Fatalf("step attempts = %d, want 2", *steps)
	}
	assertMarker(stepsClone)

	// A transport that stays dead fails with the last output once the
	// bound elapses, instead of retrying forever or reporting success.
	deadClone := freshClone("33333333-3333-4333-8333-333333333333")
	deadExecutor, deadProbes := flaky("mj-init-workspace", 1<<30, transportDead)
	err := initializeWorkspace(deadExecutor, networkGitLocalBare(deadClone), filepath.Base(deadClone), deadClone, nil, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "failed with status 125") {
		t.Fatalf("persistent transport failure: %v", err)
	}
	if *deadProbes < 2 {
		t.Fatalf("probe attempts = %d, want a retry before giving up", *deadProbes)
	}
	if out, err := exec.Command("git", "-C", deadClone, "config", "--local", "--get", "mj.remoteWorkspace").Output(); err == nil {
		t.Fatalf("marker = %q after a failed initialization", out)
	}

	// A command failure is not a transport failure: it is not retried.
	gitClone := freshClone("44444444-4444-4444-8444-444444444444")
	gitFailure := core.CommandOutput{Status: 1, Stderr: []byte("fatal: not a git repository\n")}
	gitExecutor, gitSteps := flaky("mj-steps", 1<<30, gitFailure)
	err = initializeWorkspace(gitExecutor, networkGitLocalBare(gitClone), filepath.Base(gitClone), gitClone, nil, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "fatal: not a git repository") {
		t.Fatalf("git failure: %v", err)
	}
	if *gitSteps != 1 {
		t.Fatalf("step attempts = %d, want 1", *gitSteps)
	}
}

func TestRepositorySetupRetriesATransientCloneTransportFailure(t *testing.T) {
	skipLocalBareOnWindows(t)
	bound := workspaceInitRetryBound
	workspaceInitRetryBound = 30 * time.Millisecond
	delay := time.Millisecond
	core.SetSSHRetryBackoffForTest(&delay)
	t.Cleanup(func() {
		workspaceInitRetryBound = bound
		core.SetSSHRetryBackoffForTest(nil)
	})
	host := CommittedRepository(t)
	workspace := filepath.Join(t.TempDir(), exactSession)
	url := FixtureFetchURL
	bundle := core.ProjectBundleSpec{
		Primary: "project",
		Repositories: []core.RepositorySpec{{
			URL:         &url,
			Destination: "project",
		}},
	}
	plan, err := targets.ProvisionLocalBundlePlan(&bundle, workspace, nil)
	if err != nil {
		t.Fatal(err)
	}
	transport := fixtureTransport(host, host)
	transportDead := core.CommandOutput{
		Status: 125,
		Stderr: []byte("Cloning into '" + filepath.Join(workspace, "project") + "'...\nUpdating files: 95% (7314/7698)\nError: write /dev/stderr: unexpected EOF\n"),
	}
	var mu sync.Mutex
	cloneAttempts := 0
	resets := 0
	executor := &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		if command.Purpose == "clone project" {
			mu.Lock()
			cloneAttempts++
			attempt := cloneAttempts
			mu.Unlock()
			if attempt == 1 {
				destination := filepath.Join(workspace, "project")
				if err := os.MkdirAll(filepath.Join(destination, ".git"), 0o777); err != nil {
					return core.CommandOutput{}, err
				}
				if err := os.WriteFile(filepath.Join(destination, "partial"), []byte("partial"), 0o666); err != nil {
					return core.CommandOutput{}, err
				}
				return transportDead, nil
			}
		}
		if strings.Contains(command.Purpose, "remove partial clone") {
			mu.Lock()
			resets++
			mu.Unlock()
			return core.ProcessExecutor{}.Execute(command)
		}
		if command.Program == "git" || command.Program == "sh" {
			return transport.Execute(command)
		}
		return core.ProcessExecutor{}.Execute(command)
	}}
	if err := executeRepositorySetup(exactSession, &repositorySetup{plan: plan}, executor); err != nil {
		t.Fatal(err)
	}
	if cloneAttempts != 2 {
		t.Fatalf("clone attempts = %d, want 2", cloneAttempts)
	}
	if resets != 1 {
		t.Fatalf("reset attempts = %d, want 1", resets)
	}
	if content, err := os.ReadFile(filepath.Join(workspace, "project", "nested", "file.txt")); err != nil || string(content) != "base\n" {
		t.Fatalf("cloned file = %q, %v", content, err)
	}
	if _, err := os.Stat(filepath.Join(workspace, "project", "partial")); err == nil {
		t.Fatal("the partial clone survived the reset")
	}

	// A command failure that is not a transport failure is not retried.
	otherWorkspace := filepath.Join(t.TempDir(), exactSession)
	otherPlan, err := targets.ProvisionLocalBundlePlan(&bundle, otherWorkspace, nil)
	if err != nil {
		t.Fatal(err)
	}
	gitFailure := core.CommandOutput{Status: 1, Stderr: []byte("fatal: authentication failed\n")}
	gitAttempts := 0
	gitExecutor := &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		if command.Purpose == "clone project" {
			gitAttempts++
			return gitFailure, nil
		}
		if command.Program == "git" || command.Program == "sh" {
			return transport.Execute(command)
		}
		return core.ProcessExecutor{}.Execute(command)
	}}
	err = executeRepositorySetup(exactSession, &repositorySetup{plan: otherPlan}, gitExecutor)
	if err == nil || !strings.Contains(err.Error(), "fatal: authentication failed") {
		t.Fatalf("git failure: %v", err)
	}
	if gitAttempts != 1 {
		t.Fatalf("clone attempts = %d, want 1", gitAttempts)
	}
}

func TestCutoffCheckoutResetsTheRepositoryBeforeRetryingFetch(t *testing.T) {
	skipLocalBareOnWindows(t)
	bound := workspaceInitRetryBound
	workspaceInitRetryBound = 30 * time.Millisecond
	delay := time.Millisecond
	core.SetSSHRetryBackoffForTest(&delay)
	t.Cleanup(func() {
		workspaceInitRetryBound = bound
		core.SetSSHRetryBackoffForTest(nil)
	})
	fixture := newCutoffFixture(t)
	url := FixtureFetchURL
	bundle := core.ProjectBundleSpec{
		Primary: "project",
		Repositories: []core.RepositorySpec{{
			URL:           &url,
			Destination:   "project",
			HistoryCutoff: &core.HistoryCutoff{Head: fixture.head, Base: &fixture.base},
		}},
	}
	plan, err := targets.ProvisionLocalBundlePlan(&bundle, fixture.workspace, nil)
	if err != nil {
		t.Fatal(err)
	}
	transport := fixtureTransport(fixture.host, fixture.host)
	transportDead := core.CommandOutput{
		Status: 125,
		Stderr: []byte("Error: write /dev/stderr: unexpected EOF\n"),
	}
	fetchAttempts := 0
	initAttempts := 0
	executor := &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		switch {
		case strings.HasPrefix(command.Purpose, "initialize project without later history"):
			initAttempts++
		case strings.HasPrefix(command.Purpose, "fetch project history"):
			fetchAttempts++
			if fetchAttempts == 1 {
				return transportDead, nil
			}
		}
		if command.Program == "git" || command.Program == "sh" {
			return transport.Execute(command)
		}
		return core.ProcessExecutor{}.Execute(command)
	}}
	if err := executeSetupPlan(exactSession, &plan, executor); err != nil {
		t.Fatal(err)
	}
	if fetchAttempts != 2 {
		t.Fatalf("fetch attempts = %d, want 2", fetchAttempts)
	}
	if initAttempts != 2 {
		t.Fatalf("init attempts = %d, want the reset to reinitialize", initAttempts)
	}
	directory := filepath.Join(fixture.workspace, "project")
	if got := store.TestGit(directory, []string{"rev-parse", "HEAD"}); got != fixture.head {
		t.Fatalf("HEAD = %s, want %s", got, fixture.head)
	}
	if got := store.TestGit(directory, []string{"rev-parse", "refs/mj/base"}); got != fixture.base {
		t.Fatalf("base = %s, want %s", got, fixture.base)
	}
}

func TestTheRepositoriesOfABundleInitializeConcurrently(t *testing.T) {
	skipLocalBareOnWindows(t)
	first := CommittedRepository(t)
	second := CommittedRepository(t)
	workspace := filepath.Join(t.TempDir(), exactSession)
	if err := os.Mkdir(workspace, 0o777); err != nil {
		t.Fatal(err)
	}
	for _, clone := range [][2]string{{first, "project"}, {second, "other"}} {
		store.TestGit(workspace, []string{"clone", clone[0], clone[1]})
	}
	bundle := store.LocalBundle(first)
	secondary := bundle.Repositories[0]
	secondary.ID = "other"
	secondary.Destination = "other"
	secondary.Local = &second
	bundle.Repositories = append(bundle.Repositories, secondary)
	config := ResumeCompatibilityConfig()
	config.Bundles["project"] = bundle
	session := store.CheckpointTestSession(exactSession)
	session.LaunchBase = nil
	state := core.NewStateState()
	state.EnvironmentOwners.Insert(exactSession, exactSession)
	state.Sessions.Insert(exactSession, session)
	controller := Controller{Config: config, State: state}
	counting := newCountingExecutor(true)
	if err := controller.initializeNetworkWorkspaces(context.Background(), exactSession, networkGitLocalBare(workspace), counting.executor()); err != nil {
		t.Fatal(err)
	}
	if !counting.overlapped.Load() {
		t.Fatal("repositories were initialized one after another")
	}
	for _, name := range []string{"project", "other"} {
		if got := store.TestGit(filepath.Join(workspace, name), []string{"config", "mj.remoteWorkspace"}); got != "true" {
			t.Fatalf("%s marker = %s", name, got)
		}
	}
}

func TestALaunchBaseSetsDiffBaseWithoutMovingSelectedBranch(t *testing.T) {
	skipLocalBareOnWindows(t)
	host := CommittedRepository(t)
	initial := store.TestGit(host, []string{"rev-parse", "HEAD"})
	if err := os.WriteFile(filepath.Join(host, "nested", "file.txt"), []byte("later\n"), 0o666); err != nil {
		t.Fatal(err)
	}
	store.TestGit(host, []string{"commit", "-am", "later"})
	later := store.TestGit(host, []string{"rev-parse", "HEAD"})
	root := t.TempDir()

	// A local bare worker root must end with the session id it serves.
	cloneInto := func(sessionID string) string {
		destination := filepath.Join(root, sessionID)
		store.TestGit(root, []string{"clone", host, destination})
		return destination
	}

	// A commit SHA becomes the diff base without moving the branch.
	pinned := cloneInto("11111111-1111-4111-8111-111111111111")
	if err := initializeWorkspace(core.ProcessExecutor{}, networkGitLocalBare(pinned), "11111111-1111-4111-8111-111111111111", pinned, &initial, nil, nil); err != nil {
		t.Fatal(err)
	}
	if got := store.TestGit(pinned, []string{"rev-parse", "HEAD"}); got != later {
		t.Fatalf("pinned HEAD = %s", got)
	}
	if got := store.TestGit(pinned, []string{"config", "mj.baseCommit"}); got != initial {
		t.Fatalf("pinned base = %s", got)
	}
	if got := store.TestGit(pinned, []string{"branch", "--show-current"}); got != "master" {
		t.Fatalf("pinned branch = %s", got)
	}

	// A remote-tracking branch names the same thing the clone knows about.
	tracked := cloneInto("22222222-2222-4222-8222-222222222222")
	trackedBase := "origin/master"
	if err := initializeWorkspace(core.ProcessExecutor{}, networkGitLocalBare(tracked), "22222222-2222-4222-8222-222222222222", tracked, &trackedBase, nil, nil); err != nil {
		t.Fatal(err)
	}
	if got := store.TestGit(tracked, []string{"rev-parse", "HEAD"}); got != later {
		t.Fatalf("tracked HEAD = %s", got)
	}
	if got := store.TestGit(tracked, []string{"config", "mj.baseCommit"}); got != later {
		t.Fatalf("tracked base = %s", got)
	}

	// A branch that only the host checkout holds was never fetched, so the
	// refusal says where to look instead of repeating Git's wording.
	store.TestGit(host, []string{"branch", "host-only"})
	missing := cloneInto("33333333-3333-4333-8333-333333333333")
	hostOnly := "host-only"
	err := initializeWorkspace(core.ProcessExecutor{}, networkGitLocalBare(missing), "33333333-3333-4333-8333-333333333333", missing, &hostOnly, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "is not in the clone") {
		t.Fatalf("unexpected error: %v", err)
	}
	// The refusal happens before the checkout is switched or marked.
	if got := store.TestGit(missing, []string{"branch", "--show-current"}); got != "master" {
		t.Fatalf("missing branch = %s", got)
	}
}

func TestIsolatedSessionsStartAtRemoteDefaultAndPublishWithoutChangingTheHost(t *testing.T) {
	skipLocalBareOnWindows(t)
	host := CommittedRepository(t)
	root := t.TempDir()
	fetch := filepath.Join(root, "fetch.git")
	push := filepath.Join(root, "push.git")
	store.TestGit(host, []string{"branch", "-m", "trunk"})
	initial := store.TestGit(host, []string{"rev-parse", "HEAD"})
	store.TestGit(root, []string{"clone", "--bare", host, fetch})
	store.TestGit(root, []string{"clone", "--bare", fetch, push})
	store.TestGit(host, []string{"remote", "add", "upstream", "https://fetch.example.test/repo.git"})
	store.TestGit(host, []string{"remote", "add", "fork", "https://push.example.test/repo.git"})
	store.TestGit(host, []string{"switch", "-c", "private"})
	store.TestGit(host, []string{"config", "branch.private.remote", "upstream"})
	store.TestGit(host, []string{"config", "remote.pushDefault", "fork"})
	if err := os.WriteFile(filepath.Join(host, "unpublished"), []byte("host only"), 0o666); err != nil {
		t.Fatal(err)
	}
	store.TestGit(host, []string{"add", "unpublished"})
	store.TestGit(host, []string{"commit", "-m", "unpublished host work"})
	if err := os.WriteFile(filepath.Join(host, "dirty"), slices.Repeat([]byte{'x'}, 128*1024), 0o666); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(host, "staged"), []byte("staged host work"), 0o666); err != nil {
		t.Fatal(err)
	}
	store.TestGit(host, []string{"add", "staged"})
	if err := os.WriteFile(filepath.Join(host, "nested", "file.txt"), []byte("unstaged host work"), 0o666); err != nil {
		t.Fatal(err)
	}
	hostStatus := store.TestGit(host, []string{"status", "--porcelain"})
	hostHead := store.TestGit(host, []string{"rev-parse", "HEAD"})
	hostRefs := store.TestGit(host, []string{"show-ref"})
	source := store.LocalBundle(host)
	bundle, err := backendBundle(&source, core.ProcessExecutor{})
	if err != nil {
		t.Fatal(err)
	}
	if url := bundle.Repositories[0].URL; url == nil || *url != "https://fetch.example.test/repo.git" {
		t.Fatalf("url = %v", url)
	}
	if !slices.Equal(bundle.Repositories[0].PushURLs, []string{"https://push.example.test/repo.git"}) {
		t.Fatalf("push urls = %v", bundle.Repositories[0].PushURLs)
	}
	template, err := backendTarget(ResumeCompatibilityConfig().Targets["podman"], nil, containerOverrides{})
	if err != nil {
		t.Fatal(err)
	}
	executor := fixtureTransport(fetch, push)
	var firstPushedHead *string
	for _, sessionID := range []string{
		"11111111-1111-4111-8111-111111111111",
		"22222222-2222-4222-8222-222222222222",
	} {
		plan, err := targets.ProvisionPlan(&template, sessionID, "test-instance", &bundle, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		var clone *core.CommandSpec
		for i := range plan.Commands {
			if plan.Commands[i].Purpose == "clone project" {
				clone = &plan.Commands[i]
				break
			}
		}
		if clone == nil {
			t.Fatal("the plan has no clone command")
		}
		gitIndex := slices.Index(clone.Args, "git")
		args := slices.Clone(clone.Args[gitIndex+1:])
		destination := filepath.Join(root, sessionID)
		args[len(args)-1] = destination
		command := core.NewCommandSpec("git", args)
		output, err := executor.Execute(&command)
		if err != nil {
			t.Fatal(err)
		}
		if output.Status != 0 {
			t.Fatalf("%s", core.LossyUTF8(output.Stderr))
		}
		backend := networkGitLocalBare(destination)
		if err := initializeWorkspace(executor, backend, sessionID, destination, nil, nil, nil); err != nil {
			t.Fatal(err)
		}
		if got := store.TestGit(destination, []string{"rev-parse", "HEAD"}); got != initial {
			t.Fatalf("HEAD = %s", got)
		}
		if got := store.TestGit(destination, []string{"branch", "--show-current"}); got != "trunk" {
			t.Fatalf("branch = %s", got)
		}
		for _, name := range []string{"unpublished", "dirty", "staged"} {
			if _, err := os.Stat(filepath.Join(destination, name)); err == nil {
				t.Fatalf("%s reached the session", name)
			}
		}
		content, err := os.ReadFile(filepath.Join(destination, "nested", "file.txt"))
		if err != nil || string(content) != "base\n" {
			t.Fatalf("nested/file.txt = %q, %v", content, err)
		}
		if status := store.TestGit(destination, []string{"status", "--porcelain"}); status != "" {
			t.Fatalf("status = %q", status)
		}
		store.TestGit(destination, []string{"config", "user.name", "Session Test"})
		store.TestGit(destination, []string{"config", "user.email", "session@example.test"})
		if err := os.WriteFile(filepath.Join(destination, "session-work"), []byte(strings.Repeat(sessionID, 4096)), 0o666); err != nil {
			t.Fatal(err)
		}
		store.TestGit(destination, []string{"add", "session-work"})
		store.TestGit(destination, []string{"commit", "-m", "session work"})
		if firstPushedHead == nil {
			networkGitChecked(t, executor, destination, "push")
		} else {
			command := core.NewCommandSpec("git", []string{"-C", destination, "push"})
			output, err := executor.Execute(&command)
			if err != nil {
				t.Fatal(err)
			}
			if output.Status == 0 {
				t.Fatal("a concurrent clone must see a normal non-fast-forward push conflict")
			}
		}
		head := store.TestGit(destination, []string{"rev-parse", "HEAD"})
		if firstPushedHead == nil {
			if got := store.TestGit(push, []string{"rev-parse", "trunk"}); got != head {
				t.Fatalf("pushed trunk = %s, want %s", got, head)
			}
			pushed := head
			firstPushedHead = &pushed
		}
		store.TestGit(destination, []string{"switch", "-c", "user-selected"})
		if err := initializeWorkspace(executor, backend, sessionID, destination, nil, nil, nil); err != nil {
			t.Fatal(err)
		}
		if got := store.TestGit(destination, []string{"branch", "--show-current"}); got != "user-selected" {
			t.Fatalf("branch = %s", got)
		}
		if got := store.TestGit(destination, []string{"rev-parse", "HEAD"}); got != head {
			t.Fatalf("HEAD = %s, want %s", got, head)
		}
	}
	if got := store.TestGit(host, []string{"rev-parse", "HEAD"}); got != hostHead {
		t.Fatalf("host HEAD = %s", got)
	}
	if got := store.TestGit(host, []string{"show-ref"}); got != hostRefs {
		t.Fatalf("host refs = %s", got)
	}
	if got := store.TestGit(host, []string{"status", "--porcelain"}); got != hostStatus {
		t.Fatalf("host status = %s", got)
	}
	content, err := os.ReadFile(filepath.Join(host, "nested", "file.txt"))
	if err != nil || string(content) != "unstaged host work" {
		t.Fatalf("host nested/file.txt = %q, %v", content, err)
	}
	dirty, err := os.ReadFile(filepath.Join(host, "dirty"))
	if err != nil || !slices.Equal(dirty, slices.Repeat([]byte{'x'}, 128*1024)) {
		t.Fatalf("host dirty file changed: %d bytes, %v", len(dirty), err)
	}
	if got := store.TestGit(fetch, []string{"rev-parse", "trunk"}); got != initial {
		t.Fatalf("fetch trunk = %s", got)
	}
	if got := store.TestGit(push, []string{"rev-parse", "trunk"}); got != *firstPushedHead {
		t.Fatalf("push trunk = %s", got)
	}
}

// cutoffFixture is `CutoffFixture`: a host repository whose history runs past
// the cutoff in every way a reviewer could look: a later commit on the head's
// branch, a later commit on the base's branch, an annotated tag, and another
// pull request's ref.
type cutoffFixture struct {
	host      string
	root      string
	workspace string
	directory string
	head      string
	base      string
	later     []string
}

func newCutoffFixture(t *testing.T) *cutoffFixture {
	t.Helper()
	host := CommittedRepository(t)
	commit := func(message string) string {
		if err := os.WriteFile(filepath.Join(host, "nested", "file.txt"), []byte(message+"\n"), 0o666); err != nil {
			t.Fatal(err)
		}
		store.TestGit(host, []string{"commit", "-qam", message})
		return store.TestGit(host, []string{"rev-parse", "HEAD"})
	}
	store.TestGit(host, []string{"switch", "-qc", "trunk"})
	base := commit("base branch at review time")
	store.TestGit(host, []string{"switch", "-q", "master"})
	head := commit("reviewed head")
	laterHead := commit("fix found later")
	store.TestGit(host, []string{"tag", "-a", "v-later", "-m", "later release"})
	laterTag := store.TestGit(host, []string{"rev-parse", "v-later"})
	store.TestGit(host, []string{"switch", "-q", "trunk"})
	laterBase := commit("trunk moved on")
	store.TestGit(host, []string{"switch", "-qc", "other-pr", head})
	otherPR := commit("another pull request")
	store.TestGit(host, []string{"update-ref", "refs/pull/2/head", otherPR})
	store.TestGit(host, []string{"switch", "-q", "master"})
	root := t.TempDir()
	workspace := filepath.Join(root, exactSession)
	return &cutoffFixture{
		host:      host,
		root:      root,
		workspace: workspace,
		directory: filepath.Join(workspace, "project"),
		head:      head,
		base:      base,
		later:     []string{laterHead, laterTag, laterBase, otherPR},
	}
}

func (f *cutoffFixture) selection(branch *string) core.ExactCheckout {
	return core.ExactCheckout{
		RepositoryID:   "project",
		Commit:         f.head,
		Branch:         branch,
		NoLaterHistory: true,
	}
}

func (f *cutoffFixture) locator() *core.TargetsTargetLocator {
	return networkGitLocalBare(f.workspace)
}

// clone runs the production clone step against the host repository, which
// the fixture transport serves at the network URL.
func (f *cutoffFixture) clone(t *testing.T, base *string, reference *string) {
	t.Helper()
	url := "https://fetch.example.test/repo.git"
	bundle := core.ProjectBundleSpec{
		Primary: "project",
		Repositories: []core.RepositorySpec{{
			URL:         &url,
			PushURLs:    nil,
			Destination: "project",
			GitRef:      nil,
			Reference:   reference,
			HistoryCutoff: &core.HistoryCutoff{
				Head: f.head,
				Base: base,
			},
		}},
	}
	if err := bundle.Validate(); err != nil {
		t.Fatal(err)
	}
	transport := fixtureTransport(f.host, f.host)
	plan, err := targets.ProvisionLocalBundlePlan(&bundle, f.workspace, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := range plan.Commands {
		command := &plan.Commands[i]
		var executor core.CommandExecutor = core.ProcessExecutor{}
		if command.Program == "git" {
			executor = transport
		}
		output, err := executor.Execute(command)
		if err != nil {
			t.Fatal(err)
		}
		if output.Status != 0 {
			t.Fatalf("%s: %s", command.Purpose, core.LossyUTF8(output.Stderr))
		}
	}
}

func (f *cutoffFixture) initialize(base *string, branch *string) error {
	selection := f.selection(branch)
	return initializeWorkspace(core.ProcessExecutor{}, f.locator(), exactSession, f.directory, base, nil, &selection)
}

func hasObject(directory string, object string) bool {
	output, err := core.Capture(context.Background(), exec.Command("git", "-C", directory, "cat-file", "-e", object))
	if err != nil {
		panic(err)
	}
	return output.Status.Success()
}

// gitSucceeds runs git in directory and reports whether it exited 0.
func gitSucceeds(directory string, arguments ...string) bool {
	output, err := core.Capture(context.Background(), exec.Command("git", append([]string{"-C", directory}, arguments...)...))
	if err != nil {
		panic(err)
	}
	return output.Status.Success()
}

// inventory is every object the repository stores, and every object
// reachable from `commits`, each sorted.
func inventory(directory string, commits []string) ([]string, []string) {
	present := rustStrLines(store.TestGit(directory, []string{"cat-file", "--batch-all-objects", "--batch-check=%(objectname)"}))
	slices.Sort(present)
	arguments := append([]string{"rev-list", "--objects"}, commits...)
	var reachable []string
	for _, line := range rustStrLines(store.TestGit(directory, arguments)) {
		name, _, _ := strings.Cut(line, " ")
		reachable = append(reachable, name)
	}
	slices.Sort(reachable)
	reachable = slices.Compact(reachable)
	return present, reachable
}

func TestCutoffWorkspaceSurvivesProfileMoveAndCheckpointResume(t *testing.T) {
	skipLocalBareOnWindows(t)
	fixture := newCutoffFixture(t)
	fixture.clone(t, &fixture.base, nil)
	branch := "town/run-123"
	if err := fixture.initialize(&fixture.base, &branch); err != nil {
		t.Fatal(err)
	}
	store.TestGit(fixture.directory, []string{"config", "user.name", "Session"})
	store.TestGit(fixture.directory, []string{"config", "user.email", "session@example.invalid"})
	if err := os.WriteFile(filepath.Join(fixture.directory, "session.txt"), []byte("session work"), 0o666); err != nil {
		t.Fatal(err)
	}
	store.TestGit(fixture.directory, []string{"add", "session.txt"})
	store.TestGit(fixture.directory, []string{"commit", "-qm", "session work"})
	sessionHead := store.TestGit(fixture.directory, []string{"rev-parse", "HEAD"})
	if err := os.WriteFile(filepath.Join(fixture.directory, "session.txt"), []byte("dirty session work"), 0o666); err != nil {
		t.Fatal(err)
	}
	config := ResumeCompatibilityConfig()
	bundle := store.LocalBundle(fixture.host)
	bundle.Repositories[0].Destination = "project"
	config.Bundles["project"] = bundle
	session := store.CheckpointTestSession(exactSession)
	session.BundleID = "project"
	selection := fixture.selection(&branch)
	session.Checkout = &selection
	session.LaunchBase = &fixture.base
	session.ContainerWorkspace = nil
	controller := Controller{Config: config, State: core.NewStateState()}
	controller.Config.Targets["cutoff-local-bare"] = core.TargetTemplateLocalBare{}
	plan, err := client.ResumeCompatibility(&session, &controller.Config, "cutoff-local-bare")
	if err != nil {
		t.Fatal(err)
	}
	if plan != client.ResumePlanInPlace {
		t.Fatalf("resume plan = %v", plan)
	}
	controller.State.Sessions.Insert(exactSession, session)
	// The retained profile-only Move checks the existing workspace, without
	// positioning HEAD or requiring the agent's working tree to be clean.
	if err := controller.verifyHistoryCutoffWorkspace(exactSession, fixture.locator(), core.ProcessExecutor{}); err != nil {
		t.Fatal(err)
	}
	origin := "https://fetch.example.test/repo.git"
	snapshot, err := checkpoint.CollectGitSnapshot(checkpoint.SystemGit{}, fixture.directory, &checkpoint.GitCollectionSpec{
		ID:                  "project",
		RelativeDestination: "project",
		History:             checkpoint.GitHistoryModeCloneFrom(fixture.head),
		OriginOverride:      &origin,
	})
	if err != nil {
		t.Fatal(err)
	}
	snapshot.Metadata.RemoteWorkspace = true
	snapshot.Metadata.BaseCommit = fixture.base
	// Reconstructed Resume and cross-target Move prepare their archived
	// bundle with the same policy before importing the session delta.
	spec := core.ProjectBundleSpec{
		Primary: "project",
		Repositories: []core.RepositorySpec{{
			URL:           &origin,
			PushURLs:      []string{},
			Destination:   "project",
			GitRef:        nil,
			Reference:     nil,
			HistoryCutoff: nil,
		}},
	}
	if err := applySessionHistoryCutoff(&session, &controller.Config, &spec); err != nil {
		t.Fatal(err)
	}
	if got := spec.Repositories[0].HistoryCutoff.Head; got != fixture.head {
		t.Fatalf("cutoff head = %s", got)
	}
	if err := os.RemoveAll(fixture.directory); err != nil {
		t.Fatal(err)
	}
	fixture.clone(t, &fixture.base, nil)
	if err := checkpoint.RestoreGitSnapshot(checkpoint.SystemGit{}, fixture.directory, &snapshot); err != nil {
		t.Fatal(err)
	}
	if store.TestGit(fixture.directory, []string{"remote"}) == "" {
		t.Fatal("restore wrote no archived origin configuration")
	}
	if err := controller.verifyHistoryCutoffWorkspace(exactSession, fixture.locator(), core.ProcessExecutor{}); err != nil {
		t.Fatal(err)
	}
	if got := store.TestGit(fixture.directory, []string{"rev-parse", "HEAD"}); got != sessionHead {
		t.Fatalf("HEAD = %s, want %s", got, sessionHead)
	}
	content, err := os.ReadFile(filepath.Join(fixture.directory, "session.txt"))
	if err != nil || string(content) != "dirty session work" {
		t.Fatalf("session.txt = %q, %v", content, err)
	}
	if got := store.TestGit(fixture.directory, []string{"remote"}); got != "" {
		t.Fatalf("remote = %q", got)
	}
	if got := store.TestGit(fixture.directory, []string{"for-each-ref", "--format=%(refname)", "refs/remotes", "refs/tags"}); got != "" {
		t.Fatalf("remote refs or tags = %q", got)
	}
	for _, later := range fixture.later {
		if hasObject(fixture.directory, later) {
			t.Fatalf("%s is reachable", later)
		}
	}
	present, reachable := inventory(fixture.directory, []string{sessionHead, fixture.base})
	if !slices.Equal(present, reachable) {
		t.Fatalf("present %v != reachable %v", present, reachable)
	}
	store.TestGit(fixture.directory, []string{"tag", "unexpected"})
	err = controller.verifyHistoryCutoffWorkspace(exactSession, fixture.locator(), core.ProcessExecutor{})
	if err == nil || !strings.Contains(err.Error(), "remote refs or tags") {
		t.Fatalf("a stray tag was accepted: %v", err)
	}
	// Launch still rejects upstream objects outside the selected ancestry.
	contaminated := newCutoffFixture(t)
	contaminated.clone(t, &contaminated.base, nil)
	store.TestGit(contaminated.directory, []string{"fetch", "--no-tags", contaminated.host, contaminated.later[0]})
	err = contaminated.initialize(&contaminated.base, &branch)
	if err == nil || !strings.Contains(err.Error(), "outside the launch ancestry") {
		t.Fatalf("a contaminated clone was accepted: %v", err)
	}
}

func TestACheckoutWithoutLaterHistoryHoldsExactlyTheHeadAndBaseAncestry(t *testing.T) {
	skipLocalBareOnWindows(t)
	fixture := newCutoffFixture(t)
	hostRefs := store.TestGit(fixture.host, []string{"show-ref"})
	fixture.clone(t, &fixture.base, nil)
	branch := "town/run-123"
	if err := fixture.initialize(&fixture.base, &branch); err != nil {
		t.Fatal(err)
	}
	directory := fixture.directory

	if got := store.TestGit(directory, []string{"rev-parse", "HEAD"}); got != fixture.head {
		t.Fatalf("HEAD = %s", got)
	}
	if got := store.TestGit(directory, []string{"branch", "--show-current"}); got != "town/run-123" {
		t.Fatalf("branch = %s", got)
	}
	if got := store.TestGit(directory, []string{"config", "mj.baseCommit"}); got != fixture.base {
		t.Fatalf("base = %s", got)
	}
	if got := store.TestGit(directory, []string{"config", "mj.remoteWorkspace"}); got != "true" {
		t.Fatalf("marker = %s", got)
	}
	if got := store.TestGit(directory, []string{"remote"}); got != "" {
		t.Fatalf("remote = %q", got)
	}
	wantRefs := fmt.Sprintf("refs/heads/town/run-123 %s\nrefs/mj/base %s", fixture.head, fixture.base)
	if got := store.TestGit(directory, []string{"for-each-ref", "--format=%(refname) %(objectname)"}); got != wantRefs {
		t.Fatalf("refs = %q, want %q", got, wantRefs)
	}
	if _, err := os.Stat(filepath.Join(directory, ".git", "objects", "info", "alternates")); err == nil {
		t.Fatal("the checkout borrows objects")
	}
	// The real object IDs, so a reviewer can name them in findings.
	present, reachable := inventory(directory, []string{fixture.head, fixture.base})
	if !slices.Equal(present, reachable) {
		t.Fatalf("present %v != reachable %v", present, reachable)
	}
	// The whole history up to the head, not a shallow fetch.
	if got := store.TestGit(directory, []string{"rev-parse", "--is-shallow-repository"}); got != "false" {
		t.Fatalf("shallow = %s", got)
	}
	if got, want := store.TestGit(directory, []string{"log", "--format=%H", "HEAD"}), store.TestGit(fixture.host, []string{"log", "--format=%H", fixture.head}); got != want {
		t.Fatalf("history = %s, want %s", got, want)
	}
	for _, later := range fixture.later {
		if hasObject(directory, later) {
			t.Fatalf("%s is reachable", later)
		}
	}
	// The base is not an ancestor of the head, and is still diffable.
	if gitSucceeds(directory, "merge-base", "--is-ancestor", fixture.base, fixture.head) {
		t.Fatal("the base is an ancestor of the head")
	}
	store.TestGit(directory, []string{"diff", "--stat", fixture.base, "HEAD"})
	// With no remote, `git fetch` does nothing, and `git fetch origin`
	// and `git pull` fail.
	store.TestGit(directory, []string{"fetch"})
	if after, _ := inventory(directory, []string{fixture.head, fixture.base}); !slices.Equal(after, present) {
		t.Fatalf("fetch changed the objects: %v", after)
	}
	for _, arguments := range [][]string{{"fetch", "origin"}, {"pull"}} {
		if gitSucceeds(directory, arguments...) {
			t.Fatalf("git %v succeeded", arguments)
		}
	}
	if got := store.TestGit(fixture.host, []string{"show-ref"}); got != hostRefs {
		t.Fatalf("host refs changed: %s", got)
	}
}

func TestADetachedCheckoutWithoutLaterHistoryAndBaseKeepsNoRefs(t *testing.T) {
	skipLocalBareOnWindows(t)
	fixture := newCutoffFixture(t)
	fixture.clone(t, nil, nil)
	if err := fixture.initialize(nil, nil); err != nil {
		t.Fatal(err)
	}
	directory := fixture.directory
	if got := store.TestGit(directory, []string{"rev-parse", "HEAD"}); got != fixture.head {
		t.Fatalf("HEAD = %s", got)
	}
	if got := store.TestGit(directory, []string{"branch", "--show-current"}); got != "" {
		t.Fatalf("branch = %q", got)
	}
	if got := store.TestGit(directory, []string{"for-each-ref"}); got != "" {
		t.Fatalf("refs = %q", got)
	}
	if got := store.TestGit(directory, []string{"config", "mj.baseCommit"}); got != fixture.head {
		t.Fatalf("base = %s", got)
	}
	present, reachable := inventory(directory, []string{fixture.head})
	if !slices.Equal(present, reachable) {
		t.Fatalf("present %v != reachable %v", present, reachable)
	}
	if hasObject(directory, fixture.base) {
		t.Fatal("the base is present")
	}
}

func TestACheckoutSharedFromACutoffRepositoryHoldsExactlyTheHeadAndBaseAncestry(t *testing.T) {
	skipLocalBareOnWindows(t)
	fixture := newCutoffFixture(t)
	repository := t.TempDir()
	store.TestGit(repository, []string{"init", "--quiet", "--bare"})
	for _, pair := range [][2]string{{fixture.head, "refs/mj/head"}, {fixture.base, "refs/mj/base"}} {
		store.TestGit(repository, []string{"fetch", "--quiet", fixture.host, pair[0] + ":" + pair[1]})
	}
	store.TestGit(repository, []string{"update-ref", "--no-deref", "HEAD", fixture.head})
	fixture.clone(t, &fixture.base, &repository)
	branch := "town/run-123"
	if err := fixture.initialize(&fixture.base, &branch); err != nil {
		t.Fatal(err)
	}
	present, reachable := inventory(fixture.directory, []string{fixture.head, fixture.base})
	if !slices.Equal(present, reachable) {
		t.Fatalf("present %v != reachable %v", present, reachable)
	}
	if got := store.TestGit(fixture.directory, []string{"remote"}); got != "" {
		t.Fatalf("remote = %q", got)
	}
	if _, err := os.Stat(filepath.Join(fixture.directory, ".git", "objects", "info", "alternates")); err != nil {
		t.Fatalf("the checkout does not share objects: %v", err)
	}
	if got := store.TestGit(fixture.directory, []string{"rev-parse", "--is-shallow-repository"}); got != "false" {
		t.Fatalf("shallow = %s", got)
	}
	for _, later := range fixture.later {
		if hasObject(fixture.directory, later) {
			t.Fatalf("%s is reachable", later)
		}
	}
}

func TestInitializationOfACheckoutWithoutLaterHistoryNeverFetchesFromOrigin(t *testing.T) {
	skipLocalBareOnWindows(t)
	fixture := newCutoffFixture(t)
	store.TestGit(fixture.root, []string{"init", "--quiet", fixture.directory})
	store.TestGit(fixture.directory, []string{"remote", "add", "origin", fixture.host})
	store.TestGit(fixture.directory, []string{"fetch", "--quiet", "origin", fixture.base})
	store.TestGit(fixture.directory, []string{"checkout", "--quiet", "--detach", fixture.base})
	err := fixture.initialize(nil, nil)
	if err == nil || !strings.Contains(err.Error(), "missing from the checkout without later history") {
		t.Fatalf("unexpected error: %v", err)
	}
	if hasObject(fixture.directory, fixture.head) {
		t.Fatal("the head was fetched from origin")
	}
}

func TestACheckpointOfACheckoutWithoutLaterHistoryRecordsTheSessionSourceAsOrigin(t *testing.T) {
	config := ResumeCompatibilityConfig()
	bundle := store.LocalBundle("/unused")
	second := bundle.Repositories[0]
	second.ID = "second"
	second.Destination = "second"
	bundle.Repositories = append(bundle.Repositories, second)
	config.Bundles["project"] = bundle
	session := store.CheckpointTestSession(exactSession)
	session.Target = core.TargetLocatorLocalDocker{ContainerID: "hel-session", BorrowedFrom: nil}
	session.Project = &core.ProjectBundleSnapshot{
		Bundle:     config.Bundles["project"],
		Identities: map[string]core.RepositoryIdentity{},
		NetworkSources: map[string]core.NetworkGitSource{
			"project": {
				FetchURL: "https://github.com/example/project.git",
				PushURLs: []string{"https://github.com/example/project.git"},
			},
		},
		PlainDirectories: nil,
	}
	selection := core.ExactCheckout{
		RepositoryID:   "project",
		Commit:         strings.Repeat("a", 40),
		Branch:         nil,
		NoLaterHistory: true,
	}
	// A sub-agent works in its parent's workspace and records no checkout
	// of its own, so it asks the parent how that workspace began.
	origin := func(t *testing.T, selection core.ExactCheckout, sessionID string) *string {
		t.Helper()
		parent := session
		recorded := selection
		parent.Checkout = &recorded
		child := parent
		child.ID = "child-session"
		child.Checkout = nil
		state := core.NewStateState()
		state.Sessions.Insert(exactSession, parent)
		state.Sessions.Insert(child.ID, child)
		state.EnvironmentOwners.Insert(exactSession, exactSession)
		state.EnvironmentOwners.Insert("child-session", exactSession)
		state.Subagents.Insert("child-session", core.SubagentMetadata{
			Kind:             core.SubagentKindWorker,
			ChildSessionID:   "child-session",
			ParentSessionID:  exactSession,
			TaskName:         "inspect",
			ProfileID:        "codex",
			Model:            nil,
			Effort:           nil,
			WorkingDirectory: "",
			RequestKey:       "request-1",
			CreatedAt:        "2026-11-07T00:00:00Z",
			NoticedTurn:      nil,
			ReportedFinish:   nil,
			HandbackTool:     false,
			Orchestrator:     false,
		})
		controller := Controller{Config: cloneConfigForTest(config), State: state}
		layout, err := controller.SessionExportLayout(sessionID, core.ProcessExecutor{})
		if err != nil {
			t.Fatal(err)
		}
		if len(layout.Repositories) != 2 {
			t.Fatalf("layout repositories = %d", len(layout.Repositories))
		}
		if sessionID == exactSession {
			live, err := controller.LiveSyncRepositories(sessionID, core.ProcessExecutor{})
			if err != nil {
				t.Fatal(err)
			}
			if len(live) != 2 {
				t.Fatalf("live repositories = %d", len(live))
			}
			if live[0].ID != "project" || !live[0].Primary {
				t.Fatalf("first live repository = %+v", live[0])
			}
			var wantCutoff *[]string
			if selection.NoLaterHistory {
				wantCutoff = &[]string{selection.Commit}
			}
			if !reflect.DeepEqual(live[0].Cutoff, wantCutoff) {
				t.Fatalf("cutoff = %v, want %v", live[0].Cutoff, wantCutoff)
			}
			if live[1].ID != "second" || live[1].Primary || live[1].Cutoff != nil {
				t.Fatalf("second live repository = %+v", live[1])
			}
			if want := core.Join(layout.WorkspaceRoot, "second"); live[1].Checkout != want {
				t.Fatalf("second checkout = %s, want %s", live[1].Checkout, want)
			}
		}
		if sessionID == "child-session" {
			metadata := *state.Subagents.Index(child.ID)
			metadata.Orchestrator = true
			controller.State.Subagents.Insert(child.ID, metadata)
			controller.State.EnvironmentOwners.Insert(child.ID, child.ID)
			for _, sessionState := range []core.SessionState{core.SessionStateRunning, core.SessionStateParked} {
				controller.State.Sessions.GetMut(child.ID).State = sessionState
				live, err := controller.LiveSyncRepositories(child.ID, core.ProcessExecutor{})
				if err != nil {
					t.Fatal(err)
				}
				if len(live) != 2 {
					t.Fatalf("%v: live repositories = %d", sessionState, len(live))
				}
				for _, repository := range live {
					if repository.Borrowed {
						t.Fatalf("%v: owned orchestrator repository marked borrowed: %+v", sessionState, repository)
					}
				}
			}
		}
		return layout.Repositories[0].OriginOverride
	}
	skipWhenUnported(t, func() {
		source := "https://github.com/example/project.git"
		if got := origin(t, selection, exactSession); got == nil || *got != source {
			t.Fatalf("origin = %v", got)
		}
		// Hard-won: #1464: a sub-agent's explicit checkpoint read its own empty checkout record and demanded an origin its parent's trimmed workspace lacks.
		if got := origin(t, selection, "child-session"); got == nil || *got != source {
			t.Fatalf("child origin = %v", got)
		}
		// A normal exact checkout keeps its origin remote, which capture reads.
		selection.NoLaterHistory = false
		if got := origin(t, selection, exactSession); got != nil {
			t.Fatalf("origin = %v", *got)
		}
		if got := origin(t, selection, "child-session"); got != nil {
			t.Fatalf("child origin = %v", *got)
		}
	})
}

// Go-only: Rust joins one thread per repository; the goroutines report the
// first failure in bundle order, and a panic in one becomes its error.
func TestRepositoryInitializationReportsTheFirstFailureInBundleOrderAndPanicsAsErrors(t *testing.T) {
	// The executor is a stand-in and nothing is written, so the root need
	// not exist; it must still be absolute on this machine.
	workspace := core.LocalPathFixture("/workers/" + exactSession)
	for _, order := range [][]string{{"a", "b"}, {"b", "a"}} {
		bundle := core.ProjectBundle{PrimaryRepo: order[0]}
		for _, id := range order {
			bundle.Repositories = append(bundle.Repositories, core.ProjectRepository{ID: id, Destination: id})
		}
		config := ResumeCompatibilityConfig()
		config.Bundles["project"] = bundle
		state := core.NewStateState()
		state.EnvironmentOwners.Insert(exactSession, exactSession)
		state.Sessions.Insert(exactSession, store.CheckpointTestSession(exactSession))
		controller := Controller{Config: config, State: state}
		bFailed := make(chan struct{})
		executor := &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
			if slices.Contains(command.Args, core.Join(workspace, "b")) {
				defer close(bFailed)
				panic("boom")
			}
			// "a" fails only after "b" has, so a first-to-finish report
			// would name the wrong repository.
			<-bFailed
			return core.CommandOutput{}, errors.New("a failed")
		}}
		err := controller.initializeNetworkWorkspaces(context.Background(), exactSession, networkGitLocalBare(workspace), executor)
		want := "a failed"
		if order[0] == "b" {
			want = "concurrent repository initialization panicked: boom"
		}
		if err == nil || err.Error() != want {
			t.Fatalf("order %v: error = %v, want %q", order, err, want)
		}
	}
}

func TestNetworkGitRedactsOriginDiagnostics(t *testing.T) {
	executor := &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		if output, ok := gitSSHCommandUnset(command); ok {
			return output, nil
		}
		return core.CommandOutput{Status: 128, Stderr: []byte("fatal: repository 'http://example.org/r'git?access_token=X#private/' not found")}, nil
	}}
	directory := filepath.Join(t.TempDir(), "session1")
	_, _, network := networkGitRunners(executor, networkGitLocalBare(directory), "session1", directory, core.SshTrafficClassBulk, "fetch")
	_, err := network([]string{"fetch", "origin"})
	if err == nil || strings.Contains(err.Error(), "access_token") || strings.Contains(err.Error(), "private") || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("fetch error = %v", err)
	}
}

func TestCheckoutHistoryRemoteRedactsConfigFailure(t *testing.T) {
	executor := &ctlTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		switch args := strings.Join(command.Args, " "); {
		case strings.HasSuffix(args, " remote"):
			return core.CommandOutput{Stdout: []byte("origin\n")}, nil
		case strings.HasSuffix(args, " branch --show-current"):
			return core.CommandOutput{Stdout: []byte("main\n")}, nil
		case strings.HasSuffix(args, " config --default= --get branch.main.remote"):
			return core.CommandOutput{Status: 128, Stderr: []byte("fatal: bad config for https://user:fake-secret@example.test/repo.git\n")}, nil
		default:
			return core.CommandOutput{}, fmt.Errorf("unexpected command: %s", args)
		}
	}}
	checkout := core.ManagedWorktree{SourceRepository: t.TempDir(), Target: core.ManagedWorktreeTargetLocal{}}
	_, _, err := checkoutHistoryRemote(executor, &checkout, "")
	if err == nil || !strings.Contains(err.Error(), "bad config") || strings.Contains(err.Error(), "fake-secret") {
		t.Fatalf("expected redacted config diagnostic, got %v", err)
	}
}
