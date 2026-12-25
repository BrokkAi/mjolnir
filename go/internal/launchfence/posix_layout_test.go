//go:build unix

package launchfence

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestPosixLayoutProbeDistinguishesMissingAndInvalidRoots(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "worker root")
	// The real script through probeRoot, so its output and the absence rule
	// that reads it are checked together. want 2 is an error.
	locator := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare}
	probe := func(root string, want int) {
		t.Helper()
		present, err := probeRoot(core.ProcessExecutor{}, &locator, root, core.WorkerLaunchStateFile, "probe")
		got := map[bool]int{true: 0, false: 1}[present]
		if err != nil {
			got = 2
		}
		if got != want {
			t.Fatalf("root %q: present=%v err=%v, want %d", root, present, err, want)
		}
	}
	probe(filepath.Join(root, "nested"), 1)
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	probe(root, 1)
	if err := os.WriteFile(filepath.Join(root, core.WorkerLaunchStateFile), []byte(`{"state":"cutover"}`), 0600); err != nil {
		t.Fatal(err)
	}
	probe(root, 0)
	file := filepath.Join(dir, "not-a-directory")
	if err := os.WriteFile(file, nil, 0600); err != nil {
		t.Fatal(err)
	}
	probe(filepath.Join(file, "nested"), 2)
}
