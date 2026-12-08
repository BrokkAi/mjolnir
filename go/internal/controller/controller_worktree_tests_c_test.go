// The tests of mj-controller/src/controller/worktree/tests.rs, lines 2118-3240
// (group C: managed raw worktrees, conversions between a checkout and a bundle
// workspace, remote inspection, archive recovery of session branches).

package controller

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

const worktreeTestsSessionID = "0123456789abcdef0123456789abcdef"

const worktreeTestsWindowsIgnore = "#1292: a local managed checkout runs mkdir and requires POSIX paths"

// worktreeTestsExists is Rust's `Path::exists`: it follows links.
func worktreeTestsExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func worktreeTestsIsDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

func worktreeTestsIsFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

// worktreeTestsCanonical is Rust's `Path::canonicalize().unwrap()`.
func worktreeTestsCanonical(t *testing.T, path string) string {
	t.Helper()
	canonical, err := core.Canonicalize(path)
	requireNoError(t, err)
	return canonical
}

// worktreeTestsRequirePath compares two paths as Rust's `PathBuf ==` does.
func worktreeTestsRequirePath(t *testing.T, got string, want string, what string) {
	t.Helper()
	if !core.HostPathEqual(got, want) {
		t.Fatalf("%s = %q, want %q", what, got, want)
	}
}

// worktreeTestsApplyFailedResumeRollback is the `#[cfg(test)]`
// apply_failed_resume_rollback of resume.rs.
func worktreeTestsApplyFailedResumeRollback(current *core.SessionRecord, previous *core.SessionRecord, originalError string, cleanupError *string) error {
	currentOwnsManagedCheckout := current.RecordCheckout().ManagedWorktree() != nil
	return applyFailedResumeRollbackWithOwnership(current, previous, currentOwnsManagedCheckout, originalError, cleanupError)
}

// worktreeTestsStateWith is `State { sessions: [(id, session)], ..default }`.
func worktreeTestsStateWith(sessionID string, session core.SessionRecord) core.StateState {
	state := core.NewStateState()
	state.Sessions.Insert(sessionID, session)
	return state
}

func worktreeTestsBareRepository(t *testing.T) string {
	t.Helper()
	remote := filepath.Join(t.TempDir(), "remote.git")
	output, err := core.Capture(context.Background(), exec.Command("git", "init", "--bare", remote))
	requireNoError(t, err)
	if !output.Status.Success() {
		t.Fatalf("git init --bare failed: %s", output.Stderr)
	}
	return remote
}

func TestManagedRawWorktreeInheritsUpstreamAndCleansUpOwnedArtifacts(t *testing.T) {
	checkpointTestsSkipOnWindows(t, worktreeTestsWindowsIgnore)
	repository := CommittedRepository(t)
	remote := worktreeTestsBareRepository(t)
	store.TestGit(repository, []string{"remote", "add", "origin", remote})
	store.TestGit(repository, []string{"push", "--set-upstream", "origin", "master"})

	target := core.ManagedWorktreeTargetLocal{}
	inspection, err := inspectRawProject(core.ProcessExecutor{}, target, filepath.Join(repository, "nested"))
	requireNoError(t, err)
	if !inspection.primaryCheckout {
		t.Fatal("the primary checkout is not recognized")
	}
	if inspection.upstream == nil || *inspection.upstream != "origin/master" {
		t.Fatalf("upstream = %v, want origin/master", inspection.upstream)
	}
	// git rev-parse canonicalizes symlinks (macOS tempdirs live behind the
	// /var -> /private/var link), so compare against the canonical path.
	worktreeTestsRequirePath(t, inspection.sourceProjectDirectory, filepath.Join(worktreeTestsCanonical(t, repository), "nested"), "source project directory")

	sessionID := worktreeTestsSessionID
	worktree := core.ManagedWorktree{
		Kind:                   core.ManagedCheckoutKindWorktree,
		SourceProjectDirectory: inspection.sourceProjectDirectory,
		SourceRepository:       inspection.sourceRepository,
		WorktreeRoot:           filepath.Join(repository, ".mj/worktrees", sessionID),
		Branch:                 "mj/" + sessionID,
		Target:                 target,
		BaseCommit:             nil,
	}
	requireNoError(t, createManagedWorktree(core.ProcessExecutor{}, &worktree, inspection.upstream, primaryCheckoutRequirementClean))
	if !worktreeTestsIsFile(filepath.Join(worktree.WorktreeRoot, "nested/file.txt")) {
		t.Fatal("the worktree does not hold nested/file.txt")
	}
	if got := store.TestGit(worktree.WorktreeRoot, []string{"rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{upstream}"}); got != "origin/master" {
		t.Fatalf("upstream of the worktree = %q, want origin/master", got)
	}
	if got := store.TestGit(repository, []string{"status", "--porcelain"}); got != "" {
		t.Fatalf("the primary checkout is dirty: %q", got)
	}
	requireNoError(t, os.WriteFile(filepath.Join(worktree.WorktreeRoot, "dirty.txt"), []byte("session\n"), 0o666))

	requireNoError(t, cleanupUnstartedCheckout(core.ProcessExecutor{}, &worktree, BranchDispositionDelete))
	if worktreeTestsExists(worktree.WorktreeRoot) {
		t.Fatal("the worktree was not removed")
	}
	if worktreeTestsExists(filepath.Join(repository, ".mj")) {
		t.Fatal(".mj was not removed")
	}
	if branchExists(repository, worktree.Branch) {
		t.Fatal("the session branch was not deleted")
	}
}

