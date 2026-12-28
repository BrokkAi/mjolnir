package accounts

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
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
	var config httpproxy.Config
	for _, name := range []string{"https_proxy", "HTTPS_PROXY", "http_proxy", "HTTP_PROXY"} {
		proxy := get(name)
		if proxy == "" {
			continue
		}
		if !strings.Contains(proxy, "://") {
			if _, _, err := net.SplitHostPort(proxy); err != nil || strings.ContainsAny(proxy, "/@") {
				return nil, fmt.Errorf("invalid HTTP or HTTPS proxy in %s", name)
			}
			proxy = "http://" + proxy
		}
		// httpproxy silently ignores malformed URLs. Keep credentials out of errors.
		u, err := url.Parse(proxy)
		if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") {
			return nil, fmt.Errorf("invalid HTTP or HTTPS proxy in %s", name)
		}
		config.HTTPSProxy = proxy
		if name == "http_proxy" || name == "HTTP_PROXY" {
			config.HTTPProxy = proxy
		}
		break
	}
	noProxy := get("no_proxy")
	if noProxy == "" {
		noProxy = get("NO_PROXY")
	}
	config.NoProxy = strings.Join(strings.Fields(noProxy), ",")
	proxyFor := config.ProxyFunc()

	roots, err := claudeUsageRoots(environment, get)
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
		p, err := proxyFor(req.URL)
		// net/http uses the same TLS config for both sides of CONNECT.
		if p != nil && p.Scheme == "https" && cert != "" {
			return nil, errors.New("cannot send CLAUDE_CODE_CLIENT_CERT through an HTTPS proxy without offering it to the proxy")
		}
		return p, err
	}
	return &http.Client{
		Transport: transport,
		Timeout:   usageTimeout,
		// Keep the login and any client certificate at the OAuth origin.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}, nil
}

// Explicit OpenSSL paths select the base trust store. NODE_EXTRA_CA_CERTS
// adds to that store or to the platform roots. Never disable verification.
func claudeUsageRoots(profile map[string]string, get func(string) string) (*x509.CertPool, error) {
	if store := get("CLAUDE_CODE_CERT_STORE"); store != "" {
		system := false
		for entry := range strings.SplitSeq(store, ",") {
			system = system || strings.TrimSpace(entry) == "system"
		}
		if !system {
			return nil, errors.New("Claude usage requires system trust in CLAUDE_CODE_CERT_STORE")
		}
	}
	// Keep Go's platform defaults for inherited SSL_CERT_* values. Its
	// cached system pool cannot remove an inherited override on demand.
	file, dirs, extra := "", "", get("NODE_EXTRA_CA_CERTS")
	_, setFile := core.LookupEnvironment(profile, "SSL_CERT_FILE")
	_, setDirs := core.LookupEnvironment(profile, "SSL_CERT_DIR")
	if setFile || setDirs {
		file, dirs = get("SSL_CERT_FILE"), get("SSL_CERT_DIR")
		if file == "" && dirs == "" && (os.Getenv("SSL_CERT_FILE") != "" || os.Getenv("SSL_CERT_DIR") != "") {
			return nil, errors.New("Claude usage cannot clear the daemon's SSL_CERT_FILE or SSL_CERT_DIR without a replacement trust store")
		}
	}
	if file == "" && dirs == "" && extra == "" {
		return nil, nil
	}
	var roots *x509.CertPool
	if file == "" && dirs == "" {
		var err error
		roots, err = x509.SystemCertPool()
		if err != nil {
			return nil, fmt.Errorf("load system trust store: %w", err)
		}
	} else {
		roots = x509.NewCertPool()
	}
	add := func(name, path string) (bool, error) {
		data, err := os.ReadFile(path)
		if err != nil {
			return false, fmt.Errorf("%s: %w", name, err)
		}
		ok := roots.AppendCertsFromPEM(data)
		if !ok && name != "SSL_CERT_DIR" {
			return false, fmt.Errorf("%s: no valid PEM certificates in %s", name, path)
		}
		return ok, nil
	}
	if file != "" {
		if _, err := add("SSL_CERT_FILE", file); err != nil {
			return nil, err
		}
	}
	hasDir := false
	for _, dir := range filepath.SplitList(dirs) {
		if dir == "" {
			continue
		}
		hasDir = true
		entries, err := os.ReadDir(dir)
		if err != nil {
			return nil, fmt.Errorf("SSL_CERT_DIR: %w", err)
		}
		found := false
		for _, entry := range entries {
			// Certificate directories can also contain README files, CRLs
			// and symlinks to other directories.
			path := filepath.Join(dir, entry.Name())
			if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() {
				ok, err := add("SSL_CERT_DIR", path)
				if err != nil {
					return nil, err
				}
				found = found || ok
			}
		}
		if !found {
			return nil, fmt.Errorf("SSL_CERT_DIR: no certificates in %s", dir)
		}
	}
	if dirs != "" && !hasDir {
		return nil, errors.New("SSL_CERT_DIR: no directory specified")
	}
	if extra != "" {
		if _, err := add("NODE_EXTRA_CA_CERTS", extra); err != nil {
			return nil, err
		}
	}
	return roots, nil
}
