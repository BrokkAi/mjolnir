package buildcache

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// The default native tool cache directory is compared with native mbx's
// cache by the filesystem each is on: a directory that does not exist yet is
// on its nearest existing ancestor's, and a symlink counts where it points.
// /dev is a filesystem of its own on Linux, so it stands in for an mbx
// volume apart from the temporary directory that holds the home.
func TestLocalToolCacheVolumesCompareTheFilesystemsSessionsWouldUse(t *testing.T) {
	var devStat, tmpStat unix.Stat_t
	if err := unix.Stat("/dev", &devStat); err != nil {
		t.Fatal(err)
	}
	if err := unix.Stat(t.TempDir(), &tmpStat); err != nil {
		t.Fatal(err)
	}
	if devStat.Dev == tmpStat.Dev {
		t.Fatal("this test needs /dev on a filesystem apart from the temporary directory")
	}
	disabled := false
	tools := "/srv/tools"
	machineWith := func(settings core.TargetBuildCache) map[core.MachineID]core.Machine {
		return map[core.MachineID]core.Machine{core.LocalMachineID: core.MachineLocal{TargetBuildCache: &settings}}
	}
	localBare := map[string]core.TargetTemplate{"localhost": core.TargetTemplateLocalBare{}}
	// Each lays out the home's .cache/mjolnir.
	linkTo := func(target string) func(string) error {
		return func(mjolnir string) error { return os.Symlink(target, mjolnir) }
	}
	file := func(mjolnir string) error { return os.WriteFile(mjolnir, []byte{}, 0o600) }
	fileAtBuild := func(mjolnir string) error {
		if err := os.Mkdir(mjolnir, 0o700); err != nil {
			return err
		}
		return file(filepath.Join(mjolnir, "build"))
	}
	mbxStore := func(directory string) []probeAnswer {
		return []probeAnswer{
			{`$resolved" --version`, 0, currentNativeMbx()},
			{"mbx cache dir --json", 0, `{"version":1,"store":"` + directory + `/actions"}`},
			{"hel-filesystem", 0, "tmpfs\ntmpfs\ntmpfs\n"},
		}
	}
	// filesystems answers the probe of the tools, Nx and mbx directories, in
	// that order, ahead of mbxStore's local answer.
	filesystems := func(types string, answers []probeAnswer) []probeAnswer {
		return append([]probeAnswer{{"hel-filesystem", 0, types}}, answers...)
	}
	for _, tc := range []struct {
		name     string
		targets  map[string]core.TargetTemplate
		machines map[core.MachineID]core.Machine
		// mjolnir creates the home's .cache/mjolnir, when set.
		mjolnir func(path string) error
		// nx creates the home's .nx, when set.
		nx      func(path string) error
		answers func(home string) []probeAnswer
		// warn is whether the volumes differ; probed is whether mbx is asked;
		// fails is whether the comparison is an error.
		warn, probed, fails bool
	}{
		{
			name: "a missing default directory on the home volume beside mbx elsewhere", targets: localBare,
			answers: func(string) []probeAnswer { return mbxStore("/dev/mbx-cache") },
			warn:    true, probed: true,
		},
		{
			// Sessions run without native tool caches there.
			name: "the home on a network filesystem", targets: localBare,
			answers: func(string) []probeAnswer {
				return filesystems("nfs\ntmpfs\ntmpfs\n", mbxStore("/dev/mbx-cache"))
			},
			probed: true,
		},
		{
			// Sessions refuse both tool caches when either is there, and
			// tools_directory does not move the Nx home.
			name: "the Nx home on a FUSE filesystem", targets: localBare, nx: func(nx string) error { return os.Mkdir(nx, 0o700) },
			answers: func(string) []probeAnswer {
				return filesystems("tmpfs\nfuse.sshfs\ntmpfs\n", mbxStore("/dev/mbx-cache"))
			},
			probed: true,
		},
		{
			name: "a file at the Nx home", targets: localBare, nx: file,
			answers: func(string) []probeAnswer { return mbxStore("/dev/mbx-cache") },
			fails:   true,
		},
		{
			// Sessions keep no cache there, so it is no place to move to.
			name: "mbx elsewhere on a network filesystem", targets: localBare,
			answers: func(string) []probeAnswer {
				return filesystems("tmpfs\ntmpfs\nnfs\n", mbxStore("/dev/mbx-cache"))
			},
			probed: true,
		},
		{
			name: "a default directory symlinked onto the mbx volume", targets: localBare, mjolnir: linkTo("/dev"),
			answers: func(string) []probeAnswer { return mbxStore("/dev/mbx-cache") },
			probed:  true,
		},
		{
			// `mkdir -p` cannot create the default directory under a file, so
			// the file's filesystem says nothing about where the caches go.
			name: "a file in the way of the default directory", targets: localBare, mjolnir: file,
			answers: func(string) []probeAnswer { return mbxStore("/dev/mbx-cache") },
			fails:   true,
		},
		{
			name: "a file at the default directory", targets: localBare, mjolnir: fileAtBuild,
			answers: func(string) []probeAnswer { return mbxStore("/dev/mbx-cache") },
			fails:   true,
		},
		{
			// A link to a volume that is not mounted: its target's
			// filesystem cannot be known, and the home's is not it.
			name: "a default directory linked to a missing mount", targets: localBare, mjolnir: linkTo("/dev/absent-mount/tools"),
			answers: func(string) []probeAnswer { return mbxStore("/dev/mbx-cache") },
			fails:   true,
		},
		{
			// With nothing to compare against, the tools path is not read.
			name: "no native mbx and a file in the way", targets: localBare, mjolnir: file,
			answers: func(string) []probeAnswer { return absentHost() },
			probed:  true,
		},
		{
			name: "mbx on the home volume", targets: localBare,
			answers: func(home string) []probeAnswer { return mbxStore(home + "/.cache/mbx") },
			probed:  true,
		},
		{
			name: "no native mbx", targets: localBare,
			answers: func(string) []probeAnswer { return absentHost() },
			probed:  true,
		},
		{
			name: "a configured tools_directory", targets: localBare, machines: machineWith(core.TargetBuildCache{ToolsDirectory: &tools}),
			answers: func(string) []probeAnswer { return mbxStore("/dev/mbx-cache") },
		},
		{
			name: "build caches turned off", targets: localBare, machines: machineWith(core.TargetBuildCache{Enabled: &disabled}),
			answers: func(string) []probeAnswer { return mbxStore("/dev/mbx-cache") },
		},
		{
			// A target's own legacy settings apply to that target's
			// sessions only, so the bare runtime still uses the default.
			name: "a legacy tools_directory on one local container target",
			targets: map[string]core.TargetTemplate{
				"localhost": core.TargetTemplateLocalBare{},
				"podman":    core.TargetTemplateLocalPodman{ContainerTemplate: core.ContainerTemplate{BuildCache: &core.TargetBuildCache{ToolsDirectory: &tools}}},
			},
			answers: func(string) []probeAnswer { return mbxStore("/dev/mbx-cache") },
			warn:    true, probed: true,
		},
		{
			name: "only remote targets",
			targets: map[string]core.TargetTemplate{
				"remote": core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "example.test"}},
			},
			answers: func(string) []probeAnswer { return mbxStore("/dev/mbx-cache") },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			if err := os.MkdirAll(filepath.Join(home, ".cache"), 0o700); err != nil {
				t.Fatal(err)
			}
			if tc.mjolnir != nil {
				if err := tc.mjolnir(filepath.Join(home, ".cache", "mjolnir")); err != nil {
					t.Fatal(err)
				}
			}
			if tc.nx != nil {
				if err := tc.nx(filepath.Join(home, ".nx")); err != nil {
					t.Fatal(err)
				}
			}
			config := core.DefaultConfig()
			config.Targets = tc.targets
			config.Machines = tc.machines
			probes := newProbeExecutor(tc.answers(home))
			volumes, err := LocalToolCacheVolumes(&config, probes.executor())
			if tc.fails {
				if !errors.Is(err, core.ErrPathNotDirectory) {
					t.Fatalf("reported %+v (%v) instead of the obstruction", volumes, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if asked := len(probes.ran()) > 0; asked != tc.probed {
				t.Fatalf("asked mbx %v, want %v: %q", asked, tc.probed, probes.ran())
			}
			if !tc.warn {
				if volumes != nil {
					t.Fatalf("reported %+v", *volumes)
				}
				return
			}
			if volumes == nil {
				t.Fatal("the volumes differ but were not reported")
			}
			// The filesystems are those of the nearest existing directories
			// of the tools directory, the Nx home and mbx's cache.
			probe := "hel-filesystem " + filepath.Join(home, ".cache") + " " + home + " /dev"
			if !slices.ContainsFunc(probes.ran(), func(line string) bool { return strings.HasSuffix(line, probe) }) {
				t.Fatalf("no filesystem probe of %q in %q", probe, probes.ran())
			}
			if want := filepath.Join(home, ".cache", "mjolnir", "build"); volumes.ToolsDirectory != want || volumes.MbxDirectory != "/dev/mbx-cache" {
				t.Fatalf("reported %+v, want tools %s", *volumes, want)
			}
			// What the file system reports, not an assumed figure.
			var statfs unix.Statfs_t
			if err := unix.Statfs(home, &statfs); err != nil {
				t.Fatal(err)
			}
			if volumes.ToolsFree == 0 || volumes.ToolsFree > statfs.Blocks*uint64(statfs.Bsize) {
				t.Fatalf("free space %d is outside the home volume's size", volumes.ToolsFree)
			}
		})
	}
}

