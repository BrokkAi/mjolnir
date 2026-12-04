// Port of mj-core/src/clock.rs.

// Small, dependency-free helpers for reading the wall clock as Unix epoch
// values. Kept free of other modules so anything can use it.

package core

import (
	"math"
	"strings"
	"time"
	"unicode"
)

// EpochSeconds is the number of seconds since the Unix epoch. Reads before
// the epoch report as 0.
func EpochSeconds() uint64 {
	seconds := time.Now().Unix()
	if seconds < 0 {
		return 0
	}
	return uint64(seconds)
}

// EpochMillis is the number of milliseconds since the Unix epoch, saturating
// at math.MaxInt64 (time.Time.UnixMilli cannot exceed it). Reads before the
// epoch report as 0.
func EpochMillis() int64 {
	millis := time.Now().UnixMilli()
	if millis < 0 {
		return 0
	}
	return millis
}

// ParseChronoRFC3339 parses an RFC 3339 timestamp as chrono's
// DateTime::parse_from_rfc3339 does: `T`, `t` or a space between date and
// time, any number of fractional digits (beyond nanoseconds ignored), a leap
// second as `:60`, and `Z`, `z` or a `±HH:MM` offset. The result keeps the
// instant; its location is the offset as given.
func ParseChronoRFC3339(text string) (time.Time, bool) {
	digits := func(at, count int) (int, bool) {
		if at+count > len(text) {
			return 0, false
		}
		value := 0
		for _, c := range []byte(text[at : at+count]) {
			if c < '0' || c > '9' {
				return 0, false
			}
			value = value*10 + int(c-'0')
		}
		return value, true
	}
	expect := func(at int, allowed string) bool {
		return at < len(text) && strings.IndexByte(allowed, text[at]) >= 0
	}
	year, ok1 := digits(0, 4)
	month, ok2 := digits(5, 2)
	day, ok3 := digits(8, 2)
	hour, ok4 := digits(11, 2)
	minute, ok5 := digits(14, 2)
	second, ok6 := digits(17, 2)
	if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 || !ok6 || !expect(4, "-") || !expect(7, "-") ||
		!expect(10, "Tt ") || !expect(13, ":") || !expect(16, ":") {
		return time.Time{}, false
	}
	at := 19
	nanos := 0
	if expect(at, ".") {
		at++
		start := at
		scale := 100_000_000
		for at < len(text) && text[at] >= '0' && text[at] <= '9' {
			nanos += int(text[at]-'0') * scale
			scale /= 10
			at++
		}
		if at == start {
			return time.Time{}, false
		}
	}
	offset := 0
	switch {
	case expect(at, "Zz") && at+1 == len(text):
	case expect(at, "+-") && at+6 == len(text) && text[at+3] == ':':
		hours, okHours := digits(at+1, 2)
		minutes, okMinutes := digits(at+4, 2)
		if !okHours || !okMinutes || hours > 23 || minutes > 59 {
			return time.Time{}, false
		}
		offset = (hours*60 + minutes) * 60
		if text[at] == '-' {
			offset = -offset
		}
	default:
		return time.Time{}, false
	}
	if month < 1 || month > 12 || day < 1 {
		return time.Time{}, false
	}
	return chronoInstant(year, month, day, hour, minute, second, nanos, offset)
}

// chronoInstant is the instant of a parsed date, time and offset in
// seconds, or false when chrono finds it out of range: a day the month does
// not have, an hour, minute or second past its range (a second of 60 is a
// leap second), or an offset of a day or more.
func chronoInstant(year, month, day, hour, minute, second, nanos, offset int) (time.Time, bool) {
	leap := second == 60
	if leap {
		second = 59
	}
	if hour > 23 || minute > 59 || second > 59 || offset <= -86400 || offset >= 86400 {
		return time.Time{}, false
	}
	zone := time.UTC
	if offset != 0 {
		zone = time.FixedZone("", offset)
	}
	instant := time.Date(year, time.Month(month), day, hour, minute, second, nanos, zone)
	if instant.Day() != day {
		// The day does not exist in that month.
		return time.Time{}, false
	}
	if leap {
		// chrono keeps a leap second as 59 seconds and a second's worth of
		// nanoseconds; its timestamps count that second.
		instant = instant.Add(time.Second)
	}
	return instant, true
}

