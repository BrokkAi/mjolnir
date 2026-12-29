// Port of mj-checkpoint/src/mirror.rs.

// Persisted session mirror format and bounded logical-file reader.

package checkpoint

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Manifest is the persisted manifest of one published mirror generation.
type Manifest struct {
	Files []ManifestFile `json:"files"`
	// RepositoriesCovered: older manifests covered only the primary
	// repository.
	RepositoriesCovered []string        `json:"repositories_covered" serde:"default"`
	PrimaryRepository   *string         `json:"primary_repository" serde:"default"`
	WorkerFieldsOrdinal uint64          `json:"worker_fields_ordinal"`
	Trigger             string          `json:"trigger"`
	Git                 core.GitCapture `json:"git"`
	GitOrdinal          *uint64         `json:"git_ordinal"`
	// GitOrdinals is the relay ordinal of each repository's Git capture, by
	// repository ID.
	GitOrdinals map[string]uint64 `json:"git_ordinals" serde:"default"`
	// RetainedCheckouts is written only when it has an entry.
	RetainedCheckouts map[string]string `json:"retained_checkouts,omitempty" serde:"default"`
	// GitCaptureTimes: capture times remain unchanged when Git parts are
	// inherited. nil denotes a legacy manifest.
	GitCaptureTimes *map[string]string `json:"git_capture_times" serde:"default"`
	// HistoryOnly: this generation contains only native session history, with
	// no Git capture.
	HistoryOnly bool     `json:"history_only" serde:"default"`
	GitNotices  []string `json:"git_notices"`
}

// MarshalJSON writes empty lists as [], as serde does.
func (m Manifest) MarshalJSON() ([]byte, error) {
	type plain Manifest
	value := plain(m)
	if value.Files == nil {
		value.Files = []ManifestFile{}
	}
	if value.RepositoriesCovered == nil {
		value.RepositoriesCovered = []string{}
	}
	if value.GitOrdinals == nil {
		value.GitOrdinals = map[string]uint64{}
	}
	if value.GitCaptureTimes != nil && *value.GitCaptureTimes == nil {
		empty := map[string]string{}
		value.GitCaptureTimes = &empty
	}
	if value.GitNotices == nil {
		value.GitNotices = []string{}
	}
	return checkpointMarshal(value)
}

// UnmarshalJSON decodes as serde's derive does: every field but
// repositories_covered, primary_repository, git_ordinals, retained_checkouts,
// git_capture_times and history_only (which default) and git_ordinal (an
// Option) is required, and git goes through its variant decoder.
func (m *Manifest) UnmarshalJSON(data []byte) error {
	var decoded struct {
		Files               []ManifestFile     `json:"files"`
		RepositoriesCovered []string           `json:"repositories_covered" serde:"default"`
		PrimaryRepository   *string            `json:"primary_repository" serde:"default"`
		WorkerFieldsOrdinal uint64             `json:"worker_fields_ordinal"`
		Trigger             string             `json:"trigger"`
		Git                 json.RawMessage    `json:"git"`
		GitOrdinal          *uint64            `json:"git_ordinal"`
		GitOrdinals         map[string]uint64  `json:"git_ordinals" serde:"default"`
		RetainedCheckouts   map[string]string  `json:"retained_checkouts" serde:"default"`
		GitCaptureTimes     *map[string]string `json:"git_capture_times" serde:"default"`
		HistoryOnly         bool               `json:"history_only" serde:"default"`
		GitNotices          []string           `json:"git_notices"`
	}
	if err := core.SerdeDecodeStruct(data, &decoded, false); err != nil {
		return err
	}
	git, err := core.UnmarshalGitCaptureJSON(decoded.Git)
	if err != nil {
		return err
	}
	*m = Manifest{
		Files:               decoded.Files,
		RepositoriesCovered: decoded.RepositoriesCovered,
		PrimaryRepository:   decoded.PrimaryRepository,
		WorkerFieldsOrdinal: decoded.WorkerFieldsOrdinal,
		Trigger:             decoded.Trigger,
		Git:                 git,
		GitOrdinal:          decoded.GitOrdinal,
		GitOrdinals:         decoded.GitOrdinals,
		RetainedCheckouts:   decoded.RetainedCheckouts,
		GitCaptureTimes:     decoded.GitCaptureTimes,
		HistoryOnly:         decoded.HistoryOnly,
		GitNotices:          decoded.GitNotices,
	}
	return nil
}

