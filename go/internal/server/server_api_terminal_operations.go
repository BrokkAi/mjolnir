// Port of mj-server/src/server/api/terminal_operations.rs.
//
// The operations the terminal `mj` runs through the daemon's HTTP API instead
// of in its own process. They are authenticated by the loopback credential
// (terminalAuth), not the API bearer token.

package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"reflect"
	"sync"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// terminalOperationRoutes is the terminal operation route table: the routes
// below plus the machines, setup, repositories and streams modules', all
// behind terminalAuth.
//
// The routes, exactly as Rust's `Router` declares them (path => METHOD handler [layers]);
// the Go handler is the camelCase of the Rust name (a handler renamed to avoid a collision says so in its doc):
//
//	/telemetry/client-crash => POST client_crash
//	/sessions/{id}/interrupt-all => POST interrupt_all
//	/sessions/{id}/commands => POST submit_session_command
//	/sessions/{id}/startup-prompts => POST queue_startup_prompt
//	/sessions/{id}/startup-prompts/{command_id} => DELETE withdraw_startup_prompt
//	/sessions/{id}/startup-prompts/outcomes => POST startup_prompt_outcomes
//	/sessions/{id}/sync => POST sync_session
//	/sessions/{id}/elicitations/{elicitation_id}/respond => POST respond_elicitation
//	/sessions/{id}/abandoned-prompts => POST record_abandoned_prompt
//	/sessions/lifecycle/start => POST start_session_lifecycle
//	/sessions/lifecycle/wait => POST wait_session_lifecycle
//	/sessions/{id}/lifecycle/suspend-preflight => POST suspend_preflight
//	/sessions/{id}/lifecycle/suspend => POST suspend_session_with_consent
//	/sessions/{id}/lifecycle/restart => POST restart_session_with_ack
//	/sessions/create => POST start_create_session
//	/sessions/{id}/create/wait => POST wait_create_session
//	/sessions/{id}/lifecycle/resume => POST resume_session
//	/sessions/{id}/lifecycle/move => POST move_session
//	/sessions/{id}/move-sources => POST move_sources
//	/sessions/{id}/lifecycle/destroy-stopped => POST destroy_stopped_session
//	/sessions/{id}/lifecycle/force-destroy => POST force_destroy_session
//	/sessions/{id}/lifecycle/cancel => POST cancel_lifecycle
//	/sessions/{id}/move/cancel => POST cancel_move
//	/sessions/import => POST import_session [DefaultBodyLimit::disable()]
//	/audio/transcription-available => GET transcription_available
//	/audio/transcribe => POST transcribe_audio [named_body_limit(25 * 1024 * 1024)]
func terminalOperationRoutes(state *serverState) *Router {
	return NewRouter().
		Merge(machinesRoutes()).
		Merge(setupRoutes()).
		Merge(repositoriesRoutes()).
		Merge(streamsRoutes()).
		Route(http.MethodPost, "/telemetry/client-crash", clientCrash).
		Route(http.MethodPost, "/sessions/{id}/interrupt-all", interruptAll).
		Route(http.MethodPost, "/sessions/{id}/commands", submitSessionCommand).
		Route(http.MethodPost, "/sessions/{id}/startup-prompts", queueStartupPrompt).
		Route(http.MethodDelete, "/sessions/{id}/startup-prompts/{command_id}", withdrawStartupPrompt).
		Route(http.MethodPost, "/sessions/{id}/startup-prompts/outcomes", startupPromptOutcomes).
		Route(http.MethodPost, "/sessions/{id}/sync", syncSession).
		Route(http.MethodPost, "/sessions/{id}/elicitations/{elicitation_id}/respond", terminalRespondElicitation).
		Route(http.MethodPost, "/sessions/{id}/abandoned-prompts", recordAbandonedPrompt).
		Route(http.MethodPost, "/sessions/lifecycle/start", startSessionLifecycle).
		Route(http.MethodPost, "/sessions/lifecycle/wait", waitSessionLifecycle).
		Route(http.MethodPost, "/sessions/{id}/lifecycle/suspend-preflight", terminalSuspendPreflight).
		Route(http.MethodPost, "/sessions/{id}/lifecycle/suspend", suspendSessionWithConsent).
		Route(http.MethodPost, "/sessions/{id}/lifecycle/restart", restartSessionWithAck).
		Route(http.MethodPost, "/sessions/create", startCreateSession).
		Route(http.MethodPost, "/sessions/{id}/create/wait", waitCreateSession).
		Route(http.MethodPost, "/sessions/{id}/lifecycle/resume", resumeSession).
		Route(http.MethodPost, "/sessions/{id}/lifecycle/move", moveSession).
		Route(http.MethodPost, "/sessions/{id}/move-sources", moveSources).
		Route(http.MethodPost, "/sessions/{id}/lifecycle/destroy-stopped", destroyStoppedSession).
		Route(http.MethodPost, "/sessions/{id}/lifecycle/force-destroy", forceDestroySession).
		Route(http.MethodPost, "/sessions/{id}/lifecycle/cancel", cancelLifecycle).
		Route(http.MethodPost, "/sessions/{id}/move/cancel", cancelMove).
		Layer(namedBodyLimit(client.MaxFrameBytes)).
		Route(http.MethodPost, "/sessions/import", importSession, disableBodyLimit).
		Route(http.MethodGet, "/audio/transcription-available", transcriptionAvailable).
		// OpenAI documents a 25 MB transcription upload limit.
		// https://developers.openai.com/api/docs/guides/speech-to-text
		Route(http.MethodPost, "/audio/transcribe", transcribeAudio, namedBodyLimit(25*1024*1024)).
		RouteLayer(terminalAuth)
}

