// Part of the port of mj-worker/src/worker_runtime/harness_launch.rs: outside
// Apple systems default_temp_directory has no confstr arm.

//go:build !darwin

package worker

func appleUserTempDirectory() (string, bool) {
	return "", false
}
