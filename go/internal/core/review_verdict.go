// Port of mj-core/src/review/verdict.rs.

// What a review concluded, and how a reviewing agent's reply is classified.
//
// The durable verdict and compatibility evidence shared by review drivers,
// storage and client projections.

package core

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// ReviewVerdict is what one review concluded. Internally tagged by
// "verdict" in snake_case.
//
//sumtype:decl
type ReviewVerdict interface {
	isReviewVerdict()
	// IsClean reports whether this verdict resolves the review with nothing
	// to forward.
	IsClean() bool
	// IsComplete reports whether every assigned reviewer reached a usable
	// verdict for coverage.
	IsComplete() bool
}

// ReviewVerdictFindings is findings the user can forward to the primary agent.
type ReviewVerdictFindings struct {
	// Label is the heading a reviewer's own findings start with, and Cut the
	// line that ends them when they were cut; each nil when absent. Only a
	// reviewer's outcome has them: the group's words are built from its
	// reviewers' outcomes, so no report text is stored twice. Older readers
	// ignore both.
	Label     *l10n.Message      `json:"label,omitempty"`
	Cut       *l10n.Message      `json:"cut,omitempty"`
	Synthesis string             `json:"synthesis"`
	Evidence  ReviewPassEvidence `json:"evidence"`
}

// Message is the synthesis in pieces: its heading and its cut line worded for
// each reader, the reviewer's text as written. Its English is always
// Synthesis; one stored without Label and Cut, or whose Synthesis does not
// hold them, is a single piece, its English text.
func (v ReviewVerdictFindings) Message() l10n.Message {
	literal := l10n.Msg("%s", v.Synthesis)
	if v.Label == nil && v.Cut == nil {
		return literal
	}
	body := v.Synthesis
	var ok bool
	if v.Label != nil {
		body, ok = strings.CutPrefix(body, v.Label.English()+"\n")
		if !ok {
			return literal
		}
	}
	var words l10n.Message
	if v.Cut != nil {
		body, ok = strings.CutSuffix(body, "\n"+v.Cut.English())
		if !ok {
			return literal
		}
		words = l10n.CutQuote(body, *v.Cut)
	} else {
		words = l10n.Msg("%s", body)
	}
	if v.Label != nil {
		return l10n.Msg("%s\n%s", *v.Label, words)
	}
	return words
}

// ReviewVerdictClean: nothing material was found; the review releases the
// turn itself.
type ReviewVerdictClean struct{}

// ReviewVerdictFailed: the review could not reach a verdict. It never
// advances the baseline, so the same change is reviewed again next time.
type ReviewVerdictFailed struct {
	// Reason is the English text, which agents and logs read.
	Reason string `json:"reason"`
	// Words is Reason in pieces, for each person to read in their own language.
	// Nil for a verdict stored without them, and for one that only an agent
	// reads. Older readers ignore the field.
	Words *l10n.Message `json:"words,omitempty"`
}

// ReviewFailureOf is the failure words says: its English text, and the words
// each person's reader words it from.
func ReviewFailureOf(words l10n.Message) ReviewVerdictFailed {
	return ReviewVerdictFailed{Reason: words.English(), Words: &words}
}

// Message is the reason in pieces; one stored without its words is a single
// piece, its English text.
func (v ReviewVerdictFailed) Message() l10n.Message {
	if v.Words != nil && v.Words.English() == v.Reason {
		return *v.Words
	}
	return l10n.Msg("%s", v.Reason)
}

// ReviewVerdictIn is verdict, a reviewer's or a whole group's, as its reader is
// told it: a failure's reason and a reviewer's findings in l's language,
// without the words they were made from. Agents read the verdict in English,
// the zero Localizer, which gives the stored text unchanged.
func ReviewVerdictIn(verdict ReviewVerdict, l l10n.Localizer) ReviewVerdict {
	if findings, ok := verdict.(ReviewVerdictFindings); ok {
		return ReviewVerdictFindings{Synthesis: findings.Message().In(l), Evidence: findings.Evidence}
	}
	if failed, ok := verdict.(ReviewVerdictFailed); ok {
		return ReviewVerdictFailed{Reason: failed.Words.WordedAs(failed.Reason, l)}
	}
	return verdict
}

