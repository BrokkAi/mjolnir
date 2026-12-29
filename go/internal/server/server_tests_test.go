// Port of the foundation tests of mj-server/src/server/tests.rs,
// mj-server/src/server/auth.rs, mj-server/src/server/auth/revocations.rs and
// mj-server/src/server/api/tests.rs: the router and its layers, authentication
// and the viewer cookie, the login lockout, and the API's credentials. The
// tests of the viewer and API handlers are ported with their units.

package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// sessionCookieValid is auth.rs's cfg(test) helper of the same name.
func sessionCookieValid(key []byte, value string, now uint64) bool {
	_, err := validateCookie(key, &value, now)
	return err == nil
}

// cookieViewer is auth.rs's cfg(test) `cookie_viewer`: the viewer a cookie
// names, or nil when the cookie is not valid.
func cookieViewer(key []byte, value string, now uint64) *string {
	cookie, err := validateCookie(key, &value, now)
	if err != nil {
		return nil
	}
	return &cookie.viewer
}

func TestCookieRejectionReasonsDistinguishEvictionExpiryAndTampering(t *testing.T) {
	key := []byte("a test key")
	reason := func(value *string, now uint64) string {
		_, err := validateCookie(key, value, now)
		if err == nil {
			t.Fatalf("cookie %v validated, want a rejection", value)
		}
		return err.Error()
	}
	text := func(value string) *string { return &value }
	if got := reason(nil, 100); got != "absent" {
		t.Fatalf("absent cookie = %q", got)
	}
	if got := reason(text("bad"), 100); got != "malformed" {
		t.Fatalf("bad cookie = %q", got)
	}
	if got := reason(text("viewer.bad.signature"), 100); got != "malformed" {
		t.Fatalf("non-numeric expiry = %q", got)
	}
	expired := signedCookieValue(key, "viewer", 100)
	if got := reason(&expired, 100); got != "expired" {
		t.Fatalf("expired cookie = %q", got)
	}
	wrong := signedCookieValue([]byte("other key"), "viewer", 200)
	if got := reason(&wrong, 100); got != "bad_signature" {
		t.Fatalf("wrong key = %q", got)
	}
	valid := signedCookieValue(key, "viewer", 200)
	cookie, err := validateCookie(key, &valid, 100)
	if err != nil {
		t.Fatal(err)
	}
	if cookie != (viewerCookie{viewer: "viewer", expiry: 200}) {
		t.Fatalf("valid cookie = %+v", cookie)
	}
}

func TestRevocationsPruneExpiredEntriesAndPreserveLongerExpiries(t *testing.T) {
	path := filepath.Join(t.TempDir(), "revocations.json")
	now := nowUnix()
	encoded, err := json.Marshal(map[string]uint64{"expired": now - 1, "active": now + 3600})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, encoded, 0o644); err != nil {
		t.Fatal(err)
	}
	store, err := loadViewerRevocations(path)
	if err != nil {
		t.Fatal(err)
	}
	if store.contains("expired", now) {
		t.Fatal("an expired revocation survived the load")
	}
	if err := store.revoke("active", now+60, 0); err != nil {
		t.Fatal(err)
	}
	if err := store.revoke("new", now+60, 7200*time.Second); err != nil {
		t.Fatal(err)
	}
	saved := map[string]uint64{}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &saved); err != nil {
		t.Fatal(err)
	}
	if _, ok := saved["expired"]; ok {
		t.Fatal("the expired revocation was saved")
	}
	if saved["active"] != now+3600 {
		t.Fatalf("active = %d, want %d", saved["active"], now+3600)
	}
	if saved["new"] < now+7200 {
		t.Fatalf("new = %d, want at least %d", saved["new"], now+7200)
	}
	if err := core.CheckOwnerOnlyPath(path, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestConcurrentLogoutsAreAllRetainedAfterReload(t *testing.T) {
	path := filepath.Join(t.TempDir(), "revocations.json")
	store, err := loadViewerRevocations(path)
	if err != nil {
		t.Fatal(err)
	}
	expiry := nowUnix() + 3600
	var wait sync.WaitGroup
	failures := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wait.Add(1)
		go func() {
			defer wait.Done()
			if err := store.revoke(string(rune('0'+i)), expiry, 0); err != nil {
				failures <- err
			}
		}()
	}
	wait.Wait()
	close(failures)
	for err := range failures {
		t.Fatal(err)
	}
	reloaded, err := loadViewerRevocations(path)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 8; i++ {
		if !reloaded.contains(string(rune('0'+i)), nowUnix()) {
			t.Fatalf("logout %d was lost", i)
		}
	}
}

