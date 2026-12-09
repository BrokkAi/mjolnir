package worker

import (
	"context"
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
		return prepareHarnessPrivateLaunch(context.Background(), core.HarnessKindCodex, core.HarnessRuntimePolicyAmbient, core.ExecutionPolicyConfiguredApprovals, s)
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
func TestAcpSupervisorReportsTimeoutForBlockedOutputAfterBridgeExit(t *testing.T) {
	root := t.TempDir()
	spec := AcpSupervisorSpec{Command: "powershell.exe", Args: []string{"-NoProfile", "-NonInteractive", "-Command", "[Console]::Out.Write('marker'); [Console]::Out.Flush(); exit 0"}, Environment: map[string]string{}, Cwd: root}
	input, held := io.Pipe()
	defer input.Close()
	defer held.Close()
	release := make(chan struct{})
	defer close(release)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	err := runACPSupervisorWithStreams(ctx, spec, input, parityBlockedOutput{release})
	if err == nil || !strings.Contains(err.Error(), "timed out draining ACP supervisor output") {
		t.Fatalf("error = %v", err)
	}
}
