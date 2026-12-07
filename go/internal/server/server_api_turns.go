// Port of mj-server/src/server/api/turns.rs.

package server

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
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
	panic("unported: mj-server/src/server/api/turns.rs transcript_history")
}

// nativeAgentHistory is `GET
// /api/v1/sessions/{session_id}/native-agents/{child_id}/history`.
// Extractors: HeaderMap, Path<(String, String)>,
// Query<NativeAgentHistoryQuery>.
func nativeAgentHistory(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/turns.rs native_agent_history")
}

// toolCallDetailResponse is what the tool-call detail routes answer: serde's
// internally tagged enum, `tag = "status"`, snake_case.
type toolCallDetailResponse interface {
	isToolCallDetailResponse()
}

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

func (toolCallDetailResponseFull) isToolCallDetailResponse()        {}
func (toolCallDetailResponseUnavailable) isToolCallDetailResponse() {}

// renderToolCallDetail answers a stored tool row's detail, or a not-found
// failure when there is none.
func renderToolCallDetail(ctx context.Context, stableID string, detail core.ToolCallDetailResult) (*Response, error) {
	panic("unported: mj-server/src/server/api/turns.rs ToolCallDetailResponse::render")
}

// toolCallDetail is `GET /api/v1/sessions/{session_id}/items/{stable_id}/detail`.
// Extractors: Path<(String, String)>.
func toolCallDetail(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/turns.rs tool_call_detail")
}

// nativeAgentToolCallDetail is `GET
// /api/v1/sessions/{session_id}/native-agents/{child_id}/items/{stable_id}/detail`.
// Extractors: Path<(String, String, String)>.
func nativeAgentToolCallDetail(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/turns.rs native_agent_tool_call_detail")
}

// prompt is `POST /api/v1/sessions/{session_id}/prompt`: it answers 202 with a
// PromptResponse. Extractors: Path<String>, Json<PromptRequest>
// (deny_unknown_fields).
func prompt(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/turns.rs prompt")
}

// submitPrompt submits the user's prompt, answering its relay acceptance
// ordinal. This is the one path a prompt from the user takes, whether it came
// to the prompt endpoint or as a message with no sender.
func submitPrompt(ctx context.Context, state *serverState, sessionID, text string, commandID *string) (uint64, error) {
	panic("unported: mj-server/src/server/api/turns.rs submit_prompt")
}

func withdrawnPrompt() *ApiFailure {
	panic("unported: mj-server/src/server/api/turns.rs withdrawn_prompt")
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
	held map[string]map[uint64]*sessionruntime.OneshotSender[struct{}]
}

// NewHeldPrompts is `HeldPrompts::default()`.
func NewHeldPrompts() *HeldPrompts {
	return &HeldPrompts{held: map[string]map[uint64]*sessionruntime.OneshotSender[struct{}]{}}
}

func (h *HeldPrompts) hold(sessionID string) *heldPrompt {
	panic("unported: mj-server/src/server/api/turns.rs HeldPrompts::hold")
}

// withdraw withdraws every prompt held for one session, answering how many
// there were.
func (h *HeldPrompts) withdraw(sessionID string) int {
	panic("unported: mj-server/src/server/api/turns.rs HeldPrompts::withdraw")
}

// take takes one hold back, answering whether it was still held.
func (h *HeldPrompts) take(sessionID string, id uint64) bool {
	panic("unported: mj-server/src/server/api/turns.rs HeldPrompts::take")
}

// heldPrompt is one prompt held until its session is ready. Dropping it
// without releasing it (Close), as every refusal does, gives the hold up.
type heldPrompt struct {
	prompts   *HeldPrompts
	sessionID string
	id        uint64
	withdrawn *sessionruntime.OneshotReceiver[struct{}]
	released  bool
}

