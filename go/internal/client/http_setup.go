// Port of mj-client/src/http/setup.rs.

package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

type RunFirstRunSetupRequest struct {
	ProjectDirectory *string `json:"project_directory"`
}

func (v RunFirstRunSetupRequest) MarshalJSON() ([]byte, error) {
	type plain RunFirstRunSetupRequest
	return wiretypes.DaemonMarshalStruct(plain(v))
}

func (v *RunFirstRunSetupRequest) UnmarshalJSON(data []byte) error {
	type plain RunFirstRunSetupRequest
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), false)
}

type SaveSetupRequest struct {
	Original string `json:"original"`
	Updated  string `json:"updated"`
	// Secrets are values the saved profiles reference by name; the daemon
	// writes them to the secrets file beside the configuration first.
	Secrets map[string]string `json:"secrets,omitempty"`
}

func (v SaveSetupRequest) MarshalJSON() ([]byte, error) {
	type plain SaveSetupRequest
	return wiretypes.DaemonMarshalStruct(plain(v))
}

func (v *SaveSetupRequest) UnmarshalJSON(data []byte) error {
	type plain SaveSetupRequest
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), false)
}

type RecoverWebViewerRequest struct {
	Action WebViewerRecovery `json:"action"`
}

func (v RecoverWebViewerRequest) MarshalJSON() ([]byte, error) {
	type plain RecoverWebViewerRequest
	return wiretypes.DaemonMarshalStruct(plain(v))
}

func (v *RecoverWebViewerRequest) UnmarshalJSON(data []byte) error {
	type plain RecoverWebViewerRequest
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), false)
}

type SaveSpinnerStyleRequest struct {
	Style core.SpinnerStyle `json:"style"`
}

func (v SaveSpinnerStyleRequest) MarshalJSON() ([]byte, error) {
	type plain SaveSpinnerStyleRequest
	return wiretypes.DaemonMarshalStruct(plain(v))
}

func (v *SaveSpinnerStyleRequest) UnmarshalJSON(data []byte) error {
	type plain SaveSpinnerStyleRequest
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), false)
}

type SetQuotaPreferencesRequest struct {
	Prefer []string `json:"prefer" serde:"default"`
}

func (v SetQuotaPreferencesRequest) MarshalJSON() ([]byte, error) {
	type plain SetQuotaPreferencesRequest
	return wiretypes.DaemonMarshalStruct(plain(v))
}

func (v *SetQuotaPreferencesRequest) UnmarshalJSON(data []byte) error {
	type plain SetQuotaPreferencesRequest
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), false)
}

type SetQuotaPreferredRequest struct {
	ProfileID string `json:"profile_id"`
	Preferred bool   `json:"preferred"`
}

func (v SetQuotaPreferredRequest) MarshalJSON() ([]byte, error) {
	type plain SetQuotaPreferredRequest
	return wiretypes.DaemonMarshalStruct(plain(v))
}

func (v *SetQuotaPreferredRequest) UnmarshalJSON(data []byte) error {
	type plain SetQuotaPreferredRequest
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), false)
}

type ProbeQuotaProfilesRequest struct {
	ProfileIDs []string `json:"profile_ids"`
	Forced     bool     `json:"forced"`
	// RequestID is chosen by the client. A daemon that has taken in a probe
	// of a profile under this ID ignores another that carries it for that
	// profile. "" is never a repeat, as for an older client. Omitted when
	// empty: a member that is not optional would be required.
	RequestID string `json:"request_id,omitempty"`
}

func (v ProbeQuotaProfilesRequest) MarshalJSON() ([]byte, error) {
	type plain ProbeQuotaProfilesRequest
	return wiretypes.DaemonMarshalStruct(plain(v))
}

func (v *ProbeQuotaProfilesRequest) UnmarshalJSON(data []byte) error {
	type plain ProbeQuotaProfilesRequest
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), false)
}

type SubagentOptionsRequest struct {
	Harness *core.HarnessKind `json:"harness,omitempty"`
	Profile string            `json:"profile"`
	Model   *string           `json:"model"`
	Config  *core.Config      `json:"config"`
}

func (v SubagentOptionsRequest) MarshalJSON() ([]byte, error) {
	type plain SubagentOptionsRequest
	return wiretypes.DaemonMarshalStruct(plain(v))
}

