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
//     error, rendered as `ApiFailure::from(anyhow::Error)` does. An
//     extractor's own refusal is a *Rejection, which axum answers before the
//     handler's error type is involved.
//   - `Json<T>` is JSONResponse (compact serde_json bytes through
//     core.SerdeJSON, `content-type: application/json`); `StatusCode` alone is
//     StatusResponse; `(StatusCode, Json<T>)` is JSONResponse with the status.
//   - A tower `from_fn` middleware is a Middleware: it gets the request and
//     the Next that runs the rest of the stack, and may change the Response
//     Next returns, as axum middleware that awaits `next.run(request)` does.
//   - A `Router` is a route table turned into an http.Handler by Router.Serve.
//     Paths are written as axum writes them (`/sessions/{session_id}`,
//     `/assets/{*path}`) and matched on the raw path by Router's own matcher,
//     because net/http's ServeMux redirects unclean paths, answers its own
//     404 text and matches differently from matchit. A parameter reaches a
//     handler percent-decoded through r.PathValue. An unmatched path answers
//     axum's empty 404; a known path with another method answers 405 with an
//     `allow` header, as axum does.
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
//   - `watch`, `mpsc` and `oneshot` channels are the types of package
//     async.
//   - Option<T> is *T; BTreeMap is a map (serde_json sorts its keys on
//     output, so Go's encoder matches); BTreeSet<String> is a
//     map[string]struct{}; Arc<T> is *T or T by whether identity matters
//     (ImageBuilds and HeldPrompts hold state and are pointers); PathBuf is a
//     string; serde_json::Value is json.RawMessage and serde_json::Map is a
//     jsonvalue.Object, because serde_json is built with preserve_order.
//   - serde `deny_unknown_fields` is recorded in a type's doc comment; the
//     decode that enforces it is ExtractJSON's `deny` argument, which the
//     handler sets from the Rust type.
//   - `DefaultBodyLimit::max(n)` is the bodyLimit middleware and
//     `DefaultBodyLimit::disable()` is disableBodyLimit; the limit is read by
//     the extractors that buffer a body (ExtractBytes, ExtractJSONBody), and
//     the innermost layer that names one wins.

package server

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/andybalholm/brotli"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/serdejson"
)

// Response is axum's `Response<Body>`: a status, headers and a body.
//
// Header names are kept in net/http's canonical form (`Mj-Api-Version`); the
// names are the same as Rust's, which hyper writes in lower case, and HTTP
// header names are case-insensitive.
type Response struct {
	Status int
	Header http.Header
	// Body is nil for an empty body.
	Body io.ReadCloser
	// Stream marks a body written as it is produced (server-sent events and
	// NDJSON): Send flushes after every write.
	Stream bool
	// AbortOnReadError marks a body whose end must mean it was delivered whole
	// (a fetched artifact, a terminal stream): when its Read fails, Send aborts
	// the response, so the connection is cut instead of the body ending as a
	// clean, shorter one. net/http recovers http.ErrAbortHandler; a test that
	// calls the handler directly sees the panic, and serves over a connection.
	AbortOnReadError bool
}

// NewResponse is an empty response with the status.
func NewResponse(status int) *Response {
	return &Response{Status: status, Header: http.Header{}}
}

// StatusResponse is axum's `StatusCode` as a response: the status with an
// empty body.
func StatusResponse(status int) *Response { return NewResponse(status) }

// bytesBody is a fixed body whose size is known, as axum's `Body::from`.
type bytesBody struct{ *bytes.Reader }

func newBytesBody(body []byte) *bytesBody { return &bytesBody{bytes.NewReader(body)} }

func (*bytesBody) Close() error { return nil }

// JSONResponse is `(StatusCode, Json<T>)`: the value as serde_json writes it,
// `content-type: application/json`. A value serde_json cannot write is the
// plain-text 500 axum's `Json` answers with.
func JSONResponse(status int, value any) *Response {
	body, err := core.SerdeJSON(value)
	if err != nil {
		return TextResponse(http.StatusInternalServerError, err.Error())
	}
	return BytesResponse(status, "application/json", body)
}

// BytesResponse is a response with a fixed body and content type.
func BytesResponse(status int, contentType string, body []byte) *Response {
	response := NewResponse(status)
	response.Header.Set("Content-Type", contentType)
	response.Body = newBytesBody(body)
	return response
}

// TextResponse is a `&str` body: `text/plain; charset=utf-8`.
func TextResponse(status int, text string) *Response {
	return BytesResponse(status, "text/plain; charset=utf-8", []byte(text))
}

// Send writes the response to w: status, headers, then the body, flushed
// after every write when Stream is set. It closes Body.
func (r *Response) Send(w http.ResponseWriter) {
	if r.Body != nil {
		defer r.Body.Close()
	}
	header := w.Header()
	for name, values := range r.Header {
		header[name] = append([]string(nil), values...)
	}
	status := r.Status
	if status == 0 {
		status = http.StatusOK
	}
	// A body of known size is sent with its length, as hyper sends axum's
	// `Body::from`; left to itself net/http sends one over 2 KiB chunked.
	if sized, ok := r.Body.(interface{ Len() int }); ok && header.Get("Content-Length") == "" {
		header.Set("Content-Length", strconv.Itoa(sized.Len()))
	}
	w.WriteHeader(status)
	flusher, _ := w.(http.Flusher)
	if r.Stream && flusher != nil {
		// A stream's headers reach the client before its first event.
		flusher.Flush()
	}
	if r.Body == nil {
		return
	}
	buffer := make([]byte, 32*1024)
	for {
		n, err := r.Body.Read(buffer)
		if n > 0 {
			if _, writeErr := w.Write(buffer[:n]); writeErr != nil {
				// The client went away; Body is closed on return.
				return
			}
			if r.Stream && flusher != nil {
				flusher.Flush()
			}
		}
		if err != nil {
			if err != io.EOF && r.AbortOnReadError {
				panic(http.ErrAbortHandler)
			}
			return
		}
	}
}

