// Go-only helpers of part B of the port of the tests of
// mj-controller/src/controller/lifecycle/tests.rs. The helpers Rust has live
// in controller_lifecycle_tests_support_test.go.

package controller

import (
	"context"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// lifecycleBRequireUnix is Rust's `#[cfg(unix)]` on a test: the test does not
// exist on Windows.
func lifecycleBRequireUnix(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("Rust: #[cfg(unix)]")
	}
}

// lifecycleBIgnoreOnWindows is Rust's `#[cfg_attr(windows, ignore = reason)]`
// on a test.
func lifecycleBIgnoreOnWindows(t *testing.T, reason string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip(reason)
	}
}

// lifecycleBGit runs `git args...` in directory (the process's own directory
// when empty) with environment added to the ambient one, as the tests'
// `std::process::Command::new("git")...output()` does. The test fails unless
// git succeeds; the result is its trimmed standard output.
func lifecycleBGit(t *testing.T, directory string, environment []string, args ...string) string {
	t.Helper()
	command := exec.Command("git", args...)
	command.Dir = directory
	command.Env = append(os.Environ(), environment...)
	output, err := core.Capture(context.Background(), command)
	requireNoError(t, err)
	if !output.Status.Success() {
		t.Fatalf("git %q failed: %s", args, core.LossyUTF8(output.Stderr))
	}
	return strings.TrimSpace(core.LossyUTF8(output.Stdout))
}

// lifecycleBInScope runs work in the worker scope of the session, as the
// tests' `crate::controller::test_support::worker_test_scope(id, || ...)`.
func lifecycleBInScope(sessionID string, work func(ctx context.Context)) {
	store.WorkerTestScope(context.Background(), sessionID, func(ctx context.Context) struct{} {
		work(ctx)
		return struct{}{}
	})
}
