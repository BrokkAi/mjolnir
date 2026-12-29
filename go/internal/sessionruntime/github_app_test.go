// Tests of mj-session-runtime/src/github_app.rs (its `#[cfg(test)]` module).

package sessionruntime

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

//go:embed testdata/github-app-test.pem
var githubAppTestKey []byte

// githubAppController is the configuration and records a token lookup reads.
type githubAppController struct {
	config core.Config
	state  core.StateState
}

func githubAppTestConfig() core.GithubAppConfig {
	return core.GithubAppConfig{
		AppID:              12_345,
		PrivateKeyPath:     "test.pem",
		Installations:      map[string]uint64{},
		SessionPermissions: nil,
		TokenPermissions:   nil,
	}
}

func githubAppMustParseTestKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	key, err := parsePrivateKey(githubAppTestKey)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func githubAppMustWrite(t *testing.T, path string, contents []byte) {
	t.Helper()
	if err := os.WriteFile(path, contents, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestSessionPatPrecedesAppAuthAndRotationNeverFallsBack(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "session token")
	controller := githubAppController{config: core.DefaultConfig(), state: core.NewStateState()}
	controller.config.Github.SessionTokenPath = &path
	app := githubAppTestConfig()
	controller.config.Github.App = &app
	ctx := context.Background()
	// There is deliberately no session or App key: neither may be consulted.
	for _, token := range []string{"github_pat_first", "github_pat_rotated"} {
		githubAppMustWrite(t, path, []byte(token+"\n"))
		got, err := TokenForSession(ctx, &controller.config, &controller.state, "absent")
		if err != nil {
			t.Fatal(err)
		}
		if got == nil || *got != token {
			t.Fatalf("token = %v, want %q", got, token)
		}
		got, err = GithubTokenForSession(ctx, "absent", controller.config.Github)
		if err != nil {
			t.Fatal(err)
		}
		if got == nil || *got != token {
			t.Fatalf("token = %v, want %q", got, token)
		}
	}
	for _, invalid := range [][]byte{
		{},
		[]byte("token with spaces"),
		[]byte(strings.Repeat("a", core.MaxGithubTokenBytes+1)),
	} {
		githubAppMustWrite(t, path, invalid)
		if _, err := githubTokenForSync(ctx, "absent", controller.config.Github); err == nil {
			t.Fatal("invalid configured token caused no delivery failure")
		}
		_, err := TokenForSession(ctx, &controller.config, &controller.state, "absent")
		if err == nil || !strings.Contains(err.Error(), "session_token_path") {
			t.Fatalf("error = %v", err)
		}
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	_, err := TokenForSession(ctx, &controller.config, &controller.state, "absent")
	if err == nil || !strings.Contains(err.Error(), "session_token_path") {
		t.Fatalf("error = %v", err)
	}
	if token, err := githubTokenForSync(ctx, "absent", controller.config.Github); err != nil || token != nil {
		t.Fatalf("removed file should withdraw the session token, got present=%t, err=%v", token != nil, err)
	}
	controller.config.Github.SessionTokenPath = &directory
	if _, err := githubTokenForSync(ctx, "absent", controller.config.Github); err == nil {
		t.Fatal("directory treated as withdrawal")
	}
}

func TestGithubTokenSyncDistinguishesLogoutFromLookupFailure(t *testing.T) {
	t.Setenv("GH_TOKEN", "")
	t.Setenv("GITHUB_TOKEN", "")
	dir := t.TempDir()
	for _, tc := range []struct{ name, path string }{
		{"empty directory", dir},
		{"missing directory", filepath.Join(dir, "missing")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("PATH", tc.path)
			token, err := githubTokenForSync(t.Context(), "session", core.DefaultGithubConfig())
			if token != nil || err != nil {
				t.Fatalf("token present=%t, err=%v", token != nil, err)
			}
		})
	}
	const missing = `
if [ "$*" = "auth token --hostname github.com" ]; then
    echo 'no oauth token found for github.com' >&2
    exit 1
fi
[ "$*" = "config get user --host github.com" ] || exit 2
`
	for _, test := range []struct {
		name, script         string
		wantToken, wantError bool
	}{
		{"signed in", "echo synthetic", true, false},
		{"signed out", missing + `echo 'could not find key "user"' >&2; exit 1`, false, false},
		{"unavailable keyring", missing + "echo account", false, true},
		{"config error", missing + "exit 1", false, true},
		{"auth error", "echo sensitive >&2; exit 1", false, true},
		{"unexpected status", "echo 'no oauth token found for github.com' >&2; exit 2", false, true},
		{"invalid output", "echo 'two words'", false, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			core.InstallFakeCommand(dir, "gh", test.script)
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			token, err := githubTokenForSync(t.Context(), "session", core.DefaultGithubConfig())
			if (err != nil) != test.wantError || (token != nil) != test.wantToken || (token != nil && *token != "synthetic") {
				t.Fatalf("token present=%t, err=%v", token != nil, err)
			}
			if err != nil && strings.Contains(err.Error(), "sensitive") {
				t.Fatal("error exposed gh output")
			}
		})
	}
}

