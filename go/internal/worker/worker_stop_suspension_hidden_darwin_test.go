package worker

import "testing"

// macOS omits the environment of a code-signing-restricted process, such as
// a system executable, from KERN_PROCARGS2 (sysctl_procargsx in XNU's
// kern_sysctl.c), so the writer needs no help to hide it.
func hideOwnEnvironment(*testing.T) {}

func hiddenWriterCommand(*testing.T) (string, []string) {
	return "/bin/sleep", []string{"600"}
}

func hiddenWriterReady(uint32) bool { return true }
