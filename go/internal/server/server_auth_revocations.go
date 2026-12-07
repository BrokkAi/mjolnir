// Port of mj-server/src/server/auth/revocations.rs.

package server

import (
	"sync"
	"time"
)

// viewerRevocations are the durable logout records. Reads only take the cache
// lock; disk writes run on a blocking worker. The zero value is an empty set
// with no file (Rust's Default).
type viewerRevocations struct {
	// mu guards entries: viewer id to the expiry of its revocation.
	mu      sync.Mutex
	entries map[string]uint64
	// writer serializes the file writes.
	writer sync.Mutex
	path   *string
}

// loadViewerRevocations reads the revocation file (a missing file is an empty
// set).
func loadViewerRevocations(path string) (*viewerRevocations, error) {
	panic("unported: mj-server/src/server/auth/revocations.rs ViewerRevocations::load")
}

func (r *viewerRevocations) contains(viewer string, now uint64) bool {
	panic("unported: mj-server/src/server/auth/revocations.rs ViewerRevocations::contains")
}

// revoke records a logout. Call it from blocking work. Failed persistence
// still revokes in this process.
func (r *viewerRevocations) revoke(viewer string, minimumExpiry uint64, renewalTTL time.Duration) error {
	panic("unported: mj-server/src/server/auth/revocations.rs ViewerRevocations::revoke")
}
