package worker

import (
	"fmt"

	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// WindowsCleanup stops the owner before removing exactly the requested paths.
// Paths may be files or directories; the removal leaves missing paths alone,
// never enters a directory link, and retries while another process still
// holds a file, as the local Windows cleanup does (targets.RemoveWindowsTree).
func WindowsCleanup(root string, stop bool, paths []string) error {
	if stop {
		if err := WorkerStopStop(root, 0); err != nil {
			return fmt.Errorf("stop worker in %s: %w", root, err)
		}
	}
	for _, path := range paths {
		if err := targets.RemoveWindowsTree(path, nil); err != nil {
			return err
		}
	}
	return nil
}
