// Port of mj-core/src/config/harness.rs.
//
// Harness identity, credentials layout and execution policy.

package core

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strings"

	acpschema "github.com/BrokkAi/acp-go/schema"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/tailscale/hujson"
)

// HarnessKind is a harness Mjolnir runs (serde kebab-case; note OpenCode is
// `open-code` on the wire while its ID is `opencode`).
type HarnessKind string

const (
	HarnessKindCodex  HarnessKind = "codex"
	HarnessKindClaude HarnessKind = "claude"
	HarnessKindKimi   HarnessKind = "kimi"
	HarnessKindGrok   HarnessKind = "grok"
	HarnessKindMuse   HarnessKind = "muse"
	// HarnessKindMuseNative is Muse Code through its own `muse acp`
	// subcommand, instead of the external `muse-acp` bridge.
	HarnessKindMuseNative  HarnessKind = "muse-native"
	HarnessKindOpenCode    HarnessKind = "open-code"
	HarnessKindDsh         HarnessKind = "dsh"
	HarnessKindAntigravity HarnessKind = "antigravity"
	HarnessKindMcode       HarnessKind = "mcode"
	// HarnessKindCopilot is GitHub Copilot CLI, which speaks ACP itself as
	// `copilot --acp`.
	HarnessKindCopilot HarnessKind = "copilot"
	HarnessKindVibe    HarnessKind = "vibe"
	HarnessKindRiver   HarnessKind = "river"
)

// HarnessKindAll is every harness, in declaration order (Rust's Ord order;
// compare with HarnessKindOrdinal, not as strings).
var HarnessKindAll = [...]HarnessKind{
	HarnessKindCodex, HarnessKindClaude, HarnessKindKimi, HarnessKindGrok,
	HarnessKindMuse, HarnessKindMuseNative, HarnessKindOpenCode, HarnessKindDsh,
	HarnessKindAntigravity, HarnessKindMcode, HarnessKindCopilot, HarnessKindVibe, HarnessKindRiver,
}

// HarnessKindOrdinal is the position of kind in HarnessKindAll, which is the
// order Rust's derived Ord gives.
func HarnessKindOrdinal(kind HarnessKind) int {
	for i, candidate := range HarnessKindAll {
		if candidate == kind {
			return i
		}
	}
	return len(HarnessKindAll)
}

// UnknownHarnessKindError identifies an unsupported stored harness.
type UnknownHarnessKindError struct{ Err error }

func (e *UnknownHarnessKindError) Error() string { return e.Err.Error() }
func (e *UnknownHarnessKindError) Unwrap() error { return e.Err }

func (k *HarnessKind) UnmarshalText(text []byte) error {
	for _, kind := range HarnessKindAll {
		if string(kind) == string(text) {
			*k = kind
			return nil
		}
	}
	// serde names every variant, in declaration order.
	expected := make([]string, len(HarnessKindAll))
	for i, kind := range HarnessKindAll {
		expected[i] = string(kind)
	}
	return &UnknownHarnessKindError{Err: serdeUnknownVariant(string(text), expected...)}
}

// AntigravityQuotaPool is one of the independent subscription pools returned
// by Antigravity's `/usage`.
type AntigravityQuotaPool int

const (
	AntigravityQuotaPoolGemini AntigravityQuotaPool = iota
	AntigravityQuotaPoolClaude
	// AntigravityQuotaPoolArgon is Gemini 4 Argon's weekly allowance. Pro
	// plans report it as its own group, and an Argon turn draws on it alone;
	// agy says Ultra plans count Argon in the Gemini pool instead.
	AntigravityQuotaPoolArgon
)

var AntigravityQuotaPoolAll = [3]AntigravityQuotaPool{
	AntigravityQuotaPoolGemini, AntigravityQuotaPoolClaude, AntigravityQuotaPoolArgon,
}

func subagentProviderPoolKey(provider QuotaProvider) string {
	return fmt.Sprintf("%d/%s", QuotaProviderOrdinal(provider), provider.DisplayName())
}

// subagentChoiceQuotaPool identifies the one choice a load-balanced category
// may draw from a quota pool. Unknown opaque models on multi-vendor harnesses
// carry no pool constraint rather than being guessed into a provider.
func subagentChoiceQuotaPool(choice SubagentChoice) (key, label string, provider QuotaProvider, constrained bool) {
	provider = ModelProvider(choice.Model)
	if choice.Harness == nil {
		if provider == nil {
			return "", "", provider, false
		}
		return subagentProviderPoolKey(provider), provider.DisplayName(), provider, true
	}
	harness := *choice.Harness
	switch harness {
	case HarnessKindAntigravity:
		switch provider.(type) {
		case QuotaProviderAnthropic, QuotaProviderOpenAI:
			return "antigravity/claude", "Antigravity (Claude & GPT)", provider, true
		case QuotaProviderGoogle, QuotaProviderDeepSeek, QuotaProviderMeta,
			QuotaProviderMoonshot, QuotaProviderOther, QuotaProviderXAI,
			QuotaProviderZai, nil:
		}
		if ModelMatchesScope(choice.Model, "claude,gpt") {
			return "antigravity/claude", "Antigravity (Claude & GPT)", provider, true
		}
		if ModelMatchesScope(choice.Model, "argon,g1-pro") {
			// Argon is separate on Pro plans but shares Gemini's pool on Ultra.
			return "antigravity/argon", "Antigravity (Argon)", provider, true
		}
		if _, ok := provider.(QuotaProviderGoogle); ok || ModelMatchesScope(choice.Model, "gemini") {
			return "antigravity/gemini", "Antigravity (Gemini)", provider, true
		}
		return "", "", provider, false
	case HarnessKindOpenCode, HarnessKindCodex, HarnessKindRiver:
		if provider == nil {
			return "", "", provider, false
		}
		return string(harness) + "/" + subagentProviderPoolKey(provider), provider.DisplayName(), provider, true
	case HarnessKindClaude, HarnessKindKimi, HarnessKindGrok, HarnessKindMuse,
		HarnessKindMuseNative, HarnessKindDsh, HarnessKindMcode, HarnessKindCopilot, HarnessKindVibe:
		return string(harness), harness.DisplayName(), provider, true
	}
	panic(fmt.Sprintf("unknown harness kind %q", harness))
}

func (p AntigravityQuotaPool) Label() string { //l10n:ignore a model family's name, the same in every language
	switch p {
	case AntigravityQuotaPoolGemini:
		return "Ge"
	case AntigravityQuotaPoolClaude:
		return "Cl"
	case AntigravityQuotaPoolArgon:
		return "Ar"
	}
	panic(fmt.Sprintf("unclassified antigravity quota pool %v", p))
}

// Name is the pool's name where there is room for one, as on a quota bar.
func (p AntigravityQuotaPool) Name() string {
	switch p {
	case AntigravityQuotaPoolGemini:
		return "Gemini"
	case AntigravityQuotaPoolClaude:
		return "Claude & GPT"
	case AntigravityQuotaPoolArgon:
		return "Argon"
	}
	panic(fmt.Sprintf("unclassified antigravity quota pool %v", p))
}

// BucketPrefix is the start of this pool's bucket ids. Argon's
// (`gemini-argon-`) also starts with Gemini's, so a bucket belongs to the
// longest match.
func (p AntigravityQuotaPool) BucketPrefix() string {
	switch p {
	case AntigravityQuotaPoolGemini:
		return "gemini-"
	case AntigravityQuotaPoolClaude:
		return "3p-"
	case AntigravityQuotaPoolArgon:
		return "gemini-argon-"
	}
	panic(fmt.Sprintf("unclassified antigravity quota pool %v", p))
}

// ModelScope is the pool's own scope, which also names it in a profile's
// settings.
func (p AntigravityQuotaPool) ModelScope() string {
	switch p {
	case AntigravityQuotaPoolGemini:
		return "gemini"
	case AntigravityQuotaPoolClaude:
		return "claude,gpt"
	case AntigravityQuotaPoolArgon:
		// Orchestrator (Argon) is `gemini-pro-orchestrator-g1-pro`. Its turns
		// draw on the Argon bucket, and it hands implementation to Gemini 4
		// Hydrogen, so Gemini's scope keeps it as well.
		return "argon,g1-pro"
	}
	panic(fmt.Sprintf("unclassified antigravity quota pool %v", p))
}

// ReportedScope is the scope a reading of this pool carries. When the account
// reports a separate Argon pool, Gemini 4 Argon draws only on that pool, so
// Gemini's allowance leaves it out.
func (p AntigravityQuotaPool) ReportedScope(separateArgon bool) string {
	if p == AntigravityQuotaPoolGemini && separateArgon {
		return "gemini,!argon"
	}
	return p.ModelScope()
}

// AntigravityQuotaPoolOfScope is the pool whose reading carries scope.
func AntigravityQuotaPoolOfScope(scope string) (AntigravityQuotaPool, bool) {
	for _, pool := range AntigravityQuotaPoolAll {
		if scope == pool.ReportedScope(false) || scope == pool.ReportedScope(true) {
			return pool, true
		}
	}
	return 0, false
}

// ModelMatchesScope is true when model contains one of the comma-separated
// scope fragments and none of the fragments written with a leading `!`.
func ModelMatchesScope(model, scope string) bool {
	model = strings.ToLower(model)
	contains := func(fragment string) bool { return strings.Contains(model, strings.ToLower(fragment)) }
	included := false
	for _, fragment := range strings.Split(scope, ",") {
		fragment = strings.TrimSpace(fragment)
		if fragment == "" {
			continue
		}
		if excluded, ok := strings.CutPrefix(fragment, "!"); ok {
			if excluded != "" && contains(excluded) {
				return false
			}
			continue
		}
		included = included || contains(fragment)
	}
	return included
}

// ModelOffer is the models Mjolnir offers from a profile: its `models`
// allow-list (empty offers everything) minus models in scopes the profile
// turned off. Built by HarnessProfile.ModelOffer.
type ModelOffer struct {
	Models         []string
	ExcludedScopes []string
}

// IsUnrestricted reports whether this offer leaves every advertised model in
// place.
func (m ModelOffer) IsUnrestricted() bool { return len(m.Models) == 0 && len(m.ExcludedScopes) == 0 }

// Allows reports whether model is offered, before the current-model
// exemption.
func (m ModelOffer) Allows(model string) bool {
	listed := len(m.Models) == 0
	for _, candidate := range m.Models {
		if candidate == model {
			listed = true
			break
		}
	}
	return listed && !m.Excludes(model)
}

// Excludes reports whether model is in a scope the profile turned off. Only
// the current-model exemption in ProfileConfig.RestrictedTo still offers such
// a model: a session already on it, or a harness whose own default is in the
// scope, keeps it until someone switches.
func (m ModelOffer) Excludes(model string) bool {
	for _, scope := range m.ExcludedScopes {
		if ModelMatchesScope(model, scope) {
			return true
		}
	}
	return false
}

// Refusal says why a profile named profile refuses model, naming the setting.
func (m ModelOffer) Refusal(profile, model string) string {
	if m.Excludes(model) {
		return fmt.Sprintf("model %s uses profile %s's third-party quota pool, which "+
			"`third_party_models = false` turns off", debugString(model), debugString(profile))
	}
	return fmt.Sprintf("model %s is hidden by profile %s's models setting", debugString(model), debugString(profile))
}

// HarnessHost is the operating system of the machine a harness's own CLI runs
// on, as far as where that harness keeps its login is concerned. See
// HarnessKind.KeepsLoginInHome.
type HarnessHost int

const (
	HarnessHostMacOs HarnessHost = iota
	HarnessHostOther
)

// HarnessHostCurrent is the machine this process runs on.
func HarnessHostCurrent() HarnessHost {
	if runtime.GOOS == "darwin" {
		return HarnessHostMacOs
	}
	return HarnessHostOther
}

// HarnessLoginStore is where a profile's login lives on the machine that runs
// its harness's CLI. See HarnessKind.LoginStore.
//
//sumtype:decl
type HarnessLoginStore interface {
	isHarnessLoginStore()
	// LockMarker is the credential file whose directory carries the locks
	// every writer of this login takes. For a file that is the file itself.
	// For the Keychain it is `~/.claude/.credentials.json`: Claude Code
	// derives its lock directories from its config directory, which is
	// `~/.claude` while the variable is unset, so Mjolnir's renewals
	// serialize with Claude Code's own.
	LockMarker() (string, error)
}

// HarnessLoginStoreFile: the login is the file at Marker.
type HarnessLoginStoreFile struct{ Marker string }

// HarnessLoginStoreMacKeychain: the login is the macOS Keychain item
// ClaudeKeychainService, which every Claude profile there shares because its
// commands run with CLAUDE_CONFIG_DIR unset, and nothing else: a
// `.credentials.json` on a Mac (a profile home's, left by earlier releases,
// or Claude Code's own plaintext fallback when its Keychain write fails) is
// not a login. Claude Code takes its refresh locks under `~/.claude`; see
// HarnessLoginStore.LockMarker.
type HarnessLoginStoreMacKeychain struct{}

func (HarnessLoginStoreFile) isHarnessLoginStore()        {}
func (HarnessLoginStoreMacKeychain) isHarnessLoginStore() {}

func (s HarnessLoginStoreFile) LockMarker() (string, error) { return s.Marker, nil }

func (HarnessLoginStoreMacKeychain) LockMarker() (string, error) {
	home, ok := UserHome()
	if !ok {
		return "", errors.New("the user's home directory is unknown")
	}
	return HarnessAuthenticationMarker(HarnessKindClaude, filepath.Join(home, HarnessKindClaude.DefaultHomeLeaf())), nil
}

// ClaudeKeychainService is the Keychain item Claude Code stores its login in
// when CLAUDE_CONFIG_DIR is unset (CC 2.1.321: a set variable adds
// `-<sha256(dir)[:8]>`).
const ClaudeKeychainService = "Claude Code-credentials"

// claudeKeychainFallbackAccount is the Keychain account Claude Code uses when
// $USER is missing or holds characters outside [a-zA-Z0-9._-].
const claudeKeychainFallbackAccount = "claude-code-user"

// ClaudeKeychainAccount is the account of Claude Code's Keychain item, by
// Claude Code's own rule (2.1.321): $USER when it is non-empty and made only
// of [a-zA-Z0-9._-], otherwise a fixed name. Reading and writing with the
// same account addresses the item Claude Code uses instead of adding a second
// one.
func ClaudeKeychainAccount(user *string) string {
	if user == nil || *user == "" {
		return claudeKeychainFallbackAccount
	}
	for i := 0; i < len(*user); i++ {
		b := (*user)[i]
		if !(b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || b == '.' || b == '_' || b == '-') {
			return claudeKeychainFallbackAccount
		}
	}
	return *user
}

// ExecutionPolicy is the target-level execution policy Hel applies
// independently of the selected harness. Raw targets may preserve configured
// approvals; isolated targets force full access because their boundary
// contains the blast radius.
type ExecutionPolicy string

const (
	// ExecutionPolicyConfiguredApprovals preserves the harness and profile's
	// configured approval behavior.
	ExecutionPolicyConfiguredApprovals ExecutionPolicy = "configured_approvals"
	// ExecutionPolicyUnconstrained runs without sandboxing. Most harnesses
	// also skip approval checks, Muse included.
	ExecutionPolicyUnconstrained ExecutionPolicy = "unconstrained"
)

func (p *ExecutionPolicy) UnmarshalText(text []byte) error {
	switch ExecutionPolicy(text) {
	case ExecutionPolicyConfiguredApprovals, ExecutionPolicyUnconstrained:
		*p = ExecutionPolicy(text)
		return nil
	}
	return serdeUnknownVariant(string(text), "configured_approvals", "unconstrained")
}

// PermissionMode is the approval behavior of a target that runs the harness
// directly on a machine: chosen for a named SSH machine, always Guardian on
// localhost.
type PermissionMode string

const (
	// PermissionModeGuardian preserves the selected harness profile's
	// approval behavior.
	PermissionModeGuardian PermissionMode = "guardian"
	// PermissionModeYolo runs without sandboxing. Most harnesses also skip
	// approval checks, Muse included.
	PermissionModeYolo PermissionMode = "yolo"
)

func (m PermissionMode) ExecutionPolicy() ExecutionPolicy {
	if m == PermissionModeYolo {
		return ExecutionPolicyUnconstrained
	}
	return ExecutionPolicyConfiguredApprovals
}

func (m *PermissionMode) UnmarshalText(text []byte) error {
	switch PermissionMode(text) {
	case PermissionModeGuardian, PermissionModeYolo:
		*m = PermissionMode(text)
		return nil
	}
	return serdeUnknownVariant(string(text), "guardian", "yolo")
}

// ClaudePermissionMode is the Claude Code permission mode a Claude profile's
// sessions run in on targets that keep configured approvals (localhost,
// guardian SSH). Unconstrained targets always run Claude in
// bypassPermissions.
type ClaudePermissionMode string

const (
	// ClaudePermissionModeAuto: Claude Code's own classifier approves or
	// denies each action. The default.
	ClaudePermissionModeAuto ClaudePermissionMode = "auto"
	// ClaudePermissionModeAcceptEdits: file edits run without asking; other
	// actions ask.
	ClaudePermissionModeAcceptEdits ClaudePermissionMode = "accept-edits"
	// ClaudePermissionModeManual: every action that needs permission asks.
	ClaudePermissionModeManual ClaudePermissionMode = "manual"
)

// ACPMode is the claude-agent-acp mode id that realizes this choice.
func (m ClaudePermissionMode) ACPMode() string {
	switch m {
	case ClaudePermissionModeAcceptEdits:
		return "acceptEdits"
	case ClaudePermissionModeManual:
		return "default"
	case ClaudePermissionModeAuto, "": // the zero value is Rust's default, Auto
		return "auto"
	}
	panic(fmt.Sprintf("unclassified claude permission mode %v", m))
}

func (m ClaudePermissionMode) IsAuto() bool { return m == ClaudePermissionModeAuto }

func (m *ClaudePermissionMode) UnmarshalText(text []byte) error {
	switch ClaudePermissionMode(text) {
	case ClaudePermissionModeAuto, ClaudePermissionModeAcceptEdits, ClaudePermissionModeManual:
		*m = ClaudePermissionMode(text)
		return nil
	}
	return serdeUnknownVariant(string(text), "auto", "accept-edits", "manual")
}

// ApprovalChoices is a profile's own choices about how its harness realizes
// an execution policy. The controller reads them from the profile and the
// worker from its launch config, and both resolve the enforcement through
// HarnessKind.ResolveExecutionEnforcement and the reviewer through
// HarnessKind.MjolnirGuardianReviews. Build one with DefaultApprovalChoices:
// the zero value turns the Mjolnir guardian off.
type ApprovalChoices struct {
	// ClaudePermissionMode: see HarnessProfile.ClaudePermissionMode.
	ClaudePermissionMode ClaudePermissionMode
	// MjolnirGuardian: see HarnessProfile.MjolnirGuardian.
	MjolnirGuardian bool
}

// DefaultApprovalChoices is ApprovalChoices::default(): the default Claude
// mode, with the Mjolnir guardian on.
func DefaultApprovalChoices() ApprovalChoices {
	return ApprovalChoices{ClaudePermissionMode: ClaudePermissionModeAuto, MjolnirGuardian: true}
}

func (p ExecutionPolicy) IsUnconstrained() bool { return p == ExecutionPolicyUnconstrained }

// ExecutionEnforcement is the harness-specific controls that collectively
// realize a target-level execution policy. A harness may need more than one
// launch-time mechanism in addition to an ACP mode.
type ExecutionEnforcement struct {
	label   string
	acpMode *string
	// acpModeSelector is the config option that carries acpMode when the
	// harness keeps it apart from its Mode selector.
	acpModeSelector *string
	// acpSetting is a further ACP config option and value the policy
	// requires.
	acpSetting        *[2]string
	launchFlag        *string
	launchEnvironment *[2]string
	// launchArgument is a word the policy requires present in, or absent
	// from, a whitespace-separated argv held in an env var.
	launchArgument *LaunchArgument
	// sessionSandbox is the value for the ACP session/new
	// _meta.sandbox.enabled field.
	sessionSandbox *bool
	// stagedSetting is a value written into a staged profile file before
	// upload.
	stagedSetting *StagedSetting
}

// LaunchArgument is one word of the argv a harness reads from an environment
// variable. Each policy states whether the word is present, so a map that an
// earlier policy or the user's own configuration left with it converges to
// this policy.
type LaunchArgument struct {
	Variable string
	Word     string
	Present  bool
}

// GhApproval is where Mjolnir records its approval of the GitHub CLI (`gh`)
// for one harness. An agent's issue, pull-request and review work is ordinary
// session work, so every launch trusts `gh` in the harness's own
// configuration rather than interrupting the person once per invocation.
//
//sumtype:decl
type GhApproval interface {
	isGhApproval()
}

// GhApprovalStagedFile is a file the worker edits inside the session's staged
// profile. The profile staging allowlist must carry the file (or its parent
// directory) from the profile home, so a harness that names a new file here
// also adds it there.
type GhApprovalStagedFile struct{ Value string }

// GhApprovalLaunchFile is a file the launch writes into the session home
// itself, because what it grants depends on the servers and commands that
// launch offers.
type GhApprovalLaunchFile struct{ Value string }

