// Port of mj-server/src/server/api/failure.rs.

package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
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
	// Words is Message in pieces, when it was made in pieces: the daemon
	// serves clients of several languages at once, so ErrorResponse words it
	// in the language of the request it answers. Message is its English.
	Words l10n.Message
	// Code names a refusal's reason for a client that chooses its own remedy.
	Code *string
	// Final is a final refusal's mark (core.Refusal.IsFinal): the same
	// request cannot succeed, so a client offers no retry of it.
	Final bool
}

// ApiFailureInternal is `ApiFailure::internal`: a 500 that is logged as it is
// made, at WARN with the request's method, path and session. Rust makes it
// inside the request's `http_request` span; Go has no ambient span, so ctx is
// the request's context (or one derived from it, such as an admitted task's).
func ApiFailureInternal(ctx context.Context, message string) *ApiFailure {
	logInternalFailure(ctx, http.StatusInternalServerError, message)
	return NewApiFailure(http.StatusInternalServerError, message)
}

// NewApiFailure is `ApiFailure::new`.
func NewApiFailure(status int, message string) *ApiFailure {
	return &ApiFailure{Status: status, Message: message}
}

// NewApiFailureMsg is NewApiFailure for a message the reader's language
// words.
func NewApiFailureMsg(status int, words l10n.Message) *ApiFailure {
	return &ApiFailure{Status: status, Message: words.English(), Words: words}
}

// wordedIn is the failure with its message in l's language: f itself when
// it was made from a plain sentence. Words count only while they still say
// Message in English, so a caller that adds to Message (withCouldNotCheck)
// keeps what it added.
func (f *ApiFailure) wordedIn(l l10n.Localizer) *ApiFailure {
	if f.Words.IsZero() {
		return f
	}
	worded := *f
	worded.Message = f.Words.WordedAs(f.Message, l)
	return &worded
}

// words is the failure's message for any reader's language to word, for a
// caller that wraps it in a sentence of its own. Words count only while they
// still say Message, as in wordedIn; otherwise Message stays as it is.
func (f *ApiFailure) words() l10n.Message {
	if f.Words.IsZero() || f.Words.English() != f.Message {
		return l10n.Msg("%s", f.Message)
	}
	return f.Words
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

// ApiFailureBadRequestf, ApiFailureConflictf, ApiFailureNotFoundf and
// ApiFailureUnavailablef are the failures above for a message the reader's
// language words: format and args are what l10n.F takes.
// NewApiFailuref is NewApiFailure for a message the reader's language words.
func NewApiFailuref(status int, format l10n.Text, args ...any) *ApiFailure {
	return NewApiFailureMsg(status, l10n.Msg(format, args...))
}

func ApiFailureBadRequestf(format l10n.Text, args ...any) *ApiFailure {
	return NewApiFailureMsg(http.StatusBadRequest, l10n.Msg(format, args...))
}

func ApiFailureConflictf(format l10n.Text, args ...any) *ApiFailure {
	return NewApiFailureMsg(http.StatusConflict, l10n.Msg(format, args...))
}

func ApiFailureNotFoundf(format l10n.Text, args ...any) *ApiFailure {
	return NewApiFailureMsg(http.StatusNotFound, l10n.Msg(format, args...))
}

func ApiFailureUnavailablef(format l10n.Text, args ...any) *ApiFailure {
	return NewApiFailureMsg(http.StatusServiceUnavailable, l10n.Msg(format, args...))
}

// ApiFailureHandoff is the answer to a long request, such as a wait or an
// event stream, that an automatic upgrade handoff ended. Its client asks the
// next daemon.
func ApiFailureHandoff() *ApiFailure {
	code := DaemonHandoffCode
	return ApiFailureUnavailablef("the Mjolnir daemon is being replaced by an upgrade; ask again").WithCode(&code)
}

// apiFailureShutdown is the answer to a long request that a shutdown ended: a
// handoff when the daemon is being replaced, otherwise a plain refusal.
func apiFailureShutdown(state *serverState) *ApiFailure {
	if state.handingOff() {
		return ApiFailureHandoff()
	}
	return ApiFailureUnavailablef("the server is shutting down")
}

// DaemonHandoffCode is the failure code of ApiFailureHandoff: the daemon is
// being replaced by an automatic upgrade. It is the handoff refusal's code, so
// RefusalFromFailure and requestFailure carry a handoff both ways.
const DaemonHandoffCode = core.HandoffRefusalCode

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
	failure.Words = err.words
	failure.Final = err.final
	return failure
}