// terminalAuth requires the loopback credential (requireTerminal) on every
// terminal operation route.
func terminalAuth(state *serverState, r *http.Request, next Next) (*Response, error) {
	if err := requireTerminal(state, r.Header); err != nil {
		return nil, err
	}
	recordClientSSHAgent(r.Header)
	return next(r), nil
}

// TerminalOperations is what the daemon implements for the terminal. It
// includes the machine, setup, repository and stream operations (Rust's
// supertraits).
type TerminalOperations interface {
	MachinesOperations
	SetupOperations
	RepositoriesOperations
	TerminalStreams
	// TerminalTranscriptionStatus says what would transcribe a recording made
	// in a session of preferredProfile.
	TerminalTranscriptionStatus(ctx context.Context, preferredProfile string) (client.TranscriptionStatus, error)
	TerminalTranscribeAudio(ctx context.Context, preferredProfile string, bytes []byte) (string, error)
	TerminalRefreshImportedSession(ctx context.Context)
	TerminalInterruptAll(ctx context.Context, sessionID string) (client.InterruptAllResult, error)
	TerminalSubmitSessionCommand(ctx context.Context, sessionID string, request client.SessionCommandRequest) (uint64, error)
	TerminalQueueStartupPrompt(ctx context.Context, sessionID string, request client.StartupPromptRequest) error
	TerminalWithdrawStartupPrompt(ctx context.Context, sessionID, commandID string) (bool, error)
	TerminalStartupPromptOutcomes(ctx context.Context, sessionID string, request client.StartupPromptOutcomesRequest) (map[string]wiretypes.StartupPromptOutcome, error)
	TerminalSyncSession(ctx context.Context, sessionID string) error
	TerminalRespondElicitation(ctx context.Context, sessionID, elicitationID string, request core.ElicitationResponse) error
	TerminalRecordAbandonedPrompt(ctx context.Context, sessionID string, request client.AbandonedPromptRequest) error
	TerminalStartSessionLifecycle(ctx context.Context, request client.SessionLifecycleRequest) (client.LifecycleReceipt, error)
	TerminalWaitSessionLifecycle(ctx context.Context, request client.LifecycleReceipt) (client.LifecycleCompletion, error)
	TerminalSuspendPreflight(ctx context.Context, sessionID string, request client.SuspendPreflightRequest) (core.SuspendPreflight, error)
	TerminalSuspendSessionWithConsent(ctx context.Context, sessionID string, request core.SuspendConsent) error
	TerminalRestartSessionWithAck(ctx context.Context, sessionID string, request client.RestartSessionRequest) error
	TerminalStartCreateSession(ctx context.Context, request client.CreateSessionRequest) (client.RegisteredSession, error)
	TerminalWaitCreateSession(ctx context.Context, sessionID string) error
	TerminalResumeSession(ctx context.Context, request client.ResumeSessionRequest) error
	TerminalMoveSession(ctx context.Context, request core.MoveSessionRequest) (core.MoveOutcome, error)
	TerminalMoveSources(ctx context.Context, sessionID string, request client.MoveSourcesRequest) ([]core.RetainedMoveSource, error)
	TerminalDestroyStoppedSession(ctx context.Context, sessionID string) error
	TerminalForceDestroySession(ctx context.Context, sessionID string) error
	TerminalCancelLifecycle(ctx context.Context, sessionID string) error
	// TerminalCancelMove cancels only the Move the request names, never an
	// unrelated lifecycle.
	TerminalCancelMove(ctx context.Context, sessionID string, operationID *string) error
}

