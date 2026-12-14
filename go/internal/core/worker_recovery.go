package core

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
)

// WorkerOwnershipMarkers lists the ownership.json markers directly inside
// each worker root under workersRoot, in name order. It matches the depth-2
// search the POSIX recovery scan runs and skips entries that are not regular
// files.
func WorkerOwnershipMarkers(workersRoot string) ([]string, error) {
	entries, err := os.ReadDir(workersRoot)
	if err != nil {
		return nil, err
	}
	markers := []string{}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		marker := filepath.Join(workersRoot, entry.Name(), "ownership.json")
		info, err := os.Lstat(marker)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if info.Mode().IsRegular() {
			markers = append(markers, marker)
		}
	}
	return markers, nil
}
