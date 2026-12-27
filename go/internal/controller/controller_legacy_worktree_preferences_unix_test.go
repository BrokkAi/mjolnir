//go:build unix

package controller

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// argvRecordingExecutor runs commands on this machine and keeps each one it ran.
type argvRecordingExecutor struct {
	core.ProcessExecutor
	commands []core.CommandSpec
}

func (r *argvRecordingExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	r.commands = append(r.commands, command.Clone())
	return r.ProcessExecutor.Execute(command)
}

// A legacy worktree shared its project checkout's configuration, so the clone
// that resumes it reaches origin under the checkout's local preferences and
// keeps them (#3279): here a url.*.insteadOf rule that turns the recorded
// path-shaped alias into an SSH URL, and a core.sshCommand that alone can
// reach that host. Objects still come from origin, as before, whatever the
// checkout's object store is like, and the checkout lends a base commit and
// its descendants that origin lacks. Without a checkout Git can read, the
// clone comes from origin without preferences. Unix only: the SSH command is
// a shell script.
func TestLegacyWorktreeResumeReachesOriginUnderTheCheckoutPreferences(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("LC_ALL", "C")
	// An inherited SSH command would override the checkout's.
	t.Setenv("GIT_SSH_COMMAND", "")
	requireNoError(t, os.Unsetenv("GIT_SSH_COMMAND"))
	temp := t.TempDir()
	origin := filepath.Join(temp, "origin.git")
	alias := filepath.Join(temp, "alias", "project.git")
	rewritten := "ssh://example.invalid" + origin
	source := filepath.Join(temp, "source")
	// The only way to the SSH host: run the requested Git command here.
	ssh := filepath.Join(temp, "fake-ssh")
	requireNoError(t, os.WriteFile(ssh, []byte("#!/bin/sh\n[ \"$1\" = -G ] && exit 1\nfor a; do last=$a; done\nexec sh -c \"$last\"\n"), 0o755))
	store.TestGit(temp, []string{"init", "--bare", "-b", "main", origin})
	store.TestGit(origin, []string{"config", "uploadpack.allowFilter", "true"})
	settings := [][]string{
		{"user.name", "Test"},
		{"user.email", "test@example.com"},
		{"url." + rewritten + ".insteadOf", alias},
		{"url.https://user:SECRET@unused.invalid/.insteadOf", "https://unused.example/"},
		{"core.sshCommand", ssh},
		{"credential.helper", "store --file=" + filepath.Join(temp, "credentials")},
	}
	configure := func(checkout string) {
		for _, setting := range settings {
			store.TestGit(checkout, []string{"config", setting[0], setting[1]})
		}
	}
	store.TestGit(temp, []string{"init", "-b", "main", source})
	configure(source)
	store.TestGit(source, []string{"remote", "add", "origin", alias})
	store.TestGit(source, []string{"commit", "--allow-empty", "-m", "initial"})
	requireNoError(t, os.WriteFile(filepath.Join(source, "file.txt"), []byte("base\n"), 0o666))
	store.TestGit(source, []string{"add", "file.txt"})
	store.TestGit(source, []string{"commit", "-m", "base"})
	base := store.TestGit(source, []string{"rev-parse", "HEAD"})
	store.TestGit(source, []string{"push", "-u", "origin", "HEAD:main"})

	// session is a legacy worktree of source at start, with one commit of
	// session work, and its archive's snapshot, based on start.
	session := func(name string, start string) (core.ManagedWorktree, string, checkpoint.RepositorySnapshot) {
		branch := "mj/" + name
		worktree := filepath.Join(source, ".mj/worktrees", name)
		store.TestGit(source, []string{"worktree", "add", "-b", branch, worktree, start})
		requireNoError(t, os.WriteFile(filepath.Join(worktree, "session.txt"), []byte(name+"\n"), 0o666))
		store.TestGit(worktree, []string{"add", "session.txt"})
		store.TestGit(worktree, []string{"commit", "-m", "session work"})
		head := store.TestGit(worktree, []string{"rev-parse", "HEAD"})
		snapshot, err := checkpoint.CollectGitSnapshot(checkpoint.SystemGit{}, worktree, &checkpoint.GitCollectionSpec{
			ID:                  "repo",
			RelativeDestination: "repo",
			History:             checkpoint.GitHistoryModeDeltaFrom(start),
			OriginOverride:      &alias,
		})
		requireNoError(t, err)
		snapshot.Metadata.BaseCommit = start
		return core.ManagedWorktree{
			SourceRepository:       source,
			WorktreeRoot:           worktree,
			Branch:                 branch,
			BaseCommit:             &start,
			SourceProjectDirectory: source,
			Kind:                   core.ManagedCheckoutKindWorktree,
			Target:                 core.ManagedWorktreeTargetLocal{},
		}, head, snapshot
	}
	legacy, sessionHead, snapshot := session("legacy-sess", base)
	// resume restores an archive of snapshot that records origin as recorded
	// into a fresh clone whose checkout is the given one, and which then
	// records origin as want.
	resume := func(t *testing.T, name string, worktree core.ManagedWorktree, checkout string, recorded string, want string, snapshot checkpoint.RepositorySnapshot) (string, *argvRecordingExecutor) {
		t.Helper()
		snapshot.Metadata.Origin = recorded
		path := filepath.Join(temp, name+".hel.zip")
		input := worktreeTestsArchiveInput(
			core.SessionManifest{
				ID:              "legacy-sess",
				Title:           "Legacy",
				HarnessKind:     core.HarnessKindClaude,
				ProfileID:       "default",
				NativeSessionID: "native-1",
				CreatedAt:       "2026-11-21T00:00:00Z",
				CheckpointedAt:  "2026-11-21T00:00:00Z",
				HelVersion:      core.PackageVersion,
			},
			"repo",
			worktreeTestsCanonicalIdle(0, core.EventFrontierGenesisDigest, nil),
			[]checkpoint.RepositorySnapshot{snapshot},
		)
		_, err := checkpoint.WriteArchiveAtomic(path, &input)
		requireNoError(t, err)
		verified, err := checkpoint.ReadArchiveVerified(path)
		requireNoError(t, err)
		clone := upgradeLegacyWorktreeToClone(&worktree, "legacy-"+name)
		clone.SourceRepository = checkout
		clone.WorktreeRoot = filepath.Join(temp, "elsewhere", ".mj/clones", name)
		executor := &argvRecordingExecutor{}
		_, err = restoreLegacyWorktreeAsManagedClone(executor, &clone, path, &verified.Manifest, nil)
		requireNoError(t, err)
		if got := store.TestGit(clone.WorktreeRoot, []string{"branch", "--show-current"}); got != worktree.Branch {
			t.Fatalf("branch = %q, want %q", got, worktree.Branch)
		}
		if got := store.TestGit(clone.WorktreeRoot, []string{"config", "--get", "remote.origin.url"}); got != want {
			t.Fatalf("origin = %q, want %q", got, want)
		}
		// Origin's whole history, with every object.
		if got := store.TestGit(clone.WorktreeRoot, []string{"rev-parse", "--is-shallow-repository"}); got != "false" {
			t.Fatalf("shallow = %s, want false", got)
		}
		store.TestGit(clone.WorktreeRoot, []string{"fsck", "--no-progress", "--no-dangling"})
		if got := store.TestGit(clone.WorktreeRoot, []string{"rev-list", "--count", base}); got != "2" {
			t.Fatalf("commits reaching the base = %s, want 2", got)
		}
		return clone.WorktreeRoot, executor
	}

	shallow := filepath.Join(temp, "shallow")
	store.TestGit(temp, []string{"clone", "--depth", "1", "file://" + origin, shallow})
	partial := filepath.Join(temp, "partial")
	store.TestGit(temp, []string{"clone", "--filter=blob:none", "--no-checkout", "file://" + origin, partial})
	alternate := filepath.Join(temp, "alternate")
	store.TestGit(temp, []string{"clone", "--shared", origin, alternate})
	for _, checkout := range []string{shallow, partial, alternate} {
		configure(checkout)
		store.TestGit(checkout, []string{"remote", "set-url", "origin", alias})
	}
	// `git remote get-url` records the URL the rule makes, and the clone
	// keeps the checkout's spelling, which its rules rewrite to it; an older
	// build recorded the alias, which git clone alone would take for a path.
	for name, reach := range map[string]struct {
		checkout string
		recorded string
	}{
		"alias":               {source, alias},
		"rewritten":           {source, rewritten},
		"shallow checkout":    {shallow, alias},
		"partial checkout":    {partial, alias},
		"alternated checkout": {alternate, alias},
	} {
		t.Run(name, func(t *testing.T) {
			id := strings.ReplaceAll(name, " ", "-")
			clone, executor := resume(t, id, legacy, reach.checkout, reach.recorded, alias, snapshot)
			if got := store.TestGit(clone, []string{"rev-parse", "HEAD"}); got != sessionHead {
				t.Fatalf("HEAD = %q, want %q", got, sessionHead)
			}
			for _, key := range []string{"user.email", "url." + rewritten + ".insteadof", "core.sshcommand", "credential.helper"} {
				if got, want := store.TestGit(clone, []string{"config", "--local", "--get", key}), store.TestGit(reach.checkout, []string{"config", "--local", "--get", key}); got != want {
					t.Errorf("%s = %q, want the checkout's %q", key, got, want)
				}
			}
			for _, command := range executor.commands {
				if line := strings.Join(command.Args, " "); strings.Contains(line, "SECRET") || (reach.recorded == alias && strings.Contains(line, rewritten)) {
					t.Errorf("%s ran with a rule on its command line: %s", command.Purpose, line)
				}
			}
			// Later fetches reach origin under the same preferences.
			store.TestGit(source, []string{"commit", "--allow-empty", "-m", "later " + name})
			later := store.TestGit(source, []string{"rev-parse", "HEAD"})
			store.TestGit(source, []string{"push", "origin", "HEAD:main"})
			store.TestGit(clone, []string{"fetch", "origin"})
			if got := store.TestGit(clone, []string{"rev-parse", "refs/remotes/origin/main"}); got != later {
				t.Fatalf("origin/main = %q, want %q", got, later)
			}
		})
	}

	// An origin recorded as the checkout's rules rewrote it, which a second
	// rule rewrites again, comes from the checkout's own spelling, rewritten
	// once as its fetches are, and the clone keeps that spelling.
	t.Run("chained rules", func(t *testing.T) {
		chained := filepath.Join(temp, "chained")
		store.TestGit(temp, []string{"init", "-b", "main", chained})
		primary := "ssh://primary.invalid" + temp + "/"
		for _, setting := range [][]string{
			{"url." + primary + ".insteadOf", "work:"},
			{"url.ssh://mirror.invalid" + temp + "/mirror/.insteadOf", primary},
			{"core.sshCommand", ssh},
		} {
			store.TestGit(chained, []string{"config", setting[0], setting[1]})
		}
		store.TestGit(chained, []string{"remote", "add", "origin", "work:origin.git"})
		recorded := store.TestGit(chained, []string{"remote", "get-url", "origin"})
		if recorded != primary+"origin.git" {
			t.Fatalf("recorded origin = %q, want %q", recorded, primary+"origin.git")
		}
		clone, _ := resume(t, "chained-rules", legacy, chained, recorded, "work:origin.git", snapshot)
		store.TestGit(source, []string{"commit", "--allow-empty", "-m", "later chained"})
		later := store.TestGit(source, []string{"rev-parse", "HEAD"})
		store.TestGit(source, []string{"push", "origin", "HEAD:main"})
		store.TestGit(clone, []string{"fetch", "origin"})
		if got := store.TestGit(clone, []string{"rev-parse", "refs/remotes/origin/main"}); got != later {
			t.Fatalf("origin/main = %q, want %q", got, later)
		}
	})

	// Keep credentials in the configured spelling and off the command line.
	t.Run("chained rules from a configured origin with credentials", func(t *testing.T) {
		secret := filepath.Join(temp, "secret")
		store.TestGit(temp, []string{"init", "-b", "main", secret})
		store.TestGit(secret, []string{"config", "url.ssh://example.invalid" + temp + "/.insteadOf", "ssh://git:SECRET@alias.invalid" + temp + "/"})
		store.TestGit(secret, []string{"config", "url.ssh://mirror.invalid" + temp + "/mirror/.insteadOf", "ssh://example.invalid" + temp + "/"})
		store.TestGit(secret, []string{"config", "core.sshCommand", ssh})
		store.TestGit(secret, []string{"remote", "add", "origin", "ssh://git:SECRET@alias.invalid" + temp + "/origin.git"})
		recorded := core.RedactOriginCredentials(store.TestGit(secret, []string{"remote", "get-url", "origin"}))
		if recorded != "ssh://example.invalid"+origin {
			t.Fatalf("recorded origin = %q, want %q", recorded, "ssh://example.invalid"+origin)
		}
		clone, executor := resume(t, "chained-rules-with-credentials", legacy, secret, recorded, "ssh://git:SECRET@alias.invalid"+origin, snapshot)
		info, err := os.Stat(filepath.Join(clone, ".git", "config"))
		requireNoError(t, err)
		if mode := info.Mode().Perm(); mode&0o077 != 0 {
			t.Fatalf("clone config mode = %v, want private to its owner", mode)
		}
		store.TestGit(source, []string{"commit", "--allow-empty", "-m", "later chained"})
		later := store.TestGit(source, []string{"rev-parse", "HEAD"})
		store.TestGit(source, []string{"push", "origin", "HEAD:main"})
		store.TestGit(clone, []string{"fetch", "origin"})
		if got := store.TestGit(clone, []string{"rev-parse", "refs/remotes/origin/main"}); got != later {
			t.Fatalf("origin/main = %q, want %q", got, later)
		}
		for _, command := range executor.commands {
			if line := strings.Join(command.Args, " "); strings.Contains(line, "SECRET") {
				t.Errorf("%s ran with a credential on its command line: %s", command.Purpose, line)
			}
		}
	})

	// A valueless boolean, which Git reads as true, reaches the clone
	// command as true, since its environment cannot leave a value out, and
	// the clone keeps it valueless.
	t.Run("valueless credential preference", func(t *testing.T) {
		valueless := filepath.Join(temp, "valueless")
		store.TestGit(temp, []string{"init", "-b", "main", valueless})
		primary := "ssh://primary.invalid" + temp + "/"
		store.TestGit(valueless, []string{"config", "url." + primary + ".insteadOf", "work:"})
		store.TestGit(valueless, []string{"config", "core.sshCommand", ssh})
		store.TestGit(valueless, []string{"remote", "add", "origin", "work:origin.git"})
		config, err := os.OpenFile(filepath.Join(valueless, ".git", "config"), os.O_WRONLY|os.O_APPEND, 0)
		requireNoError(t, err)
		_, err = config.WriteString("[credential]\n\tuseHttpPath\n")
		requireNoError(t, errors.Join(err, config.Close()))
		recorded := store.TestGit(valueless, []string{"remote", "get-url", "origin"})
		clone, executor := resume(t, "valueless-credential-preference", legacy, valueless, recorded, "work:origin.git", snapshot)
		passed := false
		for _, command := range executor.commands {
			if command.Purpose != "clone origin for legacy worktree resume" {
				continue
			}
			count, _ := command.SensitiveEnv("GIT_CONFIG_COUNT")
			n, err := strconv.Atoi(count)
			requireNoError(t, err)
			for i := range n {
				key, _ := command.SensitiveEnv("GIT_CONFIG_KEY_" + strconv.Itoa(i))
				value, _ := command.SensitiveEnv("GIT_CONFIG_VALUE_" + strconv.Itoa(i))
				passed = passed || key == "credential.usehttppath" && value == "true"
			}
		}
		if !passed {
			t.Error("the clone command did not receive credential.usehttppath = true")
		}
		if list := store.TestGit(clone, []string{"config", "--local", "--null", "--list"}); !strings.Contains(list, "\x00credential.usehttppath\x00") {
			t.Errorf("clone config does not keep credential.usehttppath valueless: %q", list)
		}
	})

	// A base that origin lacks comes from the checkout's branches with its
	// descendants, here the start of the session's archive.
	t.Run("base only in the checkout", func(t *testing.T) {
		store.TestGit(source, []string{"branch", "local", base})
		local := filepath.Join(temp, "local")
		store.TestGit(source, []string{"worktree", "add", local, "local"})
		store.TestGit(local, []string{"commit", "--allow-empty", "-m", "local base"})
		localBase := store.TestGit(local, []string{"rev-parse", "HEAD"})
		store.TestGit(local, []string{"commit", "--allow-empty", "-m", "local start"})
		start := store.TestGit(local, []string{"rev-parse", "HEAD"})
		worktree, head, snapshot := session("legacy-local", start)
		snapshot.Metadata.BaseCommit = localBase
		clone, _ := resume(t, "base-only-in-the-checkout", worktree, source, alias, alias, snapshot)
		if got := store.TestGit(clone, []string{"rev-parse", "HEAD"}); got != head {
			t.Fatalf("HEAD = %q, want %q", got, head)
		}
		if got := store.TestGit(clone, []string{"for-each-ref", "refs/mj-legacy-source/"}); got != "" {
			t.Fatalf("temporary refs left: %q", got)
		}
	})

	// A checkout that is gone, that is now a plain directory inside a
	// repository, or that this Git cannot open gives no preferences.
	plain := filepath.Join(source, "plain")
	requireNoError(t, os.Mkdir(plain, 0o777))
	unopenable := filepath.Join(temp, "unopenable")
	store.TestGit(temp, []string{"clone", "--no-local", source, unopenable})
	store.TestGit(unopenable, []string{"config", "core.repositoryformatversion", "1"})
	store.TestGit(unopenable, []string{"config", "extensions.mjUnknown", "true"})
	for name, checkout := range map[string]string{
		"no checkout":         filepath.Join(temp, "moved"),
		"plain directory":     plain,
		"unopenable checkout": unopenable,
	} {
		t.Run(name, func(t *testing.T) {
			clone, _ := resume(t, strings.ReplaceAll(name, " ", "-"), legacy, checkout, origin, origin, snapshot)
			if got := store.TestGit(clone, []string{"rev-parse", "HEAD"}); got != sessionHead {
				t.Fatalf("HEAD = %q, want %q", got, sessionHead)
			}
			for _, entry := range strings.Split(store.TestGit(clone, []string{"config", "--local", "--list"}), "\n") {
				if cloneLocalPreference(strings.SplitN(entry, "=", 2)[0]) {
					t.Errorf("preference copied without a readable checkout: %q", entry)
				}
			}
		})
	}
}