// Btrfs gives each subvolume its own device number, so two subvolumes of one
// filesystem are told apart only by the filesystem UUID that
// BTRFS_IOC_FS_INFO writes at offset 16 of its 1024-byte argument. The UUID
// is read only when the device numbers differ and both volumes are Btrfs.
func TestBtrfsSubvolumesOfOneFilesystemAreTheSameVolume(t *testing.T) {
	if size, offset := unsafe.Sizeof(btrfsFSInfoArgs{}), unsafe.Offsetof(btrfsFSInfoArgs{}.fsid); size != 1024 || offset != 16 {
		t.Fatalf("btrfs_ioctl_fs_info_args is %d bytes with fsid at %d, want 1024 and 16", size, offset)
	}
	uuids := map[string][16]byte{"/pool/@home": {1}, "/pool/@": {1}, "/other": {2}}
	btrfs := func(directory string, device uint64) volume {
		return volume{directory: directory, device: device, btrfs: true}
	}
	for _, tc := range []struct {
		name        string
		left, right volume
		same        bool
		// read is how many UUIDs the comparison reads.
		read int
	}{
		{"one device", btrfs("/pool/@home", 7), btrfs("/pool/@home/x", 7), true, 0},
		{"subvolumes of one Btrfs filesystem", btrfs("/pool/@home", 7), btrfs("/pool/@", 8), true, 2},
		{"two Btrfs filesystems", btrfs("/pool/@home", 7), btrfs("/other", 8), false, 2},
		{"Btrfs beside another filesystem", btrfs("/pool/@home", 7), volume{directory: "/mnt", device: 8}, false, 0},
		{"two other filesystems", volume{directory: "/a", device: 7}, volume{directory: "/b", device: 8}, false, 0},
	} {
		for _, pair := range [][2]volume{{tc.left, tc.right}, {tc.right, tc.left}} {
			read := 0
			same, err := sameFilesystemBy(pair[0], pair[1], func(directory string) ([16]byte, error) {
				read++
				uuid, ok := uuids[directory]
				if !ok {
					t.Fatalf("%s: read the UUID of %s", tc.name, directory)
				}
				return uuid, nil
			})
			if err != nil || same != tc.same || read != tc.read {
				t.Errorf("%s: same filesystem %v (%v) after %d reads, want %v after %d", tc.name, same, err, read, tc.same, tc.read)
			}
		}
	}
}
