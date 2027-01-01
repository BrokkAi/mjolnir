// `worker fetch-codex-catalog` (#2751): the catalog request from the host this
// process runs on, so a session on a remote or container target fetches its
// provider's catalog over the session's own network.

package workerbin

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"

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
	if err := applyCatalogTrustEnvironment(request); err != nil {
		return reportFetchError(stderr, err)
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

// applyCatalogTrustEnvironment makes the session's SSL_CERT_FILE and
// SSL_CERT_DIR the ones this process's system certificate pool reads. Go reads
// them once, on first use, so this runs before anything builds a pool. Only
// this short-lived helper may do it. A name set empty, by the session or the
// inherited environment, is unset. Relative paths, inherited ones included,
// resolve against the session's checkout; an empty entry of
// SSL_CERT_DIR is dropped rather than read as the current directory.
func applyCatalogTrustEnvironment(request core.CodexCatalogRequest) error {
	target := core.ThisMachineOS()
	layered := core.LayerEnvironmentForTarget(os.Environ(), target, request.Environment)
	for _, name := range []string{"SSL_CERT_FILE", "SSL_CERT_DIR"} {
		value, set := core.LookupEnvironmentForTarget(layered, name, target)
		if !set {
			continue
		}
		if name == "SSL_CERT_FILE" {
			value = request.ResolvePath(value)
		} else {
			var entries []string
			for _, entry := range filepath.SplitList(value) {
				if entry != "" {
					entries = append(entries, request.ResolvePath(entry))
				}
			}
			var err error
			if value, err = core.JoinPathListForTarget(entries, target); err != nil {
				return errors.New("the model catalog " + name + " cannot be used")
			}
		}
		if value == "" {
			if err := os.Unsetenv(name); err != nil {
				return errors.New("the model catalog " + name + " cannot be cleared")
			}
		} else if err := os.Setenv(name, value); err != nil {
			return errors.New("the model catalog " + name + " cannot be set")
		}
	}
	return nil
}
