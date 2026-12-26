package core

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

// Git counts a branch as checked out in a worktree not only when the
// worktree's HEAD names it but also, while HEAD is detached, when an
// unfinished rebase or bisect started from it or a `rebase --update-refs`
// will move it (branch_checked_out in Git's branch.c). Git refuses to delete
// such a branch or check it out elsewhere, but `git worktree list --porcelain`
// reports the worktree as detached and names no branch. Git reads that state
// from the worktree's Git directory: the common Git directory for the main
// worktree and <common>/worktrees/<name> for a linked one, which stays when
// the worktree's directory is deleted.

// WorktreeGitDir is what a reader found in one worktree's Git directory.
type WorktreeGitDir struct {
	// Path is the Git directory.
	Path string
	// Linked is whether this is a linked worktree's directory in
	// <common>/worktrees.
	Linked bool
	// GitDirFile is the content of a linked worktree's gitdir file, which
	// names its checkout, and nil when there is none.
	GitDirFile []byte
	// Files holds each of WorktreeStateMarkers and WorktreeStateFiles that is
	// there, with the content of the WorktreeStateFiles.
	Files map[string][]byte
}

// WorktreeStateMarkers are the files of a worktree's Git directory whose
// presence matters and whose content is never read: a bisect log can be long.
var WorktreeStateMarkers = []string{"rebase-apply/applying", "BISECT_LOG"}

// WorktreeStateFiles are the small files of a worktree's Git directory that
// name a branch.
var WorktreeStateFiles = []string{
	"rebase-apply/head-name", "rebase-merge/head-name", "rebase-merge/update-refs", "BISECT_START",
}

// WorktreeGitDirsHolding is the worktrees of dirs whose unfinished rebase or
// bisect holds ref, a full ref name.
func WorktreeGitDirsHolding(dirs []WorktreeGitDir, ref string) []WorktreeGitDir {
	var holding []WorktreeGitDir
	for _, dir := range dirs {
		// `git worktree list` leaves out a registration whose gitdir file is
		// missing or empty. One holding only white space is still listed.
		if dir.Linked && len(dir.GitDirFile) == 0 {
			continue
		}
		if slices.Contains(dir.heldBranches(), ref) {
			holding = append(holding, dir)
		}
	}
	return holding
}

// heldBranches reads the state as wt_status_check_rebase,
// wt_status_check_bisect and sequencer_get_update_refs_state in Git do.
func (d *WorktreeGitDir) heldBranches() []string {
	var held []string
	add := func(name string) {
		if ref, ok := gitOperationBranch(string(d.Files[name])); ok {
			held = append(held, ref)
		}
	}
	// `git am` also keeps its state in rebase-apply, and is on no branch.
	if _, am := d.Files["rebase-apply/applying"]; !am {
		add("rebase-apply/head-name")
	}
	add("rebase-merge/head-name")
	if _, bisecting := d.Files["BISECT_LOG"]; bisecting {
		add("BISECT_START")
	}
	// `git rebase --update-refs` moves these branches when it finishes. Each
	// takes three lines: its ref and its old and new commits.
	lines := strings.Split(string(d.Files["rebase-merge/update-refs"]), "\n")
	for index := 0; index+2 < len(lines); index += 3 {
		held = append(held, strings.TrimSuffix(lines[index], "\r"))
	}
	return held
}

// gitOperationBranch is the branch a head-name or BISECT_START file names, as
// get_branch in Git reads it. A rebase of a detached HEAD writes
// `detached HEAD`, and a bisect started on one writes the commit. Git takes any
// other text as a branch name, even one that starts with refs/ but not
// refs/heads/.
func gitOperationBranch(content string) (string, bool) {
	name := strings.TrimRight(content, "\r\n")
	switch {
	case name == "" || name == "detached HEAD" || IsObjectID(name):
		return "", false
	case strings.HasPrefix(name, "refs/heads/"):
		return name, true
	}
	return "refs/heads/" + name, true
}

// ReadLocalWorktreeGitDirs reads the Git directory of each worktree of the
// repository on this computer whose common Git directory is common: common
// itself, then each directory in common/worktrees, following links as Git
// does. A missing file is left out. It fails when something cannot be read
// for any other reason.
func ReadLocalWorktreeGitDirs(common string) ([]WorktreeGitDir, error) {
	main, err := readLocalWorktreeGitDir(common, false)
	if err != nil {
		return nil, err
	}
	dirs := []WorktreeGitDir{main}
	registrations := filepath.Join(common, "worktrees")
	if found, err := localDirectory(registrations); err != nil || !found {
		return dirs, err
	}
	entries, err := os.ReadDir(registrations)
	if err != nil {
		return nil, fmt.Errorf("list %s: %w", registrations, err)
	}
	for _, entry := range entries {
		path := filepath.Join(registrations, entry.Name())
		if found, err := localDirectory(path); err != nil {
			return nil, err
		} else if !found {
			continue
		}
		dir, err := readLocalWorktreeGitDir(path, true)
		if err != nil {
			return nil, err
		}
		dirs = append(dirs, dir)
	}
	return dirs, nil
}

func readLocalWorktreeGitDir(path string, linked bool) (WorktreeGitDir, error) {
	dir := WorktreeGitDir{Path: path, Linked: linked, Files: map[string][]byte{}}
	for _, name := range WorktreeStateMarkers {
		_, err := os.Stat(filepath.Join(path, name))
		if err == nil {
			dir.Files[name] = nil
		} else if !localMissing(err) {
			return WorktreeGitDir{}, fmt.Errorf("check %s: %w", filepath.Join(path, name), err)
		}
	}
	read := func(name string) ([]byte, bool, error) {
		content, err := os.ReadFile(filepath.Join(path, name))
		if err != nil && !localMissing(err) {
			return nil, false, fmt.Errorf("read %s: %w", filepath.Join(path, name), err)
		}
		return content, err == nil, nil
	}
	for _, name := range WorktreeStateFiles {
		content, found, err := read(name)
		if err != nil {
			return WorktreeGitDir{}, err
		}
		if found {
			dir.Files[name] = content
		}
	}
	if linked {
		content, _, err := read("gitdir")
		if err != nil {
			return WorktreeGitDir{}, err
		}
		dir.GitDirFile = content
	}
	return dir, nil
}

// localDirectory is whether a directory is at path, following links.
func localDirectory(path string) (bool, error) {
	info, err := os.Stat(path)
	switch {
	case err == nil:
		return info.IsDir(), nil
	case localMissing(err):
		return false, nil
	}
	return false, fmt.Errorf("check %s: %w", path, err)
}

// localMissing is whether nothing is at a path, including below a file.
func localMissing(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}
