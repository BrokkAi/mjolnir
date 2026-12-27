//go:build linux

package targets

import (
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// The fleet probe reads an instance's disk at its workspace, which need not
// exist: a sub-agent's locator names one it never made. The reading must come
// from the nearest existing ancestor, or the instance has no totals at all.
func TestAWSAllocatedCapacityReadsTheDiskOfAWorkspaceNotMadeYet(t *testing.T) {
	workspace := filepath.Join(t.TempDir(), "workspaces", "child-session")
	command := core.NewCommandSpec("sh", []string{"-c", awsAllocatedCapacityScript + "\n" + core.StorageProbeScript, "sh", workspace, workspace})
	output, err := core.ProcessExecutor{}.Execute(&command)
	if err != nil {
		t.Fatal(err)
	}
	if output.Status != 0 {
		t.Fatalf("status %d: %s", output.Status, output.Stderr)
	}
	usage, err := ParseAWSAllocatedCapacity(output.Stdout, "instance")
	if err != nil {
		t.Fatalf("%v\n%s", err, output.Stdout)
	}
	if usage.DiskTotalBytes == nil || *usage.DiskTotalBytes == 0 {
		t.Fatalf("disk total = %v", usage.DiskTotalBytes)
	}
}