// ChronoMinYear and ChronoMaxYear bound the years chrono's NaiveDate
// represents (MIN_YEAR and MAX_YEAR in chrono's naive/date, for the 0.4
// releases Cargo.lock pins): -262143 through 262142.
const (
	ChronoMinYear = (math.MinInt32 >> 13) + 1
	ChronoMaxYear = (math.MaxInt32 >> 13) - 1
)

// ChronoCheckedAddSeconds is chrono's `DateTime<Utc>::checked_add_signed`
// of whole seconds: nothing when the sum leaves the years chrono's
// NaiveDateTime represents.
func ChronoCheckedAddSeconds(t time.Time, seconds int64) (time.Time, bool) {
	unix := t.Unix()
	if (seconds > 0 && unix > math.MaxInt64-seconds) || (seconds < 0 && unix < math.MinInt64-seconds) {
		return time.Time{}, false
	}
	total := unix + seconds
	if total < ChronoMinUnix || total > ChronoMaxUnix {
		return time.Time{}, false
	}
	return time.Unix(total, int64(t.Nanosecond())).UTC(), true
}

// ChronoMinUnix and ChronoMaxUnix are the first and last whole seconds of
// chrono's NaiveDateTime range, as Unix seconds.
var (
	ChronoMinUnix = time.Date(ChronoMinYear, time.January, 1, 0, 0, 0, 0, time.UTC).Unix()
	ChronoMaxUnix = time.Date(ChronoMaxYear, time.December, 31, 23, 59, 59, 0, time.UTC).Unix()
)

