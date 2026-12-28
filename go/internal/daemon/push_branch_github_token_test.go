//go:build !windows

package daemon

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// githubAppTransport answers the GitHub App token requests of one test
// process, so no request leaves it.
type githubAppTransport struct{ minted int }

func (g *githubAppTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	if request.URL.Host != "api.github.com" {
		return nil, errors.New("unexpected request to " + request.URL.Host)
	}
	status, body := http.StatusOK, `{"id":7,"permissions":{"contents":"write"}}`
	// The account uncovered has no installation of the App.
	for _, prefix := range []string{"/orgs/uncovered/", "/users/uncovered/", "/repos/uncovered/"} {
		if strings.HasPrefix(request.URL.Path, prefix) {
			status, body = http.StatusNotFound, `{}`
		}
	}
	if strings.HasSuffix(request.URL.Path, "/access_tokens") {
		g.minted++
		body = `{"token":"renewed-app-token","expires_at":"2099-01-01T00:00:00Z","permissions":{"contents":"write"}}`
	}
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    request,
	}, nil
}

// configureTestGithubApp configures a GitHub App whose API calls
// githubAppTransport answers.
func configureTestGithubApp(t *testing.T) *githubAppTransport {
	t.Helper()
	github := &githubAppTransport{}
	transport := http.DefaultTransport
	http.DefaultTransport = github
	t.Cleanup(func() { http.DefaultTransport = transport })
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	liveMust(t, err)
	keyPath := filepath.Join(t.TempDir(), "app.pem")
	liveMust(t, os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}), 0o600))
	_, _, err = core.ConfigUpdate(func(config *core.Config) (struct{}, error) {
		config.Github.App = &core.GithubAppConfig{AppID: 1, PrivateKeyPath: keyPath}
		return struct{}{}, nil
	})
	liveMust(t, err)
	return github
}

// stagingCounter stands in for staging the current build's worker on a fake
// SSH host: it only counts. The host has no pinned Windows store helper, so a
// step that needs one fails.
type stagingCounter struct {
	controlStager
	storeCalls atomic.Int64
}

func (s *stagingCounter) RunWindowsStoreOperation(core.CommandExecutor, *core.TargetsTargetLocator, []string) (core.CommandOutput, error) {
	s.storeCalls.Add(1)
	return core.CommandOutput{}, targets.ErrWindowsHelperUnavailable
}

func (s *stagingCounter) StageControlWorker(core.CommandExecutor, *core.TargetsTargetLocator, string, string) error {
	s.staged.Add(1)
	return nil
}

