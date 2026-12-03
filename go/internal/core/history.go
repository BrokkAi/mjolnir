// Port of mj-core/src/history.rs.
//
// Read-only session-history requests shared by worker and controller.

package core

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"
)

const QueryTimeout = 60 * time.Second
const MaxPending = 8
const MaxResponseBytes = 1024 * 1024

func PageDefault() int { return 20 }
func TextDefault() int { return 16_000 }

// HistoryQuery is one history tool call, adjacently tagged as
// {"tool": ..., "arguments": {...}} with unknown fields denied. Decode with
// DecodeHistoryQuery.
type HistoryQuery interface {
	isHistoryQuery()
	// Validate checks the query's arguments.
	Validate() error
}

// HistoryQuerySearchHistory is the unified cross-session and scoped search.
// Needs relay protocol RelaySearchHistoryProtocol.
type HistoryQuerySearchHistory struct {
	Query      string    `json:"query"`
	SessionIDs *[]string `json:"session_ids" serde:"default"`
	// SessionID is the unadvertised singular alias for blind callers;
	// unioned with SessionIDs.
	SessionID       *string `json:"session_id" serde:"default"`
	Role            *string `json:"role" serde:"default"`
	Order           *string `json:"order" serde:"default"`
	Limit           int     `json:"limit" serde:"default"`
	ContextMessages int     `json:"context_messages" serde:"default"`
	MaxChars        int     `json:"max_chars" serde:"default"`
	Cursor          *string `json:"cursor" serde:"default"`
}

// HistoryQuerySearchSessions is retained for resumed transcripts and older
// workers. Delete this variant, HistoryQuerySearchSession, and
// transcript_grep's grep_session once MinimumWorkerProtocol >
// RelaySearchHistoryProtocol.
type HistoryQuerySearchSessions struct {
	Query string `json:"query"`
	Limit int    `json:"limit" serde:"default"`
}

type HistoryQueryGetSessionBrief struct {
	SessionID string `json:"session_id"`
	MaxChars  int    `json:"max_chars" serde:"default"`
}

// HistoryQuerySearchSession is retained for resumed transcripts and older
// workers; see HistoryQuerySearchSessions.
type HistoryQuerySearchSession struct {
	SessionID string `json:"session_id"`
	Query     string `json:"query"`
	Start     int    `json:"start" serde:"default"`
	Context   int    `json:"context" serde:"default"`
	Limit     int    `json:"limit" serde:"default"`
	MaxChars  int    `json:"max_chars" serde:"default"`
}

type HistoryQueryReadSession struct {
	SessionID string  `json:"session_id"`
	Start     int     `json:"start" serde:"default"`
	Offset    int     `json:"offset" serde:"default"`
	Role      *string `json:"role"`
	Limit     int     `json:"limit" serde:"default"`
	MaxChars  int     `json:"max_chars" serde:"default"`
}

func (HistoryQuerySearchHistory) isHistoryQuery()   {}
func (HistoryQuerySearchSessions) isHistoryQuery()  {}
func (HistoryQueryGetSessionBrief) isHistoryQuery() {}
func (HistoryQuerySearchSession) isHistoryQuery()   {}
func (HistoryQueryReadSession) isHistoryQuery()     {}

func (q HistoryQuerySearchHistory) MarshalJSON() ([]byte, error) {
	type plain HistoryQuerySearchHistory
	return transcriptMarshalAdjacent("tool", "search_history", "arguments", plain(q))
}

func (q HistoryQuerySearchSessions) MarshalJSON() ([]byte, error) {
	type plain HistoryQuerySearchSessions
	return transcriptMarshalAdjacent("tool", "search_sessions", "arguments", plain(q))
}

func (q HistoryQueryGetSessionBrief) MarshalJSON() ([]byte, error) {
	type plain HistoryQueryGetSessionBrief
	return transcriptMarshalAdjacent("tool", "get_session_brief", "arguments", plain(q))
}

func (q HistoryQuerySearchSession) MarshalJSON() ([]byte, error) {
	type plain HistoryQuerySearchSession
	return transcriptMarshalAdjacent("tool", "search_session", "arguments", plain(q))
}

func (q HistoryQueryReadSession) MarshalJSON() ([]byte, error) {
	type plain HistoryQueryReadSession
	return transcriptMarshalAdjacent("tool", "read_session", "arguments", plain(q))
}

