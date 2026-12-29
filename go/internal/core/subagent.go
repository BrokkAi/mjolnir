// Port of mj-core/src/subagent.rs.
//
// Durable contracts for Mjolnir-managed child-agent sessions.

package core

import (
	"crypto/sha256"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// SubagentPolicyMode is the "mode" tag of a SubagentPolicy.
type SubagentPolicyMode string

const (
	SubagentPolicyNative  SubagentPolicyMode = "native"
	SubagentPolicyMjolnir SubagentPolicyMode = "mjolnir"
	SubagentPolicyNone    SubagentPolicyMode = "none"
)

// SubagentPolicy is a session's delegation policy, optionally overriding
// global task choices. One struct with its "mode" tag: the choices belong to
// mjolnir only. The zero value is the default, native.
type SubagentPolicy struct {
	Mode            SubagentPolicyMode
	Straightforward *SubagentChoice
	Subtle          *SubagentChoice
	// Orchestrators: the parent may spawn orchestrators. Mjolnir mode only.
	Orchestrators bool
	// Older Mjolnir policies grant workers and the configured oracle.
	NoWorkers bool
	NoOracle  bool
}

func (p SubagentPolicy) MarshalJSON() ([]byte, error) {
	if p.Mode == SubagentPolicyMjolnir {
		return transcriptMarshalTagged("mode", string(p.Mode), struct {
			Straightforward *SubagentChoice `json:"straightforward,omitempty"`
			Subtle          *SubagentChoice `json:"subtle,omitempty"`
			Orchestrators   bool            `json:"orchestrators,omitempty"`
			NoWorkers       bool            `json:"no_workers,omitempty"`
			NoOracle        bool            `json:"no_oracle,omitempty"`
		}{p.Straightforward, p.Subtle, p.Orchestrators, p.NoWorkers, p.NoOracle})
	}
	if p.Mode == "" {
		return transcriptMarshalTagged("mode", string(SubagentPolicyNative), nil)
	}
	return transcriptMarshalTagged("mode", string(p.Mode), nil)
}

// UnmarshalJSON reads the current form and the legacy ones: the
// all_models/single_model mode, and the single flattened choice b4374cb29
// briefly stored for both task types.
func (p *SubagentPolicy) UnmarshalJSON(data []byte) error {
	tag, err := transcriptTag(data, "mode", "SubagentPolicy")
	if err != nil {
		return err
	}
	switch tag {
	case "native":
		*p = SubagentPolicy{Mode: SubagentPolicyNative}
	case "none":
		*p = SubagentPolicy{Mode: SubagentPolicyNone}
	case "all_models", "single_model":
		*p = SubagentPolicy{Mode: SubagentPolicyMjolnir}
	case "mjolnir":
		var wire struct {
			Straightforward *SubagentChoice `json:"straightforward"`
			Subtle          *SubagentChoice `json:"subtle"`
			Orchestrators   bool            `json:"orchestrators" serde:"default"`
			NoWorkers       bool            `json:"no_workers" serde:"default"`
			NoOracle        bool            `json:"no_oracle" serde:"default"`
			Model           *string         `json:"model"`
			Effort          *string         `json:"effort"`
		}
		if err := transcriptStrictDecode(data, &wire, false); err != nil {
			return err
		}
		adaptive := func(effort *string) bool { return effort != nil && *effort == "adaptive" }
		if adaptive(wire.Effort) ||
			(wire.Straightforward != nil && adaptive(wire.Straightforward.Effort)) ||
			(wire.Subtle != nil && adaptive(wire.Subtle.Effort)) {
			return errors.New("adaptive sub-agent effort is not supported")
		}
		if wire.Model == nil && wire.Effort != nil {
			return errors.New("sub-agent effort requires a model override")
		}
		policy := SubagentPolicy{
			Mode:            SubagentPolicyMjolnir,
			Straightforward: wire.Straightforward,
			Subtle:          wire.Subtle,
			Orchestrators:   wire.Orchestrators && !wire.NoWorkers,
			NoWorkers:       wire.NoWorkers,
			NoOracle:        wire.NoOracle,
		}
		if wire.Model != nil {
			if policy.Straightforward == nil {
				policy.Straightforward = &SubagentChoice{Model: *wire.Model, Effort: wire.Effort}
			}
			if policy.Subtle == nil {
				policy.Subtle = &SubagentChoice{Model: *wire.Model, Effort: wire.Effort}
			}
		}
		*p = policy
	default:
		return transcriptUnknownVariant(tag, "native", "mjolnir", "all_models", "single_model", "none")
	}
	return nil
}

// WorkerTaskType is the task type of a worker sub-agent.
type WorkerTaskType string

const (
	WorkerTaskTypeStraightforward WorkerTaskType = "straightforward"
	WorkerTaskTypeSubtle          WorkerTaskType = "subtle"
)

// UnmarshalJSON accepts only the snake_case variants, as serde's derived
// Deserialize does.
func (t *WorkerTaskType) UnmarshalJSON(data []byte) error {
	var text string
	if err := json.Unmarshal(data, &text); err != nil {
		return err
	}
	switch kind := WorkerTaskType(text); kind {
	case WorkerTaskTypeStraightforward, WorkerTaskTypeSubtle:
		*t = kind
		return nil
	}
	return transcriptUnknownVariant(text, "straightforward", "subtle")
}

// SubagentTaskType is Rust's From<WorkerTaskType> for SubagentTaskType.
func (t WorkerTaskType) SubagentTaskType() SubagentTaskType {
	if t == WorkerTaskTypeSubtle {
		return SubagentTaskTypeSubtle
	}
	return SubagentTaskTypeStraightforward
}

// SubagentTaskType is the kind of work a sub-agent is given. The zero value
// is the default, straightforward.
type SubagentTaskType string

const (
	SubagentTaskTypeStraightforward SubagentTaskType = "straightforward"
	SubagentTaskTypeSubtle          SubagentTaskType = "subtle"
	SubagentTaskTypeOracle          SubagentTaskType = "oracle"
	// SubagentTaskTypeOrchestrator is serialized as "supervisor" and also
	// read as "orchestrator"; its ID is "orchestrator".
	SubagentTaskTypeOrchestrator SubagentTaskType = "orchestrator"
)

// subagentTaskTypeOrchestratorWire is the orchestrator's serialized name.
const subagentTaskTypeOrchestratorWire = "supervisor"

// MarshalJSON writes the serde name: the ID, except "supervisor" for the
// orchestrator.
func (t SubagentTaskType) MarshalJSON() ([]byte, error) {
	if t == SubagentTaskTypeOrchestrator {
		return json.Marshal(subagentTaskTypeOrchestratorWire)
	}
	return json.Marshal(t.ID())
}

// UnmarshalJSON accepts only the serde names and aliases, as serde's
// derived Deserialize does.
func (t *SubagentTaskType) UnmarshalJSON(data []byte) error {
	var text string
	if err := json.Unmarshal(data, &text); err != nil {
		return err
	}
	switch kind := SubagentTaskType(text); kind {
	case SubagentTaskTypeStraightforward, SubagentTaskTypeSubtle, SubagentTaskTypeOracle:
		*t = kind
		return nil
	case subagentTaskTypeOrchestratorWire, SubagentTaskTypeOrchestrator:
		*t = SubagentTaskTypeOrchestrator
		return nil
	}
	return transcriptUnknownVariant(text, "straightforward", "subtle", "oracle", "supervisor", "orchestrator")
}

func (t SubagentTaskType) ID() string {
	if t == "" {
		return string(SubagentTaskTypeStraightforward)
	}
	return string(t)
}

func (p *SubagentPolicy) IsNative() bool {
	return p.Mode == SubagentPolicyNative || p.Mode == ""
}

func (p *SubagentPolicy) UsesMjolnir() bool { return p != nil && p.Mode == SubagentPolicyMjolnir }

func (p *SubagentPolicy) WorkersEnabled() bool { return p.UsesMjolnir() && !p.NoWorkers }

func (p *SubagentPolicy) OracleEnabled() bool { return p.UsesMjolnir() && !p.NoOracle }

func (p *SubagentPolicy) OrchestratorsEnabled() bool { return p.WorkersEnabled() && p.Orchestrators }

// Equal compares the choices persisted by MarshalJSON, including the native zero value.
func (p SubagentPolicy) Equal(other SubagentPolicy) bool {
	if p.IsNative() || other.IsNative() {
		return p.IsNative() && other.IsNative()
	}
	if !p.UsesMjolnir() || !other.UsesMjolnir() {
		return p.Mode == other.Mode
	}
	choice := func(x, y *SubagentChoice) bool {
		if x == nil || y == nil {
			return x == y
		}
		return x.Equal(*y)
	}
	return p.Orchestrators == other.Orchestrators && p.NoWorkers == other.NoWorkers &&
		p.NoOracle == other.NoOracle && choice(p.Straightforward, other.Straightforward) && choice(p.Subtle, other.Subtle)
}

// AllowsSpawn gates both model selection and registration of a new child.
func (p *SubagentPolicy) AllowsSpawn(orchestrator bool) bool {
	if orchestrator {
		return p.OrchestratorsEnabled()
	}
	return p.WorkersEnabled()
}

func (p *SubagentPolicy) OverrideChoice(taskType SubagentTaskType) *SubagentChoice {
	if p.Mode != SubagentPolicyMjolnir {
		return nil
	}
	switch taskType {
	case SubagentTaskTypeStraightforward, "":
		return p.Straightforward
	case SubagentTaskTypeSubtle:
		return p.Subtle
	case SubagentTaskTypeOracle, SubagentTaskTypeOrchestrator:
		return nil
	}
	panic(fmt.Sprintf("unclassified subagent task type %q", string(taskType)))
}

func (p *SubagentPolicy) SuppressesNative() bool { return !p.IsNative() }

func (p *SubagentPolicy) ParentRole() (SubagentMcpRole, bool) {
	if p.WorkersEnabled() {
		return SubagentMcpRoleParent, true
	}
	return "", false
}

// SubagentPolicyDefaultFor is the policy a new session gets when its
// creator names none: its harness's own delegation, or None for a harness
// that has none.
func SubagentPolicyDefaultFor(harness HarnessKind) SubagentPolicy {
	native := SubagentPolicy{Mode: SubagentPolicyNative}
	return native.AsChoiceFor(harness)
}

// AsChoiceFor is this policy as the delegation choice shows it for harness.
// A harness without sub-agents of its own reads Native as None, because
// that is what Native does there, so a session stored with Native keeps
// working.
func (p *SubagentPolicy) AsChoiceFor(harness HarnessKind) SubagentPolicy {
	if p.IsNative() && !harness.HasNativeSubagents() {
		return SubagentPolicy{Mode: SubagentPolicyNone}
	}
	return *p
}

// UpdatesRememberedChoice reports whether this harness can remember the
// selected policy for its provider.
func (p *SubagentPolicy) UpdatesRememberedChoice(harness HarnessKind) bool {
	return harness.SupportsDelegationTools()
}

// ForLaunch is the policy a session launches with. A worker child gets
// none; an orchestrator keeps its parent's policy without the right to start
// orchestrators of its own.
func (p *SubagentPolicy) ForLaunch(harness HarnessKind, subagent *SubagentRecord) SubagentPolicy {
	switch {
	case !harness.SupportsDelegationTools():
		return SubagentPolicy{Mode: SubagentPolicyNative}
	case subagent != nil:
		if subagent.Orchestrator {
			policy := *p
			if policy.Mode == SubagentPolicyMjolnir {
				policy.Orchestrators = false
			}
			return policy
		}
		return SubagentPolicy{Mode: SubagentPolicyNone}
	}
	return *p
}

// ForWorkerLaunch projects the policy onto the fields understood by strict
// relay 119 workers. Oracle and orchestrator grants travel separately.
func (p SubagentPolicy) ForWorkerLaunch() SubagentPolicy {
	if p.UsesMjolnir() && !p.WorkersEnabled() {
		return SubagentPolicy{Mode: SubagentPolicyNone}
	}
	return SubagentPolicy{Mode: p.Mode, Orchestrators: p.Orchestrators}
}

// DeserializeOptionalPolicy is upgrade compatibility for persisted records
// and internal handoff only: a legacy boolean (true is mjolnir, false is
// native) or a policy; null is none. Public creation APIs decode the policy
// directly and reject booleans.
func DeserializeOptionalPolicy(data []byte) (*SubagentPolicy, error) {
	trimmed := strings.TrimSpace(string(data))
	switch trimmed {
	case "null":
		return nil, nil
	case "true":
		return &SubagentPolicy{Mode: SubagentPolicyMjolnir}, nil
	case "false":
		return &SubagentPolicy{Mode: SubagentPolicyNative}, nil
	}
	var policy SubagentPolicy
	if err := json.Unmarshal(data, &policy); err != nil {
		return nil, errors.New("data did not match any variant of untagged enum Stored")
	}
	return &policy, nil
}

func DeserializeLaunchPolicy(data []byte) (SubagentPolicy, error) {
	policy, err := DeserializeOptionalPolicy(data)
	if err != nil || policy == nil {
		return SubagentPolicy{Mode: SubagentPolicyNative}, err
	}
	return *policy, nil
}

// ParseStoredPolicy reads a policy JSON column using the same legacy decoder
// as durable records.
func ParseStoredPolicy(text string) (SubagentPolicy, error) {
	if !json.Valid([]byte(text)) {
		var probe any
		return SubagentPolicy{}, json.Unmarshal([]byte(text), &probe)
	}
	return DeserializeLaunchPolicy([]byte(text))
}

// DeserializePolicyMap reads the remembered per-profile choices while
// accepting the old scalar field (stored under the empty profile name) and
// legacy boolean policy values used by durable snapshots.
func DeserializePolicyMap(data []byte) (map[string]SubagentPolicy, error) {
	value, err := jsonvalue.Parse(data)
	if err != nil {
		return nil, err
	}
	policies := map[string]SubagentPolicy{}
	object, isObject := value.(jsonvalue.Object)
	if _, hasMode := transcriptGetStr(value, "mode"); isObject && !hasMode {
		for _, member := range object {
			encoded, err := jsonvalue.Marshal(member.Value)
			if err != nil {
				return nil, err
			}
			policy, err := ParseStoredPolicy(string(encoded))
			if err != nil {
				return nil, err
			}
			policies[member.Key] = policy
		}
		return policies, nil
	}
	encoded, err := jsonvalue.Marshal(value)
	if err != nil {
		return nil, err
	}
	policy, err := ParseStoredPolicy(string(encoded))
	if err != nil {
		return nil, err
	}
	policies[""] = policy
	return policies, nil
}

// ChoiceUnavailableCode is the refusal code for an unavailable sub-agent
// choice. A client picks its own remedy from it: the daemon's message names
// no surface, and only the client knows whether the person has a Settings
// screen or command-line flags to change the choice with.
const ChoiceUnavailableCode = "subagent_choice_unavailable"

// eligibilityNote is how a choice is matched to a profile. Surface-neutral,
// so it can follow any message from SubagentOptions.Validate.
const eligibilityNote = "Mjolnir does not substitute another model, effort, or login; it chooses an enabled profile offering that selection by remaining quota."

// SubagentOptions are choices before a parent session exists, using the
// same eligibility as spawn.
type SubagentOptions struct {
	Models  []ModelOption         `json:"models"`
	Efforts []SessionConfigChoice `json:"efforts"`
	// Unavailable is one English sentence for each profile that could not
	// contribute. Pending and Failed say which kind each is, so no reader
	// looks for words in the sentences: Pending names the profiles whose
	// discovery has not finished, Failed holds the sentences of those whose
	// discovery failed. Both are absent from the wire when empty, so readers
	// that predate them still decode the value.
	Unavailable []string `json:"unavailable"`
	Pending     []string `json:"pending,omitempty"`
	Failed      []string `json:"failed,omitempty"`
}

func (o *SubagentOptions) UnmarshalJSON(data []byte) error {
	type plain SubagentOptions
	return transcriptStrictDecode(data, (*plain)(o), false)
}

// Validate checks choice against the offered models and efforts. The error
// text is shown as is.
func (o *SubagentOptions) Validate(choice *SubagentChoice) error {
	model := choice.Model
	models := make([]SessionConfigChoice, 0, len(o.Models))
	for _, offered := range o.Models {
		if choice.Harness == nil || offered.Harness == *choice.Harness {
			models = append(models, offered.SessionConfigChoice)
		}
	}
	label := FormatHarnessModelLabel(model, choice.Harness)
	if _, ok := ModelCatalogResolve(models, model); strings.TrimSpace(model) == "" || !ok {
		return fmt.Errorf("Selected subagent model %s is unavailable.%s %s",
			debugString(label), choiceList(" Available models", models), eligibilityNote)
	}
	if choice.Effort == nil {
		return nil
	}
	if effort := *choice.Effort; effort != "adaptive" {
		for _, offered := range o.Efforts {
			if offered.Value == effort {
				return nil
			}
		}
	}
	return fmt.Errorf("Select an available effort for subagent model %s.%s %s",
		debugString(label), choiceList(" Available efforts", o.Efforts), eligibilityNote)
}

// choiceList is "<label>: a, b." for a non-empty list of choices, otherwise
// nothing.
func choiceList(label string, choices []SessionConfigChoice) string {
	if len(choices) == 0 {
		return ""
	}
	values := make([]string, len(choices))
	for i, choice := range choices {
		values[i] = choice.Value
	}
	return label + ": " + strings.Join(values, ", ") + "."
}

// twoTaskTypes is how the delegation policy describes spawn choices when
// both task types are offered.
const twoTaskTypes = "Mjolnir supplies the configured\n" +
	"child model and effort for each task type. Expect roughly Haiku/Luna-class capability for `straightforward`, Sonnet/Terra-class for `subtle`, and Opus/Sol-class for orchestrators.\n" +
	"Set `task_type` to `straightforward`\n" +
	"for bounded work with a single clear path: locating and mapping code, running\n" +
	"exact build, test, or gate commands, and small mechanical edits. Use `subtle`\n" +
	"for multi-file implementation (even from a settled design), multi-stage\n" +
	"operational runs or troubleshooting, ambiguous diagnosis, design choices, and\n" +
	"work with a high risk of subtle bugs. A subtle task gets a smarter, more\n" +
	"expensive agent. Judge by scope and branching, not brief length or command\n" +
	"runtime. When a `straightforward` child stalls or returns incomplete after one\n" +
	"correction, escalate that slice to `subtle` rather than taking it over yourself."

// oneTaskType is the same description when only the straightforward type is
// configured. There is no type to choose, so the parent delegates
// straightforward work and keeps work that needs judgment.
const oneTaskType = "Mjolnir supplies the configured\n" +
	"child model and effort. Expect roughly Haiku/Luna-class capability for `straightforward`.\n" +
	"Delegate straightforward work: bounded tasks with a\n" +
	"single clear path, including locating and mapping code, running exact build,\n" +
	"test, or gate commands, and small mechanical edits. Keep multi-file\n" +
	"implementation, troubleshooting, ambiguous diagnosis, design choices, and\n" +
	"changes with a high risk of subtle bugs yourself. Judge by scope and branching,\n" +
	"not brief length or command runtime."

//go:embed assets/subagent-delegation.md
var subagentDelegationTemplate string

// DelegationPolicy is the parent's delegation policy. offersSubtle is false
// when only the straightforward task type is configured.
func DelegationPolicy(limit int, offersSubtle bool) string {
	taskTypes := oneTaskType
	if offersSubtle {
		taskTypes = twoTaskTypes
	}
	policy := strings.ReplaceAll(subagentDelegationTemplate, "$TASK_TYPES", taskTypes)
	return strings.ReplaceAll(policy, "$N", strconv.Itoa(limit))
}

//go:embed assets/orchestrator-delegation.md
var orchestratorDelegationPolicy string

// OrchestratorDelegationPolicy is the orchestrator's delegation policy
// document.
func OrchestratorDelegationPolicy() string { return orchestratorDelegationPolicy }

// SubagentFinishIdentityKind is the "kind" tag of a SubagentFinishIdentity.
type SubagentFinishIdentityKind string

const (
	SubagentFinishIdentityTurn     SubagentFinishIdentityKind = "turn"
	SubagentFinishIdentityTerminal SubagentFinishIdentityKind = "terminal"
)

// SubagentFinishIdentity is the identity of one finish already sent to the
// parent in a notification.
//
// Turn spans distinguish repeated finishes of a child resumed with
// send_message. Terminal failures without a turn span use their state,
// detail, and the last completed turn ordinal. Session metadata such as a
// title or updated timestamp does not change the identity.
//
// One struct with its "kind" tag: StartPosition and CompletedOrdinal belong
// to turn, Detail and LastCompletedOrdinal to terminal; both have State.
type SubagentFinishIdentity struct {
	Kind             SubagentFinishIdentityKind
	StartPosition    uint64
	CompletedOrdinal uint64
	State            string
	Detail           *string
	// LastCompletedOrdinal separates terminal failures after distinct runs.
	// Old records stored an updated_at string here; it is read as nil so
	// those records remain readable without treating renames as new
	// finishes.
	LastCompletedOrdinal *uint64
}

func (i SubagentFinishIdentity) MarshalJSON() ([]byte, error) {
	if i.Kind == SubagentFinishIdentityTurn {
		return transcriptMarshalTagged("kind", string(i.Kind), struct {
			StartPosition    uint64 `json:"start_position"`
			CompletedOrdinal uint64 `json:"completed_ordinal"`
			State            string `json:"state"`
		}{i.StartPosition, i.CompletedOrdinal, i.State})
	}
	return transcriptMarshalTagged("kind", string(i.Kind), struct {
		State                string  `json:"state"`
		Detail               *string `json:"detail,omitempty"`
		LastCompletedOrdinal *uint64 `json:"last_completed_ordinal,omitempty"`
	}{i.State, i.Detail, i.LastCompletedOrdinal})
}

func (i *SubagentFinishIdentity) UnmarshalJSON(data []byte) error {
	tag, err := transcriptTag(data, "kind", "SubagentFinishIdentity")
	if err != nil {
		return err
	}
	switch kind := SubagentFinishIdentityKind(tag); kind {
	case SubagentFinishIdentityTurn:
		var v struct {
			StartPosition    uint64 `json:"start_position"`
			CompletedOrdinal uint64 `json:"completed_ordinal"`
			State            string `json:"state"`
		}
		if err := transcriptStrictDecode(data, &v, true, "kind"); err != nil {
			return err
		}
		*i = SubagentFinishIdentity{Kind: kind, StartPosition: v.StartPosition,
			CompletedOrdinal: v.CompletedOrdinal, State: v.State}
		return nil
	case SubagentFinishIdentityTerminal:
		var v struct {
			State                string          `json:"state"`
			Detail               *string         `json:"detail,omitempty"`
			LastCompletedOrdinal json.RawMessage `json:"last_completed_ordinal,omitempty"`
			UpdatedAt            json.RawMessage `json:"updated_at,omitempty"`
		}
		if err := transcriptStrictDecode(data, &v, true, "kind"); err != nil {
			return err
		}
		raw := v.LastCompletedOrdinal
		if raw == nil {
			raw = v.UpdatedAt
		}
		*i = SubagentFinishIdentity{Kind: kind, State: v.State, Detail: v.Detail,
			LastCompletedOrdinal: deserializeTerminalLastCompletedOrdinal(raw)}
		return nil
	}
	return transcriptUnknownVariant(tag, "turn", "terminal")
}

// Covers reports whether a report with this identity was made after the
// turn that completed at ordinal, or for a later one: the parent has been
// told of that turn's ending.
func (i *SubagentFinishIdentity) Covers(ordinal uint64) bool {
	completed, ok := i.CompletedOrdinalOf()
	return ok && completed >= ordinal
}

// CompletedOrdinalOf is the ordinal of the turn this finish completed,
// whatever the kind of identity: a terminal one carries the last completed
// turn, and has none for a child that never completed a turn. The one place
// that says which turn a finish's recorded facts belong to. (Rust
// completed_ordinal; renamed because CompletedOrdinal is a field.)
func (i *SubagentFinishIdentity) CompletedOrdinalOf() (uint64, bool) {
	if i.Kind == SubagentFinishIdentityTurn {
		return i.CompletedOrdinal, true
	}
	if i.LastCompletedOrdinal == nil {
		return 0, false
	}
	return *i.LastCompletedOrdinal, true
}

// deserializeTerminalLastCompletedOrdinal reads any JSON value, keeping
// only a u64.
func deserializeTerminalLastCompletedOrdinal(raw json.RawMessage) *uint64 {
	if raw == nil {
		return nil
	}
	var ordinal uint64
	if json.Unmarshal(raw, &ordinal) != nil {
		return nil
	}
	return &ordinal
}

// ReportNotificationNextAction is guidance for parents whose older workers
// still call a removed wait tool.
const ReportNotificationNextAction = "Each finished child's report arrives as a message from Mjolnir. Do independent work; when none remains, end your turn with a brief waiting status. Your session stays live and children keep running. While you are working reports arrive between tool calls. When you are idle a report starts a new turn. Use send_message for follow-ups and close to cancel."

// LineRange is an inclusive, one-based line range within a file.
type LineRange struct {
	Start uint64 `json:"start"`
	End   uint64 `json:"end"`
}

func (r *LineRange) UnmarshalJSON(data []byte) error {
	type plain LineRange
	return transcriptStrictDecode(data, (*plain)(r), true)
}

// FileSourceRanges are one or more line ranges captured from a single file
// for a child's initial context. Grouping by file lets a parent pull several
// disjoint ranges out of the same file in one entry, rather than one range
// per file.
type FileSourceRanges struct {
	File   string      `json:"file"`
	Ranges []LineRange `json:"ranges"`
}

func (r *FileSourceRanges) UnmarshalJSON(data []byte) error {
	type plain FileSourceRanges
	return transcriptStrictDecode(data, (*plain)(r), true)
}

// ReviewOverride is one before-push review finding the agent declines to
// fix, in the agent's own words, and why.
type ReviewOverride struct {
	Finding string `json:"finding"`
	Reason  string `json:"reason"`
}

func (o *ReviewOverride) UnmarshalJSON(data []byte) error {
	type plain ReviewOverride
	return transcriptStrictDecode(data, (*plain)(o), true)
}

// LegacyWholeVerdictFinding is the finding recorded for a queued override
// from an older worker, which overrode the whole verdict with one reason.
const LegacyWholeVerdictFinding = "Every finding in the reviewed verdict"

// SubagentToolRequest is one MCP request created inside a parent worker and
// consumed by the controller. RequestID is the idempotency identity across
// reconnects.
type SubagentToolRequest struct {
	// OriginatingCommandID is stamped by the worker owner at durable
	// admission, never trusted from MCP.
	OriginatingCommandID *string `json:"originating_command_id,omitempty"`
	RequestID            string  `json:"request_id"`
	CreatedAtMs          int64   `json:"created_at_ms"`
	// ReplyDeadlineMs bounds admission on the local socket only. The
	// worker removes it before publishing a request to the durable queue.
	ReplyDeadlineMs *int64             `json:"reply_deadline_ms,omitempty"`
	Action          SubagentToolAction `json:"action"`
}

func (r *SubagentToolRequest) UnmarshalJSON(data []byte) error {
	var v struct {
		OriginatingCommandID *string         `json:"originating_command_id,omitempty"`
		RequestID            string          `json:"request_id"`
		CreatedAtMs          int64           `json:"created_at_ms"`
		ReplyDeadlineMs      *int64          `json:"reply_deadline_ms,omitempty"`
		Action               json.RawMessage `json:"action"`
	}
	if err := transcriptStrictDecode(data, &v, true); err != nil {
		return err
	}
	action, err := DecodeSubagentToolAction(v.Action)
	if err != nil {
		return err
	}
	*r = SubagentToolRequest{v.OriginatingCommandID, v.RequestID, v.CreatedAtMs, v.ReplyDeadlineMs, action}
	return nil
}

// SubagentToolAction is one delegation tool call, adjacently tagged as
// {"action": ..., "params": {...}} with unknown fields denied. Decode with
// DecodeSubagentToolAction.
//
//sumtype:decl
type SubagentToolAction interface {
	isSubagentToolAction()
	// MutatesChildState reports whether accepting this action may change a
	// child session's lifecycle or queued work. In-place Move drains these
	// actions before stopping the parent worker; observations can be
	// interrupted with the old harness.
	MutatesChildState() bool
	// SideEffectFree reports whether running this action changes nothing a
	// caller, a session or the daemon's store can observe, so a request whose
	// answer was lost can be forgotten and repeated. It is not the opposite of
	// MutatesChildState: a content fetch replaces a file on the caller's
	// target, and a handback or a decision card is durable, yet none of them
	// changes a child.
	SideEffectFree() bool
}

type SubagentToolActionFetch struct {
	SessionID string `json:"session_id"`
	Path      string `json:"path"`
	Ls        bool   `json:"ls" serde:"default"`
	Encoded   bool   `json:"encoded,omitempty"`
}

// SubagentToolActionReadRemote reads one bounded text slice of a file on
// another session's target, sliced on that target. StartLine and EndLine
// are 1-based and inclusive; nil means the first line and the end of the
// file. ByteOffset skips bytes from the start of the start line, for
// continuing a byte-truncated read.
type SubagentToolActionReadRemote struct {
	SessionID  string  `json:"session_id"`
	Path       string  `json:"path"`
	StartLine  *uint64 `json:"start_line,omitempty"`
	EndLine    *uint64 `json:"end_line,omitempty"`
	ByteOffset *uint64 `json:"byte_offset,omitempty"`
	Encoded    bool    `json:"encoded,omitempty"`
}

type SubagentToolActionListProfiles struct{}

// SubagentToolActionSubscribeGithub follows one issue or pull request
// (Target), or every new item that matches a GitHub search (Query, with
// Follow also following each match). Exactly one of Target and Query is set.
type SubagentToolActionSubscribeGithub struct {
	Target *string `json:"target,omitempty" serde:"default"`
	Query  *string `json:"query,omitempty" serde:"default"`
	Follow bool    `json:"follow,omitempty" serde:"default"`
}

// SubagentToolActionUnsubscribeGithub cancels one of the session's GitHub
// query subscriptions.
type SubagentToolActionUnsubscribeGithub struct {
	SubscriptionID string `json:"subscription_id"`
}

// SubagentToolActionListGithubSubscriptions lists the session's GitHub query
// subscriptions.
type SubagentToolActionListGithubSubscriptions struct{}

// SubagentToolActionRequestReview reviews the worktrees in Paths together.
// Empty means the repository that contains the session's working
// directory.
type SubagentToolActionRequestReview struct {
	Paths       []string `json:"paths,omitempty"`
	DefaultBase bool     `json:"default_base,omitempty"`
}

type SubagentToolActionAskOracle struct {
	Message string `json:"message"`
}

// SubagentToolActionOverrideReview declines findings of the outstanding
// verdict that covers Path, or of the only outstanding verdict when no path
// is given.
type SubagentToolActionOverrideReview struct {
	Overrides []ReviewOverride `json:"overrides"`
	Path      *string          `json:"path,omitempty"`
}

// SubagentToolActionSetReviewBaseline marks commits through Commit as
// reviewed, so later reviews start there.
type SubagentToolActionSetReviewBaseline struct {
	Commit string  `json:"commit"`
	Path   *string `json:"path,omitempty"`
}

type SubagentToolActionSpawn struct {
	SpawnWorktree       *SpawnWorktree   `json:"spawn_worktree,omitempty"`
	NoGithubCredentials bool             `json:"no_github_credentials,omitempty"`
	TaskName            string           `json:"task_name"`
	Instructions        string           `json:"instructions"`
	TaskType            SubagentTaskType `json:"task_type" serde:"default"`
	// WorkingDirectory is absolute, or relative to the parent session's
	// working directory. Empty means the parent's own working directory.
	// The directory must exist on the target; no other restriction applies.
	WorkingDirectory string             `json:"working_directory" serde:"default"`
	Context          *string            `json:"context,omitempty"`
	Files            []FileSourceRanges `json:"files,omitempty"`
}

// SubagentToolActionSpawnOrchestrator starts a depth-1 orchestrator that may
// delegate to depth-2 workers. Target and Repos are nil when not given.
//
// ProjectDirectory, At and Branch apply to a bare target only and are nil
// when not given; the wire omits them then, so a request without them is
// unchanged. ProjectDirectory is an existing absolute checkout on the
// target's host and excludes Repos. At is a full commit object ID, checked
// out detached, or with Branch on a new private branch created there. Branch
// alone is an existing branch.
type SubagentToolActionSpawnOrchestrator struct {
	TaskName            string    `json:"task_name"`
	Instructions        string    `json:"instructions"`
	Target              *string   `json:"target"`
	Repos               *[]string `json:"repos"`
	NoGithubCredentials bool      `json:"no_github_credentials" serde:"default"`
	ProjectDirectory    *string   `json:"project_directory,omitempty"`
	At                  *string   `json:"at,omitempty"`
	Branch              *string   `json:"branch,omitempty"`
}

// SubagentToolActionListAgents lists a parent's children, optionally
// filtered. The zero value is the historical unit form: it marshals
// without a params member, exactly as before these fields existed, so a
// daemon that takes list_agents as a unit variant still accepts it. The
// decoder accepts the unit form, an explicit null params, and a params
// object with any subset of these fields.
type SubagentToolActionListAgents struct {
	State          []string `json:"state,omitempty" serde:"default"`
	Target         *string  `json:"target,omitempty" serde:"default"`
	IncludeStopped bool     `json:"include_stopped,omitempty" serde:"default"`
	Limit          *int     `json:"limit,omitempty" serde:"default"`
	ChildSessionID *string  `json:"child_session_id,omitempty" serde:"default"`
	SpawnRequestID *string  `json:"spawn_request_id,omitempty" serde:"default"`
}

type SubagentToolActionListTargets struct{}

type SubagentToolActionSendInput struct {
	ChildSessionID string `json:"child_session_id"`
	Message        string `json:"message"`
}

// SubagentControlRequestSlots is how many control requests (every
// sub-agent tool call except spawns) a worker's sub-agent socket runs at
// once; it refuses more as a full queue. A multi-recipient send_message
// keeps its fan-out within it so a large batch waits for its own earlier
// sends instead of being refused.
const SubagentControlRequestSlots = 32

// SubagentToolActionSendMessage: persisted requests from older workers use
// this action and its historical child_session_id field for the target.
// New MCP calls expose session_id, which is mapped here so stored requests
// remain readable.
type SubagentToolActionSendMessage struct {
	ChildSessionID string `json:"child_session_id"`
	Message        string `json:"message"`
}

// SubagentToolActionLegacyWaitAgents is a decode-only request from an older
// worker; reports now arrive as messages.
type SubagentToolActionLegacyWaitAgents struct{}

// SubagentToolActionLegacyAwaitChildren is a decode-only request from an
// older worker; no wait is armed.
type SubagentToolActionLegacyAwaitChildren struct{}

// SubagentToolActionLegacyInterruptAgent is an accepted request from an
// older parent worker. New MCP servers do not expose interrupt, and the
// daemon rejects this legacy action.
type SubagentToolActionLegacyInterruptAgent struct {
	ChildSessionID string `json:"child_session_id"`
}

type SubagentToolActionCloseAgent struct {
	ChildSessionID string `json:"child_session_id"`
	// DryRun reports what a close would do and changes nothing. Omitted
	// on the wire when false, so requests queued by older workers decode
	// unchanged.
	DryRun bool `json:"dry_run,omitempty"`
}

// SubagentToolActionHandback is a child's report for the session that
// started it. Only a child's worker serves this action; the daemon runs it
// for the requesting child.
type SubagentToolActionHandback struct {
	Message string `json:"message"`
}

// Decision cards are Go-only after the cutover; Rust has no matching actions.
type SubagentToolActionProposeDecision struct {
	Proposal DecisionProposalInput `json:"proposal"`
}
type SubagentToolActionAppendDecisionContext struct {
	DecisionID string              `json:"decision_id"`
	Append     DecisionAppendInput `json:"append"`
}
type SubagentToolActionWithdrawDecision struct {
	DecisionID string `json:"decision_id"`
}

func (SubagentToolActionProposeDecision) isSubagentToolAction()   {}
func (SubagentToolActionProposeDecision) MutatesChildState() bool { return false }
func (a SubagentToolActionProposeDecision) MarshalJSON() ([]byte, error) {
	type plain SubagentToolActionProposeDecision
	return transcriptMarshalAdjacent("action", "propose_decision", "params", plain(a))
}
func (SubagentToolActionAppendDecisionContext) isSubagentToolAction()   {}
func (SubagentToolActionAppendDecisionContext) MutatesChildState() bool { return false }
func (a SubagentToolActionAppendDecisionContext) MarshalJSON() ([]byte, error) {
	type plain SubagentToolActionAppendDecisionContext
	return transcriptMarshalAdjacent("action", "append_decision_context", "params", plain(a))
}
func (SubagentToolActionWithdrawDecision) isSubagentToolAction()   {}
func (SubagentToolActionWithdrawDecision) MutatesChildState() bool { return false }
func (a SubagentToolActionWithdrawDecision) MarshalJSON() ([]byte, error) {
	type plain SubagentToolActionWithdrawDecision
	return transcriptMarshalAdjacent("action", "withdraw_decision", "params", plain(a))
}

func (SubagentToolActionFetch) isSubagentToolAction()                   {}
func (SubagentToolActionReadRemote) isSubagentToolAction()              {}
func (SubagentToolActionListProfiles) isSubagentToolAction()            {}
func (SubagentToolActionSubscribeGithub) isSubagentToolAction()         {}
func (SubagentToolActionUnsubscribeGithub) isSubagentToolAction()       {}
func (SubagentToolActionListGithubSubscriptions) isSubagentToolAction() {}
func (SubagentToolActionRequestReview) isSubagentToolAction()           {}
func (SubagentToolActionAskOracle) isSubagentToolAction()               {}
func (SubagentToolActionOverrideReview) isSubagentToolAction()          {}
func (SubagentToolActionSetReviewBaseline) isSubagentToolAction()       {}
func (SubagentToolActionSpawn) isSubagentToolAction()                   {}
func (SubagentToolActionSpawnOrchestrator) isSubagentToolAction()       {}
func (SubagentToolActionListAgents) isSubagentToolAction()              {}
func (SubagentToolActionListTargets) isSubagentToolAction()             {}
func (SubagentToolActionSendInput) isSubagentToolAction()               {}
func (SubagentToolActionSendMessage) isSubagentToolAction()             {}
func (SubagentToolActionLegacyWaitAgents) isSubagentToolAction()        {}
func (SubagentToolActionLegacyAwaitChildren) isSubagentToolAction()     {}
func (SubagentToolActionLegacyInterruptAgent) isSubagentToolAction()    {}
func (SubagentToolActionCloseAgent) isSubagentToolAction()              {}
func (SubagentToolActionHandback) isSubagentToolAction()                {}

// SubagentToolActionToolName is the MCP tool name a model called to produce
// this action. Refusals name it so the model can connect the answer to its
// call.
func SubagentToolActionToolName(action SubagentToolAction) string {
	switch action.(type) {
	case SubagentToolActionProposeDecision:
		return "propose_decision"
	case SubagentToolActionAppendDecisionContext:
		return "append_decision_context"
	case SubagentToolActionWithdrawDecision:
		return "withdraw_decision"
	case SubagentToolActionFetch:
		return "fetch"
	case SubagentToolActionReadRemote:
		return "read_remote"
	case SubagentToolActionListProfiles:
		return "list_profiles"
	case SubagentToolActionSubscribeGithub:
		return "gh_subscribe"
	case SubagentToolActionUnsubscribeGithub:
		return "gh_unsubscribe"
	case SubagentToolActionListGithubSubscriptions:
		return "gh_subscriptions"
	case SubagentToolActionRequestReview:
		return "request_review"
	case SubagentToolActionAskOracle:
		return "ask_oracle"
	case SubagentToolActionOverrideReview:
		return "override_review"
	case SubagentToolActionSetReviewBaseline:
		return "set_baseline"
	case SubagentToolActionSpawn:
		return "spawn_worker"
	case SubagentToolActionSpawnOrchestrator:
		return "spawn_orchestrator"
	case SubagentToolActionListAgents:
		return "list_agents"
	case SubagentToolActionListTargets:
		return "list_targets"
	case SubagentToolActionSendInput:
		return "send_input"
	case SubagentToolActionSendMessage:
		return "send_message"
	case SubagentToolActionLegacyWaitAgents:
		return "wait"
	case SubagentToolActionLegacyAwaitChildren:
		return "await_children"
	case SubagentToolActionLegacyInterruptAgent:
		return "interrupt_agent"
	case SubagentToolActionCloseAgent:
		return "close"
	case SubagentToolActionHandback:
		return "handback"
	}
	panic(fmt.Sprintf("unknown sub-agent tool action %T", action))
}

func (SubagentToolActionFetch) MutatesChildState() bool                   { return false }
func (SubagentToolActionReadRemote) MutatesChildState() bool              { return false }
func (SubagentToolActionListProfiles) MutatesChildState() bool            { return false }
func (SubagentToolActionSubscribeGithub) MutatesChildState() bool         { return true }
func (SubagentToolActionUnsubscribeGithub) MutatesChildState() bool       { return true }
func (SubagentToolActionListGithubSubscriptions) MutatesChildState() bool { return false }
func (SubagentToolActionRequestReview) MutatesChildState() bool           { return true }
func (SubagentToolActionAskOracle) MutatesChildState() bool               { return true }
func (SubagentToolActionOverrideReview) MutatesChildState() bool          { return true }
func (SubagentToolActionSetReviewBaseline) MutatesChildState() bool       { return true }
func (SubagentToolActionSpawn) MutatesChildState() bool                   { return true }
func (SubagentToolActionSpawnOrchestrator) MutatesChildState() bool       { return true }
func (SubagentToolActionListAgents) MutatesChildState() bool              { return false }
func (SubagentToolActionListTargets) MutatesChildState() bool             { return false }
func (SubagentToolActionSendInput) MutatesChildState() bool               { return true }
func (SubagentToolActionSendMessage) MutatesChildState() bool             { return true }
func (SubagentToolActionLegacyWaitAgents) MutatesChildState() bool        { return false }
func (SubagentToolActionLegacyAwaitChildren) MutatesChildState() bool     { return false }
func (SubagentToolActionLegacyInterruptAgent) MutatesChildState() bool    { return false }
func (a SubagentToolActionCloseAgent) MutatesChildState() bool            { return !a.DryRun }
func (SubagentToolActionHandback) MutatesChildState() bool                { return false }

// The legacy waits answer a fixed text, and list_profiles and the legacy
// interrupt only ever answer an error.
func (SubagentToolActionProposeDecision) SideEffectFree() bool         { return false }
func (SubagentToolActionAppendDecisionContext) SideEffectFree() bool   { return false }
func (SubagentToolActionWithdrawDecision) SideEffectFree() bool        { return false }
func (a SubagentToolActionFetch) SideEffectFree() bool                 { return a.Ls }
func (SubagentToolActionReadRemote) SideEffectFree() bool              { return true }
func (SubagentToolActionListProfiles) SideEffectFree() bool            { return true }
func (SubagentToolActionSubscribeGithub) SideEffectFree() bool         { return false }
func (SubagentToolActionUnsubscribeGithub) SideEffectFree() bool       { return false }
func (SubagentToolActionListGithubSubscriptions) SideEffectFree() bool { return true }
func (SubagentToolActionRequestReview) SideEffectFree() bool           { return false }
func (SubagentToolActionAskOracle) SideEffectFree() bool               { return false }
func (SubagentToolActionOverrideReview) SideEffectFree() bool          { return false }
func (SubagentToolActionSetReviewBaseline) SideEffectFree() bool       { return false }
func (SubagentToolActionSpawn) SideEffectFree() bool                   { return false }
func (SubagentToolActionSpawnOrchestrator) SideEffectFree() bool       { return false }
func (SubagentToolActionListAgents) SideEffectFree() bool              { return true }
func (SubagentToolActionListTargets) SideEffectFree() bool             { return true }
func (SubagentToolActionSendInput) SideEffectFree() bool               { return false }
func (SubagentToolActionSendMessage) SideEffectFree() bool             { return false }
func (SubagentToolActionLegacyWaitAgents) SideEffectFree() bool        { return true }
func (SubagentToolActionLegacyAwaitChildren) SideEffectFree() bool     { return true }
func (SubagentToolActionLegacyInterruptAgent) SideEffectFree() bool    { return true }
func (a SubagentToolActionCloseAgent) SideEffectFree() bool            { return a.DryRun }
func (SubagentToolActionHandback) SideEffectFree() bool                { return false }

func (a SubagentToolActionFetch) MarshalJSON() ([]byte, error) {
	type plain SubagentToolActionFetch
	return transcriptMarshalAdjacent("action", "fetch", "params", plain(a))
}

func (a SubagentToolActionReadRemote) MarshalJSON() ([]byte, error) {
	type plain SubagentToolActionReadRemote
	return transcriptMarshalAdjacent("action", "read_remote", "params", plain(a))
}

func (SubagentToolActionListProfiles) MarshalJSON() ([]byte, error) {
	return transcriptMarshalAdjacent("action", "list_profiles", "params", nil)
}

func (a SubagentToolActionSubscribeGithub) MarshalJSON() ([]byte, error) {
	type plain SubagentToolActionSubscribeGithub
	return transcriptMarshalAdjacent("action", "subscribe_github", "params", plain(a))
}

func (a SubagentToolActionUnsubscribeGithub) MarshalJSON() ([]byte, error) {
	type plain SubagentToolActionUnsubscribeGithub
	return transcriptMarshalAdjacent("action", "unsubscribe_github", "params", plain(a))
}

func (SubagentToolActionListGithubSubscriptions) MarshalJSON() ([]byte, error) {
	return transcriptMarshalAdjacent("action", "list_github_subscriptions", "params", nil)
}

func (a SubagentToolActionRequestReview) MarshalJSON() ([]byte, error) {
	type plain SubagentToolActionRequestReview
	return transcriptMarshalAdjacent("action", "request_review", "params", plain(a))
}

func (a SubagentToolActionAskOracle) MarshalJSON() ([]byte, error) {
	type plain SubagentToolActionAskOracle
	return transcriptMarshalAdjacent("action", "ask_oracle", "params", plain(a))
}

func (a SubagentToolActionOverrideReview) MarshalJSON() ([]byte, error) {
	type plain SubagentToolActionOverrideReview
	return transcriptMarshalAdjacent("action", "override_review", "params", plain(a))
}

func (a SubagentToolActionSetReviewBaseline) MarshalJSON() ([]byte, error) {
	type plain SubagentToolActionSetReviewBaseline
	return transcriptMarshalAdjacent("action", "set_review_baseline", "params", plain(a))
}

func (a SubagentToolActionSpawn) MarshalJSON() ([]byte, error) {
	type plain SubagentToolActionSpawn
	v := plain(a)
	if v.TaskType == "" {
		v.TaskType = SubagentTaskTypeStraightforward
	}
	return transcriptMarshalAdjacent("action", "spawn", "params", v)
}

func (a SubagentToolActionSpawnOrchestrator) MarshalJSON() ([]byte, error) {
	type plain SubagentToolActionSpawnOrchestrator
	v := plain(a)
	if v.Repos != nil && *v.Repos == nil {
		v.Repos = &[]string{}
	}
	return transcriptMarshalAdjacent("action", "spawn_orchestrator", "params", v)
}

// SubagentListAgentStates are the entry `state` values list_agents
// emits: SubagentStatusFor's states plus the failure states FailedTurn
// and the login verdicts produce. A list_agents state filter accepts
// exactly these names.
var SubagentListAgentStates = []string{
	"preparing", "running", "completed", "failed", "interrupted",
	"error", "lost", "stopping", "stopped",
}

// Validate checks a list_agents filter's values: every state name must
// be one list_agents emits, and a limit, when given, at least 1.
func (a SubagentToolActionListAgents) Validate() error {
	// An identity parameter looks up one child on its own; it is
	// not a filter to combine with the others.
	if (a.ChildSessionID != nil || a.SpawnRequestID != nil) &&
		(a.ChildSessionID != nil && a.SpawnRequestID != nil ||
			a.Target != nil || len(a.State) > 0 || a.Limit != nil || a.IncludeStopped) {
		return fmt.Errorf("list_agents child_session_id and spawn_request_id look up one child and cannot be combined with other list_agents filters")
	}
	for _, state := range a.State {
		if !slices.Contains(SubagentListAgentStates, state) {
			return fmt.Errorf("unknown list_agents state %q; allowed states are: %s", state, strings.Join(SubagentListAgentStates, ", "))
		}
	}
	if a.Limit != nil && *a.Limit < 1 {
		return fmt.Errorf("list_agents limit must be at least 1, got %d", *a.Limit)
	}
	if a.ChildSessionID != nil && *a.ChildSessionID == "" {
		return fmt.Errorf("list_agents child_session_id must not be empty")
	}
	if a.SpawnRequestID != nil && *a.SpawnRequestID == "" {
		return fmt.Errorf("list_agents spawn_request_id must not be empty")
	}
	return nil
}

func (a SubagentToolActionListAgents) MarshalJSON() ([]byte, error) {
	if len(a.State) == 0 && a.Target == nil && !a.IncludeStopped && a.Limit == nil && a.ChildSessionID == nil && a.SpawnRequestID == nil {
		return transcriptMarshalAdjacent("action", "list_agents", "params", nil)
	}
	type plain SubagentToolActionListAgents
	return transcriptMarshalAdjacent("action", "list_agents", "params", plain(a))
}

func (SubagentToolActionListTargets) MarshalJSON() ([]byte, error) {
	return transcriptMarshalAdjacent("action", "list_targets", "params", nil)
}

func (a SubagentToolActionSendInput) MarshalJSON() ([]byte, error) {
	type plain SubagentToolActionSendInput
	return transcriptMarshalAdjacent("action", "send_input", "params", plain(a))
}

func (a SubagentToolActionSendMessage) MarshalJSON() ([]byte, error) {
	type plain SubagentToolActionSendMessage
	return transcriptMarshalAdjacent("action", "send_message", "params", plain(a))
}

func (SubagentToolActionLegacyWaitAgents) MarshalJSON() ([]byte, error) {
	return transcriptMarshalAdjacent("action", "wait_agents", "params", nil)
}

func (SubagentToolActionLegacyAwaitChildren) MarshalJSON() ([]byte, error) {
	return transcriptMarshalAdjacent("action", "await_children", "params", nil)
}

func (a SubagentToolActionLegacyInterruptAgent) MarshalJSON() ([]byte, error) {
	type plain SubagentToolActionLegacyInterruptAgent
	return transcriptMarshalAdjacent("action", "interrupt_agent", "params", plain(a))
}

func (a SubagentToolActionCloseAgent) MarshalJSON() ([]byte, error) {
	type plain SubagentToolActionCloseAgent
	return transcriptMarshalAdjacent("action", "close_agent", "params", plain(a))
}

func (a SubagentToolActionHandback) MarshalJSON() ([]byte, error) {
	type plain SubagentToolActionHandback
	return transcriptMarshalAdjacent("action", "handback", "params", plain(a))
}

// DecodeSubagentToolAction reads a SubagentToolAction, accepting what
// older workers queued: retired wait fields, a whole-verdict override
// reason, and the profile_id/model/effort spawn fields Mjolnir now chooses
// itself.
func DecodeSubagentToolAction(data []byte) (SubagentToolAction, error) {
	var outer struct {
		Action string          `json:"action"`
		Params json.RawMessage `json:"params,omitempty"`
	}
	if err := transcriptStrictDecode(data, &outer, true); err != nil {
		return nil, err
	}
	params := outer.Params
	if outer.Action == "wait_agents" && params != nil {
		// Durable worker queues can outlive the build that wrote them.
		// Ignore retired wait fields, but preserve errors for every field
		// that is not part of an old wait request.
		if members, err := transcriptObject(params); err == nil {
			delete(members, "child_session_ids")
			delete(members, "return_when")
			delete(members, "timeout_seconds")
			if len(members) == 0 {
				params = nil
			} else if params, err = json.Marshal(members); err != nil {
				return nil, err
			}
		} else if string(params) == "null" {
			params = nil
		}
	}
	// variant is the Rust wire enum's variant, which serde names in the
	// error.
	unit := func(action SubagentToolAction, variant string) (SubagentToolAction, error) {
		if params != nil && string(params) != "null" {
			return nil, errors.New("invalid type: map, expected unit variant SubagentToolActionWire::" + variant)
		}
		return action, nil
	}
	if params == nil {
		params = json.RawMessage("null")
	}
	var err error
	switch outer.Action {
	case "propose_decision":
		var v SubagentToolActionProposeDecision
		err = json.Unmarshal(params, &v)
		return v, err
	case "append_decision_context":
		var v SubagentToolActionAppendDecisionContext
		err = json.Unmarshal(params, &v)
		return v, err
	case "withdraw_decision":
		var v SubagentToolActionWithdrawDecision
		err = json.Unmarshal(params, &v)
		return v, err
	case "fetch":
		type plain SubagentToolActionFetch
		var v plain
		err = transcriptStrictDecode(params, &v, true)
		return SubagentToolActionFetch(v), err
	case "read_remote":
		type plain SubagentToolActionReadRemote
		var v plain
		err = transcriptStrictDecode(params, &v, true)
		return SubagentToolActionReadRemote(v), err
	case "list_profiles":
		return unit(SubagentToolActionListProfiles{}, "ListProfiles")
	case "subscribe_github":
		type plain SubagentToolActionSubscribeGithub
		var v plain
		err = transcriptStrictDecode(params, &v, true)
		return SubagentToolActionSubscribeGithub(v), err
	case "unsubscribe_github":
		type plain SubagentToolActionUnsubscribeGithub
		var v plain
		err = transcriptStrictDecode(params, &v, true)
		return SubagentToolActionUnsubscribeGithub(v), err
	case "list_github_subscriptions":
		return unit(SubagentToolActionListGithubSubscriptions{}, "ListGithubSubscriptions")
	case "request_review":
		var v struct {
			Paths []string `json:"paths" serde:"default"`
			// Path is a queued request from an older worker, which named
			// one worktree.
			Path        *string `json:"path"`
			DefaultBase bool    `json:"default_base" serde:"default"`
		}
		if err := transcriptStrictDecode(params, &v, true); err != nil {
			return nil, err
		}
		paths := v.Paths
		if v.Path != nil {
			paths = append(paths, *v.Path)
		}
		if len(paths) == 0 {
			paths = nil
		}
		return SubagentToolActionRequestReview{Paths: paths, DefaultBase: v.DefaultBase}, nil
	case "ask_oracle":
		type plain SubagentToolActionAskOracle
		var v plain
		err = transcriptStrictDecode(params, &v, true)
		return SubagentToolActionAskOracle(v), err
	case "override_review":
		var v struct {
			Overrides []ReviewOverride `json:"overrides" serde:"default"`
			Reason    *string          `json:"reason"`
			Path      *string          `json:"path"`
		}
		if err := transcriptStrictDecode(params, &v, true); err != nil {
			return nil, err
		}
		overrides := v.Overrides
		if overrides == nil {
			overrides = []ReviewOverride{}
		}
		if v.Reason != nil {
			overrides = append(overrides, ReviewOverride{Finding: LegacyWholeVerdictFinding, Reason: *v.Reason})
		}
		return SubagentToolActionOverrideReview{Overrides: overrides, Path: v.Path}, nil
	case "set_review_baseline":
		type plain SubagentToolActionSetReviewBaseline
		var v plain
		err = transcriptStrictDecode(params, &v, true)
		return SubagentToolActionSetReviewBaseline(v), err
	case "spawn":
		type plain SubagentToolActionSpawn
		var v struct {
			plain
			ProfileID *string `json:"profile_id,omitempty"`
			Model     *string `json:"model,omitempty"`
			Effort    *string `json:"effort,omitempty"`
		}
		v.TaskType = SubagentTaskTypeStraightforward
		err = transcriptStrictDecode(params, &v, true)
		return SubagentToolActionSpawn(v.plain), err
	case "spawn_orchestrator":
		type plain SubagentToolActionSpawnOrchestrator
		var v plain
		err = transcriptStrictDecode(params, &v, true)
		return SubagentToolActionSpawnOrchestrator(v), err
	case "list_agents":
		if string(params) == "null" {
			return SubagentToolActionListAgents{}, nil
		}
		type plain SubagentToolActionListAgents
		var v plain
		err = transcriptStrictDecode(params, &v, true)
		return SubagentToolActionListAgents(v), err
	case "list_targets":
		return unit(SubagentToolActionListTargets{}, "ListTargets")
	case "send_input":
		type plain SubagentToolActionSendInput
		var v plain
		err = transcriptStrictDecode(params, &v, true)
		return SubagentToolActionSendInput(v), err
	case "send_message":
		type plain SubagentToolActionSendMessage
		var v plain
		err = transcriptStrictDecode(params, &v, true)
		return SubagentToolActionSendMessage(v), err
	case "wait_agents":
		return unit(SubagentToolActionLegacyWaitAgents{}, "LegacyWaitAgents")
	case "await_children":
		return unit(SubagentToolActionLegacyAwaitChildren{}, "LegacyAwaitChildren")
	case "interrupt_agent":
		type plain SubagentToolActionLegacyInterruptAgent
		var v plain
		err = transcriptStrictDecode(params, &v, true)
		return SubagentToolActionLegacyInterruptAgent(v), err
	case "close_agent":
		type plain SubagentToolActionCloseAgent
		var v plain
		err = transcriptStrictDecode(params, &v, true)
		return SubagentToolActionCloseAgent(v), err
	case "handback":
		type plain SubagentToolActionHandback
		var v plain
		err = transcriptStrictDecode(params, &v, true)
		return SubagentToolActionHandback(v), err
	}
	return nil, transcriptUnknownVariant(outer.Action, "fetch", "read_remote", "list_profiles", "request_review",
		"ask_oracle", "override_review", "set_review_baseline", "spawn", "spawn_orchestrator", "list_agents",
		"list_targets", "send_input", "send_message", "wait_agents", "await_children", "interrupt_agent",
		"close_agent", "handback")
}

type SubagentToolResult struct {
	RequestID     string `json:"request_id"`
	CompletedAtMs int64  `json:"completed_at_ms"`
	IsError       bool   `json:"is_error"`
	Message       string `json:"message"`
}

func (r *SubagentToolResult) UnmarshalJSON(data []byte) error {
	type plain SubagentToolResult
	return transcriptStrictDecode(data, (*plain)(r), true)
}

// SubagentCompletion is the control-plane projection of a completed tool.
// Report bodies stay on the worker.
type SubagentCompletion struct {
	RequestID     string          `json:"request_id"`
	CompletedAtMs int64           `json:"completed_at_ms"`
	IsError       bool            `json:"is_error"`
	InputDelivery json.RawMessage `json:"input_delivery,omitempty"`
	// InterruptedWait is a legacy worker completion field, retained for decoding.
	InterruptedWait *SubagentWaitInterruption `json:"interrupted_wait,omitempty"`
}

func (c *SubagentCompletion) UnmarshalJSON(data []byte) error {
	type plain SubagentCompletion
	return transcriptStrictDecode(data, (*plain)(c), false)
}

type SubagentWaitInterruption struct {
	WaitedSeconds uint64  `json:"waited_seconds"`
	NextAction    *string `json:"next_action,omitempty"`
}

func (w *SubagentWaitInterruption) UnmarshalJSON(data []byte) error {
	type plain SubagentWaitInterruption
	return transcriptStrictDecode(data, (*plain)(w), false)
}

// SubagentCompletionFrom projects a tool result, keeping the input-delivery
// fields of a message's result.
func SubagentCompletionFrom(result *SubagentToolResult) SubagentCompletion {
	completion := SubagentCompletion{
		RequestID:     result.RequestID,
		CompletedAtMs: result.CompletedAtMs,
		IsError:       result.IsError,
	}
	value, err := jsonvalue.Parse([]byte(result.Message))
	if err != nil {
		return completion
	}
	_, hasChild := transcriptGetStr(value, "child_session_id")
	_, hasCreated := transcriptGet(value, "created_at_ms")
	_, hasStatus := transcriptGet(value, "status")
	if !hasChild || !hasCreated || !hasStatus {
		return completion
	}
	delivery := jsonvalue.Object{}
	for _, key := range []string{
		"child_session_id",
		"created_at_ms",
		"status",
		"via",
		"kind",
		"turn_id",
		"command_id",
		"accepted_ordinal",
		"event_key",
		"delivery_path",
		"error",
	} {
		if member, ok := transcriptGet(value, key); ok {
			delivery.Set(key, member)
		}
	}
	if encoded, err := jsonvalue.Marshal(delivery); err == nil {
		completion.InputDelivery = encoded
	}
	return completion
}

// SubagentQueueChange is what a connection exchanges: only changed queue
// entries. Completion replaces a request. Adjacently tagged as
// {"kind": ..., "data": ...}. Decode with DecodeSubagentQueueChange.
//
//sumtype:decl
type SubagentQueueChange interface {
	isSubagentQueueChange()
	RequestID() string
}

type SubagentQueueChangeRequest struct {
	Request SubagentToolRequest
}

type SubagentQueueChangeCompleted struct {
	Completion SubagentCompletion
}

type SubagentQueueChangeRetired struct {
	RequestIDValue string `json:"request_id"`
}

func (SubagentQueueChangeRequest) isSubagentQueueChange()   {}
func (SubagentQueueChangeCompleted) isSubagentQueueChange() {}
func (SubagentQueueChangeRetired) isSubagentQueueChange()   {}

func (c SubagentQueueChangeRequest) RequestID() string   { return c.Request.RequestID }
func (c SubagentQueueChangeCompleted) RequestID() string { return c.Completion.RequestID }
func (c SubagentQueueChangeRetired) RequestID() string   { return c.RequestIDValue }

func (c SubagentQueueChangeRequest) MarshalJSON() ([]byte, error) {
	return transcriptMarshalAdjacent("kind", "request", "data", c.Request)
}

func (c SubagentQueueChangeCompleted) MarshalJSON() ([]byte, error) {
	return transcriptMarshalAdjacent("kind", "completed", "data", c.Completion)
}

func (c SubagentQueueChangeRetired) MarshalJSON() ([]byte, error) {
	type plain SubagentQueueChangeRetired
	return transcriptMarshalAdjacent("kind", "retired", "data", plain(c))
}

func DecodeSubagentQueueChange(data []byte) (SubagentQueueChange, error) {
	var outer struct {
		Kind string          `json:"kind"`
		Data json.RawMessage `json:"data"`
	}
	if err := transcriptStrictDecode(data, &outer, false); err != nil {
		return nil, err
	}
	switch outer.Kind {
	case "request":
		var v SubagentToolRequest
		err := json.Unmarshal(outer.Data, &v)
		return SubagentQueueChangeRequest{v}, err
	case "completed":
		var v SubagentCompletion
		err := json.Unmarshal(outer.Data, &v)
		return SubagentQueueChangeCompleted{v}, err
	case "retired":
		type plain SubagentQueueChangeRetired
		var v plain
		err := transcriptStrictDecode(outer.Data, &v, false)
		return SubagentQueueChangeRetired(v), err
	}
	return nil, transcriptUnknownVariant(outer.Kind, "request", "completed", "retired")
}

type SubagentQueuePage struct {
	Sequence uint64                `json:"sequence"`
	Changes  []SubagentQueueChange `json:"changes"`
	HasMore  bool                  `json:"has_more"`
	// PeerAcceptedRequestIDs are requests a colocated target worker already
	// accepted while they remain queued for the daemon's catch-up. The
	// daemon must keep their mailbox route even before the target's relay
	// protocol is published, so it can never fall back to a turn that would
	// duplicate the message.
	PeerAcceptedRequestIDs []string `json:"peer_accepted_request_ids,omitempty"`
}

func (p *SubagentQueuePage) UnmarshalJSON(data []byte) error {
	var v struct {
		Sequence               uint64            `json:"sequence"`
		Changes                []json.RawMessage `json:"changes"`
		HasMore                bool              `json:"has_more"`
		PeerAcceptedRequestIDs []string          `json:"peer_accepted_request_ids" serde:"default"`
	}
	if err := transcriptStrictDecode(data, &v, false); err != nil {
		return err
	}
	changes := make([]SubagentQueueChange, 0, len(v.Changes))
	for _, raw := range v.Changes {
		change, err := DecodeSubagentQueueChange(raw)
		if err != nil {
			return err
		}
		changes = append(changes, change)
	}
	*p = SubagentQueuePage{Sequence: v.Sequence, Changes: changes, HasMore: v.HasMore, PeerAcceptedRequestIDs: v.PeerAcceptedRequestIDs}
	return nil
}

// SubagentKind orders as declared: worker, reviewer, oracle.
type SubagentKind string

const (
	SubagentKindWorker   SubagentKind = "worker"
	SubagentKindReviewer SubagentKind = "reviewer"
	SubagentKindOracle   SubagentKind = "oracle"
)

// RecoversQuota reports whether managed children of this kind participate
// in automatic quota recovery. Reviewers are excluded because retrying a
// failed review belongs in the review host.
func (k SubagentKind) RecoversQuota() bool {
	return k == SubagentKindWorker || k == SubagentKindOracle
}

// IsHiddenFromAgents is whether this kind is hidden from agent callers.
func (k SubagentKind) IsHiddenFromAgents() bool {
	return k == SubagentKindReviewer || k == SubagentKindOracle
}

// MaxHandbackChars is the maximum report length, counted in Unicode
// characters.
func (k SubagentKind) MaxHandbackChars() int {
	if k == SubagentKindReviewer || k == SubagentKindOracle {
		return MaxAdvisorHandbackChars
	}
	return MaxHandbackChars
}

// RequestKey is the key in the request index; the record keeps the
// caller's original id.
func (k SubagentKind) RequestKey(key string) string {
	if k == "" {
		k = SubagentKindWorker
	}
	return string(k) + ":" + key
}

// OraclePoolDispatchKey identifies a frozen round member in worker commands.
func OraclePoolDispatchKey(owner, request string, ordinal int) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%s\x00%d", owner, request, ordinal)))
	return "oq" + LowerHex(sum[:])[:40]
}

