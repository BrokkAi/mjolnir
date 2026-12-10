// The API-key transcriber against a stand-in for OpenAI's API: the request is
// the documented multipart form with the key as a bearer token, and a refused
// key is reported without repeating it.

package anvilclient

import (
	"io"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

func openaiTestTranscriber(server *transcribeServer, key string) *OpenAITranscriber {
	return &OpenAITranscriber{
		http:   &http.Client{Transport: &http.Transport{DialContext: (&net.Dialer{Timeout: 10 * time.Second}).DialContext}},
		url:    server.URL + "/transcribe",
		apiKey: key,
	}
}

func TestOpenAITranscriberSendsTheDocumentedFormAndNeverRepeatsARefusedKey(t *testing.T) {
	const key = "sk-test-0123456789"
	// The mock answers only POST /transcribe, so an answer proves both.
	server := newTranscribeServer(t, http.StatusOK, "application/json", `{"text":"hello from the api"}`)
	response, err := openaiTestTranscriber(server, key).Transcribe(NewTranscribeRequest([]byte("RIFF-test-audio"), "audio.wav", "audio/wav"))
	if err != nil {
		t.Fatalf("transcription: %v", err)
	}
	if response.Text != "hello from the api" {
		t.Fatalf("text = %q", response.Text)
	}
	requests := server.receivedRequests()
	if len(requests) != 1 {
		t.Fatalf("requests = %d", len(requests))
	}
	wire := requests[0]
	if got := wire.header.Get("Authorization"); got != "Bearer "+key {
		t.Fatalf("Authorization = %q", got)
	}
	// The ChatGPT endpoint's identity headers do not belong on this API.
	for _, header := range []string{"Chatgpt-Account-Id", "Originator"} {
		if got := wire.header.Get(header); got != "" {
			t.Fatalf("%s = %q, want none", header, got)
		}
	}
	_, parameters, err := mime.ParseMediaType(wire.header.Get("Content-Type"))
	if err != nil {
		t.Fatal(err)
	}
	reader := multipart.NewReader(strings.NewReader(string(wire.body)), parameters["boundary"])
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
		// The API requires a model; the request named none.
		{"model", "", "", DefaultCodexTranscribeModel},
	}
	if len(parts) != len(want) {
		t.Fatalf("parts = %#v", parts)
	}
	for i := range want {
		if parts[i] != want[i] {
			t.Fatalf("part %d = %#v, want %#v", i, parts[i], want[i])
		}
	}
	t.Logf("sent POST /transcribe, Authorization: Bearer <key>, parts %q; answered %q", []string{parts[0].name, parts[1].name}, response.Text)

	refused := newTranscribeServer(t, http.StatusUnauthorized, "application/json",
		`{"error":{"message":"Incorrect API key provided.","type":"invalid_request_error","code":"invalid_api_key"}}`)
	_, err = openaiTestTranscriber(refused, key).Transcribe(NewTranscribeRequest([]byte("RIFF-test-audio"), "audio.wav", "audio/wav"))
	if err == nil {
		t.Fatal("a refused key transcribed")
	}
	message := err.Error()
	if !strings.Contains(message, "OpenAI API returned HTTP 401 Unauthorized") || !strings.Contains(message, "Incorrect API key provided") {
		t.Fatal(message)
	}
	if strings.Contains(message, key) {
		t.Fatalf("the error repeats the key: %s", message)
	}
	// A refusal is an answer: it is not sent again.
	if count := len(refused.receivedRequests()); count != 1 {
		t.Fatalf("a refused key was sent %d times", count)
	}
	t.Logf("a 401 reads: %s", message)
}
