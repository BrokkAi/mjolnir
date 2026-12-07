// Port of mj-review-host/src/lib.rs.

// Package reviewhost is where turn review runs: the host that feeds the
// review driver, its state, and the environment interface it reviews
// through (mj-review-host's `review_host`).
//
// It builds on the session runtime and the store. The daemon supplies the
// production environment, which reads the daemon's own state; the host does
// not know the daemon.
//
// Rust re-exports several items of other crates under this crate's paths
// (`RuntimeReviewView`, `ReviewerQuestion`, `VerdictKind` and `VerdictView`
// of mj-client, `preempted_by_lifecycle` of mj-accounts, and the test-only
// `partial_review_events` of mj-store); Go imports the owning packages
// directly. The crate's `enable_test_fixtures_on_startup!` belongs to this
// package's tests (core.EnableTestFixtures in an init function).
//
// Concurrency follows the Rust design: one goroutine, the host loop, owns all
// review state (HostState) and processes HostEvents in order; everything slow
// (capturing a delta, registering a child, starting its worker) happens in a
// spawned goroutine that sends its result back as another event. Nothing here
// holds a lock across a blocking call, and no two reviews interleave their
// state. A second goroutine, the persistence loop, owns the ordered lane of
// durable writes. See runtime_support.go for the Go stand-ins of the tokio
// idioms the source uses.
package reviewhost
