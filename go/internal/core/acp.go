// Port of mj-core/src/acp.rs.

// Normalized ACP data and controls shared by workers and control surfaces.

package core

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	acp "github.com/BrokkAi/acp-go"
	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/acp-go/schema"
	"github.com/BrokkAi/acp-go/schema/unstable"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/serdejson"
)

// PlanReviewIDPrefix is the identity prefix every normalized plan decision
// shares, whatever harness dialect produced it.
const PlanReviewIDPrefix = "plan-review-"

// PlanReviewMessagePrefix is the header NormalizedPlanReview puts in front of
// the harness's proposal text. Reading the proposal back out is the inverse,
// so both live here.
const PlanReviewMessagePrefix = "Review the agent's plan:\n\n"

const PlanReviewAction = "action"

const PlanReviewFeedback = "feedback"

// PromptAuthRequiredMarker is the marker Hel adds to the warning for a prompt
// the bridge failed with ACP's `auth_required`. The wire message is a bare
// "Authentication required", too generic for `credentials` to match on text
// alone, so the error code — not the bridge's wording — decides whether the
// credential heuristic fires.
const PromptAuthRequiredMarker = "ACP auth_required"

// PromptEmptyResponseMarker marks a successful ACP response that carried no
// session updates. Some bridges use this shape when their underlying turn
// failed, so completing it silently would leave a user line with no answer or
// explanation.
const PromptEmptyResponseMarker = "ACP prompt returned no session updates"

// SessionConfigRecoveryID is the identity of the one question Hel raises about
// a session's own stored configuration.
//
// It is constant because the projection dedupes pending elicitations by id:
// a restart before the operator answers replaces the question instead of
// stacking another copy of it.
const SessionConfigRecoveryID = "session-config-recovery"

func PlanReviewCarriesNativeFeedback(id string) bool {
	return GrokIsPlanReviewID(id)
}

// IsPlanReviewID reports whether this elicitation id belongs to one of Hel's
// normalized plan decisions.
func IsPlanReviewID(id string) bool {
	return strings.HasPrefix(id, PlanReviewIDPrefix)
}

// PlanReviewProposal returns the exact proposal text a normalized plan
// decision carries.
//
// Returns false for any other elicitation, and for a plan decision whose
// message was not built by NormalizedPlanReview.
func PlanReviewProposal(request *ElicitationRequest) (string, bool) {
	if !IsPlanReviewID(request.ID) {
		return "", false
	}
	return strings.CutPrefix(request.Message, PlanReviewMessagePrefix)
}

func PlanReviewKeepPlanning() ElicitationResponse {
	return ElicitationResponse{
		Action: ElicitationResponseAccept,
		Content: map[string]ElicitationValue{
			PlanReviewAction: ElicitationValueString("keep_planning"),
		},
	}
}

func NormalizedPlanReview(id string, value any) ElicitationRequest {
	var plan string
	var ok bool
	if _, isPermission := agentJSONGet(value, "toolCall"); isPermission {
		plan, ok = PermissionPlanText(value)
	} else {
		// Grok's native plan RPC carries the proposal directly in its params.
		for _, key := range []string{"plan", "plan_content", "planContent"} {
			if plan, ok = agentJSONString(value, key); ok {
				break
			}
		}
	}
	if !ok {
		plan = "The agent did not provide plan text in its review request."
	}
	str := func(s string) *string { return &s }
	maxLength := 16 * 1024
	return ElicitationRequest{
		ID:          id,
		Title:       str("Plan review"),
		Message:     PlanReviewMessagePrefix + plan,
		Description: str("Choose what Mjolnir should tell the planning harness."),
		Fields: []ElicitationField{
			{
				ID:          PlanReviewAction,
				Title:       "Decision",
				Description: str("Implement approves the plan; revise sends the feedback below."),
				Required:    true,
				Kind: ElicitationFieldKindSingleSelect{
					Options: []ElicitationOption{
						{Value: "implement", Title: "Implement", Description: str("Approve and continue with implementation")},
						{Value: "revise", Title: "Revise", Description: str("Keep planning and incorporate feedback")},
						{Value: "keep_planning", Title: "Keep planning", Description: str("Decline this plan without leaving plan mode")},
						{Value: "exit", Title: "Exit plan mode", Description: str("Abandon this review and return to normal mode")},
					},
					Default: str("keep_planning"),
				},
			},
			{
				ID:                 PlanReviewFeedback,
				Title:              "Revision feedback",
				Description:        str("Describe what the agent should change."),
				CustomAnswerFor:    str(PlanReviewAction),
				CustomAnswerOption: str("revise"),
				Kind:               ElicitationFieldKindText{MaxLength: &maxLength},
			},
		},
	}
}

// PermissionPlanText is the proposal a plan permission request carries in
// its declared wire field, `toolCall.rawInput.plan`. request is a decoded
// JSON value.
func PermissionPlanText(request any) (string, bool) {
	plan, _ := agentJSONPointer(request, "toolCall", "rawInput", "plan")
	text, ok := plan.(string)
	return text, ok
}

// agentJSONMembers lists the members of a decoded JSON object, in member
// order for a jsonvalue.Object and sorted key order for a Go map.
func agentJSONMembers(value any) ([]jsonvalue.Member, bool) {
	switch value := value.(type) {
	case jsonvalue.Object:
		return value, true
	case map[string]any:
		names := make([]string, 0, len(value))
		for name := range value {
			names = append(names, name)
		}
		slices.Sort(names)
		members := make([]jsonvalue.Member, 0, len(names))
		for _, name := range names {
			members = append(members, jsonvalue.Member{Key: name, Value: value[name]})
		}
		return members, true
	}
	return nil, false
}

// agentJSONGet reads one member of a decoded JSON object.
func agentJSONGet(value any, key string) (any, bool) {
	switch value := value.(type) {
	case jsonvalue.Object:
		return value.Get(key)
	case map[string]any:
		member, ok := value[key]
		return member, ok
	}
	return nil, false
}

// agentJSONString reads a string member of a decoded JSON object.
func agentJSONString(value any, key string) (string, bool) {
	member, _ := agentJSONGet(value, key)
	text, ok := member.(string)
	return text, ok
}

// agentJSONPointer follows a slash-separated path of object keys, as
// serde_json's Value::pointer does for object members.
func agentJSONPointer(value any, path ...string) (any, bool) {
	for _, key := range path {
		member, ok := agentJSONGet(value, key)
		if !ok {
			return nil, false
		}
		value = member
	}
	return value, true
}

// sessionConfigSelectChoices flattens a select's ungrouped or grouped
// options, in advertised order.
func sessionConfigSelectChoices(options schema.SessionConfigSelectOptions) []schema.SessionConfigSelectOption {
	switch options := options.(type) {
	case []schema.SessionConfigSelectOption:
		return options
	case []schema.SessionConfigSelectGroup:
		var flat []schema.SessionConfigSelectOption
		for _, group := range options {
			flat = append(flat, group.Options...)
		}
		return flat
	}
	return nil
}

// SessionConfigChoices returns every value the harness currently advertises
// for key, in advertised order and with option groups flattened.
//
// Empty when the harness advertises no such option or exposes it as something
// other than a select, which callers read as "not configurable".
func SessionConfigChoices(options []schema.SessionConfigOption, key string) []SessionConfigChoice {
	option := FindSessionConfigOption(options, key)
	if option == nil || option.Select == nil {
		return []SessionConfigChoice{}
	}
	choices := []SessionConfigChoice{}
	for _, choice := range sessionConfigSelectChoices(option.Select.Options) {
		var description *string
		if choice.Description != nil {
			copied := *choice.Description
			description = &copied
		}
		choices = append(choices, SessionConfigChoice{
			Value:       string(choice.Value),
			Name:        choice.Name,
			Description: description,
		})
	}
	return choices
}

// MissingConfigSelectorRefusal says what to report when the harness
// advertises no setting for key at all. The worker, the terminal and the web
// viewer say the same words, so the refusal a surface shows the moment it
// knows and the one the transcript records agree. Names the harness when it
// is known: "DSH does not offer a reasoning effort setting".
func MissingConfigSelectorRefusal(harness *HarnessKind, key string) error {
	subject := l10n.Msg("This agent")
	if harness != nil {
		subject = l10n.Msg("%s", harness.DisplayName())
	}
	if key == "effort" {
		return l10n.NewError("%s does not offer a reasoning effort setting", subject)
	}
	if key != "" && strings.ContainsRune("aeiou", rune(key[0])) {
		return l10n.NewError("%s does not offer an %s setting", subject, key)
	}
	return l10n.NewError("%s does not offer a %s setting", subject, key)
}

// BridgeStderrContext heads the context a failed bridge's stderr tail is
// attached as. The tail is raw harness output, for diagnostics only: nothing
// a client receives carries it.
const BridgeStderrContext = "ACP bridge stderr:"

// EffortOptionIDs are the option ids harnesses use for the effort selector
// when they publish no thought-level category. The canonical key is `effort`.
var EffortOptionIDs = [2]string{"effort", "reasoning_effort"}

