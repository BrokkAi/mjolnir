package worker

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// sweepLaunchLogs runs under the root lock before publishing a new launch.
func sweepLaunchLogs(root, current string) error {
	entries, err := os.ReadDir(root)
	if err != nil {
		return fmt.Errorf("read launch logs: %w", err)
	}
	for _, entry := range entries {
		name := entry.Name()
		id, ok := strings.CutPrefix(name, "worker-launch-")
		if !ok {
			continue
		}
		id, ok = strings.CutSuffix(id, ".log")
		if !ok || !ValidLaunchID(id) || name == core.WorkerLaunchLogName(current) || entry.IsDir() {
			continue
		}
		if err := os.Remove(filepath.Join(root, name)); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove launch log %s: %w", name, err)
		}
	}
	return nil
}
