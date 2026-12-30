// Port of mj-core/src/credentials/locking.rs.

// Credential-slot ownership shared by sync and quota refreshers.

package core

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// ClaudeRefreshLockWait is the shared Claude lock-acquisition budget, also
// included in quota query timeouts.
const ClaudeRefreshLockWait = 10 * time.Second

// CredentialWriteGuard owns the destination's native refresh locks, or
// Mjolnir's sidecar lock. Codex processes outside Mjolnir do not participate
// in its sidecar protocol. Release (Rust's Drop) gives the locks up.
type CredentialWriteGuard struct {
	directories []*OAuthRefreshLock
	file        *FileLock
}

func CredentialWriteGuardAcquire(ctx context.Context, kind HarnessKind, marker string) (*CredentialWriteGuard, error) {
	return CredentialWriteGuardAcquireWithin(ctx, kind, marker, ClaudeRefreshLockWait)
}

// CredentialWriteGuardAcquireWithin is CredentialWriteGuardAcquire with
// claudeWait as the budget for Claude's native locks. Other harnesses keep
// their own budgets.
func CredentialWriteGuardAcquireWithin(ctx context.Context, kind HarnessKind, marker string, claudeWait time.Duration) (*CredentialWriteGuard, error) {
	parent, ok := credentialParent(marker)
	if !ok {
		return nil, errors.New("credential marker has no parent")
	}
	canonical, err := prepareCredentialDirectory(parent, false)
	if err != nil {
		return nil, err
	}
	spec, err := LockSlot(kind, canonical)
	if err != nil {
		return nil, err
	}
	return acquireCredentialWriteGuard(ctx, spec, claudeWait)
}

func acquireCredentialWriteGuard(ctx context.Context, spec LockSpec, claudeWait time.Duration) (*CredentialWriteGuard, error) {
	guard := &CredentialWriteGuard{}
	deadline := time.Now().Add(claudeWait)
	for _, step := range spec.Steps {
		switch step := step.(type) {
		case LockStepDirectory:
			if step.Sentinel != nil {
				if err := prepareDirectoryLock(*step.Sentinel); err != nil {
					guard.Release()
					return nil, err
				}
			}
			var wait time.Duration
			switch w := step.Wait.(type) {
			case RefreshLockWaitWithin:
				wait = w.Duration
			case RefreshLockWaitShared:
				wait = max(time.Until(deadline), 0)
			case RefreshLockWaitUnbounded:
				guard.Release()
				return nil, errors.New("a directory lock waits a bounded time")
			}
			lock, err := oauthRefreshLockAcquire(ctx, step.Path(), wait, step.StaleAfter, step.Heartbeat)
			if err != nil {
				guard.Release()
				return nil, err
			}
			guard.directories = append(guard.directories, lock)
		case LockStepOsFile:
			var wait *time.Duration
			switch w := step.Wait.(type) {
			case RefreshLockWaitUnbounded:
				wait = nil
			case RefreshLockWaitWithin:
				wait = &w.Duration
			case RefreshLockWaitShared:
				wait = &claudeWait
			}
			lock, err := acquireFileLock(ctx, step.Path(), wait)
			if err != nil {
				guard.Release()
				return nil, err
			}
			guard.file = lock
		}
	}
	return guard, nil
}

// Release gives up every lock the guard holds, in the order Rust's Drop of
// the fields gives them up: the directory locks as acquired, then the file.
func (g *CredentialWriteGuard) Release() {
	for _, directory := range g.directories {
		directory.Release()
	}
	g.directories = nil
	if g.file != nil {
		file := g.file.File()
		g.file.Drop()
		_ = file.Close()
		g.file = nil
	}
}

// CredentialInstall is the snapshot actually retained by the destination
// after convergence.
type CredentialInstall struct {
	Snapshot  CredentialSnapshot
	Installed bool
}

// InstallCredentialsIfNewer installs a copy into the profile's own login,
// only when it is newer and does not lose the refresh token the current one
// holds.
func InstallCredentialsIfNewer(ctx context.Context, kind HarnessKind, path string, bytes []byte) (CredentialInstall, error) {
	return installCredentials(ctx, kind, path, bytes, InstallPolicyCanonical)
}

