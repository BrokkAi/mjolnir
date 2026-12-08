// Port of the environment helpers of
// mj-worker/src/worker_runtime/harness_launch.rs: variable names compare
// case-insensitively on Windows.

package worker

import (
	"maps"
	"runtime"
	"strings"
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
	for name, value := range overrides {
		key := name
		for existing := range environment {
			if envKeyMatches(existing, name) {
				key = existing
				break
			}
		}
		removeEnvKey(environment, name)
		environment[key] = value
	}
}

func supervisorEnvironment(spec *AcpSupervisorSpec, inherited map[string]string) map[string]string {
	environment := make(map[string]string, len(inherited)+len(spec.Environment))
	maps.Copy(environment, inherited)
	applyEnvOverrides(environment, spec.Environment)
	// Remove exclusions after the merge so a target's login environment
	// cannot reintroduce a variable already stripped from the spec (#1160).
	for _, name := range spec.ExcludedEnvironment {
		removeEnvKey(environment, name)
	}
	return environment
}
