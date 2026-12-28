//go:build linux

package targets

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// A sub-agent's locator can name a workspace it never made. Storage must
// measure its nearest existing ancestor independently of CPU and memory.
func TestAWSAllocatedCapacityReadsTheDiskOfAWorkspaceNotMadeYet(t *testing.T) {
	workspace := filepath.Join(t.TempDir(), "workspaces", "child-session")
	locator := core.TargetsTargetLocator{
		Kind: core.TargetsTargetLocatorAwsEc2, InstanceID: "i-0123456789abcdef0",
		SSH: &core.SshTarget{Destination: "host"}, Workspace: workspace,
	}
	command, err := AWSAllocatedCapacityCommand(&locator, "child-session")
	if err != nil {
		t.Fatal(err)
	}
	usage, err := ParseAWSAllocatedCapacity(runRemoteProbe(t, command))
	if err != nil {
		t.Fatal(err)
	}
	if usage.MemoryTotalBytes == 0 || usage.LogicalCores == 0 || usage.DiskTotalBytes != nil || len(usage.Storage) != 0 {
		t.Fatalf("capacity = %+v", usage)
	}
	storage := SSHHostStorageCommand(locator.SSH, []string{workspace})
	samples := StorageSamples(runRemoteProbe(t, storage), "instance")
	for _, sample := range samples {
		for _, fs := range sample.Filesystems {
			if slices.Contains(fs.Paths, workspace) && fs.TotalBytes > 0 {
				return
			}
		}
	}
	t.Fatalf("no disk total for %s in %+v", workspace, samples)
}
