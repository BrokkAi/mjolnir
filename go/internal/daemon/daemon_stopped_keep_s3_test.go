package daemon

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

type stoppedKeepTransport struct {
	mu      sync.Mutex
	key     string
	fail    bool
	deleted bool
	calls   int
}

func (f *stoppedKeepTransport) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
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
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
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
			server := httptest.NewServer(fake)
			defer server.Close()
			t.Setenv("AWS_ENDPOINT_URL_S3", server.URL)
			t.Setenv("AWS_PROFILE", "")
			t.Setenv("AWS_ACCESS_KEY_ID", "test")
			t.Setenv("AWS_SECRET_ACCESS_KEY", "test")
			t.Setenv("AWS_SESSION_TOKEN", "")
			t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
			t.Setenv("AWS_MAX_ATTEMPTS", "1")
			t.Setenv("AWS_CONFIG_FILE", filepath.Join(t.TempDir(), "config"))
			t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(t.TempDir(), "credentials"))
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
			wantRoute := controller.CloseRouteDone
			if tc.deferred {
				wantRoute = controller.CloseRouteDeferredCleanup
			}
			if got := controller.CloseRouteFor(current, owns); got != wantRoute {
				t.Fatalf("route=%v want=%v", got, wantRoute)
			}

			var control *LifecycleControl
			if !tc.temporary {
				v := NewLifecycleControl()
				control = &v
			}
			_, err = r.suspendWithLoadedController(context.Background(), nil, session.ID, &c, core.ProcessExecutor{}, nil, control, false)
			if err != nil {
				t.Fatal(err)
			}
			saved, err := store.LoadSessionKeepS3(session.ID)
			if err != nil {
				t.Fatal(err)
			}
			fake.mu.Lock()
			calls := fake.calls
			fake.mu.Unlock()
			if tc.temporary {
				if saved == nil || len(saved.Manifest.Files) != 1 || calls != 0 {
					t.Fatalf("temporary changed keep: %+v calls %d", saved, calls)
				}
			} else {
				if saved == nil || !saved.Manifest.Retired || len(saved.Manifest.Files) != 0 || !saved.Manifest.PrunePending || calls != 0 {
					t.Fatalf("retired record %+v calls=%d", saved, calls)
				}
				_, err := controller.PurgeRetiredSessionKeepS3(t.Context(), session.ID, nil, core.ProcessExecutor{})
				if (err != nil) != tc.fail {
					t.Fatalf("purge error: %v", err)
				}
				fake.mu.Lock()
				fake.fail = false
				fake.mu.Unlock()
				if _, err := controller.PurgeRetiredSessionKeepS3(t.Context(), session.ID, nil, core.ProcessExecutor{}); err != nil {
					t.Fatal(err)
				}
				saved, err = store.LoadSessionKeepS3(session.ID)
				fake.mu.Lock()
				deleted := fake.deleted
				fake.mu.Unlock()
				if err != nil || saved != nil || !deleted {
					t.Fatalf("cleanup %+v %v deleted=%v", saved, err, deleted)
				}
			}
		})
	}
}

func TestKeepS3CleanupBackgroundRetryAndDrain(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	t.Setenv("MJ_CONFIG_DIR", t.TempDir())
	cfg := core.DefaultConfig()
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}
	session := runtimeTestSession("cleanup-sweep", core.DefaultWorkspaceID, core.SessionStateStopped)
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	record := &store.SessionKeepS3Record{SessionID: session.ID, Bucket: "b", Prefix: "p/", Region: "us-east-1", Manifest: store.KeepS3Manifest{Retired: true, PrunePending: true}}
	if err := store.SaveSessionKeepS3(record); err != nil {
		t.Fatal(err)
	}
	r := testRuntimeStateLoadingTheStore(t)
	started := make(chan int, 4)
	cancelled := make(chan struct{})
	var attempts atomic.Int32
	s := newEc2ReplacementServiceWithConfig(r, t.Context(), ec2ReplacementServiceConfig{retryBaseBackoff: 10 * time.Millisecond, retryMaxBackoff: 20 * time.Millisecond, keepS3CleanupFunc: func(ctx context.Context, id string, _ *core.RecoveryGate, _ core.CommandExecutor) (bool, error) {
		n := int(attempts.Add(1))
		started <- n
		if n == 1 {
			<-ctx.Done()
			close(cancelled)
			return false, ctx.Err()
		}
		if n == 2 {
			return false, errors.New("transient")
		}
		return false, store.DeleteSessionKeepS3IfRetired(id)
	}})
	defer s.stop()
	r.wakeKeepS3Cleanup()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("sweep did not start")
	}
	core.UpgradeGate().BeginDraining()
	defer core.UpgradeGate().ExpireDrainForTest()
	select {
	case <-cancelled:
	case <-time.After(5 * time.Second):
		t.Fatal("drain did not cancel sweep")
	}
	core.UpgradeGate().ExpireDrainForTest()
	for {
		select {
		case n := <-started:
			if n >= 3 {
				return
			}
		case <-time.After(5 * time.Second):
			t.Fatal("sweep did not retry after drain")
		}
	}
}

func TestStoppedSuspendReturnsBeforeKeepS3Cleanup(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	t.Setenv("MJ_CONFIG_DIR", t.TempDir())
	cfg := core.DefaultConfig()
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}
	session := runtimeTestSession("suspend-background", core.DefaultWorkspaceID, core.SessionStateStopped)
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	hash := strings.Repeat("a", 64)
	rec := &store.SessionKeepS3Record{SessionID: session.ID, Bucket: "b", Prefix: "p/", Region: "us-east-1", Manifest: store.KeepS3Manifest{Files: []store.KeepS3ManifestFile{{Path: "x", SHA256: hash}}}}
	if err := store.SaveSessionKeepS3(rec); err != nil {
		t.Fatal(err)
	}
	r := testRuntimeStateLoadingTheStore(t)
	c, err := controller.ControllerLoad()
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	release := make(chan struct{})
	s := newEc2ReplacementServiceWithConfig(r, t.Context(), ec2ReplacementServiceConfig{keepS3CleanupFunc: func(ctx context.Context, id string, _ *core.RecoveryGate, _ core.CommandExecutor) (bool, error) {
		close(started)
		select {
		case <-release:
			return false, store.DeleteSessionKeepS3IfRetired(id)
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}})
	defer s.stop()
	control := NewLifecycleControl()
	if _, err := r.suspendWithLoadedController(t.Context(), nil, session.ID, &c, core.ProcessExecutor{}, nil, &control, false); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("sweeper not woken")
	}
	saved, err := store.LoadSessionKeepS3(session.ID)
	if err != nil || saved == nil || !saved.Manifest.Retired || len(saved.Manifest.Files) != 0 {
		t.Fatalf("retired %+v %v", saved, err)
	}
	close(release)
	deadline := time.After(5 * time.Second)
	for {
		saved, err = store.LoadSessionKeepS3(session.ID)
		if err != nil {
			t.Fatal(err)
		}
		if saved == nil {
			break
		}
		select {
		case <-deadline:
			t.Fatal("cleanup did not finish")
		case <-time.After(5 * time.Millisecond):
		}
	}
}
