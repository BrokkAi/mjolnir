// Port of the tests in mj-checkpoint/src/archive/git.rs (review_record_tests).

package checkpoint

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestReviewedTreeRefPointsToTheReviewedCommit(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	if _, err := gitBytes(SystemGit{}, root, []string{"init", "-q"}, nil, "initialize repository"); err != nil {
		t.Fatal(err)
	}
	tree, err := EmptyTreeID(SystemGit{}, root)
	if err != nil {
		t.Fatal(err)
	}
	var env [][2]string
	for _, key := range []string{"GIT_AUTHOR_NAME", "GIT_AUTHOR_EMAIL", "GIT_COMMITTER_NAME", "GIT_COMMITTER_EMAIL"} {
		env = append(env, [2]string{key, "review@example.test"})
	}
	output, err := SystemGit{}.Run(root, &GitCommand{
		Arguments: []string{"commit-tree", tree, "-m", "reviewed"},
		Env:       env,
	})
	if err != nil {
		t.Fatal(err)
	}
	if output.Status != 0 {
		t.Fatalf("commit-tree status %d: %s", output.Status, output.Stderr)
	}
	commit := strings.TrimSpace(string(output.Stdout))
	if err := RecordReviewedTree(SystemGit{}, root, tree, commit); err != nil {
		t.Fatal(err)
	}
	recorded, err := gitText(SystemGit{}, root, []string{"rev-parse", "--verify", "refs/mj/reviewed/" + tree})
	if err != nil {
		t.Fatal(err)
	}
	if recorded != commit {
		t.Fatalf("recorded %q, want %q", recorded, commit)
	}
}

// buildUntrackedTar archives the untracked files named in `nulPaths` in
// memory (Rust's #[cfg(test)] build_untracked_tar).
func buildUntrackedTar(
	repository string,
	nulPaths []byte,
	_ UntrackedFiles,
	linkedWorktrees map[string]struct{},
	progress func(GitSnapshotProgress) error,
) ([]byte, error) {
	return inlinePayloads{}.write(func(output io.Writer) error {
		return writeUntrackedTar(repository, nulPaths, linkedWorktrees, progress, output)
	})
}

// SessionStartScope resolves the worktree's Git directories under the Git
// runner's context: when the context ends, it returns without waiting for a
// path lookup that the file system does not answer (#3027).
func TestSessionStartScopeCancelsDuringStalledReviewRead(t *testing.T) {
	t.Run("direct", func(t *testing.T) {
		checkSessionStartScopeCancellation(t, func(g SystemGit) GitCommandRunner { return g })
	})
	t.Run("frozen", func(t *testing.T) {
		checkSessionStartScopeCancellation(t, func(g SystemGit) GitCommandRunner {
			return &frozenCheckout{inner: newCaptureGit(g)}
		})
	})
}

func checkSessionStartScopeCancellation(t *testing.T, wrap func(SystemGit) GitCommandRunner) {
	root := t.TempDir()
	initializeRepository(t, root)

	entered, stall, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	sessionStartScopeSameDirectory = func(string, string) (bool, error) {
		defer close(finished)
		close(entered)
		<-stall
		return false, errors.New("late read failure")
	}
	// The abandoned read ends before the test does.
	t.Cleanup(func() {
		close(stall)
		select {
		case <-entered:
			<-finished
		default:
		}
		sessionStartScopeSameDirectory = sameDirectory
	})
	result := make(chan error, 1)
	go func() {
		_, err := SessionStartScope(wrap(SystemGit{Context: ctx}), root)
		result <- err
	}()
	select {
	case <-entered:
	case err := <-result:
		t.Fatalf("returned before the read: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("read never started")
	}
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("got %v, want context cancellation", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancellation waited for the stalled read")
	}
}

// A commondir larger than Git's .git file limit with no NUL is not read
// into memory but left to Git.
func TestGitCommonFolderLeavesAnOversizedCommondirToGit(t *testing.T) {
	gitDir := t.TempDir()
	snapMustDo(os.WriteFile(filepath.Join(gitDir, "commondir"), bytes.Repeat([]byte("a"), gitFileMaxBytes+1), 0o644))
	if common, ok, err := gitCommonFolder(gitDir); ok || err != nil {
		t.Errorf("got %q, %v, %v, want it left to Git", common, ok, err)
	}
}

func TestReviewRefTransactionRejectsMalformedFieldsBeforeRunningGit(t *testing.T) {
	const ref = "refs/mj/reviewed/tree"
	oid := strings.Repeat("a", 40)
	for _, suffix := range []string{" extra", "\told", "\ndelete refs/mj/other", "\x00"} {
		if err := PinReviewTree(nil, "", ref+suffix, oid); err == nil {
			t.Errorf("accepted ref suffix %q", suffix)
		}
		if err := PinReviewTree(nil, "", ref, oid+suffix); err == nil {
			t.Errorf("accepted object suffix %q", suffix)
		}
	}
}

// Name the conflicting checkout path, never the external worktree's host
// directory or its generated restore name.
func TestSuspendPreflightExplainsALinkedWorktreeLayoutThePersonCanFix(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, scope, remedy string
		prepare             func(root *snapRepo)
	}{
		{"worktree inside .git", ".git/lane", ".git", func(root *snapRepo) {
			snapGit(root.checkout, "worktree", "add", "--detach", filepath.Join(root.checkout, ".git", "lane"), "HEAD")
		}},
		{"worktree at .mj beside an external one", ".mj", ".mj/worktrees", func(root *snapRepo) {
			snapGit(root.checkout, "worktree", "add", "--detach", filepath.Join(root.temp, "external", "lane"), "HEAD")
			snapGit(root.checkout, "worktree", "add", "--detach", filepath.Join(root.checkout, ".mj"), "HEAD")
		}},
		{"link at .mj/worktrees beside an external worktree", ".mj/worktrees", ".mj/worktrees", func(root *snapRepo) {
			snapGit(root.checkout, "worktree", "add", "--detach", filepath.Join(root.temp, "external", "lane"), "HEAD")
			outside := filepath.Join(root.temp, "outside")
			snapMustDo(os.MkdirAll(outside, 0o777))
			snapMustDo(os.MkdirAll(filepath.Join(root.checkout, ".mj"), 0o777))
			snapMustDo(core.InstallDirectoryLink(outside, filepath.Join(root.checkout, ".mj", "worktrees")))
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			root := newSnapRepo(t)
			test.prepare(root)
			requireScopedPreflightRefusal(t, root.checkout, core.CheckoutKey{RepositoryID: "project"}.ScopedPath(test.scope),
				test.remedy, root.temp, "external-")
		})
	}
}