// A session in Error has no actor, so a branch push writes the renewed App
// token itself (#2600). The token travels on stdin, never in the command
// line, on a Windows target as on POSIX; a credential-free session must never
// hold the token. A Windows worker from before #2639 pushed with the
// account's Git sign-in; it refuses the option that asks for the session's,
// so the push runs on the current build's worker instead (#2639). A worker
// from before #3156 read the session's stored token, which a failed delivery
// leaves behind; it refuses the option that names the resolved credential, so
// the push runs on the current build's worker with the same input.
func TestABranchPushWritesARenewedTokenOnlyWhereTheSessionReadsOne(t *testing.T) {
	const child = "MJ_TEST_PUSH_BRANCH_GITHUB_TOKEN"
	if os.Getenv(child) == "" {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(daemonTestsModule, t.Name())).
			Env(child, "1").IsolatedStore(t.TempDir()))
		return
	}
	installIsolatedWriter(t)
	github := configureTestGithubApp(t)
	log := filepath.Join(t.TempDir(), "commands")
	t.Setenv("MJ_TEST_PUSH_BRANCH_LOG", log)
	stdin := filepath.Join(t.TempDir(), "token input")
	t.Setenv("MJ_TEST_PUSH_BRANCH_STDIN", stdin)
	pushInput := filepath.Join(t.TempDir(), "push input")
	t.Setenv("MJ_TEST_PUSH_BRANCH_PUSH_STDIN", pushInput)
	installWindowsOrderingSSH(t, t.TempDir(), `#!/bin/sh
for last; do :; done
printf '%s\n' "$last" >> "$MJ_TEST_PUSH_BRANCH_LOG"
case "$last" in *MJOLNIR-SSH-SESSION-STARTED*) echo MJOLNIR-SSH-SESSION-STARTED ;; esac
case "$last" in
  *mj-session-github-token*|*write-private-file*) cat >> "$MJ_TEST_PUSH_BRANCH_STDIN" ;;
  *hel-control*remove-worker-root-file*) exit 0 ;;
  *remove-worker-root-file*) echo "error: unrecognized subcommand 'remove-worker-root-file'" >&2; exit 2 ;;
  *hel-control*push-branch*) cat >> "$MJ_TEST_PUSH_BRANCH_PUSH_STDIN"; echo '{"remote":"origin","branch":"topic"}' ;;
  *push-branch*--session-git-environment*)
    echo "error: unexpected argument '--session-git-environment' found" >&2
    exit 2 ;;
  *push-branch*--github-credential*)
    echo "error: unexpected argument '--github-credential' found" >&2
    exit 2 ;;
  *push-branch*) echo '{"remote":"origin","branch":"topic"}' ;;
esac
`)

	workspace, err := store.CreateWorkspace("branch push")
	liveMust(t, err)

	for _, test := range []struct {
		name           string
		id             string
		os             core.SshHostOs
		root, checkout string
		credentialFree bool
		writesToken    bool
		removesToken   bool
		// credential is the push's --github-credential.
		credential string
	}{
		{"Windows", strings.Repeat("a", 32), core.SshHostOsWindows, `.local\share\hel\workspaces\`, `C:\Users\dev\checkout`, false, true, false, "token"},
		{"Windows outside the App", strings.Repeat("d", 32), core.SshHostOsWindows, `.local\share\hel\workspaces\`, `C:\Users\dev\checkout`, false, false, true, "target-login"},
		{"POSIX", strings.Repeat("b", 32), core.SshHostOsPosix, ".local/share/hel/workspaces/", "/home/dev/checkout", false, true, false, "token"},
		{"POSIX without GitHub credentials", strings.Repeat("c", 32), core.SshHostOsPosix, ".local/share/hel/workspaces/", "/home/dev/checkout", true, false, false, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			template := core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "host.test", Os: test.os}, WorkspacePrefix: strings.TrimRight(test.root, `\/`)}
			settings := core.TargetRuntimeSettingsFromTemplate(template)
			session := store.CheckpointTestSession(test.id)
			session.WorkspaceID = workspace.ID
			session.State = core.SessionStateError
			session.TargetTemplateID = "host"
			session.TargetRuntime = &settings
			session.Target = core.TargetLocatorSshBare{Host: "host.test", Workspace: test.root + test.id}
			session.NoGithubCredentials = test.credentialFree
			session.ProjectDirectory = &test.checkout
			session.Project = &core.ProjectBundleSnapshot{
				Bundle:     store.LocalBundle(test.checkout),
				Identities: map[string]core.RepositoryIdentity{"project": core.RepositoryIdentityLocal{Root: test.checkout}},
				NetworkSources: map[string]core.NetworkGitSource{
					"project": {FetchURL: "https://github.com/acme/widgets.git", PushURLs: []string{"https://github.com/acme/widgets.git"}},
				},
				PlainDirectories: []string{},
			}
			if test.removesToken {
				const remote = "https://github.com/uncovered/widgets.git"
				session.Project.NetworkSources["project"] = core.NetworkGitSource{FetchURL: remote, PushURLs: []string{remote}}
			}
			liveMust(t, store.SaveSession(&session))
			liveMust(t, os.WriteFile(log, nil, 0o600))
			liveMust(t, os.WriteFile(stdin, nil, 0o600))
			liveMust(t, os.WriteFile(pushInput, nil, 0o600))
			github.minted = 0

			backend := ApiBackend{sessions: client.NewSessionControl(noActorBackend{}), exports: stoppedExports{record: session}, rejectedLogins: &sessionruntime.DeliveryRegistry{}}
			stager := &stagingCounter{controlStager: controlStager{staged: new(atomic.Int64)}}
			pushed, err := backend.pushBranch(t.Context(), test.id, "topic", stager)
			commands, readErr := os.ReadFile(log)
			liveMust(t, readErr)
			if err != nil {
				t.Fatalf("push: %v\ntarget commands:\n%s", err, commands)
			}
			if pushed.Branch != "topic" || !strings.Contains(string(commands), "push-branch") {
				t.Fatalf("pushed %+v; target commands:\n%s", pushed, commands)
			}
			input, readErr := os.ReadFile(stdin)
			liveMust(t, readErr)
			if wrote := string(input) == "renewed-app-token\n"; wrote != test.writesToken {
				t.Errorf("wrote the token = %v (input %q), want %v; target commands:\n%s", wrote, input, test.writesToken, commands)
			}
			if pushed, readErr := os.ReadFile(pushInput); readErr != nil || (string(pushed) == "renewed-app-token") != test.writesToken {
				t.Errorf("the push read %q (%v); want the token = %v", pushed, readErr, test.writesToken)
			}
			windows := test.os.IsWindows()
			if asked := strings.Contains(string(commands), "--session-git-environment"); asked != windows {
				t.Errorf("asked for the session's Git setup = %v, want %v; target commands:\n%s", asked, windows, commands)
			}
			unquoted := strings.NewReplacer(`"`, "", "'", "").Replace(string(commands))
			named := strings.Contains(unquoted, "--github-credential "+test.credential)
			if strings.Contains(unquoted, "--github-credential") != (test.credential != "") || (test.credential != "" && !named) {
				t.Errorf("want the push to name the credential %q; target commands:\n%s", test.credential, commands)
			}
			if calls := stager.storeCalls.Load(); calls != 0 {
				t.Errorf("unexpected Windows store operations: %d", calls)
			}
			want := map[bool]int64{true: 1}[windows || test.credential != ""]
			if test.removesToken {
				want++
				beforePush, _, _ := strings.Cut(strings.ReplaceAll(string(commands), `"`, ""), "push-branch")
				removal := `hel-control.exe worker remove-worker-root-file --root .local\share\hel\workers\` + test.id + " --name github-token"
				if !strings.Contains(beforePush, removal) {
					t.Errorf("missing staged removal %q before push; target commands:\n%s", removal, commands)
				}
			}
			if staged := stager.staged.Load(); staged != want {
				t.Errorf("staged the current worker %d times, want %d; target commands:\n%s", staged, want, commands)
			}
			if strings.Contains(string(commands), "renewed-app-token") {
				t.Errorf("a target command line holds the token:\n%s", commands)
			}
			if !test.writesToken && github.minted != 0 {
				t.Errorf("asked GitHub for %d tokens that nothing uses", github.minted)
			}
		})
	}
}

// pushActorBackend is a live session's actor whose worker keeps its GitHub
// token at path.
type pushActorBackend struct {
	noActorBackend
	client.SessionHandleBackend
	path          string
	fails         bool
	unreachableID string
}

func (a pushActorBackend) FindSession(context.Context, string) (*client.SessionHandle, error) {
	handle := client.NewSessionHandle(a)
	return &handle, nil
}

func (a pushActorBackend) SyncGithubToken(ctx context.Context, token *string, writeRoot func(ctx context.Context, admission *core.ForegroundAdmission) error) error {
	if a.unreachableID != "" {
		admission, refusal := core.NewRecoveryGate().TryEnterForeground(a.unreachableID, "test push", core.LifecycleOriginPerson)
		if refusal != nil {
			return errors.New("test admission refused")
		}
		defer admission.Release()
		return writeRoot(ctx, admission)
	}
	if a.fails {
		return errors.New("permission denied")
	}
	if token == nil {
		return os.Remove(a.path)
	}
	return os.WriteFile(a.path, []byte(*token+"\n"), 0600)
}

// A local bare session in Error keeps its token file but no credential sync
// reaches it, so a branch push must refresh the token it is about to use: a
// renewed App token, or the token now in `[github] session_token_path`, which
// a person may have replaced since sync last wrote the session's copy. A push
// that needs no token still works when there is none to be had: the session
// of a directory project may push over SSH, to another directory, or to a
// repository that the App does not cover. Then the session must hold no token,
// as credential sync would leave it, and a live session follows the same rule
// through its actor (#2783). The push itself uses the credential the daemon
// resolved, never the session's copy, so a copy that could not be replaced or
// removed is never used (#3156): with no token, the target's own login; when
// the token cannot be resolved, no GitHub credential at all.
func TestALocalBareBranchPushRenewsTheTokenItUses(t *testing.T) {
	const child = "MJ_TEST_LOCAL_PUSH_BRANCH_GITHUB_TOKEN"
	if os.Getenv(child) == "" {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(daemonTestsModule, t.Name())).
			Env(child, "1").IsolatedStore(t.TempDir()))
		return
	}
	installIsolatedWriter(t)
	github := configureTestGithubApp(t)
	initial, err := core.ConfigLoad()
	liveMust(t, err)
	workspace, err := store.CreateWorkspace("local branch push")
	liveMust(t, err)

	const (
		pushes  = `echo '{"remote":"origin","branch":"topic"}'`
		expired = "expired-app-token\n"
	)
	for index, test := range []struct {
		name           string
		remote         string
		credentialFree bool
		push           string
		// configured is the text of `[github] session_token_path`, which
		// then supplies the token instead of the App; "missing" names a
		// file that is not there.
		configured string
		gh         string
		// token is the credential the push command observes.
		token string
		// refusal is the whole refusal, and failure the parts of a failure,
		// that a push which does not succeed reports.
		refusal string
		failure []string
	}{
		{name: "expired token", remote: "https://github.com/acme/widgets.git", push: pushes, token: "renewed-app-token"},
		{name: "without GitHub credentials", remote: "https://github.com/acme/widgets.git", credentialFree: true, push: pushes, token: expired},
		{name: "rotated configured token", remote: "https://github.com/acme/widgets.git", configured: "rotated-pat\n", push: pushes, token: "rotated-pat"},
		// The push's input is the token alone, so a token as long as a token
		// may be stays within the limit the worker reads it with.
		{name: "configured token at the size limit", remote: "https://github.com/acme/widgets.git", configured: strings.Repeat("p", core.MaxGithubTokenBytes), push: pushes, token: strings.Repeat("p", core.MaxGithubTokenBytes)},
		{name: "configured token without GitHub credentials", remote: "https://github.com/acme/widgets.git", configured: "rotated-pat\n", credentialFree: true, push: pushes, token: expired},
		{
			name: "missing configured token", remote: "https://github.com/acme/widgets.git", configured: "missing", token: "no credential",
			push:    "echo 'Git rejected it' >&2; exit 1",
			failure: []string{"Git rejected it", "session_token_path"},
		},
		{name: "SSH remote outside the App", remote: "git@github.com:uncovered/widgets.git", push: pushes, token: "target login"},
		{name: "directory remote", remote: "/srv/git/widgets.git", push: pushes, token: "target login"},
		{
			name: "no remote", token: "target login",
			push:    "echo 'no push remote configured'; exit " + strconv.Itoa(checkpoint.ExportRefusedExitCode),
			refusal: "no push remote configured",
		},
		{
			name: "rejected push outside the App", remote: "https://github.com/uncovered/widgets.git", token: "target login",
			push:    "echo 'Git rejected it' >&2; exit 1",
			failure: []string{"Git rejected it"},
		},
		{
			name: "gh lookup failed", remote: "https://github.com/acme/widgets.git", token: "no credential",
			gh:      "exit 17",
			push:    "echo 'Git rejected it' >&2; exit 1",
			failure: []string{"Git rejected it", "gh auth token: exit status: 17"},
		},
		{
			name: "gh confirmed logout", remote: "https://github.com/acme/widgets.git", token: "target login", push: pushes,
			gh: `
case "$*" in
  "auth token --hostname github.com") echo 'no oauth token found for github.com' >&2 ;;
  "config get user --host github.com") echo 'could not find key "user"' >&2 ;;
  *) exit 2 ;;
