package core

import (
	"testing"
	"time"
)

// serde reads a chrono DateTime through chrono's relaxed FromStr; one DSH
// record the Go decoder refused failed the whole DSH listing.
func TestParseChronoDateTimeAcceptsWhatChronoFromStrAccepts(t *testing.T) {
	want := time.Date(2026, time.November, 20, 8, 30, 15, 250_000_000, time.UTC)
	for _, text := range []string{
		"2026-11-20T08:30:15.25+0000",
		"2026-11-20 08:30:15.25 UTC",
		"2026-11-20T08:30:15.25 +00:00",
		"2026-11-20T08:30:15.25Z ",
		"2026-  11-20t08:  30:15.25utc",
		"2026-11-20T03:00:15.25 −05 : 30",
	} {
		got, ok := ParseChronoDateTime(text)
		if !ok || !got.Equal(want) {
			t.Errorf("ParseChronoDateTime(%q) = %v, %v; want %v", text, got, ok, want)
		}
	}
	// chrono range-checks a leap second before counting it, so the last
	// second of its last year is accepted; the instant counts the second.
	leap := "+262142-12-31T23:59:60Z"
	if got, ok := ParseChronoDateTime(leap); !ok || !got.Equal(time.Date(262143, time.January, 1, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("ParseChronoDateTime(%q) = %v, %v; want %v", leap, got, ok, time.Date(262143, time.January, 1, 0, 0, 0, 0, time.UTC))
	}
	for _, text := range []string{
		"2026-11-20T08:30:15+00",
		"2026-11-20T08:30:15 +0060",
		"2026-11-31T08:30:15Z",
		"2026-11-20T08:30:15Z x",
		"2026-11-20",
	} {
		if got, ok := ParseChronoDateTime(text); ok {
			t.Errorf("ParseChronoDateTime(%q) = %v, want a refusal", text, got)
		}
	}
}
