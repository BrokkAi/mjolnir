// Port of mj-daemon/src/pollers/types.rs.

package daemonfeed

import (
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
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