esac
exit 1`,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			id := strings.Repeat(strconv.FormatInt(int64(index), 16), 32)
			directory := t.TempDir()
			root := filepath.Join(directory, "workers", id)
			checkout := filepath.Join(directory, "checkout")
			liveMust(t, os.MkdirAll(root, 0o700))
			liveMust(t, exec.Command("git", "init", "-q", checkout).Run())
			if test.remote != "" {
				liveMust(t, exec.Command("git", "-C", checkout, "remote", "add", "origin", test.remote).Run())
			}
			var configured *string
			if test.configured != "" {
				path := filepath.Join(directory, "configured-token")
				if test.configured != "missing" {
					liveMust(t, os.WriteFile(path, []byte(test.configured), 0o600))
				}
				configured = &path
			}
			if test.gh != "" {
				t.Setenv("GH_TOKEN", "")
				t.Setenv("GITHUB_TOKEN", "")
				core.InstallFakeCommand(directory, "gh", `echo "$*" >> "$MJ_TEST_GH_CALLS"`+"\n"+test.gh)
				t.Setenv("PATH", directory+string(os.PathListSeparator)+os.Getenv("PATH"))
			}
			_, _, err := core.ConfigUpdate(func(config *core.Config) (struct{}, error) {
				config.Github.App = initial.Github.App
				if test.gh != "" {
					config.Github.App = nil
				}
				config.Github.SessionTokenPath = configured
				return struct{}{}, nil
			})
			liveMust(t, err)
			tokenPath := filepath.Join(root, "github-token")

			session := store.CheckpointTestSession(id)
			session.WorkspaceID = workspace.ID
			session.State = core.SessionStateError
			session.TargetTemplateID = "localhost"
			session.Target = core.TargetLocatorLocalBare{WorkerRoot: root}
			session.NoGithubCredentials = test.credentialFree
			session.ProjectDirectory = &checkout
			// The identity accepting the directory records: its network
			// remote, else its path.
			identity := core.RepositoryIdentityFromRemote(test.remote)
			if identity == nil {
				identity = core.RepositoryIdentityLocal{Root: checkout}
			}
			session.Project = &core.ProjectBundleSnapshot{
				Bundle:         store.LocalBundle(checkout),
				Identities:     map[string]core.RepositoryIdentity{"project": identity},
				NetworkSources: map[string]core.NetworkGitSource{},
			}
			liveMust(t, store.SaveSession(&session))

			modes := []string{"retained", "live", "live undeliverable"}
			if test.token == "target login" {
				modes = append(modes, "staged", "unremovable")
			}
			for _, mode := range append(modes, "unreachable") {
				t.Run(mode, func(t *testing.T) {
					calls := filepath.Join(directory, "gh-calls-"+mode)
					if test.gh != "" {
						t.Setenv("MJ_TEST_GH_CALLS", calls)
					}
					used := filepath.Join(directory, "used-token-"+mode)
					const remove = `remove-worker-root-file) rm -f "$4/$6" ;;`
					removal := remove
					switch mode {
					case "staged":
						removal = `remove-worker-root-file) echo 'error: unrecognized subcommand' >&2; exit 2 ;;`
					case "unremovable":
						removal = `remove-worker-root-file) echo 'permission denied' >&2; exit 1 ;;`
					}
					core.InstallScriptOnlyFake(root, "hel", `#!/bin/sh
