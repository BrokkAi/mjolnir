package core

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

// Leftover says what a temporary file or directory holds, which decides how
// loudly a failure to remove it is reported. Only entries found by
// InspectSecretStaging are swept later; elsewhere a failed cleanup leaves the
// path on disk until a person deletes it.
type Leftover int

const (
	// LeftoverScratch holds nothing that grants access: a spool, a staged
	// copy, a build directory. A failure is logged at WARN.
	LeftoverScratch Leftover = iota
	// LeftoverSecret holds credentials or a private key, a launch file or
	// staged profile that can carry them, or a recording of a person's
	// voice. A failure is logged at ERROR, because a person has to delete it.
	LeftoverSecret
)

// Development clients may sign in and record against the default instance
// but cannot write to its store. Its daemon also sweeps this sibling.
func developmentStagingDir() string { return defaultDataDir() + "-dev-staging" }

// SecretStagingDir returns the absolute directory this process stages in.
func SecretStagingDir() (string, error) {
	layout := CurrentDataLayout()
	if _, protected := protectedStoreBuild(layout.Root()); protected {
		return filepath.Abs(developmentStagingDir())
	}
	return filepath.Abs(layout.StagingDir())
}

// SecretStagingPrefix publishes the owner in the name itself. There is no
// interval between creating an entry and making its owner visible to a sweep.
// Windows spools need the prefix directly to request deletion on last close.
func SecretStagingPrefix() (parent, prefix string, err error) {
	parent, err = SecretStagingDir()
	if err != nil {
		return "", "", err
	}
	if err := CreateOwnerOnlyDirectory(parent); err != nil {
		return "", "", err
	}
	if err := checkStagingDir(parent); err != nil {
		return "", "", err
	}
	owner, err := CurrentWorkerIdentity()
	if err != nil {
		return "", "", err
	}
	return parent, fmt.Sprintf("p%d-%d-", owner.Pid, owner.Start), nil
}

func checkStagingDir(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() || (runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0) {
		return fmt.Errorf("expected a private staging directory at %s", path)
	}
	return nil
}

// SecretStaging holds a private directory until its caller finishes. The
// outer name identifies the creating process, including across PID reuse.
// The lease distinguishes an active operation from a failed cleanup while
// that process is still alive. Nothing outside Path goes to a harness.
type SecretStaging struct {
	Path  string
	lease *FileLock
}

// CreateSecretStaging takes the lease before publishing the payload. Children
// that can outlive their parent must name the staging path in their arguments.
func CreateSecretStaging() (*SecretStaging, error) {
	parent, prefix, err := SecretStagingPrefix()
	if err != nil {
		return nil, err
	}
	root, err := CreateOwnerOnlyTempDir(parent, prefix)
	if err != nil {
		return nil, err
	}
	lease, err := AcquireFileLockBlocking(filepath.Join(root, "lease"))
	if err != nil {
		return nil, errors.Join(err, os.RemoveAll(root))
	}
	stage := &SecretStaging{Path: filepath.Join(root, "data"), lease: lease}
	if err := os.Mkdir(stage.Path, 0o700); err != nil {
		return nil, errors.Join(err, stage.Release())
	}
	return stage, nil
}

// Release leaves the lease unlocked on a failed removal, even if the parent
// no longer allows writing or renaming anything.
func (s *SecretStaging) Release() error {
	if s.lease == nil {
		return nil
	}
	err := RemoveOwnedDirAllChecked(s.Path)
	unlockErr := s.lease.Release()
	s.lease = nil
	if err == nil {
		err = os.RemoveAll(filepath.Dir(s.Path))
	}
	return errors.Join(err, unlockErr)
}

// Drop reports an unsuccessful Release when it can't change the result.
func (s *SecretStaging) Drop() {
	reportLeftover(filepath.Dir(s.Path), LeftoverSecret, s.Release())
}

// SecretStagingInventory is a read-only snapshot. Only the daemon holding
// the store knows that no older daemon is still using Legacy directories.
type SecretStagingInventory struct {
	Dead   []string
	Failed []string
	Legacy []string
}

func InspectSecretStaging() (SecretStagingInventory, error) {
	var result SecretStagingInventory
	layout := CurrentDataLayout()
	err := errors.Join(
		result.inspect(layout.StagingDir(), false),
		result.inspect(layout.LegacyStagingDir(), true),
	)
	if sameStore(layout.Root(), defaultDataDir()) {
		err = errors.Join(err, result.inspect(developmentStagingDir(), false))
	}
	return result, err
}

