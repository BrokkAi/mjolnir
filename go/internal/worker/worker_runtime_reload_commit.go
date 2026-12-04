// Port of mj-worker/src/worker_runtime/reload_commit.rs.
//
// Durable, replayable promotion of a privately staged harness profile.

package worker

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// reloadRelative refuses an overlay path that is empty or has any component
// other than a plain name (Rust: every component is Component::Normal).
func reloadRelative(path string) (string, error) {
	unsafe := path == "" || filepath.IsAbs(path) || filepath.VolumeName(path) != "" ||
		path == "." || strings.HasPrefix(filepath.ToSlash(path), "./")
	for _, component := range strings.Split(filepath.ToSlash(path), "/") {
		// Rust's components() skips empty pieces and a `.` after the first;
		// a `..` is never Normal.
		unsafe = unsafe || component == ".."
	}
	if unsafe {
		return "", errors.New("unsafe overlay path")
	}
	return path, nil
}

// validateReloadCandidate checks that candidateID names a staged candidate
// of this operation and store, laid out as a reload expects, before
// anything live is touched.
func validateReloadCandidate(root, candidateID, operationID, expectedStoreID string) (core.ReloadCandidateManifest, error) {
	var manifest core.ReloadCandidateManifest
	if err := core.ValidateCandidateID(candidateID); err != nil {
		return manifest, err
	}
	candidate := filepath.Join(root, core.ReloadCandidatesDir, candidateID)
	if err := core.RejectSymlinks(root, filepath.Join(core.ReloadCandidatesDir, candidateID), false); err != nil {
		return manifest, err
	}
	info, err := os.Lstat(candidate)
	if err != nil {
		return manifest, err
	}
	if !info.IsDir() {
		return manifest, errors.New("candidate is not a directory")
	}
	manifestPath := filepath.Join(candidate, core.ReloadCandidateManifestFile)
	if info, err := os.Lstat(manifestPath); err != nil {
		return manifest, err
	} else if !info.Mode().IsRegular() {
		return manifest, errors.New("candidate manifest is not a regular file")
	}
	data, err := os.ReadFile(manifestPath)
	if err != nil {
		return manifest, err
	}
	if err := json.Unmarshal(data, &manifest); err != nil {
		return manifest, err
	}
	if manifest.CandidateID != candidateID || manifest.OperationID != operationID || manifest.ExpectedStoreID != expectedStoreID {
		return manifest, errors.New("reload candidate identity mismatch")
	}
	for _, name := range []string{"launch.json", "ownership.json"} {
		info, err := os.Lstat(filepath.Join(candidate, name))
		if err != nil {
			return manifest, err
		}
		if !info.Mode().IsRegular() {
			return manifest, fmt.Errorf("candidate %s is not a regular file", name)
		}
	}
	if info, err := os.Lstat(filepath.Join(candidate, "profile")); err != nil {
		return manifest, err
	} else if !info.IsDir() {
		return manifest, errors.New("candidate profile is not a directory")
	}
	for _, path := range append(append([]string{}, manifest.ClearPaths...), manifest.ProtectedPaths...) {
		if _, err := reloadRelative(path); err != nil {
			return manifest, err
		}
	}
	if login := manifest.SharedLogin; login != nil {
		if _, err := reloadRelative(login.RelativeMarker); err != nil {
			return manifest, err
		}
	}
	// Every component a name, the root or a prefix: an SSH bare or EC2
	// target's home may be relative to the worker's startup directory, but
	// never through `.` or `..`.
	home := manifest.TargetProfileHome
	unsafeHome := home == "" || strings.HasPrefix(filepath.ToSlash(home), "./") || home == "."
	for _, component := range strings.Split(filepath.ToSlash(home), "/") {
		unsafeHome = unsafeHome || component == ".."
	}
	if unsafeHome {
		return manifest, errors.New("unsafe reload profile home")
	}
	if !filepath.IsAbs(home) {
		if _, err := reloadRelative(home); err != nil {
			return manifest, err
		}
	}
	return manifest, nil
}

// atomicPrivateWrite replaces path with data through a private (0600)
// sibling that is synced before the rename, then syncs the directory.
func atomicPrivateWrite(path string, data []byte) error {
	if err := atomicPrivateWriteNoSyncDir(path, data); err != nil {
		return err
	}
	return core.SyncDirectory(filepath.Dir(path))
}

