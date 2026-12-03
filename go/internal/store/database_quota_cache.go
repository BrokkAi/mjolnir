// Port of mj-store/src/database/quota_cache.rs.

package store

import (
	"database/sql"
	"encoding/json"
	"fmt"

	"github.com/BrokkAi/mjolnir/go/internal/client"
)

func LoadQuotaCache(identity string) (*client.ProfileQuota, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	return quotaCacheLoad(connection, identity)
}

// quotaCacheLoad is the cached reset windows for identity (Rust's
// quota_cache::load).
func quotaCacheLoad(conn Queryer, identity string) (*client.ProfileQuota, error) {
	var body string
	found, err := valuesOptional(conn.QueryRow("SELECT body FROM quota_reset_cache WHERE identity = ?1", identity).Scan(&body))
	if err != nil || !found {
		return nil, err
	}
	var quota client.ProfileQuota
	if err := json.Unmarshal([]byte(body), &quota); err != nil {
		return nil, fmt.Errorf("decode cached quota resets: %w", err)
	}
	return &quota, nil
}

// LoadQuotaHistorySince is the probes saved for one configuration of a
// profile at or after since, newest first, failed ones included.
func LoadQuotaHistorySince(identity, profileID string, since uint64) ([]client.ProfileQuota, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	return quotaCacheHistorySince(connection, identity, profileID, since)
}

// quotaCacheHistorySince is Rust's quota_cache::history_since.
func quotaCacheHistorySince(conn Queryer, identity, profileID string, since uint64) ([]client.ProfileQuota, error) {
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
	history := make([]client.ProfileQuota, 0, len(bodies))
	for _, body := range bodies {
		var quota client.ProfileQuota
		if err := json.Unmarshal([]byte(body), &quota); err != nil {
			return nil, fmt.Errorf("decode stored quota probe: %w", err)
		}
		history = append(history, quota)
	}
	return history, nil
}

// LoadQuotaHistoryBracketing is the probes that measure consumption over
// since..=until, oldest first: the nearest probe before since that readable
// accepts, every probe inside the span (readable or not), and the nearest
// accepted probe after until. The caller decides what a readable probe is (a
// failed probe or one without the reading it needs cannot stand for the
// state at the span's edge), so no reading semantics live here. Each edge
// walks the stored probes outward from the span in
// `quota_history_profile_time` order and stops at the first accepted one: no
// lookback is assumed and no history beyond that probe is decoded. An edge
// with no accepted probe is absent, and the caller treats the span as not
// bracketed there.
func LoadQuotaHistoryBracketing(identity, profileID string, since, until uint64, readable func(*client.ProfileQuota) bool) ([]client.ProfileQuota, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	return quotaCacheHistoryBracketing(connection, identity, profileID, since, until, readable)
}

// quotaCacheHistoryBracketing is Rust's quota_cache::history_bracketing.
func quotaCacheHistoryBracketing(conn Queryer, identity, profileID string, since, until uint64, readable func(*client.ProfileQuota) bool) ([]client.ProfileQuota, error) {
	for _, bound := range []uint64{since, until} {
		if bound > 1<<63-1 {
			return nil, fmt.Errorf("integer %d is too large to fit into an SQLite INTEGER", bound)
		}
	}
	decode := func(body string) (client.ProfileQuota, error) {
		var quota client.ProfileQuota
		if err := json.Unmarshal([]byte(body), &quota); err != nil {
			return quota, fmt.Errorf("decode stored quota probe: %w", err)
		}
		return quota, nil
	}
	edge := func(comparison, order string, bound uint64) (*client.ProfileQuota, error) {
		rows, err := conn.Query(fmt.Sprintf(`SELECT body FROM quota_history
             WHERE profile_id = ?1 AND identity = ?2 AND sampled_at_epoch_seconds %s ?3
             ORDER BY sampled_at_epoch_seconds %s, id %s`, comparison, order, order), profileID, identity, int64(bound))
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
	before, err := edge("<", "DESC", since)
	if err != nil {
		return nil, err
	}
	within, err := valuesQueryMap(conn, `SELECT body FROM quota_history
             WHERE profile_id = ?1 AND identity = ?2
               AND sampled_at_epoch_seconds >= ?3 AND sampled_at_epoch_seconds <= ?4
             ORDER BY sampled_at_epoch_seconds ASC, id ASC`, []any{profileID, identity, int64(since), int64(until)},
		func(rows *sql.Rows) (string, error) {
			var body string
			err := rows.Scan(&body)
			return body, err
		})
	if err != nil {
		return nil, err
	}
	after, err := edge(">", "ASC", until)
	if err != nil {
		return nil, err
	}
	history := []client.ProfileQuota{}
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

// SaveQuotaReport saves a fresh probe and, on success, its reset cache in one
// transaction. Called on a blocking task through the only database writer.
func SaveQuotaReport(identity string, report *client.ProfileQuota) error {
	// The writer runs the job before this returns, so the caller's report
	// stays unchanged while it does.
	_, err := submitDatabaseWrite("save_quota_report", func(connection *Connection) (struct{}, error) {
		return struct{}{}, quotaCacheSaveReport(connection, identity, report)
	})
	return err
}

// quotaCacheSaveReport is Rust's quota_cache::save_report.
func quotaCacheSaveReport(conn *Connection, identity string, report *client.ProfileQuota) error {
	transaction, err := conn.BeginWith(TransactionImmediate)
	if err != nil {
		return err
	}
	defer transaction.Rollback()
	body, err := databaseMarshalJSON(report)
	if err != nil {
		return err
	}
	if report.RefreshedAtEpochSeconds > 1<<63-1 {
		return fmt.Errorf("integer %d is too large to fit into an SQLite INTEGER", report.RefreshedAtEpochSeconds)
	}
	// Preserve the observation before the reset cache fills missing fields.
	// Distinct probes can have identical values and timestamps.
	if _, err := transaction.Exec(`INSERT INTO quota_history(identity, profile_id, harness, sampled_at_epoch_seconds, body)
         VALUES (?1, ?2, ?3, ?4, ?5)`,
		identity, report.ProfileID, report.Harness.ID(), int64(report.RefreshedAtEpochSeconds), string(body)); err != nil {
		return err
	}
	if report.Error != nil {
		return transaction.Commit()
	}
	merged := *report
	merged.Windows = append([]client.QuotaWindow(nil), report.Windows...)
	if !report.IsUsagePriced() {
		previous, err := quotaCacheLoad(transaction, identity)
		if err != nil {
			return err
		}
		if previous != nil {
			client.MergeResetWindows(&merged.Windows, previous.Windows)
		}
	}
	mergedBody, err := databaseMarshalJSON(&merged)
	if err != nil {
		return err
	}
	if _, err := transaction.Exec("INSERT INTO quota_reset_cache(identity, body) VALUES (?1, ?2) ON CONFLICT(identity) DO UPDATE SET body = excluded.body",
		identity, string(mergedBody)); err != nil {
		return err
	}
	return transaction.Commit()
}