// ManifestFile is one logical file of a mirror generation and where its
// bytes are stored.
type ManifestFile struct {
	Path     string        `json:"path"`
	SyncType core.SyncType `json:"sync_type"`
	Inode    *string       `json:"inode"`
	// Storage is relative to the session mirror directory.
	Storage string `json:"storage"`
	Len     uint64 `json:"len"`
	// Sha256 is the whole-file hash for immutable files; append logs use
	// ChunkHashes.
	Sha256      *string       `json:"sha256"`
	ChunkHashes []string      `json:"chunk_hashes"`
	TailSha256  *string       `json:"tail_sha256"`
	PageSize    *uint32       `json:"page_size"`
	PageHashes  []string      `json:"page_hashes"`
	Patches     []SqlitePatch `json:"patches"`
}

// MarshalJSON writes empty lists as [], as serde does.
func (f ManifestFile) MarshalJSON() ([]byte, error) {
	type plain ManifestFile
	value := plain(f)
	if value.ChunkHashes == nil {
		value.ChunkHashes = []string{}
	}
	if value.PageHashes == nil {
		value.PageHashes = []string{}
	}
	if value.Patches == nil {
		value.Patches = []SqlitePatch{}
	}
	return checkpointMarshal(value)
}

// UnmarshalJSON requires the fields serde requires: all but inode, sha256,
// tail_sha256 and page_size, which are Options.
func (f *ManifestFile) UnmarshalJSON(data []byte) error {
	type plain ManifestFile
	var decoded plain
	if err := core.SerdeDecodeStruct(data, &decoded, false); err != nil {
		return err
	}
	*f = ManifestFile(decoded)
	return nil
}

// SqlitePatch is an immutable layer of changed pages over a SQLite base.
type SqlitePatch struct {
	Storage    string   `json:"storage"`
	Pages      []uint32 `json:"pages"`
	PageCount  uint32   `json:"page_count"`
	DataOffset uint64   `json:"data_offset"`
}

// MarshalJSON writes an empty page list as [], as serde does.
func (p SqlitePatch) MarshalJSON() ([]byte, error) {
	type plain SqlitePatch
	value := plain(p)
	if value.Pages == nil {
		value.Pages = []uint32{}
	}
	return checkpointMarshal(value)
}

// UnmarshalJSON requires every field, as serde does.
func (p *SqlitePatch) UnmarshalJSON(data []byte) error {
	type plain SqlitePatch
	var decoded plain
	if err := core.SerdeDecodeStruct(data, &decoded, false); err != nil {
		return err
	}
	*p = SqlitePatch(decoded)
	return nil
}

// KnownFiles is what the daemon mirror holds of each file of the published
// generation, for the next PrepareSync.
func KnownFiles(published *Manifest) []core.KnownFile {
	known := []core.KnownFile{}
	if published == nil {
		return known
	}
	for _, f := range published.Files {
		var state core.KnownFileState
		switch f.SyncType {
		case core.SyncTypeAppendLog, core.SyncTypeCompressedAppendLog:
			if f.TailSha256 == nil {
				panic("append log has a tail hash")
			}
			state = core.KnownFileStateAppend{Len: f.Len, TailSha256: *f.TailSha256}
		case core.SyncTypeWholeFile:
			if f.Sha256 == nil {
				panic("whole file has a hash")
			}
			state = core.KnownFileStateWhole{Sha256: *f.Sha256}
		case core.SyncTypeSqlitePages:
			if f.PageSize == nil {
				panic("SQLite manifest has a page size")
			}
			state = core.KnownFileStatePages{PageSize: *f.PageSize, PageHashes: append([]string{}, f.PageHashes...)}
		default:
			panic(fmt.Sprintf("unknown sync type %q", f.SyncType))
		}
		var inode *string
		if f.Inode != nil {
			copied := *f.Inode
			inode = &copied
		}
		known = append(known, core.KnownFile{Path: f.Path, SyncType: f.SyncType, Inode: inode, State: state})
	}
	return known
}

