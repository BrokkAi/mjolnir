//go:build !unix

// Part of the port of mj-worker/src/acp.rs: outside Unix a process does not
// end on a signal, so Rust's ExitStatus Display names none.

package worker

import "syscall"

func bridgeSignalName(syscall.Signal) string {
	return ""
}

// finalizeSessionBridge does nothing outside Unix: Rust calls
// worker_runtime::harness_launch::finalize_session_bridge only under
// cfg(unix).
func finalizeSessionBridge(*LaunchSpec) error {
	return nil
}
