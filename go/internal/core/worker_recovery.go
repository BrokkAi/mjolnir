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

// WorkerRecoveryRecords is a worker root's ownership marker followed by what
// the root holds of its peer metadata, as workerstaging's
// WorkerRecoveryRecordsCommand prints them on POSIX: the JSON string "present",
// the bytes of peer.json and "ok"; "absent" when there is no peer.json; or
// "unreadable" when it is there and cannot be read, a link to nothing
// included. A problem with peer.json never costs the marker (#3117).
func WorkerRecoveryRecords(root string) ([]byte, error) {
	records, err := os.ReadFile(filepath.Join(root, "ownership.json"))
	if err != nil {
		return nil, err
	}
	path := filepath.Join(root, WorkerPeerFile)
	peer, err := os.ReadFile(path)
	if err == nil {
		records = append(records, "\n\"present\"\n"...)
		records = append(records, peer...)
		return append(records, "\n\"ok\"\n"...), nil
	}
	if _, lstatErr := os.Lstat(path); errors.Is(err, fs.ErrNotExist) && errors.Is(lstatErr, fs.ErrNotExist) {
		return append(records, "\n\"absent\"\n"...), nil
	}
	return append(records, "\n\"unreadable\"\n"...), nil
}
