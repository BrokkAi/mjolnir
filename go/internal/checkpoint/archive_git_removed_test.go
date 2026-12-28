package checkpoint

import (
	"bytes"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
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

// #2358: capture must refuse staged skip-worktree files changed or absent on disk.
func TestCollectGitSnapshotRefusesChangedSkipWorktreeFiles(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, relative  string
		sparse, missing bool
	}{
		{name: "root"},
		{name: "linked", relative: "linked"},
		{name: "sparse mixed", sparse: true, missing: true},
		{name: "manual missing", missing: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			lab := newOperationLab(t)
			if test.relative != "" {
				git(lab.source, "worktree", "add", "-q", "--detach", filepath.Join(lab.source, test.relative))
			}
			checkout := filepath.Join(lab.source, test.relative)
			path := filepath.Join(checkout, "a.txt")
			const staged = "staged contents\n"
			archiveWriteFile(t, path, []byte(staged))
			git(checkout, "add", "a.txt")
			names := []string{"a.txt"}
			flags := "S a.txt"
			diskA := "different disk contents\n"
			const diskB = "edited b\n"
			if test.missing {
				diskA = checkedOut(t, checkout, "a.txt", []byte(staged))
			}
			if test.sparse {
				git(checkout, "sparse-checkout", "set", "--no-cone", "/*", "!/a.txt")
				git(checkout, "update-index", "--assume-unchanged", "--", "b.txt")
				archiveWriteFile(t, filepath.Join(checkout, "b.txt"), []byte(diskB))
				names = append(names, "b.txt")
				flags += "\nh b.txt"
			} else {
				git(checkout, "update-index", "--skip-worktree", "--", "a.txt")
				if test.missing {
					git(checkout, "update-index", "--assume-unchanged", "--", "a.txt")
					flags = "s a.txt"
					if err := os.Remove(path); err != nil {
						t.Fatal(err)
					}
				} else {
					archiveWriteFile(t, path, []byte(diskA))
				}
			}
			spec := &GitCollectionSpec{
				ID: "repo", RelativeDestination: "repo", History: GitHistoryModeCloneFrom(lab.base),
			}
			_, err := CollectGitSnapshot(SystemGit{}, lab.source, spec)
			for _, want := range []string{"a.txt", "skip-worktree"} {
				archiveAssertErrorContains(t, err, want)
			}
			if test.relative != "" {
				archiveAssertErrorContains(t, err, "linked worktree linked")
			}
			advice := err.Error()
			args := "'" + strings.Join(names, "' '") + "'"
			for _, step := range []string{
				"sparse-checkout disable",
				"checkout-index --ignore-skip-worktree-bits -- FILE",
				"Stop if a wanted file is still missing",
				"Remaining missing files will count as deletions",
				"update-index --no-skip-worktree -- " + args,
				"update-index --no-assume-unchanged -- " + args,
				"status --short",
			} {
				_, rest, ok := strings.Cut(advice, step)
				if !ok {
					t.Fatalf("missing or out-of-order %q in %q", step, err)
				}
				advice = rest
			}
			verify := func(dir string, missing bool) {
				t.Helper()
				for _, name := range names {
					index, disk := staged, diskA
					if name == "b.txt" {
						index, disk = "b\n", diskB
					}
					if got := string(git(dir, "show", ":"+name)); got != index {
						t.Errorf("%s staged %q, want %q", name, got, index)
					}
					file := filepath.Join(dir, name)
					if missing && name == "a.txt" {
						if _, err := os.Stat(file); !os.IsNotExist(err) {
							t.Errorf("expected missing %s, stat error %v", file, err)
						}
					} else if got := string(archiveReadFile(t, file)); got != disk {
						t.Errorf("%s disk %q, want %q", file, got, disk)
					}
				}
			}
			verify(checkout, test.missing)
			if got := gitLine(checkout, append([]string{"ls-files", "-v", "--"}, names...)...); got != flags {
				t.Fatalf("flags after refusal %q, want %q", got, flags)
			}
			if test.sparse {
				git(checkout, "sparse-checkout", "disable")
			} else if test.missing {
				git(checkout, "checkout-index", "--ignore-skip-worktree-bits", "--", "a.txt")
			}
			for _, flag := range []string{"--no-skip-worktree", "--no-assume-unchanged"} {
				git(checkout, append([]string{"update-index", flag, "--"}, names...)...)
			}
			if status := gitLine(checkout, "status", "--short"); strings.Contains(status, "MD ") {
				t.Fatalf("unexpected deletion: %s", status)
			}
			verify(checkout, false)
			snapshot, err := CollectGitSnapshot(SystemGit{}, lab.source, spec)
			if err != nil {
				t.Fatal(err)
			}
			restored := cloneRepository(t, lab.directory, lab.origin, "restored")
			if err := RestoreGitSnapshot(SystemGit{}, restored, &snapshot); err != nil {
				t.Fatal(err)
			}
			verify(filepath.Join(restored, test.relative), false)
		})
	}
}

