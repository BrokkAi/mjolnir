// Go-only: the temporary directory of a test that puts a Unix socket in it.

package core

import (
	"os"
	"testing"
)

// ShortTempDir is Rust's tempfile::tempdir() for a test whose directory holds
// a Unix socket: a directory with a short name under the temporary directory,
// removed when the test ends.
//
// t.TempDir() names its directory after the test. Under macOS's per-user
// temporary directory (/var/folders/xx/<32 characters>/T) that leaves a
// socket's path longer than sun_path holds (104 bytes there, 108 on Linux),
// and bind and connect fail with EINVAL. Rust's tests never met this, because
// tempfile's names are ten characters long.
func ShortTempDir(t testing.TB) string {
	t.Helper()
	directory, err := os.MkdirTemp("", "mj")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// As t.TempDir's cleanup does: on Windows a program the test ran can
		// stay locked for a moment after it has exited.
		if err := RetryWhileBusy(func() error { return os.RemoveAll(directory) }); err != nil {
			t.Errorf("remove the test's directory: %v", err)
		}
	})
	return directory
}