// IntoResponse is axum's trait of the same name for the error types.
type IntoResponse interface {
	IntoResponse() *Response
}

// ErrorResponse renders a handler's error: an *ApiError, *ApiFailure or
// *Rejection by its own IntoResponse, anything else as the 500
// `ApiFailure::from(anyhow::Error)` makes, which logs the request context ctx
// carries.
func ErrorResponse(ctx context.Context, err error) *Response {
	var rejection *Rejection
	if errors.As(err, &rejection) {
		return rejection.IntoResponse()
	}
	return ApiFailureFromError(ctx, err).wordedIn(requestLocalizer(ctx)).IntoResponse()
}

// Rejection is an extractor's refusal: the plain-text answer axum makes of a
// `JsonRejection`, `QueryRejection`, `PathRejection` or `BytesRejection`
// before the handler runs. It does not pass through the handler's own error
// type, so an `ApiError` handler and an `ApiFailure` handler answer a
// malformed body alike.
type Rejection struct {
	Status  int
	Message string
}

// Error is the rejection's text.
func (r *Rejection) Error() string { return r.Message }

// IntoResponse is the status with the text as `text/plain; charset=utf-8`.
func (r *Rejection) IntoResponse() *Response { return TextResponse(r.Status, r.Message) }

// Next runs the rest of the stack under a Middleware and returns its response
// (axum's `Next::run`; a failure inside is already a response).
type Next func(r *http.Request) *Response

// Handler is one route's function.
type Handler func(ctx context.Context, state *serverState, r *http.Request) (*Response, error)

// Middleware is a tower `from_fn` layer.
type Middleware func(state *serverState, r *http.Request, next Next) (*Response, error)

// defaultBodyLimit is axum's `DefaultBodyLimit` when no layer names one: 2 MiB
// (axum's `DEFAULT_LIMIT`).
const defaultBodyLimit = 2 * 1024 * 1024

type bodyLimitKey struct{}

// bodyLimitValue is the limit in force for a request: the innermost layer
// that names one wins, as axum's `DefaultBodyLimit` extension does. Disabled
// is `DefaultBodyLimit::disable()`.
type bodyLimitValue struct {
	limit    int64
	disabled bool
}

func withBodyLimit(r *http.Request, value bodyLimitValue) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), bodyLimitKey{}, value))
}

func requestBodyLimit(r *http.Request) bodyLimitValue {
	if value, ok := r.Context().Value(bodyLimitKey{}).(bodyLimitValue); ok {
		return value
	}
	return bodyLimitValue{limit: defaultBodyLimit}
}

// bodyLimit is `DefaultBodyLimit::max(limit)`: the extractors that buffer the
// body refuse one larger than limit with the plain-text 413 axum answers.
func bodyLimit(limit int) Middleware {
	return func(_ *serverState, r *http.Request, next Next) (*Response, error) {
		return next(withBodyLimit(r, bodyLimitValue{limit: int64(limit)})), nil
	}
}

// disableBodyLimit is `DefaultBodyLimit::disable()`.
func disableBodyLimit(_ *serverState, r *http.Request, next Next) (*Response, error) {
	return next(withBodyLimit(r, bodyLimitValue{disabled: true})), nil
}

// ExtractBytes is axum's `Bytes` extractor: the whole body, refused with the
// plain-text 413 when it is larger than the route's limit.
func ExtractBytes(r *http.Request) ([]byte, error) {
	limit := requestBodyLimit(r)
	if r.Body == nil {
		return nil, nil
	}
	if limit.disabled {
		data, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, &Rejection{Status: http.StatusBadRequest, Message: "Failed to buffer the request body: " + err.Error()}
		}
		return data, nil
	}
	tooLarge := &Rejection{Status: http.StatusRequestEntityTooLarge, Message: "Failed to buffer the request body: length limit exceeded"}
	if r.ContentLength > limit.limit {
		return nil, tooLarge
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, limit.limit+1))
	if err != nil {
		return nil, &Rejection{Status: http.StatusBadRequest, Message: "Failed to buffer the request body: " + err.Error()}
	}
	if int64(len(data)) > limit.limit {
		return nil, tooLarge
	}
	return data, nil
}

// jsonContentType is axum's `json_content_type`: `application/json` or a
// `+json` suffix type.
func jsonContentType(headers http.Header) bool {
	value := headers.Get("Content-Type")
	if value == "" {
		return false
	}
	mediaType, _, err := mime.ParseMediaType(value)
	if err != nil {
		return false
	}
	kind, subtype, ok := strings.Cut(mediaType, "/")
	if !ok || kind != "application" {
		return false
	}
	return subtype == "json" || strings.HasSuffix(subtype, "+json")
}