func TestRetiredWorktreeCanBeRecreatedFromItsRetainedBranch(t *testing.T) {
	checkpointTestsSkipOnWindows(t, worktreeTestsWindowsIgnore)
	repository := CommittedRepository(t)
	session := ManagedWorktreeSession(repository, worktreeTestsSessionID)
	worktree := session.ManagedWorktree
	// The checkout is dirty by design: its dirty state moved into the target.
	requireNoError(t, os.WriteFile(filepath.Join(worktree.WorktreeRoot, "dirty.txt"), []byte("session\n"), 0o666))

	requireNoError(t, cleanupUnstartedCheckout(core.ProcessExecutor{}, worktree, BranchDispositionKeep))

	if worktreeTestsExists(worktree.WorktreeRoot) {
		t.Fatal("the worktree was not removed")
	}
	if worktreeTestsExists(filepath.Join(repository, ".mj")) {
		t.Fatal(".mj was not removed")
	}
	if !branchExists(repository, worktree.Branch) {
		t.Fatal("the session branch must survive: later checkpoints are deltas against it")
	}

	restored, err := restoreManagedWorktree(core.ProcessExecutor{}, worktree)
	requireNoError(t, err)
	if !restored {
		t.Fatal("the first restore did not recreate the checkout")
	}
	if !worktreeTestsIsFile(filepath.Join(worktree.WorktreeRoot, "nested/file.txt")) {
		t.Fatal("the restored worktree does not hold nested/file.txt")
	}
	restored, err = restoreManagedWorktree(core.ProcessExecutor{}, worktree)
	requireNoError(t, err)
	if restored {
		t.Fatal("the second restore recreated an existing checkout")
	}
}

func TestRetiringARemoteWorktreePrunesRegistrationAfterTargetRemovedCheckout(t *testing.T) {
	var mu sync.Mutex
	pathChecks := 0
	var commands []core.CommandSpec
	executor := &ctlTestExecutor{}
	executor.execute = func(command *core.CommandSpec) (core.CommandOutput, error) {
		mu.Lock()
		defer mu.Unlock()
		commands = append(commands, command.Clone())
		status := 0
		if command.Purpose == "check managed worktree path" {
			if pathChecks != 0 {
				status = 1
			}
			pathChecks++
		}
		return core.CommandOutput{Status: status, Stdout: []byte{}, Stderr: []byte{}}, nil
	}
	worktree := core.ManagedWorktree{
		Kind:                   core.ManagedCheckoutKindWorktree,
		SourceProjectDirectory: "/srv/project",
		SourceRepository:       "/srv/project",
		WorktreeRoot:           "/srv/project/.mj/worktrees/session",
		Branch:                 "mj/session",
		Target:                 core.ManagedWorktreeTargetSsh{Destination: "builder", SSHArgs: []string{}},
		BaseCommit:             nil,
	}

	requireNoError(t, cleanupUnstartedCheckout(executor, &worktree, BranchDispositionKeep))

	var purposes []string
	for _, command := range commands {
		purposes = append(purposes, command.Purpose)
	}
	want := []string{
		"check managed worktree path",
		"check managed worktree path",
		"remove missing managed worktree registration",
		"remove empty managed worktree directories",
	}
	if !slices.Equal(purposes, want) {
		t.Fatalf("purposes = %q, want %q", purposes, want)
	}
	for _, command := range commands {
		for _, arg := range command.Args {
			if strings.Contains(arg, "worktree prune") {
				t.Fatalf("scoped removal must never invoke repository-wide git worktree prune: %+v", commands)
			}
		}
	}
}

func TestAManagedConversionCarriesTheSessionWorktreeNotThePrimaryCheckout(t *testing.T) {
	checkpointTestsSkipOnWindows(t, worktreeTestsWindowsIgnore)
	repository := CommittedRepository(t)
	addNetworkRemote(repository)
	sessionID := worktreeTestsSessionID
	session := ManagedWorktreeSession(repository, sessionID)
	worktree := session.ManagedWorktree

	conversion, err := planRawToWorkspace(&session, core.ProcessExecutor{})
	requireNoError(t, err)

	worktreeTestsRequirePath(t, conversion.checkout, worktree.WorktreeRoot, "conversion checkout")
	if conversion.repositoryID != "project" {
		t.Fatalf("repository id = %q, want project", conversion.repositoryID)
	}
	if conversion.retire == nil || !reflect.DeepEqual(*conversion.retire, *worktree) {
		t.Fatalf("retire = %+v, want %+v", conversion.retire, worktree)
	}
	// The archive names the session directory as the repository, and the
	// test bundle's accepted destination is the session directory.
	worktreeTestsRequirePath(t, conversion.destination, sessionID, "conversion destination")
}