// waitWithdrawn resolves once an interrupt withdraws this prompt (it blocks
// until then or ctx ends).
func (p *heldPrompt) waitWithdrawn(ctx context.Context) {
	panic("unported: mj-server/src/server/api/turns.rs HeldPrompt::withdrawn")
}

// release takes the prompt back to submit it: false when an interrupt
// withdrew it first.
func (p *heldPrompt) release() bool {
	panic("unported: mj-server/src/server/api/turns.rs HeldPrompt::release")
}

// Close is Rust's Drop: an unreleased hold is given up.
func (p *heldPrompt) Close() {
	panic("unported: mj-server/src/server/api/turns.rs HeldPrompt::drop")
}

// promptReadinessWait is how long a prompt waits for startup or lifecycle
// work. Bounded, so the request finishes with its own response, and shorter
// than the CLI's request timeout so the caller reads this answer rather than a
// timeout.
const promptReadinessWait = 60 * time.Second

// promptRefusal is why a session that is not coming up refuses a prompt. A
// failed session will not take one however long the caller waits, so the
// refusal says it failed, why, and what can be done with it instead (launch
// finding R5-8). Resume can repair a retained target or restore an archive.
func promptRefusal(session *ViewerSession) string {
	panic("unported: mj-server/src/server/api/turns.rs prompt_refusal")
}

// isComingUp reports whether a session is on its way to taking prompts:
// provisioning, or provisioned and waiting for its worker to attach.
func isComingUp(session *ViewerSession) bool {
	panic("unported: mj-server/src/server/api/turns.rs is_coming_up")
}

// stillLive reports whether a session is starting or running without a
// recorded failure.
func stillLive(session *ViewerSession) bool {
	panic("unported: mj-server/src/server/api/turns.rs still_live")
}

// UsageQuery pages through a session's usage: it reads the durable projection
// rather than the live actor, so it answers the same way while a session runs
// and long after it stopped.
type UsageQuery struct {
	AfterSeq *uint64 `json:"after_seq"`
	Limit    *int    `json:"limit"`
}

// usage is `GET /api/v1/sessions/{session_id}/usage`. Extractors:
// Path<String>, Query<UsageQuery>.
func usage(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/turns.rs usage")
}

// usageTree is `GET /api/v1/sessions/{session_id}/usage/tree`.
func usageTree(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/turns.rs usage_tree")
}

// guardianStats is `GET /api/v1/guardian/stats`.
func guardianStats(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/turns.rs guardian_stats")
}

// usageReport is `GET /api/v1/usage/report`. Extractors:
// Query<core.SessionUsageQuery>.
func usageReport(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/turns.rs usage_report")
}

// transcript is `GET /api/v1/sessions/{session_id}/transcript`: a
// TranscriptResponse. Extractors: Path<String>, Query<TranscriptQuery>.
func transcript(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/turns.rs transcript")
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
	panic("unported: mj-server/src/server/api/turns.rs resolve_suspend_blockers")
}

// suspendPreflight is `GET /api/v1/sessions/{session_id}/suspend-preflight`.
// Extractors: Path<String>, Query<SuspendPreflightQuery>.
func suspendPreflight(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/turns.rs suspend_preflight")
}

// suspend suspends a session. Its active Mjolnir sub-agents are stopped
// without a checkpoint and the session is suspended alone; the answer warns
// when some of those sub-agents have not handed back their reports.
// Accepting the suspend is not finishing it (`POST
// /api/v1/sessions/{session_id}/suspend`; 202 with a SuspendSessionResponse).
// Extractors: Path<String>, Option<Json<SuspendRequest>>.
func suspend(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/turns.rs suspend")
}

