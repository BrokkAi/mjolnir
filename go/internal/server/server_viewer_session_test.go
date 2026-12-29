// Port of the sign-out, discovery and event stream tests of
// mj-server/src/server/tests.rs.

package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// cookiePair is the `name=value` part of a Set-Cookie header.
func cookiePair(t *testing.T, response *httptest.ResponseRecorder) string {
	t.Helper()
	header := response.Header().Get("Set-Cookie")
	if header == "" {
		t.Fatalf("the response sets no cookie: %d", response.Code)
	}
	pair, _, _ := strings.Cut(header, ";")
	return pair
}

// runSessionRoutes checks one request per route as a subtest each, so a route
// whose handler another unit has not ported yet skips alone.
func runSessionRoutes(t *testing.T, check func(t *testing.T, route string)) {
	t.Helper()
	for _, route := range []string{"/api/v1/snapshot", "/api/v1/sessions"} {
		t.Run(route, func(t *testing.T) {
			defer skipIfUnported(t)
			check(t, route)
		})
	}
}

func TestLogoutBlocksDelayedRenewalAndRejectsPreviouslyRenewedCookies(t *testing.T) {
	app := newBundleViewerApp(t)
	cookie := loginCookie(t, app.handler)
	otherViewer := loginCookie(t, app.handler)
	early := request(app.handler, http.MethodGet, "/api/v1/snapshot", cookieHeader(cookie), "")
	earlyCookie := cookiePair(t, early)
	pending := startViewerRequest(app.handler, http.MethodPost, "/api/v1/bundles",
		map[string]string{"Cookie": cookie, "Content-Type": "application/json"}, `{"source":"owner/repo"}`)
	bundle := receiveCall(t, app.bundles, "the bundle request")
	logout := request(app.handler, http.MethodDelete, "/auth/session", cookieHeader(cookie), "")
	if logout.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", logout.Code)
	}
	if !strings.Contains(logout.Header().Get("Set-Cookie"), "Max-Age=0") {
		t.Fatalf("set-cookie = %q, want one that clears the cookie", logout.Header().Get("Set-Cookie"))
	}
	bundle.Reply.Send(InnerErr[CreateBundleResponse, BundleFailure](BundleFailureRefused{Refusal: core.RefusalUnusable("unusable source")}))
	late := awaitResponse(t, pending)
	if late.Header().Get("Set-Cookie") != "" {
		t.Fatal("a delayed response must not renew after logout")
	}
	runSessionRoutes(t, func(t *testing.T, route string) {
		for _, revoked := range []string{cookie, earlyCookie} {
			response := request(app.handler, http.MethodGet, route, cookieHeader(revoked), "")
			if response.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401", response.Code)
			}
			if response.Header().Get("Set-Cookie") != "" {
				t.Fatal("a refused request renewed a cookie")
			}
		}
		response := request(app.handler, http.MethodGet, route, cookieHeader(otherViewer), "")
		if response.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", response.Code)
		}
	})
}

func TestDesktopAndLegacyCookiesKeepTheirOriginalExpiry(t *testing.T) {
	options := detachedOptions(t)
	key := options.cookieKey
	// Cookies from the retired desktop shell remain valid until expiry.
	desktop := signedCookieValue(key, "retired-desktop-viewer", nowUnix()+3600)
	legacy := signedCookieValue(key, "legacy-viewer", nowUnix()+3600)
	app := serve(options)
	for _, value := range []string{desktop, legacy} {
		runSessionRoutes(t, func(t *testing.T, route string) {
			response := request(app, http.MethodGet, route, cookieHeader(CookieName+"="+value), "")
			if response.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200", response.Code)
			}
			if response.Header().Get("Set-Cookie") != "" {
				t.Fatal("a cookie without a renewal policy was renewed")
			}
		})
	}
}

func TestLogoutSurvivesRestartWithoutRevokingTheBookmarkedLoginUrl(t *testing.T) {
	path := filepath.Join(t.TempDir(), "phone-cookie-key")
	original := detachedOptions(t)
	if err := original.LoadCookieCredentials(context.Background(), path); err != nil {
		t.Fatal(err)
	}
	url := "/auth/login?token=" + original.LoginToken()
	app := serve(original)
	login := request(app, http.MethodGet, url, nil, "")
	cookie := cookiePair(t, login)
	logout := request(app, http.MethodDelete, "/auth/session", cookieHeader(cookie), "")
	if logout.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", logout.Code)
	}
	restartedOptions := detachedOptions(t)
	if err := restartedOptions.LoadCookieCredentials(context.Background(), path); err != nil {
		t.Fatal(err)
	}
	restarted := serve(restartedOptions)
	runSessionRoutes(t, func(t *testing.T, route string) {
		denied := request(restarted, http.MethodGet, route, cookieHeader(cookie), "")
		if denied.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", denied.Code)
		}
	})
	fresh := request(restarted, http.MethodGet, url, nil, "")
	if fresh.Code != http.StatusSeeOther {
		t.Fatalf("status = %d, want 303", fresh.Code)
	}
	newCookie := cookiePair(t, fresh)
	accepted := request(restarted, http.MethodGet, "/api/v1/snapshot", cookieHeader(newCookie), "")
	if accepted.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", accepted.Code)
	}
}

