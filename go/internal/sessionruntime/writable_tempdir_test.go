package sessionruntime

import (
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// writableTempDir is t.TempDir for a test that installs a project memory
// there. The install renders the memory read-only (0400 files in 0500
// directories), and Go fails a test whose temporary directory cannot be
// removed, where Rust's tempfile ignores that error. The permissions do not
// bite as root, which is how a container run hides the failure.
func writableTempDir(t testing.TB) string {
	t.Helper()
	dir := t.TempDir()
	t.Cleanup(func() { targets.MakeTreeWritable(dir) })
	return dir
}
