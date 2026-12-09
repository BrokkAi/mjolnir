//go:build unix

package core

import "os"

// openForReading is Rust's File::open. A Unix file can be renamed over or
// removed while it is open, so os.Open already behaves as Rust does.
func openForReading(path string) (*os.File, error) {
	return os.Open(path)
}
