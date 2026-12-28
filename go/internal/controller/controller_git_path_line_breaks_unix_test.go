//go:build unix

package controller

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// Git prints each path as it is, followed by one line feed, so a checkout
// whose directory name holds a line break or ends in a space is still one
// path (#3297). Unix only: Windows file names cannot hold a line break.
func TestControllerGitPathReadersKeepLineBreaksAndTrailingSpaces(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	base, err := core.Canonicalize(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	main := filepath.Join(base, "app\nmain ")
	nested := filepath.Join(main, "sub\ndir")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	store.TestGit(main, []string{"init", "-q", "-b", "main"})

	// A Move finds the keep directory where worker startup made it, at the
	// top level, whichever directory the session started in.
	const sessionID = "line-breaks"
	backend := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: filepath.Join(base, "workers", sessionID)}
	wantKeep, err := checkpoint.SessionKeepDir(main, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	for _, cwd := range []string{main, nested} {
		keep, err := resolveMoveKeepDir(core.ProcessExecutor{}, &backend, sessionID, cwd)
		if err != nil || keep != wantKeep {
			t.Errorf("the keep directory for %q is %q (%v), want %q", cwd, keep, err, wantKeep)
		}
	}

	// A typed local source is a path as it is: its spaces and line breaks
	// belong to the name.
	interpreted, err := interpretRepositorySource(main, &core.ProcessExecutor{})
	if err != nil {
		t.Errorf("interpret the source %q: %v", main, err)
	} else if local, ok := interpreted.kind.(repositorySourceKindLocal); !ok || local.value != main {
		t.Errorf("the source %q is interpreted as %#v", main, interpreted.kind)
	}

	// The tags of an independent clone's source are checked against the
	// source's own Git storage.
	clone := &core.ManagedWorktree{
		Kind:             core.ManagedCheckoutKindClone,
		SourceRepository: main,
		WorktreeRoot:     filepath.Join(main, ".mj", "clones", "clone"),
		Target:           core.ManagedWorktreeTargetLocal{},
	}
	if err := independentTagSource(core.ProcessExecutor{}, clone); err != nil {
		t.Errorf("the Git storage of %q is not independent: %v", main, err)
	}
}
