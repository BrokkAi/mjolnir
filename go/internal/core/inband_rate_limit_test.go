package core

import (
	"encoding/json"
	"math"
	"testing"

	"github.com/BrokkAi/acp-go/jsonvalue"
)

func TestParseInBandRateLimit(t *testing.T) {
	cases := []struct{ name, input, want string }{
		{"claude five", `{"_claude/rateLimit":{"status":"allowed_warning","rateLimitType":"five_hour","utilization":0.97,"resetsAt":1765000000}}`, `{"provider":"claude","observed_at_ms":42,"status":"warning","windows":[{"key":"five_hour","duration_mins":300,"utilization":0.97,"resets_at_ms":1765000000000}]}`},
		{"claude seven", `{"_claude/rateLimit":{"rateLimitType":"seven_day","utilization":0.5,"resetsAt":1765000000000}}`, `{"provider":"claude","observed_at_ms":42,"windows":[{"key":"seven_day","duration_mins":10080,"utilization":0.5,"resets_at_ms":1765000000000}]}`},
		{"bare rejection", `{"_claude/rateLimit":{"status":"rejected","rateLimitType":"five_hour","resetsAt":"2025-12-06T05:46:40Z"}}`, `{"provider":"claude","observed_at_ms":42,"status":"rejected","windows":[{"key":"five_hour","duration_mins":300,"resets_at_ms":1765000000000}]}`},
		{"unified duplicate", `{"_claude/rateLimit":{"rateLimitType":"five_hour","utilization":0.1,"five_hour":{"utilization":1.2},"seven_day_opus":{"resetsAt":"1765000000"}}}`, `{"provider":"claude","observed_at_ms":42,"windows":[{"key":"five_hour","duration_mins":300,"utilization":1,"raw_utilization":1.2},{"key":"seven_day_opus","duration_mins":10080,"resets_at_ms":1765000000000}]}`},
		{"codex", `{"_codex/rateLimits":{"primary":{"usedPercent":42.5,"windowDurationMins":300,"resetsAt":1765000000},"secondary":{"usedPercent":125,"windowDurationMins":10080},"credits":{}}}`, `{"provider":"codex","observed_at_ms":42,"windows":[{"key":"primary","duration_mins":300,"utilization":0.425,"resets_at_ms":1765000000000},{"key":"secondary","duration_mins":10080,"utilization":1,"raw_utilization":1.25}]}`},
		{"unknown duration", `{"_codex/rateLimits":{"primary":{"usedPercent":10,"windowDurationMins":45},"secondary":{"usedPercent":0}}}`, `{"provider":"codex","observed_at_ms":42,"windows":[{"key":"primary","duration_mins":45,"utilization":0.1},{"key":"secondary","utilization":0}]}`},
		{"same duration", `{"_codex/rateLimits":{"primary":{"usedPercent":20,"windowDurationMins":300},"secondary":{"usedPercent":70,"windowDurationMins":300}}}`, `{"provider":"codex","observed_at_ms":42,"windows":[{"key":"primary","duration_mins":300,"utilization":0.2},{"key":"secondary","duration_mins":300,"utilization":0.7}]}`},
		{"partial codex keeps slot", `{"_codex/rateLimits":{"primary":{"usedPercent":20,"windowDurationMins":300}}}`, `{"provider":"codex","observed_at_ms":42,"windows":[{"key":"primary","duration_mins":300,"utilization":0.2}]}`},
		{"invalid unified keeps single", `{"_claude/rateLimit":{"rateLimitType":"five_hour","utilization":0.3,"five_hour":null,"seven_day":{"utilization":"x"}}}`, `{"provider":"claude","observed_at_ms":42,"windows":[{"key":"five_hour","duration_mins":300,"utilization":0.3}]}`},
		{"unified scoped", `{"_claude/rateLimit":{"five_hour":{"utilization":0.25},"seven_day_fable":{"utilization":0.5}}}`, `{"provider":"claude","observed_at_ms":42,"windows":[{"key":"five_hour","duration_mins":300,"utilization":0.25},{"key":"seven_day_fable","duration_mins":10080,"utilization":0.5}]}`},
		{"bad values", `{"_claude/rateLimit":{"rateLimitType":"five_hour","utilization":-1,"resetsAt":1765000000}}`, `null`},
		{"wrong type", `{"_codex/rateLimits":{"primary":{"usedPercent":"5"}}}`, `null`},
		{"missing", `{"_claude/rateLimit":{"rateLimitType":"five_hour","unknown":1}}`, `null`},
		{"nonobject", `{"_claude/rateLimit":[]}`, `null`},
		{"invalid reset survives", `{"_claude/rateLimit":{"rateLimitType":"five_hour","utilization":0.5,"resetsAt":-1}}`, `{"provider":"claude","observed_at_ms":42,"windows":[{"key":"five_hour","duration_mins":300,"utilization":0.5}]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			value, err := jsonvalue.Parse([]byte(tc.input))
			if err != nil {
				t.Fatal(err)
			}
			got := ParseInBandRateLimit(value.(jsonvalue.Object), 42)
			b, err := json.Marshal(got)
			if err != nil || string(b) != tc.want {
				t.Fatalf("got %s (%v), want %s", b, err, tc.want)
			}
		})
	}
	nan := jsonvalue.Object{{Key: "_claude/rateLimit", Value: jsonvalue.Object{{Key: "rateLimitType", Value: "five_hour"}, {Key: "utilization", Value: math.NaN()}}}}
	if got := ParseInBandRateLimit(nan, 42); got != nil {
		t.Fatalf("NaN: %#v", got)
	}
	if got := ParseInBandRateLimit(nan, -1); got != nil {
		t.Fatalf("negative observation: %#v", got)
	}
	valid := jsonvalue.Object{{Key: "_claude/rateLimit", Value: jsonvalue.Object{{Key: "status", Value: "rejected"}}}}
	if got := ParseInBandRateLimit(valid, 0); got != nil {
		t.Fatalf("missing observation time: %#v", got)
	}
}
