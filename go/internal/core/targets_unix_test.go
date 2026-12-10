//go:build unix

// Port of the executor tests in mj-core/src/targets.rs (Rust:
// #[cfg(all(test, unix))] mod executor_tests and mod fake_ssh).

package core

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// fastRetriesLock: the retry backoff override is process-wide, so tests
// that shorten it take turns: one test restoring the real delay mid-run
// would stretch another's retries past its deadline.
var fastRetriesLock sync.Mutex

// fastRetries shortens the SSH retry backoff until closed (Rust:
// fake_ssh::FastRetries).
type fastRetries struct{}

func newFastRetries() *fastRetries {
	fastRetriesLock.Lock()
	delay := 5 * time.Millisecond
	SetSSHRetryBackoffForTest(&delay)
	return &fastRetries{}
}

func (*fastRetries) close() {
	SetSSHRetryBackoffForTest(nil)
	SetSSHPersistentRefusalForTest(nil)
	fastRetriesLock.Unlock()
}

// fakeSSH is a stand-in `ssh` for tests: a script on PATH that refuses the
// first attempts as a plan says and otherwise runs the remote command line
// in a shell, as the remote side would, so the start marker is printed by
// the real line.
type fakeSSH struct {
	directory string
}

// newFakeSSH: plan has one word per attempt: `refuse-session`,
// `refuse-auth`, `refuse-session-late-stderr` (closes stdout first and
// prints the refusal to stderr moments later), `warn-then-run` (prints an
// ssh warning to stderr before the session starts, then runs), or
// `run-then-255` (runs the command, then fails like a dropped connection).
// Attempts past the plan just run.
func newFakeSSH(t *testing.T, plan []string) *fakeSSH {
	t.Helper()
	return newFakeSSHWithRunner(t, plan, `exec sh -c "$last"`)
}

// newFakeWindowsSSH is a fake whose host is Windows: `cmd.exe` prints the
// start marker with `echo`, so its line ends in `\r\n`. The command it runs
// counts its stdin (`wc -c`), and only a line that starts with the `echo`
// marker is accepted.
func newFakeWindowsSSH(t *testing.T, plan []string) *fakeSSH {
	t.Helper()
	return newFakeSSHWithRunner(t, plan, `case "$last" in
      "echo MJOLNIR-SSH-SESSION-STARTED& "*) ;;
      *) echo "no start marker: $last" >&2; exit 97 ;;
    esac
    printf 'MJOLNIR-SSH-SESSION-STARTED\r\n'
    exec wc -c`)
}

