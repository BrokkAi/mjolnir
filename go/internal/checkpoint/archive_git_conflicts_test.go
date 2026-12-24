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
	paths := make([]string, 450)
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

// The patches have to be the ones Git makes when it is told by name to leave
// the unmerged paths out, whatever kind of conflict each path has.
func TestPatchesLeaveOutEveryKindOfConflict(t *testing.T) {
	t.Parallel()
	lab := newOperationLab(t)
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
		"symlink": func(side int) (string, string) { return "120000", object(fmt.Sprintf("target%d", side)) },
		"binary":  func(side int) (string, string) { return "100644", object(fmt.Sprintf("\x00\x01\xff%d", side)) },
		"gitlink": func(int) (string, string) { return "160000", commit },
		"type":    func(side int) (string, string) { return []string{"100644", "120000", "100644"}[side-1], object("x") },
		"żółć 日本": func(side int) (string, string) { return "100644", object(fmt.Sprintf("%d\n", side)) },
	}
	if runtime.GOOS != "windows" {
		// Git for Windows refuses these characters in a path.
		kinds["[x]*?\\\"\n:(top)"] = kinds["text"]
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
	operationStepOK(t, lab.source, "commit", "-qm", "ours")
	for index, path := range paths {
		if index%3 != 0 {
			archiveWriteFile(t, filepath.Join(lab.source, path), []byte("<<<<<<<\n"))
		}
	}
	recordIndexEntries(t, lab.source, conflicts)
	operationStepOK(t, lab.source, "mv", "b.txt", "renamed.txt")
	operationStepOK(t, lab.source, "rm", "-q", "e.txt")
	operationUnrelatedWork(t, lab.source)

	excluded := []string{"--"}
	for _, path := range paths {
		excluded = append(excluded, ":(exclude,literal)"+path)
	}
	staged := git(lab.source, append([]string{"diff", "--binary", "--cached"}, excluded...)...)
	unstaged := git(lab.source, append([]string{"diff", "--binary", "--no-renames"}, excluded...)...)
	snapshot := operationCapture(t, lab.source, lab.base)
	if !bytes.Equal(snapshot.StagedPatch, staged) || !bytes.Contains(staged, []byte("rename to renamed.txt")) {
		t.Fatalf("staged patch:\n%s\nwant:\n%s", snapshot.StagedPatch, staged)
	}
	if !bytes.Equal(snapshot.UnstagedPatch, unstaged) || len(unstaged) == 0 {
		t.Fatalf("unstaged patch:\n%s\nwant:\n%s", snapshot.UnstagedPatch, unstaged)
	}
}

// interruptedGit calls interrupt once, before the first command it matches.
type interruptedGit struct {
	SystemGit
	matches   func(arguments []string) bool
	interrupt func()
	once      *sync.Once
}

func (g interruptedGit) Run(repository string, command *GitCommand) (GitOutput, error) {
	if g.matches(command.Arguments) {
		g.once.Do(g.interrupt)
	}
	return g.SystemGit.Run(repository, command)
}

