package controller

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"syscall"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	smithyxml "github.com/aws/smithy-go/encoding/xml"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

// The SDK accepts EOF before the root as an empty result. For listings,
// deletes and multipart completion that could discard durable recovery data.
// Check the envelope, then replay the document for the SDK's own decoder.
type s3ResultRoot string

func (root s3ResultRoot) apply(o *s3.Options) {
	o.Interceptors.AddBeforeDeserialization(root)
}

func (root s3ResultRoot) BeforeDeserialization(ctx context.Context, in *smithyhttp.InterceptorContext) error {
	resp := in.Response
	if resp == nil || resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return &s3ReadError{err}
	}
	start, err := smithyxml.FetchRootElement(xml.NewDecoder(bytes.NewReader(body)))
	if err != nil || start.Name.Local != string(root) {
		return errInvalidS3Result
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	return nil
}

// s3ReadError is a failure to read a result document. It keeps its cause,
// because the SDK decides from the cause whether to retry. The cause comes
// from the response body, so it holds socket addresses at most; net/http puts
// the URL only in errors from sending the request.
type s3ReadError struct{ err error }

func (e *s3ReadError) Error() string { return "read S3 response: " + e.err.Error() }
func (e *s3ReadError) Unwrap() error { return e.err }

var errInvalidS3Result = errors.New("missing or invalid S3 result document")

type s3Client struct {
	Region, Endpoint, ExpectedOwner string
	config                          aws.Config
	sdk                             *s3.Client
	presigner                       *s3.PresignClient
	signingCredentials              aws.Credentials
}

// The client holds signing credentials and must never be printed in logs.
func (s3Client) String() string         { return "s3Client{redacted}" } //l10n:ignore debug formatting
func (c s3Client) GoString() string     { return c.String() }
func (c s3Client) LogValue() slog.Value { return slog.StringValue(c.String()) }

type s3CompletedPart struct {
	PartNumber int
	ETag       string
}
type s3MultipartUpload struct{ Key, UploadID string }
type s3ObjectVersion struct {
	Key, VersionID string
	IsDeleteMarker bool
}
type s3Error struct {
	Status int
	Code   string
}

func (e *s3Error) Error() string {
	if e.Status == 0 {
		return "S3 request failed without an S3 answer (cause withheld)"
	}
	return fmt.Sprintf("S3 request failed (HTTP %d, code %s)", e.Status, e.Code)
}

// s3HTTPClient sends only this client's S3 requests; credential providers have
// clients of their own. So an s3SendError always comes from S3's connection,
// which the SDK's own error types do not show: its credential clients return
// the same smithyhttp.RequestSendError.
type s3HTTPClient struct{ *http.Client }

func (c s3HTTPClient) Do(r *http.Request) (*http.Response, error) {
	resp, err := c.Client.Do(r)
	if err != nil {
		err = &s3SendError{err}
	}
	return resp, err
}

// s3SendError carries the raw cause to the SDK, which decides from it whether
// to retry. The cause can hold the URL, so safeS3Error never returns it.
type s3SendError struct{ err error }

func (e *s3SendError) Error() string { return e.err.Error() }
func (e *s3SendError) Unwrap() error { return e.err }

// s3TransportError says why no S3 answer arrived. It keeps no error, only
// text from s3TransportReason.
type s3TransportError struct {
	reason  string
	timeout bool
}

func (e *s3TransportError) Error() string { return "S3 request failed: " + e.reason }
func (e *s3TransportError) Is(target error) bool {
	return e.timeout && target == context.DeadlineExceeded
}

