// Port of mj-session-runtime/src/lib.rs.

// Package sessionruntime is the daemon's side of a running session
// (mj-session-runtime): the actors that hold each session's relay connection
// and project its events (`session_manager`), the relay client and credential
// sync (`worker_client`), worker recovery, and the checkpoint transfers and
// GitHub credentials those need.
//
// It builds on worker staging, worker launch and the store, and executes the
// recovery plans of `sessiontypes`. The controller's lifecycle operations use
// it; it does not know them.
//
// Rust re-exports several modules of other crates under their old paths
// (`claude_login`, `database`, `targets` and so on); Go imports the owning
// packages directly. The wait types the API answers with (wait_policy.go)
// were declared first, for the `mj` CLI; mj-server re-exports them (`pub use
// mj_session_runtime::wait_policy::*`) and Go imports this package directly.
//
// Concurrency in this package follows one rule: one goroutine owns each piece
// of state and everything else asks it through a command channel. The
// session manager task owns the actor table; each session actor owns its
// relay connection, view and lease state; the credential coordinator task
// owns the renewal tasks. See runtime_support.go for the channel types.
package sessionruntime
