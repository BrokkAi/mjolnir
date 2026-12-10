// Port of the restore_spec_stdin_tests of mj-worker/src/checkpoint.rs.

package worker

import (
	"encoding/json"
	"io"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// checkpointTrickle hands out a few bytes per call, as a pipe fed through a
// gzip filter does. Rust's Ok(0) at the end is Go's io.EOF.
type checkpointTrickle struct{ rest []byte }

func (t *checkpointTrickle) Read(buffer []byte) (int, error) {
	if len(t.rest) == 0 {
		return 0, io.EOF
	}
	count := min(len(t.rest), len(buffer), 4093)
	copy(buffer, t.rest[:count])
	t.rest = t.rest[count:]
	return count, nil
}

// `restore-checkpoint --spec -` reads the whole spec however its pipe
// delivers it, including a spec longer than a pipe buffer, and resolves the
// same paths a spec file does.
func TestARestoreSpecLongerThanAPipeBufferArrivesWholeOverStdin(t *testing.T) {
	// The spec's paths are this host's: a drive letter makes them absolute
	// on Windows.
	host := func(path string) string {
		if runtime.GOOS == "windows" {
			return `C:` + filepath.FromSlash(path)
		}
		return path
	}
	long := host("/workspace/" + strings.Repeat("nested/", 12_000))
	archive := host("/var/lib/hel/workers/restore.hel.zip")
	body, err := json.Marshal(map[string]any{
		"archive_path":            archive,
		"workspace_root":          host("/workspace"),
		"relay_root":              host("/var/lib/hel/workers/session"),
		"harness_home":            host("/home/dev/.codex"),
		"restore_repositories":    true,
		"restore_native":          true,
		"queue_policy":            "restore",
		"primary_repository_root": long,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(body) <= 64*1024 {
		t.Fatalf("the spec is only %d bytes", len(body))
	}
	parsed, err := readRestoreSpecFrom(&checkpointTrickle{rest: body})
	if err != nil {
		t.Fatal(err)
	}
	if parsed.PrimaryRepositoryRoot == nil || *parsed.PrimaryRepositoryRoot != long {
		t.Fatalf("primary repository root %v", parsed.PrimaryRepositoryRoot)
	}
	if parsed.ArchivePath != archive {
		t.Fatal(parsed.ArchivePath)
	}
	if !parsed.RestoreRepositories || !parsed.RestoreNative {
		t.Fatalf("%+v", parsed)
	}
}
