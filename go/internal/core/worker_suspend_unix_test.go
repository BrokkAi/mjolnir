//go:build linux || darwin

package core

import "testing"

func TestImpossibleWorkerPIDsAreDead(t *testing.T) {
	for _, pid := range []uint32{0, ^uint32(0)} {
		alive, err := (WorkerIdentity{Pid: pid}).IsAlive()
		if alive || err != nil {
			t.Errorf("PID %d: IsAlive() = (%v, %v), want (false, nil)", pid, alive, err)
		}
	}
}
