package checkpoint

import (
	"archive/tar"
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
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
	restored, snapshot, _ := conflictRoundTripNotices(t, lab, runner)
	return restored, snapshot
}

// conflictRoundTripNotices is conflictRoundTrip with the notices of the
// restore.
func conflictRoundTripNotices(t testing.TB, lab *operationLab, runner GitCommandRunner) (string, RepositorySnapshot, []string) {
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
	restored, notices := operationRestoreArchive(t, lab, archive, "restored")
	return restored, snapshot, notices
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
	// `git diff`; clone without CRLF conversion so a staged rename on Git for
	// Windows (core.autocrlf=true) does not carry a CRLF-only unstaged diff.
	source := filepath.Join(lab.directory, "source-lf")
	git(lab.directory, "-c", "core.autocrlf=false", "clone", "-q", "-c", "core.autocrlf=false", lab.origin, source)
	git(source, "config", "user.name", "Hel Test")
	git(source, "config", "user.email", "hel@example.test")
	lab.source = source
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

// submoduleConflicts merges two histories that disagree about a submodule in
// every way Git stops at, then gives each submodule they both moved another
// state on disk.
func submoduleConflicts(t *testing.T, checkout string, library string) {
	t.Helper()
	gitlink := func(revision string) stageEntry {
		return stageEntry{mode: "160000", object: gitLine(library, "rev-parse", revision)}
	}
	file := func(contents string) stageEntry {
		return stageEntry{mode: "100644", object: gitWithInput(t, checkout, contents, "hash-object", "-w", "--stdin")}
	}
	none := stageEntry{}
	moved := [3]stageEntry{gitlink("HEAD~2"), gitlink("HEAD~1"), gitlink("HEAD")}
	sides := map[string][3]stageEntry{ // base, ours, theirs
		"empty": moved, "checked-out": moved, "missing": moved, "replaced": moved,
		"deleted-by-us":   {moved[0], none, moved[2]},
		"deleted-by-them": {moved[0], moved[1], none},
		"file-of-ours":    {none, file("ours\n"), moved[1]},
		"file-of-theirs":  {none, moved[1], file("theirs\n")},
		"file-became":     {file("base\n"), file("ours\n"), moved[1]},
		"dir-of-ours/a":   {file("base\n"), file("ours\n"), none},
		"dir-of-ours":     {none, none, moved[1]},
		"dir-of-theirs/a": {file("base\n"), none, file("theirs\n")},
		"dir-of-theirs":   {none, moved[1], none},
	}
	var modules strings.Builder
	for _, path := range gitSortedKeys(sides) {
		fmt.Fprintf(&modules, "[submodule %q]\n\tpath = %s\n\turl = ../library\n", path, path)
	}
	var commits [3]string
	for _, side := range []int{0, 2, 1} {
		if side != 0 {
			git(checkout, "checkout", "-qf", "--detach", commits[0])
		}
		removed := []stageEntry{}
		added := []stageEntry{{"100644", file(modules.String()).object, 0, ".gitmodules"}}
		for _, path := range gitSortedKeys(sides) {
			entry := sides[path][side]
			entry.path = path
			if removed = append(removed, stageEntry{path: path}); entry != removed[len(removed)-1] {
				added = append(added, entry)
			}
		}
		recordIndexEntries(t, checkout, slices.Concat(removed, added))
		git(checkout, "commit", "-qm", "side", "--allow-empty")
		commits[side] = gitLine(checkout, "rev-parse", "HEAD")
	}
	for path := range sides {
		if err := os.RemoveAll(filepath.Join(checkout, path)); err != nil {
			t.Fatal(err)
		}
	}
	git(checkout, "reset", "-q", "--hard")
	operationStepStops(t, checkout, "merge", commits[2])
	for _, path := range []string{"checked-out", "missing", "replaced"} {
		if err := os.Remove(filepath.Join(checkout, path)); err != nil {
			t.Fatal(err)
		}
	}
	git(checkout, "clone", "-q", library, "checked-out")
	archiveWriteFile(t, filepath.Join(checkout, "replaced"), []byte("a file\n"))
}

// unmergedPathsOf lists the unmerged paths of a checkout, each once.
func unmergedPathsOf(checkout string) []string {
	return slices.Compact(nulRecords(git(checkout, "diff", "--name-only", "--diff-filter=U", "-z")))
}

// Hard-won: #2317: a capture refused the directory of a conflicted submodule.
func TestConflictedSubmodulesAreCapturedAndRestored(t *testing.T) {
	t.Parallel()
	library := filepath.Join(t.TempDir(), "library")
	initializeRepository(t, library)
	for _, contents := range []string{"0\n", "1\n", "2\n"} {
		archiveWriteFile(t, filepath.Join(library, "file"), []byte(contents))
		git(library, "add", "file")
		git(library, "commit", "-qm", "library")
	}
	lab := removedLab(t, map[string]string{"plain.txt": "plain\n"}, func(checkout string) {
		submoduleConflicts(t, checkout, library)
	})
	if err := rejectDirtySubmodules(SystemGit{}, lab.source); err != nil {
		t.Fatal(err)
	}
	restored, _, notices := conflictRoundTripNotices(t, lab, strictGit{})
	if len(notices) != 2 {
		t.Fatalf("notices %q", notices)
	}
	for index, relative := range []string{"", "linked"} {
		from, to := filepath.Join(lab.source, relative), filepath.Join(restored, relative)
		unmerged := unmergedPathsOf(from)
		// Git records a submodule and the file or directory in its way at two
		// paths, so there are more paths than conflicts.
		if len(unmerged) < 13 {
			t.Fatalf("%q: unmerged paths %q", relative, unmerged)
		}
		if got, want := statusExcept(to, unmerged...), statusExcept(from, unmerged...); got != want {
			t.Errorf("%q: status\n%s\nwant\n%s", relative, got, want)
		}
		files, submodules, found := strings.Cut(notices[index], "; the archive does not hold the files or checked-out commits of these conflicted submodules: ")
		if !found {
			t.Fatalf("%q: notice %s", relative, notices[index])
		}
		_, files, _ = strings.Cut(files, ": ")
		for _, path := range unmerged {
			info, err := os.Lstat(filepath.Join(from, path))
			submodule := err == nil && info.IsDir()
			if slices.Contains(strings.Split(submodules, ", "), path) != submodule || slices.Contains(strings.Split(files, ", "), path) == submodule {
				t.Errorf("%q: %s in notice %s", relative, path, notices[index])
			}
			if !submodule {
				requireSameFile(t, from, to, path)
				continue
			}
			// The checkpoint does not carry what a submodule holds.
			if entries, err := os.ReadDir(filepath.Join(to, path)); err != nil || len(entries) != 0 {
				t.Errorf("%q: submodule directory %s holds %v (%v)", relative, path, entries, err)
			}
		}
	}
}

func TestACaptureRefusesUnsavedWorkInAConflictedSubmoduleWithoutARegistration(t *testing.T) {
	t.Parallel()
	lab := newOperationLab(t)
	library := filepath.Join(lab.directory, "library")
	initializeRepository(t, library)
	for _, contents := range []string{"0\n", "1\n"} {
		archiveWriteFile(t, filepath.Join(library, "file"), []byte(contents))
		git(library, "add", "file")
		git(library, "commit", "-qm", "library")
	}
	add := func(revision string) {
		archiveWriteFile(t, filepath.Join(lab.source, ".gitmodules"), []byte("[submodule \"sub\"]\n\tpath = sub\n\turl = ../library\n"))
		git(lab.source, "add", ".gitmodules")
		git(lab.source, "update-index", "--add", "--cacheinfo", "160000,"+gitLine(library, "rev-parse", revision)+",sub")
	}
	// They move the submodule. We remove it with its registration, which
	// leaves its checkout on disk.
	add("HEAD~1")
	git(lab.source, "commit", "-qm", "base")
	add("HEAD")
	git(lab.source, "commit", "-qm", "theirs")
	theirs := gitLine(lab.source, "rev-parse", "HEAD")
	git(lab.source, "reset", "-q", "--hard", "HEAD~1")
	git(lab.source, "rm", "-q", "--cached", "sub")
	git(lab.source, "rm", "-q", ".gitmodules")
	git(lab.source, "commit", "-qm", "ours")
	git(lab.source, "clone", "-q", library, "sub")
	operationStepStops(t, lab.source, "merge", theirs)

	capture := func() error {
		_, err := collectCheckpointRepositories(lab.directory, []CheckpointRepositorySpec{{
			ID: "source", RelativeDestination: "source",
			Capture: CheckpointRepositoryCapture{Mode: CheckpointRepositoryCaptureManagedClone, BaseCommit: lab.base},
		}}, SystemGit{}, t.TempDir())
		return err
	}
	if err := capture(); err != nil {
		t.Fatalf("a clean checkout was refused: %v", err)
	}
	archiveWriteFile(t, filepath.Join(lab.source, "sub", "unsaved.txt"), []byte("work\n"))
	if err := capture(); err == nil || !strings.Contains(err.Error(), "submodule sub has uncommitted changes") {
		t.Fatalf("error %v", err)
	}
}

func TestACaptureRefusesAConflictedDirectoryWhoseFilesItWouldLose(t *testing.T) {
	t.Parallel()
	lab := newOperationLab(t)
	object := gitWithInput(t, lab.source, "stage\n", "hash-object", "-w", "--stdin")
	for name, test := range map[string]struct {
		mode string
		want string
	}{
		"submodule": {"160000", "is not checked out, but its directory holds files"},
		"plain":     {"100644", "it is a directory, and the conflict is not about a submodule"},
	} {
		recordIndexEntries(t, lab.source, []stageEntry{{"100644", object, 2, name}, {test.mode, object, 3, name}})
		removedTestFile(t, filepath.Join(lab.source, name, "work.txt"), "work\n")
		_, err := CollectGitSnapshot(SystemGit{}, lab.source, &GitCollectionSpec{
			ID: "repo", RelativeDestination: "repo", History: GitHistoryModeCloneFrom(lab.base),
		})
		if err == nil || !strings.Contains(err.Error(), test.want) || !strings.Contains(err.Error(), name) {
			t.Errorf("%s: error %v, want %q", name, err, test.want)
		}
		recordIndexEntries(t, lab.source, []stageEntry{{path: name}})
	}
}

func TestAConflictedDirectoryEntryStaysInsideTheCheckout(t *testing.T) {
	t.Parallel()
	parent := t.TempDir()
	checkout, outside := filepath.Join(parent, "checkout"), filepath.Join(parent, "outside")
	for _, directory := range []string{checkout, outside} {
		if err := os.Mkdir(directory, 0o777); err != nil {
			t.Fatal(err)
		}
	}
	names := []string{"../outside/sub", filepath.ToSlash(outside) + "/sub", ".git/sub"}
	if err := os.Symlink(outside, filepath.Join(checkout, "link")); err == nil {
		names = append(names, "link/sub")
	} else if runtime.GOOS != "windows" {
		t.Fatal(err)
	}
	for _, name := range names {
		var archive bytes.Buffer
		builder := tar.NewWriter(&archive)
		if err := builder.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: name, Mode: 0o755}); err != nil {
			t.Fatal(err)
		}
		if err := builder.Close(); err != nil {
			t.Fatal(err)
		}
		if err := restoreWorktreeTar(checkout, archive.Bytes(), worktreeTarConflicted); err == nil {
			t.Errorf("the directory entry %s was restored", name)
		}
	}
	for directory, want := range map[string]int{checkout: len(names) - 3, outside: 0} {
		if entries, err := os.ReadDir(directory); err != nil || len(entries) != want {
			t.Errorf("%s holds %v (%v)", directory, entries, err)
		}
	}
}
