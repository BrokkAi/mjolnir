// Port of mj-daemon/src/daemon/continuation/quota.rs.

package daemon

import (
	"context"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

type plan interface{ isPlan() }

type planObsolete struct{}

type planPending struct {
	value quotaWait
}

type planWait struct {
	value core.QuotaRecovery
}

type planMove struct {
	request     *core.MoveSessionRequest
	destination string
	reservation *accounts.PlacementReservation
	// Why the session moves, as a clause for the destination's notice.
	reason   string
	fallback core.QuotaRecovery
}

func (planObsolete) isPlan() {}
func (planPending) isPlan()  {}
func (planWait) isPlan()     {}
func (planMove) isPlan()     {}

type startMove = func(context.Context, core.MoveSessionRequest, string, core.QuotaMoveContinuation, *core.UpgradeWork) (core.MoveOutcome, error)

func eligibleDestinations(config *core.Config, source string, harness core.HarnessKind, model string, candidates []accounts.SubagentCandidate, now int64) []accounts.SubagentCandidate {
	panic("unported: mj-daemon/src/daemon/continuation/quota.rs eligible_destinations")
}

type destinationCandidate struct {
	candidate accounts.SubagentCandidate
	scheduled accounts.ScheduledCandidate
}

// Rust: `AsRef::as_ref`.
func (d *destinationCandidate) AsRef() *accounts.ScheduledCandidate {
	panic("unported: mj-daemon/src/daemon/continuation/quota.rs DestinationCandidate::as_ref")
}

func wrapDestinations(candidates []accounts.SubagentCandidate, model string) []destinationCandidate {
	panic("unported: mj-daemon/src/daemon/continuation/quota.rs wrap_destinations")
}

func localReset(ms int64) (string, bool) {
	panic("unported: mj-daemon/src/daemon/continuation/quota.rs local_reset")
}

type resolver = func(context.Context, string, client.ManagedSessionView) (plan, error)

// How far ahead a quota reset may be and still earn an automatic resume.
const autoresumeHorizonMs int64 = 16 * 60 * 60 * 1000

// Decide the stored deadline and the notice that explains it. A reset beyond
// the horizon would resume the session against a world that has moved on, so
// it records the wait rather than scheduling a continuation.
func deadline(resetAtMs *int64, nowMs int64, usedCache bool) (*int64, *int64, string) {
	panic("unported: mj-daemon/src/daemon/continuation/quota.rs deadline")
}

func message(snapshot *core.ManagedSessionSnapshot) (string, bool) {
	panic("unported: mj-daemon/src/daemon/continuation/quota.rs message")
}

// The accounting category recorded when a child was registered (`subtle` vs
// `straightforward`). Read off the event loop; a child registered by an older
// writer falls back to its latest recorded turn selection.
func storedChildCategory(ctx context.Context, id string) (string, bool) {
	panic("unported: mj-daemon/src/daemon/continuation/quota.rs stored_child_category")
}

func prepare(ctx context.Context, state *RuntimeState, id string, view *client.ManagedSessionView) (plan, error) {
	panic("unported: mj-daemon/src/daemon/continuation/quota.rs prepare")
}

func preparationRefused(notice *string, session string, profile string, errorArg error, reference string) {
	panic("unported: mj-daemon/src/daemon/continuation/quota.rs preparation_refused")
}

// The longest notice the worker accepts in a `SetQuotaRecovery` (checked in
// `mj-worker/src/relay/commands.rs`).
const noticeBytes int = 4096

// Appends `suffix` to `notice`, cutting the suffix on a character boundary and
// ending it with an ellipsis when the whole would pass the worker's limit.
func appendBounded(notice *string, suffix string) {
	panic("unported: mj-daemon/src/daemon/continuation/quota.rs append_bounded")
}

// Nested in `append_bounded` in Rust.
const appendBoundedEllipsis = "…"

func cursor(view *client.ManagedSessionView) (core.RelayCursor, error) {
	panic("unported: mj-daemon/src/daemon/continuation/quota.rs cursor")
}

type schedule struct {
	commandID string
	command   core.RelayCommand
	state     scheduleState
}

type scheduleState int

const (
	scheduleStateUnconfirmed scheduleState = iota
	scheduleStateAccepted
	scheduleStateFinished
)

func unanswered(env *environment, id string) bool {
	panic("unported: mj-daemon/src/daemon/continuation/quota.rs unanswered")
}

func finished(env *environment, id string, view *client.ManagedSessionView) bool {
	panic("unported: mj-daemon/src/daemon/continuation/quota.rs finished")
}

func waitCommandID(view *client.ManagedSessionView) (string, bool) {
	panic("unported: mj-daemon/src/daemon/continuation/quota.rs wait_command_id")
}

func admit(env *environment, id string) (*core.RecoveryAttempt, error) {
	panic("unported: mj-daemon/src/daemon/continuation/quota.rs admit")
}

func invalidRequest(errorArg error) bool {
	panic("unported: mj-daemon/src/daemon/continuation/quota.rs invalid_request")
}

func sameWaitFrontier(env *environment, id string, view *client.ManagedSessionView, current *client.ManagedSessionView, recovery *core.QuotaRecovery) bool {
	panic("unported: mj-daemon/src/daemon/continuation/quota.rs same_wait_frontier")
}

func wait(ctx context.Context, env *environment, id string, view *client.ManagedSessionView, recovery *core.QuotaRecovery) (*client.ManagedSessionView, error) {
	panic("unported: mj-daemon/src/daemon/continuation/quota.rs wait")
}

func quotaSchedule(ctx context.Context, env *environment, id string, view client.ManagedSessionView, plan plan, gate *core.Gate, work *core.UpgradeWork) (*client.ManagedSessionView, error) {
	panic("unported: mj-daemon/src/daemon/continuation/quota.rs schedule")
}

func resume(ctx context.Context, env *environment, id string, view *client.ManagedSessionView, clearArg bool) (*client.ManagedSessionView, error) {
	panic("unported: mj-daemon/src/daemon/continuation/quota.rs resume")
}
