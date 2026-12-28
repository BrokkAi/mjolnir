// Port of mj-build-cache/src/git_cache.rs.
//
// Host-side Git caches for container-backed sessions.

package buildcache

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

const cacheContainerRoot = "/run/hel/git-cache"
const cacheRelativeRoot = ".cache/mjolnir/git"
const cacheMaxKib uint64 = 20 * 1024 * 1024

// managedSessions is the sessions engine still has containers for on this
// host. The engine is a property of the runtime, not of the machine, so the
// caller names it.
func (h CacheHost) managedSessions(engine string, executor core.CommandExecutor) ([]string, error) {
	var remote []string
	if engine == "container" {
		remote = []string{"container", "list", "--all", "--format", "json"}
	} else {
		remote = []string{engine, "ps", "--all", "--filter", "label=" + core.ManagedLabel + "=true", "--format", "json"}
	}
	command := h.Command(remote, "find live container Git cache snapshots").
		WithStage(core.ProvisionStage{Kind: core.ProvisionStageCloning})
	output, err := executor.Execute(&command)
	if err != nil {
		return nil, err
	}
	output, err = checked(output, &command)
	if err != nil {
		return nil, err
	}
	managed, err := targets.ManagedSessionsFromContainerJSON(output.Stdout)
	if err != nil {
		return nil, err
	}
	sessions := make([]string, 0, len(managed))
	for _, session := range managed {
		sessions = append(sessions, session.SessionID)
	}
	return sessions, nil
}

// PreparedCloneCache is a session's prepared clone-cache snapshots on their
// host.
type PreparedCloneCache struct {
	location    cacheLocation
	sessionRoot string
	// PendingGC is the orphan cleanup this preparation owes the cache.
	// Preparation does not run it: the launch does not need it, so the
	// caller takes it and runs it off the launch path.
	PendingGC *PendingCloneCacheGc
}

// Cleanup removes the session's snapshots.
func (c *PreparedCloneCache) Cleanup(executor core.CommandExecutor) error {
	return cleanupSessionRoot(c.location, c.sessionRoot, executor)
}

// PendingCloneCacheGc is the cleanup of old clone-cache snapshots and
// mirrors on one container host.
//
// It does not affect the session that prepared the cache: the cleanup
// removes only snapshots of sessions that have no container and whose
// preparation is more than a day old, and it stops when another cleanup
// holds the cache's cleanup lock. So it can run any time after preparation,
// and a launch that is shutting down can leave it to the next launch.
type PendingCloneCacheGc struct {
	location  cacheLocation
	cacheRoot string
	engine    string
	sessionID string
}

// Run finds the sessions that still have containers, then cleans the cache.
//
// Not being able to list the containers is reported and survived: the
// cleanup then leaves every session snapshot untouched (live checkouts may
// share objects from them via alternates) and only prunes mirrors and
// cached cutoffs.
func (g PendingCloneCacheGc) Run(executor core.CommandExecutor) error {
	// nil: no live-container inventory, so no session snapshot is pruned.
	var liveSessions *[]string
	sessions, err := g.location.host.managedSessions(g.engine, executor)
	if err != nil {
		slog.Warn("clone-cache orphan cleanup could not list live containers; skipping session snapshot pruning",
			"session_id", g.sessionID, "error", alternate(err))
	} else {
		if !slices.Contains(sessions, g.sessionID) {
			sessions = append(sessions, g.sessionID)
		}
		liveSessions = &sessions
	}
	if err := collectGarbage(g.location, g.cacheRoot, g.engine, liveSessions, executor); err != nil {
		return fmt.Errorf("clean the container host Git cache: %w", err)
	}
	return nil
}

// ExactCheckout is the repository destination a session checks out at an
// exact commit, and that commit (Rust's `Option<(&str, &str)>` argument of
// prepare).
type ExactCheckout struct {
	Destination string
	Commit      string
}

