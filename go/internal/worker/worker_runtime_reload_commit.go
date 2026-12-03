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
	return atomicPrivateWriteNoSyncDir(filepath.Join(root, core.PendingReloadFile), data)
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
	manifest, err := validateReloadCandidate(root, pending.CandidateID, pending.OperationID, pending.ExpectedStoreID)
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
	if err := os.RemoveAll(candidate); err != nil {
		return manifest, err
	}
	return manifest, nil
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
	candidates := filepath.Join(root, core.ReloadCandidatesDir)
	info, err := os.Lstat(candidates)
	switch {
	case err == nil:
		if !info.IsDir() {
			return nil, errors.New("reload candidates root is not a directory")
		}
		entries, err := os.ReadDir(candidates)
		if err != nil {
			return nil, err
		}
		for _, entry := range entries {
			if err := reloadRemove(filepath.Join(candidates, entry.Name())); err != nil {
				return nil, err
			}
		}
	case !errors.Is(err, fs.ErrNotExist):
		return nil, err
	}
	return operation, nil
}
