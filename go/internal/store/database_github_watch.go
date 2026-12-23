// Port of mj-store/src/database/github_watch.rs.
//
// Durable GitHub polling cursors and per-session watches.

package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"sort"
	"time"

	acp "github.com/BrokkAi/acp-go/schema/unstable"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func clearGithubSubscriptionsWith(conn Queryer, sessionID string, ordinal uint64) error {
	if _, err := conn.Exec("DELETE FROM github_watch_subscriptions WHERE session_id = ?1", sessionID); err != nil {
		return err
	}
	if _, err := conn.Exec("DELETE FROM github_query_subscriptions WHERE session_id = ?1", sessionID); err != nil {
		return err
	}
	if _, err := conn.Exec("DELETE FROM github_watch_self_actions WHERE session_id = ?1", sessionID); err != nil {
		return err
	}
	if _, err := conn.Exec("DELETE FROM github_watch_items WHERE NOT EXISTS (SELECT 1 FROM github_watch_subscriptions s WHERE s.owner = github_watch_items.owner AND s.repo = github_watch_items.repo AND s.number = github_watch_items.number)"); err != nil {
		return err
	}
	_, err := conn.Exec(`INSERT INTO github_watch_tool_cursors(session_id, scanned_update_ordinal, clear_ordinal)
         VALUES (?1, MAX(COALESCE((SELECT update_ordinal FROM materialized_transcript_items WHERE session_id = ?1 ORDER BY update_ordinal DESC LIMIT 1), -1), ?2), ?2)
         ON CONFLICT(session_id) DO UPDATE SET scanned_update_ordinal = excluded.scanned_update_ordinal, clear_ordinal = excluded.clear_ordinal`,
		sessionID, int64(ordinal))
	return err
}

// githubClearFrontierWith is the session's /clear frontier; nil defers a
// session whose projection is rebuilding behind its receipt.
func githubClearFrontierWith(connection Queryer, sessionID string) (*uint64, error) {
	var clearOrdinal, appliedOrdinal uint64
	if err := connection.QueryRow(`SELECT COALESCE((SELECT through_ordinal FROM mailbox_reset_frontiers WHERE session_id=?1), 0),
                COALESCE((SELECT applied_event_ordinal FROM materialized_sessions WHERE session_id=?1), 0)`,
		sessionID).Scan(&clearOrdinal, &appliedOrdinal); err != nil {
		return nil, err
	}
	if appliedOrdinal < clearOrdinal {
		return nil, nil
	}
	return &clearOrdinal, nil
}

type GithubRepoCursor struct {
	UpdatedAt         string
	WatchStartedAt    string
	ReconciledThrough string
}

// GithubItemFacets is what the feed says about an item beyond its text: the
// state a query tests. It lives only in memory, from the feed page that
// carried it to the matcher.
type GithubItemFacets struct {
	Open      bool
	Labels    []string
	Assignees []string
}

type GithubSeenItem struct {
	Number    int64
	Kind      string
	Title     string
	URL       string
	Author    string
	Body      string
	CreatedAt string
	UpdatedAt string
	// Facets is nil for an item read back from the store, which keeps no
	// facets.
	Facets *GithubItemFacets
}

// GithubQuerySubscription is a session's subscription to a GitHub search
// query.
type GithubQuerySubscription struct {
	ID        int64
	SessionID string
	Owner     string
	Repo      string
	Follow    bool
	CreatedAt string
	Query     string
}

type NewGithubQuerySubscription struct {
	SessionID    string
	Owner        string
	Repo         string
	Follow       bool
	ClearOrdinal uint64
	// RequestID is the delegation request that asked, so a replay of it
	// finds its outcome.
	RequestID string
	// RequestedBeforeClear: the request was made before the session's last
	// `/clear`. A replay that already produced a subscription still returns
	// it; any other is refused.
	RequestedBeforeClear bool
	Query                string
}

// GithubQueryMatcher decides, inside the write transaction that stores an
// item, whether the item matches a stored query. The store does not know the
// query language; the caller supplies it.
type GithubQueryMatcher interface {
	// Matches is nil when the subscription cannot be evaluated for this item:
	// its text no longer parses, or the item has no facets. The subscription
	// is then skipped for the item.
	Matches(subscription *GithubQuerySubscription, item *GithubSeenItem) *bool
}

type GithubSubscriptionRole int

const (
	GithubSubscriptionRoleCreator GithubSubscriptionRole = iota
	GithubSubscriptionRoleParticipant
)

// githubSubscriptionRoleOf reads a stored role.
func githubSubscriptionRoleOf(role string) (GithubSubscriptionRole, error) {
	switch role {
	case "creator":
		return GithubSubscriptionRoleCreator, nil
	case "participant":
		return GithubSubscriptionRoleParticipant, nil
	}
	return 0, fmt.Errorf("unknown GitHub subscription role %s", role)
}

type GithubWatchSubscription struct {
	SessionID    string
	Role         GithubSubscriptionRole
	SubscribedAt string
}

type GithubItemWatch struct {
	Owner             string
	Repo              string
	Number            int64
	Kind              string
	Title             string
	URL               string
	CreatedAt         string
	TimelineAt        string
	TimelineID        int64
	ReviewCommentsAt  string
	ReviewCommentsID  int64
	ProcessedAt       string
	RecordedUpdatedAt *string
}

type GithubSelfAction struct {
	ToolStableID    string
	GithubEventKind *core.GithubEventKind
	GithubEventID   *int64
	StartedAtMs     int64
	CompletedAtMs   int64
}

type GithubWatchRegistration struct {
	Owner        string
	Repo         string
	Number       int64
	SessionID    string
	ClearOrdinal uint64
	Role         GithubSubscriptionRole
	SubscribedAt string
	Kind         string
	Title        string
	URL          string
	CreatedAt    string
	SelfAction   *GithubSelfAction
}

type GithubSessionTurnWindow struct {
	StartedAtMs   int64
	CompletedAtMs *int64
}

// GithubRepoCursorFor is Rust's github_repo_cursor (renamed because Go cannot
// give the function and the GithubRepoCursor type the same name). It
// initializes the watch boundary once, before the first network request.
func GithubRepoCursorFor(owner string, repo string) (GithubRepoCursor, error) {
	return submitDatabaseWrite("github_repo_cursor", func(connection *Connection) (GithubRepoCursor, error) {
		now := core.FormatChronoRFC3339(time.Now())
		if _, err := connection.Exec(`INSERT INTO github_watch_cursors(owner, repo, updated_at, watch_started_at, reconciled_through)
             VALUES (?1, ?2, ?3, ?3, ?3) ON CONFLICT(owner, repo) DO NOTHING`,
			owner, repo, now); err != nil {
			return GithubRepoCursor{}, err
		}
		var cursor GithubRepoCursor
		err := connection.QueryRow("SELECT updated_at, watch_started_at, reconciled_through FROM github_watch_cursors WHERE owner=?1 AND repo=?2",
			owner, repo).Scan(&cursor.UpdatedAt, &cursor.WatchStartedAt, &cursor.ReconciledThrough)
		return cursor, err
	})
}

// GithubFeedProgress is how far a recorded feed page moves the repository's
// cursors.
//
//sumtype:decl
type GithubFeedProgress interface {
	isGithubFeedProgress()
}

type GithubFeedProgressMain struct{ Through string }

type GithubFeedProgressReconciled struct{ Through string }

func (GithubFeedProgressMain) isGithubFeedProgress()       {}
func (GithubFeedProgressReconciled) isGithubFeedProgress() {}

// RecordGithubPage: recording never depends on classification or delivery.
// Each page is durable.
//
// The page's items, its cursor, and every query report it causes are one
// transaction.
func RecordGithubPage(owner string, repo string, items []GithubSeenItem, progress GithubFeedProgress, matcher GithubQueryMatcher) error {
	_, err := submitDatabaseWrite("record_github_page", func(connection *Connection) (struct{}, error) {
		tx, err := connection.Begin()
		if err != nil {
			return struct{}{}, err
		}
		defer tx.Rollback()
		committed := false
		defer trackTxMailboxTargets(tx)(&committed)
		subscriptions, err := querySubscriptionsForRepository(tx, owner, repo)
		if err != nil {
			return struct{}{}, err
		}
		for index := range items {
			if _, err := writeSeenItem(tx, owner, repo, &items[index], subscriptions, matcher); err != nil {
				return struct{}{}, err
			}
		}
		var query, through string
		switch progress := progress.(type) {
		case GithubFeedProgressMain:
			query = `UPDATE github_watch_cursors SET updated_at=?3 WHERE owner=?1 AND repo=?2
                 AND julianday(updated_at) <= julianday(?3)`
			through = progress.Through
		case GithubFeedProgressReconciled:
			query = `UPDATE github_watch_cursors SET reconciled_through=?3 WHERE owner=?1 AND repo=?2
                 AND julianday(reconciled_through) <= julianday(?3)`
			through = progress.Through
		default:
			return struct{}{}, fmt.Errorf("unknown GitHub feed progress %T", progress)
		}
		if _, err := tx.Exec(query, owner, repo, through); err != nil {
			return struct{}{}, err
		}
		if err := tx.Commit(); err != nil {
			return struct{}{}, err
		}
		committed = true
		return struct{}{}, nil
	})
	return err
}

