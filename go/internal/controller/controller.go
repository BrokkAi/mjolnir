// Port of mj-controller/src/controller.rs (only the store ownership guard
// so far).

// Package controller is the daemon's session controller (mj-controller).
//
// Only ControllerStoreGuard is here so far, declared from the Rust source at
// 3dde0c11b because the `mj` CLI probes store ownership with it before it
// starts or replaces a daemon. The rest of the crate arrives with the Go
// daemon (milestone 3), in the same files. Items mj-controller re-exports
// from other crates are used from their own Go packages
// (store.CheckReadCompatibility, store.DatabasePath,
// workerstaging.WarmWorkerBinarySources, ...).
package controller

import (
	"fmt"
	"os"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// ControllerStoreGuard is the machine-wide advisory lock for one controller
// data store. This prevents a dashboard, server, or CLI lifecycle command
// from concurrently acting as a second controller against the same SQLite
// state and relay sessions.
//
// Rust releases it on drop; Go callers Release it (or defer Drop) on every
// path.
type ControllerStoreGuard struct {
	file             *core.FileLock
	instanceIdentity core.InstanceIdentity
}

// StoreAlreadyOwnedError is returned when another controller owns the
// store.
type StoreAlreadyOwnedError struct {
	DataDir string
}

func (e *StoreAlreadyOwnedError) Error() string {
	return fmt.Sprintf("another Mjolnir controller is already using %s; stop it before starting this command", e.DataDir)
}

// ControllerStoreGuardAcquire takes the guard for this instance's data
// directory, or fails with StoreAlreadyOwnedError.
func ControllerStoreGuardAcquire() (*ControllerStoreGuard, error) {
	return controllerStoreGuardAcquireAt(core.CurrentDataLayout().Root())
}

func controllerStoreGuardAcquireAt(directory string) (*ControllerStoreGuard, error) {
	guard, err := controllerStoreGuardTryAcquireAt(directory)
	if err != nil {
		return nil, err
	}
	if guard == nil {
		return nil, &StoreAlreadyOwnedError{DataDir: directory}
	}
	return guard, nil
}

// ControllerStoreGuardTryAcquire probes exclusivity without treating an
// owner that is still exiting as an error: nil, nil when another process
// holds the store.
func ControllerStoreGuardTryAcquire() (*ControllerStoreGuard, error) {
	return controllerStoreGuardTryAcquireAt(core.CurrentDataLayout().Root())
}

func controllerStoreGuardTryAcquireAt(directory string) (*ControllerStoreGuard, error) {
	// The lock holder starts the database writer, which migrates the store.
	if err := core.EnsureMayControlStore(directory, "own this data store"); err != nil {
		return nil, err
	}
	if err := core.CreateOwnerOnlyDirectory(directory); err != nil {
		return nil, fmt.Errorf("create controller data directory %s: %w", directory, err)
	}
	path := core.DataLayoutAt(directory).ControllerLock()
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open controller lock %s: %w", path, err)
	}
	locked, err := core.TryLockFile(file, false)
	if err != nil {
		file.Close()
		return nil, fmt.Errorf("lock controller store %s: %w", directory, err)
	}
	if !locked {
		file.Close()
		return nil, nil
	}
	lock := core.NewFileLock(file)
	// Resolved once, under the lock that serializes every writer of the
	// file. A corrupt identity fails the acquisition, naming the file.
	instance, _ := core.InstanceName()
	instanceIdentity, err := core.EnsureInstanceIdentityAt(instance, directory)
	if err != nil {
		lock.Drop()
		return nil, err
	}
	return &ControllerStoreGuard{file: lock, instanceIdentity: instanceIdentity}, nil
}

// AcquireMigrationLockAt takes `controller.lock` for a migration that
// publishes a store into directory. Unlike ControllerStoreGuardAcquire this
// does not create `instance-identity`: the migration brings the source
// store's identity, and a random one made here would have to be
// overwritten.
func AcquireMigrationLockAt(directory string) (*core.FileLock, error) {
	if err := core.EnsureMayControlStore(directory, "own this data store"); err != nil {
		return nil, err
	}
	if err := core.CreateOwnerOnlyDirectory(directory); err != nil {
		return nil, fmt.Errorf("create controller data directory %s: %w", directory, err)
	}
	path := core.DataLayoutAt(directory).ControllerLock()
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open controller lock %s: %w", path, err)
	}
	locked, err := core.TryLockFile(file, false)
	if err != nil {
		file.Close()
		return nil, fmt.Errorf("lock controller store %s: %w", directory, err)
	}
	if !locked {
		file.Close()
		return nil, &StoreAlreadyOwnedError{DataDir: directory}
	}
	return core.NewFileLock(file), nil
}

// InstanceIdentity is the ownership identity of this store, from
// `<data_dir>/instance-identity`.
func (g *ControllerStoreGuard) InstanceIdentity() core.InstanceIdentity {
	return g.instanceIdentity
}

// StartDatabaseWriter starts the sole production SQLite writer after
// controller exclusivity has been established by this guard.
func (g *ControllerStoreGuard) StartDatabaseWriter() (*store.DatabaseWriterOwner, error) {
	return store.StartDatabaseWriter(g.instanceIdentity)
}

// Release releases the store now and reports an unlock failure.
func (g *ControllerStoreGuard) Release() error {
	return g.file.Release()
}

// Drop is Rust's Drop: release if still held, logging a failure.
func (g *ControllerStoreGuard) Drop() {
	g.file.Drop()
}

// Controller is the configuration and session state the controller acts on.
//
// The dashboard holds one built from the daemon's runtime publication
// (mj-cli's LoadedDashboard::from_daemon) and edits only its local copy of
// the state; the operations on a controller arrive with the Go daemon.
type Controller struct {
	Config core.Config
	State  core.StateState
}
