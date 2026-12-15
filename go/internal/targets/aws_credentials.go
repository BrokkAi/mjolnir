// Port of mj-targets/src/aws_credentials.rs.
//
// Resolve the host AWS chain once, then provision only its selected
// identity.
//
// Name collisions: credentials_withheld is CredentialsWithheldFor beside
// the CredentialsWithheld type.

package targets

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"slices"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func hasCredentialSource(environment map[string]string) bool {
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
		if environment[key] != "" {
			return true
		}
	}
	value, ok := environment["AWS_EC2_METADATA_DISABLED"]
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

func targetOverrides(targetEnvironment map[string]string) bool {
	_, ownProfile := targetEnvironment["AWS_PROFILE"]
	_, ownDefaultProfile := targetEnvironment["AWS_DEFAULT_PROFILE"]
	return hasCredentialSource(targetEnvironment) || ownProfile || ownDefaultProfile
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
func CredentialsWithheldFor(profile *core.HarnessProfile, host SessionHost, targetEnvironment map[string]string) (CredentialsWithheld, bool) {
	return CredentialsWithheldForWithResolver(profile, host, targetEnvironment, nil)
}

func CredentialsWithheldForWithResolver(profile *core.HarnessProfile, host SessionHost, targetEnvironment map[string]string, resolver *core.CodexProviderResolver) (CredentialsWithheld, bool) {
	if !isBedrockWithResolver(profile, resolver) {
		return CredentialsWithheldNotBedrock, true
	}
	switch host {
	case SessionHostRawLocal:
		return CredentialsWithheldRawLocal, true
	case SessionHostEc2:
		return CredentialsWithheldEc2, true
	case SessionHostIsolated:
	}
	if targetOverrides(targetEnvironment) {
		return CredentialsWithheldTargetEnvironment, true
	}
	if hasCredentialSource(profile.Environment.Resolved()) {
		return CredentialsWithheldProfileEnvironment, true
	}
	return 0, false
}

// IsBedrock reports whether sessions on this profile authenticate with the
// AWS credential chain: CredentialsWithheldFor (so launch, the unused-role
// notice and the sync's decision to mint) and `mj doctor` ask it. Other code
// that reads AuthScheme for other reasons does not. A profile whose
// configuration cannot be read is unknown, and with a role it is treated as
// Bedrock (see unreadableProvider). It decides whether credentials are
// minted, never whether a configured role withdraws the ones a session
// holds.
func IsBedrock(profile *core.HarnessProfile) bool {
	return isBedrockWithResolver(profile, nil)
}

func isBedrockWithResolver(profile *core.HarnessProfile, resolver *core.CodexProviderResolver) bool {
	if _, chain := profile.AuthSchemeWithResolver(resolver).(core.AuthSchemeAwsCredentialChain); chain {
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

func ReceivesSyncedCredentials(profile *core.HarnessProfile, host SessionHost, targetEnvironment map[string]string) bool {
	_, withheld := CredentialsWithheldFor(profile, host, targetEnvironment)
	return !withheld
}

// UnusedRoleNotice is what to tell the person when a profile has a
// `[profiles.<id>.aws]` table that cannot apply to a session on this target,
// and why. The session runs without it rather than being refused.
func UnusedRoleNotice(profileID string, profile *core.HarnessProfile, host SessionHost, targetEnvironment map[string]string) (string, bool) {
	withheld, ok := CredentialsWithheldFor(profile, host, targetEnvironment)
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
	if _, withheld := CredentialsWithheldForWithResolver(profile, SessionHostFromTargetLocator(backend), targetEnvironment, resolver); withheld {
		return nil, nil
	}
	source, err := SelectedSource(profile)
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
	source := pinnedSource(profile, targetEnvironment, *stagedAwsProfile)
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
		source := pinnedSource(profile, targetEnvironment, *stagedAwsProfile)
		return &source, nil
	}
	if _, withheld := CredentialsWithheldFor(profile, host, targetEnvironment); !withheld {
		if source, err := SelectedSource(profile); err == nil {
			return &source, nil
		}
	}
	return &core.AwsCredentialSource{
		Environment: awsProfileEnvironment(profile),
		Role:        awsCloneRole(profile.AWS),
		Mints:       false,
	}, nil
}

func pinnedSource(profile *core.HarnessProfile, targetEnvironment map[string]string, pinned string) core.AwsCredentialSource {
	environment := awsProfileEnvironment(profile)
	mints := !targetOverrides(targetEnvironment) && !hasCredentialSource(environment)
	delete(environment, "AWS_DEFAULT_PROFILE")
	environment["AWS_PROFILE"] = pinned
	return core.AwsCredentialSource{
		Environment: environment,
		Role:        awsCloneRole(profile.AWS),
		Mints:       mints,
	}
}

// awsProfileEnvironment is `profile.environment.resolved().clone()`: a
// copy the source owns.
func awsProfileEnvironment(profile *core.HarnessProfile) map[string]string {
	environment := maps.Clone(profile.Environment.Resolved())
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

// SelectedSource resolves the host identity used by the AWS CLI for fresh
// staging. Callers have already decided that the profile receives synced
// credentials.
func SelectedSource(profile *core.HarnessProfile) (core.AwsCredentialSource, error) {
	environment := awsProfileEnvironment(profile)
	selected, ok := environment["AWS_PROFILE"]
	if !ok {
		selected, ok = environment["AWS_DEFAULT_PROFILE"]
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
	delete(environment, "AWS_DEFAULT_PROFILE")
	environment["AWS_PROFILE"] = selected
	return core.AwsCredentialSource{
		Environment: environment,
		Role:        awsCloneRole(profile.AWS),
		Mints:       true,
	}, nil
}

func Export(source *core.AwsCredentialSource, executor core.CommandExecutor) (core.AwsCredentials, error) {
	command := core.NewCommandSpec("aws", []string{"configure", "export-credentials", "--format", "process"}).
		WithPurpose("resolve selected AWS credentials for isolated worker")
	command.SensitiveOutput = true
	selected, ok := source.Environment["AWS_PROFILE"]
	if !ok {
		selected = "default"
	}
	command.Args = append(command.Args, "--profile", selected)
	command.Env = maps.Clone(source.Environment)
	if command.Env == nil {
		command.Env = map[string]string{}
	}
	command.Env["AWS_CLI_AUTO_PROMPT"] = "off"
	const advice = "Could not resolve AWS credentials for the isolated worker; install AWS CLI v2 and configure or renew the selected AWS profile on the controller host"
	output, err := executor.Execute(&command)
	if err != nil {
		return core.AwsCredentials{}, fmt.Errorf("%s: %w", advice, err)
	}
	// A custom credential_process can put secrets in either stream. Never
	// include CLI output in diagnostics, including on failure.
	if output.Status != 0 {
		return core.AwsCredentials{}, fmt.Errorf("%s (AWS CLI exit %d)", advice, output.Status)
	}
	credentials, err := core.AwsCredentialsFromExport(selected, output.Stdout)
	if err != nil {
		return core.AwsCredentials{}, fmt.Errorf("%s: %w", advice, err)
	}
	return credentials, nil
}

// ExportAwsProcessCredentials resolves the controller's selected AWS chain.
func ExportAwsProcessCredentials(ctx context.Context, profile *string, executor core.CommandExecutor) (core.S3Credentials, error) {
	const failure = "could not resolve AWS credentials for S3"
	switch e := executor.(type) {
	case core.ProcessExecutor:
		executor = core.NewCancellableProcessExecutor(&atomic.Bool{}).WithCancellation(ctx)
	case core.CancellableProcessExecutor:
		executor = e.WithCancellation(ctx)
	}
	if err := ctx.Err(); err != nil {
		return core.S3Credentials{}, err
	}
	cmd := core.NewCommandSpec("aws", []string{"configure", "export-credentials", "--format", "process"}).WithPurpose("resolve AWS credentials for S3")
	cmd.SensitiveOutput = true
	cmd.Env = map[string]string{"AWS_CLI_AUTO_PROMPT": "off"}
	if profile != nil {
		cmd.Args = append(cmd.Args, "--profile", *profile)
	}
	out, err := executor.Execute(&cmd)
	if err != nil {
		if ctx.Err() != nil {
			return core.S3Credentials{}, ctx.Err()
		}
		return core.S3Credentials{}, fmt.Errorf("%s", failure)
	}
	if out.Status != 0 {
		return core.S3Credentials{}, fmt.Errorf("%s (AWS CLI exit %d)", failure, out.Status)
	}
	var raw struct {
		AccessKeyID     string `json:"AccessKeyId"`
		SecretAccessKey string `json:"SecretAccessKey"`
		SessionToken    string `json:"SessionToken"`
		Expiration      string `json:"Expiration"`
	}
	if json.Unmarshal(out.Stdout, &raw) != nil || raw.AccessKeyID == "" || raw.SecretAccessKey == "" {
		return core.S3Credentials{}, fmt.Errorf("%s: invalid export", failure)
	}
	c := core.S3Credentials{AccessKeyID: raw.AccessKeyID, SecretAccessKey: raw.SecretAccessKey, SessionToken: raw.SessionToken}
	if raw.Expiration != "" {
		expiry, err := time.Parse(time.RFC3339, raw.Expiration)
		if err != nil {
			return core.S3Credentials{}, fmt.Errorf("%s: invalid expiration", failure)
		}
		c.Expiration = &expiry
	}
	return c, nil
}
