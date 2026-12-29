// Tests of the child-process helpers that move more than a pipe buffer in
// both directions. They run wherever a POSIX shell and python3 do, which is
// every platform the Go build supports: the Unix-only process group, signal
// and descriptor tests stay in subprocess_test.go.

package core

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// subprocessShell is the POSIX shell a test's child runs under: sh on Unix,
// Git's shell on Windows.
func subprocessShell(t *testing.T) string {
	t.Helper()
	if runtime.GOOS != "windows" {
		return "sh"
	}
	shell, err := POSIXShell()
	if err != nil {
		t.Fatal(err)
	}
	return shell
}

func TestCaptureDrainsBothPipesBeyondPipeCapacity(t *testing.T) {
	output, err := Capture(context.Background(), exec.Command(TestPython(), "-c",
		"import os; os.write(1, b'o'*262144); os.write(2, b'e'*262144)"))
	if err != nil {
		t.Fatal(err)
	}
	if !output.Status.Success() {
		t.Fatalf("status %v", output.Status)
	}
	if !bytes.Equal(output.Stdout, bytes.Repeat([]byte{'o'}, 262144)) {
		t.Fatalf("stdout %d bytes", len(output.Stdout))
	}
	if !bytes.Equal(output.Stderr, bytes.Repeat([]byte{'e'}, 262144)) {
		t.Fatalf("stderr %d bytes", len(output.Stderr))
	}
}

func TestCaptureWithInputFeedsStdinWhileBothOutputsFillTheirPipes(t *testing.T) {
	// The child fills stdout and stderr before it reads any input, so the
	// parent can only finish by draining output while it writes.
	input := make([]byte, 512*1024)
	for index := range input {
		input[index] = byte(index % 251)
	}
	var progressed atomic.Bool
	ctx := WithLiveSyncProgress(t.Context(), func() { progressed.Store(true) })
	output, err := CaptureWithInput(ctx, exec.Command(TestPython(), "-c",
		"import os, sys\n"+
			"os.write(1, b'o'*262144); os.write(2, b'e'*262144)\n"+
			"data = sys.stdin.buffer.read()\n"+
			"os.write(1, data)"), input)
	if err != nil {
		t.Fatal(err)
	}
	if !output.Status.Success() {
		t.Fatalf("status %v", output.Status)
	}
	if !bytes.Equal(output.Stderr, bytes.Repeat([]byte{'e'}, 262144)) {
		t.Fatalf("stderr %d bytes", len(output.Stderr))
	}
	if len(output.Stdout) != 262144+len(input) {
		t.Fatalf("stdout %d bytes", len(output.Stdout))
	}
	if !bytes.Equal(output.Stdout[:262144], bytes.Repeat([]byte{'o'}, 262144)) {
		t.Fatal("stdout does not start with the child's own output")
	}
	if !bytes.Equal(output.Stdout[262144:], input) {
		t.Fatal("stdout does not end with the input")
	}
	if !progressed.Load() {
		t.Fatal("no progress while draining captured stdout")
	}
}

func TestCaptureWithInputReportsStdoutBeforeExit(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	ctx = WithLiveSyncProgress(ctx, cancel)
	command := exec.Command(TestPython(), "-c",
		"import os, time; os.write(1, b'o'*262144); time.sleep(30)")
	if _, err := CaptureWithInput(ctx, command, nil); err != context.Canceled {
		t.Fatalf("expected cancellation on stdout progress, got %v", err)
	}
}

func TestCaptureWithInputToFileReportsStderrBeforeOutput(t *testing.T) {
	output, err := os.CreateTemp(t.TempDir(), "pack")
	if err != nil {
		t.Fatal(err)
	}
	defer output.Close()
	// Only a live stderr notification can cancel this child before the deadline.
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	ctx = WithLiveSyncProgress(ctx, cancel)
	command := exec.Command(TestPython(), "-c",
		"import os, time; os.write(2, b'e'*262144); time.sleep(30)")
	_, err = CaptureWithInputToFile(ctx, command, nil, output)
	if err != context.Canceled {
		t.Fatalf("expected cancellation on stderr progress, got %v", err)
	}
}

