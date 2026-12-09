//go:build unix

package core

import "os"

// replaceFile is Rust's std::fs::rename. rename(2) replaces a destination
// that is open, so os.Rename already behaves as Rust does.
func replaceFile(from, to string) error {
	return os.Rename(from, to)
}