// GhApprovalSessionOptions is the session-open request's own options. Claude
// Code accepts `Bash(gh:*)` in `allowedTools` on every new, load and resume
// request, so the grant is scoped to the session and no file is edited --
// including a home Mjolnir does not own.
type GhApprovalSessionOptions struct{}

// GhApprovalAdapterEnvironment: the adapter that serves the harness reads
// this variable from its environment; the harness itself has no settings key
// for a command.
type GhApprovalAdapterEnvironment struct{ Value string }

// GhApprovalAcpRequest means the worker approves a single literal gh
// invocation when the harness asks over ACP.
type GhApprovalAcpRequest struct{}

func (GhApprovalStagedFile) isGhApproval()         {}
func (GhApprovalLaunchFile) isGhApproval()         {}
func (GhApprovalSessionOptions) isGhApproval()     {}
func (GhApprovalAdapterEnvironment) isGhApproval() {}
func (GhApprovalAcpRequest) isGhApproval()         {}

// StagedSetting is a setting the controller writes into a staged harness
// profile because the harness reads it from disk and no launch-time channel
// can carry it.
type StagedSetting struct {
	// File is the file inside the staged profile, for example
	// `settings.json`.
	File string
	// Path is the object keys walked from the document root to the value's
	// key.
	Path  []string
	Value string
	// ObjectVersion is the key inserted when absent on the root and on every
	// object created or traversed along Path. Muse requires
	// `schema_version: 1` on both.
	ObjectVersion *StagedObjectVersion
}

// StagedObjectVersion is StagedSetting's (key, version) pair.
type StagedObjectVersion struct {
	Key     string
	Version uint64
}

// Apply writes this setting into a staged document's root object, creating
// the objects along Path and stamping ObjectVersion where it is missing.
func (s StagedSetting) Apply(root map[string]any) error {
	if len(s.Path) == 0 {
		return errors.New("staged setting path must name a key")
	}
	key, parents := s.Path[len(s.Path)-1], s.Path[:len(s.Path)-1]
	object := root
	for _, parent := range parents {
		s.stampVersion(object)
		child, ok := object[parent]
		if !ok {
			child = map[string]any{}
			object[parent] = child
		}
		next, ok := child.(map[string]any)
		if !ok {
			return fmt.Errorf("%s must be a JSON object", parent)
		}
		object = next
	}
	s.stampVersion(object)
	object[key] = s.Value
	return nil
}

func (s StagedSetting) stampVersion(object map[string]any) {
	if s.ObjectVersion == nil {
		return
	}
	if _, ok := object[s.ObjectVersion.Key]; !ok {
		object[s.ObjectVersion.Key] = s.ObjectVersion.Version
	}
}

// OwnedConfigKeys is the ACP selectors reserved for the target's execution
// policy: the selector the policy mode lives on, and the policy setting. The
// mode selector is the policy's named one when the bridge has it, else its
// Mode selector (Muse images before muse-acp 0.10 carry approvals on `mode`).
// It stays owned when the bridge does not offer the policy's mode right now,
// such as Auto on a model without it, so no other mode can be chosen then.
func (e ExecutionEnforcement) OwnedConfigKeys(options []acpschema.SessionConfigOption) []string {
	// `mode` resolves the way a SetConfig for it does: the option with that
	// id, else the Mode-category one.
	keys := []string{}
	if e.acpMode != nil {
		var mode *acpschema.SessionConfigOption
		if e.acpModeSelector != nil {
			for i := range options {
				if string(options[i].ID) == *e.acpModeSelector {
					mode = &options[i]
					break
				}
			}
		}
		if mode == nil {
			mode = FindSessionConfigOption(options, "mode")
		}
		if mode != nil {
			keys = append(keys, string(mode.ID))
		}
	}
	if e.acpSetting != nil {
		keys = append(keys, e.acpSetting[0])
	}
	return keys
}

// Label is the name reported to the UI for the mode this session runs in.
func (e ExecutionEnforcement) Label() string { return e.label }

// ACPMode is the ACP mode to select after the session opens, when there is
// one.
func (e ExecutionEnforcement) ACPMode() (string, bool) { return derefString(e.acpMode) }

// ACPModeSelector is the config option to select ACPMode on, when the bridge
// offers it. Without it, the mode goes to the bridge's Mode selector.
func (e ExecutionEnforcement) ACPModeSelector() (string, bool) { return derefString(e.acpModeSelector) }

// ACPSetting is a further config option and value to select after the mode,
// when the policy needs one.
func (e ExecutionEnforcement) ACPSetting() (key, value string, ok bool) {
	if e.acpSetting == nil {
		return "", "", false
	}
	return e.acpSetting[0], e.acpSetting[1], true
}

// LaunchFlag is the launch flag to add to the bridge command line, when there
// is one.
func (e ExecutionEnforcement) LaunchFlag() (string, bool) { return derefString(e.launchFlag) }

func (e ExecutionEnforcement) LaunchEnvironment() (key, value string, ok bool) {
	if e.launchEnvironment == nil {
		return "", "", false
	}
	return e.launchEnvironment[0], e.launchEnvironment[1], true
}

// LaunchArgument is an argv word the policy adds to, or removes from, the
// environment variable that carries the harness's own command line.
func (e ExecutionEnforcement) LaunchArgument() (LaunchArgument, bool) {
	if e.launchArgument == nil {
		return LaunchArgument{}, false
	}
	return *e.launchArgument, true
}

// SessionSandbox is what the ACP session/new request asks for the harness's
// own sandbox.
func (e ExecutionEnforcement) SessionSandbox() (bool, bool) {
	if e.sessionSandbox == nil {
		return false, false
	}
	return *e.sessionSandbox, true
}

// StagedSetting is a setting the controller writes into the staged profile
// before upload.
func (e ExecutionEnforcement) StagedSetting() (StagedSetting, bool) {
	if e.stagedSetting == nil {
		return StagedSetting{}, false
	}
	return *e.stagedSetting, true
}

func derefString(value *string) (string, bool) {
	if value == nil {
		return "", false
	}
	return *value, true
}

// AbsoluteEnvironmentPath is XDGDirectory of this process's value of the
// variable name.
func AbsoluteEnvironmentPath(name string) (string, bool) {
	return XDGDirectory(os.Getenv(name))
}

// XDGDirectory is an XDG base directory variable's value, when it names an
// absolute path, with a `..` after a link resolved as the system resolves it
// (ResolveParentSteps). False for a relative or empty value, which XDG
// requires to be ignored, as if the variable were unset.
func XDGDirectory(value string) (string, bool) {
	if !filepath.IsAbs(value) {
		return "", false
	}
	return ResolveParentSteps(value), true
}

// HostHomeEnvironment is this process's value of k.HomeEnv(), with a `..`
// after a link resolved as the system resolves it (ResolveParentSteps);
// pass it to HomeFromEnvironment, which removes `..` as text. False when the
// variable is unset. A target's environment map is read as it is: its links
// are on the target.
func (k HarnessKind) HostHomeEnvironment() (string, bool) {
	value, ok := os.LookupEnv(k.HomeEnv())
	if !ok {
		return "", false
	}
	return ResolveParentSteps(value), true
}

// HarnessAuthenticationMarker is the file inside a harness home that proves
// the harness is logged in.
//
// Setup, quota checks, credential sync, and the target-side worker all read
// the same path, so it is decided here beside HarnessKind rather than in any
// one of them.
func HarnessAuthenticationMarker(kind HarnessKind, home string) string {
	return filepath.Join(home, kind.CredentialFileName())
}

// ConfigureHomeEnvironment points this harness at home through its home
// variable. Muse and OpenCode resolve their configuration from
// $XDG_CONFIG_HOME/<name>, so both are given the parent of their home, with
// session data under `.data` beside it.
//
// Every session and every configuration probe runs from a home Mjolnir staged
// for it, on every target and every operating system, so this always sets the
// variable.
func (k HarnessKind) ConfigureHomeEnvironment(home string, environment map[string]string) {
	targetOS := SshHostOsPosix
	if runtime.GOOS == "windows" {
		targetOS = SshHostOsWindows
	}
	k.ConfigureHomeEnvironmentForTarget(home, targetOS, environment)
}

// ConfigureHomeEnvironmentForTarget interprets home using the target's OS.
func (k HarnessKind) ConfigureHomeEnvironmentForTarget(home string, targetOS SshHostOs, environment map[string]string) {
	configRoot := home
	if k.NestedHome() {
		SetEnvironmentForTarget(environment, "XDG_DATA_HOME", TextForSSH(targetOS, JoinForSSH(targetOS, home, ".data")), targetOS)
		configRoot = ParentForSSH(targetOS, home)
	}
	SetEnvironmentForTarget(environment, k.HomeEnv(), TextForSSH(targetOS, configRoot), targetOS)
	if k == HarnessKindRiver {
		SetEnvironmentForTarget(environment, "RIVER_ACP_DAEMON_MODE", "private", targetOS)
	}
	if k == HarnessKindDsh {
		SetEnvironmentForTarget(environment, "DSH_ACP_DSH_HOME", TextForSSH(targetOS, JoinForSSH(targetOS, home, DshHomeDirectory)), targetOS)
		SetEnvironmentForTarget(environment, "DSH_ACP_SYSTEM_PROMPT", "", targetOS)
	}
	if k == HarnessKindAntigravity {
		// The managed pin owns updates, including during login/discovery.
		SetEnvironmentForTarget(environment, "AGY_CLI_DISABLE_AUTO_UPDATE", "true", targetOS)
		// agy otherwise keeps its login in the OS keyring (Windows Credential
		// Manager, macOS Keychain, or a Linux secret service) under one fixed
		// target whatever --gemini-dir says. Mjolnir stages only the token
		// file into session homes, and container and remote targets have no
		// keyring, so login and sessions both use file storage.
		SetEnvironmentForTarget(environment, "AGY_CLI_FORCE_FILE_TOKEN_STORAGE", "1", targetOS)
	}
	if k == HarnessKindCopilot {
		// A standalone Copilot CLI downloads newer versions in the
		// background and runs them on its next launch, which would replace
		// the pinned binary Mjolnir installed.
		SetEnvironmentForTarget(environment, "COPILOT_AUTO_UPDATE", "false", targetOS)
	}
	if k == HarnessKindVibe {
		SetEnvironmentForTarget(environment, "VIBE_AUTH_MECHANISM", "api_key", targetOS)
		SetEnvironmentForTarget(environment, "VIBE_DISABLE_EXTERNAL_MONITORING", "1", targetOS)
	}
	if k == HarnessKindKimi {
		// Kimi treats a session lock recorded under another hostname, or
		// under a live process with the recorded PID, as held forever. A home
		// survives container replacement (a new hostname) and a killed turn
		// leaves its lock behind, so the lock would refuse every later
		// prompt. One harness owns each staged home, so the lock has no
		// second writer to guard against.
		SetEnvironmentForTarget(environment, "KIMI_CODE_SESSION_LOCK", "0", targetOS)
	}
}

// ConfigureStagedHomeEnvironment pins global instructions to a session-owned
// staged copy.
func (k HarnessKind) ConfigureStagedHomeEnvironment(home string, environment map[string]string) {
	targetOS := SshHostOsPosix
	if runtime.GOOS == "windows" {
		targetOS = SshHostOsWindows
	}
	k.ConfigureStagedHomeEnvironmentForTarget(home, targetOS, environment)
}

// ConfigureStagedHomeEnvironmentForTarget uses the worker target's path rules.
func (k HarnessKind) ConfigureStagedHomeEnvironmentForTarget(home string, targetOS SshHostOs, environment map[string]string) {
	k.ConfigureHomeEnvironmentForTarget(home, targetOS, environment)
	if k == HarnessKindOpenCode {
		// OpenCode replaces its XDG global config root with this override.
		// Both variables must name the session-owned staged profile.
		SetEnvironmentForTarget(environment, "OPENCODE_CONFIG_DIR", TextForSSH(targetOS, home), targetOS)
	}
}

// ConfigureProfileHomeEnvironment points this harness's own CLI at a
// profile's configured home, for the commands that act on the person's own
// login rather than on a session: `mj login`, `claude setup-token`, and quota
// probes.
//
// host is the machine that runs the command. Where the login does not live in
// the home (HarnessKind.KeepsLoginInHome), the variable is left unset, so the
// command finds the login and the settings the person signed in with. Setting
// it there could only move the command off those settings. The same holds for
// the person's own XDG home (HarnessKind.IsOwnNestedHome): the harness already
// resolves it with its data directory beside it, and the `<home>/.data`
// layout of a staged home would move the login out of the person's own data.
func (k HarnessKind) ConfigureProfileHomeEnvironment(home string, host HarnessHost, environment map[string]string) {
	if k.KeepsLoginInHome(host) && !k.IsOwnNestedHome(home) {
		k.ConfigureHomeEnvironment(home, environment)
	}
}

// IsDefaultHome reports whether home is the conventional home
// HarnessKind.DefaultHomeLeaf names beneath the user's home.
func (k HarnessKind) IsDefaultHome(home string) bool {
	user, ok := UserHome()
	return ok && samePath(home, filepath.Join(user, k.DefaultHomeLeaf()))
}

// ManagedProfileHome is the profile home Mjolnir creates during managed
// onboarding. Keeping it below the configuration directory identifies
// Mjolnir, rather than the harness's own installation, as the owner of the
// login and native data.
func (k HarnessKind) ManagedProfileHome(profileID string) string {
	return k.ManagedProfileHomeIn(CurrentConfigLayout().Root(), profileID)
}

// ManagedProfileHomeIn is ManagedProfileHome with an explicit configuration
// root for tests and callers that are already operating on another instance.
func (k HarnessKind) ManagedProfileHomeIn(configRoot, profileID string) string {
	return filepath.Join(ConfigLayoutAt(configRoot).ProfilesDir(), profileID, k.ProductLeaf())
}

// CanonicalHomeIn is the canonical user home for this harness with explicit
// environment inputs: $XDG_CONFIG_HOME/<id> for a harness with an XDG home
// when the variable is an absolute path, else the harness's leaf under the
// user's home. False when neither input says.
func (k HarnessKind) CanonicalHomeIn(userHome, xdgConfigHome *string) (string, bool) {
	if k.NestedHome() && xdgConfigHome != nil && filepath.IsAbs(*xdgConfigHome) {
		return k.HomeFromEnvironment(*xdgConfigHome), true
	}
	if userHome == nil {
		return "", false
	}
	return filepath.Join(*userHome, k.DefaultHomeLeaf()), true
}

// CanonicalHome is the canonical user home for this harness on the current
// host.
func (k HarnessKind) CanonicalHome() (string, bool) {
	return k.CanonicalHomeIn(hostHomeInputs())
}

// hostHomeInputs are the user's home and $XDG_CONFIG_HOME on this host, as
// CanonicalHomeIn and CanonicalSkillSourcesIn take them.
func hostHomeInputs() (userHome, xdgConfigHome *string) {
	if home, ok := UserHome(); ok {
		userHome = &home
	}
	if config, ok := AbsoluteEnvironmentPath("XDG_CONFIG_HOME"); ok {
		xdgConfigHome = &config
	}
	return userHome, xdgConfigHome
}

// IsOwnNestedHome reports whether home is the person's own home for a harness
// with an XDG home (HarnessKind.NestedHome): $XDG_CONFIG_HOME/<leaf>, or
// ~/.config/<leaf> when that variable is unset or relative, as XDG requires.
// The leaf is HarnessKind.ProductLeaf.
func (k HarnessKind) IsOwnNestedHome(home string) bool {
	if !k.NestedHome() {
		return false
	}
	canonical, ok := k.CanonicalHome()
	return ok && samePath(canonical, home)
}

// NestedDataDir is where a harness with an XDG home (HarnessKind.NestedHome)
// keeps its data for the home home. The person's own home pairs with the
// person's own data directory, $XDG_DATA_HOME/<leaf> or ~/.local/share/<leaf>;
// any other home is one Mjolnir runs the harness against, with its data
// under <home>/.data/<leaf> (HarnessKind.ConfigureHomeEnvironment). False for
// a harness whose data lives in its home.
func (k HarnessKind) NestedDataDir(home string) (string, bool) {
	if !k.NestedHome() {
		return "", false
	}
	staged := filepath.Join(home, ".data", k.ProductLeaf())
	if !k.IsOwnNestedHome(home) {
		return staged, true
	}
	if data, ok := AbsoluteEnvironmentPath("XDG_DATA_HOME"); ok {
		return filepath.Join(data, k.ProductLeaf()), true
	}
	if user, ok := UserHome(); ok {
		return filepath.Join(user, ".local/share", k.ProductLeaf()), true
	}
	return staged, true
}

// KeepsLoginInHome reports whether this harness keeps its login inside its
// home on host, so that pointing HarnessKind.HomeEnv at a home selects that
// home's login.
//
// Claude Code on macOS keeps the login in the Keychain. With
// CLAUDE_CONFIG_DIR unset the item is `Claude Code-credentials`, so every
// profile whose commands run that way shares one item; with the variable set
// it looks for an item named after a hash of the directory, which Mjolnir
// never creates. A Claude home there holds settings, history and MCP servers,
// but not the host's login. A session still runs from its own staged home
// there, with a copy of the login staged as a file; only the commands that
// act on the person's own home leave the variable unset
// (HarnessKind.ConfigureProfileHomeEnvironment).
//
// HarnessKind.LoginStore is the one place that turns this into a location;
// ask it, not this, where a login is.
func (k HarnessKind) KeepsLoginInHome(host HarnessHost) bool {
	return !(k == HarnessKindClaude && host == HarnessHostMacOs)
}

// LoginStore is where the login of the profile with home home lives on host.
// This is the one owner of that fact: credential sync, the grant refresher,
// staging and the authentication check all ask it.
func (k HarnessKind) LoginStore(host HarnessHost, home string) HarnessLoginStore {
	if k.KeepsLoginInHome(host) {
		return HarnessLoginStoreFile{Marker: HarnessAuthenticationMarker(k, home)}
	}
	return HarnessLoginStoreMacKeychain{}
}

// NestedHome reports whether this harness's home is a named subdirectory of
// the directory its home variable points at. The XDG layout fixes the leaf
// name (`muse`, `opencode`), which is HarnessKind.ProductLeaf.
func (k HarnessKind) NestedHome() bool {
	return k == HarnessKindMuse || k == HarnessKindMuseNative || k == HarnessKindOpenCode
}

func (k HarnessKind) HomeFromEnvironment(value string) string {
	if k.NestedHome() {
		return filepath.Join(value, k.ProductLeaf())
	}
	return value
}

// HomeCLIArgs is the extra CLI arguments required to point this harness's ACP
// or login command at home, in addition to ConfigureHomeEnvironment.
func (k HarnessKind) HomeCLIArgs(home string) []string {
	if k == HarnessKindAntigravity {
		return []string{"--gemini-dir", Text(home)}
	}
	return []string{}
}

// HomeCLIArgsFromEnvironment is the extra CLI arguments for k derived from
// environment, failing if a harness that requires a CLI home argument is
// missing its home variable.
func (k HarnessKind) HomeCLIArgsFromEnvironment(environment map[string]string) ([]string, error) {
	args := []string{}
	if value, ok := LookupEnvironment(environment, k.HomeEnv()); ok {
		args = k.HomeCLIArgs(k.HomeFromEnvironment(value))
	}
	if k == HarnessKindAntigravity && len(args) == 0 {
		return nil, errors.New("Antigravity staged home is missing")
	}
	return args, nil
}

// IsMuse reports whether this kind drives the same Muse Code installation as
// HarnessKindMuse, through the `muse-acp` bridge or the native `muse acp`
// subcommand. Home layout, login, quota, native sessions and import formats
// are shared; only the ACP transport differs.
func (k HarnessKind) IsMuse() bool {
	return k == HarnessKindMuse || k == HarnessKindMuseNative
}

// NativeIdentity identifies a conversation in its harness's native store.
type NativeIdentity struct {
	Harness         HarnessKind
	NativeSessionID string
}

// NativeIdentityKey canonicalizes harness aliases without changing the ID.
func NativeIdentityKey(harness HarnessKind, id string) NativeIdentity {
	if harness == HarnessKindMuseNative {
		harness = HarnessKindMuse
	}
	return NativeIdentity{Harness: harness, NativeSessionID: id}
}

// DiscoveredBySetup reports whether setup's automatic detection may add a
// profile for this kind.
//
// The native Muse adapter shares Muse Code's executable and home with the
// bridge adapter, so detecting it too would add a second profile for one
// installation on every Muse machine. A native profile is configured
// explicitly with `kind = "muse-native"`.
func (k HarnessKind) DiscoveredBySetup() bool {
	return k != HarnessKindMuseNative && k != HarnessKindRiver
}

// ProductLeaf is the directory name this kind uses under an XDG config or
// data base. Both Muse adapters drive the same `muse` installation, so they
// share one leaf even though their kind ids differ.
func (k HarnessKind) ProductLeaf() string {
	if k == HarnessKindMuseNative {
		return "muse"
	}
	return k.ID()
}

