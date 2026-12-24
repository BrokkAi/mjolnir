// Port of the Unix parts of mj-targets/src/test_isolation.rs.

//go:build unix

package targets

import (
	"context"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// IncludeIgnored includes an ignored integration case in the isolated child
// process (see IncludeIgnoredEnv).
func (t *IsolatedTest) IncludeIgnored() *IsolatedTest {
	return t.Env(IncludeIgnoredEnv, "1")
}

// MakeTreeWritable gives the owner write permission on every directory and
// regular file under root, so a test's temporary directory can be removed
// after code under test rendered a read-only tree. It changes nothing else
// and ignores a failed chmod: removing the directory afterwards reports a
// tree that is still stuck.
func MakeTreeWritable(root string) {
	_ = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if entry == nil {
			return nil
		}
		switch {
		case entry.IsDir():
			// Before WalkDir reads the directory, which needs r and x.
			_ = os.Chmod(path, 0o700)
		case entry.Type().IsRegular():
			_ = os.Chmod(path, 0o600)
		}
		return nil
	})
}

func runIsolated(ctx context.Context, command *exec.Cmd) error {
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := command.Start(); err != nil {
		return err
	}
	guard := newIsolatedProcessGroupGuard(command.Process.Pid)
	defer guard.close()
	// Keep the leader unreaped until the group has been killed so the
	// process group ID cannot be recycled under us.
	done := make(chan struct{})
	go func() {
		waitForExitWithoutReaping(command.Process.Pid)
		close(done)
	}()
	select {
	case <-done:
		guard.terminate()
		return command.Wait()
	case <-ctx.Done():
		guard.terminate()
		<-done
		_ = command.Wait() // Expected signal exit. Report the cancellation instead.
		return ctx.Err()
	}
}

type isolatedProcessGroupGuard struct {
	// pgid is the child's process group, or 0 once terminated or for none.
	pgid int
}

func newIsolatedProcessGroupGuard(pid int) *isolatedProcessGroupGuard {
	if pid <= 1 {
		pid = 0
	}
	return &isolatedProcessGroupGuard{pgid: pid}
}

func (g *isolatedProcessGroupGuard) terminate() {
	pgid := g.pgid
	g.pgid = 0
	if pgid == 0 {
		return
	}
	core.TerminateProcessGroup(pgid, syscall.SIGKILL)
}

// close is Rust's Drop.
func (g *isolatedProcessGroupGuard) close() {
	g.terminate()
}
