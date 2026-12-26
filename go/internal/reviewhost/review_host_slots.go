// Port of mj-review-host/src/review_host/slots.rs.

package reviewhost

import (
	"fmt"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// Roots are the roots the review owns until it is dropped. They come from the
// capture, which outlives the stored group, so closing a review does not
// release its roots before the host counts the close.
func (s *ReviewSlot) Roots() []string {
	deltas := s.Driver.Deltas()
	roots := make([]string, len(deltas))
	for index, delta := range deltas {
		roots[index] = delta.Root
	}
	return roots
}

func (s *ReviewSlot) SyncGroup() {
	if s.Open.ActiveGroup != nil {
		s.Open.ActiveGroup.Driver = s.Driver.Snapshot()
	}
}

func (s *ReviewSlot) View(sessionID string, reviewID string) wiretypes.RuntimeReviewView {
	var verdict *wiretypes.VerdictView
	switch last := s.Driver.LastVerdict().(type) {
	case core.ReviewVerdictClean:
		verdict = &wiretypes.VerdictView{Kind: wiretypes.VerdictKindClean, Allowed: []core.Resolution{}}
	case core.ReviewVerdictFindings:
		words := s.Driver.SynthesisWords()
		verdict = &wiretypes.VerdictView{Kind: wiretypes.VerdictKindFindings, Text: last.Synthesis, Words: &words, Allowed: []core.Resolution{}}
	case core.ReviewVerdictFailed:
		reason := last.Message()
		verdict = &wiretypes.VerdictView{Kind: wiretypes.VerdictKindFailed, Text: last.Reason, Words: &reason, Allowed: []core.Resolution{}}
	}
	roles := s.Driver.Roles()
	if group := s.Open.ActiveGroup; group != nil {
		for index := range roles {
			roles[index].ChildSessionID = nil
			for _, item := range group.Registrations {
				if item.Role == roles[index].Role {
					roles[index].ChildSessionID = item.ChildSessionID
					break
				}
			}
		}
	}
	// Matching trees need no reviewer identity to describe.
	status := s.Driver.Status()
	described := false
	for index := range s.Reviewers {
		if s.Reviewers[index].Profile != "" {
			described = true
		}
	}
	if described {
		descriptions := make([]string, len(s.Reviewers))
		for index := range s.Reviewers {
			descriptions[index] = s.Reviewers[index].Description()
		}
		status = l10n.Msg("%s · %s", strings.Join(descriptions, "; "), status)
	}
	return wiretypes.RuntimeReviewView{
		SessionID:   sessionID,
		ReviewID:    reviewID,
		Roots:       s.Roots(),
		Phase:       s.Driver.Phase(),
		Roles:       roles,
		Status:      status.English(),
		StatusWords: &status,
		Verdict:     verdict,
	}
}

// Answer tells the caller of `request_review` how its review went: what was
// accepted, or why not (a core.Refusal). A nil reply (no caller) does
// nothing.
func Answer(reply *OpenReply, result error) {
	if reply == nil {
		return
	}
	if result != nil {
		reply.Reply.Send(async.Result[any]{Err: result})
		return
	}
	reply.Reply.Send(async.Result[any]{Value: reply.Accepted})
}

// Unexpected words an outcome the host did not ask for.
func Unexpected(outcome async.Result[client.ReviewerOutcome]) string {
	if outcome.Err != nil {
		return outcome.Err.Error()
	}
	return fmt.Sprintf("unexpected reviewer response %s", debugOutcome(outcome.Value))
}

// debugOutcome is Rust's Debug of a ReviewerOutcome, which the refusal the
// requester reads quotes.
func debugOutcome(outcome client.ReviewerOutcome) string {
	switch outcome := outcome.(type) {
	case client.ReviewerOutcomeDelta:
		// Every caller matches a delta before it reaches Unexpected, so this
		// is never worded; Rust would print every captured field.
		return fmt.Sprintf("Delta { repositories: [%d captured] }", len(outcome.Repositories))
	case client.ReviewerOutcomeBaselineAdvanced:
		return "BaselineAdvanced"
	case client.ReviewerOutcomeReviewBaseSet:
		return fmt.Sprintf("ReviewBaseSet { root: %s, commit: %s, tree: %s, changed: %t }",
			core.RustDebugString(outcome.Root), core.RustDebugString(outcome.Commit), core.RustDebugString(outcome.Tree), outcome.Changed)
	case client.ReviewerOutcomeRepositories:
		roots := make([]string, len(outcome.Roots))
		for index, root := range outcome.Roots {
			roots[index] = core.RustDebugString(root)
		}
		return fmt.Sprintf("Repositories { roots: [%s] }", strings.Join(roots, ", "))
	case nil:
		return "None"
	}
	return fmt.Sprintf("%T", outcome)
}