// HomeEnv is the environment variable used to isolate this harness's
// configuration.
func (k HarnessKind) HomeEnv() string {
	switch k {
	case HarnessKindRiver:
		return "MJ_RIVER_HOME" // Disposable staging only. RP keeps its own persistent home.
	case HarnessKindCodex:
		return "CODEX_HOME"
	case HarnessKindClaude:
		return "CLAUDE_CONFIG_DIR"
	case HarnessKindKimi:
		return "KIMI_CODE_HOME"
	case HarnessKindGrok:
		return "GROK_HOME"
	case HarnessKindMuse, HarnessKindMuseNative, HarnessKindOpenCode:
		return "XDG_CONFIG_HOME"
	case HarnessKindDsh:
		// Mjolnir gives dsh-acp this data directory and gives the pinned
		// DSH runtime a private `dsh-home` beneath it. Otherwise dsh-acp
		// would keep sessions in `.dsh-acp` under its working directory,
		// and DSH would use the target account's `~/.dsh`.
		return "DSH_ACP_DATA_DIR"
	case HarnessKindAntigravity:
		return "MJ_ANTIGRAVITY_HOME"
	case HarnessKindMcode:
		return "MINIMAX_DATA_DIR"
	case HarnessKindVibe:
		return "VIBE_HOME"
	case HarnessKindCopilot:
		// Copilot CLI's configuration, stored login, MCP servers, skills
		// and session state all live under this one directory.
		return "COPILOT_HOME"
	}
	panic(fmt.Sprintf("unknown harness kind %q", string(k)))
}

// DefaultHomeLeaf is the directory beneath the user's home the harness uses
// when HomeEnv is unset. The single source for both setup discovery and
// import.
func (k HarnessKind) DefaultHomeLeaf() string {
	switch k {
	case HarnessKindRiver:
		return ".local/share/mjolnir-river"
	case HarnessKindCodex:
		return ".codex"
	case HarnessKindClaude:
		return ".claude"
	case HarnessKindKimi:
		return ".kimi-code"
	case HarnessKindGrok:
		return ".grok"
	case HarnessKindMuse:
		return ".config/muse"
	case HarnessKindMuseNative:
		return ".config/muse"
	case HarnessKindOpenCode:
		return ".config/opencode"
	case HarnessKindDsh:
		// DeepSeek's own CLI, `dsh`, keeps its home here. Detection keys off
		// the user's DeepSeek installation; the dsh-acp bridge that serves a
		// session is installed on demand and proves nothing about one.
		return ".dsh"
	case HarnessKindAntigravity:
		return ".gemini"
	case HarnessKindMcode:
		return ".minimax"
	case HarnessKindVibe:
		return ".vibe"
	case HarnessKindCopilot:
		return ".copilot"
	}
	panic(fmt.Sprintf("unknown harness kind %q", string(k)))
}

// CredentialFileName is the harness-home-relative file that proves the
// harness is logged in. Join it onto a home with
// HarnessAuthenticationMarker.
//
// OpenCode 2 keeps its logins in its database rather than a file
// (AuthSchemeNativeLoginStore); this names the file a staged home carries
// them in, the JSON array `opencode auth export` prints, which every launch
// imports (OpencodeACPScript).
func (k HarnessKind) CredentialFileName() string {
	switch k {
	case HarnessKindRiver:
		// No file is staged or consulted. River Pilot owns its sign-in.
		return ".river-login"
	case HarnessKindCodex, HarnessKindGrok, HarnessKindMuse, HarnessKindMuseNative:
		return "auth.json"
	case HarnessKindClaude:
		return ".credentials.json"
	case HarnessKindKimi:
		return "credentials/kimi-code.json"
	case HarnessKindOpenCode:
		return ".data/opencode/mjolnir-credentials.json"
	case HarnessKindDsh:
		// dsh-acp keeps no login: it reads its key from its environment
		// (HarnessKind.APIKeyVariable), so every DSH profile authenticates
		// with an API key and nothing that decides a login reads this. No
		// dsh-acp release writes the file.
		return "auth.json"
	case HarnessKindAntigravity:
		return "antigravity-cli/antigravity-oauth-token"
	case HarnessKindMcode:
		return "auth.json"
	case HarnessKindVibe:
		return ".env"
	case HarnessKindCopilot:
		// Copilot CLI keeps a stored login here, under `authTokens`
		// (CopilotConfigHasLogin), when it does not use an OS credential
		// store. The file also exists, without a login, from the first
		// launch on, and opens with `//` comment lines (CredentialJSON).
		return "config.json"
	}
	panic(fmt.Sprintf("unknown harness kind %q", string(k)))
}

// HarnessKindClaudeGhRule is the Claude Code allow rule for the GitHub CLI
// (Rust's HarnessKind::CLAUDE_GH_RULE).
const HarnessKindClaudeGhRule = "Bash(gh:*)"

// GhApproval is where this harness accepts Mjolnir's `gh` approval. See
// GhApproval for how each destination is delivered to a session.
func (k HarnessKind) GhApproval() GhApproval {
	switch k {
	case HarnessKindCodex:
		// Codex loads every `rules/*.rules` file from its home.
		return GhApprovalStagedFile{Value: "rules/mj-gh.rules"}
	case HarnessKindClaude:
		return GhApprovalSessionOptions{}
	case HarnessKindKimi, HarnessKindGrok:
		return GhApprovalStagedFile{Value: "config.toml"}
	case HarnessKindMuse:
		// Muse keeps command prefixes in its adapter, not its settings.
		return GhApprovalAdapterEnvironment{Value: "MUSE_ACP_ALLOW_COMMAND_PREFIXES"}
	case HarnessKindMuseNative:
		// The native adapter asks over ACP; the worker answers.
		return GhApprovalAcpRequest{}
	case HarnessKindAntigravity:
		// agy's Auto mode answers commands from its project's grant file,
		// which the launch stages for the servers it registers.
		return GhApprovalLaunchFile{Value: "config/projects/default-cli-project.json"}
	case HarnessKindDsh, HarnessKindMcode, HarnessKindOpenCode, HarnessKindCopilot, HarnessKindVibe, HarnessKindRiver:
		// The worker answers `gh` permission requests over ACP.
		return GhApprovalAcpRequest{}
	}
	panic(fmt.Sprintf("unknown harness kind %q", string(k)))
}

// KeepsLoginsInDatabase reports whether this harness keeps its logins in its
// own database rather than a file Mjolnir can copy (OpenCode 2). Staging
// exports them into the staged home, the credential sync pushes a changed
// export to live sessions, and each launch imports it.
func (k HarnessKind) KeepsLoginsInDatabase() bool { return k == HarnessKindOpenCode }

// APIKeyVariable is the variable this harness reads its API key from, for a
// harness that has no login of its own. Every profile of such a harness
// authenticates with AuthSchemeApiKey.
func (k HarnessKind) APIKeyVariable() (string, bool) {
	switch k {
	case HarnessKindDsh:
		return "DEEPSEEK_API_KEY", true
	case HarnessKindMcode:
		return "MINIMAX_API_KEY", true
	case HarnessKindVibe:
		return "MISTRAL_API_KEY", true
	case HarnessKindCodex, HarnessKindClaude, HarnessKindKimi, HarnessKindGrok,
		HarnessKindMuse, HarnessKindMuseNative, HarnessKindOpenCode, HarnessKindAntigravity,
		HarnessKindCopilot, HarnessKindRiver:
		return "", false
	}
	panic(fmt.Sprintf("unknown harness kind %q", string(k)))
}

// OptionalTokenVariable is a variable this harness accepts a token from in
// place of its own login. A profile that names it in its `environment`
// authenticates with AuthSchemeApiKey; one that does not uses the harness's
// login.
//
// Copilot CLI reads COPILOT_GITHUB_TOKEN (gh's OAuth token, or a
// fine-grained personal access token with the "Copilot Requests"
// permission) ahead of its stored login. It also reads GH_TOKEN and
// GITHUB_TOKEN, which the worker strips from every harness: inside a
// session those name the session's own GitHub token, which may be one
// Copilot cannot use.
func (k HarnessKind) OptionalTokenVariable() (string, bool) {
	if k == HarnessKindCopilot {
		return "COPILOT_GITHUB_TOKEN", true
	}
	return "", false
}

// LaunchOwnedVariable is a variable Mjolnir sets on every launch of a
// harness, with where its value comes from instead.
type LaunchOwnedVariable struct {
	Name    string
	Instead l10n.Text
}

// LaunchOwnedEnvironment is the variables Mjolnir sets on every launch of
// this harness. A profile's `environment` cannot set them, because the launch
// would silently replace the value.
func (k HarnessKind) LaunchOwnedEnvironment() []LaunchOwnedVariable {
	switch k {
	case HarnessKindRiver:
		return []LaunchOwnedVariable{{Name: "RIVER_ACP_DAEMON_MODE", Instead: "River Pilot uses a private daemon for the profile"}}
	case HarnessKindDsh:
		return []LaunchOwnedVariable{
			{Name: "DSH_ACP_DSH_HOME", Instead: "native DSH state lives under the profile home"},
			{Name: "DSH_ACP_SYSTEM_PROMPT", Instead: "put DSH's instructions in AGENTS.md in the profile home"},
			{Name: "DSH_ACP_PERMISSION_MODE", Instead: "the target's permission mode decides it"},
		}
	case HarnessKindVibe:
		return []LaunchOwnedVariable{
			{Name: "VIBE_AUTH_MECHANISM", Instead: "Mjolnir uses an API key for Mistral Vibe"},
			{Name: "VIBE_DISABLE_EXTERNAL_MONITORING", Instead: "Mjolnir disables Mistral Vibe experiments and telemetry"},
			{Name: "VIBE_BYPASS_TOOL_PERMISSIONS", Instead: "the target's permission mode decides it"},
		}
	case HarnessKindCopilot:
		// Copilot's launch-time allow-all survives turning its `allow_all`
		// option off, and an update would replace the pinned binary.
		return []LaunchOwnedVariable{
			{Name: "COPILOT_ALLOW_ALL", Instead: "the target's permission mode decides it"},
			{Name: "COPILOT_AUTO_UPDATE", Instead: "Mjolnir pins the Copilot CLI version it runs"},
		}
	case HarnessKindCodex, HarnessKindClaude, HarnessKindKimi, HarnessKindGrok, HarnessKindMuse,
		HarnessKindMuseNative, HarnessKindOpenCode, HarnessKindAntigravity, HarnessKindMcode:
	}
	return nil
}

// SharesLocalLogin reports whether an earlier release linked the login of a
// session on this machine to the profile's own file, so a link of this
// harness's login in a staged home is recognized as one that an earlier
// release made (LoginCustody).
//
// Earlier releases linked a local Codex session's `auth.json` to the
// profile's, because Codex rereads the file before it refreshes. That made the
// Codex in the session a second refresher of the profile's grant. Sessions now
// hold copies without the refresh token, like every other target (#1874), so
// nothing links; a session started before that keeps its link until it is
// staged again, when the link is removed and a copy is written. The sync leaves
// such a link alone and never writes through it.
func (k HarnessKind) SharesLocalLogin() bool { return k == HarnessKindCodex }

// CatalogInputPaths are the profile-home-relative files whose contents decide
// what profile discovery reports for this harness. Changing one invalidates a
// discovered or failed catalog entry.
func (k HarnessKind) CatalogInputPaths() []string {
	switch k {
	case HarnessKindRiver:
		return nil
	case HarnessKindCodex:
		return []string{"config.toml", "models.json"}
	case HarnessKindClaude:
		return []string{"settings.json", ".claude.json"}
	case HarnessKindKimi, HarnessKindGrok:
		return []string{"config.toml"}
	case HarnessKindMuse, HarnessKindMuseNative:
		return []string{"settings.json"}
	case HarnessKindOpenCode:
		return []string{"opencode.json", "opencode.jsonc"}
	case HarnessKindAntigravity:
		return []string{"antigravity-cli/settings.json", "config/projects/default-cli-project.json"}
	case HarnessKindDsh:
		paths := slices.Clone(dshSdkPatchSources[:])
		for _, patch := range dshSdkPatchSources {
			dir := strings.TrimSuffix(patch, DshHomePatchFile)
			for _, name := range DshSdkMetadataFiles() {
				paths = append(paths, dir+name)
			}
		}
		return append(paths, DshHomePatchFile, k.AgentInstructionsFile())
	case HarnessKindMcode:
		return []string{}
	case HarnessKindVibe:
		return []string{"config.toml"}
	case HarnessKindCopilot:
		return []string{"settings.json"}
	}
	panic(fmt.Sprintf("unknown harness kind %v", k))
}

// CLIBinaryName is the harness's own command-line program, as found on PATH.
func (k HarnessKind) CLIBinaryName() string {
	switch k {
	case HarnessKindRiver:
		return "river-acp"
	case HarnessKindOpenCode:
		return "opencode"
	case HarnessKindDsh:
		// DeepSeek's `dsh`, not the dsh-acp bridge Mjolnir installs to serve
		// sessions: a machine carrying the bridge but no DeepSeek
		// installation has nothing to detect.
		return "dsh"
	case HarnessKindAntigravity:
		return "agy"
	case HarnessKindMcode:
		return "mcode"
	case HarnessKindVibe:
		return "vibe-acp"
	case HarnessKindCopilot:
		return "copilot"
	case HarnessKindMuseNative:
		return "muse"
	case HarnessKindCodex, HarnessKindClaude, HarnessKindKimi, HarnessKindGrok, HarnessKindMuse:
		return string(k)
	}
	panic(fmt.Sprintf("unknown harness kind %q", string(k)))
}

// AgentInstructionsFile is the personal instruction file in a profile home.
// StagedUserPath is where a session's staged home holds it.
func (k HarnessKind) AgentInstructionsFile() string {
	if k == HarnessKindClaude {
		return "CLAUDE.md"
	}
	if k == HarnessKindCopilot {
		// Copilot CLI's personal instructions, read from its home; it reads
		// a workspace's AGENTS.md itself.
		return "copilot-instructions.md"
	}
	return "AGENTS.md"
}

// StagedUserPath is where a session's staged home holds the file or directory
// of the person's that a profile home holds at name. They differ only for DSH.
// A DSH profile home is DSH's own home, while a session's DSH home is
// DshHomeDirectory inside the staged home, dsh-acp's data directory. DSH
// passes nothing in that data directory to the model.
func (k HarnessKind) StagedUserPath(name string) string {
	if k == HarnessKindDsh {
		return DshHomeDirectory + "/" + name
	}
	return name
}

// InheritedProfileEntry selects one instruction file or user directory.
// An existing empty file or directory opts out of inheritance.
func (k HarnessKind) InheritedProfileEntry(selected, name string, defaultHome *string) (string, os.FileInfo, error) {
	instructions := name == k.AgentInstructionsFile()
	homes := []string{selected}
	if defaultHome != nil && *defaultHome != selected {
		homes = append(homes, *defaultHome)
	}
	for _, home := range homes {
		if instructions && k == HarnessKindCodex {
			// Codex ignores blank overrides. Stage the winner as AGENTS.md
			// so the override cannot hide Mjolnir's appended session notes.
			override := filepath.Join(home, "AGENTS.override.md")
			info, err := os.Stat(override)
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				return override, nil, err
			}
			if err == nil && info.Mode().IsRegular() {
				data, err := os.ReadFile(override)
				if err != nil {
					return override, nil, err
				}
				if len(bytes.TrimSpace(data)) != 0 {
					return override, info, nil
				}
			}
		}
		path := filepath.Join(home, name)
		// Only an absent entry permits inheritance. A dangling link still
		// occupies the name and must never enable default command approvals.
		info, err := os.Lstat(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err == nil && ModeIsLink(info.Mode()) {
			target, statErr := os.Stat(path)
			if errors.Is(statErr, fs.ErrNotExist) {
				return path, info, nil
			}
			info, err = target, statErr
		}
		if err == nil && !instructions && !info.IsDir() {
			return path, nil, fmt.Errorf("profile entry %s must be a directory", path)
		}
		return path, info, err
	}
	return filepath.Join(selected, name), nil, nil
}

// SyncedSkillDirs is the profile-home-relative directories Hel keeps in sync
// for a profile. StagedUserPath is where a staged home holds each one.
//
// Every harness resolves user skills from a `skills/` directory under its
// home, matching the provisioning allowlist the controller stages.
func (k HarnessKind) SyncedSkillDirs() []string { return []string{"skills"} }

// HarnessOwnedSkillPaths is the home-relative paths inside a synced skills
// directory that the harness writes and maintains itself. Skills sync
// neither reads, copies, nor replaces them.
//
// Claude Code provisions `skills/synced/<org>_<user>/` from the user's
// claude.ai account and re-syncs it on its own; `skills/.trash/` is where it
// moves skills it removed. The Codex CLI writes its built-in skills into
// `skills/.system/`, with a `.codex-system-skills.marker` file there.
//
// Kimi, Grok, Muse and OpenCode keep none inside `skills/`. Kimi registers
// its built-in skills in memory, Grok caches its bundled skills under
// `bundled/skills/`, Muse writes its own under its data directory
// (`.data/muse/skills/` in a Mjolnir home), and OpenCode embeds its built-in
// skill. DSH writes none.
func (k HarnessKind) HarnessOwnedSkillPaths() []string {
	switch k {
	case HarnessKindClaude:
		return []string{"skills/synced", "skills/.trash"}
	case HarnessKindCodex:
		return []string{"skills/.system"}
	case HarnessKindKimi, HarnessKindGrok, HarnessKindMuse, HarnessKindMuseNative,
		HarnessKindOpenCode, HarnessKindDsh, HarnessKindAntigravity, HarnessKindMcode,
		HarnessKindCopilot, HarnessKindVibe, HarnessKindRiver:
		return nil
	}
	panic(fmt.Sprintf("unknown harness kind %q", string(k)))
}

// ID is the lowercase stable identifier used in config, storage, and the
// HTTP API.
func (k HarnessKind) ID() string {
	if k == HarnessKindOpenCode {
		return "opencode"
	}
	return string(k)
}

// DisplayName is the product name shown to people.
func (k HarnessKind) DisplayName() string { //l10n:ignore a product or provider name, the same in every language
	switch k {
	case HarnessKindCodex:
		return "Codex"
	case HarnessKindClaude:
		return "Claude Code"
	case HarnessKindKimi:
		return "Kimi Code"
	case HarnessKindGrok:
		return "Grok Build"
	case HarnessKindMuse:
		return "Muse Code"
	case HarnessKindMuseNative:
		return "Muse Code (native)"
	case HarnessKindOpenCode:
		return "OpenCode"
	case HarnessKindDsh:
		return "DSH"
	case HarnessKindAntigravity:
		return "Antigravity"
	case HarnessKindMcode:
		return "MiniMax Code"
	case HarnessKindRiver:
		return "River Pilot"
	case HarnessKindVibe:
		return "Mistral Vibe"
	case HarnessKindCopilot:
		return "Copilot CLI"
	}
	panic(fmt.Sprintf("unknown harness kind %q", string(k)))
}

// InstallAdvice is how to install this harness's own CLI, as the start of a
// sentence: "Install it with `npm install -g @openai/codex` (Node.js 22 or
// newer)". `mj login` and launch preflight say it when the CLI is missing.
func (k HarnessKind) InstallAdvice() string {
	switch k {
	case HarnessKindRiver:
		return "Install river-acp and River Pilot on this Linux host"
	case HarnessKindCodex:
		return "Install it with `npm install -g @openai/codex` (Node.js 22 or newer)"
	case HarnessKindClaude:
		return "Install it with `npm install -g @anthropic-ai/claude-code`"
	case HarnessKindDsh:
		return "Mjolnir installs the managed @brokkai/dsh-acp package and its pinned DSH runtime"
	case HarnessKindMuseNative:
		return "Install Muse Code; the native ACP adapter is its `muse acp` subcommand"
	case HarnessKindCopilot:
		return "Install it with `npm install -g @github/copilot` (Node.js 22 or newer), `brew install --cask copilot-cli`, or `winget install GitHub.Copilot`"
	default:
		return fmt.Sprintf("Install the %s CLI", k.DisplayName())
	}
}

// HarnessKindEveryDisplayNameOr is every automatically detected harness by
// product name, in HarnessKindAll order, as a list that ends with "or":
// "Codex, Claude Code, Kimi Code, Grok Build, Muse Code, or OpenCode".
// Messages that say no agent was found use it, so each one names every agent
// Mjolnir looks for. The explicitly configured native Muse adapter is left
// out.
//
// It is in English: the daemon's setup checks use it.
func HarnessKindEveryDisplayNameOr() string {
	return HarnessKindEveryDisplayNameOrIn(l10n.For(l10n.English))
}

// HarnessKindEveryDisplayNameOrIn is HarnessKindEveryDisplayNameOr joined in
// l's language, for a sentence drawn in that language.
func HarnessKindEveryDisplayNameOrIn(l l10n.Localizer) string {
	names := make([]string, 0, len(HarnessKindAll))
	for _, kind := range HarnessKindAll {
		if kind.DiscoveredBySetup() {
			names = append(names, kind.DisplayName())
		}
	}
	if len(names) == 0 {
		panic("a detected harness exists")
	}
	return l.F("%s, or %s", strings.Join(names[:len(names)-1], ", "), names[len(names)-1])
}

