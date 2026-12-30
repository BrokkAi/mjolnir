//go:build unix

// Port of the Unix-only tests in mj-build-cache/src/git_cache.rs.

package buildcache

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func firstObjectFile(root string) (string, bool) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return "", false
	}
	isHex := func(name string) bool {
		for i := 0; i < len(name); i++ {
			c := name[i]
			if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
				return false
			}
		}
		return true
	}
	for _, entry := range entries {
		path := filepath.Join(root, entry.Name())
		if !entry.IsDir() || len(entry.Name()) != 2 || !isHex(entry.Name()) {
			continue
		}
		objects, err := os.ReadDir(path)
		if err != nil {
			return "", false
		}
		for _, object := range objects {
			if object.Type().IsRegular() {
				return filepath.Join(path, object.Name()), true
			}
		}
	}
	packs, err := os.ReadDir(filepath.Join(root, "pack"))
	if err != nil {
		return "", false
	}
	for _, pack := range packs {
		if filepath.Ext(pack.Name()) == ".pack" {
			return filepath.Join(root, "pack", pack.Name()), true
		}
	}
	return "", false
}

func mode(t *testing.T, path string) os.FileMode {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Mode().Perm()
}

// Hard-won: 020257d9f: cached GitHub mirrors reused the original fetch transport.
func TestLocalSnapshotHardlinksObjectsButOwnsItsRefs(t *testing.T) {
	temporary := t.TempDir()
	source := filepath.Join(temporary, "source")
	cacheRoot := filepath.Join(temporary, "cache")
	snapshot := filepath.Join(cacheRoot, "sessions/session-12345678/repository.git")
	for _, step := range []struct {
		args    []string
		purpose string
	}{
		{[]string{"init", "--initial-branch=main", source}, "initialize source repository"},
		{[]string{"-C", source, "config", "user.name", "Hel Test"}, "configure test user"},
		{[]string{"-C", source, "config", "user.email", "hel@example.test"}, "configure test email"},
	} {
		command := core.NewCommandSpec("git", step.args).WithPurpose(step.purpose)
		if _, err := checked(mustRun(t, command), &command); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(source, "README.md"), []byte("cached objects\n"), 0o666); err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		args    []string
		purpose string
	}{
		{[]string{"-C", source, "add", "README.md"}, "stage test content"},
		{[]string{"-C", source, "commit", "-m", "initial"}, "commit test content"},
	} {
		command := core.NewCommandSpec("git", step.args).WithPurpose(step.purpose)
		if _, err := checked(mustRun(t, command), &command); err != nil {
			t.Fatal(err)
		}
	}

	sshURL := "git@github.com:example/cache.git"
	httpsURL := "https://github.com/example/cache.git"
	config := filepath.Join(temporary, "gitconfig")
	rewrite := "url." + source + ".insteadOf"
	gitIn(t, source, "config", "--file", config, rewrite, sshURL)
	executor := gitExecutor(map[string]string{
		"GIT_CONFIG_GLOBAL":   config,
		"GIT_CONFIG_NOSYSTEM": "1",
	})
	key := repositoryCacheKey(sshURL)
	prepare := func(url, snapshot string) error {
		return prepareRepository(cacheLocation{}, cacheRoot, "podman", key, url, snapshot, nil, nil, nil, executor)
	}
	if err := prepare(sshURL, snapshot); err != nil {
		t.Fatal(err)
	}

	mirror := filepath.Join(cacheRoot, "mirrors", key, "repo.git")
	object, ok := firstObjectFile(filepath.Join(mirror, "objects"))
	if !ok {
		t.Fatal("the mirror has no object")
	}
	relative, ok := pathStripPrefix(object, mirror)
	if !ok {
		t.Fatal(object)
	}
	snapshotObject := filepath.Join(snapshot, relative)
	mirrorDevice, mirrorInode := deviceAndInode(t, object)
	snapshotDevice, snapshotInode := deviceAndInode(t, snapshotObject)
	if mirrorDevice != snapshotDevice || mirrorInode != snapshotInode {
		t.Fatal("the snapshot does not hardlink the mirror's objects")
	}
	if inode(t, filepath.Join(mirror, "HEAD")) == inode(t, filepath.Join(snapshot, "HEAD")) {
		t.Fatal("the snapshot shares the mirror's refs")
	}
	if mode(t, filepath.Dir(snapshot))&0o005 != 0o005 {
		t.Fatalf("session root mode = %o", mode(t, filepath.Dir(snapshot)))
	}
	if mode(t, snapshotObject)&0o004 != 0o004 {
		t.Fatalf("object mode = %o", mode(t, snapshotObject))
	}

	initial := gitIn(t, snapshot, "rev-parse", "--verify", "HEAD")
	// Retire the original transport after populating the shared mirror.
	gitIn(t, source, "config", "--file", config, rewrite, httpsURL)
	missing := filepath.Join(temporary, "missing")
	gitIn(t, source, "config", "--file", config, "url."+missing+".insteadOf", sshURL)
	gitIn(t, source, "switch", "--quiet", "-c", "new-default")
	gitIn(t, source, "commit", "--quiet", "--allow-empty", "-m", "new upstream state")
	if repositoryCacheKey(httpsURL) != key {
		t.Fatal("GitHub transports do not share a mirror")
	}
	refreshed := filepath.Join(filepath.Dir(snapshot), "refreshed.git")
	if err := prepare(httpsURL, refreshed); err != nil {
		t.Fatal(err)
	}
	if gitIn(t, refreshed, "rev-parse", "refs/heads/new-default") != gitIn(t, source, "rev-parse", "HEAD") {
		t.Fatal("the refreshed snapshot missed the new upstream state")
	}
	if gitIn(t, snapshot, "rev-parse", "HEAD") != initial {
		t.Fatal("refreshing the mirror changed an existing snapshot")
	}
}

