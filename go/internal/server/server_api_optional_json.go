// Port of axum 0.8's `OptionalFromRequest for Json<T>`, which Rust's
// `Option<Json<T>>` handler arguments read through (sessions.rs `resume`,
// turns.rs `suspend` and `destroy`).

package server

import "net/http"

// ExtractOptionalJSON is axum's `Option<Json<T>>`: a request with no
// Content-Type header has no body to read (nil, whatever the body holds); one
// with a JSON content type is decoded as ExtractJSON does; one with any other
// content type is the 415 refusal `Json<T>` makes.
func ExtractOptionalJSON[T any](r *http.Request, deny bool) (*T, error) {
	if len(r.Header.Values("Content-Type")) == 0 {
		return nil, nil
	}
	value, err := ExtractJSON[T](r, deny)
	if err != nil {
		return nil, err
	}
	return &value, nil
}
