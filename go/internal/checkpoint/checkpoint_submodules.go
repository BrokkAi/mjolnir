// Port of mj-checkpoint/src/checkpoint/submodules.rs.
//
// Submodule rules for a repository snapshot.
//
// A snapshot records each gitlink as the commit the superproject points to,
// never the files in the submodule's own working tree.

package checkpoint

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"runtime"
	"slices"
	"strings"
	"syscall"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// SubmoduleInspection is what a checkout's gitlinks hold that its snapshot
// does not carry. Paths are relative to the top level of the inspected
// checkout.
type SubmoduleInspection struct {
	// Dirty are checked-out submodules, registered in `.gitmodules`, whose
	// working tree has changes. A snapshot would lose those changes. While
	// `.gitmodules` is in conflict, every checked-out gitlink counts.
	Dirty []string
	// Unregistered are gitlinks with no `.gitmodules` entry, which is what a
	// nested repository committed without `git submodule add` leaves. A
	// snapshot carries only the commit each one points to. There are none
	// while `.gitmodules` is in conflict.
	Unregistered []string
}

// DirtySummary is "submodule <path> has uncommitted changes", or false when
// every checked-out submodule is clean.
func (i *SubmoduleInspection) DirtySummary() (string, bool) {
	switch len(i.Dirty) {
	case 0:
		return "", false
	case 1:
		return fmt.Sprintf("submodule %s has uncommitted changes", i.Dirty[0]), true
	}
	return fmt.Sprintf("submodules %s have uncommitted changes", strings.Join(i.Dirty, ", ")), true
}

// InspectSubmodules inspects every gitlink in the checkout that contains
// repository.
//
// The gitlinks come from the index, not from `git submodule foreach`, which
// fails outright when a gitlink has no URL in `.gitmodules`. A session's
// project directory can be a subdirectory of its checkout, so the inspection
// starts at the checkout's top level to see every gitlink.
//
// One refusal names, in the submodules at every depth, each one whose .git,
// or the Git directory it leads to, Git cannot read (submoduleCheckedOut),
// and each folder that hides a tracked path Git looks up. Nothing below a
// submodule whose .git Git cannot read is named, as Git cannot list what it
// holds. A folder that hides only untracked files is not refused: where Git
// can compare its submodule, it counts as a change there.
func InspectSubmodules(runner GitCommandRunner, repository string) (SubmoduleInspection, error) {
	output, err := submoduleGit(runner, repository, []string{"rev-parse", "--show-toplevel"})
	if err != nil {
		return SubmoduleInspection{}, err
	}
	topLevel, err := submoduleTopLevel(output)
	if err != nil {
		return SubmoduleInspection{}, err
	}
	var inspection SubmoduleInspection
	if err := inspectCheckout(runner, topLevel, "", &inspection); err != nil {
		return SubmoduleInspection{}, err
	}
	return inspection, nil
}

// rejectDirtySubmodules refuses a repository with uncommitted submodule
// changes, which the snapshot would lose. A gitlink with no `.gitmodules`
// entry blocks the checkpoint only while that file is in conflict. Its files
// are not in the snapshot, so it is named.
func rejectDirtySubmodules(runner GitCommandRunner, repository string) error {
	inspection, err := InspectSubmodules(runner, repository)
	if err != nil {
		return err
	}
	for _, gitlink := range inspection.Unregistered {
		// This runs on the target, where standard error is the only log.
		fmt.Fprintf(os.Stderr, "gitlink %s has no entry in .gitmodules; the checkpoint records the commit it points to, not its files\n", gitlink)
	}
	if dirty, ok := inspection.DirtySummary(); ok {
		return fmt.Errorf("%s; commit or stash them, then try again", dirty)
	}
	return nil
}

// inspectCheckout inspects the gitlinks of one checkout, then of each
// checked-out submodule in turn. prefix is the checkout's path from the
// outermost top level. A refusal from Git does not end the walk, so the one
// returned names every folder below checkout that InspectSubmodules
// describes; any other error ends it.
func inspectCheckout(runner GitCommandRunner, checkout string, prefix string, inspection *SubmoduleInspection) error {
	links, err := gitlinks(runner, checkout)
	if err != nil {
		return err
	}
	if len(links) == 0 {
		return nil
	}
	// Git reads no registration while .gitmodules is in conflict, so nothing
	// tells a submodule from any other gitlink. Each one is then inspected:
	// passing over a submodule would lose its unsaved work.
	conflicted, err := gitmodulesUnmerged(runner, checkout)
	if err != nil {
		return err
	}
	var registered registeredSubmodules
	if !conflicted {
		version, err := currentGitmodules(runner, checkout)
		if err != nil {
			return err
		}
		if registered, err = readGitmodules(runner, checkout, version); err != nil {
			return err
		}
	}
	var unreadable *unreadableCheckoutError
	for _, gitlink := range links {
		named := core.Join(prefix, gitlink)
		if _, ok := registered.name(gitlink); !ok && !conflicted {
			inspection.Unregistered = append(inspection.Unregistered, named)
			continue
		}
		// A submodule that was never checked out has no work to lose.
		checkedOut, err := submoduleCheckedOut(runner, checkout, gitlink)
		if unreadable, err = keepUnreadable(checkout, unreadable, err); err != nil {
			return err
		}
		if !checkedOut {
			continue
		}
		submodule := core.Join(checkout, gitlink)
		// The user's configuration, or an ignore setting in .gitmodules, must
		// not hide a file the snapshot leaves behind. Git runs another status in
		// a nested repository, which gets only the -c settings.
		dirty, err := statusDirty(runner, submodule, submoduleStatus, true, "inspect submodules")
		if unreadable, err = keepUnreadable(checkout, unreadable, err); err != nil {
			return err
		}
		if dirty {
			inspection.Dirty = append(inspection.Dirty, named)
		}
		err = inspectCheckout(runner, submodule, named, inspection)
		if unreadable, err = keepUnreadable(checkout, unreadable, err); err != nil {
			return err
		}
	}
	if unreadable != nil {
		return unreadable
	}
	return nil
}

// submoduleCheckedOut reports whether the submodule at link in checkout was
// ever checked out, which is whether Git finds link/.git. A folder that cannot
// be searched, or a .git file, a .git folder, the Git directory a .git file
// names, the common folder its commondir names or a config.worktree Git
// reads in it (#3175) that Git cannot read, hides the answer, and the
// submodule may hold work, so that is an unreadable checkout rather than a
// submodule never checked out. runner asks Git how it reads the submodule's
// config.
func submoduleCheckedOut(runner GitCommandRunner, checkout string, link string) (bool, error) {
	gitFile := gitJoin(link, ".git")
	metadata, err := gitWorktreeEntry(checkout, gitFile)
	folder := link
	switch {
	case errors.Is(err, fs.ErrPermission):
		folder = hidingFolder(err)
	case err != nil || metadata == nil:
		return false, err
	default:
		var info fs.FileInfo
		var contents []byte
		info, contents, err = openGitFile(gitJoin(checkout, gitFile))
		switch {
		case err != nil:
		case info.IsDir():
			err = gitFolderRefusal(runner, checkout, gitJoin(checkout, gitFile))
		case info.Mode().IsRegular():
			err = gitFileRefusal(runner, checkout, gitJoin(checkout, link), contents)
		}
	}
	switch {
	case errors.Is(err, fs.ErrPermission):
		cause := err
		if lookup, ok := errors.AsType[*fs.PathError](err); ok {
			cause = lookup.Err
		}
		problem := fmt.Sprintf("%s: %v", gitFile, cause)
		return false, &unreadableCheckoutError{Checkout: checkout, Folders: []string{folder}, Problems: problem}
	case err == nil || !core.ModeIsLink(metadata.Mode()):
		return true, nil
	case errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR):
		// Git follows a .git link and takes a dangling one as never checked
		// out.
		return false, nil
	}
	return false, err
}

