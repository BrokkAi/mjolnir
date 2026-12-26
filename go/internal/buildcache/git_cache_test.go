// Port of the tests in mj-build-cache/src/git_cache.rs. The Unix-only ones
// are in git_cache_unix_test.go.

package buildcache

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// recordingExecutor answers every command alike and records the commands
// and notices.
type recordingExecutor struct {
	mu       sync.Mutex
	commands []core.CommandSpec
	notices  []string
	status   int
	stdout   []byte
}

func (r *recordingExecutor) executor() *funcExecutor {
	return &funcExecutor{
		execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.commands = append(r.commands, *command)
			return core.CommandOutput{Status: r.status, Stdout: slices.Clone(r.stdout), Stderr: []byte("unavailable")}, nil
		},
		notice: func(notice string) {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.notices = append(r.notices, notice)
		},
	}
}

// gitExecutor runs commands as local processes with extra environment, and
// reports no Podman containers.
func gitExecutor(environment map[string]string) *funcExecutor {
	process := processWithEnv(environment)
	return &funcExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		if command.Program == "podman" {
			return output(0, "[]", ""), nil
		}
		return process.Execute(command)
	}}
}

func podmanFixtureBundle(source string) (*core.TargetsTargetTemplate, *core.ProjectBundleSpec) {
	target := &core.TargetsTargetTemplate{
		Kind:      core.TargetsTargetTemplateLocalPodman,
		Container: &core.TargetsContainerTemplate{Image: "ubuntu:24.04", PullPolicy: core.ImagePullPolicyAuto},
	}
	bundle := &core.ProjectBundleSpec{
		Primary: "app",
		Repositories: []core.RepositorySpec{{
			URL:         &source,
			Destination: "app",
		}},
	}
	return target, bundle
}

func TestUnavailableHostGitReportsTheSourceWithoutMutatingTheBundle(t *testing.T) {
	recording := &recordingExecutor{status: 127}
	source := "git://127.0.0.2/app.git"
	target, bundle := podmanFixtureBundle(source)
	var mounts []core.AdditionalMount

	_, err := Prepare(target, "session-12345678", bundle, &mounts, nil, nil, nil, recording.executor())
	if err == nil {
		t.Fatal("a host-only source without host Git is refused")
	}
	refusal, ok := core.RefusalOf(err)
	if !ok || !strings.Contains(refusal.Message(), source) {
		t.Fatalf("error = %v", err)
	}
	if bundle.Repositories[0].Reference != nil {
		t.Fatal(*bundle.Repositories[0].Reference)
	}
	if len(mounts) != 0 {
		t.Fatalf("mounts = %v", mounts)
	}
}

func TestUnavailableHostGitLeavesAGithubBundleToCloneDirectly(t *testing.T) {
	recording := &recordingExecutor{status: 127}
	source := "https://github.com/example/app.git"
	target, bundle := podmanFixtureBundle(source)
	sessionID := "session-12345678"
	var mounts []core.AdditionalMount
	prepared, err := Prepare(target, sessionID, bundle, &mounts, nil, nil, nil, recording.executor())
	if err != nil || prepared != nil {
		t.Fatalf("prepared = %v, %v", prepared, err)
	}
	if len(mounts) != 0 {
		t.Fatalf("mounts = %v", mounts)
	}
	if bundle.Repositories[0].Reference != nil {
		t.Fatal(*bundle.Repositories[0].Reference)
	}
	if !strings.Contains(recording.notices[0], "using direct clones") {
		t.Fatal(recording.notices[0])
	}
	plan, err := targets.ProvisionPlan(target, sessionID, "test-instance", bundle, mounts, nil)
	if err != nil {
		t.Fatal(err)
	}
	index := slices.IndexFunc(plan.Commands, func(command core.CommandSpec) bool { return command.Purpose == "clone app" })
	if index < 0 {
		t.Fatal("no clone command")
	}
	clone := plan.Commands[index]
	if !slices.Contains(clone.Args, source) {
		t.Fatalf("%q", clone.Args)
	}
	if slices.ContainsFunc(clone.Args, func(argument string) bool { return strings.HasPrefix(argument, "--reference") }) {
		t.Fatalf("%q", clone.Args)
	}
}

// setHome makes directory the home this process finds the cache under.
func setHome(t *testing.T, directory string) {
	t.Helper()
	t.Setenv("HOME", directory)
	t.Setenv("USERPROFILE", directory)
}

// sourceAs is Git configuration serving url from a new local repository with
// one commit, for commands run with the returned environment.
func sourceAs(t *testing.T, directory, url string) map[string]string {
	t.Helper()
	source := filepath.Join(directory, "source")
	mkdirAll(t, source)
	gitIn(t, source, "init", "--quiet", "--initial-branch=main")
	if err := os.WriteFile(filepath.Join(source, "README.md"), []byte("cached\n"), 0o666); err != nil {
		t.Fatal(err)
	}
	gitIn(t, source, "add", "README.md")
	gitIn(t, source, "-c", "user.name=Cache Test", "-c", "user.email=cache@example.test", "commit", "--quiet", "-m", "initial")
	config := filepath.Join(directory, "gitconfig")
	gitIn(t, source, "config", "--file", config, "url."+source+".insteadOf", url)
	return map[string]string{"GIT_CONFIG_GLOBAL": config, "GIT_CONFIG_NOSYSTEM": "1"}
}

