// Port of mj-transcript/src/projection/live.rs.

package transcript

import (
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// MaterializedSessionFromLiveBaseline builds the live recovery cut without
// claiming to recover any earlier history.
func MaterializedSessionFromLiveBaseline(baseline *core.LiveSessionBaseline) (core.MaterializedSession, error) {
	state := &baseline.State
	if state.LatestOrdinal == 0 {
		return core.MaterializedSession{}, errors.New("worker has not recorded its startup event; wait for worker startup to complete, then adopt")
	}
	projection := core.MaterializedSessionEmpty(state.SessionID)
	now, err := applyLiveBaselineOperationalState(&projection, baseline)
	if err != nil {
		return core.MaterializedSession{}, err
	}
	beforeLatest := max(state.LatestOrdinal-1, 1)
	for i := range baseline.DeliveredInitialPrompts {
		initial := &baseline.DeliveredInitialPrompts[i]
		content, err := QueuedCommandContent(initial.CommandID, initial.Command)
		if err != nil {
			return core.MaterializedSession{}, err
		}
		projection.Transcript = append(projection.Transcript, &core.TranscriptItem{
			StableID:        "user:" + initial.CommandID,
			Position:        beforeLatest,
			CreatedAtMs:     initial.CreatedAtMs,
			LastChangedAtMs: initial.CreatedAtMs,
			Body:            core.TranscriptBodyUser{Content: content},
		})
	}
	for i := range state.ActiveUserShells {
		shell := &state.ActiveUserShells[i]
		if shell.StartedAtMs != nil {
			continue
		}
		projection.Transcript = append(projection.Transcript, &core.TranscriptItem{
			StableID:        userShellItemID(shell.CommandID),
			Position:        beforeLatest,
			CreatedAtMs:     shell.CreatedAtMs,
			LastChangedAtMs: shell.CreatedAtMs,
			Body:            core.TranscriptBodySystem{Text: userShellText(shell.Command, "queued", "", "", false, false)},
		})
	}
	projection.Transcript = append(projection.Transcript, &core.TranscriptItem{
		StableID:        core.AdoptionHistoryUnavailableItemID,
		Position:        state.LatestOrdinal,
		CreatedAtMs:     now,
		LastChangedAtMs: now,
		Body: core.TranscriptBodySystem{Text: fmt.Sprintf(
			"History before recovery unavailable. Earlier transcript, including events through %d, was not recovered; the agent's own conversation is intact.",
			state.LatestOrdinal)},
	})
	appendUnavailableQuestionsNotice(&projection, baseline, "system:adoption-questions-unavailable", now)
	if err := projection.Validate(); err != nil {
		return core.MaterializedSession{}, err
	}
	return projection, nil
}

// appendUnavailableQuestionsNotice tells the user, after a live cut, that a
// pending question the worker could not hand over is gone and how to get it
// back. Both live cuts replace pending questions with the baseline's, so
// both must say so when the baseline reports one it could not include.
func appendUnavailableQuestionsNotice(projection *core.MaterializedSession, baseline *core.LiveSessionBaseline, stableID string, now int64) {
	if baseline.UnavailableQuestions == 0 {
		return
	}
	projection.Transcript = append(projection.Transcript, &core.TranscriptItem{
		StableID:        stableID,
		Position:        baseline.State.LatestOrdinal,
		CreatedAtMs:     now,
		LastChangedAtMs: now,
		Body: core.TranscriptBodySystem{
			Text: "An earlier pending question could not be recovered because its saved history was discarded. Ask the agent to repeat it.",
		},
	})
}

// AdvanceMaterializedSessionPastUnreadableHistory builds the projection
// after stepping past journal damage the worker flagged unreadable. The
// existing transcript stays; everything operational (execution, which a
// quiescent cut leaves idle, configuration, goal, pending questions and
// queued prompts) comes from the baseline, exactly as
// MaterializedSessionFromLiveBaseline takes it. A turn the old projection
// still shows active is closed at the new frontier with an interrupted
// outcome whose message says the outcome is unknown: its completion event
// is among the skipped, so no outcome was ever projected.
// One system item at the frontier names the skipped range, so the gap
// stays visible instead of reading as a silent jump.
func AdvanceMaterializedSessionPastUnreadableHistory(existing *core.MaterializedSession, baseline *core.LiveSessionBaseline, skippedFrom, skippedThrough uint64) (core.MaterializedSession, error) {
	if existing == nil || baseline == nil {
		return core.MaterializedSession{}, errors.New("unreadable-history cut needs an existing projection and a live baseline")
	}
	state := &baseline.State
	if state.LatestOrdinal == 0 {
		return core.MaterializedSession{}, errors.New("worker has not recorded its startup event; wait for worker startup to complete, then adopt")
	}
	if existing.SessionID != state.SessionID {
		return core.MaterializedSession{}, fmt.Errorf("live baseline for %s cannot advance projection of %s past unreadable history", state.SessionID, existing.SessionID)
	}
	if skippedFrom == 0 || skippedFrom > skippedThrough || skippedThrough != state.LatestOrdinal {
		return core.MaterializedSession{}, fmt.Errorf("skipped range %d-%d does not end at the baseline frontier %d", skippedFrom, skippedThrough, state.LatestOrdinal)
	}
	if state.LatestOrdinal <= existing.AppliedEventOrdinal {
		return core.MaterializedSession{}, fmt.Errorf("baseline frontier %d does not advance projection at %d past unreadable history", state.LatestOrdinal, existing.AppliedEventOrdinal)
	}
	// Clone the collections the cut replaces or appends to; transcript
	// items keep sharing, as a projection clone does.
	projection := *existing
	projection.Transcript = slices.Clone(existing.Transcript)
	active := existing.ActiveTurn
	now, err := applyLiveBaselineOperationalState(&projection, baseline)
	if err != nil {
		return core.MaterializedSession{}, err
	}
	if active != nil {
		// Settle what the skipped completion would have settled, with the
		// fold's own settlement: foreground tools in the turn fail and
		// open streams close, so nothing stays marked in progress waiting
		// for an event that will never arrive.
		index := NewProjectionIndex(&projection)
		var settlement core.MaterializedSessionMutation
		settleEvent := &core.RelayEvent{Ordinal: state.LatestOrdinal, RecordedAtMs: now}
		turnStart := index.promptStart(active)
		settleForegroundTools(index, &settlement, &turnStart, settleEvent)
		closeStreams(index, &settlement, now)
		if err := applyTranscriptMutations(&projection, index, state.LatestOrdinal, settlement.Transcript); err != nil {
			return core.MaterializedSession{}, err
		}
		projection.ActiveTurn = nil
		start := active.TurnStartPosition
		projection.LastTurnOutcome = &core.MaterializedTurnOutcome{
			CommandID:         active.CommandID,
			AcceptedOrdinal:   active.AcceptedOrdinal,
			TurnStartPosition: &start,
			CompletedOrdinal:  state.LatestOrdinal,
			CompletedAtMs:     now,
			Outcome:           core.TurnOutcomeKindInterrupted{Message: "outcome unknown: the turn's completion was among the skipped events"},
		}
	}
	count := skippedThrough - skippedFrom + 1
	var text string
	if count == 1 {
		text = fmt.Sprintf("1 event (%d) could not be verified and was skipped", skippedFrom)
	} else {
		text = fmt.Sprintf("%d events (%d\u2013%d) could not be verified and were skipped", count, skippedFrom, skippedThrough)
	}
	projection.Transcript = append(projection.Transcript, &core.TranscriptItem{
		StableID:        fmt.Sprintf("system:unreadable-history-skipped:%d-%d", skippedFrom, skippedThrough),
		Position:        state.LatestOrdinal,
		CreatedAtMs:     now,
		LastChangedAtMs: now,
		Body:            core.TranscriptBodySystem{Text: text},
	})
	appendUnavailableQuestionsNotice(&projection, baseline, fmt.Sprintf("system:unreadable-history-questions-unavailable:%d-%d", skippedFrom, skippedThrough), now)
	if err := projection.Validate(); err != nil {
		return core.MaterializedSession{}, err
	}
	return projection, nil
}

// applyLiveBaselineOperationalState overwrites the operational half of
// projection from a live baseline cut: the applied cursor, configuration
// and goal, idle execution, pending questions and queued prompts. It
// returns the receipt time it stamped, for the caller's transcript items.
// Both live-cut builders share it so the two cuts cannot drift apart on
// what the worker's current state means.
func applyLiveBaselineOperationalState(projection *core.MaterializedSession, baseline *core.LiveSessionBaseline) (int64, error) {
	state := &baseline.State
	projection.AppliedEventOrdinal = state.LatestOrdinal
	projection.AppliedEventDigest = state.LatestDigest
	values := make(map[string]any, len(state.Config))
	for key, value := range state.Config {
		values[key] = value
	}
	optionValues, err := ConfigurationValues(state.ConfigOptions)
	if err != nil {
		return 0, err
	}
	maps.Copy(values, optionValues)
	effective := core.EffectiveSessionConfigFromOperational(state.Config, state.ConfigOptions)
	for _, selector := range []struct {
		canonical string
		value     *string
	}{{"model", effective.Model}, {"effort", effective.Effort}} {
		option := core.FindSessionConfigOption(state.ConfigOptions, selector.canonical)
		if option == nil {
			continue
		}
		if option.Select != nil {
			if selector.value != nil {
				values[string(option.ID)] = *selector.value
				values[selector.canonical] = *selector.value
			} else {
				delete(values, string(option.ID))
				delete(values, selector.canonical)
			}
		} else if value, ok := values[string(option.ID)]; ok {
			values[selector.canonical] = value
		}
	}
	// CurrentModeUpdate changes the legacy mode without reissuing the option
	// catalogue. Its accepted value is newer than that catalogue's mode value.
	if mode, ok := state.Config["mode"]; ok {
		values["mode"] = mode
	} else if state.Modes != nil {
		values["mode"] = string(state.Modes.CurrentModeID)
	}
	delete(values, core.ProjectionKey)
	delete(values, HandoffStateKey)
	projection.Configuration.Values = values
	if state.Goal.Known {
		goal := state.Goal
		projection.Configuration.Goal = &goal
	} else {
		projection.Configuration.Goal = nil
	}
	now := core.EpochMillis()
	// The activity watermark never moves backwards: an existing projection
	// keeps its later receipt time if the wall clock stepped back.
	if projection.LastActivityAtMs == nil || now > *projection.LastActivityAtMs {
		stamped := now
		projection.LastActivityAtMs = &stamped
	}
	projection.Execution = core.MaterializedExecutionStateIdle{}
	projection.PendingElicitations = slices.Clone(baseline.Questions)
	projection.QueuedPrompts = nil
	for i := range baseline.Queue {
		queued := &baseline.Queue[i]
		var kind core.QueuedCommandKind = core.QueuedCommandKindPrompt{}
		if config, ok := queued.Command.(core.RelayCommandSetConfig); ok {
			kind = core.QueuedCommandKindSetConfig{Key: config.Key, Value: config.Value}
		}
		content, err := QueuedCommandContent(queued.CommandID, queued.Command)
		if err != nil {
			return 0, err
		}
		projection.QueuedPrompts = append(projection.QueuedPrompts, core.MaterializedQueuedPrompt{
			CommandID:       queued.CommandID,
			Kind:            kind,
			Content:         queuedContentValues(content),
			QueuedAtMs:      queued.CreatedAtMs,
			AcceptedOrdinal: queued.AcceptedOrdinal,
		})
	}
	return now, nil
}
