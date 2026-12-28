// Port of mj-client/src/http/sessions.rs.

package client

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"strconv"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// SessionWorkingContext is a session's working directory and branch.
type SessionWorkingContext struct {
	Cwd     string                `json:"cwd"`
	Branch  string                `json:"branch"`
	Problem core.GitStatusProblem `json:"-"`
}

func (v *SessionWorkingContext) UnmarshalJSON(data []byte) error {
	type plain SessionWorkingContext
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), false)
}

// WikiRestoreBody is the fields of a start request a restore needs. The
// archived session decides the rest: its title, and the project it ran in
// when the caller names none. Rust: deny_unknown_fields.
type WikiRestoreBody struct {
	WorkspaceID      *string                `json:"workspace_id,omitempty"`
	ProfileID        string                 `json:"profile_id"`
	TargetID         string                 `json:"target_id"`
	ProjectDirectory *string                `json:"project_directory,omitempty"`
	Model            *string                `json:"model,omitempty"`
	Effort           *string                `json:"effort,omitempty"`
	AdditionalMounts []core.AdditionalMount `json:"additional_mounts,omitempty"`
	// ResourceAllocation is nil for none (Rust's Option).
	ResourceAllocation core.SessionResourceAllocation `json:"resource_allocation,omitempty"`
	// IncludeRegistration: direct daemon clients use the full registration
	// to follow creation.
	IncludeRegistration bool `json:"include_registration,omitempty"`
}

func (v *WikiRestoreBody) UnmarshalJSON(data []byte) error {
	type plain WikiRestoreBody
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), true)
}

// WikiRestoreResponse answers a restore: the new session, and its full
// registration when the request asked for it.
type WikiRestoreResponse struct {
	Notice     *string            `json:"notice,omitempty"`
	SessionID  string             `json:"session_id"`
	Registered *RegisteredSession `json:"registered,omitempty"`
}

func (v *WikiRestoreResponse) UnmarshalJSON(data []byte) error {
	type plain WikiRestoreResponse
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), false)
}

// StopBackgroundTaskRequest is the body of
// `POST /sessions/{id}/background-tasks/stop`. Rust: deny_unknown_fields.
type StopBackgroundTaskRequest struct {
	BackgroundTaskID string `json:"background_task_id"`
}

func (v *StopBackgroundTaskRequest) UnmarshalJSON(data []byte) error {
	type plain StopBackgroundTaskRequest
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), true)
}

func sessionPath(id, suffix string) (string, error) {
	segment, err := encodeSegment(id)
	if err != nil {
		return "", err
	}
	return "/api/v1/sessions/" + segment + suffix, nil
}

func wikiPath(id, suffix string) (string, error) {
	segment, err := encodeSegment(id)
	if err != nil {
		return "", err
	}
	return "/api/v1/wiki/sessions/" + segment + suffix, nil
}

// httpOptional is a 404 answer as nil, any other result as it is.
func httpOptional[T any](value T, err error) (*T, error) {
	var apiError *HttpApiError
	if errors.As(err, &apiError) && apiError.Status == http.StatusNotFound {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &value, nil
}

// uploadedAttachment is the reply to an attachment upload.
type uploadedAttachment struct {
	Attachment core.AttachmentRef `json:"attachment"`
}

func (v *uploadedAttachment) UnmarshalJSON(data []byte) error {
	type plain uploadedAttachment
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), false)
}

func (c *HttpDaemonClient) UploadAttachment(ctx context.Context, id string, bytes []byte, mimeType string) (core.AttachmentRef, error) {
	path, err := sessionPath(id, "/attachments")
	if err != nil {
		return core.AttachmentRef{}, err
	}
	answer, err := HttpPostBytes[uploadedAttachment](ctx, c, path, bytes, mimeType, nil)
	if err != nil {
		return core.AttachmentRef{}, err
	}
	return answer.Attachment, nil
}

