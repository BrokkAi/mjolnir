// Port of mj-core/src/worker_suspend.rs: WorkerIdentity::is_alive elsewhere.

//go:build !linux && !darwin && !windows

package core

import "errors"

func CurrentWorkerIdentity() (WorkerIdentity, error) {
	return WorkerIdentity{}, errors.New("process identity unavailable on this platform")
}

func workerIdentityIsAlive(WorkerIdentity) (bool, error) {
	return false, errors.New("process identity unavailable on this platform")
}
