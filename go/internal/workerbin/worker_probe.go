package workerbin

import (
	"bytes"
	"encoding/json"
	"errors"

	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

// runProbe is `worker probe`, the POSIX worker probe's one observation of a
// root (worker_stop.go has the contract). A worker writes its records only
// while it holds the root's lock, and its exit record before it lets go.
//
//   - Lock free: the records are read under the probe's shared lock, so they
//     are a finished launch's last ones.
//   - No lock file: a worker older than the lock writes its records without
//     one. They are reported only if no lock appeared while they were read.
//   - Lock held: the records are the holder's progress, with its pid, only if
//     the same holder held the lock, and its startup record was unchanged,
//     from before the read to after it. Its exit record is written in place
//     over a reservation, so one that is not JSON yet is no record.
//
// A read error counts only once the look it belongs to holds: a look that
// the root changed under is discarded with its error and taken again. That
// repeats only while the root keeps changing, so it needs no limit.
//
// The document has no "holder" field: that field means a Windows probe to
// its readers.
func runProbe(command workerCommandProbe) error {
	type records struct {
		startup, exit json.RawMessage
		err           error
	}
	read := func() records {
		startup, exit, err := readRootRecords(command.root, command.startupName, command.exitName)
		return records{startup: startup, exit: exit, err: err}
	}
	for {
		observed, err := worker.WorkerRootOwnerProbeUnlocked(command.root, read)
		if err != nil {
			return err
		}
		var found records
		pids := []uint32{}
		switch observed.Kind {
		case worker.RootLockUnlocked:
			found = observed.Value
		case worker.RootLockMissing:
			found = read()
			again, err := worker.WorkerRootOwnerProbeUnlocked(command.root, func() struct{} { return struct{}{} })
			if err != nil {
				return err
			}
			if again.Kind != worker.RootLockMissing {
				continue
			}
		case worker.RootLockHeld:
			pid, birth, held, err := worker.HolderIdentity(command.root)
			if err != nil {
				return err
			}
			if !held {
				continue
			}
			found = read()
			startupAfter, startupAfterErr := readRootRecord(command.root, command.startupName)
			after, afterBirth, held, err := worker.HolderIdentity(command.root)
			if err != nil {
				return err
			}
			if !held || after != pid || afterBirth != birth {
				continue
			}
			if found.startup != nil && startupAfterErr == nil && !bytes.Equal(found.startup, startupAfter) {
				continue
			}
			if found.err == nil {
				found.err = startupAfterErr
			}
			if found.startup != nil && errors.Is(found.err, invalidRootRecord(command.exitName)) {
				found.exit, found.err = json.RawMessage("null"), nil
			}
			pids = append(pids, pid)
		default:
			return errors.New("unknown worker lock status")
		}
		if found.err != nil {
			return found.err
		}
		return printJSONLine(struct {
			Startup json.RawMessage `json:"startup"`
			Exit    json.RawMessage `json:"exit"`
			Pids    []uint32        `json:"pids"`
		}{found.startup, found.exit, pids})
	}
}