func TestCorruptOrUnreadableRevocationsFailClosed(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "revocations.json")
	if err := os.WriteFile(path, []byte("not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadViewerRevocations(path); err == nil {
		t.Fatal("a corrupt revocation file loaded")
	}
	if _, err := loadViewerRevocations(directory); err == nil {
		t.Fatal("a directory loaded as a revocation file")
	}
}

func TestOpenHttpRequestAndUnreadBodyDoNotDelayUpgrade(t *testing.T) {
	gate := core.NewGate()
	entered := make(chan struct{})
	release := make(chan struct{})
	bodyOpen := make(chan struct{})
	router := NewRouter().
		Route(http.MethodGet, "/", func(_ context.Context, _ *serverState, _ *http.Request) (*Response, error) {
			close(entered)
			<-release
			// A response whose body never produces anything: unread, it must
			// not hold handoff either.
			response := NewResponse(http.StatusOK)
			response.Stream = true
			response.Body = blockedBody{closed: bodyOpen}
			return response, nil
		}).
		Layer(upgradeAdmission(gate))
	server := httptest.NewServer(router.Serve(&serverState{}))
	t.Cleanup(server.Close)
	// Cleanups run last first: the body is released before the server waits
	// for its connections.
	t.Cleanup(func() { close(bodyOpen) })

	type answer struct {
		response *http.Response
		err      error
	}
	answered := make(chan answer, 1)
	go func() {
		response, err := http.Get(server.URL + "/")
		answered <- answer{response, err}
	}()
	<-entered
	if labels := gate.ActiveLabels(); len(labels) != 0 {
		t.Fatalf("active labels = %v, want none", labels)
	}
	if !gate.TryClose() {
		t.Fatal("a waiting HTTP handler must not hold handoff")
	}
	close(release)
	result := <-answered
	if result.err != nil {
		t.Fatal(result.err)
	}
	defer result.response.Body.Close()
	if result.response.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", result.response.StatusCode)
	}
	if labels := gate.ActiveLabels(); len(labels) != 0 {
		t.Fatalf("an unread response must not hold handoff: %v", labels)
	}

	rejected, err := http.Get(server.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer rejected.Body.Close()
	if rejected.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rejected.StatusCode)
	}
	if got := rejected.Header.Get("x-mj-upgrade"); got != "pending" {
		t.Fatalf("x-mj-upgrade = %q, want pending", got)
	}
}

// blockedBody is a body that produces nothing until closed is closed.
type blockedBody struct{ closed chan struct{} }

func (b blockedBody) Read([]byte) (int, error) {
	<-b.closed
	return 0, errBodyClosed
}

func (blockedBody) Close() error { return nil }

var errBodyClosed = os.ErrClosed

func TestLegacyViewerRoutesAreGoneEvenForAuthenticatedRequests(t *testing.T) {
	server := newTestServer(t, anySnapshot())
	app := serve(server.options)
	cookie := loginCookie(t, app)
	for _, target := range []struct{ method, path string }{
		{http.MethodGet, "/api/snapshot"},
		{http.MethodPost, "/api/actions"},
		{http.MethodGet, "/api/settings"},
	} {
		response := request(app, target.method, target.path, map[string]string{"Cookie": cookie}, "")
		if response.Code != http.StatusNotFound {
			t.Fatalf("%s %s = %d, want 404", target.method, target.path, response.Code)
		}
	}
}

