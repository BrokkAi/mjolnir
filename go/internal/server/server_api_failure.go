// Port of mj-server/src/server/api/failure.rs.

package server

import "net/http"

// ApiFailure is an API failure with a message written for the caller.
//
// The phone surface deliberately answers with fixed strings, because its
// errors would otherwise name profile homes and SSH hosts to a browser. Here
// the caller is the same user who owns the daemon, and the whole value of the
// API is knowing why a turn or an export failed, so the message is dynamic.
//
// Go carries it as an error: a handler returns *ApiFailure, and ErrorResponse
// renders it as Rust's `IntoResponse` does.
type ApiFailure struct {
	Status  int
	Message string
	// Code names a refusal's reason for a client that chooses its own remedy.
	Code *string
}

// NewApiFailure is `ApiFailure::new`.
func NewApiFailure(status int, message string) *ApiFailure {
	return &ApiFailure{Status: status, Message: message}
}

// WithCode is `ApiFailure::with_code`: it sets the code and returns the
// failure.
func (f *ApiFailure) WithCode(code *string) *ApiFailure {
	f.Code = code
	return f
}

// ApiFailureBadRequest is `ApiFailure::bad_request` (400).
func ApiFailureBadRequest(message string) *ApiFailure {
	return NewApiFailure(http.StatusBadRequest, message)
}

// ApiFailureConflict is `ApiFailure::conflict` (409).
func ApiFailureConflict(message string) *ApiFailure {
	return NewApiFailure(http.StatusConflict, message)
}

// ApiFailureNotFound is `ApiFailure::not_found` (404).
func ApiFailureNotFound(message string) *ApiFailure {
	return NewApiFailure(http.StatusNotFound, message)
}

// ApiFailureUnavailable is `ApiFailure::unavailable` (503).
func ApiFailureUnavailable(message string) *ApiFailure {
	return NewApiFailure(http.StatusServiceUnavailable, message)
}

// ApiFailureHandoff is the answer to a long request, such as a wait or an
// event stream, that an automatic upgrade handoff ended. Its client asks the
// next daemon.
func ApiFailureHandoff() *ApiFailure {
	panic("unported: mj-server/src/server/api/failure.rs ApiFailure::handoff")
}

// apiFailureShutdown is the answer to a long request that a shutdown ended: a
// handoff when the daemon is being replaced, otherwise a plain refusal.
func apiFailureShutdown(state *serverState) *ApiFailure {
	panic("unported: mj-server/src/server/api/failure.rs ApiFailure::shutdown")
}

// DaemonHandoffCode is the failure code of ApiFailureHandoff: the daemon is
// being replaced by an automatic upgrade.
const DaemonHandoffCode = "daemon_handoff"

// Error is Rust's Display: the message.
func (f *ApiFailure) Error() string {
	panic("unported: mj-server/src/server/api/failure.rs ApiFailure::fmt")
}

// apiFailureFromApiError is `From<ApiError> for ApiFailure`.
func apiFailureFromApiError(err *apiError) *ApiFailure {
	panic("unported: mj-server/src/server/api/failure.rs From<ApiError> for ApiFailure")
}

// ApiFailureFromError is `From<anyhow::Error> for ApiFailure`: an *ApiFailure
// (or an *apiError) in err's chain is returned as it is; anything else is an
// internal failure whose text stays in the daemon log.
func ApiFailureFromError(err error) *ApiFailure {
	panic("unported: mj-server/src/server/api/failure.rs From<anyhow::Error> for ApiFailure")
}

// IntoResponse is `{"error": message[, "code": code]}` with the status.
func (f *ApiFailure) IntoResponse() *Response {
	panic("unported: mj-server/src/server/api/failure.rs ApiFailure::into_response")
}