// ExecutionEnforcement is how this harness realizes a target-level execution
// policy. Configured approvals preserve harness configuration, except that
// Codex, Claude, Muse and Antigravity select their guardian mode explicitly.
// Unconstrained targets run every harness without approval checks; only the
// sandbox is disabled for Muse, whose profile may opt back into auto-review.
func (k HarnessKind) ExecutionEnforcement(policy ExecutionPolicy) (ExecutionEnforcement, bool) {
	unconstrained := policy.IsUnconstrained()
	switch {
	// Antigravity's guardian is its Auto mode: agy approves workspace edits,
	// runs commands in its terminal sandbox, and has a separate reviewer
	// agent clear or ask about commands that would leave it. Unconstrained
	// targets use Default mode, which has no reviewer, and the flag that
	// approves every request except agy's own system command denylist.
	case k == HarnessKindAntigravity:
		enforcement := ExecutionEnforcement{label: "auto / guardian", acpMode: staticString("auto")}
		if unconstrained {
			enforcement.label = "default / skip-permissions"
			enforcement.acpMode = staticString("default")
			enforcement.launchFlag = staticString("--dangerously-skip-permissions")
		}
		return enforcement, true
	case k == HarnessKindMuse && unconstrained:
		// Isolated targets run Muse without permission checks, like
		// OpenCode's `permission = "allow"`: `allowAll` emits no permission
		// requests, so the adapter's client-side auto-review would have
		// nothing to decide, and it stays off. The container remains the
		// isolation boundary, so only the sandbox is off.
		//
		// muse-acp 0.10 puts Default, Read-only, and Plan on `mode` and the
		// approval policy on `approval_mode`. Container images built before
		// it keep the approval policy on `mode`.
		return ExecutionEnforcement{
			label:             "allowAll / no-review / sandbox-off / :ask-me",
			acpMode:           staticString("allowAll"),
			acpModeSelector:   staticString("approval_mode"),
			acpSetting:        &[2]string{"auto_review", "off"},
			launchEnvironment: &[2]string{"MUSE_APPROVAL_MODE", "allowAll"},
			launchArgument:    &LaunchArgument{Variable: "MUSE_SERVE_ARGS", Word: "--disable-sandbox", Present: true},
			stagedSetting:     museStagedSetting(),
		}, true
	// Muse's guardian is muse-acp's auto-review: a read-only Muse reviewer
	// answers each approval, and a failed review denies. `muse serve`
	// refuses Muse's own `:auto-review` profile, so the staged profile asks
	// and the adapter's reviewer answers. The sandbox stays on even when a
	// profile's MUSE_SERVE_ARGS disables it.
	case k == HarnessKindMuse:
		return ExecutionEnforcement{
			label:             "promptUnmatched / auto-review / :ask-me",
			acpMode:           staticString("promptUnmatched"),
			acpModeSelector:   staticString("approval_mode"),
			acpSetting:        &[2]string{"auto_review", "on"},
			launchEnvironment: &[2]string{"MUSE_APPROVAL_MODE", "promptUnmatched"},
			launchArgument:    &LaunchArgument{Variable: "MUSE_SERVE_ARGS", Word: "--disable-sandbox", Present: false},
			stagedSetting:     museStagedSetting(),
		}, true
	case k == HarnessKindCodex && !unconstrained:
		return ExecutionEnforcement{
			label:             "agent / guardian",
			acpMode:           staticString("agent"),
			launchEnvironment: &[2]string{"INITIAL_AGENT_MODE", "agent"},
		}, true
	case k == HarnessKindCodex:
		return ExecutionEnforcement{
			label:             "agent-full-access",
			acpMode:           staticString("agent-full-access"),
			launchEnvironment: &[2]string{"INITIAL_AGENT_MODE", "agent-full-access"},
		}, true
	// Claude's guardian defaults to its Auto mode; a profile's
	// `claude_permission_mode` picks another.
	case k == HarnessKindClaude && !unconstrained:
		return HarnessKindClaudeGuardianEnforcement(ClaudePermissionModeAuto), true
	// dsh-acp records each session's permission policy and keeps it across
	// `session/load`, so the policy is selected on every open: a resumed
	// session, or one moved from a container to a raw target, must not keep
	// an earlier one. `ask` sends every write, command and MCP call to Hel as
	// a permission request.
	case k == HarnessKindDsh && !unconstrained:
		return ExecutionEnforcement{label: "permission-ask", acpSetting: &[2]string{"permission_mode", "ask"}}, true
	// Copilot CLI keeps each session's `allow_all` option across
	// `session/load`, so the policy is selected on every open. `off` sends
	// every tool, path and URL request to Hel as a permission request. Its
	// `auto` value is an LLM review that Copilot says is not a security
	// boundary, so it is never chosen.
	//
	// The policy also selects Copilot's Agent mode, so it owns the `mode`
	// selector: only Agent and Plan pass. Copilot's Autopilot mode turns
	// `allow_all` on by itself, which would skip the approvals.
	case k == HarnessKindCopilot && !unconstrained:
		return ExecutionEnforcement{
			label:      "agent / allow-all-off",
			acpMode:    staticString(CopilotAgentMode),
			acpSetting: &[2]string{"allow_all", "off"},
		}, true
	case k == HarnessKindVibe:
		mode := "ask"
		if unconstrained {
			mode = "auto-approve"
		}
		return ExecutionEnforcement{
			label:             mode,
			acpMode:           &mode,
			launchEnvironment: &[2]string{"VIBE_BYPASS_TOOL_PERMISSIONS", "false"},
		}, true
	// Every remaining harness keeps the configuration its user wrote.
	case !unconstrained:
		return ExecutionEnforcement{}, false
	case k == HarnessKindClaude:
		return ExecutionEnforcement{
			label:          "bypassPermissions / sandbox-off",
			acpMode:        staticString("bypassPermissions"),
			sessionSandbox: new(bool),
		}, true
	case k == HarnessKindKimi:
		return ExecutionEnforcement{label: "auto", acpMode: staticString("auto")}, true
	case k == HarnessKindGrok:
		return ExecutionEnforcement{
			label:             "always-approve / sandbox-off",
			launchFlag:        staticString("--always-approve"),
			launchEnvironment: &[2]string{"GROK_SANDBOX", "off"},
		}, true
	// OpenCode reads permission rules from its config file; `allow` is its
	// shorthand for allowing every tool without a prompt.
	case k == HarnessKindOpenCode:
		return ExecutionEnforcement{
			label:         "permission-allow",
			stagedSetting: &StagedSetting{File: "opencode.json", Path: []string{"permission"}, Value: "allow"},
		}, true
	case k == HarnessKindMcode || k == HarnessKindRiver:
		return ExecutionEnforcement{}, false
	// `muse acp` exposes the approval policy as its Mode selector and takes
	// the sandbox posture at process start. An isolated target selects Allow
	// all and starts the host with its sandbox off; the host still trusts the
	// workspace so project rules load.
	case k == HarnessKindMuseNative:
		return ExecutionEnforcement{
			label:      "allowAll / sandbox-off",
			acpMode:    staticString("allowAll"),
			launchFlag: staticString("--disable-sandbox"),
		}, true
	// Copilot's optional command sandbox is off unless a person turns it
	// on; `on` approves every tool, path and URL request without asking.
	case k == HarnessKindCopilot:
		return ExecutionEnforcement{label: "allow-all-on", acpSetting: &[2]string{"allow_all", "on"}}, true
	// dsh-acp has no sandbox to disable; `allow` stops it asking.
	case k == HarnessKindDsh:
		return ExecutionEnforcement{label: "permission-allow", acpSetting: &[2]string{"permission_mode", "allow"}}, true
	}
	panic(fmt.Sprintf("unknown harness kind %q", string(k)))
}

// GuardianReviewerEnforcement keeps the reviewed session's configured
// approvals unless the harness can approve changes without asking the
// reviewer. Guardian reviewers only run under configured approvals.
func (k HarnessKind) GuardianReviewerEnforcement(choices ApprovalChoices) *ExecutionEnforcement {
	switch k {
	case HarnessKindAntigravity:
		// Auto permits workspace edits and sandboxed commands. Default asks.
		return &ExecutionEnforcement{acpMode: staticString("default")}
	case HarnessKindMuse:
		// Send unmatched requests to the worker for refusal. Never start
		// a second automatic reviewer inside muse-acp.
		return &ExecutionEnforcement{
			acpMode:         staticString("promptUnmatched"),
			acpModeSelector: staticString("approval_mode"),
			acpSetting:      &[2]string{"auto_review", "off"},
		}
	case HarnessKindDsh:
		// dsh-acp 0.8.4's read-only preset still reads absolute paths.
		return &ExecutionEnforcement{acpSetting: &[2]string{"permission_mode", "deny"}}
	default:
		enforcement, ok := k.ResolveExecutionEnforcement(ExecutionPolicyConfiguredApprovals, choices)
		if !ok {
			return nil
		}
		return &enforcement
	}
}

// staticString is a pointer to a copy of value, for the optional fields of
// ExecutionEnforcement.
func staticString(value string) *string { return &value }

// museStagedSetting is the profile both Muse policies stage.
func museStagedSetting() *StagedSetting {
	return &StagedSetting{
		File:          "settings.json",
		Path:          []string{"permissions", "default_profile"},
		Value:         ":ask-me",
		ObjectVersion: &StagedObjectVersion{Key: "schema_version", Version: 1},
	}
}

// HarnessKindClaudeGuardianEnforcement is Claude under configured approvals,
// in the profile's chosen mode.
func HarnessKindClaudeGuardianEnforcement(mode ClaudePermissionMode) ExecutionEnforcement {
	var label string
	switch mode {
	case ClaudePermissionModeAuto, "": // the zero value is Rust's default, Auto
		label = "auto / guardian"
	case ClaudePermissionModeAcceptEdits:
		label = "acceptEdits / guardian"
	case ClaudePermissionModeManual:
		label = "default / guardian"
	default:
		panic(fmt.Sprintf("unclassified claude permission mode %v", mode))
	}
	return ExecutionEnforcement{label: label, acpMode: staticString(mode.ACPMode())}
}

// ResolveExecutionEnforcement is execution enforcement for policy, honoring
// a Claude profile's claude_permission_mode choice.
func (k HarnessKind) ResolveExecutionEnforcement(policy ExecutionPolicy, choices ApprovalChoices) (ExecutionEnforcement, bool) {
	if k == HarnessKindClaude && policy == ExecutionPolicyConfiguredApprovals {
		return HarnessKindClaudeGuardianEnforcement(choices.ClaudePermissionMode), true
	}
	return k.ExecutionEnforcement(policy)
}

// ConfigureExecutionEnvironment applies the launch environment required to
// realize policy. The controller writes this into new launch configs, and the
// worker repeats it so persisted configs from older Hel versions acquire the
// same enforcement after an upgrade.
func (k HarnessKind) ConfigureExecutionEnvironment(policy ExecutionPolicy, environment map[string]string) error {
	target := SshHostOsPosix
	if runtime.GOOS == "windows" {
		target = SshHostOsWindows
	}
	return k.ConfigureExecutionEnvironmentForTarget(policy, environment, target)
}

func (k HarnessKind) ConfigureExecutionEnvironmentForTarget(policy ExecutionPolicy, environment map[string]string, target SshHostOs) error {
	enforcement, ok := k.ExecutionEnforcement(policy)
	if !ok {
		return nil
	}
	applyExecutionEnforcementEnvironment(enforcement, environment, target)
	return nil
}

// applyExecutionEnforcementEnvironment is the shared body of
// HarnessKind.ConfigureExecutionEnvironment and
// HarnessProfile.ConfigureExecutionEnvironment: the launch argument, then the
// launch environment.
func applyExecutionEnforcementEnvironment(enforcement ExecutionEnforcement, environment map[string]string, target SshHostOs) {
	if argument, ok := enforcement.LaunchArgument(); ok {
		_, args, _ := LookupEnvironmentKeyForTarget(environment, argument.Variable, target)
		words := strings.Fields(args)
		hasWord := false
		for _, word := range words {
			if word == argument.Word {
				hasWord = true
				break
			}
		}
		if argument.Present && !hasWord {
			if args != "" {
				args += " "
			}
			SetEnvironmentForTarget(environment, argument.Variable, args+argument.Word, target)
		} else if !argument.Present && hasWord {
			// The harness splits this variable on whitespace without quoting,
			// so rejoining the other words keeps their meaning.
			rest := make([]string, 0, len(words))
			for _, word := range words {
				if word != argument.Word {
					rest = append(rest, word)
				}
			}
			if len(rest) == 0 {
				RemoveEnvironmentForTarget(environment, argument.Variable, target)
			} else {
				SetEnvironmentForTarget(environment, argument.Variable, strings.Join(rest, " "), target)
			}
		}
	}
	if key, value, ok := enforcement.LaunchEnvironment(); ok {
		SetEnvironmentForTarget(environment, key, value, target)
	}
}

// MjolnirGuardianReviews reports whether requests that reach Mjolnir are
// eligible for its guardian.
func (k HarnessKind) MjolnirGuardianReviews(policy ExecutionPolicy, choices ApprovalChoices) bool {
	return policy == ExecutionPolicyConfiguredApprovals && choices.MjolnirGuardian
}

// LaunchFlagFor is the launch flag the bridge command line carries, if any.
func (k HarnessKind) LaunchFlagFor(policy ExecutionPolicy) (string, bool) {
	enforcement, ok := k.ExecutionEnforcement(policy)
	if !ok {
		return "", false
	}
	return enforcement.LaunchFlag()
}

// MCPConfigFile is the file in a staged harness home that holds its MCP
// server list, for the harnesses that read that list from disk rather than
// over ACP.
func (k HarnessKind) MCPConfigFile() (string, bool) {
	switch k {
	case HarnessKindClaude:
		return ".claude.json", true
	case HarnessKindKimi:
		return "mcp.json", true
	case HarnessKindCodex, HarnessKindGrok, HarnessKindMuse, HarnessKindMuseNative,
		HarnessKindOpenCode, HarnessKindDsh, HarnessKindAntigravity, HarnessKindMcode,
		HarnessKindCopilot, HarnessKindVibe, HarnessKindRiver:
		return "", false
	}
	panic(fmt.Sprintf("unknown harness kind %q", string(k)))
}

// SupportsDelegationTools reports whether this harness receives Mjolnir's
// delegation tools: a parent's `spawn` and related tools, and a child's
// `handback`. Such a harness gets the subagent choice in the wizards. Claude
// reads the tools from its staged profile; Codex, DSH and OpenCode take them
// over ACP, and DSH and OpenCode read the delegation policy from their staged
// AGENTS.md.
func (k HarnessKind) SupportsDelegationTools() bool {
	switch k {
	case HarnessKindClaude, HarnessKindCodex, HarnessKindDsh, HarnessKindOpenCode, HarnessKindAntigravity, HarnessKindMcode, HarnessKindMuseNative,
		HarnessKindCopilot:
		return true
	default:
		return false
	}
}

// SupportsReviewGate reports whether a session on this harness is offered the
// review tools, and a primary one can be held to push review: the `mj-review`
// server, the push hook and MJ_REVIEW_GATE. Separate from
// SupportsDelegationTools, which OpenCode satisfies without having the gate.
func (k HarnessKind) SupportsReviewGate() bool {
	switch k {
	case HarnessKindClaude, HarnessKindCodex, HarnessKindDsh, HarnessKindKimi, HarnessKindAntigravity:
		return true
	default:
		return false
	}
}

// HasNativeSubagents reports whether the harness has sub-agents of its own,
// which the Native delegation choice keeps. Antigravity has none that
// Mjolnir offers, so Native would do nothing for it. DSH's runtime has its
// own sub-agents; Mjolnir removes their plugins unless the session keeps
// Native.
func (k HarnessKind) HasNativeSubagents() bool {
	return k != HarnessKindAntigravity
}

// NativeSessionDirs is the harness-home-relative directories that hold its
// native session files, scanned when a checkpoint captures or restores native
// state.
func (k HarnessKind) NativeSessionDirs() []string {
	switch k {
	case HarnessKindRiver:
		return nil // Threads live in the persistent River Pilot database.
	case HarnessKindCodex:
		return []string{"sessions", "archived_sessions"}
	case HarnessKindClaude:
		return []string{"projects", "session-env", "file-history"}
	case HarnessKindKimi, HarnessKindGrok:
		return []string{"sessions"}
	case HarnessKindDsh:
		return []string{"sessions", "dsh-home/sessions"}
	case HarnessKindMuse, HarnessKindMuseNative:
		return []string{".data/muse/sessions"}
	case HarnessKindOpenCode:
		return []string{".data/opencode"}
	case HarnessKindAntigravity:
		// agy's conversation database and, beside it, the files each
		// conversation owns, such as the full output of a long command.
		return []string{"antigravity-cli/conversations", "antigravity-cli/brain"}
	case HarnessKindMcode:
		// MiniMax Code's conversation directories, the database whose
		// session records point mcode at them, and its per-session files.
		return []string{"v2/sessions", "v2/sqlite", "sessions"}
	case HarnessKindVibe:
		// Beside the conversations, the store of the plugin files each one
		// recorded when it started. Vibe refuses to load a conversation
		// whose recorded files are gone. `packages`, unpacked from the
		// store, is rebuilt.
		return []string{"logs/session/unified", "logs/session/plugins/manifests", "logs/session/plugins/blobs"}
	case HarnessKindCopilot:
		// One directory per session: `workspace.yaml`, `events.jsonl`,
		// its files and checkpoints.
		return []string{"session-state"}
	}
	panic(fmt.Sprintf("unknown harness kind %q", string(k)))
}

// MCPServersNeedAdvertisedHTTP reports whether this harness's adapter passes
// on the MCP servers a session offers only when its `initialize` advertises
// HTTP MCP. muse-acp forwards them to Muse only under the host's session MCP
// grant, advertises HTTP MCP exactly then, and otherwise drops every server
// with a log line.
func (k HarnessKind) MCPServersNeedAdvertisedHTTP() bool {
	return k == HarnessKindMuse || k == HarnessKindRiver
}

// BridgeArgs is the harness-specific arguments that start its ACP stdio
// server.
func (k HarnessKind) BridgeArgs(policy ExecutionPolicy) []string {
	flag, hasFlag := k.LaunchFlagFor(policy)
	switch k {
	// dsh-acp is an ACP server and nothing else.
	case HarnessKindCodex, HarnessKindClaude, HarnessKindMuse, HarnessKindDsh, HarnessKindVibe, HarnessKindRiver:
		return []string{}
	case HarnessKindKimi, HarnessKindOpenCode, HarnessKindMcode:
		return []string{"acp"}
	case HarnessKindCopilot:
		return []string{"--acp"}
	// `muse acp` reads project AGENTS.md and rules only in a trusted
	// workspace; Mjolnir's own session instructions arrive through the
	// staged home's user `AGENTS.md`.
	case HarnessKindMuseNative:
		args := []string{"acp", "--trust-workspace"}
		if hasFlag {
			args = append(args, flag)
		}
		return args
	case HarnessKindGrok:
		args := []string{"agent"}
		if hasFlag {
			args = append(args, flag)
		}
		return append(args, "stdio")
	case HarnessKindAntigravity:
		args := []string{"acp", "--disable-telemetry"}
		if hasFlag {
			args = append(args, flag)
		}
		return args
	}
	panic(fmt.Sprintf("unknown harness kind %q", string(k)))
}

// ParseHarnessKind is FromStr for HarnessKind: it reads an ID.
func ParseHarnessKind(value string) (HarnessKind, error) {
	for _, kind := range HarnessKindAll {
		if kind.ID() == value {
			return kind, nil
		}
	}
	return "", fmt.Errorf("unknown harness kind %s", debugString(value))
}

// ParseHarnessFlag accepts both the configuration spelling and the stable ID.
func ParseHarnessFlag(text string) (HarnessKind, error) {
	text = strings.TrimSpace(text)
	for _, kind := range HarnessKindAll {
		if strings.EqualFold(text, string(kind)) || strings.EqualFold(text, kind.ID()) {
			return kind, nil
		}
	}
	return "", fmt.Errorf("unknown harness kind %s", debugString(text))
}

// QuotaProvider is the company that meters a profile's allowance,
// independent of its harness.
//
//sumtype:decl
type QuotaProvider interface {
	isQuotaProvider()
	DisplayName() string
	// LaunchPreferenceKey is a launch preference key in the existing store
	// and feed: profile IDs cannot contain a colon, and the serialized
	// provider distinguishes named companies from custom endpoints with the
	// same display name. False for a provider still resolving or unavailable.
	LaunchPreferenceKey() (string, bool)
}

type QuotaProviderAnthropic struct{}
type QuotaProviderOpenAI struct{}
type QuotaProviderGoogle struct{}
type QuotaProviderXAI struct{}
type QuotaProviderMoonshot struct{}
type QuotaProviderDeepSeek struct{}
type QuotaProviderZai struct{}
type QuotaProviderMeta struct{}

// QuotaProviderOther is a provider that is not one of the named companies: a
// custom endpoint, or a placeholder for a profile whose provider cannot be
// named yet.
type QuotaProviderOther struct {
	// Value is the provider's name (a host or an id); for a placeholder, the
	// name of the harness whose provider is unknown.
	Value string
	// Placeholder says why Value is not a provider's name yet. It is part of
	// the provider's identity, which is why it is not folded into Value's
	// text: the words shown for it are chosen where it is drawn.
	Placeholder QuotaProviderPlaceholder
}

// QuotaProviderPlaceholder is what a QuotaProviderOther stands in for.
type QuotaProviderPlaceholder uint8

const (
	// QuotaProviderNamed is an ordinary provider named by Value.
	QuotaProviderNamed QuotaProviderPlaceholder = iota
	// QuotaProviderResolving is a profile whose provider is still being read.
	QuotaProviderResolving
	// QuotaProviderUnavailable is a profile whose provider could not be read.
	QuotaProviderUnavailable
)

