//go:build windows

package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

type SuspendSignal struct {
	root         string
	worker       core.WorkerIdentity
	lastRejected *core.SuspendRequest
}

// InstallSuspendSignal publishes capability after worker startup installs its job and spawn gate.
func InstallSuspendSignal(root string) (*SuspendSignal, error) {
	if !core.WindowsWorkerSpawnGateActive() {
		return nil, nil
	}
	identity, err := core.CurrentWorkerIdentity()
	if err != nil {
		return nil, err
	}
	if err := core.WorkerSuspendWrite(root, core.WorkerSuspendCapability, identity); err != nil {
		return nil, err
	}
	return &SuspendSignal{root: root, worker: identity}, nil
}

// A durable record is also polled when the sender dies before its reply.
func (s *SuspendSignal) wait(ctx context.Context) (core.SuspendRequest, error) {
	for {
		request, err := s.pollRequest()
		if err != nil {
			return core.SuspendRequest{}, err
		}
		if request != nil {
			return *request, nil
		}
		timer := time.NewTimer(time.Second)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return core.SuspendRequest{}, ctx.Err()
		}
	}
}

// RequestSuspend delivers the legacy stop through the durable record.
func RequestSuspend(root, operation, checkout string, childSessions []string) error {
	_, err := requestWithGate(root, operation, checkout, childSessions, false, true, func(bool) {})
	return err
}

func requestQuiescenceOnHost(root, operation, checkout string, childSessions []string, setQuiesced func(bool)) (*core.SuspendRequest, error) {
	return requestWithGate(root, operation, checkout, childSessions, true, false, setQuiesced)
}

func suspendWorkerWake(root string, identity core.WorkerIdentity) (func(), error) {
	alive, err := identity.IsAlive()
	if err != nil {
		return nil, err
	}
	if !alive {
		return nil, errors.New("worker exited before confirming checkout quiescence")
	}
	holder, held, err := Holder(root)
	if err != nil {
		return nil, err
	}
	if !held || holder != identity.Pid {
		return nil, errors.New("worker no longer owns the requested checkout")
	}
	return func() {}, nil
}

func sealSuspendSpawns() { core.SealWindowsWorkerSpawns() }

// Windows suspend keeps the checkout and resumes in it, so outside holders do
// not block it. Move must check them before restoring a saved copy (#2127).
func checkWindowsCheckoutHolders(string) error { return nil }

// windowsSuspendAfterListing is a test-only interleaving point.
var windowsSuspendAfterListing func() error

// borrowedWindowsIdentity reads the worker's existing control identity. Strict
// borrower teardown removes a root only after stopping its named job.
func borrowedWindowsIdentity(root, childID string) (*core.WorkerIdentity, error) {
	if err := core.ValidateSessionID(childID); err != nil {
		return nil, err
	}
	childRoot := filepath.Join(filepath.Dir(root), childID)
	path := filepath.Join(childRoot, core.WorkerStartupFile)
	body, err := core.ReadSharedFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		// Strict teardown removes the root only after the worker job stops.
		if _, rootErr := os.Stat(childRoot); errors.Is(rootErr, fs.ErrNotExist) {
			return nil, nil
		} else if rootErr != nil {
			return nil, rootErr
		}
	}
	if err != nil {
		return nil, fmt.Errorf("read borrowed worker identity %s: %w", childID, err)
	}
	var record struct {
		PID   uint32 `json:"pid"`
		Birth string `json:"process_birth"`
	}
	if err := json.Unmarshal(body, &record); err != nil {
		return nil, fmt.Errorf("decode borrowed worker identity %s: %w", childID, err)
	}
	identity, err := core.WindowsWorkerIdentity(record.PID, record.Birth)
	if err != nil {
		return nil, fmt.Errorf("borrowed worker %s: %w", childID, err)
	}
	return &identity, nil
}

func terminateSessionProcesses(root, sessionID string, capture *core.SuspendCapture, cooperative bool) error {
	if !cooperative {
		if _, err := core.ValidateCaptureAcceptance(root, capture); err != nil {
			return err
		}
		resume, err := core.PauseWindowsWorkerSpawns()
		if err != nil {
			return err
		}
		defer resume()
	}
	identity, err := core.CurrentWorkerIdentity()
	if err != nil {
		return err
	}
	for _, childID := range capture.ChildSessions {
		child, err := borrowedWindowsIdentity(root, childID)
		if err != nil {
			return err
		}
		if child == nil {
			continue
		}
		if *child == identity {
			return errors.New("borrowed worker identity matches the owner")
		}
		job, found, err := core.OpenWorkerJob(*child)
		if err != nil {
			return err
		}
		if !found {
			alive, err := child.IsAlive()
			if err != nil {
				return err
			}
			if alive {
				return fmt.Errorf("borrowed worker %s is alive but its job is missing", childID)
			}
			continue
		}
		err = drainWindowsSuspendJob(root, capture, job, nil, cooperative)
		job.Close()
		if err != nil {
			return fmt.Errorf("drain borrowed worker %s: %w", childID, err)
		}
	}
	job, found, err := core.OpenWorkerJob(identity)
	if err != nil {
		return err
	}
	if !found {
		return errors.New("worker job is missing during checkout quiescence")
	}
	defer job.Close()
	if err := drainWindowsSuspendJob(root, capture, job, &identity, cooperative); err != nil {
		return err
	}
	return checkWindowsCheckoutHolders(capture.Checkout)
}

func drainWindowsSuspendJob(root string, capture *core.SuspendCapture, job *core.OwnedJob, owner *core.WorkerIdentity, cooperative bool) error {
	var waitingFor []uint32
	for {
		ids, err := job.WorkerProcessIDs()
		if err != nil {
			return err
		}
		if owner != nil && windowsSuspendAfterListing != nil {
			if err := windowsSuspendAfterListing(); err != nil {
				return err
			}
		}
		members, err := job.WorkerMembers(ids)
		if err != nil {
			return err
		}
		var survivors []uint32
		for _, member := range members {
			if owner != nil && member == *owner {
				continue
			}
			if err := job.TerminateWorkerMember(member); err != nil {
				return fmt.Errorf("terminate session process %d: %w", member.Pid, err)
			}
			survivors = append(survivors, member.Pid)
		}
		// Only a raw snapshot with no drainable members is stable: owner spawns
		// are sealed (or paused for initial capture), and only job members can add members.
		done := len(ids) == 0 && owner == nil
		if owner != nil {
			present := false
			for _, pid := range ids {
				if pid == owner.Pid {
					present = true
				}
			}
			if !present {
				return errors.New("worker is missing from its job")
			}
			done = len(ids) == 1
		}
		if done {
			return nil
		}
		slices.Sort(survivors)
		if cooperative && !slices.Equal(waitingFor, survivors) {
			progress := core.SuspendProgress{Operation: capture.Operation, RemainingPids: survivors}
			if err := core.WorkerSuspendWrite(root, core.WorkerSuspendProgress, progress); err != nil {
				return err
			}
			waitingFor = survivors
		}
		time.Sleep(workerStopPollInterval)
	}
}
