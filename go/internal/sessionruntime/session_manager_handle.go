// Port of mj-session-runtime/src/session_manager/handle.rs (only the type a
// dashboard holds so far).

package sessionruntime

import "github.com/BrokkAi/mjolnir/go/internal/core"

// FinalSyncReceipt is what a final live sync reports: the mirror generation it
// published, the worker's fields ordinal and when the publication happened.
// SyncExclusion is the project-memory sync slot the sync held; the receipt's
// holder releases it (Rust's Drop of the guard), so no turn sync or checkpoint
// capture runs between the sync and what the receipt gates.
type FinalSyncReceipt struct {
	SyncExclusion       *core.ProjectMemorySyncGuard
	Generation          int64
	WorkerFieldsOrdinal uint64
	PublishedAtMs       int64
}

// SessionManagerControl is the cloneable command side of a session manager:
// its recovery gate, credential wakes, model policies, CPU table, command
// channel and launch registrations. The fields arrive with the session
// manager port.
type SessionManagerControl struct{}