// atomicPrivateWriteNoSyncDir is atomicPrivateWrite without the directory
// sync, for a rename whose durability its caller settles separately.
func atomicPrivateWriteNoSyncDir(path string, data []byte) error {
	parent := filepath.Dir(path)
	id, err := core.NewCommandID("reload-write")
	if err != nil {
		return err
	}
	temporary := filepath.Join(parent, id)
	file, err := os.OpenFile(temporary, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	err = func() error {
		if _, err := file.Write(data); err != nil {
			file.Close()
			return err
		}
		if err := file.Sync(); err != nil {
			file.Close()
			return err
		}
		if err := file.Close(); err != nil {
			return err
		}
		return os.Rename(temporary, path)
	}()
	if err != nil {
		_ = os.Remove(temporary)
	}
	return err
}

// syncReloadTree syncs every file and directory under path, without
// following links.
func syncReloadTree(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	switch {
	case info.IsDir():
		entries, err := os.ReadDir(path)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if err := syncReloadTree(filepath.Join(path, entry.Name())); err != nil {
				return err
			}
		}
		return core.SyncDirectory(path)
	case info.Mode().IsRegular() && runtime.GOOS != "windows":
		return syncReloadFile(path)
	}
	return nil
}

// syncReloadFile is Rust's `File::open(path)?.sync_all()`.
func syncReloadFile(path string) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		file.Close()
		return err
	}
	return file.Close()
}

// commitPendingReload writes the reload's write-ahead record: from here on
// the reload is committed, and a restarted worker rolls it forward.
//
// Everything the record names is durable before it: the candidate tree and
// its parent, the Git setup tree, and the worker root. The record's own
// directory sync is left to syncPendingReloadDir, so that the rename is the
// commit boundary and any failure after it is a failure after commit.
func commitPendingReload(root string, pending *core.PendingInPlaceReload) error {
	if err := core.ValidateCandidateID(pending.CandidateID); err != nil {
		return err
	}
	if name := pending.GitSetupName; name != nil {
		if err := core.ValidateCandidateID(*name); err != nil {
			return err
		}
	}
	if err := syncReloadTree(filepath.Join(root, core.ReloadCandidatesDir, pending.CandidateID)); err != nil {
		return err
	}
	if err := core.SyncDirectory(filepath.Join(root, core.ReloadCandidatesDir)); err != nil {
		return err
	}
	if name := pending.GitSetupName; name != nil {
		if err := syncReloadTree(filepath.Join(root, *name)); err != nil {
			return err
		}
	}
	if err := core.SyncDirectory(root); err != nil {
		return err
	}
	data, err := core.SerdeJSON(pending)
	if err != nil {
		return err
	}
	// The receipt can be refreshed until the WAL freezes this retirement.
	// Replay only consumes that receipt, never the partially overlaid home.
	if err := captureRetiredLogin(root, pending); err != nil {
		return err
	}
	return atomicPrivateWrite(filepath.Join(root, core.PendingReloadFile), data)
}

// syncPendingReloadDir makes the write-ahead record's rename durable.
func syncPendingReloadDir(root string) error {
	return core.SyncDirectory(root)
}

// reloadRemove removes a file, link or directory tree; a missing one is
// already removed.
func reloadRemove(path string) error {
	info, err := os.Lstat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return err
	case info.IsDir():
		return os.RemoveAll(path)
	}
	return os.Remove(path)
}

// reloadDirectory makes path a private directory, refusing a link or
// non-directory there.
func reloadDirectory(path string) error {
	if info, err := os.Lstat(path); err == nil && !info.IsDir() {
		return fmt.Errorf("overlay directory is a symlink or non-directory: %s", path)
	}
	if err := os.MkdirAll(path, 0o777); err != nil {
		return err
	}
	if runtime.GOOS != "windows" {
		return os.Chmod(path, 0o700)
	}
	return nil
}

