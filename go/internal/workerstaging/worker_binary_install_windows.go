//go:build windows

// Port of mj-worker-staging/src/worker_binary/install.rs: the Windows half
// of the profile archive's spool (tempfile::tempfile, which deletes on
// close).

package workerstaging

import (
	"os"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// profileArchiveSpool creates a file that Windows deletes when its last handle closes.
func profileArchiveSpool() (*os.File, error) {
	parent, prefix, err := core.SecretStagingPrefix()
	if err != nil {
		return nil, err
	}
	return core.CreateOwnerOnlySpool(parent, prefix)
}