// fakeGithub is the GitHub API the provider talks to in these tests.
type fakeGithub struct {
	now                     atomic.Int64
	lookups                 atomic.Int64
	exchanges               atomic.Int64
	mu                      sync.Mutex
	scopes                  [][]string
	bodies                  []map[string]any
	installationPermissions map[string]string
}

func newFakeGithub(now int64) *fakeGithub {
	fake := &fakeGithub{installationPermissions: map[string]string{
		"contents": "write",
		"metadata": "read",
		"statuses": "read",
	}}
	fake.now.Store(now)
	return fake
}

func (f *fakeGithub) setInstallationPermission(name, level string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.installationPermissions[name] = level
}

func (f *fakeGithub) permissions() map[string]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	copied := make(map[string]string, len(f.installationPermissions))
	for name, level := range f.installationPermissions {
		copied[name] = level
	}
	return copied
}

func (f *fakeGithub) recordedScopes() [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([][]string(nil), f.scopes...)
}

func (f *fakeGithub) recordedBodies() []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]map[string]any(nil), f.bodies...)
}

func githubAppWriteJSON(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(value); err != nil {
		panic(err)
	}
}

// startFakeGithub serves the routes of the Rust test server.
func startFakeGithub(t *testing.T, fake *fakeGithub) *url.URL {
	t.Helper()
	mux := http.NewServeMux()
	installation := func(w http.ResponseWriter, r *http.Request) {
		fake.lookups.Add(1)
		githubAppWriteJSON(w, map[string]any{"id": 77331})
	}
	mux.HandleFunc("GET /repos/{owner}/{repo}/installation", installation)
	mux.HandleFunc("GET /orgs/{owner}/installation", installation)
	mux.HandleFunc("GET /users/{owner}/installation", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	mux.HandleFunc("GET /app/installations/{id}", func(w http.ResponseWriter, r *http.Request) {
		var id uint64
		if _, err := fmt.Sscan(r.PathValue("id"), &id); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		githubAppWriteJSON(w, map[string]any{"id": id, "permissions": fake.permissions()})
	})
	mux.HandleFunc("POST /app/installations/{id}/access_tokens", func(w http.ResponseWriter, r *http.Request) {
		exchange := fake.exchanges.Add(1)
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		repositories := []string{}
		if listed, ok := body["repositories"].([]any); ok {
			for _, repository := range listed {
				repositories = append(repositories, repository.(string))
			}
		}
		fake.mu.Lock()
		fake.bodies = append(fake.bodies, body)
		fake.scopes = append(fake.scopes, repositories)
		fake.mu.Unlock()
		var permissions any = fake.permissions()
		if requested, present := body["permissions"]; present {
			permissions = requested
		}
		githubAppWriteJSON(w, map[string]any{
			"token":       fmt.Sprintf("test-installation-token-%d", exchange),
			"permissions": permissions,
			"expires_at":  time.Unix(fake.now.Load()+3600, 0).UTC().Format(time.RFC3339),
		})
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	base, err := url.Parse(server.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	return base
}

// seededProvider is a provider on the fake transport whose signing key is
// seeded, so no key file is read from the developer's machine.
func seededProvider(t *testing.T, config core.GithubAppConfig, base *url.URL, now clock) *GithubAppTokenProvider {
	t.Helper()
	provider := newTestGithubAppTokenProvider(config, &http.Client{}, base, now)
	if !provider.signingKey.set(githubAppMustParseTestKey(t)) {
		t.Fatal("the signing key was already set")
	}
	return provider
}

func fixedClock(seconds int64) clock {
	return func() time.Time { return time.Unix(seconds, 0) }
}

func TestJwtHasExpectedClaimsAndAValidRs256Signature(t *testing.T) {
	key := githubAppMustParseTestKey(t)
	config := githubAppTestConfig()
	now := time.Unix(1_800_000_000, 0)
	jwt, err := mintAppJWT(&config, key, now)
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(jwt, ".")
	if len(parts) != 3 {
		t.Fatalf("a JWT has %d parts", len(parts))
	}
	header, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		t.Fatal(err)
	}
	claims, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatal(err)
	}
	signature, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		t.Fatal(err)
	}
	var headerJSON map[string]any
	if err := json.Unmarshal(header, &headerJSON); err != nil {
		t.Fatal(err)
	}
	if headerJSON["alg"] != "RS256" {
		t.Fatalf("alg = %v", headerJSON["alg"])
	}
	var claimsJSON map[string]any
	if err := json.Unmarshal(claims, &claimsJSON); err != nil {
		t.Fatal(err)
	}
	if claimsJSON["iss"] != fmt.Sprint(config.AppID) {
		t.Fatalf("iss = %v", claimsJSON["iss"])
	}
	if claimsJSON["iat"] != float64(1_800_000_000-jwtBackdateSecs) {
		t.Fatalf("iat = %v", claimsJSON["iat"])
	}
	if claimsJSON["exp"] != float64(1_800_000_000+jwtLifetimeSecs) {
		t.Fatalf("exp = %v", claimsJSON["exp"])
	}

	signingInput := parts[0] + "." + parts[1]
	n, e := rsaPublicComponents(t, x509.MarshalPKCS1PublicKey(&key.PublicKey))
	public := rsa.PublicKey{N: new(big.Int).SetBytes(n), E: int(new(big.Int).SetBytes(e).Int64())}
	digest := sha256.Sum256([]byte(signingInput))
	if err := rsa.VerifyPKCS1v15(&public, crypto.SHA256, digest[:], signature); err != nil {
		t.Fatalf("the JWT signature does not verify: %v", err)
	}
}

func TestPrivateKeyFileCheckRejectsGroupReadPermission(t *testing.T) {
	path := filepath.Join(t.TempDir(), "github-app.pem")
	if err := core.AtomicWrite(path, githubAppTestKey); err != nil {
		t.Fatal(err)
	}
	contents, err := readPrivateKeyFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(contents, githubAppTestKey) {
		t.Fatal("owner-only key contents changed")
	}

	repair := grantPrivateKeyGroupRead(t, path)
	_, err = readPrivateKeyFile(path)
	if err == nil {
		t.Fatal("a group-readable key was read")
	}
	if !strings.Contains(err.Error(), path) {
		t.Fatal(err)
	}
	if !strings.Contains(err.Error(), repair) {
		t.Fatal(err)
	}
}

// Hard-won: review round 1: cross-repository watches need target-scoped App tokens.
func TestRepositoryAppTokenScopesTheTargetRepository(t *testing.T) {
	fake := newFakeGithub(1_800_000_000)
	base := startFakeGithub(t, fake)
	app := githubAppTestConfig()
	provider := seededProvider(t, app, base, fixedClock(1_800_000_000))

	token, err := repositoryAppToken(context.Background(), provider, &app, "acme", "BACKEND")
	if err != nil {
		t.Fatal(err)
	}
	if token == nil || *token != "test-installation-token-1" {
		t.Fatalf("token = %v", token)
	}
	if got, want := fake.recordedScopes(), [][]string{{"backend"}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("scopes = %v, want %v", got, want)
	}
}

// The App not covering a repository means the App has no token for it: a
// watch falls back to the controller's token, a session holds none (so a bare
// session's gh and Git can use the target's own login), and admission lets
// its bundle in (#2938). A token a person asks for (`mj github-token --repo`)
// names the repository instead. A provider failure, a refused exchange of
// repositories still in the installation, a stale installation and a second
// installation stay errors everywhere, whatever other repository the App does
// not cover. Admission never mints, and the outcome is the same whether an
// owner's installation is configured, cached or looked up.
// Hard-won: review round 2: transient App failures must leave cross-repo watches retryable.
func TestRepositoryAppTokenDistinguishesProviderFailuresFromMissingCoverage(t *testing.T) {
	type reply struct {
		status int
		id     uint64
	}
	const (
		none  = "none"
		token = "token"
	)
	notFound := reply{status: 404}
	for _, test := range []struct {
		name string
		// repositories is the bundle; acme/external when empty.
		repositories []string
		// owners answers the organization and user installation lookups;
		// any other owner is in installation 77331.
		owners map[string]reply
		// excluded answers GET /repos/{owner}/{repo}/installation; any
		// other repository is in its owner's installation.
		excluded map[string]reply
		// pins is [github.app.installations].
		pins map[string]uint64
		// warm looks these owners up first, caching their installations.
		warm []string
		// permissions asks for session and token permissions, so the
		// installation's details are read before the exchange.
		permissions bool
		// narrowGrant is an installation that grants only metadata, below
		// the permissions asked for.
		narrowGrant               bool
		detailsStatus, mintStatus int
		// Each outcome is none, token, or text of the error. The watch
		// covers a bundle of one repository; admission accepts on "".
		watch, session, cli, admission string
	}{
		{
			name: "lookup unavailable", owners: map[string]reply{"acme": {status: 503}},
			watch: "HTTP 503", session: "acme/external: GitHub App installation lookup failed with HTTP 503", cli: "HTTP 503", admission: "acme/external: GitHub App installation lookup failed",
		},
		{name: "exchange unavailable", mintStatus: 502, watch: "HTTP 502", session: "HTTP 502", cli: "HTTP 502"},
		{name: "covered", watch: token, session: token, cli: token},
		{
			name: "owner without the App", owners: map[string]reply{"acme": notFound},
			watch: none, session: none, cli: "acme/external: no GitHub App installation was found",
		},
		{
			name: "repository excluded", excluded: map[string]reply{"acme/external": notFound}, mintStatus: 422,
			watch: none, session: none, cli: "acme/external: no GitHub App installation was found",
		},
		{
			name: "repository excluded, owner pinned", pins: map[string]uint64{"acme": 77331}, excluded: map[string]reply{"acme/external": notFound}, mintStatus: 422,
			watch: none, session: none, cli: "acme/external: no GitHub App installation was found",
		},
		{
			name: "repository excluded, owner cached", warm: []string{"acme"}, excluded: map[string]reply{"acme/external": notFound}, mintStatus: 422,
			watch: none, session: none, cli: "acme/external: no GitHub App installation was found",
		},
		{
			name: "installation removed", permissions: true, pins: map[string]uint64{"acme": 77331}, excluded: map[string]reply{"acme/external": notFound}, detailsStatus: 404,
			watch: none, session: none, cli: "acme/external: no GitHub App installation was found",
		},
		{
			name: "permission above the grant, repository excluded", permissions: true, narrowGrant: true, excluded: map[string]reply{"acme/external": notFound},
			watch: none, session: none, cli: "acme/external: no GitHub App installation was found",
		},
		{
			name: "permission above the grant, repository covered", permissions: true, narrowGrant: true,
			watch: `grants none for permission "contents"`, session: `grants none for permission "contents"`, cli: `grants none for permission "contents"`,
		},
		{
			name: "invalid exchange of a covered repository", mintStatus: 422,
			watch: "exchange failed with HTTP 422", session: "exchange failed with HTTP 422", cli: "exchange failed with HTTP 422",
		},
		{
			name: "stale pinned installation", pins: map[string]uint64{"acme": 99}, mintStatus: 422,
			watch: "acme/external in GitHub App installation 77331, not installation 99", session: "installation 77331, not installation 99", cli: "installation 77331, not installation 99",
		},
		{
			name: "stale pinned installation is gone", pins: map[string]uint64{"acme": 99}, mintStatus: 404,
			watch: "exchange failed with HTTP 404: GitHub lists acme/external in GitHub App installation 77331", session: "installation 77331, not installation 99", cli: "installation 77331, not installation 99",
		},
		{
			name: "stale pinned installation beside an excluded repository", repositories: []string{"acme/app", "acme/excluded"},
			pins: map[string]uint64{"acme": 99}, excluded: map[string]reply{"acme/excluded": notFound}, mintStatus: 422,
			session: "acme/app in GitHub App installation 77331, not installation 99", cli: "acme/app in GitHub App installation 77331, not installation 99",
		},
		{
			name: "two owners pinned to one installation", repositories: []string{"acme/app", "widgets/lib"},
			pins: map[string]uint64{"acme": 77331, "widgets": 77331}, owners: map[string]reply{"widgets": {status: 200, id: 22}}, mintStatus: 422,
			session: "widgets/lib in GitHub App installation 22, not installation 77331", cli: "widgets/lib in GitHub App installation 22, not installation 77331",
		},
		{
			name: "coverage check unavailable", pins: map[string]uint64{"acme": 77331}, excluded: map[string]reply{"acme/external": {status: 503}}, mintStatus: 422,
			watch: "check whether the GitHub App still covers acme/external", session: "HTTP 503", cli: "HTTP 503",
		},
		{
			name: "excluded repository beside a second installation", repositories: []string{"p/excluded", "q/app"},
			owners: map[string]reply{"q": {status: 200, id: 22}}, excluded: map[string]reply{"p/excluded": notFound},
			session: "more than one GitHub App installation", cli: "more than one GitHub App installation", admission: "more than one GitHub App installation",
		},
		{
			name: "excluded repository beside a second installation, owners pinned", repositories: []string{"p/excluded", "q/app"},
			pins: map[string]uint64{"p": 77331, "q": 22}, excluded: map[string]reply{"p/excluded": notFound},
			session: "more than one GitHub App installation", cli: "more than one GitHub App installation", admission: "more than one GitHub App installation",
		},
		{
			name: "excluded repository beside a second installation, owners cached", repositories: []string{"p/excluded", "q/app"},
			warm: []string{"p", "q"}, owners: map[string]reply{"q": {status: 200, id: 22}}, excluded: map[string]reply{"p/excluded": notFound},
			session: "more than one GitHub App installation", cli: "more than one GitHub App installation", admission: "more than one GitHub App installation",
		},
		{
			name: "second installation beside an owner without the App", repositories: []string{"a/missing", "b/app", "c/lib"},
			owners:  map[string]reply{"a": notFound, "b": {status: 200, id: 11}, "c": {status: 200, id: 22}},
			session: "more than one GitHub App installation", cli: "more than one GitHub App installation", admission: "more than one GitHub App installation",
		},
		{
			name: "provider failure beside an owner without the App", repositories: []string{"a/missing", "b/fail"},
			owners:  map[string]reply{"a": notFound, "b": {status: 500}},
			session: "b/fail: GitHub App installation lookup failed with HTTP 500", cli: "b/fail", admission: "b/fail",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			repositories := test.repositories
			if len(repositories) == 0 {
				repositories = []string{"acme/external"}
			}
			var mints atomic.Int64
			answer := func(w http.ResponseWriter, answer reply) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(answer.status)
				_, _ = fmt.Fprintf(w, `{"id":%d}`, answer.id)
			}
			owner := func(name string) reply {
				if found, ok := test.owners[name]; ok {
					return found
				}
				return reply{status: 200, id: 77331}
			}
			mux := http.NewServeMux()
			mux.HandleFunc("GET /orgs/{owner}/installation", func(w http.ResponseWriter, r *http.Request) {
				answer(w, owner(r.PathValue("owner")))
			})
			mux.HandleFunc("GET /users/{owner}/installation", func(w http.ResponseWriter, r *http.Request) {
				answer(w, owner(r.PathValue("owner")))
			})
			mux.HandleFunc("GET /repos/{owner}/{repo}/installation", func(w http.ResponseWriter, r *http.Request) {
				if found, ok := test.excluded[r.PathValue("owner")+"/"+r.PathValue("repo")]; ok {
					answer(w, found)
					return
				}
				answer(w, owner(r.PathValue("owner")))
			})
			mux.HandleFunc("GET /app/installations/{id}", func(w http.ResponseWriter, r *http.Request) {
				if test.detailsStatus != 0 {
					w.WriteHeader(test.detailsStatus)
					return
				}
				granted := map[string]string{"contents": "write"}
				if test.narrowGrant {
					granted = map[string]string{"metadata": "read"}
				}
				githubAppWriteJSON(w, map[string]any{"id": 77331, "permissions": granted})
			})
			mux.HandleFunc("POST /app/installations/{id}/access_tokens", func(w http.ResponseWriter, r *http.Request) {
				mints.Add(1)
				if test.mintStatus != 0 {
					w.WriteHeader(test.mintStatus)
					return
				}
				githubAppWriteJSON(w, map[string]any{"token": "minted", "expires_at": time.Unix(1_800_000_000+3600, 0).UTC().Format(time.RFC3339)})
			})
			server := httptest.NewServer(mux)
			defer server.Close()
			base, err := url.Parse(server.URL + "/")
			if err != nil {
				t.Fatal(err)
			}
			// Each caller has a provider, and so a cache, of its own.
			provider := func(offset uint64) (*core.GithubAppConfig, *GithubAppTokenProvider) {
				app := githubAppTestConfig()
				app.AppID += offset
				for name, id := range test.pins {
					app.Installations[name] = id
				}
				if test.permissions {
					app.SessionPermissions = &core.GithubPermissionSet{"contents": core.GithubPermissionLevelRead}
					app.TokenPermissions = app.SessionPermissions
				}
				provider := seededProvider(t, app, base, fixedClock(1_800_000_000))
				for _, name := range test.warm {
					if _, err := provider.installationForOwner(context.Background(), name); err != nil {
						t.Fatal(err)
					}
				}
				installSharedTestProvider(t, &app, provider)
				return &app, provider
			}
			check := func(caller, want string, got *string, err error) {
				t.Helper()
				switch {
				case want == none && (err != nil || got != nil):
					t.Errorf("%s: got %v, %v; want None", caller, got, err)
				case want == token && (err != nil || got == nil):
					t.Errorf("%s: got %v, %v; want a token", caller, got, err)
				case want != none && want != token && (err == nil || !strings.Contains(err.Error(), want)):
					t.Errorf("%s: got %v, %v; want an error with %q", caller, got, err, want)
				}
			}
			pairs := make([]core.GithubRepository, len(repositories))
			for index, repository := range repositories {
				owner, name, _ := strings.Cut(repository, "/")
				pairs[index] = core.GithubRepository{Owner: owner, Repository: name}
			}
			if test.watch != "" {
				app, watch := provider(1)
				got, err := repositoryAppToken(context.Background(), watch, app, pairs[0].Owner, pairs[0].Repository)
				check("watch", test.watch, got, err)
			}
			app, _ := provider(2)
			config, state := bundleSessionConfig(app, repositories)
			got, err := AppTokenForSession(context.Background(), &config, &state, "s")
			check("session", test.session, got, err)
			_, cli := provider(3)
			minted, err := cli.TokenForRepositories(context.Background(), pairs)
			var cliToken *string
			if err == nil {
				cliToken = &minted
			}
			check("mj github-token --repo", test.cli, cliToken, err)
			app, _ = provider(4)
			config, _ = bundleSessionConfig(app, repositories)
			mints.Store(0)
			refusal := ValidateBundleInstallations(context.Background(), &config, "b", core.ProcessExecutor{})
			switch {
			case test.admission == "" && refusal != nil:
				t.Errorf("admission refused: %v", refusal)
			case test.admission != "" && (refusal == nil || !strings.Contains(refusal.Error(), test.admission)):
				t.Errorf("admission = %v, want %q", refusal, test.admission)
			}
			if got := mints.Load(); got != 0 {
				t.Errorf("admission minted %d tokens", got)
			}
		})
	}
}

