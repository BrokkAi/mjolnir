//go:build windows

package core

import (
	"errors"
	"os/exec"
	"sync"
	"sync/atomic"
)

type windowsWorkerSpawnGate struct {
	mu     sync.Mutex
	sealed bool
}

var windowsWorkerSpawns atomic.Pointer[windowsWorkerSpawnGate]

// EnableWindowsWorkerSpawnGate makes the worker's future spawns sealable.
// Worker startup calls it before starting any child processes.
func EnableWindowsWorkerSpawnGate() {
	windowsWorkerSpawns.CompareAndSwap(nil, &windowsWorkerSpawnGate{})
}

// WindowsWorkerSpawnGateActive reports whether worker startup installed the gate.
func WindowsWorkerSpawnGateActive() bool { return windowsWorkerSpawns.Load() != nil }

// SealWindowsWorkerSpawns serializes the final spawn decision with quiescence.
func SealWindowsWorkerSpawns() {
	if gate := windowsWorkerSpawns.Load(); gate != nil {
		gate.mu.Lock()
		gate.sealed = true
		gate.mu.Unlock()
	}
}

func spawnChild(command *exec.Cmd) error {
	return withWindowsSpawnGate(command.Start)
}

func withWindowsSpawnGate(start func() error) error {
	gate := windowsWorkerSpawns.Load()
	if gate == nil {
		return start()
	}
	gate.mu.Lock()
	defer gate.mu.Unlock()
	if gate.sealed {
		return errors.New("worker is quiescing its checkout")
	}
	return start()
}

// PauseWindowsWorkerSpawns holds the spawn decision until a checkpoint-only
// worker finishes its initial drain; capture may then start its own processes.
func PauseWindowsWorkerSpawns() (func(), error) {
	gate := windowsWorkerSpawns.Load()
	if gate == nil {
		return nil, errors.New("worker spawn gate is not installed")
	}
	gate.mu.Lock()
	return gate.mu.Unlock, nil
}
