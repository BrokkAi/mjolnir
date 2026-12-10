package wiretypes

import (
	"bytes"
	"encoding/json"
	"reflect"
	"slices"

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
		// Object.Get scans the members, so looking up each key in turn is
		// quadratic: the runtime feed compares maps with thousands of
		// sessions on every capture. Objects without repeated keys that hold
		// them in the same order, as one encoder writes the same type, pair
		// by position; any others are compared through an index.
		if len(leftKeys) == len(left) && len(rightKeys) == len(right) && slices.Equal(leftKeys, rightKeys) {
			for i := range left {
				if !SettingsEqual(left[i].Value, right[i].Value) {
					return false
				}
			}
			return true
		}
		leftValues, rightValues := settingsMembers(left), settingsMembers(right)
		for _, key := range leftKeys {
			rightValue, found := rightValues[key]
			if !found || !SettingsEqual(leftValues[key], rightValue) {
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

// settingsMembers is each key of o with the value Object.Get reads for it:
// a repeated key's last one.
func settingsMembers(o jsonvalue.Object) map[string]any {
	values := make(map[string]any, len(o))
	for _, member := range o {
		values[member.Key] = member.Value
	}
	return values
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
	// RawMessage can contain invalid JSON, so equal bytes alone do not prove
	// that marshaling succeeds. Restrict this shortcut to verified variants.
	safe := false
	valid := func(chunks []json.RawMessage) bool {
		for _, chunk := range chunks {
			if chunk != nil && !json.Valid(chunk) {
				return false
			}
		}
		return true
	}
	switch body := a.Body.(type) {
	case nil, core.TranscriptBodySystem, core.TranscriptBodyPlanProposal, core.TranscriptBodyTerminalOutput:
		safe = true
	case core.TranscriptBodyUser:
		safe = valid(body.Content)
	case core.TranscriptBodyAgent:
		safe = valid(body.Chunks)
	case core.TranscriptBodyThought:
		safe = valid(body.Chunks)
	case core.TranscriptBodyPlan:
		safe = body.Plan == nil || json.Valid(body.Plan)
	case core.TranscriptBodyMessage, core.TranscriptBodyTool:
		safe = false
	}
	if safe && reflect.DeepEqual(a.Body, b.Body) {
		return true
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