func querySubscriptionsForRepository(tx Queryer, owner, repo string) ([]GithubQuerySubscription, error) {
	return valuesQueryMap(tx, `SELECT id, session_id, owner, repo, follow, created_at, query
         FROM github_query_subscriptions WHERE owner=?1 AND repo=?2 ORDER BY id`, []any{owner, repo}, scanQuerySubscription)
}

func scanQuerySubscription(rows *sql.Rows) (GithubQuerySubscription, error) {
	var subscription GithubQuerySubscription
	err := rows.Scan(&subscription.ID, &subscription.SessionID, &subscription.Owner, &subscription.Repo,
		&subscription.Follow, &subscription.CreatedAt, &subscription.Query)
	return subscription, err
}

// writeSeenItem stores an item's newest state and reports it to each query
// subscription of the repository that it is new to: created at or after the
// subscription, and matching the stored state. Nothing earlier is consulted;
// the event key names the subscription and item, so each is reported once. It
// is whether mail was queued.
func writeSeenItem(tx Queryer, owner, repo string, item *GithubSeenItem, subscriptions []GithubQuerySubscription, matcher GithubQueryMatcher) (bool, error) {
	changed, err := changedRows(tx.Exec(`INSERT INTO github_seen_items(owner, repo, number, kind, title, url, author, body, created_at, updated_at)
         VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7, ?8, ?9, ?10)
         ON CONFLICT(owner, repo, number) DO UPDATE SET kind=excluded.kind, title=excluded.title,
            url=excluded.url, author=excluded.author, body=excluded.body,
            created_at=excluded.created_at, updated_at=excluded.updated_at
         WHERE julianday(excluded.updated_at) >= julianday(github_seen_items.updated_at)`,
		owner, repo, item.Number, item.Kind, item.Title, item.URL, item.Author, item.Body, item.CreatedAt, item.UpdatedAt))
	if err != nil {
		return false, err
	}
	if changed == 0 {
		return false, nil
	}
	enqueued := false
	for index := range subscriptions {
		if isNewMatch(matcher, &subscriptions[index], item) {
			delivered, err := deliverQueryMatch(tx, &subscriptions[index], item)
			if err != nil {
				return false, err
			}
			enqueued = delivered || enqueued
		}
	}
	return enqueued, nil
}

// isNewMatch is whether item was created at or after the subscription and
// matches it.
func isNewMatch(matcher GithubQueryMatcher, subscription *GithubQuerySubscription, item *GithubSeenItem) bool {
	if githubEarlier(item.CreatedAt, subscription.CreatedAt) {
		return false
	}
	matched := matcher.Matches(subscription, item)
	return matched != nil && *matched
}

// deliverQueryMatch queues the match for the subscribing session, and with
// follow registers the item as gh_subscribe(target) would. The event key
// names the subscription and item, so a re-read or a replayed commit cannot
// report one twice.
func deliverQueryMatch(tx Queryer, subscription *GithubQuerySubscription, item *GithubSeenItem) (bool, error) {
	key := fmt.Sprintf("github-query:%d:%s/%s#%d", subscription.ID, subscription.Owner, subscription.Repo, item.Number)
	body := item.Body[:floorCharBoundaryAt(item.Body, core.MailboxCommentBodyLimit)]
	itemKind := core.GithubItemKindIssue
	if item.Kind == "pull_request" {
		itemKind = core.GithubItemKindPullRequest
	}
	repository := subscription.Owner + "/" + subscription.Repo
	event, err := githubMailboxEventJSON(key, core.MailboxEventBodyGithubQueryMatch{
		SubscriptionID: fmt.Sprintf("ghq-%d", subscription.ID),
		Query:          subscription.Query,
		ItemKind:       itemKind,
		Number:         uint64(item.Number),
		Title:          item.Title,
		Author:         item.Author,
		Body:           body,
		Repo:           &repository,
	}, true, item.UpdatedAt)
	if err != nil {
		return false, err
	}
	enqueued, inserted, err := enqueueGithubEventWithDedup(tx, key, subscription.SessionID, event, true)
	if err != nil {
		return false, err
	}
	// Only the first report registers (including when cleared immediately for
	// an archived primary): registering again on a re-read would rewind the
	// item's timeline cursors to the item's `updated_at`.
	if inserted && subscription.Follow {
		// From the state that matched, so a comment after it is not missed.
		if err := registerGithubWatch(tx, &GithubWatchRegistration{
			Owner:        subscription.Owner,
			Repo:         subscription.Repo,
			Number:       item.Number,
			SessionID:    subscription.SessionID,
			ClearOrdinal: 0,
			Role:         GithubSubscriptionRoleParticipant,
			SubscribedAt: item.UpdatedAt,
			Kind:         item.Kind,
			Title:        item.Title,
			URL:          item.URL,
			CreatedAt:    item.CreatedAt,
			SelfAction:   nil,
		}); err != nil {
			return false, err
		}
	}
	return enqueued, nil
}

// floorCharBoundaryAt is the largest index at most maximum that is a UTF-8
// character boundary of text (Rust's str::floor_char_boundary).
func floorCharBoundaryAt(text string, maximum int) int {
	boundary := min(maximum, len(text))
	for boundary > 0 && boundary < len(text) && text[boundary]&0xC0 == 0x80 {
		boundary--
	}
	return boundary
}

// GithubQuerySaved is what saving a query subscription came to.
//
//sumtype:decl
type GithubQuerySaved interface {
	isGithubQuerySaved()
}

// GithubQuerySavedSaved holds the subscription's id: new, identical to an
// existing one, or the one the same request made before.
type GithubQuerySavedSaved struct{ ID int64 }

// GithubQuerySavedSessionCleared: the session was cleared or closed since the
// request read its clear state.
type GithubQuerySavedSessionCleared struct{}

// GithubQuerySavedRequestedBeforeClear: the request was made before the
// session's last `/clear`.
type GithubQuerySavedRequestedBeforeClear struct{}

func (GithubQuerySavedSaved) isGithubQuerySaved()                {}
func (GithubQuerySavedSessionCleared) isGithubQuerySaved()       {}
func (GithubQuerySavedRequestedBeforeClear) isGithubQuerySaved() {}

// InsertGithubQuerySubscription saves a query subscription for a session
// that has not been cleared or closed, or returns the id of the session's
// identical one. The request's id is recorded with the id it produced, in
// the same transaction, so a replay of the request returns that outcome, even
// if the subscription was cancelled since, instead of acting twice.
//
// The store decides the cutoff, in this transaction: the later of the
// current time and the repository's feed cursor, which the insert creates at
// the current time if none exists. The feed reads every item updated after
// its cursor, restarting one second before it, in a page that commits after
// this insert, and reconciliation never runs ahead of it. So every item
// created at or after the cutoff is written again by a later page and
// evaluated there.
func InsertGithubQuerySubscription(request NewGithubQuerySubscription) (GithubQuerySaved, error) {
	return submitDatabaseWrite("insert_github_query_subscription", func(connection *Connection) (GithubQuerySaved, error) {
		tx, err := connection.Begin()
		if err != nil {
			return nil, err
		}
		defer tx.Rollback()
		var replayed int64
		found, err := valuesOptional(tx.QueryRow("SELECT subscription_id FROM github_query_requests WHERE session_id=?1 AND request_id=?2",
			request.SessionID, request.RequestID).Scan(&replayed))
		if err != nil {
			return nil, err
		}
		if found {
			return GithubQuerySavedSaved{ID: replayed}, nil
		}
		if request.RequestedBeforeClear {
			return GithubQuerySavedRequestedBeforeClear{}, nil
		}
		frontier, err := githubClearFrontierWith(tx, request.SessionID)
		if err != nil {
			return nil, err
		}
		if frontier == nil || *frontier != request.ClearOrdinal {
			return GithubQuerySavedSessionCleared{}, nil
		}
		var live bool
		if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM sessions WHERE session_id=?1 AND state <> 'destroyed-with-data-loss')", request.SessionID).Scan(&live); err != nil {
			return nil, err
		}
		if !live {
			return GithubQuerySavedSessionCleared{}, nil
		}
		var existing int64
		found, err = valuesOptional(tx.QueryRow(`SELECT id FROM github_query_subscriptions
                 WHERE session_id=?1 AND owner=?2 AND repo=?3 AND query=?4 AND follow=?5`,
			request.SessionID, request.Owner, request.Repo, request.Query, request.Follow).Scan(&existing))
		if err != nil {
			return nil, err
		}
		if found {
			if err := recordQueryRequest(tx, &request, existing); err != nil {
				return nil, err
			}
			if err := tx.Commit(); err != nil {
				return nil, err
			}
			return GithubQuerySavedSaved{ID: existing}, nil
		}
		now := time.Now().UTC().Format("2006-01-02T15:04:05Z")
		if _, err := tx.Exec(`INSERT INTO github_watch_cursors(owner, repo, updated_at, watch_started_at, reconciled_through)
             VALUES (?1, ?2, ?3, ?3, ?3) ON CONFLICT(owner, repo) DO NOTHING`, request.Owner, request.Repo, now); err != nil {
			return nil, err
		}
		var cursor string
		if err := tx.QueryRow("SELECT updated_at FROM github_watch_cursors WHERE owner=?1 AND repo=?2", request.Owner, request.Repo).Scan(&cursor); err != nil {
			return nil, err
		}
		// GitHub reports whole seconds, so compare whole seconds: a cursor the
		// first poll created a moment ago must not exclude an item created
		// later in the same second. The feed rereads that second, since it
		// restarts one second before the cursor.
		parsed, ok := core.ParseChronoRFC3339(cursor)
		if !ok {
			return nil, fmt.Errorf("invalid GitHub feed cursor %s", core.RustDebugString(cursor))
		}
		cursor = parsed.UTC().Format("2006-01-02T15:04:05Z")
		// A cursor ahead of our clock, as with a GitHub clock ahead of ours,
		// sets the cutoff; a stale one never does, so old items are not
		// reported.
		cutoff := now
		if githubEarlier(now, cursor) {
			cutoff = cursor
		}
		result, err := tx.Exec(`INSERT INTO github_query_subscriptions(session_id, owner, repo, follow, clear_ordinal, created_at, query)
             VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7)`,
			request.SessionID, request.Owner, request.Repo, request.Follow, int64(request.ClearOrdinal), cutoff, request.Query)
		if err != nil {
			return nil, err
		}
		id, err := result.LastInsertId()
		if err != nil {
			return nil, err
		}
		if err := recordQueryRequest(tx, &request, id); err != nil {
			return nil, err
		}
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		return GithubQuerySavedSaved{ID: id}, nil
	})
}

