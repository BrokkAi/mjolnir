// Port of the GitHub token route tests of mj-server/src/server/api/tests.rs
// (github.rs).

package server

import (
	"net/http"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestGithubTokenRouteReturnsTheSelectedInstallationToken(t *testing.T) {
	token := "installation-secret"
	app, _ := apiApp(t, &FakeBackend{installationToken: &token}, nil)
	response := getWith(app, "/api/v1/github-token?repo=acme%2Fproject&repo=acme%2Ftools", apiBearer)
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", response.Code, response.Body.String())
	}
	if got := response.Header().Get(APIVersionHeader); got != APIVersion {
		t.Fatalf("%s = %q, want %q", APIVersionHeader, got, APIVersion)
	}
	if got := response.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", got)
	}
	var decoded GithubTokenResponse
	if err := core.SerdeDecodeStruct(response.Body.Bytes(), &decoded, true); err != nil {
		t.Fatal(err)
	}
	if decoded.Token != "installation-secret" {
		t.Fatalf("token = %q", decoded.Token)
	}
}

func TestGithubTokenRouteExplainsWhenTheAppIsNotConfigured(t *testing.T) {
	app, _ := apiApp(t, &FakeBackend{}, nil)
	response := getWith(app, "/api/v1/github-token?owner=acme", apiBearer)
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", response.Code)
	}
	message, _ := valueMember(mustParse(t, response.Body.String()), "error").(string)
	requireContains(t, message, "[github.app]")
}