// bundleSessionConfig is a configuration whose bundle b has these GitHub
// repositories, each fetched over SSH, and a session s on it.
func bundleSessionConfig(app *core.GithubAppConfig, repositories []string) (core.Config, core.StateState) {
	config := core.DefaultConfig()
	config.Github.App = app
	bundle := core.ProjectBundle{}
	for _, repository := range repositories {
		source := "git@github.com:" + repository + ".git"
		id := strings.ReplaceAll(repository, "/", "-")
		if bundle.PrimaryRepo == "" {
			bundle.PrimaryRepo = id
		}
		bundle.Repositories = append(bundle.Repositories, core.ProjectRepository{ID: id, Github: &source, Destination: id})
	}
	config.Bundles["b"] = bundle
	state := core.NewStateState()
	state.Sessions.Insert("s", core.SessionRecord{ID: "s", BundleID: "b", TargetTemplateID: "local"})
	return config, state
}

func TestInstallationLookupAndTokenCacheRefreshBelowTenMinutes(t *testing.T) {
	fake := newFakeGithub(1_800_000_000)
	base := startFakeGithub(t, fake)
	config := githubAppTestConfig()
	provider := seededProvider(t, config, base, func() time.Time { return time.Unix(fake.now.Load(), 0) })
	ctx := context.Background()

	token, err := provider.TokenForRepositories(ctx, []core.GithubRepository{{Owner: "Acme", Repository: "widget"}})
	if err != nil {
		t.Fatal(err)
	}
	if token != "test-installation-token-1" {
		t.Fatalf("token = %q", token)
	}
	token, err = provider.TokenForRepositories(ctx, []core.GithubRepository{{Owner: "acme", Repository: "widget"}})
	if err != nil {
		t.Fatal(err)
	}
	if token != "test-installation-token-1" {
		t.Fatalf("token = %q", token)
	}
	if got := fake.lookups.Load(); got != 1 {
		t.Fatalf("lookups = %d", got)
	}
	if got := fake.exchanges.Load(); got != 1 {
		t.Fatalf("exchanges = %d", got)
	}
	if got, want := fake.recordedScopes(), [][]string{{"widget"}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("scopes = %v, want %v", got, want)
	}
	if _, present := fake.recordedBodies()[0]["permissions"]; present {
		t.Fatal("the first exchange asked for permissions")
	}

	fake.now.Store(1_800_000_000 + 3600 - 601)
	token, err = provider.TokenForRepositories(ctx, []core.GithubRepository{{Owner: "acme", Repository: "widget"}})
	if err != nil {
		t.Fatal(err)
	}
	if token != "test-installation-token-1" {
		t.Fatalf("token = %q", token)
	}
	if got := fake.exchanges.Load(); got != 1 {
		t.Fatalf("exchanges = %d", got)
	}

	fake.now.Store(1_800_000_000 + 3600 - 599)
	token, err = provider.TokenForRepositories(ctx, []core.GithubRepository{{Owner: "acme", Repository: "widget"}})
	if err != nil {
		t.Fatal(err)
	}
	if token != "test-installation-token-2" {
		t.Fatalf("token = %q", token)
	}
	if got := fake.exchanges.Load(); got != 2 {
		t.Fatalf("exchanges = %d", got)
	}
}

