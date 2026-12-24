package checkpoint

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const configTestLines = operationABase + "10\n11\n12\n13\n14\n15\n16\n17\n18\n19\n"

// configTestEdit changes one line in the middle, so that a patch of it
// needs lines of context.
func configTestEdit(line string) []byte {
	return []byte(strings.Replace(configTestLines, "\n10\n", "\n"+line+"\n", 1))
}

// configTestLab is a checkout with a linked worktree. Both have staged and
// unstaged edits, a file with a diff driver of its own, a file added with
// `git add -N`, and a submodule whose staged and checked-out commits differ
// from HEAD's.
func configTestLab(t *testing.T) *operationLab {
	t.Helper()
	directory := t.TempDir()
	library := filepath.Join(directory, "library")
	initializeRepository(t, library)
	var commits []string
	for index := range 3 {
		commitFile(t, library, "library.txt", []byte(fmt.Sprintln(index)), "library")
		commits = append(commits, gitLine(library, "rev-parse", "HEAD"))
	}
	origin := filepath.Join(directory, "origin")
	initializeRepository(t, origin)
	for _, name := range []string{"staged.txt", "unstaged.txt", "both.txt", "edited.x"} {
		archiveWriteFile(t, filepath.Join(origin, name), []byte(configTestLines))
	}
	archiveWriteFile(t, filepath.Join(origin, ".gitattributes"), []byte("*.x diff=custom\n"))
	archiveWriteFile(t, filepath.Join(origin, ".gitmodules"),
		[]byte("[submodule \"sub\"]\n\tpath = sub\n\turl = ../library\n"))
	git(origin, "add", ".")
	git(origin, "update-index", "--add", "--cacheinfo", "160000,"+commits[0]+",sub")
	git(origin, "commit", "-qm", "base")
	base := gitLine(origin, "rev-parse", "HEAD")
	source := cloneRepository(t, directory, origin, "source")
	linked := filepath.Join(source, "linked")
	git(source, "worktree", "add", "-q", "--detach", linked)
	for _, checkout := range []string{source, linked} {
		git(directory, "clone", "-q", library, filepath.Join(checkout, "sub"))
		git(filepath.Join(checkout, "sub"), "checkout", "-q", "--detach", commits[1])
		archiveWriteFile(t, filepath.Join(checkout, "staged.txt"), configTestEdit("staged"))
		archiveWriteFile(t, filepath.Join(checkout, "both.txt"), configTestEdit("staged"))
		archiveWriteFile(t, filepath.Join(checkout, "edited.x"), configTestEdit("staged"))
		archiveWriteFile(t, filepath.Join(checkout, "new.x"), []byte("new\n"))
		git(checkout, "add", "staged.txt", "both.txt", "edited.x", "new.x", "sub")
		git(filepath.Join(checkout, "sub"), "checkout", "-q", "--detach", commits[2])
		archiveWriteFile(t, filepath.Join(checkout, "both.txt"), configTestEdit("unstaged"))
		archiveWriteFile(t, filepath.Join(checkout, "unstaged.txt"), configTestEdit("unstaged"))
		archiveWriteFile(t, filepath.Join(checkout, "intent.txt"), []byte("intent\n"))
		git(checkout, "add", "-N", "intent.txt")
	}
	return &operationLab{directory: directory, origin: origin, source: source, base: base}
}

// configTestSettings are settings a person uses to read diffs. Each alone
// broke the staged patch: `git apply` refused it, or it restored something
// else. diff.srcPrefix and diff.dstPrefix exist since Git 2.45.
var configTestSettings = [][2]string{
	{"diff.noprefix", "true"},
	{"diff.srcPrefix", "before/this/"},
	{"diff.dstPrefix", "after/this/"},
	{"color.ui", "always"},
	{"color.diff", "always"},
	{"diff.context", "0"},
	{"diff.custom.textconv", "git hash-object"},
	{"diff.submodule", "log"},
	{"diff.submodule", "diff"},
	{"diff.ignoreSubmodules", "all"},
	{"submodule.sub.ignore", "all"},
}

// Hard-won: #2315: the staged patch followed the user's diff settings, so the checkpoint could not be restored or restored other contents.
func TestStagedChangesRestoreWhateverTheDiffConfiguration(t *testing.T) {
	t.Parallel()
	for _, setting := range configTestSettings {
		t.Run(setting[0]+"="+setting[1], func(t *testing.T) {
			t.Parallel()
			lab := configTestLab(t)
			plain := operationCapture(t, lab.source, lab.base)
			git(lab.source, "config", setting[0], setting[1])
			restored, snapshot := conflictRoundTrip(t, lab, SystemGit{})
			if len(plain.LinkedWorktrees) != 1 || len(snapshot.LinkedWorktrees) != 1 {
				t.Fatalf("captured %d and %d linked worktrees", len(plain.LinkedWorktrees), len(snapshot.LinkedWorktrees))
			}
			for _, patch := range []struct {
				name      string
				got, want []byte
			}{
				{"staged", snapshot.StagedPatch, plain.StagedPatch},
				{"unstaged", snapshot.UnstagedPatch, plain.UnstagedPatch},
				{"linked staged", snapshot.LinkedWorktrees[0].StagedPatch, plain.LinkedWorktrees[0].StagedPatch},
				{"linked unstaged", snapshot.LinkedWorktrees[0].UnstagedPatch, plain.LinkedWorktrees[0].UnstagedPatch},
			} {
				if string(patch.got) != string(patch.want) {
					t.Errorf("%s patch:\n%s\nwithout the setting:\n%s", patch.name, patch.got, patch.want)
				}
			}
			for _, relative := range []string{"", "linked"} {
				from, to := filepath.Join(lab.source, relative), filepath.Join(restored, relative)
				// A tree holds what is staged, without what `git add -N` marks.
				if got, want := gitLine(to, "write-tree"), gitLine(from, "write-tree"); got != want {
					t.Fatalf("%q: restored index:\n%s\nwant:\n%s", relative,
						git(to, "ls-tree", "-r", got), git(from, "ls-tree", "-r", want))
				}
				for _, name := range []string{"staged.txt", "unstaged.txt", "both.txt", "edited.x", "new.x", "intent.txt"} {
					requireSameFile(t, from, to, name)
				}
			}
		})
	}
}

