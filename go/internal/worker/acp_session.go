// Port of mj-worker/src/acp/session.rs.

package worker

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	acp "github.com/BrokkAi/acp-go"
	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/BrokkAi/acp-go/schema"
	acpunstable "github.com/BrokkAi/acp-go/schema/unstable"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport/nativeparser"
)

// promptAnswer is a `session/prompt` response as the unstable schema reads
// it: with the turn's token usage, which the stable v1 response leaves out
// (Rust's `unstable_end_turn_token_usage`).
type promptAnswer = acpunstable.PromptResponse

// acpUnstableContentBlock is a prompt block as the attachment store reads
// it.
type acpUnstableContentBlock = acpunstable.ContentBlock

// mcodePromptNeedsRestart: only an explicitly retryable stale turn, or an
// upstream runtime failure, warrants replacing MiniMax's bridge after its
// prompt has returned.
func mcodePromptNeedsRestart(harness core.HarnessKind, rpc *acp.RPCError, hasPendingElicitations bool, cancelling bool) bool {
	if harness != core.HarnessKindMcode || hasPendingElicitations || cancelling {
		return false
	}
	diagnostic := core.TurnDiagnosticFromACP(harness, rpc)
	raw := acpErrorText(rpc)
	diagnostic.Message = raw
	if rpc.Code == acp.ErrorCodeAuthRequired || rpc.Code == rpcCodeRequestCancelled ||
		diagnostic.IsUsageLimit() ||
		core.TurnDiagnosticReportsAuthFailure(&diagnostic) ||
		core.AuthFailureSignature(harness, raw) {
		return false
	}
	if code, ok := mcodeErrorDataString(rpc, "code"); ok && code == "local_session_busy" {
		return mcodeStaleTurnTimeout(rpc)
	}
	return rpc.Code == rpcCodeInternalError &&
		strings.Contains(raw, "MiniMax Code Runtime failed:") &&
		strings.Contains(raw, "upstream error:")
}

// mcodeErrorDataString is the string member key of an error's data object.
func mcodeErrorDataString(rpc *acp.RPCError, key string) (string, bool) {
	value, ok := mcodeErrorData(rpc, key)
	if !ok {
		return "", false
	}
	text, ok := value.(string)
	return text, ok
}

func mcodeErrorData(rpc *acp.RPCError, key string) (any, bool) {
	data := bytes.TrimSpace(rpc.Data)
	if len(data) == 0 {
		return nil, false
	}
	parsed, err := jsonvalue.Parse(data)
	if err != nil {
		return nil, false
	}
	object, ok := parsed.(jsonvalue.Object)
	if !ok {
		return nil, false
	}
	return object.Get(key)
}

// mcodeStaleTurnTimeout is whether the error is MiniMax's retryable report
// that its runtime kept a turn busy past the wait.
func mcodeStaleTurnTimeout(rpc *acp.RPCError) bool {
	code, ok := mcodeErrorDataString(rpc, "code")
	if !ok || code != "local_session_busy" {
		return false
	}
	retryable, ok := mcodeErrorData(rpc, "retryable")
	if !ok || retryable != true {
		return false
	}
	reason, ok := mcodeErrorDataString(rpc, "reason")
	return ok && reason == "turn-wait-timeout"
}

// mcodeRestartAfterPrompt decides whether a prompt's answer replaces
// MiniMax's bridge, and remembers a stale-turn replacement so two in a row do
// not loop.
func mcodeRestartAfterPrompt(harness core.HarnessKind, response asyncResult[promptAnswer], pending bool, cancelling bool, alreadyRestarted *bool) bool {
	var rpc *acp.RPCError
	if response.err != nil {
		rpc = acpRPCError(response.err)
	}
	stale := rpc != nil && mcodeStaleTurnTimeout(rpc)
	restart := rpc != nil && mcodePromptNeedsRestart(harness, rpc, pending, cancelling) &&
		!(stale && *alreadyRestarted)
	if !stale {
		*alreadyRestarted = false
	} else if restart {
		*alreadyRestarted = true
	}
	return restart
}

// foldAntigravitySegment folds the usage one prompt segment of an
// Antigravity turn reported into the turn's accumulated usage. Prompt
// steering splits a turn into disjoint segments, one per `session/prompt`.
func (s *servedSession) foldAntigravitySegment(accumulated **core.TokenUsage, response promptAnswer) error {
	if response.Usage == nil {
		return nil
	}
	meta := response.Usage.Meta
	usage := core.TokenUsageFromACP(core.HarnessKindAntigravity, *response.Usage)
	if s.antigravityWholeTurns {
		if err := AntigravityUsageNormalize(&usage, meta); err != nil {
			if err := s.emit(core.RuntimeWarningOf(
				l10n.Msg("Antigravity usage could not be reconciled; turn accounting is incomplete: %s", err.Error()),
			)); err != nil {
				return err
			}
		}
	}
	mergeSegmentUsage(accumulated, &usage)
	return nil
}

// mergeSegmentUsage adds one segment's usage to the turn's accumulated
// usage.
func mergeSegmentUsage(accumulated **core.TokenUsage, usage *core.TokenUsage) {
	if usage == nil {
		return
	}
	total := *accumulated
	if total == nil {
		*accumulated = usage
		return
	}
	total.TotalTokens = core.SaturatingAddUint64(total.TotalTokens, usage.TotalTokens)
	total.InputTokens = core.SaturatingAddUint64(total.InputTokens, usage.InputTokens)
	total.OutputTokens = core.SaturatingAddUint64(total.OutputTokens, usage.OutputTokens)
	sum := func(a, b *uint64) *uint64 {
		if a == nil && b == nil {
			return nil
		}
		var left, right uint64
		if a != nil {
			left = *a
		}
		if b != nil {
			right = *b
		}
		added := core.SaturatingAddUint64(left, right)
		return &added
	}
	total.ThoughtTokens = sum(total.ThoughtTokens, usage.ThoughtTokens)
	total.CachedReadTokens = sum(total.CachedReadTokens, usage.CachedReadTokens)
	total.CachedWriteTokens = sum(total.CachedWriteTokens, usage.CachedWriteTokens)
	if total.Scope != core.UsageScopeTurn || usage.Scope != core.UsageScopeTurn {
		total.Scope = core.UsageScopeUnspecified
	}
	total.ProviderDetails = nil
}

// settlePromptSteerResponse settles a steering prompt the harness answered:
// a session failure leaves delivery unconfirmed, and so does a cancelled
// prompt (the cancel stops processing without proving the prompt never
// started tools or side effects, so the queued input is held for review
// rather than replayed), and anything else applied it.
func (s *servedSession) settlePromptSteerResponse(requestID, queuedCommandID string, response promptAnswer) error {
	switch {
	case promptReportsFailure(response.Meta):
		return s.emit(core.RuntimeInterruptionOf(requestID, core.OutcomeReasonRuntimeFailure,
			l10n.Msg("Steering delivery is unconfirmed: the harness reported a session failure")))
	case schema.StopReason(response.StopReason) == schema.StopReasonCancelled:
		return s.emit(core.RuntimeInterruptionOf(requestID, core.OutcomeReasonRequestedCancellation,
			l10n.Msg("Steering delivery is unconfirmed: the steering prompt was cancelled; queued input is held for review")))
	}
	return s.emit(core.RuntimeEventSteerApplied{RequestID: requestID, QueuedCommandID: queuedCommandID})
}

// returnPreparingSteer returns a steering prompt that is still being
// prepared, so a cancel does not send a new prompt mid-cancel.
func (s *servedSession) returnPreparingSteer(pendingSteer **PendingSteer, steeringDeadline **time.Timer) error {
	pending := *pendingSteer
	if pending == nil || pending.preparing == nil {
		return nil
	}
	*pendingSteer = nil
	if *steeringDeadline != nil {
		(*steeringDeadline).Stop()
		*steeringDeadline = nil
	}
	return s.emit(core.RuntimeEventSteerReturned{RequestID: pending.requestID, QueuedCommandID: pending.queuedCommandID})
}

// reportPromptSteerError reports a concurrent steering prompt the harness
// refused or lost: a definite refusal leaves the prompt queued, anything else
// leaves delivery unconfirmed.
func (s *servedSession) reportPromptSteerError(requestID string, err error) error {
	rpc := acpRPCError(err)
	definite := rpc.Code == rpcCodeInvalidRequest || rpc.Code == rpcCodeInvalidParams ||
		rpc.Code == rpcCodeMethodNotFound || rpc.Code == acp.ErrorCodeAuthRequired ||
		strings.Contains(rpc.Message, "Can't add this prompt to session") ||
		strings.Contains(rpc.Message, "waiting for a permission or question answer")
	if definite {
		return s.emit(core.RuntimeEventCommandRejected{
			RequestID: requestID,
			Reason:    core.OutcomeReasonCommandFailed,
			Message:   fmt.Sprintf("Steering failed: %s. The prompt remains queued.", acpErrorDisplay(err)),
		})
	}
	return s.emit(core.RuntimeInterruptionOf(requestID, core.OutcomeReasonRuntimeFailure,
		l10n.Msg("Steering delivery is unconfirmed: %s", acpErrorDisplay(err))))
}

// promptReportsFailure is whether a prompt response's metadata says the
// bridge failed the turn.
func promptReportsFailure(meta schema.Meta) bool {
	failure := core.SessionFailureFromMeta(meta)
	return failure != nil && failure.IsError()
}

// reportPreviousPrompt reports the prompt a steered prompt replaced: its
// usage joins the turn's total and a failure it carried is a warning.
func (s *servedSession) reportPreviousPrompt(accumulated **core.TokenUsage, answer asyncResult[promptAnswer]) error {
	if answer.err == nil {
		if err := s.foldAntigravitySegment(accumulated, answer.value); err != nil {
			return err
		}
		if failure := core.SessionFailureFromMeta(answer.value.Meta); failure != nil && failure.IsError() {
			diagnostic := core.TurnDiagnosticFromSessionFailure(failure)
			_, message := sessionFailureOutcome(&diagnostic)
			return s.emit(core.RuntimeWarningOf(message))
		}
		return nil
	}
	rpc := acpRPCError(answer.err)
	diagnostic := core.TurnDiagnosticFromACP(s.spec.Harness, rpc)
	_, warning := promptErrorOutcome(s.spec.Harness, rpc, &diagnostic, s.lastAgentMessage.text())
	if warning != nil {
		return s.emit(core.RuntimeWarningOf(*warning))
	}
	return nil
}

// startupRequestError keeps evidence from the ACP response before the
// worker records a text error.
func startupRequestError(harness core.HarnessKind, err *acp.RPCError, step string) error {
	diagnostic := core.TurnDiagnosticFromACP(harness, err)
	authFailure := !diagnostic.IsUsageLimit() &&
		(err.Code == acp.ErrorCodeAuthRequired || core.TurnDiagnosticReportsAuthFailure(&diagnostic))
	if authFailure {
		return fmt.Errorf("%s (%s): %w", step, core.PromptAuthRequiredMarker, acpDisplayError{err})
	}
	return fmt.Errorf("%s: %w", step, acpDisplayError{err})
}

// clientName is the name the worker gives an agent as its ACP client. It is
// the name of the package that ships the worker program, which this library
// was once part of; agents and their logs have always seen this name.
const clientName = "brokk-mj-worker"

// recordPromptUse records possible native history only when the prompt is
// ready to be sent.
func recordPromptUse(ctx context.Context, opened *Shared[*OpenedSession], events *RuntimeEventSender) error {
	// Mark before sending: even a failed reply cannot prove the agent did
	// not receive and persist this prompt.
	firstUse := false
	session, unlock := opened.Lock()
	if *session != nil {
		firstUse = !(*session).nativeSessionUsed.Swap(true)
	}
	unlock()
	// Persist the same fact durably, once, so a restart after this prompt
	// never treats the thread as an empty one to replace.
	if firstUse {
		return emitRuntimeEvent(ctx, events, core.RuntimeEventNativeSessionUsed{})
	}
	return nil
}

// acceptLiveHistory marks the boundary between a provider's replay of old
// history and the live history of this connection. Loading suppresses
// conversation replay, while current session metadata always passes. Every
// open path marks this boundary before accepting new conversation content.
func acceptLiveHistory(liveHistoryEnabled *atomic.Bool) {
	liveHistoryEnabled.Store(true)
}

// loadAtReplayBoundary sends `session/load` and decides the replay boundary
// where its response sits in the connection's incoming message order.
//
// The SDK's dispatch loop hands the next notification to its handler as soon
// as the response has been routed. A bridge that sends live updates right
// behind the response (Claude Code cycles that ran before the first prompt,
// for example) would therefore reach the notification handler before this
// session task resumed and flipped a flag. An ordered callback runs inside
// the dispatch loop and holds it, so `ReplayCommit` and the flag change
// happen before any later notification is handled and every earlier one was
// handled as replay. The notification handler reads the flag; this
// callback is its only writer for `session/load`. A failed load decides
// nothing: the caller owns that error path. boundary is the connection's
// transport tap, which runs the callback in that order (responseTap).
func loadAtReplayBoundary(ctx context.Context, connection *acp.Connection, request schema.LoadSessionRequest, events *RuntimeEventSender, nativeChildren bool, liveHistoryEnabled *atomic.Bool, boundary *responseTap) (schema.LoadSessionResponse, error) {
	var failure error
	stop := boundary.onAnswer("session/load", func(success bool) {
		if !success {
			return
		}
		if nativeChildren && emitRuntimeEvent(ctx, events, core.RuntimeEventNativeAgent{Event: core.NativeAgentEventReplayCommit{}}) != nil {
			failure = acpDisplayError{relayEventChannelError()}
			return
		}
		acceptLiveHistory(liveHistoryEnabled)
	})
	defer stop()
	var response schema.LoadSessionResponse
	err := connection.Call(context.WithoutCancel(ctx), "session/load", request, &response)
	if err != nil {
		return response, acpCallError(err)
	}
	return response, failure
}

// opencodeToolRegistrySettle is how long after a session opens OpenCode
// needs before its tool registry has reloaded for the MCP servers it was
// given: its 100 ms debounce, doubled and rounded up.
const opencodeToolRegistrySettle = 250 * time.Millisecond

// opencodeMayMissFirstPromptTools says whether an OpenCode that named itself
// agentVersion in `initialize` may still start a turn before its MCP tools
// are registered. OpenCode 2.2.6 and later wait for starting MCP servers
// before each model call (anomalyco/opencode#60490); an older one, such as
// the 2.2.1 in a container built from an older image, does not. A missing or
// unparseable version takes the safe side and counts as older.
func opencodeMayMissFirstPromptTools(agentVersion *string) bool {
	fixedIn := [3]uint64{2, 2, 6}
	if agentVersion == nil {
		return true
	}
	parts := strings.SplitN(strings.TrimLeft(*agentVersion, "v"), ".", 3)
	if len(parts) != 3 {
		return true
	}
	var version [3]uint64
	for i, part := range parts {
		if i == 2 {
			// The patch number ends at a pre-release or build suffix.
			if end := strings.IndexAny(part, "-+"); end >= 0 {
				part = part[:end]
			}
		}
		number, ok := rustParseU64(part)
		if !ok {
			return true
		}
		version[i] = number
	}
	return slices.Compare(version[:], fixedIn[:]) < 0
}

// rustParseU64 is Rust's `str::parse::<u64>`: digits with an optional
// leading `+`.
func rustParseU64(text string) (uint64, bool) {
	number, err := strconv.ParseUint(strings.TrimPrefix(text, "+"), 10, 64)
	return number, err == nil
}

