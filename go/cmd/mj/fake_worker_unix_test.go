//go:build unix

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// fakeWorkerDispatcher is Rust's mj_build_id::fake_worker_dispatcher for the
// `mj` the tests run: the checked-in fake command with the worker stamp that
// `mj` accepts appended. Rust writes it when the crate is built, so executing
// it cannot race a test's writer (ETXTBSY); it is written here once, beside
// the executable, with the fork lock held so no child inherits its write
// descriptor.
func fakeWorkerDispatcher(t testing.TB) string {
	t.Helper()
	build := mjExecutable(t)
	path := filepath.Join(build.directory, "fake-worker.sh")
	if _, err := os.Stat(path); err == nil {
		return path
	}
	script, err := os.ReadFile(core.FakeCommandDispatcher())
	if err != nil {
		t.Fatal(err)
	}
	identity := build.workerBuildID()
	stamped := fmt.Sprintf("%s\n#MJ-BUILD-ID:%s\n#\x00MJ-WORKER-BUILD:%s\x00\n", script, identity, identity)
	syscall.ForkLock.Lock()
	defer syscall.ForkLock.Unlock()
	temporary := path + ".tmp"
	if err := os.WriteFile(temporary, []byte(stamped), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(temporary, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(temporary, path); err != nil {
		t.Fatal(err)
	}
	return path
}
