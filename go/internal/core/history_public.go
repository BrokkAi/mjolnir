package core

import (
	"encoding/json"
	"errors"
	"strings"
)

type HistoryQueryListSessions struct {
	SessionIDs   *[]string `json:"session_ids,omitempty" serde:"default"`
	Project      *string   `json:"project,omitempty" serde:"default"`
	Since        *string   `json:"since,omitempty" serde:"default"`
	Until        *string   `json:"until,omitempty" serde:"default"`
	Harness      *string   `json:"harness,omitempty" serde:"default"`
	Archived     *bool     `json:"archived,omitempty" serde:"default"`
	IncludeSelf  bool      `json:"include_self,omitempty" serde:"default"`
	IncludeUsage bool      `json:"include_usage,omitempty" serde:"default"`
	Order        *string   `json:"order,omitempty" serde:"default"`
	Limit        uint64    `json:"limit" serde:"default"`
	Cursor       *string   `json:"cursor,omitempty" serde:"default"`
}

type HistoryQueryListActions struct {
	ActionIDs     *[]string `json:"action_ids,omitempty" serde:"default"`
	SessionIDs    *[]string `json:"session_ids,omitempty" serde:"default"`
	Project       *string   `json:"project,omitempty" serde:"default"`
	Since         *string   `json:"since,omitempty" serde:"default"`
	Until         *string   `json:"until,omitempty" serde:"default"`
	IncludeSelf   bool      `json:"include_self,omitempty" serde:"default"`
	Tool          *string   `json:"tool,omitempty" serde:"default"`
	Text          *string   `json:"text,omitempty" serde:"default"`
	FailedOnly    bool      `json:"failed_only,omitempty" serde:"default"`
	ExitCode      *int64    `json:"exit_code,omitempty" serde:"default"`
	MinDurationMs *int64    `json:"min_duration_ms,omitempty" serde:"default"`
	Sort          *string   `json:"sort,omitempty" serde:"default"`
	IncludeInput  bool      `json:"include_input,omitempty" serde:"default"`
	IncludeOutput bool      `json:"include_output,omitempty" serde:"default"`
	Offset        uint64    `json:"offset,omitempty" serde:"default"`
	MaxChars      uint64    `json:"max_chars" serde:"default"`
	Limit         uint64    `json:"limit" serde:"default"`
	Cursor        *string   `json:"cursor,omitempty" serde:"default"`
}

type HistoryQuerySummarizeActions struct {
	SessionIDs    *[]string `json:"session_ids,omitempty" serde:"default"`
	Project       *string   `json:"project,omitempty" serde:"default"`
	Since         *string   `json:"since,omitempty" serde:"default"`
	Until         *string   `json:"until,omitempty" serde:"default"`
	IncludeSelf   bool      `json:"include_self,omitempty" serde:"default"`
	Tool          *string   `json:"tool,omitempty" serde:"default"`
	Text          *string   `json:"text,omitempty" serde:"default"`
	FailedOnly    bool      `json:"failed_only,omitempty" serde:"default"`
	ExitCode      *int64    `json:"exit_code,omitempty" serde:"default"`
	MinDurationMs *int64    `json:"min_duration_ms,omitempty" serde:"default"`
	GroupBy       *string   `json:"group_by,omitempty" serde:"default"`
	SortBy        *string   `json:"sort_by,omitempty" serde:"default"`
	Limit         uint64    `json:"limit" serde:"default"`
	Samples       uint64    `json:"samples,omitempty" serde:"default"`
}

func (HistoryQueryListSessions) isHistoryQuery() {}
func (q HistoryQueryListSessions) MarshalJSON() ([]byte, error) {
	type args HistoryQueryListSessions
	return transcriptMarshalAdjacent("tool", "list_sessions", "arguments", args(q))
}
func (q HistoryQueryListSessions) MarshalArgumentsJSON() (json.RawMessage, error) {
	type args HistoryQueryListSessions
	if q.Limit == 0 {
		q.Limit = 20
	}

	return json.Marshal(args(q))
}

func (HistoryQueryListActions) isHistoryQuery() {}
func (q HistoryQueryListActions) MarshalJSON() ([]byte, error) {
	type args HistoryQueryListActions
	return transcriptMarshalAdjacent("tool", "list_actions", "arguments", args(q))
}
func (q HistoryQueryListActions) MarshalArgumentsJSON() (json.RawMessage, error) {
	type args HistoryQueryListActions
	if q.Limit == 0 {
		q.Limit = 50
	}
	if q.MaxChars == 0 {
		q.MaxChars = TextDefault()
	}
	return json.Marshal(args(q))
}

func (HistoryQuerySummarizeActions) isHistoryQuery() {}
func (q HistoryQuerySummarizeActions) MarshalJSON() ([]byte, error) {
	type args HistoryQuerySummarizeActions
	return transcriptMarshalAdjacent("tool", "summarize_actions", "arguments", args(q))
}
func (q HistoryQuerySummarizeActions) MarshalArgumentsJSON() (json.RawMessage, error) {
	type args HistoryQuerySummarizeActions
	if q.Limit == 0 {
		q.Limit = 20
	}

	return json.Marshal(args(q))
}