func TestConflictsResolvedDuringACaptureLeaveARestorableCheckpoint(t *testing.T) {
	t.Parallel()
	lab := newOperationLab(t)
	linked := filepath.Join(lab.source, "linked")
	git(lab.source, "worktree", "add", "-q", "--detach", linked)
	checkouts := []string{lab.source, linked}
	paths := []string{"a.txt", "b.txt", "d.txt", "e.txt", "m.txt", "new.txt"}
	for _, checkout := range checkouts {
		conflictPaths(t, checkout, paths...)
		for _, path := range paths {
			archiveWriteFile(t, filepath.Join(checkout, path), []byte("<<<<<<< "+path+"\n"))
		}
		archiveWriteFile(t, filepath.Join(checkout, "untracked.txt"), []byte("untracked\n"))
	}
	resolved := false
	runner := interruptedGit{once: &sync.Once{}, matches: func(arguments []string) bool {
		// Both operations have been read and no patch has been collected.
		return arguments[0] == "update-ref" && strings.Contains(arguments[1], "/worktree-operation/")
	}, interrupt: func() {
		resolved = true
		for _, checkout := range checkouts {
			archiveWriteFile(t, filepath.Join(checkout, "a.txt"), []byte("resolved a\n"))
			operationStepOK(t, checkout, "add", "a.txt", "new.txt", "untracked.txt")
			archiveWriteFile(t, filepath.Join(checkout, "new.txt"), []byte("edited again\n"))
			operationStepOK(t, checkout, "rm", "-q", "-f", "b.txt")
			operationStepOK(t, checkout, "rm", "-q", "--cached", "e.txt")
			// A directory takes the place of a conflicted file, with a staged
			// file in one and an untracked file in the other.
			for _, path := range []string{"d.txt", "m.txt"} {
				operationStepOK(t, checkout, "rm", "-q", "-f", path)
				if err := os.Mkdir(filepath.Join(checkout, path), 0o777); err != nil {
					t.Fatal(err)
				}
				archiveWriteFile(t, filepath.Join(checkout, path, "below"), []byte("below\n"))
			}
			operationStepOK(t, checkout, "add", "d.txt/below")
		}
	}}
	restored, _ := conflictRoundTrip(t, lab, runner)
	if !resolved {
		t.Fatal("the conflicts were not resolved during the capture")
	}
	// The checkpoint holds the index and the conflicted files as they were
	// when the capture read the operation.
	for _, relative := range []string{"", "linked"} {
		checkout := filepath.Join(restored, relative)
		for _, path := range paths {
			if got := archiveReadFile(t, filepath.Join(checkout, path)); string(got) != "<<<<<<< "+path+"\n" {
				t.Fatalf("%s = %q", path, got)
			}
		}
		if got := archiveReadFile(t, filepath.Join(checkout, "untracked.txt")); string(got) != "untracked\n" {
			t.Fatalf("untracked.txt = %q", got)
		}
		if staged := gitLine(checkout, "diff", "--cached", "--name-only"); staged != "" {
			t.Fatalf("staged paths %q", staged)
		}
	}
}

func TestACancelledCaptureLeavesNoIndexCopies(t *testing.T) {
	t.Parallel()
	for name, argument := range map[string]string{
		"while reading the operation":     "--unmerged",
		"while collecting staged patches": "--diff-filter=u",
		"while listing untracked files":   "--others",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			lab := newOperationLab(t)
			linked := filepath.Join(lab.source, "linked")
			git(lab.source, "worktree", "add", "-q", "--detach", linked)
			directories := []string{gitLine(lab.source, "rev-parse", "--absolute-git-dir"), gitLine(linked, "rev-parse", "--absolute-git-dir")}
			for _, checkout := range []string{lab.source, linked} {
				conflictPaths(t, checkout, "a.txt")
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			copies := func() []string {
				var found []string
				for _, directory := range directories {
					entries, err := os.ReadDir(directory)
					if err != nil {
						t.Fatal(err)
					}
					for _, entry := range entries {
						if strings.HasPrefix(entry.Name(), ".tmp") {
							found = append(found, filepath.Join(directory, entry.Name()))
						}
					}
				}
				return found
			}
			var during []string
			_, err := CollectGitSnapshot(interruptedGit{SystemGit: SystemGit{Context: ctx}, once: &sync.Once{},
				matches: func(arguments []string) bool { return slices.Contains(arguments, argument) },
				interrupt: func() {
					during = copies()
					cancel()
				},
			}, lab.source, &GitCollectionSpec{ID: "repo", RelativeDestination: "repo", History: GitHistoryModeCloneFrom(lab.base)})
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("capture error %v", err)
			}
			if len(during) == 0 {
				t.Fatal("the capture had no index copy when it was cancelled")
			}
			if left := copies(); len(left) > 0 {
				t.Fatalf("index copies left behind: %q", left)
			}
		})
	}
}

func TestAConflictedFileWhereHeadHasADirectoryIsRestored(t *testing.T) {
	t.Parallel()
	lab := newOperationLab(t)
	if err := os.Mkdir(filepath.Join(lab.source, "foo"), 0o777); err != nil {
		t.Fatal(err)
	}
	archiveWriteFile(t, filepath.Join(lab.source, "foo", "bar"), []byte("bar\n"))
	operationCommit(t, lab.source, "a directory")
	operationStepOK(t, lab.source, "rm", "-rq", "foo")
	archiveWriteFile(t, filepath.Join(lab.source, "foo"), []byte("<<<<<<<\n"))
	conflictPaths(t, lab.source, "foo")
	restored, _ := conflictRoundTrip(t, lab, SystemGit{})
	requireSameFile(t, lab.source, restored, "foo")
	if listed := gitLine(restored, "ls-files", "foo/bar"); listed != "" {
		t.Fatalf("the restored index still holds %s", listed)
	}
}