// jsonPath is serde_json's chained `get`: the member under keys, through
// nested objects; nil when any is missing.
func jsonPath(value any, keys ...string) any {
	for _, key := range keys {
		object, ok := value.(jsonvalue.Object)
		if !ok {
			return nil
		}
		member, ok := object.Get(key)
		if !ok {
			return nil
		}
		value = member
	}
	return value
}

// jsonArrayContains says whether value is an array holding the string text.
func jsonArrayContains(value any, text string) bool {
	items, ok := value.([]any)
	return ok && slices.ContainsFunc(items, func(item any) bool { return item == text })
}

// cloneConfigOptions is a deep copy of a session's config options, so an
// event keeps the options as they were when it was emitted.
func cloneConfigOptions(options []schema.SessionConfigOption) []schema.SessionConfigOption {
	if options == nil {
		return []schema.SessionConfigOption{}
	}
	encoded, err := json.Marshal(options)
	if err != nil {
		panic(fmt.Sprintf("session config options are serializable: %v", err))
	}
	var copied []schema.SessionConfigOption
	if err := json.Unmarshal(encoded, &copied); err != nil {
		panic(fmt.Sprintf("session config options round-trip: %v", err))
	}
	if copied == nil {
		copied = []schema.SessionConfigOption{}
	}
	return copied
}

// cloneModes is a deep copy of a session's mode state; nil stays nil.
func cloneModes(modes *schema.SessionModeState) *schema.SessionModeState {
	if modes == nil {
		return nil
	}
	encoded, err := json.Marshal(modes)
	if err != nil {
		panic(fmt.Sprintf("session modes are serializable: %v", err))
	}
	var copied schema.SessionModeState
	if err := json.Unmarshal(encoded, &copied); err != nil {
		panic(fmt.Sprintf("session modes round-trip: %v", err))
	}
	return &copied
}

// stopReasonDebug is Rust's `{:?}` of a StopReason: its variant name.
func stopReasonDebug(reason schema.StopReason) string {
	var name strings.Builder
	for _, word := range strings.Split(string(reason), "_") {
		if word == "" {
			continue
		}
		name.WriteString(strings.ToUpper(word[:1]) + word[1:])
	}
	return name.String()
}

// Each read owns a snapshot. A cancelled turn can leave a filesystem
// operation running while the next turn starts from the last committed copy.
type rolloutReader interface {
	begin(context.Context, string, string) rolloutRead
	results(context.Context) rolloutRead
}

type rolloutRead struct {
	next  rolloutReader
	calls []schema.ToolCall
	err   error
}

type codexRollout struct{ nativeparser.CodexRollout }

func (r codexRollout) begin(ctx context.Context, home, thread string) rolloutRead {
	err := r.Begin(ctx, home, thread)
	return rolloutRead{next: r, err: err}
}

func (r codexRollout) results(ctx context.Context) rolloutRead {
	calls, err := r.Results(ctx)
	return rolloutRead{next: r, calls: calls, err: err}
}

// servedSession is the state serveSession's command loop owns.
type servedSession struct {
	driver            *bridgeDriver
	rollout           rolloutReader
	ctx               context.Context
	connection        *acp.Connection
	boundary          *responseTap
	spec              *LaunchSpec
	requests          *async.MpscReceiver[CommandRequest]
	events            *RuntimeEventSender
	terminals         *TerminalRegistry
	pending           *PendingElicitations
	planSlot          *PlanImplementationSlot
	opened            *Shared[*OpenedSession]
	agentOutputCount  *AgentOutputCount
	lastAgentMessage  *LastAgentMessage
	grokUsage         *Collector
	sessionID         schema.SessionId
	configOptions     []schema.SessionConfigOption
	modes             *schema.SessionModeState
	enforcement       *core.ExecutionEnforcement
	steeringSupported bool
	// usePromptSteering: Antigravity steers a running turn natively, by a
	// second concurrent `session/prompt`, where other harnesses take the
	// `_session/steering` request.
	usePromptSteering  bool
	opencodeWholeTurns bool
	// antigravityWholeTurns: this Antigravity's prompt responses report the
	// whole turn once verified.
	antigravityWholeTurns bool
	firstPromptNotBefore  *time.Time
	goalQuestion          *Question
	goalControls          *PendingControls
	configRecovery        *CommandLoopQuestion
	planRecovery          *planRecoveryQuestion
	// mcodeStaleTurnRestarted is the runtime's note that the last prompt's
	// stale turn already replaced the bridge once.
	mcodeStaleTurnRestarted *bool
}

func (s *servedSession) emit(event core.RuntimeEvent) error {
	return emitRuntimeEvent(s.ctx, s.events, event)
}

func (s *servedSession) reject(reason core.OutcomeReason, requestID, message string) error {
	return s.emit(core.RuntimeEventCommandRejected{Reason: reason, RequestID: requestID, Message: message})
}

func (s *servedSession) sessionConfigured() error {
	return s.emit(core.RuntimeEventSessionConfigured{ConfigOptions: cloneConfigOptions(s.configOptions)})
}

func (s *servedSession) sessionModesConfigured() error {
	return s.emit(core.RuntimeEventSessionModesConfigured{Modes: cloneModes(s.modes)})
}