// StartupRequestKey distinguishes startup groups by role without reusing
// the colon separator from RequestKey, which relay command IDs reject.
func (k SubagentKind) StartupRequestKey(key string) string {
	var role string
	switch k {
	case SubagentKindWorker, "":
		role = "worker"
	case SubagentKindReviewer:
		role = "reviewer"
	case SubagentKindOracle:
		role = "oracle"
	default:
		panic(fmt.Sprintf("unclassified subagent kind %q", string(k)))
	}
	return role + "-" + key
}

// subagentRole names what a child is for: orchestrator, reviewer, oracle,
// subtle or straightforward. category is the stored task category, which
// stands in for a task type the record does not carry.
func subagentRole(kind SubagentKind, orchestrator bool, taskType, category *string) string {
	if taskType == nil {
		taskType = category
	}
	switch {
	case orchestrator, taskType != nil && (*taskType == subagentTaskTypeOrchestratorWire || *taskType == string(SubagentTaskTypeOrchestrator)):
		return string(SubagentTaskTypeOrchestrator)
	case kind == SubagentKindReviewer:
		return string(SubagentKindReviewer)
	case kind == SubagentKindOracle, taskType != nil && *taskType == string(SubagentTaskTypeOracle):
		return string(SubagentKindOracle)
	case taskType != nil && *taskType == string(SubagentTaskTypeSubtle):
		return string(SubagentTaskTypeSubtle)
	}
	return string(SubagentTaskTypeStraightforward)
}

