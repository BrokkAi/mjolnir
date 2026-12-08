// Port of the `cfg(unix)` prepare_managed_harness of
// mj-worker/src/worker_runtime/unix.rs.

//go:build unix

package worker

import (
	"context"
	"maps"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// PrepareManagedHarness installs or validates the managed harness named by a
// proposed launch config without starting, stopping, or otherwise touching
// the session worker.
//
// The preparation owns the runtime lease for the whole call, so preparation
// and the supervisor that later uses the same runtime never overlap.
func PrepareManagedHarness(ctx context.Context, config core.WorkerLaunchConfig) error {
	environment := maps.Clone(config.TargetEnvironment)
	if environment == nil {
		environment = map[string]string{}
	}
	delete(environment, core.SessionNitroMbxEnv)
	delete(environment, core.SessionGitConfigIncludePath)
	maps.Copy(environment, config.Environment)
	delete(environment, core.SessionGitConfigIncludePath)
	config.Environment = environment
	if config.RequiresHarnessPreparation() {
		prepared, err := PrepareHarnessLaunch(ctx, config.Harness, config.HarnessRuntime, config.ExecutionPolicy, primarySupervisorSpec(&config))
		if err != nil {
			return err
		}
		prepared.Release()
	}
	return nil
}
