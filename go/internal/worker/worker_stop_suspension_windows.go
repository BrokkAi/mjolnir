//go:build windows

package worker

import (
	"context"
	"errors"
	"fmt"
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

// checkWindowsCheckoutHolders is the reserved owner for the pending holder decision.
func checkWindowsCheckoutHolders(string) error { return nil }

// windowsSuspendAfterListing is a test-only interleaving point.
var windowsSuspendAfterListing func() error

func terminateSessionProcesses(root, sessionID string, capture *core.SuspendCapture, cooperative bool) error {
	if !cooperative {
		if err := core.ValidateCaptureAcceptance(root, capture); err != nil {
			return err
		}
	}
	identity, err := core.CurrentWorkerIdentity()
	if err != nil {
		return err
	}
	job, found, err := core.OpenWorkerJob(identity)
	if err != nil {
		return err
	}
	if !found {
		return errors.New("worker job is missing during checkout quiescence")
	}
	defer job.Close()
	var waitingFor []uint32
	for {
		members, err := job.WorkerMembers()
		if err != nil {
			return err
		}
		if windowsSuspendAfterListing != nil {
			if err := windowsSuspendAfterListing(); err != nil {
				return err
			}
		}
		var survivors []uint32
		for _, member := range members {
			if member == identity {
				continue
			}
			if err := job.TerminateWorkerMember(member); err != nil {
				return fmt.Errorf("terminate session process %d: %w", member.Pid, err)
			}
			survivors = append(survivors, member.Pid)
		}
		if len(survivors) == 0 {
			break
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
	return checkWindowsCheckoutHolders(capture.Checkout)
}