// Hard-won: #1671: cancelling a remote clone left Git, the lock and its partial mirror behind.
func TestRemoteCacheStdinEOFCleansUpAndAllowsSameKeyRetry(t *testing.T) {
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	source := filepath.Join(root, "source.git")
	gitIn(t, root, "init", "--quiet", "--bare", source)
	mkdirAll(t, bin)
	realGit := lookPath(t, "git")
	writeExecutable(t, filepath.Join(bin, "git"), `#!/bin/sh
set -eu
case " $* " in
*" clone "*)
    if [ "$SLOW_CLONE" = 1 ]; then
        [ "${GH_TOKEN:-}" = "$EXPECTED_TOKEN" ]
        sleep 60 &
        printf '%s %s' "$" "$!" > "$CLONE_STARTED.writing"
        mv "$CLONE_STARTED.writing" "$CLONE_STARTED"
        wait
    fi
    ps -o pgid= -p "$$" > "$CLONE_GROUP"
    ;;
esac
exec "$REAL_GIT" "$@"
`)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	t.Setenv("REAL_GIT", realGit)
	unsetenv(t, "GH_TOKEN")

	for _, token := range []string{"", "fixture-token"} {
		name := "without-token"
		if token != "" {
			name = "with-token"
		}
		cache := filepath.Join(root, name)
		snapshot := filepath.Join(cache, "sessions/fixture/repository.git")
		started := filepath.Join(root, name+"-started")
		group := filepath.Join(root, name+"-group")
		t.Setenv("EXPECTED_TOKEN", token)
		t.Setenv("CLONE_STARTED", started)
		t.Setenv("CLONE_GROUP", group)
		operation := gitCachePrepare{
			CacheRoot: cache, Key: "repository", Source: source, Snapshot: snapshot,
			SourceID: "fixture-source", Engine: "podman", StaleCap: defaultStaleLockAttempts,
		}
		request, err := json.Marshal(gitCacheRequestFor(operation))
		if err != nil {
			t.Fatal(err)
		}
		var reply gitCacheTokenReply
		if token != "" {
			reply.Token = &token
		}
		answer, err := json.Marshal(reply)
		if err != nil {
			t.Fatal(err)
		}
		// The controller holds the helper's input open for as long as it
		// wants the preparation, and answers its token request there.
		start := func() (*io.PipeWriter, <-chan error) {
			t.Helper()
			reader, writer := io.Pipe()
			output := writerFunc(func(text []byte) {
				if bytes.Contains(text, []byte(gitCacheTokenRequest)) {
					_, _ = writer.Write(append(slices.Clone(answer), '\n'))
				}
			})
			done := make(chan error, 1)
			go func() { done <- runGitCacheHelper(reader, output) }()
			if _, err := writer.Write(append(slices.Clone(request), '\n')); err != nil {
				t.Fatal(err)
			}
			return writer, done
		}
		finish := func(done <-chan error) error {
			t.Helper()
			select {
			case err := <-done:
				return err
			case <-time.After(20 * time.Second):
				t.Fatalf("%s: the helper did not return", name)
				return nil
			}
		}
		assertNoLock := func() {
			t.Helper()
			if _, err := os.Stat(filepath.Join(cache, "locks/repository")); !os.IsNotExist(err) {
				t.Fatalf("%s: the lock remains: %v", name, err)
			}
		}

		t.Setenv("SLOW_CLONE", "1")
		input, done := start()
		for deadline := time.Now().Add(20 * time.Second); !exists(started); time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("%s: clone never started", name)
			}
		}
		if err := input.Close(); err != nil {
			t.Fatal(err)
		}
		if err := finish(done); !errors.Is(err, core.ErrOperationCancelled) {
			t.Fatalf("%s: %v", name, err)
		}
		// The clone's own child is reaped by init, a moment after the kill.
		for _, pid := range strings.Fields(readText(t, started)) {
			probe := core.NewCommandSpec("ps", []string{"-p", pid})
			for deadline := time.Now().Add(5 * time.Second); mustRun(t, probe).Status == 0; time.Sleep(10 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatalf("%s: clone process %s survived", name, pid)
				}
			}
		}
		assertNoLock()
		if mirrors, err := os.ReadDir(filepath.Join(cache, "mirrors")); err != nil || len(mirrors) != 0 {
			t.Fatalf("%s: mirrors %v, %v", name, mirrors, err)
		}

		t.Setenv("SLOW_CLONE", "0")
		input, done = start()
		if err := finish(done); err != nil {
			t.Fatal(err)
		}
		if err := input.Close(); err != nil {
			t.Fatal(err)
		}
		if info, err := os.Stat(filepath.Join(snapshot, "HEAD")); err != nil || !info.Mode().IsRegular() {
			t.Fatalf("%s: snapshot HEAD: %v", name, err)
		}
		groupID := strings.TrimSpace(readText(t, group))
		processes := mustRun(t, core.NewCommandSpec("ps", []string{"-A", "-o", "pgid="}))
		if processes.Status != 0 {
			t.Fatalf("%#v", processes)
		}
		for _, pgid := range strings.Split(string(processes.Stdout), "\n") {
			if strings.TrimSpace(pgid) == groupID {
				t.Fatalf("%s: process group %s survived", name, groupID)
			}
		}
		assertNoLock()
		if mirrors, err := os.ReadDir(filepath.Join(cache, "mirrors")); err != nil || len(mirrors) != 1 {
			t.Fatalf("%s: mirrors %v, %v", name, mirrors, err)
		}
	}
}

