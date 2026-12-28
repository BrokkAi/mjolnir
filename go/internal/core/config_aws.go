// Port of mj-core/src/config/aws.rs.
//
// The IAM role that narrows the AWS credentials a profile gives
// sessions.

package core

import (
	"encoding/json"
	"slices"
	"strings"
	"unicode"

	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// DefaultBedrockSessionPolicy grants the permissions to invoke and look up
// Bedrock models, used as the session policy when a profile names a role and
// no policy of its own. A session policy can only remove permissions from the
// role, never add them, so this is a narrowing: the role's own Bedrock
// resource limits still apply.
//
// Claude Code needs the two invoke actions; Codex needs InvokeModel. The list
// and get actions let a harness discover models and inference profiles.
const DefaultBedrockSessionPolicy = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["bedrock:InvokeModel","bedrock:InvokeModelWithResponseStream","bedrock:ListInferenceProfiles","bedrock:GetInferenceProfile","bedrock:ListFoundationModels","bedrock:GetFoundationModel"],"Resource":"*"}]}`

// AuthSchemeAws describes the selected AWS provider and its authentication options.
type AuthSchemeAws struct {
	Provider      string
	APIKey        string
	SkipAuth      string
	Workspace     string
	DefaultPolicy string
}

const bedrockAPIKey = "AWS_BEARER_TOKEN_BEDROCK"

// WorkerAWS records the staged AWS identity and the provider selected by
// the running harness. A restart can change one without changing the other.
type WorkerAWS struct {
	StagedAwsProfile    *string
	LaunchedAwsProvider *string
}

func (s *SessionRecord) WorkerAWS() WorkerAWS {
	return WorkerAWS{StagedAwsProfile: s.StagedAwsProfile, LaunchedAwsProvider: s.LaunchedAwsProvider}
}

func (w WorkerAWS) Apply(s *SessionRecord) {
	s.StagedAwsProfile = w.StagedAwsProfile
	s.LaunchedAwsProvider = w.LaunchedAwsProvider
}

// The existing provider column records which credentials a launch consumes.
// A bare Claude switch or an empty string predates the distinction between
// a managed and a target-supplied credential source.
const (
	LaunchNativeLogin = "native_login"
	LaunchExternal    = "external"
	LaunchCodexAWS    = "codex_aws"
	managedAWS        = "managed:"
)

// AwsLaunchFiles are the two provider paths owned by staging.
func AwsLaunchFiles(home string, target SshHostOs) map[string]string {
	return map[string]string{
		"AWS_CONFIG_FILE":             JoinForSSH(target, home, AwsCredentialsConfigFile),
		"AWS_SHARED_CREDENTIALS_FILE": JoinForSSH(target, home, AwsCredentialsEmptyCredentialsFile),
	}
}

// LaunchCredentials projects the final settings without storing a secret.
func (c *WorkerLaunchConfig) LaunchCredentials(target SshHostOs) string {
	env := LayerEnvironmentForTarget(nil, target, c.TargetEnvironment, c.Environment)
	switch c.Harness {
	case HarnessKindClaude:
		if !ClaudeLaunchSkipsLogin(env, target) {
			return LaunchNativeLogin
		}
	case HarnessKindCodex:
		// Its login choice comes from the provider configuration file.
	case HarnessKindCopilot:
		key, _ := c.Harness.OptionalTokenVariable()
		if token, _ := LookupEnvironmentForTarget(env, key, target); strings.TrimSpace(token) == "" {
			return LaunchNativeLogin
		}
		return LaunchExternal
	default:
		return LaunchExternal
	}
	if c.HarnessHome == "" {
		// A committed Move may be recovered from older settings.
		return LaunchedAwsProvider(c.Harness, env, target)
	}
	// Older POSIX controllers joined Windows SSH file names with a slash.
	for key, path := range AwsLaunchFiles(c.HarnessHome, target) {
		if value, _ := LookupEnvironmentForTarget(env, key, target); TextForSSH(target, value) != path {
			return LaunchExternal
		}
	}
	if c.Harness == HarnessKindCodex {
		return LaunchCodexAWS
	}
	if provider := LaunchedAwsProvider(c.Harness, env, target); provider != "" {
		return managedAWS + provider
	}
	return LaunchExternal
}

// WorkerAWS binds a staged profile only when the launch uses our AWS files.
// A target-supplied profile does not identify a staged source.
func (c *WorkerLaunchConfig) WorkerAWS(target SshHostOs) WorkerAWS {
	provider := c.LaunchCredentials(target)
	aws := WorkerAWS{LaunchedAwsProvider: &provider}
	if provider == LaunchCodexAWS || strings.HasPrefix(provider, managedAWS) {
		if profile, _ := LookupEnvironmentForTarget(c.Environment, "AWS_PROFILE", target); profile != "" {
			aws.StagedAwsProfile = &profile
		}
	}
	return aws
}

func (w WorkerAWS) KnownCredentialLaunch() bool {
	if w.LaunchedAwsProvider == nil || *w.LaunchedAwsProvider == "" {
		return false
	}
	_, legacy := ClaudeAWSProvider(*w.LaunchedAwsProvider)
	return !legacy
}

func (w WorkerAWS) LoginChoice(kind HarnessKind) (skips, known bool) {
	// A bare Claude switch is enough to rule out a native login even
	// for a worker that predates tracking the credential source.
	if (kind == HarnessKindClaude || kind == HarnessKindCopilot) && w.LaunchedAwsProvider != nil && *w.LaunchedAwsProvider != "" {
		return *w.LaunchedAwsProvider != LaunchNativeLogin, true
	}
	return false, false
}

func (w WorkerAWS) LaunchedClaudeAWS() (AuthSchemeAws, bool) {
	if w.LaunchedAwsProvider == nil {
		return AuthSchemeAws{}, false
	}
	return ClaudeAWSProvider(strings.TrimPrefix(*w.LaunchedAwsProvider, managedAWS))
}

// LaunchedAwsProvider projects the actual launch environment onto the
// canonical Claude switch. Codex always uses Bedrock's default policy.
func LaunchedAwsProvider(harness HarnessKind, environment map[string]string, targetOS SshHostOs) string {
	if harness == HarnessKindClaude {
		if auth, ok := ClaudeEnvironmentAuthFromForTarget(environment, targetOS); ok && auth.Kind == ClaudeEnvironmentAuthAWS {
			return auth.Switch
		}
	}
	return ""
}

func ClaudeAWSProvider(switchName string) (AuthSchemeAws, bool) {
	for _, provider := range claudeCloudProviders {
		if provider.Kind == ClaudeEnvironmentAuthAWS && provider.Switch == switchName {
			return provider.AWS, true
		}
	}
	return AuthSchemeAws{}, false
}

func ValidLaunchedAwsProvider(provider *string) bool {
	if provider == nil || *provider == "" {
		return true
	}
	switch *provider {
	case LaunchNativeLogin, LaunchExternal, LaunchCodexAWS:
		return true
	}
	_, ok := ClaudeAWSProvider(strings.TrimPrefix(*provider, managedAWS))
	return ok
}

var (
	bedrock = AuthSchemeAws{
		Provider: "Amazon Bedrock", APIKey: bedrockAPIKey, SkipAuth: "CLAUDE_CODE_SKIP_BEDROCK_AUTH",
		DefaultPolicy: DefaultBedrockSessionPolicy,
	}
	mantle = AuthSchemeAws{
		Provider: "Amazon Bedrock (Mantle)", APIKey: bedrockAPIKey, SkipAuth: "CLAUDE_CODE_SKIP_MANTLE_AUTH",
		DefaultPolicy: inferencePolicy("bedrock-mantle"),
	}
	anthropicAWS = AuthSchemeAws{
		Provider: "Claude Platform on AWS", APIKey: "ANTHROPIC_AWS_API_KEY", SkipAuth: "CLAUDE_CODE_SKIP_ANTHROPIC_AWS_AUTH",
		Workspace: "ANTHROPIC_AWS_WORKSPACE_ID", DefaultPolicy: inferencePolicy("aws-external-anthropic"),
	}
)

// Both Messages endpoints authorize inference and token counting separately.
func inferencePolicy(prefix string) string {
	return `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["` + prefix + `:CreateInference","` + prefix + `:CountTokens"],"Resource":"*"}]}`
}

// BedrockAWS is the AWS scheme for Codex, which ignores Claude's
// gateway switch. It also covers pinned Codex launches without a readable home.
func BedrockAWS() AuthSchemeAws {
	scheme := bedrock
	scheme.SkipAuth = ""
	return scheme
}

func (a AuthSchemeAws) SkipsAuth(environment map[string]string, target SshHostOs) bool {
	return a.SkipAuth != "" && claudeSwitchOn(environment, a.SkipAuth, target)
}

func (a AuthSchemeAws) MissingWorkspace(environment map[string]string, target SshHostOs) bool {
	if a.Workspace == "" {
		return false
	}
	value, _ := LookupEnvironmentForTarget(environment, a.Workspace, target)
	return strings.TrimSpace(value) == ""
}

// AwsRoleConfig is [profiles.<id>.aws]: the role Mjolnir assumes for each
// session of a profile that authenticates with the AWS credential chain,
// so the session receives short-lived credentials limited to that
// role instead of a copy of the controller host's own credentials.
type AwsRoleConfig struct {
	// RoleARN is the role to assume, arn:aws:iam::<account>:role/<name>. The
	// host's AWS login must be allowed to assume it.
	RoleARN string `json:"role_arn" toml:"role_arn"`
	// SessionPolicy is an inline session policy (JSON text) that narrows the
	// role further. With neither this nor SessionPolicyARNs, a built-in
	// provider invocation policy is used.
	SessionPolicy *string `json:"session_policy,omitempty" toml:"session_policy,omitempty"`
	// SessionPolicyARNs is managed policies (ARNs) that narrow the role
	// further.
	SessionPolicyARNs []string `json:"session_policy_arns,omitempty" toml:"session_policy_arns,omitempty"`
	// DurationSeconds is how long each set of credentials lasts. Unset leaves
	// the choice to AWS, whose default is 3600 and is valid for every role.
	DurationSeconds *uint32 `json:"duration_seconds,omitempty" toml:"duration_seconds,omitempty"`
	// SourceIdentity also sets the session id as the AWS SourceIdentity,
	// which CloudTrail records and which survives role chaining. The role's
	// trust policy must then allow sts:SetSourceIdentity.
	SourceIdentity bool `json:"source_identity,omitempty" toml:"source_identity,omitempty"`
}

// UnmarshalJSON requires `role_arn`, as serde does.
func (a *AwsRoleConfig) UnmarshalJSON(data []byte) error {
	fields, err := decodeObject(data)
	if err != nil {
		return err
	}
	if _, ok := fields["role_arn"]; !ok {
		return missingField("role_arn")
	}
	type plain AwsRoleConfig
	var value plain
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	*a = AwsRoleConfig(value)
	return nil
}

// Validate makes shape checks only. Policy sizes, the duration range and
// whether the role exists are limits AWS owns and reports when it refuses a
// request.
func (a AwsRoleConfig) Validate(id string) error {
	if !validRoleARN(a.RoleARN) {
		return l10n.NewError("profile %s: [profiles.%s.aws] role_arn %s is not a role ARN such as arn:aws:iam::123456789012:role/name",
			debugString(id), id, debugString(a.RoleARN))
	}
	if a.SessionPolicy != nil {
		var document any
		if err := json.Unmarshal([]byte(*a.SessionPolicy), &document); err != nil {
			return l10n.NewError("profile %s: [profiles.%s.aws] session_policy is not a JSON policy document", debugString(id), id)
		}
		if _, ok := document.(map[string]any); !ok {
			return l10n.NewError("profile %s: [profiles.%s.aws] session_policy is not a JSON policy document", debugString(id), id)
		}
	}
	for _, arn := range a.SessionPolicyARNs {
		if !strings.HasPrefix(arn, "arn:") {
			return l10n.NewError("profile %s: [profiles.%s.aws] session_policy_arns entry %s is not an ARN",
				debugString(id), id, debugString(arn))
		}
	}
	return nil
}

// SessionPolicyFingerprint is a fingerprint of what narrows the role: the
// effective inline policy and the managed policy ARNs, in a fixed order.
func (a AwsRoleConfig) SessionPolicyFingerprint() string {
	arns := slices.Clone(a.SessionPolicyARNs)
	slices.Sort(arns)
	policy, _ := a.EffectiveSessionPolicy()
	return CredentialFingerprint([]byte(policy + "\n" + strings.Join(arns, "\n")))
}

// EffectiveSessionPolicy is the inline session policy to send, or false when
// only managed policies narrow the role.
func (a AwsRoleConfig) EffectiveSessionPolicy() (string, bool) {
	switch {
	case a.SessionPolicy != nil:
		return *a.SessionPolicy, true
	case len(a.SessionPolicyARNs) == 0:
		return DefaultBedrockSessionPolicy, true
	}
	return "", false
}

// validRoleARN accepts arn:<partition>:iam::<12 digits>:role/<path and name>.
func validRoleARN(arn string) bool {
	parts := strings.SplitN(arn, ":", 6)
	if len(parts) != 6 || parts[0] != "arn" || parts[2] != "iam" || parts[3] != "" {
		return false
	}
	partition, account, resource := parts[1], parts[4], parts[5]
	if partition == "" || len(account) != 12 {
		return false
	}
	for i := 0; i < len(account); i++ {
		if account[i] < '0' || account[i] > '9' {
			return false
		}
	}
	name, ok := strings.CutPrefix(resource, "role/")
	return ok && name != "" && !strings.ContainsFunc(name, unicode.IsSpace)
}