// unreadableGitFiles refuses every submodule below checkout, at every level,
// whose .git Git cannot read, as a file or as a repository, in one refusal,
// without asking Git. A status that compares submodules runs another in
// each one it looks up and stops at any of them (#3009), but skips one in a
// folder it cannot search without a word, so statusDirty names what this
// walk finds unless Git's failure stands. Git does not look up a gitlink
// marked skip-worktree or assume-unchanged, and looks up each stage of a
// conflicted one.
//
// walked lists, from checkout, checkout and each submodule below it whose
// index was read, each once, so their tracked paths can be looked up where
// Git cannot compare them.
func unreadableGitFiles(runner GitCommandRunner, checkout string, action string) (walked []string, err error) {
	walk := &gitFileWalk{visited: map[string]bool{}}
	err = unreadableGitFilesVisited(runner, checkout, action, walk)
	return walk.walked, err
}

// gitFileWalk is what a nested walk for unreadable .git files has reached:
// visited holds each checkout by canonical path, so a gitlink that leads
// back to one ends the walk there, and walked holds them in the order
// reached, by path from the first.
type gitFileWalk struct {
	visited map[string]bool
	walked  []string
}

// unreadableGitFilesVisited is unreadableGitFiles continuing walk. Each
// submodule present is walked even when another is refused, so the refusal
// names every one below checkout.
func unreadableGitFilesVisited(runner GitCommandRunner, checkout string, action string, walk *gitFileWalk) error {
	canonical, err := core.Canonicalize(checkout)
	if err != nil {
		return err
	}
	if walk.visited[canonical] {
		return nil
	}
	walk.visited[canonical] = true
	walk.walked = append(walk.walked, checkout)
	listed, err := gitScanWorktree(runner, checkout, &GitCommand{Arguments: []string{"ls-files", "-v", "--stage", "-z"}}, action)
	if err != nil {
		return err
	}
	links, err := comparedGitlinks(listed.Stdout, action)
	if err != nil {
		return err
	}
	var folders, problems, present []string
	for _, raw := range links {
		link, err := core.FromGitBytes(raw)
		if err != nil {
			return err
		}
		checkedOut, err := submoduleCheckedOut(runner, checkout, link)
		problem, unreadable := errors.AsType[*unreadableCheckoutError](err)
		switch {
		case unreadable:
			folders = append(folders, problem.Folders...)
			problems = append(problems, problem.Problems)
		case err != nil:
			return err
		case checkedOut:
			present = append(present, link)
		}
	}
	var unreadable *unreadableCheckoutError
	if len(folders) != 0 {
		slices.Sort(folders)
		unreadable = &unreadableCheckoutError{Checkout: checkout, Folders: slices.Compact(folders), Problems: strings.Join(problems, "\n")}
	}
	for _, link := range present {
		err := unreadableGitFilesVisited(runner, gitJoin(checkout, link), action, walk)
		if unreadable, err = keepUnreadable(checkout, unreadable, err); err != nil {
			return err
		}
	}
	if unreadable != nil {
		return unreadable
	}
	return nil
}

// stoppedAtRepositories is failure, Git's failure with status to run
// comparison, which compares the index that env selects with the disk in
// checkout, limited to paths when there are any, or, when Git stopped only
// at repositories it cannot read, the refusal that names each one
// (repositoryStops). comparison is the command's arguments without its
// pathspec, and reads only the commit of each submodule.
func stoppedAtRepositories(runner GitCommandRunner, checkout string, env [][2]string, paths []string, comparison []string, action string, status int, failure error) error {
	stops := repositoryStops{runner: runner, env: env, action: action}
	return stops.refusal(checkout, paths, comparison, status, failure)
}

// repositoryStops asks where a comparison of the index with the disk that
// stopped stopped (at). nested is the command Git runs in each submodule
// the comparison looks up (submoduleStatusCommand), or nil for a
// comparison that reads only each submodule's commit. env is extra
// environment for the comparison in the first checkout; Git does not pass
// it on to a submodule. readOnly marks every command as one that changes
// nothing and takes no lock (GitCommand.ReadOnly).
type repositoryStops struct {
	runner   GitCommandRunner
	env      [][2]string
	action   string
	nested   []string
	readOnly bool
	// visited holds each repository a nested comparison reached, by
	// canonical path, so a gitlink that leads back to one ends there.
	visited map[string]bool
}

// refusal is failure, Git's failure with status to run comparison in
// checkout, or, when Git stopped only at repositories it cannot read, the
// refusal that names each one (at).
func (s *repositoryStops) refusal(checkout string, paths []string, comparison []string, status int, failure error) error {
	if status != 128 {
		return failure
	}
	if found, err := s.at(checkout, paths, comparison); err == nil && found != nil {
		return found
	}
	return failure
}