case "$2" in
  `+removal+`
  push-branch)
    token=`+core.PosixQuote(tokenPath)+`
    credential=
    while [ $# -gt 0 ]; do
      if [ "$1" = --github-credential ]; then credential=$2; fi
      shift
    done
    case "$credential" in
      token) cat ;;
      target-login) printf 'target login' ;;
      none) printf 'no credential' ;;
      *) if test -e "$token"; then cat "$token"; else printf 'no token'; fi ;;
    esac > `+core.PosixQuote(used)+"\n"+test.push+`
    ;;
  *) exit 1 ;;
esac
`)
					github.minted = 0
					liveMust(t, os.WriteFile(tokenPath, []byte(expired), 0o600))
					var actors client.SessionControlBackend = noActorBackend{}
					switch mode {
					case "live":
						actors = pushActorBackend{path: tokenPath}
					case "unreachable":
						session.State = core.SessionStateRunning
						liveMust(t, store.SaveSession(&session))
						actors = pushActorBackend{unreachableID: id}
					case "live undeliverable":
						actors = pushActorBackend{path: tokenPath, fails: true}
					}
					backend := ApiBackend{sessions: client.NewSessionControl(actors), exports: stoppedExports{record: session}, rejectedLogins: &sessionruntime.DeliveryRegistry{}}
					var err error
					if mode == "staged" {
						stager := controlStager{script: "#!/bin/sh\ncase \"$2\" in " + remove + " *) exit 1 ;; esac\n", staged: new(atomic.Int64)}
						_, err = backend.pushBranch(t.Context(), id, "topic", stager)
						if got := stager.staged.Load(); got != 1 {
							t.Errorf("staged %d times, want 1", got)
						}
					} else {
						_, err = backend.PushBranch(t.Context(), id, "topic", true)
					}
					switch {
					case test.refusal != "":
						if reason, refused := exportErrorReason(t, err); !refused || reason != test.refusal {
							t.Errorf("push = %v, want the refusal %q", err, test.refusal)
						}
					case test.failure != nil:
						for _, text := range test.failure {
							if err == nil || !strings.Contains(err.Error(), text) {
								t.Errorf("push = %v, want %q in the failure", err, text)
							}
						}
					case err != nil:
						t.Errorf("push: %v", err)
					}
					token, err := os.ReadFile(used)
					if err != nil {
						t.Fatalf("the worker never pushed: %v", err)
					}
					if string(token) != test.token {
						t.Errorf("the push used %q, want %q", token, test.token)
					}
					// The push uses stdin even when delivery fails. Check the
					// session's copy separately, including withdrawal (#2784).
					stored, err := os.ReadFile(tokenPath)
					switch {
					case test.credentialFree || test.token == "no credential" || mode == "live undeliverable" || mode == "unremovable":
						if err != nil || string(stored) != expired {
							t.Errorf("expected unchanged worker token, read %q (%v)", stored, err)
						}
					case test.token == "target login":
						if !errors.Is(err, os.ErrNotExist) {
							t.Errorf("expected worker token removal, read error = %v", err)
						}
					case err != nil || string(stored) != test.token+"\n":
						t.Errorf("push used %q, worker root holds %q (%v)", token, stored, err)
					}
					if test.gh != "" {
						want := "auth token --hostname github.com\n"
						if test.token == "target login" {
							want += "config get user --host github.com\n"
						}
						got, err := os.ReadFile(calls)
						liveMust(t, err)
						if string(got) != want {
							t.Errorf("gh calls = %q, want %q", got, want)
						}
					}
					if (test.credentialFree || test.configured != "" || test.gh != "") && github.minted != 0 {
						t.Errorf("asked GitHub for %d tokens that nothing uses", github.minted)
					}
				})
			}
		})
	}
}

type pushExportsWithoutViewer struct{ delegationExports }

func (pushExportsWithoutViewer) RuntimeProjection() (wiretypes.RuntimeProjection, bool, error) {
	return wiretypes.RuntimeProjection{}, false, errors.New("viewer feed capture failed")
}

func TestPushBranchRefusesTransitionBeforeRecordChanges(t *testing.T) {
	const child = "MJ_TEST_PUSH_BRANCH_TRANSITION"
	if os.Getenv(child) == "" {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(daemonTestsModule, t.Name())).
			Env(child, "1").IsolatedStore(t.TempDir()))
		return
	}
	installIsolatedWriter(t)
	workspace, err := store.CreateWorkspace("branch push during suspend")
	liveMust(t, err)
	session := store.CheckpointTestSession(workerCommandTestSession)
	root := filepath.Join(t.TempDir(), session.ID)
	liveMust(t, os.MkdirAll(root, 0o700))
	checkout := t.TempDir()
	session.WorkspaceID = workspace.ID
	session.State = core.SessionStateRunning
	session.TargetTemplateID = "localhost"
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: root}
	session.NoGithubCredentials = true
	session.ProjectDirectory = &checkout
	session.Project = &core.ProjectBundleSnapshot{
		Bundle:         store.LocalBundle(checkout),
		Identities:     map[string]core.RepositoryIdentity{"project": core.RepositoryIdentityLocal{Root: checkout}},
		NetworkSources: map[string]core.NetworkGitSource{},
	}
	liveMust(t, store.SaveSession(&session))

	pushed := filepath.Join(root, "pushed")
	core.InstallScriptOnlyFake(root, "hel", `#!/bin/sh
