//go:build unix

// Port of mj-core/src/targets/ssh_agent.rs: the Unix check that a socket is
// live.

package core

import (
	"net"
	"os"
	"path/filepath"
	"syscall"
)

// liveSocket is a socket this user can actually use, not just a path that
// exists.
//
// A socket file outlives an agent that crashed, and a path mounted into a
// container can name a socket in another network namespace. Both look present
// to a stat; connecting is what proves the agent is reachable.
func liveSocket(path string) (string, bool) {
	if !filepath.IsAbs(path) {
		return "", false
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Type()&os.ModeSocket == 0 {
		return "", false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(stat.Uid) != os.Geteuid() {
		return "", false
	}
	connection, err := net.Dial("unix", path)
	if err != nil {
		return "", false
	}
	connection.Close()
	return path, true
}
