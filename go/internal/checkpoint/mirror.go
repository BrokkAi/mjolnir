// Port of mj-checkpoint/src/mirror.rs.

// Persisted session mirror format and bounded logical-file reader.

package checkpoint

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Manifest is the persisted manifest of one published mirror generation.
type Manifest struct {
	Files               []ManifestFile  `json:"files"`
	WorkerFieldsOrdinal uint64          `json:"worker_fields_ordinal"`
	Trigger             string          `json:"trigger"`
	Git                 core.GitCapture `json:"git"`
	GitOrdinal          *uint64         `json:"git_ordinal"`
	GitNotices          []string        `json:"git_notices"`
}

// MarshalJSON writes empty lists as [], as serde does.
func (m Manifest) MarshalJSON() ([]byte, error) {
	type plain Manifest
	value := plain(m)
	if value.Files == nil {
		value.Files = []ManifestFile{}
	}
	if value.GitNotices == nil {
		value.GitNotices = []string{}
	}
	return checkpointMarshal(value)
}

// UnmarshalJSON decodes as serde's derive does: every field but git_ordinal
// (an Option) is required, and git goes through its variant decoder.
func (m *Manifest) UnmarshalJSON(data []byte) error {
	var decoded struct {
		Files               []ManifestFile  `json:"files"`
		WorkerFieldsOrdinal uint64          `json:"worker_fields_ordinal"`
		Trigger             string          `json:"trigger"`
		Git                 json.RawMessage `json:"git"`
		GitOrdinal          *uint64         `json:"git_ordinal"`
		GitNotices          []string        `json:"git_notices"`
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
		WorkerFieldsOrdinal: decoded.WorkerFieldsOrdinal,
		Trigger:             decoded.Trigger,
		Git:                 git,
		GitOrdinal:          decoded.GitOrdinal,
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
				r.current.Close()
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
		if _, err := io.ReadFull(r.current, buffer[written:written+int(count)]); err != nil {
			if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
				err = errors.New("failed to fill whole buffer")
			}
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
