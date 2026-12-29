// Port of mj-session-runtime/src/live_sync.rs.

// Materialization of an unpublished mirror generation.

package sessionruntime

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// SyncByteSource reads the bytes of a worker's sync file range; the relay
// client is one, tests supply others.
type SyncByteSource interface {
	Read(ctx context.Context, file string, offset uint64, length uint64) ([]byte, error)
}

// PrepareSyncAnswer is a worker's answer to a prepared sync.
type PrepareSyncAnswer struct {
	Files               []core.SyncFile
	WorkerFieldsOrdinal uint64
	Git                 []core.RepositoryGitCapture
	PrimaryID           string
	CaptureTime         time.Time
	CheckpointTime      *time.Time
}

// BuiltGeneration is an unpublished mirror generation: its build directory (a
// temporary directory the owner removes), manifest and the files nothing
// references.
type BuiltGeneration struct {
	BuildDir       string
	ManifestSHA256 string
	Manifest       checkpoint.Manifest
	Unreferenced   []string
}

// liveSyncProbe is what Rust's cfg(test) task-locals (SYNCED_DIRS,
// LOG_HASH_READ_BYTES and MATERIALIZER_BYTES) collect. A test puts one on the
// context of a sync with withLiveSyncProbe; production never does.
type liveSyncProbe struct {
	syncedDir         func(path string)
	logHashRead       func(bytes uint64)
	materializerWrite func(kind core.SyncType, bytes int)
}

type liveSyncProbeKey struct{}

func withLiveSyncProbe(ctx context.Context, probe *liveSyncProbe) context.Context {
	return context.WithValue(ctx, liveSyncProbeKey{}, probe)
}

func liveSyncProbeFrom(ctx context.Context) *liveSyncProbe {
	probe, _ := ctx.Value(liveSyncProbeKey{}).(*liveSyncProbe)
	return probe
}

func recordMaterializerWrite(ctx context.Context, kind core.SyncType, length int) {
	if probe := liveSyncProbeFrom(ctx); probe != nil && probe.materializerWrite != nil {
		probe.materializerWrite(kind, length)
	}
}

// syncCancelledError is Rust's `SyncCancelled`: the sync stopped because
// its cancellation token fired, a preemption by a checkpoint or a lifecycle
// operation, not a failure to report.
type syncCancelledError struct{}

func (syncCancelledError) Error() string { return "live sync cancelled" }

// errSyncCancelled is the typed cancellation every cancellation point
// raises, as Rust's `bail!(SyncCancelled)`.
var errSyncCancelled error = syncCancelledError{}

// isSyncCancelled reports whether err, or any cause behind it, is the typed
// cancellation, as Rust's `error.is::<SyncCancelled>()`.
func isSyncCancelled(err error) bool {
	var cancelled syncCancelledError
	return errors.As(err, &cancelled)
}

// syncCancelled is Rust's `ensure!(!cancel.is_cancelled(), SyncCancelled)`.
func syncCancelled(ctx context.Context) error {
	if ctx.Err() != nil {
		return errSyncCancelled
	}
	return nil
}

// syncAdvanced reports a completed step at a cancellation point.
func syncAdvanced(ctx context.Context) error {
	if core.LiveSyncProgress(ctx) != nil {
		return errSyncCancelled
	}
	return nil
}

// classifySyncCancel turns an error that ended a wait because ctx was
// cancelled into errSyncCancelled, while preserving any real failure that
// raced with preemption.
func classifySyncCancel(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil && errors.Is(err, ctxErr) {
		return errSyncCancelled
	}
	return err
}

func openPublishedFile(ctx context.Context, sessionDir string, file *checkpoint.ManifestFile) (io.ReadCloser, error) {
	return checkpoint.OpenPublishedFile(sessionDir, file)
}

const chunk uint64 = 1024 * 1024

func transfer(ctx context.Context, source SyncByteSource, path string, syncType core.SyncType, start uint64, length uint64, output io.Writer) (string, error) {
	hash := sha256.New()
	var done uint64
	for done < length {
		if err := syncAdvanced(ctx); err != nil {
			return "", err
		}
		n := min(length-done, chunk)
		data, err := source.Read(ctx, path, start+done, n)
		if err != nil {
			return "", classifySyncCancel(ctx, err)
		}
		if uint64(len(data)) != n {
			return "", fmt.Errorf("short sync read for %s", path)
		}
		hash.Write(data)
		if _, err := output.Write(data); err != nil {
			return "", err
		}
		recordMaterializerWrite(ctx, syncType, len(data))
		done += n
	}
	return core.LowerHex(hash.Sum(nil)), nil
}