test "$2" = push-branch || exit 1
touch `+core.PosixQuote(pushed)+`
echo '{"remote":"origin","branch":"topic"}'
`)
	records := core.NewStateState()
	records.Sessions.Insert(session.ID, session)
	state := testRuntimeStateHolding(t, records)
	feedWithOwner(state, func(owner *runtimeStateOwner) {
		owner.lifecycle[session.ID] = inertLifecycle(lifecycleKindSuspend, 0, nil)
	})
	exports := pushExportsWithoutViewer{delegationExports{state}}
	backend := NewApiBackend(client.NewSessionControl(noActorBackend{}), nil, exports)
	_, err = backend.PushBranch(t.Context(), session.ID, "topic", true)
	if reason, refused := exportErrorReason(t, err); !refused || reason != "a session transition is in progress" {
		t.Errorf("expected transition refusal, got %v", err)
	}
	if _, err := os.Stat(pushed); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected no worker push, stat = %v", err)
	}

	feedWithOwner(state, func(owner *runtimeStateOwner) { delete(owner.lifecycle, session.ID) })
	committed, err := store.SubscribeCommittedState()
	liveMust(t, err)
	state.committed = committed
	session.State = core.SessionStateError
	liveMust(t, store.SaveLifecycleSession(&session))
	_, err = backend.PushBranch(t.Context(), session.ID, "topic", true)
	liveMust(t, err)
	_, err = os.Stat(pushed)
	liveMust(t, err)
	liveMust(t, os.Remove(pushed))

	move := retainedStartupTestMove(&session)
	move.SourceTarget = session.Target
	liveMust(t, store.SaveMoveOperation(&move))
	_, err = store.BeginSessionDestroy(session.ID)
	liveMust(t, err)
	session.SetLastFailure(core.SessionFailureDestruction, "destroy failed")
	liveMust(t, store.SaveLifecycleSession(&session))
	snapshot := withOwner(state, (*runtimeStateOwner).committed)
	hold, _ := snapshot.RecoveryHolds.Get(session.ID)
	if active := snapshot.Moves.GetShared(session.ID); active == nil || !active.IsActive() || !hold.DestroyOnly() {
		t.Fatalf("expected retained active Move and Destroy-only hold, got %v and %v", active, hold)
	}
	want, _ := hold.Refusal(session.ID, nil)
	_, err = backend.PushBranch(t.Context(), session.ID, "topic", true)
	if reason, refused := exportErrorReason(t, err); !refused || reason != want.Message() {
		t.Errorf("expected %v, got %v", want, err)
	}
	if _, err := os.Stat(pushed); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected no worker push during Destroy recovery, stat = %v", err)
	}
}
