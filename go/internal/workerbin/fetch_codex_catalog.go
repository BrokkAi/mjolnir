// `worker fetch-codex-catalog` (#2751): the catalog request from the host this
// process runs on, so a session on a remote or container target fetches its
// provider's catalog over the session's own network.

package workerbin

import (
	"encoding/json"
	"errors"
	"io"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// runFetchCodexCatalog reads a core.CodexCatalogRequest from stdin and writes
// the provider's answer body, unchanged, to stdout. Started before any runtime
// or root ownership, like the other short-lived helpers.
//
// Provider outages return core.CodexCatalogUnavailableExitCode with only
// the safe reason on stdout. Invalid URLs return core.CodexCatalogInvalidURLExitCode
// silently. Other failures return 1 with a safe diagnostic on stderr.
func runFetchCodexCatalog(stdin io.Reader, stdout, stderr io.Writer) int {
	var request core.CodexCatalogRequest
	decoder := json.NewDecoder(stdin)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		// The decoder's text can quote the input.
		return reportFetchError(stderr, errors.New("the model catalog request is not the expected JSON"))
	}
	body, err := request.Fetch()
	if errors.Is(err, core.ErrCodexCatalogInvalidURL) {
		return core.CodexCatalogInvalidURLExitCode
	}
	var unavailable *core.CodexCatalogUnavailableError
	if errors.As(err, &unavailable) {
		if _, err := io.WriteString(stdout, unavailable.Reason); err != nil {
			return reportFetchError(stderr, errors.New("write to standard output"))
		}
		return core.CodexCatalogUnavailableExitCode
	}
	if err != nil {
		return reportFetchError(stderr, err)
	}
	if _, err := stdout.Write(body); err != nil {
		return reportFetchError(stderr, errors.New("write to standard output"))
	}
	return 0
}

func reportFetchError(stderr io.Writer, err error) int {
	_, _ = io.WriteString(stderr, core.MainErrorReport(err))
	return 1
}
