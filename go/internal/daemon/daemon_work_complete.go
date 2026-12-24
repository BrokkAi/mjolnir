package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

func stampWorkComplete(full *wiretypes.RuntimeProjection, notices map[string]core.WorkCompleteNotice) {
	for id, verdict := range full.Verdicts.All() {
		var notice *core.WorkCompleteNotice
		record := full.Records.GetShared(id)
		attention := full.Metadata.SessionAttention.GetShared(id)
		if candidate, ok := notices[id]; ok && record != nil && record.State.CanShowWorkComplete() && !record.Archived && !record.NotificationsIgnored && !full.Subagents.ContainsKey(id) && verdict.SubtreeIdle && (attention == nil || (*attention != core.SessionAttentionNeedsInput && *attention != core.SessionAttentionFailed && *attention != core.SessionAttentionUnreachable)) {
			candidate.CanIgnore = true
			notice = &candidate
		}
		if !reflect.DeepEqual(verdict.WorkComplete, notice) {
			updated := *verdict
			updated.WorkComplete = notice
			full.Verdicts.Insert(id, updated)
		}
	}
}

// decisionLogHandle is owned by the daemon and shared by its diagnostic producers.
func (r *RuntimeState) decisionLogHandle() (*core.DecisionLog, error) {
	r.decisionLogMu.Lock()
	defer r.decisionLogMu.Unlock()
	if r.decisionLog == nil {
		log, err := core.DecisionLogOpen(core.ControllerLogDir())
		if err != nil {
			return nil, err
		}
		r.decisionLog = &log
	}
	return r.decisionLog, nil
}

func (r *RuntimeState) closeDecisionLog() {
	r.decisionLogMu.Lock()
	defer r.decisionLogMu.Unlock()
	if r.decisionLog != nil {
		r.decisionLog.Close()
		r.decisionLog = nil
	}
}

func (r *RuntimeState) recordWorkCompleteDiagnostic(id, sessionID, kind, status, action string, fields map[string]any) {
	log, err := r.decisionLogHandle()
	if err != nil {
		slog.Warn("Jev diagnostic log unavailable", "error", err)
		return
	}
	encoded, err := json.Marshal(fields)
	if err != nil {
		slog.Warn("Jev diagnostic encoding failed", "error", err)
		return
	}
	answer := "Session resumed work after idle."
	if kind == "question-dismissed" {
		answer = "Dismissed needs_input without answering."
	}
	log.Record(core.JevDecision{ID: id, SessionID: sessionID, Kind: kind, Status: status, Answer: answer, Action: action, Checked: kind, Scope: "daemon", Technical: encoded})
	if kind == "question-dismissed" {
		attrs := []any{"session_id", sessionID, "command_id", fields["command_id"], "dismissal_kind", fields["dismissal_kind"], "mixed_stack", fields["mixed_stack"], "completed_ordinal", fields["completed_ordinal"], "completed_at_ms", fields["completed_at_ms"], "question_message", fields["question_message"], "source", fields["source"]}
		if _, ok := fields["turn_id"]; ok {
			attrs = append(attrs, "turn_id", fields["turn_id"], "assessment_revision", fields["assessment_revision"], "assessment_action", fields["assessment_action"], "assessment_reason", fields["assessment_reason"])
		}
		if glide, ok := fields["glide"]; ok {
			attrs = append(attrs, "glide", glide)
		}
		slog.Info("question dismissed", attrs...)
	} else {
		slog.Info("false idle observed", "session_id", sessionID, "episode_id", fields["episode_id"], "previous_state", fields["previous_state"], "idle_since_ms", fields["idle_since_ms"], "resumed_at_ms", fields["resumed_at_ms"], "idle_duration_ms", fields["idle_duration_ms"], "blockers", fields["blockers"], "working_descendants", fields["working_descendants"], "review_working", fields["review_working"], "harness", fields["harness"], "assessment_action", fields["assessment_action"], "assessment_status", fields["assessment_status"], "resumed_session_ids", fields["resumed_session_ids"], "cause", fields["cause"])
	}
}

func sessionCompletedOrdinal(p *wiretypes.RuntimeProjection, sessionID string) uint64 {
	if tail := p.Transcripts.GetShared(sessionID); tail != nil && tail.Header.LastTurnOutcome != nil {
		return tail.Header.LastTurnOutcome.CompletedOrdinal
	}
	if view := p.Sessions.GetShared(sessionID); view != nil && view.Operational != nil {
		if live := view.Operational.Get(); live != nil && live.Assessment != nil {
			return live.Assessment.CompletedOrdinal
		}
	}
	return 0
}

