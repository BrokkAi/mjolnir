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
	for _, initial := range []string{"", "legacy output\n"} {
		t.Run(strings.TrimSpace(initial), func(t *testing.T) {
			testWindowsDetachedLaunchLogAppends(t, initial)
		})
	}
}

func testWindowsDetachedLaunchLogAppends(t *testing.T, initial string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), WorkerLaunchLogName("worker-owner-test"))
	if initial != "" {
		if err := os.WriteFile(path, []byte(initial), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for i := 1; i <= 2; i++ {
		cmd := exec.Command("cmd.exe", "/c", "echo launch-output")
		if _, _, err := SpawnDetachedWorkerWindows(cmd, path, true); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(10 * time.Second)
		for {
			data, _ := os.ReadFile(path)
			if strings.Count(string(data), "launch-output") == i {
				prefix := initial
				if initial == "" {
					prefix = DiagnosticLogHeader
				}
				if string(data) != prefix+strings.Repeat("launch-output\r\n", i) {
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
}
