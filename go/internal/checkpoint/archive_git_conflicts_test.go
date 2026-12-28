package checkpoint

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// stageEntry is one index entry; an empty object removes the path.
type stageEntry struct {
	mode   string
	object string
	stage  int
	path   string
}

func recordIndexEntries(t testing.TB, repository string, entries []stageEntry) {
	t.Helper()
	var input strings.Builder
	for _, entry := range entries {
		if entry.object == "" {
			fmt.Fprintf(&input, "0 %s\t%s\x00", strings.Repeat("0", 40), entry.path)
			continue
		}
		fmt.Fprintf(&input, "%s %s %d\t%s\x00", entry.mode, entry.object, entry.stage, entry.path)
	}
	gitWithInput(t, repository, input.String(), "update-index", "-z", "--index-info")
}

// conflictPaths leaves each path unmerged with all three stages.
func conflictPaths(t testing.TB, repository string, paths ...string) {
	t.Helper()
	object := gitWithInput(t, repository, "stage\n", "hash-object", "-w", "--stdin")
	var entries []stageEntry
	for _, path := range paths {
		entries = append(entries, stageEntry{path: path})
		for stage := 1; stage <= 3; stage++ {
			entries = append(entries, stageEntry{"100644", object, stage, path})
		}
	}
	recordIndexEntries(t, repository, entries)
}

// conflictRoundTrip captures the lab's source through runner into a real
// archive and restores that into a fresh clone.
func conflictRoundTrip(t testing.TB, lab *operationLab, runner GitCommandRunner) (string, RepositorySnapshot) {
	t.Helper()
	snapshot, err := CollectGitSnapshot(runner, lab.source, &GitCollectionSpec{
		ID: "repo", RelativeDestination: "repo", History: GitHistoryModeCloneFrom(lab.base),
	})
	if err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(lab.directory, "checkpoint.hel.zip")
	archiveInput := input()
	archiveInput.Bundle.PrimaryRepository = "repo"
	archiveInput.Repositories = []RepositorySnapshot{snapshot}
	if _, err := WriteArchiveAtomic(archive, &archiveInput); err != nil {
		t.Fatal(err)
	}
	restored, _ := operationRestoreArchive(t, lab, archive, "restored")
	return restored, snapshot
}

// requireSameFile compares a path that is a regular file or missing.
func requireSameFile(t testing.TB, from string, to string, path string) {
	t.Helper()
	want, wantErr := os.ReadFile(filepath.Join(from, path))
	got, gotErr := os.ReadFile(filepath.Join(to, path))
	if wantErr != nil && !errors.Is(wantErr, fs.ErrNotExist) {
		t.Fatal(wantErr)
	}
	if !bytes.Equal(got, want) || errors.Is(gotErr, fs.ErrNotExist) != (wantErr != nil) {
		t.Fatalf("%s = %q (%v), want %q (%v)", path, got, gotErr, want, wantErr)
	}
}

func TestMoreConflictsThanFitOnACommandLineAreCapturedAndRestored(t *testing.T) {
	t.Parallel()
	lab := newOperationLab(t)
	linked := filepath.Join(lab.source, "linked")
	git(lab.source, "worktree", "add", "-q", "--detach", linked)
	// Their names also outgrow a 64 KiB pipe buffer.
	paths := make([]string, 800)
	for index := range paths {
		paths[index] = fmt.Sprintf("many/%04d-%s", index, strings.Repeat("p", 70))
	}
	for _, checkout := range []string{lab.source, linked} {
		if err := os.MkdirAll(filepath.Join(checkout, "many"), 0o777); err != nil {
			t.Fatal(err)
		}
		for index, path := range paths {
			if index%5 != 0 {
				archiveWriteFile(t, filepath.Join(checkout, path), []byte(fmt.Sprintf("<<<<<<< %s %d\n", filepath.Base(checkout), index)))
			}
		}
		conflictPaths(t, checkout, paths...)
		operationUnrelatedWork(t, checkout)
	}

	restored, snapshot := conflictRoundTrip(t, lab, strictGit{})
	if len(snapshot.LinkedWorktrees) != 1 {
		t.Fatalf("captured %d linked worktrees", len(snapshot.LinkedWorktrees))
	}
	for _, operation := range []*core.SavedGitOperation{
		snapshot.Metadata.GitOperation, snapshot.LinkedWorktrees[0].Metadata.GitOperation,
	} {
		if operation == nil || len(operation.Unmerged) != 3*len(paths) {
			t.Fatalf("captured operation %+v", operation)
		}
	}
	for _, relative := range []string{"", "linked"} {
		from, to := filepath.Join(lab.source, relative), filepath.Join(restored, relative)
		if staged := gitLine(to, "diff", "--cached", "--name-only"); staged != "c.txt" {
			t.Fatalf("staged paths %q", staged)
		}
		for _, path := range slices.Concat([]string{"c.txt", "d.txt", "notes/untracked.txt"}, paths) {
			requireSameFile(t, from, to, path)
		}
	}
}