func (ReviewVerdictFindings) isReviewVerdict() {}
func (ReviewVerdictClean) isReviewVerdict()    {}
func (ReviewVerdictFailed) isReviewVerdict()   {}

func (ReviewVerdictFindings) IsClean() bool { return false }
func (ReviewVerdictClean) IsClean() bool    { return true }
func (ReviewVerdictFailed) IsClean() bool   { return false }

func (v ReviewVerdictFindings) IsComplete() bool { return len(v.Evidence.ReviewerFailures) == 0 }
func (ReviewVerdictClean) IsComplete() bool      { return true }
func (ReviewVerdictFailed) IsComplete() bool     { return false }

func (v ReviewVerdictFindings) MarshalJSON() ([]byte, error) {
	type body ReviewVerdictFindings
	return agentTaggedJSON("verdict", "findings", body(v))
}

func (ReviewVerdictClean) MarshalJSON() ([]byte, error) {
	return agentTaggedJSON("verdict", "clean", nil)
}

func (v ReviewVerdictFailed) MarshalJSON() ([]byte, error) {
	type body ReviewVerdictFailed
	return agentTaggedJSON("verdict", "failed", body(v))
}

// UnmarshalReviewVerdict decodes a ReviewVerdict by its "verdict" tag.
func UnmarshalReviewVerdict(data []byte) (ReviewVerdict, error) {
	tag, err := agentTagOf(data, "verdict")
	if err != nil {
		return nil, err
	}
	switch tag {
	case "findings":
		var v ReviewVerdictFindings
		if err := json.Unmarshal(data, &v); err != nil {
			return nil, err
		}
		if v.Evidence.Lanes == nil {
			v.Evidence.Lanes = []ReviewLaneEvidence{}
		}
		return v, nil
	case "clean":
		return ReviewVerdictClean{}, nil
	case "failed":
		return agentDecodeInto[ReviewVerdictFailed, ReviewVerdict](data)
	}
	return nil, fmt.Errorf("unknown variant `%s`, expected one of `findings`, `clean`, `failed`", tag)
}

// ReviewCheckinTarget is who a review round's design-fragility check-in goes
// to (serde snake_case).
type ReviewCheckinTarget string

const (
	ReviewCheckinTargetCard   ReviewCheckinTarget = "card"
	ReviewCheckinTargetUser   ReviewCheckinTarget = "user"
	ReviewCheckinTargetParent ReviewCheckinTarget = "parent"
)

func (t *ReviewCheckinTarget) UnmarshalText(text []byte) error {
	switch value := ReviewCheckinTarget(text); value {
	case ReviewCheckinTargetCard, ReviewCheckinTargetUser, ReviewCheckinTargetParent:
		*t = value
		return nil
	}
	return serdeUnknownVariant(string(text), "card", "user", "parent")
}

// ReviewPassEvidence is legacy lane evidence retained so persisted pending
// forwards still decode. Every member defaults when absent.
type ReviewPassEvidence struct {
	CheckinDecisionIDs map[string]string    `json:"checkin_decision_ids,omitempty"`
	ChainRound         *uint32              `json:"chain_round,omitempty"`
	Checkin            *ReviewCheckinTarget `json:"checkin,omitempty"`
	// Lanes is specialist lane outcomes from older review records.
	Lanes []ReviewLaneEvidence `json:"lanes"`
	// ReviewerFailures is reviewers that did not complete, even when other
	// reviewers found issues.
	ReviewerFailures []ReviewerFailure `json:"reviewer_failures,omitempty"`
}

