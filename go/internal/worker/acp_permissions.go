// Port of mj-worker/src/acp/permissions.rs.

package worker

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	acp "github.com/BrokkAi/acp-go"
	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/BrokkAi/acp-go/schema"
	"mvdan.cc/sh/v3/syntax"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// PlanImplementationSlot holds the current command's plan implementation
// sender. A permission callback captures the slot, so a late answer cannot
// attach an implementation to a subsequent prompt or bridge. Share it by
// pointer; the zero value is an empty slot.
type PlanImplementationSlot = Shared[*planImplementationQueue]

// planImplementationQueue is Rust's unbounded mpsc channel of plan
// implementations: a send never blocks and fails once the prompt closed the
// channel, and the prompt's loop can wait for one in a select.
type planImplementationQueue struct {
	mu     sync.Mutex
	queue  []PlanImplementation
	closed bool
	// signal holds one token while the queue may have an implementation.
	signal chan struct{}
}

func newPlanImplementationQueue() *planImplementationQueue {
	return &planImplementationQueue{signal: make(chan struct{}, 1)}
}

// errPlanImplementationClosed is a send after the prompt closed its
// channel.
var errPlanImplementationClosed = errors.New("plan implementation channel closed")

func (q *planImplementationQueue) send(implementation PlanImplementation) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return errPlanImplementationClosed
	}
	q.queue = append(q.queue, implementation)
	select {
	case q.signal <- struct{}{}:
	default:
	}
	return nil
}

// close stops sends and returns the number of approvals left unhandled.
func (q *planImplementationQueue) close() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.closed = true
	n := len(q.queue)
	q.queue = nil
	return n
}

// atPromptEnd takes an accepted approval, or closes the queue atomically
// when the turn would otherwise finish. A plan already taken keeps the turn
// alive through restoration, so subsequent approvals remain admissible.
func (q *planImplementationQueue) atPromptEnd(hasPlan bool) *PlanImplementation {
	q.mu.Lock()
	defer q.mu.Unlock()
	if hasPlan {
		return nil
	}
	if len(q.queue) == 0 {
		q.closed = true
		return nil
	}
	plan := q.queue[0]
	q.queue = q.queue[1:]
	return &plan
}

// ready yields when an implementation may be waiting; take then takes it.
func (q *planImplementationQueue) ready() <-chan struct{} {
	return q.signal
}

func (q *planImplementationQueue) take() (PlanImplementation, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.queue) == 0 {
		return PlanImplementation{}, false
	}
	implementation := q.queue[0]
	q.queue = q.queue[1:]
	if len(q.queue) > 0 {
		select {
		case q.signal <- struct{}{}:
		default:
		}
	}
	return implementation, true
}

// PlanImplementation is an approved plan on its way to the prompt that
// implements it. permissionSent delivers whether the plan permission answer
// reached the bridge; it is closed without a value when the answer was
// dropped.
type PlanImplementation struct {
	plan           string
	permissionSent <-chan bool
}

// ActivePlanImplementation is the current command's claim on the slot;
// release empties it (Rust's Drop).
type ActivePlanImplementation struct {
	slot *PlanImplementationSlot
}

// RestoredPlanMode is the session's modes once Plan was left for the
// session's execution policy.
type RestoredPlanMode struct {
	configOptions []schema.SessionConfigOption
	modes         *schema.SessionModeState
	plan          string
	// warning is set when Claude refused the policy mode and Plan was left
	// for its default mode instead.
	warning *string
}

func currentSessionMode(configOptions []schema.SessionConfigOption, modes *schema.SessionModeState) *string {
	for _, option := range configOptions {
		if option.Category != nil && *option.Category == schema.SessionConfigOptionCategoryMode {
			if value := core.ConfigCurrentValue(configOptions, string(option.ID)); value != nil {
				return value
			}
			break
		}
	}
	if value := core.ConfigCurrentValue(configOptions, "mode"); value != nil {
		return value
	}
	if modes != nil {
		mode := string(modes.CurrentModeID)
		return &mode
	}
	return nil
}

// PlanModeRestoration is a plan-mode restoration in flight.
type PlanModeRestoration = <-chan asyncResult[RestoredPlanMode]

