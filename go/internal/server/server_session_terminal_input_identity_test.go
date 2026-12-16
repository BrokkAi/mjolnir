// A session terminal's input identity crosses the HTTP boundary with the
// bytes. The daemon passes the viewer attachment and sequence to the worker
// (which deduplicates retries), accepts legacy callers without them, and
// refuses a malformed identity before it reaches the worker.

package server

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/client"
)

type recordedTerminalInput struct {
	sessionID  string
	terminalID string
	input      client.TerminalInput
	identity   SessionTerminalInputIdentity
}

type terminalIdentityBackend struct {
	*profileBackend
	mu       sync.Mutex
	stream   *scriptedStream
	inputs   []recordedTerminalInput
	failNext error
}

func (b *terminalIdentityBackend) ViewerAttachSessionTerminal(context.Context, string, SessionTerminalAttach, context.Context) (string, TerminalStream, error) {
	return "shell-1", b.stream, nil
}

func (b *terminalIdentityBackend) ViewerSessionTerminalInput(_ context.Context, sessionID, terminalID string, input client.TerminalInput, identity SessionTerminalInputIdentity) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.inputs = append(b.inputs, recordedTerminalInput{sessionID, terminalID, input, identity})
	if b.failNext != nil {
		err := b.failNext
		b.failNext = nil
		return err
	}
	return nil
}

func (b *terminalIdentityBackend) ViewerEndSessionTerminal(context.Context, string, string) error {
	return nil
}

func (b *terminalIdentityBackend) recorded() []recordedTerminalInput {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]recordedTerminalInput(nil), b.inputs...)
}