// Role is the child's role; see subagentRole.
func (r *SubagentRecord) Role(category *string) string {
	return subagentRole(r.Kind, r.Orchestrator, r.TaskType, category)
}

// Role is the child's role; see subagentRole.
func (m *SubagentMetadata) Role() string {
	return subagentRole(m.Kind, m.Orchestrator, m.TaskType, nil)
}

// SubagentRecord is durable ownership and launch intent for one child
// session.
type SubagentRecord struct {
	// TaskType is the resolved task category used for launch and accounting;
	// absent historically.
	TaskType *string `json:"task_type,omitempty"`
	// SpawnWorktree is the checkout observed before the spawn request; absent
	// for historical records.
	SpawnWorktree   *SpawnWorktree        `json:"spawn_worktree,omitempty"`
	Kind            SubagentKind          `json:"kind" serde:"default"`
	ReviewerLaunch  *ReviewerLaunchConfig `json:"reviewer_launch,omitempty"`
	ChildSessionID  string                `json:"child_session_id"`
	ParentSessionID string                `json:"parent_session_id"`
	TaskName        string                `json:"task_name"`
	ProfileID       string                `json:"profile_id"`
	Model           *string               `json:"model,omitempty"`
	Effort          *string               `json:"effort,omitempty"`
	// WorkingDirectory is the launch directory for the child on the
	// parent's target: absolute, or relative to the parent session's
	// working directory. Empty means the parent's own working directory.
	// The directory must exist; no other restriction applies.
	WorkingDirectory string `json:"working_directory"`
	// InitialPrompt is the complete first prompt after the controller
	// captures requested ranges.
	InitialPrompt string `json:"initial_prompt"`
	RequestKey    string `json:"request_key"`
	CreatedAt     string `json:"created_at"`
	// NoticedTurn is the child turn whose completion notice the parent's
	// transcript has already recorded, so restarts do not repeat the notice.
	// Stored under the historical field name delivered_turn.
	NoticedTurn *uint64 `json:"delivered_turn,omitempty"`
	// ReportedFinish is the last child finish carried by an admitted parent
	// notification. Stored in record_json without changing the database
	// schema.
	ReportedFinish *SubagentFinishIdentity `json:"reported_finish,omitempty"`
	// HandbackTool says whether this child was given the handback tool. It
	// is decided once, when the child is registered. A child recorded before
	// the tool existed reads as false and keeps reporting through its last
	// message.
	HandbackTool bool `json:"handback_tool,omitempty"`
	// Orchestrator says whether this depth-1 worker is an orchestrator that
	// may delegate to depth-2 workers. Stored as supervisor.
	Orchestrator bool `json:"supervisor,omitempty"`
	// ResumeWithParent: the parent suspended this child and should resume
	// it with its own worker.
	ResumeWithParent bool    `json:"resume_with_parent,omitempty"`
	ParkedAt         *string `json:"parked_at,omitempty"`
	AutoSuspended    bool    `json:"auto_suspended,omitempty"`
}