func TestTokenCacheSeparatesInstallationWideAndSortedRepositoryScopes(t *testing.T) {
	fake := newFakeGithub(1_800_000_000)
	base := startFakeGithub(t, fake)
	config := githubAppTestConfig()
	config.Installations["acme"] = 77331
	provider := seededProvider(t, config, base, fixedClock(1_800_000_000))
	ctx := context.Background()

	firstScope := []string{"Zebra", "Alpha"}
	reorderedScope := []string{"alpha", "zebra"}
	writeContents := core.GithubPermissionSet{"contents": core.GithubPermissionLevelWrite}
	readContents := core.GithubPermissionSet{"contents": core.GithubPermissionLevelRead}
	mint := func(repositories []string, permissions *core.GithubPermissionSet) string {
		token, err := provider.TokenForInstallation(ctx, 77331, repositories, permissions)
		if err != nil {
			t.Fatal(err)
		}
		return token
	}
	first := mint(firstScope, &writeContents)
	cached := mint(reorderedScope, &writeContents)
	differentPermissions := mint(firstScope, &readContents)
	narrower := mint([]string{"alpha"}, nil)
	installationWide := mint(nil, nil)

	if first != cached {
		t.Fatalf("%q != %q", first, cached)
	}
	if first == narrower {
		t.Fatal("a narrower scope shared the wider token")
	}
	if first == differentPermissions {
		t.Fatal("different permissions shared a token")
	}
	if narrower == installationWide {
		t.Fatal("the installation-wide token was a repository token")
	}
	if got := fake.exchanges.Load(); got != 4 {
		t.Fatalf("exchanges = %d", got)
	}
	want := [][]string{{"alpha", "zebra"}, {"alpha", "zebra"}, {"alpha"}, {}}
	if got := fake.recordedScopes(); !reflect.DeepEqual(got, want) {
		t.Fatalf("scopes = %v, want %v", got, want)
	}
	bodies := fake.recordedBodies()
	if got := bodies[0]["permissions"].(map[string]any)["contents"]; got != "write" {
		t.Fatalf("first permissions = %v", bodies[0]["permissions"])
	}
	if got := bodies[1]["permissions"].(map[string]any)["contents"]; got != "read" {
		t.Fatalf("second permissions = %v", bodies[1]["permissions"])
	}
}