// Two preparations of one source on an SSH host overlap: the first asks for
// the token while the second has already started. The first one's refresh
// satisfies the second, so the second must never consult its token source,
// which fails here.
func TestOverlappingSshCachePreparationsLookTheTokenUpOnlyForTheFetch(t *testing.T) {
	fixture := newSSHCacheFixture(t)
	if _, err := fixture.prepare(t, &sshCacheHelper{}, "earlier", nil, nil); err != nil {
		t.Fatal(err)
	}
	// Every `ps` the helpers run is logged: the second preparation runs its
	// first one at the mirror lock, after reading the generation it starts
	// from.
	bin := filepath.Join(fixture.home, "bin")
	mkdirAll(t, bin)
	log := filepath.Join(fixture.home, "ps.log")
	writeExecutable(t, filepath.Join(bin, "ps"), "#!/bin/sh\necho called >> \"$PS_LOG\"\nexec \"$REAL_PS\" \"$@\"\n")
	t.Setenv("REAL_PS", lookPath(t, "ps"))
	t.Setenv("PS_LOG", log)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	calls := func() int {
		logged, _ := os.ReadFile(log)
		return strings.Count(string(logged), "\n")
	}

	token := "github-token"
	unavailable := errors.New("credentials unavailable")
	type result struct {
		lookups int
		err     error
	}
	second := make(chan result, 1)
	first := func() (*string, error) {
		before := calls()
		go func() {
			lookups, err := fixture.prepare(t, &sshCacheHelper{}, "second", nil, func() (*string, error) { return nil, unavailable })
			second <- result{lookups, err}
		}()
		for deadline := time.Now().Add(20 * time.Second); calls() == before; time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Error("the second preparation never reached the mirror lock")
				break
			}
		}
		return &token, nil
	}
	lookups, err := fixture.prepare(t, &sshCacheHelper{}, "first", nil, first)
	if err != nil || lookups != 1 {
		t.Fatalf("first preparation: err=%v lookups=%d", err, lookups)
	}
	var overlapping result
	select {
	case overlapping = <-second:
	case <-time.After(30 * time.Second):
		t.Fatal("the second preparation did not finish")
	}
	if overlapping.err != nil || overlapping.lookups != 0 {
		t.Fatalf("second preparation: err=%v lookups=%d", overlapping.err, overlapping.lookups)
	}
	if !exists(filepath.Join(fixture.root, "sessions", "second", "app.git")) {
		t.Fatal("the second preparation published no snapshot")
	}
}

