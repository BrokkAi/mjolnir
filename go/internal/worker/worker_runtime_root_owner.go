// Port of mj-worker/src/worker_runtime/root_owner.rs.

// Exclusive ownership of every mutable file in a worker root. The Unix-only
// methods are in worker_runtime_root_owner_unix.go.

package worker

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// ExitRecordGate serializes every exit-record writer for one worker run
// (ordinary errors, clean shutdown, and panics on any thread) so only the
// first writer writes and no second write can overlap or clobber it. The
// zero value is ready; copies share the gate through the pointer.
type ExitRecordGate struct {
	state *exitRecordGateState
}

type exitRecordGateState struct {
	mutex    sync.Mutex
	recorded bool
}

// NewExitRecordGate returns a gate that has recorded nothing yet.
func NewExitRecordGate() ExitRecordGate {
	return ExitRecordGate{state: new(exitRecordGateState)}
}

// RecordOnce runs write under the gate if no exit record has been written
// yet, and reports whether it did.
func (g ExitRecordGate) RecordOnce(write func()) bool {
	g.state.mutex.Lock()
	defer g.state.mutex.Unlock()
	if g.state.recorded {
		return false
	}
	g.state.recorded = true
	write()
	return true
}

// RecordOnceNonblocking is the variant for panic hooks: it serializes against
// ordinary exit writes, skips if an exit record is already being written or
// has been recorded (avoiding both overlap and same-goroutine re-entrant
// deadlock), and does not permanently seal the gate so a recovered task panic
// can still be superseded by the worker's actual exit record.
func (g ExitRecordGate) RecordOnceNonblocking(write func()) bool {
	if !g.state.mutex.TryLock() {
		return false
	}
	defer g.state.mutex.Unlock()
	if g.state.recorded {
		return false
	}
	write()
	return true
}

// WorkerRootOwner holds a worker root's `worker.lock` for as long as it
// lives. Release is Rust's Drop.
type WorkerRootOwner struct {
	root     string
	attempt  string
	file     *core.FileLock
	exitGate ExitRecordGate
	launchMu sync.Mutex
}

func newWorkerRootOwner(root string, file *core.FileLock) *WorkerRootOwner {
	return &WorkerRootOwner{root: root, file: file, exitGate: NewExitRecordGate()}
}

// RootLockProbeKind says what a lock probe of a worker root found.
type RootLockProbeKind int

const (
	// RootLockMissing means no worker has ever run in the root.
	RootLockMissing RootLockProbeKind = iota
	// RootLockUnlocked means no worker holds the lock; the inspection ran.
	RootLockUnlocked
	// RootLockHeld means a worker holds the lock.
	RootLockHeld
)

// RootLockProbe is the outcome of WorkerRootOwnerProbeUnlocked: Value is
// what the inspection returned when the kind is RootLockUnlocked.
type RootLockProbe[T any] struct {
	Kind  RootLockProbeKind
	Value T
}

const probeHoldAllowance = 250 * time.Millisecond

// WorkerRootOwnerIsHeld reports whether a worker holds the lock of `root`
// right now. A missing lock file means no worker has ever run there, which
// is the same answer. The probe takes a shared lock and drops it at once, so
// concurrent probes agree and only a starting worker could notice it (see
// WorkerRootOwnerAcquire).
func WorkerRootOwnerIsHeld(root string) (bool, error) {
	probe, err := WorkerRootOwnerProbeUnlocked(root, func() struct{} { return struct{}{} })
	if err != nil {
		return false, err
	}
	return probe.Kind == RootLockHeld, nil
}

// WorkerRootOwnerProbeUnlocked takes the shared lock of `root` and runs
// inspect while holding it, so no worker can start meanwhile. A lock a
// worker holds, or a missing one, is reported without running inspect.
func WorkerRootOwnerProbeUnlocked[T any](root string, inspect func() T) (RootLockProbe[T], error) {
	var none RootLockProbe[T]
	path := filepath.Join(root, "worker.lock")
	file, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		none.Kind = RootLockMissing
		return none, nil
	}
	if err != nil {
		return none, fmt.Errorf("open %s: %w", path, err)
	}
	defer file.Close() //nolint:errcheck // lock file opened read-only; nothing is written
	locked, err := rootOwnerTryLock(file, true)
	if err != nil {
		return none, fmt.Errorf("probe %s: %w", path, err)
	}
	if !locked {
		none.Kind = RootLockHeld
		return none, nil
	}
	value := inspect()
	if err := rootOwnerUnlock(file); err != nil {
		return none, fmt.Errorf("release the worker lock probe: %w", err)
	}
	return RootLockProbe[T]{Kind: RootLockUnlocked, Value: value}, nil
}

// WorkerRootOwnerAcquire creates the root if needed and takes its exclusive
// lock, refusing a root another worker (or a legacy worker's control
// socket) already owns.
func WorkerRootOwnerAcquire(root string) (*WorkerRootOwner, error) {
	return workerRootOwnerAcquire(root, true)
}

// WorkerRootOwnerAcquirePublished never creates a root or lock for a rejected launch.
func WorkerRootOwnerAcquirePublished(root string) (*WorkerRootOwner, error) {
	return workerRootOwnerAcquire(root, false)
}

func workerRootOwnerAcquire(root string, create bool) (*WorkerRootOwner, error) {
	result, err := acquireWorkerRoot(root, create)
	if err != nil {
		return nil, err
	}
	switch result.status {
	case rootOwnerHeld:
		return nil, fmt.Errorf("a worker already owns %s", result.root)
	case rootOwnerLegacy:
		return nil, fmt.Errorf("a worker is already running at %s", result.root)
	case rootOwnerAcquired:
		return result.owner, nil
	default:
		panic("invalid root acquisition status")
	}
}