func TestSignedCookieRejectsExpiryAndTampering(t *testing.T) {
	key := []byte("01234567890123456789012345678901")
	cookie := signedCookieValue(key, "test-viewer", 200)
	if !sessionCookieValid(key, cookie, 100) {
		t.Fatal("a fresh cookie was refused")
	}
	if sessionCookieValid(key, cookie, 200) {
		t.Fatal("an expired cookie was accepted")
	}
	if sessionCookieValid(key, cookie+"x", 100) {
		t.Fatal("a tampered cookie was accepted")
	}
	if sessionCookieValid([]byte("another-key"), cookie, 100) {
		t.Fatal("a cookie signed by another key was accepted")
	}
}

func TestGeneratedCodeAndCookieAttributesArePhoneSafe(t *testing.T) {
	code, err := generateViewerCode()
	if err != nil {
		t.Fatal(err)
	}
	if len(code) != 6 {
		t.Fatalf("code %q is not six digits", code)
	}
	for _, digit := range []byte(code) {
		if digit < '0' || digit > '9' {
			t.Fatalf("code %q holds a non-digit", code)
		}
	}
	maxAge := uint64(60)
	header, err := sessionCookieHeader("signed", &maxAge, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, attribute := range []string{"HttpOnly", "SameSite=Strict", "Secure", "Max-Age=60"} {
		if !strings.Contains(header, attribute) {
			t.Fatalf("cookie %q lacks %s", header, attribute)
		}
	}
}

func TestACookieNamesOneViewerAndTwoCookiesNeverCollide(t *testing.T) {
	key := []byte("01234567890123456789012345678901")
	expiry := nowUnix() + 3600
	first := signedCookieValue(key, "viewer-a", expiry)
	second := signedCookieValue(key, "viewer-b", expiry)
	if first == second {
		t.Fatal("two viewers unlocking in the same second share a cookie")
	}
	if viewer := cookieViewer(key, first, nowUnix()); viewer == nil || *viewer != "viewer-a" {
		t.Fatalf("first cookie names %v, want viewer-a", viewer)
	}
	if viewer := cookieViewer(key, second, nowUnix()); viewer == nil || *viewer != "viewer-b" {
		t.Fatalf("second cookie names %v, want viewer-b", viewer)
	}
}

// A forged or tampered cookie names nobody.
func TestATamperedCookieIsRefused(t *testing.T) {
	key := []byte("01234567890123456789012345678901")
	expiry := nowUnix() + 3600
	honest := signedCookieValue(key, "viewer-a", expiry)
	swapped := strings.Replace(honest, "viewer-a", "viewer-b", 1)
	if viewer := cookieViewer(key, swapped, nowUnix()); viewer != nil {
		t.Fatalf("a swapped cookie names %q", *viewer)
	}
	if viewer := cookieViewer(key, "nonsense", nowUnix()); viewer != nil {
		t.Fatalf("nonsense names %q", *viewer)
	}
	if viewer := cookieViewer(key, jsonNumber(expiry)+".", nowUnix()); viewer != nil {
		t.Fatalf("a bare expiry names %q", *viewer)
	}
}

func jsonNumber(value uint64) string {
	encoded, _ := json.Marshal(value)
	return string(encoded)
}

func TestRepeatedWrongCodesLockTheLoginEndpoint(t *testing.T) {
	server := newTestServer(t, anySnapshot())
	app := serve(server.options)
	attempt := func(code string) int {
		return postJSON(app, "/auth/session", nil, `{"code":"`+code+`"}`).Code
	}
	for i := uint32(0); i < maxCodeFailures; i++ {
		if got := attempt("000000"); got != http.StatusUnauthorized {
			t.Fatalf("wrong code %d = %d, want 401", i, got)
		}
	}
	if got := attempt("000000"); got != http.StatusTooManyRequests {
		t.Fatalf("locked attempt = %d, want 429", got)
	}
	// Even the right code waits out the lockout, so guessing cannot be hidden
	// behind a correct-looking attempt.
	if got := attempt("123456"); got != http.StatusTooManyRequests {
		t.Fatalf("right code under lockout = %d, want 429", got)
	}
}

func TestClonedListenerOptionsShareCodeLockoutsAndKeepCookieSecurityLocal(t *testing.T) {
	phoneOptions := detachedOptions(t)
	code := phoneOptions.ViewerCode()
	loopbackOptions := phoneOptions
	loopbackOptions.SecureCookie = false
	loopback := serve(loopbackOptions)
	phone := serve(phoneOptions)
	login := func(app http.Handler, code string) *httptest.ResponseRecorder {
		encoded, err := json.Marshal(map[string]string{"code": code})
		if err != nil {
			t.Fatal(err)
		}
		return postJSON(app, "/auth/session", nil, string(encoded))
	}
	for _, listener := range []struct {
		app    http.Handler
		secure bool
	}{{phone, true}, {loopback, false}} {
		response := login(listener.app, code)
		if response.Code != http.StatusNoContent {
			t.Fatalf("login = %d, want 204", response.Code)
		}
		secure := false
		for _, part := range strings.Split(response.Header().Get("Set-Cookie"), "; ") {
			if part == "Secure" {
				secure = true
			}
		}
		if secure != listener.secure {
			t.Fatalf("Secure = %v, want %v", secure, listener.secure)
		}
	}
	for i := uint32(0); i < maxCodeFailures; i++ {
		if response := login(loopback, "invalid"); response.Code != http.StatusUnauthorized {
			t.Fatalf("invalid code = %d, want 401", response.Code)
		}
	}
	if response := login(phone, code); response.Code != http.StatusTooManyRequests {
		t.Fatalf("login on the other listener = %d, want 429", response.Code)
	}
}

func TestViewerCodeLockoutsLengthenInsteadOfResettingAfterEveryWait(t *testing.T) {
	serveOneLockout := func(guard *codeGuardState, now time.Time) time.Duration {
		for i := uint32(0); i < maxCodeFailures; i++ {
			if guard.lockedAt(now) {
				t.Fatal("the guard locked before its run of failures")
			}
			guard.recordFailureAt(now)
		}
		if !guard.lockedAt(now) {
			t.Fatal("the guard is not locked")
		}
		return guard.lockedUntil.Sub(now)
	}

	start := time.Now()
	guard := &codeGuardState{}
	first := serveOneLockout(guard, start)
	if first != codeLockoutBase {
		t.Fatalf("first lockout = %v, want %v", first, codeLockoutBase)
	}

	// Waiting out a lockout buys another run of attempts, not another equally
	// short lockout: a guard that reset here gave an attacker MAX_CODE_FAILURES
	// guesses every CODE_LOCKOUT_BASE for ever.
	secondRound := start.Add(first)
	second := serveOneLockout(guard, secondRound)
	if second != codeLockoutBase*2 {
		t.Fatalf("second lockout = %v, want %v", second, codeLockoutBase*2)
	}
	third := serveOneLockout(guard, secondRound.Add(second))
	if third != codeLockoutBase*4 {
		t.Fatalf("third lockout = %v, want %v", third, codeLockoutBase*4)
	}
	if got := codeLockout(^uint32(0)); got != codeLockoutCap {
		t.Fatalf("codeLockout(u32::MAX) = %v, want %v", got, codeLockoutCap)
	}

	// A correct code clears the history, so one mistyped digit tomorrow still
	// costs only the shortest wait.
	recovered := &codeGuardState{}
	if got := serveOneLockout(recovered, start); got != codeLockoutBase {
		t.Fatalf("recovered lockout = %v, want %v", got, codeLockoutBase)
	}
}

// Hard-won: feddc733: server restart regenerated the signing key and signed every phone out.
func TestPersistedCookieKeySurvivesARestartAndStaysOwnerOnly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "phone-cookie-key")

	first, err := targets.LoadOrCreateCookieKey(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(first) < targets.CookieKeyBytes {
		t.Fatalf("key has %d bytes, want at least %d", len(first), targets.CookieKeyBytes)
	}
	stored, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(stored) != string(first) {
		t.Fatal("the stored key differs from the returned one")
	}
	if err := core.CheckOwnerOnlyPath(path, 0o600); err != nil {
		t.Fatal(err)
	}

	// Two server processes started from the same key file honour each other's
	// cookies; a process that kept its generated key would not.
	restarted := detachedOptions(t)
	reloaded, err := targets.LoadOrCreateCookieKey(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := restarted.SetCookieKey(reloaded); err != nil {
		t.Fatal(err)
	}
	original := detachedOptions(t)
	if err := original.SetCookieKey(append([]byte(nil), first...)); err != nil {
		t.Fatal(err)
	}
	cookie := signedCookieValue(original.cookieKey, "test-viewer", 200)
	if !sessionCookieValid(restarted.cookieKey, cookie, 100) {
		t.Fatal("a restarted server refused the original's cookie")
	}
	if sessionCookieValid(detachedOptions(t).cookieKey, cookie, 100) {
		t.Fatal("a server with another key accepted the cookie")
	}

	// Deleting the key file is the explicit sign-everyone-out gesture.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	rotated, err := targets.LoadOrCreateCookieKey(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(rotated) == string(first) {
		t.Fatal("deleting the key file did not rotate the key")
	}
	if sessionCookieValid(rotated, cookie, 100) {
		t.Fatal("the rotated key accepted the old cookie")
	}
}

