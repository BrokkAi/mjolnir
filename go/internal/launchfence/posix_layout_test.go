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

// Only a worker that is not there is a missing worker. A local command that
// could not enter its working directory fails with the same "no such file or
// directory", but the installed worker is still there.
func TestALocalStartFailureMeansNoWorkerOnlyWhenTheWorkerIsMissing(t *testing.T) {
	locator := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare}
	run := func(root string, cwd *string) (bool, error) {
		t.Helper()
		command := Command(&locator, InstalledWorker(&locator, root), "read-launch", "--root", root)
		command.Cwd = cwd
		output, err := core.ProcessExecutor{}.Execute(&command)
		return InstalledUnavailable(core.ProcessExecutor{}, &locator, root, output, err)
	}
	empty := t.TempDir()
	if unavailable, err := run(empty, nil); !unavailable || err != nil {
		t.Fatalf("no worker: unavailable=%v err=%v", unavailable, err)
	}
	installed := t.TempDir()
	if err := os.WriteFile(filepath.Join(installed, "hel"), []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	gone := filepath.Join(t.TempDir(), "gone")
	if unavailable, err := run(installed, &gone); unavailable || err == nil {
		t.Fatalf("a worker that could not enter %s: unavailable=%v err=%v", gone, unavailable, err)
	}
}