// Hard-won: #2347: the exported patch followed the user's diff settings, so git apply refused it or left out the submodule.
func TestASessionPatchAppliesWhateverTheDiffConfiguration(t *testing.T) {
	t.Parallel()
	lab := configTestLab(t)
	git(lab.source, "mv", "unstaged.txt", "renamed.txt")
	export := func() []byte {
		t.Helper()
		patch, exportErr := SessionDiffPatchBytes(SystemGit{}, lab.source, &lab.base, nil)
		if exportErr != nil {
			t.Fatal(exportErr)
		}
		return patch
	}
	plain := export()
	patchFile := filepath.Join(lab.directory, "session.patch")
	for index, setting := range append(slices.Clone(configTestSettings),
		[2]string{"diff.mnemonicPrefix", "true"},
		[2]string{"diff.renames", "false"},
		[2]string{"diff.interHunkContext", "50"},
		[2]string{"diff.orderFile", filepath.ToSlash(filepath.Join(lab.directory, "missing"))},
	) {
		name := setting[0] + "=" + setting[1]
		git(lab.source, "config", setting[0], setting[1])
		patch := export()
		git(lab.source, "config", "--unset", setting[0])
		if !bytes.Equal(patch, plain) {
			t.Errorf("%s: patch:\n%s\nwithout the setting:\n%s", name, patch, plain)
		}
		archiveWriteFile(t, patchFile, patch)
		fresh := filepath.Join(lab.directory, fmt.Sprintf("fresh-%d", index))
		git(lab.directory, "clone", "-q", "-c", "core.autocrlf=false", lab.origin, fresh)
		if output, err := (SystemGit{}).Run(fresh, &GitCommand{Arguments: []string{"apply", "--check", patchFile}}); err != nil || output.Status != 0 {
			t.Errorf("%s: git apply --check: %v %s", name, err, output.Stderr)
			continue
		}
		git(fresh, "apply", "--index", patchFile)
		for _, file := range []string{"staged.txt", "unstaged.txt", "renamed.txt", "both.txt", "edited.x", "new.x", "intent.txt"} {
			requireSameFile(t, lab.source, fresh, file)
		}
		if got, want := gitLine(fresh, "rev-parse", ":sub"), gitLine(filepath.Join(lab.source, "sub"), "rev-parse", "HEAD"); got != want {
			t.Errorf("%s: submodule at %s, want %s", name, got, want)
		}
	}
}

// Both ways a checkout is restored give a patch to `git apply`: the archive
// makes its own, and the workspace snapshot has `git stash apply` make one.
//
// Hard-won: #2315: GIT_DIFF_OPTS in the environment took the context lines out of the patches, and git apply refused them.
func TestDirtyFilesRestoreWithGitDiffOptsInTheEnvironment(t *testing.T) {
	lab := newOperationLab(t)
	commitFile(t, lab.origin, "both.txt", []byte(configTestLines), "more lines")
	git(lab.source, "pull", "-q", "--ff-only")
	archiveWriteFile(t, filepath.Join(lab.source, "both.txt"), configTestEdit("staged"))
	git(lab.source, "add", "both.txt")
	archiveWriteFile(t, filepath.Join(lab.source, "both.txt"), configTestEdit("unstaged"))
	t.Setenv("GIT_DIFF_OPTS", "--unified=0")

	check := func(path string, restored string) {
		t.Helper()
		if got, want := gitLine(restored, "write-tree"), gitLine(lab.source, "write-tree"); got != want {
			t.Errorf("%s: restored index tree %s, want %s", path, got, want)
		}
		requireSameFile(t, lab.source, restored, "both.txt")
	}
	t.Run("archive", func(t *testing.T) {
		restored, _ := conflictRoundTrip(t, lab, SystemGit{})
		check("archive", restored)
	})
	t.Run("workspace snapshot", func(t *testing.T) {
		snapshot, err := CaptureWorkspaceSnapshot(fileGit{}, lab.source, CheckoutOwnershipManaged(),
			filepath.Join(lab.directory, "snapshot"), anyConsent(), nil)
		if err != nil {
			t.Fatal(err)
		}
		restored := filepath.Join(lab.directory, "workspace")
		if err := os.Mkdir(restored, 0o777); err != nil {
			t.Fatal(err)
		}
		git(lab.directory, "clone", "-q", "--no-checkout", lab.origin, restored)
		if _, err := RestoreWorkspaceSnapshot(fileGit{}, snapshot, restored); err != nil {
			t.Fatal(err)
		}
		check("workspace snapshot", restored)
	})
}