// OpenPublishedFile opens the logical file, limited to the length recorded
// by the manifest. The caller closes it.
func OpenPublishedFile(sessionDir string, file *ManifestFile) (io.ReadCloser, error) {
	if _, err := core.ArchivePathText(file.Storage); err != nil {
		return nil, err
	}
	for _, patch := range file.Patches {
		if _, err := core.ArchivePathText(patch.Storage); err != nil {
			return nil, err
		}
	}
	if file.SyncType != core.SyncTypeSqlitePages {
		opened, err := os.Open(filepath.Join(sessionDir, file.Storage))
		if err != nil {
			return nil, err
		}
		return &limitedFile{file: opened, remaining: file.Len}, nil
	}
	if file.PageSize == nil {
		return nil, errors.New("SQLite page size missing")
	}
	size := uint64(*file.PageSize)
	if size == 0 {
		return nil, errors.New("SQLite page size is zero")
	}
	sources := []string{filepath.Join(sessionDir, file.Storage)}
	info, err := os.Stat(sources[0])
	if err != nil {
		return nil, err
	}
	basePages := uint64(info.Size()) / size
	pages := make([]pageSource, basePages)
	for n := range pages {
		pages[n] = pageSource{present: true, source: 0, offset: uint64(n) * size}
	}
	for _, patch := range file.Patches {
		sources = append(sources, filepath.Join(sessionDir, patch.Storage))
		pages = resizePages(pages, int(patch.PageCount))
		for offset, page := range patch.Pages {
			if uint64(page) >= uint64(len(pages)) {
				return nil, errors.New("SQLite patch page out of bounds")
			}
			pages[page] = pageSource{present: true, source: len(sources) - 1, offset: patch.DataOffset + uint64(offset)*size}
		}
	}
	complete := uint64(len(pages))*size == file.Len
	for _, page := range pages {
		complete = complete && page.present
	}
	if !complete {
		return nil, errors.New("incomplete SQLite page layers")
	}
	return &pageReader{sources: sources, pages: pages, pageSize: size}, nil
}

// ValidatePublishedFiles verifies the logical bytes and paths a published
// generation records: each path is a valid, unique archive path, each file
// reads to its recorded length, and its chunk, page or whole-file hashes match
// what it holds.
func ValidatePublishedFiles(sessionDir string, manifest *Manifest) error {
	return validatePublishedFiles(context.Background(), sessionDir, manifest)
}