func recordQueryRequest(tx Queryer, request *NewGithubQuerySubscription, subscriptionID int64) error {
	_, err := tx.Exec("INSERT OR IGNORE INTO github_query_requests(session_id, request_id, subscription_id) VALUES (?1, ?2, ?3)",
		request.SessionID, request.RequestID, subscriptionID)
	return err
}

// ListGithubQuerySubscriptions is the session's query subscriptions, oldest
// first.
func ListGithubQuerySubscriptions(sessionID string) ([]GithubQuerySubscription, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	subscriptions, err := valuesQueryMap(connection, `SELECT id, session_id, owner, repo, follow, created_at, query
         FROM github_query_subscriptions WHERE session_id=?1 ORDER BY id`, []any{sessionID}, scanQuerySubscription)
	if subscriptions == nil {
		subscriptions = []GithubQuerySubscription{}
	}
	return subscriptions, err
}

// DeleteGithubQuerySubscription is whether subscription id is now cancelled
// for sessionID, which only its owner can do. The cancellation is recorded in
// the transaction that deletes the row, so a replayed request, which finds no
// row, still succeeds; an id the session never held is not found. Ids are
// never reused, so a record cannot be mistaken for a later subscription, and
// `/clear` keeps them.
func DeleteGithubQuerySubscription(sessionID string, id int64) (bool, error) {
	return submitDatabaseWrite("delete_github_query_subscription", func(connection *Connection) (bool, error) {
		tx, err := connection.Begin()
		if err != nil {
			return false, err
		}
		defer tx.Rollback()
		deleted, err := changedRows(tx.Exec("DELETE FROM github_query_subscriptions WHERE id=?1 AND session_id=?2", id, sessionID))
		if err != nil {
			return false, err
		}
		if deleted > 0 {
			if _, err := tx.Exec("INSERT OR IGNORE INTO github_query_cancellations(session_id, subscription_id) VALUES (?1, ?2)", sessionID, id); err != nil {
				return false, err
			}
		}
		cancelled := deleted > 0
		if !cancelled {
			if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM github_query_cancellations WHERE session_id=?1 AND subscription_id=?2)", sessionID, id).Scan(&cancelled); err != nil {
				return false, err
			}
		}
		return cancelled, tx.Commit()
	})
}

// ClaimGithubReconciliation claims before requesting pages so failures and
// restarts cannot exceed the hourly rate.
func ClaimGithubReconciliation(owner string, repo string, nowMs int64) (bool, error) {
	return submitDatabaseWrite("claim_github_reconciliation", func(connection *Connection) (bool, error) {
		result, err := connection.Exec(`UPDATE github_watch_cursors SET last_reconciled_at_ms=?3
             WHERE owner=?1 AND repo=?2 AND (last_reconciled_at_ms IS NULL OR last_reconciled_at_ms <= ?4)`,
			owner, repo, nowMs, core.SaturatingAddInt64(nowMs, -3_600_000))
		if err != nil {
			return false, err
		}
		changed, err := result.RowsAffected()
		return changed != 0, err
	})
}