func TestRawToWorkspaceKeepsTheAcceptedBundleAndAddsItsSource(t *testing.T) {
	checkout, _, _ := CheckoutWithNetworkRemote(t)
	canonical := worktreeTestsCanonical(t, checkout)
	bundle := core.ProjectBundle{
		PrimaryRepo: "bifrost-source",
		Repositories: []core.ProjectRepository{{
			ID:           "bifrost-source",
			Github:       nil,
			Local:        &canonical,
			Destination:  "accepted/layout",
			GitRef:       nil,
			MbxNamespace: nil,
		}},
	}
	project, err := mjimport.Snapshot(&bundle, core.ProcessExecutor{}, false)
	requireNoError(t, err)
	session := RawSessionOn("local-bare", checkout)
	session.BundleID = "bifrost"
	recorded := project
	session.Project = &recorded
	checkoutState := session.RecordCheckout()

	// A snapshot-only imported session must not need its bundle in config.
	emptyConfig := core.DefaultConfig()
	conversion, err := planRawToWorkspaceForSession(&session, checkoutState, &emptyConfig, core.ProcessExecutor{})
	requireNoError(t, err)
	resumed := session
	requireNoError(t, applyRawToWorkspace(&resumed, &conversion))

	if conversion.repositoryID != "bifrost-source" {
		t.Fatalf("repository id = %q, want bifrost-source", conversion.repositoryID)
	}
	worktreeTestsRequirePath(t, conversion.destination, "accepted/layout", "conversion destination")
	if resumed.BundleID != "bifrost" {
		t.Fatalf("bundle id = %q, want bifrost", resumed.BundleID)
	}
	resumedProject := resumed.Project
	if resumedProject == nil {
		t.Fatal("the resumed session has no project")
	}
	if !reflect.DeepEqual(resumedProject.Bundle, project.Bundle) {
		t.Fatalf("bundle = %+v, want %+v", resumedProject.Bundle, project.Bundle)
	}
	if !reflect.DeepEqual(resumedProject.Identities, project.Identities) {
		t.Fatalf("identities = %+v, want %+v", resumedProject.Identities, project.Identities)
	}
	source, ok := resumedProject.NetworkSources["bifrost-source"]
	if !ok {
		t.Fatal("the resumed project has no network source for bifrost-source")
	}
	if source.FetchURL != FixtureFetchURL {
		t.Fatalf("fetch url = %q, want %q", source.FetchURL, FixtureFetchURL)
	}
	if !slices.Equal(source.PushURLs, []string{FixtureFetchURL}) {
		t.Fatalf("push urls = %q, want %q", source.PushURLs, []string{FixtureFetchURL})
	}
	if resumed.ProjectDirectory != nil {
		t.Fatalf("project directory = %q, want none", *resumed.ProjectDirectory)
	}
	if resumed.ManagedWorktree != nil {
		t.Fatalf("managed worktree = %+v, want none", resumed.ManagedWorktree)
	}
}

func TestRawToWorkspaceUsesTheConfiguredGithubSource(t *testing.T) {
	checkout, _, _ := CheckoutWithNetworkRemote(t)
	github := "acme/bifrost"
	bundle := core.ProjectBundle{
		PrimaryRepo: "bifrost-source",
		Repositories: []core.ProjectRepository{{
			ID:           "bifrost-source",
			Github:       &github,
			Local:        nil,
			Destination:  "accepted/layout",
			GitRef:       nil,
			MbxNamespace: nil,
		}},
	}
	project, err := mjimport.Snapshot(&bundle, core.ProcessExecutor{}, false)
	requireNoError(t, err)
	session := RawSessionOn("local-bare", checkout)
	session.BundleID = "bifrost"
	session.Project = &project

	conversion, err := planRawToWorkspace(&session, core.ProcessExecutor{})
	requireNoError(t, err)

	if conversion.source.FetchURL != "https://github.com/acme/bifrost.git" {
		t.Fatalf("fetch url = %q", conversion.source.FetchURL)
	}
	if conversion.repositoryID != "bifrost-source" {
		t.Fatalf("repository id = %q, want bifrost-source", conversion.repositoryID)
	}
	worktreeTestsRequirePath(t, conversion.destination, "accepted/layout", "conversion destination")
}

func TestAnUnmanagedConversionServesTheMainRepositoryBehindALinkedWorktree(t *testing.T) {
	checkpointTestsSkipOnWindows(t, worktreeTestsWindowsIgnore)
	repository := CommittedRepository(t)
	addNetworkRemote(repository)
	sessionID := worktreeTestsSessionID
	linked := ManagedWorktreeSession(repository, sessionID)
	checkout := linked.ManagedWorktree.WorktreeRoot
	session := store.CheckpointTestSession(sessionID)
	session.State = core.SessionStateStopped
	session.TargetTemplateID = "local-bare"
	session.ProjectDirectory = &checkout

	conversion, err := planRawToWorkspace(&session, core.ProcessExecutor{})
	requireNoError(t, err)

	worktreeTestsRequirePath(t, conversion.checkout, worktreeTestsCanonical(t, checkout), "conversion checkout")
	local := conversion.project.Bundle.Repositories[0].Local
	if local == nil {
		t.Fatal("the bundle repository has no local path")
	}
	worktreeTestsRequirePath(t, *local, worktreeTestsCanonical(t, repository), "bundle repository")
	if conversion.retire != nil {
		t.Fatalf("retire = %+v, want none", conversion.retire)
	}
}

// The recorded project directory may reach the checkout through a
// symlink, as the system temp directory does on macOS. Git reports
// canonical paths, so the whole-checkout rule must not compare across
// the two domains.
func TestAnUnmanagedConversionAcceptsACheckoutReachedThroughASymlink(t *testing.T) {
	checkpointTestsRequireUnix(t)
	repository := CommittedRepository(t)
	addNetworkRemote(repository)
	sessionID := worktreeTestsSessionID
	linked := ManagedWorktreeSession(repository, sessionID)
	checkout := linked.ManagedWorktree.WorktreeRoot
	symlink := filepath.Join(t.TempDir(), "checkout")
	requireNoError(t, os.Symlink(checkout, symlink))
	session := store.CheckpointTestSession(sessionID)
	session.State = core.SessionStateStopped
	session.TargetTemplateID = "local-bare"
	session.ProjectDirectory = &symlink

	conversion, err := planRawToWorkspace(&session, core.ProcessExecutor{})
	requireNoError(t, err)

	worktreeTestsRequirePath(t, conversion.checkout, worktreeTestsCanonical(t, checkout), "conversion checkout")
	local := conversion.project.Bundle.Repositories[0].Local
	if local == nil {
		t.Fatal("the bundle repository has no local path")
	}
	worktreeTestsRequirePath(t, *local, worktreeTestsCanonical(t, repository), "bundle repository")
	if conversion.retire != nil {
		t.Fatalf("retire = %+v, want none", conversion.retire)
	}
}

