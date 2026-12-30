// The tests of mj-controller/src/controller/worktree/tests.rs, lines 2118-3240
// (group C: managed raw worktrees, conversions between a checkout and a bundle
// workspace, remote inspection, archive recovery of session branches).

package controller

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

const wtcSessionID = "0123456789abcdef0123456789abcdef"

// wtcExists is Rust's `Path::exists`: it follows links.
func wtcExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func wtcIsDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

func wtcIsFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

// wtcCanonical is Rust's `Path::canonicalize().unwrap()`.
func wtcCanonical(t *testing.T, path string) string {
	t.Helper()
	canonical, err := core.Canonicalize(path)
	requireNoError(t, err)
	return canonical
}

// wtcRequirePath compares two paths as Rust's `PathBuf ==` does.
func wtcRequirePath(t *testing.T, got string, want string, what string) {
	t.Helper()
	if !core.HostPathEqual(got, want) {
		t.Fatalf("%s = %q, want %q", what, got, want)
	}
}

// wtcApplyFailedResumeRollback is the `#[cfg(test)]`
// apply_failed_resume_rollback of resume.rs.
func wtcApplyFailedResumeRollback(current *core.SessionRecord, previous *core.SessionRecord, originalError string, cleanupError *string) error {
	currentOwnsManagedCheckout := current.RecordCheckout().ManagedWorktree() != nil
	return applyFailedResumeRollbackWithOwnership(current, previous, currentOwnsManagedCheckout, originalError, cleanupError, false)
}

// wtcStateWith is `State { sessions: [(id, session)], ..default }`.
func wtcStateWith(sessionID string, session core.SessionRecord) core.StateState {
	state := core.NewStateState()
	state.Sessions.Insert(sessionID, session)
	return state
}

