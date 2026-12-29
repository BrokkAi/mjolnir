package daemon

import (
	"context"
	"fmt"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// sessionSupportsReviewCheckinCard reports whether sessionID's live worker
// speaks RelayReviewCheckinCardProtocol and can propose bespoke review
// check-in cards. Workers on an older build (or whose protocol is not yet
// known across a daemon upgrade handoff) stay on the direct-reply user path.
func (r *RuntimeState) sessionSupportsReviewCheckinCard(sessionID string) bool {
	return withOwner(r, func(owner *runtimeStateOwner) bool {
		view := owner.sessions.GetShared(sessionID)
		if view == nil || view.Operational == nil {
			return false
		}
		version := view.Operational.Get().RelayProtocolVersion
		return version != nil && *version >= core.RelayReviewCheckinCardProtocol
	})
}

func (r *RuntimeState) ProposeDecision(ctx context.Context, in store.ProposeDecisionInput) (store.ProposeDecisionOutcome, error) {
	return apiBlocking(ctx, "propose decision", func() (store.ProposeDecisionOutcome, error) {
		var out store.ProposeDecisionOutcome
		var err error
		if in.Proposal.IsReviewCheckin() {
			activity, e := core.UpgradeActivityUnlessDraining("propose review check-in")
			if e != nil {
				return out, e
			}
			defer activity.Release()
			out, err = r.reviewHost.ProposeReviewCheckin(context.Background(), in)
		} else {
			out, err = store.ProposeDecision(in)
		}
		if err == nil {
			r.publishRevision()
			if out.NewArtifacts {
				r.wakeDecisionArtifacts()
			}
		}
		return out, err
	})
}
func (r *RuntimeState) AppendDecisionContext(ctx context.Context, in store.AppendDecisionContextInput) (core.DecisionCard, error) {
	return apiBlocking(ctx, "append decision context", func() (core.DecisionCard, error) {
		out, err := store.AppendDecisionContext(in)
		if err == nil {
			r.publishRevision()
			if out.NewArtifacts {
				r.wakeDecisionArtifacts()
			}
		}
		return out.Card, err
	})
}
func (r *RuntimeState) WithdrawDecision(ctx context.Context, sessionID, decisionID string) (store.WithdrawDecisionOutcome, error) {
	return apiBlocking(ctx, "withdraw decision", func() (store.WithdrawDecisionOutcome, error) {
		card, err := store.LoadDecisionCard(sessionID, decisionID)
		if err != nil {
			return store.WithdrawDecisionOutcome{}, err
		}
		var out store.WithdrawDecisionOutcome
		if card.IsReviewCheckin() {
			if card.Status == core.DecisionCardStatusOpen && !r.sessionSupportsReviewCheckinCard(sessionID) {
				return out, fmt.Errorf("review check-in card cannot be withdrawn until this session's worker supports bespoke review check-in cards")
			}
			activity, e := core.UpgradeActivityUnlessDraining("withdraw review check-in")
			if e != nil {
				return out, e
			}
			defer activity.Release()
			out, err = r.reviewHost.WithdrawReviewCheckin(context.Background(), sessionID, decisionID, card.ReviewRoot, card.ReviewRound)
		} else {
			out, err = store.WithdrawDecision(sessionID, decisionID)
		}
		if err == nil {
			r.publishRevision()
		}
		return out, err
	})
}
func (r *RuntimeState) AskDecisionQuestion(ctx context.Context, in store.AskDecisionQuestionInput) (store.AskDecisionQuestionOutcome, error) {
	admission, err := core.UpgradeActivityUnlessDraining("decision card question")
	if err != nil {
		return store.AskDecisionQuestionOutcome{}, err
	}
	return apiBlocking(ctx, "ask decision question", func() (store.AskDecisionQuestionOutcome, error) {
		defer admission.Release()
		out, err := store.AskDecisionQuestion(in)
		if err == nil && !out.Duplicate {
			r.publishRevision()
		}
		return out, err
	})
}

func (r *RuntimeState) RespondDecision(ctx context.Context, in store.RespondDecisionInput) (store.RespondDecisionOutcome, error) {
	admission, err := core.UpgradeActivityUnlessDraining("decision card response")
	if err != nil {
		return store.RespondDecisionOutcome{}, err
	}
	return apiBlocking(ctx, "respond decision", func() (store.RespondDecisionOutcome, error) {
		defer admission.Release()
		card, err := store.LoadDecisionCard(in.SessionID, in.DecisionID)
		if err != nil {
			return store.RespondDecisionOutcome{}, err
		}
		var out store.RespondDecisionOutcome
		if card.Status == core.DecisionCardStatusOpen && card.IsReviewCheckin() {
			out, err = r.reviewHost.RespondReviewCheckin(context.Background(), in, card.ReviewRoot, card.ReviewRound)
		} else {
			out, err = store.RespondDecision(in)
		}
		if err == nil {
			r.publishRevision()
		}
		return out, err
	})
}

// DecisionArtifact is the stored copy of an image on an open card.
func (r *RuntimeState) DecisionArtifact(ctx context.Context, sessionID, decisionID, artifactID string) ([]byte, string, error) {
	type artifact struct {
		data     []byte
		mimeType string
	}
	found, err := apiBlocking(ctx, "load decision artifact", func() (artifact, error) {
		data, mimeType, err := store.LoadDecisionArtifact(sessionID, decisionID, artifactID)
		return artifact{data, mimeType}, err
	})
	return found.data, found.mimeType, err
}
