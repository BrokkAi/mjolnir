package controller

import (
	"fmt"
	"os"
	"strconv"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
	"github.com/BrokkAi/mjolnir/go/internal/workerbin"
)

// TestFencedWorkerFixture runs real fence control commands in the test worker.
func TestFencedWorkerFixture(t *testing.T) {
	if os.Getenv("MJ_TEST_FENCE_COMMAND") != "1" {
		return
	}
	args := os.Args
	for len(args) > 0 && args[0] != "--" {
		args = args[1:]
	}
	if len(args) < 4 {
		os.Exit(2)
	}
	args = args[1:]
	if args[1] != "run" {
		os.Args = append([]string{"hel"}, args...)
		os.Exit(workerbin.Main())
	}
	values := map[string]string{}
	for i := 2; i+1 < len(args); i += 2 {
		values[args[i]] = args[i+1]
	}
	revision, err := strconv.ParseUint(values["--launch-revision"], 10, 64)
	if err == nil {
		var owner *worker.WorkerRootOwner
		owner, err = worker.WorkerRootOwnerAcquire(values["--root"])
		if err == nil {
			var result worker.LaunchResult
			result, err = owner.AcceptLaunch(revision, values["--launch-id"], core.WorkerBuildID(), values["--config"])
			owner.Release()
			if err == nil && result != worker.LaunchDidAccept {
				err = fmt.Errorf("accept launch: %s", result)
			}
		}
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

func enableFencedWorkerFixture(t *testing.T) {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("MJ_TEST_FENCE_WORKER", executable)
	t.Setenv(targets.IsolatedTestChildEnv, "1")
}
