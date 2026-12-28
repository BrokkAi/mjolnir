//go:build !windows

// Port of mj-worker-staging/src/worker_binary/install.rs: the Unix half of
// the profile archive's spool (tempfile::tempfile).

package workerstaging

import (
	"os"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// profileArchiveSpool unlinks the spool before any private data is written.
func profileArchiveSpool() (*os.File, error) {
	parent, prefix, err := core.SecretStagingPrefix()
	if err != nil {
		return nil, err
	}
	file, err := os.CreateTemp(parent, prefix)
	if err != nil {
		return nil, err
	}
	if err := os.Remove(file.Name()); err != nil {
		file.Close() //nolint:errcheck // already failing; the earlier error is reported
		return nil, err
	}
	return file, nil
}
