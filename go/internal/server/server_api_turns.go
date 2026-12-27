// Port of mj-server/src/server/api/turns.rs.

package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	transcripttext "github.com/BrokkAi/mjolnir/go/internal/transcript"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// nativeHistoryQuery is the query of the stored-history route.
type nativeHistoryQuery struct {
	BeforePosition *uint64 `json:"before_position"`
	BeforeID       *string `json:"before_id"`
}

// nativeAgentHistoryQuery is the query of a native agent's history.
type nativeAgentHistoryQuery struct {
	BeforePosition *uint64 `json:"before_position"`
	BeforeID       *string `json:"before_id"`
	Full           bool    `json:"full" serde:"default"`
}

// transcriptHistory is `GET /api/v1/sessions/{session_id}/history`: a page of
// earlier history as a JSON value. Extractors: Path<String>,
// Query<NativeHistoryQuery>.
func transcriptHistory(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	sessionID := r.PathValue("session_id")
	query, err := ExtractQuery[nativeHistoryQuery](r, false)
	if err != nil {
		return nil, err
	}
	{
		snapshot := state.snapshotRx.Borrow()
		if _, _, err := sessionView(state, &snapshot, sessionID); err != nil {
			return nil, err
		}
	}
	var before *core.TranscriptCursor
	switch {
	case query.BeforePosition != nil && query.BeforeID != nil:
		before = &core.TranscriptCursor{Position: *query.BeforePosition, StableID: *query.BeforeID}
	case query.BeforePosition == nil && query.BeforeID == nil:
	default:
		return nil, ApiFailureBadRequestf("both before_position and before_id are required")
	}
	backend, err := backend(state)
	if err != nil {
		return nil, err
	}
	page, err := backend.TranscriptHistory(ctx, sessionID, before)
	if err != nil {
		return nil, err
	}
	rendered, err := core.SpawnBlockingIn(ctx, func() historyResponse {
		return historyResponse{Items: client.HistoryEntries(&page, requestLocalizer(ctx)), Before: page.Before, Frontier: page.Frontier}
	}).Join(ctx)
	if err != nil {
		return nil, fmt.Errorf("history rendering task failed: %w", err)
	}
	return JSONResponse(http.StatusOK, rendered), nil
}

// historyResponse is `{"items", "before", "frontier"}`.
type historyResponse struct {
	Items    []client.HistoryEntry  `json:"items"`
	Before   *core.TranscriptCursor `json:"before"`
	Frontier uint64                 `json:"frontier"`
}

// nativeAgentHistoryItem is one row of a native agent's history, as the
// browser reads it.
type nativeAgentHistoryItem struct {
	StableID          string `json:"stable_id"`
	ToolDetailTrimmed bool   `json:"tool_detail_trimmed"`
	Position          uint64 `json:"position"`
	Role              string `json:"role"`
	Text              string `json:"text"`
}

// nativeAgentHistory is `GET
// /api/v1/sessions/{session_id}/native-agents/{child_id}/history`.
// Extractors: HeaderMap, Path<(String, String)>,
// Query<NativeAgentHistoryQuery>.
func nativeAgentHistory(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	owner, child := r.PathValue("session_id"), r.PathValue("child_id")
	query, err := ExtractQuery[nativeAgentHistoryQuery](r, false)
	if err != nil {
		return nil, err
	}
	if query.Full {
		if err := requireTerminal(state, r.Header); err != nil {
			return nil, err
		}
	} else {
		snapshot := state.snapshotRx.Borrow()
		if _, _, err := sessionView(state, &snapshot, owner); err != nil {
			return nil, err
		}
	}
	var before *NativeAgentHistoryCursor
	if query.BeforePosition != nil && query.BeforeID != nil {
		before = &NativeAgentHistoryCursor{Position: *query.BeforePosition, ID: *query.BeforeID}
	}
	backend, err := backend(state)
	if err != nil {
		return nil, err
	}
	page, err := backend.NativeAgentHistory(ctx, owner, child, before)
	if err != nil {
		return nil, err
	}
	if query.Full {
		return JSONResponse(http.StatusOK, page), nil
	}
	items := make([]nativeAgentHistoryItem, 0, len(page.Items))
	for _, item := range page.Items {
		items = append(items, nativeAgentHistoryItem{
			StableID:          item.StableID,
			ToolDetailTrimmed: core.TranscriptBodyDetailTrimmed(item.Body),
			Position:          item.Position,
			Role:              core.TranscriptItemRole(item.Body),
			Text:              transcripttext.TranscriptItemDrawnTextIn(item, requestLocalizer(ctx)),
		})
	}
	return JSONResponse(http.StatusOK, struct {
		Generation uint64                   `json:"generation"`
		Items      []nativeAgentHistoryItem `json:"items"`
		HasMore    bool                     `json:"has_more"`
	}{Generation: page.GenerationOrdinal, Items: items, HasMore: page.HasMore}), nil
}

// The tool-call detail routes answer serde's internally tagged enum, `tag =
// "status"`, snake_case: toolCallDetailResponseFull or
// toolCallDetailResponseUnavailable.

// toolCallDetailResponseFull is `"status":"full"`.
type toolCallDetailResponseFull struct {
	StableID        string                      `json:"stable_id"`
	Entry           *core.ChatEntry             `json:"entry"`
	Body            core.TranscriptBody         `json:"body"`
	Call            json.RawMessage             `json:"call"`
	Diffs           []core.DiffPatch            `json:"diffs"`
	TerminalOutputs []core.TerminalOutputRecord `json:"terminal_outputs"`
}

// toolCallDetailResponseUnavailable is `"status":"unavailable"`.
type toolCallDetailResponseUnavailable struct {
	StableID          string              `json:"stable_id"`
	Summary           core.TranscriptBody `json:"summary"`
	UnavailableReason string              `json:"unavailable_reason"`
}

// MarshalJSON writes the tag first, as serde does for an internally tagged
// enum.
func (r toolCallDetailResponseFull) MarshalJSON() ([]byte, error) {
	type plain toolCallDetailResponseFull
	return marshalStatusTagged("full", plain(r))
}

// MarshalJSON writes the tag first, as serde does for an internally tagged
// enum.
func (r toolCallDetailResponseUnavailable) MarshalJSON() ([]byte, error) {
	type plain toolCallDetailResponseUnavailable
	return marshalStatusTagged("unavailable", plain(r))
}

