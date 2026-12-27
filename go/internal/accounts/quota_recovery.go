// Port of mj-accounts/src/quota/recovery.rs.

// Deadline calculation never asks a model to interpret a clock or timezone.

package accounts

import (
	"math"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// WindowApplies is whether a scoped quota window applies to the selected
// model.
func WindowApplies(window *wiretypes.QuotaWindow, model string) bool {
	return window.AppliesToModel(model)
}

// QuotaScore scores quota headroom against its reset deadline. Higher
// scores mean more sustainable capacity for the requested model. False when
// no window that applies to the model says how much is left.
func QuotaScore(windows []wiretypes.QuotaWindow, model string, nowSeconds int64) (float64, bool) {
	var lowest float64
	scored := false
	for i := range windows {
		window := &windows[i]
		if !WindowApplies(window, model) {
			continue
		}
		var remaining float64
		switch {
		case window.RemainingPercent != nil:
			remaining = float64(*window.RemainingPercent)
		case window.Used != nil && window.Limit != nil && *window.Limit > 0:
			limit := float64(*window.Limit)
			remaining = min(max(float64(100*(limit-float64(*window.Used)))/limit, 0), 100)
		default:
			continue
		}
		remaining = min(remaining, 100)
		var score float64
		switch {
		case window.ResetsAtEpochSeconds != nil && *window.ResetsAtEpochSeconds <= nowSeconds:
			score = 1
		case remaining == 0:
			score = 0
		case window.ResetsAtEpochSeconds != nil && window.DurationSeconds != nil && *window.DurationSeconds > 0:
			duration := *window.DurationSeconds
			secondsLeft := min(max(core.SaturatingSubInt64(*window.ResetsAtEpochSeconds, nowSeconds), 0), duration)
			pace := float64(100*float64(secondsLeft)) / float64(duration)
			if pace <= recoveryEpsilon {
				score = 4
			} else {
				score = min(remaining/pace, 4)
			}
		default:
			score = min(remaining/50, 4)
		}
		if !scored || score < lowest {
			lowest = score
		}
		scored = true
	}
	return lowest, scored
}

// recoveryEpsilon is Rust's f64::EPSILON.
const recoveryEpsilon = 2.220446049250313e-16

// MergeResetWindows re-exports client.MergeResetWindows (Rust's
// `pub use mj_client::quota::merge_reset_windows`).
func MergeResetWindows(windows *[]wiretypes.QuotaWindow, cached []wiretypes.QuotaWindow) bool {
	return wiretypes.MergeResetWindows(windows, cached)
}

// StatedReset is a reset deadline a provider stated in its own message, and
// whether it was stated as a duration from the refusal (Antigravity:
// "Resets in 40s"). A relative statement is only true of the moment it was
// read: repeating it after a retry says nothing new about the deadline.
type StatedReset struct {
	At       int64
	Relative bool
}

// MessageReset is the reset deadline message states: the first mention of
// "reset" followed by a time or a duration. A mention that states neither,
// such as "git reset --hard", and a word that only contains "reset", such as
// "preset", do not end the search (#3236).
func MessageReset(message string, observedMs int64) *StatedReset {
	observed := time.UnixMilli(observedMs)
	if observed.Unix() < core.ChronoMinUnix || observed.Unix() > core.ChronoMaxUnix {
		return nil
	}
	now := quotaFixed(observed.In(time.Local))
	// ASCII lowercasing keeps every byte offset, so the indexes read the
	// original message.
	lowered := core.ASCIILowercase(message)
	const word = "reset"
	next := strings.Index(lowered, word)
	for next >= 0 {
		index, end, truncated := next, len(message), false
		// A mention is read up to the next one, which keeps the search one
		// pass: no time or duration contains the word.
		if after := strings.Index(lowered[index+len(word):], word); after >= 0 {
			next = index + len(word) + after
			end, truncated = next, true
		} else {
			next = -1
		}
		if before, _ := utf8.DecodeLastRuneInString(message[:index]); unicode.IsLetter(before) || unicode.IsDigit(before) {
			continue
		}
		if stated := statedReset(message[index+len(word):end], truncated, now); stated != nil {
			return stated
		}
	}
	return nil
}

// statedReset is the reset that value, the text after one mention of
// "reset", states. A statement fills the rest of its line, so when value
// was truncated at a later mention, that mention must start a later line.
func statedReset(value string, truncated bool, now time.Time) *StatedReset {
	// Only leading space is trimmed, so a line break before the later
	// mention still ends the line.
	value = strings.TrimLeftFunc(strings.TrimLeft(value, "s"), unicode.IsSpace)
	value = strings.TrimPrefix(value, "at ")
	value = strings.TrimLeftFunc(strings.TrimLeft(value, ":"), unicode.IsSpace)
	if value == "" {
		return nil
	}
	line, _, ended := strings.Cut(value, "\n")
	if truncated && !ended {
		return nil
	}
	line = strings.TrimSuffix(line, "\r")
	value = strings.TrimRight(strings.TrimSpace(line), ".")
	// Some providers name the wait as a duration from the refusal
	// (Antigravity: "Resets in 40s") rather than a wall-clock time.
	if seconds, ok := durationSeconds(value); ok {
		if now.Unix() > math.MaxInt64-seconds {
			return nil
		}
		return &StatedReset{At: now.Unix() + seconds, Relative: true}
	}
	at, ok := NormalizeResetAt(value, now)
	if !ok {
		return nil
	}
	return &StatedReset{At: at.Unix(), Relative: false}
}

// durationSeconds is the seconds in a duration stated in words, as in
// Antigravity's "Resets in 40s" or "Resets in 102h19m11s". Anything else
// (`at 14:00`, `Aug 14 at 4am`, `2026-11-12T19:52:53Z`) is not a duration and
// the caller keeps its wall-clock parsing.
func durationSeconds(value string) (int64, bool) {
	value = strings.TrimSpace(value)
	if rest, ok := strings.CutPrefix(value, "in "); ok {
		value = strings.TrimLeftFunc(rest, unicode.IsSpace)
	}
	chars := []rune(value)
	at := 0
	var total int64
	stated := false
	for {
		for at < len(chars) && (unicode.IsSpace(chars[at]) || chars[at] == ',') {
			at++
		}
		if at == len(chars) {
			break
		}
		start := at
		for at < len(chars) && chars[at] >= '0' && chars[at] <= '9' {
			at++
		}
		amount := string(chars[start:at])
		for at < len(chars) && unicode.IsSpace(chars[at]) {
			at++
		}
		start = at
		for at < len(chars) && (chars[at] >= 'a' && chars[at] <= 'z' || chars[at] >= 'A' && chars[at] <= 'Z') {
			at++
		}
		unit := string(chars[start:at])
		if amount == "" || unit == "" {
			return 0, false
		}
		var unitSeconds int64
		switch core.ASCIILowercase(unit) {
		case "s", "sec", "secs", "second", "seconds":
			unitSeconds = 1
		case "m", "min", "mins", "minute", "minutes":
			unitSeconds = 60
		case "h", "hr", "hrs", "hour", "hours":
			unitSeconds = 60 * 60
		case "d", "day", "days":
			unitSeconds = 24 * 60 * 60
		case "w", "wk", "wks", "week", "weeks":
			unitSeconds = 7 * 24 * 60 * 60
		default:
			return 0, false
		}
		parsed, err := strconv.ParseInt(amount, 10, 64)
		if err != nil || parsed > math.MaxInt64/unitSeconds {
			return 0, false
		}
		seconds := parsed * unitSeconds
		if total > math.MaxInt64-seconds {
			return 0, false
		}
		total += seconds
		stated = true
	}
	return total, stated
}

// Exhausted is whether window shows no quota left and has not reset by
// nowSeconds.
func Exhausted(window *wiretypes.QuotaWindow, nowSeconds int64) bool {
	if window.ResetsAtEpochSeconds != nil && *window.ResetsAtEpochSeconds <= nowSeconds {
		return false
	}
	if window.RemainingPercent != nil && *window.RemainingPercent == 0 {
		return true
	}
	return window.Used != nil && window.Limit != nil && *window.Limit > 0 && *window.Used >= *window.Limit
}

// LongWindowStop: only a long allowance with a distant or unknown
// continuation time merits a Move.
func LongWindowStop(windows []wiretypes.QuotaWindow, model string, explicit *int64, reset *int64, nowSeconds int64) bool {
	const fiveHours = 5 * 60 * 60
	anyExhausted, weeklyExhausted := false, false
	for i := range windows {
		window := &windows[i]
		if WindowApplies(window, model) && Exhausted(window, nowSeconds) {
			anyExhausted = true
			weeklyExhausted = weeklyExhausted || window.IsWeeklyOrLonger()
		}
	}
	if !anyExhausted {
		return explicit != nil && core.SaturatingSubInt64(*explicit, nowSeconds) > fiveHours
	}
	return weeklyExhausted && (reset == nil || core.SaturatingSubInt64(*reset, nowSeconds) > fiveHours)
}

// RecoveryReset: a reset already used for an unsuccessful retry cannot
// schedule another retry. A provider's explicit reset is the recovery time
// for the refusal itself, so it decides over exhausted windows; the windows
// decide when the provider stated none.
func RecoveryReset(windows []wiretypes.QuotaWindow, explicit *int64, nowSeconds int64, consumed *int64) *int64 {
	usable := func(time *int64) bool {
		return time != nil && *time > nowSeconds && (consumed == nil || *time > *consumed)
	}
	if usable(explicit) {
		reset := *explicit
		return &reset
	}
	anyExhausted := false
	var furthest int64
	for i := range windows {
		window := &windows[i]
		if !Exhausted(window, nowSeconds) {
			continue
		}
		// Unknown exhausted windows must not be silently ignored; without a
		// stated deadline there is no bound to wait for.
		if !usable(window.ResetsAtEpochSeconds) {
			return nil
		}
		reset := *window.ResetsAtEpochSeconds
		if !anyExhausted || reset > furthest {
			furthest = reset
		}
		anyExhausted = true
	}
	if anyExhausted {
		return &furthest
	}
	var earliest *int64
	for i := range windows {
		if reset := windows[i].ResetsAtEpochSeconds; usable(reset) && (earliest == nil || *reset < *earliest) {
			value := *reset
			earliest = &value
		}
	}
	return earliest
}

// RetryDeadline is the deadline for the next attempt after a refusal.
//
// A provider's message names the limit that just refused the turn; its quota
// report says which allowances are out overall, and those are not always the
// same limit (Antigravity refused a turn on its five-hour allowance while the
// report showed only the weekly one exhausted, days away — #1555). So a
// stated deadline decides the wait, and the report decides it only when the
// message states none: an exhausted allowance's furthest reset, or the
// earliest reset otherwise. An available allowance's reset never shortens
// the wait, because nothing says that allowance is what refused the turn.
//
// Every refusal is decided on what that refusal reported, including one that
// repeats an earlier duration: the provider is the owner of its own limit,
// and the only thing distinguishing a repeated statement from a new limit is
// a guess this code cannot check. Waiting is bounded by that report either
// way, since each attempt is spaced by the reset it names plus a minute, so
// repeated refusals pace themselves instead of spinning. A deadline already
// in the past has arrived, so the retry is due now rather than at a reset
// read earlier.
func RetryDeadline(windows []wiretypes.QuotaWindow, stated *StatedReset, nowSeconds int64, consumed *int64) *int64 {
	if stated != nil && (consumed == nil || stated.At > *consumed) {
		at := max(stated.At, nowSeconds)
		return &at
	}
	return RecoveryReset(windows, nil, nowSeconds, consumed)
}
