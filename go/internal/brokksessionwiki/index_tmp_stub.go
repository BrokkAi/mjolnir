// Placeholder until index_sync.go defines deleteSessionMsgs (Rust
// `delete_session_msgs`): delete this file when it does.

package brokksessionwiki

import "github.com/BrokkAi/mjolnir/go/internal/store"

func deleteSessionMsgs(conn store.Queryer, sessionID string) error {
	panic("unported: brokk-sessionwiki src/index.rs delete_session_msgs")
}
