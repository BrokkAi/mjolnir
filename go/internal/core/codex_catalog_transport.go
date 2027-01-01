package core

import (
	"crypto/tls"
	"crypto/x509"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/net/http/httpproxy"
)

// Each fetch owns its connections, proxy choice and trust pool. The default
// transport caches ambient proxy settings across unrelated sessions.
func (r CodexCatalogRequest) transport(destination *url.URL) (*http.Transport, error) {
	env := LayerEnvironmentForTarget(os.Environ(), ThisMachineOS(), r.Environment)
	proxy, err := catalogProxy(destination, env)
	if err != nil {
		return nil, err
	}
	roots, err := r.catalogRoots(env)
	if err != nil {
		return nil, err
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = http.ProxyURL(proxy)
	if roots != nil {
		transport.TLSClientConfig = &tls.Config{RootCAs: roots}
	}
	return transport, nil
}

func catalogProxy(destination *url.URL, env map[string]string) (*url.URL, error) {
	// Codex's HTTP client checks uppercase first, even when explicitly
	// cleared, then falls back from a scheme-specific proxy to ALL_PROXY.
	get := func(name string) string {
		value, ok := LookupEnvironment(env, name)
		if !ok {
			value, _ = LookupEnvironment(env, strings.ToLower(name))
		}
		return value
	}
	raw := get(strings.ToUpper(destination.Scheme) + "_PROXY")
	if raw == "" {
		raw = get("ALL_PROXY")
	}
	if raw == "" {
		return nil, nil
	}
	// httpproxy silently ignores malformed URLs. Use it only to decide
	// bypass, then validate the selected proxy without quoting credentials.
	const marker = "http://proxy.invalid"
	bypass := httpproxy.Config{
		HTTPProxy: marker, HTTPSProxy: marker, NoProxy: get("NO_PROXY"),
		CGI: get("REQUEST_METHOD") != "",
	}
	selected, err := bypass.ProxyFunc()(destination)
	if err != nil {
		return nil, &CodexCatalogUnavailableError{"cannot use HTTP proxy in a CGI environment"}
	}
	if selected == nil {
		return nil, nil
	}
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	invalid := &CodexCatalogUnavailableError{"invalid model catalog proxy"}
	proxy, err := url.Parse(raw)
	if err != nil || proxy.Hostname() == "" {
		return nil, invalid
	}
	if port := proxy.Port(); port != "" {
		if _, err := strconv.ParseUint(port, 10, 16); err != nil {
			return nil, invalid
		}
	}
	switch proxy.Scheme {
	case "http", "https", "socks5", "socks5h":
		return proxy, nil
	default:
		return nil, invalid
	}
}

// Codex's http-client/src/custom_ca.rs adds the first nonempty bundle,
// preferring CODEX_CA_CERTIFICATE. With no explicit SSL overrides, let
// crypto/x509 handle the executing host's certificate files and directories.
func (r CodexCatalogRequest) catalogRoots(env map[string]string) (*x509.CertPool, error) {
	file, _ := LookupEnvironment(env, "CODEX_CA_CERTIFICATE")
	sslFile, _ := LookupEnvironment(r.Environment, "SSL_CERT_FILE")
	sslDirs, _ := LookupEnvironment(r.Environment, "SSL_CERT_DIR")
	var roots *x509.CertPool
	var dirs string
	if sslFile != "" || sslDirs != "" {
		// An explicit SSL trust source must not retain a replaced ambient
		// bundle from Go's process-wide system pool.
		roots = x509.NewCertPool()
		if file == "" {
			file, _ = LookupEnvironment(env, "SSL_CERT_FILE")
		}
		dirs, _ = LookupEnvironment(env, "SSL_CERT_DIR")
	} else {
		if file == "" {
			return nil, nil
		}
		var err error
		roots, err = x509.SystemCertPool()
		if err != nil {
			return nil, &CodexCatalogUnavailableError{"cannot load system certificate authorities"}
		}
	}
	if file != "" && !appendCatalogRoots(roots, file) {
		return nil, &CodexCatalogUnavailableError{"cannot load model catalog CA certificate file"}
	}
	for _, dir := range filepath.SplitList(dirs) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return nil, &CodexCatalogUnavailableError{"cannot read SSL_CERT_DIR"}
		}
		found := false
		for _, entry := range entries {
			if appendCatalogRoots(roots, filepath.Join(dir, entry.Name())) {
				found = true
			}
		}
		if !found {
			return nil, &CodexCatalogUnavailableError{"no valid CA certificates in SSL_CERT_DIR"}
		}
	}
	return roots, nil
}

func appendCatalogRoots(roots *x509.CertPool, path string) bool {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	data, err := os.ReadFile(path)
	return err == nil && roots.AppendCertsFromPEM(data)
}
