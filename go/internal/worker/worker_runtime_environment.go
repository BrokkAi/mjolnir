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

// applyEnvOverrides sets every override on environment, replacing a
// variable whose name matches under envKeyMatches and keeping its spelling.
func applyEnvOverrides(environment map[string]string, overrides map[string]string) {
	target := core.SshHostOsPosix
	if runtime.GOOS == "windows" {
		target = core.SshHostOsWindows
	}
	core.ApplyEnvironmentForTarget(environment, overrides, target)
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
	return environment
}
