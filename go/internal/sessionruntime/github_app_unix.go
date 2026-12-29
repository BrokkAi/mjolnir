// Port of the Unix half of mj-session-runtime/src/github_app.rs.

//go:build unix

package sessionruntime

import (
	"fmt"
	"os"
	"syscall"
)

func checkPrivateKeyFile(file *os.File) error {
	path := file.Name()
	info, err := file.Stat()
	if err != nil {
		return fmt.Errorf("inspect GitHub App private key %s: %w", path, err)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("inspect GitHub App private key %s: no Unix file status", path)
	}
	return validatePrivateKeyMetadata(path, stat.Uid, uint32(stat.Mode), uint32(os.Geteuid()))
}

// validatePrivateKeyMetadata checks Unix file ownership and mode bits; only
// the Unix key reader has them.
func validatePrivateKeyMetadata(path string, fileUID uint32, mode uint32, daemonUID uint32) error {
	if fileUID != daemonUID || mode&0o044 != 0 {
		return fmt.Errorf("GitHub App private key %s must be owned by daemon UID %d and not readable by group or others; fix its ownership and run `chmod 600 -- %s`",
			path, daemonUID, path)
	}
	return nil
}