// uploadedFile is the reply to a file attachment upload.
type uploadedFile struct {
	File core.FileAttachmentRef `json:"file"`
}

func (v *uploadedFile) UnmarshalJSON(data []byte) error {
	type plain uploadedFile
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), false)
}

func (c *HttpDaemonClient) UploadFileAttachment(ctx context.Context, id, filename string, bytes []byte, mimeType string) (core.FileAttachmentRef, error) {
	path, err := sessionPath(id, "/attachments?mode=file")
	if err != nil {
		return core.FileAttachmentRef{}, err
	}
	headers := http.Header{}
	headers.Set("x-mjolnir-filename", percentEncode(filename))
	answer, err := HttpPostBytes[uploadedFile](ctx, c, path, bytes, mimeType, headers)
	if err != nil {
		return core.FileAttachmentRef{}, err
	}
	return answer.File, nil
}

func (c *HttpDaemonClient) StartTurnReview(ctx context.Context, id string) error {
	path, err := sessionPath(id, "/review")
	if err != nil {
		return err
	}
	return c.PostEmptyNoContent(ctx, path)
}

func (c *HttpDaemonClient) StopBackgroundTask(ctx context.Context, id string, backgroundTaskID string) error {
	path, err := sessionPath(id, "/background-tasks/stop")
	if err != nil {
		return err
	}
	return c.PostJSONNoContent(ctx, path, &StopBackgroundTaskRequest{BackgroundTaskID: backgroundTaskID})
}

func (c *HttpDaemonClient) PreviewContainerUpgrade(ctx context.Context, id string) (core.ContainerUpgradePreview, error) {
	path, err := sessionPath(id, "/container-upgrade")
	if err != nil {
		return core.ContainerUpgradePreview{}, err
	}
	return HttpGetJSON[core.ContainerUpgradePreview](ctx, c, path)
}

func (c *HttpDaemonClient) UpgradeContainer(ctx context.Context, request *core.ContainerUpgradeRequest) error {
	path, err := sessionPath(request.Selection.SessionID, "/container-upgrade")
	if err != nil {
		return err
	}
	return c.PostJSONNoContent(ctx, path, request)
}

func (c *HttpDaemonClient) CancelContainerUpgrade(ctx context.Context, id string) error {
	path, err := sessionPath(id, "/container-upgrade")
	if err != nil {
		return err
	}
	return c.DeleteNoContent(ctx, path)
}

func (c *HttpDaemonClient) SessionWorkingContext(ctx context.Context, id string) (SessionWorkingContext, error) {
	path, err := sessionPath(id, "/working-context")
	if err != nil {
		return SessionWorkingContext{}, err
	}
	return HttpGetJSON[SessionWorkingContext](ctx, c, path)
}

func (c *HttpDaemonClient) SessionGitStatus(ctx context.Context, id string) (core.SessionGitStatus, error) {
	path, err := sessionPath(id, "/git-status")
	if err != nil {
		return core.SessionGitStatus{}, err
	}
	return HttpGetJSON[core.SessionGitStatus](ctx, c, path)
}

func (c *HttpDaemonClient) WikiSyncRequest(ctx context.Context) (WikiSyncStatus, error) {
	return httpPostEmptyOnce[WikiSyncStatus](ctx, c, "/api/v1/wiki/sync")
}

// IndexNativeHistory waits on the original request. Replaying a lost
// response could start another scan and report the wrong result.
func (c *HttpDaemonClient) IndexNativeHistory(ctx context.Context) (WikiSyncStatus, error) {
	return httpPostEmptyOnce[WikiSyncStatus](ctx, c, "/api/v1/wiki/sync?native=true&wait=true")
}

func (c *HttpDaemonClient) WikiSyncWatch(ctx context.Context, epoch string, after uint64) (WikiSyncStatus, error) {
	return httpGetJSONQueryOnce[WikiSyncStatus](ctx, c, "/api/v1/wiki/sync/watch",
		[][2]string{{"epoch", epoch}, {"after", strconv.FormatUint(after, 10)}})
}

