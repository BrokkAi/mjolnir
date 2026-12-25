// Port of mj-checkpoint/src/checkpoint/submodules.rs.
//
// Submodule rules for a repository snapshot.
//
// A snapshot records each gitlink as the commit the superproject points to,
// never the files in the submodule's own working tree.

package checkpoint

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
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
func InspectSubmodules(runner GitCommandRunner, repository string) (SubmoduleInspection, error) {
	output, err := submoduleGit(runner, repository, []string{"rev-parse", "--show-toplevel"})
	if err != nil {
		return SubmoduleInspection{}, err
	}
	topLevel, err := core.FromGitBytes(bytes.TrimSuffix(output, []byte("\n")))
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
// outermost top level.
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
	for _, gitlink := range links {
		named := core.Join(prefix, gitlink)
		if _, ok := registered.name(gitlink); !ok && !conflicted {
			inspection.Unregistered = append(inspection.Unregistered, named)
			continue
		}
		// A submodule that was never checked out has no work to lose.
		checkedOut, err := submoduleCheckedOut(checkout, gitlink)
		if err != nil {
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
		if err != nil {
			return err
		}
		if dirty {
			inspection.Dirty = append(inspection.Dirty, named)
		}
		if err := inspectCheckout(runner, submodule, named, inspection); err != nil {
			return err
		}
	}
	return nil
}

// submoduleCheckedOut reports whether the submodule at link in checkout was
// ever checked out, which is whether Git finds link/.git. A folder that cannot
// be searched hides the answer, and the submodule may hold work, so that is an
// unreadable checkout rather than a submodule never checked out.
func submoduleCheckedOut(checkout string, link string) (bool, error) {
	gitFile := gitJoin(link, ".git")
	metadata, err := gitWorktreeEntry(checkout, gitFile)
	if errors.Is(err, fs.ErrPermission) {
		cause := err
		if lookup, ok := errors.AsType[*fs.PathError](err); ok {
			cause = lookup.Err
		}
		problem := fmt.Sprintf("%s: %v", gitFile, cause)
		return false, &unreadableCheckoutError{Checkout: checkout, Folders: []string{hidingFolder(err)}, Problems: problem}
	}
	if err != nil || metadata == nil {
		return false, err
	}
	if !core.ModeIsLink(metadata.Mode()) {
		return true, nil
	}
	// Git follows a .git link and takes a dangling one as never checked out.
	_, err = os.Stat(gitJoin(checkout, gitFile))
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR):
		return false, nil
	case errors.Is(err, fs.ErrPermission):
		return false, &unreadableCheckoutError{Checkout: checkout, Folders: []string{link}, Problems: err.Error()}
	}
	return false, err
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
	if problem, ok := errors.AsType[*unreadableCheckoutError](err); ok {
		*notices = append(*notices, problem.Error())
	} else if err != nil {
		return nil, err
	}
	links, err := gitlinks(runner, checkout)
	if err != nil {
		return nil, err
	}
	for _, link := range links {
		checkedOut, err := submoduleCheckedOut(checkout, link)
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
	// uninspectedSubmodules are the folders, joined without resolving
	// links, of submodules Git could not look up because a folder cannot be
	// searched.
	uninspectedSubmodules []string
}

// Keep walking initialized modules so the structure audit recognizes their
// Git directories even when a worktree scan has already blocked capture.
func (i *snapshotSubmoduleInspection) recordUnreadable(err error) bool {
	problem, ok := errors.AsType[*unreadableCheckoutError](err)
	if ok && i.unreadable == nil {
		i.unreadable = problem
	}
	return ok
}