func LoadGithubSeenItems(owner string, repo string) ([]GithubSeenItem, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	rows, err := connection.Query(`SELECT number, kind, title, url, author, body, created_at, updated_at FROM github_seen_items
         WHERE owner=?1 AND repo=?2 ORDER BY created_at, number`, owner, repo)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []GithubSeenItem{}
	for rows.Next() {
		var item GithubSeenItem
		if err := rows.Scan(&item.Number, &item.Kind, &item.Title, &item.URL, &item.Author, &item.Body, &item.CreatedAt, &item.UpdatedAt); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

// enqueueGithubEvent reports whether a pending row was stored for delivery.
func enqueueGithubEvent(tx Queryer, key string, target string, eventJSON string, wake bool) (bool, error) {
	enqueued, _, err := enqueueGithubEventWithDedup(tx, key, target, eventJSON, wake)
	return enqueued, err
}

// enqueueGithubEventWithDedup records a newly seen GitHub event key; archived
// primary targets receive an immediately cleared tombstone (enqueued=false,
// inserted=true on first sighting) so pending queues stay empty while event_key
// deduplication and query auto-follow stay intact across unarchive.
func enqueueGithubEventWithDedup(tx Queryer, key string, target string, eventJSON string, wake bool) (bool, bool, error) {
	var archivedPrimary bool
	if err := tx.QueryRow(`SELECT EXISTS (
         SELECT 1 FROM sessions s
         WHERE s.session_id = ?1 AND s.archived = 1
           AND NOT EXISTS (SELECT 1 FROM subagent_sessions a WHERE a.child_session_id = s.session_id)
     )`, target).Scan(&archivedPrimary); err != nil {
		return false, false, err
	}
	now := core.FormatChronoRFC3339(time.Now())
	var acceptedAt, failure *string
	if archivedPrimary {
		cleared := MailboxClearedReason
		acceptedAt = &now
		failure = &cleared
	}
	unpark, err := unparksTopLevelWith(tx, target, wake)
	if err != nil {
		return false, false, err
	}
	result, err := tx.Exec(`INSERT INTO mailbox_outbox(event_key, target_session_id, event_json, wake, unpark, created_at, accepted_at, failure)
         VALUES (?1, ?2, ?3, ?4, ?8, ?5, ?6, ?7)
         ON CONFLICT(event_key) DO NOTHING`,
		key, target, eventJSON, wake, now, acceptedAt, failure, unpark)
	if err != nil {
		return false, false, err
	}
	changed, err := result.RowsAffected()
	if err != nil || changed == 0 {
		return false, false, err
	}
	if archivedPrimary {
		return false, true, nil
	}
	recordTxMailboxTarget(tx, target)
	return true, true, nil
}

func githubMailboxEventJSON(key string, body core.MailboxEventBody, wake bool, timestamp string) (string, error) {
	at, ok := core.ParseChronoRFC3339(timestamp)
	if !ok {
		return "", errors.New("invalid GitHub timeline timestamp")
	}
	createdAtMs := uint64(max(at.UnixMilli(), 0))
	encoded, err := databaseMarshalJSON(core.MailboxEvent{
		Key:         key,
		Source:      "github",
		Wake:        wake,
		CreatedAtMs: createdAtMs,
		Body:        body,
	})
	if err != nil {
		return "", err
	}
	return string(encoded), nil
}

// turnWindows caches each session's turn windows for one transaction; a nil
// entry is a session whose turns could not be read.
type turnWindows map[string]*[]GithubSessionTurnWindow

// githubASCIIEqualFold is Rust's str::eq_ignore_ascii_case.
func githubASCIIEqualFold(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		x, y := a[i], b[i]
		if 'A' <= x && x <= 'Z' {
			x += 'a' - 'A'
		}
		if 'A' <= y && y <= 'Z' {
			y += 'a' - 'A'
		}
		if x != y {
			return false
		}
	}
	return true
}

// authoredDuringSessionTurn is whether sessionID itself caused a GitHub
// action: the action's author is the shared credential's account, and it
// happened during one of the session's turns. The session already knows what
// it did, so delivering it, even without a wake, would echo it into its
// context. Runs inside the write transaction that decides delivery. A session
// whose turns cannot be read gets the event.
func authoredDuringSessionTurn(tx *Transaction, windowsBySession turnWindows, credentialLogin *string, authorLogin *string, createdAt *string, sessionID string) bool {
	if credentialLogin == nil || authorLogin == nil {
		return false
	}
	if !githubASCIIEqualFold(*credentialLogin, *authorLogin) {
		return false
	}
	if createdAt == nil {
		return false
	}
	at, ok := core.ParseChronoRFC3339(*createdAt)
	if !ok {
		return false
	}
	createdAtMs := floorToSecond(at.UnixMilli())
	windows, cached := windowsBySession[sessionID]
	if !cached {
		read, err := sessionTurnWindows(tx, sessionID)
		if err != nil {
			slog.Warn("could not read transcript turn windows for GitHub activity; delivering it",
				"session_id", sessionID, "error", err.Error())
			windows = nil
		} else {
			windows = &read
		}
		windowsBySession[sessionID] = windows
	}
	if windows == nil {
		return false
	}
	for _, window := range *windows {
		if createdAtMs >= floorToSecond(window.StartedAtMs) &&
			(window.CompletedAtMs == nil || createdAtMs < ceilToSecond(*window.CompletedAtMs)) {
			return true
		}
	}
	return false
}

func floorToSecond(timestampMs int64) int64 {
	// Euclidean division, as Rust's div_euclid rounds toward negative infinity.
	quotient := timestampMs / 1000
	if timestampMs%1000 < 0 {
		quotient--
	}
	return quotient * 1000
}

func ceilToSecond(timestampMs int64) int64 {
	floor := floorToSecond(timestampMs)
	if floor == timestampMs {
		return timestampMs
	}
	return floor + 1000
}

// sessionTurnWindows reconstructs turn intervals from the same persisted
// start and completion facts exposed by the transcript projection. An
// unmatched start counts only when the materialized projection still names it
// as the active turn. Turns the harness starts on its own have neither fact;
// see harnessTurnWindows.
func sessionTurnWindows(tx *Transaction, sessionID string) ([]GithubSessionTurnWindow, error) {
	bodies, err := queryTextColumn(tx, `SELECT body FROM api_events
             WHERE session_id=?1
               AND json_extract(body, '$.type') IN ('turn_started', 'turn_ended')
             ORDER BY seq`, sessionID)
	if err != nil {
		return nil, err
	}
	starts := map[string]int64{}
	promptTurnStarts := map[int64]struct{}{}
	windows := []GithubSessionTurnWindow{}
	for _, body := range bodies {
		event, err := core.UnmarshalApiEventData([]byte(body))
		if err != nil {
			return nil, err
		}
		switch event := event.(type) {
		case core.ApiEventDataTurnStarted:
			promptTurnStarts[int64(event.Turn.TurnStartPosition)] = struct{}{}
			if event.Turn.SteeredInto == nil {
				starts[event.Turn.CommandID] = event.Turn.StartedAtMs
			}
		case core.ApiEventDataTurnEnded:
			if startedAtMs, ok := starts[event.Turn.CommandID]; ok {
				delete(starts, event.Turn.CommandID)
				completedAtMs := event.Turn.CompletedAtMs
				windows = append(windows, GithubSessionTurnWindow{StartedAtMs: startedAtMs, CompletedAtMs: &completedAtMs})
			}
		}
	}
	var running bool
	var activeTurnJSON *string
	err = tx.QueryRow(`SELECT execution_state='running', active_turn_json
             FROM materialized_sessions WHERE session_id=?1`, sessionID).Scan(&running, &activeTurnJSON)
	if errors.Is(err, sql.ErrNoRows) {
		running, activeTurnJSON = false, nil
	} else if err != nil {
		return nil, err
	}
	var activeTurn *core.MaterializedTurn
	if activeTurnJSON != nil {
		if err := json.Unmarshal([]byte(*activeTurnJSON), &activeTurn); err != nil {
			return nil, err
		}
	}
	harnessTurnRunning := running && activeTurn == nil
	if activeTurn != nil {
		receiver := activeTurn.CommandID
		if activeTurn.SteeredInto != nil {
			receiver = *activeTurn.SteeredInto
		}
		startedAtMs, ok := starts[receiver]
		if ok {
			delete(starts, receiver)
		} else {
			startedAtMs = activeTurn.StartedAtMs
		}
		windows = append(windows, GithubSessionTurnWindow{StartedAtMs: startedAtMs})
	}
	harness, err := harnessTurnWindows(tx, sessionID, promptTurnStarts, harnessTurnRunning)
	if err != nil {
		return nil, err
	}
	return append(windows, harness...), nil
}

// harnessTurnWindows: a turn the harness starts on its own, such as work a
// finished background command woke, records a turn completion but no prompt
// turn start. Its "Agent continued on its own" marker starts it. The agent's
// last message, thought or tool call before the next turn or restart ends it.
// A running session with no active prompt is still in the last such turn.
func harnessTurnWindows(tx *Transaction, sessionID string, promptTurnStarts map[int64]struct{}, harnessTurnRunning bool) ([]GithubSessionTurnWindow, error) {
	type marker struct {
		position    int64
		startsTurn  bool
		startedAtMs int64
	}
	rows, err := tx.Query(`SELECT position, stable_id GLOB ?2, created_at_ms
             FROM materialized_transcript_items
             WHERE session_id=?1 AND (stable_id GLOB ?2 OR stable_id GLOB ?3)
             ORDER BY position`,
		sessionID, core.HarnessTurnItemPrefix+"*", core.SessionRestartItemPrefix+"*")
	if err != nil {
		return nil, err
	}
	var markers []marker
	for rows.Next() {
		var m marker
		if err := rows.Scan(&m.position, &m.startsTurn, &m.startedAtMs); err != nil {
			rows.Close()
			return nil, err
		}
		markers = append(markers, m)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	boundarySet := map[int64]struct{}{}
	for _, m := range markers {
		boundarySet[m.position] = struct{}{}
	}
	for position := range promptTurnStarts {
		boundarySet[position] = struct{}{}
	}
	boundaries := make([]int64, 0, len(boundarySet))
	for position := range boundarySet {
		boundaries = append(boundaries, position)
	}
	slices.Sort(boundaries)
	lastWork, err := tx.Prepare(`SELECT MAX(last_changed_at_ms) FROM materialized_transcript_items
         WHERE session_id=?1 AND position > ?2 AND position < ?3
           AND (stable_id GLOB 'agent:*' OR stable_id GLOB 'thought:*'
                OR stable_id GLOB 'tool:*')`)
	if err != nil {
		return nil, err
	}
	defer lastWork.Close()
	windows := []GithubSessionTurnWindow{}
	for _, m := range markers {
		// A prompt with no text starts its turn with the same marker.
		if _, prompt := promptTurnStarts[m.position]; !m.startsTurn || prompt {
			continue
		}
		var next *int64
		if index := sort.Search(len(boundaries), func(i int) bool { return boundaries[i] > m.position }); index < len(boundaries) {
			next = &boundaries[index]
		}
		var completedAtMs *int64
		if !(next == nil && harnessTurnRunning) {
			bound := int64(math.MaxInt64)
			if next != nil {
				bound = *next
			}
			var lastChangedAtMs *int64
			if err := lastWork.QueryRow(sessionID, m.position, bound).Scan(&lastChangedAtMs); err != nil {
				return nil, err
			}
			// A turn that produced nothing could not have posted anything.
			if lastChangedAtMs == nil {
				continue
			}
			completedAtMs = lastChangedAtMs
		}
		windows = append(windows, GithubSessionTurnWindow{StartedAtMs: m.startedAtMs, CompletedAtMs: completedAtMs})
	}
	return windows, nil
}

// SeedGithubTestTurns is a test fixture (doc(hidden) in Rust).
func SeedGithubTestTurns(sessionID string, completedStartMs int64, completedAtMs int64, activeStartMs int64) error {
	_, err := submitDatabaseWrite("seed_github_test_turns", func(connection *Connection) (struct{}, error) {
		completedStart := fmt.Sprintf(`{"type":"turn_started","data":{"turn":{"command_id":"completed-turn","turn_start_position":1,"started_at_ms":%d}}}`, completedStartMs)
		completedEnd := fmt.Sprintf(`{"type":"turn_ended","data":{"turn":{"command_id":"completed-turn","completed_ordinal":1,"completed_at_ms":%d,"outcome":{"kind":"completed"}}}}`, completedAtMs)
		activeStart := fmt.Sprintf(`{"type":"turn_started","data":{"turn":{"command_id":"active-turn","turn_start_position":2,"started_at_ms":%d}}}`, activeStartMs)
		activeTurn := fmt.Sprintf(`{"command_id":"active-turn","turn_start_position":2,"started_at_ms":%d}`, activeStartMs)
		tx, err := connection.Begin()
		if err != nil {
			return struct{}{}, err
		}
		defer tx.Rollback()
		for _, seeded := range []struct {
			timestamp int64
			event     string
		}{
			{completedStartMs, completedStart},
			{completedAtMs, completedEnd},
			{activeStartMs, activeStart},
		} {
			if _, err := tx.Exec("INSERT INTO api_events(session_id, recorded_at_ms, body) VALUES (?1, ?2, ?3)",
				sessionID, seeded.timestamp, seeded.event); err != nil {
				return struct{}{}, err
			}
		}
		if _, err := tx.Exec(`INSERT INTO materialized_sessions(session_id, execution_state,
                    running_started_at_ms, active_turn_json)
             VALUES (?1, 'running', ?2, ?3)
             ON CONFLICT(session_id) DO UPDATE SET execution_state='running',
                    running_started_at_ms=excluded.running_started_at_ms,
                    active_turn_json=excluded.active_turn_json`,
			sessionID, activeStartMs, activeTurn); err != nil {
			return struct{}{}, err
		}
		return struct{}{}, tx.Commit()
	})
	return err
}

// SeedGithubRepoStart is a test fixture (doc(hidden) in Rust).
func SeedGithubRepoStart(owner string, repo string, at string) error {
	_, err := submitDatabaseWrite("seed_github_repo_start", func(connection *Connection) (struct{}, error) {
		_, err := connection.Exec(`UPDATE github_watch_cursors SET updated_at=?3, watch_started_at=?3,
            reconciled_through=?3, last_reconciled_at_ms=NULL WHERE owner=?1 AND repo=?2`,
			owner, repo, at)
		return struct{}{}, err
	})
	return err
}

// LoadGithubSeenItem is one recorded feed item, false when none.
func LoadGithubSeenItem(owner string, repo string, number int64) (GithubSeenItem, bool, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return GithubSeenItem{}, false, err
	}
	defer connection.Close()
	var item GithubSeenItem
	err = connection.QueryRow("SELECT number,kind,title,url,author,body,created_at,updated_at FROM github_seen_items WHERE owner=?1 AND repo=?2 AND number=?3",
		owner, repo, number).Scan(&item.Number, &item.Kind, &item.Title, &item.URL, &item.Author, &item.Body, &item.CreatedAt, &item.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return GithubSeenItem{}, false, nil
	}
	if err != nil {
		return GithubSeenItem{}, false, err
	}
	return item, true, nil
}

func UpsertGithubSeenItem(owner string, repo string, item GithubSeenItem) error {
	_, err := submitDatabaseWrite("upsert_github_seen_item", func(c *Connection) (struct{}, error) {
		_, err := c.Exec("INSERT INTO github_seen_items(owner,repo,number,kind,title,url,author,body,created_at,updated_at) VALUES (?1,?2,?3,?4,?5,?6,?7,?8,?9,?10) ON CONFLICT(owner,repo,number) DO UPDATE SET kind=excluded.kind,title=excluded.title,url=excluded.url,author=excluded.author,body=excluded.body,created_at=excluded.created_at,updated_at=excluded.updated_at WHERE julianday(excluded.updated_at)>=julianday(github_seen_items.updated_at)",
			owner, repo, item.Number, item.Kind, item.Title, item.URL, item.Author, item.Body, item.CreatedAt, item.UpdatedAt)
		return struct{}{}, err
	})
	return err
}

func LoadGithubWatches(owner string, repo string) ([]GithubItemWatch, error) {
	c, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer c.Close()
	return valuesQueryMap(c, "SELECT w.owner,w.repo,w.number,w.kind,w.title,w.url,w.created_at,w.timeline_at,w.timeline_id,w.review_comments_at,w.review_comments_id,w.processed_at,s.updated_at FROM github_watch_items w LEFT JOIN github_seen_items s ON s.owner=w.owner AND s.repo=w.repo AND s.number=w.number WHERE w.owner=?1 AND w.repo=?2 ORDER BY w.number",
		[]any{owner, repo}, func(r *sql.Rows) (GithubItemWatch, error) {
			var w GithubItemWatch
			err := r.Scan(&w.Owner, &w.Repo, &w.Number, &w.Kind, &w.Title, &w.URL, &w.CreatedAt, &w.TimelineAt, &w.TimelineID,
				&w.ReviewCommentsAt, &w.ReviewCommentsID, &w.ProcessedAt, &w.RecordedUpdatedAt)
			return w, err
		})
}

// GithubWatchedRepository is one entry of LoadGithubWatchedRepositories:
// Rust's `(String, String)`, the owner and the repository.
type GithubWatchedRepository struct {
	Owner string
	Repo  string
}

func LoadGithubWatchedRepositories() ([]GithubWatchedRepository, error) {
	c, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer c.Close()
	return valuesQueryMap(c, "SELECT DISTINCT owner,repo FROM github_watch_subscriptions ORDER BY owner,repo", nil,
		func(r *sql.Rows) (GithubWatchedRepository, error) {
			var repository GithubWatchedRepository
			err := r.Scan(&repository.Owner, &repository.Repo)
			return repository, err
		})
}

// FirstGithubWatchSubscribedSession is a session subscribed to one of the
// repository's items, false when none.
func FirstGithubWatchSubscribedSession(owner string, repo string) (string, bool, error) {
	c, err := openReader(DatabasePath())
	if err != nil {
		return "", false, err
	}
	defer c.Close()
	var session string
	err = c.QueryRow("SELECT session_id FROM github_watch_subscriptions WHERE owner=?1 AND repo=?2 ORDER BY session_id LIMIT 1", owner, repo).Scan(&session)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return session, true, nil
}

// LoadGithubWatchRepoSessions is every session subscribed to one of the
// repository's items, in session ID order.
func LoadGithubWatchRepoSessions(owner string, repo string) ([]string, error) {
	c, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer c.Close()
	rows, err := c.Query("SELECT DISTINCT session_id FROM github_watch_subscriptions WHERE owner=?1 AND repo=?2 ORDER BY session_id", owner, repo)
	if err != nil {
		return nil, err
	}
	var sessions []string
	for rows.Next() {
		var session string
		if err := rows.Scan(&session); err != nil {
			rows.Close()
			return nil, err
		}
		sessions = append(sessions, session)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	return sessions, rows.Close()
}

func HasGithubCreatorSubscription(owner string, repo string, number int64) (bool, error) {
	c, err := openReader(DatabasePath())
	if err != nil {
		return false, err
	}
	defer c.Close()
	var exists bool
	err = c.QueryRow("SELECT EXISTS(SELECT 1 FROM github_watch_subscriptions WHERE owner=?1 AND repo=?2 AND number=?3 AND role='creator')", owner, repo, number).Scan(&exists)
	return exists, err
}

func LoadGithubWatchSubscriptions(owner string, repo string, number int64) ([]GithubWatchSubscription, error) {
	c, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer c.Close()
	type stored struct{ session, role, subscribedAt string }
	rows, err := valuesQueryMap(c, "SELECT session_id,role,subscribed_at FROM github_watch_subscriptions WHERE owner=?1 AND repo=?2 AND number=?3 ORDER BY session_id",
		[]any{owner, repo, number}, func(r *sql.Rows) (stored, error) {
			var row stored
			err := r.Scan(&row.session, &row.role, &row.subscribedAt)
			return row, err
		})
	if err != nil {
		return nil, err
	}
	subscriptions := []GithubWatchSubscription{}
	for _, row := range rows {
		role, err := githubSubscriptionRoleOf(row.role)
		if err != nil {
			return nil, err
		}
		subscriptions = append(subscriptions, GithubWatchSubscription{SessionID: row.session, Role: role, SubscribedAt: row.subscribedAt})
	}
	return subscriptions, nil
}

func CommitGithubWatchRegistration(reg GithubWatchRegistration) (bool, error) {
	if reg.Kind != "issue" && reg.Kind != "pull_request" {
		return false, fmt.Errorf("unknown GitHub item kind %s", reg.Kind)
	}
	return submitDatabaseWrite("commit_github_watch_registration", func(c *Connection) (bool, error) {
		return commitGithubWatchRegistrationWith(c, reg)
	})
}

func commitGithubWatchRegistrationWith(c *Connection, reg GithubWatchRegistration) (bool, error) {
	tx, err := c.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	frontier, err := githubClearFrontierWith(tx, reg.SessionID)
	if err != nil {
		return false, err
	}
	if frontier == nil || *frontier != reg.ClearOrdinal {
		return false, nil
	}
	var live bool
	if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM sessions WHERE session_id=?1 AND state <> 'destroyed-with-data-loss')", reg.SessionID).Scan(&live); err != nil {
		return false, err
	}
	if !live {
		return false, nil
	}
	if err := registerGithubWatch(tx, &reg); err != nil {
		return false, err
	}
	if a := reg.SelfAction; a != nil {
		var kind *string
		if a.GithubEventKind != nil {
			text := a.GithubEventKind.AsStr()
			kind = &text
		}
		if _, err := tx.Exec("INSERT INTO github_watch_self_actions VALUES (?1,?2,?3,?4,?5,?6,?7,?8,?9) ON CONFLICT(owner,repo,number,session_id,tool_stable_id) DO UPDATE SET github_event_kind=CASE WHEN (excluded.github_event_id IS NOT NULL AND excluded.github_event_kind IS NOT NULL) OR (github_watch_self_actions.github_event_id IS NULL AND (excluded.github_event_id IS NOT NULL OR excluded.github_event_kind IS NOT NULL)) THEN excluded.github_event_kind ELSE github_watch_self_actions.github_event_kind END,github_event_id=CASE WHEN (excluded.github_event_id IS NOT NULL AND excluded.github_event_kind IS NOT NULL) OR (github_watch_self_actions.github_event_id IS NULL AND (excluded.github_event_id IS NOT NULL OR excluded.github_event_kind IS NOT NULL)) THEN excluded.github_event_id ELSE github_watch_self_actions.github_event_id END,started_at_ms=excluded.started_at_ms,completed_at_ms=excluded.completed_at_ms",
			reg.Owner, reg.Repo, reg.Number, reg.SessionID, a.ToolStableID, kind, a.GithubEventID, a.StartedAtMs, a.CompletedAtMs); err != nil {
			return false, err
		}
	}
	return true, tx.Commit()
}

