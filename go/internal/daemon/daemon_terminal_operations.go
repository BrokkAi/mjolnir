// Port of mj-daemon/src/daemon/terminal_operations.rs.

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/acp-go/schema"
	acp "github.com/BrokkAi/acp-go/schema/unstable"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// Rust: `TerminalOperations::terminal_interrupt_all`.
func (r *RuntimeState) TerminalInterruptAll(ctx context.Context, sessionID string) (client.InterruptAllResult, error) {
	return r.interruptAll(ctx, sessionID)
}

// Rust: `TerminalOperations::terminal_submit_session_command`.
func (r *RuntimeState) TerminalSubmitSessionCommand(ctx context.Context, sessionID string, request client.SessionCommandRequest) (uint64, error) {
	commandID, command, inheritedDraft := request.CommandID, request.Command, request.InheritedDraft
	var history *string
	if prompt, ok := command.(core.RelayCommandPrompt); ok {
		values := make([]json.RawMessage, len(prompt.Prompt))
		for index := range prompt.Prompt {
			encoded, err := json.Marshal(&prompt.Prompt[index])
			if err != nil {
				return 0, err
			}
			values[index] = encoded
		}
		text := core.MaterializedContentText(values)
		history = &text
	}
	// A completed restore is ready before the background target feed
	// has necessarily installed its new actor. Match local control
	// surfaces by awaiting that bounded handoff, not losing the first
	// command immediately after Move/Resume.
	session, err := r.sessionManager.WaitForSession(ctx, sessionID, 5*time.Second)
	if err != nil {
		return 0, err
	}
	sessionID = session.SessionID
	var ordinal uint64
	if prompt, ok := command.(core.RelayCommandPrompt); ok {
		handle := session.Client()
		ordinal, err = r.submitHumanPrompt(ctx, sessionID, &handle, commandID, prompt.Prompt, history)
	} else {
		ordinal, err = session.Submit(ctx, commandID, command)
	}
	if err != nil {
		return 0, err
	}
	if inheritedDraft != nil {
		expected := *inheritedDraft
		if _, err := blocking(ctx, func() (struct{}, error) {
			return struct{}{}, store.ClearSessionDraftInputIfMatches(sessionID, expected)
		}); err != nil {
			return 0, err
		}
		withOwner(r, func(owner *runtimeStateOwner) struct{} {
			owner.editSessions(func(sessions *core.SnapshotMap[string, core.SessionRecord]) any {
				if record := sessions.GetMut(sessionID); record != nil && record.DraftInput == expected {
					record.DraftInput = ""
				}
				return nil
			})
			return struct{}{}
		})
		r.publishRevision()
	}
	return ordinal, nil
}

// Rust: `TerminalOperations::terminal_queue_startup_prompt`.
func (r *RuntimeState) TerminalQueueStartupPrompt(ctx context.Context, sessionID string, request client.StartupPromptRequest, cancellation context.Context) error {
	if request.CommandID == "" {
		return errors.New("a queued startup prompt needs a command ID")
	}
	if len(request.Prompt) == 0 {
		return errors.New("a queued startup prompt needs content to send")
	}
	// Validate references before persistence: raw image bytes never belong
	// in a durable command, including while the destination is unknown.
	blocks, err := referenceBlocks(request.Prompt)
	if err != nil {
		return err
	}
	if _, err := core.References(blocks); err != nil {
		return err
	}
	if _, err := core.FileReferences(blocks); err != nil {
		return err
	}
	if err := core.ValidateReferenceDraft(request.EncodedDraft); err != nil {
		return err
	}
	if request.InheritedDraft != nil {
		if err := core.ValidateReferenceDraft(*request.InheritedDraft); err != nil {
			return err
		}
	}
	for index := range blocks {
		block := &blocks[index]
		switch {
		case block.Text != nil:
		case block.Image != nil:
			reference, err := core.ImageReference(block.Image)
			if err != nil {
				return err
			}
			if reference == nil {
				return errors.New("queued images must be installed attachments")
			}
		case block.ResourceLink != nil:
			reference, err := core.FileReference(block.ResourceLink)
			if err != nil {
				return err
			}
			if reference == nil {
				return errors.New("startup prompts support text, installed images, and installed files")
			}
		default:
			return errors.New("startup prompts support text, installed images, and installed files")
		}
	}
	if err := core.EnsureSerializedBudget(core.RelayCommandPrompt{Prompt: request.Prompt}, core.RelayCommandByteBudget, "startup prompt"); err != nil {
		return err
	}
	encodedDraft := request.EncodedDraft
	return r.queueStartupStepsWithIDs(ctx, sessionID, []struct {
		V0 string
		V1 store.StartupStep
	}{{
		V0: request.CommandID,
		V1: store.StartupStepPrompt{
			Text:            request.Text,
			Prompt:          request.Prompt,
			EncodedDraft:    &encodedDraft,
			MoveOperationID: request.MoveOperationID,
			InheritedDraft:  request.InheritedDraft,
		},
	}}, nil, cancellation)
}