// marshalStatusTagged writes fields, an object, with a leading `status`
// member.
func marshalStatusTagged(status string, fields any) ([]byte, error) {
	tag, err := core.SerdeJSON(status)
	if err != nil {
		return nil, err
	}
	body, err := core.SerdeJSON(fields)
	if err != nil {
		return nil, err
	}
	out := append([]byte(`{"status":`), tag...)
	if len(body) > 2 {
		out = append(out, ',')
		out = append(out, body[1:len(body)-1]...)
	}
	return append(out, '}'), nil
}

// renderToolCallDetail answers a stored tool row's detail, or a not-found
// failure when there is none.
func renderToolCallDetail(ctx context.Context, stableID string, detail core.ToolCallDetailResult) (*Response, error) {
	if detail == nil {
		return nil, ApiFailureNotFoundf("unknown transcript item")
	}
	switch detail := detail.(type) {
	case core.ToolCallDetailResultUnavailable:
		return JSONResponse(http.StatusOK, toolCallDetailResponseUnavailable{
			StableID:          stableID,
			Summary:           detail.Summary,
			UnavailableReason: detail.Reason,
		}), nil
	case core.ToolCallDetailResultFull:
		rendered, err := core.SpawnBlockingIn(ctx, func() toolCallDetailResponseFull {
			var call json.RawMessage
			diffs := []core.DiffPatch{}
			terminalOutputs := []core.TerminalOutputRecord{}
			switch body := detail.Body.(type) {
			case core.TranscriptBodyTool:
				call = body.Call.Value()
				diffs = client.ToolDetailPatches(&body.Call)
				terminalOutputs = body.TerminalOutputs
			case core.TranscriptBodyTerminalOutput:
				terminalOutputs = []core.TerminalOutputRecord{body.Record}
			default:
			}
			item := &core.TranscriptItem{StableID: stableID, Body: detail.Body}
			l := requestLocalizer(ctx)
			entry := client.MaterializedChatEntryIn(item, 0, l)
			// ToolDetail normally marshals in English. This response is for the reader.
			for i, d := range entry.ToolContent {
				entry.ToolContent[i] = core.ToolDetail{Text: d.In(l)}
			}
			// The response carries the body separately from its rendered entry.
			entry.Source = core.TranscriptSource{}
			entry.RecordedAtMs = nil
			entry.ToolEndedAtMs = nil
			return toolCallDetailResponseFull{
				StableID:        stableID,
				Entry:           &entry,
				Body:            detail.Body,
				Call:            call,
				Diffs:           diffs,
				TerminalOutputs: terminalOutputs,
			}
		}).Join(ctx)
		if err != nil {
			return nil, fmt.Errorf("render tool call detail: %w", err)
		}
		return JSONResponse(http.StatusOK, rendered), nil
	}
	return nil, fmt.Errorf("unknown tool call detail %T", detail)
}

// toolCallDetail is `GET /api/v1/sessions/{session_id}/items/{stable_id}/detail`.
// Extractors: Path<(String, String)>.
func toolCallDetail(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	sessionID, stableID := r.PathValue("session_id"), r.PathValue("stable_id")
	{
		snapshot := state.snapshotRx.Borrow()
		if _, _, err := sessionView(state, &snapshot, sessionID); err != nil {
			return nil, err
		}
	}
	backend, err := backend(state)
	if err != nil {
		return nil, err
	}
	detail, err := backend.ToolCallDetail(ctx, sessionID, stableID)
	if err != nil {
		return nil, err
	}
	return renderToolCallDetail(ctx, stableID, detail)
}

// nativeAgentToolCallDetail is `GET
// /api/v1/sessions/{session_id}/native-agents/{child_id}/items/{stable_id}/detail`.
// Extractors: Path<(String, String, String)>.
func nativeAgentToolCallDetail(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	owner, child, stableID := r.PathValue("session_id"), r.PathValue("child_id"), r.PathValue("stable_id")
	{
		snapshot := state.snapshotRx.Borrow()
		if _, _, err := sessionView(state, &snapshot, owner); err != nil {
			return nil, err
		}
	}
	backend, err := backend(state)
	if err != nil {
		return nil, err
	}
	detail, err := backend.NativeAgentToolCallDetail(ctx, owner, child, stableID)
	if err != nil {
		return nil, err
	}
	return renderToolCallDetail(ctx, stableID, detail)
}

// prompt is `POST /api/v1/sessions/{session_id}/prompt`: it answers 202 with a
// PromptResponse. Extractors: Path<String>, Json<PromptRequest>
// (deny_unknown_fields).
func prompt(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	sessionID := r.PathValue("session_id")
	request, err := ExtractJSON[PromptRequest](r, true)
	if err != nil {
		return nil, err
	}
	turnID, err := submitPrompt(ctx, state, sessionID, request.Text, request.CommandID)
	if err != nil {
		return nil, err
	}
	return JSONResponse(http.StatusAccepted, PromptResponse{TurnID: turnID}), nil
}

