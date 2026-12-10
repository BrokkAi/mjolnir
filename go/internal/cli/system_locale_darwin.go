package cli

import (
	"os/exec"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// SystemLocales is the languages macOS prefers, best first, for a process
// whose environment names none (a program started from the Dock or by a
// service has no LANG).
func SystemLocales() []string {
	output, err := core.RunWithInput(exec.Command("/usr/bin/defaults", "read", "-g", "AppleLanguages"), nil)
	if err != nil {
		return nil
	}
	return parseAppleLanguages(string(output.Stdout))
}