// s3TransportReason builds its text from constants, operating system error
// numbers and IP addresses. It must not print any other part of err: net/http
// puts URLs, proxy passwords and response headers in its errors.
func s3TransportReason(err error) string {
	var dns *net.DNSError
	var errno syscall.Errno
	var authority x509.UnknownAuthorityError
	var host x509.HostnameError
	var invalid x509.CertificateInvalidError
	var certificate *tls.CertificateVerificationError
	var record tls.RecordHeaderError
	var timeout interface{ Timeout() bool }
	reason := "HTTP client error (details withheld)"
	switch {
	case errors.As(err, &dns) && dns.IsNotFound:
		reason = "DNS lookup failed: no such host"
	case errors.As(err, &dns) && dns.IsTimeout:
		reason = "DNS lookup timed out"
	case errors.As(err, &dns):
		reason = "DNS lookup failed"
	case errors.As(err, &errno):
		reason = errno.Error()
	case errors.As(err, &authority):
		reason = "TLS certificate signed by an unknown authority"
	case errors.As(err, &host):
		reason = "TLS certificate is not valid for the host name"
	case errors.As(err, &invalid) && invalid.Reason == x509.Expired:
		reason = "TLS certificate has expired or is not yet valid"
	case errors.As(err, &certificate):
		reason = "TLS certificate verification failed"
	case errors.Is(err, http.ErrSchemeMismatch), errors.As(err, &record):
		reason = "the server did not answer with TLS"
	case errors.As(err, &timeout) && timeout.Timeout():
		reason = "timed out"
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		reason = "the server closed the connection"
	}
	proxy := ""
	var op *net.OpError
	for cause := err; errors.As(cause, &op); cause = op.Err {
		if addr, ok := op.Addr.(*net.TCPAddr); ok {
			reason = addr.String() + ": " + reason
		}
		switch op.Op {
		case "proxyconnect":
			proxy = "proxy "
		case "remote error":
			reason = "the server sent a TLS alert"
		}
	}
	return proxy + reason
}

