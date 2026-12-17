// Port of mj-core/src/acp/surface.rs.

// Normalized session controls exposed by an ACP agent.
//
// ACP agents can advertise the same user-facing control through configuration
// options, legacy session modes, or provider extensions. This module is the
// single place where Hel turns those protocol surfaces into chat semantics.

package core

import (
	"slices"
	"strings"
	"unicode"

	"github.com/BrokkAi/acp-go/schema"
)

const fastModeConfigID = "fast-mode"
const fastModeOn = "on"
const fastModeOff = "off"

// PlanControl is the ACP call that turns plan mode on or off.
//
//sumtype:decl
type PlanControl interface {
	isPlanControl()
}

type PlanControlSetConfig struct {
	Key   string
	Value string
}

type PlanControlSetSessionMode struct {
	ModeID string
}

// PlanControlRestoreExecutionMode: the worker restores the mode that was
// active before Plan began.
type PlanControlRestoreExecutionMode struct{}

func (PlanControlSetConfig) isPlanControl()            {}
func (PlanControlSetSessionMode) isPlanControl()       {}
func (PlanControlRestoreExecutionMode) isPlanControl() {}

type PlanControlError int

const (
	PlanControlErrorCodexIncompatible PlanControlError = iota
	PlanControlErrorGrokIncompatible
	PlanControlErrorIncompatible
)

// AcpSessionSurface is the ACP controls and commands available to one live
// session.
type AcpSessionSurface struct {
	harnessKind           *HarnessKind
	configOptions         []schema.SessionConfigOption
	sessionModes          *schema.SessionModeState
	currentMode           *string
	agentCommands         []schema.AvailableCommand
	currentModel          *string
	currentEffort         *string
	planModeChangePending bool
}

// AcpSessionSurfaceFromConfiguration builds a surface from projected
// configuration values (decoded JSON values).
func AcpSessionSurfaceFromConfiguration(configuration map[string]any) AcpSessionSurface {
	text := func(key string) *string {
		if value, ok := configuration[key].(string); ok {
			return &value
		}
		return nil
	}
	// Rust: `.get("collaboration_mode").or_else(|| .get("mode")).and_then(as_str)`:
	// a present non-string collaboration_mode hides mode.
	var currentMode *string
	if _, ok := configuration["collaboration_mode"]; ok {
		currentMode = text("collaboration_mode")
	} else {
		currentMode = text("mode")
	}
	return AcpSessionSurface{
		currentMode:   currentMode,
		currentModel:  text("model"),
		currentEffort: text("effort"),
	}
}

func (s *AcpSessionSurface) HarnessKind() *HarnessKind {
	return s.harnessKind
}

func (s *AcpSessionSurface) SetHarnessKind(harnessKind HarnessKind) {
	s.harnessKind = &harnessKind
	s.syncPlanMode()
}

func (s *AcpSessionSurface) SetConfigOptions(options []schema.SessionConfigOption) {
	s.configOptions = slices.Clone(options)
	s.currentModel = ConfigCurrentValue(options, "model")
	s.currentEffort = ConfigCurrentValue(options, "effort")
	s.syncPlanMode()
}

func (s *AcpSessionSurface) setEffectiveSelectors(model, effort *string) {
	s.currentModel = model
	s.currentEffort = effort
}

func (s *AcpSessionSurface) ConfigOptions() []schema.SessionConfigOption {
	return s.configOptions
}

func (s *AcpSessionSurface) SetSessionModes(modes *schema.SessionModeState) {
	// The surface owns its copy, as Rust's by-value Option does:
	// ApplyCurrentModeUpdate writes into it.
	if modes != nil {
		copied := *modes
		modes = &copied
	}
	s.sessionModes = modes
	s.syncPlanMode()
}

func (s *AcpSessionSurface) ApplyCurrentModeUpdate(mode string) {
	if s.modeConfigKey() == "collaboration_mode" {
		return
	}
	if s.sessionModes != nil {
		s.sessionModes.CurrentModeID = schema.SessionModeId(mode)
	}
	if s.planModeChangePending {
		return
	}
	if ConfigCurrentValue(s.configOptions, s.modeConfigKey()) != nil {
		// Claude can publish a mode change before its matching config-option
		// update. Keep the selector authoritative when it exists.
		s.syncPlanMode()
	} else {
		s.currentMode = &mode
	}
}

