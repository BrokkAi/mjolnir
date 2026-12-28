// Port of mj-server/src/server/errors.rs.

package server

import (
	"net/http"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// errorBody is the JSON every phone-surface failure carries: `{"error": ..,
// "code": .., "final": true}`, the code left out when there is none and final
// when the refusal is not final.
type errorBody struct {
	Error string `json:"error"`
	// Code names a refusal's reason for a client that chooses its own remedy.
	Code *string `json:"code,omitempty"`
	// Final marks a refusal that the same request cannot get past, so a
	// client offers no retry of it. Left out when false.
	Final bool `json:"final,omitempty"`
}

// apiError is a phone-surface failure.
//
// Most messages here are fixed strings, because this surface answers a
// browser and its raw failures would name profile homes and SSH hosts. A
// refused action is the exception: its sentence was written for the caller at
// the place the failure was produced, so the message is borrowed or owned.
type apiError struct {
	status  int
	message string
	// words is message in pieces when it was made in pieces (the f
	// constructors), for ErrorResponse to word in the request's language.
	words l10n.Message
	code  *string
	// final is the refusal's finality (core.Refusal.IsFinal).
	final bool
}

func newApiError(status int, message string) *apiError {
	return &apiError{status: status, message: message}
}

// apiErrorWording is the error for a refusal's sentence, with the pieces the
// reader's language words it from when the refusal was made in pieces. It
// carries no code for an ordinary refusal.
//
// It owns the one exception every refusal shares: a handoff refusal becomes
// ApiFailureHandoff (503 with DaemonHandoffCode and the retry headers),
// whatever status the caller names, so its client asks the next daemon
// instead of reading a 4xx as final.
func apiErrorWording(status int, refusal core.Refusal) *apiError {
	if code, ok := refusal.Code(); ok && code == DaemonHandoffCode {
		return apiErrorFromFailure(ApiFailureHandoff())
	}
	failure := newApiError(status, refusal.Message())
	failure.words = refusal.Words()
	failure.final = refusal.IsFinal()
	return failure
}

// apiErrorFromRefusal is apiErrorWording with the refusal's code.
func apiErrorFromRefusal(status int, refusal core.Refusal) *apiError {
	failure := apiErrorWording(status, refusal)
	if code, ok := refusal.Code(); ok {
		failure.code = &code
	}
	return failure
}

// apiErrorFromCallerRefusal is refusal answered as the HTTP API answers a
// refusal of the caller's request: 409 for a state that has to change first,
// 400 for a request naming something unusable.
func apiErrorFromCallerRefusal(refusal core.Refusal) *apiError {
	status := http.StatusBadRequest
	if refusal.Kind() == core.RefusalKindPrecondition {
		status = http.StatusConflict
	}
	return apiErrorFromRefusal(status, refusal)
}

func (e *apiError) withCode(code *string) *apiError {
	e.code = code
	return e
}

// apiErrorBadRequestf and apiErrorNotFoundf are the errors below for a
// message the reader's language words: format and args are what l10n.F takes.
func apiErrorBadRequestf(format l10n.Text, args ...any) *apiError {
	words := l10n.Msg(format, args...)
	return &apiError{status: http.StatusBadRequest, message: words.English(), words: words}
}

func apiErrorNotFoundf(format l10n.Text, args ...any) *apiError {
	words := l10n.Msg(format, args...)
	return &apiError{status: http.StatusNotFound, message: words.English(), words: words}
}

// newApiErrorf is newApiError for a message the reader's language words.
func newApiErrorf(status int, format l10n.Text, args ...any) *apiError {
	words := l10n.Msg(format, args...)
	return &apiError{status: status, message: words.English(), words: words}
}

func apiErrorUnauthorized() *apiError {
	return newApiErrorf(http.StatusUnauthorized, "unauthorized")
}

func apiErrorBadRequest(message string) *apiError {
	return newApiError(http.StatusBadRequest, message)
}

func apiErrorNotFound(message string) *apiError {
	return newApiError(http.StatusNotFound, message)
}

func apiErrorControllerUnavailable() *apiError {
	return newApiErrorf(http.StatusServiceUnavailable, "controller unavailable")
}

// Error makes *apiError an error; the text is the message.
func (e *apiError) Error() string { return e.message }

// apiErrorFromFailure is `From<ApiFailure> for ApiError`.
func apiErrorFromFailure(failure *ApiFailure) *apiError {
	converted := newApiError(failure.Status, failure.Message).withCode(failure.Code)
	converted.words = failure.Words
	converted.final = failure.Final
	return converted
}

// IntoResponse is `{"error": message[, "code": code][, "final": true]}` with
// the status. The handoff code answers as ApiFailure does, with its retry marks.
func (e *apiError) IntoResponse() *Response {
	if e.code != nil && *e.code == DaemonHandoffCode {
		return apiFailureFromApiError(e).IntoResponse()
	}
	return JSONResponse(e.status, errorBody{Error: e.message, Code: e.code, Final: e.final})
}

// namedBodyLimit is a request body limit whose refusal says what the limit
// is.
//
// Axum refuses an oversized body with a bare plain-text "length limit
// exceeded", which leaves a caller to guess how much would have fit (#1556).
// The refusal is recognized by its status and plain-text type, so a 413 a
// handler writes itself, which is JSON, passes through untouched, and so does
// an inner limit's refusal under an outer one. In Go the limit is the request
// context's body limit, which ExtractBytes enforces, and the refusal is
// rewritten here.
func namedBodyLimit(limit int) Middleware {
	limiter := bodyLimit(limit)
	return func(state *serverState, r *http.Request, next Next) (*Response, error) {
		response, err := limiter(state, r, next)
		if err != nil {
			return nil, err
		}
		plainText := strings.HasPrefix(response.Header.Get("Content-Type"), "text/plain")
		if response.Status != http.StatusRequestEntityTooLarge || !plainText {
			return response, nil
		}
		// Only the body and its type change. Headers the layers inside added,
		// such as `mj-api-version`, which a client checks before it reads a
		// refusal, stay.
		if response.Body != nil {
			response.Body.Close()
		}
		refusal := apiFailureFromApiError(newApiErrorf(
			http.StatusRequestEntityTooLarge,
			"the request body is larger than this request accepts (%d bytes)", limit,
		)).wordedIn(requestLocalizer(r.Context())).IntoResponse()
		response.Header.Del("Content-Length")
		if contentType := refusal.Header.Get("Content-Type"); contentType != "" {
			response.Header.Set("Content-Type", contentType)
		}
		response.Body = refusal.Body
		return response, nil
	}
}
