//go:build !windows

package daemon

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func installWindowsCleanupPreparationProbe(t *testing.T, bin, marker string) {
	t.Helper()
	script := "#!/bin/sh\nprintf called > " + core.PosixQuote(marker) + "\nexit 1\n"
	if err := os.WriteFile(filepath.Join(bin, "ssh"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}