func TestPermissionSubsetIsMintedWithRepositoryScope(t *testing.T) {
	fake := newFakeGithub(1_800_000_000)
	base := startFakeGithub(t, fake)
	config := githubAppTestConfig()
	config.Installations["acme"] = 77331
	config.SessionPermissions = &core.GithubPermissionSet{
		"contents": core.GithubPermissionLevelWrite,
		"statuses": core.GithubPermissionLevelRead,
	}
	provider := seededProvider(t, config, base, fixedClock(1_800_000_000))

	if _, err := provider.TokenForInstallation(context.Background(), 77331, []string{"widget"}, config.SessionPermissions); err != nil {
		t.Fatal(err)
	}

	want := map[string]any{
		"repositories": []any{"widget"},
		"permissions":  map[string]any{"contents": "write", "statuses": "read"},
	}
	if got := fake.recordedBodies()[0]; !reflect.DeepEqual(got, want) {
		t.Fatalf("body = %v, want %v", got, want)
	}
}

func TestPermissionRequestAboveInstallationGrantIsRefusedBeforeMinting(t *testing.T) {
	fake := newFakeGithub(1_800_000_000)
	base := startFakeGithub(t, fake)
	config := githubAppTestConfig()
	config.Installations["acme"] = 77331
	config.TokenPermissions = &core.GithubPermissionSet{"statuses": core.GithubPermissionLevelWrite}
	provider := seededProvider(t, config, base, fixedClock(1_800_000_000))

	_, err := provider.TokenForOwner(context.Background(), "acme")
	if err == nil {
		t.Fatal("a permission above the grant was minted")
	}
	message := err.Error()
	if !strings.Contains(message, "statuses") {
		t.Fatal(message)
	}
	if !(strings.Contains(message, "read") && strings.Contains(message, "write")) {
		t.Fatal(message)
	}
	if got := fake.exchanges.Load(); got != 0 {
		t.Fatalf("exchanges = %d", got)
	}
	if bodies := fake.recordedBodies(); len(bodies) != 0 {
		t.Fatalf("bodies = %v", bodies)
	}
}