func (result *SecretStagingInventory) inspect(directory string, legacy bool) error {
	parent, err := filepath.Abs(directory)
	if err != nil {
		return err
	}
	if err := checkStagingDir(parent); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	entries, err := os.ReadDir(parent)
	for _, entry := range entries {
		path := filepath.Join(parent, entry.Name())
		if legacy {
			// Older daemons used MkdirTemp's decimal suffix alone.
			if _, parseErr := strconv.ParseUint(entry.Name(), 10, 32); entry.IsDir() && parseErr == nil {
				result.Legacy = append(result.Legacy, path)
			} else {
				err = errors.Join(err, fmt.Errorf("inspect %s: unknown legacy staging entry", path))
			}
			continue
		}
		live, probeErr := stagingOwnerAlive(entry)
		if probeErr == nil {
			if entry.IsDir() {
				var held bool
				held, probeErr = stagingLeaseHeld(path, live)
				if probeErr == nil && held {
					continue
				}
			} else if live {
				continue
			}
		}
		switch {
		case probeErr != nil:
			err = errors.Join(err, fmt.Errorf("inspect %s: %w", path, probeErr))
		case live:
			result.Failed = append(result.Failed, path)
		default:
			result.Dead = append(result.Dead, path)
		}
	}
	return err
}

// The lease is taken before data appears and released after cleanup.
// Observe the payload while sharing the lock, so a concurrent creator
// cannot be mistaken for a failed cleanup.
func stagingLeaseHeld(path string, live bool) (bool, error) {
	file, err := OpenForReading(filepath.Join(path, "lease"))
	if errors.Is(err, fs.ErrNotExist) {
		return live, nil
	}
	if err != nil {
		return false, err
	}
	locked, err := TryLockFile(file, true)
	if err != nil || !locked {
		return true, errors.Join(err, file.Close())
	}
	defer NewFileLock(file).Drop()
	if live {
		if _, err := os.Lstat(filepath.Join(path, "data")); errors.Is(err, fs.ErrNotExist) {
			return true, nil
		} else if err != nil {
			return false, err
		}
	}
	return false, nil
}

func stagingOwnerAlive(entry os.DirEntry) (bool, error) {
	name := entry.Name()
	text, tagged := strings.CutPrefix(name, "p")
	pidText, rest, _ := strings.Cut(text, "-")
	startText, nonce, _ := strings.Cut(rest, "-")
	pid, pidErr := strconv.ParseUint(pidText, 10, 32)
	start, startErr := strconv.ParseUint(startText, 10, 64)
	_, nonceErr := strconv.ParseUint(nonce, 10, 32)
	if !entry.IsDir() && len(nonce) == 16 {
		_, nonceErr = strconv.ParseUint(nonce, 16, 64)
	}
	if !tagged || pidErr != nil || pid == 0 || startErr != nil || start == 0 || nonceErr != nil {
		return false, errors.New("unknown staging owner")
	}
	return (WorkerIdentity{Pid: uint32(pid), Start: start}).IsAlive()
}

// RemoveLeftover removes a temporary file the caller no longer needs and
// reports a failure; a path that is already gone is not a failure. It is for
// cleanup whose failure must not change the caller's result.
func RemoveLeftover(path string, kind Leftover) {
	reportLeftover(path, kind, os.Remove(path))
}

// RemoveAllLeftover is RemoveLeftover for a directory tree. It returns whether
// the tree is gone.
func RemoveAllLeftover(path string, kind Leftover) bool {
	err := os.RemoveAll(path)
	if errors.Is(err, fs.ErrPermission) {
		err = RemoveOwnedDirAllChecked(path)
	}
	return reportLeftover(path, kind, err)
}

// reportLeftover returns whether path is gone, and logs err when it is not.
func reportLeftover(path string, kind Leftover, err error) bool {
	if err == nil || errors.Is(err, fs.ErrNotExist) {
		return true
	}
	switch kind {
	case LeftoverSecret:
		slog.Error("could not remove a temporary path that may hold private data; delete it by hand",
			"path", path, "error", err.Error())
	default:
		slog.Warn("could not remove a temporary path; it stays on disk", "path", path, "error", err.Error())
	}
	return false
}
