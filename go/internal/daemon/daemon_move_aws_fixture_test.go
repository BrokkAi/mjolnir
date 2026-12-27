package daemon

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
)

type moveAWSCall struct{ action, instance string }
type moveAWSFixture struct {
	mu    sync.Mutex
	calls []moveAWSCall
	fail  bool
	code  string
}

func (f *moveAWSFixture) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	call := moveAWSCall{action: r.Form.Get("Action"), instance: r.Form.Get("InstanceId.1")}
	f.mu.Lock()
	f.calls = append(f.calls, call)
	fail, code := f.fail, f.code
	id := fmt.Sprintf("req-%d", len(f.calls))
	f.mu.Unlock()
	w.Header().Set("Content-Type", "text/xml")
	w.Header().Set("x-amzn-RequestId", id)
	if fail {
		w.WriteHeader(http.StatusForbidden)
		_, _ = fmt.Fprintf(w, `<Response><Errors><Error><Code>%s</Code><Message>retry-fixture-denied</Message></Error></Errors><RequestID>%s</RequestID></Response>`, code, id)
		return
	}
	switch call.action {
	case "TerminateInstances":
		_, _ = fmt.Fprint(w, `<TerminateInstancesResponse/>`)
	case "DescribeInstances":
		_, _ = fmt.Fprintf(w, `<DescribeInstancesResponse><reservationSet><item><instancesSet><item><instanceId>%s</instanceId><instanceState><name>terminated</name></instanceState></item></instancesSet></item></reservationSet></DescribeInstancesResponse>`, call.instance)
	default:
		http.Error(w, "unexpected EC2 action", http.StatusBadRequest)
	}
}

func (f *moveAWSFixture) saw(action, instance string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Contains(f.calls, moveAWSCall{action: action, instance: instance})
}

func newMoveAWSFixture(t *testing.T, fail bool) *moveAWSFixture {
	t.Helper()
	f := &moveAWSFixture{fail: fail, code: "UnauthorizedOperation"}
	server := httptest.NewServer(f)
	t.Cleanup(server.Close)
	dir := t.TempDir()
	credentials := filepath.Join(dir, "credentials")
	if err := os.WriteFile(credentials, []byte("[default]\naws_access_key_id=test\naws_secret_access_key=test\n[isolated-fixture]\naws_access_key_id=test\naws_secret_access_key=test\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", credentials)
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(dir, "config"))
	t.Setenv("AWS_PROFILE", "")
	t.Setenv("AWS_ACCESS_KEY_ID", "test")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test")
	t.Setenv("AWS_SESSION_TOKEN", "")
	t.Setenv("AWS_ENDPOINT_URL_EC2", server.URL)
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	t.Setenv("AWS_MAX_ATTEMPTS", "1")
	return f
}