func TestCachedTokenDoesNotHideANewlyInsufficientPermissionGrant(t *testing.T) {
	fake := newFakeGithub(1_800_000_000)
	base := startFakeGithub(t, fake)
	config := githubAppTestConfig()
	config.Installations["acme"] = 77331
	config.TokenPermissions = &core.GithubPermissionSet{"contents": core.GithubPermissionLevelWrite}
	provider := seededProvider(t, config, base, func() time.Time { return time.Unix(fake.now.Load(), 0) })
	if _, err := provider.TokenForOwner(context.Background(), "acme"); err != nil {
		t.Fatal(err)
	}

	fake.setInstallationPermission("contents", "read")
	fake.now.Store(1_800_000_000 + 3600 - 599)
	_, err := provider.TokenForOwner(context.Background(), "acme")
	if err == nil {
		t.Fatal("the cached token hid the insufficient grant")
	}
	message := err.Error()
	if !strings.Contains(message, "contents") {
		t.Fatal(message)
	}
	if !(strings.Contains(message, "read") && strings.Contains(message, "write")) {
		t.Fatal(message)
	}
	if got := fake.exchanges.Load(); got != 1 {
		t.Fatalf("exchanges = %d", got)
	}
}

func TestTokenCommandUsesItsConfiguredPermissionTable(t *testing.T) {
	fake := newFakeGithub(1_800_000_000)
	base := startFakeGithub(t, fake)
	config := githubAppTestConfig()
	config.Installations["acme"] = 77331
	config.SessionPermissions = &core.GithubPermissionSet{"contents": core.GithubPermissionLevelRead}
	config.TokenPermissions = &core.GithubPermissionSet{"statuses": core.GithubPermissionLevelRead}
	provider := seededProvider(t, config, base, fixedClock(1_800_000_000))

	if _, err := provider.TokenForOwner(context.Background(), "acme"); err != nil {
		t.Fatal(err)
	}

	want := map[string]any{"statuses": "read"}
	if got := fake.recordedBodies()[0]["permissions"]; !reflect.DeepEqual(got, want) {
		t.Fatalf("permissions = %v, want %v", got, want)
	}
}

