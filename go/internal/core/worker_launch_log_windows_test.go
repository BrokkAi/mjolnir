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
	path := filepath.Join(t.TempDir(), WorkerLaunchLogName("worker-owner-test"))
	for i := 1; i <= 2; i++ {
		cmd := exec.Command("cmd.exe", "/c", "echo launch-output")
		if _, _, err := SpawnDetachedWorkerWindows(cmd, path, true); err != nil {
			t.Fatal(err)
		}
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