// A launch directory reached through a symlink (macOS temp directories)
// must still be recognized as the primary checkout, with the project root
// identity independent of the spelling.
func TestAPrimaryCheckoutIsRecognizedThroughASymlinkedDirectory(t *testing.T) {
	checkpointTestsRequireUnix(t)
	repository := CommittedRepository(t)
	symlink := filepath.Join(t.TempDir(), "checkout")
	requireNoError(t, os.Symlink(repository, symlink))
	target := core.ManagedWorktreeTargetLocal{}

	for _, selected := range []string{symlink, filepath.Join(symlink, "nested")} {
		inspection, err := inspectRawProject(core.ProcessExecutor{}, target, selected)
		requireNoError(t, err)
		if !inspection.primaryCheckout {
			t.Fatalf("%q is not recognized as the primary checkout", selected)
		}
		root, found, err := resolveGitRoot(target, selected, core.ProcessExecutor{})
		requireNoError(t, err)
		if !found {
			t.Fatalf("%q has no Git root", selected)
		}
		worktreeTestsRequirePath(t, root, worktreeTestsCanonical(t, repository), "Git root")
	}
}

func TestASessionLeavingItsTargetClaimsAWorktreeOfItsOwnRepository(t *testing.T) {
	checkpointTestsSkipOnWindows(t, worktreeTestsWindowsIgnore)
	repository := CommittedRepository(t)
	sessionID := worktreeTestsSessionID
	session := store.CheckpointTestSession(sessionID)
	session.State = core.SessionStateStopped
	session.BundleID = "project"
	config := ResumeCompatibilityConfig()
	config.Bundles["project"] = store.LocalBundle(repository)
	controller := Controller{Config: config, State: worktreeTestsStateWith(sessionID, session)}

	conversion, err := controller.planWorkspaceToRaw(&session, "local-bare", false, core.ProcessExecutor{})
	requireNoError(t, err)

	// The new branch starts at the repository's HEAD, which is
	// what an export of this session diffs against.
	base := store.TestGit(repository, []string{"rev-parse", "HEAD"})
	want := core.ManagedWorktree{
		Kind:                   core.ManagedCheckoutKindClone,
		SourceProjectDirectory: repository,
		SourceRepository:       repository,
		WorktreeRoot:           filepath.Join(repository, ".mj/clones", sessionID),
		Branch:                 "master",
		Target:                 core.ManagedWorktreeTargetLocal{},
		BaseCommit:             &base,
	}
	if !reflect.DeepEqual(conversion.worktree, want) {
		t.Fatalf("worktree = %+v, want %+v", conversion.worktree, want)
	}

	// The dirty primary checkout is beside the point: the worktree's
	// contents come from the checkpoint.
	requireNoError(t, os.WriteFile(filepath.Join(repository, "dirty.txt"), []byte("primary\n"), 0o666))
	requireNoError(t, createManagedWorktree(core.ProcessExecutor{}, &conversion.worktree, nil, primaryCheckoutRequirementAny))
	if !worktreeTestsIsDir(conversion.worktree.WorktreeRoot) {
		t.Fatal("the worktree was not created")
	}

	// A second attempt refuses rather than taking over a live worktree.
	_, err = controller.planWorkspaceToRaw(&session, "local-bare", false, core.ProcessExecutor{})
	requireErrorContains(t, err, "already exists")
}

func TestAReturnToLocalReusesItsRetainedBranchAndPreservesItsTip(t *testing.T) {
	repository := CommittedRepository(t)
	sessionID := worktreeTestsSessionID
	branch := "mj/" + sessionID
	originalTip := store.TestGit(repository, []string{"rev-parse", "HEAD"})
	store.TestGit(repository, []string{"branch", branch})
	config := ResumeCompatibilityConfig()
	config.Bundles["project"] = store.LocalBundle(repository)
	session := store.CheckpointTestSession(sessionID)
	controller := Controller{Config: config, State: worktreeTestsStateWith(sessionID, session)}

	conversion, err := controller.planWorkspaceToRaw(&session, "local-bare", false, core.ProcessExecutor{})
	requireNoError(t, err)

	if !conversion.reuseExistingBranch {
		t.Fatal("the retained branch was not reused")
	}
	if worktreeTestsExists(conversion.worktree.WorktreeRoot) {
		t.Fatal("the worktree root exists")
	}
	recoveryRef, err := preserveRetainedManagedWorktreeBranch(core.ProcessExecutor{}, &conversion.worktree)
	requireNoError(t, err)
	if want := "refs/mj/recovery/" + sessionID + "/" + originalTip; recoveryRef != want {
		t.Fatalf("recovery ref = %q, want %q", recoveryRef, want)
	}
	if got := store.TestGit(repository, []string{"show-ref", "--hash", recoveryRef}); got != originalTip {
		t.Fatalf("recovery ref points to %q, want %q", got, originalTip)
	}
	again, err := preserveRetainedManagedWorktreeBranch(core.ProcessExecutor{}, &conversion.worktree)
	requireNoError(t, err)
	if again != recoveryRef {
		t.Fatalf("second recovery ref = %q, want %q", again, recoveryRef)
	}

	store.TestGit(repository, []string{"checkout", branch})
	store.TestGit(repository, []string{"commit", "--allow-empty", "-m", "later retained tip"})
	laterTip := store.TestGit(repository, []string{"rev-parse", "HEAD"})
	store.TestGit(repository, []string{"checkout", "master"})
	laterRecoveryRef, err := preserveRetainedManagedWorktreeBranch(core.ProcessExecutor{}, &conversion.worktree)
	requireNoError(t, err)
	if want := "refs/mj/recovery/" + sessionID + "/" + laterTip; laterRecoveryRef != want {
		t.Fatalf("later recovery ref = %q, want %q", laterRecoveryRef, want)
	}
	if laterRecoveryRef == recoveryRef {
		t.Fatalf("the later recovery ref %q equals the first", laterRecoveryRef)
	}
	if got := store.TestGit(repository, []string{"show-ref", "--hash", recoveryRef}); got != originalTip {
		t.Fatalf("recovery ref points to %q, want %q", got, originalTip)
	}
}

