package worker

import (
	"encoding/json"
	"errors"
	"fmt"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"math"
	"os"
	"path/filepath"
)

const WorkerLaunchStateFile = "worker-launch-state.json"

type LaunchState string

const (
	LaunchPending  LaunchState = "pending"
	LaunchAccepted LaunchState = "accepted"
	LaunchRevoked  LaunchState = "revoked"
)

type LaunchRecord struct {
	Revision    uint64      `json:"revision"`
	OperationID string      `json:"operation_id"`
	State       LaunchState `json:"state"`
	BuildDigest string      `json:"build_digest"`
	BootInputs  string      `json:"boot_inputs"`
}
type LaunchResult string

const (
	LaunchPublished          LaunchResult = "published"
	LaunchOccupied           LaunchResult = "occupied"
	LaunchDidRevoke          LaunchResult = "revoked"
	LaunchDidAccept          LaunchResult = "accepted"
	LaunchAlreadyAccepted    LaunchResult = "already-accepted"
	LaunchAlreadyRevoked     LaunchResult = "already-revoked"
	LaunchUnexpectedRevision LaunchResult = "unexpected-revision"
)

// ReadLaunchRecord returns a zero record for a root without a launch.
func ReadLaunchRecord(root string) (LaunchRecord, error) {
	var record LaunchRecord
	body, err := os.ReadFile(filepath.Join(root, WorkerLaunchStateFile))
	if errors.Is(err, os.ErrNotExist) {
		return record, nil
	}
	if err != nil {
		return record, err
	}
	if err = json.Unmarshal(body, &record); err != nil {
		return record, fmt.Errorf("decode launch state: %w", err)
	}
	if record.Revision == 0 || record.OperationID == "" || (record.State != LaunchPending && record.State != LaunchAccepted && record.State != LaunchRevoked) || record.BuildDigest == "" || record.BootInputs == "" {
		return record, errors.New("invalid launch state")
	}
	return record, nil
}
func (o *WorkerRootOwner) writeLaunchRecord(record LaunchRecord) error {
	if o.file == nil {
		return errors.New("worker root lock not held")
	}
	if record.Revision == math.MaxUint64 {
		return errors.New("launch revision exhausted")
	}
	record.Revision++
	body, err := json.Marshal(record)
	if err != nil {
		return err
	}
	return core.AtomicWriteExisting(filepath.Join(o.root, WorkerLaunchStateFile), body)
}
func withLaunchLock(root string, action func(*WorkerRootOwner) (LaunchResult, error)) (LaunchResult, error) {
	if err := core.CreateOwnerOnlyDirectory(root); err != nil {
		return "", err
	}
	f, err := os.OpenFile(filepath.Join(root, "worker.lock"), os.O_CREATE|os.O_RDWR, 0o666)
	if err != nil {
		return "", err
	}
	locked, err := rootOwnerTryLock(f, false)
	if err != nil {
		_ = f.Close()
		return "", err
	}
	if !locked {
		_ = f.Close()
		return LaunchOccupied, nil
	}
	owner := newWorkerRootOwner(root, core.NewFileLock(f))
	defer owner.Release()
	return action(owner)
}

// PublishLaunch compares the observed revision and state under the worker lock.
func PublishLaunch(root string, expectedRevision uint64, expectedState LaunchState, operationID, digest, inputs string) (LaunchResult, error) {
	if operationID == "" || digest == "" || inputs == "" {
		return "", errors.New("launch ID, build digest and boot inputs are required")
	}
	return withLaunchLock(root, func(o *WorkerRootOwner) (LaunchResult, error) {
		record, err := ReadLaunchRecord(o.root)
		if err != nil {
			return "", err
		}
		if record.Revision != expectedRevision || record.State != expectedState {
			return LaunchUnexpectedRevision, nil
		}
		if record.OperationID == operationID {
			switch record.State {
			case LaunchAccepted:
				return LaunchAlreadyAccepted, nil
			case LaunchRevoked:
				return LaunchAlreadyRevoked, nil
			case LaunchPending:
				// A pending launch may be republished by its owner.
			}
		}
		record.OperationID, record.State, record.BuildDigest, record.BootInputs = operationID, LaunchPending, digest, inputs
		if err := o.writeLaunchRecord(record); err != nil {
			return "", err
		}
		return LaunchPublished, nil
	})
}

// RevokeLaunch revokes only the named pending revision.
func RevokeLaunch(root string, expectedRevision uint64, operationID string) (LaunchResult, error) {
	if operationID == "" {
		return "", errors.New("launch ID is required")
	}
	return withLaunchLock(root, func(o *WorkerRootOwner) (LaunchResult, error) {
		record, err := ReadLaunchRecord(o.root)
		if err != nil {
			return "", err
		}
		if record.Revision != expectedRevision || record.OperationID != operationID {
			return LaunchUnexpectedRevision, nil
		}
		switch record.State {
		case LaunchAccepted:
			return LaunchAlreadyAccepted, nil
		case LaunchRevoked:
			return LaunchAlreadyRevoked, nil
		case LaunchPending:
		default:
			return LaunchUnexpectedRevision, nil
		}
		record.State = LaunchRevoked
		if err := o.writeLaunchRecord(record); err != nil {
			return "", err
		}
		return LaunchDidRevoke, nil
	})
}

// AcceptLaunch compares the boot inputs while holding the root lock, which remains held.
func (o *WorkerRootOwner) AcceptLaunch(expectedRevision uint64, operationID, digest, inputs string) (LaunchResult, error) {
	if o.file == nil {
		return "", errors.New("worker root lock not held")
	}
	record, err := ReadLaunchRecord(o.root)
	if err != nil {
		return "", err
	}
	if record.Revision != expectedRevision || record.OperationID != operationID || record.State != LaunchPending || record.BuildDigest != digest || record.BootInputs != inputs {
		return LaunchUnexpectedRevision, nil
	}
	record.State = LaunchAccepted
	if err := o.writeLaunchRecord(record); err != nil {
		return "", err
	}
	return LaunchDidAccept, nil
}
