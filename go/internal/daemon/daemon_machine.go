// Port of mj-daemon/src/daemon/machine.rs.

package daemon

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/buildcache"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/setup"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// Rust: `MachinesOperations::machine_preview_build_cache`.
func (r *RuntimeState) MachinePreviewBuildCache(ctx context.Context, request client.PreviewBuildCacheRequest) (client.BuildCacheAvailability, error) {
	deadline := 60 * time.Second
	return processProbe(ctx, &deadline, func(executor *core.CancellableProcessExecutor) (client.BuildCacheAvailability, error) {
		preview, err := buildcache.PreviewBuildCache(request.Machine, executor)
		if err != nil {
			return client.BuildCacheAvailability{}, err
		}
		available := false
		if preview != nil {
			_, available = buildcache.InstallKind(preview)
		}
		return client.BuildCacheAvailability{First: preview, Second: available}, nil
	})
}

// Rust: `MachinesOperations::machine_install_mbx`.
func (r *RuntimeState) MachineInstallMbx(ctx context.Context, request client.InstallMbxRequest) (string, error) {
	return processProbe(ctx, nil, func(executor *core.CancellableProcessExecutor) (string, error) {
		result, err := buildcache.InstallMbx(request.Machine, executor)
		if err != nil {
			return "", err
		}
		verb := "Installed"
		if result.Kind == buildcache.MbxInstallKindUpgrade {
			verb = "Upgraded"
		}
		profile := fmt.Sprintf("left %s unchanged because its marked PATH block already exists", result.ProfileFile)
		if result.ProfileChanged {
			profile = "updated " + result.ProfileFile
		}
		message := fmt.Sprintf("%s mbx at %s (version %s). %s. New login shells will pick up the PATH change.",
			verb, result.Program, result.Version, profile)
		if result.ProfileWarning != nil {
			message += " " + *result.ProfileWarning
		}
		if result.ManualPathLine != nil {
			message += " " + *result.ManualPathLine
		}
		return message, nil
	})
}

// Rust: `MachinesOperations::machine_validate_project_directory`.
func (r *RuntimeState) MachineValidateProjectDirectory(ctx context.Context, request client.ValidateProjectDirectoryRequest) (client.PreflightNew, error) {
	config := WithConfigOf(r, func(config *core.Config) core.Config { return *config })
	return prepareBeforeAdmission(ctx, r.shutdown, nil, 0, func(_ context.Context, executor core.CancellableProcessExecutor) (client.PreflightNew, error) {
		directory := request.Directory
		return runNewPreflightWithExecutor(config, "", request.TargetID, &directory, executor.WithIdentityProbeTimeout(30*time.Second))
	})
}

// Rust: `MachinesOperations::machine_checkpoint_archive_sizes`.
func (r *RuntimeState) MachineCheckpointArchiveSizes(ctx context.Context, request client.CheckpointArchiveSizesRequest) (client.ArchiveSizes, error) {
	return processProbe(ctx, nil, func(*core.CancellableProcessExecutor) (client.ArchiveSizes, error) {
		sizes := client.ArchiveSizes{}
		for id, path := range request.Paths {
			info, err := os.Stat(path)
			switch {
			case err == nil:
				size := uint64(info.Size())
				sizes[id] = client.DaemonOk(&size)
			case errors.Is(err, fs.ErrNotExist):
				sizes[id] = client.DaemonOk[*uint64](nil)
			default:
				sizes[id] = client.DaemonErr[*uint64](fmt.Sprintf("read %s: %s", path, core.IOErrorDisplay(err)))
			}
		}
		return sizes, nil
	})
}

// Rust: `MachinesOperations::machine_test_target`. The warnings stay in
// pieces; the request that asked words them.
func (r *RuntimeState) MachineTestTarget(ctx context.Context, request client.TestTargetRequest) ([]l10n.Message, error) {
	config := WithConfigOf(r, func(config *core.Config) core.Config { return *config })
	deadline := 15 * time.Second
	return processProbe(ctx, &deadline, func(executor *core.CancellableProcessExecutor) ([]l10n.Message, error) {
		configOnly := controller.ConfigOnlyController(config)
		warnings, err := configOnly.TestTarget(request.TargetID, executor)
		var notices []l10n.Message
		for _, warning := range warnings {
			notices = append(notices, warning.Notice())
		}
		return notices, err
	})
}