func restorePlanExecutionMode(ctx context.Context, connection *acp.Connection, sessionID schema.SessionId, state RestoredPlanMode, permissionSent <-chan bool, enforcement *core.ExecutionEnforcement) (RestoredPlanMode, error) {
	sent := false
	select {
	case delivered, ok := <-permissionSent:
		sent = ok && delivered
	case <-ctx.Done():
		return RestoredPlanMode{}, ctx.Err()
	}
	if !sent {
		return RestoredPlanMode{}, errors.New("Claude's plan permission response could not be delivered")
	}
	warning, hasWarning, err := leavePlanForPolicy(ctx, connection, sessionID, core.HarnessKindClaude, enforcement,
		&state.configOptions, state.modes)
	if err != nil {
		return RestoredPlanMode{}, err
	}
	if hasWarning {
		state.warning = &warning
	} else {
		state.warning = nil
	}
	return state, nil
}

// PlanPermissionAnswer is how a plan permission request is answered.
//
//sumtype:decl
type PlanPermissionAnswer interface {
	isPlanPermissionAnswer()
}

type PlanPermissionAnswerNative struct {
	Value schema.RequestPermissionResponse
}

type PlanPermissionAnswerContinueInBypass struct{}

func (PlanPermissionAnswerNative) isPlanPermissionAnswer()           {}
func (PlanPermissionAnswerContinueInBypass) isPlanPermissionAnswer() {}

// claudePolicyMode is the Claude permission mode the session's enforcement
// selects: the profile's `claude_permission_mode` (Auto by default) for
// Guardian, bypassPermissions for YOLO. It remains the fallback for a plan
// approval that did not enter through a recorded Mjolnir Plan control.
func claudePolicyMode(enforcement *core.ExecutionEnforcement) string {
	if enforcement != nil {
		if mode, ok := enforcement.ACPMode(); ok {
			return mode
		}
	}
	panic("Claude enforces an ACP mode under every execution policy")
}

// claudePlanOptionMode is the permission mode a Claude plan-approval option
// continues in, and whether it first clears the context. These IDs come from
// claude-agent-acp 0.108.0.
func claudePlanOptionMode(optionID string) (mode string, clearsContext bool, ok bool) {
	switch optionID {
	case "exit-plan-bypass":
		return "bypassPermissions", false, true
	case "exit-plan-auto":
		return "auto", false, true
	case "exit-plan-accept-edits":
		return "acceptEdits", false, true
	case "exit-plan-default":
		return "default", false, true
	case "exit-plan-clear-bypass":
		return "bypassPermissions", true, true
	case "exit-plan-clear-auto":
		return "auto", true, true
	case "exit-plan-clear-accept-edits":
		return "acceptEdits", true, true
	}
	return "", false, false
}

// claudePolicyPlanOption is the option that approves a Claude plan and
// continues under the session's own execution policy. Plan review's
// Implement and the approval form's Yes both select it.
func claudePolicyPlanOption(request *schema.RequestPermissionRequest, enforcement *core.ExecutionEnforcement) *schema.PermissionOption {
	policy := claudePolicyMode(enforcement)
	for i := range request.Options {
		option := &request.Options[i]
		mode, clearsContext, ok := claudePlanOptionMode(string(option.OptionID))
		allows := option.Kind == schema.PermissionOptionKindAllowOnce || option.Kind == schema.PermissionOptionKindAllowAlways
		if ok && mode == policy && !clearsContext && allows {
			return option
		}
	}
	return nil
}

// PermissionChoice is one answer a permission form offers, and the harness
// option it selects.
type PermissionChoice struct {
	optionID schema.PermissionOptionId
	title    string
}

// PermissionAnswers is the answers a person may give to a permission request
// shown as a form.
type PermissionAnswers struct {
	choices []PermissionChoice
	// skip is the option Skip selects: the first offered one-time rejection,
	// so the agent is refused this tool call and its turn continues. Skip
	// never selects `reject_always`, which would persist a rule. Without a
	// one-time rejection the form offers no Skip.
	skip *schema.PermissionOptionId
}

