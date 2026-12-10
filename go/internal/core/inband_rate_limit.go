package core

import (
	"encoding/json"
	"log/slog"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/BrokkAi/acp-go/jsonvalue"
)

// In-band rate-limit readings (#1775).
//
// Claude and Codex report their login's rate-limit state inside the session
// stream, on a `usage_update` whose `_meta` carries `_claude/rateLimit` or
// `_codex/rateLimits`. Projection turns that payload into one
// InBandRateLimitReading, and the daemon records the latest reading per
// login as a shadow observation. Polled quota stays the only input to
// profile selection until the two sources are measured against each other.
//
// The types are additive: every optional member is omitted when absent, so
// nothing already stored changes shape.

// Normalized reading statuses. A provider status outside this vocabulary is
// kept as the provider wrote it, lower-cased.
const (
	InBandRateLimitStatusAllowed  = "allowed"
	InBandRateLimitStatusWarning  = "warning"
	InBandRateLimitStatusRejected = "rejected"
)

// Claude window keys. The per-login store merges readings per window key,
// so a key must name the same allowance in every reading. A login belongs to
// one provider, so Claude and Codex keys never meet in one login's record.
const (
	InBandRateLimitWindowFiveHour = "five_hour"
	InBandRateLimitWindowSevenDay = "seven_day"
)

// InBandRateLimitReading is one in-band rate-limit report from a provider.
type InBandRateLimitReading struct {
	// Provider is the harness that reported the reading: Claude or Codex.
	Provider HarnessKind `json:"provider"`
	// ObservedAtMs is when the relay recorded the reading, in epoch
	// milliseconds. It is never negative.
	ObservedAtMs int64 `json:"observed_at_ms"`
	// Status is the normalized status, when the provider supplied one.
	Status *string `json:"status,omitempty"`
	// Windows holds the valid windows the reading carried. A window that
	// failed validation is left out; the rest of the reading survives.
	Windows []InBandRateLimitWindow `json:"windows,omitempty"`
}

// InBandRateLimitWindow is one allowance window in a reading.
type InBandRateLimitWindow struct {
	// Key identifies the allowance and depends only on the window itself,
	// never on which other windows share the payload. Claude windows use
	// the provider's window type: InBandRateLimitWindowFiveHour,
	// InBandRateLimitWindowSevenDay, or another such as `seven_day_opus`.
	// Codex windows use their slot, `primary` or `secondary`; the length is
	// in DurationMins.
	Key string `json:"key"`
	// DurationMins is the window length in minutes, when known.
	DurationMins *int64 `json:"duration_mins,omitempty"`
	// Utilization is the used share of the window in [0.0, 1.0]. Codex
	// percentages (0..=100) are divided by 100. A reading above 1.0 is
	// clamped to 1.0 and its value before clamping is kept in
	// RawUtilization. NaN, infinities and negative values invalidate the
	// window. Nil when the provider reported the window without a figure,
	// as Claude does for a bare rejection with a reset time.
	Utilization *float64 `json:"utilization,omitempty"`
	// RawUtilization is the normalized value before clamping, present only
	// when Utilization was clamped.
	RawUtilization *float64 `json:"raw_utilization,omitempty"`
	// ResetsAtMs is when the window resets, in epoch milliseconds.
	ResetsAtMs *int64 `json:"resets_at_ms,omitempty"`
}

