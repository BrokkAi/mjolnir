//go:build !windows

package workerbin

func windowsSessionLauncherEntry(_ []string) (int, bool) { return 0, false }
