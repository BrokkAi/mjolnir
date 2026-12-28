package workerstaging

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

func TestWindowsProjectGitUsesPinnedHelperAndDoesNotPublish(t *testing.T) {
	const marker = "MJ_TEST_PROJECT_GIT_PIN"
	if os.Getenv(marker) == "" {
		targets.NewIsolatedTest(targets.TestName("worker::tests", t.Name())).Env(marker, "1").IsolatedStore(t.TempDir()).Run(t)
		return
	}
	PinnedWorkerBinarySources.Set(&WorkerBinarySourceSnapshot{Entries: map[WorkerBinarySourceKey]WorkerBinarySourceResult{{Arch: "x86_64", Requirement: WorkerBinaryRequirementWindows}: {Availability: WorkerBinaryAvailabilityRemote{SHA256: strings.Repeat("a", 64)}}}})
	var requests []core.WindowsGitRequest
	platformProbes := 0
	host := &workerTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		line := command.Args[len(command.Args)-1]
		if line == "echo %PROCESSOR_ARCHITECTURE%" {
			platformProbes++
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
	project := NewProjectGit(host, &ssh)
	out, err := project.Executor().Execute(&git)
	if err != nil || string(out.Stdout) != "result" || len(requests) != 1 || requests[0].Args[0] != `--format=%H` || requests[0].Args[1] != `a"b` || requests[0].Env["GIT_CONFIG_NOSYSTEM"] != "1" {
		t.Fatalf("%+v %v %v", out, requests, err)
	}
	for _, args := range [][]string{{"branch", "--show-current"}, {"remote"}, {"config", "--get", "branch.main.remote"}, {"remote", "get-url", "origin"}} {
		command := core.NewCommandSpec("git", args)
		if _, err := project.Executor().Execute(&command); err != nil {
			t.Fatal(err)
		}
	}
	fetch := core.NewCommandSpec("git", []string{"fetch"})
	if err := core.UnattendedNetworkGit(&fetch, project.Executor()); err != nil {
		t.Fatal(err)
	}
	read := requests[len(requests)-1]
	if read.SkipWhenEnvSet != "GIT_SSH_COMMAND" || len(read.EnvRemove) != 1 || read.EnvRemove[0] != "GIT_CONFIG" {
		t.Fatalf("SSH command read: %+v", read)
	}
	err = project.Validate(`C:\missing`)
	if platformProbes != 1 {
		t.Fatalf("project inspection probed platform %d times", platformProbes)
	}
	if refusal, ok := core.RefusalOf(err); !ok || refusal.Kind() != core.RefusalKindUnusable {
		t.Fatalf("missing: %v", err)
	}
	fail := &workerTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		line := command.Args[len(command.Args)-1]
		if line == "echo %PROCESSOR_ARCHITECTURE%" {
			return core.CommandOutput{Stdout: []byte("AMD64\r\n")}, nil
		}
		return core.CommandOutput{Status: 1, Stdout: []byte("hel-run-missing\r\n")}, nil
	}}
	_, err = ProjectGitExecutor(fail, &ssh).Execute(&git)
	if !errors.Is(err, ErrWindowsWorkerNeedsPreparation) {
		t.Fatal(fmt.Errorf("missing helper: %w", err))
	}
}

// projectDeadlineExecutor runs fake target commands with the same deadline
// accounting as a real cancellable executor.
type projectDeadlineExecutor struct {
	*workerTestExecutor
	deadline core.CancellableProcessExecutor
}

func (e *projectDeadlineExecutor) PauseDeadline() *core.DeadlinePause {
	return e.deadline.PauseDeadline()
}
func (e *projectDeadlineExecutor) CancellationRequested() bool {
	return e.deadline.CancellationRequested()
}
func (e *projectDeadlineExecutor) CancellationRequestedWithoutDeadline() bool {
	return e.deadline.CancellationRequestedWithoutDeadline()
}