func newFakeSSHWithRunner(t *testing.T, plan []string, runner string) *fakeSSH {
	t.Helper()
	directory := t.TempDir()
	script := `#!/bin/sh
dir=$(dirname "$0")
count=$(cat "$dir/attempts" 2>/dev/null || echo 0)
echo $((count + 1)) > "$dir/attempts"
for last; do :; done
case "$(sed -n "$((count + 1))p" "$dir/plan")" in
  refuse-session)
    echo 'mux_client_request_session: session request failed: Session open refused by peer' >&2
    exit 255 ;;
  refuse-session-late-stderr)
    exec >&-
    sleep 0.3
    echo 'mux_client_request_session: session request failed: Session open refused by peer' >&2
    exit 255 ;;
  refuse-auth)
    echo 'kex_exchange_identification: Connection closed by 10.0.0.1 port 22' >&2
    exit 255 ;;
  warn-then-run)
    echo "Warning: Permanently added 'fake-host' to the list of known hosts." >&2
    sleep 0.3
    exec sh -c "$last" ;;
  run-then-255)
    sh -c "$last"
    echo 'Read from remote host fake-host: Connection reset by peer' >&2
    exit 255 ;;
  *) RUNNER ;;
esac
`
	script = strings.Replace(script, "RUNNER", runner, 1)
	if err := os.WriteFile(filepath.Join(directory, "ssh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "plan"), []byte(strings.Join(plan, "\n")), 0o644); err != nil {
		t.Fatal(err)
	}
	return &fakeSSH{directory: directory}
}

// windowsCommand is a direct command on the fake Windows host (see
// newFakeWindowsSSH).
func (f *fakeSSH) windowsCommand(args []string) CommandSpec {
	ssh := SshTarget{Destination: "fake-host", Os: SshHostOsWindows}
	command := SSHWindowsDirectCommand(SshTrafficClassControl, &ssh, args).WithPurpose("run through the fake Windows ssh")
	command.Env["PATH"] = f.directory + ":" + os.Getenv("PATH")
	return command
}

// command is an `ssh` session command for remote on the fake host.
func (f *fakeSSH) command(remote []string) CommandSpec {
	ssh := SshTarget{Destination: "fake-host"}
	command := SSHCommand(SshTrafficClassControl, &ssh, remote).WithPurpose("run through the fake ssh")
	command.Env["PATH"] = f.directory + ":" + os.Getenv("PATH")
	return command
}

func (f *fakeSSH) attempts(t *testing.T) uint32 {
	t.Helper()
	text, err := os.ReadFile(filepath.Join(f.directory, "attempts"))
	if err != nil {
		return 0
	}
	count, err := strconv.ParseUint(strings.TrimSpace(string(text)), 10, 32)
	if err != nil {
		t.Fatalf("attempt count: %v", err)
	}
	return uint32(count)
}

func TestCheckedCommandOutputReportsCdiGpuRemediation(t *testing.T) {
	command := NewCommandSpec("podman", nil).WithPurpose("start container")
	for _, testCase := range []struct {
		stderr   string
		expected bool
	}{
		{"CDI nvidia.com/gpu missing", true},
		{"unrelated failure", false},
	} {
		_, err := CheckedCommandOutput(&command, CommandOutput{Status: 1, Stdout: []byte{}, Stderr: []byte(testCase.stderr)})
		if err == nil {
			t.Fatalf("%q: a failed command succeeded", testCase.stderr)
		}
		if got := strings.Contains(err.Error(), "sudo nvidia-ctk cdi generate"); got != testCase.expected {
			t.Fatalf("%q: hint %t, want %t: %v", testCase.stderr, got, testCase.expected, err)
		}
	}
}

func TestStepScriptReportsPartialFailureAndRunsCleanup(t *testing.T) {
	directory := t.TempDir()
	cleaned := filepath.Join(directory, "cleanup 'with spaces")
	skipped := filepath.Join(directory, "must not run")
	argv := StepScript([]CommandStep{
		NewCommandStep("absent Git key", []string{"sh", "-c", "exit 5"}).AcceptedStatuses(0, 5),
		NewCommandStep("failing middle step", []string{"sh", "-c", "echo precise-error >&2; exit 7"}),
		NewCommandStep("later operation", []string{"touch", skipped}),
		NewCommandStep("remove staging", []string{"touch", cleaned}).Cleanup(),
		NewCommandStep("optional cleanup", []string{"sh", "-c", "echo cleanup-error >&2; exit 9"}).BestEffortCleanup(),
	})
	command := NewCommandSpec(argv[0], argv[1:]).WithPurpose("batch")
	output, err := ProcessExecutor{}.Execute(&command)
	if err != nil {
		t.Fatal(err)
	}
	if output.Status != 7 {
		t.Fatalf("status %d", output.Status)
	}
	warnings := StepScriptWarnings(&output)
	if len(warnings) != 1 {
		t.Fatalf("warnings %v", warnings)
	}
	if !strings.Contains(warnings[0], "optional cleanup failed with status 9") || !strings.Contains(warnings[0], "cleanup-error") {
		t.Fatalf("warning %q", warnings[0])
	}
	_, err = CheckedCommandOutput(&command, output)
	if err == nil || !strings.HasPrefix(err.Error(), "failing middle step failed with status 7: precise-error") {
		t.Fatalf("%v", err)
	}
	if _, err := os.Stat(cleaned); err != nil {
		t.Fatalf("cleanup did not run: %v", err)
	}
	if _, err := os.Stat(skipped); err == nil {
		t.Fatal("a step after the failure ran")
	}

	// Cleanup failure remains visible even after successful publication.
	argv = StepScript([]CommandStep{
		NewCommandStep("optional discard", []string{"sh", "-c", "echo discard-error >&2; exit 9"}).BestEffortCleanup(),
	})
	command = NewCommandSpec(argv[0], argv[1:])
	output, err = ProcessExecutor{}.Execute(&command)
	if err != nil {
		t.Fatal(err)
	}
	if output.Status != 0 {
		t.Fatalf("status %d", output.Status)
	}
	if got := StepScriptWarnings(&output); !slices.Equal(got, []string{"optional discard failed with status 9: discard-error"}) {
		t.Fatalf("warnings %q", got)
	}
}

// Hard-won: leaked exec records: a broken SSH pipe killed the attached client.
func TestContainerExecDrainPreservesStreamsStdinAndStatus(t *testing.T) {
	temp := t.TempDir()
	fake := filepath.Join(temp, "podman")
	// Never exec a file this multi-threaded test just wrote (ETXTBSY).
	InstallFakeCommand(temp, "podman", "shift 3\ncat\nprintf 'stderr bytes\\n' >&2\nexit \"$1\"\n")
	for _, status := range []int{0, 37, 23, 255} {
		plain := NewCommandSpec(fake, []string{"exec", "-i", "ctr", strconv.Itoa(status)})
		wrapped := DrainedContainerExec(fake, "ctr", []string{strconv.Itoa(status)})
		input := bytes.Repeat([]byte{'x'}, 204800)
		expected, err := ProcessExecutor{}.ExecuteWithStdin(&plain, bytes.NewReader(input))
		if err != nil {
			t.Fatal(err)
		}
		actual, err := ProcessExecutor{}.ExecuteWithStdin(&wrapped, bytes.NewReader(input))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(actual.Stdout, expected.Stdout) || !bytes.Equal(actual.Stderr, expected.Stderr) || actual.Status != expected.Status {
			t.Fatalf("status %d: drained %d/%q differs from plain %d/%q", status, actual.Status, actual.Stderr, expected.Status, expected.Stderr)
		}
		if len(actual.Stdout) != len(input) {
			t.Fatalf("stdout length %d", len(actual.Stdout))
		}
		argv := append([]string{wrapped.Program}, wrapped.Args...)
		marked := NewCommandSpec("sh", []string{"-c", withStartMarker(RemoteCommandLine(argv))})
		markedOutput, err := ProcessExecutor{}.ExecuteWithStdin(&marked, bytes.NewReader(input))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(markedOutput.Stdout, append([]byte(SSHStartMarker), actual.Stdout...)) {
			t.Fatal("the marked stdout is not the marker and the drained stdout")
		}
		if !bytes.Equal(markedOutput.Stderr, actual.Stderr) || markedOutput.Status != actual.Status {
			t.Fatalf("marked %d/%q differs from drained %d/%q", markedOutput.Status, markedOutput.Stderr, actual.Status, actual.Stderr)
		}
	}
}

// Hard-won: leaked exec records: output cancellation must let the client exit normally.
// Hard-won: 1e324ede0: BSD head rejects zero-byte readers in this fixture.
func TestContainerExecDrainSurvivesClosedDownstreamPipes(t *testing.T) {
	temp := t.TempDir()
	fake := filepath.Join(temp, "podman")
	InstallFakeCommand(temp, "podman",
		"set -e\nshift 3\nhead -c 204800 /dev/zero\nhead -c 204800 /dev/zero >&2\nprintf done > \"$1\"\n")
	marker := filepath.Join(temp, "normal-exit")
	wrapped := DrainedContainerExec(fake, "ctr", []string{marker})
	argv := append([]string{wrapped.Program}, wrapped.Args...)
	line := fmt.Sprintf("{ %s 2>&1 1>&3 | true; } 3>&1 | true", RemoteCommandLine(argv))
	command := NewCommandSpec("sh", []string{"-c", line})
	result, err := ProcessExecutor{}.Execute(&command)
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != 0 {
		t.Fatalf("status %d", result.Status)
	}
	if text, err := os.ReadFile(marker); err != nil || string(text) != "done" {
		t.Fatalf("marker %q, %v", text, err)
	}
}

// waitForDescendantExit waits up to two seconds for pid to be gone or a
// zombie, killing it and failing otherwise.
func waitForDescendantExit(t *testing.T, pid int, failure string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		state, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
		if err != nil {
			return
		}
		if index := strings.LastIndex(string(state), ") "); index >= 0 && strings.HasPrefix(string(state)[index+2:], "Z") {
			return
		}
		if time.Now().After(deadline) {
			// Do not leave the fixture behind when the regression fails.
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Fatal(failure)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func readPID(t *testing.T, path string) int {
	t.Helper()
	text, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(text)))
	if err != nil {
		t.Fatal(err)
	}
	return pid
}

func TestSuccessfulCommandsStopDescendantsThatClosedTheirPipes(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("reads /proc")
	}
	for _, streamed := range []bool{false, true} {
		pidFile := filepath.Join(t.TempDir(), "descendant")
		command := NewCommandSpec("sh", []string{
			"-c",
			"cat >/dev/null; head -c 131072 /dev/zero; sleep 60 </dev/null >/dev/null 2>&1 & echo $! > \"$1\"",
			"owned-descendant", pidFile,
		})
		executor := CancellableProcessExecutorWithTimeout(5 * time.Second)
		var output CommandOutput
		var err error
		if streamed {
			output, err = executor.ExecuteWithStdin(&command, bytes.NewReader(bytes.Repeat([]byte{'x'}, 256*1024)))
		} else {
			output, err = executor.Execute(&command)
		}
		if err != nil {
			t.Fatal(err)
		}
		if len(output.Stdout) != 131072 {
			t.Fatalf("stdout length %d", len(output.Stdout))
		}
		pid := readPID(t, pidFile)
		waitForDescendantExit(t, pid, fmt.Sprintf("successful command left descendant %d running (streamed=%v)", pid, streamed))
	}
}

// B-2 at the executor: a backgrounded descendant that holds the output pipes
// must not hold the completed command past the drain.
// Hard-won: c86b2123: A target command stayed Running until a background descendant closed inherited pipes.
func TestCommandsCompleteAtLeaderExitWhenADescendantHoldsThePipes(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("reads /proc")
	}
	for _, streamed := range []bool{false, true} {
		pidFile := filepath.Join(t.TempDir(), "descendant")
		command := NewCommandSpec("sh", []string{
			"-c", "sleep 300 & echo $! > \"$1\"; echo hi; exit 3", "held-pipes", pidFile,
		})
		executor := CancellableProcessExecutorWithTimeout(30 * time.Second)
		started := time.Now()
		var output CommandOutput
		var err error
		if streamed {
			output, err = executor.ExecuteWithStdin(&command, bytes.NewReader([]byte("input")))
		} else {
			output, err = executor.Execute(&command)
		}
		if err != nil {
			t.Fatal(err)
		}
		if elapsed := time.Since(started); elapsed >= 5*time.Second {
			t.Fatalf("streamed=%v took %v", streamed, elapsed)
		}
		if output.Status != 3 || string(output.Stdout) != "hi\n" {
			t.Fatalf("status %d stdout %q", output.Status, output.Stdout)
		}
		pid := readPID(t, pidFile)
		waitForDescendantExit(t, pid, fmt.Sprintf("completed command left descendant %d (streamed=%v)", pid, streamed))
	}
}

func TestStreamedDeadlineSurvivesLeaderExitAndInheritedPipes(t *testing.T) {
	command := NewCommandSpec("sh", []string{
		"-c", "head -c 131072 /dev/zero; cat >/dev/null; (trap '' TERM; sleep 60) & exit 0",
	})
	started := time.Now()
	_, err := CancellableProcessExecutorWithTimeout(300*time.Millisecond).
		ExecuteWithStdin(&command, bytes.NewReader(bytes.Repeat([]byte{'x'}, 256*1024)))
	if err == nil || !strings.Contains(err.Error(), "timed out after 0.3 s while") {
		t.Fatalf("%v", err)
	}
	if time.Since(started) >= 5*time.Second {
		t.Fatal("the deadline did not end the command")
	}
}

