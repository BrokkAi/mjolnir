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
	"runtime"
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
				return nil, fmt.Errorf("invalid proxy in %s", name)
			}
			proxy = "http://" + proxy
		}
		// httpproxy silently ignores malformed URLs. Keep credentials out of errors.
		u, err := url.Parse(proxy)
		if err != nil || u.Hostname() == "" {
			return nil, fmt.Errorf("invalid proxy in %s", name)
		}
		switch u.Scheme {
		case "http", "https", "socks5", "socks5h":
			// All proxy schemes supported by net/http.Transport.
		default:
			return nil, fmt.Errorf("unsupported proxy scheme in %s", name)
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
	var err error
	if file == "" && dirs == "" {
		roots, err = x509.SystemCertPool()
		if err != nil {
			return nil, fmt.Errorf("load system trust store: %w", err)
		}
	} else {
		// Go 1.27 crypto/x509/root_linux.go searches the file and directory
		// lists independently. Darwin and Windows have no default disk paths.
		var files, directories []string
		if runtime.GOOS == "linux" {
			files = []string{
				"/etc/ssl/certs/ca-certificates.crt",
				"/etc/pki/tls/certs/ca-bundle.crt",
				"/etc/ssl/ca-bundle.pem",
				"/etc/pki/tls/cacert.pem",
				"/etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem",
				"/etc/ssl/cert.pem",
			}
			directories = []string{"/etc/ssl/certs", "/etc/pki/tls/certs"}
		}
		roots, err = claudeDiskRoots(file, dirs, files, directories)
		if err != nil {
			return nil, err
		}
	}
	if extra != "" {
		if err := addClaudeCAFile(roots, "NODE_EXTRA_CA_CERTS", extra); err != nil {
			return nil, err
		}
	}
	return roots, nil
}

func addClaudeCAFile(roots *x509.CertPool, name, path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	if !roots.AppendCertsFromPEM(data) {
		return fmt.Errorf("%s: no valid PEM certificates in %s", name, path)
	}
	return nil
}

// Match crypto/x509's best-effort search of default sources, but report
// failures for paths explicitly selected by the profile.
func claudeDiskRoots(file, dirs string, defaultFiles, defaultDirs []string) (*x509.CertPool, error) {
	roots := x509.NewCertPool()
	if file != "" {
		if err := addClaudeCAFile(roots, "SSL_CERT_FILE", file); err != nil {
			return nil, err
		}
	} else {
		for _, path := range defaultFiles {
			if data, err := os.ReadFile(path); err == nil {
				roots.AppendCertsFromPEM(data)
				break
			}
		}
	}
	directories := defaultDirs
	if dirs != "" {
		directories = filepath.SplitList(dirs)
	}
	hasDir := false
	for _, dir := range directories {
		if dir == "" {
			continue
		}
		hasDir = true
		entries, err := os.ReadDir(dir)
		if err != nil && dirs != "" {
			return nil, fmt.Errorf("SSL_CERT_DIR: %w", err)
		}
		found := false
		for _, entry := range entries {
			// Directories also contain README files, CRLs and symlinks.
			path := filepath.Join(dir, entry.Name())
			if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() {
				continue
			}
			data, err := os.ReadFile(path)
			if err != nil {
				if dirs != "" {
					return nil, fmt.Errorf("SSL_CERT_DIR: %w", err)
				}
				continue
			}
			found = roots.AppendCertsFromPEM(data) || found
		}
		if dirs != "" && !found {
			return nil, fmt.Errorf("SSL_CERT_DIR: no certificates in %s", dir)
		}
	}
	if dirs != "" && !hasDir {
		return nil, errors.New("SSL_CERT_DIR: no directory specified")
	}
	return roots, nil
}
