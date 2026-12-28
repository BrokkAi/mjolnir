//go:build linux

package worker

import (
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

func probeLongControlSocket(path string) (bool, error) {
	fd, err := unix.Open(filepath.Dir(path), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return false, err
	}
	defer unix.Close(fd) //nolint:errcheck // read-only directory
	dir := fmt.Sprintf("/proc/self/fd/%d", fd)
	// An unavailable procfs must not look like an absent listener.
	if _, err := os.Stat(dir); err != nil {
		return false, err
	}
	return dialLegacyControlSocket(filepath.Join(dir, filepath.Base(path)))
}
