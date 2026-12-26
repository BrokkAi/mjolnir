// Tests of mj-session-runtime/src/github_app.rs (its `#[cfg(test)]` module).

package sessionruntime

import (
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
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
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
	if runtime.GOOS == "windows" {
		t.Skip("#1788: Windows has no group mode bit to refuse; refusing a key whose ACL is not owner-only is #1788")
	}
	directory := t.TempDir()
	path := filepath.Join(directory, "github-app.pem")
	githubAppMustWrite(t, path, githubAppTestKey)
	if err := os.Chmod(path, 0o640); err != nil {
		t.Fatal(err)
	}

	_, err := readPrivateKeyFile(path)
	if err == nil {
		t.Fatal("a group-readable key was read")
	}
	if !strings.Contains(err.Error(), path) {
		t.Fatal(err)
	}
	if !strings.Contains(err.Error(), "chmod 600") {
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
// watch falls back to the controller's token, and a session holds none, so a
// bare session's gh and Git use the target's own login (#2938). A provider
// failure, or an exchange GitHub refuses while the repository is still in
// the installation, stays an error everywhere. Admission still refuses a
// bundle the App does not cover, naming the repository; it looks
// installations up and mints nothing.
// Hard-won: review round 2: transient App failures must leave cross-repo watches retryable.
func TestRepositoryAppTokenDistinguishesProviderFailuresFromMissingCoverage(t *testing.T) {
	for _, test := range []struct {
		name string
		// pinned is acme's installation in [github.app.installations]; 0
		// for none. GitHub's installation of the repository is 77331.
		pinned uint64
		// permissions asks for session permissions, so the installation's
		// details are read before the exchange.
		permissions                             bool
		lookupStatus, detailsStatus, mintStatus int
		expectError                             bool
		// admission is text the bundle's admission refusal contains;
		// empty when admission accepts it.
		admission string
	}{
		{name: "lookup unavailable", lookupStatus: http.StatusServiceUnavailable, mintStatus: http.StatusOK, expectError: true, admission: "acme/external"},
		{name: "exchange unavailable", lookupStatus: http.StatusOK, mintStatus: http.StatusBadGateway, expectError: true},
		{name: "not installed", lookupStatus: http.StatusNotFound, mintStatus: http.StatusOK, admission: "acme/external: no GitHub App installation was found"},
		{name: "invalid exchange of a covered repository", lookupStatus: http.StatusOK, mintStatus: http.StatusUnprocessableEntity, expectError: true},
		{name: "repository left the pinned installation", pinned: 77331, lookupStatus: http.StatusNotFound, mintStatus: http.StatusUnprocessableEntity},
		{name: "repository moved to another installation", pinned: 99, lookupStatus: http.StatusOK, mintStatus: http.StatusUnprocessableEntity},
		{name: "coverage check unavailable", pinned: 77331, lookupStatus: http.StatusServiceUnavailable, mintStatus: http.StatusUnprocessableEntity, expectError: true},
		{name: "installation removed", permissions: true, lookupStatus: http.StatusOK, detailsStatus: http.StatusNotFound, mintStatus: http.StatusOK},
	} {
		mux := http.NewServeMux()
		mux.HandleFunc("GET /repos/{owner}/{repo}/installation", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(test.lookupStatus)
			_, _ = w.Write([]byte(`{"id":77331}`))
		})
		mux.HandleFunc("GET /app/installations/{id}", func(w http.ResponseWriter, r *http.Request) {
			if test.detailsStatus != 0 {
				w.WriteHeader(test.detailsStatus)
				return
			}
			githubAppWriteJSON(w, map[string]any{"id": 77331, "permissions": map[string]string{"contents": "write"}})
		})
		mux.HandleFunc("POST /app/installations/{id}/access_tokens", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(test.mintStatus)
		})
		server := httptest.NewServer(mux)
		base, err := url.Parse(server.URL + "/")
		if err != nil {
			t.Fatal(err)
		}
		testApp := func(id uint64) core.GithubAppConfig {
			app := githubAppTestConfig()
			app.AppID += id // a shared provider of its own
			if test.pinned != 0 {
				app.Installations = map[string]uint64{"acme": test.pinned}
			}
			if test.permissions {
				app.SessionPermissions = &core.GithubPermissionSet{"contents": core.GithubPermissionLevelRead}
			}
			return app
		}
		lookups := []struct {
			name   string
			lookup func(app *core.GithubAppConfig) (*string, error)
		}{
			{"watch", func(app *core.GithubAppConfig) (*string, error) {
				provider := seededProvider(t, *app, base, fixedClock(1_800_000_000))
				return repositoryAppToken(context.Background(), provider, app, "acme", "external")
			}},
			{"session", func(app *core.GithubAppConfig) (*string, error) {
				installSharedTestProvider(t, app, seededProvider(t, *app, base, fixedClock(1_800_000_000)))
				config, state := uncoveredSessionConfig(app)
				return AppTokenForSession(context.Background(), &config, &state, "s")
			}},
		}
		for index, lookup := range lookups {
			app := testApp(uint64(index + 1))
			token, err := lookup.lookup(&app)
			if test.expectError {
				if err == nil {
					t.Errorf("%s: %s: no error", test.name, lookup.name)
				}
			} else if err != nil || token != nil {
				t.Errorf("%s: %s: got %v, %v; want None", test.name, lookup.name, token, err)
			}
		}
		app := testApp(100)
		installSharedTestProvider(t, &app, seededProvider(t, app, base, fixedClock(1_800_000_000)))
		config, _ := uncoveredSessionConfig(&app)
		refusal := ValidateBundleInstallations(context.Background(), &config, "b")
		server.Close()
		switch {
		case test.admission == "" && refusal != nil:
			t.Errorf("%s: admission refused: %v", test.name, refusal)
		case test.admission != "" && (refusal == nil || !strings.Contains(refusal.Error(), test.admission)):
			t.Errorf("%s: admission = %v, want %q", test.name, refusal, test.admission)
		}
	}
}

// uncoveredSessionConfig is a configuration whose bundle b has one GitHub
// repository, acme/external, fetched over SSH, and a session s on it.
func uncoveredSessionConfig(app *core.GithubAppConfig) (core.Config, core.StateState) {
	config := core.DefaultConfig()
	config.Github.App = app
	source := "git@github.com:acme/external.git"
	config.Bundles["b"] = core.ProjectBundle{
		PrimaryRepo:  "external",
		Repositories: []core.ProjectRepository{{ID: "external", Github: &source, Destination: "external"}},
	}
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

	id, err := provider.InstallationForRepo(context.Background(), "ACME", "repo")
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

	selectionErr := ValidateBundleInstallations(context.Background(), &config, "multi")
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