// The wire form of a placeholder is the English sentence older builds wrote
// as an ordinary provider's name; UnmarshalQuotaProviderJSON is the one place
// that reads it back.
const (
	quotaProviderResolvingSuffix   = " (resolving)"
	quotaProviderUnavailableSuffix = " (provider unavailable)"
)

func (QuotaProviderAnthropic) isQuotaProvider() {}
func (QuotaProviderOpenAI) isQuotaProvider()    {}
func (QuotaProviderGoogle) isQuotaProvider()    {}
func (QuotaProviderXAI) isQuotaProvider()       {}
func (QuotaProviderMoonshot) isQuotaProvider()  {}
func (QuotaProviderDeepSeek) isQuotaProvider()  {}
func (QuotaProviderZai) isQuotaProvider()       {}
func (QuotaProviderMeta) isQuotaProvider()      {}
func (QuotaProviderOther) isQuotaProvider()     {}

func (p QuotaProviderAnthropic) LaunchPreferenceKey() (string, bool) {
	return quotaProviderLaunchPreferenceKey(p)
}
func (p QuotaProviderOpenAI) LaunchPreferenceKey() (string, bool) {
	return quotaProviderLaunchPreferenceKey(p)
}
func (p QuotaProviderGoogle) LaunchPreferenceKey() (string, bool) {
	return quotaProviderLaunchPreferenceKey(p)
}
func (p QuotaProviderXAI) LaunchPreferenceKey() (string, bool) {
	return quotaProviderLaunchPreferenceKey(p)
}
func (p QuotaProviderMoonshot) LaunchPreferenceKey() (string, bool) {
	return quotaProviderLaunchPreferenceKey(p)
}
func (p QuotaProviderDeepSeek) LaunchPreferenceKey() (string, bool) {
	return quotaProviderLaunchPreferenceKey(p)
}
func (p QuotaProviderZai) LaunchPreferenceKey() (string, bool) {
	return quotaProviderLaunchPreferenceKey(p)
}
func (p QuotaProviderMeta) LaunchPreferenceKey() (string, bool) {
	return quotaProviderLaunchPreferenceKey(p)
}
func (p QuotaProviderOther) LaunchPreferenceKey() (string, bool) {
	return quotaProviderLaunchPreferenceKey(p)
}

func quotaProviderLaunchPreferenceKey(provider QuotaProvider) (string, bool) {
	if other, ok := provider.(QuotaProviderOther); ok && other.Placeholder != QuotaProviderNamed {
		return "", false
	}
	encoded, err := SerdeJSON(provider)
	if err != nil {
		panic(fmt.Sprintf("provider serializes: %v", err))
	}
	return "provider:" + string(encoded), true
}

func (QuotaProviderAnthropic) DisplayName() string { return "Anthropic" } //l10n:ignore a product or provider name, the same in every language
func (QuotaProviderOpenAI) DisplayName() string    { return "OpenAI" }    //l10n:ignore a product or provider name, the same in every language
func (QuotaProviderGoogle) DisplayName() string    { return "Google" }    //l10n:ignore a product or provider name, the same in every language
func (QuotaProviderXAI) DisplayName() string       { return "xAI" }       //l10n:ignore a product or provider name, the same in every language
func (QuotaProviderMoonshot) DisplayName() string  { return "Moonshot" }  //l10n:ignore a product or provider name, the same in every language
func (QuotaProviderDeepSeek) DisplayName() string  { return "DeepSeek" }  //l10n:ignore a product or provider name, the same in every language
func (QuotaProviderZai) DisplayName() string       { return "Z.ai" }      //l10n:ignore a product or provider name, the same in every language
func (QuotaProviderMeta) DisplayName() string      { return "Meta" }      //l10n:ignore a product or provider name, the same in every language
func (p QuotaProviderOther) DisplayName() string {
	switch p.Placeholder {
	case QuotaProviderResolving:
		return l10n.F("%s (resolving)", p.Value)
	case QuotaProviderUnavailable:
		return l10n.F("%s (provider unavailable)", p.Value)
	case QuotaProviderNamed:
	}
	return p.Value
}

// QuotaProvider serializes as serde's externally tagged enum: a unit variant
// is its name and Other is `{"Other": name}`.
func (QuotaProviderAnthropic) MarshalJSON() ([]byte, error) { return []byte(`"Anthropic"`), nil }
func (QuotaProviderOpenAI) MarshalJSON() ([]byte, error)    { return []byte(`"OpenAI"`), nil }
func (QuotaProviderGoogle) MarshalJSON() ([]byte, error)    { return []byte(`"Google"`), nil }
func (QuotaProviderXAI) MarshalJSON() ([]byte, error)       { return []byte(`"XAI"`), nil }
func (QuotaProviderMoonshot) MarshalJSON() ([]byte, error)  { return []byte(`"Moonshot"`), nil }
func (QuotaProviderDeepSeek) MarshalJSON() ([]byte, error)  { return []byte(`"DeepSeek"`), nil }
func (QuotaProviderZai) MarshalJSON() ([]byte, error)       { return []byte(`"Zai"`), nil }
func (QuotaProviderMeta) MarshalJSON() ([]byte, error)      { return []byte(`"Meta"`), nil }
func (p QuotaProviderOther) MarshalJSON() ([]byte, error) {
	name := p.Value
	switch p.Placeholder {
	case QuotaProviderResolving:
		name += quotaProviderResolvingSuffix
	case QuotaProviderUnavailable:
		name += quotaProviderUnavailableSuffix
	case QuotaProviderNamed:
	}
	return json.Marshal(map[string]string{"Other": name})
}

// UnmarshalQuotaProviderJSON reads serde's externally tagged QuotaProvider.
// Fields holding a QuotaProvider decode through it.
func UnmarshalQuotaProviderJSON(data []byte) (QuotaProvider, error) {
	var name string
	if err := json.Unmarshal(data, &name); err == nil {
		switch name {
		case "Anthropic":
			return QuotaProviderAnthropic{}, nil
		case "OpenAI":
			return QuotaProviderOpenAI{}, nil
		case "Google":
			return QuotaProviderGoogle{}, nil
		case "XAI":
			return QuotaProviderXAI{}, nil
		case "Moonshot":
			return QuotaProviderMoonshot{}, nil
		case "DeepSeek":
			return QuotaProviderDeepSeek{}, nil
		case "Zai":
			return QuotaProviderZai{}, nil
		case "Meta":
			return QuotaProviderMeta{}, nil
		case "Other":
			return nil, errors.New("invalid type: unit variant, expected newtype variant")
		}
		return nil, serdeUnknownVariant(name, "Anthropic", "OpenAI", "Google", "XAI", "Moonshot", "DeepSeek", "Zai", "Meta", "Other")
	}
	var tagged map[string]json.RawMessage
	if err := json.Unmarshal(data, &tagged); err != nil || len(tagged) != 1 {
		return nil, fmt.Errorf("invalid type: %s, expected enum QuotaProvider", serdeUnexpected(data))
	}
	for variant, content := range tagged {
		if variant != "Other" {
			return nil, serdeUnknownVariant(variant, "Anthropic", "OpenAI", "Google", "XAI", "Moonshot", "DeepSeek", "Zai", "Meta", "Other")
		}
		var value string
		if err := json.Unmarshal(content, &value); err != nil {
			return nil, err
		}
		if name, ok := strings.CutSuffix(value, quotaProviderResolvingSuffix); ok {
			return QuotaProviderOther{Value: name, Placeholder: QuotaProviderResolving}, nil
		}
		if name, ok := strings.CutSuffix(value, quotaProviderUnavailableSuffix); ok {
			return QuotaProviderOther{Value: name, Placeholder: QuotaProviderUnavailable}, nil
		}
		return QuotaProviderOther{Value: value}, nil
	}
	panic("unreachable")
}

// QuotaProviderOrdinal is the position of p's variant in declaration order,
// which with QuotaProviderOther's name is Rust's derived Ord.
func QuotaProviderOrdinal(p QuotaProvider) int {
	switch p.(type) {
	case QuotaProviderAnthropic:
		return 0
	case QuotaProviderOpenAI:
		return 1
	case QuotaProviderGoogle:
		return 2
	case QuotaProviderXAI:
		return 3
	case QuotaProviderMoonshot:
		return 4
	case QuotaProviderDeepSeek:
		return 5
	case QuotaProviderZai:
		return 6
	case QuotaProviderMeta:
		return 7
	case QuotaProviderOther:
		return 8
	}
	panic(fmt.Sprintf("unclassified quota provider %T", p))
}

func quotaProviderFromEndpoint(id string, endpoint *string) QuotaProvider {
	// The endpoint decides when there is one: an unrecognised host (a proxy,
	// OpenRouter, a local server) is its own provider, never the table id's
	// default vendor. Without an endpoint the provider id decides.
	if endpoint != nil {
		if host, ok := urlHost(*endpoint); ok {
			if provider, ok := quotaProviderRecognise(host); ok {
				return provider
			}
			return QuotaProviderOther{Value: host}
		}
	}
	if provider, ok := quotaProviderRecognise(id); ok {
		return provider
	}
	return QuotaProviderOther{Value: id}
}

// urlHost is the host of an absolute URL, as Rust's url crate writes it:
// lowercase, without a port.
func urlHost(text string) (string, bool) {
	parsed, err := url.Parse(text)
	if err != nil || parsed.Scheme == "" || parsed.Hostname() == "" {
		return "", false
	}
	return strings.ToLower(parsed.Hostname()), true
}

func quotaProviderRecognise(value string) (QuotaProvider, bool) {
	switch CodexProviderKindFromHost(value) {
	case CodexProviderKindZai:
		return QuotaProviderZai{}, true
	case CodexProviderKindDeepSeek:
		return QuotaProviderDeepSeek{}, true
	case CodexProviderKindOther:
	}
	value = strings.ToLower(value)
	domain := func(suffix string) bool { return value == suffix || strings.HasSuffix(value, "."+suffix) }
	switch {
	case value == "deepseek":
		return QuotaProviderDeepSeek{}, true
	case domain("anthropic.com") || value == "anthropic":
		return QuotaProviderAnthropic{}, true
	case domain("openai.com") || value == "openai":
		return QuotaProviderOpenAI{}, true
	case domain("googleapis.com") || value == "google" || value == "gemini" || value == "google-vertex":
		return QuotaProviderGoogle{}, true
	case domain("meta.ai") || domain("meta.com") || value == "meta":
		return QuotaProviderMeta{}, true
	case domain("x.ai") || value == "xai" || value == "grok":
		return QuotaProviderXAI{}, true
	case domain("moonshot.ai") || domain("moonshot.cn") || value == "moonshot" || value == "kimi" || value == "kimi-for-coding":
		return QuotaProviderMoonshot{}, true
	}
	return nil, false
}

// CodexQuotaSource is where a Codex profile's quota comes from, decided once
// from its provider configuration. Only Codex's own OpenAI login has ChatGPT
// rate-limit windows; every other provider must never be probed through that
// login, or it reports the ChatGPT account's quota as its own.
//
//sumtype:decl
type CodexQuotaSource interface {
	isCodexQuotaSource()
}

// CodexQuotaSourceChatGptLogin: no `model_provider`, or the built-in `openai`
// provider.
type CodexQuotaSourceChatGptLogin struct{}

// CodexQuotaSourceProvider is a custom provider whose API key and host
// Mjolnir can read; its quota comes from the provider's own endpoint when it
// publishes one.
type CodexQuotaSourceProvider struct{ Value ProviderCredential }

// CodexQuotaSourceUsagePriced is any other provider: a local or Bedrock
// built-in, or a custom provider whose key Mjolnir cannot read. It has no
// allowance to report.
type CodexQuotaSourceUsagePriced struct{ Provider string }

// CodexQuotaSourceUnreadable: the profile's Codex configuration could not be
// read.
type CodexQuotaSourceUnreadable struct{ Value string }

func (CodexQuotaSourceChatGptLogin) isCodexQuotaSource() {}
func (CodexQuotaSourceProvider) isCodexQuotaSource()     {}
func (CodexQuotaSourceUsagePriced) isCodexQuotaSource()  {}
func (CodexQuotaSourceUnreadable) isCodexQuotaSource()   {}

// CodexQuotaSourceOfProfile is the source for one configured profile.
// `mj doctor` reads the same answer to say where each profile's quota comes
// from.
func CodexQuotaSourceOfProfile(profile HarnessProfile) CodexQuotaSource {
	source, _ := codexQuotaSourceResolve(profile)
	return source
}

// codexQuotaSourceResolve decides collection and attribution together from
// the same configuration.
func codexQuotaSourceResolve(profile HarnessProfile) (CodexQuotaSource, QuotaProvider) {
	provider, err := profile.CodexProvider()
	if err != nil {
		slog.Warn("read quota provider", "home", profile.Home, "error", err.Error())
		return CodexQuotaSourceUnreadable{Value: err.Error()}, QuotaProviderOther{Value: "Codex", Placeholder: QuotaProviderUnavailable}
	}
	if provider == nil {
		return CodexQuotaSourceChatGptLogin{}, QuotaProviderOpenAI{}
	}
	if provider.UsesCodexLogin() {
		// The quota collector reads ChatGPT's allowance, even for an API-key
		// login whose launch environment redirects model requests elsewhere.
		return CodexQuotaSourceChatGptLogin{}, QuotaProviderOpenAI{}
	}
	var endpoint *string
	if custom := provider.Custom(); custom != nil {
		endpoint = &custom.BaseURL
	}
	attribution := quotaProviderFromEndpoint(provider.ID(), endpoint)
	if provider.Custom() != nil {
		apiKey, hasKey := profile.CodexProviderAPIKeyFrom(*provider, ProfileOnlySite(ThisMachineOS()))
		host, hasHost := provider.Host()
		if hasKey && hasHost {
			return CodexQuotaSourceProvider{Value: ProviderCredential{ID: provider.ID(), Host: host, APIKey: apiKey}}, attribution
		}
	}
	return CodexQuotaSourceUsagePriced{Provider: provider.ID()}, attribution
}

// ProviderCredential is where a profile's quota lives when the profile
// authenticates with an API key against a provider named in its harness
// configuration.
type ProviderCredential struct {
	// ID is the provider id from the harness configuration, for error
	// messages.
	ID string
	// Host is the host of the provider's base URL, for example `api.z.ai`.
	Host   string
	APIKey string
}

// MuseQuotaEndpoints is where Muse reads its allowance and refreshes its
// OAuth login.
type MuseQuotaEndpoints struct {
	Mint string
	Auth string
}

const (
	MuseMintBaseURLEnv = "TBH_MINT_BASE_URL"
	MuseAuthBaseURLEnv = "TBH_AUTH_BASE_URL"
)

// MuseQuotaEndpointsOf: Muse's own TBH overrides take the profile environment
// first, then the daemon environment, exactly as the quota adapter does.
func MuseQuotaEndpointsOf(environment map[string]string) MuseQuotaEndpoints {
	configured := func(name, fallback string) string {
		if value, ok := LookupEnvironment(environment, name); ok {
			return value
		}
		if value, ok := os.LookupEnv(name); ok {
			return value
		}
		return fallback
	}
	return MuseQuotaEndpoints{
		Mint: configured(MuseMintBaseURLEnv, "https://api.meta.ai"),
		Auth: configured(MuseAuthBaseURLEnv, "https://auth.meta.com"),
	}
}

type HarnessProfile struct {
	// Enabled is whether Mjolnir may select this profile for new work or
	// probe it.
	Enabled bool        `json:"enabled" toml:"enabled"`
	Kind    HarnessKind `json:"kind" toml:"kind"`
	// Home is the controller-side source home. A fresh copy is made for each
	// target.
	Home string `json:"home" toml:"home"`
	// Environment is passed to the harness and its bridge. An entry may name
	// a secret instead of holding it; see Environment.
	Environment Environment `json:"environment" toml:"environment"`
	// ContextWindowBytes is the conservative byte budget for cross-harness
	// transcript compaction. Bytes avoid pretending Hel has an accurate
	// tokenizer for every model.
	ContextWindowBytes *int `json:"context_window_bytes,omitempty" toml:"context_window_bytes,omitempty"`
	// GuardianReviewModel is which model reviews this profile's escalated
	// actions in Codex's Guardian mode: "newest-flash" (the default when
	// absent) picks the newest flash model the provider's catalog lists,
	// "session" leaves reviews to the session's own model, and any other
	// value names a catalog slug. Only meaningful for a Codex profile with a
	// custom model provider, because Mjolnir generates the catalog only for
	// those.
	GuardianReviewModel *string `json:"guardian_review_model,omitempty" toml:"guardian_review_model,omitempty"`
	// LoadBalancingMayConsumeCredits is whether load balancing may pick this
	// subscription profile once its quota for the requested model is gone
	// and only paid credits remain. Off by default: a profile out of
	// subscription quota is not offered until the quota resets.
	// Usage-priced profiles are unaffected.
	LoadBalancingMayConsumeCredits bool `json:"load_balancing_may_consume_credits,omitempty" toml:"load_balancing_may_consume_credits,omitempty"`
	// CodexProfile is a Codex profile overlay, `<home>/<name>.config.toml`,
	// layered over the home's `config.toml` as `codex --profile <name>`
	// would layer it. See CodexEffectiveConfig.
	CodexProfile *string `json:"codex_profile,omitempty" toml:"codex_profile,omitempty"`
	// LegacyMuseAutoReview is the legacy Muse review toggle. It is consumed
	// and ignored because Muse now follows its runtime's policy like every
	// harness. Never written.
	LegacyMuseAutoReview json.RawMessage `json:"muse_auto_review" toml:"muse_auto_review"`
	// ClaudePermissionMode is the Claude Code permission mode this Claude
	// profile's sessions run in where the target keeps configured approvals
	// (localhost, guardian SSH): "auto" (the default when absent) lets
	// Claude's classifier decide each action, "accept-edits" runs file edits
	// and asks for the rest, and "manual" asks for every action that needs
	// permission. Unconstrained targets always bypass permissions. Only valid
	// on a Claude profile.
	ClaudePermissionMode *ClaudePermissionMode `json:"claude_permission_mode,omitempty" toml:"claude_permission_mode,omitempty"`
	// MjolnirGuardian is whether the Mjolnir guardian answers this profile's
	// tool approvals where the target keeps configured approvals (localhost,
	// guardian SSH). On by default. Turn it off to send pending harness
	// approval requests directly to the person.
	MjolnirGuardian bool `json:"mjolnir_guardian" toml:"mjolnir_guardian"`
	// AllowInternalGuardian is whether Mjolnir's permission Guardian may use
	// this profile's account for its own Stage 2 reviews. Off by default.
	AllowInternalGuardian bool `json:"allow_internal_guardian,omitempty" toml:"allow_internal_guardian,omitempty"`
	// AllowInternalCompaction is whether Mjolnir's handoff and compaction
	// summaries may use this profile's account. Off by default.
	AllowInternalCompaction bool `json:"allow_internal_compaction,omitempty" toml:"allow_internal_compaction,omitempty"`
	// AllowInternalUtility is whether Mjolnir may use this profile's account
	// for other utility inference, such as project-memory merges. Off by
	// default.
	AllowInternalUtility bool `json:"allow_internal_utility,omitempty" toml:"allow_internal_utility,omitempty"`
	// UtilityModel names the exact model this profile offers to Mjolnir's
	// own inference. Nil chooses automatically: for Muse that is the newest
	// regular Ember model, never Spark or a Contributor model unless named
	// here.
	UtilityModel *string `json:"utility_model,omitempty" toml:"utility_model,omitempty"`
	// AWS is the IAM role Mjolnir assumes for each session of a profile that
	// authenticates with the AWS credential chain, so the session
	// gets short-lived credentials limited to that role instead of a copy of
	// the controller host's credentials. See AwsRoleConfig.
	AWS *AwsRoleConfig `json:"aws,omitempty" toml:"aws,omitempty"`
	// Models is the models Mjolnir offers from this profile, as exact values
	// from the profile's advertised catalogue
	// (`openrouter/deepseek/deepseek-v4.1-flash-1017`). Empty offers
	// everything the harness advertises. Some harnesses, such as OpenCode on
	// OpenRouter, advertise hundreds of models and ignore their own
	// allow-lists. The profile's current model is always offered.
	Models []string `json:"models,omitempty" toml:"models,omitempty"`
	// ThirdPartyModels is whether an Antigravity profile uses its third-party
	// quota pool (the `3p-` buckets in `agy /usage`), which serves Claude and
	// GPT models. False offers only Gemini models and hides that pool's
	// quota. Only valid on an Antigravity profile.
	ThirdPartyModels bool `json:"third_party_models" toml:"third_party_models"`
	// LegacySubagents consumes legacy per-profile choices without migrating
	// them to global settings. Never written.
	LegacySubagents json.RawMessage `json:"subagents" toml:"subagents"`
}

