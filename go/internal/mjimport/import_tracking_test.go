package mjimport

import (
	"cmp"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestMain(m *testing.M) {
	if err := os.Setenv("GIT_ALLOW_PROTOCOL", "file"); err != nil {
		panic(err)
	}
	if err := os.Setenv("LC_ALL", "C"); err != nil {
		panic(err)
	}
	os.Exit(m.Run())
}

type importTransport struct {
	core.ProcessExecutor
	server       string
	failFetch    bool
	inspectFetch func(string) error
}

func (e importTransport) ExecuteWithStdin(cmd *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	if e.failFetch && slices.Contains(cmd.Args, "fetch") {
		e.server += ".missing"
	}
	cmd.Env["GIT_CONFIG_COUNT"] = "2"
	cmd.Env["GIT_CONFIG_KEY_1"] = "protocol.version"
	cmd.Env["GIT_CONFIG_VALUE_1"] = "0"
	cmd.Env["GIT_CONFIG_KEY_0"] = "url." + e.server + ".insteadOf"
	cmd.Env["GIT_CONFIG_VALUE_0"] = "https://github.com/example/app.git"
	out, err := e.ProcessExecutor.ExecuteWithStdin(cmd, input)
	if err == nil && out.Status == 0 && e.inspectFetch != nil && slices.Contains(cmd.Args, "fetch") {
		repository := cmd.Args[slices.Index(cmd.Args, "-C")+1]
		for _, arg := range cmd.Args {
			if dir, ok := strings.CutPrefix(arg, "--git-dir="); ok {
				repository = dir
			}
		}
		err = e.inspectFetch(repository)
	}
	return out, err
}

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
		live string
		// github configures the repository by its source URL instead of
		// the checkout, so the branch's remote does not choose the source.
		github bool
	}{
		{name: "live deleted", live: "delete", base: "origin/main"},
		{name: "live rewritten", live: "rewrite", base: "origin/main"},
		{name: "live stale upstream", live: "upstream", base: "origin/main"},
		{name: "live failed fetch", live: "fail-fetch", base: "origin/topic"},
		{name: "live filtered", live: "filtered", base: "origin/topic"},
		{name: "live advanced", live: "advance", base: "origin/topic"},
		{name: "live annotated tag", live: "tag", base: "origin/topic"},
		{name: "live unborn", live: "unborn", base: "origin/main"},
		{name: "live unborn advanced", live: "unborn-advance", base: "origin/a-topic"},
		// The local base was deleted on the server and main moved on since the
		// last fetch; the old main is still in the checkout and in a clone.
		{name: "live unborn deleted and advanced", live: "unborn-main-advance", base: "origin/main"},
		{name: "live unrelated", live: "unrelated", refusal: "shares no history with the branches and tags"},
		{name: "live offline", live: "offline", base: "origin/topic"},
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
			addNestedRemote(t, app, "origin/fork")
			commit(t, app, "forked")
			importTestGit(t, app, "update-ref", "refs/remotes/origin/fork/main", "HEAD")
			commit(t, app, "local")
		}},
		// The selected source's remote is named inside another remote's, whose
		// default refspec writes the same refs, so no ref shows the source.
		{name: "refs that another remote's refspec also writes", refusal: "the fetch refspecs of its remotes write to the same refs", prepare: func(t *testing.T, app string) {
			importTestGit(t, app, "remote", "rename", "origin", "fork/origin")
			addNestedRemote(t, app, "fork")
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
		// Git expands a destination written without `refs/`, so this
		// refspec, too, writes origin's refs/remotes/origin/cache/main.
		{name: "closer ref a fork fetched into origin's refs by a shorthand destination", live: "offline", base: "origin/main", push: "refs/remotes/origin/main:refs/heads/main", prepare: func(t *testing.T, app string) {
			importTestGit(t, app, "remote", "add", "fork", "https://github.com/fork/app.git")
			importTestGit(t, app, "config", "remote.fork.fetch", "+refs/heads/main:remotes/origin/cache/main")
			commit(t, app, "forked")
			importTestGit(t, app, "update-ref", "refs/remotes/origin/cache/main", "HEAD")
			commit(t, app, "local")
		}},
		// origin's branch fork/topic is origin's even though a remote is
		// named origin/fork, because that remote fetches elsewhere.
		{name: "origin's branch named like another remote", base: "origin/fork/topic", prepare: func(t *testing.T, app string) {
			addNestedRemote(t, app, "origin/fork")
			importTestGit(t, app, "config", "remote.origin/fork.fetch", "+refs/heads/*:refs/remotes/forks/fork/*")
			commit(t, app, "topic1")
			importTestGit(t, app, "update-ref", "refs/remotes/origin/fork/topic", "HEAD")
			commit(t, app, "local")
		}},
		// The upstream and the remote's HEAD below belong to a remote by the
		// fetch refspecs that write them, not by their path. Offline, the
		// import records what it picks, and the restore below fails when that
		// is a commit only the fork has. A branch tracking another remote
		// needs origin's HEAD to name the checkout's default branch without
		// a network probe.
		{name: "upstream from a remote named inside origin", live: "offline", github: true, base: "origin/main", push: "refs/remotes/origin/main:refs/heads/main", prepare: func(t *testing.T, app string) {
			addNestedRemote(t, app, "origin/fork")
			commit(t, app, "forked")
			importTestGit(t, app, "update-ref", "refs/remotes/origin/fork/main", "HEAD")
			importTestGit(t, app, "config", "branch.topic.remote", "origin/fork")
			importTestGit(t, app, "config", "branch.topic.merge", "refs/heads/main")
			importTestGit(t, app, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main")
			commit(t, app, "local")
		}},
		{name: "upstream a fork fetched into origin's refs", live: "offline", github: true, base: "origin/main", push: "refs/remotes/origin/main:refs/heads/main", prepare: func(t *testing.T, app string) {
			importTestGit(t, app, "remote", "add", "fork", "https://github.com/fork/app.git")
			importTestGit(t, app, "config", "remote.fork.fetch", "+refs/heads/*:refs/remotes/origin/cache/*")
			commit(t, app, "forked")
			importTestGit(t, app, "update-ref", "refs/remotes/origin/cache/main", "HEAD")
			importTestGit(t, app, "config", "branch.topic.remote", "fork")
			importTestGit(t, app, "config", "branch.topic.merge", "refs/heads/main")
			importTestGit(t, app, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main")
			commit(t, app, "local")
		}},
		{name: "upstream a fork fetched into origin's refs by a shorthand destination", live: "offline", github: true, base: "origin/main", push: "refs/remotes/origin/main:refs/heads/main", prepare: func(t *testing.T, app string) {
			importTestGit(t, app, "remote", "add", "fork", "https://github.com/fork/app.git")
			importTestGit(t, app, "config", "remote.fork.fetch", "+refs/heads/main:remotes/origin/cache/main")
			commit(t, app, "forked")
			importTestGit(t, app, "update-ref", "refs/remotes/origin/cache/main", "HEAD")
			importTestGit(t, app, "config", "branch.topic.remote", "fork")
			importTestGit(t, app, "config", "branch.topic.merge", "refs/heads/main")
			importTestGit(t, app, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main")
			commit(t, app, "local")
		}},
		// origin's refspec maps the upstream too, so Git cannot tell whose
		// commit it holds.
		{name: "upstream on origin that a fork's refspec also writes", live: "offline", base: "origin/main", push: "refs/remotes/origin/main:refs/heads/main", prepare: func(t *testing.T, app string) {
			importTestGit(t, app, "remote", "add", "fork", "https://github.com/fork/app.git")
			importTestGit(t, app, "config", "remote.fork.fetch", "+refs/heads/*:refs/remotes/origin/cache/*")
			commit(t, app, "forked")
			importTestGit(t, app, "update-ref", "refs/remotes/origin/cache/main", "HEAD")
			importTestGit(t, app, "config", "branch.topic.remote", "origin")
			importTestGit(t, app, "config", "branch.topic.merge", "refs/heads/cache/main")
			commit(t, app, "local")
		}},
		{name: "remote HEAD naming another remote's ref", live: "offline", base: "origin/main", push: "refs/remotes/origin/main:refs/heads/main", prepare: func(t *testing.T, app string) {
			importTestGit(t, app, "remote", "add", "fork", "https://github.com/fork/app.git")
			commit(t, app, "forked")
			importTestGit(t, app, "update-ref", "refs/remotes/fork/main", "HEAD")
			importTestGit(t, app, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/fork/main")
			commit(t, app, "local")
		}},
		{name: "remote HEAD naming a ref of a remote named inside origin", live: "offline", base: "origin/main", push: "refs/remotes/origin/main:refs/heads/main", prepare: func(t *testing.T, app string) {
			addNestedRemote(t, app, "origin/fork")
			commit(t, app, "forked")
			importTestGit(t, app, "update-ref", "refs/remotes/origin/fork/main", "HEAD")
			importTestGit(t, app, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/fork/main")
			commit(t, app, "local")
		}},
		{name: "remote HEAD naming a local branch", live: "offline", base: "origin/main", push: "refs/remotes/origin/main:refs/heads/main", prepare: func(t *testing.T, app string) {
			commit(t, app, "forked")
			importTestGit(t, app, "branch", "forked")
			importTestGit(t, app, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/heads/forked")
			commit(t, app, "local")
		}},
		{name: "remote HEAD a fork's refspec writes", live: "offline", base: "origin/main", push: "refs/remotes/origin/main:refs/heads/main", prepare: func(t *testing.T, app string) {
			importTestGit(t, app, "remote", "add", "fork", "https://github.com/fork/app.git")
			importTestGit(t, app, "config", "remote.fork.fetch", "+HEAD:refs/remotes/origin/HEAD")
			commit(t, app, "forked")
			importTestGit(t, app, "update-ref", "refs/remotes/origin/HEAD", "HEAD")
			commit(t, app, "local")
		}},
		// A configured refspec that does not fetch the ref decides over its
		// name, here a single branch and an excluded pattern.
		{name: "remote HEAD naming a ref a single-branch refspec does not fetch", live: "offline", base: "origin/main", push: "refs/remotes/origin/main:refs/heads/main", prepare: func(t *testing.T, app string) {
			importTestGit(t, app, "config", "remote.origin.fetch", "+refs/heads/main:refs/remotes/origin/main")
			commit(t, app, "forked")
			importTestGit(t, app, "update-ref", "refs/remotes/origin/stale", "HEAD")
			importTestGit(t, app, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/stale")
			commit(t, app, "local")
		}},
		{name: "remote HEAD naming a ref a negative refspec excludes", live: "offline", base: "origin/main", push: "refs/remotes/origin/main:refs/heads/main", prepare: func(t *testing.T, app string) {
			importTestGit(t, app, "config", "--add", "remote.origin.fetch", "^refs/heads/excluded/*")
			commit(t, app, "forked")
			importTestGit(t, app, "update-ref", "refs/remotes/origin/excluded/main", "HEAD")
			importTestGit(t, app, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/excluded/main")
			commit(t, app, "local")
		}},
		// Neither remote has a fetch refspec, and both names cover the ref.
		{name: "remote HEAD naming a ref of a remote named inside origin, neither with a fetch refspec", live: "offline", refusal: "fetch it first with a refspec that maps its branches", prepare: func(t *testing.T, app string) {
			importTestGit(t, app, "config", "--unset-all", "remote.origin.fetch")
			importTestGit(t, app, "config", "remote.origin/fork.url", "https://github.com/fork/app.git")
			commit(t, app, "forked")
			importTestGit(t, app, "update-ref", "refs/remotes/origin/fork/main", "HEAD")
			importTestGit(t, app, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/fork/main")
			commit(t, app, "local")
		}},
		// A clone does not fetch pull requests, whether origin keeps them in a
		// namespace of their own or among its branches.
		{name: "upstream on a pull request fetched into its own namespace", live: "offline", base: "origin/main", push: "refs/remotes/origin/main:refs/heads/main", prepare: func(t *testing.T, app string) {
			importTestGit(t, app, "config", "--add", "remote.origin.fetch", "+refs/pull/*/head:refs/remotes/reviews/*")
			commit(t, app, "reviewed")
			importTestGit(t, app, "update-ref", "refs/remotes/reviews/1", "HEAD")
			importTestGit(t, app, "config", "branch.topic.remote", "origin")
			importTestGit(t, app, "config", "branch.topic.merge", "refs/pull/1/head")
			commit(t, app, "local")
		}},
		{name: "upstream on a pull request fetched among origin's branches", live: "offline", base: "origin/main", push: "refs/remotes/origin/main:refs/heads/main", prepare: func(t *testing.T, app string) {
			importTestGit(t, app, "config", "--add", "remote.origin.fetch", "+refs/pull/*/head:refs/remotes/origin/pr/*")
			commit(t, app, "reviewed")
			importTestGit(t, app, "update-ref", "refs/remotes/origin/pr/1", "HEAD")
			importTestGit(t, app, "config", "branch.topic.remote", "origin")
			importTestGit(t, app, "config", "branch.topic.merge", "refs/pull/1/head")
			commit(t, app, "local")
		}},
		// A shorthand can name a pull request's ref, which a clone does not
		// fetch.
		{name: "upstream on a pull request fetched by a shorthand refspec", live: "offline", base: "origin/main", push: "refs/remotes/origin/main:refs/heads/main", prepare: func(t *testing.T, app string) {
			importTestGit(t, app, "config", "--add", "remote.origin.fetch", "+pull/1/head:refs/remotes/reviews/1")
			commit(t, app, "reviewed")
			importTestGit(t, app, "update-ref", "refs/remotes/reviews/1", "HEAD")
			importTestGit(t, app, "config", "branch.topic.remote", "origin")
			importTestGit(t, app, "config", "branch.topic.merge", "pull/1/head")
			importTestGit(t, app, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main")
			commit(t, app, "local")
		}},
		// Two of origin's refspecs write its HEAD, so the fallback cannot use
		// it, and the remote's HEAD is taken as before.
		{name: "remote HEAD fetched by itself beside the default refspec", live: "offline", base: "origin/HEAD", push: "refs/remotes/origin/HEAD:refs/heads/main", prepare: func(t *testing.T, app string) {
			importTestGit(t, app, "config", "--add", "remote.origin.fetch", "+HEAD:refs/remotes/origin/HEAD")
			importTestGit(t, app, "update-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main")
			importTestGit(t, app, "update-ref", "-d", "refs/remotes/origin/main")
			commit(t, app, "local")
		}},
		// origin's only branch shares no history with HEAD, which descends
		// from origin's HEAD.
		{name: "remote HEAD fetched by itself beside an unrelated branch", live: "offline", base: "origin/HEAD", push: "refs/remotes/origin/HEAD:refs/heads/main", prepare: func(t *testing.T, app string) {
			importTestGit(t, app, "config", "--add", "remote.origin.fetch", "+HEAD:refs/remotes/origin/HEAD")
			importTestGit(t, app, "update-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main")
			importTestGit(t, app, "update-ref", "-d", "refs/remotes/origin/main")
			importTestGit(t, app, "switch", "-q", "--orphan", "pages")
			commit(t, app, "pages")
			importTestGit(t, app, "update-ref", "refs/remotes/origin/pages", "HEAD")
			importTestGit(t, app, "switch", "-q", "topic")
			commit(t, app, "local")
		}},
		// origin's branch pages shares no history with topic, which tracks it.
		{name: "upstream on an unrelated branch", live: "offline", base: "origin/main", push: "refs/remotes/origin/main:refs/heads/main", prepare: func(t *testing.T, app string) {
			importTestGit(t, app, "config", "remote.origin.fetch", "+refs/heads/main:refs/remotes/origin/main")
			importTestGit(t, app, "config", "--add", "remote.origin.fetch", "+refs/heads/pages:refs/remotes/cache/pages")
			importTestGit(t, app, "switch", "-q", "--orphan", "pages")
			commit(t, app, "pages")
			importTestGit(t, app, "update-ref", "refs/remotes/cache/pages", "HEAD")
			importTestGit(t, app, "switch", "-q", "topic")
			importTestGit(t, app, "config", "branch.topic.remote", "origin")
			importTestGit(t, app, "config", "branch.topic.merge", "refs/heads/pages")
			commit(t, app, "local")
		}},
		// origin's HEAD names a ref outside refs/remotes/origin/ that origin
		// fetches by a shorthand refspec, the only ref it fetches.
		{name: "remote HEAD naming a ref origin fetches into another namespace", live: "offline", base: "refs/remotes/cache/main", push: "refs/remotes/cache/main:refs/heads/main", prepare: func(t *testing.T, app string) {
			importTestGit(t, app, "config", "remote.origin.fetch", "+main:refs/remotes/cache/main")
			importTestGit(t, app, "update-ref", "refs/remotes/cache/main", "refs/remotes/origin/main")
			importTestGit(t, app, "update-ref", "-d", "refs/remotes/origin/main")
			importTestGit(t, app, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/cache/main")
			commit(t, app, "local")
		}},
		// The upstream's cached commit shares no history with HEAD and is gone
		// from the source, whose main the live check finds instead.
		{name: "upstream whose cached commit is unrelated and gone", base: "main", push: "refs/heads/main:refs/heads/main", prepare: func(t *testing.T, app string) {
			importTestGit(t, app, "switch", "-q", "--orphan", "pages")
			commit(t, app, "pages")
			importTestGit(t, app, "update-ref", "refs/remotes/origin/main", "HEAD")
			importTestGit(t, app, "switch", "-q", "topic")
			importTestGit(t, app, "config", "branch.topic.remote", "origin")
			importTestGit(t, app, "config", "branch.topic.merge", "refs/heads/main")
			commit(t, app, "local")
		}},
		// topic tracks origin's pages, which shares no history with it, so
		// the nearest related ref, origin/main, is the base.
		{name: "upstream on an unrelated branch of the source", live: "offline", base: "origin/main", prepare: unrelatedUpstream(commit, false)},
		{name: "upstream on an unrelated branch of the source, checked live", base: "origin/main", prepare: unrelatedUpstream(commit, false)},
		// No local ref shares history with topic; the source's main does,
		// and its unrelated pages also holds the cached upstream.
		{name: "upstream on an unrelated branch the source still has", base: "main", push: "refs/live/*:refs/heads/*", prepare: func(t *testing.T, app string) {
			unrelatedUpstream(commit, true)(t, app)
			importTestGit(t, app, "update-ref", "refs/live/main", "main")
			importTestGit(t, app, "update-ref", "refs/live/pages", "refs/remotes/origin/pages")
		}},
		{name: "upstream on an unrelated branch and no related ref", live: "offline", refusal: "to check refs/remotes/origin/pages, which shares no history with HEAD; import it again when the source can be reached, or fetch a branch that shares history with HEAD first", prepare: unrelatedUpstream(commit, true)},
		{name: "upstream on an unrelated branch and no related branch at the source", live: "online", refusal: "shares no history with the branches and tags", prepare: unrelatedUpstream(commit, true)},
		// origin's HEAD names pages, which shares no history with topic; dev
		// is the nearest related ref.
		{name: "remote HEAD naming an unrelated branch", live: "offline", base: "origin/dev", prepare: unrelatedRemoteHead(commit)},
		{name: "remote HEAD naming an unrelated branch, checked live", base: "origin/dev", prepare: unrelatedRemoteHead(commit)},
		{name: "detached beside a remote HEAD naming an unrelated branch", live: "offline", base: "origin/dev", prepare: func(t *testing.T, app string) {
			unrelatedRemoteHead(commit)(t, app)
			importTestGit(t, app, "switch", "-q", "--detach")
		}},
		// topic itself descends from origin's orphan pages, its upstream.
		{name: "upstream on an orphan branch HEAD descends from", base: "origin/pages", prepare: func(t *testing.T, app string) {
			importTestGit(t, app, "switch", "-q", "--orphan", "pages")
			commit(t, app, "pages")
			importTestGit(t, app, "update-ref", "refs/remotes/origin/pages", "HEAD")
			importTestGit(t, app, "branch", "-f", "topic", "HEAD")
			importTestGit(t, app, "switch", "-q", "topic")
			importTestGit(t, app, "branch", "--set-upstream-to", "origin/pages")
			commit(t, app, "local")
		}},
		// A branch with no commit has no history to share, so its upstream
		// is the base whatever its history.
		{name: "branch with no commit tracking an orphan branch", live: "offline", base: "origin/pages", prepare: func(t *testing.T, app string) {
			unrelatedUpstream(commit, false)(t, app)
			importTestGit(t, app, "update-ref", "-d", "refs/heads/topic")
		}},
		// A fork's refspec writes the upstream, so origin's HEAD, fetched by
		// itself, is the base.
		{name: "remote HEAD fetched by itself beside an upstream a fork writes", live: "offline", base: "origin/HEAD", push: "refs/remotes/origin/HEAD:refs/heads/main", prepare: func(t *testing.T, app string) {
			importTestGit(t, app, "config", "remote.origin.fetch", "+HEAD:refs/remotes/origin/HEAD")
			importTestGit(t, app, "config", "--add", "remote.origin.fetch", "+refs/heads/cache/*:refs/remotes/origin/cache/*")
			importTestGit(t, app, "update-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main")
			importTestGit(t, app, "update-ref", "-d", "refs/remotes/origin/main")
			importTestGit(t, app, "remote", "add", "fork", "https://github.com/fork/app.git")
			importTestGit(t, app, "config", "remote.fork.fetch", "+refs/heads/*:refs/remotes/origin/cache/*")
			commit(t, app, "forked")
			importTestGit(t, app, "update-ref", "refs/remotes/origin/cache/main", "HEAD")
			importTestGit(t, app, "config", "branch.topic.remote", "origin")
			importTestGit(t, app, "config", "branch.topic.merge", "refs/heads/cache/main")
			commit(t, app, "local")
		}},
		// The upstream and the remote's HEAD are taken over a closer ref.
		{name: "upstream on origin", live: "offline", base: "origin/main", prepare: func(t *testing.T, app string) {
			commit(t, app, "feature1")
			importTestGit(t, app, "update-ref", "refs/remotes/origin/feature", "HEAD")
			importTestGit(t, app, "branch", "--set-upstream-to", "origin/main")
			commit(t, app, "local")
		}},
		{name: "upstream on a selected remote whose name holds a slash", live: "offline", base: "origin/team/main", push: "refs/remotes/origin/team/*:refs/heads/*", prepare: func(t *testing.T, app string) {
			// Configured by hand: Git refuses a remote's name inside another's.
			importTestGit(t, app, "config", "--rename-section", "remote.origin", "remote.origin/team")
			importTestGit(t, app, "config", "remote.origin/team.fetch", "+refs/heads/*:refs/remotes/origin/team/*")
			importTestGit(t, app, "update-ref", "refs/remotes/origin/team/main", "refs/remotes/origin/main")
			importTestGit(t, app, "update-ref", "-d", "refs/remotes/origin/main")
			importTestGit(t, app, "config", "branch.main.remote", "origin/team")
			commit(t, app, "feature1")
			importTestGit(t, app, "update-ref", "refs/remotes/origin/team/feature", "HEAD")
			importTestGit(t, app, "branch", "--set-upstream-to", "origin/team/main")
			commit(t, app, "local")
		}},
		{name: "remote HEAD naming its own branch", live: "offline", base: "origin/main", prepare: func(t *testing.T, app string) {
			commit(t, app, "feature1")
			importTestGit(t, app, "update-ref", "refs/remotes/origin/feature", "HEAD")
			importTestGit(t, app, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main")
			commit(t, app, "local")
		}},
		// With no fetch refspec, origin's refs are origin's by name, as
		// before.
		{name: "remote HEAD of a remote without a fetch refspec", live: "offline", base: "origin/main", push: "refs/remotes/origin/main:refs/heads/main", prepare: func(t *testing.T, app string) {
			importTestGit(t, app, "config", "--unset-all", "remote.origin.fetch")
			commit(t, app, "feature1")
			importTestGit(t, app, "update-ref", "refs/remotes/origin/feature", "HEAD")
			importTestGit(t, app, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main")
			commit(t, app, "local")
		}},
		{name: "remote HEAD naming a missing ref", live: "offline", base: "origin/feature", prepare: func(t *testing.T, app string) {
			commit(t, app, "feature1")
			importTestGit(t, app, "update-ref", "refs/remotes/origin/feature", "HEAD")
			importTestGit(t, app, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/gone")
			commit(t, app, "local")
		}},
		{name: "upstream on a local branch", live: "offline", github: true, base: "origin/main", prepare: func(t *testing.T, app string) {
			commit(t, app, "feature1")
			importTestGit(t, app, "update-ref", "refs/remotes/origin/feature", "HEAD")
			importTestGit(t, app, "branch", "--set-upstream-to", "main")
			importTestGit(t, app, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main")
			commit(t, app, "local")
		}},
		// The remote's HEAD, fetched directly, is the only tracking ref.
		{name: "remote HEAD fetched by itself", base: "origin/HEAD", push: "refs/remotes/origin/HEAD:refs/heads/main", prepare: func(t *testing.T, app string) {
			importTestGit(t, app, "config", "remote.origin.fetch", "+HEAD:refs/remotes/origin/HEAD")
			importTestGit(t, app, "update-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main")
			importTestGit(t, app, "update-ref", "-d", "refs/remotes/origin/main")
			commit(t, app, "local")
		}},
		// A shorthand refspec names its source without refs/heads/; the
		// remote's HEAD finds the ref by name as before.
		{name: "remote HEAD naming a branch fetched by a shorthand refspec", base: "origin/main", push: "refs/remotes/origin/main:refs/heads/main", prepare: func(t *testing.T, app string) {
			importTestGit(t, app, "config", "remote.origin.fetch", "+main:refs/remotes/origin/main")
			importTestGit(t, app, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main")
			commit(t, app, "local")
		}},
		// Git allows any whitespace but an ASCII space in a ref name, here a
		// no-break space inside the name and at its end.
		{name: "closer ref whose name holds a no-break space", base: "origin/feat\u00a0ure\u00a0", prepare: func(t *testing.T, app string) {
			commit(t, app, "feature1")
			importTestGit(t, app, "update-ref", "refs/remotes/origin/feat\u00a0ure\u00a0", "HEAD")
			commit(t, app, "local")
		}},
		// When no local ref gives a base, the live source still can; offline,
		// the import refuses with the local reason.
		{name: "unrelated history", live: "offline", refusal: "shares no history with the remote-tracking refs", prepare: func(t *testing.T, app string) {
			importTestGit(t, app, "switch", "-q", "--orphan", "pages")
			commit(t, app, "local")
		}},
		{name: "unrelated history, checked live", live: "online", refusal: "shares no history with the branches and tags", prepare: func(t *testing.T, app string) {
			importTestGit(t, app, "switch", "-q", "--orphan", "pages")
			commit(t, app, "local")
		}},
		{name: "no remote-tracking refs", live: "offline", push: "refs/heads/main:refs/heads/main", refusal: "fetch it first with a refspec that maps its branches, such as +refs/heads/*:refs/remotes/origin/*", prepare: func(t *testing.T, app string) {
			importTestGit(t, app, "update-ref", "-d", "refs/remotes/origin/main")
			commit(t, app, "local")
		}},
		{name: "no remote-tracking refs, checked live", base: "main", push: "refs/heads/main:refs/heads/main", prepare: func(t *testing.T, app string) {
			importTestGit(t, app, "update-ref", "-d", "refs/remotes/origin/main")
			commit(t, app, "local")
		}},
		// The checkout has no commit that it knows the source to have.
		{name: "branch with no commit and no remote-tracking refs, checked live", live: "online", push: "refs/heads/main:refs/heads/main", refusal: "fetch it first with a refspec that maps its branches", prepare: func(t *testing.T, app string) {
			importTestGit(t, app, "update-ref", "-d", "refs/remotes/origin/main")
			importTestGit(t, app, "switch", "-q", "--orphan", "pages")
		}},
		// origin's main was force-pushed with unrelated history since the last
		// fetch, and the source's main is the original again.
		{name: "remote-tracking refs force-pushed to unrelated history", live: "offline", refusal: "shares no history with the remote-tracking refs", prepare: forcePushedTrackingRef(commit)},
		{name: "remote-tracking refs force-pushed to unrelated history, checked live", base: "main", push: "refs/heads/main:refs/heads/main", prepare: forcePushedTrackingRef(commit)},
		{name: "refs that a fork's refspec also writes, checked live", base: "main", push: "refs/heads/main:refs/heads/main", prepare: func(t *testing.T, app string) {
			importTestGit(t, app, "remote", "add", "fork", "https://github.com/fork/app.git")
			importTestGit(t, app, "config", "remote.fork.fetch", "+refs/heads/*:refs/remotes/origin/*")
			commit(t, app, "forked")
			importTestGit(t, app, "update-ref", "refs/remotes/origin/main", "HEAD")
			commit(t, app, "local")
		}},
		{name: "no remote of the source", refusal: "has no remote that fetches its selected network source", prepare: func(t *testing.T, app string) {
			importTestGit(t, app, "remote", "set-url", "origin", "https://github.com/other/app.git")
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			directory := t.TempDir()
			app := filepath.Join(directory, "app checkout")
			importTestInitializeRepository(t, app, "app")
			importTestGit(t, app, "switch", "-q", "--no-track", "-c", "topic")
			if test.prepare != nil {
				test.prepare(t, app)
			} else {
				commit(t, app, "published")
				if strings.HasPrefix(test.live, "unborn") {
					// Sort before main if both commits have the same timestamp.
					importTestGit(t, app, "update-ref", "refs/remotes/origin/a-topic", "HEAD")
					importTestGit(t, app, "switch", "--orphan", "pages")
				} else {
					importTestGit(t, app, "update-ref", "refs/remotes/origin/topic", "HEAD")
					if test.live == "upstream" {
						importTestGit(t, app, "branch", "--set-upstream-to", "origin/topic")
					}
					commit(t, app, "private")
				}
			}
			if test.refusal != "" && test.live == "" {
				_, unverifiable, err := importDeltaBase(app, "https://github.com/example/app.git")
				if err == nil {
					err = unverifiable
				}
				importTestErrorContains(t, err, test.refusal, "")
				return
			}
			importTestWrite(t, filepath.Join(app, "edited"), "staged")
			importTestGit(t, app, "add", "edited")
			importTestWrite(t, filepath.Join(app, "edited"), "unstaged")
			importTestWrite(t, filepath.Join(app, "untracked"), "new")
			// The clone a workspace restores into has the remote's branches.
			origin := filepath.Join(directory, "origin.git")
			importTestGit(t, directory, "init", "-q", "--bare", "-b", "main", origin)
			importTestGit(t, app, "push", "-q", origin, cmp.Or(test.push, "refs/remotes/origin/*:refs/heads/*"))

			transport := importTransport{server: origin, failFetch: test.live == "fail-fetch"}
			switch test.live {
			case "advance", "filtered", "unborn-advance", "unborn-main-advance", "fail-fetch", "rewrite", "unrelated":
				other := filepath.Join(directory, "other")
				importTestGit(t, directory, "clone", "-q", origin, other)
				branch := "topic"
				if test.live == "unborn-advance" {
					branch = "a-topic"
				}
				if test.live == "unborn-main-advance" {
					branch = "main"
					importTestGit(t, origin, "update-ref", "-d", "refs/heads/a-topic")
				}
				start := "origin/" + branch
				if test.live == "rewrite" {
					start = "main"
				}
				importTestGit(t, other, "switch", "--detach", start)
				if test.live == "unrelated" {
					importTestGit(t, other, "switch", "--orphan", "new")
					importTestGit(t, origin, "update-ref", "-d", "refs/heads/main")
				}
				importTestWrite(t, filepath.Join(other, "server-only"), "server-only")
				importTestGit(t, other, "add", "server-only")
				importTestGit(t, other, "-c", "user.name=Test", "-c", "user.email=test@example.org", "commit", "-qm", "server")
				importTestGit(t, other, "push", "-qf", "origin", "HEAD:refs/heads/"+branch)
				if test.live == "filtered" || test.live == "advance" {
					filtered := test.live == "filtered"
					if filtered {
						importTestGit(t, origin, "config", "uploadpack.allowFilter", "true")
					}
					objects := importTestGitOutput(t, other, "rev-parse", "HEAD^{tree}", "HEAD:server-only")
					transport.inspectFetch = func(scratch string) error {
						result, err := gitOutput(scratch, nil, "cat-file", "--batch-all-objects", "--batch-check=%(objectname)")
						if err != nil {
							return err
						}
						for _, oid := range strings.Fields(objects) {
							if strings.Contains(result, oid) == filtered {
								return fmt.Errorf("filtered=%v: unexpected presence or absence of server-only object %s", filtered, oid)
							}
						}
						return nil
					}
				}
			case "unborn":
				importTestGit(t, origin, "update-ref", "-d", "refs/heads/a-topic")
			case "delete", "upstream", "tag":
				if test.live == "tag" {
					importTestGit(t, origin, "-c", "user.name=Test", "-c", "user.email=test@example.org", "tag", "-am", "published", "release", "topic")
				}
				importTestGit(t, origin, "update-ref", "-d", "refs/heads/topic")
			case "offline":
				transport.server = filepath.Join(directory, "missing")
			}
			config := core.DefaultConfig()
			config.Bundles = map[string]core.ProjectBundle{"app": {
				PrimaryRepo:  "app",
				Repositories: []core.ProjectRepository{{ID: "app", Local: &app, Destination: "app"}},
			}}
			if test.github {
				source := "https://github.com/example/app.git"
				config.Bundles["app"].Repositories[0] = core.ProjectRepository{ID: "app", Github: &source, Destination: "app"}
			}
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
				NetworkGit:       transport,
				ArchiveDirectory: filepath.Join(directory, "archives"),
			}, nil)
			if test.refusal != "" {
				importTestErrorContains(t, err, test.refusal, "")
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if test.live == "offline" || test.live == "fail-fetch" {
				if len(imported.UnverifiedSources) != 1 {
					t.Fatalf("got unverified sources %v", imported.UnverifiedSources)
				}
				importTestEqual(t, imported.UnverifiedSources[0], UnverifiedImportSource{RepositoryID: "app", Source: "https://github.com/example/app.git"})
			} else if len(imported.UnverifiedSources) != 0 {
				t.Fatalf("unexpected unverified sources: %v", imported.UnverifiedSources)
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

			workspace := filepath.Join(directory, "workspace")
			restored := filepath.Join(workspace, "app")
			importTestGit(t, directory, "clone", "--no-local", "-q", origin, restored)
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
			if _, upstream, err := gitOptionalText(app, "config", "branch.topic.merge"); err != nil {
				t.Fatal(err)
			} else if upstream {
				importTestGit(t, app, "branch", "--unset-upstream", "topic")
			}
			importTestEqual(t, look(restored), look(app))
		})
	}
}

// unrelatedUpstream makes origin's pages an orphan branch and topic track it.
// origin/main, which shares history with topic, stays unless unrelatedOnly.
func unrelatedUpstream(commit func(*testing.T, string, string), unrelatedOnly bool) func(*testing.T, string) {
	return func(t *testing.T, app string) {
		importTestGit(t, app, "switch", "-q", "--orphan", "pages")
		commit(t, app, "pages")
		importTestGit(t, app, "update-ref", "refs/remotes/origin/pages", "HEAD")
		importTestGit(t, app, "switch", "-q", "topic")
		importTestGit(t, app, "branch", "--set-upstream-to", "origin/pages")
		if unrelatedOnly {
			importTestGit(t, app, "update-ref", "-d", "refs/remotes/origin/main")
		}
		commit(t, app, "local")
	}
}

// forcePushedTrackingRef points origin/main at an orphan commit, the only
// remote-tracking ref, and leaves main where origin's main was.
func forcePushedTrackingRef(commit func(*testing.T, string, string)) func(*testing.T, string) {
	return func(t *testing.T, app string) {
		importTestGit(t, app, "switch", "-q", "--orphan", "rewritten")
		commit(t, app, "rewritten")
		importTestGit(t, app, "update-ref", "refs/remotes/origin/main", "HEAD")
		importTestGit(t, app, "switch", "-q", "topic")
		importTestGit(t, app, "branch", "-q", "-D", "rewritten")
		commit(t, app, "local")
	}
}

// unrelatedRemoteHead points origin's HEAD at an orphan pages and leaves
// origin/dev, ahead of origin/main, as topic's nearest related ref.
func unrelatedRemoteHead(commit func(*testing.T, string, string)) func(*testing.T, string) {
	return func(t *testing.T, app string) {
		importTestGit(t, app, "switch", "-q", "--orphan", "pages")
		commit(t, app, "pages")
		importTestGit(t, app, "update-ref", "refs/remotes/origin/pages", "HEAD")
		importTestGit(t, app, "switch", "-q", "topic")
		importTestGit(t, app, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/pages")
		commit(t, app, "dev1")
		importTestGit(t, app, "update-ref", "refs/remotes/origin/dev", "HEAD")
		commit(t, app, "local")
	}
}

func TestLiveImportBaseCancellation(t *testing.T) {
	app := t.TempDir()
	importTestInitializeRepository(t, app, "app")
	var cancelled atomic.Bool
	cancelled.Store(true)
	_, err := liveImportBase(app, "https://github.com/example/app.git", strings.TrimSpace(importTestGitOutput(t, app, "rev-parse", "HEAD")), core.NewCancellableProcessExecutor(&cancelled))
	if err != errImportCancelled {
		t.Fatalf("got %v, want %v", err, errImportCancelled)
	}
}

func TestLiveImportBaseInShallowCheckout(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	source := filepath.Join(dir, "source")
	importTestInitializeRepository(t, source, "app")
	importTestGit(t, source, "commit", "--allow-empty", "-qm", "tip")
	app := filepath.Join(dir, "shallow checkout")
	importTestGit(t, dir, "clone", "--depth=1", "--no-local", source, app)
	tip := strings.TrimSpace(importTestGitOutput(t, app, "rev-parse", "HEAD"))
	importTestGit(t, app, "-c", "user.name=Test", "-c", "user.email=test@example.org", "commit", "--allow-empty", "-qm", "stale")
	stale := strings.TrimSpace(importTestGitOutput(t, app, "rev-parse", "HEAD"))
	base, err := liveImportBase(app, "https://github.com/example/app.git", stale, importTransport{server: source})
	if err != nil {
		t.Fatal(err)
	}
	importTestEqual(t, base, tip)
}

// addNestedRemote configures a remote of the fork whose name is inside another
// remote's, or holds one. Newer Git refuses to add it, but still reads one that
// an older Git added.
func addNestedRemote(t *testing.T, app, name string) {
	t.Helper()
	importTestGit(t, app, "config", "remote."+name+".url", "https://github.com/fork/app.git")
	importTestGit(t, app, "config", "remote."+name+".fetch", "+refs/heads/*:refs/remotes/"+name+"/*")
}