func (r *SubagentRecord) UnmarshalJSON(data []byte) error {
	type plain SubagentRecord
	v := plain{Kind: SubagentKindWorker}
	if err := transcriptStrictDecode(data, &v, true); err != nil {
		return err
	}
	*r = SubagentRecord(v)
	return nil
}

func (r *SubagentRecord) IsChild(sessionID string) bool {
	return r.ChildSessionID == sessionID
}

// StartupGroupID is the stable startup group for this child. The role
// distinguishes requests that reuse the same caller-provided key, and the
// hyphenated role name keeps every derived command ID valid in the relay
// protocol.
func (r *SubagentRecord) StartupGroupID() string {
	return GeneratedPromptSubagentSpawnID(r.Kind.StartupRequestKey(r.RequestKey))
}

// SubagentMetadata is relationship and lifecycle metadata published to
// control surfaces. Complete prompts and reviewer launch configuration
// remain in the store's SubagentRecord; a metadata snapshot cannot create a
// new child launch.
type SubagentMetadata struct {
	// ResumeWithParent is projected from the durable relationship for archive decisions.
	ResumeWithParent bool                    `json:"-"`
	Kind             SubagentKind            `json:"kind" serde:"default"`
	ChildSessionID   string                  `json:"child_session_id"`
	ParentSessionID  string                  `json:"parent_session_id"`
	TaskName         string                  `json:"task_name"`
	ProfileID        string                  `json:"profile_id"`
	Model            *string                 `json:"model,omitempty"`
	Effort           *string                 `json:"effort,omitempty"`
	WorkingDirectory string                  `json:"working_directory"`
	RequestKey       string                  `json:"request_key"`
	CreatedAt        string                  `json:"created_at"`
	NoticedTurn      *uint64                 `json:"delivered_turn,omitempty"`
	ReportedFinish   *SubagentFinishIdentity `json:"reported_finish,omitempty"`
	HandbackTool     bool                    `json:"handback_tool" serde:"default"`
	// Orchestrator is serialized as supervisor and also read as
	// orchestrator.
	Orchestrator  bool    `json:"supervisor,omitempty"`
	ParkedAt      *string `json:"parked_at,omitempty"`
	AutoSuspended bool    `json:"auto_suspended,omitempty"`
	// TaskType is the record's resolved task category; absent historically.
	TaskType *string `json:"task_type,omitempty"`
}

