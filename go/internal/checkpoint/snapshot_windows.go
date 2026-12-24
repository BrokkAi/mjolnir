//go:build windows

package checkpoint

import "os"

// openUntrackedFile opens path for reading.
func openUntrackedFile(path string) (*os.File, error) {
	return os.Open(path)
}
