//go:build unix

package controller

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// A legacy worktree shared its project checkout's configuration, so the clone
// that resumes it reaches origin under the checkout's local preferences
// (#3279): here a url.*.insteadOf rule that turns the recorded path-shaped
// alias into an SSH URL, and a core.sshCommand that alone can reach that
// host. Without a checkout that git clone can read, that is not a partial
// clone and that holds the base commit, the clone comes from the recorded
// origin. Unix only: the SSH
// command is a shell script.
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
	// A session delta names no base; its bundle needs origin's history.
	sessionDelta, err := checkpoint.CollectGitSnapshot(checkpoint.SystemGit{}, legacyWT, &checkpoint.GitCollectionSpec{
		ID:                  "repo",
		RelativeDestination: "repo",
		History:             checkpoint.GitHistoryModeSessionDelta{},
		OriginOverride:      &alias,
	})
	requireNoError(t, err)
	if sessionDelta.Metadata.BaseCommit != "" {
		t.Fatalf("session delta base = %q, want none", sessionDelta.Metadata.BaseCommit)
	}
	archive := func(name string, origin string, snapshot checkpoint.RepositorySnapshot) (string, *core.ArchiveManifest) {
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
	for name, seed := range map[string]struct {
		recorded string
		snapshot checkpoint.RepositorySnapshot
	}{
		"alias":         {alias, snapshot},
		"rewritten":     {"ssh://example.invalid" + origin, snapshot},
		"session delta": {alias, sessionDelta},
	} {
		t.Run(name, func(t *testing.T) {
			path, manifest := archive(strings.ReplaceAll(name, " ", "-"), seed.recorded, seed.snapshot)
			clone := upgradeLegacyWorktreeToClone(&legacy, "legacy-"+strings.ReplaceAll(name, " ", "-"))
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

	// A checkout that is gone, that lacks a commit the archive needs, that is
	// now a plain directory inside a repository holding them, or that this
	// Git cannot open leaves the clone to the recorded origin.
	other := filepath.Join(temp, "other")
	store.TestGit(temp, []string{"init", "-b", "main", other})
	store.TestGit(other, []string{"-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "unrelated"})
	// A base only the checkout holds still comes from it.
	baseOnlyThere := snapshot
	baseOnlyThere.Metadata.BaseCommit = store.TestGit(other, []string{"rev-parse", "HEAD"})
	plain := filepath.Join(source, "plain")
	requireNoError(t, os.Mkdir(plain, 0o777))
	unopenable := filepath.Join(temp, "unopenable")
	store.TestGit(temp, []string{"clone", "--no-local", source, unopenable})
	store.TestGit(unopenable, []string{"config", "core.repositoryformatversion", "1"})
	store.TestGit(unopenable, []string{"config", "extensions.mjUnknown", "true"})
	for name, fallback := range map[string]struct {
		checkout string
		snapshot checkpoint.RepositorySnapshot
	}{
		"no checkout":                   {filepath.Join(temp, "moved"), snapshot},
		"checkout without base":         {other, snapshot},
		"session delta without history": {other, sessionDelta},
		"base only in the checkout":     {other, baseOnlyThere},
		"plain directory":               {plain, snapshot},
		"unopenable checkout":           {unopenable, snapshot},
	} {
		t.Run(name, func(t *testing.T) {
			id := strings.ReplaceAll(name, " ", "-")
			path, manifest := archive(id, origin, fallback.snapshot)
			clone := upgradeLegacyWorktreeToClone(&legacy, "legacy-"+id)
			clone.SourceRepository = fallback.checkout
			clone.WorktreeRoot = filepath.Join(temp, "elsewhere", ".mj/clones", id)
			_, err := restoreLegacyWorktreeAsManagedClone(core.ProcessExecutor{}, &clone, path, manifest, nil)
			requireNoError(t, err)
			restored(t, clone.WorktreeRoot)
			if got := store.TestGit(clone.WorktreeRoot, []string{"config", "--get", "remote.origin.url"}); got != origin {
				t.Fatalf("origin = %q, want %q", got, origin)
			}
		})
	}

	// A required commit that the checkout holds only in an alternate object
	// store, with no ref of its own reaching it, still reaches the clone. The
	// recorded origin is gone, so only the checkout can supply it.
	t.Run("required commit only in an alternate", func(t *testing.T) {
		alternate := filepath.Join(temp, "alternate.git")
		shared := filepath.Join(temp, "shared")
		store.TestGit(temp, []string{"clone", "--bare", "--no-local", source, alternate})
		store.TestGit(temp, []string{"clone", "--shared", alternate, shared})
		store.TestGit(shared, []string{"checkout", "--orphan", "unrelated"})
		store.TestGit(shared, []string{"-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "unrelated"})
		store.TestGit(shared, []string{"branch", "-D", "main"})
		store.TestGit(shared, []string{"remote", "remove", "origin"})
		store.TestGit(shared, []string{"remote", "add", "origin", "file://" + origin})
		if got := store.TestGit(shared, []string{"for-each-ref", "--contains", base}); got != "" {
			t.Fatalf("refs reaching the base: %q, want none", got)
		}
		path, manifest := archive("alternate", filepath.Join(temp, "gone.git"), sessionDelta)
		clone := upgradeLegacyWorktreeToClone(&legacy, "legacy-alternate")
		clone.SourceRepository = shared
		clone.WorktreeRoot = filepath.Join(temp, "elsewhere", ".mj/clones/alternate")
		_, err := restoreLegacyWorktreeAsManagedClone(core.ProcessExecutor{}, &clone, path, manifest, nil)
		requireNoError(t, err)
		restored(t, clone.WorktreeRoot)
		if got := store.TestGit(clone.WorktreeRoot, []string{"config", "--get", "remote.origin.url"}); got != "file://"+origin {
			t.Fatalf("origin = %q, want the checkout's", got)
		}
	})

	// A partial clone holds the archive's commits but not every blob, and a
	// seed from it could not fetch them, so the clone comes from the recorded
	// origin. Asking it for a commit it lacks fetches nothing from its
	// promisor remote, which here records any connection.
	t.Run("partial clone checkout", func(t *testing.T) {
		partial := filepath.Join(temp, "partial")
		store.TestGit(origin, []string{"config", "uploadpack.allowFilter", "true"})
		store.TestGit(temp, []string{"clone", "--no-checkout", "--filter=blob:none", "file://" + origin, partial})
		contacted := filepath.Join(temp, "promisor-contacted")
		trap := filepath.Join(temp, "promisor-ssh")
		requireNoError(t, os.WriteFile(trap, []byte("#!/bin/sh\n: > \""+contacted+"\"\nexit 1\n"), 0o755))
		store.TestGit(partial, []string{"remote", "set-url", "origin", "ssh://promisor.invalid/project.git"})
		store.TestGit(partial, []string{"config", "core.sshCommand", trap})
		path, manifest := archive("partial", origin, snapshot)
		clone := upgradeLegacyWorktreeToClone(&legacy, "legacy-partial")
		clone.SourceRepository = partial
		clone.WorktreeRoot = filepath.Join(temp, "elsewhere", ".mj/clones/partial")
		holds, err := sourceHoldsCommits(core.ProcessExecutor{}, &clone, []string{sessionHead})
		requireNoError(t, err)
		if holds {
			t.Fatal("partial clone holds the session commit, want it missing")
		}
		_, err = restoreLegacyWorktreeAsManagedClone(core.ProcessExecutor{}, &clone, path, manifest, nil)
		requireNoError(t, err)
		if _, err := os.Stat(contacted); !os.IsNotExist(err) {
			t.Fatalf("promisor remote contacted: %v", err)
		}
		restored(t, clone.WorktreeRoot)
		if got := store.TestGit(clone.WorktreeRoot, []string{"config", "--get", "remote.origin.url"}); got != origin {
			t.Fatalf("origin = %q, want %q", got, origin)
		}
		store.TestGit(clone.WorktreeRoot, []string{"fsck", "--no-progress"})
		if got, err := os.ReadFile(filepath.Join(clone.WorktreeRoot, "file.txt")); err != nil || string(got) != "base\n" {
			t.Fatalf("file.txt = %q, %v; want the base content", got, err)
		}
	})
}