func copyReloadOverlay(source, destination string) error {
	if err := reloadDirectory(destination); err != nil {
		return err
	}
	entries, err := os.ReadDir(source)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		target := filepath.Join(destination, entry.Name())
		path := filepath.Join(source, entry.Name())
		kind := entry.Type()
		if kind.IsDir() {
			if err := copyReloadOverlay(path, target); err != nil {
				return err
			}
			continue
		}
		if !kind.IsRegular() {
			return errors.New("unexpected symlink or special file in reload overlay")
		}
		if err := reloadRemove(target); err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if err := copyReloadFile(path, target, info.Mode().Perm()); err != nil {
			return err
		}
		if runtime.GOOS != "windows" {
			if err := os.Chmod(target, info.Mode().Perm()&0o700); err != nil {
				return err
			}
			if err := syncReloadFile(target); err != nil {
				return err
			}
		}
	}
	return core.SyncDirectory(destination)
}

// copyReloadFile is Rust's std::fs::copy: the contents and the source's
// permissions.
func copyReloadFile(source, target string, mode fs.FileMode) error {
	input, err := os.Open(source)
	if err != nil {
		return err
	}
	defer input.Close()
	output, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(output, input); err != nil {
		output.Close()
		return err
	}
	return output.Close()
}

// applyCommittedReload promotes a committed candidate into the live profile
// home and worker root. Every step can be repeated, so a worker that stopped
// part-way rolls the same reload forward again; the write-ahead record goes
// before the candidate.
func applyCommittedReload(root string, pending *core.PendingInPlaceReload) (core.ReloadCandidateManifest, error) {
	return applyCommittedReloadWith(root, pending, removeAppliedCandidate)
}