// Cancelling a preparation while the controller looks the token up closes
// the helper's input at once: the helper stops on that EOF and releases its
// lock well within the grace, without its SSH session being killed, and the
// preparation returns without waiting for the lookup.
func TestCancellingASlowTokenLookupLetsTheHelperReleaseItsLock(t *testing.T) {
	if os.Getenv(gitCacheHelperProcess) != "" {
		if err := RunGitCacheHelper(os.Stdin); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	fixture := newSSHCacheFixture(t)
	bin := t.TempDir()
	// The host is this computer, reached through a stand-in for ssh.
	core.InstallScriptOnlyFake(bin, "ssh", "for last; do :; done\nexec sh -c \"$last\"\n")
	core.InstallScriptOnlyFake(bin, "mj-worker", gitCacheHelperProcess+"=1 exec "+core.PosixQuote(os.Args[0])+" -test.run='^"+t.Name()+"$'\n")
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	core.SetSSHConnectionSharingForTest(&core.SshSharingForTest{Kind: core.SshSharingForTestDisabled})
	t.Cleanup(func() { core.SetSSHConnectionSharingForTest(nil) })
	location := cacheLocation{host: CacheHost{SSH: &core.SshTarget{Destination: "user@cache", SSHArgs: []string{}}},
		worker: filepath.Join(bin, "mj-worker")}

	cancelled := new(atomic.Bool)
	asked := make(chan time.Time, 1)
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	t.Cleanup(unblock)
	returned := make(chan struct{})
	lookup := func() (*string, error) {
		defer close(returned)
		cancelled.Store(true)
		asked <- time.Now()
		<-release
		token := "github-token"
		return &token, nil
	}
	done := make(chan error, 1)
	go func() {
		snapshot := filepath.Join(fixture.root, "sessions", "cancelled", "app.git")
		done <- prepareRepository(location, fixture.root, "podman", fixture.key, fixture.url, snapshot, nil, nil, lookup,
			core.NewCancellableProcessExecutor(cancelled))
	}()
	var started time.Time
	select {
	case started = <-asked:
		// No lookup outlives the test.
		t.Cleanup(func() {
			unblock()
			<-returned
		})
	case err := <-done:
		t.Fatalf("the helper never asked for the token: %v", err)
	case <-time.After(20 * time.Second):
		t.Fatal("the helper never asked for the token")
	}
	lock := filepath.Join(fixture.root, "locks", fixture.key)
	bound := started.Add(4 * time.Second)
	for exists(lock) {
		if time.Now().After(bound) {
			t.Fatal("the helper kept its lock while the token was looked up")
		}
		time.Sleep(10 * time.Millisecond)
	}
	select {
	case err := <-done:
		if !errors.Is(err, core.ErrOperationCancelled) {
			t.Fatalf("%v", err)
		}
	case <-time.After(time.Until(bound)):
		t.Fatal("the preparation waited for the token lookup")
	}
	if mirrors, err := os.ReadDir(filepath.Join(fixture.root, "mirrors")); err != nil || len(mirrors) != 0 {
		t.Fatalf("mirrors %v, %v", mirrors, err)
	}
}

// Hard-won: #1466: the clone cache forced accept-new over the operator's GIT_SSH_COMMAND
func TestTheCloneCacheReachesSshRemotesWithTheControllersSshCommand(t *testing.T) {
	temporary := t.TempDir()
	bin := filepath.Join(temporary, "bin")
	mkdirAll(t, bin)
	log := filepath.Join(temporary, "ssh-arguments")
	writeExecutable(t, filepath.Join(bin, "ssh"), "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$SSH_TEST_LOG\"\nexit 255\n")
	executor := gitExecutor(map[string]string{
		"PATH":                bin + ":" + os.Getenv("PATH"),
		"SSH_TEST_LOG":        log,
		"GIT_CONFIG_GLOBAL":   "/dev/null",
		"GIT_CONFIG_NOSYSTEM": "1",
	})
	cache := filepath.Join(temporary, "cache with spaces")
	unsetenv(t, "GIT_SSH")
	for _, check := range []struct{ operator, chosen string }{
		{"", "StrictHostKeyChecking=accept-new"},
		{"ssh -o StrictHostKeyChecking=yes", "StrictHostKeyChecking=yes"},
	} {
		if check.operator == "" {
			unsetenv(t, "GIT_SSH_COMMAND")
		} else {
			t.Setenv("GIT_SSH_COMMAND", check.operator)
		}
		os.Remove(log)
		err := prepareRepository(cacheLocation{}, cache, "podman", "repository", "ssh://git.example.invalid/repository.git",
			filepath.Join(cache, "sessions/one/repository.git"), nil, nil, nil, executor)
		if err == nil {
			t.Fatal("the fake SSH refuses every connection")
		}
		arguments, err := os.ReadFile(log)
		if err != nil {
			t.Fatalf("%s: SSH never ran: %v", check.operator, err)
		}
		options := strings.Split(strings.TrimRight(string(arguments), "\n"), "\n")
		if !slices.Contains(options, check.chosen) {
			t.Fatalf("%s: %s", check.operator, arguments)
		}
		count := 0
		for _, option := range options {
			if strings.HasPrefix(option, "StrictHostKeyChecking=") {
				count++
			}
		}
		if count != 1 {
			t.Fatalf("%s: %s", check.operator, arguments)
		}
	}
}

// Hard-won: #1388: packing one session's history blocked every clone of the same repository.
// Hard-won: 1bd051d40: a lock that did not exclude was acquired twice.
func TestConcurrentSnapshotsShareARefreshAndSurviveMirrorEviction(t *testing.T) {
	t.Parallel()
	temporary := t.TempDir()
	root := temporary
	source := filepath.Join(root, "source with spaces")
	cache := filepath.Join(root, "cache")
	wrappers := filepath.Join(root, "bin")
	mkdirAll(t, source, wrappers)
	gitIn(t, source, "init", "--quiet", "--initial-branch=main")
	gitIn(t, source, "config", "user.name", "Cache Test")
	gitIn(t, source, "config", "user.email", "cache@example.test")
	if err := os.WriteFile(filepath.Join(source, "data"), []byte(strings.Repeat("a", 128*1024)), 0o666); err != nil {
		t.Fatal(err)
	}
	gitIn(t, source, "add", "data")
	gitIn(t, source, "commit", "--quiet", "-m", "cutoff")
	head := gitIn(t, source, "rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(source, "data"), []byte("later history"), 0o666); err != nil {
		t.Fatal(err)
	}
	gitIn(t, source, "commit", "--quiet", "-am", "later")
	later := gitIn(t, source, "rev-parse", "HEAD")
	cutoff := &core.HistoryCutoff{Head: head}

	gitWrapper := `#!/bin/sh
set -eu
wait_for() {
    attempts=0
    while [ ! -f "$1" ]; do
        attempts=$((attempts + 1))
        if [ "$attempts" -ge 1200 ]; then
            echo "cache regression gate timed out: $1" >&2
            exit 99
        fi
        sleep 0.05
    done
}
if { [ "$1" = clone ] && [ "$2" = --mirror ] && [ "$3" = -- ]; } ||
   { [ "${1#--git-dir=}" != "$1" ] && [ "$2" = fetch ] && [ "$3" = --prune ]; }; then
    echo refresh >> "$CACHE_TEST_ROOT/refreshes"
    : > "$CACHE_TEST_ROOT/refresh-started"
    wait_for "$CACHE_TEST_ROOT/release-refresh"
fi
if [ "$1" = -C ] && [ "$3" = fetch ] && [ "$4" != --prune ]; then
    if [ "${CACHE_TEST_PAUSE_FETCH:-0}" = 1 ]; then
        : > "$CACHE_TEST_ROOT/snapshot-pinned"
        wait_for "$CACHE_TEST_ROOT/release-snapshot"
    fi
    if [ "${CACHE_TEST_FAIL_FETCH:-0}" = 1 ]; then
        echo 'injected cutoff failure' >&2
        exit 42
    fi
fi
exec "$CACHE_TEST_GIT" "$@"
`
	writeExecutable(t, filepath.Join(wrappers, "git"), gitWrapper)
	environment := map[string]string{
		"PATH":            wrappers + ":" + os.Getenv("PATH"),
		"CACHE_TEST_ROOT": root,
		"CACHE_TEST_GIT":  lookPath(t, "git"),
	}
	cancelled := new(atomic.Bool)
	first := cancellableGitExecutor(environmentWith(environment, map[string]string{"CACHE_TEST_PAUSE_FETCH": "1"}), cancelled)
	second := cancellableGitExecutor(environment, cancelled)
	// A preparation asks whether it is cancelled each time it finds a lock held.
	second.cancelled = func() bool {
		if err := os.WriteFile(filepath.Join(root, "waiter-started"), nil, 0o666); err != nil {
			t.Error(err)
		}
		return cancelled.Load()
	}
	snapshotA := filepath.Join(cache, "sessions/first/repository.git")
	snapshotB := filepath.Join(cache, "sessions/second/repository.git")
	prepare := func(snapshot string, executor core.CommandExecutor) error {
		return prepareRepository(cacheLocation{}, cache, "podman", "repository", source, snapshot, cutoff, nil, nil, executor)
	}
	waitFor := func(name string) {
		t.Helper()
		marker := filepath.Join(root, name)
		deadline := time.Now().Add(20 * time.Second)
		for !exists(marker) && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		if !exists(marker) {
			t.Fatalf("missing regression marker: %s", name)
		}
	}

	var preparations sync.WaitGroup
	defer func() {
		// Cancel and unblock both writers even when an assertion fails or a
		// preparation stalls on lock acquisition, before TempDir removes the
		// repositories they own.
		cancelled.Store(true)
		for _, name := range []string{"release-refresh", "release-snapshot"} {
			if err := os.WriteFile(filepath.Join(root, name), nil, 0o666); err != nil {
				t.Errorf("release %s: %v", name, err)
			}
		}
		preparations.Wait()
	}()
	aDone := make(chan error, 1)
	preparations.Add(1)
	go func() { defer preparations.Done(); aDone <- prepare(snapshotA, first) }()
	waitFor("refresh-started")
	bDone := make(chan error, 1)
	preparations.Add(1)
	go func() { defer preparations.Done(); bDone <- prepare(snapshotB, second) }()
	waitFor("waiter-started")
	// The old implementation abandons this accepted wait after five seconds.
	select {
	case err := <-bDone:
		t.Fatalf("the waiter finished before the refresh was released: %v", err)
	case <-time.After(6 * time.Second):
	}
	if err := os.WriteFile(filepath.Join(root, "release-refresh"), nil, 0o666); err != nil {
		t.Fatal(err)
	}
	waitFor("snapshot-pinned")
	mounted, err := os.ReadDir(filepath.Dir(snapshotA))
	if err != nil {
		t.Fatal(err)
	}
	if len(mounted) != 0 {
		t.Fatalf("a full-history pin entered the session subtree: %v", mounted)
	}
	// A private snapshot must own its files even if the shared mirror is
	// evicted.
	if err := collectGarbageWithLimit(cacheLocation{}, cache, "podman", &[]string{"first", "second"}, 0, core.ProcessExecutor{}); err != nil {
		t.Fatal(err)
	}
	evicted := !exists(filepath.Join(cache, "mirrors/repository"))
	if err := os.WriteFile(filepath.Join(root, "release-snapshot"), nil, 0o666); err != nil {
		t.Fatal(err)
	}
	var completed error
	select {
	case completed = <-bDone:
	case <-time.After(20 * time.Second):
		t.Fatal("the waiter did not finish")
	}
	var firstResult error
	select {
	case firstResult = <-aDone:
	case <-time.After(20 * time.Second):
		t.Fatal("the first preparation did not finish")
	}
	if completed != nil {
		t.Fatal(completed)
	}
	if firstResult != nil {
		t.Fatal(firstResult)
	}
	if !evicted {
		t.Fatal("the shared mirror was not evicted while the reader was pinned")
	}
	refreshes := strings.Split(strings.TrimRight(readText(t, filepath.Join(root, "refreshes")), "\n"), "\n")
	if len(refreshes) != 1 {
		t.Fatalf("refreshes = %q", refreshes)
	}
	if mirrors, err := os.ReadDir(filepath.Join(cache, "mirrors")); err != nil || len(mirrors) != 0 {
		t.Fatalf("mirrors = %v, %v", mirrors, err)
	}
	for _, snapshot := range []string{snapshotA, snapshotB} {
		if got := gitIn(t, snapshot, "rev-parse", "refs/mj/head"); got != head {
			t.Fatal(got)
		}
		checkout := strings.TrimSuffix(snapshot, filepath.Ext(snapshot)) + ".checkout"
		gitIn(t, root, "init", "--quiet", "--bare", checkout)
		gitIn(t, checkout, "fetch", "--quiet", "--", snapshot, head)
		if result := mustRun(t, core.NewCommandSpec("git", []string{"-C", checkout, "cat-file", "-e", later})); result.Status == 0 {
			t.Fatal("later history entered the snapshot")
		}
		entries, err := os.ReadDir(filepath.Dir(snapshot))
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			name := entry.Name()
			if strings.Contains(name, ".pinned-") || strings.Contains(name, ".cutoff-") || strings.Contains(name, ".partial-") {
				t.Fatalf("leftover %s", name)
			}
		}
	}

	if err := os.RemoveAll(filepath.Join(cache, "cutoffs")); err != nil {
		t.Fatal(err)
	}
	failing := gitExecutor(environmentWith(environment, map[string]string{"CACHE_TEST_FAIL_FETCH": "1"}))
	failed := filepath.Join(cache, "sessions/failed/repository.git")
	err = prepare(failed, failing)
	if err == nil || !strings.Contains(err.Error(), "injected cutoff failure") {
		t.Fatalf("error = %v", err)
	}
	if entries, err := os.ReadDir(filepath.Dir(failed)); err != nil || len(entries) != 0 {
		t.Fatalf("entries = %v, %v", entries, err)
	}
	if exists(filepath.Join(cache, "locks/repository")) {
		t.Fatal("the failed preparation left its lock")
	}
	if locks, err := os.ReadDir(filepath.Join(cache, "locks")); err != nil || len(locks) != 0 {
		t.Fatalf("locks = %v, %v", locks, err)
	}
	if cutoffs, err := os.ReadDir(filepath.Join(cache, "cutoffs")); err != nil || len(cutoffs) != 0 {
		t.Fatalf("cutoffs = %v, %v", cutoffs, err)
	}
	mirrors, err := os.ReadDir(filepath.Join(cache, "mirrors"))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range mirrors {
		if entry.Name() != "repository" {
			t.Fatalf("mirror entry %s", entry.Name())
		}
	}
}

