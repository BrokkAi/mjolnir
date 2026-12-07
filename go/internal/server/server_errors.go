// Port of mj-server/src/server/errors.rs.

package server

import "net/http"

// errorBody is the JSON every phone-surface failure carries: `{"error": ..,
// "code": ..}`, the code left out when there is none.
type errorBody struct {
	Error string `json:"error"`
	// Code names a refusal's reason for a client that chooses its own remedy.
	Code *string `json:"code,omitempty"`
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
	code    *string
}

func newApiError(status int, message string) *apiError {
	return &apiError{status: status, message: message}
}

func (e *apiError) withCode(code *string) *apiError {
	e.code = code
	return e
}

func apiErrorUnauthorized() *apiError {
	panic("unported: mj-server/src/server/errors.rs ApiError::unauthorized")
}

func apiErrorBadRequest(message string) *apiError {
	return newApiError(http.StatusBadRequest, message)
}

func apiErrorNotFound(message string) *apiError {
	return newApiError(http.StatusNotFound, message)
}

func apiErrorControllerUnavailable() *apiError {
	panic("unported: mj-server/src/server/errors.rs ApiError::controller_unavailable")
}

// Error makes *apiError an error; the text is the message.
func (e *apiError) Error() string { return e.message }

// apiErrorFromFailure is `From<ApiFailure> for ApiError`.
func apiErrorFromFailure(failure *ApiFailure) *apiError {
	panic("unported: mj-server/src/server/errors.rs From<ApiFailure> for ApiError")
}

// IntoResponse is `{"error": message[, "code": code]}` with the status.
func (e *apiError) IntoResponse() *Response {
	panic("unported: mj-server/src/server/errors.rs ApiError::into_response")
}

// namedBodyLimit is a request body limit whose refusal says what the limit
// is.
//
// Axum refuses an oversized body with a bare plain-text "length limit
// exceeded", which leaves a caller to guess how much would have fit (#1556).
// The refusal is recognized by its status and plain-text type, so a 413 a
// handler writes itself, which is JSON, passes through untouched, and so does
// an inner limit's refusal under an outer one. In Go the limit is enforced by
// http.MaxBytesReader on the request body and the refusal is rewritten here.
func namedBodyLimit(limit int) Middleware {
	panic("unported: mj-server/src/server/errors.rs named_body_limit")
}
