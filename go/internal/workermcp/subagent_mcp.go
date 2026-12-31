// Port of mj-worker-mcp/src/subagent_mcp.rs.
//
// Mjolnir-owned delegation tools for Claude, Codex, DSH, and OpenCode
// sessions.
//
// JSON values (serde_json::Value) are github.com/BrokkAi/acp-go/jsonvalue
// values, as mcp_stdio's are: the Rust build's serde_json keeps object
// members in insertion order (preserve_order, which the ACP crate turns on),
// and jsonvalue.Object does the same, so the tools and answers this server
// writes have Rust's member order.

package workermcp

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/serdejson"
)

// handbackUnansweredAdvice is a child's advice when Mjolnir has not
// confirmed its report. Calling again is safe: a report that did arrive is
// refused as already delivered.
const handbackUnansweredAdvice = "It may still be recorded; call handback again with the same report. An answer that it was already delivered means the first call arrived."

// reviewUnansweredAdvice: a review whose preparation outlasts the reply
// window keeps preparing; no deadline stops it (#1503). Calling again is
// safe: Mjolnir refuses it while that review prepares or runs, and starts
// one if that review did not start.
const reviewUnansweredAdvice = "The review may still be preparing. Call request_review again to find out: it answers that a review is already open while this one prepares or runs, and starts a new review if this one did not start."

// unansweredAdviceText is Rust's UNANSWERED_ADVICE (renamed because the
// function unanswered_advice takes the Go name unansweredAdvice): what the
// model is told when Mjolnir has not answered a request. It may still run,
// so repeating it blindly could spawn a second child or send the same input
// twice. list_agents shows what actually happened.
const unansweredAdviceText = "It may still run; call list_agents to see the children's state before repeating this call. If you know the child's id or spawn request id, pass child_session_id or spawn_request_id to list that child directly; pass include_stopped true to include closed children."

// spawnLookupAdvice: an unanswered spawn may still run, and the two places
// list_agents can show it name its request.
const spawnLookupAdvice = "Call list_agents with spawn_request_id set to this request_id (it matches pending_spawns[].request_id or agents[].spawn_request_id) before spawning a replacement."

func isSpawn(action core.SubagentToolAction) bool {
	switch action.(type) {
	case core.SubagentToolActionSpawn, core.SubagentToolActionSpawnOrchestrator:
		return true
	default:
		return false
	}
}

// unansweredAdvice is what to do about a request Mjolnir has not answered,
// for this action.
func unansweredAdvice(action core.SubagentToolAction) string {
	switch action.(type) {
	case core.SubagentToolActionHandback:
		return handbackUnansweredAdvice
	case core.SubagentToolActionFetch:
		return "The fetch is safe to repeat; call fetch again for its result."
	case core.SubagentToolActionReadRemote:
		return "The read is safe to repeat; call read_remote again for its result."
	case core.SubagentToolActionRequestReview:
		return reviewUnansweredAdvice
	default:
		if isSpawn(action) {
			return spawnLookupAdvice
		}
		return unansweredAdviceText
	}
}

// DaemonContact is what the worker can say about a request the daemon has
// not answered. The worker sends it with an answer that has no result.
// Unknown fields are refused.
type DaemonContact struct {
	// PickedUp is whether the daemon has read the worker's queue since this
	// request joined it.
	PickedUp bool `json:"picked_up"`
	// LastCollectedSecondsAgo is seconds since the daemon last read the
	// queue; nil when it has not read it since the worker started.
	LastCollectedSecondsAgo *uint64 `json:"last_collected_seconds_ago,omitempty"`
}

// UnmarshalJSON refuses unknown fields and requires picked_up, as serde's
// deny_unknown_fields does.
func (c *DaemonContact) UnmarshalJSON(data []byte) error {
	type plain DaemonContact
	return serdejson.Decode(data, (*plain)(c), serdejson.Options{Deny: true})
}

// daemonContactFromReply reads the contact from a worker answer. An older
// worker does not send it.
func daemonContactFromReply(reply any) *DaemonContact {
	daemon, ok := subagentMCPGet(reply, "daemon")
	if !ok {
		return nil
	}
	data, err := jsonvalue.Marshal(daemon)
	if err != nil {
		return nil
	}
	var contact DaemonContact
	if json.Unmarshal(data, &contact) != nil {
		return nil
	}
	return &contact
}

// pendingReply is the degraded answer when the worker has taken the request
// but the daemon has not completed it in time. The request stays queued; the
// model must check on it itself, because nothing is ever pushed into its
// conversation.
//
// A daemon that has not collected the queue for the whole presence grace no
// longer reaches this path: the worker answers daemon_unavailable itself.
func pendingReply(requestID string, action core.SubagentToolAction, daemon *DaemonContact) (any, bool) {
	status := "Mjolnir has not answered this request yet."
	if daemon != nil {
		status = "Mjolnir picked up this request but has not finished it."
	}
	reply := subagentObject(
		"request_id", requestID,
		"accepted", true,
		"note", status+" "+unansweredAdvice(action),
	)
	if isSpawn(action) {
		reply.Set("status", "pending")
	}
	return reply, false
}

// ReplyTimeout is how long an action may take to be answered. The daemon
// must notice the queued request, run the action (a spawn may provision a
// child session) and complete it back to the worker. The worker answers a
// little sooner by itself, so it can say whether the daemon picked it up.
const ReplyTimeout = 120 * time.Second

// WorkerReplyMargin leaves time for the worker to report whether the
// daemon picked up the request before the MCP caller gives up (#1197).
const WorkerReplyMargin = 10 * time.Second

// stillClosingReply is the answer to a close Mjolnir has not confirmed
// within the call's budget.
//
// A close is finished when the child's process tree is gone, which is later
// than the moment the request was taken: it cancels whatever owned the
// session, checkpoints, seals the relay and tears the target down. Calling
// that "accepted" told a parent nothing it could act on, and a parent that
// then spawned the replacement child stacked both process trees inside one
// container until it ran out of process slots (#1087). So say what is true
// - the close may still be running - and name the one tool that can observe
// the child being gone. The reply carries no lifecycle reference: that is
// minted daemon-side when the close is admitted, and by definition no
// daemon answer has come back on this path to carry it.
func stillClosingReply(requestID, childSessionID, reason string) jsonvalue.Object {
	return subagentObject(
		"request_id", requestID,
		"child_session_id", childSessionID,
		"closed", false,
		"status", "still_closing",
		"note", reason,
		"next_action", "Use list_agents with child_session_id to observe this child. This child may remain in state stopping until teardown reaches stopped. Do not spawn a replacement child before then.",
	)
}

// dryRunUnansweredReply is the answer to a dry-run close preview Mjolnir
// has not answered within the call's budget. A dry run never stops the
// child, so the still_closing guidance (wait for the child to stop before
// spawning a replacement) would leave a parent waiting forever. Say the
// preview got no answer instead; nothing changed, and asking again is
// safe because a preview changes nothing.
func dryRunUnansweredReply(requestID, childSessionID, reason string) jsonvalue.Object {
	return subagentObject(
		"request_id", requestID,
		"child_session_id", childSessionID,
		"closed", false,
		"dry_run", true,
		"status", "dry_run_unanswered",
		"note", reason+" Nothing was changed: a dry run changes nothing, and the preview may still be computed. Call close with dry_run again to retry.",
	)
}

// replyTimeoutFor is Rust's reply_timeout (renamed so it does not read as
// the constant REPLY_TIMEOUT, Go's ReplyTimeout): calls use the same bounded
// reply window.
func replyTimeoutFor(_ core.SubagentToolAction, _ *core.HarnessKind) time.Duration {
	return ReplyTimeout
}

// unansweredReply explains an unconfirmed close or a request with no reply.
func unansweredReply(requestID string, action core.SubagentToolAction, waited time.Duration) (any, bool) {
	seconds := uint64(waited / time.Second)
	if closing, ok := action.(core.SubagentToolActionCloseAgent); ok {
		if closing.DryRun {
			return dryRunUnansweredReply(requestID, closing.ChildSessionID, fmt.Sprintf(
				"Mjolnir did not answer this dry-run close preview within %d seconds.", seconds)), true
		}
		return stillClosingReply(requestID, closing.ChildSessionID, fmt.Sprintf(
			"Mjolnir did not confirm this close within %d seconds. The close may still be running, so this child is not known to be gone.",
			seconds)), false
	}
	reply := subagentObject(
		"request_id", requestID,
		"error", fmt.Sprintf("Mjolnir did not answer this request within %d seconds. %s", seconds, unansweredAdvice(action)),
	)
	if isSpawn(action) {
		reply.Set("status", "confirmation_timed_out")
	}
	return reply, true
}

// A lost reply after a possible write cannot tell us whether the worker
// acted. Keep the request ID with the guidance for reconciling this action.
func lostReply(requestID string, action core.SubagentToolAction, cause error) (any, bool) {
	var message string
	switch a := action.(type) {
	case core.SubagentToolActionCloseAgent:
		if a.DryRun {
			return dryRunUnansweredReply(requestID, a.ChildSessionID, fmt.Sprintf(
				"Mjolnir could not return the close preview (%v).", cause)), true
		}
		return stillClosingReply(requestID, a.ChildSessionID, fmt.Sprintf(
			"The outcome of this close is unknown (%v). The child may still be stopping.", cause)), false
	case core.SubagentToolActionSendMessage:
		message = "The exchange with Mjolnir failed, so whether this message went out is unknown; do not resend it automatically: " + cause.Error()
	default:
		message = fmt.Sprintf("The outcome of this request is unknown (%v). %s", cause, unansweredAdvice(action))
	}
	return subagentObject("request_id", requestID, "error", message), true
}

