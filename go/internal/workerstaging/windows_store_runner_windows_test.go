//go:build windows

package workerstaging

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestWindowsStoreRunnerNativeHelper(t *testing.T) {
	switch os.Getenv("MJ_TEST_STORE_RUNNER") {
	case "exit1":
		fmt.Fprintln(os.Stderr, "hel-run-start")
		fmt.Fprintln(os.Stderr, "\nhel-run-exit: 1")
		os.Exit(1)
	case "killed":
		fmt.Fprintln(os.Stderr, "hel-run-start")
		os.Exit(9)
	}
}

func TestWindowsStoreRunnerNativeStartAndRetry(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, mode             string
		firstMissing, failCD   bool
		wantCalls, wantEnsures int
		wantErr                string
	}{
		{"missing build", "exit1", true, false, 2, 1, ""},
		{"failed cd", "exit1", false, true, 2, 1, "did not start"},
		{"git status one", "exit1", false, false, 1, 0, ""},
		{"killed after start", "killed", false, false, 1, 0, "did not report completion"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls, ensures := 0, 0
			run := func() (core.CommandOutput, error) {
				calls++
				var c *exec.Cmd
				switch {
				case tc.failCD:
					c = exec.Command("cmd", "/d", "/c", `cd /d Z:\missing-dir && nowhere.exe`)
				case tc.firstMissing && calls == 1:
					c = exec.Command("cmd", "/d", "/c", `Z:\missing-worker\hel.exe`)
				default:
					c = exec.Command(exe, "-test.run=^TestWindowsStoreRunnerNativeHelper$")
					c.Env = append(os.Environ(), "MJ_TEST_STORE_RUNNER="+tc.mode)
				}
				out, err := core.RunWithInput(c, nil)
				if err != nil {
					return core.CommandOutput{}, err
				}
				return core.CommandOutput{Status: out.Status.ExitCode(), Stdout: out.Stdout, Stderr: out.Stderr}, nil
			}
			_, err := runWindowsStoreOperation(run, func() error { ensures++; return nil })
			if calls != tc.wantCalls || ensures != tc.wantEnsures || (tc.wantErr == "" && err != nil) || (tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr))) {
				t.Fatalf("calls=%d ensures=%d err=%v", calls, ensures, err)
			}
		})
	}
}

// This native test takes a separately built worker so it exercises the real
// dispatch framing around a child that writes to inherited stderr.
func TestWindowsStoreRunnerNativeGitStderrFraming(t *testing.T) {
	worker := os.Getenv("MJ_TEST_WINDOWS_WORKER")
	if worker == "" {
		t.Skip("set MJ_TEST_WINDOWS_WORKER to a built worker")
	}
	for _, want := range []string{"diagnostic", "diagnostic\n"} {
		t.Run(fmt.Sprintf("newline=%t", strings.HasSuffix(want, "\n")), func(t *testing.T) {
			alias := "!printf diagnostic >&2; exit 3"
			if strings.HasSuffix(want, "\n") {
				alias = `!printf 'diagnostic\n' >&2; exit 3`
			}
			request, err := core.EncodeWindowsGitRequest(core.WindowsGitRequest{Args: []string{"-c", "alias.test-exit=" + alias, "test-exit"}, Env: map[string]string{"GIT_CONFIG_NOSYSTEM": "1", "GIT_CONFIG_GLOBAL": os.DevNull}})
			if err != nil {
				t.Fatal(err)
			}
			out, err := runWindowsStoreOperation(func() (core.CommandOutput, error) {
				result, err := core.RunWithInput(exec.Command(worker, "worker", "--hel-run", "windows-git", "--request", request), nil)
				if err != nil {
					return core.CommandOutput{}, err
				}
				return core.CommandOutput{Status: result.Status.ExitCode(), Stdout: result.Stdout, Stderr: result.Stderr}, nil
			}, func() error { t.Fatal("unexpected retry"); return nil })
			if err != nil || out.Status != 3 || string(out.Stderr) != want {
				t.Fatalf("status=%d stderr=%q err=%v", out.Status, out.Stderr, err)
			}
		})
	}
}
