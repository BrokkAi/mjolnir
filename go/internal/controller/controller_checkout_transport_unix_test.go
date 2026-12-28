//go:build unix

package controller

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// transportOnlyCheckout is a checkout whose origin, fakehost:remote.git,
// plain Git reaches only through the checkout's own configuration: a
// core.sshCommand relative to the worktree root, ssh.variant, and an
// insteadOf rule that matches its own result, so the accepted URL, which
// `remote get-url` printed, is rewritten again when given back to Git.
// head and next are commits on the remote's main and topic.
func transportOnlyCheckout(t *testing.T, mode string) (checkout, accepted, head, next string) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	global := filepath.Join(t.TempDir(), "gitconfig")
	t.Setenv("GIT_CONFIG_GLOBAL", global)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_SSH_COMMAND", "")
	requireNoError(t, os.Unsetenv("GIT_SSH_COMMAND"))
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	remote := filepath.Join(root, "remote.git")
	checkout = filepath.Join(root, "checkout")
	store.TestGit(root, []string{"init", "-q", "--bare", remote})
	store.TestGit(remote, []string{"config", "uploadpack.allowAnySHA1InWant", "true"})
	store.TestGit(root, []string{"init", "-q", checkout})
	commit := func() string {
		store.TestGit(checkout, []string{"-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "--allow-empty", "-m", "commit"})
		return strings.TrimSpace(store.TestGit(checkout, []string{"rev-parse", "HEAD"}))
	}
	head = commit()
	store.TestGit(checkout, []string{"push", "-q", remote, "HEAD:refs/heads/main"})
	next = commit()
	store.TestGit(checkout, []string{"push", "-q", remote, "HEAD:refs/heads/topic"})
	requireNoError(t, os.WriteFile(filepath.Join(checkout, ".git", "fake-ssh"), []byte("#!/bin/sh\nfor last; do :; done\nexec sh -c \"$last\"\n"), 0o755))
	store.TestGit(checkout, []string{"remote", "add", "origin", "fakehost:remote.git"})
	config := func(args ...string) { store.TestGit(checkout, append([]string{"config"}, args...)) }
	file := filepath.Join(checkout, ".git", "config")
	if mode != "local" {
		file = filepath.Join(root, "transport.inc")
		condition := "gitdir:" + root + "/"
		if mode == "onbranch" {
			store.TestGit(checkout, []string{"branch", "-m", "feature/x"})
			condition = "onbranch:feature/**"
		}
		config("--file", global, "includeIf."+condition+".path", file)
	}
	config("--file", file, "core.sshCommand", ".git/fake-ssh")
	config("--file", file, "ssh.variant", "simple")
	config("--file", file, "url.fakehost:"+root+"/.insteadOf", "fakehost:")
	accepted = strings.TrimSpace(store.TestGit(checkout, []string{"remote", "get-url", "origin"}))
	return checkout, accepted, head, next
}

func checkoutDigest(t *testing.T, dir string) string {
	t.Helper()
	var digest strings.Builder
	requireNoError(t, filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		content, err := os.ReadFile(path)
		digest.WriteString(path + "\x00" + string(content) + "\x00")
		return err
	}))
	return digest.String()
}

// Fetch source history with the local checkout's transport configuration
// (#3131) without changing that checkout. The SSH command is a shell script.
func TestCheckpointBaseCheckUsesTheCheckoutsTransportConfiguration(t *testing.T) {
	for _, mode := range []string{"local", "gitdir", "onbranch"} {
		t.Run(mode, func(t *testing.T) {
			checkout, accepted, head, next := transportOnlyCheckout(t, mode)
			tip := strings.Repeat("a", 40)
			archived := checkpoint.CheckpointRepositoryBundle{
				Metadata:        core.RepositoryMetadata{HeadCommit: tip},
				CommittedBundle: []byte("# v2 git bundle\n-" + head + " main\n-" + next + " topic\n" + tip + " HEAD\n\nPACKnot-read"),
			}
			before := checkoutDigest(t, checkout)
			missing, found, err := checkpointSourceMissingCommit(&core.ProjectRepository{Local: &checkout}, &core.NetworkGitSource{FetchURL: accepted}, &archived, core.ProcessExecutor{}, core.FixedGithubToken(nil))
			requireNoError(t, err)
			if found {
				t.Fatalf("missing commit %s", missing)
			}
			if checkoutDigest(t, checkout) != before {
				t.Fatal("the base check changed the checkout")
			}
		})
	}
}

