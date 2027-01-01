// The HTTP request that fetches a provider's Codex model catalog (#2751).
//
// One implementation serves both places that make the request: the daemon,
// for a session on the daemon's own host, and `worker fetch-codex-catalog`,
// which the daemon runs on a session's execution target so the request leaves
// from the network the session uses. The request, including the provider's key,
// travels to the helper on its standard input only.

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
// else. Any other failure is an ordinary nonzero status.
const CodexCatalogUnavailableExitCode = 69

// codexCatalogFetchTimeout bounds the whole exchange, body included.
const codexCatalogFetchTimeout = 8 * time.Second

// CodexCatalogRequest is one catalog fetch: the catalog's URL and the
// provider's API key, sent as a bearer token. It is the helper's standard
// input, as JSON.
type CodexCatalogRequest struct {
	URL    string `json:"url"`
	APIKey string `json:"api_key"`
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
// *CodexCatalogUnavailableError. A URL that cannot be parsed is an ordinary
// error.
func (r CodexCatalogRequest) Fetch() ([]byte, error) { return r.fetch(codexCatalogFetchTimeout) }

func (r CodexCatalogRequest) fetch(timeout time.Duration) ([]byte, error) {
	request, err := http.NewRequest(http.MethodGet, r.URL, nil)
	if err != nil || request.URL.Host == "" {
		// The parse error would quote the URL.
		return nil, errors.New("the model catalog URL is not valid")
	}
	request.Header.Set("Authorization", "Bearer "+r.APIKey)
	request.Header.Set("Accept", "application/json")
	client := &http.Client{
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