// requirePatchesWithout checks that a capture's patches are the ones Git
// makes when its arguments name the paths to leave out.
func requirePatchesWithout(t testing.TB, lab *operationLab, paths ...string) {
	t.Helper()
	excluded := []string{"--"}
	for _, path := range paths {
		excluded = append(excluded, ":(exclude,literal)"+path)
	}
	staged := git(lab.source, append([]string{"-c", "diff.renames=true", "diff", "--binary", "--cached"}, excluded...)...)
	unstaged := git(lab.source, append([]string{"diff", "--binary", "--no-renames"}, excluded...)...)
	if len(staged) == 0 || len(unstaged) == 0 {
		t.Fatalf("nothing to compare: staged %q, unstaged %q", staged, unstaged)
	}
	snapshot := operationCapture(t, lab.source, lab.base)
	if !bytes.Equal(snapshot.StagedPatch, staged) {
		t.Fatalf("staged patch:\n%s\nwant:\n%s", snapshot.StagedPatch, staged)
	}
	if !bytes.Equal(snapshot.UnstagedPatch, unstaged) {
		t.Fatalf("unstaged patch:\n%s\nwant:\n%s", snapshot.UnstagedPatch, unstaged)
	}
}

func TestPatchesLeaveOutEveryKindOfConflict(t *testing.T) {
	t.Parallel()
	lab := newOperationLab(t)
	// requirePatchesWithout compares raw-worktree capture output against plain
	// `git diff`; clone without CRLF conversion so a staged rename does not
	// carry a CRLF-only unstaged diff.
	lab.source = cloneWithoutConversion(t, lab.directory, lab.origin, "source-lf")
	object := func(contents string) string {
		return gitWithInput(t, lab.source, contents, "hash-object", "-w", "--stdin")
	}
	commit := gitLine(lab.source, "rev-parse", "HEAD")
	kinds := map[string]func(side int) (string, string){
		"text": func(side int) (string, string) {
			return "100644", object(fmt.Sprintf("%sside %d\n", operationABase, side))
		},
		"mode": func(side int) (string, string) {
			return []string{"100644", "100755", "100644"}[side-1], object(operationABase)
		},
		"symlink":  func(side int) (string, string) { return "120000", object(fmt.Sprintf("target%d", side)) },
		"binary":   func(side int) (string, string) { return "100644", object(fmt.Sprintf("\x00\x01\xff%d", side)) },
		"gitlink":  func(int) (string, string) { return "160000", commit },
		"type":     func(side int) (string, string) { return []string{"100644", "120000", "100644"}[side-1], object("x") },
		" żółć 日本": func(side int) (string, string) { return "100644", object(fmt.Sprintf("%d\n", side)) },
	}
	if runtime.GOOS != "windows" {
		// Git for Windows refuses these characters in a path. Git changes a
		// name with a line feed or a last carriage return when it reads it
		// from a line.
		for _, name := range []string{"[x]*?\\\"", "line\nfeed", "return\r", "return\rinside", "space "} {
			kinds[name] = kinds["text"]
		}
	}
	codes := map[string][]int{"DD": {1}, "AU": {2}, "UA": {3}, "UD": {1, 2}, "DU": {1, 3}, "AA": {2, 3}, "UU": {1, 2, 3}}
	var committed, conflicts []stageEntry
	var paths []string
	for _, code := range gitSortedKeys(codes) {
		for _, kind := range gitSortedKeys(kinds) {
			for _, inHead := range []bool{true, false} {
				path := fmt.Sprintf("%s-%v-%s", code, inHead, kind)
				paths = append(paths, path)
				if inHead {
					mode, id := kinds[kind](2)
					committed = append(committed, stageEntry{mode, id, 0, path})
				}
				conflicts = append(conflicts, stageEntry{path: path})
				for _, stage := range codes[code] {
					mode, id := kinds[kind](stage)
					conflicts = append(conflicts, stageEntry{mode, id, stage, path})
				}
			}
		}
	}
	recordIndexEntries(t, lab.source, committed)
	if err := os.Mkdir(filepath.Join(lab.source, "foo"), 0o777); err != nil {
		t.Fatal(err)
	}
	archiveWriteFile(t, filepath.Join(lab.source, "foo", "bar"), []byte("bar\n"))
	operationStepOK(t, lab.source, "add", "foo/bar")
	operationStepOK(t, lab.source, "commit", "-qm", "ours")
	for index, path := range paths {
		if index%3 != 0 {
			archiveWriteFile(t, filepath.Join(lab.source, path), []byte("<<<<<<<\n"))
		}
	}
	recordIndexEntries(t, lab.source, conflicts)
	// A conflicted file where HEAD has a directory.
	operationStepOK(t, lab.source, "rm", "-rq", "foo")
	conflictPaths(t, lab.source, "foo")
	paths = append(paths, "foo")
	operationStepOK(t, lab.source, "mv", "b.txt", "renamed.txt")
	operationStepOK(t, lab.source, "rm", "-q", "e.txt")
	// With diff.renames=copies, Git could take a conflicted path for the
	// source of this file.
	archiveWriteFile(t, filepath.Join(lab.source, "copy.txt"), []byte(operationABase+"side 2\ncopied\n"))
	operationStepOK(t, lab.source, "add", "copy.txt")
	operationUnrelatedWork(t, lab.source)
	for _, renames := range []string{"true", "copies"} {
		operationStepOK(t, lab.source, "config", "diff.renames", renames)
		requirePatchesWithout(t, lab, paths...)
	}
}

