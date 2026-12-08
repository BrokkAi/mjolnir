// Port of mj-core/src/targets/ssh_agent.rs.
//
// The ssh-agent socket a local client handed to this process.
//
// A daemon outlives the login session that started it, and OpenSSH 10.6
// gives every `ssh-agent` start a fresh socket path. The `SSH_AUTH_SOCK` the
// daemon inherited at launch can therefore name an agent that no longer
// exists while the user's current agent holds the key. Clients send their
// live socket with each API request (see mj-client's http module); the daemon
// prefers it for `ssh` and `scp` children when it is a live socket owned by
// this user, and otherwise keeps using its own environment. A remote or
// container daemon never sees the client's path as a live socket on its own
// host, so it keeps its own agent.
//
// One daemon serves one user, and the latest authenticated client is the best
// evidence of which agent that person is using now, so this is process-wide.

package core

import (
	"os"
	"slices"
	"sync"
)

var (
	sshAgentClientSocketMu sync.Mutex
	sshAgentClientSocket   *string
)

// RecordClientSocket records the `SSH_AUTH_SOCK` an authenticated client
// reported.
//
// A path that is not a live socket owned by this user is ignored, so a stale
// terminal or a different host cannot replace a working agent. Repeating the
// same path costs no filesystem access.
func RecordClientSocket(path string) bool {
	sshAgentClientSocketMu.Lock()
	defer sshAgentClientSocketMu.Unlock()
	if sshAgentClientSocket != nil && comparePaths(*sshAgentClientSocket, path) == 0 {
		return true
	}
	live, ok := liveSocket(path)
	if !ok {
		return false
	}
	sshAgentClientSocket = &live
	return true
}

// ResolvedSocket is the agent socket to use for an SSH command: the local
// client's reported socket while it is live, otherwise this process's own
// `SSH_AUTH_SOCK`.
func ResolvedSocket() (string, bool) {
	sshAgentClientSocketMu.Lock()
	recorded := sshAgentClientSocket
	sshAgentClientSocketMu.Unlock()
	if recorded != nil {
		if path, ok := liveSocket(*recorded); ok {
			return path, true
		}
	}
	if path, ok := os.LookupEnv("SSH_AUTH_SOCK"); ok {
		return liveSocket(path)
	}
	return "", false
}

// SSHChildSocket is the agent socket an `ssh` or `scp` child for spec should
// use.
//
// A command that clears its environment or sets `SSH_AUTH_SOCK` itself is
// left alone: those callers deliberately choose the agent the child sees.
func SSHChildSocket(spec *CommandSpec) (string, bool) {
	if !isSSHProgram(spec.Program) {
		return "", false
	}
	if _, set := spec.Env["SSH_AUTH_SOCK"]; spec.ClearEnv || set || slices.Contains(spec.EnvRemove, "SSH_AUTH_SOCK") {
		return "", false
	}
	return ResolvedSocket()
}

func isSSHProgram(program string) bool {
	name, ok := HostPathFileName(program)
	return ok && (name == "ssh" || name == "scp")
}
