// Port of the croner 4.0.3 parts mj-util uses.

package worker

// mj-worker/src/worker_runtime/util_mcp/cron.rs parses with
// `CronParser::builder().seconds(Seconds::Disallowed).year(Year::Disallowed)`
// after checking for exactly five fields, and searches with
// `find_next_occurrence(&Local::now(), false)`. This file is croner's
// parser.rs, component.rs, pattern.rs, lib.rs and time/ reduced to that use:
// five fields (seconds fixed at 0, every year), POSIX weekdays (input offset
// 0), strict step syntax (no sloppy ranges), day fields ORed unless the
// weekday field starts with `+`, and a forward search in one time zone.
// Croner's error texts are kept where a parse or search can reach them.

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"golang.org/x/text/cases"
	"golang.org/x/text/language"
)

// Bits of a cronComponent position (croner's component.rs constants).
const (
	cronNoneBit           uint8 = 0
	cronAllBit            uint8 = 1
	cronNth1stBit         uint8 = 1 << 1
	cronNth2ndBit         uint8 = 1 << 2
	cronNth3rdBit         uint8 = 1 << 3
	cronNth4thBit         uint8 = 1 << 4
	cronNth5thBit         uint8 = 1 << 5
	cronNthAll                  = cronNth1stBit | cronNth2ndBit | cronNth3rdBit | cronNth4thBit | cronNth5thBit
	cronClosestWeekdayBit uint8 = 1 << 7
	cronLastBit           uint8 = 1 << 6
)

const (
	cronYearUpperLimit = 5000
	cronYearLowerLimit = 1
	// croner's MAX_SEARCH_ITERATIONS and MAX_GAP_SEARCH_SECONDS.
	cronMaxSearchIterations = 366 * 24 * 60 * 60
	cronMaxGapSearchSeconds = 3600 * 2
	cronSecondsPerDay       = 86_400
)

var errCronTimeSearchLimitExceeded = errors.New("CronScheduler time search limit exceeded.")

func cronComponentError(format string, args ...any) error {
	return errors.New("Component error: " + fmt.Sprintf(format, args...))
}

// cronParseUint is Rust's `str::parse::<u16>()` or `::<u8>()` on the
// characters a pattern part can hold (no sign reaches it).
func cronParseUint(text string, bits int) (uint64, bool) {
	value, err := strconv.ParseUint(text, 10, bits)
	return value, err == nil
}

// cronComponent is croner's CronComponent with input offset 0.
type cronComponent struct {
	bitfields       []uint8
	min, max        uint16
	step            uint16
	fromWildcard    bool
	features        uint8
	enabledFeatures uint8
}

func newCronComponent(minimum, maximum uint16, features uint8) *cronComponent {
	return &cronComponent{
		bitfields: make([]uint8, int(maximum)+1),
		min:       minimum,
		max:       maximum,
		step:      1,
		features:  features | cronAllBit | cronLastBit,
	}
}

func (c *cronComponent) check(pos uint16, bit uint8) error {
	if pos < c.min || pos > c.max {
		return cronComponentError("Position %d is out of bounds for the current range (%d-%d).", pos, c.min, c.max)
	}
	if c.features&bit != bit {
		return cronComponentError("Bit 0b%08b is not supported by the current features 0b%08b.", bit, c.features)
	}
	return nil
}

func (c *cronComponent) setBit(pos uint16, bit uint8) error {
	if err := c.check(pos, bit); err != nil {
		return err
	}
	c.bitfields[pos] |= bit
	return nil
}

func (c *cronComponent) unsetBit(pos uint16, bit uint8) error {
	if err := c.check(pos, bit); err != nil {
		return err
	}
	c.bitfields[pos] &^= bit
	return nil
}

func (c *cronComponent) isBitSet(pos uint16, bit uint8) (bool, error) {
	if err := c.check(pos, bit); err != nil {
		return false, err
	}
	return c.bitfields[pos]&bit != 0, nil
}