// MarshalJSON writes an absent lane list as [], as serde does for an empty Vec.
func (e ReviewPassEvidence) MarshalJSON() ([]byte, error) {
	type plain ReviewPassEvidence
	if e.Lanes == nil {
		e.Lanes = []ReviewLaneEvidence{}
	}
	return agentMarshalJSON(plain(e))
}

// ReviewerFailure is a reviewer whose absence keeps an otherwise useful
// findings report incomplete.
type ReviewerFailure struct {
	Label  string `json:"label"`
	Reason string `json:"reason"`
}

// ReviewLaneEvidence is a specialist lane outcome from a legacy review record.
type ReviewLaneEvidence struct {
	ID      string      `json:"id"`
	Outcome LaneOutcome `json:"outcome"`
}

func (e *ReviewLaneEvidence) UnmarshalJSON(data []byte) error {
	var raw struct {
		ID      *string         `json:"id"`
		Outcome json.RawMessage `json:"outcome"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	if raw.ID == nil {
		return fmt.Errorf("missing field `id`")
	}
	if raw.Outcome == nil {
		return fmt.Errorf("missing field `outcome`")
	}
	outcome, err := UnmarshalLaneOutcome(raw.Outcome)
	if err != nil {
		return err
	}
	*e = ReviewLaneEvidence{ID: *raw.ID, Outcome: outcome}
	return nil
}

// LaneOutcome is a legacy lane's terminal state. Internally tagged by
// "outcome" in snake_case.
//
//sumtype:decl
type LaneOutcome interface {
	isLaneOutcome()
	Describe() string
}

type LaneOutcomeCompleted struct{}

type LaneOutcomeCancelled struct{}

type LaneOutcomeFailed struct {
	Reason string `json:"reason"`
}

func (LaneOutcomeCompleted) isLaneOutcome() {}
func (LaneOutcomeCancelled) isLaneOutcome() {}
func (LaneOutcomeFailed) isLaneOutcome()    {}

func (LaneOutcomeCompleted) Describe() string { return "completed" }           //l10n:ignore review record text for the agent and the log
func (LaneOutcomeCancelled) Describe() string { return "cancelled" }           //l10n:ignore review record text for the agent and the log
func (o LaneOutcomeFailed) Describe() string  { return "failed: " + o.Reason } //l10n:ignore review record text for the agent and the log

func (LaneOutcomeCompleted) MarshalJSON() ([]byte, error) {
	return agentTaggedJSON("outcome", "completed", nil)
}

func (LaneOutcomeCancelled) MarshalJSON() ([]byte, error) {
	return agentTaggedJSON("outcome", "cancelled", nil)
}

func (o LaneOutcomeFailed) MarshalJSON() ([]byte, error) {
	type body LaneOutcomeFailed
	return agentTaggedJSON("outcome", "failed", body(o))
}

// UnmarshalLaneOutcome decodes a LaneOutcome by its "outcome" tag.
func UnmarshalLaneOutcome(data []byte) (LaneOutcome, error) {
	tag, err := agentTagOf(data, "outcome")
	if err != nil {
		return nil, err
	}
	switch tag {
	case "completed":
		return LaneOutcomeCompleted{}, nil
	case "cancelled":
		return LaneOutcomeCancelled{}, nil
	case "failed":
		return agentDecodeInto[LaneOutcomeFailed, LaneOutcome](data)
	}
	return nil, fmt.Errorf("unknown variant `%s`, expected one of `completed`, `cancelled`, `failed`", tag)
}

// ReviewRunRecord describes one root at verdict delivery, before a clean
// review clears its chain. The delivery owns the review ID and timestamp.
type ReviewRunRecord struct {
	Root                               string
	ChainRound                         int
	BaseCommit, HeadCommit             *string
	PreviousHead, CurrentTree, Stacked string
	ChangedFiles, ChangedLines         int
	Verdict                            string
	Complete                           bool
}

// ReviewRunOverrideUpdate covers only roots still pending at retirement.
type ReviewRunOverrideUpdate struct {
	ReviewID      string
	Roots         []string
	OverrideCount int
}