// InstallSessionCredentials installs a delivered copy into a harness's own
// credential file: newer copies replace it, and so does a same-expiry copy
// without a refresh token. A worker applies this to the controller's pushes.
func InstallSessionCredentials(ctx context.Context, kind HarnessKind, path string, bytes []byte) (CredentialInstall, error) {
	return installCredentials(ctx, kind, path, bytes, InstallPolicySessionCopy)
}

func installCredentials(ctx context.Context, kind HarnessKind, path string, bytes []byte, policy InstallPolicy) (CredentialInstall, error) {
	if _, ok := credentialParent(path); !ok {
		return CredentialInstall{}, errors.New("credential marker has no parent")
	}
	incoming := CredentialSnapshotOf(kind, bytes)
	return replaceCredentialFile(ctx, kind, path, bytes, true, func(current CredentialSnapshot, currentBytes []byte) bool {
		return InstallOutcomeOf(policy, kind, &current, currentBytes, &incoming, bytes) == InstallOutcomeReplace
	})
}

// ReplaceCredentialFile writes bytes over the credential file at path when
// wanted, given the file as it holds when the write is decided, says so. It
// returns the snapshot the file holds afterwards and whether bytes replaced it.
// It is how Mjolnir writes a login into a home a harness may be committing to:
// sync adoption, the worker's install of a pushed login, and the reload
// commit's restore of a retired login. Staging a new home and the database-held
// OpenCode login write with WriteCredentialFile directly.
//
// A harness whose own commits take a lock on the file (Codex's auth.json.lock,
// NativeLockingCommitOnly) has the lock held across the read, the decision and
// the rename, and no longer than that: the replacement is staged and flushed
// before the lock is taken, and the directory is synced and an unused staged
// file removed after it is released. Codex gives up on its commit after 5 s and
// drops a grant it already spent, so a hold that runs long costs far more than
// the window it closes (#1839).
func ReplaceCredentialFile(ctx context.Context, kind HarnessKind, path string, bytes []byte, wanted func(current CredentialSnapshot, currentBytes []byte) bool) (CredentialInstall, error) {
	return replaceCredentialFile(ctx, kind, path, bytes, false, wanted)
}

func replaceCredentialFile(ctx context.Context, kind HarnessKind, path string, bytes []byte, takeGuard bool, wanted func(CredentialSnapshot, []byte) bool) (CredentialInstall, error) {
	if err := ctx.Err(); err != nil {
		return CredentialInstall{}, err
	}
	canonical, err := prepareCredentialWrite(kind, path, bytes)
	if err != nil {
		return CredentialInstall{}, err
	}
	spec, err := LockSlot(kind, canonical)
	if err != nil {
		return CredentialInstall{}, err
	}
	if takeGuard {
		guard, err := acquireCredentialWriteGuard(ctx, spec, ClaudeRefreshLockWait)
		if err != nil {
			return CredentialInstall{}, err
		}
		defer guard.Release()
		// The destination may have changed while we waited for the lock.
		if err := refuseSymlinkedToken("credential", path); err != nil {
			return CredentialInstall{}, err
		}
	}
	if commit, ok := spec.Native.(NativeLockingCommitOnly); ok {
		return commitCredentialFile(ctx, kind, path, bytes, commit, wanted)
	}
	current, currentBytes, err := ReadCredentialFile(kind, path)
	if err != nil {
		return CredentialInstall{}, err
	}
	if !wanted(current, currentBytes) {
		return CredentialInstall{Snapshot: current, Installed: false}, nil
	}
	if err := refuseSymlinkedToken("credential", path); err != nil {
		return CredentialInstall{}, err
	}
	if err := AtomicWriteExisting(path, bytes); err != nil {
		return CredentialInstall{}, err
	}
	return CredentialInstall{Snapshot: CredentialSnapshotOf(kind, bytes), Installed: true}, nil
}

