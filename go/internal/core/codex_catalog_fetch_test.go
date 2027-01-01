package core

import (
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const catalogTestKey = "sk-catalog-secret-4471"

// codexCatalogLargeBody is well over a 64 KiB pipe buffer.
func codexCatalogLargeBody() []byte {
	return []byte(`{"models":[` + strings.Repeat(`{"slug":"m"},`, 10000) + `{"slug":"last"}]}`)
}

func TestCodexCatalogFetchReturnsALargeBodyAndSendsBearerKeyAndAccept(t *testing.T) {
	body := codexCatalogLargeBody()
	var method, authorization, accept string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method, authorization, accept = r.Method, r.Header.Get("Authorization"), r.Header.Get("Accept")
		_, _ = w.Write(body)
	}))
	defer server.Close()
	got, err := CodexCatalogRequest{URL: server.URL + "/v1/models", APIKey: catalogTestKey}.Fetch()
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(body) || len(got) < 64*1024 {
		t.Fatalf("got %d bytes, want the %d-byte body unchanged", len(got), len(body))
	}
	if method != http.MethodGet || authorization != "Bearer "+catalogTestKey || accept != "application/json" {
		t.Fatalf("request: %s authorization=%q accept=%q", method, authorization, accept)
	}
}

func TestCodexCatalogFetchFollowsNoRedirectAndKeepsTheRedirectBody(t *testing.T) {
	var sinkHits atomic.Int32
	sink := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { sinkHits.Add(1) }))
	defer sink.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", sink.URL)
		w.WriteHeader(http.StatusFound)
		_, _ = w.Write([]byte(`{"models":[{"slug":"moved"}]}`))
	}))
	defer server.Close()
	got, err := CodexCatalogRequest{URL: server.URL, APIKey: catalogTestKey}.Fetch()
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != `{"models":[{"slug":"moved"}]}` {
		t.Fatalf("body = %q", got)
	}
	if sinkHits.Load() != 0 {
		t.Fatal("the redirect target received a request, which would carry the key")
	}
}

func TestCodexCatalogFetchReportsErrorStatusesWithoutTheBodyKeyOrURL(t *testing.T) {
	for status, want := range map[int]string{
		http.StatusUnauthorized:        "HTTP status 401 Unauthorized",
		http.StatusInternalServerError: "HTTP status 500 Internal Server Error",
		http.StatusServiceUnavailable:  "HTTP status 503 Service Unavailable",
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Echo", catalogTestKey)
			w.WriteHeader(status)
			_, _ = w.Write([]byte("provider said: " + catalogTestKey + " " + r.URL.Path))
		}))
		_, err := CodexCatalogRequest{URL: server.URL + "/secret-path?token=" + catalogTestKey, APIKey: catalogTestKey}.Fetch()
		server.Close()
		var unavailable *CodexCatalogUnavailableError
		if !errors.As(err, &unavailable) || unavailable.Reason != want || err.Error() != want {
			t.Fatalf("status %d: error = %v, want unavailable %q", status, err, want)
		}
	}
}

func TestCodexCatalogFetchNetworkErrorsNameNeitherURLNorKey(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	_ = listener.Close()
	_, err = CodexCatalogRequest{
		URL:    "http://user:" + catalogTestKey + "@" + address + "/secret-path?token=" + catalogTestKey,
		APIKey: catalogTestKey,
	}.Fetch()
	var unavailable *CodexCatalogUnavailableError
	if !errors.As(err, &unavailable) {
		t.Fatalf("error = %v, want unavailable", err)
	}
	for _, leaked := range []string{catalogTestKey, "secret-path", "token=", "http://", "Get "} {
		if strings.Contains(err.Error(), leaked) {
			t.Fatalf("error %q contains %q", err, leaked)
		}
	}
}