// Two callers that find no key must not each create one: the phone server
// starting while sessions launch and renew would otherwise end with different
// keys, and records signed with the loser's stop verifying.
func TestConcurrentFirstUsesOfTheCookieKeyEndWithOneKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "phone-cookie-key")
	start := make(chan struct{})
	keys := make([][]byte, 16)
	failures := make(chan error, 16)
	var wait sync.WaitGroup
	for i := range keys {
		wait.Add(1)
		go func() {
			defer wait.Done()
			<-start
			key, err := targets.LoadOrCreateCookieKey(path)
			if err != nil {
				failures <- err
				return
			}
			keys[i] = key
		}()
	}
	close(start)
	wait.Wait()
	close(failures)
	for err := range failures {
		t.Fatal(err)
	}
	stored, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range keys {
		if string(key) != string(stored) {
			t.Fatal("callers ended with different keys")
		}
	}
}

func TestCorruptCookieKeyIsRegeneratedInsteadOfBlockingStartup(t *testing.T) {
	path := filepath.Join(t.TempDir(), "phone-cookie-key")
	if err := os.WriteFile(path, []byte("short"), 0o600); err != nil {
		t.Fatal(err)
	}

	key, err := targets.LoadOrCreateCookieKey(path)
	if err != nil {
		t.Fatal(err)
	}

	if len(key) < targets.CookieKeyBytes {
		t.Fatalf("key has %d bytes, want at least %d", len(key), targets.CookieKeyBytes)
	}
	stored, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(stored) != string(key) {
		t.Fatal("the stored key differs from the regenerated one")
	}
	if err := core.CheckOwnerOnlyPath(path, 0o600); err != nil {
		t.Fatal(err)
	}
	again, err := targets.LoadOrCreateCookieKey(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(again) != string(key) {
		t.Fatal("a second load generated another key")
	}
}

func TestBothBearerCredentialsAuthenticateApiReadsButSettingsRequireACookie(t *testing.T) {
	defer skipIfUnported(t)
	options := detachedOptions(t)
	options.SetAPIToken("test-api-token")
	options.SetLoopbackToken("loopback-token")
	app := serve(options)

	for _, check := range []struct {
		path, token string
		status      int
	}{
		{"/api/v1/sessions", "test-api-token", http.StatusOK},
		{"/api/v1/sessions", "loopback-token", http.StatusOK},
		{"/api/v1/sessions", "", http.StatusUnauthorized},
		{"/api/v1/sessions", "wrong-token", http.StatusUnauthorized},
		{"/api/v1/settings", "test-api-token", http.StatusUnauthorized},
		{"/api/v1/settings", "loopback-token", http.StatusUnauthorized},
	} {
		response := getWith(app, check.path, map[string]string{"Authorization": "Bearer " + check.token})
		if response.Code != check.status {
			t.Fatalf("%s with %q = %d, want %d", check.path, check.token, response.Code, check.status)
		}
	}
}

func TestHttpProveUsesOnlyTheLoopbackTokenAndRejectsInvalidNonces(t *testing.T) {
	const token = "loopback-only-token"
	nonce := strings.Repeat("0123456789abcdef", 4)
	for _, loopback := range []bool{true, false} {
		server := newTestServer(t, anySnapshot())
		if loopback {
			server.options.SetLoopbackToken(token)
		}
		app := serve(server.options)
		response := getWith(app, "/api/v1/prove?nonce="+nonce, nil)
		if got := response.Header().Get(APIVersionHeader); got != APIVersion {
			t.Fatalf("%s = %q, want %q", APIVersionHeader, got, APIVersion)
		}
		if loopback {
			if response.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200", response.Code)
			}
			if got := response.Header().Get("Cache-Control"); got != "no-store" {
				t.Fatalf("cache-control = %q, want no-store", got)
			}
			mac, _ := jsonBody(t, response)["mac"].(string)
			if !client.VerifyHTTPAPIProof(token, nonce, mac) {
				t.Fatalf("the proof %q does not verify", mac)
			}
			for _, bad := range []string{"", "123", "gggggggggggggggggggggggggggggggg"} {
				if got := getWith(app, "/api/v1/prove?nonce="+bad, nil).Code; got != http.StatusBadRequest {
					t.Fatalf("nonce %q = %d, want 400", bad, got)
				}
			}
		} else {
			if response.Code != http.StatusNotFound {
				t.Fatalf("status = %d, want 404", response.Code)
			}
			if got := getWith(app, "/api/v1/prove?nonce=x&nonce=y", nil).Code; got != http.StatusNotFound {
				t.Fatalf("malformed query = %d, want 404", got)
			}
		}
	}
}