func commandExplainsResumption(commandID string) bool {
	if core.CarriesMailboxWake(commandID) {
		return true
	}
	producer, ok := core.GeneratedPromptOf(core.CarriedCommand(commandID))
	if !ok {
		return true
	}
	switch producer {
	case core.GeneratedPromptSubagentSpawn,
		core.GeneratedPromptSubagentInput,
		core.GeneratedPromptSessionMessageTurn,
		core.GeneratedPromptReviewForward,
		core.GeneratedPromptParkQuestion:
		return true
	default:
		return false
	}
}

func resumptionExplainedBySession(p *wiretypes.RuntimeProjection, sessionID string, baselineOrdinal uint64, allowSuperseded bool) bool {
	view := p.Sessions.GetShared(sessionID)
	if view == nil || view.Operational == nil {
		return false
	}
	live := view.Operational.Get()
	if live == nil {
		return false
	}
	if live.PersonInputThrough > baselineOrdinal {
		return true
	}
	if allowSuperseded && live.Assessment != nil && live.Assessment.CompletedOrdinal >= baselineOrdinal && live.Assessment.Reason == "user_or_lifecycle_action" {
		return true
	}
	if live.ActivePrompt != nil && commandExplainsResumption(live.ActivePrompt.CommandID) {
		return true
	}
	for _, queued := range live.QueuedPrompts {
		if commandExplainsResumption(queued.CommandID) {
			return true
		}
	}
	return false
}

func subtreeBusyMembers(p *wiretypes.RuntimeProjection, kids children, rootID string, rootDash *wiretypes.DashboardIdleSnapshot) []string {
	var busy []string
	rootVerdict := p.Verdicts.GetShared(rootID)
	if (rootDash != nil && (rootDash.OwnAgentBusy || rootDash.Held)) || (rootVerdict != nil && rootVerdict.ReviewWorking) {
		busy = append(busy, rootID)
	}
	seen := map[string]struct{}{rootID: {}}
	pending := make([]string, 0, len(kids[rootID]))
	for _, member := range kids[rootID] {
		pending = append(pending, member.V0)
	}
	for len(pending) > 0 {
		descendant := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		if _, visited := seen[descendant]; visited {
			continue
		}
		seen[descendant] = struct{}{}
		record := p.Records.GetShared(descendant)
		if record == nil || record.State.IsActive() {
			descDash := p.DashboardIdle.GetShared(descendant)
			descVerdict := p.Verdicts.GetShared(descendant)
			if (descDash != nil && (descDash.OwnAgentBusy || descDash.Held)) || (descVerdict != nil && descVerdict.ReviewWorking) {
				busy = append(busy, descendant)
			} else if native := p.NativeAgents.GetShared(descendant); native != nil && native.Agent.State == core.NativeAgentStateRunning {
				busy = append(busy, descendant)
			}
		}
		for _, next := range kids[descendant] {
			pending = append(pending, next.V0)
		}
	}
	if len(busy) == 0 {
		busy = append(busy, rootID)
	}
	slices.Sort(busy)
	return busy
}

var workCompleteEpisodeSequence atomic.Uint64

type falseIdleDiagnostic struct {
	sessionID string
	fields    map[string]any
}

func liveReplyForCompletion(live *core.RelayOperationalState, baseline, completedOrdinal uint64) (string, bool) {
	if live == nil || !live.LastReplyItemKnown {
		return "", false
	}
	if live.TurnCompletion != nil && live.TurnCompletion.CompletedOrdinal > completedOrdinal {
		return "", false
	}
	if live.Assessment != nil && live.Assessment.CompletedOrdinal > completedOrdinal {
		return "", false
	}
	if live.LastHarnessTurnStartedOrdinal != nil && *live.LastHarnessTurnStartedOrdinal > completedOrdinal {
		return "", false
	}
	if live.LatestOrdinal > 0 && live.LatestOrdinal < completedOrdinal {
		return "", false
	}
	if live.LastReplyItemID == "" {
		if live.LastReplyItemOrdinal > completedOrdinal {
			return "", false
		}
		return "", true
	}
	if live.LastReplyItemOrdinal == 0 || live.LastReplyItemOrdinal <= baseline || live.LastReplyItemOrdinal > completedOrdinal {
		return "", false
	}
	return live.LastReplyItemID, true
}