// The orphan cleanup lists live containers and sweeps the whole host cache,
// which a launch does not wait for: preparation hands the cleanup to its
// caller instead of running it.
func TestPreparingTheCacheLeavesTheOrphanCleanupToTheCaller(t *testing.T) {
	home := t.TempDir()
	setHome(t, home)
	url := "https://github.com/example/app.git"
	var mu sync.Mutex
	var purposes []string
	git := gitExecutor(sourceAs(t, t.TempDir(), url))
	executor := &funcExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		mu.Lock()
		purposes = append(purposes, command.Purpose)
		mu.Unlock()
		return git.Execute(command)
	}}
	target, bundle := podmanFixtureBundle(url)
	var mounts []core.AdditionalMount
	prepared, err := Prepare(target, "session-12345678", bundle, &mounts, nil, nil, nil, executor)
	if err != nil {
		t.Fatal(err)
	}
	if prepared == nil {
		t.Fatal("the host has Git, so the cache is prepared")
	}
	cleaned := filepath.Join(home, ".cache", "mjolnir", "git", "last-gc")
	if slices.Contains(purposes, "find live container Git cache snapshots") || exists(cleaned) {
		t.Fatalf("the launch ran the cleanup: %q", purposes)
	}

	pending := prepared.PendingGC
	prepared.PendingGC = nil
	if pending == nil {
		t.Fatal("no pending cleanup")
	}
	purposes = nil
	if err := pending.Run(executor); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(purposes, "find live container Git cache snapshots") || !exists(cleaned) {
		t.Fatalf("the cleanup did not run: %q", purposes)
	}
}

// A host that cannot list containers still gets its cleanup, which then
// leaves every session snapshot alone.
func TestTheOrphanCleanupSkipsSessionPruningWhenContainersCannotBeListed(t *testing.T) {
	root := t.TempDir()
	orphan := filepath.Join(root, "sessions", "orphan")
	unused := filepath.Join(root, "mirrors", "unused")
	mkdirAll(t, orphan, unused, filepath.Join(root, "session-engines"))
	if err := os.WriteFile(filepath.Join(root, "session-engines", "orphan"), []byte("podman\n"), 0o666); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(unused, "last-used"), nil, 0o666); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-60 * 24 * time.Hour)
	for _, path := range []string{orphan, filepath.Join(unused, "last-used")} {
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
	}
	gc := PendingCloneCacheGc{cacheRoot: root, engine: "podman", sessionID: "session-12345678"}
	listingFails := &funcExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		if command.Program == "podman" {
			return output(125, "", "cannot connect"), nil
		}
		return core.ProcessExecutor{}.Execute(command)
	}}
	if err := gc.Run(listingFails); err != nil {
		t.Fatal(err)
	}
	if !exists(orphan) {
		t.Fatal("a session snapshot was pruned without a container inventory")
	}
	if exists(unused) {
		t.Fatal("the unused mirror was not evicted")
	}
}

// Rust also checks that the Debug form says `<redacted>`; Go's fmt renders
// unexported secrets as addresses, so the check here is that the token travels
// as the command's secret environment. Over SSH it travels as the request's
// secret input (TestSshCacheHostAsksForTheTokenOnlyBeforeANetworkFetch).
func TestCacheTokenNeverEntersArgumentsOrDebugOutput(t *testing.T) {
	token := "github-token-that-must-stay-private"
	root := t.TempDir()
	recording := &recordingExecutor{status: 1}
	_ = prepareRepository(
		cacheLocation{},
		root,
		"podman",
		"abc123",
		"https://github.com/example/app.git",
		filepath.Join(root, "sessions", "session-12345678", "abc123.git"),
		nil,
		nil,
		core.FixedGithubToken(&token),
		recording.executor(),
	)
	command := recording.commands[len(recording.commands)-1]
	assertTokenHidden(t, &command, token)
	if value, ok := command.SensitiveEnv("GH_TOKEN"); !ok || value != token {
		t.Fatalf("the token does not reach Git: %q", command.Args)
	}
}

// assertTokenHidden fails when token appears in command's arguments or in any
// rendering of it.
func assertTokenHidden(t *testing.T, command *core.CommandSpec, token string) {
	t.Helper()
	if slices.ContainsFunc(command.Args, func(argument string) bool { return strings.Contains(argument, token) }) {
		t.Fatalf("the token is in the arguments: %q", command.Args)
	}
	for _, format := range []string{"%v", "%+v", "%#v"} {
		if strings.Contains(fmt.Sprintf(format, *command), token) {
			t.Fatalf("%s rendering leaks the token", format)
		}
	}
	encoded, err := json.Marshal(*command)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), token) {
		t.Fatalf("JSON leaks the token: %s", encoded)
	}
}

func TestDockerCacheDiscoversManagedSessionsThroughDockerJsonLines(t *testing.T) {
	sessionID := "0123456789abcdef0123456789abcdef"
	recording := &recordingExecutor{stdout: []byte(fmt.Sprintf(
		"{\"Labels\":\"%s=true,%s=%s\"}\n", core.ManagedLabel, core.SessionLabel, sessionID))}
	target := &core.TargetsTargetTemplate{
		Kind:      core.TargetsTargetTemplateLocalDocker,
		Container: &core.TargetsContainerTemplate{Image: "ubuntu:24.04", PullPolicy: core.ImagePullPolicyAuto},
	}

	host, ok := CacheHostForTarget(target)
	if !ok {
		t.Fatal("Docker has a clone-cache host")
	}
	sessions, err := host.managedSessions("docker", recording.executor())
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(sessions, []string{sessionID}) {
		t.Fatalf("%q", sessions)
	}

	if len(recording.commands) != 1 {
		t.Fatalf("commands = %d", len(recording.commands))
	}
	if recording.commands[0].Program != "docker" {
		t.Fatal(recording.commands[0].Program)
	}
	want := []string{"ps", "--all", "--filter", "label=dev.mj.managed=true", "--format", "json"}
	if !slices.Equal(recording.commands[0].Args, want) {
		t.Fatalf("%q", recording.commands[0].Args)
	}
}

// gitIn runs git in directory, failing the test on a non-zero exit, and is
// its trimmed stdout.
func gitIn(t *testing.T, directory string, args ...string) string {
	t.Helper()
	command := core.NewCommandSpec("git", checkpoint.HostGitArguments(append([]string{"-C", directory}, args...))).WithPurpose("fixture Git")
	result, err := checked(mustRun(t, command), &command)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(result.Stdout))
}

