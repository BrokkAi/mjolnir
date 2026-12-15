package controller

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestMoveDestinationRollbackSurvivesCancellation(t *testing.T) {
	if !isolatedEnvironmentChild(t, "MJ_TEST_MOVE_DESTINATION_CANCEL") {
		return
	}
	installIsolatedWriter(t)
	var actions []string
	var mu sync.Mutex
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Error(err)
			return
		}
		action := r.Form.Get("Action")
		mu.Lock()
		actions = append(actions, action)
		mu.Unlock()
		w.Header().Set("Content-Type", "text/xml")
		switch action {
		case "DescribeInstances":
			_, _ = fmt.Fprint(w, `<DescribeInstancesResponse><reservationSet><item><instancesSet><item><instanceId>i-0123456789abcdef0</instanceId><instanceState><name>terminated</name></instanceState></item></instancesSet></item></reservationSet></DescribeInstancesResponse>`)
		case "TerminateInstances":
			_, _ = fmt.Fprint(w, `<TerminateInstancesResponse/>`)
		default:
			t.Errorf("unexpected EC2 action %q", action)
		}
	}))
	defer server.Close()
	t.Setenv("AWS_ENDPOINT_URL", server.URL)
	t.Setenv("AWS_ENDPOINT_URL_EC2", server.URL)
	t.Setenv("AWS_ACCESS_KEY_ID", "test")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test")
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	t.Setenv("AWS_MAX_ATTEMPTS", "1")
	credentials := filepath.Join(t.TempDir(), "credentials")
	requireNoError(t, os.WriteFile(credentials, []byte("[default]\naws_access_key_id = test\naws_secret_access_key = test\n"), 0o600))
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", credentials)
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(t.TempDir(), "config"))
	session := store.CheckpointTestSession("11111111111111111111111111111111")
	requireNoError(t, store.SaveSession(&session))
	runtime := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalBare{})
	runtime.Kind = "aws-ec2"
	runtime.Connection = core.TargetConnectionAws{Profile: "default", Region: "us-east-1", SSHUser: "ubuntu", SSHArgs: []string{}}
	op := sampleCurrentOp(core.MovePhaseCapturing)
	op.Selection.SessionID = session.ID
	op.PreparedDestination = &core.PreparedMoveDestination{LaunchArgs: []string{"--client-token", "fixture"}, Runtime: runtime, State: core.PreparedDestinationStateLaunchPending{}}
	requireNoError(t, store.SaveMoveOperation(&op))
	permit, err := store.WorkerTestPermit(context.Background(), session.ID, "Move rollback")
	requireNoError(t, err)
	if permit == nil {
		t.Fatal("worker permit unavailable")
	}
	defer permit.Release()
	ctx, cancel := context.WithCancel(permit.ScopeBlocking(context.Background()))
	cancel()
	var cancelled atomic.Bool
	cancelled.Store(true)
	executor := core.NewCancellableProcessExecutor(&cancelled)
	controller := Controller{Config: core.DefaultConfig()}
	requireNoError(t, controller.CleanupPreparedMoveDestination(ctx, &op, executor))
	if _, ok := op.PreparedDestination.State.(core.PreparedDestinationStateReleased); !ok {
		t.Fatalf("destination state = %T", op.PreparedDestination.State)
	}
	mu.Lock()
	defer mu.Unlock()
	if want := []string{"DescribeInstances", "TerminateInstances", "DescribeInstances"}; !reflect.DeepEqual(actions, want) {
		t.Fatalf("EC2 calls = %v, want %v", actions, want)
	}
}
