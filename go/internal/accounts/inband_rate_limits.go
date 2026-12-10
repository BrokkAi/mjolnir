package accounts

import (
	"context"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// InBandRateLimitWindowObservation holds one accepted window and its comparison
// with the polled quota available at the time it was accepted.
type InBandRateLimitWindowObservation struct {
	Window            core.InBandRateLimitWindow
	Provider          core.HarnessKind
	ObservedAtMs      int64
	PolledUtilization *float64
	Delta             *float64
}

// InBandRateLimitObservation is a profile's shadow telemetry, never a scheduling input.
type InBandRateLimitObservation struct {
	Windows            map[string]InBandRateLimitWindowObservation
	Status             *string
	StatusObservedAtMs *int64
	AcceptedReadings   uint64
	StaleReadings      uint64
	// PredatingReadings counts readings refused because they were emitted
	// before the profile's current login identity began.
	PredatingReadings        uint64
	LastAcceptedObservedAtMs int64
}

// InBandRateLimits is the daemon's record of the latest in-band rate-limit
// reading per profile and window (#1775). It is shadow telemetry: profile
// selection reads polled quota only. The zero value is ready to use.
type InBandRateLimits struct {
	mu       sync.Mutex
	profiles map[string]InBandRateLimitObservation
	// identitySince is, per profile, when the profile's current login
	// identity began, in epoch milliseconds. A turn selection names only
	// the profile, so a reading emitted before this time belongs to the
	// login the profile named earlier and is refused. The boundary and the
	// records live under one lock, so a reset and a recording cannot
	// interleave into a wrong answer.
	identitySince map[string]int64
	// polled is each profile's last good polled windows, replaced whole by
	// the quota policy whenever it publishes reports (Publish).
	// Holding them under the same lock makes each comparison read the
	// polling identity the recording is checked against.
	polled map[string][]wiretypes.QuotaWindow
	// futureAccepted is, per profile, the observation times of accepted
	// readings dated at or after the tracker's clock when they were
	// recorded. An identity boundary is taken from the same clock under
	// the same lock, later than every earlier recording, so only these
	// readings can be at or after it: they are exactly the readings a reset
	// keeps counting. Such dates arise only from clock skew, so the lists
	// stay short, and entries older than the clock are pruned.
	futureAccepted map[string][]int64
	// now is the tracker's clock in epoch milliseconds; nil is the wall
	// clock. Tests set it.
	now func() int64
}

func (t *InBandRateLimits) clock() int64 {
	if t.now != nil {
		return t.now()
	}
	return time.Now().UnixMilli()
}

func clonePtr[T any](p *T) *T {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}
func cloneInBandWindow(w core.InBandRateLimitWindow) core.InBandRateLimitWindow {
	w.DurationMins = clonePtr(w.DurationMins)
	w.Utilization = clonePtr(w.Utilization)
	w.RawUtilization = clonePtr(w.RawUtilization)
	w.ResetsAtMs = clonePtr(w.ResetsAtMs)
	return w
}
func cloneInBandObservation(o InBandRateLimitObservation) InBandRateLimitObservation {
	o.Status = clonePtr(o.Status)
	o.StatusObservedAtMs = clonePtr(o.StatusObservedAtMs)
	windows := make(map[string]InBandRateLimitWindowObservation, len(o.Windows))
	for k, w := range o.Windows {
		w.Window = cloneInBandWindow(w.Window)
		w.PolledUtilization = clonePtr(w.PolledUtilization)
		w.Delta = clonePtr(w.Delta)
		windows[k] = w
	}
	o.Windows = windows
	return o
}

// Record merges each window independently: a window replaces the stored one
// for its key unless the reading is older, so a one-window reading keeps the
// other windows. Readings are recorded once, after their projection page
// commits, so a reading with the same time as the stored one is a distinct
// report (another session on the login) and replaces it. A partially stale
// reading counts as both accepted and stale.
func (t *InBandRateLimits) Record(profileID string, reading core.InBandRateLimitReading) bool {
	logger := slog.Default()
	logEnabled := logger.Enabled(context.Background(), slog.LevelInfo)
	var acceptedWindows []InBandRateLimitWindowObservation
	t.mu.Lock()
	if t.profiles == nil {
		t.profiles = make(map[string]InBandRateLimitObservation)
	}
	o := t.profiles[profileID]
	if o.Windows == nil {
		o.Windows = make(map[string]InBandRateLimitWindowObservation)
	}
	if reading.ObservedAtMs < t.identitySince[profileID] {
		o.PredatingReadings++
		t.profiles[profileID] = o
		t.mu.Unlock()
		return false
	}
	accepted, stale := false, false
	statusAccepted := false
	if reading.Status != nil {
		if o.StatusObservedAtMs == nil || reading.ObservedAtMs >= *o.StatusObservedAtMs {
			o.Status = clonePtr(reading.Status)
			o.StatusObservedAtMs = clonePtr(&reading.ObservedAtMs)
			accepted = true
			statusAccepted = true
		} else {
			stale = true
		}
	}
	for _, w := range reading.Windows {
		if old, ok := o.Windows[w.Key]; ok && reading.ObservedAtMs < old.ObservedAtMs {
			stale = true
			continue
		}
		entry := InBandRateLimitWindowObservation{Window: cloneInBandWindow(w), Provider: reading.Provider, ObservedAtMs: reading.ObservedAtMs}
		if polledUsed, ok := inBandPolledUsed(w, reading.Windows, reading.ObservedAtMs, t.polled[profileID]); ok {
			delta := *w.Utilization - polledUsed
			entry.PolledUtilization = &polledUsed
			entry.Delta = &delta
		}
		o.Windows[w.Key] = entry
		accepted = true
		if logEnabled {
			acceptedWindows = append(acceptedWindows, entry)
		}
	}
	if accepted {
		now := t.clock()
		future := slices.DeleteFunc(t.futureAccepted[profileID], func(at int64) bool { return at < now })
		if reading.ObservedAtMs >= now {
			future = append(future, reading.ObservedAtMs)
		}
		if t.futureAccepted == nil {
			t.futureAccepted = make(map[string][]int64)
		}
		t.futureAccepted[profileID] = future
		o.AcceptedReadings++
		o.LastAcceptedObservedAtMs = max(o.LastAcceptedObservedAtMs, reading.ObservedAtMs)
	}
	if stale {
		o.StaleReadings++
	}
	t.profiles[profileID] = o
	var logs [][]any
	if logEnabled {
		for _, entry := range acceptedWindows {
			logs = append(logs, inBandRateLimitLogAttrs(profileID, entry, o))
		}
	}
	if logEnabled && statusAccepted && len(acceptedWindows) == 0 {
		attrs := []any{
			"profile_id", profileID,
			"provider", string(reading.Provider),
			"observed_at_ms", reading.ObservedAtMs,
			"status", *o.Status,
			"accepted_readings", o.AcceptedReadings,
			"stale_readings", o.StaleReadings,
		}
		logs = append(logs, attrs)
	}
	t.mu.Unlock()
	for _, entry := range logs {
		logger.Info("observed in-band rate limit", entry...)
	}
	return accepted
}

func inBandRateLimitLogAttrs(profileID string, entry InBandRateLimitWindowObservation, observation InBandRateLimitObservation) []any {
	attrs := []any{
		"profile_id", profileID,
		"provider", string(entry.Provider),
		"window", entry.Window.Key,
		"observed_at_ms", entry.ObservedAtMs,
		"accepted_readings", observation.AcceptedReadings,
		"stale_readings", observation.StaleReadings,
	}
	if observation.Status != nil {
		attrs = append(attrs, "status", *observation.Status)
	}
	if entry.Window.Utilization != nil {
		attrs = append(attrs, "utilization", *entry.Window.Utilization)
	}
	if entry.PolledUtilization != nil {
		attrs = append(attrs, "polled_utilization", *entry.PolledUtilization)
	}
	if entry.Delta != nil {
		attrs = append(attrs, "delta", *entry.Delta)
	}
	if entry.Window.ResetsAtMs != nil {
		attrs = append(attrs, "resets_at_ms", *entry.Window.ResetsAtMs)
	}
	return attrs
}

// inBandPolledUsed is the used share of the polled window that measures the
// same allowance as window, if exactly one does. When two windows of the
// reading or two polled windows fit the same allowance, the pairing is
// ambiguous and there is no comparison.
func inBandPolledUsed(window core.InBandRateLimitWindow, reading []core.InBandRateLimitWindow, observedAtMs int64, polled []wiretypes.QuotaWindow) (float64, bool) {
	if window.Utilization == nil || window.DurationMins == nil {
		return 0, false
	}
	scope, scoped := inBandWindowScope(window)
	for _, other := range reading {
		if other.Key == window.Key || other.DurationMins == nil || *other.DurationMins != *window.DurationMins {
			continue
		}
		if otherScope, otherScoped := inBandWindowScope(other); otherScoped == scoped && otherScope == scope {
			return 0, false
		}
	}
	var match *wiretypes.QuotaWindow
	for i := range polled {
		p := &polled[i]
		if scoped != (p.ModelScope != nil) || (scoped && *p.ModelScope != scope) || !inBandPolledSpans(p, *window.DurationMins) {
			continue
		}
		if match != nil {
			return 0, false
		}
		match = p
	}
	if match == nil {
		return 0, false
	}
	if match.ResetsAtEpochSeconds != nil {
		polledResetSeconds := *match.ResetsAtEpochSeconds
		// In-band resets are normalized to epoch milliseconds, while polled
		// quota resets are epoch seconds. Compare at the wire's second
		// precision: a 120-second coalescing tolerance is for cache jitter,
		// not evidence that two readings describe the same quota period.
		if window.ResetsAtMs != nil && *window.ResetsAtMs/1000 != polledResetSeconds {
			return 0, false
		}
		// The poll belongs to an already-ended period even when the in-band
		// provider omitted its reset timestamp. Division preserves the exact
		// second boundary without multiplying the wire timestamp by 1000.
		if observedAtMs/1000 >= polledResetSeconds {
			return 0, false
		}
	}
	remaining, ok := match.RemainingPct()
	if !ok {
		return 0, false
	}
	return (100 - remaining) / 100, true
}

// inBandWindowScope is the model scope of a Claude `seven_day_<scope>`
// window, matching the scope polling gives the same allowance.
func inBandWindowScope(window core.InBandRateLimitWindow) (string, bool) {
	scope, scoped := strings.CutPrefix(window.Key, core.InBandRateLimitWindowSevenDay+"_")
	if !scoped {
		return "", false
	}
	return scope, true
}

// inBandPolledSpans is whether a polled window lasts mins minutes. A polled
// window without a declared duration (Claude's legacy usage response) is
// read from its label, as the quota surfaces read it.
func inBandPolledSpans(p *wiretypes.QuotaWindow, mins int64) bool {
	if p.DurationSeconds != nil {
		return *p.DurationSeconds == mins*60
	}
	switch mins * 60 {
	case wiretypes.WeeklyPeriodSeconds:
		return p.HasWeeklyPeriodDuration()
	case 5 * 60 * 60:
		return p.IsFiveHour()
	}
	return false
}

// Publish applies one quota publication: every profile's polled windows
// (the tracker takes ownership of windows) and, for each profile in resets,
// a new login identity starting now on the tracker's clock. The policy
// resets a profile whose held identity it drops or replaces. Both change in
// one step under the tracker's lock, so no recording or read sees a new
// login's windows with the previous login's boundary.
//
// For a reset profile, observations emitted before the boundary are
// dropped and later readings from before it are refused; observations
// emitted at or after it are kept, whichever call ran first. Counters
// restart with the identity and count every reading accepted at or after
// the boundary, including one whose windows a newer reading replaced.
func (t *InBandRateLimits) Publish(windows map[string][]wiretypes.QuotaWindow, resets []string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.polled = windows
	atMs := t.clock()
	for _, profileID := range resets {
		t.resetIdentityLocked(profileID, atMs)
	}
}

func (t *InBandRateLimits) resetIdentityLocked(profileID string, sinceMs int64) {
	if t.identitySince == nil {
		t.identitySince = make(map[string]int64)
	}
	if sinceMs <= t.identitySince[profileID] {
		return
	}
	t.identitySince[profileID] = sinceMs
	future := slices.DeleteFunc(t.futureAccepted[profileID], func(at int64) bool { return at < sinceMs })
	if len(future) == 0 {
		delete(t.futureAccepted, profileID)
	} else {
		t.futureAccepted[profileID] = future
	}
	o, ok := t.profiles[profileID]
	if !ok {
		return
	}
	kept := InBandRateLimitObservation{Windows: make(map[string]InBandRateLimitWindowObservation)}
	for key, window := range o.Windows {
		if window.ObservedAtMs >= sinceMs {
			kept.Windows[key] = window
			kept.LastAcceptedObservedAtMs = max(kept.LastAcceptedObservedAtMs, window.ObservedAtMs)
		}
	}
	if o.StatusObservedAtMs != nil && *o.StatusObservedAtMs >= sinceMs {
		kept.Status, kept.StatusObservedAtMs = o.Status, o.StatusObservedAtMs
		kept.LastAcceptedObservedAtMs = max(kept.LastAcceptedObservedAtMs, *o.StatusObservedAtMs)
	}
	if len(kept.Windows) == 0 && kept.Status == nil {
		delete(t.profiles, profileID)
		return
	}
	kept.AcceptedReadings = uint64(len(future))
	t.profiles[profileID] = kept
}

// Observation is a deep copy of the profile's observation, if any. Accepted
// comparisons are also emitted to structured daemon logs via Record.
func (t *InBandRateLimits) Observation(profileID string) (InBandRateLimitObservation, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	o, ok := t.profiles[profileID]
	if !ok {
		return InBandRateLimitObservation{}, false
	}
	return cloneInBandObservation(o), true
}

var sharedInBandRateLimits = sync.OnceValue(func() *InBandRateLimits { return &InBandRateLimits{} })

// InBandRateLimitsShared is the process-wide in-band rate-limit tracker.
func InBandRateLimitsShared() *InBandRateLimits { return sharedInBandRateLimits() }

// RecordSharedInBandRateLimit records a reading in the shared tracker.
func RecordSharedInBandRateLimit(profileID string, reading core.InBandRateLimitReading) bool {
	return InBandRateLimitsShared().Record(profileID, reading)
}