func (m *SubagentMetadata) UnmarshalJSON(data []byte) error {
	type plain SubagentMetadata
	v := plain{Kind: SubagentKindWorker}
	if err := transcriptStrictDecode(data, &v, true, "orchestrator"); err != nil {
		return err
	}
	members, err := transcriptObject(data)
	if err != nil {
		return err
	}
	if alias, ok := members["orchestrator"]; ok {
		if _, named := members["supervisor"]; named {
			return errors.New("duplicate field `supervisor`")
		}
		if err := json.Unmarshal(alias, &v.Orchestrator); err != nil {
			return err
		}
	}
	*m = SubagentMetadata(v)
	return nil
}

func SubagentMetadataFrom(record *SubagentRecord) SubagentMetadata {
	return SubagentMetadata{
		ResumeWithParent: record.ResumeWithParent,
		ParkedAt:         cloneStringPtr(record.ParkedAt),
		AutoSuspended:    record.AutoSuspended,
		Kind:             record.Kind,
		ChildSessionID:   record.ChildSessionID,
		ParentSessionID:  record.ParentSessionID,
		TaskName:         record.TaskName,
		ProfileID:        record.ProfileID,
		Model:            record.Model,
		Effort:           record.Effort,
		WorkingDirectory: record.WorkingDirectory,
		RequestKey:       record.RequestKey,
		CreatedAt:        record.CreatedAt,
		NoticedTurn:      record.NoticedTurn,
		ReportedFinish:   record.ReportedFinish,
		HandbackTool:     record.HandbackTool,
		Orchestrator:     record.Orchestrator,
		TaskType:         record.TaskType,
	}
}

// ApplyTo applies metadata edits without replacing the durable launch intent.
func (m *SubagentMetadata) ApplyTo(record *SubagentRecord) {
	record.Kind = m.Kind
	record.ChildSessionID = m.ChildSessionID
	record.ParentSessionID = m.ParentSessionID
	record.TaskName = m.TaskName
	record.ProfileID = m.ProfileID
	record.Model = m.Model
	record.Effort = m.Effort
	record.WorkingDirectory = m.WorkingDirectory
	record.RequestKey = m.RequestKey
	record.CreatedAt = m.CreatedAt
	record.NoticedTurn = m.NoticedTurn
	record.ReportedFinish = m.ReportedFinish
	record.HandbackTool = m.HandbackTool
	record.Orchestrator = m.Orchestrator
}

// ToRecordView builds a SubagentRecord view for shared validation and
// launch helpers.
func (m *SubagentMetadata) ToRecordView() SubagentRecord {
	return SubagentRecord{
		ParkedAt:         cloneStringPtr(m.ParkedAt),
		AutoSuspended:    m.AutoSuspended,
		ResumeWithParent: false,
		Kind:             m.Kind,
		ReviewerLaunch:   nil,
		ChildSessionID:   m.ChildSessionID,
		ParentSessionID:  m.ParentSessionID,
		TaskName:         m.TaskName,
		ProfileID:        m.ProfileID,
		Model:            m.Model,
		Effort:           m.Effort,
		WorkingDirectory: m.WorkingDirectory,
		InitialPrompt:    "",
		RequestKey:       m.RequestKey,
		CreatedAt:        m.CreatedAt,
		NoticedTurn:      m.NoticedTurn,
		ReportedFinish:   m.ReportedFinish,
		HandbackTool:     m.HandbackTool,
		Orchestrator:     m.Orchestrator,
	}
}

// ValidateSubagentParent is the shared depth-2 delegation invariant
// checked by both State.ValidateSubagent and the controller's sub-agent
// registration.
func ValidateSubagentParent(parentSubagent *SubagentRecord, parentOwnsEnvironment bool, requestedKind SubagentKind, requestedOrchestrator bool) error {
	// The zero kind is the default, a worker.
	if requestedKind == "" {
		requestedKind = SubagentKindWorker
	}
	if requestedOrchestrator && requestedKind != SubagentKindWorker {
		return errors.New("only worker sub-agents can be orchestrators")
	}
	if requestedKind == SubagentKindReviewer {
		return nil
	}
	switch {
	case parentSubagent == nil:
		return nil
	case (parentSubagent.Kind == SubagentKindWorker || parentSubagent.Kind == "") && parentSubagent.Orchestrator:
		if requestedOrchestrator {
			return errors.New("orchestrators cannot spawn nested orchestrators (maximum depth is 2)")
		}
		if requestedKind == SubagentKindOracle && !parentOwnsEnvironment {
			return errors.New("borrowed orchestrators cannot spawn oracles")
		}
		return nil
	}
	return errors.New("sub-agent sessions cannot spawn their own sub-agents")
}

// SubagentStatus is the lifecycle group used by the tool and both user
// interfaces.
type SubagentStatus string

const (
	SubagentStatusPreparing     SubagentStatus = "preparing"
	SubagentStatusRunning       SubagentStatus = "running"
	SubagentStatusInputRequired SubagentStatus = "input_required"
	SubagentStatusCompleted     SubagentStatus = "completed"
	SubagentStatusFailed        SubagentStatus = "failed"
	SubagentStatusInterrupted   SubagentStatus = "interrupted"
	SubagentStatusStopped       SubagentStatus = "stopped"
)

// SubagentMCPServer is the name a worker's sub-agent MCP server is
// registered under in every harness, so its tools reach the model as
// mcp__mj-agents__<tool>.
const SubagentMCPServer = "mj-agents"

// ReviewMCPServer is the name of the separate MCP server that offers the
// before-push review tools, so they reach the model as
// mcp__mj-review__<tool>. Claude loads its tools on demand because they are
// needed only when a push is near.
const ReviewMCPServer = "mj-review"

// ReviewMCPTools are the tools the review server lists, in the order it
// lists them.
var ReviewMCPTools = []string{"request_review", "override_review", "set_baseline"}

// SubagentMcpRole is which tools a worker's mj-agents MCP server offers. A
// parent may delegate, a top-level session without Mjolnir delegation can
// message sessions, and a child also hands its report back. Messaging and
// fetch are common to every role. The review tools belong to the separate
// mj-review server. The zero value is the default, parent.
type SubagentMcpRole string

const (
	SubagentMcpRoleParent SubagentMcpRole = "parent"
	// SubagentMcpRoleOrchestrator is serialized as "supervisor" and also
	// read as "orchestrator"; its ID is "orchestrator".
	SubagentMcpRoleOrchestrator SubagentMcpRole = "orchestrator"
	SubagentMcpRoleMessageOnly  SubagentMcpRole = "message_only"
	SubagentMcpRoleFetchOnly    SubagentMcpRole = "fetch_only"
	SubagentMcpRoleChild        SubagentMcpRole = "child"
)

// UnmarshalJSON also accepts the aliases fixed_parent and orchestrator.
func (r *SubagentMcpRole) UnmarshalJSON(data []byte) error {
	var text string
	if err := json.Unmarshal(data, &text); err != nil {
		return err
	}
	switch role := SubagentMcpRole(text); role {
	case SubagentMcpRoleParent, SubagentMcpRoleMessageOnly, SubagentMcpRoleFetchOnly, SubagentMcpRoleChild:
		*r = role
		return nil
	case "fixed_parent":
		*r = SubagentMcpRoleParent
		return nil
	case "supervisor", SubagentMcpRoleOrchestrator:
		*r = SubagentMcpRoleOrchestrator
		return nil
	}
	return transcriptUnknownVariant(text, "parent", "fixed_parent", "supervisor", "orchestrator", "message_only",
		"fetch_only", "child")
}

