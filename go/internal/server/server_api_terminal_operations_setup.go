// Port of mj-server/src/server/api/terminal_operations/setup.rs.

package server

import (
	"context"
	"net/http"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// SetupOperations are the setup, configuration, capacity and quota operations
// the daemon runs for the terminal.
//
// Rust's `warm_profile_capabilities` is SetupWarmProfileCapabilities here: a
// Go type cannot have two methods of one name, and the daemon's backend
// implements this trait and SubagentBackend (whose `WarmProfileCapabilities`
// takes a configuration) on one value.
type SetupOperations interface {
	Config(ctx context.Context) (core.Config, error)
	FirstRunSetupDue(ctx context.Context) (bool, error)
	// RunFirstRunSetup answers nil when no setup was due.
	RunFirstRunSetup(ctx context.Context, request client.RunFirstRunSetupRequest, shutdown context.Context) (*client.FirstRunSetupReport, error)
	RunDoctor(ctx context.Context) ([]string, error)
	SaveSetup(ctx context.Context, request client.SaveSetupRequest) (core.Config, error)
	APICredential(ctx context.Context) (string, error)
	WebAccess(ctx context.Context) (client.WebViewerAccess, error)
	RecoverWebViewer(ctx context.Context, request client.RecoverWebViewerRequest) error
	InspectWebListener(ctx context.Context) ([]client.WebListenerProcess, error)
	SaveSpinnerStyle(ctx context.Context, request client.SaveSpinnerStyleRequest) error
	CheckAvailability(ctx context.Context) error
	HostCapacity(ctx context.Context) ([]core.HostCapacityRow, error)
	RefreshCapacity(ctx context.Context) error
	RefreshQuota(ctx context.Context) error
	SetQuotaPreferred(ctx context.Context, request client.SetQuotaPreferredRequest) error
	ProbeQuotaProfiles(ctx context.Context, request client.ProbeQuotaProfilesRequest) error
	SubagentOptions(ctx context.Context, request client.SubagentOptionsRequest) (core.SubagentOptions, error)
	SetupWarmProfileCapabilities(ctx context.Context, request client.WarmProfileCapabilitiesRequest) error
	RenameProfile(ctx context.Context, request client.RenameProfileRequest) error
	RenameTarget(ctx context.Context, request client.RenameTargetRequest) error
}

// setupRoutes is the setup route table.
//
// The routes, exactly as Rust's `Router` declares them (path => METHOD handler [layers]);
// the Go handler is the camelCase of the Rust name (a handler renamed to avoid a collision says so in its doc):
//
//	/setup/configuration => GET config
//	/setup/first-run/due => GET first_run_setup_due
//	/setup/first-run => POST run_first_run_setup
//	/setup/doctor => POST run_doctor
//	/setup/save => POST save_setup
//	/terminal/api-credential => GET api_credential
//	/terminal/web-viewer/access => GET web_access
//	/terminal/web-viewer/recover => POST recover_web_viewer
//	/terminal/web-viewer/listeners => GET inspect_web_listener
//	/terminal/spinner-style => POST save_spinner_style
//	/terminal/quota/preferences => POST set_quota_preferences
//	/terminal/quota/preferred => POST set_quota_preferred
//	/terminal/availability/check => POST check_availability
//	/terminal/capacity => GET host_capacity
//	/terminal/capacity/refresh => POST refresh_capacity
//	/terminal/quota/refresh => POST refresh_quota
//	/terminal/quota/probe => POST probe_quota_profiles
//	/terminal/subagent-options => POST subagent_options
//	/terminal/profile-capabilities/warm => POST warm_profile_capabilities
//	/setup/profiles/rename => POST rename_profile
//	/setup/targets/rename => POST rename_target
func setupRoutes() *Router {
	return NewRouter().
		Route(http.MethodGet, "/setup/configuration", setupConfig).
		Route(http.MethodGet, "/setup/first-run/due", firstRunSetupDue).
		Route(http.MethodPost, "/setup/first-run", runFirstRunSetup).
		Route(http.MethodPost, "/setup/doctor", runDoctor).
		Route(http.MethodPost, "/setup/save", saveSetup).
		Route(http.MethodGet, "/terminal/api-credential", apiCredential).
		Route(http.MethodGet, "/terminal/web-viewer/access", webAccess).
		Route(http.MethodPost, "/terminal/web-viewer/recover", recoverWebViewer).
		Route(http.MethodGet, "/terminal/web-viewer/listeners", inspectWebListener).
		Route(http.MethodPost, "/terminal/spinner-style", saveSpinnerStyle).
		Route(http.MethodPost, "/terminal/quota/preferences", setQuotaPreferences).
		Route(http.MethodPost, "/terminal/quota/preferred", setQuotaPreferred).
		Route(http.MethodPost, "/terminal/availability/check", checkAvailability).
		Route(http.MethodGet, "/terminal/capacity", hostCapacity).
		Route(http.MethodPost, "/terminal/capacity/refresh", refreshCapacity).
		Route(http.MethodPost, "/terminal/quota/refresh", refreshQuota).
		Route(http.MethodPost, "/terminal/quota/probe", probeQuotaProfiles).
		Route(http.MethodPost, "/terminal/subagent-options", setupSubagentOptions).
		Route(http.MethodPost, "/terminal/profile-capabilities/warm", warmProfileCapabilities).
		Route(http.MethodPost, "/setup/profiles/rename", renameProfile).
		Route(http.MethodPost, "/setup/targets/rename", renameTarget)
}

// Each handler is `Json<Request>` in, `Json<Reply>` out.

func setupConfig(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/setup.rs config")
}

func firstRunSetupDue(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/setup.rs first_run_setup_due")
}

func runFirstRunSetup(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/setup.rs run_first_run_setup")
}

func runDoctor(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/setup.rs run_doctor")
}

func saveSetup(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/setup.rs save_setup")
}

func apiCredential(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/setup.rs api_credential")
}

func webAccess(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/setup.rs web_access")
}

func recoverWebViewer(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/setup.rs recover_web_viewer")
}

func inspectWebListener(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/setup.rs inspect_web_listener")
}

func saveSpinnerStyle(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/setup.rs save_spinner_style")
}

// setQuotaPreferences accepts and ignores its body (a removed setting kept so
// an older `mj` still gets an answer); it takes no state.
func setQuotaPreferences(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/setup.rs set_quota_preferences")
}

func setQuotaPreferred(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/setup.rs set_quota_preferred")
}

func checkAvailability(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/setup.rs check_availability")
}

func hostCapacity(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/setup.rs host_capacity")
}

func refreshCapacity(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/setup.rs refresh_capacity")
}

func refreshQuota(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/setup.rs refresh_quota")
}

func probeQuotaProfiles(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/setup.rs probe_quota_profiles")
}

// setupSubagentOptions is the terminal route (Rust's private
// `subagent_options`).
func setupSubagentOptions(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/setup.rs subagent_options")
}

func warmProfileCapabilities(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/setup.rs warm_profile_capabilities")
}

func renameProfile(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/setup.rs rename_profile")
}

func renameTarget(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/terminal_operations/setup.rs rename_target")
}