type rootOwnerStatus uint8

const (
	rootOwnerAcquired rootOwnerStatus = iota
	rootOwnerHeld
	rootOwnerLegacy
)

type rootOwnerAcquisition struct {
	root   string
	owner  *WorkerRootOwner
	status rootOwnerStatus
}

// acquireWorkerRoot is the single decision point for all root owners.
func acquireWorkerRoot(root string, create bool) (rootOwnerAcquisition, error) {
	if create {
		if err := core.CreateOwnerOnlyDirectory(root); err != nil {
			return rootOwnerAcquisition{}, fmt.Errorf("create worker root %s: %w", root, err)
		}
	}
	root, err := core.Canonicalize(root)
	if err != nil {
		return rootOwnerAcquisition{}, err
	}
	flags := os.O_RDWR
	if create {
		flags |= os.O_CREATE
	}
	file, err := os.OpenFile(filepath.Join(root, "worker.lock"), flags, 0o666)
	if err != nil {
		return rootOwnerAcquisition{}, err
	}
	// A lock probe briefly holds a shared lock while inspecting the root.
	// A worker starting then sees a held lock that is not a worker's,
	// so it asks again before concluding that
	// another worker owns the root. The window is far longer than a probe
	// holds the lock and short enough that a real owner is still reported
	// at once.
	deadline := time.Now().Add(probeHoldAllowance)
	for {
		locked, err := rootOwnerTryLock(file, false)
		if err != nil {
			file.Close() //nolint:errcheck // lock file: closing releases the lock; nothing is written
			return rootOwnerAcquisition{}, fmt.Errorf("lock worker root: %w", err)
		}
		if locked {
			break
		}
		if !time.Now().Before(deadline) {
			file.Close() //nolint:errcheck // lock file: closing releases the lock; nothing is written
			return rootOwnerAcquisition{root: root, status: rootOwnerHeld}, nil
		}
		time.Sleep(5 * time.Millisecond)
	}
	owner := newWorkerRootOwner(root, core.NewFileLock(file))
	// Legacy workers do not hold worker.lock. Never take their files away
	// during the first upgrade to a worker that enforces root ownership.
	// As before, only a successful connection blocks ordinary acquisition.
	if probeLegacyControlSocket(filepath.Join(root, "control.sock")) == nil {
		owner.Release()
		return rootOwnerAcquisition{root: root, status: rootOwnerLegacy}, nil
	}
	return rootOwnerAcquisition{root: root, owner: owner, status: rootOwnerAcquired}, nil
}

func probeLegacyControlSocket(path string) error {
	conn, err := core.ConnectLocalStream(path)
	if err == nil {
		_ = conn.Close()
	}
	return err
}

// LegacyControlSocketLive checks for workers that predate worker.lock.
// Dormant cleanup must skip the instance if liveness is uncertain.
func LegacyControlSocketLive(root string) (bool, error) {
	path := filepath.Join(root, "control.sock")
	if legacyControlOwnerExited(path) {
		return false, nil
	}
	err := probeLegacyControlSocket(path)
	if legacyControlSocketStale(err) {
		return false, nil
	}
	return err == nil, err
}

// Root is the canonical worker root.
func (o *WorkerRootOwner) Root() string { return o.root }

// Attempt is this root owner’s crash capture identity.
func (o *WorkerRootOwner) Attempt() string { return o.attempt }

// ExitGate is the exit-record gate shared by this worker run's panic hook
// and clean shutdown, beside RecordExitError.
func (o *WorkerRootOwner) ExitGate() ExitRecordGate { return o.exitGate }

// WriteControlIdentity preserves the frozen older holder/stop interface.
// The caller has accepted the launch and, on Windows, created its job.
func (o *WorkerRootOwner) WriteControlIdentity() error {
	if o.file == nil {
		return errors.New("worker root lock not held")
	}
	pid := uint32(os.Getpid())
	birth, err := core.ProcessBirthIdentity(pid)
	if err != nil {
		return fmt.Errorf("identify worker process: %w", err)
	}
	body, err := json.Marshal(struct {
		PID          uint32 `json:"pid"`
		ProcessBirth string `json:"process_birth"`
	}{PID: pid, ProcessBirth: birth})
	if err != nil {
		return err
	}
	if err := core.AtomicWriteExisting(filepath.Join(o.root, core.WorkerStartupFile), body); err != nil {
		return fmt.Errorf("write worker control identity: %w", err)
	}
	return nil
}

// RecordExitError records err as this worker's exit, unless an exit was
// already recorded, and reports whether this call wrote it.
func (o *WorkerRootOwner) RecordExitError(err error) bool {
	return o.exitGate.RecordOnce(func() { RecordWorkerError(o.root, err) })
}

// ClearStartupRecords clears records left by an earlier owner of this root.
func (o *WorkerRootOwner) ClearStartupRecords() {
	for _, name := range []string{exitEvidenceFile(), startupEvidenceFile()} {
		err := os.Remove(filepath.Join(o.root, name))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			core.DiagnosticStderr("Mjolnir: could not clear worker diagnostic %s: %v", name, err)
		}
	}
}

// Release gives up ownership of the root (Rust's Drop of the lock): the lock
// is released explicitly, so a forked copy of the descriptor cannot keep it,
// and the descriptor is closed.
func (o *WorkerRootOwner) Release() {
	if o.file == nil {
		return
	}
	file := o.file.File()
	o.file.Drop()
	o.file = nil
	file.Close() //nolint:errcheck // lock file: closing releases the lock; nothing is written
}
