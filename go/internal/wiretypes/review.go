// Port of mj-client/src/review.rs.

// Review data shared by Mjolnir's control surfaces.

package wiretypes

import (
	"fmt"
	"iter"
	"path/filepath"
	"slices"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// RuntimeReviewView is what the host tells a surface about one running
// review.
type RuntimeReviewView struct {
	ChildSessionID *string `json:"child_session_id,omitempty" serde:"default"`
	SessionID      string  `json:"session_id"`
	// ReviewID is which of the session's reviews this is. Empty for a review
	// still being prepared, which has no identity yet.
	ReviewID string `json:"review_id,omitempty" serde:"default"`
	// Roots is the repository roots the review covers. Empty until its
	// capture is known.
	Roots []string             `json:"roots,omitempty" serde:"default"`
	Phase core.TurnReviewPhase `json:"phase"`
	Roles []core.RoleStatus    `json:"roles"`
	// Status is what the review is doing, in one line.
	Status string `json:"status"`
	// StatusWords is Status in pieces: each delivery to a client words it in
	// that client's language (In). Never sent.
	StatusWords *l10n.Message `json:"-"`
	// Verdict is present once the review has reached a verdict.
	Verdict *VerdictView `json:"verdict"`
	// Questions are forms a reviewing harness is waiting for a person to
	// answer. The child owns them; the host projects its session's pending
	// requests.
	Questions []ReviewerQuestion `json:"questions,omitempty" serde:"default"`
}

func (v RuntimeReviewView) MarshalJSON() ([]byte, error) {
	type plain RuntimeReviewView
	return DaemonMarshalStruct(plain(v))
}

func (v *RuntimeReviewView) UnmarshalJSON(data []byte) error {
	type plain RuntimeReviewView
	return DaemonDecodeStruct(data, (*plain)(v), true)
}

// In is the review as a client that reads l's language is shown it: its status,
// its reviewers' names, why it failed and what its reviewers ask. v is not
// changed.
func (v RuntimeReviewView) In(l l10n.Localizer) RuntimeReviewView {
	v.Status = v.StatusWords.WordedAs(v.Status, l)
	v.Roles = slices.Clone(v.Roles)
	for i, role := range v.Roles {
		label := core.ReviewRoleLabel(role.Role)
		v.Roles[i].Label = label.WordedAs(role.Label, l)
	}
	if v.Verdict != nil {
		verdict := *v.Verdict
		verdict.Text = verdict.Words.WordedAs(verdict.Text, l)
		v.Verdict = &verdict
	}
	v.Questions = slices.Clone(v.Questions)
	for i, question := range v.Questions {
		v.Questions[i].Request = question.Request.In(l)
	}
	return v
}

// ReviewerQuestion is a form and the reviewer child session that owns it.
type ReviewerQuestion struct {
	Role    string                  `json:"role"`
	Request core.ElicitationRequest `json:"request"`
}

func (v ReviewerQuestion) MarshalJSON() ([]byte, error) {
	type plain ReviewerQuestion
	return DaemonMarshalStruct(plain(v))
}

func (v *ReviewerQuestion) UnmarshalJSON(data []byte) error {
	type plain ReviewerQuestion
	return DaemonDecodeStruct(data, (*plain)(v), true)
}

// reviewerQuestionPrefix marks an elicitation id as a reviewing role's form
// rather than the primary agent's. Public ids allow only letters, digits,
// `-`, `_` and `.`, so the separator is a dot.
const reviewerQuestionPrefix = "review."

// SessionRequest is the request as the session's own question list carries
// it. Its id names the role, so an answer goes back to the harness that
// asked.
func (q ReviewerQuestion) SessionRequest() core.ElicitationRequest {
	request := q.Request
	request.ID = reviewerQuestionPrefix + q.Role + "." + q.Request.ID
	return request
}

// ParseReviewerQuestionID is the role and that role's own elicitation id
// behind an id made by ReviewerQuestion.SessionRequest; false for any other
// id.
func ParseReviewerQuestionID(id string) (role, inner string, ok bool) {
	return core.ParseReviewerQuestionID(id)
}

// ReviewerChildren is the child sessions in the host's stable reviewer
// order. A role without an assigned child is status only and has no
// transcript to attach to.
func (v RuntimeReviewView) ReviewerChildren() iter.Seq[string] {
	return func(yield func(string) bool) {
		for _, role := range v.Roles {
			if role.ChildSessionID != nil && !yield(*role.ChildSessionID) {
				return
			}
		}
	}
}

func (v RuntimeReviewView) OwnsReviewer(child string) bool {
	for id := range v.ReviewerChildren() {
		if id == child {
			return true
		}
	}
	return false
}

// IsWorking reports whether progress indicators should move. A verdict and a
// failed handoff wait for the user even though they retain an activity
// label.
func (v RuntimeReviewView) IsWorking() bool {
	// A reviewer waiting on a person's answer makes no progress on its own.
	if len(v.Questions) > 0 {
		return false
	}
	switch v.Phase.(type) {
	case core.TurnReviewPhaseCapturingDelta, core.TurnReviewPhaseLaunchingReviewer,
		core.TurnReviewPhaseWritingBrief, core.TurnReviewPhaseRunning:
		return true
	default:
		return false
	}
}

// reviewActivity is what a review is doing, as its activity label says, in
// the order MostNotable prefers: a question first, because it waits for a
// person; then work in progress; then the most severe settled state.
type reviewActivity int

const (
	reviewActivityQuestion reviewActivity = iota
	reviewActivityReviewing
	reviewActivityFailed
	reviewActivityFindings
	reviewActivityComplete
)

// activity reads typed state rather than matching the driver's human-facing
// progress text; false for none.
func (v RuntimeReviewView) activity() (reviewActivity, bool) {
	switch phase := v.Phase.(type) {
	case core.TurnReviewPhaseResolved:
		return 0, false
	case core.TurnReviewPhaseVerdict:
		if len(v.Questions) > 0 {
			return reviewActivityQuestion, true
		}
		switch phase.Verdict.(type) {
		case core.ReviewVerdictFindings:
			return reviewActivityFindings, true
		case core.ReviewVerdictFailed:
			return reviewActivityFailed, true
		case nil, core.ReviewVerdictClean:
			return reviewActivityComplete, true
		}
		panic(fmt.Sprintf("unclassified ReviewVerdict %T", phase.Verdict))
	default:
	}
	if len(v.Questions) > 0 {
		return reviewActivityQuestion, true
	}
	return reviewActivityReviewing, true
}

// ActivityLabel is a compact activity label for session lists and headers,
// in the interface's language; false for none. Only the terminal shows it.
func (v RuntimeReviewView) ActivityLabel() (string, bool) {
	activity, ok := v.activity()
	if !ok {
		return "", false
	}
	switch activity {
	case reviewActivityQuestion:
		return l10n.T("Question"), true
	case reviewActivityReviewing:
		return l10n.T("Reviewing"), true
	case reviewActivityFailed:
		return l10n.T("Review failed"), true
	case reviewActivityFindings:
		return l10n.T("Findings"), true
	case reviewActivityComplete:
		return l10n.T("Review complete"), true
	}
	panic(fmt.Sprintf("unclassified review activity %d", activity))
}

// MostNotable is the review that stands for a session's others: one with a
// question first, because it waits for a person; then one that is working;
// otherwise the most severe settled state. Nil when none has an activity
// label.
func MostNotable(reviews iter.Seq[*RuntimeReviewView]) *RuntimeReviewView {
	var best *RuntimeReviewView
	var bestActivity reviewActivity
	for review := range reviews {
		activity, ok := review.activity()
		if !ok {
			continue
		}
		if best == nil || activity < bestActivity {
			best, bestActivity = review, activity
		}
	}
	return best
}

// CombinedActivityLabel is the one label a session shows for all of its
// reviews; false for none.
func CombinedActivityLabel(reviews iter.Seq[*RuntimeReviewView]) (string, bool) {
	review := MostNotable(reviews)
	if review == nil {
		return "", false
	}
	return review.ActivityLabel()
}

// AnyWorking reports whether any of the reviews is making progress.
func AnyWorking(reviews iter.Seq[*RuntimeReviewView]) bool {
	for review := range reviews {
		if review.IsWorking() {
			return true
		}
	}
	return false
}

// RootsLabel is the review's repositories as one short line, for a surface
// that shows several reviews: the last path component of each root.
func (v RuntimeReviewView) RootsLabel() string {
	names := make([]string, len(v.Roots))
	for i, root := range v.Roots {
		// Rust's Path::file_name; a root without one is shown whole.
		name := filepath.Base(filepath.Clean(root))
		if root == "" || name == "." || name == ".." || name == "/" || name == string(filepath.Separator) {
			name = root
		}
		names[i] = name
	}
	return strings.Join(names, ", ")
}

// VerdictView is a verdict as a surface renders it.
type VerdictView struct {
	Kind VerdictKind `json:"kind"`
	// Text is the findings, or the failure's reason. Empty for a clean
	// verdict, which resolves itself and is never on screen.
	Text string `json:"text"`
	// Words is a failure's reason in pieces. Never sent.
	Words *l10n.Message `json:"-"`
	// Allowed is legacy resolution data retained for terminal handoff
	// compatibility.
	Allowed []core.Resolution `json:"allowed"`
}

func (v VerdictView) MarshalJSON() ([]byte, error) {
	type plain VerdictView
	return DaemonMarshalStruct(plain(v))
}

func (v *VerdictView) UnmarshalJSON(data []byte) error {
	type plain VerdictView
	return DaemonDecodeStruct(data, (*plain)(v), true)
}

type VerdictKind string

const (
	VerdictKindClean    VerdictKind = "clean"
	VerdictKindFindings VerdictKind = "findings"
	VerdictKindFailed   VerdictKind = "failed"
)

func (k *VerdictKind) UnmarshalText(text []byte) error {
	switch value := VerdictKind(text); value {
	case VerdictKindClean, VerdictKindFindings, VerdictKindFailed:
		*k = value
		return nil
	}
	return DaemonUnknownVariant(string(text), []string{"clean", "findings", "failed"})
}
