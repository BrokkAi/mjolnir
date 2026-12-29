// Port of mj-worker/src/worker_runtime/reload_commit.rs.
//
// Durable, replayable promotion of a privately staged harness profile.

package worker

import (
	"context"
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
	"syscall"
	"time"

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
type reloadLayout struct {
	candidates string
	pending    string
	settings   string
	abandoned  string
}

func reloadLayoutFor(layout core.WorkerRootLayout) reloadLayout {
	return reloadLayout{layout.ReloadCandidates, layout.PendingReload, layout.Settings, layout.AbandonedCandidates}
}

var legacyReloadLayout = reloadLayoutFor(core.WorkerRootLayouts(false))
var fencedReloadLayout = reloadLayoutFor(core.WorkerRootLayouts(true))

func runtimeReloadLayout() reloadLayout { return reloadLayoutFor(workerRootLayout) }

func validateReloadCandidate(root, candidateID, operationID, expectedStoreID string) (core.ReloadCandidateManifest, error) {
	return validateReloadCandidateIn(root, candidateID, operationID, expectedStoreID, runtimeReloadLayout())
}

func validateReloadCandidateIn(root, candidateID, operationID, expectedStoreID string, layout reloadLayout) (core.ReloadCandidateManifest, error) {
	var manifest core.ReloadCandidateManifest
	if err := core.ValidateCandidateID(candidateID); err != nil {
		return manifest, err
	}
	candidate := filepath.Join(root, layout.candidates, candidateID)
	if err := core.RejectSymlinks(root, filepath.Join(layout.candidates, candidateID), false); err != nil {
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
	for _, name := range []string{layout.settings, "ownership.json"} {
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
			file.Close() //nolint:errcheck // already failing; the earlier error is reported
			return err
		}
		if err := file.Sync(); err != nil {
			file.Close() //nolint:errcheck // already failing; the earlier error is reported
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
	// The Git setup's launchers are hard links to the running worker's
	// image, which Windows will not open for writing; that image is already
	// durable, so it is the one file left unflushed.
	var self fs.FileInfo
	if runtime.GOOS == "windows" {
		executable, err := os.Executable()
		if err != nil {
			return err
		}
		if self, err = os.Stat(executable); err != nil {
			return err
		}
	}
	return syncReloadTreeExcept(path, self)
}

func syncReloadTreeExcept(path string, self fs.FileInfo) error {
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
			if err := syncReloadTreeExcept(filepath.Join(path, entry.Name()), self); err != nil {
				return err
			}
		}
		return core.SyncDirectory(path)
	case info.Mode().IsRegular() && (self == nil || !os.SameFile(info, self)):
		return syncReloadFile(path, info.Mode())
	}
	return nil
}

// syncReloadFile flushes a file's data to disk. Unix fsync needs no write
// access. Windows' FlushFileBuffers does, so a read-only file is made
// writable for the flush and given its mode back.
func syncReloadFile(path string, mode fs.FileMode) error {
	if runtime.GOOS != "windows" {
		file, err := os.Open(path)
		if err != nil {
			return err
		}
		return errors.Join(file.Sync(), file.Close())
	}
	readOnly := mode&0o200 == 0
	if readOnly {
		if err := os.Chmod(path, mode.Perm()|0o200); err != nil {
			return err
		}
	}
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if err == nil {
		err = errors.Join(file.Sync(), file.Close())
	}
	if readOnly {
		err = errors.Join(err, os.Chmod(path, mode.Perm()))
	}
	return err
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
	if err := syncReloadTree(filepath.Join(root, runtimeReloadLayout().candidates, pending.CandidateID)); err != nil {
		return err
	}
	if err := core.SyncDirectory(filepath.Join(root, runtimeReloadLayout().candidates)); err != nil {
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
	return atomicPrivateWrite(filepath.Join(root, runtimeReloadLayout().pending), data)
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
		return core.RemoveDirAllChecked(path)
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
		if err := copyReloadFile(path, target, info.Mode().Perm()&0o700); err != nil {
			return err
		}
	}
	return core.SyncDirectory(destination)
}

// copyReloadFile copies source's contents to a new private target, gives it
// mode and then flushes it, all through the one write handle: the mode never
// depends on the umask, the flush makes the mode durable too, and Windows'
// FlushFileBuffers checks the handle's write access, not the file's
// read-only attribute.
func copyReloadFile(source, target string, mode fs.FileMode) error {
	input, err := os.Open(source)
	if err != nil {
		return err
	}
	defer input.Close() //nolint:errcheck // read-only handle
	output, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(output, input)
	if err == nil {
		err = output.Chmod(mode)
	}
	if err == nil {
		err = output.Sync()
	}
	return errors.Join(err, output.Close())
}

// applyCommittedReload promotes a committed candidate into the live profile
// home and worker root. Every step can be repeated, so a worker that stopped
// part-way rolls the same reload forward again; the write-ahead record goes
// before the candidate.
func applyCommittedReload(root string, pending *core.PendingInPlaceReload) (core.ReloadCandidateManifest, error) {
	return applyCommittedReloadIn(root, pending, retireAppliedCandidate, runtimeReloadLayout(), true)
}

// applyCommittedReloadWith applies an already-committed reload, then retires
// the consumed candidate.
//
// The candidate is garbage by the time retireCandidate runs: the overlay is
// in the live home, `ownership.json` and `launch.json` are published, and
// `pending-reload.json` is gone. Renaming it out of the candidate namespace
// is atomic and cannot fail because the tree is still changing; the worker's
// GC deletes the retired tree once the replacement bridge is running. A
// failed rename is logged and left for the next worker start to sweep.
func applyCommittedReloadWith(root string, pending *core.PendingInPlaceReload, retireCandidate func(candidate, retired string) error) (core.ReloadCandidateManifest, error) {
	return applyCommittedReloadIn(root, pending, retireCandidate, legacyReloadLayout, true)
}

func applyCommittedReloadIn(root string, pending *core.PendingInPlaceReload, retireCandidate func(candidate, retired string) error, layout reloadLayout, finish bool) (core.ReloadCandidateManifest, error) {
	manifest, err := validateReloadCandidateIn(root, pending.CandidateID, pending.OperationID, pending.ExpectedStoreID, layout)
	if err != nil {
		return manifest, err
	}
	retired, err := readRetiredLoginRecord(root, pending)
	if err != nil {
		return manifest, err
	}
	candidate := filepath.Join(root, layout.candidates, pending.CandidateID)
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
	if info, err := os.Lstat(home); err == nil && core.ModeIsLink(info.Mode()) {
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
		case len(protected) == 0 || (statErr == nil && core.ModeIsLink(info.Mode())):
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
				// Windows names are case-insensitive, as in core.ClearWindowsProfile.
				if !slices.ContainsFunc(protected, func(name string) bool {
					return name == entry.Name() || (runtime.GOOS == "windows" && strings.EqualFold(name, entry.Name()))
				}) {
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
	launch, err := core.WorkerLaunchConfigRead(filepath.Join(candidate, layout.settings))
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
		if err := reconcileRetiredLoginIn(candidate, home, retired, &manifest, layout.settings); err != nil {
			return manifest, err
		}
	}
	for _, name := range []string{"ownership.json", layout.settings} {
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
	if !finish {
		return manifest, nil
	}
	if err := os.Remove(filepath.Join(root, layout.pending)); err != nil {
		return manifest, err
	}
	if err := core.SyncDirectory(root); err != nil {
		return manifest, err
	}
	// The reload is committed and `pending-reload.json` is gone. The
	// candidate is garbage now, so nothing about its cleanup may turn a
	// completed profile switch into a failed Move (#1712). Rename it out of
	// the candidate namespace; the worker's GC deletes it after the
	// replacement bridge opens, and the next worker start sweeps whatever a
	// crash leaves.
	retiredPath := filepath.Join(root, layout.candidates, retiredCandidateName(pending.CandidateID))
	if err := retireCandidate(candidate, retiredPath); err != nil {
		slog.Warn("could not retire the applied reload candidate; the next worker start will sweep it",
			"candidate", candidate, "retired", retiredPath, "error", err.Error())
	}
	return manifest, nil
}

func retiredCandidateName(candidateID string) string {
	return ".retired-" + candidateID
}

func retireAppliedCandidate(candidate, retired string) error {
	err := os.Rename(candidate, retired)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// sweepRetiredCandidate deletes the candidate this worker just retired. Best
// effort: a tree that still has entries is left for the next worker start,
// and the result never touches the committed reload.
func sweepRetiredCandidate(root, candidateID string) {
	// Callers normally pass a candidate that validateReloadCandidate
	// accepted, but the id can still arrive from a legacy request. Never let
	// it escape the candidates directory.
	if err := core.ValidateCandidateID(candidateID); err != nil {
		slog.Warn("refusing to sweep an invalid retired reload candidate id", "candidate_id", candidateID, "error", err.Error())
		return
	}
	candidates := filepath.Join(root, runtimeReloadLayout().candidates)
	directory, err := core.OpenDirNoFollow(candidates)
	if err != nil {
		slog.Warn("could not open the reload candidates directory for retired cleanup", "path", candidates, "error", err.Error())
		return
	}
	defer directory.Close() //nolint:errcheck // directory handle: nothing is written through it
	sweepRetiredCandidateIn(directory, candidateID)
}

// sweepRetiredCandidateIn sweeps a retired candidate through the candidates
// directory handle the reload validated, so a replaced path cannot redirect
// deletion.
func sweepRetiredCandidateIn(candidates *os.File, candidateID string) {
	if err := core.ValidateCandidateID(candidateID); err != nil {
		slog.Warn("refusing to sweep an invalid retired reload candidate id", "candidate_id", candidateID, "error", err.Error())
		return
	}
	retired := retiredCandidateName(candidateID)
	outcome, err := core.RemoveDirAllIn(candidates, retired)
	switch {
	case err != nil:
		slog.Warn("could not remove retired reload candidate; the next worker start will retry", "path", retired, "error", err.Error())
	case outcome.IsLeftovers():
		slog.Warn("could not empty retired reload candidate; the next worker start will retry", "path", outcome.LeftoversPath)
	}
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
	return rollForwardPendingReloadIn(root, legacyReloadLayout)
}

func rollForwardPendingReloadIn(root string, layout reloadLayout) (*string, error) {
	var operation *string
	data, err := os.ReadFile(filepath.Join(root, layout.pending))
	switch {
	case err == nil:
		var pending core.PendingInPlaceReload
		if err := json.Unmarshal(data, &pending); err != nil {
			return nil, err
		}
		if _, err := applyCommittedReloadIn(root, &pending, retireAppliedCandidate, layout, true); err != nil {
			return nil, err
		}
		operation = &pending.OperationID
	case !errors.Is(err, fs.ErrNotExist):
		return nil, err
	}
	retireAbandonedCandidatesIn(root, layout)
	spawnAbandonedCandidateCleanupIn(root, layout)
	return operation, nil
}

// CleanFencedReloadCandidates retires uncommitted candidates after launch
// acceptance. Publication, not startup, applies a committed reload.
func CleanFencedReloadCandidates(root string) error {
	layout := reloadLayoutFor(core.WorkerRootLayouts(true))
	var keep string
	data, err := os.ReadFile(filepath.Join(root, layout.pending))
	if err == nil {
		var pending core.PendingInPlaceReload
		if err := json.Unmarshal(data, &pending); err != nil {
			return err
		}
		keep = pending.CandidateID
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	retireCandidatesExcept(root, layout, keep)
	spawnAbandonedCandidateCleanupIn(root, layout)
	return nil
}

var abandonedCandidatesDir = legacyReloadLayout.abandoned

// retireAbandonedCandidates moves every leftover candidate out of the live
// staging namespace before the worker serves reload requests. The renames
// are O(1); deletion happens later, detached. A candidate that appears
// after this snapshot stays live and is never touched by the abandoned
// cleanup.
func retireAbandonedCandidates(root string) {
	retireAbandonedCandidatesIn(root, legacyReloadLayout)
}

func retireAbandonedCandidatesIn(root string, layout reloadLayout) {
	retireCandidatesExcept(root, layout, "")
}

func retireCandidatesExcept(root string, layout reloadLayout, keep string) {
	live := filepath.Join(root, layout.candidates)
	info, err := os.Lstat(live)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return
	case err != nil:
		slog.Warn("could not inspect reload candidates root; leaving abandoned candidates in place",
			"path", live, "error", err.Error())
		return
	case !info.IsDir():
		slog.Warn("reload candidates root is not a directory; leaving abandoned candidates in place", "path", live)
		return
	}
	abandoned := filepath.Join(root, layout.abandoned)
	info, err = os.Lstat(abandoned)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if err := os.Mkdir(abandoned, 0o777); err != nil {
			slog.Warn("could not create abandoned reload candidates root; leaving abandoned candidates in place",
				"path", abandoned, "error", err.Error())
			return
		}
	case err != nil:
		slog.Warn("could not inspect abandoned reload candidates root; leaving abandoned candidates in place",
			"path", abandoned, "error", err.Error())
		return
	case !info.IsDir():
		slog.Warn("abandoned reload candidates root is not a directory; leaving abandoned candidates in place", "path", abandoned)
		return
	}
	entries, err := os.ReadDir(live)
	if err != nil {
		slog.Warn("could not scan reload candidates; leaving abandoned candidates in place",
			"path", live, "error", err.Error())
		return
	}
	nonce := time.Now().UnixNano()
	if nonce < 0 {
		nonce = 0
	}
	// The destination deliberately omits the entry name: a long candidate
	// name may not fit in one component. The sequence keeps destinations
	// unique across entries; uint64 arithmetic wraps as Rust's
	// wrapping_add does.
	var sequence uint64
	for _, entry := range entries {
		if keep != "" && entry.Name() == keep {
			continue
		}
		path := filepath.Join(live, entry.Name())
		for {
			destination := filepath.Join(abandoned, fmt.Sprintf("abandoned-%d-%d-%d", os.Getpid(), nonce, sequence))
			err := os.Rename(path, destination)
			if err == nil || errors.Is(err, fs.ErrNotExist) {
				sequence++
				break
			}
			if errors.Is(err, fs.ErrExist) || errors.Is(err, syscall.ENOTEMPTY) {
				// Retry only when the destination really exists; any other
				// error with this shape is this entry's failure.
				if _, statErr := os.Stat(destination); statErr == nil {
					sequence++
					continue
				}
			}
			slog.Warn("could not retire an abandoned reload candidate; leaving it in place",
				"path", path, "error", err.Error())
			sequence++
			break
		}
	}
}

// spawnAbandonedCandidateCleanup deletes the worker-owned abandoned trees
// after the renames are complete. Startup only schedules this; a large tree
// cannot delay opening the bridge. Rust runs it on a detached thread; the
// goroutine is not joined either, and the next start retries anything it
// loses.
func spawnAbandonedCandidateCleanup(root string) {
	spawnAbandonedCandidateCleanupIn(root, legacyReloadLayout)
}

func spawnAbandonedCandidateCleanupIn(root string, layout reloadLayout) {
	abandoned := filepath.Join(root, layout.abandoned)
	go sweepAbandonedCandidatesWith(abandoned, removeAbandonedEntry)
}

// sweepAbandonedCandidatesWith is the best-effort deletion of the entries in
// an abandoned directory. The caller has already moved them out of the live
// namespace. The paths are collected before any is removed, for the same
// readdir-offset reason as the removal itself.
func sweepAbandonedCandidatesWith(directory string, removeEntry func(string) error) {
	entries, err := os.ReadDir(directory)
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	if err != nil {
		slog.Warn("could not scan abandoned reload candidates", "path", directory, "error", err.Error())
		return
	}
	for _, entry := range entries {
		path := filepath.Join(directory, entry.Name())
		if err := removeEntry(path); err != nil {
			slog.Warn("could not remove an abandoned reload candidate; the next worker start will retry",
				"path", path, "error", err.Error())
		}
	}
}

func removeAbandonedEntry(path string) error {
	info, err := os.Lstat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return err
	case info.IsDir():
		outcome, err := core.RemoveDirAll(path)
		if err != nil {
			return err
		}
		if outcome.IsLeftovers() {
			slog.Warn("could not empty an abandoned reload candidate; the next worker start will retry",
				"path", outcome.LeftoversPath)
		}
		return nil
	}
	// os.Remove falls back to removing an empty directory, as Rust does
	// after remove_file fails.
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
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
		launch, err := core.WorkerLaunchConfigRead(filepath.Join(root, runtimeReloadLayout().settings))
		if err != nil {
			return err
		}
		bytes, err := core.ReadCopiedLogin(launch.Harness, launch.HarnessHome)
		if err != nil {
			return err
		}
		harvestable := false
		if bytes != nil {
			var err error
			harvestable, err = core.HarvestableLoginBytes(launch.Harness, bytes)
			if err != nil {
				slog.Warn("ignoring corrupt retired source login", "harness", launch.Harness, "error", err)
				harvestable = false
			}
		}
		// The worker knows neither the profile's scheme nor whether the
		// profile still exists; the daemon decides both when it adopts. The
		// home is the source's own, and the bridge has been reaped.
		var reading core.CopyReading = core.CopyReadingAbsent{}
		if bytes != nil {
			reading = core.CopyReadingPresent{Harvestable: harvestable}
		}
		_, adopt := core.HarvestDecision(&core.HarvestFacts{
			Kind:             launch.Harness,
			Custody:          core.CustodyCopy,
			StagedHomeOwned:  true,
			OwnershipProfile: &ownership.ProfileID,
			ExpectedProfile:  ownership.ProfileID,
			Profile:          core.ProfileStatePresent,
			WriterGone:       true,
			// This is the commit itself, before the log exists.
			ReloadCommitPending: false,
			Copy:                reading,
		}).(core.HarvestAdopt)
		if adopt && bytes != nil {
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
	if _, err := os.Lstat(filepath.Join(root, runtimeReloadLayout().pending)); err == nil {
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
	if _, err := os.Lstat(filepath.Join(root, runtimeReloadLayout().pending)); err == nil {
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
	walPending := true
	if _, err := os.Lstat(filepath.Join(root, runtimeReloadLayout().pending)); errors.Is(err, fs.ErrNotExist) {
		walPending = false
	} else if err != nil {
		return err
	}
	path, err := retiredLoginPath(root, id)
	if err != nil {
		return err
	}
	var record *retiredLoginRecord
	data, err := os.ReadFile(path)
	switch {
	case err == nil:
		record = new(retiredLoginRecord)
		if err := json.Unmarshal(data, record); err != nil {
			return err
		}
	case errors.Is(err, fs.ErrNotExist):
	default:
		return err
	}
	var held core.Held
	switch {
	case record == nil:
		held = core.HeldNothing{}
	case record.Login == nil:
		held = core.HeldNoLogin{}
	default:
		held = core.HeldLogin{Fingerprint: core.CredentialFingerprint(record.Login.Bytes)}
	}
	switch core.AckPlanOf(walPending, held, expectedFingerprint) {
	case core.AckRefuseReloadCommitting:
		return errors.New("reload is still committing")
	case core.AckRefuseChanged:
		return errors.New("retired login receipt changed before acknowledgement")
	case core.AckAlreadyGone:
		return nil
	case core.AckDelete:
		switch err := os.Remove(path); {
		case err == nil:
			return core.SyncDirectory(filepath.Join(root, retiredLoginsDir))
		case errors.Is(err, fs.ErrNotExist):
			return nil
		default:
			return err
		}
	}
	panic("unclassified acknowledgement plan")
}

func reconcileRetiredLogin(candidate, home string, record *retiredLoginRecord, manifest *core.ReloadCandidateManifest) error {
	return reconcileRetiredLoginIn(candidate, home, record, manifest, legacyReloadLayout.settings)
}

func reconcileRetiredLoginIn(candidate, home string, record *retiredLoginRecord, manifest *core.ReloadCandidateManifest, settings string) error {
	sharesProfileLogin := manifest.SharedLogin != nil
	login := record.Login
	// A shared login is kept whatever the identity, so the candidate's
	// identity files are not read for it.
	sameProfileAndHarness := false
	if login != nil && !sharesProfileLogin {
		data, err := os.ReadFile(filepath.Join(candidate, "ownership.json"))
		if err != nil {
			return err
		}
		var ownership core.WorkerOwnership
		if err := json.Unmarshal(data, &ownership); err != nil {
			return err
		}
		launch, err := core.WorkerLaunchConfigRead(filepath.Join(candidate, settings))
		if err != nil {
			return err
		}
		sameProfileAndHarness = ownership.ProfileID == login.ProfileID && launch.Harness == login.Harness
	}
	// Nothing at the destination is read until the identity says the receipt
	// may be restored there: an unreadable destination of another profile or
	// harness must not fail the reload.
	if _, keep := core.RestoreGate(sharesProfileLogin, login != nil, sameProfileAndHarness); keep {
		return nil
	}
	inspected := home
	link := false
	absent := false
	components := strings.Split(filepath.ToSlash(login.LoginRelativePath), "/")
	for index := -1; index < len(components); index++ {
		if index >= 0 {
			inspected = filepath.Join(inspected, components[index])
		}
		info, err := os.Lstat(inspected)
		if err == nil && core.ModeIsLink(info.Mode()) {
			link = true
			break
		}
		if errors.Is(err, fs.ErrNotExist) {
			absent = true
			break
		}
		if err != nil {
			return err
		}
	}
	var current []byte
	if !link && !absent {
		var err error
		current, err = core.ReadCopiedLogin(login.Harness, home)
		if err != nil {
			return err
		}
	}
	restorePlan := func(destination core.Destination) core.Restore {
		return core.RestorePlanOf(&core.RestoreFacts{
			SharesProfileLogin:    sharesProfileLogin,
			Receipt:               login.Bytes,
			HasReceipt:            true,
			SameProfileAndHarness: sameProfileAndHarness,
			Destination:           destination,
			Kind:                  login.Harness,
		})
	}
	var destination core.Destination
	switch {
	case link:
		destination = core.DestinationLink{}
	case absent:
		destination = core.DestinationAbsent{}
	case current != nil:
		destination = core.DestinationRegular{Bytes: current}
	default:
		destination = core.DestinationNotARegularFile{}
	}
	if _, write := restorePlan(destination).(core.RestoreWrite); !write {
		return nil
	}
	retiredCopy := core.CredentialCopyForHarness(login.Harness, login.Bytes)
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
	// The restore is decided again on the destination as it is under the
	// harness's commit lock: a native commit may have written it since it was
	// read above. The reload commit has no caller context, and the lock wait
	// is bounded.
	_, err := core.ReplaceCredentialFile(context.Background(), login.Harness, path, retiredCopy, func(current core.CredentialSnapshot, currentBytes []byte) bool {
		var locked core.Destination = core.DestinationAbsent{}
		if current.Present {
			locked = core.DestinationRegular{Bytes: currentBytes}
		}
		_, write := restorePlan(locked).(core.RestoreWrite)
		return write
	})
	return err
}