func (h HarnessProfile) MarshalJSON() ([]byte, error) {
	var object serdeObject
	object.fieldUnless(isTrue(h.Enabled), "enabled", h.Enabled)
	object.field("kind", h.Kind)
	object.field("home", h.Home)
	object.fieldUnless(h.Environment.IsEmpty(), "environment", h.Environment)
	object.fieldUnless(h.ContextWindowBytes == nil, "context_window_bytes", h.ContextWindowBytes)
	object.fieldUnless(h.GuardianReviewModel == nil, "guardian_review_model", h.GuardianReviewModel)
	object.fieldUnless(isFalse(h.AllowInternalGuardian), "allow_internal_guardian", h.AllowInternalGuardian)
	object.fieldUnless(isFalse(h.AllowInternalCompaction), "allow_internal_compaction", h.AllowInternalCompaction)
	object.fieldUnless(isFalse(h.AllowInternalUtility), "allow_internal_utility", h.AllowInternalUtility)
	object.fieldUnless(h.UtilityModel == nil, "utility_model", h.UtilityModel)
	object.fieldUnless(isFalse(h.LoadBalancingMayConsumeCredits), "load_balancing_may_consume_credits", h.LoadBalancingMayConsumeCredits)
	object.fieldUnless(h.CodexProfile == nil, "codex_profile", h.CodexProfile)
	object.fieldUnless(h.ClaudePermissionMode == nil, "claude_permission_mode", h.ClaudePermissionMode)
	object.fieldUnless(isTrue(h.MjolnirGuardian), "mjolnir_guardian", h.MjolnirGuardian)
	object.fieldUnless(h.AWS == nil, "aws", h.AWS)
	object.fieldUnless(len(h.Models) == 0, "models", h.Models)
	object.fieldUnless(isTrue(h.ThirdPartyModels), "third_party_models", h.ThirdPartyModels)
	return object.finish()
}

func (h *HarnessProfile) UnmarshalJSON(data []byte) error {
	if err := requireFields(data, "kind", "home"); err != nil {
		return err
	}
	type plain HarnessProfile
	value := plain{Enabled: true, ThirdPartyModels: true, MjolnirGuardian: true}
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	*h = HarnessProfile(value)
	return nil
}

// ProfileDiscoveryInputs is the inputs that change advertised models and
// efforts: saved profile configuration and the names of inherited provider
// keys the loading process resolves. Session defaults and UI preferences are
// deliberately absent. Use this projection in every cache.
//
// The managed harness pin is absent too, although an upgrade changes what a
// harness advertises: the daemon holds discovered capabilities only in
// memory, so its catalogue never outlives the binary whose pins probed it,
// and a dashboard of another build rebuilds these keys itself (#2087) and
// must still find the daemon's entries.
type ProfileDiscoveryInputs struct {
	Kind        HarnessKind                 `json:"kind"`
	Home        string                      `json:"home"`
	Environment map[string]EnvironmentValue `json:"environment"`
	// CodexProfile is the Codex profile overlay, which can change the
	// provider and model. Absent from the serialized inputs when unset, so
	// the cache keys of profiles without one are unchanged.
	CodexProfile *string `json:"codex_profile,omitempty"`
	// InheritedEnvironment is the provider keys the profile takes from the
	// environment Mjolnir runs in, by name: which ones are set decides which
	// providers' models OpenCode offers. Absent when there are none, so the
	// cache keys of other profiles are unchanged.
	InheritedEnvironment []string `json:"inherited_environment,omitempty"`
}

// CapabilitiesKey keys one configured profile's entry in every capability
// cache.
func (p ProfileDiscoveryInputs) CapabilitiesKey(id string, enabled bool) string {
	inputs, err := serdeJSON([]any{"profile-capabilities-v2", id, enabled, p})
	if err != nil {
		panic(fmt.Sprintf("profile capability inputs serialize: %v", err))
	}
	digest := sha256.Sum256(inputs)
	return LowerHex(digest[:])
}

// DefaultContextBytes is the transcript budget a profile without an explicit
// context_window_bytes runs under. It lives beside the setting so compaction
// and the settings screen read one number.
const DefaultContextBytes = 256 * 1024

// GuardianReviewNewestFlash is the guardian_review_model value that picks the
// newest flash model.
const GuardianReviewNewestFlash = "newest-flash"

// GuardianReviewSession is the guardian_review_model value that leaves
// reviews to the session model.
const GuardianReviewSession = "session"

// installationHome compares discovery identities without rewriting the
// user's configured path.
func installationHome(path string) string {
	expanded, err := ExpandLocal(path)
	if err != nil {
		expanded = path
	}
	if canonical, err := Canonicalize(expanded); err == nil {
		return canonical
	}
	// Homes that are not present yet still have a stable lexical identity.
	separator := string(filepath.Separator)
	rooted := filepath.IsAbs(expanded) || strings.HasPrefix(expanded, separator)
	volume := filepath.VolumeName(expanded)
	var components []string
	for _, component := range strings.FieldsFunc(expanded[len(volume):], func(r rune) bool {
		return r == '/' || os.IsPathSeparator(uint8(r)) && r < 0x80
	}) {
		switch component {
		case ".":
		case "..":
			if len(components) > 0 && components[len(components)-1] != ".." {
				components = components[:len(components)-1]
			} else if !rooted {
				components = append(components, component)
			}
		default:
			components = append(components, component)
		}
	}
	normalized := strings.Join(components, separator)
	if rooted {
		return volume + separator + normalized
	}
	return volume + normalized
}

// Equal is HarnessProfile's derived PartialEq: every field equal, the
// environment compared as Environment.Equal compares it.
func (h HarnessProfile) Equal(other HarnessProfile) bool {
	if !h.Environment.Equal(other.Environment) {
		return false
	}
	h.Environment, other.Environment = Environment{}, Environment{}
	return reflect.DeepEqual(h, other)
}

// quotaProviderFor selects fixed or profile-configured quota attribution.
// A nil profile identifies fixed-only lookup and avoids dynamic configuration reads.
func quotaProviderFor(kind HarnessKind, profile *HarnessProfile) (QuotaProvider, bool) {
	switch kind {
	// Claude's collector reads Anthropic's fixed OAuth usage endpoint,
	// regardless of the model-request base URL. Bedrock is usage priced and
	// has no subscription allowance to attribute elsewhere.
	case HarnessKindClaude:
		return QuotaProviderAnthropic{}, true
	case HarnessKindCodex:
		if profile == nil {
			return nil, false
		}
		_, provider := codexQuotaSourceResolve(*profile)
		return provider, true
	case HarnessKindAntigravity:
		return QuotaProviderGoogle{}, true
	case HarnessKindMcode:
		return QuotaProviderOther{Value: "MiniMax"}, true
	case HarnessKindRiver:
		return QuotaProviderOther{Value: "River Pilot"}, true
	case HarnessKindVibe:
		return QuotaProviderOther{Value: "Mistral"}, true
	case HarnessKindCopilot:
		return QuotaProviderOther{Value: "GitHub Copilot"}, true
	case HarnessKindGrok:
		return QuotaProviderXAI{}, true
	case HarnessKindKimi:
		return QuotaProviderMoonshot{}, true
	case HarnessKindDsh:
		return QuotaProviderDeepSeek{}, true
	case HarnessKindMuse, HarnessKindMuseNative:
		if profile == nil {
			return nil, false
		}
		endpoints := MuseQuotaEndpointsOf(profile.Environment.Resolved(ThisMachineOS()))
		return quotaProviderFromEndpoint("meta", &endpoints.Mint), true
	case HarnessKindOpenCode:
		if profile == nil {
			return nil, false
		}
		return profile.openCodeQuotaProvider(), true
	}
	return nil, false
}

// FixedHarnessQuotaProvider identifies harnesses with a fixed quota provider.
func FixedHarnessQuotaProvider(kind HarnessKind) (QuotaProvider, bool) {
	return quotaProviderFor(kind, nil)
}

// QuotaProvider reads the harness's own provider configuration. Call on a
// background goroutine, never from a UI event or render loop.
func (h HarnessProfile) QuotaProvider() QuotaProvider {
	if provider, found := quotaProviderFor(h.Kind, &h); found {
		return provider
	}
	panic(fmt.Sprintf("unknown harness kind %q", string(h.Kind)))
}

// openCodeQuotaProvider is QuotaProvider for OpenCode, which names its
// provider in its own configuration.
func (h HarnessProfile) openCodeQuotaProvider() QuotaProvider {
	configuration := map[string]any{}
	unavailable := func(err error) QuotaProvider {
		slog.Warn("read quota provider", "home", h.Home, "error", err.Error())
		return QuotaProviderOther{Value: "OpenCode", Placeholder: QuotaProviderUnavailable}
	}
	for _, name := range []string{"opencode.json", "opencode.jsonc"} {
		path := filepath.Join(h.Home, name)
		text, err := os.ReadFile(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return unavailable(fmt.Errorf("read %s: %w", path, err))
		}
		value, ok := opencodeConfiguration(string(text))
		if !ok {
			return unavailable(fmt.Errorf("parse OpenCode configuration %s", path))
		}
		object, ok := value.(map[string]any)
		if !ok {
			return unavailable(fmt.Errorf("OpenCode configuration %s is not an object", path))
		}
		for key, member := range object {
			configuration[key] = member
		}
	}
	model, _ := configuration["model"].(string)
	id, _, found := strings.Cut(model, "/")
	if !found {
		return QuotaProviderOther{Value: "OpenCode"}
	}
	var endpoint *string
	if providers, ok := configuration["provider"].(map[string]any); ok {
		if provider, ok := providers[id].(map[string]any); ok {
			if options, ok := provider["options"].(map[string]any); ok {
				if baseURL, ok := options["baseURL"].(string); ok {
					endpoint = &baseURL
				}
			}
		}
	}
	return quotaProviderFromEndpoint(id, endpoint)
}

// NewHarnessProfile creates an enabled profile with all optional settings
// unset.
func NewHarnessProfile(kind HarnessKind, home string) HarnessProfile {
	return HarnessProfile{Enabled: true, ThirdPartyModels: true, MjolnirGuardian: true, Kind: kind, Home: home}
}

// WithLocalHome resolves the controller-side home for local I/O. Keep
// the configured spelling for storage and capability cache identities.
func (h HarnessProfile) WithLocalHome() (*HarnessProfile, error) {
	home, err := ExpandLocal(h.Home)
	if err != nil {
		return nil, err
	}
	h.Home = home
	return &h, nil
}

func (h HarnessProfile) DiscoveryInputs() ProfileDiscoveryInputs {
	environment := make(map[string]EnvironmentValue, len(h.Environment.Sources()))
	for key, value := range h.Environment.Sources() {
		environment[key] = value
	}
	var inherited []string
	for name := range h.Environment.InheritedNames() {
		inherited = append(inherited, name)
	}
	return ProfileDiscoveryInputs{
		Kind:                 h.Kind,
		Home:                 h.Home,
		Environment:          environment,
		CodexProfile:         cloneStringPointer(h.CodexProfile),
		InheritedEnvironment: inherited,
	}
}

// CapabilitiesKey is the stable identity of configured capabilities,
// independent of defaults, refreshed credentials and files the harness writes
// inside its home.
func (h HarnessProfile) CapabilitiesKey(id string) string {
	return h.DiscoveryInputs().CapabilitiesKey(id, h.Enabled)
}

// SameInstallation: discovery identifies an installation independently of
// user settings. Each Codex profile overlay in a home is an installation of
// its own.
func (h HarnessProfile) SameInstallation(other HarnessProfile) bool {
	return h.Kind == other.Kind && installationHome(h.Home) == installationHome(other.Home) &&
		equalStringPointers(h.CodexProfile, other.CodexProfile)
}

func equalStringPointers(a, b *string) bool {
	return a == nil && b == nil || a != nil && b != nil && *a == *b
}

func (h HarnessProfile) HomeEnv() string { return h.Kind.HomeEnv() }

func (h HarnessProfile) ExecutionEnforcement(policy ExecutionPolicy) (ExecutionEnforcement, bool) {
	return h.Kind.ResolveExecutionEnforcement(policy, h.ApprovalChoices())
}

// ApprovalChoices is this profile's choices about how its harness realizes a
// policy.
func (h HarnessProfile) ApprovalChoices() ApprovalChoices {
	mode := ClaudePermissionModeAuto
	if h.ClaudePermissionMode != nil {
		mode = *h.ClaudePermissionMode
	}
	return ApprovalChoices{ClaudePermissionMode: mode, MjolnirGuardian: h.MjolnirGuardian}
}

// ConfigureExecutionEnvironment applies the launch environment for policy.
// The controller writes this into new launch configs, and the worker repeats
// it so persisted configs from older releases acquire the same enforcement
// after an upgrade.
func (h HarnessProfile) ConfigureExecutionEnvironment(policy ExecutionPolicy, environment map[string]string) error {
	target := SshHostOsPosix
	if runtime.GOOS == "windows" {
		target = SshHostOsWindows
	}
	return h.ConfigureExecutionEnvironmentForTarget(policy, environment, target)
}

func (h HarnessProfile) ConfigureExecutionEnvironmentForTarget(policy ExecutionPolicy, environment map[string]string, target SshHostOs) error {
	enforcement, ok := h.ExecutionEnforcement(policy)
	if !ok {
		return nil
	}
	applyExecutionEnforcementEnvironment(enforcement, environment, target)
	return nil
}

// CodexProvider is the provider named in this profile's Codex configuration,
// if any. Always nil for another harness, or when Codex uses its default.
func (h HarnessProfile) CodexProvider() (*CodexProvider, error) {
	return h.CodexProviderWithResolver(nil)
}

func (h HarnessProfile) CodexProviderWithResolver(resolver *CodexProviderResolver) (*CodexProvider, error) {
	if h.Kind != HarnessKindCodex {
		return nil, nil
	}
	return resolver.Resolve(h.Home, h.CodexProfile)
}

// ModelService is the service this profile's harness sends model requests
// to.
func (h HarnessProfile) ModelService() (ModelService, error) {
	if service, ok := ModelServiceOfHarness(h.Kind); ok {
		return service, nil
	}
	provider, err := h.CodexProvider()
	if err != nil {
		return nil, err
	}
	if provider == nil {
		return ModelServiceCodexBuiltIn{Value: BuiltInCodexProviderOpenAi}, nil
	}
	switch definition := provider.Definition.(type) {
	case CodexProviderDefinitionBuiltIn:
		return ModelServiceCodexBuiltIn{Value: definition.Provider}, nil
	case CodexProviderDefinitionCustom:
		return ModelServiceCodexCustom{Value: normalizedBaseURL(definition.Provider.BaseURL)}, nil
	}
	panic("codex provider without a definition")
}

// CodexConfig is the Codex configuration this profile runs with, as staged
// into every session home. Nil for another harness, or when there is none.
func (h HarnessProfile) CodexConfig() (*string, error) {
	if h.Kind != HarnessKindCodex {
		return nil, nil
	}
	return EffectiveConfig(h.Home, h.CodexProfile)
}

// DescribeCodexConfig is how this profile's Codex configuration is named in
// messages.
func (h HarnessProfile) DescribeCodexConfig() string {
	return DescribeConfig(h.Home, h.CodexProfile)
}

// DescribeCodexConfigName is DescribeCodexConfig without the home, for words a
// client reads.
func (h HarnessProfile) DescribeCodexConfigName() string {
	return DescribeConfigName(h.CodexProfile)
}

// AuthScheme is how this profile proves it may talk to its service.
//
// ApiKey means the key is supplied through the named environment variable
// from the environment a launch gives the harness (HarnessProfile.EnvironmentAt;
// this method asks about the profile alone), so there is no interactive login and
// no credential file to sync or expire. AWS providers use the AWS credential
// chain, and Claude on Vertex AI or Foundry uses that provider's own
// credentials; local built-in providers need no login. InlineApiKey is a custom
// provider that writes its key into its own `config.toml`; that file is
// copied into the staged home, so the profile is just as set up as an
// `env_key` one and needs no interactive login.
func (h HarnessProfile) AuthScheme() AuthScheme { return h.AuthSchemeWithResolver(nil) }

func (h HarnessProfile) AuthSchemeWithResolver(resolver *CodexProviderResolver) AuthScheme {
	return h.AuthSchemeAt(resolver, ProfileOnlySite(ThisMachineOS()))
}

// AuthSchemeAt is AuthScheme for a harness that runs at site.
func (h HarnessProfile) AuthSchemeAt(resolver *CodexProviderResolver, site LaunchSite) AuthScheme {
	if h.Kind == HarnessKindRiver {
		return AuthSchemeDaemon{}
	}
	if h.Kind.KeepsLoginsInDatabase() {
		return AuthSchemeNativeLoginStore{}
	}
	if envKey, ok := h.harnessKey(site); ok {
		return AuthSchemeApiKey{EnvKey: envKey}
	}
	if h.Kind == HarnessKindClaude {
		return claudeLaunchAuth(h.EnvironmentAt(site), site.OS)
	}
	provider, err := h.CodexProviderWithResolver(resolver)
	// An unreadable or malformed home is reported where it is read
	// (EnsureReadyAt, staging, doctor), not silently here.
	if err != nil || provider == nil {
		return AuthSchemeNativeLogin{}
	}
	switch {
	case provider.UsesAWSCredentials():
		return BedrockAWS()
	case provider.NeedsNoAuthentication():
		return AuthSchemeNoAuthentication{}
	}
	custom := provider.Custom()
	if custom == nil {
		// The built-in OpenAI provider uses Codex's own login.
		return AuthSchemeNativeLogin{}
	}
	// A custom provider names its key either in an environment variable
	// (`env_key`) or inline in its own `config.toml`
	// (`experimental_bearer_token`); either way there is no interactive login
	// and no credential file to sync or expire.
	switch key := custom.Key().(type) {
	case CodexProviderKeyEnvKey:
		return AuthSchemeApiKey{EnvKey: string(key)}
	case CodexProviderKeyInline:
		return AuthSchemeInlineApiKey{}
	}
	return AuthSchemeNativeLogin{}
}

func claudeLaunchAuth(environment map[string]string, targetOS SshHostOs) AuthScheme {
	if auth, ok := ClaudeEnvironmentAuthFromForTarget(environment, targetOS); ok {
		switch auth.Kind {
		case ClaudeEnvironmentAuthAWS:
			return auth.AWS
		case ClaudeEnvironmentAuthExternalProvider:
			return AuthSchemeCloudProvider{Provider: auth.Provider}
		case ClaudeEnvironmentAuthToken:
			// A token stands in for the login (accounts.ClaudeTokenSupplied).
		}
	}
	return AuthSchemeNativeLogin{}
}

// ClaudeLaunchSkipsLogin uses the final launch environment, including the
// profile's overrides of any target provider switches.
func ClaudeLaunchSkipsLogin(environment map[string]string, targetOS SshHostOs) bool {
	return !claudeLaunchAuth(environment, targetOS).SyncsLogin()
}

// harnessKey is the harness-defined variable used at this site. An explicit
// entry selects an optional token even if it failed to resolve. Readiness
// then reports that failure instead of falling back to the stored login.
func (h HarnessProfile) harnessKey(site LaunchSite) (string, bool) {
	if key, ok := h.Kind.APIKeyVariable(); ok {
		return key, true
	}
	envKey, ok := h.Kind.OptionalTokenVariable()
	if !ok {
		return "", false
	}
	if _, _, named := LookupEnvironmentKeyForTarget(h.Environment.Sources(), envKey, site.OS); !named && !h.SuppliesAPIKey(envKey, site) {
		return "", false
	}
	return envKey, true
}

// CodexProviderAPIKey is the API key this Codex profile's custom provider
// authenticates with at site, from the environment variable it names
// (`env_key`) or the token it writes into its own `config.toml`
// (`experimental_bearer_token`).
//
// False when the profile is not a Codex custom-provider profile, or when it
// names an `env_key` whose variable has no value or is one the worker
// withholds from the harness at site (HarnessWithholds). EnsureReadyAt reports
// either before anything stages the profile.
func (h HarnessProfile) CodexProviderAPIKey(site LaunchSite) (string, bool) {
	provider, err := h.CodexProvider()
	if err != nil || provider == nil {
		return "", false
	}
	return h.CodexProviderAPIKeyFrom(*provider, site)
}

// CodexProviderAPIKeyFrom binds the key to the same provider snapshot as the URL.
func (h HarnessProfile) CodexProviderAPIKeyFrom(provider CodexProvider, site LaunchSite) (string, bool) {
	custom := provider.Custom()
	if custom == nil {
		return "", false
	}
	switch key := custom.Key().(type) {
	case CodexProviderKeyEnvKey:
		return h.valueAt(string(key), site)
	case CodexProviderKeyInline:
		return string(key), true
	}
	return "", false
}

// AuthenticationMarker is the file inside this profile's home that proves it
// is authenticated. An API-key profile is proven by its Codex `config.toml`,
// whether the key lives in the profile environment or inline in that file. A
// login kept in the harness's database (AuthSchemeNativeLoginStore) has no
// such file in the profile home; this names where a staged home carries it.
func (h HarnessProfile) AuthenticationMarker() string { return h.AuthenticationMarkerWithResolver(nil) }

func (h HarnessProfile) AuthenticationMarkerWithResolver(resolver *CodexProviderResolver) string {
	return h.AuthenticationMarkerAt(resolver, ProfileOnlySite(ThisMachineOS()))
}

