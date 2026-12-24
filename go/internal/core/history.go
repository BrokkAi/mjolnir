// Port of mj-core/src/history.rs.
//
// Read-only session-history requests shared by worker and controller.

package core

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/serdejson"
)

const QueryTimeout = 60 * time.Second
const MaxPending = 8
const MaxResponseBytes = 1024 * 1024

// SelfSessionAlias is the caller-relative session spelling accepted by
// search_history and read_session.
const SelfSessionAlias = "self"

func IsSelfAlias(id string) bool { return id == SelfSessionAlias }

func PageDefault() uint64 { return 20 }
func TextDefault() uint64 { return 16_000 }

// HistoryQuery is one history tool call, adjacently tagged as
// {"tool": ..., "arguments": {...}} with unknown fields denied. Decode with
// DecodeHistoryQuery.
//
//sumtype:decl
type HistoryQuery interface {
	isHistoryQuery()
	// Validate checks the query's arguments.
	Validate() error
}

// HistoryQuerySearchHistory is the unified cross-session and scoped search.
// Needs relay protocol RelaySearchHistoryProtocol.
type HistoryQuerySearchHistory struct {
	Query       string    `json:"query" serde:"default"`
	IncludeSelf bool      `json:"include_self,omitempty" serde:"default"`
	SessionIDs  *[]string `json:"session_ids" serde:"default"`
	// SessionID is the unadvertised singular alias for blind callers;
	// unioned with SessionIDs.
	SessionID       *string `json:"session_id" serde:"default"`
	Project         *string `json:"project,omitempty" serde:"default"`
	Since           *string `json:"since,omitempty" serde:"default"`
	Until           *string `json:"until,omitempty" serde:"default"`
	Role            *string `json:"role" serde:"default"`
	Order           *string `json:"order" serde:"default"`
	Limit           uint64  `json:"limit" serde:"default"`
	ContextMessages uint64  `json:"context_messages" serde:"default"`
	MaxChars        uint64  `json:"max_chars" serde:"default"`
	Cursor          *string `json:"cursor" serde:"default"`
}

// HistoryQuerySearchSessions is retained for resumed transcripts and older
// workers. Delete this variant, HistoryQuerySearchSession, and
// transcript_grep's grep_session once MinimumWorkerProtocol >
// RelaySearchHistoryProtocol.
type HistoryQuerySearchSessions struct {
	Query string `json:"query"`
	Limit uint64 `json:"limit" serde:"default"`
}

// HistoryQueryGetSessionBrief is no longer advertised by mj-memory, but
// older active workers can still send it inside HistoryRequests, where
// deny_unknown_fields would fail the entire poll if it were deleted. Delete
// once RelayMinProtocolVersion >= RelayReadSessionV2Protocol (the floor is
// currently 1, so this is effectively permanent).
type HistoryQueryGetSessionBrief struct {
	SessionID string `json:"session_id"`
	MaxChars  uint64 `json:"max_chars" serde:"default"`
}

// HistoryQuerySearchSession is retained for resumed transcripts and older
// workers; see HistoryQuerySearchSessions.
type HistoryQuerySearchSession struct {
	SessionID string `json:"session_id"`
	Query     string `json:"query"`
	Start     uint64 `json:"start" serde:"default"`
	Context   uint64 `json:"context" serde:"default"`
	Limit     uint64 `json:"limit" serde:"default"`
	MaxChars  uint64 `json:"max_chars" serde:"default"`
}