// Prepare populates session-scoped Git snapshots and attaches them to a
// container bundle (Rust git_cache::prepare). A history cutoff mounts only
// the selected commits and their ancestors. Host-only sources require a
// snapshot. For other sources, preparation failures are visible optimization
// misses and checkout can reach the remote. githubToken and exactCheckout
// are nil when absent. hostWorker puts mj-worker on an SSH container host,
// which does the work there.
func Prepare(target *core.TargetsTargetTemplate, sessionID string, bundle *core.ProjectBundleSpec, mounts *[]core.AdditionalMount, githubToken core.GithubTokenSource, exactCheckout *ExactCheckout, hostWorker HostWorker, executor core.CommandExecutor) (*PreparedCloneCache, error) {
	host, hostOK := CacheHostForTarget(target)
	engine, engineOK := target.ContainerEngine()
	if !hostOK || !engineOK {
		return nil, nil
	}
	if err := bundle.Validate(); err != nil {
		return nil, err
	}
	exactFor := func(destination, source string, cutoff *core.HistoryCutoff) *string {
		if exactCheckout != nil && exactCheckout.Destination == destination && cutoff == nil && core.IsHostOnlyGitSource(source) {
			commit := exactCheckout.Commit
			return &commit
		}
		return nil
	}
	type snapshotSource struct {
		source   string
		cutoff   *core.HistoryCutoff
		exact    *string
		required bool
	}
	// Keyed and ordered by snapshot name, as Rust's BTreeMap is; a later
	// repository with the same name replaces an earlier one.
	repositories := map[string]snapshotSource{}
	for _, repository := range bundle.Repositories {
		source := *repository.URL
		cutoff := repository.HistoryCutoff
		exact := exactFor(repository.Destination, source, cutoff)
		repositories[snapshotName(source, cutoff, exact)] = snapshotSource{
			source: source, cutoff: cutoff, exact: exact, required: core.IsHostOnlyGitSource(source),
		}
	}
	names := slices.Sorted(maps.Keys(repositories))
	var required []string
	for _, name := range names {
		if repositories[name].required {
			required = append(required, core.DisplayURL(repositories[name].source))
		}
	}
	requiredSources := strings.Join(required, ", ")
	for _, mount := range *mounts {
		if pathStartsWith(mount.Destination, cacheContainerRoot) || pathStartsWith(cacheContainerRoot, mount.Destination) {
			if requiredSources != "" {
				return nil, core.RefusalPreconditionf(
					"Cannot mount the host-only Git sources %s. Move the attached directory that overlaps %s.",
					requiredSources, cacheContainerRoot)
			}
			executor.NotifyNotice(l10n.Msg("Clone cache disabled because an attached directory overlaps /run/hel/git-cache."))
			return nil, nil
		}
	}

	stage := core.NewProvisionStageGuard(executor, core.ProvisionStage{Kind: core.ProvisionStageCloning})
	defer stage.End()
	location, cacheRoot, err := locateGitCache(host, hostWorker, executor)
	if err != nil {
		if requiredSources != "" {
			return nil, core.RefusalPreconditionf(
				"Cannot prepare host-only Git sources %s on the container host. Make sure Git is available and the host has an absolute home directory.",
				requiredSources).Wrap(err)
		}
		executor.NotifyNotice(l10n.Msg("Clone cache unavailable on the container host: %s; using direct clones.", alternate(err)))
		return nil, nil
	}
	sessionRoot := location.join(cacheRoot, "sessions", sessionID)

	type prepared struct {
		name      string
		source    string
		required  bool
		reference string
		err       error
	}
	results := make([]prepared, len(names))
	var running sync.WaitGroup
	for index, name := range names {
		entry := repositories[name]
		results[index] = prepared{name: name, source: entry.source, required: entry.required}
		running.Add(1)
		go func() {
			defer running.Done()
			defer func() {
				if payload := recover(); payload != nil {
					panicked := async.CapturePanic(payload)
					slog.Error("clone-cache preparation thread panicked", "panic", panicked.Error(), "stack", panicked.Stack)
					results[index].err = fmt.Errorf("clone-cache preparation thread panicked: %s", core.CommandThreadPanicMessage(payload))
				}
			}()
			snapshot := location.join(sessionRoot, name)
			err := prepareRepository(location, cacheRoot, engine, repositoryCacheKey(entry.source), entry.source, snapshot,
				entry.cutoff, entry.exact, githubToken, executor)
			if err != nil {
				results[index].err = err
				return
			}
			results[index].reference = cacheContainerRoot + "/" + name
		}()
	}
	running.Wait()

	references := map[string]string{}
	var failure error
	var additional []l10n.Message
	for _, result := range results {
		switch {
		case result.err == nil:
			references[result.name] = result.reference
		case result.required:
			words := l10n.Msg(
				"Cannot prepare %s on the container host. Verify that the host can fetch the source with Git and write its cache. For a pinned checkout, verify that the requested commits are available from the source.",
				core.DisplayURL(result.source))
			if failure == nil {
				failure = core.RefusalPreconditionMsg(words).Wrap(result.err)
			} else {
				additional = append(additional, l10n.Msg("%s: %s", words, alternate(result.err)))
			}
		default:
			executor.NotifyNotice(l10n.Msg("Clone cache preparation failed: %s; using a direct checkout for that repository.", alternate(result.err)))
		}
	}
	if failure != nil || len(references) == 0 {
		if err := cleanupSessionRoot(location, sessionRoot, executor); err != nil {
			executor.NotifyNotice(l10n.Msg("Could not remove the failed Git checkout snapshot: %s", alternate(err)))
		}
		for _, notice := range additional {
			executor.NotifyNotice(notice)
		}
		return nil, failure
	}
	for index := range bundle.Repositories {
		repository := &bundle.Repositories[index]
		source := *repository.URL
		cutoff := repository.HistoryCutoff
		name := snapshotName(source, cutoff, exactFor(repository.Destination, source, cutoff))
		repository.Reference = nil
		if reference, ok := references[name]; ok {
			repository.Reference = &reference
		}
	}
	*mounts = append(*mounts, core.AdditionalMount{
		Source:      sessionRoot,
		Destination: cacheContainerRoot,
		Access:      core.MountAccessRo,
	})

	pendingGC := &PendingCloneCacheGc{
		location:  location,
		cacheRoot: cacheRoot,
		engine:    engine,
		sessionID: sessionID,
	}
	return &PreparedCloneCache{location: location, sessionRoot: sessionRoot, PendingGC: pendingGC}, nil
}

