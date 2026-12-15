//go:build !windows

package workerstaging

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestDispatchSameLaunchAppends(t *testing.T) {
	for _, initial := range []string{"", "legacy output\n"} {
		t.Run(strings.TrimSpace(initial), func(t *testing.T) {
			testDispatchSameLaunchAppends(t, initial)
		})
	}
}

func testDispatchSameLaunchAppends(t *testing.T, initial string) {
	t.Helper()
	root := filepath.Join(t.TempDir(), "worker's root")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, core.WorkerLaunchLogName("worker-owner-test"))
	if initial != "" {
		if err := os.WriteFile(path, []byte(initial), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "hel"), []byte("#!/bin/sh\necho launch-output\n"), 0700); err != nil {
		t.Fatal(err)
	}
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare}
	cmd := StartFencedWorkerCommand(locator, root, "config", "worker-owner-test", 1)
	for i := 1; i <= 2; i++ {
		if output, err := exec.Command(cmd.Program, cmd.Args...).CombinedOutput(); err != nil {
			t.Fatalf("dispatch: %v %s", err, output)
		}
		deadline := time.Now().Add(5 * time.Second)
		for {
			data, _ := os.ReadFile(path)
			if strings.Count(string(data), "launch-output") == i {
				prefix := initial
				if initial == "" {
					prefix = core.DiagnosticLogHeader
				}
				if string(data) != prefix+strings.Repeat("launch-output\n", i) {
					t.Fatalf("dispatch %d: %q", i, data)
				}
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("dispatch %d: %q", i, data)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("log mode: %v %v", info, err)
	}
}

func TestDispatchLaunchRecordsLoaderFailure(t *testing.T) {
	root := t.TempDir()
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare}
	cmd := StartFencedWorkerCommand(locator, root, "config", "missing-worker", 1)
	if output, err := exec.Command(cmd.Program, cmd.Args...).CombinedOutput(); err != nil {
		t.Fatalf("dispatch: %v %s", err, output)
	}
	path := filepath.Join(root, core.WorkerLaunchLogName("missing-worker"))
	deadline := time.Now().Add(5 * time.Second)
	for {
		data, _ := os.ReadFile(path)
		if strings.HasPrefix(string(data), core.DiagnosticLogHeader) && strings.Contains(string(data), "hel") {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("missing loader failure: %q", data)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
