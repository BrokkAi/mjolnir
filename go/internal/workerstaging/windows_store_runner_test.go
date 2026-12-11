package workerstaging

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestWindowsStoreRunnerRetriesOnlyBeforeStart(t *testing.T) {
	for _, tc := range []struct {
		name           string
		responses      []core.CommandOutput
		ensures, calls int
		wantStatus     int
		wantErr        string
	}{
		{"missing", []core.CommandOutput{{Status: 1, Stderr: []byte("not found")}, {Stdout: []byte("ok"), Stderr: []byte("hel-run-start\nhel-run-exit: 0\n")}}, 1, 2, 0, ""},
		{"failed cd", []core.CommandOutput{{Status: 1, Stderr: []byte("bad directory")}, {Status: 1, Stderr: []byte("bad directory")}}, 1, 2, 1, "did not start"},
		{"git status one", []core.CommandOutput{{Status: 1, Stderr: []byte("hel-run-start\nhel-run-exit: 1\n")}}, 0, 1, 1, ""},
		{"killed after start", []core.CommandOutput{{Status: 1, Stderr: []byte("hel-run-start\nfailed")}}, 0, 1, 1, "did not report completion"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls, ensures := 0, 0
			out, err := runWindowsStoreOperation(func() (core.CommandOutput, error) { result := tc.responses[calls]; calls++; return result, nil }, func() error { ensures++; return nil })
			if calls != tc.calls || ensures != tc.ensures || out.Status != tc.wantStatus || (tc.wantErr == "" && err != nil) || (tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr))) {
				t.Fatalf("%+v %v calls=%d ensures=%d", out, err, calls, ensures)
			}
			if tc.name == "git status one" && len(out.Stderr) != 0 {
				t.Fatalf("stderr %q", out.Stderr)
			}
		})
	}
	t.Run("ensure error", func(t *testing.T) {
		_, err := runWindowsStoreOperation(func() (core.CommandOutput, error) { return core.CommandOutput{Status: 1}, nil }, func() error { return errors.New("offline") })
		if err == nil || !strings.Contains(err.Error(), "offline") {
			t.Fatal(err)
		}
	})
}

func TestWindowsWorkerUnknownRetainsRecords(t *testing.T) {
	out := core.CommandOutput{Stdout: []byte(`{"startup":{"step":"boot"},"exit":{"reason":"previous"},"pids":[],"holder":"unknown","holder_error":"access denied"}`)}
	probe, err := parseWorkerProbe(&out)
	var unknown *WorkerHolderUnknown
	if !errors.As(err, &unknown) || probe == nil || probe.Startup == nil || probe.Exit == nil || !probe.Alive() {
		t.Fatalf("probe=%+v err=%v", probe, err)
	}
}

func TestWindowsStoreRunnerPreservesOutput(t *testing.T) {
	output, err := runWindowsStoreOperation(func() (core.CommandOutput, error) {
		return core.CommandOutput{Status: 1, Stdout: []byte("raw\x00bytes"), Stderr: []byte("hel-run-start\ndetail\nhel-run-exit: 1\n")}, nil
	}, func() error { t.Fatal("unexpected ensure"); return nil })
	if err != nil || output.Status != 1 || string(output.Stdout) != "raw\x00bytes" || string(output.Stderr) != "detail\n" {
		t.Fatalf("output=%+v err=%v", output, err)
	}
}

func TestWindowsReadOnlyRunnerDoesNotPublishMissingBuild(t *testing.T) {
	source := filepath.Join(t.TempDir(), "worker.exe")
	if err := os.WriteFile(source, []byte("local build"), 0600); err != nil {
		t.Fatal(err)
	}
	calls := 0
	executor := &workerTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		calls++
		if !strings.Contains(strings.Join(command.Args, " "), "windows-probe") {
			t.Fatalf("unexpected command: %+v", command)
		}
		return core.CommandOutput{Status: 1, Stderr: []byte("missing")}, nil
	}}
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: "test", Os: core.SshHostOsWindows}}
	runner, err := NewWindowsStoreRunnerReadOnly(executor, locator, source)
	if err != nil {
		t.Fatal(err)
	}
	_, err = runner.Run([]string{"windows-probe", "--root", "root", "--mode", "liveness"})
	if err == nil || !strings.Contains(err.Error(), "unavailable") || calls != 1 {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
}