// ExtractJSONBody is the part of axum's `Json<T>` extractor before decoding:
// the request must carry a JSON content type (415 otherwise) and its body is
// read up to the route's limit (413). A handler whose type decodes through its
// own decoder (a sealed interface such as ControllerAction) decodes the bytes
// itself and refuses with JSONSyntaxRejection or JSONDataRejection.
func ExtractJSONBody(r *http.Request) ([]byte, error) {
	if !jsonContentType(r.Header) {
		return nil, &Rejection{Status: http.StatusUnsupportedMediaType, Message: "Expected request with `Content-Type: application/json`"}
	}
	return ExtractBytes(r)
}

// JSONSyntaxRejection is what axum answers a body that is not JSON: 400 with
// serde_json's text for it.
func JSONSyntaxRejection(err error) *Rejection {
	return &Rejection{Status: http.StatusBadRequest, Message: "Failed to parse the request body as JSON: " + err.Error()}
}

// JSONDataRejection is what axum answers JSON that does not fit the type: 422.
func JSONDataRejection(err error) *Rejection {
	return &Rejection{Status: http.StatusUnprocessableEntity, Message: "Failed to deserialize the JSON body into the target type: " + err.Error()}
}

// DecodeJSONBody decodes a body ExtractJSONBody read as serde does, refusing
// an unknown member when deny is set (`deny_unknown_fields`): a type with its
// own UnmarshalJSON through it, a struct through core.SerdeDecodeStruct (a
// field that is not a pointer and carries neither `omitempty` nor
// `serde:"default"` is required), anything else through encoding/json.
func DecodeJSONBody[T any](data []byte, deny bool) (T, error) {
	var value T
	if err := core.SerdeJSONValueError(data); err != nil {
		return value, JSONSyntaxRejection(err)
	}
	var err error
	if unmarshaler, ok := any(&value).(json.Unmarshaler); ok {
		err = unmarshaler.UnmarshalJSON(data)
	} else if reflect.TypeOf(value).Kind() == reflect.Struct {
		err = core.SerdeDecodeStruct(data, &value, deny)
	} else {
		err = json.Unmarshal(data, &value)
	}
	if err != nil {
		return value, JSONDataRejection(err)
	}
	return value, nil
}

// ExtractJSON is axum's `Json<T>` extractor: the request must carry a JSON
// content type (415 otherwise), its body is read up to the route's body limit
// (413) and decoded as serde does, refusing an unknown member when deny is set
// (`deny_unknown_fields`). A failure is the *Rejection axum answers before the
// handler runs (415 for a missing JSON content type, 400 for a malformed
// body, 422 for a body that does not fit the type).
func ExtractJSON[T any](r *http.Request, deny bool) (T, error) {
	data, err := ExtractJSONBody(r)
	if err != nil {
		var zero T
		return zero, err
	}
	return DecodeJSONBody[T](data, deny)
}

// QueryDefault is implemented by a query type whose serde defaults are not
// the zero values (`#[serde(default = "...")]`); ExtractQuery starts from it.
type QueryDefault[T any] interface {
	DefaultQuery() T
}

// parseFormPairs is `form_urlencoded::parse`: pairs split on `&`, name and
// value on the first `=`, `+` read as a space, percent escapes decoded
// leniently (a malformed escape stays as written, invalid UTF-8 becomes
// U+FFFD). Empty pairs are skipped.
func parseFormPairs(raw string) [][2]string {
	pairs := splitFormPairs(raw)
	for i, pair := range pairs {
		pairs[i] = [2]string{formDecode(pair[0]), formDecode(pair[1])}
	}
	return pairs
}

// splitFormPairs is the pairs of raw, still encoded.
func splitFormPairs(raw string) [][2]string {
	var pairs [][2]string
	for _, part := range strings.Split(raw, "&") {
		if part == "" {
			continue
		}
		name, value, _ := strings.Cut(part, "=")
		pairs = append(pairs, [2]string{name, value})
	}
	return pairs
}

func formDecode(text string) string {
	return strings.ToValidUTF8(formDecodeBytes(text), "�")
}

func formDecodeBytes(text string) string {
	return percentDecode(strings.ReplaceAll(text, "+", " "))
}

// percentDecode decodes `%XX` escapes and leaves anything malformed as it
// is (`percent_encoding::percent_decode_str`).
func percentDecode(text string) string {
	if !strings.Contains(text, "%") {
		return text
	}
	out := make([]byte, 0, len(text))
	for i := 0; i < len(text); i++ {
		if text[i] == '%' && i+2 < len(text) && isHex(text[i+1]) && isHex(text[i+2]) {
			out = append(out, unhex(text[i+1])<<4|unhex(text[i+2]))
			i += 2
			continue
		}
		out = append(out, text[i])
	}
	return string(out)
}

func isHex(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}

func unhex(c byte) byte {
	switch {
	case c >= '0' && c <= '9':
		return c - '0'
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10
	}
	return c - 'A' + 10
}

// ExtractQuery is axum's `Query<T>`: the URL query decoded as
// serde_urlencoded does, refusing an unknown member when deny is set. T is a
// struct (members matched by their `json` names; a field that is not a
// pointer and carries neither `omitempty` nor `serde:"default"` is required) or
// a map[string]string. A repeated key is how serde sees a sequence field only
// when the type is a `Vec<(String, String)>` (see ExtractQueryPairs); on a
// struct it is a duplicate field. A failure is the 400 *Rejection axum
// answers.
func ExtractQuery[T any](r *http.Request, deny bool) (T, error) {
	var value T
	if defaults, ok := any(value).(QueryDefault[T]); ok {
		value = defaults.DefaultQuery()
	}
	pairs := parseFormPairs(r.URL.RawQuery)
	var err error
	if unmarshaler, ok := any(&value).(QueryUnmarshaler); ok {
		err = unmarshaler.UnmarshalQuery(pairs)
	} else {
		err = decodeQuery(reflect.ValueOf(&value).Elem(), pairs, deny)
	}
	if err != nil {
		return value, &Rejection{Status: http.StatusBadRequest, Message: "Failed to deserialize query string: " + err.Error()}
	}
	return value, nil
}

