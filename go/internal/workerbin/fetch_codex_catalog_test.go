package workerbin

import (
	"bytes"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

const fetchCatalogTestKey = "sk-helper-secret-9913"

func fetchCatalogRequestJSON(url string) string {
	return fmt.Sprintf(`{"url":%q,"api_key":%q}`, url, fetchCatalogTestKey)
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) {
	return 0, errors.New("disk full " + fetchCatalogTestKey)
}

func TestFetchCodexCatalogHelperWritesALargeBodyToStdoutUnchanged(t *testing.T) {
	body := []byte(`{"models":[` + strings.Repeat(`{"slug":"m"},`, 10000) + `{"slug":"last"}]}`)
	var authorization string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authorization = r.Header.Get("Authorization")
		_, _ = w.Write(body)
	}))
	defer server.Close()
	var stdout, stderr bytes.Buffer
	status := runFetchCodexCatalog(strings.NewReader(fetchCatalogRequestJSON(server.URL)), &stdout, &stderr)
	if status != 0 || !bytes.Equal(stdout.Bytes(), body) || stderr.Len() != 0 || len(body) < 64*1024 {
		t.Fatalf("status=%d stdout=%d bytes (want %d) stderr=%q", status, stdout.Len(), len(body), stderr.String())
	}
	if authorization != "Bearer "+fetchCatalogTestKey {
		t.Fatalf("authorization = %q", authorization)
	}
}

func TestFetchCodexCatalogHelperTreatsARedirectBodyAsTheCatalog(t *testing.T) {
	sinkHit := false
	sink := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { sinkHit = true }))
	defer sink.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", sink.URL)
		w.WriteHeader(http.StatusTemporaryRedirect)
		_, _ = w.Write([]byte(`{"data":[{"id":"gpt"}]}`))
	}))
	defer server.Close()
	var stdout, stderr bytes.Buffer
	status := runFetchCodexCatalog(strings.NewReader(fetchCatalogRequestJSON(server.URL)), &stdout, &stderr)
	if status != 0 || stdout.String() != `{"data":[{"id":"gpt"}]}` || sinkHit {
		t.Fatalf("status=%d stdout=%q sinkHit=%v", status, stdout.String(), sinkHit)
	}
}

func TestFetchCodexCatalogHelperReportsProviderErrorsAsUnavailableWithOnlyTheStatus(t *testing.T) {
	for status, want := range map[int]string{
		http.StatusUnauthorized:        "HTTP status 401 Unauthorized",
		http.StatusInternalServerError: "HTTP status 500 Internal Server Error",
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(status)
			_, _ = w.Write([]byte("provider echo " + fetchCatalogTestKey))
		}))
		var stdout, stderr bytes.Buffer
		got := runFetchCodexCatalog(strings.NewReader(fetchCatalogRequestJSON(server.URL+"/p?k="+fetchCatalogTestKey)), &stdout, &stderr)
		server.Close()
		if got != core.CodexCatalogUnavailableExitCode || stdout.String() != want || stderr.Len() != 0 {
			t.Fatalf("%d: status=%d stdout=%q stderr=%q, want 69 and %q", status, got, stdout.String(), stderr.String(), want)
		}
	}
}

func TestFetchCodexCatalogInvalidURL(t *testing.T) {
	for _, url := range []string{
		"http://a b/private", "ftp://provider.example/v1/models",
		"//provider.example/models", "http://:8080/models",
	} {
		var stdout, stderr bytes.Buffer
		status := runFetchCodexCatalog(strings.NewReader(fetchCatalogRequestJSON(url)), &stdout, &stderr)
		if status != 65 || stdout.Len() != 0 || stderr.Len() != 0 {
			t.Fatalf("%q: status=%d stdout=%q stderr=%q", url, status, stdout.String(), stderr.String())
		}
	}
}

func TestFetchCodexCatalogHelperMalformedRequestsFailOrdinarilyWithoutEchoingInput(t *testing.T) {
	for name, input := range map[string]string{
		"empty":         "",
		"not json":      "url=http://x key=" + fetchCatalogTestKey,
		"unknown field": `{"url":"http://127.0.0.1:1","api_key":"` + fetchCatalogTestKey + `","extra":1}`,
		"wrong type":    `{"url":7,"api_key":"` + fetchCatalogTestKey + `"}`,
	} {
		var stdout, stderr bytes.Buffer
		status := runFetchCodexCatalog(strings.NewReader(input), &stdout, &stderr)
		if status != 1 || stdout.Len() != 0 || stderr.Len() == 0 || strings.Contains(stderr.String(), fetchCatalogTestKey) {
			t.Fatalf("%s: status=%d stdout=%q stderr=%q", name, status, stdout.String(), stderr.String())
		}
	}
}

func TestFetchCodexCatalogHelperStdoutWriteFailuresAreNotProviderFailures(t *testing.T) {
	ok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("{}")) }))
	defer ok.Close()
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(503) }))
	defer bad.Close()
	for _, url := range []string{ok.URL, bad.URL} {
		var stderr bytes.Buffer
		status := runFetchCodexCatalog(strings.NewReader(fetchCatalogRequestJSON(url)), failingWriter{}, &stderr)
		if status != 1 || strings.Contains(stderr.String(), fetchCatalogTestKey) {
			t.Fatalf("status=%d stderr=%q, want an ordinary failure that does not quote the writer's error", status, stderr.String())
		}
	}
}