func (q HistoryQuerySearchHistory) MarshalArgumentsJSON() (json.RawMessage, error) {
	type args HistoryQuerySearchHistory
	if q.Limit == 0 {
		q.Limit = PageDefault()
	}
	if q.MaxChars == 0 {
		q.MaxChars = TextDefault()
	}
	if q.SessionID != nil {
		var ids []string
		if q.SessionIDs != nil {
			ids = *q.SessionIDs
		}
		ids = MergedSearchHistorySessionIDs(ids, q.SessionID)
		q.SessionIDs = &ids
	}
	return json.Marshal(struct {
		args
		SessionID *string `json:"session_id,omitempty"`
	}{args: args(q)})
}

func validateHistoryProject(project *string) error {
	if project != nil && strings.TrimSpace(*project) == "" {
		return errors.New("project must not be blank")
	}
	return nil
}

func validateHistoryPage(ids *[]string, project, since, until *string, limit uint64) error {
	if err := validateHistoryProject(project); err != nil {
		return err
	}
	if ids != nil && len(*ids) == 0 {
		return RefusalUnusablef("session_ids must not be empty")
	}
	return (HistoryQueryQueryActions{SessionIDs: ids, Since: since, Until: until, Limit: limit}).Validate()
}
func (q HistoryQueryListSessions) Validate() error {
	if q.Order != nil && *q.Order != "newest" && *q.Order != "oldest" {
		return errors.New("order must be newest or oldest")
	}
	return validateHistoryPage(q.SessionIDs, q.Project, q.Since, q.Until, q.Limit)
}
func validateMinDuration(duration *int64) error {
	if duration != nil && *duration < 0 {
		return errors.New("min_duration_ms must be nonnegative")
	}
	return nil
}
func (q HistoryQueryListActions) Validate() error {
	if q.Sort != nil && *q.Sort != "newest" && *q.Sort != "oldest" && *q.Sort != "slowest" {
		return errors.New("sort must be newest, oldest or slowest")
	}
	if q.ActionIDs != nil {
		if len(*q.ActionIDs) == 0 {
			return errors.New("action_ids must not be empty")
		}
		for _, id := range *q.ActionIDs {
			if strings.TrimSpace(id) == "" {
				return errors.New("action IDs must not be blank")
			}
		}
	}
	if q.Offset > 0 && (q.ActionIDs == nil || len(*q.ActionIDs) != 1 || q.IncludeInput == q.IncludeOutput) {
		return errors.New("offset requires one action ID and exactly one of include_input or include_output")
	}
	if err := validateMinDuration(q.MinDurationMs); err != nil {
		return err
	}
	if q.MaxChars < 1 || q.MaxChars > 262144 {
		return errors.New("max_chars must be 1–262144")
	}
	return validateHistoryPage(q.SessionIDs, q.Project, q.Since, q.Until, q.Limit)
}
func (q HistoryQuerySummarizeActions) Validate() error {
	if q.GroupBy != nil {
		switch *q.GroupBy {
		case "tool", "command", "session", "error":
		default:
			return errors.New("group_by must be tool, command, session or error")
		}
	}
	if q.SortBy != nil && *q.SortBy != "count" && *q.SortBy != "failed" && *q.SortBy != "duration" {
		return errors.New("sort_by must be count, failed or duration")
	}
	if q.Samples > 5 {
		return errors.New("samples must be 0–5")
	}
	if err := validateMinDuration(q.MinDurationMs); err != nil {
		return err
	}
	return validateHistoryPage(q.SessionIDs, q.Project, q.Since, q.Until, q.Limit)
}

// DecodePublicHistoryQuery keeps retired wire options out of both public APIs.
func DecodePublicHistoryQuery(tool string, raw json.RawMessage) (HistoryQuery, error) {
	var removed []string
	switch tool {
	case "list_sessions", "list_actions", "summarize_actions":
	case "search_history":
		removed = []string{"session_id"}
	case "read_session":
		removed = []string{"aggregate", "start", "before", "limit"}
	default:
		return nil, RefusalUnusablef("unknown history tool")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return nil, RefusalUnusablef("history arguments must be an object")
	}
	for _, key := range removed {
		if fields[key] != nil {
			return nil, RefusalUnusablef("%s does not accept %s", tool, key)
		}
	}
	data, err := transcriptMarshalAdjacent("tool", tool, "arguments", raw)
	if err != nil {
		return nil, err
	}
	query, err := DecodeHistoryQuery(data)
	if err != nil {
		return nil, RefusalUnusable(err.Error())
	}
	if err := ValidateHistoryRequest(query, RelayHistoryV4Protocol); err != nil {
		return nil, err
	}
	return query, nil
}
