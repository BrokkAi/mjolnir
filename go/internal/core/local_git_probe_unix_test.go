//go:build unix

package core

import (
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"testing"
)

// When identity asks the remote for its default branch, the checkout's own
// Git configuration applies, as it does to a fetch there. Here that is an
// authorization header that only the checkout's configuration holds, as
// actions/checkout stores its token.
func TestProjectIdentityAsksTheRemoteWithTheCheckoutsGitConfiguration(t *testing.T) {
	root := t.TempDir()
	runTestGit(t, root, "init", "-q", "--bare", "-b", "main", "app.git")
	seed := initializedTestRepository(t)
	runTestGit(t, seed, "-c", "user.name=Project Test", "-c", "user.email=project@example.test", "commit", "-q", "--allow-empty", "-m", "base")
	runTestGit(t, seed, "push", "-q", filepath.Join(root, "app.git"), "main", "main:refs/heads/release")
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	const header = "Authorization: Bearer checkout-token"
	backend := &cgi.Handler{Path: git, Args: []string{"http-backend"}, Env: []string{"GIT_PROJECT_ROOT=" + root, "GIT_HTTP_EXPORT_ALL=1"}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer checkout-token" {
			http.Error(w, "missing authorization", http.StatusForbidden)
			return
		}
		backend.ServeHTTP(w, r)
	}))
	defer server.Close()
	const canonical = "git@github.com:acme/canonical.git"
	for _, test := range []struct {
		name  string
		setup [][]string
	}{
		{name: "no cached HEAD", setup: [][]string{{"remote", "set-head", "origin", "--delete"}}},
		{
			name: "a refspec changed after the clone",
			setup: [][]string{
				{"config", "--replace-all", "remote.origin.fetch", "+refs/heads/release:refs/remotes/origin/main"},
				{"remote", "add", "publish", "https://github.com/me/publish.git"},
				{"config", "branch.release.remote", "publish"},
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "checkout")
			runTestGit(t, root, "-c", "http.extraHeader="+header, "clone", "-q", server.URL+"/app.git", path)
			runTestGit(t, path, "config", "http.extraHeader", header)
			for _, args := range test.setup {
				runTestGit(t, path, args...)
			}
			runTestGit(t, path, "remote", "add", "upstream", canonical)
			runTestGit(t, path, "config", "branch.main.remote", "upstream")
			identity, err := IdentityFetchURL(path, ProcessExecutor{})
			if err != nil || identity == nil || *identity != canonical {
				t.Fatalf("identity = %v, %v, want %s", identity, err, canonical)
			}
		})
	}
}