// Hard-won: 3bedd2889: Git 2.25 has no `worktree list -z`, so the retained-branch check failed.
func TestAReturnToLocalRejectsARetainedBranchCheckedOutElsewhere(t *testing.T) {
	repository := CommittedRepository(t)
	sessionID := worktreeTestsSessionID
	branch := "mj/" + sessionID
	store.TestGit(repository, []string{"branch", branch})
	elsewhere := filepath.Join(repository, "other-worktree")
	store.TestGit(repository, []string{"worktree", "add", elsewhere, branch})
	config := ResumeCompatibilityConfig()
	config.Bundles["project"] = store.LocalBundle(repository)
	session := store.CheckpointTestSession(sessionID)
	controller := Controller{Config: config, State: worktreeTestsStateWith(sessionID, session)}

	_, err := controller.planWorkspaceToRaw(&session, "local-bare", false, git231Executor{})

	requireErrorContains(t, err, "still checked out")
	if worktreeTestsExists(filepath.Join(repository, ".mj/worktrees", sessionID)) {
		t.Fatal("the planning created a worktree")
	}
	if got, want := store.TestGit(repository, []string{"rev-parse", branch}), store.TestGit(repository, []string{"rev-parse", "HEAD"}); got != want {
		t.Fatalf("branch tip = %q, want %q", got, want)
	}
}

func TestAFailedDepartureReturnsTheSessionToItsBundle(t *testing.T) {
	skipWhenUnported(t, func() {
		sessionID := worktreeTestsSessionID
		repository := "/home/dev/project"
		previous := store.CheckpointTestSession(sessionID)
		previous.State = core.SessionStateStopped
		previous.BundleID = "project"
		converted := previous
		converted.State = core.SessionStateProvisioning
		applyWorkspaceToRaw(&converted, &workspaceToRawConversion{
			worktree: core.ManagedWorktree{
				Kind:                   core.ManagedCheckoutKindWorktree,
				SourceProjectDirectory: repository,
				SourceRepository:       repository,
				WorktreeRoot:           filepath.Join(repository, ".mj/worktrees", sessionID),
				Branch:                 "mj/" + sessionID,
				Target:                 core.ManagedWorktreeTargetLocal{},
				BaseCommit:             nil,
			},
			reuseExistingBranch: false,
		})

		_ = worktreeTestsApplyFailedResumeRollback(&converted, &previous, "podman is unavailable", nil)

		if converted.ProjectDirectory != nil {
			t.Fatalf("project directory = %q, want none", *converted.ProjectDirectory)
		}
		if converted.ManagedWorktree != nil {
			t.Fatalf("managed worktree = %+v, want none", converted.ManagedWorktree)
		}
		if converted.BundleID != "project" {
			t.Fatalf("bundle id = %q, want project", converted.BundleID)
		}
	})
}

func TestAFailedConversionReturnsTheSessionToItsCheckout(t *testing.T) {
	skipWhenUnported(t, func() {
		previous := ManagedRawSession(core.ManagedWorktreeTargetLocal{})
		converted := previous
		converted.State = core.SessionStateProvisioning
		converted.TargetTemplateID = "podman"
		var retire *core.ManagedWorktree
		if previous.ManagedWorktree != nil {
			copied := *previous.ManagedWorktree
			retire = &copied
		}
		requireNoError(t, applyRawToWorkspace(&converted, &rawToWorkspaceConversion{
			checkout:     *previous.ProjectDirectory,
			repositoryID: "project",
			destination:  "project",
			project: core.ProjectBundleSnapshot{
				Bundle: store.LocalBundle("/home/dev/project"),
				Identities: map[string]core.RepositoryIdentity{
					"project": core.RepositoryIdentityLocal{Root: "/home/dev/project"},
				},
				NetworkSources:   map[string]core.NetworkGitSource{},
				PlainDirectories: nil,
			},
			source: fixtureNetworkSource(),
			retire: retire,
		}))

		requireRestored := func(label string, record *core.SessionRecord) {
			t.Helper()
			if !reflect.DeepEqual(record.ProjectDirectory, previous.ProjectDirectory) {
				t.Fatalf("%s: project directory = %v, want %v", label, record.ProjectDirectory, previous.ProjectDirectory)
			}
			if !reflect.DeepEqual(record.ManagedWorktree, previous.ManagedWorktree) {
				t.Fatalf("%s: managed worktree = %+v, want %+v", label, record.ManagedWorktree, previous.ManagedWorktree)
			}
			if record.BundleID != previous.BundleID {
				t.Fatalf("%s: bundle id = %q, want %q", label, record.BundleID, previous.BundleID)
			}
			if !reflect.DeepEqual(record.Project, previous.Project) {
				t.Fatalf("%s: project = %+v, want %+v", label, record.Project, previous.Project)
			}
		}

		cleaned := converted
		_ = worktreeTestsApplyFailedResumeRollback(&cleaned, &previous, "podman is unavailable", nil)
		requireRestored("cleaned", &cleaned)

		// Even when the leftover target could not be removed, the record must
		// describe the checkout it still owns.
		stranded := converted
		cleanupError := "podman rm failed"
		_ = worktreeTestsApplyFailedResumeRollback(&stranded, &previous, "podman is unavailable", &cleanupError)
		if stranded.State != core.SessionStateError {
			t.Fatalf("state = %q, want error", stranded.State)
		}
		requireRestored("stranded", &stranded)
	})
}

