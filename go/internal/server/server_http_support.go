// Go support for the axum, tower, tokio-stream and anyhow idioms mj-server
// uses. It has no Rust counterpart: the ported files use these types where the
// Rust source names the library ones, so every body agent reads the same
// semantics.
//
// Mapping the bodies follow:
//
//   - An axum handler `async fn f(State(state), Path(..), Query(..), headers,
//     Json(..)) -> Result<R, E>` is a Handler: it receives the *serverState and
//     the *http.Request and decodes each extractor itself with ExtractJSON,
//     ExtractQuery, ExtractRawQuery and r.PathValue, so the rejection each
//     extractor makes (status, content type and text) stays in one place. It
//     returns the Response or an error that renders as axum's `IntoResponse`
//     for E: an *ApiError or an *ApiFailure. Any other error is an anyhow
//     error, rendered as `ApiFailure::from(anyhow::Error)` does.
//   - `Json<T>` is JSONResponse (compact serde_json bytes through
//     core.SerdeJSON, `content-type: application/json`); `StatusCode` alone is
//     StatusResponse; `(StatusCode, Json<T>)` is JSONResponse with the status.
//   - A tower `from_fn` middleware is a Middleware: it gets the request and
//     the Next that runs the rest of the stack, and may change the Response
//     Next returns, as axum middleware that awaits `next.run(request)` does.
//   - A `Router` is a route table turned into an http.Handler by Router.Serve; Go 1.22 patterns
//     (`GET /api/v1/sessions/{session_id}`) take the place of axum paths. An
//     unmatched path answers axum's empty 404; a known path with another
//     method answers 405 with an `allow` header, as axum does.
//   - `anyhow::Result<T>` is `(T, error)`. `BoxFuture<'_, T>` is a method
//     taking a context.Context first and returning what the future yields.
//     `Result<Result<T, E>, ApiFailure>`, the backends' way of separating a
//     domain refusal from an infrastructure failure, is `(InnerResult[T, E],
//     error)`: the error is always an *ApiFailure or convertible with
//     ApiFailureFromError.
//   - A `tokio_util::sync::CancellationToken` argument is a context.Context
//     named for what it cancels (`shutdown`, `cancellation`), taken after the
//     call's own ctx; the token a struct owns is a context.Context plus its
//     context.CancelFunc.
//   - `watch`, `mpsc` and `oneshot` channels are the sessionruntime types
//     (runtime_support.go there).
//   - Option<T> is *T; BTreeMap is a map (serde_json sorts its keys on
//     output, so Go's encoder matches); BTreeSet<String> is a
//     map[string]struct{}; Arc<T> is *T or T by whether identity matters
//     (ImageBuilds and HeldPrompts hold state and are pointers); PathBuf is a
//     string; serde_json::Value is json.RawMessage and serde_json::Map is a
//     jsonvalue.Object, because serde_json is built with preserve_order.
//   - serde `deny_unknown_fields` is recorded in a type's doc comment; the
//     decode that enforces it is ExtractJSON's `deny` argument, which the
//     handler sets from the Rust type.

package server

import (
	"context"
	"errors"
	"io"
	"net/http"
)

// Response is axum's `Response<Body>`: a status, headers and a body.
type Response struct {
	Status int
	Header http.Header
	// Body is nil for an empty body.
	Body io.ReadCloser
	// Stream marks a body written as it is produced (server-sent events and
	// NDJSON): WriteTo flushes after every write.
	Stream bool
}

// NewResponse is an empty response with the status.
func NewResponse(status int) *Response {
	return &Response{Status: status, Header: http.Header{}}
}

// StatusResponse is axum's `StatusCode` as a response: the status with an
// empty body.
func StatusResponse(status int) *Response { return NewResponse(status) }

// JSONResponse is `(StatusCode, Json<T>)`: the value as serde_json writes it,
// `content-type: application/json`.
func JSONResponse(status int, value any) *Response {
	panic("unported: mj-server/src/server.rs JSONResponse (axum Json)")
}

// BytesResponse is a response with a fixed body and content type.
func BytesResponse(status int, contentType string, body []byte) *Response {
	panic("unported: mj-server/src/server.rs BytesResponse")
}

// WriteTo sends the response: status, headers, then the body, flushed after
// every write when Stream is set. It closes Body.
func (r *Response) WriteTo(w http.ResponseWriter) {
	panic("unported: mj-server/src/server.rs Response::into_response")
}

// IntoResponse is axum's trait of the same name for the error types.
type IntoResponse interface {
	IntoResponse() *Response
}

// ErrorResponse renders a handler's error: an *ApiError or *ApiFailure by its
// own IntoResponse, anything else as the 500 `ApiFailure::from(anyhow::Error)`
// makes.
func ErrorResponse(err error) *Response {
	panic("unported: mj-server/src/server/api/failure.rs ErrorResponse")
}

// Next runs the rest of the stack under a Middleware and returns its response
// (axum's `Next::run`; a failure inside is already a response).
type Next func(r *http.Request) *Response

