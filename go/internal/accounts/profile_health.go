// Port of mj-accounts/src/profile_health.rs.

// Temporary profile health learned from provider failures (#1361).
//
// A turn that fails because the provider will not serve this account now
// (rate limit, exhausted plan, provider outage) marks its profile and model
// unhealthy for a backoff, so the next spawn chooses another profile instead
// of failing the same way. A later successful turn clears a mark only when
// it completed after that mark was set. A malformed request, a refused login
// (which `RejectedLogins` owns) and network trouble on our side are not
// marks. Quota reports can extend active quota marks to the reported reset.

package accounts

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

const (
	// healthBaseBackoff is the first backoff, doubled for each further
	// failure that follows soon after the previous mark ended.
	healthBaseBackoff              = 60 * time.Second
	healthMaxBackoff               = 15 * time.Minute
	healthProviderErrorBaseBackoff = 8 * time.Second
	healthProviderErrorMaxBackoff  = 64 * time.Second
	// healthQuietReset: a failure this long after the previous mark ended
	// starts over at the base backoff for the new fault.
	healthQuietReset = 10 * time.Minute
)

// ProfileFault is why a provider will not serve a profile now.
type ProfileFault int

const (
	ProfileFaultRateLimited ProfileFault = iota
	ProfileFaultQuotaExhausted
	ProfileFaultProviderError
)

// ProfileFaultOf is the fault a failed turn's diagnostic shows, if it is
// the profile's and not the request's. Codex reports typed `sessionFailure`
// categories (`limit` for a rate limit, `service` for a provider error);
// other bridges may report an HTTP status instead.
func ProfileFaultOf(diagnostic *core.TurnDiagnostic) (ProfileFault, bool) {
	if diagnostic.IsUsageLimit() || (diagnostic.HTTPStatus != nil && *diagnostic.HTTPStatus == 402) {
		return ProfileFaultQuotaExhausted, true
	}
	if diagnostic.IsRateLimit() {
		return ProfileFaultRateLimited, true
	}
	if diagnostic.IsOverload() {
		return ProfileFaultProviderError, true
	}
	return 0, false
}

// TurnHealth is what a finished turn shows about its profile and model:
// TurnHealthFailed or TurnHealthSucceeded.
//
//sumtype:decl
type TurnHealth interface{ isTurnHealth() }

type TurnHealthFailed struct {
	Fault      ProfileFault
	Diagnostic core.TurnDiagnostic
}

// TurnHealthSucceeded is a turn that completed at CompletedAt.
type TurnHealthSucceeded struct{ CompletedAt time.Time }

func (TurnHealthFailed) isTurnHealth()    {}
func (TurnHealthSucceeded) isTurnHealth() {}

// Unhealthy is a profile and model that should not take new work before
// Until.
type Unhealthy struct {
	Fault ProfileFault
	Until time.Time
	// Message is the provider's own words for the failure that set the mark.
	Message string
}

// Describe is "profile codex2 is rate-limited until 2026-11-18 14:05:00 UTC
// (exceeded retry limit, ...)". The date is always shown: a weekly reset days
// away must not read as a time later today.
func (u *Unhealthy) Describe(profileID string) l10n.Message {
	until := u.Until.UTC().Format("2006-01-02 15:04:05 UTC")
	switch u.Fault {
	case ProfileFaultRateLimited:
		return l10n.Msg("profile %s is rate-limited until %s (%s)", profileID, until, u.Message)
	case ProfileFaultQuotaExhausted:
		return l10n.Msg("profile %s is out of quota until %s (%s)", profileID, until, u.Message)
	case ProfileFaultProviderError:
		return l10n.Msg("profile %s is failing at the provider until %s (%s)", profileID, until, u.Message)
	}
	panic(fmt.Sprintf("unclassified profile fault %d", u.Fault))
}

type healthMark struct {
	unhealthy     Unhealthy
	strikes       uint32
	setAt         time.Time
	explicitReset *int64
}

// healthKey is `(profile_id, model)`.
type healthKey struct {
	profileID string
	model     string
}

// ProfileHealth is the daemon's one record of profile health, keyed by
// profile and model. The zero value is empty and ready to use.
type ProfileHealth struct {
	faultObservers []*faultObserver
	marks          map[healthKey]*healthMark
	quotaWindows   map[string][]wiretypes.QuotaWindow
}

// FaultObserver hears of a rate-limited or exhausted turn: the profile, the
// fault, and the time in epoch seconds. It returns false once it no longer
// listens, and is then removed.
type FaultObserver func(profileID string, fault ProfileFault, epochSeconds uint64) bool

// faultObserver gives a registered observer the identity Rust's Arc
// pointer gives it.
type faultObserver struct {
	observe FaultObserver
}

// RegisterFaultObserver adds an observer of rate-limited and exhausted
// turns recorded through ObserveSharedProfileHealth.
func (h *ProfileHealth) RegisterFaultObserver(observer FaultObserver) {
	h.faultObservers = append(h.faultObservers, &faultObserver{observe: observer})
}