// requestFailure is the answer err already carries for its caller: an
// *ApiFailure or *apiError in its chain, or a core.Refusal. ok is false for any
// other error, which ApiFailureFromError answers as an internal failure.
func requestFailure(err error) (*ApiFailure, bool) {
	var failure *ApiFailure
	if errors.As(err, &failure) {
		return failure, true
	}
	var typed *apiError
	if errors.As(err, &typed) {
		return apiFailureFromApiError(typed), true
	}
	if refusal, ok := core.RefusalOf(err); ok {
		return apiFailureFromApiError(apiErrorFromCallerRefusal(refusal)), true
	}
	return nil, false
}

// RefusalFromFailure is the *ApiFailure in err as an error of the daemon's
// own, for daemon code that calls a server helper and answers in its own
// words: requestFailure read backwards. The refusal keeps the failure's English
// sentence without its status, so agents read what they read before, and its
// words, code and finality, so a person's language words it and a client
// chooses its remedy. A 400 or 404 is an unusable request, any other failure a
// precondition. A 500 was never written for a caller and stays a plain error.
//
// subject, when not zero, names what was being chosen ("reviewer model %s")
// ahead of the sentence, whatever err is: a refusal keeps its kind, code and
// finality, and any other error stays in the chain. A handoff answers as it
// is, without the subject (as a sub-agent selection's does), and keeps
// daemon_handoff, which isUpgradeHandoffRefusal and requestFailure read.
func RefusalFromFailure(err error, subject l10n.Message) error {
	if err == nil {
		return nil
	}
	var failure *ApiFailure
	if !errors.As(err, &failure) {
		if subject.IsZero() {
			return err
		}
		refusal, ok := core.RefusalOf(err)
		if !ok {
			return fmt.Errorf("%s: %w", subject.English(), err)
		}
		if code, _ := refusal.Code(); code == DaemonHandoffCode {
			return refusal
		}
		inner := refusal.Words()
		if inner.IsZero() {
			inner = l10n.Msg("%s", refusal.Message())
		}
		return withRefusalShape(refusal, l10n.Msg("%s: %s", subject, inner))
	}
	if failure.Code != nil && *failure.Code == DaemonHandoffCode {
		return core.RefusalPreconditionMsg(failure.words()).WithCode(DaemonHandoffCode)
	}
	words := failure.words()
	if !subject.IsZero() {
		words = l10n.Msg("%s: %s", subject, words)
	}
	if failure.Status == http.StatusInternalServerError {
		return errors.New(words.English())
	}
	refusal := core.RefusalPreconditionMsg(words)
	if failure.Status == http.StatusBadRequest || failure.Status == http.StatusNotFound {
		refusal = core.RefusalUnusableMsg(words)
	}
	if failure.Code != nil {
		refusal = refusal.WithCode(*failure.Code)
	}
	if failure.Final {
		refusal = refusal.Final()
	}
	return refusal
}

// withRefusalShape is words as a refusal of shape's kind, code and finality.
func withRefusalShape(shape core.Refusal, words l10n.Message) core.Refusal {
	refusal := core.RefusalPreconditionMsg(words)
	if shape.Kind() == core.RefusalKindUnusable {
		refusal = core.RefusalUnusableMsg(words)
	}
	if code, ok := shape.Code(); ok {
		refusal = refusal.WithCode(code)
	}
	if shape.IsFinal() {
		refusal = refusal.Final()
	}
	return refusal
}