// Handler is one route's function.
type Handler func(ctx context.Context, state *serverState, r *http.Request) (*Response, error)

// Middleware is a tower `from_fn` layer.
type Middleware func(state *serverState, r *http.Request, next Next) (*Response, error)

// ExtractJSON is axum's `Json<T>` extractor: the request must carry a JSON
// content type (415 otherwise), its body is read up to the route's body limit
// (413 `named_body_limit`'s text), and decoded as serde does, refusing an
// unknown member when deny is set (`deny_unknown_fields`). A failure is the
// *ApiError or *ApiFailure the handler's own error type makes of axum's
// `JsonRejection` text and status (415 for a missing JSON content type, 400
// for a malformed body, 422 for a body that does not fit the type).
func ExtractJSON[T any](r *http.Request, deny bool) (T, error) {
	panic("unported: mj-server/src/server.rs ExtractJSON (axum Json extractor)")
}

// ExtractQuery is axum's `Query<T>`: the URL query decoded as
// serde_urlencoded does, refusing an unknown member when deny is set. A
// repeated key is how serde sees a sequence field only when the type is a
// `Vec<(String, String)>` (see ExtractQueryPairs).
func ExtractQuery[T any](r *http.Request, deny bool) (T, error) {
	panic("unported: mj-server/src/server.rs ExtractQuery (axum Query extractor)")
}

// ExtractQueryPairs is `Query<Vec<(String, String)>>`: every pair in order.
func ExtractQueryPairs(r *http.Request) ([][2]string, error) {
	panic("unported: mj-server/src/server.rs ExtractQueryPairs")
}

// ExtractRawQuery is axum's `RawQuery`: the query string, absent when the URL
// has none.
func ExtractRawQuery(r *http.Request) *string {
	panic("unported: mj-server/src/server.rs ExtractRawQuery")
}

// InnerResult is the inner half of a backend's `Result<Result<T, E>, ApiFailure>`:
// the value, or the domain failure E when Failed is set.
type InnerResult[T, E any] struct {
	Value  T
	Err    E
	Failed bool
}

// InnerOk is `Ok(value)`.
func InnerOk[T, E any](value T) InnerResult[T, E] { return InnerResult[T, E]{Value: value} }

// InnerErr is `Err(failure)`.
func InnerErr[T, E any](failure E) InnerResult[T, E] {
	return InnerResult[T, E]{Err: failure, Failed: true}
}

// ErrNotImplemented is what a backend's default method answers when the
// backend does not provide the operation.
var ErrNotImplemented = errors.New("not supported by this backend")

// SSEEvent is one server-sent event (axum's `sse::Event`): an optional id,
// optional event name, and data lines.
type SSEEvent struct {
	ID    string
	Event string
	Data  string
}

// SSEResponse is `Sse::new(stream).keep_alive(KeepAlive::default())`: a
// streaming `text/event-stream` response over events, with a comment line sent
// every keepAliveSeconds seconds when nothing else is. It ends when events is
// closed or ctx ends.
func SSEResponse(ctx context.Context, events <-chan SSEEvent, keepAliveSeconds uint64) *Response {
	panic("unported: mj-server/src/server.rs SSEResponse (axum Sse)")
}

// Router is axum's `Router<ServerState>`: routes with their handlers, layered
// with middleware, merged and nested. Layers apply to the routes added before
// the `Layer` call, as axum's `Router::layer` does; the first layer added is
// the innermost. Serve turns the table into an http.Handler over a Go 1.22
// ServeMux whose patterns are `METHOD /path/{param}`; a path that matches no
// route is axum's empty 404, a path with other methods only is a 405 with an
// `allow` header.
type Router struct {
	routes []routerRoute
}

// routerRoute is one method and path with its handler and the middleware that
// wraps it (innermost first).
type routerRoute struct {
	method     string
	pattern    string
	handler    Handler
	middleware []Middleware
}

// NewRouter is `Router::new()`.
func NewRouter() *Router { return &Router{} }

// Route adds a handler for method (`GET`, `POST`, `PUT`, `PATCH`, `DELETE`)
// at pattern (`/sessions/{session_id}`).
func (r *Router) Route(method, pattern string, handler Handler) *Router {
	panic("unported: mj-server/src/server.rs Router::route")
}

// Layer wraps every route added so far in the middleware.
func (r *Router) Layer(middleware Middleware) *Router {
	panic("unported: mj-server/src/server.rs Router::layer")
}

// Merge adds the other router's routes.
func (r *Router) Merge(other *Router) *Router {
	panic("unported: mj-server/src/server.rs Router::merge")
}

// Nest adds the other router's routes under prefix.
func (r *Router) Nest(prefix string, other *Router) *Router {
	panic("unported: mj-server/src/server.rs Router::nest")
}

// Serve is `Router::with_state(state)` as an http.Handler: it runs the layers
// and the handler and writes the Response (ErrorResponse for an error).
func (r *Router) Serve(state *serverState) http.Handler {
	panic("unported: mj-server/src/server.rs Router::with_state")
}
