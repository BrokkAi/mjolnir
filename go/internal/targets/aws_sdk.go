package targets

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/aws-sdk-go-v2/service/sts/types"
	"github.com/aws/smithy-go"
)

// ErrAWSProfileMFA identifies a profile that requires an interactive MFA token.
var ErrAWSProfileMFA = l10n.NewError("This profile requires MFA. Mjolnir cannot prompt for a code or reuse the AWS CLI role cache. Use a signed-in IAM Identity Center profile or a noninteractive credential_process")

const awsHelperMFAExit = 21

const awsDefaultSTSRegion = "us-east-1"

// LoadAWSConfig loads the host credential chain, optionally selecting a profile and region.
func LoadAWSConfig(ctx context.Context, profile *string, region string) (aws.Config, error) {
	return loadAWSServiceConfig(ctx, profile, region)
}

// LoadAWSProfileConfig resolves the profile's region, defaulting for STS when absent.
func LoadAWSProfileConfig(ctx context.Context, profile *string) (aws.Config, error) {
	return loadAWSServiceConfig(ctx, profile, "", config.WithDefaultRegion(awsDefaultSTSRegion))
}

func loadAWSServiceConfig(ctx context.Context, profile *string, region string, extra ...func(*config.LoadOptions) error) (aws.Config, error) {
	cfg, err := loadAWSConfig(ctx, profile, region, extra...)
	if err != nil {
		return cfg, err
	}
	if sources, ok := cfg.Credentials.(aws.CredentialProviderSource); ok && slices.Contains(sources.ProviderSources(), aws.CredentialSourceProcess) {
		var selected *string
		if profile != nil {
			value := *profile
			selected = &value
		}
		cfg.Credentials = &awsProcessProvider{profile: selected, region: cfg.Region, sources: slices.Clone(sources.ProviderSources()), gate: async.NewSemaphore(1)}
	}
	return cfg, nil
}

func loadAWSConfig(ctx context.Context, profile *string, region string, extra ...func(*config.LoadOptions) error) (aws.Config, error) {
	// Match the AWS CLI --cli-read-timeout default. Bound gaps in socket
	// reads even during startup recovery, without limiting a whole transfer.
	options := []func(*config.LoadOptions) error{
		config.WithHTTPClient(awshttp.NewBuildableClient().WithReadTimeout(time.Minute)),
	}
	options = append(options, extra...)
	if profile != nil {
		options = append(options, config.WithSharedConfigProfile(*profile))
	}
	if region != "" {
		options = append(options, config.WithRegion(region))
	}
	cfg, err := config.LoadDefaultConfig(ctx, options...)
	var missingTokenProvider config.AssumeRoleTokenProviderNotSetError
	if errors.As(err, &missingTokenProvider) {
		return aws.Config{}, ErrAWSProfileMFA
	}
	return cfg, err
}

// awsProcessProvider keeps credential_process output inside the private helper.
type awsProcessProvider struct {
	profile *string
	region  string
	sources []aws.CredentialSource
	gate    *async.Semaphore
	cached  atomic.Pointer[aws.Credentials]
}

func (p *awsProcessProvider) ProviderSources() []aws.CredentialSource { return p.sources }

// Invalidate does not wait for a running helper. A fresh empty value also
// prevents that helper from repopulating a cache invalidated during its run.
func (p *awsProcessProvider) Invalidate() { p.cached.Store(&aws.Credentials{}) }

func (p *awsProcessProvider) Retrieve(ctx context.Context) (aws.Credentials, error) {
	permit, err := p.gate.Acquire(ctx)
	if err != nil {
		return aws.Credentials{}, err
	}
	defer permit.Release()
	if err := ctx.Err(); err != nil {
		return aws.Credentials{}, err
	}
	cached := p.cached.Load()
	if cached != nil && cached.HasKeys() && !cached.Expired() {
		return *cached, nil
	}
	executor := core.NewCancellableProcessExecutor(new(atomic.Bool)).WithCancellation(ctx)
	out, err := runAWSHelper(awsHelperRequest{Profile: p.profile, Region: p.region, SDKCredentials: true}, nil, executor)
	if err != nil && ctx.Err() != nil {
		return aws.Credentials{}, ctx.Err()
	}
	if safe := safeAWSHelperError(err); safe != nil {
		return aws.Credentials{}, safe
	}
	if err != nil || out.Status != 0 {
		return aws.Credentials{}, errors.New("AWS credential_process failed (details withheld)")
	}
	var credentials aws.Credentials
	if json.Unmarshal(out.Stdout, &credentials) != nil || !credentials.HasKeys() || credentials.Expired() {
		return aws.Credentials{}, errors.New("AWS credential_process returned invalid credentials")
	}
	if err := ctx.Err(); err != nil {
		return aws.Credentials{}, err
	}
	p.cached.CompareAndSwap(cached, &credentials)
	return credentials, nil
}

const AWSHelperArg = "--internal-aws-credentials"

type awsHelperRequest struct {
	Profile        *string             `json:"profile,omitempty"`
	Region         string              `json:"region,omitempty"`
	SDKCredentials bool                `json:"sdk_credentials,omitempty"`
	Role           *core.AwsRoleConfig `json:"role,omitempty"`
	SessionName    string              `json:"session_name,omitempty"`
	Identity       bool                `json:"identity,omitempty"`
}

