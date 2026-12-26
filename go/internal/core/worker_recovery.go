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

// WorkerRecoveryRecords is a worker root's ownership marker, then the JSON
// string "present" and its peer metadata's bytes, or "absent" when it has
// none: the records workerstaging.WorkerRecoveryRecordsCommand prints on
// POSIX, which the recovery scan decodes. Older workers wrote no peer
// metadata, so a missing one is not an error, but one that is there and
// cannot be read is, and so is a link that names nothing (#3117).
func WorkerRecoveryRecords(root string) ([]byte, error) {
	records, err := os.ReadFile(filepath.Join(root, "ownership.json"))
	if err != nil {
		return nil, err
	}
	path := filepath.Join(root, WorkerPeerFile)
	peer, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		if _, lstatErr := os.Lstat(path); !errors.Is(lstatErr, fs.ErrNotExist) {
			return nil, err
		}
		return append(records, "\n\"absent\"\n"...), nil
	}
	if err != nil {
		return nil, err
	}
	records = append(records, "\n\"present\"\n"...)
	return append(records, peer...), nil
}
