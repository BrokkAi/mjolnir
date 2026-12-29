// Port of the tests in mj-core/src/local_git.rs.

package core

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// Hard-won: 71b0e8d1: Git 2.25 echoed unsupported options with success and could persist a false repository path
func TestGitCommonDirectoryResolvesRelativeOutputAndRejectsEchoedOptions(t *testing.T) {
	for _, row := range [][3]string{
		{"/projects/app", ".git\n", "/projects/app/.git"},
		{"/projects/app/src/nested", "../../.git\n", "/projects/app/.git"},
		{"/worktrees/side", "/projects/app/.git\n", "/projects/app/.git"},
	} {
		resolved, err := ResolveGitPath(SshHostOsPosix, row[0], row[1])
		if err != nil {
			t.Fatalf("%q: %v", row[1], err)
		}
		if comparePaths(resolved, row[2]) != 0 {
			t.Fatalf("%q resolved to %q, want %q", row[1], resolved, row[2])
		}
	}
	for _, output := range []string{
		"",
		"\n",
		"--path-format=absolute\n.git\n",
		"--path-format=absolute\n",
		"../../../../.git\n",
	} {
		if _, err := ResolveGitPath(SshHostOsPosix, "/projects/app", output); err == nil {
			t.Fatalf("accepted %q", output)
		}
	}
}

func TestResolveGitPathKeepsColonNameRelativeOnPOSIX(t *testing.T) {
	for _, value := range []string{"1:/exclude", `\\server\share`} {
		got, err := ResolveGitPath(SshHostOsPosix, "/projects/app", value+"\n")
		if err != nil || got != "/projects/app/"+value {
			t.Fatalf("%q resolved = %q, %v", value, got, err)
		}
	}
}

// runTestGit runs git in `path` and fails the test when git does.
func runTestGit(t *testing.T, path string, args ...string) {
	t.Helper()
	command := exec.Command("git", args...)
	command.Dir = path
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, output)
	}
}

// readTestGit runs git in `path` and returns its standard output.
func readTestGit(t *testing.T, path string, args ...string) string {
	t.Helper()
	command := exec.Command("git", args...)
	command.Dir = path
	output, err := command.Output()
	if err != nil {
		t.Fatalf("git %s: %v", strings.Join(args, " "), err)
	}
	return string(output)
}

