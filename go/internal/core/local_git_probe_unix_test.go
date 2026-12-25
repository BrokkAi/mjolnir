//go:build unix

package core

import (
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// When identity asks the remote for its default branch, it reaches the
// remote as a fetch in the checkout does: with an authorization header that
// only the checkout's configuration holds, as actions/checkout stores its
// token, and with the checkout's URL rewrite applied once. The repository is
// served only at the rewritten URL, and rewriting that URL again misses it.
func TestProjectIdentityAsksTheRemoteAsAFetchInTheCheckoutDoes(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "mirror"), 0o755); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, root, "init", "-q", "--bare", "-b", "main", filepath.Join("mirror", "app.git"))
	seed := initializedTestRepository(t)
	runTestGit(t, seed, "-c", "user.name=Project Test", "-c", "user.email=project@example.test", "commit", "-q", "--allow-empty", "-m", "base")
	runTestGit(t, seed, "push", "-q", filepath.Join(root, "mirror", "app.git"), "main", "main:refs/heads/release")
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
	served := server.URL + "/mirror/app.git"
	const canonical = "git@github.com:acme/canonical.git"
	forked := [][]string{
		{"remote", "add", "upstream", canonical},
		{"config", "branch.main.remote", "upstream"},
	}
	for _, test := range []struct {
		name   string
		remote string
		setup  [][]string
		want   string
	}{
		{
			name:   "no cached HEAD",
			remote: "origin",
			setup:  append([][]string{{"remote", "set-head", "origin", "--delete"}}, forked...),
			want:   canonical,
		},
		{
			name:   "a refspec changed after the clone",
			remote: "origin",
			setup: append([][]string{
				{"config", "--replace-all", "remote.origin.fetch", "+refs/heads/release:refs/remotes/origin/main"},
				{"remote", "add", "publish", "https://github.com/me/publish.git"},
				{"config", "branch.release.remote", "publish"},
			}, forked...),
			want: canonical,
		},
		{
			// Another branch names a remote that is not there, so the
			// default branch decides.
			name:   "a sole remote not named origin",
			remote: "source",
			setup: [][]string{
				{"remote", "set-head", "source", "--delete"},
				{"config", "branch.release.remote", "gone"},
				{"config", "branch.main.remote", "source"},
			},
			want: served,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "checkout")
			runTestGit(t, root, "-c", "http.extraHeader="+header, "clone", "-q", "-o", test.remote, served, path)
			runTestGit(t, path, "config", "http.extraHeader", header)
			runTestGit(t, path, "remote", "set-url", test.remote, server.URL+"/app.git")
			runTestGit(t, path, "config", "url."+server.URL+"/mirror/.insteadOf", server.URL+"/")
			for _, args := range test.setup {
				runTestGit(t, path, args...)
			}
			identity, err := IdentityFetchURL(path, ProcessExecutor{})
			if err != nil || identity == nil || *identity != test.want {
				t.Fatalf("identity = %v, %v, want %s", identity, err, test.want)
			}
		})
	}
}