// at is the refusal that names each repository Git cannot read where
// comparison, run in checkout and limited to paths when there are any,
// stopped, or nil when anything else can have stopped it or asking fails.
// err is a command that could not run.
//
// Git stops at a submodule whose .git file it cannot open, even one it is
// told to ignore, where it cannot read the submodule's commondir or find the
// folder it names (#3057), and where it resolves the submodule's HEAD
// through a packed-refs it cannot read (#3107). Git resolves the HEAD of a
// repository that stands where the index holds a file the same way (#3170).
// Any tracked file can be one, and looking up every tracked path before
// each comparison would cost as much as the comparison, so only one that
// stopped, with 128, is asked about. The candidates are each gitlink whose
// Git files cannot be read (submoduleCheckedOut) and each tracked file that
// is now a folder holding .git, and Git stops at one when the comparison
// limited to it stops. Git can also stop at a setting, a filter or anything
// else, in an order that depends on the command, so those repositories are
// named only when the comparison of everything else finishes (#3252). Git
// does not look up an entry marked skip-worktree or assume-unchanged, and
// looks up each stage of a conflicted gitlink.
//
// A nested comparison also runs nested in each submodule it looks up, and
// stops when that stops, where no path from checkout can leave anything in
// the submodule out. So each submodule present whose limited comparison
// stops is asked in turn, with nested, and must name what stops it there:
// a submodule's own failure, such as a setting it refuses, explains
// nothing, and Git's failure stands (#3292). Git reads the submodule's
// ignore setting and .gitmodules before it starts nested there, so the
// limited comparison must also show, in its trace (failedInSubmodule), that
// it stopped because nested failed. Git also reads them before most of the
// metadata of a submodule it cannot read, such as its Git directory, HEAD
// and index, and leaving the gitlink out of the rest leaves them out too, so
// Git must also compare each such gitlink that stopped without its
// submodule (gitlinkSettingsAccepted, #3394).
func (s *repositoryStops) at(checkout string, paths []string, comparison []string) (*unreadableCheckoutError, error) {
	if s.nested != nil {
		canonical, err := core.Canonicalize(checkout)
		if err != nil || s.visited[canonical] {
			return nil, nil
		}
		if s.visited == nil {
			s.visited = map[string]bool{}
		}
		s.visited[canonical] = true
	}
	run := func(arguments []string, env ...[2]string) (GitOutput, error) {
		return s.runner.Run(checkout, &GitCommand{Arguments: arguments, Env: slices.Concat(s.env, env), ReadOnly: s.readOnly})
	}
	var listing []string
	if len(paths) != 0 {
		listing = append(listing, "--literal-pathspecs")
	}
	listing = append(append(listing, "-c", "core.fsmonitor=false", "ls-files", "-v", "--stage", "-z", "--"), paths...)
	listed, err := run(listing)
	if err != nil || listed.Status != 0 {
		return nil, err
	}
	// A candidate's problem is the refusal its lookup gave, or nil when
	// Git's message names the problem. A submodule is one Git can read,
	// whose own comparison says where it stopped.
	type candidate struct {
		path      string
		problem   *unreadableCheckoutError
		submodule bool
	}
	var candidates []candidate
	links, err := comparedGitlinks(listed.Stdout, s.action)
	if err != nil {
		return nil, nil
	}
	for _, raw := range links {
		link, err := core.FromGitBytes(raw)
		if err != nil {
			return nil, nil
		}
		checkedOut, err := submoduleCheckedOut(s.runner, checkout, link)
		problem, unreadable := errors.AsType[*unreadableCheckoutError](err)
		switch {
		case unreadable:
			candidates = append(candidates, candidate{path: link, problem: problem})
		case err != nil:
			return nil, nil
		case checkedOut && s.nested != nil:
			candidates = append(candidates, candidate{path: link, submodule: true})
		}
	}
	entries, err := scannedIndexEntries(listed.Stdout, s.action)
	if err != nil {
		return nil, nil
	}
	entries = slices.DeleteFunc(entries, func(entry *indexEntry) bool { return entry.hidden || entry.gitlink })
	_, err = lookUpIndexEntries(checkout, entries, func(_ *indexEntry, path string, metadata fs.FileInfo) {
		if metadata == nil || !metadata.IsDir() {
			return
		}
		// Git finds no repository where it cannot look up .git.
		if _, err := os.Lstat(gitJoin(gitJoin(checkout, path), ".git")); err == nil {
			candidates = append(candidates, candidate{path: path})
		}
	})
	if err != nil {
		return nil, nil
	}
	var unreadable *unreadableCheckoutError
	var excluded, unreadableLinks []string
	for _, found := range candidates {
		path := found.path
		var trace [][2]string
		if found.submodule {
			trace = [][2]string{{"GIT_TRACE2_EVENT", "1"}}
		}
		output, err := run(slices.Concat([]string{"--literal-pathspecs", "-c", "core.fsmonitor=false"}, comparison, []string{"--", path}), trace...)
		switch {
		case err != nil:
			return nil, err
		case output.Status == 0:
			continue
		case output.Status != 128:
			return nil, nil
		}
		problem := found.problem
		switch {
		case found.submodule:
			if !failedInSubmodule(output.Stderr, path) {
				return nil, nil
			}
			inner := *s
			inner.env = nil
			if problem, err = inner.at(gitJoin(checkout, path), nil, s.nested); err != nil || problem == nil {
				return nil, err
			}
		case problem == nil:
			problem = &unreadableCheckoutError{Checkout: checkout, Folders: []string{path}, Problems: scanWarning(output.Stderr)}
		default:
			unreadableLinks = append(unreadableLinks, path)
		}
		if unreadable, err = unreadableTogether(checkout, unreadable, problem); err != nil {
			return nil, nil
		}
		excluded = append(excluded, ":(exclude,literal)"+path)
	}
	if unreadable == nil {
		return nil, nil
	}
	if len(unreadableLinks) != 0 {
		if accepted, err := s.gitlinkSettingsAccepted(checkout, unreadableLinks, comparison); err != nil || !accepted {
			return nil, err
		}
	}
	selection := []string{":/"}
	if len(paths) != 0 {
		selection = make([]string, 0, len(paths))
		for _, path := range paths {
			selection = append(selection, ":(literal)"+path)
		}
	}
	// Pathspec magic leaves the repositories out, so this command reads no
	// --literal-pathspecs.
	if rest, err := run(slices.Concat([]string{"-c", "core.fsmonitor=false"}, comparison, []string{"--"}, selection, excluded)); err != nil || rest.Status != 0 {
		return nil, err
	}
	return unreadable, nil
}

// gitlinkSettingsAccepted is whether Git, in checkout, accepts what it reads
// there for each of links before it reads the submodule: the ignore setting
// and .gitmodules. A cached comparison with the empty tree reads them as
// comparison does, under comparison's own --ignore-submodules, and reads
// nothing of the submodule, even for a conflicted gitlink. err is a command
// that could not run.
func (s *repositoryStops) gitlinkSettingsAccepted(checkout string, links []string, comparison []string) (bool, error) {
	empty, err := EmptyTreeID(s.runner, checkout)
	if err != nil {
		return false, nil
	}
	ignore := slices.DeleteFunc(slices.Clone(comparison), func(argument string) bool {
		return !strings.HasPrefix(argument, "--ignore-submodules")
	})
	arguments := slices.Concat([]string{"--literal-pathspecs", "diff-index", "--cached", "--name-only", "-z"}, ignore, []string{empty, "--"}, links)
	output, err := s.runner.Run(checkout, &GitCommand{Arguments: arguments, Env: s.env, ReadOnly: s.readOnly})
	return err == nil && output.Status == 0, err
}

// failedInSubmodule is whether stderr, of a status run with
// GIT_TRACE2_EVENT=1, shows that the status itself, not a command it ran,
// started a command in the folder link, as it starts the status of a
// submodule, and that the command failed. The status writes its first event
// before it starts any. Git writes the folder's bytes as they are, and the
// JSON decoder replaces each byte that is not UTF-8 with U+FFFD, as a
// conversion to runes does, so link is compared in that form. Two folders
// can then look alike, but a status limited to one gitlink starts a command
// in that one only.
func failedInSubmodule(stderr []byte, link string) bool {
	traced := string([]rune(link))
	var top string
	started := map[int]bool{}
	for line := range bytes.SplitSeq(stderr, []byte("\n")) {
		var event struct {
			Event   string `json:"event"`
			Sid     string `json:"sid"`
			ChildID *int   `json:"child_id"`
			Cd      string `json:"cd"`
			Code    int    `json:"code"`
		}
		if json.Unmarshal(line, &event) != nil || event.Sid == "" {
			continue
		}
		if top == "" {
			top = event.Sid
		}
		if event.Sid != top || event.ChildID == nil {
			continue
		}
		switch event.Event {
		case "child_start":
			started[*event.ChildID] = event.Cd == traced
		case "child_exit":
			if started[*event.ChildID] && event.Code != 0 {
				return true
			}
		}
	}
	return false
}