func TestExecutorDeadlinesNameTheDurationAndPurposeWithoutRelabellingCancellation(t *testing.T) {
	command := NewCommandSpec("sh", []string{"-c", "sleep 30"}).WithPurpose("stage a worker")
	_, err := CancellableProcessExecutorWithTimeout(50 * time.Millisecond).Execute(&command)
	if err == nil || err.Error() != "timed out after 0.05 s while stage a worker" {
		t.Fatalf("%v", err)
	}
	cancelled := new(atomic.Bool)
	cancelled.Store(true)
	_, err = NewCancellableProcessExecutor(cancelled).WithDeadline(0).Execute(&command)
	if err == nil || err.Error() != "operation cancelled while stage a worker" {
		t.Fatalf("%v", err)
	}
}

func TestCleanupTimeoutReplacesAnExpiredDeadlineAndKeepsSharedCancellation(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "completed")
	command := NewCommandSpec("sh", []string{"-c", "printf ran > \"$1\"", "cleanup-deadline", marker})
	cancelled := new(atomic.Bool)
	executor := NewCancellableProcessExecutor(cancelled).WithDeadline(0)

	output, err := executor.ExecuteCleanupWithTimeout(&command, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if output.Status != 0 {
		t.Fatalf("status %d", output.Status)
	}
	if text, err := os.ReadFile(marker); err != nil || string(text) != "ran" {
		t.Fatalf("marker %q, %v", text, err)
	}

	cancelled.Store(true)
	_, err = executor.ExecuteCleanupWithTimeout(&command, 5*time.Second)
	if err == nil || !strings.Contains(err.Error(), "operation cancelled") {
		t.Fatalf("%v", err)
	}
}

// flakySSHScript is a stand-in for `ssh` that is refused by the server on
// its first calls and connects on the next, the way a host at its
// `MaxStartups` ceiling behaves once the daemon's burst drains.
//
// The count is written to a scratch file and renamed into place, so a
// deadline that kills the script mid-write never leaves an empty counter.
func flakySSHScript(directory string, refusals uint32) CommandSpec {
	counter := filepath.Join(directory, "attempts")
	script := fmt.Sprintf("count=$(cat %[1]s 2>/dev/null || echo 0)\n"+
		"echo $((count + 1)) > %[1]s.tmp && mv %[1]s.tmp %[1]s\n"+
		"if [ \"$count\" -lt %[2]d ]; then\n"+
		"echo 'kex_exchange_identification: Connection closed by 10.0.0.1 port 22' >&2\n"+
		"exit 255\n"+
		"fi\n"+
		"echo connected\n", counter, refusals)
	return NewCommandSpec("sh", []string{"-c", script}).
		WithSSHDestination("build@10.0.0.1").
		WithPurpose("run the flaky SSH fixture")
}

func flakyAttempts(t *testing.T, directory string) uint32 {
	t.Helper()
	text, err := os.ReadFile(filepath.Join(directory, "attempts"))
	if err != nil {
		t.Fatalf("the fixture records its attempts: %v", err)
	}
	count, err := strconv.ParseUint(strings.TrimSpace(string(text)), 10, 32)
	if err != nil {
		t.Fatalf("attempt count is a number: %v", err)
	}
	return uint32(count)
}

// masterKilledOnce is an executor that models `ssh` masters and the
// sessions on them. The first session finds its master dead (it was killed
// after the ledger last checked it), which `ssh` reports the way a session
// guarded with `ProxyCommand=false` does.
type masterKilledOnce struct {
	CommandExecutorDefaults
	mu       sync.Mutex
	running  map[string]bool
	openers  int
	sessions [][]string
}

func (e *masterKilledOnce) PauseDeadline() *DeadlinePause { return DeadlinePauseNone() }

func (e *masterKilledOnce) CancellationRequestedWithoutDeadline() bool {
	return e.CancellationRequested()
}

func (e *masterKilledOnce) ExecuteWithoutDeadline(command *CommandSpec) (CommandOutput, error) {
	return e.Execute(command)
}

func (e *masterKilledOnce) ExecuteWithStdinWithoutDeadline(command *CommandSpec, input io.Reader) (CommandOutput, error) {
	return e.ExecuteWithStdin(command, input)
}

func (e *masterKilledOnce) ExecuteCleanup(command *CommandSpec) (CommandOutput, error) {
	return e.Execute(command)
}

func (e *masterKilledOnce) ExecuteCleanupWithTimeout(command *CommandSpec, _ time.Duration) (CommandOutput, error) {
	return e.ExecuteCleanup(command)
}

func (e *masterKilledOnce) Execute(command *CommandSpec) (CommandOutput, error) {
	reply := func(status int, stderr string) CommandOutput {
		return CommandOutput{Status: status, Stdout: []byte{}, Stderr: []byte(stderr)}
	}
	if command.SSHSession != nil {
		// A session. The first one arrives just after its master died.
		return withSSHRefusalRetry(command, e, nil, func(spawned *CommandSpec, _ *StartGate) (CommandOutput, error) {
			e.mu.Lock()
			defer e.mu.Unlock()
			e.sessions = append(e.sessions, append([]string{}, spawned.Args...))
			if len(e.sessions) == 1 {
				e.running = map[string]bool{}
				return reply(255, "Connection closed by UNKNOWN port 65535"), nil
			}
			return reply(0, ""), nil
		})
	}
	// The first session on a master the ledger just opened.
	if slices.Contains(command.Args, "ProxyCommand=false") {
		return reply(0, ""), nil
	}
	socket := ""
	for _, arg := range command.Args {
		if path, ok := strings.CutPrefix(arg, "ControlPath="); ok {
			socket = path
			break
		}
	}
	if socket == "" {
		panic("a master command names its socket")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	for i := 0; i+1 < len(command.Args); i++ {
		if command.Args[i] == "-O" && command.Args[i+1] == "check" {
			if e.running[socket] {
				return reply(0, ""), nil
			}
			return reply(255, ""), nil
		}
	}
	if !slices.Contains(command.Args, "ControlMaster=yes") {
		panic(fmt.Sprintf("an opener: %v", command.Args))
	}
	e.openers++
	if e.running == nil {
		e.running = map[string]bool{}
	}
	e.running[socket] = true
	return reply(0, ""), nil
}

func TestASessionWhoseMasterDiedIsRetriedOnAReopenedMaster(t *testing.T) {
	fast := newFastRetries()
	defer fast.close()
	socketDir, err := os.MkdirTemp("/tmp", "mj-sockets")
	if err != nil {
		t.Fatalf("short socket directory: %v", err)
	}
	defer os.RemoveAll(socketDir)
	SetSSHConnectionSharingForTest(&SshSharingForTest{Kind: SshSharingForTestDirectory, Directory: socketDir})
	ssh := SshTarget{Destination: "master-killed-once-host"}
	executor := &masterKilledOnce{}
	command := SSHCommand(SshTrafficClassControl, &ssh, []string{"true"})
	output, err := executor.Execute(&command)
	SetSSHConnectionSharingForTest(nil)

	if err != nil {
		t.Fatalf("the retry succeeds: %v", err)
	}
	if output.Status != 0 {
		t.Fatalf("status %d", output.Status)
	}
	if len(executor.sessions) != 2 {
		t.Fatalf("sessions %v", executor.sessions)
	}
	if executor.openers != 2 {
		t.Fatalf("the retry reopens the master instead of trusting the earlier check: %d openers", executor.openers)
	}
	for _, args := range executor.sessions {
		if len(args) < 6 || args[5] != "ProxyCommand=false" {
			t.Fatalf("%v", args)
		}
	}
}

// Hard-won: e6ed54ed: sshd MaxStartups rejected concurrent session handshakes and users saw dead workers and failed closes.
func TestATransportRejectedSshCommandIsRetriedOnceAndThenSucceeds(t *testing.T) {
	fast := newFastRetries()
	defer fast.close()
	directory := t.TempDir()
	command := flakySSHScript(directory, 1)

	output, err := ProcessExecutor{}.Execute(&command)
	if err != nil {
		t.Fatalf("the retry must reach the successful attempt: %v", err)
	}
	if output.Status != 0 || strings.TrimSpace(string(output.Stdout)) != "connected" {
		t.Fatalf("status %d stdout %q", output.Status, output.Stdout)
	}
	if got := flakyAttempts(t, directory); got != 2 {
		t.Fatalf("attempts %d", got)
	}
}

// Hard-won: e6ed54ed: sshd MaxStartups rejected remote operations during daemon startup and they were falsely reported as failed.
func TestTheCancellableExecutorAlsoRetriesATransportRejection(t *testing.T) {
	fast := newFastRetries()
	defer fast.close()
	directory := t.TempDir()
	command := flakySSHScript(directory, 1)

	output, err := NewCancellableProcessExecutor(new(atomic.Bool)).Execute(&command)
	if err != nil {
		t.Fatalf("the retry must reach the successful attempt: %v", err)
	}
	if output.Status != 0 {
		t.Fatalf("status %d", output.Status)
	}
	if got := flakyAttempts(t, directory); got != 2 {
		t.Fatalf("attempts %d", got)
	}
}

// A host at its `MaxStartups` ceiling can keep dropping connections for
// longer than any fixed budget. The command never ran, so a caller that can
// be cancelled keeps coming back until it gets in.
func TestACancellableCallerRetriesPreAuthenticationRefusalsUntilItGetsIn(t *testing.T) {
	fast := newFastRetries()
	defer fast.close()
	directory := t.TempDir()
	command := flakySSHScript(directory, 7)

	output, err := NewCancellableProcessExecutor(new(atomic.Bool)).Execute(&command)
	if err != nil {
		t.Fatalf("the seventh attempt gets in: %v", err)
	}
	if output.Status != 0 {
		t.Fatalf("status %d", output.Status)
	}
	if got := flakyAttempts(t, directory); got != 8 {
		t.Fatalf("attempts %d", got)
	}
}

// A permanent block (a firewall or gateway that always closes the
// connection) looks like `MaxStartups`. The retries end at the caller's
// deadline when it has one, and after the persistent-refusal bound for every
// caller, cancellable or not, with an error that names the host and the
// possible causes.
// Hard-won: 5cb64e019: pre-authentication refusals were retried until cancellation, so a cancellable caller with no deadline (Move, session creation) retried a permanent block forever.
func TestPreAuthenticationRetriesEndAtTheDeadlineOrTheTimeBound(t *testing.T) {
	fast := newFastRetries()
	defer fast.close()
	directory := t.TempDir()
	command := flakySSHScript(directory, ^uint32(0))
	_, err := CancellableProcessExecutorWithTimeout(2 * time.Second).Execute(&command)
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("a server that never lets the command in ends at the deadline: %v", err)
	}
	if got := flakyAttempts(t, directory); got <= 3 {
		t.Fatalf("attempts %d", got)
	}

	bound := 400 * time.Millisecond
	SetSSHPersistentRefusalForTest(&bound)
	for _, cancellable := range []bool{true, false} {
		directory := t.TempDir()
		command := flakySSHScript(directory, ^uint32(0))
		started := time.Now()
		var err error
		if cancellable {
			_, err = NewCancellableProcessExecutor(new(atomic.Bool)).Execute(&command)
		} else {
			_, err = ProcessExecutor{}.Execute(&command)
		}
		if err == nil {
			t.Fatal("a server that never lets the command in fails after the bound")
		}
		message := err.Error()
		elapsed := time.Since(started)
		if elapsed >= 10*time.Second {
			t.Fatal(message)
		}
		for _, needle := range []string{"build@10.0.0.1", "MaxStartups", "firewall", "kex_exchange"} {
			if !strings.Contains(message, needle) {
				t.Fatalf("%s missing: %s", needle, message)
			}
		}
		// Each attempt spawns several processes, so how many fit in the
		// bound depends on the machine. Check that the caller retried and
		// that the bound, not an attempt count, ended the retries.
		if got := flakyAttempts(t, directory); got < 2 {
			t.Fatalf("cancellable: %v, retried within the bound: %d attempts", cancellable, got)
		}
		if elapsed < bound {
			t.Fatalf("cancellable: %v, stopped before the bound after %v", cancellable, elapsed)
		}
	}
}

