//go:build unix

package controller

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// A full disk must be recognised on a host that does not use English (#2578).
func TestMoveOntoAFullForeignLanguageDiskIsRecorded(t *testing.T) {
	sha := transportSHA256([]byte("archive"))
	elsewhere := transportSSHBare("user@elsewhere")
	for name, write := range map[string]func(host *targets.FullDiskHost, destination *core.TargetsTargetLocator, archive, path string) error{
		"daemon stream": func(_ *targets.FullDiskHost, destination *core.TargetsTargetLocator, archive, path string) error {
			return transferDaemonStream(&elsewhere, archive, destination, path, sha, core.ProcessExecutor{})
		},
		"same host": func(host *targets.FullDiskHost, destination *core.TargetsTargetLocator, archive, path string) error {
			return transferSameHost(host.Bare(), archive, destination, path, sha, core.ProcessExecutor{})
		},
		// The key belongs to the host, whatever the session there runs in.
		"key on the host": func(_ *targets.FullDiskHost, destination *core.TargetsTargetLocator, _, path string) error {
			host := hostShellLocator(destination)
			return stageMode0600File(core.ProcessExecutor{}, &host, path, []byte("key"))
		},
	} {
		for _, inContainer := range []bool{false, true} {
			t.Run(name+map[bool]string{false: "/host", true: "/container"}[inContainer], func(t *testing.T) {
				host := targets.NewFullDiskHost(t)
				archive := filepath.Join(t.TempDir(), "archive.hel.zip")
				if err := os.WriteFile(archive, []byte("archive"), 0o600); err != nil {
					t.Fatal(err)
				}
				destination := host.Bare()
				if inContainer {
					destination = host.Container()
				}
				err := write(host, destination, archive, host.Home+"/moved/file")
				host.CheckRecorded(t, err, inContainer && name != "key on the host")
			})
		}
	}
}