func TestCaptureWithInputIgnoresAChildThatNeverReadsStdin(t *testing.T) {
	input := bytes.Repeat([]byte{'x'}, 512*1024)
	output, err := CaptureWithInput(context.Background(), exec.Command(subprocessShell(t), "-c", "echo done"), input)
	if err != nil {
		t.Fatal(err)
	}
	if !output.Status.Success() {
		t.Fatalf("status %v", output.Status)
	}
	if string(output.Stdout) != "done\n" {
		t.Fatalf("stdout %q", output.Stdout)
	}
}

func TestForwardedStderrArrivesBeforeChildExitAndSpooledStdoutIsReplayed(t *testing.T) {
	const stderrFileVariable = "MJ_TEST_FORWARDED_STDERR_FILE"
	if path, ok := os.LookupEnv(stderrFileVariable); ok {
		command := exec.Command(TestPython(), "-c", `
import os, pathlib, sys, time

progress = b'a' * 131072 + b'b' * 131072
os.write(1, b'\n' + b'o' * 131072 + b'\n')
os.write(2, progress)
stderr_file = pathlib.Path(sys.argv[1])
deadline = time.monotonic() + 10
while stderr_file.stat().st_size < len(progress):
    if time.monotonic() >= deadline:
        sys.exit('stderr did not reach its destination while the child was alive')
    time.sleep(0.01)
sys.exit(23)
`, path)
		status, err := RunForwardedWithOptionalStdoutFile(context.Background(), command, false, false)
		if err != nil {
			t.Fatal(err)
		}
		if code := status.ExitCode(); code != 23 {
			t.Fatalf("exit code %d", code)
		}
		return
	}

	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	stderrFile := filepath.Join(t.TempDir(), "stderr")
	launcher := exec.Command(subprocessShell(t), "-c", `exec "$1" -test.run "^$2$" -test.v 2>"$MJ_TEST_FORWARDED_STDERR_FILE"`, "sh",
		executable, "TestForwardedStderrArrivesBeforeChildExitAndSpooledStdoutIsReplayed")
	launcher.Env = append(os.Environ(), stderrFileVariable+"="+stderrFile)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	output, err := Capture(ctx, launcher)
	if err != nil {
		t.Fatalf("forwarded subprocess did not finish: %v", err)
	}
	stderr, err := os.ReadFile(stderrFile)
	if err != nil {
		t.Fatal(err)
	}
	if !output.Status.Success() {
		t.Fatalf("%s", stderr[max(len(stderr)-1024, 0):])
	}
	want := append(bytes.Repeat([]byte{'a'}, 131072), bytes.Repeat([]byte{'b'}, 131072)...)
	if !bytes.Equal(stderr, want) {
		t.Fatalf("stderr %d bytes", len(stderr))
	}
	expected := bytes.Repeat([]byte{'o'}, 131072)
	if !slices.ContainsFunc(bytes.Split(output.Stdout, []byte{'\n'}), func(line []byte) bool { return bytes.Equal(line, expected) }) {
		t.Fatalf("stdout lacks the spooled line: %d bytes", len(output.Stdout))
	}
}

// A guarded command that floods its output is stopped at the limit, whether it
// goes on, waits or fails. Output up to the limit is kept whole.
func TestAGuardedCommandIsStoppedWhenItsOutputPassesTheLimit(t *testing.T) {
	const limit = 128 * 1024
	capture := func(script string) (ProcessOutput, error) {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		return CaptureUntilOwnerExits(ctx, exec.Command(subprocessShell(t), "-c", script), limit)
	}
	for _, script := range []string{
		"trap '' PIPE; while :; do head -c 65536 /dev/zero; done",
		"trap '' PIPE; while :; do head -c 65536 /dev/zero >&2; done",
		"head -c 131073 /dev/zero; sleep 300",
		"head -c 131073 /dev/zero; exit 3",
	} {
		if _, err := capture(script); err == nil || !strings.Contains(err.Error(), "output exceeds 131072 bytes") {
			t.Errorf("%s: error = %v", script, err)
		}
	}
	output, err := capture("head -c 131072 /dev/zero; head -c 131072 /dev/zero >&2")
	if err != nil || len(output.Stdout) != limit || len(output.Stderr) != limit {
		t.Fatalf("read %d and %d bytes: %v", len(output.Stdout), len(output.Stderr), err)
	}
}