// A fail-fast probe (target validation, `mj doctor`) fails within its own
// connect timeout when the server closes every connection before
// authentication, instead of retrying for the persistent-refusal bound of a
// minute like a command that has to get in.
// Hard-won: ca6580092: probes retried pre-authentication refusals for the full 60 s bound.
func TestAProbeGivesARefusalNoMoreTimeThanItsConnectTimeout(t *testing.T) {
	fast := newFastRetries()
	defer fast.close()
	directory := t.TempDir()
	command := flakySSHScript(directory, ^uint32(0))
	command.SSHSessionProbe = true
	started := time.Now()
	_, err := ProcessExecutor{}.Execute(&command)
	if err == nil {
		t.Fatal("a server that always closes fails the probe")
	}
	elapsed := time.Since(started)
	message := err.Error()
	if !strings.Contains(message, "build@10.0.0.1") || !strings.Contains(message, "firewall") {
		t.Fatal(message)
	}
	if elapsed < 3*time.Second || elapsed >= 15*time.Second {
		t.Fatalf("%v", elapsed)
	}
	if got := flakyAttempts(t, directory); got <= 3 {
		t.Fatalf("retried within the bound: %d attempts", got)
	}
}

// Pins both defects of an exit-255 rule without a start proof: a command
// that ran and printed its marker, then lost its connection (exit 255 with
// "Connection reset" on stderr), was retried as a transport rejection and so
// could run twice.
// Hard-won: 5cb64e019: exit 255 after the command started was retried as a refusal.
func TestASessionThatPrintedTheMarkerIsNeverRetriedEvenAtExit255(t *testing.T) {
	fast := newFastRetries()
	defer fast.close()
	SetSSHConnectionSharingForTest(&SshSharingForTest{Kind: SshSharingForTestDisabled})
	defer SetSSHConnectionSharingForTest(nil)
	for _, cancellable := range []bool{false, true} {
		fake := newFakeSSH(t, []string{"run-then-255"})
		command := fake.command([]string{"echo", "ran"})
		var output CommandOutput
		var err error
		if cancellable {
			output, err = NewCancellableProcessExecutor(new(atomic.Bool)).Execute(&command)
		} else {
			output, err = ProcessExecutor{}.Execute(&command)
		}
		if err != nil {
			t.Fatalf("ssh runs: %v", err)
		}
		if output.Status != 255 {
			t.Fatalf("status %d", output.Status)
		}
		if string(output.Stdout) != "ran\n" {
			t.Fatalf("the marker is stripped: %q", output.Stdout)
		}
		if got := fake.attempts(t); got != 1 {
			t.Fatalf("cancellable: %v: %d attempts", cancellable, got)
		}
	}
}

// A streamed command the server refuses is retried like any other, and the
// whole input (more than a pipe buffers) arrives once, on the attempt that
// started: nothing is read from the caller's stream before that.
// Hard-won: 5cb64e019: streamed commands returned the refusal instead of retrying.
func TestARefusedStreamedCommandIsRetriedAndReceivesAllItsInputOnce(t *testing.T) {
	fast := newFastRetries()
	defer fast.close()
	SetSSHConnectionSharingForTest(&SshSharingForTest{Kind: SshSharingForTestDisabled})
	defer SetSSHConnectionSharingForTest(nil)
	payload := bytes.Repeat([]byte{'x'}, 300*1024)
	for _, cancellable := range []bool{false, true} {
		fake := newFakeSSH(t, []string{"refuse-session", "refuse-auth"})
		var mu sync.Mutex
		var activity []CommandActivity
		command := fake.command([]string{"wc", "-c"}).Observe(func(event CommandActivity) {
			mu.Lock()
			activity = append(activity, event)
			mu.Unlock()
		})
		input := bytes.NewReader(payload)
		var output CommandOutput
		var err error
		if cancellable {
			output, err = NewCancellableProcessExecutor(new(atomic.Bool)).ExecuteWithStdin(&command, input)
		} else {
			output, err = ProcessExecutor{}.ExecuteWithStdin(&command, input)
		}
		if err != nil {
			t.Fatalf("the third attempt starts: %v", err)
		}
		if output.Status != 0 {
			t.Fatalf("status %d: %s", output.Status, output.Stderr)
		}
		if strings.TrimSpace(string(output.Stdout)) != strconv.Itoa(len(payload)) {
			t.Fatalf("stdout %q", output.Stdout)
		}
		if got := fake.attempts(t); got != 3 {
			t.Fatalf("cancellable: %v: %d attempts", cancellable, got)
		}
		mu.Lock()
		events := activity
		mu.Unlock()
		if len(events) < 2 || events[0].Kind != CommandActivityStdinStarted || events[len(events)-1].Kind != CommandActivityStdinFinished {
			t.Fatal("only the admitted attempt should report stdin activity")
		}
		writes := events[1 : len(events)-1]
		total := 0
		for _, event := range writes {
			if event.Kind != CommandActivityStdinBytes {
				t.Fatal("unexpected activity inside the admitted attempt")
			}
			total += event.Bytes
		}
		if len(writes) <= 1 {
			t.Fatalf("%d writes", len(writes))
		}
		if total != len(payload) {
			t.Fatalf("%d bytes reported", total)
		}
	}
}

