package checkpoint

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// removedTestFile writes a file and the directories above it.
func removedTestFile(t *testing.T, path string, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o777); err != nil {
		t.Fatal(err)
	}
	archiveWriteFile(t, path, []byte(content))
}

// removedLab is a checkout with a linked worktree, both of a repository that
// holds files. prepare changes each of the two.
func removedLab(t *testing.T, files map[string]string, prepare func(checkout string)) *operationLab {
	t.Helper()
	directory := t.TempDir()
	origin := filepath.Join(directory, "origin")
	initializeRepository(t, origin)
	for name, content := range files {
		removedTestFile(t, filepath.Join(origin, name), content)
	}
	git(origin, "add", ".")
	git(origin, "commit", "-qm", "base")
	source := cloneRepository(t, directory, origin, "source")
	linked := filepath.Join(source, "linked")
	git(source, "worktree", "add", "-q", "--detach", linked)
	prepare(source)
	prepare(linked)
	return &operationLab{directory: directory, origin: origin, source: source, base: gitLine(origin, "rev-parse", "HEAD")}
}

// requireSameRemovals compares what Git reports about both checkouts, and
// the named files. Ignored files count.
func requireSameRemovals(t *testing.T, lab *operationLab, restored string, files []string) {
	t.Helper()
	for _, relative := range []string{"", "linked"} {
		from, to := filepath.Join(lab.source, relative), filepath.Join(restored, relative)
		for _, arguments := range [][]string{
			{"status", "--porcelain=v1", "--ignored", "-uall", "-z"},
			{"ls-files", "--stage", "-z"},
		} {
			if got, want := git(to, arguments...), git(from, arguments...); !bytes.Equal(got, want) {
				t.Errorf("%q: git %q = %q, want %q", relative, arguments, got, want)
			}
		}
		for _, name := range files {
			requireSameFile(t, from, to, name)
		}
	}
}

// Hard-won: #2348: the unstaged patch and the untracked files both carried a file git rm --cached left on disk, so the restore refused it.
func TestFilesRemovedOnlyFromTheIndexAreRestored(t *testing.T) {
	t.Parallel()
	lab := removedLab(t, map[string]string{
		"modified.txt": "modified\n", "unmodified.txt": "unmodified\n", "staged.txt": "staged\n",
		"deleted.txt": "deleted\n", "dir/a.txt": "a\n", "dir/b.txt": "b\n",
		"became-dir": "file\n", "became-ignored-dir": "file\n", "was-dir/a.txt": "a\n",
		".env": "old\n", "ignored.txt": "ignored\n", "ignored-dir/deep/a.txt": "a\n",
		"kept.txt": "kept\n",
	}, func(checkout string) {
		write := func(name string, content string) {
			removedTestFile(t, filepath.Join(checkout, name), content)
		}
		remove := func(name string) {
			if err := os.RemoveAll(filepath.Join(checkout, name)); err != nil {
				t.Fatal(err)
			}
		}
		write("staged.txt", "changed and staged\n")
		git(checkout, "add", "staged.txt")
		git(checkout, "rm", "-rqf", "--cached", "modified.txt", "unmodified.txt", "staged.txt", "deleted.txt", "dir",
			"became-dir", "became-ignored-dir", "was-dir", ".env", "ignored.txt", "ignored-dir")
		// Bytes Git would convert under some settings.
		write("modified.txt", "changed\r\nand mixed\n")
		remove("deleted.txt")
		for _, name := range []string{"became-dir", "became-ignored-dir"} {
			remove(name)
		}
		write("became-dir/new.txt", "new\n")
		remove("was-dir")
		write("was-dir", "file\n")
		write(".env", "SECRET=new\n")
		write("kept.txt", "still tracked\n")
		write(".gitignore", ".env\nignored*\nbecame-ignored-dir\n")
	})
	restored, _ := conflictRoundTrip(t, lab, SystemGit{})
	requireSameRemovals(t, lab, restored, []string{
		"modified.txt", "unmodified.txt", "staged.txt", "deleted.txt", "dir/a.txt", "dir/b.txt", "became-dir/new.txt",
		"was-dir", ".env", "ignored.txt", "ignored-dir/deep/a.txt", "kept.txt", ".gitignore",
	})
}

