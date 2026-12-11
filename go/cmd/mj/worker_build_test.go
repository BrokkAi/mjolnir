// The real worker for tests that run a session: ./cmd/mj-worker, built once
// beside the `mj` these tests build and stamped as go/scripts/build.sh stamps
// it, with the same worker inputs, so that `mj` accepts it.

package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
)

var (
	builtWorker     string
	builtWorkerOnce sync.Once
	builtWorkerErr  error
)

// workerExecutable builds ./cmd/mj-worker on first use and returns it.
func workerExecutable(t testing.TB) string {
	t.Helper()
	build := mjExecutable(t)
	builtWorkerOnce.Do(func() { builtWorker, builtWorkerErr = buildWorker(build) })
	if builtWorkerErr != nil {
		t.Fatal(builtWorkerErr)
	}
	return builtWorker
}

// buildWorker builds the worker into the directory of build, stamped with
// build's worker inputs.
func buildWorker(build *mjBuild) (string, error) {
	module, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		return "", err
	}
	stamp := filepath.Join(build.directory, "stamp.go")
	if err := os.WriteFile(stamp, []byte(fmt.Sprintf(
		"package main\n\nconst workerBuildStampLiteral = \"\\x00MJ-WORKER-BUILD:%s\\x00\"\n",
		build.workerBuildID())), 0o666); err != nil {
		return "", err
	}
	overlay := filepath.Join(build.directory, "overlay.json")
	if err := os.WriteFile(overlay, []byte(fmt.Sprintf(`{"Replace":{%q:%q}}`,
		filepath.Join(module, "cmd", "mj-worker", "stamp.go"), stamp)), 0o666); err != nil {
		return "", err
	}
	const buildid = "github.com/BrokkAi/mjolnir/go/internal/buildid"
	executable := filepath.Join(build.directory, "mj-worker")
	if runtime.GOOS == "windows" {
		executable += ".exe"
	}
	ldflags := fmt.Sprintf("-X '%s.buildRevision=%s' -X '%s.workerInputsID=%s'",
		buildid, build.revision, buildid, build.workerInputs)
	args := []string{"build", "-buildvcs=false", "-overlay", overlay}
	if os.Getenv("MJ_GO_DEV") == "1" {
		args = append(args, "-gcflags=all=-N -l -dwarf=false")
		ldflags = "-w " + ldflags
	}
	args = append(args, "-ldflags", ldflags, "-o", executable, "./cmd/mj-worker")
	command := exec.Command("go", args...)
	command.Dir = module
	if os.Getenv("MJ_GO_DEV") == "1" {
		if _, ok := os.LookupEnv("GOGC"); !ok {
			command.Env = append(os.Environ(), "GOGC=400")
		}
	}
	if output, err := command.CombinedOutput(); err != nil {
		return "", fmt.Errorf("build the worker: %w\n%s", err, output)
	}
	return executable, nil
}