// logIntegrity hashes a published log: only the final partial chunk can
// change when a published log grows.
func logIntegrity(ctx context.Context, path string, length uint64, previousLen uint64, oldHashes []string) ([]string, string, error) {
	fullChunks := previousLen / chunk
	if uint64(len(oldHashes)) != (previousLen+chunk-1)/chunk {
		return nil, "", errors.New("invalid published chunk hashes")
	}
	hashes := append([]string{}, oldHashes[:fullChunks]...)
	file, err := os.Open(path)
	if err != nil {
		return nil, "", err
	}
	defer file.Close() //nolint:errcheck // read-only handle
	if _, err := file.Seek(int64(fullChunks*chunk), io.SeekStart); err != nil {
		return nil, "", err
	}
	probe := liveSyncProbeFrom(ctx)
	counted := func(n uint64) {
		if probe != nil && probe.logHashRead != nil {
			probe.logHashRead(n)
		}
	}
	remaining := length - fullChunks*chunk
	buf := make([]byte, chunk)
	for remaining > 0 {
		if err := syncAdvanced(ctx); err != nil {
			return nil, "", err
		}
		n := min(remaining, chunk)
		if _, err := io.ReadFull(file, buf[:n]); err != nil {
			return nil, "", err
		}
		counted(n)
		digest := sha256.Sum256(buf[:n])
		hashes = append(hashes, core.LowerHex(digest[:]))
		remaining -= n
	}
	tailLen := min(length, 64*1024)
	if _, err := file.Seek(int64(length-tailLen), io.SeekStart); err != nil {
		return nil, "", err
	}
	if _, err := io.ReadFull(file, buf[:tailLen]); err != nil {
		return nil, "", err
	}
	counted(tailLen)
	digest := sha256.Sum256(buf[:tailLen])
	return hashes, core.LowerHex(digest[:]), nil
}

