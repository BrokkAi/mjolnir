package sessionruntime

import (
	"context"
	"os/exec"
	"reflect"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport"
)

// A local bare session in a clone of an empty GitHub repository has no
// first commit, so it is accepted as a plain directory. It still works on
// that GitHub repository and needs its App token (#2815).
// Hard-won: #2815: a local bare session in an empty GitHub clone got no App token
func TestAPlainDirectoryClonedFromAnEmptyGithubRepositoryGetsItsAppToken(t *testing.T) {
	for _, test := range []struct {
		name string
		// remotes are `git remote add` arguments; none for no remote.
		remotes [][2]string
		// pushOnly is a remote with a push URL and no fetch URL.
		pushOnly string
		// recorded is the source the project records, without
		// credentials; empty for none.
		recorded string
		// minted is the repository the token covers; empty for none.
		minted string
	}{
		{name: "HTTPS origin", remotes: [][2]string{{"origin", "https://github.com/acme/widgets.git"}}, recorded: "https://github.com/acme/widgets.git", minted: "widgets"},
		{name: "HTTPS origin with credentials", remotes: [][2]string{{"origin", "https://user:secret-token@github.com/acme/widgets.git"}}, recorded: "https://github.com/acme/widgets.git", minted: "widgets"},
		{name: "SSH origin", remotes: [][2]string{{"origin", "git@github.com:acme/widgets.git"}}, recorded: "https://github.com/acme/widgets.git", minted: "widgets"},
		{name: "SSH URL origin", remotes: [][2]string{{"origin", "ssh://git@github.com/acme/widgets.git"}}, recorded: "https://github.com/acme/widgets.git", minted: "widgets"},
		{name: "SSH URL origin with a password", remotes: [][2]string{{"origin", "ssh://user:secret-token@github.com/acme/widgets.git"}}, recorded: "https://github.com/acme/widgets.git", minted: "widgets"},
		{name: "GitHub over port 443", remotes: [][2]string{{"origin", "ssh://git@ssh.github.com:443/acme/widgets.git"}}, recorded: "ssh://ssh.github.com:443/acme/widgets.git", minted: "widgets"},
		{name: "origin among several", remotes: [][2]string{{"fork", "https://github.com/wrong/other.git"}, {"origin", "https://github.com/acme/widgets.git"}}, recorded: "https://github.com/acme/widgets.git", minted: "widgets"},
		{name: "several remotes without origin", remotes: [][2]string{{"one", "https://github.com/acme/widgets.git"}, {"two", "https://github.com/wrong/other.git"}}},
		{name: "HTTPS origin with a token query", remotes: [][2]string{{"origin", "https://github.com/acme/widgets.git?access_token=secret-token"}}, recorded: "https://github.com/acme/widgets.git", minted: "widgets"},
		{name: "origin elsewhere", remotes: [][2]string{{"origin", "https://user:secret-token@gitlab.example.test/acme/widgets.git"}}, recorded: "https://gitlab.example.test/acme/widgets.git"},
		{name: "filesystem origin", remotes: [][2]string{{"origin", "/srv/git/widgets.git"}}},
		{name: "push-only origin", pushOnly: "https://github.com/acme/widgets.git"},
		{name: "no remote"},
	} {
		t.Run(test.name, func(t *testing.T) {
			directory := t.TempDir()
			runGitForTest(t, "init", "-q", directory)
			for _, remote := range test.remotes {
				runGitForTest(t, "-C", directory, "remote", "add", remote[0], remote[1])
			}
			if test.pushOnly != "" {
				runGitForTest(t, "-C", directory, "config", "remote.origin.pushurl", test.pushOnly)
			}
			resolved, err := core.ResolveLocalDirectory(directory, core.ProcessExecutor{})
			if err != nil {
				t.Fatal(err)
			}
			project := mjimport.DirectorySnapshot(&resolved)
			if !project.PrimaryIsPlainDirectory() {
				t.Fatalf("project is not a plain directory: %#v", project)
			}
			if _, local := project.Identities[project.Bundle.PrimaryRepo].(core.RepositoryIdentityLocal); !local {
				t.Fatalf("identity = %#v, want the directory's path", project.Identities)
			}
			var recorded string
			if source := project.NetworkSource(project.Bundle.PrimaryRepo); source != nil {
				recorded = source.FetchURL
			}
			if recorded != test.recorded || len(project.NetworkSources) > 1 {
				t.Fatalf("recorded sources = %+v, want %q", project.NetworkSources, test.recorded)
			}
			if _, err := project.Key(); err != nil {
				t.Fatal(err)
			}
			encoded, err := core.SerdeJSON(project)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(encoded), "secret-token") {
				t.Fatalf("project records credentials: %s", encoded)
			}

			fake := newFakeGithub(1_800_000_000)
			base := startFakeGithub(t, fake)
			app := githubAppTestConfig()
			app.Installations = map[string]uint64{"acme": 11, "wrong": 22}
			config := core.DefaultConfig()
			config.Github.App = &app
			installSharedTestProvider(t, &app, seededProvider(t, app, base, fixedClock(1_800_000_000)))
			state := core.NewStateState()
			state.Sessions.Insert("s", core.SessionRecord{
				ID:               "s",
				BundleID:         project.Bundle.PrimaryRepo,
				TargetTemplateID: "local",
				ProjectDirectory: &directory,
				Project:          &project,
			})
			token, err := AppTokenForSession(context.Background(), &config, &state, "s")
			if err != nil {
				t.Fatal(err)
			}
			var want [][]string
			if test.minted != "" {
				want = [][]string{{test.minted}}
				if token == nil {
					t.Fatalf("no token; project repositories = %v", project.GithubRepositories())
				}
			} else if token != nil {
				t.Fatalf("token = %q, want none", *token)
			}
			if got := fake.recordedScopes(); !reflect.DeepEqual(got, want) {
				t.Fatalf("minted for %v, want %v", got, want)
			}
		})
	}
}

func runGitForTest(t *testing.T, args ...string) {
	t.Helper()
	if output, err := exec.Command("git", args...).CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v: %s", args, err, output)
	}
}