// measureFileSizes makes the cleanup count file sizes instead of allocated
// blocks. ZFS reports a new file's blocks only once its transaction group is
// written, so allocated usage can grow between two measurements.
func measureFileSizes(t *testing.T) {
	t.Helper()
	previous := measureCacheUsage
	t.Cleanup(func() { measureCacheUsage = previous })
	measureCacheUsage = func(directories ...string) (uint64, error) {
		var total uint64
		for _, directory := range directories {
			err := filepath.WalkDir(directory, func(_ string, entry os.DirEntry, err error) error {
				var info os.FileInfo
				if err == nil {
					info, err = entry.Info()
				}
				if errors.Is(err, os.ErrNotExist) {
					return nil
				}
				if err != nil {
					return err
				}
				if !info.IsDir() {
					total += uint64(info.Size())
				}
				return nil
			})
			if err != nil {
				return 0, err
			}
		}
		return (total + 1023) / 1024, nil
	}
}

// age sets a path's times to long ago.
func age(t *testing.T, path string) {
	t.Helper()
	old := time.Date(2000, time.January, 1, 0, 0, 0, 0, time.UTC)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
}

// Hard-won: #2396: ZFS raised a new file's block count between setting the limit and measuring again, so GC evicted the newer mirror too.
func TestCutoffGcExpiresOldEntriesAndSharesTheMirrorBudget(t *testing.T) {
	root := t.TempDir()
	cutoff := filepath.Join(root, "cutoffs/old")
	mirror := filepath.Join(root, "mirrors/new")
	mkdirAll(t, cutoff, mirror)
	writeFile := func(path string, contents []byte) {
		t.Helper()
		if err := os.WriteFile(path, contents, 0o666); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(filepath.Join(cutoff, "objects"), slices.Repeat([]byte{42}, 32768))
	writeFile(filepath.Join(cutoff, "last-used"), nil)
	writeFile(filepath.Join(mirror, "objects"), slices.Repeat([]byte{43}, 32768))
	writeFile(filepath.Join(mirror, "last-used"), nil)
	age(t, filepath.Join(cutoff, "last-used"))
	// Lock-governed staging cleanup: an abandoned cutoff partial without a
	// lock is reaped, while a locked partial (even old) is preserved.
	abandonedPartial := filepath.Join(root, "cutoffs/abandoned.partial-1-aaaaaa")
	activePartial := filepath.Join(root, "cutoffs/active.partial-2-bbbbbb")
	mkdirAll(t, abandonedPartial, activePartial, filepath.Join(root, "locks"))
	activeLock, held, err := tryCacheLock(core.ProcessExecutor{}, filepath.Join(root, "locks/cutoff-active"))
	if err != nil || !held {
		t.Fatal(held, err)
	}
	age(t, activePartial)

	if err := collectGarbageWithLimit(cacheLocation{}, root, "podman", &[]string{}, math.MaxUint64, core.ProcessExecutor{}); err != nil {
		t.Fatal(err)
	}
	if exists(cutoff) {
		t.Fatal("the old cutoff entry was not expired")
	}
	if !exists(mirror) {
		t.Fatal("the mirror was evicted")
	}
	if exists(abandonedPartial) {
		t.Fatal("an unlocked cutoff partial was not reaped")
	}
	if !exists(activePartial) {
		t.Fatal("a locked cutoff partial was reaped")
	}
	if err := activeLock.release(); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(activePartial); err != nil {
		t.Fatal(err)
	}

	if err := os.Remove(filepath.Join(root, "last-gc")); err != nil {
		t.Fatal(err)
	}
	mkdirAll(t, cutoff)
	writeFile(filepath.Join(cutoff, "objects"), slices.Repeat([]byte{42}, 32768))
	writeFile(filepath.Join(cutoff, "last-used"), nil)
	// Keep the cutoff fresh enough for the age pass, but older than the mirror.
	now := time.Now()
	if err := os.Chtimes(filepath.Join(cutoff, "last-used"), now.Add(-10*time.Second), now.Add(-10*time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(filepath.Join(mirror, "last-used"), now.Add(-5*time.Second), now.Add(-5*time.Second)); err != nil {
		t.Fatal(err)
	}
	// Each entry is 32 KiB: either one fits, both together do not.
	const limit = 63
	measureFileSizes(t)
	if err := collectGarbageWithLimit(cacheLocation{}, root, "podman", &[]string{}, limit, core.ProcessExecutor{}); err != nil {
		t.Fatal(err)
	}
	if exists(cutoff) {
		t.Fatal("the cutoff entry survived the shared budget")
	}
	if !exists(mirror) {
		t.Fatal("the newer mirror was evicted")
	}
}

// Hard-won: 932a8969f: interrupted GC left its eviction lock.
// Hard-won: 13c4fc559: interrupted eviction left a partial mirror.
func TestCacheGcEvictsTheOldestMirrorToMeetItsSoftCap(t *testing.T) {
	temporary := t.TempDir()
	cacheRoot := filepath.Join(temporary, "cache")
	mirrors := filepath.Join(cacheRoot, "mirrors")
	old := filepath.Join(mirrors, "old")
	recent := filepath.Join(mirrors, "recent")
	mkdirAll(t, old)
	if err := os.WriteFile(filepath.Join(old, "objects"), []byte(strings.Repeat("o", 16*1024)), 0o666); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(old, "last-used"), nil, 0o666); err != nil {
		t.Fatal(err)
	}
	mkdirAll(t, recent)
	if err := os.WriteFile(filepath.Join(recent, "objects"), []byte(strings.Repeat("n", 16*1024)), 0o666); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(recent, "last-used"), nil, 0o666); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	for path, stamp := range map[string]time.Time{filepath.Join(old, "last-used"): now.Add(-10 * time.Second), filepath.Join(recent, "last-used"): now.Add(-5 * time.Second)} {
		if err := os.Chtimes(path, stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
	// Each mirror is 16 KiB: either one fits, both together do not.
	const limit = 31
	measureFileSizes(t)

	if err := collectGarbageWithLimit(cacheLocation{}, cacheRoot, "podman", &[]string{}, limit, core.ProcessExecutor{}); err != nil {
		t.Fatal(err)
	}

	if exists(old) {
		t.Fatal("the oldest mirror was not evicted")
	}
	if !exists(recent) {
		t.Fatal("the newest mirror was evicted")
	}

	// Interrupt GC after deletion removes Git metadata from a mirror.
	if err := os.Remove(filepath.Join(cacheRoot, "last-gc")); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(temporary, "source")
	for _, repository := range []string{source, filepath.Join(recent, "repo.git")} {
		gitIn(t, temporary, "init", "--quiet", "--bare", repository)
	}
	interrupted := errors.New("deletion interrupted")
	removeEvicted = func(trash string) error {
		if err := os.Remove(filepath.Join(trash, "mirror/repo.git/HEAD")); err != nil {
			return err
		}
		return interrupted
	}
	t.Cleanup(func() { removeEvicted = removeCacheTree })
	err := collectGarbageWithLimit(cacheLocation{}, cacheRoot, "podman", &[]string{}, 0, core.ProcessExecutor{})
	if !errors.Is(err, interrupted) {
		t.Fatalf("error = %v", err)
	}
	removeEvicted = removeCacheTree
	if exists(recent) {
		t.Fatal("an interrupted delete left a published mirror")
	}
	entries, err := os.ReadDir(mirrors)
	if err != nil {
		t.Fatal(err)
	}
	index := slices.IndexFunc(entries, func(entry os.DirEntry) bool { return strings.HasPrefix(entry.Name(), ".trash-") })
	if index < 0 {
		t.Fatal("no trash directory")
	}
	trash := filepath.Join(mirrors, entries[index].Name())
	if info, err := os.Stat(filepath.Join(trash, "mirror/repo.git")); err != nil || !info.IsDir() {
		t.Fatal("the trash lost the mirror")
	}
	for _, name := range []string{"recent", "gc"} {
		lock, held, err := tryCacheLock(core.ProcessExecutor{}, filepath.Join(cacheRoot, "locks", name))
		if err != nil || !held {
			t.Fatalf("the %s lock remains: %v", name, err)
		}
		if err := lock.release(); err != nil {
			t.Fatal(err)
		}
	}

	// The next preparation must not wait for the eviction's lock.
	noWait := &funcExecutor{
		execute:   core.ProcessExecutor{}.Execute,
		cancelled: func() bool { t.Error("preparation waited for the eviction lock"); return true },
	}
	snapshot := filepath.Join(cacheRoot, "sessions/new/recent.git")
	if err := prepareRepository(cacheLocation{}, cacheRoot, "podman", "recent", source, snapshot, nil, nil, nil, noWait); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(filepath.Join(snapshot, "HEAD")); err != nil || !info.Mode().IsRegular() {
		t.Fatal("the snapshot has no HEAD")
	}
	if info, err := os.Stat(filepath.Join(recent, "repo.git/HEAD")); err != nil || !info.Mode().IsRegular() {
		t.Fatal("the mirror was not republished")
	}

	if err := collectGarbage(cacheLocation{}, cacheRoot, "podman", &[]string{}, core.ProcessExecutor{}); err != nil {
		t.Fatal(err)
	}
	if exists(trash) {
		t.Fatal("the next GC did not reap the interrupted eviction")
	}
	if !exists(recent) {
		t.Fatal("the republished mirror was evicted")
	}
}

// Cancelling stops Git outright, as a reboot does, and Git leaves its lock
// files behind. The next preparation must not fail on them.
func TestARefreshClearsTheLocksAStoppedGitLeftInTheMirror(t *testing.T) {
	temporary := t.TempDir()
	source := filepath.Join(temporary, "source")
	gitIn(t, temporary, "init", "--quiet", "--initial-branch=main", source)
	commit := func(message string) {
		gitIn(t, source, "-c", "user.name=Cache Test", "-c", "user.email=cache@example.test",
			"commit", "--quiet", "--allow-empty", "-m", message)
	}
	commit("first")
	cache := filepath.Join(temporary, "cache")
	prepare := func(session string) string {
		t.Helper()
		snapshot := filepath.Join(cache, "sessions", session, "repository.git")
		if err := prepareRepository(cacheLocation{}, cache, "podman", "repository", source, snapshot, nil, nil, nil, core.ProcessExecutor{}); err != nil {
			t.Fatal(err)
		}
		return snapshot
	}
	prepare("first")
	mirror := filepath.Join(cache, "mirrors/repository/repo.git")
	mkdirAll(t, filepath.Join(mirror, "refs/heads"))
	for _, lock := range []string{"packed-refs.lock", "HEAD.lock", "refs/heads/main.lock"} {
		if err := os.WriteFile(filepath.Join(mirror, lock), nil, 0o666); err != nil {
			t.Fatal(err)
		}
	}
	commit("second")
	snapshot := prepare("second")
	if gitIn(t, snapshot, "rev-parse", "refs/heads/main") != gitIn(t, source, "rev-parse", "HEAD") {
		t.Fatal("the refreshed snapshot missed the new commit")
	}
}

// A preparation waits for a held lock, stops waiting when it is cancelled,
// and proceeds once the holder releases it.
func TestAHeldCacheLockIsWaitedForUntilReleasedOrCancelled(t *testing.T) {
	root := t.TempDir()
	source := filepath.Join(root, "source")
	gitIn(t, root, "init", "--quiet", "--bare", source)
	cache := filepath.Join(root, "cache")
	mkdirAll(t, filepath.Join(cache, "locks"))
	lock, held, err := tryCacheLock(core.ProcessExecutor{}, filepath.Join(cache, "locks/repository"))
	if err != nil || !held {
		t.Fatal(held, err)
	}
	prepare := func(cancelled func() bool) error {
		executor := &funcExecutor{execute: core.ProcessExecutor{}.Execute, cancelled: cancelled}
		snapshot := filepath.Join(cache, "sessions/waiter/repository.git")
		return prepareRepository(cacheLocation{}, cache, "podman", "repository", source, snapshot, nil, nil, nil, executor)
	}
	if err := prepare(func() bool { return true }); !errors.Is(err, core.ErrOperationCancelled) {
		t.Fatalf("a cancelled waiter: %v", err)
	}
	polls := 0
	err = prepare(func() bool {
		polls++
		if polls == 3 {
			if err := lock.release(); err != nil {
				t.Error(err)
			}
		}
		return false
	})
	if err != nil {
		t.Fatal(err)
	}
	if polls != 3 {
		t.Fatalf("waited through %d polls, want the release at the third", polls)
	}
}

func TestCacheGcRemovesOnlyOldOrphanSessionSnapshots(t *testing.T) {
	temporary := t.TempDir()
	cacheRoot := filepath.Join(temporary, "cache")
	orphan := filepath.Join(cacheRoot, "sessions/orphan-session")
	live := filepath.Join(cacheRoot, "sessions/live-session")
	starting := filepath.Join(cacheRoot, "sessions/starting-session")
	otherEngine := filepath.Join(cacheRoot, "sessions/docker-session")
	legacy := filepath.Join(cacheRoot, "sessions/legacy-session")
	engines := filepath.Join(cacheRoot, "session-engines")
	mkdirAll(t, orphan, live, otherEngine, legacy, engines)
	for name, engine := range map[string]string{
		"orphan-session":    "podman\n",
		"live-session":      "podman\n",
		"starting-session":  "podman\n",
		"docker-session":    "docker\n",
		"already-destroyed": "podman\n",
	} {
		if err := os.WriteFile(filepath.Join(engines, name), []byte(engine), 0o666); err != nil {
			t.Fatal(err)
		}
	}
	// A just-prepared snapshot whose container does not exist yet.
	inherited := filepath.Join(starting, "repository.git/objects/pack/old.pack")
	mkdirAll(t, filepath.Dir(inherited))
	if err := os.WriteFile(inherited, nil, 0o666); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{orphan, live, otherEngine, legacy, inherited} {
		age(t, path)
	}

	// Without a live-container inventory, GC must leave every session
	// snapshot intact so running shared checkouts never lose their objects.
	if err := collectGarbageWithLimit(cacheLocation{}, cacheRoot, "podman", nil, cacheMaxKib, core.ProcessExecutor{}); err != nil {
		t.Fatal(err)
	}
	for _, kept := range []string{orphan, live, otherEngine, legacy, inherited} {
		if !exists(kept) {
			t.Fatalf("%s was pruned without a container inventory", kept)
		}
	}

	if err := os.Remove(filepath.Join(cacheRoot, "last-gc")); err != nil {
		t.Fatal(err)
	}
	if err := collectGarbageWithLimit(cacheLocation{}, cacheRoot, "podman", &[]string{"live-session"}, cacheMaxKib, core.ProcessExecutor{}); err != nil {
		t.Fatal(err)
	}

	if exists(orphan) {
		t.Fatal("an old orphan snapshot remains")
	}
	if exists(filepath.Join(engines, "orphan-session")) {
		t.Fatal("the pruned session's engine record remains")
	}
	if exists(filepath.Join(engines, "already-destroyed")) {
		t.Fatal("the engine record of a missing session remains")
	}
	if !exists(live) {
		t.Fatal("a live session's snapshot was removed")
	}
	if !exists(otherEngine) {
		t.Fatal("podman GC must not prune docker snapshots")
	}
	if !exists(legacy) {
		t.Fatal("GC must not prune snapshots with unknown engine ownership")
	}
	// Hard-won: #1567: a just-prepared snapshot with no container yet was
	// collected because its hardlinked mirror objects carry old times.
	if !exists(inherited) {
		t.Fatal("a just-prepared snapshot was collected")
	}
}

// Hard-won: 020257d9f: destinations sharing a remote overwrote each other's cutoff snapshots.
func TestACutoffSnapshotContainsTheCutoffHistoryAlone(t *testing.T) {
	temporary := t.TempDir()
	source := filepath.Join(temporary, "source")
	cacheRoot := filepath.Join(temporary, cacheRelativeRoot)
	mkdirAll(t, source)
	gitIn(t, source, "init", "--quiet", "--initial-branch=main")
	gitIn(t, source, "config", "user.name", "Hel Test")
	gitIn(t, source, "config", "user.email", "hel@example.test")
	commit := func(message string) string {
		if err := os.WriteFile(filepath.Join(source, "README.md"), []byte(message+"\n"), 0o666); err != nil {
			t.Fatal(err)
		}
		gitIn(t, source, "add", "README.md")
		gitIn(t, source, "commit", "--quiet", "-m", message)
		return gitIn(t, source, "rev-parse", "HEAD")
	}
	commit("initial")
	gitIn(t, source, "switch", "--quiet", "-c", "trunk")
	base := commit("base")
	gitIn(t, source, "switch", "--quiet", "main")
	head := commit("head")
	later := commit("later")
	gitIn(t, source, "tag", "-a", "v-later", "-m", "later")
	cutoff := &core.HistoryCutoff{Head: head, Base: &base}

	remote := "git://127.0.0.1:9418/repository"
	config := filepath.Join(temporary, "gitconfig")
	gitIn(t, source, "config", "--file", config, "url."+source+".insteadOf", remote)
	setHome(t, temporary)
	executor := gitExecutor(map[string]string{
		"GIT_CONFIG_GLOBAL":   config,
		"GIT_CONFIG_NOSYSTEM": "1",
	})
	target := &core.TargetsTargetTemplate{
		Kind:      core.TargetsTargetTemplateLocalPodman,
		Container: &core.TargetsContainerTemplate{Image: "ubuntu:24.04", PullPolicy: core.ImagePullPolicyAuto},
	}
	repository := func(destination string, historyCutoff *core.HistoryCutoff) core.RepositorySpec {
		url := remote
		return core.RepositorySpec{URL: &url, Destination: destination, HistoryCutoff: historyCutoff}
	}
	bundle := &core.ProjectBundleSpec{
		Primary: "pinned",
		Repositories: []core.RepositorySpec{
			repository("pinned", cutoff),
			repository("other-pin", &core.HistoryCutoff{Head: base}),
			repository("full", nil),
		},
	}
	var mounts []core.AdditionalMount
	prepared, err := Prepare(target, "session-12345678", bundle, &mounts, nil, nil, nil, executor)
	if err != nil {
		t.Fatal(err)
	}
	if prepared == nil {
		t.Fatal("the clone cache was prepared")
	}
	if len(mounts) != 1 {
		t.Fatalf("mounts = %v", mounts)
	}
	var snapshots []string
	for _, repository := range bundle.Repositories {
		reference := *repository.Reference
		relative, ok := pathStripPrefix(reference, mounts[0].Destination)
		if !ok {
			t.Fatal(reference)
		}
		snapshots = append(snapshots, filepath.Join(mounts[0].Source, relative))
	}
	snapshot, other, full := snapshots[0], snapshots[1], snapshots[2]
	if snapshot == other {
		t.Fatal("two cutoffs of one remote share a snapshot")
	}
	entries, err := os.ReadDir(mounts[0].Source)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 3 {
		t.Fatalf("entries = %v", entries)
	}
	if got := gitIn(t, snapshot, "rev-parse", "refs/mj/head"); got != head {
		t.Fatalf("got %q, want %q", got, head)
	}
	if got := gitIn(t, snapshot, "rev-parse", "refs/mj/base"); got != base {
		t.Fatalf("got %q, want %q", got, base)
	}
	if got := gitIn(t, other, "rev-parse", "refs/mj/head"); got != base {
		t.Fatalf("got %q, want %q", got, base)
	}
	if gitIn(t, full, "rev-parse", "HEAD") != later {
		t.Fatal("the full snapshot is not at the latest commit")
	}
	key := repositoryCacheKey(remote)
	mirror := filepath.Join(cacheRoot, "mirrors", key, "repo.git")
	gitIn(t, mirror, "cat-file", "-e", later)

	checkout := filepath.Join(temporary, "checkout")
	gitIn(t, temporary, "clone", "--quiet", "--shared", "--no-checkout", snapshot, checkout)
	present := strings.Split(gitIn(t, checkout, "cat-file", "--batch-all-objects", "--batch-check=%(objectname)"), "\n")
	slices.Sort(present)
	var reachable []string
	for _, line := range strings.Split(gitIn(t, checkout, "rev-list", "--objects", head, base), "\n") {
		reachable = append(reachable, strings.SplitN(line, " ", 2)[0])
	}
	slices.Sort(reachable)
	reachable = slices.Compact(reachable)
	// The cutoff repository includes both requested histories.
	if !slices.Equal(present, reachable) {
		t.Fatalf("present %q, reachable %q", present, reachable)
	}
	if slices.Contains(present, later) {
		t.Fatal("later history entered the cutoff snapshot")
	}

	// A warm host-only mirror also serves a detached HEAD outside refs/*.
	gitIn(t, source, "switch", "--quiet", "--detach")
	detached := commit("unreferenced detached HEAD")
	refreshed := filepath.Join(filepath.Dir(full), "detached.git")
	if err := prepareRepository(cacheLocation{}, cacheRoot, "podman", key, remote, refreshed, nil, nil, nil, executor); err != nil {
		t.Fatal(err)
	}
	if gitIn(t, refreshed, "rev-parse", "HEAD") != detached {
		t.Fatal("the snapshot missed the detached HEAD")
	}

	// Cached cutoffs and cutoff commits already in the mirror need no remote.
	if err := os.Rename(source, source+".offline"); err != nil {
		t.Fatal(err)
	}
	warm := filepath.Join(filepath.Dir(full), "warm.git")
	originalCutoff := &core.HistoryCutoff{Head: head, Base: &base}
	if err := prepareRepository(cacheLocation{}, cacheRoot, "podman", key, remote, warm, originalCutoff, nil, nil, executor); err != nil {
		t.Fatal(err)
	}
	if gitIn(t, warm, "rev-parse", "HEAD") != head {
		t.Fatal("the warm cutoff snapshot is not at the cutoff head")
	}
	cold := filepath.Join(filepath.Dir(full), "cold.git")
	reverseCutoff := &core.HistoryCutoff{Head: base, Base: &head}
	if err := prepareRepository(cacheLocation{}, cacheRoot, "podman", key, remote, cold, reverseCutoff, nil, nil, executor); err != nil {
		t.Fatal(err)
	}
	if gitIn(t, cold, "rev-parse", "HEAD") != base {
		t.Fatal("the cold cutoff snapshot is not at the cutoff head")
	}
	if err := collectGarbageWithLimit(cacheLocation{}, cacheRoot, "podman", &[]string{"session-12345678"}, 0, executor); err != nil {
		t.Fatal(err)
	}
	cutoffs, err := os.ReadDir(filepath.Join(cacheRoot, "cutoffs"))
	if err != nil {
		t.Fatal(err)
	}
	if len(cutoffs) != 0 {
		t.Fatalf("cutoffs = %v", cutoffs)
	}
	if gitIn(t, warm, "rev-parse", "HEAD") != head {
		t.Fatal("evicting the cutoff cache changed a snapshot")
	}
	if gitIn(t, cold, "rev-parse", "HEAD") != base {
		t.Fatal("evicting the cutoff cache changed a snapshot")
	}

	// A cutoff the host cannot fetch fails before anything is mounted.
	missing := &core.HistoryCutoff{Head: strings.Repeat("1", 40)}
	if err := prepareRepository(cacheLocation{}, cacheRoot, "podman", key, remote, snapshot, missing, nil, nil, executor); err == nil {
		t.Fatal("an unfetchable cutoff succeeded")
	}
	if !exists(snapshot) {
		t.Fatal("a failed cutoff removed an existing snapshot")
	}
}

func TestGithubCutoffLaunchOnlyNeedsCredentialsOnCacheMiss(t *testing.T) {
	home := t.TempDir()
	setHome(t, home)
	source := filepath.Join(home, "source")
	mkdirAll(t, source)
	gitIn(t, source, "init", "--quiet", "--initial-branch=main")
	gitIn(t, source, "-c", "user.name=test", "-c", "user.email=test@example.org", "commit", "--allow-empty", "-m", "head")
	cutoff := &core.HistoryCutoff{Head: gitIn(t, source, "rev-parse", "HEAD")}
	url := "https://github.com/example/app.git"
	config := filepath.Join(home, "gitconfig")
	gitIn(t, source, "config", "--file", config, "url."+source+".insteadOf", url)
	executor := gitExecutor(map[string]string{"GIT_CONFIG_GLOBAL": config})
	root := filepath.Join(home, cacheRelativeRoot)
	key := repositoryCacheKey(url)
	unavailable := errors.New("credentials unavailable")
	calls := 0
	lookup := core.GithubTokenSource(func() (*string, error) { calls++; return nil, unavailable })
	prepare := func(token core.GithubTokenSource) error {
		return prepareRepository(cacheLocation{}, root, "podman", key, url, filepath.Join(root, "sessions", "seed", "app.git"), cutoff, nil, token, executor)
	}
	if err := prepare(lookup); !errors.Is(err, unavailable) {
		t.Fatalf("cold cache: %v", err)
	}
	if err := prepare(nil); err != nil {
		t.Fatal(err)
	}
	calls = 0
	if err := prepare(lookup); err != nil {
		t.Errorf("warm cache: %v", err)
	}
	target := &core.TargetsTargetTemplate{Kind: core.TargetsTargetTemplateLocalPodman, Container: &core.TargetsContainerTemplate{Image: "ubuntu:24.04", PullPolicy: core.ImagePullPolicyAuto}}
	bundle := &core.ProjectBundleSpec{Primary: "app", Repositories: []core.RepositorySpec{{Destination: "app", URL: &url, HistoryCutoff: cutoff}}}
	token := lookup.Once()
	var mounts []core.AdditionalMount
	if _, err := Prepare(target, "session-12345678", bundle, &mounts, token, nil, nil, executor); err != nil {
		t.Fatal(err)
	}
	_, err := targets.CloneCommands(bundle, "/workspace", token, func(args []string) core.CommandSpec { return core.NewCommandSpec(args[0], args[1:]) })
	if err != nil || bundle.Repositories[0].Reference == nil || calls != 0 {
		t.Errorf("warm launch: reference=%v calls=%d err=%v", bundle.Repositories[0].Reference, calls, err)
	}
}

// sshCacheHelper answers an SSH cache host's requests by running the real
// mj-worker helper in this process, and records each command and request.
// banner and footer are what the host's shell prints before and after the
// helper runs; between runs before the second request.
type sshCacheHelper struct {
	banner   string
	footer   string
	between  func()
	commands []core.CommandSpec
	requests []gitCachePrepare
}

func (h *sshCacheHelper) executor(t *testing.T) *funcExecutor {
	return &funcExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		if len(h.requests) == 1 && h.between != nil {
			h.between()
		}
		h.commands = append(h.commands, *command)
		input, ok := command.SensitiveStdin()
		if !ok {
			t.Fatalf("a clone-cache request without input: %q", command.Args)
		}
		var request gitCacheRequest
		if err := json.Unmarshal(input, &request); err != nil || request.Prepare == nil {
			t.Fatalf("not a preparation request: %v", err)
		}
		h.requests = append(h.requests, *request.Prepare)
		// The controller keeps the helper's input open until it finishes.
		open, keepOpen := io.Pipe()
		defer keepOpen.Close()
		stdout := bytes.NewBufferString(h.banner)
		err := runGitCacheHelper(io.MultiReader(bytes.NewReader(input), open), stdout)
		stdout.WriteString(h.footer)
		// mj-worker's exit status for the helper's result (workerbin.Main).
		switch {
		case err == nil:
			return core.CommandOutput{Stdout: stdout.Bytes()}, nil
		case errors.Is(err, ErrGitCacheTokenRequired):
			return core.CommandOutput{Status: GitCacheTokenRequiredExitCode, Stdout: stdout.Bytes()}, nil
		default:
			return core.CommandOutput{Status: 1, Stdout: stdout.Bytes(), Stderr: []byte(err.Error())}, nil
		}
	}}
}

// sshCacheFixture is a GitHub HTTPS source served from a local repository,
// and a cache for it on an SSH host whose helper runs in this process.
type sshCacheFixture struct {
	home, url, root, key string
	location             cacheLocation
}

func newSSHCacheFixture(t *testing.T) sshCacheFixture {
	home := t.TempDir()
	setHome(t, home)
	url := "https://github.com/example/app.git"
	// The helper runs Git through its own process executor, which inherits
	// this process's environment.
	for name, value := range sourceAs(t, home, url) {
		t.Setenv(name, value)
	}
	return sshCacheFixture{
		home:     home,
		url:      url,
		root:     filepath.Join(home, cacheRelativeRoot),
		key:      repositoryCacheKey(url),
		location: cacheLocation{host: CacheHost{SSH: &core.SshTarget{Destination: "cache.invalid"}}, worker: "bin/mj-worker"},
	}
}

// prepare prepares session's snapshot through helper and counts the lookups
// of lookup, which may be nil.
func (f sshCacheFixture) prepare(t *testing.T, helper *sshCacheHelper, session string, cutoff *core.HistoryCutoff, lookup core.GithubTokenSource) (int, error) {
	calls := 0
	var source core.GithubTokenSource
	if lookup != nil {
		source = func() (*string, error) { calls++; return lookup() }
	}
	snapshot := filepath.Join(f.root, "sessions", session, "app.git")
	err := prepareRepository(f.location, f.root, "podman", f.key, f.url, snapshot, cutoff, nil, source, helper.executor(t))
	return calls, err
}

// breakSource makes every later fetch of the source fail.
func (f sshCacheFixture) breakSource(t *testing.T) {
	config := filepath.Join(f.home, "broken-gitconfig")
	gitIn(t, f.home, "config", "--file", config, "url."+filepath.Join(f.home, "missing")+".insteadOf", f.url)
	t.Setenv("GIT_CONFIG_GLOBAL", config)
}

// The controller sends an SSH cache host's helper no token. A helper that
// reaches the network stops to ask for it and is run once more with the
// looked-up token; a warm cache never asks. Text the host's shell prints
// before or after the helper neither hides the request nor turns it into a
// finished preparation.
func TestSshCacheHostAsksForTheTokenOnlyBeforeANetworkFetch(t *testing.T) {
	for name, shell := range map[string]struct{ banner, footer string }{
		"quiet":        {},
		"banner":       {banner: "Welcome to the host\n", footer: "Goodbye\n"},
		"unterminated": {banner: "Welcome to the host", footer: "Goodbye"},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newSSHCacheFixture(t)
			root := fixture.root
			cutoff := &core.HistoryCutoff{Head: gitIn(t, filepath.Join(fixture.home, "source"), "rev-parse", "HEAD")}
			token := "github-token-that-must-stay-private"
			unavailable := errors.New("credentials unavailable")
			pendingWithoutToken := func(helper *sshCacheHelper) {
				t.Helper()
				if first := helper.requests[0]; !first.TokenPending || first.Token != nil {
					t.Fatalf("first request: pending=%v token=%v", first.TokenPending, first.Token != nil)
				}
				assertTokenHidden(t, &helper.commands[0], token)
				if input, _ := helper.commands[0].SensitiveStdin(); bytes.Contains(input, []byte(token)) {
					t.Fatal("the first request carries the token")
				}
			}

			helper := &sshCacheHelper{banner: shell.banner, footer: shell.footer}
			calls, err := fixture.prepare(t, helper, "failing", cutoff, func() (*string, error) { return nil, unavailable })
			if !errors.Is(err, unavailable) || calls != 1 || len(helper.requests) != 1 {
				t.Fatalf("cold cache, failing lookup: err=%v lookups=%d requests=%d", err, calls, len(helper.requests))
			}
			pendingWithoutToken(helper)
			for _, parent := range []string{filepath.Join(root, "mirrors"), filepath.Join(root, "cutoffs")} {
				entries, err := os.ReadDir(parent)
				if err != nil {
					t.Fatal(err)
				}
				if len(entries) != 0 {
					t.Fatalf("the helper left %s behind in %s", entries[0].Name(), parent)
				}
			}

			helper = &sshCacheHelper{banner: shell.banner, footer: shell.footer}
			calls, err = fixture.prepare(t, helper, "cold", cutoff, core.FixedGithubToken(&token))
			if err != nil || calls != 1 || len(helper.requests) != 2 {
				t.Fatalf("cold cache: err=%v lookups=%d requests=%d", err, calls, len(helper.requests))
			}
			pendingWithoutToken(helper)
			if retry := helper.requests[1]; retry.TokenPending || retry.Token == nil || *retry.Token != token {
				t.Fatalf("retry: pending=%v token=%v", retry.TokenPending, retry.Token != nil)
			}
			assertTokenHidden(t, &helper.commands[1], token)
			if !exists(filepath.Join(root, "sessions", "cold", "app.git")) {
				t.Fatal("the cold preparation published no snapshot")
			}

			helper = &sshCacheHelper{banner: shell.banner, footer: shell.footer}
			calls, err = fixture.prepare(t, helper, "warm", cutoff, func() (*string, error) { return nil, unavailable })
			if err != nil || calls != 0 || len(helper.requests) != 1 {
				t.Fatalf("warm cache: err=%v lookups=%d requests=%d", err, calls, len(helper.requests))
			}
			pendingWithoutToken(helper)
			if !exists(filepath.Join(root, "sessions", "warm", "app.git")) {
				t.Fatal("the warm preparation published no snapshot")
			}
		})
	}
}

