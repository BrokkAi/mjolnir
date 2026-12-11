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

func TestWindowsProbeUsesInstalledHolderForDecision(t *testing.T) {
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: "test", Os: core.SshHostOsWindows}}
	for _, tc := range []struct {
		name             string
		status           int
		output           string
		alive, wantError bool
	}{
		{"held", 0, "123\n", true, false}, {"absent", 0, "", false, false}, {"unloadable", 1, "", false, true}, {"invalid", 0, "not a pid", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			executor := &workerTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
				if command.Purpose == "probe worker holder" {
					return core.CommandOutput{Status: tc.status, Stdout: []byte(tc.output)}, nil
				}
				// The independent host-store evidence is absent. It cannot change the
				// installed worker's holder decision.
				return core.CommandOutput{Status: 1, Stderr: []byte("evidence unavailable")}, nil
			}}
			probe, err := ProbeWorker(executor, locator, "session", `worker`)
			if (err != nil) != tc.wantError {
				t.Fatalf("probe=%+v err=%v", probe, err)
			}
			if err == nil && (probe.Alive() != tc.alive || probe.EvidenceError == "") {
				t.Fatalf("probe=%+v", probe)
			}
		})
	}
}

func TestWindowsLivenessRejectsFailedOrInvalidControl(t *testing.T) {
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: "test", Os: core.SshHostOsWindows}}
	for _, tc := range []struct {
		status    int
		output    string
		wantError bool
	}{{0, "dead\n", false}, {0, "starting\n", false}, {1, "dead\n", true}, {0, "", true}, {0, "unrecognized\n", true}} {
		executor := &workerTestExecutor{execute: func(*core.CommandSpec) (core.CommandOutput, error) {
			return core.CommandOutput{Status: tc.status, Stdout: []byte(tc.output)}, nil
		}}
		_, err := ProbeWorkerLiveness(executor, locator, "session", "root")
		if (err != nil) != tc.wantError {
			t.Fatalf("status=%d output=%q err=%v", tc.status, tc.output, err)
		}
	}
}
