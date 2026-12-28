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

// Git registers nothing for such a .gitmodules, and does not read the index in
// its place, so the unsaved file must not be passed over.
func TestAGitmodulesThatGitCannotOpenIsRefused(t *testing.T) {
	t.Parallel()
	for name, replace := range map[string]func(path string) error{
		"directory":            func(path string) error { return os.Mkdir(path, 0o755) },
		"broken symbolic link": func(path string) error { return os.Symlink("missing", path) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			top := filepath.Join(t.TempDir(), "checkout")
			nested := filepath.Join(top, "module")
			initRepository(t, top)
			initRepository(t, nested)
			git(nested, "commit", "-q", "--allow-empty", "-m", "module")
			modules := filepath.Join(top, ".gitmodules")
			archiveWriteFile(t, modules, []byte("[submodule \"module\"]\n\tpath = module\n"))
			git(top, "add", ".gitmodules", "module")
			git(top, "commit", "-q", "-m", "submodule")
			archiveWriteFile(t, filepath.Join(nested, "unsaved.txt"), []byte("unsaved\n"))
			if err := os.Remove(modules); err != nil {
				t.Fatal(err)
			}
			if err := replace(modules); err != nil {
				t.Fatal(err)
			}

			_, archive := InspectSubmodules(SystemGit{}, top)
			_, live := inspectSnapshotSubmodules(SystemGit{}, top, CheckoutKey{}, nil, false)
			for reader, err := range map[string]error{"archive check": archive, "live snapshot": live} {
				if err == nil || !strings.Contains(err.Error(), "stage a .gitmodules that Git can read") {
					t.Errorf("%s: error = %v", reader, err)
				}
			}
		})
	}
}

// Hard-won: #2476: Git refuses to record a path below a symbolic link, so the capture failed when a link had taken the place of a tracked directory.
func TestALinkReplacesATrackedDirectoryInAnArchive(t *testing.T) {
	t.Parallel()
	links := map[string]string{"same": "target", "other": "elsewhere", "dangling": "nowhere", "edited": "target", "partly": "target", "a/b": "../target"}
	lab := removedLab(t, map[string]string{
		"same/bar": "bar\n", "other/bar": "bar\n", "dangling/bar": "bar\n", "edited/bar": "bar\n", "partly/bar": "bar\n", "partly/baz": "baz\n",
		"a/b/c": "c\n", "target/bar": "behind the link\n", "elsewhere/x": "x\n",
	}, func(checkout string) {
		archiveWriteFile(t, filepath.Join(checkout, "edited/bar"), []byte("staged\n"))
		git(checkout, "add", "edited/bar")
		conflictPaths(t, checkout, "partly/bar")
		for name, target := range links {
			removedTestLink(t, target, filepath.Join(checkout, name))
		}
		archiveWriteFile(t, filepath.Join(checkout, "target/bar"), []byte("edited behind the link\r\n"))
	})
	restored, _ := conflictRoundTrip(t, lab, strictGit{})
	for _, relative := range []string{"", "linked"} {
		from, to := filepath.Join(lab.source, relative), filepath.Join(restored, relative)
		if got, want := statusExcept(to, "partly/bar"), statusExcept(from, "partly/bar"); got != want {
			t.Errorf("%q: status\n%s\nwant\n%s", relative, got, want)
		}
		for name := range links {
			requireSameEntry(t, from, to, name)
		}
		requireSameFile(t, from, to, "target/bar")
	}
}

// Worker-owned Git must stay in the worker's group. Context-owned Git
// can start a new session so SSH cannot open the caller's terminal.
func TestSystemGitProcessGroup(t *testing.T) {
	t.Parallel()
	command := &GitCommand{Arguments: []string{"--version"}}
	if attr := (SystemGit{}).prepareGitCommand("", command).SysProcAttr; attr != nil && (attr.Setsid || attr.Setpgid) {
		t.Fatal("worker-owned Git left its process group")
	}
	git := SystemGit{Context: t.Context()}
	if attr := git.prepareGitCommand("", command).SysProcAttr; attr == nil || !attr.Setsid || attr.Setpgid {
		t.Fatal("context-owned Git needs a new session")
	}
	for _, command.ReadOnly = range []bool{false, true} {
		if output, err := git.Run("", command); err != nil || output.Status != 0 {
			t.Fatalf("read-only %t: %v %s", command.ReadOnly, err, output.Stderr)
		}
	}
}
