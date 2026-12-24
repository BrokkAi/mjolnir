//go:build linux

// Port of mj-microvm/src/mbx_proxy/s3.rs.
//
// Signed, read-only S3 GETs for the mbx proxy, with credentials from the
// host's EC2 instance role.

package microvm

import (
	"context"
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
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

const (
	// microvmMbxS3Inactivity matches mbx's default connect and response
	// inactivity deadlines.
	microvmMbxS3Inactivity = 30 * time.Second
)

type microvmMbxS3 struct {
	bucket string
	prefix string
	client *s3.Client
}

// microvmMbxS3Error is an S3 refusal: its HTTP status and the error code
// its body named, if any. Rust's ReadError::S3; every other failure is
// ReadError::Other, a plain error.
type microvmMbxS3Error struct {
	status int
	code   *string
}

func (e *microvmMbxS3Error) Error() string { return microvmMbxDiagnostic(e) }

// microvmMbxDiagnostic is ReadError::diagnostic: an S3 refusal's code (or
// its status), or the error chain.
func microvmMbxDiagnostic(err error) string {
	if refusal, ok := err.(*microvmMbxS3Error); ok {
		if refusal.code != nil {
			return *refusal.code
		}
		return fmt.Sprintf("S3 HTTP %d", refusal.status)
	}
	return err.Error()
}

// microvmMbxAccessDenied is ReadError::access_denied.
func microvmMbxAccessDenied(err error) bool {
	refusal, ok := err.(*microvmMbxS3Error)
	return ok && refusal.code != nil && *refusal.code == "AccessDenied"
}

// microvmMbxS3Connect connects to the remote with the instance role, or
// returns nil when the host has no role.
func microvmMbxS3Connect(remote MicrovmMbxRemote) (*microvmMbxS3, error) {
	provider, err := microvmInstanceRoleCredentialsFromEnv()
	if err != nil {
		return nil, err
	}
	if provider == nil {
		return nil, nil
	}
	_, err = provider.cache.Retrieve(context.Background())
	if err != nil {
		if errors.Is(err, errMicrovmIMDSNoRole) {
			return nil, nil
		}
		return nil, err
	}
	var region string
	if remote.Region != nil {
		region = *remote.Region
	} else if region, err = provider.region(); err != nil {
		return nil, err
	}
	var endpoint *url.URL
	if value := os.Getenv("MBX_REMOTE_S3_ENDPOINT"); value != "" {
		if endpoint, err = microvmParseAbsoluteURL(value); err != nil {
			return nil, fmt.Errorf("invalid MBX_REMOTE_S3_ENDPOINT: %w", err)
		}
	}
	return microvmNewMbxS3(remote, region, provider.cache, endpoint)
}

func microvmNewMbxS3(remote MicrovmMbxRemote, region string, credentials *aws.CredentialsCache, endpoint *url.URL) (*microvmMbxS3, error) {
	valid := region != ""
	for i := 0; i < len(region); i++ {
		c := region[i]
		valid = valid && (c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-')
	}
	if !valid {
		return nil, fmt.Errorf("invalid S3 region %s", microvmDebugString(region))
	}
	if endpoint != nil {
		credentialed := false
		if user := endpoint.User; user != nil {
			_, hasPassword := user.Password()
			credentialed = user.Username() != "" || hasPassword
		}
		if (endpoint.Scheme != "http" && endpoint.Scheme != "https") || endpoint.Hostname() == "" || credentialed || endpoint.RawQuery != "" || endpoint.ForceQuery || endpoint.Fragment != "" {
			return nil, errors.New("invalid S3 endpoint")
		}
	}
	client := awshttp.NewBuildableClient().
		WithDialerOptions(func(d *net.Dialer) { d.Timeout = microvmMbxS3Inactivity }).
		WithTransportOptions(func(t *http.Transport) {
			t.Proxy = nil
			t.DisableCompression = true
			t.ForceAttemptHTTP2 = false
		}).
		WithReadTimeout(microvmMbxS3Inactivity).Freeze().(*http.Client)
	// The SDK permits 307 and 308 redirects; signed requests must stay at the endpoint.
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	store := &microvmMbxS3{bucket: remote.Bucket, prefix: remote.Prefix}
	store.client = s3.New(s3.Options{Region: region, HTTPClient: core.HTTPSendClient{Client: client}, Credentials: credentials, UsePathStyle: endpoint != nil || strings.Contains(remote.Bucket, "."), BaseEndpoint: func() *string {
		if endpoint == nil {
			return nil
		}
		value := strings.TrimRight(endpoint.String(), "/")
		return &value
	}()})
	return store, nil
}

// errMicrovmMbxNoAnswer is a failed read whose cause get does not recognize.
var errMicrovmMbxNoAnswer = errors.New("read S3: failed without an S3 answer (cause withheld)")

// get reads an object; a nil response means S3 does not hold it. The
// caller closes the response body. Its errors do not hold the SDK's, which can
// quote the object URL and what a credential provider said.
func (s *microvmMbxS3) get(namespace string, route string) (*http.Response, error) {
	key := namespace + route
	if s.prefix != "" {
		key = s.prefix + "/" + namespace + route
	}
	output, err := s.client.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String(s.bucket), Key: aws.String(key)})
	if err != nil {
		// The SDK also wraps a failed send in an S3 response error, with status 0.
		var send *core.HTTPSendError
		if errors.As(err, &send) {
			return nil, errors.New("read S3: " + core.HTTPSendReason(send))
		}
		var role *microvmIMDSError
		if errors.As(err, &role) {
			return nil, errors.New("read S3: " + role.text)
		}
		var s3Error s3.ResponseError
		if !errors.As(err, &s3Error) {
			return nil, errMicrovmMbxNoAnswer
		}
		var response *smithyhttp.ResponseError
		if !errors.As(s3Error, &response) {
			return nil, errMicrovmMbxNoAnswer
		}
		var api smithy.APIError
		var code *string
		if errors.As(s3Error, &api) && api.ErrorCode() != "" && api.ErrorCode() != "UnknownError" && !(response.HTTPStatusCode() == http.StatusNotFound && api.ErrorCode() == "NotFound") {
			value := api.ErrorCode()
			code = &value
		}
		status := response.HTTPStatusCode()
		if code != nil && *code == "NoSuchKey" || status == http.StatusNotFound && code == nil {
			return nil, nil
		}
		return nil, &microvmMbxS3Error{status: status, code: code}
	}
	headers := make(http.Header)
	if output.ETag != nil {
		headers.Set("ETag", *output.ETag)
	}
	return &http.Response{StatusCode: http.StatusOK, Header: headers, Body: output.Body}, nil
}

// microvmMbxReadBody reads a response body of at most maxBytes, and closes
// it.
func microvmMbxReadBody(response *http.Response, maxBytes int) ([]byte, error) {
	defer response.Body.Close()
	var body []byte
	buffer := make([]byte, 32*1024)
	for {
		count, err := response.Body.Read(buffer)
		if count > maxBytes-len(body) {
			return nil, fmt.Errorf("S3 response exceeds %d bytes", maxBytes)
		}
		body = append(body, buffer[:count]...)
		if err == io.EOF {
			return body, nil
		}
		if err != nil {
			return nil, err
		}
	}
}
