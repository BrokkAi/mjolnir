//go:build unix

// Port of the Unix-only tests in mj-build-cache/src/git_cache.rs.

package buildcache

import (
	"crypto/sha256"
	"fmt"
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
		return prepareRepository(CacheHost{}, cacheRoot, "podman", key, url, snapshot, nil, nil, nil, executor)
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
	executor := gitExecutor(map[string]string{
		"HOME":                temporary,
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
	prepared, err := Prepare(target, "session-12345678", bundle, &mounts, nil, nil, executor)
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
	if err := prepareRepository(CacheHost{}, cacheRoot, "podman", key, remote, refreshed, nil, nil, nil, executor); err != nil {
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
	if err := prepareRepository(CacheHost{}, cacheRoot, "podman", key, remote, warm, originalCutoff, nil, nil, executor); err != nil {
		t.Fatal(err)
	}
	if gitIn(t, warm, "rev-parse", "HEAD") != head {
		t.Fatal("the warm cutoff snapshot is not at the cutoff head")
	}
	cold := filepath.Join(filepath.Dir(full), "cold.git")
	reverseCutoff := &core.HistoryCutoff{Head: base, Base: &head}
	if err := prepareRepository(CacheHost{}, cacheRoot, "podman", key, remote, cold, reverseCutoff, nil, nil, executor); err != nil {
		t.Fatal(err)
	}
	if gitIn(t, cold, "rev-parse", "HEAD") != base {
		t.Fatal("the cold cutoff snapshot is not at the cutoff head")
	}
	if err := collectGarbageWithLimit(CacheHost{}, cacheRoot, "podman", &[]string{"session-12345678"}, 0, executor); err != nil {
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
	if err := prepareRepository(CacheHost{}, cacheRoot, "podman", key, remote, snapshot, missing, nil, nil, executor); err == nil {
		t.Fatal("an unfetchable cutoff succeeded")
	}
	if !exists(snapshot) {
		t.Fatal("a failed cutoff removed an existing snapshot")
	}
}

// Hard-won: #1671: cancelling a remote clone left Git, the lock and its partial mirror behind.
func TestRemoteCacheStdinEOFCleansUpAndAllowsSameKeyRetry(t *testing.T) {
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	source := filepath.Join(root, "source.git")
	initialize := core.NewCommandSpec("git", []string{"init", "--bare", source})
	output, err := core.ProcessExecutor{}.Execute(&initialize)
	if err != nil {
		t.Fatal(err)
	}
	if output.Status != 0 {
		t.Fatalf("%#v", output)
	}
	mkdirAll(t, bin)
	writeExecutable(t, filepath.Join(bin, "git"), `#!/bin/sh
set -eu
if [ "$SLOW_CLONE" = 1 ]; then
    [ "${GH_TOKEN:-}" = "$EXPECTED_TOKEN" ]
    sleep 60 &
    worker=$!
    trap 'wait "$worker" 2>/dev/null || :; printf "%s %s" "$$" "$worker" > "$CLONE_STOPPED"; exit 143' TERM
    printf 'clone started\n'
    wait "$worker"
fi
ps -o pgid= -p "$$" > "$CLONE_GROUP"
exec "$REAL_GIT" "$@"
`)
	lookup := core.NewCommandSpec("sh", []string{"-c", "command -v git"})
	realGitOutput, err := core.ProcessExecutor{}.Execute(&lookup)
	if err != nil {
		t.Fatal(err)
	}
	if realGitOutput.Status != 0 {
		t.Fatalf("%#v", realGitOutput)
	}
	realGit := strings.TrimSpace(string(realGitOutput.Stdout))

	for _, token := range []string{"", "fixture-token"} {
		hasToken := token != ""
		name, tokenFlag := "without-token", "0"
		if hasToken {
			name, tokenFlag = "with-token", "1"
		}
		cache := filepath.Join(root, name)
		snapshot := filepath.Join(cache, "sessions/fixture/repository.git")
		stopped := filepath.Join(cache, "stopped")
		group := filepath.Join(cache, "group")
		command := CacheHost{}.gitShellCommand(prepareRepositoryScript, []string{
			cache, "repository", source, snapshot, tokenFlag, "", "fixture-source", "0", "", "1", "", "podman",
		}, "prepare isolated EOF-watched repository").WithKeepStdinOpen()
		if hasToken {
			command = command.WithSensitiveStdin([]byte(token + "\n"))
		}
		command.EnvRemove = append(command.EnvRemove, "GH_TOKEN")
		for key, value := range map[string]string{
			"PATH":           bin + ":" + os.Getenv("PATH"),
			"REAL_GIT":       realGit,
			"EXPECTED_TOKEN": token,
			"CLONE_STOPPED":  stopped,
			"CLONE_GROUP":    group,
			"SLOW_CLONE":     "1",
		} {
			command.Env[key] = value
		}

		cancelled := new(atomic.Bool)
		slow := command.WithStreamReply(func(bytes []byte) {
			if bytes != nil {
				cancelled.Store(true)
			}
		})
		_, err := core.NewCancellableProcessExecutor(cancelled).WithDeadline(5 * time.Second).Execute(&slow)
		if err == nil || !strings.Contains(err.Error(), "cancelled") {
			t.Fatalf("%s: %v", name, err)
		}
		if !cancelled.Load() {
			t.Fatalf("%s: clone never started", name)
		}
		pids, err := os.ReadFile(stopped)
		if err != nil {
			t.Fatal(err)
		}
		for _, pid := range strings.Fields(string(pids)) {
			probe := core.NewCommandSpec("ps", []string{"-p", pid})
			output, err := core.ProcessExecutor{}.Execute(&probe)
			if err != nil {
				t.Fatal(err)
			}
			if output.Status == 0 {
				t.Fatalf("%s: clone process %s survived", name, pid)
			}
		}
		if _, err := os.Stat(filepath.Join(cache, "locks/repository")); !os.IsNotExist(err) {
			t.Fatalf("%s: the lock remains: %v", name, err)
		}
		if mirrors, err := os.ReadDir(filepath.Join(cache, "mirrors")); err != nil || len(mirrors) != 0 {
			t.Fatalf("%s: mirrors %v, %v", name, mirrors, err)
		}

		command.Env["SLOW_CLONE"] = "0"
		output, err := core.NewCancellableProcessExecutor(new(atomic.Bool)).WithDeadline(5 * time.Second).Execute(&command)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := checked(output, &command); err != nil {
			t.Fatal(err)
		}
		if info, err := os.Stat(filepath.Join(snapshot, "HEAD")); err != nil || !info.Mode().IsRegular() {
			t.Fatalf("%s: snapshot HEAD: %v", name, err)
		}
		groupID, err := os.ReadFile(group)
		if err != nil {
			t.Fatal(err)
		}
		list := core.NewCommandSpec("ps", []string{"-A", "-o", "pgid="})
		processes, err := core.ProcessExecutor{}.Execute(&list)
		if err != nil {
			t.Fatal(err)
		}
		if processes.Status != 0 {
			t.Fatalf("%#v", processes)
		}
		for _, pgid := range strings.Split(string(processes.Stdout), "\n") {
			if strings.TrimSpace(pgid) == strings.TrimSpace(string(groupID)) {
				t.Fatalf("%s: process group %s survived", name, strings.TrimSpace(pgid))
			}
		}
		if _, err := os.Stat(filepath.Join(cache, "locks/repository")); !os.IsNotExist(err) {
			t.Fatalf("%s: the lock remains: %v", name, err)
		}
		if mirrors, err := os.ReadDir(filepath.Join(cache, "mirrors")); err != nil || len(mirrors) != 1 {
			t.Fatalf("%s: mirrors %v, %v", name, mirrors, err)
		}
	}
}

// The clone cache runs Git on the controller or on a container target's SSH
// host with the SSH command the controller decided, so the operator's
// `GIT_SSH_COMMAND` governs it as it does every other Git command.
// Hard-won: #1466: the clone cache forced accept-new over the operator's GIT_SSH_COMMAND
func TestTheCloneCacheReachesSshRemotesWithTheControllersSshCommand(t *testing.T) {
	temporary := t.TempDir()
	bin := filepath.Join(temporary, "bin")
	mkdirAll(t, bin)
	log := filepath.Join(temporary, "ssh-arguments")
	writeExecutable(t, filepath.Join(bin, "ssh"), "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$SSH_TEST_LOG\"\nexit 255\n")
	for _, check := range []struct{ sshCommand, chosen string }{
		{core.NonInteractiveGitSSHCommand, "StrictHostKeyChecking=accept-new"},
		{"ssh -o StrictHostKeyChecking=yes", "StrictHostKeyChecking=yes"},
	} {
		os.Remove(log)
		command := CacheHost{}.gitShellCommand(prepareRepositoryScript, []string{
			filepath.Join(temporary, "cache"),
			"repository",
			"ssh://git.example.invalid/repository.git",
			filepath.Join(temporary, "cache/sessions/one/repository.git"),
			"0",
			check.sshCommand,
			"ssh-fixture-source",
			"0",
			"",
			"0",
			"",
			"podman",
		}, "prepare cached Git objects")
		command.Env = map[string]string{
			"PATH":         bin + ":" + os.Getenv("PATH"),
			"SSH_TEST_LOG": log,
		}
		result := mustRun(t, command)
		if result.Status == 0 {
			t.Fatal("the fake SSH refuses every connection")
		}
		arguments, err := os.ReadFile(log)
		if err != nil {
			t.Fatalf("%s: SSH never ran: %v", check.sshCommand, err)
		}
		options := strings.Split(strings.TrimRight(string(arguments), "\n"), "\n")
		if !slices.Contains(options, check.chosen) {
			t.Fatalf("%s: %s", check.sshCommand, arguments)
		}
		count := 0
		for _, option := range options {
			if strings.HasPrefix(option, "StrictHostKeyChecking=") {
				count++
			}
		}
		if count != 1 {
			t.Fatalf("%s: %s", check.sshCommand, arguments)
		}
	}
}

// Hard-won: #1388: packing one session's history blocked every clone of the same repository.
// Hard-won: 1bd051d40: a mkdir lock was acquired twice under uutils.
func TestConcurrentSnapshotsShareARefreshAndSurviveMirrorEviction(t *testing.T) {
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

	executable := func(name string) string {
		command := core.NewCommandSpec("sh", []string{"-c", "command -v " + name})
		result, err := checked(mustRun(t, command), &command)
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(result.Stdout))
	}
	realGit := executable("git")
	realMkdir := executable("mkdir")
	realSleep := executable("sleep")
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
   { [ "$1" = -C ] && [ "$3" = fetch ] && [ "$4" = --prune ]; }; then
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
	mkdirWrapper := `#!/bin/sh
set -eu
if [ "$#" -eq 1 ] && [ "$1" = "$CACHE_TEST_ROOT/cache/locks/repository" ] &&
   [ "${CACHE_TEST_WAITER:-0}" = 1 ] && [ -d "$1" ]; then
    # Simulate uutils treating a competing mkdir's EEXIST as success.
    : > "$CACHE_TEST_ROOT/waiter-started"
    exit 0
fi
exec "$CACHE_TEST_MKDIR" "$@"
`
	sleepWrapper := `#!/bin/sh
set -eu
if [ "${CACHE_TEST_WAITER:-0}" = 1 ] && [ "$1" = "0.2" ]; then
    : > "$CACHE_TEST_ROOT/waiter-started"
    count=0
    if [ -f "$CACHE_TEST_ROOT/waiter-polls" ]; then
        IFS= read -r count < "$CACHE_TEST_ROOT/waiter-polls"
    fi
    count=$((count + 1))
    printf '%s\n' "$count" > "$CACHE_TEST_ROOT/waiter-polls"
    # Thirty 0.2s polls represent six seconds, past the old five-second cap.
    if [ "$count" -ge 30 ]; then
        : > "$CACHE_TEST_ROOT/waiter-past-old-cap"
    fi
    exit 0
fi
exec "$CACHE_TEST_SLEEP" "$@"
`
	for _, wrapper := range []struct{ name, script string }{
		{"git", gitWrapper},
		{"mkdir", mkdirWrapper},
		{"sleep", sleepWrapper},
	} {
		writeExecutable(t, filepath.Join(wrappers, wrapper.name), wrapper.script)
	}
	environment := map[string]string{
		"PATH":             wrappers + ":" + os.Getenv("PATH"),
		"CACHE_TEST_ROOT":  root,
		"CACHE_TEST_GIT":   realGit,
		"CACHE_TEST_MKDIR": realMkdir,
		"CACHE_TEST_SLEEP": realSleep,
	}
	cancelled := new(atomic.Bool)
	first := cancellableGitExecutor(environmentWith(environment, map[string]string{"CACHE_TEST_PAUSE_FETCH": "1"}), cancelled)
	second := cancellableGitExecutor(environmentWith(environment, map[string]string{"CACHE_TEST_WAITER": "1"}), cancelled)
	snapshotA := filepath.Join(cache, "sessions/first/repository.git")
	snapshotB := filepath.Join(cache, "sessions/second/repository.git")
	prepare := func(snapshot string, executor core.CommandExecutor) error {
		return prepareRepository(CacheHost{}, cache, "podman", "repository", source, snapshot, cutoff, nil, nil, executor)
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
	waitFor("waiter-past-old-cap")
	// The refresh remains gated after more than five seconds of waiter polls.
	select {
	case err := <-bDone:
		t.Fatalf("the waiter finished before the refresh was released: %v", err)
	default:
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
	if err := collectGarbageWithLimit(CacheHost{}, cache, "podman", &[]string{"first", "second"}, 0, core.ProcessExecutor{}); err != nil {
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
	if err := prepareRepository(CacheHost{}, cache, "podman", "repository", source, warm, cutoff, nil, nil, core.ProcessExecutor{}); err != nil {
		t.Fatal(err)
	}

	digest := sha256.New()
	digest.Write([]byte("repository"))
	for _, commit := range cutoff.Commits() {
		digest.Write([]byte{0})
		digest.Write([]byte(commit))
	}
	cutoffKey := core.LowerHex(digest.Sum(nil))
	lock := filepath.Join(cache, "locks", "cutoff-"+cutoffKey)
	counter := filepath.Join(root, "sleep-count")
	pid := os.Getpid()
	ps := core.NewCommandSpec("ps", []string{"-o", "lstart=", "-p", strconv.Itoa(pid)})
	psOutput, err := checked(mustRun(t, ps), &ps)
	if err != nil {
		t.Fatal(err)
	}
	lstart := strings.TrimRight(string(psOutput.Stdout), "\n")

	// Keep the production default explicit; exercise the same script with a
	// smaller threshold so both live and stale paths cross it quickly.
	if strings.Count(prepareRepositoryScript, `"$stale_attempts" -ge 1500`) != 1 {
		t.Fatal("production stale cap changed")
	}
	testScript := strings.Replace(prepareRepositoryScript, `"$stale_attempts" -ge 1500`, `"$stale_attempts" -ge 5`, 1)
	prepare := func(snapshot string, executor core.CommandExecutor) error {
		return prepareRepositoryWithScript(CacheHost{}, cache, "podman", "repository", source, snapshot, cutoff, nil, nil, executor, testScript)
	}
	// Hold the lock through cap+5 live-owner polls.
	if err := os.WriteFile(lock, []byte(fmt.Sprintf("%d\n%s\n", pid, lstart)), 0o666); err != nil {
		t.Fatal(err)
	}
	core.InstallFakeCommand(wrappers, "ps", "#!/bin/sh\nprintf '%s\\n' \"$CACHE_TEST_LSTART\"\n")
	core.InstallFakeCommand(wrappers, "sleep", `#!/bin/sh
set -eu
count=0
if [ -f "$CACHE_TEST_COUNTER" ]; then
    IFS= read -r count < "$CACHE_TEST_COUNTER" || count=0
fi
count=$((count + 1))
printf '%s\n' "$count" > "$CACHE_TEST_COUNTER"
if [ -n "${CACHE_TEST_RELEASE_AT:-}" ] && [ "$count" -ge "$CACHE_TEST_RELEASE_AT" ]; then
    rm -f -- "$CACHE_TEST_LOCK"
fi
`)
	baseEnvironment := map[string]string{
		"PATH":               wrappers + ":" + os.Getenv("PATH"),
		"CACHE_TEST_COUNTER": counter,
		"CACHE_TEST_LOCK":    lock,
		"CACHE_TEST_LSTART":  lstart,
	}
	liveEnvironment := environmentWith(baseEnvironment, map[string]string{"CACHE_TEST_RELEASE_AT": "10"})
	waiter := filepath.Join(cache, "sessions/waiter/repository.git")
	if err := prepare(waiter, gitExecutor(liveEnvironment)); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(filepath.Join(waiter, "HEAD")); err != nil || !info.Mode().IsRegular() {
		t.Fatalf("the waiter snapshot has no HEAD: %v", err)
	}
	polls, err := strconv.ParseUint(strings.TrimSpace(readText(t, counter)), 10, 32)
	if err != nil {
		t.Fatal(err)
	}
	if polls < 10 {
		t.Fatalf("expected at least 10 polls, got %d", polls)
	}

	// A live PID with a mismatched start time (simulating PID reuse) still
	// hits the stale-lock timeout instead of hanging forever.
	if err := os.Remove(counter); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lock, []byte(fmt.Sprintf("%d\nThu Jan  1 00:00:00 1970\n", pid)), 0o666); err != nil {
		t.Fatal(err)
	}
	reused := filepath.Join(cache, "sessions/reused/repository.git")
	err = prepare(reused, gitExecutor(baseEnvironment))
	if err == nil || !strings.Contains(err.Error(), "status 75") {
		t.Fatalf("error = %v", err)
	}
	if got := strings.TrimSpace(readText(t, counter)); got != "4" {
		t.Fatalf("stale lock: got %s sleeps before cap 5", got)
	}

	// An unrecorded/empty stale lock still times out with status 75.
	if err := os.Remove(counter); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lock, nil, 0o666); err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(cache, "sessions/stale/repository.git")
	err = prepare(stale, gitExecutor(baseEnvironment))
	if err == nil || !strings.Contains(err.Error(), "status 75") {
		t.Fatalf("error = %v", err)
	}
	if got := strings.TrimSpace(readText(t, counter)); got != "4" {
		t.Fatalf("stale lock: got %s sleeps before cap 5", got)
	}
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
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
