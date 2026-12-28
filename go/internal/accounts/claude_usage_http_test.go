package accounts

import (
	"bufio"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestClaudeUsageProfileHTTPS(t *testing.T) {
	for _, key := range []string{
		"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "NO_PROXY", "no_proxy",
		"SSL_CERT_DIR", "SSL_CERT_FILE", "NODE_EXTRA_CA_CERTS", "CLAUDE_CODE_CERT_STORE",
		"CLAUDE_CODE_CLIENT_CERT", "CLAUDE_CODE_CLIENT_KEY", "CLAUDE_CODE_CLIENT_KEY_PASSPHRASE",
	} {
		t.Setenv(key, "")
	}
	const usage = `{"five_hour":{"utilization":25}}`
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, usage)
	}))
	defer origin.Close()
	dir := t.TempDir()
	ca := filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: origin.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	bad := filepath.Join(dir, "README")
	if err := os.WriteFile(bad, []byte("not a certificate"), 0600); err != nil {
		t.Fatal(err)
	}

	// Terminate CONNECT locally using httptest's certificate for example.com.
	tunnel := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect || r.Host != "example.com:443" {
			t.Errorf("unexpected proxy request %s %s", r.Method, r.Host)
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		if _, err := io.WriteString(conn, "HTTP/1.1 200 OK\r\n\r\n"); err != nil {
			t.Error(err)
			return
		}
		secure := tls.Server(conn, origin.TLS)
		defer secure.Close()
		req, err := http.ReadRequest(bufio.NewReader(secure))
		if err != nil {
			t.Error(err)
			return
		}
		defer req.Body.Close()
		if _, err := io.WriteString(secure, "HTTP/1.1 200 OK\r\nConnection: close\r\n\r\n"+usage); err != nil {
			t.Error(err)
		}
	})

	query := func(endpoint string, env map[string]string, wantSuccess bool) {
		t.Helper()
		home := t.TempDir()
		claudeWriteCredentials(t, home, claudeCredentials("current", quotaStr("refresh"), core.EpochMillis()+60_000))
		refresh := &claudeRefreshExecutor{t: t, home: home}
		report, err := claudeQueryWith(t.Context(), home, env, endpoint+"/usage", refresh.executor())
		if wantSuccess {
			if err != nil || report.FiveHour == nil || report.FiveHour.RemainingPercent != 75 {
				t.Fatalf("%s: usage = %#v, error = %v", endpoint, report.FiveHour, err)
			}
		} else if err == nil {
			t.Fatalf("%s: unexpected success with %v", endpoint, env)
		}
	}
	for _, key := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy"} {
		var connects atomic.Int32
		proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			connects.Add(1)
			tunnel.ServeHTTP(w, r)
		}))
		defer proxy.Close()
		query("https://example.com", map[string]string{key: proxy.URL, "NODE_EXTRA_CA_CERTS": ca}, true)
		if connects.Load() == 0 {
			t.Fatalf("%s ignored", key)
		}
	}
	// Go's default transport supported both SOCKS spellings before the
	// client started resolving proxy settings per profile.
	for _, scheme := range []string{"socks5", "socks5h"} {
		t.Run(scheme, func(t *testing.T) {
			addr := scheme + "://127.0.0.1:1080"
			t.Setenv("HTTPS_PROXY", addr)
			client, err := claudeUsageClient(nil)
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(http.MethodGet, usageURL, nil)
			proxy, err := client.Transport.(*http.Transport).Proxy(req)
			if err != nil || proxy == nil || proxy.String() != addr {
				t.Fatalf("proxy = %v, %v, want %s", proxy, err, addr)
			}
		})
	}
	const proxyURL = "http://127.0.0.1:8080"
	client, err := claudeUsageClient(map[string]string{"HTTPS_PROXY": proxyURL, "NO_PROXY": "usage.invalid"})
	if err != nil {
		t.Fatal(err)
	}
	for endpoint, want := range map[string]string{
		"https://usage.invalid": "",
		"https://other.invalid": proxyURL,
		"http://other.invalid":  "",
	} {
		req := httptest.NewRequest(http.MethodGet, endpoint+"/usage", nil)
		proxy, err := client.Transport.(*http.Transport).Proxy(req)
		if err != nil {
			t.Fatal(err)
		}
		got := ""
		if proxy != nil {
			got = proxy.String()
		}
		if got != want {
			t.Errorf("proxy for %s = %q, want %q", endpoint, got, want)
		}
	}

	// Require proof of the configured client identity on a separate server.
	mtls := httptest.NewUnstartedServer(origin.Config.Handler)
	mtls.TLS = &tls.Config{ClientAuth: tls.RequireAnyClientCert}
	mtls.StartTLS()
	defer mtls.Close()
	der, err := x509.MarshalPKCS8PrivateKey(origin.TLS.Certificates[0].PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	key := filepath.Join(t.TempDir(), "client.key")
	if err := os.WriteFile(key, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0600); err != nil {
		t.Fatal(err)
	}
	query(mtls.URL, map[string]string{
		"NODE_EXTRA_CA_CERTS": ca, "CLAUDE_CODE_CLIENT_CERT": ca, "CLAUDE_CODE_CLIENT_KEY": key,
	}, true)

	// A successful profile must not add its CA to the next profile's roots.
	query(origin.URL, map[string]string{"NODE_EXTRA_CA_CERTS": ca}, true)
	query(origin.URL, map[string]string{"SSL_CERT_FILE": ca}, true)
	sep := string(os.PathListSeparator)
	query(origin.URL, map[string]string{"SSL_CERT_DIR": sep + dir + sep}, true)
	if _, err := claudeUsageClient(map[string]string{"SSL_CERT_DIR": sep}); err == nil || !strings.Contains(err.Error(), "SSL_CERT_DIR") {
		t.Errorf("empty directory list: want SSL_CERT_DIR error, got %v", err)
	}
	query(origin.URL, map[string]string{"NODE_TLS_REJECT_UNAUTHORIZED": "0"}, false)
	t.Setenv("SSL_CERT_FILE", ca)
	if _, err := claudeUsageClient(map[string]string{"SSL_CERT_FILE": ""}); err == nil {
		t.Error("profile silently reused an excluded daemon CA")
	}
	t.Setenv("SSL_CERT_FILE", "")
	for _, path := range []string{bad, filepath.Join(dir, "missing.pem")} {
		for _, env := range []map[string]string{
			{"NODE_EXTRA_CA_CERTS": path},
			{"NODE_EXTRA_CA_CERTS": path, "NODE_TLS_REJECT_UNAUTHORIZED": "0"},
		} {
			if _, err := claudeUsageClient(env); err == nil || !strings.Contains(err.Error(), "NODE_EXTRA_CA_CERTS") {
				t.Errorf("client with %v: want NODE_EXTRA_CA_CERTS error, got %v", env, err)
			}
		}
	}
}
