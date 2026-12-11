package worker

import (
	"context"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestAmbientPathOverrideIsCaseInsensitiveAndResolvesBridge(t *testing.T) {
	root := t.TempDir()
	executable := filepath.Join(root, "bin", "fake-bridge.exe")
	if err := os.MkdirAll(filepath.Dir(executable), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(executable, []byte("test executable"), 0755); err != nil {
		t.Fatal(err)
	}
	spec := AcpSupervisorSpec{Command: "fake-bridge", Args: []string{}, Environment: map[string]string{"pAtH": ";bin;;", strings.ToLower(core.FastinoKeyEnvironment): "secret", "excluded_api_key": "secret"}, ExcludedEnvironment: []string{"EXCLUDED_API_KEY"}, Cwd: root}
	prepare := func(s AcpSupervisorSpec) (*PreparedHarnessLaunch, error) {
		s.Environment = maps.Clone(s.Environment)
		s.Args = append([]string(nil), s.Args...)
		s.ExcludedEnvironment = append([]string(nil), s.ExcludedEnvironment...)
		return prepareHarnessPrivateLaunch(context.Background(), core.HarnessKindKimi, core.HarnessRuntimePolicyAmbient, core.ExecutionPolicyConfiguredApprovals, s)
	}
	prepared, err := prepare(spec)
	if err != nil {
		t.Fatal(err)
	}
	defer prepared.Release()
	got, err := filepath.EvalSymlinks(prepared.Spec.Command)
	if err != nil {
		t.Fatal(err)
	}
	want, err := filepath.EvalSymlinks(executable)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.EqualFold(got, want) {
		t.Fatalf("command %q want %q", got, want)
	}
	for _, env := range []map[string]string{prepared.environment, prepared.Spec.Environment} {
		var paths []string
		for k, v := range env {
			if strings.EqualFold(k, "path") {
				paths = append(paths, v)
			}
			if strings.EqualFold(k, core.FastinoKeyEnvironment) || strings.EqualFold(k, "EXCLUDED_API_KEY") {
				t.Fatalf("secret present: %s", k)
			}
		}
		if len(paths) != 1 || !reflect.DeepEqual(filepath.SplitList(paths[0]), []string{filepath.Join(root, "bin")}) {
			t.Fatalf("paths %v", paths)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "root-only.exe"), []byte("not on path"), 0755); err != nil {
		t.Fatal(err)
	}
	missing := spec
	missing.Command = "root-only"
	if launch, err := prepare(missing); err == nil {
		launch.Release()
		t.Fatal("root-only resolved")
	}
	spec.Command = "missing-bridge"
	if launch, err := prepare(spec); err == nil {
		launch.Release()
		t.Fatal("missing bridge resolved")
	} else if !strings.Contains(err.Error(), "missing-bridge") {
		t.Fatal(err)
	}
}

type parityBlockedOutput struct{ release <-chan struct{} }

func (b parityBlockedOutput) Write(p []byte) (int, error) { <-b.release; return 0, io.ErrClosedPipe }

func TestWindowsSupervisorHoldsBothManagedLeases(t *testing.T) {
	root := t.TempDir()
	leases := make([]string, 0, 2)
	for _, name := range []string{"harness", "node"} {
		dir := filepath.Join(root, name, "install")
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, core.LeaseFile)
		if err := os.WriteFile(path, nil, 0600); err != nil {
			t.Fatal(err)
		}
		leases = append(leases, path)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	spec := AcpSupervisorSpec{Command: executable, Args: []string{"-test.run=^TestAcpSupervisorReportsTimeoutForBlockedOutputAfterBridgeExit$"}, Environment: map[string]string{"MJ_TEST_SUPERVISOR_OUTPUT": "1"}, Cwd: root, HarnessLease: &leases[0], NodeLease: &leases[1]}
	bridge, err := startSupervisedBridge(context.Background(), &spec)
	if err != nil {
		t.Fatal(err)
	}
	released := false
	defer func() {
		if !released {
			bridge.stdin.Close()
			bridge.stdout.Close()
			bridge.release()
		}
	}()
	for _, path := range leases {
		lock, ok, err := core.TryAcquireFileLock(path)
		if err != nil || ok {
			if lock != nil {
				lock.Drop()
			}
			t.Fatalf("supervisor did not hold %s: locked=%v error=%v", path, ok, err)
		}
	}
	bridge.stdin.Close()
	bridge.stdout.Close()
	if err := bridge.command.Wait(); err != nil {
		t.Fatal(err)
	}
	bridge.release()
	released = true
	for _, path := range leases {
		lock, ok, err := core.TryAcquireFileLock(path)
		if err != nil || !ok {
			t.Fatalf("supervisor did not release %s: locked=%v error=%v", path, ok, err)
		}
		lock.Drop()
	}
}

func TestAcpSupervisorReportsTimeoutForBlockedOutputAfterBridgeExit(t *testing.T) {
	if os.Getenv("MJ_TEST_SUPERVISOR_OUTPUT") == "1" {
		fmt.Print("marker")
		os.Exit(0)
	}
	root := t.TempDir()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	spec := AcpSupervisorSpec{Command: executable, Args: []string{"-test.run=^TestAcpSupervisorReportsTimeoutForBlockedOutputAfterBridgeExit$"}, Environment: map[string]string{"MJ_TEST_SUPERVISOR_OUTPUT": "1"}, Cwd: root}
	input, held := io.Pipe()
	defer input.Close()
	defer held.Close()
	release := make(chan struct{})
	defer close(release)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	err = runACPSupervisorWithStreams(ctx, spec, input, parityBlockedOutput{release})
	if err == nil || !strings.Contains(err.Error(), "timed out draining ACP supervisor output") {
		t.Fatalf("error = %v", err)
	}
}