// ParseInBandRateLimit extracts a transient provider observation. Claude wins
// deterministically if both provider keys are present.
func ParseInBandRateLimit(meta jsonvalue.Object, observedAtMs int64) *InBandRateLimitReading {
	// A relay event decoded without `recorded_at_ms` reads as zero, so zero
	// is a missing time, not the Unix epoch.
	if observedAtMs <= 0 {
		slog.Debug("invalid rate limit observation time")
		return nil
	}
	value, found := meta.Get("_claude/rateLimit")
	provider := HarnessKindClaude
	if !found {
		value, found = meta.Get("_codex/rateLimits")
		provider = HarnessKindCodex
	}
	if !found {
		return nil
	}
	object, ok := value.(jsonvalue.Object)
	if !ok {
		slog.Debug("invalid rate limit payload")
		return nil
	}
	reading := &InBandRateLimitReading{Provider: provider, ObservedAtMs: observedAtMs}
	if value, exists := object.Get("status"); exists {
		if status, ok := value.(string); ok && strings.TrimSpace(status) != "" {
			status = strings.ToLower(strings.TrimSpace(status))
			if status == "allowed_warning" {
				status = "warning"
			}
			reading.Status = &status
		} else {
			slog.Debug("invalid rate limit status")
		}
	}
	windows := make(map[string]InBandRateLimitWindow)
	if provider == HarnessKindClaude {
		if v, ok := object.Get("rateLimitType"); ok {
			if key, ok := v.(string); ok && key != "" {
				if w := parseInBandWindow(key, object, false); w != nil {
					windows[key] = *w
				}
			} else {
				slog.Debug("invalid rate limit window type")
			}
		}
		// Accepted unified form: a member named for a window type
		// (`five_hour`, `seven_day` or `seven_day_<scope>`, the same types
		// rateLimitType names) holding a {utilization, resetsAt} object. A
		// valid entry replaces the single-window fields for the same type;
		// an invalid one leaves them.
		for _, member := range object {
			key := member.Key
			if key != InBandRateLimitWindowFiveHour && key != InBandRateLimitWindowSevenDay && !strings.HasPrefix(key, InBandRateLimitWindowSevenDay+"_") {
				continue
			}
			if obj, ok := member.Value.(jsonvalue.Object); ok {
				if w := parseInBandWindow(key, obj, false); w != nil {
					windows[key] = *w
				}
			} else {
				slog.Debug("invalid unified rate limit window", "window", key)
			}
		}
	} else {
		for _, key := range []string{"primary", "secondary"} {
			if v, exists := object.Get(key); exists {
				if obj, ok := v.(jsonvalue.Object); ok {
					if w := parseInBandWindow(key, obj, true); w != nil {
						windows[key] = *w
					}
				} else {
					slog.Debug("invalid rate limit window", "window", key)
				}
			}
		}
	}
	for _, w := range windows {
		reading.Windows = append(reading.Windows, w)
	}
	sort.Slice(reading.Windows, func(i, j int) bool { return reading.Windows[i].Key < reading.Windows[j].Key })
	if reading.Status == nil && len(reading.Windows) == 0 {
		return nil
	}
	return reading
}

func inBandNumber(v any) (float64, bool) {
	switch n := v.(type) {
	case int64:
		return float64(n), true
	case uint64:
		return float64(n), true
	case float64:
		return n, true
	case json.Number:
		f, e := n.Float64()
		return f, e == nil
	}
	return 0, false
}

func inBandReset(v any) *int64 {
	var n float64
	var ok bool
	if s, isString := v.(string); isString {
		var err error
		n, err = strconv.ParseFloat(s, 64)
		ok = err == nil
		if !ok {
			if t, err := time.Parse(time.RFC3339, s); err == nil {
				ms := t.UnixMilli()
				if ms >= 0 {
					return &ms
				}
			}
			return nil
		}
	} else {
		n, ok = inBandNumber(v)
	}
	if !ok || math.IsNaN(n) || math.IsInf(n, 0) || n < 0 {
		return nil
	}
	if n < 1e11 {
		n *= 1000
	}
	if n >= float64(math.MaxInt64) {
		return nil
	}
	ms := int64(n)
	return &ms
}

func parseInBandWindow(key string, object jsonvalue.Object, codex bool) *InBandRateLimitWindow {
	w := &InBandRateLimitWindow{Key: key}
	if codex {
		if v, ok := object.Get("windowDurationMins"); ok {
			if n, valid := inBandNumber(v); valid && n > 0 && n < float64(math.MaxInt64) && math.Trunc(n) == n {
				duration := int64(n)
				w.DurationMins = &duration
			} else {
				slog.Debug("invalid rate limit duration")
			}
		}
	} else {
		var duration int64
		if key == "five_hour" {
			duration = 300
		} else if key == "seven_day" || strings.HasPrefix(key, "seven_day_") {
			duration = 10080
		}
		if duration != 0 {
			w.DurationMins = &duration
		}
	}
	field := "utilization"
	if codex {
		field = "usedPercent"
	}
	if v, exists := object.Get(field); exists {
		n, ok := inBandNumber(v)
		if !ok || math.IsNaN(n) || math.IsInf(n, 0) || n < 0 {
			slog.Debug("invalid rate limit utilization", "window", key)
			return nil
		}
		if codex {
			n /= 100
		}
		if n > 1 {
			w.RawUtilization = &n
			clamped := 1.0
			w.Utilization = &clamped
		} else {
			w.Utilization = &n
		}
	} else if codex {
		slog.Debug("missing rate limit utilization", "window", key)
		return nil
	}
	if v, exists := object.Get("resetsAt"); exists {
		w.ResetsAtMs = inBandReset(v)
		if w.ResetsAtMs == nil {
			slog.Debug("invalid rate limit reset", "window", key)
		}
	}
	if w.Utilization == nil && w.ResetsAtMs == nil {
		slog.Debug("empty rate limit window", "window", key)
		return nil
	}
	return w
}
