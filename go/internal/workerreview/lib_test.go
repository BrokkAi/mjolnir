// Port of the tests module in mj-worker-review/src/lib.rs.

package workerreview

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestMain(m *testing.M) {
	code := m.Run()
	if pushTestTemplate.dir != "" {
		if err := core.RetryWhileBusy(func() error { return os.RemoveAll(pushTestTemplate.dir) }); err != nil {
			fmt.Fprintf(os.Stderr, "remove the push test template: %v\n", err)
		}
	}
	os.Exit(code)
}

// testsGit is tests::git: run Git in the test repository and return its
// trimmed standard output. It panics when Git cannot run or fails.
func testsGit(repository string, arguments ...string) string {
	command := exec.Command("git", arguments...)
	command.Dir = repository
	output, err := core.RunWithInput(command, nil)
	if err != nil {
		panic(fmt.Sprintf("git %q: %v", arguments, err))
	}
	if !output.Status.Success() {
		panic(fmt.Sprintf("git %q: %s", arguments, captureLossy(output.Stderr)))
	}
	return strings.TrimSpace(string(output.Stdout))
}
