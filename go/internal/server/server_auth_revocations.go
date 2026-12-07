// Port of mj-server/src/server/auth/revocations.rs.

package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"sync"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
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
// set). A file that cannot be read or decoded fails the load, so the server
// does not start with logouts forgotten.
func loadViewerRevocations(path string) (*viewerRevocations, error) {
	entries := map[string]uint64{}
	data, err := os.ReadFile(path)
	switch {
	case err == nil:
		decoded, decodeErr := decodeRevocations(data)
		if decodeErr != nil {
			return nil, fmt.Errorf("decode viewer revocations: %w", decodeErr)
		}
		entries = decoded
	case errors.Is(err, fs.ErrNotExist):
	default:
		return nil, fmt.Errorf("read viewer revocations: %w", err)
	}
	now := nowUnix()
	for viewer, expiry := range entries {
		if expiry <= now {
			delete(entries, viewer)
		}
	}
	return &viewerRevocations{entries: entries, path: &path}, nil
}

// decodeRevocations reads a `BTreeMap<String, u64>`: an object whose values
// are all unsigned integers (serde refuses `null` for either).
func decodeRevocations(data []byte) (map[string]uint64, error) {
	if bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
		return nil, errors.New("invalid type: null, expected a map")
	}
	var raw map[string]*uint64
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, err
	}
	entries := make(map[string]uint64, len(raw))
	for viewer, expiry := range raw {
		if expiry == nil {
			return nil, errors.New("invalid type: null, expected u64")
		}
		entries[viewer] = *expiry
	}
	return entries, nil
}

func (r *viewerRevocations) contains(viewer string, now uint64) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	expiry, ok := r.entries[viewer]
	return ok && expiry > now
}

// revoke records a logout. Call it from blocking work. Failed persistence
// still revokes in this process.
func (r *viewerRevocations) revoke(viewer string, minimumExpiry uint64, renewalTTL time.Duration) error {
	r.writer.Lock()
	defer r.writer.Unlock()
	snapshot := func() map[string]uint64 {
		now := nowUnix()
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.entries == nil {
			r.entries = map[string]uint64{}
		}
		for other, expiry := range r.entries {
			if expiry <= now {
				delete(r.entries, other)
			}
		}
		until := r.entries[viewer]
		until = max(until, minimumExpiry)
		renewed := now + uint64(renewalTTL/time.Second)
		if renewed < now {
			renewed = math.MaxUint64
		}
		r.entries[viewer] = max(until, renewed)
		clone := make(map[string]uint64, len(r.entries))
		for other, expiry := range r.entries {
			clone[other] = expiry
		}
		return clone
	}()
	if r.path != nil {
		encoded, err := core.SerdeJSON(snapshot)
		if err != nil {
			return err
		}
		if err := core.AtomicWrite(*r.path, encoded); err != nil {
			return fmt.Errorf("persist viewer revocation: %w", err)
		}
	}
	return nil
}
