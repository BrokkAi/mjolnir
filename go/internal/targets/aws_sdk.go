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
	"strings"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/aws-sdk-go-v2/service/sts/types"
	"github.com/aws/smithy-go"
)

// LoadAWSConfig loads the host credential chain, optionally selecting a profile and region.
func LoadAWSConfig(ctx context.Context, profile *string, region string) (aws.Config, error) {
	var options []func(*config.LoadOptions) error
	if profile != nil {
		options = append(options, config.WithSharedConfigProfile(*profile))
	}
	if region != "" {
		options = append(options, config.WithRegion(region))
	}
	return config.LoadDefaultConfig(ctx, options...)
}

const AWSHelperArg = "--internal-aws-credentials"

type awsHelperRequest struct {
	Profile     *string             `json:"profile,omitempty"`
	Role        *core.AwsRoleConfig `json:"role,omitempty"`
	SessionName string              `json:"session_name,omitempty"`
	Identity    bool                `json:"identity,omitempty"`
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
	cfg, err := LoadAWSConfig(ctx, request.Profile, "")
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "could not load AWS configuration")
		return 1
	}
	if cfg.Region == "" {
		// STS uses the global endpoint by default when no region is configured.
		cfg.Region = "us-east-1"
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
	return executor.ExecuteWithStdin(&cmd, bytes.NewReader(data))
}

// ProbeAWSIdentity checks a harness environment without exposing helper diagnostics.
func ProbeAWSIdentity(environment map[string]string, executor core.CommandExecutor) error {
	out, err := runAWSHelper(awsHelperRequest{Identity: true}, environment, executor)
	if err != nil || out.Status != 0 {
		return errors.New("could not verify AWS identity")
	}
	return nil
}
