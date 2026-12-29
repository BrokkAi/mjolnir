// Port of mj-core/src/relay/capacity.rs.
//
// Durable server retry state. Legacy capacity names remain in stored and wire
// formats.

package core

import (
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

type RetryAssessment struct {
	CommandID string       `json:"command_id"`
	Ordinal   uint64       `json:"ordinal"`
	Evidence  TurnEvidence `json:"evidence"`
}

// UnmarshalJSON requires every field, as serde does.
func (a *RetryAssessment) UnmarshalJSON(data []byte) error {
	if err := relayRequireKeys(data, reflect.TypeFor[RetryAssessment](), "command_id", "ordinal", "evidence"); err != nil {
		return err
	}
	type plain RetryAssessment
	return json.Unmarshal(data, (*plain)(a))
}

// CapacityStopReason: read-only compatibility with capacity completions
// written by older workers.
const CapacityStopReason = "ModelCapacity"

type CapacityRetry struct {
	Attempt   uint32 `json:"attempt"`
	RetryAtMs int64  `json:"retry_at_ms"`
	CommandID string `json:"command_id"`
	// Retained internally across the retry turn to advance its backoff.
	Submitted bool `json:"submitted"`
}

// UnmarshalJSON requires the fields serde requires; submitted defaults to
// false.
func (r *CapacityRetry) UnmarshalJSON(data []byte) error {
	if err := relayRequireKeys(data, reflect.TypeFor[CapacityRetry](), "attempt", "retry_at_ms", "command_id"); err != nil {
		return err
	}
	type plain CapacityRetry
	return json.Unmarshal(data, (*plain)(r))
}

func NewCapacityRetry(attempt uint32, ordinal uint64, nowMs int64) CapacityRetry {
	shift := uint32(0)
	if attempt > 0 {
		shift = min(attempt-1, 4)
	}
	delayMs := int64(60_000) * (int64(1) << shift)
	retryAt := nowMs + delayMs
	if nowMs > math.MaxInt64-delayMs {
		retryAt = math.MaxInt64
	}
	return CapacityRetry{
		Attempt:   attempt,
		RetryAtMs: retryAt,
		CommandID: GeneratedPromptServerRetry.CommandID(ordinal),
	}
}

// Armed excludes a submitted retry retained only to advance the backoff.
func (r *CapacityRetry) Armed() bool {
	return r != nil && !r.Submitted
}

// Deadline identifies the timer that may submit this retry.
func (r *CapacityRetry) Deadline() (int64, bool) {
	if !r.Armed() {
		return 0, false
	}
	return r.RetryAtMs, true
}

// NeedsNotice suppresses repeats only for the worker that announced this ID.
func (r *CapacityRetry) NeedsNotice(announced string) bool {
	return r.Armed() && r.CommandID != announced
}

// remainingSeconds is the wait until the deadline, rounded up.
func (r CapacityRetry) remainingSeconds(nowMs int64) uint64 {
	remaining := int64(0)
	if r.RetryAtMs > nowMs {
		// Saturating: a difference past int64 still means "far away".
		remaining = r.RetryAtMs - nowMs
		if remaining < 0 {
			remaining = math.MaxInt64
		}
	}
	return (uint64(remaining) + 999) / 1000
}

func (r CapacityRetry) Status(nowMs int64) string {
	seconds := r.remainingSeconds(nowMs)
	return l10n.F("Provider unavailable · retrying in %dm%02ds", seconds/60, seconds%60)
}

// Notice is the conversation's lasting record of a scheduled retry, timed
// from when it is written. The deadline is the earliest send: dispatch also
// waits for the session to be quiet (`.agents/docs/jev.md`). Status is only
// the live countdown, and it disappears once the retry is sent or replaced.
func (r CapacityRetry) Notice(nowMs int64) string {
	seconds := r.remainingSeconds(nowMs)
	return fmt.Sprintf("The provider is unavailable. Mjolnir will send \"Continue\" in %dm%02ds at the earliest, "+
		"once no needed background work is running (retry %d). A message from you replaces this retry.",
		seconds/60, seconds%60, r.Attempt)
}

// IsCapacityStopReason recognizes historical stop reasons written by an
// older worker.
func IsCapacityStopReason(stopReason string) bool {
	// CapacityStopReason has no letter with a non-ASCII case fold, so this
	// matches Rust's eq_ignore_ascii_case.
	return strings.EqualFold(stopReason, CapacityStopReason)
}

func IsCapacityRetryCommand(commandID string) bool {
	_, ok := RetriedTurn(commandID)
	return ok
}

// RetriedTurn is the completion ordinal of the turn a worker retry command
// sends again.
//
// The worker names each retry after the turn it retries: its id carries the
// ordinal at which that turn completed. Older workers used the
// capacity-retry- prefix. False when the command is not a retry.
func RetriedTurn(commandID string) (uint64, bool) {
	for _, producer := range []GeneratedPrompt{GeneratedPromptCapacityRetry, GeneratedPromptServerRetry} {
		if ordinal, ok := producer.RetryOrdinal(commandID); ok {
			return ordinal, true
		}
	}
	return 0, false
}