// Two preparations that overlap share one mirror refresh. Asking for the
// token must not end that: a refresh another preparation publishes between
// the request and its retry satisfies the retry, whether the mirror was
// stale or missing when the request started. The source breaks before the
// retry, so a second fetch fails the test.
func TestSshCacheRetryKeepsTheMirrorGenerationItStartedFrom(t *testing.T) {
	token := "github-token"
	for name, warm := range map[string]bool{"stale mirror": true, "missing mirror": false} {
		t.Run(name, func(t *testing.T) {
			fixture := newSSHCacheFixture(t)
			if warm {
				if _, err := fixture.prepare(t, &sshCacheHelper{}, "earlier", nil, nil); err != nil {
					t.Fatal(err)
				}
			}
			generation := filepath.Join(fixture.root, "mirrors", fixture.key, "generation")
			started := readCacheText(generation)
			helper := &sshCacheHelper{between: func() {
				// The overlapping preparation publishes its refresh.
				if _, err := fixture.prepare(t, &sshCacheHelper{}, "overlapping", nil, nil); err != nil {
					t.Fatal(err)
				}
				if readCacheText(generation) == started {
					t.Fatal("the overlapping preparation published no new generation")
				}
				fixture.breakSource(t)
			}}
			calls, err := fixture.prepare(t, helper, "retried", nil, core.FixedGithubToken(&token))
			if err != nil || calls != 1 || len(helper.requests) != 2 {
				t.Fatalf("err=%v lookups=%d requests=%d", err, calls, len(helper.requests))
			}
			if observed := helper.requests[1].ObservedGeneration; observed == nil || *observed != started {
				t.Fatalf("the retry starts from %v, not %q", observed, started)
			}
		})
	}
}

// A token request whose reply is missing or damaged fails the preparation
// rather than passing for a finished one, so Prepare publishes no reference
// to the snapshot the helper never made.
func TestSshCacheTokenRequestWithoutItsReplyFails(t *testing.T) {
	for name, stdout := range map[string]string{
		"missing": "Welcome to the host\n",
		"damaged": "\n" + gitCacheReplyPrefix + "{\"observed_generation\":\n",
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			requests := 0
			asking := &funcExecutor{execute: func(*core.CommandSpec) (core.CommandOutput, error) {
				requests++
				return core.CommandOutput{Status: GitCacheTokenRequiredExitCode, Stdout: []byte(stdout)}, nil
			}}
			location := cacheLocation{host: CacheHost{SSH: &core.SshTarget{Destination: "cache.invalid"}}, worker: "bin/mj-worker"}
			token := "github-token"
			url := "https://github.com/example/app.git"
			err := prepareRepository(location, root, "podman", repositoryCacheKey(url), url,
				filepath.Join(root, "sessions", "session-12345678", "app.git"), nil, nil, core.FixedGithubToken(&token), asking)
			if err == nil || requests != 1 {
				t.Fatalf("err=%v requests=%d", err, requests)
			}
		})
	}
}