func wtcBareRepository(t *testing.T) string {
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
	repository := CommittedRepository(t)
	remote := wtcBareRepository(t)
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
	wtcRequirePath(t, inspection.sourceProjectDirectory, filepath.Join(wtcCanonical(t, repository), "nested"), "source project directory")

	sessionID := wtcSessionID
	worktree := core.ManagedWorktree{
		Kind:                   core.ManagedCheckoutKindWorktree,
		SourceProjectDirectory: inspection.sourceProjectDirectory,
		SourceRepository:       inspection.sourceRepository,
		WorktreeRoot:           filepath.Join(repository, ".mj/worktrees", sessionID),
		Branch:                 "mj/" + sessionID,
		Target:                 target,
		BaseCommit:             nil,
	}
	requireNoError(t, createManagedWorktree(core.ProcessExecutor{}, &worktree, inspection.upstream, primaryCheckoutRequirementClean, nil))
	if !wtcIsFile(filepath.Join(worktree.WorktreeRoot, "nested/file.txt")) {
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
	if wtcExists(worktree.WorktreeRoot) {
		t.Fatal("the worktree was not removed")
	}
	// Another session can be about to create its checkout there.
	if !wtcExists(filepath.Join(repository, ".mj/worktrees")) {
		t.Fatal("the shared .mj/worktrees directory was removed")
	}
	if branchExists(repository, worktree.Branch) {
		t.Fatal("the session branch was not deleted")
	}
}

func TestRetiredWorktreeCanBeRecreatedFromItsRetainedBranch(t *testing.T) {
	repository := CommittedRepository(t)
	session := ManagedWorktreeSession(repository, wtcSessionID)
	worktree := session.ManagedWorktree
	// The checkout is dirty by design: its dirty state moved into the target.
	requireNoError(t, os.WriteFile(filepath.Join(worktree.WorktreeRoot, "dirty.txt"), []byte("session\n"), 0o666))

	requireNoError(t, cleanupUnstartedCheckout(core.ProcessExecutor{}, worktree, BranchDispositionKeep))

	if wtcExists(worktree.WorktreeRoot) {
		t.Fatal("the worktree was not removed")
	}
	// Another session can be about to create its checkout there.
	if !wtcExists(filepath.Join(repository, ".mj/worktrees")) {
		t.Fatal("the shared .mj/worktrees directory was removed")
	}
	if !branchExists(repository, worktree.Branch) {
		t.Fatal("the session branch must survive: later checkpoints are deltas against it")
	}

	restored, err := restoreManagedWorktree(core.ProcessExecutor{}, wtcSessionID, worktree, nil)
	requireNoError(t, err)
	if !restored {
		t.Fatal("the first restore did not recreate the checkout")
	}
	if !wtcIsFile(filepath.Join(worktree.WorktreeRoot, "nested/file.txt")) {
		t.Fatal("the restored worktree does not hold nested/file.txt")
	}
	restored, err = restoreManagedWorktree(core.ProcessExecutor{}, wtcSessionID, worktree, nil)
	requireNoError(t, err)
	if restored {
		t.Fatal("the second restore recreated an existing checkout")
	}
}

func TestMoveBackToADeletedLocalWorktree(t *testing.T) {
	checkMoveBackToADeletedWorktree(t, "local-bare")
}

func checkMoveBackToADeletedWorktree(t *testing.T, targetID string) {
	t.Helper()
	repo := CommittedRepository(t)
	store.TestGit(repo, []string{"remote", "add", "origin", "https://example.invalid/test.git"})
	// Force Git to pick a different registration name for the session.
	other := filepath.Join(t.TempDir(), wtcSessionID)
	store.TestGit(repo, []string{"worktree", "add", "-b", "other", other})
	w := ManagedWorktreeSession(repo, wtcSessionID).ManagedWorktree
	config := ResumeCompatibilityConfig()
	config.Bundles["project"] = store.LocalBundle(repo)
	session := store.CheckpointTestSession(wtcSessionID)
	controller := Controller{Config: config, State: wtcStateWith(session.ID, session)}
	executor := core.ProcessExecutor{}
	plan := func() (workspaceToRawConversion, error) {
		return controller.planWorkspaceToRaw(&session, targetID, false, executor)
	}
	_, err := plan()
	requireErrorContains(t, err, "already exists")
	requireNoError(t, os.RemoveAll(w.WorktreeRoot))
	if runtime.GOOS != "windows" {
		requireNoError(t, os.Symlink("missing", w.WorktreeRoot))
		_, err = plan()
		requireErrorContains(t, err, "already exists")
		requireNoError(t, os.Remove(w.WorktreeRoot))
	}

	// Another holder still blocks the return, even if it too is missing.
	store.TestGit(other, []string{"checkout", "--ignore-other-worktrees", w.Branch})
	_, err = plan()
	requireErrorContains(t, err, "still checked out")
	requireNoError(t, os.RemoveAll(other))
	_, err = plan()
	requireErrorContains(t, err, "still checked out")
	store.TestGit(repo, []string{"worktree", "remove", other})

	list := func() string { return store.TestGit(repo, []string{"worktree", "list", "--porcelain"}) }
	before := list()
	refs := store.TestGit(repo, []string{"show-ref"})
	conversion, err := plan()
	requireNoError(t, err)
	if !conversion.reuseExistingBranch || list() != before || store.TestGit(repo, []string{"show-ref"}) != refs {
		t.Fatal("planning the move must reuse the branch and leave registrations and refs intact")
	}
	restored, err := restoreManagedWorktree(executor, session.ID, &conversion.worktree, nil)
	requireNoError(t, err)
	if !restored || store.TestGit(w.WorktreeRoot, []string{"symbolic-ref", "--short", "HEAD"}) != w.Branch {
		t.Fatal("the move did not recreate the session worktree on its branch")
	}
}

func TestADeletedLocalWorktreeIsRecreatedWithoutTouchingOthers(t *testing.T) {
	checkRecreatingADeletedWorktree(t, core.ManagedWorktreeTargetLocal{})
}

// checkRecreatingADeletedWorktree deletes a session's worktree by hand, so Git
// still has it registered on its branch.
func checkRecreatingADeletedWorktree(t *testing.T, target core.ManagedWorktreeTarget) {
	t.Helper()
	library := CommittedRepository(t)
	repository := filepath.Join(t.TempDir(), "my project")
	requireNoError(t, os.Rename(CommittedRepository(t), repository))
	// Git names the submodules' place with symlinks resolved, and macOS's
	// temporary directory is below one.
	repository = wtcCanonical(t, repository)
	worktree := *ManagedWorktreeSession(repository, wtcSessionID).ManagedWorktree
	worktree.Target = target
	// Only its place tells this worktree from the session's.
	other := filepath.Join(t.TempDir(), wtcSessionID)
	store.TestGit(repository, []string{"worktree", "add", "-b", "other", other})
	requireNoError(t, os.RemoveAll(other))

	// The submodule has a commit that is nowhere else.
	store.TestGit(worktree.WorktreeRoot, []string{"-c", "protocol.file.allow=always", "submodule", "add", library, "vendor/library"})
	submodule := filepath.Join(worktree.WorktreeRoot, "vendor/library")
	store.TestGit(submodule, []string{"-c", "user.name=Hel Tests", "-c", "user.email=hel@example.invalid", "commit", "--allow-empty", "-m", "unpushed"})
	unpushed := store.TestGit(submodule, []string{"rev-parse", "HEAD"})
	store.TestGit(worktree.WorktreeRoot, []string{"checkout", "--detach"})
	store.TestGit(worktree.WorktreeRoot, []string{"commit", "--allow-empty", "-m", "detached"})
	detached := store.TestGit(worktree.WorktreeRoot, []string{"rev-parse", "HEAD"})
	submodules := filepath.Dir(filepath.Dir(store.TestGit(submodule, []string{"rev-parse", "--absolute-git-dir"})))
	store.TestGit(repository, []string{"worktree", "lock", worktree.WorktreeRoot})

	// An intact checkout keeps its registration.
	requireNoError(t, unregisterMissingWorktree(core.ProcessExecutor{}, wtcSessionID, &worktree))
	if got := store.TestGit(worktree.WorktreeRoot, []string{"rev-parse", "HEAD"}); got != detached {
		t.Fatalf("the intact worktree is at %s, want %s", got, detached)
	}
	requireNoError(t, os.RemoveAll(worktree.WorktreeRoot))

	// Each refusal prints a command that clears the way for the next attempt,
	// so it is not final. Its words reach every client and name no path; the
	// daemon log has the paths.
	ssh := targets.ManagedTargetSSH(target)
	refusedUntil := func(command string) (string, string) {
		t.Helper()
		_, err := restoreManagedWorktree(core.ProcessExecutor{}, wtcSessionID, &worktree, nil)
		refusal, ok := core.RefusalOf(err)
		if !ok || refusal.IsFinal() {
			t.Fatalf("want a refusal that a later Resume can get past, got final=%v: %v", refusal.IsFinal(), err)
		}
		words := refusal.Message()
		if !strings.Contains(words, "`git worktree "+command+" .mj/worktrees/"+wtcSessionID+"`") {
			t.Fatalf("the refusal does not print the %s command: %s", command, words)
		}
		// The log lines that name the paths are one command away.
		if trace := "`" + core.MjCommand("trace --session "+wtcSessionID) + "`"; !strings.Contains(words, trace) {
			t.Fatalf("the refusal does not point at %s: %s", trace, words)
		}
		// A host name is not private; the SSH login is.
		private := []string{repository, worktree.WorktreeRoot, submodules, "again", "@"}
		if ssh != nil {
			if host := "On " + core.SSHHostName(ssh.Destination) + ","; !strings.Contains(words, host) {
				t.Fatalf("the refusal does not name the host with %q: %s", host, words)
			}
			private = append(private, ssh.Destination)
		}
		for _, text := range private {
			if strings.Contains(filepath.ToSlash(words), filepath.ToSlash(text)) {
				t.Fatalf("the refusal's words name %q: %s", text, words)
			}
		}
		log := strings.Join(core.ErrorChain(err), ": ")
		logged := []string{repository, worktree.WorktreeRoot}
		if ssh != nil {
			logged = append(logged, ssh.Destination)
		}
		for _, text := range logged {
			if !strings.Contains(log, text) {
				t.Fatalf("the daemon log does not name %s: %s", text, log)
			}
		}
		return words, log
	}
	refusedUntil("unlock")
	store.TestGit(repository, []string{"worktree", "unlock", ".mj/worktrees/" + wtcSessionID})
	words, log := refusedUntil("remove")
	if !strings.Contains(filepath.ToSlash(log), filepath.ToSlash(submodules)) {
		t.Fatalf("the daemon log does not name %s: %s", submodules, log)
	}
	if place := "`worktrees/" + filepath.Base(filepath.Dir(submodules)) + "/modules`"; !strings.Contains(words, place) {
		t.Fatalf("the refusal does not say the repositories are in %s: %s", place, words)
	}
	if got := store.TestGit(repository, []string{"--git-dir=" + filepath.Join(submodules, "vendor/library"), "--work-tree=.", "log", "-1", "--format=%H"}); got != unpushed {
		t.Fatalf("the submodule's repository is at %s, want the unpushed commit %s", got, unpushed)
	}
	store.TestGit(repository, []string{"worktree", "remove", ".mj/worktrees/" + wtcSessionID})

	// Without submodules nothing is refused, and a commit on no branch is kept.
	recoveryRefs := "refs/mj/recovery/" + wtcSessionID + "/"
	for range 2 {
		restored, err := restoreManagedWorktree(core.ProcessExecutor{}, wtcSessionID, &worktree, nil)
		requireNoError(t, err)
		if !restored || !wtcIsFile(filepath.Join(worktree.WorktreeRoot, "nested/file.txt")) {
			t.Fatal("the worktree was not recreated")
		}
		store.TestGit(repository, []string{"gc", "--quiet", "--prune=now"})
		store.TestGit(repository, []string{"log", "-1", recoveryRefs + detached})
		store.TestGit(worktree.WorktreeRoot, []string{"checkout", "--detach"})
		store.TestGit(worktree.WorktreeRoot, []string{"commit", "--allow-empty", "-m", "detached"})
		detached = store.TestGit(worktree.WorktreeRoot, []string{"rev-parse", "HEAD"})
		requireNoError(t, os.RemoveAll(worktree.WorktreeRoot))
	}
	if registered := store.TestGit(repository, []string{"worktree", "list", "--porcelain"}); !strings.Contains(registered, "branch refs/heads/other") {
		t.Fatalf("the user's missing worktree was unregistered:\n%s", registered)
	}

	// The branch now belongs to a live worktree of the user.
	store.TestGit(repository, []string{"worktree", "remove", worktree.WorktreeRoot})
	live := filepath.Join(t.TempDir(), "live")
	store.TestGit(repository, []string{"worktree", "add", live, worktree.Branch})
	if _, err := restoreManagedWorktree(core.ProcessExecutor{}, wtcSessionID, &worktree, nil); err == nil {
		t.Fatal("the branch of a live worktree was taken")
	}
	if got := store.TestGit(live, []string{"symbolic-ref", "--short", "HEAD"}); got != worktree.Branch {
		t.Fatalf("live worktree is on %q, want %q", got, worktree.Branch)
	}
}

func TestTearingDownADeletedLocalWorktreeKeepsItsSubmoduleRepositories(t *testing.T) {
	checkTearingDownADeletedWorktreeKeepsItsSubmoduleRepositories(t, core.ManagedWorktreeTargetLocal{})
}

// Suspend, Delete and the other teardowns of a session whose worktree was
// deleted by hand keep the repositories of its submodules, which Git keeps in
// the worktree's registration, and still finish.
func checkTearingDownADeletedWorktreeKeepsItsSubmoduleRepositories(t *testing.T, target core.ManagedWorktreeTarget) {
	t.Helper()
	library := CommittedRepository(t)
	repository := CommittedRepository(t)
	// Make Git suffix the registration name independently of the checkout.
	store.TestGit(repository, []string{"worktree", "add", "-b", "other", filepath.Join(t.TempDir(), wtcSessionID)})
	worktree := *ManagedWorktreeSession(repository, wtcSessionID).ManagedWorktree
	worktree.Target = target
	store.TestGit(worktree.WorktreeRoot, []string{"-c", "protocol.file.allow=always", "submodule", "add", library, "vendor/library"})
	submodule := filepath.Join(worktree.WorktreeRoot, "vendor/library")
	store.TestGit(submodule, []string{"-c", "user.name=Hel Tests", "-c", "user.email=hel@example.invalid", "commit", "--allow-empty", "-m", "unpushed"})
	unpushed := store.TestGit(submodule, []string{"rev-parse", "HEAD"})
	gitDir := store.TestGit(submodule, []string{"rev-parse", "--absolute-git-dir"})
	admin := filepath.Base(store.TestGit(worktree.WorktreeRoot, []string{"rev-parse", "--absolute-git-dir"}))
	store.TestGit(repository, []string{"worktree", "lock", worktree.WorktreeRoot})
	requireNoError(t, os.RemoveAll(worktree.WorktreeRoot))

	// Archiving runs the branch cleanup again after the environment is gone.
	// The session branch is merged: main contains it.
	for _, branch := range []BranchDisposition{BranchDispositionDelete, BranchDispositionDeleteIfMerged} {
		locked := branch == BranchDispositionDelete
		if !locked {
			store.TestGit(repository, []string{"worktree", "unlock", worktree.WorktreeRoot})
		}
		var notices []l10n.Message
		executor := core.ProcessExecutor{}
		executor.OnNotice = func(words l10n.Message) { notices = append(notices, words) }
		present, err := removeManagedWorktreeCheckout(executor, &worktree)
		requireNoError(t, err)
		if !present {
			t.Fatal("the source repository was reported gone")
		}
		requireNoError(t, cleanupManagedWorktreeBranch(core.ProcessExecutor{}, &worktree, branch))
		if len(notices) != 1 {
			t.Errorf("locked=%v: want one kept registration notice, got %v", locked, notices)
			continue
		}
		for language, risk := range map[l10n.Language]string{
			"en":    "unpushed commits or stashes",
			"es":    "commits sin enviar o stashes",
			"fr":    "commits non poussés ou des stashes",
			"pt-BR": "commits não enviados ou stashes",
		} {
			text := notices[0].In(l10n.For(language))
			for _, want := range []string{risk, "worktrees/" + admin, "git rev-parse --git-common-dir", "git worktree remove .mj/worktrees/" + wtcSessionID, core.MjCommand("trace --session " + wtcSessionID)} {
				if !strings.Contains(text, want) {
					t.Errorf("%s: missing %q in %q", language, want, text)
				}
			}
			if strings.Contains(text, "git worktree unlock .mj/worktrees/"+wtcSessionID) != locked || strings.Contains(text, repository) || strings.Contains(text, "@") {
				t.Errorf("locked=%v: wrong commands or private details in %q", locked, text)
			}
			if ssh := targets.ManagedTargetSSH(target); ssh != nil && !strings.Contains(text, core.SSHHostName(ssh.Destination)) {
				t.Errorf("missing SSH host in %q", text)
			}
		}
	}
	if !wtcIsDir(gitDir) {
		t.Fatalf("the submodule's repository with the unpushed commit %s was deleted", unpushed)
	}
	if got := store.TestGit(repository, []string{"--git-dir=" + gitDir, "--work-tree=.", "log", "-1", "--format=%H"}); got != unpushed {
		t.Fatalf("the submodule's repository is at %s, want the unpushed commit %s", got, unpushed)
	}
	if !branchExists(repository, worktree.Branch) {
		t.Fatal("the branch of the kept registration was deleted")
	}
	// Resume still says where the repositories are.
	_, err := restoreManagedWorktree(core.ProcessExecutor{}, wtcSessionID, &worktree, nil)
	requireErrorContains(t, err, "`git worktree remove .mj/worktrees/"+wtcSessionID+"`")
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
	repository := CommittedRepository(t)
	addNetworkRemote(repository)
	sessionID := wtcSessionID
	session := ManagedWorktreeSession(repository, sessionID)
	worktree := session.ManagedWorktree

	conversion, err := planRawToWorkspace(&session, core.ProcessExecutor{})
	requireNoError(t, err)

	wtcRequirePath(t, conversion.checkout, worktree.WorktreeRoot, "conversion checkout")
	if conversion.repositoryID != "project" {
		t.Fatalf("repository id = %q, want project", conversion.repositoryID)
	}
	if conversion.retire == nil || !reflect.DeepEqual(*conversion.retire, *worktree) {
		t.Fatalf("retire = %+v, want %+v", conversion.retire, worktree)
	}
	// The archive names the session directory as the repository, and the
	// test bundle's accepted destination is the session directory.
	wtcRequirePath(t, conversion.destination, sessionID, "conversion destination")
}

func TestRawToWorkspaceKeepsTheAcceptedBundleAndAddsItsSource(t *testing.T) {
	checkout, _, _ := CheckoutWithNetworkRemote(t)
	canonical := wtcCanonical(t, checkout)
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
	wtcRequirePath(t, conversion.destination, "accepted/layout", "conversion destination")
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

	if conversion.source.Network.FetchURL != "https://github.com/acme/bifrost.git" {
		t.Fatalf("fetch url = %q", conversion.source.Network.FetchURL)
	}
	if conversion.repositoryID != "bifrost-source" {
		t.Fatalf("repository id = %q, want bifrost-source", conversion.repositoryID)
	}
	wtcRequirePath(t, conversion.destination, "accepted/layout", "conversion destination")
}

func TestAnUnmanagedConversionServesTheMainRepositoryBehindALinkedWorktree(t *testing.T) {
	repository := CommittedRepository(t)
	addNetworkRemote(repository)
	sessionID := wtcSessionID
	linked := ManagedWorktreeSession(repository, sessionID)
	checkout := linked.ManagedWorktree.WorktreeRoot
	session := store.CheckpointTestSession(sessionID)
	session.State = core.SessionStateStopped
	session.TargetTemplateID = "local-bare"
	session.ProjectDirectory = &checkout

	conversion, err := planRawToWorkspace(&session, core.ProcessExecutor{})
	requireNoError(t, err)

	wtcRequirePath(t, conversion.checkout, wtcCanonical(t, checkout), "conversion checkout")
	local := conversion.project.Bundle.Repositories[0].Local
	if local == nil {
		t.Fatal("the bundle repository has no local path")
	}
	wtcRequirePath(t, *local, wtcCanonical(t, repository), "bundle repository")
	if conversion.retire != nil {
		t.Fatalf("retire = %+v, want none", conversion.retire)
	}
}

// The recorded project directory may reach the checkout through a
// symlink, as the system temp directory does on macOS. Git reports
// canonical paths, so the whole-checkout rule must not compare across
// the two domains.
func TestAnUnmanagedConversionAcceptsACheckoutReachedThroughASymlink(t *testing.T) {
	repository := CommittedRepository(t)
	addNetworkRemote(repository)
	sessionID := wtcSessionID
	linked := ManagedWorktreeSession(repository, sessionID)
	checkout := linked.ManagedWorktree.WorktreeRoot
	symlink := filepath.Join(t.TempDir(), "checkout")
	requireNoError(t, core.InstallDirectoryLink(checkout, symlink))
	session := store.CheckpointTestSession(sessionID)
	session.State = core.SessionStateStopped
	session.TargetTemplateID = "local-bare"
	session.ProjectDirectory = &symlink

	conversion, err := planRawToWorkspace(&session, core.ProcessExecutor{})
	requireNoError(t, err)

	wtcRequirePath(t, conversion.checkout, wtcCanonical(t, checkout), "conversion checkout")
	local := conversion.project.Bundle.Repositories[0].Local
	if local == nil {
		t.Fatal("the bundle repository has no local path")
	}
	wtcRequirePath(t, *local, wtcCanonical(t, repository), "bundle repository")
	if conversion.retire != nil {
		t.Fatalf("retire = %+v, want none", conversion.retire)
	}
}

// A launch directory reached through a symlink (macOS temp directories)
// must still be recognized as the primary checkout, with the project root
// identity independent of the spelling.
func TestAPrimaryCheckoutIsRecognizedThroughASymlinkedDirectory(t *testing.T) {
	repository := CommittedRepository(t)
	symlink := filepath.Join(t.TempDir(), "checkout")
	requireNoError(t, core.InstallDirectoryLink(repository, symlink))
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
		wtcRequirePath(t, root, wtcCanonical(t, repository), "Git root")
	}
}

