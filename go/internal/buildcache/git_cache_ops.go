// The Git clone cache's operations on its files. They run on the machine that
// holds the cache: in this process for this computer's containers, and inside
// mj-worker on an SSH container host (git_cache_remote.go).
//
// Layout under the cache root:
//
//	mirrors/<key>/{repo.git,generation,last-used}  shared mirrors
//	cutoffs/<key>/{repo.git,last-used}             history-cutoff repositories
//	sessions/<session>/<name>.git                  mounted snapshots
//	session-engines/<session>                      the engine that owns a session
//	locks/                                         one lock per mirror and cutoff, and one for cleanup
//
// Work is built under a `.partial-` name and renamed into place, and eviction
// renames to `.trash-` before deleting, so a reader sees a whole entry or none.

package buildcache

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// sessionPreparationGrace is how long a session without a container keeps its
// snapshot, counted from its preparation.
const sessionPreparationGrace = 24 * time.Hour

// gitCacheUnusedLifetime is how long an unused mirror or cutoff is kept.
const gitCacheUnusedLifetime = 30 * 24 * time.Hour

// gitCacheGcInterval is how often a launch cleans a host's cache.
const gitCacheGcInterval = 24 * time.Hour

// gitCachePrepare populates one session snapshot from a shared mirror.
type gitCachePrepare struct {
	CacheRoot string `json:"cache_root"`
	Key       string `json:"key"`
	Source    string `json:"source"`
	Snapshot  string `json:"snapshot"`
	// tokenSource gives the network Git commands the GitHub token; nothing
	// else consults it, so a warm cache never looks the token up. It does not
	// cross to an SSH host: the request says TokenPending instead, and the
	// helper asks for the token (ErrGitCacheTokenRequired) before its first network
	// command. The controller then sends Token, nil for no token, and the
	// mirror generation the first request observed as ObservedGeneration, so
	// a refresh that another preparation published in between still
	// satisfies this one.
	tokenSource        core.GithubTokenSource
	TokenPending       bool    `json:"token_pending,omitempty"`
	Token              *string `json:"token,omitempty"`
	ObservedGeneration *string `json:"observed_generation,omitempty"`
	// SSHCommand is how Git reaches an SSH remote, as the controller decided
	// it. Empty leaves the host's GIT_SSH_COMMAND as it is: on this computer
	// that is the operator's own command, inherited exactly.
	SSHCommand string `json:"ssh_command,omitempty"`
	SourceID   string `json:"source_id"`
	HostOnly   bool   `json:"host_only,omitempty"`
	ExactRef   string `json:"exact_ref,omitempty"`
	CutoffKey  string `json:"cutoff_key,omitempty"`
	// Cutoff is a history cutoff's head, then its base.
	Cutoff   []string `json:"cutoff,omitempty"`
	Engine   string   `json:"engine,omitempty"`
	StaleCap int      `json:"stale_lock_attempts"`
}

