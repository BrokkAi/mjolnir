//go:build unix

package controller

import (
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

const fullDiskError = "No space left on device (os error 28)"

// installFullDiskFakes puts an `ssh` and a worker on PATH whose full side
// ("source" or "destination") fails as the real worker does on a full disk.
func installFullDiskFakes(t *testing.T, full string) (worker string) {
	t.Helper()
	targets.InstallNoSpaceObserver()
	bin := t.TempDir()
	// The session's own ssh runs its remote line here. The ssh inside a direct
	// transfer has no remote line: the peer runs its forced command.
	core.InstallScriptOnlyFake(bin, "ssh", `case "$*" in
  *mj-direct-*) ;;
  *HostKeyAlias=mj-move-pull-peer-*) exec transfer-worker worker export-move-stream ;;
  *HostKeyAlias=mj-move-peer-*) exec transfer-worker worker receive-move-stream ;;
esac
for last; do :; done
exec sh -c "$last"
`)
	// The export is larger than every pipe between the two ends.
	core.InstallScriptOnlyFake(bin, "transfer-worker", `case "$2 $FULL_SIDE" in
  "authorized-keys "*) exit 0 ;;
  "export-move-stream source") printf 'Error: append keep file k\n\nCaused by:\n    %s\n' "$FULL_DISK_ERROR" >&2 ;;
  "export-move-stream engine") printf 'Error: %s\n' "$FULL_DISK_ERROR" >&2; exit 125 ;;
  "export-move-stream "*) exec head -c 1048576 /dev/zero ;;
  "receive-move-stream destination") printf 'Error: receive archive payload\n\nCaused by:\n    %s\n' "$FULL_DISK_ERROR" >&2 ;;
  "receive-move-stream "*) cat >/dev/null; printf 'Error: read move stream magic\n\nCaused by:\n    EOF\n' >&2 ;;
esac
exit 1
`)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FULL_SIDE", full)
	t.Setenv("FULL_DISK_ERROR", fullDiskError)
	core.SetSSHConnectionSharingForTest(&core.SshSharingForTest{Kind: core.SshSharingForTestDisabled})
	t.Cleanup(func() { core.SetSSHConnectionSharingForTest(nil) })
	// The storage board is one per data directory.
	t.Setenv("MJ_DATA_DIR", t.TempDir())
	return filepath.Join(bin, "transfer-worker")
}

// assertOnlyFullHost fails unless want is the one host the board heard about.
func assertOnlyFullHost(t *testing.T, want string) {
	t.Helper()
	views := targets.Views()
	if len(views) != 1 || views[0].Host != want || views[0].UnattributedNoSpace == nil {
		t.Fatalf("storage board = %+v, want only %s full", views, want)
	}
	if detail := *views[0].UnattributedNoSpace; !strings.Contains(detail, "No space left on device") || strings.Contains(detail, "mj-peer") {
		t.Fatalf("recorded detail = %q", detail)
	}
}

// moveTransferRoutes are the ways a framed transfer goes from one host to another.
var moveTransferRoutes = map[string]func(source, destination *core.TargetsTargetLocator, peer *DirectPeerConfig) error{
	"push": func(source, destination *core.TargetsTargetLocator, peer *DirectPeerConfig) error {
		_, _, err := tryDirectPush(source, "/src.zip", destination, "/dst.zip", strings.Repeat("a", 64), core.ProcessExecutor{}, peer, nil)
		return err
	},
	"pull": func(source, destination *core.TargetsTargetLocator, peer *DirectPeerConfig) error {
		_, _, err := tryDirectPull(source, "/src.zip", destination, "/dst.zip", strings.Repeat("a", 64), core.ProcessExecutor{}, peer, nil)
		return err
	},
	"daemon-stream": func(source, destination *core.TargetsTargetLocator, peer *DirectPeerConfig) error {
		pipe := NewProcessStreamPipe(core.ProcessExecutor{})
		cfg := WorkerStreamConfig{SourceWorkerBin: peer.SourceWorkerBin, DestinationWorkerBin: peer.DestinationWorkerBin}
		_, err := transferDaemonStreamWithConfig(source, "/src.zip", destination, "/dst.zip", strings.Repeat("a", 64), &cfg, &pipe)
		return err
	},
}

// fullDiskPeer is the peer of a transfer whose ends run worker.
func fullDiskPeer(t *testing.T, worker string) *DirectPeerConfig {
	dir := t.TempDir()
	// An EC2 peer is dialled at an address the board does not know it by.
	return &DirectPeerConfig{
		OperationID: "op-full", SourceAddress: "10.0.0.1", DestinationAddress: "10.0.0.2",
		DestinationSSHDestination: "user@10.0.0.2", SourceSSHDestination: "user@10.0.0.1",
		DestinationHostKey: "ssh-ed25519 AAAA", SourceHostKey: "ssh-ed25519 BBBB",
		SourceStageDir: dir, DestinationStageDir: dir,
		DestinationAuthorizedKeys: filepath.Join(dir, "keys"), SourceAuthorizedKeys: filepath.Join(dir, "keys"),
		SourceWorkerBin: worker, DestinationWorkerBin: worker,
		SourceHostWorkerBin: worker, DestinationHostWorkerBin: worker,
		Cleanup: NewDirectCleanupTracker(),
	}
}

// A direct transfer is one command on one host that runs another over ssh, so
// both hosts' errors arrive as that command's stderr.
// The daemon stream runs one command on each host; when the destination stops
// reading, the source is killed, and the destination's error is the cause.
func TestMoveTransferRecordsAFullDiskAgainstTheHostThatReportedIt(t *testing.T) {
	for route, transfer := range moveTransferRoutes {
		for _, full := range []string{"source", "destination"} {
			t.Run(route+"/"+full, func(t *testing.T) {
				worker := installFullDiskFakes(t, full)
				source, destination := transportSSHBare("user@source"), transportSSHBare("user@destination")
				err := transfer(&source, &destination, fullDiskPeer(t, worker))
				if err == nil || !strings.Contains(err.Error(), fullDiskError) {
					t.Fatalf("error = %v, want it to give the cause", err)
				}
				assertOnlyFullHost(t, full)
			})
		}
	}
}

// A worker in a container names the container's paths, and the host has other
// file systems at the same paths.
func TestMoveIntoAFullContainerHoldsTheWholeHost(t *testing.T) {
	const containerError = "write /var/file: No space left on device"
	routes := maps.Clone(moveTransferRoutes)
	routes["same-host"] = func(_, destination *core.TargetsTargetLocator, peer *DirectPeerConfig) error {
		source := transportSSHBare("user@destination")
		_, err := transferSameHostStreamConfig(&source, "/src.zip", destination, "/dst.zip", strings.Repeat("a", 64), core.ProcessExecutor{},
			&WorkerStreamConfig{SourceWorkerBin: peer.SourceWorkerBin, DestinationWorkerBin: peer.DestinationWorkerBin})
		return err
	}
	for route, transfer := range routes {
		t.Run(route, func(t *testing.T) {
			worker := installFullDiskFakes(t, "destination")
			t.Setenv("FULL_DISK_ERROR", containerError)
			bin := t.TempDir()
			core.InstallScriptOnlyFake(bin, "podman", "shift 3\nexec \"$@\"\n")
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			targets.RecordSamples([]core.HostStorageSample{{Host: "destination", Connection: core.StorageConnectionOf(&core.SshTarget{Destination: "user@destination", SSHArgs: []string{}}), Filesystems: []core.FilesystemSpace{
				{Mount: "/", AvailableBytes: 40 << 30, TotalBytes: 80 << 30, Paths: []string{"/var"}},
			}}}, core.EpochSeconds())
			source := transportSSHBare("user@source")
			destination := core.TargetsTargetLocator{
				Kind: core.TargetsTargetLocatorSshPodman, SSH: &core.SshTarget{Destination: "user@destination"}, ContainerID: strings.Repeat("a", 64),
			}
			err := transfer(&source, &destination, fullDiskPeer(t, worker))
			if err == nil || !strings.Contains(err.Error(), containerError) {
				t.Fatalf("error = %v, want it to give the cause", err)
			}
			assertOnlyFullHost(t, "destination")
		})
	}
}

// The worker that sends a direct pull names no path in its errors, not even that
// of the temporary file it writes, so a path is its engine's. The status of the
// pipeline, which is the destination's, does not say otherwise.
func TestPullFromAContainerRecordsTheSourcesFullEngineStorage(t *testing.T) {
	worker := installFullDiskFakes(t, "engine")
	t.Setenv("FULL_DISK_ERROR", "open /srv/storage/exec: No space left on device")
	sourceConnection := core.StorageConnectionOf(&core.SshTarget{Destination: "user@source", SSHArgs: []string{}})
	targets.RecordSamples([]core.HostStorageSample{{Host: "source", Connection: sourceConnection, Filesystems: []core.FilesystemSpace{
		{Mount: "/", AvailableBytes: 40 << 30, TotalBytes: 80 << 30, Paths: []string{core.TemporaryDirectory}},
		{Mount: "/srv", AvailableBytes: 40 << 30, TotalBytes: 80 << 30, Paths: []string{"/srv/storage"}},
	}}}, core.EpochSeconds())
	source := core.TargetsTargetLocator{
		Kind: core.TargetsTargetLocatorSshPodman, SSH: &core.SshTarget{Destination: "user@source"}, ContainerID: strings.Repeat("a", 64),
	}
	destination := transportSSHBare("user@destination")
	if err := moveTransferRoutes["pull"](&source, &destination, fullDiskPeer(t, worker)); err == nil {
		t.Fatal("the pull succeeded")
	}
	view, _ := targets.View("source", sourceConnection)
	if view.UnattributedNoSpace != nil {
		t.Fatalf("the whole host is held: %q", *view.UnattributedNoSpace)
	}
	for _, filesystem := range view.Filesystems {
		if full := filesystem.Condition == core.StorageConditionFull; full != (filesystem.Mount == "/srv") {
			t.Errorf("%s is %s, want only /srv full", filesystem.Mount, filesystem.Condition)
		}
	}
}

// scp connects to the remote host, but a download writes here.
func TestDownloadOntoAFullLocalDiskIsRecordedAgainstThisMachine(t *testing.T) {
	installFullDiskFakes(t, "")
	bin := t.TempDir()
	core.InstallScriptOnlyFake(bin, "scp", `for last; do :; done
printf 'scp: write local "%s": No space left on device\n' "$last" >&2
exit 1
`)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	command := core.SCPDownload(&core.SshTarget{Destination: "user@source"}, "archive.zip", "/full/archive.zip").
		WithPurpose("download checkpoint over SSH")
	output, err := core.ProcessExecutor{}.Execute(&command)
	if err != nil || output.Status != 1 {
		t.Fatalf("scp = %+v, %v; want exit 1", output, err)
	}
	assertOnlyFullHost(t, core.LocalStorageHost)
}
