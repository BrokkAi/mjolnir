package core

import (
	"context"
	"crypto/hmac"
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strings"
	"testing"
	"time"
)

func TestS3SigV4ControlAndPagination(t *testing.T) {
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.EscapedPath()+"?"+r.URL.RawQuery)
		if !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential=access/") || r.Header.Get("X-Amz-Security-Token") != "token" || r.Header.Get("X-Amz-Expected-Bucket-Owner") != "123" {
			t.Errorf("missing signed headers: %v", r.Header)
		}
		data, _ := io.ReadAll(r.Body)
		verifyS3TestSignature(t, r, data)
		if r.URL.Query().Has("publicAccessBlock") || r.URL.Query().Has("encryption") || r.URL.Query().Has("lifecycle") || r.URL.Query().Has("tagging") || r.URL.Query().Has("delete") {
			sum := md5.Sum(data)
			if r.Header.Get("Content-Md5") != base64.StdEncoding.EncodeToString(sum[:]) {
				t.Error("bad md5")
			}
		}
		switch {
		case r.URL.Query().Get("list-type") == "2":
			if r.URL.Query().Get("continuation-token") == "" {
				_, _ = fmt.Fprint(w, `<ListBucketResult><IsTruncated>true</IsTruncated><NextContinuationToken>a+b</NextContinuationToken><Contents><Key>one</Key></Contents></ListBucketResult>`)
			} else {
				_, _ = fmt.Fprint(w, `<ListBucketResult><Contents><Key>two</Key></Contents></ListBucketResult>`)
			}
		case r.URL.Query().Has("delete"):
			_, _ = fmt.Fprint(w, `<DeleteResult/>`)
		default:
			_, _ = fmt.Fprint(w, `<OK/>`)
		}
	}))
	defer srv.Close()
	c := S3Client{Region: "us-east-1", Endpoint: srv.URL, ExpectedOwner: "123", Credentials: S3Credentials{AccessKeyID: "access", SecretAccessKey: "secret", SessionToken: "token"}}
	ctx := context.Background()
	if err := c.PutPublicAccessBlock(ctx, "bucket"); err != nil {
		t.Fatal(err)
	}
	if err := c.PutBucketEncryption(ctx, "bucket"); err != nil {
		t.Fatal(err)
	}
	if err := c.PutBucketLifecycleConfiguration(ctx, "bucket"); err != nil {
		t.Fatal(err)
	}
	if err := c.PutBucketTagging(ctx, "bucket", map[string]string{"a": "b"}); err != nil {
		t.Fatal(err)
	}
	if err := c.DeleteObjects(ctx, "bucket", []string{"a b"}); err != nil {
		t.Fatal(err)
	}
	keys, err := c.ListObjectsV2(ctx, "bucket", "p ")
	if err != nil || strings.Join(keys, ",") != "one,two" {
		t.Fatalf("%v %v", keys, err)
	}
	if !strings.Contains(paths[len(paths)-1], "continuation-token=a%2Bb") {
		t.Fatal(paths)
	}
}
func TestS3SigV4Presign(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	exp := now.Add(110 * time.Second)
	c := S3Client{Region: "us-east-1", Credentials: S3Credentials{AccessKeyID: "access", SecretAccessKey: "secret", SessionToken: "a+b/", Expiration: &exp}, Now: func() time.Time { return now }}
	raw, err := c.PresignPutObject("bucket", "a b/+", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	if u.Query().Get("X-Amz-Signature") != "99ec15208b2ae3196bea00cf3c82f15fa7e8b74e6113f3a33f19235b78c369ea" {
		t.Fatal("bad presigned signature", raw)
	}
	if u.Host != "bucket.s3.us-east-1.amazonaws.com" || u.EscapedPath() != "/a%20b/%2B" || u.Query().Get("X-Amz-Expires") != "80" || u.Query().Get("X-Amz-Security-Token") != "a+b/" {
		t.Fatal(raw)
	}
	c.Endpoint = "https://example.test"
	raw, err = c.PresignGetObject("bucket", "x", time.Second)
	if err != nil || !strings.Contains(raw, "example.test/bucket/x?") {
		t.Fatal(raw, err)
	}
	c.Credentials.Expiration = nil
	for _, tc := range []struct {
		duration time.Duration
		want     string
	}{{0, "1"}, {time.Hour, "900"}} {
		signed, err := c.PresignGetObject("bucket", "x", tc.duration)
		if err != nil {
			t.Fatal(err)
		}
		parsed, err := url.Parse(signed)
		if err != nil || parsed.Query().Get("X-Amz-Expires") != tc.want {
			t.Fatalf("expiration: %s %v", signed, err)
		}
	}
	c.Credentials.Expiration = &exp
	exp = now.Add(30 * time.Second)
	if _, err = c.PresignGetObject("bucket", "x", time.Minute); err == nil {
		t.Fatal("accepted expiring credentials")
	}
}
func TestS3SigV4ErrorRedaction(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(403)
		_, _ = fmt.Fprint(w, `<Error><Code>AccessDenied</Code><Message>secret?X-Amz-Signature=token</Message></Error>`)
	}))
	defer srv.Close()
	c := S3Client{Endpoint: srv.URL, Region: "us-east-1"}
	err := c.HeadBucket(context.Background(), "bucket")
	if err == nil || strings.Contains(fmt.Sprintf("%+v", err), "secret") {
		t.Fatal(err)
	}
}