func TestCodexCatalogFetchTimesOutBeforeAndDuringTheBody(t *testing.T) {
	for name, handler := range map[string]http.HandlerFunc{
		"no answer": func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() },
		"stalled body": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", "1000")
			_, _ = w.Write([]byte(`{"models":`))
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		},
	} {
		server := httptest.NewServer(handler)
		_, err := CodexCatalogRequest{URL: server.URL, APIKey: catalogTestKey}.fetch(100 * time.Millisecond)
		server.Close()
		var unavailable *CodexCatalogUnavailableError
		if !errors.As(err, &unavailable) || !strings.Contains(unavailable.Reason, "timed out") {
			t.Fatalf("%s: error = %v, want unavailable, timed out", name, err)
		}
		if strings.Contains(err.Error(), catalogTestKey) || strings.Contains(err.Error(), server.URL) {
			t.Fatalf("%s: error %q leaks", name, err)
		}
	}
}

func TestCodexCatalogFetchInvalidURL(t *testing.T) {
	for _, url := range []string{
		"http://a b/private", "/private", "ftp://provider.example/v1/models",
		"//provider.example/models", "http://:8080/models",
	} {
		body, err := CodexCatalogRequest{URL: url, APIKey: catalogTestKey}.Fetch()
		if body != nil || !errors.Is(err, ErrCodexCatalogInvalidURL) || err.Error() != "the model catalog URL is not valid" {
			t.Fatalf("%q: body=%q error=%v", url, body, err)
		}
	}
}

func TestCodexCatalogFetchAcceptsHTTPSAndIPv6(t *testing.T) {
	// A valid URL with an unreachable provider is still eligible for fallback.
	_, err := CodexCatalogRequest{URL: "https://[::1]:0/models"}.Fetch()
	var unavailable *CodexCatalogUnavailableError
	if !errors.As(err, &unavailable) {
		t.Fatalf("expected a provider outage, got %v", err)
	}
}

func TestCodexCatalogProxySelection(t *testing.T) {
	const proxy = "http://proxy.example:8080"
	const other = "http://other.example:3128"
	request, err := http.NewRequest(http.MethodGet, "https://provider.example/models", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		env  map[string]string
		want string
	}{
		{map[string]string{"https_proxy": proxy}, proxy},
		{map[string]string{"HTTPS_PROXY": proxy, "ALL_PROXY": other}, proxy},
		{map[string]string{"HTTP_PROXY": other, "all_proxy": proxy}, proxy},
		{map[string]string{"HTTP_PROXY": other}, ""},
		{map[string]string{"HTTPS_PROXY": proxy, "no_proxy": "provider.example"}, ""},
	} {
		got, err := catalogProxy(request.URL, tc.env)
		if err != nil || got == nil && tc.want != "" || got != nil && got.String() != tc.want {
			t.Fatalf("proxy for %v = %v, %v, want %q", tc.env, got, err, tc.want)
		}
	}
}

func TestCodexCatalogFetchRelativeCAPaths(t *testing.T) {
	names := []string{"SSL_CERT_FILE", "SSL_CERT_DIR", "CODEX_CA_CERTIFICATE"}
	for _, name := range names {
		t.Setenv(name, "")
	}
	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			check := func(settings map[string]string) {
				t.Helper()
				req := CodexCatalogRequest{URL: "https://127.0.0.1:0", Environment: settings}
				_, err := req.Fetch()
				var rel *CodexCatalogRelativeCAPathError
				if !errors.As(err, &rel) || rel.Variable != name {
					t.Fatalf("error=%v", err)
				}
			}
			check(map[string]string{name: "private"})
			t.Setenv(name, "private")
			check(nil)
		})
	}
}

func TestCodexCatalogWindowsTrustPaths(t *testing.T) {
	req := CodexCatalogRequest{Environment: map[string]string{"ssl_cert_file": `C:\ca.pem`, "Codex_CA_certificate": "", "Ssl_cert_DIR": `;C:\one;;D:\two;`}}
	env, err := req.NetworkEnvironment(SshHostOsWindows)
	if err != nil || env["SSL_CERT_DIR"] != `C:\one;D:\two` {
		t.Fatalf("directories=%q err=%v", env["SSL_CERT_DIR"], err)
	}
	req.Environment["Ssl_cert_DIR"] += `relative`
	_, err = req.NetworkEnvironment(SshHostOsWindows)
	var rel *CodexCatalogRelativeCAPathError
	if !errors.As(err, &rel) || rel.Variable != "SSL_CERT_DIR" {
		t.Fatalf("error=%v", err)
	}
}