func TestLocalStatusDistinguishesCleanAndDirtyRepositories(t *testing.T) {
	directory := t.TempDir()
	runTestGit(t, directory, "init", "-q", "-b", "main")
	runTestGit(t, directory, "config", "user.name", "Hel Test")
	runTestGit(t, directory, "config", "user.email", "hel@example.test")
	if err := os.WriteFile(filepath.Join(directory, "tracked"), []byte("clean"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, directory, "add", ".")
	runTestGit(t, directory, "commit", "-qm", "base")
	status, err := localStatus(directory)
	if err != nil || status != nil {
		t.Fatalf("clean status = %v, %v", status, err)
	}
	if err := os.WriteFile(filepath.Join(directory, "untracked"), []byte("dirty"), 0o644); err != nil {
		t.Fatal(err)
	}
	status, err = localStatus(directory)
	if err != nil || status == nil || !strings.Contains(*status, "untracked") {
		t.Fatalf("dirty status = %v, %v", status, err)
	}
}

// Hard-won: ff0e61c8: sessions in linked worktrees created duplicate project bundles
func TestCanonicalRepositoryMapsALinkedWorktreeToItsMainRepository(t *testing.T) {
	directory := t.TempDir()
	main := filepath.Join(directory, "main")
	if err := os.MkdirAll(main, 0o755); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, main, "init", "-q", "-b", "main")
	runTestGit(t, main, "config", "user.name", "Hel Test")
	runTestGit(t, main, "config", "user.email", "hel@example.test")
	if err := os.WriteFile(filepath.Join(main, "tracked"), []byte("clean"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, main, "add", ".")
	runTestGit(t, main, "commit", "-qm", "base")
	worktree := filepath.Join(directory, "main2")
	runTestGit(t, main, "worktree", "add", "-q", "-b", "side", worktree)

	expected, err := Canonicalize(main)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{main, worktree} {
		canonical, err := CanonicalRepository(path)
		if err != nil {
			t.Fatal(err)
		}
		if comparePaths(canonical, expected) != 0 {
			t.Fatalf("%s maps to %s, want %s", path, canonical, expected)
		}
	}
}

// A bare repository has no main working tree, so each of its worktrees is its
// own repository. A bare repository stored in `.git` (`git clone --bare <url>
// .git`, then `git worktree add`) once mapped its worktrees to the plain
// directory around it, where every work-tree Git command fails. A worktree of
// a repository with a main working tree still stands for it, also when
// `safe.bareRepository=explicit` keeps Git from discovering a repository from
// inside its Git directory.
func TestEachWorktreeOfABareRepositoryIsItsOwnRepositoryWhateverItsDirectoryIsCalled(t *testing.T) {
	source := t.TempDir()
	runTestGit(t, source, "init", "-q", "-b", "main")
	if err := os.MkdirAll(filepath.Join(source, "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "nested", "tracked"), []byte("clean"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, source, "add", ".")
	runTestGit(t, source, "-c", "user.name=Hel Test", "-c", "user.email=hel@example.test", "commit", "-qm", "base")

	type checkout struct{ name, worktree, repository string }
	checkouts := []checkout{}
	for _, layout := range []struct {
		name  string
		clone []string
		setup func(repository string)
	}{
		{name: "app.git", clone: []string{"--bare"}},
		{name: ".git", clone: []string{"--bare"}},
		// `core.bare` moved to the main worktree's own configuration, which a
		// linked worktree does not read.
		{name: ".git", clone: []string{"--bare"}, setup: func(repository string) {
			runTestGit(t, repository, "config", "extensions.worktreeConfig", "true")
			runTestGit(t, repository, "config", "--unset", "core.bare")
			runTestGit(t, repository, "config", "--worktree", "core.bare", "true")
		}},
		{name: "main"},
	} {
		directory := t.TempDir()
		runTestGit(t, directory, append(append([]string{"clone", "-q"}, layout.clone...), source, layout.name)...)
		repository := filepath.Join(directory, layout.name)
		if layout.setup != nil {
			layout.setup(repository)
		}
		runTestGit(t, repository, "worktree", "add", "-q", "-b", "side", filepath.Join(directory, "side"))
		worktree, err := Canonicalize(filepath.Join(directory, "side"))
		if err != nil {
			t.Fatal(err)
		}
		expected := worktree
		if layout.clone == nil {
			if expected, err = Canonicalize(repository); err != nil {
				t.Fatal(err)
			}
		}
		checkouts = append(checkouts, checkout{name: layout.name, worktree: worktree, repository: expected})
	}

	for _, explicit := range []bool{false, true} {
		if explicit {
			t.Setenv("GIT_CONFIG_COUNT", "1")
			t.Setenv("GIT_CONFIG_KEY_0", "safe.bareRepository")
			t.Setenv("GIT_CONFIG_VALUE_0", "explicit")
		}
		for _, checkout := range checkouts {
			canonical, err := CanonicalRepository(filepath.Join(checkout.worktree, "nested"))
			if err != nil {
				t.Fatalf("%s (explicit %v): %v", checkout.name, explicit, err)
			}
			resolved, err := ResolveDirectory(checkout.worktree, nil, &ProcessExecutor{})
			if err != nil {
				t.Fatalf("%s (explicit %v): %v", checkout.name, explicit, err)
			}
			memory, err := RepositoryMemoryIdentityFromConfigured(&ProjectRepository{ID: "side", Local: &checkout.worktree})
			if err != nil {
				t.Fatalf("%s (explicit %v): %v", checkout.name, explicit, err)
			}
			if comparePaths(canonical, checkout.repository) != 0 || comparePaths(resolved.RepositoryRoot, checkout.repository) != 0 ||
				memory != RepositoryMemoryIdentity(RepositoryMemoryIdentityLocal{CanonicalRoot: checkout.repository}) {
				t.Fatalf("%s (explicit %v): worktree %s has repository %s, resolved %s and memory %#v, want %s",
					checkout.name, explicit, checkout.worktree, canonical, resolved.RepositoryRoot, memory, checkout.repository)
			}
		}
	}
}

func initializedTestRepository(t *testing.T) string {
	t.Helper()
	directory := t.TempDir()
	runTestGit(t, directory, "init", "-q", "-b", "main")
	return directory
}

func TestProjectIdentityUsesDefaultBranchTrackingAndKeepsSelectedWorktree(t *testing.T) {
	path := initializedTestRepository(t)
	runTestGit(t, path, "config", "user.name", "Project Test")
	runTestGit(t, path, "config", "user.email", "project@example.test")
	if err := os.WriteFile(filepath.Join(path, "tracked"), []byte("base"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, path, "add", "tracked")
	runTestGit(t, path, "commit", "-qm", "base")
	for _, remote := range [][2]string{
		{"origin", "https://github.com/acme/app.git"},
		{"upstream", "git@github.com:acme/canonical.git"},
		{"publish", "https://github.com/me/fork.git"},
	} {
		runTestGit(t, path, "remote", "add", remote[0], remote[1])
	}
	runTestGit(t, path, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main")
	runTestGit(t, path, "config", "branch.main.remote", "upstream")
	runTestGit(t, path, "config", "branch.main.pushRemote", "publish")
	expected := "git@github.com:acme/canonical.git"
	identity, err := IdentityFetchURL(path, ProcessExecutor{})
	if err != nil || identity == nil || *identity != expected {
		t.Fatalf("identity = %v, %v", identity, err)
	}
	runTestGit(t, path, "checkout", "-qb", "feature")
	runTestGit(t, path, "config", "branch.feature.remote", "publish")
	identity, err = IdentityFetchURL(path, ProcessExecutor{})
	if err != nil || identity == nil || *identity != expected {
		t.Fatalf("feature identity = %v, %v", identity, err)
	}
	selected := filepath.Join(path, "src")
	if err := os.Mkdir(selected, 0o755); err != nil {
		t.Fatal(err)
	}
	local, err := LocalIdentity(selected, ProcessExecutor{})
	if err != nil {
		t.Fatal(err)
	}
	if want := (RepositoryIdentityGithub{Owner: "acme", Repository: "canonical"}); local != want {
		t.Fatalf("local identity = %#v", local)
	}
	source, err := ResolveLocalRepository(path, ProcessExecutor{})
	if err != nil {
		t.Fatal(err)
	}
	if source.Network.FetchURL != "https://github.com/me/fork.git" || !slices.Equal(source.Network.PushURLs, []string{"https://github.com/me/fork.git"}) {
		t.Fatalf("source = %#v", source)
	}
}

// defaultBranchProbe answers the network default-branch probe from a local
// repository, so a test can use a network URL without a network.
type defaultBranchProbe struct {
	ProcessExecutor
	source string
	probes *int
}

func (e defaultBranchProbe) Execute(command *CommandSpec) (CommandOutput, error) {
	if index := slices.Index(command.Args, "ls-remote"); index >= 0 {
		if !command.identityProbe {
			return CommandOutput{}, errors.New("missing identity probe marker on ls-remote")
		}
		*e.probes++
		rewritten := *command
		rewritten.Args = slices.Clone(command.Args)
		rewritten.Args[slices.Index(rewritten.Args, "--")+1] = e.source
		return e.ProcessExecutor.Execute(&rewritten)
	}
	if command.identityProbe {
		return CommandOutput{}, fmt.Errorf("metadata command %s marked as an identity probe", command.Purpose)
	}
	return e.ProcessExecutor.Execute(command)
}

// The cached default branch is used only when the path of the ref that the
// remote's HEAD names and the remote's fetch refspecs give the same branch
// and no other remote maps that ref. Otherwise the remote is asked.
func TestProjectIdentityReadsTheCachedDefaultBranchThroughFetchRefspecs(t *testing.T) {
	source := initializedTestRepository(t)
	runTestGit(t, source, "-c", "user.name=Project Test", "-c", "user.email=project@example.test", "commit", "-q", "--allow-empty", "-m", "base")
	runTestGit(t, source, "branch", "fork/main")
	runTestGit(t, source, "branch", "release")
	const canonical = "git@github.com:acme/canonical.git"
	for _, test := range []struct {
		name string
		// clone are extra arguments to git clone; setup runs in the clone.
		clone  []string
		setup  [][]string
		probes int
	}{
		{name: "a clone with Git's refspec"},
		{
			name:   "a clone into a custom tracking namespace",
			clone:  []string{"-c", "remote.origin.fetch=+refs/heads/*:refs/remotes/custom/*"},
			probes: 1,
		},
		{
			name:   "a custom namespace under the remote's own name",
			clone:  []string{"-c", "remote.origin.fetch=+refs/heads/*:refs/remotes/origin/mirror/*"},
			setup:  [][]string{{"config", "--fixed-value", "--unset", "remote.origin.fetch", "+refs/heads/*:refs/remotes/origin/*"}},
			probes: 1,
		},
		{
			name: "a shorthand refspec destination",
			setup: [][]string{
				{"config", "--replace-all", "remote.origin.fetch", "+refs/heads/main:remotes/cache/main"},
				{"update-ref", "refs/remotes/cache/main", "HEAD"},
				{"symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/cache/main"},
			},
			probes: 1,
		},
		{
			// The symref was written for main; the refspec now writes
			// release there.
			name: "a refspec changed after the clone",
			setup: [][]string{
				{"config", "--replace-all", "remote.origin.fetch", "+refs/heads/release:refs/remotes/origin/main"},
				{"remote", "add", "publish", "https://github.com/me/publish.git"},
				{"config", "branch.release.remote", "publish"},
			},
			probes: 1,
		},
		{
			name:   "a ref that the remote's tags can also be fetched into",
			setup:  [][]string{{"config", "--add", "remote.origin.fetch", "+refs/tags/*:refs/remotes/origin/*"}},
			probes: 1,
		},
		{
			name: "another remote's ref",
			setup: [][]string{
				{"remote", "add", "fork", "https://github.com/me/fork.git"},
				{"update-ref", "refs/remotes/fork/main", "HEAD"},
				{"symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/fork/main"},
			},
			probes: 1,
		},
		{
			// Both refspecs can write refs/remotes/origin/mirror/main.
			name:   "refspecs that map the ref from two branches",
			clone:  []string{"-c", "remote.origin.fetch=+refs/heads/*:refs/remotes/origin/mirror/*"},
			probes: 1,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "checkout")
			runTestGit(t, source, append(append([]string{"clone", "-q"}, test.clone...), source, path)...)
			for _, args := range test.setup {
				runTestGit(t, path, args...)
			}
			runTestGit(t, path, "remote", "set-url", "origin", "https://github.com/acme/app.git")
			runTestGit(t, path, "remote", "add", "upstream", canonical)
			runTestGit(t, path, "config", "branch.main.remote", "upstream")
			probes := 0
			identity, err := IdentityFetchURL(path, defaultBranchProbe{source: source, probes: &probes})
			if err != nil || identity == nil || *identity != canonical || probes != test.probes {
				got := "none"
				if identity != nil {
					got = *identity
				}
				head := readTestGit(t, path, "symbolic-ref", "refs/remotes/origin/HEAD")
				t.Fatalf("origin/HEAD %s: identity = %s, %v after %d probes, want %s after %d", strings.TrimSpace(head), got, err, probes, canonical, test.probes)
			}
		})
	}
}

func TestNoRemoteProjectIdentityIsItsCanonicalRepository(t *testing.T) {
	directory := initializedTestRepository(t)
	nested := filepath.Join(directory, "src")
	if err := os.Mkdir(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	identity, err := LocalIdentity(nested, ProcessExecutor{})
	if err != nil {
		t.Fatal(err)
	}
	canonical, err := Canonicalize(directory)
	if err != nil {
		t.Fatal(err)
	}
	local, ok := identity.(RepositoryIdentityLocal)
	if !ok || comparePaths(local.Root, canonical) != 0 {
		t.Fatalf("identity = %#v, want local %s", identity, canonical)
	}
}

func repairTestBundle(path string) ProjectBundle {
	return ProjectBundle{
		PrimaryRepo:  "repo",
		Repositories: []ProjectRepository{{ID: "repo", Local: &path, Destination: "repo"}},
	}
}

// Hard-won: d07fc1f0: a configured missing project looked selectable, then failed without an explanation
func TestAMissingProjectDirectoryIsReportedInPlainLanguage(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "gone")
	bundle := repairTestBundle(missing)
	bundle.Repositories[0].ID = "missingpath"
	_, _, err := ResolveBundleRepositories(&bundle, ProcessExecutor{})
	refusal, ok := RefusalOf(err)
	if !ok {
		t.Fatalf("error is not a refusal: %v", err)
	}
	if want := fmt.Sprintf("Project \"missingpath\": the directory %s does not exist.", missing); refusal.Message() != want {
		t.Fatalf("message = %q, want %q", refusal.Message(), want)
	}
}

func TestStaleTrackingRepairIsReviewableAndPreservesFetchAndPushIntent(t *testing.T) {
	for _, remote := range []string{"origin", "sole"} {
		path := initializedTestRepository(t)
		runTestGit(t, path, "remote", "add", remote, "https://example.com/fetch.git")
		runTestGit(t, path, "config", "branch.main.remote", "missing")
		runTestGit(t, path, "config", "branch.main.merge", "refs/heads/main")
		runTestGit(t, path, "config", fmt.Sprintf("remote.%s.pushurl", remote), "ssh://git@example.com/push.git")
		if remote == "origin" {
			runTestGit(t, path, "remote", "add", "publish", "https://example.com/publish.git")
			runTestGit(t, path, "config", "branch.main.pushRemote", "publish")
		}
		bundle := repairTestBundle(path)
		_, repairs, err := ResolveBundleRepositories(&bundle, ProcessExecutor{})
		if err != nil {
			t.Fatal(err)
		}
		if len(repairs) != 1 || repairs[0].ReplacementRemote != remote || repairs[0].FetchURL != "https://example.com/fetch.git" {
			t.Fatalf("repairs = %#v", repairs)
		}
		pushURL := "ssh://git@example.com/push.git"
		if remote == "origin" {
			pushURL = "https://example.com/publish.git"
		}
		if !slices.Equal(repairs[0].PushURLs, []string{DisplayURL(pushURL)}) {
			t.Fatalf("push URLs = %q", repairs[0].PushURLs)
		}
		configured := func(key string) string {
			return GitOutputLine(readTestGit(t, path, "config", "--get", key))
		}
		if got := configured("branch.main.remote"); got != "missing" {
			t.Fatalf("branch remote = %q before repair", got)
		}
		if err := ApplyRepositoryRemoteRepairs(&bundle, repairs, ProcessExecutor{}); err != nil {
			t.Fatal(err)
		}
		if got := configured("branch.main.remote"); got != remote {
			t.Fatalf("branch remote = %q after repair", got)
		}
		if got := configured("branch.main.merge"); got != "refs/heads/main" {
			t.Fatalf("branch merge = %q after repair", got)
		}
		source, err := ResolveLocalRepository(path, ProcessExecutor{})
		if err != nil {
			t.Fatal(err)
		}
		if source.Network.FetchURL != repairs[0].FetchURL || !slices.Equal(source.Network.PushURLs, []string{pushURL}) {
			t.Fatalf("source = %#v", source)
		}
		_, again, err := ResolveBundleRepositories(&bundle, ProcessExecutor{})
		if err != nil || len(again) != 0 {
			t.Fatalf("repairs after repair = %#v, %v", again, err)
		}
	}
}

func TestTrackingRepairRejectsChangedDestinationsAndUnrelatedRepositories(t *testing.T) {
	path := initializedTestRepository(t)
	runTestGit(t, path, "remote", "add", "origin", "https://example.com/fetch.git")
	runTestGit(t, path, "config", "branch.main.remote", "missing")
	bundle := repairTestBundle(path)
	_, repairs, err := ResolveBundleRepositories(&bundle, ProcessExecutor{})
	if err != nil {
		t.Fatal(err)
	}
	other := initializedTestRepository(t)
	otherBundle := repairTestBundle(other)
	if ApplyRepositoryRemoteRepairs(&otherBundle, repairs, ProcessExecutor{}) == nil {
		t.Fatal("applied a repair to an unrelated repository")
	}
	runTestGit(t, path, "remote", "set-url", "origin", "https://example.com/changed.git")
	if ApplyRepositoryRemoteRepairs(&bundle, repairs, ProcessExecutor{}) == nil {
		t.Fatal("applied a repair whose destination changed")
	}
	value, err := configuredRemoteName(path, "branch.main.remote", ProcessExecutor{})
	if err != nil || value == nil || *value != "missing" {
		t.Fatalf("branch remote = %v, %v", value, err)
	}
}

func TestTrackingRepairDoesNotOfferAnUnusableOrAmbiguousDestination(t *testing.T) {
	path := initializedTestRepository(t)
	runTestGit(t, path, "config", "branch.main.remote", "missing")
	runTestGit(t, path, "remote", "add", "origin", "../local")
	bundle := repairTestBundle(path)
	if _, _, err := ResolveBundleRepositories(&bundle, ProcessExecutor{}); err == nil {
		t.Fatal("offered a local-path destination")
	}
	runTestGit(t, path, "remote", "rename", "origin", "first")
	runTestGit(t, path, "remote", "set-url", "first", "https://example.com/first.git")
	runTestGit(t, path, "remote", "add", "second", "https://example.com/second.git")
	if _, _, err := ResolveBundleRepositories(&bundle, ProcessExecutor{}); err == nil {
		t.Fatal("offered an ambiguous destination")
	}
}

func TestResolverUsesANonoriginSoleRemoteForFetchAndPush(t *testing.T) {
	directory := initializedTestRepository(t)
	runTestGit(t, directory, "remote", "add", "upstream", "https://example.com/upstream.git")
	source, err := ResolveLocalRepository(directory, ProcessExecutor{})
	if err != nil {
		t.Fatal(err)
	}
	if source.Network.FetchURL != "https://example.com/upstream.git" || !slices.Equal(source.Network.PushURLs, []string{"https://example.com/upstream.git"}) {
		t.Fatalf("source = %#v", source)
	}
}

func TestResolverHonorsBranchPushRemoteAndMultiplePushURLs(t *testing.T) {
	directory := initializedTestRepository(t)
	runTestGit(t, directory, "remote", "add", "fetch", "https://example.com/fetch.git")
	runTestGit(t, directory, "remote", "add", "publish", "https://example.com/publish.git")
	runTestGit(t, directory, "config", "branch.main.remote", "fetch")
	runTestGit(t, directory, "config", "branch.main.pushRemote", "publish")
	runTestGit(t, directory, "config", "--add", "remote.publish.pushurl", "ssh://git@example.com/one.git")
	runTestGit(t, directory, "config", "--add", "remote.publish.pushurl", "ssh://git@example.com/two.git")
	source, err := ResolveLocalRepository(directory, ProcessExecutor{})
	if err != nil {
		t.Fatal(err)
	}
	if source.Network.FetchURL != "https://example.com/fetch.git" ||
		!slices.Equal(source.Network.PushURLs, []string{"ssh://git@example.com/one.git", "ssh://git@example.com/two.git"}) {
		t.Fatalf("source = %#v", source)
	}

	const private = "../private-publish"
	runTestGit(t, directory, "config", "--add", "remote.publish.pushurl", private)
	runTestGit(t, directory, "config", "remote.fetch.pushurl", private)
	for _, remote := range []string{"publish", "fetch"} {
		if remote == "fetch" {
			runTestGit(t, directory, "config", "--unset", "branch.main.pushRemote")
		}
		_, err := ResolveLocalRepository(directory, ProcessExecutor{})
		refusal, ok := RefusalOf(err)
		if !ok || refusal.Kind() != RefusalKindUnusable || !strings.Contains(refusal.Message(), "remote."+remote+".pushurl") ||
			strings.Contains(refusal.Message(), private) || !strings.Contains(fmt.Sprint(errors.Unwrap(err)), private) {
			t.Errorf("push remote %s: refusal %v, cause %v", remote, err, errors.Unwrap(err))
		}
	}
}

func TestResolverUsesRemotePushDefaultWhenBranchHasNoPushRemote(t *testing.T) {
	directory := initializedTestRepository(t)
	runTestGit(t, directory, "remote", "add", "fetch", "https://example.com/fetch.git")
	runTestGit(t, directory, "remote", "add", "publish", "https://example.com/publish.git")
	runTestGit(t, directory, "config", "branch.main.remote", "fetch")
	runTestGit(t, directory, "config", "remote.pushDefault", "publish")
	source, err := ResolveLocalRepository(directory, ProcessExecutor{})
	if err != nil {
		t.Fatal(err)
	}
	if source.Network.FetchURL != "https://example.com/fetch.git" || !slices.Equal(source.Network.PushURLs, []string{"https://example.com/publish.git"}) {
		t.Fatalf("source = %#v", source)
	}
}

func TestResolverAppliesFetchAndPushURLRewrites(t *testing.T) {
	directory := initializedTestRepository(t)
	runTestGit(t, directory, "remote", "add", "fetch", "fetch:org/repo.git")
	runTestGit(t, directory, "remote", "add", "publish", "publish:org/repo.git")
	runTestGit(t, directory, "config", "branch.main.remote", "fetch")
	runTestGit(t, directory, "config", "branch.main.pushRemote", "publish")
	runTestGit(t, directory, "config", "url.https://example.com/.insteadOf", "fetch:")
	runTestGit(t, directory, "config", "url.ssh://git@example.com/.pushInsteadOf", "publish:")
	source, err := ResolveLocalRepository(directory, ProcessExecutor{})
	if err != nil {
		t.Fatal(err)
	}
	if source.Network.FetchURL != "https://example.com/org/repo.git" || !slices.Equal(source.Network.PushURLs, []string{"ssh://git@example.com/org/repo.git"}) {
		t.Fatalf("source = %#v", source)
	}
}

func TestResolverRejectsLocalPathsAndIgnoresDirtyOrUnpublishedState(t *testing.T) {
	directory := initializedTestRepository(t)
	if err := os.WriteFile(filepath.Join(directory, "untracked"), []byte("work"), 0o644); err != nil {
		t.Fatal(err)
	}
	const private = "../another-repository"
	runTestGit(t, directory, "remote", "add", "origin", "https://example.com/repo.git")
	runTestGit(t, directory, "remote", "add", "upstream", private)
	runTestGit(t, directory, "config", "branch.main.remote", "upstream")
	_, err := ResolveLocalRepository(directory, ProcessExecutor{})
	refusal, ok := RefusalOf(err)
	if !ok || refusal.Kind() != RefusalKindUnusable {
		t.Fatalf("expected an unusable remote refusal, got %v", err)
	}
	if !strings.Contains(refusal.Message(), "Git remote upstream is not a network URL") ||
		!strings.Contains(refusal.Message(), "remote.upstream.url") || strings.Contains(refusal.Message(), private) {
		t.Fatalf("refusal = %q", refusal.Message())
	}
	if cause := fmt.Sprint(errors.Unwrap(err)); !strings.Contains(cause, private) || !strings.Contains(cause, "local repository path") {
		t.Fatalf("private diagnostic = %q", cause)
	}
}

func TestRemoteURLsRequireAnEndpoint(t *testing.T) {
	const remote = "private-remote"
	const network = "https://example.test/private.git"
	for _, tc := range []struct {
		name, setting, value string
	}{
		{"fetch refspec only", "fetch", "+refs/heads/*:refs/remotes/private-remote/*"},
		{"push URL only", "pushurl", network},
		{"empty fetch URL", "url", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := initializedTestRepository(t)
			runTestGit(t, path, "config", "remote."+remote+"."+tc.setting, tc.value)
			_, err := ResolveLocalRepository(path, ProcessExecutor{})
			refusal, ok := RefusalOf(err)
			if !ok || refusal.Kind() != RefusalKindUnusable || refusal.Words().IsZero() ||
				!strings.Contains(refusal.Message(), "has no fetch URL") || strings.Contains(refusal.Message(), "private") {
				t.Errorf("expected a missing fetch URL refusal, got %v", err)
			} else if !strings.Contains(fmt.Sprint(errors.Unwrap(err)), remote) {
				t.Errorf("missing remote in private diagnostic: %v", errors.Unwrap(err))
			}
		})
	}
	// A distinct push remote can lack both a push URL and a fetch URL to use instead.
	path := initializedTestRepository(t)
	runTestGit(t, path, "remote", "add", "origin", network)
	runTestGit(t, path, "config", "remote."+remote+".fetch", "+refs/heads/*:refs/remotes/private-remote/*")
	runTestGit(t, path, "config", "remote.pushDefault", remote)
	_, err := ResolveLocalRepository(path, ProcessExecutor{})
	if refusal, ok := RefusalOf(err); !ok || refusal.Kind() != RefusalKindUnusable ||
		!strings.Contains(refusal.Message(), "has no push URL") || strings.Contains(refusal.Message(), "private") {
		t.Errorf("expected a missing push URL refusal, got %v", err)
	}
}

func TestRemoteURLMissingWhenGitCannotFindTheRemote(t *testing.T) {
	path := initializedTestRepository(t)
	failedStart := fakeGitExecutor{execute: func(*CommandSpec) (CommandOutput, error) {
		return CommandOutput{Status: 2}, errors.New("could not start Git")
	}}
	for _, push := range []bool{false, true} {
		_, err := remoteURLs(path, "private-remote", push, ProcessExecutor{})
		refusal, ok := RefusalOf(err)
		if !ok || refusal.Kind() != RefusalKindUnusable || refusal.Words().IsZero() || strings.Contains(refusal.Message(), "private") {
			t.Errorf("push=%t: expected a path-free refusal, got %v", push, err)
		} else if !strings.Contains(fmt.Sprint(errors.Unwrap(err)), "private-remote") {
			t.Errorf("push=%t: missing diagnostic for the remote", push)
		}
		for _, executor := range []CommandExecutor{failingGit(128, "failed"), cancelledGit{}, failedStart} {
			_, err = remoteURLs(path, "private-remote", push, executor)
			if _, refused := RefusalOf(err); err == nil || refused {
				t.Errorf("push=%t: expected a Git failure, got %v", push, err)
			}
		}
	}
}

func TestRemoteURLCanBeTheNameOfTheRemote(t *testing.T) {
	path := initializedTestRepository(t)
	runTestGit(t, path, "remote", "add", "origin", "origin")
	for _, push := range []bool{false, true} {
		url, err := remoteURL(path, "origin", push, ProcessExecutor{})
		if err != nil || url != "origin" {
			t.Errorf("push=%t: expected the configured relative URL, got %q, %v", push, url, err)
		}
	}
}

func TestInvalidProjectIdentityKeepsTheCheckoutPrivate(t *testing.T) {
	path := initializedTestRepository(t)
	// The scp spelling is accepted, but removing the login leaves the
	// reserved file: transport, which cannot identify a network project.
	runTestGit(t, path, "remote", "add", "origin", "git@file:private.git")
	_, err := directoryIdentity(path, nil, path, ProcessExecutor{})
	refusal, ok := RefusalOf(err)
	if !ok || refusal.Kind() != RefusalKindUnusable || refusal.Words().IsZero() || strings.Contains(refusal.Message(), path) || strings.Contains(refusal.Message(), "private.git") {
		t.Fatalf("expected an unusable identity refusal, got %v", err)
	}
	if !strings.Contains(fmt.Sprint(errors.Unwrap(err)), path) {
		t.Errorf("checkout missing from private cause: %v", errors.Unwrap(err))
	}
}

// Integration: Git prints a remote's URLs as they are set, including an empty
// one or one holding a space, and uses them unchanged. Such a URL, and a
// default branch that tracks a missing remote or one off the network, are
// the caller's to fix, so each reader is refused with the setting to change
// and never the URL. So is a remote name holding ASCII whitespace, which
// Git lists from a hand-written section but refuses to create, and one
// holding other Unicode whitespace, which Git allows but other readers of
// remote names trim; the refusal does not repeat the name. A URL that is
// not UTF-8 is a failure to read it.
func TestRemoteSettingsTheCallerCanFixAreRefusedWithoutTheirURL(t *testing.T) {
	const network = "https://github.com/acme/app.git"
	resolve := func(path string) error { _, err := ResolveLocalRepository(path, ProcessExecutor{}); return err }
	discover := func(path string) error { _, _, err := DiscoverProjectSource(path, ProcessExecutor{}); return err }
	identify := func(path string) error { _, err := IdentityFetchURL(path, ProcessExecutor{}); return err }
	origin := func(path string) error { _, err := ResolveRepositoryOrigin(path, ProcessExecutor{}); return err }
	everyReader := map[string]func(string) error{"resolve": resolve, "discover": discover, "identify": identify, "origin": origin}
	// Written as bytes: Windows passes Git arguments as UTF-16, which can
	// change them.
	appendConfig := func(t *testing.T, path, text string) {
		t.Helper()
		config, err := os.OpenFile(filepath.Join(path, ".git", "config"), os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		_, err = config.WriteString(text)
		if closeErr := config.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	// The default branch is main, read from the cached origin/HEAD, so no
	// remote is asked.
	defaultBranch := [][]string{{"remote", "add", "origin", network}, {"symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main"}}
	for _, test := range []struct {
		name    string
		setup   [][]string
		config  string
		read    map[string]func(string) error
		setting string
	}{
		{
			name:    "a fetch URL with a space",
			setup:   [][]string{{"remote", "add", "origin", "../upstream copy.git"}},
			read:    map[string]func(string) error{"resolve": resolve, "discover": discover},
			setting: "remote.origin.url",
		},
		{
			name:    "an empty fetch URL",
			setup:   [][]string{{"config", "remote.origin.url", ""}},
			read:    everyReader,
			setting: "has no fetch URL",
		},
		{
			name:    "a push URL with a space",
			setup:   [][]string{{"remote", "add", "origin", network}, {"remote", "set-url", "--push", "origin", "../push copy.git"}},
			read:    map[string]func(string) error{"resolve": resolve},
			setting: "remote.origin.pushurl",
		},
		{
			name:    "a default branch that tracks a missing remote",
			setup:   append(slices.Clone(defaultBranch), []string{"config", "branch.main.remote", "gone"}),
			read:    map[string]func(string) error{"identify": identify},
			setting: "branch.main.remote",
		},
		{
			name:    "a default branch that tracks a local remote",
			setup:   append(slices.Clone(defaultBranch), []string{"remote", "add", "mirror", "../private-mirror.git"}, []string{"config", "branch.main.remote", "mirror"}),
			read:    map[string]func(string) error{"identify": identify},
			setting: "remote.mirror.url",
		},
		{
			name:    "a remote name with a space",
			setup:   [][]string{{"config", "remote.private copy.url", network}},
			read:    everyReader,
			setting: "contains whitespace",
		},
		{
			name:    "a remote name that is only whitespace",
			setup:   [][]string{{"config", "remote. .url", network}},
			read:    everyReader,
			setting: "contains whitespace",
		},
		{
			name:    "a remote name that starts with a no-break space",
			config:  "[remote \"\u00a0copy\"]\n\turl = " + network + "\n",
			read:    everyReader,
			setting: "contains whitespace",
		},
		{
			name:    "a remote name with a no-break space inside",
			config:  "[remote \"private\u00a0copy\"]\n\turl = " + network + "\n",
			read:    everyReader,
			setting: "contains whitespace",
		},
		{
			name:    "a remote name that ends in a no-break space",
			config:  "[remote \"copy\u00a0\"]\n\turl = " + network + "\n",
			read:    everyReader,
			setting: "contains whitespace",
		},
		{
			name:    "a default branch that tracks a remote name with a no-break space",
			setup:   defaultBranch,
			config:  "[branch \"main\"]\n\tremote = origin\u00a0\n",
			read:    map[string]func(string) error{"resolve": resolve, "identify": identify},
			setting: "branch.main.remote",
		},
		{
			name:    "a remote name that ends in a carriage return",
			config:  "[remote \"copy\r\"]\n\turl = " + network + "\n",
			read:    everyReader,
			setting: "contains whitespace",
		},
	} {
		for name, read := range test.read {
			t.Run(test.name+"/"+name, func(t *testing.T) {
				path := initializedTestRepository(t)
				for _, args := range test.setup {
					runTestGit(t, path, args...)
				}
				if test.config != "" {
					appendConfig(t, path, test.config)
				}
				err := read(path)
				refusal, ok := RefusalOf(err)
				if !ok || refusal.Kind() != RefusalKindUnusable {
					t.Fatalf("not refused: %v", err)
				}
				if message := refusal.Message(); !strings.Contains(message, test.setting) || strings.Contains(message, "copy") || strings.Contains(message, "private") {
					t.Fatalf("refusal = %q", message)
				}
			})
		}
	}
	t.Run("a URL that is not UTF-8", func(t *testing.T) {
		path := initializedTestRepository(t)
		appendConfig(t, path, "[remote \"origin\"]\n\turl = https://github.com/acme/\xff.git\n")
		for name, read := range map[string]func(string) error{"resolve": resolve, "discover": discover} {
			if err := read(path); err == nil || !strings.Contains(err.Error(), "utf-8") {
				t.Errorf("%s: error = %v", name, err)
			} else if _, refused := RefusalOf(err); refused {
				t.Errorf("%s: a URL Git printed that could not be read was refused: %v", name, err)
			}
		}
	})
}

func TestResolverReportsMissingAndAmbiguousRemoteSelection(t *testing.T) {
	noRemote := initializedTestRepository(t)
	_, err := ResolveLocalRepository(noRemote, ProcessExecutor{})
	refusal, ok := RefusalOf(err)
	if !ok {
		t.Fatalf("a missing remote is a reason the caller may see, not a log reference: %v", err)
	}
	if !strings.Contains(refusal.Message(), "has no remote") {
		t.Fatalf("refusal = %q", refusal.Message())
	}

	ambiguous := initializedTestRepository(t)
	runTestGit(t, ambiguous, "remote", "add", "first", "https://example.com/first.git")
	runTestGit(t, ambiguous, "remote", "add", "second", "https://example.com/second.git")
	_, err = ResolveLocalRepository(ambiguous, ProcessExecutor{})
	if err == nil || !strings.Contains(err.Error(), "multiple Git remotes") {
		t.Fatalf("error = %v", err)
	}

	for _, setting := range []string{"branch.main.remote", "branch.main.pushRemote", "remote.pushDefault"} {
		runTestGit(t, ambiguous, "config", "branch.main.remote", "first")
		for _, value := range []string{"../private-missing", ".", "bad name", ""} {
			runTestGit(t, ambiguous, "config", setting, value)
			_, err := ResolveLocalRepository(ambiguous, ProcessExecutor{})
			refusal, ok := RefusalOf(err)
			if !ok || refusal.Kind() != RefusalKindUnusable || !strings.Contains(refusal.Message(), setting) ||
				strings.Contains(refusal.Message(), "private-missing") || !strings.Contains(fmt.Sprint(errors.Unwrap(err)), debugString(value)) {
				t.Errorf("%s = %q: refusal %v, cause %v", setting, value, err, errors.Unwrap(err))
			}
		}
		runTestGit(t, ambiguous, "config", "--unset", setting)
	}
}

// Hard-won: DSH campaign 2026-10-23 (A-6): changed files showed git-quoted octal escapes for non-ASCII names
func TestGitStatusNamesFilesAsTheyAreOnDiskForRealGitOutput(t *testing.T) {
	path := initializedTestRepository(t)
	runTestGit(t, path, "config", "user.name", "Status Test")
	runTestGit(t, path, "config", "user.email", "status@example.test")
	write := func(name, content string) {
		if err := os.WriteFile(filepath.Join(path, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("before.txt", "one\ntwo\nthree\nfour\n")
	write("tracked 日本.txt", "x\n")
	runTestGit(t, path, "add", ".")
	runTestGit(t, path, "commit", "-q", "-m", "base")
	runTestGit(t, path, "mv", "before.txt", "after 名前.txt")
	write("my notes 日本.txt", "hello\n")
	// Windows forbids `"` in a file name; the other names still exercise
	// spaces, non-ASCII text, and a rename there.
	if runtime.GOOS != "windows" {
		write("quo\"te.txt", "q\n")
	}
	write("tracked 日本.txt", "x\ny\n")
	status := ParseGitStatus(path, readTestGit(t, path, StatusArgs[:]...), readTestGit(t, path, NumstatArgs[:]...))
	var files [][2]string
	for _, file := range status.Changed {
		files = append(files, [2]string{file.Path, file.Kind()})
	}
	expected := [][2]string{
		{"after 名前.txt", "renamed"},
		{"my notes 日本.txt", "new"},
		{"tracked 日本.txt", "modified"},
	}
	if runtime.GOOS != "windows" {
		expected = append(expected, [2]string{"quo\"te.txt", "new"})
	}
	order := func(a, b [2]string) int {
		if c := strings.Compare(a[0], b[0]); c != 0 {
			return c
		}
		return strings.Compare(a[1], b[1])
	}
	slices.SortFunc(files, order)
	slices.SortFunc(expected, order)
	if !slices.Equal(files, expected) {
		t.Fatalf("files = %q, want %q", files, expected)
	}
	for _, file := range status.Changed {
		if file.Path == "tracked 日本.txt" {
			if file.Added == nil || *file.Added != 1 || file.Removed == nil || *file.Removed != 0 {
				t.Fatalf("tracked counts = %v, %v", file.Added, file.Removed)
			}
		}
	}
}

func TestGitStatusParsingJoinsPorcelainNamesWithNumstatCounts(t *testing.T) {
	status := ParseGitStatus(
		"/work",
		"## feature/x...origin/x [ahead 1, behind 2]\x00 M src/main.rs\x00?? notes.md\x00R  new.rs\x00old.rs\x00A  logo.png\x00",
		"12\t3\tsrc/main.rs\x00-\t-\tlogo.png\x00\t5\t\x00old.rs\x00new.rs\x00",
	)
	if status.Branch != "feature/x" {
		t.Fatalf("branch = %q", status.Branch)
	}
	if status.Behind == nil || *status.Behind != 2 || status.Ahead == nil || *status.Ahead != 1 {
		t.Fatalf("behind/ahead = %v/%v", status.Behind, status.Ahead)
	}
	if len(status.Changed) != 4 {
		t.Fatalf("changed = %#v", status.Changed)
	}
	main := status.Changed[0]
	if main.Path != "src/main.rs" || main.Kind() != "modified" || *main.Added != 12 || *main.Removed != 3 {
		t.Fatalf("main = %#v", main)
	}
	if status.Changed[1].Kind() != "new" || status.Changed[1].Added != nil {
		t.Fatalf("notes = %#v", status.Changed[1])
	}
	if status.Changed[2].Path != "new.rs" || status.Changed[2].Kind() != "renamed" {
		t.Fatalf("rename = %#v", status.Changed[2])
	}
	if status.Changed[3].Added != nil {
		t.Fatal("binary files count nothing")
	}
	if added, removed := status.Totals(); added != 12 || removed != 8 {
		t.Fatalf("a rename carries its own counts: totals = %d, %d", added, removed)
	}
	if got := status.RowText(); got != "⎇ feature/x ↑1 ↓2 ±4" {
		t.Fatalf("row = %q", got)
	}

	clean := ParseGitStatus("/work", "## main\x00", "")
	if got := clean.RowText(); got != "⎇ main" {
		t.Fatalf("clean row = %q", got)
	}
	none := SessionGitStatus{Checkout: "/work", Problem: GitStatusPlainFolder, Branch: "Not a Git checkout"}
	if got := none.RowText(); got != "" {
		t.Fatalf("no repository row = %q", got)
	}
}

func TestParsesGitVersions(t *testing.T) {
	for _, row := range []struct {
		output string
		want   [3]uint32
	}{
		{"git version 2.53.0\n", [3]uint32{2, 53, 0}},
		{"git version 2.39.5 (Apple Git-154)", [3]uint32{2, 39, 5}},
		{"git version 2.53.0.windows.1", [3]uint32{2, 53, 0}},
		{"git version 2.40", [3]uint32{2, 40, 0}},
	} {
		if got, ok := ParseGitVersion(row.output); !ok || got != row.want {
			t.Fatalf("%q = %v, %v", row.output, got, ok)
		}
	}
	if _, ok := ParseGitVersion("not git"); ok {
		t.Fatal("parsed a version from other output")
	}
	old, _ := ParseGitVersion("git version 2.34.1")
	if CompareGitVersions(old, MinimumGitVersion) >= 0 {
		t.Fatal("2.34.1 is not below the minimum")
	}
	minimum, _ := ParseGitVersion("git version 2.39.5")
	if CompareGitVersions(minimum, MinimumGitVersion) < 0 {
		t.Fatal("2.39.5 is below the minimum")
	}
}

// A Windows host's Git prints drive paths with `/`; they are kept as printed.
func TestAWindowsGitPathIsKeptAsGitPrintedIt(t *testing.T) {
	resolved, err := ResolveGitPath(SshHostOsWindows, `C:\work\repo`, "C:/work/repo/.git")
	if err != nil || comparePaths(resolved, "C:/work/repo/.git") != 0 {
		t.Fatalf("resolved = %q, %v", resolved, err)
	}
	if _, err := ResolveGitPath(SshHostOsWindows, "relative", "C:/work/repo/.git"); err == nil {
		t.Fatal("accepted a relative directory")
	}
}

// A linked worktree stands for the parent of its `.git` common directory as
// the repository's machine reads both paths: on a Windows share or verbatim
// drive, and in a POSIX `//srv` directory, which is not a share (#1974).
func TestALinkedWorktreesMainTreeIsReadOnItsMachinesSystem(t *testing.T) {
	notBare := func(string, []string) (string, error) { return "false\n", nil }
	for _, tc := range []struct {
		os                        SshHostOs
		worktree, gitOutput, main string
	}{
		{SshHostOsWindows, `\\server\share\wt`, "//server/share/repo/.git", "//server/share/repo"},
		{SshHostOsWindows, `\\server\share\wt`, "../repo/.git", `\\server\share\repo`},
		{SshHostOsWindows, `\\server\share\wt`, "//server/share/.git", "//server/share"},
		{SshHostOsWindows, `\\?\C:\wt`, "../.git", `\\?\C:\`},
		{SshHostOsWindows, `\\?\UNC\server\share\wt`, "../.git", `\\?\UNC\server\share\`},
		{SshHostOsPosix, "//srv/wt", "//srv/.git", "//srv"},
		{SshHostOsPosix, `/srv/a\b/wt`, "../.git", `/srv/a\b`},
	} {
		common, err := ResolveGitPath(tc.os, tc.worktree, tc.gitOutput)
		if err != nil {
			t.Fatalf("ResolveGitPath(%s, %q, %q): %v", tc.os, tc.worktree, tc.gitOutput, err)
		}
		if got, err := MainWorkingTree(tc.os, tc.worktree, common, notBare); err != nil || got != tc.main {
			t.Errorf("MainWorkingTree(%s, %q, %q) = %q, %v; want %q", tc.os, tc.worktree, common, got, err, tc.main)
		}
	}
}

// The branch header comes from the target's own git, whatever its version, so
// real git writes every form the parser reads.
func TestGitStatusReadsTheBranchHeaderRealGitWrites(t *testing.T) {
	path := initializedTestRepository(t)
	commit := func(message string) {
		runTestGit(t, path, "-c", "user.name=Status Test", "-c", "user.email=status@example.test", "commit", "-q", "--allow-empty", "-m", message)
	}
	expect := func(state, row string, counted bool) {
		t.Helper()
		status := ParseGitStatus(path, readTestGit(t, path, StatusArgs[:]...), "")
		if got := status.RowText(); got != row || (status.Ahead != nil) != counted || (status.Behind != nil) != counted {
			t.Errorf("%s: row = %q, ahead/behind = %v/%v", state, got, status.Ahead, status.Behind)
		}
	}
	upstream := func(args ...string) {
		runTestGit(t, path, append([]string{"update-ref"}, args...)...)
	}
	expect("no commit", "⎇ main", false)
	commit("one")
	expect("no upstream", "⎇ main", false)
	runTestGit(t, path, "config", "remote.origin.url", "https://example.test/x.git")
	runTestGit(t, path, "config", "remote.origin.fetch", "+refs/heads/*:refs/remotes/origin/*")
	runTestGit(t, path, "config", "branch.main.remote", "origin")
	runTestGit(t, path, "config", "branch.main.merge", "refs/heads/main")
	expect("upstream gone", "⎇ main", false)
	upstream("refs/remotes/origin/main", "HEAD")
	expect("up to date", "⎇ main", true)
	commit("two")
	expect("ahead", "⎇ main ↑1", true)
	upstream("refs/remotes/origin/main", "HEAD")
	runTestGit(t, path, "reset", "-q", "--hard", "HEAD~1")
	expect("behind", "⎇ main ↓1", true)
	commit("three")
	commit("four")
	expect("diverged", "⎇ main ↑2 ↓1", true)
	runTestGit(t, path, "checkout", "-q", "--detach")
	expect("detached", "⎇ detached HEAD", false)
}

func TestLocalGitRepositoryAbsence(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("LC_ALL", "C")
	for _, key := range []string{"GIT_DIR", "GIT_COMMON_DIR", "GIT_WORK_TREE", "GIT_CEILING_DIRECTORIES"} {
		t.Setenv(key, "")
		if err := os.Unsetenv(key); err != nil {
			t.Fatal(err)
		}
	}
	root, err := Canonicalize(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	check := func(t *testing.T, dir string, want GitRepositoryAbsence, bad string) {
		t.Helper()
		out, err := RunWithInput(exec.Command("git", "-C", dir, "rev-parse", "--show-toplevel"), nil)
		if err != nil {
			t.Fatal(err)
		}
		status := out.Status.ExitCode()
		got, err := ReadLocalGitRepositoryAbsence(context.Background(), dir, status, out.Stderr)
		if got != want || (bad == "") != (err == nil) {
			t.Fatalf("%s: git %d %s: got %v, %v, want %v, damaged path %q", dir, status, out.Stderr, got, err, want, bad)
		}
		if bad != "" {
			var unusable *UnusableGitDirectoryError
			if !errors.As(err, &unusable) || unusable.Path != bad || !strings.Contains(err.Error(), bad) {
				t.Fatalf("want error naming %s, got %v", bad, err)
			}
		} else if want == GitRepositoryNotAbsent && !strings.Contains(string(out.Stderr), "must be run in a work tree") {
			t.Fatalf("expected work tree error, got %s", out.Stderr)
		}
	}
	check(t, root, GitRepositoryNone, "")
	for _, tc := range []struct {
		name    string
		want    GitRepositoryAbsence
		damaged bool
	}{
		{"plain", GitRepositoryNone, false},
		{"empty", GitRepositoryNotAbsent, true},
		{"junk HEAD", GitRepositoryNotAbsent, true},
		{"missing objects", GitRepositoryNotAbsent, true},
		{"symlink", GitRepositoryNotAbsent, true},
		{"ancestor", GitRepositoryNotAbsent, true},
		{"dangling", GitRepositoryNotAbsent, true},
		{"ceiling", GitRepositoryNone, false},
		{"empty at ceiling", GitRepositoryNone, false},
		{"empty in starting ceiling", GitRepositoryNotAbsent, true},
		{"bare", GitRepositoryNotAbsent, false},
		{"git directory", GitRepositoryNotAbsent, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			dir := filepath.Join(root, tc.name)
			must(os.Mkdir(dir, 0755))
			entry := filepath.Join(dir, ".git")
			switch tc.name {
			case "empty", "ancestor", "empty at ceiling", "empty in starting ceiling":
				must(os.Mkdir(entry, 0755))
				if tc.name != "empty" {
					if tc.name != "ancestor" {
						// Git checks the directory it starts in even when
						// that is a ceiling, and no parent that is one.
						t.Setenv("GIT_CEILING_DIRECTORIES", dir)
					}
					if tc.name != "empty in starting ceiling" {
						dir = filepath.Join(dir, "sub")
						must(os.Mkdir(dir, 0755))
					}
				}
			case "junk HEAD", "missing objects", "ceiling", "git directory":
				runTestGit(t, dir, "init")
				switch tc.name {
				case "junk HEAD":
					must(os.WriteFile(filepath.Join(entry, "HEAD"), []byte("junk\n"), 0644))
				case "missing objects":
					must(os.RemoveAll(filepath.Join(entry, "objects")))
				case "ceiling":
					t.Setenv("GIT_CEILING_DIRECTORIES", dir)
					dir = filepath.Join(dir, "sub")
					must(os.Mkdir(dir, 0755))
				case "git directory":
					dir = entry
				}
			case "symlink", "dangling":
				target := filepath.Join(dir, "target")
				must(os.Mkdir(target, 0755))
				must(os.Symlink(target, entry))
				if tc.name == "dangling" {
					must(os.Remove(target))
					t.Run("without Git", func(t *testing.T) {
						t.Setenv("PATH", t.TempDir())
						if found, err := HasLocalGitEntry(dir, ProcessExecutor{}); !found || err != nil {
							t.Fatalf("dangling .git: got %v, %v, want true, nil", found, err)
						}
					})
				}
			case "bare":
				runTestGit(t, dir, "init", "--bare")
			}
			bad := ""
			if tc.damaged {
				bad = entry
			}
			check(t, dir, tc.want, bad)
		})
	}
	// Git stops before the first directory on another file system and names
	// it, so a damaged .git there is not one Git skipped.
	parent := filepath.Join(root, "mount parent")
	mounted := filepath.Join(parent, "mounted")
	if err := os.MkdirAll(filepath.Join(parent, ".git"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(mounted, 0755); err != nil {
		t.Fatal(err)
	}
	stderr := "fatal: not a git repository (or any parent up to mount point " + parent + ")\nStopping at filesystem boundary (GIT_DISCOVERY_ACROSS_FILESYSTEM not set).\n"
	if got, err := ReadLocalGitRepositoryAbsence(context.Background(), mounted, 128, []byte(stderr)); got != GitRepositoryNone || err != nil {
		t.Fatalf("below mount point %s: got %v, %v, want no repository", parent, got, err)
	}
}

func TestHasLocalGitEntryPropagatesLookupError(t *testing.T) {
	original := nearestGitEntry
	t.Cleanup(func() { nearestGitEntry = original })
	nearestGitEntry = func(string, string) (string, error) {
		return "", os.ErrPermission
	}
	if found, err := HasLocalGitEntry(t.TempDir(), ProcessExecutor{}); found || !errors.Is(err, os.ErrPermission) {
		t.Fatalf("got %v, %v, want false and permission error", found, err)
	}
}

// The file system can stop answering after Git did. The caller then stops
// waiting for the search when its context ends, and starts no Git command to
// check the entry the search finds late.
func TestLocalGitRepositoryAbsenceStopsWaitingForAStalledSearch(t *testing.T) {
	stderr := []byte("fatal: not a git repository (or any of the parent directories): .git\n")
	damaged := filepath.Join(t.TempDir(), ".git")
	if err := os.Mkdir(damaged, 0755); err != nil {
		t.Fatal(err)
	}
	original := nearestGitEntry
	t.Cleanup(func() { nearestGitEntry = original })
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	finished := make(chan struct{})
	nearestGitEntry = func(string, string) (string, error) {
		started <- struct{}{}
		<-release
		defer close(finished)
		return damaged, nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	type result struct {
		absence GitRepositoryAbsence
		err     error
	}
	returned := make(chan result, 1)
	go func() {
		absence, err := ReadLocalGitRepositoryAbsence(ctx, filepath.Dir(damaged), 128, stderr)
		returned <- result{absence, err}
	}()
	<-started
	cancel()
	got := <-returned
	var unusable *UnusableGitDirectoryError
	if got.absence != GitRepositoryNotAbsent || !errors.Is(got.err, context.Canceled) || errors.As(got.err, &unusable) {
		t.Fatalf("canceled during the search: got %v, %v, want the cancellation", got.absence, got.err)
	}
	close(release)
	<-finished

	// A caller already canceled starts no search.
	absence, err := ReadLocalGitRepositoryAbsence(ctx, filepath.Dir(damaged), 128, stderr)
	if absence != GitRepositoryNotAbsent || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled before the search: got %v, %v, want the cancellation", absence, err)
	}
	select {
	case <-started:
		t.Fatal("a canceled caller started the search")
	default:
	}
}

func TestRemoteURLListResets(t *testing.T) {
	if _, err := ParseRemoteURLs(&CommandOutput{Stdout: []byte("first\x00\xff\x00")}); err == nil {
		t.Fatal("accepted a non-UTF-8 active URL")
	}
	for _, tc := range []struct {
		configured string
		want       []string
	}{
		{"first\x00second\x00", []string{"first", "second"}},
		{"first\x00\x00second\x00third\x00", []string{"second", "third"}},
		{"\xff\x00\x00second\x00", []string{"second"}},
		{"first\x00\x00", nil},
		{"\x00", nil},
		{"line\nbreak\x00second\x00", []string{"line\nbreak", "second"}},
		{"first\x00\x00line\nbreak\x00", []string{"line\nbreak"}},
		{"", nil},
	} {
		got, err := ParseRemoteURLs(&CommandOutput{Stdout: []byte(tc.configured)})
		if err != nil || !slices.Equal(got, tc.want) {
			t.Errorf("ParseRemoteURLs(%q) = %q, %v, want %q", tc.configured, got, err, tc.want)
		}
	}
}

func TestLocalTrackingPreservesBranchWhitespace(t *testing.T) {
	const branch = "main\u00a0"
	const upstream = "https://github.com/acme/canonical.git"
	path := initializedTestRepository(t)
	runTestGit(t, path, "symbolic-ref", "HEAD", "refs/heads/"+branch)
	runTestGit(t, path, "remote", "add", "origin", "https://github.com/acme/app.git")
	runTestGit(t, path, "remote", "add", "upstream", upstream)
	runTestGit(t, path, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/"+branch)
	runTestGit(t, path, "config", "branch."+branch+".remote", "upstream")
	if source, err := ResolveLocalRepository(path, ProcessExecutor{}); err != nil || source.Remote != "upstream" {
		t.Errorf("current branch remote = %q, %v, want upstream", source.Remote, err)
	}
	if identity, err := IdentityFetchURL(path, ProcessExecutor{}); err != nil || identity == nil || *identity != upstream {
		t.Errorf("cached default branch did not select %q: %v", upstream, err)
	}
}

func TestRowTextShowsUnavailableFixBranch(t *testing.T) {
	status := ParseGitStatus("/work", "## unavailable-fix\x00", "")
	if got := status.RowText(); got != "⎇ unavailable-fix" {
		t.Errorf("row = %q", got)
	}
}
