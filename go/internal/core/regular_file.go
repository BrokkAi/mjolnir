// Port of mj-core/src/regular_file.rs.
package core

import (
	"errors"
	"io"
	"io/fs"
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
	file, err := openRegularFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return RegularFileAbsent, nil, nil
	}
	if err != nil {
		if openRefusedNonRegular(path, err) {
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
	bytes, err := io.ReadAll(file)
	if err != nil {
		return RegularFileAbsent, nil, err
	}
	return RegularFileBytes, bytes, nil
}