// Hard-won: #2348: the unstaged patch carried files the index does not hold. An import excludes untracked files, but HEAD holds these.
func TestOnlyTheUntrackedFilesCarryAFileRemovedFromTheIndex(t *testing.T) {
	t.Parallel()
	lab := removedLab(t, map[string]string{"file.txt": "old\n", ".env": "old\n", "deleted.txt": "old\n"}, func(checkout string) {
		git(checkout, "rm", "-q", "--cached", "file.txt", ".env", "deleted.txt")
		archiveWriteFile(t, filepath.Join(checkout, "file.txt"), []byte("new\n"))
		archiveWriteFile(t, filepath.Join(checkout, ".env"), []byte("SECRET=new\n"))
		if err := os.Remove(filepath.Join(checkout, "deleted.txt")); err != nil {
			t.Fatal(err)
		}
		archiveWriteFile(t, filepath.Join(checkout, "untracked.txt"), []byte("untracked\n"))
	})
	archiveWriteFile(t, filepath.Join(lab.source, ".git", "info", "exclude"), []byte(".env\n"))
	for _, test := range []struct {
		name           string
		untrackedFiles UntrackedFiles
		want           []string
	}{
		{"untracked files included", UntrackedFilesInclude, []string{".env", "file.txt", "untracked.txt"}},
		{"untracked files excluded", UntrackedFilesExclude, []string{".env", "file.txt"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			snapshot, err := CollectGitSnapshotWithProgress(SystemGit{}, lab.source, &GitCollectionSpec{
				ID: "repo", RelativeDestination: "repo", History: GitHistoryModeCloneFrom(lab.base),
			}, test.untrackedFiles, func(GitSnapshotProgress) error { return nil })
			if err != nil {
				t.Fatal(err)
			}
			destination := cloneRepository(t, t.TempDir(), lab.origin, "restored")
			if err := RestoreGitSnapshot(SystemGit{}, destination, &snapshot); err != nil {
				t.Fatal(err)
			}
			linked := snapshot.LinkedWorktrees[0]
			for _, checkout := range []struct {
				relative         string
				patch, untracked []byte
			}{{"", snapshot.UnstagedPatch, snapshot.UntrackedTar}, {"linked", linked.UnstagedPatch, linked.UntrackedTar}} {
				if len(checkout.patch) != 0 {
					t.Errorf("%q: the unstaged patch carries a file:\n%s", checkout.relative, checkout.patch)
				}
				if got := slices.Sorted(slices.Values(archiveTarEntryPaths(t, checkout.untracked))); !slices.Equal(got, test.want) {
					t.Errorf("%q: untracked files %q, want %q", checkout.relative, got, test.want)
				}
				for _, name := range test.want {
					requireSameFile(t, filepath.Join(lab.source, checkout.relative), filepath.Join(destination, checkout.relative), name)
				}
			}
		})
	}
}

func TestMoreFilesRemovedFromTheIndexThanFitOnACommandLineAreRestored(t *testing.T) {
	t.Parallel()
	files := map[string]string{}
	for index := range 800 {
		files[fmt.Sprintf("many/%04d-%s", index, strings.Repeat("p", 70))] = "old\n"
	}
	names := slices.Sorted(maps.Keys(files))
	lab := removedLab(t, files, func(checkout string) {
		git(checkout, "rm", "-rq", "--cached", "many")
		archiveWriteFile(t, filepath.Join(checkout, names[0]), []byte("new\n"))
		archiveWriteFile(t, filepath.Join(checkout, "many", "never-tracked"), []byte("ignored\n"))
		archiveWriteFile(t, filepath.Join(checkout, ".gitignore"), []byte("many\n"))
	})
	snapshot, err := CollectGitSnapshot(strictGit{}, lab.source, &GitCollectionSpec{
		ID: "repo", RelativeDestination: "repo", History: GitHistoryModeCloneFrom(lab.base),
	})
	if err != nil {
		t.Fatal(err)
	}
	for name, untracked := range map[string][]byte{"clone": snapshot.UntrackedTar, "linked": snapshot.LinkedWorktrees[0].UntrackedTar} {
		want := append([]string{".gitignore"}, names...)
		if got := slices.Sorted(slices.Values(archiveTarEntryPaths(t, untracked))); !slices.Equal(got, want) {
			t.Errorf("%s: %d untracked files, want %d", name, len(got), len(want))
		}
	}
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
// unstaged patches also create the untracked file at path. That capture stored
// the file's bytes on disk without Git's conversion, so line is what the file
// holds there, whatever core.autocrlf says.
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

	// The copies are compared in parts of 64 KiB.
	large := strings.Repeat("x", 200_000)
	for _, checkout := range []string{"", "linked"} {
		archiveWriteFile(t, filepath.Join(lab.source, checkout, "file.txt"), []byte(large+"a\n"))
	}
	if restored, err = restore("large", large+"a"); err != nil {
		t.Fatal(err)
	}
	requireSameRemovals(t, lab, restored, []string{"file.txt"})
	if _, err = restore("large-different", large+"b"); err == nil {
		t.Fatal("the restore took a large file for one that ends differently")
	}
	archiveAssertErrorContains(t, err, "refusing to overwrite restored untracked path")
}
