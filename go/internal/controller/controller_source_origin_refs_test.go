package controller

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// The source checkouts below hold origin's branches where origin's fetch
// refspecs put them, and refs of a remote named origin/fork under
// `refs/remotes/origin/` (#2894).

var sourceOriginIdentity = []string{"-c", "user.name=Hel Tests", "-c", "user.email=hel@example.invalid"}

// sourceOriginUpstream is a repository with branches master and feature.
func sourceOriginUpstream(t *testing.T) string {
	upstream := CommittedRepository(t)
	store.TestGit(upstream, []string{"branch", "feature"})
	store.TestGit(upstream, append(sourceOriginIdentity, "commit", "-q", "--allow-empty", "-m", "feature work", "--", "."))
	store.TestGit(upstream, []string{"update-ref", "refs/heads/feature", "HEAD"})
	store.TestGit(upstream, []string{"reset", "-q", "--hard", "HEAD~"})
	return upstream
}

// sourceOriginCheckout clones upstream with clone's extra arguments and runs
// setup in the clone.
func sourceOriginCheckout(t *testing.T, upstream string, clone []string, setup [][]string) string {
	source := filepath.Join(t.TempDir(), "source")
	store.TestGit(upstream, append(append([]string{"clone", "-q"}, clone...), upstream, source))
	for _, args := range setup {
		store.TestGit(source, args)
	}
	return source
}

var (
	customNamespaceOnly = [][]string{
		{"config", "--replace-all", "remote.origin.fetch", "+refs/heads/*:refs/remotes/custom/*"},
		{"fetch", "-q", "origin"},
	}
	cacheNamespaceOnly = [][]string{
		{"symbolic-ref", "--delete", "refs/remotes/origin/HEAD"},
		{"update-ref", "-d", "refs/remotes/origin/master"},
		{"update-ref", "-d", "refs/remotes/origin/feature"},
		{"config", "--replace-all", "remote.origin.fetch", "+refs/heads/*:refs/remotes/cache/*"},
		{"fetch", "-q", "origin"},
	}
	// Only refs under refs/remotes/ track a remote: a commit moves a
	// branch, `git tag -f` a tag.
	outsideRemotesOnly = [][]string{
		{"symbolic-ref", "--delete", "refs/remotes/origin/HEAD"},
		{"update-ref", "-d", "refs/remotes/origin/master"},
		{"update-ref", "-d", "refs/remotes/origin/feature"},
		{"config", "--replace-all", "remote.origin.fetch", "+refs/heads/*:refs/cache/origin/*"},
		{"fetch", "-q", "origin"},
	}
	goneUnderTwoNames = [][]string{
		{"config", "--add", "remote.origin.fetch", "+refs/heads/*:refs/remotes/cache/*"},
		{"update-ref", "refs/remotes/cache/gone", "HEAD"},
		append(sourceOriginIdentity, "commit", "-q", "--allow-empty", "-m", "gone"),
		{"update-ref", "refs/remotes/origin/gone", "HEAD"},
		{"symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/gone"},
	}
	forkUnderOrigin = [][]string{
		{"remote", "add", "origin/fork", "."},
		{"config", "--replace-all", "remote.origin/fork.fetch", "+refs/heads/*:refs/remotes/origin/fork/*"},
		{"fetch", "-q", "origin/fork"},
	}
)

func managedCloneStartingCommit(repository string, selected *string) (string, string, error) {
	return managedCloneStartingCommitWith(core.ProcessExecutor{}, repository, selected)
}

func managedCloneStartingCommitWith(executor core.CommandExecutor, repository string, selected *string) (string, string, error) {
	branch, start, err := managedCloneStartingBranch(executor, core.ManagedWorktreeTargetLocal{}, repository, selected, core.FixedGithubToken(nil))
	if err != nil {
		return "", "", err
	}
	return branch, store.TestGit(repository, []string{"rev-parse", "--verify", start + "^{commit}"}), nil
}

// beforePurposeExecutor runs before just ahead of the command with purpose.
type beforePurposeExecutor struct {
	core.ProcessExecutor
	purpose string
	before  func()
}

func (e beforePurposeExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	if command.Purpose == e.purpose {
		e.before()
	}
	return e.ProcessExecutor.Execute(command)
}