// The hidden command is registered on the real command line.
func TestWorkerFetchCodexCatalogIsAHiddenCommand(t *testing.T) {
	parsed, err := parseCli([]string{"hel", "worker", "fetch-codex-catalog"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := parsed.command.(commandWorker).command.(workerCommandFetchCodexCatalog); !ok {
		t.Fatalf("parsed %#v", parsed)
	}
}

func TestFetchCodexCatalogEnvironment(t *testing.T) {
	for _, key := range []string{"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "ALL_PROXY", "REQUEST_METHOD", "SSL_CERT_FILE", "SSL_CERT_DIR", "CODEX_CA_CERTIFICATE"} {
		t.Setenv(key, "")
		t.Setenv(strings.ToLower(key), "")
	}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("catalog"))
	}))
	defer server.Close()
	dir := t.TempDir()
	cert := filepath.Join(dir, "root.pem")
	if err := os.WriteFile(cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	bad := filepath.Join(t.TempDir(), "private-path.pem")
	if err := os.WriteFile(bad, []byte("invalid PEM"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Port zero on the unspecified address cannot reach a provider, needs
	// no DNS, and avoids Go's automatic proxy bypass for loopback hosts.
	const target = "https://0.0.0.0:0"
	var connects atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodConnect && r.Host == "0.0.0.0:0" {
			connects.Add(1)
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if r.Method != http.MethodGet || !r.URL.IsAbs() {
			t.Errorf("unexpected proxy request %s %s", r.Method, r.URL)
		}
		_, _ = w.Write([]byte("proxied"))
	}))
	defer proxy.Close()

	type env = map[string]string
	for _, tc := range []struct {
		name, url string
		settings  env
		body      string // empty means unavailable
		connects  int32
	}{
		{"http", "http://0.0.0.0:0", env{"HTTP_PROXY": proxy.URL, "ALL_PROXY": "http://127.0.0.1:65536"}, "proxied", 0},
		{"https", target, env{"HTTPS_PROXY": proxy.URL}, "", 1},
		{"all", target, env{"ALL_PROXY": proxy.URL}, "", 1},
		{"bypass", target, env{"HTTPS_PROXY": proxy.URL, "NO_PROXY": "0.0.0.0"}, "", 0},
		{"ambient", target, nil, "", 1},
		{"clear", target, env{"HTTPS_PROXY": ""}, "", 0},
		{"badProxy", target, env{"HTTPS_PROXY": "http://private-user:private-password@127.0.0.1:65536", "ALL_PROXY": proxy.URL}, "", 0},
		{"untrusted", server.URL, nil, "", 0},
		{"file", server.URL, env{"SSL_CERT_FILE": cert}, "catalog", 0},
		{"codex", server.URL, env{"CODEX_CA_CERTIFICATE": cert, "SSL_CERT_FILE": bad}, "catalog", 0},
		{"directory", server.URL, env{"SSL_CERT_DIR": dir}, "catalog", 0},
		{"missing", target, env{"HTTPS_PROXY": proxy.URL, "SSL_CERT_FILE": bad + ".missing"}, "", 0},
		{"invalid", target, env{"HTTPS_PROXY": proxy.URL, "CODEX_CA_CERTIFICATE": bad}, "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "ambient" || tc.name == "clear" {
				t.Setenv("HTTPS_PROXY", proxy.URL)
			}
			req := core.CodexCatalogRequest{URL: tc.url, APIKey: fetchCatalogTestKey, Environment: tc.settings}
			for _, mode := range []string{"direct", "helper"} {
				t.Run(mode, func(t *testing.T) {
					connects.Store(0)
					status, output := fetchCatalogForTest(t, req, mode)
					if got := connects.Load(); got != tc.connects {
						t.Errorf("got %d CONNECTs, want %d", got, tc.connects)
					}
					if tc.body != "" {
						if status != 0 || output != tc.body {
							t.Errorf("status=%d output=%q, want success with %q", status, output, tc.body)
						}
						return
					}
					if status != core.CodexCatalogUnavailableExitCode || output == "" || strings.Contains(output, "private-") || strings.Contains(output, fetchCatalogTestKey) {
						t.Errorf("want sanitized unavailable error, got status=%d output=%q", status, output)
					}
				})
			}
		})
	}
}

func fetchCatalogForTest(t *testing.T, req core.CodexCatalogRequest, mode string) (int, string) {
	t.Helper()
	if mode == "direct" {
		body, err := req.Fetch()
		if err == nil {
			return 0, string(body)
		}
		var unavailable *core.CodexCatalogUnavailableError
		if !errors.As(err, &unavailable) || len(body) != 0 {
			t.Fatalf("body=%q error=%v", body, err)
		}
		return core.CodexCatalogUnavailableExitCode, unavailable.Error()
	}
	input, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	status := runFetchCodexCatalog(bytes.NewReader(input), &stdout, &stderr)
	if stderr.Len() != 0 {
		t.Fatalf("stderr=%q", stderr.String())
	}
	return status, stdout.String()
}