func safeS3Error(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	var send *s3SendError
	if errors.As(err, &send) {
		return &s3TransportError{s3TransportReason(send.err), errors.Is(send.err, context.DeadlineExceeded)}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return context.DeadlineExceeded
	}
	if errors.Is(err, errInvalidS3Result) {
		return errInvalidS3Result
	}
	var read *s3ReadError
	if errors.As(err, &read) {
		return read
	}
	e := &s3Error{}
	_, response := awsServiceResponse(err, s3.ServiceID)
	if response != nil {
		e.Status = response.HTTPStatusCode()
		var api smithy.APIError
		if errors.As(response, &api) {
			switch api.ErrorCode() {
			case "NoSuchBucket", "NotFound", "NoSuchUpload", "AccessDenied", "BucketAlreadyExists", "BucketAlreadyOwnedByYou":
				e.Code = api.ErrorCode()
			}
		}
	}
	return e
}
func (c *s3Client) client() *s3.Client {
	if c.sdk != nil {
		return c.sdk
	}
	cfg := c.config
	// The signer authenticates the original endpoint only; never follow redirects.
	// Keep the SDK transport's socket timeout and configured CA bundle.
	if buildable, ok := cfg.HTTPClient.(*awshttp.BuildableClient); ok {
		cfg.HTTPClient = buildable.Freeze()
	}
	httpClient := &http.Client{}
	if configured, ok := cfg.HTTPClient.(*http.Client); ok {
		clone := *configured
		httpClient = &clone
	}
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	cfg.HTTPClient = s3HTTPClient{httpClient}
	cfg.Region = c.Region
	cfg.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
	cfg.ResponseChecksumValidation = aws.ResponseChecksumValidationWhenRequired
	c.sdk = s3.NewFromConfig(cfg, func(o *s3.Options) {
		if c.Endpoint != "" {
			o.BaseEndpoint = aws.String(c.Endpoint)
			o.UsePathStyle = true
		}
	})
	return c.sdk
}
func (c *s3Client) owner() *string {
	if c.ExpectedOwner == "" {
		return nil
	}
	return aws.String(c.ExpectedOwner)
}
func (c *s3Client) presign(ctx context.Context, duration time.Duration, operation func(*s3.PresignClient, time.Duration) (*v4.PresignedHTTPRequest, error)) (string, error) {
	if c.presigner == nil {
		creds, err := c.config.Credentials.Retrieve(ctx)
		if err != nil {
			return "", safeS3Error(err)
		}
		// Refresh near-expiry cached credentials once before pinning the batch.
		if cache, ok := c.config.Credentials.(interface{ Invalidate() }); ok && creds.CanExpire && time.Until(creds.Expires) < 2*time.Minute {
			cache.Invalidate()
			creds, err = c.config.Credentials.Retrieve(ctx)
			if err != nil {
				return "", safeS3Error(err)
			}
		}
		pinned := *c
		pinned.sdk = nil
		pinned.config.Credentials = aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) { return creds, nil })
		c.presigner = s3.NewPresignClient(pinned.client())
		c.signingCredentials = creds
	}
	creds := c.signingCredentials

	if duration < time.Second {
		duration = time.Second
	}
	if duration > 15*time.Minute {
		duration = 15 * time.Minute
	}
	if creds.CanExpire {
		remaining := time.Until(creds.Expires) - 30*time.Second
		if remaining < time.Second {
			return "", errors.New("AWS credentials expire too soon")
		}
		if duration > remaining {
			duration = remaining.Truncate(time.Second)
		}
	}
	result, err := operation(c.presigner, duration)
	if err != nil {
		return "", safeS3Error(err)
	}
	for name := range result.SignedHeader {
		if !strings.EqualFold(name, "host") {
			return "", errors.New("S3 presigned URL requires additional headers")
		}
	}
	return result.URL, nil
}
func (c *s3Client) PresignGetObject(ctx context.Context, bucket, key string, d time.Duration) (string, error) {
	return c.presign(ctx, d, func(p *s3.PresignClient, d time.Duration) (*v4.PresignedHTTPRequest, error) {
		return p.PresignGetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(key), ExpectedBucketOwner: c.owner()}, func(o *s3.PresignOptions) { o.Expires = d })
	})
}
func (c *s3Client) PresignPutObject(ctx context.Context, bucket, key string, d time.Duration) (string, error) {
	return c.presign(ctx, d, func(p *s3.PresignClient, d time.Duration) (*v4.PresignedHTTPRequest, error) {
		return p.PresignPutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String(key), ExpectedBucketOwner: c.owner()}, func(o *s3.PresignOptions) { o.Expires = d })
	})
}
func (c *s3Client) PresignUploadPart(ctx context.Context, bucket, key, id string, part int, d time.Duration) (string, error) {
	return c.presign(ctx, d, func(p *s3.PresignClient, d time.Duration) (*v4.PresignedHTTPRequest, error) {
		return p.PresignUploadPart(ctx, &s3.UploadPartInput{Bucket: aws.String(bucket), Key: aws.String(key), UploadId: aws.String(id), PartNumber: aws.Int32(int32(part)), ExpectedBucketOwner: c.owner()}, func(o *s3.PresignOptions) { o.Expires = d })
	})
}
func (c *s3Client) HeadBucket(ctx context.Context, bucket string) error {
	_, err := c.client().HeadBucket(ctx, &s3.HeadBucketInput{Bucket: aws.String(bucket), ExpectedBucketOwner: c.owner()})
	return safeS3Error(err)
}
func (c *s3Client) ResolveBucketRegion(ctx context.Context, bucket string) (string, error) {
	out, err := c.client().HeadBucket(ctx, &s3.HeadBucketInput{Bucket: aws.String(bucket), ExpectedBucketOwner: c.owner()})
	region := ""
	status := 0
	if err == nil && out != nil {
		region = aws.ToString(out.BucketRegion)
	}
	_, response := awsServiceResponse(err, s3.ServiceID)
	if response != nil {
		status = response.HTTPStatusCode()
		region = response.Response.Header.Get("X-Amz-Bucket-Region")
	}
	region = strings.TrimSpace(region)
	if status == http.StatusNotFound {
		return "", &s3Error{Status: status, Code: "NoSuchBucket"}
	}
	valid := len(region) > 0 && len(region) <= 64
	for i, ch := range region {
		if !(ch >= 'a' && ch <= 'z' || ch >= '0' && ch <= '9' || ch == '-' && i > 0 && i < len(region)-1) {
			valid = false
		}
	}
	if valid {
		return region, nil
	}
	if err == nil && region == "" {
		return c.Region, nil
	}
	if err != nil {
		return "", safeS3Error(err)
	}
	return "", errors.New("invalid S3 bucket region")
}
func (c *s3Client) CreateBucket(ctx context.Context, bucket string) error {
	in := &s3.CreateBucketInput{Bucket: aws.String(bucket)}
	if c.Region != "us-east-1" {
		in.CreateBucketConfiguration = &types.CreateBucketConfiguration{LocationConstraint: types.BucketLocationConstraint(c.Region)}
	}
	_, err := c.client().CreateBucket(ctx, in)
	return safeS3Error(err)
}
func (c *s3Client) PutPublicAccessBlock(ctx context.Context, bucket string) error {
	_, err := c.client().PutPublicAccessBlock(ctx, &s3.PutPublicAccessBlockInput{
		Bucket: aws.String(bucket), ExpectedBucketOwner: c.owner(),
		PublicAccessBlockConfiguration: &types.PublicAccessBlockConfiguration{
			BlockPublicAcls: aws.Bool(true), IgnorePublicAcls: aws.Bool(true),
			BlockPublicPolicy: aws.Bool(true), RestrictPublicBuckets: aws.Bool(true),
		},
	})
	return safeS3Error(err)
}
func (c *s3Client) PutBucketEncryption(ctx context.Context, bucket string) error {
	_, err := c.client().PutBucketEncryption(ctx, &s3.PutBucketEncryptionInput{
		Bucket: aws.String(bucket), ExpectedBucketOwner: c.owner(),
		ServerSideEncryptionConfiguration: &types.ServerSideEncryptionConfiguration{
			Rules: []types.ServerSideEncryptionRule{{
				ApplyServerSideEncryptionByDefault: &types.ServerSideEncryptionByDefault{SSEAlgorithm: types.ServerSideEncryptionAes256},
			}},
		},
	})
	return safeS3Error(err)
}
func (c *s3Client) PutBucketLifecycleConfiguration(ctx context.Context, bucket string) error {
	_, err := c.client().PutBucketLifecycleConfiguration(ctx, &s3.PutBucketLifecycleConfigurationInput{
		Bucket: aws.String(bucket), ExpectedBucketOwner: c.owner(),
		LifecycleConfiguration: &types.BucketLifecycleConfiguration{Rules: []types.LifecycleRule{{
			ID:                             aws.String("abort-incomplete-multipart"),
			Filter:                         &types.LifecycleRuleFilter{Prefix: aws.String("")},
			Status:                         types.ExpirationStatusEnabled,
			AbortIncompleteMultipartUpload: &types.AbortIncompleteMultipartUpload{DaysAfterInitiation: aws.Int32(1)},
		}}},
	})
	return safeS3Error(err)
}
func (c *s3Client) PutBucketTagging(ctx context.Context, bucket string, tags map[string]string) error {
	var ts []types.Tag
	for k, v := range tags {
		ts = append(ts, types.Tag{Key: aws.String(k), Value: aws.String(v)})
	}
	_, err := c.client().PutBucketTagging(ctx, &s3.PutBucketTaggingInput{Bucket: aws.String(bucket), ExpectedBucketOwner: c.owner(), Tagging: &types.Tagging{TagSet: ts}})
	return safeS3Error(err)
}
func (c *s3Client) CreateMultipartUpload(ctx context.Context, bucket, key string) (string, error) {
	// A lost response may already have created an upload; retrying creates another.
	out, err := c.client().CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: aws.String(bucket), Key: aws.String(key), ExpectedBucketOwner: c.owner()}, func(o *s3.Options) { o.RetryMaxAttempts = 1 })
	if err != nil {
		return "", safeS3Error(err)
	}
	if aws.ToString(out.UploadId) == "" {
		return "", errors.New("invalid S3 multipart response")
	}
	return aws.ToString(out.UploadId), nil
}
func (c *s3Client) CompleteMultipartUpload(ctx context.Context, bucket, key, id string, parts []s3CompletedPart) error {
	var ps []types.CompletedPart
	for _, p := range parts {
		ps = append(ps, types.CompletedPart{PartNumber: aws.Int32(int32(p.PartNumber)), ETag: aws.String(p.ETag)})
	}
	_, err := c.client().CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{Bucket: aws.String(bucket), Key: aws.String(key), UploadId: aws.String(id), ExpectedBucketOwner: c.owner(), MultipartUpload: &types.CompletedMultipartUpload{Parts: ps}}, s3ResultRoot("CompleteMultipartUploadResult").apply)
	return safeS3Error(err)
}
func (c *s3Client) AbortMultipartUpload(ctx context.Context, bucket, key, id string) error {
	_, err := c.client().AbortMultipartUpload(ctx, &s3.AbortMultipartUploadInput{Bucket: aws.String(bucket), Key: aws.String(key), UploadId: aws.String(id), ExpectedBucketOwner: c.owner()})
	return safeS3Error(err)
}
func (c *s3Client) ListObjectsV2(ctx context.Context, bucket, prefix string) ([]string, error) {
	var result []string
	in := &s3.ListObjectsV2Input{Bucket: aws.String(bucket), Prefix: aws.String(prefix), ExpectedBucketOwner: c.owner()}
	seen := map[string]bool{}
	for {
		out, err := c.client().ListObjectsV2(ctx, in, s3ResultRoot("ListBucketResult").apply)
		if err != nil {
			return nil, safeS3Error(err)
		}
		for _, v := range out.Contents {
			result = append(result, aws.ToString(v.Key))
		}
		if !aws.ToBool(out.IsTruncated) {
			return result, nil
		}
		token := aws.ToString(out.NextContinuationToken)
		if token == "" || seen[token] {
			return nil, errors.New("invalid S3 continuation token")
		}
		seen[token] = true
		in.ContinuationToken = out.NextContinuationToken
	}
}
func (c *s3Client) ListMultipartUploads(ctx context.Context, bucket, prefix string) ([]s3MultipartUpload, error) {
	var result []s3MultipartUpload
	in := &s3.ListMultipartUploadsInput{Bucket: aws.String(bucket), Prefix: aws.String(prefix), ExpectedBucketOwner: c.owner()}
	seen := map[[2]string]bool{}
	for {
		out, err := c.client().ListMultipartUploads(ctx, in, s3ResultRoot("ListMultipartUploadsResult").apply)
		if err != nil {
			return nil, safeS3Error(err)
		}
		for _, v := range out.Uploads {
			result = append(result, s3MultipartUpload{aws.ToString(v.Key), aws.ToString(v.UploadId)})
		}
		if !aws.ToBool(out.IsTruncated) {
			return result, nil
		}
		marker := [2]string{aws.ToString(out.NextKeyMarker), aws.ToString(out.NextUploadIdMarker)}
		if marker[0] == "" || seen[marker] {
			return nil, errors.New("invalid S3 multipart marker")
		}
		seen[marker] = true
		in.KeyMarker = out.NextKeyMarker
		in.UploadIdMarker = out.NextUploadIdMarker
	}
}
func (c *s3Client) GetBucketVersioning(ctx context.Context, bucket string) (string, error) {
	out, err := c.client().GetBucketVersioning(ctx, &s3.GetBucketVersioningInput{Bucket: aws.String(bucket), ExpectedBucketOwner: c.owner()}, s3ResultRoot("VersioningConfiguration").apply)
	if err != nil {
		return "", safeS3Error(err)
	}
	status := string(out.Status)
	if status != "" && status != "Enabled" && status != "Suspended" {
		return "", errors.New("invalid S3 versioning response")
	}
	return status, nil
}
func (c *s3Client) ListObjectVersions(ctx context.Context, bucket, prefix string) ([]s3ObjectVersion, error) {
	var result []s3ObjectVersion
	in := &s3.ListObjectVersionsInput{Bucket: aws.String(bucket), Prefix: aws.String(prefix), ExpectedBucketOwner: c.owner()}
	seen := map[[2]string]bool{}
	for {
		out, err := c.client().ListObjectVersions(ctx, in, s3ResultRoot("ListVersionsResult").apply)
		if err != nil {
			return nil, safeS3Error(err)
		}
		for _, v := range out.Versions {
			result = append(result, s3ObjectVersion{Key: aws.ToString(v.Key), VersionID: aws.ToString(v.VersionId)})
		}
		for _, v := range out.DeleteMarkers {
			result = append(result, s3ObjectVersion{Key: aws.ToString(v.Key), VersionID: aws.ToString(v.VersionId), IsDeleteMarker: true})
		}
		if !aws.ToBool(out.IsTruncated) {
			return result, nil
		}
		marker := [2]string{aws.ToString(out.NextKeyMarker), aws.ToString(out.NextVersionIdMarker)}
		if marker[0] == "" || marker[0] < aws.ToString(in.KeyMarker) || seen[marker] {
			return nil, errors.New("invalid S3 version list marker")
		}
		seen[marker] = true
		in.KeyMarker = out.NextKeyMarker
		in.VersionIdMarker = out.NextVersionIdMarker
	}
}
func (c *s3Client) DeleteObjects(ctx context.Context, bucket string, keys []string) error {
	var vs []s3ObjectVersion
	for _, k := range keys {
		vs = append(vs, s3ObjectVersion{Key: k})
	}
	return c.DeleteObjectVersions(ctx, bucket, vs)
}
func (c *s3Client) DeleteObjectVersions(ctx context.Context, bucket string, versions []s3ObjectVersion) error {
	for len(versions) > 0 {
		n := min(1000, len(versions))
		var ids []types.ObjectIdentifier
		for _, v := range versions[:n] {
			id := types.ObjectIdentifier{Key: aws.String(v.Key)}
			if v.VersionID != "" {
				id.VersionId = aws.String(v.VersionID)
			}
			ids = append(ids, id)
		}
		out, err := c.client().DeleteObjects(ctx, &s3.DeleteObjectsInput{Bucket: aws.String(bucket), ExpectedBucketOwner: c.owner(), Delete: &types.Delete{Objects: ids, Quiet: aws.Bool(true)}}, s3ResultRoot("DeleteResult").apply)
		if err != nil {
			return safeS3Error(err)
		}
		if len(out.Errors) > 0 {
			return errors.New("S3 failed to delete one or more objects")
		}
		versions = versions[n:]
	}
	return nil
}