// modelFacing is what the model reads for one answer. The daemon and the
// worker both put the answer's own JSON into SubagentToolResult.Message, so
// handing the envelope back would leave the model parsing JSON out of a
// string inside a wrapper. Unwrap it, keeping request_id alongside the
// answer.
func modelFacing(requestID string, result any) any {
	messageValue, _ := subagentMCPGet(result, "message")
	message, ok := messageValue.(string)
	if !ok {
		return result
	}
	payload, err := jsonvalue.Parse([]byte(message))
	answer, isObject := payload.(jsonvalue.Object)
	if err != nil || !isObject {
		return result
	}
	if _, ok := answer.Get("request_id"); !ok {
		answer = append(answer, jsonvalue.Member{Key: "request_id", Value: requestID})
	}
	return answer
}

// ParentTools is what a parent's tool set offers, from the worker's launch
// configuration.
type ParentTools struct {
	Oracle bool
	// SubtleSubagents is whether spawn offers the subtle task type. Without
	// it, spawn has no task_type and every child uses the straightforward
	// choice.
	SubtleSubagents bool
	// OrchestratorsEnabled is whether a top-level parent can start
	// standalone orchestrators.
	OrchestratorsEnabled bool
}

// DefaultParentTools is Rust's ParentTools::default().
func DefaultParentTools() ParentTools {
	return ParentTools{Oracle: false, SubtleSubagents: true, OrchestratorsEnabled: false}
}

// childReportBudget: every harness already supplies the worker socket. Its
// adjacent launch file carries controller-authored settings even when the
// harness filters its env.
type childReportBudget struct {
	directory string
	limit     uint64
}

// childReportBudgetFromLaunch reads the budget from the launch settings;
// nil when an older controller configured no budget.
func childReportBudgetFromLaunch(launch any) (*childReportBudget, error) {
	environment, _ := subagentMCPGet(launch, "environment")
	directoryValue, _ := subagentMCPGet(environment, core.ChildReportDirEnv)
	limitValue, _ := subagentMCPGet(environment, core.ChildReportLimitEnv)
	directory, hasDirectory := directoryValue.(string)
	limitText, hasLimit := limitValue.(string)
	if !hasDirectory || !hasLimit {
		// Older controllers did not configure a report budget.
		return nil, nil
	}
	limit, err := strconv.ParseUint(strings.TrimPrefix(limitText, "+"), 10, 64)
	if err != nil {
		return nil, fmt.Errorf("parse child report byte limit: %w", err)
	}
	return &childReportBudget{directory: directory, limit: limit}, nil
}

func (b *childReportBudget) note() string {
	return fmt.Sprintf("Report directory limit: %d bytes.", b.limit)
}

// check refuses a handback whose report directory holds more than the
// limit, naming the largest files.
func (b *childReportBudget) check() error {
	type sizedFile struct {
		size uint64
		path string
	}
	pending := []string{b.directory}
	total := uint64(0)
	var largest []sizedFile
	for len(pending) > 0 {
		path := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		info, err := os.Lstat(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("inspect report %s: %w", path, err)
		}
		switch {
		case info.IsDir():
			entries, err := os.ReadDir(path)
			if err != nil {
				return fmt.Errorf("read report directory %s: %w", path, err)
			}
			for _, entry := range entries {
				pending = append(pending, filepath.Join(path, entry.Name()))
			}
		case info.Mode().IsRegular():
			size := uint64(info.Size())
			total = core.SaturatingAddUint64(total, size)
			largest = append(largest, sizedFile{size: size, path: path})
			slices.SortFunc(largest, func(a, b sizedFile) int {
				if order := cmp.Compare(b.size, a.size); order != 0 {
					return order
				}
				return slices.Compare(subagentPathComponents(a.path), subagentPathComponents(b.path))
			})
			largest = largest[:min(len(largest), 10)]
		}
		// Lstat never follows links, including directory links.
	}
	if total <= b.limit {
		return nil
	}
	lines := make([]string, 0, len(largest))
	for _, file := range largest {
		shown := file.path
		if relative, err := filepath.Rel(b.directory, file.path); err == nil && subagentPathStartsWith(file.path, b.directory) {
			shown = relative
		}
		lines = append(lines, fmt.Sprintf("  %d bytes: %s", file.size, shown))
	}
	return fmt.Errorf("Handback refused: report directory %s holds %d bytes; limit is %d bytes. Largest files:\n%s\nDelete build outputs, binaries and downloads; keep only text evidence (logs, tables, findings), then call handback again.",
		b.directory, total, b.limit, strings.Join(lines, "\n"))
}

// SubagentMCPRunMCPStdio is Rust's subagent_mcp::run_mcp_stdio (prefixed:
// memory_mcp's run_mcp_stdio keeps RunMCPStdio). It serves the mj-agents
// tools over standard input and output.
func SubagentMCPRunMCPStdio(socket string, harness *core.HarnessKind, role core.SubagentMcpRole, options ParentTools) error {
	return runWithOptions(os.Stdin, os.Stdout, socket, harness, role, options)
}

// runWithOptions serves MCP over reader/writer against the worker socket.
// Calls are dispatched concurrently, each on its own socket connection, so
// startup cannot block a later status request. harness selects the
// instructions. role picks the tool set: a parent delegates, a child hands
// back.
func runWithOptions(reader io.Reader, writer io.Writer, socket string, harness *core.HarnessKind, role core.SubagentMcpRole, options ParentTools) error {
	role = core.SubagentMcpRole(role.ID())
	launch, hasLaunch, err := readLaunchSettings(socket)
	if err != nil {
		return err
	}
	var reportBudget *childReportBudget
	if hasLaunch && (role == core.SubagentMcpRoleChild || role == core.SubagentMcpRoleOrchestrator) {
		budget, err := childReportBudgetFromLaunch(launch)
		if err != nil {
			return err
		}
		reportBudget = budget
	}
	if hasLaunch {
		if oracle, _ := subagentMCPGet(launch, "oracle"); oracle == true {
			options.Oracle = true
		}
		if enabled, _ := subagentMCPGet(launch, "supervisors_enabled"); enabled == true {
			options.OrchestratorsEnabled = true
		}
	}
	var reviewRole *core.ReviewChildRole
	if reviewer, ok := subagentMCPGet(launch, "reviewer_launch"); ok && reviewer != nil {
		chosen := core.ReviewChildRoleReviewer
		if value, ok := subagentMCPGet(reviewer, "role"); ok {
			data, err := jsonvalue.Marshal(value)
			if err == nil {
				err = json.Unmarshal(data, &chosen)
			}
			if err != nil {
				return fmt.Errorf("read review child MCP output contract: %w", err)
			}
		}
		reviewRole = &chosen
	}
	tools := roleToolDefinitions(role, options)
	if index := slices.IndexFunc(tools, func(tool jsonvalue.Object) bool {
		name, _ := tool.Get("name")
		return name == "handback"
	}); index >= 0 {
		if reportBudget != nil {
			description, _ := tools[index].Get("description")
			text, _ := description.(string)
			tools[index].Set("description", text+" "+reportBudget.note())
		}
		if reviewRole != nil {
			instructions := core.ReviewChildOutputContract(*reviewRole)
			tools[index].Set("description", instructions)
			tools[index] = subagentSetPath(tools[index], instructions, "inputSchema", "properties", "message", "description")
		}
	}
	listed := make([]any, len(tools))
	for index, tool := range tools {
		listed[index] = tool
	}
	budget := func(action core.SubagentToolAction) time.Duration { return replyTimeoutFor(action, harness) }
	return Serve(reader, writer, MCPServer{
		Name:             core.SubagentMCPServer,
		Tools:            listed,
		ProgressInterval: ProgressInterval,
		Call: func(params any, present bool, progress *Progress) (any, bool, error) {
			raw, err := subagentMCPParams(params, present)
			if err != nil {
				return nil, false, err
			}
			return callWithBudgetAndOptions(socket, role, raw, progress, budget, options, reportBudget)
		},
	})
}

// subagentMCPParams is a tools/call request's params as JSON text; nil
// when the request had none.
func subagentMCPParams(params any, present bool) (json.RawMessage, error) {
	if !present {
		return nil, nil
	}
	return jsonvalue.Marshal(params)
}

// callParams is one tools/call request's params.
type callParams struct {
	Name string `json:"name"`
	// Arguments is nil when absent (serde default: Value::Null).
	Arguments json.RawMessage `json:"arguments" serde:"default"`
}

// UnmarshalJSON requires name, as serde does.
func (p *callParams) UnmarshalJSON(data []byte) error {
	type plain callParams
	return serdejson.Decode(data, (*plain)(p), serdejson.Options{})
}

// arguments is the call's arguments as JSON text, null when absent.
func (p *callParams) arguments() json.RawMessage {
	if len(p.Arguments) == 0 {
		return json.RawMessage("null")
	}
	return p.Arguments
}

// spawnArgs rejects obsolete arguments rather than silently discarding
// assignment text.
type spawnArgs struct {
	NoGithubCredentials bool   `json:"no_github_credentials" serde:"default"`
	TaskName            string `json:"task_name"`
	Instructions        string `json:"instructions"`
	// TaskType is required when the subtle type is offered. Without it, the
	// spawn tool has no task type and a call that omits one is
	// straightforward.
	TaskType         *core.WorkerTaskType `json:"task_type"`
	WorkingDirectory string               `json:"working_directory" serde:"default"`
}

func (a *spawnArgs) UnmarshalJSON(data []byte) error {
	type plain spawnArgs
	return serdejson.Decode(data, (*plain)(a), serdejson.Options{Deny: true})
}

// spawnOrchestratorArgs has the wire action's shape: Target, Repos and the
// bare-target fields are nil when not given.
type spawnOrchestratorArgs core.SubagentToolActionSpawnOrchestrator

func (a *spawnOrchestratorArgs) UnmarshalJSON(data []byte) error {
	type plain spawnOrchestratorArgs
	return serdejson.Decode(data, (*plain)(a), serdejson.Options{Deny: true})
}

// listTargetsArgs takes no arguments and refuses any.
type listTargetsArgs struct{}

