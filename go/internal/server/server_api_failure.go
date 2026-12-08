// Port of mj-server/src/server/api/failure.rs.

package server

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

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
	// internal marks a 500 made by ApiFailureInternal. Rust logs it as it is
	// made, inside the request's `http_request` span. Go has no ambient span, so
	// the router logs it with the request context when it renders the failure
	// (logInternalFailure).
	internal bool
	// logged marks an internal failure that was already logged where it was
	// made (runAdmittedMutation), so the router does not log it again.
	logged bool
	// cause is the error this failure answers for, kept so errors.Is and
	// errors.As reach it (a client disconnect is a context error).
	cause error
}

// Unwrap is the error the failure was made from, if any.
func (f *ApiFailure) Unwrap() error { return f.cause }

// ApiFailureInternal is `ApiFailure::internal`: a 500 that the daemon logs, at
// WARN with the request's method, path and session, when the router answers
// with it.
func ApiFailureInternal(message string) *ApiFailure {
	failure := NewApiFailure(http.StatusInternalServerError, message)
	failure.internal = true
	return failure
}

// ApiFailureInternalCause is ApiFailureInternal for a failure whose message
// text is made from cause: errors.Is and errors.As still see cause.
func ApiFailureInternalCause(message string, cause error) *ApiFailure {
	failure := ApiFailureInternal(message)
	failure.cause = cause
	return failure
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
	code := DaemonHandoffCode
	return ApiFailureUnavailable("the Mjolnir daemon is being replaced by an upgrade; ask again").WithCode(&code)
}

// apiFailureShutdown is the answer to a long request that a shutdown ended: a
// handoff when the daemon is being replaced, otherwise a plain refusal.
func apiFailureShutdown(state *serverState) *ApiFailure {
	if state.handingOff() {
		return ApiFailureHandoff()
	}
	return ApiFailureUnavailable("the server is shutting down")
}

// DaemonHandoffCode is the failure code of ApiFailureHandoff: the daemon is
// being replaced by an automatic upgrade.
const DaemonHandoffCode = "daemon_handoff"

// Error is Rust's Display: the status as `http::StatusCode` shows it (the code
// and its canonical reason), then the message.
func (f *ApiFailure) Error() string {
	return fmt.Sprintf("%s: %s", statusCodeDisplay(f.Status), f.Message)
}

// statusCodeDisplay is `StatusCode`'s Display: `404 Not Found`. The http
// crate's canonical reasons differ from net/http's for three codes.
func statusCodeDisplay(status int) string {
	switch status {
	case http.StatusRequestEntityTooLarge:
		return "413 Payload Too Large"
	case http.StatusRequestURITooLong:
		return "414 URI Too Long"
	case http.StatusRequestedRangeNotSatisfiable:
		return "416 Range Not Satisfiable"
	}
	if reason := http.StatusText(status); reason != "" {
		return fmt.Sprintf("%d %s", status, reason)
	}
	return fmt.Sprintf("%d <unknown status code>", status)
}

// apiFailureFromApiError is `From<ApiError> for ApiFailure`.
func apiFailureFromApiError(err *apiError) *ApiFailure {
	failure := NewApiFailure(err.status, err.message).WithCode(err.code)
	failure.internal = err.internal
	failure.cause = err.cause
	return failure
}

// ApiFailureFromError is `From<anyhow::Error> for ApiFailure`: an *ApiFailure
// (or an *apiError) in err's chain is returned as it is (Rust's handlers
// return the typed failure itself); a core.Refusal in the chain is a 409 for a
// precondition and a 400 for an unusable request, with the refusal's message
// and code, and the handoff refusal is the handoff failure; anything else is a
// 500 carrying the whole chain (`{error:#}`), as Rust answers.
func ApiFailureFromError(err error) *ApiFailure {
	var failure *ApiFailure
	if errors.As(err, &failure) {
		return failure
	}
	var typed *apiError
	if errors.As(err, &typed) {
		return apiFailureFromApiError(typed)
	}
	if refusal, ok := core.RefusalOf(err); ok {
		code, hasCode := refusal.Code()
		if hasCode && code == core.HandoffRefusalCode {
			return ApiFailureHandoff()
		}
		var out *ApiFailure
		if refusal.Kind() == core.RefusalKindPrecondition {
			out = ApiFailureConflict(refusal.Message())
		} else {
			out = ApiFailureBadRequest(refusal.Message())
		}
		if hasCode {
			out = out.WithCode(&code)
		}
		return out
	}
	return ApiFailureInternalCause(err.Error(), err)
}

// IntoResponse is `{"error": message[, "code": code]}` with the status. A
// handoff failure also carries the marks the admission layer puts on a
// refused request: `retry-after: 1` and the upgrade header.
func (f *ApiFailure) IntoResponse() *Response {
	response := JSONResponse(f.Status, errorBody{Error: f.Message, Code: f.Code})
	if f.Code != nil && *f.Code == DaemonHandoffCode {
		response.Header.Set("Retry-After", "1")
		response.Header.Set(UpgradeHeader, "pending")
	}
	return response
}
