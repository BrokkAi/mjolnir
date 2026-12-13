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
	root := t.TempDir()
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
			data, _ := os.ReadFile(filepath.Join(root, core.WorkerLaunchLogName("worker-owner-test")))
			if strings.Count(string(data), "launch-output") == i {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("dispatch %d: %q", i, data)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	info, err := os.Stat(filepath.Join(root, core.WorkerLaunchLogName("worker-owner-test")))
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("log mode: %v %v", info, err)
	}
}
