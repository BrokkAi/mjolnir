// Port of brokk-sessionwiki 0.34.30 src/index.rs `sync` and `sync_bounded`:
// the entry points that choose the registered adapters and call sync_with.

package brokksessionwiki

import "github.com/BrokkAi/mjolnir/go/internal/store"

// Sync brings the index up to date with what is on disk, for one tool or
// (nil) every registered adapter.
func Sync(conn *store.Connection, onlyTool *string) error {
	return SyncBounded(conn, onlyTool, nil)
}

// SyncBounded limits newly discovered sessions to those modified at or after
// since, while refreshing changed sessions already in the index and identified
// Codex moves. Deletion reconciliation still sees every file, so it never
// archives a live session.
func SyncBounded(conn *store.Connection, onlyTool *string, since *int64) error {
	var adapters []Adapter
	if onlyTool != nil {
		adapters = Named(*onlyTool)
	} else {
		adapters = All()
	}
	return SyncWith(conn, adapters, since)
}
