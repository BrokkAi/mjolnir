package core

// WorkerLaunchLogName names the diagnostics for one published launch.
func WorkerLaunchLogName(id string) string { return "worker-launch-" + id + ".log" }
