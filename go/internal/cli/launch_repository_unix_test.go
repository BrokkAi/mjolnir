//go:build unix

package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// The new-session wizard offers the top level of the work tree `mj` started
// in. Git prints it as it is, followed by one line feed, so a directory name
// that holds a line break or ends in a space or a line break is still one
// path (#3297). Unix only: Windows file names cannot hold a line break.
func TestLaunchRepositoryTopLevelKeepsLineBreaksAndTrailingSpaces(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("MJ_CONFIG_DIR", t.TempDir())
	base, err := core.Canonicalize(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	git := func(directory string, arguments ...string) {
		t.Helper()
		command := exec.Command("git", append([]string{"-c", "user.name=Test", "-c", "user.email=test@example.test"}, arguments...)...)
		command.Dir = directory
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("git %s: %v\n%s", strings.Join(arguments, " "), err, output)
		}
	}
	main := filepath.Join(base, "app\nmain ")
	nested := filepath.Join(main, "sub\ndir")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	git(main, "init", "-q", "-b", "main")
	git(main, "commit", "-q", "--allow-empty", "-m", "base")
	linked := filepath.Join(base, "side\n")
	git(main, "worktree", "add", "-q", "--detach", linked)

	for _, row := range []struct{ directory, root string }{{main, main}, {nested, main}, {linked, linked}} {
		t.Chdir(row.directory)
		got := "(none)"
		if root := launchRepositoryTopLevel(); root != nil {
			got = *root
		}
		if got != row.root {
			t.Errorf("the checkout of %q is %q, want %q", row.directory, got, row.root)
		}
	}
}
