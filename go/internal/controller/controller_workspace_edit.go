// The fence a daemon-side edit of a session checkout holds under an idle
// workspace lease (#1813).

package controller

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

// ErrWorkspaceLeaseLost is the cause of an edit context that ended because
// the worker connection holding the lease's barrier dropped.
var ErrWorkspaceLeaseLost = errors.New("the worker connection holding the workspace barrier was lost")

// workspaceConnectionEnded is the end of the connection a lease holds. The
// channel belongs to that one connection, so the end of an earlier connection
// can never cancel a lease taken on a later one.
func workspaceConnectionEnded(lease *sessionruntime.ManagedSessionLease) <-chan struct{} {
	if client := lease.ConnectionMut().Client; client != nil {
		return client.Ended()
	}
	return nil
}

// WorkspaceEdit is a checkout edit in progress under an idle workspace lease.
// Its context ends the moment the lease's worker connection drops; the edit's
// subprocesses run under it, so they are killed then. On a target that shares
// this host, it also holds the worker's workspace edit lock, which the worker
// takes before it releases queued work after a disconnect.
type WorkspaceEdit struct {
	ctx         context.Context
	cancel      context.CancelCauseFunc
	lost        <-chan struct{}
	lock        *core.FileLock
	lockPath    string
	endErr      error
	watcherDone chan struct{}
	once        sync.Once
}

// Context ends when the edit ends, its parent ends, or the lease is lost.
func (e *WorkspaceEdit) Context() context.Context { return e.ctx }

// LockFile supplies the shared lock description to a local mutating child.
// A descendant that detaches after a daemon crash retains it until it exits.
func (e *WorkspaceEdit) LockFile() *os.File {
	if e.lock == nil {
		return nil
	}
	return e.lock.File()
}

// Lost reports whether the lease's worker connection has dropped.
func (e *WorkspaceEdit) Lost() bool {
	select {
	case <-e.lost:
		e.cancel(ErrWorkspaceLeaseLost)
	default:
	}
	return errors.Is(context.Cause(e.ctx), ErrWorkspaceLeaseLost)
}

// End stops the watcher and releases the edit lock. Call it once the edit's
// subprocesses have been reaped and before the lease is released or dropped;
// ending twice is harmless.
func (e *WorkspaceEdit) End() {
	e.once.Do(func() {
		e.cancel(context.Canceled)
		<-e.watcherDone
		if e.lock != nil {
			e.lockPath = e.lock.File().Name()
			if err := e.lock.CloseKeepingInherited(); err != nil {
				e.endErr = err
				slog.Warn("could not release the workspace edit lock", "error", err)
			}
		}
	})
}

// EndAndCheckFence ends the edit and tests whether a local descendant still
// holds its inherited lock. A false result requires dropping the lease so the
// worker keeps its disconnect fence until that descendant exits.
func (e *WorkspaceEdit) EndAndCheckFence() (bool, error) {
	e.End()
	if e.endErr != nil {
		return false, e.endErr
	}
	if e.lockPath == "" {
		return true, nil
	}
	lock, acquired, err := core.TryAcquireFileLock(e.lockPath)
	if err != nil || !acquired {
		return false, err
	}
	if err := lock.Close(); err != nil {
		return false, err
	}
	return true, nil
}