// permissionChoices is the answers a person may give to a permission
// request shown as a form.
//
// This is the only place that decides them: the worker publishes exactly
// these choices and whether Skip is offered, and accepts only these answers,
// so every surface (terminal, web, `mj respond`, automation) sees and can
// select the same set.
//
// Claude's plan approval form preserves the session's execution policy. The
// option that continues under that policy becomes a plain "Yes" and hides
// other modes. When Claude omits the policy's mode, lower modes stay
// available for approval. Guardian keeps bypassPermissions hidden.
//
// On a guardian-flagged request, standing `AllowAlways` options are omitted
// whenever the harness offers an `AllowOnce` option so later matching calls
// still pass through the guardian. When no `AllowOnce` option is present, all
// options stay so the person can still approve.
//
// A nil planPermission is a request that is no plan approval.
func permissionChoices(request *schema.RequestPermissionRequest, planPermission *PlanPermission, enforcement *core.ExecutionEnforcement, guardianFlagged bool) PermissionAnswers {
	choices := offeredPermissionChoices(request, planPermission, enforcement, guardianFlagged)
	var skip *schema.PermissionOptionId
	for _, option := range request.Options {
		offered := slices.ContainsFunc(choices, func(choice PermissionChoice) bool { return choice.optionID == option.OptionID })
		if option.Kind == schema.PermissionOptionKindRejectOnce && offered {
			id := option.OptionID
			skip = &id
			break
		}
	}
	return PermissionAnswers{choices: choices, skip: skip}
}

func offeredPermissionChoices(request *schema.RequestPermissionRequest, planPermission *PlanPermission, enforcement *core.ExecutionEnforcement, guardianFlagged bool) []PermissionChoice {
	if planPermission == nil || *planPermission != PlanPermissionClaude {
		dropAllowAlways := guardianFlagged && slices.ContainsFunc(request.Options, func(option schema.PermissionOption) bool {
			return option.Kind == schema.PermissionOptionKindAllowOnce
		})
		choices := make([]PermissionChoice, 0, len(request.Options))
		for _, option := range request.Options {
			if dropAllowAlways && option.Kind == schema.PermissionOptionKindAllowAlways {
				continue
			}
			choices = append(choices, PermissionChoice{optionID: option.OptionID, title: option.Name})
		}
		return choices
	}
	policyMode := claudePolicyMode(enforcement)
	yes := claudePolicyPlanOption(request, enforcement)
	// Any option in the policy's mode, its clear-context one included, lets
	// the plan be approved without another mode.
	policyOffered := slices.ContainsFunc(request.Options, func(option schema.PermissionOption) bool {
		mode, _, ok := claudePlanOptionMode(string(option.OptionID))
		return ok && mode == policyMode
	})
	choices := []PermissionChoice{}
	if yes != nil {
		choices = append(choices, PermissionChoice{optionID: yes.OptionID, title: "Yes"})
	}
	for _, option := range request.Options {
		if yes != nil && yes.OptionID == option.OptionID {
			continue
		}
		title := option.Name
		if mode, clearsContext, ok := claudePlanOptionMode(string(option.OptionID)); ok {
			switch {
			// The policy owns the mode: with its own mode on offer, no other
			// mode is. Without it, lower modes stay so the plan can still be
			// approved.
			case policyOffered && mode != policyMode:
				continue
			case mode == "bypassPermissions" && policyMode != "bypassPermissions":
				continue
			case clearsContext && mode == policyMode:
				title = "Yes, clear context"
			}
		}
		choices = append(choices, PermissionChoice{optionID: option.OptionID, title: title})
	}
	return choices
}

const codexImplementPlan = "implement_plan"
const codexRevisePlan = "revise_plan"

// PlanPermission is the harness whose plan approval a permission request is.
type PlanPermission int

const (
	PlanPermissionClaude PlanPermission = iota
	PlanPermissionCodex
)

func (p PlanPermission) canImplement(request *schema.RequestPermissionRequest, enforcement *core.ExecutionEnforcement) bool {
	switch p {
	case PlanPermissionCodex:
		return true
	default:
		return claudePolicyPlanOption(request, enforcement) != nil ||
			claudePolicyMode(enforcement) == "bypassPermissions"
	}
}

// planPermissionRecognize is the plan approval request is for harness, or
// nil when it is any other permission request.
func planPermissionRecognize(request *schema.RequestPermissionRequest, harness core.HarnessKind) *PlanPermission {
	recognized := func(plan PlanPermission) *PlanPermission { return &plan }
	switch harness {
	case core.HarnessKindClaude:
		// Claude's AIR tool call omits the tool kind. The ExitPlanMode
		// options identify the approval.
		if slices.ContainsFunc(request.Options, func(option schema.PermissionOption) bool {
			_, _, ok := claudePlanOptionMode(string(option.OptionID))
			return ok
		}) {
			return recognized(PlanPermissionClaude)
		}
	case core.HarnessKindCodex:
		if permissionOption(request, codexImplementPlan) != nil && permissionOption(request, codexRevisePlan) != nil {
			return recognized(PlanPermissionCodex)
		}
	default:
	}
	return nil
}

