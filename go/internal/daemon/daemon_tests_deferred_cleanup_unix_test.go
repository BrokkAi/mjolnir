//go:build unix

package daemon

import "golang.org/x/sys/unix"

// existenceProbe is `libc::kill(pid, 0)`: nil when the process exists, else
// the errno.
func existenceProbe(pid uint32) error {
	return unix.Kill(int(pid), 0)
}