func TestConfiguredInstallationAvoidsNetworkDiscovery(t *testing.T) {
	fake := newFakeGithub(1_800_000_000)
	base := startFakeGithub(t, fake)
	config := githubAppTestConfig()
	config.Installations["acme"] = 77331
	provider := seededProvider(t, config, base, func() time.Time { return time.Unix(fake.now.Load(), 0) })

	id, err := provider.repositoryInstallation(context.Background(), "ACME", "repo")
	if err != nil {
		t.Fatal(err)
	}
	if id != 77331 {
		t.Fatalf("installation = %d", id)
	}
	if got := fake.lookups.Load(); got != 0 {
		t.Fatalf("lookups = %d", got)
	}
}

func TestBundleSelectionRejectsRepositoriesFromMultipleInstallations(t *testing.T) {
	config := core.DefaultConfig()
	app := githubAppTestConfig()
	app.Installations = map[string]uint64{"acme": 11, "widgets": 22}
	config.Github.App = &app
	appSource := "acme/app"
	sharedSource := "git@github.com:widgets/shared.git"
	config.Bundles["multi"] = core.ProjectBundle{
		PrimaryRepo: "app",
		Repositories: []core.ProjectRepository{
			{ID: "app", Github: &appSource, Destination: "app"},
			{ID: "shared", Github: &sharedSource, Destination: "shared"},
		},
	}

	selectionErr := ValidateBundleInstallations(context.Background(), &config, "multi", core.ProcessExecutor{})
	if selectionErr == nil {
		t.Fatal("a bundle over two installations was accepted")
	}
	if selectionErr.Kind != GithubBundleSelectionErrorKindMultipleInstallations {
		t.Fatalf("expected the one-installation limit, got %v", selectionErr)
	}
	message := selectionErr.Message
	if !strings.Contains(message, "one installation per session") {
		t.Fatal(message)
	}
	if !(strings.Contains(message, "acme/app") && strings.Contains(message, "widgets/shared")) {
		t.Fatal(message)
	}

	provider, err := SharedGithubAppTokenProvider(config.Github.App)
	if err != nil {
		t.Fatal(err)
	}
	_, cliError := provider.TokenForRepositories(context.Background(), []core.GithubRepository{
		{Owner: "acme", Repository: "app"},
		{Owner: "widgets", Repository: "shared"},
	})
	if cliError == nil || !strings.Contains(cliError.Error(), "span more than one GitHub App installation") {
		t.Fatalf("error = %v", cliError)
	}
}