func TestCancelledNewSessionCleanupRemovesManagedWorktreeAndBranch(t *testing.T) {
	checkpointTestsSkipOnWindows(t, worktreeTestsWindowsIgnore)
	if !checkpointTestsInChild(t, "MJ_TEST_CANCELLED_CHECKOUT", func(test *targets.IsolatedTest, root string) {
		test.IsolatedStore(root)
	}) {
		return
	}
	installIsolatedWriter(t)
	repository := CommittedRepository(t)
	sessionID := worktreeTestsSessionID
	worktree := core.ManagedWorktree{
		Kind:                   core.ManagedCheckoutKindWorktree,
		SourceProjectDirectory: repository,
		SourceRepository:       repository,
		WorktreeRoot:           filepath.Join(repository, ".mj/worktrees", sessionID),
		Branch:                 "mj/" + sessionID,
		Target:                 core.ManagedWorktreeTargetLocal{},
		BaseCommit:             nil,
	}
	requireNoError(t, createManagedWorktree(core.ProcessExecutor{}, &worktree, nil, primaryCheckoutRequirementClean))

	session := store.CheckpointTestSession(sessionID)
	session.ProjectDirectory = &worktree.WorktreeRoot
	recorded := worktree
	session.ManagedWorktree = &recorded
	state := worktreeTestsStateWith(sessionID, session)
	state.EnvironmentOwners.Insert(sessionID, sessionID)
	controller := Controller{Config: core.DefaultConfig(), State: state}
	requireNoError(t, store.SaveSession(controller.State.Sessions.GetShared(sessionID)))
	cancelled := new(atomic.Bool)
	cancelled.Store(true)
	executor := core.NewCancellableProcessExecutor(cancelled)
	if !executor.CancellationRequested() {
		t.Fatal("the executor does not report its cancellation")
	}

	// The lifecycle owner supplies a fresh cleanup budget after cancellation.
	// An exhausted cleanup budget must not be reset inside checkout removal.
	expired := core.CancellableProcessExecutorWithTimeout(0)
	err := store.WorkerTestScope(context.Background(), sessionID, func(ctx context.Context) error {
		return controller.cleanupNewSessionWorktreeAfterFailure(ctx, sessionID, expired)
	})
	if err == nil {
		t.Fatal("cleaning up with an exhausted budget succeeded")
	}
	if !worktreeTestsExists(worktree.WorktreeRoot) {
		t.Fatal("the worktree was removed with an exhausted budget")
	}
	cleanupExecutor := FailedLaunchCleanupExecutor()

	err = store.WorkerTestScope(context.Background(), sessionID, func(ctx context.Context) error {
		return controller.cleanupNewSessionWorktreeAfterFailure(ctx, sessionID, cleanupExecutor)
	})
	requireNoError(t, err)

	if worktreeTestsExists(worktree.WorktreeRoot) {
		t.Fatal("the worktree was not removed")
	}
	if worktreeTestsExists(filepath.Join(repository, ".mj")) {
		t.Fatal(".mj was not removed")
	}
	if branchExists(repository, worktree.Branch) {
		t.Fatal("the session branch was not deleted")
	}
}

func TestManagedRawWorktreeRefusesDirtyPrimaryAndSkipsExistingWorktree(t *testing.T) {
	repository := CommittedRepository(t)
	requireNoError(t, os.WriteFile(filepath.Join(repository, "dirty.txt"), []byte("dirty\n"), 0o666))
	target := core.ManagedWorktreeTargetLocal{}
	inspection, err := inspectRawProject(core.ProcessExecutor{}, target, repository)
	requireNoError(t, err)
	sessionID := "fedcba9876543210fedcba9876543210"
	managed := core.ManagedWorktree{
		Kind:                   core.ManagedCheckoutKindWorktree,
		SourceProjectDirectory: inspection.sourceProjectDirectory,
		SourceRepository:       inspection.sourceRepository,
		WorktreeRoot:           filepath.Join(repository, ".mj/worktrees", sessionID),
		Branch:                 "mj/" + sessionID,
		Target:                 target,
		BaseCommit:             nil,
	}
	err = createManagedWorktree(core.ProcessExecutor{}, &managed, nil, primaryCheckoutRequirementClean)
	requireErrorContains(t, err, "uncommitted changes")
	if worktreeTestsExists(managed.WorktreeRoot) {
		t.Fatal("the worktree was created beside a dirty primary checkout")
	}

	requireNoError(t, os.Remove(filepath.Join(repository, "dirty.txt")))
	existing := filepath.Join(repository, "existing-worktree")
	store.TestGit(repository, []string{"worktree", "add", "--detach", existing, "HEAD"})
	linked, err := inspectRawProject(core.ProcessExecutor{}, target, existing)
	requireNoError(t, err)
	if linked.primaryCheckout {
		t.Fatal("a linked worktree is recognized as the primary checkout")
	}
}