// suspendRequest is the body of a suspend. Rust: deny_unknown_fields.
type suspendRequest struct {
	Interrupt bool `json:"interrupt" serde:"default"`
	// AcknowledgeActiveSubagents: older clients send this to suspend a
	// parent with active sub-agents. A suspend now always stops them, so it is
	// accepted and ignored.
	AcknowledgeActiveSubagents bool                  `json:"acknowledge_active_subagents" serde:"default"`
	DiscardUntracked           core.UntrackedConsent `json:"discard_untracked" serde:"default"`
	AbortOperations            core.OperationConsent `json:"abort_operations" serde:"default"`
	WithoutCheckpoint          bool                  `json:"without_checkpoint" serde:"default"`
	HistoryOnly                bool                  `json:"history_only" serde:"default"`
	SuspendConsent             *core.SuspendConsent  `json:"suspend_consent" serde:"default"`
	ConfirmNoCheckpoint        bool                  `json:"confirm_no_checkpoint" serde:"default"`
}

// destroy is `POST /api/v1/sessions/{session_id}/destroy`. Extractors:
// Path<String>, Option<Json<DestroyRequest>>.
func destroy(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/turns.rs destroy")
}

// destroyRequest is the (empty) body of a destroy. Rust: deny_unknown_fields.
type destroyRequest struct{}

// sessionNotices: the safe recent notices outlive their session record.
// Absence here says nothing about completion: an accepted Destroy can still
// be running (`GET /api/v1/sessions/{session_id}/notices`).
func sessionNotices(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/turns.rs session_notices")
}

// turnControl submits an exact worker-published control without selecting a
// newer target (`POST /api/v1/sessions/{session_id}/turn-control`).
// Extractors: Path<String>, Json<core.RelayCommand> (decoded through
// core's relay command decoder).
func turnControl(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/turns.rs turn_control")
}

// interruptTurn is `POST /api/v1/sessions/{session_id}/interrupt-turn`.
func interruptTurn(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/turns.rs interrupt_turn")
}

// startReview reviews committed work through the push gate. Refusals,
// including tracked uncommitted changes or an unsupported harness, reach the
// caller as 409 (`POST /api/v1/sessions/{session_id}/review`; 202 with a
// StartReviewResponse).
func startReview(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/turns.rs start_review")
}

// reviewStatus is the review the session has open, if any, as the viewer
// shows it (`GET /api/v1/sessions/{session_id}/review`).
func reviewStatus(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/turns.rs review_status")
}

// finishedReview is a finished review's per-reviewer output. `review` selects
// one by id; without it the newest finished review answers (`GET
// /api/v1/sessions/{session_id}/reviews`). Extractors: Path<String>,
// Query<FinishedReviewQuery> (deny_unknown_fields).
func finishedReview(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/turns.rs finished_review")
}

// sendAction hands an action to the controller and answers 202 when it is
// accepted, or the failure its outcome maps to.
func sendAction(ctx context.Context, state *serverState, action ControllerAction) (*Response, error) {
	panic("unported: mj-server/src/server/api/turns.rs send_action")
}

// clearQueue cancels queued input without interrupting the current turn or
// releasing files (`POST /api/v1/sessions/{session_id}/queued-prompts/clear`;
// 202 with a PromptResponse). Extractors: Path<String>,
// Json<ClearQueueRequest> (deny_unknown_fields).
func clearQueue(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/turns.rs clear_queue")
}

// containerUpgradePreview: engine inspection runs in the controller's
// supervised background work (`GET
// /api/v1/sessions/{session_id}/container-upgrade`).
func containerUpgradePreview(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/turns.rs container_upgrade_preview")
}

// upgradeContainer is `POST /api/v1/sessions/{session_id}/container-upgrade`.
// Extractors: Path<String>, Json<core.ContainerUpgradeRequest>.
func upgradeContainer(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/turns.rs upgrade_container")
}

// cancelContainerUpgrade is `DELETE
// /api/v1/sessions/{session_id}/container-upgrade`.
func cancelContainerUpgrade(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/turns.rs cancel_container_upgrade")
}

// restartAgent is `POST /api/v1/sessions/{session_id}/restart`.
func restartAgent(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/turns.rs restart_agent")
}