// applyCommittedReloadWith applies an already-committed reload, then hands
// the consumed candidate to removeCandidate.
//
// The candidate is garbage by the time removeCandidate runs: the overlay is
// in the live home, `ownership.json` and `launch.json` are published, and
// `pending-reload.json` is gone. Its removal therefore cannot decide whether
// the reload succeeded; startup sweeps whatever a failed removal leaves.
// removeCandidate is a parameter so tests can exercise that boundary.
func applyCommittedReloadWith(root string, pending *core.PendingInPlaceReload, removeCandidate func(string) error) (core.ReloadCandidateManifest, error) {
	manifest, err := validateReloadCandidate(root, pending.CandidateID, pending.OperationID, pending.ExpectedStoreID)
	if err != nil {
		return manifest, err
	}
	retired, err := readRetiredLoginRecord(root, pending)
	if err != nil {
		return manifest, err
	}
	candidate := filepath.Join(root, core.ReloadCandidatesDir, pending.CandidateID)
	home := manifest.TargetProfileHome
	if !filepath.IsAbs(home) {
		startup, err := os.Getwd()
		if err != nil {
			return manifest, err
		}
		home = filepath.Join(startup, home)
	}
	// An earlier session's profile home may be a link to the person's own
	// profile: the link goes, never what it points at.
	if info, err := os.Lstat(home); err == nil && info.Mode()&fs.ModeSymlink != 0 {
		if err := os.Remove(home); err != nil {
			return manifest, fmt.Errorf("unlink earlier session profile home link %s: %w", home, err)
		}
	}
	if err := reloadDirectory(home); err != nil {
		return manifest, err
	}
	for _, clear := range manifest.ClearPaths {
		relative, err := reloadRelative(clear)
		if err != nil {
			return manifest, err
		}
		if core.IsWithin(filepath.Join(root, retiredLoginsDir), filepath.Join(home, relative)) {
			return manifest, errors.New("reload would clear retired logins")
		}
		if parent := filepath.Dir(relative); parent != "." {
			if err := core.RejectSymlinks(home, parent, true); err != nil {
				return manifest, err
			}
		}
		path := filepath.Join(home, relative)
		var protected []string
		for _, owned := range manifest.ProtectedPaths {
			if tail, ok := reloadStripPrefix(owned, clear); ok {
				if first, _, _ := strings.Cut(tail, "/"); first != "" {
					protected = append(protected, first)
				}
			}
		}
		info, statErr := os.Lstat(path)
		switch {
		case len(protected) == 0 || (statErr == nil && info.Mode()&fs.ModeSymlink != 0):
			if err := reloadRemove(path); err != nil {
				return manifest, err
			}
			if parent := filepath.Dir(path); parent != home && reloadIsDir(parent) {
				if err := core.SyncDirectory(parent); err != nil {
					return manifest, err
				}
			}
		case reloadIsDir(path):
			entries, err := os.ReadDir(path)
			if err != nil {
				return manifest, err
			}
			for _, entry := range entries {
				if !slices.Contains(protected, entry.Name()) {
					if err := reloadRemove(filepath.Join(path, entry.Name())); err != nil {
						return manifest, err
					}
				}
			}
			if err := core.SyncDirectory(path); err != nil {
				return manifest, err
			}
		}
	}
	if err := copyReloadOverlay(filepath.Join(candidate, "profile"), home); err != nil {
		return manifest, err
	}
	if runtime.GOOS != "windows" {
		launch, err := core.WorkerLaunchConfigRead(filepath.Join(candidate, "launch.json"))
		if err != nil {
			return manifest, err
		}
		startup, err := os.Getwd()
		if err != nil {
			return manifest, err
		}
		resolveRelativeHarnessHome(&launch, startup)
		if launch.ProjectMemory != nil {
			if err := ensureProjectMemoryReplica(launch.ProjectMemory); err != nil {
				return manifest, err
			}
		}
	}
	if login := manifest.SharedLogin; login != nil {
		relative, err := reloadRelative(login.RelativeMarker)
		if err != nil {
			return manifest, err
		}
		if parent := filepath.Dir(relative); parent != "." {
			if err := core.RejectSymlinks(home, parent, true); err != nil {
				return manifest, err
			}
			if err := reloadDirectory(filepath.Join(home, parent)); err != nil {
				return manifest, err
			}
		}
		marker := filepath.Join(home, relative)
		if err := reloadRemove(marker); err != nil {
			return manifest, err
		}
		if runtime.GOOS == "windows" {
			return manifest, errors.New("shared reload login requires Unix symlinks")
		}
		if err := os.Symlink(login.SourcePath, marker); err != nil {
			return manifest, err
		}
		if err := core.SyncDirectory(filepath.Dir(marker)); err != nil {
			return manifest, err
		}
	}
	if retired != nil {
		if err := reconcileRetiredLogin(candidate, home, retired, &manifest); err != nil {
			return manifest, err
		}
	}
	for _, name := range []string{"ownership.json", "launch.json"} {
		data, err := os.ReadFile(filepath.Join(candidate, name))
		if err != nil {
			return manifest, err
		}
		if err := atomicPrivateWrite(filepath.Join(root, name), data); err != nil {
			return manifest, err
		}
	}
	if name := pending.GitSetupName; name != nil {
		if err := core.ValidateCandidateID(*name); err != nil {
			return manifest, err
		}
		info, err := os.Lstat(filepath.Join(root, *name))
		if err != nil {
			return manifest, err
		}
		if !info.IsDir() {
			return manifest, errors.New("missing committed Git setup")
		}
		if err := reloadPublishGitSetupName(root, *name); err != nil {
			return manifest, err
		}
	}
	if manifest.ClearGithubToken {
		if err := core.RemoveGithubToken(filepath.Join(root, "github-token")); err != nil {
			return manifest, err
		}
	}
	if err := core.SyncDirectory(home); err != nil {
		return manifest, err
	}
	if parent := filepath.Dir(home); parent != home {
		if err := core.SyncDirectory(parent); err != nil {
			return manifest, err
		}
	}
	if err := core.SyncDirectory(root); err != nil {
		return manifest, err
	}
	if err := os.Remove(filepath.Join(root, core.PendingReloadFile)); err != nil {
		return manifest, err
	}
	if err := core.SyncDirectory(root); err != nil {
		return manifest, err
	}
	// The reload is committed and `pending-reload.json` is gone. The
	// candidate is garbage now, so failing to delete it must not turn a
	// completed profile switch into a failed Move: a process that recreates
	// an entry while this walk runs makes the recursive removal return
	// ENOTEMPTY, and that failure used to put a live session in Error with no
	// recovery path (#1712). Worker startup sweeps whatever is left.
	if err := removeCandidate(candidate); err != nil {
		slog.Warn("could not remove the applied reload candidate; the next worker start will sweep it",
			"candidate", candidate, "error", err.Error())
	}
	return manifest, nil
}