func TestPatchesLeaveOutAConflictWhoseNameDoesNotFitOnALine(t *testing.T) {
	t.Parallel()
	lab := newOperationLab(t)
	path := "line\nfeed"
	if runtime.GOOS == "windows" {
		// Every name Windows allows fits.
		path = "one line"
	}
	conflictPaths(t, lab.source, path)
	operationUnrelatedWork(t, lab.source)
	requirePatchesWithout(t, lab, path)
}

// statusExcept is what Git reports about every path of a checkout but the
// named unmerged ones, whose conflicts a restore does not make again.
func statusExcept(checkout string, unmerged ...string) string {
	var state strings.Builder
	for _, line := range strings.Split(string(git(checkout, "status", "--porcelain=v1", "-uall", "-z")), "\x00") {
		if len(line) > 3 && !slices.Contains(unmerged, line[3:]) {
			state.WriteString(line + "\n")
		}
	}
	return state.String()
}

// Hard-won: #2327: a restore refused to put a conflicted file where HEAD holds a directory.
func TestAConflictedFileReplacesADirectoryOfHead(t *testing.T) {
	t.Parallel()
	module := strings.Repeat("a", 40)
	unmerged := []string{"foo", "gone", "became-dir/bar"}
	lab := removedLab(t, map[string]string{
		"foo/bar": "bar\n", "foo/deep/er/baz": "baz\n", "gone/bar": "bar\n", "foobar": "beside\n", "kept/bar": "kept\n",
		"became-dir": "file\n", "both.txt": "both\n",
	}, func(checkout string) {
		// A submodule below the path that the conflicted file takes.
		git(checkout, "update-index", "--add", "--cacheinfo", "160000,"+module+",foo/module")
		git(checkout, "commit", "-qm", "module")
		git(checkout, "rm", "-rqf", "--cached", "foo", "gone", "became-dir")
		for _, name := range []string{"foo", "gone", "became-dir"} {
			if err := os.RemoveAll(filepath.Join(checkout, name)); err != nil {
				t.Fatal(err)
			}
		}
		conflictPaths(t, checkout, unmerged...)
		removedTestFile(t, filepath.Join(checkout, "foo"), "<<<<<<<\r\nfoo\n")
		removedTestFile(t, filepath.Join(checkout, "became-dir/bar"), "<<<<<<<\n")
		// Edits to other paths, which must stay.
		archiveWriteFile(t, filepath.Join(checkout, "both.txt"), []byte("staged\r\n"))
		git(checkout, "add", "both.txt")
		archiveWriteFile(t, filepath.Join(checkout, "both.txt"), []byte("staged\r\nunstaged\n"))
		archiveWriteFile(t, filepath.Join(checkout, "kept/bar"), []byte("changed\n"))
	})
	restored, _ := conflictRoundTrip(t, lab, strictGit{})
	for _, relative := range []string{"", "linked"} {
		from, to := filepath.Join(lab.source, relative), filepath.Join(restored, relative)
		if got, want := statusExcept(to, unmerged...), statusExcept(from, unmerged...); got != want {
			t.Errorf("%q: status\n%s\nwant\n%s", relative, got, want)
		}
		// gone has no file on either side.
		for _, name := range append([]string{"foobar", "kept/bar", "both.txt"}, unmerged...) {
			requireSameFile(t, from, to, name)
		}
	}
}