// HistoryQueryReadSession: Tail, Before, MaxMessageChars, role "dialogue"
// and "self" need RelayReadSessionV2Protocol; the new fields are omitted
// from the wire when unset so plain reads still reach older controllers.
type HistoryQueryReadSession struct {
	SessionID string  `json:"session_id"`
	Start     uint64  `json:"start" serde:"default"`
	Offset    uint64  `json:"offset" serde:"default"`
	Role      *string `json:"role"`
	Limit     uint64  `json:"limit" serde:"default"`
	MaxChars  uint64  `json:"max_chars" serde:"default"`
	// Tail reads the last page, chronologically.
	Tail bool `json:"tail,omitempty" serde:"default"`
	// Before reads the page that ends before this message index
	// (exclusive).
	Before *uint64 `json:"before,omitempty" serde:"default"`
	// MaxMessageChars is a per-message character cap; zero means no cap.
	MaxMessageChars *uint64 `json:"max_message_chars,omitempty" serde:"default"`
	SliceBegin      *int64  `json:"slice_begin,omitempty" serde:"default"`
	SliceEnd        *int64  `json:"slice_end,omitempty" serde:"default"`
	Aggregate       bool    `json:"aggregate,omitempty" serde:"default"`
	limitExplicit   bool
	modernRead      bool
}

type HistoryQueryQueryActions struct {
	ActionID      *string   `json:"action_id,omitempty" serde:"default"`
	SessionID     *string   `json:"session_id,omitempty" serde:"default"`
	SessionIDs    *[]string `json:"session_ids,omitempty" serde:"default"`
	Project       *string   `json:"project,omitempty" serde:"default"`
	Tool          *string   `json:"tool,omitempty" serde:"default"`
	Command       *string   `json:"command,omitempty" serde:"default"`
	Search        *string   `json:"search,omitempty" serde:"default"`
	FailedOnly    bool      `json:"failed_only,omitempty" serde:"default"`
	ExitCode      *int64    `json:"exit_code,omitempty" serde:"default"`
	MinDurationMs *int64    `json:"min_duration_ms,omitempty" serde:"default"`
	Since         *string   `json:"since,omitempty" serde:"default"`
	Until         *string   `json:"until,omitempty" serde:"default"`
	SummaryOnly   bool      `json:"summary_only,omitempty" serde:"default"`
	IncludeInput  bool      `json:"include_input,omitempty" serde:"default"`
	IncludeOutput bool      `json:"include_output,omitempty" serde:"default"`
	OutputLimit   *uint64   `json:"output_limit,omitempty" serde:"default"`
	Limit         uint64    `json:"limit" serde:"default"`
	Cursor        *string   `json:"cursor,omitempty" serde:"default"`
}

func (HistoryQueryQueryActions) isHistoryQuery()    {}
func (HistoryQuerySearchHistory) isHistoryQuery()   {}
func (HistoryQuerySearchSessions) isHistoryQuery()  {}
func (HistoryQueryGetSessionBrief) isHistoryQuery() {}
func (HistoryQuerySearchSession) isHistoryQuery()   {}
func (HistoryQueryReadSession) isHistoryQuery()     {}

// HistoryQueryToolName is the MCP tool name that produced query. Refusals
// name it so the model can connect the answer to its call.
func HistoryQueryToolName(query HistoryQuery) string {
	switch query.(type) {
	case HistoryQuerySummarizeActions:
		return "summarize_actions"
	case HistoryQueryListActions:
		return "list_actions"
	case HistoryQueryListSessions:
		return "list_sessions"
	case HistoryQueryQueryActions:
		return "query_actions"
	case HistoryQuerySearchHistory:
		return "search_history"
	case HistoryQuerySearchSessions:
		return "search_sessions"
	case HistoryQueryGetSessionBrief:
		return "get_session_brief"
	case HistoryQuerySearchSession:
		return "search_session"
	case HistoryQueryReadSession:
		return "read_session"
	}
	panic(fmt.Sprintf("unknown history query %T", query))
}

func (q HistoryQueryQueryActions) MarshalJSON() ([]byte, error) {
	type plain HistoryQueryQueryActions
	return transcriptMarshalAdjacent("tool", "query_actions", "arguments", plain(q))
}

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

func (q HistoryQueryReadSession) legacyReadArguments() bool {
	if q.Start > 0 || q.Before != nil || q.limitExplicit {
		return true
	}
	return q.Limit > 0 && (!q.modernRead || q.Limit != PageDefault())
}

