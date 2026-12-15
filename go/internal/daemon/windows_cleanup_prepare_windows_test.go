//go:build windows

package daemon

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func init() {
	name := strings.TrimSuffix(strings.ToLower(filepath.Base(os.Args[0])), ".exe")
	if os.Getenv("MJ_TEST_CLEANUP_PREPARATION_SSH") != "1" || name != "ssh" {
		return
	}
	if strings.Contains(strings.Join(os.Args[1:], " "), "PROCESSOR_ARCHITECTURE") {
		fmt.Print(core.SSHStartMarker)
		fmt.Println("AMD64")
		os.Exit(0)
	}
	if err := os.WriteFile(os.Getenv("MJ_TEST_CLEANUP_PREPARATION_MARKER"), []byte("called"), 0o600); err != nil {
		os.Exit(98)
	}
	os.Exit(1)
}

func installWindowsCleanupPreparationProbe(t *testing.T, bin, marker string) {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "ssh.exe"), data, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv(core.ControlMasterEnv, "off")
	t.Setenv("MJ_TEST_CLEANUP_PREPARATION_SSH", "1")
	t.Setenv("MJ_TEST_CLEANUP_PREPARATION_MARKER", marker)
}