func (a *listTargetsArgs) UnmarshalJSON(data []byte) error {
	type plain listTargetsArgs
	return serdejson.Decode(data, (*plain)(a), serdejson.Options{Deny: true})
}

type listAgentsArgs struct {
	State          []string `json:"state" serde:"default"`
	Target         *string  `json:"target" serde:"default"`
	IncludeStopped bool     `json:"include_stopped" serde:"default"`
	Limit          *int     `json:"limit" serde:"default"`
	ChildSessionID *string  `json:"child_session_id" serde:"default"`
	SpawnRequestID *string  `json:"spawn_request_id" serde:"default"`
}

func (a *listAgentsArgs) UnmarshalJSON(data []byte) error {
	type plain listAgentsArgs
	return serdejson.Decode(data, (*plain)(a), serdejson.Options{Deny: true})
}

type childArgs struct {
	ChildSessionID string `json:"child_session_id"`
	DryRun         bool   `json:"dry_run" serde:"default"`
}

func (a *childArgs) UnmarshalJSON(data []byte) error {
	type plain childArgs
	return serdejson.Decode(data, (*plain)(a), serdejson.Options{Deny: true})
}

// sendMessageArgs names one recipient in SessionID or several in
// SessionIDs; a call passes exactly one of them.
type sendMessageArgs struct {
	SessionID  *string   `json:"session_id"`
	SessionIDs *[]string `json:"session_ids"`
	Message    string    `json:"message"`
}

func (a *sendMessageArgs) UnmarshalJSON(data []byte) error {
	type plain sendMessageArgs
	return serdejson.Decode(data, (*plain)(a), serdejson.Options{Deny: true})
}

type fetchArgs struct {
	SessionID string `json:"session_id"`
	Path      string `json:"path"`
	Ls        bool   `json:"ls" serde:"default"`
	Encoded   bool   `json:"encoded,omitempty"`
}

func (a *fetchArgs) UnmarshalJSON(data []byte) error {
	type plain fetchArgs
	return serdejson.Decode(data, (*plain)(a), serdejson.Options{Deny: true})
}

type readRemoteArgs struct {
	SessionID  string  `json:"session_id"`
	Path       string  `json:"path"`
	StartLine  *uint64 `json:"start_line,omitempty"`
	EndLine    *uint64 `json:"end_line,omitempty"`
	ByteOffset *uint64 `json:"byte_offset,omitempty"`
	Encoded    bool    `json:"encoded,omitempty"`
}

func (a *readRemoteArgs) UnmarshalJSON(data []byte) error {
	type plain readRemoteArgs
	return serdejson.Decode(data, (*plain)(a), serdejson.Options{Deny: true})
}

type handbackArgs struct {
	Message string `json:"message"`
}

func (a *handbackArgs) UnmarshalJSON(data []byte) error {
	type plain handbackArgs
	return serdejson.Decode(data, (*plain)(a), serdejson.Options{Deny: true})
}

// callWithBudgetAndOptions answers one mj-agents tool call, waiting for the
// worker as long as budget allows for the call's action. params is nil when
// the request had none; reportBudget is nil when no report budget applies.
func callWithBudgetAndOptions(socket string, role core.SubagentMcpRole, params json.RawMessage, progress *Progress, budget func(core.SubagentToolAction) time.Duration, options ParentTools, reportBudget *childReportBudget) (any, bool, error) {
	if params == nil {
		return nil, false, errors.New("missing params")
	}
	var call callParams
	if err := json.Unmarshal(params, &call); err != nil {
		return nil, false, err
	}
	role = core.SubagentMcpRole(role.ID())
	if !slices.Contains(role.ToolNames(options.Oracle, options.OrchestratorsEnabled), call.Name) {
		return nil, false, fmt.Errorf("unknown sub-agent tool %s for %s", strconv.Quote(call.Name), role.ID())
	}
	arguments := call.arguments()
	var action core.SubagentToolAction
	switch call.Name {
	case "propose_decision":
		var proposal core.DecisionProposalInput
		if err := json.Unmarshal(arguments, &proposal); err != nil {
			return nil, false, err
		}
		action = core.SubagentToolActionProposeDecision{Proposal: proposal}
	case "append_decision_context":
		var args struct {
			DecisionID string `json:"decision_id"`
		}
		var appendInput core.DecisionAppendInput
		if err := json.Unmarshal(arguments, &args); err != nil {
			return nil, false, err
		}
		if err := json.Unmarshal(arguments, &appendInput); err != nil {
			return nil, false, err
		}
		action = core.SubagentToolActionAppendDecisionContext{DecisionID: args.DecisionID, Append: appendInput}
	case "withdraw_decision":
		var args struct {
			DecisionID string `json:"decision_id"`
		}
		if err := json.Unmarshal(arguments, &args); err != nil {
			return nil, false, err
		}
		action = core.SubagentToolActionWithdrawDecision{DecisionID: args.DecisionID}
	case "fetch":
		var args fetchArgs
		if err := json.Unmarshal(arguments, &args); err != nil {
			return nil, false, err
		}
		action = core.SubagentToolActionFetch{SessionID: args.SessionID, Path: args.Path, Ls: args.Ls, Encoded: args.Encoded}
	case "read_remote":
		var args readRemoteArgs
		if err := json.Unmarshal(arguments, &args); err != nil {
			return nil, false, err
		}
		action = core.SubagentToolActionReadRemote{SessionID: args.SessionID, Path: args.Path, StartLine: args.StartLine, EndLine: args.EndLine, ByteOffset: args.ByteOffset, Encoded: args.Encoded}
	case "spawn_worker":
		for _, key := range []string{"files", "context"} {
			if subagentMCPHasMember(arguments, key) {
				return nil, false, errors.New("spawn no longer accepts files or context; put context and file, symbol, line-range or earlier-report pointers in instructions")
			}
		}
		var args spawnArgs
		if err := json.Unmarshal(arguments, &args); err != nil {
			return nil, false, err
		}
		instructions := strings.TrimSpace(args.Instructions)
		if instructions == "" {
			return nil, false, errors.New("spawn instructions cannot be empty")
		}
		// An absolute path stands alone, so it still works after the
		// parent's own directory was deleted or renamed.
		targetOS := core.SshHostOsPosix
		if runtime.GOOS == "windows" {
			targetOS = core.SshHostOsWindows
		}
		parent := ""
		if !filepath.IsAbs(args.WorkingDirectory) {
			directory, err := os.Getwd()
			if err != nil {
				return nil, false, fmt.Errorf("the parent's working directory is gone; pass an absolute working_directory: %w", err)
			}
			parent = directory
		}
		resolved := core.ResolveChildDirectoryForSSH(targetOS, parent, args.WorkingDirectory)
		if info, err := os.Stat(resolved); err != nil || !info.IsDir() {
			return nil, false, fmt.Errorf("spawn working directory %s does not exist or is not a directory; pass an existing directory (relative paths resolve against the parent's working directory)", resolved)
		}
		// A subtle request without a subtle choice still reaches the
		// daemon: the configuration may have gained one since launch.
		var taskType core.WorkerTaskType
		switch {
		case args.TaskType != nil:
			taskType = *args.TaskType
		case !options.SubtleSubagents:
			taskType = core.WorkerTaskTypeStraightforward
		default:
			return nil, false, errors.New("missing field `task_type`")
		}
		spawnWorktree := core.CaptureSpawnBlocking(resolved)
		action = core.SubagentToolActionSpawn{
			SpawnWorktree:       &spawnWorktree,
			NoGithubCredentials: args.NoGithubCredentials,
			TaskName:            args.TaskName,
			Instructions:        instructions,
			TaskType:            taskType.SubagentTaskType(),
			WorkingDirectory:    args.WorkingDirectory,
			// Legacy accepted requests keep context and files on the wire;
			// new calls omit them.
		}
	case "spawn_orchestrator":
		var args spawnOrchestratorArgs
		if err := json.Unmarshal(arguments, &args); err != nil {
			return nil, false, err
		}
		instructions := strings.TrimSpace(args.Instructions)
		if instructions == "" {
			return nil, false, errors.New("spawn_orchestrator instructions cannot be empty")
		}
		args.Instructions = instructions
		action = core.SubagentToolActionSpawnOrchestrator(args)
	case "ask_oracle":
		var args askOracleArgs
		if err := json.Unmarshal(arguments, &args); err != nil {
			return nil, false, err
		}
		action = core.SubagentToolActionAskOracle{Message: args.Message}
	case "list_agents":
		var args listAgentsArgs
		if trimmed := bytes.TrimSpace(arguments); len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
			if err := json.Unmarshal(arguments, &args); err != nil {
				return nil, false, err
			}
		}
		action = core.SubagentToolActionListAgents{
			State:          args.State,
			Target:         args.Target,
			IncludeStopped: args.IncludeStopped,
			Limit:          args.Limit,
			ChildSessionID: args.ChildSessionID,
			SpawnRequestID: args.SpawnRequestID,
		}
	case "list_targets":
		if !bytes.Equal(bytes.TrimSpace(arguments), []byte("null")) {
			var args listTargetsArgs
			if err := json.Unmarshal(arguments, &args); err != nil {
				return nil, false, err
			}
		}
		action = core.SubagentToolActionListTargets{}
	case "send_message":
		if subagentMCPHasMember(arguments, "child_session_id") {
			return nil, false, errors.New("unknown parameter `child_session_id`; use `session_id`")
		}
		var args sendMessageArgs
		if err := json.Unmarshal(arguments, &args); err != nil {
			return nil, false, err
		}
		switch {
		case args.SessionID != nil && args.SessionIDs != nil:
			return nil, false, errors.New("pass either `session_id` or `session_ids`, not both")
		case args.SessionIDs != nil:
			return sendMessageToEach(socket, *args.SessionIDs, args.Message, progress, budget)
		case args.SessionID == nil:
			return nil, false, errors.New("missing field `session_id` (or `session_ids` for several recipients)")
		}
		action = core.SubagentToolActionSendMessage{ChildSessionID: *args.SessionID, Message: args.Message}
	case "close":
		var args childArgs
		if err := json.Unmarshal(arguments, &args); err != nil {
			return nil, false, err
		}
		action = core.SubagentToolActionCloseAgent{ChildSessionID: args.ChildSessionID, DryRun: args.DryRun}
	case "handback":
		if reportBudget != nil {
			if err := reportBudget.check(); err != nil {
				return subagentObject("error", err.Error()), true, nil
			}
		}
		var args handbackArgs
		if err := json.Unmarshal(arguments, &args); err != nil {
			return nil, false, err
		}
		action = core.SubagentToolActionHandback{Message: args.Message}
	default:
		return nil, false, fmt.Errorf("unknown sub-agent tool %s", strconv.Quote(call.Name))
	}
	return subagentMCPExecute(socket, action, progress, budget)
}

