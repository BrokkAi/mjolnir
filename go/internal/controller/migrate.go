// Port of mj-controller/src/migrate/mod.rs.

// Controller host migration support.

package controller

import (
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// Capture legacy identities from the final fenced source snapshot.
func CaptureFencedPinnedMemoryKeys(sourceDbPath string, expectedFence *store.StoreFenceRecord, config *core.Config) (map[string]string, error) {
	panic("unported: mj-controller/src/migrate/mod.rs capture_fenced_pinned_memory_keys")
}
