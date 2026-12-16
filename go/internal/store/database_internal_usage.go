package store

import (
	"database/sql"
	"errors"
	"fmt"
	"math"
	"math/bits"
	"slices"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// RecordInternalInferenceUsage records one successful internal model call in
// the default store. It reports whether this is the first call for that
// session, profile and purpose, which is what triggers the one-time notice.
func RecordInternalInferenceUsage(record *core.InternalInferenceUsage) (bool, error) {
	return submitDatabaseWrite("record internal inference usage", func(connection *Connection) (bool, error) {
		return recordInternalInferenceUsageWith(connection, record)
	})
}

// RecordInternalInferenceUsageAt is RecordInternalInferenceUsage for a store
// path, used by tests.
func RecordInternalInferenceUsageAt(path string, record *core.InternalInferenceUsage) (bool, error) {
	connection, err := open(path)
	if err != nil {
		return false, err
	}
	defer connection.Close()
	return recordInternalInferenceUsageWith(connection, record)
}

func recordInternalInferenceUsageWith(connection *Connection, record *core.InternalInferenceUsage) (bool, error) {
	tx, err := connection.BeginWith(TransactionImmediate)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	first := true
	if record.SessionID != nil && *record.SessionID != "" {
		var previous int64
		if err := tx.QueryRow(`SELECT count(*) FROM internal_inference_usage
            WHERE session_id = ?1 AND profile_id = ?2 AND purpose = ?3`,
			*record.SessionID, record.ProfileID, string(record.Purpose)).Scan(&previous); err != nil {
			return false, err
		}
		first = previous == 0
	}
	elapsed := record.ElapsedMs
	if elapsed > math.MaxInt64 {
		elapsed = math.MaxInt64
	}
	var session any
	if record.SessionID != nil {
		session = *record.SessionID
	}
	if _, err := tx.Exec(`INSERT INTO internal_inference_usage(
        created_at_ms, purpose, profile_id, model, session_id,
        input_tokens, output_tokens, thought_tokens, cached_read_tokens,
        cached_write_tokens, elapsed_ms)
        VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7, ?8, ?9, ?10, ?11)`,
		record.CreatedAtMs, string(record.Purpose), record.ProfileID, record.Model, session,
		record.InputTokens, record.OutputTokens, record.ThoughtTokens,
		record.CachedReadTokens, record.CachedWriteTokens, elapsed); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return first, nil
}

// LoadSessionProfile is the profile a session was last recorded on, and
// whether the session exists. It is a small read for attribution notices.
func LoadSessionProfile(sessionID string) (string, bool, error) {
	connection, done, err := openReadSnapshot(DatabasePath())
	if err != nil {
		return "", false, err
	}
	defer done()
	var profile string
	err = connection.QueryRow(`SELECT last_profile FROM sessions WHERE session_id = ?1`, sessionID).Scan(&profile)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return profile, true, nil
}

// loadInternalUsageIntoReport adds Mjolnir's own model usage in the selected
// intervals to report. It is called inside the usage report's read
// transaction.
func loadInternalUsageIntoReport(tx Queryer, query *core.SessionUsageQuery, intervals [][2]int64, sinceMs, nowMs, graphStart int64, report *core.SessionUsageReport) error {
	if len(intervals) == 0 {
		return nil
	}
	type groupKey struct {
		profile string
		purpose core.InternalUsePurpose
	}
	type group struct {
		calls  uint64
		models usageModelGroups
	}
	type row struct {
		createdAt                 int64
		purpose, profileID, model string
		input, output, thought    uint64
		cachedRead, cachedWrite   uint64
	}
	rows, err := tx.Query(`SELECT created_at_ms, purpose, profile_id, model,
        input_tokens, output_tokens, thought_tokens, cached_read_tokens,
        cached_write_tokens
        FROM internal_inference_usage
        WHERE created_at_ms >= ?1 AND created_at_ms <= ?2`,
		min(sinceMs, graphStart), nowMs)
	if err != nil {
		return err
	}
	var collected []row
	for rows.Next() {
		var entry row
		if err := rows.Scan(&entry.createdAt, &entry.purpose, &entry.profileID, &entry.model,
			&entry.input, &entry.output, &entry.thought, &entry.cachedRead, &entry.cachedWrite); err != nil {
			rows.Close()
			return err
		}
		collected = append(collected, entry)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	groups := map[groupKey]*group{}
	profiles := map[string]struct{}{}
	for _, entry := range collected {
		inRows := false
		for _, interval := range intervals {
			if interval[0] <= entry.createdAt && entry.createdAt <= interval[1] {
				inRows = true
				break
			}
		}
		if !inRows {
			continue
		}
		profileID := entry.profileID
		if !query.IncludesProfile(&profileID, report.ProfileProviders) {
			continue
		}
		purpose := core.InternalUsePurpose(entry.purpose)
		switch purpose {
		case core.InternalUseGuardian, core.InternalUseCompaction, core.InternalUseUtility:
		default:
			return fmt.Errorf("unknown internal inference purpose %q", entry.purpose)
		}
		profiles[profileID] = struct{}{}
		key := groupKey{profile: profileID, purpose: purpose}
		current := groups[key]
		if current == nil {
			current = &group{models: usageModelGroups{}}
			groups[key] = current
		}
		current.calls++
		totals, err := internalUsageTotals(entry.input, entry.output, entry.thought, entry.cachedRead, entry.cachedWrite)
		if err != nil {
			return err
		}
		cost, err := estimateInternalUsageCost(entry.model, entry.input, entry.output, entry.thought, entry.cachedRead, entry.cachedWrite)
		if err != nil {
			return err
		}
		model := entry.model
		if err := current.models.add(&model, cost, totals); err != nil {
			return err
		}
	}
	for profile := range profiles {
		if !slices.Contains(report.Profiles, profile) {
			report.Profiles = append(report.Profiles, profile)
		}
	}
	slices.Sort(report.Profiles)
	keys := make([]groupKey, 0, len(groups))
	for key := range groups {
		keys = append(keys, key)
	}
	slices.SortFunc(keys, func(a, b groupKey) int {
		if order := strings.Compare(a.profile, b.profile); order != 0 {
			return order
		}
		return strings.Compare(string(a.purpose), string(b.purpose))
	})
	for _, key := range keys {
		current := groups[key]
		models := current.models.sorted()
		cost, err := usageSumCosts(models, "internal inference cost overflow")
		if err != nil {
			return err
		}
		report.InternalUsage = append(report.InternalUsage, core.InternalInferenceUsageEstimate{
			Profile:      key.profile,
			Purpose:      key.purpose,
			Calls:        current.calls,
			Models:       models,
			CostUsdTicks: cost,
		})
		if report.CostUsdTicks, err = core.AddCost(report.CostUsdTicks, cost); err != nil {
			return err
		}
	}
	slices.SortStableFunc(report.InternalUsage, func(a, b core.InternalInferenceUsageEstimate) int {
		if order := core.DescendingCost(a.CostUsdTicks, b.CostUsdTicks); order != 0 {
			return order
		}
		if order := strings.Compare(a.Profile, b.Profile); order != 0 {
			return order
		}
		return strings.Compare(string(a.Purpose), string(b.Purpose))
	})
	return nil
}

func internalUsageTotals(input, output, thought, cachedRead, cachedWrite uint64) (map[string]core.UsageCounterTotal, error) {
	// Saturating sum mirrors anvilclient.TokenUsage.TotalTokens.
	sum := func(values ...uint64) uint64 {
		var result uint64
		for _, value := range values {
			if result+value < result {
				return math.MaxUint64
			}
			result += value
		}
		return result
	}
	count := func(value uint64) core.UsageCounterTotal {
		return core.UsageCounterTotal{Tokens: value, ReportedTurns: 1}
	}
	return map[string]core.UsageCounterTotal{
		"total_tokens":        count(sum(input, output, thought, cachedRead, cachedWrite)),
		"input_tokens":        count(input),
		"output_tokens":       count(output),
		"thought_tokens":      count(thought),
		"cached_read_tokens":  count(cachedRead),
		"cached_write_tokens": count(cachedWrite),
	}, nil
}

// estimateInternalUsageCost prices one internal call from the standard rate
// table. Unlike a turn report, anvilclient's buckets are already uncached
// input, output, thought (billed as output), and cache reads/writes.
func estimateInternalUsageCost(model string, input, output, thought, cachedRead, cachedWrite uint64) (*uint64, error) {
	if input == 0 && output == 0 && thought == 0 && cachedRead == 0 && cachedWrite == 0 {
		zero := uint64(0)
		return &zero, nil
	}
	rates, ok := core.Rates(model)
	if !ok {
		return nil, nil
	}
	if output > math.MaxUint64-thought {
		return nil, errors.New("API cost overflow")
	}
	buckets := [4]uint64{input, output + thought, cachedRead, cachedWrite}
	var cost uint64
	for index, tokens := range buckets {
		hi, product := bits.Mul64(tokens, rates[index])
		if hi != 0 {
			return nil, errors.New("API cost overflow")
		}
		hi, product = bits.Mul64(product, 10)
		if hi != 0 {
			return nil, errors.New("API cost overflow")
		}
		sum, carry := bits.Add64(cost, product, 0)
		if carry != 0 {
			return nil, errors.New("API cost overflow")
		}
		cost = sum
	}
	return &cost, nil
}
