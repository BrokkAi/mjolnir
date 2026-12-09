package wiretypes

import (
	"bytes"
	"encoding/json"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// SettingsEqual is serde_json's Value equality: objects compare members
// whatever their order, numbers by their class and value.
func SettingsEqual(a, b any) bool {
	switch left := a.(type) {
	case jsonvalue.Object:
		right, ok := b.(jsonvalue.Object)
		if !ok || (left == nil) != (right == nil) {
			return jsonvalue.Equal(a, b)
		}
		leftKeys, rightKeys := left.Keys(), right.Keys()
		if len(leftKeys) != len(rightKeys) {
			return false
		}
		for _, key := range leftKeys {
			leftValue, _ := left.Get(key)
			rightValue, found := right.Get(key)
			if !found || !SettingsEqual(leftValue, rightValue) {
				return false
			}
		}
		return true
	case []any:
		right, ok := b.([]any)
		if !ok || (left == nil) != (right == nil) {
			return jsonvalue.Equal(a, b)
		}
		if len(left) != len(right) {
			return false
		}
		for i := range left {
			if !SettingsEqual(left[i], right[i]) {
				return false
			}
		}
		return true
	}
	return jsonvalue.Equal(a, b)
}

// SettingsToValue is serde_json::to_value: v as the Value its serialization
// reads back as.
func SettingsToValue(v any) (any, error) {
	encoded, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return jsonvalue.Parse(encoded)
}

// TranscriptItemEqual is TranscriptItem's PartialEq: the same identity,
// clocks and body. Bodies compare as they serialize.
func TranscriptItemEqual(a, b *core.TranscriptItem) bool {
	if a == b {
		return true
	}
	if a.StableID != b.StableID || a.Position != b.Position || a.CreatedAtMs != b.CreatedAtMs ||
		a.LastChangedAtMs != b.LastChangedAtMs ||
		!QuotaOptionalEqual(a.LatestContentEventOrdinal, b.LatestContentEventOrdinal) {
		return false
	}
	left, leftErr := json.Marshal(a.Body)
	right, rightErr := json.Marshal(b.Body)
	return leftErr == nil && rightErr == nil && bytes.Equal(left, right)
}

// UsageSaturatingSub is Rust's u64::saturating_sub.
func UsageSaturatingSub(a, b uint64) uint64 {
	if a < b {
		return 0
	}
	return a - b
}
