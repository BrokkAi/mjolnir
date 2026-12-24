//go:build unix

package workerstaging

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Suspend skips Git capture and removes a managed checkout that this probe
// reports absent.
func TestDirectoryPresenceNeverReportsAnExistingPathAbsent(t *testing.T) {
	root := t.TempDir()
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare}
	probe := func(name string) (string, error) {
		command := DirectoryPresenceCommand(locator, filepath.Join(root, name))
		output, err := exec.Command(command.Program, command.Args...).Output()
		return string(output), err
	}
	for _, name := range []string{"file", "new\nline"} {
		if err := os.WriteFile(filepath.Join(root, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if output, err := probe(name); err == nil || output != "" {
			t.Errorf("%q: printed %q (%v), want an error", name, output, err)
		}
	}
	if output, err := probe("file/below"); err == nil || output != "" {
		t.Errorf("below a file: printed %q (%v), want an error", output, err)
	}
	if output, err := probe("missing/below"); err != nil || output != "absent\n" {
		t.Errorf("below a missing directory: printed %q (%v)", output, err)
	}
	if output, err := probe("missing"); err != nil || output != "absent\n" {
		t.Errorf("missing: printed %q (%v)", output, err)
	}
}