// Hard-won: #2387: the capture failed when a file had taken the place of a directory above a conflicted path.
func TestAFileReplacesTheDirectoryOfAConflictedPath(t *testing.T) {
	t.Parallel()
	// Each conflicted path is below a file on disk.
	files := []string{"both", "deleted-by-us", "deleted-by-them", "deep", "was-file", "tracked"}
	unmerged := []string{"both/bar", "deleted-by-us/bar", "deleted-by-them/bar", "deep/er/est/bar", "was-file/bar", "tracked/bar"}
	stages := map[string][]int{"deleted-by-us/bar": {1, 3}, "deleted-by-them/bar": {1, 2}}
	lab := removedLab(t, map[string]string{
		"both/bar": "bar\n", "both/other/baz": "baz\n", "deleted-by-us/other": "other\n", "deleted-by-them/bar": "bar\n",
		"deep/er/est/bar": "bar\n", "was-file": "file\n", "tracked": "file\n", "kept/bar": "kept\n",
	}, func(checkout string) {
		git(checkout, "rm", "-q", "--cached", "was-file")
		conflictPaths(t, checkout, unmerged...)
		object := gitLine(checkout, "rev-parse", "HEAD:both/bar")
		var entries []stageEntry
		for path, present := range stages {
			entries = append(entries, stageEntry{path: path})
			for _, stage := range present {
				entries = append(entries, stageEntry{"100644", object, stage, path})
			}
		}
		recordIndexEntries(t, checkout, entries)
		for _, name := range files {
			if err := os.RemoveAll(filepath.Join(checkout, name)); err != nil {
				t.Fatal(err)
			}
			archiveWriteFile(t, filepath.Join(checkout, name), []byte(name+" is a file\r\nnow\n"))
		}
		archiveWriteFile(t, filepath.Join(checkout, "kept/bar"), []byte("changed\n"))
	})
	restored, _ := conflictRoundTrip(t, lab, strictGit{})
	for _, relative := range []string{"", "linked"} {
		from, to := filepath.Join(lab.source, relative), filepath.Join(restored, relative)
		if got, want := statusExcept(to, unmerged...), statusExcept(from, unmerged...); got != want {
			t.Errorf("%q: status\n%s\nwant\n%s", relative, got, want)
		}
		for _, name := range append([]string{"kept/bar"}, files...) {
			requireSameFile(t, from, to, name)
		}
	}
}

// Hard-won: #2317: a restore refused the empty directory that the checkout makes for a conflicted submodule.
func TestAConflictedSubmoduleThatIsNoDirectoryIsRestored(t *testing.T) {
	t.Parallel()
	unmerged := []string{"missing", "replaced"}
	lab := removedLab(t, map[string]string{"plain.txt": "plain\n"}, func(checkout string) {
		var committed, conflicts []stageEntry
		for _, path := range unmerged {
			committed = append(committed, stageEntry{"160000", strings.Repeat("2", 40), 0, path})
			conflicts = append(conflicts, stageEntry{path: path})
			for stage := 1; stage <= 3; stage++ {
				conflicts = append(conflicts, stageEntry{"160000", strings.Repeat(fmt.Sprint(stage), 40), stage, path})
			}
		}
		recordIndexEntries(t, checkout, committed)
		git(checkout, "commit", "-qm", "submodules")
		recordIndexEntries(t, checkout, conflicts)
		archiveWriteFile(t, filepath.Join(checkout, "replaced"), []byte("a file\n"))
		archiveWriteFile(t, filepath.Join(checkout, "plain.txt"), []byte("changed\n"))
	})
	restored, _ := conflictRoundTrip(t, lab, strictGit{})
	for _, relative := range []string{"", "linked"} {
		from, to := filepath.Join(lab.source, relative), filepath.Join(restored, relative)
		if got, want := statusExcept(to, unmerged...), statusExcept(from, unmerged...); got != want {
			t.Errorf("%q: status\n%s\nwant\n%s", relative, got, want)
		}
		for _, path := range append([]string{"plain.txt"}, unmerged...) {
			requireSameFile(t, from, to, path)
		}
	}
}

