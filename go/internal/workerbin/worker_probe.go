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
// The document has no "holder" field: that field means a Windows probe to
// its readers.
func runProbe(command workerCommandProbe) error {
	type records struct {
		startup, exit json.RawMessage
		err           error
	}
	for {
		observed, err := worker.WorkerRootOwnerProbeUnlocked(command.root, func() records {
			startup, exit, err := readRootRecords(command.root, command.startupName, command.exitName)
			return records{startup: startup, exit: exit, err: err}
		})
		if err != nil {
			return err
		}
		found := records{startup: json.RawMessage("null"), exit: json.RawMessage("null")}
		pids := []uint32{}
		switch observed.Kind {
		case worker.RootLockUnlocked:
			found = observed.Value
		case worker.RootLockMissing:
			// No worker has taken the lock yet, so a record that appears
			// now belongs to one starting, not to one that finished.
		case worker.RootLockHeld:
			pid, held, err := worker.Holder(command.root)
			if err != nil {
				return err
			}
			if !held {
				// The worker let go after the first look, so its last
				// records are now readable under the lock. Looking again
				// repeats only if another worker takes the lock meanwhile.
				continue
			}
			pids = append(pids, pid)
			if found.startup, err = readRootRecord(command.root, command.startupName); err != nil {
				return err
			}
			// The holder writes its exit record in place over a
			// reservation, before it disconnects its clients and lets go,
			// so the record can be read before the lock is free and can be
			// read half written. A half-written record is no record yet.
			found.exit, err = readRootRecord(command.root, command.exitName)
			var invalid invalidRootRecord
			if errors.As(err, &invalid) {
				found.exit, err = json.RawMessage("null"), nil
			}
			if err != nil {
				return err
			}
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