// interruptAll is `POST /api/v1/sessions/{id}/interrupt-all`: Path<String>.
func interruptAll(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	sessionID := r.PathValue("id")
	return dashboardMutation(ctx, state, "interrupt session work", func(ctx context.Context, backend DashboardBackend) (*Response, error) {
		result, err := backend.TerminalInterruptAll(ctx, sessionID)
		if err != nil {
			return nil, err
		}
		return JSONResponse(http.StatusOK, result), nil
	})
}

// submitSessionCommand: Path<String>, Json<client.SessionCommandRequest>.
func submitSessionCommand(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	sessionID := r.PathValue("id")
	request, err := ExtractJSON[client.SessionCommandRequest](r, false)
	if err != nil {
		return nil, err
	}
	return dashboardMutation(ctx, state, "session command", func(ctx context.Context, backend DashboardBackend) (*Response, error) {
		ordinal, err := backend.TerminalSubmitSessionCommand(ctx, sessionID, request)
		if err != nil {
			return nil, err
		}
		return JSONResponse(http.StatusOK, ordinal), nil
	})
}

// queueStartupPrompt: Path<String>, Json<client.StartupPromptRequest>.
func queueStartupPrompt(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	sessionID := r.PathValue("id")
	request, err := ExtractJSON[client.StartupPromptRequest](r, false)
	if err != nil {
		return nil, err
	}
	return dashboardMutation(ctx, state, "startup prompt", func(ctx context.Context, backend DashboardBackend) (*Response, error) {
		if err := backend.TerminalQueueStartupPrompt(ctx, sessionID, request); err != nil {
			var conflict wiretypes.StartupPromptIdentityConflict
			if errors.As(err, &conflict) {
				code := client.StartupPromptIdentityConflictCode
				return nil, ApiFailureConflict(err.Error()).WithCode(&code)
			}
			return nil, err
		}
		return StatusResponse(http.StatusNoContent), nil
	})
}

// withdrawStartupPrompt: Path<(String, String)>.
func withdrawStartupPrompt(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	sessionID, commandID := r.PathValue("id"), r.PathValue("command_id")
	return dashboardMutation(ctx, state, "withdraw startup prompt", func(ctx context.Context, backend DashboardBackend) (*Response, error) {
		withdrawn, err := backend.TerminalWithdrawStartupPrompt(ctx, sessionID, commandID)
		if err != nil {
			return nil, err
		}
		return JSONResponse(http.StatusOK, withdrawn), nil
	})
}

// startupPromptOutcomes: Path<String>, Json<client.StartupPromptOutcomesRequest>.
func startupPromptOutcomes(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	sessionID := r.PathValue("id")
	request, err := ExtractJSON[client.StartupPromptOutcomesRequest](r, false)
	if err != nil {
		return nil, err
	}
	if len(request.CommandIDs) > 128 {
		return nil, ApiFailureBadRequestf("request at most 128 startup prompt outcomes")
	}
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	outcomes, err := backend.TerminalStartupPromptOutcomes(ctx, sessionID, request)
	if err != nil {
		return nil, err
	}
	return JSONResponse(http.StatusOK, emptyCollection(outcomes)), nil
}

// syncSession: Path<String>.
func syncSession(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	sessionID := r.PathValue("id")
	return dashboardMutation(ctx, state, "sync session", func(ctx context.Context, backend DashboardBackend) (*Response, error) {
		if err := backend.TerminalSyncSession(ctx, sessionID); err != nil {
			return nil, err
		}
		return StatusResponse(http.StatusNoContent), nil
	})
}

