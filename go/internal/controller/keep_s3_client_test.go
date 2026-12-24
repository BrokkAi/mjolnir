package controller

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/credentials/endpointcreds"
	"github.com/aws/aws-sdk-go-v2/service/sso"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

func testS3Client(endpoint string) s3Client {
	return s3Client{Region: "us-east-1", Endpoint: endpoint, ExpectedOwner: "123", config: aws.Config{Credentials: aws.NewCredentialsCache(credentials.NewStaticCredentialsProvider("access", "secret", "token"))}}
}
func TestKeepS3SDKPresignedURLsUseOnlyURLAndBoundExpiry(t *testing.T) {
	c := testS3Client("https://example.test")
	expires := time.Now().Add(90 * time.Second)
	c.config.Credentials = aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
		return aws.Credentials{AccessKeyID: "access", SecretAccessKey: "secret", SessionToken: "token", CanExpire: true, Expires: expires}, nil
	})
	for _, sign := range []func() (string, error){func() (string, error) { return c.PresignGetObject(t.Context(), "bucket", "a b", time.Hour) }, func() (string, error) { return c.PresignPutObject(t.Context(), "bucket", "a b", time.Hour) }, func() (string, error) { return c.PresignUploadPart(t.Context(), "bucket", "a b", "id+", 2, time.Hour) }} {
		raw, err := sign()
		if err != nil {
			t.Fatal(err)
		}
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		q := u.Query()
		signedAt, dateErr := time.Parse("20060102T150405Z", q.Get("X-Amz-Date"))
		seconds, secondsErr := strconv.Atoi(q.Get("X-Amz-Expires"))
		if dateErr != nil || secondsErr != nil || seconds < 1 || signedAt.Add(time.Duration(seconds)*time.Second).After(expires.Add(-30*time.Second)) || q.Get("X-Amz-SignedHeaders") != "host" || q.Get("X-Amz-Security-Token") != "token" || q.Get("x-amz-expected-bucket-owner") != "123" {
			t.Fatalf("unexpected presign parameters: %v", q)
		}
	}
	c.config.Credentials = aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
		return aws.Credentials{AccessKeyID: "access", SecretAccessKey: "secret", CanExpire: true, Expires: time.Now().Add(30 * time.Second)}, nil
	})
	c.presigner = nil
	if _, err := c.PresignGetObject(t.Context(), "bucket", "key", time.Minute); err == nil {
		t.Fatal("accepted credentials expiring too soon")
	}
}
func TestKeepS3SDKPaginationAndErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Amz-Expected-Bucket-Owner") != "123" || !strings.Contains(r.Header.Get("Authorization"), "Credential=access/") {
			t.Error("missing authenticated owner")
		}
		switch {
		case r.URL.Query().Get("list-type") == "2":
			if r.URL.Query().Get("continuation-token") == "" {
				_, _ = io.WriteString(w, `<ListBucketResult><IsTruncated>true</IsTruncated><NextContinuationToken>a+b</NextContinuationToken><Contents><Key>one</Key></Contents></ListBucketResult>`)
			} else {
				_, _ = io.WriteString(w, `<ListBucketResult><Contents><Key>two</Key></Contents></ListBucketResult>`)
			}
		default:
			w.WriteHeader(http.StatusForbidden)
			_, _ = fmt.Fprint(w, `<Error><Code>AccessDenied</Code><Message>secret?X-Amz-Signature=token</Message></Error>`)
		}
	}))
	defer srv.Close()
	c := testS3Client(srv.URL)
	keys, err := c.ListObjectsV2(t.Context(), "bucket", "prefix")
	if err != nil || strings.Join(keys, ",") != "one,two" {
		t.Fatalf("%v %v", keys, err)
	}
	err = c.HeadBucket(t.Context(), "bucket")
	if err == nil || strings.Contains(err.Error(), "secret") {
		t.Fatalf("unsafe error: %v", err)
	}
}

