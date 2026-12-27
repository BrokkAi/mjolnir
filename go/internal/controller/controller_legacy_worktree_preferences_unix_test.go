//go:build unix

package controller

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// A legacy worktree shared its project checkout's configuration, so the clone
// that resumes it reaches origin under the checkout's local preferences
// (#3279): here a url.*.insteadOf rule that turns the recorded alias, spelled
// as a relative path, into an SSH URL, and a core.sshCommand that alone can
// reach that host. The clone keeps a relative remote of the checkout's
// pointing where it points there. Without a checkout that git clone can read
// and that holds the base commit, the clone comes from the recorded origin.
// Unix only: the SSH command is a shell script.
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
	alias := "myalias/project.git"
	source := filepath.Join(temp, "source")
	// The only way to the SSH host: run the requested Git command here.
	ssh := filepath.Join(temp, "fake-ssh")
	requireNoError(t, os.WriteFile(ssh, []byte("#!/bin/sh\n[ \"$1\" = -G ] && exit 1\nfor a; do last=$a; done\nexec sh -c \"$last\"\n"), 0o755))
	store.TestGit(temp, []string{"init", "--bare", "-b", "main", origin})
	store.TestGit(temp, []string{"init", "-b", "main", source})
	for _, setting := range [][]string{
		{"user.name", "Test"},
		{"user.email", "test@example.com"},
		{"url.ssh://example.invalid" + origin + ".insteadOf", alias},
		{"core.sshCommand", ssh},
		{"credential.helper", "store --file=" + filepath.Join(temp, "credentials")},
	} {
		store.TestGit(source, []string{"config", setting[0], setting[1]})
	}
	store.TestGit(source, []string{"remote", "add", "origin", alias})
	requireNoError(t, os.WriteFile(filepath.Join(source, "file.txt"), []byte("base\n"), 0o666))
	store.TestGit(source, []string{"add", "file.txt"})
	store.TestGit(source, []string{"commit", "-m", "initial"})
	base := store.TestGit(source, []string{"rev-parse", "HEAD"})
	store.TestGit(source, []string{"push", "-u", "origin", "HEAD:main"})

	legacyWT := filepath.Join(source, ".mj/worktrees/legacy-sess")
	store.TestGit(source, []string{"worktree", "add", "-b", "mj/legacy-sess", legacyWT, base})
	requireNoError(t, os.WriteFile(filepath.Join(legacyWT, "session.txt"), []byte("session\n"), 0o666))
	store.TestGit(legacyWT, []string{"add", "session.txt"})
	store.TestGit(legacyWT, []string{"commit", "-m", "session work"})
	sessionHead := store.TestGit(legacyWT, []string{"rev-parse", "HEAD"})
	snapshot, err := checkpoint.CollectGitSnapshot(checkpoint.SystemGit{}, legacyWT, &checkpoint.GitCollectionSpec{
		ID:                  "repo",
		RelativeDestination: "repo",
		History:             checkpoint.GitHistoryModeDeltaFrom(base),
		OriginOverride:      &alias,
	})
	requireNoError(t, err)
	snapshot.Metadata.BaseCommit = base
	archive := func(name string, origin string) (string, *core.ArchiveManifest) {
		snapshot := snapshot
		snapshot.Metadata.Origin = origin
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
		return path, &verified.Manifest
	}
	legacy := core.ManagedWorktree{
		SourceRepository:       source,
		WorktreeRoot:           legacyWT,
		Branch:                 "mj/legacy-sess",
		BaseCommit:             &base,
		SourceProjectDirectory: source,
		Kind:                   core.ManagedCheckoutKindWorktree,
		Target:                 core.ManagedWorktreeTargetLocal{},
	}
	restored := func(t *testing.T, clone string) {
		t.Helper()
		if got := store.TestGit(clone, []string{"rev-parse", "HEAD"}); got != sessionHead {
			t.Fatalf("HEAD = %q, want %q", got, sessionHead)
		}
		if got := store.TestGit(clone, []string{"branch", "--show-current"}); got != "mj/legacy-sess" {
			t.Fatalf("branch = %q, want mj/legacy-sess", got)
		}
	}

	// `git remote get-url` records the URL the rule makes; an older build
	// recorded the alias.
	for name, recorded := range map[string]string{"alias": alias, "rewritten": "ssh://example.invalid" + origin} {
		t.Run(name, func(t *testing.T) {
			path, manifest := archive(name, recorded)
			clone := upgradeLegacyWorktreeToClone(&legacy, "legacy-"+name)
			_, err := restoreLegacyWorktreeAsManagedClone(core.ProcessExecutor{}, &clone, path, manifest, nil)
			requireNoError(t, err)
			restored(t, clone.WorktreeRoot)
			for _, key := range []string{"user.email", "url.ssh://example.invalid" + origin + ".insteadof", "core.sshcommand", "credential.helper"} {
				if got, want := store.TestGit(clone.WorktreeRoot, []string{"config", "--local", "--get", key}), store.TestGit(source, []string{"config", "--local", "--get", key}); got != want {
					t.Errorf("%s = %q, want the checkout's %q", key, got, want)
				}
			}
			if got := store.TestGit(clone.WorktreeRoot, []string{"config", "--get", "remote.origin.url"}); got != alias {
				t.Fatalf("origin = %q, want %q", got, alias)
			}
			// Later fetches reach origin under the same preferences.
			store.TestGit(source, []string{"commit", "--allow-empty", "-m", "later"})
			later := store.TestGit(source, []string{"rev-parse", "HEAD"})
			store.TestGit(source, []string{"push", "origin", "HEAD:main"})
			store.TestGit(clone.WorktreeRoot, []string{"fetch", "origin"})
			if got := store.TestGit(clone.WorktreeRoot, []string{"rev-parse", "refs/remotes/origin/main"}); got != later {
				t.Fatalf("origin/main = %q, want %q", got, later)
			}
		})
	}

	// A checkout that is gone, that no longer holds the base commit, or that
	// is now a plain directory inside a repository holding it leaves the clone
	// to the recorded origin.
	other := filepath.Join(temp, "other")
	store.TestGit(temp, []string{"init", "-b", "main", other})
	store.TestGit(other, []string{"-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "unrelated"})
	plain := filepath.Join(source, "plain")
	requireNoError(t, os.Mkdir(plain, 0o777))
	for name, checkout := range map[string]string{"no checkout": filepath.Join(temp, "moved"), "checkout without base": other, "plain directory": plain} {
		t.Run(name, func(t *testing.T) {
			path, manifest := archive(filepath.Base(checkout), origin)
			clone := upgradeLegacyWorktreeToClone(&legacy, "legacy-"+filepath.Base(checkout))
			clone.SourceRepository = checkout
			clone.WorktreeRoot = filepath.Join(temp, "elsewhere", ".mj/clones", filepath.Base(checkout))
			_, err := restoreLegacyWorktreeAsManagedClone(core.ProcessExecutor{}, &clone, path, manifest, nil)
			requireNoError(t, err)
			restored(t, clone.WorktreeRoot)
			if got := store.TestGit(clone.WorktreeRoot, []string{"config", "--get", "remote.origin.url"}); got != origin {
				t.Fatalf("origin = %q, want %q", got, origin)
			}
		})
	}

	t.Run("relative remotes", func(t *testing.T) {
		relative := filepath.Join(temp, "relative")
		checkout := filepath.Join(relative, "checkout")
		store.TestGit(temp, []string{"clone", "--bare", origin, filepath.Join(relative, "origin.git")})
		store.TestGit(temp, []string{"init", "--bare", filepath.Join(relative, "push.git")})
		// Other subtests move origin's main on; this copy names its own.
		relativeMain := store.TestGit(filepath.Join(relative, "origin.git"), []string{"-c", "user.name=Test", "-c", "user.email=test@example.com", "commit-tree", "-m", "relative", base + "^{tree}"})
		store.TestGit(filepath.Join(relative, "origin.git"), []string{"update-ref", "refs/heads/main", relativeMain})
		store.TestGit(temp, []string{"clone", "--no-local", source, checkout})
		store.TestGit(checkout, []string{"remote", "set-url", "origin", "../origin.git"})
		store.TestGit(checkout, []string{"config", "remote.origin.pushurl", "../push.git"})
		store.TestGit(checkout, []string{"fetch", "origin"})
		path, manifest := archive("relative", origin)
		resumed := upgradeLegacyWorktreeToClone(&legacy, "legacy-relative")
		resumed.SourceRepository = checkout
		resumed.WorktreeRoot = filepath.Join(checkout, ".mj/clones/legacy-relative")
		_, err := restoreLegacyWorktreeAsManagedClone(core.ProcessExecutor{}, &resumed, path, manifest, nil)
		requireNoError(t, err)
		restored(t, resumed.WorktreeRoot)
		fresh := core.ManagedWorktree{
			Kind:                   core.ManagedCheckoutKindClone,
			SourceProjectDirectory: checkout,
			SourceRepository:       checkout,
			WorktreeRoot:           filepath.Join(checkout, ".mj/clones/fresh"),
			Branch:                 "fresh",
			Target:                 core.ManagedWorktreeTargetLocal{},
			BaseCommit:             &base,
		}
		requireNoError(t, createManagedClone(core.ProcessExecutor{}, &fresh))
		for _, clone := range []string{resumed.WorktreeRoot, fresh.WorktreeRoot} {
			store.TestGit(clone, []string{"fetch", "origin"})
			if got := store.TestGit(clone, []string{"rev-parse", "refs/remotes/origin/main"}); got != relativeMain {
				t.Fatalf("origin/main in %s = %q, want %q", clone, got, relativeMain)
			}
			name := filepath.Base(clone)
			store.TestGit(clone, []string{"push", "origin", "HEAD:refs/heads/" + name})
			if got, want := store.TestGit(filepath.Join(relative, "push.git"), []string{"rev-parse", "refs/heads/" + name}), store.TestGit(clone, []string{"rev-parse", "HEAD"}); got != want {
				t.Fatalf("pushed %s = %q, want %q", name, got, want)
			}
		}
	})
}