// submitPrompt submits the user's prompt, answering its relay acceptance
// ordinal. This is the one path a prompt from the user takes, whether it came
// to the prompt endpoint or as a message with no sender.
func submitPrompt(ctx context.Context, state *serverState, sessionID, text string, commandID *string) (uint64, error) {
	backend, err := backend(state)
	if err != nil {
		return 0, err
	}
	action := ControllerActionPrompt{
		CommandID: commandID,
		SessionID: sessionID,
		Text:      text,
		Files:     nil,
		Images:    nil,
	}
	// Wait for startup or lifecycle work to release the session instead of
	// making every caller retry while it cannot take a prompt.
	snapshotRx := state.snapshotRx.Clone()
	defer snapshotRx.Close()
	deadline := time.NewTimer(promptReadinessWait)
	defer deadline.Stop()
	waiting := false
	// While the prompt is held it has no turn, so an interrupt withdraws it
	// instead; see interruptTurn. A hold dropped without being released (every
	// refusal) gives itself up.
	hold := state.heldPrompts.hold(sessionID)
	defer hold.Close()
	// The wake starts once the session is known to take the prompt, and keeps
	// the session from being parked until the prompt is submitted. It also runs
	// for a session that looks ready, which may be on its way to being parked.
	// A parked session that an operation holds is woken once that finishes.
	wakeCtx, cancelWake := context.WithCancel(ctx)
	var woken chan wakeForPrompt
	awake := false
	defer func() {
		cancelWake()
		if woken != nil && !awake {
			go func() {
				if late := <-woken; late.release != nil {
					late.release()
				}
			}()
		}
	}()
	// last is the session as the latest pass saw it, so the deadline can say
	// what the prompt was still waiting for.
	var last *ViewerSession
	for {
		ready, wake := false, false
		{
			snapshot := snapshotRx.BorrowAndUpdate()
			var session *ViewerSession
			_, err := decideOnView(state, &snapshot, func(view *ViewerSnapshot) error {
				if err := validateAction(action, view); err != nil {
					return err
				}
				var err error
				session, err = requireSessionRecord(view, sessionID)
				return err
			})
			if err != nil {
				return 0, err
			}
			last = session
			parked := session.State == core.SessionStateParked.AsStr() && !session.isSubagentSession
			if session.Capabilities.Prompt && !parked {
				ready, wake = true, true
			} else {
				wake = parked && session.Operation == nil
				// The lifecycle owner decides the result: Move and Restart can
				// pass through stopped or failed records before restoring them.
				// A transition can also precede the operation's publication.
				// After it finishes, keep waiting for the worker's first report
				// unless the session stopped or failed, or the relay reports a
				// failure that retrying cannot repair.
				waiting = parked || session.Operation != nil ||
					(session.Transitioning && !session.HasError) ||
					(waiting && stillLive(session) && !relayTerminalFailure(session.RelayState)) ||
					(!waiting && isComingUp(session))
				if !waiting {
					return 0, promptRefusal(session)
				}
			}
		}
		if ready && awake {
			break
		}
		if wake && woken == nil {
			woken = make(chan wakeForPrompt, 1)
			go func(answer chan<- wakeForPrompt) {
				release, err := backend.EnsureSessionAwakeForInput(wakeCtx, sessionID)
				answer <- wakeForPrompt{release: release, err: err}
			}(woken)
		}
		var wakeAnswer <-chan wakeForPrompt
		if !awake {
			// Nil, which never answers, until the wake starts.
			wakeAnswer = woken
		}
		waitStarted := time.Now()
		select {
		case answer := <-wakeAnswer:
			RecordRequestWait(ctx, time.Since(waitStarted))
			awake = true
			if answer.err != nil {
				return 0, ApiFailureFromError(ctx, answer.err)
			}
			defer answer.release()
		case <-snapshotRx.ChangedReady():
			RecordRequestWait(ctx, time.Since(waitStarted))
			if err := snapshotRx.Changed(ctx); err != nil {
				if errors.Is(err, async.ErrChannelClosed) {
					return 0, ApiFailureUnavailablef("the daemon is shutting down")
				}
				return 0, err
			}
		case <-deadline.C:
			RecordRequestWait(ctx, time.Since(waitStarted))
			if last != nil && awaitingWorkerReport(last) && last.RelayState != nil && *last.RelayState != RelayStateConnected {
				return 0, ApiFailureConflictf(
					"this session's worker did not report within %d seconds (relay state %s), so the prompt was not submitted; check `mj sessions --session %s` before trying again",
					int(promptReadinessWait/time.Second), string(*last.RelayState), last.ID)
			}
			return 0, ApiFailureConflictf(
				"this session is not ready to take a prompt after %d seconds; check `mj sessions` for its startup or lifecycle operation before trying again",
				int(promptReadinessWait/time.Second))
		case <-hold.withdrawnReady():
			RecordRequestWait(ctx, time.Since(waitStarted))
			return 0, withdrawnPrompt()
		case <-ctx.Done():
			RecordRequestWait(ctx, time.Since(waitStarted))
			return 0, ctx.Err()
		}
	}
	// Recording and submitting hold an upgrade admission, so a handoff waits
	// for the prompt instead of ending the daemon between them.
	admission, err := core.UpgradeActivity("API prompt submission")
	if err != nil {
		return 0, ApiFailureUnavailablef("the daemon is shutting down")
	}
	defer admission.Release()
	// A caller that names its command can retry it; one that does not sends
	// a new command each time, so its record gets an identity of its own.
	var historyCommand string
	if commandID != nil {
		historyCommand = *commandID
	} else {
		historyCommand, err = client.NewCommandID("api-history")
		if err != nil {
			return 0, ApiFailureUnavailable(err.Error())
		}
	}
	// The prompt is still held while it is recorded, so an interrupt during the
	// write withdraws it. A withdrawn prompt stays in the history, as an
	// abandoned draft does.
	backend.RecordUserPrompt(ctx, sessionID, historyCommand, text)
	// Taking the hold back and an interrupt withdrawing it are one decision,
	// so a prompt is either submitted or withdrawn, never both.
	if !hold.release() {
		return 0, withdrawnPrompt()
	}
	turnID, err := backend.SubmitHumanPromptWithID(ctx, sessionID, text, commandID)
	if err != nil {
		return 0, ApiFailureFromError(ctx, err)
	}
	return turnID, nil
}

// wakeForPrompt is what EnsureSessionAwakeForInput answered.
type wakeForPrompt struct {
	release func()
	err     error
}

func withdrawnPrompt() *ApiFailure {
	return ApiFailureConflictf("this prompt was withdrawn: its turn was interrupted before the session could take it")
}

// HeldPrompts are the prompts the API is holding until startup or lifecycle
// work finishes.
//
// A held prompt has no turn yet, so interrupting its session withdraws it
// rather than letting it become a turn nobody wants once the worker attaches
// (R2-1). Use the pointer; NewHeldPrompts makes one.
type HeldPrompts struct {
	nextID atomic.Uint64
	// mu guards held: for each session id, the withdrawal signal of each held
	// prompt by hold id.
	mu   sync.Mutex
	held map[string]map[uint64]*async.OneshotSender[struct{}]
}

// NewHeldPrompts is `HeldPrompts::default()`.
func NewHeldPrompts() *HeldPrompts {
	return &HeldPrompts{held: map[string]map[uint64]*async.OneshotSender[struct{}]{}}
}

func (h *HeldPrompts) hold(sessionID string) *heldPrompt {
	id := h.nextID.Add(1) - 1
	withdraw, withdrawn := async.NewOneshot[struct{}]()
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.held == nil {
		h.held = map[string]map[uint64]*async.OneshotSender[struct{}]{}
	}
	if h.held[sessionID] == nil {
		h.held[sessionID] = map[uint64]*async.OneshotSender[struct{}]{}
	}
	h.held[sessionID][id] = withdraw
	return &heldPrompt{
		prompts:   h,
		sessionID: sessionID,
		id:        id,
		withdrawn: withdrawn,
		released:  false,
	}
}