func (d *bridgeDriver) serveSession(connection *acp.Connection, requests *async.MpscReceiver[CommandRequest], opened *Shared[*OpenedSession], sessionOpen BridgeSessionOpen, boundary *responseTap) (SessionRestart, error) {
	ctx, spec, events := d.bridgeCtx, d.spec, d.events
	terminals, pendingElicitations, planImplementationSlot := d.terminals, d.pending, d.planSlot
	liveHistoryEnabled, nativeSessionUsed := d.liveHistoryEnabled, d.nativeSessionUsed
	emit := func(event core.RuntimeEvent) error { return emitRuntimeEvent(ctx, events, event) }
	harness := spec.Harness
	meta := jsonvalue.Object{
		{Key: "terminal_output", Value: true},
		{Key: "terminal_output_delta", Value: true},
	}
	if harness == core.HarnessKindCodex {
		meta.Set("execution", jsonvalue.Object{{Key: "version", Value: int64(1)}})
	}
	airHarness := harness == core.HarnessKindClaude || harness == core.HarnessKindCodex
	if airHarness {
		airCapabilities := []any{"asyncTasks", "nativeSubagentSessions", "sessionFailure"}
		if harness == core.HarnessKindClaude {
			airCapabilities = append(airCapabilities, "backgroundSubagents")
		}
		if _, titled := codexChildTitle(spec); titled {
			// sessionIndex is what enables the bridge's _session/rename:
			// without it the bridge answers method-not-found. Declared
			// only for a launch that will rename its session, so every
			// other Codex session negotiates exactly as before.
			airCapabilities = append(airCapabilities, "sessionIndex")
		}
		meta.Set("jetbrains", jsonvalue.Object{{Key: "air", Value: jsonvalue.Object{
			{Key: "version", Value: int64(1)},
			// `sessionFailure` makes adapters report a failed turn with a
			// typed record instead of an ordinary end of turn whose error is
			// agent text (issue 1217).
			{Key: "capabilities", Value: airCapabilities},
		}}})
	}
	// Kimi routes every shell call through the client's terminal surface and
	// has no local fallback, so this capability is what makes Bash work.
	terminal, readFiles, writeFiles := true, false, false
	capabilities := schema.ClientCapabilities{
		Fs:          &schema.FileSystemCapabilities{ReadTextFile: &readFiles, WriteTextFile: &writeFiles},
		Terminal:    &terminal,
		Elicitation: &schema.ElicitationCapabilities{Form: &schema.ElicitationFormCapabilities{}},
		Meta:        meta,
	}
	title := "Mjolnir"
	var initialized schema.InitializeResponse
	initializeErr := connection.Call(context.WithoutCancel(ctx), "initialize", schema.InitializeRequest{
		ProtocolVersion:    schema.ProtocolVersion(1),
		ClientCapabilities: &capabilities,
		ClientInfo:         &schema.Implementation{Name: clientName, Title: &title, Version: core.PackageVersion},
	}, &initialized)
	spec.ACPActivity.Mark()
	if initializeErr != nil {
		return nil, startupRequestError(spec.Harness, acpRPCError(initializeErr), "initialize ACP bridge")
	}
	if initialized.ProtocolVersion != schema.ProtocolVersion(1) {
		return nil, fmt.Errorf("ACP bridge negotiated unsupported protocol ProtocolVersion(%d)", initialized.ProtocolVersion)
	}
	agentCapabilities := initialized.AgentCapabilities
	if agentCapabilities == nil {
		agentCapabilities = &schema.AgentCapabilities{}
	}
	var agentVersion *string
	if initialized.AgentInfo != nil {
		version := initialized.AgentInfo.Version
		agentVersion = &version
	}
	advertisedAirCapabilities := jsonPath(initialized.Meta, "jetbrains", "air", "capabilities")
	nativeChildrenSupported := jsonArrayContains(advertisedAirCapabilities, "nativeSubagentSessions")
	backgroundSubagentsSupported := jsonArrayContains(advertisedAirCapabilities, "backgroundSubagents")
	metaSteeringSupported := steeringSupportedFromMeta(initialized.Meta)
	usePromptSteering := harness == core.HarnessKindAntigravity && !metaSteeringSupported
	steeringSupported := metaSteeringSupported || usePromptSteering
	availabilitySupported := jsonPath(initialized.Meta, "nativeSubagentAvailability", "supported") == true

	opencodeWholeTurns := harness == core.HarnessKindOpenCode && ReportsWholeTurns(agentVersion)
	antigravityWholeTurns := harness == core.HarnessKindAntigravity && AntigravityUsageReportsWholeTurns(agentVersion)

	connected := core.RuntimeEventConnected{
		ProtocolVersion:   &initialized.ProtocolVersion,
		Capabilities:      agentCapabilities,
		AgentInfo:         initialized.AgentInfo,
		SteeringSupported: &steeringSupported,
	}
	if initialized.AgentInfo != nil {
		name := initialized.AgentInfo.Name
		connected.AgentName = &name
		connected.AgentVersion = agentVersion
	}
	mcpHTTP := agentCapabilities.MCPCapabilities != nil && agentCapabilities.MCPCapabilities.HTTP != nil &&
		*agentCapabilities.MCPCapabilities.HTTP
	mcpAvailable := !harness.MCPServersNeedAdvertisedHTTP() || mcpHTTP
	parkBlocker := parkToolBlockerForLaunch(spec, mcpAvailable)
	connected.ParkToolBlocker = &parkBlocker
	if err := emit(connected); err != nil {
		return nil, err
	}

	instructions, err := compose(ctx, spec, mcpAvailable, events)
	if err != nil {
		return nil, err
	}
	systemPrompt, err := deliver(ctx, spec, agentCapabilities, agentVersion, instructions, events)
	if err != nil {
		return nil, err
	}

	directories := sessionDirectoriesNegotiate(spec, agentCapabilities.SessionCapabilities)
	if directories.Notice != nil {
		if err := emit(core.RuntimeWarningOf(*directories.Notice)); err != nil {
			return nil, err
		}
	}

	if harness == core.HarnessKindClaude && !backgroundSubagentsSupported {
		if err := emit(core.RuntimeWarningOf(
			l10n.Msg("This Claude adapter does not advertise backgroundSubagents. Foreground completion requires claude-agent-acp 0.95.0 or later; upgrade the container or worker to let prompts finish while background agents run."),
		)); err != nil {
			return nil, err
		}
	}

	if airHarness && !nativeChildrenSupported {
		if err := emit(core.RuntimeWarningOf(
			l10n.Msg("This adapter does not advertise native agent sessions; native agent details are unavailable."),
		)); err != nil {
			return nil, err
		}
	}

	airGoal := jsonPath(initialized.Meta, "jetbrains", "air", "goal")
	var capability *core.GoalCapability
	if airGoal != nil {
		encoded, err := jsonvalue.Marshal(airGoal)
		var decoded core.GoalCapability
		if err == nil {
			err = json.Unmarshal(encoded, &decoded)
		}
		if err != nil {
			slog.Warn("adapter advertised malformed goal controls", "error", err)
		} else {
			capability = &decoded
		}
	}
	goalPauseSupported := capability != nil &&
		capability.Supports(core.GoalControlActionPause) &&
		jsonArrayContains(jsonPath(airGoal, "resumePolicies"), "pause")
	goalResumeSupported := capability != nil && capability.Supports(core.GoalControlActionResume)
	reopeningCodex := spec.Harness == core.HarnessKindCodex &&
		spec.ResumeSession != nil &&
		!sessionOpen.replaceUnusedCodexThread
	recovery, unlock := spec.GoalRecovery.Lock()
	askingGoalRecovery := recovery.Asking()
	hasActiveGoal := recovery.State.Snapshot != nil && recovery.State.Snapshot.Active()
	unlock()
	needsGoalPause := (reopeningCodex && capability != nil && hasActiveGoal) ||
		(goalResumeSupported && askingGoalRecovery)
	if needsGoalPause && !goalPauseSupported {
		return nil, errors.New("the installed adapter cannot pause a stored goal before reopening; update the adapter")
	}
	goalRecoverySupported := goalPauseSupported && goalResumeSupported
	var capabilityValue any
	if capability != nil {
		encoded, err := json.Marshal(capability)
		if err != nil {
			return nil, err
		}
		if capabilityValue, err = jsonvalue.Parse(encoded); err != nil {
			return nil, err
		}
	}
	if err := publish(ctx, spec, events, jsonvalue.Object{{Key: "mjGoalCapability", Value: capabilityValue}}); err != nil {
		return nil, err
	}

	// Kept on the wire for older workers; no harness can lose native
	// continuity this way any more.
	nativeContinuityLost := false
	// The MCP servers the request that opened the session carried.
	offeredMCPServers := 0
	hasGoal := codexHasGoal(spec)
	type loadedSession struct {
		sessionID     schema.SessionId
		configOptions []schema.SessionConfigOption
		modes         *schema.SessionModeState
	}
	var loaded *loadedSession
	if spec.ResumeSession != nil && sessionOpen.replaceUnusedCodexThread {
		existing := *spec.ResumeSession
		// This bridge starts a new app-server. Codex keeps an unused thread in
		// the old process until its first turn writes a rollout. The history
		// evidence proves no turn reached this thread, so there is no history
		// to recover and no need to ask Codex to load it.
		if err := emit(core.RuntimeWarningOf(
			l10n.Msg("Codex session %s was never used; continuing in a new empty session", existing),
		)); err != nil {
			return nil, err
		}
		if nativeChildrenSupported {
			// Publish the empty replay the missing-thread fallback publishes,
			// so staging left by an abandoned load cannot hide the
			// replacement's native children.
			for _, event := range []core.NativeAgentEvent{core.NativeAgentEventReplayBegin{}, core.NativeAgentEventReplayCommit{}} {
				if err := emit(core.RuntimeEventNativeAgent{Event: event}); err != nil {
					return nil, err
				}
			}
		}
	} else if spec.ResumeSession != nil {
		existing := *spec.ResumeSession
		sessionID := schema.SessionId(existing)
		// Native children require replay to recover identity and
		// transcripts. Other adapters can resume without replaying the
		// parent's history.
		nativeChildren := nativeChildrenSupported && airHarness
		if nativeChildren {
			if err := emit(core.RuntimeEventNativeAgent{Event: core.NativeAgentEventReplayBegin{}}); err != nil {
				return nil, err
			}
		}
		var reloadedMeta schema.Meta
		var reloadedOptions []schema.SessionConfigOption
		var reloadedModes *schema.SessionModeState
		var reloadErr error
		if !nativeChildren && agentCapabilities.SessionCapabilities != nil && agentCapabilities.SessionCapabilities.Resume != nil {
			// `session/resume` does not replay, so everything it sends is
			// live.
			acceptLiveHistory(liveHistoryEnabled)
			request := resumeSessionRequest(spec, directories.Accepted, sessionID, systemPrompt)
			offeredMCPServers = len(request.MCPServers)
			var resumed schema.ResumeSessionResponse
			err := acpCall(ctx, connection, "session/resume", request, &resumed)
			spec.ACPActivity.Mark()
			if err != nil {
				reloadErr = fmt.Errorf("resume ACP session %s: %w", existing, err)
			} else {
				reloadedMeta, reloadedOptions, reloadedModes = resumed.Meta, resumed.ConfigOptions, resumed.Modes
			}
		} else {
			request := loadSessionRequest(spec, directories.Accepted, sessionID, systemPrompt)
			offeredMCPServers = len(request.MCPServers)
			loadedResponse, err := loadAtReplayBoundary(ctx, connection, request, events, nativeChildren, liveHistoryEnabled, boundary)
			spec.ACPActivity.Mark()
			if err != nil {
				reloadErr = fmt.Errorf("load ACP session %s: %w", existing, err)
			} else {
				reloadedMeta, reloadedOptions, reloadedModes = loadedResponse.Meta, loadedResponse.ConfigOptions, loadedResponse.Modes
			}
		}
		// For threads that must be loaded first, a typed missing-session
		// error can confirm that the harness has no record of an unused
		// thread.
		if reloadErr != nil {
			if !harnessReportsMissingNativeSession(spec, reloadErr) {
				return nil, reloadErr
			}
			name := harness.DisplayName()
			if spec.NativeSessionHistory == NativeSessionHistoryMayHaveHistory || hasGoal {
				return nil, fmt.Errorf("%s has no native history for session %s; the existing "+
					"conversation or goal cannot be resumed. The session, checkout, and "+
					"Mjolnir transcript were kept; read the transcript, export any work, and "+
					"start a fresh session instead of retrying Resume.: %w", name, existing, reloadErr)
			}
			if err := emit(core.RuntimeWarningOf(l10n.Msg(
				"%s has no native session %s and this session never used it; continuing in a new empty session",
				name, existing))); err != nil {
				return nil, err
			}
			if nativeChildren {
				// The missing session was proven unused. Publish the empty
				// replay before routing children of its replacement live.
				if err := emit(core.RuntimeEventNativeAgent{Event: core.NativeAgentEventReplayCommit{}}); err != nil {
					return nil, err
				}
			}
		} else {
			// The replay boundary, including its `ReplayCommit`, was already
			// decided where the load response arrived.
			if capability != nil && reloadedMeta != nil {
				if err := publish(ctx, spec, events, reloadedMeta); err != nil {
					return nil, err
				}
			}
			loaded = &loadedSession{sessionID: sessionID, configOptions: reloadedOptions, modes: reloadedModes}
		}
	}
	var sessionID schema.SessionId
	var configOptions []schema.SessionConfigOption
	var modes *schema.SessionModeState
	resumed := false
	if loaded != nil {
		sessionID, configOptions, modes, resumed = loaded.sessionID, loaded.configOptions, loaded.modes, true
	} else {
		// A new native session has no history to replay, whether this is a
		// first launch or a resume that replaced an unused session. Without
		// this, a fallback from a failed reload dropped every reply the new
		// session sent for the rest of the worker's life (R8-1).
		acceptLiveHistory(liveHistoryEnabled)
		request := newSessionRequest(spec, directories.Accepted, true, systemPrompt)
		offeredMCPServers = len(request.MCPServers)
		var created schema.NewSessionResponse
		createErr := connection.Call(context.WithoutCancel(ctx), "session/new", request, &created)
		spec.ACPActivity.Mark()
		if createErr != nil {
			return nil, startupRequestError(spec.Harness, acpRPCError(createErr), "create ACP session")
		}
		if capability != nil && created.Meta != nil {
			if err := publish(ctx, spec, events, created.Meta); err != nil {
				return nil, err
			}
		}
		sessionID, configOptions, modes = created.SessionID, created.ConfigOptions, created.Modes
		// Title a managed child's new Codex session explicitly, before
		// any prompt can run: the bridge's fire-and-forget title thread
		// (started after the first turn completes) is what left harness
		// processes running at that turn's finish.
		renameNewCodexSession(ctx, connection, boundary, spec, sessionID)
	}
	// OpenCode before 2.2.6 reloads its tool registry on a 100 ms debounce
	// after an MCP server connects, and signals nobody when it is done. A
	// prompt that starts a turn inside that window misses the `mj-agents` and
	// `mj-memory` tools (measured on 2.2.1: prompts 0-80 ms after
	// `tools/list` missed them almost always, prompts at 120 ms or later had
	// them). So the first prompt to such a bridge waits until
	// opencodeToolRegistrySettle has passed since the open returned.
	var firstPromptNotBefore *time.Time
	if harness == core.HarnessKindOpenCode && opencodeMayMissFirstPromptTools(agentVersion) {
		notBefore := time.Now().Add(opencodeToolRegistrySettle)
		firstPromptNotBefore = &notBefore
	}

	// An adapter that withholds the servers it was offered says so only in
	// its log. Checked after the open, because a Muse host that could not
	// start also withholds the grant, and the open's error carries that
	// host's own diagnostic. A container keeps the adapter it was created
	// with, so a session from an older image continues without the tools and
	// says so. A reviewer does not: it is told to inspect the change with its
	// analyzer tools, and reviewing without them is the degraded review the
	// review design refuses.
	if offeredMCPServers > 0 && !mcpAvailable {
		remedy := l10n.Msg("Managed targets install muse-acp %s; on a container target, suspend and resume the session after updating its image to one with a compatible Muse runtime",
			core.MuseACPVersion)
		if len(spec.ExtraMCPServers) > 0 {
			return nil, fmt.Errorf("this Muse runtime does not accept MCP servers, so a Muse reviewer here would run without its analyzer tools. %s.", remedy)
		}
		if err := emit(core.RuntimeWarningOf(l10n.Msg(
			"This session's Muse runtime does not accept MCP servers, so Mjolnir's session-history and other MCP tools are unavailable in it. %s.",
			remedy))); err != nil {
			return nil, err
		}
	}

	if availabilitySupported {
		if err := refreshAvailability(ctx, connection, sessionID, events); err != nil {
			return nil, err
		}
	}

	// Launch flags and environment are applied before the bridge starts. ACP
	// modes are selected after the session exists, before any prompt can
	// run.
	enforcement := sessionEnforcement(spec)
	if configOptions == nil {
		configOptions = []schema.SessionConfigOption{}
	}
	if err := normalizeConfigOptions(spec.Harness, &configOptions); err != nil {
		return nil, err
	}
	// Model selection can replace the effort catalogue. Both must be restored
	// before SessionConfigured releases queued prompts. They are restored
	// before the execution mode, because a harness judges a mode against the
	// model the session runs: the Claude adapter answers Auto on a model
	// without it with Accept edits. On `session/new` that adapter describes
	// its default model until a model is selected, whatever model Claude Code
	// started on, so a mode asked for first was judged against the wrong
	// model and Claude Code refused it (R8-2).
	var droppedSelectors []sessionConfigSelector
	var selectorFailures []string
	var normalizedSelectors []sessionConfigSelector
	{
		acceptedConfig, unlock := spec.AcceptedConfig.Lock()
		accepted := *acceptedConfig
		unlock()
		for _, selector := range []struct {
			key   string
			value *string
		}{{"model", accepted.Model}, {"effort", accepted.Effort}} {
			if selector.value == nil {
				continue
			}
			key, value := selector.key, *selector.value
			applied, err := applySessionSelector(ctx, connection, sessionID, &configOptions, harness, key, value)
			if err == nil && applied != value {
				normalizedSelectors = append(normalizedSelectors, sessionConfigSelector{key: key, value: applied})
			}
			if err != nil {
				// Model selection is recoverable even when the catalogue
				// lists it: API validation can refuse a listed model. Keep the
				// worker reachable so the operator can choose another model
				// below.
				if key != "model" && (spec.ClearContextRequest != nil || selectorValueIsOffered(configOptions, key, value)) {
					return nil, fmt.Errorf("restore this session's accepted %s %s: %w", key, sessionConfigDebugString(value), err)
				}
				slog.Warn("could not restore saved session selector", "selector", key, "value", value, "error", err.Error())
				selectorFailures = append(selectorFailures, fmt.Sprintf("%s %s: %s", key, sessionConfigDebugString(value), err))
				droppedSelectors = append(droppedSelectors, sessionConfigSelector{key: key, value: value})
			}
		}
	}
	reset := spec.ClearContextRequest
	if reset == nil {
		reset = spec.ContextRestore
	}
	if reset != nil {
		for _, selector := range reset.Selectors {
			key, value := selector[0], selector[1]
			_, err := applySessionSelector(ctx, connection, sessionID, &configOptions, harness, key, value)
			if err == nil {
				continue
			}
			// These values are what the previous bridge reported, not what the
			// user chose (the accepted configuration above carries that). A
			// resumed Claude bridge reports its model as a raw id it does not
			// list, and it refuses that id when it is sent back. Such a value
			// cannot be restored, so the new conversation keeps the bridge's
			// own value. The rollback after a failed clear never fails on a
			// selector: it must leave a usable session.
			if spec.ClearContextRequest != nil && key != "model" && selectorValueIsOffered(configOptions, key, value) {
				return nil, fmt.Errorf("restore %s after clear: %w", key, err)
			}
			slog.Warn("kept the bridge's value after clear because the reported value could not be restored",
				"selector", key, "value", value, "error", err.Error())
			if key == "model" {
				if err := emit(core.RuntimeWarningOf(l10n.Msg(
					"Could not restore model %s after clear (%s). You can change the model while this worker is running.",
					sessionConfigDebugString(value), err.Error()))); err != nil {
					return nil, err
				}
			}
		}
	}
	if reset != nil && reset.Mode != nil {
		mode := *reset.Mode
		_, policyHasMode := "", false
		if enforcement != nil {
			_, policyHasMode = enforcement.ACPMode()
		}
		// A saved mode counts only as evidence that Plan was on when policy
		// owns it.
		if mode == harness.PlanModeID() || !policyHasMode {
			if _, err := enforceExecutionMode(ctx, connection, sessionID, harness, nil, mode, &configOptions, modes); err != nil {
				return nil, err
			}
		}
	}
	// Preserve Plan on the policy selector while still enforcing independent
	// settings such as Muse's approval mode and auto-review.
	plan := spec.RestorePlan
	var exit *planRecoveryExit
	sync := PolicySyncAlways
	if !resumed && reset == nil && plan == core.RestorePlan {
		plan = core.AskPlan
		facts := core.AcpSessionFactsFromOperational(harness, nil, configOptions, modes)
		control, unavailable := facts.PlanControl(true)
		if unavailable != nil {
			if err := emit(core.RuntimeWarningOf(l10n.Msg("Could not restore Plan mode because this session does not offer it. Queued prompts are on hold."))); err != nil {
				return nil, err
			}
		} else {
			exit = offeredPlanExit(harness, configOptions, modes)
			_, err = applyPlanControl(ctx, connection, sessionID, harness, &configOptions, modes, control)
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if err == nil {
				plan = core.RestorePlan
				sync = PolicySyncIfDrifted
			} else {
				reason, refused := modeRefusal(err)
				var mismatch *unconfirmedSelection
				if errors.As(err, &mismatch) {
					reason, refused = mismatch.Error(), true
				}
				if !refused || connection.Err() != nil {
					return nil, fmt.Errorf("restore Plan mode: %w", err)
				}
				if err := emit(core.RuntimeWarningOf(l10n.Msg("Could not restore Plan mode: %s. Queued prompts are on hold.", reason))); err != nil {
					return nil, err
				}
			}
		}
	} else if resumed || reset != nil {
		// A native load owns its own mode. Only an unanswered decision
		// survives regardless of the native state.
		if !plan.DecisionPending() {
			plan = ""
		}
		if current := currentSessionMode(configOptions, modes); current != nil && *current == harness.PlanModeID() {
			sync = PolicySyncIfDrifted
		}
	}
	refusal, err := reassertExecutionPolicy(ctx, connection, sessionID, harness, enforcement, &configOptions, modes, sync)
	if err != nil {
		return nil, err
	}
	if refusal != nil {
		// A session the harness refuses the mode for stays usable rather than
		// failing the worker, which left a resumed session suspended on every
		// retry (R8-2). Select a known protective alternative when available.
		// Otherwise a new session may keep its mode after a request refusal;
		// a reloaded session or an unoffered policy mode fails visibly.
		message, ok, err := takeSafeMode(ctx, connection, sessionID, harness, enforcement, &configOptions, modes, refusal)
		if err != nil {
			return nil, err
		}
		if !ok {
			if resumed || refusal.unoffered {
				return nil, refusal.error
			}
			message = refusedPolicyWarning(harness, enforcement, refusal, modes, configOptions)
		}
		if err := emit(core.RuntimeWarningOf(message)); err != nil {
			return nil, err
		}
	}
	if plan.DecisionPending() && exit == nil {
		// No switch on this open. A native load may hide a switch made
		// before interruption unless we know Plan was unavailable.
		fresh := !resumed && reset == nil
		plan, exit = planDecisionBeforeSwitch(harness, configOptions, modes, fresh || plan == core.AskPlanUnavailable)
	}
	// Startup failures must retain their cause rather than being classified
	// as a dead running bridge and retried with the same invalid settings.
	openedSession, unlockOpened := opened.Lock()
	*openedSession = &OpenedSession{
		nativeSessionID:   string(sessionID),
		startedAt:         time.Now(),
		resumed:           resumed,
		nativeSessionUsed: nativeSessionUsed,
	}
	unlockOpened()
	// Drop anything the worker queued for the bridge this one replaced. The
	// worker dispatches only while it believes the session is configured; it
	// clears that flag on `HarnessRestarting` and sets it again only after
	// this bridge's `SessionConfigured`, which has not been sent yet. So every
	// request still in the channel was dispatched before the worker saw the
	// restart and is already in the set the worker interrupted. Emitting a
	// runtime event for one would interrupt it twice and fail the
	// coordinator's `require_in_flight`; delivering it would run it
	// untracked on the fresh session. A first start drains nothing:
	// out-of-band senders such as compaction are not gated on the session
	// being configured, so a request that arrives while the very first
	// bridge is still handshaking is a live request for this session, not a
	// leftover.
	if sessionOpen.replacingPreviousBridge {
		drainRequestsFromThePreviousBridge(requests)
	}

	if spec.ClearContextRequest != nil {
		if err := emit(core.RuntimeEventContextCleared{
			RequestID:       spec.ClearContextRequest.RequestID,
			NativeSessionID: string(sessionID),
		}); err != nil {
			return nil, err
		}
	} else {
		// A failed load or the Codex shortcut can replace a recorded thread.
		// Each replacement reports the first ID so restore can match its
		// archive.
		var replacedUnusedNativeSessionID *string
		if spec.ResumeSession != nil && !resumed {
			first := sessionOpen.firstReplacedUnusedNativeSessionID
			if first == nil {
				first = new(*string)
			}
			if *first == nil {
				existing := *spec.ResumeSession
				*first = &existing
			}
			replaced := **first
			replacedUnusedNativeSessionID = &replaced
		}
		var executionMode *string
		if enforcement != nil {
			label := enforcement.Label()
			executionMode = &label
		}
		if err := emit(core.RuntimeEventSessionStarted{
			NativeSessionID:               string(sessionID),
			Resumed:                       resumed,
			ExecutionMode:                 executionMode,
			NativeContinuityLost:          nativeContinuityLost,
			ReplacedUnusedNativeSessionID: replacedUnusedNativeSessionID,
			Plan:                          plan,
			WorkLeftOpen:                  sessionOpen.kimiLeftOpen,
		}); err != nil {
			return nil, err
		}
	}
	for _, selector := range normalizedSelectors {
		accepted, unlock := spec.AcceptedConfig.Lock()
		accepted.Remember(selector.key, selector.value, configOptions)
		unlock()
	}
	session := &servedSession{
		rollout:                 codexRollout{},
		driver:                  d,
		ctx:                     ctx,
		connection:              connection,
		boundary:                boundary,
		spec:                    spec,
		requests:                requests,
		events:                  events,
		terminals:               terminals,
		pending:                 pendingElicitations,
		planSlot:                planImplementationSlot,
		opened:                  opened,
		agentOutputCount:        d.agentOutputCount,
		lastAgentMessage:        d.lastAgentMessage,
		grokUsage:               d.grokUsage,
		sessionID:               sessionID,
		configOptions:           configOptions,
		modes:                   modes,
		enforcement:             enforcement,
		steeringSupported:       steeringSupported,
		usePromptSteering:       usePromptSteering,
		opencodeWholeTurns:      opencodeWholeTurns,
		antigravityWholeTurns:   antigravityWholeTurns,
		firstPromptNotBefore:    firstPromptNotBefore,
		goalControls:            newPendingControls(ctx),
		mcodeStaleTurnRestarted: sessionOpen.mcodeStaleTurnRestarted,
	}
	defer func() {
		// Startup can fail before serve runs; serve stops them too.
		session.goalControls.stop()
		// The open questions this loop owns end with it (Rust drops them).
		if session.planRecovery != nil {
			session.planRecovery.Close()
		}
		if session.configRecovery != nil {
			session.configRecovery.Close()
		}
		if session.goalQuestion != nil && session.goalQuestion.request != nil {
			session.goalQuestion.request.Close()
		}
	}()
	if plan.DecisionPending() {
		if err := session.askPlanRecovery(exit); err != nil {
			return nil, err
		}
	}
	if err := session.sessionConfigured(); err != nil {
		return nil, err
	}
	if resolved := takePendingReloadAck(sessionOpen.pendingReloadAck); resolved != nil {
		resolved.answer(ReloadResolution{Kind: ReloadResolutionStarted})
	}

	if err := session.sessionModesConfigured(); err != nil {
		return nil, err
	}

	// A successful restore can map a saved transcript ID onto the current
	// picker alias. Persist that accepted spelling only after startup is
	// ready; ConfigApplied also publishes a configured session to the relay.
	for _, selector := range normalizedSelectors {
		if err := emit(core.RuntimeEventConfigApplied{
			Key:           selector.key,
			Value:         selector.value,
			ConfigOptions: cloneConfigOptions(session.configOptions),
		}); err != nil {
			return nil, err
		}
	}

	// The transcript keeps the evidence that this session changed selector
	// even after the question below is answered and gone.
	if len(droppedSelectors) > 0 {
		if err := emit(core.RuntimeWarningOf(l10n.Msg(
			"%s You can change the selection while this worker is running. %s",
			droppedSelectorWarning(droppedSelectors, session.configOptions), strings.Join(selectorFailures, "; ")))); err != nil {
			return nil, err
		}
		if request, words := sessionConfigRecoveryRequest(droppedSelectors, session.configOptions); request != nil {
			question := pendingElicitations.registerCommandLoop(*request, words)
			// Its local wrapper registers liveness with the shared owner; the
			// command loop below still owns the recovery answer path.
			session.configRecovery = question
			if err := emit(core.RuntimeEventElicitationRequested{Request: question.ElicitationRequest, Words: words}); err != nil {
				return nil, err
			}
		}
	}

	goalQuestion, err := goalRecover(ctx, goalRecoverySupported, connection, sessionID, spec, events,
		*pendingElicitations, session.recoveringConfiguration())
	if err != nil {
		return nil, err
	}
	session.goalQuestion = goalQuestion
	return session.serve()
}