// A Windows upload waits for its session's start marker like a POSIX one
// (`cmd.exe` prints it with a `\r\n`), so a refusal that came first never
// consumed the caller's stream: the archive reaches `tar.exe` whole.
func TestARefusedWindowsUploadIsRetriedAndReceivesAllItsInputOnce(t *testing.T) {
	fast := newFastRetries()
	defer fast.close()
	SetSSHConnectionSharingForTest(&SshSharingForTest{Kind: SshSharingForTestDisabled})
	defer SetSSHConnectionSharingForTest(nil)
	payload := make([]byte, 300*1024)
	for index := range payload {
		payload[index] = byte(index % 251)
	}
	fake := newFakeWindowsSSH(t, []string{"refuse-session", "refuse-auth"})
	command := fake.windowsCommand([]string{`C:\Windows\System32\tar.exe`, "-xf", "-"})
	output, err := ProcessExecutor{}.ExecuteWithStdin(&command, bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("the third attempt starts: %v", err)
	}
	if output.Status != 0 {
		t.Fatalf("status %d: %s", output.Status, output.Stderr)
	}
	// `wc -c` counts what arrived; the marker and its `\r` were stripped.
	if strings.TrimSpace(string(output.Stdout)) != strconv.Itoa(len(payload)) {
		t.Fatalf("stdout %q", output.Stdout)
	}
	if got := fake.attempts(t); got != 3 {
		t.Fatalf("%d attempts", got)
	}
}

// Hard-won: #1583: a command still running after EOF was reported as a stalled stdin stream.
func TestStreamedStdinFinishesBeforeTheCommandExits(t *testing.T) {
	cancelled := new(atomic.Bool)
	executor := NewCancellableProcessExecutor(cancelled)
	finished := make(chan struct{}, 1)
	command := NewCommandSpec("sh", []string{"-c", "cat >/dev/null; sleep 600"}).Observe(func(event CommandActivity) {
		if event.Kind == CommandActivityStdinFinished {
			select {
			case finished <- struct{}{}:
			default:
			}
		}
	})
	outcome := make(chan error, 1)
	go func() {
		_, err := executor.ExecuteWithStdin(&command, bytes.NewReader(bytes.Repeat([]byte{'x'}, 128*1024)))
		outcome <- err
	}()
	var ended bool
	select {
	case <-finished:
		ended = true
	case <-time.After(10 * time.Second):
	}
	pending := len(outcome) == 0
	cancelled.Store(true)
	err := <-outcome
	if !ended {
		t.Fatal("stdin completion should arrive while the command is still running")
	}
	if !pending {
		t.Fatal("the command finished before cancellation")
	}
	if err == nil || !strings.Contains(err.Error(), "cancelled") {
		t.Fatalf("%v", err)
	}
}

func TestProcessExecutorStreamsStdoutLargerThanAPipeBuffer(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "output")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	command := NewCommandSpec("head", []string{"-c", "131072", "/dev/zero"})
	result, err := ExecuteCommandToFile(ProcessExecutor{}, &command, file)
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != 0 {
		t.Fatalf("status %d", result.Status)
	}
	if len(result.Stdout) != 0 {
		t.Fatalf("stdout %d bytes", len(result.Stdout))
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	received, err := io.ReadAll(file)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(received, make([]byte, 128*1024)) {
		t.Fatalf("received %d bytes", len(received))
	}
}

func TestSSHGzipRoundtripAndRefusalPreserveLargeInput(t *testing.T) {
	sharingTestLock.Lock()
	defer sharingTestLock.Unlock()
	fast := newFastRetries()
	defer fast.close()
	SetSSHConnectionSharingForTest(&SshSharingForTest{Kind: SshSharingForTestDisabled})
	defer SetSSHConnectionSharingForTest(nil)
	fake := newFakeSSH(t, []string{"refuse-session", "refuse-auth"})
	command := fake.command([]string{"cat"}).GzipSSHStdin().GzipSSHStdout()
	session, err := command.OpenSSHSession(ProcessExecutor{}, &SshWalk{})
	if err != nil {
		t.Fatal(err)
	}
	remote := session.Command().Args[len(session.Command().Args)-1]
	if !strings.HasPrefix(remote, withStartMarker("sh -c ")) {
		t.Fatal(remote)
	}
	input := bytes.Repeat([]byte{'x'}, 300*1024)
	output, err := ProcessExecutor{}.ExecuteWithStdin(&command, bytes.NewReader(input))
	if err != nil {
		t.Fatal(err)
	}
	if output.Status != 0 {
		t.Fatalf("status %d: %q", output.Status, output.Stderr)
	}
	if !bytes.Equal(output.Stdout, input) {
		t.Fatalf("stdout %d bytes", len(output.Stdout))
	}
	if got := fake.attempts(t); got != 3 {
		t.Fatalf("%d attempts", got)
	}
}

func TestSSHGzipWrappersFailClosedOnTruncationAndInnerExit(t *testing.T) {
	input := bytes.Repeat([]byte{'x'}, 300*1024)
	var compressed bytes.Buffer
	encoder, err := gzip.NewWriterLevel(&compressed, gzip.BestSpeed)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := encoder.Write(input); err != nil {
		t.Fatal(err)
	}
	if err := encoder.Close(); err != nil {
		t.Fatal(err)
	}
	wire := compressed.Bytes()
	if len(wire) >= len(input)/100 {
		t.Fatalf("%d compressed bytes", len(wire))
	}
	trailing := append(slices.Clone(wire), []byte("corrupt trailing data")...)
	gzipStdout := NewCommandSpec("ssh", nil).GzipSSHStdout()
	if _, err := decodeSSHOutput(&gzipStdout, CommandOutput{Status: 0, Stdout: trailing, Stderr: []byte{}}); err == nil {
		t.Fatal("trailing garbage was accepted")
	}
	errorOutput, err := decodeSSHOutput(&gzipStdout, CommandOutput{Status: 42, Stdout: []byte("remote error"), Stderr: []byte{}})
	if err != nil {
		t.Fatal(err)
	}
	if errorOutput.Status != 42 || string(errorOutput.Stdout) != "remote error" {
		t.Fatalf("%d %q", errorOutput.Status, errorOutput.Stdout)
	}
	for _, line := range []string{
		"cat",
		"cat; exit 42",
		"cat; exec false",
		"set -e; cat; false",
	} {
		wrapped := gzipSSHLine(line, true, false)
		command := NewCommandSpec("sh", []string{"-c", wrapped})
		output, err := ProcessExecutor{}.ExecuteWithStdin(&command, bytes.NewReader(wire[:len(wire)-8]))
		if err != nil {
			t.Fatal(err)
		}
		if output.Status == 0 {
			t.Fatalf("%s: a truncated stream succeeded", line)
		}
	}
	for _, line := range []string{"exit 42", "exec false", "set -e; false"} {
		wrapped := gzipSSHLine(line, false, true)
		command := NewCommandSpec("sh", []string{"-c", wrapped})
		output, err := ProcessExecutor{}.Execute(&command)
		if err != nil {
			t.Fatal(err)
		}
		if output.Status == 0 {
			t.Fatalf("%s: the inner failure was lost", line)
		}
	}
}

