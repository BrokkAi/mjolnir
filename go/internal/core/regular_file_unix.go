//go:build unix

package core

import (
	"errors"
	"golang.org/x/sys/unix"
	"os"
)

const regularFileReadFlags = os.O_RDONLY | unix.O_NONBLOCK

func openRefusedNonRegular(_ string, err error, _ func(string) (os.FileInfo, error)) bool {
	return errors.Is(err, unix.ENXIO) || errors.Is(err, unix.ENODEV) || errors.Is(err, unix.EOPNOTSUPP)
}
func openSyncDirectory(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|unix.O_DIRECTORY|unix.O_NONBLOCK, 0)
}
