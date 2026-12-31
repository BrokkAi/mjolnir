package core

import "io"

// ReadSharedFile is os.ReadFile for a record another process replaces by
// rename or removes while clients read it (the daemon's `daemon.json`, its
// API endpoint, its exit record, the configuration files). The reader must not hold the file in a way
// that refuses the replacement or the removal, which os.ReadFile does on
// Windows. os.ReadFile there also fails with a sharing violation while the
// replacing rename still holds the new file. The error is the open or read error unwrapped, so errors.Is
// against fs.ErrNotExist works as it does for os.ReadFile.
func ReadSharedFile(path string) ([]byte, error) {
	file, err := OpenForReading(path)
	if err != nil {
		return nil, err
	}
	body, err := io.ReadAll(file)
	_ = file.Close()
	return body, err
}
