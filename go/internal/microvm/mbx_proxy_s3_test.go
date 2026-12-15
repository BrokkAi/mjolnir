//go:build linux

package microvm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/feature/ec2/imds"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

func TestMbxS3UsesInstanceRoleAndEscapesKeys(t *testing.T) {
	var gotPath, gotAuth, gotToken string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotAuth, gotToken = r.URL.EscapedPath(), r.Header.Get("Authorization"), r.Header.Get("X-Amz-Security-Token")
		w.Header().Set("ETag", `"etag"`)
		_, _ = io.WriteString(w, "data")
	}))
	defer server.Close()
	endpoint, err := url.Parse(server.URL + "/base")
	if err != nil {
		t.Fatal(err)
	}
	token := "instance-token"
	remote := MicrovmMbxRemote{Bucket: "bucket", Prefix: "prefix"}
	store, err := microvmNewMbxS3(remote, "us-east-1", aws.NewCredentialsCache(credentials.NewStaticCredentialsProvider("instance-id", "secret", token)), endpoint)
	if err != nil {
		t.Fatal(err)
	}
	response, err := store.get("project name", "/thing+one")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if gotPath != "/base/bucket/prefix/project%20name/thing%2Bone" || !strings.Contains(gotAuth, "Credential=instance-id/") || gotToken != token || response.Header.Get("ETag") != `"etag"` {
		t.Fatalf("path=%q auth=%q token=%q etag=%q", gotPath, gotAuth, gotToken, response.Header.Get("ETag"))
	}
}

func TestMbxIMDSRoleSelection(t *testing.T) {
	for _, tc := range []struct {
		name       string
		roleStatus int
		role       string
		noRole     bool
	}{
		{"role", http.StatusOK, "fixture-role", false},
		{"missing", http.StatusNotFound, "", true},
		{"empty", http.StatusOK, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/latest/api/token":
					w.Header().Set("X-Aws-Ec2-Metadata-Token-Ttl-Seconds", "21600")
					_, _ = io.WriteString(w, "token")
				case "/latest/meta-data/iam/security-credentials/":
					if r.Header.Get("X-Aws-Ec2-Metadata-Token") != "token" {
						t.Error("missing IMDSv2 token")
					}
					w.WriteHeader(tc.roleStatus)
					_, _ = io.WriteString(w, tc.role)
				case "/latest/meta-data/iam/security-credentials/fixture-role":
					_, _ = io.WriteString(w, `{"Code":"Success","AccessKeyId":"instance-id","SecretAccessKey":"secret","Token":"token","Expiration":"2099-01-01T00:00:00Z"}`)
				default:
					t.Errorf("unexpected IMDS path %s", r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()
			endpoint, _ := url.Parse(server.URL)
			role, err := microvmNewInstanceRoleCredentials(endpoint).cache.Retrieve(context.Background())
			if tc.noRole {
				if !errors.Is(err, errMicrovmIMDSNoRole) {
					t.Fatalf("expected no role, got %v", err)
				}
				return
			}
			if err != nil || role.AccessKeyID != "instance-id" {
				t.Fatalf("credentials %#v: %v", role, err)
			}
		})
	}
}

func TestMbxS3MissingAndDenied(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/missing") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `<Error><Code>AccessDenied</Code></Error>`)
	}))
	defer server.Close()
	endpoint, _ := url.Parse(server.URL)
	store, err := microvmNewMbxS3(MicrovmMbxRemote{Bucket: "bucket"}, "us-east-1", aws.NewCredentialsCache(credentials.NewStaticCredentialsProvider("id", "secret", "")), endpoint)
	if err != nil {
		t.Fatal(err)
	}
	response, err := store.get("namespace", "/missing")
	if err != nil || response != nil {
		t.Fatalf("missing: %v %v", response, err)
	}
	_, err = store.get("namespace", "/denied")
	if !microvmMbxAccessDenied(err) {
		t.Fatalf("denied: %v", err)
	}
}