// MarshalJSON writes the serde name: the ID, except "supervisor" for the
// orchestrator.
func (r SubagentMcpRole) MarshalJSON() ([]byte, error) {
	if r == SubagentMcpRoleOrchestrator {
		return transcriptMarshal("supervisor")
	}
	return transcriptMarshal(r.ID())
}

// ReviewServerArgs are the arguments that start the mj-review server. Only
// a managed child names its role, which selects its instructions; a
// top-level session's arguments stay as earlier builds wrote them.
func (r SubagentMcpRole) ReviewServerArgs(socket string, harness string) []string {
	args := []string{"worker", "subagent-mcp", "--socket", socket, "--harness", harness, "--review-server"}
	if r == SubagentMcpRoleChild || r == SubagentMcpRoleFetchOnly || r == SubagentMcpRoleOrchestrator {
		args = append(args, "--role", r.ID())
	}
	return args
}

func (r SubagentMcpRole) ID() string {
	if r == "" {
		return string(SubagentMcpRoleParent)
	}
	return string(r)
}

// OffersDecisions reports whether mj-agents lists propose_decision. A nil
// role means no server, while an empty role is the default parent.
func (r *SubagentMcpRole) OffersDecisions() bool {
	return r != nil && (*r == SubagentMcpRoleParent || *r == SubagentMcpRoleMessageOnly || *r == "")
}

// ToolNames are the tools advertised, accepted and allowed by the harness
// for this launch.
func (r SubagentMcpRole) ToolNames(oracle bool, orchestratorsEnabled bool) []string {
	var tools []string
	switch r {
	case SubagentMcpRoleMessageOnly:
		tools = []string{"send_message", "fetch", "read_remote"}
	case SubagentMcpRoleFetchOnly:
		tools = []string{"fetch", "read_remote", "send_message"}
	case SubagentMcpRoleChild:
		tools = []string{"handback", "fetch", "read_remote", "send_message"}
	default:
		tools = []string{"spawn_worker"}
		if r != SubagentMcpRoleOrchestrator && orchestratorsEnabled {
			tools = append(tools, "spawn_orchestrator", "list_targets")
		}
		tools = append(tools, "list_agents", "send_message", "close", "fetch", "read_remote")
	}
	if r.OffersDecisions() {
		tools = append(tools, "propose_decision", "append_decision_context", "withdraw_decision")
	}
	// Only workspace owners get this launch grant. An owning orchestrator
	// with workers turned off uses the handback-only child role.
	if oracle {
		tools = append(tools, "ask_oracle")
	}
	if r == SubagentMcpRoleOrchestrator {
		tools = append(tools, "handback")
	}
	return tools
}

func (r SubagentMcpRole) String() string { return r.ID() }

// ParseSubagentMcpRole is Rust's FromStr.
func ParseSubagentMcpRole(value string) (SubagentMcpRole, error) {
	switch value {
	case "parent", "fixed_parent":
		return SubagentMcpRoleParent, nil
	case "orchestrator", "supervisor":
		return SubagentMcpRoleOrchestrator, nil
	case "message_only":
		return SubagentMcpRoleMessageOnly, nil
	case "fetch_only":
		return SubagentMcpRoleFetchOnly, nil
	case "child":
		return SubagentMcpRoleChild, nil
	}
	return "", fmt.Errorf("unknown sub-agent MCP role %s", strconv.Quote(value))
}

// SubagentHandbackReminderText is the reminder itself, sent as an ordinary
// prompt so the child's transcript shows it. A turn can end before the task
// is done (a harness failure, a question in plain text), so the reminder
// must not order a child that has not finished to stop: that turned a
// failed first turn into an empty report (issue 1217). (Rust
// HANDBACK_REMINDER_TEXT, prefixed because relay/snapshot has one.)
const SubagentHandbackReminderText = "[handback reminder] Your turn ended without delivering a report. If your assigned task is finished, call the mj-agents handback tool now with your full report, then stop. If it is not finished, continue working on it, and hand back when it is done."

// HandbackReportRules is a child's delegated authority and reporting
// requirements. Shared by the first-prompt note, the child's server
// instructions and the handback tool description, so the three cannot
// drift apart.
var HandbackReportRules = fmt.Sprintf(
	"Your parent reads your report, at most %d characters for workers or %d for oracles and reviewers: outcome, changed files, evidence paths, mechanical fixes, what needs a decision, and failures. For each failing test give its name, a one-line reason and the path of its log. Put longer logs, tables and findings in your report directory; list their paths instead. Keep text evidence here, not build outputs, binaries or downloads. Handback is refused above the directory's byte limit. Fix compile, lint and format errors and tests your changes break; list each fix in one report line. Complete the assigned outcome within the parent's agreed design and constraints. Resolve routine implementation details and perform necessary supporting work, including edits and tests in files not named. Named files are starting pointers unless explicitly declared an ownership boundary. Respect read-only assignments, explicit exclusions, and other agents' ownership; do not overwrite concurrent changes. Ask the parent before changing agreed behavior or design, introducing an unapproved public or persisted contract change, crossing an ownership boundary, or taking an action outside delegated authority. Changes already required by the assignment, including contract or epoch changes, need no duplicate approval. Report unrelated baseline failures and continue independent assigned work. Send your parent no progress updates; each costs it a turn. When blocked on a parent decision, hand back the question and decisive evidence. The parent owns consequential design decisions and final acceptance. A question you ask is sent to your parent and closed right away; its answer arrives as a message.",
	SubagentKindWorker.MaxHandbackChars(),
	SubagentKindOracle.MaxHandbackChars(),
)

// ReadOnlyTaskScope: assignment safety scope also applies when an adapter
// cannot receive standing instructions.
const ReadOnlyTaskScope = "This is a read-only consultation: do not edit files, build, or run tests."

// ReportDirectoryNote is the per-task directory note; the standing role
// contract travels separately.
func ReportDirectoryNote(reportDir string) string {
	return "Your report directory is " + reportDir + "."
}

// HandbackPromptNote is what a child's first prompt opens with when it has
// the tool. It leads the prompt rather than trailing a parent's long
// instructions, where live runs showed children skipping it. reportDir is
// the directory Mjolnir created for this child's files. The sentence about
// long waits is here and not in HandbackReportRules because those rules
// already fill the length the harnesses keep of a tool description and of
// server instructions.
func HandbackPromptNote(reportDir string) string {
	return "You are a Mjolnir sub-agent. Finish every task by calling the mj-agents handback tool with your report: the session that started you reads only that report, not the rest of this conversation. When your assignment needs the result of a build, test run or other long command, wait for it to finish: a long wait is not a reason to hand back. Your report directory is " +
		reportDir + ". " + HandbackReportRules
}

// HandbackReminderGraceMs is how long a sent reminder may be neither
// queued, running nor finished before the child's report stops waiting for
// it. Someone removed it from the queue, or it never reached the child;
// either way it is not coming.
const HandbackReminderGraceMs int64 = 30_000

// MaxHandbackChars is the longest ordinary worker report a handback or
// notification includes. Details belong in files in the child's report
// directory.
const MaxHandbackChars = 4_000

// MaxAdvisorHandbackChars: oracles and reviewers return complete advice and
// findings in one handback.
const MaxAdvisorHandbackChars = 64 * 1024

// ReportRootDir is the directory under a parent's workspace root that holds
// its children's report directories, outside every repository.
const ReportRootDir = ".mj-agents"

// ProjectReportRootDir: for a session whose workspace root is not
// Mjolnir's (a bare project), the report root sits inside the project,
// under a path its info/exclude lists.
const ProjectReportRootDir = ".mj/agents"

// ArchiveReportDir is the archive prefix for the report files a checkpoint
// carries.
const ArchiveReportDir = "mj-agent-reports"

// MaxCheckpointReportBytes is the most sub-agent report bytes one
// checkpoint carries. Reports are the details a child's short handback
// points to, so a checkpoint keeps the newest files up to this bound rather
// than failing over them.
const MaxCheckpointReportBytes uint64 = 64 * 1024 * 1024

// ChildReportDirEnv and ChildReportLimitEnv are the controller-authored
// launch environment used by every child's MCP server.
const ChildReportDirEnv = "MJ_CHILD_REPORT_DIR"
const ChildReportLimitEnv = "MJ_CHILD_REPORT_LIMIT_BYTES"

// MaxChildReportBytes is the most bytes one child's report directory may
// hold when it hands back: an equal share of MaxCheckpointReportBytes for
// each child that can run at once, so the live children's reports fit in
// one checkpoint.
func MaxChildReportBytes(maxConcurrentChildren int) uint64 {
	return MaxCheckpointReportBytes / uint64(max(maxConcurrentChildren, 1))
}

// BoundedReport cuts text to MaxHandbackChars characters, saying how much
// was left out and how the parent can get it. Returns the text and whether
// it was cut.
func BoundedReport(text string) (string, bool) {
	return boundedReportWithRecovery(text, SubagentKindWorker.MaxHandbackChars(),
		"use send_message to ask the child to write the details to files in its report directory and send you the paths")
}

// BoundedOracleReport bounds an oracle answer while keeping its recovery
// channel in the oracle.
func BoundedOracleReport(text string) (string, bool) {
	return boundedReportWithRecovery(text, SubagentKindOracle.MaxHandbackChars(),
		"use ask_oracle to ask for the rest; the oracle keeps its context")
}

func boundedReportWithRecovery(text string, maximum int, recovery string) (string, bool) {
	characters := []rune(text)
	if len(characters) <= maximum {
		return text, false
	}
	return fmt.Sprintf("%s\n[truncated: %d more characters; %s]",
		string(characters[:maximum]), len(characters)-maximum, recovery), true
}

// HoldGiveUpMs is how long Mjolnir holds a child that ended its turn to wait
// for processes it started before asking it to hand back what it has. The
// user chose 30 minutes on 2026-11-16: the measured 90th percentile of
// background work that agents waited for was 30 minutes (1,057 tasks since
// 2026-11-01; 99th percentile 115 minutes), and a longer run survives
// because a park waits for the parent's next turn, in which the parent can
// tell the child to continue.
const HoldGiveUpMs int64 = 30 * 60 * 1000

// HoldFollowUpKind is which follow-up prompt Mjolnir sends a child it is
// holding while the child waits for its own background processes.
type HoldFollowUpKind string

const (
	// HoldFollowUpKindProcessesExited: every process the child was waiting
	// for has exited.
	HoldFollowUpKindProcessesExited HoldFollowUpKind = "processes_exited"
	// HoldFollowUpKindGiveUp: the child waited HoldGiveUpMs and should hand
	// back what it has.
	HoldFollowUpKindGiveUp HoldFollowUpKind = "give_up"
)

// IsHandbackReminder reports whether a command id names the prompt that
// reminds a child to hand back its report, which is how ReportStateOf tells
// it from the task it follows up.
func IsHandbackReminder(commandID string) bool {
	_, ok := GeneratedPromptHandbackReminder.Suffix(CarriedCommand(commandID))
	return ok
}

// subagentParseU64 is Rust's str::parse::<u64>: ASCII digits after an
// optional "+", fitting a u64.
func subagentParseU64(text string) (uint64, bool) {
	digits := strings.TrimPrefix(text, "+")
	if digits == "" || strings.HasPrefix(digits, "+") || strings.HasPrefix(digits, "-") {
		return 0, false
	}
	value, err := strconv.ParseUint(digits, 10, 64)
	return value, err == nil
}

// HandbackReminderCommandID is the command id of the handback reminder for
// the turn that finished at completedOrdinal. The id is deterministic so a
// reminder is sent at most once per turn, and RemindedTurnOrdinal reads it
// back.
func HandbackReminderCommandID(completedOrdinal uint64) string {
	return GeneratedPromptHandbackReminder.CommandID(completedOrdinal)
}

// RemindedTurnOrdinal is the ordinal at which the reminded turn finished,
// when commandID names a handback reminder.
func RemindedTurnOrdinal(commandID string) (uint64, bool) {
	suffix, ok := GeneratedPromptHandbackReminder.Suffix(CarriedCommand(commandID))
	if !ok {
		return 0, false
	}
	return subagentParseU64(suffix)
}

func (k HoldFollowUpKind) prompt() GeneratedPrompt {
	if k == HoldFollowUpKindGiveUp {
		return GeneratedPromptHoldGiveUp
	}
	return GeneratedPromptHoldWake
}

// HoldFollowUpCommandID is the deterministic command id of the follow-up of
// kind for the reminder turn that finished at reminderCompletedOrdinal. The
// id makes a retry idempotent and lets a restarted daemon see what it
// already sent.
func HoldFollowUpCommandID(kind HoldFollowUpKind, reminderCompletedOrdinal uint64) string {
	return kind.prompt().CommandID(reminderCompletedOrdinal)
}

// HoldFollowUpOf is the kind and reminder-turn ordinal a hold follow-up
// command id names.
func HoldFollowUpOf(commandID string) (HoldFollowUpKind, uint64, bool) {
	carried := CarriedCommand(commandID)
	for _, kind := range []HoldFollowUpKind{HoldFollowUpKindProcessesExited, HoldFollowUpKindGiveUp} {
		suffix, ok := kind.prompt().Suffix(carried)
		if !ok {
			continue
		}
		if ordinal, ok := subagentParseU64(suffix); ok {
			return kind, ordinal, true
		}
	}
	return "", 0, false
}

// SubagentHandback is a report a child handed back during the turn
// CommandID names.
type SubagentHandback struct {
	CommandID    string `json:"command_id"`
	Message      string `json:"message"`
	RecordedAtMs int64  `json:"recorded_at_ms"`
}

func (h *SubagentHandback) UnmarshalJSON(data []byte) error {
	type plain SubagentHandback
	return transcriptStrictDecode(data, (*plain)(h), false)
}

// Answers reports whether this report answers the turn commandID names. A
// report from an earlier or later task of the same child answers none of
// the others.
func (h *SubagentHandback) Answers(commandID string) bool {
	return ReportAnswers(h.CommandID, commandID)
}

// ReportAnswers reports whether a report recorded for reportCommandID
// answers the turn commandID names; a restart continuation is the turn it
// carries out.
func ReportAnswers(reportCommandID, commandID string) bool {
	return CarriedCommand(reportCommandID) == CarriedCommand(commandID)
}

// HandbackReminder is the reminder Mjolnir sent after the turn
// ForCommandID ended without a report. CommandID is the reminder prompt's
// own command.
type HandbackReminder struct {
	CommandID    string `json:"command_id"`
	ForCommandID string `json:"for_command_id"`
	SentAtMs     int64  `json:"sent_at_ms"`
}

func (r *HandbackReminder) UnmarshalJSON(data []byte) error {
	type plain HandbackReminder
	return transcriptStrictDecode(data, (*plain)(r), false)
}

// SubagentReport is everything recorded about one child's report. Each part
// keeps only its latest value: a report answers the newest task, and each
// task gets at most one reminder.
type SubagentReport struct {
	Handback *SubagentHandback `json:"handback"`
	Reminder *HandbackReminder `json:"reminder"`
	// ReminderFailedFor is the turn whose reminder could not be sent.
	ReminderFailedFor *string `json:"reminder_failed_for"`
	// AwaitedOrdinal is the acceptance ordinal of the newest prompt the
	// parent gave this child. The child has not answered it until a finished
	// turn reaches it.
	AwaitedOrdinal *uint64 `json:"awaited_ordinal,omitempty"`
	// ReportDir is the absolute directory on the parent's target where this
	// child writes the details its report points to.
	ReportDir *string `json:"report_dir,omitempty"`
}

// AwaitingPrompt reports whether the parent's newest prompt has yet to be
// answered: no finished turn has reached its acceptance ordinal. The store
// learns of a new turn a moment after the prompt is accepted, and in that
// gap an idle child would otherwise read as finished with the previous
// turn's report, or none.
func AwaitingPrompt(awaitedOrdinal *uint64, lastTurn *MaterializedTurnOutcome) bool {
	return awaitedOrdinal != nil && (lastTurn == nil || !lastTurn.Answers(*awaitedOrdinal))
}