// terminalRespondElicitation is the terminal route (Rust's private
// `respond_elicitation`): Path<(String, String)>,
// Json<core.ElicitationResponse>.
func terminalRespondElicitation(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	sessionID, elicitationID := r.PathValue("id"), r.PathValue("elicitation_id")
	request, err := ExtractJSON[core.ElicitationResponse](r, false)
	if err != nil {
		return nil, err
	}
	return dashboardMutation(ctx, state, "elicitation response", func(ctx context.Context, backend DashboardBackend) (*Response, error) {
		if err := backend.TerminalRespondElicitation(ctx, sessionID, elicitationID, request); err != nil {
			return nil, err
		}
		return StatusResponse(http.StatusNoContent), nil
	})
}

// recordAbandonedPrompt: Path<String>, Json<client.AbandonedPromptRequest>.
func recordAbandonedPrompt(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	sessionID := r.PathValue("id")
	request, err := ExtractJSON[client.AbandonedPromptRequest](r, false)
	if err != nil {
		return nil, err
	}
	return dashboardMutation(ctx, state, "abandoned prompt", func(ctx context.Context, backend DashboardBackend) (*Response, error) {
		if err := backend.TerminalRecordAbandonedPrompt(ctx, sessionID, request); err != nil {
			return nil, err
		}
		return StatusResponse(http.StatusNoContent), nil
	})
}

// startSessionLifecycle: Json<client.SessionLifecycleRequest>.
func startSessionLifecycle(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	request, err := extractJSONWith(r, client.UnmarshalSessionLifecycleRequestJSON)
	if err != nil {
		return nil, err
	}
	recordRequestSession(ctx, client.SessionLifecycleRequestSessionID(request))
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	receipt, err := backend.TerminalStartSessionLifecycle(ctx, request)
	if err != nil {
		return nil, err
	}
	return JSONResponse(http.StatusOK, receipt), nil
}

// waitSessionLifecycle: Json<client.LifecycleReceipt>.
func waitSessionLifecycle(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	request, err := ExtractJSON[client.LifecycleReceipt](r, false)
	if err != nil {
		return nil, err
	}
	recordRequestSession(ctx, request.SessionID)
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	completion, err := untilShutdown(ctx, state, shutdownFailure(state), func(ctx context.Context) (client.LifecycleCompletion, error) {
		return backend.TerminalWaitSessionLifecycle(ctx, request)
	})
	if err != nil {
		return nil, err
	}
	return JSONResponse(http.StatusOK, completion), nil
}

// terminalSuspendPreflight is the terminal route (Rust's private
// `suspend_preflight`): Path<String>, Json<client.SuspendPreflightRequest>.
func terminalSuspendPreflight(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	sessionID := r.PathValue("id")
	request, err := ExtractJSON[client.SuspendPreflightRequest](r, false)
	if err != nil {
		return nil, err
	}
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	preflight, err := untilShutdown(ctx, state, shutdownFailure(state), func(ctx context.Context) (core.SuspendPreflight, error) {
		return backend.TerminalSuspendPreflight(ctx, sessionID, request)
	})
	if err != nil {
		return nil, err
	}
	preflight.Localize(requestLocalizer(ctx))
	return JSONResponse(http.StatusOK, preflight), nil
}

// suspendSessionWithConsent: Path<String>, Json<core.SuspendConsent>.
func suspendSessionWithConsent(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	sessionID := r.PathValue("id")
	request, err := ExtractJSON[core.SuspendConsent](r, false)
	if err != nil {
		return nil, err
	}
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	if err := backend.TerminalSuspendSessionWithConsent(ctx, sessionID, request); err != nil {
		return nil, err
	}
	return StatusResponse(http.StatusNoContent), nil
}

// restartSessionWithAck: Path<String>, Json<client.RestartSessionRequest>.
func restartSessionWithAck(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	sessionID := r.PathValue("id")
	request, err := ExtractJSON[client.RestartSessionRequest](r, false)
	if err != nil {
		return nil, err
	}
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	if err := backend.TerminalRestartSessionWithAck(ctx, sessionID, request); err != nil {
		return nil, err
	}
	return StatusResponse(http.StatusNoContent), nil
}

