// Port of mj-client/src/http/terminal.rs.

package client

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// ContainerSettingsRequest is the body of
// `PUT /sessions/{id}/container-settings`. Rust: deny_unknown_fields.
type ContainerSettingsRequest struct {
	// ResourceAllocation is nil for none (Rust's Option).
	ResourceAllocation    core.SessionResourceAllocation `json:"resource_allocation" serde:"default"`
	Mounts                []core.AdditionalMount         `json:"mounts"`
	ForgottenMountSources []string                       `json:"forgotten_mount_sources"`
}

func (v ContainerSettingsRequest) MarshalJSON() ([]byte, error) {
	type plain ContainerSettingsRequest
	return wiretypes.DaemonMarshalStruct(plain(v))
}

func (v *ContainerSettingsRequest) UnmarshalJSON(data []byte) error {
	type plain ContainerSettingsRequest
	// mounts and forgotten_mount_sources are Vecs: serde refuses a present null, and
	// the decoder below would read it as an empty list.
	if members, err := wiretypes.DaemonObject(data); err == nil {
		for _, name := range []string{"mounts", "forgotten_mount_sources"} {
			if raw, ok := members[name]; ok && string(bytes.TrimSpace(raw)) == "null" {
				return errors.New("invalid type: null, expected a sequence")
			}
		}
	}
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), true)
}

// ContainerSettingsResponse answers a container settings change: the
// container upgrade it needs, or nil when it applied directly.
type ContainerSettingsResponse struct {
	Preview *core.ContainerUpgradePreview `json:"preview"`
}

func (v ContainerSettingsResponse) MarshalJSON() ([]byte, error) {
	type plain ContainerSettingsResponse
	return wiretypes.DaemonMarshalStruct(plain(v))
}

func (v *ContainerSettingsResponse) UnmarshalJSON(data []byte) error {
	type plain ContainerSettingsResponse
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), false)
}

// ProviderProfileSelectionRequest is the body of
// `POST /api/v1/profiles/select`.
// Rust: deny_unknown_fields.
//
// ProfileID binds a Move: the daemon refuses it when it no longer fits. For a
// new session it is a preference: the daemon keeps it when it still belongs
// to Provider and can launch the target and workspace, and otherwise draws
// again within Provider.
type ProviderProfileSelectionRequest struct {
	Provider         core.QuotaProvider `json:"provider"`
	ProfileID        *string            `json:"profile_id"`
	TargetTemplateID *string            `json:"target_template_id"`
	MoveSessionID    *string            `json:"move_session_id,omitempty"`
	// BundleID and HasAdditionalMounts describe a new session's workspace, so
	// the draw leaves out a harness that cannot open it. A Move ignores both fields.
	BundleID            string `json:"bundle_id,omitempty"`
	HasAdditionalMounts bool   `json:"has_additional_mounts,omitempty"`
	// A new session asks to withhold GitHub credentials. A Move uses the session's recorded policy instead.
	NoGithubCredentials bool `json:"no_github_credentials,omitempty"`
	// AdditionalMounts, ResourceAllocation and ClearResourceAllocation are
	// the Move's container settings, named and encoded as core.MoveSelection
	// names them, so the draw decides from the selection preparation seals.
	// Omitting AdditionalMounts keeps the session's directories. An empty
	// list detaches them. These settings apply only with MoveSessionID.
	AdditionalMounts        *[]core.AdditionalMount        `json:"additional_mounts,omitempty"`
	ResourceAllocation      core.SessionResourceAllocation `json:"resource_allocation,omitempty" serde:"default"`
	ClearResourceAllocation bool                           `json:"clear_resource_allocation,omitempty"`
}

// MarshalJSON refuses a nil Provider: Rust's provider is not an Option, so
// a Rust client never writes `"provider":null`.
func (v ProviderProfileSelectionRequest) MarshalJSON() ([]byte, error) {
	if v.Provider == nil {
		return nil, errors.New("a provider profile selection needs a provider")
	}
	type plain ProviderProfileSelectionRequest
	return wiretypes.DaemonMarshalStruct(plain(v))
}

// UnmarshalJSON requires the provider and refuses null for it, as serde
// does for a field that is not an Option.
func (v *ProviderProfileSelectionRequest) UnmarshalJSON(data []byte) error {
	type plain ProviderProfileSelectionRequest
	var decoded plain
	if err := wiretypes.DaemonDecodeStruct(data, &decoded, true); err != nil {
		return err
	}
	if decoded.Provider == nil {
		return errors.New("field `provider`: invalid type: null, expected enum QuotaProvider")
	}
	*v = ProviderProfileSelectionRequest(decoded)
	return nil
}