// queryMemberError is an error serde met while it read the member named
// name, its key or its value, as axum reports it: axum decodes a query
// through serde_path_to_error, which puts the path to the member before the
// message ("limit: invalid digit found in string"). An error about the
// whole query, a missing or a repeated member, has no path.
func queryMemberError(name string, err error) error {
	return fmt.Errorf("%s: %w", name, err)
}

// QueryUnmarshaler is implemented by a query type whose Rust `Deserialize` is
// written by hand (TranscriptQuery): ExtractQuery hands it the query pairs.
type QueryUnmarshaler interface {
	UnmarshalQuery(pairs [][2]string) error
}

type queryField struct {
	name     string
	index    int
	optional bool
}

func queryFields(t reflect.Type) []queryField {
	var fields []queryField
	for i := 0; i < t.NumField(); i++ {
		field := t.Field(i)
		if !field.IsExported() {
			continue
		}
		tag, hasTag := field.Tag.Lookup("json")
		name, options, _ := strings.Cut(tag, ",")
		if name == "-" {
			continue
		}
		if !hasTag || name == "" {
			name = field.Name
		}
		optional := field.Type.Kind() == reflect.Pointer ||
			strings.Contains(","+options+",", ",omitempty,") ||
			field.Tag.Get("serde") == "default"
		fields = append(fields, queryField{name: name, index: i, optional: optional})
	}
	return fields
}

func decodeQuery(target reflect.Value, pairs [][2]string, deny bool) error {
	switch target.Kind() {
	case reflect.Map:
		if target.IsNil() {
			target.Set(reflect.MakeMap(target.Type()))
		}
		for _, pair := range pairs {
			target.SetMapIndex(reflect.ValueOf(pair[0]), reflect.ValueOf(pair[1]))
		}
		return nil
	case reflect.Struct:
	default:
		return fmt.Errorf("unsupported query type %s", target.Type())
	}
	fields := queryFields(target.Type())
	seen := map[string]bool{}
	for _, pair := range pairs {
		var field *queryField
		for i := range fields {
			if fields[i].name == pair[0] {
				field = &fields[i]
				break
			}
		}
		if field == nil {
			if deny {
				names := make([]string, len(fields))
				for i, known := range fields {
					names[i] = known.name
				}
				return queryMemberError(pair[0], fmt.Errorf("unknown field `%s`, %s", pair[0], serdejson.Expected(names)))
			}
			continue
		}
		if seen[field.name] {
			return fmt.Errorf("duplicate field `%s`", field.name)
		}
		seen[field.name] = true
		if err := setQueryValue(target.Field(field.index), pair[1]); err != nil {
			return queryMemberError(field.name, err)
		}
	}
	for _, field := range fields {
		if !seen[field.name] && !field.optional {
			return fmt.Errorf("missing field `%s`", field.name)
		}
	}
	return nil
}

func setQueryValue(target reflect.Value, text string) error {
	if target.Kind() == reflect.Pointer {
		element := reflect.New(target.Type().Elem())
		if err := setQueryValue(element.Elem(), text); err != nil {
			return err
		}
		target.Set(element)
		return nil
	}
	if unmarshaler, ok := target.Addr().Interface().(json.Unmarshaler); ok {
		return unmarshaler.UnmarshalJSON([]byte(strconv.Quote(text)))
	}
	switch target.Kind() {
	case reflect.String:
		target.SetString(text)
	case reflect.Bool:
		switch text {
		case "true":
			target.SetBool(true)
		case "false":
			target.SetBool(false)
		default:
			return errors.New("provided string was not `true` or `false`")
		}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		number, err := strconv.ParseInt(text, 10, target.Type().Bits())
		if err != nil {
			return queryNumberError(text, err)
		}
		target.SetInt(number)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		number, err := strconv.ParseUint(text, 10, target.Type().Bits())
		if err != nil {
			return queryNumberError(text, err)
		}
		target.SetUint(number)
	case reflect.Float32, reflect.Float64:
		number, err := strconv.ParseFloat(text, target.Type().Bits())
		if err != nil {
			return errors.New("invalid float literal")
		}
		target.SetFloat(number)
	default:
		return fmt.Errorf("unsupported query field type %s", target.Type())
	}
	return nil
}

// queryNumberError is the text of Rust's `ParseIntError`.
func queryNumberError(text string, err error) error {
	switch {
	case text == "":
		return errors.New("cannot parse integer from empty string")
	case errors.Is(err, strconv.ErrRange):
		if strings.HasPrefix(text, "-") {
			return errors.New("number too small to fit in target type")
		}
		return errors.New("number too large to fit in target type")
	}
	return errors.New("invalid digit found in string")
}

// ExtractQueryPairs is `Query<Vec<(String, String)>>`: every pair in order.
func ExtractQueryPairs(r *http.Request) ([][2]string, error) {
	return parseFormPairs(r.URL.RawQuery), nil
}

