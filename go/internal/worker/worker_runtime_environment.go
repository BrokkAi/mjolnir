// Port of the environment helpers of
// mj-worker/src/worker_runtime/harness_launch.rs: variable names compare
// case-insensitively on Windows.

package worker

import (
	"runtime"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// envKeyMatches compares environment variable names: case-insensitively on
// Windows, exactly elsewhere.
func envKeyMatches(a, b string) bool {
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// removeEnvKey removes the variable called name from environment.
func removeEnvKey(environment map[string]string, name string) {
	for key := range environment {
		if envKeyMatches(key, name) {
			delete(environment, key)
		}
	}
}

// applyEnvOverrides applies the winning spelling in each override group.
func applyEnvOverrides(environment map[string]string, overrides map[string]string) {
	target := core.SshHostOsPosix
	if runtime.GOOS == "windows" {
		target = core.SshHostOsWindows
	}
	core.ApplyEnvironmentForTarget(environment, overrides, target)
}

// launchOverrides layers explicit settings over the worker's login environment.
// ApplyTargetSettings already resolved an empty target MISE_CONFIG_DIR to
// the account or container directory. Only a profile can clear that choice.
func launchOverrides(config *core.WorkerLaunchConfig) map[string]string {
	environment := core.LayerEnvironmentForTarget(nil, core.ThisMachineOS(), config.TargetEnvironment)
	if key, value, ok := core.LookupEnvironmentKey(environment, "MISE_CONFIG_DIR"); ok && value == "" {
		delete(environment, key)
	}
	applyEnvOverrides(environment, config.Environment)
	return environment
}

func supervisorEnvironment(spec *AcpSupervisorSpec, inherited map[string]string) map[string]string {
	environment := make(map[string]string, len(inherited)+len(spec.Environment))
	applyEnvOverrides(environment, inherited)
	applyEnvOverrides(environment, spec.Environment)
	// Remove exclusions after the merge so a target's login environment
	// cannot reintroduce a variable already stripped from the spec (#1160).
	for _, name := range spec.ExcludedEnvironment {
		removeEnvKey(environment, name)
	}
	core.RemoveHarnessWithheldEnvironment(environment)
	return environment
}
