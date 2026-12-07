// Port of mj-server/src/server/settings.rs.
//
// The viewer's Settings page under `/api/v1/settings`. These routes require a
// signed viewer cookie and can edit the user's configuration.
//
// The browser holds the draft and sends it back with every request, so the
// daemon keeps no per-browser state. Each page is rendered and each edit
// applied by the settings model the terminal uses (client/settings_*.go).
// Literal environment values never reach the browser; see the client's
// `hidden` settings helpers.
//
// A draft is a serde_json::Value, held as json.RawMessage (its object members
// keep their wire order, as serde_json's preserve_order does).

package server

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// maxSettingsBodyBytes: a whole draft and its original travel with every
// save.
const maxSettingsBodyBytes = 1024 * 1024

// settingsDocument is a whole settings document: the stored original, the
// draft, and the rendered page.
type settingsDocument struct {
	Original json.RawMessage     `json:"original"`
	Draft    json.RawMessage     `json:"draft"`
	Page     client.SettingsPage `json:"page"`
}

// settingsPageRequest is the body of the page render. Rust:
// deny_unknown_fields.
type settingsPageRequest struct {
	Draft json.RawMessage `json:"draft"`
	Path  []string        `json:"path"`
}

// settingsPageResponse is a rendered page.
type settingsPageResponse struct {
	Page client.SettingsPage `json:"page"`
	// SubagentOptions is the draft's discovered sub-agent choices, which the
	// page refreshes while they are still being discovered.
	SubagentOptions json.RawMessage `json:"subagent_options"`
	ReviewerOptions json.RawMessage `json:"reviewer_options"`
}

// settingsEditRequest is the body of one edit. Edit is decoded through
// client.DecodeSettingsEdit. Rust: deny_unknown_fields.
type settingsEditRequest struct {
	Draft json.RawMessage `json:"draft"`
	// Page is the page the edit was made on.
	Page []string            `json:"page"`
	Edit client.SettingsEdit `json:"edit"`
}

// settingsEditResponse: a refused edit is an answer, not a failure: the draft
// comes back unchanged with the reason, which the page shows beside the
// setting.
type settingsEditResponse struct {
	Draft  json.RawMessage     `json:"draft"`
	Page   client.SettingsPage `json:"page"`
	Notice *string             `json:"notice,omitempty"`
	Error  *string             `json:"error,omitempty"`
}

// settingsSaveRequest is the body of a save. Rust: deny_unknown_fields.
type settingsSaveRequest struct {
	Original json.RawMessage `json:"original"`
	Draft    json.RawMessage `json:"draft"`
	// Page is the page to show once saved, when it still exists.
	Page []string `json:"page" serde:"default"`
}

func settingsDocumentOf(config *core.Config, page []string, capabilities *core.ProfileCapabilitiesSnapshot) settingsDocument {
	panic("unported: mj-server/src/server/settings.rs document")
}

func unreadable(err error) *apiError {
	panic("unported: mj-server/src/server/settings.rs unreadable")
}

// checkDraft: a draft is the stored shape of a configuration, an object.
func checkDraft(value json.RawMessage) error {
	panic("unported: mj-server/src/server/settings.rs check_draft")
}

// readSettings is `GET /api/v1/settings`.
func readSettings(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/settings.rs read_settings")
}

// discover fills in what the daemon has discovered for draft: the sub-agent
// model and effort choices. Their identity includes each profile's
// environment, which the browser's draft carries hidden, so they are computed
// on a copy with the stored values put back, and only the choices, which hold
// no secrets, are copied over. A selected model's efforts are discovered once
// it is selected, so warm is handed the draft. Returns what discovery could
// not reach.
func discover(draft *json.RawMessage, capabilities *core.ProfileCapabilitiesSnapshot, warm SubagentBackend) *string {
	panic("unported: mj-server/src/server/settings.rs discover")
}

func restoredProfileChangeNotice(before, after json.RawMessage, capabilities *core.ProfileCapabilitiesSnapshot) *string {
	panic("unported: mj-server/src/server/settings.rs restored_profile_change_notice")
}

// renderSettingsDraft renders path of a discovered draft, naming on the
// Sub-agents pages what discovery could not reach.
func renderSettingsDraft(draft json.RawMessage, path []string, unreachable *string) (client.SettingsPage, error) {
	panic("unported: mj-server/src/server/settings.rs render")
}

func capabilities(state *serverState) core.ProfileCapabilitiesSnapshot {
	panic("unported: mj-server/src/server/settings.rs capabilities")
}

func guardianGPUs(ctx context.Context, state *serverState, page []string) []core.GuardianGpuDevice {
	panic("unported: mj-server/src/server/settings.rs guardian_gpus")
}

// renderSettingsPage is `POST /api/v1/settings/page`. Extractors:
// Json<SettingsPageRequest> (body limit maxSettingsBodyBytes).
func renderSettingsPage(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/settings.rs render_settings_page")
}

// editSettings is `POST /api/v1/settings/edit`. Extractors:
// Json<SettingsEditRequest>.
func editSettings(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/settings.rs edit_settings")
}

func autoconfigureSettings(ctx context.Context, state *serverState, request settingsEditRequest) (settingsEditResponse, error) {
	panic("unported: mj-server/src/server/settings.rs autoconfigure_settings")
}

// saveSettings is `POST /api/v1/settings/save`. Extractors:
// Json<SettingsSaveRequest>.
func saveSettings(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/settings.rs save_settings")
}

func saveDraftSettings(ctx context.Context, request settingsSaveRequest, capabilities *core.ProfileCapabilitiesSnapshot) (settingsDocument, error) {
	panic("unported: mj-server/src/server/settings.rs save_draft_settings")
}

// pushKey is the VAPID public material only; the private key never leaves the
// data directory.
func pushKey(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/settings.rs push_key")
}

// pushDeviceQuery is the query of the push device status.
type pushDeviceQuery struct {
	Endpoint string `json:"endpoint"`
}

// pushDeviceStatus is `GET /api/v1/push/status`. Extractors:
// Query<PushDeviceQuery>.
func pushDeviceStatus(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/settings.rs push_device_status")
}