func (p gitCachePrepare) run(executor core.CommandExecutor) (err error) {
	for _, commit := range p.Cutoff {
		if commit == "" || strings.Trim(commit, "0123456789abcdef") != "" {
			return errors.New("invalid history cutoff commit")
		}
	}
	git := cacheGit{executor: executor, purpose: fmt.Sprintf("prepare cached Git objects for %s", core.DisplayURL(p.Source)),
		token: p.tokenSource.Once(), sshCommand: p.SSHCommand}
	root := p.CacheRoot
	sessionRoot := filepath.Dir(p.Snapshot)
	for _, directory := range []string{
		filepath.Join(root, "mirrors"), filepath.Join(root, "cutoffs"), filepath.Join(root, "locks"),
		filepath.Join(root, "session-engines"), sessionRoot,
	} {
		if err := os.MkdirAll(directory, 0o700); err != nil {
			return err
		}
	}
	// The session root's own time is its preparation stamp: until the
	// container exists, it is what keeps the cleanup from treating the root as
	// an orphan.
	now := time.Now()
	if err := os.Chtimes(sessionRoot, now, now); err != nil {
		return err
	}
	if p.Engine != "" {
		record := filepath.Join(root, "session-engines", filepath.Base(sessionRoot))
		if err := os.WriteFile(record, []byte(p.Engine+"\n"), 0o600); err != nil {
			return err
		}
	}
	entry := filepath.Join(root, "mirrors", p.Key)
	// An overlapping refresh of the same requested URL satisfies this request
	// too. GitHub URLs with different transports still share one mirror. The
	// locked read is authoritative; this optimistic read may race eviction or
	// publication.
	observed := p.observedGeneration()

	// Staging directories and the partial snapshot go when this call ends, on
	// every path. Locks are released first (defers run last in, first out).
	var temporaries []string
	defer func() {
		for _, temporary := range temporaries {
			if removeErr := removeCacheTree(temporary); removeErr != nil && err == nil {
				err = removeErr
			}
		}
	}()

	var cutoffLock *cacheLock
	var cutoffEntry, cutoffRepo string
	if p.CutoffKey != "" {
		cutoffLock, err = acquireCacheLock(executor, filepath.Join(root, "locks", "cutoff-"+p.CutoffKey), p.StaleCap)
		if err != nil {
			return err
		}
		defer cutoffLock.releaseAtExit()
		cutoffEntry = filepath.Join(root, "cutoffs", p.CutoffKey)
		cutoffRepo = filepath.Join(cutoffEntry, "repo.git")
	}
	snapshotPartial := p.Snapshot + ".partial-" + strconv.Itoa(os.Getpid())
	temporaries = append(temporaries, snapshotPartial)

	if p.CutoffKey == "" || !isDirectory(cutoffRepo) {
		mirrorLock, err := acquireCacheLock(executor, filepath.Join(root, "locks", p.Key), p.StaleCap)
		if err != nil {
			return err
		}
		defer mirrorLock.releaseAtExit()
		parent, prefix := filepath.Join(root, "mirrors"), p.Key
		if p.CutoffKey != "" {
			parent, prefix = filepath.Join(root, "cutoffs"), p.CutoffKey
		}
		staging, err := os.MkdirTemp(parent, prefix+".partial-"+strconv.Itoa(os.Getpid())+"-*")
		if err != nil {
			return err
		}
		temporaries = append(temporaries, staging)
		if err := p.refreshMirror(git, entry, staging, observed); err != nil {
			return err
		}
		if err := touchFile(filepath.Join(entry, "last-used")); err != nil {
			return err
		}
		// Own every object and ref before releasing the mirror to refresh or
		// eviction. Git hardlinks immutable objects; this private repository
		// needs no shared lock while building a cutoff repository or making
		// the mounted snapshot readable.
		pinned := filepath.Join(staging, "pinned.git")
		if _, err := git.run("clone", "--mirror", "--local", "--", filepath.Join(entry, "repo.git"), pinned); err != nil {
			return err
		}
		if err := mirrorLock.release(); err != nil {
			return err
		}
		if p.CutoffKey == "" {
			if err := p.pinExactCommit(git, pinned); err != nil {
				return err
			}
			if err := removeCacheTrees(p.Snapshot, snapshotPartial); err != nil {
				return err
			}
			if err := renameCacheEntry(pinned, snapshotPartial); err != nil {
				return err
			}
		} else if err := p.buildCutoff(git, staging, pinned, cutoffEntry); err != nil {
			return err
		}
	}
	if p.CutoffKey != "" {
		if err := touchFile(filepath.Join(cutoffEntry, "last-used")); err != nil {
			return err
		}
		if err := removeCacheTrees(p.Snapshot, snapshotPartial); err != nil {
			return err
		}
		if _, err := git.run("clone", "--mirror", "--local", "--", cutoffRepo, snapshotPartial); err != nil {
			return err
		}
		if err := cutoffLock.release(); err != nil {
			return err
		}
	}
	if err := renameCacheEntry(snapshotPartial, p.Snapshot); err != nil {
		return err
	}
	// A bind mount can expose the host owner as container root, while the
	// worker runs as an unprivileged user. The private cache parents still
	// protect these files on the host; the mounted session subtree must be
	// readable.
	if err := makeReadable(p.Snapshot); err != nil {
		return err
	}
	return allowSearch(sessionRoot)
}

// observedGeneration is the mirror generation this preparation started from:
// the one its first request read, or the current one.
func (p gitCachePrepare) observedGeneration() string {
	if p.ObservedGeneration != nil {
		return *p.ObservedGeneration
	}
	return readCacheText(filepath.Join(p.CacheRoot, "mirrors", p.Key, "generation"))
}

