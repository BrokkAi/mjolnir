// Port of mj-checkpoint/src/live_sync.rs.

// Generic live-sync file deltas. The selector owns harness-specific policy.

package checkpoint

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"

	"github.com/klauspost/compress/zstd"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// AppendRewriteWindow is the rewrite-detection window, not a limit.
// Replacement changes the inode and truncation reduces the size. An in-place
// rewrite earlier than this window at the same inode and size is missed; no
// observed harness does that (Prototype B).
const AppendRewriteWindow uint64 = 64 * 1024

// PreparedFile is one file ready to sync.
type PreparedFile struct {
	File core.SyncFile
	// ReadPath is the source of bytes for range reads; SQLite pages retain
	// logical offsets.
	ReadPath string
}

// PrepareSqliteDirect captures SQLite pages from one read transaction,
// including committed WAL pages, by reading the database's sqlite_dbpage
// table, and stages only the pages whose hashes differ from the known ones.
func PrepareSqliteDirect(path string, source string, staged string, known *core.KnownFile) (PreparedFile, error) {
	return PrepareSqliteDirectContext(context.Background(), path, source, staged, known, func() {})
}

// PrepareSqliteDirectContext reports page-scan work and cancels between pages.
func PrepareSqliteDirectContext(ctx context.Context, path, source, staged string, known *core.KnownFile, progress func()) (PreparedFile, error) {
	return prepareSqliteDirectObserved(ctx, path, source, staged, known, func() {}, progress)
}

// prepareSqliteDirectWithSnapshot runs snapshot once the read transaction
// holds its snapshot, before any page is read.
func prepareSqliteDirectWithSnapshot(path string, source string, staged string, known *core.KnownFile, snapshot func()) (PreparedFile, error) {
	return prepareSqliteDirectObserved(context.Background(), path, source, staged, known, snapshot, func() {})
}

func prepareSqliteDirectObserved(ctx context.Context, path, source, staged string, known *core.KnownFile, snapshot func(), progress func()) (PreparedFile, error) {
	db, err := sql.Open("sqlite", core.SQLiteFileURI(source, "mode=ro"))
	if err != nil {
		return PreparedFile{}, fmt.Errorf("open SQLite database %s: %w", source, err)
	}
	defer db.Close()
	// One connection holds the whole read transaction.
	connection, err := db.Conn(ctx)
	if err != nil {
		return PreparedFile{}, fmt.Errorf("open SQLite database %s: %w", source, err)
	}
	defer connection.Close()
	if _, err := connection.ExecContext(ctx, "PRAGMA busy_timeout = 5000"); err != nil {
		return PreparedFile{}, err
	}
	if _, err := connection.ExecContext(ctx, "BEGIN"); err != nil {
		return PreparedFile{}, err
	}
	var pageSize, pageCount uint32
	if err := connection.QueryRowContext(ctx, "PRAGMA page_size").Scan(&pageSize); err != nil {
		return PreparedFile{}, err
	}
	if err := connection.QueryRowContext(ctx, "PRAGMA page_count").Scan(&pageCount); err != nil {
		return PreparedFile{}, err
	}
	snapshot()
	var old []string
	if known != nil && known.Path == path && known.SyncType == core.SyncTypeSqlitePages {
		if state, ok := known.State.(core.KnownFileStatePages); ok && state.PageSize == pageSize {
			old = state.PageHashes
		}
	}
	output, err := os.Create(staged)
	if err != nil {
		return PreparedFile{}, err
	}
	defer output.Close()
	if err := output.Truncate(int64(uint64(pageSize) * uint64(pageCount))); err != nil {
		return PreparedFile{}, err
	}
	// modernc.org/sqlite is built with SQLITE_ENABLE_DBPAGE_VTAB, so the
	// table Rust's build flag provides is always there.
	rows, err := connection.QueryContext(ctx, "SELECT pgno, data FROM sqlite_dbpage WHERE schema = 'main' ORDER BY pgno")
	if err != nil {
		return PreparedFile{}, fmt.Errorf("sqlite_dbpage unavailable: build bundled SQLite with SQLITE_ENABLE_DBPAGE_VTAB (include -DSQLITE_ENABLE_DBPAGE_VTAB in LIBSQLITE3_FLAGS): %w", err)
	}
	defer rows.Close()
	changed := []uint32{}
	index := uint32(0)
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return PreparedFile{}, err
		}
		var pgno uint32
		var page []byte
		if err := rows.Scan(&pgno, &page); err != nil {
			return PreparedFile{}, err
		}
		if pgno != index+1 || len(page) != int(pageSize) {
			return PreparedFile{}, errors.New("invalid SQLite page stream")
		}
		sum := sha256.Sum256(page)
		hash := core.LowerHex(sum[:])
		if int(index) >= len(old) || old[index] != hash {
			if _, err := output.Seek(int64(index)*int64(pageSize), io.SeekStart); err != nil {
				return PreparedFile{}, err
			}
			if _, err := output.Write(page); err != nil {
				return PreparedFile{}, err
			}
			changed = append(changed, index)
		}
		index++
		if index%64 == 0 {
			progress()
		}
	}
	if err := rows.Err(); err != nil {
		return PreparedFile{}, err
	}
	if index != pageCount {
		return PreparedFile{}, errors.New("incomplete SQLite page stream")
	}
	return PreparedFile{
		File: core.SyncFile{
			Path:     path,
			SyncType: core.SyncTypeSqlitePages,
			Inode:    nil,
			Delta:    core.SyncFileDeltaPages{PageSize: pageSize, PageCount: pageCount, Changed: changed},
		},
		ReadPath: staged,
	}, nil
}