func TestARemoteRawProjectIsInspectedInOneSSHCommand(t *testing.T) {
	checkpointTestsRequireUnix(t)
	origin := CommittedRepository(t)
	root := t.TempDir()
	clone := filepath.Join(root, "user's clone")
	store.TestGit(root, []string{"clone", "-q", origin, clone})
	target := core.ManagedWorktreeTargetSsh{Destination: "builder", SSHArgs: []string{"-o", "BatchMode=yes"}}
	inspect := func(directory string) (rawProjectInspection, error) {
		t.Helper()
		var commands atomic.Int64
		// Runs what ssh would hand the remote login shell, on this machine.
		executor := &ctlTestExecutor{}
		executor.execute = func(command *core.CommandSpec) (core.CommandOutput, error) {
			commands.Add(1)
			if command.Program != "ssh" {
				t.Errorf("program = %q, want ssh", command.Program)
			}
			shell := core.NewCommandSpec("sh", []string{"-c", command.Args[len(command.Args)-1]})
			return core.ProcessExecutor{}.Execute(&shell)
		}
		inspection, err := inspectRawProject(executor, target, directory)
		if got := commands.Load(); got != 1 {
			t.Fatalf("%s: %d ssh commands, want 1", directory, got)
		}
		return inspection, err
	}
	// A branch with an upstream, asked from a subdirectory.
	branch := store.TestGit(clone, []string{"branch", "--show-current"})
	inspection, err := inspect(filepath.Join(clone, "nested"))
	requireNoError(t, err)
	if inspection.upstream == nil || *inspection.upstream != "origin/"+branch {
		t.Fatalf("upstream = %v, want origin/%s", inspection.upstream, branch)
	}
	worktreeTestsRequirePath(t, inspection.sourceProjectDirectory, filepath.Join(inspection.sourceRepository, "nested"), "source project directory")
	if name, ok := core.HostPathFileName(inspection.sourceRepository); !ok || name != "user's clone" {
		t.Fatalf("source repository = %q, want a directory named user's clone", inspection.sourceRepository)
	}
	if !inspection.primaryCheckout {
		t.Fatal("the clone is not recognized as the primary checkout")
	}
	// A branch without an upstream.
	store.TestGit(clone, []string{"switch", "-q", "-c", "local-only"})
	inspection, err = inspect(clone)
	requireNoError(t, err)
	if inspection.upstream != nil {
		t.Fatalf("upstream = %q, want none", *inspection.upstream)
	}
	// A detached HEAD has no branch, and so no upstream to ask for.
	store.TestGit(clone, []string{"switch", "-q", "--detach"})
	inspection, err = inspect(clone)
	requireNoError(t, err)
	if inspection.upstream != nil {
		t.Fatalf("upstream = %q, want none", *inspection.upstream)
	}
	// A linked worktree shares its Git directory with the primary checkout.
	linked := filepath.Join(root, "linked")
	store.TestGit(clone, []string{"worktree", "add", "-q", "--detach", linked})
	inspection, err = inspect(linked)
	requireNoError(t, err)
	if inspection.primaryCheckout {
		t.Fatal("a linked worktree is recognized as the primary checkout")
	}
	// A directory outside any repository fails with Git's own words.
	outside := filepath.Join(root, "outside")
	requireNoError(t, os.Mkdir(outside, 0o777))
	_, err = inspect(outside)
	requireErrorContains(t, err, "resolve raw project repository root failed with status 128")
}

func TestManagedWorktreePreflightPreservesCollidingBranchAndDirectory(t *testing.T) {
	repository := CommittedRepository(t)
	sessionID := "abcdef0123456789abcdef0123456789"
	branch := "mj/" + sessionID
	store.TestGit(repository, []string{"branch", branch})
	worktree := core.ManagedWorktree{
		Kind:                   core.ManagedCheckoutKindWorktree,
		SourceProjectDirectory: repository,
		SourceRepository:       repository,
		WorktreeRoot:           filepath.Join(repository, ".mj/worktrees", sessionID),
		Branch:                 branch,
		Target:                 core.ManagedWorktreeTargetLocal{},
		BaseCommit:             nil,
	}

	err := ensureManagedWorktreeAvailable(core.ProcessExecutor{}, &worktree)
	requireErrorContains(t, err, "branch already exists")
	if store.TestGit(repository, []string{"show-ref", "--verify", "refs/heads/" + branch}) == "" {
		t.Fatal("the colliding branch is gone")
	}
	requireNoError(t, os.MkdirAll(worktree.WorktreeRoot, 0o777))
	err = ensureManagedWorktreeAvailable(core.ProcessExecutor{}, &worktree)
	requireErrorContains(t, err, "path already exists")
	if !worktreeTestsIsDir(worktree.WorktreeRoot) {
		t.Fatal("the colliding directory is gone")
	}
}

