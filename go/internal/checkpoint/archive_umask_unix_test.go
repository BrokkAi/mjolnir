//go:build unix

package checkpoint

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// Keep this top-level test sequential because umask affects the entire process.
func TestArchiveModesIgnoreOwnerReadUmask(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "source.hel.zip")
	destination := filepath.Join(dir, "purged.hel.zip")
	fixture := input()
	manifest, payloads, err := prepareArchive(&fixture)
	if err != nil {
		t.Fatal(err)
	}
	empty := archiveMust[[]byte](t)(emptyUntrackedTar())

	checkArchive := func(path string) {
		t.Helper()
		info := archiveMust[os.FileInfo](t)(os.Stat(path))
		// Root can read a write-only archive.
		if got := info.Mode().Perm(); got != 0o600 {
			t.Errorf("%s mode = %04o, want 0600", path, got)
		}
		if _, err := VerifyArchiveStreaming(path); err != nil {
			t.Fatal(err)
		}
	}

	defer syscall.Umask(syscall.Umask(0o400))
	if err := installArchive(t.Context(), source, &manifest, payloads); err != nil {
		t.Fatal(err)
	}
	checkArchive(source)
	staged := archiveMust[string](t)(stageRewrittenArchive(source, destination, &manifest, empty, ArchivePurgeNotCancelled()))
	checkArchive(staged)
}