// The publication check asks how Git rewrites the source and reads the
// advertisement with the configuration of the repository's local checkout
// (#3131). Both read the same configuration and address, so a URL the
// checkout's insteadOf rule rewrites fails the identity check instead of
// validating one URL while the refs come from another. Unix only: the SSH
// command is a shell script.
func TestWorkspacePublicationUsesTheCheckoutsTransportConfiguration(t *testing.T) {
	checkout, accepted, head, _ := transportOnlyCheckout(t, "local")
	before := checkoutDigest(t, checkout)
	check := func(fetchURL string) error {
		project := core.ProjectBundleSnapshot{
			Bundle:         core.ProjectBundle{Repositories: []core.ProjectRepository{{ID: "app", Local: &checkout}}},
			NetworkSources: map[string]core.NetworkGitSource{"app": {FetchURL: fetchURL}},
		}
		evidence := map[string][]publicationEvidence{"app": {{origin: fetchURL, heads: []string{head}}}}
		return checkWorkspacePublication(core.ProcessExecutor{}, &project, evidence)
	}
	requireNoError(t, check(accepted))
	if err := check("fakehost:remote.git"); err == nil || !strings.Contains(err.Error(), "identity") {
		t.Fatalf("a URL the checkout rewrites: %v, want the identity check to fail", err)
	}
	if checkoutDigest(t, checkout) != before {
		t.Fatal("the publication check changed the checkout")
	}
}

// A bare local repository has no worktree configuration for the network
// probe, but its objects still show that a saved commit is an ancestor of
// a published branch when no cache mirror exists.
func TestWorkspacePublicationWalksABareLocalRepository(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	root := t.TempDir()
	t.Setenv("HOME", filepath.Join(root, "home"))
	remote := filepath.Join(root, "remote.git")
	work := filepath.Join(root, "work")
	store.TestGit(root, []string{"init", "-q", "--bare", remote})
	store.TestGit(root, []string{"init", "-q", work})
	commit := func() string {
		store.TestGit(work, []string{"-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "--allow-empty", "-m", "commit"})
		return strings.TrimSpace(store.TestGit(work, []string{"rev-parse", "HEAD"}))
	}
	saved := commit()
	commit()
	store.TestGit(work, []string{"push", "-q", remote, "HEAD:refs/heads/main"})
	bare := filepath.Join(root, "bare.git")
	store.TestGit(root, []string{"clone", "-q", "--bare", remote, bare})
	ssh := filepath.Join(root, "fake-ssh")
	requireNoError(t, os.WriteFile(ssh, []byte("#!/bin/sh\nfor last; do :; done\nexec sh -c \"$last\"\n"), 0o755))
	t.Setenv("GIT_SSH_COMMAND", ssh)
	t.Setenv("GIT_SSH_VARIANT", "simple")
	url := "fakehost:" + remote
	project := core.ProjectBundleSnapshot{
		Bundle:         core.ProjectBundle{Repositories: []core.ProjectRepository{{ID: "app", Local: &bare}}},
		NetworkSources: map[string]core.NetworkGitSource{"app": {FetchURL: url}},
	}
	evidence := map[string][]publicationEvidence{"app": {{origin: url, heads: []string{saved}}}}
	requireNoError(t, checkWorkspacePublication(core.ProcessExecutor{}, &project, evidence))
}

type publicationConfigEditor struct {
	core.ProcessExecutor
	edit func()
}

func (e *publicationConfigEditor) Execute(cmd *core.CommandSpec) (core.CommandOutput, error) {
	if e.edit != nil && slices.Contains(cmd.Args, "ls-remote") && slices.Contains(cmd.Args, "--refs") {
		e.edit()
		e.edit = nil
	}
	return e.ProcessExecutor.Execute(cmd)
}

func TestClonePublicationUsesVerifiedOrigin(t *testing.T) {
	testPublicationEndpoint(t, true)
}

func TestClonePublicationTimeoutRemovesWorkerConfig(t *testing.T) {
	checkout, origin, _, _ := transportOnlyCheckout(t, "local")
	cmd := publicationProbeCommand(core.ManagedWorktreeTargetLocal{}, core.TestWorkerExecutable(), checkout, origin, false)
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	// Even if the worker is killed without stopping Git, release the
	// transport when the test removes its marker.
	requireNoError(t, os.WriteFile(filepath.Join(checkout, ".git", "fake-ssh"), []byte(`#!/bin/sh
marker="$TMPDIR/started"
: > "$marker" || exit 1
for i in 1 2 3 4 5 6 7 8 9 10; do
    test -f "$marker" || exit 1
    sleep 1
done
exit 1
`), 0o755))
	out, err := core.CancellableProcessExecutorWithTimeout(2 * time.Second).Execute(&cmd)
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("expected timeout, got %v, stderr %q", err, out.Stderr)
	}
	if _, err := os.Stat(filepath.Join(tmp, "started")); err != nil {
		t.Fatalf("transport never started: %v", err)
	}
	entries, err := os.ReadDir(tmp)
	requireNoError(t, err)
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "publication-config-") {
			t.Errorf("worker left %s after timeout", entry.Name())
		}
	}
}

