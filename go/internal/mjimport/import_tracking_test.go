package mjimport

import (
	"cmp"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// A branch with neither an upstream nor a remote HEAD imports into a
// workspace against the nearest commit that the selected source's
// remote-tracking refs have, and the archive restores into a clone of that
// source.
func TestImportIntoAWorkspaceDeltasFromTheNearestRemoteTrackingCommit(t *testing.T) {
	t.Parallel()
	commit := func(t *testing.T, app string, name string) {
		t.Helper()
		importTestWrite(t, filepath.Join(app, name), name)
		importTestGit(t, app, "add", name)
		importTestGit(t, app, "commit", "-qm", name)
	}
	for _, test := range []struct {
		name string
		// prepare runs on a branch `topic` without upstream, made from main
		// with origin/main as the only remote-tracking ref.
		prepare func(t *testing.T, app string)
		// base is the revision the archive must record, in the checkout;
		// refusal is part of the error that refuses the import instead.
		base    string
		refusal string
		// push is what the clone a workspace restores into gets from the
		// checkout: the selected source's branches, by default origin's.
		push string
		// direct asks importDeltaBase for origin's base without an import,
		// for a checkout whose own selection would pick another source.
		direct bool
	}{
		{name: "closer feature ref", base: "origin/feature", prepare: func(t *testing.T, app string) {
			commit(t, app, "feature1")
			importTestGit(t, app, "update-ref", "refs/remotes/origin/feature", "HEAD")
			commit(t, app, "local")
		}},
		{name: "detached", base: "origin/main", prepare: func(t *testing.T, app string) {
			importTestGit(t, app, "switch", "-q", "--detach")
			commit(t, app, "local")
		}},
		// HEAD merges two remote branches, which leaves a boundary on each.
		{name: "merge of two remote branches", base: "origin/feature", prepare: func(t *testing.T, app string) {
			importTestGit(t, app, "switch", "-q", "-c", "feature")
			commit(t, app, "feature1")
			commit(t, app, "feature2")
			importTestGit(t, app, "switch", "-q", "topic")
			commit(t, app, "other")
			importTestGit(t, app, "update-ref", "refs/remotes/origin/main", "HEAD")
			importTestGit(t, app, "update-ref", "refs/remotes/origin/feature", "feature")
			importTestGit(t, app, "merge", "-qm", "local merge", "feature")
		}},
		// HEAD and origin/main merge the same two parents in opposite order,
		// so they have two merge bases.
		{name: "crossed merges", base: "feature", prepare: func(t *testing.T, app string) {
			importTestGit(t, app, "switch", "-q", "-c", "feature")
			commit(t, app, "feature1")
			commit(t, app, "feature2")
			importTestGit(t, app, "switch", "-q", "topic")
			commit(t, app, "other")
			importTestGit(t, app, "merge", "-qm", "local merge", "feature")
			importTestGit(t, app, "switch", "-q", "feature")
			importTestGit(t, app, "merge", "-qm", "remote merge", "topic^1")
			importTestGit(t, app, "update-ref", "refs/remotes/origin/main", "HEAD")
			importTestGit(t, app, "reset", "-q", "--hard", "HEAD^")
			importTestGit(t, app, "switch", "-q", "topic")
		}},
		{name: "already on the remote", base: "HEAD", prepare: func(t *testing.T, app string) {
			commit(t, app, "ahead")
			importTestGit(t, app, "update-ref", "refs/remotes/origin/main", "HEAD")
			importTestGit(t, app, "reset", "-q", "--hard", "HEAD^")
		}},
		{name: "branch with no commit", base: "origin/main", prepare: func(t *testing.T, app string) {
			importTestGit(t, app, "switch", "-q", "--orphan", "pages")
		}},
		// The fork is not the selected source, so a clone of it lacks the
		// fork's commit, and the restore below would fail.
		{name: "closer ref on another remote", base: "origin/main", prepare: func(t *testing.T, app string) {
			importTestGit(t, app, "remote", "add", "fork", "https://github.com/fork/app.git")
			commit(t, app, "forked")
			importTestGit(t, app, "update-ref", "refs/remotes/fork/main", "HEAD")
			commit(t, app, "local")
		}},
		// Git allows a slash in a remote's name, which puts the refs of
		// `origin/fork` inside origin's `refs/remotes/origin/`.
		{name: "closer ref on a remote named inside origin", base: "origin/main", push: "refs/remotes/origin/main:refs/heads/main", prepare: func(t *testing.T, app string) {
			importTestGit(t, app, "remote", "add", "origin/fork", "https://github.com/fork/app.git")
			commit(t, app, "forked")
			importTestGit(t, app, "update-ref", "refs/remotes/origin/fork/main", "HEAD")
			commit(t, app, "local")
		}},
		{name: "upstream on a remote named inside origin", base: "origin/main", direct: true, prepare: func(t *testing.T, app string) {
			importTestGit(t, app, "remote", "add", "origin/fork", "https://github.com/fork/app.git")
			commit(t, app, "forked")
			importTestGit(t, app, "update-ref", "refs/remotes/origin/fork/main", "HEAD")
			// `git branch --set-upstream-to` refuses the ambiguous name.
			importTestGit(t, app, "config", "branch.topic.remote", "origin/fork")
			importTestGit(t, app, "config", "branch.topic.merge", "refs/heads/main")
			commit(t, app, "local")
		}},
		// The selected source's remote is named inside another remote's, whose
		// default refspec writes the same refs, so no ref shows the source.
		{name: "refs that another remote's refspec also writes", refusal: "the fetch refspecs of its remotes write to the same refs", prepare: func(t *testing.T, app string) {
			importTestGit(t, app, "remote", "rename", "origin", "fork/origin")
			importTestGit(t, app, "remote", "add", "fork", "https://github.com/fork/app.git")
			commit(t, app, "forked")
			importTestGit(t, app, "update-ref", "refs/remotes/fork/main", "HEAD")
			commit(t, app, "local")
		}},
		{name: "closer ref a fork fetched into origin's refs", base: "origin/main", push: "refs/remotes/origin/main:refs/heads/main", prepare: func(t *testing.T, app string) {
			importTestGit(t, app, "remote", "add", "fork", "https://github.com/fork/app.git")
			importTestGit(t, app, "config", "remote.fork.fetch", "+refs/heads/*:refs/remotes/origin/cache/*")
			commit(t, app, "forked")
			importTestGit(t, app, "update-ref", "refs/remotes/origin/cache/main", "HEAD")
			commit(t, app, "local")
		}},
		// origin's branch fork/topic is origin's even though a remote is
		// named origin/fork, because that remote fetches elsewhere.
		{name: "origin's branch named like another remote", base: "origin/fork/topic", prepare: func(t *testing.T, app string) {
			importTestGit(t, app, "remote", "add", "origin/fork", "https://github.com/fork/app.git")
			importTestGit(t, app, "config", "remote.origin/fork.fetch", "+refs/heads/*:refs/remotes/forks/fork/*")
			commit(t, app, "topic1")
			importTestGit(t, app, "update-ref", "refs/remotes/origin/fork/topic", "HEAD")
			commit(t, app, "local")
		}},
		{name: "origin's HEAD naming another remote's ref", base: "origin/main", push: "refs/remotes/origin/main:refs/heads/main", prepare: func(t *testing.T, app string) {
			importTestGit(t, app, "remote", "add", "fork", "https://github.com/fork/app.git")
			commit(t, app, "forked")
			importTestGit(t, app, "update-ref", "refs/remotes/fork/main", "HEAD")
			importTestGit(t, app, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/fork/main")
			commit(t, app, "local")
		}},
		// The remote's HEAD, fetched directly, is the only tracking ref.
		{name: "remote HEAD fetched by itself", base: "origin/HEAD", push: "refs/remotes/origin/HEAD:refs/heads/main", prepare: func(t *testing.T, app string) {
			importTestGit(t, app, "config", "remote.origin.fetch", "+HEAD:refs/remotes/origin/HEAD")
			importTestGit(t, app, "update-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main")
			importTestGit(t, app, "update-ref", "-d", "refs/remotes/origin/main")
			commit(t, app, "local")
		}},
		{name: "unrelated history", refusal: "shares no history", prepare: func(t *testing.T, app string) {
			importTestGit(t, app, "switch", "-q", "--orphan", "pages")
			commit(t, app, "local")
		}},
		{name: "no remote-tracking refs", refusal: "fetch its remote first", prepare: func(t *testing.T, app string) {
			importTestGit(t, app, "update-ref", "-d", "refs/remotes/origin/main")
		}},
		{name: "no remote of the source", refusal: "has no remote that fetches its selected network source", prepare: func(t *testing.T, app string) {
			importTestGit(t, app, "remote", "set-url", "origin", "https://github.com/other/app.git")
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			directory := t.TempDir()
			app := filepath.Join(directory, "app")
			importTestInitializeRepository(t, app, "app")
			importTestGit(t, app, "switch", "-q", "--no-track", "-c", "topic")
			test.prepare(t, app)
			if test.refusal != "" || test.direct {
				base, err := importDeltaBase(app, "https://github.com/example/app.git")
				if test.refusal != "" {
					importTestErrorContains(t, err, test.refusal, "")
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				importTestEqual(t, base, strings.TrimSpace(importTestGitOutput(t, app, "rev-parse", test.base)))
				return
			}
			importTestWrite(t, filepath.Join(app, "edited"), "staged")
			importTestGit(t, app, "add", "edited")
			importTestWrite(t, filepath.Join(app, "edited"), "unstaged")
			importTestWrite(t, filepath.Join(app, "untracked"), "new")
			config := core.DefaultConfig()
			config.Bundles = map[string]core.ProjectBundle{"app": {
				PrimaryRepo:  "app",
				Repositories: []core.ProjectRepository{{ID: "app", Local: &app, Destination: "app"}},
			}}
			config.Targets = importTestTargets(false)
			session := filepath.Join(directory, "muse", ".data/muse/sessions/2026/09/08", MuseID, "session.jsonl")
			importTestMkdir(t, filepath.Dir(session))
			WriteMuseSession(session, MuseID, app)
			transcript, err := ReadNativeTranscript(core.HarnessKindMuse, session)
			if err != nil {
				t.Fatal(err)
			}
			state := core.NewStateState()
			imported, err := ImportNativeSession(&config, &state, NativeImportRequest{
				Harness: core.HarnessKindMuse, HarnessHome: filepath.Join(directory, "muse"),
				NativeSessionID: MuseID, SourcePath: session, Transcript: &transcript, BundleID: "app",
				ArchiveDirectory: filepath.Join(directory, "archives"),
			}, nil)
			if err != nil {
				t.Fatal(err)
			}
			verified, err := checkpoint.ReadArchiveVerified(imported.ArchivePath)
			if err != nil {
				t.Fatal(err)
			}
			repository := verified.Manifest.Repositories[0]
			importTestEqual(t, repository.Metadata.BaseCommit, strings.TrimSpace(importTestGitOutput(t, app, "rev-parse", test.base)))
			if test.base == "HEAD" && len(verified.Payloads[repository.CommittedBundlePath]) != 0 {
				t.Fatal("bundled commits the remote already has")
			}

			// The clone a workspace restores into has the remote's branches.
			origin := filepath.Join(directory, "origin.git")
			importTestGit(t, directory, "init", "-q", "--bare", "-b", "main", origin)
			importTestGit(t, app, "push", "-q", origin, cmp.Or(test.push, "refs/remotes/origin/*:refs/heads/*"))
			workspace := filepath.Join(directory, "workspace")
			restored := filepath.Join(workspace, "app")
			importTestGit(t, directory, "clone", "-q", origin, restored)
			if err := checkpoint.RestoreRepositories(imported.ArchivePath, workspace, checkpoint.SystemGit{}); err != nil {
				t.Fatal(err)
			}
			look := func(checkout string) string {
				text := importTestGitOutput(t, checkout, "status", "--porcelain=v2", "--branch") + importTestGitOutput(t, checkout, "ls-files", "--stage")
				for _, name := range strings.Fields(importTestGitOutput(t, checkout, "ls-files", "--cached", "--others")) {
					contents, err := os.ReadFile(filepath.Join(checkout, name))
					if err != nil {
						t.Fatal(err)
					}
					text += name + ": " + string(contents) + "\n"
				}
				return text
			}
			importTestEqual(t, look(restored), look(app))
		})
	}
}