// nothingSince is whether no turn is open, and none began or ended after
// decided, the ordinal a session's stored row covers. lastEnd is where its last
// stored turn ended. A turn can come and go between two passes, so an idle
// session does not prove it. A turn that the harness began on its own moves no
// end, so it counts as news even when the row was decided after it.
func nothingSince(live *core.RelayOperationalState, lastEnd, decided uint64) bool {
	return live != nil && live.ActivePrompt == nil && live.HarnessTurn == nil && lastEnd <= decided &&
		(live.TurnCompletion == nil || live.TurnCompletion.CompletedOrdinal <= decided) &&
		(live.LastHarnessTurnStartedOrdinal == nil || *live.LastHarnessTurnStartedOrdinal <= decided)
}

func workCompleteTransitions(p *wiretypes.RuntimeProjection, rows map[string]store.WorkCompleteRow, now int64, facts map[string]store.WorkCompleteSessionFact, fallbackReplies map[string]string) ([]store.WorkCompleteMutation, []falseIdleDiagnostic) {
	// The trigger advances failure_generation when state or last_error changes;
	// decisions_epoch also fences same-state archives and real discards.
	matches := func(record *core.SessionRecord, fact store.WorkCompleteSessionFact, known bool) bool {
		return facts == nil || (known && record != nil && record.FailureGeneration == fact.FailureGeneration && record.DecisionsEpoch == fact.DecisionsEpoch && record.State == fact.State && record.Archived == fact.Archived)
	}
	var mutations []store.WorkCompleteMutation
	var diagnostics []falseIdleDiagnostic
	var kids children
	for id := range rows {
		record := p.Records.GetShared(id)
		// Ignore rows absent from an older projection snapshot so a freshly
		// registered session's seeded baseline is never deleted; real session
		// deletes cascade via the foreign key on session_work_complete.
		fact, known := facts[id]
		if (known && fact.Archived) || (facts == nil && record != nil && record.Archived) || (record != nil && matches(record, fact, known) && p.Subagents.ContainsKey(id)) {
			mutations = append(mutations, store.WorkCompleteMutation{Delete: true, SessionID: id})
		}
	}
	for id, record := range p.Records.All() {
		fact, known := facts[id]
		if !matches(record, fact, known) {
			continue
		}
		if !known {
			fact = store.WorkCompleteSessionFact{State: record.State, Archived: record.Archived}
		}
		if fact.Archived || p.Subagents.ContainsKey(id) {
			continue
		}
		row, exists := rows[id]
		effectiveBaseline := max(row.CompletedOrdinal, record.DecisionsDiscardedThroughOrdinal)
		view := p.Sessions.GetShared(id)
		var live *core.RelayOperationalState
		if view != nil && view.Operational != nil {
			live = view.Operational.Get()
		}
		ordinal, completedAt := uint64(0), now
		var outcome *core.MaterializedTurnOutcome
		if tail := p.Transcripts.GetShared(id); tail != nil {
			outcome = tail.Header.LastTurnOutcome
		}
		if outcome != nil {
			ordinal, completedAt = outcome.CompletedOrdinal, outcome.CompletedAtMs
		} else if live != nil && live.Assessment != nil {
			ordinal, completedAt = live.Assessment.CompletedOrdinal, live.Assessment.CompletedAtMs
		}
		// endedAt is when the work ended, for a change that is not new work; zero
		// is now.
		baseline := func(endedAt int64) {
			if exists && row.State == store.WorkCompleteStateDismissed && row.EpisodeID == "" && row.ReplyID == "" && row.CompletedOrdinal >= max(ordinal, effectiveBaseline) {
				return
			}
			row.SessionID, row.State, row.EpisodeID = id, store.WorkCompleteStateDismissed, ""
			row.ReplyID = ""
			if ordinal > row.CompletedOrdinal {
				row.CompletedOrdinal, row.CompletedAtMs = ordinal, completedAt
			}
			row.CompletedOrdinal = max(row.CompletedOrdinal, effectiveBaseline)
			row.IdleSinceMs, row.ArmedAtMs, row.UpdatedAtMs = endedAt, 0, now
			mutations = append(mutations, store.WorkCompleteMutation{Row: row})
		}
		if !fact.State.IsActive() {
			// A move temporarily stops the source. Preserve an already open
			// episode, but never carry an armed episode across that transition.
			if fact.State == core.SessionStateStopped && exists && row.State == store.WorkCompleteStateOpen {
				continue
			}
			if (exists && (row.State != store.WorkCompleteStateDismissed || row.EpisodeID != "" || max(ordinal, effectiveBaseline) > row.CompletedOrdinal)) || (!exists && max(ordinal, effectiveBaseline) > 0) {
				baseline(0)
			}
			continue
		}
		if fact.State != core.SessionStateRunning {
			continue
		}
		dash := p.DashboardIdle.GetShared(id)
		if dash == nil || dash.SubtreeState == core.DashboardIdleUnknown {
			continue
		}
		switch dash.SubtreeState {
		case core.DashboardIdleUnknown:
			continue
		case core.DashboardIdleBusy:
			if !dash.SubtreeAgentBusy {
				continue
			}
			if exists && row.State == store.WorkCompleteStateArmed {
				continue
			}
			if exists && (row.State == store.WorkCompleteStateOpen || (row.State == store.WorkCompleteStateDismissed && row.EpisodeID != "")) {
				if kids == nil {
					kids = verdictsChildren(p)
				}
				busy := subtreeBusyMembers(p, kids, id, dash)
				var unexplained []string
				for _, memberID := range busy {
					baselineOrdinal := row.CompletedOrdinal
					if memberID != id {
						baselineOrdinal = sessionCompletedOrdinal(p, memberID)
					}
					if !resumptionExplainedBySession(p, memberID, baselineOrdinal, memberID == id) {
						unexplained = append(unexplained, memberID)
					}
				}
				if len(unexplained) > 0 {
					fields := map[string]any{"session_id": id, "episode_id": row.EpisodeID, "previous_state": row.State, "idle_since_ms": row.IdleSinceMs, "resumed_at_ms": now, "idle_duration_ms": now - row.IdleSinceMs, "blockers": dash.Blockers, "harness": record.HarnessKind, "assessment_action": nil, "assessment_status": nil, "working_descendants": 0, "review_working": false, "resumed_session_ids": unexplained, "cause": "unnoticed_activity"}
					if verdict := p.Verdicts.GetShared(id); verdict != nil {
						fields["working_descendants"] = verdict.WorkingDescendants
						fields["review_working"] = verdict.ReviewWorking
					}
					if live != nil && live.Assessment != nil {
						fields["assessment_action"] = live.Assessment.Action
						fields["assessment_status"] = live.Assessment.Status
					}
					diagnostics = append(diagnostics, falseIdleDiagnostic{id, fields})
				}
			}
			// Preserve the pre-episode baseline ordinal while arming so a new
			// interrupted/rejected parent turn first observed while a descendant
			// is still finishing stays disqualified when the subtree settles.
			armOrdinal, armCompletedAt := ordinal, completedAt
			if exists {
				armOrdinal, armCompletedAt = effectiveBaseline, row.CompletedAtMs
			}
			armOrdinal = max(armOrdinal, effectiveBaseline)
			prevReplyID := row.ReplyID
			row = store.WorkCompleteRow{ReplyID: prevReplyID, SessionID: id, State: store.WorkCompleteStateArmed, CompletedOrdinal: armOrdinal, CompletedAtMs: armCompletedAt, ArmedAtMs: now, UpdatedAtMs: now}
			mutations = append(mutations, store.WorkCompleteMutation{Row: row})
		case core.DashboardIdleIdle:
			if !exists {
				baseline(0)
				continue
			}
			attention := p.Metadata.SessionAttention.GetShared(id)
			disqualified := record.NotificationsIgnored || (attention != nil && (*attention == core.SessionAttentionNeedsInput || *attention == core.SessionAttentionFailed || *attention == core.SessionAttentionUnreachable))
			newCompletion := ordinal > effectiveBaseline
			if newCompletion && outcome != nil && outcome.Result().Kind != core.TurnResultKindCompleted {
				disqualified = true
			}
			if newCompletion && live != nil && live.Assessment != nil && live.Assessment.CompletedOrdinal == ordinal && live.Assessment.Reason == "explicit_handoff_or_cancellation" {
				disqualified = true
			}
			if disqualified {
				// Muting a finished session or a question found in its answer
				// is not work: how long the session has been idle goes on.
				endedAt := int64(0)
				if row.State != store.WorkCompleteStateArmed && nothingSince(live, ordinal, row.CompletedOrdinal) {
					endedAt = row.WorkEndedAtMs()
				}
				baseline(endedAt)
				continue
			}
			if row.State == store.WorkCompleteStateArmed || newCompletion {
				prevReplyID := row.ReplyID
				row.ReplyID = ""
				if newCompletion {
					if reply, ok := liveReplyForCompletion(live, effectiveBaseline, ordinal); ok {
						row.ReplyID = reply
					} else {
						row.ReplyID = fallbackReplies[id]
					}
					if row.ReplyID == prevReplyID {
						row.ReplyID = ""
					}
				}
				row.SessionID = id
				episode := fmt.Sprintf("%d:%d:%d:%d", ordinal, completedAt, time.Now().UnixNano(), workCompleteEpisodeSequence.Add(1))
				row.State, row.EpisodeID, row.CompletedOrdinal, row.CompletedAtMs, row.IdleSinceMs, row.UpdatedAtMs = store.WorkCompleteStateOpen, episode, max(ordinal, effectiveBaseline), completedAt, now, now
				mutations = append(mutations, store.WorkCompleteMutation{Row: row})
			}
		}
	}
	return mutations, diagnostics
}

