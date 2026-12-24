//go:build unix

package checkpoint

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

func requireSameEntry(t *testing.T, from string, to string, path string) {
	t.Helper()
	want, err := os.Lstat(filepath.Join(from, path))
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.Lstat(filepath.Join(to, path))
	if err != nil {
		t.Errorf("%s was not restored: %v", path, err)
		return
	}
	if got.Mode() != want.Mode() {
		t.Errorf("%s has mode %v, want %v", path, got.Mode(), want.Mode())
	}
	if want.Mode()&fs.ModeSymlink != 0 {
		target, _ := os.Readlink(filepath.Join(to, path))
		if source, _ := os.Readlink(filepath.Join(from, path)); target != source {
			t.Errorf("%s points to %q, want %q", path, target, source)
		}
	}
}

func removedTestLink(t *testing.T, target string, path string) {
	t.Helper()
	if err := os.RemoveAll(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
}

// Hard-won: #2348: the restore refused the file, or the capture failed when a link had taken its directory's place.
func TestLinksAndModesOfFilesRemovedOnlyFromTheIndexAreRestored(t *testing.T) {
	t.Parallel()
	lab := removedLab(t, map[string]string{
		"became-link": "file\n", "became-ignored-link": "file\n", "executable": "file\n", "private.env": "file\n",
		"new\nline": "file\n", ":(top)magic[x].env": "file\n", "dir/a.txt": "a\n", "kept.txt": "kept\n",
	}, func(checkout string) {
		git(checkout, "--literal-pathspecs", "rm", "-rq", "--cached", "became-link", "became-ignored-link", "executable", "private.env",
			"new\nline", ":(top)magic[x].env", "dir")
		removedTestLink(t, "kept.txt", filepath.Join(checkout, "became-link"))
		removedTestLink(t, "kept.txt", filepath.Join(checkout, "became-ignored-link"))
		if err := os.Chmod(filepath.Join(checkout, "executable"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(filepath.Join(checkout, "private.env"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(filepath.Join(checkout, "dir"), filepath.Join(checkout, "moved")); err != nil {
			t.Fatal(err)
		}
		removedTestLink(t, "moved", filepath.Join(checkout, "dir"))
		archiveWriteFile(t, filepath.Join(checkout, ".gitignore"), []byte("became-ignored-link\n*.env\n"))
	})
	restored, _ := conflictRoundTrip(t, lab, SystemGit{})
	requireSameRemovals(t, lab, restored, []string{"new\nline", ":(top)magic[x].env", "private.env", "executable", "moved/a.txt"})
	for _, relative := range []string{"", "linked"} {
		for _, name := range []string{"became-link", "became-ignored-link", "dir", "executable", "private.env"} {
			requireSameEntry(t, filepath.Join(lab.source, relative), filepath.Join(restored, relative), name)
		}
	}
}

// A restore creates no link out of the checkout, so an ignored one is left
// out rather than stopping the capture.
func TestAnIgnoredRemovedLinkOutOfTheCheckoutDoesNotStopTheCapture(t *testing.T) {
	t.Parallel()
	lab := removedLab(t, map[string]string{"absolute": "file\n", "escaping": "file\n", "kept.env": "file\n"}, func(checkout string) {
		git(checkout, "rm", "-q", "--cached", "absolute", "escaping", "kept.env")
		removedTestLink(t, "/nonexistent/target", filepath.Join(checkout, "absolute"))
		removedTestLink(t, "../../outside", filepath.Join(checkout, "escaping"))
		archiveWriteFile(t, filepath.Join(checkout, ".gitignore"), []byte("absolute\nescaping\n*.env\n"))
	})
	restored, _ := conflictRoundTrip(t, lab, SystemGit{})
	for _, relative := range []string{"", "linked"} {
		requireSameFile(t, filepath.Join(lab.source, relative), filepath.Join(restored, relative), "kept.env")
		for _, name := range []string{"absolute", "escaping"} {
			if _, err := os.Lstat(filepath.Join(restored, relative, name)); !os.IsNotExist(err) {
				t.Errorf("%s was restored (%v)", filepath.Join(relative, name), err)
			}
		}
	}
}

func TestACheckpointThatCarriesARemovedFileWithTwoModesIsRefused(t *testing.T) {
	t.Parallel()
	lab := removedLab(t, map[string]string{"file.txt": "same\n"}, func(checkout string) {
		git(checkout, "rm", "-q", "--cached", "file.txt")
	})
	snapshot := operationCapture(t, lab.source, lab.base)
	carryRemovedFileTwice(&snapshot, "file.txt", "100755", "same")
	destination := cloneRepository(t, lab.directory, lab.origin, "restored")
	err := RestoreGitSnapshot(SystemGit{}, destination, &snapshot)
	if err == nil {
		t.Fatal("the restore changed the mode of an existing file")
	}
	archiveAssertErrorContains(t, err, "refusing to overwrite restored untracked path")
}