func TestWorkspacePublicationReadsIdentityAndRefsFromOneConfiguration(t *testing.T) {
	testPublicationEndpoint(t, false)
}

// Editing the checkout after Git verifies the URL must never let another
// repository's refs count as proof of publication (#3190, #3303).
func testPublicationEndpoint(t *testing.T, clone bool) {
	for _, mode := range []string{"remote-url", "insteadof"} {
		t.Run(mode, func(t *testing.T) {
			checkout, accepted, published, _ := transportOnlyCheckout(t, "local")
			evil := filepath.Join(filepath.Dir(checkout), "evil.git")
			store.TestGit(checkout, []string{"init", "-q", "--bare", evil})
			store.TestGit(checkout, []string{"-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "--allow-empty", "-m", "only on evil"})
			head := strings.TrimSpace(store.TestGit(checkout, []string{"rev-parse", "HEAD"}))
			store.TestGit(checkout, []string{"push", "-q", evil, "HEAD:refs/heads/main"})

			executor := &publicationConfigEditor{edit: func() {
				if mode == "remote-url" {
					store.TestGit(checkout, []string{"config", "remote.origin.url", "fakehost:evil.git"})
				} else {
					store.TestGit(checkout, []string{"config", "url.fakehost:" + evil + ".insteadOf", "fakehost:remote.git"})
				}
				if got := strings.TrimSpace(store.TestGit(checkout, []string{"remote", "get-url", "origin"})); got != "fakehost:"+evil {
					t.Fatalf("edited origin resolves to %q, want fakehost:%s", got, evil)
				}
			}}
			if clone {
				refs, err := core.PublicationProbe{Repository: checkout}.Run(executor, accepted)
				requireNoError(t, err)
				if executor.edit != nil || !strings.Contains(string(refs), published+"\trefs/heads/main") || strings.Contains(string(refs), head) {
					t.Fatalf("expected only the verified origin's refs, got %q", refs)
				}
				return
			}
			project := core.ProjectBundleSnapshot{
				Bundle:         core.ProjectBundle{Repositories: []core.ProjectRepository{{ID: "app", Local: &checkout}}},
				NetworkSources: map[string]core.NetworkGitSource{"app": {FetchURL: accepted}},
			}
			evidence := map[string][]publicationEvidence{"app": {{origin: accepted, heads: []string{head}}}}
			err := checkWorkspacePublication(executor, &project, evidence)
			if executor.edit != nil {
				t.Fatal("publication check never read the advertisement")
			}
			if err == nil {
				t.Fatal("publication check accepted a commit pushed only to evil.git")
			}
		})
	}
}

// An upload-pack that the checkout's SSH command runs on this machine reads
// its own repository's settings and the user's, as without the copy of the
// checkout's configuration the check reads (#3190), and not the
// checkout's: a rule there that hides every branch from clients must not
// hide the published commit.
func TestWorkspacePublicationLeavesTheCheckoutsSettingsOutOfALocalUploadPack(t *testing.T) {
	checkout, accepted, head, _ := transportOnlyCheckout(t, "local")
	store.TestGit(checkout, []string{"config", "uploadpack.hideRefs", "refs/heads"})
	project := core.ProjectBundleSnapshot{
		Bundle:         core.ProjectBundle{Repositories: []core.ProjectRepository{{ID: "app", Local: &checkout}}},
		NetworkSources: map[string]core.NetworkGitSource{"app": {FetchURL: accepted}},
	}
	evidence := map[string][]publicationEvidence{"app": {{origin: accepted, heads: []string{head}}}}
	requireNoError(t, checkWorkspacePublication(core.ProcessExecutor{}, &project, evidence))
}

// A remote whose URL only a file under .git/remotes gives, with a fetch
// refspec in the checkout's configuration, is not in the copy of the
// configuration the publication check reads (#3190). The check then
// contacts the accepted URL itself, as it does when no remote leads to it.
func TestWorkspacePublicationReachesALegacyRemoteByItsURL(t *testing.T) {
	checkout, _, head, _ := transportOnlyCheckout(t, "local")
	root := filepath.Dir(checkout)
	store.TestGit(checkout, []string{"config", "--unset", "url.fakehost:" + root + "/.insteadOf"})
	store.TestGit(checkout, []string{"config", "--unset", "remote.origin.url"})
	accepted := "fakehost:" + root + "/remote.git"
	remotes := filepath.Join(checkout, ".git", "remotes")
	requireNoError(t, os.MkdirAll(remotes, 0o755))
	requireNoError(t, os.WriteFile(filepath.Join(remotes, "origin"), []byte("URL: "+accepted+"\n"), 0o644))
	if got := strings.TrimSpace(store.TestGit(checkout, []string{"remote", "get-url", "origin"})); got != accepted {
		t.Fatalf("the legacy origin resolves to %q, want %s", got, accepted)
	}
	project := core.ProjectBundleSnapshot{
		Bundle:         core.ProjectBundle{Repositories: []core.ProjectRepository{{ID: "app", Local: &checkout}}},
		NetworkSources: map[string]core.NetworkGitSource{"app": {FetchURL: accepted}},
	}
	evidence := map[string][]publicationEvidence{"app": {{origin: accepted, heads: []string{head}}}}
	requireNoError(t, checkWorkspacePublication(core.ProcessExecutor{}, &project, evidence))
}

type checkpointConfigEditor struct {
	core.ProcessExecutor
	edit          func()
	listed        string
	shallowFailed bool
}

func (e *checkpointConfigEditor) Execute(cmd *core.CommandSpec) (core.CommandOutput, error) {
	out, err := e.ProcessExecutor.Execute(cmd)
	if cmd.Purpose == "list checkpoint source refs" && err == nil && out.Status == 0 {
		e.listed = string(out.Stdout)
		if e.edit != nil {
			e.edit()
			e.edit = nil
		}
	}
	if slices.Contains(cmd.Args, "--depth=1") && out.Status != 0 {
		e.shallowFailed = true
	}
	return out, err
}

// The history retry must still contact the source that advertised the tips,
// even if the checkout's origin changes in between (#3303).
func TestCheckpointHistoryRetryKeepsAdvertisedSource(t *testing.T) {
	for _, mode := range []string{"GIT_TEMPLATE_DIR", "init.templateDir"} {
		t.Run(mode, func(t *testing.T) {
			checkout, accepted, head, next := transportOnlyCheckout(t, "local")
			t.Setenv("GIT_SSH", "false") // Never use real SSH if the retry loses core.sshCommand.
			root := filepath.Dir(checkout)
			store.TestGit(root, []string{"init", "-q", "--bare", "other.git"})
			template := filepath.Join(root, "template")
			requireNoError(t, os.MkdirAll(template, 0o755))
			requireNoError(t, os.WriteFile(filepath.Join(template, "config"), []byte("[remote \"origin\"]\n\turl = fakehost:other.git\n"), 0o644))
			if mode == "GIT_TEMPLATE_DIR" {
				t.Setenv("GIT_TEMPLATE_DIR", template)
			}
			executor := &checkpointConfigEditor{edit: func() {
				store.TestGit(checkout, []string{"remote", "set-url", "origin", "fakehost:other.git"})
				if mode == "init.templateDir" {
					store.TestGit(checkout, []string{"config", "--global", "init.templateDir", template})
				}
				// Force the shallow fetch to fail. Both commits remain reachable via topic.
				store.TestGit(filepath.Join(root, "remote.git"), []string{"update-ref", "-d", "refs/heads/main"})
			}}
			tip := strings.Repeat("a", 40)
			archived := checkpoint.CheckpointRepositoryBundle{
				Metadata:        core.RepositoryMetadata{HeadCommit: tip},
				CommittedBundle: []byte("# v2 git bundle\n-" + head + " main\n-" + next + " topic\n" + tip + " HEAD\n\nPACKnot-read"),
			}
			missing, found, err := checkpointSourceMissingCommit(&core.ProjectRepository{Local: &checkout}, &core.NetworkGitSource{FetchURL: accepted}, &archived, executor, core.FixedGithubToken(nil))
			if executor.edit != nil {
				t.Fatalf("source listing did not trigger the origin mutation, got %v", err)
			}
			if !strings.Contains(executor.listed, next) {
				t.Fatalf("source listing from the advertised repository omitted %s: %q", next, executor.listed)
			}
			if !executor.shallowFailed {
				t.Fatalf("expected the shallow fetch to fail before the history retry, got %v", err)
			}
			requireNoError(t, err)
			if found {
				t.Fatalf("missing commit %s", missing)
			}
		})
	}
}
