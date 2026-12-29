// Port of the `#[cfg(test)]` module of
// mj-controller/src/controller/new_session_preflight.rs.

package controller

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// remoteExecutor is Rust's `RemoteExecutor`: it answers `git ls-remote` as a
// server whose default branch is `main` and runs every other command.
type remoteExecutor struct {
	ctlTestExecutor
	requests           int
	lsRemoteURLs       []string
	cancelledNow       bool
	cancelAfterRequest bool
	fail               bool
}

func newRemoteExecutor() *remoteExecutor {
	executor := &remoteExecutor{}
	executor.execute = executor.run
	executor.cancelled = func() bool { return executor.cancelledNow }
	return executor
}

func (e *remoteExecutor) run(command *core.CommandSpec) (core.CommandOutput, error) {
	if slices.Contains(command.Args, "ls-remote") {
		if separator := slices.Index(command.Args, "--"); separator >= 0 && separator+1 < len(command.Args) {
			e.lsRemoteURLs = append(e.lsRemoteURLs, command.Args[separator+1])
		}
		e.requests++
		e.cancelledNow = e.cancelAfterRequest
		if e.fail {
			return core.CommandOutput{}, errors.New("remote unavailable")
		}
		return core.CommandOutput{
			Status: 0,
			Stdout: []byte("ref: refs/heads/main\tHEAD\n0123456789abcdef0123456789abcdef01234567\tHEAD\n"),
			Stderr: nil,
		}, nil
	}
	return core.ProcessExecutor{}.Execute(command)
}

func remoteController() Controller {
	config := ResumeCompatibilityConfig()
	repositories := make([]core.ProjectRepository, 0, 2)
	for _, id := range []string{"one", "two"} {
		github := fmt.Sprintf("https://user:secret@example.com/%s.git", id)
		repositories = append(repositories, core.ProjectRepository{
			ID:           id,
			Github:       &github,
			Local:        nil,
			Destination:  id,
			GitRef:       nil,
			MbxNamespace: nil,
		})
	}
	config.Bundles["project"] = core.ProjectBundle{PrimaryRepo: "one", Repositories: repositories}
	return ConfigOnlyController(config)
}

type slowPreflightExecutor struct {
	core.CancellableProcessExecutor
}

func (e slowPreflightExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	if slices.Contains(command.Args, "core.sshCommand") {
		return core.CommandOutput{Status: 1}, nil
	}
	time.Sleep(time.Minute)
	return core.CommandOutput{}, errors.New("probe finished")
}

// #2048: a busy host exhausted the remote probe budget reading a checkout.
func TestPreflightDeadlineExcludesCheckoutMetadata(t *testing.T) {
	controller := remoteController()
	root := t.TempDir()
	controller.Config.Bundles["local"] = store.LocalBundle(root)
	synctest.Test(t, func(t *testing.T) {
		for _, tc := range []struct {
			bundle, target string
			directory      *string
			expired        bool
		}{
			{"local", "podman", nil, false},
			{"", "local-bare", &root, false},
			{"project", "podman", nil, true},
		} {
			executor := slowPreflightExecutor{core.CancellableProcessExecutorWithTimeout(30 * time.Second)}
			start := time.Now()
			_, err := controller.PreflightNewSession(tc.bundle, tc.target, tc.directory, executor)
			if err == nil || time.Since(start) < time.Minute {
				t.Fatalf("%s: expected a slow probe failure, got %v", tc.target, err)
			}
			if executor.CancellationRequested() != tc.expired {
				t.Fatalf("%s: deadline should expire only during network lookup", tc.target)
			}
			time.Sleep(time.Minute)
			if !executor.CancellationRequested() {
				t.Fatalf("%s: deadline remained paused after preflight", tc.target)
			}
		}
	})
}