func TestS3SigV4BucketCreationAndBatchDelete(t *testing.T) {
	var creates []string
	var deletes []int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.URL.Query().Has("delete") {
			deletes = append(deletes, strings.Count(string(body), "<Object>"))
			_, _ = fmt.Fprint(w, `<DeleteResult/>`)
			return
		}
		creates = append(creates, string(body))
		_, _ = fmt.Fprint(w, `<CreateBucketResult/>`)
	}))
	defer srv.Close()
	c := S3Client{Endpoint: srv.URL, Region: "us-east-1"}
	ctx := context.Background()
	if err := c.CreateBucket(ctx, "bucket"); err != nil {
		t.Fatal(err)
	}
	c.Region = "eu-west-1"
	if err := c.CreateBucket(ctx, "bucket"); err != nil {
		t.Fatal(err)
	}
	if creates[0] != "" || !strings.Contains(creates[1], "<LocationConstraint>eu-west-1</LocationConstraint>") {
		t.Fatal(creates)
	}
	keys := make([]string, 1001)
	for i := range keys {
		keys[i] = fmt.Sprint(i)
	}
	if err := c.DeleteObjects(ctx, "bucket", keys); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(deletes) != "[1000 1]" {
		t.Fatal(deletes)
	}
	c.Endpoint = ""
	u, err := c.objectURL("bucket.with.dots", "key")
	if err != nil || u.Host != "s3.eu-west-1.amazonaws.com" || u.Path != "/bucket.with.dots/key" {
		t.Fatal(u, err)
	}
}

type s3TestTransport func(*http.Request) (*http.Response, error)

func (f s3TestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func TestS3SigV4HeaderSignatureVector(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	c := S3Client{Endpoint: "https://s3.example.test", Region: "us-east-1", Credentials: S3Credentials{AccessKeyID: "access", SecretAccessKey: "secret", SessionToken: "token"}, Now: func() time.Time { return now }, HTTPClient: &http.Client{Transport: s3TestTransport(func(r *http.Request) (*http.Response, error) {
		expected := "AWS4-HMAC-SHA256 Credential=access/20260101/us-east-1/s3/aws4_request, SignedHeaders=host;x-amz-content-sha256;x-amz-date;x-amz-security-token, Signature=4c8e6056bda608fbd9e3e6c99a1eeab0371b3590f64e7626e349a4a65dc8f8a4"
		if r.Header.Get("Authorization") != expected {
			t.Errorf("authorization: %s", r.Header.Get("Authorization"))
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("")), Header: make(http.Header)}, nil
	})}}
	if err := c.HeadBucket(context.Background(), "bucket"); err != nil {
		t.Fatal(err)
	}
}

