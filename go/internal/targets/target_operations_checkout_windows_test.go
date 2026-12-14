package targets

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestNativeWindowsCheckoutGit(t *testing.T) {
	dir := t.TempDir()
	run := func(args ...string) string {
		t.Helper()
		command := core.NewCommandSpec("git", args)
		result, err := (core.ProcessExecutor{}).Execute(&command)
		if err != nil || result.Status != 0 {
			t.Fatalf("git %q: status=%d stderr=%s err=%v", args, result.Status, result.Stderr, err)
		}
		return strings.TrimSpace(string(result.Stdout))
	}
	run("init", dir)
	if err := os.WriteFile(filepath.Join(dir, "file"), []byte("a"), 0600); err != nil {
		t.Fatal(err)
	}
	run("-C", dir, "add", "file")
	run("-C", dir, "-c", "user.name=Test", "-c", "user.email=test@example.test", "commit", "-m", "initial")
	want := run("-C", dir, "rev-parse", "HEAD")
	ops := OperationsFor(&core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare}, nil)
	cmd, err := ops.WindowsCheckoutGit([]string{"-C", dir, "rev-parse", "HEAD"}, "resolve checkout head")
	if err != nil {
		t.Fatal(err)
	}
	out, err := (core.ProcessExecutor{}).Execute(&cmd)
	if err != nil || out.Status != 0 || strings.TrimSpace(string(out.Stdout)) != want {
		t.Fatalf("query status=%d stdout=%s stderr=%s err=%v", out.Status, out.Stdout, out.Stderr, err)
	}
	branch := run("-C", dir, "symbolic-ref", "--quiet", "--short", "HEAD")
	command, err := ops.WindowsCheckoutGit([]string{"-C", dir, "symbolic-ref", "--quiet", "--short", "HEAD"}, "resolve checkout branch")
	if err != nil {
		t.Fatal(err)
	}
	out, err = (core.ProcessExecutor{}).Execute(&command)
	if err != nil || out.Status != 0 || strings.TrimSpace(string(out.Stdout)) != branch {
		t.Fatalf("branch status=%d stdout=%s stderr=%s err=%v", out.Status, out.Stdout, out.Stderr, err)
	}
}