func (v *SubagentOptionsRequest) UnmarshalJSON(data []byte) error {
	type plain SubagentOptionsRequest
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), false)
}

type WarmProfileCapabilitiesRequest struct {
	Config core.Config `json:"config"`
}

func (v WarmProfileCapabilitiesRequest) MarshalJSON() ([]byte, error) {
	type plain WarmProfileCapabilitiesRequest
	return wiretypes.DaemonMarshalStruct(plain(v))
}

func (v *WarmProfileCapabilitiesRequest) UnmarshalJSON(data []byte) error {
	type plain WarmProfileCapabilitiesRequest
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), false)
}

// DraftProfileCapabilitiesRequest carries the exact settings draft to resolve.
type DraftProfileCapabilitiesRequest struct {
	Draft json.RawMessage `json:"draft"`
}

type DraftProfileCapabilitiesResponse struct {
	Keys map[string]string `json:"keys"`
}

type RenameProfileRequest struct {
	OldID string `json:"old_id"`
	NewID string `json:"new_id"`
}

func (v RenameProfileRequest) MarshalJSON() ([]byte, error) {
	type plain RenameProfileRequest
	return wiretypes.DaemonMarshalStruct(plain(v))
}

func (v *RenameProfileRequest) UnmarshalJSON(data []byte) error {
	type plain RenameProfileRequest
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), false)
}

type RenameTargetRequest struct {
	OldID string `json:"old_id"`
	NewID string `json:"new_id"`
}

func (v RenameTargetRequest) MarshalJSON() ([]byte, error) {
	type plain RenameTargetRequest
	return wiretypes.DaemonMarshalStruct(plain(v))
}

func (v *RenameTargetRequest) UnmarshalJSON(data []byte) error {
	type plain RenameTargetRequest
	return wiretypes.DaemonDecodeStruct(data, (*plain)(v), false)
}

// GuardianStats is the daemon's recorded Guardian reviews and the host's GPUs.
func (c *HttpDaemonClient) GuardianStats(ctx context.Context) (core.GuardianStatsResponse, error) {
	return HttpGetJSON[core.GuardianStatsResponse](ctx, c, "/api/v1/guardian/stats")
}

func (c *HttpDaemonClient) Config(ctx context.Context) (core.Config, error) {
	body, err := HttpGetJSON[daemonBody[core.Config]](ctx, c, "/api/v1/setup/configuration")
	return body.value, err
}

func (c *HttpDaemonClient) FirstRunSetupDue(ctx context.Context) (bool, error) {
	return HttpGetJSON[bool](ctx, c, "/api/v1/setup/first-run/due")
}

func (c *HttpDaemonClient) RunFirstRunSetup(ctx context.Context, projectDirectory *string) (*FirstRunSetupReport, error) {
	body, err := HttpPostJSON[daemonBody[*FirstRunSetupReport]](ctx, c, "/api/v1/setup/first-run",
		RunFirstRunSetupRequest{ProjectDirectory: projectDirectory})
	return body.value, err
}

func (c *HttpDaemonClient) RunDoctor(ctx context.Context) ([]string, error) {
	body, err := HttpPostEmpty[daemonBody[[]string]](ctx, c, "/api/v1/setup/doctor")
	return body.value, err
}

// SetupSaveReceipt identifies the runtime publication after a setup save.
type SetupSaveReceipt struct {
	Incarnation string
	Revision    uint64
}

type SetupSaveResult struct {
	Config core.Config
	// Receipt is nil if the daemon did not confirm the reload.
	Receipt *SetupSaveReceipt
}

const (
	SetupReceiptIncarnationHeader = "X-Mjolnir-Setup-Incarnation"
	SetupReceiptRevisionHeader    = "X-Mjolnir-Setup-Revision"
)

// WriteHeader leaves the config body unchanged for older clients.
func (r SetupSaveReceipt) WriteHeader(header http.Header) {
	header.Set(SetupReceiptIncarnationHeader, r.Incarnation)
	header.Set(SetupReceiptRevisionHeader, strconv.FormatUint(r.Revision, 10))
}

// Missing or invalid headers cannot confirm a reload, even when the save succeeded.
func setupReceiptFrom(header http.Header) *SetupSaveReceipt {
	incarnation, revision := header.Values(SetupReceiptIncarnationHeader), header.Values(SetupReceiptRevisionHeader)
	if len(incarnation) != 1 || incarnation[0] == "" || len(revision) != 1 {
		return nil
	}
	n, err := strconv.ParseUint(revision[0], 10, 64)
	if err != nil || n == 0 {
		return nil
	}
	return &SetupSaveReceipt{Incarnation: incarnation[0], Revision: n}
}

