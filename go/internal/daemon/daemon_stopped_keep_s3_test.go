package daemon

import (
	"context"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

type stoppedKeepExecutor struct{ core.ProcessExecutor }

func (stoppedKeepExecutor) Execute(*core.CommandSpec) (core.CommandOutput, error) {
	return core.CommandOutput{Stdout: []byte(`{"AccessKeyId":"key","SecretAccessKey":"secret"}`)}, nil
}

type stoppedKeepTransport struct {
	key     string
	fail    bool
	deleted bool
	calls   int
}

func (f *stoppedKeepTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	f.calls++
	status := http.StatusOK
	body := ""
	switch {
	case req.URL.Query().Has("uploads"):
		body = "<ListMultipartUploadsResult/>"
	case req.URL.Query().Has("versioning"):
		body = "<VersioningConfiguration/>"
	case req.URL.Query().Get("list-type") == "2":
		body = "<ListBucketResult><Contents><Key>" + f.key + "</Key></Contents></ListBucketResult>"
	case req.URL.Query().Has("delete"):
		if f.fail {
			status = http.StatusInternalServerError
			body = "<Error><Code>InternalError</Code></Error>"
		} else {
			f.deleted = true
			body = "<DeleteResult/>"
		}
	default:
		status = http.StatusBadRequest
		body = "<Error><Code>Unexpected</Code></Error>"
	}
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
}

func TestStoppedSuspendPurgesKeepS3(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		deferred, fail, temporary bool
	}{{"done", false, false, false}, {"deferred", true, false, false}, {"failure", false, true, false}, {"deferred failure", true, true, false}, {"temporary", false, false, true}, {"deferred temporary", true, false, true}} {
		t.Run(tc.name, func(t *testing.T) {
			if !inIsolatedParkedTest(t) {
				return
			}
			installIsolatedWriter(t)
			t.Setenv("MJ_CONFIG_DIR", t.TempDir())
			cfg := core.DefaultConfig()
			if err := cfg.Save(); err != nil {
				t.Fatal(err)
			}
			session := runtimeTestSession("stopped-keep", core.DefaultWorkspaceID, core.SessionStateStopped)
			if tc.deferred {
				session.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(t.TempDir(), session.ID)}
			}
			if err := store.SaveSession(&session); err != nil {
				t.Fatal(err)
			}
			hash := strings.Repeat("a", 64)
			record := &store.SessionKeepS3Record{SessionID: session.ID, Bucket: "bucket", Prefix: session.ID + "/", Region: "us-east-1", Manifest: store.KeepS3Manifest{Files: []store.KeepS3ManifestFile{{Path: "file", Size: 1, SHA256: hash}}}}
			if err := store.SaveSessionKeepS3(record); err != nil {
				t.Fatal(err)
			}
			fake := &stoppedKeepTransport{key: session.ID + "/blobs/" + hash, fail: tc.fail}
			old := http.DefaultTransport
			http.DefaultTransport = fake
			defer func() { http.DefaultTransport = old }()
			r := testRuntimeStateLoadingTheStore(t)
			c, err := controller.ControllerLoad()
			if err != nil {
				t.Fatal(err)
			}
			current := c.State.Sessions.GetShared(session.ID)
			owns, known := c.State.OwnsEnvironment(session.ID)
			if !known {
				t.Fatal("missing environment ownership")
			}
			wantRoute := closeRouteDone
			if tc.deferred {
				wantRoute = closeRouteDeferredCleanup
			}
			if got := daemonCloseRoute(current, owns); got != wantRoute {
				t.Fatalf("route=%v want=%v", got, wantRoute)
			}

			var control *LifecycleControl
			if !tc.temporary {
				v := NewLifecycleControl()
				control = &v
			}
			_, err = r.suspendWithLoadedController(context.Background(), nil, session.ID, &c, stoppedKeepExecutor{}, nil, control, false)
			if err != nil {
				t.Fatal(err)
			}
			saved, err := store.LoadSessionKeepS3(session.ID)
			if err != nil {
				t.Fatal(err)
			}
			if tc.temporary {
				if saved == nil || len(saved.Manifest.Files) != 1 || fake.calls != 0 {
					t.Fatalf("temporary changed keep: %+v calls %d", saved, fake.calls)
				}
			} else if tc.fail {
				if saved == nil || len(saved.Manifest.Files) != 0 || !saved.Manifest.PrunePending || fake.deleted {
					t.Fatalf("failure record %+v", saved)
				}
				fake.fail = false
				if err := c.DeleteSessionKeepFromS3(t.Context(), session.ID, stoppedKeepExecutor{}); err != nil {
					t.Fatal(err)
				}
				saved, err = store.LoadSessionKeepS3(session.ID)
				if err != nil || saved != nil || !fake.deleted {
					t.Fatalf("retry %+v %v deleted=%v", saved, err, fake.deleted)
				}

			} else if saved != nil || !fake.deleted {
				t.Fatalf("cleanup record %+v deleted %v", saved, fake.deleted)
			}
		})
	}
}
