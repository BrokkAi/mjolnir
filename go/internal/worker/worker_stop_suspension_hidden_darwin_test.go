package worker

// macOS omits the environment of a code-signing-restricted process, such as
// /bin/sh or /bin/sleep, from KERN_PROCARGS2 (sysctl_procargsx in XNU's
// kern_sysctl.c), so the writer carries the real marker, hidden.
func hiddenWriterEnvironment(sessionID string) []string {
	return []string{"MJ_SESSION_ID=" + sessionID}
}
