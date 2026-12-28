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
	SaveSetup(ctx context.Context, request client.SaveSetupRequest) (client.SetupSaveResult, error)
	APICredential(ctx context.Context) (string, error)
	WebAccess(ctx context.Context) (client.WebViewerAccess, error)
	RecoverWebViewer(ctx context.Context, request client.RecoverWebViewerRequest) error
	InspectWebListener(ctx context.Context) ([]client.WebListenerProcess, error)
	SaveSpinnerStyle(ctx context.Context, request client.SaveSpinnerStyleRequest) error
	CheckAvailability(ctx context.Context) error
	HostCapacity(ctx context.Context) ([]core.HostCapacityRow, error)
	RefreshCapacity(ctx context.Context) error
	RefreshQuota(ctx context.Context, requestID string) (*client.QuotaRefreshReceipt, error)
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
//	/terminal/viewer-session => POST issue_viewer_session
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
		Route(http.MethodPost, "/terminal/viewer-session", issueViewerSession).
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
		Route(http.MethodPost, "/terminal/profile-capabilities/draft", draftProfileCapabilities).
		Route(http.MethodPost, "/setup/profiles/rename", renameProfile).
		Route(http.MethodPost, "/setup/targets/rename", renameTarget)
}

// Each handler is `Json<Request>` in, `Json<Reply>` out.

func setupConfig(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	return runTerminalRead(ctx, state, backend.Config)
}

func firstRunSetupDue(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	return runTerminalRead(ctx, state, backend.FirstRunSetupDue)
}

func runFirstRunSetup(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	request, err := ExtractJSON[client.RunFirstRunSetupRequest](r, false)
	if err != nil {
		return nil, err
	}
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	report, err := backend.RunFirstRunSetup(ctx, request, state.shutdown)
	if err != nil {
		return nil, err
	}
	return JSONResponse(http.StatusOK, report), nil
}

func runDoctor(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	return runTerminalRead(ctx, state, backend.RunDoctor)
}

func saveSetup(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	request, err := ExtractJSON[client.SaveSetupRequest](r, false)
	if err != nil {
		return nil, err
	}
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	return runAdmittedMutation(ctx, state, "setup save", func(ctx context.Context) (*Response, error) {
		result, err := backend.SaveSetup(ctx, request)
		if err != nil {
			return nil, err
		}
		response := JSONResponse(http.StatusOK, result.Config)
		if result.Receipt != nil {
			result.Receipt.WriteHeader(response.Header)
		}
		return response, nil
	})
}

func apiCredential(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	return runTerminalRead(ctx, state, backend.APICredential)
}

func webAccess(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	return runTerminalRead(ctx, state, backend.WebAccess)
}

// issueViewerSession signs a local client in as a viewer: the answer sets the
// same session cookie the six-digit code earns at /auth/session. It is how the
// desktop app signs in to the daemon on its own computer. The app reaches this
// listener with the loopback credential `mj daemon endpoint` prints, which
// already allows everything a viewer can do, so the cookie grants nothing new.
// It does not wait for the web viewer's own listener, which may still be
// starting, or may never start when its port is taken or it is turned off.
func issueViewerSession(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	response, err := issueSessionCookie(state, http.StatusNoContent)
	if err != nil {
		return nil, err
	}
	response.Header.Set("Cache-Control", "no-store")
	return response, nil
}

func recoverWebViewer(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	request, err := ExtractJSON[client.RecoverWebViewerRequest](r, false)
	if err != nil {
		return nil, err
	}
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	return runAdmittedMutation(ctx, state, "web viewer recovery", func(ctx context.Context) (*Response, error) {
		if err := backend.RecoverWebViewer(ctx, request); err != nil {
			return nil, err
		}
		return JSONResponse(http.StatusOK, nil), nil
	})
}

func inspectWebListener(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	return runTerminalRead(ctx, state, backend.InspectWebListener)
}

func saveSpinnerStyle(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	request, err := ExtractJSON[client.SaveSpinnerStyleRequest](r, false)
	if err != nil {
		return nil, err
	}
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	return runAdmittedMutation(ctx, state, "spinner style setting", func(ctx context.Context) (*Response, error) {
		if err := backend.SaveSpinnerStyle(ctx, request); err != nil {
			return nil, err
		}
		return JSONResponse(http.StatusOK, nil), nil
	})
}

// setQuotaPreferences accepts and ignores its body (a removed setting kept so
// an older `mj` still gets an answer); it takes no state.
func setQuotaPreferences(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	if _, err := ExtractJSON[client.SetQuotaPreferencesRequest](r, false); err != nil {
		return nil, err
	}
	return JSONResponse(http.StatusOK, nil), nil
}

func setQuotaPreferred(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	request, err := ExtractJSON[client.SetQuotaPreferredRequest](r, false)
	if err != nil {
		return nil, err
	}
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	return runAdmittedMutation(ctx, state, "quota preferred profile", func(ctx context.Context) (*Response, error) {
		if err := backend.SetQuotaPreferred(ctx, request); err != nil {
			return nil, err
		}
		return JSONResponse(http.StatusOK, nil), nil
	})
}