// subagentMCPExecute is Rust's subagent_mcp::execute (prefixed:
// move_workspace's execute keeps Execute). It sends one action to the
// worker's request queue and turns its answer into what the model reads.
// Both MCP servers use it, so every tool shares one path to the daemon.
func subagentMCPExecute(socket string, action core.SubagentToolAction, progress *Progress, budget func(core.SubagentToolAction) time.Duration) (any, bool, error) {
	value, isError, _, err := subagentMCPExecuteNoting(socket, action, progress, budget)
	return value, isError, err
}

// subagentMCPExecuteNoting is subagentMCPExecute that also reports refused:
// the worker's reply said it did not accept the request (`accepted: false`
// on the reply, which the model-facing answer leaves out), so nothing ran.
// Only failures before sending return a Go error. Single and batch callers
// receive the same structured answer when the outcome is unknown.
func subagentMCPExecuteNoting(socket string, action core.SubagentToolAction, progress *Progress, budget func(core.SubagentToolAction) time.Duration) (value any, isError, refused bool, err error) {
	// Each call is its own request. The id keeps the worker's queue and the
	// daemon from running one request twice; it is never the model's to
	// set.
	requestID, err := core.NewSessionID()
	if err != nil {
		return nil, false, false, err
	}
	timeout := budget(action)
	request := core.SubagentToolRequest{
		RequestID:   requestID,
		CreatedAtMs: core.EpochMillis(),
		Action:      action,
	}
	reply, answered, err := send(socket, &request, timeout, progress)
	if err != nil {
		var unsent requestNotSentError
		if errors.As(err, &unsent) {
			return nil, false, false, err
		}
		value, isError := lostReply(requestID, action, err)
		return value, isError, false, nil
	}
	if !answered {
		value, isError := unansweredReply(requestID, request.Action, timeout)
		return value, isError, false, nil
	}
	accepted, _ := subagentMCPGet(reply, "accepted")
	refused = accepted == false
	if result, ok := subagentMCPGet(reply, "result"); ok && result != nil {
		if flag, ok := subagentMCPGet(result, "is_error"); ok {
			isError, _ = flag.(bool)
		}
		return modelFacing(requestID, result), isError, refused, nil
	}
	daemon := daemonContactFromReply(reply)
	if closing, ok := request.Action.(core.SubagentToolActionCloseAgent); ok {
		if closing.DryRun {
			return dryRunUnansweredReply(requestID, closing.ChildSessionID,
				"Mjolnir took this dry-run close preview but has not answered it, so no preview is available."), true, refused, nil
		}
		return stillClosingReply(requestID, closing.ChildSessionID,
			"Mjolnir took this close but has not confirmed it, so this child is not known to be gone."), false, refused, nil
	}
	value, isError = pendingReply(requestID, request.Action, daemon)
	return value, isError, refused, nil
}

// sendMessageToEach sends one message to several sessions. Each recipient
// gets its own send_message request, exactly as if the model had made one
// call per recipient: the daemon resolves, refuses, orders and delivers each
// one on its own, so a refused or slow recipient (a parked child that must
// restart first) holds back none of the others. The requests run at once.
//
// The answer lists every recipient's result in the order given, each the
// single-recipient answer with `recipient` set to the ID as the caller wrote
// it. Once the recipients pass validation the call is never a tool error,
// even when every recipient failed: whether a failed send went out can be
// unknown (an accepted request whose daemon stopped, a reply lost after
// delivery), and a call-level error would invite a retry of the whole batch
// that delivers twice. Each entry says what happened to its recipient.
func sendMessageToEach(socket string, recipients []string, message string, progress *Progress, budget func(core.SubagentToolAction) time.Duration) (any, bool, error) {
	if err := checkRecipients(recipients); err != nil {
		return nil, false, err
	}
	type outcome struct {
		value   any
		isError bool
		refused bool
		err     error
	}
	outcomes := make([]outcome, len(recipients))
	// Progress goes out from this goroutine alone, so the client sees one
	// rising count for the call rather than one per recipient.
	quiet := *progress
	quiet.hasToken = false
	// The worker runs at most SubagentControlRequestSlots control requests
	// at once and refuses the rest, so a larger batch waits here for its own
	// earlier sends.
	slots := make(chan struct{}, core.SubagentControlRequestSlots)
	var sends sync.WaitGroup
	for i, recipient := range recipients {
		sends.Go(func() {
			select {
			case slots <- struct{}{}:
			case <-quiet.ctx.Done():
				outcomes[i].err = requestNotSentError{quiet.ctx.Err()}
				return
			}
			defer func() { <-slots }()
			action := core.SubagentToolActionSendMessage{ChildSessionID: recipient, Message: message}
			value, isError, refused, err := subagentMCPExecuteNoting(socket, action, &quiet, budget)
			outcomes[i] = outcome{value, isError, refused, err}
		})
	}
	finished := make(chan struct{})
	go func() {
		sends.Wait()
		close(finished)
	}()
	started := time.Now()
	for waiting := true; waiting; {
		wait := time.NewTimer(progress.Interval())
		select {
		case <-finished:
			wait.Stop()
			waiting = false
		case <-wait.C:
			progress.Notify(uint64(time.Since(started)/time.Second), nil, "Mjolnir is processing this request")
		}
	}
	results := make([]any, 0, len(recipients))
	for i, outcome := range outcomes {
		entry := jsonvalue.Object{{Key: "recipient", Value: recipients[i]}}
		if outcome.err != nil {
			entry = append(entry,
				jsonvalue.Member{Key: "accepted", Value: false},
				jsonvalue.Member{Key: "error", Value: "Mjolnir was not reached, so this message was not sent; it is safe to resend: " + outcome.err.Error()})
		} else if answer, isObject := outcome.value.(jsonvalue.Object); isObject {
			entry = append(entry, answer...)
		} else {
			entry = append(entry, jsonvalue.Member{Key: "result", Value: outcome.value})
		}
		// Every entry the worker refused says so the same way, so a caller
		// resends exactly the entries with accepted false.
		if _, has := entry.Get("accepted"); outcome.refused && !has {
			entry.Set("accepted", false)
		}
		// A refusal in plain text (a full worker queue) carries no `error`
		// member of its own; every failed entry must have one.
		if _, has := entry.Get("error"); outcome.isError && !has {
			text, _ := entry.Get("message")
			if _, isText := text.(string); !isText {
				text = "Mjolnir did not take this message."
			}
			entry.Set("error", text)
		}
		results = append(results, entry)
	}
	return subagentObject("results", results), false, nil
}

// checkRecipients refuses an empty recipient list and overlapping entries.
// Two entries can name the same session only when one is a prefix of the
// other (IDs and prefixes match without regard to case); the daemon orders
// messages by the target as written, so delivering both could reach one
// session twice. Refusing overlap needs no resolution, and the only other
// overlapping case is an ambiguous shorter prefix, which fails anyway.
func checkRecipients(recipients []string) error {
	if len(recipients) == 0 {
		return errors.New("`session_ids` cannot be empty")
	}
	type key struct {
		folded string
		index  int
	}
	keys := make([]key, len(recipients))
	for i, recipient := range recipients {
		if recipient == "" {
			return errors.New("`session_ids` cannot contain an empty ID")
		}
		keys[i] = key{strings.ToLower(recipient), i}
	}
	// In sorted order an entry that is a prefix of a later one is also a
	// prefix of every entry between them, so checking neighbours finds
	// every overlap.
	slices.SortFunc(keys, func(a, b key) int {
		return cmp.Or(strings.Compare(a.folded, b.folded), cmp.Compare(a.index, b.index))
	})
	for i := 1; i < len(keys); i++ {
		if strings.HasPrefix(keys[i].folded, keys[i-1].folded) {
			first, second := min(keys[i-1].index, keys[i].index), max(keys[i-1].index, keys[i].index)
			return fmt.Errorf("`session_ids` entries %s and %s overlap: one is a prefix of the other, so they name the same session or the shorter one is ambiguous. Nothing was sent; drop one or lengthen the shorter prefix", strconv.Quote(recipients[first]), strconv.Quote(recipients[second]))
		}
	}
	return nil
}

// send sends the request and waits for the worker's answer, reporting
// progress while it is outstanding. answered is false when the worker did
// not answer within timeout.
//
// The exchange runs on its own goroutine so this one can keep reporting: a
// harness can abandon a silent request before a long operation finishes.
func send(socket string, request *core.SubagentToolRequest, timeout time.Duration, progress *Progress) (reply any, answered bool, err error) {
	started := time.Now()
	finished := make(chan subagentExchange, 1)
	go func() {
		var result subagentExchange
		defer func() {
			if p := async.CapturePanic(recover()); p != nil {
				result = subagentExchange{err: errors.New("the sub-agent socket thread panicked")}
				slog.Error("the sub-agent socket exchange panicked", "panic", p.Error(), "stack", p.Stack)
			}
			finished <- result
		}()
		result = exchangeUntilAdmitted(progress.ctx, progress.retryCtx, socket, *request, time.UnixMilli(request.CreatedAtMs).Add(timeout))
	}()
	for {
		wait := time.NewTimer(progress.Interval())
		select {
		case result := <-finished:
			wait.Stop()
			return result.reply, result.answered, result.err
		case <-wait.C:
			progress.Notify(uint64(time.Since(started)/time.Second), nil, "Mjolnir is processing this request")
		}
	}
}