// readExact is std::io::Read::read_exact: a source that ends first is an
// error, whatever bytes it gave.
func readExact(input io.Reader, buffer []byte) error {
	if _, err := io.ReadFull(input, buffer); err != nil {
		if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
			return errors.New("failed to fill whole buffer")
		}
		return err
	}
	return nil
}

func hashRange(ctx context.Context, progress func(), file io.ReadSeeker, offset uint64, length uint64) (string, error) {
	if _, err := file.Seek(int64(offset), io.SeekStart); err != nil {
		return "", err
	}
	input := io.LimitReader(file, int64(length))
	hash := sha256.New()
	buffer := make([]byte, 65536)
	remaining := length
	for remaining > 0 {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		count, err := input.Read(buffer)
		if count > 0 {
			hash.Write(buffer[:count])
			remaining -= uint64(count)
			progress()
			continue
		}
		if err != nil && err != io.EOF {
			return "", err
		}
		return "", errors.New("file shortened while hashing")
	}
	return core.LowerHex(hash.Sum(nil)), nil
}

// appendDelta is the delta of an append log that grew from the saved length
// from to size, or nil when the saved tail no longer matches, so the file
// was replaced or rewritten. Only the saved tail and the new bytes are read.
func appendDelta(input io.ReadSeeker, from uint64, size uint64, tailSha256 string) (core.SyncFileDelta, error) {
	return appendDeltaContext(context.Background(), func() {}, input, from, size, tailSha256)
}

func appendDeltaContext(ctx context.Context, progress func(), input io.ReadSeeker, from, size uint64, tailSha256 string) (core.SyncFileDelta, error) {
	if from > size {
		return nil, nil
	}
	window := min(from, AppendRewriteWindow)
	hash, err := hashRange(ctx, progress, input, from-window, window)
	if err != nil {
		return nil, err
	}
	if hash != tailSha256 {
		return nil, nil
	}
	if from == size {
		return core.SyncFileDeltaUnchanged{}, nil
	}
	rangeHash, err := hashRange(ctx, progress, input, from, size-from)
	if err != nil {
		return nil, err
	}
	return core.SyncFileDeltaAppend{From: from, To: size, RangeSha256: rangeHash}, nil
}

// PrepareFile prepares one selected file. SQLite input is already a
// consistent staged backup; changed pages are written sparsely at their
// database offsets.
func PrepareFile(path string, source string, staged string, syncType core.SyncType, known *core.KnownFile) (PreparedFile, error) {
	return PrepareFileContext(context.Background(), path, source, staged, syncType, known, func() {})
}