func (s *AcpSessionSurface) ApplyProjectedConfiguration(configuration map[string]any) {
	if mode, ok := configuration[s.modeConfigKey()].(string); ok {
		s.currentMode = &mode
	}
	if model, ok := configuration["model"].(string); ok {
		s.currentModel = &model
	} else {
		s.currentModel = ConfigCurrentValue(s.configOptions, "model")
	}
	if effort, ok := configuration["effort"].(string); ok {
		s.currentEffort = &effort
	} else {
		s.currentEffort = ConfigCurrentValue(s.configOptions, "effort")
	}
}

func (s *AcpSessionSurface) SetAgentCommands(commands []schema.AvailableCommand) {
	s.agentCommands = commands
}

func (s *AcpSessionSurface) AgentCommands() []schema.AvailableCommand {
	return s.agentCommands
}

func (s *AcpSessionSurface) AdvertisesCommand(name string) bool {
	return slices.ContainsFunc(s.agentCommands, func(command schema.AvailableCommand) bool {
		return command.Name == name
	})
}

// ForwardsPlanCommand reports whether `/plan` goes to Muse as prompt text,
// for its `plan` skill.
//
// muse-acp 0.10 offers Plan on its `mode` selector, and `/plan` then controls
// that mode like any other harness's. Container images built before it carry
// an adapter without Plan; there `/plan` stays Muse's own skill, which is
// "planning guidance, not a host-enforced mode", so none of mj's plan-mode
// state engages. The native muse acp adapter advertises the same skill and
// no Plan mode, so it forwards too.
func (s *AcpSessionSurface) ForwardsPlanCommand() bool {
	return s.harnessKind != nil && s.harnessKind.IsMuse() &&
		s.AdvertisesCommand("plan") &&
		!s.SupportsPlanMode()
}

func (s *AcpSessionSurface) CurrentModel() (string, bool) {
	if s.currentModel == nil {
		return "", false
	}
	return *s.currentModel, true
}

func (s *AcpSessionSurface) CurrentEffort() (string, bool) {
	if s.currentEffort == nil {
		return "", false
	}
	return *s.currentEffort, true
}

func (s *AcpSessionSurface) SupportsFastMode() bool {
	return slices.ContainsFunc(s.configOptions, func(option schema.SessionConfigOption) bool {
		return string(option.ID) == fastModeConfigID &&
			SelectContains(&option, fastModeOn) &&
			SelectContains(&option, fastModeOff)
	})
}

func (s *AcpSessionSurface) FastModeActive() bool {
	current := ConfigCurrentValue(s.configOptions, fastModeConfigID)
	return s.SupportsFastMode() && current != nil && *current == fastModeOn
}

func (s *AcpSessionSurface) CurrentMode() (string, bool) {
	if s.currentMode == nil {
		return "", false
	}
	return *s.currentMode, true
}

func (s *AcpSessionSurface) BeginPlanModeChange(active bool) {
	s.planModeChangePending = true
	mode := s.executionModeID()
	if active {
		mode = s.planModeID()
	}
	s.currentMode = &mode
}

func (s *AcpSessionSurface) FinishPlanModeChange(active bool) {
	s.planModeChangePending = false
	mode := s.executionModeID()
	if active {
		mode = s.planModeID()
	}
	s.currentMode = &mode
	// Claude and Kimi carry their execution mode on the same selector as
	// Plan, so leaving Plan is the worker's to decide: it restores the
	// target policy's mode (or the harness default when the policy sets
	// none) rather than a mode named here.
	if s.carriesExecutionModeOnPlanSelector() && !active {
		s.syncPlanMode()
	}
}

// executionModeID is the mode a harness returns to when Plan mode ends.
// OpenCode names its normal mode `build` and dsh-acp names it `agent`; every
// other harness Hel drives with a plan pair names it `default`.
func (s *AcpSessionSurface) executionModeID() string {
	if s.harnessKind != nil {
		switch *s.harnessKind {
		case HarnessKindOpenCode:
			return "build"
		case HarnessKindDsh:
			return "agent"
		case HarnessKindCopilot:
			return CopilotAgentMode
		default:
		}
	}
	return "default"
}

// CopilotAgentMode and CopilotPlanMode are Copilot CLI's normal and Plan
// modes. Copilot names its modes with the ACP documentation's URLs rather
// than bare words, on both its `mode` config option and its session modes.
const (
	CopilotAgentMode = "https://agentclientprotocol.com/protocol/session-modes#agent"
	CopilotPlanMode  = "https://agentclientprotocol.com/protocol/session-modes#plan"
)

