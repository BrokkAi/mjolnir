// Port of brokk-anvil-client 0.28.6 src/transcribe.rs.

// Request and response types for ChatGPT-subscription audio transcription.
//
// CodexClient.Transcribe (codex_client.go) sends these requests to ChatGPT's
// subscription-backed transcription endpoint.

package anvilclient

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"math/rand/v2"
	"mime/multipart"
	"net/textproto"
	"strconv"
	"strings"
	"time"
)

// DefaultCodexTranscribeModel is the model name reported by Codex for
// subscription-backed transcription.
const DefaultCodexTranscribeModel = "gpt-4o-mini-transcribe"

// TranscribeRequest is a transcription request sent through a CodexClient.
type TranscribeRequest struct {
	// Audio is the complete audio file contents. The backend inspects the
	// container bytes.
	Audio []byte
	// FileName is the filename supplied in the multipart `file` part (for
	// example, `audio.wav`).
	FileName string
	// MimeType is the MIME type supplied in the multipart `file` part (for
	// example, `audio/wav`).
	MimeType string
	// Model is an optional model override. nil intentionally omits the
	// multipart part, matching the request emitted by Codex Desktop.
	Model *string
	// Language is an optional ISO-639-1 language hint.
	Language *string
	// Prompt is an optional transcription prompt.
	Prompt *string
	// Temperature is an optional sampling temperature.
	Temperature *float32
	// Cancel cancels the request, including while waiting for its response
	// body. nil means never cancelled.
	Cancel context.Context
	// Timeout is the whole-request deadline, including retries and
	// response-body reading.
	Timeout time.Duration
}

// NewTranscribeRequest constructs a request with no optional form parts, no
// cancellation, and a two-minute whole-request timeout.
func NewTranscribeRequest(audio []byte, fileName, mimeType string) TranscribeRequest {
	return TranscribeRequest{
		Audio:    audio,
		FileName: fileName,
		MimeType: mimeType,
		Cancel:   context.Background(),
		Timeout:  120 * time.Second,
	}
}

func (r *TranscribeRequest) cancelContext() context.Context {
	if r.Cancel == nil {
		return context.Background()
	}
	return r.Cancel
}

// TranscribeResponse is the successful response from ChatGPT's
// transcription endpoint.
type TranscribeResponse struct {
	Text string `json:"text"`
}

// UnmarshalJSON requires `text`, as serde does.
func (r *TranscribeResponse) UnmarshalJSON(data []byte) error {
	var fields struct {
		Text *string `json:"text"`
	}
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	if fields.Text == nil {
		return fmt.Errorf("missing field `text`")
	}
	r.Text = *fields.Text
	return nil
}

// MarshalJSON writes the response as serde_json does.
func (r TranscribeResponse) MarshalJSON() ([]byte, error) {
	return marshalSerdeJSON(struct {
		Text string `json:"text"`
	}{r.Text})
}

// transcribeMultipartForm is the request body reqwest's multipart Form builds
// for a transcription: the `file` part, then `model`, `language`, `prompt`
// and `temperature` for each one set, with its Content-Type header. Parts
// are written as reqwest writes them: Content-Disposition first, the file
// part's MIME type after it, text parts with no Content-Type of their own.
func transcribeMultipartForm(request *TranscribeRequest, partMime string) ([]byte, string) {
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	// reqwest's boundary: four random 64-bit words in hex, dash-separated.
	if err := writer.SetBoundary(fmt.Sprintf("%016x-%016x-%016x-%016x",
		rand.Uint64(), rand.Uint64(), rand.Uint64(), rand.Uint64())); err != nil {
		panic(fmt.Sprintf("multipart boundary: %v", err))
	}
	// A multipart.Writer over a bytes.Buffer cannot fail to write.
	must := func(err error) {
		if err != nil {
			panic(fmt.Sprintf("multipart form: %v", err))
		}
	}
	file, err := writer.CreatePart(textproto.MIMEHeader{
		"Content-Disposition": {`form-data; name="file"; filename="` + escapeMultipartFileName(request.FileName) + `"`},
		"Content-Type":        {partMime},
	})
	must(err)
	_, err = file.Write(request.Audio)
	must(err)
	text := func(name, value string) {
		part, err := writer.CreatePart(textproto.MIMEHeader{
			"Content-Disposition": {`form-data; name="` + name + `"`},
		})
		must(err)
		_, err = part.Write([]byte(value))
		must(err)
	}
	if request.Model != nil {
		text("model", *request.Model)
	}
	if request.Language != nil {
		text("language", *request.Language)
	}
	if request.Prompt != nil {
		text("prompt", *request.Prompt)
	}
	if request.Temperature != nil {
		text("temperature", rustF32Display(*request.Temperature))
	}
	must(writer.Close())
	return body.Bytes(), writer.FormDataContentType()
}

