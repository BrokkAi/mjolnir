// Port of brokk-sessionwiki 0.34.30 src/index.rs `sync` and `sync_bounded`:
// the entry points that choose the registered adapters and call sync_with.

package brokksessionwiki

import "github.com/BrokkAi/mjolnir/go/internal/store"

// Sync brings the index up to date with what is on disk, for one tool or
// (nil) every registered adapter.
func Sync(conn *store.Connection, onlyTool *string) error {
	return SyncBounded(conn, onlyTool, nil)
}

// SyncBounded is Sync, but when since is set, only files/sessions modified at
// or after that epoch second are (re)parsed - a bounded FRESHNESS top-up for
// the MCP path, so `recent_sessions` picks up a just-started sibling without
// paying the full-corpus re-parse (the 46GB-codex trap). Deletion
// reconciliation still sees every file, so a bounded run never archives a
// live session; older changed files are simply left for the next full Sync.
func SyncBounded(conn *store.Connection, onlyTool *string, since *int64) error {
	var adapters []Adapter
	if onlyTool != nil {
		adapters = Named(*onlyTool)
	} else {
		adapters = All()
	}
	return SyncWith(conn, adapters, since)
}
