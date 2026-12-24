//go:build unix

package buildcache

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// A full disk must be recognised on a host that does not use English (#2578).
func TestMbxUploadOntoAFullForeignLanguageDiskIsRecorded(t *testing.T) {
	host := targets.NewFullDiskHost(t)
	binary := filepath.Join(t.TempDir(), "mbx")
	if err := os.WriteFile(binary, []byte("mbx"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := stageBinary(CacheHost{SSH: host.SSH}, host.Home, binary, core.Join(host.Home, ".local/bin/mbx"), core.ProcessExecutor{})
	host.CheckRecorded(t, err, host.Home)
}