// unfetchableRefusal is the refusal for branch, which origin has and no
// fetch from origin brings into the source repository (#2997).
func unfetchableRefusal(branch string) string {
	ref := "\"refs/heads/" + branch + "\""
	return "cannot start from origin's branch " + ref + ": no fetch refspec of origin writes it to a remote-tracking ref that holds only that branch, so fetching will not bring it. `git config --show-origin --get-regexp '^remote[.].*[.]fetch$'` lists every remote's fetch refspecs and the file that sets each one. Change them so that a refspec of origin maps " + ref + ", written in full, to a ref under refs/remotes/ that no other refspec or remote writes and that no ^ refspec excludes, then try again; or select a local branch to start from"
}

func TestManagedCloneStartsFromOriginsBranchWhereOriginsRefspecsPutIt(t *testing.T) {
	upstream := sourceOriginUpstream(t)
	for _, test := range []struct {
		name     string
		clone    []string
		setup    [][]string
		selected *string
		branch   string
		// held is the source ref the start is taken from, when origin no
		// longer has the branch.
		held    string
		refusal string
		// unfetchable is a branch origin has that no fetch from origin
		// brings. After repair, a change of refspecs the refusal asks for,
		// the session starts from origin's branch.
		unfetchable string
		repair      [][]string
		// upstreamBranches are more branches origin has for this case.
		upstreamBranches []string
		// movedDefault is a new branch origin makes its default after the
		// session fetched and before it asks origin for its default.
		movedDefault string
	}{
		{
			// Git points origin/HEAD at refs/remotes/custom/master.
			name:   "a clone into a custom tracking namespace",
			clone:  []string{"-c", "remote.origin.fetch=+refs/heads/*:refs/remotes/custom/*"},
			branch: "master",
		},
		{
			// refs/remotes/origin/master stays as the clone left it.
			name:   "origin's refspec changed after the clone",
			setup:  append([][]string{{"symbolic-ref", "--delete", "refs/remotes/origin/HEAD"}}, customNamespaceOnly...),
			branch: "master",
		},
		{
			name: "a selected branch in a custom tracking namespace",
			setup: append([][]string{
				{"symbolic-ref", "--delete", "refs/remotes/origin/HEAD"},
				{"update-ref", "-d", "refs/remotes/origin/feature"},
			}, customNamespaceOnly...),
			selected: ctlStr("feature"),
			branch:   "feature",
		},
		{
			name:   "a second namespace under refs/remotes",
			setup:  cacheNamespaceOnly,
			branch: "master",
		},
		{
			name:     "a selected branch in a second namespace under refs/remotes",
			setup:    cacheNamespaceOnly,
			selected: ctlStr("feature"),
			branch:   "feature",
		},
		{
			name:        "a namespace outside refs/remotes",
			setup:       outsideRemotesOnly,
			unfetchable: "master",
			repair:      [][]string{{"config", "--add", "remote.origin.fetch", "+refs/heads/master:refs/remotes/origin/master"}},
		},
		{
			name:        "a selected branch in a namespace outside refs/remotes",
			setup:       outsideRemotesOnly,
			selected:    ctlStr("feature"),
			unfetchable: "feature",
			repair:      [][]string{{"config", "--add", "remote.origin.fetch", "+refs/heads/feature:refs/remotes/origin/feature"}},
		},
		{
			// A commit can move a local branch past origin's.
			name: "origin's branch fetched into a local branch",
			setup: [][]string{
				{"symbolic-ref", "--delete", "refs/remotes/origin/HEAD"},
				{"update-ref", "-d", "refs/remotes/origin/master"},
				{"config", "--replace-all", "remote.origin.fetch", "+refs/heads/feature:refs/remotes/origin/feature"},
				{"config", "--add", "remote.origin.fetch", "+refs/heads/master:refs/heads/upstream"},
			},
			unfetchable: "master",
			repair:      [][]string{{"config", "--add", "remote.origin.fetch", "+refs/heads/master:refs/remotes/origin/master"}},
		},
		{
			// A refspec added later keeps an older ref of branch gone,
			// which origin deleted, under a name that sorts first.
			name:   "origin's cached HEAD with a second, older ref of its branch",
			setup:  goneUnderTwoNames,
			branch: "gone",
			held:   "refs/remotes/origin/gone",
		},
		{
			name:     "a selected branch with a second, older ref",
			setup:    goneUnderTwoNames,
			selected: ctlStr("gone"),
			branch:   "gone",
			held:     "refs/remotes/origin/gone",
		},
		{
			// Only the remote named origin/fork has branch fork/master.
			name:     "a selected branch of a remote named origin/fork",
			setup:    forkUnderOrigin,
			selected: ctlStr("fork/master"),
			refusal:  "selected branch \"fork/master\" is unavailable in the source repository",
		},
		{
			name:             "a selected branch of origin's that a remote named origin/fork also writes",
			setup:            forkUnderOrigin,
			upstreamBranches: []string{"fork/master"},
			selected:         ctlStr("fork/master"),
			unfetchable:      "fork/master",
			repair:           [][]string{{"config", "--add", "remote.origin.fetch", "+refs/heads/fork/master:refs/remotes/upstream-fork/master"}},
		},
		{
			name:        "a selected branch a negative refspec excludes",
			setup:       [][]string{{"config", "--add", "remote.origin.fetch", "^refs/heads/feature"}},
			selected:    ctlStr("feature"),
			unfetchable: "feature",
			repair:      [][]string{{"config", "--fixed-value", "--unset", "remote.origin.fetch", "^refs/heads/feature"}},
		},
		{
			// The clone's refspec names feature only.
			name:        "origin's default branch in a single-branch clone of another",
			clone:       []string{"--single-branch", "--branch", "feature"},
			unfetchable: "master",
			repair:      [][]string{{"config", "--add", "remote.origin.fetch", "+refs/heads/master:refs/remotes/origin/master"}},
		},
		{
			name:        "a hand-made ref of a branch a single-branch clone leaves out",
			clone:       []string{"--single-branch"},
			setup:       [][]string{{"update-ref", "refs/remotes/origin/feature", "HEAD"}},
			selected:    ctlStr("feature"),
			unfetchable: "feature",
			repair:      [][]string{{"config", "--add", "remote.origin.fetch", "+refs/heads/feature:refs/remotes/origin/feature"}},
		},
		{
			// No refspec can bring a branch origin lacks.
			name:     "a selected branch origin does not have in a single-branch clone",
			clone:    []string{"--single-branch"},
			selected: ctlStr("featurr"),
			refusal:  "selected branch \"featurr\" is unavailable in the source repository",
		},
		{
			// The refusal names it only as data, never inside its command.
			name:             "a branch name a shell would substitute",
			clone:            []string{"--single-branch"},
			upstreamBranches: []string{"a$(id)"},
			selected:         ctlStr("a$(id)"),
			unfetchable:      "a$(id)",
			repair:           [][]string{{"config", "--add", "remote.origin.fetch", "+refs/heads/a$(id):refs/remotes/origin/a$(id)"}},
		},
		{
			name:     "a local branch of a branch a single-branch clone leaves out",
			clone:    []string{"--single-branch"},
			setup:    [][]string{{"branch", "feature"}},
			selected: ctlStr("feature"),
			branch:   "feature",
			held:     "refs/heads/feature",
		},
		{
			// Git may fetch tag master into it.
			name: "a shorthand fetch refspec",
			setup: [][]string{
				{"symbolic-ref", "--delete", "refs/remotes/origin/HEAD"},
				{"config", "--replace-all", "remote.origin.fetch", "+master:refs/remotes/origin/master"},
			},
			unfetchable: "master",
			repair:      [][]string{{"config", "--replace-all", "remote.origin.fetch", "+refs/heads/master:refs/remotes/origin/master"}},
		},
		{
			name: "a shorthand fetch refspec under heads/",
			setup: [][]string{
				{"symbolic-ref", "--delete", "refs/remotes/origin/HEAD"},
				{"config", "--replace-all", "remote.origin.fetch", "heads/master:refs/remotes/origin/master"},
			},
			unfetchable: "master",
			repair:      [][]string{{"config", "--replace-all", "remote.origin.fetch", "+refs/heads/master:refs/remotes/origin/master"}},
		},
		{
			name:     "a selected branch origin does not have",
			selected: ctlStr("missing"),
			refusal:  "selected branch \"missing\" is unavailable in the source repository",
		},
		{
			// Fetching again brings it.
			name:         "origin's default branch moved after the fetch",
			setup:        [][]string{{"symbolic-ref", "--delete", "refs/remotes/origin/HEAD"}},
			movedDefault: "moved",
			refusal:      "origin default branch \"moved\" is not in the source repository; fetch it before starting a session",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			for _, branch := range test.upstreamBranches {
				store.TestGit(upstream, []string{"branch", branch})
				t.Cleanup(func() { store.TestGit(upstream, []string{"branch", "-D", branch}) })
			}
			source := sourceOriginCheckout(t, upstream, test.clone, test.setup)
			// The starting commit is origin's, fetched as the session starts.
			store.TestGit(upstream, append(sourceOriginIdentity, "commit", "-q", "--allow-empty", "-m", "later"))
			store.TestGit(upstream, []string{"update-ref", "refs/heads/feature", "HEAD"})
			var executor core.CommandExecutor = core.ProcessExecutor{}
			if test.movedDefault != "" {
				executor = beforePurposeExecutor{purpose: "resolve remote default branch", before: func() {
					store.TestGit(upstream, []string{"branch", test.movedDefault})
					store.TestGit(upstream, []string{"symbolic-ref", "HEAD", "refs/heads/" + test.movedDefault})
				}}
				t.Cleanup(func() { store.TestGit(upstream, []string{"symbolic-ref", "HEAD", "refs/heads/master"}) })
			}
			branch, commit, err := managedCloneStartingCommitWith(executor, source, test.selected)
			if test.refusal != "" {
				requireErrorContains(t, err, test.refusal)
				return
			}
			if test.unfetchable != "" {
				requireErrorContains(t, err, unfetchableRefusal(test.unfetchable))
				if len(test.repair) == 0 {
					t.Fatal("no repair to follow the refusal with")
				}
				// The start fetches origin again.
				for _, args := range test.repair {
					store.TestGit(source, args)
				}
				test.branch = test.unfetchable
				branch, commit, err = managedCloneStartingCommit(source, test.selected)
			}
			requireNoError(t, err)
			var want string
			if test.held != "" {
				want = store.TestGit(source, []string{"rev-parse", test.held})
			} else {
				want = store.TestGit(upstream, []string{"rev-parse", "refs/heads/" + test.branch})
			}
			if branch != test.branch || commit != want {
				t.Fatalf("starting point = %s at %s, want %s at %s", branch, commit, test.branch, want)
			}
		})
	}
}