func removeAppliedCandidate(candidate string) error {
	err := os.RemoveAll(candidate)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// reloadStripPrefix is Rust's Path::strip_prefix on relative overlay paths,
// by whole components; tail is what follows the prefix.
func reloadStripPrefix(path, prefix string) (string, bool) {
	path, prefix = filepath.ToSlash(filepath.Clean(path)), filepath.ToSlash(filepath.Clean(prefix))
	if path == prefix {
		return "", true
	}
	tail, ok := strings.CutPrefix(path, prefix+"/")
	return tail, ok
}

// reloadIsDir is Rust's Path::is_dir: true for a directory, following links.
func reloadIsDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

// RollForwardPendingReloadIfAny finishes a reload a previous worker
// committed, and sweeps any candidate no reload committed. It returns the
// operation it rolled forward, or nil when none was pending.
func RollForwardPendingReloadIfAny(root string) (*string, error) {
	var operation *string
	data, err := os.ReadFile(filepath.Join(root, core.PendingReloadFile))
	switch {
	case err == nil:
		var pending core.PendingInPlaceReload
		if err := json.Unmarshal(data, &pending); err != nil {
			return nil, err
		}
		if _, err := applyCommittedReload(root, &pending); err != nil {
			return nil, err
		}
		operation = &pending.OperationID
	case !errors.Is(err, fs.ErrNotExist):
		return nil, err
	}
	if err := sweepAbandonedCandidates(root); err != nil {
		return nil, err
	}
	return operation, nil
}

// sweepAbandonedCandidates removes every leftover candidate after there is
// no `pending-reload.json`.
//
// These are garbage from an applied reload whose cleanup failed, or from a
// pre-commit attempt that was abandoned. An entry that will not delete must
// not fail worker startup: a recursive delete can return ENOTEMPTY when
// another process recreates an entry while it walks the tree, and failing
// here stranded the session instead of letting it serve on its
// already-committed launch. Removal is retried on the next worker start and
// when the worker root goes. A candidates root that is not a real directory
// is still refused.
func sweepAbandonedCandidates(root string) error {
	return sweepAbandonedCandidatesWith(root, reloadRemove)
}

func sweepAbandonedCandidatesWith(root string, removeEntry func(string) error) error {
	candidates := filepath.Join(root, core.ReloadCandidatesDir)
	info, err := os.Lstat(candidates)
	switch {
	case err == nil:
		if !info.IsDir() {
			return errors.New("reload candidates root is not a directory")
		}
		entries, err := os.ReadDir(candidates)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			path := filepath.Join(candidates, entry.Name())
			if err := removeEntry(path); err != nil {
				slog.Warn("could not remove an abandoned reload candidate; the next worker start will retry",
					"path", path, "error", err.Error())
			}
		}
	case !errors.Is(err, fs.ErrNotExist):
		return err
	}
	return nil
}

const retiredLoginsDir = "retired-logins"

// retiredLoginRecord is a reload's write-once retirement receipt.
type retiredLoginRecord struct {
	OperationID string `json:"operation_id"`
	StoreID     string `json:"store_id"`
	// Login tolerates empty receipts written before capture moved
	// exclusively pre-WAL.
	Login *core.RetiredLoginSnapshot `json:"login"`
}

func (r *retiredLoginRecord) UnmarshalJSON(data []byte) error {
	type plain retiredLoginRecord
	var members map[string]json.RawMessage
	if err := json.Unmarshal(data, &members); err != nil {
		return err
	}
	for _, field := range []string{"operation_id", "store_id"} {
		if _, ok := members[field]; !ok {
			return fmt.Errorf("missing field `%s`", field)
		}
	}
	return json.Unmarshal(data, (*plain)(r))
}

func retiredLoginPath(root, id string) (string, error) {
	if err := core.ValidateCandidateID(id); err != nil {
		return "", err
	}
	relative := filepath.Join(retiredLoginsDir, id+".json")
	if err := core.RejectSymlinks(root, relative, true); err != nil {
		return "", err
	}
	return filepath.Join(root, relative), nil
}

// readRetiredLoginRecord is the reload's receipt, nil when it has none.
func readRetiredLoginRecord(root string, pending *core.PendingInPlaceReload) (*retiredLoginRecord, error) {
	path, err := retiredLoginPath(root, pending.OperationID)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, nil
	case err != nil:
		return nil, err
	}
	var record retiredLoginRecord
	if err := json.Unmarshal(data, &record); err != nil {
		return nil, err
	}
	if record.OperationID != pending.OperationID || record.StoreID != pending.ExpectedStoreID {
		return nil, errors.New("retired login receipt identity mismatch")
	}
	return &record, nil
}

