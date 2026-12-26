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
		{"config", "--replace-all", "remote.origin.fetch", "+refs/heads/*:refs/cache/origin/*"},
		{"fetch", "-q", "origin"},
	}
	forkUnderOrigin = [][]string{
		{"remote", "add", "origin/fork", "."},
		{"config", "--replace-all", "remote.origin/fork.fetch", "+refs/heads/*:refs/remotes/origin/fork/*"},
		{"fetch", "-q", "origin/fork"},
	}
)

func managedCloneStartingCommit(repository string, selected *string) (string, string, error) {
	branch, start, err := managedCloneStartingBranch(core.ProcessExecutor{}, core.ManagedWorktreeTargetLocal{}, repository, selected, nil)
	if err != nil {
		return "", "", err
	}
	return branch, store.TestGit(repository, []string{"rev-parse", "--verify", start + "^{commit}"}), nil
}

func TestManagedCloneStartsFromOriginsBranchWhereOriginsRefspecsPutIt(t *testing.T) {
	upstream := sourceOriginUpstream(t)
	for _, test := range []struct {
		name     string
		clone    []string
		setup    [][]string
		selected *string
		branch   string
		refusal  string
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
			name:   "a namespace outside refs/remotes",
			setup:  cacheNamespaceOnly,
			branch: "master",
		},
		{
			name:     "a selected branch in a namespace outside refs/remotes",
			setup:    cacheNamespaceOnly,
			selected: ctlStr("feature"),
			branch:   "feature",
		},
		{
			name: "an exact destination outside refs/remotes",
			setup: [][]string{
				{"symbolic-ref", "--delete", "refs/remotes/origin/HEAD"},
				{"config", "--replace-all", "remote.origin.fetch", "+refs/heads/master:refs/cache/origin/master"},
			},
			branch: "master",
		},
		{
			name:     "a selected branch of a remote named origin/fork",
			setup:    forkUnderOrigin,
			selected: ctlStr("fork/master"),
			refusal:  "selected branch \"fork/master\" is unavailable in the source repository",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			source := sourceOriginCheckout(t, upstream, test.clone, test.setup)
			// The starting commit is origin's, fetched as the session starts.
			store.TestGit(upstream, append(sourceOriginIdentity, "commit", "-q", "--allow-empty", "-m", "later"))
			store.TestGit(upstream, []string{"update-ref", "refs/heads/feature", "HEAD"})
			branch, commit, err := managedCloneStartingCommit(source, test.selected)
			if test.refusal != "" {
				requireErrorContains(t, err, test.refusal)
				return
			}
			requireNoError(t, err)
			if want := store.TestGit(upstream, []string{"rev-parse", "refs/heads/" + test.branch}); branch != test.branch || commit != want {
				t.Fatalf("starting point = %s at %s, want %s at %s", branch, commit, test.branch, want)
			}
		})
	}
}

// A managed clone's origin is a plain `git remote add`, so it holds origin's
// branches under Git's names whatever the source's refspecs are.
func TestManagedCloneHoldsOnlyOriginsBranchesUnderTheirOwnNames(t *testing.T) {
	upstream := sourceOriginUpstream(t)
	for _, test := range []struct {
		name  string
		clone []string
		setup [][]string
		// head is the branch the clone's origin/HEAD names, if any.
		head string
		// held are more branches the clone holds, at the source's HEAD.
		held []string
		// launch are branches a session can still start from.
		launch []string
	}{
		{
			// A ref to a tree is no branch.
			name:  "a remote named origin/fork",
			setup: append([][]string{{"update-ref", "refs/remotes/origin/tree", "HEAD^{tree}"}}, forkUnderOrigin...),
			head:  "master",
		},
		{
			name:  "origin's refspec changed after the clone",
			setup: append([][]string{{"update-ref", "refs/remotes/origin/retired", "HEAD"}}, customNamespaceOnly...),
		},
		{
			name:  "a namespace outside refs/remotes",
			setup: cacheNamespaceOnly,
		},
		{
			// A ref of deleted branch topic stays beside topic/sub's.
			// Neither is copied, and topic-foo, which sorts between them,
			// is.
			name: "branch names that cannot coexist under Git's refspec",
			setup: [][]string{
				{"config", "--replace-all", "remote.origin.fetch", "+refs/heads/*:refs/cache/*-snapshot"},
				{"fetch", "-q", "origin"},
				{"update-ref", "refs/cache/topic-snapshot", "HEAD"},
				{"update-ref", "refs/cache/topic-foo-snapshot", "HEAD"},
				{"update-ref", "refs/cache/topic/sub-snapshot", "HEAD"},
			},
			held:   []string{"topic-foo"},
			launch: []string{"master", "topic", "topic/sub"},
		},
		{
			// The seed fetches each branch by its commit.
			name:  "refs the source hides from upload-pack",
			setup: [][]string{{"config", "uploadpack.hideRefs", "refs/remotes/"}},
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
			checkout := core.ManagedWorktree{
				Kind:                   core.ManagedCheckoutKindClone,
				SourceProjectDirectory: source,
				SourceRepository:       source,
				WorktreeRoot:           filepath.Join(source, ".mj/clones/origin-refs"),
				Branch:                 "master",
				Target:                 core.ManagedWorktreeTargetLocal{},
				BaseCommit:             &base,
			}
			requireNoError(t, createManagedClone(core.ProcessExecutor{}, &checkout))
			clone := checkout.WorktreeRoot
			want := []string{
				"refs/remotes/origin/feature " + store.TestGit(upstream, []string{"rev-parse", "feature"}),
				"refs/remotes/origin/master " + store.TestGit(upstream, []string{"rev-parse", "master"}),
			}
			for _, branch := range test.held {
				want = append(want, "refs/remotes/origin/"+branch+" "+base)
			}
			slices.Sort(want)
			var got []string
			for _, line := range strings.Split(store.TestGit(clone, []string{"for-each-ref", "--format=%(refname) %(objectname)", "refs/remotes/"}), "\n") {
				if !strings.HasPrefix(line, "refs/remotes/origin/HEAD ") {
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
		{name: "a namespace outside refs/remotes", setup: cacheNamespaceOnly},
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