// Rust: `MachinesOperations::machine_profile_login_statuses`.
func (r *RuntimeState) MachineProfileLoginStatuses(ctx context.Context) (client.ProfileLoginStatuses, error) {
	config := WithConfigOf(r, func(config *core.Config) core.Config { return *config })
	return processProbe(ctx, nil, func(executor *core.CancellableProcessExecutor) (client.ProfileLoginStatuses, error) {
		return accounts.ProfileLoginStatuses(&config, executor.CancellationFlag()), nil
	})
}

// Rust: `MachinesOperations::machine_discover_setup`.
func (r *RuntimeState) MachineDiscoverSetup(ctx context.Context, request client.DiscoverSetupRequest) (client.SetupDetection, error) {
	deadline := 30 * time.Second
	return processProbe(ctx, &deadline, func(executor *core.CancellableProcessExecutor) (client.SetupDetection, error) {
		config := core.DefaultConfig()
		rejectedRuntimes := []wiretypes.RejectedRuntime{}
		machineProbes := []wiretypes.MachineRuntimeProbe{}
		switch request.Scope {
		case client.DetectScopeProfiles:
			config = setup.ProfilesConfig(setup.DiscoverProfiles(executor))
			setup.ReferenceSecretAPIKeys(&config, core.ConfigPath())
		case client.DetectScopeRuntimes:
			entries := make([]setup.MachineEntry, len(request.Machines))
			for index, machine := range request.Machines {
				entries[index] = setup.MachineEntry{ID: machine.First, Machine: machine.Second}
			}
			// The machines are other hosts, probed while this one is.
			local, probes := discoverRuntimesAndProbeMachines(executor, entries)
			for _, probe := range probes {
				machineProbes = append(machineProbes, machineRuntimeProbe(probe))
			}
			for index := range local {
				runtimeProbe := &local[index]
				if runtimeProbe.Usable() {
					id, target := setup.LocalRuntimeTarget(runtimeProbe.Kind, client.DefaultImage)
					config.Targets[id] = target
				} else {
					rejectedRuntimes = append(rejectedRuntimes, wiretypes.RejectedRuntime{
						Kind:        runtimeProbe.Kind.Name(),
						Label:       runtimeProbe.Kind.Label(),
						Detail:      runtimeProbe.Detail,
						Remediation: runtimeProbe.Remediation,
						Unsupported: runtimeProbe.Status == setup.CheckStatusUnsupported,
					})
				}
			}
			config.Targets["localhost"] = core.TargetTemplateLocalBare{}
		default:
			panic(fmt.Sprintf("unknown detect scope %q", request.Scope))
		}
		offered := config.WithLocalTargets()
		profileReadiness := map[string]*string{}
		for id, profile := range config.Profiles {
			var detail *string
			if err := offered.EnsureProfileReady(id, profile); err != nil {
				text := strings.Join(core.ErrorChain(err), ": ")
				detail = &text
			}
			profileReadiness[id] = detail
		}
		return client.SetupDetection{
			ProfileReadiness: profileReadiness,
			Scope:            request.Scope,
			Config:           config,
			RejectedRuntimes: rejectedRuntimes,
			Machines:         machineProbes,
		}, nil
	})
}

// discoverRuntimesAndProbeMachines asks this computer and the machines at
// once and waits for both. A panic in the machine probes is raised here, as
// Rust's `resume_unwind` does.
func discoverRuntimesAndProbeMachines(executor core.CommandExecutor, machines []setup.MachineEntry) ([]setup.RuntimeProbe, []setup.MachineProbe) {
	type probed struct {
		machines []setup.MachineProbe
		panicked *async.TaskPanic
	}
	done := make(chan probed, 1)
	go func() {
		var result probed
		defer func() {
			result.panicked = async.CapturePanic(recover())
			done <- result
		}()
		result.machines = setup.ProbeMachines(machines, executor)
	}()
	local := setup.DiscoverRuntimes(executor)
	result := <-done
	if result.panicked != nil {
		panic(result.panicked)
	}
	return local, result.machines
}

// Rust: `MachinesOperations::machine_check_project_directories`.
func (r *RuntimeState) MachineCheckProjectDirectories(ctx context.Context, request client.CheckProjectDirectoriesRequest) ([]wiretypes.DaemonPair[string, bool], error) {
	type checked = wiretypes.DaemonPair[string, bool]
	return processProbe(ctx, nil, func(*core.CancellableProcessExecutor) ([]checked, error) {
		results := make([]checked, 0, len(request.Paths))
		for _, path := range request.Paths {
			exists := false
			info, err := os.Stat(path)
			switch {
			case err == nil:
				exists = info.IsDir()
			case errors.Is(err, fs.ErrNotExist):
			default:
				return nil, fmt.Errorf("read %s: %s", path, core.IOErrorDisplay(err))
			}
			results = append(results, checked{First: path, Second: exists})
		}
		return results, nil
	})
}

