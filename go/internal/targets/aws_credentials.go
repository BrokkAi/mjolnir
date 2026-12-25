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
)

// hasCredentialSource is whether a process on host finds AWS credentials in
// environment.
func hasCredentialSource(environment map[string]string, host core.SshHostOs) bool {
	for _, key := range []string{
		"AWS_ACCESS_KEY_ID",
		"AWS_SECRET_ACCESS_KEY",
		"AWS_BEARER_TOKEN_BEDROCK",
		"AWS_CONFIG_FILE",
		"AWS_SHARED_CREDENTIALS_FILE",
		"AWS_WEB_IDENTITY_TOKEN_FILE",
		"AWS_CONTAINER_CREDENTIALS_RELATIVE_URI",
		"AWS_CONTAINER_CREDENTIALS_FULL_URI",
	} {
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
func TargetEnvironmentOverridesAWS(targetEnvironment map[string]string, targetOS core.SshHostOs) bool {
	_, ownProfile := core.LookupEnvironmentForTarget(targetEnvironment, "AWS_PROFILE", targetOS)
	_, ownDefaultProfile := core.LookupEnvironmentForTarget(targetEnvironment, "AWS_DEFAULT_PROFILE", targetOS)
	return hasCredentialSource(targetEnvironment, targetOS) || ownProfile || ownDefaultProfile
}

// CredentialsWithheld is why a session on this profile and host does not
// receive AWS credentials from the controller. One definition of the
// question, used by launch, the sync and `mj doctor`. Explicit credentials
// in the target's or the profile's environment stay with their owner.
type CredentialsWithheld int

const (
	// CredentialsWithheldNotBedrock: the profile does not authenticate with
	// the AWS credential chain.
	CredentialsWithheldNotBedrock CredentialsWithheld = iota
	CredentialsWithheldRawLocal
	CredentialsWithheldEc2
	// CredentialsWithheldTargetEnvironment: the target's environment names
	// an AWS profile or credential source.
	CredentialsWithheldTargetEnvironment
	// CredentialsWithheldProfileEnvironment: the profile's environment names
	// an AWS credential source.
	CredentialsWithheldProfileEnvironment
)

// WhyARoleCannotApply is what to say about a `[profiles.<id>.aws]` table
// that therefore cannot apply, in terms of what the session uses instead.
func (w CredentialsWithheld) WhyARoleCannotApply() string {
	switch w {
	case CredentialsWithheldNotBedrock:
		return "the profile does not authenticate with the AWS credential chain (Amazon Bedrock)"
	case CredentialsWithheldRawLocal:
		return "raw local sessions read the host's own AWS files directly, so a role cannot limit them"
	case CredentialsWithheldEc2:
		return "EC2 sessions use the instance's own role, which a role here cannot limit"
	case CredentialsWithheldTargetEnvironment:
		return "the target's environment sets its own AWS profile or credentials, which take precedence"
	default:
		return "the profile's environment sets its own AWS credentials, which take precedence"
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
	if !isBedrockWithResolver(profile, resolver, targetOS) {
		return CredentialsWithheldNotBedrock, true
	}
	switch host {
	case SessionHostRawLocal:
		return CredentialsWithheldRawLocal, true
	case SessionHostEc2:
		return CredentialsWithheldEc2, true
	case SessionHostIsolated:
	}
	if TargetEnvironmentOverridesAWS(targetEnvironment, targetOS) {
		return CredentialsWithheldTargetEnvironment, true
	}
	if hasCredentialSource(profile.Environment.Resolved(targetOS), targetOS) {
		return CredentialsWithheldProfileEnvironment, true
	}
	return 0, false
}

// IsBedrock reports whether a session on this machine would authenticate with
// the AWS credential chain. `mj doctor` asks it only when no target is
// configured; a question about a target or a session is
// CredentialsWithheldFor's.
func IsBedrock(profile *core.HarnessProfile) bool {
	return isBedrockWithResolver(profile, nil, core.ThisMachineOS())
}

// isBedrockWithResolver reports whether sessions of this profile on targetOS
// authenticate with the AWS credential chain. Other code that reads AuthScheme
// for other reasons does not ask it. A profile whose configuration cannot be
// read is unknown, and with a role it is treated as Bedrock (see
// unreadableProvider). It decides whether credentials are minted, never
// whether a configured role withdraws the ones a session holds.
//
// The profile's own environment decides, not the target's: a target that only
// selects Bedrock (CLAUDE_CODE_USE_BEDROCK) is not a request for credentials,
// and the target's own AWS source withholds them in CredentialsWithheldFor.
func isBedrockWithResolver(profile *core.HarnessProfile, resolver *core.CodexProviderResolver, targetOS core.SshHostOs) bool {
	if _, chain := profile.AuthSchemeAt(resolver, core.ProfileOnlySite(targetOS)).(core.AuthSchemeAwsCredentialChain); chain {
		return true
	}
	_, unreadable := unreadableProviderWithResolver(profile, resolver)
	return unreadable
}

// unreadableProvider is why the profile's Codex configuration cannot be
// read, when a role is configured and it cannot. Unreadable is unknown, not
// "not Bedrock": the worker still runs the configuration it was staged with.
// A fresh launch reports the selection error, and legacy sync keeps the
// session managed for withdrawal.
func unreadableProviderWithResolver(profile *core.HarnessProfile, resolver *core.CodexProviderResolver) (string, bool) {
	if profile.AWS == nil || profile.Kind != core.HarnessKindCodex {
		return "", false
	}
	if _, err := profile.CodexProviderWithResolver(resolver); err != nil {
		return err.Error(), true
	}
	return "", false
}

// UnusedRoleNotice is what to tell the person when a profile has a
// `[profiles.<id>.aws]` table that cannot apply to a session on this target,
// and why. The session runs without it rather than being refused.
func UnusedRoleNotice(profileID string, profile *core.HarnessProfile, host SessionHost, targetOS core.SshHostOs, targetEnvironment map[string]string) (string, bool) {
	withheld, ok := CredentialsWithheldFor(profile, host, targetOS, targetEnvironment)
	if !ok || profile.AWS == nil {
		return "", false
	}
	return fmt.Sprintf("[profiles.%s.aws] has no effect on this session: %s. Mjolnir mints no role-scoped credentials for it.",
		profileID, withheld.WhyARoleCannotApply()), true
}

// Source is the AWS credential source for a session; nil when explicit
// target credentials or an EC2 instance role stay target-owned.
func Source(profile *core.HarnessProfile, backend *core.TargetsTargetLocator, targetEnvironment map[string]string) (*core.AwsCredentialSource, error) {
	return sourceWithResolver(profile, backend, targetEnvironment, nil)
}

func sourceWithResolver(profile *core.HarnessProfile, backend *core.TargetsTargetLocator, targetEnvironment map[string]string, resolver *core.CodexProviderResolver) (*core.AwsCredentialSource, error) {
	if _, withheld := CredentialsWithheldForWithResolver(profile, SessionHostFromTargetLocator(backend), backend.HostOS(), targetEnvironment, resolver); withheld {
		return nil, nil
	}
	source, err := SelectedSource(profile, backend.HostOS())
	if err != nil {
		return nil, err
	}
	return &source, nil
}

// SourceForStagedProfile rebuilds a launch using the AWS profile already
// installed on the worker.
func SourceForStagedProfile(profile *core.HarnessProfile, backend *core.TargetsTargetLocator, targetEnvironment map[string]string, stagedAwsProfile *string) (*core.AwsCredentialSource, error) {
	return SourceForStagedProfileWithResolver(profile, backend, targetEnvironment, stagedAwsProfile, nil)
}

func SourceForStagedProfileWithResolver(profile *core.HarnessProfile, backend *core.TargetsTargetLocator, targetEnvironment map[string]string, stagedAwsProfile *string, resolver *core.CodexProviderResolver) (*core.AwsCredentialSource, error) {
	if stagedAwsProfile == nil {
		return sourceWithResolver(profile, backend, targetEnvironment, resolver)
	}
	if SessionHostFromTargetLocator(backend) != SessionHostIsolated {
		return nil, nil
	}
	source := pinnedSource(profile, targetEnvironment, *stagedAwsProfile, backend.HostOS(), core.ThisMachineOS())
	if !source.Mints {
		return nil, nil
	}
	return &source, nil
}

// SyncSource is the credential sync's source. A configured role keeps the
// session managed for withdrawal, even when explicit credentials take
// precedence or the legacy selection is unreadable.
func SyncSource(profile *core.HarnessProfile, backend *core.TargetsTargetLocator, targetEnvironment map[string]string, stagedAwsProfile *string) (*core.AwsCredentialSource, error) {
	if profile.AWS == nil {
		return SourceForStagedProfile(profile, backend, targetEnvironment, stagedAwsProfile)
	}
	host := SessionHostFromTargetLocator(backend)
	if host != SessionHostIsolated {
		return nil, nil
	}
	if stagedAwsProfile != nil {
		source := pinnedSource(profile, targetEnvironment, *stagedAwsProfile, backend.HostOS(), core.ThisMachineOS())
		return &source, nil
	}
	if _, withheld := CredentialsWithheldFor(profile, host, backend.HostOS(), targetEnvironment); !withheld {
		if source, err := SelectedSource(profile, backend.HostOS()); err == nil {
			return &source, nil
		}
	}
	return &core.AwsCredentialSource{
		Environment: awsProfileEnvironment(profile, core.ThisMachineOS()),
		Role:        awsCloneRole(profile.AWS),
		Mints:       false,
	}, nil
}

// pinnedSource is the source for the AWS profile already on the worker. The
// session's host decides whether it brings credentials of its own; the
// credential helper reads the source's environment on the controller.
func pinnedSource(profile *core.HarnessProfile, targetEnvironment map[string]string, pinned string, targetOS, controllerOS core.SshHostOs) core.AwsCredentialSource {
	return core.AwsCredentialSource{
		Environment: awsHelperEnvironment(profile, pinned, controllerOS),
		Role:        awsCloneRole(profile.AWS),
		Mints:       !TargetEnvironmentOverridesAWS(targetEnvironment, targetOS) && !hasCredentialSource(profile.Environment.Resolved(targetOS), targetOS),
	}
}

// awsHelperEnvironment is the credential helper's own environment, in which
// the helper on the controller reads selected and no other AWS profile name.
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

// awsCloneRole is `profile.aws.clone()`.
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
// reads, as it decides whether the session uses Bedrock at all.
func SelectedSource(profile *core.HarnessProfile, targetOS core.SshHostOs) (core.AwsCredentialSource, error) {
	return selectedSource(profile, targetOS, core.ThisMachineOS())
}

func selectedSource(profile *core.HarnessProfile, targetOS, controllerOS core.SshHostOs) (core.AwsCredentialSource, error) {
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
		Role:        awsCloneRole(profile.AWS),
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
