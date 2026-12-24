package core

import (
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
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

// WorkerRecoveryRecords is a worker root's ownership marker followed by its
// peer metadata, when it has any: what `cat` of the two files gives the POSIX
// recovery scan. The metadata is optional, so a problem with it never costs the
// caller the ownership marker.
func WorkerRecoveryRecords(root string) ([]byte, error) {
	records, err := os.ReadFile(filepath.Join(root, "ownership.json"))
	if err != nil {
		return nil, err
	}
	peer, err := os.ReadFile(filepath.Join(root, WorkerPeerFile))
	if err == nil {
		err = json.Unmarshal(peer, new(json.RawMessage))
	}
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			slog.Warn("could not read a worker's peer metadata; recovery uses its ownership marker alone", "error", err.Error())
		}
		return records, nil
	}
	return append(records, peer...), nil
}