// Rust: `MachinesOperations::machine_resolve_container_path`.
func (r *RuntimeState) MachineResolveContainerPath(ctx context.Context, request client.ResolveContainerPathRequest) (string, error) {
	config := WithConfigOf(r, func(config *core.Config) core.Config { return *config })
	deadline := 30 * time.Second
	return processProbe(ctx, &deadline, func(executor *core.CancellableProcessExecutor) (string, error) {
		configOnly := controller.ConfigOnlyController(config)
		return configOnly.ResolveInputPath(request.TargetID, request.Source, executor)
	})
}

// Rust: `MachinesOperations::machine_resolve_setup_path`.
func (r *RuntimeState) MachineResolveSetupPath(ctx context.Context, request client.ResolveSetupPathRequest) (string, error) {
	deadline := 30 * time.Second
	return processProbe(ctx, &deadline, func(executor *core.CancellableProcessExecutor) (string, error) {
		return buildcache.ResolveMachineInputPath(request.Machine, request.Source, executor)
	})
}

// Rust: `MachinesOperations::machine_validate_mount_source`.
func (r *RuntimeState) MachineValidateMountSource(ctx context.Context, request client.ValidateMountSourceRequest) (client.MountValidation, error) {
	config := WithConfigOf(r, func(config *core.Config) core.Config { return *config })
	deadline := 30 * time.Second
	return processProbe(ctx, &deadline, func(executor *core.CancellableProcessExecutor) (client.MountValidation, error) {
		configOnly := controller.ConfigOnlyController(config)
		path, err := configOnly.ResolveInputPath(request.TargetID, request.Source, executor)
		if err != nil {
			return client.MountValidation{}, err
		}
		reason, forced, err := configOnly.ValidateMountSource(request.TargetID, path, executor)
		if err != nil {
			return client.MountValidation{}, err
		}
		validation := client.MountValidation{First: path}
		if forced {
			validation.Second = &reason
		}
		return validation, nil
	})
}

// Rust: `MachinesOperations::machine_validate_session_mounts`.
func (r *RuntimeState) MachineValidateSessionMounts(ctx context.Context, request client.ValidateSessionMountsRequest) (*wiretypes.DaemonPair[string, l10n.Message], error) {
	config := WithConfigOf(r, func(config *core.Config) core.Config { return *config })
	return processProbe(ctx, nil, func(executor *core.CancellableProcessExecutor) (*wiretypes.DaemonPair[string, l10n.Message], error) {
		configOnly := controller.ConfigOnlyController(config)
		for _, mount := range request.Mounts {
			if _, _, err := configOnly.ValidateMountSource(request.TargetID, mount.Source, executor); err != nil {
				return &wiretypes.DaemonPair[string, l10n.Message]{First: mount.Source, Second: errorChainWords(err)}, nil
			}
		}
		return nil, nil
	})
}

func machineRuntimeProbe(probe setup.MachineProbe) wiretypes.MachineRuntimeProbe {
	var finding wiretypes.MachineFinding
	switch outcome := probe.Outcome.(type) {
	case setup.MachineProbeOutcomeAnswered:
		runtimes := []wiretypes.DaemonPair[string, core.TargetTemplate]{}
		for _, runtimeEntry := range probe.Runtimes() {
			runtimes = append(runtimes, wiretypes.DaemonPair[string, core.TargetTemplate]{First: runtimeEntry.ID, Second: runtimeEntry.Target})
		}
		rejected := []wiretypes.RejectedRuntime{}
		for runtimeProbe := range probe.Rejected() {
			rejected = append(rejected, wiretypes.RejectedRuntime{
				Kind:        runtimeProbe.Kind.Name(),
				Label:       runtimeProbe.Kind.Label(),
				Detail:      runtimeProbe.Detail,
				Remediation: runtimeProbe.Remediation,
				Unsupported: runtimeProbe.Status == setup.CheckStatusUnsupported,
			})
		}
		finding = wiretypes.MachineFindingAnswered{Runtimes: runtimes, Rejected: rejected}
	case setup.MachineProbeOutcomeUnreachable:
		finding = wiretypes.MachineFindingUnreachable{
			Detail:          outcome.Detail,
			Remediation:     outcome.Remediation,
			AnsweredNothing: outcome.AnsweredNothing,
		}
	default:
		panic(fmt.Sprintf("unknown machine probe outcome %T", outcome))
	}
	return wiretypes.MachineRuntimeProbe{MachineID: probe.MachineID, Machine: probe.Machine, Finding: finding}
}