// A managed clone takes its checkout's origin, push URLs and local
// preferences without any of them on a command line, where other users of the
// host could read the credentials they hold (#3332).
func TestManagedCloneConfigOffArgv(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	t.Setenv("LC_ALL", "C")
	source := t.TempDir()
	store.TestGit(source, []string{"init", "-b", "main"})
	store.TestGit(source, []string{"-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "--allow-empty", "-m", "initial"})
	base := store.TestGit(source, []string{"rev-parse", "HEAD"})
	const origin = "https://user:SECRET@example.invalid/repo.git"
	store.TestGit(source, []string{"remote", "add", "origin", origin})
	settings := [][2]string{
		{"remote.origin.pushurl", origin + "1"},
		{"remote.origin.pushurl", origin + "2"},
		{"url.https://u:SECRET@mirror.invalid/.insteadof", "mirror:"},
		{"credential.https://example.invalid.helper", "helper SECRET"},
	}
	for _, pair := range settings {
		store.TestGit(source, []string{"config", "--add", pair[0], pair[1]})
	}
	checkout := core.ManagedWorktree{Kind: core.ManagedCheckoutKindClone, SourceProjectDirectory: source, SourceRepository: source, WorktreeRoot: filepath.Join(source, ".mj/clones/private"), Branch: "main", Target: core.ManagedWorktreeTargetLocal{}, BaseCommit: &base}
	executor := &argvRecordingExecutor{}
	requireNoError(t, createManagedClone(executor, &checkout, nil))
	for _, command := range executor.commands {
		if line := strings.Join(command.Args, " "); strings.Contains(line, "SECRET") {
			t.Errorf("%s exposed credentials: %s", command.Purpose, line)
		}
	}
	config := store.TestGit(checkout.WorktreeRoot, []string{"config", "--local", "--null", "--list"})
	for _, pair := range append(settings, [2]string{"remote.origin.url", origin}, [2]string{"remote.origin.fetch", "+refs/heads/*:refs/remotes/origin/*"}) {
		if !strings.Contains(config, pair[0]+"\n"+pair[1]+"\x00") {
			t.Errorf("missing %q in %q", pair, config)
		}
	}
}
