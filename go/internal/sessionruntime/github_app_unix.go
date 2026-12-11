// Port of the Unix half of mj-session-runtime/src/github_app.rs.

//go:build unix

package sessionruntime

import (
	"fmt"
	"io"
	"os"
	"syscall"
)

// readPrivateKeyFile reads the App private key file. On Unix it also checks
// the file's owner and mode (validatePrivateKeyMetadata).
func readPrivateKeyFile(path string) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open GitHub App private key %s: %w", path, err)
	}
	defer file.Close() //nolint:errcheck // read-only handle
	info, err := file.Stat()
	if err != nil {
		return nil, fmt.Errorf("inspect GitHub App private key %s: %w", path, err)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return nil, fmt.Errorf("inspect GitHub App private key %s: no Unix file status", path)
	}
	if err := validatePrivateKeyMetadata(path, stat.Uid, uint32(stat.Mode), uint32(os.Geteuid())); err != nil {
		return nil, err
	}
	contents, err := io.ReadAll(file)
	if err != nil {
		return nil, fmt.Errorf("read GitHub App private key %s: %w", path, err)
	}
	return contents, nil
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