// FailedTurn is how a child's last finished turn failed, if it did:
// "interrupted" for a cancelled or interrupted turn, "failed" for an error,
// a refusal or a quota stop, with the most specific reason recorded. A turn
// that finished or stopped to ask for input did not fail.
func FailedTurn(turn *MaterializedTurnOutcome, lastMessage *string) (state string, reason string, failed bool) {
	var fallback string
	switch outcome := turn.Outcome.(type) {
	case TurnOutcomeKindCompleted:
		switch ClassifyPromptCompletion(outcome.StopReason) {
		case PromptCompletionFinished, PromptCompletionInputRequired:
			return "", "", false
		case PromptCompletionCancelled:
			state, fallback = "interrupted", "the turn was cancelled"
		default:
			state, fallback = "failed", "the turn ended with stop reason "+debugString(outcome.StopReason)
		}
	case TurnOutcomeKindInterrupted:
		state, fallback = "interrupted", outcome.Message
	case TurnOutcomeKindRejected:
		state, fallback = "failed", outcome.Message
	default:
		return "", "", false
	}
	switch {
	case turn.Diagnostic != nil && strings.TrimSpace(turn.Diagnostic.Message) != "":
		reason = turn.Diagnostic.Message
	case lastMessage != nil && strings.TrimSpace(*lastMessage) != "":
		reason = *lastMessage
	default:
		reason = fallback
	}
	return state, reason, true
}

// TurnFailedOnLogin reports whether a child's last finished turn reported
// an authentication failure. The diagnostic indicates it (an error kind
// such as Codex's unauthorized, or an auth failure sentence), or the turn
// failed with such a sentence as its reason. A usage limit is never one.
//
// Only the recorded failure is read, never the child's own messages: a
// child may well be writing about authentication errors.
func TurnFailedOnLogin(turn *MaterializedTurnOutcome) bool {
	if turn.Diagnostic != nil && TurnDiagnosticReportsAuthFailure(turn.Diagnostic) {
		return true
	}
	state, reason, failed := FailedTurn(turn, nil)
	return failed && state == "failed" && TextReportsAuthFailure(reason)
}

// WakeFailureKind is the "kind" tag of a WakeFailure.
type WakeFailureKind string

const WakeFailureAuthentication WakeFailureKind = "authentication"

// WakeFailure is authentication evidence from a wake that staged an
// identifiable login. Its only variant is authentication, so it is one
// struct with its tag.
type WakeFailure struct {
	Kind        WakeFailureKind
	ProfileID   string
	StagedLogin LoginFingerprint
}

func (f WakeFailure) MarshalJSON() ([]byte, error) {
	kind := f.Kind
	if kind == "" {
		kind = WakeFailureAuthentication
	}
	return transcriptMarshalTagged("kind", string(kind), struct {
		ProfileID   string           `json:"profile_id"`
		StagedLogin LoginFingerprint `json:"staged_login"`
	}{f.ProfileID, f.StagedLogin})
}

func (f *WakeFailure) UnmarshalJSON(data []byte) error {
	tag, err := transcriptTag(data, "kind", "WakeFailure")
	if err != nil {
		return err
	}
	if WakeFailureKind(tag) != WakeFailureAuthentication {
		return transcriptUnknownVariant(tag, "authentication")
	}
	// An interface field cannot be filled by encoding/json: the fingerprint
	// goes through its own decoder.
	var v struct {
		ProfileID   string          `json:"profile_id"`
		StagedLogin json.RawMessage `json:"staged_login"`
	}
	if err := transcriptStrictDecode(data, &v, false, "kind"); err != nil {
		return err
	}
	login, err := UnmarshalLoginFingerprint(v.StagedLogin)
	if err != nil {
		return err
	}
	*f = WakeFailure{Kind: WakeFailureAuthentication, ProfileID: v.ProfileID, StagedLogin: login}
	return nil
}

const wakeFailureSeparator = "\nMjolnir wake evidence: "

// Encode keeps the existing human-readable detail first for older readers.
func (f *WakeFailure) Encode(detail string) (string, error) {
	evidence, err := transcriptMarshal(f)
	if err != nil {
		return "", err
	}
	return detail + wakeFailureSeparator + string(evidence), nil
}

// WakeFailureDecode splits a wake error into its detail and evidence.
func WakeFailureDecode(text string) (string, *WakeFailure) {
	index := strings.LastIndex(text, wakeFailureSeparator)
	if index < 0 {
		return text, nil
	}
	var failure WakeFailure
	if json.Unmarshal([]byte(text[index+len(wakeFailureSeparator):]), &failure) != nil {
		return text, nil
	}
	return text[:index], &failure
}

// FailedChildCloseGuidance is guidance for a parent whose child's lifecycle
// is in Error.
const FailedChildCloseGuidance = "Use close to close this child, then spawn a replacement if needed."

const PendingEc2AutoResumeGuidance = "This child's EC2 Spot host was interrupted and automatic resume onto the replacement host is queued. Wait for it to resume instead of closing it, or check list_agents for status."

// LoginInvalidReason is what a parent agent is told about a child that
// failed because the provider refused its profile's login. It is text for an
// agent, so it stays English.
func LoginInvalidReason(profileID string) string {
	return fmt.Sprintf("the provider refused this login (not a task error); it stays unavailable until repaired with `%s`, then spawn again", MjCommand("login --profile "+profileID))
}

// LoginInvalidWords is what a person is told about a profile whose login the
// provider refused: why a draw left it out, or why a Move was refused.
func LoginInvalidWords(profileID string) l10n.Message {
	return l10n.Msg("the provider refused this login; run `%s` to sign in again", MjCommand("login --profile "+profileID))
}

// Liveness is what a caller knows of the processes a child's last turn left
// running. "No worker to ask" is not "nothing is running": a reader that
// cannot reach the child's worker must not report a child that may be
// waiting.
//
// The zero value is unknown: the child's worker is not attached to this
// reader. Known is the connected worker's publication, with a nil Liveness
// when it publishes none (no processes were left, or the worker predates
// protocol 67).
type Liveness struct {
	Known    bool
	Liveness *WorkLiveness
}

// ReportState is where a child's report stands after its last finished turn.
//
//sumtype:decl
type ReportState interface {
	isReportState()
}

// ReportStateDelivered: the child handed back this report for its last turn.
type ReportStateDelivered struct {
	Message string
}

// ReportStatePending: the child owes a report. Remind says no reminder has
// been sent for this turn yet; otherwise one is on its way.
type ReportStatePending struct {
	Remind bool
}

// ReportStateHeld: the child ended its reminder turn without a report while
// processes it started are still running (or just exited): it is waiting,
// not done. No report is owed to the parent and the child is not parked.
type ReportStateHeld struct {
	// SinceMs is when the reminder turn ended, which is when the hold began,
	// on the worker's clock.
	SinceMs int64
	// WaitingOn is the processes the child waits on, rendered one per line.
	WaitingOn []string
	// FollowUp is the follow-up prompt due now, if any. Nil while still waiting.
	FollowUp *HoldFollowUpKind
}

// ReportStateFallback: no handback is coming: report the turn's last
// message, as before.
type ReportStateFallback struct{}

func (ReportStateDelivered) isReportState() {}
func (ReportStatePending) isReportState()   {}
func (ReportStateHeld) isReportState()      {}
func (ReportStateFallback) isReportState()  {}

// RunningProcessLines lists the processes a finished turn's work facts list
// as running, one per line.
func RunningProcessLines(facts *WorkFacts) []string {
	processes := facts.Processes.Known()
	if processes == nil {
		return []string{}
	}
	lines := make([]string, 0, len(processes.Shown)+1)
	for i := range processes.Shown {
		lines = append(lines, RenderProcess(&processes.Shown[i]))
	}
	if processes.Omitted > 0 {
		lines = append(lines, fmt.Sprintf("and %d more", processes.Omitted))
	}
	return lines
}

// subagentTurnFinished reports a turn that completed normally.
func subagentTurnFinished(turn *MaterializedTurnOutcome) bool {
	completed, ok := turn.Outcome.(TurnOutcomeKindCompleted)
	return ok && ClassifyPromptCompletion(completed.StopReason) == PromptCompletionFinished
}

// ReportStateOf is the rule for a child's report, shared by notifications,
// session waiting and the reminder. (Rust report_state; renamed because
// ReportState is the type.)
//
// inFlight names the commands queued or running on the child, so a sent
// reminder is known to be on its way. A child without the tool, and a turn
// that did not finish normally, fall back to the last message; a child that
// already had its one reminder does too, unless the reminder turn ended
// with processes the child started still alive (liveness names that turn):
// then the child is held, see ReportStateHeld. A worker that publishes no
// liveness never holds a child. The worker also says when the hold has lasted
// long enough; nowMs judges only the reminder's grace period, which this
// host's clock recorded.
func ReportStateOf(
	handbackTool bool,
	report *SubagentReport,
	lastTurn *MaterializedTurnOutcome,
	liveness *Liveness,
	inFlight []string,
	nowMs int64,
) ReportState {
	if !handbackTool || lastTurn == nil {
		return ReportStateFallback{}
	}
	turn := lastTurn
	if report.Handback != nil && report.Handback.Answers(turn.CommandID) {
		return ReportStateDelivered{Message: report.Handback.Message}
	}
	finished := subagentTurnFinished(turn)
	reminderFailed := report.ReminderFailedFor != nil && *report.ReminderFailedFor == turn.CommandID
	// A follow-up the worker refused as stale ends the hold: the child's last
	// message is reported.
	if finished && IsHandbackReminder(turn.CommandID) && !reminderFailed {
		for _, kind := range []HoldFollowUpKind{HoldFollowUpKindProcessesExited, HoldFollowUpKindGiveUp} {
			if slices.Contains(inFlight, HoldFollowUpCommandID(kind, turn.CompletedOrdinal)) {
				return ReportStatePending{Remind: false}
			}
		}
		// Nobody can say whether the child still waits: not an ending.
		if !liveness.Known {
			return ReportStatePending{Remind: false}
		}
		known := liveness.Liveness
		if known == nil || known.CompletedOrdinal != turn.CompletedOrdinal {
			return ReportStateFallback{}
		}
		var followUp *HoldFollowUpKind
		switch {
		case known.Alive == 0:
			kind := HoldFollowUpKindProcessesExited
			followUp = &kind
		case known.WaitedOut != nil && *known.WaitedOut:
			kind := HoldFollowUpKindGiveUp
			followUp = &kind
		}
		waitingOn := []string{}
		if turn.WorkFacts != nil {
			waitingOn = RunningProcessLines(turn.WorkFacts)
		}
		return ReportStateHeld{
			SinceMs:   turn.CompletedAtMs,
			WaitingOn: waitingOn,
			FollowUp:  followUp,
		}
	}
	if kind, _, ok := HoldFollowUpOf(turn.CommandID); !finished || IsHandbackReminder(turn.CommandID) ||
		(ok && kind == HoldFollowUpKindGiveUp) || reminderFailed {
		return ReportStateFallback{}
	}
	reminder := report.Reminder
	if reminder == nil || reminder.ForCommandID != turn.CommandID {
		return ReportStatePending{Remind: true}
	}
	if slices.Contains(inFlight, reminder.CommandID) ||
		SaturatingSubInt64(nowMs, reminder.SentAtMs) < HandbackReminderGraceMs {
		return ReportStatePending{Remind: false}
	}
	return ReportStateFallback{}
}

// StoppedSubagent is a sub-agent that Mjolnir stopped when its parent was
// suspended. The parent's record keeps one of these per child until the
// parent's model has been told, on the first prompt after the parent
// resumes.
type StoppedSubagent struct {
	ChildSessionID string `json:"child_session_id"`
	// Title is the child's listed title when it was stopped.
	Title string `json:"title"`
	// Task is one line of the task the parent gave it, when the spawn
	// recorded one.
	Task *string `json:"task,omitempty"`
	// HandedBack says whether the child had handed back its report for the
	// parent's newest task; see HasHandedBack.
	HandedBack bool `json:"handed_back"`
}

func (s *StoppedSubagent) UnmarshalJSON(data []byte) error {
	type plain StoppedSubagent
	return transcriptStrictDecode(data, (*plain)(s), false)
}

// StoppedOracleID is the key under which a stopped oracle is kept in the
// parent's stopped list. It stands in for the oracle's session ID, so that
// ID never reaches the primary: the list is rendered into its prompt
// context.
const StoppedOracleID = "oracle"

// StoppedOracleLine is the one line a primary is told when its oracle was
// stopped.
const StoppedOracleLine = "The oracle was stopped. If you were waiting for its answer, ask again; a fresh oracle will answer."

// StoppedSubagentOracle is the list entry for a stopped oracle: no session
// ID and no prompt.
func StoppedSubagentOracle() StoppedSubagent {
	return StoppedSubagent{ChildSessionID: StoppedOracleID, Title: "oracle", HandedBack: true}
}

// IsOracle reports whether this entry is the stopped oracle, which is
// rendered as StoppedOracleLine and never as a child.
func (s *StoppedSubagent) IsOracle() bool { return s.ChildSessionID == StoppedOracleID }

// InPlaceSubagent is a child whose parent remains live across an in-place
// harness swap.
type InPlaceSubagent struct {
	ChildSessionID string
	// Name is the child's name as the session list shows it.
	Name  string
	State InPlaceSubagentState
}

type InPlaceSubagentState string

const (
	InPlaceSubagentStateRunning InPlaceSubagentState = "running"
	InPlaceSubagentStateParked  InPlaceSubagentState = "parked"
)

func (s InPlaceSubagentState) label() string { return string(s) }

// InPlaceSubagentsTag is the reserved hidden-context tag for children
// retained across an in-place swap.
const InPlaceSubagentsTag = "mj-in-place-subagents"

func safeSubagentName(name string) string {
	return strings.ReplaceAll(strings.ReplaceAll(BoundedOneLine(name, StoppedTaskChars), "<", "‹"), ">", "›")
}

// InPlaceSubagentsPromptContext is the hidden instructions for the first
// prompt after an in-place swap. The new harness has no outstanding tool
// call stack from the old harness process.
func InPlaceSubagentsPromptContext(children []InPlaceSubagent) (string, bool) {
	if len(children) == 0 {
		return "", false
	}
	lines := []string{
		"<" + InPlaceSubagentsTag + ">",
		"These sub-agents remain attached to this session after its in-place harness swap:",
	}
	for _, child := range children {
		lines = append(lines, fmt.Sprintf("- %s (child_session_id %s; %s)",
			safeSubagentName(child.Name), child.ChildSessionID, child.State.label()))
	}
	lines = append(lines,
		"Any wait that was in progress during the swap was interrupted; reissue wait without arguments to collect reports from these children.",
		"Before resending a message, call list_agents and check pending_messages so you do not send it twice.",
		"</"+InPlaceSubagentsTag+">")
	return strings.Join(lines, "\n"), true
}

// InPlaceSubagentsNotice is the conversation line that tells the person the
// same children are still live.
func InPlaceSubagentsNotice(children []InPlaceSubagent) (l10n.Message, bool) {
	if len(children) == 0 {
		return l10n.Message{}, false
	}
	return l10n.CountMsg(len(children),
		"In-place harness swap kept %d sub-agent attached. Any wait in progress was interrupted; reissue wait without arguments to collect reports. Check list_agents for pending_messages before resending a message.",
		"In-place harness swap kept %d sub-agents attached. Any wait in progress was interrupted; reissue wait without arguments to collect reports. Check list_agents for pending_messages before resending a message.",
		len(children)), true
}

// StoppedTaskChars is the longest task line a StoppedSubagent keeps, in
// characters.
const StoppedTaskChars = 160

// handbackNoteOpening is how HandbackPromptNote begins, whatever directory
// it names.
const handbackNoteOpening = "You are a Mjolnir sub-agent. "

