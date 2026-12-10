// Port of the transcription tests in brokk-anvil-client 0.28.6
// src/codex_client.rs (transcribe.rs has none of its own). An httptest server
// stands in for the ChatGPT backend.

package anvilclient

import (
	"context"
	"io"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// recordedRequest is what wiremock's `received_requests` keeps of a request.
type recordedRequest struct {
	header http.Header
	body   []byte
}

// transcribeServer is a mock of the transcription endpoint: a POST to
// `/transcribe` answers with status, contentType and body; any other request
// is answered 404 as wiremock answers an unmatched one. Every request is
// recorded.
type transcribeServer struct {
	*httptest.Server
	mu       sync.Mutex
	requests []recordedRequest
}

func newTranscribeServer(t *testing.T, status int, contentType, body string) *transcribeServer {
	t.Helper()
	server := &transcribeServer{}
	server.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		payload, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("reading request body: %v", err)
		}
		server.mu.Lock()
		server.requests = append(server.requests, recordedRequest{header: r.Header.Clone(), body: payload})
		server.mu.Unlock()
		if r.Method != http.MethodPost || r.URL.Path != "/transcribe" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if contentType != "" {
			w.Header().Set("Content-Type", contentType)
		}
		w.WriteHeader(status)
		// A failed write reaches the client as a short body.
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(server.Close)
	return server
}

func (s *transcribeServer) receivedRequests() []recordedRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]recordedRequest(nil), s.requests...)
}

func writeTestAuth(t *testing.T, path, authMode string) {
	t.Helper()
	err := writeAuthDotJSONAt(path, &AuthDotJSON{
		AuthMode: &authMode,
		Tokens: &TokenData{
			IDToken:      "test-id-token",
			AccessToken:  "test-access-token",
			RefreshToken: "test-refresh-token",
			AccountID:    "test-account",
		},
	})
	if err != nil {
		t.Fatalf("write test auth.json: %v", err)
	}
}

// transcribeTestClient is `CodexClient::with_responses_and_transcribe_urls`
// pointed at the mock, bound to authPath: the rest of the request path is the
// production one.
func transcribeTestClient(server *transcribeServer, authPath string) *CodexClient {
	return &CodexClient{
		http: &http.Client{
			Transport: &http.Transport{DialContext: (&net.Dialer{Timeout: 10 * time.Second}).DialContext},
			Timeout:   600 * time.Second,
		},
		authPath:              authPath,
		responsesURL:          server.URL + "/responses",
		transcribeURL:         server.URL + "/transcribe",
		promptCacheIdentities: newResponsesChainCache[codexPromptCacheIdentity](responsesChainCacheCap),
	}
}

func stringPointer(value string) *string { return &value }

func TestTranscribePostsMultipartWithChatgptIdentity(t *testing.T) {
	server := newTranscribeServer(t, http.StatusOK, "application/json", `{"text":"hello"}`)
	authPath := filepath.Join(t.TempDir(), "auth.json")
	writeTestAuth(t, authPath, "chatgpt")
	client := transcribeTestClient(server, authPath)

	request := NewTranscribeRequest([]byte("RIFF-test-audio"), "audio.wav", "audio/wav")
	request.Language = stringPointer("en")
	request.Prompt = stringPointer("meeting notes")
	response, err := client.Transcribe(request)
	if err != nil {
		t.Fatalf("transcription: %v", err)
	}
	if response.Text != "hello" {
		t.Fatalf("text = %q", response.Text)
	}

	requests := server.receivedRequests()
	if len(requests) != 1 {
		t.Fatalf("requests = %d", len(requests))
	}
	wire := requests[0]
	for header, want := range map[string]string{
		"Authorization":      "Bearer test-access-token",
		"Chatgpt-Account-Id": "test-account",
		"Originator":         codexOriginator,
	} {
		if got := wire.header.Get(header); got != want {
			t.Fatalf("%s = %q, want %q", header, got, want)
		}
	}
	contentType := wire.header.Get("Content-Type")
	if !strings.HasPrefix(contentType, "multipart/form-data;") {
		t.Fatalf("multipart content type missing: %q", contentType)
	}
	body := string(wire.body)
	for _, want := range []string{
		`name="file"`,
		`filename="audio.wav"`,
		"Content-Type: audio/wav",
		"RIFF-test-audio",
		`name="language"`,
		"en",
		`name="prompt"`,
		"meeting notes",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("body lacks %q: %q", want, body)
		}
	}
	if strings.Contains(body, `name="model"`) {
		t.Fatalf("model part present without an override: %q", body)
	}
	// The form must also read back part by part, which the substring checks
	// above do not show.
	_, parameters, err := mime.ParseMediaType(contentType)
	if err != nil {
		t.Fatal(err)
	}
	reader := multipart.NewReader(strings.NewReader(body), parameters["boundary"])
	type part struct{ name, fileName, contentType, value string }
	var parts []part
	for {
		next, err := reader.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		value, err := io.ReadAll(next)
		if err != nil {
			t.Fatal(err)
		}
		parts = append(parts, part{next.FormName(), next.FileName(), next.Header.Get("Content-Type"), string(value)})
	}
	want := []part{
		{"file", "audio.wav", "audio/wav", "RIFF-test-audio"},
		{"language", "", "", "en"},
		{"prompt", "", "", "meeting notes"},
	}
	if len(parts) != len(want) {
		t.Fatalf("parts = %#v", parts)
	}
	for i := range want {
		if parts[i] != want[i] {
			t.Fatalf("part %d = %#v, want %#v", i, parts[i], want[i])
		}
	}

	pinned := NewTranscribeRequest([]byte("M4A-test-audio"), "audio.m4a", "audio/mp4")
	pinned.Model = stringPointer(DefaultCodexTranscribeModel)
	if _, err := client.Transcribe(pinned); err != nil {
		t.Fatalf("pinned transcription: %v", err)
	}
	requests = server.receivedRequests()
	if len(requests) != 2 {
		t.Fatalf("requests = %d", len(requests))
	}
	body = string(requests[1].body)
	if !strings.Contains(body, `name="model"`) || !strings.Contains(body, DefaultCodexTranscribeModel) {
		t.Fatalf("pinned body lacks the model: %q", body)
	}
}

