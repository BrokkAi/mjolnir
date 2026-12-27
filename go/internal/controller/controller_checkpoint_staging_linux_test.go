package controller

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// Each upload runs its real remote command here. The uploaded file is a link
// to /dev/full, where every write fails for lack of space, or a directory,
// which no write can replace.
//
// Hard-won: #2553: scp said only "Failure" for a full remote disk, so the host was not recorded as full.
func TestUploadOntoAFullRemoteDiskRecordsOnlyThatFileSystem(t *testing.T) {
	const session = "0123456789abcdef0123456789abcdef"
	targets.InstallNoSpaceObserver()
	bin := t.TempDir()
	core.InstallScriptOnlyFake(bin, "ssh", `for last; do :; done
cd "$HOME" && exec sh -c "$last"
`)
	// The host's `cat` answers in the host's language unless told otherwise.
	cat, err := exec.LookPath("cat")
	if err != nil {
		t.Fatal(err)
	}
	core.InstallScriptOnlyFake(bin, "cat", `[ "$LC_ALL" != C ] || exec `+core.PosixQuote(cat)+`
echo 'cat: Schreibfehler: Auf dem Gerät ist kein Speicherplatz mehr verfügbar' >&2
exit 1
`)
	t.Setenv("LC_ALL", "POSIX")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	core.SetSSHConnectionSharingForTest(&core.SshSharingForTest{Kind: core.SshSharingForTestDisabled})
	t.Cleanup(func() { core.SetSSHConnectionSharingForTest(nil) })
	local := filepath.Join(t.TempDir(), "checkpoint.hel.zip")
	// Larger than the pipe between the two ends.
	if err := os.WriteFile(local, make([]byte, 1<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	for kind, written := range map[core.TargetsTargetLocatorKind]string{
		core.TargetsTargetLocatorSshBare:     "worker/spec file.json",
		core.TargetsTargetLocatorSshHostBare: "worker/spec file.json",
		core.TargetsTargetLocatorSshPodman:   core.RemoteUploadStaging + "/" + session + "-checkpoint.json",
	} {
		for _, full := range []bool{true, false} {
			t.Run(string(kind)+map[bool]string{true: "/full", false: "/other-error"}[full], func(t *testing.T) {
				home := t.TempDir()
				t.Setenv("HOME", home)
				// The storage board is one per data directory.
				t.Setenv("MJ_DATA_DIR", t.TempDir())
				destination := filepath.Join(home, written)
				if err := os.MkdirAll(filepath.Dir(destination), 0o700); err != nil {
					t.Fatal(err)
				}
				var err error
				if full {
					err = os.Symlink("/dev/full", destination)
				} else {
					err = os.Mkdir(destination, 0o700)
				}
				if err != nil {
					t.Fatal(err)
				}
				space := func(mount string) core.FilesystemSpace {
					return core.FilesystemSpace{Mount: mount, AvailableBytes: 40 << 30, TotalBytes: 80 << 30, Paths: []string{mount}}
				}
				locator := core.TargetsTargetLocator{
					Kind: kind, SSH: &core.SshTarget{Destination: "user@build"}, ContainerID: "container",
				}
				connection := core.StorageConnectionOf(locator.SSH)
				targets.RecordSamples([]core.HostStorageSample{{
					Host: "build", Connection: connection, Home: &home, Filesystems: []core.FilesystemSpace{space("/"), space(home)},
				}}, core.EpochSeconds())
				remote := written
				if kind == core.TargetsTargetLocatorSshHostBare {
					remote = destination
				}
				if err := uploadCheckpointSpec(core.ProcessExecutor{}, &locator, session, local, remote); err == nil ||
					strings.Contains(err.Error(), "No space left on device") != full {
					t.Fatalf("error = %v, want the remote cause", err)
				}
				view, _ := targets.View("build", connection)
				if view.UnattributedNoSpace != nil {
					t.Fatalf("the whole host is held: %q", *view.UnattributedNoSpace)
				}
				for _, filesystem := range view.Filesystems {
					want := core.StorageConditionOk
					if full && filesystem.Mount == home {
						want = core.StorageConditionFull
					}
					if filesystem.Condition != want {
						t.Errorf("%s is %s, want %s", filesystem.Mount, filesystem.Condition, want)
					}
				}
			})
		}
	}
}
