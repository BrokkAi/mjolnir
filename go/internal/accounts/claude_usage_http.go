package accounts

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"

	"golang.org/x/net/http/httpproxy"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// One transport per probe. ProxyFromEnvironment caches the daemon's settings,
// and a pooled connection must never carry another profile's TLS identity.
func claudeUsageClient(environment map[string]string) (*http.Client, error) {
	env := core.LayerEnvironmentForTarget(os.Environ(), core.ThisMachineOS(), environment)
	get := func(name string) string {
		value, _ := core.LookupEnvironment(env, name)
		return value
	}
	// Claude Code prefers lowercase and falls back to HTTP_PROXY for HTTPS.
	// https://code.claude.com/docs/en/network-config
	var proxyURL *url.URL
	var proxyErr error
	for _, name := range []string{"https_proxy", "HTTPS_PROXY", "http_proxy", "HTTP_PROXY"} {
		if raw := get(name); raw != "" {
			proxyURL, proxyErr = claudeProxyURL(name, raw)
			break
		}
	}
	noProxy := get("no_proxy")
	if noProxy == "" {
		noProxy = get("NO_PROXY")
	}
	// httpproxy silently drops invalid proxies. Use a valid marker only
	// to decide which destinations need the configured proxy.
	proxyFor := (&httpproxy.Config{
		HTTPSProxy: "http://proxy.invalid",
		NoProxy:    strings.Join(strings.Fields(noProxy), ","),
	}).ProxyFunc()

	roots, err := claudeUsageRoots(get)
	if err != nil {
		return nil, err
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = &tls.Config{RootCAs: roots}
	cert, key := get("CLAUDE_CODE_CLIENT_CERT"), get("CLAUDE_CODE_CLIENT_KEY")
	if cert != "" || key != "" {
		if cert == "" || key == "" {
			return nil, errors.New("CLAUDE_CODE_CLIENT_CERT and CLAUDE_CODE_CLIENT_KEY must be set together")
		}
		pair, err := tls.LoadX509KeyPair(cert, key)
		if err != nil {
			if get("CLAUDE_CODE_CLIENT_KEY_PASSPHRASE") != "" {
				return nil, errors.New("Claude usage cannot load an encrypted key with CLAUDE_CODE_CLIENT_KEY_PASSPHRASE")
			}
			return nil, fmt.Errorf("load CLAUDE_CODE_CLIENT_CERT and CLAUDE_CODE_CLIENT_KEY (unencrypted PEM required): %w", err)
		}
		transport.TLSClientConfig.Certificates = []tls.Certificate{pair}
	}
	transport.Proxy = func(req *http.Request) (*url.URL, error) {
		if proxyURL == nil && proxyErr == nil {
			return nil, nil
		}
		if marker, err := proxyFor(req.URL); err != nil || marker == nil {
			return nil, err
		}
		if proxyErr != nil {
			return nil, proxyErr
		}
		// net/http uses the same TLS config for both sides of CONNECT.
		if proxyURL.Scheme == "https" && cert != "" {
			return nil, errors.New("cannot send CLAUDE_CODE_CLIENT_CERT through an HTTPS proxy without offering it to the proxy")
		}
		return proxyURL, nil
	}
	return &http.Client{
		Transport: transport,
		Timeout:   usageTimeout,
		// Keep the login and any client certificate at the OAuth origin.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}, nil
}

// Proxy values and url.Parse errors can contain credentials.
func claudeProxyURL(name, raw string) (*url.URL, error) {
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed == nil || parsed.Hostname() == "" {
		return nil, fmt.Errorf("invalid proxy in %s", name)
	}
	switch parsed.Scheme {
	case "http", "https", "socks5", "socks5h":
		return parsed, nil
	default:
		return nil, fmt.Errorf("unsupported proxy scheme in %s", name)
	}
}

func claudeUsageRoots(get func(string) string) (*x509.CertPool, error) {
	if store := get("CLAUDE_CODE_CERT_STORE"); store != "" {
		system := false
		for entry := range strings.SplitSeq(store, ",") {
			system = system || strings.TrimSpace(entry) == "system"
		}
		if !system {
			return nil, errors.New("Claude usage requires system trust in CLAUDE_CODE_CERT_STORE")
		}
	}
	// Go 1.27 honors inherited SSL_CERT_FILE and SSL_CERT_DIR on Linux, macOS and Windows.
	extra := get("NODE_EXTRA_CA_CERTS")
	if extra == "" {
		return nil, nil
	}
	roots, err := x509.SystemCertPool()
	if err != nil {
		return nil, fmt.Errorf("load system trust store: %w", err)
	}
	data, err := os.ReadFile(extra)
	if err != nil {
		return nil, fmt.Errorf("NODE_EXTRA_CA_CERTS: %w", err)
	}
	if !roots.AppendCertsFromPEM(data) {
		return nil, fmt.Errorf("NODE_EXTRA_CA_CERTS: no valid PEM certificates in %s", extra)
	}
	return roots, nil
}
