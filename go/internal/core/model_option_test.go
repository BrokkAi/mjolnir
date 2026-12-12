// Go-only helper for the ported protocol models (no Rust counterpart).

package core

// modelOpt is Rust's Option<T> for a comparable T: a state that holds one is
// still a comparable value, so the checker can identify it by value.
type modelOpt[T comparable] struct {
	v  T
	ok bool
}

func modelSome[T comparable](v T) modelOpt[T] { return modelOpt[T]{v: v, ok: true} }