func TestProjectPreparationDoesNotConsumeValidationDeadline(t *testing.T) {
	const isolated = "MJ_TEST_SLOW_PROJECT_PREPARATION"
	if os.Getenv(isolated) == "" {
		targets.NewIsolatedTest(targets.TestName("worker::tests", t.Name())).Env(isolated, "1").IsolatedStore(t.TempDir()).Run(t)
		return
	}
	data := []byte(core.WorkerBuildStamp())
	digest := fmt.Sprintf("%x", sha256.Sum256(data))
	var downloads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		downloads.Add(1)
		time.Sleep(700 * time.Millisecond)
		_, _ = w.Write(data)
	}))
	defer server.Close()
	PinnedWorkerBinarySources.Set(&WorkerBinarySourceSnapshot{Entries: map[WorkerBinarySourceKey]WorkerBinarySourceResult{{Arch: "x86_64", Requirement: WorkerBinaryRequirementWindows}: {Availability: WorkerBinaryAvailabilityRemote{URL: server.URL, SHA256: digest, Triple: "x86_64-pc-windows-msvc"}}}})
	published := 0
	fake := &workerTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		switch command.Purpose {
		case "detect target platform":
			return core.CommandOutput{Stdout: []byte("AMD64\n")}, nil
		case "verify shared Mjolnir worker":
			return core.CommandOutput{Status: 1, Stdout: []byte("hel-run-missing\r\n")}, nil
		case "publish and link Mjolnir worker":
			published++
		}
		return core.CommandOutput{}, nil
	}, executeWithStdin: func(_ *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
		_, err := io.Copy(io.Discard, input)
		return core.CommandOutput{}, err
	}}
	executor := &projectDeadlineExecutor{workerTestExecutor: fake, deadline: core.NewCancellableProcessExecutor(new(atomic.Bool)).WithDeadline(500 * time.Millisecond)}
	template := core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "win", Os: core.SshHostOsWindows}}
	attempts := 0
	value, err := WithPreparedProject(executor, template, func() (string, error) {
		attempts++
		if attempts == 1 {
			return "", ErrWindowsProjectHelperNotPublished
		}
		if executor.CancellationRequested() {
			return "", errors.New("validation deadline consumed by preparation")
		}
		return "validated", nil
	})
	if err != nil || value != "validated" || downloads.Load() != 1 || published != 1 {
		t.Fatalf("value=%q err=%v downloads=%d published=%d", value, err, downloads.Load(), published)
	}
}

func TestProjectInspectionDoesNotPrepareWhenStartupPinUnavailable(t *testing.T) {
	testProjectInspectionFailure(t, true)
}

func TestProjectInspectionDoesNotPrepareOnTransportFailure(t *testing.T) {
	testProjectInspectionFailure(t, false)
}

func testProjectInspectionFailure(t *testing.T, missingPin bool) {
	const isolated = "MJ_TEST_PROJECT_INSPECTION_FAILURE"
	if os.Getenv(isolated) == "" {
		targets.NewIsolatedTest(targets.TestName("worker::tests", t.Name())).Env(isolated, "1").IsolatedStore(t.TempDir()).Run(t)
		return
	}
	entries := map[WorkerBinarySourceKey]WorkerBinarySourceResult{}
	if !missingPin {
		entries[WorkerBinarySourceKey{Arch: "x86_64", Requirement: WorkerBinaryRequirementWindows}] = WorkerBinarySourceResult{Availability: WorkerBinaryAvailabilityRemote{SHA256: strings.Repeat("a", 64)}}
	}
	PinnedWorkerBinarySources.Set(&WorkerBinarySourceSnapshot{Entries: entries})
	commands := 0
	host := &workerTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		commands++
		if command.Purpose == "detect target platform" {
			return core.CommandOutput{Stdout: []byte("AMD64\n")}, nil
		}
		if !missingPin && strings.Contains(command.Args[len(command.Args)-1], `"windows-git"`) {
			return core.CommandOutput{Status: 255, Stderr: []byte("connection lost")}, nil
		}
		t.Fatalf("unexpected preparation: %+v", command)
		return core.CommandOutput{}, nil
	}}
	template := core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "win", Os: core.SshHostOsWindows}}
	ssh := core.SshTargetFromSshConnection(&template.SSH)
	_, err := WithPreparedProject(host, template, func() (struct{}, error) { return struct{}{}, NewProjectGit(host, &ssh).Validate(`C:\checkout`) })
	want := 2
	if missingPin {
		want = 1
	}
	if err == nil || errors.Is(err, ErrWindowsProjectHelperNotPublished) || commands != want {
		t.Fatalf("missingPin=%t err=%v commands=%d", missingPin, err, commands)
	}
	if missingPin && !errors.Is(err, ErrWindowsWorkerNeedsPreparation) {
		t.Fatalf("pin failure was not preserved: %v", err)
	}
}

