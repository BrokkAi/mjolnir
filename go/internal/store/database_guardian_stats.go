// Port of mj-store/src/database/guardian_stats.rs.

package store

import (
	"database/sql"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// RecordGuardianReview records one finished daemon review in the default
// store.
func RecordGuardianReview(record *core.GuardianReviewRecord) error {
	return RecordGuardianReviewAt(DatabasePath(), record)
}

func RecordGuardianReviewAt(path string, record *core.GuardianReviewRecord) error {
	connection, err := openWritable(path)
	if err != nil {
		return err
	}
	defer connection.Close()
	var elapsed *int64
	if record.Stage1ElapsedMs != nil {
		if *record.Stage1ElapsedMs > math.MaxInt64 {
			return fmt.Errorf("out of range integral type conversion attempted")
		}
		converted := int64(*record.Stage1ElapsedMs)
		elapsed = &converted
	}
	_, err = connection.Exec(
		"INSERT INTO guardian_reviews(session_id,request_id,created_at_ms,harness,stage,outcome,stage1_status,stage1_elapsed_ms) VALUES ($1,$2,$3,$4,$5,$6,$7,$8) ON CONFLICT DO NOTHING",
		record.SessionID, record.RequestID, record.CreatedAtMs, record.Harness.ID(), string(record.Stage), string(record.Outcome), string(record.Stage1Status), elapsed)
	return err
}

// LoadGuardianStats is the default store's recorded reviews: totals, then
// each provider with a review, busiest first.
func LoadGuardianStats() (core.GuardianStats, error) {
	return LoadGuardianStatsFrom(DatabasePath())
}

func LoadGuardianStatsFrom(path string) (core.GuardianStats, error) {
	connection, err := openReader(path)
	if err != nil {
		return core.GuardianStats{}, err
	}
	defer connection.Close()
	tx, err := connection.Begin()
	if err != nil {
		return core.GuardianStats{}, err
	}
	defer tx.Rollback()
	rows, err := tx.Query("SELECT harness, stage, stage1_elapsed_ms FROM guardian_reviews")
	if err != nil {
		return core.GuardianStats{}, err
	}
	type counts struct {
		local, stage2 uint64
		latency       []uint64
	}
	providers := map[string]*counts{}
	var allLatency []uint64
	for rows.Next() {
		var harness, stage string
		var elapsed sql.NullInt64
		if err := rows.Scan(&harness, &stage, &elapsed); err != nil {
			rows.Close()
			return core.GuardianStats{}, err
		}
		if elapsed.Valid && elapsed.Int64 < 0 {
			rows.Close()
			return core.GuardianStats{}, fmt.Errorf("Integer %d out of range for u64", elapsed.Int64)
		}
		entry := providers[harness]
		if entry == nil {
			entry = &counts{}
			providers[harness] = entry
		}
		switch stage {
		case "local":
			entry.local++
		case "stage2":
			entry.stage2++
		default:
			continue
		}
		if elapsed.Valid {
			entry.latency = append(entry.latency, uint64(elapsed.Int64))
			allLatency = append(allLatency, uint64(elapsed.Int64))
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return core.GuardianStats{}, err
	}
	if err := rows.Close(); err != nil {
		return core.GuardianStats{}, err
	}
	var stats core.GuardianStats
	// A BTreeMap iterates by key.
	harnesses := make([]string, 0, len(providers))
	for harness := range providers {
		harnesses = append(harnesses, harness)
	}
	slices.Sort(harnesses)
	for _, harness := range harnesses {
		entry := providers[harness]
		if entry.local+entry.stage2 == 0 {
			continue
		}
		displayName := harness
		for _, kind := range core.HarnessKindAll {
			if kind.ID() == harness {
				displayName = kind.DisplayName()
				break
			}
		}
		average, p50 := guardianLatencyStats(entry.latency)
		stats.TotalReviews += entry.local + entry.stage2
		stats.LocalReviews += entry.local
		stats.Stage2Reviews += entry.stage2
		stats.LocalScored += uint64(len(entry.latency))
		stats.Providers = append(stats.Providers, core.GuardianProviderStats{
			Harness:           harness,
			DisplayName:       displayName,
			TotalReviews:      entry.local + entry.stage2,
			LocalReviews:      entry.local,
			Stage2Reviews:     entry.stage2,
			LocalScored:       uint64(len(entry.latency)),
			AvgLocalLatencyMs: average,
			P50LocalLatencyMs: p50,
		})
	}
	order := func(name string) int {
		for position, kind := range core.HarnessKindAll {
			if kind.ID() == name {
				return position
			}
		}
		return math.MaxInt
	}
	sort.SliceStable(stats.Providers, func(i, j int) bool {
		a, b := stats.Providers[i], stats.Providers[j]
		if a.TotalReviews != b.TotalReviews {
			return a.TotalReviews > b.TotalReviews
		}
		if orderA, orderB := order(a.Harness), order(b.Harness); orderA != orderB {
			return orderA < orderB
		}
		return strings.Compare(a.Harness, b.Harness) < 0
	})
	stats.AvgLocalLatencyMs, stats.P50LocalLatencyMs = guardianLatencyStats(allLatency)
	return stats, nil
}

// guardianLatencyStats is the mean and the median (the mean of the two
// middle values for an even count, in integer arithmetic) of values, which
// it sorts; none for no values.
func guardianLatencyStats(values []uint64) (*float64, *uint64) {
	if len(values) == 0 {
		return nil, nil
	}
	slices.Sort(values)
	n := len(values)
	var sum float64
	for _, value := range values {
		sum += float64(value)
	}
	average := sum / float64(n)
	a := values[(n-1)/2]
	b := values[n/2]
	p50 := a + (b-a)/2
	return &average, &p50
}
