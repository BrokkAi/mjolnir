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
		args := strings.Join(command.Args, " ")
		if !strings.Contains(args, "--hel-run") || !strings.Contains(args, "windows-probe") {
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

func TestWindowsRecoveryProbeDistinguishesMissingFromFailedHelper(t *testing.T) {
	source := filepath.Join(t.TempDir(), "worker.exe")
	if err := os.WriteFile(source, []byte("worker"), 0600); err != nil {
		t.Fatal(err)
	}
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: "test", Os: core.SshHostOsWindows}}
	for _, tc := range []struct {
		name             string
		output           core.CommandOutput
		err              error
		needsPreparation bool
	}{
		{name: "missing command", output: core.CommandOutput{Status: 1}, needsPreparation: true},
		{name: "ssh failure", output: core.CommandOutput{Status: 255}},
		{name: "lost reply", err: errors.New("connection lost")},
		{name: "access denied", output: core.CommandOutput{Status: 1, Stderr: []byte("hel-run-start\naccess denied\nhel-run-exit: 1\n")}},
		{name: "crashed after start", output: core.CommandOutput{Status: 1, Stderr: []byte("hel-run-start\ncrashed\n")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			executor := &workerTestExecutor{execute: func(*core.CommandSpec) (core.CommandOutput, error) { return tc.output, tc.err }}
			output, err := RunWindowsWorkerProbeForRecovery(executor, locator, source, "root", "exit")
			if errors.Is(err, ErrWindowsWorkerNeedsPreparation) != tc.needsPreparation {
				t.Fatalf("output=%+v err=%v", output, err)
			}
			if tc.name == "access denied" && (err != nil || output.Status != 1 || !strings.Contains(string(output.Stderr), "access denied")) {
				t.Fatalf("output=%+v err=%v", output, err)
			}
		})
	}
}

func TestWindowsRecoveryLivenessPreservesPreparationError(t *testing.T) {
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: "test", Os: core.SshHostOsWindows}}
	executor := &workerTestExecutor{execute: func(*core.CommandSpec) (core.CommandOutput, error) { return core.CommandOutput{Status: 1}, nil }}
	_, err := ProbeWorkerLivenessForRecovery(executor, locator, "session", "root", "")
	if !errors.Is(err, ErrWindowsWorkerNeedsPreparation) {
		t.Fatalf("liveness error lost preparation sentinel: %v", err)
	}
}

func TestWindowsProbeRequiresExplicitOwnership(t *testing.T) {
	for _, tc := range []struct {
		name, body       string
		alive, wantError bool
	}{
		{"held without identity", `{"startup":null,"exit":null,"pids":[],"holder":"held"}`, true, false},
		{"free", `{"startup":null,"exit":null,"pids":[],"holder":"free"}`, false, false},
		{"missing field", `{"startup":null,"exit":null,"pids":[]}`, false, true},
		{"invalid field", `{"startup":null,"exit":null,"pids":[],"holder":"unknown"}`, false, true},
		{"contradictory pid", `{"startup":null,"exit":null,"pids":[17],"holder":"free"}`, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := parseWindowsProbe([]byte(tc.body))
			if (err != nil) != tc.wantError || (err == nil && result.Alive() != tc.alive) {
				t.Fatalf("result=%+v err=%v", result, err)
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
