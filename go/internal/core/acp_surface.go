// Port of mj-core/src/acp/surface.rs.

// Normalized session controls exposed by an ACP agent.
//
// ACP agents can advertise the same user-facing control through configuration
// options, legacy session modes, or provider extensions. This module is the
// single place where Hel turns those protocol surfaces into chat semantics.

package core

import (
	"slices"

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
	harnessKind   *HarnessKind
	configOptions []schema.SessionConfigOption
	sessionModes  *schema.SessionModeState
	// Keep the source key with the fallback so a legacy permission mode
	// cannot become Codex's collaboration mode on a harness refresh.
	modeOutsideCatalogue  *string
	outsideModeKey        string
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
	key := "mode"
	if _, ok := configuration["collaboration_mode"]; ok {
		key = "collaboration_mode"
	}
	currentMode := text(key)
	return AcpSessionSurface{
		currentMode:          currentMode,
		modeOutsideCatalogue: currentMode,
		outsideModeKey:       key,
		currentModel:         text("model"),
		currentEffort:        text("effort"),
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

// SetSessionModes takes the legacy session modes an agent reported live,
// current mode included.
func (s *AcpSessionSurface) SetSessionModes(modes *schema.SessionModeState) {
	var current *string
	if modes != nil {
		mode := string(modes.CurrentModeID)
		current = &mode
	}
	s.setSessionModes(modes, "mode", current)
}

// AdoptOperationalModes takes the session's modes from a relay snapshot's
// operational state. Outside the catalogue, the relay fold owns the current
// mode and keeps it in configuration. It leaves the mode out on purpose when
// the catalogue drops the selector that set it, and when a fresh open or a
// harness change forgets it, while the legacy list keeps its last current
// mode. So the legacy list only says which modes are offered (#3201).
func (s *AcpSessionSurface) AdoptOperationalModes(configuration map[string]string, modes *schema.SessionModeState) {
	key := s.modeConfigKey()
	current := OperationalSessionMode(configuration, s.configOptions, key)
	if current != nil && ConfigCurrentValue(s.configOptions, key) != nil {
		// Retain the resolved selector across refresh, but not after its removal.
		if key == "mode" {
			UpdateSessionModeOption(&s.configOptions, *current)
		}
		current = nil
	}
	s.setSessionModes(modes, key, current)
}

func (s *AcpSessionSurface) setSessionModes(modes *schema.SessionModeState, key string, current *string) {
	// The surface owns its copy, as Rust's by-value Option does.
	// modeOutsideCatalogue holds the current mode, so the copy carries none.
	if modes != nil {
		copied := *modes
		copied.CurrentModeID = ""
		modes = &copied
	}
	s.sessionModes = modes
	s.outsideModeKey, s.modeOutsideCatalogue = key, current
	s.syncPlanMode()
}

func (s *AcpSessionSurface) ApplyCurrentModeUpdate(mode string) {
	if s.modeConfigKey() == "collaboration_mode" {
		return
	}
	s.outsideModeKey, s.modeOutsideCatalogue = "mode", &mode
	s.syncPlanMode()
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

func (k HarnessKind) PlanSelectorKey() string {
	if k == HarnessKindCodex {
		return "collaboration_mode"
	}
	return "mode"
}

func (k HarnessKind) IsPlanSelection(key, value string) bool {
	return key == k.PlanSelectorKey() && value == k.PlanModeID()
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
		if exactConfigHasPlanPair(s.configOptions, "mode") {
			return PlanControlSetConfig{Key: "mode", Value: value}, nil
		}
		return failure(PlanControlErrorIncompatible)
	case HarnessKindOpenCode, HarnessKindDsh, HarnessKindCopilot:
		// OpenCode, dsh-acp and Copilot CLI advertise their modes as a
		// `mode` select whose normal value is not `default`, so Hel's plan
		// toggle maps onto that value instead.
		execution := s.executionModeID()
		if exactConfigHasPair(s.configOptions, "mode", s.planModeID(), execution) {
			if active {
				return PlanControlSetConfig{Key: "mode", Value: s.planModeID()}, nil
			}
			return PlanControlSetConfig{Key: "mode", Value: execution}, nil
		}
		return failure(PlanControlErrorIncompatible)
	case HarnessKindCodex:
		if exactConfigHasPlanPair(s.configOptions, "collaboration_mode") {
			return PlanControlSetConfig{Key: "collaboration_mode", Value: value}, nil
		}
		return failure(PlanControlErrorCodexIncompatible)
	case HarnessKindClaude, HarnessKindKimi, HarnessKindAntigravity:
		if exactConfigHasPlanPair(s.configOptions, "mode") {
			return PlanControlSetConfig{Key: "mode", Value: value}, nil
		}
		if s.advertisedPlanModes() {
			return PlanControlSetSessionMode{ModeID: value}, nil
		}
		return failure(PlanControlErrorIncompatible)
	case HarnessKindGrok:
		if s.advertisedPlanModes() || GrokPermitsUnadvertisedPlanMode(harness, s.sessionModes, value) {
			return PlanControlSetSessionMode{ModeID: value}, nil
		}
		return failure(PlanControlErrorGrokIncompatible)
	case HarnessKindMcode, HarnessKindMuseNative, HarnessKindVibe:
		return failure(PlanControlErrorIncompatible)
	}
	return failure(PlanControlErrorIncompatible)
}

func (s *AcpSessionSurface) syncPlanMode() {
	if s.planModeChangePending {
		return
	}
	key := s.modeConfigKey()
	outside := s.modeOutsideCatalogue
	if key != s.outsideModeKey {
		outside = nil
	}
	s.currentMode = sessionMode(key, s.configOptions, outside)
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
	if s.harnessKind != nil {
		return s.harnessKind.PlanSelectorKey()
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

func exactConfigHasPlanPair(options []schema.SessionConfigOption, key string) bool {
	return exactConfigHasPair(options, key, "plan", "default")
}

func exactConfigHasPair(options []schema.SessionConfigOption, key, plan, other string) bool {
	return slices.ContainsFunc(options, func(option schema.SessionConfigOption) bool {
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