func TestS3SigV4Multipart(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch {
		case r.Method == http.MethodPost && q.Has("uploads"):
			_, _ = fmt.Fprint(w, `<InitiateMultipartUploadResult><UploadId>id +/</UploadId></InitiateMultipartUploadResult>`)
		case r.Method == http.MethodGet && q.Has("uploads"):
			if q.Get("key-marker") == "" {
				_, _ = fmt.Fprint(w, `<ListMultipartUploadsResult><IsTruncated>true</IsTruncated><NextKeyMarker>key</NextKeyMarker><NextUploadIdMarker>id+</NextUploadIdMarker><Upload><Key>key</Key><UploadId>id+</UploadId></Upload></ListMultipartUploadsResult>`)
			} else {
				if q.Get("upload-id-marker") != "id+" {
					t.Error("marker lost")
				}
				_, _ = fmt.Fprint(w, `<ListMultipartUploadsResult><Upload><Key>key2</Key><UploadId>id2</UploadId></Upload></ListMultipartUploadsResult>`)
			}
		case r.Method == http.MethodPost && q.Has("uploadId"):
			_, _ = fmt.Fprint(w, `<CompleteMultipartUploadResult/>`)
		case r.Method == http.MethodDelete && q.Has("uploadId"):
			w.WriteHeader(204)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
		}
	}))
	defer srv.Close()
	c := S3Client{Endpoint: srv.URL, Region: "us-east-1"}
	ctx := context.Background()
	id, err := c.CreateMultipartUpload(ctx, "bucket", "key")
	if err != nil || id != "id +/" {
		t.Fatal(id, err)
	}
	raw, err := c.PresignUploadPart("bucket", "key", id, 2, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(raw)
	if err != nil || u.Query().Get("uploadId") != id || u.Query().Get("partNumber") != "2" {
		t.Fatal(raw, err)
	}
	if err = c.CompleteMultipartUpload(ctx, "bucket", "key", id, []S3CompletedPart{{PartNumber: 2, ETag: `"tag"`}}); err != nil {
		t.Fatal(err)
	}
	if err = c.AbortMultipartUpload(ctx, "bucket", "key", id); err != nil {
		t.Fatal(err)
	}
	uploads, err := c.ListMultipartUploads(ctx, "bucket", "")
	if err != nil || len(uploads) != 2 {
		t.Fatal(uploads, err)
	}
}

func verifyS3TestSignature(t *testing.T, r *http.Request, body []byte) {
	t.Helper()
	auth := r.Header.Get("Authorization")
	fields := strings.Split(strings.TrimPrefix(auth, "AWS4-HMAC-SHA256 "), ", ")
	if len(fields) != 3 {
		t.Errorf("invalid authorization")
		return
	}
	scope := strings.TrimPrefix(fields[0], "Credential=access/")
	signed := strings.TrimPrefix(fields[1], "SignedHeaders=")
	names := strings.Split(signed, ";")
	if !sort.StringsAreSorted(names) {
		t.Error("headers not sorted")
	}
	var headers strings.Builder
	for _, name := range names {
		value := r.Header.Get(name)
		if name == "host" {
			value = r.Host
		}
		headers.WriteString(name + ":" + strings.Join(strings.Fields(value), " ") + "\n")
	}
	digest := sha256.Sum256(body)
	canonical := r.Method + "\n" + r.URL.EscapedPath() + "\n" + r.URL.RawQuery + "\n" + headers.String() + "\n" + signed + "\n" + hex.EncodeToString(digest[:])
	hash := sha256.Sum256([]byte(canonical))
	stamp := r.Header.Get("X-Amz-Date")
	str := "AWS4-HMAC-SHA256\n" + stamp + "\n" + scope + "\n" + hex.EncodeToString(hash[:])
	mac := func(key []byte, data string) []byte {
		h := hmac.New(sha256.New, key)
		_, _ = h.Write([]byte(data))
		return h.Sum(nil)
	}
	key := mac([]byte("AWS4secret"), stamp[:8])
	key = mac(key, "us-east-1")
	key = mac(key, "s3")
	key = mac(key, "aws4_request")
	expected := hex.EncodeToString(mac(key, str))
	if strings.TrimPrefix(fields[2], "Signature=") != expected {
		t.Error("bad header signature")
	}
}