// submoduleStatusCommand is the status Git runs in each submodule that a
// status with arguments, which compares submodules, looks up: `status
// --porcelain=2`, after the options before the status in arguments, such as
// -c settings, which Git passes on to it.
func submoduleStatusCommand(arguments []string) []string {
	options := arguments[:max(slices.Index(arguments, "status"), 0)]
	return slices.Concat(options, []string{"status", "--porcelain=2"})
}

// gitlinks are the gitlink paths in the checkout's index, sorted and
// deduplicated as a Rust BTreeSet<PathBuf>. A conflicted gitlink has one
// entry per stage, so the paths are collected as a set.
func gitlinks(runner GitCommandRunner, checkout string) ([]string, error) {
	listed, err := submoduleGit(runner, checkout, []string{"ls-files", "--stage", "-z"})
	if err != nil {
		return nil, err
	}
	links, err := GitlinkPaths(listed)
	if err != nil {
		return nil, err
	}
	slices.SortStableFunc(links, checkpointPathCompare)
	return slices.CompactFunc(links, checkpointPathEqual), nil
}

// GitlinkPaths are the gitlink paths in the output of `git ls-files --stage
// -z`, as Git wrote them: one for each stage of a conflicted gitlink. They can
// come from another machine, whose rules for paths are not this one's.
func GitlinkPaths(listed []byte) ([]string, error) {
	var links []string
	for _, entry := range bytes.Split(listed, []byte{0}) {
		if len(entry) == 0 {
			continue
		}
		// Each entry is `<mode> <object> <stage>\t<path>`.
		tab := bytes.IndexByte(entry, '\t')
		if tab < 0 {
			return nil, errors.New("failed to inspect submodules: git ls-files printed an entry with no path")
		}
		if bytes.HasPrefix(entry, []byte("160000 ")) {
			path, err := core.FromGitBytes(entry[tab+1:])
			if err != nil {
				return nil, err
			}
			links = append(links, path)
		}
	}
	return links, nil
}

// untrackedPathsWithSubmodules lists names for a retained checkout without
// inspecting the files or auditing the Git state of its submodules. A
// submodule that cannot be listed is logged and left out, so previewing the
// retained files cannot block a suspend on a stale submodule Git directory.
func untrackedPathsWithSubmodules(runner GitCommandRunner, checkout string, notices *[]string) ([]string, error) {
	paths, err := untrackedPaths(runner, checkout)
	// The scan names each folder it could not search and each submodule
	// whose .git file Git cannot open. A submodule at or below one of them
	// is not looked up again: the lookup would fail on the same folder and
	// name it a second time.
	var named []string
	if problem, ok := errors.AsType[*unreadableCheckoutError](err); ok {
		*notices = append(*notices, problem.Error())
		named = problem.Folders
	} else if err != nil {
		return nil, err
	}
	links, err := gitlinks(runner, checkout)
	if err != nil {
		return nil, err
	}
	for _, link := range links {
		if slices.ContainsFunc(named, func(folder string) bool { return checkpointPathStartsWith(link, folder) }) {
			continue
		}
		checkedOut, err := submoduleCheckedOut(runner, checkout, link)
		if problem, ok := errors.AsType[*unreadableCheckoutError](err); ok {
			*notices = append(*notices, problem.Error())
			continue
		}
		if err == nil && checkedOut {
			err = ensureNoSymlinkAncestors(checkout, gitJoin(link, ".git"))
		}
		if err != nil {
			slog.Warn("could not list retained untracked files in submodule", "checkout", checkout, "submodule", link, "error", err)
			continue
		}
		if !checkedOut {
			continue
		}
		directory := gitJoin(checkout, link)
		names, err := untrackedPathsWithSubmodules(runner, directory, notices)
		if err != nil {
			slog.Warn("could not list retained untracked files in submodule", "submodule", directory, "error", err)
			continue
		}
		for _, path := range names {
			paths = append(paths, untrackedIn(link, path))
		}
	}
	slices.SortStableFunc(paths, checkpointPathCompare)
	return slices.CompactFunc(paths, checkpointPathEqual), nil
}

// registeredSubmodules are the submodules that one version of `.gitmodules`
// registers.
type registeredSubmodules struct {
	// names maps each normalized submodule path to the submodule's name.
	names map[string]string
	// urls maps names to URLs. A submodule may have none. Names and URLs can
	// hold bytes that are not UTF-8.
	urls map[string]string
}

func (r registeredSubmodules) name(path string) (string, bool) {
	name, ok := r.names[checkpointNormalize(path)]
	return name, ok
}

// readGitmodules reads the version of `.gitmodules` that currentGitmodules or
// committedGitmodules names. It fails unless it can read every path, because a
// caller would pass over the submodules it left out. It accepts any URL.
func readGitmodules(runner GitCommandRunner, checkout string, version []string) (registeredSubmodules, error) {
	registered := registeredSubmodules{names: map[string]string{}, urls: map[string]string{}}
	if version == nil {
		return registered, nil
	}
	// --get-regexp succeeds with only the entries before the first line that
	// Git cannot parse in a blob, and in some locales it leaves out names that
	// are not UTF-8. --list does neither.
	settings, err := submoduleGit(runner, checkout, slices.Concat([]string{"config"}, version, []string{"--null", "--list"}))
	if err != nil {
		return registeredSubmodules{}, fmt.Errorf("%w; stage a .gitmodules that Git can read, then try again", err)
	}
	for _, setting := range snapshotNonEmptyFields(settings, 0) {
		// Each setting is the key, a newline and the value, or only the key
		// when it has no value.
		key, value, valued := bytes.Cut(setting, []byte("\n"))
		key, found := bytes.CutPrefix(key, []byte("submodule."))
		if !found {
			continue
		}
		if name, ok := bytes.CutSuffix(key, []byte(".url")); ok && valued {
			registered.urls[string(name)] = string(value)
		}
		name, found := bytes.CutSuffix(key, []byte(".path"))
		if !found {
			continue
		}
		if !valued {
			return registeredSubmodules{}, fmt.Errorf("submodule %s has a path with no value in .gitmodules; set the path and stage the file, then try again", checkpointLossy(name))
		}
		path, err := core.FromGitBytes(value)
		if err != nil {
			return registeredSubmodules{}, err
		}
		registered.names[checkpointNormalize(path)] = string(name)
	}
	return registered, nil
}

