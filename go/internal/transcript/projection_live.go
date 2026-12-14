// Port of mj-transcript/src/projection/live.rs.

package transcript

import (
	"errors"
	"maps"
	"slices"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// MaterializedSessionFromLiveBaseline builds the live recovery cut without
// claiming to recover any earlier history.
func MaterializedSessionFromLiveBaseline(baseline *core.LiveSessionBaseline) (core.MaterializedSession, error) {
	state := &baseline.State
	if state.LatestOrdinal == 0 {
		return core.MaterializedSession{}, errors.New("worker has not recorded its startup event; wait for worker startup to complete, then adopt")
	}
	projection := core.MaterializedSessionEmpty(state.SessionID)
	projection.AppliedEventOrdinal = state.LatestOrdinal
	projection.AppliedEventDigest = state.LatestDigest
	values := make(map[string]any, len(state.Config))
	for key, value := range state.Config {
		values[key] = value
	}
	optionValues, err := ConfigurationValues(state.ConfigOptions)
	if err != nil {
		return core.MaterializedSession{}, err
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
	delete(values, core.ModelIdentityProjectionKey)
	projection.Configuration.ModelIdentity = core.ModelIdentityFromConfigOptions(state.ConfigOptions, effective.Model)
	delete(values, HandoffStateKey)
	projection.Configuration.Values = values
	if state.Goal.Known {
		goal := state.Goal
		projection.Configuration.Goal = &goal
	}
	now := core.EpochMillis()
	projection.LastActivityAtMs = &now
	projection.Execution = core.MaterializedExecutionStateIdle{}
	projection.PendingElicitations = slices.Clone(baseline.Questions)
	for i := range baseline.Queue {
		queued := &baseline.Queue[i]
		var kind core.QueuedCommandKind = core.QueuedCommandKindPrompt{}
		if config, ok := queued.Command.(core.RelayCommandSetConfig); ok {
			kind = core.QueuedCommandKindSetConfig{Key: config.Key, Value: config.Value}
		}
		content, err := QueuedCommandContent(queued.CommandID, queued.Command)
		if err != nil {
			return core.MaterializedSession{}, err
		}
		projection.QueuedPrompts = append(projection.QueuedPrompts, core.MaterializedQueuedPrompt{
			CommandID:       queued.CommandID,
			Kind:            kind,
			Content:         queuedContentValues(content),
			QueuedAtMs:      queued.CreatedAtMs,
			AcceptedOrdinal: queued.AcceptedOrdinal,
		})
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
			Body:            userShellBody(shell.Command, userShellQueued(), "", "", false, false),
		})
	}
	historyUnavailable := l10n.Msg(
		"History before recovery unavailable. Earlier transcript, including events through %d, was not recovered; the agent's own conversation is intact.",
		state.LatestOrdinal)
	projection.Transcript = append(projection.Transcript, &core.TranscriptItem{
		StableID:        core.AdoptionHistoryUnavailableItemID,
		Position:        state.LatestOrdinal,
		CreatedAtMs:     now,
		LastChangedAtMs: now,
		Body:            core.TranscriptBodySystem{Text: historyUnavailable.English(), Words: &historyUnavailable},
	})
	if baseline.UnavailableQuestions > 0 {
		questionUnavailable := l10n.Msg("An earlier pending question could not be recovered because its saved history was discarded. Ask the agent to repeat it.")
		projection.Transcript = append(projection.Transcript, &core.TranscriptItem{
			StableID:        "system:adoption-questions-unavailable",
			Position:        state.LatestOrdinal,
			CreatedAtMs:     now,
			LastChangedAtMs: now,
			Body:            core.TranscriptBodySystem{Text: questionUnavailable.English(), Words: &questionUnavailable},
		})
	}
	if err := projection.Validate(); err != nil {
		return core.MaterializedSession{}, err
	}
	return projection, nil
}