// serve is the command loop. An idle OpenCode session reloads to import
// changed logins. Only here, between commands, and only with nothing
// waiting on an answer, the same conditions /clear needs: a reload never
// interrupts a turn, and a command that arrives meanwhile waits for the
// fresh bridge.
func (s *servedSession) serve() (SessionRestart, error) {
	defer s.goalControls.stop()
	spec := s.spec
	// tokio's interval ticks at once, then every checkInterval; a tick it
	// missed fires as soon as it is polled again (MissedTickBehavior::Delay).
	loginsCheck := time.NewTimer(0)
	defer loginsCheck.Stop()
	for {
		// This task owns these; only the open questions change beside it.
		mayReload := spec.ImportedLogins != nil && s.goalControls.isEmpty() &&
			!s.recoveringConfiguration() && s.goalQuestion == nil
		var goalEvents <-chan core.RuntimeEvent
		if !s.goalControls.isEmpty() {
			goalEvents = s.goalControls.next()
		}
		var loginsTick <-chan time.Time
		if mayReload {
			loginsTick = loginsCheck.C
		}
		var request CommandRequest
		select {
		case event := <-goalEvents:
			if err := s.emit(event); err != nil {
				return nil, err
			}
			continue
		case <-loginsTick:
			loginsCheck.Reset(checkInterval)
			changed, err := spec.ImportedLogins.changed(s.ctx)
			if err != nil {
				return nil, err
			}
			// Decided under the lock that registers questions, with nothing
			// awaited in between: a question registered first holds the
			// reload back, and one registered later belongs to a bridge being
			// replaced, which cancels it as every replacement does.
			if changed && s.pending.isEmpty() {
				return SessionRestartReloadLogins{Value: string(s.sessionID)}, nil
			}
			continue
		case <-s.requests.Ready():
			// Only this task takes requests, so Ready is a queued request
			// or a closed channel, which ends the session.
			received, ok, _ := s.requests.TryRecv()
			if !ok {
				return nil, nil
			}
			request = received
		case <-s.ctx.Done():
			return nil, s.ctx.Err()
		}
		if attachments, ok := request.(CommandRequestPromptAttachments); ok {
			prompt, err := resolveAttachments(attachments.Root, attachments.Prompt)
			if err != nil {
				if err := s.reject(core.OutcomeReasonCommandFailed, attachments.RequestID,
					"could not load prompt attachments: "+err.Error()); err != nil {
					return nil, err
				}
				continue
			}
			request = CommandRequestPrompt{RequestID: attachments.RequestID, Prompt: prompt}
		}
		restart, done, err := s.command(request)
		if err != nil || done {
			return restart, err
		}
	}
}

// Decide on the relay writer. An earlier event is either in the verdict or
// still counted at the gate. Success seals this bridge's sender for good.
func (s *servedSession) tryRetireBridge(purpose core.MovePurpose) bool {
	if s.spec.TerminalOwner == nil {
		return false
	}
	owner := s.spec.TerminalOwner.Value()
	if owner == nil {
		return false
	}
	retired, err := RelayTryReadValue(owner, func(r *DurableRelay) bool {
		return r.safeToMove(s.spec.Harness, purpose, nil, nil) && s.events.retireIfDrained()
	})
	return err == nil && retired
}

// turnStop asks to stop a turn.
type turnStop struct {
	// refuse says, at the moment of the stop, why its target cannot be
	// stopped: a core.TurnChanged. nil stops whatever runs then, as Suspend,
	// Move and Restart want. relay is nil when a prompt runs or the session
	// has no relay.
	refuse func(relay *DurableRelay, live *core.GoalRecoveryContext) error
	// prompts counts the running turn's prompt requests the harness has not
	// answered: the last answer ends the turn. nil when no prompt runs.
	prompts *int
	// form is the permission form whose Cancel asks for the stop, or empty.
	form string
	// commandID is the relay command that asks for the stop when no prompt
	// runs: the decision is made on the relay writer then, which owns the
	// harness turn.
	commandID string
}

// stoppedTurn is a stop that won. sendCancel tells the harness.
type stoppedTurn struct {
	turn *approvalTurn
	form *PendingElicitation
	// endsOnCancel: nothing runs whose end would be reported later.
	endsOnCancel bool
}

// stopTurn is the one decision that stops a turn. It holds the owner of each
// fact it reads: the relay writer (when no prompt runs), then the live goal
// state, then the approvals. A refused stop changes nothing. A reply being
// written goes first: the stop waits for it with no lock held and decides
// again from the start, because another turn may run by then.
func (s *servedSession) stopTurn(stop turnStop) (*stoppedTurn, error) {
	var relayOwner *RelayCell
	if stop.commandID != "" && s.spec.TerminalOwner != nil {
		relayOwner = s.spec.TerminalOwner.Value()
	}
	for {
		var written <-chan struct{}
		var stopped *stoppedTurn
		decide := func(relay *DurableRelay) error {
			live, unlock := s.spec.GoalRecovery.Lock()
			defer unlock()
			if stop.refuse != nil {
				if err := stop.refuse(relay, live); err != nil {
					return err
				}
			}
			execution := live.State.RunningTurn() // only Codex reports it
			turn, form, writing, err := s.pending.tryStop(stop.form, execution)
			if err != nil || writing != nil {
				written = writing
				return err
			}
			s.terminals.KillLive()
			stopped = &stoppedTurn{turn: turn, form: form,
				endsOnCancel: execution == nil && (stop.prompts == nil || *stop.prompts == 0)}
			if relay != nil {
				relay.acpStopID, relay.acpStopTurn = stop.commandID, nil
				if execution == nil && relay.snapshot.AutonomousHarnessTurn() != nil {
					relay.acpStopTurn, stopped.endsOnCancel = turn, false
				}
			}
			return nil
		}
		var refused, err error
		if relayOwner == nil {
			refused = decide(nil)
		} else {
			refused, err = RelayTryWriteValue(relayOwner, decide)
		}
		if err = cmp.Or(err, refused); err != nil || written == nil {
			return stopped, err
		}
		<-written
	}
}

// sendCancel sends `session/cancel` for a stopped turn, then closes the
// turn's approvals; ACP requires that order. Notify returns once the frame is
// written to the harness's stdin, which does not happen while the harness
// leaves a full pipe unread, so this must never run on the relay writer.
func (s *servedSession) sendCancel(stopped *stoppedTurn) error {
	err := s.connection.Notify(context.WithoutCancel(s.ctx), "session/cancel", schema.CancelNotification{SessionID: s.sessionID})
	// Some agents (Kimi, I2-15) never withdraw the request themselves, which
	// left the form open on an idle session.
	stopped.turn.cancelSent()
	if stopped.form != nil {
		stopped.form.cancel()
	}
	if stopped.endsOnCancel {
		stopped.turn.end()
	}
	if err != nil {
		slog.Warn("failed to send ACP cancel notification", "error", acpErrorDisplay(err))
		return errors.New("cancel ACP prompt: " + acpErrorDisplay(err))
	}
	return nil
}

// cancelTurn stops a turn and tells the harness.
func (s *servedSession) cancelTurn(stop turnStop) error {
	stopped, err := s.stopTurn(stop)
	if err != nil {
		return err
	}
	return s.sendCancel(stopped)
}

// reportCancel reports how a cancel command went.
func (s *servedSession) reportCancel(cancelID string, outcome error) error {
	if outcome == nil {
		return s.emit(core.RuntimeEventCancelApplied{RequestID: cancelID})
	}
	reason := core.OutcomeReasonCommandFailed
	if errors.As(outcome, &core.TurnChanged{}) {
		reason = core.OutcomeReasonAdmissionRejected
	}
	return s.reject(reason, cancelID, outcome.Error())
}

// ownsUnprompted is whether target is the unprompted turn running now. The
// reader applies Codex's execution updates before the relay records them, so
// for Codex both must name the same execution. stopTurn holds both owners.
func (s *servedSession) ownsUnprompted(relay *DurableRelay, live *core.GoalState, target core.TurnInterruptTarget) bool {
	if !relay.OwnsUnpromptedInterrupt(target) {
		return false
	}
	if s.spec.Harness != core.HarnessKindCodex {
		return true
	}
	if _, resume := target.(core.TurnInterruptTargetGoalResume); resume {
		// Once a turn starts, only its own interrupt can stop it.
		return !live.Running()
	}
	return sameRunningCodexTurn(&relay.snapshot.Goal, live)
}

// command handles one command while no prompt runs. done says the session
// ends with restart.
func (s *servedSession) command(request CommandRequest) (restart SessionRestart, done bool, err error) {
	spec := s.spec
	ctx := s.ctx
	connection := s.connection
	switch request := request.(type) {
	case CommandRequestPromptAttachments:
		panic("resolved before ACP dispatch")
	case CommandRequestClearContext:
		if !s.pending.isEmpty() || s.configRecovery != nil || s.goalQuestion != nil {
			message := "/clear requires all pending interactions to be resolved"
			if s.pending.onlyReviews() {
				message = "/clear waits for the Mjolnir guardian to finish reviewing a tool request, which takes at most 90 seconds; send it again then"
			}
			return nil, false, s.reject(core.OutcomeReasonAdmissionRejected, request.RequestID, message)
		}
		options := slices.Clone(s.configOptions)
		rank := func(option schema.SessionConfigOption) int {
			if option.Category == nil {
				return 2
			}
			switch *option.Category {
			case schema.SessionConfigOptionCategoryModel:
				return 0
			case schema.SessionConfigOptionCategoryThoughtLevel:
				return 1
			default:
			}
			return 2
		}
		slices.SortStableFunc(options, func(a, b schema.SessionConfigOption) int { return rank(a) - rank(b) })
		var selectors [][2]string
		for _, option := range options {
			if option.Select == nil {
				continue
			}
			selectors = append(selectors, [2]string{string(option.ID), string(option.Select.CurrentValue)})
		}
		reset := ContextReset{RequestID: request.RequestID, Selectors: selectors}
		if s.modes != nil {
			mode := string(s.modes.CurrentModeID)
			reset.Mode = &mode
		}
		return SessionRestartClear{Reset: reset, Previous: string(s.sessionID)}, true, nil
	case CommandRequestPrompt:
		return s.prompt(request.RequestID, request.Prompt)
	case CommandRequestGoalControl:
		prepared, err := prepareControl(ctx, spec, s.events, &s.goalQuestion, s.recoveringConfiguration(), request.RequestID, request.Action)
		if err != nil {
			return nil, true, err
		}
		if prepared {
			expected := controlIdentity(spec, request.RequestID)
			s.goalControls.start(spec, s.events, connection, s.sessionID, request.RequestID, request.Action, expected)
		}
		return nil, false, nil
	case CommandRequestSetConfig:
		return nil, false, s.setConfig(request)
	case CommandRequestRestoreExecutionMode:
		refusal, err := s.restoreExecutionMode(request.RequestID, nil)
		if refusal != nil {
			return nil, false, s.reject(core.OutcomeReasonCommandFailed, request.RequestID, "restore execution mode: "+refusal.Error())
		}
		return nil, err != nil, err
	case CommandRequestSetSessionMode:
		return nil, false, s.setSessionMode(request)
	case CommandRequestCancelTurnFor:
		return nil, false, s.reject(core.OutcomeReasonAdmissionRejected, request.RequestID, core.InterruptTurnChanged)
	case CommandRequestCancelUnpromptedTurn:
		stopped, err := s.stopTurn(turnStop{commandID: request.RequestID, refuse: func(relay *DurableRelay, live *core.GoalRecoveryContext) error {
			if relay == nil || !s.ownsUnprompted(relay, &live.State, request.Target) {
				return core.TurnChanged{}
			}
			return nil
		}})
		if err == nil && spec.Harness == core.HarnessKindKimi {
			// Kimi's session/cancel stops only a prompt a client sent. A turn
			// it started itself ends only with its process. The stop stays in
			// flight, which holds queued prompts, until the restart ends the
			// turn and completes it.
			notice := l10n.Msg("Kimi cannot stop a turn it started on its own, so Mjolnir is restarting it. Background tasks it left running stop too.")
			if err := s.emit(core.RuntimeEventNotice{Message: notice.English(), Words: &notice}); err != nil {
				return nil, true, err
			}
			return SessionRestartResume{Value: string(s.sessionID)}, true, nil
		}
		if err == nil {
			err = s.sendCancel(stopped)
		}
		return nil, false, s.reportCancel(request.RequestID, err)
	case CommandRequestSteerMailbox:
		return nil, false, s.emit(core.RuntimeEventMailboxSteerReleased{LeaseID: request.LeaseID, ActivePromptID: request.ActivePromptID})
	case CommandRequestSteer:
		return nil, false, s.reject(core.OutcomeReasonAdmissionRejected, request.RequestID, "The requested turn is no longer running")
	case CommandRequestCancel:
		return nil, false, s.reportCancel(request.RequestID, s.cancelTurn(turnStop{commandID: request.RequestID}))
	case CommandRequestResolveElicitation:
		outcome, err := s.resolveIdle(request)
		if err != nil {
			return nil, true, err
		}
		if !sendResolution(request.Resolved, outcome) {
			slog.Debug("elicitation resolution receiver was already closed", "session_id", string(s.sessionID),
				"operation", "resolve_elicitation", "elicitation_id", request.ElicitationID)
		}
		return nil, false, nil
	case CommandRequestStopBackgroundTask:
		resolveBackgroundTaskStop(ctx, connection, s.sessionID, s.terminals, request.Target, request.Resolved)
		return nil, false, nil
	case CommandRequestReloadLaunchConfig:
		if request.IdleFor != "" && !s.tryRetireBridge(request.IdleFor) {
			request.refuseBusy()
			return nil, false, nil
		}
		var resumeSession *string
		if request.LaunchConfig.NativeSessionID != nil {
			nativeSessionID := *request.LaunchConfig.NativeSessionID
			resumeSession = &nativeSessionID
		}
		return SessionRestartReloadLaunchConfig{
			LaunchConfig:          request.LaunchConfig,
			SubagentMCPSocket:     request.SubagentMCPSocket,
			UtilMCPSocket:         request.UtilMCPSocket,
			ManagedSubagent:       request.ManagedSubagent,
			Environment:           request.Environment,
			Command:               request.Command,
			Args:                  request.Args,
			AdditionalDirectories: request.AdditionalDirectories,
			ToolCacheDirectories:  request.ToolCacheDirectories,
			SupervisorSpec:        request.SupervisorSpec,
			Leases:                request.Leases,
			OnRestart:             request.OnRestart,
			ResumeSession:         resumeSession,
			Resolved:              request.Resolved,
		}, true, nil
	case CommandRequestClose:
		outcome := acpCall(ctx, connection, "session/close", schema.CloseSessionRequest{SessionID: s.sessionID}, nil)
		if err := emitCloseOutcome(ctx, s.events, request.RequestID, outcome); err != nil {
			return nil, true, err
		}
		return nil, true, nil
	}
	panic(fmt.Sprintf("unknown command request %T", request))
}

