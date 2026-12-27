//go:build unix

package worker

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// A bare repository's common Git directory is the directory itself, so a
// name that ends in a space or a line break is part of the path Git prints
// (#3297). Unix only: Windows file names cannot hold a line break.
func TestScopedRepositoriesKeepTheCommonDirectoryOfABareRepositoryWithTrailingSpace(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	base, err := core.Canonicalize(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	git := func(directory string, arguments ...string) {
		t.Helper()
		command := exec.Command("git", append([]string{"-c", "user.name=Test", "-c", "user.email=test@example.test"}, arguments...)...)
		command.Dir = directory
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("git %s: %v\n%s", strings.Join(arguments, " "), err, output)
		}
	}
	bare := filepath.Join(base, "bare\nrepo ")
	git(base, "init", "-q", "--bare", "-b", "main", bare)
	// A bare repository cannot commit, so the worktree starts on a new branch.
	linked := filepath.Join(base, "side\n")
	git(bare, "worktree", "add", "-q", "--orphan", "-b", "side", linked)

	roots, _, err := scopedRepositories(checkpoint.SystemGit{}, base, []string{linked}, []string{linked})
	if err != nil || !slices.Equal(roots, []string{linked}) {
		t.Errorf("the repositories in scope are %q (%v), want %q", roots, err, []string{linked})
	}
}
