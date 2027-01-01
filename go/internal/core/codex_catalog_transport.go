package core

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"

	"golang.org/x/net/http/httpproxy"
)

// Each fetch owns its connections, proxy choice and trust pool. The default
// transport caches ambient proxy settings across unrelated sessions.
func (r CodexCatalogRequest) transport(destination *url.URL) (*http.Transport, error) {
	env, err := r.NetworkEnvironment(ThisMachineOS())
	if err != nil {
		return nil, err
	}
	proxy, err := catalogProxy(destination, env)
	if err != nil {
		return nil, err
	}
	roots, err := catalogRoots(env)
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

// Codex's http-client/src/custom_ca.rs adds the bundle named by a nonempty
// CODEX_CA_CERTIFICATE to the trusted roots. The system pool already honors
// SSL_CERT_FILE and SSL_CERT_DIR from the executing process's environment
// (`worker fetch-codex-catalog` applies the session's values first), so both
// sources can apply.
func catalogRoots(env map[string]string) (*x509.CertPool, error) {
	file, _ := LookupEnvironment(env, "CODEX_CA_CERTIFICATE")
	if file == "" {
		return nil, nil
	}

	roots, err := x509.SystemCertPool()
	if err != nil {
		return nil, &CodexCatalogUnavailableError{"cannot load system certificate authorities"}
	}
	info, err := os.Stat(file)
	if err != nil || !info.Mode().IsRegular() {
		return nil, &CodexCatalogUnavailableError{"cannot load model catalog CA certificate file"}
	}
	data, err := os.ReadFile(file)
	if err != nil || !roots.AppendCertsFromPEM(data) {
		return nil, &CodexCatalogUnavailableError{"cannot load model catalog CA certificate file"}
	}
	return roots, nil
}

// NetworkEnvironment validates the effective trust settings before either
// discovery or the helper uses them. Empty directory entries would trust cwd.
func (r CodexCatalogRequest) NetworkEnvironment(target SshHostOs) (map[string]string, error) {
	env := LayerEnvironmentForTarget(os.Environ(), target, r.Environment)
	for _, name := range catalogCAVariables {
		value, ok := LookupEnvironmentForTarget(env, name, target)
		if !ok {
			continue
		}
		paths := []string{value}
		if name == "SSL_CERT_DIR" {
			paths = SplitPathListForTarget(value, target)
		}
		entries := paths[:0]
		for _, path := range paths {
			if path == "" {
				continue
			}
			if !IsAbsoluteForSSH(target, path) {
				return nil, &CodexCatalogRelativeCAPathError{Variable: name}
			}
			entries = append(entries, path)
		}
		if name == "SSL_CERT_DIR" {
			normalized, err := JoinPathListForTarget(entries, target)
			if err != nil {
				return nil, errors.New("the model catalog SSL_CERT_DIR cannot be used")
			}
			SetEnvironmentForTarget(env, name, normalized, target)
		}
	}
	return env, nil
}