// withdraw withdraws every prompt held for one session, answering how many
// there were.
func (h *HeldPrompts) withdraw(sessionID string) int {
	h.mu.Lock()
	withdrawn := h.held[sessionID]
	delete(h.held, sessionID)
	h.mu.Unlock()
	ids := make([]uint64, 0, len(withdrawn))
	for id := range withdrawn {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		// The holder may have given up on its own in the meantime; then
		// there is nobody left to tell.
		withdrawn[id].Send(struct{}{})
	}
	return len(withdrawn)
}

// take takes one hold back, answering whether it was still held.
func (h *HeldPrompts) take(sessionID string, id uint64) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	prompts, found := h.held[sessionID]
	if !found {
		return false
	}
	_, taken := prompts[id]
	delete(prompts, id)
	if len(prompts) == 0 {
		delete(h.held, sessionID)
	}
	return taken
}

// heldPrompt is one prompt held until its session is ready. Dropping it
// without releasing it (Close), as every refusal does, gives the hold up.
type heldPrompt struct {
	prompts   *HeldPrompts
	sessionID string
	id        uint64
	withdrawn *async.OneshotReceiver[struct{}]
	released  bool
}

// withdrawnReady is closed once an interrupt withdraws this prompt. Only this
// hold's own take drops the sender without sending, and a taken hold is never
// waited on again.
func (p *heldPrompt) withdrawnReady() <-chan struct{} {
	return p.withdrawn.Ready()
}

// release takes the prompt back to submit it: false when an interrupt
// withdrew it first.
func (p *heldPrompt) release() bool {
	p.released = true
	return p.prompts.take(p.sessionID, p.id)
}

// Close is Rust's Drop: an unreleased hold is given up.
func (p *heldPrompt) Close() {
	if !p.released {
		p.prompts.take(p.sessionID, p.id)
	}
}

// promptReadinessWait is how long a prompt waits for startup or lifecycle
// work. Bounded, so the request finishes with its own response, and shorter
// than the CLI's request timeout so the caller reads this answer rather than a
// timeout.
const promptReadinessWait = 60 * time.Second

// promptRefusal is why a session that is not coming up refuses a prompt. A
// failed session will not take one however long the caller waits, so the
// refusal says it failed, why, and what can be done with it instead (launch
// finding R5-8). Resume can repair a retained target or restore an archive,
// so a session Resume is offered for is never told it cannot be resumed.
// Each case is one whole message, worded in the language of the request it
// answers.
func promptRefusal(session *ViewerSession) *ApiFailure {
	if session.Lifecycle != sessionruntime.ViewerLifecycleCategoryFailed {
		if relayTerminalFailure(session.RelayState) {
			return ApiFailureConflictf(
				"the daemon cannot reach this session's worker (relay state %s), so the prompt was not submitted; check `mj sessions --session %s`",
				string(*session.RelayState), session.ID)
		}
		return ApiFailureConflictf("this session cannot take a prompt right now")
	}
	id, destroy := session.ID, session.Capabilities.Destroy
	resume := session.HasResumeSource() && session.Capabilities.Resume
	saved := session.HasCheckpoint || session.FailedLaunchRetry
	if session.LaunchError == nil {
		switch {
		case resume && destroy:
			return ApiFailureConflictf("this session failed, so it cannot take a prompt; resume it with `mj resume --session %s` or remove it with `mj destroy --session %s`.", id, id)
		case resume:
			return ApiFailureConflictf("this session failed, so it cannot take a prompt; resume it with `mj resume --session %s`.", id)
		case saved && destroy:
			return ApiFailureConflictf("this session failed, so it cannot take a prompt; remove it with `mj destroy --session %s`.", id)
		case saved:
			return ApiFailureConflictf("this session failed, so it cannot take a prompt.")
		case destroy:
			return ApiFailureConflictf("this session failed before it saved a checkpoint, so it cannot take a prompt or be resumed; remove it with `mj destroy --session %s`.", id)
		default:
			return ApiFailureConflictf("this session failed before it saved a checkpoint, so it cannot take a prompt or be resumed.")
		}
	}
	// The launch error is worded for the reader too when it was made in
	// pieces, and its words still say it.
	var launchError any = *session.LaunchError
	if session.LaunchErrorWords != nil && session.LaunchErrorWords.English() == *session.LaunchError {
		launchError = *session.LaunchErrorWords
	}
	switch {
	case resume && destroy:
		return ApiFailureConflictf("this session failed, so it cannot take a prompt; resume it with `mj resume --session %s` or remove it with `mj destroy --session %s`. It failed with: %s", id, id, launchError)
	case resume:
		return ApiFailureConflictf("this session failed, so it cannot take a prompt; resume it with `mj resume --session %s`. It failed with: %s", id, launchError)
	case saved && destroy:
		return ApiFailureConflictf("this session failed, so it cannot take a prompt; remove it with `mj destroy --session %s`. It failed with: %s", id, launchError)
	case saved:
		return ApiFailureConflictf("this session failed, so it cannot take a prompt. It failed with: %s", launchError)
	case destroy:
		return ApiFailureConflictf("this session failed before it saved a checkpoint, so it cannot take a prompt or be resumed; remove it with `mj destroy --session %s`. It failed with: %s", id, launchError)
	default:
		return ApiFailureConflictf("this session failed before it saved a checkpoint, so it cannot take a prompt or be resumed. It failed with: %s", launchError)
	}
}

// isComingUp reports whether a session is on its way to taking prompts:
// provisioning, or provisioned and waiting for its worker to attach. Resume
// records a session running before the daemon's relay first reads its
// worker, so a running session whose relay is still trying to read it is
// coming up too.
func isComingUp(session *ViewerSession) bool {
	if !stillLive(session) {
		return false
	}
	if session.State == LaunchingState {
		return true
	}
	stored, ok := core.SessionStateFromStored(session.State)
	if !ok {
		return false
	}
	if stored == core.SessionStateRunning {
		return relayRetrying(session.RelayState)
	}
	return stored == core.SessionStateProvisioning || stored == core.SessionStateDisconnected
}

