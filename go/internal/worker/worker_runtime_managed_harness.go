package worker

import (
	"context"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// PrepareManagedHarness installs or validates the managed harness named by a
// proposed launch config without starting, stopping, or otherwise touching
// the session worker.
//
// The preparation owns the runtime lease for the whole call, so preparation
// and the supervisor that later uses the same runtime never overlap.
func PrepareManagedHarness(ctx context.Context, config core.WorkerLaunchConfig) error {
	config.Environment = launchOverrides(&config)
	removeEnvKey(config.Environment, core.SessionNitroMbxEnv)
	removeEnvKey(config.Environment, core.SessionGitConfigIncludePath)
	if config.RequiresHarnessPreparation() {
		prepared, err := prepareHarnessLaunchInner(ctx, config.Harness, config.HarnessRuntime, config.ExecutionPolicy, primarySupervisorSpec(&config), harnessPreflight)
		if err != nil {
			return err
		}
		prepared.Release()
	}
	return nil
}