// Hard-won: #2477: the capture refused a directory that had replaced a conflicted file, and failed on one that had replaced a staged edit.
func TestADirectoryReplacesAConflictedFile(t *testing.T) {
	t.Parallel()
	unmerged := []string{"both", "deleted-by-us", "empty", "link"}
	lab := removedLab(t, map[string]string{"both": "both\n", "empty": "empty\n", "staged": "staged\n", "kept": "kept\n"}, func(checkout string) {
		conflictPaths(t, checkout, unmerged...)
		object := gitLine(checkout, "rev-parse", "HEAD:both")
		recordIndexEntries(t, checkout, []stageEntry{
			{path: "deleted-by-us"}, {"100644", object, 1, "deleted-by-us"}, {"100644", object, 3, "deleted-by-us"},
			{path: "link"}, {"120000", object, 1, "link"}, {"120000", object, 2, "link"}, {"120000", object, 3, "link"},
		})
		archiveWriteFile(t, filepath.Join(checkout, "staged"), []byte("edited\n"))
		git(checkout, "add", "staged")
		for _, name := range append([]string{"staged"}, unmerged...) {
			if err := os.RemoveAll(filepath.Join(checkout, name)); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(filepath.Join(checkout, name), 0o777); err != nil {
				t.Fatal(err)
			}
			if name != "empty" {
				removedTestFile(t, filepath.Join(checkout, name, "deep", "new"), "new\r\nin "+name+"\n")
			}
		}
		archiveWriteFile(t, filepath.Join(checkout, "kept"), []byte("changed\n"))
	})
	restored, _ := conflictRoundTrip(t, lab, strictGit{})
	for _, relative := range []string{"", "linked"} {
		from, to := filepath.Join(lab.source, relative), filepath.Join(restored, relative)
		if got, want := statusExcept(to, unmerged...), statusExcept(from, unmerged...); got != want {
			t.Errorf("%q: status\n%s\nwant\n%s", relative, got, want)
		}
		for _, name := range []string{"both/deep/new", "deleted-by-us/deep/new", "link/deep/new", "staged/deep/new", "kept"} {
			requireSameFile(t, from, to, name)
		}
		// Git does not record an empty directory, and the file must not return.
		if _, err := os.Lstat(filepath.Join(to, "empty")); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%q: empty was restored (%v)", relative, err)
		}
	}
}

// The files in such a directory can be unsaved, and nothing else would carry
// or name them (#2317).
func TestAConflictedPathWhoseDirectoryWouldLoseFilesIsRefused(t *testing.T) {
	t.Parallel()
	for name, prepare := range map[string]func(checkout string){
		"submodule on one side": func(checkout string) {
			object := gitLine(checkout, "rev-parse", "HEAD:file")
			recordIndexEntries(t, checkout, []stageEntry{
				{path: "file"}, {"100644", object, 2, "file"}, {"160000", strings.Repeat("3", 40), 3, "file"},
			})
		},
		"repository": func(checkout string) {
			conflictPaths(t, checkout, "file")
			git(filepath.Join(checkout, "file"), "init", "-q")
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			lab := removedLab(t, map[string]string{"file": "file\n"}, func(string) {})
			replaceWithDirectory(lab.source, "file")
			prepare(lab.source)
			_, err := CollectGitSnapshot(strictGit{}, lab.source, &GitCollectionSpec{
				ID: "repo", RelativeDestination: "repo", History: GitHistoryModeCloneFrom(lab.base),
			})
			if err == nil {
				t.Fatal("the capture passed over the directory")
			}
			archiveAssertErrorContains(t, err, "unsupported conflicted directory")
		})
	}
}

