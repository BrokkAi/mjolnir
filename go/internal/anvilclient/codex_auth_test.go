package anvilclient

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"
)

func codexTestJWT(accountID string) string {
	payload := `{"https://api.openai.com/auth":{"chatgpt_account_id":"` + accountID + `"}}`
	return "e30." + base64.RawURLEncoding.EncodeToString([]byte(payload)) + ".sig"
}

func TestCodexRefreshUsesProvenanceAuthorityAndPreservesFields(t *testing.T) {
	type recordedRequest struct {
		path string
		form url.Values
	}
	var requests []recordedRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Errorf("parse form: %v", err)
		}
		requests = append(requests, recordedRequest{path: r.URL.Path, form: r.PostForm})
		w.Header().Set("Content-Type", "application/json")
		if r.PostForm.Get("grant_type") == "refresh_token" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  codexTestJWT("acct-new"),
				"id_token":      "new-id-token",
				"refresh_token": "new-refresh-token",
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "exchanged-api-key"})
	}))
	t.Cleanup(server.Close)

	issuer := server.URL + "/authority/"
	path := filepath.Join(t.TempDir(), "auth.json")
	input := `{
  "auth_mode": "chatgpt",
  "OPENAI_API_KEY": "old-key",
  "tokens": {
    "id_token": "old-id-token",
    "access_token": "old-access-token",
    "refresh_token": "old-refresh-token",
    "account_id": "acct-old",
    "oauth_provenance": {"issuer": "` + issuer + `", "client_id": "custom-client", "future_provenance_field": "keep"},
    "login_owner_id": "owner-123",
    "future_token_field": {"nested": true}
  },
  "last_refresh": "2020-01-01T00:00:00Z",
  "future_top_level": ["keep", 1],
  "agent_identity": "agent-jwt"
}`
	if err := os.WriteFile(path, []byte(input), 0o600); err != nil {
		t.Fatal(err)
	}
	auth, err := ReadAuthDotJSONAt(path)
	if err != nil {
		t.Fatalf("read auth: %v", err)
	}
	if auth.Tokens == nil || auth.Tokens.OAuthProvenance == nil || auth.Tokens.OAuthProvenance.ClientID != "custom-client" ||
		auth.Tokens.LoginOwnerID == nil || *auth.Tokens.LoginOwnerID != "owner-123" {
		t.Fatalf("read auth = %#v", auth)
	}
	changed, err := refreshIfStaleAt(context.Background(), path, auth)
	if err != nil || !changed {
		t.Fatalf("refresh = %v, %v", changed, err)
	}
	if len(requests) != 2 {
		t.Fatalf("requests = %#v", requests)
	}
	for _, request := range requests {
		if request.path != "/authority/oauth/token" {
			t.Fatalf("request path = %q, want provenance authority", request.path)
		}
		if got := request.form.Get("client_id"); got != "custom-client" {
			t.Fatalf("client_id = %q, want custom-client", got)
		}
	}
	if got := requests[0].form.Get("grant_type"); got != "refresh_token" {
		t.Fatalf("grant_type = %q", got)
	}
	if got := requests[0].form.Get("refresh_token"); got != "old-refresh-token" {
		t.Fatalf("refresh_token = %q", got)
	}
	if got := requests[0].form.Get("scope"); got != codexAuthScopes {
		t.Fatalf("scope = %q", got)
	}
	if got := requests[1].form.Get("grant_type"); got != "urn:ietf:params:oauth:grant-type:token-exchange" ||
		requests[1].form.Get("subject_token") != "new-id-token" ||
		requests[1].form.Get("requested_token") != "openai-api-key" {
		t.Fatalf("token-exchange form = %#v", requests[1].form)
	}

	encoded, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var document map[string]any
	if err := json.Unmarshal(encoded, &document); err != nil {
		t.Fatalf("decode refreshed auth: %v", err)
	}
	if document["auth_mode"] != "chatgpt" || document["OPENAI_API_KEY"] != "exchanged-api-key" {
		t.Fatalf("top level = %#v", document)
	}
	if document["last_refresh"] == "2020-01-01T00:00:00Z" {
		t.Fatal("last_refresh was not updated")
	}
	if !reflect.DeepEqual(document["future_top_level"], []any{"keep", float64(1)}) || document["agent_identity"] != "agent-jwt" {
		t.Fatalf("unknown top-level fields lost: %#v", document)
	}
	tokens, ok := document["tokens"].(map[string]any)
	if !ok {
		t.Fatalf("tokens = %#v", document["tokens"])
	}
	for key, want := range map[string]any{
		"id_token":       "new-id-token",
		"access_token":   codexTestJWT("acct-new"),
		"refresh_token":  "new-refresh-token",
		"account_id":     "acct-new",
		"login_owner_id": "owner-123",
	} {
		if tokens[key] != want {
			t.Fatalf("tokens[%q] = %#v, want %#v", key, tokens[key], want)
		}
	}
	provenance, ok := tokens["oauth_provenance"].(map[string]any)
	if !ok || provenance["issuer"] != issuer || provenance["client_id"] != "custom-client" ||
		provenance["future_provenance_field"] != "keep" {
		t.Fatalf("oauth_provenance = %#v", tokens["oauth_provenance"])
	}
	if !reflect.DeepEqual(tokens["future_token_field"], map[string]any{"nested": true}) {
		t.Fatalf("unknown token field lost: %#v", tokens["future_token_field"])
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("mode = %o, want 600", info.Mode().Perm())
		}
	}
}

func TestCodexRefreshAuthorityFallsBackOnlyForLegacyRecords(t *testing.T) {
	endpoint, clientID := codexRefreshAuthority(nil)
	if endpoint != codexTokenURL || clientID != codexClientID {
		t.Fatalf("legacy authority = %q, %q", endpoint, clientID)
	}
	endpoint, clientID = codexRefreshAuthority(&AccountOAuthProvenance{
		Issuer:   "https://auth.example///",
		ClientID: "custom-client",
	})
	if endpoint != "https://auth.example/oauth/token" || clientID != "custom-client" {
		t.Fatalf("provenance authority = %q, %q", endpoint, clientID)
	}
}