func TestLogoutReportsPersistenceFailureAndRevokesInMemory(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "phone-cookie-key")
	options := detachedOptions(t)
	if err := options.LoadCookieCredentials(context.Background(), path); err != nil {
		t.Fatal(err)
	}
	url := "/auth/login?token=" + options.LoginToken()
	// A directory at the ledger path deterministically refuses the atomic write.
	ledger := filepath.Join(directory, "phone-cookie-revocations.json")
	if err := os.Mkdir(ledger, 0o755); err != nil {
		t.Fatal(err)
	}
	app := serve(options)
	login := request(app, http.MethodGet, url, nil, "")
	cookie := cookiePair(t, login)
	response := request(app, http.MethodDelete, "/auth/session", cookieHeader(cookie), "")
	if response.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", response.Code)
	}
	if response.Header().Get("Set-Cookie") != "" {
		t.Fatal("a failed logout cleared the cookie, so it could not be retried")
	}
	denied := request(app, http.MethodGet, "/api/v1/snapshot", cookieHeader(cookie), "")
	if denied.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", denied.Code)
	}
	if err := os.Remove(ledger); err != nil {
		t.Fatal(err)
	}
	retried := request(app, http.MethodDelete, "/auth/session", cookieHeader(cookie), "")
	if retried.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", retried.Code)
	}
	restartedOptions := detachedOptions(t)
	if err := restartedOptions.LoadCookieCredentials(context.Background(), filepath.Join(directory, "phone-cookie-key")); err != nil {
		t.Fatal(err)
	}
	denied = request(serve(restartedOptions), http.MethodGet, "/api/v1/snapshot", cookieHeader(cookie), "")
	if denied.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", denied.Code)
	}
}

func TestProjectDiscoveryWordsFailuresForBrowsersAndClosesAbandonedReplies(t *testing.T) {
	app := newPlainViewerApp(t)
	headers := map[string]string{"Cookie": testViewerCookie(), "Content-Type": "application/json", "Accept-Language": "fr"}
	const body = `{"kind":"github","query":""}`
	done := startViewerRequest(app.handler, http.MethodPost, "/api/v1/projects/discover", headers, body)
	call := receiveCall(t, app.preflights, "the discovery")
	if call.discover == nil {
		t.Fatalf("expected a discovery, got %+v", call)
	}
	// A failure the controller could not complete reads as a fixed sentence
	// in the browser's language; its detail stays in the daemon log.
	const private = "exec: /home/private/bin/gh: permission denied"
	call.discover.reply.Send(InnerErr[core.ProjectDiscovery](PreflightFailureController{Message: private}))
	response := awaitResponse(t, done)
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", response.Code)
	}
	want := l10n.Msg("the controller could not look for projects")
	var answer map[string]string
	if err := json.Unmarshal(response.Body.Bytes(), &answer); err != nil {
		t.Fatal(err)
	}
	if french := want.In(l10n.For("fr")); french == want.English() || len(answer) != 1 || answer["error"] != french {
		t.Fatalf("body %s is not the fixed French sentence %q", response.Body, french)
	}

	// A client that goes away abandons the request: the controller's pending
	// work is cancelled, so the reply it owes is closed.
	ctx, cancel := context.WithCancel(context.Background())
	abandoned := httptest.NewRequest(http.MethodPost, "/api/v1/projects/discover", strings.NewReader(body)).WithContext(ctx)
	for name, value := range headers {
		abandoned.Header.Set(name, value)
	}
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		app.handler.ServeHTTP(httptest.NewRecorder(), abandoned)
	}()
	call = receiveCall(t, app.preflights, "the second discovery")
	if call.discover == nil {
		t.Fatalf("expected a discovery, got %+v", call)
	}
	cancel()
	select {
	case <-call.discover.ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("the abandoned discovery's reply was not closed")
	}
	select {
	case <-finished:
	case <-time.After(within):
		t.Fatal("the abandoned request did not finish")
	}

	// A discovery the upgrade gate refused is the handoff failure, worded for
	// the browser and carrying the marks its client retries on.
	handoff := newViewerApp(t, nil, nil, &handoffDiscoveryBackend{})
	response = request(handoff.handler, http.MethodPost, "/api/v1/projects/discover", headers, body)
	if response.Code != http.StatusServiceUnavailable || response.Header().Get("Retry-After") != "1" || response.Header().Get(UpgradeHeader) != "pending" {
		t.Fatalf("handoff answered %d with headers %v", response.Code, response.Header())
	}
	clear(answer)
	if err := json.Unmarshal(response.Body.Bytes(), &answer); err != nil {
		t.Fatal(err)
	}
	words := l10n.Msg("the Mjolnir daemon is being replaced by an upgrade; ask again")
	if french := words.In(l10n.For("fr")); french == words.English() || len(answer) != 2 || answer["error"] != french || answer["code"] != DaemonHandoffCode {
		t.Fatalf("body %s is not the French handoff failure %q", response.Body, french)
	}
}