// DecodeHistoryQuery reads a HistoryQuery, filling serde's defaults for
// absent arguments.
func DecodeHistoryQuery(data []byte) (HistoryQuery, error) {
	var outer struct {
		Tool      string          `json:"tool"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := transcriptStrictDecode(data, &outer, true); err != nil {
		return nil, err
	}
	var err error
	switch outer.Tool {
	case "search_history":
		type plain HistoryQuerySearchHistory
		v := plain{Limit: PageDefault(), MaxChars: TextDefault()}
		err = transcriptStrictDecode(outer.Arguments, &v, true)
		return HistoryQuerySearchHistory(v), err
	case "search_sessions":
		type plain HistoryQuerySearchSessions
		v := plain{Limit: PageDefault()}
		err = transcriptStrictDecode(outer.Arguments, &v, true)
		return HistoryQuerySearchSessions(v), err
	case "get_session_brief":
		type plain HistoryQueryGetSessionBrief
		v := plain{MaxChars: TextDefault()}
		err = transcriptStrictDecode(outer.Arguments, &v, true)
		return HistoryQueryGetSessionBrief(v), err
	case "search_session":
		type plain HistoryQuerySearchSession
		v := plain{Limit: PageDefault(), MaxChars: TextDefault()}
		err = transcriptStrictDecode(outer.Arguments, &v, true)
		return HistoryQuerySearchSession(v), err
	case "read_session":
		type plain HistoryQueryReadSession
		v := plain{Limit: PageDefault(), MaxChars: TextDefault()}
		err = transcriptStrictDecode(outer.Arguments, &v, true)
		return HistoryQueryReadSession(v), err
	}
	return nil, transcriptUnknownVariant(outer.Tool, "search_history", "search_sessions", "get_session_brief",
		"search_session", "read_session")
}

func historyValidateQuery(query string) error {
	if strings.TrimSpace(query) == "" || len(query) > 4096 {
		return errors.New("query must contain 1–4096 bytes")
	}
	return nil
}

// MergedSearchHistorySessionIDs is the deduplicated union of sessionIDs and
// the singular sessionID alias, preserving order with sessionIDs first.
func MergedSearchHistorySessionIDs(sessionIDs []string, sessionID *string) []string {
	merged := []string{}
	ids := append([]string(nil), sessionIDs...)
	if sessionID != nil {
		ids = append(ids, *sessionID)
	}
	for _, id := range ids {
		if !slices.Contains(merged, id) {
			merged = append(merged, id)
		}
	}
	return merged
}

func (q HistoryQuerySearchHistory) Validate() error {
	if err := historyValidateQuery(q.Query); err != nil {
		return err
	}
	if q.Role != nil && *q.Role != "user" && *q.Role != "assistant" && *q.Role != "tool" {
		return errors.New("role must be user, assistant, or tool")
	}
	if q.Order != nil && *q.Order != "newest" && *q.Order != "oldest" {
		return errors.New("order must be newest or oldest")
	}
	var sessionIDs []string
	if q.SessionIDs != nil {
		sessionIDs = *q.SessionIDs
	}
	ids := MergedSearchHistorySessionIDs(sessionIDs, q.SessionID)
	if len(ids) > 50 {
		return errors.New("session_ids accepts at most 50 sessions")
	}
	for _, id := range ids {
		if strings.TrimSpace(id) == "" || len(id) > 256 {
			return errors.New("each session id must contain 1–256 bytes")
		}
	}
	return nil
}

func (q HistoryQuerySearchSessions) Validate() error {
	return historyValidateQuery(q.Query)
}

func (q HistoryQueryGetSessionBrief) Validate() error { return nil }

func (q HistoryQuerySearchSession) Validate() error {
	return historyValidateQuery(q.Query)
}

func (q HistoryQueryReadSession) Validate() error {
	if q.Role != nil && *q.Role != "user" && *q.Role != "assistant" && *q.Role != "tool" {
		return errors.New("role must be user, assistant, or tool")
	}
	return nil
}

// HistoryRequest is one queued history query. Unknown members are
// accepted: older workers still send "blame": null on surviving history
// requests.
type HistoryRequest struct {
	RequestID string       `json:"request_id"`
	Query     HistoryQuery `json:"query"`
}

func (r *HistoryRequest) UnmarshalJSON(data []byte) error {
	var v struct {
		RequestID string          `json:"request_id"`
		Query     json.RawMessage `json:"query"`
	}
	if err := transcriptStrictDecode(data, &v, false); err != nil {
		return err
	}
	query, err := DecodeHistoryQuery(v.Query)
	if err != nil {
		return err
	}
	*r = HistoryRequest{RequestID: v.RequestID, Query: query}
	return nil
}

type HistoryResult struct {
	RequestID string          `json:"request_id"`
	Value     json.RawMessage `json:"value"`
	IsError   bool            `json:"is_error"`
}

func (r *HistoryResult) UnmarshalJSON(data []byte) error {
	type plain HistoryResult
	return transcriptStrictDecode(data, (*plain)(r), true)
}

func HistoryResultFailed(requestID string, err error) HistoryResult {
	value, _ := transcriptMarshalMembers([]transcriptMember{{"error", err.Error()}})
	return HistoryResult{RequestID: requestID, Value: value, IsError: true}
}