func copyChunks(ctx context.Context, input io.Reader, output io.Writer, syncType core.SyncType) error {
	buffer := make([]byte, chunk)
	for {
		if err := syncCancelled(ctx); err != nil {
			return err
		}
		n, err := input.Read(buffer)
		if n > 0 {
			if _, writeErr := output.Write(buffer[:n]); writeErr != nil {
				return writeErr
			}
			recordMaterializerWrite(ctx, syncType, n)
			if err := syncAdvanced(ctx); err != nil {
				return err
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// retainSqliteFiles hard-links the published base and patches of a SQLite
// file into this build; the paths are relative to sessionDir.
func retainSqliteFiles(ctx context.Context, sessionDir string, buildName string, index int, old *checkpoint.ManifestFile) (string, []checkpoint.SqlitePatch, error) {
	base := filepath.Join(buildName, fmt.Sprintf("db-%d-base", index))
	if err := os.Link(filepath.Join(sessionDir, old.Storage), filepath.Join(sessionDir, base)); err != nil {
		return "", nil, err
	}
	var patches []checkpoint.SqlitePatch
	for number, patch := range old.Patches {
		storage := filepath.Join(buildName, fmt.Sprintf("db-%d-patch-%d", index, number))
		if err := os.Link(filepath.Join(sessionDir, patch.Storage), filepath.Join(sessionDir, storage)); err != nil {
			return "", nil, err
		}
		patches = append(patches, checkpoint.SqlitePatch{
			Storage:    storage,
			Pages:      slices.Clone(patch.Pages),
			PageCount:  patch.PageCount,
			DataOffset: patch.DataOffset,
		})
	}
	return base, patches, nil
}

func syncDir(ctx context.Context, path string) error {
	if probe := liveSyncProbeFrom(ctx); probe != nil && probe.syncedDir != nil {
		probe.syncedDir(path)
	}
	return core.SyncDirectory(path)
}

func createPrivateDir(ctx context.Context, path string) error {
	if err := core.CreateOwnerOnlyDirectory(path); err != nil {
		return err
	}
	if runtime.GOOS != "windows" {
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return errors.New("mirror path is not a directory")
		}
		if err := os.Chmod(path, 0o700); err != nil {
			return err
		}
	}
	return nil
}

func createPrivateOSFile(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
}

// pathComponentsAllNormal is Rust's `Path::new(path).components().all(|c|
// matches!(c, Component::Normal(_)))`.
func pathComponentsAllNormal(path string) bool {
	for _, component := range core.PathComponents(path) {
		switch component {
		case ".", "..", "/", "\\":
			return false
		}
		if filepath.VolumeName(component) != "" {
			return false
		}
	}
	return true
}

func isLogSyncType(syncType core.SyncType) bool {
	return syncType == core.SyncTypeAppendLog || syncType == core.SyncTypeCompressedAppendLog
}

func isHexDigits(text string) bool {
	for i := 0; i < len(text); i++ {
		c := text[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
			return false
		}
	}
	return true
}

// hasGitPart is whether some item is the named part of repository id's Git
// capture.
func hasGitPart(items []core.SyncFile, id string, name string) bool {
	return slices.ContainsFunc(items, func(item core.SyncFile) bool {
		partID, partName, ok := checkpoint.GitPart(item.Path, "")
		return ok && partID == id && partName == name
	})
}

func materializeGenerationWithIntent(ctx context.Context, sessionDir string, published *checkpoint.Manifest, answer *PrepareSyncAnswer, trigger string, source SyncByteSource, historyOnly bool) (built BuiltGeneration, err error) {
	if historyOnly && !(len(answer.Git) == 0 && !slices.ContainsFunc(answer.Files, func(f core.SyncFile) bool { return strings.HasPrefix(f.Path, "git/") })) {
		return BuiltGeneration{}, errors.New("history-only sync supplied Git parts")
	}
	mirrorRoot := filepath.Dir(sessionDir)
	if mirrorRoot == sessionDir {
		return BuiltGeneration{}, errors.New("mirror session has no parent")
	}
	if err := createPrivateDir(ctx, mirrorRoot); err != nil {
		return BuiltGeneration{}, err
	}
	if err := createPrivateDir(ctx, sessionDir); err != nil {
		return BuiltGeneration{}, err
	}
	buildDir, err := os.MkdirTemp(sessionDir, "build-")
	if err != nil {
		return BuiltGeneration{}, err
	}
	// The build directory is the owner's once this returns; on failure it
	// goes with the error, as Rust's dropped TempDir does.
	defer func() {
		if err != nil {
			core.RemoveAllLeftover(buildDir, core.LeftoverScratch)
		}
	}()
	buildName := filepath.Base(buildDir)
	live := filepath.Join(sessionDir, core.SessionMirrorLiveDir)
	if err := createPrivateDir(ctx, live); err != nil {
		return BuiltGeneration{}, err
	}
	var publishedFiles []checkpoint.ManifestFile
	if published != nil {
		publishedFiles = published.Files
	}
	// A prior failed writer may have left an unpublished tail. The actor owns
	// the exclusive sync slot, and readers are limited to the published prefix.
	for i := range publishedFiles {
		old := &publishedFiles[i]
		if err := syncAdvanced(ctx); err != nil {
			return BuiltGeneration{}, err
		}
		if !isLogSyncType(old.SyncType) {
			continue
		}
		if err := truncateUnpublishedTail(filepath.Join(sessionDir, old.Storage), old.Len); err != nil {
			return BuiltGeneration{}, err
		}
	}
	previous := map[string]*checkpoint.ManifestFile{}
	for i := range publishedFiles {
		previous[publishedFiles[i].Path] = &publishedFiles[i]
	}
	seen := map[string]struct{}{}
	var files []checkpoint.ManifestFile
	items := slices.Clone(answer.Files)
	gitOrdinals := map[string]uint64{}
	retainedCheckouts := map[string]string{}
	gitCaptureTimes := map[string]string{}
	var repositoriesCovered []string
	var primaryCapture core.GitCapture = core.GitCaptureCaptured{}
	if len(answer.Git) != 0 {
		primaries := 0
		for _, result := range answer.Git {
			if result.ID == answer.PrimaryID {
				primaries++
			}
		}
		if primaries != 1 {
			return BuiltGeneration{}, errors.New("Git capture must report the primary exactly once")
		}
	}
	gitIDs := map[string]struct{}{}
	for _, result := range answer.Git {
		if _, duplicate := gitIDs[result.ID]; duplicate {
			return BuiltGeneration{}, fmt.Errorf("duplicate Git capture for %s", result.ID)
		}
		gitIDs[result.ID] = struct{}{}
		id := result.ID
		primary := id == answer.PrimaryID
		if primary {
			primaryCapture = result.Capture
		}
		prefix := "git/"
		if id != "" {
			prefix = "git/" + id + "/"
		}
		hasPrefix := func() bool {
			return slices.ContainsFunc(items, func(f core.SyncFile) bool { return strings.HasPrefix(f.Path, prefix) })
		}
		switch capture := result.Capture.(type) {
		case core.GitCaptureBorrowed:
		case core.GitCaptureRetained:
			if !filepath.IsAbs(capture.Checkout) {
				return BuiltGeneration{}, errors.New("retained checkout path is not absolute")
			}
			if hasPrefix() {
				return BuiltGeneration{}, fmt.Errorf("retained checkout supplied Git files for %s", id)
			}
			retainedCheckouts[id] = capture.Checkout
		case core.GitCaptureCaptured:
			if !hasGitPart(items, id, "metadata.json") {
				return BuiltGeneration{}, fmt.Errorf("Git capture missing metadata for %s", id)
			}
			if !hasGitPart(items, id, "checkout.json") {
				return BuiltGeneration{}, fmt.Errorf("Git capture missing checkout metadata for %s", id)
			}
			gitOrdinals[id] = answer.WorkerFieldsOrdinal
			gitCaptureTimes[id] = core.FormatChronoRFC3339(answer.CaptureTime)
			if id != "" {
				repositoriesCovered = append(repositoriesCovered, id)
			}
		case core.GitCaptureFailed:
			if hasPrefix() {
				return BuiltGeneration{}, fmt.Errorf("failed capture supplied Git files for %s", id)
			}
			if published != nil {
				part, err := priorGitCapture(published, id, primary, answer.CheckpointTime)
				if err != nil {
					return BuiltGeneration{}, err
				}
				if part != nil {
					for _, file := range part.files {
						path := file.Path
						if part.legacy {
							path = prefix + file.Path[len("git/"):]
						}
						previous[path] = file
						items = append(items, core.SyncFile{
							Path:     path,
							SyncType: file.SyncType,
							Inode:    cloneStringPtr(file.Inode),
							Delta:    core.SyncFileDeltaUnchanged{},
						})
					}
					gitOrdinals[id] = part.ordinal
					if part.captured != nil {
						gitCaptureTimes[id] = *part.captured
					}
					if id != "" {
						repositoriesCovered = append(repositoriesCovered, id)
					}
				}
			}
			if _, covered := gitOrdinals[id]; primary && !covered && answer.CheckpointTime == nil {
				return BuiltGeneration{}, errors.New("primary Git capture failed without a previous Git capture")
			}
		}
	}
	var gitOrdinal *uint64
	if value, found := gitOrdinals[answer.PrimaryID]; found {
		gitOrdinal = &value
	}
	for index, item := range items {
		if err := syncAdvanced(ctx); err != nil {
			return BuiltGeneration{}, err
		}
		if item.Path == "" || !pathComponentsAllNormal(item.Path) {
			return BuiltGeneration{}, errors.New("invalid sync path")
		}
		if _, duplicate := seen[item.Path]; duplicate {
			return BuiltGeneration{}, fmt.Errorf("duplicate sync path %s", item.Path)
		}
		seen[item.Path] = struct{}{}
		old := previous[item.Path]
		f := checkpoint.ManifestFile{
			Path:     item.Path,
			SyncType: item.SyncType,
			Inode:    cloneStringPtr(item.Inode),
		}
		switch delta := item.Delta.(type) {
		case core.SyncFileDeltaUnchanged:
			if old == nil {
				return BuiltGeneration{}, errors.New("unchanged file has no published version")
			}
			if old.SyncType != item.SyncType {
				return BuiltGeneration{}, errors.New("sync type changed for unchanged file")
			}
			f = cloneManifestFile(old)
			f.Inode = cloneStringPtr(item.Inode)
			if item.SyncType == core.SyncTypeSqlitePages {
				storage, patches, err := retainSqliteFiles(ctx, sessionDir, buildName, index, old)
				if err != nil {
					return BuiltGeneration{}, err
				}
				f.Storage, f.Patches = storage, patches
			} else if !isLogSyncType(item.SyncType) {
				relative := filepath.Join(buildName, fmt.Sprintf("retained-%d", index))
				destination := filepath.Join(sessionDir, relative)
				if os.Link(filepath.Join(sessionDir, old.Storage), destination) != nil {
					if err := copyPublishedFile(ctx, filepath.Join(sessionDir, old.Storage), destination, old.SyncType); err != nil {
						return BuiltGeneration{}, err
					}
				}
				// A hard link refers to the already-synced published file.
				f.Storage = relative
			}
		case core.SyncFileDeltaWhole:
			if item.SyncType == core.SyncTypeSqlitePages {
				return BuiltGeneration{}, errors.New("whole SQLite file is not a page delta")
			}
			var relative string
			if isLogSyncType(item.SyncType) {
				relative = filepath.Join(core.SessionMirrorLiveDir, fmt.Sprintf("%s-%d", buildName, index))
			} else {
				relative = filepath.Join(buildName, fmt.Sprintf("file-%d-%s", index, delta.Sha256))
			}
			if len(delta.Sha256) != 64 || !isHexDigits(delta.Sha256) {
				return BuiltGeneration{}, errors.New("invalid hash")
			}
			path := filepath.Join(sessionDir, relative)
			if err := func() error {
				output, err := createPrivateOSFile(path)
				if err != nil {
					return err
				}
				defer output.Close() //nolint:errcheck // closed and checked on the success path
				sum, err := transfer(ctx, source, item.Path, item.SyncType, 0, delta.Len, output)
				if err != nil {
					return err
				}
				if sum != delta.Sha256 {
					return fmt.Errorf("hash mismatch for %s", item.Path)
				}
				if err := output.Sync(); err != nil {
					return err
				}
				return output.Close()
			}(); err != nil {
				return BuiltGeneration{}, err
			}
			f.Storage = relative
			f.Len = delta.Len
			if isLogSyncType(item.SyncType) {
				hashes, tail, err := logIntegrity(ctx, path, delta.Len, 0, nil)
				if err != nil {
					return BuiltGeneration{}, err
				}
				f.ChunkHashes = hashes
				f.TailSha256 = &tail
			} else {
				sum := delta.Sha256
				f.Sha256 = &sum
			}
		case core.SyncFileDeltaAppend:
			if !isLogSyncType(item.SyncType) {
				return BuiltGeneration{}, errors.New("append on non-log")
			}
			if old == nil {
				return BuiltGeneration{}, errors.New("append has no published version")
			}
			if old.SyncType != item.SyncType || old.Len != delta.From || delta.To < delta.From {
				return BuiltGeneration{}, errors.New("invalid append bounds")
			}
			path := filepath.Join(sessionDir, old.Storage)
			info, err := os.Stat(path)
			if err != nil {
				return BuiltGeneration{}, err
			}
			if uint64(info.Size()) != delta.From {
				return BuiltGeneration{}, errors.New("live log length differs from published length")
			}
			staging := filepath.Join(buildDir, fmt.Sprintf("append-%d", index))
			if err := func() error {
				tmp, err := createPrivateOSFile(staging)
				if err != nil {
					return err
				}
				defer tmp.Close() //nolint:errcheck // closed and checked on the success path
				sum, err := transfer(ctx, source, item.Path, item.SyncType, delta.From, delta.To-delta.From, tmp)
				if err != nil {
					return err
				}
				if sum != delta.RangeSha256 {
					return fmt.Errorf("hash mismatch for %s", item.Path)
				}
				return tmp.Close()
			}(); err != nil {
				return BuiltGeneration{}, err
			}
			if err := appendStaged(ctx, staging, path, item.SyncType); err != nil {
				return BuiltGeneration{}, err
			}
			if err := os.Remove(staging); err != nil {
				return BuiltGeneration{}, err
			}
			f.Storage = old.Storage
			f.Len = delta.To
			hashes, tail, err := logIntegrity(ctx, path, delta.To, delta.From, old.ChunkHashes)
			if err != nil {
				return BuiltGeneration{}, err
			}
			f.ChunkHashes = hashes
			f.TailSha256 = &tail
		case core.SyncFileDeltaPages:
			page, err := materializeSqlitePages(ctx, sessionDir, buildName, index, &item, delta, old, source)
			if err != nil {
				return BuiltGeneration{}, err
			}
			f = page
		default:
			return BuiltGeneration{}, fmt.Errorf("unknown sync delta %T", item.Delta)
		}
		files = append(files, f)
	}
	if err := syncAdvanced(ctx); err != nil {
		return BuiltGeneration{}, err
	}
	var gitNotices []string
	for i := range files {
		file := &files[i]
		if !strings.HasPrefix(file.Path, "git/") || !strings.HasSuffix(file.Path, "/metadata.json") {
			continue
		}
		content, err := os.ReadFile(filepath.Join(sessionDir, file.Storage))
		if err != nil {
			return BuiltGeneration{}, err
		}
		var metadata core.WorkspaceSnapshotMetadata
		if err := json.Unmarshal(content, &metadata); err != nil {
			return BuiltGeneration{}, fmt.Errorf("parse Git capture metadata: %w", err)
		}
		gitNotices = append(gitNotices, metadata.Notices...)
	}
	manifest := checkpoint.Manifest{
		Files:               files,
		RepositoriesCovered: repositoriesCovered,
		WorkerFieldsOrdinal: answer.WorkerFieldsOrdinal,
		Trigger:             trigger,
		Git:                 primaryCapture,
		GitOrdinal:          gitOrdinal,
		GitOrdinals:         gitOrdinals,
		GitCaptureTimes:     &gitCaptureTimes,
		HistoryOnly:         historyOnly,
		GitNotices:          gitNotices,
	}
	if len(retainedCheckouts) != 0 {
		manifest.RetainedCheckouts = retainedCheckouts
	}
	if answer.PrimaryID != "" {
		primary := answer.PrimaryID
		manifest.PrimaryRepository = &primary
	}
	for _, directory := range []string{live, buildDir, sessionDir} {
		if err := syncDir(ctx, directory); err != nil {
			return BuiltGeneration{}, err
		}
	}
	if err := syncAdvanced(ctx); err != nil {
		return BuiltGeneration{}, err
	}
	manifestBytes, err := core.SerdeJSON(manifest)
	if err != nil {
		return BuiltGeneration{}, err
	}
	if err := writePrivateFileSynced(filepath.Join(buildDir, "manifest.json"), manifestBytes); err != nil {
		return BuiltGeneration{}, err
	}
	for _, directory := range []string{live, buildDir, sessionDir} {
		if err := syncDir(ctx, directory); err != nil {
			return BuiltGeneration{}, err
		}
	}
	// Persist the session and mirror-root entries before publishing the row.
	if err := syncDir(ctx, mirrorRoot); err != nil {
		return BuiltGeneration{}, err
	}
	mirrorRootParent := filepath.Dir(mirrorRoot)
	if mirrorRootParent == mirrorRoot {
		return BuiltGeneration{}, errors.New("mirror root has no parent")
	}
	if err := syncDir(ctx, mirrorRootParent); err != nil {
		return BuiltGeneration{}, err
	}
	references := func(m *checkpoint.Manifest) map[string]struct{} {
		referenced := map[string]struct{}{}
		for _, file := range m.Files {
			referenced[file.Storage] = struct{}{}
			for _, patch := range file.Patches {
				referenced[patch.Storage] = struct{}{}
			}
		}
		return referenced
	}
	refs := references(&manifest)
	unreferenced := map[string]struct{}{}
	if published != nil {
		for path := range references(published) {
			if _, kept := refs[path]; !kept {
				unreferenced[filepath.Join(sessionDir, path)] = struct{}{}
			}
		}
	}
	entries, err := os.ReadDir(live)
	if err != nil {
		return BuiltGeneration{}, err
	}
	for _, entry := range entries {
		if err := syncAdvanced(ctx); err != nil {
			return BuiltGeneration{}, err
		}
		relative := filepath.Join(core.SessionMirrorLiveDir, entry.Name())
		if _, kept := refs[relative]; kept {
			continue
		}
		// entry.Type is the lstat type, as DirEntry::file_type is.
		if entry.Type().IsRegular() {
			unreferenced[filepath.Join(live, entry.Name())] = struct{}{}
		}
	}
	paths := make([]string, 0, len(unreferenced))
	for path := range unreferenced {
		paths = append(paths, path)
	}
	slices.Sort(paths)
	return BuiltGeneration{BuildDir: buildDir, Manifest: manifest, ManifestSHA256: store.MirrorManifestSHA256(manifestBytes), Unreferenced: paths}, nil
}

func cloneStringPtr(value *string) *string {
	if value == nil {
		return nil
	}
	copied := *value
	return &copied
}

func cloneManifestFile(file *checkpoint.ManifestFile) checkpoint.ManifestFile {
	copied := *file
	copied.Inode = cloneStringPtr(file.Inode)
	copied.Sha256 = cloneStringPtr(file.Sha256)
	copied.TailSha256 = cloneStringPtr(file.TailSha256)
	if file.PageSize != nil {
		size := *file.PageSize
		copied.PageSize = &size
	}
	copied.ChunkHashes = slices.Clone(file.ChunkHashes)
	copied.PageHashes = slices.Clone(file.PageHashes)
	copied.Patches = make([]checkpoint.SqlitePatch, len(file.Patches))
	for i, patch := range file.Patches {
		copied.Patches[i] = patch
		copied.Patches[i].Pages = slices.Clone(patch.Pages)
	}
	if file.Patches == nil {
		copied.Patches = nil
	}
	return copied
}

// truncateUnpublishedTail cuts a live log back to its published length.
func truncateUnpublishedTail(path string, published uint64) (err error) {
	file, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := file.Close(); err == nil && closeErr != nil {
			err = closeErr
		}
	}()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	length := uint64(info.Size())
	if length < published {
		return errors.New("published live log is truncated")
	}
	if length > published {
		if err := file.Truncate(int64(published)); err != nil {
			return err
		}
		return file.Sync()
	}
	return nil
}

// copyPublishedFile copies a published file into a new private file; it is
// what a retained file does when a hard link is not possible.
func copyPublishedFile(ctx context.Context, from string, to string, syncType core.SyncType) error {
	input, err := os.Open(from)
	if err != nil {
		return err
	}
	defer input.Close() //nolint:errcheck // read-only handle
	output, err := createPrivateOSFile(to)
	if err != nil {
		return err
	}
	defer output.Close() //nolint:errcheck // closed and checked on the success path
	if err := copyChunks(ctx, input, output, syncType); err != nil {
		return err
	}
	if err := output.Sync(); err != nil {
		return err
	}
	return output.Close()
}

// appendStaged appends the staged range to the live log and syncs it.
func appendStaged(ctx context.Context, staging string, path string, syncType core.SyncType) error {
	input, err := os.Open(staging)
	if err != nil {
		return err
	}
	defer input.Close() //nolint:errcheck // read-only handle
	output, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		return err
	}
	defer output.Close() //nolint:errcheck // closed and checked on the success path
	if err := copyChunks(ctx, input, output, syncType); err != nil {
		return err
	}
	if err := output.Sync(); err != nil {
		return err
	}
	return output.Close()
}

func writePrivateFileSynced(path string, content []byte) error {
	file, err := createPrivateOSFile(path)
	if err != nil {
		return err
	}
	defer file.Close() //nolint:errcheck // closed and checked on the success path
	if _, err := file.Write(content); err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		return err
	}
	return file.Close()
}

