// Port of mj-server/src/server/api/wait.rs.
//
// `POST /api/v1/sessions/{session_id}/wait`: block until a turn ends, or the
// caller's timeout, deciding each pass with sessionruntime.ResolveWait.

package server

import (
	"context"
	"net/http"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

// wake is why the wait loop is running a pass.
type wake int

const (
	// wakeFirst is the first pass, which always decides.
	wakeFirst wake = iota
	// wakeSession: something only this session owns moved: its live actor's
	// view, its durable state while it has no actor, or a deadline its own
	// report set.
	wakeSession
	// wakePublished: the controller published a new viewer snapshot. It does
	// that for every revision of any session, so this pass decides again only
	// when this session's own published facts changed.
	wakePublished
)

// waitInputs are the published facts a wait decides from, apart from the live
// actor's view. Each has one owner that republishes the viewer snapshot when it
// changes: the session row and launch failures belong to the viewer
// projection, and the startup group and sub-agent report to the daemon's
// durable records, whose every change publishes a revision. Two values are
// equal when a pass over them would decide the same (Rust's derived
// PartialEq).
type waitInputs struct {
	session       *ViewerSession
	launchFailure *ViewerLaunchFailure
	startStatus   sessionruntime.StartStatus
	childReport   *waitChildReport
	durableRev    *uint64
}

// waitChildReport is Rust's `Option<(bool, SubagentReport)>`.
type waitChildReport struct {
	handedBack bool
	report     core.SubagentReport
}

// skippedWaitPasses counts the passes the wait loop skipped because a
// publication left the waited session's facts unchanged (Rust's `#[cfg(test)]`
// thread-local).
var skippedWaitPasses int64

// wait is `POST /api/v1/sessions/{session_id}/wait`. Extractors: Path<String>,
// Json<sessionruntime.WaitRequest>.
func wait(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/wait.rs wait")
}

func waitForTurn(ctx context.Context, state *serverState, sessionID string, request sessionruntime.WaitRequest) (WaitResponse, error) {
	panic("unported: mj-server/src/server/api/wait.rs wait_for_turn")
}

// reminderGraceEnd is when a child's pending report stops waiting on the
// reminder it was sent. Inside the grace period the report is still owed;
// after it, the turn's last message stands, and nothing is republished at that
// moment. nil when there is no deadline.
func reminderGraceEnd(observation *sessionruntime.WaitObservation, report *core.SubagentReport, nowMs int64) *time.Time {
	panic("unported: mj-server/src/server/api/wait.rs reminder_grace_end")
}

// holdGiveUpEnd is when a held child's wait on its own processes ends.
// Nothing is republished at that moment, so the wait wakes itself, one
// millisecond past it.
func holdGiveUpEnd(observation *sessionruntime.WaitObservation, nowMs int64) *time.Time {
	panic("unported: mj-server/src/server/api/wait.rs hold_give_up_end")
}

func timeoutResponse(session *ViewerSession, observation *sessionruntime.WaitObservation, request *sessionruntime.WaitRequest, timeout uint64, relay *RelayHealth) WaitResponse {
	panic("unported: mj-server/src/server/api/wait.rs timeout_response")
}

func buildObservation(
	snapshot *ViewerSnapshot,
	session *ViewerSession,
	live *client.ManagedSessionView,
	durable *TurnState,
	startStatus sessionruntime.StartStatus,
) sessionruntime.WaitObservation {
	panic("unported: mj-server/src/server/api/wait.rs build_observation")
}

// apiTurnOutcome: older v1 clients reject unknown fields inside this shared
// turn type. Usage travels in the new top-level wait field and the dedicated
// usage endpoint.
func apiTurnOutcome(turn core.MaterializedTurnOutcome) core.MaterializedTurnOutcome {
	panic("unported: mj-server/src/server/api/wait.rs api_turn_outcome")
}

func finishWait(
	ctx context.Context,
	backend SubagentBackend,
	sessionID string,
	viewerSession *ViewerSession,
	observation sessionruntime.WaitObservation,
	decision sessionruntime.WaitDecision,
	relay *RelayHealth,
) (WaitResponse, error) {
	panic("unported: mj-server/src/server/api/wait.rs finish_wait")
}
