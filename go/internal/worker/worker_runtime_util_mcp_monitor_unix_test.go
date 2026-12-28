//go:build unix

package worker

import (
	"errors"
	"testing"
)

// A failed exit watch says nothing about whether the monitor is running.
// Keep a stop effective during the direct wait, but never signal afterward.
func TestMonitorExitOrdersGroupStopAndReaping(t *testing.T) {
	for _, test := range []struct {
		name              string
		observeErr        error
		cancel            bool
		beforeWait, total int
	}{
		{"watch unsupported", errors.ErrUnsupported, false, 0, 0},
		{"stop during direct wait", errors.ErrUnsupported, true, 0, 1},
		{"observed exit", nil, false, 1, 1},
		{"stop races observed exit", nil, true, 1, 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			waiting, finish := make(chan struct{}), make(chan struct{})
			signals := 0
			wait, closeGroup := monitorExit(func() error { return test.observeErr }, func() error {
				close(waiting)
				<-finish
				return nil
			}, func() { signals++ })
			done := make(chan error, 1)
			go func() { done <- wait() }()
			<-waiting
			if signals != test.beforeWait {
				t.Errorf("signals before reaping = %d, want %d", signals, test.beforeWait)
			}
			if test.cancel {
				closeGroup(true)
				closeGroup(true)
			}
			if signals != test.total {
				t.Errorf("signals during wait = %d, want %d", signals, test.total)
			}
			close(finish)
			if err := <-done; err != nil {
				t.Errorf("successful monitor wait returned %v", err)
			}
			closeGroup(true)
			if signals != test.total {
				t.Errorf("signals = %d, want %d", signals, test.total)
			}
		})
	}
}
