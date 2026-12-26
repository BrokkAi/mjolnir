//go:build unix

package controller

import (
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// A new session's preflight and a raw checkout's move preview ask a local
// checkout's remote for its default branch as a fetch in the checkout does:
// with an authorization header that only the checkout's configuration holds,
// and with the checkout's URL rewrite applied once. The repository is served
// only at the rewritten URL, and rewriting that URL again misses it.
func TestCheckoutDefaultBranchAsksTheRemoteAsAFetchInTheCheckoutDoes(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "mirror"), 0o755); err != nil {
		t.Fatal(err)
	}
	bare := filepath.Join(root, "mirror", "app.git")
	store.TestGit(root, []string{"init", "-q", "--bare", "-b", "release", bare})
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

	checkout := CommittedRepository(t)
	store.TestGit(checkout, []string{"push", "-q", bare, "master", "master:refs/heads/release"})
	store.TestGit(checkout, []string{"remote", "add", "origin", server.URL + "/app.git"})
	store.TestGit(checkout, []string{"config", "http.extraHeader", header})
	store.TestGit(checkout, []string{"config", "url." + server.URL + "/mirror/.insteadOf", server.URL + "/"})
	store.TestGit(checkout, []string{"fetch", "-q", "origin"})
	store.TestGit(checkout, []string{"branch", "-q", "--set-upstream-to", "origin/master"})

	t.Run("new session preflight", func(t *testing.T) {
		controller := remoteController()
		controller.Config.Bundles["project"] = store.LocalBundle(checkout)
		result, err := controller.PreflightNewSession("project", "podman", nil, core.ProcessExecutor{})
		requireNoError(t, err)
		if len(result.RemoteRepositories) != 1 {
			t.Fatalf("remote repositories = %v", result.RemoteRepositories)
		}
		if repository := result.RemoteRepositories[0]; repository.FetchURL != served || repository.DefaultBranch != "release" {
			t.Fatalf("repository = %+v, want %s on release", repository, served)
		}
	})
	t.Run("raw conversion preview", func(t *testing.T) {
		session := RawSessionOn("local-bare", checkout)
		conversion, err := planRawToWorkspace(&session, core.ProcessExecutor{})
		requireNoError(t, err)
		preview, err := rawConversionPreview(&session, &conversion, core.ProcessExecutor{})
		requireNoError(t, err)
		if preview.FetchURL != served || preview.DefaultBranch != "release" {
			t.Fatalf("preview = %s on %q, want %s on release", preview.FetchURL, preview.DefaultBranch, served)
		}
	})
}