// materializeSqlitePages applies one SQLite page delta, returning the
// manifest file it produces.
func materializeSqlitePages(ctx context.Context, sessionDir string, buildName string, index int, item *core.SyncFile, delta core.SyncFileDeltaPages, old *checkpoint.ManifestFile, source SyncByteSource) (checkpoint.ManifestFile, error) {
	f := checkpoint.ManifestFile{Path: item.Path, SyncType: item.SyncType, Inode: cloneStringPtr(item.Inode)}
	pageSize, pageCount, changed := delta.PageSize, delta.PageCount, delta.Changed
	if item.SyncType != core.SyncTypeSqlitePages || pageSize < 512 || pageSize&(pageSize-1) != 0 || pageSize > 65536 {
		return f, errors.New("invalid SQLite page size")
	}
	reset := old != nil && (old.PageSize == nil || *old.PageSize != pageSize)
	if reset {
		pages := map[uint32]struct{}{}
		for _, page := range changed {
			pages[page] = struct{}{}
		}
		valid := len(pages) == int(pageCount) && len(changed) == len(pages)
		for page := range pages {
			if page >= pageCount {
				valid = false
			}
		}
		if !valid {
			return f, errors.New("SQLite page size changed without all pages")
		}
	}
	if old != nil && old.SyncType != core.SyncTypeSqlitePages {
		return f, errors.New("SQLite sync type changed")
	}
	if reset {
		base := filepath.Join(buildName, fmt.Sprintf("db-%d-base", index))
		out, err := createPrivateOSFile(filepath.Join(sessionDir, base))
		if err != nil {
			return f, err
		}
		defer out.Close() //nolint:errcheck // closed and checked on the success path
		hashes := make([]string, pageCount)
		for _, page := range changed {
			offset := uint64(page) * uint64(pageSize)
			if _, err := out.Seek(int64(offset), io.SeekStart); err != nil {
				return f, err
			}
			hashes[page], err = transfer(ctx, source, item.Path, item.SyncType, offset, uint64(pageSize), out)
			if err != nil {
				return f, err
			}
		}
		if err := out.Sync(); err != nil {
			return f, err
		}
		if err := out.Close(); err != nil {
			return f, err
		}
		f.Storage = base
		f.Len = uint64(pageSize) * uint64(pageCount)
		f.PageSize = &pageSize
		f.PageHashes = hashes
		return f, nil
	}
	var base string
	var patches []checkpoint.SqlitePatch
	if old != nil {
		var err error
		base, patches, err = retainSqliteFiles(ctx, sessionDir, buildName, index, old)
		if err != nil {
			return f, err
		}
	} else {
		base = filepath.Join(buildName, fmt.Sprintf("db-%d-base", index))
		empty, err := createPrivateOSFile(filepath.Join(sessionDir, base))
		if err != nil {
			return f, err
		}
		syncErr := empty.Sync()
		closeErr := empty.Close()
		if syncErr != nil {
			return f, syncErr
		}
		if closeErr != nil {
			return f, closeErr
		}
	}
	var hashes []string
	if old != nil {
		hashes = slices.Clone(old.PageHashes)
	}
	if uint32(len(hashes)) > pageCount {
		hashes = hashes[:pageCount]
	}
	for uint32(len(hashes)) < pageCount {
		hashes = append(hashes, "")
	}
	storage := filepath.Join(buildName, fmt.Sprintf("db-%d-patch-%d", index, len(patches)))
	if err := func() error {
		out, err := createPrivateOSFile(filepath.Join(sessionDir, storage))
		if err != nil {
			return err
		}
		defer out.Close() //nolint:errcheck // closed and checked on the success path
		// serde_json writes the keys of this object in sorted order.
		var header bytes.Buffer
		header.WriteString(`{"page_count":`)
		header.WriteString(strconv.FormatUint(uint64(pageCount), 10))
		header.WriteString(`,"pages":[`)
		for i, page := range changed {
			if i > 0 {
				header.WriteByte(',')
			}
			header.WriteString(strconv.FormatUint(uint64(page), 10))
		}
		header.WriteString("]}\n")
		if _, err := out.Write(header.Bytes()); err != nil {
			return err
		}
		pages := map[uint32]struct{}{}
		for _, page := range changed {
			_, duplicate := pages[page]
			if page >= pageCount || duplicate {
				return errors.New("invalid changed page")
			}
			pages[page] = struct{}{}
			offset := uint64(page) * uint64(pageSize)
			hashes[page], err = transfer(ctx, source, item.Path, item.SyncType, offset, uint64(pageSize), out)
			if err != nil {
				return err
			}
		}
		if slices.Contains(hashes, "") {
			return errors.New("missing appended SQLite page")
		}
		if err := out.Sync(); err != nil {
			return err
		}
		if err := out.Close(); err != nil {
			return err
		}
		patches = append(patches, checkpoint.SqlitePatch{
			Storage:    storage,
			Pages:      slices.Clone(changed),
			PageCount:  pageCount,
			DataOffset: uint64(header.Len()),
		})
		return nil
	}(); err != nil {
		return f, err
	}
	f.Storage = base
	f.Patches = patches
	f.Len = uint64(pageSize) * uint64(pageCount)
	f.PageSize = &pageSize
	f.PageHashes = hashes
	// Once patches exceed the base, compaction bounds storage and
	// restore-read amplification relative to the database itself.
	baseInfo, err := os.Stat(filepath.Join(sessionDir, f.Storage))
	if err != nil {
		return f, err
	}
	var patchSize uint64
	for _, patch := range f.Patches {
		patchSize += patch.DataOffset + uint64(len(patch.Pages))*uint64(pageSize)
	}
	if patchSize > uint64(baseInfo.Size()) {
		compact := filepath.Join(buildName, fmt.Sprintf("db-%d-compact", index))
		if err := func() error {
			input, err := openPublishedFile(ctx, sessionDir, &f)
			if err != nil {
				return err
			}
			defer input.Close()
			output, err := createPrivateOSFile(filepath.Join(sessionDir, compact))
			if err != nil {
				return err
			}
			defer output.Close() //nolint:errcheck // closed and checked on the success path
			if err := copyChunks(ctx, input, output, item.SyncType); err != nil {
				return err
			}
			if err := output.Sync(); err != nil {
				return err
			}
			return output.Close()
		}(); err != nil {
			return f, err
		}
		if err := os.Remove(filepath.Join(sessionDir, f.Storage)); err != nil {
			return f, err
		}
		for _, patch := range f.Patches {
			if err := os.Remove(filepath.Join(sessionDir, patch.Storage)); err != nil {
				return f, err
			}
		}
		f.Storage = compact
		f.Patches = nil
	}
	return f, nil
}