func TestTheApiRefusesAnUnauthenticatedCallerAndStillNamesItsVersion(t *testing.T) {
	server := newTestServer(t, anySnapshot())
	app := serve(server.options)

	response := getWith(app, "/api/v1/sessions", nil)
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", response.Code)
	}
	if got := response.Header().Get(APIVersionHeader); got != APIVersion {
		t.Fatalf("a client must be able to tell a wrong token from a wrong server: %s = %q", APIVersionHeader, got)
	}
	if got := response.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("cache-control = %q, want no-store", got)
	}

	response = getWith(app, "/api/v1/sessions", map[string]string{"Authorization": "Bearer wrong-token"})
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("a wrong token = %d, want 401", response.Code)
	}
}

func TestExistingAPITokenStaysPrivateWithoutRotation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "token")
	const want = "0123456789abcdef0123456789abcdef"
	if err := os.WriteFile(path, []byte(want), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := LoadOrCreateAPIToken(path)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatal("valid API token was replaced")
	}
	if err := core.CheckOwnerOnlyPath(path, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestCorruptAPITokenIsRegeneratedInsteadOfBlockingStartup(t *testing.T) {
	for name, value := range map[string]string{
		"short":        "short",
		"invalid UTF8": strings.Repeat("\xff", 32),
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "api-token")
			if err := os.WriteFile(path, []byte(value), 0o600); err != nil {
				t.Fatal(err)
			}
			token, err := LoadOrCreateAPIToken(path)
			if err != nil {
				t.Fatal(err)
			}
			if len(token) != 2*apiTokenBytes {
				t.Fatalf("replacement token length = %d", len(token))
			}
			if err := core.CheckOwnerOnlyPath(path, 0o600); err != nil {
				t.Fatal(err)
			}
			again, err := LoadOrCreateAPIToken(path)
			if err != nil || again != token {
				t.Fatalf("replacement token did not survive reload: %v", err)
			}
		})
	}
}
