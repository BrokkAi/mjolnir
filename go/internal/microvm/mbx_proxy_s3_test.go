//go:build linux

package microvm

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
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
	store, err := microvmNewMbxS3(remote, "us-east-1", microvmNewInstanceRoleCredentials(endpoint), microvmTemporaryCredentials{Credentials: microvmS3Credentials{AccessKeyID: "instance-id", SecretAccessKey: "secret", SessionToken: &token}, ExpiresAt: time.Now().Add(time.Hour)}, endpoint)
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
			role, err := microvmNewInstanceRoleCredentials(endpoint).fetch()
			if tc.noRole {
				if !errors.Is(err, errMicrovmIMDSNoRole) {
					t.Fatalf("expected no role, got %v", err)
				}
				return
			}
			if err != nil || role.Credentials.AccessKeyID != "instance-id" {
				t.Fatalf("credentials %#v: %v", role.Credentials, err)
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
	store, err := microvmNewMbxS3(MicrovmMbxRemote{Bucket: "bucket"}, "us-east-1", microvmNewInstanceRoleCredentials(endpoint), microvmTemporaryCredentials{Credentials: microvmS3Credentials{AccessKeyID: "id", SecretAccessKey: "secret"}, ExpiresAt: time.Now().Add(time.Hour)}, endpoint)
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
	_, err := microvmNewInstanceRoleCredentials(endpoint).fetch()
	if err == nil || requests == 0 {
		t.Fatalf("token failure should be visible: %v, requests=%d", err, requests)
	}
}