// refreshMirror makes sure the shared mirror holds what this preparation
// needs. staging is where a new mirror is built before it is published.
func (p gitCachePrepare) refreshMirror(git cacheGit, entry, staging, observed string) error {
	mirror := filepath.Join(entry, "repo.git")
	if p.CutoffKey != "" && isDirectory(mirror) {
		missing := false
		for _, commit := range p.Cutoff {
			found, err := git.has(mirror, commit)
			if err != nil {
				return err
			}
			missing = missing || !found
		}
		if !missing {
			return nil
		}
	}
	generation := readCacheText(filepath.Join(entry, "generation"))
	nextGeneration := p.SourceID + ":" + filepath.Base(staging)
	if !isDirectory(mirror) {
		if err := removeCacheTree(entry); err != nil {
			return err
		}
		partial := filepath.Join(staging, "mirror")
		if err := os.Mkdir(partial, 0o700); err != nil {
			return err
		}
		repository := filepath.Join(partial, "repo.git")
		if _, err := git.remote("clone", "--mirror", "--", p.Source, repository); err != nil {
			return err
		}
		if _, err := git.run("-C", repository, "config", "gc.auto", "0"); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(partial, "generation"), []byte(nextGeneration+"\n"), 0o600); err != nil {
			return err
		}
		return renameCacheEntry(partial, entry)
	}
	if owner, _, _ := strings.Cut(generation, ":"); owner == p.SourceID && generation != observed {
		return nil
	}
	if err := removeLeftoverGitLocks(mirror); err != nil {
		return err
	}
	if _, err := git.remote("-C", mirror, "fetch", "--prune", "--", p.Source, "+refs/*:refs/*"); err != nil {
		return err
	}
	// Only a host-only checkout reads the mirror's default branch.
	if p.HostOnly {
		if err := p.followDefaultBranch(git, mirror); err != nil {
			return err
		}
	}
	return os.WriteFile(filepath.Join(entry, "generation"), []byte(nextGeneration+"\n"), 0o600)
}

// removeLeftoverGitLocks removes the lock files that a Git stopped part-way
// left in the mirror: cancelling stops Git outright, as a reboot does. The
// mirror lock, which the caller holds, is the only way to write the mirror, so
// none of them belongs to a running Git, and each would fail every later
// refresh.
func removeLeftoverGitLocks(repository string) error {
	objects := filepath.Join(repository, "objects")
	return filepath.WalkDir(repository, func(file string, entry fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case entry.IsDir():
			// The object directories hold no locks, and very many files.
			if filepath.Dir(file) == objects && entry.Name() != "info" {
				return fs.SkipDir
			}
			return nil
		case !strings.HasSuffix(entry.Name(), ".lock"):
			return nil
		}
		return removeCacheTree(file)
	})
}

// followDefaultBranch points the mirror's HEAD where the source's is.
func (p gitCachePrepare) followDefaultBranch(git cacheGit, mirror string) error {
	advertised, err := git.remote("-C", mirror, "ls-remote", "--symref", "--", p.Source, "HEAD")
	if err != nil {
		return err
	}
	var branch, detached string
	for _, line := range strings.Split(string(advertised), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 3 && fields[0] == "ref:" && fields[2] == "HEAD" {
			branch = fields[1]
		}
		if len(fields) >= 2 && fields[1] == "HEAD" {
			detached = fields[0]
		}
	}
	if branch != "" {
		_, err := git.run("-C", mirror, "symbolic-ref", "HEAD", branch)
		return err
	}
	if detached == "" {
		return nil
	}
	found, err := git.has(mirror, detached)
	if err != nil {
		return err
	}
	if !found {
		// A detached HEAD may be outside every mirrored ref.
		if _, err := git.remote("-C", mirror, "fetch", "--no-tags", "--", p.Source, "HEAD"); err != nil {
			return err
		}
	}
	_, err = git.run("-C", mirror, "update-ref", "--no-deref", "HEAD", detached)
	return err
}

// pinExactCommit gives the pinned repository the ref of an exact checkout.
func (p gitCachePrepare) pinExactCommit(git cacheGit, pinned string) error {
	if p.ExactRef == "" {
		return nil
	}
	commit := path.Base(p.ExactRef)
	if err := p.fetchCommit(git, pinned, commit); err != nil {
		return err
	}
	_, err := git.run("-C", pinned, "update-ref", p.ExactRef, commit)
	return err
}

// fetchCommit fetches commit into repository unless it is already there.
func (p gitCachePrepare) fetchCommit(git cacheGit, repository, commit string) error {
	found, err := git.has(repository, commit)
	if err != nil || found {
		return err
	}
	_, err = git.remote("-C", repository, "fetch", "--quiet", "--no-tags", "--", p.Source, commit)
	return err
}

