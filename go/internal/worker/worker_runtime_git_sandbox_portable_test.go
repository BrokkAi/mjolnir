package worker

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
)

type gitSandboxRepositories struct {
	base     string
	clone    string
	worktree string
}

// gitSandboxTestRepositories is a clone with a subdirectory and a linked
// worktree, built by real Git.
func gitSandboxTestRepositories(t *testing.T) gitSandboxRepositories {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	clone := filepath.Join(base, "clone")
	if err := os.MkdirAll(filepath.Join(clone, "crates/foo"), 0o777); err != nil {
		t.Fatal(err)
	}
	testSupportGit(clone, "init", "-q", "-b", "main")
	testSupportGit(clone, "config", "user.name", "Sandbox Test")
	testSupportGit(clone, "config", "user.email", "sandbox@example.invalid")
	if err := os.WriteFile(filepath.Join(clone, "crates/foo/lib.rs"), []byte("\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	testSupportGit(clone, "add", ".")
	testSupportGit(clone, "commit", "-qm", "base")
	worktree := filepath.Join(base, "linked")
	testSupportGit(clone, "worktree", "add", "-qb", "feature", worktree)
	return gitSandboxRepositories{base: base, clone: clone, worktree: worktree}
}

// gitSandboxTestInput is what a launch knows about its directories before it
// looks its Git directories up.
type gitSandboxTestInput struct {
	directories, gitRoots, approvedRoots []string
}

func gitSandboxTestSandbox(gitRoots, directories []string) *gitSandboxTestInput {
	return &gitSandboxTestInput{directories: directories, gitRoots: gitRoots, approvedRoots: slices.Clone(gitRoots)}
}

func TestGitDirectoriesResolveFromACloneASubdirectoryAndALinkedWorktree(t *testing.T) {
	repositories := gitSandboxTestRepositories(t)
	plain := filepath.Join(repositories.base, "plain")
	if err := os.Mkdir(plain, 0o777); err != nil {
		t.Fatal(err)
	}
	gitDir := filepath.Join(repositories.clone, ".git")
	worktreeDir := filepath.Join(gitDir, "worktrees/linked")

	roots := []string{
		filepath.Join(repositories.clone, "crates/foo"),
		repositories.clone,
		repositories.worktree,
		filepath.Join(repositories.worktree, "crates"),
		plain,
		filepath.Join(repositories.base, "missing"),
		"relative",
	}
	targets := gitSandboxTestTargets(roots, roots)
	// The scratch directory may itself sit inside a repository; the plain
	// directory resolves to that one, which is not under test.
	targets = slices.DeleteFunc(targets, func(target gitSandboxTarget) bool {
		_, inside := workerRuntimeStripPrefix(target.gitDir, repositories.clone)
		return !inside
	})

	want := []gitSandboxTarget{
		{gitDir: gitDir, commonDir: gitDir, isWorktree: false},
		{gitDir: worktreeDir, commonDir: gitDir, isWorktree: true},
	}
	if !reflect.DeepEqual(targets, want) {
		t.Fatalf("%+v, want %+v", targets, want)
	}
}

// gitSandboxTestPasses is how a test's lookup reads.
func gitSandboxTestPasses() gitSandboxPasses {
	return gitSandboxPasses{
		begin: func(step string) (preparationStepBudget, error) {
			return newPreparationStepBudget(context.Background(), step, localPreparationStepTimeout), nil
		},
		reading: func(string) {},
	}
}

func gitSandboxTestTargets(roots, approvedRoots []string) []gitSandboxTarget {
	found, err := findGitSandboxTargets(context.Background(), gitSandboxTestPasses(), roots, approvedRoots)
	if err != nil {
		panic(err)
	}
	return gitSandboxTargetSet(found)
}