// subagentExchange is what one exchange with the worker gave: its answer,
// whether it answered in time, or why the exchange failed.
type subagentExchange struct {
	reply    any
	answered bool
	err      error
}

// Wait on the caller side: waiting inside the worker would occupy a
// socket task needed by spawns. Only an explicit refusal is safe to resend.
func exchangeUntilAdmitted(ctx, retryCtx context.Context, socket string, request core.SubagentToolRequest, deadline time.Time) subagentExchange {
	// Start with a short pause for bursts, then avoid hot polling during
	// long calls while keeping slot handoff latency below a quarter second.
	const maxPause = 250 * time.Millisecond
	if err := ctx.Err(); err != nil {
		return subagentExchange{err: requestNotSentError{err}}
	}
	var lastRefusal subagentExchange
	for pause := 10 * time.Millisecond; ; pause = min(2*pause, maxPause) {
		result := subagentExchangeRequest(ctx, socket, &request, deadline)
		var unsent requestNotSentError
		if lastRefusal.answered && errors.As(result.err, &unsent) {
			return lastRefusal
		}
		accepted, _ := subagentMCPGet(result.reply, "accepted")
		full, _ := subagentMCPGet(result.reply, "control_lane_full")
		if accepted != false || full != true {
			return result
		}
		lastRefusal = result
		// From this refusal onward, both backoff and socket I/O depend
		// on the MCP input still being open.
		ctx = retryCtx
		// Preserve the known refusal if there is no time left to try again.
		if time.Until(deadline) <= WorkerReplyMargin+pause {
			return result
		}
		select {
		case <-ctx.Done():
			return result
		case <-time.After(pause):
		}
		if ctx.Err() != nil || time.Until(deadline) <= WorkerReplyMargin {
			return result
		}
		// An old worker rejects unknown request fields. Only a worker
		// advertising the marker can receive the explicit retry deadline.
		ms := deadline.UnixMilli()
		request.ReplyDeadlineMs = &ms
	}
}

// subagentExchangeRequest is one request to the worker.
func subagentExchangeRequest(ctx context.Context, socket string, request *core.SubagentToolRequest, deadline time.Time) (result subagentExchange) {
	raw, err := socketRequestUntil[json.RawMessage](ctx, socket, request, "sub-agent", deadline, core.ConnectLocalStreamDeadline)
	if err != nil {
		result.err = err
		return result
	}
	if raw == nil {
		return result
	}
	reply, err := jsonvalue.Parse(*raw)
	if err != nil {
		result.err = err
		return result
	}
	result.reply, result.answered = reply, true
	return result
}

// spawnTwoTaskTypes is how spawn opens when the parent chooses between two
// task types.
const spawnTwoTaskTypes = "Start a child in your target and filesystem using the task type's configured model and effort. Use `task_type` `straightforward` for bounded work with one clear path: mapping code, running exact build, test, or gate commands, and small mechanical edits. Use `subtle` for multi-file implementation (even from a settled design), multi-stage operational runs or troubleshooting, ambiguous diagnosis, design choices, and work with a high risk of subtle bugs. A subtle task gets a smarter, more expensive agent. Judge by scope and branching, not brief length or command runtime. Escalate stalled or incomplete `straightforward` work to `subtle` after one correction."

// spawnOneTaskType is how spawn opens when only the straightforward type is
// configured: the parent delegates straightforward work and keeps work
// needing judgment.
const spawnOneTaskType = "Start a child in your target and filesystem using the configured model and effort. Delegate straightforward work: bounded tasks with a single clear path, including locating and mapping code, running exact build, test, or gate commands, and small mechanical edits. Keep multi-file implementation, troubleshooting, ambiguous diagnosis, design choices, and changes with a high risk of hard-to-detect bugs yourself. Judge by scope and branching, not brief length or command runtime."

// spawnTool is the parent's spawn tool. With only the straightforward type
// configured there is no choice to make, so it has no task_type.
func spawnTool(subtleSubagents bool) jsonvalue.Object {
	lead := spawnOneTaskType
	if subtleSubagents {
		lead = spawnTwoTaskTypes
	}
	properties := subagentObject(
		"no_github_credentials", subagentObject("type", "boolean", "description", "Withhold GitHub credentials from this child and its descendants. A parent's credential opt-out is always inherited."),
		"task_name", subagentObject("type", "string"),
		"instructions", subagentObject("type", "string", "description", "The assignment, context, constraints and required evidence. Point to relevant files, symbols, line ranges and earlier reports; the child reads them in the shared filesystem."),
		"working_directory", subagentObject("type", "string", "description", "Launch directory on the parent's target. Absolute paths are used as-is; relative paths resolve against the parent's working directory. The directory must exist. Defaults to the parent's working directory."),
	)
	required := []any{"task_name", "instructions"}
	if subtleSubagents {
		// serde_json's `properties["task_type"] = ...` with preserve_order
		// appends the new member.
		properties.Set("task_type", subagentObject(
			"type", "string",
			"enum", []any{"straightforward", "subtle"},
			"description", "Task complexity tier: straightforward (bounded single path) or subtle (multi-file, ambiguous, or high-risk).",
		))
		required = append(required, "task_type")
	}
	return tool(
		"spawn_worker",
		lead+" Returns child_session_id and report_dir immediately; registration does not mean startup succeeded. Reports and startup errors arrive as messages from Mjolnir. Reports are short and point to files in report_dir. Supply the assignment and file, symbol, line-range or earlier-report pointers in instructions. Use send_message for follow-up work when an idle child's context helps. Only children holding processes count against the live children limit; finished children are parked.",
		subagentObject(
			"type", "object",
			"properties", properties,
			"required", required,
			"additionalProperties", false,
		),
	)
}

// roleToolDefinitions lists the tools role offers with options, in the
// order core's ToolNames gives them.
func roleToolDefinitions(role core.SubagentMcpRole, options ParentTools) []jsonvalue.Object {
	names := role.ToolNames(options.Oracle, options.OrchestratorsEnabled)
	tools := make([]jsonvalue.Object, 0, len(names))
	for _, name := range names {
		var definition jsonvalue.Object
		switch name {
		case "propose_decision":
			definition = proposeDecisionTool()
		case "append_decision_context":
			definition = appendDecisionContextTool()
		case "withdraw_decision":
			definition = withdrawDecisionTool()
		case "spawn_worker":
			definition = spawnTool(options.SubtleSubagents)
		case "spawn_orchestrator":
			definition = tool(
				name,
				"Start an orchestrator in its own environment. Use list_targets to choose an enabled target. Omit target to use your target. On a container target, omit repos to inherit your project's bundle, image and tooling or supply repository URLs. On a bare target, use project_directory or inherit your source directory on the same target. Use list_agents for startup status and the report directory, then fetch remote files before closing. Close checkpoints tracked commits, discards untracked files, and tears down the container and report directory.",
				subagentObject(
					"type", "object",
					"properties", subagentObject(
						"task_name", subagentObject("type", "string"),
						"instructions", subagentObject("type", "string"),
						"target", subagentObject("type", "string"),
						"repos", subagentObject("type", "array", "items", subagentObject("type", "string")),
						"no_github_credentials", subagentObject("type", "boolean"),
						"project_directory", subagentObject("type", "string", "description", "Absolute path to an existing Git checkout on your own bare target. Omit to inherit your source directory. Cannot be combined with repos."),
						"at", subagentObject("type", "string", "description", "Bare targets only. Full commit ID to check out. HEAD is detached unless you give a branch name."),
						"branch", subagentObject("type", "string", "description", "Bare targets only. Without at, an existing branch to check out. With at, the name of the new private branch created at that commit."),
					),
					"required", []any{"task_name", "instructions"},
					"additionalProperties", false,
				),
			)
		case "list_agents":
			definition = readOnly(tool(
				"list_agents",
				"List this parent's Mjolnir child sessions and status, including resolved effort, pending_messages, and message_deliveries by mailbox or turn. A failed delivery does not change the child's state. General listings omit delivered and acknowledged messages and count them in omitted_delivered_count. A child_session_id or spawn_request_id lookup keeps the three most recent successful deliveries. By default, closed (stopped) children are omitted and counted in `omitted`; pass include_stopped true to list them, or a `state` filter (for example state [\"stopped\"]), a child_session_id, or a spawn_request_id to select a specific closed child. `target` filters by the entry's target id, and `limit` keeps only the most recently started matching children. `child_session_id` and `spawn_request_id` each look up one child on their own, including a stopped one the default listing omits; neither can be combined with `state`, `target`, `limit`, `include_stopped` or each other. Wait for an error child with auto_resume_pending: true instead of closing it because it is queued for automatic resume on a replacement EC2 Spot host. A child whose last turn failed with promptable true can be resumed with send_message. A finished child has parked true when its worker was stopped (stopping its harness and the background commands it tracks; Mjolnir does not park a child while the worker sees any other process the child started). facts.finish lists worker-observed running processes and working tree at turn end (Mjolnir's observation, not the child's claim).",
				subagentObject(
					"type", "object",
					"properties", subagentObject(
						"state", subagentObject("type", "array", "items", subagentObject("type", "string", "enum", stringsAsAny(core.SubagentListAgentStates))),
						"target", subagentObject("type", "string"),
						"include_stopped", subagentObject("type", "boolean"),
						"limit", subagentObject("type", "integer", "minimum", 1),
						"child_session_id", subagentObject("type", "string", "description", "Full child session ID, or a unique case-insensitive hexadecimal prefix of at least 8 characters among your children. An unknown, too-short or ambiguous ID is refused like close. Looks up one child on its own; do not combine it with other list_agents parameters."),
						"spawn_request_id", subagentObject("type", "string", "description", "Exact spawn request_id, as shown in pending_spawns[].request_id and agents[].spawn_request_id. Looks up one child (or its pending spawn) on its own; do not combine it with other list_agents parameters."),
					),
					"additionalProperties", false,
				),
			))
		case "list_targets":
			definition = readOnly(tool(
				name,
				"List enabled execution targets, their default container sizes (with default_container_size_source naming the tier they came from: bundle, target, remembered or baseline), and recent and hourly host capacity observations.",
				subagentObject("type", "object", "properties", subagentObject(), "additionalProperties", false),
			))
		case "close":
			definition = tool(
				name,
				"Stop a child by its full ID or unique hexadecimal prefix of at least 8 characters, retaining its conversation. Closing a standalone orchestrator checkpoints tracked commits, discards untracked files, and tears down the container and report directory. A borrowed worker's report directory is kept. Closed children cannot receive messages. If cleanup is pending, use list_agents with child_session_id to confirm the child is stopped before replacing it. Set dry_run to true to report what a close would do without changing anything: the close route and, when the close takes a new checkpoint, the suspend preflight (untracked files, checkpoint size estimate and blockers).",
				subagentObject(
					"type", "object",
					"properties", subagentObject(
						"child_session_id", subagentObject("type", "string"),
						"dry_run", subagentObject("type", "boolean", "description", "Report what closing this child would do and change nothing."),
					),
					"required", []any{"child_session_id"},
					"additionalProperties", false,
				),
			)
		case "fetch":
			definition = fetchTool()
		case "read_remote":
			definition = readRemoteTool()
		case "send_message":
			definition = sendMessageTool()
		case "handback":
			definition = handbackTool()
		case "ask_oracle":
			definition = askOracleTool()
		default:
			panic("unknown capability " + name)
		}
		tools = append(tools, definition)
	}
	return tools
}