// buildCutoff publishes the repository holding only the cutoff's history.
func (p gitCachePrepare) buildCutoff(git cacheGit, staging, pinned, cutoffEntry string) error {
	repository := filepath.Join(staging, "repo.git")
	if _, err := git.run("init", "--quiet", "--bare", "--", repository); err != nil {
		return err
	}
	if _, err := git.run("-C", repository, "config", "gc.auto", "0"); err != nil {
		return err
	}
	var refspecs []string
	name := "head"
	for _, commit := range p.Cutoff {
		if err := p.fetchCommit(git, pinned, commit); err != nil {
			return err
		}
		refspecs = append(refspecs, commit+":refs/mj/"+name)
		name = "base"
	}
	fetch := append([]string{"-C", repository, "fetch", "--quiet", "--no-tags",
		"--upload-pack=" + cutoffUploadPack(), "--", pinned}, refspecs...)
	if _, err := git.run(fetch...); err != nil {
		return err
	}
	if _, err := git.run("-C", repository, "update-ref", "--no-deref", "HEAD", p.Cutoff[0]); err != nil {
		return err
	}
	if err := removeCacheTree(pinned); err != nil {
		return err
	}
	if err := touchFile(filepath.Join(staging, "last-used")); err != nil {
		return err
	}
	if err := removeCacheTree(cutoffEntry); err != nil {
		return err
	}
	return renameCacheEntry(staging, cutoffEntry)
}

// cutoffUploadPack is the program that serves the pinned repository to a cutoff
// fetch. The fetch's own -c settings, long paths among them, do not reach it.
func cutoffUploadPack() string {
	return "git " + strings.Join(checkpoint.HostGitArguments([]string{"-c", "uploadpack.allowAnySHA1InWant=true", "upload-pack"}), " ")
}

// cacheGit runs Git for one preparation.
type cacheGit struct {
	executor   core.CommandExecutor
	purpose    string
	token      core.GithubTokenSource
	sshCommand string
}

func (g cacheGit) command(arguments []string) core.CommandSpec {
	command := core.NewCommandSpec("git", checkpoint.HostGitArguments(arguments)).WithPurpose(g.purpose).
		WithStage(core.ProvisionStage{Kind: core.ProvisionStageCloning})
	// English for core.ReportsNoSpace: the caller reads these errors from mj-worker.
	command.Env = map[string]string{"GIT_TERMINAL_PROMPT": "0", "LC_ALL": "C"}
	if g.sshCommand != "" {
		command.Env["GIT_SSH_COMMAND"] = g.sshCommand
	}
	return command
}

// run is Git's standard output.
func (g cacheGit) run(arguments ...string) ([]byte, error) {
	return g.execute(g.command(arguments), arguments)
}

func (g cacheGit) execute(command core.CommandSpec, arguments []string) ([]byte, error) {
	output, err := g.executor.Execute(&command)
	if err != nil {
		return nil, err
	}
	if output.Status != 0 {
		subcommand := 0
		for subcommand+1 < len(arguments) && (arguments[subcommand] == "-c" || arguments[subcommand] == "-C") {
			subcommand += 2
		}
		return nil, fmt.Errorf("git %s failed with status %d: %s",
			arguments[subcommand], output.Status, trimmedLossy(output.Stderr))
	}
	return output.Stdout, nil
}

// remote runs Git against the source, answering GitHub's credential requests
// with the token.
func (g cacheGit) remote(arguments ...string) ([]byte, error) {
	if g.token == nil {
		return g.run(arguments...)
	}
	token, err := g.token()
	if err != nil {
		return nil, err
	}
	if token == nil {
		return g.run(arguments...)
	}
	command := g.command(append(core.GithubTokenCredentialConfig(), arguments...)).WithSensitiveEnv("GH_TOKEN", []byte(*token))
	return g.execute(command, arguments)
}

// has reports whether repository holds commit.
func (g cacheGit) has(repository, commit string) (bool, error) {
	command := g.command([]string{"-C", repository, "cat-file", "-e", commit + "^{commit}"})
	output, err := g.executor.Execute(&command)
	if err != nil {
		return false, err
	}
	return output.Status == 0, nil
}