func TestFileOutputPreservesLargeSshStdoutAcrossRefusalsAndCancels(t *testing.T) {
	fast := newFastRetries()
	defer fast.close()
	SetSSHConnectionSharingForTest(&SshSharingForTest{Kind: SshSharingForTestDisabled})
	fake := newFakeSSH(t, []string{"refuse-session", "refuse-auth"})
	command := fake.command([]string{"sh", "-c", "head -c 307200 /dev/zero; printf diagnostic >&2"}).GzipSSHStdout()
	file, err := os.CreateTemp(t.TempDir(), "output")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if _, err := file.Write([]byte("old output that must be truncated")); err != nil {
		t.Fatal(err)
	}
	output, err := NewCancellableProcessExecutor(new(atomic.Bool)).ExecuteToFile(&command, file)
	if err != nil {
		t.Fatal(err)
	}
	if output.Status != 0 || len(output.Stdout) != 0 || string(output.Stderr) != "diagnostic" {
		t.Fatalf("status %d stdout %d bytes stderr %q", output.Status, len(output.Stdout), output.Stderr)
	}
	if info, err := file.Stat(); err != nil || info.Size() != 307200 {
		t.Fatalf("file size %v, %v", info, err)
	}
	if got := fake.attempts(t); got != 3 {
		t.Fatalf("%d attempts", got)
	}
	received, err := os.ReadFile(file.Name())
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(received, make([]byte, 307200)) {
		t.Fatal("the file does not hold the command's output")
	}
	SetSSHConnectionSharingForTest(nil)

	token, cancel := context.WithCancel(context.Background())
	defer cancel()
	executor := NewCancellableProcessExecutor(new(atomic.Bool)).WithCancellation(token)
	pendingFile, err := os.CreateTemp(t.TempDir(), "pending")
	if err != nil {
		t.Fatal(err)
	}
	defer pendingFile.Close()
	pending := make(chan error, 1)
	go func() {
		command := NewCommandSpec("sh", []string{"-c", "head -c 307200 /dev/zero; sleep 600"})
		_, err := executor.ExecuteToFile(&command, pendingFile)
		pending <- err
	}()
	deadline := time.Now().Add(10 * time.Second)
	for {
		info, err := os.Stat(pendingFile.Name())
		if err != nil {
			t.Fatal(err)
		}
		if info.Size() >= 307200 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("child did not produce its output")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	if err := <-pending; err == nil || !strings.Contains(err.Error(), "cancelled") {
		t.Fatalf("%v", err)
	}
}

// Hard-won: #1544: a failed output spool was observed only after the child exited.
func TestFileOutputFailureTerminatesAChildThatKeepsRunning(t *testing.T) {
	const child = "MJ_TEST_FETCH_WRITE_FAILURE"
	if os.Getenv(child) != "" {
		// Restrict only this test subprocess's regular-file writes. Pipe
		// writes are unaffected, so the producer can still fill stdout.
		signalIgnoreSIGXFSZ()
		limit := syscall.Rlimit{Cur: 128 * 1024, Max: 128 * 1024}
		if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &limit); err != nil {
			t.Fatal(err)
		}
		file, err := os.CreateTemp("", "mj-fetch-write-failure")
		if err != nil {
			t.Fatal(err)
		}
		defer os.Remove(file.Name())
		defer file.Close()
		command := NewCommandSpec("sh", []string{"-c", "head -c 1048576 /dev/zero; sleep 600"})
		_, err = NewCancellableProcessExecutor(new(atomic.Bool)).ExecuteToFile(&command, file)
		if !errors.Is(err, syscall.EFBIG) {
			t.Fatalf("%v", err)
		}
		return
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	command := NewCommandSpec(executable, []string{
		"-test.run", "^TestFileOutputFailureTerminatesAChildThatKeepsRunning$", "-test.v",
	})
	command.Env[child] = "1"
	output, err := CancellableProcessExecutorWithTimeout(10 * time.Second).Execute(&command)
	if err != nil {
		t.Fatal(err)
	}
	if output.Status != 0 {
		t.Fatalf("%s %s", output.Stdout, output.Stderr)
	}
}

// An `scp` exits 1, not ssh's 255, while relaying the refusal of the `ssh`
// it runs; the copy is still retried instead of failing.
// Hard-won: af9848339: scp's own exit status hid an SSH session refusal from the retry
func TestAnScpThatRelaysARefusedSessionIsRetried(t *testing.T) {
	fast := newFastRetries()
	defer fast.close()
	SetSSHConnectionSharingForTest(&SshSharingForTest{Kind: SshSharingForTestDisabled})
	defer SetSSHConnectionSharingForTest(nil)
	directory := t.TempDir()
	script := `#!/bin/sh
dir=$(dirname "$0")
count=$(cat "$dir/attempts" 2>/dev/null || echo 0)
echo $((count + 1)) > "$dir/attempts"
if [ "$count" -eq 0 ]; then
  echo 'mux_client_request_session: session request failed: Session open refused by peer' >&2
  echo 'scp: Connection closed' >&2
  exit 1
fi
exit 0
`
	InstallFakeCommand(directory, "scp", script)
	ssh := SshTarget{Destination: "fake-host"}
	command := SCPDownload(&ssh, "remote-file", "local-file")
	command.Env["PATH"] = directory + ":" + os.Getenv("PATH")

	output, err := ProcessExecutor{}.Execute(&command)
	if err != nil {
		t.Fatalf("scp runs: %v", err)
	}
	if output.Status != 0 {
		t.Fatalf("status %d", output.Status)
	}
	attempts, err := os.ReadFile(filepath.Join(directory, "attempts"))
	if err != nil || strings.TrimSpace(string(attempts)) != "2" {
		t.Fatalf("attempts %q, %v", attempts, err)
	}
}

// A caller's sensitive stdin is part of the command, so each attempt sends
// it afresh.
func TestSensitiveStdinIsSentAgainOnEachRetry(t *testing.T) {
	fast := newFastRetries()
	defer fast.close()
	SetSSHConnectionSharingForTest(&SshSharingForTest{Kind: SshSharingForTestDisabled})
	defer SetSSHConnectionSharingForTest(nil)
	fake := newFakeSSH(t, []string{"refuse-session"})
	command := fake.command([]string{"cat"}).WithSensitiveStdin([]byte("secret\n"))
	output, err := ProcessExecutor{}.Execute(&command)
	if err != nil {
		t.Fatalf("ssh runs: %v", err)
	}
	if string(output.Stdout) != "secret\n" {
		t.Fatalf("stdout %q", output.Stdout)
	}
	if got := fake.attempts(t); got != 2 {
		t.Fatalf("%d attempts", got)
	}
}

// Hard-won: #1671: closing SSH stdin before the mirror finishes cancels it.
func TestKeepStdinOpenAllowsNormalCompletion(t *testing.T) {
	command := NewCommandSpec("sh", []string{"-c", `
                exec 3<&0
                (while IFS= read -r _unused; do :; done; printf early-eof) <&3 &
                watcher=$!
                dd if=/dev/zero bs=1024 count=128 2>/dev/null
                sleep 0.1
                kill "$watcher" || exit 1
                wait "$watcher" 2>/dev/null || :
            `}).WithKeepStdinOpen()
	cancellable := NewCancellableProcessExecutor(new(atomic.Bool)).WithDeadline(5 * time.Second)
	for _, executor := range []CommandExecutor{ProcessExecutor{}, cancellable} {
		output, err := executor.Execute(&command)
		if err != nil {
			t.Fatal(err)
		}
		if output.Status != 0 || len(output.Stdout) != 128*1024 {
			t.Fatalf("status %d, %d bytes of stdout", output.Status, len(output.Stdout))
		}
	}
}

// Hard-won: #1671: killing the local SSH client first orphaned remote Git.
func TestKeepStdinOpenCancelWaitsForEOFCleanup(t *testing.T) {
	cleaned := filepath.Join(t.TempDir(), "cleaned")
	cancelled := new(atomic.Bool)
	command := NewCommandSpec("sh", []string{"-c", `
                sleep 60 &
                worker=$!
                trap 'wait "$worker" 2>/dev/null || :; printf "%s" "$worker" > "$1"; exit 0' TERM
                exec 3<&0
                (cat >/dev/null; kill -s TERM 0) <&3 &
                printf ready
                wait "$worker"
            `, "sh", cleaned}).WithKeepStdinOpen().WithStreamReply(func(bytes []byte) {
		if bytes != nil {
			cancelled.Store(true)
		}
	})
	_, err := NewCancellableProcessExecutor(cancelled).WithDeadline(5 * time.Second).Execute(&command)
	if err == nil || !strings.Contains(err.Error(), "cancelled") {
		t.Fatalf("%v", err)
	}
	if !cancelled.Load() {
		t.Fatal("the command never replied")
	}
	pid, err := os.ReadFile(cleaned)
	if err != nil {
		t.Fatal(err)
	}
	if !targetsProcessGone(t, string(pid)) {
		t.Fatalf("process %s survived", pid)
	}
}

// targetsProcessGone reports whether no process has the id pid: signal zero
// checks existence without sending a signal.
func targetsProcessGone(t *testing.T, pid string) bool {
	t.Helper()
	id, err := strconv.Atoi(pid)
	if err != nil {
		t.Fatal(err)
	}
	return errors.Is(syscall.Kill(id, 0), syscall.ESRCH)
}

// A local command that cleans up after EOF may need longer than the remote
// grace (a stalled write); cancellation must wait for it rather than kill it
// and skip its cleanup (#1813).
func TestExitOnStdinEOFCancelWaitsPastTheGraceForLocalCleanup(t *testing.T) {
	cleaned := filepath.Join(t.TempDir(), "cleaned")
	cancelled := new(atomic.Bool)
	stall := strconv.FormatFloat((targetsRemoteCancelGrace + time.Second).Seconds(), 'f', -1, 64)
	command := NewCommandSpec("sh", []string{"-c", `
                printf ready
                cat >/dev/null
                sleep "$2"
                : > "$1"
            `, "sh", cleaned, stall}).WithExitOnStdinEOF().WithStreamReply(func(bytes []byte) {
		if bytes != nil {
			cancelled.Store(true)
		}
	})
	_, err := NewCancellableProcessExecutor(cancelled).Execute(&command)
	if err == nil || !strings.Contains(err.Error(), "cancelled") {
		t.Fatalf("%v", err)
	}
	if _, err := os.Stat(cleaned); err != nil {
		t.Fatalf("the command was stopped before its cleanup: %v", err)
	}
}

func TestKeepStdinOpenCancelReapsAChildThatIgnoresEOF(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "pid")
	cancelled := new(atomic.Bool)
	command := NewCommandSpec("sh", []string{"-c", `printf '%s' "$$" > "$1"; printf ready; exec sleep 60`, "sh", pidFile}).
		WithKeepStdinOpen().
		WithStreamReply(func(bytes []byte) {
			if bytes != nil {
				cancelled.Store(true)
			}
		})
	started := time.Now()
	_, err := NewCancellableProcessExecutor(cancelled).WithDeadline(5 * time.Second).Execute(&command)
	if err == nil || !strings.Contains(err.Error(), "cancelled") {
		t.Fatalf("%v", err)
	}
	if !cancelled.Load() {
		t.Fatal("the command never replied")
	}
	if elapsed := time.Since(started); elapsed < targetsRemoteCancelGrace {
		t.Fatalf("cancelled after %v, before the %v grace", elapsed, targetsRemoteCancelGrace)
	}
	pid, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	if !targetsProcessGone(t, string(pid)) {
		t.Fatalf("process %s survived", pid)
	}
}