// RunAWSHelper runs in a separate mj process so each request's environment,
// including credential_process environment, remains isolated.
func RunAWSHelper(input io.Reader, output, stderr io.Writer) int {
	var request awsHelperRequest
	if json.NewDecoder(input).Decode(&request) != nil {
		_, _ = fmt.Fprintln(stderr, "invalid AWS request")
		return 1
	}
	ctx := context.Background()
	cfg, err := loadAWSConfig(ctx, request.Profile, request.Region, config.WithDefaultRegion(awsDefaultSTSRegion))
	if errors.Is(err, ErrAWSProfileMFA) {
		return awsHelperMFAExit
	}
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "could not load AWS configuration")
		return 1
	}
	if request.Identity {
		_, err = sts.NewFromConfig(cfg).GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
		if err != nil {
			_, _ = fmt.Fprintln(stderr, safeAWSError(err))
			return 1
		}
		return 0
	}
	if request.Role != nil {
		role := request.Role
		in := &sts.AssumeRoleInput{RoleArn: aws.String(role.RoleARN), RoleSessionName: aws.String(request.SessionName)}
		if policy, ok := role.EffectiveSessionPolicy(); ok {
			in.Policy = aws.String(policy)
		}
		for _, arn := range role.SessionPolicyARNs {
			in.PolicyArns = append(in.PolicyArns, types.PolicyDescriptorType{Arn: aws.String(arn)})
		}
		if role.DurationSeconds != nil {
			in.DurationSeconds = aws.Int32(int32(*role.DurationSeconds))
		}
		if role.SourceIdentity {
			in.SourceIdentity = aws.String(request.SessionName)
		}
		result, callErr := sts.NewFromConfig(cfg).AssumeRole(ctx, in)
		if callErr != nil {
			_, _ = fmt.Fprintln(stderr, safeAWSError(callErr))
			return 1
		}
		if result.Credentials == nil {
			_, _ = fmt.Fprintln(stderr, "AWS returned no credentials")
			return 1
		}
		c := result.Credentials
		if json.NewEncoder(output).Encode(map[string]any{"Credentials": map[string]any{"AccessKeyId": c.AccessKeyId, "SecretAccessKey": c.SecretAccessKey, "SessionToken": c.SessionToken, "Expiration": c.Expiration}}) != nil {
			return 1
		}
		return 0
	}
	c, err := cfg.Credentials.Retrieve(ctx)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "could not resolve AWS credentials")
		return 1
	}
	if request.SDKCredentials {
		if json.NewEncoder(output).Encode(c) != nil {
			return 1
		}
		return 0
	}
	result := map[string]any{"Version": 1, "AccessKeyId": c.AccessKeyID, "SecretAccessKey": c.SecretAccessKey}
	if c.SessionToken != "" {
		result["SessionToken"] = c.SessionToken
	}
	if c.CanExpire {
		result["Expiration"] = c.Expires.UTC().Format(time.RFC3339Nano)
	}
	if json.NewEncoder(output).Encode(result) != nil {
		return 1
	}
	return 0
}

func safeAWSError(err error) string {
	var api smithy.APIError
	if errors.As(err, &api) {
		code := api.ErrorCode()
		if code != "" && strings.Trim(code, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789.") == "" {
			return "AWS refused request: " + code
		}
	}
	return "AWS request failed (details withheld)"
}

func runAWSHelper(request awsHelperRequest, environment map[string]string, executor core.CommandExecutor) (core.CommandOutput, error) {
	executable, err := os.Executable()
	if err != nil {
		return core.CommandOutput{}, err
	}
	data, err := json.Marshal(request)
	if err != nil {
		return core.CommandOutput{}, err
	}
	cmd := core.NewCommandSpec(executable, []string{AWSHelperArg}).WithPurpose("resolve AWS credentials")
	cmd.Env = maps.Clone(environment)
	cmd.SensitiveOutput = true
	output, err := executor.ExecuteWithStdin(&cmd, bytes.NewReader(data))
	if err == nil && output.Status == awsHelperMFAExit {
		return core.CommandOutput{}, ErrAWSProfileMFA
	}
	return output, err
}

// safeAWSHelperError preserves safe errors without exposing helper diagnostics.
func safeAWSHelperError(err error) error {
	for _, safeErr := range []error{core.ErrOperationCancelled, context.Canceled, context.DeadlineExceeded, ErrAWSProfileMFA} {
		if errors.Is(err, safeErr) {
			return safeErr
		}
	}
	return nil
}

// ProbeAWSIdentity checks the AWS environment profile gives a harness on host,
// without exposing helper diagnostics. The helper runs on this machine, so it
// gets each AWS variable the harness reads in the upper case the AWS SDK asks
// for, and none that the harness does not read.
func ProbeAWSIdentity(profile *core.HarnessProfile, host core.SshHostOs, executor core.CommandExecutor) error {
	resolved := profile.Environment.Resolved(host)
	environment := maps.Clone(resolved)
	for name := range resolved {
		upper := strings.ToUpper(name)
		if name == upper || !strings.HasPrefix(upper, "AWS_") {
			continue
		}
		delete(environment, name)
		if value, read := core.LookupEnvironmentForTarget(resolved, upper, host); read {
			environment[upper] = value
		}
	}
	out, err := runAWSHelper(awsHelperRequest{Identity: true}, environment, executor)
	if safeErr := safeAWSHelperError(err); safeErr != nil {
		return safeErr
	}
	if err != nil || out.Status != 0 {
		return errors.New("could not verify AWS identity")
	}
	return nil
}
