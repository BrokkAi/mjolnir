// Port of mj-worker-bin/tests/session_diff.rs: exercise the target-side diff
// arguments through the standalone worker.

package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func sessionDiffGit(t *testing.T, root string, args ...string) {
	t.Helper()
	command := core.NewCommandSpec("git", args)
	command.Cwd = &root
	result, err := core.ProcessExecutor{}.Execute(&command)
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != 0 {
		t.Fatalf("%s", core.LossyUTF8(result.Stderr))
	}
}

func TestSessionDiffWorkerAcceptsRepeatedLiteralPathsAndExportsAPatch(t *testing.T) {
	root := t.TempDir()
	sessionDiffGit(t, root, "init", "-q")
	sessionDiffGit(t, root, "config", "user.name", "Test")
	sessionDiffGit(t, root, "config", "user.email", "test@example.com")
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("-dash.txt", "old dash\n")
	write("amp & space.txt", "old space\n")
	write("latin.txt", "caf\xe9\n")
	sessionDiffGit(t, root, "add", "--", "-dash.txt", "amp & space.txt", "latin.txt")
	sessionDiffGit(t, root, "commit", "-qm", "base")

	write("-dash.txt", "new dash\n")
	write("amp & space.txt", "new space\n")
	write("new.txt", "untracked body\n")
	diff := func(args ...string) core.CommandOutput {
		t.Helper()
		command := core.NewCommandSpec(workerExecutable,
			append([]string{"worker", "diff", "--repository", root, "--base=HEAD"}, args...))
		result, err := core.ProcessExecutor{}.Execute(&command)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}

	output := diff("--json", "--path=-dash.txt", "--path=amp & space.txt")
	if output.Status != 0 {
		t.Fatalf("%s", core.LossyUTF8(output.Stderr))
	}
	var patch checkpoint.SessionDiff
	if err := json.Unmarshal(output.Stdout, &patch); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(patch.Diff, "+new dash\n") || !strings.Contains(patch.Diff, "+new space\n") {
		t.Fatalf("patch = %q", patch.Diff)
	}
	exported := diff("--patch")
	if exported.Status != 0 {
		t.Fatalf("%s", core.LossyUTF8(exported.Stderr))
	}
	if !bytes.Equal(exported.Stdout, []byte(patch.Diff)) {
		t.Fatalf("exported %q, patch %q", exported.Stdout, patch.Diff)
	}

	// A patch is the bytes Git wrote; content that is not UTF-8 reaches the
	// caller unchanged, so `git apply` reproduces it.
	write("latin.txt", "caf\xe9 \xff\n")
	exported = diff("--patch")
	if exported.Status != 0 {
		t.Fatalf("%s", core.LossyUTF8(exported.Stderr))
	}
	if !bytes.Contains(exported.Stdout, []byte("+caf\xe9 \xff\n")) {
		t.Fatalf("exported %q", exported.Stdout)
	}
	write("latin.txt", "caf\xe9\n")

	refused := diff("--path=new.txt")
	if refused.Status != checkpoint.ExportRefusedExitCode {
		t.Fatalf("status %d: %s", refused.Status, core.LossyUTF8(refused.Stderr))
	}
	if !utf8.Valid(refused.Stdout) {
		t.Fatalf("reason is not UTF-8: %q", refused.Stdout)
	}
	reason := string(refused.Stdout)
	if !strings.Contains(reason, "new.txt") || !strings.Contains(reason, "mj fetch") {
		t.Fatalf("reason = %q", reason)
	}
}

// A folder in no Git repository has no history to compare with, so every
// export of it is a refusal, which the daemon answers with 409 and its reason.
// A .git file naming a repository that is gone is a real failure and must
// still reach the caller as one.
func TestSessionExportsOfAFolderOutsideGitAreRefusedButABrokenCheckoutFails(t *testing.T) {
	run := func(args ...string) core.CommandOutput {
		t.Helper()
		command := core.NewCommandSpec(workerExecutable, append([]string{"worker"}, args...))
		result, err := core.ProcessExecutor{}.Execute(&command)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	exports := func(folder string) map[string][]string {
		return map[string][]string{
			"diff of a launched session": {"diff", "--repository", folder, "--session-id", "session-1"},
			"diff":                       {"diff", "--repository", folder},
			"diff --json":                {"diff", "--repository", folder, "--json"},
			"diff with a base":           {"diff", "--repository", folder, "--base=HEAD"},
			"patch export":               {"diff", "--repository", folder, "--patch"},
			"bundle export":              {"bundle", "--repository", folder},
		}
	}

	plain := t.TempDir()
	if err := os.WriteFile(filepath.Join(plain, "notes.txt"), []byte("notes\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for name, args := range exports(plain) {
		output := run(args...)
		if output.Status != checkpoint.ExportRefusedExitCode {
			t.Errorf("%s: status %d, want %d: %s", name, output.Status, checkpoint.ExportRefusedExitCode, core.LossyUTF8(output.Stderr))
			continue
		}
		if reason := string(output.Stdout); !strings.Contains(reason, "not in a Git repository") {
			t.Errorf("%s: reason = %q", name, reason)
		}
	}

	empty, err := core.Canonicalize(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	entry := filepath.Join(empty, ".git")
	if err := os.Mkdir(entry, 0755); err != nil {
		t.Fatal(err)
	}
	for name, args := range exports(empty) {
		output := run(args...)
		diagnostic := string(output.Stderr)
		if output.Status == 0 || output.Status == checkpoint.ExportRefusedExitCode || !strings.Contains(diagnostic, entry) || strings.Contains(string(output.Stdout)+diagnostic, "not in a Git repository") {
			t.Errorf("%s with empty .git: status %d, stdout %q, stderr %q", name, output.Status, output.Stdout, diagnostic)
		}
	}

	broken := t.TempDir()
	if err := os.WriteFile(filepath.Join(broken, ".git"), []byte("gitdir: "+filepath.Join(broken, "gone")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for name, args := range exports(broken) {
		if output := run(args...); output.Status == 0 || output.Status == checkpoint.ExportRefusedExitCode {
			t.Errorf("%s of a broken checkout: status %d, want a failure: %s", name, output.Status, core.LossyUTF8(output.Stdout))
		}
	}
}