// rsaPublicComponents is the modulus and the exponent of a DER
// RSAPublicKey, the modulus without its sign byte.
func rsaPublicComponents(t *testing.T, der []byte) (modulus, exponent []byte) {
	t.Helper()
	sequence, sequenceLen, rest := derTLV(t, der)
	if sequence != 0x30 {
		t.Fatalf("tag = %#x", sequence)
	}
	if sequenceLen != len(rest) {
		t.Fatalf("sequence length %d, content %d", sequenceLen, len(rest))
	}
	modulusTag, _, modulusBytes := derTLV(t, rest)
	if modulusTag != 0x02 {
		t.Fatalf("modulus tag = %#x", modulusTag)
	}
	rest = rest[1+derLengthSize(rest[1])+len(modulusBytes):]
	exponentTag, _, exponentBytes := derTLV(t, rest)
	if exponentTag != 0x02 {
		t.Fatalf("exponent tag = %#x", exponentTag)
	}
	if len(modulusBytes) > 0 && modulusBytes[0] == 0 {
		modulusBytes = modulusBytes[1:]
	}
	return modulusBytes, exponentBytes
}

func derTLV(t *testing.T, bytes []byte) (tag byte, length int, contents []byte) {
	t.Helper()
	tag = bytes[0]
	firstLen := bytes[1]
	lengthSize := 1
	if firstLen&0x80 == 0 {
		length = int(firstLen)
	} else {
		count := int(firstLen & 0x7f)
		for _, b := range bytes[2 : 2+count] {
			length = length<<8 | int(b)
		}
		lengthSize = count + 1
	}
	start := 1 + lengthSize
	return tag, length, bytes[start : start+length]
}

func derLengthSize(firstLen byte) int {
	if firstLen&0x80 == 0 {
		return 1
	}
	return int(firstLen&0x7f) + 1
}

// Loading session records for an App lookup must not switch to a PAT
// configured on disk after the daemon chose the source (#2783).
func TestGithubTokenForSessionUsesTheCallersAppSettings(t *testing.T) {
	const child = "MJ_TEST_GITHUB_APP_SETTINGS"
	if !smIsChild(child) {
		smRunInIsolatedChild(t, child, t.Name())
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	dir := t.TempDir()
	path := filepath.Join(dir, "token")
	githubAppMustWrite(t, path, []byte("disk-pat"))
	if _, _, err := core.ConfigUpdate(func(config *core.Config) (struct{}, error) {
		config.Github.SessionTokenPath = &path
		return struct{}{}, nil
	}); err != nil {
		t.Fatal(err)
	}
	session := store.CheckpointTestSession(SessionID)
	session.Project = &core.ProjectBundleSnapshot{
		Bundle:         store.LocalBundle(dir),
		Identities:     map[string]core.RepositoryIdentity{"project": core.RepositoryIdentityLocal{Root: dir}},
		NetworkSources: map[string]core.NetworkGitSource{},
	}
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	app := githubAppTestConfig()
	app.PrivateKeyPath = filepath.Join(dir, "test.pem")
	if err := core.AtomicWrite(app.PrivateKeyPath, githubAppTestKey); err != nil {
		t.Fatal(err)
	}
	github := core.DefaultGithubConfig()
	github.App = &app
	token, err := GithubTokenForSession(t.Context(), session.ID, github)
	if err != nil {
		t.Fatal(err)
	}
	if token != nil {
		t.Fatal("used a token for a local project outside the caller's App")
	}
}