func (c *HttpDaemonClient) SaveSetup(ctx context.Context, original, updated string, secrets map[string]string) (SetupSaveResult, error) {
	spec, err := jsonBody(http.MethodPost, "/api/v1/setup/save", SaveSetupRequest{Original: original, Updated: updated, Secrets: secrets})
	if err != nil {
		return SetupSaveResult{}, err
	}
	body, header, err := httpJSONHeader[daemonBody[core.Config]](ctx, c, spec, true)
	if err != nil {
		return SetupSaveResult{}, err
	}
	return SetupSaveResult{Config: body.value, Receipt: setupReceiptFrom(header)}, nil
}

func (c *HttpDaemonClient) APICredential(ctx context.Context) (string, error) {
	return HttpGetJSON[string](ctx, c, "/api/v1/terminal/api-credential")
}

func (c *HttpDaemonClient) WebAccess(ctx context.Context) (WebViewerAccess, error) {
	body, err := HttpGetJSON[daemonBody[WebViewerAccess]](ctx, c, "/api/v1/terminal/web-viewer/access")
	return body.value, err
}

func (c *HttpDaemonClient) RecoverWebViewer(ctx context.Context, action WebViewerRecovery) error {
	_, err := HttpPostJSON[httpUnit](ctx, c, "/api/v1/terminal/web-viewer/recover", RecoverWebViewerRequest{Action: action})
	return err
}

func (c *HttpDaemonClient) InspectWebListener(ctx context.Context) ([]WebListenerProcess, error) {
	body, err := HttpGetJSON[daemonBody[[]WebListenerProcess]](ctx, c, "/api/v1/terminal/web-viewer/listeners")
	return body.value, err
}

func (c *HttpDaemonClient) SaveSpinnerStyle(ctx context.Context, style core.SpinnerStyle) error {
	_, err := HttpPostJSON[httpUnit](ctx, c, "/api/v1/terminal/spinner-style", SaveSpinnerStyleRequest{Style: style})
	return err
}

func (c *HttpDaemonClient) SetQuotaPreferences(ctx context.Context, prefer []string) error {
	_, err := HttpPostJSON[httpUnit](ctx, c, "/api/v1/terminal/quota/preferences", SetQuotaPreferencesRequest{Prefer: prefer})
	return err
}

func (c *HttpDaemonClient) SetQuotaPreferred(ctx context.Context, profileID string, preferred bool) error {
	_, err := HttpPostJSON[httpUnit](ctx, c, "/api/v1/terminal/quota/preferred", SetQuotaPreferredRequest{ProfileID: profileID, Preferred: preferred})
	return err
}

func (c *HttpDaemonClient) CheckAvailability(ctx context.Context) error {
	_, err := HttpPostEmpty[httpUnit](ctx, c, "/api/v1/terminal/availability/check")
	return err
}

func (c *HttpDaemonClient) HostCapacity(ctx context.Context) ([]core.HostCapacityRow, error) {
	body, err := HttpGetJSON[daemonBody[[]core.HostCapacityRow]](ctx, c, "/api/v1/terminal/capacity")
	return body.value, err
}

func (c *HttpDaemonClient) RefreshCapacity(ctx context.Context) error {
	_, err := HttpPostEmpty[httpUnit](ctx, c, "/api/v1/terminal/capacity/refresh")
	return err
}

// RefreshQuotaQuery is the query of a Refresh of all quota. The ID travels
// in the query, not a body: an older client sends none, and a daemon answers
// a JSON body without a JSON content type with 415.
type RefreshQuotaQuery struct {
	// RequestID is as in ProbeQuotaProfilesRequest.
	RequestID string `json:"request_id,omitempty"`
}

// QuotaRefreshReceipt is what a daemon answers a Refresh of all quota that
// carried a request ID: the daemon that took the request in, as the runtime
// feed names it (QuotaCycles.Incarnation), and the cycles it had finished
// when it first did. The request ends when that daemon finishes one more. A
// repeat of the request gets the first one's receipt.
type QuotaRefreshReceipt struct {
	Incarnation string
	Cycles      uint64
}