// readLaunchSettings reads the launch file beside socket as plain JSON, so
// fields from older or newer launch files are optional. present is false
// when there is no launch file.
// The accepted worker has completed cutover; see
// worker.TestAcceptedWorkerNeverObservesCutover.
func readLaunchSettings(socket string) (launch any, present bool, err error) {
	path, err := core.CurrentLocalWorkerSettingsPath(filepath.Dir(socket))
	if err != nil {
		return nil, false, fmt.Errorf("select launch settings: %w", err)
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("read %s: %w", path, err)
	}
	launch, err = jsonvalue.Parse(data)
	if err != nil {
		return nil, false, fmt.Errorf("parse %s: %w", path, err)
	}
	return launch, true, nil
}

func askOracleTool() jsonvalue.Object {
	return tool(
		"ask_oracle",
		"Consult a strong read-only advisor about a decision before you commit to it. Consult when a choice is hard to reverse or affects more than your change, and you cannot state what it must satisfy, why your choice satisfies each requirement (beyond \"tests pass\"), and what would fail if you were wrong. Also consult before giving up, escalating to a human, or before a third attempt at something that failed twice; during a before-push review chain, the review instructions and review verdict messages govern when to consult it instead. Check facts yourself first; never use it for routine work. When consulting on open design choices, repeated review findings, or check-in pauses, consult blind first—send only the user's literal goal and hard constraints, repo/base/HEAD and diff size when relevant, exact file:line pointers, and factual findings or attempts without pitching a preferred fix or candidate menu (when auditing a specific plan or diff, state that explicitly). If you still favor a different path after reading the answer, follow up with your proposal and evidence. The oracle remembers your earlier questions and its answers, so a follow-up can build on them.",
		subagentObject(
			"type", "object",
			"properties", subagentObject("message", subagentObject("type", "string", "description", "Neutral problem statement and factual evidence (user goal, explicit constraints, exact file:symbol:line pointers, and what was tried or found). For open design choices and review check-ins, omit preferred fixes and candidate menus on the first turn; include a specific plan or options only when asking the oracle to review that artifact or on a follow-up. The oracle reads the shared workspace but not your conversation.")),
			"required", []any{"message"},
			"additionalProperties", false,
		),
	)
}

type askOracleArgs struct {
	Message string `json:"message"`
}

func (a *askOracleArgs) UnmarshalJSON(data []byte) error {
	type plain askOracleArgs
	return serdejson.Decode(data, (*plain)(a), serdejson.Options{Deny: true})
}

// reviewToolDefinitions are the tools of the separate mj-review server.
func reviewToolDefinitions() []jsonvalue.Object {
	return []jsonvalue.Object{
		tool(
			"request_review",
			"Request review of committed work before pushing. Reviews HEAD of each worktree in `paths` together, in one review (default: the repository that contains your working directory). The verdict arrives later as a Mjolnir message.",
			subagentObject(
				"type", "object",
				"properties", subagentObject(
					"paths", subagentObject(
						"type", "array",
						"minItems", 1,
						"items", subagentObject("type", "string"),
						"description", "Worktrees of workspace repositories to review together.",
					),
					"base", subagentObject(
						"type", "string",
						"enum", []any{"auto", "default"},
						"description", "Comparison base for this review. Omit or pass \"auto\" to use a published remote prerequisite branch when stacked on a non-default branch; pass \"default\" to review the full diff against the repository's default branch (required before pushing a stacked branch directly to the default branch).",
					),
				),
				"additionalProperties", false,
			),
		),
		tool(
			"override_review",
			"Record before-push review findings you will not fix. Pass one entry per finding: the finding in your words and why you will not fix it. Call it once for all declined findings as soon as the final verdict arrives, before committing any changed tree. It applies only to the reviewed trees. Later reviews are told not to report these findings again. It allows pushing the reviewed commits, but does not move the review baseline. When more than one verdict is outstanding, pass `path`, a worktree that verdict covers.",
			subagentObject(
				"type", "object",
				"properties", subagentObject(
					"overrides", subagentObject(
						"type", "array",
						"minItems", 1,
						"items", subagentObject(
							"type", "object",
							"properties", subagentObject(
								"finding", subagentObject("type", "string", "description", "The finding, in enough words that a later reviewer recognizes it."),
								"reason", subagentObject("type", "string", "description", "Why this finding does not need fixing."),
							),
							"required", []any{"finding", "reason"},
							"additionalProperties", false,
						),
					),
					"path", subagentObject("type", "string", "description", "A worktree the outstanding verdict covers. Needed only when more than one verdict is outstanding."),
				),
				"required", []any{"overrides"},
				"additionalProperties", false,
			),
		),
		tool(
			"set_baseline",
			"Mark commits through `commit` as reviewed to advance the review base and reset the round counter earlier on an unmerged branch; previously declined findings stay active until a clean review or until the reviewed commits land on the remote default branch. Accepted only for a commit whose tree a review has passed, clean or by override_review. A clean review already does this. Refused while a review check-in has paused the worktree. Pass `path` for another worktree.",
			subagentObject(
				"type", "object",
				"properties", subagentObject(
					"commit", subagentObject("type", "string", "description", "The reviewed commit; commits through it are marked reviewed."),
					"path", subagentObject("type", "string", "description", "A worktree of a workspace repository (default: the session working directory)."),
				),
				"required", []any{"commit"},
				"additionalProperties", false,
			),
		),
	}
}

type requestReviewArgs struct {
	Paths *[]string   `json:"paths"`
	Base  *reviewBase `json:"base"`
}

// reviewBase is Rust's `ReviewBase` enum, snake_case.
type reviewBase string

const (
	reviewBaseAuto    reviewBase = "auto"
	reviewBaseDefault reviewBase = "default"
)

func (b *reviewBase) UnmarshalJSON(data []byte) error {
	var name string
	if err := json.Unmarshal(data, &name); err != nil {
		return fmt.Errorf("invalid type: %s, expected a string", strings.TrimSpace(string(data)))
	}
	switch reviewBase(name) {
	case reviewBaseAuto, reviewBaseDefault:
		*b = reviewBase(name)
		return nil
	}
	return fmt.Errorf("unknown variant `%s`, expected `auto` or `default`", name)
}

func (a *requestReviewArgs) UnmarshalJSON(data []byte) error {
	type plain requestReviewArgs
	return serdejson.Decode(data, (*plain)(a), serdejson.Options{Deny: true})
}

type overrideReviewArgs struct {
	Overrides []overrideEntry `json:"overrides"`
	Path      *string         `json:"path"`
}

func (a *overrideReviewArgs) UnmarshalJSON(data []byte) error {
	type plain overrideReviewArgs
	return serdejson.Decode(data, (*plain)(a), serdejson.Options{Deny: true})
}

type overrideEntry struct {
	Finding string `json:"finding"`
	Reason  string `json:"reason"`
}

func (e *overrideEntry) UnmarshalJSON(data []byte) error {
	type plain overrideEntry
	return serdejson.Decode(data, (*plain)(e), serdejson.Options{Deny: true})
}

type setReviewBaselineArgs struct {
	Commit string  `json:"commit"`
	Path   *string `json:"path"`
}

func (a *setReviewBaselineArgs) UnmarshalJSON(data []byte) error {
	type plain setReviewBaselineArgs
	return serdejson.Decode(data, (*plain)(a), serdejson.Options{Deny: true})
}