// A bare repository has no main working tree, even when it is stored in
// `.git`, so its worktree is the project root rather than the plain directory
// around the repository.
func TestAWorktreeOfABareDotGitRepositoryIsItsOwnProjectRoot(t *testing.T) {
	directory := t.TempDir()
	store.TestGit(directory, []string{"clone", "-q", "--bare", CommittedRepository(t), ".git"})
	worktree := filepath.Join(directory, "side")
	store.TestGit(filepath.Join(directory, ".git"), []string{"worktree", "add", "-q", "-b", "side", worktree})

	for _, selected := range []string{worktree, filepath.Join(worktree, "nested")} {
		root, found, err := resolveGitRoot(core.ManagedWorktreeTargetLocal{}, selected, core.ProcessExecutor{})
		requireNoError(t, err)
		if !found {
			t.Fatalf("%q has no Git root", selected)
		}
		wtcRequirePath(t, root, wtcCanonical(t, worktree), "Git root")
	}
}

func TestASessionLeavingItsTargetClaimsAWorktreeOfItsOwnRepository(t *testing.T) {
	repository := CommittedRepository(t)
	sessionID := wtcSessionID
	session := store.CheckpointTestSession(sessionID)
	session.State = core.SessionStateStopped
	session.BundleID = "project"
	config := ResumeCompatibilityConfig()
	config.Bundles["project"] = store.LocalBundle(repository)
	controller := Controller{Config: config, State: wtcStateWith(sessionID, session)}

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
	requireNoError(t, createManagedWorktree(core.ProcessExecutor{}, &conversion.worktree, nil, primaryCheckoutRequirementAny, nil))
	if !wtcIsDir(conversion.worktree.WorktreeRoot) {
		t.Fatal("the worktree was not created")
	}

	// A second attempt refuses rather than taking over a live worktree.
	_, err = controller.planWorkspaceToRaw(&session, "local-bare", false, core.ProcessExecutor{})
	requireErrorContains(t, err, "already exists")
}