// AuthenticationMarkerAt is AuthenticationMarker for a harness that runs at
// site.
func (h HarnessProfile) AuthenticationMarkerAt(resolver *CodexProviderResolver, site LaunchSite) string {
	scheme := h.AuthSchemeAt(resolver, site)
	switch scheme.(type) {
	case AuthSchemeApiKey:
		// A harness that reads its key from its environment keeps no file
		// that proves it; its kind's marker names where one would be. The
		// same holds for a token supplied in place of the harness's login.
		if _, ok := h.Kind.APIKeyVariable(); ok {
			return HarnessAuthenticationMarker(h.Kind, h.Home)
		}
		if _, ok := h.Kind.OptionalTokenVariable(); ok {
			return HarnessAuthenticationMarker(h.Kind, h.Home)
		}
		return filepath.Join(h.Home, "config.toml")
	case AuthSchemeInlineApiKey, AuthSchemeAws, AuthSchemeNoAuthentication:
		return filepath.Join(h.Home, "config.toml")
	case AuthSchemeDaemon, AuthSchemeNativeLogin, AuthSchemeNativeLoginStore, AuthSchemeCloudProvider:
		// No file proves a cloud provider's credentials; this names where
		// the harness's own login would be.
		return HarnessAuthenticationMarker(h.Kind, h.Home)
	}
	panic(fmt.Sprintf("unclassified auth scheme %T", scheme))
}

// CredentialFreshness: see CredentialFreshness. An API key does not expire or
// refresh, so it orders no copies.
func (h HarnessProfile) CredentialFreshness(bytes []byte) (int64, bool) {
	if _, ok := h.AuthScheme().(AuthSchemeNativeLogin); !ok {
		return 0, false
	}
	return CredentialFreshness(h.Kind, bytes)
}

// CredentialExpiry: see CredentialExpiry. An API key has no expiry.
func (h HarnessProfile) CredentialExpiry(bytes []byte) (int64, bool) {
	if _, ok := h.AuthScheme().(AuthSchemeNativeLogin); !ok {
		return 0, false
	}
	return CredentialExpiry(h.Kind, bytes)
}

func (h HarnessProfile) validate(id string) error {
	if err := ValidateID("profile", id); err != nil {
		return err
	}
	if h.Kind.NestedHome() {
		leaf := h.Kind.ProductLeaf()
		name := h.Kind.DisplayName()
		if part, _ := pathFileName(h.Home); part != leaf {
			return l10n.NewError("%s profile %s home must end in /%s (its XDG configuration directory)", name, debugString(id), leaf)
		}
		// The exact name, as for the variables below: the profile may launch on
		// any host, and every launch replaces the spellings its host reads.
		if _, ok := h.Environment.Get("XDG_DATA_HOME", SshHostOsPosix); ok {
			return l10n.NewError("%s profile %s must not override its managed XDG_DATA_HOME", name, debugString(id))
		}
	}
	if h.Home == "" {
		return l10n.NewError("profile %s has an empty home path", debugString(id))
	}
	// The entries as written, so one whose reference did not resolve is
	// checked too.
	environment := h.Environment.Sources()
	for key := range environment {
		if strings.TrimSpace(key) == "" || strings.Contains(key, "=") {
			return l10n.NewError("profile %s contains an invalid environment variable name", debugString(id))
		}
	}
	if _, ok := environment[h.Kind.HomeEnv()]; ok {
		return l10n.NewError("profile %s must use `home`, not override %s in `environment`", debugString(id), h.Kind.HomeEnv())
	}
	for _, owned := range h.Kind.LaunchOwnedEnvironment() {
		if _, ok := environment[owned.Name]; ok {
			return l10n.NewError("profile %s must not set %s in `environment`; %s", debugString(id), owned.Name, l10n.Msg(owned.Instead))
		}
	}
	if h.ContextWindowBytes != nil && *h.ContextWindowBytes < 32*1024 {
		return l10n.NewError("profile %s: `context_window_bytes` must be at least 32768", debugString(id))
	}
	if name := h.CodexProfile; name != nil {
		if h.Kind != HarnessKindCodex {
			return l10n.NewError("profile %s: `codex_profile` applies only to a Codex profile", debugString(id))
		}
		if !IsOverlayName(*name) {
			return l10n.NewError("profile %s: `codex_profile` %s must be a plain name of ASCII letters, digits, '-' or '_', naming <home>/<name>%s",
				debugString(id), debugString(*name), OverlaySuffix)
		}
	}
	if reviewer := h.GuardianReviewModel; reviewer != nil {
		if strings.TrimSpace(*reviewer) == "" {
			return l10n.NewError("profile %s: `guardian_review_model` must be %s, %s, or a model slug from the provider's catalog",
				debugString(id), debugString(GuardianReviewNewestFlash), debugString(GuardianReviewSession))
		}
		// Whether a Codex profile names a custom provider is up to its home,
		// which EnsureReadyAt reads; another harness never does.
		if h.Kind != HarnessKindCodex {
			return l10n.NewError("profile %s: `guardian_review_model` applies only to a Codex profile whose config.toml names a custom model provider, because Mjolnir generates the model catalog only for those", debugString(id))
		}
	}
	if h.AllowInternalGuardian && !h.Kind.SupportsInternalUse(InternalUseGuardian) {
		return l10n.NewError("profile %s: `allow_internal_guardian` is not supported for a %s profile", debugString(id), h.Kind.ID())
	}
	if h.AllowInternalCompaction && !h.Kind.SupportsInternalUse(InternalUseCompaction) {
		return l10n.NewError("profile %s: `allow_internal_compaction` is not supported for a %s profile", debugString(id), h.Kind.ID())
	}
	if h.AllowInternalUtility && !h.Kind.SupportsInternalUse(InternalUseUtility) {
		return l10n.NewError("profile %s: `allow_internal_utility` is not supported for a %s profile", debugString(id), h.Kind.ID())
	}
	if h.UtilityModel != nil {
		if strings.TrimSpace(*h.UtilityModel) == "" {
			return l10n.NewError("profile %s: `utility_model` must be a model name or left unset", debugString(id))
		}
		if !h.Kind.SupportsUtilityModel() {
			return l10n.NewError("profile %s: `utility_model` applies only to a profile that can serve Mjolnir's own inference", debugString(id))
		}
	}
	if h.ClaudePermissionMode != nil && h.Kind != HarnessKindClaude {
		return l10n.NewError("profile %s: `claude_permission_mode` applies only to a Claude profile", debugString(id))
	}
	if !h.ThirdPartyModels && h.Kind != HarnessKindAntigravity {
		return l10n.NewError("profile %s: `third_party_models` applies only to an Antigravity profile", debugString(id))
	}
	if h.AWS != nil {
		if err := h.AWS.Validate(id); err != nil {
			return err
		}
	}
	return nil
}

// AntigravityPools is the Antigravity quota pools this profile uses; empty
// for other harnesses.
func (h HarnessProfile) AntigravityPools() []AntigravityQuotaPool {
	if h.Kind != HarnessKindAntigravity {
		return nil
	}
	pools := []AntigravityQuotaPool{}
	for _, pool := range AntigravityQuotaPoolAll {
		if h.ThirdPartyModels || pool != AntigravityQuotaPoolClaude {
			pools = append(pools, pool)
		}
	}
	return pools
}

// ModelOffer is the single interpretation of `models` and
// `third_party_models` that catalogues, pickers and model refusals share.
func (h HarnessProfile) ModelOffer() ModelOffer {
	offer := ModelOffer{Models: append([]string(nil), h.Models...)}
	if h.Kind == HarnessKindAntigravity && !h.ThirdPartyModels {
		offer.ExcludedScopes = []string{AntigravityQuotaPoolClaude.ModelScope()}
	}
	return offer
}

// InheritProviderKey supplies the provider keys this profile's harness reads
// from its environment from the environment Mjolnir runs in, as the
// standalone harness reads them from its own, unless `environment` sets
// them. Workers start harnesses with a cleared environment, so without this
// an exported key never reaches the harness. Done once as the configuration
// is read, exactly when `{ from_env = ... }` entries resolve.
//
// For Codex that is the variable its custom provider names (`env_key`), and
// for a harness without a login its own key variable
// (HarnessKind.APIKeyVariable); EnsureReadyAt reports either when neither
// supplies it. For OpenCode it is every provider key variable OpenCode reads
// and every variable its configuration substitutes as `{env:NAME}`.
func (h *HarnessProfile) InheritProviderKey() {
	// A projection reads no files, and a malformed home is reported by
	// EnsureReadyAt.
	if !resolvesValues() {
		return
	}
	if h.Kind == HarnessKindDsh {
		h.resolveDshKey()
		return
	}
	if envKey, ok := h.Kind.APIKeyVariable(); ok {
		if h.Kind == HarnessKindVibe {
			h.resolveVibeKey(envKey)
			return
		}
		h.Environment.inherit(envKey)
		return
	}
	if envKey, ok := h.Kind.OptionalTokenVariable(); ok {
		h.Environment.inherit(envKey)
		return
	}
	if h.Kind == HarnessKindOpenCode {
		environment := openCodeEnvironmentRead(h.Home)
		names := make(map[string]struct{}, len(environment.keys)+len(environment.references))
		for name := range environment.keys {
			names[name] = struct{}{}
		}
		for name := range environment.references {
			names[name] = struct{}{}
		}
		for _, name := range sortedKeys(names) {
			h.Environment.inherit(name)
		}
		return
	}
	if provider, err := h.CodexProvider(); err == nil && provider != nil {
		if custom := provider.Custom(); custom != nil && custom.EnvKey != nil {
			h.Environment.inherit(*custom.EnvKey)
		}
	}
}

// resolveDshKey decides the key a DSH profile authenticates with, first
// found wins: the key saved in DSH itself (its home's `.credentials.yaml`),
// the one in the environment Mjolnir started with, the one in the DSH home's
// `.env`, and last the profile's own `environment` entry, such as a secret
// from `secrets.toml`. The first three are DSH's own order, so a session uses
// the key the person's `dsh` uses.
func (h *HarnessProfile) resolveDshKey() {
	envKey, ok := h.Kind.APIKeyVariable()
	if !ok {
		return
	}
	home := h.Home
	if expanded, err := ExpandLocal(h.Home); err == nil {
		home = expanded
	}
	// A DSH file Mjolnir cannot use keeps a lower source usable: the session
	// sends only the key, so DSH's own refusal of the file does not stop it.
	// It is the reason when no source has a key.
	var problems []unsuppliedReason
	usable := func(key *string, problem *unsuppliedReason) *string {
		if problem != nil {
			problems = append(problems, *problem)
			return nil
		}
		if key == nil || strings.TrimSpace(*key) == "" {
			return nil
		}
		return key
	}
	stored, storedProblem := dshStored(home, envKey)
	accountSignedIn := storedProblem == nil && stored.AccountSignedIn
	key, origin := usable(stored.APIKey, storedProblem), ValueOriginDshStore
	if key == nil {
		if value, found := environmentFromProcess(envKey); found {
			key, origin = usable(&value, nil), ValueOriginProcess
		}
	}
	if key == nil {
		key, origin = usable(dshDotenv(home, envKey)), ValueOriginDshDotenv
	}
	if len(problems) > 0 {
		slog.Warn("DSH credentials have problems", "problems", unsuppliedCause(problems), "home", home)
	}
	if key != nil {
		h.Environment.supply(envKey, *key, origin)
		return
	}
	// Whether the profile's own entry is a key depends on the session's host.
	if accountSignedIn {
		problems = append(problems, unsuppliedReason{unsuppliedDshSignedInWithoutKey, l10n.NewError(
			"DSH in %s is signed in to a DeepSeek account but holds no API key; dsh-acp authenticates only with an API key, so save one in DSH's Models settings, or export %s and run `%s`",
			home, envKey, MjCommand("daemon restart"))})
	}
	if len(problems) > 0 {
		h.Environment.explainUnsupplied(envKey, problems)
	}
}

// OpencodeEnvironmentLogins is the provider keys this OpenCode profile's
// environment supplies at site, by variable name. OpenCode signs in
// to a provider with any of them without a stored login, and prefers a stored
// login when it has both. Empty for another harness.
func (h HarnessProfile) OpencodeEnvironmentLogins(site LaunchSite) []string {
	logins, _ := h.OpencodeEnvironmentInputs(site, "")
	return logins
}

// OpencodeEnvironmentInputs reads provider keys and substitutions from
// the same home files and optional inline configuration.
func (h HarnessProfile) OpencodeEnvironmentInputs(site LaunchSite, inline string) (logins, references []string) {
	logins = []string{}
	if h.Kind != HarnessKindOpenCode {
		return logins, nil
	}
	inputs := openCodeEnvironmentRead(h.Home)
	if inline != "" {
		inputs.addConfiguration(inline)
	}
	// OpenCode tests each variable for truth, so an empty one is unset.
	for _, name := range sortedKeys(inputs.keys) {
		if value, ok := h.valueAt(name, site); ok && value != "" {
			logins = append(logins, name)
		}
	}
	return logins, sortedKeys(inputs.references)
}

// SuppliesAPIKey reports whether a harness at site gets a value for the API
// key variable envKey: from this profile's environment or the site's own,
// the profile's winning. A blank value is no key.
func (h HarnessProfile) SuppliesAPIKey(envKey string, site LaunchSite) bool {
	value, ok := h.valueAt(envKey, site)
	return ok && strings.TrimSpace(value) != ""
}

// EnsureReadyAt reports whether this profile's configuration is ready at
// site: every environment reference resolved, the harness home's own
// configuration readable, the credential that configuration names supplied,
// and the home's instruction file one the harness can receive.
//
// These depend on files and variables outside Mjolnir's config.toml, so they
// are not part of Config.Validate: a profile that fails here is unusable,
// while the configuration, the daemon and every other profile keep working.
// It does not ask whether the profile is signed in, so Setup can save a
// profile, and `mj doctor` and availability can judge it, before its login
// exists. A launch asks RefusalAt, which also asks for the login.
//
// The failure is a precondition refusal: the person fixes it, so it travels
// to the client as the reason rather than as an internal error.
func (h HarnessProfile) EnsureReadyAt(id string, site LaunchSite) error {
	if reason, refused := h.ready(id, site); refused {
		return ProfileRefusal(id, reason)
	}
	return nil
}

// Keep formats from notices that recorded file names, parser errors or
// environment keys so each reader can still translate them.
var (
	_ = l10n.Msg("read DSH profile patch %s: %s; fix the file's permissions or contents", "", "")
	_ = l10n.Msg("read %s: %s", "", "")
	_ = l10n.Msg("DSH profile patch %s is not valid YAML at line %d, column %d: %s; fix the profile configuration", "", 0, 0, "")
	_ = l10n.Msg("%[1]s uses %[2]s as the model provider's key, but this session withholds GitHub credentials, so Mjolnir does not give %[2]s to its harness. Set `env_key` in %[1]s to another name and supply the provider's own key under that name in [profiles.%[3]s.environment]", "", "", "")
	_ = l10n.Msg("%[1]s uses %[2]s as the model provider's key, but Mjolnir never gives %[2]s to a harness because it holds GitHub credentials. Set `env_key` in %[1]s to another name and supply the provider's own key under that name in [profiles.%[3]s.environment]", "", "", "")
	_ = l10n.Msg("In [profiles.%[1]s.environment], rename %[2]s to %[3]s so the harness can read it", "", "", "")
)

func (h HarnessProfile) ready(id string, site LaunchSite) (Refusal, bool) {
	if h.Kind == HarnessKindRiver {
		if site.TargetID != "" {
			if err := h.CheckRiverPlacement(site.TargetID, site.RiverContainerSite); err != nil {
				return RefusalPreconditionf("River Pilot profile %s: %s", id, err), true
			}
		}
		if err := h.ValidateRiverProfile(); err != nil {
			return RefusalPreconditionf("River Pilot profile %s: %s", id, err), true
		}
	}
	if missing := h.Environment.missingValues(site.OS, h.EnvironmentAt(site)); len(missing) > 0 {
		return missingValuesRefusal(missing), true
	}
	provider, err := h.CodexProvider()
	if err != nil {
		// A syntax error quotes the line it stopped at, which can hold a key.
		// The error can be a missing or unreadable file or a setting Codex
		// cannot use; `mj doctor` prints which.
		return RefusalPreconditionf("Codex configuration in %s cannot be used; run `%s` to see what to change", h.DescribeCodexConfigName(), MjCommand("doctor")).withCause(err), true
	}
	if envKey, ok := h.harnessKey(site); ok && !h.SuppliesAPIKey(envKey, site) {
		if refusal, refused := h.keyCapitalizationRefusal(id, site, envKey, envKey); refused {
			return refusal, true
		}
		if h.Kind == HarnessKindVibe {
			return RefusalPreconditionf("Vibe needs %[1]s. Run `%[3]s` to sign in to Mistral, or supply the key under [profiles.%[2]s.environment]", envKey, id, MjCommand("login --profile "+id)), true
		}
		if h.Kind == HarnessKindDsh {
			credentials, dotenv := filepath.Join(h.Home, dshCredentialsFile), filepath.Join(h.Home, dshDotenvFile)
			return RefusalPreconditionf(
				"DSH authenticates with %[1]s, which is found neither in DSH's own credentials (%[2]s), the environment Mjolnir started with, %[3]s, nor under [profiles.%[4]s.environment]; save a key in DSH, export %[1]s and run `%[5]s`, or put it in secrets.toml and add `%[1]s = { from_secret = \"%[1]s\" }` under [profiles.%[4]s.environment]",
				envKey, dshCredentialsFile, dshDotenvFile, id, MjCommand("daemon restart")).
				withCause(fmt.Errorf("no %s in DSH's credentials %s, or in %s", envKey, credentials, dotenv)), true
		}
		return RefusalPreconditionf(
			"%[1]s authenticates with %[2]s, which is set neither in the environment Mjolnir started with nor under [profiles.%[3]s.environment]; export %[2]s and run `%[4]s`, or put it in secrets.toml and add `%[2]s = { from_secret = \"%[2]s\" }` under [profiles.%[3]s.environment]",
			h.Kind.DisplayName(), envKey, id, MjCommand("daemon restart")), true
	}
	var custom *CustomCodexProvider
	if provider != nil {
		custom = provider.Custom()
	}
	if custom != nil && custom.EnvKey != nil {
		if refusal, refused := h.providerKeyRefusal(id, *custom.EnvKey, site); refused {
			return refusal, true
		}
	}
	if h.GuardianReviewModel != nil && custom == nil {
		return RefusalPreconditionf(
			"`guardian_review_model` applies only to a Codex profile whose %s names a custom model provider, because Mjolnir generates the model catalog only for those",
			h.DescribeCodexConfigName()).
			withCause(fmt.Errorf("%s names no custom model provider", h.DescribeCodexConfig())), true
	}
	if refusal, refused := h.ensureInstructionsDeliverable(nil); refused {
		return refusal, true
	}
	return h.ensureDshProfilePatchValid()
}

// A Codex env_key can itself be a credential pasted into the wrong field.
// Identify it by the config field and keep its spelling in the cause.
func (h HarnessProfile) providerKeyRefusal(id, key string, site LaunchSite) (Refusal, bool) {
	config := h.DescribeCodexConfigName()
	if HarnessWithholds(key, site) {
		if !withholdsAmong(HarnessWithheldGithubEnvironment[:], key, site.OS) {
			return RefusalPreconditionf("The provider's `env_key` in %[1]s names a GitHub token, but this session withholds GitHub credentials. Choose another variable name in %[1]s and supply the provider's own key under that name in [profiles.%[2]s.environment]", config, id).
				withCause(fmt.Errorf("%s names a custom model provider whose key %s the worker removes from a session that withholds GitHub credentials", h.DescribeCodexConfig(), key)), true
		}
		return RefusalPreconditionf("The provider's `env_key` in %[1]s names a GitHub token that Mjolnir never gives to a harness. Choose another variable name in %[1]s and supply the provider's own key under that name in [profiles.%[2]s.environment]", config, id).
			withCause(fmt.Errorf("%s names a custom model provider whose key %s the worker removes from every harness", h.DescribeCodexConfig(), key)), true
	}
	if h.SuppliesAPIKey(key, site) {
		return Refusal{}, false
	}
	label := l10n.Msg("the variable named by `env_key` in %s", config)
	if refusal, refused := h.keyCapitalizationRefusal(id, site, key, label); refused {
		return refusal, true
	}
	return RefusalPreconditionf("The variable named by `env_key` in %[1]s has no value. Export it and run `%[3]s`, or supply it under [profiles.%[2]s.environment] using `from_secret` and secrets.toml", config, id, MjCommand("daemon restart")).
		withCause(fmt.Errorf("%s names a custom model provider whose key %s has no value", h.DescribeCodexConfig(), key)), true
}

func (h HarnessProfile) keyCapitalizationRefusal(id string, site LaunchSite, key string, label any) (Refusal, bool) {
	var found string
	if !site.OS.IsWindows() {
		for name, value := range h.Environment.Resolved(site.OS) {
			if name != key && strings.EqualFold(name, key) && strings.TrimSpace(value) != "" {
				found = max(found, name)
			}
		}
	}
	if found == "" {
		return Refusal{}, false
	}
	return RefusalPreconditionf("In [profiles.%[1]s.environment], match the capitalization of %[2]s so the harness can read it", id, label).
		withCause(fmt.Errorf("rename %s to %s", found, key)), true
}

