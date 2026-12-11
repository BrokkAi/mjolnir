package workerstaging

import (
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

func TestWindowsCleanupPreparationUsesStartupPin(t *testing.T) {
	const isolated = "MJ_TEST_WINDOWS_CLEANUP_STARTUP_PIN"
	if os.Getenv(isolated) == "" {
		targets.NewIsolatedTest(targets.TestName("worker::tests", t.Name())).Env(isolated, "1").IsolatedStore(t.TempDir()).Run()
		return
	}
	data := []byte(core.WorkerBuildStamp())
	digest := fmt.Sprintf("%x", sha256.Sum256(data))
	var downloads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		downloads.Add(1)
		_, _ = w.Write(data)
	}))
	defer server.Close()
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: "test", Os: core.SshHostOsWindows}}
	key := WorkerBinarySourceKey{Arch: "x86_64", Requirement: WorkerBinaryRequirementWindows}
	published := 0
	present := true
	executor := &workerTestExecutor{
		execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
			switch command.Purpose {
			case "detect target platform":
				return core.CommandOutput{Stdout: []byte("AMD64\n")}, nil
			case "verify shared Mjolnir worker":
				if present {
					return core.CommandOutput{Stderr: []byte("hel-run-start\n\nhel-run-exit: 0\n")}, nil
				}
				return core.CommandOutput{Status: 1}, nil
			case "publish and link Mjolnir worker":
				published++
			}
			return core.CommandOutput{}, nil
		},
		executeWithStdin: func(_ *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
			_, err := io.Copy(io.Discard, input)
			return core.CommandOutput{}, err
		},
	}
	PinnedWorkerBinarySources.Set(&WorkerBinarySourceSnapshot{Entries: map[WorkerBinarySourceKey]WorkerBinarySourceResult{key: {Availability: WorkerBinaryAvailabilityRemote{URL: server.URL, SHA256: digest, Triple: "x86_64-pc-windows-msvc"}}}})
	if err := PrepareWindowsCleanupWorker(executor, locator); err != nil || downloads.Load() != 0 || published != 0 {
		t.Fatalf("present: err=%v downloads=%d publications=%d", err, downloads.Load(), published)
	}
	present = false
	if err := PrepareWindowsCleanupWorker(executor, locator); err != nil {
		t.Fatal(err)
	}
	if downloads.Load() != 1 || published != 1 {
		t.Fatalf("downloads=%d publications=%d", downloads.Load(), published)
	}

}

func TestWindowsCleanupPreparationDoesNotReresolveMissingPin(t *testing.T) {
	const isolated = "MJ_TEST_WINDOWS_CLEANUP_MISSING_PIN"
	if os.Getenv(isolated) == "" {
		targets.NewIsolatedTest(targets.TestName("worker::tests", t.Name())).Env(isolated, "1").IsolatedStore(t.TempDir()).Run()
		return
	}
	data := []byte(core.WorkerBuildStamp())
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: "test", Os: core.SshHostOsWindows}}
	key := WorkerBinarySourceKey{Arch: "x86_64", Requirement: WorkerBinaryRequirementWindows}
	commands := 0
	executor := &workerTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		commands++
		if command.Purpose == "detect target platform" {
			return core.CommandOutput{Stdout: []byte("AMD64\n")}, nil
		}
		t.Fatalf("unexpected target command %s", command.Purpose)
		return core.CommandOutput{}, nil
	}}
	late := filepath.Join(t.TempDir(), "late.exe")
	if err := os.WriteFile(late, data, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MJ_WORKER_BINARY", late)
	PinnedWorkerBinarySources.Set(&WorkerBinarySourceSnapshot{Entries: map[WorkerBinarySourceKey]WorkerBinarySourceResult{key: {Error: "no worker at daemon startup"}}})
	err := PrepareWindowsCleanupWorker(executor, locator)
	if err == nil || !strings.Contains(err.Error(), "no worker at daemon startup") || !strings.Contains(err.Error(), "restart") || commands != 1 {
		t.Fatalf("err=%v commands=%d", err, commands)
	}
}

func TestWindowsCleanupPreparationDoesNotPublishWithoutConfirmedMiss(t *testing.T) {
	const isolated = "MJ_TEST_WINDOWS_CLEANUP_PREPARATION"
	if os.Getenv(isolated) == "" {
		targets.NewIsolatedTest(targets.TestName("worker::tests", t.Name())).Env(isolated, "1").IsolatedStore(t.TempDir()).Run()
		return
	}
	source := filepath.Join(t.TempDir(), "hel.exe")
	if err := os.WriteFile(source, []byte(core.WorkerBuildStamp()), 0600); err != nil {
		t.Fatal(err)
	}
	digest, err := core.WorkerExecutableDigest(source)
	if err != nil {
		t.Fatal(err)
	}
	PinnedWorkerBinarySources.Set(&WorkerBinarySourceSnapshot{Entries: map[WorkerBinarySourceKey]WorkerBinarySourceResult{{Arch: "x86_64", Requirement: WorkerBinaryRequirementWindows}: {Availability: WorkerBinaryAvailabilityLocal{Path: source}}}})
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: "test", Os: core.SshHostOsWindows}}
	for _, tc := range []struct {
		name    string
		output  core.CommandOutput
		wantErr bool
	}{
		{name: "present", output: core.CommandOutput{Stderr: []byte("hel-run-start\n\nhel-run-exit: 0\n")}},
		{name: "started then stopped", output: core.CommandOutput{Status: 1, Stderr: []byte("hel-run-start\n")}, wantErr: true},
		{name: "transport failure", output: core.CommandOutput{Status: 255}, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			executor := &workerTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
				calls++
				if command.Purpose == "detect target platform" {
					return core.CommandOutput{Stdout: []byte("AMD64\n")}, nil
				}
				args := strings.Join(command.Args, " ")
				if calls != 2 || !strings.Contains(args, digest) || !strings.Contains(args, "ensure") {
					t.Fatalf("unexpected command: %v", command.Args)
				}
				return tc.output, nil
			}}
			err := PrepareWindowsCleanupWorker(executor, locator)
			if (err != nil) != tc.wantErr || calls != 2 {
				t.Fatalf("err=%v calls=%d", err, calls)
			}
		})
	}
}
