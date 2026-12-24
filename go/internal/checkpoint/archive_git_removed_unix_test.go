//go:build unix

package checkpoint

import (
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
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
	// Longer than the 100 bytes of a tar header's link name.
	long := strings.Repeat("a", 60) + "/./" + strings.Repeat("b", 60)
	lab := removedLab(t, map[string]string{
		"became-long-link": "file\n", "became-ignored-long-link": "file\n", "[id].env": "file\n", "i.env": "file\n", "a*b.env": "file\n", "acb.env": "file\n",
		"became-link": "file\n", "became-ignored-link": "file\n", "executable": "file\n", "private.env": "file\n",
		"new\nline": "file\n", ":(top)magic[x].env": "file\n", "dir/a.txt": "a\n", "kept.txt": "kept\n",
	}, func(checkout string) {
		git(checkout, "--literal-pathspecs", "rm", "-rq", "--cached", "became-link", "became-ignored-link", "executable", "private.env",
			"became-long-link", "became-ignored-long-link", "[id].env", "a*b.env", "new\nline", ":(top)magic[x].env", "dir")
		removedTestLink(t, long, filepath.Join(checkout, "became-long-link"))
		removedTestLink(t, long, filepath.Join(checkout, "became-ignored-long-link"))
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
		archiveWriteFile(t, filepath.Join(checkout, ".gitignore"), []byte("became-ignored-*\n*.env\n"))
	})
	restored, _ := conflictRoundTrip(t, lab, SystemGit{})
	requireSameRemovals(t, lab, restored, []string{"new\nline", ":(top)magic[x].env", "[id].env", "i.env", "a*b.env", "acb.env", "private.env", "executable", "moved/a.txt"})
	for _, relative := range []string{"", "linked"} {
		for _, name := range []string{"became-link", "became-ignored-link", "became-long-link", "became-ignored-long-link", "dir", "executable", "private.env"} {
			requireSameEntry(t, filepath.Join(lab.source, relative), filepath.Join(restored, relative), name)
		}
	}
}

// A restore creates no link out of the checkout, so an ignored one is left
// out rather than stopping the capture.
func TestAnIgnoredRemovedLinkOutOfTheCheckoutDoesNotStopTheCapture(t *testing.T) {
	t.Parallel()
	lab := removedLab(t, map[string]string{"absolute": "file\n", "escaping": "file\n", "loop/a.txt": "file\n", "kept.env": "file\n"}, func(checkout string) {
		git(checkout, "rm", "-q", "-r", "--cached", "absolute", "escaping", "kept.env", "loop")
		// Nothing below a link to itself can be read.
		removedTestLink(t, "loop", filepath.Join(checkout, "loop"))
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

// With core.filemode=false the old capture put an executable file in the
// patch as an ordinary one.
func TestACheckpointThatCarriesARemovedFileWithTwoModesRestoresTheModeOnDisk(t *testing.T) {
	t.Parallel()
	lab := removedLab(t, map[string]string{"file.txt": "same\n"}, func(checkout string) {
		git(checkout, "config", "core.filemode", "false")
		git(checkout, "rm", "-q", "--cached", "file.txt")
		// The clone wrote it with the line endings the host's Git chooses.
		archiveWriteFile(t, filepath.Join(checkout, "file.txt"), []byte("same\n"))
		if err := os.Chmod(filepath.Join(checkout, "file.txt"), 0o755); err != nil {
			t.Fatal(err)
		}
	})
	snapshot := operationCapture(t, lab.source, lab.base)
	carryRemovedFileTwice(&snapshot, "file.txt", "100644", "same")
	destination := cloneRepository(t, lab.directory, lab.origin, "restored")
	if err := RestoreGitSnapshot(SystemGit{}, destination, &snapshot); err != nil {
		t.Fatal(err)
	}
	requireSameRemovals(t, lab, destination, []string{"file.txt"})
	for _, relative := range []string{"", "linked"} {
		requireSameEntry(t, filepath.Join(lab.source, relative), filepath.Join(destination, relative), "file.txt")
	}
}

// Git stores a link as a file that holds its target, so a link and a regular
// file can have the same bytes. They are still not the same entry, and
// neither are links whose targets are spelled differently.
func TestAnUntrackedEntryIsAcceptedOnlyWhereTheSameEntryIs(t *testing.T) {
	t.Parallel()
	const target = "kept.txt"
	file := func(path string) { archiveWriteFile(t, path, []byte(target)) }
	link := func(path string) { removedTestLink(t, target, path) }
	linkToDirectory := func(path string) { removedTestLink(t, target+"/", path) }
	for _, test := range []struct {
		name               string
		archived, existing func(path string)
		accepted           bool
	}{
		{"link over file", link, file, false},
		{"file over link", file, link, false},
		{"link over link to directory", link, linkToDirectory, false},
		{"link to directory over link", linkToDirectory, link, false},
		{"same link", link, link, true},
		{"same link to directory", linkToDirectory, linkToDirectory, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			source, destination := t.TempDir(), t.TempDir()
			test.archived(filepath.Join(source, "entry"))
			test.existing(filepath.Join(destination, "entry"))
			var archive bytes.Buffer
			if err := writeUntrackedTar(source, []byte("entry\x00"), nil, func(GitSnapshotProgress) error { return nil }, &archive); err != nil {
				t.Fatal(err)
			}
			err := restoreUntrackedTar(destination, archive.Bytes())
			if test.accepted {
				if err != nil {
					t.Fatal(err)
				}
				requireSameEntry(t, source, destination, "entry")
				return
			}
			if err == nil {
				t.Fatal("the restore took one entry for another")
			}
			archiveAssertErrorContains(t, err, "refusing to overwrite restored untracked path")
		})
	}
}
