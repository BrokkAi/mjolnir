//go:build unix

package controller

import (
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

// A direct transfer is one command on one host that runs another over ssh, so
// both hosts' errors arrive as that command's stderr.
// The daemon stream runs one command on each host; when the destination stops
// reading, the source is killed, and the destination's error is the cause.
func TestMoveTransferRecordsAFullDiskAgainstTheHostThatReportedIt(t *testing.T) {
	routes := map[string]func(source, destination *core.TargetsTargetLocator, peer *DirectPeerConfig) error{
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
			return TransferDaemonStreamWithWorker(source, "/src.zip", destination, "/dst.zip", strings.Repeat("a", 64), peer, &pipe)
		},
	}
	for route, transfer := range routes {
		for _, full := range []string{"source", "destination"} {
			t.Run(route+"/"+full, func(t *testing.T) {
				worker := installFullDiskFakes(t, full)
				dir := t.TempDir()
				source, destination := transportSSHBare("user@source"), transportSSHBare("user@destination")
				// An EC2 peer is dialled at an address the board does not know it by.
				peer := &DirectPeerConfig{
					OperationID: "op-full", SourceAddress: "10.0.0.1", DestinationAddress: "10.0.0.2",
					DestinationSSHDestination: "user@10.0.0.2", SourceSSHDestination: "user@10.0.0.1",
					DestinationHostKey: "ssh-ed25519 AAAA", SourceHostKey: "ssh-ed25519 BBBB",
					SourceStageDir: dir, DestinationStageDir: dir,
					DestinationAuthorizedKeys: filepath.Join(dir, "keys"), SourceAuthorizedKeys: filepath.Join(dir, "keys"),
					SourceWorkerBin: worker, DestinationWorkerBin: worker,
					SourceHostWorkerBin: worker, DestinationHostWorkerBin: worker,
					Cleanup: NewDirectCleanupTracker(),
				}
				err := transfer(&source, &destination, peer)
				if err == nil || !strings.Contains(err.Error(), fullDiskError) {
					t.Fatalf("error = %v, want it to give the cause", err)
				}
				assertOnlyFullHost(t, full)
			})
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