func applyPlanControl(ctx context.Context, connection *acp.Connection, sessionID schema.SessionId, harness core.HarnessKind, options *[]schema.SessionConfigOption, modes *schema.SessionModeState, control core.PlanControl) (string, error) {
	switch plan := control.(type) {
	case core.PlanControlSetConfig:
		return selectConfirmed(ctx, connection, sessionID, harness, schema.SessionConfigId(plan.Key), "Plan mode", plan.Value, options)
	case core.PlanControlSetSessionMode:
		return plan.ModeID, applySessionMode(ctx, connection, sessionID, harness, options, modes, plan.ModeID)
	case core.PlanControlRestoreExecutionMode:
		return "", errors.New("the harness offered no control that enters Plan")
	}
	panic("unknown Plan control")
}

func (s *servedSession) recoveringConfiguration() bool {
	return s.configRecovery != nil || s.planRecovery != nil
}

type planRecoveryQuestion struct {
	*CommandLoopQuestion
	exit *planRecoveryExit // nil when Continue needs no exit
}

// A switch can take effect even when its reply drops the selector. Keep
// the offered control separate from the catalogue reported to the relay.
type planRecoveryExit struct {
	control    core.PlanControl
	policyMode *schema.SessionConfigOption
}

func offeredPlanExit(harness core.HarnessKind, options []schema.SessionConfigOption, modes *schema.SessionModeState) *planRecoveryExit {
	facts := core.AcpSessionFactsFromOperational(harness, nil, options, modes)
	control, _ := facts.PlanControl(false)
	exit := &planRecoveryExit{control: control}
	if _, policy := control.(core.PlanControlRestoreExecutionMode); policy && modes == nil {
		// Only retain the offered choices. The value preceding a failed
		// switch is not evidence of what the bridge is running now.
		if option := core.FindSessionConfigOption(options, "mode"); option != nil && option.Select != nil {
			exit.policyMode = core.DeepClone(option)
			exit.policyMode.Select.CurrentValue = ""
		}
	}
	return exit
}

// Only a new open or a local refusal can use the reported mode as
// evidence. After an attempted switch even the legacy mode can be stale.
func planDecisionBeforeSwitch(harness core.HarnessKind, options []schema.SessionConfigOption, modes *schema.SessionModeState, neverAttempted bool) (core.PlanRequirement, *planRecoveryExit) {
	exit := offeredPlanExit(harness, options, modes)
	if exit.control != nil {
		// SessionStarted must retire any no-attempt evidence before Retry.
		return core.AskPlan, exit
	}
	var surface core.AcpSessionSurface
	surface.SetHarnessKind(harness)
	surface.SetConfigOptions(options)
	surface.SetSessionModes(modes)
	current, _ := surface.CurrentMode()
	if current == harness.PlanModeID() {
		return core.AskPlan, exit
	}
	if neverAttempted {
		return core.AskPlanUnavailable, nil
	}
	if strings.TrimSpace(current) != "" {
		return core.AskPlan, nil
	}
	return core.AskPlan, exit
}

const planMoveGuidance l10n.Text = "Queued prompts are on hold because this session has no Plan controls. Use Move session… to choose a profile with Plan support. Select Start for queued commands, then answer the new Plan question."

// A nil exit means Continue is already safe. An exit without a control
// means the previous switch may have succeeded but cannot be reversed here.
func (exit *planRecoveryExit) needsMove() bool {
	return exit != nil && exit.control == nil
}

func (s *servedSession) askPlanRecovery(exit *planRecoveryExit) error {
	if s.planRecovery != nil {
		return nil
	}
	id, err := relayRandomHex("Plan recovery")
	if err != nil {
		return err
	}
	message := l10n.Msg("Plan mode could not be enabled. Queued prompts are on hold.")
	if exit.needsMove() {
		message = l10n.Msg(planMoveGuidance)
	}
	field := l10n.Msg("Choose how to continue")
	retry := l10n.Msg("Retry Plan")
	proceed := l10n.Msg("Run queued prompts without Plan")
	preselected := "retry"
	request := core.ElicitationRequest{
		ID:      core.PlanRecoveryID + "-" + id,
		Message: message.English(),
		Fields: []core.ElicitationField{{
			ID:       "action",
			Title:    field.English(),
			Required: true,
			Kind: core.ElicitationFieldKindSingleSelect{
				Options: []core.ElicitationOption{
					{Value: "retry", Title: retry.English()},
					{Value: "continue", Title: proceed.English()},
				},
				Default: &preselected,
			},
		}},
	}
	words := &core.ElicitationWords{
		Message: &message,
		Fields: map[string]core.ElicitationFieldWords{
			"action": {Title: &field, Options: map[string]*l10n.Message{"retry": &retry, "continue": &proceed}},
		},
	}
	s.planRecovery = &planRecoveryQuestion{s.pending.registerCommandLoop(request, words), exit}
	return s.emit(core.RuntimeEventElicitationRequested{Request: request, Words: words})
}

// restoreExecutionMode serves both a live Plan exit and a recovery answer.
// A refusal keeps the session usable. A publication error ends the bridge.
func (s *servedSession) restoreExecutionMode(requestID string, offered *schema.SessionConfigOption) (refusal, err error) {
	options, modes := s.configOptions, cloneModes(s.modes)
	if offered != nil && core.FindSessionConfigOption(options, "mode") == nil {
		// With no legacy set_mode, only a confirmed config write can
		// succeed. Its reply replaces these choices before publication.
		options = append(slices.Clone(options), *offered)
	}
	warning, hasWarning, err := leavePlanForPolicy(s.ctx, s.connection, s.sessionID, s.spec.Harness, s.enforcement, &options, modes)
	if err != nil {
		var mismatch *unconfirmedSelection
		if s.planRecovery != nil && errors.As(err, &mismatch) {
			s.configOptions = options
			return err, s.sessionConfigured()
		}
		return err, nil
	}
	value := currentSessionMode(options, modes)
	if value == nil || *value == s.spec.Harness.PlanModeID() {
		return errors.New("the policy mode was not reported"), nil
	}
	s.configOptions, s.modes = options, modes
	if hasWarning {
		if err := s.emit(core.RuntimeWarningOf(warning)); err != nil {
			return nil, err
		}
	}
	if err := s.sessionModesConfigured(); err != nil {
		return nil, err
	}
	return nil, s.emit(core.RuntimeEventConfigApplied{
		RequestID: requestID, Key: "mode", Value: *value, ConfigOptions: cloneConfigOptions(s.configOptions),
	})
}

func (s *servedSession) recoverPlan(enter bool) (refusal, err error) {
	harness := s.spec.Harness
	question := s.planRecovery
	var control core.PlanControl
	if question.exit == nil {
		// This open had no control. Only a new open can durably
		// reclassify it before an attempt.
		if enter {
			return errors.New("Plan mode is unavailable in this session. Choose to run queued prompts without Plan."), nil
		}
		return nil, nil
	}
	if !enter {
		control = question.exit.control
	}
	if control == nil {
		facts := core.AcpSessionFactsFromOperational(harness, nil, s.configOptions, s.modes)
		var err error
		control, err = facts.PlanControl(enter)
		if err != nil {
			if question.exit.needsMove() {
				return l10n.NewError(planMoveGuidance), nil
			}
			return err, nil
		}
	}
	if enter {
		question.exit = offeredPlanExit(harness, s.configOptions, s.modes)
	}
	if _, policy := control.(core.PlanControlRestoreExecutionMode); policy {
		return s.restoreExecutionMode("", question.exit.policyMode)
	}
	value, err := applyPlanControl(s.ctx, s.connection, s.sessionID, harness, &s.configOptions, s.modes, control)
	if err != nil {
		var mismatch *unconfirmedSelection
		if errors.As(err, &mismatch) {
			return err, s.sessionConfigured()
		}
		return err, nil
	}
	if _, changed := control.(core.PlanControlSetSessionMode); changed {
		if err := s.sessionModesConfigured(); err != nil {
			return nil, err
		}
	}
	return nil, s.emit(core.RuntimeEventConfigApplied{
		Key: harness.PlanSelectorKey(), Value: value, ConfigOptions: cloneConfigOptions(s.configOptions),
	})
}

// resolveIdle answers a recovery question or a harness form while no prompt runs.
func (s *servedSession) resolveIdle(request CommandRequestResolveElicitation) (error, error) {
	if question := s.planRecovery; question != nil && question.ID == request.ElicitationID {
		response := &request.Response
		if err := question.ValidateResponse(response); err != nil {
			return err, nil
		}
		if response.Action != core.ElicitationResponseAccept {
			return errors.New(question.Message), nil
		}
		action := response.Content["action"]
		switch action {
		case core.ElicitationValueString("retry"), core.ElicitationValueString("continue"):
			if refusal, err := s.recoverPlan(action == core.ElicitationValueString("retry")); refusal != nil || err != nil {
				return refusal, err
			}
		default:
			return errors.New(question.Message), nil
		}
		if err := emitElicitationResolution(s.ctx, s.events, s.spec.TurnContext, &question.ElicitationRequest, question.words, response.ActionName(), response, nil); err != nil {
			return nil, err
		}
		question.Close()
		s.planRecovery = nil
		return nil, nil
	}
	spec := s.spec
	answer, handled, err := resolve(s.ctx, s.connection, s.sessionID, spec, s.events, &s.goalQuestion,
		s.recoveringConfiguration(), request.ElicitationID, &request.Response)
	if err != nil {
		return nil, err
	}
	if handled {
		return answer, nil
	}
	previousModel, hadModel := sessionModel(s.configOptions)
	answer, handled, err = resolveSessionConfigRecovery(s.ctx, s.connection, s.sessionID, spec, s.events,
		&s.configOptions, &s.configRecovery, true, request.ElicitationID, &request.Response)
	if err != nil {
		return nil, err
	}
	// The answer can change the model like SetConfig does.
	if model, hasModel := sessionModel(s.configOptions); model != previousModel || hasModel != hadModel {
		if err := reconcileExecutionPolicy(s.ctx, s.connection, s.sessionID, spec.Harness, s.enforcement,
			&s.configOptions, s.modes, s.events); err != nil {
			return nil, err
		}
		// The answer published its own configuration before the policy was
		// restored.
		if err := s.sessionConfigured(); err != nil {
			return nil, err
		}
		if err := s.sessionModesConfigured(); err != nil {
			return nil, err
		}
	}
	if handled {
		return answer, nil
	}
	return s.pending.resolve(request.ElicitationID, request.Response), nil
}

func (s *servedSession) rejectSelection(id, key, value string, refusal error, options []schema.SessionConfigOption) error {
	harness := s.spec.Harness
	if !harness.IsPlanSelection(key, value) {
		return s.reject(core.OutcomeReasonCommandFailed, id, refusal.Error())
	}
	var exit *planRecoveryExit
	plan := core.AskPlan
	var local *localSelectionRefusal
	if errors.As(refusal, &local) {
		plan, exit = planDecisionBeforeSwitch(harness, options, s.modes, true)
	} else {
		exit = offeredPlanExit(harness, options, s.modes)
	}
	if err := s.emit(core.RuntimeEventCommandRejected{
		Reason: core.OutcomeReasonCommandFailed, RequestID: id, Message: refusal.Error(), Plan: plan,
	}); err != nil {
		return err
	}
	return s.askPlanRecovery(exit)
}

func (s *servedSession) setConfig(request CommandRequestSetConfig) error {
	spec := s.spec
	key, value := request.Key, request.Value
	if !policyPermits(s.spec.Harness, s.enforcement, s.configOptions, &key, value) {
		return s.rejectSelection(request.RequestID, key, value, policyOwnedMode, s.configOptions)
	}
	previousOptions := s.configOptions
	previousModel, hadModel := sessionModel(s.configOptions)
	// A model change, even one the bridge then refuses and rolls back, can
	// move the bridge's mode, so the policy follows it.
	option := core.FindSessionConfigOption(s.configOptions, key)
	modelChange := (option != nil && option.Category != nil && *option.Category == schema.SessionConfigOptionCategoryModel) ||
		key == "model"
	applied, err := applySessionSelector(s.ctx, s.connection, s.sessionID, &s.configOptions, spec.Harness, key, value)
	if err == nil {
		model, hasModel := sessionModel(s.configOptions)
		if modelChange || model != previousModel || hasModel != hadModel {
			if err := reconcileExecutionPolicy(s.ctx, s.connection, s.sessionID, spec.Harness, s.enforcement,
				&s.configOptions, s.modes, s.events); err != nil {
				return err
			}
		}
		accepted, unlock := spec.AcceptedConfig.Lock()
		accepted.Remember(key, applied, s.configOptions)
		unlock()
		return s.emit(core.RuntimeEventConfigApplied{
			RequestID: request.RequestID, Key: key, Value: applied, ConfigOptions: cloneConfigOptions(s.configOptions),
		})
	}
	var mismatch *unconfirmedSelection
	if errors.As(err, &mismatch) {
		// Publish the returned catalogue without completing the command.
		if err := s.sessionConfigured(); err != nil {
			return err
		}
	} else if modelChange {
		if err := reconcileExecutionPolicy(s.ctx, s.connection, s.sessionID, spec.Harness, s.enforcement,
			&s.configOptions, s.modes, s.events); err != nil {
			return err
		}
		if err := s.sessionConfigured(); err != nil {
			return err
		}
		if err := s.sessionModesConfigured(); err != nil {
			return err
		}
	}
	return s.rejectSelection(request.RequestID, key, value, err, previousOptions)
}