func (c *HttpDaemonClient) SelectProviderProfile(ctx context.Context, request ProviderProfileSelectionRequest) (string, error) {
	return HttpPostJSON[string](ctx, c, "/api/v1/profiles/select", request)
}

func (c *HttpDaemonClient) DashboardStartup(ctx context.Context, clientID, workspaceID string) (DashboardStartup, error) {
	spec, err := jsonBody(http.MethodPost, "/api/v1/dashboard/startup",
		jsonvalue.Object{{Key: "client_id", Value: clientID}, {Key: "workspace_id", Value: workspaceID}})
	if err != nil {
		return DashboardStartup{}, err
	}
	startup, header, err := httpJSONHeader[DashboardStartup](ctx, c, spec, true)
	if err != nil {
		return DashboardStartup{}, err
	}
	startup.Metadata.Revision, err = storeRevisionFrom(header)
	return startup, err
}

func (c *HttpDaemonClient) WorkspaceLayouts(ctx context.Context, workspaceIDs []string) (WorkspaceLayouts, error) {
	return HttpPostJSON[WorkspaceLayouts](ctx, c, "/api/v1/workspaces/layouts",
		map[string]any{"workspace_ids": workspaceIDs})
}

func (c *HttpDaemonClient) StoredSessionMetadata(ctx context.Context) (StoredSessionMetadata, error) {
	spec := &httpRequest{method: http.MethodGet, path: "/api/v1/sessions/stored-metadata"}
	metadata, header, err := httpJSONHeader[StoredSessionMetadata](ctx, c, spec, true)
	if err != nil {
		return StoredSessionMetadata{}, err
	}
	metadata.Revision, err = storeRevisionFrom(header)
	return metadata, err
}

// Older clients reject unknown fields in both metadata and startup JSON.
const storeRevisionHeader = "Mjolnir-Store-Revision"

func (r StoreRevision) WriteHeader(header http.Header) {
	if r.Generation != 0 {
		header.Set(storeRevisionHeader, strconv.FormatUint(r.Generation, 10)+":"+strconv.FormatUint(r.Sequence, 10))
	}
}

func storeRevisionFrom(header http.Header) (StoreRevision, error) {
	values := header.Values(storeRevisionHeader)
	if len(values) == 0 {
		return StoreRevision{}, nil
	}
	if len(values) != 1 {
		return StoreRevision{}, errors.New("duplicate Mjolnir-Store-Revision header")
	}
	generation, sequence, ok := strings.Cut(values[0], ":")
	g, genErr := strconv.ParseUint(generation, 10, 64)
	s, seqErr := strconv.ParseUint(sequence, 10, 64)
	if !ok || genErr != nil || g == 0 || seqErr != nil {
		return StoreRevision{}, errors.New("invalid Mjolnir-Store-Revision header")
	}
	return StoreRevision{Generation: g, Sequence: s}, nil
}

func (c *HttpDaemonClient) StoredProjectionTail(ctx context.Context, sessionID string, items int) (*core.MaterializedSession, error) {
	path, err := sessionPath(sessionID, "/stored-projection-tail")
	if err != nil {
		return nil, err
	}
	return HttpGetJSONQuery[*core.MaterializedSession](ctx, c, path, [][2]string{{"items", strconv.Itoa(items)}})
}

// storedTranscriptItem is an optional stored item read as the result a
// caller branches on.
func storedTranscriptItem(item *core.TranscriptItem, err error) (StoredTranscriptItem, error) {
	if err != nil {
		return nil, err
	}
	if item == nil {
		return StoredTranscriptItemMissing{}, nil
	}
	return StoredTranscriptItemFound{Item: item}, nil
}

func (c *HttpDaemonClient) StoredTranscriptItem(ctx context.Context, sessionID, stableID string) (StoredTranscriptItem, error) {
	segment, err := encodeSegment(stableID)
	if err != nil {
		return nil, err
	}
	path, err := sessionPath(sessionID, "/stored-items/"+segment)
	if err != nil {
		return nil, err
	}
	return storedTranscriptItem(httpOptional(HttpGetJSON[core.TranscriptItem](ctx, c, path)))
}

func (c *HttpDaemonClient) StoredAgentMessageThrough(ctx context.Context, sessionID string, through uint64) (StoredTranscriptItem, error) {
	path, err := sessionPath(sessionID, "/stored-agent-message")
	if err != nil {
		return nil, err
	}
	return storedTranscriptItem(httpOptional(HttpGetJSONQuery[core.TranscriptItem](
		ctx, c, path, [][2]string{{"through", strconv.FormatUint(through, 10)}})))
}

