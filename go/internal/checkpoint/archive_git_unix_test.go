//go:build unix

// Port of the Unix-only tests in mj-checkpoint/src/archive/git.rs
// (review_record_tests).

package checkpoint

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Hard-won: #1762: a locked external worktree can have an inaccessible parent.
func TestWorktreeLockedExternalInaccessibleParentIsSkipped(t *testing.T) {
	t.Parallel()
	temp := t.TempDir()
	root := filepath.Join(temp, "repo")
	parent := filepath.Join(temp, "parent")
	for _, directory := range []string{root, parent} {
		if err := os.Mkdir(directory, 0o777); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := gitBytes(SystemGit{}, root, []string{"init", "-q"}, nil, "init"); err != nil {
		t.Fatal(err)
	}
	if _, err := gitBytes(SystemGit{}, root, []string{
		"-c", "user.name=Test", "-c", "user.email=test@example.test",
		"commit", "--allow-empty", "-m", "initial",
	}, nil, "commit"); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(parent, "locked-wt")
	for _, verb := range []string{"add", "lock"} {
		output, err := SystemGit{}.Run(root, &GitCommand{Arguments: []string{"worktree", verb, outside}})
		if err != nil {
			t.Fatal(err)
		}
		if output.Status != 0 {
			t.Fatalf("worktree %s: status %d: %s", verb, output.Status, output.Stderr)
		}
	}
	if err := os.Chmod(parent, 0o000); err != nil {
		t.Fatal(err)
	}
	_, canonicalizeErr := core.Canonicalize(outside)
	accessible := canonicalizeErr == nil
	var worktrees []linkedWorktreeDirectory
	var discoverErr error
	if !accessible {
		worktrees, discoverErr = discoverLinkedWorktreesScoped(SystemGit{}, root, worktreeScopeIncludeExternalRoot)
	}
	if err := os.Chmod(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	if !accessible {
		if discoverErr != nil {
			t.Fatal(discoverErr)
		}
		if len(worktrees) != 0 {
			t.Fatalf("worktrees = %v", worktrees)
		}
	}
}

// legacyGit answers `worktree list -z` as a Git older than 2.36 does.
type legacyGit struct{}

func (legacyGit) Run(repository string, command *GitCommand) (GitOutput, error) {
	if slices.Equal(command.Arguments, []string{"worktree", "list", "--porcelain", "-z"}) {
		return GitOutput{Status: 129}, nil
	}
	return SystemGit{}.Run(repository, command)
}

// Hard-won: #1762: locked external worktrees do not require legacy Git to represent their paths.
func TestLegacyGitLockedExternalNewlineWorktreeIsIgnored(t *testing.T) {
	t.Parallel()
	temp := t.TempDir()
	root := filepath.Join(temp, "repo")
	if err := os.Mkdir(root, 0o777); err != nil {
		t.Fatal(err)
	}
	if _, err := gitBytes(SystemGit{}, root, []string{"init", "-q"}, nil, "init"); err != nil {
		t.Fatal(err)
	}
	tree, err := EmptyTreeID(SystemGit{}, root)
	if err != nil {
		t.Fatal(err)
	}
	var env [][2]string
	for _, key := range []string{"GIT_AUTHOR_NAME", "GIT_AUTHOR_EMAIL", "GIT_COMMITTER_NAME", "GIT_COMMITTER_EMAIL"} {
		env = append(env, [2]string{key, "test@example.test"})
	}
	commit, err := SystemGit{}.Run(root, &GitCommand{
		Arguments: []string{"commit-tree", tree, "-m", "initial"},
		Env:       env,
	})
	if err != nil {
		t.Fatal(err)
	}
	if commit.Status != 0 {
		t.Fatalf("commit-tree status %d: %s", commit.Status, commit.Stderr)
	}
	commitID := strings.TrimSpace(string(commit.Stdout))
	if _, err := gitBytes(SystemGit{}, root, []string{"update-ref", "refs/heads/main", commitID}, nil, "update ref"); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(temp, "line\nbreak")
	add, err := SystemGit{}.Run(root, &GitCommand{
		Arguments: []string{"worktree", "add", "--detach", outside, commitID},
	})
	if err != nil {
		t.Fatal(err)
	}
	if add.Status != 0 {
		t.Fatalf("worktree add status %d: %s", add.Status, add.Stderr)
	}
	_, err = discoverLinkedWorktreesScoped(legacyGit{}, root, worktreeScopeIncludeExternalRoot)
	if err == nil || !strings.Contains(err.Error(), "upgrade Git to 2.36 or newer") {
		t.Fatalf("error = %v", err)
	}
	lock, err := SystemGit{}.Run(root, &GitCommand{Arguments: []string{"worktree", "lock", outside}})
	if err != nil {
		t.Fatal(err)
	}
	if lock.Status != 0 {
		t.Fatalf("worktree lock status %d: %s", lock.Status, lock.Stderr)
	}
	worktrees, err := discoverLinkedWorktreesScoped(legacyGit{}, root, worktreeScopeIncludeExternalRoot)
	if err != nil {
		t.Fatal(err)
	}
	if len(worktrees) != 0 {
		t.Fatalf("worktrees = %v", worktrees)
	}
}

// Hard-won: #2387: the capture refused a conflicted path whose directory a link had replaced.
func TestALinkReplacesTheDirectoryOfAConflictedPath(t *testing.T) {
	t.Parallel()
	unmerged := []string{"foo/bar", "was-link/bar"}
	lab := removedLab(t, map[string]string{"foo/bar": "bar\n", "target/bar": "behind the link\n"}, func(checkout string) {
		// The restore clears the conflicted paths from a checkout of HEAD,
		// where was-link still leads to target.
		removedTestLink(t, "target", filepath.Join(checkout, "was-link"))
		git(checkout, "add", "was-link")
		git(checkout, "commit", "-qm", "link")
		git(checkout, "rm", "-q", "was-link")
		conflictPaths(t, checkout, unmerged...)
		removedTestLink(t, "target", filepath.Join(checkout, "foo"))
		removedTestFile(t, filepath.Join(checkout, "was-link/bar"), "<<<<<<<\n")
	})
	restored, _ := conflictRoundTrip(t, lab, strictGit{})
	for _, relative := range []string{"", "linked"} {
		from, to := filepath.Join(lab.source, relative), filepath.Join(restored, relative)
		if got, want := statusExcept(to, unmerged...), statusExcept(from, unmerged...); got != want {
			t.Errorf("%q: status\n%s\nwant\n%s", relative, got, want)
		}
		requireSameEntry(t, from, to, "foo")
		for _, name := range []string{"target/bar", "was-link/bar"} {
			requireSameFile(t, from, to, name)
		}
	}
}

// A URL can name a directory whose name is not UTF-8. Work in the submodule
// must still be found.
func TestASubmoduleWhoseURLIsNotUTF8IsInspected(t *testing.T) {
	t.Parallel()
	top := filepath.Join(t.TempDir(), "checkout")
	initRepository(t, top)
	module := filepath.Join(top, "module")
	initRepository(t, module)
	git(module, "commit", "-q", "--allow-empty", "-m", "module")
	archiveWriteFile(t, filepath.Join(top, ".gitmodules"), []byte("[submodule \"module\"]\n\tpath = module\n\turl = /tmp/\xff\n"))
	git(top, "add", ".gitmodules", "module")
	git(top, "commit", "-q", "-m", "submodule")
	archiveWriteFile(t, filepath.Join(module, "unsaved.txt"), []byte("unsaved\n"))

	inspection := checkpointMust(InspectSubmodules(SystemGit{}, top))(t)
	if !checkpointSamePaths(inspection.Dirty, []string{"module"}) || len(inspection.Unregistered) != 0 {
		t.Fatalf("inspection = %+v", inspection)
	}
}
