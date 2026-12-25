//go:build !windows

package daemon

import (
	"os"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func installWindowsCleanupPreparationProbe(t *testing.T, bin, marker string) {
	t.Helper()
	script := "#!/bin/sh\nprintf called > " + core.PosixQuote(marker) + "\nexit 1\n"
	core.InstallScriptOnlyFake(bin, "ssh", script)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}
