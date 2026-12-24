//go:build linux

package microvm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials/ec2rolecreds"
	"github.com/aws/aws-sdk-go-v2/feature/ec2/imds"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

const microvmIMDSDefaultEndpoint = "http://169.254.169.254"
const microvmIMDSRequestTimeout = time.Second
const microvmIMDSHopLimitHint = "the metadata service accepted the connection but never answered. From a container, the instance's metadata hop limit may be 1. Raising HttpPutResponseHopLimit to 2 with `aws ec2 modify-instance-metadata-options` fixes that for every container on the instance, so first consider whether they should all be able to use its role"

var errMicrovmIMDSNoRole error = &microvmIMDSError{text: "the instance has no IAM role attached"}

// microvmIMDSError is a metadata service failure. Its text never quotes the
// request or the answer, which name the role and can hold its credentials. The
// cause is there for the SDK, which decides from it whether to retry.
type microvmIMDSError struct {
	text string
	err  error
}

func (e *microvmIMDSError) Error() string { return e.text }
func (e *microvmIMDSError) Unwrap() error { return e.err }

// microvmIMDSFailure says what could not be read and why.
func microvmIMDSFailure(what string, err error) error {
	reason := core.HTTPSendReason(err)
	var response *smithyhttp.ResponseError
	if errors.As(err, &response) {
		reason = fmt.Sprintf("the metadata service answered HTTP %d", response.HTTPStatusCode())
	}
	return &microvmIMDSError{fmt.Sprintf("could not read %s: %s", what, reason), err}
}

type microvmInstanceRoleCredentials struct {
	client *imds.Client
	cache  *aws.CredentialsCache
}

// roleProvider preserves the SDK lifecycle while keeping credential responses
// out of diagnostics emitted by the SDK cache.
type roleProvider struct{ *ec2rolecreds.Provider }

func (p roleProvider) Retrieve(ctx context.Context) (aws.Credentials, error) {
	creds, err := p.Provider.Retrieve(ctx)
	if err != nil {
		if errors.Is(err, errMicrovmIMDSNoRole) {
			return aws.Credentials{}, errMicrovmIMDSNoRole
		}
		var api smithy.APIError
		if errors.As(err, &api) {
			return aws.Credentials{}, &microvmIMDSError{text: "the metadata service refused the instance role credentials request"}
		}
		var invalidTime *time.ParseError
		if errors.As(err, &invalidTime) {
			return aws.Credentials{}, &microvmIMDSError{text: "the instance role's credentials document has an invalid expiration"}
		}
		var syntax *json.SyntaxError
		var mistyped *json.UnmarshalTypeError
		if errors.As(err, &syntax) || errors.As(err, &mistyped) {
			return aws.Credentials{}, &microvmIMDSError{text: "the instance role's credentials document is not valid JSON of the expected form"}
		}
		var timeout interface{ Timeout() bool }
		var operation *net.OpError
		if errors.As(err, &timeout) && timeout.Timeout() && !(errors.As(err, &operation) && operation.Op == "dial") {
			return aws.Credentials{}, &microvmIMDSError{microvmIMDSHopLimitHint, err}
		}
		return aws.Credentials{}, microvmIMDSFailure("the instance role's credentials", err)
	}
	if !creds.HasKeys() || creds.Expires.IsZero() {
		return aws.Credentials{}, &microvmIMDSError{text: "the instance role's credentials document is missing fields"}
	}
	if !creds.Expires.After(time.Now()) {
		return aws.Credentials{}, &microvmIMDSError{text: "the instance role's credentials have expired"}
	}
	return creds, nil
}

// roleMetadata identifies a missing role only on the role-list request, not
// on the token or credential request. Those failures must remain visible.
type roleMetadata struct{ client *imds.Client }

func (m roleMetadata) GetMetadata(ctx context.Context, in *imds.GetMetadataInput, options ...func(*imds.Options)) (*imds.GetMetadataOutput, error) {
	out, err := m.client.GetMetadata(ctx, in, options...)
	var response *smithyhttp.ResponseError
	if in.Path == "/iam/security-credentials/" {
		if errors.As(err, &response) && response.HTTPStatusCode() == http.StatusNotFound {
			return nil, errMicrovmIMDSNoRole
		}
		if err == nil {
			data, readErr := io.ReadAll(out.Content)
			out.Content.Close()
			if readErr != nil {
				return nil, readErr
			}
			if strings.TrimSpace(string(data)) == "" {
				return nil, errMicrovmIMDSNoRole
			}
			out.Content = io.NopCloser(bytes.NewReader(data))
		}
	}
	return out, err
}
func microvmNewInstanceRoleCredentials(endpoint *url.URL) *microvmInstanceRoleCredentials {
	transport := &http.Transport{Proxy: nil, DialContext: (&net.Dialer{Timeout: microvmIMDSRequestTimeout}).DialContext}
	client := &http.Client{Transport: transport, Timeout: 2 * microvmIMDSRequestTimeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	metadata := imds.New(imds.Options{Endpoint: endpoint.String(), HTTPClient: client, EnableFallback: aws.FalseTernary})
	provider := ec2rolecreds.New(func(o *ec2rolecreds.Options) { o.Client = roleMetadata{client: metadata} })
	return &microvmInstanceRoleCredentials{client: metadata, cache: aws.NewCredentialsCache(roleProvider{Provider: provider})}
}
func microvmInstanceRoleCredentialsFromEnv() (*microvmInstanceRoleCredentials, error) {
	if strings.EqualFold(strings.TrimSpace(os.Getenv("AWS_EC2_METADATA_DISABLED")), "true") {
		return nil, nil
	}
	endpoint := microvmIMDSDefaultEndpoint
	if value := strings.TrimSpace(os.Getenv("AWS_EC2_METADATA_SERVICE_ENDPOINT")); value != "" {
		endpoint = value
	}
	parsed, err := microvmParseAbsoluteURL(endpoint)
	if err != nil {
		return nil, fmt.Errorf("invalid AWS_EC2_METADATA_SERVICE_ENDPOINT: %w", err)
	}
	return microvmNewInstanceRoleCredentials(parsed), nil
}

// microvmParseAbsoluteURL does not return url.Parse's error, because that
// quotes the text, which can hold a password.
func microvmParseAbsoluteURL(text string) (*url.URL, error) {
	parsed, err := url.Parse(text)
	if err != nil {
		return nil, errors.New("not a valid URL")
	}
	if parsed.Scheme == "" {
		return nil, errors.New("relative URL without a base")
	}
	if (parsed.Scheme == "http" || parsed.Scheme == "https") && parsed.Host == "" {
		return nil, errors.New("empty host")
	}
	if parsed.Path == "" && parsed.Opaque == "" && parsed.Host != "" {
		parsed.Path = "/"
	}
	return parsed, nil
}
func (p *microvmInstanceRoleCredentials) region() (string, error) {
	result, err := p.client.GetMetadata(context.Background(), &imds.GetMetadataInput{Path: "placement/region"})
	if err != nil {
		return "", microvmIMDSFailure("the instance's region", err)
	}
	defer result.Content.Close()
	body, err := io.ReadAll(result.Content)
	if err != nil {
		return "", microvmIMDSFailure("the instance's region", err)
	}
	region := strings.TrimSpace(string(body))
	if region == "" {
		return "", errors.New("the metadata service returned an empty region")
	}
	return region, nil
}
