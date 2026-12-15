package targets

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestAWSHelperUsesSelectedProfileAndAssumesRole(t *testing.T) {
	dir := t.TempDir()
	config := filepath.Join(dir, "config")
	credentials := filepath.Join(dir, "credentials")
	if err := os.WriteFile(config, []byte("[profile selected]\nregion = us-east-1\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(credentials, []byte("[selected]\naws_access_key_id = selectedkey\naws_secret_access_key = selectedsecret\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AWS_CONFIG_FILE", config)
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", credentials)
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	t.Setenv("AWS_ACCESS_KEY_ID", "wrongkey")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "wrongsecret")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.Header.Get("Authorization"), "selectedkey") {
			t.Error("wrong signing identity")
		}
		if err := r.ParseForm(); err != nil {
			t.Error(err)
		}
		if r.Form.Get("Action") != "AssumeRole" || r.Form.Get("RoleSessionName") != "mj-test" || r.Form.Get("SourceIdentity") != "mj-test" || r.Form.Get("Policy") == "" {
			t.Errorf("bad request: %v", r.Form)
		}
		w.Header().Set("Content-Type", "text/xml")
		_, _ = io.WriteString(w, `<AssumeRoleResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/"><AssumeRoleResult><Credentials><AccessKeyId>rolekey</AccessKeyId><SecretAccessKey>rolesecret</SecretAccessKey><SessionToken>token</SessionToken><Expiration>2099-01-01T00:00:00Z</Expiration></Credentials></AssumeRoleResult></AssumeRoleResponse>`)
	}))
	defer server.Close()
	t.Setenv("AWS_ENDPOINT_URL_STS", server.URL)
	profile := "selected"
	cfg, err := LoadAWSConfig(context.Background(), &profile, "eu-west-1")
	if err != nil || cfg.Region != "eu-west-1" {
		t.Fatalf("region %q: %v", cfg.Region, err)
	}
	role := assumeRoleTestRole()
	role.SourceIdentity = true
	request, _ := json.Marshal(awsHelperRequest{Profile: &profile, Role: &role, SessionName: "mj-test"})
	var out, stderr bytes.Buffer
	if code := RunAWSHelper(bytes.NewReader(request), &out, &stderr); code != 0 {
		t.Fatalf("helper %d: %s", code, stderr.String())
	}
	result, err := core.AwsCredentialsFromAssumeRole(profile, out.Bytes())
	encoded, _ := result.Encode()
	if err != nil || !strings.Contains(string(encoded), "rolekey") {
		t.Fatalf("bad result: %v", err)
	}
}
