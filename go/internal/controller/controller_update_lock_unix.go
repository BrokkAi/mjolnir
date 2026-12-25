//go:build !windows

package controller

import (
	"errors"
	"io/fs"
	"os"
	"syscall"
)

// shareUpdateLock gives a new lock file its mode whatever the umask of this
// user. When that lets the group write, the file also gets the group of its
// directory: Linux gives it the user's own unless the directory has the setgid
// bit (#2544). The caller must have created the file: a path that was already
// there can be a link to any file of this user, such as a credential.
func shareUpdateLock(created *os.File, directory fs.FileInfo, mode fs.FileMode) error {
	info, err := created.Stat()
	if err != nil {
		return err
	}
	var groupErr, modeErr error
	if directory != nil && mode&0o020 != 0 {
		shared, sharedOK := directory.Sys().(*syscall.Stat_t)
		own, ownOK := info.Sys().(*syscall.Stat_t)
		if !sharedOK || !ownOK {
			groupErr = errors.New("the system does not report the group of the file or its directory")
		} else if own.Gid != shared.Gid {
			// Only a change needs this user to be in the group.
			groupErr = created.Chown(-1, int(shared.Gid))
		}
	}
	if info.Mode().Perm()&mode != mode {
		modeErr = created.Chmod(info.Mode().Perm() | mode)
	}
	return errors.Join(groupErr, modeErr)
}
