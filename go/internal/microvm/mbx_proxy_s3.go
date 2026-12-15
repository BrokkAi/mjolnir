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
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

const (
	// microvmMbxRenewalMargin: AWS instance-profile credentials begin
	// rotating five minutes before expiry. Use the same refresh margin as
	// mbx-cache-core's S3 client.
	microvmMbxRenewalMargin = 5 * time.Minute
	// microvmMbxRenewalRetry: IMDS can return the same credentials during
	// the renewal margin. Match mbx-cache-core's renewal backoff instead of
	// fetching on each cache request.
	microvmMbxRenewalRetry = 30 * time.Second
	// microvmMbxS3Inactivity matches mbx's default connect and response
	// inactivity deadlines.
	microvmMbxS3Inactivity = 30 * time.Second
)

type microvmMbxS3 struct {
	bucket   string
	prefix   string
	client   *s3.Client
	provider *microvmInstanceRoleCredentials
	roleMu   sync.Mutex
	role     microvmMbxRole
}

type microvmMbxRole struct {
	temporary    microvmTemporaryCredentials
	refreshAfter time.Time
	lastError    *string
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
	role, err := provider.fetch()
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
			return nil, err
		}
	}
	return microvmNewMbxS3(remote, region, provider, role, endpoint)
}

func microvmNewMbxS3(remote MicrovmMbxRemote, region string, provider *microvmInstanceRoleCredentials, role microvmTemporaryCredentials, endpoint *url.URL) (*microvmMbxS3, error) {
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
	dialer := &net.Dialer{Timeout: microvmMbxS3Inactivity}
	client := &http.Client{
		Transport: &http.Transport{
			Proxy:              nil,
			DisableCompression: true,
			DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
				conn, err := dialer.DialContext(ctx, network, address)
				if err != nil {
					return nil, err
				}
				return &microvmInactivityConn{Conn: conn, idle: microvmMbxS3Inactivity}, nil
			},
		},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	store := &microvmMbxS3{bucket: remote.Bucket, prefix: remote.Prefix, provider: provider, role: microvmMbxRole{refreshAfter: role.ExpiresAt.Add(-microvmMbxRenewalMargin), temporary: role}}
	store.client = s3.New(s3.Options{Region: region, HTTPClient: client, Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
		credentials, err := store.credentials()
		if err != nil {
			return aws.Credentials{}, err
		}
		token := ""
		if credentials.SessionToken != nil {
			token = *credentials.SessionToken
		}
		return aws.Credentials{AccessKeyID: credentials.AccessKeyID, SecretAccessKey: credentials.SecretAccessKey, SessionToken: token, Source: "EC2RoleProvider"}, nil
	}), Retryer: aws.NopRetryer{}, UsePathStyle: endpoint != nil || strings.Contains(remote.Bucket, "."), BaseEndpoint: func() *string {
		if endpoint == nil {
			return nil
		}
		value := strings.TrimRight(endpoint.String(), "/")
		return &value
	}()})
	return store, nil
}

// microvmInactivityConn fails a read that waits longer than idle for data,
// as reqwest's read_timeout does.
type microvmInactivityConn struct {
	net.Conn
	idle time.Duration
}

func (c *microvmInactivityConn) Read(buffer []byte) (int, error) {
	if err := c.Conn.SetReadDeadline(time.Now().Add(c.idle)); err != nil {
		return 0, err
	}
	return c.Conn.Read(buffer)
}

func (s *microvmMbxS3) credentials() (microvmS3Credentials, error) {
	s.roleMu.Lock()
	defer s.roleMu.Unlock()
	role := &s.role
	if !role.refreshAfter.After(time.Now()) {
		fresh, err := s.provider.fetch()
		if err == nil {
			role.temporary = fresh
			role.lastError = nil
		} else {
			message := err.Error()
			if role.lastError == nil {
				fmt.Fprintf(os.Stderr, "could not refresh the EC2 instance role credentials: %s\n", message)
			}
			role.lastError = &message
		}
		role.refreshAfter = role.temporary.ExpiresAt.Add(-microvmMbxRenewalMargin)
		if retry := time.Now().Add(microvmMbxRenewalRetry); retry.After(role.refreshAfter) {
			role.refreshAfter = retry
		}
	}
	if !role.temporary.ExpiresAt.After(time.Now()) {
		suffix := ""
		if role.lastError != nil {
			suffix = ": " + *role.lastError
		}
		return microvmS3Credentials{}, fmt.Errorf("EC2 instance role credentials have expired%s", suffix)
	}
	return role.temporary.Credentials, nil
}

// get reads an object; a nil response means S3 does not hold it. The
// caller closes the response body.
func (s *microvmMbxS3) get(namespace string, route string) (*http.Response, error) {
	key := namespace + route
	if s.prefix != "" {
		key = s.prefix + "/" + namespace + route
	}
	output, err := s.client.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String(s.bucket), Key: aws.String(key)})
	if err != nil {
		var response *smithyhttp.ResponseError
		if !errors.As(err, &response) {
			return nil, fmt.Errorf("read S3: %w", err)
		}
		var api smithy.APIError
		var code *string
		if errors.As(err, &api) && api.ErrorCode() != "" && api.ErrorCode() != "UnknownError" && !(response.HTTPStatusCode() == http.StatusNotFound && api.ErrorCode() == "NotFound") {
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
