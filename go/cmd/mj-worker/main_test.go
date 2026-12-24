// Shared setup of the ports of mj-worker-bin/tests: Cargo builds the
// `mj-worker` executable for integration tests and names it in
// CARGO_BIN_EXE_mj-worker; here TestMain builds it once, stamped as
// go/scripts/build.sh stamps it, beside a development-build marker so it
// refuses the default instance as every test build does.

package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// workerExecutable is the built worker (Rust's
// env!("CARGO_BIN_EXE_mj-worker")).
var workerExecutable string

// ioTimeout is mj-worker's test_support IO_TIMEOUT: interpreter startup and
// temporary-file I/O can exceed five seconds when worker suites run
// concurrently. This is a hang guard, not an application SLA.
const ioTimeout = 30 * time.Second

// discoveryOwnerVariable names the probe spec this test binary, run again,
// starts a discovery worker with, as the daemon does.
const discoveryOwnerVariable = "MJ_TEST_DISCOVERY_OWNER"

// runDiscoveryOwner is the daemon's part of a profile probe: it runs the
// discovery worker and waits for it.
func runDiscoveryOwner(spec string) int {
	command := core.NewCommandSpec(os.Args[1], []string{"worker", "discover-config", "--spec", spec}).
		WithPurpose("discover profile configuration").
		WithKeepStdinOpen()
	output, err := core.CancellableProcessExecutorWithTimeout(time.Minute).Execute(&command)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fmt.Fprintf(os.Stderr, "discovery ended with status %d: %s%s\n", output.Status, output.Stdout, output.Stderr)
	return output.Status
}

func TestMain(m *testing.M) {
	if spec := os.Getenv(discoveryOwnerVariable); spec != "" {
		os.Exit(runDiscoveryOwner(spec))
	}
	core.EnableTestFixtures()
	directory, err := buildWorkerExecutable()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	code := m.Run()
	_ = os.RemoveAll(directory)
	os.Exit(code)
}

// buildWorkerExecutable builds ./cmd/mj-worker into a fresh directory under
// go/bin, with the worker stamp go/scripts/build.sh gives it, and returns
// the directory.
func buildWorkerExecutable() (string, error) {
	module, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		return "", err
	}
	git := func(args ...string) (string, error) {
		command := exec.Command("git", args...)
		command.Dir = module
		output, err := command.Output()
		if err != nil {
			return "", fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
		}
		return strings.TrimSpace(string(output)), nil
	}
	revision, err := git("rev-parse", "HEAD")
	if err != nil {
		return "", err
	}
	// The worker input digest comes from the helper go/scripts/build.sh
	// runs, over the paths in go/worker-build-inputs.txt.
	python := "python3"
	if runtime.GOOS == "windows" {
		python = "python"
	}
	helper := exec.Command(python, filepath.Join(module, "scripts", "worker_build_inputs.py"),
		"--package-root", module, "--fallback-revision", revision)
	helper.Stderr = os.Stderr
	digest, err := helper.Output()
	if err != nil {
		return "", fmt.Errorf("worker input identity helper: %w", err)
	}
	inputs := strings.TrimSpace(string(digest))
	bin := filepath.Join(module, "bin")
	if err := os.MkdirAll(bin, 0o777); err != nil {
		return "", err
	}
	directory, err := os.MkdirTemp(bin, "mj-worker-test-")
	if err != nil {
		return "", err
	}
	if err := os.Mkdir(filepath.Join(directory, ".mj-development-build"), 0o777); err != nil {
		return "", err
	}
	stamp := filepath.Join(directory, "stamp.go")
	if err := os.WriteFile(stamp, []byte(fmt.Sprintf(
		"package main\n\nconst workerBuildStampLiteral = \"\\x00MJ-WORKER-BUILD:%s+%s\\x00\"\n",
		core.PackageVersion, inputs)), 0o666); err != nil {
		return "", err
	}
	overlay := filepath.Join(directory, "overlay.json")
	if err := os.WriteFile(overlay, []byte(fmt.Sprintf(`{"Replace":{%q:%q}}`,
		filepath.Join(module, "cmd", "mj-worker", "stamp.go"), stamp)), 0o666); err != nil {
		return "", err
	}
	const buildid = "github.com/BrokkAi/mjolnir/go/internal/buildid"
	executable := filepath.Join(directory, "mj-worker")
	if runtime.GOOS == "windows" {
		executable += ".exe"
	}
	ldflags := fmt.Sprintf("-X '%s.buildRevision=%s' -X '%s.workerInputsID=%s'", buildid, revision, buildid, inputs)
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
	workerExecutable = executable
	return directory, nil
}
