package buildcache

import (
	"os"
	"path/filepath"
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
	mbxStore := func(directory string) []probeAnswer {
		return []probeAnswer{
			{`$resolved" --version`, 0, currentNativeMbx()},
			{"mbx cache dir --json", 0, `{"version":1,"store":"` + directory + `/actions"}`},
		}
	}
	for _, tc := range []struct {
		name     string
		targets  map[string]core.TargetTemplate
		machines map[core.MachineID]core.Machine
		// link points the home's .cache/mjolnir at a directory, when set.
		link string
		// blocked makes the home's .cache/mjolnir a regular file.
		blocked bool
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
			name: "a default directory symlinked onto the mbx volume", targets: localBare, link: "/dev",
			answers: func(string) []probeAnswer { return mbxStore("/dev/mbx-cache") },
			probed:  true,
		},
		{
			// `mkdir -p` cannot create the default directory under a file, so
			// the file's filesystem says nothing about where the caches go.
			name: "a file in the way of the default directory", targets: localBare, blocked: true,
			answers: func(string) []probeAnswer { return mbxStore("/dev/mbx-cache") },
			fails:   true,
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
			if tc.link != "" {
				if err := os.Symlink(tc.link, filepath.Join(home, ".cache", "mjolnir")); err != nil {
					t.Fatal(err)
				}
			}
			if tc.blocked {
				if err := os.WriteFile(filepath.Join(home, ".cache", "mjolnir"), []byte{}, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			config := core.DefaultConfig()
			config.Targets = tc.targets
			config.Machines = tc.machines
			probes := newProbeExecutor(tc.answers(home))
			volumes, err := LocalToolCacheVolumes(&config, probes.executor())
			if tc.fails {
				if err == nil {
					t.Fatalf("reported %+v instead of failing", volumes)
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
// BTRFS_IOC_FS_INFO writes at offset 16 of its 1024-byte argument.
func TestBtrfsSubvolumesOfOneFilesystemAreTheSameVolume(t *testing.T) {
	if size, offset := unsafe.Sizeof(btrfsFSInfoArgs{}), unsafe.Offsetof(btrfsFSInfoArgs{}.fsid); size != 1024 || offset != 16 {
		t.Fatalf("btrfs_ioctl_fs_info_args is %d bytes with fsid at %d, want 1024 and 16", size, offset)
	}
	one, other := [16]byte{1}, [16]byte{2}
	for _, tc := range []struct {
		name        string
		left, right volume
		same        bool
	}{
		{"one device", volume{device: 7}, volume{device: 7}, true},
		{"subvolumes of one Btrfs filesystem", volume{device: 7, btrfsFSID: &one}, volume{device: 8, btrfsFSID: &one}, true},
		{"two Btrfs filesystems", volume{device: 7, btrfsFSID: &one}, volume{device: 8, btrfsFSID: &other}, false},
		{"Btrfs beside another filesystem", volume{device: 7, btrfsFSID: &one}, volume{device: 8}, false},
		{"two other filesystems", volume{device: 7}, volume{device: 8}, false},
	} {
		if got := tc.left.sameFilesystem(tc.right); got != tc.same {
			t.Errorf("%s: same filesystem %v, want %v", tc.name, got, tc.same)
		}
		if got := tc.right.sameFilesystem(tc.left); got != tc.same {
			t.Errorf("%s, reversed: same filesystem %v, want %v", tc.name, got, tc.same)
		}
	}
}
