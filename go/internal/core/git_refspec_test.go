package core

import (
	"maps"
	"slices"
	"strings"
	"testing"
)

// A ref holds one of origin's branches when a fetch from origin writes it
// from that branch and nothing else can write it, as the refs Git's fetch
// writes show for each set of refspecs (#2894).
func TestTrackedBranchAgreesWithTheRefsGitFetchWrites(t *testing.T) {
	identity := []string{"-c", "user.name=Refspec Test", "-c", "user.email=refspec@example.test"}
	upstream := initializedTestRepository(t)
	// Each branch holds a commit of its own.
	for _, branch := range []string{"feature", "fork/main", "skip/x", "main"} {
		runTestGit(t, upstream, append(identity, "commit", "-q", "--allow-empty", "-m", branch)...)
		runTestGit(t, upstream, "update-ref", "refs/heads/"+branch, "HEAD")
	}
	runTestGit(t, upstream, "tag", "v1", "feature")
	branchAt := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(readTestGit(t, upstream, "for-each-ref", "--format=%(objectname) %(refname:lstrip=2)", "refs/heads/")), "\n") {
		commit, branch, _ := strings.Cut(line, " ")
		branchAt[commit] = branch
	}
	const gitRefspec = "+refs/heads/*:refs/remotes/origin/*"
	for _, test := range []struct {
		name  string
		specs map[string][]string
		stale []string
		// tags are lightweight tags of feature's commit that upstream
		// holds for this case only.
		tags   []string
		tracks map[string]string
	}{
		{
			name:  "Git's refspec",
			specs: map[string][]string{"origin": {gitRefspec}},
			tracks: map[string]string{
				"refs/remotes/origin/main":      "main",
				"refs/remotes/origin/feature":   "feature",
				"refs/remotes/origin/fork/main": "fork/main",
				"refs/remotes/origin/skip/x":    "skip/x",
			},
		},
		{
			name:  "a custom tracking namespace",
			specs: map[string][]string{"origin": {"+refs/heads/*:refs/remotes/custom/*"}},
			stale: []string{"refs/remotes/origin/main"},
			tracks: map[string]string{
				"refs/remotes/custom/main":      "main",
				"refs/remotes/custom/feature":   "feature",
				"refs/remotes/custom/fork/main": "fork/main",
				"refs/remotes/custom/skip/x":    "skip/x",
			},
		},
		{
			// The fetch leaves the excluded ref as it was.
			name:  "a negative refspec",
			specs: map[string][]string{"origin": {gitRefspec, "^refs/heads/skip/*"}},
			stale: []string{"refs/remotes/origin/skip/x"},
			tracks: map[string]string{
				"refs/remotes/origin/main":      "main",
				"refs/remotes/origin/feature":   "feature",
				"refs/remotes/origin/fork/main": "fork/main",
			},
		},
		{
			// Fetching origin/fork overwrites refs/remotes/origin/fork/main
			// with origin's main.
			name: "a remote named origin/fork",
			specs: map[string][]string{
				"origin":      {gitRefspec},
				"origin/fork": {"+refs/heads/*:refs/remotes/origin/fork/*"},
			},
			tracks: map[string]string{
				"refs/remotes/origin/main":    "main",
				"refs/remotes/origin/feature": "feature",
				"refs/remotes/origin/skip/x":  "skip/x",
			},
		},
		{
			// refs/remotes/origin/mirror/main can come from main or from a
			// branch named mirror/main.
			name:  "refspecs that map one ref from two branches",
			specs: map[string][]string{"origin": {gitRefspec, "+refs/heads/*:refs/remotes/origin/mirror/*"}},
			tracks: map[string]string{
				"refs/remotes/origin/main":      "main",
				"refs/remotes/origin/feature":   "feature",
				"refs/remotes/origin/fork/main": "fork/main",
				"refs/remotes/origin/skip/x":    "skip/x",
			},
		},
		{
			name:   "tags fetched into the branches' namespace",
			specs:  map[string][]string{"origin": {gitRefspec, "+refs/tags/*:refs/remotes/origin/*"}},
			tracks: map[string]string{},
		},
		{
			name: "exact and shorthand destinations",
			specs: map[string][]string{"origin": {
				"+refs/heads/main:remotes/cache/main",
				"refs/heads/feature:refs/remotes/feat",
				"+refs/heads/main:refs/remotes/mainline",
			}},
			tracks: map[string]string{
				"refs/remotes/cache/main": "main",
				"refs/remotes/feat":       "feature",
				"refs/remotes/mainline":   "main",
			},
		},
		{
			// Git resolves an abbreviated source against what the remote
			// advertises, tags first, so `main` here fetches tag main.
			name: "abbreviated sources",
			specs: map[string][]string{"origin": {
				"+main:refs/remotes/origin/main",
				"heads/feature:refs/remotes/origin/feature",
				"tags/v1:refs/remotes/tagged",
				"HEAD:refs/remotes/head",
			}},
			tags:   []string{"main"},
			tracks: map[string]string{},
		},
		{
			name: "destinations outside refs/remotes",
			specs: map[string][]string{"origin": {
				"+refs/heads/*:refs/cache/origin/*",
				"+refs/heads/main:refs/pinned/main",
			}},
			tracks: map[string]string{
				"refs/cache/origin/main":      "main",
				"refs/cache/origin/feature":   "feature",
				"refs/cache/origin/fork/main": "fork/main",
				"refs/cache/origin/skip/x":    "skip/x",
				"refs/pinned/main":            "main",
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			for _, tag := range test.tags {
				runTestGit(t, upstream, "tag", tag, "feature")
				t.Cleanup(func() { runTestGit(t, upstream, "tag", "-d", tag) })
			}
			checkout := initializedTestRepository(t)
			stale := strings.TrimSpace(readTestGit(t, checkout, append(identity, "commit-tree", "-m", "stale", "4b825dc642cb6eb9a060e54bf8d69288fbee4904")...))
			for _, ref := range test.stale {
				runTestGit(t, checkout, "update-ref", ref, stale)
			}
			for _, remote := range slices.Sorted(maps.Keys(test.specs)) {
				runTestGit(t, checkout, "remote", "add", remote, upstream)
				runTestGit(t, checkout, "config", "--unset-all", "remote."+remote+".fetch")
				for _, spec := range test.specs[remote] {
					runTestGit(t, checkout, "config", "--add", "remote."+remote+".fetch", spec)
				}
			}
			specs, err := fetchRefspecsByRemote(checkout, ProcessExecutor{})
			if err != nil {
				t.Fatal(err)
			}
			for _, remote := range slices.Sorted(maps.Keys(test.specs)) {
				runTestGit(t, checkout, "fetch", "-q", "--no-tags", remote)
			}
			tracks := map[string]string{}
			for _, line := range strings.Split(strings.TrimSpace(readTestGit(t, checkout, "for-each-ref", "--format=%(objectname) %(refname)")), "\n") {
				commit, ref, _ := strings.Cut(line, " ")
				branch, ok := TrackedBranch(specs, "origin", ref)
				if !ok {
					continue
				}
				if branchAt[commit] != branch {
					t.Errorf("%s holds %q's commit, read as origin's %q", ref, branchAt[commit], branch)
				}
				tracks[ref] = branch
			}
			if !maps.Equal(tracks, test.tracks) {
				t.Fatalf("tracked branches = %v, want %v", tracks, test.tracks)
			}
			// Listing the destinations' patterns finds every tracked ref.
			listed := strings.Fields(readTestGit(t, checkout, append([]string{"for-each-ref", "--format=%(refname)", "--"}, FetchRefspecDestinationPrefixes(test.specs["origin"])...)...))
			for ref := range tracks {
				if !slices.Contains(listed, ref) {
					t.Errorf("the destination patterns %v miss %s", FetchRefspecDestinationPrefixes(test.specs["origin"]), ref)
				}
			}
		})
	}
}
