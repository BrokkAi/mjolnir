// Port of mj-server/src/server/api/wait.rs.
//
// `POST /api/v1/sessions/{session_id}/wait`: block until a turn ends, or the
// caller's timeout, deciding each pass with sessionruntime.ResolveWait.

package server

import (
	"context"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"sync/atomic"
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
// thread-local). It is read and written atomically.
var skippedWaitPasses int64

// equalWaitInputs is the derived PartialEq of WaitInputs, with the session
// compared as `Arc::ptr_eq(..) || *a == *b` does.
func equalWaitInputs(a, b *waitInputs) bool {
	return equalRevisions(a.durableRev, b.durableRev) &&
		(a.session == b.session || a.session.Equal(b.session)) &&
		reflect.DeepEqual(a.launchFailure, b.launchFailure) &&
		a.startStatus == b.startStatus &&
		reflect.DeepEqual(a.childReport, b.childReport)
}

// equalRevisions is `Option<u64>` equality.
func equalRevisions(a, b *uint64) bool {
	return (a == nil && b == nil) || (a != nil && b != nil && *a == *b)
}

// launchFailureFor is the recorded launch failure that names a session.
func launchFailureFor(snapshot *ViewerSnapshot, sessionID string) *ViewerLaunchFailure {
	for i := range snapshot.LaunchFailures {
		if failure := &snapshot.LaunchFailures[i]; failure.SessionID != nil && *failure.SessionID == sessionID {
			return failure
		}
	}
	return nil
}

// wait is `POST /api/v1/sessions/{session_id}/wait`. Extractors: Path<String>,
// Json<sessionruntime.WaitRequest>.
func wait(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	sessionID := r.PathValue("session_id")
	request, err := ExtractJSON[sessionruntime.WaitRequest](r, true)
	if err != nil {
		return nil, err
	}
	answered, err := waitForTurn(ctx, state, sessionID, request)
	// A handoff tears down what a wait reads in no fixed order: the session
	// feed can close before the shutdown signal arrives. A wait is a read, so
	// any failure while the daemon is handing off sends the client to the next
	// daemon rather than reporting the teardown.
	if err != nil {
		if state.handingOff() {
			return nil, ApiFailureHandoff()
		}
		return nil, err
	}
	return JSONResponse(http.StatusOK, answered), nil
}

// handleChange is one live handle's pending change, awaited on its own
// goroutine so the wait loop can select on it with the other wake-ups. The
// goroutine is always joined: a change it consumed is never lost.
type handleChange struct {
	cancel context.CancelFunc
	done   chan error
}

// watchHandle starts waiting for the next change of handle. carried makes it
// ready at once, for a change an earlier pass consumed without acting on.
func watchHandle(ctx context.Context, handle client.SessionHandle, carried bool) *handleChange {
	watch, cancel := context.WithCancel(ctx)
	change := &handleChange{cancel: cancel, done: make(chan error, 1)}
	if carried {
		change.done <- nil
		return change
	}
	go func() {
		_, err := handle.Changed(watch)
		change.done <- err
	}()
	return change
}

// stop abandons the wait and reports whether it had already consumed a change
// (which the next pass then still owes a wake-up).
func (c *handleChange) stop() (consumed bool) {
	c.cancel()
	return <-c.done == nil
}

func waitForTurn(ctx context.Context, state *serverState, sessionID string, request sessionruntime.WaitRequest) (WaitResponse, error) {
	timeout := DefaultWaitSecs
	if request.TimeoutSecs != nil {
		timeout = *request.TimeoutSecs
	}
	if timeout == 0 || timeout > MaxWaitSecs {
		return WaitResponse{}, ApiFailureBadRequestf("timeout_secs must be between 1 and %d", MaxWaitSecs)
	}
	backend, err := backend(state)
	if err != nil {
		return WaitResponse{}, err
	}
	{
		snapshot := state.snapshotRx.Borrow()
		if _, err := requireSessionRecord(&snapshot, sessionID); err != nil {
			return WaitResponse{}, err
		}
	}
	deadline := time.NewTimer(time.Duration(timeout) * time.Second)
	defer deadline.Stop()
	snapshotRx := state.snapshotRx.Clone()
	defer snapshotRx.Close()
	var handle *client.SessionHandle
	// What the previous pass decided from, apart from the live actor's view.
	// An idle waiter used to read the store again for every other session's
	// revision, which with many waiters kept the daemon busy opening
	// connections.
	var decided *waitInputs
	observation := sessionruntime.DefaultWaitObservation()
	var relay *RelayHealth
	current := wakeFirst
	var reportDeadline *time.Time
	// A change of the live handle an earlier pass consumed while another
	// wake-up won the select.
	handleChanged := false

	// publishedFacts is the session row and launch failure the snapshot
	// publishes now.
	publishedFacts := func() (*ViewerSession, *ViewerLaunchFailure, ViewerSnapshot, error) {
		snapshot := snapshotRx.Borrow()
		session := snapshot.Sessions.getShared(sessionID)
		if session == nil {
			return nil, nil, snapshot, ApiFailureNotFoundf("unknown session")
		}
		return session, launchFailureFor(&snapshot, sessionID), snapshot, nil
	}

	for {
		// Follow a replacement actor before interpreting a durable turn.
		if handle == nil || handle.IsStopped() {
			handle, err = backend.SessionHandle(ctx, sessionID)
			if err != nil {
				return WaitResponse{}, ApiFailureFromError(ctx, err)
			}
			if handle != nil {
				current = wakeSession
			}
		}
		durableRevision, err := backend.WaitRevision(sessionID)
		if err != nil {
			return WaitResponse{}, ApiFailureFromError(ctx, err)
		}
		// Check shared durable identity before copying reports or interpreting
		// startup steps. Unrelated streaming sessions must cost no such reads.
		unchanged := false
		{
			session, launchFailure, _, err := publishedFacts()
			if err != nil {
				return WaitResponse{}, err
			}
			unchanged = current == wakePublished &&
				durableRevision != nil &&
				decided != nil &&
				equalRevisions(decided.durableRev, durableRevision) &&
				(decided.session == session || decided.session.Equal(session)) &&
				reflect.DeepEqual(decided.launchFailure, launchFailure)
		}
		var startStatus sessionruntime.StartStatus
		var childReport *SubagentReportRecord
		if !unchanged {
			startStatus, err = backend.StartStatus(ctx, sessionID)
			if err != nil {
				return WaitResponse{}, ApiFailureFromError(ctx, err)
			}
			childReport, err = backend.SubagentReport(ctx, sessionID)
			if err != nil {
				return WaitResponse{}, ApiFailureFromError(ctx, err)
			}
		}
		var inputs *waitInputs
		if !unchanged {
			session, launchFailure, _, err := publishedFacts()
			if err != nil {
				return WaitResponse{}, err
			}
			fresh := &waitInputs{
				session:       session,
				launchFailure: cloneLaunchFailure(launchFailure),
				startStatus:   startStatus,
				childReport:   waitChildReportOf(childReport),
				durableRev:    durableRevision,
			}
			if decided == nil || current != wakePublished || !equalWaitInputs(decided, fresh) {
				inputs = fresh
			}
		}
		if inputs == nil {
			atomic.AddInt64(&skippedWaitPasses, 1)
		} else {
			decided = inputs
			reportDeadline = nil
			var live *client.ManagedSessionView
			if handle != nil {
				view := handle.View()
				live = &view
			}
			relay = nil
			if live != nil {
				health := RelayHealthFrom(live)
				relay = &health
			}
			var durable *TurnState
			if live == nil || live.Snapshot == nil {
				durable, err = backend.TurnState(ctx, sessionID)
				if err != nil {
					return WaitResponse{}, ApiFailureFromError(ctx, err)
				}
			}
			// The backend owns what a child's record and worker view say
			// about its processes, as it does for every other reader.
			var childLiveness core.Liveness
			if childReport != nil {
				childLiveness = backend.SubagentWorkLiveness(ctx, sessionID)
			}
			viewerSession, _, snapshot, err := publishedFacts()
			if err != nil {
				return WaitResponse{}, err
			}
			now := core.EpochMillis()
			observation = buildObservationAt(&snapshot, viewerSession, live, durable, startStatus, now)
			if end := turnImminentEnd(&observation, now); end != nil && (reportDeadline == nil || end.Before(*reportDeadline)) {
				reportDeadline = end
			}
			if childReport != nil {
				observation.WorkLiveness = childLiveness
				observation.ApplySubagentReport(childReport.HasHandback, &childReport.Report, now)
				// A child can briefly lose its actor while a park
				// lifecycle switches its profile.
				observation.Resuming = observation.Resuming ||
					(viewerSession.Operation != nil && viewerSession.Operation.Kind == ViewerOperationKindStop)
				for _, end := range []*time.Time{
					reminderGraceEnd(&observation, &childReport.Report, now),
					holdGiveUpEnd(&observation, now),
				} {
					if end != nil && (reportDeadline == nil || end.Before(*reportDeadline)) {
						reportDeadline = end
					}
				}
			}
			if decision := sessionruntime.ResolveWait(&observation, &request); decision != nil {
				response, err := finishWait(ctx, backend, sessionID, viewerSession, observation, *decision, relay)
				if err != nil {
					return WaitResponse{}, err
				}
				response.RequestedTurnID = request.TurnID
				return response, nil
			}
		}

		var changed *handleChange
		var polled <-chan time.Time
		var pollTimer *time.Timer
		if handle != nil {
			changed = watchHandle(ctx, *handle, handleChanged)
			handleChanged = false
		} else {
			// No live actor: durable state is the only thing that moves,
			// and it is not a channel, so poll it.
			pollTimer = time.NewTimer(stoppedPollInterval)
			polled = pollTimer.C
		}
		var changedDone <-chan error
		if changed != nil {
			changedDone = changed.done
		}
		var reportDue <-chan time.Time
		var reportTimer *time.Timer
		if reportDeadline != nil {
			reportTimer = time.NewTimer(time.Until(*reportDeadline))
			reportDue = reportTimer.C
		}
		answered := false
		var result WaitResponse
		var failure error
		waitStarted := time.Now()
		select {
		// An error means the actor stopped, which the next pass rereads like
		// any other change.
		case <-changedDone: //nolint:errcheck // a stopped actor is a change too
			RecordRequestWait(ctx, time.Since(waitStarted))
			// The change was consumed here: this pass is its wake-up.
			changed.cancel()
			changed = nil
			current = wakeSession
		case <-polled:
			RecordRequestWait(ctx, time.Since(waitStarted))
			current = wakeSession
		case <-reportDue:
			RecordRequestWait(ctx, time.Since(waitStarted))
			current = wakeSession
		// A closed snapshot channel means the control loop that publishes
		// session facts is gone. Ignoring the error would spin this loop,
		// because a closed watch reports "changed" immediately and forever.
		case <-snapshotRx.ChangedReady():
			RecordRequestWait(ctx, time.Since(waitStarted))
			if snapshotRx.Changed(ctx) != nil {
				failure = ApiFailureUnavailablef("the controller stopped publishing session state")
			}
			current = wakePublished
		case <-deadline.C:
			RecordRequestWait(ctx, time.Since(waitStarted))
			snapshot := snapshotRx.Borrow()
			session, err := requireSessionRecord(&snapshot, sessionID)
			if err != nil {
				failure = err
			} else {
				answered = true
				result = timeoutResponse(session, &observation, &request, timeout, relay)
			}
		// A wait is a read. When an upgrade handoff ends it, the answer
		// tells the client to ask the next daemon, which waits on.
		case <-state.shutdown.Done():
			RecordRequestWait(ctx, time.Since(waitStarted))
			failure = apiFailureShutdown(state)
		case <-ctx.Done():
			RecordRequestWait(ctx, time.Since(waitStarted))
			failure = ctx.Err()
		}
		if reportTimer != nil {
			reportTimer.Stop()
		}
		if pollTimer != nil {
			pollTimer.Stop()
		}
		if changed != nil && changed.stop() {
			handleChanged = true
		}
		if failure != nil {
			return WaitResponse{}, failure
		}
		if answered {
			return result, nil
		}
	}
}

// waitChildReportOf is the report a pass read, as the value a wait compares.
func waitChildReportOf(record *SubagentReportRecord) *waitChildReport {
	if record == nil {
		return nil
	}
	return &waitChildReport{handedBack: record.HasHandback, report: record.Report}
}

func cloneLaunchFailure(failure *ViewerLaunchFailure) *ViewerLaunchFailure {
	if failure == nil {
		return nil
	}
	copied := *failure
	return &copied
}

// reminderGraceEnd is when a child's pending report stops waiting on the
// reminder it was sent. Inside the grace period the report is still owed;
// after it, the turn's last message stands, and nothing is republished at that
// moment. nil when there is no deadline.
func reminderGraceEnd(observation *sessionruntime.WaitObservation, report *core.SubagentReport, nowMs int64) *time.Time {
	if observation.ReportPendingFor == nil {
		return nil
	}
	reminder := report.Reminder
	if reminder == nil || reminder.ForCommandID != *observation.ReportPendingFor {
		return nil
	}
	remaining := core.SaturatingSubInt64(core.SaturatingAddInt64(reminder.SentAtMs, core.HandbackReminderGraceMs), nowMs)
	// A grace that has already run out leaves the report pending only while
	// the reminder turn runs, and that turn's end is the actor's own change.
	if remaining <= 0 {
		return nil
	}
	// One millisecond past the end, so the next pass reads it as over.
	end := time.Now().Add(time.Duration(remaining+1) * time.Millisecond)
	return &end
}

// turnImminentEnd is when a live worker's TurnImminent window expires.
// Nothing is republished at that wall-clock instant, so an untargeted wait
// wakes itself once the deadline passes. When the deadline has already passed
// by the time this check runs, it returns an immediate wake time rather than
// nil so the wait re-observes instead of stranding.
func turnImminentEnd(observation *sessionruntime.WaitObservation, nowMs int64) *time.Time {
	if observation.TurnImminentUntilMs == nil {
		return nil
	}
	remaining := core.SaturatingSubInt64(*observation.TurnImminentUntilMs, nowMs)
	end := time.Now().Add(time.Duration(remaining) * time.Millisecond)
	return &end
}

// holdGiveUpEnd is when a held child's wait on its own processes ends.
// Nothing is republished at that moment, so the wait wakes itself, one
// millisecond past it.
func holdGiveUpEnd(observation *sessionruntime.WaitObservation, nowMs int64) *time.Time {
	if observation.HoldGiveUpAtMs == nil {
		return nil
	}
	remaining := core.SaturatingSubInt64(*observation.HoldGiveUpAtMs, nowMs)
	if remaining < 0 {
		return nil
	}
	end := time.Now().Add(time.Duration(remaining+1) * time.Millisecond)
	return &end
}

func timeoutResponse(session *ViewerSession, observation *sessionruntime.WaitObservation, request *sessionruntime.WaitRequest, timeout uint64, relay *RelayHealth) WaitResponse {
	// A caller that times out has to decide what to do next, and the one
	// fact that bears on it is whether the harness is still saying
	// anything. Mjolnir will not end the turn for silence on its own, so
	// it reports the silence here and leaves `mj interrupt-turn` to the
	// caller.
	message := fmt.Sprintf("the turn was still running after %d seconds", timeout)
	if session.ActivityState != nil {
		if note, ok := core.SilenceNote(session.ActivityState, core.EpochMillis()); ok {
			message = fmt.Sprintf("the turn was still running after %d seconds, with %s", timeout, note)
		}
	}
	turnID := request.TurnID
	if turnID == nil && observation.ActiveTurn != nil {
		turnID = cloneOption(observation.ActiveTurn.AcceptedOrdinal)
	}
	return WaitResponse{
		Diagnostic:             nil,
		PendingElicitations:    slices.Clone(session.PendingElicitations),
		Usage:                  nil,
		Outcome:                sessionruntime.WaitOutcomeTimeout,
		StopReason:             nil,
		Message:                &message,
		FinalMessage:           nil,
		ReportSource:           nil,
		TurnID:                 turnID,
		RequestedTurnID:        cloneOption(request.TurnID),
		Next:                   observation.Next(),
		TurnNumber:             nil,
		ElapsedMs:              nil,
		ToolCalls:              nil,
		CapacityRetry:          waitCapacityRetry(observation.CapacityRetry),
		ServerRetry:            waitCapacityRetry(observation.CapacityRetry),
		RetryAssessmentPending: observation.RetryAssessmentPending,
		QuotaRecovery:          cloneOption(observation.QuotaRecovery),
		Relay:                  cloneOption(relay),
		Session:                ApiSessionFromViewer(session),
	}
}

// cloneOption is Rust's `Option<T>::clone` for a plain struct: nil stays nil,
// and the copy shares nothing the struct itself owns.
func cloneOption[T any](value *T) *T {
	if value == nil {
		return nil
	}
	copied := *value
	return &copied
}

// waitCapacityRetry is `retry.as_ref().map(WaitCapacityRetry::from)`.
func waitCapacityRetry(retry *core.CapacityRetry) *WaitCapacityRetry {
	if retry == nil {
		return nil
	}
	converted := WaitCapacityRetryFrom(retry)
	return &converted
}

func buildObservation(
	snapshot *ViewerSnapshot,
	session *ViewerSession,
	live *client.ManagedSessionView,
	durable *TurnState,
	startStatus sessionruntime.StartStatus,
) sessionruntime.WaitObservation {
	return buildObservationAt(snapshot, session, live, durable, startStatus, core.EpochMillis())
}

func buildObservationAt(
	snapshot *ViewerSnapshot,
	session *ViewerSession,
	live *client.ManagedSessionView,
	durable *TurnState,
	startStatus sessionruntime.StartStatus,
	nowMs int64,
) sessionruntime.WaitObservation {
	var launchFailure *ViewerLaunchFailure
	if session.Lifecycle != sessionruntime.ViewerLifecycleCategoryLive {
		launchFailure = launchFailureFor(snapshot, session.ID)
	}
	activity := core.ActivityState{Kind: core.ActivityStateUnrecognized}
	if session.ActivityState != nil {
		activity = *session.ActivityState
	}
	lifecycle := session.Lifecycle
	observation := sessionruntime.DefaultWaitObservation()
	observation.Activity = activity
	observation.PendingElicitations = slices.Clone(session.PendingElicitations)
	observation.Lifecycle = &lifecycle
	observation.Resuming = session.Operation != nil &&
		(session.Operation.Kind == ViewerOperationKindCreate || session.Operation.Kind == ViewerOperationKindResume)
	// The projection forces a close-requested session to `Closing` from
	// the moment the controller takes the request, so this covers the gap
	// before the lifecycle operation itself is registered.
	observation.Closing = session.Lifecycle == sessionruntime.ViewerLifecycleCategorySuspending
	// A live session publishes no raw error text, so a reason on one can
	// only be the sentence a failed close recorded.
	if session.LaunchError != nil && session.LaunchErrorKind.Public() && session.Operation == nil {
		reason := *session.LaunchError
		observation.CloseFailure = &reason
	}
	observation.CannotTakePrompt = !session.Capabilities.Prompt
	observation.LaunchFailed = launchFailure != nil
	// The durable row describes this attempt. A workspace notice may
	// still describe an earlier launch of the same session.
	switch {
	case session.LaunchError != nil:
		reason := *session.LaunchError
		observation.LaunchError = &reason
	case launchFailure != nil && launchFailure.Error != nil:
		reason := *launchFailure.Error
		observation.LaunchError = &reason
	}
	observation.CapacityRetry = cloneOption(session.CapacityRetry)
	observation.QuotaRecovery = cloneOption(session.QuotaRecovery)
	observation.StartStatus = startStatus
	if live != nil && live.Connected && live.Snapshot != nil {
		operational := live.Snapshot.Operational.Get()
		work := sessionruntime.ApiBackgroundWorkFrom(operational)
		observation.BackgroundWork = &work
		if operational.Assessment != nil {
			assessment := core.SummaryFrom(operational.Assessment)
			observation.Assessment = &assessment
		}
	}
	if live != nil && live.Snapshot != nil {
		worker := live.Snapshot
		// Use activity and turn facts from the same actor snapshot. The viewer
		// can lag a Jev verdict; a disconnected actor cannot confirm idle.
		if live.Connected {
			operational := worker.Operational.Get()
			observation.Activity = operational.WithoutParkQuestion().ActivityState()
			dash := operational.DashboardIdle(core.HarnessKind(session.HarnessKind), nowMs)
			state := dash.State
			observation.DashboardIdle = &state
			observation.TurnImminentUntilMs = dash.TurnImminentUntilMs
		} else {
			observation.Activity = core.WhileDisconnected(worker.Materialized.Execution, worker.Materialized.GetLastActivityAtMs())
			dash := core.DashboardIdleUnknown
			observation.DashboardIdle = &dash
		}
		// The daemon's quota check is published as the session's
		// activity on top of the worker's, and that is the state the
		// dashboard shows. The actor's own view never carries it.
		if observation.Activity.IsIdle() && session.ActivityState != nil && session.ActivityState.Kind == core.ActivityStateCheckingQuota {
			observation.Activity = core.ActivityState{Kind: core.ActivityStateCheckingQuota}
			dash := core.DashboardIdleBusy
			observation.DashboardIdle = &dash
		}
		observation.PendingElicitations = slices.Clone(worker.Materialized.PendingElicitations)
		observation.ObserveWorkerTurn(worker)
	} else if durable != nil {
		stale := false
		switch observation.Activity.Kind {
		case core.ActivityStateTurn:
			stale = true
		case core.ActivityStateUnknown:
			stale = observation.Activity.LastKnown != nil && observation.Activity.LastKnown.Kind == core.ActivityStateTurn
		default:
		}
		if _, idle := durable.Execution.(core.MaterializedExecutionStateIdle); idle && stale {
			observation.Activity = core.WhileDisconnected(durable.Execution, nil)
		}
		observation.ObserveTurn(
			durable.Execution,
			cloneOption(durable.ActiveTurn),
			cloneOption(durable.LastTurnOutcome),
			cloneOption(durable.LastCommandResult),
			slices.Clone(durable.QueuedCommandIDs),
		)
	}
	return observation
}

// apiTurnOutcome: older v1 clients reject unknown fields inside this shared
// turn type. Usage travels in the new top-level wait field and the dedicated
// usage endpoint.
func apiTurnOutcome(turn core.MaterializedTurnOutcome) core.MaterializedTurnOutcome {
	turn.AnsweredThrough = nil
	turn.Usage = nil
	turn.Diagnostic = nil
	return turn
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
	session := ApiSessionFromViewer(viewerSession)
	session.Assessment = cloneOption(observation.Assessment)
	activity := observation.Activity
	session.ActivityState = &activity
	ownIdle := observation.Activity.IsIdle()
	if observation.DashboardIdle != nil {
		ownIdle = *observation.DashboardIdle == core.DashboardIdleIdle
	}
	session.IsIdle = ownIdle &&
		session.Lifecycle == sessionruntime.ViewerLifecycleCategoryLive &&
		!observation.Resuming &&
		!observation.Closing
	staleOwnWork := !viewerSession.Verdict.OwnIdle && session.IsIdle
	session.SubtreeIdle = session.IsIdle && viewerSession.Verdict.SubtreeIdle
	if staleOwnWork {
		session.SubtreeIdle = session.IsIdle &&
			!viewerSession.Verdict.DescendantsIdleBlocked &&
			viewerSession.Verdict.WorkingDescendants == 0 &&
			!viewerSession.Verdict.ReviewWorking
	}
	session.BackgroundWork = cloneOption(observation.BackgroundWork)
	session.LastTurnOutcome = cloneOption(observation.LastTurnOutcome)
	session.LastTurnDiagnostic = nil
	if session.LastTurnOutcome != nil {
		session.LastTurnDiagnostic = cloneOption(session.LastTurnOutcome.Diagnostic)
		outcome := apiTurnOutcome(*session.LastTurnOutcome)
		session.LastTurnOutcome = &outcome
	}
	// The published view is a step behind the live actor the decision was
	// read from, so a wait that ended with the turn could report the session
	// as still running (F-12). The live execution state is the newer fact.
	if _, idle := observation.Execution.(core.MaterializedExecutionStateIdle); idle && session.ChatPhase == ViewerChatPhaseRunning {
		session.ChatPhase = ViewerChatPhaseIdle
	}
	var summary *core.TurnSummary
	if decision.Turn != nil {
		turnSummary, err := backend.TurnSummary(ctx, sessionID, *decision.Turn)
		if err != nil {
			return WaitResponse{}, ApiFailureFromError(ctx, err)
		}
		summary = &turnSummary
	}
	// The outcome of the turn this decision is about, when the observation
	// holds it.
	var decidedTurn *core.MaterializedTurnOutcome
	if turn := observation.LastTurnOutcome; turn != nil && turn.TurnStartPosition != nil &&
		decision.Turn != nil && *turn.TurnStartPosition == decision.Turn.StartPosition {
		decidedTurn = turn
	}
	// A child's report is what it handed back for the turn this answer is
	// about; without one it is that turn's last message, as for any session.
	var handback *string
	if observation.Handback != nil && decidedTurn != nil && decidedTurn.CommandID == observation.Handback.TurnID {
		report := observation.Handback.Report
		handback = &report
	}
	var reportSource *string
	if observation.Subagent && decision.Turn != nil {
		source := "last_message"
		if handback != nil {
			source = "handback"
		}
		reportSource = &source
	}
	response := WaitResponse{
		PendingElicitations:    nil,
		Outcome:                decision.Outcome,
		StopReason:             decision.StopReason,
		Message:                decision.Message,
		FinalMessage:           handback,
		ReportSource:           reportSource,
		TurnID:                 decision.TurnID,
		RequestedTurnID:        nil,
		Next:                   observation.Next(),
		QuotaRecovery:          cloneOption(observation.QuotaRecovery),
		CapacityRetry:          waitCapacityRetry(observation.CapacityRetry),
		ServerRetry:            waitCapacityRetry(observation.CapacityRetry),
		RetryAssessmentPending: observation.RetryAssessmentPending,
		Relay:                  cloneOption(relay),
		Session:                session,
	}
	if decidedTurn != nil {
		response.Diagnostic = cloneOption(decidedTurn.Diagnostic)
		response.Usage = cloneOption(decidedTurn.Usage)
	}
	if decision.Outcome == sessionruntime.WaitOutcomeInputRequired {
		response.PendingElicitations = slices.Clone(observation.PendingElicitations)
		if response.PendingElicitations == nil {
			response.PendingElicitations = []core.ElicitationRequest{}
		}
	}
	if summary != nil {
		if response.FinalMessage == nil {
			response.FinalMessage = cloneOption(summary.FinalMessage)
		}
		turnNumber := summary.TurnNumber
		response.TurnNumber = &turnNumber
		elapsed := summary.LastChangedAtMs - summary.TurnStartedAtMs
		response.ElapsedMs = &elapsed
		toolCalls := summary.ToolCalls
		response.ToolCalls = &toolCalls
	}
	return response, nil
}
