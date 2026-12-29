//go:build unix

package controller

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// incompleteSourceOrigin is a bare origin with three commits on main that
// each change one file, so a partial clone lacks the older blobs, and a
// feature branch whose blob a partial clone of main also lacks, and the
// annotated tag published, the only name of a commit off main's first. It
// returns the origin's directory and its file:// URL: Git honors --filter and --depth only
// over a transport, not for a local path.
func incompleteSourceOrigin(t *testing.T) (string, string) {
	t.Helper()
	temp := t.TempDir()
	origin := filepath.Join(temp, "origin.git")
	store.TestGit(temp, []string{"init", "--bare", "--initial-branch=main", origin})
	store.TestGit(origin, []string{"config", "uploadpack.allowFilter", "true"})
	work := filepath.Join(temp, "work")
	store.TestGit(temp, []string{"init", "--initial-branch=main", work})
	commit := func(file, content, message string) {
		requireNoError(t, os.WriteFile(filepath.Join(work, file), []byte(content), 0o666))
		store.TestGit(work, []string{"add", file})
		store.TestGit(work, []string{"-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "-m", message})
	}
	for _, version := range []string{"one", "two", "three"} {
		commit("file.txt", version+"\n", version)
	}
	store.TestGit(work, []string{"switch", "-c", "feature"})
	commit("feature.txt", "feature\n", "feature")
	store.TestGit(work, []string{"push", origin, "main", "feature"})
	store.TestGit(work, []string{"switch", "-c", "published", "main~2"})
	commit("published.txt", "published\n", "published")
	store.TestGit(work, []string{"-c", "user.name=Test", "-c", "user.email=test@example.invalid", "tag", "-a", "-m", "published", "published"})
	store.TestGit(work, []string{"push", origin, "refs/tags/published"})
	return origin, "file://" + origin
}

// A managed clone seeded from a shallow or partial checkout is as complete as
// one cloned from origin (#3335): it takes the history and objects the
// checkout lacks from origin, so it is not shallow, Git finds every object it
// references, and the session's files are all checked out. The checkout lends
// the clone a commit origin lacks, origin has moved on since the checkout
// fetched, and the clone is made on this machine and over SSH, for a new
// session, a missing clone's resume and a snapshot's restore, including one
// after the checkout's origin moved or went away. Origin is a GitHub address, which the
// executor redirects to the fixture, so each origin fetch carries the
// session's GitHub token. A snapshot's restore also gets the objects it
// needs that the checkout lacks from origin. Unix only: the origin's file://
// URL and the stand-in SSH host's shell.
func TestManagedCloneFromAnIncompleteCheckoutTakesTheRestFromOrigin(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	t.Setenv("LC_ALL", "C")
	commit := func(directory, file, content string) string {
		requireNoError(t, os.WriteFile(filepath.Join(directory, file), []byte(content), 0o666))
		store.TestGit(directory, []string{"add", file})
		store.TestGit(directory, []string{"-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "-m", file})
		return store.TestGit(directory, []string{"rev-parse", "HEAD"})
	}
	const (
		freshBranch = iota
		freshHead
		snapshot
		// A snapshot whose prerequisites the checkout lacks: an annotated
		// tag on origin, and a commit origin holds but no longer names,
		// which the restore fetches from origin by its ID.
		snapshotPrerequisites
		// A snapshot restored after the checkout's origin moved somewhere
		// unreachable: the clone takes the snapshot's origin instead.
		snapshotOriginMoved
		// A snapshot restored after the checkout lost its origin, all but
		// a push URL: the clone takes the snapshot's origin alone.
		snapshotOriginRemoved
	)
	cases := []struct {
		name   string
		clone  []string
		linked bool
		local  bool
		ssh    bool
		mode   int
	}{
		{name: "partial", clone: []string{"--filter=blob:none"}},
		{name: "shallow", clone: []string{"--depth=1"}},
		{name: "partial and shallow", clone: []string{"--filter=blob:none", "--depth=2"}},
		{name: "linked worktree of a partial and shallow clone", clone: []string{"--filter=blob:none", "--depth=2"}, linked: true},
		{name: "partial with a local commit", clone: []string{"--filter=blob:none"}, local: true},
		{name: "shallow with a local commit", clone: []string{"--depth=1"}, local: true},
		{name: "partial and shallow over SSH", clone: []string{"--filter=blob:none", "--depth=2"}, local: true, ssh: true},
		{name: "partial and shallow on resume", clone: []string{"--filter=blob:none", "--depth=2"}, local: true, mode: freshHead},
		{name: "partial and shallow restoring a snapshot", clone: []string{"--filter=blob:none", "--depth=2"}, mode: snapshot},
		{name: "partial and shallow restoring a snapshot that needs objects the checkout lacks", clone: []string{"--filter=blob:none", "--depth=2"}, mode: snapshotPrerequisites},
		{name: "partial and shallow restoring a snapshot after the checkout's origin moved", clone: []string{"--filter=blob:none", "--depth=2"}, mode: snapshotOriginMoved},
		{name: "partial and shallow over SSH restoring a snapshot after the checkout's origin moved", clone: []string{"--filter=blob:none", "--depth=2"}, ssh: true, mode: snapshotOriginMoved},
		{name: "partial restoring a snapshot after the checkout lost its origin", clone: []string{"--filter=blob:none"}, mode: snapshotOriginRemoved},
		{name: "shallow restoring a snapshot after the checkout lost its origin", clone: []string{"--depth=2"}, mode: snapshotOriginRemoved},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			origin, originURL := incompleteSourceOrigin(t)
			temp := t.TempDir()
			var unnamed string
			if tc.mode == snapshotPrerequisites {
				// The restore asks origin for this commit by its ID.
				store.TestGit(origin, []string{"config", "uploadpack.allowAnySHA1InWant", "true"})
				dropped := filepath.Join(temp, "dropped")
				store.TestGit(temp, []string{"clone", "--", origin, dropped})
				unnamed = commit(dropped, "dropped.txt", "dropped\n")
				store.TestGit(dropped, []string{"push", "origin", "HEAD:refs/heads/dropped"})
				store.TestGit(dropped, []string{"push", "origin", ":refs/heads/dropped"})
			}
			source := filepath.Join(temp, "source")
			store.TestGit(temp, append(append([]string{"clone", "--no-single-branch"}, tc.clone...), "--", originURL, source))
			// Over SSH, the fixture's commands run unseen in the stand-in
			// host's shell, and the restore's own fetch from origin does
			// not go through the executor.
			const githubOrigin = "https://github.com/acme/widgets.git"
			github := !tc.ssh && tc.mode != snapshotPrerequisites
			var later string
			if tc.mode == snapshotPrerequisites {
				// A tag origin gains after the checkout's last fetch.
				store.TestGit(origin, []string{"-c", "user.name=Test", "-c", "user.email=test@example.invalid", "tag", "-a", "-m", "later", "later", "main"})
				later = store.TestGit(origin, []string{"rev-parse", "later"})
			}
			if github {
				store.TestGit(source, []string{"remote", "set-url", "origin", githubOrigin})
			}
			// A snapshot's restore keeps the push URL of an origin that did
			// not change.
			const pushURL = "https://example.invalid/push.git"
			store.TestGit(source, []string{"config", "remote.origin.pushurl", pushURL})
			// Origin moves on after the checkout's last fetch.
			ahead := filepath.Join(temp, "ahead")
			store.TestGit(temp, []string{"clone", "--", origin, ahead})
			commit(ahead, "ahead.txt", "ahead\n")
			store.TestGit(ahead, []string{"push", "origin", "main"})
			if tc.linked {
				linked := filepath.Join(temp, "linked")
				store.TestGit(source, []string{"worktree", "add", "-b", "linked", linked, "main"})
				source = linked
			}
			commits := 3
			if tc.local {
				commit(source, "local.txt", "local\n")
				commits = 4
			}
			base := store.TestGit(source, []string{"rev-parse", "HEAD"})
			checkout := core.ManagedWorktree{
				Kind:                   core.ManagedCheckoutKindClone,
				SourceProjectDirectory: source,
				SourceRepository:       source,
				WorktreeRoot:           filepath.Join(source, ".mj/clones/incomplete"),
				Branch:                 "session",
				Target:                 core.ManagedWorktreeTargetLocal{},
				BaseCommit:             &base,
			}
			const token = "session-token"
			tokenAsked := 0
			githubToken := core.GithubTokenSource(func() (*string, error) {
				tokenAsked++
				value := token
				return &value, nil
			})
			executor := &tokenRecordingExecutor{origin: githubOrigin, redirect: originURL}
			if tc.ssh {
				// The stand-in host runs each remote command in a shell of
				// this machine.
				bin := t.TempDir()
				core.InstallScriptOnlyFake(bin, "ssh", "for last; do :; done\nexec sh -c \"$last\"\n")
				t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
				core.SetSSHConnectionSharingForTest(&core.SshSharingForTest{Kind: core.SshSharingForTestDisabled})
				t.Cleanup(func() { core.SetSSHConnectionSharingForTest(nil) })
				checkout.Target = core.ManagedWorktreeTargetSsh{Destination: "fixture"}
			}
			switch tc.mode {
			case freshBranch:
				requireNoError(t, createManagedClone(executor, &checkout, githubToken))
			case freshHead:
				checkout.BaseCommit = nil
				_, restored, err := restoreManagedCloneFreshHead(executor, &checkout, githubToken)
				requireNoError(t, err)
				if !restored {
					t.Fatal("resume found a clone where none was")
				}
			case snapshot, snapshotPrerequisites, snapshotOriginMoved, snapshotOriginRemoved:
				// The session commits in its clone, which is captured and
				// then restored into a new clone.
				requireNoError(t, createManagedClone(executor, &checkout, githubToken))
				base = commit(checkout.WorktreeRoot, "session.txt", "session\n")
				commits++
				captured, err := checkpoint.CaptureLiveWorkspaceSnapshot(checkpoint.SystemGit{}, checkout.WorktreeRoot, filepath.Join(t.TempDir(), "pack"), nil, nil)
				requireNoError(t, err)
				store.TestGit(source, []string{"branch", "after-capture"})
				store.TestGit(source, []string{"tag", "after-capture-tag"})
				var lacked []string
				if tc.mode == snapshotPrerequisites {
					lacked = []string{later, unnamed}
					for _, id := range lacked {
						// Without lazy fetching, which would download it.
						held := core.NewCommandSpec("git", []string{"-C", source, "cat-file", "-e", id})
						held.Env["GIT_NO_LAZY_FETCH"] = "1"
						output, err := core.ProcessExecutor{}.Execute(&held)
						requireNoError(t, err)
						if output.Status == 0 {
							t.Fatalf("the checkout holds %s, which the case needs it to lack", id)
						}
					}
					captured.Metadata.Prerequisites = append(captured.Metadata.Prerequisites, lacked...)
				}
				switch tc.mode {
				case snapshotOriginMoved:
					store.TestGit(source, []string{"remote", "set-url", "origin", filepath.Join(temp, "moved.git")})
					store.TestGit(source, []string{"config", "remote.origin.pushurl", "https://example.invalid/moved.git"})
				case snapshotOriginRemoved:
					store.TestGit(source, []string{"config", "--unset-all", "remote.origin.url"})
				}
				requireNoError(t, os.RemoveAll(checkout.WorktreeRoot))
				tokenAsked = 0
				_, err = createManagedCloneWithSnapshot(executor, &checkout, cloneSeedModeLocalSnapshot{snapshot: &captured, git: checkpoint.SystemGit{}}, githubToken)
				requireNoError(t, err)
				if got := store.TestGit(checkout.WorktreeRoot, []string{"for-each-ref", "refs/heads/after-capture", "refs/tags/after-capture-tag"}); got != "" {
					t.Errorf("restored refs created after capture: %s", got)
				}
				for _, id := range lacked {
					if got := runGitForTest(t, checkout.WorktreeRoot, "cat-file", "-e", id); got.status != 0 {
						t.Errorf("the restored clone lacks prerequisite %s: %s", id, got.output)
					}
				}
				wantPush := pushURL + "\n"
				if tc.mode == snapshotOriginMoved || tc.mode == snapshotOriginRemoved {
					wantPush = ""
				}
				if got := runGitForTest(t, checkout.WorktreeRoot, "config", "--get-all", "remote.origin.pushurl"); got.output != wantPush {
					t.Errorf("the restored clone's push URL is %q, want %q", got.output, wantPush)
				}
			}
			clone := checkout.WorktreeRoot

			if github && (tokenAsked == 0 || !slices.Contains(executor.tokens, token)) {
				t.Errorf("the origin fetch did not carry the session's GitHub token (asked %d times, carried %v)", tokenAsked, executor.tokens)
			}
			if got := store.TestGit(clone, []string{"rev-parse", "--is-shallow-repository"}); got != "false" {
				t.Errorf("the clone is shallow: --is-shallow-repository = %q", got)
			}
			fsck := runGitForTest(t, clone, "fsck", "--connectivity-only", "--no-dangling")
			if fsck.status != 0 || strings.Contains(fsck.output, "missing") {
				t.Errorf("git fsck found the clone incomplete (status %d):\n%s", fsck.status, fsck.output)
			}
			if got := store.TestGit(clone, []string{"rev-parse", "HEAD"}); got != base {
				t.Errorf("HEAD = %q, want %q", got, base)
			}
			if got := store.TestGit(clone, []string{"rev-list", "--count", "HEAD"}); got != strconv.Itoa(commits) {
				t.Errorf("HEAD has %s commits, want %d", got, commits)
			}
			if got := store.TestGit(clone, []string{"status", "--porcelain"}); got != "" {
				t.Errorf("the checkout differs from HEAD:\n%s", got)
			}
			content, err := os.ReadFile(filepath.Join(clone, "file.txt"))
			requireNoError(t, err)
			if string(content) != "three\n" {
				t.Errorf("file.txt = %q, want %q", content, "three\n")
			}
			// A clone of origin has its tags, including one no branch
			// reaches, and that tag's files.
			if got := runGitForTest(t, clone, "show", "published:published.txt"); got.status != 0 || got.output != "published\n" {
				t.Errorf("published:published.txt (status %d) = %q, want origin's tag and its file", got.status, got.output)
			}
			refs := map[string]string{"origin/feature": "feature", "origin/main": "ahead.txt", "origin/HEAD": "ahead.txt"}
			if tc.mode == snapshotOriginMoved || tc.mode == snapshotOriginRemoved {
				// Only the checkout's origin told which branch is its HEAD.
				delete(refs, "origin/HEAD")
			}
			for ref, want := range refs {
				if got := runGitForTest(t, clone, "log", "-1", "--format=%s", ref); got.status != 0 || got.output != want+"\n" {
					t.Errorf("%s (status %d) = %q, want origin's commit %s", ref, got.status, got.output, want)
				}
			}
		})
	}
}

// A snapshot with a history cutoff restores from a shallow checkout without
// any history origin has: such a session must not see later history
// (core.HistoryCutoff), and the snapshot records no origin. The checkout
// lends the cutoff, its own commit, which origin lacks.
func TestManagedCloneRestoringACutoffSnapshotOfAShallowCheckoutTakesNothingFromOrigin(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	t.Setenv("LC_ALL", "C")
	commit := func(directory, file string) string {
		requireNoError(t, os.WriteFile(filepath.Join(directory, file), []byte(file+"\n"), 0o666))
		store.TestGit(directory, []string{"add", file})
		store.TestGit(directory, []string{"-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "-m", file})
		return store.TestGit(directory, []string{"rev-parse", "HEAD"})
	}
	origin, originURL := incompleteSourceOrigin(t)
	temp := t.TempDir()
	source := filepath.Join(temp, "source")
	store.TestGit(temp, []string{"clone", "--depth=2", "--", originURL, source})
	cutoff := commit(source, "local.txt")
	// Later history: origin moves on.
	ahead := filepath.Join(temp, "ahead")
	store.TestGit(temp, []string{"clone", "--", origin, ahead})
	later := commit(ahead, "ahead.txt")
	store.TestGit(ahead, []string{"push", "origin", "main"})
	// The session works from the cutoff.
	session := filepath.Join(temp, "session")
	store.TestGit(temp, []string{"clone", "--", source, session})
	head := commit(session, "session.txt")
	captured, err := checkpoint.CaptureLiveWorkspaceSnapshotWithCutoff(checkpoint.SystemGit{}, session, filepath.Join(t.TempDir(), "pack"), nil, nil, &[]string{cutoff}, false, false)
	requireNoError(t, err)
	if !captured.Metadata.HistoryCutoff || captured.Metadata.OriginURL != nil || !slices.Contains(captured.Metadata.Prerequisites, cutoff) {
		t.Fatalf("snapshot cutoff %v, origin %v, prerequisites %v: want a cutoff at %s and no origin", captured.Metadata.HistoryCutoff, captured.Metadata.OriginURL, captured.Metadata.Prerequisites, cutoff)
	}
	checkout := core.ManagedWorktree{
		Kind:                   core.ManagedCheckoutKindClone,
		SourceProjectDirectory: source,
		SourceRepository:       source,
		WorktreeRoot:           filepath.Join(source, ".mj/clones/cutoff-session"),
		Branch:                 "session",
		Target:                 core.ManagedWorktreeTargetLocal{},
		BaseCommit:             &cutoff,
	}
	_, err = createManagedCloneWithSnapshot(core.ProcessExecutor{}, &checkout, cloneSeedModeLocalSnapshot{snapshot: &captured, git: checkpoint.SystemGit{}, cutoffRoots: []string{cutoff}}, nil)
	requireNoError(t, err)
	clone := checkout.WorktreeRoot
	if got := store.TestGit(clone, []string{"rev-parse", "HEAD"}); got != head {
		t.Errorf("HEAD = %q, want %q", got, head)
	}
	if got := runGitForTest(t, clone, "cat-file", "-e", later); got.status == 0 {
		t.Errorf("the clone holds %s, origin's later commit", later)
	}
	if got := runGitForTest(t, clone, "for-each-ref", "--contains", later); got.status == 0 && got.output != "" {
		t.Errorf("refs reach origin's later commit:\n%s", got.output)
	}
}

// Local tips must survive even when the checkout needs a remote for history
// (#3392). A remote used only to fill gaps must not become origin (#3393).
func TestManagedCloneFromAnIncompleteCheckoutKeepsLocalRefsAndHistory(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	t.Setenv("LC_ALL", "C")
	for _, kind := range []struct{ name, option string }{
		{"shallow", "--depth=1"},
		{"partial", "--filter=blob:none"},
	} {
		for _, scenario := range []string{"origin", "upstream", "multiple"} {
			t.Run(kind.name+"/"+scenario, func(t *testing.T) {
				remote := scenario
				if scenario == "multiple" {
					remote = "upstream"
				}
				origin, url := incompleteSourceOrigin(t)
				temp := t.TempDir()
				source := filepath.Join(temp, "source")
				args := []string{"clone", kind.option, "--origin", remote}
				if scenario == "multiple" && kind.name == "partial" {
					// The untracked topic needs upstream, the only effective promisor.
					args = append(args, "-c", "remote.another.promisor=true", "-c", "remote.another.promisor=false")
				}
				store.TestGit(temp, append(args, "--", url, source))
				git := func(args ...string) string {
					return store.TestGit(source, append([]string{"-c", "user.name=Test", "-c", "user.email=test@example.invalid"}, args...))
				}
				git("switch", "-c", "topic")
				git("commit", "--allow-empty", "-m", "local base")
				base := git("rev-parse", "HEAD")
				want := map[string]string{"refs/heads/session": base}
				git("switch", "-c", "other", "main")
				git("commit", "--allow-empty", "-m", "other tip")
				git("branch", "session/sub")
				git("commit", "--allow-empty", "-m", "tag only")
				git("tag", "-a", "-m", "local annotation", "annotated")
				git("tag", "lightweight")
				git("reset", "--hard", "HEAD~1")
				git("switch", "topic")
				for _, ref := range []string{"refs/heads/topic", "refs/heads/other", "refs/tags/annotated", "refs/tags/lightweight"} {
					want[ref] = git("rev-parse", ref)
				}
				if kind.name == "shallow" {
					// This tip's parent is absent from both the checkout and the remote.
					lost := filepath.Join(temp, "lost")
					store.TestGit(temp, []string{"init", "--initial-branch=lost", lost})
					for _, msg := range []string{"absent parent", "orphaned tip"} {
						store.TestGit(lost, []string{"-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "--allow-empty", "-m", msg})
					}
					git("fetch", "--depth=1", "file://"+lost, "refs/heads/lost:refs/heads/lost")
				} else {
					// The partial checkout holds the commit but not feature.txt.
					git("branch", "lost", remote+"/feature")
					store.TestGit(origin, []string{"branch", "-D", "feature"})
					store.TestGit(origin, []string{"gc", "--prune=now"})
				}
				git("tag", "lost-tag", "lost")
				if remote == "origin" {
					git("tag", "-f", "published")
					git("tag", "release/local")
					store.TestGit(origin, []string{"tag", "release", "main"})
					for _, ref := range []string{"refs/tags/published", "refs/tags/release"} {
						want[ref] = store.TestGit(origin, []string{"rev-parse", ref})
					}
				} else {
					if scenario == "multiple" {
						git("config", "remote.another.url", filepath.Join(temp, "unreachable.git"))
						if kind.name == "shallow" {
							git("branch", "--set-upstream-to=upstream/main", "topic")
						}
					} else {
						relative, err := filepath.Rel(source, origin)
						requireNoError(t, err)
						git("remote", "set-url", remote, relative)
					}
					git("config", "remote.upstream.pushurl", "https://example.invalid/push.git")
				}
				clone := filepath.Join(temp, "managed", "clone")
				checkout := core.ManagedWorktree{
					Kind:                   core.ManagedCheckoutKindClone,
					SourceProjectDirectory: source,
					SourceRepository:       source,
					WorktreeRoot:           clone,
					Branch:                 "session",
					Target:                 core.ManagedWorktreeTargetLocal{},
					BaseCommit:             &base,
				}
				if scenario == "multiple" {
					checkout.BaseCommit = nil
					_, _, err := restoreManagedCloneFreshHead(core.ProcessExecutor{}, &checkout, nil)
					requireNoError(t, err)
				} else {
					requireNoError(t, createManagedClone(core.ProcessExecutor{}, &checkout, nil))
				}
				for ref, id := range want {
					if got := runGitForTest(t, clone, "rev-parse", "--verify", ref); got.status != 0 || strings.TrimSpace(got.output) != id {
						t.Errorf("%s = %q, want %s", ref, got.output, id)
					}
				}
				if got := store.TestGit(clone, []string{"for-each-ref", "refs/heads/lost", "refs/tags/lost-tag"}); got != "" {
					t.Errorf("retained refs with incomplete history: %s", got)
				}
				if remote == "upstream" {
					if got := store.TestGit(clone, []string{"remote"}); got != "" {
						t.Errorf("unexpected push destinations: %s", got)
					}
				}
				if got := store.TestGit(clone, []string{"rev-parse", "--is-shallow-repository"}); got != "false" {
					t.Error("managed clone is shallow")
				}
				if got := runGitForTest(t, clone, "show", "HEAD~3:file.txt"); got.status != 0 || got.output != "one\n" {
					t.Errorf("oldest blob = %q, want one", got.output)
				}
				if got := runGitForTest(t, clone, "fsck", "--connectivity-only", "--no-dangling"); got.status != 0 {
					t.Errorf("incomplete clone: %s", got.output)
				}
			})
		}
	}
}

func TestManagedCloneWithURLLessPromisor(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	t.Setenv("LC_ALL", "C")

	for _, tc := range []struct {
		name          string
		detached      bool
		secondRemote  bool
		wantAmbiguous bool
	}{
		{name: "detached with two active URLs", detached: true, secondRemote: true, wantAmbiguous: true},
		{name: "main tracks upstream with unreachable second remote", secondRemote: true},
		{name: "detached with sole active URL", detached: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, originURL := incompleteSourceOrigin(t)
			temp := t.TempDir()
			source := filepath.Join(temp, "source")
			store.TestGit(temp, []string{"clone", "--filter=blob:none", "--origin=upstream", "--", originURL, source})
			// Keep upstream as a fetch remote. Only the URL-less source
			// should be marked as a promisor, regardless of Git version.
			if got := runGitForTest(t, source, "config", "--get", "extensions.partialClone"); got.status == 0 {
				store.TestGit(source, []string{"config", "--unset", "extensions.partialClone"})
			} else if got.status != 1 {
				t.Fatalf("read extensions.partialClone: %s", got.output)
			}
			store.TestGit(source, []string{"config", "remote.upstream.promisor", "false"})
			store.TestGit(source, []string{"config", "remote.source.promisor", "true"})
			if tc.secondRemote {
				store.TestGit(source, []string{"remote", "add", "unreachable", filepath.Join(temp, "unreachable.git")})
			}
			if tc.detached {
				store.TestGit(source, []string{"switch", "--detach", "main"})
			} else if got := store.TestGit(source, []string{"config", "branch.main.remote"}); got != "upstream" {
				t.Fatalf("main tracks %q, want upstream", got)
			}

			base := store.TestGit(source, []string{"rev-parse", "HEAD"})
			checkout := core.ManagedWorktree{
				Kind:                   core.ManagedCheckoutKindClone,
				SourceProjectDirectory: source,
				SourceRepository:       source,
				WorktreeRoot:           filepath.Join(temp, "managed", "clone"),
				Branch:                 "session",
				Target:                 core.ManagedWorktreeTargetLocal{},
				BaseCommit:             &base,
			}
			err := createManagedClone(core.ProcessExecutor{}, &checkout, nil)
			if tc.wantAmbiguous {
				if _, refused := core.RefusalOf(err); !refused {
					t.Fatalf("createManagedClone error = %v, want an ambiguity refusal", err)
				}
				return
			}
			requireNoError(t, err)
			if got := store.TestGit(checkout.WorktreeRoot, []string{"remote"}); got != "" {
				t.Errorf("managed clone retained remotes: %q", got)
			}
			if got := store.TestGit(checkout.WorktreeRoot, []string{"rev-parse", "--is-shallow-repository"}); got != "false" {
				t.Errorf("managed clone is shallow: %q", got)
			}
			if got := runGitForTest(t, checkout.WorktreeRoot, "show", "HEAD~2:file.txt"); got.status != 0 || got.output != "one\n" {
				t.Errorf("oldest blob = %q (status %d), want one", got.output, got.status)
			}
			if got := runGitForTest(t, checkout.WorktreeRoot, "fsck", "--connectivity-only", "--no-dangling"); got.status != 0 {
				t.Errorf("managed clone is incomplete: %s", got.output)
			}
		})
	}
}

type failingCheckoutRefExecutor struct {
	core.ProcessExecutor
	operation, message string
	injected           bool
}

func (e *failingCheckoutRefExecutor) ExecuteWithStdin(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	if slices.Contains(command.Args, e.operation) {
		e.injected = true
		return core.CommandOutput{Status: 128, Stderr: []byte(e.message)}, nil
	}
	return e.ProcessExecutor.ExecuteWithStdin(command, input)
}

func TestCarryCheckoutRefsReportsOperationalErrors(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	_, url := incompleteSourceOrigin(t)
	source := filepath.Join(t.TempDir(), "source")
	store.TestGit(filepath.Dir(source), []string{"clone", "--depth=1", "--", url, source})
	store.TestGit(source, []string{"-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "--allow-empty", "-m", "optional"})
	store.TestGit(source, []string{"branch", "optional"})
	checkout := core.ManagedWorktree{SourceRepository: source, Target: core.ManagedWorktreeTargetLocal{}}
	for operation, message := range map[string]string{
		"fetch":      "fatal: the remote end hung up unexpectedly",
		"rev-list":   "fatal: input/output error",
		"update-ref": "fatal: cannot lock ref 'refs/heads/optional': No space left on device",
	} {
		staging := t.TempDir()
		store.TestGit(staging, []string{"clone", "--bare", "--", url, "."})
		executor := failingCheckoutRefExecutor{operation: operation, message: message}
		if err := carryCheckoutRefs(&executor, &checkout, staging); !executor.injected || err == nil {
			t.Errorf("%s failure injected = %v, error = %v", operation, executor.injected, err)
		}
	}
}

// When origin cannot supply what a shallow or partial checkout lacks, the
// managed clone fails with that reason and leaves nothing behind, rather
// than a clone that silently drops files (#3335). A partial checkout without
// a fetch URL for its only remote is refused before anything is cloned,
// with what to do instead. A commit of the
// checkout's own whose parent origin no longer has fails the clone: Git
// fetches it from a shallow checkout without that parent and reports success.
func TestManagedCloneFromAnIncompleteCheckoutFailsWithoutOrigin(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	t.Setenv("LC_ALL", "C")
	for _, tc := range []struct {
		name  string
		clone []string
		// gone moves origin away after the checkout is cloned.
		gone bool
		// rewritten gives the checkout a commit of its own, then replaces
		// its parent on origin and lets origin forget it.
		rewritten bool
		want      string
		refusal   bool
	}{
		{name: "partial, origin unreachable", clone: []string{"--filter=blob:none"}, gone: true, want: "is a shallow or partial clone, so its managed clone takes"},
		{name: "shallow, origin unreachable", clone: []string{"--depth=1"}, gone: true, want: "is a shallow or partial clone, so its managed clone takes"},
		{name: "shallow, local commit on history origin dropped", clone: []string{"--depth=1"}, rewritten: true, want: "neither it nor the remote holds all of the history of commit"},
		{name: "partial without a fetch URL", clone: []string{"--filter=blob:none", "--origin=upstream"}, want: "partial clone", refusal: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			origin, originURL := incompleteSourceOrigin(t)
			temp := t.TempDir()
			source := filepath.Join(temp, "source")
			store.TestGit(temp, append(append([]string{"clone"}, tc.clone...), "--", originURL, source))
			if tc.refusal {
				store.TestGit(source, []string{"config", "--unset", "remote.upstream.url"})
			}
			if tc.gone {
				requireNoError(t, os.Rename(origin, origin+".gone"))
			}
			if tc.rewritten {
				requireNoError(t, os.WriteFile(filepath.Join(source, "local.txt"), []byte("local\n"), 0o666))
				store.TestGit(source, []string{"add", "local.txt"})
				store.TestGit(source, []string{"-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "-m", "local"})
				rewrite := filepath.Join(temp, "rewrite")
				store.TestGit(temp, []string{"clone", "--", origin, rewrite})
				store.TestGit(rewrite, []string{"reset", "--hard", "HEAD~2"})
				store.TestGit(rewrite, []string{"-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "--allow-empty", "-m", "rewritten"})
				store.TestGit(rewrite, []string{"push", "--force", "origin", "main", ":feature"})
				store.TestGit(origin, []string{"reflog", "expire", "--expire=now", "--all"})
				store.TestGit(origin, []string{"gc", "--quiet", "--prune=now"})
			}
			base := store.TestGit(source, []string{"rev-parse", "HEAD"})
			checkout := core.ManagedWorktree{
				Kind:                   core.ManagedCheckoutKindClone,
				SourceProjectDirectory: source,
				SourceRepository:       source,
				WorktreeRoot:           filepath.Join(source, ".mj/clones/unreachable"),
				Branch:                 "session",
				Target:                 core.ManagedWorktreeTargetLocal{},
				BaseCommit:             &base,
			}
			err := createManagedClone(core.ProcessExecutor{}, &checkout, nil)
			if err == nil {
				t.Fatal("the clone succeeded without the objects origin had to supply")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %v, want it to say %q", err, tc.want)
			}
			if _, refused := core.RefusalOf(err); refused != tc.refusal {
				t.Errorf("refusal = %v, want %v: %v", refused, tc.refusal, err)
			}
			if tc.refusal {
				// Every reader of the session sees the refusal's words, so
				// the host's path stays in its cause.
				if strings.Contains(err.Error(), source) {
					t.Errorf("refusal words name the checkout's path: %v", err)
				}
				if cause := errors.Unwrap(err); cause == nil || !strings.Contains(cause.Error(), source) {
					t.Errorf("refusal cause = %v, want it to name %s", cause, source)
				}
			}
			for _, path := range []string{checkout.WorktreeRoot, withExtension(checkout.WorktreeRoot, "provisioning")} {
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Errorf("%s was left behind (%v)", path, err)
				}
			}
		})
	}
}

// Without a source checkout the snapshot's recorded origin supplies the
// seed. Only a command carrying the session token can reach the fixture.
func TestSnapshotCloneWithoutSourceAuthenticatesWithoutCredentialsInArgs(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	t.Setenv("GIT_ALLOW_PROTOCOL", "file")
	origin, originURL := incompleteSourceOrigin(t)
	temp := t.TempDir()
	source := filepath.Join(temp, "source")
	store.TestGit(temp, []string{"clone", "--", origin, source})
	snapshot, err := checkpoint.CaptureLiveWorkspaceSnapshot(checkpoint.SystemGit{}, source, filepath.Join(temp, "pack"), nil, nil)
	requireNoError(t, err)
	// Create the prerequisite after capture so the pack cannot contain it.
	// Once its branch is deleted only a fetch by ID can supply it.
	head := store.TestGit(source, []string{"rev-parse", "HEAD"})
	store.TestGit(origin, []string{"config", "uploadpack.allowAnySHA1InWant", "true"})
	store.TestGit(source, []string{"-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "--allow-empty", "-m", "dropped"})
	dropped := store.TestGit(source, []string{"rev-parse", "HEAD"})
	store.TestGit(source, []string{"push", "origin", "HEAD:refs/heads/dropped"})
	store.TestGit(source, []string{"push", "origin", ":refs/heads/dropped"})
	snapshot.Metadata.Prerequisites = append(snapshot.Metadata.Prerequisites, dropped)
	recorded := "https://user:fixture-password@github.com/acme/widgets.git"
	snapshot.Metadata.OriginURL = &recorded
	checkout := core.ManagedWorktree{
		Kind:             core.ManagedCheckoutKindClone,
		SourceRepository: filepath.Join(temp, "missing"),
		WorktreeRoot:     filepath.Join(temp, "restored"),
		Target:           core.ManagedWorktreeTargetLocal{},
	}
	token := "session-token"
	executor := &tokenRecordingExecutor{origin: recorded, redirect: originURL}
	git := executorGitLocal(executor)
	_, err = createManagedCloneWithSnapshot(executor, &checkout, cloneSeedModeLocalSnapshot{snapshot: &snapshot, git: &git}, core.FixedGithubToken(&token))
	if executor.leaked {
		t.Error("managed clone exposed credentials in command arguments")
	}
	if !slices.Contains(executor.tokens, token) {
		t.Error("snapshot seed did not carry the session token")
	}
	requireNoError(t, err)
	if got := store.TestGit(checkout.WorktreeRoot, []string{"rev-parse", "HEAD"}); got != head {
		t.Errorf("restored unexpected HEAD %s", got)
	}
	if got := runGitForTest(t, checkout.WorktreeRoot, "symbolic-ref", "refs/remotes/origin/HEAD"); got.status != 0 || strings.TrimSpace(got.output) != "refs/remotes/origin/main" {
		t.Errorf("origin/HEAD = %q (status %d), want refs/remotes/origin/main", strings.TrimSpace(got.output), got.status)
	}
	if got := runGitForTest(t, checkout.WorktreeRoot, "cat-file", "-e", dropped); got.status != 0 {
		t.Errorf("restored clone lacks prerequisite %s: %s", dropped, got.output)
	}
}

// tokenRecordingExecutor runs commands on this machine and records the GitHub
// token each one carries. Git that carries one reaches origin at redirect.
type tokenRecordingExecutor struct {
	core.ProcessExecutor
	origin, redirect string
	tokens           []string
	leaked           bool
}

func (e *tokenRecordingExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	for _, arg := range command.Args {
		if strings.Contains(arg, "fixture-password") || strings.Contains(arg, "session-token") {
			e.leaked = true
		}
	}
	if token, ok := command.SensitiveEnv("GH_TOKEN"); ok {
		e.tokens = append(e.tokens, token)
		*command = withGitConfigEnvironment(*command, []gitConfigEntry{{key: "url." + e.redirect + ".insteadOf", value: e.origin}})
	}
	return e.ProcessExecutor.Execute(command)
}

type gitTestResult struct {
	status int
	output string
}

func runGitForTest(t *testing.T, directory string, args ...string) gitTestResult {
	t.Helper()
	command := core.NewCommandSpec("git", append([]string{"-C", directory}, args...))
	output, err := core.ProcessExecutor{}.Execute(&command)
	requireNoError(t, err)
	return gitTestResult{status: output.Status, output: string(output.Stdout) + string(output.Stderr)}
}

func TestSnapshotCloneWithoutSourceReusesHTTPSForUnbornHead(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	t.Setenv("GIT_ALLOW_PROTOCOL", "file")
	root := t.TempDir()
	origin := filepath.Join(root, "origin.git")
	store.TestGit(root, []string{"init", "--bare", "--initial-branch=custom", origin})
	checkout := core.ManagedWorktree{
		Kind:             core.ManagedCheckoutKindClone,
		Target:           core.ManagedWorktreeTargetLocal{},
		SourceRepository: filepath.Join(root, "missing"),
		WorktreeRoot:     filepath.Join(root, "managed"),
	}
	recorded := "git@github.com:acme/widgets.git"
	token := "session-token"
	executor := &unbornOriginExecutor{t: t, redirect: "file://" + origin}
	_, err := createManagedCloneWithSnapshot(executor, &checkout, cloneSeedModeRemoteSnapshot{originURL: &recorded}, core.FixedGithubToken(&token))
	requireNoError(t, err)
	if want := []string{"ssh ls-remote", "https ls-remote", "https clone", "https fetch"}; !slices.Equal(executor.calls, want) {
		t.Errorf("origin calls = %v, want %v", executor.calls, want)
	}
	if got := store.TestGit(checkout.WorktreeRoot, []string{"symbolic-ref", "HEAD"}); got != "refs/heads/custom" {
		t.Errorf("HEAD = %q, want unborn custom", got)
	}
	for key, want := range map[string]string{
		"remote.origin.url":    recorded,
		"branch.custom.remote": "origin",
		"branch.custom.merge":  "refs/heads/custom",
	} {
		if got := store.TestGit(checkout.WorktreeRoot, []string{"config", "--local", "--get-all", key}); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
}

type unbornOriginExecutor struct {
	core.ProcessExecutor
	t        *testing.T
	redirect string
	calls    []string
}

func (e *unbornOriginExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	args := command.Args
	for _, arg := range args {
		if strings.Contains(arg, "acme/widgets") || strings.Contains(arg, "session-token") {
			e.t.Fatal("snapshot URL or token in command arguments")
		}
	}
	for i, op := range args {
		if op != "ls-remote" && op != "clone" && op != "fetch" {
			continue
		}
		remote := slices.Index(args, "origin")
		if op == "clone" {
			remote = len(args) - 2
		}
		if remote < 0 {
			e.t.Fatalf("%s missing origin operand", op)
		}
		// Ask Git to expand the actual operand, including the probe's private alias.
		resolve := *command
		resolve.Args = append(slices.Clone(args[:i]), "ls-remote", "--get-url", args[remote])
		out, err := e.ProcessExecutor.Execute(&resolve)
		requireNoError(e.t, err)
		url := core.GitOutputLine(string(out.Stdout))
		token, _ := command.SensitiveEnv("GH_TOKEN")
		if url == "git@github.com:acme/widgets.git" && token == "" {
			e.calls = append(e.calls, "ssh "+op)
			return core.CommandOutput{Status: 128, Stderr: []byte("SSH unavailable")}, nil
		}
		if url != "https://github.com/acme/widgets.git" || token != "session-token" {
			e.t.Fatalf("%s resolved to %q with expected token = %t: %s", op, url, token == "session-token", out.Stderr)
		}
		e.calls = append(e.calls, "https "+op)
		// Preserve the named remote's fetch refspec on the empty fixture.
		*command = withGitConfigEnvironment(*command, []gitConfigEntry{{key: "url." + e.redirect + ".insteadOf", value: "git@github.com:acme/widgets.git"}})
		if op == "clone" {
			command.Args = slices.Clone(args)
			command.Args[remote] = e.redirect
		}
		break
	}
	return e.ProcessExecutor.Execute(command)
}

func TestCheckoutHistoryRemoteRefusesTrailingCR(t *testing.T) {
	dir := t.TempDir()
	store.TestGit(dir, []string{"init", "-b", "main"})
	store.TestGit(dir, []string{"remote", "add", "preferred", "https://github.com/example/app.git"})
	store.TestGit(dir, []string{"remote", "add", "other", "https://github.com/example/other.git"})
	store.TestGit(dir, []string{"config", "branch.main.remote", "preferred\r"})
	checkout := core.ManagedWorktree{SourceRepository: dir, Target: core.ManagedWorktreeTargetLocal{}}
	url, _, err := checkoutHistoryRemote(core.ProcessExecutor{}, &checkout, "")
	if _, refused := core.RefusalOf(err); !refused {
		t.Fatalf("expected refusal for tracking remote %q, got URL %q, err %v", "preferred\r", url, err)
	}
}
