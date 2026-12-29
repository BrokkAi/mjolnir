// Port of mj-core/src/regular_file.rs.
package core

import (
	"errors"
	"io"
	"io/fs"
	"os"
)

// RegularFileKind describes what reading a path found.
type RegularFileKind int

const (
	RegularFileAbsent RegularFileKind = iota
	RegularFileNotRegular
	RegularFileBytes
)

// ReadRegularFile resolves links and reads only regular files, without blocking on a FIFO.
func ReadRegularFile(path string) (RegularFileKind, []byte, error) {
	return ReadRegularFileChecked(path, nil)
}

// ReadRegularFileChecked calls check, if provided, on the opened regular file
// before reading any bytes from that same handle.
func ReadRegularFileChecked(path string, check func(string, fs.FileInfo) error) (RegularFileKind, []byte, error) {
	return readRegularFile(path, os.OpenFile, os.Stat, check)
}

func readRegularFile(
	path string,
	open func(string, int, fs.FileMode) (*os.File, error),
	stat func(string) (fs.FileInfo, error),
	check func(string, fs.FileInfo) error,
) (RegularFileKind, []byte, error) {
	file, err := open(path, regularFileReadFlags, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return RegularFileAbsent, nil, nil
	}
	if err != nil {
		if openRefusedNonRegular(path, err, stat) {
			return RegularFileNotRegular, nil, nil
		}
		return RegularFileAbsent, nil, err
	}
	defer file.Close() //nolint:errcheck // read-only handle
	info, err := file.Stat()
	if err != nil {
		return RegularFileAbsent, nil, err
	}
	if !info.Mode().IsRegular() {
		return RegularFileNotRegular, nil, nil
	}
	if check != nil {
		if err := check(path, info); err != nil {
			return RegularFileAbsent, nil, err
		}
	}
	bytes, err := io.ReadAll(file)
	if err != nil {
		return RegularFileAbsent, nil, err
	}
	return RegularFileBytes, bytes, nil
}