func FindSessionConfigOption(options []schema.SessionConfigOption, key string) *schema.SessionConfigOption {
	find := func(matches func(option *schema.SessionConfigOption) bool) *schema.SessionConfigOption {
		for index := range options {
			if matches(&options[index]) {
				return &options[index]
			}
		}
		return nil
	}
	hasCategory := func(option *schema.SessionConfigOption, category schema.SessionConfigOptionCategory) bool {
		return option.Category != nil && *option.Category == category
	}
	isEffortID := func(option *schema.SessionConfigOption) bool {
		return slices.Contains(EffortOptionIDs[:], string(option.ID))
	}
	if option := find(func(option *schema.SessionConfigOption) bool { return string(option.ID) == key }); option != nil {
		return option
	}
	switch key {
	case "model":
		return find(func(option *schema.SessionConfigOption) bool {
			return hasCategory(option, schema.SessionConfigOptionCategoryModel) && !isEffortID(option)
		})
	case "effort":
		if option := find(func(option *schema.SessionConfigOption) bool {
			return hasCategory(option, schema.SessionConfigOptionCategoryThoughtLevel)
		}); option != nil {
			return option
		}
		return find(isEffortID)
	case "mode":
		return find(func(option *schema.SessionConfigOption) bool {
			// Codex's collaboration selector is independent of session/set_mode.
			return option.ID != "collaboration_mode" && hasCategory(option, schema.SessionConfigOptionCategoryMode)
		})
	}
	return nil
}

// ExecutionModeOption returns the config option that offers desired: selector
// when the bridge lists it there, otherwise the bridge's Mode selector.
func ExecutionModeOption(configOptions []schema.SessionConfigOption, selector *string, desired string) *schema.SessionConfigOption {
	if selector != nil {
		for index := range configOptions {
			option := &configOptions[index]
			if string(option.ID) == *selector && SelectContains(option, desired) {
				return option
			}
		}
	}
	for index := range configOptions {
		option := &configOptions[index]
		if option.Category != nil && *option.Category == schema.SessionConfigOptionCategoryMode &&
			SelectContains(option, desired) {
			return option
		}
	}
	return nil
}

// SelectContains reports whether the option is a select offering desired.
// The Rust signature takes the option's SessionConfigKind; acp-go keeps the
// kind on the option itself.
func SelectContains(option *schema.SessionConfigOption, desired string) bool {
	if option == nil || option.Select == nil {
		return false
	}
	return slices.ContainsFunc(sessionConfigSelectChoices(option.Select.Options), func(choice schema.SessionConfigSelectOption) bool {
		return string(choice.Value) == desired
	})
}

// SessionUpdateIsSessionState reports current session state, independent of
// replayed conversation history. Unknown future variants are history until
// explicitly classified otherwise. Usage is also history: replaying it could
// double-count an old turn.
func SessionUpdateIsSessionState(update *schema.SessionUpdate) bool {
	return update.AvailableCommandsUpdate != nil ||
		update.ConfigOptionUpdate != nil ||
		update.CurrentModeUpdate != nil ||
		update.SessionInfoUpdate != nil
}

// PromptUnansweredStopReason is the stop reason recorded for a turn the
// harness ended without answering.
//
// A reason of its own, like `harness_inactive` for a stalled turn, so
// `mj wait`, the session summary, the chat and the recorded events all name
// what happened and automation can tell this apart from any other error. Any
// stop reason that is not a known completion already classifies as an error
// (ClassifyPromptCompletion), so nothing has to learn this string to keep
// working.
const PromptUnansweredStopReason = "prompt_unanswered"

// AwaitingInputStopReason: the classifier inferred a user handoff while the
// harness still held its prompt open.
const AwaitingInputStopReason = "awaiting_input"

// InferredFinishedStopReason: the classifier inferred that a silent turn
// finished while the harness held it open.
const InferredFinishedStopReason = "inferred_finished"

// compactionBanners is the progress text an ACP bridge streams while it
// compacts a session's context, verbatim from the bridges Mjolnir pins.
//
// `@agentclientprotocol/claude-agent-acp` emits these as ordinary assistant
// text (`dist/acp-agent.js`, the `status` handler keyed on `compacting` and
// `compact_result`), so they are indistinguishable from an answer unless they
// are named. Compaction is not in the ACP schema this build compiles against,
// which is why there is nothing better to match on. See issue #970.
var compactionBanners = []string{
	"compacting...",
	"compacting completed.",
	"compacting failed",
}

// SessionUpdateIsCompactionBanner reports whether this update is a bridge's
// own compaction progress text rather than anything the agent produced by
// working.
//
// A turn carrying only these compacted the context; it did not act on the
// prompt. Recognizing them is what lets Mjolnir see a prompt that was
// swallowed during compaction, which is the loss reported in #970.
func SessionUpdateIsCompactionBanner(update *schema.SessionUpdate) bool {
	chunk := update.AgentMessageChunk
	if chunk == nil {
		chunk = update.AgentThoughtChunk
	}
	if chunk == nil || chunk.Content.Text == nil {
		return false
	}
	text := strings.ToLower(strings.TrimSpace(chunk.Content.Text.Text))
	for _, banner := range compactionBanners {
		if strings.HasPrefix(text, banner) {
			return true
		}
	}
	return false
}

// ToolCallIsContextCompaction is whether this tool call is the adapter's
// record of a context compaction. Claude's AIR bridge marks it with
// `_meta.jetbrains.air.contextCompaction`; the Codex bridge and Muse put
// `contextCompaction` directly in `_meta`.
func ToolCallIsContextCompaction(call *unstable.ToolCall) bool {
	if _, direct := call.Meta.Get("contextCompaction"); direct {
		return true
	}
	jetbrains, ok := call.Meta.Get("jetbrains")
	if !ok {
		return false
	}
	jetbrainsObject, ok := jetbrains.(jsonvalue.Object)
	if !ok {
		return false
	}
	air, ok := jetbrainsObject.Get("air")
	if !ok {
		return false
	}
	airObject, ok := air.(jsonvalue.Object)
	if !ok {
		return false
	}
	_, compaction := airObject.Get("contextCompaction")
	return compaction
}

// ContextCommand says whether this prompt is Mjolnir forwarding a request to
// clear or compact the context.
//
// A turn that answers this prompt with nothing but compaction banners did
// exactly what was asked, so it must not be reported as unanswered. Only
// Mjolnir's own outgoing text is inspected, never the harness's.
type ContextCommand int

const (
	ContextCommandClear ContextCommand = iota
	ContextCommandCompact
)

// ContextCommandOf interprets only the user's first block, before attaching
// background context. (Rust: `context_command`; the name is taken by the type.)
func ContextCommandOf(prompt []schema.ContentBlock) (ContextCommand, string, bool) {
	if len(prompt) == 0 || prompt[0].Text == nil {
		return 0, "", false
	}
	return ContextCommandText(prompt[0].Text.Text)
}

func ContextCommandText(text string) (ContextCommand, string, bool) {
	text, ok := strings.CutPrefix(strings.TrimSpace(text), "/")
	if !ok {
		return 0, "", false
	}
	name, args := text, ""
	if index := strings.IndexFunc(text, unicode.IsSpace); index >= 0 {
		_, width := utf8.DecodeRuneInString(text[index:])
		name, args = text[:index], text[index+width:]
	}
	var command ContextCommand
	switch {
	case strings.EqualFold(name, "clear") && agentIsASCII(name):
		command = ContextCommandClear
	case strings.EqualFold(name, "compact") && agentIsASCII(name):
		command = ContextCommandCompact
	default:
		return 0, "", false
	}
	return command, strings.TrimSpace(args), true
}