// currentGitmodules names, as `git config` arguments, the `.gitmodules` that
// Git reads while the file is not in conflict: the one in the working tree, or
// when that is missing the one in the index, then in HEAD. It is nil when there
// is none.
func currentGitmodules(runner GitCommandRunner, checkout string) ([]string, error) {
	// Anything at this path counts, even a broken symbolic link: Git does not
	// fall back to the index for one, and readGitmodules refuses it.
	if _, err := os.Lstat(core.Join(checkout, ".gitmodules")); err == nil {
		return []string{"--file", ".gitmodules"}, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("failed to inspect submodules: %w", err)
	}
	indexed, err := submoduleGit(runner, checkout, []string{"ls-files", "--stage", "-z", "--", ".gitmodules"})
	if err != nil {
		return nil, err
	}
	if len(indexed) != 0 {
		return []string{"--blob", ":.gitmodules"}, nil
	}
	return committedGitmodules(runner, checkout)
}

// committedGitmodules names the `.gitmodules` in HEAD as currentGitmodules
// does.
func committedGitmodules(runner GitCommandRunner, checkout string) ([]string, error) {
	if head, err := headOID(runner, checkout); err != nil || head == "" {
		return nil, err
	}
	committed, err := submoduleGit(runner, checkout, []string{"ls-tree", "HEAD", "--", ".gitmodules"})
	if err != nil || len(committed) == 0 {
		return nil, err
	}
	return []string{"--blob", "HEAD:.gitmodules"}, nil
}

// gitmodulesUnmerged is whether .gitmodules is in conflict in the index.
func gitmodulesUnmerged(runner GitCommandRunner, checkout string) (bool, error) {
	unmerged, err := submoduleGit(runner, checkout, []string{"ls-files", "--unmerged", "--", ".gitmodules"})
	return len(unmerged) != 0, err
}

func submoduleGit(runner GitCommandRunner, directory string, arguments []string) ([]byte, error) {
	command := gitCommand(arguments)
	output, err := runner.Run(directory, &command)
	if err != nil {
		return nil, err
	}
	if err := ensureInspected(&output); err != nil {
		return nil, err
	}
	return output.Stdout, nil
}

func gitCommand(arguments []string) GitCommand {
	return GitCommand{Arguments: append([]string(nil), arguments...)}
}

func ensureInspected(output *GitOutput) error {
	if output.Status != 0 {
		return fmt.Errorf("failed to inspect submodules: %s", strings.TrimSpace(checkpointLossy(output.Stderr)))
	}
	return nil
}

// Snapshot inspection: the submodule and Git-structure audit an
// origin-relative workspace snapshot runs before it captures or tears down a
// checkout.

type snapshotSubmoduleInspection struct {
	// repository is the checkout inspected, from which unreadable names
	// every folder Git cannot read in it and in its submodules.
	repository            string
	unreadable            *unreadableCheckoutError
	dirty                 []string
	unregistered          []string
	initialized           []SnapshotSubmodule
	indexGitlinks         []SnapshotGitlink
	untracked             []string
	hiddenTrackedEdits    []string
	intentToAdd           [][2]string
	remoteRefsStale       bool
	uninitializedOrigins  []uninitializedOrigin
	untrackedRegistration []string
	// submoduleUninspected is whether a registered submodule could not be
	// read, so its Git directory is unknown.
	submoduleUninspected bool
	// unborn are checked-out submodules whose own branch has no commit, as
	// after `git switch --orphan` in one. A snapshot records a submodule only
	// as the commit it is on, so it has no form for one.
	unborn []string
}

// recordUnreadable keeps a refusal from Git, together with those already
// recorded, so one blocker names each folder Git cannot read at any depth,
// and returns any other error. Keep walking initialized modules so the
// structure audit recognizes their Git directories even when a worktree scan
// has already blocked capture.
func (i *snapshotSubmoduleInspection) recordUnreadable(err error) error {
	i.unreadable, err = keepUnreadable(i.repository, i.unreadable, err)
	return err
}

// inspectSnapshotSubmodules inspects the submodules of repository, the
// checkout that key names in refusals.
func inspectSnapshotSubmodules(runner GitCommandRunner, repository string, key CheckoutKey, originOverride *string, managed bool) (snapshotSubmoduleInspection, error) {
	inspection := snapshotSubmoduleInspection{repository: repository}
	if err := inspectSnapshotCheckout(runner, repository, "", originOverride, managed, &inspection); err != nil {
		return snapshotSubmoduleInspection{}, err
	}
	if len(inspection.unborn) != 0 {
		return snapshotSubmoduleInspection{}, unbornSubmodulesRefusal(key, inspection.unborn)
	}
	if inspection.unreadable != nil {
		return inspection, inspection.unreadable
	}
	return inspection, nil
}

// unbornSubmodulesRefusal names each submodule of the checkout that key
// names whose own branch has no commit.
func unbornSubmodulesRefusal(key CheckoutKey, paths []string) error {
	named := make([]string, len(paths))
	for index, path := range paths {
		named[index] = formatScopedPath(key, path)
	}
	if len(named) == 1 {
		return fmt.Errorf("submodule %s is on a branch with no commit, and a checkpoint saves a submodule only as the commit it is on; "+
			"commit in it or switch it back to a commit, then try again", named[0])
	}
	return fmt.Errorf("submodules %s are on branches with no commit, and a checkpoint saves a submodule only as the commit it is on; "+
		"commit in each or switch each back to a commit, then try again", strings.Join(named, ", "))
}