// registerGithubWatch records that a session follows an item, keeping the
// earliest start.
func registerGithubWatch(tx Queryer, reg *GithubWatchRegistration) error {
	role := "creator"
	if reg.Role == GithubSubscriptionRoleParticipant {
		role = "participant"
	}
	if _, err := tx.Exec("INSERT INTO github_watch_subscriptions VALUES (?1,?2,?3,?4,?5,?6) ON CONFLICT(owner,repo,number,session_id) DO UPDATE SET role=CASE WHEN excluded.role='creator' THEN 'creator' ELSE github_watch_subscriptions.role END, subscribed_at=CASE WHEN julianday(excluded.subscribed_at)<julianday(github_watch_subscriptions.subscribed_at) THEN excluded.subscribed_at ELSE github_watch_subscriptions.subscribed_at END",
		reg.Owner, reg.Repo, reg.Number, reg.SessionID, role, reg.SubscribedAt); err != nil {
		return err
	}
	if _, err := tx.Exec("INSERT INTO github_watch_items(owner,repo,number,kind,title,url,created_at,timeline_at,timeline_id,review_comments_at,review_comments_id,processed_at) VALUES (?1,?2,?3,?4,?5,?6,?7,?8,0,?8,0,?8) ON CONFLICT(owner,repo,number) DO UPDATE SET kind=excluded.kind,title=excluded.title,url=excluded.url,timeline_id=CASE WHEN julianday(excluded.timeline_at)<julianday(github_watch_items.timeline_at) THEN 0 ELSE github_watch_items.timeline_id END,review_comments_at=CASE WHEN julianday(excluded.timeline_at)<julianday(github_watch_items.timeline_at) THEN excluded.timeline_at ELSE github_watch_items.review_comments_at END,review_comments_id=CASE WHEN julianday(excluded.timeline_at)<julianday(github_watch_items.timeline_at) THEN 0 ELSE github_watch_items.review_comments_id END,processed_at=CASE WHEN julianday(excluded.timeline_at)<julianday(github_watch_items.timeline_at) THEN excluded.timeline_at ELSE github_watch_items.processed_at END,timeline_at=CASE WHEN julianday(excluded.timeline_at)<julianday(github_watch_items.timeline_at) THEN excluded.timeline_at ELSE github_watch_items.timeline_at END",
		reg.Owner, reg.Repo, reg.Number, reg.Kind, reg.Title, reg.URL, reg.CreatedAt, reg.SubscribedAt); err != nil {
		return err
	}
	return nil
}