// An ignored file is kept only while its removal is not committed, and a file
// that was never tracked is not kept because it took a tracked file's path.
func TestOnlyFilesHeadHoldsAreKeptAmongIgnoredFiles(t *testing.T) {
	t.Parallel()
	lab := removedLab(t, map[string]string{"committed.env": "a\n", "pending.env": "b\n", "path.env": "c\n"}, func(checkout string) {
		archiveWriteFile(t, filepath.Join(checkout, ".gitignore"), []byte("*.env\n"))
		git(checkout, "rm", "-q", "--cached", "committed.env")
		git(checkout, "add", ".gitignore")
		git(checkout, "-c", "user.name=Test", "-c", "user.email=test@example.test", "commit", "-qm", "stop tracking")
		git(checkout, "rm", "-q", "--cached", "pending.env", "path.env")
		if err := os.Remove(filepath.Join(checkout, "path.env")); err != nil {
			t.Fatal(err)
		}
		removedTestFile(t, filepath.Join(checkout, "path.env", "never-tracked.txt"), "d\n")
		archiveWriteFile(t, filepath.Join(checkout, "never-tracked.env"), []byte("e\n"))
	})
	snapshot := operationCapture(t, lab.source, lab.base)
	for name, untracked := range map[string][]byte{"clone": snapshot.UntrackedTar, "linked": snapshot.LinkedWorktrees[0].UntrackedTar} {
		if got := strings.Join(archiveTarEntryPaths(t, untracked), " "); got != "pending.env" {
			t.Errorf("%s: untracked files %q, want pending.env", name, got)
		}
	}
}

// carryRemovedFileTwice makes snapshot what a capture before #2348 made: its
// unstaged patches also create the untracked file at path.
func carryRemovedFileTwice(snapshot *RepositorySnapshot, path string, mode string, line string) {
	patch := []byte("diff --git a/" + path + " b/" + path + "\nnew file mode " + mode +
		"\n--- /dev/null\n+++ b/" + path + "\n@@ -0,0 +1 @@\n+" + line + "\n")
	snapshot.UnstagedPatch = append(snapshot.UnstagedPatch, patch...)
	for index := range snapshot.LinkedWorktrees {
		linked := &snapshot.LinkedWorktrees[index]
		linked.UnstagedPatch = append(linked.UnstagedPatch, patch...)
	}
}

// Hard-won: #2348: a checkpoint taken before the fix carries the file in the unstaged patch and among the untracked files.
func TestACheckpointThatCarriesARemovedFileTwiceIsRestored(t *testing.T) {
	t.Parallel()
	lab := removedLab(t, map[string]string{"file.txt": "old\n", "kept.txt": "kept\n"}, func(checkout string) {
		git(checkout, "rm", "-q", "--cached", "file.txt")
		archiveWriteFile(t, filepath.Join(checkout, "file.txt"), []byte("changed\n"))
	})
	restore := func(name string, line string) (string, error) {
		snapshot := operationCapture(t, lab.source, lab.base)
		carryRemovedFileTwice(&snapshot, "file.txt", "100644", line)
		destination := cloneRepository(t, lab.directory, lab.origin, name)
		return destination, RestoreGitSnapshot(SystemGit{}, destination, &snapshot)
	}
	restored, err := restore("same", "changed")
	if err != nil {
		t.Fatal(err)
	}
	requireSameRemovals(t, lab, restored, []string{"file.txt", "kept.txt"})

	// Copies that disagree, here at the same size, are not the old defect.
	_, err = restore("different", "CHANGED")
	if err == nil {
		t.Fatal("the restore replaced a file with different contents")
	}
	archiveAssertErrorContains(t, err, "refusing to overwrite restored untracked path")
}
