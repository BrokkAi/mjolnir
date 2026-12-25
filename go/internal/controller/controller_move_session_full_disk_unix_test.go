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
				destination, full := host.Bare(), host.Home
				if inContainer {
					destination = host.Container()
				}
				// One command reads and writes a same-host transfer, so it
				// states no path.
				if inContainer && name != "key on the host" || name == "same host" {
					full = targets.WholeHost
				}
				err := write(host, destination, archive, host.Home+"/moved/file")
				host.CheckRecorded(t, err, full)
			})
		}
	}
}

// The reader of a same-host transfer can fail for lack of space too, and its
// error is not about the destination, even when that is a container as well.
func TestSameHostMoveOutOfAContainerRecordsTheFullEngineStorage(t *testing.T) {
	for name, destination := range map[string]func(host *targets.FullDiskHost) *core.TargetsTargetLocator{
		"to the host": (*targets.FullDiskHost).Bare, "to a container": (*targets.FullDiskHost).Container,
	} {
		t.Run(name, func(t *testing.T) {
			host := targets.NewFullDiskHost(t)
			host.SetRoom(t, true)
			bin := t.TempDir()
			// Only the writer has `-i`.
			core.InstallScriptOnlyFake(bin, "podman", `[ "$2" != -i ] || { cat >/dev/null; exit 1; }
echo "Error: open $HOME/`+core.ContainerStoragePodman.Path()+`/exec: no space left on device" >&2
exit 125
`)
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			err := transferSameHost(host.Container(), "/var/lib/hel/archive", destination(host), host.Home+"/moved/file", transportSHA256(nil), core.ProcessExecutor{})
			host.CheckRecorded(t, err, targets.EngineStorageMount)
		})
	}
}

// `cp` translates the full disk too (#2599).
func TestSnapshotCacheOntoAFullForeignLanguageDiskIsRecorded(t *testing.T) {
	if !hostCacheInIsolatedStore(t, "MJ_HOST_CACHE_FULL_DISK_CHILD") {
		return
	}
	installIsolatedWriter(t)
	for name, write := range map[string]func(host *targets.FullDiskHost, archive string) error{
		"promote": func(host *targets.FullDiskHost, archive string) error {
			_, err := PromoteHostSnapshotCache(&HostCachePromotion{
				SessionID: targets.FullDiskSession, Locator: host.Container(), SourceHostPath: archive,
				KnownRemoteHome: &host.Home, SHA256: transportSHA256([]byte("archive")),
			}, core.ProcessExecutor{})
			return err
		},
		"stage": func(host *targets.FullDiskHost, archive string) error {
			return stageVerifiedHostCacheToTarget(core.ProcessExecutor{}, host.Bare(), targets.FullDiskSession, archive, "worker/archive.hel.zip")
		},
	} {
		t.Run(name, func(t *testing.T) {
			host := targets.NewFullDiskHost(t)
			archive := filepath.Join(host.Home, "archive")
			if err := os.WriteFile(archive, []byte("archive"), 0o600); err != nil {
				t.Fatal(err)
			}
			// Without hard links the archive is copied.
			bin := t.TempDir()
			core.InstallScriptOnlyFake(bin, "ln", "exit 1\n")
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			host.CheckRecorded(t, write(host, archive), host.Home)
		})
	}
}

// `podman cp` names the container's path, and its status is the engine's own
// whatever failed.
func TestCheckpointIntoAFullContainerHoldsTheWholeHost(t *testing.T) {
	for name, write := range map[string]func(locator *core.TargetsTargetLocator, archive string) error{
		"specification": func(locator *core.TargetsTargetLocator, archive string) error {
			return uploadCheckpointSpec(core.ProcessExecutor{}, locator, targets.FullDiskSession, archive, "/var/lib/hel/spec.json")
		},
		"cached snapshot": func(locator *core.TargetsTargetLocator, archive string) error {
			return stageVerifiedHostCacheToTarget(core.ProcessExecutor{}, locator, targets.FullDiskSession, archive, "/var/lib/hel/archive.hel.zip")
		},
	} {
		t.Run(name, func(t *testing.T) {
			host := targets.NewFullDiskHost(t)
			host.SetRoom(t, true)
			archive := filepath.Join(host.Home, "archive")
			if err := os.WriteFile(archive, []byte("archive"), 0o600); err != nil {
				t.Fatal(err)
			}
			host.CheckRecorded(t, write(host.Container(), archive), targets.WholeHost)
		})
	}
}
