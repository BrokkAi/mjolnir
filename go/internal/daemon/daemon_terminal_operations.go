// Port of mj-daemon/src/daemon/terminal_operations.rs.

package daemon

import (
	"context"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Rust: `TerminalOperations::terminal_interrupt_all`.
func (r *RuntimeState) TerminalInterruptAll(ctx context.Context, sessionID string) (client.InterruptAllResult, error) {
	panic("unported: mj-daemon/src/daemon/terminal_operations.rs RuntimeState::terminal_interrupt_all")
}

// Rust: `TerminalOperations::terminal_submit_session_command`.
func (r *RuntimeState) TerminalSubmitSessionCommand(ctx context.Context, sessionID string, request client.SessionCommandRequest) (uint64, error) {
	panic("unported: mj-daemon/src/daemon/terminal_operations.rs RuntimeState::terminal_submit_session_command")
}

// Rust: `TerminalOperations::terminal_queue_startup_prompt`.
func (r *RuntimeState) TerminalQueueStartupPrompt(ctx context.Context, sessionID string, request client.StartupPromptRequest, cancellation context.Context) error {
	panic("unported: mj-daemon/src/daemon/terminal_operations.rs RuntimeState::terminal_queue_startup_prompt")
}

// Rust: `TerminalOperations::terminal_withdraw_startup_prompt`.
func (r *RuntimeState) TerminalWithdrawStartupPrompt(ctx context.Context, sessionID string, commandID string) (bool, error) {
	panic("unported: mj-daemon/src/daemon/terminal_operations.rs RuntimeState::terminal_withdraw_startup_prompt")
}

// Rust: `TerminalOperations::terminal_startup_prompt_outcomes`.
func (r *RuntimeState) TerminalStartupPromptOutcomes(ctx context.Context, sessionID string, request client.StartupPromptOutcomesRequest) (map[string]client.StartupPromptOutcome, error) {
	panic("unported: mj-daemon/src/daemon/terminal_operations.rs RuntimeState::terminal_startup_prompt_outcomes")
}

// Rust: `TerminalOperations::terminal_sync_session`.
func (r *RuntimeState) TerminalSyncSession(ctx context.Context, sessionID string) error {
	panic("unported: mj-daemon/src/daemon/terminal_operations.rs RuntimeState::terminal_sync_session")
}

// Rust: `TerminalOperations::terminal_respond_elicitation`.
func (r *RuntimeState) TerminalRespondElicitation(ctx context.Context, sessionID string, elicitationID string, request core.ElicitationResponse) error {
	panic("unported: mj-daemon/src/daemon/terminal_operations.rs RuntimeState::terminal_respond_elicitation")
}

// Rust: `TerminalOperations::terminal_record_abandoned_prompt`.
func (r *RuntimeState) TerminalRecordAbandonedPrompt(ctx context.Context, sessionID string, request client.AbandonedPromptRequest) error {
	panic("unported: mj-daemon/src/daemon/terminal_operations.rs RuntimeState::terminal_record_abandoned_prompt")
}

// Rust: `TerminalOperations::terminal_start_session_lifecycle`.
func (r *RuntimeState) TerminalStartSessionLifecycle(ctx context.Context, request client.SessionLifecycleRequest) (client.LifecycleReceipt, error) {
	panic("unported: mj-daemon/src/daemon/terminal_operations.rs RuntimeState::terminal_start_session_lifecycle")
}

// Rust: `TerminalOperations::terminal_wait_session_lifecycle`.
func (r *RuntimeState) TerminalWaitSessionLifecycle(ctx context.Context, request client.LifecycleReceipt) (client.LifecycleCompletion, error) {
	panic("unported: mj-daemon/src/daemon/terminal_operations.rs RuntimeState::terminal_wait_session_lifecycle")
}

// Rust: `TerminalOperations::terminal_suspend_preflight`.
func (r *RuntimeState) TerminalSuspendPreflight(ctx context.Context, sessionID string, request client.SuspendPreflightRequest) (core.SuspendPreflight, error) {
	panic("unported: mj-daemon/src/daemon/terminal_operations.rs RuntimeState::terminal_suspend_preflight")
}

// Rust: `TerminalOperations::terminal_suspend_session_with_consent`.
func (r *RuntimeState) TerminalSuspendSessionWithConsent(ctx context.Context, sessionID string, request core.SuspendConsent) error {
	panic("unported: mj-daemon/src/daemon/terminal_operations.rs RuntimeState::terminal_suspend_session_with_consent")
}

// Rust: `TerminalOperations::terminal_restart_session_with_ack`.
func (r *RuntimeState) TerminalRestartSessionWithAck(ctx context.Context, sessionID string, request client.RestartSessionRequest) error {
	panic("unported: mj-daemon/src/daemon/terminal_operations.rs RuntimeState::terminal_restart_session_with_ack")
}

// Rust: `TerminalOperations::terminal_start_create_session`.
func (r *RuntimeState) TerminalStartCreateSession(ctx context.Context, request client.CreateSessionRequest) (client.RegisteredSession, error) {
	panic("unported: mj-daemon/src/daemon/terminal_operations.rs RuntimeState::terminal_start_create_session")
}

// Rust: `TerminalOperations::terminal_wait_create_session`.
func (r *RuntimeState) TerminalWaitCreateSession(ctx context.Context, sessionID string) error {
	panic("unported: mj-daemon/src/daemon/terminal_operations.rs RuntimeState::terminal_wait_create_session")
}

// Rust: `TerminalOperations::terminal_resume_session`.
func (r *RuntimeState) TerminalResumeSession(ctx context.Context, request client.ResumeSessionRequest) error {
	panic("unported: mj-daemon/src/daemon/terminal_operations.rs RuntimeState::terminal_resume_session")
}

// Rust: `TerminalOperations::terminal_move_session`.
func (r *RuntimeState) TerminalMoveSession(ctx context.Context, request core.MoveSessionRequest) (core.MoveOutcome, error) {
	panic("unported: mj-daemon/src/daemon/terminal_operations.rs RuntimeState::terminal_move_session")
}

// Rust: `TerminalOperations::terminal_move_sources`.
func (r *RuntimeState) TerminalMoveSources(ctx context.Context, sessionID string, request client.MoveSourcesRequest) ([]core.RetainedMoveSource, error) {
	panic("unported: mj-daemon/src/daemon/terminal_operations.rs RuntimeState::terminal_move_sources")
}

// Rust: `TerminalOperations::terminal_destroy_stopped_session`.
func (r *RuntimeState) TerminalDestroyStoppedSession(ctx context.Context, sessionID string) error {
	panic("unported: mj-daemon/src/daemon/terminal_operations.rs RuntimeState::terminal_destroy_stopped_session")
}

// Rust: `TerminalOperations::terminal_force_destroy_session`.
func (r *RuntimeState) TerminalForceDestroySession(ctx context.Context, sessionID string) error {
	panic("unported: mj-daemon/src/daemon/terminal_operations.rs RuntimeState::terminal_force_destroy_session")
}

// Rust: `TerminalOperations::terminal_cancel_lifecycle`.
func (r *RuntimeState) TerminalCancelLifecycle(ctx context.Context, sessionID string) error {
	panic("unported: mj-daemon/src/daemon/terminal_operations.rs RuntimeState::terminal_cancel_lifecycle")
}

// Rust: `TerminalOperations::terminal_cancel_move`.
func (r *RuntimeState) TerminalCancelMove(ctx context.Context, sessionID string, operationID *string) error {
	panic("unported: mj-daemon/src/daemon/terminal_operations.rs RuntimeState::terminal_cancel_move")
}

// Rust: `TerminalOperations::terminal_transcription_available`.
func (r *RuntimeState) TerminalTranscriptionAvailable(ctx context.Context, preferredProfile string) (bool, error) {
	panic("unported: mj-daemon/src/daemon/terminal_operations.rs RuntimeState::terminal_transcription_available")
}

// Rust: `TerminalOperations::terminal_transcribe_audio`.
func (r *RuntimeState) TerminalTranscribeAudio(ctx context.Context, preferredProfile string, bytesArg []byte) (string, error) {
	panic("unported: mj-daemon/src/daemon/terminal_operations.rs RuntimeState::terminal_transcribe_audio")
}

// Rust: `TerminalOperations::terminal_refresh_imported_session`.
func (r *RuntimeState) TerminalRefreshImportedSession(ctx context.Context) {
	panic("unported: mj-daemon/src/daemon/terminal_operations.rs RuntimeState::terminal_refresh_imported_session")
}

// Terminal routes decide admission before starting a mutation. Reads and
// disposable preparation also use this helper and never enter the gate.
func terminalBlocking[T any](ctx context.Context, work func() (T, error)) (T, error) {
	panic("unported: mj-daemon/src/daemon/terminal_operations.rs terminal_blocking")
}

func processProbe[T any](ctx context.Context, deadline *time.Duration, work func(*core.CancellableProcessExecutor) (T, error)) (T, error) {
	panic("unported: mj-daemon/src/daemon/terminal_operations.rs process_probe")
}