// failAfterReader yields remaining bytes of input, then fails as an
// upstream that disconnected mid-stream.
type failAfterReader struct{ remaining int }

func (r *failAfterReader) Read(buffer []byte) (int, error) {
	if r.remaining == 0 {
		return 0, errors.New("simulated upstream disconnect")
	}
	count := min(len(buffer), r.remaining)
	for index := range buffer[:count] {
		buffer[index] = 'x'
	}
	r.remaining -= count
	return count, nil
}

// A mid-stream stdin read error must kill the child before closing stdin so
// a length-less writer never publishes a truncated file on EOF.
func TestStreamedStdinReadErrorTerminatesChildBeforeEOF(t *testing.T) {
	published := filepath.Join(t.TempDir(), "published.bin")
	// The child reads stdin to EOF and only creates published.bin if it
	// sees EOF.
	script := fmt.Sprintf("cat >/dev/null && printf done > '%s'", published)
	sharingTestLock.Lock()
	defer sharingTestLock.Unlock()
	SetSSHConnectionSharingForTest(&SshSharingForTest{Kind: SshSharingForTestDisabled})
	defer SetSSHConnectionSharingForTest(nil)
	fake := newFakeSSH(t, nil)
	command := fake.command([]string{"sh", "-c", script}).GzipSSHStdin()
	executor := NewCancellableProcessExecutor(new(atomic.Bool))
	if _, err := executor.ExecuteWithStdin(&command, &failAfterReader{remaining: 128 * 1024}); err == nil {
		t.Fatal("expected stdin read error to fail command")
	}
	if _, err := os.Stat(published); err == nil {
		t.Fatal("child must be killed before seeing EOF on stdin read error")
	}
}

// blockingReader blocks its first Read until aborted, signalling entered
// once it blocks.
type blockingReader struct {
	aborted chan struct{}
	entered chan struct{}
	once    sync.Once
}

func newBlockingReader() *blockingReader {
	return &blockingReader{aborted: make(chan struct{}), entered: make(chan struct{})}
}

func (r *blockingReader) Read([]byte) (int, error) {
	r.once.Do(func() { close(r.entered) })
	<-r.aborted
	return 0, errors.New("stdin aborted")
}

func (r *blockingReader) abort() {
	select {
	case <-r.aborted:
	default:
		close(r.aborted)
	}
}

// After a person cancels an operation, its cleanup runs on the shutdown-only
// view: the person's cancel and an expired operation deadline no longer stop
// it, but daemon shutdown still does, in every way a command can run
// (captured, to a file, streamed stdin larger than a pipe buffer, without a
// deadline).
func TestShutdownOnlyViewSurvivesAPersonCancelAndStopsForShutdown(t *testing.T) {
	supervised := func(token context.Context) CancellableProcessExecutor {
		cancelled := new(atomic.Bool)
		cancelled.Store(true)
		return NewCancellableProcessExecutor(cancelled).
			WithShutdownCancellation(token).
			WithDeadline(0)
	}
	quick := NewCommandSpec("sh", []string{"-c", "printf ok"})

	// The person's cancel and the spent deadline stop the plain executor.
	token, cancel := context.WithCancel(context.Background())
	defer cancel()
	executor := supervised(token)
	if _, err := executor.Execute(&quick); err == nil {
		t.Fatal("the cancelled executor ran the command")
	}

	// The view still runs every kind of command to completion.
	view := NewShutdownOnly(executor)
	if view.CancellationRequested() {
		t.Fatal("the view reads a person's cancel as its own")
	}
	expectOK := func(output CommandOutput, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		if string(output.Stdout) != "ok" {
			t.Fatalf("stdout %q", output.Stdout)
		}
	}
	expectOK(view.Execute(&quick))
	expectOK(view.ExecuteWithoutDeadline(&quick))
	expectOK(view.ExecuteCleanup(&quick))
	file, err := os.CreateTemp(t.TempDir(), "output")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if _, err := view.ExecuteToFile(&quick, file); err != nil {
		t.Fatal(err)
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	written, err := io.ReadAll(file)
	if err != nil {
		t.Fatal(err)
	}
	if string(written) != "ok" {
		t.Fatalf("written %q", written)
	}
	archive := bytes.Repeat([]byte{7}, 300*1024)
	count := NewCommandSpec("sh", []string{"-c", "wc -c"})
	counted, err := view.ExecuteWithStdin(&count, bytes.NewReader(archive))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(counted.Stdout)); got != "307200" {
		t.Fatalf("counted %q", got)
	}

	// Shutdown arrives while a command is stalled; each path ends promptly
	// instead of waiting out the 30 s child.
	stalled := NewCommandSpec("sh", []string{"-c", "sleep 30"})
	shutDownSoon := func(cancel context.CancelFunc) chan struct{} {
		done := make(chan struct{})
		go func() {
			defer close(done)
			time.Sleep(300 * time.Millisecond)
			cancel()
		}()
		return done
	}
	started := time.Now()
	token, cancel = context.WithCancel(context.Background())
	defer cancel()
	executor = supervised(token)
	view = NewShutdownOnly(executor)
	canceller := shutDownSoon(cancel)
	_, err = view.Execute(&stalled)
	<-canceller
	if err == nil {
		t.Fatal("the stalled command finished")
	}
	if !view.CancellationRequested() {
		t.Fatal("shutdown does not read as cancellation on the view")
	}
	if !strings.Contains(err.Error(), "operation cancelled") {
		t.Fatalf("%v", err)
	}

	for run := range 3 {
		token, cancel := context.WithCancel(context.Background())
		executor := supervised(token)
		view := NewShutdownOnly(executor)
		canceller := shutDownSoon(cancel)
		var err error
		switch run {
		case 0:
			_, err = view.ExecuteWithoutDeadline(&stalled)
		case 1:
			output, createErr := os.CreateTemp(t.TempDir(), "stalled")
			if createErr != nil {
				t.Fatal(createErr)
			}
			_, err = view.ExecuteToFile(&stalled, output)
			output.Close()
		default:
			// The child never reads, so the writer blocks on a full pipe.
			_, err = view.ExecuteWithStdin(&stalled, bytes.NewReader(archive))
		}
		<-canceller
		cancel()
		if err == nil {
			t.Fatalf("path %d: the stalled command finished", run)
		}
		if !strings.Contains(err.Error(), "operation cancelled") {
			t.Fatalf("path %d: %v", run, err)
		}
	}
	if elapsed := time.Since(started); elapsed >= 20*time.Second {
		t.Fatalf("took %s", elapsed)
	}
}