func workCompleteFallbackCandidates(projection *wiretypes.RuntimeProjection) map[string]uint64 {
	var fallbackCandidates map[string]uint64
	for id, record := range projection.Records.All() {
		if record.Archived || record.NotificationsIgnored || record.State != core.SessionStateRunning || projection.Subagents.ContainsKey(id) {
			continue
		}
		dash := projection.DashboardIdle.GetShared(id)
		if dash == nil || dash.SubtreeState != core.DashboardIdleIdle {
			continue
		}
		ordinal := sessionCompletedOrdinal(projection, id)
		if ordinal <= record.DecisionsDiscardedThroughOrdinal {
			continue
		}
		var live *core.RelayOperationalState
		if view := projection.Sessions.GetShared(id); view != nil && view.Operational != nil {
			live = view.Operational.Get()
		}
		if _, ok := liveReplyForCompletion(live, record.DecisionsDiscardedThroughOrdinal, ordinal); ok {
			continue
		}
		if fallbackCandidates == nil {
			fallbackCandidates = map[string]uint64{}
		}
		fallbackCandidates[id] = ordinal
	}
	return fallbackCandidates
}

func runWorkCompleteTracker(ctx context.Context, state *RuntimeState, cancellation context.Context) error {
	return runNotificationTracker(ctx, state, cancellation, func() (notificationObservation, error) {
		admission, err := core.UpgradeActivityUnlessDraining("work-complete reconciliation")
		if err != nil {
			return notificationObservationDeferred{}, nil
		}
		// An admitted write finishes before releasing its upgrade activity.
		transient, err := state.reconcileWorkComplete()
		admission.Release()
		if err != nil {
			return nil, err
		}
		if transient != nil {
			slog.Warn("work-complete reconciliation failed; retrying", "error", transient)
			return notificationObservationFailed{}, nil
		}
		return notificationObservationObserved{}, nil
	})
}