// ExtractRawQuery is axum's `RawQuery`: the query string, absent when the URL
// has none.
func ExtractRawQuery(r *http.Request) *string {
	if r.URL.RawQuery == "" && !r.URL.ForceQuery {
		return nil
	}
	query := r.URL.RawQuery
	return &query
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
// optional event name, and data lines. axum writes the fields in the order
// the builder was called; Rust's API events call `id` first (IDFirst), every
// other stream calls `event` first.
type SSEEvent struct {
	ID      string
	Event   string
	Data    string
	IDFirst bool
}

// SSEJSONData is `Event::json_data`: the value as serde_json writes it.
func SSEJSONData(value any) (string, error) {
	data, err := core.SerdeJSON(value)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// encode is the event as axum writes it: `field: value` lines (the data split
// on newlines), then a blank line.
func (e SSEEvent) encode() []byte {
	var out bytes.Buffer
	field := func(name, value string) {
		out.WriteString(name)
		out.WriteString(": ")
		out.WriteString(value)
		out.WriteByte('\n')
	}
	id := func() {
		if e.ID != "" {
			field("id", e.ID)
		}
	}
	event := func() {
		if e.Event != "" {
			field("event", e.Event)
		}
	}
	if e.IDFirst {
		id()
		event()
	} else {
		event()
		id()
	}
	if e.Data != "" {
		for _, line := range strings.Split(e.Data, "\n") {
			field("data", strings.TrimSuffix(line, "\r"))
		}
	}
	out.WriteByte('\n')
	return out.Bytes()
}

// sseKeepAlive is axum's `KeepAlive::default()` message: an empty comment.
const sseKeepAlive = ": \n\n"

// SSEResponse is `Sse::new(stream).keep_alive(KeepAlive::default())`: a
// streaming `text/event-stream` response over events, with a comment line sent
// every keepAliveSeconds seconds when nothing else is (axum's default is 15).
// It ends when events is closed or ctx ends.
func SSEResponse(ctx context.Context, events <-chan SSEEvent, keepAliveSeconds uint64) *Response {
	response := NewResponse(http.StatusOK)
	response.Header.Set("Content-Type", "text/event-stream")
	response.Header.Set("Cache-Control", "no-cache")
	response.Stream = true
	response.Body = newSSEBody(ctx, events, keepAliveSeconds)
	return response
}

// sseBody writes events as the `text/event-stream` wire form, with a
// keep-alive comment while idle.
type sseBody struct {
	ctx       context.Context
	events    <-chan SSEEvent
	keepAlive *time.Timer
	interval  time.Duration
	pending   []byte
}

func newSSEBody(ctx context.Context, events <-chan SSEEvent, keepAliveSeconds uint64) *sseBody {
	interval := time.Duration(keepAliveSeconds) * time.Second
	return &sseBody{ctx: ctx, events: events, keepAlive: time.NewTimer(interval), interval: interval}
}

func (b *sseBody) restartKeepAlive() {
	if !b.keepAlive.Stop() {
		select {
		case <-b.keepAlive.C:
		default:
		}
	}
	b.keepAlive.Reset(b.interval)
}

func (b *sseBody) Read(p []byte) (int, error) {
	for len(b.pending) == 0 {
		select {
		case <-b.ctx.Done():
			return 0, io.EOF
		case event, ok := <-b.events:
			if !ok {
				return 0, io.EOF
			}
			b.pending = event.encode()
			b.restartKeepAlive()
		case <-b.keepAlive.C:
			b.pending = []byte(sseKeepAlive)
			b.keepAlive.Reset(b.interval)
		}
	}
	n := copy(p, b.pending)
	b.pending = b.pending[n:]
	return n, nil
}

func (b *sseBody) Close() error {
	b.keepAlive.Stop()
	return nil
}

// Router is axum's `Router<ServerState>`: routes with their handlers, layered
// with middleware, merged and nested. Layers apply to the routes added before
// the `Layer` call, as axum's `Router::layer` does; the first layer added is
// the innermost. Serve turns the table into an http.Handler; a path that
// matches no route is axum's empty 404, a path with other methods only is a
// 405 with an `allow` header, and both pass through the layers `Layer` added
// (a nested router's own layers cover only its routes, as axum's do).
type Router struct {
	routes []routerRoute
	// fallbackLayers are the layers `Layer` added, which also wrap the 404
	// no route answers (innermost first).
	fallbackLayers []Middleware
}

// routerRoute is one method and path with its handler and the middleware that
// wraps it (innermost first).
type routerRoute struct {
	method     string
	pattern    string
	handler    Handler
	middleware []routerLayer
}

// routerLayer is one layer of a route.
type routerLayer struct {
	middleware Middleware
}

// NewRouter is `Router::new()`.
func NewRouter() *Router { return &Router{} }

// Route adds a handler for method (`GET`, `POST`, `PUT`, `PATCH`, `DELETE`)
// at pattern (`/sessions/{session_id}`, or `/assets/{*path}` for the rest of
// the path). The layers are axum's `MethodRouter::layer`: they wrap this
// handler only, innermost first, and later `Layer` calls wrap them. A GET
// route answers HEAD too, without the body, unless a HEAD route exists.
func (r *Router) Route(method, pattern string, handler Handler, layers ...Middleware) *Router {
	for _, existing := range r.routes {
		if existing.method == method && existing.pattern == pattern {
			panic(fmt.Sprintf("overlapping route: %s %s", method, pattern))
		}
	}
	route := routerRoute{method: method, pattern: pattern, handler: handler}
	for _, layer := range layers {
		route.middleware = append(route.middleware, routerLayer{middleware: layer})
	}
	r.routes = append(r.routes, route)
	return r
}

// Layer wraps every route added so far in the middleware, and the 404 and 405
// answers.
func (r *Router) Layer(middleware Middleware) *Router {
	for i := range r.routes {
		r.routes[i].middleware = append(r.routes[i].middleware, routerLayer{middleware: middleware})
	}
	r.fallbackLayers = append(r.fallbackLayers, middleware)
	return r
}

// RouteLayer is axum's `Router::route_layer`: the middleware wraps every route
// added so far, but only a request whose path matches a route reaches it, so
// an authentication layer does not turn a 404 into a 401. It wraps each
// path's whole method router, the 405 of a method the path does not serve
// included: a request without credentials is refused before it learns which
// methods exist.
func (r *Router) RouteLayer(middleware Middleware) *Router {
	for i := range r.routes {
		r.routes[i].middleware = append(r.routes[i].middleware, routerLayer{middleware: middleware})
	}
	return r
}

// Merge adds the other router's routes (with the layers they already carry).
func (r *Router) Merge(other *Router) *Router {
	for _, route := range other.routes {
		for _, existing := range r.routes {
			if existing.method == route.method && existing.pattern == route.pattern {
				panic(fmt.Sprintf("overlapping route: %s %s", route.method, route.pattern))
			}
		}
		r.routes = append(r.routes, route)
	}
	return r
}

// Nest adds the other router's routes under prefix. The other router's own
// fallback is dropped, so an unknown path under the prefix is the outer
// router's 404, as axum's `nest` leaves it.
func (r *Router) Nest(prefix string, other *Router) *Router {
	if prefix == "" || prefix == "/" {
		panic("nesting at the root is not supported; use Merge")
	}
	for _, route := range other.routes {
		route.pattern = strings.TrimSuffix(prefix, "/") + route.pattern
		r.routes = append(r.routes, route)
	}
	return r
}

type segmentKind int

const (
	segmentLiteral segmentKind = iota
	segmentParam
	segmentCatchAll
)

type segment struct {
	kind segmentKind
	text string
}

// parsePattern splits an axum path into segments: a literal, `{name}` (one
// non-empty segment) or `{*name}` (the non-empty rest of the path).
func parsePattern(pattern string) []segment {
	if !strings.HasPrefix(pattern, "/") {
		panic("route path must start with /: " + pattern)
	}
	parts := strings.Split(pattern[1:], "/")
	segments := make([]segment, len(parts))
	for i, part := range parts {
		switch {
		case strings.HasPrefix(part, "{*") && strings.HasSuffix(part, "}"):
			if i != len(parts)-1 {
				panic("a catch-all must end the path: " + pattern)
			}
			segments[i] = segment{kind: segmentCatchAll, text: part[2 : len(part)-1]}
		case strings.HasPrefix(part, "{") && strings.HasSuffix(part, "}"):
			segments[i] = segment{kind: segmentParam, text: part[1 : len(part)-1]}
		case strings.ContainsAny(part, "{}"):
			panic("a parameter must fill its segment: " + pattern)
		default:
			segments[i] = segment{kind: segmentLiteral, text: part}
		}
	}
	return segments
}

// routeGroup is every route one path shape serves, by method.
type routeGroup struct {
	pattern string
	// names are the parameter names in path order.
	names  []string
	routes []*routerRoute
}

// matchNode is one segment of the matcher: literal children first, then a
// parameter, then a catch-all, with backtracking, as matchit does. A
// parameter's name belongs to the route, not the node, so two routes may name
// the same position differently.
type matchNode struct {
	literals map[string]*matchNode
	param    *matchNode
	catchAll *routeGroup
	group    *routeGroup
}

func (n *matchNode) insert(segments []segment, group *routeGroup) {
	node := n
	for i, seg := range segments {
		switch seg.kind {
		case segmentLiteral:
			if node.literals == nil {
				node.literals = map[string]*matchNode{}
			}
			child := node.literals[seg.text]
			if child == nil {
				child = &matchNode{}
				node.literals[seg.text] = child
			}
			node = child
		case segmentParam:
			if node.param == nil {
				node.param = &matchNode{}
			}
			node = node.param
		case segmentCatchAll:
			if node.catchAll != nil {
				panic("conflicting catch-all route: " + group.pattern)
			}
			node.catchAll = group
			return
		}
		if i == len(segments)-1 {
			if node.group != nil {
				panic("conflicting route: " + group.pattern)
			}
			node.group = group
		}
	}
}

// find matches the raw path segments; the values are the raw parameter values
// in path order.
func (n *matchNode) find(segments []string, values []string) (*routeGroup, []string) {
	if len(segments) == 0 {
		if n.group != nil {
			return n.group, values
		}
		return nil, nil
	}
	if child := n.literals[segments[0]]; child != nil {
		if group, found := child.find(segments[1:], values); group != nil {
			return group, found
		}
	}
	if n.param != nil && segments[0] != "" {
		if group, found := n.param.find(segments[1:], append(values[:len(values):len(values)], segments[0])); group != nil {
			return group, found
		}
	}
	if n.catchAll != nil {
		if rest := strings.Join(segments, "/"); rest != "" {
			return n.catchAll, append(values[:len(values):len(values)], rest)
		}
	}
	return nil, nil
}

// routerHandler is a Router with its state: the http.Handler Serve returns.
type routerHandler struct {
	state          *serverState
	root           *matchNode
	fallbackLayers []Middleware
}

// Serve is `Router::with_state(state)` as an http.Handler: it runs the layers
// and the handler and writes the Response (ErrorResponse for an error).
func (r *Router) Serve(state *serverState) http.Handler {
	handler := &routerHandler{state: state, root: &matchNode{}, fallbackLayers: append([]Middleware(nil), r.fallbackLayers...)}
	groups := map[string]*routeGroup{}
	for i := range r.routes {
		route := &r.routes[i]
		group := groups[route.pattern]
		if group == nil {
			segments := parsePattern(route.pattern)
			group = &routeGroup{pattern: route.pattern}
			for _, seg := range segments {
				if seg.kind != segmentLiteral {
					group.names = append(group.names, seg.text)
				}
			}
			groups[route.pattern] = group
			handler.root.insert(segments, group)
		}
		group.routes = append(group.routes, route)
	}
	return handler
}

// allowHeader is the `allow` header of a 405: the methods the path serves, a
// GET route also serving HEAD, in registration order.
func (g *routeGroup) allowHeader() string {
	var methods []string
	add := func(method string) {
		for _, existing := range methods {
			if existing == method {
				return
			}
		}
		methods = append(methods, method)
	}
	for _, route := range g.routes {
		add(route.method)
		if route.method == http.MethodGet {
			add(http.MethodHead)
		}
	}
	return strings.Join(methods, ",")
}

// route is the route that answers method, if any, and whether it answers a
// HEAD request through the GET route (the body is then dropped).
func (g *routeGroup) route(method string) (*routerRoute, bool) {
	for _, route := range g.routes {
		if route.method == method {
			return route, false
		}
	}
	if method == http.MethodHead {
		for _, route := range g.routes {
			if route.method == http.MethodGet {
				return route, true
			}
		}
	}
	return nil, false
}

// runChain runs layers (innermost first) around final. Every layer boundary
// turns an error into a response, as axum's `from_fn` layers do.
func (h *routerHandler) runChain(r *http.Request, layers []Middleware, final func(r *http.Request) (*Response, error)) *Response {
	// r is the request the failing layer or handler saw, so a failure logs the
	// request context the layers outside it recorded.
	respond := func(r *http.Request, response *Response, err error) *Response {
		if err != nil {
			return ErrorResponse(r.Context(), err)
		}
		if response == nil {
			return ErrorResponse(r.Context(), errors.New("handler returned no response"))
		}
		return response
	}
	next := Next(func(r *http.Request) *Response {
		response, err := final(r)
		return respond(r, response, err)
	})
	for _, layer := range layers {
		inner := next
		layer := layer
		next = func(r *http.Request) *Response {
			response, err := layer(h.state, r, inner)
			return respond(r, response, err)
		}
	}
	return next(r)
}

func routeLayers(layers []routerLayer) []Middleware {
	out := make([]Middleware, len(layers))
	for i, layer := range layers {
		out[i] = layer.middleware
	}
	return out
}

// ServeHTTP matches the request path (raw, as axum matches it), runs the
// route's layers and handler, and writes the response.
func (h *routerHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.EscapedPath()
	var segments []string
	if strings.HasPrefix(path, "/") {
		segments = strings.Split(path[1:], "/")
	}
	group, values := h.root.find(segments, nil)
	var response *Response
	if group == nil {
		response = h.runChain(r, h.fallbackLayers, func(*http.Request) (*Response, error) {
			return StatusResponse(http.StatusNotFound), nil
		})
	} else if route, head := group.route(r.Method); route == nil {
		response = h.runChain(r, routeLayers(group.routes[0].middleware), func(*http.Request) (*Response, error) {
			return StatusResponse(http.StatusMethodNotAllowed), nil
		})
		// axum's method router names the path's methods on whatever answers
		// a method it does not serve, a layer's refusal as much as the 405.
		if response.Header.Get("Allow") == "" {
			response.Header.Set("Allow", group.allowHeader())
		}
	} else {
		request, invalid := h.withPathValues(r, group, values)
		response = h.runChain(request, routeLayers(route.middleware), func(request *http.Request) (*Response, error) {
			if invalid != nil {
				return nil, invalid
			}
			return route.handler(request.Context(), h.state, request)
		})
		if head && response.Body != nil {
			// The answer to HEAD keeps the length of the body it leaves out.
			if sized, ok := response.Body.(interface{ Len() int }); ok && response.Header.Get("Content-Length") == "" {
				response.Header.Set("Content-Length", strconv.Itoa(sized.Len()))
			}
			response.Body.Close()
			response.Body = nil
		}
	}
	response.Send(w)
}

// withPathValues stores the percent-decoded parameters for r.PathValue. A
// value that is not UTF-8 once decoded is axum's 400, answered where the
// `Path` extractor runs, inside the layers.
func (h *routerHandler) withPathValues(r *http.Request, group *routeGroup, values []string) (*http.Request, error) {
	request := r.WithContext(r.Context())
	var invalid error
	for i, name := range group.names {
		if i >= len(values) {
			break
		}
		decoded := percentDecode(values[i])
		if !utf8.ValidString(decoded) && invalid == nil {
			invalid = &Rejection{Status: http.StatusBadRequest, Message: "Invalid URL: Invalid UTF-8 in `" + name + "`"}
		}
		request.SetPathValue(name, decoded)
	}
	return request, invalid
}

// compressionLayer is tower-http's `CompressionLayer` at its fastest level,
// with gzip and brotli: the response body is compressed for a client that
// accepts it, unless it is already encoded, is a range, is smaller than 32
// bytes, an image other than SVG, gRPC or an event stream. `Vary:
// accept-encoding` is added to every response that could be compressed.
func compressionLayer(_ *serverState, r *http.Request, next Next) (*Response, error) {
	encoding := preferredEncoding(r.Header.Values("Accept-Encoding"))
	response := next(r)
	if !shouldCompress(response) {
		return response, nil
	}
	if !varyAcceptsEncoding(response.Header) {
		response.Header.Add("Vary", "accept-encoding")
	}
	if encoding == "" || encoding == "identity" {
		return response, nil
	}
	response.Header.Del("Content-Length")
	response.Header.Set("Content-Encoding", encoding)
	response.Body = compressBody(response.Body, encoding, response.Stream)
	return response, nil
}

func varyAcceptsEncoding(header http.Header) bool {
	for _, value := range header.Values("Vary") {
		if strings.Contains(strings.ToLower(value), "accept-encoding") {
			return true
		}
	}
	return false
}

// preferredEncoding is tower-http's choice from `Accept-Encoding`: the
// highest quality among gzip, br and identity, the later of gzip < br <
// identity winning a tie; "" when none is acceptable.
func preferredEncoding(values []string) string {
	best, bestQuality, bestRank := "", -1, -1
	for _, value := range values {
		for _, part := range strings.Split(value, ",") {
			name, params, _ := strings.Cut(strings.TrimSpace(part), ";")
			name = strings.ToLower(strings.TrimSpace(name))
			rank := -1
			switch name {
			case "gzip":
				rank = 0
			case "br":
				rank = 1
			case "identity":
				rank = 2
			}
			if rank < 0 {
				continue
			}
			quality := 1000
			if q, ok := strings.CutPrefix(strings.ToLower(strings.TrimSpace(params)), "q="); ok {
				parsed, err := strconv.ParseFloat(strings.TrimSpace(q), 64)
				if err != nil || parsed < 0 || parsed > 1 {
					continue
				}
				quality = int(float64(parsed*1000) + 0.5)
			}
			if quality == 0 {
				continue
			}
			if quality > bestQuality || quality == bestQuality && rank > bestRank {
				best, bestQuality, bestRank = name, quality, rank
			}
		}
	}
	return best
}

// shouldCompress is tower-http's default predicate (a body of at least 32
// bytes, not gRPC, an event stream or an image other than SVG) and its
// refusal of a response that already has an encoding or is a range.
func shouldCompress(response *Response) bool {
	if response.Header.Get("Content-Encoding") != "" || response.Header.Get("Content-Range") != "" {
		return false
	}
	contentType := response.Header.Get("Content-Type")
	switch {
	case strings.HasPrefix(contentType, "application/grpc"),
		strings.HasPrefix(contentType, "text/event-stream"),
		strings.HasPrefix(contentType, "image/") && !strings.HasPrefix(contentType, "image/svg+xml"):
		return false
	}
	size := int64(-1)
	switch body := response.Body.(type) {
	case nil:
		size = 0
	case interface{ Len() int }:
		size = int64(body.Len())
	default:
		if length, err := strconv.ParseInt(response.Header.Get("Content-Length"), 10, 64); err == nil {
			size = length
		}
	}
	return size < 0 || size >= 32
}

// compressedBody compresses a body as it is read: a goroutine copies the
// source through the encoder into a pipe, flushing after every read of a
// stream so an event reaches the client when it is produced.
type compressedBody struct {
	reader *io.PipeReader
	source io.ReadCloser
	once   sync.Once
}

func (b *compressedBody) Read(p []byte) (int, error) { return b.reader.Read(p) }

func (b *compressedBody) closeSource() { b.once.Do(func() { b.source.Close() }) }

func (b *compressedBody) Close() error {
	err := b.reader.Close()
	b.closeSource()
	return err
}

func compressBody(source io.ReadCloser, encoding string, flushEachRead bool) io.ReadCloser {
	if source == nil {
		source = io.NopCloser(bytes.NewReader(nil))
	}
	reader, writer := io.Pipe()
	body := &compressedBody{reader: reader, source: source}
	go func() {
		var encoder interface {
			io.WriteCloser
			Flush() error
		}
		if encoding == "gzip" {
			encoder, _ = gzip.NewWriterLevel(writer, gzip.BestSpeed)
		} else {
			encoder = brotli.NewWriterLevel(writer, 0)
		}
		buffer := make([]byte, 32*1024)
		err := func() error {
			for {
				n, readErr := source.Read(buffer)
				if n > 0 {
					if _, err := encoder.Write(buffer[:n]); err != nil {
						return err
					}
					if flushEachRead {
						if err := encoder.Flush(); err != nil {
							return err
						}
					}
				}
				if readErr == io.EOF {
					return nil
				}
				if readErr != nil {
					return readErr
				}
			}
		}()
		// A source that failed leaves the compressed stream unfinished: closing
		// the encoder would write the end of stream, and a client would take a
		// truncated download for a complete one (#1544).
		if err == nil {
			err = encoder.Close()
		}
		body.closeSource()
		writer.CloseWithError(err)
	}()
	return body
}
