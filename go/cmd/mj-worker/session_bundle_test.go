// Port of mj-worker-bin/tests/session_bundle.rs: exercise the target-side
// bundle export through the standalone worker.

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func sessionBundleRun(t *testing.T, root, program string, args ...string) core.CommandOutput {
	t.Helper()
	command := core.NewCommandSpec(program, args)
	command.Cwd = &root
	result, err := core.ProcessExecutor{}.Execute(&command)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func sessionBundleGit(t *testing.T, root string, args ...string) string {
	t.Helper()
	result := sessionBundleRun(t, root, "git", args...)
	if result.Status != 0 {
		t.Fatalf("git %q: %s", args, core.LossyUTF8(result.Stderr))
	}
	return strings.TrimSpace(string(result.Stdout))
}

func sessionBundle(t *testing.T, repository string, args ...string) core.CommandOutput {
	t.Helper()
	command := core.NewCommandSpec(workerExecutable,
		append([]string{"worker", "bundle", "--repository", repository}, args...))
	result, err := core.ProcessExecutor{}.Execute(&command)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func TestSessionBundleWorkerWritesANativeBundleOfTheCommitsBeyondItsBase(t *testing.T) {
	root := t.TempDir()
	origin := filepath.Join(root, "origin.git")
	sessionBundleGit(t, root, "init", "-q", "--bare", "-b", "main", origin)
	seed := filepath.Join(root, "seed")
	sessionBundleGit(t, root, "clone", "-q", origin, seed)
	sessionBundleGit(t, seed, "config", "user.name", "Test")
	sessionBundleGit(t, seed, "config", "user.email", "test@example.com")
	write := func(path string, content []byte) {
		t.Helper()
		if err := os.WriteFile(path, content, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(seed, "tracked.txt"), []byte("base\n"))
	sessionBundleGit(t, seed, "add", ".")
	sessionBundleGit(t, seed, "commit", "-qm", "base")
	sessionBundleGit(t, seed, "push", "-q", "-u", "origin", "main")
	base := sessionBundleGit(t, seed, "rev-parse", "HEAD")

	work := filepath.Join(root, "work")
	sessionBundleGit(t, root, "clone", "-q", origin, work)
	sessionBundleGit(t, work, "config", "user.name", "Test")
	sessionBundleGit(t, work, "config", "user.email", "test@example.com")
	// Incompressible content past one pipe buffer, so the bundle cannot fit
	// in a 64 KiB stdout pipe and the worker's write has to be drained.
	state := uint64(0x2545_f491_4f6c_dd1d)
	large := make([]byte, 300_000)
	for index := range large {
		state ^= state << 13
		state ^= state >> 7
		state ^= state << 17
		large[index] = byte(state >> 24)
	}
	write(filepath.Join(work, "large.bin"), large)
	sessionBundleGit(t, work, "add", ".")
	sessionBundleGit(t, work, "commit", "-qm", "pushed")
	sessionBundleGit(t, work, "push", "-q", "origin", "main")
	write(filepath.Join(work, "local.txt"), []byte("local\n"))
	sessionBundleGit(t, work, "add", ".")
	sessionBundleGit(t, work, "commit", "-qm", "local")
	head := sessionBundleGit(t, work, "rev-parse", "HEAD")
	// An uncommitted edit is not in a bundle.
	write(filepath.Join(work, "tracked.txt"), []byte("dirty\n"))

	output := sessionBundle(t, work, "--base", base)
	if output.Status != 0 {
		t.Fatalf("%s", core.LossyUTF8(output.Stderr))
	}
	if len(output.Stdout) <= 64*1024 {
		t.Fatalf("%d", len(output.Stdout))
	}
	file := filepath.Join(root, "session.bundle")
	write(file, output.Stdout)
	// The seed holds only the base, so the bundle must carry the pushed
	// commit as well as the local one.
	sessionBundleGit(t, seed, "bundle", "verify", file)
	sessionBundleGit(t, seed, "fetch", "-q", file, "HEAD:refs/heads/imported")
	if got := sessionBundleGit(t, seed, "rev-parse", "imported"); got != head {
		t.Fatalf("imported %s, want %s", got, head)
	}
	if got := sessionBundleGit(t, seed, "rev-list", "--count", "imported", "^"+base); got != "2" {
		t.Fatalf("commits beyond the base = %s", got)
	}
	dirty, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(dirty, []byte("dirty")) {
		t.Fatal("the bundle carries the uncommitted edit")
	}

	// No commits beyond the base: a refusal that names the patch export.
	refused := sessionBundle(t, work, "--base", head)
	if refused.Status != checkpoint.ExportRefusedExitCode {
		t.Fatalf("status %d: %s", refused.Status, core.LossyUTF8(refused.Stderr))
	}
	if !utf8.Valid(refused.Stdout) {
		t.Fatalf("reason is not UTF-8: %q", refused.Stdout)
	}
	if reason := string(refused.Stdout); !strings.Contains(reason, "mj export --kind patch") {
		t.Fatalf("%s", reason)
	}
}

func TestSessionBundleWorkerWithoutARecordedBaseBundlesWhatOriginLacks(t *testing.T) {
	root := t.TempDir()
	origin := filepath.Join(root, "origin.git")
	sessionBundleGit(t, root, "init", "-q", "--bare", "-b", "main", origin)
	work := filepath.Join(root, "work")
	sessionBundleGit(t, root, "clone", "-q", origin, work)
	sessionBundleGit(t, work, "config", "user.name", "Test")
	sessionBundleGit(t, work, "config", "user.email", "test@example.com")
	write := func(path string, content []byte) {
		t.Helper()
		if err := os.WriteFile(path, content, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(work, "tracked.txt"), []byte("base\n"))
	sessionBundleGit(t, work, "add", ".")
	sessionBundleGit(t, work, "commit", "-qm", "pushed")
	sessionBundleGit(t, work, "push", "-q", "-u", "origin", "main")
	pushed := sessionBundleGit(t, work, "rev-parse", "HEAD")

	// Nothing beyond origin yet: a refusal, not an empty bundle.
	refused := sessionBundle(t, work)
	if refused.Status != checkpoint.ExportRefusedExitCode {
		t.Fatalf("status %d: %s", refused.Status, core.LossyUTF8(refused.Stderr))
	}
	if !utf8.Valid(refused.Stdout) {
		t.Fatalf("reason is not UTF-8: %q", refused.Stdout)
	}
	if reason := string(refused.Stdout); !strings.Contains(reason, "no commits beyond origin") {
		t.Fatalf("%s", reason)
	}

	write(filepath.Join(work, "local.txt"), []byte("local\n"))
	sessionBundleGit(t, work, "add", ".")
	sessionBundleGit(t, work, "commit", "-qm", "local")
	head := sessionBundleGit(t, work, "rev-parse", "HEAD")
	output := sessionBundle(t, work)
	if output.Status != 0 {
		t.Fatalf("%s", core.LossyUTF8(output.Stderr))
	}
	file := filepath.Join(root, "session.bundle")
	write(file, output.Stdout)
	// The bundle assumes origin's commit and carries only the local one.
	header := core.LossyUTF8(output.Stdout[:min(len(output.Stdout), 1024)])
	if !strings.Contains(header, "\n-"+pushed) {
		t.Fatalf("%s", header)
	}
	fresh := filepath.Join(root, "fresh")
	sessionBundleGit(t, root, "clone", "-q", origin, fresh)
	sessionBundleGit(t, fresh, "bundle", "verify", file)
	sessionBundleGit(t, fresh, "fetch", "-q", file, "HEAD:refs/heads/imported")
	if got := sessionBundleGit(t, fresh, "rev-parse", "imported"); got != head {
		t.Fatalf("imported %s, want %s", got, head)
	}
	if got := sessionBundleGit(t, fresh, "rev-list", "--count", "imported", "^origin/main"); got != "1" {
		t.Fatalf("commits beyond origin = %s", got)
	}
}
