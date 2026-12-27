package targets

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// FullDiskSession is the session the locators of FullDiskHost belong to.
const FullDiskSession = "0123456789abcdef0123456789abcdef"

// FullDiskHost is a stand-in for the SSH host `build` whose disk is full and
// whose programs do not answer in English. Its remote commands run for real in
// a shell of this machine, with Home as the login's home. Its `podman` runs a
// container's command there too, with `/var/lib/hel` below Home. On the host a
// write fails with an error that names no path; in the container the file cannot
// even be opened, and the error names it. A copy into the container always fills
// it. Unix only.
type FullDiskHost struct {
	Home string
	SSH  *core.SshTarget
	// Other is another connection to the same host. The board measures it too, so
	// a failure over SSH must hold only the connection that ran it.
	Other *core.SshTarget
	// room is a file that exists while the disk has room.
	room string
}

const fullDiskHostPodman = `n=$#
while [ "$n" -gt 0 ]; do
    a=$1
    shift
    case "$a" in /var/lib/hel/*) a=$HOME/container/${a#/var/lib/hel/} ;; esac
    set -- "$@" "$a"
    n=$((n - 1))
done
if [ "$1" = cp ]; then # As Podman 6 words it.
    echo 'Error: copying to container: copier: put: error creating "/var/lib/hel/file": copier: put: error writing file "/var/lib/hel/file": write /var/lib/hel/file: no space left on device' >&2
    exit 125
fi
[ "$1" = exec ] || { echo "unexpected podman $*" >&2; exit 97; }
shift
[ "$1" != -i ] || shift
shift
FULL_DISK_CONTAINER=1 exec "$@"
`

// fullDiskPrograms are the host's programs that write its disk, each with how
// it words a failed write in English and in German, as GNU's do. writes is the
// shell test of whether a call writes a file; the others only feed pipes.
var fullDiskPrograms = []struct{ name, writes, english, german string }{
	{"cat", "[ -f /dev/stdout ]", "write error", "Schreibfehler"},
	{"head", "[ -f /dev/stdout ]", "error writing 'standard output'", "Fehler beim Schreiben von 'standard output'"},
	{"cp", ":", "error writing '$last'", "Fehler beim Schreiben von '$last'"},
	{"mktemp", ":", "failed to create file via template '/tmp/tmp.XXXXXXXXXX'", "Datei kann nicht über die Vorlage '/tmp/tmp.XXXXXXXXXX' angelegt werden"},
	{"tar", ":", "./file: Cannot write", "./file: Funktion write fehlgeschlagen"},
	{"git", `case " $* " in *" clone "* | *" fetch "* | *" index-pack "* | *" checkout "* | *" switch "* | *" worktree add "*) ;; *) false ;; esac`,
		"write error", "Schreibfehler"},
}

