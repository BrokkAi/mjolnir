//go:build unix

package daemon

import (
	"os"
	"testing"
)

// makeUnreadable makes every read of the file at path fail.
func makeUnreadable(t *testing.T, path string) {
	t.Helper()
	if err := os.Chmod(path, 0o000); err != nil {
		t.Fatal(err)
	}
}
