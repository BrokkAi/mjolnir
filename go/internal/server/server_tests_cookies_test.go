// Port of the cookie renewal and bookmarked login tests of
// mj-server/src/server/tests.rs. They go through the viewer's own handlers
// (snapshot, sessions, the login route), which another unit fills, so each
// skips by name until then.

package server

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

func TestAuthenticatedRequestsRenewCookiesWithoutChangingViewerIdentity(t *testing.T) {
	defer skipIfUnported(t)
	for _, ttl := range []time.Duration{3600 * time.Second, 0} {
		for _, route := range []string{"/api/v1/snapshot", "/api/v1/sessions"} {
			options := detachedOptions(t)
			options.SessionTTL = ttl
			key := options.cookieKey
			now := nowUnix()
			oldExpiry := now + 60
			viewer := "phone:existing-viewer"
			if ttl == 0 {
				viewer = "session:existing-viewer"
			}
			oldCookie := signedCookieValue(key, viewer, oldExpiry)
			response := getWith(serve(options), route, map[string]string{"Cookie": CookieName + "=" + oldCookie})
			if response.Code != http.StatusOK {
				t.Fatalf("%s = %d", route, response.Code)
			}
			header := response.Header().Get("Set-Cookie")
			renewed := cookieValue(header, CookieName)
			if renewed == nil {
				t.Fatalf("%s: no renewed cookie in %q", route, header)
			}
			if got := cookieViewer(key, *renewed, oldExpiry); got == nil || *got != viewer {
				t.Fatalf("%s: renewed cookie names %v, want %s", route, got, viewer)
			}
			expiry, ok := parseRustU64(strings.Split(*renewed, ".")[1])
			if !ok {
				t.Fatalf("%s: renewed expiry in %q", route, *renewed)
			}
			validity := uint64(ephemeralSessionTTL / time.Second)
			if ttl != 0 {
				validity = uint64(ttl / time.Second)
			}
			if expiry < now+validity || expiry > nowUnix()+validity {
				t.Fatalf("%s: expiry %d outside [%d, %d]", route, expiry, now+validity, nowUnix()+validity)
			}
			for _, attribute := range []string{"HttpOnly", "SameSite=Strict", "Secure"} {
				if !strings.Contains(header, attribute) {
					t.Fatalf("%s: %q lacks %s", route, header, attribute)
				}
			}
			if strings.Contains(header, "Max-Age=") != (ttl != 0) {
				t.Fatalf("%s: Max-Age in %q with ttl %v", route, header, ttl)
			}
		}
	}
}

func TestRejectedCookiesAreNotRenewedAndBearerAuthDoesNotMintACookie(t *testing.T) {
	defer skipIfUnported(t)
	options := detachedOptions(t)
	key := options.cookieKey
	options.SetAPIToken("test-bearer")
	app := serve(options)
	for _, route := range []string{"/api/v1/snapshot", "/api/v1/sessions"} {
		for _, value := range []*string{
			nil,
			ptr("malformed"),
			ptr(signedCookieValue(key, "expired-viewer", nowUnix())),
			ptr(signedCookieValue([]byte("wrong-key"), "wrong-viewer", nowUnix()+3600)),
		} {
			headers := map[string]string{}
			if value != nil {
				headers["Cookie"] = CookieName + "=" + *value
			}
			response := getWith(app, route, headers)
			if response.Code != http.StatusUnauthorized {
				t.Fatalf("%s with %v = %d, want 401", route, value, response.Code)
			}
			if response.Header().Get("Set-Cookie") != "" {
				t.Fatalf("%s with %v set a cookie", route, value)
			}
		}
	}
	response := getWith(app, "/api/v1/sessions", map[string]string{"Authorization": "Bearer test-bearer"})
	if response.Code != http.StatusOK {
		t.Fatalf("bearer = %d, want 200", response.Code)
	}
	if response.Header().Get("Set-Cookie") != "" {
		t.Fatal("bearer authentication minted a cookie")
	}
}

func TestBookmarkedQrLoginSurvivesRestartAndIsRevokedWithTheKey(t *testing.T) {
	requireViewerRoutes(t)
	path := filepath.Join(t.TempDir(), "phone-cookie-key")
	original := detachedOptions(t)
	key, err := targets.LoadOrCreateCookieKey(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := original.SetCookieKey(key); err != nil {
		t.Fatal(err)
	}
	url := "/auth/login?token=" + original.LoginToken()
	for i := 0; i < 2; i++ {
		restarted := detachedOptions(t)
		key, err := targets.LoadOrCreateCookieKey(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := restarted.SetCookieKey(key); err != nil {
			t.Fatal(err)
		}
		app := serve(restarted)
		response := getWith(app, url, nil)
		if response.Code != http.StatusSeeOther {
			t.Fatalf("login = %d, want 303", response.Code)
		}
		if response.Header().Get("Location") != "/" || response.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("headers = %v", response.Header())
		}
		cookie, _, _ := strings.Cut(response.Header().Get("Set-Cookie"), ";")
		if got := getWith(app, "/api/v1/snapshot", map[string]string{"Cookie": cookie}).Code; got != http.StatusOK {
			t.Fatalf("snapshot = %d, want 200", got)
		}
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	rotated := detachedOptions(t)
	key, err = targets.LoadOrCreateCookieKey(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := rotated.SetCookieKey(key); err != nil {
		t.Fatal(err)
	}
	response := getWith(serve(rotated), url, nil)
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("login with a rotated key = %d, want 401", response.Code)
	}
	if response.Header().Get("Set-Cookie") != "" {
		t.Fatal("a rotated key still set a cookie")
	}
}
