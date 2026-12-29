//go:build windows

package workerbin

import (
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

func TestWindowsHostCapacityDispatchHelper(t *testing.T) {
	if os.Getenv("MJ_TEST_WINDOWS_HOST_CAPACITY") != "" {
		os.Args = []string{"hel", "worker", "--hel-run", "windows-host-capacity"}
		os.Exit(Main())
	}
}

func TestWindowsHostCapacityCommandPrintsLinesParseHostCapacityReads(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^TestWindowsHostCapacityDispatchHelper$")
	cmd.Env = append(os.Environ(), "MJ_TEST_WINDOWS_HOST_CAPACITY=1")
	output, err := core.RunWithInput(cmd, nil)
	if err != nil || output.Status.ExitCode() != 0 {
		t.Fatalf("windows-host-capacity: %v status %v stderr %s", err, output.Status, output.Stderr)
	}
	stdout := string(output.Stdout)
	// The helper's own test framework prints nothing on stdout once Main
	// exits the process, so stdout is exactly the four capacity lines.
	lines := strings.Split(strings.TrimSuffix(stdout, "\n"), "\n")
	if len(lines) != 4 {
		t.Fatalf("stdout = %q, want four lines", stdout)
	}
	for i, key := range []string{"cpu.percent=", "logical.cores=", "memory.max=", "memory.current="} {
		if !strings.HasPrefix(lines[i], key) {
			t.Fatalf("line %d = %q, want prefix %q", i, lines[i], key)
		}
	}
	usage, err := targets.ParseHostCapacity(output.Stdout)
	if err != nil {
		t.Fatalf("ParseHostCapacity(%q): %v", stdout, err)
	}
	online, err := core.WindowsOnlineCPUs()
	if err != nil {
		t.Fatal(err)
	}
	if usage.CPUPercent == nil || *usage.CPUPercent > 100 {
		t.Fatalf("cpu percent = %v", usage.CPUPercent)
	}
	if usage.LogicalCores != uint64(online) {
		t.Fatalf("logical cores = %d, want %d", usage.LogicalCores, online)
	}
	if usage.MemoryTotalBytes == 0 || usage.MemoryUsedBytes == 0 || usage.MemoryUsedBytes > usage.MemoryTotalBytes {
		t.Fatalf("memory used %d of %d", usage.MemoryUsedBytes, usage.MemoryTotalBytes)
	}
}