func TestPreflightResolvesAllRemoteBranchesAndSanitizesPreviewURLs(t *testing.T) {
	executor := newRemoteExecutor()
	controller := remoteController()
	result, err := controller.PreflightNewSession("project", "podman", nil, executor)
	requireNoError(t, err)
	if executor.requests != 2 {
		t.Fatalf("requests = %d, want 2", executor.requests)
	}
	if !result.LocalChangesExcluded {
		t.Fatal("local changes are not excluded")
	}
	if result.ProjectDirectory != nil {
		t.Fatalf("project directory = %q", *result.ProjectDirectory)
	}
	if len(result.RemoteRepairs) != 0 {
		t.Fatalf("remote repairs = %v", result.RemoteRepairs)
	}
	if len(result.RemoteRepositories) != 2 {
		t.Fatalf("remote repositories = %v", result.RemoteRepositories)
	}
	for i, id := range []string{"one", "two"} {
		repository := result.RemoteRepositories[i]
		if repository.ID != id {
			t.Fatalf("id = %q, want %q", repository.ID, id)
		}
		if repository.DefaultBranch != "main" {
			t.Fatalf("default branch = %q", repository.DefaultBranch)
		}
		fetchURL := fmt.Sprintf("https://example.com/%s.git", id)
		if repository.FetchURL != fetchURL {
			t.Fatalf("fetch URL = %q, want %q", repository.FetchURL, fetchURL)
		}
		if !slices.Equal(repository.PushURLs, []string{repository.FetchURL}) {
			t.Fatalf("push URLs = %v", repository.PushURLs)
		}
	}
}

func TestPreflightCancellationPreventsInitialAndRemainingRemoteChecks(t *testing.T) {
	for _, alreadyCancelled := range []bool{true, false} {
		executor := newRemoteExecutor()
		executor.cancelledNow = alreadyCancelled
		executor.cancelAfterRequest = true
		controller := remoteController()
		_, err := controller.PreflightNewSession("project", "podman", nil, executor)
		if err == nil {
			t.Fatalf("preflight succeeded (already cancelled: %v)", alreadyCancelled)
		}
		if !strings.Contains(err.Error(), "cancelled") {
			t.Fatalf("error = %v", err)
		}
		want := 1
		if alreadyCancelled {
			want = 0
		}
		if executor.requests != want {
			t.Fatalf("requests = %d, want %d (already cancelled: %v)", executor.requests, want, alreadyCancelled)
		}
	}
}

func TestPreflightProposesTrackingRepairsWithoutWritingOrContactingRemotes(t *testing.T) {
	repository := CommittedRepository(t)
	store.TestGit(repository, []string{"remote", "add", "origin", "https://user:secret@example.com/repo.git"})
	store.TestGit(repository, []string{"config", "branch.master.remote", "missing"})
	controller := remoteController()
	controller.Config.Bundles["project"] = store.LocalBundle(repository)
	executor := newRemoteExecutor()
	result, err := controller.PreflightNewSession("project", "podman", nil, executor)
	requireNoError(t, err)
	if executor.requests != 0 {
		t.Fatalf("requests = %d, want 0", executor.requests)
	}
	if len(result.RemoteRepositories) != 0 {
		t.Fatalf("remote repositories = %v", result.RemoteRepositories)
	}
	if len(result.RemoteRepairs) != 1 {
		t.Fatalf("remote repairs = %v", result.RemoteRepairs)
	}
	if result.RemoteRepairs[0].ReplacementRemote != "origin" {
		t.Fatalf("replacement remote = %q", result.RemoteRepairs[0].ReplacementRemote)
	}
	if result.RemoteRepairs[0].FetchURL != "https://example.com/repo.git" {
		t.Fatalf("fetch URL = %q", result.RemoteRepairs[0].FetchURL)
	}
	if got := store.TestGit(repository, []string{"config", "branch.master.remote"}); got != "missing" {
		t.Fatalf("branch.master.remote = %q, want \"missing\"", got)
	}
}

