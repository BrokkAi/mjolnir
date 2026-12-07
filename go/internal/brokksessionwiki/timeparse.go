// Go-only: chrono's `DateTime::parse_from_rfc3339` (chrono 0.4.44), which the
// crate's adapters call as `parse_ts`. Go's time.RFC3339 differs from it: it
// rejects the lowercase `t` and `z` and the space separator chrono accepts,
// rejects a leap second, and cannot be told to take more than nine fractional
// digits.

package brokksessionwiki

import "time"

// parseRFC3339 reads the whole of s as chrono's adapted RFC 3339 syntax:
// `YYYY-MM-DD`, then `T`, `t` or a space, `HH:MM:SS`, an optional `.` and one or
// more fractional digits (only the first nine count), then `Z`, `z` or a
// `+HH:MM` / `-HH:MM` offset. The time is returned in UTC.
func parseRFC3339(s string) (time.Time, bool) {
	var pos int
	digits := func(count int) (int, bool) {
		if pos+count > len(s) {
			return 0, false
		}
		value := 0
		for i := 0; i < count; i++ {
			c := s[pos+i]
			if c < '0' || c > '9' {
				return 0, false
			}
			value = value*10 + int(c-'0')
		}
		pos += count
		return value, true
	}
	char := func(want byte) bool {
		if pos < len(s) && s[pos] == want {
			pos++
			return true
		}
		return false
	}
	year, ok := digits(4)
	if !ok || !char('-') {
		return time.Time{}, false
	}
	month, ok := digits(2)
	if !ok || !char('-') {
		return time.Time{}, false
	}
	day, ok := digits(2)
	if !ok {
		return time.Time{}, false
	}
	if pos >= len(s) || (s[pos] != 'T' && s[pos] != 't' && s[pos] != ' ') {
		return time.Time{}, false
	}
	pos++
	hour, ok := digits(2)
	if !ok || !char(':') {
		return time.Time{}, false
	}
	minute, ok := digits(2)
	if !ok || !char(':') {
		return time.Time{}, false
	}
	second, ok := digits(2)
	if !ok {
		return time.Time{}, false
	}
	nanosecond := 0
	if char('.') {
		start := pos
		for pos < len(s) && s[pos] >= '0' && s[pos] <= '9' {
			pos++
		}
		if pos == start {
			return time.Time{}, false
		}
		fraction := s[start:min(pos, start+9)]
		for i := 0; i < 9; i++ {
			nanosecond *= 10
			if i < len(fraction) {
				nanosecond += int(fraction[i] - '0')
			}
		}
	}
	// The offset: Z, or a sign, two hour digits, a colon and two minute
	// digits.
	offset := 0
	switch {
	case pos < len(s) && (s[pos] == 'Z' || s[pos] == 'z'):
		pos++
	case pos < len(s) && (s[pos] == '+' || s[pos] == '-'):
		negative := s[pos] == '-'
		pos++
		hours, ok := digits(2)
		if !ok || !char(':') {
			return time.Time{}, false
		}
		minutes, ok := digits(2)
		if !ok || minutes >= 60 {
			return time.Time{}, false
		}
		offset = hours*3600 + minutes*60
		if negative {
			offset = -offset
		}
	case pos+3 <= len(s) && s[pos:pos+3] == "−":
		pos += 3
		hours, ok := digits(2)
		if !ok || !char(':') {
			return time.Time{}, false
		}
		minutes, ok := digits(2)
		if !ok || minutes >= 60 {
			return time.Time{}, false
		}
		offset = -(hours*3600 + minutes*60)
	default:
		return time.Time{}, false
	}
	if pos != len(s) {
		return time.Time{}, false
	}
	if offset <= -86400 || offset >= 86400 {
		return time.Time{}, false
	}
	if month < 1 || month > 12 || day < 1 || hour > 23 || minute > 59 || second > 60 {
		return time.Time{}, false
	}
	local := time.Date(year, time.Month(month), day, hour, minute, 0, 0, time.UTC)
	if local.Day() != day {
		return time.Time{}, false
	}
	moment := time.Date(year, time.Month(month), day, hour, minute, second, nanosecond, time.UTC)
	return moment.Add(-time.Duration(offset) * time.Second).UTC(), true
}