func applySessionMode(ctx context.Context, connection *acp.Connection, sessionID schema.SessionId, harness core.HarnessKind, options *[]schema.SessionConfigOption, modes *schema.SessionModeState, modeID string) error {
	advertised := modes != nil && slices.ContainsFunc(modes.AvailableModes, func(mode schema.SessionMode) bool { return string(mode.ID) == modeID })
	if !advertised && !core.GrokPermitsUnadvertisedPlanMode(harness, modeID) {
		return &localSelectionRefusal{fmt.Errorf("%s is not an available session mode", sessionConfigDebugString(modeID))}
	}
	// Keep transport errors distinct from RPC refusals during restore.
	if err := connection.Call(ctx, schema.SessionSetModeMethodName, schema.SetSessionModeRequest{SessionID: sessionID, ModeID: schema.SessionModeId(modeID)}, nil); err != nil {
		return fmt.Errorf("set session mode to %s: %w", modeID, sessionConfigCallError(err))
	}
	recordSessionMode(options, modes, modeID)
	return nil
}

func (s *servedSession) setSessionMode(request CommandRequestSetSessionMode) error {
	modeID := request.ModeID
	if !policyPermits(s.spec.Harness, s.enforcement, s.configOptions, nil, modeID) {
		return s.rejectSelection(request.RequestID, "mode", modeID, policyOwnedMode, s.configOptions)
	}
	if err := applySessionMode(context.WithoutCancel(s.ctx), s.connection, s.sessionID, s.spec.Harness, &s.configOptions, s.modes, modeID); err != nil {
		return s.rejectSelection(request.RequestID, "mode", modeID, err, s.configOptions)
	}
	return s.emit(core.RuntimeEventSessionModeApplied{
		RequestID:     request.RequestID,
		ModeID:        modeID,
		ConfigOptions: cloneConfigOptions(s.configOptions),
		Modes:         cloneModes(s.modes),
	})
}

// turnEvent is what woke a running prompt's loop.
type turnEvent int

const (
	turnGoalControl turnEvent = iota
	turnPlanApproved
	turnPromptAnswered
	turnStallCheck
	turnImplementationTimeout
	turnCancelTimeout
	turnSteeringTimeout
	turnSteerAnswered
	turnSteerPrepared
	turnSteerPromptAnswered
	turnCommand
	turnModeRestored
	turnRolloutReady
	turnShutdown
)