func inspectSnapshotSubmodules(runner GitCommandRunner, repository string, originOverride *string, managed bool) (snapshotSubmoduleInspection, error) {
	var inspection snapshotSubmoduleInspection
	if err := inspectSnapshotCheckout(runner, repository, "", originOverride, managed, &inspection); err != nil {
		return snapshotSubmoduleInspection{}, err
	}
	if inspection.unreadable != nil {
		return inspection, inspection.unreadable
	}
	return inspection, nil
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
		present, err := submoduleCheckedOut(checkout, path)
		if err != nil {
			if !inspection.recordUnreadable(err) {
				return err
			}
			// The structure audit must not offer this submodule's Git
			// directory for removal. Only the checkout is resolved: links
			// in a folder that cannot be searched cannot be.
			parent, err := core.Canonicalize(checkout)
			if err != nil {
				return err
			}
			inspection.uninspectedSubmodules = append(inspection.uninspectedSubmodules, filepath.Join(parent, filepath.FromSlash(path)))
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
		headBytes, err := submoduleGit(runner, directory, []string{"rev-parse", "HEAD"})
		if err != nil {
			return err
		}
		headText, err := gitDecodeUTF8(headBytes)
		if err != nil {
			return err
		}
		head := strings.TrimSpace(headText)
		inspection.initialized = append(inspection.initialized, SnapshotSubmodule{Path: named, Commit: head})
		files, err := untrackedPaths(runner, directory)
		if err != nil && !inspection.recordUnreadable(err) {
			return err
		}
		for _, file := range files {
			inspection.untracked = append(inspection.untracked, untrackedIn(named, file))
		}
		if managed {
			hidden, err := HiddenTrackedPaths(runner, directory)
			if err != nil {
				return err
			}
			for _, file := range hidden {
				inspection.hiddenTrackedEdits = append(inspection.hiddenTrackedEdits, gitJoin(named, file))
			}
			intent, err := intentToAddPaths(runner, directory)
			if err != nil {
				return err
			}
			for _, file := range intent {
				inspection.intentToAdd = append(inspection.intentToAdd, [2]string{named, file})
			}
			dirty, err := statusDirty(runner, directory, []string{
				"status", "--porcelain", "--untracked-files=no", "--ignore-submodules=none",
			}, false, "inspect submodules")
			if err != nil && !inspection.recordUnreadable(err) {
				return err
			}
			tips, err := snapshotGitlinkCommits(runner, checkout, path)
			if err != nil {
				return err
			}
			tips = append(tips, head)
			delta, stale, err := submoduleSelectionHasDelta(runner, directory, tips)
			if err != nil {
				return err
			}
			inspection.remoteRefsStale = inspection.remoteRefsStale || stale
			if dirty || delta {
				inspection.dirty = append(inspection.dirty, named)
			}
		}
		if err := inspectSnapshotCheckout(runner, directory, named, nil, managed, inspection); err != nil {
			return err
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
}

type structuralInspection struct {
	runner  GitCommandRunner
	handled []string
	// uninspected are the folders of submodules Git could not look up.
	// Whether a Git directory whose core.worktree names one is in use is
	// unknown, so neither it nor anything below it is reported; the
	// unreadable folder already blocks.
	uninspected   []string
	rootWorktrees []string
	seenAdmins    []string
	directories   []string
	worktrees     []UnrepresentedWorktree
	checkout      string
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
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		entryPath, err := core.Canonicalize(gitJoin(path, entry.Name()))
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
		default:
			owned, err := s.ownedByUninspected(entryPath)
			if err != nil {
				return err
			}
			if owned {
				continue
			}
			holds, err := s.holdsUninspected(entryPath)
			if err != nil {
				return err
			}
			if holds {
				if err := s.modules(entryPath); err != nil {
					return err
				}
				continue
			}
			// Presence alone blocks deletion; never inspect refs/index/operations.
			snapshotPathSetInsert(&s.directories, entryPath)
			if err := s.admin(entryPath, false); err != nil {
				return err
			}
		}
	}
	return nil
}