// reconcileWorkComplete stores what the current projection says about completed
// work. The lock covers the projection as well as the write: a pass that waits
// with an older projection would otherwise undo a newer one, and a parked
// session has no later pass that corrects it. A transient failure can be
// retried; err means the daemon cannot go on.
func (r *RuntimeState) reconcileWorkComplete() (transient error, err error) {
	r.workComplete.Lock()
	defer r.workComplete.Unlock()
	projection, err := r.runtimePublication()
	if err != nil {
		return nil, err
	}
	type result struct {
		changed     bool
		diagnostics []falseIdleDiagnostic
		err         error
	}
	// Resolve transcript fallbacks before acquiring the database write lock.
	fallbackCandidates := workCompleteFallbackCandidates(&projection)
	var fallbackReplies map[string]string
	if len(fallbackCandidates) > 0 {
		var readErr error
		fallbackReplies, readErr = store.Blocking(context.Background(), func() (map[string]string, error) {
			return store.LastMaterializedTextAgentReplyIDs(fallbackCandidates)
		})
		if readErr != nil {
			return fmt.Errorf("read the last replies: %w", readErr), nil
		}
	}
	out, blockingErr := store.Blocking(context.Background(), func() (result, error) {
		var diagnostics []falseIdleDiagnostic
		changed, err := store.ReconcileWorkComplete(func(rows map[string]store.WorkCompleteRow, facts map[string]store.WorkCompleteSessionFact) ([]store.WorkCompleteMutation, error) {
			m, d := workCompleteTransitions(&projection, rows, core.EpochMillis(), facts, fallbackReplies)
			diagnostics = d
			return m, nil
		})
		return result{changed, diagnostics, err}, nil
	})
	if blockingErr != nil {
		return nil, blockingErr
	}
	if out.err != nil {
		return out.err, nil
	}
	for _, d := range out.diagnostics {
		r.recordWorkCompleteDiagnostic("", d.sessionID, "false-idle", "observed", "resumed", d.fields)
	}
	if out.changed {
		r.publishRevision()
	}
	return nil, nil
}
