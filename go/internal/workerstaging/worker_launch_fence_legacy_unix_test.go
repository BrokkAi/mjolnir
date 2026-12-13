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

func TestWorkerRootFenceUsesInstalledRecord(t *testing.T) {
	root := t.TempDir()
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root}
	for _, tc := range []struct {
		script string
		fenced bool
	}{
		{"exit 2", false},
		{"printf '%s' '{\"revision\":0,\"state\":\"\"}'", false},
		{"printf '%s' '{\"revision\":1,\"state\":\"cutover\"}'", true},
	} {
		script := "#!/bin/sh\n" + tc.script + "\n"
		if tc.script == "exit 2" {
			script = "#!/bin/sh\necho 'unrecognized subcommand' >&2\nexit 2\n"
		}
		if err := os.WriteFile(filepath.Join(root, "hel"), []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
		_, fenced, err := ReadWorkerRootFence(core.ProcessExecutor{}, locator, root)
		if err != nil || fenced != tc.fenced {
			t.Fatalf("%s: fenced=%t err=%v", tc.script, fenced, err)
		}
	}
}