// handoffDiscoveryBackend answers every discovery as the upgrade gate does
// while a handoff closes it.
type handoffDiscoveryBackend struct{ viewerTestBackend }

func (*handoffDiscoveryBackend) DiscoverProjects(context.Context, core.ProjectDiscoveryRequest, bool) (InnerResult[core.ProjectDiscovery, PreflightFailureController], error) {
	return InnerResult[core.ProjectDiscovery, PreflightFailureController]{}, core.UpgradeHandoffWaitingRefusal()
}

func TestBundleEndpointRejectsConflictingEmptyOrOversizedSourceSets(t *testing.T) {
	var many strings.Builder
	for i := range 33 {
		if i > 0 {
			many.WriteString(",")
		}
		many.WriteString(`"example/app"`)
	}
	for _, body := range []string{
		`{}`,
		`{"source":"example/app","sources":["example/app"]}`,
		`{"sources":[]}`,
		`{"sources":["  "]}`,
		`{"sources":["` + strings.Repeat("x", maxBundleSourceChars+1) + `"]}`,
		`{"sources":[` + many.String() + `]}`,
	} {
		app := newBundleViewerApp(t)
		response := postJSON(app.handler, "/api/v1/bundles", cookieHeader(testViewerCookie()), body)
		if response.Code != http.StatusBadRequest {
			t.Fatalf("%.80s: status = %d, want 400", body, response.Code)
		}
		if !noCall(app.bundles) {
			t.Fatalf("%.80s reached the controller", body)
		}
	}
}

func TestBundleEndpointAnswersHandoffRefusalAsRetryable503(t *testing.T) {
	app := newBundleViewerApp(t)
	done := startViewerRequest(app.handler, http.MethodPost, "/api/v1/bundles",
		map[string]string{"Cookie": testViewerCookie(), "Content-Type": "application/json"}, `{"source":"example/app"}`)
	call := receiveCall(t, app.bundles, "the bundle request")
	r, _ := core.RefusalOf(core.UpgradeHandoffWaitingRefusal())
	call.Reply.Send(InnerErr[CreateBundleResponse, BundleFailure](BundleFailureRefused{Refusal: r}))
	response := awaitResponse(t, done)
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", response.Code)
	}
	if got := jsonBody(t, response)["code"]; got != DaemonHandoffCode {
		t.Fatalf("code = %v, want %s", got, DaemonHandoffCode)
	}
	if got := response.Header().Get("Retry-After"); got != "1" {
		t.Fatalf("Retry-After = %q, want 1", got)
	}
	if got := response.Header().Get(UpgradeHeader); got != "pending" {
		t.Fatalf("%s = %q, want pending", UpgradeHeader, got)
	}
}

// A quiet runtime produces no update that could incidentally release a dead
// stream. Disconnect and daemon shutdown must release it themselves.
func TestIdleEventStreamReleasesSnapshotOnDisconnectOrShutdown(t *testing.T) {
	for _, format := range []string{"changes", "revision"} {
		for _, shutdown := range []bool{false, true} {
			snapshots, snapshotRx := async.NewWatch(ViewerSnapshot{})
			server := newTestServer(t, ViewerSnapshot{})
			server.options.SnapshotRx = snapshotRx
			server.options.browser = testBrowserSource(snapshotRx)
			released := make(chan struct{})
			server.options.browser.WatchConversations = func() func() { return func() { close(released) } }
			app := serve(server.options)
			cookie := loginCookie(t, app)

			ctx, cancel := context.WithCancel(context.Background())
			target := "/api/v1/viewer/events?format=" + format
			streamRequest := httptest.NewRequest(http.MethodGet, target, nil).WithContext(ctx)
			streamRequest.Header.Set("Cookie", cookie)
			recorder := newStreamRecorder()
			finished := make(chan struct{})
			go func() {
				defer close(finished)
				app.ServeHTTP(recorder, streamRequest)
			}()
			select {
			case <-recorder.firstWrite:
			case <-time.After(2 * time.Second):
				t.Fatalf("%s: the stream did not start", format)
			}
			if format == "changes" {
				event := recorder.text()
				hasID, hasEvent := false, false
				for _, line := range strings.Split(event, "\n") {
					hasID = hasID || strings.HasPrefix(line, "id: ")
					hasEvent = hasEvent || line == "event: runtime"
				}
				if !hasID || !hasEvent {
					t.Fatalf("the first event is %q", event)
				}
			}
			if shutdown {
				server.options.ShutdownCancel()
			} else {
				cancel()
			}
			select {
			case <-finished:
				select {
				case <-released:
				case <-time.After(2 * time.Second):
					t.Fatalf("%s: demand was not released", format)
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("%s: the stream did not end (shutdown %v)", format, shutdown)
			}
			cancel()
			// The router and its state are dropped in Rust once the request is
			// done; a Go handler keeps its receivers, so drop them here.
			snapshotRx.Close()
			select {
			case <-snapshots.Closed():
			case <-time.After(2 * time.Second):
				t.Fatalf("%s: an idle stream must release its snapshot without another publication (shutdown %v)", format, shutdown)
			}
		}
	}
}