func TestMbxS3RetriesTransientFailure(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if requests.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = io.WriteString(w, "data")
	}))
	defer server.Close()
	endpoint, _ := url.Parse(server.URL)
	store, err := microvmNewMbxS3(MicrovmMbxRemote{Bucket: "bucket"}, "us-east-1", aws.NewCredentialsCache(credentials.NewStaticCredentialsProvider("id", "secret", "")), endpoint)
	if err != nil {
		t.Fatal(err)
	}
	response, err := store.get("namespace", "/object")
	if err != nil || response == nil {
		t.Fatalf("get: response=%v error=%v", response, err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil || string(body) != "data" || requests.Load() != 2 {
		t.Fatalf("body=%q error=%v requests=%d", body, err, requests.Load())
	}
}

func TestMbxS3DoesNotFollowRedirects(t *testing.T) {
	var redirected atomic.Int32
	destination := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { redirected.Add(1) }))
	defer destination.Close()
	for _, status := range []int{301, 302, 303, 307, 308} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, destination.URL, status)
			}))
			defer server.Close()
			endpoint, _ := url.Parse(server.URL)
			store, err := microvmNewMbxS3(MicrovmMbxRemote{Bucket: "bucket"}, "us-east-1", aws.NewCredentialsCache(credentials.NewStaticCredentialsProvider("id", "secret", "")), endpoint)
			if err != nil {
				t.Fatal(err)
			}
			response, err := store.get("namespace", "/object")
			if response != nil {
				response.Body.Close()
			}
			if err == nil || redirected.Load() != 0 {
				t.Fatalf("response=%v error=%v redirected=%d", response, err, redirected.Load())
			}
		})
	}
}

func TestMbxIMDSDoesNotFallBackToV1(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if r.URL.Path != "/latest/api/token" {
			t.Errorf("unexpected unauthenticated metadata request %s", r.URL.Path)
		}
		w.WriteHeader(http.StatusForbidden)
	}))
	defer server.Close()
	endpoint, _ := url.Parse(server.URL)
	_, err := microvmNewInstanceRoleCredentials(endpoint).cache.Retrieve(context.Background())
	if err == nil || requests == 0 {
		t.Fatalf("token failure should be visible: %v, requests=%d", err, requests)
	}
}

func TestMbxIMDSCacheRetainsCredentialsOnRefreshFailure(t *testing.T) {
	var unavailable atomic.Bool
	var listings atomic.Int32
	var signed atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/latest/api/token":
			w.Header().Set("X-Aws-Ec2-Metadata-Token-Ttl-Seconds", "21600")
			_, _ = io.WriteString(w, "token")
		case "/latest/meta-data/iam/security-credentials/":
			listings.Add(1)
			if unavailable.Load() {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			_, _ = io.WriteString(w, "fixture-role")
		case "/latest/meta-data/iam/security-credentials/fixture-role":
			expiry := time.Now().Add(30 * time.Second).UTC().Format(time.RFC3339)
			_, _ = fmt.Fprintf(w, `{"Code":"Success","AccessKeyId":"instance-id","SecretAccessKey":"secret","Token":"token","Expiration":%q}`, expiry)
		default:
			if strings.Contains(r.Header.Get("Authorization"), "Credential=instance-id/") {
				signed.Add(1)
			}
			_, _ = io.WriteString(w, "cached")
		}
	}))
	defer server.Close()
	endpoint, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	provider := microvmNewInstanceRoleCredentials(endpoint)
	if _, err := provider.cache.Retrieve(context.Background()); err != nil {
		t.Fatal(err)
	}
	unavailable.Store(true)
	store, err := microvmNewMbxS3(MicrovmMbxRemote{Bucket: "bucket"}, "us-east-1", provider.cache, endpoint)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		response, err := store.get("namespace", "/object")
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
	}
	if signed.Load() != 2 || listings.Load() != 2 {
		t.Fatalf("signed requests=%d role lookups=%d", signed.Load(), listings.Load())
	}
}

