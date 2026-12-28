//go:build windows

// Port of mj-worker-staging/src/worker_binary/install.rs: the Windows half
// of the profile archive's spool (tempfile::tempfile, which deletes on
// close).

package workerstaging

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"golang.org/x/sys/windows"
)

// profileArchiveSpool creates a file that Windows deletes when its last handle closes.
func profileArchiveSpool() (*os.File, error) {
	parent, prefix, err := core.SecretStagingPrefix()
	if err != nil {
		return nil, err
	}
	for {
		var random [8]byte
		if _, err := rand.Read(random[:]); err != nil {
			return nil, err
		}
		path := filepath.Join(parent, prefix+hex.EncodeToString(random[:]))
		file, err := core.OpenWindowsFile(path, windows.GENERIC_READ|windows.GENERIC_WRITE,
			windows.CREATE_NEW, windows.FILE_ATTRIBUTE_TEMPORARY|windows.FILE_FLAG_DELETE_ON_CLOSE)
		if !errors.Is(err, windows.ERROR_FILE_EXISTS) {
			return file, err
		}
	}
}