func inspectSnapshotCheckout(runner GitCommandRunner, checkout string, prefix string, originOverride *string, managed bool, inspection *snapshotSubmoduleInspection) error {
	var indexed []SnapshotGitlink
	if prefix == "" {
		links, err := snapshotIndexGitlinks(runner, checkout)
		if err != nil {
			return err
		}
		indexed = links
	}
	paths, err := gitlinks(runner, checkout)
	if err != nil {
		return err
	}
	changed, err := submoduleGit(runner, checkout, []string{
		"diff", "--cached", "--ignore-submodules=none", "--raw", "--no-renames", "--no-ext-diff", "-z",
	})
	if err != nil {
		return err
	}
	fields := snapshotNonEmptyFields(changed, 0)
	for index := 0; index+1 < len(fields); index += 2 {
		if bytes.HasPrefix(fields[index], []byte(":160000 ")) {
			path, err := core.FromGitBytes(fields[index+1])
			if err != nil {
				return err
			}
			paths = append(paths, path)
		}
	}
	slices.SortStableFunc(paths, checkpointPathCompare)
	paths = slices.CompactFunc(paths, checkpointPathEqual)
	if len(paths) == 0 {
		return nil
	}
	// Conflict markers cannot be parsed; the operation policy needs the
	// committed registration before managed abort/raw committed-only cuts.
	conflicted, err := gitmodulesUnmerged(runner, checkout)
	if err != nil {
		return err
	}
	version := currentGitmodules
	if conflicted {
		version = committedGitmodules
	}
	source, err := version(runner, checkout)
	if err != nil {
		return err
	}
	config, err := readGitmodules(runner, checkout, source)
	if err != nil {
		return err
	}
	isRegistered := func(path string) bool {
		_, ok := config.name(path)
		return ok
	}
	if managed && slices.ContainsFunc(paths, isRegistered) {
		untracked, err := submoduleGit(runner, checkout, []string{"ls-files", "--others", "--", ".gitmodules"})
		if err != nil {
			return err
		}
		if len(untracked) != 0 {
			inspection.untrackedRegistration = append(inspection.untrackedRegistration, gitJoin(prefix, ".gitmodules"))
		}
	}
	for _, link := range indexed {
		link.Path = gitJoin(prefix, link.Path)
		inspection.indexGitlinks = append(inspection.indexGitlinks, link)
	}
	// A submodule whose folder cannot be searched is recorded as unreadable
	// and left out of both lists below.
	checkedOut := map[string]bool{}
	var uninitialized []string
	for _, path := range paths {
		if !isRegistered(path) {
			continue
		}
		present, err := submoduleCheckedOut(runner, checkout, path)
		if err != nil {
			if err := inspection.recordUnreadable(err); err != nil {
				return err
			}
			inspection.submoduleUninspected = true
			continue
		}
		checkedOut[path] = present
		if !present {
			uninitialized = append(uninitialized, path)
		}
	}
	if err := inventoryUninitializedFiles(runner, checkout, prefix, uninitialized, &inspection.untracked); err != nil {
		return err
	}
	for _, path := range paths {
		named := gitJoin(prefix, path)
		name, ok := config.name(path)
		if !ok {
			inspection.unregistered = append(inspection.unregistered, named)
			continue
		}
		present, looked := checkedOut[path]
		if !looked {
			continue
		}
		directory := gitJoin(checkout, path)
		if !present {
			// Only survival of the configured local origin is audited. Native
			// submodule update later decides whether an uninitialized pin exists.
			if managed {
				if url, ok := config.urls[name]; ok {
					resolved, err := resolveSubmoduleURL(runner, checkout, url, originOverride)
					if err != nil {
						return err
					}
					if err := func() error {
						neutral, err := os.MkdirTemp("", ".tmp")
						if err != nil {
							return err
						}
						defer core.RemoveAllLeftover(neutral, core.LeftoverScratch)
						command := gitCommand([]string{"ls-remote", "--get-url", resolved})
						output, err := runner.Run(neutral, &command)
						if err != nil {
							return err
						}
						if err := ensureInspected(&output); err != nil {
							return err
						}
						effective := bytes.TrimSuffix(output.Stdout, []byte("\n"))
						route, ok, err := localOriginRoute(neutral, string(effective))
						if err != nil {
							return err
						}
						if ok {
							inspection.uninitializedOrigins = append(inspection.uninitializedOrigins, uninitializedOrigin{
								owner:     prefix,
								configKey: "submodule." + name + ".url",
								route:     route,
							})
						}
						return nil
					}(); err != nil {
						return err
					}
				}
			}
			continue
		}
		head, err := headOID(runner, directory)
		if err != nil {
			return fmt.Errorf("failed to inspect submodule %s: %w", named, err)
		}
		if head == "" {
			// Its index can stage a submodule of its own, which may be on a
			// branch with no commit too; the refusal names that one as well.
			inspection.unborn = append(inspection.unborn, named)
			if err := inspectSnapshotCheckout(runner, directory, named, nil, managed, inspection); err != nil {
				return inNestedCheckout(path, err)
			}
			continue
		}
		inspection.initialized = append(inspection.initialized, SnapshotSubmodule{Path: named, Commit: head})
		files, err := untrackedPaths(runner, directory)
		if err := inspection.recordUnreadable(err); err != nil {
			return err
		}
		for _, file := range files {
			inspection.untracked = append(inspection.untracked, untrackedIn(named, file))
		}
		if managed {
			hidden, err := HiddenTrackedPaths(runner, directory)
			if err != nil {
				return inNestedCheckout(path, err)
			}
			for _, file := range hidden {
				inspection.hiddenTrackedEdits = append(inspection.hiddenTrackedEdits, gitJoin(named, file))
			}
			intent, err := intentToAddPaths(runner, directory)
			if err != nil {
				return inNestedCheckout(path, err)
			}
			for _, file := range intent {
				inspection.intentToAdd = append(inspection.intentToAdd, [2]string{named, file})
			}
			dirty, err := statusDirty(runner, directory, []string{
				"status", "--porcelain", "--untracked-files=no", "--ignore-submodules=none",
			}, false, "inspect submodules")
			if err := inspection.recordUnreadable(err); err != nil {
				return err
			}
			tips, err := snapshotGitlinkCommits(runner, checkout, path)
			if err != nil {
				return err
			}
			tips = append(tips, head)
			delta, stale, err := submoduleSelectionHasDelta(runner, directory, tips)
			if err != nil {
				return inNestedCheckout(path, err)
			}
			inspection.remoteRefsStale = inspection.remoteRefsStale || stale
			if dirty || delta {
				inspection.dirty = append(inspection.dirty, named)
			}
		}
		if err := inspectSnapshotCheckout(runner, directory, named, nil, managed, inspection); err != nil {
			return inNestedCheckout(path, err)
		}
	}
	return nil
}

// snapshotGitlinkCommits are the objects needed from this submodule:
// committed and staged gitlinks. HEAD may have no entry for a newly added
// submodule; conflicted stages all count.
func snapshotGitlinkCommits(runner GitCommandRunner, checkout string, path string) ([]string, error) {
	type gitlinkQuery struct {
		arguments []string
		oidIndex  int
	}
	queries := []gitlinkQuery{{[]string{"ls-files", "--stage", "-z", "--"}, 1}}
	head, err := headOID(runner, checkout)
	if err != nil {
		return nil, err
	}
	if head != "" {
		queries = append(queries, gitlinkQuery{[]string{"ls-tree", "-z", "HEAD", "--"}, 2})
	}
	commits := []string{}
	for _, query := range queries {
		arguments := append([]string{"--literal-pathspecs"}, query.arguments...)
		arguments = append(arguments, path)
		output, err := runner.Run(checkout, &GitCommand{Arguments: arguments})
		if err != nil {
			return nil, err
		}
		if err := ensureInspected(&output); err != nil {
			return nil, err
		}
		for _, entry := range bytes.Split(output.Stdout, []byte{0}) {
			if !bytes.HasPrefix(entry, []byte("160000 ")) {
				continue
			}
			header, _, _ := bytes.Cut(entry, []byte("\t"))
			fields := bytes.Split(header, []byte(" "))
			if query.oidIndex >= len(fields) {
				return nil, errors.New("missing gitlink object")
			}
			oid, err := gitDecodeUTF8(fields[query.oidIndex])
			if err != nil {
				return nil, err
			}
			commits = append(commits, oid)
		}
	}
	return commits, nil
}