// ObserveSharedProfileHealth records a turn in the shared health and
// notifies fault observers after releasing its lock (Rust:
// `profile_health::observe_shared`).
func ObserveSharedProfileHealth(profileID, model string, turn TurnHealth, now time.Time) {
	var fault *ProfileFault
	if failed, ok := turn.(TurnHealthFailed); ok &&
		(failed.Fault == ProfileFaultRateLimited || failed.Fault == ProfileFaultQuotaExhausted) {
		fault = &failed.Fault
	}
	shared := ProfileHealthShared()
	shared.Lock()
	shared.Health.Observe(profileID, model, turn, now)
	var observers []*faultObserver
	if fault != nil {
		observers = slices.Clone(shared.Health.faultObservers)
	}
	shared.Unlock()
	if fault == nil {
		return
	}
	seconds := uint64(0)
	if unix := now.Unix(); unix > 0 {
		seconds = uint64(unix)
	}
	var dead []*faultObserver
	for _, observer := range observers {
		if !observer.observe(profileID, *fault, seconds) {
			dead = append(dead, observer)
		}
	}
	if len(dead) > 0 {
		shared.Lock()
		shared.Health.faultObservers = slices.DeleteFunc(shared.Health.faultObservers, func(observer *faultObserver) bool {
			return slices.Contains(dead, observer)
		})
		shared.Unlock()
	}
}

// LockedProfileHealth is Rust's `Mutex<ProfileHealth>`.
type LockedProfileHealth struct {
	sync.Mutex
	Health ProfileHealth
}

var sharedProfileHealth = sync.OnceValue(func() *LockedProfileHealth { return &LockedProfileHealth{} })

// ProfileHealthShared is the process-wide owner of provider health marks
// (Rust: `profile_health::shared`).
func ProfileHealthShared() *LockedProfileHealth { return sharedProfileHealth() }

// Record records a failed turn of profileID running model. Failures that
// arrive while the profile is already marked do not lengthen the mark:
// several sessions that started before the mark all fail together, and that
// is one event, not many. A failure soon after a mark ended doubles the
// backoff using the schedule for its fault. A provider reset time, when
// given, sets the end. Quota marks also use the latest quota report.
func (h *ProfileHealth) Record(profileID, model string, fault ProfileFault, diagnostic *core.TurnDiagnostic, now time.Time) {
	key := healthKey{profileID: profileID, model: model}
	strikes := uint32(1)
	if mark, ok := h.marks[key]; ok {
		if mark.unhealthy.Until.After(now) {
			return
		}
		if mark.unhealthy.Until.Add(healthQuietReset).After(now) {
			strikes = mark.strikes + 1
		}
	}
	base, maximum := healthBaseBackoff, healthMaxBackoff
	if fault == ProfileFaultProviderError {
		base, maximum = healthProviderErrorBaseBackoff, healthProviderErrorMaxBackoff
	}
	backoff := min(base*time.Duration(uint64(1)<<min(strikes-1, 16)), maximum)
	explicitResetAt, hasExplicitResetAt := profileHealthProviderReset(diagnostic, now)
	var explicitReset *int64
	if hasExplicitResetAt {
		seconds := explicitResetAt.Unix()
		explicitReset = &seconds
	} else if fault == ProfileFaultQuotaExhausted {
		if stated := MessageReset(diagnostic.Message, now.UnixMilli()); stated != nil {
			at := stated.At
			explicitReset = &at
		}
	}
	until := now.Add(backoff)
	if fault == ProfileFaultQuotaExhausted {
		if reset, ok := profileHealthQuotaReset(h.quotaWindows[profileID], model, explicitReset, now); ok {
			until = reset
		}
	} else if hasExplicitResetAt {
		until = explicitResetAt
	}
	if h.marks == nil {
		h.marks = map[healthKey]*healthMark{}
	}
	h.marks[key] = &healthMark{
		unhealthy:     Unhealthy{Fault: fault, Until: until, Message: diagnostic.Message},
		strikes:       strikes,
		setAt:         now,
		explicitReset: explicitReset,
	}
}

// Observe records what a finished turn of profileID running model shows.
func (h *ProfileHealth) Observe(profileID, model string, turn TurnHealth, now time.Time) {
	switch turn := turn.(type) {
	case TurnHealthFailed:
		h.Record(profileID, model, turn.Fault, &turn.Diagnostic, now)
	case TurnHealthSucceeded:
		h.RecordSuccess(profileID, model, turn.CompletedAt)
	}
}

// RecordSuccess clears a mark, and its strikes, for a successful turn that
// completed after the mark was set. An older success says nothing about the
// failure that set the mark, for example when a session catches up on
// events recorded before it.
func (h *ProfileHealth) RecordSuccess(profileID, model string, completedAt time.Time) {
	key := healthKey{profileID: profileID, model: model}
	if mark, ok := h.marks[key]; ok && completedAt.After(mark.setAt) {
		delete(h.marks, key)
	}
}