// snapshotName names a snapshot. Snapshots share the mirror, but each source
// and selection owns its files.
func snapshotName(source string, cutoff *core.HistoryCutoff, exact *string) string {
	digest := sha256.New()
	digest.Write([]byte(source))
	if cutoff != nil {
		for _, commit := range cutoff.Commits() {
			digest.Write([]byte{0})
			digest.Write([]byte(commit))
		}
	} else if exact != nil {
		digest.Write([]byte{0})
		digest.Write([]byte(*exact))
	}
	return core.LowerHex(digest.Sum(nil)) + ".git"
}

func repositoryCacheKey(source string) string {
	var identity string
	if repository := core.ParseGithubRemote(source, core.ShorthandAllowed); repository != nil {
		identity = "github.com/" + asciiLower(repository.Owner) + "/" + asciiLower(repository.Repository)
	} else {
		// Resolution has already expanded shorthands and Git's configured URL
		// rewrites. Preserve user, port, and the entire transport path here:
		// two accounts or paths on one server can serve different objects.
		// RepositoryIdentity::Network drops userinfo and the .git suffix.
		identity = "git:" + source
	}
	digest := sha256.Sum256([]byte(identity))
	return core.LowerHex(digest[:])
}

// asciiLower is Rust's `str::to_ascii_lowercase`.
func asciiLower(text string) string {
	return strings.Map(func(r rune) rune {
		if 'A' <= r && r <= 'Z' {
			return r + ('a' - 'A')
		}
		return r
	}, text)
}

// MirrorRepoRelativePath is the home-relative path to the host clone-cache
// bare mirror for source, e.g. `.cache/mjolnir/git/mirrors/<sha256>/repo.git`.
func MirrorRepoRelativePath(source string) string {
	return cacheRelativeRoot + "/mirrors/" + repositoryCacheKey(source) + "/repo.git"
}

const defaultStaleLockAttempts = 1500