// Without `--`, Git refuses a revision that is also the name of a file.
func TestAnArchiveOfACheckoutWithFilesNamedLikeRevisions(t *testing.T) {
	t.Parallel()
	for _, head := range []string{"HEAD", "HEAD/nested"} {
		for name, unmerged := range map[string][]string{"no conflict": nil, "another file in conflict": {"both"}, "all in conflict": {"both", head}} {
			t.Run(head+"/"+name, func(t *testing.T) {
				t.Parallel()
				files := map[string]string{}
				for _, file := range []string{head, "refs/stash", "both", "staged", "kept"} {
					files[file] = file + "\n"
				}
				lab := removedLab(t, files, func(checkout string) {
					archiveWriteFile(t, filepath.Join(checkout, "kept"), []byte("stashed\n"))
					git(checkout, "stash", "push", "-q", "-m", "saved")
					for file := range files {
						archiveWriteFile(t, filepath.Join(checkout, file), []byte("edited\r\n"+file+"\n"))
					}
					git(checkout, "add", "staged")
					if len(unmerged) > 0 {
						conflictPaths(t, checkout, unmerged...)
					}
				})
				restored, _ := conflictRoundTrip(t, lab, strictGit{})
				if got, want := gitLine(restored, "stash", "list"), gitLine(lab.source, "stash", "list"); got != want {
					t.Errorf("stashes\n%s\nwant\n%s", got, want)
				}
				for _, relative := range []string{"", "linked"} {
					from, to := filepath.Join(lab.source, relative), filepath.Join(restored, relative)
					if got, want := statusExcept(to, unmerged...), statusExcept(from, unmerged...); got != want {
						t.Errorf("%q: status\n%s\nwant\n%s", relative, got, want)
					}
					for file := range files {
						requireSameFile(t, from, to, file)
					}
				}
			})
		}
	}
}

// Mutate the live checkout after Git has answered a particular capture read.
type mutateAfterGit struct {
	checkout        string
	argument        string
	mutate          func()
	once            sync.Once
	beforeUntracked <-chan struct{}
	context         context.Context
}

func (g *mutateAfterGit) Run(repository string, command *GitCommand) (GitOutput, error) {
	if g.beforeUntracked != nil && slices.Contains(command.Arguments, "--others") {
		select {
		case <-g.beforeUntracked:
		case <-g.context.Done():
			return GitOutput{}, errors.New("untracked scan never saw the index tree written")
		}
	}
	out, err := strictGit{}.Run(repository, command)
	if err == nil && filepath.Base(repository) == filepath.Base(g.checkout) && slices.Contains(command.Arguments, g.argument) {
		g.once.Do(g.mutate)
	}
	return out, err
}

// Hard-won: #2316. Once the operation has saved f, a second read of
// the live index could archive f twice or lose a newly staged child.
func TestCloneCaptureConflictDuringIndexChange(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, relative string
		child, stage   bool
	}{
		{"removed from index", "", false, false},
		{"untracked child", "", true, false},
		{"staged child", "", true, true},
		{"linked staged child", "linked", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			lab := newOperationLab(t)
			source := filepath.Join(lab.source, tc.relative)
			if tc.relative != "" {
				git(lab.source, "worktree", "add", "-q", "--detach", source)
			}
			file := filepath.Join(source, "f")
			archiveWriteFile(t, file, []byte("conflict bytes\n"))
			conflictPaths(t, source, "f")
			// Switch after reading the conflict stages, before scanning untracked files.
			runner := &mutateAfterGit{checkout: source, argument: "--batch-check=%(objectname) %(objecttype)", mutate: func() {
				git(source, "rm", "--cached", "-f", "f")
				if tc.child {
					if err := os.Remove(file); err != nil {
						t.Fatal(err)
					}
					if err := os.Mkdir(file, 0o755); err != nil {
						t.Fatal(err)
					}
					archiveWriteFile(t, filepath.Join(file, "child"), []byte("child bytes\n"))
					if tc.stage {
						git(source, "add", "f/child")
					}
				}
			}}
			root, snapshot := conflictRoundTrip(t, lab, runner)
			operation := snapshot.Metadata.GitOperation
			if tc.relative != "" {
				operation = snapshot.LinkedWorktrees[0].Metadata.GitOperation
			}
			if operation == nil || len(operation.Unmerged) != 3 || operation.Unmerged[0].Path != "f" {
				t.Fatalf("saved conflict: %+v", operation)
			}
			if got := gitLine(source, "ls-files", "--unmerged"); got != "" {
				t.Fatalf("mutation did not run: %s", got)
			}
			restore := filepath.Join(root, tc.relative)
			path := "f"
			if tc.child {
				path = "f/child"
			}
			requireSameFile(t, source, restore, path)
			if got := gitLine(restore, "ls-files", "--others", "--exclude-standard", "--", "f"); got != path {
				t.Fatalf("untracked paths %q, want %q", got, path)
			}
		})
	}
}

