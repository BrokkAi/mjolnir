//go:build windows

package worker

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"golang.org/x/sys/windows"
)

func TestLaunchStateLongPathConcurrentReader(t *testing.T) {
	root := t.TempDir()
	for len(root) < 300 {
		root = filepath.Join(root, strings.Repeat("longpath", 8))
	}
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	result, err := PublishLaunch(root, 0, "", "initial", "digest", "boot")
	if err != nil || result != LaunchPublished {
		t.Fatalf("initial: %s %v", result, err)
	}
	stop := make(chan struct{})
	ready := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		for first := true; ; first = false {
			_, err := core.ReadSharedFile(filepath.Join(root, WorkerLaunchStateFile))
			if err != nil {
				done <- err
				return
			}
			if first {
				close(ready)
			}
			select {
			case <-stop:
				done <- nil
				return
			default:
			}
		}
	}()
	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("initial read: %v", err)
	}
	defer func() {
		close(stop)
		if err := <-done; err != nil {
			t.Errorf("read: %v", err)
		}
	}()
	revision := uint64(1)
	id := "initial"
	for i := range 50 {
		// Keep the destination open across the replace, forcing the shared-reader case.
		held, err := core.OpenWindowsFile(filepath.Join(root, WorkerLaunchStateFile), windows.GENERIC_READ, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL)
		if err != nil {
			t.Fatal(err)
		}
		result, err = RevokeLaunch(root, revision, id)
		closeErr := held.Close()
		if err != nil || result != LaunchDidRevoke || closeErr != nil {
			t.Fatalf("revoke %d: %s %v close: %v", i, result, err, closeErr)
		}
		revision++
		id = fmt.Sprint(i)
		held, err = core.OpenWindowsFile(filepath.Join(root, WorkerLaunchStateFile), windows.GENERIC_READ, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL)
		if err != nil {
			t.Fatal(err)
		}
		result, err = PublishLaunch(root, revision, LaunchRevoked, id, "digest", "boot")
		closeErr = held.Close()
		if err != nil || result != LaunchPublished || closeErr != nil {
			t.Fatalf("publish %d: %s %v close: %v", i, result, err, closeErr)
		}
		revision++
	}
}
