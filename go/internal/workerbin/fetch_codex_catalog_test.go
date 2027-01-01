package workerbin

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

const fetchCatalogTestKey = "sk-helper-secret-9913"

func fetchCatalogRequestJSON(url string) string {
	return fmt.Sprintf(`{"url":%q,"api_key":%q}`, url, fetchCatalogTestKey)
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) {
	return 0, errors.New("disk full " + fetchCatalogTestKey)
}

func TestFetchCodexCatalogHelperWritesALargeBodyToStdoutUnchanged(t *testing.T) {
	body := []byte(`{"models":[` + strings.Repeat(`{"slug":"m"},`, 10000) + `{"slug":"last"}]}`)
	var authorization string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authorization = r.Header.Get("Authorization")
		_, _ = w.Write(body)
	}))
	defer server.Close()
	var stdout, stderr bytes.Buffer
	status := runFetchCodexCatalog(strings.NewReader(fetchCatalogRequestJSON(server.URL)), &stdout, &stderr)
	if status != 0 || !bytes.Equal(stdout.Bytes(), body) || stderr.Len() != 0 || len(body) < 64*1024 {
		t.Fatalf("status=%d stdout=%d bytes (want %d) stderr=%q", status, stdout.Len(), len(body), stderr.String())
	}
	if authorization != "Bearer "+fetchCatalogTestKey {
		t.Fatalf("authorization = %q", authorization)
	}
}

func TestFetchCodexCatalogHelperTreatsARedirectBodyAsTheCatalog(t *testing.T) {
	sinkHit := false
	sink := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { sinkHit = true }))
	defer sink.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", sink.URL)
		w.WriteHeader(http.StatusTemporaryRedirect)
		_, _ = w.Write([]byte(`{"data":[{"id":"gpt"}]}`))
	}))
	defer server.Close()
	var stdout, stderr bytes.Buffer
	status := runFetchCodexCatalog(strings.NewReader(fetchCatalogRequestJSON(server.URL)), &stdout, &stderr)
	if status != 0 || stdout.String() != `{"data":[{"id":"gpt"}]}` || sinkHit {
		t.Fatalf("status=%d stdout=%q sinkHit=%v", status, stdout.String(), sinkHit)
	}
}

func TestFetchCodexCatalogHelperReportsProviderErrorsAsUnavailableWithOnlyTheStatus(t *testing.T) {
	for status, want := range map[int]string{
		http.StatusUnauthorized:        "HTTP status 401 Unauthorized",
		http.StatusInternalServerError: "HTTP status 500 Internal Server Error",
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(status)
			_, _ = w.Write([]byte("provider echo " + fetchCatalogTestKey))
		}))
		var stdout, stderr bytes.Buffer
		got := runFetchCodexCatalog(strings.NewReader(fetchCatalogRequestJSON(server.URL+"/p?k="+fetchCatalogTestKey)), &stdout, &stderr)
		server.Close()
		if got != core.CodexCatalogUnavailableExitCode || stdout.String() != want || stderr.Len() != 0 {
			t.Fatalf("%d: status=%d stdout=%q stderr=%q, want 69 and %q", status, got, stdout.String(), stderr.String(), want)
		}
	}
}

func TestFetchCodexCatalogInvalidURL(t *testing.T) {
	for _, url := range []string{
		"http://a b/private", "ftp://provider.example/v1/models",
		"//provider.example/models", "http://:8080/models",
	} {
		var stdout, stderr bytes.Buffer
		status := runFetchCodexCatalog(strings.NewReader(fetchCatalogRequestJSON(url)), &stdout, &stderr)
		if status != 65 || stdout.Len() != 0 || stderr.Len() != 0 {
			t.Fatalf("%q: status=%d stdout=%q stderr=%q", url, status, stdout.String(), stderr.String())
		}
	}
}

func TestFetchCodexCatalogHelperMalformedRequestsFailOrdinarilyWithoutEchoingInput(t *testing.T) {
	for name, input := range map[string]string{
		"empty":         "",
		"not json":      "url=http://x key=" + fetchCatalogTestKey,
		"unknown field": `{"url":"http://127.0.0.1:1","api_key":"` + fetchCatalogTestKey + `","extra":1}`,
		"wrong type":    `{"url":7,"api_key":"` + fetchCatalogTestKey + `"}`,
	} {
		var stdout, stderr bytes.Buffer
		status := runFetchCodexCatalog(strings.NewReader(input), &stdout, &stderr)
		if status != 1 || stdout.Len() != 0 || stderr.Len() == 0 || strings.Contains(stderr.String(), fetchCatalogTestKey) {
			t.Fatalf("%s: status=%d stdout=%q stderr=%q", name, status, stdout.String(), stderr.String())
		}
	}
}

func TestFetchCodexCatalogHelperStdoutWriteFailuresAreNotProviderFailures(t *testing.T) {
	ok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("{}")) }))
	defer ok.Close()
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(503) }))
	defer bad.Close()
	for _, url := range []string{ok.URL, bad.URL} {
		var stderr bytes.Buffer
		status := runFetchCodexCatalog(strings.NewReader(fetchCatalogRequestJSON(url)), failingWriter{}, &stderr)
		if status != 1 || strings.Contains(stderr.String(), fetchCatalogTestKey) {
			t.Fatalf("status=%d stderr=%q, want an ordinary failure that does not quote the writer's error", status, stderr.String())
		}
	}
}

// The hidden command is registered on the real command line.
func TestWorkerFetchCodexCatalogIsAHiddenCommand(t *testing.T) {
	parsed, err := parseCli([]string{"hel", "worker", "fetch-codex-catalog"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := parsed.command.(commandWorker).command.(workerCommandFetchCodexCatalog); !ok {
		t.Fatalf("parsed %#v", parsed)
	}
}