func (c *HttpDaemonClient) StoredSessionSummary(ctx context.Context, sessionID string) (*core.MaterializedSessionSummary, error) {
	path, err := sessionPath(sessionID, "/stored-summary")
	if err != nil {
		return nil, err
	}
	return HttpGetJSON[*core.MaterializedSessionSummary](ctx, c, path)
}

func (c *HttpDaemonClient) SessionTail(ctx context.Context, sessionID string, cursor wiretypes.RuntimeCursor) (wiretypes.SessionTailReply, error) {
	path, err := sessionPath(sessionID, "/tail")
	if err != nil {
		return wiretypes.SessionTailReply{}, err
	}
	return HttpPostJSON[wiretypes.SessionTailReply](ctx, c, path, map[string]any{"cursor": cursor})
}

func (c *HttpDaemonClient) ResumeCandidates(ctx context.Context) (ResumeCandidates, error) {
	return HttpGetJSON[ResumeCandidates](ctx, c, "/api/v1/sessions/resume-candidates")
}

func (c *HttpDaemonClient) SessionRecordWithVerdict(ctx context.Context, sessionID string) (*SessionRecordWithVerdict, error) {
	path, err := sessionPath(sessionID, "/record")
	if err != nil {
		return nil, err
	}
	return httpOptional(HttpGetJSON[SessionRecordWithVerdict](ctx, c, path))
}

func (c *HttpDaemonClient) GoStartupSession(ctx context.Context, workspaceID string, lastSessionID *string) (*core.SessionRecord, error) {
	path, err := workspacePath(workspaceID, "/go-startup")
	if err != nil {
		return nil, err
	}
	if lastSessionID != nil {
		return HttpGetJSONQuery[*core.SessionRecord](ctx, c, path, [][2]string{{"last_session_id", *lastSessionID}})
	}
	return HttpGetJSON[*core.SessionRecord](ctx, c, path)
}

func (c *HttpDaemonClient) SessionTextSearch(ctx context.Context, query string, userOnly bool) (SessionTextSearchPage, error) {
	pairs := [][2]string{{"q", query}}
	if userOnly {
		pairs = append(pairs, [2]string{"user_only", "true"})
	}
	return HttpGetJSONQuery[SessionTextSearchPage](ctx, c, "/api/v1/sessions/text-search", pairs)
}

func (c *HttpDaemonClient) DismissNotification(ctx context.Context, sessionID string, target core.NotificationDismissal) (uint64, error) {
	path, err := sessionPath(sessionID, "/notifications/dismiss")
	if err != nil {
		return 0, err
	}
	return HttpPostJSON[uint64](ctx, c, path, map[string]any{"target": target})
}

type ActivityRead struct {
	ReadThroughSeq uint64 `json:"read_through_seq"`
	HighWaterSeq   uint64 `json:"high_water_seq"`
}

func (c *HttpDaemonClient) MarkActivityRead(ctx context.Context, through uint64, incarnation string) (ActivityRead, error) {
	return HttpPostJSON[ActivityRead](ctx, c, "/api/v1/activity/read", map[string]any{"through_seq": through, "incarnation": incarnation})
}

func (c *HttpDaemonClient) RecordOperatorActivity(ctx context.Context) error {
	return c.PostEmptyNoContent(ctx, "/api/v1/operator/activity")
}

func (c *HttpDaemonClient) SetOperatorAway(ctx context.Context, away bool) error {
	return c.PutJSONNoContent(ctx, "/api/v1/operator/away", map[string]any{"away": away})
}

func terminalClientPath(clientID, action string) (string, error) {
	segment, err := encodeSegment(clientID)
	if err != nil {
		return "", err
	}
	return "/api/v1/terminal-clients/" + segment + "/" + action, nil
}

func (c *HttpDaemonClient) Attach(ctx context.Context, clientID string) error {
	path, err := terminalClientPath(clientID, "attach")
	if err != nil {
		return err
	}
	return c.PostEmptyNoContent(ctx, path)
}