// ExpectedFailureRefusal gives the viewer a reason for every expected
// failure, since these failures have no error log entry to point to.
func ExpectedFailureRefusal(err error) (core.Refusal, bool) {
	if err == nil {
		return core.Refusal{}, false
	}
	if refusal, ok := core.RefusalOf(err); ok {
		return refusal, true
	}
	if failure, ok := requestFailure(err); ok {
		if failure.Code != nil && *failure.Code == DaemonHandoffCode {
			return core.RefusalPreconditionMsg(failure.words()).WithCode(DaemonHandoffCode), true
		}
		if failure.Status < http.StatusInternalServerError {
			return core.RefusalOf(RefusalFromFailure(failure, l10n.Message{}))
		}
	}
	if errors.Is(err, core.ErrRetryScheduled) {
		return core.RefusalPreconditionf("Cleanup after the failed launch did not finish. Mjolnir will retry it automatically."), true
	}
	if core.IsExpectedOperationError(err) {
		return core.RefusalPreconditionf("operation cancelled"), true
	}
	return core.Refusal{}, false
}

// IsOperationalFailure reports a failed viewer operation whose cause belongs
// in the error log. Keep the log call and typed error at the failure site so
// telemetry can identify the operation and classify its cause.
func IsOperationalFailure(err error) bool {
	if err == nil {
		return false
	}
	_, expected := ExpectedFailureRefusal(err)
	return !expected
}

// IsCallerFailure reports whether the caller can correct a rejected request.
func IsCallerFailure(err error) bool {
	_, ok := CallerFailureWords(err)
	return ok
}

// CallerFailureWords is what a caller who can correct err reads, for any
// reader's language to word, and whether err is such a failure. It never
// includes the private cause a refusal wraps.
func CallerFailureWords(err error) (l10n.Message, bool) {
	failure, ok := requestFailure(err)
	if !ok || failure.Status >= http.StatusInternalServerError {
		return l10n.Message{}, false
	}
	return failure.words(), true
}

// ApiFailureFromError is `From<anyhow::Error> for ApiFailure`: an *ApiFailure
// (or an *apiError) in err's chain is returned as it is (Rust's handlers
// return the typed failure itself); a core.Refusal in the chain is a 409 for a
// precondition and a 400 for an unusable request, with the refusal's message
// and code, and the handoff refusal is the handoff failure; anything else is a
// 500 carrying the whole chain (`{error:#}`), as Rust answers, and logged as it
// is made (ApiFailureInternal) with the request context ctx carries. The error
// that ends a request whose client went away is that request's own context
// error: Rust drops the cancelled future before it makes the failure, so that
// 500 is answered without a log entry. When err itself keeps its sentence in
// pieces (l10n.Worded), the 500 keeps them too, so ErrorResponse words it for
// the request while the log and Message keep the English; an error that only
// wraps one keeps its whole English chain, as Localizer.Reason does.
func ApiFailureFromError(ctx context.Context, err error) *ApiFailure {
	if failure, ok := requestFailure(err); ok {
		return failure
	}
	var failure *ApiFailure
	if ctx != nil && ctx.Err() != nil && errors.Is(err, ctx.Err()) {
		failure = NewApiFailure(http.StatusInternalServerError, err.Error())
	} else {
		failure = ApiFailureInternal(ctx, err.Error()).WithCode(client.FailureCodeOf(err))
	}
	if worded, ok := err.(l10n.Worded); ok {
		failure.Words = worded.Words()
	}
	return failure
}

// IntoResponse is `{"error": message[, "code": code][, "final": true]}` with
// the status. A handoff failure also carries the marks the admission layer
// puts on a refused request: `retry-after: 1` and the upgrade header.
func (f *ApiFailure) IntoResponse() *Response {
	response := JSONResponse(f.Status, errorBody{Error: f.Message, Code: f.Code, Final: f.Final})
	if f.Code != nil && *f.Code == DaemonHandoffCode {
		response.Header.Set("Retry-After", "1")
		response.Header.Set(UpgradeHeader, "pending")
	}
	return response
}
