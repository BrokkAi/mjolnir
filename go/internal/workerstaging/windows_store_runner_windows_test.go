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
		fmt.Fprintln(os.Stderr, "hel-run-exit: 1")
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