func TestS3ResolveBucketRegion(t *testing.T) {
	for _, tc := range []struct {
		status       int
		header, want string
		fail         bool
	}{
		{301, "eu-central-1", "eu-central-1", false}, {403, "eu-central-1", "eu-central-1", false},
		{200, "", "us-west-2", false}, {404, "", "", true}, {301, "Invalid/secret", "", true},
	} {
		t.Run(fmt.Sprintf("%d-%s", tc.status, tc.header), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.header != "" {
					w.Header().Set("X-Amz-Bucket-Region", tc.header)
				}
				w.WriteHeader(tc.status)
			}))
			defer srv.Close()
			client := S3Client{Region: "us-west-2", Endpoint: srv.URL, Credentials: S3Credentials{AccessKeyID: "key", SecretAccessKey: "secret"}}
			got, err := client.ResolveBucketRegion(t.Context(), "bucket")
			if got != tc.want || (err != nil) != tc.fail {
				t.Fatalf("got %q, %v", got, err)
			}
		})
	}
}

func TestS3SigV4Versions(t *testing.T) {
	var deleted string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Query().Has("versioning"):
			_, _ = io.WriteString(w, `<VersioningConfiguration><Status>Enabled</Status></VersioningConfiguration>`)
		case r.URL.Query().Has("versions"):
			if r.URL.Query().Get("key-marker") == "" {
				_, _ = io.WriteString(w, `<ListVersionsResult><IsTruncated>true</IsTruncated><NextKeyMarker>a</NextKeyMarker><NextVersionIdMarker>v1</NextVersionIdMarker><Version><Key>a</Key><VersionId>v1</VersionId></Version></ListVersionsResult>`)
			} else {
				if r.URL.Query().Get("version-id-marker") != "v1" {
					t.Error("missing version marker")
				}
				_, _ = io.WriteString(w, `<ListVersionsResult><DeleteMarker><Key>a</Key><VersionId>v2</VersionId></DeleteMarker></ListVersionsResult>`)
			}
		case r.URL.Query().Has("delete"):
			body, _ := io.ReadAll(r.Body)
			sum := md5.Sum(body)
			if r.Header.Get("Content-Md5") != base64.StdEncoding.EncodeToString(sum[:]) {
				t.Error("missing content MD5")
			}
			deleted = string(body)
			_, _ = io.WriteString(w, `<DeleteResult/>`)
		default:
			t.Error("unexpected request")
		}
	}))
	defer srv.Close()
	c := S3Client{Region: "us-east-1", Endpoint: srv.URL, Credentials: S3Credentials{AccessKeyID: "key", SecretAccessKey: "secret"}}
	status, err := c.GetBucketVersioning(t.Context(), "bucket")
	if err != nil || status != "Enabled" {
		t.Fatalf("%s %v", status, err)
	}
	versions, err := c.ListObjectVersions(t.Context(), "bucket", "a")
	if err != nil || len(versions) != 2 || !versions[1].IsDeleteMarker {
		t.Fatalf("%+v %v", versions, err)
	}
	if err := c.DeleteObjectVersions(t.Context(), "bucket", versions); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(deleted, "<VersionId>v1</VersionId>") || !strings.Contains(deleted, "<VersionId>v2</VersionId>") {
		t.Fatal(deleted)
	}
}

func TestS3SigV4ChinaEndpoints(t *testing.T) {
	for _, region := range []string{"cn-north-1", "cn-northwest-1"} {
		for _, bucket := range []string{"plain-bucket", "dotted.bucket"} {
			t.Run(region+"/"+bucket, func(t *testing.T) {
				c := S3Client{Region: region}
				u, err := c.objectURL(bucket, "key")
				if err != nil {
					t.Fatal(err)
				}
				host := bucket + ".s3." + region + ".amazonaws.com.cn"
				if strings.Contains(bucket, ".") {
					host = "s3." + region + ".amazonaws.com.cn"
				}
				if u.Host != host {
					t.Fatalf("host %s want %s", u.Host, host)
				}
			})
		}
	}
}
