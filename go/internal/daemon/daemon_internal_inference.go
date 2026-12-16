package daemon

import (
	"log/slog"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// installInternalInferenceRecorder records every successful internal model
// call and announces the first call for each session, profile and purpose.
// It returns the uninstall func.
func installInternalInferenceRecorder(state *RuntimeState) func() {
	mjimport.SetInternalInferenceRecorder(func(record core.InternalInferenceUsage) {
		core.SpawnBlocking(func() struct{} {
			recordInternalInference(state, record)
			return struct{}{}
		})
	})
	return func() { mjimport.SetInternalInferenceRecorder(nil) }
}

func recordInternalInference(state *RuntimeState, record core.InternalInferenceUsage) {
	first, err := store.RecordInternalInferenceUsage(&record)
	if err != nil {
		slog.Warn("could not record internal inference usage", "error", err)
		return
	}
	if !first || record.SessionID == nil || *record.SessionID == "" {
		return
	}
	sessionID := *record.SessionID
	sessionProfile, hasSession, err := store.LoadSessionProfile(sessionID)
	if err != nil {
		slog.Debug("could not read session profile for internal inference notice",
			"session_id", sessionID, "error", err)
	}
	words := internalInferenceNoticeFor(record, sessionProfile, hasSession)
	if _, err := store.EnqueueSessionNoticeOf(sessionID, words); err != nil {
		slog.Warn("could not queue internal inference notice", "session_id", sessionID, "error", err)
	} else {
		spawnPendingNoticeDelivery(state, sessionID)
	}
	state.pushNoticeMsg(sessionID, words)
}

func internalInferenceNoticeFor(record core.InternalInferenceUsage, sessionProfile string, hasSession bool) l10n.Message {
	different := hasSession && sessionProfile != "" && sessionProfile != record.ProfileID
	switch record.Purpose {
	case core.InternalUseGuardian:
		if different {
			return l10n.Msg("Mjolnir's Permission Guardian is using the %s profile (not this session's %s profile) with model %s for its own reviews. Change its internal-use permission under Agent Profiles in Settings.", record.ProfileID, sessionProfile, record.Model)
		}
		return l10n.Msg("Mjolnir's Permission Guardian is using the %s profile with model %s for its own reviews. Change its internal-use permission under Agent Profiles in Settings.", record.ProfileID, record.Model)
	case core.InternalUseCompaction:
		if different {
			return l10n.Msg("Mjolnir's handoff summaries are using the %s profile (not this session's %s profile) with model %s. Change its internal-use permission under Agent Profiles in Settings.", record.ProfileID, sessionProfile, record.Model)
		}
		return l10n.Msg("Mjolnir's handoff summaries are using the %s profile with model %s. Change its internal-use permission under Agent Profiles in Settings.", record.ProfileID, record.Model)
	case core.InternalUseUtility:
		if different {
			return l10n.Msg("Mjolnir's utility work is using the %s profile (not this session's %s profile) with model %s. Change its internal-use permission under Agent Profiles in Settings.", record.ProfileID, sessionProfile, record.Model)
		}
		return l10n.Msg("Mjolnir's utility work is using the %s profile with model %s. Change its internal-use permission under Agent Profiles in Settings.", record.ProfileID, record.Model)
	}
	return l10n.Msg("Mjolnir is using the %s profile with model %s for its own work. Change its internal-use permission under Agent Profiles in Settings.", record.ProfileID, record.Model)
}
