package sessionruntime

import (
	"context"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// The directory of an SSH bare session is on the SSH host. Choosing its App
// installation must never read the same path on the daemon's machine: the
// path may be missing here, or name another repository here (#2671).
func TestAnSSHBareSessionTokenNeverReadsTheDaemonsCopyOfItsPath(t *testing.T) {
	shadow := filepath.Join(t.TempDir(), "checkout")
	for _, args := range [][]string{
		{"init", "-q", shadow},
		{"-C", shadow, "remote", "add", "origin", "https://github.com/wrong/other.git"},
	} {
		if output, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, output)
		}
	}
	sshTarget := core.TargetLocatorSshBare{Host: "devbox", Workspace: "/home/dev/.mj/workspaces/s"}
	missing := filepath.Join(t.TempDir(), "absent")
	acme := core.RepositoryIdentityGithub{Owner: "acme", Repository: "widgets"}
	for _, test := range []struct {
		name   string
		path   string
		target core.TargetLocator
		// identity is what the SSH host's checkout resolved to when the
		// directory was accepted.
		identity core.RepositoryIdentity
		// noToken is whether the session has no repository on GitHub.
		noToken bool
	}{
		{name: "missing here", path: missing, target: sshTarget, identity: acme},
		{name: "missing here before placement", path: missing, identity: acme},
		{name: "another repository here", path: shadow, target: sshTarget, identity: acme},
		{name: "another repository here before placement", path: shadow, identity: acme},
		{
			name: "GitHub over port 443", path: shadow, target: sshTarget,
			identity: core.RepositoryIdentityFromRemote("ssh://git@ssh.github.com:443/acme/widgets.git"),
		},
		{
			name: "no network remote there", path: shadow, target: sshTarget,
			identity: core.RepositoryIdentityRemoteDirectory{Host: "devbox", Root: shadow}, noToken: true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			fake := newFakeGithub(1_800_000_000)
			base := startFakeGithub(t, fake)
			app := githubAppTestConfig()
			app.Installations = map[string]uint64{"acme": 11, "wrong": 22}
			config := core.DefaultConfig()
			config.Github.App = &app
			config.Targets["devbox"] = core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "devbox"}}
			installSharedTestProvider(t, &app, seededProvider(t, app, base, fixedClock(1_800_000_000)))

			path := test.path
			state := core.NewStateState()
			state.Sessions.Insert("s", core.SessionRecord{
				ID:               "s",
				BundleID:         "widgets",
				TargetTemplateID: "devbox",
				Target:           test.target,
				ProjectDirectory: &path,
				Project: &core.ProjectBundleSnapshot{
					Bundle: core.ProjectBundle{
						PrimaryRepo:  "widgets",
						Repositories: []core.ProjectRepository{{ID: "widgets", Local: &path, Destination: "widgets"}},
					},
					Identities:     map[string]core.RepositoryIdentity{"widgets": test.identity},
					NetworkSources: map[string]core.NetworkGitSource{},
				},
			})
			token, err := AppTokenForSession(context.Background(), &config, &state, "s")
			if err != nil {
				t.Fatal(err)
			}
			want := [][]string{{"widgets"}}
			if test.noToken {
				want = nil
				if token != nil {
					t.Fatalf("token = %q, want none", *token)
				}
			} else if token == nil {
				t.Fatal("no token")
			}
			if got := fake.recordedScopes(); !reflect.DeepEqual(got, want) {
				t.Fatalf("minted for %v, want %v", got, want)
			}
		})
	}
}

// Repository source preflight needs a token for every repository the
// accepted project has on GitHub, including a directory project whose
// accepted network source is a GitHub origin (#2923), and none for a
// repository whose origin was repaired away from GitHub.
func TestRepositoryPreflightTokenCoversTheAcceptedProjectsGithubRepositories(t *testing.T) {
	path := filepath.Join(t.TempDir(), "checkout")
	acme := core.RepositoryIdentityGithub{Owner: "acme", Repository: "widgets"}
	for _, test := range []struct {
		name   string
		source string
		// want is the repository scope minted; nil means no token.
		want [][]string
	}{
		{name: "GitHub origin", source: "https://github.com/acme/widgets.git", want: [][]string{{"widgets"}}},
		{name: "origin repaired off GitHub", source: "https://gitlab.example.com/acme/widgets.git"},
	} {
		t.Run(test.name, func(t *testing.T) {
			fake := newFakeGithub(1_800_000_000)
			base := startFakeGithub(t, fake)
			app := githubAppTestConfig()
			app.Installations = map[string]uint64{"acme": 11}
			config := core.DefaultConfig()
			config.Github.App = &app
			installSharedTestProvider(t, &app, seededProvider(t, app, base, fixedClock(1_800_000_000)))

			state := core.NewStateState()
			state.Sessions.Insert("s", core.SessionRecord{
				ID:       "s",
				BundleID: "widgets",
				Project: &core.ProjectBundleSnapshot{
					Bundle: core.ProjectBundle{
						PrimaryRepo:  "widgets",
						Repositories: []core.ProjectRepository{{ID: "widgets", Local: &path, Destination: "widgets"}},
					},
					Identities:     map[string]core.RepositoryIdentity{"widgets": acme},
					NetworkSources: map[string]core.NetworkGitSource{"widgets": {FetchURL: test.source}},
				},
			})
			token, err := TokenForRepositoryPreflight(context.Background(), &config, &state, "s")
			if err != nil {
				t.Fatal(err)
			}
			if (token != nil) != (test.want != nil) {
				t.Fatalf("token = %v, want a token: %v", token, test.want != nil)
			}
			if got := fake.recordedScopes(); !reflect.DeepEqual(got, test.want) {
				t.Fatalf("minted for %v, want %v", got, test.want)
			}
		})
	}
}

// installSharedTestProvider makes provider the shared provider of app for
// the rest of the test.
func installSharedTestProvider(t *testing.T, app *core.GithubAppConfig, provider *GithubAppTokenProvider) {
	t.Helper()
	key, err := core.SerdeJSON(app)
	if err != nil {
		t.Fatal(err)
	}
	sharedGithubAppProvidersMu.Lock()
	previous, had := sharedGithubAppProviders[string(key)]
	sharedGithubAppProviders[string(key)] = provider
	sharedGithubAppProvidersMu.Unlock()
	t.Cleanup(func() {
		sharedGithubAppProvidersMu.Lock()
		defer sharedGithubAppProvidersMu.Unlock()
		if had {
			sharedGithubAppProviders[string(key)] = previous
		} else {
			delete(sharedGithubAppProviders, string(key))
		}
	})
}
