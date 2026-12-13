package controller

import (
	"context"
	"errors"
	"path/filepath"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

var ErrEc2SwapTargetChanged = errors.New("EC2 target changed before swap")

// Ec2SwapTargetConfigLocked swaps only the managed parts of the named host.
// The caller holds the EC2 target lock.
func Ec2SwapTargetConfigLocked(ctx context.Context, root, configPath, targetName, expectedOldIdentity string, newRecord *Ec2Record) error {
	return Ec2SwapTargetConfigLockedWithAdmission(ctx, root, configPath, targetName, expectedOldIdentity, newRecord, nil)
}

func Ec2SwapTargetConfigLockedWithAdmission(ctx context.Context, root, configPath, targetName, expectedOldIdentity string, newRecord *Ec2Record, admit func() (func(), error)) error {
	var release func()
	defer func() {
		if release != nil {
			release()
		}
	}()
	if newRecord == nil || newRecord.PublicIP == nil || newRecord.Platform == nil {
		return errors.New("replacement host is missing its address or platform")
	}
	dir, err := newRecord.Directory(root)
	if err != nil {
		return err
	}
	newKey := filepath.Join(dir, "id_ed25519")
	oldKnown := filepath.Join(filepath.Dir(expectedOldIdentity), "known_hosts")
	newKnown := filepath.Join(dir, "known_hosts")
	machineID := core.MachineID(targetName)
	_, _, err = core.ConfigUpdateToCancellable(configPath, func() bool { return release == nil && ctx.Err() != nil }, func(config *core.Config) (struct{}, error) {
		machine, ok := config.Machines[machineID].(core.MachineSsh)
		target, targetOK := config.Targets[targetName].(core.TargetTemplateSshPodman)
		_, disabled := config.DisabledTargets[targetName]
		if !ok || !targetOK || disabled || machine.SSH.IdentityFile == nil || target.SSH.IdentityFile == nil {
			return struct{}{}, ErrEc2SwapTargetChanged
		}
		resolved, resolvedOK := core.TargetMachineID(target, config.Machines)
		if !resolvedOK || resolved != machineID {
			return struct{}{}, ErrEc2SwapTargetChanged
		}
		if core.HostPathEqual(*machine.SSH.IdentityFile, newKey) && core.HostPathEqual(*target.SSH.IdentityFile, newKey) {
			return struct{}{}, nil
		}
		if !core.HostPathEqual(*machine.SSH.IdentityFile, expectedOldIdentity) || !core.HostPathEqual(*target.SSH.IdentityFile, expectedOldIdentity) {
			return struct{}{}, ErrEc2SwapTargetChanged
		}
		if admit != nil {
			var admitErr error
			release, admitErr = admit()
			if admitErr != nil {
				return struct{}{}, admitErr
			}
		}
		runtimes := make(map[string]core.TargetTemplate)
		for id, runtime := range config.MachineRuntimes(machineID) {
			runtimes[id] = runtime
		}
		updateSSH := func(ssh core.SshConnection) core.SshConnection {
			ssh.Host = *newRecord.PublicIP
			ssh.IdentityFile = &newKey
			ssh.ExtraArgs = append([]string(nil), ssh.ExtraArgs...)
			for i, arg := range ssh.ExtraArgs {
				const prefix = "UserKnownHostsFile="
				if strings.HasPrefix(arg, prefix) && core.HostPathEqual(strings.TrimPrefix(arg, prefix), oldKnown) {
					ssh.ExtraArgs[i] = prefix + newKnown
				}
			}
			return ssh
		}
		updateCache := func(original *core.TargetBuildCache) *core.TargetBuildCache {
			if original == nil || original.Directory == nil {
				return original
			}
			old := *original.Directory
			if old == "/mnt/nvme/mbx" || old == "/mnt/ebs/mbx" {
				cache := *original
				path := "/mnt/ebs/mbx"
				if newRecord.LocalNVMe {
					path = "/mnt/nvme/mbx"
				}
				cache.Directory = &path
				return &cache
			}
			return original
		}
		machine.SSH = updateSSH(machine.SSH)
		machine.TargetBuildCache = updateCache(machine.TargetBuildCache)
		config.Machines[machineID] = machine
		for id, runtime := range runtimes {
			switch v := runtime.(type) {
			case core.TargetTemplateSshBare:
				v.SSH = updateSSH(v.SSH)
				config.Targets[id] = v
			case core.TargetTemplateSshPodman:
				v.SSH = updateSSH(v.SSH)
				v.ContainerTemplate.Platform = newRecord.Platform
				config.Targets[id] = v
			case core.TargetTemplateSshDocker:
				v.SSH = updateSSH(v.SSH)
				v.ContainerTemplate.Platform = newRecord.Platform
				config.Targets[id] = v
			case core.TargetTemplateSshAppleContainer:
				v.SSH = updateSSH(v.SSH)
				v.ContainerTemplate.Platform = newRecord.Platform
				config.Targets[id] = v
			case core.TargetTemplateSshNitro:
				v.SSH = updateSSH(v.SSH)
				v.ContainerTemplate.Platform = newRecord.Platform
				config.Targets[id] = v
			case core.TargetTemplateLocalBare, core.TargetTemplateLocalPodman, core.TargetTemplateLocalDocker, core.TargetTemplateAppleContainer, core.TargetTemplateAwsEc2:
				// These runtimes cannot resolve to an SSH machine.
			}
		}
		return struct{}{}, nil
	})
	return err
}
