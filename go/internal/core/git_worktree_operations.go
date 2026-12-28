package core

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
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

// WorktreeBranches relates Git's worktree list, which reports the resolved
// HEAD of each checkout, to the names a rebase or bisect may have recorded.
// Compare full names exactly. core.ignorecase cannot identify ref aliases.
type WorktreeBranches struct {
	read      func([]string, string) ([]byte, error)
	Checkouts map[string]int
	targets   map[string]string
	aliases   map[string][]string
}

// ReadWorktreeBranches reads the worktree and branch lists once per check
// or restore pass. Ref names cannot contain newlines but need not be UTF-8.
// Git 2.31 has no worktree list -z.
func ReadWorktreeBranches(run func([]string, string) (CommandOutput, error)) (*WorktreeBranches, error) {
	read := func(args []string, purpose string) ([]byte, error) {
		out, err := run(args, purpose)
		if err != nil {
			return nil, err
		}
		if out.Status == 1 && args[0] == "symbolic-ref" {
			return nil, nil // not a symbolic ref
		}
		if out.Status != 0 {
			return nil, fmt.Errorf("%s failed with status %d: %s", purpose, out.Status, RedactGitDiagnostic(strings.TrimSpace(fromUTF8Lossy(out.Stderr))))
		}
		return out.Stdout, nil
	}
	worktrees, err := read([]string{"worktree", "list", "--porcelain"}, "list worktree branches")
	if err != nil {
		return nil, err
	}
	refs, err := read([]string{"for-each-ref", "--format=%(refname)%00%(symref)", "refs/heads/"}, "list branch aliases")
	if err != nil {
		return nil, err
	}
	b := &WorktreeBranches{
		read: read, Checkouts: map[string]int{},
		targets: map[string]string{}, aliases: map[string][]string{},
	}
	for line := range strings.SplitSeq(string(worktrees), "\n") {
		if ref, ok := strings.CutPrefix(strings.TrimSuffix(line, "\r"), "branch "); ok {
			b.Checkouts[ref]++
		}
	}
	for line := range strings.SplitSeq(string(refs), "\n") {
		name, target, ok := strings.Cut(strings.TrimSuffix(line, "\r"), "\x00")
		if !ok {
			continue
		}
		// %(symref) names the final target even through a chain.
		if target == "" {
			target = name
		} else {
			b.aliases[target] = append(b.aliases[target], name)
		}
		b.targets[name] = target
	}
	return b, nil
}

// Resolve follows a branch to its full target. Ask Git about unlisted
// names because for-each-ref omits symbolic refs to unborn branches.
func (b *WorktreeBranches) Resolve(ref string) (string, error) {
	if target, ok := b.targets[ref]; ok {
		return target, nil
	}
	out, err := b.read([]string{"symbolic-ref", "--quiet", ref}, "resolve worktree branch")
	if err != nil {
		return "", err
	}
	if len(out) == 0 {
		return ref, nil
	}
	return strings.TrimRight(string(out), "\r\n"), nil
}

// Holding returns the worktrees whose operations name the resolved ref
// directly or through a symbolic branch. An unborn alias is not listed.
func (b *WorktreeBranches) Holding(dirs []WorktreeGitDir, ref, resolved string) []WorktreeGitDir {
	aliases := b.aliases[resolved]
	if _, listed := b.targets[ref]; !listed && ref != resolved {
		aliases = append(aliases, ref)
	}
	return WorktreeGitDirsHolding(dirs, resolved, aliases...)
}

// WorktreeGitDirsHolding is the worktrees of dirs whose unfinished rebase or
// bisect holds ref, a full ref name, or one of its aliases.
func WorktreeGitDirsHolding(dirs []WorktreeGitDir, ref string, aliases ...string) []WorktreeGitDir {
	var holding []WorktreeGitDir
	for _, dir := range dirs {
		// `git worktree list` leaves out a registration whose gitdir file is
		// missing or empty. One holding only white space is still listed.
		if dir.Linked && len(dir.GitDirFile) == 0 {
			continue
		}
		if dir.holds(ref) || slices.ContainsFunc(aliases, dir.holds) {
			holding = append(holding, dir)
		}
	}
	return holding
}

// holds reads the state as wt_status_check_rebase, wt_status_check_bisect and
// sequencer_get_update_refs_state in Git do.
func (d *WorktreeGitDir) holds(ref string) bool {
	held := func(name string) bool {
		return gitOperationHolds(string(d.Files[name]), ref)
	}
	// `git am` also keeps its state in rebase-apply, and is on no branch.
	if _, am := d.Files["rebase-apply/applying"]; !am && held("rebase-apply/head-name") {
		return true
	}
	if held("rebase-merge/head-name") {
		return true
	}
	if _, bisecting := d.Files["BISECT_LOG"]; bisecting && held("BISECT_START") {
		return true
	}
	// `git rebase --update-refs` moves these branches when it finishes. Each
	// takes three lines: its ref and its old and new commits.
	lines := strings.Split(string(d.Files["rebase-merge/update-refs"]), "\n")
	for index := 0; index+2 < len(lines); index += 3 {
		if strings.TrimSuffix(lines[index], "\r") == ref {
			return true
		}
	}
	return false
}

// gitOperationHolds is whether a head-name or BISECT_START file holds ref, as
// get_branch in Git reads the file. A rebase of a detached HEAD writes
// `detached HEAD`. Git takes any other text as a branch name, even one that
// starts with refs/ but not refs/heads/.
//
// A bisect started on a detached HEAD writes the commit, which Git shortens
// as `git rev-parse --short` does and then treats as a branch name. How long
// that name is depends on the repository and its configuration, so every hex
// prefix Git can produce, from 4 digits up, counts.
func gitOperationHolds(content string, ref string) bool {
	name := strings.TrimRight(content, "\r\n")
	branch, ok := strings.CutPrefix(ref, "refs/heads/")
	switch {
	case !ok || name == "" || name == "detached HEAD":
		return false
	case IsObjectID(name):
		return branch == name || len(branch) >= 4 && strings.HasPrefix(strings.ToLower(name), branch) &&
			strings.Trim(branch, "0123456789abcdef") == ""
	case strings.HasPrefix(name, "refs/heads/"):
		return name == ref
	}
	return name == branch
}

// ReadLocalWorktreeGitDirs reads the Git directory of each worktree of the
// repository on this computer whose common Git directory is common: common
// itself, then each entry of common/worktrees, following links as Git does.
// A missing file is left out, as is everything below an entry that is not a
// directory. It fails when something cannot be read
// for any other reason.
func ReadLocalWorktreeGitDirs(common string) ([]WorktreeGitDir, error) {
	main, err := readLocalWorktreeGitDir(common, false)
	if err != nil {
		return nil, err
	}
	dirs := []WorktreeGitDir{main}
	registrations := filepath.Join(common, "worktrees")
	// Read, not looked at first: `git worktree prune` removes the folder with
	// its last registration, and a registration can go at any moment. A file
	// below one that is gone, or below a file, is missing.
	entries, err := os.ReadDir(registrations)
	if PathAbsent(err) {
		return dirs, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list %s: %w", registrations, err)
	}
	for _, entry := range entries {
		dir, err := readLocalWorktreeGitDir(filepath.Join(registrations, entry.Name()), true)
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
		} else if !PathAbsent(err) {
			return WorktreeGitDir{}, fmt.Errorf("check %s: %w", filepath.Join(path, name), err)
		}
	}
	read := func(name string) ([]byte, bool, error) {
		content, err := os.ReadFile(filepath.Join(path, name))
		if err != nil && !PathAbsent(err) {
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