// agentIsASCII reports whether text is plain ASCII, so strings.EqualFold matches
// only as Rust's eq_ignore_ascii_case does.
func agentIsASCII(text string) bool {
	for index := 0; index < len(text); index++ {
		if text[index] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

func PromptRequestsCompaction(prompt []schema.ContentBlock) bool {
	command, _, ok := ContextCommandOf(prompt)
	return ok && command == ContextCommandCompact
}

// PromptIsSlashCommand reports whether the prompt is a harness slash command
// such as `/review` rather than a message. The command name is one word of
// letters, digits, `_`, `-` or `:`, so a prompt that opens with a path like
// `/home/me/file` is a message.
func PromptIsSlashCommand(prompt []schema.ContentBlock) bool {
	if len(prompt) == 0 || prompt[0].Text == nil {
		return false
	}
	rest, ok := strings.CutPrefix(strings.TrimLeftFunc(prompt[0].Text.Text, unicode.IsSpace), "/")
	if !ok {
		return false
	}
	name := rest
	if index := strings.IndexFunc(rest, unicode.IsSpace); index >= 0 {
		name = rest[:index]
	}
	if name == "" {
		return false
	}
	for _, c := range name {
		if !(c < utf8.RuneSelf && (c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9')) &&
			c != '_' && c != '-' && c != ':' {
			return false
		}
	}
	return true
}

// SteeringTextContext returns prompt text that can be represented faithfully
// as one plain text context block at a harness tool boundary.
func SteeringTextContext(prompt []schema.ContentBlock) (string, bool) {
	if len(prompt) != 1 || prompt[0].Text == nil {
		return "", false
	}
	if _, _, isContext := ContextCommandOf(prompt); PromptIsSlashCommand(prompt) || isContext {
		return "", false
	}
	return prompt[0].Text.Text, true
}

// SessionUpdateIsAgentOutput reports whether this update is the agent doing
// the work a prompt asked for.
//
// This is how Mjolnir tells "the harness answered" from "the harness ended
// the turn without acting on the prompt" (#970). Answering is deliberately
// defined widely: a turn that only ran tools, edited files or executed
// commands and never wrote a word has answered. Only traffic that arrives
// without the agent having done anything is excluded — command catalogues,
// mode and configuration announcements, session metadata, and usage
// accounting, all of which a harness emits on its own schedule.
//
// An unrecognized future variant counts as output. SessionUpdate is
// non-exhaustive, and reporting an answered turn as unanswered because this
// build is older than the harness would be worse than missing a swallow.
func SessionUpdateIsAgentOutput(update *schema.SessionUpdate) bool {
	return !SessionUpdateIsSessionState(update) &&
		update.UsageUpdate == nil &&
		!SessionUpdateIsCompactionBanner(update)
}

// CodexMissingThreadMessage is the stable part of Codex's refusal to resume a
// thread it never wrote to disk. Codex defers a thread's rollout file until
// the first user message, so a thread that was created and never prompted
// does not exist to resume. codex-acp wraps the message, and it reaches
// Mjolnir looking like
// `Internal error: {"details": "no rollout found for thread id 0199…"}`, so
// the substring is what can be matched.
const CodexMissingThreadMessage = "no rollout found for thread id"

// CodexThreadNotFoundMessage: newer codex-acp builds report the same
// never-written thread as `thread not found: <thread id>`. It names the
// thread, so it only counts for the thread being resumed.
const CodexThreadNotFoundMessage = "thread not found: "

// ErrorReportsMissingNativeSession reports whether a failed `session/resume`
// or `session/load` says the harness has no such native session. Only
// harnesses that defer writing a session to disk until its first user message
// can report a session Mjolnir believes it created; every other harness
// answers false, so its reload failure keeps failing loudly. If a harness
// changes its answer, this stops matching and the resume fails loudly again;
// it can never degrade into silently replacing a native session that still
// exists.
func ErrorReportsMissingNativeSession(harness HarnessKind, nativeSessionID string, err error) bool {
	switch harness {
	case HarnessKindCodex:
		text := agentErrorChainText(err)
		return strings.Contains(text, CodexMissingThreadMessage) ||
			strings.Contains(text, CodexThreadNotFoundMessage+nativeSessionID)
	case HarnessKindClaude:
		// Claude Code writes a session's transcript at the first prompt, so a
		// session that was opened and never prompted does not exist to resume.
		// `@agentclientprotocol/claude-agent-acp` answers the ACP "resource not
		// found" error naming the session in its data: `sessionId` from 0.99,
		// `uri` before. Requiring the session being resumed means an unrelated
		// missing resource can never be read as a missing session.
		for _, cause := range agentErrorChain(err) {
			rpc, ok := cause.(*acp.RPCError)
			if !ok || rpc.Code != acp.ErrorCodeResourceNotFound || len(rpc.Data) == 0 {
				continue
			}
			var data map[string]any
			if json.Unmarshal(rpc.Data, &data) != nil {
				continue
			}
			for _, key := range []string{"sessionId", "uri"} {
				if named, ok := data[key].(string); ok && named == nativeSessionID {
					return true
				}
			}
		}
		return false
	case HarnessKindKimi, HarnessKindGrok, HarnessKindMuse, HarnessKindMuseNative,
		HarnessKindOpenCode, HarnessKindDsh, HarnessKindAntigravity, HarnessKindMcode,
		HarnessKindCopilot, HarnessKindVibe, HarnessKindRiver:
		// dsh-acp and Copilot CLI write a session's record at `session/new`,
		// before its first prompt, so a missing one is a real failure.
		return false
	}
	panic(fmt.Sprintf("unclassified harness %v", harness))
}

// agentErrorChain lists err and every error it wraps, depth first, as
// anyhow's chain() walks the sources of an error.
func agentErrorChain(err error) []error {
	var chain []error
	var walk func(err error)
	walk = func(err error) {
		if err == nil {
			return
		}
		chain = append(chain, err)
		switch wrapped := err.(type) {
		case interface{ Unwrap() error }:
			walk(wrapped.Unwrap())
		case interface{ Unwrap() []error }:
			for _, inner := range wrapped.Unwrap() {
				walk(inner)
			}
		}
	}
	walk(err)
	return chain
}

// agentErrorChainText renders err as anyhow's `{:#}` does, including the data
// of an ACP error in the chain, which the Rust ACP error's Display carries
// and acp-go's does not.
func agentErrorChainText(err error) string {
	text := err.Error()
	var rpc *acp.RPCError
	if errors.As(err, &rpc) && len(rpc.Data) > 0 {
		text += ": " + string(rpc.Data)
	}
	return text
}

// AcceptedSessionConfig: only model and reasoning effort survive a bridge
// replacement. Restoring plan/permission modes here could override the
// current execution policy.
type AcceptedSessionConfig struct {
	Model  *string
	Effort *string
}

// EffectiveSessionConfig is the effective model and effort in a live
// operational snapshot.
type EffectiveSessionConfig struct {
	Model  *string
	Effort *string
}

// ClaudeBackgroundTask is a historical raw SDK task record, retained for old
// RuntimeEvent payloads.
type ClaudeBackgroundTask struct {
	TaskID      string `json:"task_id"`
	Description string `json:"description"`
}

// AirTaskUpdate is a change in the adapter-owned AIR background task
// inventory. Externally tagged on the wire: {"TurnSpawned": {...}}.
//
//sumtype:decl
type AirTaskUpdate interface {
	isAirTaskUpdate()
}

type AirTaskUpdateTurnSpawned struct {
	TaskID   string `json:"task_id"`
	Replayed bool   `json:"replayed"`
}

type AirTaskUpdateSpawned struct {
	TaskID      string `json:"task_id"`
	Description string `json:"description"`
	CanStop     bool   `json:"can_stop"`
}

type AirTaskUpdateChanged struct {
	TaskID      string  `json:"task_id"`
	Description *string `json:"description"`
	CanStop     *bool   `json:"can_stop"`
}

type AirTaskUpdateFinished struct {
	TaskID  string `json:"task_id"`
	Settled bool   `json:"settled"`
	Failed  bool   `json:"failed"`
}

func (AirTaskUpdateTurnSpawned) isAirTaskUpdate() {}
func (AirTaskUpdateSpawned) isAirTaskUpdate()     {}
func (AirTaskUpdateChanged) isAirTaskUpdate()     {}
func (AirTaskUpdateFinished) isAirTaskUpdate()    {}

func (v AirTaskUpdateTurnSpawned) MarshalJSON() ([]byte, error) {
	type body AirTaskUpdateTurnSpawned
	return agentExternalJSON("TurnSpawned", body(v))
}

func (v AirTaskUpdateSpawned) MarshalJSON() ([]byte, error) {
	type body AirTaskUpdateSpawned
	return agentExternalJSON("Spawned", body(v))
}

func (v AirTaskUpdateChanged) MarshalJSON() ([]byte, error) {
	type body AirTaskUpdateChanged
	return agentExternalJSON("Changed", body(v))
}

func (v AirTaskUpdateFinished) MarshalJSON() ([]byte, error) {
	type body AirTaskUpdateFinished
	return agentExternalJSON("Finished", body(v))
}

// UnmarshalAirTaskUpdate decodes an externally tagged AirTaskUpdate.
func UnmarshalAirTaskUpdate(data []byte) (AirTaskUpdate, error) {
	name, body, err := agentExternalVariant(data)
	if err != nil {
		return nil, err
	}
	switch name {
	case "TurnSpawned":
		return agentDecodeInto[AirTaskUpdateTurnSpawned, AirTaskUpdate](body)
	case "Spawned":
		return agentDecodeInto[AirTaskUpdateSpawned, AirTaskUpdate](body)
	case "Changed":
		return agentDecodeInto[AirTaskUpdateChanged, AirTaskUpdate](body)
	case "Finished":
		return agentDecodeInto[AirTaskUpdateFinished, AirTaskUpdate](body)
	}
	return nil, fmt.Errorf("unknown variant `%s`, expected one of `TurnSpawned`, `Spawned`, `Changed`, `Finished`", name)
}

// RuntimeEvent is internally tagged on the wire by "type" in snake_case.
//
//sumtype:decl
type RuntimeEvent interface {
	isRuntimeEvent()
}

// RuntimeEventBridgeRetired is a worker-local lifetime message, never a
// persisted adapter event (serde skip: it neither encodes nor decodes).
type RuntimeEventBridgeRetired struct {
	TerminalConnectionID string
}

// NativeGoalResumeAck is the one-shot acknowledgement the worker event
// dispatcher fires after RuntimeEventNativeGoalResumeSent has been recorded
// on the relay in FIFO order behind all preceding observations. Copies share
// it (Rust clones an Arc); the zero value acknowledges nothing.
type NativeGoalResumeAck struct {
	sender *nativeGoalResumeAckSender
}

type nativeGoalResumeAckSender struct {
	mu   sync.Mutex
	sent chan struct{}
}

// NewNativeGoalResumeAckPair is NativeGoalResumeAck::new_pair: the
// acknowledgement and the channel that is closed once it fires.
func NewNativeGoalResumeAckPair() (NativeGoalResumeAck, <-chan struct{}) {
	sent := make(chan struct{})
	return NativeGoalResumeAck{sender: &nativeGoalResumeAckSender{sent: sent}}, sent
}

// Acknowledge fires the acknowledgement; only the first call has an effect.
func (a NativeGoalResumeAck) Acknowledge() {
	if a.sender == nil {
		return
	}
	a.sender.mu.Lock()
	defer a.sender.mu.Unlock()
	if a.sender.sent != nil {
		close(a.sender.sent)
		a.sender.sent = nil
	}
}

// String is the Debug impl.
func (NativeGoalResumeAck) String() string { return "NativeGoalResumeAck(..)" } //l10n:ignore debug form for logs and test failures

// RuntimeEventNativeGoalResumeSent is ordered on the worker FIFO before
// `_session/goal` is sent, and acknowledged only after the relay has
// recorded the reservation. It is worker-local (serde skip): it neither
// encodes nor decodes.
type RuntimeEventNativeGoalResumeSent struct {
	ResumeID uint64
	Goal     *GoalSnapshot
	Applied  NativeGoalResumeAck
}

type RuntimeEventNativeGoalResumeRejected struct {
	ResumeID uint64 `json:"resume_id"`
}

type RuntimeEventNativeAgent struct {
	Event NativeAgentEvent `json:"event"`
}

// UnmarshalJSON reads the variant's fields; Event is a sealed interface
// decoded by UnmarshalNativeAgentEvent.
func (v *RuntimeEventNativeAgent) UnmarshalJSON(data []byte) error {
	var wire struct {
		Event json.RawMessage `json:"event"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	if wire.Event == nil {
		return fmt.Errorf("missing field `event`")
	}
	event, err := UnmarshalNativeAgentEvent(wire.Event)
	if err != nil {
		return err
	}
	v.Event = event
	return nil
}

type RuntimeEventConnected struct {
	AgentName         *string                   `json:"agent_name"`
	AgentVersion      *string                   `json:"agent_version"`
	ProtocolVersion   *schema.ProtocolVersion   `json:"protocol_version,omitempty"`
	Capabilities      *schema.AgentCapabilities `json:"capabilities,omitempty"`
	AgentInfo         *schema.Implementation    `json:"agent_info,omitempty"`
	SteeringSupported *bool                     `json:"steering_supported,omitempty"`
	// ParkToolBlocker is why the agent of this launch cannot call the park
	// tool, or not without a person's approval; "" when it can. Only the
	// worker that opened the session reads it.
	ParkToolBlocker *string `json:"-"`
}

type RuntimeEventContextClearing struct {
	RequestID string `json:"request_id"`
}

type RuntimeEventContextCleared struct {
	RequestID       string  `json:"request_id"`
	NativeSessionID string  `json:"native_session_id"`
	Memory          *string `json:"memory"`
}

type RuntimeEventSessionStarted struct {
	NativeSessionID string  `json:"native_session_id"`
	Resumed         bool    `json:"resumed"`
	ExecutionMode   *string `json:"execution_mode,omitempty"`
	// NativeContinuityLost: this session opened fresh because the recorded
	// native session could not be reloaded and the harness keeps no native
	// state a checkpoint could restore. Older workers omit it.
	NativeContinuityLost bool `json:"native_continuity_lost"`
	// ReplacedUnusedNativeSessionID is the recorded native session this one
	// replaced because the harness had no record of it and this session
	// never used it.
	ReplacedUnusedNativeSessionID *string `json:"replaced_unused_native_session_id,omitempty"`
	// Plan is the outcome of restoring Plan, local to the worker.
	Plan PlanRequirement `json:"-"`
	// WorkLeftOpen is what the harness's own journal showed unfinished just
	// before this harness process started, so an earlier process owned it. It
	// is the worker's own value and never serialized.
	WorkLeftOpen any `json:"-"`
}

type RuntimeEventSessionConfigured struct {
	ConfigOptions []schema.SessionConfigOption `json:"config_options"`
}

// RuntimeEventNativeSessionUsed: the native thread now holds something only
// it can replay: the agent sent conversation content, or a prompt was
// transmitted to it. The worker persists this so a later restart never treats
// the thread as an empty one it may replace. Emitted once per bridge life, on
// the change.
type RuntimeEventNativeSessionUsed struct{}

type RuntimeEventSessionModesConfigured struct {
	Modes *schema.SessionModeState `json:"modes"`
}

type RuntimeEventSessionUpdate struct {
	Update json.RawMessage `json:"update"`
}

// RuntimeEventClaudeBackgroundTasksChanged is a historical runtime payload;
// retained only for transcript decoding.
type RuntimeEventClaudeBackgroundTasksChanged struct {
	Tasks []ClaudeBackgroundTask `json:"tasks"`
}

// RuntimeEventClaudeAsyncTaskControlChanged is a historical runtime payload;
// retained only for transcript decoding.
type RuntimeEventClaudeAsyncTaskControlChanged struct {
	TaskID  string `json:"task_id"`
	CanStop bool   `json:"can_stop"`
	// AutonomousTurn: claude-agent-acp 0.97.0 publishes autonomous model
	// cycles through the async task API; these are not background work or a
	// pending task turn.
	AutonomousTurn bool `json:"autonomous_turn"`
	// Replayed: the edge arrived before live history was enabled.
	Replayed bool `json:"replayed"`
	// Settled: an ordinary task completed or failed, so Claude Code will
	// follow it with a task-notification turn. A stopped task gets no turn.
	Settled bool `json:"settled"`
}

type RuntimeEventAirTaskChanged struct {
	SessionID string        `json:"session_id"`
	Update    AirTaskUpdate `json:"update"`
}

func (v *RuntimeEventAirTaskChanged) UnmarshalJSON(data []byte) error {
	var raw struct {
		SessionID string          `json:"session_id"`
		Update    json.RawMessage `json:"update"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	update, err := UnmarshalAirTaskUpdate(raw.Update)
	if err != nil {
		return err
	}
	*v = RuntimeEventAirTaskChanged{SessionID: raw.SessionID, Update: update}
	return nil
}

// RuntimeEventClaudeTurnResult: Claude Code reported the end of one model
// cycle. It travels on the same ordered stream as SessionUpdate, so
// everything the adapter sent before the result is recorded before it. The
// result's fields sit beside the tag.
type RuntimeEventClaudeTurnResult struct {
	ClaudeTurnResult
}

type RuntimeEventElicitationRequested struct {
	Request ElicitationRequest `json:"request"`
	// Words is the request's texts in pieces, when Mjolnir asks it itself.
	Words *ElicitationWords `json:"words,omitempty"`
	// DelegatedToParent: the form went to the parent agent and its ACP
	// request was answered cancel as it was shown, so the relay records it
	// shown and closed in one step. Worker-local; never serialized.
	DelegatedToParent bool `json:"-"`
}

type RuntimeEventGuardianReviewed struct {
	Review PriorGuardianReview `json:"review"`
}

type RuntimeEventElicitationResolved struct {
	ElicitationID string  `json:"elicitation_id"`
	Action        string  `json:"action"`
	Reply         *string `json:"reply,omitempty"`
	// Words is Reply in pieces, when it says something of ours.
	Words *l10n.Message `json:"words,omitempty"`
	// Answers is the person's submitted values; nil is none, as Rust's
	// Option.
	Answers            *[]TrustedUserAnswerField `json:"answers,omitempty"`
	PermissionDecision *ManualPermissionDecision `json:"permission_decision,omitempty"`
}

type RuntimeEventPromptFinished struct {
	Diagnostic *TurnDiagnostic `json:"diagnostic,omitempty"`
	// DiagnosticWords is the diagnostic's message in pieces, when it is a
	// sentence of ours and not the provider's.
	DiagnosticWords *l10n.Message `json:"diagnostic_words,omitempty"`
	RequestID       string        `json:"request_id,omitempty"`
	StopReason      string        `json:"stop_reason"`
	Usage           *TokenUsage   `json:"usage,omitempty"`
}

type RuntimeEventNotice struct {
	Message string        `json:"message"`
	Words   *l10n.Message `json:"words,omitempty"`
}

type RuntimeEventSessionFault struct {
	Message string `json:"message"`
	// Worker-local verdict from the original OS error, before rendering.
	NativeNoSpace *bool `json:"-"`
}

type RuntimeEventWarning struct {
	Message string `json:"message"`
	// Words is Message in pieces, for a reader to word in its own language;
	// nil for a diagnostic that stays English.
	Words *l10n.Message `json:"words,omitempty"`
}

// RuntimeWarningOf is the warning words says: its English text, and the words
// each reader words it from.
func RuntimeWarningOf(words l10n.Message) RuntimeEventWarning {
	return RuntimeEventWarning{Message: words.English(), Words: &words}
}

// RuntimeEventTerminalStarted is a terminal's ordered fallback card, queued
// before process spawn. The worker records an interim tool call so agents
// that omit the ACP association do not strand its eventual result as a
// standalone transcript item.
type RuntimeEventTerminalStarted struct {
	TerminalID  string `json:"terminal_id"`
	Command     string `json:"command"`
	StartedAtMs int64  `json:"started_at_ms"`
}

// RuntimeEventTerminalStartFailed: spawn failed after its ordered start
// marker; release the inventory only when the owner applies this event, after
// writing the failed card.
type RuntimeEventTerminalStartFailed struct {
	TerminalID string `json:"terminal_id"`
}

// RuntimeEventTerminalClosed: a client-run terminal was reaped. Exactly one
// of these is emitted per terminal, by the supervisor that waits on the
// child, so kill and release flow through the same report.
type RuntimeEventTerminalClosed struct {
	TerminalID string  `json:"terminal_id"`
	Output     string  `json:"output"`
	Truncated  bool    `json:"truncated"`
	ExitCode   *uint32 `json:"exit_code,omitempty"`
	Signal     *string `json:"signal,omitempty"`
}

type RuntimeEventUserShellOutput struct {
	RequestID       string `json:"request_id"`
	Command         string `json:"command"`
	Stdout          string `json:"stdout"`
	Stderr          string `json:"stderr"`
	StdoutTruncated bool   `json:"stdout_truncated"`
	StderrTruncated bool   `json:"stderr_truncated"`
}

type RuntimeEventUserShellFinished struct {
	RequestID string          `json:"request_id"`
	Result    UserShellResult `json:"result"`
}

type RuntimeEventConfigApplied struct {
	RequestID string `json:"request_id,omitempty"`
	Key       string `json:"key"`
	Value     string `json:"value"`
	// ConfigOptions is the complete configuration returned by ACP for this
	// change. Keep it in the same runtime event as command completion so the
	// relay cannot publish a checkpoint between the two durable observations.
	ConfigOptions []schema.SessionConfigOption `json:"config_options"`
}

type RuntimeEventGoalControlApplied struct {
	RequestID string `json:"request_id"`
}

type RuntimeEventSessionModeApplied struct {
	RequestID     string                       `json:"request_id,omitempty"`
	ModeID        string                       `json:"mode_id"`
	ConfigOptions []schema.SessionConfigOption `json:"config_options"`
	Modes         *schema.SessionModeState     `json:"modes,omitempty"`
}

type RuntimeEventCommandRejected struct {
	// Plan carries the local refusal decision to the worker's relay.
	Plan      PlanRequirement `json:"-"`
	Reason    OutcomeReason   `json:"reason"`
	RequestID string          `json:"request_id"`
	Message   string          `json:"message"`
	Words     *l10n.Message   `json:"words,omitempty"`
}

// RuntimeRejectionOf preserves words only for the entire rejection.
func RuntimeRejectionOf(reason OutcomeReason, id string, err error) RuntimeEventCommandRejected {
	event := RuntimeEventCommandRejected{Reason: reason, RequestID: id, Message: err.Error()}
	var worded l10n.Worded
	if errors.As(err, &worded) {
		if words := worded.Words(); words.English() == event.Message {
			event.Words = &words
		}
	}
	return event
}

type RuntimeEventCommandInterrupted struct {
	Reason    OutcomeReason `json:"reason"`
	RequestID string        `json:"request_id"`
	Message   string        `json:"message"`
	// Words is Message in pieces, for a reader to word in its own language;
	// nil for one that is only an error's text.
	Words *l10n.Message `json:"words,omitempty"`
}

// RuntimeInterruptionOf is the interruption words says: its English text, and
// the words each reader words it from.
func RuntimeInterruptionOf(requestID string, reason OutcomeReason, words l10n.Message) RuntimeEventCommandInterrupted {
	return RuntimeEventCommandInterrupted{RequestID: requestID, Reason: reason, Message: words.English(), Words: &words}
}

type RuntimeEventCancelApplied struct {
	RequestID string `json:"request_id"`
}

type RuntimeEventSteeringUnconfirmed struct {
	RequestID string `json:"request_id"`
	Message   string `json:"message"`
}

type RuntimeEventSteerApplied struct {
	RequestID       string `json:"request_id"`
	QueuedCommandID string `json:"queued_command_id"`
}

// RuntimeEventSteerReturned: the bridge had no running turn for the steer and
// returned its prompt.
type RuntimeEventSteerReturned struct {
	RequestID       string `json:"request_id"`
	QueuedCommandID string `json:"queued_command_id"`
}

// RuntimeEventMailboxSteerApplied: mid-turn mailbox events leased for direct
// ACP steering were injected into ActivePromptID.
type RuntimeEventMailboxSteerApplied struct {
	LeaseID        string `json:"lease_id"`
	ActivePromptID string `json:"active_prompt_id"`
}

// RuntimeEventMailboxSteerReleased: a leased mid-turn mailbox steer was not
// confirmed (no running turn, refusal, timeout, or RPC error); the events stay
// pending for later delivery and retries on ActivePromptID are suppressed.
type RuntimeEventMailboxSteerReleased struct {
	LeaseID        string `json:"lease_id"`
	ActivePromptID string `json:"active_prompt_id,omitempty"`
}

type RuntimeEventCloseApplied struct {
	RequestID string `json:"request_id"`
}

// RuntimeEventHarnessRestarting: the ACP child died or the protocol broke
// after a session was open. The coordinator interrupts in-flight commands;
// the runtime reloads the native session on a new bridge instead of stopping
// the worker.
//
// Rust's RuntimeEventWithReload<Reload> makes the reload a type parameter
// (unit in mj-core, the worker's HarnessReload in mj-worker); here it is a
// value only the worker sets and reads.
type RuntimeEventHarnessRestarting struct {
	Message string `json:"message"`
	// Words is Message in pieces, as RuntimeEventWarning keeps it.
	Words *l10n.Message `json:"words,omitempty"`
	// Reload is the worker-local transition, acknowledged before the
	// replacement spawns; never serialized (serde skip).
	Reload any `json:"-"`
}

type RuntimeEventStopped struct{}

func (RuntimeEventBridgeRetired) isRuntimeEvent()                 {}
func (RuntimeEventNativeGoalResumeSent) isRuntimeEvent()          {}
func (RuntimeEventNativeGoalResumeRejected) isRuntimeEvent()      {}
func (RuntimeEventNativeAgent) isRuntimeEvent()                   {}
func (RuntimeEventConnected) isRuntimeEvent()                     {}
func (RuntimeEventContextClearing) isRuntimeEvent()               {}
func (RuntimeEventContextCleared) isRuntimeEvent()                {}
func (RuntimeEventSessionStarted) isRuntimeEvent()                {}
func (RuntimeEventSessionConfigured) isRuntimeEvent()             {}
func (RuntimeEventNativeSessionUsed) isRuntimeEvent()             {}
func (RuntimeEventSessionModesConfigured) isRuntimeEvent()        {}
func (RuntimeEventSessionUpdate) isRuntimeEvent()                 {}
func (RuntimeEventClaudeBackgroundTasksChanged) isRuntimeEvent()  {}
func (RuntimeEventClaudeAsyncTaskControlChanged) isRuntimeEvent() {}
func (RuntimeEventAirTaskChanged) isRuntimeEvent()                {}
func (RuntimeEventClaudeTurnResult) isRuntimeEvent()              {}
func (RuntimeEventElicitationRequested) isRuntimeEvent()          {}
func (RuntimeEventGuardianReviewed) isRuntimeEvent()              {}
func (RuntimeEventElicitationResolved) isRuntimeEvent()           {}
func (RuntimeEventPromptFinished) isRuntimeEvent()                {}
func (RuntimeEventNotice) isRuntimeEvent()                        {}
func (RuntimeEventSessionFault) isRuntimeEvent()                  {}
func (RuntimeEventWarning) isRuntimeEvent()                       {}
func (RuntimeEventTerminalStarted) isRuntimeEvent()               {}
func (RuntimeEventTerminalStartFailed) isRuntimeEvent()           {}
func (RuntimeEventTerminalClosed) isRuntimeEvent()                {}
func (RuntimeEventUserShellOutput) isRuntimeEvent()               {}
func (RuntimeEventUserShellFinished) isRuntimeEvent()             {}
func (RuntimeEventConfigApplied) isRuntimeEvent()                 {}
func (RuntimeEventGoalControlApplied) isRuntimeEvent()            {}
func (RuntimeEventSessionModeApplied) isRuntimeEvent()            {}
func (RuntimeEventCommandRejected) isRuntimeEvent()               {}
func (RuntimeEventCommandInterrupted) isRuntimeEvent()            {}
func (RuntimeEventCancelApplied) isRuntimeEvent()                 {}
func (RuntimeEventSteeringUnconfirmed) isRuntimeEvent()           {}
func (RuntimeEventSteerApplied) isRuntimeEvent()                  {}
func (RuntimeEventSteerReturned) isRuntimeEvent()                 {}
func (RuntimeEventMailboxSteerApplied) isRuntimeEvent()           {}
func (RuntimeEventMailboxSteerReleased) isRuntimeEvent()          {}
func (RuntimeEventCloseApplied) isRuntimeEvent()                  {}
func (RuntimeEventHarnessRestarting) isRuntimeEvent()             {}
func (RuntimeEventStopped) isRuntimeEvent()                       {}

func (RuntimeEventBridgeRetired) MarshalJSON() ([]byte, error) {
	return nil, errors.New("the enum variant RuntimeEvent::BridgeRetired cannot be serialized")
}

func (RuntimeEventNativeGoalResumeSent) MarshalJSON() ([]byte, error) {
	return nil, errors.New("the enum variant RuntimeEvent::NativeGoalResumeSent cannot be serialized")
}

func (v RuntimeEventNativeGoalResumeRejected) MarshalJSON() ([]byte, error) {
	type body RuntimeEventNativeGoalResumeRejected
	return agentTaggedJSON("type", "native_goal_resume_rejected", body(v))
}

func (v RuntimeEventNativeAgent) MarshalJSON() ([]byte, error) {
	type body RuntimeEventNativeAgent
	return agentTaggedJSON("type", "native_agent", body(v))
}

func (v RuntimeEventConnected) MarshalJSON() ([]byte, error) {
	type body RuntimeEventConnected
	return agentTaggedJSON("type", "connected", body(v))
}

func (v RuntimeEventContextClearing) MarshalJSON() ([]byte, error) {
	type body RuntimeEventContextClearing
	return agentTaggedJSON("type", "context_clearing", body(v))
}

func (v RuntimeEventContextCleared) MarshalJSON() ([]byte, error) {
	type body RuntimeEventContextCleared
	return agentTaggedJSON("type", "context_cleared", body(v))
}

func (v RuntimeEventSessionStarted) MarshalJSON() ([]byte, error) {
	type body RuntimeEventSessionStarted
	return agentTaggedJSON("type", "session_started", body(v))
}

func (v RuntimeEventSessionConfigured) MarshalJSON() ([]byte, error) {
	type body RuntimeEventSessionConfigured
	return agentTaggedJSON("type", "session_configured", body(v))
}

func (RuntimeEventNativeSessionUsed) MarshalJSON() ([]byte, error) {
	return agentTaggedJSON("type", "native_session_used", nil)
}

func (v RuntimeEventSessionModesConfigured) MarshalJSON() ([]byte, error) {
	type body RuntimeEventSessionModesConfigured
	return agentTaggedJSON("type", "session_modes_configured", body(v))
}

func (v RuntimeEventSessionUpdate) MarshalJSON() ([]byte, error) {
	type body RuntimeEventSessionUpdate
	return agentTaggedJSON("type", "session_update", body(v))
}

func (v RuntimeEventClaudeBackgroundTasksChanged) MarshalJSON() ([]byte, error) {
	type body RuntimeEventClaudeBackgroundTasksChanged
	return agentTaggedJSON("type", "claude_background_tasks_changed", body(v))
}

func (v RuntimeEventClaudeAsyncTaskControlChanged) MarshalJSON() ([]byte, error) {
	type body RuntimeEventClaudeAsyncTaskControlChanged
	return agentTaggedJSON("type", "claude_async_task_control_changed", body(v))
}

func (v RuntimeEventAirTaskChanged) MarshalJSON() ([]byte, error) {
	type body struct {
		SessionID string        `json:"session_id"`
		Update    AirTaskUpdate `json:"update"`
	}
	return agentTaggedJSON("type", "air_task_changed", body(v))
}

func (v RuntimeEventClaudeTurnResult) MarshalJSON() ([]byte, error) {
	return agentTaggedJSON("type", "claude_turn_result", v.ClaudeTurnResult)
}

func (v RuntimeEventElicitationRequested) MarshalJSON() ([]byte, error) {
	type body RuntimeEventElicitationRequested
	return agentTaggedJSON("type", "elicitation_requested", body(v))
}

func (v RuntimeEventGuardianReviewed) MarshalJSON() ([]byte, error) {
	type body RuntimeEventGuardianReviewed
	return agentTaggedJSON("type", "guardian_reviewed", body(v))
}

func (v RuntimeEventElicitationResolved) MarshalJSON() ([]byte, error) {
	type body RuntimeEventElicitationResolved
	return agentTaggedJSON("type", "elicitation_resolved", body(v))
}

func (v RuntimeEventPromptFinished) MarshalJSON() ([]byte, error) {
	type body RuntimeEventPromptFinished
	return agentTaggedJSON("type", "prompt_finished", body(v))
}

func (v RuntimeEventNotice) MarshalJSON() ([]byte, error) {
	type body RuntimeEventNotice
	return agentTaggedJSON("type", "notice", body(v))
}

func (v RuntimeEventSessionFault) MarshalJSON() ([]byte, error) {
	type body RuntimeEventSessionFault
	return agentTaggedJSON("type", "session_fault", body(v))
}

func (v RuntimeEventWarning) MarshalJSON() ([]byte, error) {
	type body RuntimeEventWarning
	return agentTaggedJSON("type", "warning", body(v))
}

func (v RuntimeEventTerminalStarted) MarshalJSON() ([]byte, error) {
	type body RuntimeEventTerminalStarted
	return agentTaggedJSON("type", "terminal_started", body(v))
}

func (v RuntimeEventTerminalStartFailed) MarshalJSON() ([]byte, error) {
	type body RuntimeEventTerminalStartFailed
	return agentTaggedJSON("type", "terminal_start_failed", body(v))
}

func (v RuntimeEventTerminalClosed) MarshalJSON() ([]byte, error) {
	type body RuntimeEventTerminalClosed
	return agentTaggedJSON("type", "terminal_closed", body(v))
}

func (v RuntimeEventUserShellOutput) MarshalJSON() ([]byte, error) {
	type body RuntimeEventUserShellOutput
	return agentTaggedJSON("type", "user_shell_output", body(v))
}

func (v RuntimeEventUserShellFinished) MarshalJSON() ([]byte, error) {
	type body RuntimeEventUserShellFinished
	return agentTaggedJSON("type", "user_shell_finished", body(v))
}

func (v RuntimeEventConfigApplied) MarshalJSON() ([]byte, error) {
	type body RuntimeEventConfigApplied
	return agentTaggedJSON("type", "config_applied", body(v))
}

func (v RuntimeEventGoalControlApplied) MarshalJSON() ([]byte, error) {
	type body RuntimeEventGoalControlApplied
	return agentTaggedJSON("type", "goal_control_applied", body(v))
}

func (v RuntimeEventSessionModeApplied) MarshalJSON() ([]byte, error) {
	type body RuntimeEventSessionModeApplied
	return agentTaggedJSON("type", "session_mode_applied", body(v))
}

func (v RuntimeEventCommandRejected) MarshalJSON() ([]byte, error) {
	type body RuntimeEventCommandRejected
	return agentTaggedJSON("type", "command_rejected", body(v))
}

func (v RuntimeEventCommandInterrupted) MarshalJSON() ([]byte, error) {
	type body RuntimeEventCommandInterrupted
	return agentTaggedJSON("type", "command_interrupted", body(v))
}

// UnmarshalJSON mirrors Rust's #[serde(default)] on reason: events written
// before outcome reasons existed decode as LegacyUnclassified.
func (v *RuntimeEventCommandRejected) UnmarshalJSON(data []byte) error {
	type body RuntimeEventCommandRejected
	b := body{Reason: OutcomeReasonLegacyUnclassified}
	if err := json.Unmarshal(data, &b); err != nil {
		return err
	}
	*v = RuntimeEventCommandRejected(b)
	return nil
}

// UnmarshalJSON mirrors Rust's #[serde(default)] on reason: events written
// before outcome reasons existed decode as LegacyUnclassified.
func (v *RuntimeEventCommandInterrupted) UnmarshalJSON(data []byte) error {
	type body RuntimeEventCommandInterrupted
	b := body{Reason: OutcomeReasonLegacyUnclassified}
	if err := json.Unmarshal(data, &b); err != nil {
		return err
	}
	*v = RuntimeEventCommandInterrupted(b)
	return nil
}

func (v RuntimeEventCancelApplied) MarshalJSON() ([]byte, error) {
	type body RuntimeEventCancelApplied
	return agentTaggedJSON("type", "cancel_applied", body(v))
}

func (v RuntimeEventSteeringUnconfirmed) MarshalJSON() ([]byte, error) {
	type body RuntimeEventSteeringUnconfirmed
	return agentTaggedJSON("type", "steering_unconfirmed", body(v))
}

func (v RuntimeEventSteerApplied) MarshalJSON() ([]byte, error) {
	type body RuntimeEventSteerApplied
	return agentTaggedJSON("type", "steer_applied", body(v))
}

func (v RuntimeEventSteerReturned) MarshalJSON() ([]byte, error) {
	type body RuntimeEventSteerReturned
	return agentTaggedJSON("type", "steer_returned", body(v))
}

func (v RuntimeEventMailboxSteerApplied) MarshalJSON() ([]byte, error) {
	type body RuntimeEventMailboxSteerApplied
	return agentTaggedJSON("type", "mailbox_steer_applied", body(v))
}

func (v RuntimeEventMailboxSteerReleased) MarshalJSON() ([]byte, error) {
	type body RuntimeEventMailboxSteerReleased
	return agentTaggedJSON("type", "mailbox_steer_released", body(v))
}

func (v RuntimeEventCloseApplied) MarshalJSON() ([]byte, error) {
	type body RuntimeEventCloseApplied
	return agentTaggedJSON("type", "close_applied", body(v))
}

func (v RuntimeEventHarnessRestarting) MarshalJSON() ([]byte, error) {
	type body RuntimeEventHarnessRestarting
	return agentTaggedJSON("type", "harness_restarting", body(v))
}

func (RuntimeEventStopped) MarshalJSON() ([]byte, error) {
	return agentTaggedJSON("type", "stopped", nil)
}

// UnmarshalRuntimeEvent decodes a RuntimeEvent by its "type" tag.
func UnmarshalRuntimeEvent(data []byte) (RuntimeEvent, error) {
	tag, err := agentTagOf(data, "type")
	if err != nil {
		return nil, err
	}
	switch tag {
	case "native_goal_resume_rejected":
		return agentDecodeInto[RuntimeEventNativeGoalResumeRejected, RuntimeEvent](data)
	case "native_agent":
		return agentDecodeInto[RuntimeEventNativeAgent, RuntimeEvent](data)
	case "connected":
		return agentDecodeInto[RuntimeEventConnected, RuntimeEvent](data)
	case "context_clearing":
		return agentDecodeInto[RuntimeEventContextClearing, RuntimeEvent](data)
	case "context_cleared":
		return agentDecodeInto[RuntimeEventContextCleared, RuntimeEvent](data)
	case "session_started":
		return agentDecodeInto[RuntimeEventSessionStarted, RuntimeEvent](data)
	case "session_configured":
		return agentDecodeInto[RuntimeEventSessionConfigured, RuntimeEvent](data)
	case "native_session_used":
		return RuntimeEventNativeSessionUsed{}, nil
	case "session_modes_configured":
		return agentDecodeInto[RuntimeEventSessionModesConfigured, RuntimeEvent](data)
	case "session_update":
		return agentDecodeInto[RuntimeEventSessionUpdate, RuntimeEvent](data)
	case "claude_background_tasks_changed":
		return agentDecodeInto[RuntimeEventClaudeBackgroundTasksChanged, RuntimeEvent](data)
	case "claude_async_task_control_changed":
		return agentDecodeInto[RuntimeEventClaudeAsyncTaskControlChanged, RuntimeEvent](data)
	case "air_task_changed":
		return agentDecodeInto[RuntimeEventAirTaskChanged, RuntimeEvent](data)
	case "claude_turn_result":
		return agentDecodeInto[RuntimeEventClaudeTurnResult, RuntimeEvent](data)
	case "elicitation_requested":
		return agentDecodeInto[RuntimeEventElicitationRequested, RuntimeEvent](data)
	case "guardian_reviewed":
		return agentDecodeInto[RuntimeEventGuardianReviewed, RuntimeEvent](data)
	case "elicitation_resolved":
		return agentDecodeInto[RuntimeEventElicitationResolved, RuntimeEvent](data)
	case "prompt_finished":
		return agentDecodeInto[RuntimeEventPromptFinished, RuntimeEvent](data)
	case "notice":
		return agentDecodeInto[RuntimeEventNotice, RuntimeEvent](data)
	case "session_fault":
		return agentDecodeInto[RuntimeEventSessionFault, RuntimeEvent](data)
	case "warning":
		return agentDecodeInto[RuntimeEventWarning, RuntimeEvent](data)
	case "terminal_started":
		return agentDecodeInto[RuntimeEventTerminalStarted, RuntimeEvent](data)
	case "terminal_start_failed":
		return agentDecodeInto[RuntimeEventTerminalStartFailed, RuntimeEvent](data)
	case "terminal_closed":
		return agentDecodeInto[RuntimeEventTerminalClosed, RuntimeEvent](data)
	case "user_shell_output":
		return agentDecodeInto[RuntimeEventUserShellOutput, RuntimeEvent](data)
	case "user_shell_finished":
		return agentDecodeInto[RuntimeEventUserShellFinished, RuntimeEvent](data)
	case "config_applied":
		return agentDecodeInto[RuntimeEventConfigApplied, RuntimeEvent](data)
	case "goal_control_applied":
		return agentDecodeInto[RuntimeEventGoalControlApplied, RuntimeEvent](data)
	case "session_mode_applied":
		return agentDecodeInto[RuntimeEventSessionModeApplied, RuntimeEvent](data)
	case "command_rejected":
		return agentDecodeInto[RuntimeEventCommandRejected, RuntimeEvent](data)
	case "command_interrupted":
		return agentDecodeInto[RuntimeEventCommandInterrupted, RuntimeEvent](data)
	case "cancel_applied":
		return agentDecodeInto[RuntimeEventCancelApplied, RuntimeEvent](data)
	case "steering_unconfirmed":
		return agentDecodeInto[RuntimeEventSteeringUnconfirmed, RuntimeEvent](data)
	case "steer_applied":
		return agentDecodeInto[RuntimeEventSteerApplied, RuntimeEvent](data)
	case "steer_returned":
		return agentDecodeInto[RuntimeEventSteerReturned, RuntimeEvent](data)
	case "mailbox_steer_applied":
		return agentDecodeInto[RuntimeEventMailboxSteerApplied, RuntimeEvent](data)
	case "mailbox_steer_released":
		return agentDecodeInto[RuntimeEventMailboxSteerReleased, RuntimeEvent](data)
	case "close_applied":
		return agentDecodeInto[RuntimeEventCloseApplied, RuntimeEvent](data)
	case "harness_restarting":
		return agentDecodeInto[RuntimeEventHarnessRestarting, RuntimeEvent](data)
	case "stopped":
		return RuntimeEventStopped{}, nil
	}
	return nil, fmt.Errorf("unknown variant `%s`", tag)
}

// SessionConfigChoice is one selectable value of a session configuration
// option, flattened out of the harness's ACP select shape.
type SessionConfigChoice struct {
	Value       string  `json:"value"`
	Name        string  `json:"name"`
	Description *string `json:"description"`
}

// AcpSessionFacts is what one live session's ACP surface offers, for callers
// outside the chat.
//
// The phone server and the terminal must agree on which harness drives plan
// mode through a session mode and which drives it through a configuration
// key, on whether fast mode is available, and on which values a setting
// accepts. Those are facts about the harness rather than about the client, so
// they are answered here once instead of being decided again in each surface.
type AcpSessionFacts struct {
	surface AcpSessionSurface
}

func AcceptedSessionConfigFromConfiguration(values map[string]string, options []schema.SessionConfigOption) AcceptedSessionConfig {
	accepted := func(key string) *string {
		if recorded, ok := values[key]; ok {
			return &recorded
		}
		if option := FindSessionConfigOption(options, key); option != nil {
			if recorded, ok := values[string(option.ID)]; ok {
				return &recorded
			}
		}
		return nil
	}
	return AcceptedSessionConfig{Model: accepted("model"), Effort: accepted("effort")}
}

// AcceptedSessionConfigFromArchivedValues returns model, effort and active
// Plan. Other execution modes belong to the destination policy. The archive keeps
// each value under the harness's own option id (Codex publishes effort as
// `reasoning_effort`) and no option catalogue, so the known effort ids are
// read here. values holds decoded JSON values.
func AcceptedSessionConfigFromArchivedValues(harness HarnessKind, values map[string]any) map[string]string {
	read := func(ids []string) (string, bool) {
		for _, id := range ids {
			if value, ok := values[id].(string); ok {
				if strings.TrimSpace(value) != "" {
					return value, true
				}
			}
		}
		return "", false
	}
	accepted := map[string]string{}
	key := harness.PlanSelectorKey()
	if value, ok := values[key].(string); ok && harness.IsPlanSelection(key, value) {
		accepted[key] = value
	}
	if model, ok := read([]string{"model"}); ok {
		accepted["model"] = model
	}
	if effort, ok := read(EffortOptionIDs[:]); ok {
		accepted["effort"] = effort
	}
	return accepted
}

// acceptedSelector is the accepted selector, "model" or "effort", that key
// names in options, or "" for any other key.
func acceptedSelector(key string, options []schema.SessionConfigOption) string {
	for _, canonical := range []string{"model", "effort"} {
		if key == canonical {
			return canonical
		}
		if option := FindSessionConfigOption(options, canonical); option != nil && string(option.ID) == key {
			return canonical
		}
	}
	return ""
}

func (c *AcceptedSessionConfig) Remember(key, value string, options []schema.SessionConfigOption) bool {
	current := func(canonical string) *string {
		return ConfigCurrentValue(options, canonical)
	}
	switch acceptedSelector(key, options) {
	case "model":
		c.Model = &value
		// A model change can reset effort or remove that selector.
		c.Effort = current("effort")
	case "effort":
		c.Effort = &value
		// An effort response may describe the running model by its
		// transcript ID rather than the selectable alias we accepted.
		// Only a model selection owns replacing that accepted value.
		if c.Model == nil {
			c.Model = current("model")
		}
	default:
		return false
	}
	return true
}

// AcceptedSessionConfigRecordCompleted folds a completed selector command
// into the durable configuration using the same accepted pair as the live
// bridge. Startup advertisements alone must never replace it with the
// provider's defaults.
func AcceptedSessionConfigRecordCompleted(values map[string]string, key, value string, options []schema.SessionConfigOption) {
	accepted := AcceptedSessionConfigFromConfiguration(values, options)
	if !accepted.Remember(key, value, options) {
		return
	}
	for _, canonical := range []string{"model", "effort"} {
		delete(values, canonical)
		if option := FindSessionConfigOption(options, canonical); option != nil {
			delete(values, string(option.ID))
		}
	}
	if accepted.Model != nil {
		values["model"] = *accepted.Model
	}
	if accepted.Effort != nil {
		values["effort"] = *accepted.Effort
	}
}

// AcceptedSessionConfigRecordReply folds the value already accepted for key
// again against options, the catalogue the harness replied with after
// applying it, as the live bridge remembers the pair: a model change takes
// the effort that catalogue reports.
func AcceptedSessionConfigRecordReply(values map[string]string, key string, options []schema.SessionConfigOption) {
	accepted := AcceptedSessionConfigFromConfiguration(values, options)
	var applied *string
	switch acceptedSelector(key, options) {
	case "model":
		applied = accepted.Model
	case "effort":
		applied = accepted.Effort
	}
	if applied != nil {
		AcceptedSessionConfigRecordCompleted(values, key, *applied, options)
	}
}

// EffectiveSessionConfigFromOperational is a live session's effective model
// and effort: a selectable catalogue current value for the model (an
// unselectable one, such as a transcript ID, yields to an accepted override
// alias), a non-blank catalogue current value for the effort, each falling
// back to the accepted override.
func EffectiveSessionConfigFromOperational(values map[string]string, options []schema.SessionConfigOption) EffectiveSessionConfig {
	accepted := AcceptedSessionConfigFromConfiguration(values, options)
	nonempty := func(value *string) *string {
		if value == nil || strings.TrimSpace(*value) == "" {
			return nil
		}
		return value
	}
	current := func(option *schema.SessionConfigOption) *string {
		if option == nil || option.Select == nil {
			return nil
		}
		value := string(option.Select.CurrentValue)
		return nonempty(&value)
	}
	acceptedModel := nonempty(accepted.Model)
	option := FindSessionConfigOption(options, "model")
	var model *string
	switch value := current(option); {
	case value != nil && SelectContains(option, *value):
		model = value
	case value != nil && acceptedModel != nil:
		model = acceptedModel
	case value != nil:
		model = value
	default:
		model = acceptedModel
	}
	effort := current(FindSessionConfigOption(options, "effort"))
	if effort == nil {
		effort = nonempty(accepted.Effort)
	}
	return EffectiveSessionConfig{Model: model, Effort: effort}
}

// AcpSessionFactsFromOperational reads the facts out of one relay
// operational snapshot.
func AcpSessionFactsFromOperational(harnessKind HarnessKind, configuration map[string]string, configOptions []schema.SessionConfigOption, modes *schema.SessionModeState) AcpSessionFacts {
	var surface AcpSessionSurface
	surface.SetHarnessKind(harnessKind)
	surface.SetConfigOptions(configOptions)
	effective := EffectiveSessionConfigFromOperational(configuration, configOptions)
	surface.setEffectiveSelectors(effective.Model, effective.Effort)
	surface.AdoptOperationalModes(configuration, modes)
	return AcpSessionFacts{surface: surface}
}

func (f *AcpSessionFacts) SupportsPlanMode() bool {
	return f.surface.SupportsPlanMode()
}

func (f *AcpSessionFacts) PlanModeActive() bool {
	return f.surface.PlanModeActive()
}

func (f *AcpSessionFacts) SupportsFastMode() bool {
	return f.surface.SupportsFastMode()
}

func (f *AcpSessionFacts) FastModeActive() bool {
	return f.surface.FastModeActive()
}

func (f *AcpSessionFacts) CurrentModel() (string, bool) {
	return f.surface.CurrentModel()
}

func (f *AcpSessionFacts) CurrentEffort() (string, bool) {
	return f.surface.CurrentEffort()
}

// PlanControl returns the ACP call that turns plan mode on or off, or a
// sentence saying why this harness cannot.
func (f *AcpSessionFacts) PlanControl(active bool) (PlanControl, error) {
	control, failure := f.surface.PlanControl(active)
	if failure == nil {
		return control, nil
	}
	switch *failure {
	case PlanControlErrorCodexIncompatible:
		return nil, errors.New("This Codex ACP version does not expose collaboration_mode with plan/default values.")
	case PlanControlErrorGrokIncompatible:
		return nil, errors.New("This Grok Build version does not expose compatible plan/default modes.")
	case PlanControlErrorIncompatible:
		return nil, errors.New("This ACP harness does not expose compatible plan/default modes.")
	}
	panic(fmt.Sprintf("unclassified plan control error %d", *failure))
}

// PlanReviewAnswer reads the action and the optional revision feedback out of
// a plan review response.
func PlanReviewAnswer(response ElicitationResponse) (string, *string) {
	if response.Action != ElicitationResponseAccept {
		return "keep_planning", nil
	}
	action := "keep_planning"
	if value, ok := response.Content[PlanReviewAction].(ElicitationValueString); ok {
		action = string(value)
	}
	var feedback *string
	if value, ok := response.Content[PlanReviewFeedback].(ElicitationValueString); ok && strings.TrimSpace(string(value)) != "" {
		text := string(value)
		feedback = &text
	}
	return action, feedback
}

// agentTaggedJSON encodes body as a JSON object and puts tagKey: tag in
// front of its members, as serde does for an internally tagged enum. A nil
// body encodes the tag alone. HTML characters are not escaped, as in serde.
func agentTaggedJSON(tagKey, tag string, body any) ([]byte, error) {
	head, err := agentMarshalJSON(map[string]string{tagKey: tag})
	if err != nil || body == nil {
		return head, err
	}
	members, err := agentMarshalJSON(body)
	if err != nil {
		return nil, err
	}
	if len(members) < 2 || members[0] != '{' {
		return nil, fmt.Errorf("internally tagged variant %s encodes as %s, not an object", tag, members)
	}
	if string(members) == "{}" {
		return head, nil
	}
	return append(append(head[:len(head)-1], ','), members[1:]...), nil
}

// agentExternalJSON encodes body as {"name": body}, serde's externally tagged
// form of a struct or newtype variant.
func agentExternalJSON(name string, body any) ([]byte, error) {
	return agentMarshalJSON(map[string]any{name: body})
}

// agentMarshalJSON encodes v without escaping HTML characters, which serde
// never escapes.
func agentMarshalJSON(v any) ([]byte, error) {
	return SerdeJSON(v)
}

// agentTagOf reads the string member tagKey of a JSON object.
func agentTagOf(data []byte, tagKey string) (string, error) {
	var members map[string]json.RawMessage
	if err := json.Unmarshal(data, &members); err != nil {
		return "", err
	}
	raw, ok := members[tagKey]
	if !ok {
		return "", fmt.Errorf("missing field `%s`", tagKey)
	}
	var tag string
	if err := json.Unmarshal(raw, &tag); err != nil {
		return "", err
	}
	return tag, nil
}

// agentExternalVariant splits serde's externally tagged form: a bare string
// for a unit variant, or a one-member object {"Name": body}.
func agentExternalVariant(data []byte) (string, json.RawMessage, error) {
	var name string
	if err := json.Unmarshal(data, &name); err == nil {
		return name, nil, nil
	}
	var members map[string]json.RawMessage
	if err := json.Unmarshal(data, &members); err != nil {
		return "", nil, err
	}
	if len(members) != 1 {
		return "", nil, errors.New("expected an externally tagged enum with exactly one variant key")
	}
	for name, body := range members {
		return name, body, nil
	}
	panic("unreachable")
}

// agentDecodeStrict decodes data into v and refuses unknown members, as
// serde's deny_unknown_fields does.
func agentDecodeStrict(data []byte, v any) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	return decoder.Decode(v)
}

// agentRequireFields refuses a JSON object that lacks one of names, with
// serde's "missing field" error. A non-object is left to the decoder, except
// null, which is an object without members.
func agentRequireFields(data []byte, names ...string) error {
	if string(bytes.TrimSpace(data)) == "null" && len(names) > 0 {
		return serdejson.MissingField(names[0])
	}
	_, err := serdejson.Check(data, nil, serdejson.Options{Required: names, LenientNonObject: true})
	return err
}

// agentDecodeInto decodes data as the variant T of the sealed interface I.
func agentDecodeInto[T any, I any](data []byte) (I, error) {
	var v T
	if err := json.Unmarshal(data, &v); err != nil {
		var zero I
		return zero, err
	}
	return any(v).(I), nil
}

// ModelIdentityFromConfigOptions resolves the selected value using the advertised choices.
func ModelIdentityFromConfigOptions(options []schema.SessionConfigOption, selectedValue *string) *SessionModelIdentity {
	option := FindSessionConfigOption(options, "model")
	if option == nil {
		return nil
	}
	optionID := string(option.ID)
	if optionID == "model" {
		optionID = ""
	}
	unresolved := func() *SessionModelIdentity {
		if optionID != "" {
			return &SessionModelIdentity{OptionID: optionID}
		}
		return nil
	}
	if selectedValue == nil {
		selectedValue = ConfigCurrentValue(options, "model")
	}
	if selectedValue == nil {
		return unresolved()
	}
	target := strings.TrimSpace(*selectedValue)
	if target == "" {
		return unresolved()
	}
	choices := SessionConfigChoices(options, "model")
	for _, exact := range []bool{true, false} {
		for _, choice := range choices {
			if (exact && choice.Value == target) || (!exact && modelCatalogEqualFold(choice.Value, target)) {
				identity := strings.TrimSpace(ChoiceModelID(&choice))
				if identity == "" {
					return unresolved()
				}
				return &SessionModelIdentity{OptionID: optionID, Value: target, Identity: identity}
			}
		}
	}
	return unresolved()
}