// inventoryUninitializedFiles lists the ordinary files that uninitialized
// gitlinks hide from Git. It inspects all nonempty directories through one
// private index, without copying an index for absent or empty paths. NUL
// stdin avoids argument limits and preserves native paths.
func inventoryUninitializedFiles(runner GitCommandRunner, checkout string, prefix string, paths []string, untracked *[]string) error {
	var directories []string
	for _, path := range paths {
		location := gitJoin(checkout, path)
		metadata, err := os.Lstat(location)
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			continue
		}
		// Git decides what a folder that cannot be searched hides.
		if errors.Is(err, fs.ErrPermission) {
			directories = append(directories, path)
			continue
		}
		if err != nil {
			return fmt.Errorf("inspect uninitialized module directory: %w", err)
		}
		if !metadata.IsDir() {
			directories = append(directories, path)
			continue
		}
		entries, err := os.ReadDir(location)
		if err != nil && !errors.Is(err, fs.ErrPermission) {
			return err
		}
		if err != nil || len(entries) > 0 {
			directories = append(directories, path)
		}
	}
	slices.SortStableFunc(directories, checkpointPathCompare)
	directories = slices.CompactFunc(directories, checkpointPathEqual)
	if len(directories) == 0 {
		return nil
	}
	index, err := privateIndex(runner, checkout)
	if err != nil {
		return err
	}
	defer index.remove()
	env := [][2]string{{"GIT_INDEX_FILE", index.path}}
	var stdin []byte
	for _, path := range directories {
		text, err := slashPath(path)
		if err != nil {
			return err
		}
		stdin = append(stdin, text...)
		stdin = append(stdin, 0)
	}
	removed, err := runner.Run(checkout, &GitCommand{
		Arguments: []string{"update-index", "--force-remove", "-z", "--stdin"},
		Env:       slices.Clone(env),
		Stdin:     stdin,
	})
	if err != nil {
		return err
	}
	if err := ensureInspected(&removed); err != nil {
		return err
	}
	selected := func(path string) bool {
		return slices.ContainsFunc(directories, func(dir string) bool { return checkpointPathStartsWith(path, dir) })
	}
	listed, err := scanUntracked(runner, checkout, env)
	if err != nil {
		return err
	}
	files, err := scanPaths(listed.files)
	if err != nil {
		return err
	}
	for _, path := range files {
		if selected(path) {
			*untracked = append(*untracked, gitJoin(prefix, path))
		}
	}
	if listed.skipped != "" {
		// The skipped folder may be below any of these directories.
		for _, dir := range directories {
			*untracked = append(*untracked, gitJoin(prefix, dir)+"/")
		}
	}
	return nil
}

type snapshotGitStructure struct {
	directories []string
	worktrees   []UnrepresentedWorktree
	// unreadable is the worktree registrations in the checkout that cannot
	// be read, other than those of its common Git directory, which
	// registeredWorktreePaths reports.
	unreadable *unreadableCheckoutError
}

type structuralInspection struct {
	runner        GitCommandRunner
	handled       []string
	rootWorktrees []string
	seenAdmins    []string
	directories   []string
	worktrees     []UnrepresentedWorktree
	unreadable    *unreadableCheckoutError
	checkout      string
	// gitDir is the checkout's own private Git directory.
	gitDir string
	// repository is checkout as the caller names it, which unreadable
	// names too.
	repository string
	// Only a submodule's .git file names its Git directory, and only a
	// linked worktree's folder shows whether it is still there. While a
	// folder that cannot be searched hides either, any unclaimed Git
	// directory or worktree registration may be that repository's, so none
	// is reported; the unreadable folder already blocks, and the next
	// inventory after it is fixed reports the rest.
	unclaimedUnknown bool
}

// removedByTeardown is whether path is under what teardown removes: the
// checkout and its private Git directory, even for a legacy linked checkout
// whose shared common directory is elsewhere.
func (s *structuralInspection) removedByTeardown(path string) bool {
	return checkpointPathStartsWith(path, s.checkout) || checkpointPathStartsWith(path, s.gitDir)
}

func snapshotPathSetContains(set []string, path string) bool {
	return slices.ContainsFunc(set, func(entry string) bool { return checkpointPathEqual(entry, path) })
}

// snapshotPathSetInsert adds path to a sorted path set, reporting whether
// it was new.
func snapshotPathSetInsert(set *[]string, path string) bool {
	index, found := slices.BinarySearchFunc(*set, path, checkpointPathCompare)
	if found {
		return false
	}
	*set = slices.Insert(*set, index, path)
	return true
}

func structuralEntries(path string) ([]fs.DirEntry, error) {
	entries, err := os.ReadDir(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list structural Git state: %w", err)
	}
	// os.ReadDir sorts by file name, as the Rust code does.
	return entries, nil
}

// isEmptyRegularFile is whether path itself, not what a link leads to, is a
// regular file with no content.
func isEmptyRegularFile(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode().IsRegular() && info.Size() == 0
}