func validatePublishedFiles(ctx context.Context, sessionDir string, manifest *Manifest) error {
	paths := map[string]struct{}{}
	for index := range manifest.Files {
		if err := validatePublishedFile(ctx, sessionDir, &manifest.Files[index], paths); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func validatePublishedFile(ctx context.Context, sessionDir string, file *ManifestFile, paths map[string]struct{}) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, err := core.ArchivePathText(file.Path); err != nil {
		return err
	}
	if _, duplicate := paths[file.Path]; duplicate {
		return fmt.Errorf("duplicate mirror path '%s'", file.Path)
	}
	paths[file.Path] = struct{}{}
	reader, err := OpenPublishedFile(sessionDir, file)
	if err != nil {
		return err
	}
	defer reader.Close()
	checked := contextReader{ctx, reader}
	var unit uint64
	switch file.SyncType {
	case core.SyncTypeAppendLog, core.SyncTypeCompressedAppendLog:
		unit = 1024 * 1024
	case core.SyncTypeSqlitePages:
		if file.PageSize == nil {
			return errors.New("SQLite page size missing")
		}
		unit = uint64(*file.PageSize)
	case core.SyncTypeWholeFile:
		unit = 64 * 1024
	}
	if unit == 0 || unit > 1024*1024 {
		return errors.New("invalid mirror hash unit")
	}
	buffer := make([]byte, unit)
	remaining := file.Len
	whole := sha256.New()
	index := 0
	for remaining > 0 {
		count := min(remaining, unit)
		if err := readExact(checked, buffer[:count]); err != nil {
			return err
		}
		whole.Write(buffer[:count])
		if file.SyncType != core.SyncTypeWholeFile {
			var expected []string
			if file.SyncType == core.SyncTypeSqlitePages {
				expected = file.PageHashes
			} else {
				expected = file.ChunkHashes
			}
			sum := sha256.Sum256(buffer[:count])
			if index >= len(expected) || expected[index] != core.LowerHex(sum[:]) {
				return fmt.Errorf("mirror hash mismatch for '%s'", file.Path)
			}
		}
		remaining -= count
		index++
	}
	switch file.SyncType {
	case core.SyncTypeWholeFile:
		if file.Sha256 == nil || *file.Sha256 != core.LowerHex(whole.Sum(nil)) {
			return fmt.Errorf("mirror hash mismatch for '%s'", file.Path)
		}
	case core.SyncTypeAppendLog, core.SyncTypeCompressedAppendLog:
		if index != len(file.ChunkHashes) {
			return errors.New("invalid mirror chunk count")
		}
	case core.SyncTypeSqlitePages:
		if index != len(file.PageHashes) {
			return errors.New("invalid mirror page count")
		}
	}
	return nil
}

// resizePages is Vec::resize(count, None): it truncates, or extends with
// absent pages.
func resizePages(pages []pageSource, count int) []pageSource {
	if count <= len(pages) {
		return pages[:count]
	}
	return append(pages, make([]pageSource, count-len(pages))...)
}

// limitedFile is a file read to at most remaining bytes (Rust's
// `File::take`).
type limitedFile struct {
	file      *os.File
	remaining uint64
}

func (f *limitedFile) Read(buffer []byte) (int, error) {
	if f.remaining == 0 {
		return 0, io.EOF
	}
	if uint64(len(buffer)) > f.remaining {
		buffer = buffer[:f.remaining]
	}
	count, err := f.file.Read(buffer)
	f.remaining -= uint64(count)
	return count, err
}

func (f *limitedFile) Close() error { return f.file.Close() }

// pageSource is where one logical page is stored: a source file and the
// offset of the page in it.
type pageSource struct {
	present bool
	source  int
	offset  uint64
}

// pageReader reads a SQLite database logically, a page at a time from the
// base file or the newest patch that holds it.
type pageReader struct {
	sources  []string
	pages    []pageSource
	pageSize uint64
	position uint64
	current  *os.File
	// currentSource is the index of the source current holds.
	currentSource int
}

func (r *pageReader) Read(buffer []byte) (int, error) {
	total := uint64(len(r.pages)) * r.pageSize
	if len(buffer) == 0 {
		return 0, nil
	}
	if r.position == total {
		// Rust's Ok(0) is end of file.
		return 0, io.EOF
	}
	written := 0
	for written < len(buffer) && r.position < total {
		index := r.position / r.pageSize
		within := r.position % r.pageSize
		page := r.pages[index]
		if !page.present {
			panic("validated SQLite page map")
		}
		if r.current == nil || r.currentSource != page.source {
			if r.current != nil {
				r.current.Close() //nolint:errcheck // read-only handle
				r.current = nil
			}
			opened, err := os.Open(r.sources[page.source])
			if err != nil {
				return 0, err
			}
			r.current, r.currentSource = opened, page.source
		}
		if _, err := r.current.Seek(int64(page.offset+within), io.SeekStart); err != nil {
			return 0, err
		}
		count := min(uint64(len(buffer)-written), r.pageSize-within)
		if err := readExact(r.current, buffer[written:written+int(count)]); err != nil {
			return 0, err
		}
		r.position += count
		written += int(count)
	}
	return written, nil
}

func (r *pageReader) Close() error {
	if r.current == nil {
		return nil
	}
	err := r.current.Close()
	r.current = nil
	return err
}

// TransientArchive is an archive and its staging files, removed when the
// restore finishes: Close is Rust's drop.
type TransientArchive struct {
	Path     string
	Sha256   string
	Manifest core.ArchiveManifest
	// directory holds the archive and every file staged for it.
	directory string
}

// Close removes the archive and its staging.
func (a *TransientArchive) Close() error {
	return os.RemoveAll(a.directory)
}

// VerifiedPublishedMirror is a published generation whose files were
// verified under its owner's sync slot.
type VerifiedPublishedMirror struct {
	directory string
	manifest  Manifest
}

// VerifyPublishedMirror verifies the files of the generation in directory.
func VerifyPublishedMirror(ctx context.Context, directory string, manifest Manifest) (*VerifiedPublishedMirror, error) {
	if err := validatePublishedFiles(ctx, directory, &manifest); err != nil {
		return nil, err
	}
	return &VerifiedPublishedMirror{directory: directory, manifest: manifest}, nil
}

// Clone is Rust's `Clone` of the verified generation: the copy's manifest
// can be narrowed without disturbing the original.
func (v *VerifiedPublishedMirror) Clone() *VerifiedPublishedMirror {
	manifest := v.manifest
	manifest.Files = slices.Clone(v.manifest.Files)
	manifest.RepositoriesCovered = slices.Clone(v.manifest.RepositoriesCovered)
	manifest.GitOrdinals = maps.Clone(v.manifest.GitOrdinals)
	manifest.RetainedCheckouts = maps.Clone(v.manifest.RetainedCheckouts)
	if v.manifest.GitCaptureTimes != nil {
		times := maps.Clone(*v.manifest.GitCaptureTimes)
		manifest.GitCaptureTimes = &times
	}
	manifest.GitNotices = slices.Clone(v.manifest.GitNotices)
	return &VerifiedPublishedMirror{directory: v.directory, manifest: manifest}
}

// RetainFiles keeps the files for which keep is true.
func (v *VerifiedPublishedMirror) RetainFiles(keep func(*ManifestFile) bool) {
	retained := v.manifest.Files[:0]
	for index := range v.manifest.Files {
		if keep(&v.manifest.Files[index]) {
			retained = append(retained, v.manifest.Files[index])
		}
	}
	v.manifest.Files = retained
}

// RetainRepositories keeps the Git files, coverage and capture records of the
// repositories for which keep is true; primary names the repository the
// primary-only layout belongs to.
func (v *VerifiedPublishedMirror) RetainRepositories(primary string, keep func(string) bool) {
	v.RetainFiles(func(file *ManifestFile) bool {
		if strings.HasPrefix(file.Path, "git/") {
			id, _, ok := GitPart(file.Path, primary)
			return ok && keep(id)
		}
		return true
	})
	v.manifest.RepositoriesCovered = slices.DeleteFunc(v.manifest.RepositoriesCovered, func(id string) bool { return !keep(id) })
	owner := func(id string) string {
		if id == "" {
			return primary
		}
		return id
	}
	maps.DeleteFunc(v.manifest.RetainedCheckouts, func(id string, _ string) bool { return !keep(owner(id)) })
	maps.DeleteFunc(v.manifest.GitOrdinals, func(id string, _ uint64) bool { return !keep(owner(id)) })
	if v.manifest.GitCaptureTimes != nil {
		maps.DeleteFunc(*v.manifest.GitCaptureTimes, func(id string, _ string) bool { return !keep(owner(id)) })
	}
}

// Manifest is the verified generation's manifest.
func (v *VerifiedPublishedMirror) Manifest() *Manifest {
	return &v.manifest
}

// RepositoryIDMapping renames the mirror's source repository to its
// destination ID in a synthesized archive (Rust's
// `Option<(&str, &str)>`).
type RepositoryIDMapping struct {
	Source      string
	Destination string
}

// SynthesizeVerifiedMirrorArchive synthesizes from files already verified
// while the publication slot is held.
func SynthesizeVerifiedMirrorArchive(
	ctx context.Context,
	verified *VerifiedPublishedMirror,
	canonical core.CanonicalSessionSnapshot,
	session core.SessionManifest,
	target core.TargetManifest,
	bundle core.BundleManifest,
	repositoryTemplates []core.RepositoryMetadata,
	repositoryIDMapping *RepositoryIDMapping,
	outDir string,
	supplemental ...core.NativeArtifact,
) (*TransientArchive, error) {
	return synthesizeMirrorArchiveInner(ctx, verified.directory, &verified.manifest, canonical, session, target, bundle,
		repositoryTemplates, repositoryIDMapping, outDir, supplemental...)
}

// SynthesizeMirrorArchive synthesizes the existing archive format
// from a published generation: the native files (append logs trimmed to whole
// records or frames), and, for each repository template, the Git capture the
// mirror holds for the repository of that ID. The primary repository's files
// are git/metadata.json, git/checkout.json and git/pack; another's are
// git/<id>/... The caller closes the result.
func SynthesizeMirrorArchive(
	sessionMirrorDir string,
	manifest *Manifest,
	canonical core.CanonicalSessionSnapshot,
	session core.SessionManifest,
	target core.TargetManifest,
	bundle core.BundleManifest,
	repositoryTemplates []core.RepositoryMetadata,
	repositoryIDMapping *RepositoryIDMapping,
	outDir string,
) (*TransientArchive, error) {
	if err := ValidatePublishedFiles(sessionMirrorDir, manifest); err != nil {
		return nil, err
	}
	return synthesizeMirrorArchiveInner(context.Background(), sessionMirrorDir, manifest, canonical, session, target, bundle,
		repositoryTemplates, repositoryIDMapping, outDir)
}

func synthesizeMirrorArchiveInner(
	ctx context.Context,
	sessionMirrorDir string,
	manifest *Manifest,
	canonical core.CanonicalSessionSnapshot,
	session core.SessionManifest,
	target core.TargetManifest,
	bundle core.BundleManifest,
	repositoryTemplates []core.RepositoryMetadata,
	repositoryIDMapping *RepositoryIDMapping,
	outDir string,
	supplemental ...core.NativeArtifact,
) (*TransientArchive, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(outDir, 0o777); err != nil {
		return nil, err
	}
	directory, err := os.MkdirTemp(outDir, "mirror-")
	if err != nil {
		return nil, err
	}
	succeeded := false
	defer func() {
		if !succeeded {
			core.RemoveAllLeftover(directory, core.LeftoverScratch)
		}
	}()
	native := supplemental
	type gitFiles struct{ metadata, checkout, pack *string }
	git := map[string]*gitFiles{}
	for index := range manifest.Files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		file := &manifest.Files[index]
		isNative := strings.HasPrefix(file.Path, core.LiveSyncNativePrefix)
		sourcePrimary := bundle.PrimaryRepository
		if manifest.PrimaryRepository != nil {
			sourcePrimary = *manifest.PrimaryRepository
		} else if repositoryIDMapping != nil {
			sourcePrimary = repositoryIDMapping.Source
		}
		repositoryID, name, isGit := GitPart(file.Path, sourcePrimary)
		if !isNative && !isGit {
			continue
		}
		path := filepath.Join(directory, fmt.Sprintf("payload-%d", index))
		if err := copyPublishedFile(ctx, sessionMirrorDir, file, path); err != nil {
			return nil, err
		}
		if isNative {
			switch file.SyncType {
			case core.SyncTypeAppendLog:
				if err := TrimAppendLog(path); err != nil {
					return nil, err
				}
			case core.SyncTypeCompressedAppendLog:
				if err := TrimCompressedAppendLog(path); err != nil {
					return nil, err
				}
			case core.SyncTypeSqlitePages, core.SyncTypeWholeFile:
			}
			native = append(native, core.NativeArtifact{
				RelativePath: strings.TrimPrefix(file.Path, core.LiveSyncNativePrefix),
				Data:         core.NativeArtifactDataFile(path),
				Mode:         0o600,
			})
			continue
		}
		files := git[repositoryID]
		if files == nil {
			files = &gitFiles{}
			git[repositoryID] = files
		}
		var slot **string
		switch name {
		case "metadata.json":
			slot = &files.metadata
		case "checkout.json":
			slot = &files.checkout
		default:
			slot = &files.pack
		}
		duplicate := *slot != nil
		*slot = &path
		if duplicate {
			return nil, fmt.Errorf("duplicate mirror Git file %s", file.Path)
		}
	}
	repositories := []RepositorySnapshotOf[stagedPayload]{}
	for _, template := range repositoryTemplates {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		metadata := template
		if metadata.ReviewRefsMetadataOnly {
			if repositoryIDMapping != nil && metadata.ID == repositoryIDMapping.Source {
				metadata.ID = repositoryIDMapping.Destination
			}
			repositories = append(repositories, RepositorySnapshotOf[stagedPayload]{Metadata: metadata})
			continue
		}
		if metadata.PlainDirectory {
			snapshot, err := collectPlainDirectorySnapshotWith[stagedPayload](&GitCollectionSpec{
				ID:                  metadata.ID,
				RelativeDestination: metadata.RelativeDestination,
				History:             GitHistoryModeNoBundle{},
				OriginOverride:      nil,
			})
			if err != nil {
				return nil, err
			}
			repositories = append(repositories, snapshot)
			continue
		}
		files, found := git[metadata.ID]
		if !found {
			return nil, errors.New("mirror repository Git data missing")
		}
		delete(git, metadata.ID)
		if files.checkout == nil {
			return nil, errors.New("mirror Git checkout metadata missing")
		}
		data, err := readStagedMetadata(ctx, *files.checkout)
		if err != nil {
			return nil, err
		}
		var checkout struct {
			CheckoutSubdirectory *string `json:"checkout_subdirectory"`
		}
		if err := core.SerdeDecodeStruct(data, &checkout, false); err != nil {
			return nil, err
		}
		if repositoryIDMapping != nil && metadata.ID == repositoryIDMapping.Source {
			metadata.ID = repositoryIDMapping.Destination
		}
		metadata.CheckoutSubdirectory = checkout.CheckoutSubdirectory
		if files.metadata == nil {
			return nil, errors.New("mirror Git metadata missing")
		}
		data, err = readStagedMetadata(ctx, *files.metadata)
		if err != nil {
			return nil, err
		}
		var workspace core.WorkspaceSnapshotMetadata
		if err := json.Unmarshal(data, &workspace); err != nil {
			return nil, err
		}
		metadata.Origin = ""
		if workspace.OriginURL != nil {
			metadata.Origin = *workspace.OriginURL
		}
		metadata.HeadCommit = workspace.Head.Commit
		metadata.Branch = workspace.Head.BranchName()
		metadata.OriginDelta = &workspace
		repositories = append(repositories, RepositorySnapshotOf[stagedPayload]{
			Metadata:        metadata,
			OriginDeltaPack: files.pack,
		})
	}
	if len(git) != 0 {
		return nil, errors.New("mirror has Git data without a repository")
	}
	path := filepath.Join(directory, "archive.hel.zip")
	digest, archiveManifest, err := writeArchiveHashedRepositoryPayloads(ctx, path, &session, &target, &bundle, &canonical, native, repositories)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	succeeded = true
	return &TransientArchive{Path: path, Sha256: digest, Manifest: archiveManifest, directory: directory}, nil
}