func TestSessionTerminalInputCarriesViewerIdentityThroughTheDaemon(t *testing.T) {
	backend := &terminalIdentityBackend{profileBackend: &profileBackend{}, stream: newScriptedStream()}
	options := apiOptionsWithClientState(t, &FakeBackend{dashboardBackend: backend}, nil, absentPreferencesPath(t), nil)
	options.options.SetLoopbackToken("terminal-token")
	app := serve(options.options)
	cookie := loginCookie(t, app)
	httpServer := httptest.NewServer(app)
	defer httpServer.Close()

	attachRequest, err := http.NewRequest(http.MethodPost,
		httpServer.URL+"/api/v1/viewer/sessions/session-1/terminal", strings.NewReader(`{"cols":80,"rows":24}`))
	if err != nil {
		t.Fatal(err)
	}
	attachRequest.Header.Set("Cookie", cookie)
	attachRequest.Header.Set("Content-Type", "application/json")
	attach, err := http.DefaultClient.Do(attachRequest)
	if err != nil {
		t.Fatal(err)
	}
	defer attach.Body.Close()
	if attach.StatusCode != http.StatusOK || attach.Header.Get(client.LoginTerminalIDHeader) != "shell-1" {
		t.Fatalf("attach = %d %v", attach.StatusCode, attach.Header)
	}

	input := func(body string, headers map[string]string) (int, string) {
		t.Helper()
		request, err := http.NewRequest(http.MethodPost,
			httpServer.URL+"/api/v1/viewer/sessions/session-1/terminal/shell-1/input", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Cookie", cookie)
		request.Header.Set("Content-Type", "application/json")
		for name, value := range headers {
			request.Header.Set(name, value)
		}
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		answer, _ := io.ReadAll(response.Body)
		return response.StatusCode, string(answer)
	}

	identity := map[string]string{
		client.SessionTerminalAttachmentHeader:    "viewer-a",
		client.SessionTerminalInputSequenceHeader: "1",
	}
	if status, answer := input(`{"Bytes":[120]}`, identity); status != http.StatusNoContent {
		t.Fatalf("identified input = %d %s", status, answer)
	}
	// The same headers arrive again on a transport retry; the daemon passes
	// them unchanged so the worker can answer without writing twice.
	if status, answer := input(`{"Bytes":[120]}`, identity); status != http.StatusNoContent {
		t.Fatalf("retried input = %d %s", status, answer)
	}
	if status, answer := input(`{"Bytes":[121]}`, map[string]string{
		client.SessionTerminalAttachmentHeader:    "viewer-a",
		client.SessionTerminalInputSequenceHeader: "2",
	}); status != http.StatusNoContent {
		t.Fatalf("next input = %d %s", status, answer)
	}
	// A legacy caller without identity stays accepted.
	if status, answer := input(`{"Bytes":[122]}`, nil); status != http.StatusNoContent {
		t.Fatalf("legacy input = %d %s", status, answer)
	}
	// A resize is idempotent and needs no identity.
	if status, answer := input(`{"Resize":{"cols":100,"rows":30}}`, nil); status != http.StatusNoContent {
		t.Fatalf("resize = %d %s", status, answer)
	}
	// An explicit refusal before the write is not deduplicated by the daemon;
	// the retry reaches the backend with the same identity.
	backend.mu.Lock()
	backend.failNext = NewApiFailure(http.StatusServiceUnavailable, "worker busy")
	backend.mu.Unlock()
	if status, _ := input(`{"Bytes":[119]}`, map[string]string{
		client.SessionTerminalAttachmentHeader:    "viewer-a",
		client.SessionTerminalInputSequenceHeader: "3",
	}); status != http.StatusServiceUnavailable {
		t.Fatalf("refused input = %d, want 503", status)
	}
	if status, answer := input(`{"Bytes":[119]}`, map[string]string{
		client.SessionTerminalAttachmentHeader:    "viewer-a",
		client.SessionTerminalInputSequenceHeader: "3",
	}); status != http.StatusNoContent {
		t.Fatalf("refused input retry = %d %s", status, answer)
	}

	// A malformed pair is refused before the backend runs.
	before := len(backend.recorded())
	for _, malformed := range []map[string]string{
		{client.SessionTerminalAttachmentHeader: "viewer-a"},
		{client.SessionTerminalInputSequenceHeader: "4"},
		{client.SessionTerminalAttachmentHeader: "bad token", client.SessionTerminalInputSequenceHeader: "4"},
		{client.SessionTerminalAttachmentHeader: "viewer-a", client.SessionTerminalInputSequenceHeader: "0"},
		{client.SessionTerminalAttachmentHeader: "viewer-a", client.SessionTerminalInputSequenceHeader: "x"},
	} {
		if status, _ := input(`{"Bytes":[120]}`, malformed); status != http.StatusBadRequest {
			t.Fatalf("malformed identity %v = %d, want 400", malformed, status)
		}
	}
	if got := len(backend.recorded()); got != before {
		t.Fatalf("a malformed identity reached the backend: %d new calls", got-before)
	}

	got := backend.recorded()
	if len(got) != 7 {
		t.Fatalf("backend calls = %v", got)
	}
	if got[0].identity != (SessionTerminalInputIdentity{Attachment: "viewer-a", Sequence: 1}) ||
		got[1].identity != got[0].identity {
		t.Fatalf("retry identities = %#v, %#v", got[0].identity, got[1].identity)
	}
	if got[2].identity != (SessionTerminalInputIdentity{Attachment: "viewer-a", Sequence: 2}) {
		t.Fatalf("second identity = %#v", got[2].identity)
	}
	if got[3].identity != (SessionTerminalInputIdentity{}) || got[4].identity != (SessionTerminalInputIdentity{}) {
		t.Fatalf("legacy/resize identities = %#v, %#v", got[3].identity, got[4].identity)
	}
	if got[5].identity != (SessionTerminalInputIdentity{Attachment: "viewer-a", Sequence: 3}) ||
		got[6].identity != got[5].identity {
		t.Fatalf("refused and retried identities = %#v, %#v", got[5].identity, got[6].identity)
	}
	if typed, ok := got[0].input.(client.TerminalInputBytes); !ok || string(typed.Bytes) != "x" {
		t.Fatalf("first input = %#v", got[0].input)
	}
}
