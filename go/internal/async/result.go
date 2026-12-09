// Package async holds the Go versions of the tokio channel, lock and task
// idioms the Rust source uses (oneshot, mpsc and watch channels, JoinSet,
// OnceLock, OnceCell, Mutex, RwLock, Notify, Semaphore, CancellationToken).
// It has no Rust counterpart: the ported files use these types where the Rust
// source names the tokio ones, so every body reads the same semantics.
//
// The package is a leaf: it imports only the standard library, so any package
// can share these types without importing the session runtime or core.
//
// Ownership rules the bodies follow (AGENTS.md "Concurrency"): one goroutine
// owns each piece of state and everything else asks it through a command
// channel; no state is shared through locks except the explicit
// `Arc<Mutex<..>>` fields of the Rust source, which become a Mutex[T] next to
// the data they guard.
package async

// Result is Rust's `Result<T>` where it travels through a channel: the value
// or the error that stands for the failure.
type Result[T any] struct {
	Value T
	Err   error
}