func TestBarePreflightResolvesDirectoryAndWorktreeDefaultsWithoutMutation(t *testing.T) {
	skipWhenUnported(t, func() {
		repository := CommittedRepository(t)
		config := ResumeCompatibilityConfig()
		controller := ConfigOnlyController(config)
		// A local Windows target offers and defaults to a managed clone for a
		// primary checkout like any other controller.
		offered := true
		defaultCreate := true
		root, err := core.EvalSymlinks(repository)
		requireNoError(t, err)
		result, err := controller.PreflightNewSession("", "local-bare", &root, core.ProcessExecutor{})
		requireNoError(t, err)
		if result.ProjectDirectory == nil || *result.ProjectDirectory != root {
			t.Fatalf("project directory = %v, want %q", result.ProjectDirectory, root)
		}
		if result.ManagedWorktree.Available != offered {
			t.Fatalf("a managed worktree is available = %v, want %v", result.ManagedWorktree.Available, offered)
		}
		if result.ManagedWorktree.DefaultCreate != defaultCreate {
			t.Fatalf("a managed worktree is created by default = %v, want %v", result.ManagedWorktree.DefaultCreate, defaultCreate)
		}
		if result.LocalChangesExcluded {
			t.Fatal("local changes are excluded")
		}
		if _, err := os.Stat(filepath.Join(root, ".mj/worktrees")); err == nil {
			t.Fatal("the preflight created .mj/worktrees")
		}

		linkedParent := t.TempDir()
		linked := filepath.Join(linkedParent, "linked")
		store.TestGit(root, []string{"worktree", "add", "-b", "side", linked})
		result, err = controller.PreflightNewSession("", "local-bare", &linked, core.ProcessExecutor{})
		requireNoError(t, err)
		if result.ManagedWorktree.Available != offered {
			t.Fatalf("a managed worktree is available for a linked worktree = %v, want %v", result.ManagedWorktree.Available, offered)
		}
		if result.ManagedWorktree.DefaultCreate {
			t.Fatal("a managed worktree is created by default for a linked worktree")
		}
	})
}

func TestBarePreflightAcceptsNonGitAndUnbornDirectoriesButRejectsMissingProjects(t *testing.T) {
	skipWhenUnported(t, func() {
		directory := t.TempDir()
		config := ResumeCompatibilityConfig()
		config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, "/home/dev/.codex")
		config.Review.Reviewers = []core.SubagentChoice{{Model: "gpt-6-astra", Effort: nil}}
		controller := ConfigOnlyController(config)
		result, err := controller.PreflightNewSession("", "local-bare", &directory, core.ProcessExecutor{})
		requireNoError(t, err)
		if result.ManagedWorktree.Available {
			t.Fatal("a managed worktree is available for a plain directory")
		}
		if result.ReviewNotice == nil || result.ReviewNotice.English() != core.PlainDirectoryReviewOff(core.PlainDirectoryNoRepository).English() {
			t.Fatal("wrong review notice for a plain directory")
		}
		missing := filepath.Join(directory, "missing")
		if _, err := controller.PreflightNewSession("", "local-bare", &missing, core.ProcessExecutor{}); err == nil {
			t.Fatal("a missing project directory was accepted")
		}
		store.TestGit(directory, []string{"init", "--initial-branch=master"})
		result, err = controller.PreflightNewSession("", "local-bare", &directory, core.ProcessExecutor{})
		requireNoError(t, err)
		if result.ManagedWorktree.Available {
			t.Fatal("a managed worktree is available for an unborn repository")
		}
		if result.ReviewNotice == nil || result.ReviewNotice.English() != core.PlainDirectoryReviewOff(core.PlainDirectoryNoCommit).English() {
			t.Fatal("review stays on for an unborn repository")
		}

		repository := CommittedRepository(t)
		result, err = controller.PreflightNewSession("", "local-bare", &repository, core.ProcessExecutor{})
		requireNoError(t, err)
		if result.ReviewNotice != nil {
			t.Fatal("review is off for a committed repository")
		}
	})
}

func TestPreflightReportsRepositoryFailureAndStopsRemainingChecks(t *testing.T) {
	executor := newRemoteExecutor()
	executor.fail = true
	controller := remoteController()
	_, err := controller.PreflightNewSession("project", "podman", nil, executor)
	if err == nil {
		t.Fatal("preflight succeeded")
	}
	if !strings.Contains(err.Error(), `repository "one"`) {
		t.Fatalf("error = %v", err)
	}
	if !strings.Contains(err.Error(), "remote unavailable") {
		t.Fatalf("error = %v", err)
	}
	if executor.requests != 1 {
		t.Fatalf("requests = %d, want 1", executor.requests)
	}
}

