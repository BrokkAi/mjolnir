package workerbin

import (
	"encoding/json"
	"errors"

	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

// runProbe is `worker probe`, the POSIX worker probe's one observation of a
// root (worker_stop.go has the contract). A worker writes its records only
// while it holds the root's lock, and its exit record before it lets go,
// so the records read under the probe's shared lock are a finished launch's
// last ones. While a worker holds the lock, the records are its progress
// and its pid is the holder's.
//
// Each look that the root changed under ends in another look. That repeats
// only while the lock keeps changing hands, so it needs no limit.
//
// The document has no "holder" field: that field means a Windows probe to
// its readers.
func runProbe(command workerCommandProbe) error {
	type records struct {
		startup, exit json.RawMessage
		err           error
	}
	// liveRecords reads records a worker may be writing: its exit record is
	// written in place over a reservation, so it can be read half written,
	// and a half-written record is no record yet.
	liveRecords := func() (records, error) {
		startup, err := readRootRecord(command.root, command.startupName)
		if err != nil {
			return records{}, err
		}
		exit, err := readRootRecord(command.root, command.exitName)
		var invalid invalidRootRecord
		if errors.As(err, &invalid) {
			exit, err = json.RawMessage("null"), nil
		}
		return records{startup: startup, exit: exit}, err
	}
	for {
		observed, err := worker.WorkerRootOwnerProbeUnlocked(command.root, func() records {
			startup, exit, err := readRootRecords(command.root, command.startupName, command.exitName)
			return records{startup: startup, exit: exit, err: err}
		})
		if err != nil {
			return err
		}
		var found records
		pids := []uint32{}
		switch observed.Kind {
		case worker.RootLockUnlocked:
			found = observed.Value
		case worker.RootLockMissing:
			// A worker older than the lock writes its records without
			// one. They are its records only if no worker has created the
			// lock since: one that has may be starting.
			if found, err = liveRecords(); err != nil {
				return err
			}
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
			if found, err = liveRecords(); err != nil {
				return err
			}
			// The records are this holder's only if it still holds the
			// lock now that they are read.
			after, afterBirth, held, err := worker.HolderIdentity(command.root)
			if err != nil {
				return err
			}
			if !held || after != pid || afterBirth != birth {
				continue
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
