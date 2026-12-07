// Port of mj-server/src/server/api/terminal_operations.rs.
//
// The operations the terminal `mj` runs through the daemon's HTTP API instead
// of in its own process. They are authenticated by the loopback credential
// (terminalAuth), not the API bearer token.

package server

import (
	"context"
	"net/http"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// terminalOperationRoutes is the terminal operation route table: the routes
// below plus the machines, setup, repositories and streams modules', all
// behind terminalAuth.
//
// The routes, exactly as Rust's `Router` declares them (path => METHOD handler [layers]);
// the Go handler is the camelCase of the Rust name (a handler renamed to avoid a collision says so in its doc):
//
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
	TerminalTranscriptionAvailable(ctx context.Context, preferredProfile string) (bool, error)
	TerminalTranscribeAudio(ctx context.Context, preferredProfile string, bytes []byte) (string, error)
	TerminalRefreshImportedSession(ctx context.Context)
	TerminalInterruptAll(ctx context.Context, sessionID string) (client.InterruptAllResult, error)
	TerminalSubmitSessionCommand(ctx context.Context, sessionID string, request client.SessionCommandRequest) (uint64, error)
	TerminalQueueStartupPrompt(ctx context.Context, sessionID string, request client.StartupPromptRequest, cancellation context.Context) error
	TerminalWithdrawStartupPrompt(ctx context.Context, sessionID, commandID string) (bool, error)
	TerminalStartupPromptOutcomes(ctx context.Context, sessionID string, request client.StartupPromptOutcomesRequest) (map[string]client.StartupPromptOutcome, error)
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
	panic("unported: mj-server/src/server/api/terminal_operations.rs interrupt_all")
}

// submitSessionCommand: Path<String>, Json<client.SessionCommandRequest>.
func submitSessionCommand(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/terminal_operations.rs submit_session_command")
}

// queueStartupPrompt: Path<String>, Json<client.StartupPromptRequest>.
func queueStartupPrompt(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/terminal_operations.rs queue_startup_prompt")
}

// withdrawStartupPrompt: Path<(String, String)>.
func withdrawStartupPrompt(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/terminal_operations.rs withdraw_startup_prompt")
}

// startupPromptOutcomes: Path<String>, Json<client.StartupPromptOutcomesRequest>.
func startupPromptOutcomes(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/terminal_operations.rs startup_prompt_outcomes")
}

// syncSession: Path<String>.
func syncSession(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/terminal_operations.rs sync_session")
}

// terminalRespondElicitation is the terminal route (Rust's private
// `respond_elicitation`): Path<(String, String)>,
// Json<core.ElicitationResponse>.
func terminalRespondElicitation(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/terminal_operations.rs respond_elicitation")
}

// recordAbandonedPrompt: Path<String>, Json<client.AbandonedPromptRequest>.
func recordAbandonedPrompt(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/terminal_operations.rs record_abandoned_prompt")
}

// startSessionLifecycle: Json<client.SessionLifecycleRequest>.
func startSessionLifecycle(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/terminal_operations.rs start_session_lifecycle")
}

// waitSessionLifecycle: Json<client.LifecycleReceipt>.
func waitSessionLifecycle(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/terminal_operations.rs wait_session_lifecycle")
}

// terminalSuspendPreflight is the terminal route (Rust's private
// `suspend_preflight`): Path<String>, Json<client.SuspendPreflightRequest>.
func terminalSuspendPreflight(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/terminal_operations.rs suspend_preflight")
}

// suspendSessionWithConsent: Path<String>, Json<core.SuspendConsent>.
func suspendSessionWithConsent(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/terminal_operations.rs suspend_session_with_consent")
}

// restartSessionWithAck: Path<String>, Json<client.RestartSessionRequest>.
func restartSessionWithAck(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/terminal_operations.rs restart_session_with_ack")
}

// startCreateSession: Json<client.CreateSessionRequest>.
func startCreateSession(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/terminal_operations.rs start_create_session")
}

// waitCreateSession: Path<String>.
func waitCreateSession(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/terminal_operations.rs wait_create_session")
}

// resumeSession: Path<String>, Json<client.ResumeSessionRequest>.
func resumeSession(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/terminal_operations.rs resume_session")
}

// moveSession: Path<String>, Json<core.MoveSessionRequest>.
func moveSession(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/terminal_operations.rs move_session")
}

// moveSources: Path<String>, Json<client.MoveSourcesRequest>.
func moveSources(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/terminal_operations.rs move_sources")
}

// destroyStoppedSession: Path<String>.
func destroyStoppedSession(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/terminal_operations.rs destroy_stopped_session")
}

// forceDestroySession: Path<String>.
func forceDestroySession(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/terminal_operations.rs force_destroy_session")
}

// cancelLifecycle: Path<String>.
func cancelLifecycle(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/terminal_operations.rs cancel_lifecycle")
}

// cancelMove: Path<String> and the raw body (an optional
// client.CancelMoveRequest; an empty body names no operation).
func cancelMove(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/terminal_operations.rs cancel_move")
}

// transcriptionAvailable: Query<client.TranscriptionProfile>.
func transcriptionAvailable(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/terminal_operations.rs transcription_available")
}

// transcribeAudio: Query<client.TranscriptionProfile> and the raw audio body.
func transcribeAudio(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/terminal_operations.rs transcribe_audio")
}

// runTerminalRead runs disposable terminal work, which can run during drain
// and ends when the daemon shuts down. Cancelling the context cancels the
// backend's probes.
func runTerminalRead[T any](ctx context.Context, state *serverState, work func(ctx context.Context) (T, error)) (*Response, error) {
	panic("unported: mj-server/src/server/api/terminal_operations.rs run_terminal_read")
}

// runDetached runs work on its own goroutine, which the request's end does not
// cancel, and logs the failure under label.
func runDetached[T any](ctx context.Context, label string, work func(ctx context.Context) (T, error)) (T, error) {
	panic("unported: mj-server/src/server/api/terminal_operations.rs run_detached")
}

// importSession is `POST /api/v1/sessions/import`: the raw body is a session bundle
// (prepare, then register) that the request's disconnect does not interrupt
// once acknowledged. Extractors: the streaming request body.
func importSession(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/terminal_operations.rs import_session")
}

// importAcknowledgement is the response that acknowledges an import while the
// admission keeps the daemon from being replaced under it.
func importAcknowledgement(admission *core.UpgradeWork) *Response {
	panic("unported: mj-server/src/server/api/terminal_operations.rs import_acknowledgement")
}
