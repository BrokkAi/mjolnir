// Port of mj-targets/src/aws_credentials.rs.
//
// Resolve the host AWS chain once, then provision only its selected
// identity.
//
// Name collisions: credentials_withheld is CredentialsWithheldFor beside
// the CredentialsWithheld type.

package targets

import (
	"fmt"
	"maps"
	"os"
	"slices"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

func awsCredentialKeys(scheme core.AuthSchemeAws) []string {
	return []string{
		"AWS_ACCESS_KEY_ID",
		"AWS_SECRET_ACCESS_KEY",
		scheme.APIKey,
		"AWS_CONFIG_FILE",
		"AWS_SHARED_CREDENTIALS_FILE",
		"AWS_WEB_IDENTITY_TOKEN_FILE",
		"AWS_CONTAINER_CREDENTIALS_RELATIVE_URI",
		"AWS_CONTAINER_CREDENTIALS_FULL_URI",
	}
}

// hasCredentialSource is whether a process on host finds AWS credentials in
// environment.
func hasCredentialSource(environment map[string]string, host core.SshHostOs, scheme core.AuthSchemeAws) bool {
	for _, key := range awsCredentialKeys(scheme) {
		if value, _ := core.LookupEnvironmentForTarget(environment, key, host); value != "" {
			return true
		}
	}
	value, ok := core.LookupEnvironmentForTarget(environment, "AWS_EC2_METADATA_DISABLED", host)
	return ok && value == "false"
}

// SessionHost is where a session runs, as far as AWS credentials care.
// Built from a session's locator or from a configured target template; both
// matches are exhaustive, so a new target kind must decide here.
type SessionHost int

const (
	// SessionHostRawLocal is the controller's own machine and user: the
	// session reads the host's AWS files itself.
	SessionHostRawLocal SessionHost = iota
	// SessionHostEc2 is an EC2 instance, which uses its instance role.
	SessionHostEc2
	// SessionHostIsolated is a container or a remote machine, which has no
	// AWS credentials unless the controller delivers them.
	SessionHostIsolated
)

// SessionHostFromTargetLocator is Rust's From<&TargetLocator> for
// SessionHost.
func SessionHostFromTargetLocator(locator *core.TargetsTargetLocator) SessionHost {
	switch locator.Kind {
	case core.TargetsTargetLocatorLocalBare:
		return SessionHostRawLocal
	case core.TargetsTargetLocatorAwsEc2:
		return SessionHostEc2
	default:
		return SessionHostIsolated
	}
}

// SessionHostFromTargetTemplate is Rust's From<&config::TargetTemplate> for
// SessionHost.
func SessionHostFromTargetTemplate(template core.TargetTemplate) SessionHost {
	switch template.(type) {
	case core.TargetTemplateLocalBare:
		return SessionHostRawLocal
	case core.TargetTemplateAwsEc2:
		return SessionHostEc2
	default:
		return SessionHostIsolated
	}
}

// TargetEnvironmentOverridesAWS reports whether the target provides its own AWS credential source or profile.
func TargetEnvironmentOverridesAWS(targetEnvironment map[string]string, targetOS core.SshHostOs, scheme core.AuthSchemeAws) bool {
	_, ownProfile := core.LookupEnvironmentForTarget(targetEnvironment, "AWS_PROFILE", targetOS)
	_, ownDefaultProfile := core.LookupEnvironmentForTarget(targetEnvironment, "AWS_DEFAULT_PROFILE", targetOS)
	return hasCredentialSource(targetEnvironment, targetOS, scheme) || ownProfile || ownDefaultProfile
}

// CredentialsWithheld is why a session on this profile and host does not
// receive AWS credentials from the controller. One definition of the
// question, used by launch, the sync and `mj doctor`. Explicit credentials
// in the target's or the profile's environment stay with their owner.
type CredentialsWithheld int

const (
	// CredentialsWithheldNotAWS: the profile does not authenticate with
	// the AWS credential chain.
	CredentialsWithheldNotAWS CredentialsWithheld = iota
	CredentialsWithheldRawLocal
	CredentialsWithheldEc2
	// CredentialsWithheldTargetEnvironment: the target's environment names
	// an AWS profile or credential source.
	CredentialsWithheldTargetEnvironment
	// CredentialsWithheldProfileEnvironment: the profile's environment names
	// an AWS credential source.
	CredentialsWithheldProfileEnvironment
	CredentialsWithheldSkipAuth
	CredentialsWithheldMissingWorkspace
	CredentialsWithheldProviderChanged
)

// WhyARoleCannotApply is what to say about a `[profiles.<id>.aws]` table
// that therefore cannot apply, in terms of what the session uses instead.
func (w CredentialsWithheld) WhyARoleCannotApply() string {
	return w.roleReason().English()
}

func (w CredentialsWithheld) roleReason() l10n.Message {
	switch w {
	case CredentialsWithheldNotAWS:
		return l10n.Msg("the profile does not authenticate with the AWS credential chain")
	case CredentialsWithheldSkipAuth:
		return l10n.Msg("Claude is configured to skip AWS authentication")
	case CredentialsWithheldMissingWorkspace:
		return l10n.Msg("the AWS provider requires a workspace ID")
	case CredentialsWithheldProviderChanged:
		return l10n.Msg("the target changes which provider Claude uses")
	case CredentialsWithheldRawLocal:
		return l10n.Msg("raw local sessions read the host's own AWS files directly, so a role cannot limit them")
	case CredentialsWithheldEc2:
		return l10n.Msg("EC2 sessions use the instance's own role, which a role here cannot limit")
	case CredentialsWithheldTargetEnvironment:
		return l10n.Msg("the target's environment sets its own AWS profile or credentials, which take precedence")
	default:
		return l10n.Msg("the profile's environment sets its own AWS credentials, which take precedence")
	}
}

// CredentialsWithheldFor is why a session on this profile and host does not
// receive AWS credentials; false means it does (Rust: credentials_withheld).
// targetOS is the system of the session's host. The harness there reads both
// environments, so its rule decides the names in both.
func CredentialsWithheldFor(profile *core.HarnessProfile, host SessionHost, targetOS core.SshHostOs, targetEnvironment map[string]string) (CredentialsWithheld, bool) {
	return CredentialsWithheldForWithResolver(profile, host, targetOS, targetEnvironment, nil)
}

func CredentialsWithheldForWithResolver(profile *core.HarnessProfile, host SessionHost, targetOS core.SshHostOs, targetEnvironment map[string]string, resolver *core.CodexProviderResolver) (CredentialsWithheld, bool) {
	_, reason, withheld := awsSelection(profile, host, targetOS, targetEnvironment, resolver, core.WorkerAWS{})
	return reason, withheld
}

// Only the profile may request forwarding. The target can still change the
// effective provider or supply its own credentials, including on refresh.
func awsSelection(profile *core.HarnessProfile, host SessionHost, targetOS core.SshHostOs, targetEnvironment map[string]string, resolver *core.CodexProviderResolver, worker core.WorkerAWS) (core.AuthSchemeAws, CredentialsWithheld, bool) {
	scheme, ok := awsScheme(profile, resolver, targetOS, worker.StagedAwsProfile != nil)
	if !ok {
		return scheme, CredentialsWithheldNotAWS, true
	}
	switch host {
	case SessionHostRawLocal:
		return scheme, CredentialsWithheldRawLocal, true
	case SessionHostEc2:
		return scheme, CredentialsWithheldEc2, true
	case SessionHostIsolated:
	}
	if worker.KnownCredentialLaunch() && (*worker.LaunchedAwsProvider == core.LaunchNativeLogin || *worker.LaunchedAwsProvider == core.LaunchExternal) {
		return scheme, CredentialsWithheldTargetEnvironment, true
	}
	if profile.Kind == core.HarnessKindClaude {
		site := core.LaunchSite{OS: targetOS, Environment: targetEnvironment}
		if profile.AuthSchemeAt(resolver, site) != scheme {
			return scheme, CredentialsWithheldProviderChanged, true
		}
		env := profile.EnvironmentAt(site)
		if scheme.SkipsAuth(env, targetOS) {
			return scheme, CredentialsWithheldSkipAuth, true
		}
		// A managed launch validated its workspace, including target references.
		if !worker.KnownCredentialLaunch() && scheme.MissingWorkspace(env, targetOS) {
			return scheme, CredentialsWithheldMissingWorkspace, true
		}
	}
	if TargetEnvironmentOverridesAWS(targetEnvironment, targetOS, scheme) {
		return scheme, CredentialsWithheldTargetEnvironment, true
	}
	if hasCredentialSource(profile.Environment.Resolved(targetOS), targetOS, scheme) {
		return scheme, CredentialsWithheldProfileEnvironment, true
	}
	return scheme, 0, false
}

// UsesAWS reports whether this profile uses the AWS credential chain locally.
func UsesAWS(profile *core.HarnessProfile) bool {
	_, ok := awsScheme(profile, nil, core.ThisMachineOS(), false)
	return ok
}

// A pinned Codex session keeps its original AWS selection even if the
// controller can no longer read it. Legacy role sync still needs withdrawal.
func awsScheme(profile *core.HarnessProfile, resolver *core.CodexProviderResolver, targetOS core.SshHostOs, pinned bool) (core.AuthSchemeAws, bool) {
	if pinned && profile.Kind == core.HarnessKindCodex {
		return core.BedrockAWS(), true
	}
	if scheme, ok := profile.AuthSchemeAt(resolver, core.ProfileOnlySite(targetOS)).(core.AuthSchemeAws); ok {
		return scheme, true
	}
	// An unreadable Codex provider with a role must report its selection
	// error on launch, and keep managing the installed credentials on sync.
	if profile.AWS != nil && profile.Kind == core.HarnessKindCodex {
		_, err := profile.CodexProviderWithResolver(resolver)
		return core.BedrockAWS(), err != nil
	}
	return core.BedrockAWS(), false
}

// UnusedRoleNotice is what to tell the person when a profile has a
// `[profiles.<id>.aws]` table that cannot apply to a session on this target,
// and why. The session runs without it rather than being refused.
func UnusedRoleNotice(profileID string, profile *core.HarnessProfile, host SessionHost, targetOS core.SshHostOs, targetEnvironment map[string]string) (l10n.Message, bool) {
	withheld, ok := CredentialsWithheldFor(profile, host, targetOS, targetEnvironment)
	if !ok || profile.AWS == nil {
		return l10n.Message{}, false
	}
	return l10n.Msg("[profiles.%s.aws] has no effect on this session: %s. Mjolnir mints no role-scoped credentials for it.",
		profileID, withheld.roleReason()), true
}

// Source is the AWS credential source for a session; nil when explicit
// target credentials or an EC2 instance role stay target-owned.
func Source(profile *core.HarnessProfile, backend *core.TargetsTargetLocator, targetEnvironment map[string]string) (*core.AwsCredentialSource, error) {
	return SourceForStagedProfile(profile, backend, targetEnvironment, nil)
}

// SourceForStagedProfile rebuilds a launch using the AWS profile already
// installed on the worker.
func SourceForStagedProfile(profile *core.HarnessProfile, backend *core.TargetsTargetLocator, targetEnvironment map[string]string, stagedAwsProfile *string) (*core.AwsCredentialSource, error) {
	return SourceForStagedProfileWithResolver(profile, backend, targetEnvironment, stagedAwsProfile, nil)
}

func SourceForStagedProfileWithResolver(profile *core.HarnessProfile, backend *core.TargetsTargetLocator, targetEnvironment map[string]string, stagedAwsProfile *string, resolver *core.CodexProviderResolver) (*core.AwsCredentialSource, error) {
	source, err := sessionSource(profile, backend, targetEnvironment, core.WorkerAWS{StagedAwsProfile: stagedAwsProfile}, resolver, "")
	if source != nil && !source.Mints {
		return nil, err
	}
	return source, err
}

// LegacySyncEnvironment limits reconstruction to references that can affect
// credentials. Keep the login decision available if only the AWS inputs fail.
func LegacySyncEnvironment(profile *core.HarnessProfile, settings *core.TargetRuntimeSettings) (map[string]string, error) {
	site := *settings
	site.EnvironmentReferences = map[string]core.EnvironmentValue{}
	include := func(keys ...string) {
		for _, key := range keys {
			if name, ref, ok := core.LookupEnvironmentKeyForTarget(settings.EnvironmentReferences, key, settings.HostOS()); ok {
				site.EnvironmentReferences[name] = ref
			}
		}
	}
	if profile.Kind == core.HarnessKindClaude {
		include(core.ClaudeCloudProviderVariables...)
		include("CLAUDE_CODE_USE_GATEWAY", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_BASE_URL")
	}
	login, err := site.LaunchEnvironment()
	if err != nil {
		return nil, err
	}
	if profile.Kind != core.HarnessKindClaude && profile.Kind != core.HarnessKindCodex {
		return login, nil
	}
	scheme, _ := awsScheme(profile, nil, settings.HostOS(), false)
	clear(site.EnvironmentReferences)
	site.Environment = login
	include(awsCredentialKeys(scheme)...)
	include("AWS_PROFILE", "AWS_DEFAULT_PROFILE", "AWS_EC2_METADATA_DISABLED", scheme.SkipAuth, scheme.Workspace)
	environment, err := site.LaunchEnvironment()
	if err != nil {
		return login, err
	}
	return environment, nil
}

// SyncSource keeps configured roles managed for withdrawal when minting stops.
func SyncSource(profile *core.HarnessProfile, backend *core.TargetsTargetLocator, targetEnvironment map[string]string, worker core.WorkerAWS) (*core.AwsCredentialSource, error) {
	if worker.KnownCredentialLaunch() {
		// Only old launches need to reconstruct the target's contribution.
		targetEnvironment = nil
	}
	var defaultPolicy string
	if worker.LaunchedAwsProvider != nil {
		if launched, ok := worker.LaunchedClaudeAWS(); ok {
			defaultPolicy = launched.DefaultPolicy
		}
	} else if worker.StagedAwsProfile != nil {
		// Sessions staged before we recorded the provider used Bedrock.
		defaultPolicy = core.BedrockAWS().DefaultPolicy
	}
	source, err := sessionSource(profile, backend, targetEnvironment, worker, nil, defaultPolicy)
	// Selection failed, but the configured role still governs withdrawal.
	if err != nil && source != nil {
		return source, nil
	}
	return source, err
}

func sessionSource(profile *core.HarnessProfile, backend *core.TargetsTargetLocator, targetEnvironment map[string]string, worker core.WorkerAWS, resolver *core.CodexProviderResolver, defaultPolicy string) (*core.AwsCredentialSource, error) {
	host := SessionHostFromTargetLocator(backend)
	if host != SessionHostIsolated {
		return nil, nil
	}
	targetOS := backend.HostOS()
	stagedAwsProfile := worker.StagedAwsProfile
	scheme, _, withheld := awsSelection(profile, host, targetOS, targetEnvironment, resolver, worker)
	if withheld && profile.AWS == nil {
		return nil, nil
	}
	// Eligibility follows the live profile. Only the implicit role policy
	// follows the provider running on the worker.
	if defaultPolicy != "" {
		scheme.DefaultPolicy = defaultPolicy
	}
	controllerOS := core.ThisMachineOS()
	if stagedAwsProfile != nil {
		return &core.AwsCredentialSource{
			Environment: awsHelperEnvironment(profile, *stagedAwsProfile, controllerOS),
			Role:        awsRole(profile.AWS, scheme),
			Mints:       !withheld,
		}, nil
	}
	var err error
	if !withheld {
		var source core.AwsCredentialSource
		source, err = selectedSource(profile, targetOS, controllerOS, scheme)
		if err == nil {
			return &source, nil
		}
	}
	if profile.AWS == nil {
		return nil, err
	}
	return &core.AwsCredentialSource{
		Environment: awsProfileEnvironment(profile, controllerOS),
		Role:        awsRole(profile.AWS, scheme),
	}, err
}

func awsHelperEnvironment(profile *core.HarnessProfile, selected string, controllerOS core.SshHostOs) map[string]string {
	environment := awsProfileEnvironment(profile, controllerOS)
	core.RemoveEnvironmentForTarget(environment, "AWS_DEFAULT_PROFILE", controllerOS)
	core.SetEnvironmentForTarget(environment, "AWS_PROFILE", selected, controllerOS)
	return environment
}

// awsProfileEnvironment is a copy of the profile's environment that the
// source owns, as the credential helper on the controller reads it.
func awsProfileEnvironment(profile *core.HarnessProfile, controllerOS core.SshHostOs) map[string]string {
	environment := maps.Clone(profile.Environment.Resolved(controllerOS))
	if environment == nil {
		environment = map[string]string{}
	}
	return environment
}

// Resolve the default on a copy so STS, the cache, and scope reconciliation
// all see the same policy without changing the configured role.
func awsRole(role *core.AwsRoleConfig, scheme core.AuthSchemeAws) *core.AwsRoleConfig {
	clone := awsCloneRole(role)
	if clone != nil && clone.SessionPolicy == nil && len(clone.SessionPolicyARNs) == 0 {
		clone.SessionPolicy = &scheme.DefaultPolicy
	}
	return clone
}

func awsCloneRole(role *core.AwsRoleConfig) *core.AwsRoleConfig {
	if role == nil {
		return nil
	}
	clone := *role
	clone.SessionPolicyARNs = slices.Clone(role.SessionPolicyARNs)
	return &clone
}

// awsParseTOMLValue is `toml::from_str::<toml::Value>`: the document as
// generic values, with toml's "TOML parse error" wording.
func awsParseTOMLValue(text string) (map[string]any, error) {
	document := map[string]any{}
	if _, err := core.DecodeTOML(text, &document); err != nil {
		return nil, core.TOMLDocumentError(text, err)
	}
	return document, nil
}

// SelectedSource resolves the host identity used by the credential helper for fresh
// staging. Callers have already decided that the profile receives synced
// credentials. The profile's own choice is the one a session on targetOS
// reads, as it decides which provider the session uses.
func SelectedSource(profile *core.HarnessProfile, targetOS core.SshHostOs) (core.AwsCredentialSource, error) {
	scheme, _ := awsScheme(profile, nil, targetOS, false)
	return selectedSource(profile, targetOS, core.ThisMachineOS(), scheme)
}

func selectedSource(profile *core.HarnessProfile, targetOS, controllerOS core.SshHostOs, scheme core.AuthSchemeAws) (core.AwsCredentialSource, error) {
	selected, ok := profile.Environment.Get("AWS_PROFILE", targetOS)
	if !ok {
		selected, ok = profile.Environment.Get("AWS_DEFAULT_PROFILE", targetOS)
	}
	if !ok {
		selected, ok = os.LookupEnv("AWS_PROFILE")
	}
	if !ok {
		selected, ok = os.LookupEnv("AWS_DEFAULT_PROFILE")
	}
	if !ok {
		selected = "default"
	}
	if profile.Kind == core.HarnessKindCodex {
		config, err := core.EffectiveConfig(profile.Home, profile.CodexProfile)
		if err != nil {
			return core.AwsCredentialSource{}, err
		}
		if config != nil {
			document, err := awsParseTOMLValue(*config)
			if err != nil {
				return core.AwsCredentialSource{}, fmt.Errorf("read Codex AWS profile selection: %w", err)
			}
			if provider, ok := document["model_provider"].(string); ok {
				providers, _ := document["model_providers"].(map[string]any)
				table, _ := providers[provider].(map[string]any)
				aws, _ := table["aws"].(map[string]any)
				if selectedProfile, ok := aws["profile"].(string); ok {
					selected = selectedProfile
				}
			}
		}
	}
	return core.AwsCredentialSource{
		Environment: awsHelperEnvironment(profile, selected, controllerOS),
		Role:        awsRole(profile.AWS, scheme),
		Mints:       true,
	}, nil
}

func Export(source *core.AwsCredentialSource, executor core.CommandExecutor) (core.AwsCredentials, error) {
	selected := selectedProfile(source)
	output, err := runAWSHelper(awsHelperRequest{Profile: &selected}, source.Environment, executor)
	const advice = "Could not resolve AWS credentials for the isolated worker; configure or renew the selected AWS profile on the controller host"
	if safeErr := safeAWSHelperError(err); safeErr != nil {
		return core.AwsCredentials{}, safeErr
	}
	if err != nil || output.Status != 0 {
		return core.AwsCredentials{}, fmt.Errorf("%s", advice)
	}
	credentials, err := core.AwsCredentialsFromExport(selected, output.Stdout)
	if err != nil {
		return core.AwsCredentials{}, fmt.Errorf("%s: %w", advice, err)
	}
	return credentials, nil
}
