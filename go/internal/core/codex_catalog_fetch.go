// The HTTP request that fetches a provider's Codex model catalog (#2751).
//
// `worker fetch-codex-catalog` makes the request on every session's execution
// target, a local bare session's host included, so it leaves from the network
// the session uses. The request, including the provider's key, travels to the
// helper on its standard input only. The daemon calls Fetch directly only for
// local discovery, and changes no process environment for it.

package core

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// CodexCatalogUnavailableExitCode is the status `worker fetch-codex-catalog`
// leaves with when the provider did not give a catalog (EX_UNAVAILABLE). Its
// standard output is then the CodexCatalogUnavailableError text and nothing
// else.
const CodexCatalogUnavailableExitCode = 69

// CodexCatalogInvalidURLExitCode reports ErrCodexCatalogInvalidURL without output (EX_DATAERR).
const CodexCatalogInvalidURLExitCode = 65

// CodexCatalogInvalidConfigExitCode reports relative CA paths (EX_CONFIG).
const CodexCatalogInvalidConfigExitCode = 78

// CodexCatalogRelativeCAPathError identifies the setting without exposing its value.
type CodexCatalogRelativeCAPathError struct{ Variable string }

func (e *CodexCatalogRelativeCAPathError) Error() string {
	return fmt.Sprintf("%s must be an absolute path for model catalog requests", e.Variable)
}

var catalogCAVariables = []string{"SSL_CERT_FILE", "SSL_CERT_DIR", "CODEX_CA_CERTIFICATE"}

// ParseCodexCatalogConfigError accepts only diagnostics the helper can emit
// for exit 78. Unexpected output may contain secrets.
func ParseCodexCatalogConfigError(message string) *CodexCatalogRelativeCAPathError {
	for _, name := range catalogCAVariables {
		invalid := &CodexCatalogRelativeCAPathError{Variable: name}
		if message == invalid.Error() {
			return invalid
		}
	}
	return nil
}

// ErrCodexCatalogInvalidURL omits the URL, which may contain credentials.
var ErrCodexCatalogInvalidURL = errors.New("the model catalog URL is not valid")

// codexCatalogFetchTimeout bounds the whole exchange, body included.
const codexCatalogFetchTimeout = 8 * time.Second

// CodexCatalogRequest is private helper stdin. Environment holds only the
// session's explicit network settings. The executing host supplies the rest.
type CodexCatalogRequest struct {
	URL         string            `json:"url"`
	APIKey      string            `json:"api_key"`
	Environment map[string]string `json:"environment,omitempty"`
}

// CodexCatalogEnvironment keeps unrelated launch secrets out of the helper.
// Preserve explicit clears and use a single spelling for Windows cache keys.
func CodexCatalogEnvironment(environment map[string]string, target SshHostOs) map[string]string {
	var settings map[string]string
	proxies := []string{
		"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy",
		"ALL_PROXY", "all_proxy", "NO_PROXY", "no_proxy",
	}
	for _, name := range append(proxies, catalogCAVariables...) {
		if target.IsWindows() && name != strings.ToUpper(name) {
			continue
		}
		if value, ok := LookupEnvironmentForTarget(environment, name, target); ok {
			if settings == nil {
				settings = make(map[string]string)
			}
			settings[name] = value
		}
	}
	return settings
}

// CodexCatalogUnavailableError says the provider did not give a catalog: the
// request got no answer, the body could not be read, or the provider answered
// with a client or server error status. Reason is safe to show and to log.
// It holds no URL, key, header or response body; the caller adds the URL
// context it already knows.
type CodexCatalogUnavailableError struct{ Reason string }

func (e *CodexCatalogUnavailableError) Error() string { return e.Reason }

// Fetch GETs the catalog. It sends the key as a bearer token, asks for JSON
// and follows no redirect: a 3xx answer and its body are returned like a 200.
// A 4xx or 5xx status and a network or read failure are a
// *CodexCatalogUnavailableError. The URL must name an HTTP or HTTPS host.
func (r CodexCatalogRequest) Fetch() ([]byte, error) { return r.fetch(codexCatalogFetchTimeout) }

func (r CodexCatalogRequest) fetch(timeout time.Duration) ([]byte, error) {
	request, err := http.NewRequest(http.MethodGet, r.URL, nil)
	if err != nil || (request.URL.Scheme != "http" && request.URL.Scheme != "https") || request.URL.Hostname() == "" {
		// The parse error would quote the URL.
		return nil, ErrCodexCatalogInvalidURL
	}
	request.Header.Set("Authorization", "Bearer "+r.APIKey)
	request.Header.Set("Accept", "application/json")
	transport, err := r.transport(request.URL)
	if err != nil {
		return nil, err
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{
		Transport:     transport,
		Timeout:       timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	response, err := client.Do(request)
	if err != nil {
		return nil, &CodexCatalogUnavailableError{HTTPSendReason(err)}
	}
	defer response.Body.Close()
	if response.StatusCode >= 400 && response.StatusCode < 600 {
		return nil, &CodexCatalogUnavailableError{
			strings.TrimSpace(fmt.Sprintf("HTTP status %d %s", response.StatusCode, http.StatusText(response.StatusCode))),
		}
	}
	body, err := io.ReadAll(response.Body)
	if err != nil {
		return nil, &CodexCatalogUnavailableError{"read the response: " + HTTPSendReason(err)}
	}
	return body, nil
}