// TaskSummary is one line of the task a parent gave a child, from the
// child's first prompt: the parent's instructions without the handback note
// Mjolnir puts before them, and without the context and file ranges the
// parent attached after them. reportDir is the directory that note names,
// when one was recorded.
func TaskSummary(initialPrompt string, reportDir *string) (string, bool) {
	task := initialPrompt
	if reportDir != nil {
		if rest, ok := strings.CutPrefix(task, ReportDirectoryNote(*reportDir)); ok {
			if rest, ok := strings.CutPrefix(rest, "\n\n"); ok {
				task = rest
			}
		}
	}
	stripped := false
	if reportDir != nil {
		if rest, ok := strings.CutPrefix(task, HandbackPromptNote(*reportDir)); ok {
			if rest, ok := strings.CutPrefix(rest, "\n\n"); ok {
				task = rest
				stripped = true
			}
		}
	}
	if !stripped && strings.HasPrefix(task, handbackNoteOpening) {
		if _, rest, ok := strings.Cut(task, "\n\n"); ok {
			task = rest
		}
	}
	if rest, ok := strings.CutPrefix(task, ReadOnlyTaskScope); ok {
		if rest, ok := strings.CutPrefix(rest, "\n\n"); ok {
			task = rest
		}
	}
	for _, attachment := range []string{"\n\n<parent_context>", "\n\n--- source "} {
		if instructions, _, ok := strings.Cut(task, attachment); ok {
			task = instructions
		}
	}
	line := strings.Join(strings.FieldsFunc(task, unicode.IsSpace), " ")
	if line == "" {
		return "", false
	}
	characters := []rune(line)
	if len(characters) <= StoppedTaskChars {
		return line, true
	}
	kept := string(characters[:StoppedTaskChars-1])
	return strings.TrimRightFunc(kept, unicode.IsSpace) + "…", true
}

// StoppedSubagentsTag is the tag of the hidden block that tells a resumed
// parent's model which sub-agents its suspend stopped. It is a reserved mj-
// block, so the relay's StripHiddenPromptContext removes it wherever a
// harness copied the prompt into text a person sees.
const StoppedSubagentsTag = "mj-stopped-subagents"

// StoppedSubagentsPromptContext is the hidden context the first prompt
// after a parent resumes carries when its suspend stopped sub-agents: one
// line per child, then what the model should do about them. False when
// nothing was stopped.
func StoppedSubagentsPromptContext(stopped []StoppedSubagent) (string, bool) {
	if len(stopped) == 0 {
		return "", false
	}
	oracleStopped, children := subagentSplitOracle(stopped)
	if len(children) == 0 {
		return "<" + StoppedSubagentsTag + ">\n" + StoppedOracleLine + "\n</" + StoppedSubagentsTag + ">", true
	}
	total := len(children)
	notHandedBack := 0
	for _, child := range children {
		if !child.HandedBack {
			notHandedBack++
		}
	}
	lines := []string{
		"<" + StoppedSubagentsTag + ">",
		fmt.Sprintf("Mjolnir stopped %s when this session was suspended:", Counted(total, "sub-agent", "sub-agents")),
	}
	for _, child := range children {
		task := ""
		if child.Task != nil {
			task = ", task: " + *child.Task
		}
		handedBack := "had not handed back"
		if child.HandedBack {
			handedBack = "had handed back"
		}
		lines = append(lines, fmt.Sprintf("- \"%s\" (child_session_id %s)%s; %s",
			child.Title, child.ChildSessionID, task, handedBack))
	}
	var outcome string
	switch {
	case total == 1 && notHandedBack == 1:
		outcome = "Its work was not handed back; spawn it again if you still need it."
	case total == 1:
		outcome = "It had handed back its report before it was stopped."
	case notHandedBack == 0:
		outcome = "Each had handed back its report before it was stopped."
	case total == notHandedBack:
		outcome = "Their work was not handed back; spawn them again if you still need it."
	default:
		outcome = "The work of those that had not handed back was lost; spawn them again if you still need it."
	}
	lines = append(lines, outcome,
		"A stopped sub-agent no longer exists: wait, send_message and close cannot reach it.")
	if oracleStopped {
		lines = append(lines, StoppedOracleLine)
	}
	lines = append(lines, "</"+StoppedSubagentsTag+">")
	return strings.Join(lines, "\n"), true
}

// subagentSplitOracle reports whether the stopped list holds the oracle and
// returns the other entries.
func subagentSplitOracle(stopped []StoppedSubagent) (bool, []StoppedSubagent) {
	oracleStopped := false
	children := []StoppedSubagent{}
	for i := range stopped {
		if stopped[i].IsOracle() {
			oracleStopped = true
		} else {
			children = append(children, stopped[i])
		}
	}
	return oracleStopped, children
}

// StoppedSubagentsNotice is the conversation line a person sees when a
// parent whose suspend stopped sub-agents resumes. It names only the
// children that had not handed back, since those lost work; the idle ones
// that had are counted. False when nothing was stopped.
func StoppedSubagentsNotice(stopped []StoppedSubagent) (l10n.Message, bool) {
	if len(stopped) == 0 {
		return l10n.Message{}, false
	}
	oracleStopped, children := subagentSplitOracle(stopped)
	notice, ok := stoppedChildrenNotice(children)
	if !oracleStopped {
		return notice, ok
	}
	// The person reads the oracle's line in their language; the agent is
	// told StoppedOracleLine, which stays English.
	oracle := l10n.Msg("The oracle was stopped. If you were waiting for its answer, ask again; a fresh oracle will answer.")
	if ok {
		return l10n.Msg("%s %s", notice, oracle), true
	}
	return oracle, true
}

func stoppedChildrenNotice(stopped []StoppedSubagent) (l10n.Message, bool) {
	if len(stopped) == 0 {
		return l10n.Message{}, false
	}
	var working []string
	for _, child := range stopped {
		if !child.HandedBack {
			working = append(working, "\""+child.Title+"\"")
		}
	}
	idle := len(stopped) - len(working)
	names := strings.Join(working, ", ")
	switch {
	case len(working) == 0:
		return l10n.CountMsg(idle, "Suspend stopped %d idle sub-agent.", "Suspend stopped %d idle sub-agents.", idle), true
	case idle == 0:
		return l10n.CountMsg(len(working), "Suspend stopped %d working sub-agent: %s.", "Suspend stopped %d working sub-agents: %s.",
			len(working), names), true
	}
	return l10n.CountMsg(len(working), "Suspend stopped %d working sub-agent: %s; %s.", "Suspend stopped %d working sub-agents: %s; %s.",
		len(working), names,
		l10n.CountMsg(idle, "%d idle sub-agent was stopped too", "%d idle sub-agents were stopped too", idle)), true
}

// SuspendWarning is what a person is told before a suspend stops
// sub-agents that have not handed back their reports. False when every
// child had handed back: those are stopped without a word, since their
// reports already reached the parent.
func SuspendWarning(notHandedBack int) (string, bool) {
	switch notHandedBack {
	case 0:
		return "", false
	case 1:
		return "1 sub-agent has not handed back; suspending stops it", true
	}
	return fmt.Sprintf("%d sub-agents have not handed back; suspending stops them", notHandedBack), true
}

// SuspendWarningNaming is the same warning naming the children by their
// listed titles, for a person choosing whether to suspend: up to three by
// name, then how many more. The API keeps SuspendWarning's count; only the
// terminal shows this one, in the interface's language.
func SuspendWarningNaming(titles []string) (string, bool) {
	if len(titles) == 0 {
		return "", false
	}
	return l10n.Count(len(titles), "Sub-agent %s has not handed back; suspending stops it",
		"Sub-agents %s have not handed back; suspending stops them", QuotedTitles(titles)), true
}

// QuotedTitles puts titles in quotes, in a sentence: "a", "a" and "b",
// "a", "b" and "c". Past three, the rest are counted: "a", "b", "c" and 2
// more. Only the terminal shows it, in the interface's language.
func QuotedTitles(titles []string) string {
	const named = 3
	var quoted []string
	for i, title := range titles {
		if i == named {
			break
		}
		quoted = append(quoted, l10n.Fc("quoted title", "\"%s\"", title))
	}
	var last string
	if len(titles) > named {
		last = l10n.F("%d more", len(titles)-named)
	} else {
		if len(quoted) == 0 {
			return ""
		}
		last = quoted[len(quoted)-1]
		quoted = quoted[:len(quoted)-1]
	}
	if len(quoted) == 0 {
		return last
	}
	return l10n.F("%s and %s", strings.Join(quoted, ", "), last)
}

// HasHandedBack reports whether a child had handed back its report for the
// parent's newest task: it is not working, a finished turn answers the
// parent's newest prompt, and that answer is final. The answer is the
// report the child handed back, or, for a child without the tool or one
// that ignored its reminder, the last message of a turn that finished
// normally. A turn that failed, was interrupted or stopped to ask a
// question has not handed anything back.
//
// working says the child has a turn running or its execution is not idle.
func HasHandedBack(
	handbackTool bool,
	report *SubagentReport,
	working bool,
	lastTurn *MaterializedTurnOutcome,
	liveness *Liveness,
	nowMs int64,
) bool {
	if lastTurn == nil {
		return false
	}
	if working || AwaitingPrompt(report.AwaitedOrdinal, lastTurn) {
		return false
	}
	switch ReportStateOf(handbackTool, report, lastTurn, liveness, nil, nowMs).(type) {
	case ReportStateDelivered:
		return true
	case ReportStateFallback:
		return subagentTurnFinished(lastTurn)
	case ReportStatePending, ReportStateHeld:
		return false
	}
	panic("unclassified report state")
}

// FailedDeliveryKey is one key per failed request. It must not start with
// `subagent-message-`, which names a parent's message to its child.
func FailedDeliveryKey(parent, child, requestID string) (string, error) {
	encoded, err := SerdeJSON([]any{parent, child, requestID})
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(encoded)
	return "subagent-delivery-failed-" + LowerHex(digest[:]), nil
}

// SubagentReportKey is the stable outbox identity for a child's finished
// turn.
func SubagentReportKey(parent, child string, identity *SubagentFinishIdentity) string {
	encoded, err := SerdeJSON([]any{parent, child, identity})
	if err != nil {
		panic(fmt.Sprintf("finish identity serializes: %v", err))
	}
	digest := sha256.Sum256(encoded)
	return SubagentFinishedKeyPrefix + LowerHex(digest[:])
}

// SubagentFinishedKeyPrefix begins every child finish report key: the plain
// SubagentReportKey and the SubagentUnansweredCorrectionKey.
const SubagentFinishedKeyPrefix = "subagent-finished-"

// IsSubagentFinishedKey reports whether a mailbox event key names a child's
// finish report or its correction. A parent worker pins these delivered keys
// until the daemon retires them, because the daemon may enqueue the same
// report again long after a peer delivery whose acknowledgement was lost.
func IsSubagentFinishedKey(key string) bool {
	return strings.HasPrefix(key, SubagentFinishedKeyPrefix)
}

// SubagentUnansweredCorrectionKey is the stable outbox identity for the
// correction that names a finish's unanswered messages when the child's
// worker may have delivered the plain finish itself.
//
// The prefix stays under subagent-finished- so the report scans that find
// finish rows by that prefix also find corrections. Deriving the key solely
// from (parent, child, identity) keeps it distinct from SubagentReportKey
// while allowing LoadReportMail to look up the current finish's correction
// row without extra stored record state.
func SubagentUnansweredCorrectionKey(parent, child string, identity *SubagentFinishIdentity) string {
	encoded, err := SerdeJSON([]any{"unanswered-correction", parent, child, identity})
	if err != nil {
		panic(fmt.Sprintf("finish identity serializes: %v", err))
	}
	digest := sha256.Sum256(encoded)
	return SubagentFinishedKeyPrefix + "unanswered-" + LowerHex(digest[:])
}

// ValidateHandbackMessage refuses an empty report and one longer than kind
// allows.
func ValidateHandbackMessage(kind SubagentKind, message string) error {
	if strings.TrimSpace(message) == "" {
		return errors.New("a report cannot be empty; call handback with your full report")
	}
	maximum := kind.MaxHandbackChars()
	characters := utf8.RuneCountInString(message)
	if characters > maximum {
		return fmt.Errorf("a report can be at most %d characters and this one has %d. Write the details "+
			"to files in the report directory named in your first prompt, then call "+
			"handback again with a short report that lists their paths", maximum, characters)
	}
	return nil
}

// LocalFinishReceipt records a finished turn a worker reported to its parent
// itself.
type LocalFinishReceipt struct {
	CompletedOrdinal uint64                 `json:"completed_ordinal"`
	CommandID        string                 `json:"command_id"`
	EventKey         string                 `json:"event_key"`
	Identity         SubagentFinishIdentity `json:"identity"`
	// ParentAcceptedOrdinal is the parent's mailbox acceptance ordinal for
	// EventKey, when the peer delivery reported it. The daemon records it on
	// the already-accepted mailbox_outbox row for this finish.
	ParentAcceptedOrdinal *uint64 `json:"parent_accepted_ordinal,omitempty"`
}

func (r *LocalFinishReceipt) UnmarshalJSON(data []byte) error {
	type plain LocalFinishReceipt
	return SerdeDecodeStruct(data, (*plain)(r), false)
}

// CompletedWorkerReportInput is what BuildCompletedWorkerReport reports.
type CompletedWorkerReportInput struct {
	ChildSessionID string
	TaskName       string
	ReportDir      *string
	Output         *string
	ReportSource   string
	Facts          WorkFacts
}

// BuildCompletedWorkerReport is the report of a worker child whose turn
// completed.
func BuildCompletedWorkerReport(input CompletedWorkerReportInput) SubagentFinishedReport {
	var output *string
	truncated := false
	if input.Output != nil {
		text, cut := BoundedReport(*input.Output)
		output = &text
		truncated = cut
	}
	var reportDir *string
	if input.ReportDir != nil {
		dir := *input.ReportDir
		reportDir = &dir
	}
	source := input.ReportSource
	facts := input.Facts
	return SubagentFinishedReport{
		Oracle:         false,
		ChildSessionID: input.ChildSessionID,
		TaskName:       input.TaskName,
		State:          "completed",
		Finished:       true,
		Output:         output,
		ReportDir:      reportDir,
		ReportSource:   &source,
		Truncated:      truncated,
		Facts:          &facts,
	}
}

// IsAutoSuspendedChild identifies a resumable idle suspension.
func IsAutoSuspendedChild(record *SessionRecord, closeKind *CloseKind, autoSuspended bool) bool {
	return record != nil && record.State == SessionStateStopped && autoSuspended && closeKind != nil && *closeKind == CloseKindSuspend
}
func IsAutoSuspendingChild(record *SessionRecord, closeKind *CloseKind, autoSuspended bool) bool {
	return record != nil && (record.State == SessionStateClosing || record.State == SessionStateDestroying) && autoSuspended && (closeKind == nil || *closeKind != CloseKindClose)
}
func CanReceiveChildWorkWithAutoSuspend(record *SessionRecord, closeKind *CloseKind, autoSuspended bool) bool {
	return (record != nil && record.State.CanReceiveChildWork()) || IsAutoSuspendedChild(record, closeKind, autoSuspended) || IsAutoSuspendingChild(record, closeKind, autoSuspended)
}
func ParkedSince(record *SessionRecord, parkedAt *string) (time.Time, string, bool) {
	if record == nil {
		return time.Time{}, "", false
	}
	episode := record.UpdatedAt
	if parkedAt != nil && strings.TrimSpace(*parkedAt) != "" {
		episode = strings.TrimSpace(*parkedAt)
	}
	t, err := time.Parse(time.RFC3339Nano, episode)
	return t, episode, err == nil
}
func RecoverySubagentCloseKind(closeKind *CloseKind, isSubagent, resumeWithParent, autoSuspended bool) (CloseKind, bool) {
	if closeKind != nil {
		return *closeKind, *closeKind == CloseKindClose
	}
	if isSubagent && !resumeWithParent && !autoSuspended {
		return CloseKindClose, true
	}
	return CloseKindSuspend, false
}
func SubagentAutoSuspendBlockedKey(parentSessionID, childSessionID, episode string) string {
	encoded, err := SerdeJSON([]any{parentSessionID, childSessionID, episode})
	if err != nil {
		panic(err)
	}
	digest := sha256.Sum256(encoded)
	return "subagent-auto-suspend-blocked-" + LowerHex(digest[:])
}
func SubagentAutoSuspendBlockedMessage(taskName, childSessionID, reason string) string {
	return fmt.Sprintf("Mjolnir: could not auto-suspend idle orchestrator %s (%s): %s. If finished with this session, call close(child_session_id: %q); close checkpoints tracked commits and discards untracked files.", taskName, childSessionID, reason, childSessionID)
}
