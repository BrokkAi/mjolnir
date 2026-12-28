package workerstaging

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestWindowsMemorySeedInstallStreamsThroughSharedRunner(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(previous)
	root := t.TempDir()
	seed := filepath.Join(root, "source")
	if err := os.Mkdir(seed, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(seed, "MEMORY.md"), bytes.Repeat([]byte("memory\n"), 20000), 0o600); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(root, "worker.exe")
	if err := os.WriteFile(source, StampedWorker([]byte("worker")), 0o600); err != nil {
		t.Fatal(err)
	}
	var events []string
	executor := &workerTestExecutor{}
	executor.execute = func(command *core.CommandSpec) (core.CommandOutput, error) {
		args := strings.Join(command.Args, " ")
		switch {
		case strings.Contains(args, "windows-store"):
			events = append(events, "ensure")
		case strings.Contains(args, "windows-memory-seed") && strings.Contains(args, "publish"):
			events = append(events, "publish")
		default:
			return core.CommandOutput{}, fmt.Errorf("unexpected command: %v", command.Args)
		}
		if !strings.Contains(args, "--hel-run") {
			t.Fatalf("missing worker framing: %v", command.Args)
		}
		return core.CommandOutput{Stderr: []byte("hel-run-start\n\nhel-run-exit: 0\n")}, nil
	}
	executor.executeWithStdin = func(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
		args := strings.Join(command.Args, " ")
		if !strings.Contains(args, "windows-memory-seed") || !strings.Contains(args, "stage") || !strings.Contains(args, "--hel-run") {
			t.Fatalf("unexpected stage command: %v", command.Args)
		}
		body, err := io.ReadAll(input)
		if err != nil || len(body) <= 64*1024 {
			t.Fatalf("seed length=%d: %v", len(body), err)
		}
		events = append(events, "stage")
		return core.CommandOutput{Stderr: []byte("hel-run-start\nWARN stale stage blocked\n\nhel-run-exit: 0\n")}, nil
	}
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: "fixture", Os: core.SshHostOsWindows}}
	if err := InstallWindowsMemorySeed(executor, locator, "session-test", source, seed, `.local\share\hel\profile\.hel-memory-seed`, core.MemorySeedAttempt{Boot: testMemorySeedBoot, Sequence: 1}); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(events, ","); got != "ensure,stage,publish" {
		t.Fatalf("seed operations = %s", got)
	}
	for _, want := range []string{"stale stage blocked", "session-test", "operation=stage"} {
		if !strings.Contains(logs.String(), want) {
			t.Fatalf("stage warning lacks %q: %s", want, logs.String())
		}
	}
}

func TestWindowsMemorySeedInstallLocalUsesInProcessOperation(t *testing.T) {
	root := t.TempDir()
	seed := filepath.Join(root, "source")
	if err := os.Mkdir(seed, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(seed, "MEMORY.md"), []byte("local seed"), 0o600); err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(root, "profile", ".hel-memory-seed")
	attempt := core.MemorySeedAttempt{Boot: testMemorySeedBoot, Sequence: 1}
	if runtime.GOOS == "windows" {
		locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare}
		if err := InstallWindowsMemorySeed(&workerTestExecutor{}, locator, "session-test", "", seed, destination, attempt); err != nil {
			t.Fatal(err)
		}
	} else {
		// A local locator always selects this host's OS. Exercise the same
		// in-process installer directly when the test host is Unix.
		stream, err := seedArchive(seed)
		if err != nil {
			t.Fatal(err)
		}
		if err := installLocalWindowsMemorySeed("session-test", destination, stream, attempt); err != nil {
			t.Fatal(err)
		}
	}
	got, err := os.ReadFile(filepath.Join(destination, "MEMORY.md"))
	if err != nil || string(got) != "local seed" {
		t.Fatalf("local seed = %q: %v", got, err)
	}
}