func TestBoundedCaptureDrainsLargePipesAndStopsOnOverflowOrTimeout(t *testing.T) {
	output, err := RunBounded(context.Background(),
		exec.Command(subprocessShell(t), "-c", "head -c 131072 /dev/zero; head -c 131072 /dev/zero >&2"), 200_000, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if len(output.Stdout) != 131072 || len(output.Stderr) != 131072 {
		t.Fatalf("stdout %d stderr %d", len(output.Stdout), len(output.Stderr))
	}
	_, err = RunBounded(context.Background(),
		exec.Command(subprocessShell(t), "-c", "head -c 200000 /dev/zero; sleep 30"), 100_000, 10*time.Second)
	if err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("overflow %v", err)
	}
	_, err = RunBounded(context.Background(), exec.Command(subprocessShell(t), "-c", "sleep 30 & wait"), 100_000, 100*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("timeout %v", err)
	}
}

func TestBoundedInputStreamsMoreThanOnePipeBufferConcurrently(t *testing.T) {
	input := bytes.Repeat([]byte{'x'}, 512*1024)
	output, err := RunBoundedWithInput(context.Background(), exec.Command(subprocessShell(t), "-c", "cat"), input, 600*1024, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if !output.Status.Success() || !bytes.Equal(output.Stdout, input) {
		t.Fatalf("status %v, stdout %d bytes", output.Status, len(output.Stdout))
	}
}

// Hard-won: 6dec78fe: A real large-repository resume deadlocked while stdin and stdout pipes were both full.
func TestRunWithInputCompletesWhenChildEchoesInputLargerThanPipeBuffer(t *testing.T) {
	// `cat` echoes stdin to stdout; feeding it well past the typical 64KB
	// pipe buffer reproduces the old deadlock unless stdin is fed
	// concurrently with output drain.
	input := bytes.Repeat([]byte{'x'}, 512*1024)
	output, err := RunWithInput(exec.Command(subprocessShell(t), "-c", "cat"), input)
	if err != nil {
		t.Fatalf("RunWithInput should not deadlock or fail: %v", err)
	}
	if !output.Status.Success() || !bytes.Equal(output.Stdout, input) {
		t.Fatalf("status %v, stdout %d bytes", output.Status, len(output.Stdout))
	}
}

func TestRunWithInputToFileDrainsStderrWhileFeedingStdin(t *testing.T) {
	// Feed >64KB on stdin while the child writes >64KB to stderr before
	// reading stdin, ensuring stdin writes and stderr draining run
	// concurrently while stdout streams directly to the file.
	input := bytes.Repeat([]byte{'x'}, 512*1024)
	path := filepath.Join(t.TempDir(), "stdout")
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	command := exec.Command(subprocessShell(t), "-c", `dd if=/dev/zero bs=1024 count=128 2>/dev/null | tr '\0' 'e' >&2; cat`)
	output, err := RunWithInputToFile(command, input, file)
	if err != nil {
		t.Fatalf("run with file stdout while draining stderr: %v", err)
	}
	if !output.Status.Success() {
		t.Fatalf("status %v", output.Status)
	}
	if len(output.Stdout) != 0 {
		t.Fatalf("stdout %d bytes", len(output.Stdout))
	}
	if !bytes.Equal(output.Stderr, bytes.Repeat([]byte{'e'}, 128*1024)) {
		t.Fatalf("stderr %d bytes", len(output.Stderr))
	}
	written, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(written, input) {
		t.Fatalf("file %d bytes", len(written))
	}
}

func TestRunWithInputReportsChildStatusWhenChildExitsBeforeReadingAllInput(t *testing.T) {
	// The child exits immediately without reading stdin, so the writer hits
	// a broken pipe partway through writing. That must not surface as a
	// generic write error; the caller should still see the child's real
	// exit status.
	input := bytes.Repeat([]byte{'x'}, 512*1024)
	output, err := RunWithInput(exec.Command(subprocessShell(t), "-c", "exit 3"), input)
	if err != nil {
		t.Fatalf("a broken pipe from an early exit must not be a hard error: %v", err)
	}
	if output.Status.ExitCode() != 3 {
		t.Fatalf("status %v", output.Status)
	}
}

func TestRunCapturingStdoutCollectsMoreThanOnePipeBuffer(t *testing.T) {
	// The child writes well past the 64KB pipe buffer, so a helper that
	// waited before draining would deadlock here.
	output, err := RunCapturingStdout(exec.Command(subprocessShell(t), "-c", "dd if=/dev/zero bs=1024 count=512 2>/dev/null | tr '\\0' 'x'"))
	if err != nil {
		t.Fatal(err)
	}
	if !output.Status.Success() || len(output.Stdout) != 512*1024 {
		t.Fatalf("status %v, stdout %d bytes", output.Status, len(output.Stdout))
	}
}

// The Windows launcher cannot use Cmd.Start to arrange the output copies.
// Exercise its pipe ownership and wait semantics on every platform.
func TestOwnedOutputPipesJoinCopiesAndPreserveExitStatus(t *testing.T) {
	command := exec.Command(TestPython(), "-c",
		"import os; os.write(1, b'a'*262144); os.write(2, b'b'*262144); os._exit(23)")
	var combined bytes.Buffer
	command.Stdout, command.Stderr = &combined, &combined
	prepareOwnedGroup(command)
	job, wait, err := spawnWithOutputPipes(command)
	if err != nil {
		t.Fatal(err)
	}
	defer job.close()
	defer NewProcessGroupGuard(command.Process.Pid).Close()
	var exit *exec.ExitError
	if err := wait(); !errors.As(err, &exit) || exit.ProcessState != command.ProcessState || exit.ExitCode() != 23 {
		t.Fatalf("wait = %v, state = %v", err, command.ProcessState)
	}
	want := append(bytes.Repeat([]byte{'a'}, 262144), bytes.Repeat([]byte{'b'}, 262144)...)
	if !bytes.Equal(combined.Bytes(), want) {
		t.Fatalf("combined output was reordered or truncated (%d bytes)", combined.Len())
	}
}

func TestOwnedOutputPipesBoundDrainAfterLeaderExit(t *testing.T) {
	command := exec.Command(TestPython(), "-c", `import os, subprocess, sys
os.write(1, b'a'*262144)
os.write(2, b'b'*262144)
subprocess.Popen([sys.executable, "-c", "import time; time.sleep(30)"], stdout=sys.stdout, stderr=sys.stderr)
`)
	var stdout, stderr bytes.Buffer
	command.Stdout, command.Stderr = &stdout, &stderr
	command.WaitDelay = time.Second
	prepareOwnedGroup(command)
	job, wait, err := spawnWithOutputPipes(command)
	if err != nil {
		t.Fatal(err)
	}
	defer job.close()
	defer NewProcessGroupGuard(command.Process.Pid).Close()
	if err := wait(); !errors.Is(err, exec.ErrWaitDelay) || !command.ProcessState.Success() {
		t.Fatalf("wait = %v, state = %v", err, command.ProcessState)
	}
	if stdout.Len() != 262144 || stderr.Len() != 262144 {
		t.Fatalf("stdout %d and stderr %d after deadline", stdout.Len(), stderr.Len())
	}
}