func (s *structuralInspection) modules(path string) error {
	entries, err := structuralEntries(path)
	if errors.Is(err, syscall.ENOTDIR) && isEmptyRegularFile(path) {
		// A Linux bubblewrap sandbox materializes a missing read-only path as
		// an empty file; it holds no submodule admin directory.
		slog.Warn("ignoring empty regular file at Git modules path", "path", path)
		return nil
	}
	// A folder that cannot be listed or searched may hide the Git directory
	// of the submodule that could not be read; see unclaimedUnknown.
	if errors.Is(err, fs.ErrPermission) && s.unclaimedUnknown {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		entryPath, err := core.Canonicalize(gitJoin(path, entry.Name()))
		if errors.Is(err, fs.ErrPermission) && s.unclaimedUnknown {
			continue
		}
		if err != nil {
			return err
		}
		switch {
		case snapshotPathSetContains(s.handled, entryPath):
			if err := s.admin(entryPath, false); err != nil {
				return err
			}
		case slices.ContainsFunc(s.handled, func(handled string) bool { return checkpointPathStartsWith(handled, entryPath) }):
			if err := s.modules(entryPath); err != nil {
				return err
			}
		case s.unclaimedUnknown:
			// It may be the hidden submodule's; see unclaimedUnknown.
		default:
			// Presence alone blocks deletion; never inspect refs/index/operations.
			snapshotPathSetInsert(&s.directories, entryPath)
			if err := s.admin(entryPath, false); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *structuralInspection) admin(path string, root bool) error {
	if !snapshotPathSetInsert(&s.seenAdmins, path) {
		return nil
	}
	if snapshotPathSetContains(s.handled, path) {
		presence, err := gitPresencePaths(s.runner, path)
		if err != nil {
			return err
		}
		for _, entry := range presence {
			snapshotPathSetInsert(&s.directories, entry)
		}
	}
	if err := s.modules(gitJoin(path, "modules")); err != nil {
		return err
	}
	registrations, unreadable, err := readWorktreeRegistrations(path)
	if err != nil {
		return err
	}
	if len(unreadable) > 0 && (!root || !s.unclaimedUnknown) {
		// The checkout's own registrations that cannot be read already block
		// as unreadable and set unclaimedUnknown. Those in another Git
		// directory, such as a submodule's, hide only that repository's
		// worktrees, which nothing else claims, so the rest are still
		// inspected.
		err := unreadableRegistrationsError(s.repository, s.checkout, path, unreadable)
		if s.unreadable, err = keepUnreadable(s.repository, s.unreadable, err); err != nil {
			return err
		}
	}
	for _, registration := range registrations {
		// A registration that is a link is reported where it is, and read
		// where it leads, as Git reads it. The scan follows it only where
		// teardown removes what it leads to as well; elsewhere teardown
		// removes only the link, and what it leads to is not inspected.
		admin, err := core.Canonicalize(registration.admin)
		if err != nil {
			return err
		}
		inside := checkpointPathEqual(admin, registration.admin)
		if root && snapshotPathSetContains(s.rootWorktrees, admin) {
			if inside {
				if err := s.admin(admin, true); err != nil {
					return err
				}
			}
			continue
		}
		if s.unclaimedUnknown {
			// It may be the hidden worktree's; see unclaimedUnknown.
			continue
		}
		if registration.missing {
			snapshotPathSetInsert(&s.directories, registration.admin)
		} else {
			link, err := core.FromGitBytes(registration.gitdir)
			if err != nil {
				return err
			}
			if !snapshotIsAbsolute(link) {
				link = gitJoin(admin, link)
			}
			checkout, ok := checkpointParent(link)
			if !ok {
				return errors.New("worktree registration has no checkout")
			}
			canMoveInside := root &&
				checkpointIsDir(checkout) &&
				!checkpointPathStartsWith(checkout, s.checkout) &&
				!checkpointExists(gitJoin(checkout, ".gitmodules")) &&
				!checkpointExists(gitJoin(admin, "modules"))
			s.worktrees = append(s.worktrees, UnrepresentedWorktree{
				GitDir:        path,
				Locked:        checkpointExists(gitJoin(admin, "locked")),
				Path:          checkout,
				CanMoveInside: canMoveInside,
			})
		}
		if !inside && !s.removedByTeardown(admin) {
			continue
		}
		if err := s.modules(gitJoin(admin, "modules")); err != nil {
			return err
		}
	}
	return nil
}

func inspectSnapshotGitStructure(runner GitCommandRunner, repository string, roots []string, initializedModules []string, unclaimedUnknown bool) (snapshotGitStructure, error) {
	checkout, err := core.Canonicalize(repository)
	if err != nil {
		return snapshotGitStructure{}, err
	}
	gitDir, common, err := gitDirectories(runner, checkout)
	if err != nil {
		return snapshotGitStructure{}, err
	}
	if gitDir, err = core.Canonicalize(gitDir); err != nil {
		return snapshotGitStructure{}, err
	}
	if common, err = core.Canonicalize(common); err != nil {
		return snapshotGitStructure{}, err
	}
	inspection := structuralInspection{runner: runner, checkout: checkout, gitDir: gitDir, repository: repository, unclaimedUnknown: unclaimedUnknown}
	for _, path := range roots {
		privateDir, err := gitDirectory(runner, path)
		if err != nil {
			return snapshotGitStructure{}, err
		}
		admin, err := core.Canonicalize(privateDir)
		if err != nil {
			return snapshotGitStructure{}, err
		}
		snapshotPathSetInsert(&inspection.handled, admin)
		snapshotPathSetInsert(&inspection.rootWorktrees, admin)
	}
	for _, path := range initializedModules {
		privateDir, err := gitDirectory(runner, path)
		if err != nil {
			return snapshotGitStructure{}, err
		}
		admin, err := core.Canonicalize(privateDir)
		if err != nil {
			return snapshotGitStructure{}, err
		}
		snapshotPathSetInsert(&inspection.handled, admin)
	}
	// Only what teardown removes is scanned; see removedByTeardown.
	var admins []string
	for _, path := range inspection.handled {
		if inspection.removedByTeardown(path) {
			admins = append(admins, path)
		}
	}
	for _, admin := range admins {
		if err := inspection.admin(admin, checkpointPathEqual(admin, common)); err != nil {
			return snapshotGitStructure{}, err
		}
	}
	slices.SortStableFunc(inspection.worktrees, func(left, right UnrepresentedWorktree) int {
		if order := checkpointPathCompare(left.GitDir, right.GitDir); order != 0 {
			return order
		}
		return checkpointPathCompare(left.Path, right.Path)
	})
	inspection.worktrees = slices.Compact(inspection.worktrees)
	return snapshotGitStructure{
		directories: inspection.directories,
		worktrees:   inspection.worktrees,
		unreadable:  inspection.unreadable,
	}, nil
}

func snapshotIndexGitlinks(runner GitCommandRunner, checkout string) ([]SnapshotGitlink, error) {
	output, err := runner.Run(checkout, &GitCommand{Arguments: []string{"ls-files", "--stage", "-z"}})
	if err != nil {
		return nil, err
	}
	if err := ensureInspected(&output); err != nil {
		return nil, err
	}
	gitlinks := []SnapshotGitlink{}
	conflicted := false
	for _, entry := range bytes.Split(output.Stdout, []byte{0}) {
		if !bytes.HasPrefix(entry, []byte("160000 ")) {
			continue
		}
		tab := bytes.IndexByte(entry, '\t')
		if tab < 0 {
			return nil, errors.New("missing gitlink path")
		}
		header, err := gitDecodeUTF8(entry[:tab])
		if err != nil {
			return nil, err
		}
		fields := strings.Fields(header)
		if len(fields) > 2 && fields[2] != "0" {
			conflicted = true
			continue
		}
		if len(fields) > 2 {
			path, err := core.FromGitBytes(entry[tab+1:])
			if err != nil {
				return nil, err
			}
			if len(fields) < 2 {
				return nil, errors.New("missing gitlink object")
			}
			gitlinks = append(gitlinks, SnapshotGitlink{Path: path, Commit: fields[1]})
		}
	}
	if !conflicted {
		return gitlinks, nil
	}
	conflicts, err := conflictEntries(runner, checkout, nil)
	if err != nil {
		return nil, err
	}
	for _, entry := range conflicts {
		if entry.Mode == "160000" {
			gitlinks = append(gitlinks, SnapshotGitlink{Path: entry.Path, Commit: entry.Object})
		}
	}
	slices.SortFunc(gitlinks, func(left, right SnapshotGitlink) int { return strings.Compare(left.Path, right.Path) })
	return gitlinks, nil
}

// snapshotTreeGitlinks is every gitlink of tree.
func snapshotTreeGitlinks(runner GitCommandRunner, checkout string, tree string) ([]SnapshotGitlink, error) {
	output, err := submoduleGit(runner, checkout, []string{"ls-tree", "-r", "-z", tree})
	if err != nil {
		return nil, err
	}
	gitlinks := []SnapshotGitlink{}
	for _, entry := range bytes.Split(output, []byte{0}) {
		link, found := bytes.CutPrefix(entry, []byte("160000 commit "))
		if !found {
			continue
		}
		commit, name, _ := bytes.Cut(link, []byte("\t"))
		path, err := core.FromGitBytes(name)
		if err != nil {
			return nil, err
		}
		gitlinks = append(gitlinks, SnapshotGitlink{Path: path, Commit: string(commit)})
	}
	return gitlinks, nil
}

// Remove only Git's line ending. On Unix a final CR belongs to the name.
func submoduleTopLevel(output []byte) (string, error) {
	line := bytes.TrimSuffix(output, []byte("\n"))
	if runtime.GOOS == "windows" && len(line) < len(output) {
		line = bytes.TrimSuffix(line, []byte("\r"))
	}
	return core.FromGitBytes(line)
}