// Rust: `TerminalOperations::terminal_withdraw_startup_prompt`.
func (r *RuntimeState) TerminalWithdrawStartupPrompt(ctx context.Context, sessionID string, commandID string) (bool, error) {
	return r.withdrawStartupPrompt(ctx, sessionID, commandID)
}

// Rust: `TerminalOperations::terminal_startup_prompt_outcomes`.
func (r *RuntimeState) TerminalStartupPromptOutcomes(ctx context.Context, sessionID string, request client.StartupPromptOutcomesRequest) (map[string]client.StartupPromptOutcome, error) {
	return blockingTask(ctx, "startup prompt outcomes task panicked", func() (map[string]client.StartupPromptOutcome, error) {
		return store.StartupPromptOutcomes(sessionID, request.CommandIDs)
	})
}

// Rust: `TerminalOperations::terminal_sync_session`.
func (r *RuntimeState) TerminalSyncSession(ctx context.Context, sessionID string) error {
	session, err := r.sessionManager.Session(ctx, sessionID)
	if err != nil {
		return err
	}
	return session.SyncNow(ctx)
}

// Rust: `TerminalOperations::terminal_respond_elicitation`.
func (r *RuntimeState) TerminalRespondElicitation(ctx context.Context, sessionID string, elicitationID string, request core.ElicitationResponse) error {
	if target, found := r.ReviewHost().QuestionTarget(ctx, sessionID, elicitationID); found {
		sessionID, elicitationID = target.ChildSessionID, target.QuestionID
	} else if _, _, reviewer := client.ParseReviewerQuestionID(elicitationID); reviewer {
		return errors.New("that reviewer question is no longer active")
	}
	session, err := r.sessionManager.Session(ctx, sessionID)
	if err != nil {
		return err
	}
	return session.RespondElicitation(ctx, elicitationID, request)
}

// Rust: `TerminalOperations::terminal_record_abandoned_prompt`.
func (r *RuntimeState) TerminalRecordAbandonedPrompt(ctx context.Context, sessionID string, request client.AbandonedPromptRequest) error {
	if _, err := blocking(ctx, func() (struct{}, error) {
		return struct{}{}, store.RecordAbandonedPrompt(sessionID, request.BundleID, request.Text)
	}); err != nil {
		slog.Warn("abandoned prompt history could not be stored", "session_id", sessionID, "error", errorChainText(err))
	}
	return nil
}

// Rust: `TerminalOperations::terminal_start_session_lifecycle`.
func (r *RuntimeState) TerminalStartSessionLifecycle(ctx context.Context, request client.SessionLifecycleRequest) (client.LifecycleReceipt, error) {
	return r.startSessionLifecycle(ctx, request)
}

// Rust: `TerminalOperations::terminal_wait_session_lifecycle`.
func (r *RuntimeState) TerminalWaitSessionLifecycle(ctx context.Context, request client.LifecycleReceipt) (client.LifecycleCompletion, error) {
	return r.waitSessionLifecycle(ctx, request)
}

// Rust: `TerminalOperations::terminal_suspend_preflight`.
func (r *RuntimeState) TerminalSuspendPreflight(ctx context.Context, sessionID string, request client.SuspendPreflightRequest) (core.SuspendPreflight, error) {
	return r.SuspendPreflight(ctx, sessionID, request.DryRun, request.WithoutCheckpoint, request.HistoryOnly)
}

// Rust: `TerminalOperations::terminal_suspend_session_with_consent`.
func (r *RuntimeState) TerminalSuspendSessionWithConsent(ctx context.Context, sessionID string, request core.SuspendConsent) error {
	return r.SuspendSessionWithConsent(ctx, sessionID, request)
}

// Rust: `TerminalOperations::terminal_restart_session_with_ack`.
func (r *RuntimeState) TerminalRestartSessionWithAck(ctx context.Context, sessionID string, request client.RestartSessionRequest) error {
	return r.RestartSession(ctx, sessionID, request.AcknowledgeContainerRecreation)
}

