//go:build !windows

package controller

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// gatedGitExecutor runs Git for real and records every command. It blocks the
// command that writes the saved patch until release is closed.
type gatedGitExecutor struct {
	ctlTestExecutor
	mu       sync.Mutex
	commands [][]string
	reached  chan struct{} // closed when the write of the patch begins
	release  chan struct{}
	polls    atomic.Int32 // cancellation checks, made by a restore waiting for its lock
}

func newGatedGitExecutor(gated bool) *gatedGitExecutor {
	g := &gatedGitExecutor{}
	if gated {
		g.reached, g.release = make(chan struct{}), make(chan struct{})
	}
	g.execute = func(command *core.CommandSpec) (core.CommandOutput, error) {
		g.mu.Lock()
		g.commands = append(g.commands, slices.Clone(command.Args))
		g.mu.Unlock()
		if g.reached != nil && slices.Contains(command.Args, "apply") && !slices.Contains(command.Args, "--check") {
			close(g.reached)
			<-g.release
		}
		return core.ProcessExecutor{}.Execute(command)
	}
	return g
}

func (g *gatedGitExecutor) CancellationRequested() bool {
	g.polls.Add(1)
	return g.ctlTestExecutor.CancellationRequested()
}

func (g *gatedGitExecutor) count() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.commands)
}

// savedPatch is the patch of changing long.txt to content, as Git writes it.
func savedPatch(t *testing.T, dir, content string) []byte {
	t.Helper()
	exportWriteFile(t, filepath.Join(dir, "long.txt"), []byte(content))
	diff := exec.Command("git", "diff", "--binary", "--no-color", "--no-ext-diff")
	diff.Dir = dir
	patch, err := diff.Output()
	requireNoError(t, err)
	repairGit(t, dir, "checkout", "--", "long.txt")
	return patch
}

// Two Resumes restoring into one checkout can both pass the check before
// either writes. Git applies a patch whose hunks do not overlap the other's
// change, so without a lock the later restore would replace the earlier one.
// The lock is one for all restores, so it holds when the two Resumes spell the
// checkout differently. The fixture models no SSH target, so the spellings
// tested are a canonical path and a symbolic link to it; an alias for an SSH
// host cannot split a lock that has no key.
func TestReplacementRestoreEditsOfOneCheckoutAreSerialized(t *testing.T) {
	for _, spelling := range []string{"same path", "symbolic link"} {
		t.Run(spelling, func(t *testing.T) {
			dir := t.TempDir()
			secondDir := dir
			if spelling == "symbolic link" {
				secondDir = filepath.Join(t.TempDir(), "link")
				requireNoError(t, os.Symlink(dir, secondDir))
			}
			repairGit(t, dir, "init", "-q", "-b", "main")
			exportWriteFile(t, filepath.Join(dir, "long.txt"), []byte(longFileBase))
			repairGit(t, dir, "add", "long.txt")
			repairGit(t, dir, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-q", "-m", "base")
			firstEdit := strings.Replace(longFileBase, "first\n", "first, restored once\n", 1)
			secondEdit := strings.Replace(longFileBase, "last\n", "last, restored twice\n", 1)
			// The first call must not replace the file's bytes with the second's.
			restore := func(patch []byte, executor *gatedGitExecutor, directory string) *replacementEdits {
				return &replacementEdits{
					executor: executor, target: core.ManagedWorktreeTargetLocal{}, directory: directory,
					patch: patch, touched: map[string]bool{"long.txt": true},
				}
			}
			first, second := newGatedGitExecutor(true), newGatedGitExecutor(false)
			firstEdits := restore(savedPatch(t, dir, firstEdit), first, dir)
			secondEdits := restore(savedPatch(t, dir, secondEdit), second, secondDir)

			firstDone, secondDone := make(chan error, 1), make(chan error, 1)
			go func() { firstDone <- firstEdits.apply() }()
			select {
			case <-first.reached:
			case <-time.After(30 * time.Second):
				t.Fatal("the first restore never reached its write")
			}
			go func() { secondDone <- secondEdits.apply() }()
			// A restore waiting for the lock polls its executor for cancellation.
			for deadline := time.Now().Add(30 * time.Second); second.polls.Load() == 0; time.Sleep(time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatal("the second restore never waited for the first")
				}
			}
			if n := second.count(); n != 0 {
				t.Fatalf("the second restore ran %d Git commands while the first held the checkout: %v", n, second.commands)
			}
			close(first.release)
			if err := <-firstDone; err != nil {
				t.Fatalf("first restore: %v", err)
			}
			err := <-secondDone
			if _, refused := core.RefusalOf(err); !refused || err == nil || !strings.Contains(alternateErrorText(err), "Cannot restore saved edits") {
				t.Fatalf("second restore: want a refusal, got %v", err)
			}
			if got := string(tbReadFile(t, filepath.Join(dir, "long.txt"))); got != firstEdit {
				t.Fatalf("long.txt = %q, want the first restore's bytes %q", got, firstEdit)
			}
			for _, command := range second.commands {
				if slices.Contains(command, "apply") && !slices.Contains(command, "--check") {
					t.Fatalf("the refused restore wrote: %v", command)
				}
			}
		})
	}
}