func TestAReturnToLocalReusesItsRetainedBranchAndPreservesItsTip(t *testing.T) {
	repository := CommittedRepository(t)
	sessionID := wtcSessionID
	branch := "mj/" + sessionID
	originalTip := store.TestGit(repository, []string{"rev-parse", "HEAD"})
	store.TestGit(repository, []string{"branch", branch})
	config := ResumeCompatibilityConfig()
	config.Bundles["project"] = store.LocalBundle(repository)
	session := store.CheckpointTestSession(sessionID)
	controller := Controller{Config: config, State: wtcStateWith(sessionID, session)}

	conversion, err := controller.planWorkspaceToRaw(&session, "local-bare", false, core.ProcessExecutor{})
	requireNoError(t, err)

	if !conversion.reuseExistingBranch {
		t.Fatal("the retained branch was not reused")
	}
	if wtcExists(conversion.worktree.WorktreeRoot) {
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
	sessionID := wtcSessionID
	branch := "mj/" + sessionID
	store.TestGit(repository, []string{"branch", branch})
	elsewhere := filepath.Join(repository, "other-worktree")
	store.TestGit(repository, []string{"worktree", "add", elsewhere, branch})
	config := ResumeCompatibilityConfig()
	config.Bundles["project"] = store.LocalBundle(repository)
	session := store.CheckpointTestSession(sessionID)
	controller := Controller{Config: config, State: wtcStateWith(sessionID, session)}

	_, err := controller.planWorkspaceToRaw(&session, "local-bare", false, git231Executor{})

	requireErrorContains(t, err, "still checked out")
	if wtcExists(filepath.Join(repository, ".mj/worktrees", sessionID)) {
		t.Fatal("the planning created a worktree")
	}
	if got, want := store.TestGit(repository, []string{"rev-parse", branch}), store.TestGit(repository, []string{"rev-parse", "HEAD"}); got != want {
		t.Fatalf("branch tip = %q, want %q", got, want)
	}
}

func TestAFailedDepartureReturnsTheSessionToItsBundle(t *testing.T) {
	sessionID := wtcSessionID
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

	_ = wtcApplyFailedResumeRollback(&converted, &previous, "podman is unavailable", nil)

	if converted.ProjectDirectory != nil {
		t.Fatalf("project directory = %q, want none", *converted.ProjectDirectory)
	}
	if converted.ManagedWorktree != nil {
		t.Fatalf("managed worktree = %+v, want none", converted.ManagedWorktree)
	}
	if converted.BundleID != "project" {
		t.Fatalf("bundle id = %q, want project", converted.BundleID)
	}
}

func TestAFailedConversionReturnsTheSessionToItsCheckout(t *testing.T) {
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
		source: core.ResolvedGitSource{Network: fixtureNetworkSource()},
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
	_ = wtcApplyFailedResumeRollback(&cleaned, &previous, "podman is unavailable", nil)
	requireRestored("cleaned", &cleaned)

	// Even when the leftover target could not be removed, the record must
	// describe the checkout it still owns.
	stranded := converted
	cleanupError := "podman rm failed"
	_ = wtcApplyFailedResumeRollback(&stranded, &previous, "podman is unavailable", &cleanupError)
	if stranded.State != core.SessionStateError {
		t.Fatalf("state = %q, want error", stranded.State)
	}
	requireRestored("stranded", &stranded)
}

func TestCancelledNewSessionCleanupRemovesManagedWorktreeAndBranch(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !checkpointTestsInChild(t, "MJ_TEST_CANCELLED_CHECKOUT", func(test *targets.IsolatedTest, root string) {
		test.IsolatedStore(root)
	}) {
		return
	}
	installIsolatedWriter(t)
	repository := CommittedRepository(t)
	sessionID := wtcSessionID
	worktree := core.ManagedWorktree{
		Kind:                   core.ManagedCheckoutKindWorktree,
		SourceProjectDirectory: repository,
		SourceRepository:       repository,
		WorktreeRoot:           filepath.Join(repository, ".mj/worktrees", sessionID),
		Branch:                 "mj/" + sessionID,
		Target:                 core.ManagedWorktreeTargetLocal{},
		BaseCommit:             nil,
	}
	requireNoError(t, createManagedWorktree(core.ProcessExecutor{}, &worktree, nil, primaryCheckoutRequirementClean, nil))

	session := store.CheckpointTestSession(sessionID)
	session.ProjectDirectory = &worktree.WorktreeRoot
	recorded := worktree
	session.ManagedWorktree = &recorded
	state := wtcStateWith(sessionID, session)
	state.EnvironmentOwners.Insert(sessionID, sessionID)
	controller := Controller{Config: core.DefaultConfig(), State: state}
	requireNoError(t, store.SaveSession(controller.State.Sessions.GetShared(sessionID)))
	cancelled := new(atomic.Bool)
	cancelled.Store(true)
	executor := core.NewCancellableProcessExecutor(cancelled)
	if !executor.CancellationRequested() {
		t.Fatal("the executor does not report its cancellation")
	}

	// An exhausted cleanup budget must not be reset inside checkout removal.
	expired := core.CancellableProcessExecutorWithTimeout(0)
	err := store.WorkerTestScope(context.Background(), sessionID, func(ctx context.Context) error {
		return controller.cleanupNewSessionWorktreeAfterFailure(ctx, sessionID, expired)
	})
	if err == nil {
		t.Fatal("cleaning up with an exhausted budget succeeded")
	}
	if !wtcExists(worktree.WorktreeRoot) {
		t.Fatal("the worktree was removed with an exhausted budget")
	}
	err = store.WorkerTestScope(context.Background(), sessionID, func(ctx context.Context) error {
		return controller.cleanupNewSessionWorktreeAfterFailure(ctx, sessionID, core.ProcessExecutor{})
	})
	requireNoError(t, err)

	if wtcExists(worktree.WorktreeRoot) {
		t.Fatal("the worktree was not removed")
	}
	// Another session can be about to create its checkout there.
	if !wtcExists(filepath.Join(repository, ".mj/worktrees")) {
		t.Fatal("the shared .mj/worktrees directory was removed")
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
	err = createManagedWorktree(core.ProcessExecutor{}, &managed, nil, primaryCheckoutRequirementClean, nil)
	requireErrorContains(t, err, "uncommitted changes")
	if wtcExists(managed.WorktreeRoot) {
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

func TestCheckoutBranchIdentity(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	repo := t.TempDir()
	store.TestGit(repo, []string{"init", "--initial-branch=topic"})
	store.TestGit(repo, append(sourceOriginIdentity, "commit", "--allow-empty", "-m", "base"))
	store.TestGit(repo, []string{"tag", "topic"})
	executor := core.ProcessExecutor{}
	target := core.ManagedWorktreeTargetLocal{}
	session := RawSessionOn("localhost", repo)
	session.State = core.SessionStateRunning
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(t.TempDir(), session.ID)}
	config := worktreeTestsLocalBareConfig()
	config.Profiles[session.LastProfile] = core.NewHarnessProfile(session.HarnessKind, "/profile")
	controller := worktreeTestsController(config, session)

	checkPosition := func(want string) {
		t.Helper()
		position, err := readCheckoutPosition(executor, target, repo)
		requireNoError(t, err)
		if position.branch == nil {
			if want != "" {
				t.Errorf("missing branch, want %q", want)
			}
		} else if *position.branch != want || want == "" {
			t.Errorf("checkout branch = %q, want %q", *position.branch, want)
		}
	}
	checkContext := func(want string) {
		t.Helper()
		working, unread, err := controller.SessionWorkingContext(session.ID, executor)
		requireNoError(t, err)
		if unread || working.Branch != want {
			t.Errorf("working context branch = %q, unread = %v, want %q", working.Branch, unread, want)
		}
	}

	branch, start, err := managedCloneStartingBranch(executor, target, repo, nil, core.FixedGithubToken(nil))
	requireNoError(t, err)
	if branch != "topic" || start != "refs/heads/topic" {
		t.Errorf("clone branch = %q, start = %q", branch, start)
	}
	checkPosition("topic")
	checkContext("topic")

	store.TestGit(repo, []string{"switch", "-c", "topic\u00a0"})
	checkPosition("topic\u00a0")
	worktree := &core.ManagedWorktree{WorktreeRoot: repo, Target: target, Branch: "topic\u00a0"}
	found, err := archiveHasSessionCheckout(executor, worktree)
	if err != nil || !found {
		t.Errorf("archive checkout found = %v, err = %v", found, err)
	}

	store.TestGit(repo, []string{"symbolic-ref", "HEAD", "refs/tags/topic"})
	checkPosition("")
	checkContext("detached HEAD")
	if branch, start, err := managedCloneStartingBranch(executor, target, repo, nil, core.FixedGithubToken(nil)); err == nil {
		t.Errorf("accepted tag as clone branch %q, start = %q", branch, start)
	}
}

func TestARemoteRawProjectIsInspectedInOneSSHCommand(t *testing.T) {
	origin := CommittedRepository(t)
	root := t.TempDir()
	clone := filepath.Join(root, "user's clone")
	store.TestGit(root, []string{"clone", "-q", origin, clone})
	target := core.ManagedWorktreeTargetSsh{Destination: "builder", SSHArgs: []string{"-o", "BatchMode=yes"}}
	inspect := func(directory string) (rawProjectInspection, error) {
		t.Helper()
		var commands atomic.Int64
		// Runs what ssh would hand the remote login shell, on this machine. On
		// Windows the host's `/c/x` is this machine's `C:/x`, for Git and in
		// what Git prints.
		onHost, here := "", filepath.VolumeName(directory)
		if here != "" {
			onHost = "/" + strings.ToLower(strings.TrimSuffix(here, ":"))
			directory = onHost + posixHostPath(directory)
		}
		executor := &ctlTestExecutor{}
		executor.execute = func(command *core.CommandSpec) (core.CommandOutput, error) {
			commands.Add(1)
			if command.Program != "ssh" {
				t.Errorf("program = %q, want ssh", command.Program)
			}
			line := command.Args[len(command.Args)-1]
			if here != "" {
				line = strings.ReplaceAll(line, onHost+"/", here+"/")
			}
			shell := core.NewCommandSpec(hostCacheShell(), []string{"-c", line})
			output, err := core.ProcessExecutor{}.Execute(&shell)
			if here != "" {
				output.Stdout = bytes.ReplaceAll(output.Stdout, []byte(here+"/"), []byte(onHost+"/"))
			}
			return output, err
		}
		inspection, err := inspectRawProject(executor, target, directory)
		if got := commands.Load(); got != 1 {
			t.Fatalf("%s: %d ssh commands, want 1", directory, got)
		}
		return inspection, err
	}
	// A branch with an upstream, asked from a subdirectory.
	branch := store.TestGit(clone, []string{"branch", "--show-current"})
	store.TestGit(clone, []string{"tag", branch})
	local, err := inspectRawProject(core.ProcessExecutor{}, core.ManagedWorktreeTargetLocal{}, clone)
	requireNoError(t, err)
	if local.upstream == nil || *local.upstream != "origin/"+branch {
		t.Errorf("local upstream = %v, want origin/%s", local.upstream, branch)
	}
	inspection, err := inspect(filepath.Join(clone, "nested"))
	requireNoError(t, err)
	if inspection.upstream == nil || *inspection.upstream != "origin/"+branch {
		t.Fatalf("upstream = %v, want origin/%s", inspection.upstream, branch)
	}
	wtcRequirePath(t, inspection.sourceProjectDirectory, core.Join(inspection.sourceRepository, "nested"), "source project directory")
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
	if !wtcIsDir(worktree.WorktreeRoot) {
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
	want := `'env' 'LC_ALL=C' 'git' '-C' '/srv/project with '\'' quote' '-c' '` + core.GitRefLockWaitConfig + `' 'worktree' 'prune'`
	if got := targets.UnwrappedRemoteLine(command.Args[len(command.Args)-1]); got != want {
		t.Fatalf("remote command = %q, want %q", got, want)
	}
}

func TestArchiveRecognizesOnlyTheSessionWorktreeAndBranch(t *testing.T) {
	repository := CommittedRepository(t)
	name := "repository with trailing space "
	if runtime.GOOS == "windows" {
		// No Windows directory name ends in a space: Win32 drops it from the
		// last component of a path, and Git for Windows refuses a path with
		// one in any other component. The checkout's path still has spaces.
		name = "repository with spaces"
	}
	path := filepath.Join(t.TempDir(), name)
	requireNoError(t, os.Rename(repository, path))
	session := ManagedWorktreeSession(path, wtcSessionID)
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
	requireNoError(t, os.Rename(filepath.Join(path, ".git"), filepath.Join(path, "moved")))
	has, err = archiveHasSessionCheckout(core.ProcessExecutor{}, worktree)
	requireNoError(t, err)
	if has {
		t.Fatal("a worktree whose repository is gone is recognized as the session checkout")
	}
}

func TestArchivingDeletesABranchAnotherBranchContains(t *testing.T) {
	repository := CommittedRepository(t)
	session := ManagedWorktreeSession(repository, wtcSessionID)
	worktree := session.ManagedWorktree
	commitOnSessionBranch(worktree)
	store.TestGit(repository, []string{"merge", "--no-ff", "-m", "merge session", worktree.Branch})

	requireNoError(t, cleanupUnstartedCheckout(core.ProcessExecutor{}, worktree, BranchDispositionDeleteIfMerged))

	if branchExists(repository, worktree.Branch) {
		t.Fatal("master contains every commit on the branch, so archiving may delete it")
	}
}

func TestArchivingKeepsABranchHoldingUnmergedCommits(t *testing.T) {
	repository := CommittedRepository(t)
	session := ManagedWorktreeSession(repository, wtcSessionID)
	worktree := session.ManagedWorktree
	commitOnSessionBranch(worktree)

	requireNoError(t, cleanupUnstartedCheckout(core.ProcessExecutor{}, worktree, BranchDispositionDeleteIfMerged))

	if !branchExists(repository, worktree.Branch) {
		t.Fatal("the branch holds work no other branch has, so archiving must keep it")
	}
}

func TestArchivingKeepsABranchOnlyAnotherSessionBranchContains(t *testing.T) {
	repository := CommittedRepository(t)
	session := ManagedWorktreeSession(repository, wtcSessionID)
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

// refWriteExecutor reports the first command that has every argument of write
// just before it starts.
type refWriteExecutor struct {
	core.ProcessExecutor
	write    []string
	starting chan<- struct{}
}

func (e refWriteExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	if !slices.ContainsFunc(e.write, func(argument string) bool { return !slices.Contains(command.Args, argument) }) {
		select {
		case e.starting <- struct{}{}:
		default:
		}
	}
	return e.ProcessExecutor.Execute(command)
}

// Another process that holds the lock of a reftable repository's refs, which
// is one lock for all of them, must not fail the commands that prepare a
// managed worktree in the user's repository (#2529).
func TestManagedWorktreeCommandsWaitForAnotherProcessToReleaseTheRefLock(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	// Git has the setting since 2.47. An older Git runs the same steps on the
	// files format, where the other process holds the lock of its own ref only.
	version, ok := core.ParseGitVersion(store.TestGit(t.TempDir(), []string{"version"}))
	if ok && slices.Compare(version[:], []uint32{2, 47, 0}) >= 0 {
		t.Setenv("GIT_DEFAULT_REF_FORMAT", "reftable")
	}
	local := core.ManagedWorktreeTargetLocal{}
	token := "token"
	for _, row := range []struct {
		name  string
		write []string
		run   func(executor core.CommandExecutor, source string) error
		ref   string
	}{
		{"create the worktree", []string{"worktree", "add"}, func(executor core.CommandExecutor, source string) error {
			return createManagedWorktree(executor, &core.ManagedWorktree{
				SourceRepository: source,
				WorktreeRoot:     filepath.Join(source, ".mj", "worktrees", "new"),
				Branch:           "mj/new",
				Target:           local,
				Kind:             core.ManagedCheckoutKindWorktree,
			}, nil, primaryCheckoutRequirementAny, nil)
		}, "refs/heads/mj/new"},
		{"fetch origin with a GitHub token", []string{"fetch"}, func(executor core.CommandExecutor, source string) error {
			return refreshSourceOrigin(executor, local, source, "https://github.com/example/project.git", core.FixedGithubToken(&token))
		}, "refs/remotes/origin/master"},
	} {
		t.Run(row.name, func(t *testing.T) {
			source := CommittedRepository(t)
			origin := filepath.Join(t.TempDir(), "origin.git")
			store.TestGit(source, []string{"clone", "--quiet", "--bare", source, origin})
			store.TestGit(source, []string{"remote", "add", "origin", origin})

			// The other process prepares a transaction, which takes the lock,
			// and holds it until it is told to commit.
			holder := exec.Command("git", "-C", source, "update-ref", "--stdin")
			input, err := holder.StdinPipe()
			requireNoError(t, err)
			output, err := holder.StdoutPipe()
			requireNoError(t, err)
			requireNoError(t, holder.Start())
			defer func() {
				_ = input.Close()
				_ = holder.Wait()
			}()
			_, err = io.WriteString(input, "start\ncreate refs/heads/other HEAD\nprepare\n")
			requireNoError(t, err)
			answers := bufio.NewReader(output)
			for _, want := range []string{"start: ok\n", "prepare: ok\n"} {
				if answer, err := answers.ReadString('\n'); err != nil || answer != want {
					t.Fatalf("the other process answered %q, %v; want %q", answer, err, want)
				}
			}

			starting, result := make(chan struct{}, 1), make(chan error, 1)
			go func() { result <- row.run(refWriteExecutor{write: row.write, starting: starting}, source) }()
			select {
			case <-starting:
			case err := <-result:
				t.Fatalf("no ref was written: %v", err)
			}
			// Time for Git to start, and well over the 100 ms that it waits by default.
			time.Sleep(time.Second)
			_, err = io.WriteString(input, "commit\n")
			requireNoError(t, err)
			requireNoError(t, <-result)
			store.TestGit(source, []string{"rev-parse", "--verify", row.ref})
		})
	}
}

func TestDeletingALocalWorktreeRespectsBranchesHeldByGitOperations(t *testing.T) {
	checkDeletingAWorktreeRespectsBranchesHeldByGitOperations(t, core.ManagedWorktreeTargetLocal{})
}

func checkDeletingAWorktreeRespectsBranchesHeldByGitOperations(t *testing.T, target core.ManagedWorktreeTarget) {
	for _, tc := range []struct {
		name, backend string
		detached      bool
	}{
		{"merge", "--merge", false}, {"apply", "--apply", false}, {"bisect", "", false},
		{"detached rebase", "--merge", true}, {"detached bisect", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := CommittedRepository(t)
			w := *ManagedWorktreeSession(repo, wtcSessionID).ManagedWorktree
			w.Target = target
			commit := func(dir, value string) {
				requireNoError(t, os.WriteFile(filepath.Join(dir, "nested", "file.txt"), []byte(value+"\n"), 0644))
				store.TestGit(dir, []string{"-c", "user.name=T", "-c", "user.email=t@example.invalid", "commit", "-am", value})
			}
			commit(w.WorktreeRoot, "middle")
			commit(w.WorktreeRoot, "tip")
			commit(repo, "upstream")
			upstream := store.TestGit(repo, []string{"rev-parse", "HEAD"})
			// Exercise DeleteIfMerged even with conflicting histories.
			store.TestGit(repo, []string{"-c", "user.name=T", "-c", "user.email=t@example.invalid", "merge", "-s", "ours", "-m", "merged", w.Branch})
			dir := w.WorktreeRoot
			if tc.detached {
				dir = filepath.Join(t.TempDir(), "other")
				store.TestGit(repo, []string{"worktree", "add", "--detach", dir, w.Branch})
			}
			expectFailure := func(dir string, args ...string) {
				t.Helper()
				cmd := exec.Command("git", args...)
				cmd.Dir = dir
				out, err := core.RunWithInput(cmd, nil)
				requireNoError(t, err)
				if out.Status.Success() {
					t.Fatalf("git %v succeeded", args)
				}
			}
			if tc.backend == "" {
				store.TestGit(dir, []string{"bisect", "start", "HEAD", "HEAD~2"})
			} else {
				expectFailure(dir, "-c", "user.name=T", "-c", "user.email=t@example.invalid", "rebase", tc.backend, upstream)
				if store.TestGit(dir, []string{"ls-files", "-u"}) == "" {
					t.Fatal("expected a rebase conflict")
				}
			}
			if !strings.Contains(store.TestGit(repo, []string{"worktree", "list", "--porcelain"}), "\ndetached") {
				t.Fatal("expected a detached worktree")
			}
			if !tc.detached {
				store.TestGit(repo, []string{"worktree", "lock", dir})
			}
			requireNoError(t, os.RemoveAll(w.WorktreeRoot))
			executor := core.ProcessExecutor{}
			if tc.detached {
				_, err := removeManagedWorktreeCheckout(executor, &w)
				requireNoError(t, err)
				requireNoError(t, cleanupManagedWorktreeBranch(executor, &w, BranchDispositionDelete))
				if branchExists(repo, w.Branch) {
					t.Fatal("an unrelated detached operation kept the branch")
				}
				return
			}
			expectFailure(repo, "branch", "-D", w.Branch)
			for _, disposition := range []BranchDisposition{BranchDispositionDelete, BranchDispositionDeleteIfMerged} {
				_, err := removeManagedWorktreeCheckout(executor, &w)
				requireNoError(t, err)
				if err := cleanupManagedWorktreeBranch(executor, &w, disposition); err != nil {
					t.Errorf("cleanup %v: %v", disposition, err)
				}
				if !branchExists(repo, w.Branch) {
					t.Fatal("deleted a branch held by Git")
				}
			}
			_, err := retainedManagedWorktreeBranchAvailable(executor, &w)
			requireErrorContains(t, err, "is still checked out")
		})
	}
}

func TestTheLocalBranchInUseCheckAgreesWithGitOnWorktreeStates(t *testing.T) {
	checkTheBranchInUseCheckAgreesWithGitOnWorktreeStates(t, core.ManagedWorktreeTargetLocal{})
}

// Git refuses to delete a branch that an unfinished rebase or bisect in any
// worktree holds, which it reads from files in the worktree's Git directory.
// These states are written by hand, and Git's own refusal is the expected
// answer.
func checkTheBranchInUseCheckAgreesWithGitOnWorktreeStates(t *testing.T, target core.ManagedWorktreeTarget) {
	t.Helper()
	const other = ".git/worktrees/other/"
	held := "refs/heads/held\n"
	// A bisect log is never read: it can be long and hold anything.
	bisectLog := strings.Repeat("git bisect good \x00\xff\n", 8192)
	type state struct {
		name  string
		files map[string]string
		setup func(t *testing.T, repository string)
		// branch makes the branch to check, held when nil.
		branch func(t *testing.T, repository string) string
		// gitAllows is set where the check keeps a branch that Git would
		// delete: a head-name file ending in CRLF, which Git never writes, or a
		// commit prefix shorter than the one Git makes.
		gitAllows bool
	}
	// A bisect started on a detached HEAD holds the commit, which Git shortens
	// to a name of its own choosing.
	bisectFromCommit := func(name func(repository, commit string) string) func(t *testing.T, repository string) string {
		return func(t *testing.T, repository string) string {
			commit := store.TestGit(repository, []string{"rev-parse", "HEAD"})
			requireNoError(t, os.WriteFile(filepath.Join(repository, other, "BISECT_START"), []byte(commit+"\n"), 0o644))
			branch := name(repository, commit)
			store.TestGit(repository, []string{"branch", branch})
			return branch
		}
	}
	states := []state{
		{name: "merge rebase", files: map[string]string{other + "rebase-merge/head-name": held}},
		{name: "apply rebase", files: map[string]string{other + "rebase-apply/head-name": held}},
		{name: "am", files: map[string]string{other + "rebase-apply/head-name": held, other + "rebase-apply/applying": ""}},
		{name: "bisect", files: map[string]string{other + "BISECT_START": "held\n", other + "BISECT_LOG": bisectLog}},
		{name: "bisect start without log", files: map[string]string{other + "BISECT_START": "held\n"}},
		{name: "rebase of detached HEAD", files: map[string]string{other + "rebase-merge/head-name": "detached HEAD\n"}},
		{name: "update-refs", files: map[string]string{
			other + "rebase-merge/head-name":   "refs/heads/main\n",
			other + "rebase-merge/update-refs": "refs/heads/held\n" + strings.Repeat("0", 40) + "\n" + strings.Repeat("0", 40) + "\n",
		}},
		{name: "main worktree rebase", files: map[string]string{".git/rebase-merge/head-name": held}},
		{name: "blank gitdir", files: map[string]string{other + "rebase-merge/head-name": held, other + "gitdir": " \n"}},
		{name: "empty gitdir", files: map[string]string{other + "rebase-merge/head-name": held, other + "gitdir": ""}},
		{name: "no gitdir", files: map[string]string{other + "rebase-merge/head-name": held}, setup: func(t *testing.T, repository string) {
			requireNoError(t, os.Remove(filepath.Join(repository, other, "gitdir")))
		}},
		{name: "stray file among registrations", files: map[string]string{".git/worktrees/stray": "", other + "rebase-merge/head-name": held}},
		{name: "CRLF head-name", files: map[string]string{other + "rebase-merge/head-name": "refs/heads/held\r\n"}, gitAllows: true},
		{name: "bisect of a commit whose short name is a branch", files: map[string]string{other + "BISECT_LOG": bisectLog},
			branch: bisectFromCommit(func(repository, _ string) string {
				return store.TestGit(repository, []string{"rev-parse", "--short", "HEAD"})
			})},
		{name: "bisect of a commit with a 4-digit prefix as a branch", files: map[string]string{other + "BISECT_LOG": bisectLog},
			branch: bisectFromCommit(func(_, commit string) string { return commit[:4] }), gitAllows: true},
		{name: "registrations folder is a file", files: map[string]string{other + "rebase-merge/head-name": held},
			setup: func(t *testing.T, repository string) {
				requireNoError(t, os.RemoveAll(filepath.Join(repository, ".git/worktrees")))
				requireNoError(t, os.WriteFile(filepath.Join(repository, ".git/worktrees"), nil, 0o644))
			}},
	}
	if runtime.GOOS != "windows" {
		states = append(states,
			state{name: "registration named with a newline", files: map[string]string{other + "rebase-merge/head-name": held},
				setup: func(t *testing.T, repository string) {
					requireNoError(t, os.Rename(filepath.Join(repository, other), filepath.Join(repository, ".git/worktrees/o ther\nx")))
				}},
			state{name: "registrations folder is a link", files: map[string]string{other + "rebase-merge/head-name": held},
				setup: func(t *testing.T, repository string) {
					moved := filepath.Join(t.TempDir(), "worktrees")
					requireNoError(t, os.Rename(filepath.Join(repository, ".git/worktrees"), moved))
					requireNoError(t, os.Symlink(moved, filepath.Join(repository, ".git/worktrees")))
				}})
	}
	for _, state := range states {
		t.Run(state.name, func(t *testing.T) {
			repository := CommittedRepository(t)
			store.TestGit(repository, []string{"branch", "held"})
			store.TestGit(repository, []string{"worktree", "add", "--detach", filepath.Join(t.TempDir(), "other"), "HEAD"})
			for name, content := range state.files {
				path := filepath.Join(repository, name)
				requireNoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
				requireNoError(t, os.WriteFile(path, []byte(content), 0o644))
			}
			if state.setup != nil {
				state.setup(t, repository)
			}
			branch := "held"
			if state.branch != nil {
				branch = state.branch(t, repository)
			}
			worktree := core.ManagedWorktree{SourceRepository: repository, Branch: branch, Target: target}
			inUse, err := managedWorktreeBranchIsCheckedOut(core.ProcessExecutor{}, &worktree, false)
			requireNoError(t, err)
			deletion := exec.Command("git", "-C", repository, "branch", "-D", branch)
			output, err := core.RunWithInput(deletion, nil)
			requireNoError(t, err)
			refused := !output.Status.Success()
			if refused != branchExists(repository, branch) {
				t.Fatalf("git branch -D: %s", output.Stderr)
			}
			if inUse != (refused || state.gitAllows) {
				t.Fatalf("the check says in use: %v; Git refused to delete the branch: %v", inUse, refused)
			}
		})
	}
}

// A managed checkout sits inside its source repository, so Git run in a
// folder that has replaced it answers for the source repository instead
// (#3369). Moving the session must neither describe nor carry the source
// repository's branch, commits and edits as the session's. A missing
// checkout is refused before planning, by the Move's own check.
func TestARawConversionRefusesAManagedCheckoutThatIsNotItsOwnCheckout(t *testing.T) {
	for _, kind := range []core.ManagedCheckoutKind{core.ManagedCheckoutKindWorktree, core.ManagedCheckoutKindClone} {
		for _, replacement := range []string{"intact", "plain directory", "empty .git directory"} {
			t.Run(string(kind)+"/"+replacement, func(t *testing.T) {
				source, _, remote := CheckoutWithNetworkRemote(t)
				session := managedCheckoutSession(source, wtcSessionID, kind)
				root := session.ManagedWorktree.WorktreeRoot
				// Work in the source repository that is not the session's.
				store.TestGit(source, []string{"switch", "-c", "source-branch"})
				store.TestGit(source, []string{"commit", "--allow-empty", "-m", "source commit"})
				requireNoError(t, os.WriteFile(filepath.Join(source, "nested", "file.txt"), []byte("source edit\n"), 0o666))
				executor := &FixtureRemoteExecutor{remote: remote}
				if replacement == "intact" {
					conversion, err := planRawToWorkspace(&session, executor)
					requireNoError(t, err)
					preview, err := rawConversionPreview(&session, &conversion, executor)
					requireNoError(t, err)
					if preview.Branch == nil || *preview.Branch != session.ManagedWorktree.Branch || preview.UnstagedFiles != 0 || preview.UnpushedCommits != 0 {
						t.Fatalf("the preview does not describe the session's checkout: %+v", preview)
					}
					return
				}
				requireNoError(t, os.RemoveAll(root))
				requireNoError(t, os.Mkdir(root, 0o755))
				if replacement == "empty .git directory" {
					requireNoError(t, os.Mkdir(filepath.Join(root, ".git"), 0o755))
				}
				conversion, err := planRawToWorkspace(&session, executor)
				if err == nil {
					preview, err := rawConversionPreview(&session, &conversion, executor)
					requireNoError(t, err)
					branch := "(detached)"
					if preview.Branch != nil {
						branch = *preview.Branch
					}
					t.Fatalf("the move describes branch %s with %d unpushed commits and %d unstaged files", branch, preview.UnpushedCommits, preview.UnstagedFiles)
				}
				// Restoring the checkout makes the same Move work, and the
				// sentence names no host path.
				requireWorkspaceRefusal(t, err, core.RefusalKindPrecondition, false, "This session's working directory is missing or is no longer a Git repository. Restore it")
			})
		}
	}
}

func TestManagedWorktreeBranchInUseThroughSymbolicRefs(t *testing.T) {
	checkManagedWorktreeBranchInUseThroughSymbolicRefs(t, core.ManagedWorktreeTargetLocal{})
}

func checkManagedWorktreeBranchInUseThroughSymbolicRefs(t *testing.T, target core.ManagedWorktreeTarget) {
	check := func(t *testing.T, repository string) {
		worktree := core.ManagedWorktree{
			SourceRepository: repository, Branch: "mj/session", Target: target,
			WorktreeRoot: filepath.Join(t.TempDir(), "missing"),
		}
		for _, returning := range []bool{true, false} {
			used, err := managedWorktreeBranchIsCheckedOut(core.ProcessExecutor{}, &worktree, returning)
			requireNoError(t, err)
			if !used {
				t.Errorf("mj/session reported free (returning=%v)", returning)
			}
		}
	}
	t.Run("managed alias to checked out main", func(t *testing.T) {
		repository := CommittedRepository(t)
		store.TestGit(repository, []string{"branch", "-m", "main"})
		store.TestGit(repository, []string{"symbolic-ref", "refs/heads/alias", "refs/heads/main"})
		store.TestGit(repository, []string{"symbolic-ref", "refs/heads/mj/session", "refs/heads/alias"})
		check(t, repository)
	})
	t.Run("managed branch aliases an unborn checked out branch", func(t *testing.T) {
		repository := CommittedRepository(t)
		store.TestGit(repository, []string{"symbolic-ref", "refs/heads/mj/session", "refs/heads/unborn"})
		store.TestGit(repository, []string{"symbolic-ref", "HEAD", "refs/heads/unborn"})
		check(t, repository)
	})
	t.Run("detached rebase names alias to managed branch", func(t *testing.T) {
		repository := CommittedRepository(t)
		store.TestGit(repository, []string{"branch", "mj/session"})
		store.TestGit(repository, []string{"symbolic-ref", "refs/heads/alias", "refs/heads/mj/session"})
		other := filepath.Join(t.TempDir(), "other")
		store.TestGit(repository, []string{"worktree", "add", "--detach", other, "HEAD"})
		rebase := filepath.Join(store.TestGit(other, []string{"rev-parse", "--absolute-git-dir"}), "rebase-merge")
		requireNoError(t, os.Mkdir(rebase, 0o755))
		requireNoError(t, os.WriteFile(filepath.Join(rebase, "head-name"), []byte("refs/heads/alias\n"), 0o644))
		check(t, repository)
	})
}

const wtcSSHOrigin = "https://example.test/remote/project.git"

func wtcAttachedSSHSession(config *core.Config, path string) core.SessionRecord {
	session := RawSessionOn("ssh-bare", path)
	session.State = core.SessionStateRunning
	session.Target = core.TargetLocatorSshBare{Host: "dev@builder", Workspace: path}
	settings := core.TargetRuntimeSettingsFromTemplate(config.Targets["ssh-bare"])
	session.TargetRuntime = &settings
	project := mjimport.DirectorySnapshot(&core.ResolvedDirectory{
		CheckoutRoot: path, RepositoryRoot: path,
		Identity: core.RepositoryIdentityFromRemote(wtcSSHOrigin),
	})
	session.Project = &project
	return session
}

func TestActiveAttachedSSHCheckoutNeedsDaemonDecisionForPodman(t *testing.T) {
	config := ResumeCompatibilityConfig()
	session := wtcAttachedSSHSession(&config, "/srv/project")
	config.Targets["ssh-bare"] = config.Targets["local-bare"]
	for _, mirror := range []*int64{nil, new(int64(1))} {
		session.PublishedMirrorAtMs = mirror
		if plan, err := client.ResumeCompatibility(&session, &config, "podman"); err != nil || plan != client.ResumePlanNeedsDaemonDecision {
			t.Errorf("mirrored=%t: got (%v, %v), want NeedsDaemonDecision", mirror != nil, plan, err)
		}
	}
	stopped := session
	stopped.State = core.SessionStateStopped
	stopped.PublishedMirrorAtMs = nil
	plain := session
	project := *session.Project
	project.PlainDirectories = []string{project.Bundle.PrimaryRepo}
	plain.Project = &project
	managed := session
	managed.ManagedWorktree = ManagedRawSession(SSHWorktreeTarget()).ManagedWorktree
	for name, excluded := range map[string]core.SessionRecord{"stopped without recovery": stopped, "plain": plain, "managed": managed} {
		if plan, err := client.ResumeCompatibility(&excluded, &config, "podman"); err == nil || plan == client.ResumePlanNeedsDaemonDecision {
			t.Errorf("%s: got (%v, %v), want refusal", name, plan, err)
		}
	}
}

func TestSSHWorkspaceConversionDoesNotAdoptDaemonCheckoutAtSamePath(t *testing.T) {
	path := CommittedRepository(t)
	store.TestGit(path, []string{"remote", "add", "origin", "https://example.test/local/unrelated.git"})
	config := ResumeCompatibilityConfig()
	source := wtcAttachedSSHSession(&config, path)
	repos := source.Project.Bundle.Repositories
	repos[0].MbxNamespace = new("remote/project")
	repos[0].GitRef = new("main")
	original := repos[0]
	id := original.ID
	metadata := core.RepositoryMetadata{
		ID: id, RelativeDestination: original.Destination, Origin: wtcSSHOrigin,
		PushURLs: []string{wtcSSHOrigin}, ReviewRefsMetadataOnly: true,
	}
	conversion, err := planRawToWorkspaceFromMetadata(&source, &metadata, &config, core.ProcessExecutor{})
	requireNoError(t, err)

	// Placement changes before the prepared conversion is committed.
	moved := source
	moved.TargetTemplateID = "podman"
	moved.Target = core.TargetLocatorLocalPodman{ContainerID: "container", WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
	settings := core.TargetRuntimeSettingsFromTemplate(config.Targets["podman"])
	moved.TargetRuntime = &settings
	requireNoError(t, applyRawToWorkspace(&moved, &conversion))
	if !reflect.DeepEqual(repos[0], original) || !reflect.DeepEqual(source.Project.Bundle.Repositories[0], original) || *original.Local != path || len(source.Project.NetworkSources) != 0 {
		t.Fatal("conversion changed the source project")
	}
	data, err := json.Marshal(moved)
	requireNoError(t, err)
	var restored core.SessionRecord
	requireNoError(t, json.Unmarshal(data, &restored))
	want := original
	want.Local = nil
	want.Github = new(wtcSSHOrigin)
	if got := restored.Project.Bundle.Repositories; !reflect.DeepEqual(got, []core.ProjectRepository{want}) {
		t.Errorf("restored repositories = %+v, want network repository with original metadata", got)
	}
	if restored.Project.Bundle.PrimaryRepo != id || !reflect.DeepEqual(restored.Project.Identities, source.Project.Identities) || !reflect.DeepEqual(restored.Project.NetworkSources[id], core.NetworkGitSource{FetchURL: wtcSSHOrigin, PushURLs: []string{wtcSSHOrigin}}) {
		t.Errorf("restored project = %+v", restored.Project)
	}
	if plan, err := client.ResumeCompatibility(&restored, &config, "local-bare"); err == nil || plan == client.ResumePlanWorkspaceToRaw {
		t.Errorf("local bare picker offered unrelated checkout: (%v, %v)", plan, err)
	}

	probed := false
	executor := &ctlTestExecutor{execute: func(cmd *core.CommandSpec) (core.CommandOutput, error) {
		if slices.Contains(cmd.Args, path) {
			t.Fatalf("publication read unrelated checkout: %v", cmd.Args)
		}
		if cmd.Purpose == "refresh workspace Git refs" {
			if !slices.Contains(cmd.Args, wtcSSHOrigin) {
				t.Fatalf("unexpected advertisement request: %v", cmd.Args)
			}
			probed = true
			return core.CommandOutput{}, nil
		}
		return core.ProcessExecutor{}.Execute(cmd)
	}}
	requireNoError(t, checkWorkspacePublication(executor, restored.Project, nil))
	if !probed {
		t.Fatal("publication did not probe the accepted origin")
	}

	// A legacy stopped record may retain only the machine ID. Repointing
	// its template cannot turn a lost SSH directory into a local checkout.
	lost := source
	lost.State, lost.Target, lost.TargetRuntime = core.SessionStateStopped, nil, nil
	machine, err := core.NewMachineID("builder")
	requireNoError(t, err)
	lost.MachineID = &machine
	config.Targets[lost.TargetTemplateID] = config.Targets["local-bare"]
	conversion, err = planRawToWorkspaceFromMetadata(&lost, &metadata, &config, executor)
	requireNoError(t, err)
	requireNoError(t, applyRawToWorkspace(&lost, &conversion))
	if got := lost.Project.Bundle.Repositories[0]; !reflect.DeepEqual(got, want) {
		t.Errorf("lost SSH session adopted the repointed template: %+v", got)
	}
}

func TestLostRawSSHWorkspaceConversionUsesChangedMirrorOrigin(t *testing.T) {
	config := ResumeCompatibilityConfig()
	session := wtcAttachedSSHSession(&config, "/srv/project")
	session.State = core.SessionStateStopped
	session.Target = nil
	origin := "https://example.test/unrelated/project.git"
	metadata := core.RepositoryMetadata{
		ID: HostCheckoutRepository, Origin: origin,
		OriginDelta: &core.WorkspaceSnapshotMetadata{OriginURL: &origin},
	}
	// The source is gone. The captured checkout can no longer be repointed
	// to the repository that was recorded at launch.
	conversion, err := planRawToWorkspaceFromMetadata(&session, &metadata, &config, core.ProcessExecutor{})
	requireNoError(t, err)
	if conversion.source.Network.FetchURL != origin {
		t.Fatalf("restore source = %q, want captured origin %q", conversion.source.Network.FetchURL, origin)
	}
}
