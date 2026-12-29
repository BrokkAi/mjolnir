//go:build windows

package core

import (
	"errors"
	"os/exec"
	"sync/atomic"
)

var windowsWorkerSpawns atomic.Pointer[spawnGate]

// EnableWindowsWorkerSpawnGate makes the worker's future spawns sealable.
// Worker startup calls it before starting any child processes.
func EnableWindowsWorkerSpawnGate() {
	windowsWorkerSpawns.CompareAndSwap(nil, &spawnGate{})
}

// WindowsWorkerSpawnGateActive reports whether worker startup installed the gate.
func WindowsWorkerSpawnGateActive() bool { return windowsWorkerSpawns.Load() != nil }

// SealWindowsWorkerSpawns refuses the worker's later spawns and returns once
// no admitted spawn can still add a process, before quiescence lists the job.
func SealWindowsWorkerSpawns() {
	if gate := windowsWorkerSpawns.Load(); gate != nil {
		gate.seal()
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
	return gate.start(start)
}

// PauseWindowsWorkerSpawns holds the spawn decision until a checkpoint-only
// worker finishes its initial drain; capture may then start its own processes.
func PauseWindowsWorkerSpawns() (func(), error) {
	gate := windowsWorkerSpawns.Load()
	if gate == nil {
		return nil, errors.New("worker spawn gate is not installed")
	}
	return gate.pause(), nil
}