func captureRetiredLogin(root string, pending *core.PendingInPlaceReload) error {
	path, err := retiredLoginPath(root, pending.OperationID)
	if err != nil {
		return err
	}
	var login *core.RetiredLoginSnapshot
	ownershipData, err := os.ReadFile(filepath.Join(root, "ownership.json"))
	switch {
	case err == nil:
		var ownership core.WorkerOwnership
		if err := json.Unmarshal(ownershipData, &ownership); err != nil {
			return err
		}
		launch, err := core.WorkerLaunchConfigRead(filepath.Join(root, "launch.json"))
		if err != nil {
			return err
		}
		bytes, err := core.ReadCopiedLogin(launch.Harness, launch.HarnessHome)
		if err != nil {
			return err
		}
		if bytes != nil {
			harvestable, err := core.HarvestableLoginBytes(launch.Harness, bytes)
			if err != nil {
				slog.Warn("ignoring corrupt retired source login", "harness", launch.Harness, "error", err)
			}
			if err != nil || !harvestable {
				bytes = nil
			}
		}
		if bytes != nil {
			relative, ok := core.CopiedLoginRelativePath(launch.Harness)
			if !ok {
				panic("harvested login has a descriptor")
			}
			login = &core.RetiredLoginSnapshot{
				ID:                pending.OperationID,
				ProfileID:         ownership.ProfileID,
				Harness:           launch.Harness,
				StoreID:           pending.ExpectedStoreID,
				LoginRelativePath: relative,
				Bytes:             bytes,
			}
		}
	// Legacy workers may not have an ownership marker.
	case !errors.Is(err, fs.ErrNotExist):
		return err
	}
	if login == nil {
		switch err := os.Remove(path); {
		case err == nil:
			return core.SyncDirectory(filepath.Join(root, retiredLoginsDir))
		case errors.Is(err, fs.ErrNotExist):
			return nil
		default:
			return err
		}
	}
	record := retiredLoginRecord{OperationID: pending.OperationID, StoreID: pending.ExpectedStoreID, Login: login}
	if err := reloadDirectory(filepath.Join(root, retiredLoginsDir)); err != nil {
		return err
	}
	encoded, err := core.SerdeJSON(record)
	if err != nil {
		return err
	}
	if err := atomicPrivateWrite(path, encoded); err != nil {
		return err
	}
	return core.SyncDirectory(root)
}

// readRetiredLogins is a connection-only read; a WAL in flight cannot be
// acknowledged before replay. (Rust compiles it for Unix and tests.)
func readRetiredLogins(root string) ([]core.RetiredLoginSnapshot, error) {
	logins, _, err := readRetiredLoginsPage(root, nil, math.MaxInt)
	return logins, err
}

// retiredLoginsDeferred reports whether a reload WAL defers retired-login
// reads and acknowledgements until replay.
func retiredLoginsDeferred(root string) (bool, error) {
	if _, err := os.Lstat(filepath.Join(root, core.PendingReloadFile)); err == nil {
		return true, nil
	} else if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	} else {
		return false, err
	}
}

// readRetiredLoginsPage is the receipts after the operation id after, in id
// order, as many as fit maxRawBytes (at least one), and whether more remain.
func readRetiredLoginsPage(root string, after *string, maxRawBytes int) ([]core.RetiredLoginSnapshot, bool, error) {
	logins := []core.RetiredLoginSnapshot{}
	if _, err := os.Lstat(filepath.Join(root, core.PendingReloadFile)); err == nil {
		return logins, false, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, false, err
	}
	if err := core.RejectSymlinks(root, retiredLoginsDir, true); err != nil {
		return nil, false, err
	}
	directory := filepath.Join(root, retiredLoginsDir)
	entries, err := os.ReadDir(directory)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return logins, false, nil
	case err != nil:
		return nil, false, err
	}
	var ids []string
	for _, entry := range entries {
		name := entry.Name()
		extension := filepath.Ext(name)
		id := strings.TrimSuffix(name, extension)
		if extension != ".json" || id == "" {
			continue
		}
		if !entry.Type().IsRegular() {
			return nil, false, errors.New("retired login is not a regular file")
		}
		ids = append(ids, id)
	}
	slices.Sort(ids)
	rawBytes := 0
	for _, id := range ids {
		if after != nil && id <= *after {
			continue
		}
		path := filepath.Join(directory, id+".json")
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, false, err
		}
		var record retiredLoginRecord
		if err := json.Unmarshal(data, &record); err != nil {
			return nil, false, err
		}
		expected, err := retiredLoginPath(root, record.OperationID)
		if err != nil {
			return nil, false, err
		}
		if path != expected {
			return nil, false, errors.New("retired login filename mismatch")
		}
		if login := record.Login; login != nil {
			if login.ID != record.OperationID {
				return nil, false, errors.New("retired login cursor identity mismatch")
			}
			// Charge raw credential bytes AND JSON metadata so many small
			// grants cannot overflow the frame through metadata expansion.
			encoded, err := core.SerdeJSON(login)
			if err != nil {
				return nil, false, err
			}
			charge := len(encoded) - (len(login.Bytes)+2)/3*4 + len(login.Bytes)
			if len(logins) > 0 && charge > max(maxRawBytes-rawBytes, 0) {
				return logins, true, nil
			}
			rawBytes = min(rawBytes+charge, math.MaxInt)
			logins = append(logins, *login)
		}
	}
	return logins, false, nil
}

