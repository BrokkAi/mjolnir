// Port of mj-store/src/database/quota_cache.rs.

package store

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"math"

	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// LoadQuotaSnapshots lists the last successful observation per identity, or
// the verification refusal that followed it.
// Saving a usable history sample updates this table in the same transaction,
// so even retired profiles can be found without scanning the full history.
func LoadQuotaSnapshots() (map[string]*wiretypes.ProfileQuota, error) {
	conn, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	rows, err := conn.Query("SELECT identity, body FROM quota_reset_cache")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	snapshots := map[string]*wiretypes.ProfileQuota{}
	for rows.Next() {
		var identity, body string
		if err := rows.Scan(&identity, &body); err != nil {
			return nil, err
		}
		var quota wiretypes.ProfileQuota
		if err := json.Unmarshal([]byte(body), &quota); err != nil {
			return nil, fmt.Errorf("decode cached quota resets: %w", err)
		}
		snapshots[identity] = &quota
	}
	return snapshots, rows.Err()
}

func LoadQuotaCache(identity string) (*wiretypes.ProfileQuota, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	return quotaCacheLoad(connection, identity)
}

// quotaCacheLoad is the cached reset windows for identity (Rust's
// quota_cache::load).
func quotaCacheLoad(conn Queryer, identity string) (*wiretypes.ProfileQuota, error) {
	var body string
	found, err := valuesOptional(conn.QueryRow("SELECT body FROM quota_reset_cache WHERE identity = ?1", identity).Scan(&body))
	if err != nil || !found {
		return nil, err
	}
	var quota wiretypes.ProfileQuota
	if err := json.Unmarshal([]byte(body), &quota); err != nil {
		return nil, fmt.Errorf("decode cached quota resets: %w", err)
	}
	return &quota, nil
}

