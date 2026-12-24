// Port of the Unix parts of mj-targets/src/test_isolation.rs.

//go:build unix

package targets

import (
	"errors"
	"fmt"
	"io"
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

// Output runs the child and returns its output. It fails when the child could
// not be run or ran no test (see requireRan) and otherwise leaves the verdict
// to the caller.
func (t *IsolatedTest) Output() (core.ProcessOutput, error) {
	defer t.removeConfigDir()
	if t.storeRoot != "" {
		// A test's temporary directory cannot be removed while the child's
		// project memory is read-only, and Go fails a test whose TempDir
		// cannot be removed (Rust's tempfile ignores that error). Run as
		// root the permissions never bite, so a local run hides the problem.
		defer MakeTreeWritable(t.storeRoot)
	}
	output, err := t.outputUnix()
	if err != nil {
		return output, err
	}
	return t.requireRan(output)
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

func (t *IsolatedTest) outputUnix() (core.ProcessOutput, error) {
	command := t.command
	command.Env = t.environment()
	command.Stdin = nil
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: 0}
	stdoutRead, stdoutWrite, err := os.Pipe()
	if err != nil {
		return core.ProcessOutput{}, fmt.Errorf("run isolated %s: %w", t.name, err)
	}
	stderrRead, stderrWrite, err := os.Pipe()
	if err != nil {
		_ = stdoutRead.Close()
		_ = stdoutWrite.Close()
		return core.ProcessOutput{}, fmt.Errorf("run isolated %s: %w", t.name, err)
	}
	command.Stdout = stdoutWrite
	command.Stderr = stderrWrite
	err = command.Start()
	_ = stdoutWrite.Close()
	_ = stderrWrite.Close()
	if err != nil {
		_ = stdoutRead.Close()
		_ = stderrRead.Close()
		return core.ProcessOutput{}, fmt.Errorf("run isolated %s: %w", t.name, err)
	}
	guard := newIsolatedProcessGroupGuard(command.Process.Pid)
	defer guard.close()
	type collected struct {
		bytes []byte
		err   error
	}
	readAll := func(pipe *os.File) <-chan collected {
		done := make(chan collected, 1)
		go func() {
			defer pipe.Close() //nolint:errcheck // pipe end: closing it cannot lose data
			bytes, err := io.ReadAll(pipe)
			done <- collected{bytes, err}
		}()
		return done
	}
	stdoutReader := readAll(stdoutRead)
	stderrReader := readAll(stderrRead)
	// Wait for the isolated child to exit without reaping it yet so its PID
	// (and therefore its process group ID) cannot be recycled while we
	// terminate any surviving members of that process group.
	waitForExitWithoutReaping(command.Process.Pid)
	guard.terminate()
	waitErr := command.Wait()
	var exited *exec.ExitError
	if waitErr != nil && !errors.As(waitErr, &exited) {
		return core.ProcessOutput{}, fmt.Errorf("wait for isolated %s: %w", t.name, waitErr)
	}
	stdout := <-stdoutReader
	if stdout.err != nil {
		return core.ProcessOutput{}, fmt.Errorf("read isolated %s stdout: %w", t.name, stdout.err)
	}
	stderr := <-stderrReader
	if stderr.err != nil {
		return core.ProcessOutput{}, fmt.Errorf("read isolated %s stderr: %w", t.name, stderr.err)
	}
	return core.ProcessOutput{Status: command.ProcessState, Stdout: stdout.bytes, Stderr: stderr.bytes}, nil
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
