// Port of mj-worker/src/work_facts/macos.rs.
//
// ps reader for the process scan. macOS has no /proc; the kernel's process
// list has no command lines, and `ps -E` appends a process's environment to
// its command line, which is how the session marker is found.
//
// Rust compiles the parsing here everywhere so it is tested on every
// platform, and runs it on macOS only; so does Go. readTable, which runs ps
// for a scan, is in work_facts_macos_darwin.go.

package worker

import (
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// ownPsCommand is the command line ps shows for itself when run with args.
// The ps of another scan is a child of the worker that started after the
// harness was configured, so it would be reported as the agent's work without
// this.
//
//nolint:unused // work_facts_macos_darwin.go uses it
func ownPsCommand(args []string) string {
	return "ps " + strings.Join(args, " ")
}

//nolint:unused // work_facts_macos_darwin.go uses it
func ps(args []string) (string, error) {
	command := exec.Command("ps", args...)
	command.Env = append(os.Environ(), "LC_ALL=C")
	output, err := core.RunWithInput(command, nil)
	if err != nil {
		return "", fmt.Errorf("run ps: %w", err)
	}
	if !output.Status.Success() {
		return "", fmt.Errorf("ps failed with %s", workFactsExitStatus(output.Status))
	}
	return fromUTF8Lossy(output.Stdout), nil
}

// commandListing and environmentListing are the ps arguments of a scan: every
// process's command, alone and followed by its environment.
//
//nolint:unused // work_facts_macos_darwin.go uses them
var (
	commandListing     = []string{"-axww", "-o", "pid=,command="}
	environmentListing = []string{"-axwwE", "-o", "pid=,command="}
)

// classifyMarker is whether a process's environment carries the session
// marker, from the line `ps -E` printed for it (nil when it printed none).
// `ps -E` appends a process's environment to its command; for a process of
// the same user whose environment it cannot show it prints the command
// alone, which is the case reported as unreadable rather than as an absent
// marker (the Linux reader does the same for a refused read). A process of
// another user is not this session's and stays absent.
func classifyMarker(environmentLine *string, command string, sameUser bool, wanted string) WorkFactsMarker {
	if environmentLine == nil {
		return WorkFactsMarkerAbsent
	}
	// The line is `pid command... ENV=value ...`.
	words := strings.Fields(*environmentLine)
	if len(words) > 0 {
		words = words[1:]
	}
	switch {
	case slices.Contains(words, wanted):
		return WorkFactsMarkerPresent
	case sameUser && strings.Join(words, " ") == command:
		return WorkFactsMarkerUnreadable
	}
	return WorkFactsMarkerAbsent
}