// startCreateSession: Json<client.CreateSessionRequest>.
func startCreateSession(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	request, err := ExtractJSON[client.CreateSessionRequest](r, false)
	if err != nil {
		return nil, err
	}
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	// The runtime takes its admission at registration. Retain it through
	// durable publication even when the HTTP client disconnects.
	registered, err := runDetached(ctx, "session creation", func(ctx context.Context) (client.RegisteredSession, error) {
		return backend.TerminalStartCreateSession(ctx, request)
	})
	if err != nil {
		return nil, err
	}
	return JSONResponse(http.StatusOK, registered), nil
}

// waitCreateSession: Path<String>.
func waitCreateSession(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	sessionID := r.PathValue("id")
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	if _, err := untilShutdown(ctx, state, shutdownFailure(state), func(ctx context.Context) (unit, error) {
		return unit{}, backend.TerminalWaitCreateSession(ctx, sessionID)
	}); err != nil {
		return nil, err
	}
	return StatusResponse(http.StatusNoContent), nil
}

// resumeSession: Path<String>, Json<client.ResumeSessionRequest>.
func resumeSession(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	sessionID := r.PathValue("id")
	request, err := ExtractJSON[client.ResumeSessionRequest](r, false)
	if err != nil {
		return nil, err
	}
	if request.SessionID != sessionID {
		return nil, ApiFailureBadRequestf("session id differs from request path")
	}
	recordRequestSession(ctx, request.SessionID)
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	if err := backend.TerminalResumeSession(ctx, request); err != nil {
		return nil, err
	}
	return StatusResponse(http.StatusNoContent), nil
}

// moveSession: Path<String>, Json<core.MoveSessionRequest>.
func moveSession(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	sessionID := r.PathValue("id")
	request, err := ExtractJSON[core.MoveSessionRequest](r, false)
	if err != nil {
		return nil, err
	}
	if request.Preparation.Selection.SessionID != sessionID {
		return nil, ApiFailureBadRequestf("session id differs from request path")
	}
	recordRequestSession(ctx, request.Preparation.Selection.SessionID)
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	outcome, err := backend.TerminalMoveSession(ctx, request)
	if err != nil {
		return nil, err
	}
	return JSONResponse(http.StatusOK, outcome), nil
}

// moveSources: Path<String>, Json<client.MoveSourcesRequest>.
func moveSources(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	sessionID := r.PathValue("id")
	request, err := ExtractJSON[client.MoveSourcesRequest](r, false)
	if err != nil {
		return nil, err
	}
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	sources, err := backend.TerminalMoveSources(ctx, sessionID, request)
	if err != nil {
		return nil, err
	}
	return JSONResponse(http.StatusOK, emptyCollection(sources)), nil
}

// destroyStoppedSession: Path<String>.
func destroyStoppedSession(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	sessionID := r.PathValue("id")
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	if _, err := runDetached(ctx, "destroy_stopped_session", func(ctx context.Context) (unit, error) {
		return unit{}, backend.TerminalDestroyStoppedSession(ctx, sessionID)
	}); err != nil {
		return nil, err
	}
	return StatusResponse(http.StatusNoContent), nil
}

// forceDestroySession: Path<String>.
func forceDestroySession(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	sessionID := r.PathValue("id")
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	if _, err := runDetached(ctx, "force_destroy_session", func(ctx context.Context) (unit, error) {
		return unit{}, backend.TerminalForceDestroySession(ctx, sessionID)
	}); err != nil {
		return nil, err
	}
	return StatusResponse(http.StatusNoContent), nil
}

// cancelLifecycle: Path<String>.
func cancelLifecycle(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	sessionID := r.PathValue("id")
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	if err := backend.TerminalCancelLifecycle(ctx, sessionID); err != nil {
		return nil, err
	}
	return StatusResponse(http.StatusNoContent), nil
}