func TestAcquireLockWaitsForLiveOwnerPastStaleCapAndTimesOutForStaleLock(t *testing.T) {
	root := t.TempDir()
	source := filepath.Join(root, "source")
	cache := filepath.Join(root, "cache")
	wrappers := filepath.Join(root, "bin")
	mkdirAll(t, source, wrappers)
	gitIn(t, source, "init", "--quiet", "--initial-branch=main")
	gitIn(t, source, "config", "user.name", "Hel Test")
	gitIn(t, source, "config", "user.email", "hel@example.test")
	if err := os.WriteFile(filepath.Join(source, "README.md"), []byte("hello\n"), 0o666); err != nil {
		t.Fatal(err)
	}
	gitIn(t, source, "add", "README.md")
	gitIn(t, source, "commit", "--quiet", "-m", "initial")
	head := gitIn(t, source, "rev-parse", "HEAD")
	cutoff := &core.HistoryCutoff{Head: head}

	// Warm the cutoff cache first.
	warm := filepath.Join(cache, "sessions/warm/repository.git")
	if err := prepareRepository(cacheLocation{}, cache, "podman", "repository", source, warm, cutoff, nil, nil, core.ProcessExecutor{}); err != nil {
		t.Fatal(err)
	}

	lock := filepath.Join(cache, "locks", "cutoff-"+cutoffKey("repository", cutoff))
	pid := os.Getpid()
	ps := core.NewCommandSpec("ps", []string{"-o", "lstart=", "-p", strconv.Itoa(pid)})
	psOutput, err := checked(mustRun(t, ps), &ps)
	if err != nil {
		t.Fatal(err)
	}
	lstart := strings.TrimRight(string(psOutput.Stdout), "\n")

	// Exercise both live and stale paths with a small stale-poll cap.
	prepare := func(snapshot string, executor core.CommandExecutor) error {
		return prepareRepositoryWithStaleCap(cacheLocation{}, cache, "podman", "repository", source, snapshot, cutoff, nil, nil, executor, 5)
	}
	core.InstallFakeCommand(wrappers, "ps", "#!/bin/sh\nprintf '%s\\n' \"$CACHE_TEST_LSTART\"\n")
	// A preparation asks whether it is cancelled once in each poll of a held
	// lock, so the polls are counted there.
	polls, releaseAt := 0, 0
	executor := gitExecutor(map[string]string{
		"PATH":              wrappers + ":" + os.Getenv("PATH"),
		"CACHE_TEST_LSTART": lstart,
	})
	executor.cancelled = func() bool {
		polls++
		if polls == releaseAt {
			if err := os.Remove(lock); err != nil {
				t.Error(err)
			}
		}
		return false
	}

	// Hold the lock through cap+5 live-owner polls.
	if err := os.WriteFile(lock, []byte(fmt.Sprintf("%d\n%s\n", pid, lstart)), 0o666); err != nil {
		t.Fatal(err)
	}
	releaseAt = 10
	waiter := filepath.Join(cache, "sessions/waiter/repository.git")
	if err := prepare(waiter, executor); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(filepath.Join(waiter, "HEAD")); err != nil || !info.Mode().IsRegular() {
		t.Fatalf("the waiter snapshot has no HEAD: %v", err)
	}
	if polls != 10 {
		t.Fatalf("waited through %d polls, want the release at the tenth", polls)
	}

	// A live PID with a mismatched start time (simulating PID reuse) still
	// hits the stale-lock timeout instead of hanging forever, and so does an
	// unrecorded owner.
	for name, contents := range map[string]string{
		"reused": fmt.Sprintf("%d\nThu Jan  1 00:00:00 1970\n", pid),
		"stale":  "",
	} {
		if err := os.WriteFile(lock, []byte(contents), 0o666); err != nil {
			t.Fatal(err)
		}
		polls, releaseAt = 0, 0
		err = prepare(filepath.Join(cache, "sessions", name, "repository.git"), executor)
		if err == nil || !strings.Contains(err.Error(), "timed out waiting for clone-cache lock") {
			t.Fatalf("%s: error = %v", name, err)
		}
		if polls != 4 {
			t.Fatalf("%s lock: got %d polls before cap 5", name, polls)
		}
		if err := os.Remove(lock); err != nil {
			t.Fatal(err)
		}
	}
}

