// Port of mj-checkpoint/src/test_support.rs.
//
// Fixtures shared by more than one test file in this package.

package checkpoint

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// TestMain pins what the fixtures take from the host before any test runs.
func TestMain(m *testing.M) {
	// The fixtures compare restored files byte for byte with what they
	// wrote, so Git must not convert line endings on checkout. Git for
	// Windows turns that conversion on in its system configuration.
	count, _ := strconv.Atoi(os.Getenv("GIT_CONFIG_COUNT"))
	for _, pair := range [][2]string{
		{"GIT_CONFIG_KEY_" + strconv.Itoa(count), "core.autocrlf"},
		{"GIT_CONFIG_VALUE_" + strconv.Itoa(count), "false"},
		{"GIT_CONFIG_COUNT", strconv.Itoa(count + 1)},
	} {
		if err := os.Setenv(pair[0], pair[1]); err != nil {
			panic(err)
		}
	}
	if runtime.GOOS == "windows" {
		// A Windows account's temporary directory can be spelled with an
		// 8.3 name (`C:\Users\RUNNER~1\...`), while Git reports the long
		// one. The tests look for their directories in what Git reports.
		long, err := filepath.EvalSymlinks(os.TempDir())
		if err != nil {
			panic(err)
		}
		for _, name := range []string{"TMP", "TEMP"} {
			if err := os.Setenv(name, long); err != nil {
				panic(err)
			}
		}
	}
	os.Exit(m.Run())
}

// reviewRefTempDir is the directory of a fixture that writes session-start
// refs. Such a ref is two SHA-256 names, 156 characters under `.git` with its
// lock, and Git for Windows limits a path to 260: a directory named after
// the test, as t.TempDir() makes, leaves too few.
func reviewRefTempDir(t testing.TB) string {
	t.Helper()
	return core.ShortTempDir(t)
}

// git runs Git in repository and returns its raw standard output. It panics
// when Git cannot run or fails, as the Rust fixture's unwrap and assert do.
func git(repository string, arguments ...string) []byte {
	command := exec.Command("git", arguments...)
	command.Dir = repository
	output, err := core.RunWithInput(command, nil)
	if err != nil {
		panic(fmt.Sprintf("git %q: %v", arguments, err))
	}
	if !output.Status.Success() {
		panic(fmt.Sprintf("git %q: %s", arguments, strings.ToValidUTF8(string(output.Stderr), "�")))
	}
	return output.Stdout
}

// gitLine runs Git in repository and returns its trimmed standard output.
func gitLine(repository string, arguments ...string) string {
	return strings.TrimSpace(string(git(repository, arguments...)))
}

// fixtureTreeWithEdit records a one-file edit as a fixture tree and
// restores the clean fixture index.
func fixtureTreeWithEdit(repository, path string) string {
	git(repository, "add", "--", path)
	tree := gitLine(repository, "write-tree")
	git(repository, "read-tree", "HEAD")
	return tree
}

// git231 is Git 2.31, which does not support NUL-delimited worktree lists.
type git231 struct{}

// Run refuses `worktree ... -z` as Git 2.31 does and runs everything else
// with the system's Git.
func (git231) Run(repository string, command *GitCommand) (GitOutput, error) {
	if slices.Contains(command.Arguments, "worktree") && slices.Contains(command.Arguments, "-z") {
		return GitOutput{
			Status: 129,
			Stdout: []byte{},
			Stderr: []byte("error: unknown switch `z'"),
		}, nil
	}
	return SystemGit{}.Run(repository, command)
}