// cancelMove: Path<String> and the raw body (an optional
// client.CancelMoveRequest; an empty body names no operation).
func cancelMove(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	body, err := ExtractBytes(r)
	if err != nil {
		return nil, err
	}
	subagents, err := backend(state)
	if err != nil {
		return nil, err
	}
	// `mj move --cancel` takes the ids `mj move` takes.
	sessionID, err := subagents.ResolveMessageTarget(ctx, r.PathValue("id"))
	if err != nil {
		return nil, ApiFailureFromError(ctx, err)
	}
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	var operationID *string
	if len(body) > 0 {
		// No content type is required: a client that omits it must still
		// deliver its operation id instead of silently dropping it.
		request, err := DecodeCancelMoveRequest(body)
		if err != nil {
			return nil, ApiFailureBadRequestf("invalid cancel move request: %v", err)
		}
		operationID = request.OperationID
	}
	if err := backend.TerminalCancelMove(ctx, sessionID, operationID); err != nil {
		return nil, err
	}
	return StatusResponse(http.StatusNoContent), nil
}

// transcriptionAvailable: Query<client.TranscriptionProfile>.
func transcriptionAvailable(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	profile, err := ExtractQuery[client.TranscriptionProfile](r, false)
	if err != nil {
		return nil, err
	}
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	status, err := backend.TerminalTranscriptionStatus(ctx, profile.PreferredProfile)
	if err != nil {
		return nil, err
	}
	return JSONResponse(http.StatusOK, status.Backend != client.TranscriptionBackendNone), nil
}

// transcriptionStatus is `GET /api/v1/viewer/audio/transcription-status`:
// Query<client.TranscriptionProfile>. It is transcriptionAvailable with the
// reason behind the answer, so a viewer can say that the first dictation
// downloads the local speech engine instead of only waiting for it.
func transcriptionStatus(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	profile, err := ExtractQuery[client.TranscriptionProfile](r, false)
	if err != nil {
		return nil, err
	}
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	status, err := backend.TerminalTranscriptionStatus(ctx, profile.PreferredProfile)
	if err != nil {
		return nil, err
	}
	return JSONResponse(http.StatusOK, status), nil
}

// transcribeAudio: Query<client.TranscriptionProfile> and the raw audio body.
func transcribeAudio(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	profile, err := ExtractQuery[client.TranscriptionProfile](r, false)
	if err != nil {
		return nil, err
	}
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	return untilShutdown(ctx, state, shutdownFailure(state), func(ctx context.Context) (*Response, error) {
		audio, err := ExtractBytes(r)
		if err != nil {
			// The extractor's refusal answers as it is, as Rust's
			// `Ok(refusal.into_response())` does.
			return ErrorResponse(ctx, err), nil
		}
		text, err := backend.TerminalTranscribeAudio(ctx, profile.PreferredProfile, audio)
		if err != nil {
			return nil, err
		}
		return JSONResponse(http.StatusOK, client.TranscriptionResponse{Text: text}), nil
	})
}

// shutdownFailure is the answer to terminal work a shutdown ended
// (`ApiFailure::shutdown`): a handoff when the daemon is being replaced,
// otherwise a plain refusal.
func shutdownFailure(state *serverState) func() error {
	return func() error { return apiFailureShutdown(state) }
}

// extractJSONWith is ExtractJSON for a type that decodes through its own
// function (a sealed interface plain decoding cannot fill).
func extractJSONWith[T any](r *http.Request, decode func([]byte) (T, error)) (T, error) {
	var zero T
	data, err := ExtractJSONBody(r)
	if err != nil {
		return zero, err
	}
	if err := core.SerdeJSONValueError(data); err != nil {
		return zero, JSONSyntaxRejection(err)
	}
	value, err := decode(data)
	if err != nil {
		return zero, JSONDataRejection(err)
	}
	return value, nil
}

// DecodeCancelMoveRequest is `serde_json::from_slice::<CancelMoveRequest>`.
func DecodeCancelMoveRequest(data []byte) (client.CancelMoveRequest, error) {
	var request client.CancelMoveRequest
	if err := core.SerdeJSONValueError(data); err != nil {
		return request, err
	}
	err := request.UnmarshalJSON(data)
	return request, err
}

// importAcknowledgementBody is the `{}` of an import's answer. It owns the
// admission until the body is closed, which the response writer does after
// the last write reached the connection.
type importAcknowledgementBody struct {
	*bytes.Reader
	admission *core.UpgradeWork
	once      sync.Once
}

func (b *importAcknowledgementBody) Close() error {
	b.once.Do(b.admission.Release)
	return nil
}

var _ io.ReadCloser = (*importAcknowledgementBody)(nil)

