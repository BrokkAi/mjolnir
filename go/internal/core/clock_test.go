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

// chrono's parse_from_rfc2822 reads RFC 2822's named zones as fixed offsets
// and checks the weekday; net/mail.ParseDate, which the Go code used,
// resolved EST through the local zone (review of batch 35).
func TestParseChronoRFC2822ReadsDatesAsChronoDoes(t *testing.T) {
	at := func(year int, month time.Month, day, hour, minute, second int) *time.Time {
		instant := time.Date(year, month, day, hour, minute, second, 0, time.UTC)
		return &instant
	}
	for _, c := range []struct {
		text string
		want *time.Time
	}{
		{"Tue, 1 Jul 2003 10:52:37 +0200", at(2003, time.July, 1, 8, 52, 37)},
		{"Fri, 2 Jan 2015 17:35:20 -0800", at(2015, time.January, 3, 1, 35, 20)},
		{"Fri, 2 Jan 2015 17:35:20 PST", at(2015, time.January, 3, 1, 35, 20)},
		{"Fri, 2 Jan 2015 17:35:20 EST", at(2015, time.January, 2, 22, 35, 20)},
		{"Fri, 2 Jan 2015 17:35:20 edt", at(2015, time.January, 2, 21, 35, 20)},
		{"2 Jan 15 17:35:20 GMT", at(2015, time.January, 2, 17, 35, 20)},
		{"2 Jan 79 17:35:20 UT", at(1979, time.January, 2, 17, 35, 20)},
		{"2 jan 2015 17:35:20 a", at(2015, time.January, 2, 17, 35, 20)},
		{"2 Jan 2015 17 : 35 +0000", at(2015, time.January, 2, 17, 35, 0)},
		{"  2 Jan 2015 17:35:20 GMT (comment (nested) \\)) (two)", at(2015, time.January, 2, 17, 35, 20)},
		{"30 Jun 2015 23:59:60 +0000", at(2015, time.July, 1, 0, 0, 0)},
		{"2 Jan 2015 17:35:20 J", nil},
		{"Sat, 2 Jan 2015 17:35:20 GMT", nil},
		{"Fri 2 Jan 2015 17:35:20 GMT", nil},
		{"2 Jan 2015 17:35:20 GMT ", nil},
		{"2 Jan 2015 17:35:20 +9900", nil},
		{"2 Jan 2015 17:35:20 +0060", nil},
		{"2 Jan 2015 17:35:20 +00", nil},
		{"31 Jun 2015 10:00:00 GMT", nil},
		{"2 Jan 2015 24:00:00 GMT", nil},
		{"2 Jan 5 17:35:20 GMT", nil},
	} {
		got, ok := ParseChronoRFC2822(c.text)
		switch {
		case c.want == nil && ok:
			t.Fatalf("%q: accepted as %v", c.text, got)
		case c.want != nil && (!ok || !got.Equal(*c.want)):
			t.Fatalf("%q: %v, %v; want %v", c.text, got, ok, *c.want)
		}
	}
}

// chrono's `%Y` pads to four digits and signs a year outside 0 to 9999; Go's
// "2006" layout leaves the plus off.
func TestFormatChronoYearSignsYearsOutsideZeroToNineThousandNineHundredNinetyNine(t *testing.T) {
	for year, want := range map[int]string{
		2026: "2026", 5: "0005", 0: "0000", 9999: "9999",
		10000: "+10000", 262142: "+262142", -1: "-0001", -262143: "-262143",
	} {
		if got := FormatChronoYear(year); got != want {
			t.Fatalf("%d: %q, want %q", year, got, want)
		}
	}
}