// copilotCommandsUnderApprovals is the Copilot CLI 1.0.128 slash commands a
// prompt may start with under configured approvals. None of them lets
// Copilot act without asking, widens the directories it may reach, adds MCP
// servers, plugins, skills or hooks, or shares the session. Re-check the
// list when the pin changes.
var copilotCommandsUnderApprovals = []string{
	"blame", "compact", "context", "init", "list-dirs", "model", "plan", "rename",
	"research", "reset-allowed-tools", "review", "rubber-duck", "security-review", "usage",
}

// PolicyRefusedCommand is the harness command a prompt starts with that the
// session's execution policy does not let through, if any.
//
// Copilot CLI's `/allow-all`, `/yolo`, `/permissions` and `/autopilot` turn
// on approval of every tool from inside a prompt, with no config change the
// worker could refuse, and its `permissions.disableBypassPermissionsMode`
// setting does not stop them. Copilot reads a command at the start of a
// prompt's text, after leading white space and in any letter case, and
// accepts commands it does not advertise (`/yolo`), so under configured
// approvals only the commands in copilotCommandsUnderApprovals pass. Text
// after the name other than white space (`/yolo/`, `/yolo.`) makes no
// command, and a prompt starting with `!` asks for permission as a tool
// call does (1.0.128).
func PolicyRefusedCommand(harness HarnessKind, policy ExecutionPolicy, prompt []schema.ContentBlock) (string, bool) {
	if harness != HarnessKindCopilot || policy != ExecutionPolicyConfiguredApprovals {
		return "", false
	}
	// Copilot reads a byte order mark as white space, around the name as well
	// as before it. This guard reads every invisible format character so,
	// which can only refuse more.
	blank := func(r rune) bool { return unicode.IsSpace(r) || unicode.Is(unicode.Cf, r) }
	for _, block := range prompt {
		if block.Kind != schema.ContentBlockKindText || block.Text == nil {
			continue
		}
		text := strings.TrimLeftFunc(block.Text.Text, blank)
		if text == "" {
			// Copilot does not join blocks into a command, but a blank one
			// is skipped so that never decides it.
			continue
		}
		// Copilot reads the command from the prompt's first text.
		rest, ok := strings.CutPrefix(text, "/")
		if !ok {
			return "", false
		}
		end := strings.IndexFunc(rest, blank)
		if end < 0 {
			end = len(rest)
		}
		name := strings.ToLower(rest[:end])
		// A path such as `/tmp/x` or a lone slash names no command.
		if name == "" || strings.ContainsRune(name, '/') || slices.Contains(copilotCommandsUnderApprovals, name) {
			return "", false
		}
		return name, true
	}
	return "", false
}

// planModeID is the mode id that is Plan for this session's harness.
func (s *AcpSessionSurface) planModeID() string {
	if s.harnessKind == nil {
		return "plan"
	}
	return s.harnessKind.PlanModeID()
}

// PlanModeID is the mode id that is Plan for this harness: `plan` everywhere
// but Copilot CLI, whose ids are URLs.
func (k HarnessKind) PlanModeID() string {
	if k == HarnessKindCopilot {
		return CopilotPlanMode
	}
	return "plan"
}

func (s *AcpSessionSurface) SupportsPlanMode() bool {
	_, failure := s.PlanControl(true)
	return failure == nil
}

func (s *AcpSessionSurface) PlanModeActive() bool {
	mode, ok := s.CurrentMode()
	return s.SupportsPlanMode() && ok && mode == s.planModeID()
}