// LoadQuotaPublication returns the merged cache windows but distinguishes
// an account observed by the probe from the owner of borrowed windows.
func LoadQuotaPublication(identity string) (*wiretypes.ProfileQuota, error) {
	tx, done, err := openReadSnapshot(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer done()
	cached, err := quotaCacheLoad(tx, identity)
	if err != nil || cached == nil ||
		cached.AccountIdentityHash == nil || *cached.AccountIdentityHash == "" {
		return cached, err
	}

	// A failure can follow a success or verification refusal in the same second.
	// Walk just that second in reverse insertion order on quota_history_profile_time.
	var observed string
	found, err := valuesOptional(tx.QueryRow(`SELECT coalesce(json_extract(body, '$.account_identity_hash'), '')
		FROM quota_history
		WHERE profile_id = ?1 AND sampled_at_epoch_seconds = ?2 AND identity = ?3
		  AND (json_extract(body, '$.error') IS NULL OR json_extract(body, '$.account_verification_url') IS NOT NULL)
		ORDER BY id DESC LIMIT 1`, cached.ProfileID, cached.RefreshedAtEpochSeconds, identity).Scan(&observed))
	if err != nil {
		return nil, err
	}
	// Caches predating history retain their original account.
	if found && observed == "" {
		cached.BorrowedAccountIdentityHash = cached.AccountIdentityHash
		cached.AccountIdentityHash = nil
	}
	return cached, nil
}

// LoadQuotaHistorySince is the probes saved for one configuration of a
// profile at or after since, newest first, failed ones included.
func LoadQuotaHistorySince(identity, profileID string, since uint64) ([]wiretypes.ProfileQuota, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	return quotaCacheHistorySince(connection, identity, profileID, since)
}

// quotaCacheHistorySince is Rust's quota_cache::history_since.
func quotaCacheHistorySince(conn Queryer, identity, profileID string, since uint64) ([]wiretypes.ProfileQuota, error) {
	if since > 1<<63-1 {
		return nil, fmt.Errorf("integer %d is too large to fit into an SQLite INTEGER", since)
	}
	bodies, err := valuesQueryMap(conn, `SELECT body FROM quota_history
             WHERE profile_id = ?1 AND sampled_at_epoch_seconds >= ?2 AND identity = ?3
             ORDER BY sampled_at_epoch_seconds DESC, id DESC`, []any{profileID, int64(since), identity},
		func(rows *sql.Rows) (string, error) {
			var body string
			err := rows.Scan(&body)
			return body, err
		})
	if err != nil {
		return nil, err
	}
	history := make([]wiretypes.ProfileQuota, 0, len(bodies))
	for _, body := range bodies {
		var quota wiretypes.ProfileQuota
		if err := json.Unmarshal([]byte(body), &quota); err != nil {
			return nil, fmt.Errorf("decode stored quota probe: %w", err)
		}
		history = append(history, quota)
	}
	return history, nil
}

// LoadQuotaHistoryBracketing is the probes that measure consumption over
// since..until (epoch seconds, until exclusive), oldest first: the nearest
// probe before since that readable accepts, every probe inside the span
// (readable or not), and the nearest accepted probe at or after until. The
// caller decides what a readable probe is (a failed probe or one without the
// reading it needs cannot stand for the state at the span's edge), so no
// reading semantics live here. Each edge is searched only within edgeReach
// seconds of the span, on `quota_history_profile_time`, walking outward and
// stopping at the first accepted probe; the caller states the reach its
// measurement is meaningful over, so nothing older or newer is read or
// decoded. An edge with no accepted probe in reach is absent, and the caller
// treats the span as not bracketed there.
func LoadQuotaHistoryBracketing(identity, profileID string, since, until, edgeReach uint64, readable func(*wiretypes.ProfileQuota) bool) ([]wiretypes.ProfileQuota, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	return quotaCacheHistoryBracketing(connection, identity, profileID, since, until, edgeReach, readable)
}

// quotaCacheHistoryBracketing is Rust's quota_cache::history_bracketing.
func quotaCacheHistoryBracketing(conn Queryer, identity, profileID string, since, until, edgeReach uint64, readable func(*wiretypes.ProfileQuota) bool) ([]wiretypes.ProfileQuota, error) {
	sqliteInteger := func(bound uint64) (int64, error) {
		if bound > 1<<63-1 {
			return 0, fmt.Errorf("integer %d is too large to fit into an SQLite INTEGER", bound)
		}
		return int64(bound), nil
	}
	decode := func(body string) (wiretypes.ProfileQuota, error) {
		var quota wiretypes.ProfileQuota
		if err := json.Unmarshal([]byte(body), &quota); err != nil {
			return quota, fmt.Errorf("decode stored quota probe: %w", err)
		}
		return quota, nil
	}
	edge := func(span, order string, bounds [2]uint64) (*wiretypes.ProfileQuota, error) {
		first, err := sqliteInteger(bounds[0])
		if err != nil {
			return nil, err
		}
		second, err := sqliteInteger(bounds[1])
		if err != nil {
			return nil, err
		}
		rows, err := conn.Query(fmt.Sprintf(`SELECT body FROM quota_history
             WHERE profile_id = ?1 AND identity = ?2 AND %s
             ORDER BY sampled_at_epoch_seconds %s, id %s`, span, order, order), profileID, identity, first, second)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var body string
			if err := rows.Scan(&body); err != nil {
				return nil, err
			}
			probe, err := decode(body)
			if err != nil {
				return nil, err
			}
			if readable(&probe) {
				return &probe, nil
			}
		}
		return nil, rows.Err()
	}
	saturatingSub := func(a, b uint64) uint64 {
		if b > a {
			return 0
		}
		return a - b
	}
	saturatingAdd := func(a, b uint64) uint64 {
		if a > math.MaxUint64-b {
			return math.MaxUint64
		}
		return a + b
	}
	before, err := edge("sampled_at_epoch_seconds < ?3 AND sampled_at_epoch_seconds >= ?4", "DESC",
		[2]uint64{since, saturatingSub(since, edgeReach)})
	if err != nil {
		return nil, err
	}
	sinceValue, err := sqliteInteger(since)
	if err != nil {
		return nil, err
	}
	untilValue, err := sqliteInteger(until)
	if err != nil {
		return nil, err
	}
	within, err := valuesQueryMap(conn, `SELECT body FROM quota_history
             WHERE profile_id = ?1 AND identity = ?2
               AND sampled_at_epoch_seconds >= ?3 AND sampled_at_epoch_seconds < ?4
             ORDER BY sampled_at_epoch_seconds ASC, id ASC`, []any{profileID, identity, sinceValue, untilValue},
		func(rows *sql.Rows) (string, error) {
			var body string
			err := rows.Scan(&body)
			return body, err
		})
	if err != nil {
		return nil, err
	}
	after, err := edge("sampled_at_epoch_seconds >= ?3 AND sampled_at_epoch_seconds <= ?4", "ASC",
		[2]uint64{until, saturatingAdd(until, edgeReach)})
	if err != nil {
		return nil, err
	}
	history := []wiretypes.ProfileQuota{}
	if before != nil {
		history = append(history, *before)
	}
	for _, body := range within {
		probe, err := decode(body)
		if err != nil {
			return nil, err
		}
		history = append(history, probe)
	}
	if after != nil {
		history = append(history, *after)
	}
	return history, nil
}

func LoadPreferredProfiles() (map[string]struct{}, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	return quotaCacheLoadPreferred(connection)
}

// quotaCacheLoadPreferred is Rust's quota_cache::load_preferred.
func quotaCacheLoadPreferred(conn Queryer) (map[string]struct{}, error) {
	profiles, err := valuesQueryMap(conn, "SELECT profile_id FROM quota_preferred_profiles", nil, func(rows *sql.Rows) (string, error) {
		var profile string
		err := rows.Scan(&profile)
		return profile, err
	})
	if err != nil {
		return nil, err
	}
	preferred := make(map[string]struct{}, len(profiles))
	for _, profile := range profiles {
		preferred[profile] = struct{}{}
	}
	return preferred, nil
}

