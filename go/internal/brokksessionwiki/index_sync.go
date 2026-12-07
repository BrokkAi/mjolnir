// Port of brokk-sessionwiki 0.34.30 src/index.rs (the sync half: index_one,
// restore_unchanged, fold_moved_copy, sync_with_progress, archive_or_prune,
// archive_session), src/index/path_keys.rs and src/index/shared_store.rs.

package brokksessionwiki

import (
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// SyncProgress is one progress report of a sync pass.
type SyncProgress struct {
	Tool     string
	Adapter  int
	Adapters int
	Done     int
	// Total is nil while the adapter's session count is unknown.
	Total *int
}

// SyncWith indexes the sessions of an explicit adapter list. When since is
// non-nil only sessions modified at or after that epoch second are parsed.
func SyncWith(conn *store.Connection, adapters []Adapter, since *int64) error {
	return SyncWithProgress(conn, adapters, since, func(*SyncProgress) {})
}

// SyncWithProgress is SyncWith, reporting progress to onProgress.
func SyncWithProgress(conn *store.Connection, adapters []Adapter, since *int64, onProgress func(*SyncProgress)) error {
	panic("unported: brokk-sessionwiki src/index.rs sync_with_progress")
}