// ownedByUninspected is whether the Git directory at path works for the
// folder of a submodule Git could not look up, as its core.worktree says.
func (s *structuralInspection) ownedByUninspected(path string) (bool, error) {
	if len(s.uninspected) == 0 {
		return false, nil
	}
	output, err := runGit(s.runner, s.checkout, []string{"config", "--file", gitJoin(path, "config"), "--get", "core.worktree"}, nil)
	if err != nil {
		return false, err
	}
	switch output.Status {
	case 0:
	case 1:
		// Not set, or no configuration: not a submodule's Git directory.
		return false, nil
	default:
		return false, gitFailure("read core.worktree", &output)
	}
	worktree, err := core.FromGitBytes(bytes.TrimSuffix(output.Stdout, []byte("\n")))
	if err != nil {
		return false, err
	}
	worktree = filepath.FromSlash(worktree)
	if !filepath.IsAbs(worktree) {
		// Git takes a relative core.worktree from the Git directory.
		worktree = filepath.Join(path, worktree)
	}
	return snapshotPathSetContains(s.uninspected, filepath.Clean(worktree)), nil
}

// holdsUninspected is whether path is a folder that only groups Git
// directories, like .git/modules/vendor for a submodule named vendor/sub,
// with one below it that ownedByUninspected leaves out.
func (s *structuralInspection) holdsUninspected(path string) (bool, error) {
	if len(s.uninspected) == 0 {
		return false, nil
	}
	for _, name := range []string{"HEAD", "config"} {
		_, err := os.Lstat(gitJoin(path, name))
		if err == nil {
			return false, nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return false, fmt.Errorf("list structural Git state: %w", err)
		}
	}
	entries, err := structuralEntries(path)
	if err != nil {
		return false, err
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		child, err := core.Canonicalize(gitJoin(path, entry.Name()))
		if err != nil {
			return false, err
		}
		owned, err := s.ownedByUninspected(child)
		if err != nil || owned {
			return owned, err
		}
		holds, err := s.holdsUninspected(child)
		if err != nil || holds {
			return holds, err
		}
	}
	return false, nil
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
	entries, err := structuralEntries(gitJoin(path, "worktrees"))
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		admin, err := core.Canonicalize(gitJoin(gitJoin(path, "worktrees"), entry.Name()))
		if err != nil {
			return err
		}
		if root && snapshotPathSetContains(s.rootWorktrees, admin) {
			if err := s.admin(admin, true); err != nil {
				return err
			}
			continue
		}
		raw, err := os.ReadFile(gitJoin(admin, "gitdir"))
		switch {
		case err == nil:
			link, err := core.FromGitBytes(bytes.TrimSuffix(raw, []byte("\n")))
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
		case errors.Is(err, fs.ErrNotExist):
			snapshotPathSetInsert(&s.directories, admin)
		default:
			return fmt.Errorf("read worktree registration path: %w", err)
		}
		if err := s.modules(gitJoin(admin, "modules")); err != nil {
			return err
		}
	}
	return nil
}

func inspectSnapshotGitStructure(runner GitCommandRunner, checkout string, roots []string, initializedModules []string, uninspectedSubmodules []string) (snapshotGitStructure, error) {
	checkout, err := core.Canonicalize(checkout)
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
	inspection := structuralInspection{runner: runner, checkout: checkout}
	for _, path := range roots {
		privateDir, _, err := gitDirectories(runner, path)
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
		privateDir, _, err := gitDirectories(runner, path)
		if err != nil {
			return snapshotGitStructure{}, err
		}
		admin, err := core.Canonicalize(privateDir)
		if err != nil {
			return snapshotGitStructure{}, err
		}
		snapshotPathSetInsert(&inspection.handled, admin)
	}
	for _, path := range uninspectedSubmodules {
		snapshotPathSetInsert(&inspection.uninspected, filepath.Clean(path))
	}
	// The private root admin is deleted even for a legacy linked checkout;
	// its shared common directory outside these physical roots is not
	// scanned.
	var admins []string
	for _, path := range inspection.handled {
		if checkpointPathStartsWith(path, checkout) || checkpointPathStartsWith(path, gitDir) {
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