func TestTranscribeSurfacesHTTPErrors(t *testing.T) {
	server := newTranscribeServer(t, http.StatusInternalServerError, "application/json", "upstream transcription failure")
	authPath := filepath.Join(t.TempDir(), "auth.json")
	writeTestAuth(t, authPath, "chatgpt")
	client := transcribeTestClient(server, authPath)

	_, err := client.Transcribe(NewTranscribeRequest([]byte("audio"), "audio.wav", "audio/wav"))
	if err == nil {
		t.Fatal("500 should fail")
	}
	message := err.Error()
	if !strings.Contains(message, "HTTP 500") {
		t.Fatal(message)
	}
	if !strings.Contains(message, "upstream transcription failure") {
		t.Fatal(message)
	}
}

func TestTranscribeRejectsApikeyModeAuth(t *testing.T) {
	server := newTranscribeServer(t, http.StatusOK, "", `{"text":"unexpected"}`)
	authPath := filepath.Join(t.TempDir(), "auth.json")
	writeTestAuth(t, authPath, "apikey")
	client := transcribeTestClient(server, authPath)

	_, err := client.Transcribe(NewTranscribeRequest([]byte("audio"), "audio.wav", "audio/wav"))
	if err == nil {
		t.Fatal("apikey auth should be rejected")
	}
	if message := err.Error(); !strings.Contains(message, `need "chatgpt"`) {
		t.Fatal(message)
	}
	if requests := server.receivedRequests(); len(requests) != 0 {
		t.Fatalf("apikey mode must not hit the transcription endpoint: %d requests", len(requests))
	}
}

// The Rust request carries a CancellationToken and a whole-request deadline
// and `transcribe` selects on both, preferring cancellation. The Go port maps
// the context errors of the HTTP exchange back to those two answers; the
// server never replies, so only the cancellation and the deadline can end the
// request.
func TestTranscribeReportsCancellationAndTimeoutOfAHungRequest(t *testing.T) {
	release := make(chan struct{})
	hung := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(hung.Close)
	t.Cleanup(func() { close(release) })
	authPath := filepath.Join(t.TempDir(), "auth.json")
	writeTestAuth(t, authPath, "chatgpt")
	client := transcribeTestClient(&transcribeServer{Server: hung}, authPath)

	cancel, stop := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, stop)
	request := NewTranscribeRequest([]byte("audio"), "audio.wav", "audio/wav")
	request.Cancel = cancel
	if _, err := client.Transcribe(request); err == nil || err.Error() != "transcription request was cancelled" {
		t.Fatalf("cancelled request: %v", err)
	}

	request = NewTranscribeRequest([]byte("audio"), "audio.wav", "audio/wav")
	request.Timeout = 300 * time.Millisecond
	if _, err := client.Transcribe(request); err == nil || err.Error() != "transcription request timed out after 300ms" {
		t.Fatalf("timed out request: %v", err)
	}

	request = NewTranscribeRequest([]byte("audio"), "audio.wav", "audio/wav")
	request.Cancel = cancel
	if _, err := client.Transcribe(request); err == nil || err.Error() != "transcription request was cancelled" {
		t.Fatalf("request with a token cancelled before the call: %v", err)
	}
}