// Rust: `TerminalOperations::terminal_start_create_session`.
func (r *RuntimeState) TerminalStartCreateSession(ctx context.Context, request client.CreateSessionRequest) (client.RegisteredSession, error) {
	return r.startCreateSession(ctx, request)
}

// Rust: `TerminalOperations::terminal_wait_create_session`.
func (r *RuntimeState) TerminalWaitCreateSession(ctx context.Context, sessionID string) error {
	switch outcome := r.waitCreateOutcome(ctx, sessionID).(type) {
	case createWaitFinished:
		return nil
	case createWaitFailed:
		return outcome.value
	default:
		panic(fmt.Sprintf("unknown create wait %T", outcome))
	}
}

// Rust: `TerminalOperations::terminal_resume_session`.
func (r *RuntimeState) TerminalResumeSession(ctx context.Context, request client.ResumeSessionRequest) error {
	return r.ResumeSession(ctx, request)
}

// Rust: `TerminalOperations::terminal_move_session`.
func (r *RuntimeState) TerminalMoveSession(ctx context.Context, request core.MoveSessionRequest) (core.MoveOutcome, error) {
	return r.MoveSession(ctx, request)
}

// Rust: `TerminalOperations::terminal_move_sources`.
func (r *RuntimeState) TerminalMoveSources(ctx context.Context, sessionID string, request client.MoveSourcesRequest) ([]core.RetainedMoveSource, error) {
	var admission *core.ForegroundAdmission
	if request.CleanupOperationID != nil {
		held, err := r.sessionGateField.EnterForeground(ctx, sessionID, "retained Move source cleanup", core.LifecycleOriginPerson, new(atomic.Bool), &core.ProcessExecutor{})
		if err != nil {
			return nil, err
		}
		admission = held
	}
	var owner *store.WorkerPermit
	if admission != nil {
		permit, err := store.WorkerPermitAcquire(ctx, sessionID, admission)
		if err != nil {
			admission.Release()
			return nil, err
		}
		owner = permit
	}
	return blockingTask(ctx, "move sources task panicked", func() ([]core.RetainedMoveSource, error) {
		// Cleanup keeps session ownership even if the HTTP observer leaves.
		defer admission.Release()
		defer owner.Release()
		guard, err := sessionruntime.ReserveMoveMutation(sessionID)
		if err != nil {
			return nil, err
		}
		defer guard.Close()
		if request.CleanupOperationID != nil {
			loaded, err := controller.ControllerLoad()
			if err != nil {
				return nil, err
			}
			if err := loaded.CleanupRetainedMoveSource(owner.ScopeBlocking(ctx), sessionID, *request.CleanupOperationID, &core.ProcessExecutor{}); err != nil {
				return nil, err
			}
		}
		return store.RetainedMoveSources(sessionID)
	})
}

// Rust: `TerminalOperations::terminal_destroy_stopped_session`.
func (r *RuntimeState) TerminalDestroyStoppedSession(ctx context.Context, sessionID string) error {
	started, err := r.startDestroyStoppedSession(ctx, sessionID, controller.BranchDispositionKeep)
	if err != nil {
		return err
	}
	defer started.destroyAdmission.Release()
	_, err = runtimeStateWaitLifecycleResult(ctx, started.result)
	return err
}

// Rust: `TerminalOperations::terminal_force_destroy_session`.
func (r *RuntimeState) TerminalForceDestroySession(ctx context.Context, sessionID string) error {
	return r.ForceDestroySession(ctx, sessionID, controller.BranchDispositionKeep)
}

// Rust: `TerminalOperations::terminal_cancel_lifecycle`.
func (r *RuntimeState) TerminalCancelLifecycle(ctx context.Context, sessionID string) error {
	outcome, err := r.cancelLifecycleOrDormantMove(ctx, sessionID)
	if err != nil {
		return err
	}
	if outcome == cancelLifecycleOutcomeNotRunning {
		return fmt.Errorf("no lifecycle operation is running for session %s", sessionID)
	}
	return nil
}

// Rust: `TerminalOperations::terminal_cancel_move`.
func (r *RuntimeState) TerminalCancelMove(ctx context.Context, sessionID string, operationID *string) error {
	outcome, err := r.cancelMoveLifecycle(ctx, sessionID, operationID)
	if err != nil {
		return err
	}
	if outcome == cancelLifecycleOutcomeNotRunning {
		return fmt.Errorf("no Move is running or awaiting recovery for session %s", sessionID)
	}
	return nil
}