// PrepareFileContext reports real copy, hashing and page-scan work.
func PrepareFileContext(ctx context.Context, path, source, staged string, syncType core.SyncType, known *core.KnownFile, progress func()) (PreparedFile, error) {
	if err := ctx.Err(); err != nil {
		return PreparedFile{}, err
	}
	input, err := core.NativeArtifactDataOpenFile(source)
	if err != nil {
		return PreparedFile{}, fmt.Errorf("open %s: %w", source, err)
	}
	defer input.Close()
	metadata, err := input.Stat()
	if err != nil {
		return PreparedFile{}, err
	}
	if !metadata.Mode().IsRegular() {
		return PreparedFile{}, errors.New("sync source is not a file")
	}
	id := liveSyncIdentity(metadata)
	if known != nil && !(known.Path == path && known.SyncType == syncType) {
		known = nil
	}
	readPath := staged
	var delta core.SyncFileDelta
	switch syncType {
	case core.SyncTypeAppendLog, core.SyncTypeCompressedAppendLog:
		size := uint64(metadata.Size())
		var appended core.SyncFileDelta
		if known != nil {
			if state, ok := known.State.(core.KnownFileStateAppend); ok &&
				id != nil && known.Inode != nil && *known.Inode == *id {
				if appended, err = appendDeltaContext(ctx, progress, input, state.Len, size, state.TailSha256); err != nil {
					return PreparedFile{}, err
				}
			}
		}
		if appended != nil {
			readPath = source
			delta = appended
		} else if delta, err = stageWhole(ctx, progress, input, staged); err != nil {
			return PreparedFile{}, err
		}
	case core.SyncTypeWholeFile:
		whole, err := stageWhole(ctx, progress, input, staged)
		if err != nil {
			return PreparedFile{}, err
		}
		delta = whole
		if known != nil {
			if state, ok := known.State.(core.KnownFileStateWhole); ok {
				if whole, ok := whole.(core.SyncFileDeltaWhole); ok && state.Sha256 == whole.Sha256 {
					delta = core.SyncFileDeltaUnchanged{}
				}
			}
		}
	case core.SyncTypeSqlitePages:
		if delta, err = preparePages(ctx, progress, input, metadata.Size(), staged, known); err != nil {
			return PreparedFile{}, err
		}
	default:
		return PreparedFile{}, fmt.Errorf("unknown sync type %q", syncType)
	}
	return PreparedFile{
		File:     core.SyncFile{Path: path, SyncType: syncType, Inode: id, Delta: delta},
		ReadPath: readPath,
	}, nil
}

// preparePages writes the pages of a staged SQLite backup that differ from
// the known page hashes into staged, at their database offsets.
func preparePages(ctx context.Context, progress func(), input *os.File, length int64, staged string, known *core.KnownFile) (core.SyncFileDelta, error) {
	header := make([]byte, 100)
	if err := readExact(input, header); err != nil {
		return nil, err
	}
	if string(header[:16]) != "SQLite format 3\x00" {
		return nil, errors.New("invalid SQLite header")
	}
	raw := uint32(header[16])<<8 | uint32(header[17])
	pageSize := raw
	if raw == 1 {
		pageSize = 65536
	}
	if pageSize < 512 || pageSize&(pageSize-1) != 0 {
		return nil, errors.New("invalid SQLite page size")
	}
	if uint64(length)%uint64(pageSize) != 0 {
		return nil, errors.New("partial SQLite page")
	}
	count := uint64(length) / uint64(pageSize)
	if count > math.MaxUint32 {
		return nil, errors.New("out of range integral type conversion attempted")
	}
	pageCount := uint32(count)
	var old []string
	if known != nil {
		if state, ok := known.State.(core.KnownFileStatePages); ok && state.PageSize == pageSize {
			old = state.PageHashes
		}
	}
	output, err := os.Create(staged)
	if err != nil {
		return nil, err
	}
	defer output.Close()
	if err := output.Truncate(length); err != nil {
		return nil, err
	}
	if _, err := input.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	page := make([]byte, pageSize)
	changed := []uint32{}
	for index := uint32(0); index < pageCount; index++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := readExact(input, page); err != nil {
			return nil, err
		}
		sum := sha256.Sum256(page)
		hash := core.LowerHex(sum[:])
		if int(index) >= len(old) || old[index] != hash {
			if _, err := output.Seek(int64(index)*int64(pageSize), io.SeekStart); err != nil {
				return nil, err
			}
			if _, err := output.Write(page); err != nil {
				return nil, err
			}
			changed = append(changed, index)
		}
		if (index+1)%64 == 0 {
			progress()
		}
	}
	return core.SyncFileDeltaPages{PageSize: pageSize, PageCount: pageCount, Changed: changed}, nil
}