// ParseChronoDateTime parses a timestamp as chrono's `FromStr` for
// `DateTime<FixedOffset>` and `DateTime<Utc>` does, which is how serde
// deserializes a chrono DateTime field: chrono's parse_rfc3339_relaxed
// (chrono 0.4 format/parse.rs). Unlike ParseChronoRFC3339 it allows
// whitespace before each number and around the separators, one to four
// year digits or a signed year of any length, one or two digits for the
// other fields, `T`, `t` or a space between date and time, `UTC` in any
// case as an offset, `±HH[:]MM` with any colons or whitespace between hours
// and minutes (and U+2212 as the minus sign), and trailing whitespace. The
// result keeps the instant; its location is the offset as given.
func ParseChronoDateTime(text string) (time.Time, bool) {
	s := text
	trim := func() { s = strings.TrimLeftFunc(s, unicode.IsSpace) }
	// number is chrono's scan::number(s, 1, width).
	number := func(width int) (int64, bool) {
		if len(s) == 0 || s[0] < '0' || s[0] > '9' {
			return 0, false
		}
		var value int64
		at := 0
		for ; at < len(s) && at < width && s[at] >= '0' && s[at] <= '9'; at++ {
			digit := int64(s[at] - '0')
			if value > (math.MaxInt64-digit)/10 {
				return 0, false
			}
			value = value*10 + digit
		}
		s = s[at:]
		return value, true
	}
	// field is Item::Numeric: whitespace, then an unsigned number of up to
	// width digits, or for the year a sign and any number of digits.
	field := func(width int, signed bool) (int64, bool) {
		trim()
		if signed && len(s) > 0 && (s[0] == '-' || s[0] == '+') {
			negative := s[0] == '-'
			s = s[1:]
			value, ok := number(math.MaxInt)
			if negative {
				value = -value
			}
			return value, ok
		}
		return number(width)
	}
	// literal is Item::Space("") then Item::Literal(text).
	literal := func(text string) bool {
		trim()
		if !strings.HasPrefix(s, text) {
			return false
		}
		s = s[len(text):]
		return true
	}
	year, ok := field(4, true)
	if !ok || year < math.MinInt32 || year > math.MaxInt32 || !literal("-") {
		return time.Time{}, false
	}
	month, ok := field(2, false)
	if !ok || month < 1 || month > 12 || !literal("-") {
		return time.Time{}, false
	}
	day, ok := field(2, false)
	if !ok || day < 1 || day > 31 {
		return time.Time{}, false
	}
	if len(s) == 0 || (s[0] != 't' && s[0] != 'T' && s[0] != ' ') {
		return time.Time{}, false
	}
	s = s[1:]
	hour, ok := field(2, false)
	if !ok || hour > 23 || !literal(":") {
		return time.Time{}, false
	}
	minute, ok := field(2, false)
	if !ok || minute > 59 || !literal(":") {
		return time.Time{}, false
	}
	second, ok := field(2, false)
	if !ok || second > 60 {
		return time.Time{}, false
	}
	nanos := 0
	if strings.HasPrefix(s, ".") {
		// scan::nanosecond: one to nine digits, scaled; later digits are
		// skipped.
		s = s[1:]
		start := len(s)
		value, ok := number(9)
		if !ok {
			return time.Time{}, false
		}
		nanos = int(value)
		for range 9 - (start - len(s)) {
			nanos *= 10
		}
		s = strings.TrimLeft(s, "0123456789")
	}
	trim()
	offset := 0
	switch {
	case len(s) >= 3 && strings.EqualFold(s[:3], "UTC"):
		s = s[3:]
	case len(s) > 0 && (s[0] == 'Z' || s[0] == 'z'):
		s = s[1:]
	default:
		// scan::timezone_offset with colon_or_space, no missing minutes,
		// and U+2212 as a minus sign.
		negative := false
		switch {
		case strings.HasPrefix(s, "+"):
			s = s[1:]
		case strings.HasPrefix(s, "-"):
			s, negative = s[1:], true
		case strings.HasPrefix(s, "\u2212"):
			s, negative = s[len("\u2212"):], true
		default:
			return time.Time{}, false
		}
		if len(s) < 2 || s[0] < '0' || s[0] > '9' || s[1] < '0' || s[1] > '9' {
			return time.Time{}, false
		}
		hours := int(s[0]-'0')*10 + int(s[1]-'0')
		s = strings.TrimLeftFunc(s[2:], func(r rune) bool { return r == ':' || unicode.IsSpace(r) })
		if len(s) < 2 || s[0] < '0' || s[0] > '5' || s[1] < '0' || s[1] > '9' {
			return time.Time{}, false
		}
		minutes := int(s[0]-'0')*10 + int(s[1]-'0')
		s = s[2:]
		offset = hours*3600 + minutes*60
		if negative {
			offset = -offset
		}
	}
	if strings.TrimLeftFunc(s, unicode.IsSpace) != "" {
		return time.Time{}, false
	}
	if year < ChronoMinYear || year > ChronoMaxYear {
		return time.Time{}, false
	}
	instant, ok := chronoInstant(int(year), int(month), int(day), int(hour), int(minute), int(second), nanos, offset)
	if !ok {
		return time.Time{}, false
	}
	// chrono checks the range on a leap second as 23:59:59 and a second's
	// worth of nanoseconds on the same date (Parsed::to_datetime), before
	// the second is counted, so check the instant without it.
	checked := instant
	if second == 60 {
		checked = instant.Add(-time.Second)
	}
	if utcYear := checked.UTC().Year(); utcYear < ChronoMinYear || utcYear > ChronoMaxYear {
		// chrono refuses an offset that moves the time out of its range.
		return time.Time{}, false
	}
	return instant, true
}

// FormatChronoRFC3339 writes t in UTC as chrono's `Utc::now().to_rfc3339()`
// does: as many fractional digits (none, 3, 6 or 9) as the nanoseconds need,
// and a `+00:00` offset.
func FormatChronoRFC3339(t time.Time) string {
	t = t.UTC()
	nanos := t.Nanosecond()
	layout := "2006-01-02T15:04:05"
	switch {
	case nanos == 0:
	case nanos%1_000_000 == 0:
		layout += ".000"
	case nanos%1_000 == 0:
		layout += ".000000"
	default:
		layout += ".000000000"
	}
	return t.Format(layout) + "+00:00"
}
