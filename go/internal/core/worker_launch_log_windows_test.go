//go:build windows

package core

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestWindowsDetachedLaunchLogAppends(t *testing.T) {
	parent := filepath.Join(aclTestShared(t), "logs")
	path := filepath.Join(parent, WorkerLaunchLogName("worker-owner-test"))
	for i := 1; i <= 2; i++ {
		if i == 2 {
			// Previously created logs may inherit a shared directory's grants.
			aclTestSet(t, path, "(A;;FA;;;WD)")
		}
		cmd := exec.Command("cmd.exe", "/c", "echo launch-output")
		if _, _, err := SpawnDetachedWorkerWindows(cmd, path, true); err != nil {
			t.Fatal(err)
		}
		aclTestPrivate(t, parent, true)
		aclTestPrivate(t, path, false)
		deadline := time.Now().Add(10 * time.Second)
		for {
			data, _ := os.ReadFile(path)
			if strings.Count(string(data), "launch-output") == i {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("dispatch %d: %q", i, data)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
}