// reviewAction builds the action for one review tool call, refusing empty
// values.
func reviewAction(name string, arguments json.RawMessage) (core.SubagentToolAction, error) {
	if len(arguments) == 0 {
		arguments = json.RawMessage("null")
	}
	switch name {
	case "request_review":
		if subagentMCPHasMember(arguments, "path") {
			return nil, errors.New("request_review now takes `paths`, a list of worktrees to review together")
		}
		var args requestReviewArgs
		if err := json.Unmarshal(arguments, &args); err != nil {
			return nil, err
		}
		defaultBase := args.Base != nil && *args.Base == reviewBaseDefault
		if args.Paths != nil && len(*args.Paths) == 0 {
			return nil, errors.New("request_review paths cannot be empty; omit it for the repository of your working directory")
		}
		var paths []string
		if args.Paths != nil {
			paths = *args.Paths
		}
		if slices.ContainsFunc(paths, func(path string) bool { return strings.TrimSpace(path) == "" }) {
			return nil, errors.New("request_review paths cannot contain an empty path")
		}
		return core.SubagentToolActionRequestReview{Paths: paths, DefaultBase: defaultBase}, nil
	case "override_review":
		if subagentMCPHasMember(arguments, "reason") && !subagentMCPHasMember(arguments, "overrides") {
			return nil, errors.New("override_review now takes `overrides`, a list of {finding, reason} entries, one per finding you will not fix")
		}
		var args overrideReviewArgs
		if err := json.Unmarshal(arguments, &args); err != nil {
			return nil, err
		}
		if len(args.Overrides) == 0 {
			return nil, errors.New("override_review needs at least one entry in `overrides`")
		}
		overrides := make([]core.ReviewOverride, 0, len(args.Overrides))
		for index, entry := range args.Overrides {
			number := index + 1
			finding := strings.TrimSpace(entry.Finding)
			if finding == "" {
				return nil, fmt.Errorf("override_review overrides[%d].finding cannot be empty", number)
			}
			reason := strings.TrimSpace(entry.Reason)
			if reason == "" {
				return nil, fmt.Errorf("override_review overrides[%d].reason cannot be empty", number)
			}
			overrides = append(overrides, core.ReviewOverride{Finding: finding, Reason: reason})
		}
		if args.Path != nil && strings.TrimSpace(*args.Path) == "" {
			return nil, errors.New("override_review path cannot be empty; omit it when one verdict is outstanding")
		}
		return core.SubagentToolActionOverrideReview{Overrides: overrides, Path: args.Path}, nil
	case "set_baseline":
		var args setReviewBaselineArgs
		if err := json.Unmarshal(arguments, &args); err != nil {
			return nil, err
		}
		commit := strings.TrimSpace(args.Commit)
		if commit == "" {
			return nil, errors.New("set_baseline commit cannot be empty")
		}
		if args.Path != nil && strings.TrimSpace(*args.Path) == "" {
			return nil, errors.New("set_baseline path cannot be empty; omit it for the session working directory")
		}
		return core.SubagentToolActionSetReviewBaseline{Commit: commit, Path: args.Path}, nil
	}
	return nil, fmt.Errorf("unknown review tool %s", strconv.Quote(name))
}

// callReview answers one call to the review server.
func callReview(socket string, params json.RawMessage, progress *Progress, budget func(core.SubagentToolAction) time.Duration) (any, bool, error) {
	if params == nil {
		return nil, false, errors.New("missing params")
	}
	var call callParams
	if err := json.Unmarshal(params, &call); err != nil {
		return nil, false, err
	}
	if !slices.Contains(core.ReviewMCPTools, call.Name) {
		return nil, false, fmt.Errorf("unknown review tool %s", strconv.Quote(call.Name))
	}
	action, err := reviewAction(call.Name, call.arguments())
	if err != nil {
		return nil, false, err
	}
	return subagentMCPExecute(socket, action, progress, budget)
}

// RunReviewMCPStdio serves the before-push review tools over MCP stdio as
// mj-review. The tools reach the controller through the same worker queue
// as mj-agents.
func RunReviewMCPStdio(socket string, harness *core.HarnessKind, role core.SubagentMcpRole) error {
	return runReview(os.Stdin, os.Stdout, socket, harness, role)
}

func runReview(reader io.Reader, writer io.Writer, socket string, harness *core.HarnessKind, _ core.SubagentMcpRole) error {
	definitions := reviewToolDefinitions()
	tools := make([]any, len(definitions))
	for index, definition := range definitions {
		tools[index] = definition
	}
	return Serve(reader, writer, MCPServer{
		Name:             core.ReviewMCPServer,
		Tools:            tools,
		ProgressInterval: ProgressInterval,
		Call: func(params any, present bool, progress *Progress) (any, bool, error) {
			raw, err := subagentMCPParams(params, present)
			if err != nil {
				return nil, false, err
			}
			return callReview(socket, raw, progress, func(action core.SubagentToolAction) time.Duration {
				return replyTimeoutFor(action, harness)
			})
		},
	})
}

func sendMessageTool() jsonvalue.Object {
	return tool(
		"send_message",
		"Send a message to another Mjolnir session, including managed children, by `session_id`, using its full ID or a unique case-insensitive hexadecimal prefix of at least 8 characters. Mjolnir refuses your own session, an unknown or destroyed target, and a stopped (suspended) target. A parked child is restarted before delivery. The parked child starts a turn and can take tens of seconds. Supported mid-turn harnesses, including OpenAI-backed Codex, deliver to a busy recipient at the next tool boundary without turn cancellation. An idle recipient wakes. When mailbox delivery is unavailable, Mjolnir queues a turn. A session that is still starting accepts the message and queues it until startup ends. If startup fails, you are told the message was not delivered. The response includes the resolved full session ID and delivery timing when the worker reports it. The recipient sees your full session ID and a reply instruction; they can use send_message with that ID or its unique prefix. To send the same message to several sessions, pass `session_ids` instead of `session_id`. Mjolnir delivers to each recipient separately, so one refused recipient does not stop the others, and returns `results` in the order given, each with `recipient` and that recipient's answer or `error`. The call itself is not marked as an error when recipients fail, so check every entry in `results` and resend only to a recipient whose entry has `accepted: false`. Do not poll, and do not resend an acknowledged message.",
		subagentObject(
			"type", "object",
			"properties", subagentObject(
				"session_id", subagentObject("type", "string", "description", "Full ID or unique case-insensitive hexadecimal prefix (at least 8 characters) of a Mjolnir session, including managed children. Pass this or `session_ids`, not both."),
				"session_ids", subagentObject("type", "array", "items", subagentObject("type", "string"), "minItems", 1, "description", "Several recipients for the same message, each a full ID or unique prefix as in `session_id`. Name each session once. Pass this or `session_id`, not both."),
				"message", subagentObject("type", "string"),
			),
			"required", []any{"message"},
			"additionalProperties", false,
		),
	)
}

func readRemoteTool() jsonvalue.Object {
	return readOnly(tool(
		"read_remote",
		"Read a bounded slice of a text file from a Mjolnir session's target, sliced on that target so only the slice crosses. Returns the resolved path (also as encoded_path, for use with encoded=true, when it is not valid UTF-8), total_lines, the first and last line with returned bytes, content, and truncated; when truncated, next_start_line and next_byte_offset continue the requested range exactly — call again with start_line=next_start_line, byte_offset=next_byte_offset and the same end_line. Each call returns at most 800 lines and 46,080 bytes of content. Prefer read_remote for reading text files, especially a line range of a large file; use fetch to copy a file or directory into your target, for zip archives of directories, and for listings (ls=true). Relative paths resolve in the source session's working directory; absolute paths must lie in its workspace, sub-agent reports or temporary directory. Symlinks cannot escape those boundaries. Directories and binary files are refused; use fetch for those.",
		subagentObject(
			"type", "object",
			"properties", subagentObject(
				"session_id", subagentObject("type", "string", "description", "Full ID or unique case-insensitive hexadecimal prefix (at least 8 characters) of the source Mjolnir session."),
				"path", subagentObject("type", "string", "description", "Text file on the source session's target."),
				"start_line", subagentObject("type", "integer", "minimum", 1, "description", "First line to return, 1-based inclusive. Defaults to 1."),
				"end_line", subagentObject("type", "integer", "minimum", 1, "description", "Last line to return, 1-based inclusive. Defaults to the end of the file."),
				"byte_offset", subagentObject("type", "integer", "minimum", 0, "description", "Bytes to skip from the start of start_line, for continuing a truncated read with next_byte_offset. Defaults to 0."),
				"encoded", encodedPathProperty(),
			),
			"required", []any{"session_id", "path"},
			"additionalProperties", false,
		),
	))
}

func encodedPathProperty() jsonvalue.Object {
	return subagentObject("type", "boolean", "description", "Set to true when path is an `encoded_path`, which a listing entry or a read_remote result has when its path is not valid UTF-8.", "default", false)
}

func fetchTool() jsonvalue.Object {
	return readOnly(tool(
		"fetch",
		"Copy a file or directory from a Mjolnir session's target into your target's temporary directory, like `mj fetch`. Returns the local path, source path, kind and byte count; directories are saved as zip archives. Set ls to true to return a structured listing with sizes and modification times instead. Relative paths resolve in the source session's working directory; absolute paths must lie in its workspace, sub-agent reports or temporary directory. Symlinks cannot escape those boundaries.",
		subagentObject(
			"type", "object",
			"properties", subagentObject(
				"session_id", subagentObject("type", "string", "description", "Full ID or unique case-insensitive hexadecimal prefix (at least 8 characters) of the source Mjolnir session."),
				"path", subagentObject("type", "string", "description", "File or directory on the source session's target."),
				"ls", subagentObject("type", "boolean", "description", "List the path instead of copying its content.", "default", false),
				"encoded", encodedPathProperty(),
			),
			"required", []any{"session_id", "path"},
			"additionalProperties", false,
		),
	))
}