// has is isBitSet where the position and bit are known to be valid; every
// search-time lookup is (positions come from a calendar date or a field
// value, bits from the component's own features).
func (c *cronComponent) has(pos uint16, bit uint8) bool {
	set, err := c.isBitSet(pos, bit)
	if err != nil {
		panic(err)
	}
	return set
}

func (c *cronComponent) isFeatureAllowed(feature uint8) bool {
	return c.features&feature == feature
}

func (c *cronComponent) isFeatureEnabled(feature uint8) bool {
	return c.enabledFeatures&feature == feature
}

func (c *cronComponent) enableFeature(feature uint8) error {
	if !c.isFeatureAllowed(feature) {
		return cronComponentError("Feature 0b%08b is not supported by the current features 0b%08b.", feature, c.features)
	}
	c.enabledFeatures |= feature
	return nil
}

func (c *cronComponent) countSetValues(bit uint8) int {
	count := 0
	for value := c.min; value <= c.max; value++ {
		if set, err := c.isBitSet(value, bit); err == nil && set {
			count++
		}
	}
	return count
}

func (c *cronComponent) parse(field string) error {
	if field == "*" {
		c.fromWildcard = true
		for value := c.min; value <= c.max; value++ {
			if err := c.setBit(value, cronAllBit); err != nil {
				return err
			}
		}
		return nil
	}
	for _, part := range strings.Split(field, ",") {
		parsed := strings.TrimSpace(part)
		if parsed == "" {
			continue
		}
		var err error
		switch {
		case strings.Contains(parsed, "/"):
			err = c.handleStepping(parsed)
		case strings.Contains(parsed, "-"):
			err = c.handleRange(parsed)
		case strings.Contains(parsed, "W"):
			err = c.handleClosestWeekday(parsed)
		case parsed == "L" || parsed == "l":
			err = c.enableFeature(cronLastBit)
		default:
			// "5L" means "5#L".
			if strings.HasSuffix(parsed, "L") && !strings.Contains(parsed, "#") {
				parsed = strings.ReplaceAll(parsed, "L", "#L")
			}
			if strings.Contains(parsed, "#") && !c.isFeatureAllowed(cronNthAll) {
				return cronComponentError("Nth specifier # not allowed in the current field.")
			}
			if strings.Contains(parsed, "L") && !c.isFeatureAllowed(cronNthAll) {
				return cronComponentError("L not allowed in the current field.")
			}
			err = c.handleNumber(parsed)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func cronNthBit(value string) (uint8, error) {
	if strings.HasSuffix(value, "L") {
		return cronLastBit, nil
	}
	position := strings.IndexByte(value, '#')
	if position < 0 {
		return cronAllBit, nil
	}
	nth, ok := cronParseUint(value[position+1:], 8)
	if !ok {
		return 0, cronComponentError("Invalid nth specifier.")
	}
	if nth == 0 || nth > 5 {
		return 0, cronComponentError("Nth specifier out of bounds.")
	}
	return []uint8{cronNth1stBit, cronNth2ndBit, cronNth3rdBit, cronNth4thBit, cronNth5thBit}[nth-1], nil
}

func cronStripNthPart(value string) string {
	before, _, _ := strings.Cut(value, "#")
	return before
}

func (c *cronComponent) handleClosestWeekday(value string) error {
	position := strings.IndexByte(value, 'W')
	dayText := value[:position]
	if strings.EqualFold(dayText, "L") {
		if err := c.enableFeature(cronLastBit); err != nil {
			return err
		}
		return c.enableFeature(cronClosestWeekdayBit)
	}
	day, ok := cronParseUint(dayText, 16)
	if !ok {
		return cronComponentError("Invalid day for closest weekday.")
	}
	if uint16(day) < c.min || uint16(day) > c.max {
		return cronComponentError("Day for closest weekday out of bounds.")
	}
	return c.setBit(uint16(day), cronClosestWeekdayBit)
}

func (c *cronComponent) handleRange(text string) error {
	bit, err := cronNthBit(text)
	if err != nil {
		return err
	}
	parts := strings.Split(cronStripNthPart(text), "-")
	if len(parts) != 2 {
		return cronComponentError("Invalid range syntax.")
	}
	start, ok := cronParseUint(strings.TrimSpace(parts[0]), 16)
	if !ok {
		return cronComponentError("Invalid start of range.")
	}
	end, ok := cronParseUint(strings.TrimSpace(parts[1]), 16)
	if !ok {
		return cronComponentError("Invalid end of range.")
	}
	if start > end || uint16(start) < c.min || uint16(end) > c.max {
		return cronComponentError("Range out of bounds.")
	}
	for value := start; value <= end; value++ {
		if err := c.setBit(uint16(value), bit); err != nil {
			return err
		}
	}
	return nil
}

func (c *cronComponent) handleNumber(value string) error {
	bit, err := cronNthBit(value)
	if err != nil {
		return err
	}
	number, ok := cronParseUint(cronStripNthPart(value), 16)
	if !ok {
		return cronComponentError("Invalid number.")
	}
	if uint16(number) < c.min || uint16(number) > c.max {
		return cronComponentError("Number out of bounds.")
	}
	return c.setBit(uint16(number), bit)
}

func (c *cronComponent) handleStepping(stepped string) error {
	bit, err := cronNthBit(stepped)
	if err != nil {
		return err
	}
	parts := strings.Split(cronStripNthPart(stepped), "/")
	if len(parts) != 2 {
		return cronComponentError("Invalid stepped range syntax.")
	}
	rangePart, stepText := parts[0], parts[1]
	step, ok := cronParseUint(stepText, 16)
	if !ok {
		return cronComponentError("Invalid step.")
	}
	c.step = uint16(step)
	if step == 0 {
		return cronComponentError("Step cannot be zero.")
	}
	var start, end uint64
	switch {
	case rangePart == "*":
		c.fromWildcard = true
		start, end = uint64(c.min), uint64(c.max)
	case strings.Contains(rangePart, "-"):
		bounds := strings.Split(rangePart, "-")
		if len(bounds) != 2 {
			return cronComponentError("Invalid range syntax in stepping.")
		}
		if start, ok = cronParseUint(bounds[0], 16); !ok {
			return cronComponentError("Invalid range start.")
		}
		if end, ok = cronParseUint(bounds[1], 16); !ok {
			return cronComponentError("Invalid range end.")
		}
	case rangePart == "":
		return cronComponentError("Invalid step syntax: omitting the starting point like \"/%s\" is not allowed. Use \"*/%s\" for wildcard steps or \"X-Y/%s\" for range steps.", stepText, stepText, stepText)
	default:
		return cronComponentError("Invalid step syntax: single number steps like \"%s/%s\" are not allowed. Use \"*/%s\" for wildcard steps or \"X-Y/%s\" for range steps.", rangePart, stepText, stepText, stepText)
	}
	if start < uint64(c.min) || end > uint64(c.max) || start > end {
		return cronComponentError("Range is out of bounds in stepping.")
	}
	for value := start; value <= end; {
		if err := c.setBit(uint16(value), bit); err != nil {
			return err
		}
		// Croner steps a u16 with checked_add.
		if value += step; value > 0xffff {
			return cronComponentError("Value exceeded max after stepping.")
		}
	}
	return nil
}

// cronPattern is croner's CronPattern for five-field patterns; the year
// field is always `*`, so a year matches when it is within croner's limits.
type cronPattern struct {
	seconds, minutes, hours, days, months, daysOfWeek *cronComponent
	starDom, starDow, domAndDow                       bool
}

// cronParse is croner's `CronParser::parse` for a pattern of exactly five
// whitespace-separated fields with seconds and years disallowed.
func cronParse(text string) (*cronPattern, error) {
	// Rust's `str::to_uppercase` is the full Unicode mapping (ß becomes SS).
	pattern := strings.TrimSpace(cases.Upper(language.Und).String(text))
	// A five-field pattern is never an @nickname, so croner's nickname step
	// leaves it unchanged.
	for _, alias := range [][2]string{
		{"-SUN", "-7"}, {"SUN", "0"}, {"MON", "1"}, {"TUE", "2"}, {"WED", "3"}, {"THU", "4"}, {"FRI", "5"}, {"SAT", "6"},
		{"JAN", "1"}, {"FEB", "2"}, {"MAR", "3"}, {"APR", "4"}, {"MAY", "5"}, {"JUN", "6"},
		{"JUL", "7"}, {"AUG", "8"}, {"SEP", "9"}, {"OCT", "10"}, {"NOV", "11"}, {"DEC", "12"},
	} {
		pattern = strings.ReplaceAll(pattern, alias[0], alias[1])
	}
	parts := append([]string{"0"}, strings.Fields(pattern)...)
	parts = append(parts, "*")
	parts[3] = strings.ReplaceAll(parts[3], "?", "*")
	parts[5] = strings.ReplaceAll(parts[5], "?", "*")
	domAndDow := false
	if rest, ok := strings.CutPrefix(parts[5], "+"); ok {
		domAndDow = true
		parts[5] = rest
	}
	for index, part := range parts {
		allowed := "*/0123456789,-"
		switch index {
		case 3:
			allowed += "LW?"
		case 5:
			allowed += "#L?"
		}
		for _, char := range part {
			if !strings.ContainsRune(allowed, char) {
				return nil, fmt.Errorf("Pattern contains illegal characters: CronPattern contains illegal character '%c' in part '%s'", char, part)
			}
		}
	}
	p := &cronPattern{
		seconds:    newCronComponent(0, 59, cronNoneBit),
		minutes:    newCronComponent(0, 59, cronNoneBit),
		hours:      newCronComponent(0, 23, cronNoneBit),
		days:       newCronComponent(1, 31, cronLastBit|cronClosestWeekdayBit),
		months:     newCronComponent(1, 12, cronNoneBit),
		daysOfWeek: newCronComponent(0, 7, cronLastBit|cronNthAll),
		starDom:    parts[3] == "*",
		starDow:    parts[5] == "*",
		domAndDow:  domAndDow,
	}
	for index, component := range []*cronComponent{p.seconds, p.minutes, p.hours, p.days, p.months, p.daysOfWeek} {
		if err := component.parse(parts[index]); err != nil {
			return nil, err
		}
	}
	// Weekday 7 is Sunday, 0.
	for _, bit := range []uint8{cronAllBit, cronNth1stBit, cronNth2ndBit, cronNth3rdBit, cronNth4thBit, cronNth5thBit, cronLastBit} {
		if p.daysOfWeek.has(7, bit) {
			if err := p.daysOfWeek.unsetBit(7, bit); err != nil {
				return nil, err
			}
			if err := p.daysOfWeek.setBit(0, bit); err != nil {
				return nil, err
			}
		}
	}
	return p, nil
}

// fixedTime is croner's `determine_job_type() == JobType::FixedTime`.
func (p *cronPattern) fixedTime() bool {
	for _, field := range []*cronComponent{p.seconds, p.minutes, p.hours} {
		if field.step != 1 || field.fromWildcard || field.countSetValues(cronAllBit) != 1 {
			return false
		}
	}
	return true
}

func cronIsLeapYear(year int) bool {
	return (year%4 == 0 && year%100 != 0) || year%400 == 0
}

func cronDaysInMonth(year, month int) int {
	switch month {
	case 4, 6, 9, 11:
		return 30
	case 2:
		if cronIsLeapYear(year) {
			return 29
		}
		return 28
	default:
		return 31
	}
}

func cronDaysInYear(year int) int {
	if cronIsLeapYear(year) {
		return 366
	}
	return 365
}

func cronDayOfYear(year, month, day int) int {
	beforeMonth := [12]int{0, 31, 59, 90, 120, 151, 181, 212, 243, 273, 304, 334}
	leapDay := 0
	if month > 2 && cronIsLeapYear(year) {
		leapDay = 1
	}
	return beforeMonth[month-1] + day + leapDay
}

func cronShiftWeekday(weekday time.Weekday, days int) time.Weekday {
	return time.Weekday(((int(weekday)+days)%7 + 7) % 7)
}

func cronNthWeekdayBit(day int) (uint8, bool) {
	switch (day - 1) / 7 {
	case 0:
		return cronNth1stBit, true
	case 1:
		return cronNth2ndBit, true
	case 2:
		return cronNth3rdBit, true
	case 3:
		return cronNth4thBit, true
	case 4:
		return cronNth5thBit, true
	}
	return 0, false
}

func (p *cronPattern) dayMatch(year, month, day int, weekday time.Weekday) bool {
	monthLength := cronDaysInMonth(year, month)
	weekdayBit := uint16(weekday)
	dayMatches := p.days.has(uint16(day), cronAllBit)
	if !dayMatches && p.days.isFeatureEnabled(cronLastBit) && p.days.isFeatureEnabled(cronClosestWeekdayBit) &&
		day == cronLastWeekdayOfMonth(monthLength, cronShiftWeekday(weekday, monthLength-day)) {
		dayMatches = true
	} else if !dayMatches && p.days.isFeatureEnabled(cronLastBit) && !p.days.isFeatureEnabled(cronClosestWeekdayBit) &&
		day == monthLength {
		dayMatches = true
	}
	if !dayMatches && p.closestWeekday(monthLength, day, weekday) {
		dayMatches = true
	}
	dowMatches := false
	if nthBit, ok := cronNthWeekdayBit(day); ok {
		dowMatches = p.daysOfWeek.has(weekdayBit, nthBit)
	}
	if !dowMatches && p.daysOfWeek.has(weekdayBit, cronLastBit) && day+7 > monthLength {
		dowMatches = true
	}
	dowMatches = dowMatches || p.daysOfWeek.has(weekdayBit, cronAllBit)
	switch {
	case (dayMatches && p.starDow) || (dowMatches && p.starDom):
		return true
	case !p.starDom && !p.starDow:
		if !p.domAndDow {
			return dayMatches || dowMatches
		}
		return dayMatches && dowMatches
	default:
		return false
	}
}

func cronLastWeekdayOfMonth(monthLength int, lastWeekday time.Weekday) int {
	switch lastWeekday {
	case time.Saturday:
		return monthLength - 1
	case time.Sunday:
		return monthLength - 2
	default:
		return monthLength
	}
}

func (p *cronPattern) closestWeekday(monthLength, day int, weekday time.Weekday) bool {
	first := max(day-2, 1)
	last := min(day+2, monthLength)
	for patternDay := first; patternDay <= last; patternDay++ {
		if !p.days.has(uint16(patternDay), cronClosestWeekdayBit) {
			continue
		}
		var target int
		switch shifted := cronShiftWeekday(weekday, patternDay-day); {
		case shifted >= time.Monday && shifted <= time.Friday:
			target = patternDay
		case shifted == time.Saturday && patternDay > 1:
			target = patternDay - 1
		case shifted == time.Saturday:
			target = patternDay + 2
		case patternDay < monthLength:
			target = patternDay + 1
		default:
			target = patternDay - 2
		}
		if target == day {
			return true
		}
	}
	return false
}

func cronYearMatch(year int) bool {
	return year >= cronYearLowerLimit && year <= cronYearUpperLimit
}

// cronCursor is croner's Cursor: a wall clock time and its weekday.
type cronCursor struct {
	year, month, day     int
	hour, minute, second int
	weekday              time.Weekday
}

func newCronCursor(instant time.Time, loc *time.Location) cronCursor {
	local := instant.In(loc)
	return cronCursor{
		year: local.Year(), month: int(local.Month()), day: local.Day(),
		hour: local.Hour(), minute: local.Minute(), second: local.Second(),
		weekday: local.Weekday(),
	}
}

func (c cronCursor) withTime(hour, minute, second int) cronCursor {
	c.hour, c.minute, c.second = hour, minute, second
	return c
}

func (c cronCursor) addDays(days int) cronCursor {
	day := c.day + days
	for day > cronDaysInMonth(c.year, c.month) {
		day -= cronDaysInMonth(c.year, c.month)
		if c.month++; c.month > 12 {
			c.month = 1
			c.year++
		}
	}
	for day < 1 {
		if c.month == 1 {
			c.month = 12
			c.year--
		} else {
			c.month--
		}
		day += cronDaysInMonth(c.year, c.month)
	}
	c.day = day
	c.weekday = cronShiftWeekday(c.weekday, days)
	return c
}

func (c cronCursor) addSeconds(seconds int) cronCursor {
	total := c.hour*3600 + c.minute*60 + c.second + seconds
	days := total / cronSecondsPerDay
	rest := total % cronSecondsPerDay
	if rest < 0 {
		days--
		rest += cronSecondsPerDay
	}
	if days != 0 {
		c = c.addDays(days)
	}
	return c.withTime(rest/3600, rest%3600/60, rest%60)
}

func (c cronCursor) startOfNextYear() cronCursor {
	return c.addDays(cronDaysInYear(c.year)-cronDayOfYear(c.year, c.month, c.day)+1).withTime(0, 0, 0)
}

func (c cronCursor) startOfNextMonth() cronCursor {
	return c.addDays(cronDaysInMonth(c.year, c.month)-c.day+1).withTime(0, 0, 0)
}

// cronResolution is croner's Resolution: the instants a wall clock time
// maps to, none for a gap, one, or two for an overlap, in the order the time
// zone gives them (croner calls them earlier and later).
type cronResolution struct {
	instants []time.Time
}

// cronResolve is chrono 0.4.45's `Local.from_local_datetime`, which croner
// calls with mj-util's `DateTime<Local>`, applied to loc's transitions
// (TimeZoneRef::find_local_time_type_from_local in chrono's tz_info). Its
// rules differ from a plain reading of the zone, and croner's search follows
// them:
//   - the first second of a gap still exists, at the offset before it (in
//     New York 02:00 on the spring-forward day is 02:00 EST, 03:00 EDT);
//   - an overlap runs from its first repeated second up to and including the
//     transition's wall time on the old clock (01:00:00 to 02:00:00 in New
//     York);
//   - an overlap lists the smaller offset first, which for ordinary daylight
//     saving time is the later instant, so croner takes the second pass for
//     its "earlier" one.
//
// Chrono reads the transitions listed in the zone file and, after the last
// one (2037 in the files Linux distributions ship), its footer rule, whose
// code treats the first second of a southern-hemisphere gap as missing. Go's
// zone data gives the same transitions either way, so this port applies the
// listed-transition rules throughout.
func cronResolve(c cronCursor, loc *time.Location) cronResolution {
	wall := time.Date(c.year, time.Month(c.month), c.day, c.hour, c.minute, c.second, 0, time.UTC).Unix()
	at := func(offset int) time.Time { return time.Unix(wall-int64(offset), 0).In(loc) }
	// Chrono walks the transitions in order and stops at the first one the
	// wall time is not wholly past. Offsets stay within a day of UTC, so every
	// transition two days before the wall time is wholly past.
	period := time.Unix(wall-2*cronSecondsPerDay, 0).In(loc)
	for {
		_, before := period.Zone()
		_, end := period.ZoneBounds()
		// A period that begins two days after the wall time has no transition
		// left to test: each one before it was wholly past.
		if end.IsZero() || period.Unix() > wall+2*cronSecondsPerDay {
			return cronResolution{[]time.Time{at(before)}}
		}
		// Past a zone file's listed transitions Go computes the bounds from
		// the file's footer rule with a 365-day year, so on the last day of a
		// leap year the period "ends" at that day's start. Files in the slim
		// format (Go's own zoneinfo.zip, which a Windows host reads) list
		// transitions only to 2007 and reach this from 2008; without this
		// step the walk never left that day. No zone changes its clock on
		// 31 December, so the next day is the same period.
		if !end.After(period) {
			period = period.Add(cronSecondsPerDay * time.Second)
			continue
		}
		next := end.In(loc)
		_, after := next.Zone()
		transition := end.Unix()
		switch {
		case before > after:
			if wall < transition+int64(after) {
				return cronResolution{[]time.Time{at(before)}}
			}
			if wall <= transition+int64(before) {
				return cronResolution{[]time.Time{at(after), at(before)}}
			}
		case before == after:
			if wall < transition+int64(before) {
				return cronResolution{[]time.Time{at(before)}}
			}
			if wall == transition+int64(after) {
				return cronResolution{[]time.Time{at(after), at(before)}}
			}
		default:
			if wall <= transition+int64(before) {
				return cronResolution{[]time.Time{at(before)}}
			}
			if wall < transition+int64(after) {
				return cronResolution{}
			}
			if wall == transition+int64(after) {
				return cronResolution{[]time.Time{at(after)}}
			}
		}
		period = next
	}
}

func (p *cronPattern) cursorMatches(c cronCursor) bool {
	return p.seconds.has(uint16(c.second), cronAllBit) &&
		p.minutes.has(uint16(c.minute), cronAllBit) &&
		p.hours.has(uint16(c.hour), cronAllBit) &&
		p.dayMatch(c.year, c.month, c.day, c.weekday) &&
		p.months.has(uint16(c.month), cronAllBit) &&
		cronYearMatch(c.year)
}

// findNextOccurrence is croner's `find_next_occurrence(start, inclusive)`
// for a `DateTime<Local>` whose zone is loc. After its walk croner searches
// the second pass of a repeated hour when `fold_of(start)` is
// `Fold::Earlier`, that is, when start comes before the second instant
// `from_local_datetime` lists for its wall time. Chrono's Local lists the
// earliest instant a wall time can have second (see cronResolve), so that
// never holds and the walk's answer is the result.
func (p *cronPattern) findNextOccurrence(start time.Time, inclusive bool, loc *time.Location) (time.Time, error) {
	return p.walk(start.In(loc), inclusive, p.fixedTime(), loc)
}

// Croner's TimeComponent, in its order.
type cronTimeComponent int

const (
	cronSecond cronTimeComponent = iota + 1
	cronMinute
	cronHour
	cronDay
	cronMonth
	cronYear
)

// cronResetLower is croner's forward `reset_lower_components`.
func cronResetLower(hour, minute, second int, component cronTimeComponent) (int, int, int) {
	if component >= cronDay {
		hour = 0
	}
	if component >= cronHour {
		minute = 0
	}
	if component >= cronMinute {
		second = 0
	}
	return hour, minute, second
}

// cronAdjust is croner's forward `adjust_time_component`.
func cronAdjust(c *cronCursor, component cronTimeComponent) error {
	if c.year >= cronYearUpperLimit {
		return errCronTimeSearchLimitExceeded
	}
	switch component {
	case cronHour, cronMinute:
		step := 60
		if component == cronHour {
			step = 3600
		}
		stepped := c.addSeconds(step)
		*c = stepped.withTime(cronResetLower(stepped.hour, stepped.minute, stepped.second, component))
	case cronYear:
		*c = c.startOfNextYear()
	case cronMonth:
		*c = c.startOfNextMonth()
	case cronDay:
		*c = c.addDays(1).withTime(0, 0, 0)
	case cronSecond:
		// croner never adjusts the second component; no caller passes it.
	}
	return nil
}

func (p *cronPattern) dateComponentMatches(c cronCursor, component cronTimeComponent) bool {
	switch component {
	case cronYear:
		return cronYearMatch(c.year)
	case cronMonth:
		return p.months.has(uint16(c.month), cronAllBit)
	default:
		return p.dayMatch(c.year, c.month, c.day, c.weekday)
	}
}

func (p *cronPattern) findMatchingDateComponent(c *cronCursor, component cronTimeComponent) (bool, error) {
	changed := false
	for !p.dateComponentMatches(*c, component) {
		if err := cronAdjust(c, component); err != nil {
			return false, err
		}
		changed = true
	}
	return changed, nil
}

func (p *cronPattern) findMatchingGranularComponent(c *cronCursor, component cronTimeComponent) (bool, error) {
	var current int
	var field *cronComponent
	var larger cronTimeComponent
	switch component {
	case cronHour:
		current, field, larger = c.hour, p.hours, cronDay
	case cronMinute:
		current, field, larger = c.minute, p.minutes, cronHour
	default:
		current, field, larger = c.second, p.seconds, cronMinute
	}
	for value := current; value <= int(field.max); value++ {
		if !field.has(uint16(value), cronAllBit) {
			continue
		}
		if value != current {
			hour, minute, second := c.hour, c.minute, c.second
			switch component {
			case cronHour:
				hour = value
			case cronMinute:
				minute = value
			default:
				second = value
			}
			*c = c.withTime(cronResetLower(hour, minute, second, component))
		}
		return false, nil
	}
	return true, cronAdjust(c, larger)
}

// walk is croner's forward `walk`: it moves along the wall clock to the
// first matching time that exists in loc.
func (p *cronPattern) walk(origin time.Time, inclusive, fixed bool, loc *time.Location) (time.Time, error) {
	cursor := newCronCursor(origin, loc)
	if !inclusive {
		cursor = cursor.addSeconds(1)
	}
	for iterations := 1; ; iterations++ {
		if iterations > cronMaxSearchIterations {
			return time.Time{}, errCronTimeSearchLimitExceeded
		}
		changed := false
		for _, component := range []cronTimeComponent{cronYear, cronMonth, cronDay} {
			adjusted, err := p.findMatchingDateComponent(&cursor, component)
			if err != nil {
				return time.Time{}, err
			}
			if changed = adjusted; changed {
				break
			}
		}
		if changed {
			cursor = cursor.withTime(0, 0, 0)
		}
		for _, component := range []cronTimeComponent{cronHour, cronMinute, cronSecond} {
			adjusted, err := p.findMatchingGranularComponent(&cursor, component)
			if err != nil {
				return time.Time{}, err
			}
			if adjusted {
				break
			}
		}
		resolution := cronResolve(cursor, loc)
		switch len(resolution.instants) {
		case 1:
			if p.cursorMatches(cursor) {
				return resolution.instants[0], nil
			}
			cursor = cursor.addSeconds(1)
		case 0:
			if !fixed || !p.cursorMatches(cursor) {
				cursor = cursor.addSeconds(1)
				continue
			}
			// A fixed time inside a gap runs at the first instant after it.
			afterGap := cursor
			var resolved time.Time
			for count := 1; ; count++ {
				afterGap = afterGap.addSeconds(1)
				if count > cronMaxGapSearchSeconds {
					return time.Time{}, errCronTimeSearchLimitExceeded
				}
				if instants := cronResolve(afterGap, loc).instants; len(instants) > 0 {
					resolved = instants[0]
					break
				}
			}
			if p.dayMatch(afterGap.year, afterGap.month, afterGap.day, afterGap.weekday) &&
				p.months.has(uint16(afterGap.month), cronAllBit) && cronYearMatch(afterGap.year) &&
				(resolved.After(origin) || (inclusive && resolved.Equal(origin))) {
				return resolved, nil
			}
			cursor = afterGap
		default:
			if p.cursorMatches(cursor) {
				earlier, later := resolution.instants[0], resolution.instants[1]
				// An instant is behind when one second after it is not past origin.
				behind := func(instant time.Time) bool { return !origin.Before(instant.Add(time.Second)) }
				if !behind(earlier) {
					return earlier, nil
				}
				if !fixed && !behind(later) {
					return later, nil
				}
			}
			cursor = cursor.addSeconds(1)
		}
	}
}