func TestCloneCaptureHeadMovesAfterReadingIndex(t *testing.T) {
	t.Parallel()
	lab := newOperationLab(t)
	// Git 2.45 introduced reftable. Exercise that backend when available.
	if version, known := core.ParseGitVersion(gitLine(lab.source, "version")); known && slices.Compare(version[:], []uint32{2, 45, 0}) >= 0 {
		lab.source = cloneRepository(t, lab.directory, lab.origin, "reftable", "--ref-format=reftable")
	}
	branch := gitLine(lab.source, "symbolic-ref", "HEAD")
	git(lab.source, "checkout", "--detach")
	head := operationCommitChanges(t, lab.source, "detached", []operationChange{{"a.txt", someText("detached\n")}})
	archiveWriteFile(t, filepath.Join(lab.source, "a.txt"), []byte("staged\n"))
	git(lab.source, "add", "a.txt")
	archiveWriteFile(t, filepath.Join(lab.source, "a.txt"), []byte("working\n"))
	runner := &mutateAfterGit{checkout: lab.source, argument: "--unmerged", mutate: func() {
		git(lab.source, "symbolic-ref", "HEAD", branch)
	}}
	restore, snapshot := conflictRoundTrip(t, lab, runner)
	if _, err := CheckpointBundlePrerequisites(&CheckpointRepositoryBundle{
		Metadata: snapshot.Metadata, CommittedBundle: snapshot.CommittedBundle,
	}); err != nil {
		t.Fatal(err)
	}
	if got := gitLine(lab.source, "rev-parse", "HEAD"); got != lab.base {
		t.Fatal("HEAD mutation did not run")
	}
	if got := gitLine(restore, "rev-parse", "HEAD"); got != head {
		t.Fatalf("HEAD %s, want %s", got, head)
	}
	if got := gitLine(restore, "show", ":a.txt"); got != "staged" {
		t.Fatalf("index holds %q", got)
	}
	requireSameFile(t, lab.source, restore, "a.txt")
}

func TestCloneCaptureFileStagedAfterReadingIndex(t *testing.T) {
	t.Parallel()
	lab := newOperationLab(t)
	archiveWriteFile(t, filepath.Join(lab.source, "new"), []byte("new bytes\n"))
	// Hold the parallel untracked scan until the live index differs from the scratch index.
	added := make(chan struct{})
	runner := &mutateAfterGit{checkout: lab.source, argument: "write-tree", beforeUntracked: added, context: t.Context(), mutate: func() {
		defer close(added)
		git(lab.source, "add", "new")
	}}
	restore, _ := conflictRoundTrip(t, lab, runner)
	if got := gitLine(lab.source, "ls-files", "new"); got != "new" {
		t.Fatal("git add did not run")
	}
	requireSameFile(t, lab.source, restore, "new")
	if got := gitLine(restore, "ls-files", "--others", "--exclude-standard", "new"); got != "new" {
		t.Fatalf("untracked paths %q", got)
	}
}

// Git parses .gitmodules as configuration unless the index still records
// its unmerged stages. Building the unstaged tree must not clear those
// stages for any other reader.
func TestCloneCaptureConflictedGitmodules(t *testing.T) {
	t.Parallel()
	lab := newOperationLab(t)
	conflictPaths(t, lab.source, ".gitmodules")
	archiveWriteFile(t, filepath.Join(lab.source, ".gitmodules"), []byte("<<<<<<< ours\n=======\n>>>>>>> theirs\n"))
	archiveWriteFile(t, filepath.Join(lab.source, "a.txt"), []byte("edit\n"))
	restore, _ := conflictRoundTrip(t, lab, strictGit{})
	requireSameFile(t, lab.source, restore, ".gitmodules")
	requireSameFile(t, lab.source, restore, "a.txt")
}