// HasMarks is whether any mark still affects selection or the next
// failure's backoff at now. A mark past its quiet reset is the same as none.
func (h *ProfileHealth) HasMarks(now time.Time) bool {
	for _, mark := range h.marks {
		if mark.unhealthy.Until.Add(healthQuietReset).After(now) {
			return true
		}
	}
	return false
}

// ObserveQuota replaces the latest quota windows for a profile and extends
// active quota marks when the report gives a later reset. A report never
// shortens a mark or overrides a provider-stated recovery time; only a
// successful turn ends one early.
func (h *ProfileHealth) ObserveQuota(profileID string, windows []wiretypes.QuotaWindow, now time.Time) {
	if h.quotaWindows == nil {
		h.quotaWindows = map[string][]wiretypes.QuotaWindow{}
	}
	h.quotaWindows[profileID] = slices.Clone(windows)
	for key, mark := range h.marks {
		if key.profileID != profileID || mark.unhealthy.Fault != ProfileFaultQuotaExhausted || !mark.unhealthy.Until.After(now) {
			continue
		}
		if reset, ok := profileHealthQuotaReset(windows, key.model, mark.explicitReset, now); ok && reset.After(mark.unhealthy.Until) {
			mark.unhealthy.Until = reset
		}
	}
}

// ForgetQuota forgets a profile's quota windows when the profile is no
// longer enabled.
func (h *ProfileHealth) ForgetQuota(profileID string) {
	delete(h.quotaWindows, profileID)
}

// Unhealthy is the mark on profileID and model that has not yet ended.
func (h *ProfileHealth) Unhealthy(profileID, model string, now time.Time) *Unhealthy {
	mark, ok := h.marks[healthKey{profileID: profileID, model: model}]
	if !ok || !mark.unhealthy.Until.After(now) {
		return nil
	}
	return &mark.unhealthy
}

// profileHealthQuotaReset is when exhausted quota comes back: the provider's
// explicit recovery time when it gave one, otherwise the exhausted windows
// (a window with quota left says nothing about the limit that failed).
func profileHealthQuotaReset(windows []wiretypes.QuotaWindow, model string, explicitReset *int64, now time.Time) (time.Time, bool) {
	nowSeconds := now.Unix()
	exhausted := []wiretypes.QuotaWindow{}
	for index := range windows {
		window := &windows[index]
		if WindowApplies(window, model) && Exhausted(window, nowSeconds) {
			exhausted = append(exhausted, *window)
		}
	}
	reset := RecoveryReset(exhausted, explicitReset, nowSeconds, nil)
	if reset == nil || *reset < 0 {
		return time.Time{}, false
	}
	return time.Unix(*reset, 0), true
}

// profileHealthProviderReset is the provider's reset time, when it gave one
// in a supported form.
func profileHealthProviderReset(diagnostic *core.TurnDiagnostic, now time.Time) (time.Time, bool) {
	if diagnostic.ResetAt != nil {
		if at, ok := profileHealthResetAt(strings.TrimSpace(*diagnostic.ResetAt), now); ok {
			return at, true
		}
	}
	// Otherwise the provider's retry delay, when it gave a positive one
	// that lands inside chrono's calendar.
	if seconds := diagnostic.RetryAfterSeconds; seconds != nil && *seconds > 0 && *seconds <= math.MaxInt64 {
		secs := int64(*seconds)
		// chrono's TimeDelta::try_seconds refuses more than i64::MAX
		// milliseconds.
		if secs <= math.MaxInt64/1000 {
			if at, ok := core.ChronoCheckedAddSeconds(now, secs); ok {
				return at, true
			}
		}
	}
	return time.Time{}, false
}

// profileHealthResetAt reads a provider reset value: epoch seconds or
// milliseconds, an RFC 2822 date, or a reset phrase in local time; only a
// future time counts.
func profileHealthResetAt(value string, now time.Time) (time.Time, bool) {
	var at time.Time
	if number, ok := profileHealthParseU64(value); ok {
		millis := number
		if number <= 100_000_000_000 {
			if number > (1<<64-1)/1000 {
				return time.Time{}, false
			}
			millis = number * 1000
		}
		at = time.Unix(int64(millis/1000), int64(millis%1000)*int64(time.Millisecond))
	} else if date, ok := core.ParseChronoRFC2822(value); ok {
		at = date
	} else {
		_, offset := now.Local().Zone()
		localNow := now.In(time.FixedZone("", offset))
		normalized, ok := NormalizeResetAt(value, localNow)
		if !ok {
			return time.Time{}, false
		}
		at = normalized
	}
	if !at.After(now) {
		return time.Time{}, false
	}
	return at, true
}

// profileHealthParseU64 is Rust's `str::parse::<u64>`: decimal digits after
// an optional `+`.
func profileHealthParseU64(value string) (uint64, bool) {
	digits := strings.TrimPrefix(value, "+")
	if digits == "" || strings.ContainsFunc(digits, func(r rune) bool { return r < '0' || r > '9' }) {
		return 0, false
	}
	number, err := strconv.ParseUint(digits, 10, 64)
	return number, err == nil
}