// SDK S3 v1.119.0 drops earlier entries when versions and delete markers interleave.
func TestKeepS3SDKDeletesVersionsAndMarkers(t *testing.T) {
	var deleted string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Query().Has("versions"):
			if r.URL.Query().Get("key-marker") == "" {
				_, _ = io.WriteString(w, `<ListVersionsResult><IsTruncated>true</IsTruncated><NextKeyMarker>a</NextKeyMarker><NextVersionIdMarker>v1</NextVersionIdMarker><Version><Key>a</Key><VersionId>v1</VersionId></Version><DeleteMarker><Key>a</Key><VersionId>d1</VersionId></DeleteMarker><Version><Key>b</Key><VersionId>v2</VersionId></Version><DeleteMarker><Key>b</Key><VersionId>d2</VersionId></DeleteMarker></ListVersionsResult>`)
			} else {
				if r.URL.Query().Get("version-id-marker") != "v1" {
					t.Error("lost version marker")
				}
				_, _ = io.WriteString(w, `<ListVersionsResult><DeleteMarker><Key>c</Key><VersionId>d3</VersionId></DeleteMarker></ListVersionsResult>`)
			}
		case r.URL.Query().Has("delete"):
			b, _ := io.ReadAll(r.Body)
			deleted = string(b)
			_, _ = io.WriteString(w, `<DeleteResult/>`)
		default:
			t.Error("unexpected operation")
		}
	}))
	defer srv.Close()
	c := testS3Client(srv.URL)
	versions, err := c.ListObjectVersions(t.Context(), "bucket", "a")
	if err != nil || len(versions) != 5 {
		t.Fatalf("%v %v", versions, err)
	}
	if err := c.DeleteObjectVersions(t.Context(), "bucket", versions); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(deleted, "<VersionId>v1</VersionId>") || !strings.Contains(deleted, "<VersionId>v2</VersionId>") || !strings.Contains(deleted, "<VersionId>d1</VersionId>") || !strings.Contains(deleted, "<VersionId>d2</VersionId>") || !strings.Contains(deleted, "<VersionId>d3</VersionId>") {
		t.Fatal(deleted)
	}
}