func prepareRepository(location cacheLocation, cacheRoot, engine, key, source, snapshot string, cutoff *core.HistoryCutoff, exact *string, githubToken core.GithubTokenSource, executor core.CommandExecutor) error {
	return prepareRepositoryWithStaleCap(location, cacheRoot, engine, key, source, snapshot, cutoff, exact, githubToken, executor, defaultStaleLockAttempts)
}

func prepareRepositoryWithStaleCap(location cacheLocation, cacheRoot, engine, key, source, snapshot string, cutoff *core.HistoryCutoff, exact *string, githubToken core.GithubTokenSource, executor core.CommandExecutor, staleCap int) error {
	exactRef := ""
	if exact != nil {
		if !core.IsObjectID(*exact) {
			return errors.New("invalid exact checkout commit")
		}
		exactRef = core.HostSnapshotExactRefs + "/" + *exact
	}
	if !core.IsGithubHTTPSURL(source) {
		githubToken = nil
	}
	sourceID := sha256.Sum256([]byte(source))
	operation := gitCachePrepare{
		CacheRoot:   cacheRoot,
		Key:         key,
		Source:      source,
		Snapshot:    snapshot,
		tokenSource: githubToken,
		SourceID:    core.LowerHex(sourceID[:]),
		HostOnly:    core.IsHostOnlyGitSource(source),
		ExactRef:    exactRef,
		CutoffKey:   cutoffKey(key, cutoff),
		Engine:      engine,
		StaleCap:    staleCap,
	}
	if cutoff != nil {
		if err := cutoff.Validate(); err != nil {
			return err
		}
		operation.Cutoff = cutoff.Commits()
	}
	err := location.run(operation, fmt.Sprintf("prepare cached Git objects for %s", core.DisplayURL(source)), executor)
	if err == nil {
		return nil
	}
	// Git names the source, which may carry credentials, in its own messages.
	if message := core.RedactGitDiagnostic(err.Error(), source); message != err.Error() {
		return redactedError{message: message, cause: err}
	}
	return err
}

// redactedError is an error whose message has the source's credentials
// removed; errors.Is and errors.As still reach the cause.
type redactedError struct {
	message string
	cause   error
}

func (e redactedError) Error() string { return e.message }
func (e redactedError) Unwrap() error { return e.cause }

// cutoffKey names a cutoff cache entry: the digest of the mirror key and the
// cutoff's commits, empty without a cutoff.
func cutoffKey(key string, cutoff *core.HistoryCutoff) string {
	if cutoff == nil {
		return ""
	}
	digest := sha256.New()
	digest.Write([]byte(key))
	for _, commit := range cutoff.Commits() {
		digest.Write([]byte{0})
		digest.Write([]byte(commit))
	}
	return core.LowerHex(digest.Sum(nil))
}

// collectGarbage cleans the cache. liveSessions is nil when the live
// containers could not be listed: no session snapshot is pruned then.
func collectGarbage(location cacheLocation, cacheRoot, engine string, liveSessions *[]string, executor core.CommandExecutor) error {
	return collectGarbageWithLimit(location, cacheRoot, engine, liveSessions, cacheMaxKib, executor)
}

func collectGarbageWithLimit(location cacheLocation, cacheRoot, engine string, liveSessions *[]string, limitKib uint64, executor core.CommandExecutor) error {
	operation := gitCacheCollect{CacheRoot: cacheRoot, LimitKib: limitKib, Engine: engine, PruneSessions: liveSessions != nil}
	if liveSessions != nil {
		operation.LiveSessions = *liveSessions
	}
	return location.run(operation, "prune the container host Git cache", executor)
}

func cleanupSessionRoot(location cacheLocation, sessionRoot string, executor core.CommandExecutor) error {
	return location.run(gitCacheRemoveSession{SessionRoot: sessionRoot}, "remove failed session Git cache snapshot", executor)
}

// checked is output when the command succeeded, its failure otherwise.
func checked(output core.CommandOutput, command *core.CommandSpec) (core.CommandOutput, error) {
	if output.Status != 0 {
		return core.CommandOutput{}, fmt.Errorf("%s failed with status %d: %s",
			command.Purpose, output.Status, trimmedLossy(output.Stderr))
	}
	return output, nil
}
