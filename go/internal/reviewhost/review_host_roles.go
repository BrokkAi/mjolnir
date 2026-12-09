// Port of mj-review-host/src/review_host/roles.rs.

package reviewhost

import (
	"errors"
	"log/slog"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// RunOne carries out one request of the driver for the review key.
func (s *HostState) RunOne(key ReviewKey, request core.ReviewRequest) {
	switch request := request.(type) {
	case core.ReviewRequestCaptureDelta:
		s.ReviewStep(key, client.ReviewerActionCaptureDelta{Repositories: nil, DefaultBase: false}, func(outcome async.Result[client.ReviewerOutcome]) ReviewStep {
			if outcome.Err == nil {
				if delta, ok := outcome.Value.(client.ReviewerOutcomeDelta); ok {
					return ReviewStepDelta{Result: async.Result[[]core.RepoDelta]{Value: delta.Repositories}}
				}
			}
			return ReviewStepDelta{Result: async.Result[[]core.RepoDelta]{Err: errors.New(Unexpected(outcome))}}
		})
	case core.ReviewRequestStartReviewer:
		s.RegisterReviewerChild(key, request.Role, request.Prompt)
	case core.ReviewRequestStartBriefWriter:
		s.RegisterReviewerChild(key, core.BriefWriterRole, request.Prompt)
	case core.ReviewRequestCloseBriefWriter:
		s.CloseReviewerRole(key, core.BriefWriterRole)
	case core.ReviewRequestNoteBriefSkipped:
		s.RecordNotice(key.SessionID, BriefSkippedNotice(request.Reason))
	case core.ReviewRequestCloseReviewer:
		s.CloseReviewerRole(key, request.Role)
	case core.ReviewRequestClose:
		if _, closing := s.Closing[key]; closing {
			return
		}
		slot, found := s.Reviews[key]
		if !found {
			return
		}
		var outcome error
		resolved, cancelled := slot.Driver.Phase().(core.TurnReviewPhaseResolved)
		cancelled = cancelled && resolved.Resolution == core.ResolutionCancelled
		if cancelled {
			outcome = StartRefusal("review cancelled before its reviewer started")
		}
		var resolution core.FinishedReviewResolution
		switch {
		case cancelled:
			resolution = core.FinishedReviewResolutionCancelled
		default:
			switch slot.Driver.LastVerdict().(type) {
			case core.ReviewVerdictFailed:
				resolution = core.FinishedReviewResolutionFailed
			case nil:
				// A cleared review without a verdict was cancelled.
				resolution = core.FinishedReviewResolutionCancelled
			default:
				resolution = core.FinishedReviewResolutionCompleted
			}
		}
		Answer(slot.StartReply, outcome)
		slot.StartReply = nil
		slot.Open.Active = nil
		releaseActiveGroupReservations(slot.Open.ActiveGroup)
		slot.Open.ActiveGroup = nil
		s.Closing[key] = struct{}{}
		if err := s.Persist(key.SessionID, PersistenceCompletionClose{ReviewID: key.ReviewID, Resolution: resolution}); err != nil {
			slog.Warn("could not queue review close persistence", "session_id", key.SessionID, "error", err)
			delete(s.Closing, key)
			s.DropSlot(key)
		}
	}
}