func TestPreflightNormalizesLocalSSHAndHTTPSGithubURLsToOneForm(t *testing.T) {
	localRepo := CommittedRepository(t)
	store.TestGit(localRepo, []string{"remote", "add", "origin", "git@github.com:BrokkAi/mjolnir.git"})
	credentialedRepo := CommittedRepository(t)
	store.TestGit(credentialedRepo, []string{"remote", "add", "origin", "https://user:secret@github.com/owner/private.git"})
	config := ResumeCompatibilityConfig()
	sessionwiki := "https://github.com/jbellis/sessionwiki"
	config.Bundles["bundle"] = core.ProjectBundle{
		PrimaryRepo: "mjolnir",
		Repositories: []core.ProjectRepository{
			{ID: "mjolnir", Github: nil, Local: &localRepo, Destination: "mjolnir", GitRef: nil, MbxNamespace: nil},
			{ID: "sessionwiki", Github: &sessionwiki, Local: nil, Destination: "sessionwiki", GitRef: nil, MbxNamespace: nil},
			{ID: "private", Github: nil, Local: &credentialedRepo, Destination: "private", GitRef: nil, MbxNamespace: nil},
		},
	}
	executor := newRemoteExecutor()
	controller := ConfigOnlyController(config)
	result, err := controller.PreflightNewSession("bundle", "podman", nil, executor)
	requireNoError(t, err)
	// ls-remote names a local checkout's remote, so neither its URL nor the
	// credentials in it are on the command line, and asks a configured
	// source by its URL.
	wantOperational := []string{
		"origin",
		"https://github.com/jbellis/sessionwiki",
		"origin",
	}
	if !slices.Equal(executor.lsRemoteURLs, wantOperational) {
		t.Fatalf("ls-remote URLs = %q, want %q", executor.lsRemoteURLs, wantOperational)
	}
	if len(result.RemoteRepositories) != 3 {
		t.Fatalf("remote repositories = %v", result.RemoteRepositories)
	}
	for i, want := range []string{
		"https://github.com/BrokkAi/mjolnir.git",
		"https://github.com/jbellis/sessionwiki.git",
		"https://github.com/owner/private.git",
	} {
		repository := result.RemoteRepositories[i]
		if repository.FetchURL != want {
			t.Fatalf("repository %d fetch URL = %q, want %q", i, repository.FetchURL, want)
		}
		if !slices.Equal(repository.PushURLs, []string{want}) {
			t.Fatalf("repository %d push URLs = %q, want [%q]", i, repository.PushURLs, want)
		}
	}
}

// The checkout is read once: a second read could fail where the first did
// not, and a Git failure is the controller's to report, not a refusal (#2876).
func TestPreflightReadsALocalCheckoutOnce(t *testing.T) {
	repository := CommittedRepository(t)
	store.TestGit(repository, []string{"remote", "add", "origin", "https://example.com/repo.git"})
	controller := remoteController()
	controller.Config.Bundles["project"] = store.LocalBundle(repository)
	executor := newRemoteExecutor()
	reads := 0
	executor.execute = func(command *core.CommandSpec) (core.CommandOutput, error) {
		if slices.Contains(command.Args, "--show-current") {
			reads++
			if reads > 1 {
				return core.CommandOutput{}, errors.New("git: signal: killed")
			}
		}
		return executor.run(command)
	}
	result, err := controller.PreflightNewSession("project", "podman", nil, executor)
	if refusal, refused := core.RefusalOf(err); refused {
		t.Fatalf("a Git failure was refused with %q: %v", refusal.Message(), err)
	}
	requireNoError(t, err)
	if reads != 1 {
		t.Fatalf("checkout reads = %d, want 1", reads)
	}
	if len(result.RemoteRepositories) != 1 || result.RemoteRepositories[0].FetchURL != "https://example.com/repo.git" {
		t.Fatalf("remote repositories = %v", result.RemoteRepositories)
	}
}