type WikiNativeKey struct {
	Harness  core.HarnessKind `json:"harness"`
	NativeID string           `json:"native_id"`
}

type WikiSearchScope struct {
	Importable []WikiNativeKey
	Tab        WikiSearchTab
	Recent     bool
}

func (c *HttpDaemonClient) WikiSearch(ctx context.Context, query string, limit int, userOnly bool, scope *WikiSearchScope) (WikiSearchPage, error) {
	// Optional fields are sent only when set, so an older daemon that refuses
	// unknown query fields still answers a default search.
	pairs := [][2]string{{"q", query}, {"limit", strconv.Itoa(limit)}}
	if userOnly {
		pairs = append(pairs, [2]string{"user_only", "true"})
	}
	if scope != nil {
		if scope.Recent {
			pairs = append(pairs, [2]string{"order", "recent"})
		}
		pairs = append(pairs, [2]string{"tab", string(scope.Tab)})
	}
	if scope != nil {
		var importable []WikiNativeKey
		if scope.Tab == WikiSearchTabImport || scope.Tab == WikiSearchTabArchived {
			importable = scope.Importable
		}
		spec, err := jsonBody(http.MethodPost, "/api/v1/wiki/search", struct {
			Importable []WikiNativeKey `json:"importable,omitempty"`
		}{importable})
		if err != nil {
			return WikiSearchPage{}, err
		}
		spec.query = core.FormURLEncodePairs(pairs)
		return httpJSON[WikiSearchPage](ctx, c, spec, false)
	}
	return httpGetJSONQueryOnce[WikiSearchPage](ctx, c, "/api/v1/wiki/search", pairs)
}

// wikiBrief is the reply to a wiki brief request.
type wikiBrief struct {
	Markdown string `json:"markdown"`
}

func (v *wikiBrief) UnmarshalJSON(data []byte) error {
	type plain wikiBrief
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), false)
}

// WikiBrief is the markdown briefing for one indexed session; nil when the
// index holds no session with that id.
func (c *HttpDaemonClient) WikiBrief(ctx context.Context, id string, maxChars int) (*string, error) {
	path, err := wikiPath(id, "/brief")
	if err != nil {
		return nil, err
	}
	answer, err := httpOptional(HttpGetJSONQuery[wikiBrief](ctx, c, path, [][2]string{{"max_chars", strconv.Itoa(maxChars)}}))
	if err != nil || answer == nil {
		return nil, err
	}
	return &answer.Markdown, nil
}

// WikiHits is the passages of one indexed session that match a query, each
// matching message with contextMessages neighbours on either side and its
// text capped at perMessageChars; nil when the index holds no session with
// that id.
func (c *HttpDaemonClient) WikiHits(ctx context.Context, id, query string, contextMessages, perMessageChars int, userOnly bool) (*WikiHitTranscript, error) {
	path, err := wikiPath(id, "/hits")
	if err != nil {
		return nil, err
	}
	pairs := [][2]string{
		{"q", query},
		{"context_messages", strconv.Itoa(contextMessages)},
		{"per_message_chars", strconv.Itoa(perMessageChars)},
	}
	if userOnly {
		pairs = append(pairs, [2]string{"user_only", "true"})
	}
	return httpOptional(HttpGetJSONQuery[WikiHitTranscript](ctx, c, path, pairs))
}

// WikiSession is what the index knows about one session; nil when the index
// holds no session with that id.
func (c *HttpDaemonClient) WikiSession(ctx context.Context, id string) (*WikiSessionInfo, error) {
	path, err := wikiPath(id, "")
	if err != nil {
		return nil, err
	}
	return httpOptional(HttpGetJSON[WikiSessionInfo](ctx, c, path))
}