// MarshalArgumentsJSON writes only read_session arguments, preserving legacy
// paging fields while omitting defaults for modern reads.
func (q HistoryQueryReadSession) MarshalArgumentsJSON() (json.RawMessage, error) {
	type plain HistoryQueryReadSession
	var arguments any = struct {
		plain
		Start *uint64 `json:"start,omitempty"`
		Limit *uint64 `json:"limit,omitempty"`
	}{plain: plain(q)}
	if q.legacyReadArguments() {
		if q.Limit == 0 && !q.limitExplicit && (q.Start > 0 || q.Before != nil) {
			// Legacy paging defaults an omitted limit; explicit limit:0 stays zero.
			q.Limit = PageDefault()
		}
		arguments = plain(q)
	}
	encoded, err := SerdeJSON(arguments)
	return json.RawMessage(encoded), err
}

func (q HistoryQueryReadSession) MarshalJSON() ([]byte, error) {
	arguments, err := q.MarshalArgumentsJSON()
	if err != nil {
		return nil, err
	}
	return transcriptMarshalAdjacent("tool", "read_session", "arguments", arguments)
}

// DecodeHistoryQuery reads a HistoryQuery, filling serde's defaults for
// absent arguments.
func DecodeHistoryQuery(data []byte) (HistoryQuery, error) {
	var outer struct {
		Tool      string          `json:"tool"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := historyStrictDecode(data, &outer, true); err != nil {
		return nil, err
	}
	var err error
	switch outer.Tool {
	case "summarize_actions":
		v := HistoryQuerySummarizeActions{Limit: 20}
		err = historyStrictDecode(outer.Arguments, &v, true)
		if err == nil {
			err = historyRejectNullIDs(outer.Arguments)
		}
		return v, err
	case "list_actions":
		v := HistoryQueryListActions{Limit: 50, MaxChars: TextDefault()}
		err = historyStrictDecode(outer.Arguments, &v, true)
		if err == nil {
			err = historyRejectNullIDs(outer.Arguments)
		}
		return v, err
	case "list_sessions":
		v := HistoryQueryListSessions{Limit: 20}
		err = historyStrictDecode(outer.Arguments, &v, true)
		if err == nil {
			err = historyRejectNullIDs(outer.Arguments)
		}
		return v, err
	case "query_actions":
		type plain HistoryQueryQueryActions
		v := plain{Limit: 50}
		err = historyStrictDecode(outer.Arguments, &v, true)
		if err == nil {
			err = historyRejectNullIDs(outer.Arguments)
		}
		return HistoryQueryQueryActions(v), err
	case "search_history":
		type plain HistoryQuerySearchHistory
		v := plain{Limit: PageDefault(), MaxChars: TextDefault()}
		err = historyStrictDecode(outer.Arguments, &v, true)
		if err == nil {
			err = historyRejectNullIDs(outer.Arguments)
		}
		return HistoryQuerySearchHistory(v), err
	case "search_sessions":
		type plain HistoryQuerySearchSessions
		v := plain{Limit: PageDefault()}
		err = historyStrictDecode(outer.Arguments, &v, true)
		return HistoryQuerySearchSessions(v), err
	case "get_session_brief":
		type plain HistoryQueryGetSessionBrief
		v := plain{MaxChars: TextDefault()}
		err = historyStrictDecode(outer.Arguments, &v, true)
		return HistoryQueryGetSessionBrief(v), err
	case "search_session":
		type plain HistoryQuerySearchSession
		v := plain{Limit: PageDefault(), MaxChars: TextDefault()}
		err = historyStrictDecode(outer.Arguments, &v, true)
		return HistoryQuerySearchSession(v), err
	case "read_session":
		type plain HistoryQueryReadSession
		v := plain{Limit: PageDefault(), MaxChars: TextDefault()}
		err = historyStrictDecode(outer.Arguments, &v, true)
		if err == nil {
			var members map[string]json.RawMessage
			err = json.Unmarshal(outer.Arguments, &members)
			_, v.limitExplicit = members["limit"]
			v.modernRead = true
			for _, key := range []string{"start", "before", "limit"} {
				if _, present := members[key]; present {
					v.modernRead = false
				}
			}
		}
		return HistoryQueryReadSession(v), err
	}
	return nil, transcriptUnknownVariant(outer.Tool, "list_sessions", "list_actions", "summarize_actions", "search_history", "search_sessions", "get_session_brief",
		"search_session", "read_session", "query_actions")
}

// historyStrictDecode is transcriptStrictDecode with what serde also
// refuses in a derived struct: a field given twice ("duplicate field") and
// null for a field that is not an Option (a pointer here). A Go worker
// queues what it decodes from agent arguments and a Rust daemon decodes
// the whole reply, so a query serde would refuse must not get that far.
func historyStrictDecode(data []byte, v any, deny bool, extraKnown ...string) error {
	t := reflect.TypeOf(v)
	known, _ := transcriptFields(t)
	repeated := repeatedFieldCheck(known)
	members, isObject, err := serdejson.ReadObject(data, func(name string) error {
		if deny && !slices.Contains(known, name) && !slices.Contains(extraKnown, name) {
			return serdejson.Unknown(name, known)
		}
		return repeated(name)
	})
	if err != nil {
		return err
	}
	if !isObject {
		return transcriptStrictDecode(data, v, deny, extraKnown...) // words the refusal
	}
	if err := serdejson.CheckMembers(members, t, serdejson.Options{RejectNull: true}); err != nil {
		return err
	}
	if !deny {
		data, err = serdeExactMembers(data, members, slices.Concat(known, extraKnown))
		if err != nil {
			return err
		}
	}
	return json.Unmarshal(data, v)
}

// repeatedFieldCheck returns a function that refuses the second sighting of
// a name in known, the struct's fields, as serde's derived Deserialize does;
// a repeated member it ignores is not an error.
func repeatedFieldCheck(known []string) func(name string) error {
	seen := map[string]bool{}
	return func(name string) error {
		if !slices.Contains(known, name) {
			return nil
		}
		if seen[name] {
			return fmt.Errorf("duplicate field `%s`", name)
		}
		seen[name] = true
		return nil
	}
}

// serdeExactMembers is data without the members encoding/json would take for
// a field of another case: serde matches a member to its field by exact name
// and ignores any other, so `{"MODEL_NAME":"x"}` leaves a `model_name` field
// unset. members are data's members. data is returned as it is when no member
// differs from a field name only by case (nor is a repeated one dropped), and
// when data is not an object, which the decode that follows refuses.
func serdeExactMembers(data []byte, members map[string]json.RawMessage, known []string) ([]byte, error) {
	if trimmed := bytes.TrimSpace(data); len(trimmed) == 0 || trimmed[0] != '{' {
		return data, nil
	}
	misrouted := false
	exact := make(map[string]json.RawMessage, len(members))
	for name, value := range members {
		if slices.Contains(known, name) {
			exact[name] = value
			continue
		}
		for _, field := range known {
			if strings.EqualFold(name, field) {
				misrouted = true
			}
		}
	}
	if !misrouted {
		return data, nil
	}
	return json.Marshal(exact)
}

// SerdeDecodeStruct decodes a JSON object into the struct v points at as
// serde's derived Deserialize does: a field that is neither a pointer, nor
// tagged omitempty, nor tagged `serde:"default"` is required; a field given
// twice and null for a field that is not a pointer are refused; and with
// denyUnknown, so is a member the struct does not declare.
func SerdeDecodeStruct(data []byte, v any, denyUnknown bool) error {
	return historyStrictDecode(data, v, denyUnknown)
}

// serdeObjectMembers reads the members of a JSON object, failing on a
// repeated name in known, the struct's fields. A value that is not an object
// is left to the decode that follows.
func serdeObjectMembers(data []byte, known []string) (map[string]json.RawMessage, error) {
	members, isObject, err := serdejson.ReadObject(data, repeatedFieldCheck(known))
	if err != nil {
		return nil, err
	}
	if !isObject {
		return map[string]json.RawMessage{}, nil
	}
	return members, nil
}

// historyRejectNullIDs refuses a null element of session_ids, which
// serde cannot read into a String.
func historyRejectNullIDs(arguments json.RawMessage) error {
	var members struct {
		ActionIDs  []json.RawMessage `json:"action_ids"`
		SessionIDs []json.RawMessage `json:"session_ids"`
	}
	if err := json.Unmarshal(arguments, &members); err != nil {
		return err
	}
	for _, element := range append(members.SessionIDs, members.ActionIDs...) {
		if string(bytes.TrimSpace(element)) == "null" {
			return errors.New("invalid type: null, expected a string")
		}
	}
	return nil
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
	query := strings.TrimSpace(q.Query)
	if query == "" && (q.ContextMessages > 0 || q.Role != nil) {
		return errors.New("listing cannot combine role or context_messages")
	}
	if len(query) > 4096 {
		return errors.New("query must contain at most 4096 bytes")
	}
	if err := historyValidateBounds(q.Since, q.Until); err != nil {
		return err
	}
	if q.Role != nil {
		if err := historyEnsureRole(*q.Role); err != nil {
			return err
		}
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

func historyValidateBounds(since, until *string) error {
	var lower, upper time.Time
	var err error
	if since != nil {
		lower, err = ParseHistoryTimeBound(*since, false)
		if err != nil {
			return err
		}
	}
	if until != nil {
		upper, err = ParseHistoryTimeBound(*until, true)
		if err != nil {
			return err
		}
	}
	if since != nil && until != nil && lower.After(upper) {
		return errors.New("since must not be after until")
	}
	return nil
}

func (q HistoryQueryQueryActions) Validate() error {
	if q.ActionID != nil {
		if strings.TrimSpace(*q.ActionID) == "" {
			return errors.New("action_id must not be empty")
		}
		if q.SessionID != nil || q.SessionIDs != nil || q.Project != nil || q.Tool != nil || q.Command != nil || q.Search != nil || q.FailedOnly || q.ExitCode != nil || q.MinDurationMs != nil || q.Since != nil || q.Until != nil || q.SummaryOnly || q.Cursor != nil {
			return errors.New("action_id cannot be combined with list filters")
		}
		if q.OutputLimit != nil && (!q.IncludeOutput && !q.IncludeInput || *q.OutputLimit < 1 || *q.OutputLimit > 262144) {
			return errors.New("output_limit requires include_input or include_output and must be 1–262144")
		}
		return nil
	}
	if q.IncludeInput || q.IncludeOutput || q.OutputLimit != nil {
		return errors.New("detail options require action_id")
	}
	if q.MinDurationMs != nil && *q.MinDurationMs < 0 {
		return errors.New("min_duration_ms must be nonnegative")
	}
	if q.SessionIDs != nil && len(*q.SessionIDs) == 0 {
		return RefusalUnusablef("session_ids must not be empty")
	}
	var ids []string
	if q.SessionIDs != nil {
		ids = *q.SessionIDs
	}
	ids = MergedSearchHistorySessionIDs(ids, q.SessionID)
	if len(ids) > 50 {
		return errors.New("session_ids accepts at most 50 sessions")
	}
	for _, id := range ids {
		if strings.TrimSpace(id) == "" || len(id) > 256 {
			return errors.New("each session id must contain 1–256 bytes")
		}
	}
	if q.Limit < 1 || q.Limit > 100 {
		return errors.New("limit must be 1–100")
	}
	return historyValidateBounds(q.Since, q.Until)
}

// DefaultReadSlice distinguishes omitted bounds from explicit legacy paging.
func (q HistoryQueryReadSession) DefaultReadSlice() bool {
	return q.modernRead && q.SliceBegin == nil && q.SliceEnd == nil && !q.Aggregate
}

func (q HistoryQueryReadSession) Validate() error {
	return q.validateRead(false)
}

// ValidateHistoryRequest checks decoded values for the originating worker's
// protocol. Public API decoders check field presence before calling it.
func ValidateHistoryRequest(query HistoryQuery, peerProtocol uint32) error {
	err := validateHistoryRequest(query, peerProtocol)
	if err == nil {
		return nil
	}
	if _, ok := RefusalOf(err); ok {
		return err
	}
	return RefusalUnusable(err.Error())
}

func validateHistoryRequest(query HistoryQuery, peerProtocol uint32) error {
	modern := peerProtocol >= RelayHistoryV4Protocol
	switch q := query.(type) {
	case HistoryQuerySearchHistory:
		if !modern {
			if q.IncludeSelf || q.Role != nil && *q.Role == "event" {
				return errors.New("include_self and the event role require history v4")
			}
			break
		}
		if err := validateHistoryProject(q.Project); err != nil {
			return err
		}
		if err := historyValidateQuery(q.Query); err != nil {
			return err
		}
		if q.SessionIDs != nil && len(*q.SessionIDs) == 0 {
			return RefusalUnusablef("session_ids must not be empty")
		}
		if q.Limit < 1 || q.Limit > 50 || q.ContextMessages > 5 {
			return RefusalUnusablef("limit must be 1–50 and context_messages 0–5")
		}
		if q.MaxChars < 1 || q.MaxChars > 64000 {
			return RefusalUnusablef("max_chars must be 1–64000")
		}
	case HistoryQueryReadSession:
		if q.Role != nil && *q.Role == "event" && (!modern || q.legacyReadArguments()) {
			return errors.New("the event role requires a history v4 slice")
		}
		if !modern {
			// Older workers can serialize defaults alongside slice bounds.
			return q.validateRead(true)
		}
		if strings.TrimSpace(q.SessionID) == "" {
			return RefusalUnusablef("session_id must not be blank")
		}
		if q.MaxChars < 1 || q.MaxChars > 64000 || q.MaxMessageChars != nil && *q.MaxMessageChars > 64000 {
			return RefusalUnusablef("max_chars must be 1–64000 and max_message_chars 0–64000")
		}
	case HistoryQueryListSessions, HistoryQueryListActions, HistoryQuerySummarizeActions:
		if !modern {
			return errors.New("this history tool requires history v4")
		}
	case HistoryQueryQueryActions:
		if modern {
			if err := validateHistoryProject(q.Project); err != nil {
				return err
			}
		}
	case HistoryQuerySearchSessions, HistoryQuerySearchSession, HistoryQueryGetSessionBrief:
		// Resumed transcripts still use the original wire contract.
	}
	return query.Validate()
}

func (q HistoryQueryReadSession) validateRead(legacyPeer bool) error {
	slice := q.SliceBegin != nil || q.SliceEnd != nil
	customLimit := q.limitExplicit && q.Limit != PageDefault()
	if slice && (q.Start != 0 || q.Before != nil || customLimit || !legacyPeer && q.legacyReadArguments()) {
		return errors.New("slice cannot be combined with start, before or limit")
	}
	if q.Aggregate && q.Role != nil {
		return errors.New("aggregate cannot be combined with role")
	}
	if q.Aggregate && (q.Start != 0 || q.Offset != 0 || q.Tail || q.Before != nil || q.MaxMessageChars != nil || customLimit) {
		return errors.New("aggregate cannot be combined with paging options")
	}
	if q.Role != nil {
		if err := historyEnsureRole(*q.Role); err != nil {
			return err
		}
	}
	if q.Tail || q.Before != nil {
		if q.Start != 0 {
			return errors.New("tail/before cannot be combined with start")
		}
		if q.Offset != 0 {
			return errors.New("tail/before cannot be combined with offset")
		}
	}
	return nil
}

// HistoryQueryProtocolRequirement is the lowest relay protocol that
// understands query, and the feature name to report when the connected
// controller is older. The controller gate and the worker's local failure
// both ask here.
func HistoryQueryProtocolRequirement(query HistoryQuery) (uint32, string) {
	switch query := query.(type) {
	case HistoryQueryListSessions, HistoryQueryListActions, HistoryQuerySummarizeActions:
		return RelayHistoryV4Protocol, HistoryQueryToolName(query)
	case HistoryQueryQueryActions:
		return RelayHistoryV3Protocol, "query_actions"
	case HistoryQuerySearchHistory:
		if query.IncludeSelf || query.Role != nil && (*query.Role == "event" || *query.Role == "tool") {
			return RelayHistoryV4Protocol, "search_history v4"
		}
		if strings.TrimSpace(query.Query) == "" || query.Project != nil || query.Since != nil || query.Until != nil {
			return RelayHistoryV3Protocol, "search_history v3"
		}
		if query.Role != nil && *query.Role == "dialogue" {
			return RelayReadSessionV2Protocol, `search_history with role="dialogue"`
		}
		return RelaySearchHistoryProtocol, "search_history"
	case HistoryQueryReadSession:
		// A v3 worker still asks for role-relative slices. A v4 worker
		// needs canonical coordinates even with omitted slice bounds.
		if query.Role != nil && (*query.Role == "event" || !query.legacyReadArguments() && !query.Aggregate) {
			return RelayHistoryV4Protocol, "role-filtered read_session"
		}
		if query.SliceBegin != nil || query.SliceEnd != nil || query.Aggregate {
			return RelayHistoryV3Protocol, "read_session v3"
		}
		if query.Tail || query.Before != nil || query.MaxMessageChars != nil ||
			(query.Role != nil && *query.Role == "dialogue") || IsSelfAlias(query.SessionID) {
			return RelayReadSessionV2Protocol, "read_session (tail/before/dialogue/max_message_chars/self)"
		}
		return 16, "read_session"
	default:
		return 16, "history query"
	}
}

func historyEnsureRole(role string) error {
	switch role {
	case "user", "assistant", "tool", "event", "dialogue":
		return nil
	}
	return errors.New("role must be user, assistant, tool, event, or dialogue")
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
	if err := historyStrictDecode(data, &v, false); err != nil {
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

// DaemonUnavailableStatus is the structured status of a history query the
// daemon is not collecting.
const DaemonUnavailableStatus = "daemon_unavailable"

// HistoryDaemonUnavailable is why a history query could not reach a daemon
// that is collecting requests.
//
// mj-memory is served by the worker, so it can answer this before the
// daemon returns instead of waiting out the whole query timeout. The worker
// records a durable return notice, and the model is told it will be woken
// once the daemon collects requests again.
type HistoryDaemonUnavailable struct {
	Tool                      string
	DaemonDisconnectedSeconds uint64
}

func NewHistoryDaemonUnavailable(tool string, daemonDisconnectedSeconds uint64) *HistoryDaemonUnavailable {
	return &HistoryDaemonUnavailable{Tool: tool, DaemonDisconnectedSeconds: daemonDisconnectedSeconds}
}

func (u *HistoryDaemonUnavailable) errorText() string {
	return fmt.Sprintf("Mjolnir is not collecting this session's requests (for %ds), so %s returned no result and changed nothing. Continue with local work or wait; Mjolnir will notify you via mailbox as soon as the daemon resumes collecting requests so you can retry.",
		u.DaemonDisconnectedSeconds, u.Tool)
}

// Value is the JSON the model reads, matching the mj-agents refusal shape.
func (u *HistoryDaemonUnavailable) Value() json.RawMessage {
	value, err := transcriptMarshalMembers([]transcriptMember{
		{"status", DaemonUnavailableStatus},
		{"accepted", false},
		{"tool", u.Tool},
		{"daemon_disconnected_seconds", u.DaemonDisconnectedSeconds},
		{"will_notify_on_return", true},
		{"error", u.errorText()},
	})
	if err != nil {
		panic(fmt.Sprintf("daemon-unavailable history value serializes: %v", err))
	}
	return value
}

func (u *HistoryDaemonUnavailable) Result(requestID string) HistoryResult {
	return HistoryResult{RequestID: requestID, Value: u.Value(), IsError: true}
}

// Error is the value's error text.
func (u *HistoryDaemonUnavailable) Error() string {
	return u.errorText()
}