// relayRetrying reports whether the daemon's relay has not read the worker
// yet but keeps trying: no relay view yet, connecting, or unreachable. The
// relay actor publishes unreachable after a few failed reads and goes on
// retrying or restarting the worker until the session's record is terminal.
func relayRetrying(state *RelayState) bool {
	return state == nil || *state == RelayStateConnecting || *state == RelayStateUnreachable
}

// relayTerminalFailure reports a relay failure that retrying cannot repair:
// the target is missing, or the worker's journal failed verification.
func relayTerminalFailure(state *RelayState) bool {
	return state != nil && *state != RelayStateConnecting && *state != RelayStateConnected && *state != RelayStateUnreachable
}

// awaitingWorkerReport reports whether a session waits only for its worker's
// first report: it is running and no lifecycle work holds it.
func awaitingWorkerReport(session *ViewerSession) bool {
	return session.State == core.SessionStateRunning.AsStr() && session.Operation == nil && !session.Transitioning
}

// stillLive reports whether a session is starting or running without a
// recorded failure.
func stillLive(session *ViewerSession) bool {
	return !session.HasError &&
		(session.Lifecycle == sessionruntime.ViewerLifecycleCategoryStarting ||
			session.Lifecycle == sessionruntime.ViewerLifecycleCategoryLive)
}

// UsageQuery pages through a session's usage: it reads the durable projection
// rather than the live actor, so it answers the same way while a session runs
// and long after it stopped.
type UsageQuery struct {
	AfterSeq *uint64 `json:"after_seq"`
	Limit    *uint   `json:"limit"`
}

// usage is `GET /api/v1/sessions/{session_id}/usage`. Extractors:
// Path<String>, Query<UsageQuery>.
func usage(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	sessionID := r.PathValue("session_id")
	query, err := ExtractQuery[UsageQuery](r, false)
	if err != nil {
		return nil, err
	}
	backend, err := backend(state)
	if err != nil {
		return nil, err
	}
	limit := uint(200)
	if query.Limit != nil {
		limit = *query.Limit
	}
	var afterSeq uint64
	if query.AfterSeq != nil {
		afterSeq = *query.AfterSeq
	}
	page, err := backend.Usage(ctx, sessionID, afterSeq, int(min(max(limit, 1), 1000)))
	if err != nil {
		return nil, err
	}
	if page == nil {
		return nil, ApiFailureNotFoundf("no usage history is recorded for that session")
	}
	return JSONResponse(http.StatusOK, page), nil
}

// usageTree is `GET /api/v1/sessions/{session_id}/usage/tree`.
func usageTree(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	sessionID := r.PathValue("session_id")
	backend, err := backend(state)
	if err != nil {
		return nil, err
	}
	tree, err := backend.UsageTree(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	if tree == nil {
		return nil, ApiFailureNotFoundf("no accounting identity exists for that session")
	}
	return JSONResponse(http.StatusOK, tree), nil
}

// guardianStats is `GET /api/v1/guardian/stats`.
func guardianStats(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	backend, err := backend(state)
	if err != nil {
		return nil, err
	}
	stats, err := backend.GuardianStats(ctx)
	if err != nil {
		return nil, err
	}
	return JSONResponse(http.StatusOK, stats), nil
}

func usageRollup(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	values, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return nil, ApiFailureBadRequest(err.Error())
	}
	query := core.UsageRollupQuery{Top: 5}
	for key, entries := range values {
		if len(entries) != 1 {
			return nil, ApiFailureBadRequestf("duplicate usage parameter %s", key)
		}
		value := entries[0]
		if value == "" {
			return nil, ApiFailureBadRequestf("empty usage parameter %s", key)
		}
		switch key {
		case "project":
			query.Project = &value
		case "workspace":
			query.Workspace = &value
		case "provider":
			query.Provider = &value
		case "profile":
			query.Profile = &value
		case "since":
			query.Since = &value
		case "until":
			query.Until = &value
		case "top":
			n, err := strconv.Atoi(value)
			if err != nil || n < 0 {
				return nil, ApiFailureBadRequestf("invalid top")
			}
			query.Top = n
		case "active_only":
			if value != "true" && value != "false" {
				return nil, ApiFailureBadRequestf("invalid active_only")
			}
			query.ActiveOnly = value == "true"
		case "details":
			if value != "true" && value != "false" {
				return nil, ApiFailureBadRequestf("invalid details")
			}
			query.Details = value == "true"
		default:
			return nil, ApiFailureBadRequestf("unknown usage parameter %s", key)
		}
	}
	if query.Since != nil {
		t, err := core.ParseHistoryTimeBound(*query.Since, false)
		if err != nil {
			return nil, ApiFailureBadRequestf("invalid since")
		}
		query.SinceTime = &t
	}
	if query.Until != nil {
		t, err := core.ParseHistoryTimeBound(*query.Until, true)
		if err != nil {
			return nil, ApiFailureBadRequestf("invalid until")
		}
		query.UntilTime = &t
	}
	if query.SinceTime != nil && query.UntilTime != nil && query.SinceTime.After(*query.UntilTime) {
		return nil, ApiFailureBadRequestf("since is after until")
	}
	backend, err := backend(state)
	if err != nil {
		return nil, err
	}
	report, err := backend.UsageRollup(ctx, query)
	if err != nil {
		if errors.Is(err, store.ErrAmbiguousProjectPath) {
			return nil, ApiFailureBadRequest(err.Error())
		}
		return nil, err
	}
	return JSONResponse(http.StatusOK, report), nil
}

// usageReport is `GET /api/v1/usage/report`. Extractors:
// Query<core.SessionUsageQuery>.
func usageReport(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	query, err := ExtractQuery[core.SessionUsageQuery](r, false)
	if err != nil {
		return nil, err
	}
	backend, err := backend(state)
	if err != nil {
		return nil, err
	}
	report, err := backend.UsageReport(ctx, query)
	if err != nil {
		return nil, err
	}
	return JSONResponse(http.StatusOK, report), nil
}

