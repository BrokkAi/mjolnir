//go:build unix

// Port of mj-worker-launch/src/local_profile_homes.rs: the `cfg(unix)` items.

package workerlaunch

import (
	"fmt"
	"os"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func linkDirectory(target string, link string) error {
	return os.Symlink(target, link)
}

// The same ps options work on Linux and macOS, and -ww keeps long arguments whole.
//
// Minimal Linux images need not install procps, so a `ps` that cannot run
// falls back to runningProcessArgumentsWithoutPs. A `ps` that runs but
// fails stays a failed listing: the sweep must not remove files it cannot
// prove are idle.
func runningProcessArguments(executor core.CommandExecutor) ([]string, error) {
	command := core.NewCommandSpec("ps", []string{"-A", "-ww", "-o", "args="}).
		WithPurpose("list running processes before removing files they may be using")
	output, err := executor.Execute(&command)
	if err != nil {
		if arguments, fallbackErr := runningProcessArgumentsWithoutPs(); fallbackErr == nil {
			return arguments, nil
		}
		return nil, err
	}
	if output.Status != 0 {
		return nil, fmt.Errorf("ps exited with status %d: %q", output.Status, strings.TrimSpace(lossyText(output.Stderr)))
	}
	arguments := rustLines(lossyText(output.Stdout))
	if arguments == nil {
		arguments = []string{}
	}
	return arguments, nil
}