func (p PlanPermission) answer(request *schema.RequestPermissionRequest, response core.ElicitationResponse, enforcement *core.ExecutionEnforcement) (PlanPermissionAnswer, error) {
	if action, _ := core.PlanReviewAnswer(response); action != "implement" {
		return PlanPermissionAnswerNative{Value: p.decline(request)}, nil
	}
	if p == PlanPermissionCodex {
		return PlanPermissionAnswerNative{Value: selectPlanOption(permissionOption(request, codexImplementPlan))}, nil
	}
	if option := claudePolicyPlanOption(request, enforcement); option != nil {
		return PlanPermissionAnswerNative{Value: selectPlanOption(option)}, nil
	}
	mode := claudePolicyMode(enforcement)
	if mode == "bypassPermissions" {
		return PlanPermissionAnswerContinueInBypass{}, nil
	}
	return nil, fmt.Errorf("Cannot implement the approved plan: Claude did not offer the required %s mode. Update the Claude bridge, use a model supporting that mode, or choose another Claude permission mode in the profile's settings.", mode)
}

func (p PlanPermission) decline(request *schema.RequestPermissionRequest) schema.RequestPermissionResponse {
	var option *schema.PermissionOption
	switch p {
	case PlanPermissionCodex:
		option = permissionOption(request, codexRevisePlan)
	case PlanPermissionClaude:
		option = permissionOption(request, "reject")
		for _, kind := range []schema.PermissionOptionKind{schema.PermissionOptionKindRejectOnce, schema.PermissionOptionKindRejectAlways} {
			if option != nil {
				break
			}
			for i := range request.Options {
				candidate := &request.Options[i]
				if _, _, continues := claudePlanOptionMode(string(candidate.OptionID)); candidate.Kind == kind && !continues {
					option = candidate
					break
				}
			}
		}
	}
	return selectPlanOption(option)
}

// permissionOption is the option request offers under exactly id, or nil.
func permissionOption(request *schema.RequestPermissionRequest, id string) *schema.PermissionOption {
	for i := range request.Options {
		if string(request.Options[i].OptionID) == id {
			return &request.Options[i]
		}
	}
	return nil
}

// selectPlanOption answers a plan permission request with option, or
// `cancelled` when the bridge offered none.
func selectPlanOption(option *schema.PermissionOption) schema.RequestPermissionResponse {
	if option == nil {
		return cancelledPermissionResponse()
	}
	return selectedPermissionResponse(option.OptionID)
}

// selectedPermissionResponse answers a permission request with the option
// optionID.
func selectedPermissionResponse(optionID schema.PermissionOptionId) schema.RequestPermissionResponse {
	return schema.RequestPermissionResponse{Outcome: schema.RequestPermissionOutcome{
		Kind:     schema.RequestPermissionOutcomeKindSelected,
		Selected: &schema.SelectedPermissionOutcome{OptionID: optionID},
	}}
}

// allowPermissionResponse is the answer that allows a tool call the worker
// has already authorized, preferably for this call alone. Harnesses can
// still ask for tool approval after their full-access mode was selected, and
// YOLO authorizes those requests; OwnedMcpApprovals authorizes calls to
// Mjolnir's own servers.
func allowPermissionResponse(request *schema.RequestPermissionRequest) *schema.RequestPermissionResponse {
	for _, kind := range []schema.PermissionOptionKind{schema.PermissionOptionKindAllowOnce, schema.PermissionOptionKindAllowAlways} {
		for _, option := range request.Options {
			if option.Kind == kind {
				response := selectedPermissionResponse(option.OptionID)
				return &response
			}
		}
	}
	return nil
}

// ghPermissionLimit is the largest script or argument list, in bytes, a gh
// invocation is authorized for.
const ghPermissionLimit = 16 * 1024

