// Port of mj-daemon/src/pollers/types.rs.

package daemon

import (
	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// workerDiagnosisEpisode is one stretch of a worker failing.
type workerDiagnosisEpisode struct {
	id        uint64
	error     string
	diagnosed bool
}

// WorkerDiagnosisTracker decides when a failing worker is diagnosed: once
// per failure episode. The zero value is Rust's Default.
type WorkerDiagnosisTracker struct {
	nextEpisode uint64
	current     map[string]workerDiagnosisEpisode
	pending     map[string]uint64
}

// Rust derives: Debug, Clone, Default
type QuotaRefreshBatch struct {
	Generation uint64
	// The person asked for a refresh: probe every profile that is not on
	// hold, fresh or not. Without it, only profiles whose report is stale
	// (or missing) are probed.
	Refresh  bool
	Profiles []accounts.QuotaRefreshRequest
	// Claude profiles that are not probed (disabled) but still have live
	// session copies. Those hold no refresh token, so the poller keeps their
	// grant renewed too (#1490). Never overlaps `profiles`.
	Grants []accounts.QuotaRefreshRequest
	// Profiles outside the batch asked about directly (`mj quota
	// --with-disabled`): each is probed once when it arrives, never on the
	// batch's schedule.
	Extra []accounts.QuotaRefreshRequest
	// Profiles the person asked to refresh by name, each with its request's
	// sequence: probed once per sequence, off the profile's schedule, even
	// with a fresh report. The set persists across batches, so a channel
	// that coalesces rapid publishes can only drop a superseded map, never a
	// request; the poller remembers the sequences it answered.
	ForcedProbes map[string]uint64
	// Access tokens refused by failed turns; a change wakes renewal.
	RejectedLogins map[string]map[string]struct{}
}

//sumtype:decl
type QuotaUpdate interface{ isQuotaUpdate() }

type QuotaUpdateClaudeGrant struct {
	Request        accounts.QuotaRefreshRequest
	Check          accounts.ClaudeGrantCheck
	LoginChanged   bool
	RejectedLogins map[string]struct{}
}

type QuotaUpdateRefreshing struct {
	ProfileIDs []string
}

type QuotaUpdateReport struct {
	Value accounts.QuotaRefreshOutcome
}

type QuotaUpdateFinished struct {
	Generation uint64
}

func (QuotaUpdateClaudeGrant) isQuotaUpdate() {}
func (QuotaUpdateRefreshing) isQuotaUpdate()  {}
func (QuotaUpdateReport) isQuotaUpdate()      {}
func (QuotaUpdateFinished) isQuotaUpdate()    {}

type WorkerPollTarget = sessiontypes.RelaySessionTarget

type WorkerPollUpdate = sessionruntime.SessionManagerUpdate

// Rust derives: Debug, Default, PartialEq, Eq
type WorkerDiagnosisCompletion struct {
	DisplayError   *string
	RestartEpisode *uint64
}

// Observe records one poll of a session's worker and answers the episode to
// diagnose now, if any: one per failure episode, never while a diagnosis of
// the session is pending or the episode has been diagnosed.
func (w *WorkerDiagnosisTracker) Observe(sessionID string, connected bool, errorArg *string) (uint64, bool) {
	if w.current == nil {
		w.current = map[string]workerDiagnosisEpisode{}
	}
	if w.pending == nil {
		w.pending = map[string]uint64{}
	}
	if connected || errorArg == nil {
		delete(w.current, sessionID)
	}
	if errorArg == nil {
		return 0, false
	}
	episode, found := w.current[sessionID]
	if !found {
		// wrapping_add(1).max(1)
		w.nextEpisode++
		if w.nextEpisode == 0 {
			w.nextEpisode = 1
		}
		episode = workerDiagnosisEpisode{id: w.nextEpisode, error: *errorArg}
	}
	episode.error = *errorArg
	w.current[sessionID] = episode
	if _, pending := w.pending[sessionID]; episode.diagnosed || pending {
		return 0, false
	}
	w.pending[sessionID] = episode.id
	return episode.id, true
}

// Finish records that the diagnosis of episodeID ended and answers what the
// surface does with it: show the error, or diagnose the newer episode that
// replaced it.
func (w *WorkerDiagnosisTracker) Finish(sessionID string, episodeID uint64) WorkerDiagnosisCompletion {
	if pending, found := w.pending[sessionID]; !found || pending != episodeID {
		return WorkerDiagnosisCompletion{}
	}
	delete(w.pending, sessionID)
	current, found := w.current[sessionID]
	if !found {
		return WorkerDiagnosisCompletion{}
	}
	if current.id == episodeID {
		current.diagnosed = true
		w.current[sessionID] = current
		displayError := current.error
		return WorkerDiagnosisCompletion{DisplayError: &displayError}
	}
	if !current.diagnosed {
		w.pending[sessionID] = current.id
		restart := current.id
		return WorkerDiagnosisCompletion{RestartEpisode: &restart}
	}
	return WorkerDiagnosisCompletion{}
}

type capacityPollUpdate struct {
	target                core.DeploymentCapacityTarget
	Result                sessionruntime.Result[*core.DeploymentCapacityUsage]
	SampledAtEpochSeconds uint64
	// The newest refresh request taken before the probe that produced
	// `result` started. The probe measured the host after that request, so
	// the result answers it; a request taken later is not answered.
	RefreshGeneration uint64
}

// ProjectedQueuedPrompts is the queued prompts of every session the
// controller holds, from the store's materialized projection.
func ProjectedQueuedPrompts(controllerArg *controller.Controller) (map[string][]core.QueuedPrompt, error) {
	queues, err := store.LoadMaterializedQueuedPrompts()
	if err != nil {
		return nil, err
	}
	projected := map[string][]core.QueuedPrompt{}
	for sessionID := range controllerArg.State.Sessions.Keys() {
		if queue, found := queues[sessionID]; found {
			projected[sessionID] = queuedPromptEntries(queue)
		}
	}
	return projected, nil
}
