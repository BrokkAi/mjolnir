// Port of mj-chat/src/chat/turn_review.rs.

// Passive status for a review in the parent conversation.

package chat

import (
	"iter"
	"reflect"
	"slices"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// TurnReview is one open review the daemon projected into this conversation.
type TurnReview struct {
	view client.RuntimeReviewView
}

func newTurnReview(view client.RuntimeReviewView) TurnReview {
	return TurnReview{view: view}
}

// update replaces the view and reports whether it changed.
func (r *TurnReview) update(view client.RuntimeReviewView) bool {
	changed := !reflect.DeepEqual(r.view, view)
	r.view = view
	return changed
}

// reviewerElicitation is a pending form and the reviewer child session that
// owns it (Rust's (String, ElicitationRequest) pair).
type reviewerElicitation struct {
	Role    string
	Request core.ElicitationRequest
}

// pendingElicitations are the forms this review's own reviewers wait on,
// while the review is writing its brief or running.
func (r *TurnReview) pendingElicitations() []reviewerElicitation {
	switch r.view.Phase.(type) {
	case core.TurnReviewPhaseWritingBrief, core.TurnReviewPhaseRunning:
	default:
		return nil
	}
	var pending []reviewerElicitation
	for _, question := range r.view.Questions {
		if r.view.OwnsReviewer(question.Role) {
			pending = append(pending, reviewerElicitation{Role: question.Role, Request: question.Request})
		}
	}
	return pending
}

// TurnReviewIntent is what a review control asks for. chat.rs re-exports it
// as TurnReviewRequest.
type TurnReviewIntent int

const (
	TurnReviewIntentStart TurnReviewIntent = iota
)

// Rust's turn_reviews() getter, the session's open reviews in the order the
// daemon published them, is the turnReviews field itself: Go cannot give a
// method the name of a field.

// reviewViews are the reviews' own views, for the aggregations that read
// only them.
func (s *ChatState) reviewViews() iter.Seq[*client.RuntimeReviewView] {
	return func(yield func(*client.RuntimeReviewView) bool) {
		for index := range s.turnReviews {
			if !yield(&s.turnReviews[index].view) {
				return
			}
		}
	}
}

func (s *ChatState) hasTurnReview() bool {
	return len(s.turnReviews) > 0
}

// setTurnReviews replaces the open reviews with the daemon's latest
// projection.
func (s *ChatState) setTurnReviews(views []client.RuntimeReviewView) {
	s.reviewProjectionKnown = true
	previous := s.turnReviews
	s.turnReviews = make([]TurnReview, 0, len(views))
	for _, view := range views {
		index := slices.IndexFunc(previous, func(open TurnReview) bool { return open.view.ReviewID == view.ReviewID })
		if index < 0 {
			s.turnReviews = append(s.turnReviews, newTurnReview(view))
			continue
		}
		// Rust's swap_remove: the last review takes the removed one's place.
		open := previous[index]
		last := len(previous) - 1
		previous[index] = previous[last]
		previous = previous[:last]
		open.update(view)
		s.turnReviews = append(s.turnReviews, open)
	}
}