// prompt runs one prompt until its turn ends. The pending ACP request owns
// this turn. Jev may assess unfinished work after the harness replies,
// never complete an active request based on silence or historical text.
func (s *servedSession) prompt(requestID string, prompt []schema.ContentBlock) (restart SessionRestart, stop bool, resultErr error) {
	spec := s.spec
	ctx := s.ctx
	connection := s.connection
	harness := spec.Harness
	if _, generated := core.GeneratedPromptOf(requestID); !generated {
		*s.mcodeStaleTurnRestarted = false
	}
	if len(prompt) == 0 {
		return nil, false, s.reject(core.OutcomeReasonAdmissionRejected, requestID, "ACP prompt has no content blocks")
	}
	if notBefore := s.firstPromptNotBefore; notBefore != nil {
		s.firstPromptNotBefore = nil
		timer := time.NewTimer(time.Until(*notBefore))
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return nil, true, ctx.Err()
		}
	}
	prompt = promptForHarness(harness, prompt)
	updatesBefore := s.agentOutputCount.get()
	bannersBefore := s.agentOutputCount.banners.Load()
	s.lastAgentMessage.clear()
	// A prompt asking the harness to compact its context is answered by
	// compacting, and the bridges report that with banners rather than with
	// agent output. Judging such a turn as unanswered would report the
	// compaction that was asked for as a failure (#970).
	askedToCompact := core.PromptRequestsCompaction(prompt)
	var texts []string
	for _, block := range prompt {
		if block.Text != nil {
			texts = append(texts, block.Text.Text)
		}
	}
	commandID := requestID
	spec.TurnContext.Reset(&commandID, strings.Join(texts, "\n"))
	// Whatever was stopped before belongs to an earlier turn.
	s.pending.approvalTurn().end()
	// One policy for every harness, off unless the operator set a bound. No
	// harness ends the turn Mjolnir reports without the `session/prompt`
	// reply, so there is no harness that is safe to exempt and nothing left
	// to special-case.
	stallPolicy := turnStallPolicy()
	if spec.StallPolicy != nil {
		stallPolicy = *spec.StallPolicy
	}
	_, loginFingerprint := spec.LoginIdentity.snapshot()
	var promptStartedAt time.Time
	// Publish the handoff before starting the prompt: the bridge may request
	// plan approval as soon as the prompt is sent.
	implementations := newPlanImplementationQueue()
	slot, unlock := s.planSlot.Lock()
	*slot = implementations
	unlock()
	defer ActivePlanImplementation{slot: s.planSlot}.release()
	// open counts this turn's prompt requests the harness has not answered:
	// steering can add one. The connection's reader lowers it, in order with
	// the harness's other messages, so a stop never relies on whether this
	// loop has read an answer yet. The GoalRecovery lock guards it.
	open := 0
	send := func(prompt []schema.ContentBlock) (ActivePrompt, context.CancelFunc) {
		live, unlock := spec.GoalRecovery.Lock()
		live.PromptSent()
		open++
		unlock()
		if prompt == nil {
			prompt = []schema.ContentBlock{}
		}
		return acpStartCall[promptAnswer](ctx, connection, "session/prompt",
			schema.PromptRequest{SessionID: s.sessionID, Prompt: prompt})
	}
	stopWatching := s.boundary.onAnswer("session/prompt", func(bool) {
		live, unlock := spec.GoalRecovery.Lock()
		defer unlock()
		if open--; open == 0 {
			// A stopped turn is over now, unless its Codex execution runs on.
			s.pending.endStopped(live, true)
		}
	})
	// A prompt abandoned unanswered no longer counts, even if the reader is
	// handling its answer right now.
	defer func() {
		stopWatching()
		_, unlock := spec.GoalRecovery.Lock()
		defer unlock()
		open = 0
	}()
	var active ActivePrompt
	dropActive := context.CancelFunc(func() {})
	startPrompt := func() error {
		if err := recordPromptUse(ctx, s.opened, s.events); err != nil {
			return err
		}
		spec.StepClock.BeginTurn()
		if harness == core.HarnessKindGrok {
			s.grokUsage.Begin(string(s.sessionID))
		}
		// Start the stall clock at send time so the watchdog measures silence
		// within this turn, not idle time carried from before.
		spec.ACPActivity.Mark()
		promptStartedAt = time.Now()
		active, dropActive = send(prompt)
		return nil
	}
	// A pending read prepares the prompt until we save the final answer.
	// After that it collects tool results before publishing completion.
	var read *core.JoinHandle[rolloutRead]
	var finalAnswer *asyncResult[promptAnswer]
	var readCtx context.Context
	var cancelRead context.CancelFunc
	if home := spec.Environment[core.HarnessKindCodex.HomeEnv()]; harness == core.HarnessKindCodex && home != "" {
		readCtx, cancelRead = context.WithCancel(ctx)
		defer cancelRead()
		reader, thread := s.rollout, string(s.sessionID)
		read = core.SpawnBlocking(func() rolloutRead { return reader.begin(readCtx, home, thread) })
	} else if err := startPrompt(); err != nil {
		return nil, true, err
	}
	// Whatever ends this loop drops the requests it still waits for.
	defer func() { dropActive() }()
	var approvedPlan *PlanImplementation
	defer func() {
		pending := implementations.close()
		if approvedPlan != nil {
			pending++
		}
		if pending > 0 {
			err := s.emit(core.RuntimeWarningOf(l10n.Msg("Plan implementation stopped because the turn ended.")))
			if resultErr == nil {
				resultErr = err
			}
		}
	}()
	var implementationDeadline *time.Timer
	var modeRestoration PlanModeRestoration
	stopRestoration := func() {}
	defer func() { stopRestoration() }()

	var cancelDeadline *time.Timer
	// cancelSendOutcome is how sending the cancel notification went, for the
	// log when the cancel is not acknowledged.
	cancelSendOutcome := ""
	var pendingSteer *PendingSteer
	defer func() {
		if pendingSteer != nil {
			pendingSteer.drop()
		}
	}()
	// accumulatedUsage is the usage of the prompt segments an Antigravity
	// turn has finished so far.
	var accumulatedUsage *core.TokenUsage
	// completedSteerResponse is the answer of a steered prompt that
	// resolved before the prompt it steers: it stays the turn's answer
	// until the original prompt actually finishes.
	var completedSteerResponse *promptAnswer
	// unsettledPromotedSteer is a steer whose prompt took over the turn
	// without a clean end of the original: it settles when the promoted
	// prompt resolves.
	var unsettledPromotedSteer *struct{ requestID, queuedCommandID string }
	var steeringDeadline *time.Timer
	timerC := func(timer *time.Timer) <-chan time.Time {
		if timer == nil {
			return nil
		}
		return timer.C
	}
	stopTimer := func(timer **time.Timer) {
		if *timer != nil {
			(*timer).Stop()
			*timer = nil
		}
	}
	defer stopTimer(&implementationDeadline)
	defer stopTimer(&cancelDeadline)
	defer stopTimer(&steeringDeadline)
	clearImplementation := func() error {
		pending := implementations.close()
		if approvedPlan != nil || modeRestoration != nil {
			pending++
		}
		approvedPlan = nil
		stopTimer(&implementationDeadline)
		if pending > 0 {
			return s.emit(core.RuntimeWarningOf(l10n.Msg("Plan implementation stopped because the turn was cancelled.")))
		}
		return nil
	}
	// cancelRunningPrompt stops this prompt, for an interrupt or for Cancel on
	// its permission form. outcome is the refusal, which leaves everything as
	// it was, or how sending the cancel failed.
	cancelRunningPrompt := func(stop turnStop) (outcome error, err error) {
		stop.prompts = &open
		stopped, outcome := s.stopTurn(stop)
		if outcome != nil {
			return outcome, nil
		}
		if err := clearImplementation(); err != nil {
			return nil, err
		}
		if err := s.returnPreparingSteer(&pendingSteer, &steeringDeadline); err != nil {
			return nil, err
		}
		outcome = s.sendCancel(stopped)
		cancelSendOutcome = "ok"
		if outcome != nil {
			cancelSendOutcome = "err: " + outcome.Error()
		}
		if cancelDeadline == nil {
			cancelDeadline = time.NewTimer(cancelAckTimeout)
		}
		return outcome, nil
	}
	// An interrupt names this turn. It is over at its last prompt's answer,
	// unless an approved plan is still to be implemented. Codex can also run
	// another execution while the prompt is still open.
	turnChanged := func(_ *DurableRelay, live *core.GoalRecoveryContext) error {
		switch {
		case open == 0 && approvedPlan == nil && len(implementations.ready()) == 0:
			return core.TurnChanged{}
		case live.AnotherRuns():
			return core.TurnChanged{PromptOpen: true}
		}
		return nil
	}
	finish := func(answer asyncResult[promptAnswer]) (SessionRestart, bool, error) {
		restartingHarness := mcodeRestartAfterPrompt(harness, answer, !s.pending.isEmpty(),
			cancelDeadline != nil, s.mcodeStaleTurnRestarted)
		// A rejected prompt fails the turn, not the worker: the bridge can
		// still serve later prompts. A JSON-RPC error stays on this
		// connection; a dead transport is recovered by runBridge via child
		// exit or a protocol error after the session is open.
		finished, err := s.promptFinished(requestID, answer, askedToCompact, updatesBefore, bannersBefore, loginFingerprint, &accumulatedUsage)
		if err != nil {
			return nil, true, err
		}
		if restartingHarness {
			spec.OperatorAway.restartAfterPrompt(requestID)
		}
		if err := s.emit(finished); err != nil {
			return nil, true, err
		}
		if restartingHarness {
			return SessionRestartResume{Value: string(s.sessionID)}, true, nil
		}
		// An acknowledged cancel leaves the bridge in place; the next
		// prompt goes to the same session.
		return nil, false, nil
	}
	cancelBeforeSend := func(id string) (SessionRestart, bool, error) {
		cancelRead()
		if err := s.reportCancel(id, nil); err != nil {
			return nil, true, err
		}
		return nil, false, s.emit(core.RuntimeEventPromptFinished{RequestID: requestID, StopReason: "Cancelled"})
	}
	for {
		var readDone <-chan struct{}
		if read != nil && s.requests.Len() == 0 {
			readDone = read.Done()
		}
		promptRunning := read == nil && modeRestoration == nil
		var goalEvents <-chan core.RuntimeEvent
		if !s.goalControls.isEmpty() {
			goalEvents = s.goalControls.next()
		}
		var planReady <-chan struct{}
		if promptRunning && cancelDeadline == nil && approvedPlan == nil {
			planReady = implementations.ready()
		}
		var answered ActivePrompt
		if promptRunning {
			answered = active
		}
		// The watchdog keeps waiting as long as the harness shows a sign of
		// life. A tool call is a sign of life: a turn blocked in a
		// twenty-minute build sends nothing at all, and failing it for that
		// lost real work (#1020). Only the much longer tool-call bound can
		// end such a turn.
		var stalled core.StallVerdict
		var stallCheck <-chan time.Time
		var stallTimer *time.Timer
		if promptRunning && stallPolicy.Enabled() {
			facts := turnStallFacts(spec)
			nowMs := core.EpochMillis()
			verdict := core.StallVerdictOf(&facts, stallPolicy, nowMs)
			// At most one line a second, and the only record of why a turn
			// was or was not failed for going quiet. A turn that is wrongly
			// failed is diagnosed from exactly these facts (#1020).
			slog.Debug("turn stall check", "session_id", string(s.sessionID),
				"tools_in_flight", fmt.Sprint(facts.ToolsInFlight), "verdict", fmt.Sprintf("%#v", verdict),
				"policy", fmt.Sprintf("%#v", stallPolicy))
			if _, live := verdict.(core.StallVerdictLive); live {
				stallTimer = time.NewTimer(stallPolicy.NextCheck(&facts, nowMs))
				stallCheck = stallTimer.C
			} else {
				stalled = verdict
			}
		}
		var steerAnswered <-chan asyncResult[any]
		var steerPreparing <-chan asyncResult[[]schema.ContentBlock]
		var steerSent <-chan asyncResult[promptAnswer]
		var steeringTimeout <-chan time.Time
		if pendingSteer != nil {
			steerAnswered = pendingSteer.response
			steerPreparing = pendingSteer.preparing
			steerSent = pendingSteer.sent
			steeringTimeout = timerC(steeringDeadline)
		}
		var restored PlanModeRestoration
		if modeRestoration != nil && s.requests.Len() == 0 {
			restored = modeRestoration
		}
		var event turnEvent
		var goalEvent core.RuntimeEvent
		var answer asyncResult[promptAnswer]
		var steerOutcome asyncResult[any]
		var steerPrepared asyncResult[[]schema.ContentBlock]
		var steerPromptOutcome asyncResult[promptAnswer]
		var command CommandRequest
		commandOpen := true
		var restoredMode asyncResult[RestoredPlanMode]
		// Biased as Rust's select: what is ready is taken in this order;
		// only when nothing is does the loop wait for whichever comes first.
		ready := func(wait bool) bool {
			if !wait {
				select {
				case goalEvent = <-goalEvents:
					event = turnGoalControl
					return true
				default:
				}
				select {
				case <-planReady:
					event = turnPlanApproved
					return true
				default:
				}
				select {
				case steerOutcome = <-steerAnswered:
					event = turnSteerAnswered
					return true
				case steerPrepared = <-steerPreparing:
					event = turnSteerPrepared
					return true
				case steerPromptOutcome = <-steerSent:
					event = turnSteerPromptAnswered
					return true
				default:
				}
				select {
				case answer = <-answered:
					event = turnPromptAnswered
					return true
				default:
				}
				if stalled != nil {
					event = turnStallCheck
					return true
				}
				return false
			}
			select {
			case goalEvent = <-goalEvents:
				event = turnGoalControl
			case <-planReady:
				event = turnPlanApproved
			case answer = <-answered:
				event = turnPromptAnswered
			case <-stallCheck:
				event = turnStallCheck
			case <-timerC(implementationDeadline):
				event = turnImplementationTimeout
			case <-timerC(cancelDeadline):
				event = turnCancelTimeout
			case <-steeringTimeout:
				event = turnSteeringTimeout
			case steerOutcome = <-steerAnswered:
				event = turnSteerAnswered
			case steerPrepared = <-steerPreparing:
				event = turnSteerPrepared
			case steerPromptOutcome = <-steerSent:
				event = turnSteerPromptAnswered
			case <-s.requests.Ready():
				// A closed channel is a command that ends the turn
				// (commandOpen false), so it is never waited on again.
				command, commandOpen, _ = s.requests.TryRecv()
				event = turnCommand
			case <-readDone:
				event = turnRolloutReady
			case restoredMode = <-restored:
				event = turnModeRestored
			case <-ctx.Done():
				event = turnShutdown
			}
			return true
		}
		if !ready(false) {
			ready(true)
		}
		if stallTimer != nil {
			stallTimer.Stop()
		}
		switch event {
		case turnShutdown:
			return nil, true, ctx.Err()
		case turnGoalControl:
			if err := s.emit(goalEvent); err != nil {
				return nil, true, err
			}
		case turnPlanApproved:
			plan, ok := implementations.take()
			if !ok {
				continue
			}
			approvedPlan = &plan
			implementationDeadline = time.NewTimer(cancelAckTimeout)
			if err := s.emit(core.RuntimeWarningOf(
				l10n.Msg("Plan approved; waiting for Claude to finish planning before restoring the policy mode."),
			)); err != nil {
				return nil, true, err
			}
		case turnPromptAnswered:
			if spec.planAfterPromptAnswer != nil {
				spec.planAfterPromptAnswer(implementations)
			}
			spec.ACPActivity.Mark()
			if completedSteerResponse != nil {
				// The steered prompt answered first: the original, which
				// has now finished too, is only reported.
				if err := s.reportPreviousPrompt(&accumulatedUsage, answer); err != nil {
					return nil, true, err
				}
				answer = asyncResult[promptAnswer]{value: *completedSteerResponse}
				completedSteerResponse = nil
			} else if pendingSteer != nil && !pendingSteer.isRPC() {
				pending := *pendingSteer
				pendingSteer = nil
				stopTimer(&steeringDeadline)
				if pending.preparing != nil {
					// The original finished while the steering prompt was
					// still being prepared: nothing was sent, and the
					// prompt returns to the queue.
					if err := s.emit(core.RuntimeEventSteerReturned{
						RequestID: pending.requestID, QueuedCommandID: pending.queuedCommandID,
					}); err != nil {
						return nil, true, err
					}
				} else {
					// The harness accepted the concurrent prompt by ending the
					// one it was running: the steered prompt takes over the
					// logical turn.
					clean := answer.err == nil &&
						schema.StopReason(answer.value.StopReason) == schema.StopReasonEndTurn &&
						!promptReportsFailure(answer.value.Meta) && cancelDeadline == nil
					if err := s.reportPreviousPrompt(&accumulatedUsage, answer); err != nil {
						return nil, true, err
					}
					if cancelDeadline != nil {
						if err := connection.Notify(context.WithoutCancel(ctx), "session/cancel",
							schema.CancelNotification{SessionID: s.sessionID}); err != nil {
							return nil, true, err
						}
					}
					dropActive()
					active, dropActive = pending.sent, pending.drop
					// agy acp has no steer-ack RPC; accepting #2 ends #1 with EndTurn.
					if clean {
						if err := s.emit(core.RuntimeEventSteerApplied{
							RequestID: pending.requestID, QueuedCommandID: pending.queuedCommandID,
						}); err != nil {
							return nil, true, err
						}
					} else {
						unsettledPromotedSteer = &struct{ requestID, queuedCommandID string }{pending.requestID, pending.queuedCommandID}
					}
					continue
				}
			}
			if unsettledPromotedSteer != nil {
				steer := *unsettledPromotedSteer
				unsettledPromotedSteer = nil
				if answer.err != nil {
					if err := s.reportPromptSteerError(steer.requestID, answer.err); err != nil {
						return nil, true, err
					}
				} else if err := s.settlePromptSteerResponse(steer.requestID, steer.queuedCommandID, answer.value); err != nil {
					return nil, true, err
				}
			}
			if plan := implementations.atPromptEnd(approvedPlan != nil); plan != nil {
				approvedPlan = plan
				implementationDeadline = time.NewTimer(cancelAckTimeout)
			}
			spec.StepClock.EndTurn()
			if approvedPlan != nil && cancelDeadline == nil {
				if answer.err == nil && (schema.StopReason(answer.value.StopReason) == schema.StopReasonEndTurn ||
					schema.StopReason(answer.value.StopReason) == schema.StopReasonCancelled) {
					implementation := *approvedPlan
					approvedPlan = nil
					restoreCtx, stop := context.WithCancel(ctx)
					stopRestoration = stop
					state := RestoredPlanMode{
						configOptions: cloneConfigOptions(s.configOptions),
						modes:         cloneModes(s.modes),
						plan:          implementation.plan,
					}
					restoration := make(chan asyncResult[RestoredPlanMode], 1)
					go func() {
						restoredState, err := restorePlanExecutionMode(restoreCtx, connection, s.sessionID, state,
							implementation.permissionSent, s.enforcement)
						restoration <- asyncResult[RestoredPlanMode]{value: restoredState, err: err}
					}()
					modeRestoration = restoration
					continue
				}
				if err := s.emit(core.RuntimeWarningOf(
					l10n.Msg("Plan implementation stopped because Claude did not finish the planning turn successfully."),
				)); err != nil {
					return nil, true, err
				}
				approvedPlan = nil
			}
			if err := settleSteerAtTurnEnd(ctx, s.events, &pendingSteer); err != nil {
				return nil, true, err
			}
			stopTimer(&steeringDeadline)
			if readCtx != nil {
				stopTimer(&cancelDeadline)
				finalAnswer = &answer
				reader := s.rollout
				read = core.SpawnBlocking(func() rolloutRead { return reader.results(readCtx) })
				continue
			}
			return finish(answer)
		case turnStallCheck:
			if stalled == nil {
				continue
			}
			slog.Warn("turn stopped responding; failing the turn", "session_id", string(s.sessionID),
				"harness", harness.DisplayName(), "verdict", fmt.Sprintf("%#v", stalled))
			message := turnStallMessage(harness, stalled)
			if err := s.emit(core.RuntimeWarningOf(message)); err != nil {
				return nil, true, err
			}
			// Fail the turn so it leaves Running and `mj wait` returns; leave
			// the session serving so a resend or a late recovery still works.
			// The reason travels with the outcome, not only in the
			// transcript, so `mj wait` and the session summary can say why.
			code := turnStalledStopReason
			return nil, false, s.emit(core.RuntimeEventPromptFinished{
				RequestID:       requestID,
				StopReason:      turnStalledStopReason,
				Diagnostic:      &core.TurnDiagnostic{Message: message.English(), Code: &code},
				DiagnosticWords: &message,
			})
		case turnImplementationTimeout:
			message := l10n.Msg("Plan implementation timed out while finishing planning or restoring the policy mode; restarting the harness without submitting the continuation.")
			if err := s.emit(core.RuntimeWarningOf(message)); err != nil {
				return nil, true, err
			}
			if err := s.emit(core.RuntimeInterruptionOf(requestID, core.OutcomeReasonTimedOut, message)); err != nil {
				return nil, true, err
			}
			return SessionRestartResume{Value: string(s.sessionID)}, true, nil
		case turnCancelTimeout:
			facts := turnStallFacts(spec)
			nowMs := core.EpochMillis()
			var silentMs, pendingSteerID any
			if facts.LastAcpActivityAtMs != nil {
				silentMs = core.SaturatingSubInt64(nowMs, *facts.LastAcpActivityAtMs)
			}
			if pendingSteer != nil {
				pendingSteerID = pendingSteer.requestID
			}
			toolsInFlight := make([]string, 0, len(facts.ToolsInFlight))
			for _, tool := range facts.ToolsInFlight {
				toolsInFlight = append(toolsInFlight, fmt.Sprintf("(%q, %v, %d)", tool.ToolCallID, tool.Status,
					core.SaturatingSubInt64(nowMs, tool.StartedAtMs)))
			}
			cancelSend := cancelSendOutcome
			if cancelSend == "" {
				cancelSend = "unknown"
			}
			outputNow := s.agentOutputCount.get()
			slog.Warn("ACP cancel was not acknowledged within timeout; restarting bridge",
				"harness", harness.DisplayName(),
				"session_id", string(s.sessionID),
				"request_id", requestID,
				"prompt_elapsed_ms", time.Since(promptStartedAt).Milliseconds(),
				"updates_received", outputNow-min(outputNow, updatesBefore),
				"silent_ms", silentMs,
				"tools_in_flight", toolsInFlight,
				"pending_steer", pendingSteerID,
				"cancel_send", cancelSend)
			message := l10n.Msg(cancelUnackedWarning)
			if err := s.emit(core.RuntimeWarningOf(message)); err != nil {
				return nil, true, err
			}
			if err := s.emit(core.RuntimeInterruptionOf(requestID, core.OutcomeReasonRequestedCancellation, message)); err != nil {
				return nil, true, err
			}
			return SessionRestartResume{Value: string(s.sessionID)}, true, nil
		case turnSteeringTimeout:
			stopTimer(&steeringDeadline)
			if pendingSteer == nil {
				continue
			}
			if pendingSteer.isMailbox() {
				pending := *pendingSteer
				pendingSteer = nil
				pending.drop()
				slog.Warn("ACP mailbox steering timed out after 30s, leaving mail pending for the next turn", "lease_id", pending.mailboxLeaseID)
				if err := s.emit(core.RuntimeEventMailboxSteerReleased{
					LeaseID: pending.mailboxLeaseID, ActivePromptID: pending.mailboxActivePromptID,
				}); err != nil {
					return nil, true, err
				}
				continue
			}
			if err := s.emit(core.RuntimeEventSteeringUnconfirmed{
				RequestID: pendingSteer.requestID,
				Message:   "No steering acknowledgment after 30s. Delivery is unconfirmed; the prompt remains held.",
			}); err != nil {
				return nil, true, err
			}
		case turnSteerAnswered:
			stopTimer(&steeringDeadline)
			pending := *pendingSteer
			pendingSteer = nil
			if err := settleSteer(ctx, s.events, pending, steerOutcome); err != nil {
				return nil, true, err
			}
		case turnSteerPrepared:
			pending := *pendingSteer
			pendingSteer = nil
			if steerPrepared.err != nil {
				stopTimer(&steeringDeadline)
				if err := s.emit(core.RuntimeEventCommandRejected{
					RequestID: pending.requestID,
					Reason:    core.OutcomeReasonCommandFailed,
					Message:   fmt.Sprintf("Steering failed: %s. The prompt remains queued.", steerPrepared.err.Error()),
				}); err != nil {
					return nil, true, err
				}
				continue
			}
			if cancelDeadline != nil {
				stopTimer(&steeringDeadline)
				if err := s.emit(core.RuntimeEventSteerReturned{
					RequestID: pending.requestID, QueuedCommandID: pending.queuedCommandID,
				}); err != nil {
					return nil, true, err
				}
				continue
			}
			sent, drop := send(steerPrepared.value)
			pending.preparing, pending.sent, pending.drop = nil, sent, drop
			pendingSteer = &pending
		case turnSteerPromptAnswered:
			stopTimer(&steeringDeadline)
			pending := *pendingSteer
			pendingSteer = nil
			if steerPromptOutcome.err != nil {
				if err := s.reportPromptSteerError(pending.requestID, steerPromptOutcome.err); err != nil {
					return nil, true, err
				}
				continue
			}
			if err := s.settlePromptSteerResponse(pending.requestID, pending.queuedCommandID, steerPromptOutcome.value); err != nil {
				return nil, true, err
			}
			completedSteerResponse = &steerPromptOutcome.value
		case turnCommand:
			if !commandOpen {
				var cancellation error
				if read == nil {
					cancellation = connection.Notify(context.WithoutCancel(ctx), "session/cancel", schema.CancelNotification{SessionID: s.sessionID})
				}
				if err := s.emit(core.RuntimeInterruptionOf(requestID, core.OutcomeReasonRuntimeStopped,
					l10n.Msg("ACP command channel closed while the prompt was running"))); err != nil {
					return nil, true, err
				}
				if cancellation != nil {
					return nil, true, fmt.Errorf("cancel ACP prompt during runtime shutdown: %w", cancellation)
				}
				return nil, true, nil
			}
			switch command := command.(type) {
			case CommandRequestCancelTurnFor:
				if command.ActivePromptID == requestID && read != nil && finalAnswer == nil {
					return cancelBeforeSend(command.RequestID)
				}
				if command.ActivePromptID != requestID || !promptRunning || cancelDeadline != nil {
					if err := s.reject(core.OutcomeReasonAdmissionRejected, command.RequestID,
						core.InterruptTurnChanged); err != nil {
						return nil, true, err
					}
					continue
				}
				outcome, err := cancelRunningPrompt(turnStop{refuse: turnChanged})
				if err != nil {
					return nil, true, err
				}
				if err := s.reportCancel(command.RequestID, outcome); err != nil {
					return nil, true, err
				}
			case CommandRequestCancelUnpromptedTurn:
				if err := s.reject(core.OutcomeReasonAdmissionRejected, command.RequestID,
					core.InterruptTurnChanged); err != nil {
					return nil, true, err
				}
			case CommandRequestSteerMailbox:
				if command.ActivePromptID != requestID || !promptRunning || cancelDeadline != nil || pendingSteer != nil ||
					completedSteerResponse != nil || unsettledPromotedSteer != nil || !s.steeringSupported || s.usePromptSteering {
					if err := s.emit(core.RuntimeEventMailboxSteerReleased{LeaseID: command.LeaseID, ActivePromptID: command.ActivePromptID}); err != nil {
						return nil, true, err
					}
					continue
				}
				steer := startSteer(ctx, connection, s.sessionID, command.LeaseID, core.ClaimedSteeringPrompt{Prompt: command.Prompt}, false, send)
				steer.mailboxLeaseID = command.LeaseID
				steer.mailboxActivePromptID = requestID
				pendingSteer = &steer
				stopTimer(&steeringDeadline)
				steeringDeadline = time.NewTimer(30 * time.Second)
			case CommandRequestSteer:
				if command.ActivePromptID != requestID || !promptRunning || cancelDeadline != nil || pendingSteer != nil ||
					completedSteerResponse != nil || unsettledPromotedSteer != nil || !s.steeringSupported {
					message := "The requested turn is no longer available for steering"
					if !s.steeringSupported {
						message = "This harness does not support steering"
					}
					if err := s.reject(core.OutcomeReasonAdmissionRejected, command.RequestID, message); err != nil {
						return nil, true, err
					}
					continue
				}
				steer := startSteer(ctx, connection, s.sessionID, command.RequestID, command.SteeringPrompt, s.usePromptSteering, send)
				pendingSteer = &steer
				stopTimer(&steeringDeadline)
				steeringDeadline = time.NewTimer(30 * time.Second)
			case CommandRequestCancel:
				if finalAnswer != nil {
					if err := s.reportCancel(command.RequestID, core.TurnChanged{}); err != nil {
						return nil, true, err
					}
					continue
				}
				if read != nil {
					return cancelBeforeSend(command.RequestID)
				}
				if !promptRunning {
					if err := clearImplementation(); err != nil {
						return nil, true, err
					}
					if err := s.reportCancel(command.RequestID, s.cancelTurn(turnStop{})); err != nil {
						return nil, true, err
					}
					return nil, false, s.emit(core.RuntimeEventPromptFinished{RequestID: requestID, StopReason: "Cancelled"})
				}
				outcome, err := cancelRunningPrompt(turnStop{})
				if err != nil {
					return nil, true, err
				}
				if err := s.reportCancel(command.RequestID, outcome); err != nil {
					return nil, true, err
				}
			case CommandRequestClose:
				if read != nil {
					cancelRead()
				} else if err := connection.Notify(context.WithoutCancel(ctx), "session/cancel",
					schema.CancelNotification{SessionID: s.sessionID}); err != nil {
					if err := s.emit(core.RuntimeEventWarning{Message: "cancel ACP prompt before close: " + acpErrorDisplay(err)}); err != nil {
						return nil, true, err
					}
				}
				if err := s.emit(core.RuntimeInterruptionOf(requestID, core.OutcomeReasonRequestedCancellation,
					l10n.Msg("prompt interrupted because the session was closed"))); err != nil {
					return nil, true, err
				}
				outcome := acpCall(ctx, connection, "session/close", schema.CloseSessionRequest{SessionID: s.sessionID}, nil)
				if err := emitCloseOutcome(ctx, s.events, command.RequestID, outcome); err != nil {
					return nil, true, err
				}
				return nil, true, nil
			case CommandRequestPrompt:
				if err := s.reject(core.OutcomeReasonAdmissionRejected, command.RequestID, "a prompt is already running"); err != nil {
					return nil, true, err
				}
			case CommandRequestPromptAttachments:
				if err := s.reject(core.OutcomeReasonAdmissionRejected, command.RequestID, "a prompt is already running"); err != nil {
					return nil, true, err
				}
			case CommandRequestGoalControl:
				prepared, err := prepareControl(ctx, spec, s.events, &s.goalQuestion, s.recoveringConfiguration(), command.RequestID, command.Action)
				if err != nil {
					return nil, true, err
				}
				if prepared {
					expected := controlIdentity(spec, command.RequestID)
					s.goalControls.start(spec, s.events, connection, s.sessionID, command.RequestID, command.Action, expected)
				}
			case CommandRequestClearContext, CommandRequestRestoreExecutionMode, CommandRequestSetConfig:
				var id string
				switch command := command.(type) {
				case CommandRequestClearContext:
					id = command.RequestID
				case CommandRequestRestoreExecutionMode:
					id = command.RequestID
				case CommandRequestSetConfig:
					id = command.RequestID
				default:
				}
				if err := s.reject(core.OutcomeReasonAdmissionRejected, id,
					"configuration can only be changed while the agent is idle"); err != nil {
					return nil, true, err
				}
			case CommandRequestSetSessionMode:
				if err := s.reject(core.OutcomeReasonAdmissionRejected, command.RequestID,
					"the session mode can only be changed while the agent is idle"); err != nil {
					return nil, true, err
				}
			case CommandRequestResolveElicitation:
				// Cancel on a tool permission stops the turn, as an interrupt
				// does. With no turn running, the request alone is cancelled.
				var outcome error
				var err error
				if promptRunning && command.Response.Action == core.ElicitationResponseCancel && s.pending.isToolPermission(command.ElicitationID) {
					outcome, err = cancelRunningPrompt(turnStop{refuse: turnChanged, form: command.ElicitationID})
				} else {
					outcome, err = s.resolveRunning(command)
				}
				if err != nil {
					return nil, true, err
				}
				if !sendResolution(command.Resolved, outcome) {
					slog.Debug("elicitation resolution receiver was already closed", "session_id", string(s.sessionID),
						"operation", "resolve_elicitation", "elicitation_id", command.ElicitationID)
				}
			case CommandRequestStopBackgroundTask:
				resolveBackgroundTaskStop(ctx, connection, s.sessionID, s.terminals, command.Target, command.Resolved)
			case CommandRequestReloadLaunchConfig:
				command.refuseBusy()
			}
		case turnRolloutReady:
			result, err := read.Join(ctx)
			if ctx.Err() != nil {
				return nil, true, ctx.Err()
			}
			if err != nil {
				return nil, true, err
			}
			read = nil
			s.rollout = result.next
			if err := s.relayCodexResults(result.calls, result.err); err != nil {
				return nil, true, err
			}
			if finalAnswer != nil {
				return finish(*finalAnswer)
			}
			if err := startPrompt(); err != nil {
				return nil, true, err
			}
		case turnModeRestored:
			modeRestoration = nil
			stopTimer(&implementationDeadline)
			if restoredMode.err != nil {
				if err := s.emit(core.RuntimeWarningOf(
					l10n.Msg("Plan implementation stopped: could not restore the policy mode: %s", restoredMode.err.Error()),
				)); err != nil {
					return nil, true, err
				}
				return nil, false, s.emit(core.RuntimeEventPromptFinished{RequestID: requestID, StopReason: promptErrorStopReason})
			}
			state := restoredMode.value
			s.configOptions = state.configOptions
			s.modes = state.modes
			if state.warning != nil {
				if err := s.emit(core.RuntimeWarningOf(*state.warning)); err != nil {
					return nil, true, err
				}
			}
			if err := s.sessionConfigured(); err != nil {
				return nil, true, err
			}
			if err := s.sessionModesConfigured(); err != nil {
				return nil, true, err
			}
			continuation := "The user approved the following plan. Implement it now; the preceding permission cancellation was mj's mode-transition handling.\n\n" + state.plan
			updatesBefore = s.agentOutputCount.get()
			s.lastAgentMessage.clear()
			askedToCompact = false
			spec.StepClock.BeginTurn()
			dropActive()
			active, dropActive = send([]schema.ContentBlock{{Kind: schema.ContentBlockKindText, Text: &schema.TextContent{Text: continuation}}})
		}
	}
}