func TestWindowsProjectGitSensitiveOutput(t *testing.T) {
	const marker = "MJ_TEST_SENSITIVE_WINDOWS_GIT"
	if os.Getenv(marker) == "" {
		targets.NewIsolatedTest(targets.TestName("worker::tests", t.Name())).Env(marker, "1").IsolatedStore(t.TempDir()).Run(t)
		return
	}
	PinnedWorkerBinarySources.Set(&WorkerBinarySourceSnapshot{Entries: map[WorkerBinarySourceKey]WorkerBinarySourceResult{{Arch: "x86_64", Requirement: WorkerBinaryRequirementWindows}: {Availability: WorkerBinaryAvailabilityRemote{SHA256: strings.Repeat("a", 64)}}}})
	targets.InstallNoSpaceObserver()
	var logs strings.Builder
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	const start = "hel-run-start\n"
	const refused = "ssh: connect to host win port 22: Connection refused\n"
	const path = `C:\clone`
	for _, tc := range []struct {
		name, stderr, wantError string
		status                  int
		sensitive               bool
	}{
		{"full", start + "fatal: https://user:SECRET@github.com/repo: No space left on device\n\nhel-run-exit: 128\n", "", 128, true},
		{"incomplete", refused + start + "SECRET", "Windows worker started but did not report completion: " + refused, 255, true},
		{"incomplete without diagnostics", start + "SECRET", "Windows worker started but did not report completion", 255, true},
		{"invalid", start + "\nhel-run-exit: SECRET\n", "Windows worker reported an invalid exit status", 128, true},
		{"unframed", "SECRET", "Windows worker outcome unknown (status 1)", 1, true},
		{"lost reply", "SECRET", "Windows worker outcome unknown (status 255)", 255, true},
		{"transport", refused, "Windows worker outcome unknown (status 255): " + refused, 255, false},
		{"ordinary", start + "SECRET", "Windows worker started but did not report completion: SECRET", 255, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host := &workerTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
				if command.Args[len(command.Args)-1] == "echo %PROCESSOR_ARCHITECTURE%" {
					return core.CommandOutput{Stdout: []byte("AMD64\r\n")}, nil
				}
				return core.FinishedCommand(command, time.Now(), tc.status, nil, []byte(tc.stderr)), nil
			}}
			ssh := core.SshTarget{Destination: "win", Os: core.SshHostOsWindows}
			git := core.NewCommandSpec("git", []string{"clone", "repo", path}).WithPurpose("clone project").WithWritesPath(path)
			git.SensitiveOutput = tc.sensitive
			out, err := NewProjectGit(host, &ssh).Executor().Execute(&git)
			if tc.wantError != "" {
				if err == nil || err.Error() != tc.wantError {
					t.Errorf("got %v, want %q", err, tc.wantError)
				}
				return
			}
			if err != nil || out.Status != 128 || !strings.Contains(string(out.Stderr), "SECRET") {
				t.Fatalf("Git output %v, %v", out, err)
			}
			view, ok := targets.View("win", core.StorageConnectionOf(&ssh))
			if !ok || view.UnattributedNoSpace == nil || *view.UnattributedNoSpace != "No space left on device" {
				t.Errorf("storage board: %+v", view)
			}
			if strings.Contains(logs.String(), "SECRET") || !strings.Contains(logs.String(), "clone project") || !strings.Contains(logs.String(), path) {
				t.Errorf("log: %s", logs.String())
			}
		})
	}
}
