package workerbin

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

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
		helper    bool // SSL_CERT_* reach the system pool only in the helper's fresh process
	}{
		{"http", "http://0.0.0.0:0", env{"HTTP_PROXY": proxy.URL, "ALL_PROXY": "http://127.0.0.1:65536"}, "proxied", 0, false},
		{"https", target, env{"HTTPS_PROXY": proxy.URL}, "", 1, false},
		{"all", target, env{"ALL_PROXY": proxy.URL}, "", 1, false},
		{"bypass", target, env{"HTTPS_PROXY": proxy.URL, "NO_PROXY": "0.0.0.0"}, "", 0, false},
		{"ambient", target, nil, "", 1, false},
		{"clear", target, env{"HTTPS_PROXY": ""}, "", 0, false},
		{"badProxy", target, env{"HTTPS_PROXY": "http://private-user:private-password@127.0.0.1:65536", "ALL_PROXY": proxy.URL}, "", 0, false},
		{"untrusted", server.URL, nil, "", 0, false},
		{"file", server.URL, env{"SSL_CERT_FILE": cert}, "catalog", 0, true},
		{"codex", server.URL, env{"CODEX_CA_CERTIFICATE": cert}, "catalog", 0, false},
		{"codexAndBadSSL", server.URL, env{"CODEX_CA_CERTIFICATE": cert, "SSL_CERT_FILE": bad}, "catalog", 0, true},
		{"directory", server.URL, env{"SSL_CERT_DIR": dir}, "catalog", 0, true},
		{"missing", target, env{"HTTPS_PROXY": proxy.URL, "CODEX_CA_CERTIFICATE": bad + ".missing"}, "", 0, false},
		{"invalid", target, env{"HTTPS_PROXY": proxy.URL, "CODEX_CA_CERTIFICATE": bad}, "", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "ambient" || tc.name == "clear" {
				t.Setenv("HTTPS_PROXY", proxy.URL)
			}
			req := core.CodexCatalogRequest{URL: tc.url, APIKey: fetchCatalogTestKey, Environment: tc.settings}
			for _, mode := range []string{"direct", "helper"} {
				if tc.helper && mode == "direct" {
					continue
				}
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
	return runCatalogHelperProcess(t, req, "")
}

// runCatalogHelperProcess runs `worker fetch-codex-catalog` in a fresh process
// (TestMain runs Main for it). Go reads SSL_CERT_FILE and SSL_CERT_DIR once per
// process, so the helper must not share one with other tests.
func runCatalogHelperProcess(t *testing.T, req core.CodexCatalogRequest, dir string, extraEnv ...string) (int, string) {
	t.Helper()
	input, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "worker", "fetch-codex-catalog")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), extraEnv...)
	out, err := core.RunWithInput(cmd, input)
	if err != nil || len(out.Stderr) != 0 {
		t.Fatalf("err=%v stderr=%q", err, out.Stderr)
	}
	return out.Status.ExitCode(), string(out.Stdout)
}

// selfSignedCatalogServer serves "catalog" under its own certificate, unlike
// httptest.NewTLSServer, whose certificate every such server shares.
func selfSignedCatalogServer(t *testing.T) (url, certPEM string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), NotAfter: time.Now().Add(time.Hour),
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
		KeyUsage:    x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, IsCA: true, BasicConstraintsValid: true,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("catalog")) }))
	server.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
	server.StartTLS()
	t.Cleanup(server.Close)
	return server.URL, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func TestFetchCodexCatalogHelperTrustSources(t *testing.T) {
	aURL, aPEM := selfSignedCatalogServer(t)
	bURL, bPEM := selfSignedCatalogServer(t)
	checkout, elsewhere := t.TempDir(), t.TempDir()
	for name, content := range map[string]string{"a.pem": aPEM, "b.pem": bPEM} {
		if err := os.WriteFile(filepath.Join(checkout, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	a, b := filepath.Join(checkout, "a.pem"), filepath.Join(checkout, "b.pem")
	for _, key := range []string{"SSL_CERT_FILE", "SSL_CERT_DIR", "CODEX_CA_CERTIFICATE"} {
		t.Setenv(key, "")
	}
	type env = map[string]string
	for _, tc := range []struct {
		name, url, cwd string
		settings       env
		ambient        []string
		trusted        bool
	}{
		{"SSL file and Codex bundle combine, SSL side", aURL, "", env{"SSL_CERT_FILE": a, "CODEX_CA_CERTIFICATE": b}, nil, true},
		{"SSL file and Codex bundle combine, Codex side", bURL, "", env{"SSL_CERT_FILE": a, "CODEX_CA_CERTIFICATE": b}, nil, true},
		{"absolute masks inherited relative", aURL, "", env{"SSL_CERT_FILE": a}, []string{"SSL_CERT_FILE=relative"}, true},
		{"empty masks inherited relative", aURL, "", env{"SSL_CERT_FILE": a, "CODEX_CA_CERTIFICATE": ""}, []string{"CODEX_CA_CERTIFICATE=relative"}, true},
		{"empty directory entries do not trust the current directory", aURL, checkout, env{"SSL_CERT_DIR": string(os.PathListSeparator)}, nil, false},
		{"explicit empty clears the inherited file", aURL, "", env{"SSL_CERT_FILE": ""}, []string{"SSL_CERT_FILE=" + a}, false},
		{"explicit empty clears the inherited directory", aURL, "", env{"SSL_CERT_DIR": ""}, []string{"SSL_CERT_DIR=" + checkout}, false},
		{"file override keeps inherited directory", aURL, "", env{"SSL_CERT_FILE": b}, []string{"SSL_CERT_DIR=" + checkout}, true},
		{"directory override keeps inherited file", aURL, "", env{"SSL_CERT_DIR": elsewhere}, []string{"SSL_CERT_FILE=" + a}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := core.CodexCatalogRequest{URL: tc.url, APIKey: fetchCatalogTestKey, Environment: tc.settings}
			status, output := runCatalogHelperProcess(t, req, tc.cwd, tc.ambient...)
			if tc.trusted && (status != 0 || output != "catalog") {
				t.Fatalf("status=%d output=%q, want the catalog", status, output)
			}
			if !tc.trusted && (status != core.CodexCatalogUnavailableExitCode || output == "" || strings.Contains(output, fetchCatalogTestKey)) {
				t.Fatalf("status=%d output=%q, want unavailable", status, output)
			}
		})
	}
}

func TestFetchCodexCatalogRelativeCAPaths(t *testing.T) {
	for _, name := range []string{"SSL_CERT_FILE", "SSL_CERT_DIR", "CODEX_CA_CERTIFICATE"} {
		t.Setenv(name, "")
	}
	for name, value := range map[string]string{"SSL_CERT_FILE": "private.pem", "SSL_CERT_DIR": t.TempDir() + string(os.PathListSeparator) + "private", "CODEX_CA_CERTIFICATE": "private.pem"} {
		req := core.CodexCatalogRequest{URL: "https://127.0.0.1:0", APIKey: fetchCatalogTestKey}
		for _, ambient := range [][]string{{name + "=" + value}, nil} {
			if ambient == nil {
				req.Environment = map[string]string{name: value}
			}
			status, out := runCatalogHelperProcess(t, req, "", ambient...)
			if status != 78 || out != name+" must be an absolute path for model catalog requests" {
				t.Fatalf("%s inherited=%v status=%d output=%q", name, ambient != nil, status, out)
			}
		}
	}
}