// WikiRestore starts a new session carrying a hand-off compacted from an
// archived one. It answers like any other session start: the record exists
// and is provisioning, and the hand-off follows once the harness is ready.
func (c *HttpDaemonClient) WikiRestore(ctx context.Context, request WikiRestoreRequest) (RegisteredSession, error) {
	path, err := wikiPath(request.WikiID, "/restore")
	if err != nil {
		return RegisteredSession{}, err
	}
	workspaceID := request.WorkspaceID
	restored, err := HttpPostJSON[WikiRestoreResponse](ctx, c, path, &WikiRestoreBody{
		WorkspaceID:         &workspaceID,
		ProfileID:           request.ProfileID,
		TargetID:            request.TargetTemplateID,
		ProjectDirectory:    request.ProjectDirectory,
		AdditionalMounts:    request.AdditionalMounts,
		ResourceAllocation:  request.ResourceAllocation,
		IncludeRegistration: true,
	})
	if err != nil {
		return RegisteredSession{}, err
	}
	if restored.Registered == nil {
		return RegisteredSession{}, errors.New("wiki restore response omits the registered session")
	}
	return *restored.Registered, nil
}
func (c *HttpDaemonClient) UsageRollup(ctx context.Context, query core.UsageRollupQuery) (core.UsageRollupReport, error) {
	params := make([][2]string, 0, 9)
	for _, value := range []struct {
		key   string
		value *string
	}{{"project", query.Project}, {"workspace", query.Workspace}, {"provider", query.Provider}, {"profile", query.Profile}, {"since", query.Since}, {"until", query.Until}} {
		if value.value != nil {
			params = append(params, [2]string{value.key, *value.value})
		}
	}
	params = append(params, [2]string{"top", strconv.Itoa(query.Top)}, [2]string{"active_only", strconv.FormatBool(query.ActiveOnly)}, [2]string{"details", strconv.FormatBool(query.Details)})
	return HttpGetJSONQuery[core.UsageRollupReport](ctx, c, "/api/v1/usage/rollup", params)
}

func (c *HttpDaemonClient) HistorySessions(ctx context.Context, query core.HistoryQueryListSessions) (json.RawMessage, error) {
	raw, err := query.MarshalArgumentsJSON()
	if err != nil {
		return nil, err
	}
	return HttpPostJSON[json.RawMessage](ctx, c, "/api/v1/history/sessions", raw)
}

func (c *HttpDaemonClient) HistorySearch(ctx context.Context, query core.HistoryQuerySearchHistory) (json.RawMessage, error) {
	raw, err := query.MarshalArgumentsJSON()
	if err != nil {
		return nil, err
	}
	return HttpPostJSON[json.RawMessage](ctx, c, "/api/v1/history/search", raw)
}

func (c *HttpDaemonClient) HistoryRead(ctx context.Context, query core.HistoryQueryReadSession) (json.RawMessage, error) {
	if query.MaxChars == 0 {
		query.MaxChars = core.TextDefault()
	}
	raw, err := query.MarshalArgumentsJSON()
	if err != nil {
		return nil, err
	}
	return HttpPostJSON[json.RawMessage](ctx, c, "/api/v1/history/read", raw)
}

func (c *HttpDaemonClient) HistoryActions(ctx context.Context, query core.HistoryQueryListActions) (json.RawMessage, error) {
	raw, err := query.MarshalArgumentsJSON()
	if err != nil {
		return nil, err
	}
	return HttpPostJSON[json.RawMessage](ctx, c, "/api/v1/history/actions", raw)
}

func (c *HttpDaemonClient) HistorySummary(ctx context.Context, query core.HistoryQuerySummarizeActions) (json.RawMessage, error) {
	raw, err := query.MarshalArgumentsJSON()
	if err != nil {
		return nil, err
	}
	return HttpPostJSON[json.RawMessage](ctx, c, "/api/v1/history/actions/summary", raw)
}