func checkAvailability(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	return runTerminalRead(ctx, state, func(ctx context.Context) (*struct{}, error) {
		return nil, backend.CheckAvailability(ctx)
	})
}

func hostCapacity(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	return runTerminalRead(ctx, state, backend.HostCapacity)
}

func refreshCapacity(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	return runAdmittedMutation(ctx, state, "host capacity refresh", func(ctx context.Context) (*Response, error) {
		if err := backend.RefreshCapacity(ctx); err != nil {
			return nil, err
		}
		return JSONResponse(http.StatusOK, nil), nil
	})
}

// validateQuotaRequestID refuses an ID a client could not have made by the
// rules of every other ID in the API. "" is no ID.
func validateQuotaRequestID(id string) error {
	if id == "" {
		return nil
	}
	return validatePublicIDField("request_id", id)
}

func refreshQuota(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	// An older client sends no query, so none means no request ID.
	query, err := ExtractQuery[client.RefreshQuotaQuery](r, false)
	if err != nil {
		return nil, err
	}
	if err := validateQuotaRequestID(query.RequestID); err != nil {
		return nil, err
	}
	return runAdmittedMutation(ctx, state, "quota refresh", func(ctx context.Context) (*Response, error) {
		receipt, err := backend.RefreshQuota(ctx, query.RequestID)
		if err != nil {
			return nil, err
		}
		response := JSONResponse(http.StatusOK, nil)
		if receipt != nil {
			receipt.WriteHeader(response.Header)
		}
		return response, nil
	})
}

func probeQuotaProfiles(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	request, err := ExtractJSON[client.ProbeQuotaProfilesRequest](r, false)
	if err != nil {
		return nil, err
	}
	if err := validateQuotaRequestID(request.RequestID); err != nil {
		return nil, err
	}
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	return runAdmittedMutation(ctx, state, "quota profile probe", func(ctx context.Context) (*Response, error) {
		if err := backend.ProbeQuotaProfiles(ctx, request); err != nil {
			return nil, err
		}
		return JSONResponse(http.StatusOK, nil), nil
	})
}

// setupSubagentOptions is the terminal route (Rust's private
// `subagent_options`).
func setupSubagentOptions(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	request, err := ExtractJSON[client.SubagentOptionsRequest](r, false)
	if err != nil {
		return nil, err
	}
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	return runTerminalRead(ctx, state, func(ctx context.Context) (core.SubagentOptions, error) {
		return backend.SubagentOptions(ctx, request)
	})
}

// The old warm endpoint must keep returning JSON null for older dashboards.
func warmProfileCapabilities(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	request, err := ExtractJSON[client.WarmProfileCapabilitiesRequest](r, false)
	if err != nil {
		return nil, err
	}
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	return runTerminalRead(ctx, state, func(ctx context.Context) (*struct{}, error) {
		return nil, backend.SetupWarmProfileCapabilities(ctx, request)
	})
}

func draftProfileCapabilities(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	request, err := ExtractJSON[client.DraftProfileCapabilitiesRequest](r, false)
	if err != nil {
		return nil, err
	}
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	return runTerminalRead(ctx, state, func(ctx context.Context) (client.DraftProfileCapabilitiesResponse, error) {
		draft, err := settingsValue(request.Draft)
		if err != nil {
			return client.DraftProfileCapabilitiesResponse{}, err
		}
		if err := checkDraft(draft); err != nil {
			return client.DraftProfileCapabilitiesResponse{}, err
		}
		_, config, err := resolveDiscoveryDraft(draft)
		if err != nil {
			return client.DraftProfileCapabilitiesResponse{}, err
		}
		if err := backend.SetupWarmProfileCapabilities(ctx, client.WarmProfileCapabilitiesRequest{Config: config}); err != nil {
			return client.DraftProfileCapabilitiesResponse{}, err
		}
		return client.DraftProfileCapabilitiesResponse{Keys: core.DaemonCapabilityKeys(&config)}, nil
	})
}

func renameProfile(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	request, err := ExtractJSON[client.RenameProfileRequest](r, false)
	if err != nil {
		return nil, err
	}
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	return runAdmittedMutation(ctx, state, "profile rename", func(ctx context.Context) (*Response, error) {
		if err := backend.RenameProfile(ctx, request); err != nil {
			return nil, err
		}
		return JSONResponse(http.StatusOK, nil), nil
	})
}

func renameTarget(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	request, err := ExtractJSON[client.RenameTargetRequest](r, false)
	if err != nil {
		return nil, err
	}
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	return runAdmittedMutation(ctx, state, "target rename", func(ctx context.Context) (*Response, error) {
		if err := backend.RenameTarget(ctx, request); err != nil {
			return nil, err
		}
		return JSONResponse(http.StatusOK, nil), nil
	})
}