func stageWhole(ctx context.Context, progress func(), input *os.File, staged string) (core.SyncFileDelta, error) {
	if _, err := input.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	out, err := os.OpenFile(staged, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o666)
	if err != nil {
		return nil, err
	}
	length, err := io.CopyBuffer(out, &progressReader{ctx: ctx, input: input, progress: progress}, make([]byte, 65536))
	if err != nil {
		out.Close()
		return nil, err
	}
	if err := out.Close(); err != nil {
		return nil, err
	}
	copied, err := os.Open(staged)
	if err != nil {
		return nil, err
	}
	defer copied.Close()
	sha, err := hashRange(ctx, progress, copied, 0, uint64(length))
	if err != nil {
		return nil, err
	}
	return core.SyncFileDeltaWhole{Len: uint64(length), Sha256: sha}, nil
}

type progressReader struct {
	ctx      context.Context
	input    io.Reader
	progress func()
}

func (r *progressReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := r.input.Read(p)
	if n > 0 {
		r.progress()
	}
	return n, err
}

// TrimAppendLog discards a partial trailing record when recovering a JSONL
// log: the file ends after its last newline.
func TrimAppendLog(path string) error {
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	end := uint64(info.Size())
	buffer := make([]byte, 65536)
	for end > 0 {
		var start uint64
		if end > uint64(len(buffer)) {
			start = end - uint64(len(buffer))
		}
		size := int(end - start)
		if _, err := file.Seek(int64(start), io.SeekStart); err != nil {
			return err
		}
		if err := readExact(file, buffer[:size]); err != nil {
			return err
		}
		if index := bytes.LastIndexByte(buffer[:size], '\n'); index >= 0 {
			return file.Truncate(int64(start) + int64(index) + 1)
		}
		end = start
	}
	return file.Truncate(0)
}

// TrimCompressedAppendLog discards a partial final zstd frame. Frames are
// consumed independently so a decoder never reads ahead across a frame
// boundary: each frame's extent is found from its block headers, then the
// frame alone is decoded to check it is whole and intact.
func TrimCompressedAppendLog(path string) error {
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	info, err := file.Stat()
	if err != nil {
		file.Close()
		return err
	}
	size := uint64(info.Size())
	var complete uint64
	for complete < size {
		end, ok := zstdFrameEnd(file, complete, size)
		if !ok || !zstdFrameDecodes(file, complete, end) {
			break
		}
		if end <= complete {
			file.Close()
			return errors.New("compressed frame made no progress")
		}
		complete = end
	}
	if err := file.Close(); err != nil {
		return err
	}
	// Reopen for the length, as Rust does after a failed decoder start.
	truncated, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	defer truncated.Close()
	return truncated.Truncate(int64(complete))
}

// zstdMaxWindow is the largest window libzstd's streaming decoder accepts
// by default, which Rust's zstd::stream::read::Decoder uses unchanged:
// ZSTD_MAXWINDOWSIZE_DEFAULT in lib/decompress/zstd_decompress_internal.h is
// (1 << ZSTD_WINDOWLOG_LIMIT_DEFAULT) + 1 with the limit at 27 (zstd.h), and
// ZSTD_decompressStream refuses a frame whose window is greater. The extra
// byte matters only for a single-segment frame of exactly that content size.
const zstdMaxWindow = 1<<27 + 1

// zstdFrameDecodes reports whether the bytes of one frame, [start, end),
// decode to the end.
func zstdFrameDecodes(file io.ReaderAt, start uint64, end uint64) bool {
	decoder, err := zstd.NewReader(io.NewSectionReader(file, int64(start), int64(end-start)),
		zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxWindow(zstdMaxWindow))
	if err != nil {
		return false
	}
	defer decoder.Close()
	_, err = io.Copy(io.Discard, decoder)
	return err == nil
}

const (
	zstdMagic         = 0xFD2FB528
	zstdSkippableMask = 0xFFFFFFF0
	zstdSkippable     = 0x184D2A50
	// zstdBlockMaximum is the largest block a frame may carry, 128 KiB.
	zstdBlockMaximum = 128 * 1024
)