// resolveRunning answers a question while a prompt runs and the answer does
// not cancel its turn.
func (s *servedSession) resolveRunning(request CommandRequestResolveElicitation) (error, error) {
	answer, handled, err := resolve(s.ctx, s.connection, s.sessionID, s.spec, s.events, &s.goalQuestion,
		s.recoveringConfiguration(), request.ElicitationID, &request.Response)
	if err != nil {
		return nil, err
	}
	if handled {
		return answer, nil
	}
	answer, handled, err = resolveSessionConfigRecovery(s.ctx, s.connection, s.sessionID, s.spec, s.events,
		&s.configOptions, &s.configRecovery, false, request.ElicitationID, &request.Response)
	if err != nil {
		return nil, err
	}
	if handled {
		return answer, nil
	}
	return s.pending.resolve(request.ElicitationID, request.Response), nil
}

func (s *servedSession) codexOutputWarning(err error) error {
	slog.Warn("Codex rollout tool results may be incomplete", "error", err)
	return s.emit(core.RuntimeWarningOf(l10n.Msg("Some Codex tool results could not be read from the session rollout.")))
}

// codex-acp 1.16.0 drops raw response items. Verification can fail before
// fileChange starts. For an announced edit, attach the result to its ID
// without replacing its diff or promoting a failed status to completed.
func (s *servedSession) relayCodexResults(calls []schema.ToolCall, readErr error) error {
	for _, call := range calls {
		live, unlock := s.driver.liveToolCalls.Lock()
		_, exists := (*live)[string(call.ToolCallID)]
		unlock()
		update := schema.SessionUpdate{Kind: schema.SessionUpdateKindToolCall, ToolCall: &call}
		if exists {
			fields := &schema.ToolCallUpdate{ToolCallID: call.ToolCallID, RawOutput: call.RawOutput}
			if *call.Status == schema.ToolCallStatusFailed {
				fields.Status = call.Status
			}
			update = schema.SessionUpdate{Kind: schema.SessionUpdateKindToolCallUpdate, ToolCallUpdate: fields}
		}
		if err := s.driver.relayUpdate(update, string(s.sessionID)); err != nil {
			return err
		}
	}
	if readErr != nil {
		return s.codexOutputWarning(readErr)
	}
	return nil
}

// promptFinished is the PromptFinished event of a prompt the harness
// answered, with the warnings its answer calls for emitted first.
func (s *servedSession) promptFinished(requestID string, answer asyncResult[promptAnswer], askedToCompact bool, updatesBefore, bannersBefore uint64, loginFingerprint *string, accumulated **core.TokenUsage) (core.RuntimeEvent, error) {
	spec := s.spec
	harness := spec.Harness
	var usage *core.TokenUsage
	var diagnostic *core.TurnDiagnostic
	var diagnosticWords *l10n.Message
	var stopReason string
	if answer.err == nil {
		response := answer.value
		var usageMeta schema.Meta
		if response.Usage != nil {
			usageMeta = response.Usage.Meta
			converted := core.TokenUsageFromACP(harness, *response.Usage)
			usage = &converted
		}
		if harness == core.HarnessKindClaude && usage != nil {
			if err := attachProviderDetails(usage, response.Meta); err != nil {
				usage.Scope = core.UsageScopeUnspecified
				if err := s.emit(core.RuntimeWarningOf(
					l10n.Msg("Claude per-model usage could not be recorded; turn accounting is incomplete: %s", err.Error()),
				)); err != nil {
					return nil, err
				}
			}
		}
		if harness.IsMuse() && usage != nil {
			attached := MuseUsageAttachProviderDetails(*usage, usageMeta)
			usage = &attached
		}
		if s.opencodeWholeTurns && usage != nil {
			if err := OpencodeUsageNormalize(usage, usageMeta); err != nil {
				if err := s.emit(core.RuntimeWarningOf(
					l10n.Msg("OpenCode usage could not be reconciled; turn accounting is incomplete: %s", err.Error()),
				)); err != nil {
					return nil, err
				}
			}
		}
		if s.antigravityWholeTurns && usage != nil {
			if err := AntigravityUsageNormalize(usage, usageMeta); err != nil {
				if err := s.emit(core.RuntimeWarningOf(
					l10n.Msg("Antigravity usage could not be reconciled; turn accounting is incomplete: %s", err.Error()),
				)); err != nil {
					return nil, err
				}
			}
		}
		if harness == core.HarnessKindGrok {
			reported, err := s.grokUsage.Complete(s.ctx, response.Meta, usage)
			if err == nil {
				usage = reported
			} else if err := s.emit(core.RuntimeWarningOf(l10n.Msg("Grok usage report was not recorded: %s", err.Error()))); err != nil {
				return nil, err
			}
		}
		failure := core.SessionFailureFromMeta(response.Meta)
		if failure != nil && !failure.IsError() {
			failure = nil
		}
		stop := schema.StopReason(response.StopReason)
		switch {
		case failure != nil:
			// The bridge failed the turn; its stop reason says end_turn only
			// because ACP has no failed one.
			slog.Warn("prompt failed", "harness", harness.DisplayName(), "category", failure.Category, "title", failure.Title)
			failed := core.TurnDiagnosticFromSessionFailure(failure)
			reason, message := sessionFailureOutcome(&failed)
			if err := s.emit(core.RuntimeWarningOf(message)); err != nil {
				return nil, err
			}
			diagnostic = &failed
			stopReason = reason
		case askedToCompact && promptReturnedWithoutUpdates(stop, updatesBefore, s.agentOutputCount.get()) && bannersBefore == s.agentOutputCount.banners.Load():
			// The harness compacted without reporting it (agy sends nothing:
			// google-antigravity/antigravity-cli#1509), so say it happened.
			notice := l10n.Msg("Context compacted.")
			if err := s.emit(core.RuntimeEventNotice{Message: notice.English(), Words: &notice}); err != nil {
				return nil, err
			}
			stopReason = stopReasonDebug(stop)
		case !askedToCompact && promptReturnedWithoutUpdates(stop, updatesBefore, s.agentOutputCount.get()):
			// The harness called this a successful turn but produced nothing
			// at all, so reporting it as finished would tell the person and
			// every waiting script that work happened (#970). Fail the turn
			// under its own stop reason, and leave the session serving so the
			// prompt can be resent by hand.
			message := promptUnansweredMessage(harness)
			if err := s.emit(core.RuntimeWarningOf(message)); err != nil {
				return nil, err
			}
			code := core.PromptUnansweredStopReason
			diagnostic, diagnosticWords = &core.TurnDiagnostic{Message: message.English(), Code: &code}, &message
			stopReason = core.PromptUnansweredStopReason
		default:
			stopReason = stopReasonDebug(stop)
		}
	} else {
		s.grokUsage.Clear()
		rpc := acpRPCError(answer.err)
		// The raw error, JSON data and all, goes to the log; the
		// conversation gets one line.
		slog.Warn("prompt failed", "harness", harness.DisplayName(), "error", acpErrorText(rpc))
		failed := core.TurnDiagnosticFromACP(harness, rpc)
		reason, warning := promptErrorOutcome(harness, rpc, &failed, s.lastAgentMessage.text())
		diagnostic = &failed
		if warning != nil {
			if err := s.emit(core.RuntimeWarningOf(*warning)); err != nil {
				return nil, err
			}
		}
		stopReason = reason
	}
	mergeSegmentUsage(accumulated, usage)
	usage, *accumulated = *accumulated, nil
	if diagnostic != nil && core.TurnDiagnosticReportsAuthFailure(diagnostic) {
		diagnostic.LoginFingerprint = loginFingerprint
	}
	return core.RuntimeEventPromptFinished{
		RequestID:       requestID,
		StopReason:      stopReason,
		Usage:           usage,
		Diagnostic:      diagnostic,
		DiagnosticWords: diagnosticWords,
	}, nil
}

func shouldReplaceUnusedCodexThread(spec *LaunchSpec) bool {
	return spec.Harness == core.HarnessKindCodex &&
		spec.ResumeSession != nil &&
		spec.NativeSessionHistory == NativeSessionHistoryCreatedHereUnused &&
		!codexHasGoal(spec)
}

func codexHasGoal(spec *LaunchSpec) bool {
	if spec.Harness != core.HarnessKindCodex {
		return false
	}
	goal, unlock := spec.GoalRecovery.Lock()
	defer unlock()
	return goal.State.Snapshot != nil
}