// PlanControl returns the call that turns plan mode on or off, or a non-nil
// error kind saying why this harness cannot.
func (s *AcpSessionSurface) PlanControl(active bool) (PlanControl, *PlanControlError) {
	failure := func(kind PlanControlError) (PlanControl, *PlanControlError) {
		return nil, &kind
	}
	// Claude and Kimi carry their execution mode on the same selector as
	// Plan, so leaving Plan is the worker's to decide: it restores the
	// target policy's mode (or the harness default when the policy sets
	// none) rather than a mode named here.
	if s.carriesExecutionModeOnPlanSelector() && !active {
		if s.SupportsPlanMode() {
			return PlanControlRestoreExecutionMode{}, nil
		}
		return failure(PlanControlErrorIncompatible)
	}
	value := "default"
	if active {
		value = "plan"
	}
	if s.harnessKind == nil {
		if s.configHasPlanPair("mode") {
			return PlanControlSetConfig{Key: "mode", Value: value}, nil
		}
		if s.advertisedPlanModes() {
			return PlanControlSetSessionMode{ModeID: value}, nil
		}
		return failure(PlanControlErrorIncompatible)
	}
	switch harness := *s.harnessKind; harness {
	case HarnessKindMuse:
		// muse-acp 0.10 runs Plan read-only, and leaving it keeps the
		// separate `approval_mode`; see ForwardsPlanCommand.
		if s.exactConfigHasPlanPair("mode") {
			return PlanControlSetConfig{Key: "mode", Value: value}, nil
		}
		return failure(PlanControlErrorIncompatible)
	case HarnessKindOpenCode, HarnessKindDsh, HarnessKindCopilot:
		// OpenCode, dsh-acp and Copilot CLI advertise their modes as a
		// `mode` select whose normal value is not `default`, so Hel's plan
		// toggle maps onto that value instead.
		execution := s.executionModeID()
		if s.exactConfigHasPair("mode", execution) {
			if active {
				return PlanControlSetConfig{Key: "mode", Value: s.planModeID()}, nil
			}
			return PlanControlSetConfig{Key: "mode", Value: execution}, nil
		}
		return failure(PlanControlErrorIncompatible)
	case HarnessKindCodex:
		if s.exactConfigHasPlanPair("collaboration_mode") {
			return PlanControlSetConfig{Key: "collaboration_mode", Value: value}, nil
		}
		return failure(PlanControlErrorCodexIncompatible)
	case HarnessKindClaude, HarnessKindKimi, HarnessKindAntigravity:
		if s.exactConfigHasPlanPair("mode") {
			return PlanControlSetConfig{Key: "mode", Value: value}, nil
		}
		if s.advertisedPlanModes() {
			return PlanControlSetSessionMode{ModeID: value}, nil
		}
		return failure(PlanControlErrorIncompatible)
	case HarnessKindGrok:
		if GrokPermitsUnadvertisedPlanMode(harness, value) {
			return PlanControlSetSessionMode{ModeID: value}, nil
		}
		return failure(PlanControlErrorGrokIncompatible)
	case HarnessKindMcode, HarnessKindMuseNative:
		return failure(PlanControlErrorIncompatible)
	}
	return failure(PlanControlErrorIncompatible)
}

func (s *AcpSessionSurface) syncPlanMode() {
	if s.planModeChangePending {
		return
	}
	if value := ConfigCurrentValue(s.configOptions, s.modeConfigKey()); value != nil {
		s.currentMode = value
	} else if s.harnessKind == nil || *s.harnessKind != HarnessKindCodex {
		s.currentMode = nil
		if s.sessionModes != nil {
			mode := string(s.sessionModes.CurrentModeID)
			s.currentMode = &mode
		}
	}
}

// carriesExecutionModeOnPlanSelector reports Claude, Kimi and Antigravity,
// whose execution mode lives on the same selector as Plan.
func (s *AcpSessionSurface) carriesExecutionModeOnPlanSelector() bool {
	if s.harnessKind == nil {
		return false
	}
	switch *s.harnessKind {
	case HarnessKindClaude, HarnessKindKimi, HarnessKindAntigravity:
		return true
	default:
	}
	return false
}

func (s *AcpSessionSurface) modeConfigKey() string {
	if s.harnessKind != nil && *s.harnessKind == HarnessKindCodex {
		return "collaboration_mode"
	}
	return "mode"
}

func (s *AcpSessionSurface) advertisedPlanModes() bool {
	if s.sessionModes == nil {
		return false
	}
	for _, desired := range []string{"plan", "default"} {
		if !slices.ContainsFunc(s.sessionModes.AvailableModes, func(mode schema.SessionMode) bool {
			return string(mode.ID) == desired
		}) {
			return false
		}
	}
	return true
}

func (s *AcpSessionSurface) configHasPlanPair(key string) bool {
	option := FindSessionConfigOption(s.configOptions, key)
	return option != nil && SelectContains(option, "plan") && SelectContains(option, "default")
}

func (s *AcpSessionSurface) exactConfigHasPlanPair(key string) bool {
	return s.exactConfigHasPair(key, "default")
}

func (s *AcpSessionSurface) exactConfigHasPair(key, other string) bool {
	plan := s.planModeID()
	return slices.ContainsFunc(s.configOptions, func(option schema.SessionConfigOption) bool {
		return string(option.ID) == key &&
			SelectContains(&option, plan) &&
			SelectContains(&option, other)
	})
}

func ConfigCurrentValue(options []schema.SessionConfigOption, key string) *string {
	option := FindSessionConfigOption(options, key)
	if option == nil || option.Select == nil {
		return nil
	}
	value := string(option.Select.CurrentValue)
	return &value
}