// transcript is `GET /api/v1/sessions/{session_id}/transcript`: a
// TranscriptResponse. Extractors: Path<String>, Query<TranscriptQuery>. Agents
// read it, so each item's text is English whatever language the request states;
// its body holds the words `mj transcript` shows a person.
func transcript(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	sessionID := r.PathValue("session_id")
	query, err := ExtractQuery[TranscriptQuery](r, false)
	if err != nil {
		return nil, err
	}
	backend, err := backend(state)
	if err != nil {
		return nil, err
	}
	limit := DefaultTranscriptLimit
	if query.Limit != nil {
		limit = *query.Limit
	}
	limit = min(max(limit, 1), MaxTranscriptLimit)
	roles := query.Role
	if query.FinishedOnly {
		if slices.ContainsFunc(query.Role, func(role core.TranscriptRole) bool { return role != core.TranscriptRoleAgent }) {
			return nil, ApiFailureBadRequestf("finished_only can only be combined with role=agent")
		}
		roles = []core.TranscriptRole{core.TranscriptRoleAgent}
	}
	var afterSeq uint64
	if query.AfterSeq != nil {
		afterSeq = *query.AfterSeq
	}
	page, err := backend.Transcript(ctx, sessionID, afterSeq, limit, roles, query.FinishedOnly)
	if err != nil {
		return nil, err
	}
	if page == nil {
		return nil, ApiFailureNotFoundf("no transcript is recorded for that session")
	}
	items := make([]TranscriptItemView, 0, len(page.Items))
	for _, item := range page.Items {
		items = append(items, TranscriptItemView{
			StableID:          item.StableID,
			ToolDetailTrimmed: core.TranscriptBodyDetailTrimmed(item.Body),
			Position:          item.Position,
			Seq:               item.Seq(),
			Role:              core.TranscriptItemRole(item.Body),
			Text:              transcripttext.TranscriptItemText(item),
			CreatedAtMs:       item.CreatedAtMs,
			LastChangedAtMs:   item.LastChangedAtMs,
			Body:              item.Body,
		})
	}
	return JSONResponse(http.StatusOK, TranscriptResponse{
		NextAfterSeq: page.NextAfterSeq,
		SessionID:    sessionID,
		LatestSeq:    page.LatestSeq,
		Execution:    page.Execution,
		Items:        items,
	}), nil
}

// suspendPreflightQuery is the query of the suspend preflight. Rust:
// deny_unknown_fields.
type suspendPreflightQuery struct {
	DryRun            bool `json:"dry_run" serde:"default"`
	WithoutCheckpoint bool `json:"without_checkpoint" serde:"default"`
	HistoryOnly       bool `json:"history_only" serde:"default"`
}

// resolveSuspendBlockers is `POST
// /api/v1/sessions/{session_id}/suspend-resolve-blockers`.
func resolveSuspendBlockers(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	sessionID := r.PathValue("session_id")
	resolved, err := askResolveSuspendBlockers(ctx, state, sessionID, loopbackAuthenticated(state, r.Header))
	if err != nil {
		return nil, err
	}
	resolved.Preflight.LocalizeKeepDirs(requestLocalizer(ctx))
	return JSONResponse(http.StatusOK, resolved), nil
}

// suspendPreflight is `GET /api/v1/sessions/{session_id}/suspend-preflight`.
// Extractors: Path<String>, Query<SuspendPreflightQuery>.
func suspendPreflight(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	sessionID := r.PathValue("session_id")
	query, err := ExtractQuery[suspendPreflightQuery](r, true)
	if err != nil {
		return nil, err
	}
	{
		snapshot := state.snapshotRx.Borrow()
		if _, _, err := sessionView(state, &snapshot, sessionID); err != nil {
			return nil, err
		}
	}
	preflight, err := askSuspendPreflight(ctx, state, sessionID, query.DryRun, query.WithoutCheckpoint, query.HistoryOnly, loopbackAuthenticated(state, r.Header))
	if err != nil {
		return nil, err
	}
	preflight.LocalizeKeepDirs(requestLocalizer(ctx))
	return JSONResponse(http.StatusOK, preflight), nil
}

// suspend suspends a session. Its active Mjolnir sub-agents are stopped
// without a checkpoint and the session is suspended alone; the answer warns
// when some of those sub-agents have not handed back their reports.
// Accepting the suspend is not finishing it (`POST
// /api/v1/sessions/{session_id}/suspend`; 202 with a SuspendSessionResponse).
// Extractors: Path<String>, Option<Json<SuspendRequest>>.
func suspend(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	sessionID := r.PathValue("session_id")
	request, err := ExtractOptionalJSON[suspendRequest](r, true)
	if err != nil {
		return nil, err
	}
	var body suspendRequest
	if request != nil {
		body = *request
	}
	var consent core.SuspendConsent
	if body.SuspendConsent != nil {
		consent = *body.SuspendConsent
	} else {
		consent = core.SuspendConsent{
			DiscardUntracked: body.DiscardUntracked,
			AbortOperations:  body.AbortOperations,
		}
	}
	consent.Interrupt = consent.Interrupt || body.Interrupt
	consent.WithoutCheckpoint = consent.WithoutCheckpoint || body.WithoutCheckpoint
	consent.HistoryOnly = consent.HistoryOnly || body.HistoryOnly
	consent.ConfirmNoCheckpoint = consent.ConfirmNoCheckpoint || body.ConfirmNoCheckpoint
	if err := consent.Validate(); err != nil {
		return nil, newApiError(http.StatusConflict, err.Error())
	}
	var activeChildren []string
	var owningChildrenToSuspend int
	{
		snapshot := state.snapshotRx.Borrow()
		view, session, err := sessionView(state, &snapshot, sessionID)
		if err != nil {
			return nil, err
		}
		for _, id := range session.SubagentSessionIDs {
			if child, found := view.Sessions.Get(id); found && child.Lifecycle.IsDashboardVisible() {
				activeChildren = append(activeChildren, id)
			}
		}
		owningChildrenToSuspend = session.owningChildrenToSuspend
	}
	backend, err := backend(state)
	if err != nil {
		return nil, err
	}
	// Counted before the suspend is sent, which is what stops the children.
	notHandedBack := 0
	for _, childID := range activeChildren {
		handedBack, err := backend.SubagentHandedBack(ctx, childID)
		if err != nil {
			slog.Warn("could not tell whether a sub-agent handed back; warning about it",
				"session_id", sessionID, "child_id", childID, "error", err.Error())
			handedBack = false
		}
		if !handedBack {
			notHandedBack++
		}
	}
	if consent.Interrupt {
		if err := backend.CancelStart(ctx, sessionID); err != nil {
			return nil, ApiFailureFromError(ctx, err)
		}
	}
	if _, err := sendAction(ctx, state, ControllerActionSuspend{
		SessionID:           sessionID,
		Interrupt:           consent.Interrupt,
		DiscardUntracked:    consent.DiscardUntracked,
		AbortOperations:     consent.AbortOperations,
		WithoutCheckpoint:   consent.WithoutCheckpoint,
		ConfirmNoCheckpoint: consent.ConfirmNoCheckpoint,
		HistoryOnly:         consent.HistoryOnly,
	}); err != nil {
		return nil, err
	}
	var warnings []string
	if warning, ok := core.SuspendWarning(notHandedBack); ok {
		warnings = append(warnings, warning)
	}
	if warning, ok := core.OwningChildrenSuspendWarning(uint64(owningChildrenToSuspend)); ok {
		warnings = append(warnings, warning)
	}
	response := SuspendSessionResponse{
		SessionID:              sessionID,
		StoppedSubagents:       uint64(len(activeChildren)),
		SubagentsNotHandedBack: uint64(notHandedBack),
	}
	if len(warnings) > 0 {
		warning := strings.Join(warnings, " ")
		response.Warning = &warning
	}
	return JSONResponse(http.StatusAccepted, response), nil
}