// NewFullDiskHost puts the host's `ssh`, `podman` and fullDiskPrograms on PATH
// and records a measurement of healthy file systems. As in a real one, each lists
// the directories measured on it. One, a build cache in `/var`, contains the paths
// that a container's errors name.
func NewFullDiskHost(t testing.TB) *FullDiskHost {
	t.Helper()
	host := &FullDiskHost{
		Home:  t.TempDir(),
		SSH:   &core.SshTarget{Destination: "user@build", SSHArgs: []string{}},
		Other: &core.SshTarget{Destination: "other@build", SSHArgs: []string{}},
		room:  filepath.Join(t.TempDir(), "room"),
	}
	bin := t.TempDir()
	core.InstallScriptOnlyFake(bin, "ssh", `for last; do :; done
cd "$HOME" && exec sh -c "$last"
`)
	core.InstallScriptOnlyFake(bin, "podman", fullDiskHostPodman)
	for _, program := range fullDiskPrograms {
		path, err := exec.LookPath(program.name)
		if err != nil {
			t.Fatal(err)
		}
		core.InstallScriptOnlyFake(bin, program.name, `if [ -e `+core.PosixQuote(host.room)+` ] || ! `+program.writes+`; then exec `+core.PosixQuote(path)+` "$@"; fi
for last; do :; done
if [ "$LC_ALL $FULL_DISK_CONTAINER" = 'C 1' ]; then
    echo 'sh: 1: cannot create /var/lib/hel/file: No space left on device' >&2
elif [ "$LC_ALL" = C ]; then
    echo "`+program.name+`: `+program.english+`: No space left on device" >&2
else
    echo "`+program.name+`: `+program.german+`: Auf dem Gerät ist kein Speicherplatz mehr verfügbar" >&2
fi
exit 1
`)
	}
	if runtime.GOOS == "darwin" {
		// A container's mv has -T; the one of macOS calls it -h.
		core.InstallScriptOnlyFake(bin, "mv", `if [ "$1" = -Tf ]; then shift; set -- -fh "$@"; fi
exec /bin/mv "$@"
`)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("LC_ALL", "POSIX")
	t.Setenv("HOME", host.Home)
	core.SetSSHConnectionSharingForTest(&core.SshSharingForTest{Kind: core.SshSharingForTestDisabled})
	t.Cleanup(func() { core.SetSSHConnectionSharingForTest(nil) })
	// The storage board is one per data directory.
	t.Setenv("MJ_DATA_DIR", t.TempDir())
	InstallNoSpaceObserver()
	space := func(mount string, paths ...string) core.FilesystemSpace {
		return core.FilesystemSpace{Mount: mount, AvailableBytes: 40 << 30, TotalBytes: 80 << 30, Paths: paths}
	}
	var samples []core.HostStorageSample
	for _, ssh := range []*core.SshTarget{host.SSH, host.Other} {
		samples = append(samples, core.HostStorageSample{
			Host: "build", Connection: core.StorageConnectionOf(ssh), Home: &host.Home, Filesystems: []core.FilesystemSpace{
				space("/", core.TemporaryDirectory, "/var"),
				space(EngineStorageMount, core.Join(host.Home, core.ContainerStoragePodman.Path())),
				space(host.Home, host.Home),
			},
		})
	}
	RecordSamples(samples, core.EpochSeconds())
	return host
}

// SetRoom gives the disk room, or fills it.
func (h *FullDiskHost) SetRoom(t testing.TB, room bool) {
	t.Helper()
	err := os.WriteFile(h.room, nil, 0o600)
	if !room {
		err = os.Remove(h.room)
	}
	if err != nil {
		t.Fatal(err)
	}
}

// Bare is a session that runs on the host itself.
func (h *FullDiskHost) Bare() *core.TargetsTargetLocator {
	return &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: h.SSH, Workspace: h.Home + "/" + FullDiskSession}
}

// Container is a session in a container of the host.
func (h *FullDiskHost) Container() *core.TargetsTargetLocator {
	return &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshPodman, SSH: h.SSH, ContainerID: strings.Repeat("a", 64)}
}

// EngineStorageMount is the file system with the container engine's storage.
const EngineStorageMount = "/storage"

// WholeHost is what CheckRecorded expects when nothing says which file system
// is full, as for a write in a container, whose paths are not the host's.
const WholeHost = ""

// CheckRecorded fails unless uploadErr is the full disk and the storage board
// has recorded it against the file system mounted at full alone, or against
// WholeHost.
func (h *FullDiskHost) CheckRecorded(t testing.TB, uploadErr error, full string) {
	t.Helper()
	if uploadErr == nil || !core.ReportsNoSpace(uploadErr.Error()) {
		t.Fatalf("error = %v, want the full disk in English", uploadErr)
	}
	h.CheckHeld(t, full)
}

// CheckHeld is CheckRecorded for a write whose error does not say why it
// failed, and returns the host's view.
func (h *FullDiskHost) CheckHeld(t testing.TB, full string) core.TargetStorageView {
	t.Helper()
	view, found := View("build", core.StorageConnectionOf(h.SSH))
	if !found {
		t.Fatal("the storage board has no record of the host")
	}
	if full != WholeHost && !slices.ContainsFunc(view.Filesystems, func(f core.FilesystemView) bool { return f.Mount == full }) {
		t.Fatalf("the storage board has no file system %s: %+v", full, view.Filesystems)
	}
	if held := view.UnattributedNoSpace != nil; held != (full == WholeHost) {
		t.Errorf("the whole host is held: %v, want %v", held, full == WholeHost)
	}
	for _, filesystem := range view.Filesystems {
		want := core.StorageConditionOk
		if full == WholeHost || filesystem.Mount == full {
			want = core.StorageConditionFull
		}
		if filesystem.Condition != want {
			t.Errorf("%s is %s, want %s", filesystem.Mount, filesystem.Condition, want)
		}
	}
	if other, found := View("build", core.StorageConnectionOf(h.Other)); !found || other.UnattributedNoSpace != nil ||
		slices.ContainsFunc(other.Filesystems, func(f core.FilesystemView) bool { return f.Condition != core.StorageConditionOk }) {
		t.Errorf("a failure over %s held another connection of the host: %+v", h.SSH.Destination, other)
	}
	return view
}