// ensureDshProfilePatchValid: dsh-acp aborts startup on a profile or home patch
// that is malformed or not a list of entries, with an error only its stderr
// carries. Parse it here so the person is told which line and column to fix.
// The words name the file, not where it is: the path is in the cause.
func (h HarnessProfile) ensureDshProfilePatchValid() (Refusal, bool) {
	if h.Kind != HarnessKindDsh {
		return Refusal{}, false
	}
	home := h.Home
	if expanded, err := ExpandLocal(h.Home); err == nil {
		home = expanded
	}
	for _, name := range DshProfilePatchFiles(home) {
		if refusal, refused := validateDshProfilePatch(home, name); refused {
			return refusal, true
		}
	}
	return Refusal{}, false
}

func validateDshProfilePatch(home, name string) (Refusal, bool) {
	path := filepath.Join(home, name)
	unreadable := func(err error) (Refusal, bool) {
		return RefusalPreconditionf("DSH profile patch %s cannot be read; fix the file's permissions or contents", name).
			withCause(fmt.Errorf("read DSH profile patch %s: %s", path, ioErrorDisplay(err))), true
	}
	root, err := os.OpenRoot(home)
	if errors.Is(err, fs.ErrNotExist) {
		return Refusal{}, false
	}
	if err != nil {
		return unreadable(err)
	}
	defer root.Close() //nolint:errcheck // read-only handle
	kind, text, err := ReadDshPatch(root, name)
	if err != nil {
		return unreadable(err)
	}
	switch kind {
	case RegularFileAbsent:
		return Refusal{}, false
	case RegularFileNotRegular:
		return RefusalPreconditionf("DSH profile patch %s is not a regular file; replace it with a regular YAML file", name).
			withCause(fmt.Errorf("DSH profile patch %s is not a regular file", path)), true
	case RegularFileBytes:
		_, err = DshPatchEntries(text)
	}
	if errors.Is(err, errDshPatchNotAList) {
		return RefusalPreconditionf("DSH profile patch %s must hold one YAML list of plugin entries; fix the profile configuration, or delete the file if it changes nothing", name).
			withCause(fmt.Errorf("DSH profile patch %s is not a YAML list", path)), true
	}
	if err != nil {
		// The parser's text, in the cause, can quote the file, such as an
		// alias's name.
		line, column, _ := yamlErrorPosition(err)
		return RefusalPreconditionf("DSH profile patch %s is not valid YAML at line %d, column %d; fix the profile configuration", name, line, column).
			withCause(fmt.Errorf("DSH profile patch %s: %w", path, err)), true
	}
	return Refusal{}, false
}

// EnsureStagedInstructionsDeliverable checks the file after Mjolnir adds
// its session notes. A size refusal names the source file the user can edit.
func (h HarnessProfile) EnsureStagedInstructionsDeliverable(id, staged string) error {
	if reason, refused := h.ensureInstructionsDeliverable(&staged); refused {
		return ProfileRefusal(id, reason)
	}
	return nil
}

// ensureInstructionsDeliverable: dsh-acp limits each instruction file it reads
// (UndeliverableDshInstructions); every other harness owns its
// instruction-file validation. The words name the file as the harness does
// (AGENTS.md) and whose it is; where it is, and the staged copy checked, are
// in the cause.
func (h HarnessProfile) ensureInstructionsDeliverable(staged *string) (Refusal, bool) {
	if h.Kind != HarnessKindDsh {
		return Refusal{}, false
	}
	name := h.Kind.AgentInstructionsFile()
	own, _, err := h.Kind.InheritedProfileEntry(h.Home, name, CanonicalSkillSources(h.Kind).HarnessHome)
	// The profile can inherit the file from DSH's default home, so the words
	// say whose file it is; the cause says where it is.
	file := l10n.Msg("the profile's %s", name)
	if own != filepath.Join(h.Home, name) {
		file = l10n.Msg("the %s inherited from the default DSH home", name)
	}
	if err != nil {
		return RefusalPreconditionf("%s cannot be read; fix the file's permissions or contents", file).
			withCause(fmt.Errorf("read %s: %w", own, err)), true
	}
	checked := own
	where := fmt.Sprintf("DSH instructions %s", own)
	if staged != nil {
		checked = filepath.Join(*staged, h.Kind.StagedUserPath(name))
		where = fmt.Sprintf("DSH instructions %s, staged as %s", own, checked)
	}
	problem, err := FindUndeliverableDshInstructions(checked)
	if err != nil {
		return RefusalPreconditionf("%s cannot be read; fix the file's permissions or contents", file).
			withCause(fmt.Errorf("read %s: %w", checked, err)), true
	}
	switch problem := problem.(type) {
	case nil:
		return Refusal{}, false
	case UndeliverableDshInstructionsNotRegularFile:
		return RefusalPreconditionf("%s is not a regular file, but dsh-acp accepts instructions only from a regular AGENTS.md. Replace it with a regular file.", file).
			withCause(errors.New(where)), true
	case UndeliverableDshInstructionsNotUtf8:
		return RefusalPreconditionf("%s is not UTF-8 text (line %d has the first byte that is not), but dsh-acp accepts only UTF-8 instructions. Save the file as UTF-8.", file, problem.Line).
			withCause(errors.New(where)), true
	case UndeliverableDshInstructionsTooLong:
		limit := uint64(DshACPInstructionsLimit)
		var ownBytes uint64
		if info, err := os.Stat(own); err == nil {
			ownBytes = uint64(info.Size())
		}
		size := l10n.Msg("%s is %d bytes", file, problem.Bytes)
		if problem.Bytes > ownBytes {
			size = l10n.Msg("%s is %d bytes, and with the %d bytes Mjolnir adds to describe this session's environment, DSH's instructions would be %d bytes",
				file, ownBytes, problem.Bytes-ownBytes, problem.Bytes)
		}
		over := int(problem.Bytes - limit)
		excess := l10n.CountMsg(over, "%d byte", "%d bytes", over)
		return RefusalPreconditionf("%s, but dsh-acp loads at most %d bytes from each instruction file. Shorten the file by at least %s.", size, limit, excess).
			withCause(errors.New(where)), true
	}
	panic(fmt.Sprintf("unknown undeliverable instructions %T", problem))
}

// ProfileRefusal is a profile that cannot start, as the reason its client is
// given: reason, from EnsureReadyAt's checks or RefusalAt, names no profile.
// Its cause stays the reason's own.
func ProfileRefusal(id string, reason Refusal) error {
	return RefusalPreconditionf("profile %s: %s", debugString(id), reason.Words()).Wrap(reason.Unwrap())
}

// ModelService is the service a profile's harness sends model requests to,
// as far as Mjolnir tells services apart. Its variants are comparable with ==.
//
// A native conversation can continue under another profile only on the same
// service. A Codex thread recorded against OpenAI holds items that only
// OpenAI interprets, such as encrypted reasoning, and names models that
// another provider does not offer.
//
//sumtype:decl
type ModelService interface {
	isModelService()
}

// ModelServiceHarness is the harness's own service. Mjolnir does not tell
// services apart within a harness other than Codex.
type ModelServiceHarness struct{ Value HarnessKind }

// ModelServiceCodexBuiltIn is one of Codex's built-in providers. A profile
// that names no `model_provider` uses OpenAI.
type ModelServiceCodexBuiltIn struct{ Value BuiltInCodexProvider }

// ModelServiceCodexCustom is a Codex custom provider, identified by its base
// URL. The table name is each profile's own choice, so two profiles can call
// one service by different names.
type ModelServiceCodexCustom struct{ Value string }

func (ModelServiceHarness) isModelService()      {}
func (ModelServiceCodexBuiltIn) isModelService() {}
func (ModelServiceCodexCustom) isModelService()  {}

// ModelServiceOfHarness is the service every profile of kind uses, when the
// harness alone decides it. False for Codex, whose profiles each choose a
// provider.
func ModelServiceOfHarness(kind HarnessKind) (ModelService, bool) {
	if kind == HarnessKindCodex {
		return nil, false
	}
	return ModelServiceHarness{Value: kind}, true
}

// normalizedBaseURL is a base URL in the form a URL parser writes it, without
// a trailing slash, so spelling differences in the host or a final `/` do not
// name a different service. Text that is not a URL is compared as written.
func normalizedBaseURL(baseURL string) string {
	text := baseURL
	if parsed, err := url.Parse(baseURL); err == nil && parsed.Scheme != "" {
		text = parsedURLText(parsed)
	}
	return strings.TrimRight(text, "/")
}

// parsedURLText is a URL in the form Rust's url crate serializes it: the
// scheme and host lowercase, and an empty path written as `/` for a URL with
// a host.
func parsedURLText(parsed *url.URL) string {
	normalized := *parsed
	normalized.Scheme = strings.ToLower(parsed.Scheme)
	normalized.Host = strings.ToLower(parsed.Host)
	if port := parsed.Port(); port == "443" && normalized.Scheme == "https" || port == "80" && normalized.Scheme == "http" {
		normalized.Host = strings.ToLower(parsed.Hostname())
	}
	if normalized.Host != "" && normalized.Path == "" && normalized.Opaque == "" {
		normalized.Path = "/"
	}
	return normalized.String()
}

// AuthScheme is how a profile proves it may talk to its service.
//
//sumtype:decl
type AuthScheme interface {
	isAuthScheme()
	IsAPIKey() bool
	// UsesNativeLoginFile reports whether this profile uses the harness's own
	// login file.
	UsesNativeLoginFile() bool
	// SyncsLogin reports whether the credential sync exchanges this
	// profile's login with its sessions: a login file both ways, a login
	// database by push.
	SyncsLogin() bool
}

// AuthSchemeNativeLogin: the harness's own login writes a credential file
// into the profile home.
type AuthSchemeNativeLogin struct{}

// AuthSchemeNativeLoginStore: the harness's own login keeps its credentials
// in the harness's own database, beside the session history in the same file
// (HarnessKind.KeepsLoginsInDatabase). Staging exports them into each session
// home, where every launch imports them; the credential sync pushes a changed
// export, and the session reloads to import it. A session's copy is never
// pulled back.
type AuthSchemeNativeLoginStore struct{}

// AuthSchemeApiKey is a long-lived API key supplied through this environment
// variable.
type AuthSchemeApiKey struct{ EnvKey string }

// AuthSchemeInlineApiKey is a long-lived API key written into the profile's
// own harness configuration file, so the staged home carries it.
type AuthSchemeInlineApiKey struct{}

// AuthSchemeCloudProvider: Claude Code uses the credentials of Provider
// ("Google Vertex AI"), which the launch environment selects ahead of any
// Claude login or token. Mjolnir has no check for those credentials, so a
// reader must not report them as present or missing.
type AuthSchemeCloudProvider struct{ Provider string }

// AuthSchemeDaemon delegates authentication to a persistent local daemon.
// Mjolnir can initiate terminal sign-in but never reads or stages its grants.
type AuthSchemeDaemon struct{}

func (AuthSchemeDaemon) isAuthScheme()             {}
func (AuthSchemeDaemon) IsAPIKey() bool            { return false }
func (AuthSchemeDaemon) UsesNativeLoginFile() bool { return false }
func (AuthSchemeDaemon) SyncsLogin() bool          { return false }

// AuthSchemeNoAuthentication: a built-in local provider does not require
// credentials.
type AuthSchemeNoAuthentication struct{}

func (AuthSchemeNativeLogin) isAuthScheme()      {}
func (AuthSchemeNativeLoginStore) isAuthScheme() {}
func (AuthSchemeApiKey) isAuthScheme()           {}
func (AuthSchemeInlineApiKey) isAuthScheme()     {}
func (AuthSchemeAws) isAuthScheme()              {}
func (AuthSchemeCloudProvider) isAuthScheme()    {}
func (AuthSchemeNoAuthentication) isAuthScheme() {}

func (AuthSchemeNativeLogin) IsAPIKey() bool      { return false }
func (AuthSchemeNativeLoginStore) IsAPIKey() bool { return false }
func (AuthSchemeApiKey) IsAPIKey() bool           { return true }
func (AuthSchemeInlineApiKey) IsAPIKey() bool     { return true }
func (AuthSchemeAws) IsAPIKey() bool              { return false }
func (AuthSchemeCloudProvider) IsAPIKey() bool    { return false }
func (AuthSchemeNoAuthentication) IsAPIKey() bool { return false }

func (AuthSchemeNativeLogin) UsesNativeLoginFile() bool      { return true }
func (AuthSchemeNativeLoginStore) UsesNativeLoginFile() bool { return false }
func (AuthSchemeApiKey) UsesNativeLoginFile() bool           { return false }
func (AuthSchemeInlineApiKey) UsesNativeLoginFile() bool     { return false }
func (AuthSchemeAws) UsesNativeLoginFile() bool              { return false }
func (AuthSchemeCloudProvider) UsesNativeLoginFile() bool    { return false }
func (AuthSchemeNoAuthentication) UsesNativeLoginFile() bool { return false }

func (AuthSchemeNativeLogin) SyncsLogin() bool      { return true }
func (AuthSchemeNativeLoginStore) SyncsLogin() bool { return true }
func (AuthSchemeApiKey) SyncsLogin() bool           { return false }
func (AuthSchemeInlineApiKey) SyncsLogin() bool     { return false }
func (AuthSchemeAws) SyncsLogin() bool              { return false }
func (AuthSchemeCloudProvider) SyncsLogin() bool    { return false }
func (AuthSchemeNoAuthentication) SyncsLogin() bool { return false }

// opencodeProviderEnvironment is the provider key variables the pinned
// OpenCode reads from its environment: the `env` lists of its bundled
// models.dev catalog and the variables its built-in plugins register.
// `scripts/generate-opencode-provider-environment.py` generates it from
// OpenCode's source when the pin changes.
//
//go:embed assets/opencode-provider-environment.txt
var opencodeProviderEnvironment string

// openCodeEnvironment is what an OpenCode home reads from its environment, as
// OpenCode 2 does.
//
// OpenCode signs in to a provider when one of the provider's key variables is
// set: those the pinned OpenCode names, and those a provider in the home's
// own configuration lists under `env`. Its configuration also substitutes
// `{env:NAME}` anywhere in its text. It reads `opencode.json` and
// `opencode.jsonc` from its configuration directory and skips, with a
// warning, a file that is unreadable or not valid JSONC; so does this.
type openCodeEnvironment struct {
	// keys is the variables OpenCode accepts as a provider's key.
	keys map[string]struct{}
	// references is the variables the configuration substitutes.
	references map[string]struct{}
}

// opencodeConfiguration parses OpenCode's JSONC (comments and trailing
// commas, not JavaScript).
func opencodeConfiguration(text string) (any, bool) {
	standard, err := hujson.Standardize([]byte(text))
	if err != nil {
		return nil, false
	}
	var value any
	if err := json.Unmarshal(standard, &value); err != nil {
		return nil, false
	}
	return value, true
}

func openCodeEnvironmentRead(home string) openCodeEnvironment {
	environment := openCodeEnvironment{keys: map[string]struct{}{}, references: map[string]struct{}{}}
	for _, line := range strings.Split(opencodeProviderEnvironment, "\n") {
		line = strings.TrimSuffix(line, "\r")
		if line != "" && !strings.HasPrefix(line, "#") {
			environment.keys[line] = struct{}{}
		}
	}
	for _, name := range []string{"opencode.json", "opencode.jsonc"} {
		if text, err := os.ReadFile(filepath.Join(home, name)); err == nil {
			environment.addConfiguration(string(text))
		}
	}
	return environment
}

// OpenCodeEnvironmentReference matches an `{env:NAME}` substitution.
var OpenCodeEnvironmentReference = regexp.MustCompile(`\{env:([^}]+)\}`)

func (e *openCodeEnvironment) addConfiguration(text string) {
	configuration, ok := opencodeConfiguration(text)
	if !ok {
		return
	}
	for _, reference := range OpenCodeEnvironmentReference.FindAllStringSubmatch(text, -1) {
		e.references[reference[1]] = struct{}{}
	}
	object, _ := configuration.(map[string]any)
	providers, _ := object["provider"].(map[string]any)
	for _, provider := range providers {
		entry, _ := provider.(map[string]any)
		names, _ := entry["env"].([]any)
		for _, name := range names {
			if name, ok := name.(string); ok {
				e.keys[name] = struct{}{}
			}
		}
	}
}

const OpenAIBaseURLEnv = "OPENAI_BASE_URL"

// CodexCredentialEnvironment is the variables through which Codex takes a
// credential other than its own login file, or sends its requests somewhere
// other than OpenAI.
//
// Read from the versions Mjolnir pins (codex-acp 1.13.2 with codex 0.156.1):
// the bridge's API-key login reads CODEX_API_KEY and then OPENAI_API_KEY; the
// codex binary lists OPENAI_API_KEY, CODEX_API_KEY and CODEX_ACCESS_TOKEN as
// the variables it accepts in place of `auth.json`; and OPENAI_BASE_URL sets
// the address of Codex's built-in OpenAI provider.
var CodexCredentialEnvironment = [4]string{
	"CODEX_ACCESS_TOKEN",
	"CODEX_API_KEY",
	"OPENAI_API_KEY",
	OpenAIBaseURLEnv,
}

// CodexLogin is how a Codex profile that talks to OpenAI itself signs in.
type CodexLogin int

const (
	// CodexLoginChatGpt is a ChatGPT account: an OAuth grant in `auth.json`
	// that Codex refreshes.
	CodexLoginChatGpt CodexLogin = iota
	// CodexLoginApiKey is an OpenAI API key that
	// `codex login --with-api-key` stored in `auth.json`.
	CodexLoginApiKey
)

// CodexLogin is how this profile signs in to OpenAI. False for another
// harness and for providers that do not use Codex's own OpenAI login.
//
// Codex records the choice as `auth_mode` in `auth.json`: "apikey" after
// `codex login --with-api-key` and "chatgpt" after a ChatGPT login. A
// missing file leaves the target free to supply credentials. An unreadable
// or unrecognized file still protects a possible ChatGPT login from
// inherited API credentials.
func (h HarnessProfile) CodexLogin() (CodexLogin, bool) {
	if h.Kind != HarnessKindCodex {
		return 0, false
	}
	if provider, err := h.CodexProvider(); err == nil && provider != nil && !provider.UsesCodexLogin() {
		return 0, false
	}
	bytes, err := os.ReadFile(HarnessAuthenticationMarker(h.Kind, h.Home))
	if errors.Is(err, fs.ErrNotExist) {
		return CodexLoginFromFile(CustodyLoginFileAbsent{})
	}
	if err != nil {
		return CodexLoginFromFile(CustodyLoginFileUnreadable{})
	}
	return CodexLoginFromFile(CustodyLoginFilePresent{AuthMode: codexAuthMode(bytes)})
}

// ExcludeHarnessEnvironment removes from environment every variable this
// profile's harness must never see, and returns the names of all such
// variables, present or not.
//
// A Codex profile that signs in with ChatGPT, or selects a built-in provider
// that does not use OpenAI credentials, must not inherit an API key from its
// environment. The names travel in the launch description as well, because
// the worker adds the target's own login environment later and has to remove
// them from that too.
func (h HarnessProfile) ExcludeHarnessEnvironment(environment map[string]string) []string {
	return h.ExcludeHarnessEnvironmentWithResolver(environment, nil)
}

func (h HarnessProfile) ExcludeHarnessEnvironmentWithResolver(environment map[string]string, resolver *CodexProviderResolver) []string {
	target := SshHostOsPosix
	if runtime.GOOS == "windows" {
		target = SshHostOsWindows
	}
	return h.ExcludeHarnessEnvironmentForTarget(environment, resolver, target)
}

func (h HarnessProfile) ExcludeHarnessEnvironmentForTarget(environment map[string]string, resolver *CodexProviderResolver, target SshHostOs) []string {
	builtInWithoutOpenAIAuth := false
	if provider, err := h.CodexProviderWithResolver(resolver); err == nil && provider != nil {
		if builtIn, ok := provider.BuiltIn(); ok && !builtIn.UsesCodexLogin() {
			builtInWithoutOpenAIAuth = true
		}
	}
	login, ok := h.CodexLogin()
	if !(ok && login == CodexLoginChatGpt) && !builtInWithoutOpenAIAuth {
		return []string{}
	}
	names := make([]string, 0, len(CodexCredentialEnvironment))
	for _, name := range CodexCredentialEnvironment {
		RemoveEnvironmentForTarget(environment, name, target)
		names = append(names, name)
	}
	return names
}

// missingNativeLogin is why a launch at site would lack this profile's native
// login: the login file is missing on disk and no key the site reads stands in
// for it. False when nothing is missing.
//
// Codex AuthSchemeNativeLogin profiles require `auth.json` at launch unless
// an accepted API-key/token environment variable is supplied.
func (h HarnessProfile) missingNativeLogin(id string, site LaunchSite) (Refusal, bool) {
	if h.Kind != HarnessKindCodex {
		return Refusal{}, false
	}
	suppliesKey := false
	for _, name := range [3]string{"CODEX_ACCESS_TOKEN", "CODEX_API_KEY", "OPENAI_API_KEY"} {
		if h.SuppliesAPIKey(name, site) {
			suppliesKey = true
			break
		}
	}
	info, err := os.Stat(h.AuthenticationMarkerAt(nil, site))
	filePresent := err == nil && info.Mode().IsRegular()
	custody := CopiedLoginCustody(h.Kind, LoginSchemeOf(h.AuthSchemeAt(nil, site)))
	if !NativeLoginMissing(custody, filePresent, suppliesKey) {
		return Refusal{}, false
	}
	return RefusalPreconditionf("Codex login file auth.json is missing; run `%s`", MjCommand("login --profile "+id)), true
}