// ackRetiredLogin removes the receipt of a retired login the daemon has
// adopted. (Rust compiles it for Unix and tests.)
func ackRetiredLogin(root, id, expectedFingerprint string) error {
	if _, err := os.Lstat(filepath.Join(root, core.PendingReloadFile)); err == nil {
		return errors.New("reload is still committing")
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	path, err := retiredLoginPath(root, id)
	if err != nil {
		return err
	}
	data, err := os.ReadFile(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return err
	}
	var record retiredLoginRecord
	if err := json.Unmarshal(data, &record); err != nil {
		return err
	}
	if login := record.Login; login != nil && core.CredentialFingerprint(login.Bytes) != expectedFingerprint {
		return errors.New("retired login receipt changed before acknowledgement")
	}
	switch err := os.Remove(path); {
	case err == nil:
		return core.SyncDirectory(filepath.Join(root, retiredLoginsDir))
	case errors.Is(err, fs.ErrNotExist):
		return nil
	default:
		return err
	}
}

func reconcileRetiredLogin(candidate, home string, record *retiredLoginRecord, manifest *core.ReloadCandidateManifest) error {
	if manifest.SharedLogin != nil {
		return nil
	}
	login := record.Login
	if login == nil {
		return nil
	}
	data, err := os.ReadFile(filepath.Join(candidate, "ownership.json"))
	if err != nil {
		return err
	}
	var ownership core.WorkerOwnership
	if err := json.Unmarshal(data, &ownership); err != nil {
		return err
	}
	launch, err := core.WorkerLaunchConfigRead(filepath.Join(candidate, "launch.json"))
	if err != nil {
		return err
	}
	if ownership.ProfileID != login.ProfileID || launch.Harness != login.Harness {
		return nil
	}
	inspected := home
	absent := false
	components := strings.Split(filepath.ToSlash(login.LoginRelativePath), "/")
	for index := -1; index < len(components); index++ {
		if index >= 0 {
			inspected = filepath.Join(inspected, components[index])
		}
		info, err := os.Lstat(inspected)
		if err == nil && info.Mode()&fs.ModeSymlink != 0 {
			return nil
		}
		if errors.Is(err, fs.ErrNotExist) {
			absent = true
			break
		}
		if err != nil {
			return err
		}
	}
	retiredCopy := core.CredentialCopyForHarness(login.Harness, login.Bytes)
	replace := absent
	if !absent {
		bytes, err := core.ReadCopiedLogin(login.Harness, home)
		if err != nil || bytes == nil {
			return err
		}
		live := core.CredentialSnapshotOf(login.Harness, bytes)
		retired := core.CredentialSnapshotOf(login.Harness, login.Bytes)
		replace = !slices.Equal(retiredCopy, bytes) && core.Reconcile(&live, &retired) != core.SyncActionPush
	}
	if replace {
		path := filepath.Join(home, login.LoginRelativePath)
		parent := home
		for _, component := range components[:len(components)-1] {
			parent = filepath.Join(parent, component)
			if err := reloadDirectory(parent); err != nil {
				return err
			}
		}
		if err := core.RejectSymlinks(home, login.LoginRelativePath, true); err != nil {
			return err
		}
		return atomicPrivateWrite(path, retiredCopy)
	}
	return nil
}