// MappedGithubEvent is an event mapped from a timeline read, before
// recipients are known.
type MappedGithubEvent struct {
	Key             string
	GithubID        *int64
	GithubEventKind *core.GithubEventKind
	Body            core.MailboxEventBody
	Author          *string
	Timestamp       string
	Lifecycle       bool
}

type GithubItemProgress struct {
	TimelineAt       string
	TimelineID       int64
	ReviewCommentsAt string
	ReviewCommentsID int64
	ProcessedAt      string
}

// setRecipient addresses a body to a subscription's role.
func setRecipient(body core.MailboxEventBody, role GithubSubscriptionRole) core.MailboxEventBody {
	value := core.LifecycleRecipientCreator
	if role == GithubSubscriptionRoleParticipant {
		value = core.LifecycleRecipientInterested
	}
	switch b := body.(type) {
	case core.MailboxEventBodyGithubComment:
		b.Recipient = value
		return b
	case core.MailboxEventBodyGithubReview:
		b.Recipient = value
		return b
	case core.MailboxEventBodyGithubReviewComment:
		b.Recipient = value
		return b
	case core.MailboxEventBodyGithubPullRequestLifecycle:
		b.Recipient = value
		return b
	default:
		return body
	}
}

// githubEarlier compares two timestamps as instants, or as text when either
// does not parse.
func githubEarlier(a, b string) bool {
	at, aok := core.ParseChronoRFC3339(a)
	bt, bok := core.ParseChronoRFC3339(b)
	if aok && bok {
		return at.Before(bt)
	}
	return a < b
}

// minUnsettledWorkerTool is when the worker's earliest unsettled tool
// started. The context boundary excludes tools from an earlier cleared
// conversation.
func minUnsettledWorkerTool(tx Queryer, workerID string) (*int64, error) {
	after, err := lastMaterializedContextBoundary(tx, workerID)
	if err != nil {
		return nil, err
	}
	var started *int64
	err = tx.QueryRow("SELECT MIN(created_at_ms) FROM materialized_transcript_items WHERE session_id=?1 AND item_kind='tool' AND settled=0 AND (?2 IS NULL OR position>?2)",
		workerID, after).Scan(&started)
	return started, err
}

// CommitGithubTimeline commits an item's events and progress in one
// transaction, which decides who is told; false when nobody is subscribed and
// the watch was removed. activeWorkersByOwner is each subscriber's live
// workers.
func CommitGithubTimeline(watch GithubItemWatch, progress GithubItemProgress, events []MappedGithubEvent, credentialLogin *string, activeWorkersByOwner map[string][]string) (bool, error) {
	result, err := submitDatabaseWrite("commit_github_timeline", func(c *Connection) (githubTimelineOutcome, error) {
		return commitGithubTimelineWith(c, watch, progress, events, credentialLogin, activeWorkersByOwner)
	})
	if err != nil {
		return false, err
	}
	return result.committed, nil
}

// githubTimelineOutcome is whether a timeline commit kept the watch and
// whether it enqueued an event.
type githubTimelineOutcome struct{ committed, enqueued bool }