// The cleanup bound applies on top of the shutdown-only view: it ignores a
// person's cancel, still stops for shutdown, and still times out a wedged
// command. On the unrestricted executor the same bound keeps the person's
// cancel.
func TestCleanupTimeoutBoundsTheShutdownOnlyViewWithoutLosingItsStops(t *testing.T) {
	quick := NewCommandSpec("sh", []string{"-c", "printf ok"})
	stalled := NewCommandSpec("sh", []string{"-c", "sleep 30"})
	cancelledExecutor := func(token context.Context) CancellableProcessExecutor {
		cancelled := new(atomic.Bool)
		cancelled.Store(true)
		return NewCancellableProcessExecutor(cancelled).
			WithShutdownCancellation(token).
			WithDeadline(0)
	}
	started := time.Now()

	// A person's cancel and the spent operation deadline do not apply.
	token, cancel := context.WithCancel(context.Background())
	defer cancel()
	executor := cancelledExecutor(token)
	view := NewShutdownOnly(executor)
	bounded := NewCleanupTimeout(view, 20*time.Second)
	output, err := bounded.Execute(&quick)
	if err != nil {
		t.Fatal(err)
	}
	if string(output.Stdout) != "ok" {
		t.Fatalf("stdout %q", output.Stdout)
	}

	// The explicit bound still ends a wedged command.
	_, err = NewCleanupTimeout(NewShutdownOnly(executor), 300*time.Millisecond).Execute(&stalled)
	if err == nil || !strings.Contains(err.Error(), "timed out after 0.3 s") {
		t.Fatalf("%v", err)
	}

	// Shutdown ends it well before a long bound.
	canceller := make(chan struct{})
	go func() {
		defer close(canceller)
		time.Sleep(300 * time.Millisecond)
		cancel()
	}()
	_, err = bounded.Execute(&stalled)
	<-canceller
	if err == nil || !strings.Contains(err.Error(), "operation cancelled") {
		t.Fatalf("%v", err)
	}

	// Without the view, the bound keeps the person's cancel.
	token, cancel = context.WithCancel(context.Background())
	defer cancel()
	_, err = NewCleanupTimeout(cancelledExecutor(token), 20*time.Second).Execute(&quick)
	if err == nil || !strings.Contains(err.Error(), "operation cancelled") {
		t.Fatalf("%v", err)
	}
	if elapsed := time.Since(started); elapsed >= 20*time.Second {
		t.Fatalf("took %s", elapsed)
	}
}

// countingAdmissionExecutor counts the admission callbacks it receives.
type countingAdmissionExecutor struct {
	CommandExecutorDefaults
	begun, yielded, ended atomic.Int64
}

func (*countingAdmissionExecutor) Execute(*CommandSpec) (CommandOutput, error) {
	panic("only admission callbacks are driven here")
}

func (c *countingAdmissionExecutor) ExecuteCleanup(command *CommandSpec) (CommandOutput, error) {
	return c.Execute(command)
}

func (c *countingAdmissionExecutor) ExecuteCleanupWithTimeout(command *CommandSpec, _ time.Duration) (CommandOutput, error) {
	return c.ExecuteCleanup(command)
}

func (c *countingAdmissionExecutor) ExecuteWithoutDeadline(command *CommandSpec) (CommandOutput, error) {
	return c.Execute(command)
}

func (c *countingAdmissionExecutor) ExecuteWithStdinWithoutDeadline(command *CommandSpec, _ io.Reader) (CommandOutput, error) {
	return c.Execute(command)
}

func (*countingAdmissionExecutor) CancellationRequestedWithoutDeadline() bool { return false }

func (*countingAdmissionExecutor) PauseDeadline() *DeadlinePause { return DeadlinePauseNone() }

func (c *countingAdmissionExecutor) BeginResumableWork() error {
	c.begun.Add(1)
	return nil
}

func (c *countingAdmissionExecutor) YieldAdmissionIfResumable() bool {
	c.yielded.Add(1)
	return true
}

func (c *countingAdmissionExecutor) EndResumableWork(string) error {
	c.ended.Add(1)
	return nil
}

// The views hand admission callbacks to the one supervising executor, once
// per call: a caller that brackets work the callee already brackets would
// readmit twice, so the views must neither add nor drop a call.
func TestViewsForwardEachAdmissionCallbackExactlyOnce(t *testing.T) {
	probe := &countingAdmissionExecutor{}
	shutdownOnly := NewShutdownOnly(probe)
	bounded := NewCleanupTimeout(shutdownOnly, time.Second)
	for _, view := range []CommandExecutor{shutdownOnly, bounded} {
		before := [3]int64{probe.begun.Load(), probe.yielded.Load(), probe.ended.Load()}
		if err := view.BeginResumableWork(); err != nil {
			t.Fatal(err)
		}
		if !view.YieldAdmissionIfResumable() {
			t.Fatal("the view did not yield admission")
		}
		if err := view.EndResumableWork("test"); err != nil {
			t.Fatal(err)
		}
		got := [3]int64{probe.begun.Load() - before[0], probe.yielded.Load() - before[1], probe.ended.Load() - before[2]}
		if got != [3]int64{1, 1, 1} {
			t.Fatalf("%T forwarded %v", view, got)
		}
	}
}

func TestAbortableStdinUnblocksOnEarlyChildExitAndCancellation(t *testing.T) {
	// 1. The child exits non-zero before reading stdin while the reader
	// blocks.
	reader := newBlockingReader()
	command := NewCommandSpec("sh", []string{"-c", "echo already-exists >&2; exit 7"})
	executor := NewCancellableProcessExecutor(new(atomic.Bool))
	output, err := executor.ExecuteWithAbortableStdin(&command, reader, reader.abort)
	if err != nil {
		t.Fatalf("non-zero child exit returns CommandOutput without hanging: %v", err)
	}
	if output.Status != 7 || !strings.Contains(string(output.Stderr), "already-exists") {
		t.Fatalf("status %d stderr %q", output.Status, output.Stderr)
	}

	// 2. Cancellation fires while the child is waiting on stdin and the
	// reader blocks.
	reader = newBlockingReader()
	cancelled := new(atomic.Bool)
	go func() {
		<-reader.entered
		cancelled.Store(true)
	}()
	command = NewCommandSpec("sh", []string{"-c", "cat >/dev/null"})
	executor = NewCancellableProcessExecutor(cancelled)
	if _, err := executor.ExecuteWithAbortableStdin(&command, reader, reader.abort); err == nil {
		t.Fatal("cancellation must return error promptly")
	}
}

// signalIgnoreSIGXFSZ keeps the test process alive when a write passes
// RLIMIT_FSIZE, so the write fails with EFBIG instead.
func signalIgnoreSIGXFSZ() {
	signal.Ignore(syscall.SIGXFSZ)
}
