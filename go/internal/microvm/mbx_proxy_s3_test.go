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
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/feature/ec2/imds"
	"github.com/aws/aws-sdk-go-v2/service/s3"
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
	if err.Error() != "read S3: failed without an S3 answer (cause withheld)" {
		t.Fatalf("metadata HTTP 404: %v", err)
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

// Hard-won: #2460: the guest could read the instance role's name, the metadata URL and an endpoint's password in a failed read.
func TestMbxProxyKeepsHostDetailsFromTheGuest(t *testing.T) {
	const refused = "http://127.0.0.1:1"
	imds := func(t *testing.T, answer http.HandlerFunc) string {
		return microvmMbxServe(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/latest/api/token":
				w.Header().Set("X-Aws-Ec2-Metadata-Token-Ttl-Seconds", "21600")
				_, _ = io.WriteString(w, "token")
			case "/latest/meta-data/iam/security-credentials/":
				_, _ = io.WriteString(w, "private-role")
			default:
				answer(w, r)
			}
		}))
	}
	forbidden := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) }
	// connected is a proxy that already has its S3 client.
	connected := func(t *testing.T, endpoint, cache string, provider *aws.CredentialsCache) *microvmMbxProxy {
		proxy := microvmMbxTestProxy(t, endpoint, "cache", []string{microvmMbxTestNamespace}, cache, nil)
		options := proxy.store.client.Options()
		options.Retryer = retry.AddWithMaxBackoffDelay(retry.NewStandard(), time.Millisecond)
		if provider != nil {
			options.Credentials = provider
		}
		proxy.store.client = s3.New(options)
		return proxy
	}
	// unconnected is a proxy that connects on its first read, with the
	// metadata service and endpoint of its environment.
	unconnected := func(t *testing.T, metadata, endpoint string, region *string) *microvmMbxProxy {
		t.Setenv("AWS_EC2_METADATA_DISABLED", "false")
		t.Setenv("AWS_EC2_METADATA_SERVICE_ENDPOINT", metadata)
		t.Setenv("MBX_REMOTE_S3_ENDPOINT", endpoint)
		remote, err := microvmMbxRemoteFrom("bucket", "cache", region, []string{microvmMbxTestNamespace}, nil)
		if err != nil {
			t.Fatal(err)
		}
		return microvmNewMbxProxy(remote, t.TempDir())
	}
	region := "us-east-1"
	for _, tc := range []struct {
		name  string
		proxy func(t *testing.T) *microvmMbxProxy
		want  string // in the host's log and from mbx-check
		check bool   // whether mbx-check does the failing step
	}{
		{"S3 refused", func(t *testing.T) *microvmMbxProxy {
			return connected(t, refused, t.TempDir(), nil)
		}, "read S3: 127.0.0.1:1: " + syscall.ECONNREFUSED.Error(), true},
		{"redirect", func(t *testing.T) *microvmMbxProxy {
			return connected(t, microvmMbxServe(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Location", "http://private%zz/?X-Amz-Signature=private")
				w.WriteHeader(http.StatusTemporaryRedirect)
			})), t.TempDir(), nil)
		}, "read S3: HTTP client error (details withheld)", true},
		{"credentials refused during a read", func(t *testing.T) *microvmMbxProxy {
			endpoint, err := url.Parse(imds(t, forbidden))
			if err != nil {
				t.Fatal(err)
			}
			return connected(t, refused, t.TempDir(), microvmNewInstanceRoleCredentials(endpoint).cache)
		}, "read S3: could not read the instance role's credentials: the metadata service answered HTTP 403", true},
		{"credentials connection lost", func(t *testing.T) *microvmMbxProxy {
			return unconnected(t, imds(t, func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }), "", nil)
		}, "failed to refresh cached credentials, could not read the instance role's credentials: the server closed the connection", true},
		{"credentials malformed", func(t *testing.T) *microvmMbxProxy {
			return unconnected(t, imds(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `{"Code":private}`) }), "", nil)
		}, "failed to refresh cached credentials, the instance role's credentials document is not valid JSON of the expected form", true},
		{"region refused", func(t *testing.T) *microvmMbxProxy {
			return unconnected(t, imds(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/latest/meta-data/placement/region" {
					forbidden(w, r)
					return
				}
				_, _ = io.WriteString(w, `{"Code":"Success","AccessKeyId":"id","SecretAccessKey":"private","Token":"private","Expiration":"2099-01-01T00:00:00Z"}`)
			}), "", nil)
		}, "could not read the instance's region: the metadata service answered HTTP 403", true},
		{"endpoint malformed", func(t *testing.T) *microvmMbxProxy {
			return unconnected(t, imds(t, func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, `{"Code":"Success","AccessKeyId":"id","SecretAccessKey":"private","Token":"private","Expiration":"2099-01-01T00:00:00Z"}`)
			}), "http://user:private@host:port", &region)
		}, "invalid MBX_REMOTE_S3_ENDPOINT: not a valid URL", true},
		{"cache unusable", func(t *testing.T) *microvmMbxProxy {
			return connected(t, microvmMbxServe(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "data") })),
				filepath.Join(t.TempDir(), "missing"), nil)
		}, microvmIOError(syscall.ENOENT).Error(), false},
		{"wrong blob", func(t *testing.T) *microvmMbxProxy {
			return connected(t, microvmMbxServe(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "atad") })), t.TempDir(), nil)
		}, "S3 blob failed digest verification", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proxy := tc.proxy(t)
			if tc.check {
				var check string
				if proxy.store != nil {
					check, _ = microvmMbxCheckResult(proxy.remote, microvmMbxCheckAccess(proxy.store, microvmMbxTestNamespace))
				} else {
					check, _ = microvmMbxCheckRemote(proxy.remote)
				}
				if check != "role cannot read bucket/cache: "+tc.want {
					t.Errorf("mbx-check: %s", check)
				}
			}

			request := httptest.NewRequest(http.MethodGet, microvmMbxBlobPath(microvmMbxDigestBlake3([]byte("data"))), nil)
			request.Header.Set(microvmMbxNamespaceHeader, microvmMbxTestNamespace)
			guest := httptest.NewRecorder()
			log, err := os.Create(filepath.Join(t.TempDir(), "stderr"))
			if err != nil {
				t.Fatal(err)
			}
			defer log.Close()
			stderr := os.Stderr
			os.Stderr = log
			proxy.ServeHTTP(guest, request)
			os.Stderr = stderr
			if guest.Code != http.StatusBadGateway || guest.Body.String() != "mbx cache read failed; the reason is in the proxy's log on the Nitro host" {
				t.Errorf("guest read %d: %s", guest.Code, guest.Body)
			}
			logged, err := os.ReadFile(log.Name())
			if err != nil {
				t.Fatal(err)
			}
			if string(logged) != "mbx cache read for "+microvmMbxTestNamespace+": "+tc.want+"\n" {
				t.Errorf("host log: %s", logged)
			}
		})
	}
}
