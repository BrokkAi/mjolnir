package controller

import (
	"context"
	"strconv"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// Ec2RegisterHostLocked registers a freshly provisioned host under the target lock.
func Ec2RegisterHostLocked(ctx context.Context, configPath, targetName string, machine core.MachineSsh, runtime Ec2Runtime, cpus, memoryGiB uint32, platform string, keepS3 *bool, keepBucket *string) error {
	if _, _, err := core.ConfigUpdateToCancellable(configPath, func() bool { return ctx.Err() != nil }, func(config *core.Config) (struct{}, error) {
		_, machineExists := config.Machines[core.MachineID(targetName)]
		_, targetExists := config.Targets[targetName]
		if machineExists || targetExists {
			return struct{}{}, l10n.Errorf("machine or target %s was added concurrently; the VM is retained", core.RustDebugString(targetName))
		}
		machineID, err := core.NewMachineID(targetName)
		if err != nil {
			return struct{}{}, err
		}
		if config.Machines == nil {
			config.Machines = map[core.MachineID]core.Machine{}
		}
		if config.Targets == nil {
			config.Targets = map[string]core.TargetTemplate{}
		}
		if config.DisabledTargets == nil {
			config.DisabledTargets = map[string]struct{}{}
		}
		config.Machines[machineID] = machine
		cpuText := strconv.FormatUint(uint64(cpus), 10)
		memory := strconv.FormatUint(uint64(memoryGiB), 10) + "g"
		container := core.ContainerTemplate{
			KeepS3:           keepS3,
			KeepBucket:       keepBucket,
			Image:            core.DefaultSessionImage,
			PullPolicy:       core.ImagePullPolicyAuto,
			Platform:         &platform,
			CPUs:             &cpuText,
			Memory:           &memory,
			WorkspaceStorage: core.PodmanWorkspaceStoragePodmanVolume{},
		}
		switch runtime {
		case Ec2Runtime("podman"):
			config.Targets[targetName] = core.TargetTemplateSshPodman{SSH: machine.SSH, ContainerTemplate: container}
		case Ec2Runtime("nitro"):
			config.Targets[targetName] = core.TargetTemplateSshNitro{SSH: machine.SSH, ContainerTemplate: container}
		}
		// A configured disabled kind suppresses runtime discovery, so a
		// Podman or Nitro host never acquires a second, usable bare target.
		prefix := []rune(targetName)
		if len(prefix) > 60 {
			prefix = prefix[:60]
		}
		raw := core.UniqueConfigID(config.Targets, string(prefix)+"-raw")
		config.Targets[raw] = core.TargetTemplateSshBare{
			SSH:             machine.SSH,
			Permissions:     core.PermissionModeGuardian,
			WorkspacePrefix: machine.WorkspacePrefix,
		}
		config.DisabledTargets[raw] = struct{}{}
		return struct{}{}, nil
	}); err != nil {
		return err
	}
	return nil
}