func commitGithubTimelineWith(c *Connection, watch GithubItemWatch, progress GithubItemProgress, events []MappedGithubEvent, credentialLogin *string, activeWorkersByOwner map[string][]string) (githubTimelineOutcome, error) {
	type outcome = githubTimelineOutcome
	tx, err := c.Begin()
	if err != nil {
		return outcome{}, err
	}
	defer tx.Rollback()
	committed := false
	defer trackTxMailboxTargets(tx)(&committed)
	type subscriber struct{ session, role, subscribedAt string }
	subscribers, err := valuesQueryMap(tx, "SELECT session_id,role,subscribed_at FROM github_watch_subscriptions WHERE owner=?1 AND repo=?2 AND number=?3 ORDER BY session_id",
		[]any{watch.Owner, watch.Repo, watch.Number}, func(r *sql.Rows) (subscriber, error) {
			var row subscriber
			err := r.Scan(&row.session, &row.role, &row.subscribedAt)
			return row, err
		})
	if err != nil {
		return outcome{}, err
	}
	if len(subscribers) == 0 {
		if _, err := tx.Exec("DELETE FROM github_watch_items WHERE owner=?1 AND repo=?2 AND number=?3", watch.Owner, watch.Repo, watch.Number); err != nil {
			return outcome{}, err
		}
		return outcome{}, tx.Commit()
	}
	type selfAction struct {
		session         string
		githubEventKind *string
		githubEventID   *int64
		startedAtMs     int64
		completedAtMs   int64
	}
	actions, err := valuesQueryMap(tx, "SELECT session_id,github_event_kind,github_event_id,started_at_ms,completed_at_ms FROM github_watch_self_actions WHERE owner=?1 AND repo=?2 AND number=?3",
		[]any{watch.Owner, watch.Repo, watch.Number}, func(r *sql.Rows) (selfAction, error) {
			var row selfAction
			err := r.Scan(&row.session, &row.githubEventKind, &row.githubEventID, &row.startedAtMs, &row.completedAtMs)
			return row, err
		})
	if err != nil {
		return outcome{}, err
	}
	windows := turnWindows{}
	enqueued := false
	deferred := false
	unsettledByWorker := map[string]*int64{}
	for _, event := range events {
		attributed := map[string]struct{}{}
		for _, a := range actions {
			if event.GithubID != nil && event.GithubEventKind != nil &&
				a.githubEventID != nil && *a.githubEventID == *event.GithubID &&
				sameGithubEventKind(parsedGithubEventKind(a.githubEventKind), event.GithubEventKind) {
				attributed[a.session] = struct{}{}
			}
		}
		if len(attributed) == 0 && credentialLogin != nil && event.Author != nil &&
			githubASCIIEqualFold(*credentialLogin, *event.Author) {
			if at, ok := core.ParseChronoRFC3339(event.Timestamp); ok {
				ms := at.UnixMilli()
				for _, a := range actions {
					if a.githubEventID == nil &&
						(a.githubEventKind == nil || sameGithubEventKind(parsedGithubEventKind(a.githubEventKind), event.GithubEventKind)) &&
						ms >= core.SaturatingSubInt64(floorToSecond(a.startedAtMs), 1000) &&
						ms <= core.SaturatingAddInt64(ceilToSecond(a.completedAtMs), 1000) {
						attributed[a.session] = struct{}{}
					}
				}
			}
		}
	subscriber:
		for _, sub := range subscribers {
			if githubEarlier(event.Timestamp, sub.subscribedAt) {
				continue
			}
			if len(attributed) == 0 && credentialLogin != nil && event.Author != nil &&
				githubASCIIEqualFold(*credentialLogin, *event.Author) {
				if at, ok := core.ParseChronoRFC3339(event.Timestamp); ok {
					for _, worker := range activeWorkersByOwner[sub.session] {
						if _, ok := unsettledByWorker[worker]; !ok {
							started, err := minUnsettledWorkerTool(tx, worker)
							if err != nil {
								return outcome{}, err
							}
							unsettledByWorker[worker] = started
						}
						if started := unsettledByWorker[worker]; started != nil && *started <= core.SaturatingAddInt64(at.UnixMilli(), 1000) {
							deferred = true
							continue subscriber
						}
					}
				}
			}
			var skip bool
			if len(attributed) == 0 {
				timestamp := event.Timestamp
				skip = authoredDuringSessionTurn(tx, windows, credentialLogin, event.Author, &timestamp, sub.session)
			} else {
				_, skip = attributed[sub.session]
			}
			if skip {
				continue
			}
			role, err := githubSubscriptionRoleOf(sub.role)
			if err != nil {
				return outcome{}, err
			}
			if role == GithubSubscriptionRoleCreator {
				var exists bool
				if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM mailbox_outbox WHERE event_key=?1 AND target_session_id=?2)", event.Key, sub.session).Scan(&exists); err != nil {
					return outcome{}, err
				}
				if exists {
					continue
				}
			}
			key := event.Key + ":" + sub.session
			body := setRecipient(event.Body, role)
			eventJSON, err := githubMailboxEventJSON(key, body, true, event.Timestamp)
			if err != nil {
				return outcome{}, err
			}
			stored, err := enqueueGithubEvent(tx, key, sub.session, eventJSON, true)
			if err != nil {
				return outcome{}, err
			}
			enqueued = enqueued || stored
		}
	}
	if !deferred {
		if _, err := tx.Exec("UPDATE github_watch_items SET timeline_at=?4,timeline_id=?5,review_comments_at=?6,review_comments_id=?7,processed_at=?8 WHERE owner=?1 AND repo=?2 AND number=?3 AND timeline_at=?9 AND timeline_id=?10 AND review_comments_at=?11 AND review_comments_id=?12 AND processed_at=?13",
			watch.Owner, watch.Repo, watch.Number, progress.TimelineAt, progress.TimelineID, progress.ReviewCommentsAt, progress.ReviewCommentsID, progress.ProcessedAt,
			watch.TimelineAt, watch.TimelineID, watch.ReviewCommentsAt, watch.ReviewCommentsID, watch.ProcessedAt); err != nil {
			return outcome{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return outcome{}, err
	}
	committed = true
	return outcome{committed: true, enqueued: enqueued}, nil
}

// parsedGithubEventKind is a stored kind as Rust reads it
// (`a.as_deref().and_then(GithubEventKind::parse)`): nil when absent or
// unknown.
func parsedGithubEventKind(stored *string) *core.GithubEventKind {
	if stored == nil {
		return nil
	}
	kind, ok := core.ParseGithubEventKind(*stored)
	if !ok {
		return nil
	}
	return &kind
}

// sameGithubEventKind is Option<GithubEventKind> equality.
func sameGithubEventKind(a, b *core.GithubEventKind) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

type SessionClearState struct {
	ClearOrdinal    uint64
	ClearBoundaryMs *int64
}

// LoadSessionClearState is the session's /clear frontier and the time of its
// latest context boundary; false while its projection is rebuilding.
func LoadSessionClearState(sessionID string) (SessionClearState, bool, error) {
	c, err := openReader(DatabasePath())
	if err != nil {
		return SessionClearState{}, false, err
	}
	defer c.Close()
	tx, err := c.Begin()
	if err != nil {
		return SessionClearState{}, false, err
	}
	defer tx.Rollback()
	clearOrdinal, err := githubClearFrontierWith(tx, sessionID)
	if err != nil || clearOrdinal == nil {
		return SessionClearState{}, false, err
	}
	state := SessionClearState{ClearOrdinal: *clearOrdinal}
	var boundary int64
	err = tx.QueryRow("SELECT created_at_ms FROM materialized_transcript_items WHERE session_id=?1 AND stable_id GLOB ?2 ORDER BY position DESC LIMIT 1",
		sessionID, core.ContextBoundaryPrefix+"*").Scan(&boundary)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return SessionClearState{}, false, err
	default:
		state.ClearBoundaryMs = &boundary
	}
	return state, true, nil
}

type GithubSettledTool struct {
	StableID        string
	Position        uint64
	UpdateOrdinal   int64
	CreatedAtMs     int64
	LastChangedAtMs int64
	Call            acp.ToolCall
	TerminalOutputs []core.TerminalOutputRecord
}

type GithubToolScanBatch struct {
	Tools             []GithubSettledTool
	NextCursorOrdinal int64
	ClearOrdinal      uint64
}

// githubToolRow is one settled tool row a scan reads.
type githubToolRow struct {
	stableID        string
	position        uint64
	updateOrdinal   int64
	createdAtMs     int64
	lastChangedAtMs int64
	json            string
	offset          *uint64
	length          *uint32
}

func scanGithubToolRow(r *sql.Rows) (githubToolRow, error) {
	var row githubToolRow
	err := r.Scan(&row.stableID, &row.position, &row.updateOrdinal, &row.createdAtMs, &row.lastChangedAtMs, &row.json, &row.offset, &row.length)
	return row, err
}

// githubSettledTools decodes tool rows, reading spilled details and joining
// their full terminal output; a row that cannot be read is logged and
// skipped.
func githubSettledTools(tx Queryer, path, sessionID string, rows []githubToolRow, hydrateWarning string) ([]GithubSettledTool, error) {
	dataDir := dataDirFrom(path)
	var tools []GithubSettledTool
	for _, row := range rows {
		summary, err := core.DecodeTranscriptBody([]byte(row.json))
		if err != nil {
			slog.Warn("invalid GitHub tool body", "stable_id", row.stableID, "error", err.Error())
			continue
		}
		body := summary
		if row.offset != nil && row.length != nil {
			detail, err := ReadToolDetail(dataDir, sessionID, row.stableID, *row.offset, *row.length)
			if err != nil {
				slog.Warn("cannot read GitHub tool detail; using summary", "stable_id", row.stableID, "error", err.Error())
			} else {
				body = detail
			}
		}
		reason, err := hydrateFullToolTerminalOutputs(tx, dataDir, sessionID, row.stableID, &body)
		if err != nil {
			return nil, err
		}
		if reason != nil {
			slog.Warn("could not hydrate GitHub tool output", "detail", hydrateWarning, "stable_id", row.stableID, "reason", *reason)
		}
		tool, ok := body.(core.TranscriptBodyTool)
		if !ok {
			continue
		}
		call, err := tool.Call.Decode()
		if err != nil {
			slog.Warn("invalid GitHub tool call", "stable_id", row.stableID, "error", err.Error())
			continue
		}
		tools = append(tools, GithubSettledTool{
			StableID:        row.stableID,
			Position:        row.position,
			UpdateOrdinal:   row.updateOrdinal,
			CreatedAtMs:     row.createdAtMs,
			LastChangedAtMs: row.lastChangedAtMs,
			Call:            call,
			TerminalOutputs: tool.TerminalOutputs,
		})
	}
	return tools, nil
}

// GithubToolScanSkip identifies settled tool revisions above the durable cursor
// that the caller already scanned under ClearOrdinal.
type GithubToolScanSkip struct {
	ClearOrdinal uint64
	Seen         map[string]int64
}

type githubScanEligibility struct {
	sessionID    string
	scanned      int64
	clearOrdinal uint64
	latest       int64
}