// TryAttach renews this terminal's lease once. A draining daemon returns
// false so the next keep-alive can check whether a new build has taken over.
func (c *HttpDaemonClient) TryAttach(ctx context.Context, clientID string) (bool, error) {
	path, err := terminalClientPath(clientID, "attach")
	if err != nil {
		return false, err
	}
	response, _, err := c.send(ctx, &httpRequest{method: http.MethodPost, path: path}, false)
	var failure *HttpApiError
	if errors.As(err, &failure) && failure.IsHandoff() {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	response.Body.Close()
	return true, nil
}

func (c *HttpDaemonClient) Detach(ctx context.Context, clientID string) error {
	path, err := terminalClientPath(clientID, "detach")
	if err != nil {
		return err
	}
	response, _, err := c.send(ctx, &httpRequest{method: http.MethodPost, path: path}, false)
	if err != nil {
		return err
	}
	response.Body.Close()
	return nil
}

func (c *HttpDaemonClient) SaveSidebarSize(ctx context.Context, size core.PaneSize) error {
	return c.PutJSONNoContent(ctx, "/api/v1/ui/sidebar-size", map[string]any{"size": size})
}

func (c *HttpDaemonClient) SaveWorkspacePaneSizes(ctx context.Context, workspaceID string, sizes core.PaneSizes) error {
	path, err := workspacePath(workspaceID, "/pane-sizes")
	if err != nil {
		return err
	}
	return c.PutJSONNoContent(ctx, path, map[string]any{"sizes": sizes})
}

func (c *HttpDaemonClient) SaveWorkspaceLayout(ctx context.Context, workspaceID string, layout core.ConversationLayout) error {
	path, err := workspacePath(workspaceID, "/layout")
	if err != nil {
		return err
	}
	return c.PutJSONNoContent(ctx, path, map[string]any{"layout": layout})
}

func (c *HttpDaemonClient) SetSessionTitle(ctx context.Context, sessionID, title string) (string, error) {
	path, err := sessionPath(sessionID, "/title")
	if err != nil {
		return "", err
	}
	return HttpPutJSON[string](ctx, c, path, map[string]any{"title": title})
}

func (c *HttpDaemonClient) SetSessionNotificationsIgnored(ctx context.Context, sessionID string, change core.NotificationIgnoreChange) error {
	path, err := sessionPath(sessionID, "/notifications-ignored")
	if err != nil {
		return err
	}
	return c.PutJSONNoContent(ctx, path, change)
}

func (c *HttpDaemonClient) SetSessionWorkspace(ctx context.Context, sessionID, workspaceID string) error {
	path, err := sessionPath(sessionID, "/workspace")
	if err != nil {
		return err
	}
	return c.PutJSONNoContent(ctx, path, map[string]any{"workspace_id": workspaceID})
}

// SetSessionContainerSettings returns the container upgrade the change needs,
// or nil when it applied directly.
func (c *HttpDaemonClient) SetSessionContainerSettings(
	ctx context.Context,
	sessionID string,
	resourceAllocation core.SessionResourceAllocation,
	mounts []core.AdditionalMount,
	forgottenSources []string,
) (*core.ContainerUpgradePreview, error) {
	path, err := sessionPath(sessionID, "/container-settings")
	if err != nil {
		return nil, err
	}
	response, err := HttpPutJSON[ContainerSettingsResponse](ctx, c, path, ContainerSettingsRequest{
		ResourceAllocation:    resourceAllocation,
		Mounts:                mounts,
		ForgottenMountSources: forgottenSources,
	})
	if err != nil {
		return nil, err
	}
	return response.Preview, nil
}

func (c *HttpDaemonClient) SessionRecord(ctx context.Context, sessionID string) (*core.SessionRecord, error) {
	session, err := c.SessionRecordWithVerdict(ctx, sessionID)
	if err != nil || session == nil {
		return nil, err
	}
	return &session.Record, nil
}

func (c *HttpDaemonClient) NativeAgentHistory(
	ctx context.Context,
	owner, child string,
	before *wiretypes.DaemonPair[uint64, string],
) (core.NativeAgentHistoryPage, error) {
	query := [][2]string{{"full", "true"}}
	if before != nil {
		query = append(query,
			[2]string{"before_position", strconv.FormatUint(before.First, 10)},
			[2]string{"before_id", before.Second})
	}
	segment, err := encodeSegment(child)
	if err != nil {
		return core.NativeAgentHistoryPage{}, err
	}
	path, err := sessionPath(owner, "/native-agents/"+segment+"/history")
	if err != nil {
		return core.NativeAgentHistoryPage{}, err
	}
	return HttpGetJSONQuery[core.NativeAgentHistoryPage](ctx, c, path, query)
}

func (c *HttpDaemonClient) PriorityAction(ctx context.Context, request core.PriorityActionRequest) (core.PriorityActionResult, error) {
	return HttpPostJSON[core.PriorityActionResult](ctx, c, "/api/v1/priority/action", request)
}