// suspendRequest is the body of a suspend. Rust: deny_unknown_fields.
type suspendRequest struct {
	Interrupt bool `json:"interrupt" serde:"default"`
	// AcknowledgeActiveSubagents: older clients send this to suspend a
	// parent with active sub-agents. A suspend now always stops them, so it is
	// accepted and ignored.
	AcknowledgeActiveSubagents bool                 `json:"acknowledge_active_subagents" serde:"default"`
	DiscardUntracked           core.DiscardConsent  `json:"discard_untracked" serde:"default"`
	AbortOperations            core.DiscardConsent  `json:"abort_operations" serde:"default"`
	WithoutCheckpoint          bool                 `json:"without_checkpoint" serde:"default"`
	HistoryOnly                bool                 `json:"history_only" serde:"default"`
	SuspendConsent             *core.SuspendConsent `json:"suspend_consent" serde:"default"`
	ConfirmNoCheckpoint        bool                 `json:"confirm_no_checkpoint" serde:"default"`
}

// destroy is `POST /api/v1/sessions/{session_id}/destroy`. Extractors:
// Path<String>, Option<Json<DestroyRequest>>.
func destroy(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	sessionID := r.PathValue("session_id")
	if _, err := ExtractOptionalJSON[destroyRequest](r, true); err != nil {
		return nil, err
	}
	backend, err := backend(state)
	if err != nil {
		return nil, err
	}
	if err := backend.CancelStart(ctx, sessionID); err != nil {
		return nil, ApiFailureFromError(ctx, err)
	}
	return sendAction(ctx, state, ControllerActionDestroy{SessionID: sessionID})
}

// destroyRequest is the (empty) body of a destroy. Rust: deny_unknown_fields.
type destroyRequest struct{}

// sessionNotices: the safe recent notices outlive their session record.
// Absence here says nothing about completion: an accepted Destroy can still
// be running (`GET /api/v1/sessions/{session_id}/notices`).
func sessionNotices(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	sessionID := r.PathValue("session_id")
	snapshot := state.snapshotRx.Borrow()
	notices := []wiretypes.RuntimeNotice{}
	for _, notice := range wiretypes.NoticesIn(snapshot.Notices, requestLocalizer(ctx)) {
		if notice.SessionID == sessionID {
			notices = append(notices, notice)
		}
	}
	return JSONResponse(http.StatusOK, notices), nil
}

// turnControl submits an exact worker-published control without selecting a
// newer target (`POST /api/v1/sessions/{session_id}/turn-control`).
// Extractors: Path<String>, Json<core.RelayCommand> (decoded through
// core's relay command decoder).
func turnControl(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	sessionID := r.PathValue("session_id")
	data, err := ExtractJSONBody(r)
	if err != nil {
		return nil, err
	}
	if err := core.SerdeJSONValueError(data); err != nil {
		return nil, JSONSyntaxRejection(err)
	}
	command, err := core.UnmarshalRelayCommandJSON(data)
	if err != nil {
		return nil, JSONDataRejection(err)
	}
	if !IsTurnControlCommand(command) {
		return nil, ApiFailureBadRequestf("unsupported turn-control command")
	}
	return sendAction(ctx, state, ControllerActionTurnControl{SessionID: sessionID, Command: command})
}

// interruptTurn is `POST /api/v1/sessions/{session_id}/interrupt-turn`.
func interruptTurn(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	sessionID := r.PathValue("session_id")
	// A prompt held until its session is ready has no turn to stop, so
	// interrupting the session withdraws it. Only a session that also has a
	// turn of its own goes on to the daemon. The session is looked up before
	// anything is withdrawn: when the view cannot be read, the answer changes
	// nothing, so the caller can ask again.
	snapshot := state.snapshotRx.Borrow()
	_, session, err := sessionView(state, &snapshot, sessionID)
	var unknown unknownSessionError
	if err != nil && !errors.As(err, &unknown) {
		return nil, err
	}
	if state.heldPrompts.withdraw(sessionID) > 0 && (err != nil || !session.Capabilities.InterruptTurn) {
		return StatusResponse(http.StatusAccepted), nil
	}
	return sendAction(ctx, state, ControllerActionInterruptTurn{SessionID: sessionID})
}

// startReview reviews committed work through the push gate. Refusals,
// including tracked uncommitted changes or an unsupported harness, reach the
// caller as 409 (`POST /api/v1/sessions/{session_id}/review`; 202 with a
// StartReviewResponse).
func startReview(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	sessionID := r.PathValue("session_id")
	if _, err := sendAction(ctx, state, ControllerActionStartReview{SessionID: sessionID}); err != nil {
		return nil, err
	}
	return JSONResponse(http.StatusAccepted, StartReviewResponse{SessionID: sessionID, Started: true}), nil
}

// reviewStatus is the review the session has open, if any, as the viewer
// shows it, worded for the client (`GET
// /api/v1/sessions/{session_id}/review`).
func reviewStatus(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	sessionID := r.PathValue("session_id")
	snapshot := state.snapshotRx.Borrow()
	_, session, err := sessionView(state, &snapshot, sessionID)
	if err != nil {
		return nil, err
	}
	response := ReviewStatusResponse{Trigger: session.ReviewTrigger, SessionID: sessionID}
	if session.TurnReview != nil {
		review := session.TurnReview.In(requestLocalizer(ctx))
		response.Review = &review
	}
	return JSONResponse(http.StatusOK, response), nil
}