func TestKeepS3SDKPresignRegionalEndpoints(t *testing.T) {
	for _, tc := range []struct{ region, bucket, host, path string }{
		{"eu-west-1", "ordinary-bucket", "ordinary-bucket.s3.eu-west-1.amazonaws.com", "/a%20b"},
		{"eu-west-1", "dotted.bucket", "s3.eu-west-1.amazonaws.com", "/dotted.bucket/a%20b"},
		{"cn-north-1", "ordinary-bucket", "ordinary-bucket.s3.cn-north-1.amazonaws.com.cn", "/a%20b"},
		{"cn-north-1", "dotted.bucket", "s3.cn-north-1.amazonaws.com.cn", "/dotted.bucket/a%20b"},
	} {
		t.Run(tc.region+"/"+tc.bucket, func(t *testing.T) {
			c := testS3Client("")
			c.Region = tc.region
			raw, err := c.PresignGetObject(t.Context(), tc.bucket, "a b", time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			u, err := url.Parse(raw)
			if err != nil {
				t.Fatal(err)
			}
			if u.Host != tc.host || u.EscapedPath() != tc.path || u.Query().Get("x-amz-expected-bucket-owner") != "123" {
				t.Fatalf("unexpected URL %s", raw)
			}
		})
	}
}

func TestKeepS3SDKPresignPinsCredentialsPerBatch(t *testing.T) {
	calls := 0
	provider := aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
		calls++
		return aws.Credentials{AccessKeyID: "access", SecretAccessKey: "secret", SessionToken: fmt.Sprint(calls), CanExpire: true, Expires: time.Now().Add(time.Hour)}, nil
	})
	cache := aws.NewCredentialsCache(provider)
	batch := testS3Client("https://example.test")
	batch.config.Credentials = cache
	for range 2 {
		raw, err := batch.PresignPutObject(t.Context(), "bucket", "key", time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		u, _ := url.Parse(raw)
		if u.Query().Get("X-Amz-Security-Token") != "1" {
			t.Fatal("batch did not retain its credentials")
		}
	}
	if calls != 1 {
		t.Fatalf("retrieved credentials %d times", calls)
	}
	cache.Invalidate()
	next := testS3Client("https://example.test")
	next.config.Credentials = cache
	raw, err := next.PresignPutObject(t.Context(), "bucket", "key", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(raw)
	if calls != 2 || u.Query().Get("X-Amz-Security-Token") != "2" {
		t.Fatal("next batch did not refresh credentials")
	}
}

func TestKeepS3ClientFormattingRedactsCredentials(t *testing.T) {
	c := testS3Client("https://example.test")
	if _, err := c.PresignGetObject(t.Context(), "bucket", "key", time.Minute); err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{fmt.Sprintf("%v", c), fmt.Sprintf("%+v", c), fmt.Sprintf("%#v", c), c.LogValue().String()} {
		if strings.Contains(text, "access") || strings.Contains(text, "secret") || strings.Contains(text, "token") {
			t.Fatalf("credentials exposed: %s", text)
		}
	}
}

func TestKeepS3SDKRetainsTransportAndRejectsRedirects(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirected" {
			t.Error("followed signed request redirect")
		}
		http.Redirect(w, r, "/redirected", http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	c := testS3Client(srv.URL)
	c.config.HTTPClient = awshttp.NewBuildableClient().WithTransportOptions(func(tr *http.Transport) {
		tr.TLSClientConfig = srv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	})
	err := c.HeadBucket(t.Context(), "bucket")
	if failure, ok := err.(*s3Error); !ok || failure.Status != http.StatusTemporaryRedirect {
		t.Fatalf("expected 307 from trusted endpoint, got %v", err)
	}
}

func TestKeepS3SDKPresignRefreshesExpiringCachedCredentials(t *testing.T) {
	calls := 0
	cache := aws.NewCredentialsCache(aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
		calls++
		expires := time.Now().Add(time.Hour)
		if calls == 1 {
			expires = time.Now().Add(90 * time.Second)
		}
		return aws.Credentials{AccessKeyID: "access", SecretAccessKey: "secret", SessionToken: fmt.Sprint(calls), CanExpire: true, Expires: expires}, nil
	}))
	if _, err := cache.Retrieve(t.Context()); err != nil {
		t.Fatal(err)
	}
	c := testS3Client("https://example.test")
	c.config.Credentials = cache
	for range 2 {
		raw, err := c.PresignPutObject(t.Context(), "bucket", "key", 10*time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		if u.Query().Get("X-Amz-Security-Token") != "2" || u.Query().Get("X-Amz-Expires") != "600" {
			t.Fatalf("wrong batch credentials or expiry: %v", u.Query())
		}
	}
	if calls != 2 {
		t.Fatalf("got %d provider calls, want one refresh", calls)
	}
	// A healthy cached credential is retained in the next batch.
	next := testS3Client("https://example.test")
	next.config.Credentials = cache
	if _, err := next.PresignGetObject(t.Context(), "bucket", "key", time.Minute); err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("refreshed healthy credentials: %d provider calls", calls)
	}
}

func TestKeepS3SDKPresignRenewalFailsSafely(t *testing.T) {
	for _, tc := range []struct {
		name string
		fail bool
	}{{"provider_error", true}, {"short_lifetime", false}} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			cache := aws.NewCredentialsCache(aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
				calls++
				if calls > 1 && tc.fail {
					return aws.Credentials{}, fmt.Errorf("secret-provider-error")
				}
				expires := time.Now().Add(90 * time.Second)
				if calls > 1 {
					expires = time.Now().Add(20 * time.Second)
				}
				return aws.Credentials{AccessKeyID: "access", SecretAccessKey: "secret", CanExpire: true, Expires: expires}, nil
			}))
			if _, err := cache.Retrieve(t.Context()); err != nil {
				t.Fatal(err)
			}
			c := testS3Client("https://example.test")
			c.config.Credentials = cache
			_, err := c.PresignGetObject(t.Context(), "bucket", "key", time.Minute)
			if err == nil || strings.Contains(fmt.Sprintf("%+v", err), "secret") {
				t.Fatalf("expected redacted error, got %v", err)
			}
			if calls != 2 {
				t.Fatalf("got %d provider calls, want exactly one renewal", calls)
			}
		})
	}
}

