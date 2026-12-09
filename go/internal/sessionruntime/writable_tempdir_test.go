package sessionruntime

import (
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// writableTempDir is a temporary directory for a test that installs a project
// memory there. The install renders the memory read-only (0400 files in 0500
// directories), and Go fails a test whose temporary directory cannot be
// removed, where Rust's tempfile ignores that error. The permissions do not
// bite as root, which is how a container run hides the failure.
//
// Its name is short (core.ShortTempDir) because the tests that run a real
// worker there dial its control socket by the full path: a directory named
// after the test, as t.TempDir's is, puts that path past sun_path's 104 bytes
// under macOS's temporary directory.
func writableTempDir(t testing.TB) string {
	t.Helper()
	dir := core.ShortTempDir(t)
	t.Cleanup(func() { targets.MakeTreeWritable(dir) })
	return dir
}
