//go:build unix

package controller

import (
	"errors"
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
		WorktreeRoot:           filepath.Join(source, ".mj/clones/cutoff"),
		Branch:                 "session",
		Target:                 core.ManagedWorktreeTargetLocal{},
		BaseCommit:             &cutoff,
	}
	_, err = createManagedCloneWithSnapshot(core.ProcessExecutor{}, &checkout, cloneSeedModeLocalSnapshot{snapshot: &captured, git: checkpoint.SystemGit{}}, nil)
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

// When origin cannot supply what a shallow or partial checkout lacks, the
// managed clone fails with that reason and leaves nothing behind, rather
// than a clone that silently drops files (#3335). A partial checkout without
// an origin remote, whose promisor remote has another name, is refused
// before anything is cloned, with what to do instead. A commit of the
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
		{name: "shallow, local commit on history origin dropped", clone: []string{"--depth=1"}, rewritten: true, want: "neither it nor origin holds all of the history of commit"},
		{name: "partial without origin", clone: []string{"--filter=blob:none", "--origin=upstream"}, want: "This checkout is a partial clone without an origin remote", refusal: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			origin, originURL := incompleteSourceOrigin(t)
			temp := t.TempDir()
			source := filepath.Join(temp, "source")
			store.TestGit(temp, append(append([]string{"clone"}, tc.clone...), "--", originURL, source))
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

// tokenRecordingExecutor runs commands on this machine and records the GitHub
// token each one carries. Git that carries one reaches origin at redirect.
type tokenRecordingExecutor struct {
	core.ProcessExecutor
	origin, redirect string
	tokens           []string
}

func (e *tokenRecordingExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	if token, ok := command.SensitiveEnv("GH_TOKEN"); ok {
		e.tokens = append(e.tokens, token)
		command.Args = append([]string{"-c", "url." + e.redirect + ".insteadOf=" + e.origin}, command.Args...)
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