// A managed clone's origin is a plain `git remote add`, so it holds origin's
// branches under Git's names. The seed copies those the source holds there,
// never renaming another ref to such a name, and brings the starting commit
// whichever ref holds it.
func TestManagedCloneHoldsOnlyOriginsBranchesUnderTheirOwnNames(t *testing.T) {
	upstream := sourceOriginUpstream(t)
	for _, test := range []struct {
		name  string
		clone []string
		setup [][]string
		// selected is the branch the session starts from, or the source's
		// HEAD.
		selected *string
		// held are the branches the clone holds, at origin's commits.
		held []string
		// head is the branch the clone's origin/HEAD names, if any.
		head string
		// launch are more branches a session can start from.
		launch []string
	}{
		{
			// A ref to a tree is no branch.
			name:  "a remote named origin/fork",
			setup: append([][]string{{"update-ref", "refs/remotes/origin/tree", "HEAD^{tree}"}}, forkUnderOrigin...),
			held:  []string{"feature", "master"},
			head:  "master",
		},
		{
			name:  "origin's refspec changed after the clone",
			setup: append([][]string{{"update-ref", "refs/remotes/origin/retired", "HEAD"}}, customNamespaceOnly...),
		},
		{
			name:  "a namespace outside refs/remotes",
			setup: outsideRemotesOnly,
		},
		{
			// Only the alternate object store holds feature's commit.
			name:     "a branch only a second namespace holds, in a shared clone",
			clone:    []string{"--shared"},
			setup:    cacheNamespaceOnly,
			selected: ctlStr("feature"),
		},
		{
			// A ref of deleted branch topic stays beside topic/sub's.
			name: "branch names that cannot coexist under Git's refspec",
			setup: [][]string{
				{"config", "--replace-all", "remote.origin.fetch", "+refs/heads/*:refs/remotes/cache/*-snapshot"},
				{"fetch", "-q", "origin"},
				{"update-ref", "refs/remotes/cache/topic-snapshot", "HEAD"},
				{"update-ref", "refs/remotes/cache/topic/sub-snapshot", "HEAD"},
			},
			launch: []string{"master", "topic", "topic/sub"},
		},
		{
			// Git's refspec cannot write HEAD/topic beside origin/HEAD.
			name: "a branch named HEAD/topic in another namespace",
			setup: [][]string{
				{"config", "--add", "remote.origin.fetch", "+refs/heads/*:refs/remotes/cache/*"},
				{"fetch", "-q", "origin"},
				{"update-ref", "refs/remotes/cache/HEAD/topic", "HEAD"},
			},
			held:   []string{"feature", "master"},
			head:   "master",
			launch: []string{"HEAD/topic"},
		},
		{
			// The seed fetches each branch by its commit.
			name:  "refs the source hides from upload-pack",
			setup: [][]string{{"config", "uploadpack.hideRefs", "refs/remotes/"}},
			held:  []string{"feature", "master"},
			head:  "master",
		},
		{
			name:  "a custom namespace under origin's own name",
			clone: []string{"-c", "remote.origin.fetch=+refs/heads/*:refs/remotes/origin/mirror/*"},
			setup: [][]string{
				{"config", "--fixed-value", "--unset", "remote.origin.fetch", "+refs/heads/*:refs/remotes/origin/*"},
				{"update-ref", "-d", "refs/remotes/origin/master"},
				{"update-ref", "-d", "refs/remotes/origin/feature"},
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			source := sourceOriginCheckout(t, upstream, test.clone, test.setup)
			base := store.TestGit(source, []string{"rev-parse", "HEAD"})
			if test.selected != nil {
				var err error
				_, base, err = managedCloneStartingCommit(source, test.selected)
				requireNoError(t, err)
			}
			checkout := core.ManagedWorktree{
				Kind:                   core.ManagedCheckoutKindClone,
				SourceProjectDirectory: source,
				SourceRepository:       source,
				WorktreeRoot:           filepath.Join(source, ".mj/clones/origin-refs"),
				Branch:                 "session",
				Target:                 core.ManagedWorktreeTargetLocal{},
				BaseCommit:             &base,
			}
			requireNoError(t, createManagedClone(core.ProcessExecutor{}, &checkout, nil))
			clone := checkout.WorktreeRoot
			if got := store.TestGit(clone, []string{"rev-parse", "HEAD"}); got != base {
				t.Fatalf("clone starts at %s, want %s", got, base)
			}
			var want []string
			for _, branch := range test.held {
				want = append(want, "refs/remotes/origin/"+branch+" "+store.TestGit(upstream, []string{"rev-parse", branch}))
			}
			var got []string
			for _, line := range strings.Split(store.TestGit(clone, []string{"for-each-ref", "--format=%(refname) %(objectname)", "refs/remotes/"}), "\n") {
				if line != "" && !strings.HasPrefix(line, "refs/remotes/origin/HEAD ") {
					got = append(got, line)
				}
			}
			if !slices.Equal(got, want) {
				t.Fatalf("clone's remote refs:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
			}
			output := worktreeOriginHeadSymbolicRef(t, clone)
			head := strings.TrimPrefix(strings.TrimSpace(string(output.Stdout)), "refs/remotes/origin/")
			if head != test.head {
				t.Fatalf("clone's origin/HEAD names %q, want %q", head, test.head)
			}
			for _, branch := range test.launch {
				if _, _, err := managedCloneStartingCommit(source, &branch); err != nil {
					t.Fatalf("start from %s: %v", branch, err)
				}
			}
		})
	}
}

// Commits on another remote's refs under `refs/remotes/origin/`, or on
// origin's refs the refspecs no longer write, are not on origin.
func TestUnpushedCommitsAreTheCommitsOutsideOriginsBranches(t *testing.T) {
	upstream := sourceOriginUpstream(t)
	for _, test := range []struct {
		name  string
		setup [][]string
	}{
		{name: "a remote named origin/fork", setup: forkUnderOrigin},
		{name: "a second namespace under refs/remotes", setup: cacheNamespaceOnly},
		{
			// A commit can move a local branch past origin's.
			name: "origin's branch fetched into the local branch",
			setup: [][]string{
				{"update-ref", "-d", "refs/remotes/origin/master"},
				{"config", "--replace-all", "remote.origin.fetch", "+refs/heads/feature:refs/remotes/origin/feature"},
				{"config", "--add", "remote.origin.fetch", "+refs/heads/master:refs/heads/master"},
			},
		},
		{
			// refs/remotes/origin/master is origin's master, as a session
			// starts from it.
			name: "a second ref of origin's branch that holds the commits",
			setup: [][]string{
				{"config", "--add", "remote.origin.fetch", "+refs/heads/*:refs/remotes/cache/*"},
				{"update-ref", "refs/remotes/cache/master", "HEAD"},
			},
		},
		{
			name: "origin's refspec changed after the clone",
			setup: append([][]string{
				{"update-ref", "-d", "refs/remotes/origin/master"},
				{"update-ref", "-d", "refs/remotes/origin/feature"},
			}, customNamespaceOnly...),
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			source := sourceOriginCheckout(t, upstream, nil, nil)
			for _, message := range []string{"one", "two"} {
				store.TestGit(source, append(sourceOriginIdentity, "commit", "-q", "--allow-empty", "-m", message))
			}
			for _, args := range test.setup {
				store.TestGit(source, args)
			}
			count, err := unpushedCommitCount(core.ProcessExecutor{}, source)
			requireNoError(t, err)
			if count != 2 {
				t.Fatalf("unpushed commits = %d, want 2", count)
			}
		})
	}
}