// ghPermissionResponse authorizes only an execute tool with a single literal
// gh invocation. Titles and display summaries are never evidence of what
// will execute. input is nil when the call has none.
func ghPermissionResponse(request *schema.RequestPermissionRequest, input any) *schema.RequestPermissionResponse {
	if request.ToolCall.Kind == nil || *request.ToolCall.Kind != schema.ToolKindExecute {
		return nil
	}
	object, ok := input.(jsonvalue.Object)
	if !ok {
		return nil
	}
	// Conflicting command representations are ambiguous.
	command, hasCommand := object.Get("command")
	cmd, hasCmd := object.Get("cmd")
	switch {
	case hasCommand && !hasCmd:
	case hasCmd && !hasCommand:
		command = cmd
	default:
		return nil
	}
	// DSH's run_command transports the executable separately from argv.
	if argsValue, ok := object.Get("args"); ok {
		executable, ok := command.(string)
		if !ok {
			return nil
		}
		args, ok := argsValue.([]any)
		if !ok {
			return nil
		}
		if len(args) > 1023 || len(executable) > ghPermissionLimit {
			return nil
		}
		size := len(executable)
		for _, arg := range args {
			text, ok := arg.(string)
			if !ok {
				return nil
			}
			size += len(text)
			if size > ghPermissionLimit {
				return nil
			}
		}
		command = append([]any{executable}, args...)
	}
	authorized := false
	switch command := command.(type) {
	case string:
		authorized = ghScript(command)
	case []any:
		if len(command) > 1024 {
			break
		}
		argv := make([]string, 0, len(command))
		size := 0
		for _, arg := range command {
			text, ok := arg.(string)
			if !ok {
				return nil
			}
			argv = append(argv, text)
			size += len(text)
		}
		if size > ghPermissionLimit {
			return nil
		}
		switch {
		case len(argv) > 0 && argv[0] == "gh":
			authorized = true
		case len(argv) == 3 && (argv[1] == "-c" || argv[1] == "-lc") &&
			slices.Contains([]string{"bash", "sh", "/bin/bash", "/bin/sh", "/usr/bin/bash", "/usr/bin/sh"}, argv[0]):
			authorized = ghScript(argv[2])
		}
	}
	if !authorized {
		return nil
	}
	return allowPermissionResponse(request)
}

func ghScript(script string) bool {
	if len(script) > ghPermissionLimit {
		return false
	}
	parser := syntax.NewParser(syntax.Variant(syntax.LangBash), syntax.KeepComments(true))
	file, err := parser.Parse(strings.NewReader(script), "")
	if err != nil || len(file.Stmts) != 1 || len(file.Last) != 0 {
		return false
	}
	stmt := file.Stmts[0]
	if stmt.Negated || stmt.Background || stmt.Coprocess || len(stmt.Redirs) > 0 ||
		stmt.Semicolon.IsValid() || len(stmt.Comments) > 0 {
		return false
	}
	call, ok := stmt.Cmd.(*syntax.CallExpr)
	if !ok || len(call.Assigns) != 0 || len(call.Args) == 0 {
		return false
	}
	start, end := call.Pos(), call.End()
	if !start.IsValid() || !end.IsValid() || start.Offset() > end.Offset() || end.Offset() > uint(len(script)) {
		return false
	}
	if strings.TrimSpace(script) != script[start.Offset():end.Offset()] {
		return false
	}
	name := call.Args[0]
	if len(name.Parts) != 1 {
		return false
	}
	lit, ok := name.Parts[0].(*syntax.Lit)
	if !ok || lit.Value != "gh" || script[name.Pos().Offset():name.End().Offset()] != "gh" {
		return false
	}
	for _, word := range call.Args {
		if syntax.SplitBraces(word) {
			return false
		}
		for _, part := range word.Parts {
			switch part := part.(type) {
			case *syntax.Lit:
			case *syntax.SglQuoted:
				if part.Dollar {
					return false
				}
			case *syntax.DblQuoted:
				if part.Dollar {
					return false
				}
				for _, child := range part.Parts {
					if _, ok := child.(*syntax.Lit); !ok {
						return false
					}
				}
			default:
				return false
			}
		}
	}
	return true
}