// queryGithubScanEligibility is the single definition of whether a session's
// projection is caught up past its reset frontier and has materialized items
// beyond its durable GitHub tool scan cursor. Pass an empty sessionID to list
// every eligible session.
func queryGithubScanEligibility(q Queryer, sessionID string) ([]githubScanEligibility, error) {
	const prefix = `SELECT session_id, scanned, clear_ordinal, latest FROM (
		SELECT m.session_id AS session_id,
			COALESCE(c.scanned_update_ordinal, -1) AS scanned,
			COALESCE(r.through_ordinal, 0) AS clear_ordinal,
			(SELECT i.update_ordinal FROM materialized_transcript_items i
			 WHERE i.session_id = m.session_id
			 ORDER BY i.update_ordinal DESC LIMIT 1) AS latest
		FROM materialized_sessions m
		LEFT JOIN github_watch_tool_cursors c ON c.session_id = m.session_id
		LEFT JOIN mailbox_reset_frontiers r ON r.session_id = m.session_id
		WHERE m.applied_event_ordinal >= COALESCE(r.through_ordinal, 0)`
	const suffix = `) WHERE latest IS NOT NULL AND latest > scanned`
	var (
		rows *sql.Rows
		err  error
	)
	if sessionID == "" {
		rows, err = q.Query(prefix + suffix)
	} else {
		rows, err = q.Query(prefix+" AND m.session_id = ?1"+suffix, sessionID)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var results []githubScanEligibility
	for rows.Next() {
		var row githubScanEligibility
		if err := rows.Scan(&row.sessionID, &row.scanned, &row.clearOrdinal, &row.latest); err != nil {
			return nil, err
		}
		results = append(results, row)
	}
	return results, rows.Err()
}

// LoadGithubScanCandidateSessions returns the session IDs eligible for
// LoadGithubSessionToolBatchSkipping.
func LoadGithubScanCandidateSessions() (map[string]struct{}, error) {
	c, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer c.Close()
	rows, err := queryGithubScanEligibility(c, "")
	if err != nil {
		return nil, err
	}
	candidates := make(map[string]struct{}, len(rows))
	for _, row := range rows {
		candidates[row.sessionID] = struct{}{}
	}
	return candidates, nil
}

// LoadGithubSessionToolBatch is the session's newly settled tools past its
// scan cursor, and where the cursor may move; false when there is nothing
// new or the projection is rebuilding.
func LoadGithubSessionToolBatch(sessionID string) (GithubToolScanBatch, bool, error) {
	return LoadGithubSessionToolBatchSkipping(sessionID, nil)
}

// LoadGithubSessionToolBatchSkipping omits settled rows whose (stable_id,
// update_ordinal) match skip under the current clear frontier while keeping
// cursor advancement aligned with all settled rows past the durable cursor.
func LoadGithubSessionToolBatchSkipping(sessionID string, skip *GithubToolScanSkip) (GithubToolScanBatch, bool, error) {
	path := DatabasePath()
	c, err := openReader(path)
	if err != nil {
		return GithubToolScanBatch{}, false, err
	}
	defer c.Close()
	tx, err := c.Begin()
	if err != nil {
		return GithubToolScanBatch{}, false, err
	}
	defer tx.Rollback()
	eligible, err := queryGithubScanEligibility(tx, sessionID)
	if err != nil || len(eligible) == 0 {
		return GithubToolScanBatch{}, false, err
	}
	scanned := eligible[0].scanned
	clearVal := eligible[0].clearOrdinal
	clearOrdinal := &clearVal
	latest := eligible[0].latest
	after, err := lastMaterializedContextBoundary(tx, sessionID)
	if err != nil {
		return GithubToolScanBatch{}, false, err
	}
	var unsettled *int64
	if err := tx.QueryRow("SELECT MIN(update_ordinal) FROM materialized_transcript_items WHERE session_id=?1 AND update_ordinal>?2 AND item_kind='tool' AND settled=0 AND (?3 IS NULL OR position>?3)",
		sessionID, scanned, after).Scan(&unsettled); err != nil {
		return GithubToolScanBatch{}, false, err
	}
	var activeSkip map[string]int64
	if skip != nil && skip.ClearOrdinal == *clearOrdinal && len(skip.Seen) > 0 {
		activeSkip = skip.Seen
	}
	var rows []githubToolRow
	hasSkipped := false
	var maxSkipped int64
	if activeSkip == nil {
		rows, err = valuesQueryMap(tx, "SELECT stable_id,position,update_ordinal,created_at_ms,last_changed_at_ms,body_json,detail_offset,detail_len FROM materialized_transcript_items WHERE session_id=?1 AND item_kind='tool' AND settled=1 AND update_ordinal>?2 AND (?3 IS NULL OR position>?3) ORDER BY update_ordinal,position,stable_id",
			[]any{sessionID, scanned, after}, scanGithubToolRow)
		if err != nil {
			return GithubToolScanBatch{}, false, err
		}
	} else {
		metaRows, err := tx.Query("SELECT stable_id,update_ordinal FROM materialized_transcript_items WHERE session_id=?1 AND item_kind='tool' AND settled=1 AND update_ordinal>?2 AND (?3 IS NULL OR position>?3) ORDER BY update_ordinal,position,stable_id",
			sessionID, scanned, after)
		if err != nil {
			return GithubToolScanBatch{}, false, err
		}
		var unskippedIDs []string
		for metaRows.Next() {
			var stableID string
			var updateOrdinal int64
			if err := metaRows.Scan(&stableID, &updateOrdinal); err != nil {
				metaRows.Close()
				return GithubToolScanBatch{}, false, err
			}
			if seenOrdinal, ok := activeSkip[stableID]; ok && seenOrdinal == updateOrdinal {
				if !hasSkipped || updateOrdinal > maxSkipped {
					maxSkipped = updateOrdinal
					hasSkipped = true
				}
				continue
			}
			unskippedIDs = append(unskippedIDs, stableID)
		}
		if err := metaRows.Err(); err != nil {
			metaRows.Close()
			return GithubToolScanBatch{}, false, err
		}
		metaRows.Close()
		if len(unskippedIDs) > 0 {
			encodedIDs, err := json.Marshal(unskippedIDs)
			if err != nil {
				return GithubToolScanBatch{}, false, err
			}
			rows, err = valuesQueryMap(tx, "SELECT stable_id,position,update_ordinal,created_at_ms,last_changed_at_ms,body_json,detail_offset,detail_len FROM materialized_transcript_items WHERE session_id=?1 AND item_kind='tool' AND settled=1 AND update_ordinal>?2 AND (?3 IS NULL OR position>?3) AND stable_id IN (SELECT value FROM json_each(?4)) ORDER BY update_ordinal,position,stable_id",
				[]any{sessionID, scanned, after, string(encodedIDs)}, scanGithubToolRow)
			if err != nil {
				return GithubToolScanBatch{}, false, err
			}
		}
	}
	var tools []GithubSettledTool
	if len(rows) > 0 {
		tools, err = githubSettledTools(tx, path, sessionID, rows, "cannot hydrate full GitHub terminal output")
		if err != nil {
			return GithubToolScanBatch{}, false, err
		}
	}
	candidate := latest
	hasCandidate := false
	if hasSkipped {
		candidate = maxSkipped
		hasCandidate = true
	}
	for _, tool := range tools {
		if !hasCandidate || tool.UpdateOrdinal > candidate {
			candidate = tool.UpdateOrdinal
			hasCandidate = true
		}
	}
	next := candidate
	if unsettled != nil {
		next = min(candidate, core.SaturatingSubInt64(*unsettled, 1))
	}
	next = max(next, scanned)
	if len(tools) == 0 && next == scanned {
		return GithubToolScanBatch{}, false, nil
	}
	return GithubToolScanBatch{Tools: tools, NextCursorOrdinal: next, ClearOrdinal: *clearOrdinal}, true, nil
}

func AdvanceGithubToolCursor(sessionID string, scannedUpdateOrdinal int64, clearOrdinal uint64) error {
	_, err := submitDatabaseWrite("advance_github_tool_cursor", func(c *Connection) (struct{}, error) {
		tx, err := c.Begin()
		if err != nil {
			return struct{}{}, err
		}
		defer tx.Rollback()
		frontier, err := githubClearFrontierWith(tx, sessionID)
		if err != nil {
			return struct{}{}, err
		}
		if frontier != nil && *frontier == clearOrdinal {
			if _, err := tx.Exec("INSERT INTO github_watch_tool_cursors(session_id,scanned_update_ordinal,clear_ordinal) VALUES (?1,?2,?3) ON CONFLICT(session_id) DO UPDATE SET scanned_update_ordinal=MAX(github_watch_tool_cursors.scanned_update_ordinal,excluded.scanned_update_ordinal) WHERE github_watch_tool_cursors.clear_ordinal=excluded.clear_ordinal",
				sessionID, scannedUpdateOrdinal, int64(clearOrdinal)); err != nil {
				return struct{}{}, err
			}
		}
		return struct{}{}, tx.Commit()
	})
	return err
}

// HasUnsettledToolsBefore: a pending tool begun before the candidate could
// still publish its create URL.
func HasUnsettledToolsBefore(sessionID string, cutoffMs int64) (bool, error) {
	c, err := openReader(DatabasePath())
	if err != nil {
		return false, err
	}
	defer c.Close()
	after, err := lastMaterializedContextBoundary(c, sessionID)
	if err != nil {
		return false, err
	}
	var exists bool
	err = c.QueryRow("SELECT EXISTS(SELECT 1 FROM materialized_transcript_items WHERE session_id=?1 AND item_kind='tool' AND settled=0 AND created_at_ms<=?2 AND (?3 IS NULL OR position>?3))",
		sessionID, cutoffMs, after).Scan(&exists)
	return exists, err
}

// LoadGithubOverlappingToolItems is the settled tools whose execution
// overlaps the second containing a feed item.
func LoadGithubOverlappingToolItems(sessionID string, atMs int64) ([]GithubSettledTool, error) {
	path := DatabasePath()
	c, err := openReader(path)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	tx, err := c.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	after, err := lastMaterializedContextBoundary(tx, sessionID)
	if err != nil {
		return nil, err
	}
	rows, err := valuesQueryMap(tx, "SELECT stable_id,position,update_ordinal,created_at_ms,last_changed_at_ms,body_json,detail_offset,detail_len FROM materialized_transcript_items WHERE session_id=?1 AND item_kind='tool' AND settled=1 AND created_at_ms<=?2 AND last_changed_at_ms>=?3 AND (?4 IS NULL OR position>?4) ORDER BY update_ordinal,position,stable_id",
		[]any{sessionID, core.SaturatingAddInt64(atMs, 1000), core.SaturatingSubInt64(atMs, 1000), after}, scanGithubToolRow)
	if err != nil {
		return nil, err
	}
	return githubSettledTools(tx, path, sessionID, rows, "cannot hydrate GitHub terminal output")
}
