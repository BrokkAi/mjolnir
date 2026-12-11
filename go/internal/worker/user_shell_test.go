// Port of the tests of mj-worker/src/user_shell.rs that every platform
// builds.

package worker

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// userShellTestEnvironment is this process's environment: a Windows program
// needs more of it than a Unix shell does.
func userShellTestEnvironment() map[string]string {
	environment := map[string]string{}
	for _, entry := range os.Environ() {
		if name, value, ok := strings.Cut(entry, "="); ok && name != "" {
			environment[name] = value
		}
	}
	return environment
}

// userShellFinished waits up to timeout for the next shell result on
// received.
func userShellFinished(t *testing.T, received *async.MpscReceiver[core.RuntimeEvent], timeout time.Duration, failure string) core.UserShellResult {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case <-received.Ready():
			event, _, _ := received.TryRecv()
			if finished, ok := event.(core.RuntimeEventUserShellFinished); ok {
				return finished.Result
			}
		case <-deadline:
			t.Fatal(failure)
		}
	}
}

func TestOutputKeepsHeadAndTailWithoutUnboundedGrowth(t *testing.T) {
	var output headTailBuffer
	output.append([]byte(strings.Repeat("a", userShellOutputHeadBytes)))
	output.append([]byte(strings.Repeat("b", 70*1024)))
	text, truncated := output.finalText()
	if !truncated {
		t.Fatal("expected truncated")
	}
	if !strings.HasPrefix(text, strings.Repeat("a", userShellOutputHeadBytes)) {
		t.Fatal("head missing")
	}
	if !strings.HasSuffix(text, strings.Repeat("b", userShellOutputTailBytes)) {
		t.Fatal("tail missing")
	}
	if !strings.Contains(text, "mj dropped") {
		t.Fatal("drop marker missing")
	}
	if len(output.head) != userShellOutputHeadBytes || len(output.tail) != userShellOutputTailBytes {
		t.Fatalf("head %d tail %d", len(output.head), len(output.tail))
	}
}

func TestUserShellDrainsMoreThanAPipeBufferFromBothStreams(t *testing.T) {
	cwd := t.TempDir()
	eventsQueue := newRuntimeEventQueue(64)
	events := eventsQueue.rx
	// More than a pipe buffer on each stream, a marker, and a file in the
	// working directory, in the shell of this platform.
	environment := map[string]string{}
	command := `awk 'BEGIN { for (i = 0; i < 70000; i++) printf "x" }'; printf '\nCWD_MARKER\n'; : > user-shell-cwd-marker; awk 'BEGIN { for (i = 0; i < 70000; i++) printf "y" }' >&2`
	if runtime.GOOS == "windows" {
		environment = userShellTestEnvironment()
		command = `[Console]::Out.Write('x' * 70000); [Console]::Out.Write(("{0}CWD_MARKER{0}" -f [char]10)); ` +
			`[IO.File]::WriteAllText((Join-Path (Get-Location) 'user-shell-cwd-marker'), ''); [Console]::Error.Write('y' * 70000)`
	}
	shells := NewUserShellRegistry(cwd, environment, RuntimeEventSenderFrom(eventsQueue))
	defer shells.Close()
	if err := shells.Start("shell-large-output", command); err != nil {
		t.Fatal(err)
	}

	// The wait tells a deadlock from a slow start; Windows PowerShell alone
	// can take longer than 10 seconds to start when other tests run beside it.
	result := userShellFinished(t, events, max(10*time.Second, userShellStartAllowance()), "large-output shell deadlocked")
	if result.Status != core.UserShellStatusExited {
		t.Fatalf("status = %s", result.Status)
	}
	if result.ExitCode == nil || *result.ExitCode != 0 {
		t.Fatalf("exit code = %v", result.ExitCode)
	}
	if !result.StdoutTruncated || !result.StderrTruncated {
		t.Fatalf("%+v", result)
	}
	if !strings.Contains(result.Stdout, "CWD_MARKER") {
		t.Fatal("stdout misses the marker")
	}
	if info, err := os.Stat(filepath.Join(cwd, "user-shell-cwd-marker")); err != nil || !info.Mode().IsRegular() {
		t.Fatal("the shell did not run in its working directory")
	}
	if !strings.HasPrefix(result.Stdout, strings.Repeat("x", userShellOutputHeadBytes)) ||
		!strings.HasPrefix(result.Stderr, strings.Repeat("y", userShellOutputHeadBytes)) {
		t.Fatal("the heads of both streams must be kept")
	}
}
