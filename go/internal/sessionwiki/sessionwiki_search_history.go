// Port of mj-sessionwiki/src/sessionwiki/search_history.rs.
//
// Unified FTS history search. Coordinates always come from indexed_messages.

package sessionwiki

import (
	"github.com/BrokkAi/mjolnir/go/internal/brokksessionwiki"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// searchHistoryParams is one search_history request.
type searchHistoryParams struct {
	query           string
	sessionIDs      []string
	role            *string
	order           *string
	limit           int
	contextMessages int
	maxChars        int
	cursor          *string
}

// defaultSearchHistoryParams is Rust's `Default` for SearchHistoryParams.
func defaultSearchHistoryParams() searchHistoryParams {
	return searchHistoryParams{
		sessionIDs: []string{},
		limit:      20,
		maxChars:   16_000,
	}
}

type searchHistoryFileMeta struct {
	row brokksessionwiki.SessionRow
}

// recency is the newest-first key. Live updates only raise `ended`, which
// moves a session toward the front, never back past a cursor already issued.
func (m *searchHistoryFileMeta) recency() string {
	panic("unported: mj-sessionwiki/src/sessionwiki/search_history.rs FileMeta::recency")
}

// age is the oldest-first key. `started` never changes, so a live `ended`
// update cannot move an already returned session past a cursor.
func (m *searchHistoryFileMeta) age() string {
	panic("unported: mj-sessionwiki/src/sessionwiki/search_history.rs FileMeta::age")
}

func (m *searchHistoryFileMeta) orderKey(newest bool) string {
	panic("unported: mj-sessionwiki/src/sessionwiki/search_history.rs FileMeta::order_key")
}

// searchHistoryEncode is the unpadded base64url form of the opaque history
// cursor. Kept local: this format belongs only to the cursor.
func searchHistoryEncode(bytes []byte) string {
	panic("unported: mj-sessionwiki/src/sessionwiki/search_history.rs encode")
}

func searchHistoryDecode(text string) ([]byte, error) {
	panic("unported: mj-sessionwiki/src/sessionwiki/search_history.rs decode")
}

func searchHistoryFinish(value any, unresolved []any, visibility *queryVisibility) any {
	panic("unported: mj-sessionwiki/src/sessionwiki/search_history.rs finish")
}

// searchHistoryMatching runs one match with FTS always the outer loop,
// including scoped diagnostic probes. scope nil searches every session;
// accept returning false stops the scan.
func searchHistoryMatching(conn store.Queryer, fts string, scope []string, role *string, accept func(messageID int64, sessionID string) bool) error {
	panic("unported: mj-sessionwiki/src/sessionwiki/search_history.rs matching")
}

func searchHistoryExcerptValue(message *indexedMessage, offset, budget int) any {
	panic("unported: mj-sessionwiki/src/sessionwiki/search_history.rs excerpt_value")
}

// searchHistoryExecute is Rust's `search_history::execute`.
func searchHistoryExecute(conn store.Queryer, params *searchHistoryParams, callerSessionID *string, visibility *queryVisibility) (any, error) {
	panic("unported: mj-sessionwiki/src/sessionwiki/search_history.rs execute")
}
