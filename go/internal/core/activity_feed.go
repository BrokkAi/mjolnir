package core

import (
	"iter"

	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// ActivityFeed is immutable once published. Entries are oldest first.
type ActivityFeed struct {
	Incarnation    string              `json:"incarnation"`
	Revision       uint64              `json:"revision"`
	ReadThroughSeq uint64              `json:"read_through_seq"`
	HighWaterSeq   uint64              `json:"high_water_seq"`
	Entries        []ActivityFeedEntry `json:"entries"`
	// Answers remain in Decisions until individually dismissed, even after
	// their Activity entries fall outside the recent history window.
	Answers []ActivityFeedEntry `json:"answers,omitempty"`
}

// References includes the selectors authorized by either tab. An answer
// can occur in both.
func (f *ActivityFeed) References() iter.Seq[ActivityFeedEntry] {
	return func(yield func(ActivityFeedEntry) bool) {
		for _, items := range [][]ActivityFeedEntry{f.Entries, f.Answers} {
			for _, item := range items {
				if !yield(item) {
					return
				}
			}
		}
	}
}

type ActivityKind string

const (
	ActivityResponse     ActivityKind = "response"
	ActivityDecision     ActivityKind = "decision"
	ActivityCompletion   ActivityKind = "completion"
	ActivityForm         ActivityKind = "form"
	ActivityWorkComplete ActivityKind = "work_complete"
	ActivityFailure      ActivityKind = "failure"
	ActivityLaunch       ActivityKind = "launch"
)

// ActivityResponseContent is a read-only receipt for an answered Decision Card.
type ActivityResponseContent struct {
	Choice    string `json:"choice,omitempty"`
	Note      string `json:"note,omitempty"`
	Dismissed bool   `json:"dismissed,omitempty"`
}

// Completions keep a transcript selector. A live form carries its prompt
// so it stays readable while the worker reconnects after a restart.
type ActivityFeedEntry struct {
	OccurrenceSeq     uint64                   `json:"occurrence_seq,omitempty"`
	ReplyID           string                   `json:"reply_id,omitempty"`
	AnswerDismissed   bool                     `json:"answer_dismissed,omitempty"`
	Seq               uint64                   `json:"seq"`
	Kind              ActivityKind             `json:"kind"`
	SessionID         string                   `json:"session_id"`
	CreatedAtMs       int64                    `json:"created_at_ms"`
	Historical        bool                     `json:"historical,omitempty"`
	ReviewCheckin     bool                     `json:"review_checkin,omitempty"`
	LaunchWorkspaceID string                   `json:"launch_workspace_id,omitempty"`
	LaunchID          string                   `json:"launch_id,omitempty"`
	Headline          string                   `json:"headline,omitempty"`
	Response          *ActivityResponseContent `json:"response,omitempty"`
	DecisionID        string                   `json:"decision_id,omitempty"`
	Completion        *NotificationStackEntry  `json:"completion,omitempty"`
	Holder            string                   `json:"holder,omitempty"`
	RequestID         string                   `json:"request_id,omitempty"`
	Native            bool                     `json:"native,omitempty"`
	FormMessage       *string                  `json:"form_message,omitempty"`
	// FormWords is FormMessage in pieces, when it is a sentence of ours.
	FormWords        *l10n.Message    `json:"form_words,omitempty"`
	EpisodeID        string           `json:"episode_id,omitempty"`
	FailureGen       uint64           `json:"failure_gen,omitempty"`
	FailureAttention SessionAttention `json:"failure_attention,omitempty"`
}

// ExemptFromMute reports whether this entry stays visible in Priority even
// when its session has notifications muted.
func (e ActivityFeedEntry) ExemptFromMute() bool {
	return e.Kind == ActivityDecision || e.Kind == ActivityResponse || e.Kind == ActivityForm
}