// escapeMultipartFileName is how reqwest writes a filename inside the quotes
// of the Content-Disposition header: backslash and quote escaped, and a CR
// or LF kept behind a backslash.
func escapeMultipartFileName(name string) string {
	return strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\r", "\\\r", "\n", "\\\n").Replace(name)
}

// rustF32Display is Rust's `to_string` of an f32: the shortest digits that
// read back as the same value, never in exponent form.
func rustF32Display(value float32) string {
	switch {
	case math.IsNaN(float64(value)):
		return "NaN"
	case math.IsInf(float64(value), 1):
		return "inf"
	case math.IsInf(float64(value), -1):
		return "-inf"
	}
	return strconv.FormatFloat(float64(value), 'f', -1, 32)
}

// parseMime is `text.parse::<mime::Mime>()` (mime 0.3.17), which reqwest's
// `Part::mime_str` uses: it returns the text the parsed type prints as, which
// is the lowercased input, or the parse error. The crate's source was not
// available offline, so the parameter grammar and the error wording follow
// it as far as known.
func parseMime(text string) (string, error) {
	if len(text) > math.MaxUint16 {
		return "", mimeBuilderError("the string is too long")
	}
	if text == "*/*" {
		return text, nil
	}
	invalid := func(position int) error {
		return mimeBuilderError(fmt.Sprintf("an invalid token was encountered, %s at position %d", mimeByteDebug(text[position]), position))
	}
	position := skipMime(text, 0, isMimeToken)
	if position == len(text) {
		return "", mimeBuilderError("a slash (/) was missing between the type and subtype")
	}
	if text[position] != '/' || position == 0 {
		return "", invalid(position)
	}
	position++
	subtypeStart := position
	position = skipMime(text, position, isMimeToken)
	if position < len(text) {
		if text[position] != ';' || position == subtypeStart {
			return "", invalid(position)
		}
		if err := parseMimeParameters(text, position+1); err != nil {
			return "", err
		}
	}
	return asciiLower(text), nil
}

// parseMimeParameters checks the `name=value` parameters from start: each a
// name and a value of restricted-name characters or a quoted string, after
// spaces, ended by `;` or the end of the text.
func parseMimeParameters(text string, start int) error {
	invalid := func(position int) error {
		return mimeBuilderError(fmt.Sprintf("an invalid token was encountered, %s at position %d", mimeByteDebug(text[position]), position))
	}
	position := start
	for position < len(text) {
		if text[position] == ' ' {
			position++
			continue
		}
		nameStart := position
		position = skipMime(text, position, isMimeNameChar)
		if position == len(text) {
			return mimeBuilderError("a equals sign (=) was missing between a parameter and its value")
		}
		if text[position] != '=' || position == nameStart {
			return invalid(position)
		}
		position++
		if position < len(text) && text[position] == '"' {
			position++
			for closed := false; !closed; {
				if position >= len(text) {
					return mimeBuilderError(`a quote (") was missing from a parameter value`)
				}
				switch text[position] {
				case '\\':
					position++
				case '"':
					closed = true
				}
				position++
			}
		} else {
			position = skipMime(text, position, isMimeNameChar)
		}
		if position < len(text) {
			if text[position] != ';' {
				return invalid(position)
			}
			position++
		}
	}
	return nil
}

// skipMime is the position of the first byte of text from position on that
// accept refuses, or len(text).
func skipMime(text string, position int, accept func(byte) bool) int {
	for position < len(text) && accept(text[position]) {
		position++
	}
	return position
}

// mimeBuilderError is a parse failure as reqwest reports it, a builder error
// with the mime error as its source.
func mimeBuilderError(message string) error {
	return fmt.Errorf("builder error: %s", message)
}

// mimeByteDebug is the `Debug` form of the byte the mime parser rejected: a
// printable ASCII byte as a quoted character, any other as its number.
func mimeByteDebug(character byte) string {
	if character > 0x1f && character < 0x7f {
		if character == '\'' || character == '\\' {
			return `'\` + string(rune(character)) + `'`
		}
		return "'" + string(rune(character)) + "'"
	}
	return strconv.Itoa(int(character))
}

// isMimeToken is an RFC 7230 token character.
func isMimeToken(character byte) bool {
	switch {
	case character >= 'a' && character <= 'z', character >= 'A' && character <= 'Z', character >= '0' && character <= '9':
		return true
	}
	return strings.IndexByte("!#$%&'*+-.^_`|~", character) >= 0
}

// isMimeNameChar is an RFC 6838 restricted-name character, which mime allows
// in parameter names and unquoted values.
func isMimeNameChar(character byte) bool {
	switch {
	case character >= 'a' && character <= 'z', character >= 'A' && character <= 'Z', character >= '0' && character <= '9':
		return true
	}
	return strings.IndexByte("!#$&-^.+_", character) >= 0
}
