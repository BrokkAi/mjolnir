// Port of mj-core/src/text.rs.

// Small helpers for the words Mjolnir shows people.

package core

import (
	"fmt"
	"strings"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// countedNumber is the integer types Counted accepts.
type countedNumber interface {
	~int | ~int8 | ~int16 | ~int32 | ~int64 |
		~uint | ~uint8 | ~uint16 | ~uint32 | ~uint64 | ~uintptr
}

// Counted is count and the noun that agrees with it: `1 command`,
// `2 commands`, `0 entries`. Counts shown to a person go through this, so
// none reads "1 commands" or "2 session(s)" (launch findings C-12 and R5-10).
func Counted[T countedNumber](count T, singular, plural string) string {
	noun := plural
	if count == 1 {
		noun = singular
	}
	return fmt.Sprintf("%d %s", count, noun)
}

// FormatResourceBytes formats a byte count as `512B`, `1.5K`, `3.2M`,
// `14.2G` or `1.0T`, with the units of the interface's language. Only
// displays call it.
func FormatResourceBytes(bytes uint64) string {
	const (
		kib = 1024.0
		mib = kib * 1024.0
		gib = mib * 1024.0
		tib = gib * 1024.0
	)
	switch {
	case bytes < 1024:
		return l10n.F("%dB", bytes)
	case bytes < 1024*1024:
		return l10n.F("%.1fK", float64(bytes)/kib)
	case bytes < 1024*1024*1024:
		return l10n.F("%.1fM", float64(bytes)/mib)
	case bytes < 1024*1024*1024*1024:
		return l10n.F("%.1fG", float64(bytes)/gib)
	default:
		return l10n.F("%.1fT", float64(bytes)/tib)
	}
}

// RefreshAge says how long ago refreshed was, as `12s ago`, `5m ago` or
// `3h ago` in the interface's language; a zero timestamp means the time is
// not known. Only displays call it.
func RefreshAge(now, refreshed uint64) string {
	if refreshed == 0 {
		return l10n.Tc("refresh age", "unknown")
	}
	age := uint64(0)
	if now > refreshed {
		age = now - refreshed
	}
	// Counted, as the dashboard's other ages are: one message has one form.
	switch {
	case age < 60:
		return l10n.Count(age, "%ds ago", "%ds ago", age)
	case age < 3_600:
		return l10n.Count(age/60, "%dm ago", "%dm ago", age/60)
	default:
		return l10n.Count(age/3_600, "%dh ago", "%dh ago", age/3_600)
	}
}

// FormatDisplayTime is t.Format(layout) for a person to read. The layout is
// translated, so each language orders a date its own way, and the month and
// weekday names it writes (`Jan`, `January`, `Mon`, `Monday`) are the
// language's own. A translated layout keeps Go's layout elements; any other
// text in it is written as it is.
func FormatDisplayTime(t time.Time, layout l10n.Text) string {
	format := layout.T()
	var text strings.Builder
	for format != "" {
		// Go reads `Jan` and `Mon` as names wherever they appear.
		at := len(format)
		for _, name := range []string{"Jan", "Mon"} {
			if index := strings.Index(format, name); index >= 0 && index < at {
				at = index
			}
		}
		text.WriteString(t.Format(format[:at]))
		format = format[at:]
		switch {
		case strings.HasPrefix(format, "January"):
			text.WriteString(monthName(t.Month()))
			format = format[len("January"):]
		case strings.HasPrefix(format, "Jan"):
			text.WriteString(monthAbbreviation(t.Month()))
			format = format[len("Jan"):]
		case strings.HasPrefix(format, "Monday"):
			text.WriteString(weekdayName(t.Weekday()))
			format = format[len("Monday"):]
		case strings.HasPrefix(format, "Mon"):
			text.WriteString(weekdayAbbreviation(t.Weekday()))
			format = format[len("Mon"):]
		}
	}
	return text.String()
}

func monthAbbreviation(month time.Month) string {
	switch month {
	case time.January:
		return l10n.Tc("month abbreviation", "Jan")
	case time.February:
		return l10n.Tc("month abbreviation", "Feb")
	case time.March:
		return l10n.Tc("month abbreviation", "Mar")
	case time.April:
		return l10n.Tc("month abbreviation", "Apr")
	case time.May:
		return l10n.Tc("month abbreviation", "May")
	case time.June:
		return l10n.Tc("month abbreviation", "Jun")
	case time.July:
		return l10n.Tc("month abbreviation", "Jul")
	case time.August:
		return l10n.Tc("month abbreviation", "Aug")
	case time.September:
		return l10n.Tc("month abbreviation", "Sep")
	case time.October:
		return l10n.Tc("month abbreviation", "Oct")
	case time.November:
		return l10n.Tc("month abbreviation", "Nov")
	case time.December:
		return l10n.Tc("month abbreviation", "Dec")
	}
	panic(fmt.Sprintf("no month %d", month))
}

func monthName(month time.Month) string {
	switch month {
	case time.January:
		return l10n.Tc("month", "January")
	case time.February:
		return l10n.Tc("month", "February")
	case time.March:
		return l10n.Tc("month", "March")
	case time.April:
		return l10n.Tc("month", "April")
	case time.May:
		return l10n.Tc("month", "May")
	case time.June:
		return l10n.Tc("month", "June")
	case time.July:
		return l10n.Tc("month", "July")
	case time.August:
		return l10n.Tc("month", "August")
	case time.September:
		return l10n.Tc("month", "September")
	case time.October:
		return l10n.Tc("month", "October")
	case time.November:
		return l10n.Tc("month", "November")
	case time.December:
		return l10n.Tc("month", "December")
	}
	panic(fmt.Sprintf("no month %d", month))
}

func weekdayAbbreviation(day time.Weekday) string {
	switch day {
	case time.Monday:
		return l10n.Tc("weekday abbreviation", "Mon")
	case time.Tuesday:
		return l10n.Tc("weekday abbreviation", "Tue")
	case time.Wednesday:
		return l10n.Tc("weekday abbreviation", "Wed")
	case time.Thursday:
		return l10n.Tc("weekday abbreviation", "Thu")
	case time.Friday:
		return l10n.Tc("weekday abbreviation", "Fri")
	case time.Saturday:
		return l10n.Tc("weekday abbreviation", "Sat")
	case time.Sunday:
		return l10n.Tc("weekday abbreviation", "Sun")
	}
	panic(fmt.Sprintf("no weekday %d", day))
}

func weekdayName(day time.Weekday) string {
	switch day {
	case time.Monday:
		return l10n.Tc("weekday", "Monday")
	case time.Tuesday:
		return l10n.Tc("weekday", "Tuesday")
	case time.Wednesday:
		return l10n.Tc("weekday", "Wednesday")
	case time.Thursday:
		return l10n.Tc("weekday", "Thursday")
	case time.Friday:
		return l10n.Tc("weekday", "Friday")
	case time.Saturday:
		return l10n.Tc("weekday", "Saturday")
	case time.Sunday:
		return l10n.Tc("weekday", "Sunday")
	}
	panic(fmt.Sprintf("no weekday %d", day))
}
