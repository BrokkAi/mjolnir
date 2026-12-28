package checkpoint

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// inventoryOverlapGit holds the first worktree's first inventory command until
// the second reaches the same command. All other commands use real Git.
type inventoryOverlapGit struct {
	first, second       string
	secondEntered       chan struct{}
	firstErr, secondErr error
}

func (g *inventoryOverlapGit) Run(path string, command *GitCommand) (GitOutput, error) {
	if slices.Equal(gitSubcommand(command), []string{"ls-files", "--others", "--exclude-standard", "-z"}) {
		switch path {
		case g.first:
			select {
			case <-g.secondEntered:
			case <-time.After(10 * time.Second):
				return GitOutput{}, errors.New("second worktree inventory did not start while first was in flight")
			}
			if g.firstErr != nil {
				return GitOutput{}, g.firstErr
			}
		case g.second:
			close(g.secondEntered)
			if g.secondErr != nil {
				return GitOutput{}, g.secondErr
			}
		}
	}
	return fileGit{}.Run(path, command)
}

func TestWorkspaceInventoryLinkedWorktreesOverlapAndKeepDiscoveryOrder(t *testing.T) {
	root := newSnapRepo(t)
	for _, name := range []string{"a", "b"} {
		snapGit(root.checkout, "worktree", "add", "--detach", filepath.Join(root.checkout, name), "HEAD")
	}
	trees := snapMust(discoverLinkedWorktreesScoped(fileGit{}, root.checkout, worktreeScopeIncludeExternalRoot))
	if len(trees) != 2 {
		t.Fatalf("discovered %d worktrees, want 2", len(trees))
	}
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprintf("fail=%t", fail), func(t *testing.T) {
			runner := &inventoryOverlapGit{
				first: trees[0].directory, second: trees[1].directory,
				secondEntered: make(chan struct{}),
			}
			if fail {
				runner.firstErr = errors.New("first inventory failure")
				runner.secondErr = errors.New("second inventory failure")
			}
			inventory, err := workspaceInventoryScoped(runner, root.checkout, CheckoutOwnershipManaged(), core.DefaultCheckoutKey(), nil, ExclusionSource{}, false)
			if fail {
				if !errors.Is(err, runner.firstErr) {
					t.Fatalf("inventory error = %v, want first discovered worktree's error", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(inventory.Worktrees) != len(trees) {
				t.Fatalf("inventory worktrees = %d, want %d", len(inventory.Worktrees), len(trees))
			}
			for i, tree := range trees {
				if inventory.Worktrees[i].Path != tree.relative {
					t.Errorf("worktree %d = %q, want %q", i, inventory.Worktrees[i].Path, tree.relative)
				}
			}
		})
	}
}
