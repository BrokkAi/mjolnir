//go:build !windows

package workerstaging

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestInstalledFenceDetectsOldWorkerAndMissingExecutable(t *testing.T) {
	root := t.TempDir()
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root}
	_, supported, err := ReadInstalledLaunchFence(core.ProcessExecutor{}, locator, root)
	if err != nil || supported {
		t.Fatalf("missing worker: supported %v, error %v", supported, err)
	}
	// This is the clap rejection emitted by the old-worker fixture used in
	// TestProbingStoppingAndClosingARootWithAnOldWorkerRunTheRootsControlWorker.
	old := "#!/bin/sh\necho \"error: unrecognized subcommand '$2'\" >&2\nexit 2\n"
	if err := os.WriteFile(filepath.Join(root, "hel"), []byte(old), 0700); err != nil {
		t.Fatal(err)
	}
	_, supported, err = ReadInstalledLaunchFence(core.ProcessExecutor{}, locator, root)
	if err != nil || supported {
		t.Fatalf("old worker: supported %v, error %v", supported, err)
	}
	// An unrelated CLI failure must not be interpreted as an old worker.
	if err := os.WriteFile(filepath.Join(root, "hel"), []byte("#!/bin/sh\necho broken >&2\nexit 2\n"), 0700); err != nil {
		t.Fatal(err)
	}
	_, _, err = ReadInstalledLaunchFence(core.ProcessExecutor{}, locator, root)
	if err == nil {
		t.Fatal("unrelated failure treated as legacy")
	}
}
