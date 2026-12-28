package worker

import (
	"fmt"

	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// WindowsCleanup stops the owner before removing exactly the requested paths.
// Paths may be files or directories; os.RemoveAll leaves missing paths alone
// and, on Windows, handles long paths, read-only files and directory links,
// and targets.RemoveWindowsTree retries it while another process still holds
// a file.
func WindowsCleanup(root string, stop bool, paths []string) error {
	if stop {
		if err := WorkerStopStop(root, 0); err != nil {
			return fmt.Errorf("stop worker in %s: %w", root, err)
		}
	}
	for _, path := range paths {
		if err := targets.RemoveWindowsTree(path); err != nil {
			return err
		}
	}
	return nil
}
