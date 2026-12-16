package core

// ActivityFeed is immutable once published. Entries are oldest first.
type ActivityFeed struct {
	Incarnation    string              `json:"incarnation"`
	Revision       uint64              `json:"revision"`
	ReadThroughSeq uint64              `json:"read_through_seq"`
	HighWaterSeq   uint64              `json:"high_water_seq"`
	Entries        []ActivityFeedEntry `json:"entries"`
}

type ActivityKind string

const (
	ActivityDecision     ActivityKind = "decision"
	ActivityCompletion   ActivityKind = "completion"
	ActivityForm         ActivityKind = "form"
	ActivityWorkComplete ActivityKind = "work_complete"
	ActivityFailure      ActivityKind = "failure"
)

// Only completions outlive their source. Retain their transcript selector,
// never the text of a reply or an interactive request.
type ActivityFeedEntry struct {
	Seq         uint64                  `json:"seq"`
	Kind        ActivityKind            `json:"kind"`
	SessionID   string                  `json:"session_id"`
	CreatedAtMs int64                   `json:"created_at_ms"`
	DecisionID  string                  `json:"decision_id,omitempty"`
	Completion  *NotificationStackEntry `json:"completion,omitempty"`
	Holder      string                  `json:"holder,omitempty"`
	RequestID   string                  `json:"request_id,omitempty"`
	Native      bool                    `json:"native,omitempty"`
	// Form text is hydrated from the current request, never written to SQLite.
	FormMessage      *string          `json:"form_message,omitempty"`
	EpisodeID        string           `json:"episode_id,omitempty"`
	FailureGen       uint64           `json:"failure_gen,omitempty"`
	FailureAttention SessionAttention `json:"failure_attention,omitempty"`
}