func SetPreferredProfile(profileID string, preferred bool) error {
	_, err := submitDatabaseWrite("set_preferred_profile", func(connection *Connection) (struct{}, error) {
		return struct{}{}, quotaCacheSetPreferred(connection, profileID, preferred)
	})
	return err
}

// quotaCacheSetPreferred is Rust's quota_cache::set_preferred.
func quotaCacheSetPreferred(conn Queryer, profileID string, preferred bool) error {
	query := "DELETE FROM quota_preferred_profiles WHERE profile_id = ?1"
	if preferred {
		query = "INSERT OR IGNORE INTO quota_preferred_profiles(profile_id) VALUES (?1)"
	}
	_, err := conn.Exec(query, profileID)
	return err
}

// QuotaReportSource describes where a reading came from for one cache merge.
type QuotaReportSource struct {
	// Older Muse probes used the login home hash when Meta omitted the email.
	LegacyHomeHash *string
	// Idle Muse probes can carry the previous week before the store sees them.
	BorrowedWeek bool
}

// SaveQuotaReport saves a fresh probe and, on success, its reset cache in one transaction.
func SaveQuotaReport(identity string, report *wiretypes.ProfileQuota) error {
	_, err := SaveQuotaReportWithSource(identity, report, QuotaReportSource{})
	return err
}

// SaveQuotaReportWithSource returns the owner of borrowed windows, if
// known, so a live publication can enforce the same boundary as a restart.
func SaveQuotaReportWithSource(identity string, report *wiretypes.ProfileQuota, source QuotaReportSource) (*string, error) {
	return submitDatabaseWrite("save_quota_report", func(connection *Connection) (*string, error) {
		return quotaCacheSaveReport(connection, identity, report, source)
	})
}

func quotaCacheSaveReport(conn *Connection, identity string, report *wiretypes.ProfileQuota, source QuotaReportSource) (*string, error) {
	transaction, err := conn.BeginWith(TransactionImmediate)
	if err != nil {
		return nil, err
	}
	defer transaction.Rollback()
	body, err := databaseMarshalJSON(report)
	if err != nil {
		return nil, err
	}
	if report.RefreshedAtEpochSeconds > 1<<63-1 {
		return nil, fmt.Errorf("integer %d is too large to fit into an SQLite INTEGER", report.RefreshedAtEpochSeconds)
	}
	// Preserve the observation before the reset cache fills missing fields.
	// Distinct probes can have identical values and timestamps.
	if _, err := transaction.Exec(`INSERT INTO quota_history(identity, profile_id, harness, sampled_at_epoch_seconds, body)
         VALUES (?1, ?2, ?3, ?4, ?5)`,
		identity, report.ProfileID, report.Harness.ID(), int64(report.RefreshedAtEpochSeconds), string(body)); err != nil {
		return nil, err
	}
	// An identified account change invalidates the old resets even when
	// the new probe failed. Verification refusals themselves are durable.
	failed := report.Error != nil && report.AccountVerificationURL == nil
	var previous *wiretypes.ProfileQuota
	if !report.IsUsagePriced() && (!failed || report.AccountIdentityHash != nil) {
		previous, err = quotaCacheLoad(transaction, identity)
		if err != nil {
			return nil, err
		}
	}
	// The legacy Muse home hash is not provider account evidence.
	if previous != nil && source.LegacyHomeHash != nil && previous.AccountIdentityHash != nil && *previous.AccountIdentityHash == *source.LegacyHomeHash {
		previous.AccountIdentityHash = nil
	}
	conflict := report.ConflictsWithAccount(previous)
	if failed {
		if conflict {
			if _, err := transaction.Exec("DELETE FROM quota_reset_cache WHERE identity = ?1", identity); err != nil {
				return nil, err
			}
		}
		return nil, transaction.Commit()
	}
	var borrowed *string
	merged := *report
	merged.Windows = append([]wiretypes.QuotaWindow(nil), report.Windows...)
	if previous != nil && !conflict {
		restored := wiretypes.MergeResetWindows(&merged.Windows, previous.Windows)
		// An appended window can carry usage even without a reset. Keep
		// its owner so a later account switch invalidates the borrowed data.
		if (restored || source.BorrowedWeek || len(merged.Windows) != len(report.Windows)) &&
			(merged.AccountIdentityHash == nil || *merged.AccountIdentityHash == "") &&
			previous.AccountIdentityHash != nil && *previous.AccountIdentityHash != "" {
			borrowed = previous.AccountIdentityHash
			merged.AccountIdentityHash = borrowed
		}
	}
	mergedBody, err := databaseMarshalJSON(&merged)
	if err != nil {
		return nil, err
	}
	if _, err := transaction.Exec("INSERT INTO quota_reset_cache(identity, body) VALUES (?1, ?2) ON CONFLICT(identity) DO UPDATE SET body = excluded.body",
		identity, string(mergedBody)); err != nil {
		return nil, err
	}
	return borrowed, transaction.Commit()
}