// PriorGit records the oldest Git capture in a complete set. Legacy captures have no timestamp.
type PriorGit struct{ Oldest time.Time }

// InheritableGit requires every repository and every copied Git file to carry forward.
func InheritableGit(published *checkpoint.Manifest, repos []core.SyncRepository, cutoff *time.Time) (*PriorGit, error) {
	if len(published.RetainedCheckouts) != 0 {
		return nil, errors.New("previous capture depends on retained checkouts")
	}
	prior := &PriorGit{}
	inherited := make(map[*checkpoint.ManifestFile]bool)
	for i, repo := range repos {
		capture, err := priorGitCapture(published, repo.ID, repo.Primary, cutoff)
		if err != nil {
			return nil, err
		}
		if capture == nil {
			return nil, fmt.Errorf("no eligible Git capture for %s", repo.ID)
		}
		for _, file := range capture.files {
			inherited[file] = true
		}
		if i == 0 || capture.when.Before(prior.Oldest) {
			prior.Oldest = capture.when
		}
	}
	for i, file := range published.Files {
		if strings.HasPrefix(file.Path, "git/") && !inherited[&published.Files[i]] {
			return nil, fmt.Errorf("cannot inherit previous Git file %s", file.Path)
		}
	}
	return prior, nil
}

type gitPart struct {
	ordinal  uint64
	captured *string
	when     time.Time
	files    []*checkpoint.ManifestFile
	legacy   bool
}