// zstdFrameEnd is the offset where the frame starting at start ends (RFC
// 8878 frame and block layout), or false when the frame is malformed or
// runs past size.
func zstdFrameEnd(file io.ReaderAt, start uint64, size uint64) (uint64, bool) {
	position := start
	read := func(count uint64) ([]byte, bool) {
		if count > size-min(size, position) {
			return nil, false
		}
		buffer := make([]byte, count)
		if _, err := file.ReadAt(buffer, int64(position)); err != nil {
			return nil, false
		}
		position += count
		return buffer, true
	}
	magic, ok := read(4)
	if !ok {
		return 0, false
	}
	switch value := binary.LittleEndian.Uint32(magic); {
	case value&zstdSkippableMask == zstdSkippable:
		length, ok := read(4)
		if !ok {
			return 0, false
		}
		if _, ok := read(uint64(binary.LittleEndian.Uint32(length))); !ok {
			return 0, false
		}
		return position, true
	case value != zstdMagic:
		return 0, false
	}
	descriptorBytes, ok := read(1)
	if !ok {
		return 0, false
	}
	descriptor := descriptorBytes[0]
	if descriptor&0x08 != 0 {
		return 0, false
	}
	singleSegment := descriptor&0x20 != 0
	headerBytes := uint64(0)
	if !singleSegment {
		headerBytes++
	}
	headerBytes += [4]uint64{0, 1, 2, 4}[descriptor&0x03]
	switch descriptor >> 6 {
	case 0:
		if singleSegment {
			headerBytes++
		}
	case 1:
		headerBytes += 2
	case 2:
		headerBytes += 4
	case 3:
		headerBytes += 8
	}
	if _, ok := read(headerBytes); !ok {
		return 0, false
	}
	for {
		header, ok := read(3)
		if !ok {
			return 0, false
		}
		value := uint32(header[0]) | uint32(header[1])<<8 | uint32(header[2])<<16
		last := value&1 != 0
		blockSize := uint64(value >> 3)
		var content uint64
		switch (value >> 1) & 3 {
		case 0, 2:
			content = blockSize
		case 1:
			content = 1
		default:
			return 0, false
		}
		if blockSize > zstdBlockMaximum {
			return 0, false
		}
		if _, ok := read(content); !ok {
			return 0, false
		}
		if last {
			break
		}
	}
	if descriptor&0x04 != 0 {
		if _, ok := read(4); !ok {
			return 0, false
		}
	}
	return position, true
}

// ApplyPages applies sparse changed pages from delta to an existing base and
// adjusts its page count.
func ApplyPages(base string, delta string, pageSize uint32, pageCount uint32, changed []uint32) error {
	if pageSize < 512 || pageSize > 65536 || pageSize&(pageSize-1) != 0 {
		return errors.New("invalid SQLite page size")
	}
	input, err := os.Open(delta)
	if err != nil {
		return err
	}
	defer input.Close()
	output, err := os.OpenFile(base, os.O_RDWR|os.O_CREATE, 0o666)
	if err != nil {
		return err
	}
	defer output.Close()
	size := uint64(pageSize) * uint64(pageCount)
	info, err := input.Stat()
	if err != nil {
		return err
	}
	if uint64(info.Size()) != size {
		return errors.New("invalid SQLite delta length")
	}
	page := make([]byte, pageSize)
	var previous *uint32
	for _, index := range changed {
		if index >= pageCount || (previous != nil && index <= *previous) {
			return errors.New("invalid SQLite page index")
		}
		offset := int64(index) * int64(pageSize)
		if _, err := input.Seek(offset, io.SeekStart); err != nil {
			return err
		}
		if err := readExact(input, page); err != nil {
			return err
		}
		if _, err := output.Seek(offset, io.SeekStart); err != nil {
			return err
		}
		if _, err := output.Write(page); err != nil {
			return err
		}
		previous = &index
	}
	return output.Truncate(int64(size))
}

// ReplaceWhole installs a whole-file snapshot without exposing a partially
// written file.
func ReplaceWhole(source string, destination string) error {
	parent, ok := checkpointParent(destination)
	if !ok {
		return errors.New("whole-file destination has no parent")
	}
	// A destination with no directory part gets its temporary file in the
	// current directory, as Rust's NamedTempFile::new_in("") does; an empty
	// directory would send os.CreateTemp to $TMPDIR, where the rename can
	// cross filesystems.
	tempDirectory := parent
	if parent == "" {
		tempDirectory = "."
	} else if err := os.MkdirAll(parent, 0o777); err != nil {
		return err
	}
	copied, err := os.CreateTemp(tempDirectory, ".tmp*")
	if err != nil {
		return err
	}
	committed := false
	defer func() {
		copied.Close()
		if !committed {
			os.Remove(copied.Name())
		}
	}()
	input, err := os.Open(source)
	if err != nil {
		return err
	}
	_, err = io.Copy(copied, input)
	input.Close()
	if err != nil {
		return err
	}
	if err := copied.Close(); err != nil {
		return err
	}
	if err := os.Rename(copied.Name(), destination); err != nil {
		return err
	}
	committed = true
	return nil
}
