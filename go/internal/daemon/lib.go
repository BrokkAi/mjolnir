// Port of mj-daemon/src/lib.rs.

// Package daemon is Mjolnir's daemon (mj-daemon): the control-plane process
// (`mj daemon-run`), its HTTP API and web viewer, and the daemon-owned
// services built on the controller.
//
// Rust's lib.rs re-exports `mj_server::server` as `crate::server`, and
// `review_host.rs` re-exports `mj_review_host::review_host::*`; Go imports
// the owning packages (server, reviewhost) directly. Go-only lock,
// notification, channel, one-shot, watch and join-set helpers are in package
// async.
// The Rust `#[cfg(test)]` modules are not ported here (see the unit
// report).
package daemon