func decisionContextProperties() (jsonvalue.Object, jsonvalue.Object) {
	str := func(description string) jsonvalue.Object {
		return subagentObject("type", "string", "description", description)
	}
	stringsArray := subagentObject("type", "array", "items", str("A table cell."))
	table := subagentObject("type", "object", "properties", subagentObject("type", subagentObject("const", "table", "description", "Evidence block type."), "title", str("Optional table title."), "headers", subagentObject("type", "array", "items", str("A column heading."), "description", "Table column headings."), "rows", subagentObject("type", "array", "items", stringsArray, "description", "Table rows."), "note", str("Optional table note.")), "required", []any{"type", "headers", "rows"}, "additionalProperties", false)
	markdown := subagentObject("type", "object", "properties", subagentObject("type", subagentObject("const", "markdown", "description", "Evidence block type."), "title", str("Optional evidence title."), "text", str("Markdown evidence.")), "required", []any{"type", "text"}, "additionalProperties", false)
	imagePath := "A PNG or JPEG file on your own target, as a path relative to your working directory. Mjolnir copies it after this call returns, so keep the file unchanged until the card shows \"Image ready\". If copying fails, the card shows \"Image could not be copied\" and the reason."
	imageProperties := func(extra ...any) jsonvalue.Object {
		return subagentObject(append(extra, "path", str(imagePath), "label", str("Optional caption naming what the image shows."))...)
	}
	image := subagentObject("type", "object", "properties", imageProperties("type", subagentObject("const", "image", "description", "Evidence block type."), "title", str("Optional image title.")), "required", []any{"type", "path"}, "additionalProperties", false)
	imageRef := subagentObject("type", "object", "properties", imageProperties(), "required", []any{"path"}, "additionalProperties", false)
	imagePair := subagentObject("type", "object", "properties", subagentObject("type", subagentObject("const", "image_pair", "description", "Evidence block type."), "title", str("Optional comparison title."), "left", imageRef, "right", imageRef), "required", []any{"type", "left", "right"}, "additionalProperties", false)
	evidence := subagentObject("type", "array", "description", "Omit when proposing a card unless a brief table, concrete measurement, or an image or image pair (such as before and after screenshots) directly informs the choice—evidence renders expanded inline (above options in the TUI). Never dump prior-round changelogs, oracle summaries, file:line lists, or text already in summary or options.", "items", subagentObject("oneOf", []any{table, markdown, image, imagePair}))
	qa := subagentObject("type", "array", "description", "Optional collapsed Q&A entries (hidden until expanded) for answers to user questions or concrete technical follow-ups the reader is likely to ask (such as edge-case scope or why an alternative doesn't work). Omit when none are genuinely useful; do not add review-process or oracle-meta FAQs.", "items", subagentObject("type", "object", "properties", subagentObject("id", str("Optional stable question ID."), "question", str("The anticipated question."), "answer", str("The answer."), "citation", str("Optional supporting citation.")), "required", []any{"question", "answer"}, "additionalProperties", false))
	return evidence, qa
}
func proposeDecisionTool() jsonvalue.Object {
	str := func(description string) jsonvalue.Object {
		return subagentObject("type", "string", "description", description)
	}
	evidence, qa := decisionContextProperties()
	options := subagentObject("type", "array", "description", "One to nine concrete, mutually exclusive choices tailored to this situation.", "minItems", 1, "maxItems", 9, "items", subagentObject("type", "object", "properties", subagentObject("id", str("Short alphanumeric slug ([a-zA-Z0-9]+(?:[-_][a-zA-Z0-9]+)*), for example ship_v1 or drop_cache."), "label", str("Short button label naming the concrete choice."), "consequence", str("Concrete impact, scope, or trade-off if chosen (fold any relevant oracle argument or dissent into the option it supports rather than narrating individual oracles)."), "recommended", subagentObject("type", "boolean", "description", "Mark true on your recommended option.")), "required", []any{"id", "label"}, "additionalProperties", false))
	description := "Non-blocking: returns immediately while the user decides in Priority (Notifications); the answer arrives via mailbox. Use only for genuine decisions you will not make yourself. Always include summary, mark your preferred option recommended, and follow the field descriptions below. Set review_checkin: true for a Round-3/5/7 review design check-in, and review_root when multiple roots are paused, so the answer unlocks the gate. Headline, summary, options, and recommendation are immutable: use append_decision_context only for concise late evidence or Q&A, or withdraw_decision and propose a new card if the problem, root cause, options, or recommendation change."
	return readOnly(tool("propose_decision", description, subagentObject("type", "object", "properties", subagentObject("headline", str("Short, specific title naming the exact question or choice (omit round prefixes, issue numbers, and full option menus)."), "recommendation", str("Preferred option and its main trade-off (concise, plain language; do not restate option details)."), "summary", str("Start directly, in plain language for someone new to the session, with (1) what the current open problem or decision is and (2) what is causing it. Omit opening status preambles (\"X works\", \"tests pass\", \"reviewed N times\"), what earlier rounds already fixed, commit SHAs, file:line lists, test results, separate per-oracle narration, and review-pause boilerplate (the UI already shows the round). Define unfamiliar terms. Put proposed solutions in options and your pick in recommendation."), "options", options, "evidence", evidence, "context_qa", qa, "review_checkin", subagentObject("type", "boolean", "description", "Bind this card to a paused review design check-in so the user's answer unlocks request_review and override_review."), "review_root", str("Worktree root of the paused review gate; optional when exactly one root is paused. Setting this implies review_checkin.")), "required", []any{"headline", "options"}, "additionalProperties", false)))
}
func appendDecisionContextTool() jsonvalue.Object {
	evidence, qa := decisionContextProperties()
	return readOnly(tool("append_decision_context", "Append concise late evidence or Q&A to an open card without changing its headline, summary, options, or recommendation.", subagentObject("type", "object", "properties", subagentObject("decision_id", subagentObject("type", "string", "description", "ID of the open card to enrich."), "evidence", evidence, "context_qa", qa), "required", []any{"decision_id"}, "additionalProperties", false)))
}
func withdrawDecisionTool() jsonvalue.Object {
	return readOnly(tool("withdraw_decision", "Withdraw an open card. For a review check-in, the review gate stays paused so you can propose a revised card.", subagentObject("type", "object", "properties", subagentObject("decision_id", subagentObject("type", "string", "description", "ID of the card to withdraw.")), "required", []any{"decision_id"}, "additionalProperties", false)))
}

func handbackTool() jsonvalue.Object {
	message := fmt.Sprintf("Your report, at most %d characters for workers or %d for oracles and reviewers; details go in files in your report directory.",
		core.SubagentKindWorker.MaxHandbackChars(), core.SubagentKindOracle.MaxHandbackChars())
	return readOnly(tool(
		"handback",
		"Hand back once, as your last action. Repeats in one turn are refused. "+core.HandbackReportRules,
		subagentObject(
			"type", "object",
			"properties", subagentObject("message", subagentObject("type", "string", "description", message)),
			"required", []any{"message"},
			"additionalProperties", false,
		),
	))
}

func tool(name, description string, inputSchema jsonvalue.Object) jsonvalue.Object {
	return subagentObject("name", name, "description", description, "inputSchema", inputSchema)
}

// readOnly marks a tool that changes nothing. Claude's plan mode asks before
// every MCP tool without this hint, even one its allowed tools list names.
func readOnly(tool jsonvalue.Object) jsonvalue.Object {
	tool.Set("annotations", subagentObject("readOnlyHint", true))
	return tool
}

// subagentObject is serde_json's json!({...}) with preserve_order: an object
// whose members are the key and value pairs in order.
func subagentObject(pairs ...any) jsonvalue.Object {
	if len(pairs)%2 != 0 {
		panic("subagentObject needs key and value pairs")
	}
	object := make(jsonvalue.Object, 0, len(pairs)/2)
	for index := 0; index < len(pairs); index += 2 {
		object = append(object, jsonvalue.Member{Key: pairs[index].(string), Value: pairs[index+1]})
	}
	return object
}

// subagentSetPath is serde_json's `value[a][b]... = new`: it sets the member at
// keys inside object, creating objects along the way, and returns object.
func subagentSetPath(object jsonvalue.Object, value any, keys ...string) jsonvalue.Object {
	if len(keys) == 1 {
		object.Set(keys[0], value)
		return object
	}
	inner, _ := object.Get(keys[0])
	child, _ := inner.(jsonvalue.Object)
	if child == nil {
		child = jsonvalue.Object{}
	}
	object.Set(keys[0], subagentSetPath(child.Clone(), value, keys[1:]...))
	return object
}

// subagentMCPGet is serde_json's Value::get with a key: the member of an
// object, or false for any other value.
func subagentMCPGet(value any, key string) (any, bool) {
	switch object := value.(type) {
	case jsonvalue.Object:
		return object.Get(key)
	case map[string]any:
		member, ok := object[key]
		return member, ok
	}
	return nil, false
}

// subagentMCPHasMember is `arguments.get(key).is_some()` on JSON text.
func subagentMCPHasMember(arguments json.RawMessage, key string) bool {
	value, err := jsonvalue.Parse(arguments)
	if err != nil {
		return false
	}
	_, ok := subagentMCPGet(value, key)
	return ok
}

// subagentPathStartsWith is Rust's Path::starts_with: base's components are
// the leading components of path.
func subagentPathStartsWith(path, base string) bool {
	components, prefix := subagentPathComponents(path), subagentPathComponents(base)
	return len(prefix) <= len(components) && slices.Equal(components[:len(prefix)], prefix)
}

// subagentPathComponents is a path's components as Rust's Path::components
// yields them: the root as "/", "." dropped except at the start, ".." kept.
func subagentPathComponents(path string) []string {
	separator := func(r rune) bool { return r == '/' || (runtime.GOOS == "windows" && r == '\\') }
	var components []string
	if path != "" && separator(rune(path[0])) {
		components = append(components, "/")
	}
	for index, part := range strings.FieldsFunc(path, separator) {
		if part == "." && !(index == 0 && components == nil && strings.HasPrefix(path, ".")) {
			continue
		}
		components = append(components, part)
	}
	return components
}

// stringsAsAny is values as the []any a JSON schema member holds.
func stringsAsAny(values []string) []any {
	held := make([]any, 0, len(values))
	for _, value := range values {
		held = append(held, value)
	}
	return held
}