// environmentWith is a copy of environment with more variables.
func environmentWith(environment map[string]string, extra map[string]string) map[string]string {
	result := maps.Clone(environment)
	maps.Copy(result, extra)
	return result
}

// cancellableGitExecutor runs commands as local processes with extra
// environment and reports no Podman containers, stopping any in-flight command
// once cancelled is set.
func cancellableGitExecutor(environment map[string]string, cancelled *atomic.Bool) *funcExecutor {
	process := core.NewCancellableProcessExecutor(cancelled)
	return &funcExecutor{
		execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
			if command.Program == "podman" {
				return output(0, "[]", ""), nil
			}
			copied := *command
			copied.Env = maps.Clone(command.Env)
			if copied.Env == nil {
				copied.Env = map[string]string{}
			}
			maps.Copy(copied.Env, environment)
			return process.Execute(&copied)
		},
		cancelled: cancelled.Load,
	}
}

func TestSSHCacheHelperUsesHostSSHSettings(t *testing.T) {
	// included is a core.sshCommand that only the mirror gets, from an
	// includeIf rule on condition, which clone and refresh both read.
	// relative names the fake SSH by a path that resolves from the helper's
	// working directory.
	for _, tc := range []struct {
		name, config, condition, included, env, want string
		relative, system                             bool
	}{
		{name: "system include", system: true, config: "ssh -i system", want: "-i system"},
		{name: "global", config: "ssh -i global", want: "-i global"},
		{name: "environment", config: "ssh -i global", env: "ssh -i host", want: "-i host"},
		{name: "default", want: "BatchMode=yes"},
		{name: "gitdir", condition: "gitdir:<root>/", included: "ssh -i included", want: "-i included"},
		{name: "hasconfig", condition: "hasconfig:remote.*.url:ssh://git.example.invalid/**", included: "ssh -i included", want: "-i included"},
		{name: "relative", env: "./ssh -i relative", want: "-i relative", relative: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The controller's own command must not reach the host.
			t.Setenv("GIT_SSH_COMMAND", "ssh -i controller")
			unsetenv(t, "SSH_ASKPASS_REQUIRE")
			f := newSSHCacheFixture(t)
			f.url = "ssh://git.example.invalid/app.git"
			f.key = repositoryCacheKey(f.url)
			if tc.system {
				unsetenv(t, "GIT_CONFIG_NOSYSTEM")
				system := filepath.Join(f.home, "system")
				t.Setenv("GIT_CONFIG_SYSTEM", system)
				gitIn(t, f.home, "config", "--file", system, "include.path", "included")
				gitIn(t, f.home, "config", "--file", filepath.Join(f.home, "included"), "core.sshCommand", tc.config)
			} else if tc.config != "" {
				gitIn(t, f.home, "config", "--global", "core.sshCommand", tc.config)
			}
			if tc.included != "" {
				included := filepath.Join(f.home, "cache.gitconfig")
				gitIn(t, f.home, "config", "--file", included, "core.sshCommand", tc.included)
				homePhysical, err := filepath.EvalSymlinks(f.home)
				if err != nil {
					t.Fatal(err)
				}
				relRoot, err := filepath.Rel(f.home, f.root)
				if err != nil {
					t.Fatal(err)
				}
				gitRoot := filepath.Join(homePhysical, relRoot)
				condition := strings.ReplaceAll(tc.condition, "<root>", filepath.ToSlash(gitRoot))
				gitIn(t, f.home, "config", "--global", "includeIf."+condition+".path", included)
			}
			if tc.relative {
				t.Chdir(f.home)
			}
			t.Setenv("PATH", f.home+":"+os.Getenv("PATH"))
			writeExecutable(t, filepath.Join(f.home, "ssh"), `#!/bin/sh
echo "$SSH_ASKPASS_REQUIRE $*" >> "$HOME/arguments"
exec git-upload-pack "$HOME/source"
`)
			helper := &sshCacheHelper{hostSSHCommand: tc.env}
			for _, session := range []string{"clone", "refresh"} {
				log := filepath.Join(f.home, "arguments")
				if _, err := f.prepare(t, helper, session, nil, nil); err != nil {
					t.Fatal(err)
				}
				data, err := os.ReadFile(log)
				if err != nil {
					t.Fatal(err)
				}
				defaulted := tc.config == "" && tc.included == "" && tc.env == ""
				if !strings.HasPrefix(string(data), "force ") || strings.Contains(string(data), "-i controller") {
					t.Errorf("%s: want prompt guard and not the controller's command, got %s", session, data)
				} else if !strings.Contains(string(data), tc.want) || defaulted != strings.Contains(string(data), "StrictHostKeyChecking=accept-new") {
					t.Errorf("%s: want %s, got %s", session, tc.want, data)
				}
				if err := os.Remove(log); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

// A source in the other object format than the host's default: the mirror
// takes the source's format, as `git clone` negotiates it.
func TestColdCacheMirrorsASourceInEitherObjectFormat(t *testing.T) {
	for _, format := range []string{"sha1", "sha256"} {
		t.Run(format, func(t *testing.T) {
			temporary := t.TempDir()
			source := filepath.Join(temporary, "source")
			cacheRoot := filepath.Join(temporary, "cache")
			snapshot := filepath.Join(cacheRoot, "sessions/session-12345678/repository.git")
			gitIn(t, temporary, "init", "--quiet", "--object-format="+format, "--initial-branch=main", source)
			gitIn(t, source, "-c", "user.name=Hel Test", "-c", "user.email=hel@example.test", "commit", "--quiet", "--allow-empty", "-m", "initial")
			head := gitIn(t, source, "rev-parse", "HEAD")
			// The host's default is the other format.
			other := "sha256"
			if format == "sha256" {
				other = "sha1"
			}
			config := filepath.Join(temporary, "gitconfig")
			gitIn(t, temporary, "config", "--file", config, "init.defaultObjectFormat", other)
			executor := gitExecutor(map[string]string{"GIT_CONFIG_GLOBAL": config, "GIT_CONFIG_NOSYSTEM": "1"})
			if err := prepareRepository(cacheLocation{}, cacheRoot, "podman", "repository", source, snapshot, nil, nil, nil, executor); err != nil {
				t.Fatal(err)
			}
			if got := gitIn(t, snapshot, "rev-parse", "--show-object-format"); got != format {
				t.Fatalf("snapshot object format = %s, want %s", got, format)
			}
			if got := gitIn(t, snapshot, "rev-parse", "--verify", "HEAD"); got != head {
				t.Fatalf("snapshot HEAD = %s, want %s", got, head)
			}
		})
	}
}
