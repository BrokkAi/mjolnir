//go:build !windows

package daemon

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// githubAppTransport answers the GitHub App token requests of one test
// process, so no request leaves it.
type githubAppTransport struct{ minted int }

func (g *githubAppTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	if request.URL.Host != "api.github.com" {
		return nil, errors.New("unexpected request to " + request.URL.Host)
	}
	body := `{"id":7,"permissions":{"contents":"write"}}`
	if strings.HasSuffix(request.URL.Path, "/access_tokens") {
		g.minted++
		body = `{"token":"renewed-app-token","expires_at":"2099-01-01T00:00:00Z","permissions":{"contents":"write"}}`
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    request,
	}, nil
}

// A session in Error has no actor, so a branch push writes the renewed App
// token itself, with a POSIX script (#2600). A Windows host cannot run that
// script and its push does not read the file; a credential-free session must
// never hold the token.
func TestABranchPushWritesARenewedTokenOnlyWhereTheSessionReadsOne(t *testing.T) {
	const child = "MJ_TEST_PUSH_BRANCH_GITHUB_TOKEN"
	if os.Getenv(child) == "" {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(daemonTestsModule, t.Name())).
			Env(child, "1").IsolatedStore(t.TempDir()))
		return
	}
	installIsolatedWriter(t)
	github := &githubAppTransport{}
	transport := http.DefaultTransport
	http.DefaultTransport = github
	t.Cleanup(func() { http.DefaultTransport = transport })
	log := filepath.Join(t.TempDir(), "commands")
	t.Setenv("MJ_TEST_PUSH_BRANCH_LOG", log)
	installWindowsOrderingSSH(t, t.TempDir(), `#!/bin/sh
for last; do :; done
printf '%s\n' "$last" >> "$MJ_TEST_PUSH_BRANCH_LOG"
case "$last" in *MJOLNIR-SSH-SESSION-STARTED*) echo MJOLNIR-SSH-SESSION-STARTED ;; esac
case "$last" in
  *mj-session-github-token*) cat >> "$MJ_TEST_PUSH_BRANCH_LOG" ;;
  *push-branch*) echo '{"remote":"origin","branch":"topic"}' ;;
esac
`)

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	liveMust(t, err)
	keyPath := filepath.Join(t.TempDir(), "app.pem")
	liveMust(t, os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}), 0o600))
	_, _, err = core.ConfigUpdate(func(config *core.Config) (struct{}, error) {
		config.Github.App = &core.GithubAppConfig{AppID: 1, PrivateKeyPath: keyPath}
		return struct{}{}, nil
	})
	liveMust(t, err)
	workspace, err := store.CreateWorkspace("branch push")
	liveMust(t, err)

	for _, test := range []struct {
		name           string
		id             string
		os             core.SshHostOs
		root, checkout string
		credentialFree bool
		writesToken    bool
	}{
		{"Windows", strings.Repeat("a", 32), core.SshHostOsWindows, `.local\share\hel\workspaces\`, `C:\Users\dev\checkout`, false, false},
		{"POSIX", strings.Repeat("b", 32), core.SshHostOsPosix, ".local/share/hel/workspaces/", "/home/dev/checkout", false, true},
		{"POSIX without GitHub credentials", strings.Repeat("c", 32), core.SshHostOsPosix, ".local/share/hel/workspaces/", "/home/dev/checkout", true, false},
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
			liveMust(t, store.SaveSession(&session))
			liveMust(t, os.WriteFile(log, nil, 0o600))
			github.minted = 0

			backend := ApiBackend{sessions: client.NewSessionControl(noActorBackend{}), exports: stoppedExports{record: session}}
			pushed, err := backend.PushBranch(t.Context(), test.id, "topic")
			commands, readErr := os.ReadFile(log)
			liveMust(t, readErr)
			if err != nil {
				t.Fatalf("push: %v\ntarget commands:\n%s", err, commands)
			}
			if pushed.Branch != "topic" || !strings.Contains(string(commands), "push-branch") {
				t.Fatalf("pushed %+v; target commands:\n%s", pushed, commands)
			}
			if wrote := strings.Contains(string(commands), "renewed-app-token\n"); wrote != test.writesToken {
				t.Errorf("wrote the token = %v, want %v; target commands:\n%s", wrote, test.writesToken, commands)
			}
			if !test.writesToken && github.minted != 0 {
				t.Errorf("asked GitHub for %d tokens that nothing uses", github.minted)
			}
		})
	}
}
