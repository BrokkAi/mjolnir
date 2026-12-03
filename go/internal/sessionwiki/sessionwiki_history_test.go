// Test-only items of mj-sessionwiki/src/sessionwiki/history.rs (#[cfg(test)]
// in Rust since 1096adabc). The module's tests are not ported yet.

package sessionwiki

import (
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// historyQueryInWith is Rust's `query_in_with`: one request against an open
// index.
func historyQueryInWith(conn store.Queryer, request *core.HistoryRequest, ownership *topLevelSnapshot, cache *mjimport.NativeScanCache) (any, error) {
	panic("unported: mj-sessionwiki/src/sessionwiki/history.rs query_in_with")
}
