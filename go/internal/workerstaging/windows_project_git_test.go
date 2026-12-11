package workerstaging

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

func TestWindowsProjectGitUsesPinnedHelperAndDoesNotPublish(t *testing.T) {
	const marker = "MJ_TEST_PROJECT_GIT_PIN"
	if os.Getenv(marker) == "" {
		targets.NewIsolatedTest(targets.TestName("worker::tests", t.Name())).Env(marker, "1").IsolatedStore(t.TempDir()).Run()
		return
	}
	PinnedWorkerBinarySources.Set(&WorkerBinarySourceSnapshot{Entries: map[WorkerBinarySourceKey]WorkerBinarySourceResult{{Arch: "x86_64", Requirement: WorkerBinaryRequirementWindows}: {Availability: WorkerBinaryAvailabilityRemote{SHA256: strings.Repeat("a", 64)}}}})
	var requests []core.WindowsGitRequest
	host := &workerTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		line := command.Args[len(command.Args)-1]
		if line == "echo %PROCESSOR_ARCHITECTURE%" {
			return core.CommandOutput{Stdout: []byte("AMD64\r\n")}, nil
		}
		if !strings.Contains(line, `"windows-git"`) {
			t.Fatalf("unexpected target operation: %s", line)
		}
		fields := strings.Fields(line)
		encoded := strings.Trim(fields[len(fields)-1], `"`)
		request, err := core.DecodeWindowsGitRequest(encoded)
		if err != nil {
			t.Fatal(err)
		}
		requests = append(requests, request)
		if request.ValidateProject == `C:\missing` {
			return core.CommandOutput{Status: 44, Stderr: []byte("hel-run-start\n__mj_missing_dir__\n\nhel-run-exit: 44\n")}, nil
		}
		return core.CommandOutput{Stdout: []byte("result"), Stderr: []byte("hel-run-start\n\nhel-run-exit: 0\n")}, nil
	}}
	ssh := core.SshTarget{Destination: "win", Os: core.SshHostOsWindows}
	git := core.NewCommandSpec("git", []string{`--format=%H`, `a"b`})
	git.Env = map[string]string{"GIT_CONFIG_NOSYSTEM": "1"}
	out, err := ProjectGitExecutor(host, &ssh).Execute(&git)
	if err != nil || string(out.Stdout) != "result" || len(requests) != 1 || requests[0].Args[0] != `--format=%H` || requests[0].Args[1] != `a"b` || requests[0].Env["GIT_CONFIG_NOSYSTEM"] != "1" {
		t.Fatalf("%+v %v %v", out, requests, err)
	}
	err = ValidateBareProjectDirectory(&ssh, `C:\missing`, host)
	if refusal, ok := core.RefusalOf(err); !ok || refusal.Kind() != core.RefusalKindUnusable {
		t.Fatalf("missing: %v", err)
	}
	fail := &workerTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		line := command.Args[len(command.Args)-1]
		if line == "echo %PROCESSOR_ARCHITECTURE%" {
			return core.CommandOutput{Stdout: []byte("AMD64\r\n")}, nil
		}
		return core.CommandOutput{Status: 1, Stderr: []byte("missing")}, nil
	}}
	_, err = ProjectGitExecutor(fail, &ssh).Execute(&git)
	if !errors.Is(err, ErrWindowsWorkerNeedsPreparation) {
		t.Fatal(fmt.Errorf("missing helper: %w", err))
	}
}