func TestWindowsMemorySeedFailedStageCleansWithoutPublishing(t *testing.T) {
	root := t.TempDir()
	seed := filepath.Join(root, "source")
	if err := os.Mkdir(seed, 0o700); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(root, "worker.exe")
	if err := os.WriteFile(source, StampedWorker([]byte("worker")), 0o600); err != nil {
		t.Fatal(err)
	}
	var events []string
	var inputPath string
	executor := &workerTestExecutor{}
	executor.execute = func(command *core.CommandSpec) (core.CommandOutput, error) {
		args := strings.Join(command.Args, " ")
		switch {
		case strings.Contains(args, "windows-store"):
			events = append(events, "ensure")
			return core.CommandOutput{Stderr: []byte("hel-run-start\n\nhel-run-exit: 0\n")}, nil
		case strings.Contains(args, "windows-memory-seed") && strings.Contains(args, "discard"):
			events = append(events, "discard")
			// The helper disappeared; cleanup must not republish it.
			return core.CommandOutput{Status: 1, Stdout: []byte("hel-run-missing\r\n")}, nil
		default:
			t.Fatalf("unexpected command: %v", command.Args)
			return core.CommandOutput{}, nil
		}
	}
	executor.executeWithStdin = func(_ *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
		events = append(events, "stage")
		file, ok := input.(*os.File)
		if !ok {
			t.Fatalf("stage input is not a local file: %T", input)
		}
		inputPath = file.Name()
		return core.CommandOutput{Status: 1, Stderr: []byte("hel-run-start\nstage failed\nhel-run-exit: 1\n")}, nil
	}
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: "fixture", Os: core.SshHostOsWindows}}
	err := InstallWindowsMemorySeed(executor, locator, "session-test", source, seed, `.local\share\hel\profile\.hel-memory-seed`, core.MemorySeedAttempt{Boot: testMemorySeedBoot, Sequence: 1})
	if err == nil || !strings.Contains(err.Error(), "stage failed") {
		t.Fatalf("stage error lost: %v", err)
	}
	if got := strings.Join(events, ","); got != "ensure,stage,discard" {
		t.Fatalf("failure operations = %s", got)
	}
	if _, err := os.Stat(inputPath); !os.IsNotExist(err) {
		t.Fatalf("temporary seed input remains: %v", err)
	}
}

func TestPreparedWindowsMemorySeedNeverPublishesUnderPermit(t *testing.T) {
	root := t.TempDir()
	seed := filepath.Join(root, "seed")
	if err := os.Mkdir(seed, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(seed, "topic"), bytes.Repeat([]byte("seed"), 20000), 0600); err != nil {
		t.Fatal(err)
	}
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: "test", Os: core.SshHostOsWindows}}
	if err := InstallPreparedWindowsMemorySeed(&workerTestExecutor{}, locator, "session", seed, `profile\.hel-memory-seed`, nil, core.MemorySeedAttempt{Boot: testMemorySeedBoot, Sequence: 1}); !errors.Is(err, ErrWindowsWorkerNeedsPreparation) {
		t.Fatalf("missing preparation: %v", err)
	}
	for _, missing := range []bool{false, true} {
		var calls []string
		executor := &workerTestExecutor{}
		executor.executeWithStdin = func(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
			args := strings.Join(command.Args, " ")
			if !strings.Contains(args, "windows-memory-seed") || !strings.Contains(args, "stage") {
				t.Fatalf("unexpected command: %v", command.Args)
			}
			body, err := io.ReadAll(input)
			if err != nil || len(body) <= 64*1024 {
				t.Fatalf("seed input %d: %v", len(body), err)
			}
			calls = append(calls, "stage")
			if missing {
				return core.CommandOutput{Status: 1, Stdout: []byte("hel-run-missing\r\n")}, nil
			}
			return core.CommandOutput{Stderr: []byte("hel-run-start\n\nhel-run-exit: 0\n")}, nil
		}
		executor.execute = func(command *core.CommandSpec) (core.CommandOutput, error) {
			args := strings.Join(command.Args, " ")
			if strings.Contains(args, "windows-store") {
				t.Fatal("prepared seed tried to publish a worker")
			}
			if strings.Contains(args, "publish") {
				calls = append(calls, "publish")
			} else if strings.Contains(args, "discard") {
				calls = append(calls, "discard")
			} else {
				t.Fatalf("unexpected command: %v", command.Args)
			}
			return core.CommandOutput{Stderr: []byte("hel-run-start\n\nhel-run-exit: 0\n")}, nil
		}
		runner := &WindowsStoreRunner{executor: executor, locator: locator, executable: "prepared.exe", readOnly: true}
		err := InstallPreparedWindowsMemorySeed(executor, locator, "session", seed, `profile\.hel-memory-seed`, runner, core.MemorySeedAttempt{Boot: testMemorySeedBoot, Sequence: 1})
		if missing {
			if err == nil || !strings.Contains(err.Error(), "unavailable") {
				t.Fatalf("missing helper: %v", err)
			}
			if strings.Join(calls, ",") != "stage,discard" {
				t.Fatalf("calls = %v", calls)
			}
		} else if err != nil || strings.Join(calls, ",") != "stage,publish" {
			t.Fatalf("calls = %v, error = %v", calls, err)
		}
	}
}