// The receipt travels in response headers: the body stays null, which an
// older client requires.
const (
	QuotaReceiptIncarnationHeader = "x-mjolnir-quota-incarnation"
	QuotaReceiptCyclesHeader      = "x-mjolnir-quota-cycles"
)

// WriteHeader writes r as response headers.
func (r QuotaRefreshReceipt) WriteHeader(header http.Header) {
	header.Set(QuotaReceiptIncarnationHeader, r.Incarnation)
	header.Set(QuotaReceiptCyclesHeader, strconv.FormatUint(r.Cycles, 10))
}

// quotaReceiptFrom is the receipt in header: nil when the daemon sent none,
// as an older daemon does.
func quotaReceiptFrom(header http.Header) (*QuotaRefreshReceipt, error) {
	incarnation, cycles := header.Values(QuotaReceiptIncarnationHeader), header.Values(QuotaReceiptCyclesHeader)
	if len(incarnation) == 0 && len(cycles) == 0 {
		return nil, nil
	}
	if len(incarnation) != 1 || len(cycles) != 1 || incarnation[0] == "" {
		return nil, errors.New("the daemon's quota receipt is incomplete")
	}
	count, err := strconv.ParseUint(cycles[0], 10, 64)
	if err != nil {
		return nil, fmt.Errorf("the daemon's quota receipt has no cycle count: %w", err)
	}
	return &QuotaRefreshReceipt{Incarnation: incarnation[0], Cycles: count}, nil
}

// RefreshQuota asks the daemon to refresh quota under requestID ("" for
// none). The receipt is nil when the daemon sent none.
func (c *HttpDaemonClient) RefreshQuota(ctx context.Context, requestID string) (*QuotaRefreshReceipt, error) {
	var query [][2]string
	if requestID != "" {
		query = append(query, [2]string{"request_id", requestID})
	}
	_, header, err := httpJSONHeader[httpUnit](ctx, c, &httpRequest{
		method: http.MethodPost, path: "/api/v1/terminal/quota/refresh", query: core.FormURLEncodePairs(query),
	}, true)
	if err != nil {
		return nil, err
	}
	return quotaReceiptFrom(header)
}

func (c *HttpDaemonClient) ProbeQuotaProfiles(ctx context.Context, profileIDs []string, forced bool, requestID string) error {
	_, err := HttpPostJSON[httpUnit](ctx, c, "/api/v1/terminal/quota/probe",
		ProbeQuotaProfilesRequest{ProfileIDs: profileIDs, Forced: forced, RequestID: requestID})
	return err
}

func (c *HttpDaemonClient) SubagentOptions(ctx context.Context, profile string, model *string, harness *core.HarnessKind, config *core.Config) (core.SubagentOptions, error) {
	body, err := HttpPostJSON[daemonBody[core.SubagentOptions]](ctx, c, "/api/v1/terminal/subagent-options",
		SubagentOptionsRequest{Profile: profile, Model: model, Harness: harness, Config: config})
	return body.value, err
}

func (c *HttpDaemonClient) WarmProfileCapabilities(ctx context.Context, config core.Config) error {
	_, err := HttpPostJSON[httpUnit](ctx, c, "/api/v1/terminal/profile-capabilities/warm",
		WarmProfileCapabilitiesRequest{Config: config})
	return err
}

func (c *HttpDaemonClient) DraftProfileCapabilities(ctx context.Context, draft json.RawMessage) (DraftProfileCapabilitiesResponse, error) {
	body, err := HttpPostJSON[daemonBody[DraftProfileCapabilitiesResponse]](ctx, c, "/api/v1/terminal/profile-capabilities/draft", DraftProfileCapabilitiesRequest{Draft: draft})
	return body.value, err
}

func (c *HttpDaemonClient) RenameProfile(ctx context.Context, oldID, newID string) error {
	_, err := HttpPostJSON[httpUnit](ctx, c, "/api/v1/setup/profiles/rename", RenameProfileRequest{OldID: oldID, NewID: newID})
	return err
}

func (c *HttpDaemonClient) RenameTarget(ctx context.Context, oldID, newID string) error {
	_, err := HttpPostJSON[httpUnit](ctx, c, "/api/v1/setup/targets/rename", RenameTargetRequest{OldID: oldID, NewID: newID})
	return err
}