// gitCacheCollect evicts what the cache no longer needs.
type gitCacheCollect struct {
	CacheRoot string `json:"cache_root"`
	LimitKib  uint64 `json:"limit_kib"`
	Engine    string `json:"engine"`
	// PruneSessions is false when the live containers could not be listed:
	// live checkouts may share objects from any session's snapshot.
	PruneSessions bool     `json:"prune_sessions"`
	LiveSessions  []string `json:"live_sessions,omitempty"`
}

func (c gitCacheCollect) run(executor core.CommandExecutor) error {
	// A cancelled cleanup stops between evictions, and does not start.
	stopped := func() error {
		if executor.CancellationRequested() {
			return core.OperationCancelled("clone-cache cleanup cancelled")
		}
		return nil
	}
	if err := stopped(); err != nil {
		return err
	}
	root := c.CacheRoot
	mirrors, cutoffs := filepath.Join(root, "mirrors"), filepath.Join(root, "cutoffs")
	locks, sessions := filepath.Join(root, "locks"), filepath.Join(root, "sessions")
	engines := filepath.Join(root, "session-engines")
	for _, directory := range []string{mirrors, cutoffs, locks, sessions, engines} {
		if err := os.MkdirAll(directory, 0o700); err != nil {
			return err
		}
	}
	marker := filepath.Join(root, "last-gc")
	if info, err := os.Stat(marker); err == nil && info.Mode().IsRegular() && time.Since(info.ModTime()) < gitCacheGcInterval {
		return nil
	}
	// Reap old lock files and stale lock directories from earlier builds. A
	// lock that cannot be removed is held, and stays.
	for _, lock := range cacheEntries(locks) {
		if info, err := os.Lstat(lock); err == nil && time.Since(info.ModTime()) > gitCacheGcInterval {
			_ = os.RemoveAll(lock)
		}
	}
	gc, held, err := tryCacheLock(executor, filepath.Join(locks, "gc"))
	if err != nil || !held {
		return err
	}
	defer gc.releaseAtExit()
	// An interrupted eviction may leave an unpublished cache entry behind.
	for _, parent := range []string{mirrors, cutoffs} {
		for _, entry := range cacheEntries(parent) {
			if strings.HasPrefix(filepath.Base(entry), ".trash-") {
				if err := removeCacheTree(entry); err != nil {
					return err
				}
			}
		}
	}
	// Abandoned cutoff staging goes only when its cutoff's lock is free, so an
	// active build is never removed mid-pack.
	for _, partial := range cacheEntries(cutoffs) {
		key, _, staged := strings.Cut(filepath.Base(partial), ".partial-")
		if !staged || !isDirectory(partial) {
			continue
		}
		lock, held, err := tryCacheLock(executor, filepath.Join(locks, "cutoff-"+key))
		if err != nil {
			return err
		}
		if !held {
			continue
		}
		removeErr := removeCacheTree(partial)
		if err := lock.release(); err != nil {
			return err
		}
		if removeErr != nil {
			return removeErr
		}
	}
	if c.PruneSessions {
		if err := c.pruneSessions(sessions, engines); err != nil {
			return err
		}
	}
	for _, record := range cacheEntries(engines) {
		if isDirectory(filepath.Join(sessions, filepath.Base(record))) {
			continue
		}
		if err := os.Remove(record); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	lockOf := func(entry string) string {
		if filepath.Dir(entry) == cutoffs {
			return filepath.Join(locks, "cutoff-"+filepath.Base(entry))
		}
		return filepath.Join(locks, filepath.Base(entry))
	}
	type usedEntry struct {
		entry string
		used  time.Time
	}
	published := func() []usedEntry {
		var entries []usedEntry
		for _, parent := range []string{mirrors, cutoffs} {
			for _, entry := range cacheEntries(parent) {
				name := filepath.Base(entry)
				if strings.HasPrefix(name, ".") || strings.Contains(name, ".partial-") || !isDirectory(entry) {
					continue
				}
				if info, err := os.Stat(filepath.Join(entry, "last-used")); err == nil && info.Mode().IsRegular() {
					entries = append(entries, usedEntry{entry: entry, used: info.ModTime()})
				}
			}
		}
		slices.SortStableFunc(entries, func(left, right usedEntry) int { return left.used.Compare(right.used) })
		return entries
	}
	for _, candidate := range published() {
		if time.Since(candidate.used) <= gitCacheUnusedLifetime {
			continue
		}
		if err := stopped(); err != nil {
			return err
		}
		lock, held, err := tryCacheLock(executor, lockOf(candidate.entry))
		if err != nil {
			return err
		}
		if held {
			if err := evictCacheEntry(candidate.entry, lock); err != nil {
				return err
			}
		}
	}
	size, err := measureCacheUsage(mirrors, cutoffs)
	if err != nil {
		return err
	}
	if size > c.LimitKib {
		for _, candidate := range published() {
			if err := stopped(); err != nil {
				return err
			}
			lock, held, err := tryCacheLock(executor, lockOf(candidate.entry))
			if err != nil {
				return err
			}
			if !held {
				continue
			}
			if err := evictCacheEntry(candidate.entry, lock); err != nil {
				return err
			}
			if size, err = measureCacheUsage(mirrors, cutoffs); err != nil {
				return err
			}
			if size <= c.LimitKib {
				break
			}
		}
	}
	return touchFile(marker)
}

// pruneSessions removes the snapshots of this engine's sessions that have no
// container and whose preparation is old.
func (c gitCacheCollect) pruneSessions(sessions, engines string) error {
	for _, snapshot := range cacheEntries(sessions) {
		info, err := os.Stat(snapshot)
		if err != nil || !info.IsDir() {
			continue
		}
		session := filepath.Base(snapshot)
		record := filepath.Join(engines, session)
		if readCacheText(record) != c.Engine || slices.Contains(c.LiveSessions, session) {
			continue
		}
		// A session without a container may still be between preparation and
		// container start, so only the root's own preparation stamp ages it.
		// Its snapshots hardlink mirror objects and inherit their older times.
		if time.Since(info.ModTime()) <= sessionPreparationGrace {
			continue
		}
		if err := removeCacheTree(snapshot); err != nil {
			return err
		}
		if err := os.Remove(record); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

// measureCacheUsage is the space the budget is compared with. Tests replace it
// because a file system may report a new file's blocks only after a later flush.
var measureCacheUsage = cacheUsageKib

// removeEvicted deletes an evicted entry's files, after nothing can reach
// them. Tests replace it to interrupt a deletion.
var removeEvicted = removeCacheTree

// evictCacheEntry unpublishes entry, releases its lock and deletes it.
func evictCacheEntry(entry string, lock *cacheLock) (err error) {
	defer lock.releaseAtExit()
	var trash string
	if isDirectory(entry) {
		trash, err = os.MkdirTemp(filepath.Dir(entry), ".trash-"+strconv.Itoa(os.Getpid())+"-*")
		if err != nil {
			return err
		}
		// Renaming within the parent means a reader sees the whole entry or
		// none, even if deleting the unpublished directory is interrupted.
		if err := renameCacheEntry(entry, filepath.Join(trash, "mirror")); err != nil {
			return err
		}
	}
	if err := lock.release(); err != nil {
		return err
	}
	if trash == "" {
		return nil
	}
	return removeEvicted(trash)
}

// gitCacheRemoveSession deletes one session's snapshots.
type gitCacheRemoveSession struct {
	SessionRoot string `json:"session_root"`
}

func (r gitCacheRemoveSession) run(core.CommandExecutor) error {
	name := filepath.Base(r.SessionRoot)
	if name == "." || name == ".." ||
		!strings.HasSuffix(filepath.ToSlash(filepath.Dir(r.SessionRoot)), "/"+cacheRelativeRoot+"/sessions") {
		return errors.New("refusing unsafe clone-cache cleanup path")
	}
	return removeCacheTree(r.SessionRoot)
}

// cacheEntries is the paths in directory, none when it cannot be read.
func cacheEntries(directory string) []string {
	entries, err := os.ReadDir(directory)
	if err != nil {
		return nil
	}
	paths := make([]string, len(entries))
	for index, entry := range entries {
		paths[index] = filepath.Join(directory, entry.Name())
	}
	return paths
}

// readCacheText is a small cache record without its trailing newlines, empty
// when there is none.
func readCacheText(file string) string {
	contents, err := os.ReadFile(file)
	if err != nil {
		return ""
	}
	return strings.TrimRight(string(contents), "\n")
}

// touchFile creates an empty file, or empties it, and stamps it now.
func touchFile(file string) error {
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		return err
	}
	now := time.Now()
	return os.Chtimes(file, now, now)
}

func isDirectory(directory string) bool {
	info, err := os.Stat(directory)
	return err == nil && info.IsDir()
}

// removeCacheTrees removes every tree.
func removeCacheTrees(trees ...string) error {
	for _, tree := range trees {
		if err := removeCacheTree(tree); err != nil {
			return err
		}
	}
	return nil
}