// priorGitCapture selects the same files and cutoff for planning and publication.
func priorGitCapture(published *checkpoint.Manifest, id string, primary bool, cutoff *time.Time) (*gitPart, error) {
	ordinal, ok := published.GitOrdinals[id]
	if !ok {
		if !primary || published.GitOrdinal == nil {
			return nil, nil
		}
		ordinal = *published.GitOrdinal
	}
	part := &gitPart{ordinal: ordinal}
	if published.GitCaptureTimes != nil {
		if captured, ok := (*published.GitCaptureTimes)[id]; ok {
			parsed, valid := core.ParseChronoRFC3339(captured)
			if !valid {
				return nil, errors.New("invalid Git capture time")
			}
			part.when = parsed
			part.captured = &captured
		}
	}
	if cutoff != nil && (part.captured == nil || part.when.Before(*cutoff)) {
		return nil, nil
	}
	prefix := "git/" + id + "/"
	part.legacy = primary && !slices.ContainsFunc(published.Files, func(f checkpoint.ManifestFile) bool { return strings.HasPrefix(f.Path, prefix) })
	var metadata, checkout bool
	for i := range published.Files {
		file := &published.Files[i]
		repo, name, ok := checkpoint.GitPart(file.Path, "")
		if !ok || (part.legacy && repo != "") || (!part.legacy && repo != id) {
			continue
		}
		metadata = metadata || name == "metadata.json"
		checkout = checkout || name == "checkout.json"
		part.files = append(part.files, file)
	}
	if !metadata || !checkout {
		return nil, fmt.Errorf("previous Git capture is incomplete for %s", id)
	}
	return part, nil
}