// commitCredentialFile is ReplaceCredentialFile for a harness whose native
// commit takes commit.Lock. Staging comes before the lock; the lock covers only
// renameStagedUnderCommitLock; the directory sync and the cleanup of an unused
// staged file come after it.
func commitCredentialFile(ctx context.Context, kind HarnessKind, path string, bytes []byte, commit NativeLockingCommitOnly, wanted func(CredentialSnapshot, []byte) bool) (CredentialInstall, error) {
	staged, err := stageReplacement(path, bytes, LeftoverSecret)
	if err != nil {
		return CredentialInstall{}, err
	}
	install, renamed, err := renameStagedUnderCommitLock(ctx, kind, path, staged, bytes, commit, wanted)
	if !renamed {
		RemoveLeftover(staged, LeftoverSecret)
	}
	if err != nil {
		return CredentialInstall{}, err
	}
	if renamed {
		if err := SyncDirectory(filepath.Dir(path)); err != nil {
			return install, err
		}
	}
	return install, nil
}

// renameStagedUnderCommitLock is the hold. It takes the commit lock, reads the
// file and decides, and when the decision is to replace it renames the staged
// bytes over it, all before the lock is released. renamed reports whether the
// rename happened.
func renameStagedUnderCommitLock(ctx context.Context, kind HarnessKind, path, staged string, bytes []byte, commit NativeLockingCommitOnly, wanted func(CredentialSnapshot, []byte) bool) (install CredentialInstall, renamed bool, err error) {
	lock, err := acquireCommitLock(ctx, commit.Lock, commit.Wait)
	if err != nil {
		return CredentialInstall{}, false, err
	}
	defer lock.Drop()
	current, currentBytes, err := ReadCredentialFile(kind, path)
	if err != nil {
		return CredentialInstall{}, false, err
	}
	if !wanted(current, currentBytes) {
		return CredentialInstall{Snapshot: current, Installed: false}, false, nil
	}
	if err := replaceFile(staged, path); err != nil {
		return CredentialInstall{}, false, fmt.Errorf("replace %s: %w", path, err)
	}
	return CredentialInstall{Snapshot: CredentialSnapshotOf(kind, bytes), Installed: true}, true, nil
}

// commitLockPoll is how often a waiting write retries Codex's commit lock.
// Codex polls its own lock at the same interval (storage_commit.rs).
const commitLockPoll = 10 * time.Millisecond

// acquireCommitLock takes the exclusive commit lock at path the way Codex takes
// its own: a try-lock retried every commitLockPoll until wait has passed. A lock
// that stays held fails the write with an error instead of hanging the sync.
// The lock file is created private to its owner, as Codex creates it, and is
// never removed, because Codex's commit lock is a stable sidecar.
func acquireCommitLock(ctx context.Context, path string, wait time.Duration) (*FileLock, error) {
	file, err := openLockFile(path)
	if err != nil {
		return nil, fmt.Errorf("open credential commit lock %s: %w", path, err)
	}
	deadline := time.Now().Add(wait)
	for {
		locked, err := tryLockFile(file)
		if err != nil {
			_ = file.Close()
			return nil, fmt.Errorf("lock credential commit %s: %w", path, err)
		}
		if locked {
			return NewFileLock(file), nil
		}
		if !time.Now().Before(deadline) {
			_ = file.Close()
			return nil, fmt.Errorf("timed out waiting for credential commit lock %s", path)
		}
		select {
		case <-ctx.Done():
			_ = file.Close()
			return nil, ctx.Err()
		case <-time.After(commitLockPoll):
		}
	}
}

