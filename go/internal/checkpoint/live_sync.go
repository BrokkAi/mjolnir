// Port of mj-checkpoint/src/live_sync.rs.

// Generic live-sync file deltas. The selector owns harness-specific policy.

package checkpoint

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"math"
	"os"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// PreparedFile is one file ready to sync.
type PreparedFile struct {
	File core.SyncFile
	// ReadPath is the source of bytes for range reads; SQLite pages retain
	// logical offsets.
	ReadPath string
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

func hashRange(file io.ReadSeeker, offset uint64, length uint64) (string, error) {
	if _, err := file.Seek(int64(offset), io.SeekStart); err != nil {
		return "", err
	}
	input := io.LimitReader(file, int64(length))
	hash := sha256.New()
	buffer := make([]byte, 65536)
	remaining := length
	for remaining > 0 {
		count, err := input.Read(buffer)
		if count > 0 {
			hash.Write(buffer[:count])
			remaining -= uint64(count)
			continue
		}
		if err != nil && err != io.EOF {
			return "", err
		}
		return "", errors.New("file shortened while hashing")
	}
	return core.LowerHex(hash.Sum(nil)), nil
}

// PrepareFile prepares one selected file. SQLite input is already a
// consistent staged backup; changed pages are written sparsely at their
// database offsets.
func PrepareFile(path string, source string, staged string, syncType core.SyncType, known *core.KnownFile) (PreparedFile, error) {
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
		matched := false
		var length uint64
		if known != nil {
			if state, ok := known.State.(core.KnownFileStateAppend); ok &&
				id != nil && known.Inode != nil && *known.Inode == *id && state.Len <= size {
				length = state.Len
				// The saved prefix must still hash to the recorded hash.
				hash, err := hashRange(input, 0, state.Len)
				if err != nil {
					return PreparedFile{}, err
				}
				matched = hash == state.TailSha256
			}
		}
		if matched {
			readPath = source
			if length == size {
				delta = core.SyncFileDeltaUnchanged{}
			} else {
				hash, err := hashRange(input, length, size-length)
				if err != nil {
					return PreparedFile{}, err
				}
				delta = core.SyncFileDeltaAppend{From: length, To: size, RangeSha256: hash}
			}
		} else if delta, err = stageWhole(input, staged); err != nil {
			return PreparedFile{}, err
		}
	case core.SyncTypeWholeFile:
		whole, err := stageWhole(input, staged)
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
		if delta, err = preparePages(input, metadata.Size(), staged, known); err != nil {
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
func preparePages(input *os.File, length int64, staged string, known *core.KnownFile) (core.SyncFileDelta, error) {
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
	}
	return core.SyncFileDeltaPages{PageSize: pageSize, PageCount: pageCount, Changed: changed}, nil
}

func stageWhole(input *os.File, staged string) (core.SyncFileDelta, error) {
	if _, err := input.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	out, err := os.OpenFile(staged, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o666)
	if err != nil {
		return nil, err
	}
	length, err := io.Copy(out, input)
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
	sha, err := hashRange(copied, 0, uint64(length))
	if err != nil {
		return nil, err
	}
	return core.SyncFileDeltaWhole{Len: uint64(length), Sha256: sha}, nil
}
