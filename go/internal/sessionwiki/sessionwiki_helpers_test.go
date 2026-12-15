// Helpers of the tests module of mj-sessionwiki/src/sessionwiki.rs that
// tests of several Rust modules share (wiki_session_for_test,
// query_rows_for_test, query_rows_with_snapshot_for_test).

package sessionwiki

import (
	"context"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport"
)

func wikiSessionForTest(wikiID string, knownSessions map[string]struct{}) (*client.WikiSessionInfo, error) {
	connection, err := openReadonly()
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	return wikiSessionFrom(connection, wikiID, sessionMembership(knownSessions), &topLevelSnapshot{}, mjimport.NewNativeScanCache())
}

func queryRowsForTest(query string, limit int, includeToolMatches bool) ([]client.WikiRow, error) {
	return queryRowsWithSnapshotForTest(query, limit, includeToolMatches, &topLevelSnapshot{})
}

func queryRowsWithSnapshotForTest(query string, limit int, includeToolMatches bool, ownership *topLevelSnapshot) ([]client.WikiRow, error) {
	connection, err := openReadonly()
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	return queryRowsFrom(
		context.Background(),
		connection,
		query,
		limit,
		sessionMembership(nil),
		includeToolMatches,
		false,
		newQueryVisibility(ownership, mjimport.NewNativeScanCache()),
	)
}

func sessionMembership(sessions map[string]struct{}) func(string) bool {
	return func(id string) bool { _, ok := sessions[id]; return ok }
}