// acquireFileLock takes an exclusive OS lock on path, polling every 100 ms;
// a nil wait waits indefinitely.
func acquireFileLock(ctx context.Context, path string, wait *time.Duration) (*FileLock, error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o666)
	if err != nil {
		return nil, fmt.Errorf("open credential lock %s: %w", path, err)
	}
	var deadline time.Time
	if wait != nil {
		deadline = time.Now().Add(*wait)
	}
	for {
		locked, err := tryLockFile(file)
		if err != nil {
			_ = file.Close()
			return nil, fmt.Errorf("lock credential %s: %w", path, err)
		}
		if locked {
			return NewFileLock(file), nil
		}
		if wait != nil && !time.Now().Before(deadline) {
			_ = file.Close()
			return nil, fmt.Errorf("timed out waiting for credential lock %s", path)
		}
		select {
		case <-ctx.Done():
			_ = file.Close()
			return nil, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// prepareDirectoryLock creates what a directory lock needs before it can be
// taken: proper-lockfile requires the sentinel to exist.
func prepareDirectoryLock(sentinel string) error {
	if parent, ok := credentialParent(sentinel); ok {
		if err := CreateCredentialDirectory(parent); err != nil {
			return fmt.Errorf("prepare OAuth lock directory: %w", err)
		}
	}
	file, err := os.OpenFile(sentinel, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o666)
	if err != nil {
		return fmt.Errorf("prepare OAuth lock sentinel: %w", err)
	}
	_ = file.Close()
	return nil
}

// OAuthRefreshLock is a proper-lockfile directory lock held with a
// heartbeat. Release (Rust's Drop) stops the heartbeat and removes the
// directory.
type OAuthRefreshLock struct {
	// mu serializes heartbeat and release so an in-flight beat cannot touch
	// a directory acquired by the next owner after our release. path is
	// empty once released.
	mu   sync.Mutex
	path string
	// stopHeartbeat ends the heartbeat goroutine (Rust's JoinHandle::abort).
	stopHeartbeat context.CancelFunc
}

func oauthRefreshLockAcquire(ctx context.Context, path string, wait, staleAfter, heartbeatInterval time.Duration) (*OAuthRefreshLock, error) {
	deadline := time.Now().Add(wait)
	for {
		// Windows refuses the name with "access denied" until the last handle
		// on the directory its holder just removed closes.
		err := RetryWhileBusy(func() error { return os.Mkdir(path, 0o777) })
		if err == nil {
			heartbeat, stop := context.WithCancel(context.Background())
			lock := &OAuthRefreshLock{path: path, stopHeartbeat: stop}
			go lock.heartbeat(heartbeat, heartbeatInterval)
			return lock, nil
		}
		if !errors.Is(err, fs.ErrExist) {
			return nil, fmt.Errorf("acquire OAuth refresh lock: %w", err)
		}
		if !time.Now().Before(deadline) {
			return nil, fmt.Errorf("timed out waiting for OAuth refresh lock %s", path)
		}
		if !breakStaleLock(ctx, path, staleAfter) {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(100 * time.Millisecond):
			}
		}
	}
}

// Release stops the heartbeat and removes the lock directory.
func (l *OAuthRefreshLock) Release() {
	if l.stopHeartbeat != nil {
		l.stopHeartbeat()
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.path == "" {
		return
	}
	path := l.path
	l.path = ""
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		slog.Warn("release OAuth refresh lock", "path", path, "error", err)
	}
}

// mtime is path's modification time, or false when it does not exist.
func mtime(path string) (time.Time, bool, error) {
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, err
	}
	return info.ModTime(), true, nil
}

// touch sets path's modification time; path may be a directory.
func touch(path string, modified time.Time) error {
	// A zero access time leaves it unchanged, as Rust's FileTimes does.
	return os.Chtimes(path, time.Time{}, modified)
}

// breakStaleLock removes the lock directory at path when its holder stopped
// heartbeating more than staleAfter ago. True when the lock is gone.
func breakStaleLock(ctx context.Context, path string, staleAfter time.Duration) bool {
	modified, exists, err := mtime(path)
	if err != nil {
		slog.Warn("inspect OAuth refresh lock", "path", path, "error", err)
		return false
	}
	if !exists {
		return true
	}
	// proper-lockfile can round its writes into the future.
	age := time.Since(modified)
	if age < 0 || age < staleAfter {
		return false
	}
	if err := os.Remove(path); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return true
		}
		slog.Warn("remove stale OAuth refresh lock", "path", path, "error", err)
		return false
	}
	slog.Warn("removed an abandoned OAuth refresh lock", "path", path, "age_seconds", int64(age/time.Second))
	return true
}

// heartbeat republishes the lock directory's modification time every
// interval until the lock is released.
func (l *OAuthRefreshLock) heartbeat(ctx context.Context, interval time.Duration) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		}
		l.mu.Lock()
		if l.path == "" {
			l.mu.Unlock()
			return
		}
		if err := touch(l.path, time.Now()); err != nil {
			slog.Warn("heartbeat OAuth refresh lock", "path", l.path, "error", err)
		}
		l.mu.Unlock()
	}
}
