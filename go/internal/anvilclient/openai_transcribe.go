// Transcription through OpenAI's public API with an API key.
//
// This is not part of brokk-anvil-client: it is what a Codex profile that
// authenticates with an OpenAI API key, and so has no ChatGPT subscription
// login for CodexClient.Transcribe, can transcribe with. The request is the
// documented `POST /v1/audio/transcriptions`: the same multipart form the
// ChatGPT endpoint takes, with a required `model` part and the key as a
// bearer token.
// https://platform.openai.com/docs/api-reference/audio/createTranscription

package anvilclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const openaiTranscribeURL = "https://api.openai.com/v1/audio/transcriptions"

// OpenAITranscriber transcribes with one OpenAI API key. The key is sent to
// the transcription endpoint only and appears in no error or log.
type OpenAITranscriber struct {
	http *http.Client
	// url is always openaiTranscribeURL in production; tests point it at a
	// local server.
	url    string
	apiKey string
}

// NewOpenAITranscriber builds a transcriber for apiKey.
func NewOpenAITranscriber(apiKey string) *OpenAITranscriber {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = (&net.Dialer{Timeout: 10 * time.Second}).DialContext
	return &OpenAITranscriber{
		http:   &http.Client{Transport: transport},
		url:    openaiTranscribeURL,
		apiKey: apiKey,
	}
}

// openaiHTTPError is the API's answer when it is not a transcription.
type openaiHTTPError struct {
	status int
	body   string
}

func (e *openaiHTTPError) Error() string {
	return fmt.Sprintf("OpenAI API returned HTTP %s: %s", httpStatusText(e.status), e.body)
}

// Transcribe sends request to the API. A request that names no model uses
// DefaultCodexTranscribeModel, which the API requires where the ChatGPT
// endpoint has a default. Cancellation and the whole-request deadline answer
// as CodexClient.Transcribe's do.
func (t *OpenAITranscriber) Transcribe(request TranscribeRequest) (TranscribeResponse, error) {
	cancel := request.cancelContext()
	if cancel.Err() != nil {
		return TranscribeResponse{}, errors.New("transcription request was cancelled")
	}
	if request.Model == nil {
		model := DefaultCodexTranscribeModel
		request.Model = &model
	}
	ctx, stop := context.WithTimeoutCause(cancel, request.Timeout, errTranscribeTimedOut)
	defer stop()
	response, err := t.send(ctx, &request)
	if err == nil {
		return response, nil
	}
	if cancel.Err() != nil {
		return TranscribeResponse{}, errors.New("transcription request was cancelled")
	}
	if errors.Is(context.Cause(ctx), errTranscribeTimedOut) {
		return TranscribeResponse{}, fmt.Errorf("transcription request timed out after %s", DurationDebug(request.Timeout))
	}
	return TranscribeResponse{}, err
}

func (t *OpenAITranscriber) send(ctx context.Context, request *TranscribeRequest) (TranscribeResponse, error) {
	partMime, err := parseMime(request.MimeType)
	if err != nil {
		return TranscribeResponse{}, withContext(err, "invalid audio MIME type "+strconv.Quote(request.MimeType))
	}
	response, err := sendWithRetries(ctx, "posting transcription request", t.http, func(attemptCtx context.Context) (*http.Request, error) {
		form, contentType := transcribeMultipartForm(request, partMime)
		outgoing, err := http.NewRequestWithContext(attemptCtx, http.MethodPost, t.url, bytes.NewReader(form))
		if err != nil {
			return nil, err
		}
		outgoing.Header.Set("Content-Type", contentType)
		outgoing.Header.Set("Accept", "application/json")
		outgoing.Header.Set("Authorization", "Bearer "+t.apiKey)
		return outgoing, nil
	}, request.Timeout)
	if err != nil {
		return TranscribeResponse{}, err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		return TranscribeResponse{}, withContext(err, "reading transcription response body")
	}
	if response.StatusCode < 200 || response.StatusCode > 299 {
		return TranscribeResponse{}, &openaiHTTPError{status: response.StatusCode, body: bodyExcerpt(body, 512)}
	}
	var parsed TranscribeResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return TranscribeResponse{}, withContext(err, fmt.Sprintf("parsing OpenAI transcription response (body: %s)", bodyExcerpt(body, 512)))
	}
	if strings.TrimSpace(parsed.Text) == "" {
		return TranscribeResponse{}, fmt.Errorf("OpenAI transcription response contained empty text (body: %s)", bodyExcerpt(body, 512))
	}
	return parsed, nil
}
