// Port of mj-controller/src/lib.rs.

// Package controller is Mjolnir's controller (mj-controller): provisioning,
// session management, storage, and the host-side services that the daemon
// in `mj-daemon` drives.
//
// Rust's lib.rs re-exports modules of other crates under their old paths
// (`claude_usage`, `database`, `targets`, `session_manager`, `worker_client`,
// `profile_catalog`, `compaction`, `import`, `sessionwiki`, `quota`, ...);
// Go imports the owning packages directly (accounts, store, targets,
// sessionruntime, profilecatalog, mjimport, sessionwiki, workerlaunch,
// core). The same holds for what `controller.rs` re-exports
// (`cache_host`, `mbx`, `worker_binary`, `github_app`, `readiness`, ...).
//
// Go-only support for the Rust lock and notification idioms is in
// runtime_support.go; channels, one-shots, watches and join sets come from
// sessionruntime and core. The Rust `#[cfg(test)]` modules are not ported
// here (see the unit report); the `test_support` and `test_fixtures` modules
// that mj-daemon's tests reach through the `test-support` feature are.
package controller