func readStagedMetadata(ctx context.Context, path string) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close() //nolint:errcheck // read-only handle
	return io.ReadAll(contextReader{ctx, file})
}

// GitPart identifies a Git part of a mirror: the repository and file a path
// names, when it is one of a repository's three Git files. git/<name> is the
// primary repository's (the previously supported primary-only layout),
// git/<id>/<name> another's.
func GitPart(path string, primary string) (repositoryID string, name string, ok bool) {
	rest, found := strings.CutPrefix(path, "git/")
	if !found {
		return "", "", false
	}
	parts := strings.Split(rest, "/")
	isName := func(part string) bool { return part == "metadata.json" || part == "checkout.json" || part == "pack" }
	switch {
	case len(parts) == 1 && isName(parts[0]):
		return primary, parts[0], true
	case len(parts) == 2 && isName(parts[1]):
		return parts[0], parts[1], true
	}
	return "", "", false
}

// copyPublishedFile writes a published file's logical bytes to destination,
// which must come out exactly the recorded length.
func copyPublishedFile(ctx context.Context, sessionMirrorDir string, file *ManifestFile, destination string) error {
	output, err := os.Create(destination)
	if err != nil {
		return err
	}
	reader, err := OpenPublishedFile(sessionMirrorDir, file)
	if err != nil {
		output.Close() //nolint:errcheck // already failing; the earlier error is reported
		return err
	}
	copied, err := io.Copy(output, contextReader{ctx, reader})
	reader.Close()
	if err != nil {
		output.Close() //nolint:errcheck // already failing; the earlier error is reported
		return err
	}
	if uint64(copied) != file.Len {
		output.Close() //nolint:errcheck // already failing; the earlier error is reported
		return fmt.Errorf("mirror file '%s' is truncated", file.Path)
	}
	return output.Close()
}