func TestMbxIMDSInitialCredentialErrorIsSanitized(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/latest/api/token":
			w.Header().Set("X-Aws-Ec2-Metadata-Token-Ttl-Seconds", "21600")
			_, _ = io.WriteString(w, "token")
		case "/latest/meta-data/iam/security-credentials/":
			_, _ = io.WriteString(w, "role")
		case "/latest/meta-data/iam/security-credentials/role":
			_, _ = io.WriteString(w, `{"Code":"Failure","Message":"sensitive-fixture"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	endpoint, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	_, err = microvmNewInstanceRoleCredentials(endpoint).cache.Retrieve(context.Background())
	if err == nil || strings.Contains(err.Error(), "sensitive-fixture") {
		t.Fatalf("unsanitized initial failure: %v", err)
	}
}

func TestMbxIMDSRejectsExpiredAndSanitizesInvalidExpiration(t *testing.T) {
	for _, tc := range []struct{ name, expiration, want string }{
		{"expired", "2000-01-01T00:00:00Z", "credentials have expired"},
		{"invalid", "sensitive-invalid-timestamp", "invalid expiration"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/latest/api/token":
					w.Header().Set("X-Aws-Ec2-Metadata-Token-Ttl-Seconds", "21600")
					_, _ = io.WriteString(w, "token")
				case "/latest/meta-data/iam/security-credentials/":
					_, _ = io.WriteString(w, "role")
				case "/latest/meta-data/iam/security-credentials/role":
					_, _ = fmt.Fprintf(w, `{"Code":"Success","AccessKeyId":"id","SecretAccessKey":"secret","Expiration":%q}`, tc.expiration)
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()
			endpoint, err := url.Parse(server.URL)
			if err != nil {
				t.Fatal(err)
			}
			_, err = microvmNewInstanceRoleCredentials(endpoint).cache.Retrieve(context.Background())
			if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "sensitive-invalid-timestamp") {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestMbxS3CredentialHTTP404IsNotCacheMiss(t *testing.T) {
	var s3Calls atomic.Int32
	metadata := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/latest/api/token" {
			w.Header().Set("X-Aws-Ec2-Metadata-Token-Ttl-Seconds", "21600")
			_, _ = io.WriteString(w, "token")
			return
		}
		http.Error(w, "metadata endpoint unavailable", http.StatusNotFound)
	}))
	defer metadata.Close()
	bucket := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s3Calls.Add(1)
		w.WriteHeader(http.StatusNotFound)
	}))
	defer bucket.Close()
	bucketURL, err := url.Parse(bucket.URL)
	if err != nil {
		t.Fatal(err)
	}
	metadataClient := imds.New(imds.Options{Endpoint: metadata.URL, HTTPClient: metadata.Client(), EnableFallback: aws.FalseTernary})
	provider := aws.NewCredentialsCache(aws.CredentialsProviderFunc(func(ctx context.Context) (aws.Credentials, error) {
		_, err := metadataClient.GetMetadata(ctx, &imds.GetMetadataInput{Path: "fixture-credentials"})
		return aws.Credentials{}, err
	}))
	store, err := microvmNewMbxS3(MicrovmMbxRemote{Bucket: "bucket"}, "us-east-1", provider, bucketURL)
	if err != nil {
		t.Fatal(err)
	}
	response, err := store.get("namespace", "/missing")
	if err == nil || response != nil {
		t.Fatalf("metadata failure treated as miss: response=%v error=%v", response, err)
	}
	var httpError *smithyhttp.ResponseError
	if !errors.As(err, &httpError) || httpError.HTTPStatusCode() != http.StatusNotFound {
		t.Fatalf("expected metadata HTTP 404: %v", err)
	}
	if s3Calls.Load() != 0 {
		t.Fatalf("S3 received %d requests", s3Calls.Load())
	}

	store, err = microvmNewMbxS3(MicrovmMbxRemote{Bucket: "bucket"}, "us-east-1", aws.NewCredentialsCache(credentials.NewStaticCredentialsProvider("id", "secret", "")), bucketURL)
	if err != nil {
		t.Fatal(err)
	}
	response, err = store.get("namespace", "/missing")
	if err != nil || response != nil || s3Calls.Load() != 1 {
		t.Fatalf("S3 404: response=%v error=%v requests=%d", response, err, s3Calls.Load())
	}
}
