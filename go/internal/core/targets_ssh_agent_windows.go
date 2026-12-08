//go:build !unix

// Port of mj-core/src/targets/ssh_agent.rs: Windows.

package core

// liveSocket: Windows OpenSSH does not use `SSH_AUTH_SOCK`; every candidate is
// refused.
func liveSocket(string) (string, bool) { return "", false }