// finishedReview is a finished review's per-reviewer output. `review` selects
// one by id; without it the newest finished review answers (`GET
// /api/v1/sessions/{session_id}/reviews`). Extractors: Path<String>,
// Query<FinishedReviewQuery> (deny_unknown_fields). A reviewer's name, why it
// failed and why its turn ended are worded for the client.
func finishedReview(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	sessionID := r.PathValue("session_id")
	query, err := ExtractQuery[FinishedReviewQuery](r, true)
	if err != nil {
		return nil, err
	}
	{
		snapshot := state.snapshotRx.Borrow()
		if _, _, err := sessionView(state, &snapshot, sessionID); err != nil {
			return nil, err
		}
	}
	backend, err := backend(state)
	if err != nil {
		return nil, err
	}
	review, err := backend.FinishedReview(ctx, sessionID, query.Review)
	if err != nil {
		return nil, err
	}
	if review == nil && query.Review != nil {
		return nil, ApiFailureNotFoundf("no finished review %s for session %s", *query.Review, sessionID)
	}
	if review != nil {
		worded := *review
		worded.Roles = slices.Clone(review.Roles)
		for i := range worded.Roles {
			label := core.ReviewRoleLabel(worded.Roles[i].Role)
			worded.Roles[i].Label = label.WordedAs(worded.Roles[i].Label, requestLocalizer(ctx))
			worded.Roles[i].Verdict = core.ReviewVerdictIn(worded.Roles[i].Verdict, requestLocalizer(ctx))
			if turn := worded.Roles[i].Turn; turn != nil {
				said := turn.In(requestLocalizer(ctx))
				worded.Roles[i].Turn = &said
			}
		}
		review = &worded
	}
	return JSONResponse(http.StatusOK, FinishedReviewResponse{SessionID: sessionID, Review: review}), nil
}

// sendAction hands an action to the controller and answers 202 when it is
// accepted, or the failure its outcome maps to.
func sendAction(ctx context.Context, state *serverState, action ControllerAction) (*Response, error) {
	if err := validateActionLive(ctx, state, action); err != nil {
		return nil, err
	}
	reply, outcomeRx := async.NewOneshot[ActionOutcome]()
	if err := state.actionTx.Send(ctx, ControllerRequest{Action: action, Reply: reply}); err != nil {
		return nil, ApiFailureUnavailablef("the controller is not accepting actions")
	}
	outcome, err := outcomeRx.Recv(ctx)
	if err != nil {
		return nil, ApiFailureUnavailablef("the controller dropped this action")
	}
	if rejection := outcome.rejection(); rejection != nil {
		return nil, apiFailureFromApiError(rejection)
	}
	return StatusResponse(http.StatusAccepted), nil
}

// clearQueue cancels queued input without interrupting the current turn or
// releasing files (`POST /api/v1/sessions/{session_id}/queued-prompts/clear`;
// 202 with a PromptResponse). Extractors: Path<String>,
// Json<ClearQueueRequest> (deny_unknown_fields).
func clearQueue(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	sessionID := r.PathValue("session_id")
	request, err := ExtractJSON[ClearQueueRequest](r, true)
	if err != nil {
		return nil, err
	}
	{
		snapshot := state.snapshotRx.Borrow()
		if _, _, err := sessionView(state, &snapshot, sessionID); err != nil {
			return nil, err
		}
	}
	var commandID string
	if request.CommandID != nil {
		commandID = *request.CommandID
	} else {
		generated, err := core.NewSessionID()
		if err != nil {
			return nil, ApiFailureFromError(ctx, err)
		}
		commandID = "api-clear-queue-" + generated
	}
	if err := validatePublicID(commandID); err != nil {
		return nil, err
	}
	backend, err := backend(state)
	if err != nil {
		return nil, err
	}
	handle, err := backend.SessionHandle(ctx, sessionID)
	if err != nil {
		return nil, ApiFailureFromError(ctx, err)
	}
	if handle == nil {
		return nil, ApiFailureConflictf("session has no live worker")
	}
	turnID, err := handle.Submit(ctx, commandID, core.RelayCommandClearQueuedPrompts{})
	if err != nil {
		return nil, ApiFailureFromError(ctx, err)
	}
	return JSONResponse(http.StatusAccepted, PromptResponse{TurnID: turnID}), nil
}

// containerUpgradePreview: engine inspection runs in the controller's
// supervised background work (`GET
// /api/v1/sessions/{session_id}/container-upgrade`).
func containerUpgradePreview(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	sessionID := r.PathValue("session_id")
	if err := validatePublicID(sessionID); err != nil {
		return nil, err
	}
	{
		snapshot := state.snapshotRx.Borrow()
		if _, _, err := sessionView(state, &snapshot, sessionID); err != nil {
			return nil, err
		}
	}
	backend, err := viewerBackend(state)
	if err != nil {
		return nil, err
	}
	preview, err := backend.ContainerUpgradePreview(ctx, sessionID, loopbackAuthenticated(state, r.Header))
	if err != nil {
		return nil, err
	}
	if preview.Failed {
		return nil, ApiFailureUnavailablef("the controller could not check this session")
	}
	return JSONResponse(http.StatusOK, preview.Value), nil
}

// upgradeContainer is `POST /api/v1/sessions/{session_id}/container-upgrade`.
// Extractors: Path<String>, Json<core.ContainerUpgradeRequest>.
func upgradeContainer(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	sessionID := r.PathValue("session_id")
	request, err := ExtractJSON[core.ContainerUpgradeRequest](r, false)
	if err != nil {
		return nil, err
	}
	if request.Selection.SessionID != sessionID {
		return nil, ApiFailureBadRequestf("upgrade selection belongs to another session")
	}
	recordRequestSession(ctx, request.Selection.SessionID)
	return sendAction(ctx, state, ControllerActionUpgradeContainer{Request: request})
}

// cancelContainerUpgrade is `DELETE
// /api/v1/sessions/{session_id}/container-upgrade`.
func cancelContainerUpgrade(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	return sendAction(ctx, state, ControllerActionCancelContainerUpgrade{SessionID: r.PathValue("session_id")})
}

// restartAgent is `POST /api/v1/sessions/{session_id}/restart`.
func restartAgent(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	return sendAction(ctx, state, ControllerActionRestart{
		SessionID:                      r.PathValue("session_id"),
		AcknowledgeContainerRecreation: false,
	})
}