// emptyCollection is the value of a Rust `Vec` or `BTreeMap` that is empty:
// serde writes `[]` and `{}` where Go's nil slice and map are `null` when they
// are the whole response (a field of a struct is written through
// core.SerdeJSON's collection handling).
func emptyCollection[T any](value T) T {
	reflected := reflect.ValueOf(&value).Elem()
	switch reflected.Kind() {
	case reflect.Slice:
		if reflected.IsNil() {
			reflected.Set(reflect.MakeSlice(reflected.Type(), 0, 0))
		}
	case reflect.Map:
		if reflected.IsNil() {
			reflected.Set(reflect.MakeMap(reflected.Type()))
		}
	default:
	}
	return value
}

// runTerminalRead runs disposable terminal work, which can run during drain
// and ends when the daemon shuts down. Cancelling the context cancels the
// backend's probes.
func runTerminalRead[T any](ctx context.Context, state *serverState, work func(ctx context.Context) (T, error)) (*Response, error) {
	value, err := untilShutdown(ctx, state, shutdownFailure(state), work)
	if err != nil {
		return nil, err
	}
	return JSONResponse(http.StatusOK, emptyCollection(value)), nil
}

// runDetached runs work on its own goroutine, which the request's end does not
// cancel, and logs the failure under label.
func runDetached[T any](ctx context.Context, label string, work func(ctx context.Context) (T, error)) (T, error) {
	var zero T
	type outcome struct {
		value T
		err   error
	}
	done := make(chan outcome, 1)
	// The work outlives the request: it keeps the request's values, not its
	// cancellation.
	workCtx := context.WithoutCancel(ctx)
	go func() {
		var result outcome
		defer func() {
			// A panicking task is the join error Rust's `.context(label)`
			// reports, not a crashed daemon.
			if p := async.CapturePanic(recover()); p != nil {
				slog.Error("daemon HTTP operation panicked", "label", label, "panic", p.Error(), "stack", p.Stack)
				result = outcome{err: fmt.Errorf("%s: task panicked: %v", label, p.Value)}
			}
			done <- result
		}()
		result.value, result.err = work(workCtx)
		if result.err != nil {
			slog.Debug("daemon HTTP operation failed", "label", label, "error", result.err)
		}
	}()
	select {
	case result := <-done:
		if result.err != nil {
			return zero, ApiFailureFromError(ctx, result.err)
		}
		return result.value, nil
	case <-ctx.Done():
		return zero, ctx.Err()
	}
}

// importSession is `POST /api/v1/sessions/import`: the raw body is a session bundle
// (prepare, then register) that the request's disconnect does not interrupt
// once acknowledged. Extractors: the streaming request body.
func importSession(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	prepared, err := untilShutdown(ctx, state, shutdownFailure(state), func(ctx context.Context) (*preparedImport, error) {
		return prepareImport(ctx, r.Body)
	})
	if err != nil {
		return nil, err
	}
	// Whatever does not reach the registration removes its staged file.
	defer prepared.discard()
	admission, err := state.upgradeGate.EnterUnlessDraining("import registration")
	if err != nil {
		return nil, ApiFailureHandoff()
	}
	registration := admission.Clone()
	if _, err := runDetached(ctx, "import registration", func(ctx context.Context) (unit, error) {
		defer registration.Release()
		if err := prepared.register(); err != nil {
			return unit{}, err
		}
		backend.TerminalRefreshImportedSession(ctx)
		return unit{}, nil
	}); err != nil {
		admission.Release()
		return nil, err
	}
	return importAcknowledgement(admission), nil
}

// importAcknowledgement is the response that acknowledges an import while the
// admission keeps the daemon from being replaced under it.
func importAcknowledgement(admission *core.UpgradeWork) *Response {
	// Hyper drops a 204 body before flushing its headers. On the loopback TCP
	// listener, the nonempty bytes stay in Hyper's vectored write queue until
	// they are written or the connection is dropped. Here the response is a
	// stream, so each write is flushed to the connection and the body is closed
	// only after the last one: the admission is released then.
	response := NewResponse(http.StatusOK)
	response.Header.Set("Content-Type", "application/json")
	response.Body = &importAcknowledgementBody{Reader: bytes.NewReader([]byte("{}")), admission: admission}
	response.Stream = true
	return response
}