func TestManagedWorktreeSSHCommandsPreserveHostilePathBoundaries(t *testing.T) {
	target := core.ManagedWorktreeTargetSsh{Destination: "builder", SSHArgs: []string{"-o", "BatchMode=yes"}}
	command := managedGitCommand(
		core.SshTrafficClassControl,
		target,
		"/srv/project with ' quote",
		[]string{"worktree", "prune"},
		"prune test",
	)
	if command.Program != "ssh" {
		t.Fatalf("program = %q, want ssh", command.Program)
	}
	if !slices.Equal(command.Args[:2], []string{"-o", "BatchMode=yes"}) {
		t.Fatalf("args start with %q", command.Args[:2])
	}
	// Connection-sharing options may sit between the target's own args and
	// the destination; the destination and quoted remote command stay last.
	if got := command.Args[len(command.Args)-2]; got != "builder" {
		t.Fatalf("destination = %q, want builder", got)
	}
	want := `'git' '-C' '/srv/project with '\'' quote' 'worktree' 'prune'`
	if got := targets.UnwrappedRemoteLine(command.Args[len(command.Args)-1]); got != want {
		t.Fatalf("remote command = %q, want %q", got, want)
	}
}

func TestArchiveRecognizesOnlyTheSessionWorktreeAndBranch(t *testing.T) {
	checkpointTestsSkipOnWindows(t, "#1292: local managed worktrees require POSIX paths")
	repository := CommittedRepository(t)
	path := filepath.Join(t.TempDir(), "repository with trailing space ")
	requireNoError(t, os.Rename(repository, path))
	session := ManagedWorktreeSession(path, worktreeTestsSessionID)
	worktree := session.ManagedWorktree
	has, err := archiveHasSessionCheckout(core.ProcessExecutor{}, worktree)
	requireNoError(t, err)
	if !has {
		t.Fatal("the session worktree on its branch is not recognized")
	}
	store.TestGit(worktree.WorktreeRoot, []string{"checkout", "--detach"})
	has, err = archiveHasSessionCheckout(core.ProcessExecutor{}, worktree)
	requireNoError(t, err)
	if has {
		t.Fatal("a detached worktree is recognized as the session checkout")
	}
}

func TestArchivingDeletesABranchAnotherBranchContains(t *testing.T) {
	checkpointTestsSkipOnWindows(t, worktreeTestsWindowsIgnore)
	repository := CommittedRepository(t)
	session := ManagedWorktreeSession(repository, worktreeTestsSessionID)
	worktree := session.ManagedWorktree
	commitOnSessionBranch(worktree)
	store.TestGit(repository, []string{"merge", "--no-ff", "-m", "merge session", worktree.Branch})

	requireNoError(t, cleanupUnstartedCheckout(core.ProcessExecutor{}, worktree, BranchDispositionDeleteIfMerged))

	if branchExists(repository, worktree.Branch) {
		t.Fatal("master contains every commit on the branch, so archiving may delete it")
	}
}

func TestArchivingKeepsABranchHoldingUnmergedCommits(t *testing.T) {
	checkpointTestsSkipOnWindows(t, worktreeTestsWindowsIgnore)
	repository := CommittedRepository(t)
	session := ManagedWorktreeSession(repository, worktreeTestsSessionID)
	worktree := session.ManagedWorktree
	commitOnSessionBranch(worktree)

	requireNoError(t, cleanupUnstartedCheckout(core.ProcessExecutor{}, worktree, BranchDispositionDeleteIfMerged))

	if !branchExists(repository, worktree.Branch) {
		t.Fatal("the branch holds work no other branch has, so archiving must keep it")
	}
}

func TestArchivingKeepsABranchOnlyAnotherSessionBranchContains(t *testing.T) {
	checkpointTestsSkipOnWindows(t, worktreeTestsWindowsIgnore)
	repository := CommittedRepository(t)
	session := ManagedWorktreeSession(repository, worktreeTestsSessionID)
	worktree := session.ManagedWorktree
	commitOnSessionBranch(worktree)
	// A sibling session branched from this one holds the same commits, but it
	// is just as disposable, so it proves nothing about the work surviving.
	store.TestGit(repository, []string{"branch", "mj/fedcba9876543210fedcba9876543210", worktree.Branch})

	requireNoError(t, cleanupUnstartedCheckout(core.ProcessExecutor{}, worktree, BranchDispositionDeleteIfMerged))

	if !branchExists(repository, worktree.Branch) {
		t.Fatal("only another session branch contains these commits, so archiving must keep it")
	}
}

func TestRawCheckoutInspectionUsesRecordedAccessAfterTemplateRemoval(t *testing.T) {
	executor := &ctlTestExecutor{}
	executor.execute = func(command *core.CommandSpec) (core.CommandOutput, error) {
		if command.Program != "ssh" {
			t.Errorf("program = %q, want ssh", command.Program)
		}
		if !slices.Contains(command.Args, "builder@original.test") {
			t.Errorf("args = %q, want builder@original.test among them", command.Args)
		}
		return core.CommandOutput{Status: 0, Stdout: []byte("recorded-value\n"), Stderr: []byte{}}, nil
	}
	template, err := core.UnmarshalTargetTemplateJSON([]byte(
		`{"kind":"ssh-bare","host":"original.test","user":"builder","permissions":"yolo","workspace_prefix":"workspaces"}`,
	))
	requireNoError(t, err)
	session := store.CheckpointTestSession("raw-access")
	runtime := core.TargetRuntimeSettingsFromTemplate(template)
	session.TargetRuntime = &runtime
	config := core.DefaultConfig()
	position, err := rawCheckoutPosition(&session, &config, "/project", executor)
	requireNoError(t, err)
	if position.headCommit != "recorded-value" {
		t.Fatalf("head commit = %q, want recorded-value", position.headCommit)
	}
}