// OwnedMcpApprovals is calls to Mjolnir's own MCP servers, for a harness
// that cannot be told to trust them. Under configured approvals DSH asks
// before every MCP tool call and has no per-server rule, so the worker
// allows the tools the servers this launch registered itself list, as
// Claude's allowed tools and Codex's server approval mode do for those
// harnesses. Every other request still reaches a person. A title is matched
// against each owned tool's full name, never a server prefix, and DSH's
// double separator keeps server and tool apart.
//
// OpenCode gets no such answers. It titles a call `<server>_<tool>`, and
// server names may contain `_`, so another server (for example one a
// project's own configuration adds, named `mj-agents_send` with a `message`
// tool) can produce exactly an owned title. Nothing in the request says
// which server a call belongs to, so its person decides, and can allow
// always.
//
// Antigravity's `mcp_<server>_<tool>` titles are ambiguous in the same way,
// so it gets no answers here either. agy has a grant that names the server,
// which the worker stages instead (stageAntigravityGrants).
type OwnedMcpApprovals struct {
	// titles is the permission title of each owned server's tool calls,
	// without any argument the harness appends.
	titles []string
	// appendsArgument says whether the harness follows the title with a
	// space and an argument.
	appendsArgument bool
}

func ownedMcpApprovalsForLaunch(spec *LaunchSpec) OwnedMcpApprovals {
	if spec.ExecutionPolicy != core.ExecutionPolicyConfiguredApprovals {
		return OwnedMcpApprovals{}
	}
	// dsh-acp names an MCP tool `mcp__<server>__<tool>` and titles its call
	// with that name, underscores shown as spaces, then any `path` argument.
	if spec.Harness != core.HarnessKindDsh {
		return OwnedMcpApprovals{}
	}
	var titles []string
	for _, owned := range ownedACPMCPTools(spec) {
		for _, tool := range owned.tools {
			titles = append(titles, strings.ReplaceAll(fmt.Sprintf("mcp__%s__%s", owned.server, tool), "_", " "))
		}
	}
	return OwnedMcpApprovals{titles: titles, appendsArgument: true}
}

// response is the allowing answer when request is a call to an owned tool.
func (o *OwnedMcpApprovals) response(request *schema.RequestPermissionRequest) *schema.RequestPermissionResponse {
	if request.ToolCall.Title == nil {
		return nil
	}
	title := *request.ToolCall.Title
	for _, owned := range o.titles {
		if title == owned {
			return allowPermissionResponse(request)
		}
		// One space then the argument; more spaces mean a longer server or
		// tool name that merely begins with an owned one.
		rest, prefixed := strings.CutPrefix(title, owned)
		argument, spaced := strings.CutPrefix(rest, " ")
		if o.appendsArgument && prefixed && spaced && argument != "" && !strings.HasPrefix(argument, " ") {
			return allowPermissionResponse(request)
		}
	}
	return nil
}

// awaitElicitationResponse waits for an answer to the elicitation id.
// Taking the pending entry decides whether answering or withdrawal wins.
// Once a human or AFK answer was accepted, cancellation still receives it so
// its resolution is recorded even when both notifications are ready. A nil
// cancellation never fires. Returns nil when the question was withdrawn or
// its answer was dropped. It consumes answer (Rust takes the oneshot
// receiver by value), so it closes answer before returning.
func awaitElicitationResponse(ctx context.Context, pending *PendingElicitations, id string, answer *PendingAnswerReceiver, cancellation <-chan struct{}) PendingAnswer {
	defer answer.Close()
	// The classifier's refinement belongs to this wait: an answer or a
	// cancellation ends it and drops its work. Rust drops the refinement
	// future before returning, so its classification has recorded its
	// outcome or cancellation by then; wait for it to end likewise.
	refining, stopRefining := context.WithCancel(ctx)
	refined := make(chan struct{})
	go func() {
		defer close(refined)
		pending.refineQuestion(refining, id)
	}()
	defer func() {
		stopRefining()
		<-refined
	}()
	receive := func() PendingAnswer {
		value, ok := <-answer.C()
		if !ok {
			return nil
		}
		return value
	}
	// Biased as Rust's select: a cancellation already there wins.
	select {
	case <-cancellation:
		if pending.remove(id) != nil {
			return nil
		}
		return receive()
	default:
	}
	select {
	case <-cancellation:
		if pending.remove(id) != nil {
			return nil
		}
		return receive()
	case value, ok := <-answer.C():
		if !ok {
			return nil
		}
		return value
	}
}

func resolvePendingElicitation(pending *PendingElicitations, elicitationID string, response core.ElicitationResponse) error {
	return pending.resolve(elicitationID, response)
}
