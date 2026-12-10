package cli

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// The command line in French: the help of the root and of two commands (one
// whose values have help of their own), and what the parser says for an
// unknown command and for a missing argument. Command names, flags, values and
// placeholders stay English; the sentences around them are French.
func TestCommandLineHelpAndUsageErrorsInFrenchGolden(t *testing.T) {
	unsetHelpEnvironment(t)
	t.Cleanup(func() { l10n.Configure("") })
	l10n.Configure("fr")
	var output strings.Builder
	for _, args := range [][]string{{"--help"}, {"acp", "--help"}, {"sessions", "-h"}, {"nosuch"}, {"prompt"}, {"sessions", "--workspce"}} {
		var stdout, stderr bytes.Buffer
		code := Main(args, &stdout, &stderr, DaemonHooks{})
		fmt.Fprintf(&output, "=== mj %s (exit %d) ===\n%s", strings.Join(args, " "), code, stdout.String())
		if stderr.Len() > 0 {
			fmt.Fprintf(&output, "--- standard error ---\n%s", stderr.String())
		}
	}
	core.AssertGolden(t, "testdata", "help-fr", output.String())
}