// Rust: `TerminalOperations::terminal_transcription_available`.
func (r *RuntimeState) TerminalTranscriptionAvailable(ctx context.Context, preferredProfile string) (bool, error) {
	config := WithConfigOf(r, func(config *core.Config) core.Config { return *config })
	return blockingTask(ctx, "dictation credentials task panicked", func() (bool, error) {
		_, found := transcriptionAuth(&config, preferredProfile)
		return found, nil
	})
}

// Rust: `TerminalOperations::terminal_transcribe_audio`.
//
// Blocked on the anvilclient package: it has no `transcribe` module
// (`CodexClient::with_auth_path(..).transcribe(TranscribeRequest::new(bytes,
// "audio.wav", "audio/wav"))`), and the brokk-anvil-client source is not
// available offline to port it from. The credential lookup is done here; the
// request is the one stub left in this file.
func (r *RuntimeState) TerminalTranscribeAudio(ctx context.Context, preferredProfile string, bytesArg []byte) (string, error) {
	config := WithConfigOf(r, func(config *core.Config) core.Config { return *config })
	type found struct {
		auth string
		ok   bool
	}
	credentials, err := blockingTask(ctx, "dictation credentials task panicked", func() (found, error) {
		auth, ok := transcriptionAuth(&config, preferredProfile)
		return found{auth, ok}, nil
	})
	if err != nil {
		return "", err
	}
	if !credentials.ok {
		return "", errors.New("voice transcription requires a signed-in ChatGPT Codex profile on the daemon")
	}
	text, err := transcribeCapturedAudio(ctx, credentials.auth, bytesArg)
	if err != nil {
		return "", fmt.Errorf("daemon transcribe captured audio: %w", err)
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return "", errors.New("daemon transcription returned no text")
	}
	return text, nil
}

// transcribeCapturedAudio is `anvil_client::codex_client::CodexClient::
// with_auth_path(auth).transcribe(TranscribeRequest::new(bytes, "audio.wav",
// "audio/wav")).text`.
func transcribeCapturedAudio(ctx context.Context, authPath string, audio []byte) (string, error) {
	panic("unported: brokk-anvil-client 0.28.6 src/transcribe.rs CodexClient::transcribe (go/internal/anvilclient has no transcribe module)")
}

// Rust: `TerminalOperations::terminal_refresh_imported_session`.
func (r *RuntimeState) TerminalRefreshImportedSession(ctx context.Context) {
	refreshRuntimeController(ctx, r)
}

// referenceBlocks is the prompt as the attachment readers take it: the same
// content, in the unstable schema's block type.
func referenceBlocks(prompt []schema.ContentBlock) ([]acp.ContentBlock, error) {
	encoded, err := json.Marshal(prompt)
	if err != nil {
		return nil, err
	}
	var blocks []acp.ContentBlock
	if err := json.Unmarshal(encoded, &blocks); err != nil {
		return nil, err
	}
	return blocks, nil
}

// blockingTask runs work on the runtime's blocking pool and waits for it. A
// task that panics or is abandoned fails with what, as Rust's `.context(what)`
// on the join error; a caller whose context ended stops waiting and gets its
// own error, while the work finishes by itself (the daemon's shutdown waits
// for it, never the request).
func blockingTask[T any](ctx context.Context, what string, work func() (T, error)) (T, error) {
	type outcome struct {
		value T
		err   error
	}
	result, joinErr := core.SpawnBlockingIn(ctx, func() outcome {
		value, err := work()
		return outcome{value: value, err: err}
	}).Join(ctx)
	if joinErr != nil {
		var none T
		if ctx.Err() != nil && errors.Is(joinErr, ctx.Err()) {
			return none, joinErr
		}
		return none, fmt.Errorf("%s: %w", what, joinErr)
	}
	return result.value, result.err
}

// Terminal routes decide admission before starting a mutation. Reads and
// disposable preparation also use this helper and never enter the gate.
func terminalBlocking[T any](ctx context.Context, work func() (T, error)) (T, error) {
	return blockingTask(ctx, "terminal HTTP operation task panicked", work)
}

// processProbe runs work on the blocking pool under an executor that is
// cancelled when the caller stops waiting. The deadline starts when the work
// does, so time spent waiting for a pool slot never counts against it.
func processProbe[T any](ctx context.Context, deadline *time.Duration, work func(*core.CancellableProcessExecutor) (T, error)) (T, error) {
	executor := core.NewCancellableProcessExecutor(new(atomic.Bool))
	cancel := executor.CancelOnDrop()
	defer cancel.Cancel()
	return terminalBlocking(ctx, func() (T, error) {
		running := executor
		if deadline != nil {
			running = running.WithDeadline(*deadline)
		}
		return work(&running)
	})
}
