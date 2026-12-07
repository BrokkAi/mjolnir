// Port of mj-review-host/src/review_host.rs.

// Where turn review actually runs.
//
// The review driver is a pure state machine (`mj_core::review::driver`); this
// is the process that feeds it. It lives in the controller daemon, which is
// the one process that owns every session whether or not anyone is watching:
// it pumps each session's relay every 150 ms, it is the only SQLite writer,
// and it hosts the phone server. That is why review lives here and not in a
// UI. A review started from the terminal survives the terminal closing; a
// session driven only from a phone is reviewed on the same terms; a session
// nobody is attached to is reviewed too.
//
// Every surface is a projection: the terminal and the phone both render
// client.RuntimeReviewView and both resolve a review by asking the host.
// Neither owns any part of the review.
//
// Shape: one task owns all review state and processes HostEvents in order.
// Everything slow -- capturing a delta, registering a child, starting its
// worker -- happens in a spawned task that sends its result back as another
// event. Nothing here holds a lock across an await, and no two reviews can
// interleave their state.
//
// Rust re-exports `ReviewerQuestion`, `RuntimeReviewView`, `VerdictKind` and
// `VerdictView` from mj-client here; Go uses the client package's.

package reviewhost

import (
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// StartRefusal is why a review could not start: a sentence for a person. It
// is an error; every error a Go function returns where Rust's is a
// StartRefusal is a StartRefusal value.
type StartRefusal string

// Error is Rust's Display.
func (r StartRefusal) Error() string { return string(r) }

// ReviewConfigSource reads the current per-session review configuration
// without blocking the host.
type ReviewConfigSource func(sessionID string) core.ReviewConfig