// ssoNotFoundCredentials exercises an actual SSO operation nested inside S3 signing.
func ssoNotFoundCredentials(t *testing.T) aws.CredentialsProvider {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Amz-Bucket-Region", "eu-central-1")
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"__type":"ResourceNotFoundException","message":"private provider detail"}`)
	}))
	t.Cleanup(srv.Close)
	client := sso.NewFromConfig(aws.Config{Region: "us-east-1", HTTPClient: srv.Client()}, func(o *sso.Options) { o.BaseEndpoint = aws.String(srv.URL) })
	return aws.CredentialsProviderFunc(func(ctx context.Context) (aws.Credentials, error) {
		_, err := client.GetRoleCredentials(ctx, &sso.GetRoleCredentialsInput{AccessToken: aws.String("token"), AccountId: aws.String("account"), RoleName: aws.String("role")})
		var response *smithyhttp.ResponseError
		if !errors.As(err, &response) || response.HTTPStatusCode() != http.StatusNotFound {
			t.Errorf("SSO fixture did not return HTTP 404: %v", err)
		}
		return aws.Credentials{}, err
	})
}

type keepS3CredentialFailureCase struct {
	name     string
	provider func(*testing.T) aws.CredentialsProvider
}

func keepS3CredentialFailureCases() []keepS3CredentialFailureCase {
	return []keepS3CredentialFailureCase{
		{"nested_sso_404", ssoNotFoundCredentials},
		{"bare_provider_not_found", func(*testing.T) aws.CredentialsProvider {
			return aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
				return aws.Credentials{}, &smithy.GenericAPIError{Code: "NotFound", Message: "private"}
			})
		}},
		// This client's failure has the SDK type that a failed S3 connection has.
		{"credential_endpoint_refused", func(*testing.T) aws.CredentialsProvider {
			return endpointcreds.New("http://127.0.0.1:1/private?token=private", func(o *endpointcreds.Options) { o.Retryer = aws.NopRetryer{} })
		}},
	}
}

func TestKeepS3SDKCredentialErrorsAreNotS3Responses(t *testing.T) {
	for _, tc := range keepS3CredentialFailureCases() {
		t.Run(tc.name, func(t *testing.T) {
			c := testS3Client("https://example.test")
			c.config.Credentials = tc.provider(t)
			err := c.HeadBucket(t.Context(), "bucket")
			if err == nil || isMissingKeepS3Bucket(err) || isAccessDeniedKeepS3(err) || err.Error() != "S3 request failed without an S3 answer (cause withheld)" {
				t.Fatalf("provider error classified as S3: %v", err)
			}
			region, err := c.ResolveBucketRegion(t.Context(), "bucket")
			if err == nil || region != "" {
				t.Fatalf("provider response supplied bucket region %q: %v", region, err)
			}
		})
	}
}

func TestKeepS3SDKDirectMissingBucketCode(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `<Error><Code>NoSuchBucket</Code><Message>private</Message></Error>`)
	}))
	defer srv.Close()
	c := testS3Client(srv.URL)
	_, err := c.ListMultipartUploads(t.Context(), "bucket", "prefix")
	var s3Err *s3Error
	if !errors.As(err, &s3Err) || s3Err.Status != http.StatusNotFound || s3Err.Code != "NoSuchBucket" || strings.Contains(err.Error(), "private") {
		t.Fatalf("direct S3 error: %v", err)
	}
}

func TestKeepS3SDKDirectBucketRegionAndMissingBucket(t *testing.T) {
	for _, tc := range []struct {
		status  int
		region  string
		want    string
		missing bool
	}{
		{http.StatusMovedPermanently, "eu-central-1", "eu-central-1", false},
		{http.StatusForbidden, "eu-west-1", "eu-west-1", false},
		{http.StatusOK, "", "us-east-1", false},
		{http.StatusNotFound, "eu-central-1", "", true},
	} {
		t.Run(fmt.Sprint(tc.status), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("X-Amz-Bucket-Region", tc.region)
				w.WriteHeader(tc.status)
			}))
			defer srv.Close()
			c := testS3Client(srv.URL)
			region, err := c.ResolveBucketRegion(t.Context(), "bucket")
			if region != tc.want || isMissingKeepS3Bucket(err) != tc.missing || (!tc.missing && err != nil) {
				t.Fatalf("region %q err %v", region, err)
			}
		})
	}
}

type keepS3InvalidatingProvider struct{ calls int }

func (p *keepS3InvalidatingProvider) Invalidate() { p.calls++ }
func (p *keepS3InvalidatingProvider) Retrieve(context.Context) (aws.Credentials, error) {
	expires := time.Now().Add(90 * time.Second)
	if p.calls > 0 {
		expires = time.Now().Add(time.Hour)
	}
	return aws.Credentials{AccessKeyID: "access", SecretAccessKey: "secret", SessionToken: fmt.Sprint(p.calls), CanExpire: true, Expires: expires}, nil
}
func TestKeepS3SDKPresignRefreshesInvalidatingProvider(t *testing.T) {
	provider := new(keepS3InvalidatingProvider)
	c := testS3Client("https://example.test")
	c.config.Credentials = provider
	for range 2 {
		raw, err := c.PresignPutObject(t.Context(), "bucket", "key", time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		u, err := url.Parse(raw)
		if err != nil || u.Query().Get("X-Amz-Security-Token") != "1" {
			t.Fatalf("invalid token %v %v", u, err)
		}
	}
	if provider.calls != 1 {
		t.Fatalf("invalidations %d", provider.calls)
	}
}

func TestKeepS3SDKRejectsEmptyControlResponses(t *testing.T) {
	tests := []struct {
		name string
		root string
		call func(*s3Client) error
	}{
		{"DeleteObjects", "<DeleteResult/>", func(c *s3Client) error { return c.DeleteObjects(t.Context(), "bucket", []string{"key"}) }},
		{"ListObjectVersions", "<ListVersionsResult/>", func(c *s3Client) error { _, err := c.ListObjectVersions(t.Context(), "bucket", "prefix"); return err }},
		{"ListObjectsV2", "<ListBucketResult/>", func(c *s3Client) error { _, err := c.ListObjectsV2(t.Context(), "bucket", "prefix"); return err }},
		{"ListMultipartUploads", "<ListMultipartUploadsResult/>", func(c *s3Client) error { _, err := c.ListMultipartUploads(t.Context(), "bucket", "prefix"); return err }},
		{"GetBucketVersioning", "<VersioningConfiguration/>", func(c *s3Client) error { _, err := c.GetBucketVersioning(t.Context(), "bucket"); return err }},
		{"CompleteMultipartUpload", "<CompleteMultipartUploadResult/>", func(c *s3Client) error {
			return c.CompleteMultipartUpload(t.Context(), "bucket", "key", "upload", []s3CompletedPart{{PartNumber: 1, ETag: `"etag"`}})
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			for _, body := range []struct {
				name, value              string
				unknownLength, wantError bool
			}{
				{"empty", "", false, true},
				{"unknown_length_whitespace", " \n\t", true, true},
				{"declaration_only", `<?xml version="1.0"?>`, false, true},
				{"wrong_root", "<Other/>", false, true},
				{"valid_empty_root", tc.root, false, false},
				{"namespaced_result", strings.Replace(tc.root, "/>", ` xmlns="http://s3.amazonaws.com/doc/2006-03-01/"/>`, 1), true, false},
			} {
				t.Run(body.name, func(t *testing.T) {
					srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
						w.Header().Set("Content-Type", "application/xml")
						if body.unknownLength {
							w.(http.Flusher).Flush()
						}
						_, _ = io.WriteString(w, body.value)
					}))
					defer srv.Close()
					c := testS3Client(srv.URL)
					err := tc.call(&c)
					if (err != nil) != body.wantError {
						t.Errorf("want error %t, got %v", body.wantError, err)
					}
				})
			}
		})
	}
}

// keepS3TestBody replaces EOF with the error from fail, and counts closes.
type keepS3TestBody struct {
	io.Reader
	fail   func() error
	closed *int
}

func (b keepS3TestBody) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p)
	if err == io.EOF && b.fail != nil {
		err = b.fail()
	}
	return n, err
}

func (b keepS3TestBody) Close() error { *b.closed++; return nil }

// Hard-won: #2422: a failed read of a result was reported as an invalid document, so the SDK did not retry it.
func TestKeepS3SDKKeepsResultReadErrors(t *testing.T) {
	reset := &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET}
	for _, prefix := range []string{"", "<Delete", "<DeleteResult>"} {
		for _, tc := range []struct {
			name               string
			cause              error
			failures, attempts int
			want               error
		}{
			{"reset once", reset, 1, 2, nil},
			{"reset always", reset, 3, 3, syscall.ECONNRESET},
			{"truncated", io.ErrUnexpectedEOF, 3, 1, io.ErrUnexpectedEOF},
			{"cancelled", net.ErrClosed, 3, 1, context.Canceled},
		} {
			t.Run(fmt.Sprintf("%s after %q", tc.name, prefix), func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				closed := make([]int, 3)
				attempts := 0
				c := testS3Client("http://s3.test")
				c.config.HTTPClient = &http.Client{Transport: ec2FixtureTransport(func(r *http.Request) (*http.Response, error) {
					body := keepS3TestBody{Reader: strings.NewReader("<DeleteResult/>"), closed: &closed[attempts]}
					if attempts < tc.failures {
						body.Reader = strings.NewReader(prefix)
						body.fail = func() error {
							if errors.Is(tc.want, context.Canceled) {
								cancel()
							}
							return tc.cause
						}
					}
					attempts++
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: body, ContentLength: -1, Request: r}, nil
				})}
				err := c.DeleteObjects(ctx, "bucket", []string{"key"})
				if !errors.Is(err, tc.want) || errors.Is(err, errInvalidS3Result) || attempts != tc.attempts {
					t.Fatalf("%d attempts, error %v", attempts, err)
				}
				for i := range attempts {
					if closed[i] == 0 {
						t.Errorf("response body %d was not closed", i+1)
					}
				}
			})
		}
	}
}

// keepS3GatedRequestBody holds the transport's last look at the request body
// until the caller reads the response. By then smithy has closed the body.
type keepS3GatedRequestBody struct {
	io.ReadCloser
	reading <-chan struct{}
}

func (b keepS3GatedRequestBody) WriteTo(w io.Writer) (int64, error) {
	<-b.reading
	return io.Copy(w, b.ReadCloser)
}

type keepS3SignalBody struct {
	io.ReadCloser
	signal func()
}

func (b keepS3SignalBody) Read(p []byte) (int, error) {
	b.signal()
	return b.ReadCloser.Read(p)
}

// Hard-won: #2422: an answer that began before net/http finished with the request body closed its own connection (smithy-go before v1.31.2).
func TestKeepS3SDKEarlyResponseKeepsItsConnection(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.(http.Flusher).Flush()
		_, _ = io.WriteString(w, "<DeleteResult/>")
	}))
	defer srv.Close()
	wrote := make(chan error, 3)
	c := testS3Client(srv.URL)
	c.config.HTTPClient = &http.Client{Transport: ec2FixtureTransport(func(r *http.Request) (*http.Response, error) {
		reading := make(chan struct{})
		signal := sync.OnceFunc(func() { close(reading) })
		r = r.WithContext(httptrace.WithClientTrace(r.Context(), &httptrace.ClientTrace{
			WroteRequest: func(info httptrace.WroteRequestInfo) { wrote <- info.Err },
		}))
		r.Body = keepS3GatedRequestBody{r.Body, reading}
		resp, err := http.DefaultTransport.RoundTrip(r)
		if err != nil {
			signal()
			return nil, err
		}
		resp.Body = keepS3SignalBody{resp.Body, signal}
		return resp, nil
	})}
	if err := c.DeleteObjects(t.Context(), "bucket", []string{"key"}); err != nil {
		t.Error(err)
	}
	if err := <-wrote; err != nil {
		t.Errorf("the transport failed a request that the server answered: %v", err)
	}
}

// Hard-won: #2445: a request that S3 never answered was reported as "HTTP 0, code " without the cause.
func TestKeepS3SDKNamesTransportFailures(t *testing.T) {
	const refused = "127.0.0.1:1"
	var errno syscall.Errno
	if _, err := net.Dial("tcp", refused); !errors.As(err, &errno) {
		t.Fatalf("dial %s: %v", refused, err)
	}
	dns, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer dns.Close()
	go func() {
		query := make([]byte, 1500)
		for {
			n, from, err := dns.ReadFrom(query)
			if err != nil {
				return
			}
			query[2] |= 0x80 // response
			query[3] = 0x83  // recursion available, NXDOMAIN
			_, _ = dns.WriteTo(query[:n], from)
		}
	}()
	resolver := &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return new(net.Dialer).DialContext(ctx, "udp", dns.LocalAddr().String())
	}}
	secure := httptest.NewUnstartedServer(http.NotFoundHandler())
	secure.Config.ErrorLog = log.New(io.Discard, "", 0)
	secure.TLS = &tls.Config{MinVersion: tls.VersionTLS13}
	secure.StartTLS()
	defer secure.Close()
	trusted := x509.NewCertPool()
	trusted.AddCert(secure.Certificate())
	overTLS := func(config *tls.Config) *http.Transport {
		return &http.Transport{TLSClientConfig: config, DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return new(net.Dialer).DialContext(ctx, network, secure.Listener.Addr().String())
		}}
	}
	slow := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	defer slow.Close()
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", "http://private%zz/?X-Amz-Signature=private")
		w.WriteHeader(http.StatusTemporaryRedirect)
	}))
	defer redirect.Close()
	const withheld = "HTTP client error (details withheld)"
	for _, tc := range []struct {
		name, endpoint string
		transport      *http.Transport
		attempts       int
		want           string
		deadline       bool
	}{
		{"refused", "http://" + refused, &http.Transport{}, 3, refused + ": " + errno.Error(), false},
		{"DNS", "http://private.test.", &http.Transport{DialContext: (&net.Dialer{Resolver: resolver}).DialContext}, 1, "DNS lookup failed: no such host", false},
		{"certificate authority", "https://example.com", overTLS(&tls.Config{RootCAs: x509.NewCertPool()}), 3, "TLS certificate signed by an unknown authority", false},
		{"certificate host", "https://private.test", overTLS(&tls.Config{RootCAs: trusted}), 3, "TLS certificate is not valid for the host name", false},
		{"TLS alert", "https://private.test", overTLS(&tls.Config{RootCAs: trusted, MaxVersion: tls.VersionTLS12}), 3, "the server sent a TLS alert", false},
		{"proxy refused", "https://private.test", &http.Transport{Proxy: http.ProxyURL(&url.URL{Scheme: "http", User: url.UserPassword("user", "private"), Host: refused})}, 3, "proxy " + refused + ": " + errno.Error(), false},
		{"proxy address", "https://private.test", &http.Transport{Proxy: func(*http.Request) (*url.URL, error) {
			// The text net/http gives for an HTTPS_PROXY it cannot parse.
			return nil, fmt.Errorf("invalid proxy address %q", "http://user:private@proxy:port")
		}}, 3, withheld, false},
		{"redirect", redirect.URL, &http.Transport{}, 3, withheld, false},
		{"timeout", slow.URL, &http.Transport{ResponseHeaderTimeout: 20 * time.Millisecond}, 3, "timed out", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			defer tc.transport.CloseIdleConnections()
			attempts := 0
			c := testS3Client(tc.endpoint)
			c.config.Retryer = func() aws.Retryer {
				return retry.AddWithMaxBackoffDelay(retry.NewStandard(), time.Millisecond)
			}
			c.config.HTTPClient = &http.Client{Transport: ec2FixtureTransport(func(r *http.Request) (*http.Response, error) {
				attempts++
				return tc.transport.RoundTrip(r)
			})}
			err := c.HeadBucket(t.Context(), "private")
			if err == nil || err.Error() != "S3 request failed: "+tc.want || attempts != tc.attempts {
				t.Fatalf("%d attempts, error %v", attempts, err)
			}
			if errors.Is(err, context.DeadlineExceeded) != tc.deadline {
				t.Errorf("deadline exceeded: %t", !tc.deadline)
			}
			var sent *url.Error
			if text := fmt.Sprintf("%v %+v %#v", err, err, err); errors.As(err, &sent) || strings.Contains(text, "private") {
				t.Errorf("private detail kept: %s", text)
			}
		})
	}
}

func TestKeepS3SDKPreservesEmbeddedError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `<Error><Code>AccessDenied</Code></Error>`)
	}))
	defer srv.Close()
	c := testS3Client(srv.URL)
	err := c.CompleteMultipartUpload(t.Context(), "bucket", "key", "upload", []s3CompletedPart{{PartNumber: 1, ETag: `"etag"`}})
	var failure *s3Error
	if !errors.As(err, &failure) || failure.Code != "AccessDenied" {
		t.Fatalf("embedded S3 error lost: %v", err)
	}
}
