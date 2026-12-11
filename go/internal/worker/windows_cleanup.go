package worker

import (
	"fmt"
	"os"
	"time"
)

// WindowsCleanup stops the owner before removing exactly the requested paths.
// Paths may be files or directories; os.RemoveAll leaves missing paths alone
// and, on Windows, handles long paths, read-only files and directory links.
func WindowsCleanup(root string, stop bool, paths []string) error {
	if stop {
		if err := WorkerStopStop(root, 0); err != nil {
			return fmt.Errorf("stop worker in %s: %w", root, err)
		}
	}
	for _, path := range paths {
		// The former Windows cleanup retried sharing failures while proxy
		// processes released their handles: 20 attempts, 250 ms apart.
		for attempt := 1; ; attempt++ {
			err := os.RemoveAll(path)
			if err == nil {
				break
			}
			if attempt == 20 || !windowsCleanupHeld(err) {
				return fmt.Errorf("remove %s: %w", path, err)
			}
			time.Sleep(250 * time.Millisecond)
		}
	}
	return nil
}