// IdleWorkspaceLeaseAcquireForEdit upgrades an old local worker before an
// edit needs its disconnect fence. The foreground admission stays held while
// the barrier is released and the worker is replaced.
func IdleWorkspaceLeaseAcquireForEdit(ctx context.Context, admission *core.SessionAdmission, handle *sessionruntime.ManagedSessionHandle, harness core.HarnessKind, locator *core.TargetsTargetLocator, replace func(context.Context) error) (IdleWorkspaceLease, error) {
	lease, err := IdleWorkspaceLeaseAcquire(ctx, admission, handle, harness)
	if err != nil {
		return IdleWorkspaceLease{}, err
	}
	if locator.Kind != core.TargetsTargetLocatorLocalBare || lease.ProtocolVersion() >= core.RelayFramedWriteFileProtocol {
		return lease, nil
	}
	if err := lease.Release(ctx); err != nil {
		return IdleWorkspaceLease{}, fmt.Errorf("release old worker barrier before replacement: %w", err)
	}
	if err := replace(ctx); err != nil {
		return IdleWorkspaceLease{}, fmt.Errorf("worker predates workspace edit-lock fencing and automatic replacement failed; restart or replace the worker while idle before editing: %w", err)
	}
	lease, err = IdleWorkspaceLeaseAcquire(ctx, admission, handle, harness)
	if err != nil {
		return IdleWorkspaceLease{}, err
	}
	if lease.ProtocolVersion() < core.RelayFramedWriteFileProtocol {
		lease.Drop()
		return IdleWorkspaceLease{}, errors.New("the running worker predates workspace edit-lock fencing; restart or replace the worker while idle before editing")
	}
	return lease, nil
}

// BeginEdit fences an edit of the checkout behind this lease. locator is the
// session's backend locator.
//
// A local bare worker shares this host, so the edit takes the worker's
// workspace edit lock and then verifies the barrier: a round trip answered
// after the lock was taken proves the worker's disconnect cleanup for this
// connection has not run yet, so it will wait for End. Other targets take no
// lock. A transport drop there cannot wait for a peer that may be partitioned
// away, so the edit fails closed: its context ends at once and its subprocess
// is killed, but the worker may start queued work before the kill lands, or
// later still if the remote process outlives its SSH session.
func (i *IdleWorkspaceLease) BeginEdit(ctx context.Context, locator *core.TargetsTargetLocator, sessionID string) (*WorkspaceEdit, error) {
	return i.BeginEditWithAcquisition(ctx, ctx, locator, sessionID)
}

// BeginEditWithAcquisition bounds lock acquisition independently of the edit.
func (i *IdleWorkspaceLease) BeginEditWithAcquisition(ctx, acquisition context.Context, locator *core.TargetsTargetLocator, sessionID string) (*WorkspaceEdit, error) {
	editCtx, cancel := context.WithCancelCause(ctx)
	e := &WorkspaceEdit{ctx: editCtx, cancel: cancel, lost: i.lost, watcherDone: make(chan struct{})}
	go func() {
		defer close(e.watcherDone)
		select {
		case <-i.lost:
			cancel(ErrWorkspaceLeaseLost)
		case <-editCtx.Done():
		}
	}()
	fail := func(err error) (*WorkspaceEdit, error) {
		if e.Lost() {
			err = errors.Join(ErrWorkspaceLeaseLost, err)
		}
		e.End()
		return nil, err
	}
	acquireCtx, cancelAcquire := context.WithCancel(acquisition)
	stopAcquire := context.AfterFunc(editCtx, cancelAcquire)
	defer func() { stopAcquire(); cancelAcquire() }()
	if locator.Kind == core.TargetsTargetLocatorLocalBare {
		if i.ProtocolVersion() < core.RelayFramedWriteFileProtocol {
			return fail(errors.New("the running worker predates workspace edit-lock fencing; restart or replace the worker while idle before editing"))
		}
		root, err := core.WorkerRoot(locator, sessionID)
		if err != nil {
			return fail(err)
		}
		e.lock, err = core.AcquireFileLockPathCancellable(core.WorkspaceEditLockPath(root), func() bool { return acquireCtx.Err() != nil })
		if err != nil {
			if editCtx.Err() != nil {
				return fail(context.Cause(editCtx))
			}
			if acquisition.Err() != nil {
				return fail(context.Cause(acquisition))
			}
			return fail(err)
		}
	}
	if err := i.Verify(acquireCtx); err != nil {
		return fail(err)
	}
	if e.Lost() {
		return fail(errors.New("the barrier was verified as the connection ended"))
	}
	return e, nil
}
